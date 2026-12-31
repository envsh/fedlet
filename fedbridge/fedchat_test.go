package main

import (
	"bytes"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/envsh/libp2px/p2put"
	"github.com/libp2p/go-libp2p/core/peer"
	pubsub "github.com/libp2p/go-libp2p-pubsub"
	pb "github.com/libp2p/go-libp2p-pubsub/pb"
)

func setupFedchatTest(t *testing.T) {
	t.Helper()
	oldStore, oldFiles, oldHTTP := fedchats, unicntvFiles, publishViaHTTP
	publishViaHTTP = false
	dir := t.TempDir()
	fedchats = &fedchatStore{
		path: filepath.Join(dir, "state.json"),
		state: fedchatState{
			Rooms:   make(map[string]*fedchatRoom),
			History: make(map[string][]fedchatMessage),
		},
	}
	unicntvFiles = &unicntvFileStore{
		dir:  filepath.Join(dir, "unicntv-files"),
		meta: make(map[string]unicntvFileMeta),
	}
	t.Cleanup(func() {
		fedchats, unicntvFiles, publishViaHTTP = oldStore, oldFiles, oldHTTP
	})
}

func fedchatTestDo(t *testing.T, method, target string, body []byte, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, target, bytes.NewReader(body))
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	http.DefaultServeMux.ServeHTTP(rec, req)
	return rec
}

func fedchatTestJSON(t *testing.T, rec *httptest.ResponseRecorder, want int) map[string]any {
	t.Helper()
	if rec.Code != want {
		t.Fatalf("status = %d, want %d; body = %s", rec.Code, want, rec.Body.String())
	}
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("invalid json: %v; body = %s", err, rec.Body.String())
	}
	return out
}

func fedchatTestRoom(t *testing.T, id string) {
	t.Helper()
	now := time.Now().UnixMilli()
	fedchats.mu.Lock()
	fedchats.state.Rooms[id] = &fedchatRoom{
		ID: id, Name: id,
		Joined: true, Created: now, LastTS: now,
	}
	fedchats.mu.Unlock()
}

func TestFedchatRoomsAPI(t *testing.T) {
	setupFedchatTest(t)

	d := fedchatTestJSON(t, fedchatTestDo(t, http.MethodGet, "/api/fedchat/rooms", nil, nil), http.StatusOK)
	if rooms, ok := d["rooms"].([]any); !ok || len(rooms) != 0 {
		t.Fatalf("rooms = %v, want empty", d["rooms"])
	}

	fedchatTestJSON(t, fedchatTestDo(t, http.MethodPost, "/api/fedchat/rooms", []byte(`{"room_id":"bad/id"}`), nil), http.StatusBadRequest)
	d = fedchatTestJSON(t, fedchatTestDo(t, http.MethodPost, "/api/fedchat/rooms", []byte(`{"name":"大厅"}`), nil), http.StatusOK)
	room, ok := d["room"].(map[string]any)
	if !ok {
		t.Fatalf("missing room: %v", d)
	}
	id, _ := room["id"].(string)
	if !validFedchatRoomID(id) || room["joined"] != true || room["name"] != "大厅" {
		t.Fatalf("room = %v", room)
	}

	fedchatTestJSON(t, fedchatTestDo(t, http.MethodPost, "/api/fedchat/rooms", []byte(`{"room_id":"`+id+`"}`), nil), http.StatusConflict)
	fedchatTestJSON(t, fedchatTestDo(t, http.MethodPost, "/api/fedchat/rooms/join", []byte(`{"room_id":"missing"}`), nil), http.StatusNotFound)
	fedchatTestJSON(t, fedchatTestDo(t, http.MethodPost, "/api/fedchat/rooms", []byte(`{"name":"x"}`), map[string]string{"Origin": "http://evil.example"}), http.StatusForbidden)

	data, err := os.ReadFile(fedchats.path)
	if err != nil {
		t.Fatalf("read state: %v", err)
	}
	var saved fedchatState
	if err := json.Unmarshal(data, &saved); err != nil {
		t.Fatalf("decode state: %v", err)
	}
	if got := saved.Rooms[id]; got == nil || got.Name != "大厅" || !got.Joined {
		t.Fatalf("saved room = %v", got)
	}
}

func TestFedchatMessagesAPI(t *testing.T) {
	setupFedchatTest(t)
	fedchatTestRoom(t, "r1")
	now := time.Now().UnixMilli()

	env1, _ := json.Marshal(fedchatEnvelope{V: 1, Kind: "text", Room: "r1", Text: "hello", TS: now})
	onFedchatEvent(p2put.Event{Type: "pubsub", Value: p2put.PubsubEvent{
		Topic: "r1", Data: string(env1), From: "peerA",
	}})

	fullPeer := "12D3KooWRpJ4EQ41ogMaxoef4eu2L9GNzM4BRQ5FweH3eGiazF3p"
	pid, err := peer.Decode(fullPeer)
	if err != nil {
		t.Fatalf("decode peer: %v", err)
	}
	env2, _ := json.Marshal(fedchatEnvelope{V: 1, Kind: "file", Room: "r1", FileID: "f1", Name: "a.txt", Size: 3, TS: now + 1})
	onFedchatEvent(&pubsub.Message{Message: &pb.Message{From: []byte(pid), Data: env2}})

	d := fedchatTestJSON(t, fedchatTestDo(t, http.MethodGet, "/api/fedchat/messages?room_id=r1", nil, nil), http.StatusOK)
	msgs, ok := d["messages"].([]any)
	if !ok || len(msgs) != 2 {
		t.Fatalf("messages = %v", d["messages"])
	}
	m0, _ := msgs[0].(map[string]any)
	m1, _ := msgs[1].(map[string]any)
	if m0["from"] != "peerA" || m0["text"] != "hello" || m0["self"] != nil {
		t.Fatalf("msg0 = %v", m0)
	}
	if m1["from"] != fullPeer || m1["file_id"] != "f1" || m1["name"] != "a.txt" {
		t.Fatalf("msg1 = %v", m1)
	}

	d = fedchatTestJSON(t, fedchatTestDo(t, http.MethodGet, "/api/fedchat/messages?room_id=r1&after="+strconv.FormatInt(now, 10), nil, nil), http.StatusOK)
	if msgs, ok := d["messages"].([]any); !ok || len(msgs) != 1 {
		t.Fatalf("after = %v, want 1 message", d["messages"])
	}

	fedchatTestJSON(t, fedchatTestDo(t, http.MethodGet, "/api/fedchat/messages?room_id=missing", nil, nil), http.StatusNotFound)
	fedchatTestJSON(t, fedchatTestDo(t, http.MethodGet, "/api/fedchat/messages?room_id=r1&after=abc", nil, nil), http.StatusBadRequest)
	fedchatTestJSON(t, fedchatTestDo(t, http.MethodGet, "/api/fedchat/messages?room_id=r1&limit=0", nil, nil), http.StatusBadRequest)
	fedchatTestJSON(t, fedchatTestDo(t, http.MethodPost, "/api/fedchat/messages?room_id=r1", []byte(`{"text":"  "}`), nil), http.StatusBadRequest)
	fedchatTestJSON(t, fedchatTestDo(t, http.MethodPost, "/api/fedchat/messages?room_id=r1", []byte(`{"text":"hi"}`), map[string]string{"Origin": "http://evil.example"}), http.StatusForbidden)
}

func TestDetectFedletConfigDir(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("PREFIX", "")
	if got, want := detectFedletConfigDir(), filepath.Join(dir, ".config", "fedlet"); got != want {
		t.Fatalf("config dir = %q, want %q", got, want)
	}

	base := t.TempDir()
	t.Setenv("HOME", "/")
	t.Setenv("PREFIX", filepath.Join(base, "usr"))
	if err := os.MkdirAll(filepath.Join(base, "usr"), 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if got, want := detectFedletConfigDir(), filepath.Join(base, "home", ".config", "fedlet"); got != want {
		t.Fatalf("termux fallback = %q, want %q", got, want)
	}

	// Termux root/su: HOME=/、无 PREFIX/XDG_*，不能落到 /.config。
	t.Setenv("HOME", "/")
	t.Setenv("PREFIX", "")
	t.Setenv("XDG_CONFIG_HOME", "")
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	if got := detectFedletConfigDir(); strings.HasPrefix(got, "/.config") {
		t.Fatalf("termux root config dir = %q, must not be under /.config", got)
	}
}

func TestFedchatFileAPI(t *testing.T) {
	setupFedchatTest(t)
	fedchatTestRoom(t, "r1")

	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	_ = mw.WriteField("room_id", "r1")
	fw, err := mw.CreateFormFile("file", "hello.txt")
	if err != nil {
		t.Fatalf("create form file: %v", err)
	}
	if _, err := fw.Write([]byte("fedchat")); err != nil {
		t.Fatalf("write form file: %v", err)
	}
	_ = mw.Close()

	req := httptest.NewRequest(http.MethodPost, "/api/fedchat/files/upload", &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	rec := httptest.NewRecorder()
	http.DefaultServeMux.ServeHTTP(rec, req)
	d := fedchatTestJSON(t, rec, http.StatusOK)
	fileID, _ := d["file_id"].(string)
	if d["name"] != "hello.txt" || d["size"] != float64(7) || !validUnicntvFileID(fileID) {
		t.Fatalf("upload = %v", d)
	}
	msgs := fedchats.messages("r1", 0, 10)
	if len(msgs) != 1 || msgs[0].FileID != fileID || !msgs[0].Self {
		t.Fatalf("history = %v", msgs)
	}

	rec = fedchatTestDo(t, http.MethodGet, "/api/fedchat/files/download?id="+fileID, nil, nil)
	if rec.Code != http.StatusOK || rec.Body.String() != "fedchat" {
		t.Fatalf("download: status=%d body=%q", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Header().Get("Content-Disposition"), "hello.txt") {
		t.Fatalf("download header = %q", rec.Header().Get("Content-Disposition"))
	}
	fedchatTestJSON(t, fedchatTestDo(t, http.MethodGet, "/api/fedchat/files/download?id=missing", nil, nil), http.StatusNotFound)
	fetchBody, _ := json.Marshal(map[string]string{"peer_id": "12D3KooWRpJ4EQ41ogMaxoef4eu2L9GNzM4BRQ5FweH3eGiazF3p", "file_id": "bad/id"})
	fedchatTestJSON(t, fedchatTestDo(t, http.MethodPost, "/api/fedchat/files/fetch", fetchBody, nil), http.StatusBadRequest)
	fedchatTestJSON(t, fedchatTestDo(t, http.MethodPost, "/api/fedchat/files/upload", []byte(`x`), map[string]string{"Origin": "http://evil.example"}), http.StatusForbidden)
}
