package matrixlite

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/envsh/fedlet/fbprotocols/fbshared"

	"github.com/envsh/fedlet/fbprotocols/tlsclient"
)

const slidingSyncEndpoint = "/_matrix/client/unstable/org.matrix.simplified_msc3575/sync"

type Client struct {
	baseURL      string
	accessToken  string
	refreshToken string
	userID       string
	deviceID     string
	nextBatch    string
	slidingPos   string
	useSliding   bool
	txnID        int64
	hc           tlsclient.Doer
	// summaryClient is separate from hc on purpose: hc keeps a 67s timeout so
	// the 30s /sync long poll is never aborted, but a room summary should fail
	// fast instead of hanging the worker for a minute.
	summaryClient tlsclient.Doer
}

func Login(server, user, password string) (*Client, error) {
	return LoginWithDeviceID(server, user, password, "")
}

func LoginWithDeviceID(server, user, password, deviceID string) (*Client, error) {
	c := &Client{
		baseURL:       server,
		hc:            newMatrixClient(67 * time.Second),
		summaryClient: newMatrixClient(summaryTimeout),
	}

	if err := c.doLogin(user, password, deviceID); err != nil {
		return nil, err
	}
	c.detectSlidingSync()

	return c, nil
}

func ClientFromToken(baseURL, accessToken string) (*Client, error) {
	c := &Client{
		baseURL:       baseURL,
		accessToken:   accessToken,
		hc:            newMatrixClient(67 * time.Second),
		summaryClient: newMatrixClient(summaryTimeout),
	}
	c.detectSlidingSync()
	if _, err := c.whoami(); err != nil {
		return nil, fmt.Errorf("token validation: %w", err)
	}
	return c, nil
}

type loginReq struct {
	Type       string `json:"type"`
	User       string `json:"user"`
	Password   string `json:"password"`
	DeviceName string `json:"initial_device_display_name,omitempty"`
	DeviceID   string `json:"device_id,omitempty"`
	RefreshTok bool   `json:"refresh_token,omitempty"`
}

type loginResp struct {
	UserID       string `json:"user_id"`
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token,omitempty"`
	DeviceID     string `json:"device_id"`
}

func (c *Client) doLogin(user, password, deviceID string) error {
	body, _ := json.Marshal(loginReq{
		Type:       "m.login.password",
		User:       user,
		Password:   password,
		DeviceName: "fedlet-bridge",
		DeviceID:   deviceID,
		RefreshTok: true,
	})
	loginURL := c.baseURL + "/_matrix/client/v3/login"
	resp, err := c.doRequest(http.MethodPost, loginURL, body)
	if err != nil {
		return fmt.Errorf("login %s: %w", loginURL, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)

	bodyStr := string(raw)
	if len(bodyStr) > 0 && bodyStr[0] == '<' {
		return fmt.Errorf(
			"login %s: server returned HTML — "+
				"the URL appears to be a web interface (like Element Web), "+
				"not a Matrix homeserver API endpoint\n"+
				"  Correct:  -matrix-url matrix.example.com\n"+
				"  Wrong:    -matrix-url chat.example.com", loginURL)
	}

	var lr loginResp
	if err := json.Unmarshal(raw, &lr); err != nil {
		bodySnippet := string(raw)
		if len(bodySnippet) > 500 {
			bodySnippet = bodySnippet[:500] + "..."
		}
		return fmt.Errorf("login decode %s: %w: %s", loginURL, err, bodySnippet)
	}
	if lr.AccessToken == "" {
		return fmt.Errorf("login: no access_token: %s", string(raw))
	}
	c.accessToken = lr.AccessToken
	c.refreshToken = lr.RefreshToken
	c.userID = lr.UserID
	c.deviceID = lr.DeviceID
	return nil
}

func (c *Client) RestoreFromState(s *State) {
	c.accessToken = s.AccessToken
	c.refreshToken = s.RefreshToken
	c.userID = s.UserID
	c.deviceID = s.DeviceID
	c.nextBatch = s.NextBatch
	c.slidingPos = s.SlidingPos
	c.useSliding = s.UseSliding
	bindProfiles(c.baseURL)
	restoreProfiles(s.Rooms)
	bindMembers(c.baseURL)
	restoreMembers(s.Members)
}

func (c *Client) SaveSyncState(s *State) {
	s.AccessToken = c.accessToken
	s.RefreshToken = c.refreshToken
	s.UserID = c.userID
	s.DeviceID = c.deviceID
	s.UseSliding = c.useSliding
	if c.useSliding {
		s.SlidingPos = c.slidingPos
	} else {
		s.NextBatch = c.nextBatch
	}
	s.Rooms = profileSnapshot()
	s.Members = memberSnapshot()
}

type refreshReq struct {
	RefreshToken string `json:"refresh_token"`
}

type refreshResp struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	ExpiresInMS  int    `json:"expires_in_ms"`
}

func (c *Client) TokenRefresh() error {
	if c.refreshToken == "" {
		return fmt.Errorf("no refresh_token available")
	}
	body, _ := json.Marshal(refreshReq{RefreshToken: c.refreshToken})
	resp, err := c.doRequest(http.MethodPost, "/_matrix/client/v1/refresh", body)
	if err != nil {
		return fmt.Errorf("refresh: %w", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)

	if err := authErrorFromResponse(resp, raw); err != nil {
		c.accessToken = ""
		return err
	}

	var rr refreshResp
	if err := json.Unmarshal(raw, &rr); err != nil {
		return fmt.Errorf("refresh decode: %w: %s", err, string(raw))
	}
	if rr.AccessToken == "" {
		return fmt.Errorf("refresh: no access_token: %s", string(raw))
	}
	c.accessToken = rr.AccessToken
	if rr.RefreshToken != "" {
		c.refreshToken = rr.RefreshToken
	}
	return nil
}

type versionsResp struct {
	Versions         []string        `json:"versions"`
	UnstableFeatures map[string]bool `json:"unstable_features"`
}

func (c *Client) detectSlidingSync() {
	resp, err := c.doRequest(http.MethodGet, "/_matrix/client/v3/versions", nil)
	if err != nil {
		log.Printf("matrixlite: sliding sync detection failed: %v", err)
		return
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)

	if len(raw) > 0 && raw[0] == '<' {
		log.Printf("matrixlite: sliding sync: server returned HTML — check URL is a Matrix homeserver API endpoint")
		return
	}

	var vr versionsResp
	if err := json.Unmarshal(raw, &vr); err != nil {
		log.Printf("matrixlite: sliding sync: cannot parse versions response: %v", err)
		return
	}

	log.Printf("matrixlite: server spec versions: %s", strings.Join(vr.Versions, ", "))

	c.useSliding = vr.UnstableFeatures["org.matrix.simplified_msc3575"]
	if c.useSliding {
		log.Printf("matrixlite: server supports Sliding Sync (MSC4186)")
	} else {
		log.Printf("matrixlite: server does not support Sliding Sync, using normal sync")
	}
}

// detectSummarySupport probes whether the homeserver implements the MSC3266
// /room_summary endpoint (stable since Matrix v1.15), memoizing the result per
// baseURL. The request is sent without an access token on purpose: an empty
// "Bearer " header answers 401 from servers that auth first (which would
// misreport the route as supported), while tchncs.de and other servers without
// the route answer 404 M_UNRECOGNIZED regardless. Anything other than an
// unrecognized route counts as supported; the /state fallback in
// fetchRoomSummary is the safety net. A transport error (dial timeout, proxy,
// DNS) is transient, never a verdict: it leaves the memo untouched so the next
// connection re-probes instead of pinning the server as unsupported.
func (c *Client) detectSummarySupport() {
	const probePath = "/_matrix/client/v1/room_summary/!probe:invalid"
	req, err := http.NewRequest(http.MethodGet, c.baseURL+probePath, nil)
	if err != nil {
		log.Printf("matrixlite: /summary probe: %v (keeping previous verdict)", err)
		return
	}
	hc := c.summaryClient
	if hc == nil {
		hc = c.hc
	}
	resp, err := hc.Do(req)
	if err != nil {
		log.Printf("matrixlite: /summary probe: %v (keeping previous verdict)", err)
		return
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var errResp struct {
		ErrCode string `json:"errcode"`
	}
	json.Unmarshal(raw, &errResp)
	supported := !(resp.StatusCode == http.StatusNotFound && errResp.ErrCode == "M_UNRECOGNIZED")
	setSummarySupport(c.baseURL, supported)
	log.Printf("matrixlite: /summary probe: status=%s errcode=%q supported=%v",
		resp.Status, errResp.ErrCode, supported)
}

func (c *Client) Sync(timeout time.Duration) ([]map[string]any, error) {
	if c.useSliding {
		raws, err := c.slidingSync(timeout)
		if err != nil {
			return c.normalSync(timeout)
		}
		return raws, nil
	}
	return c.normalSync(timeout)
}

type slidingSyncReq struct {
	Lists             map[string]slidingList `json:"lists"`
	RoomSubscriptions map[string]interface{} `json:"room_subscriptions,omitempty"`
}

type slidingList struct {
	Ranges         [][]int    `json:"ranges"`
	TimelineLimit  int        `json:"timeline_limit"`
	RequiredState  [][]string `json:"required_state,omitempty"`
	BumpEventTypes []string   `json:"bump_event_types,omitempty"`
}

type slidingRoom struct {
	Timeline []json.RawMessage `json:"timeline"`
	// Sticky state. required_state only carries the event types we explicitly
	// asked for, so m.room.member lives here instead.
	State []json.RawMessage `json:"state,omitempty"`
	// Room-level metadata. MSC4186 has the server resolve name, falling back to
	// the canonical alias, so we trust it rather than re-deriving it.
	Name         *string `json:"name,omitempty"`
	Avatar       *string `json:"avatar,omitempty"`
	Topic        *string `json:"topic,omitempty"`
	JoinedCount  *int    `json:"joined_count,omitempty"`
	InvitedCount *int    `json:"invited_count,omitempty"`
	// Note the asymmetry: required_state is an array of state *events* in the
	// response, but an array of [type, state_key] pairs in the request.
	RequiredState []json.RawMessage `json:"required_state,omitempty"`
	// MSC4186 places presence per room. Servers that omit it simply yield no
	// events, which the harvester skips.
	Presence []json.RawMessage `json:"presence,omitempty"`
}

type slidingResp struct {
	Pos   string                 `json:"pos"`
	Rooms map[string]slidingRoom `json:"rooms,omitempty"`
}

func (c *Client) slidingSync(timeout time.Duration) ([]map[string]any, error) {
	u := c.baseURL + slidingSyncEndpoint
	q := url.Values{}
	if c.slidingPos != "" {
		q.Set("pos", c.slidingPos)
	}
	if timeout > 0 {
		q.Set("timeout", strconv.Itoa(int(timeout.Milliseconds())))
	}
	if len(q) > 0 {
		u += "?" + q.Encode()
	}

	body, _ := json.Marshal(slidingSyncReq{
		Lists: map[string]slidingList{
			"all": {
				Ranges:        [][]int{{0, 99}},
				TimelineLimit: 10,
				RequiredState: [][]string{
					{"m.room.name", ""},
					{"m.room.topic", ""},
					{"m.room.avatar", ""},
					{"m.room.create", ""},
					{"m.room.canonical_alias", ""},
				},
			},
		},
	})

	req, err := http.NewRequest(http.MethodPost, u, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	c.setAuth(req)

	resp, err := c.hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)

	if err := authErrorFromResponse(resp, raw); err != nil {
		return nil, err
	}

	var sr slidingResp
	if err := json.Unmarshal(raw, &sr); err != nil {
		return nil, fmt.Errorf("sliding sync decode: %w: %s", err, string(raw))
	}
	if sr.Pos == "" {
		return nil, fmt.Errorf("sliding sync: no pos: %s", string(raw))
	}
	c.slidingPos = sr.Pos
	log.Printf("matrixlite: sliding sync pos -> %s", c.slidingPos)

	var ms []map[string]any
	for rid, room := range sr.Rooms {
		// Fold room metadata in before extracting the timeline so every message
		// published from this batch carries the values current at sync time.
		if prof := profileFromSlidingRoom(room); prof != nil {
			noteProfiles(map[string]*roomProfile{rid: prof})
		}
		// Harvest members and presence before the message-type filter below
		// discards these events.
		harvestMemberEvents(room.State)
		harvestMemberEvents(room.RequiredState)
		harvestPresenceEvents(room.Presence)
		for _, evRaw := range room.Timeline {
			var m map[string]any
			if json.Unmarshal(evRaw, &m) != nil {
				continue
			}
			harvestMemberEvent(evRaw)
			if t, _ := m["type"].(string); t != "m.room.message" {
				b, _ := json.Marshal(m)
				log.Printf("matrixlite: skip non-message event in room %s, type %s, event=%s", rid, t, b)
				continue
			}
			m["room_id"] = rid
			ms = append(ms, m)
		}
	}
	return ms, nil
}

type normalRoomTimeline struct {
	Events []json.RawMessage `json:"events"`
}

type normalRoomState struct {
	Events []json.RawMessage `json:"events"`
}

type normalRoom struct {
	Timeline normalRoomTimeline `json:"timeline"`
	// State was previously discarded entirely, which is why room names,
	// avatars and topics never reached the publisher.
	State normalRoomState `json:"state,omitempty"`
}

type normalRooms struct {
	Join map[string]normalRoom `json:"join,omitempty"`
}

type normalRespPresence struct {
	Events []json.RawMessage `json:"events"`
}

type normalResp struct {
	NextBatch string      `json:"next_batch"`
	Rooms     normalRooms `json:"rooms,omitempty"`
	// Presence is top-level in the v2 sync, not under rooms.*.ephemeral.
	Presence normalRespPresence `json:"presence,omitempty"`
}

func (c *Client) normalSync(timeout time.Duration) ([]map[string]any, error) {
	u := c.baseURL + "/_matrix/client/v3/sync"
	q := url.Values{}
	if c.nextBatch != "" {
		q.Set("since", c.nextBatch)
	}
	if timeout > 0 {
		q.Set("timeout", strconv.Itoa(int(timeout.Milliseconds())))
	}
	// Only messages and presence are needed: drop typing/receipt (ephemeral) and
	// m.read/m.fully_read (room account_data); this client parses neither.
	q.Set("filter", `{"room":{"timeline":{"limit":10},"state":{"lazy_load_members":true,"event_fields":["type","content","sender","state_key","event_id","origin_server_ts"]},"ephemeral":{"not_types":["m.typing","m.receipt"]},"account_data":{"not_types":["m.read","m.fully_read"]}},"presence":{"types":["m.presence"]},"event_fields":["type","content","sender","event_id","origin_server_ts"]}`)
	u += "?" + q.Encode()

	resp, err := c.doRequest(http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)

	if err := authErrorFromResponse(resp, raw); err != nil {
		return nil, err
	}

	var nr normalResp
	if err := json.Unmarshal(raw, &nr); err != nil {
		return nil, fmt.Errorf("sync decode: %w: %s", err, string(raw))
	}
	if nr.NextBatch == "" {
		return nil, fmt.Errorf("sync: no next_batch: %s", string(raw))
	}
	c.nextBatch = nr.NextBatch
	log.Printf("matrixlite: normal sync since -> %s", c.nextBatch)
	diff := compactSyncDiff(prevNormalNextBatch, c.nextBatch)
	prevNormalNextBatch = c.nextBatch
	log.Printf("matrixlite: sync diff: %s", diff)

	var ms []map[string]any
	harvestPresenceEvents(nr.Presence.Events)
	for rid, room := range nr.Rooms.Join {
		if prof := profileFromStateEvents(room.State.Events); prof != nil {
			noteProfiles(map[string]*roomProfile{rid: prof})
		}
		// Harvest members before the message-type filter below discards them.
		harvestMemberEvents(room.State.Events)
		for _, evRaw := range room.Timeline.Events {
			var m map[string]any
			if json.Unmarshal(evRaw, &m) != nil {
				continue
			}
			harvestMemberEvent(evRaw)
			if t, _ := m["type"].(string); t != "m.room.message" {
				b, _ := json.Marshal(m)
				log.Printf("matrixlite: skip non-message event in room %s, type %s, event=%s", rid, t, b)
				continue
			}
			m["room_id"] = rid
			ms = append(ms, m)
		}
	}
	return ms, nil
}

// profileFromSlidingRoom combines required_state with the room-level summary.
// required_state is folded first so an explicit m.room.name still outranks a
// server-resolved alias name, matching gomuks' precedence.
func profileFromSlidingRoom(room slidingRoom) *roomProfile {
	p := profileFromStateEvents(room.RequiredState)
	if p == nil {
		p = &roomProfile{}
	}
	if p.Name == nil && p.Avatar == nil && p.Topic == nil && p.Alias == nil &&
		p.RoomType == "" && p.RoomVersion == "" && p.Federated == nil &&
		p.MemberCount == 0 &&
		room.Name == nil && room.Avatar == nil && room.Topic == nil && room.JoinedCount == nil {
		return nil
	}
	p.applySlidingSummary(room.Name, room.Avatar, room.Topic, room.JoinedCount)
	return p
}

var (
	ErrWellKnownNotFound  = errors.New("well-known: not found")
	ErrWellKnownMalformed = errors.New("well-known: malformed response")
	ErrWellKnownNetwork   = errors.New("well-known: network error")
	ErrTokenExpired       = errors.New("matrixlite: token expired")
	ErrSessionInvalidated = errors.New("matrixlite: session invalidated")
	ErrUserDeactivated    = errors.New("matrixlite: user deactivated")

	wellKnownHC         tlsclient.Doer
	prevNormalNextBatch string
)

func compactSyncDiff(prev, curr string) string {
	labels := []string{"stream", "presence", "receipt", "account", "to_device", "device", "groups", "typing"}

	if prev == curr {
		p := strings.TrimPrefix(curr, "s")
		if idx := strings.Index(p, "_"); idx > 0 {
			p = p[:idx]
		}
		return "no changes (stream=" + p + ")"
	}

	// Synapse multi-column: sN_N_N...
	if strings.HasPrefix(curr, "s") && strings.Contains(curr, "_") {
		prevP := strings.Split(strings.TrimPrefix(prev, "s"), "_")
		currP := strings.Split(strings.TrimPrefix(curr, "s"), "_")

		var parts []string
		for i, l := range labels {
			if i >= len(prevP) || i >= len(currP) {
				break
			}
			pv, _ := strconv.ParseInt(prevP[i], 10, 64)
			cv, _ := strconv.ParseInt(currP[i], 10, 64)
			if pv != cv {
				parts = append(parts, fmt.Sprintf("%s %+d", l, cv-pv))
			}
		}
		if prev == "" {
			return "stream=" + currP[0]
		}
		return strings.Join(parts, "  ")
	}

	// sN or plain number
	label := "since"
	prevS := strings.TrimPrefix(prev, "s")
	currS := strings.TrimPrefix(curr, "s")
	if strings.HasPrefix(curr, "s") {
		label = "stream"
	}
	pv, _ := strconv.ParseInt(prevS, 10, 64)
	cv, _ := strconv.ParseInt(currS, 10, 64)
	if prev == "" || pv == 0 {
		return fmt.Sprintf("%s=%d", label, cv)
	}
	return fmt.Sprintf("%s %+d", label, cv-pv)
}

func getWellKnownHC() tlsclient.Doer {
	if wellKnownHC != nil {
		return wellKnownHC
	}
	return newMatrixClient(10 * time.Second)
}

// newMatrixClient returns the shared impersonating doer when TLS_CLIENT is on,
// else a plain client with the same timeout and keep-alive settings.
func newMatrixClient(timeout time.Duration) tlsclient.Doer {
	if d, err := tlsclient.FromEnv(tlsclient.Config{Timeout: timeout, Profile: "chrome_131"}); err != nil {
		log.Printf("matrixlite: tls client unavailable: %v", err)
	} else if d != nil {
		return d
	}
	return &http.Client{
		Transport: &http.Transport{DisableKeepAlives: true},
		Timeout:   timeout,
	}
}

type wellKnownResp struct {
	Homeserver struct {
		BaseURL string `json:"base_url"`
	} `json:"m.homeserver"`
}

func DiscoverBaseURL(input string) (string, error) {
	rawURL := input
	if !strings.Contains(rawURL, "://") {
		rawURL = "https://" + rawURL
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		rawURL = strings.TrimRight(rawURL, "/")
		return rawURL, fmt.Errorf("well-known: %w: invalid URL %q", ErrWellKnownMalformed, input)
	}
	if u.Host == "" {
		rawURL = strings.TrimRight(rawURL, "/")
		return rawURL, fmt.Errorf("well-known: %w: no host in %q", ErrWellKnownNotFound, input)
	}
	discovered, err := fetchWellKnown(u.Host)
	if err != nil {
		rawURL = strings.TrimRight(rawURL, "/")
		return rawURL, err
	}
	discovered = strings.TrimRight(discovered, "/")
	return discovered, nil
}

func fetchWellKnown(host string) (string, error) {
	u := "https://" + host + "/.well-known/matrix/client"
	hc := getWellKnownHC()
	req, err := http.NewRequest(http.MethodGet, u, nil)
	if err != nil {
		return "", fmt.Errorf("well-known: build request: %w", err)
	}
	resp, err := hc.Do(req)
	if err != nil {
		return "", fmt.Errorf("well-known: %w for %s: %w", ErrWellKnownNetwork, host, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusGone {
		return "", fmt.Errorf("well-known: %w: HTTP %d", ErrWellKnownNotFound, resp.StatusCode)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("well-known: %w: HTTP %d for %s", ErrWellKnownNotFound, resp.StatusCode, host)
	}

	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", fmt.Errorf("well-known: %w: read: %w", ErrWellKnownNetwork, err)
	}

	var wk wellKnownResp
	if err := json.Unmarshal(raw, &wk); err != nil {
		return "", fmt.Errorf("well-known: %w: decode: %w", ErrWellKnownMalformed, err)
	}
	if wk.Homeserver.BaseURL == "" {
		return "", fmt.Errorf("well-known: %w: empty m.homeserver.base_url", ErrWellKnownMalformed)
	}
	return wk.Homeserver.BaseURL, nil
}

func (c *Client) SendMessage(roomID, text string, extra *fbshared.SendExtra) error {
	txnID := atomic.AddInt64(&c.txnID, 1)
	u := fmt.Sprintf("%s/_matrix/client/v3/rooms/%s/send/m.room.message/%d", c.baseURL, url.PathEscape(roomID), txnID)

	content := map[string]any{
		"msgtype": "m.text",
		"body":    text,
	}
	if extra != nil {
		if len(extra.Mentions) > 0 {
			content["mentions"] = map[string]any{"user_ids": extra.Mentions}
		}
		if len(extra.RelatesTo) > 0 {
			target := extra.RelatesTo[0]
			if len(extra.RelatesTo) > 1 {
				log.Printf("matrixlite: Send: reply supports single target, first=%q extra=%v ignored", target, extra.RelatesTo[1:])
			}
			content["relates_to"] = map[string]any{
				"m.in_reply_to": map[string]any{"event_id": target},
			}
		}
	}
	body, _ := json.Marshal(content)

	resp, err := c.doRequest(http.MethodPut, u, body)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("send: status %d: %s", resp.StatusCode, string(raw))
	}
	return nil
}

func (c *Client) uploadMedia(data []byte, contentType string) (string, error) {
	u := c.baseURL + "/_matrix/media/v3/upload"
	req, err := http.NewRequest(http.MethodPost, u, bytes.NewReader(data))
	if err != nil {
		return "", fmt.Errorf("matrixlite: upload media req: %w", err)
	}
	req.Header.Set("Content-Type", contentType)
	c.setAuth(req)

	resp, err := c.hc.Do(req)
	if err != nil {
		return "", fmt.Errorf("matrixlite: upload media: %w", err)
	}
	defer resp.Body.Close()

	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("matrixlite: upload media HTTP %d: %s", resp.StatusCode, string(raw))
	}
	var result struct {
		ContentURI string `json:"content_uri"`
	}
	if err := json.Unmarshal(raw, &result); err != nil {
		return "", fmt.Errorf("matrixlite: upload media decode: %w: %s", err, string(raw))
	}
	if result.ContentURI == "" {
		return "", fmt.Errorf("matrixlite: upload media empty content_uri: %s", string(raw))
	}
	log.Printf("matrixlite: uploaded media -> %s (%s, %d bytes)", result.ContentURI, contentType, len(data))
	return result.ContentURI, nil
}

func (c *Client) SendFileMessage(roomID string, filedata []byte, fileinfo *fbshared.MediaDataInfo) error {
	mxc, err := c.uploadMedia(filedata, fileinfo.MimeType)
	if err != nil {
		return err
	}

	msgtype := "m.file"
	switch fileinfo.MsgType {
	case "image":
		msgtype = "m.image"
	case "video":
		msgtype = "m.video"
	case "audio":
		msgtype = "m.audio"
	}

	info := map[string]any{
		"mimetype": fileinfo.MimeType,
		"size":     fileinfo.Size,
	}
	if fileinfo.Width > 0 {
		info["w"] = fileinfo.Width
		info["h"] = fileinfo.Height
	}
	content := map[string]any{
		"body":    fileinfo.Filename,
		"msgtype": msgtype,
		"url":     mxc,
		"info":    info,
	}

	txnID := atomic.AddInt64(&c.txnID, 1)
	u := fmt.Sprintf("%s/_matrix/client/v3/rooms/%s/send/m.room.message/%d",
		c.baseURL, url.PathEscape(roomID), txnID)
	body, _ := json.Marshal(content)

	resp, err := c.doRequest(http.MethodPut, u, body)
	if err != nil {
		return fmt.Errorf("matrixlite: send file msg: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("matrixlite: send file msg HTTP %d: %s", resp.StatusCode, string(raw))
	}
	log.Printf("matrixlite: sent file %s (%s) to %s", fileinfo.Filename, mxc, roomID)
	return nil
}

type whoamiResp struct {
	UserID string `json:"user_id"`
}

func (c *Client) RedactMessage(roomID, eventID, reason string) (fbshared.SendResult, error) {
	txnID := atomic.AddInt64(&c.txnID, 1)
	u := fmt.Sprintf("%s/_matrix/client/v3/rooms/%s/redact/%s/%d",
		c.baseURL, url.PathEscape(roomID), url.PathEscape(eventID), txnID)

	body, _ := json.Marshal(map[string]string{"reason": reason})

	resp, err := c.doRequest(http.MethodPut, u, body)
	if err != nil {
		return fbshared.SendResult{}, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		return fbshared.SendResult{}, fmt.Errorf("matrixlite: redact HTTP %d: %s", resp.StatusCode, string(raw))
	}
	var rr struct {
		EventID string `json:"event_id"`
	}
	if err := json.Unmarshal(raw, &rr); err != nil {
		return fbshared.SendResult{}, fmt.Errorf("matrixlite: redact decode: %w: %s", err, string(raw))
	}
	log.Printf("matrixlite: redacted %s in %s -> %s", eventID, roomID, rr.EventID)
	return fbshared.SendResult{MsgID: rr.EventID}, nil
}

func (c *Client) whoami() (string, error) {
	resp, err := c.doRequest(http.MethodGet, "/_matrix/client/v3/account/whoami", nil)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)

	if err := authErrorFromResponse(resp, raw); err != nil {
		return "", err
	}

	var wr whoamiResp
	if err := json.Unmarshal(raw, &wr); err != nil {
		return "", fmt.Errorf("whoami decode: %w: %s", err, string(raw))
	}
	if wr.UserID == "" {
		return "", fmt.Errorf("whoami: empty user_id: %s", string(raw))
	}
	return wr.UserID, nil
}

func (c *Client) setAuth(req *http.Request) {
	req.Header.Set("Authorization", "Bearer "+c.accessToken)
}

func (c *Client) doRequest(method, fullURL string, body []byte) (*http.Response, error) {
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}

	u := fullURL
	if len(u) > 0 && u[0] == '/' {
		u = c.baseURL + u
	}

	req, err := http.NewRequest(method, u, reader)
	if err != nil {
		return nil, fmt.Errorf("%s %s: %w", method, u, err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	c.setAuth(req)

	resp, err := c.hc.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%s %s: %w", method, req.URL.String(), err)
	}
	return resp, nil
}

func (c *Client) parseMXC(mxcURL string) (server, mediaID string, _ error) {
	const pfx = "mxc://"
	if !strings.HasPrefix(mxcURL, pfx) {
		return "", "", fmt.Errorf("not mxc: %s", mxcURL)
	}
	rest := mxcURL[len(pfx):]
	parts := strings.SplitN(rest, "/", 2)
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return "", "", fmt.Errorf("invalid mxc: %s", mxcURL)
	}
	return parts[0], parts[1], nil
}

func (c *Client) downloadMedia(mxcURL string) (io.ReadCloser, string, error) {
	server, mediaID, err := c.parseMXC(mxcURL)
	if err != nil {
		return nil, "", err
	}
	u := fmt.Sprintf("/_matrix/media/v3/download/%s/%s", server, mediaID)
	resp, err := c.doRequest("GET", u, nil)
	if err != nil {
		return nil, "", err
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		return nil, "", fmt.Errorf("matrixlite: download status %d", resp.StatusCode)
	}
	return resp.Body, resp.Header.Get("Content-Type"), nil
}

func authErrorFromResponse(resp *http.Response, body []byte) error {
	if resp.StatusCode != http.StatusUnauthorized && resp.StatusCode != http.StatusForbidden {
		return nil
	}
	var errResp struct {
		ErrCode    string `json:"errcode"`
		SoftLogout *bool  `json:"soft_logout,omitempty"`
	}
	json.Unmarshal(body, &errResp)
	switch errResp.ErrCode {
	case "M_USER_DEACTIVATED":
		return ErrUserDeactivated
	case "M_UNKNOWN_TOKEN":
		if errResp.SoftLogout != nil && *errResp.SoftLogout {
			return ErrTokenExpired
		}
		return ErrSessionInvalidated
	case "M_MISSING_TOKEN", "M_FORBIDDEN":
		return ErrSessionInvalidated
	default:
		return ErrTokenExpired
	}
}
