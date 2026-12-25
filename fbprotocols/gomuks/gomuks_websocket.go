package gomuks

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/envsh/fedlet/fbprotocols/fbshared"
	"github.com/envsh/fedlet/fbprotocols/tlsclient"
	"github.com/gorilla/websocket"
)

// ///
func publish(v any) error {
	if pubfn_ == nil {
		return fmt.Errorf("pubfn not set")
	}

	return pubfn_(v)
}

var (
	pubfn_         func(any) error
	muGomuks       sync.Mutex
	gomuksConn     *websocket.Conn
	gomuksSeq      int
	authToken      string
	imageAuthToken string

	gomuksHTTPClient = newHTTPClient()
	gomuksDialer     = &websocket.Dialer{HandshakeTimeout: 10 * time.Second, NetDialContext: (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 15 * time.Second}).DialContext}
	writeMu          sync.Mutex

	pendingMu    sync.Mutex
	pendingSends = map[int]chan error{}

	gomuksRunID      string
	gomuksListenerID uint64
	lastRecvNegID    atomic.Int64
)

const (
	gomuksPongWait  = 30 * time.Second
	gomuksPingEvery = gomuksPongWait / 2
)

type chanCacheEntry struct {
	Name  string
	Icon  string
	Topic string
}

type usrCacheEntry struct {
	Nick  string
	Icon  string
	Topic string
}

var (
	chanCacheMu sync.RWMutex
	chanCache   = map[string]chanCacheEntry{}

	usrCacheMu sync.RWMutex
	usrCache   = map[string]usrCacheEntry{}
)

func SetPublishInfo(pubfn func(any) error) {
	pubfn_ = pubfn
}

func Start(info string) {
	go poll_gomuks()
}

/////

func init() {
	// go poll_gomuks()
}

const gomuksHost = "127.0.0.1:29325"

func poll_gomuks() {
	statusRunning.Store(true)
	defer statusRunning.Store(false)

	for {
		username := os.Getenv("GOMUKS_USER")
		password := os.Getenv("GOMUKS_PASS")
		if username == "" || password == "" {
			log.Println("GOMUKS_USER/GOMUKS_PASS not set, retry in 30s")
			time.Sleep(30 * time.Second)
			pushError(fmt.Errorf("GOMUKS_USER/GOMUKS_PASS not set"))
			continue
		}

		authHeader := "Basic " + base64.StdEncoding.EncodeToString([]byte(username+":"+password))
		gomuksHTTPClient.CloseIdleConnections()
		token := doGomuksAuth(authHeader)
		if token == "" {
			time.Sleep(10 * time.Second)
			continue
		}
		muGomuks.Lock()
		authToken = token
		muGomuks.Unlock()

		header := http.Header{}
		header.Set("Cookie", "gomuks_auth="+token)

		u := fmt.Sprintf("ws://%s/_gomuks/websocket", gomuksHost)
		if gomuksRunID != "" && lastRecvNegID.Load() < 0 {
			q := url.Values{}
			q.Set("run_id", gomuksRunID)
			q.Set("last_received_event", strconv.FormatInt(lastRecvNegID.Load(), 10))
			if prev := gomuksListenerID; prev != 0 {
				q.Set("prev_listener_id", strconv.FormatUint(prev, 10))
			}
			u += "?" + q.Encode()
			log.Printf("gomuks: resuming ws run_id=%s last_received_event=%d", gomuksRunID, lastRecvNegID.Load())
		}
		c, resp, err := gomuksDialer.Dial(u, header)
		if err != nil {
			if resp != nil {
				log.Println("ws dial error: status=", resp.Status, ", err=", err)
				pushError(err)
			} else {
				log.Println("ws dial error:", err)
				pushError(err)
			}
			time.Sleep(5 * time.Second)
			continue
		}

		muGomuks.Lock()
		gomuksConn = c
		muGomuks.Unlock()
		statusConnectedSince.Store(time.Now())
		statusReconnTimes.Add(1)
		log.Println("ws connected")
		gomuksEventLoop(c)
		log.Println("ws disconnected, reconnecting...")
		time.Sleep(5 * time.Second)
	}
}

func doGomuksAuth(authHeader string) string {
	url := fmt.Sprintf("http://%s/_gomuks/auth?output=json", gomuksHost)
	req, err := http.NewRequest("POST", url, nil)
	if err != nil {
		log.Println("auth request error:", err)
		pushError(err)
		return ""
	}
	req.Header.Set("Authorization", authHeader)

	resp, err := gomuksHTTPClient.Do(req)
	if err != nil {
		log.Println("auth error:", err)
		pushError(err)
		return ""
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNoContent {
		log.Println("auth disabled (204)")
		return ""
	}
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
		body, _ := io.ReadAll(resp.Body)
		log.Println("auth failed:", resp.Status, string(body))
		pushError(fmt.Errorf("auth failed: %s %s", resp.Status, string(body)))
		return ""
	}

	var ar struct {
		Token string `json:"token"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&ar); err != nil {
		log.Println("auth decode error:", err)
		pushError(err)
		return ""
	}
	return ar.Token
}

func gomuksEventLoop(c *websocket.Conn) {
	defer func() {
		muGomuks.Lock()
		gomuksConn = nil
		muGomuks.Unlock()

		pendingMu.Lock()
		for _, ch := range pendingSends {
			select {
			case ch <- fmt.Errorf("gomuks: disconnected"):
			default:
			}
			close(ch)
		}
		pendingSends = map[int]chan error{}
		pendingMu.Unlock()

		writeMu.Lock()
		c.Close()
		writeMu.Unlock()
	}()

	done := make(chan struct{})
	defer close(done)

	const pongWait = gomuksPongWait
	msgCh := make(chan []byte, 512)

	go pingLoop(c, done)

	go func() {
		sendTimer := time.NewTimer(pongWait)
		defer sendTimer.Stop()
		for {
			c.SetReadDeadline(time.Now().Add(pongWait))
			_, msg, err := c.ReadMessage()
			if err != nil {
				log.Println("ws read error:", err)
				pushError(err)
				close(msgCh)
				return
			}
			if !sendTimer.Stop() {
				select {
				case <-sendTimer.C:
				default:
				}
			}
			sendTimer.Reset(pongWait)
			select {
			case msgCh <- msg:
			case <-sendTimer.C:
				log.Println("ws read stuck (buffer full), aborting")
				pushError(fmt.Errorf("ws read stuck (buffer full)"))
				close(msgCh)
				return
			}
		}
	}()

	for {
		msg, ok := <-msgCh
		if !ok {
			return
		}
		var resp struct {
			Command   string          `json:"command"`
			RequestID int             `json:"request_id"`
			Data      json.RawMessage `json:"data"`
		}
		if json.Unmarshal(msg, &resp) != nil {
			continue
		}
		switch {
		case resp.RequestID == 0 && resp.Command == "image_auth_token":
			var tok string
			if json.Unmarshal(resp.Data, &tok) == nil {
				muGomuks.Lock()
				imageAuthToken = tok
				muGomuks.Unlock()
				log.Printf("gomuks: received image_auth_token")
			}
			continue
		case resp.Command == "run_id":
			var rd struct {
				RunID      string `json:"run_id"`
				ListenerID uint64 `json:"listener_id"`
			}
			if json.Unmarshal(resp.Data, &rd) == nil {
				if gomuksRunID != "" && gomuksRunID != rd.RunID {
					log.Printf("gomuks: server run changed %s -> %s, resetting resume state", gomuksRunID, rd.RunID)
					lastRecvNegID.Store(0)
					gomuksListenerID = 0
				}
				gomuksRunID = rd.RunID
				gomuksListenerID = rd.ListenerID
				log.Printf("gomuks: received run_id=%s listener_id=%d", rd.RunID, rd.ListenerID)
			}
			continue
		case resp.Command == "pong":
			continue
		case resp.RequestID > 0:
			pendingMu.Lock()
			ch, ok := pendingSends[resp.RequestID]
			pendingMu.Unlock()
			if !ok {
				continue
			}
			if resp.Command == "error" {
				var errStr string
				json.Unmarshal(resp.Data, &errStr)
				ch <- fmt.Errorf("gomuks: %s", errStr)
			} else {
				ch <- nil
			}
			continue
		// typing is a standalone backend event; drop it instead of forwarding it
		// raw to the mesh. m.receipt, m.read and m.fully_read would ideally be
		// dropped too, but they are embedded in sync_complete (rooms[*].receipts
		// and account_data) and gomuks has no config to disable just those, so
		// they cannot be stripped here and ride along with sync_complete.
		case resp.Command == "typing":
			continue
		case resp.RequestID == 0 && isGomuksControl(resp.Command):
			continue
		}
		if resp.RequestID < 0 {
			req := int64(resp.RequestID)
			for {
				old := lastRecvNegID.Load()
				if req >= old {
					break
				}
				if lastRecvNegID.CompareAndSwap(old, req) {
					break
				}
			}
		}
		if err := publish(json.RawMessage(msg)); err != nil {
			log.Println("publish raw error:", err)
		}
		ums := gomuksToUnified(msg)
		if len(ums) == 0 {
			if resp.Command == "sync_complete" {
				log.Println("gomuks: no unified message from sync_complete")
			}
		}
		for _, um := range ums {
			publish(um)
		}
	}
}

func pingLoop(c *websocket.Conn, done <-chan struct{}) {
	var seq int64
	ticker := time.NewTicker(gomuksPingEvery)
	defer ticker.Stop()
	for {
		select {
		case <-done:
			return
		case <-ticker.C:
			seq++
			ping := map[string]any{
				"command":    "ping",
				"request_id": seq,
				"data": map[string]any{
					"last_received_id": lastRecvNegID.Load(),
				},
			}
			data, _ := json.Marshal(ping)
			writeMu.Lock()
			err := c.WriteMessage(websocket.TextMessage, data)
			writeMu.Unlock()
			if err != nil {
				log.Println("ping error:", err)
				pushError(err)
				writeMu.Lock()
				c.Close()
				writeMu.Unlock()
				return
			}
		}
	}
}

func isGomuksControl(cmd string) bool {
	switch cmd {
	case "client_state", "sync_status", "init_complete", "error", "response":
		return true
	}
	return false
}

func sendGomuksUpload(filedata []byte, fileinfo *fbshared.MediaDataInfo) (json.RawMessage, error) {
	muGomuks.Lock()
	token := authToken
	muGomuks.Unlock()

	u := fmt.Sprintf("http://%s/_gomuks/upload?encrypt=false&filename=%s",
		gomuksHost, url.QueryEscape(fileinfo.Filename))

	req, err := http.NewRequest("POST", u, bytes.NewReader(filedata))
	if err != nil {
		return nil, fmt.Errorf("gomuks: upload request: %w", err)
	}
	req.Header.Set("Cookie", "gomuks_auth="+token)
	if fileinfo.MimeType != "" {
		req.Header.Set("Content-Type", fileinfo.MimeType)
	}

	resp, err := gomuksHTTPClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("gomuks: upload: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("gomuks: upload failed: %s: %s", resp.Status, string(body))
	}

	var content json.RawMessage
	if err := json.NewDecoder(resp.Body).Decode(&content); err != nil {
		return nil, fmt.Errorf("gomuks: upload response decode: %w", err)
	}
	return content, nil
}

func gomuksSendData(roomID, msg string, base map[string]any, extra *fbshared.SendExtra) map[string]any {
	data := map[string]any{
		"room_id": roomID,
		"text":    msg,
	}
	if len(base) > 0 {
		data["base_content"] = base
	}
	if extra != nil {
		if len(extra.Mentions) > 0 {
			data["mentions"] = map[string]any{"user_ids": extra.Mentions}
		}
		if len(extra.RelatesTo) > 0 {
			target := extra.RelatesTo[0]
			if len(extra.RelatesTo) > 1 {
				log.Printf("gomuks: Send: reply supports single target, first=%q extra=%v ignored", target, extra.RelatesTo[1:])
			}
			data["relates_to"] = map[string]any{
				"m.in_reply_to": map[string]any{"event_id": target},
			}
		}
	}
	return data
}

func Send(roomID, msg, msgType string, filedata []byte, fileinfo *fbshared.MediaDataInfo, extra *fbshared.SendExtra) (fbshared.SendResult, error) {
	log.Printf("gomuks: Send roomID=%q msg=%q msgType=%q", roomID, msg, msgType)
	if extra != nil && (len(extra.RelatesTo) > 0 || len(extra.Mentions) > 0) {
		log.Printf("gomuks: Send extra relates_to=%v mentions=%v", extra.RelatesTo, extra.Mentions)
	}
	if roomID == "" || msg == "" {
		return fbshared.SendResult{}, fmt.Errorf("gomuks: empty roomID or message")
	}

	if len(filedata) > 0 {
		if fileinfo == nil {
			return fbshared.SendResult{}, fmt.Errorf("gomuks: filedata present but fileinfo is nil")
		}

		content, err := sendGomuksUpload(filedata, fileinfo)
		if err != nil {
			return fbshared.SendResult{}, fmt.Errorf("gomuks: upload: %w", err)
		}

		var mapped map[string]any
		if err := json.Unmarshal(content, &mapped); err != nil {
			return fbshared.SendResult{}, fmt.Errorf("gomuks: upload_media response decode: %w", err)
		}

		muGomuks.Lock()
		conn := gomuksConn
		gomuksSeq++
		seq := gomuksSeq
		muGomuks.Unlock()
		if conn == nil {
			return fbshared.SendResult{}, fmt.Errorf("gomuks: not connected")
		}

		cmd := map[string]any{
			"command":    "send_message",
			"request_id": seq,
			"data":       gomuksSendData(roomID, msg, mapped, extra),
		}
		data, _ := json.Marshal(cmd)

		ch := make(chan error, 1)
		pendingMu.Lock()
		pendingSends[seq] = ch
		pendingMu.Unlock()
		defer func() {
			pendingMu.Lock()
			delete(pendingSends, seq)
			pendingMu.Unlock()
		}()

		writeMu.Lock()
		err = conn.WriteMessage(websocket.TextMessage, data)
		writeMu.Unlock()
		if err != nil {
			return fbshared.SendResult{}, fmt.Errorf("gomuks: send file msg write: %w", err)
		}

		select {
		case err := <-ch:
			if err != nil {
				return fbshared.SendResult{}, fmt.Errorf("gomuks: send file: %w", err)
			}
			log.Printf("gomuks: sent file %s to %s", fileinfo.Filename, roomID)
			return fbshared.SendResult{}, nil
		case <-time.After(67 * time.Second):
			return fbshared.SendResult{}, fmt.Errorf("gomuks: send file msg timeout")
		}
	}

	muGomuks.Lock()
	conn := gomuksConn
	gomuksSeq++
	seq := gomuksSeq
	muGomuks.Unlock()
	if conn == nil {
		return fbshared.SendResult{}, fmt.Errorf("gomuks: not connected")
	}
	cmd := map[string]any{
		"command":    "send_message",
		"request_id": seq,
		"data":       gomuksSendData(roomID, msg, nil, extra),
	}
	data, err := json.Marshal(cmd)
	if err != nil {
		return fbshared.SendResult{}, fmt.Errorf("gomuks: marshal error: %w", err)
	}

	ch := make(chan error, 1)
	pendingMu.Lock()
	pendingSends[seq] = ch
	pendingMu.Unlock()
	defer func() {
		pendingMu.Lock()
		delete(pendingSends, seq)
		pendingMu.Unlock()
	}()

	writeMu.Lock()
	err = conn.WriteMessage(websocket.TextMessage, data)
	writeMu.Unlock()
	if err != nil {
		return fbshared.SendResult{}, err
	}

	select {
	case err := <-ch:
		return fbshared.SendResult{}, err
	case <-time.After(67 * time.Second):
		return fbshared.SendResult{}, fmt.Errorf("gomuks: send timeout")
	}
}

func DownloadMedia(mxcURL string) (io.ReadCloser, string, error) {
	const pfx = "mxc://"
	if !strings.HasPrefix(mxcURL, pfx) {
		return nil, "", fmt.Errorf("gomuks: not mxc: %s", mxcURL)
	}
	rest := mxcURL[len(pfx):]
	u := fmt.Sprintf("http://%s/_gomuks/media/%s?encrypted=false", gomuksHost, rest)
	muGomuks.Lock()
	tok := imageAuthToken
	muGomuks.Unlock()
	if tok != "" {
		u += "&image_auth=" + url.QueryEscape(tok)
	}
	req, err := http.NewRequest(http.MethodGet, u, nil)
	if err != nil {
		return nil, "", fmt.Errorf("gomuks: %w", err)
	}
	resp, err := gomuksHTTPClient.Do(req)
	if err != nil {
		return nil, "", fmt.Errorf("gomuks: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		return nil, "", fmt.Errorf("gomuks: download status %d", resp.StatusCode)
	}
	return resp.Body, resp.Header.Get("Content-Type"), nil
}

func Redact(roomID, eventID, reason string) (fbshared.SendResult, error) {
	if roomID == "" || eventID == "" {
		return fbshared.SendResult{}, fmt.Errorf("gomuks: empty roomID or eventID")
	}
	muGomuks.Lock()
	conn := gomuksConn
	gomuksSeq++
	seq := gomuksSeq
	muGomuks.Unlock()
	if conn == nil {
		return fbshared.SendResult{}, fmt.Errorf("gomuks: not connected")
	}

	data := map[string]any{
		"room_id":  roomID,
		"event_id": eventID,
	}
	if reason != "" {
		data["reason"] = reason
	}
	cmd := map[string]any{
		"command":    "redact_event",
		"request_id": seq,
		"data":       data,
	}
	payload, err := json.Marshal(cmd)
	if err != nil {
		return fbshared.SendResult{}, fmt.Errorf("gomuks: marshal error: %w", err)
	}

	ch := make(chan error, 1)
	pendingMu.Lock()
	pendingSends[seq] = ch
	pendingMu.Unlock()
	defer func() {
		pendingMu.Lock()
		delete(pendingSends, seq)
		pendingMu.Unlock()
	}()

	writeMu.Lock()
	err = conn.WriteMessage(websocket.TextMessage, payload)
	writeMu.Unlock()
	if err != nil {
		return fbshared.SendResult{}, err
	}

	select {
	case err := <-ch:
		if err != nil {
			return fbshared.SendResult{}, err
		}
		return fbshared.SendResult{MsgID: eventID}, nil
	case <-time.After(30 * time.Second):
		return fbshared.SendResult{}, fmt.Errorf("gomuks: redact timeout")
	}
}

// protocol status
var (
	statusRunning        atomic.Bool
	statusConnectedSince atomic.Value // time.Time
	statusReconnTimes    atomic.Int64
	statusLastErrsMu     sync.Mutex
	statusLastErrs       [3]error
)

func pushError(err error) {
	statusLastErrsMu.Lock()
	statusLastErrs[2] = statusLastErrs[1]
	statusLastErrs[1] = statusLastErrs[0]
	statusLastErrs[0] = err
	statusLastErrsMu.Unlock()
}

func IsRunning() bool { return statusRunning.Load() }
func ConnectedSince() time.Time {
	v := statusConnectedSince.Load()
	if v == nil {
		return time.Time{}
	}
	return v.(time.Time)
}
func ReconnTimes() int64 { return statusReconnTimes.Load() }
func LastErrs() []error {
	statusLastErrsMu.Lock()
	defer statusLastErrsMu.Unlock()
	var out []error
	for _, e := range statusLastErrs {
		if e != nil {
			out = append(out, e)
		}
	}
	return out
}

func gomuksToUnified(msg []byte) []fbshared.UnifiedMessage {
	var resp struct {
		Command string          `json:"command"`
		Data    json.RawMessage `json:"data"`
	}
	if json.Unmarshal(msg, &resp) != nil {
		return nil
	}

	if resp.Command != "sync_complete" {
		return nil
	}

	var syncData struct {
		Rooms map[string]struct {
			Meta struct {
				Name   *string `json:"name"`
				Avatar *string `json:"avatar"`
			} `json:"meta"`
			Events []json.RawMessage `json:"events"`
		} `json:"rooms"`
	}
	if json.Unmarshal(resp.Data, &syncData) != nil {
		return nil
	}

	chanCacheMu.Lock()
	for roomID, room := range syncData.Rooms {
		if room.Meta.Name != nil && *room.Meta.Name != "" {
			entry := chanCache[roomID]
			entry.Name = *room.Meta.Name
			chanCache[roomID] = entry
		}
		if room.Meta.Avatar != nil && *room.Meta.Avatar != "" {
			entry := chanCache[roomID]
			entry.Icon = *room.Meta.Avatar
			chanCache[roomID] = entry
		}
	}
	chanCacheMu.Unlock()

	usrCacheMu.Lock()
	for _, room := range syncData.Rooms {
		for _, rawEv := range room.Events {
			var ev struct {
				Sender   string          `json:"sender"`
				Type     string          `json:"type"`
				StateKey *string         `json:"state_key"`
				Content  json.RawMessage `json:"content"`
			}
			if json.Unmarshal(rawEv, &ev) != nil {
				continue
			}
			if ev.Type != "m.room.member" || ev.StateKey == nil {
				continue
			}
			userID := *ev.StateKey
			var content struct {
				DisplayName string `json:"displayname"`
				AvatarURL   string `json:"avatar_url"`
			}
			if json.Unmarshal(ev.Content, &content) != nil {
				continue
			}
			entry := usrCache[userID]
			if content.DisplayName != "" {
				entry.Nick = content.DisplayName
			}
			if content.AvatarURL != "" {
				entry.Icon = content.AvatarURL
			}
			usrCache[userID] = entry
		}
	}
	usrCacheMu.Unlock()

	var result []fbshared.UnifiedMessage
	for roomID, room := range syncData.Rooms {
		var roomName, roomIcon string
		if room.Meta.Name != nil {
			roomName = *room.Meta.Name
		}
		if room.Meta.Avatar != nil {
			roomIcon = *room.Meta.Avatar
		}
		for _, rawEv := range room.Events {
			um := parseGomuksEvent(rawEv, roomID, roomName, roomIcon)
			if um != nil {
				result = append(result, *um)
			}
		}
	}
	return result
}

func parseGomuksEvent(raw json.RawMessage, roomID string, roomName string, roomIcon string) *fbshared.UnifiedMessage {
	var ev struct {
		EventID   string          `json:"event_id"`
		Sender    string          `json:"sender"`
		Type      string          `json:"type"`
		Timestamp int64           `json:"timestamp"`
		Content   json.RawMessage `json:"content"`
		Decrypted json.RawMessage `json:"decrypted,omitempty"`
	}
	if json.Unmarshal(raw, &ev) != nil {
		return nil
	}
	if ev.Type != "m.room.message" && ev.Type != "m.sticker" {
		return nil
	}
	if ev.Decrypted != nil {
		return nil
	}

	var content struct {
		Body     string `json:"body"`
		MsgType  string `json:"msgtype"`
		Format   string `json:"format"`
		URL      string `json:"url"`
		Filename string `json:"filename"`
		Info     *struct {
			MimeType     string `json:"mimetype"`
			Size         int    `json:"size"`
			W            int    `json:"w"`
			H            int    `json:"h"`
			Duration     int    `json:"duration"`
			ThumbnailURL string `json:"thumbnail_url"`
		} `json:"info"`
		Mentions *struct {
			UserIDs []string `json:"user_ids"`
		} `json:"m.mentions"`
		RelatesTo *struct {
			InReplyTo *struct {
				EventID string `json:"event_id"`
			} `json:"m.in_reply_to"`
		} `json:"m.relates_to"`
	}
	if json.Unmarshal(ev.Content, &content) != nil || content.Body == "" {
		return nil
	}

	if roomName == "" || roomIcon == "" {
		chanCacheMu.RLock()
		cached := chanCache[roomID]
		chanCacheMu.RUnlock()
		if roomName == "" {
			roomName = cached.Name
		}
		if roomIcon == "" {
			roomIcon = cached.Icon
		}
	}

	var usernick, usrIcon string
	usrCacheMu.RLock()
	cached := usrCache[ev.Sender]
	usrCacheMu.RUnlock()
	usernick = cached.Nick
	usrIcon = cached.Icon

	msgFormat := fbshared.FmtText // dep
	msgFormat = content.Format
	msgType := content.MsgType
	if msgType == "" {
		msgType = ev.Type
	}
	um := fbshared.UnifiedMessage{
		Protocol:  fbshared.ProtoGomuks,
		MsgID:     ev.EventID,
		UserID:    ev.Sender,
		Username:  ev.Sender,
		Usernick:  usernick,
		UserIcon:  usrIcon,
		ChatID:    roomID,
		ChatName:  roomName,
		ChanIcon:  roomIcon,
		MsgType:   msgType, // ev.Type, // fbshared.MsgTypeCreate,
		MsgFormat: msgFormat,
		Text:      content.Body,
		Timestamp: ev.Timestamp * int64(time.Millisecond),
		Raw:       raw,
	}
	if at := attachTypeForMsgType(msgType); at != "" {
		a := fbshared.Attachment{
			AttachType: at,
			URL:        content.URL,
			Filename:   content.Filename,
		}
		if a.Filename == "" {
			a.Filename = content.Body
		}
		if content.Info != nil {
			a.MimeType = content.Info.MimeType
			a.Size = content.Info.Size
			a.Width = content.Info.W
			a.Height = content.Info.H
			if at == fbshared.AttachImage && a.MimeType == "image/gif" {
				a.AttachType = fbshared.AttachGif
			}
		}
		um.Attachments = append(um.Attachments, a)
	}
	if content.Mentions != nil && len(content.Mentions.UserIDs) > 0 {
		// MSC3952: user_ids 元素就是 Matrix ID,不在此做显示名转换;保留
		// 原始 ID,与 reply_tos(event_id)/userid(MXID)同构。
		mns := make([]string, 0, len(content.Mentions.UserIDs))
		for _, id := range content.Mentions.UserIDs {
			if id != "" {
				mns = append(mns, id)
			}
		}
		if len(mns) > 0 {
			um.Mentions = mns
		}
	}
	if content.RelatesTo != nil && content.RelatesTo.InReplyTo != nil &&
		content.RelatesTo.InReplyTo.EventID != "" {
		um.ReplyTos = []string{content.RelatesTo.InReplyTo.EventID}
	}
	return &um
}

func attachTypeForMsgType(mt string) string {
	switch mt {
	case "m.image":
		return fbshared.AttachImage
	case "m.video":
		return fbshared.AttachVideo
	case "m.audio":
		return fbshared.AttachAudio
	case "m.file":
		return fbshared.AttachFile
	case "m.sticker":
		return fbshared.AttachSticker
	}
	return ""
}

// newHTTPClient returns the shared impersonating doer when TLS_CLIENT is on,
// else the plain client.
func newHTTPClient() tlsclient.Doer {
	if d, err := tlsclient.FromEnv(tlsclient.Config{Timeout: 67 * time.Second, Profile: "chrome_131"}); err != nil {
		log.Printf("gomuks: tls client unavailable: %v", err)
	} else if d != nil {
		return d
	}
	return &http.Client{Timeout: 67 * time.Second}
}
