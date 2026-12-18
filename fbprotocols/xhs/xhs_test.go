package xhs

// Behavioural tests for the orchestrator pieces that do not need the network:
// hot list / notification parsing, dedupe state pruning, the risk interaction
// state machine, cookie-store semantics, and the rate gate. Signing golden
// vectors live in golden_test.go / xpos_test.go.

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestMain keeps the diagnostic ring out of the real ~/.config/fedlet dir:
// recordAuthDiag persists every event it sees.
func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "xhs-diag-test")
	if err != nil {
		os.Exit(m.Run())
	}
	authDiagPathFn = func() string { return dir + "/xhs-auth-diag.json" }
	authFilePathFn = func() string { return dir + "/xhs-auth.json" }
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

func jsonUnmarshalStr(s string, v any) error {
	return json.Unmarshal([]byte(s), v)
}

func mustMap(t *testing.T, s string) map[string]any {
	t.Helper()
	var m map[string]any
	if err := jsonUnmarshalStr(s, &m); err != nil {
		t.Fatalf("json fixture: %v", err)
	}
	return m
}

func TestParseHomefeedItems(t *testing.T) {
	out := mustMap(t, `{
		"items": [
			{
				"id": "5ff0e6c70000000001008f9a",
				"type": "note",
				"note_card": {
					"id": "64a1b2c3000000",
					"display_title": "周末山野徒步",
					"interact_info": {"liked_count": 12345, "collected_count": 300, "comment_count": 12}
				},
				"user": {"user_id": "u1", "nickname": "旅人"}
			},
			{"id": "", "type": "ad"},
			{"id": "note-b", "type": "note"}
		]
	}`)
	items := parseHomefeedItems(out)
	if len(items) != 3 {
		t.Fatalf("len = %d want 3", len(items))
	}
	first := &items[0]
	if first.NoteID != "64a1b2c3000000" {
		t.Errorf("NoteID = %q (wants note_card.id override)", first.NoteID)
	}
	if got := HomefeedTitle(first); got != "周末山野徒步" {
		t.Errorf("title = %q", got)
	}
	if got := HomefeedLink(first); got != "https://www.xiaohongshu.com/explore/64a1b2c3000000" {
		t.Errorf("link = %q", got)
	}
	if got := HomefeedDetail(first); got == "" || got == "👍 0 ⭐ 0 💬 0" {
		t.Errorf("detail = %q", got)
	}
	if items[2].NoteID != "note-b" {
		t.Errorf("items[2].NoteID = %q", items[2].NoteID)
	}
}

func TestParseHotBoardItems(t *testing.T) {
	out := mustMap(t, `{
		"type": "xiaohongshu",
		"update_time": "2026-09-20T08:46:52.587Z",
		"list": [
			{
				"index": 1,
				"title": "用万能旅行拍照姿势美美出片",
				"url": "https://www.xiaohongshu.com/search_result?keyword=abc&type=51",
				"cover": "https://picasso-static.xiaohongshu.com/fe-platform/cfd317ff14757c7ede6ef5176ec487589565e49e.png",
				"hot_value": "947.5w",
				"extra": {"cover": "https://picasso-static.xiaohongshu.com/fe-platform/x.png", "type": "热"}
			},
			{"index": 2, "title": "耗时三年拍下古诗词里的中国", "url": "https://www.xiaohongshu.com/search_result?keyword=def&type=51", "cover": "", "hot_value": "934.8w"},
			{"index": 3, "title": "无热度条目", "url": "", "hot_value": ""}
		]
	}`)
	resp, err := parseHotBoardItems(out)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if resp.UpdateTime != "2026-09-20T08:46:52.587Z" {
		t.Errorf("update_time = %q", resp.UpdateTime)
	}
	if len(resp.Items) != 3 {
		t.Fatalf("len = %d want 3", len(resp.Items))
	}
	first := &resp.Items[0]
	if first.Keyword != "用万能旅行拍照姿势美美出片" {
		t.Errorf("keyword = %q", first.Keyword)
	}
	if first.Rank != 1 || first.HotValue != "947.5w" || first.Type != "热" {
		t.Errorf("first = rank %d hot %q type %q", first.Rank, first.HotValue, first.Type)
	}
	if got := HotBoardTitle(first); got != first.Keyword {
		t.Errorf("title = %q", got)
	}
	if got := HotBoardLink(first); got != "https://www.xiaohongshu.com/search_result?keyword=abc&type=51" {
		t.Errorf("link = %q", got)
	}
	if got := HotBoardDetail(first); got == "" {
		t.Error("detail empty")
	}
	second := &resp.Items[1]
	if second.Rank != 2 || second.Type != "" {
		t.Errorf("second = rank %d type %q", second.Rank, second.Type)
	}
	for i := range resp.Items {
		if len(resp.Items[i].Raw) == 0 {
			t.Errorf("item %d raw field not preserved", resp.Items[i].Rank)
		}
	}
}

// TestParseHotBoardItemsTolerant covers the boards added to the uapis rotation
// that exercise the parser's tolerance paths: null extra (hupu), empty url
// (weread) and empty hot_value (jianshu/ithome).
func TestParseHotBoardItemsTolerant(t *testing.T) {
	out := mustMap(t, `{
		"type": "hupu",
		"update_time": "2026-09-26T05:40:01.000Z",
		"list": [
			{"index": 1, "title": "冠军之心：足球生涯", "url": "https://bbs.hupu.com/search?q=test", "hot_value": "13427229", "extra": null},
			{"index": 2, "title": "偏跟山过不去", "url": "", "hot_value": "1391人在读", "extra": {"author": "[英]比尔·布莱森"}},
			{"index": 3, "title": "无热度条目", "url": "https://www.jianshu.com/p/abc", "hot_value": "", "extra": {}}
		]
	}`)
	resp, err := parseHotBoardItems(out)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(resp.Items) != 3 {
		t.Fatalf("len = %d want 3", len(resp.Items))
	}
	if got := resp.Items[0].Type; got != "" {
		t.Errorf("hupu extra=null should yield empty trend, got %q", got)
	}
	if got := resp.Items[1].URL; got != "" {
		t.Errorf("weread empty url not preserved as empty: %q", got)
	}
	if got := resp.Items[2].HotValue; got != "" {
		t.Errorf("empty hot_value expected, got %q", got)
	}
	for i := range resp.Items {
		if len(resp.Items[i].Raw) == 0 {
			t.Errorf("item %d raw field not preserved", i+1)
		}
	}
}

// TestHotRoundBoardDedupeAndFlag drives hotRound with an injected fetcher: dedupe
// keys carry the board prefix, the flat "board" field marks the source, and a
// repeated round for the same board publishes nothing.
func TestHotRoundBoardDedupeAndFlag(t *testing.T) {
	var published []map[string]any
	prevPub, prevFn := pubfn_, fetchHotBoardFn
	t.Cleanup(func() {
		pubfn_ = prevPub
		fetchHotBoardFn = prevFn
	})
	SetPublishInfo(func(v any) error {
		b, _ := json.Marshal(v)
		var m map[string]any
		if err := json.Unmarshal(b, &m); err != nil {
			t.Fatalf("published payload not a flat object: %v", err)
		}
		published = append(published, m)
		return nil
	})
	fetchHotBoardFn = func(board string) (*HotBoardResp, error) {
		return &HotBoardResp{
			Type:       board,
			UpdateTime: "2026-09-26T05:40:01.000Z",
			Items: []HotBoardItem{
				{Keyword: board + "-word", Rank: 1, HotValue: "100w",
					Raw: map[string]any{"title": "w", "hot_value": "100w"}},
			},
		}, nil
	}

	state := newState()
	hotRound(state, "hupu")
	if len(published) != 1 {
		t.Fatalf("first round published %d want 1", len(published))
	}
	if _, ok := state.Hotlist["hupu:hupu-word"]; !ok {
		t.Errorf("dedupe key missing board prefix; keys = %v", state.Hotlist)
	}
	if b, ok := published[0]["board"].(string); !ok || b != "hupu" {
		t.Errorf("flat board flag = %#v", published[0]["board"])
	}

	published = nil
	hotRound(state, "hupu")
	if len(published) != 0 {
		t.Errorf("second round on same board published %d want 0 (dedupe)", len(published))
	}

	hotRound(state, "csdn")
	if len(published) != 1 {
		t.Errorf("other board published %d want 1", len(published))
	}
	if _, ok := state.Hotlist["csdn:csdn-word"]; !ok {
		t.Errorf("csdn board key missing")
	}
	if _, ok := state.Hotlist["hupu:hupu-word"]; !ok {
		t.Errorf("hupu board key evicted unexpectedly")
	}
}

func TestParseNotifications(t *testing.T) {
	out := mustMap(t, `{
		"xhs_item": [
			{
				"id": "n1",
				"user": {"user_id": "u1", "nickname": "小明"},
				"text": "来啦来啦",
				"create_time": 1710000000,
				"unread": 1,
				"note": {"id": "note-1", "title": "标题A"}
			},
			{
				"id": "n2",
				"from_user": {"user_id": "u2", "nickname": "小红"},
				"text": "👍",
				"created_at": 1710000001,
				"read": true,
				"target": {"id": "note-2", "display_title": "标题B"}
			},
			{"id": ""}
		]
	}`)
	items := parseYouKind(out, KindMentions)
	if len(items) != 2 {
		t.Fatalf("len = %d want 2 (empty no-id item skipped)", len(items))
	}
	first := items[0]
	if first.ActorName != "小明" || first.NoteID != "note-1" || !first.Unread {
		t.Errorf("first = %+v", first)
	}
	if first.CreateTime != 1710000000 {
		t.Errorf("create_time = %d", first.CreateTime)
	}
	second := items[1]
	if second.ActorName != "小红" || second.NoteTitle != "标题B" || second.Unread {
		t.Errorf("second = %+v", second)
	}
	if second.ID != "n2" || second.Kind != KindMentions {
		t.Errorf("kind/id = %s/%s", second.Kind, second.ID)
	}
}

func TestParseYouMessageList(t *testing.T) {
	// Live /you stream shape (2026-09): data.message_list with id/score/time/
	// title + item_info + comment_info + top-level user_info. Fixture mirrors
	// a captured "赞了你的评论" likes event.
	out := mustMap(t, `{
		"cursor": 123, "has_more": true,
		"message_list": [
			{
				"comment_info": {"content": "这话说的，以后再也不会增加新的00后了[笑哭R]", "id": "687f3a2200000000190248cf", "like_count": 6385, "liked": false, "status": 0},
				"id": "7685193251355099166",
				"item_info": {
					"content": "我感觉全国的00后正在逐渐地减少了",
					"id": "687d8d690000000022031cf6",
					"type": "note_info",
					"user_info": {"nickname": "小红薯_", "userid": "5f66e3340000000001000513"}
				},
				"liked": false,
				"score": 7685193251355099000,
				"time": 1789348491,
				"title": "赞了你的评论",
				"type": "liked/comment",
				"user_info": {"nickname": "略略略", "userid": "626573ef000000001000ed94"}
			},
			{
				"id": "7523043924149161491",
				"time": 1751595159,
				"title": "开始关注你了",
				"type": "follow/you",
				"user": {"nickname": "小红薯68D01CEF", "userid": "66e02599000000001d03021c"}
			},
			{"id": "", "title": "", "type": "broken"}
		]
	}`)
	items := parseYouKind(out, KindLikes)
	if len(items) != 2 {
		t.Fatalf("len = %d want 2 (broken empty item skipped)", len(items))
	}
	first := items[0]
	if first.Kind != KindLikes || first.ID != "7685193251355099166" {
		t.Errorf("kind/id = %s/%s", first.Kind, first.ID)
	}
	if first.ActorName != "略略略" || first.ActorID != "626573ef000000001000ed94" {
		t.Errorf("actor = %+v", first)
	}
	if first.Text != "这话说的，以后再也不会增加新的00后了[笑哭R]" {
		t.Errorf("text = %q (wants the liked comment content)", first.Text)
	}
	if first.NoteID != "687d8d690000000022031cf6" {
		t.Errorf("note_id = %q (wants item_info.id)", first.NoteID)
	}
	if first.NoteTitle != "我感觉全国的00后正在逐渐地减少了" {
		t.Errorf("note_title = %q (wants item_info.content)", first.NoteTitle)
	}
	if first.CreateTime != 1789348491 {
		t.Errorf("create_time = %d (wants item time)", first.CreateTime)
	}
	second := items[1]
	if second.ActorName != "小红薯68D01CEF" || second.Text != "开始关注你了" {
		t.Errorf("second = %+v (connection shape)", second)
	}
}

func TestPruneState(t *testing.T) {
	s := &xhsState{
		Hotlist:       map[string]int64{"old": time.Now().Add(-100 * time.Hour).Unix()},
		Notifications: map[string]int64{"new": time.Now().Unix()},
	}
	pruneState(s, time.Now())
	if _, ok := s.Hotlist["old"]; ok {
		t.Error("old hotlist entry should be pruned")
	}
	if _, ok := s.Notifications["new"]; !ok {
		t.Error("fresh notification entry should survive")
	}
}

func TestStateRoundTrip(t *testing.T) {
	path := t.TempDir() + "/state.json"
	s := newState()
	s.Hotlist["a"] = 1000
	saveState(path, s)
	got := loadState(path)
	if got.Hotlist["a"] != 1000 {
		t.Errorf("hotlist a = %d", got.Hotlist["a"])
	}
	if got.Notifications == nil {
		t.Error("Notifications must not be nil after load")
	}
}

func TestRiskStateMachine(t *testing.T) {
	done := make(chan bool, 1)
	go func() {
		ok, jar := relayRisk(riskSignal{
			status: 461,
			headers: http.Header{
				"Verifytype": []string{"124"},
				"Verifyuuid": []string{"abc-def"},
			},
		}, map[string]string{"WebSession": "s", "webId": "w1"})
		if jar != nil {
			t.Errorf("relayRisk returned a jar on manual-verify success")
		}
		done <- ok
	}()

	var ch *riskChallenge
	deadline := time.Now().Add(2 * time.Second)
	for {
		var active bool
		ch, _, _, active = pendingRisk()
		if active {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("pendingRisk never armed")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if ch == nil || ch.verifyUUID != "abc-def" || ch.verifyType != "124" {
		t.Fatalf("challenge = %+v", ch)
	}

	clearRisk()
	select {
	case ok := <-done:
		if !ok {
			t.Error("relayRisk should return ok=true after clearRisk")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("relayRisk did not unblock after clearRisk")
	}
}

func TestRiskURLBuilding(t *testing.T) {
	ch := riskChallenge{status: 471, verifyType: "124", verifyUUID: "uu-id"}
	u := secondaryVerifyURLFor("rid-1", ch, "web-id-1")
	want := "https://www.xiaohongshu.com/web-login/qrcode-transfer?rid=rid-1&verifyUuid=uu-id&verifyBiz=471&verifyType=124&webid=web-id-1"
	if u != want {
		t.Errorf("qr url:\n got %s\nwant %s", u, want)
	}
}

func TestRiskChallengeParse(t *testing.T) {
	h := http.Header{}
	h.Set("VERIFYTYPE", "102")
	h.Set("verifyuuID", "x")
	c := parseRiskChallenge(471, h)
	if c.status != 471 || c.verifyType != "102" || c.verifyUUID != "x" {
		t.Errorf("challenge = %+v", c)
	}
	if got := c.recordLog(); got == "" {
		t.Error("recordLog empty")
	}
}

func TestCookieStoreLoadCapture(t *testing.T) {
	cs := newCookieStore()
	cs.load(map[string]string{"a1": "abc", "webId": "w"})
	if cs.get("a1") != "abc" {
		t.Errorf("load a1 = %q", cs.get("a1"))
	}
	h := http.Header{
		"Set-Cookie": []string{"name=x; Path=/; HttpOnly", "other=y"},
	}
	cs.captureCookies(h)
	if cs.get("name") != "x" || cs.get("other") != "y" {
		t.Errorf("captured: %v", cs.all())
	}
	all := cs.all()
	if all["a1"] != "abc" || all["webId"] != "w" {
		t.Errorf("all() merged badly: %v", all)
	}
}

// TestCaptureCookieMetaNamesOnly pins that expiry metadata is recorded per
// cookie name (Max-Age/Expires) and never carries the cookie value.
func TestCaptureCookieMetaNamesOnly(t *testing.T) {
	cs := newCookieStore()
	h := http.Header{"Set-Cookie": []string{
		"web_session=SECRET; Path=/; Max-Age=3600; HttpOnly",
		"websectiga=abc; Path=/; Max-Age=86400",
		"acw_tc=xyz; Path=/",
	}}
	cs.captureCookieMeta(h)
	if got := cs.expiry["web_session"]; !strings.Contains(got, "max-age 3600s") || strings.Contains(got, "SECRET") {
		t.Errorf("web_session expiry = %q", got)
	}
	if got := cs.expiry["websectiga"]; !strings.Contains(got, "max-age 86400s") {
		t.Errorf("websectiga expiry = %q", got)
	}
	if got := cs.expiry["acw_tc"]; got != "session cookie" {
		t.Errorf("acw_tc expiry = %q", got)
	}
	cs.del("websectiga")
	if _, ok := cs.expiry["websectiga"]; ok {
		t.Error("del must drop the expiry metadata too")
	}
}

func TestNumAsIntParities(t *testing.T) {
	if v, ok := numAsInt(float64(5)); !ok || v != 5 {
		t.Errorf("float64: %d/%v", v, ok)
	}
	if v, ok := numAsInt("42"); !ok || v != 42 {
		t.Errorf("string: %d/%v", v, ok)
	}
	if v, ok := numAsInt(int64(7)); !ok || v != 7 {
		t.Errorf("int64: %d/%v", v, ok)
	}
	if _, ok := numAsInt(map[string]any{}); ok {
		t.Error("map should not convert")
	}
}

func TestEnsureGuestSessionBypass(t *testing.T) {
	oldProbe := probeSession
	oldUI := startLoginUIFn
	defer func() {
		probeSession = oldProbe
		startLoginUIFn = oldUI
	}()
	uiSpy := 0
	probeSession = func() error { return nil }
	startLoginUIFn = func() (string, error) { uiSpy++; return "http://127.0.0.1:33099/", nil }

	s := client()
	s.opts.auth.mu.Lock()
	old := s.opts.auth.status
	s.opts.auth.status = authStatusGuest
	s.opts.auth.mu.Unlock()
	// AuthStatus() derives from the WebSession cookie, which a real guest
	// session (login/activate) also has.
	s.cookies.set(xhsWebSessionName, "guest-session")
	defer func() {
		s.opts.auth.mu.Lock()
		s.opts.auth.status = old
		s.opts.auth.mu.Unlock()
		s.cookies.set(xhsWebSessionName, "")
	}()

	reLoginMu.Lock()
	reLogin.nextAt = time.Time{}
	reLoginMu.Unlock()

	ensureSession(time.Now(), true)
	if uiSpy != 0 {
		t.Errorf("guest session should not schedule login, ui=%d", uiSpy)
	}
	reLoginMu.Lock()
	defer reLoginMu.Unlock()
	if !reLogin.nextAt.IsZero() {
		t.Errorf("guest session must leave the re-login cooldown cleared, nextAt=%s", reLogin.nextAt)
	}
}

func TestGuestWithNeedRealLoginOpensUI(t *testing.T) {
	oldProbe := probeSession
	oldUI := startLoginUIFn
	defer func() {
		probeSession = oldProbe
		startLoginUIFn = oldUI
	}()
	uiSpy := 0
	probeSession = func() error { return nil }
	startLoginUIFn = func() (string, error) { uiSpy++; return "http://127.0.0.1:33099/", nil }

	s := client()
	s.opts.auth.mu.Lock()
	old := s.opts.auth.status
	s.opts.auth.status = authStatusGuest
	s.opts.auth.mu.Unlock()
	s.cookies.set(xhsWebSessionName, "guest-session")
	defer func() {
		s.opts.auth.mu.Lock()
		s.opts.auth.status = old
		s.opts.auth.mu.Unlock()
		s.cookies.set(xhsWebSessionName, "")
	}()

	muClient.Lock()
	oldNotify, oldCollect := notifyOn, collectOn
	notifyOn = true
	collectOn = true
	muClient.Unlock()
	defer func() {
		muClient.Lock()
		notifyOn, collectOn = oldNotify, oldCollect
		muClient.Unlock()
	}()

	reLoginMu.Lock()
	reLogin.nextAt = time.Time{}
	reLoginMu.Unlock()

	ensureSession(time.Now(), true)
	if uiSpy == 0 {
		t.Error("guest session with a real login required must schedule the login UI")
	}
	reLoginMu.Lock()
	defer reLoginMu.Unlock()
	if reLogin.nextAt.IsZero() {
		t.Error("scheduled login must set the re-login cooldown")
	}
}

func TestReadyDowngradedToGuestWithNeedOpensUI(t *testing.T) {
	oldProbe := probeSession
	oldUI := startLoginUIFn
	defer func() {
		probeSession = oldProbe
		startLoginUIFn = oldUI
	}()
	uiSpy := 0
	// probeSession mirrors verifySession downgrading a stored "ready" session
	// (auth.json guest is loaded as ready) back to guest, returning nil.
	probeSession = func() error {
		s := client()
		s.opts.auth.mu.Lock()
		s.opts.auth.status = authStatusGuest
		s.opts.auth.mu.Unlock()
		return nil
	}
	startLoginUIFn = func() (string, error) { uiSpy++; return "http://127.0.0.1:33099/", nil }

	s := client()
	s.opts.auth.mu.Lock()
	old := s.opts.auth.status
	s.opts.auth.status = AuthStatusReady
	s.opts.auth.mu.Unlock()
	s.cookies.set(xhsWebSessionName, "guest-session")
	defer func() {
		s.opts.auth.mu.Lock()
		s.opts.auth.status = old
		s.opts.auth.mu.Unlock()
		s.cookies.set(xhsWebSessionName, "")
	}()

	muClient.Lock()
	oldNotify, oldCollect := notifyOn, collectOn
	notifyOn = true
	collectOn = true
	muClient.Unlock()
	defer func() {
		muClient.Lock()
		notifyOn, collectOn = oldNotify, oldCollect
		muClient.Unlock()
	}()

	reLoginMu.Lock()
	reLogin.nextAt = time.Time{}
	reLoginMu.Unlock()

	ensureSession(time.Now(), true)
	if uiSpy == 0 {
		t.Error("ready session downgraded to guest with a real login required must open the login UI")
	}
	reLoginMu.Lock()
	defer reLoginMu.Unlock()
	if reLogin.nextAt.IsZero() {
		t.Error("scheduled login must set the re-login cooldown")
	}
}

func TestEmptyWithGuestOnlyMintsNoUI(t *testing.T) {
	oldUI := startLoginUIFn
	oldGuest := ensureGuest
	defer func() {
		startLoginUIFn = oldUI
		ensureGuest = oldGuest
	}()
	uiSpy := 0
	guestSpy := 0
	startLoginUIFn = func() (string, error) { uiSpy++; return "http://127.0.0.1:33099/", nil }
	ensureGuest = func() { guestSpy++ }

	s := client()
	s.opts.auth.mu.Lock()
	old := s.opts.auth.status
	s.opts.auth.mu.Unlock()
	s.cookies.set(xhsWebSessionName, "") // AuthStatus() becomes empty without web_session
	defer func() {
		s.opts.auth.mu.Lock()
		s.opts.auth.status = old
		s.opts.auth.mu.Unlock()
		s.cookies.set(xhsWebSessionName, "")
	}()

	muClient.Lock()
	oldNotify, oldCollect := notifyOn, collectOn
	notifyOn = false
	collectOn = false
	muClient.Unlock()
	defer func() {
		muClient.Lock()
		notifyOn, collectOn = oldNotify, oldCollect
		muClient.Unlock()
	}()

	reLoginMu.Lock()
	reLogin.nextAt = time.Time{}
	reLoginMu.Unlock()

	ensureSession(time.Now(), true)
	if guestSpy == 0 {
		t.Error("empty status without a real-login feed must mint a guest session")
	}
	if uiSpy != 0 {
		t.Errorf("guest-only run must not open the login UI, ui=%d", uiSpy)
	}
}

func TestIsSessionErrUsesErrorsIs(t *testing.T) {
	if !isSessionErr(fmt.Errorf("xhs: hotlist: %w", ErrNotLoggedIn)) {
		t.Fatal("wrapped ErrNotLoggedIn must be recognized as a session error")
	}
	if isSessionErr(errors.New("boom")) {
		t.Fatal("unrelated error must not be a session error")
	}
}

func TestIsSessionErrMatchesRejectedText(t *testing.T) {
	cases := []struct {
		err  error
		want bool
	}{
		{fmt.Errorf("xhs: api code -100: 未登录"), true},
		{errors.New("xhs: unread_count: 未登录"), true},
		// A bare http 403 is risk control / rate limiting, not a session death
		// signal: the response body must carry not-logged-in markers (the new
		// isHttpAuthErr policy). Plain text alone must not kill the session.
		{errors.New("xhs: http 403"), false},
		{errors.New(`xhs: http 403 {"code":-100,"msg":"未登录"}`), true},
		{errors.New("xhs: bad json: invalid character '<'"), false},
		{errors.New("xhs: upstream down"), false},
		{nil, false},
	}
	for _, tc := range cases {
		if got := isSessionErr(tc.err); got != tc.want {
			t.Fatalf("isSessionErr(%v)=%v, want %v", tc.err, got, tc.want)
		}
	}
}

func TestFeedAllowed(t *testing.T) {
	if !feedAllowed(AuthStatusReady, true) {
		t.Error("notify must run when ready")
	}
	if feedAllowed(authStatusGuest, true) {
		t.Error("notify must not run on a guest session")
	}
	if feedAllowed(AuthStatusEmpty, true) {
		t.Error("notify must not run without a session")
	}
	if !feedAllowed(AuthStatusReady, false) {
		t.Error("hot must run when ready")
	}
	if !feedAllowed(authStatusGuest, false) {
		t.Error("hot must run on a guest session")
	}
	if !feedAllowed(AuthStatusInvalid, false) {
		t.Error("hot must run on an invalid session (anonymous aggregator)")
	}
	if !feedAllowed(AuthStatusEmpty, false) {
		t.Error("hot must run without a session (anonymous aggregator)")
	}
}

func TestReloginDue(t *testing.T) {
	reLoginMu.Lock()
	reLogin.nextAt = time.Time{}
	reLoginMu.Unlock()
	defer func() {
		reLoginMu.Lock()
		reLogin.nextAt = time.Time{}
		reLoginMu.Unlock()
	}()

	now := time.Date(2026, 9, 9, 12, 0, 0, 0, time.UTC)
	if !reloginDue(now) {
		t.Fatal("zero nextAt should be due")
	}
	reLoginMu.Lock()
	reLogin.nextAt = now.Add(30 * time.Second)
	reLoginMu.Unlock()
	if reloginDue(now) {
		t.Fatal("cooldown not elapsed should not be due")
	}
	if !reloginDue(now.Add(31 * time.Second)) {
		t.Fatal("elapsed cooldown should be due")
	}
}

func TestLooksHTML(t *testing.T) {
	cases := []struct {
		body string
		want bool
	}{
		{"", false},
		{"{}", false},
		{`{"code":0}`, false},
		{"<html>", true},
		{"<!doctype html>", true},
		{"  <div>x</div>", true},
	}
	for _, tc := range cases {
		if got := looksHTML([]byte(tc.body)); got != tc.want {
			t.Fatalf("looksHTML(%q)=%v, want %v", tc.body, got, tc.want)
		}
	}
}

// stubRT answers HTTP without a network.
type stubRT func(*http.Request) (*http.Response, error)

func (f stubRT) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestVerifySessionRiskKeepsStatus(t *testing.T) {
	old := session
	sessionMu.Lock()
	session = old
	if session == nil {
		session = newXHSClient(clientOptions{})
	}
	s := session
	sessionMu.Unlock()
	defer func() {
		sessionMu.Lock()
		session = old
		sessionMu.Unlock()
	}()

	s.http = &http.Client{Transport: stubRT(func(r *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: httpStatusRisk,
			Header:     make(http.Header),
			Body:       io.NopCloser(bytes.NewReader([]byte("{}"))),
			Request:    r,
		}, nil
	})}
	s.cookies.set(xhsWebSessionName, "dead")
	s.opts.auth.mu.Lock()
	s.opts.auth.status = AuthStatusReady
	s.opts.auth.mu.Unlock()

	err := verifySession()
	if !errors.Is(err, ErrRiskControl) {
		t.Fatalf("err=%v, want ErrRiskControl", err)
	}
	if got := AuthStatus(); got != AuthStatusReady {
		t.Fatalf("a 461 challenge must keep the session status, got %q", got)
	}
}

// TestAuthDiagRingTrimAndNoSecrets pins the diagnostic ring: it keeps the last
// authDiagMaxEvents entries, persists them, and never writes cookie values.
func TestAuthDiagRingTrimAndNoSecrets(t *testing.T) {
	oldPath, oldRing := authDiagPathFn, authDiagRing
	t.Cleanup(func() {
		authDiagPathFn = oldPath
		authDiagRing = oldRing
	})

	oldSession := session
	sessionMu.Lock()
	if session == nil {
		session = newXHSClient(clientOptions{})
	}
	s := session
	sessionMu.Unlock()
	s.cookies.set("web_session", "SECRETVALUE")
	t.Cleanup(func() {
		s.cookies.del("web_session")
		sessionMu.Lock()
		session = oldSession
		sessionMu.Unlock()
	})

	path := t.TempDir() + "/diag.json"
	authDiagPathFn = func() string { return path }
	authDiagRing = nil

	for i := 0; i < authDiagMaxEvents+5; i++ {
		recordAuthDiag(newAuthDiagEvent(fmt.Sprintf("ev%d", i), "", 0, errors.New("boom"), "", ""))
	}

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("diag file: %v", err)
	}
	if strings.Contains(string(data), "SECRETVALUE") {
		t.Fatal("diagnostic file must never contain cookie values")
	}
	var f authDiagFileJSON
	if err := json.Unmarshal(data, &f); err != nil {
		t.Fatalf("diag json: %v", err)
	}
	if len(f.Events) != authDiagMaxEvents {
		t.Fatalf("ring persisted %d events, want %d", len(f.Events), authDiagMaxEvents)
	}
	if f.Events[0].Source != "ev5" {
		t.Errorf("oldest event = %q, want ev5 (ring must drop the oldest)", f.Events[0].Source)
	}
}

// TestWatchedCookieRotationPersists pins the renewal persistence: a rotated
// session/WAF cookie writes the jar, a high-churn cookie (acw_tc) does not.
func TestWatchedCookieRotationPersists(t *testing.T) {
	dir := t.TempDir()
	oldPath := authFilePathFn
	authFilePathFn = func() string { return dir + "/xhs-auth.json" }
	t.Cleanup(func() { authFilePathFn = oldPath })

	setCookie := ""
	c := newXHSClient(clientOptions{})
	c.http = &http.Client{Transport: stubRT(func(r *http.Request) (*http.Response, error) {
		h := make(http.Header)
		if setCookie != "" {
			h.Set("Set-Cookie", setCookie)
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     h,
			Body:       io.NopCloser(strings.NewReader(`{"code":0,"data":{}}`)),
			Request:    r,
		}, nil
	})}
	c.cookies.set("a1", generateA1())
	c.cookies.set("web_session", "old")

	setCookie = "acw_tc=xyz; Path=/"
	if _, _, err := c.getJSON("/api/sns/web/v2/user/me", nil); err != nil {
		t.Fatalf("acw_tc request: %v", err)
	}
	if _, err := os.Stat(authFilePathFn()); err == nil {
		t.Fatal("high-churn acw_tc must not write the auth file")
	}

	setCookie = "web_session=rotated; Path=/"
	if _, _, err := c.getJSON("/api/sns/web/v2/user/me", nil); err != nil {
		t.Fatalf("web_session request: %v", err)
	}
	data, err := os.ReadFile(authFilePathFn())
	if err != nil {
		t.Fatalf("auth file not written on web_session rotation: %v", err)
	}
	if !strings.Contains(string(data), "rotated") {
		t.Errorf("auth file misses the rotated session: %s", data)
	}
}

// TestRiskResolutionPersistsJar pins that a resolved 461 challenge saves the
// jar even when no watched cookie rotated (manual verification path).
func TestRiskResolutionPersistsJar(t *testing.T) {
	dir := t.TempDir()
	oldPath := authFilePathFn
	authFilePathFn = func() string { return dir + "/xhs-auth.json" }
	t.Cleanup(func() { authFilePathFn = oldPath })

	calls := 0
	c := newXHSClient(clientOptions{onRisk: func(sig riskSignal, cookies map[string]string) (bool, map[string]string) {
		return true, nil
	}})
	c.http = &http.Client{Transport: stubRT(func(r *http.Request) (*http.Response, error) {
		calls++
		status := httpStatusRisk
		body := "{}"
		if calls > 1 {
			status = http.StatusOK
			body = `{"code":0,"data":{}}`
		}
		return &http.Response{
			StatusCode: status,
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader(body)),
			Request:    r,
		}, nil
	})}
	c.cookies.set("a1", generateA1())
	if _, _, err := c.getJSON("/api/sns/web/v2/user/me", nil); err != nil {
		t.Fatalf("getJSON: %v", err)
	}
	if _, err := os.Stat(authFilePathFn()); err != nil {
		t.Fatalf("resolved risk must persist the jar: %v", err)
	}
}

// TestWarmupPersistOnlyWithSession pins the warmup gate: anonymous warmup
// must not create an auth file, a logged-in one must persist.
func TestWarmupPersistOnlyWithSession(t *testing.T) {
	dir := t.TempDir()
	oldPath := authFilePathFn
	authFilePathFn = func() string { return dir + "/xhs-auth.json" }
	t.Cleanup(func() { authFilePathFn = oldPath })

	c := newXHSClient(clientOptions{})
	persistWarmupJar(c)
	if _, err := os.Stat(authFilePathFn()); err == nil {
		t.Fatal("anonymous warmup must not create the auth file")
	}
	c.cookies.set("web_session", "s")
	persistWarmupJar(c)
	if _, err := os.Stat(authFilePathFn()); err != nil {
		t.Fatalf("logged-in warmup must persist: %v", err)
	}
}

// TestSetSessionCookiesSyncsAlias pins that one login session is stored
// under both the server cookie name and the local marker.
func TestSetSessionCookiesSyncsAlias(t *testing.T) {
	old := session
	sessionMu.Lock()
	if session == nil {
		session = newXHSClient(clientOptions{})
	}
	s := session
	sessionMu.Unlock()
	defer func() {
		sessionMu.Lock()
		session = old
		sessionMu.Unlock()
	}()

	setSessionCookies("new-sess", "new-sec")
	if got := s.cookies.get("web_session"); got != "new-sess" {
		t.Fatalf("web_session = %q", got)
	}
	if got := s.cookies.get(xhsWebSessionName); got != "new-sess" {
		t.Fatalf("WebSession = %q", got)
	}
	if got := s.cookies.get(webSessionSecCookie); got != "new-sec" {
		t.Fatalf("web_session_sec = %q", got)
	}
	s.cookies.set(webSessionSecCookie, "old-sec")
	setSessionCookies("newer", "")
	if got := s.cookies.get(webSessionSecCookie); got != "" {
		t.Fatalf("empty sec must clear web_session_sec, got %q", got)
	}
}

// TestDecodeEmptyBodyError pins the diagnostic message for an empty API body.
func TestDecodeEmptyBodyError(t *testing.T) {
	if _, _, err := decodeXHSPayload(nil, http.StatusOK); err == nil || !strings.Contains(err.Error(), "empty body") {
		t.Fatalf("err = %v, want empty-body context", err)
	}
}

// TestVerifySessionRetriesEmptyBody pins the single delayed retry: an empty
// 200 from /user/me must not discard a freshly logged-in session.
func TestVerifySessionRetriesEmptyBody(t *testing.T) {
	old := session
	sessionMu.Lock()
	if session == nil {
		session = newXHSClient(clientOptions{})
	}
	s := session
	sessionMu.Unlock()
	defer func() {
		sessionMu.Lock()
		session = old
		sessionMu.Unlock()
	}()

	calls := 0
	s.http = &http.Client{Transport: stubRT(func(r *http.Request) (*http.Response, error) {
		calls++
		body := ""
		if calls > 1 {
			body = `{"code":0,"data":{"nickname":"u1","user_id":"id1"}}`
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader(body)),
			Request:    r,
		}, nil
	})}
	s.cookies.set(xhsWebSessionName, "sess")
	oldDelay := verifyRetryDelay
	verifyRetryDelay = 0
	defer func() { verifyRetryDelay = oldDelay }()
	if err := verifySession(); err != nil {
		t.Fatalf("verifySession: %v", err)
	}
	if calls != 2 {
		t.Fatalf("calls = %d, want 2 (one retry)", calls)
	}
}

// TestDebugSnapshotRedactsCookies pins that /api/debug never leaks a cookie
// value: the page copies the snapshot for issue reports.
func TestDebugSnapshotRedactsCookies(t *testing.T) {
	old := session
	sessionMu.Lock()
	if session == nil {
		session = newXHSClient(clientOptions{})
	}
	s := session
	sessionMu.Unlock()
	defer func() {
		sessionMu.Lock()
		session = old
		sessionMu.Unlock()
	}()

	const secret = "SUPERSECRETSESSIONVALUE"
	s.cookies.set("web_session", secret)
	t.Cleanup(func() { s.cookies.del("web_session") })

	snap := buildDebugSnapshot(nil)
	if got := snap.Cookies["web_session"]; !strings.Contains(got, "***") || strings.Contains(got, secret) {
		t.Fatalf("web_session summary = %q", got)
	}
	if snap.GoVersion == "" {
		t.Fatal("go_version missing")
	}
	b, err := json.Marshal(snap)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), secret) {
		t.Fatal("debug snapshot leaked the cookie value")
	}
}

// TestLoginPageES5 keeps the embedded login page on ES5: Opera 12.16
// (Presto/Carakan) fails to parse the whole script block on ES6 syntax.
func TestLoginPageES5(t *testing.T) {
	for _, b := range []string{"=>", "async ", "await ", "fetch(", "classList.toggle("} {
		if strings.Contains(loginPageHTML, b) {
			t.Errorf("login page uses ES6+ construct %q; Opera 12.16/Presto does not support it", b)
		}
	}
	if regexp.MustCompile(`\b(let|const)\s`).MatchString(loginPageHTML) {
		t.Error("login page uses ES6 let/const; Opera 12.16/Presto does not support it")
	}
}

// TestCookieHeaderDropsLegacyAlias pins the wire cookie set: the legacy
// local alias must never be sent (a real browser has only web_session).
func TestCookieHeaderDropsLegacyAlias(t *testing.T) {
	c := newXHSClient(clientOptions{})
	c.cookies.set("a1", "aa")
	c.cookies.set(xhsWebSessionName, "sess")
	c.cookies.set(legacyWebSessionAlias, "sess")
	h := c.cookieHeader()
	if strings.Contains(h, legacyWebSessionAlias+"=") {
		t.Fatalf("Cookie = %q, legacy alias must not be sent", h)
	}
	if !strings.Contains(h, xhsWebSessionName+"=sess") {
		t.Fatalf("Cookie = %q, want web_session", h)
	}
}

// TestNewClientSurfacesRedirects pins the no-redirect policy: a 3xx is an
// anomaly that must be reported with its Location, not silently followed.
func TestNewClientSurfacesRedirects(t *testing.T) {
	c := newXHSClient(clientOptions{})
	plain, ok := c.http.(*http.Client)
	if !ok {
		t.Skip("TLS_CLIENT enabled in this environment")
	}
	calls := 0
	plain.Transport = stubRT(func(r *http.Request) (*http.Response, error) {
		calls++
		h := make(http.Header)
		h.Set("Location", "https://www.xiaohongshu.com/mobile/login")
		return &http.Response{StatusCode: http.StatusFound, Header: h, Body: io.NopCloser(strings.NewReader("")), Request: r}, nil
	})
	c.cookies.set("a1", generateA1())
	_, _, err := c.getJSON("/api/sns/web/v2/user/me", nil)
	if err == nil || !strings.Contains(err.Error(), "mobile/login") {
		t.Fatalf("err = %v, want the redirect Location", err)
	}
	if calls != 1 {
		t.Fatalf("calls = %d, want 1 (redirect must not be followed)", calls)
	}
}

// TestDoSignedEmptyBodyContext pins the empty-200 diagnostic: the error must
// carry the response headers so the next report is actionable.
func TestDoSignedEmptyBodyContext(t *testing.T) {
	c := newXHSClient(clientOptions{})
	c.http = &http.Client{Transport: stubRT(func(r *http.Request) (*http.Response, error) {
		h := make(http.Header)
		h.Set("Content-Type", "text/html; charset=utf-8")
		h.Set("Content-Encoding", "gzip")
		return &http.Response{StatusCode: http.StatusOK, Header: h, Body: io.NopCloser(strings.NewReader("")), Request: r}, nil
	})}
	c.cookies.set("a1", generateA1())
	_, _, err := c.getJSON("/api/sns/web/v2/user/me", nil)
	if err == nil || !strings.Contains(err.Error(), `ct="text/html; charset=utf-8"`) || !strings.Contains(err.Error(), `enc="gzip"`) {
		t.Fatalf("err = %v, want content-type/encoding context", err)
	}
}

// TestProbeIdentityFallback pins the dual endpoint: a 404 on selfinfo retries
// /user/me, a risk challenge does not.
func TestProbeIdentityFallback(t *testing.T) {
	c := newXHSClient(clientOptions{})
	var urls []string
	c.http = &http.Client{Transport: stubRT(func(r *http.Request) (*http.Response, error) {
		urls = append(urls, r.URL.Path)
		if r.URL.Path == selfInfoURL {
			return &http.Response{StatusCode: http.StatusNotFound, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("")), Request: r}, nil
		}
		return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"code":0,"data":{"nickname":"u"}}`)), Request: r}, nil
	})}
	c.cookies.set("a1", generateA1())
	out, _, err := probeIdentity(c)
	if err != nil || out["nickname"] != "u" {
		t.Fatalf("out=%v err=%v", out, err)
	}
	if len(urls) != 2 || urls[0] != selfInfoURL || urls[1] != loginStatusURL {
		t.Fatalf("urls = %v", urls)
	}
}

func TestProbeIdentityRiskNoFallback(t *testing.T) {
	c := newXHSClient(clientOptions{})
	var urls []string
	c.http = &http.Client{Transport: stubRT(func(r *http.Request) (*http.Response, error) {
		urls = append(urls, r.URL.Path)
		return &http.Response{StatusCode: httpStatusRisk, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{}`)), Request: r}, nil
	})}
	c.cookies.set("a1", generateA1())
	_, status, err := probeIdentity(c)
	if err == nil || status != httpStatusRisk {
		t.Fatalf("status=%d err=%v", status, err)
	}
	if len(urls) != 1 || urls[0] != selfInfoURL {
		t.Fatalf("urls = %v, want only selfinfo", urls)
	}
}

// TestAbsorbHomepageMergesCookies pins the post-login navigation: Set-Cookie
// is merged into the jar and existing cookies survive.
func TestAbsorbHomepageMergesCookies(t *testing.T) {
	old := hc
	defer func() { hc = old }()
	hc = &http.Client{Transport: stubRT(func(r *http.Request) (*http.Response, error) {
		h := make(http.Header)
		h.Add("Set-Cookie", "gid=abc; Path=/")
		h.Add("Set-Cookie", "websectiga=def; Path=/")
		return &http.Response{StatusCode: http.StatusOK, Header: h, Body: io.NopCloser(strings.NewReader("<html>")), Request: r}, nil
	})}
	c := newXHSClient(clientOptions{})
	c.cookies.set("a1", "keep")
	if n := absorbHomepage(c); n != 2 {
		t.Fatalf("absorbed = %d, want 2", n)
	}
	if c.cookies.get("gid") != "abc" || c.cookies.get("websectiga") != "def" {
		t.Fatalf("jar = %v", c.cookies.all())
	}
	if c.cookies.get("a1") != "keep" {
		t.Fatal("merge must not drop existing cookies")
	}
}

// TestHumanWarmupSequence pins the human order after login: home page, pause,
// feed, pause, feed. No polling interval is involved.
func TestHumanWarmupSequence(t *testing.T) {
	oldHome, oldFeed, oldPause := absorbHomepageFn, fetchHomefeedFn, humanPauseFn
	defer func() { absorbHomepageFn, fetchHomefeedFn, humanPauseFn = oldHome, oldFeed, oldPause }()
	t.Setenv("XHS_DISABLE_WARMUP", "")
	var steps []string
	absorbHomepageFn = func(c *xhsClient) int { steps = append(steps, "home"); return 3 }
	fetchHomefeedFn = func(cat string) (*HomefeedResp, error) { steps = append(steps, "feed"); return &HomefeedResp{}, nil }
	humanPauseFn = func(min, max time.Duration) { steps = append(steps, "pause") }
	humanWarmup(newXHSClient(clientOptions{}))
	if got, want := strings.Join(steps, ","), "home,pause,feed,pause,feed"; got != want {
		t.Fatalf("steps = %s, want %s", got, want)
	}
}

func TestHumanWarmupDisabled(t *testing.T) {
	t.Setenv("XHS_DISABLE_WARMUP", "1")
	oldHome := absorbHomepageFn
	defer func() { absorbHomepageFn = oldHome }()
	called := false
	absorbHomepageFn = func(c *xhsClient) int { called = true; return 0 }
	humanWarmup(newXHSClient(clientOptions{}))
	if called {
		t.Fatal("warmup must be skipped when XHS_DISABLE_WARMUP is set")
	}
}

// TestLegacyCookiesNotSent pins that non-browser leftovers never reach the
// wire even when they are still in the jar.
func TestLegacyCookiesNotSent(t *testing.T) {
	c := newXHSClient(clientOptions{})
	for _, n := range legacyCookies {
		c.cookies.set(n, "leftover")
	}
	c.cookies.set("a1", "aa")
	h := c.cookieHeader()
	for _, n := range legacyCookies {
		if strings.Contains(h, n+"=") {
			t.Errorf("legacy cookie %s sent: %q", n, h)
		}
	}
	if !strings.Contains(h, "a1=aa") {
		t.Fatalf("Cookie = %q, want a1 kept", h)
	}
}

// TestLoadAuthDropsLegacyCookies pins the cleanup of old jars that still carry
// the alias and last_web_session.
func TestLoadAuthDropsLegacyCookies(t *testing.T) {
	dir := t.TempDir()
	old := authFilePathFn
	authFilePathFn = func() string { return dir + "/xhs-auth.json" }
	defer func() { authFilePathFn = old }()
	jar := `{"cookies":{"web_session":"s","WebSession":"s","last_web_session":"old","a1":"aa"},"status":"ready"}`
	if err := os.WriteFile(authFilePathFn(), []byte(jar), 0600); err != nil {
		t.Fatal(err)
	}
	c := newXHSClient(clientOptions{})
	loadAuthInto(c)
	for _, n := range legacyCookies {
		if got := c.cookies.get(n); got != "" {
			t.Fatalf("%s = %q, want dropped", n, got)
		}
	}
	if got := c.cookies.get(xhsWebSessionName); got != "s" {
		t.Fatalf("web_session = %q, want s", got)
	}
}

// TestWarmupThrottledButRefreshesMissingCookie pins the warmup policy: repeat
// calls are throttled while the fingerprint cookies are fresh, but a missing
// one forces a refresh.
func TestWarmupThrottledButRefreshesMissingCookie(t *testing.T) {
	oldHC := hc
	defer func() { hc = oldHC }()
	calls := 0
	hc = &http.Client{Transport: stubRT(func(r *http.Request) (*http.Response, error) {
		calls++
		h := make(http.Header)
		h.Add("Set-Cookie", "websectiga=v; Path=/")
		h.Add("Set-Cookie", "sec_poison_id=p; Path=/")
		return &http.Response{StatusCode: http.StatusOK, Header: h, Body: io.NopCloser(strings.NewReader("<html>")), Request: r}, nil
	})}
	warmupMu.Lock()
	oldAt := lastWarmupAt
	lastWarmupAt = time.Time{}
	warmupMu.Unlock()
	defer func() {
		warmupMu.Lock()
		lastWarmupAt = oldAt
		warmupMu.Unlock()
	}()
	t.Setenv("XHS_DISABLE_WARMUP", "")

	c := newXHSClient(clientOptions{})
	warmupVisitor(c)
	warmupVisitor(c) // throttled: cookies present, warmup just ran
	if calls != 1 {
		t.Fatalf("calls = %d, want 1 (throttled)", calls)
	}
	c.cookies.del("websectiga")
	warmupVisitor(c) // missing fingerprint cookie forces a refresh
	if calls != 2 {
		t.Fatalf("calls = %d, want 2 (refresh on missing cookie)", calls)
	}
}

// TestPhoneSendCodeSurfacesThrottle pins that a throttled send_code is an
// error, not a silent success: the UI must not claim the SMS was sent.
func TestPhoneSendCodeSurfacesThrottle(t *testing.T) {
	old := session
	sessionMu.Lock()
	if session == nil {
		session = newXHSClient(clientOptions{})
	}
	s := session
	sessionMu.Unlock()
	defer func() {
		sessionMu.Lock()
		session = old
		sessionMu.Unlock()
	}()

	s.http = &http.Client{Transport: stubRT(func(r *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusUnauthorized,
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader(`{"code":-1,"msg":"frequent"}`)),
			Request:    r,
		}, nil
	})}
	s.cookies.set("a1", generateA1())
	if err := phoneSendCode("13800138000", "86"); err == nil {
		t.Fatal("a throttled send_code must not be reported as success")
	}
}

// TestProbeIdentityCounterFallback pins the third probe: when both identity
// endpoints are soft-blocked but the unread counter answers, the session is
// alive and the stored user is kept.
func TestProbeIdentityCounterFallback(t *testing.T) {
	c := newXHSClient(clientOptions{})
	var urls []string
	c.http = &http.Client{Transport: stubRT(func(r *http.Request) (*http.Response, error) {
		urls = append(urls, r.URL.Path)
		if r.URL.Path == unreadCountURL {
			return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"code":0,"data":{"unread_count":3}}`)), Request: r}, nil
		}
		return &http.Response{StatusCode: http.StatusNotFound, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("")), Request: r}, nil
	})}
	c.cookies.set("a1", generateA1())
	out, _, err := probeIdentity(c)
	if err != nil {
		t.Fatalf("err = %v", err)
	}
	if len(out) != 0 {
		t.Fatalf("out = %v, want empty identity", out)
	}
	want := []string{selfInfoURL, loginStatusURL, unreadCountURL}
	if strings.Join(urls, ",") != strings.Join(want, ",") {
		t.Fatalf("urls = %v, want %v", urls, want)
	}
}

// TestSetSessionCookiesRecordsDelta pins the diagnostic: a login records the
// cookie names it refreshed (never their values).
func TestSetSessionCookiesRecordsDelta(t *testing.T) {
	old := session
	sessionMu.Lock()
	if session == nil {
		session = newXHSClient(clientOptions{})
	}
	sessionMu.Unlock()
	defer func() {
		sessionMu.Lock()
		session = old
		sessionMu.Unlock()
	}()
	setSessionCookies("delta-sess", "delta-sec")
	events := loadAuthDiag(authDiagPathFn())
	found := false
	for _, e := range events {
		if e.Source == "login_cookies" && strings.Contains(e.Err, "web_session") {
			found = true
		}
	}
	if !found {
		t.Fatalf("login cookie delta not recorded (events=%d)", len(events))
	}
}

func TestMarkSessionInvalidClearsCookie(t *testing.T) {
	old := session
	sessionMu.Lock()
	session = nil
	sessionMu.Unlock()
	defer func() {
		sessionMu.Lock()
		session = old
		sessionMu.Unlock()
	}()

	c := client()
	c.cookies.set(xhsWebSessionName, "dead")
	c.cookies.set("web_session", "dead")
	c.cookies.set(webSessionSecCookie, "dead-sec")
	authMu.Lock()
	lastAuthErr = nil
	authMu.Unlock()

	markSessionInvalid(errors.New("xhs: rejected"))

	for _, name := range []string{xhsWebSessionName, "web_session", webSessionSecCookie} {
		if got := c.cookies.get(name); got != "" {
			t.Fatalf("dead %s must be dropped from the jar, got %q", name, got)
		}
	}
	if got := AuthStatus(); got != AuthStatusEmpty {
		t.Fatalf("AuthStatus=%q, want empty (cookie dropped)", got)
	}
	if got := LastAuthErr(); got == nil {
		t.Fatal("rejection reason should be recorded")
	}
}

// TestUIAddrUsable pins the "invalid login link" guard: only a real bound
// loopback address with a non-zero port is acceptable.
func TestUIAddrUsable(t *testing.T) {
	cases := []struct {
		addr string
		ok   bool
	}{
		{"", false},
		{"127.0.0.1:0", false},
		{"127.0.0.1", false},
		{":33099", false},
		{"localhost:33099", false},
		{"127.0.0.1:33099", true},
	}
	for _, c := range cases {
		if got := uiAddrUsable(c.addr); got != c.ok {
			t.Fatalf("uiAddrUsable(%q)=%v want %v", c.addr, got, c.ok)
		}
	}
}

// urlRecorder is a RoundTripper that captures outgoing request URLs and Cookie
// headers.
type urlRecorder struct {
	mu      sync.Mutex
	urls    []*url.URL
	cookies []string
	bodies  []string
}

func (r *urlRecorder) RoundTrip(req *http.Request) (*http.Response, error) {
	r.mu.Lock()
	r.urls = append(r.urls, req.URL)
	r.cookies = append(r.cookies, req.Header.Get("Cookie"))
	var bodyText string
	if req.Body != nil {
		b, _ := io.ReadAll(req.Body)
		bodyText = string(b)
		req.Body = io.NopCloser(bytes.NewReader(b))
	}
	r.bodies = append(r.bodies, bodyText)
	r.mu.Unlock()
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     make(http.Header),
		Body:       io.NopCloser(bytes.NewBufferString(`{"code":0,"data":{}}`)),
		Request:    req,
	}, nil
}

// TestSignedURLCarriesRealPath is a regression test: getJSONOpts/postJSONOpts
// must forward the caller's uri (and GET params) into the signed request.
// Dropping them sent every request to the bare host root (nginx HTML reply,
// "bad json", throttling).
func TestSignedURLCarriesRealPath(t *testing.T) {
	rec := &urlRecorder{}
	c := newXHSClient(clientOptions{})
	c.http = &http.Client{Transport: rec}
	c.cookies.set("a1", generateA1())

	if _, _, err := c.getJSON("/api/sns/web/v2/user/me", []kvParam{{key: "num", val: "50"}}); err != nil {
		t.Fatalf("getJSON: %v", err)
	}
	if _, _, err := c.postJSONOpts(loginCodeURL, nil, phoneSignOpts()); err != nil {
		t.Fatalf("postJSONOpts: %v", err)
	}

	rec.mu.Lock()
	defer rec.mu.Unlock()
	if len(rec.urls) != 2 {
		t.Fatalf("got %d requests, want 2", len(rec.urls))
	}
	getURL := rec.urls[0]
	if getURL.Path != "/api/sns/web/v2/user/me" {
		t.Errorf("GET path = %q want /api/sns/web/v2/user/me", getURL.Path)
	}
	if got := getURL.Query().Get("num"); got != "50" {
		t.Errorf("GET num = %q want 50", got)
	}
	if postURL := rec.urls[1]; postURL.Path != loginCodeURL {
		t.Errorf("POST path = %q want %s", postURL.Path, loginCodeURL)
	}
}

// TestQueryOrderMatchesSignedContent is a regression test for HTTP 406 on
// multi-param GETs: the wire query must be byte-identical (same order, same
// escaping) to the content the signature hashes. url.Values.Encode re-sorts
// keys alphabetically, which broke send_code/check_code/qr_status.
func TestQueryOrderMatchesSignedContent(t *testing.T) {
	params := []kvParam{{key: "phone", val: "13800138000"}, {key: "zone", val: "86"}, {key: "type", val: "login"}}
	const uri = "/api/sns/web/v2/login/send_code"
	const want = "phone=13800138000&zone=86&type=login"

	wire := buildURL(xhsAPIHost+uri, params)
	if !strings.HasSuffix(wire, "?"+want) {
		t.Errorf("wire URL = %q, want suffix ?%s (kvParam order preserved)", wire, want)
	}
	if !strings.HasPrefix(wire, xhsAPIHost) {
		t.Errorf("wire URL = %q, want prefix %q", wire, xhsAPIHost)
	}
	if signed := buildContentString("GET", uri, params, ""); signed != uri+"?"+want {
		t.Errorf("signed content = %q, want %q", signed, uri+"?"+want)
	}
}

// TestSignedQueryOrderIsRaw verifies a real signed GET request carries the
// query exactly as signed (order preserved, not re-sorted by encoding).
func TestSignedQueryOrderIsRaw(t *testing.T) {
	rec := &urlRecorder{}
	c := newXHSClient(clientOptions{})
	c.http = &http.Client{Transport: rec}
	c.cookies.set("a1", generateA1())

	params := []kvParam{{key: "phone", val: "13800138000"}, {key: "zone", val: "86"}, {key: "type", val: "login"}}
	if _, _, err := c.getJSONOpts("/api/sns/web/v2/login/send_code", params, phoneSignOpts()); err != nil {
		t.Fatalf("getJSONOpts: %v", err)
	}

	rec.mu.Lock()
	defer rec.mu.Unlock()
	if len(rec.urls) != 1 {
		t.Fatalf("got %d requests, want 1", len(rec.urls))
	}
	u := rec.urls[0]
	if u.Path != "/api/sns/web/v2/login/send_code" {
		t.Fatalf("path = %q, want /api/sns/web/v2/login/send_code", u.Path)
	}
	if got := u.RawQuery; got != "phone=13800138000&zone=86&type=login" {
		t.Errorf("RawQuery = %q, want %q (order must match the signed content)", got, "phone=13800138000&zone=86&type=login")
	}
}

// TestPhoneLoginEndpointVersions pins the phone-login endpoint versions against
// the current PC client (Spider_XHS 2026-09): send_code is v2, check_code is
// v1 and login/code is v2 (verified live 2026-09-21). The earlier v1
// expectation — and the "v2 is rejected with -1" hypothesis behind its comment —
// was dropped once the live SMS login succeeded on the v2 endpoint with the
// body-only wire pinned by TestPhoneLoginWireMatchesReference.
func TestPhoneLoginEndpointVersions(t *testing.T) {
	cases := []struct {
		name string
		got  string
		want string
	}{
		{"sendCodeURL", sendCodeURL, "/api/sns/web/v2/login/send_code"},
		{"checkCodeURL", checkCodeURL, "/api/sns/web/v1/login/check_code"},
		{"loginCodeURL", loginCodeURL, "/api/sns/web/v2/login/code"},
	}
	for _, c := range cases {
		if c.got != c.want {
			t.Errorf("%s = %q, want %q", c.name, c.got, c.want)
		}
	}
}

// TestPhoneLoginOmitsSessionCookies pins that the phone-login family strips the
// session identity cookies (guest web_session otherwise makes login/code answer
// -104 "您当前登录的账号没有权限访问") while every other request keeps them.
func TestPhoneLoginOmitsSessionCookies(t *testing.T) {
	rec := &urlRecorder{}
	c := newXHSClient(clientOptions{})
	c.http = &http.Client{Transport: rec}
	c.cookies.set("a1", generateA1())
	c.cookies.set("webId", "w1")
	c.cookies.set(xhsWebSessionName, "guest-session")
	c.cookies.set("web_session", "guest-session")
	c.cookies.set(webSessionSecCookie, "sec")

	params := []kvParam{{key: "phone", val: "13800138000"}, {key: "zone", val: "86"}, {key: "type", val: "login"}}
	if _, _, err := c.getJSONOpts(sendCodeURL, params, phoneSignOpts()); err != nil {
		t.Fatalf("phone getJSONOpts: %v", err)
	}
	if _, _, err := c.getJSON("/api/sns/web/v2/user/me", nil); err != nil {
		t.Fatalf("plain getJSON: %v", err)
	}

	rec.mu.Lock()
	defer rec.mu.Unlock()
	if len(rec.cookies) != 2 {
		t.Fatalf("got %d requests, want 2", len(rec.cookies))
	}
	phone := rec.cookies[0]
	if !strings.Contains(phone, "a1=") {
		t.Errorf("phone request Cookie = %q, want a1 kept", phone)
	}
	for _, sess := range []string{"web_session", xhsWebSessionName, webSessionSecCookie} {
		if strings.Contains(phone, sess+"=") {
			t.Errorf("phone request Cookie contains session cookie %q: %q", sess, phone)
		}
	}
	if plain := rec.cookies[1]; !strings.Contains(plain, xhsWebSessionName+"=") {
		t.Errorf("plain request Cookie = %q, want session cookies kept", plain)
	}
}

// TestPhoneLoginWireMatchesReference pins the login/code POST exactly as the
// current PC client (Spider_XHS 2026-09) sends it: POST to /api/sns/web/v2/
// login/code with the params in the JSON body only (zone as the string "86",
// never in the URL query). postJSONOpts appends params to the query string
// too, which the login-guild answers with -101 "无登录信息".
func TestPhoneLoginWireMatchesReference(t *testing.T) {
	rec := &urlRecorder{}
	c := newXHSClient(clientOptions{})
	c.http = &http.Client{Transport: rec}
	c.cookies.set("a1", generateA1())
	c.cookies.set("webId", "w1")

	o := phoneSignOpts()
	o.body = `{"mobile_token":` + marshalJSONScalar("tokval") +
		`,"zone":` + marshalJSONScalar("86") + `,"phone":` + marshalJSONScalar("13800138000") + `}`
	if _, _, err := c.postJSONOpts(loginCodeURL, nil, o); err != nil {
		t.Fatalf("postJSONOpts: %v", err)
	}

	rec.mu.Lock()
	defer rec.mu.Unlock()
	if len(rec.urls) != 1 {
		t.Fatalf("got %d requests, want 1", len(rec.urls))
	}
	if got := rec.urls[0].Path; got != "/api/sns/web/v2/login/code" {
		t.Errorf("login/code URL path = %q, want /api/sns/web/v2/login/code", got)
	}
	if q := rec.urls[0].RawQuery; q != "" {
		t.Errorf("login/code URL query = %q, want empty (params must be body-only)", q)
	}
	if got := rec.bodies[0]; got != `{"mobile_token":"tokval","zone":"86","phone":"13800138000"}` {
		t.Errorf("login/code body = %q, want ref-exact body with string zone", got)
	}
	if got := rec.cookies[0]; !strings.Contains(got, "a1=") {
		t.Errorf("login/code Cookie = %q, want a1 kept", got)
	}
}

// TestSetBrowserHeaders pins the Chrome baseline and its transport split:
// the impersonating client declares accept-encoding itself (fhttp does not
// decode), while the standard transport keeps managing compression.
func TestSetBrowserHeaders(t *testing.T) {
	req, _ := http.NewRequest("GET", "https://example.com/", nil)
	setBrowserHeaders(req, true)
	if got := req.Header.Get("sec-ch-ua"); !strings.Contains(got, `v="131"`) {
		t.Fatalf("sec-ch-ua = %q", got)
	}
	if req.Header.Get("Accept-Encoding") == "" {
		t.Fatal("impersonating client needs an explicit accept-encoding")
	}
	req2, _ := http.NewRequest("GET", "https://example.com/", nil)
	setBrowserHeaders(req2, false)
	if got := req2.Header.Get("Accept-Encoding"); got != "" {
		t.Fatalf("plain transport must let net/http manage encoding, got %q", got)
	}
}

// TestBrowserHeadersMatchUA keeps the sec-ch-ua baseline in sync with xhsUA:
// a UA/Client-Hints mismatch is a stronger fingerprint than either alone.
func TestBrowserHeadersMatchUA(t *testing.T) {
	if !strings.Contains(xhsUA, "Chrome/131") {
		t.Fatalf("xhsUA changed; update the sec-ch-ua baseline: %q", xhsUA)
	}
	req, _ := http.NewRequest("GET", "https://example.com/", nil)
	setBrowserHeaders(req, false)
	if got := req.Header.Get("sec-ch-ua"); !strings.Contains(got, `"Google Chrome";v="131"`) {
		t.Fatalf("sec-ch-ua = %q does not match xhsUA", got)
	}
}

func TestHttp403BodyConfirmed(t *testing.T) {
	if !isHttpAuthErr(errors.New(`xhs: http 403 {"code":-100,"msg":"未登录"}`), http.StatusForbidden) {
		t.Errorf("403 with -100 body must be an auth error")
	}
}

func TestHttp403RiskBodyKept(t *testing.T) {
	if isHttpAuthErr(errors.New(`xhs: http 403 {"code":-1,"msg":"request blocked"}`), http.StatusForbidden) {
		t.Errorf("403 without not-logged-in markers must NOT be an auth error")
	}
}

func TestIsAuthRejectedTextNarrow(t *testing.T) {
	if isAuthRejectedText(errors.New("xhs: sign author mismatch")) {
		t.Errorf("free-form 'auth' substring must not match anymore")
	}
	if !isAuthRejectedText(errors.New(`xhs: http 200 {"code":-100,"msg":"未登录"}`)) {
		t.Errorf("-100 envelope must still match")
	}
}

// TestErrClass pins the diagnostic classification: risk challenges (461/471/
// 472) must never be labelled as a dead session.
func TestErrClass(t *testing.T) {
	cases := []struct {
		err    error
		status int
		want   string
	}{
		{nil, 0, "ok"},
		{ErrNotLoggedIn, 0, "auth"},
		{ErrRiskControl, 0, "risk"},
		{errors.New("xhs: http 461 blocked"), 461, "risk"},
		{errors.New("xhs: http 471"), 471, "risk"},
		{errors.New("xhs: http 401 unauthorized"), 401, "auth"},
		{errors.New("xhs: upstream down"), 500, "transient"},
		{errors.New("xhs: upstream down"), 0, "transient"},
		{errors.New("xhs: not found"), 404, "other"},
	}
	for _, tc := range cases {
		if got := errClass(tc.err, tc.status); got != tc.want {
			t.Fatalf("errClass(%v,%d)=%q want %q", tc.err, tc.status, got, tc.want)
		}
	}
}
