package main

import (
	"crypto/sha256"
	"encoding/json"
	_ "embed"
	"fmt"
	"io"
	"log"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/envsh/libp2px/p2put"
	"github.com/envsh/libp2px/unicntv"
	pubsub "github.com/libp2p/go-libp2p-pubsub"
	"github.com/mr-tron/base58"
)

//go:embed fedchat.html
var fedchatHTML string

const (
	fedchatMaxRooms    = 64
	fedchatMaxHistory  = 500
	fedchatMaxText     = 64 << 10
	fedchatMaxUpload   = unicntv.MaxFileSize + (1 << 20)
)

type fedchatRoom struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Joined  bool   `json:"joined"`
	Created int64  `json:"created"`
	LastTS  int64  `json:"last_ts"`
}

type fedchatMessage struct {
	ID     string `json:"id"`
	Room   string `json:"room"`
	From   string `json:"from"`
	Kind   string `json:"kind"`
	Text   string `json:"text,omitempty"`
	FileID string `json:"file_id,omitempty"`
	Name   string `json:"name,omitempty"`
	Size   int64  `json:"size,omitempty"`
	TS     int64  `json:"ts"`
	Self   bool   `json:"self,omitempty"`
}

type fedchatEnvelope struct {
	V      int    `json:"v"`
	Kind   string `json:"kind"`
	Room   string `json:"room"`
	Text   string `json:"text,omitempty"`
	FileID string `json:"file_id,omitempty"`
	Name   string `json:"name,omitempty"`
	Size   int64  `json:"size,omitempty"`
	TS     int64  `json:"ts"`
}

type fedchatState struct {
	Rooms   map[string]*fedchatRoom   `json:"rooms"`
	History map[string][]fedchatMessage `json:"history"`
}

type fedchatStore struct {
	mu    sync.Mutex
	path  string
	state fedchatState
}

var fedchats = newFedchatStore()

var fedletConfigDir = sync.OnceValue(detectFedletConfigDir)

// fedletHomeDir 返回最终用户 home：sudo 启动时用 SUDO_USER 推导调用者 home，
// 避免 sudo 把 HOME 改成 /var/root 后配置路径错位。
func fedletHomeDir() string {
	if su := os.Getenv("SUDO_USER"); su != "" && !strings.ContainsAny(su, "/\\") {
		for _, h := range []string{"/Users/" + su, "/home/" + su} {
			if fi, err := os.Stat(h); err == nil && fi.IsDir() {
				return h
			}
		}
	}
	home, _ := os.UserHomeDir()
	return home
}

func detectFedletConfigDir() string {
	var cands []string
	if home := fedletHomeDir(); home != "" && filepath.Clean(home) != string(filepath.Separator) {
		cands = append(cands, filepath.Join(home, ".config", "fedlet"))
	}
	if p := os.Getenv("PREFIX"); p != "" {
		cands = append(cands, filepath.Join(p, "..", "home", ".config", "fedlet"))
	}
	cands = append(cands,
		"/data/data/com.termux/files/home/.config/fedlet",
		"/data/user/0/com.termux/files/home/.config/fedlet",
	)
	if runtime.GOOS == "android" {
		if b, err := os.ReadFile("/proc/self/cmdline"); err == nil {
			pkg := string(b)
			if i := strings.IndexByte(pkg, 0); i >= 0 {
				pkg = pkg[:i]
			}
			if i := strings.IndexByte(pkg, ':'); i >= 0 {
				pkg = pkg[:i]
			}
			if pkg != "" && pkg != "." && pkg != ".." && !strings.ContainsAny(pkg, "/\\") {
				cands = append(cands,
					filepath.Join("/data/user", strconv.Itoa(os.Getuid()/100000), pkg, "files", ".config", "fedlet"),
					filepath.Join("/data/user/0", pkg, "files", ".config", "fedlet"),
					filepath.Join("/data/data", pkg, "files", ".config", "fedlet"),
				)
			}
		}
		if exe, err := os.Executable(); err == nil {
			cands = append(cands, filepath.Join(filepath.Dir(exe), ".config", "fedlet"))
		}
	}
	if t := os.Getenv("TMPDIR"); t != "" {
		cands = append(cands, filepath.Join(t, "fedlet"))
	}
	cands = append(cands, filepath.Join(os.TempDir(), "fedlet"))
	for _, dir := range cands {
		if err := fedletWritableDir(dir); err != nil {
			log.Printf("fedlet: config dir %s unusable: %v", dir, err)
			continue
		}
		log.Printf("fedlet: config dir: %s", dir)
		return dir
	}
	dir := filepath.Join(os.TempDir(), "fedlet")
	log.Printf("fedlet: no writable config dir, fallback: %s", dir)
	return dir
}

func fedletWritableDir(dir string) error {
	if os.Geteuid() == 0 {
		// root 启动阶段（mac u+s/sudo、Termux sudo）只推导路径，不在降权前创建 root 属主目录；
		// 真正 MkdirAll 留到降权后的首次写盘。
		return nil
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".probe-*")
	if err != nil {
		return err
	}
	name := f.Name()
	_ = f.Close()
	return os.Remove(name)
}

func fedchatStatePath() string {
	return filepath.Join(fedletConfigDir(), "fedchat", "state.json")
}

func newFedchatStore() *fedchatStore {
	s := &fedchatStore{path: fedchatStatePath()}
	s.state.Rooms = make(map[string]*fedchatRoom)
	s.state.History = make(map[string][]fedchatMessage)
	if data, err := os.ReadFile(s.path); err == nil {
		if err := json.Unmarshal(data, &s.state); err != nil {
			log.Printf("fedchat: load state: %v", err)
			s.state.Rooms = make(map[string]*fedchatRoom)
			s.state.History = make(map[string][]fedchatMessage)
		}
	} else if !os.IsNotExist(err) {
		log.Printf("fedchat: load state: %v", err)
	}
	return s
}

func (s *fedchatStore) saveLocked() error {
	return unicntvWriteJSONAtomic(s.path, s.state)
}

func validFedchatRoomID(id string) bool {
	if len(id) == 0 || len(id) > 64 {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_' {
			continue
		}
		return false
	}
	return true
}

func fedchatRoomIDFromName(name string) string {
	sum := sha256.Sum256([]byte(name))
	return base58.Encode(sum[:16])
}

func (s *fedchatStore) listRooms() []*fedchatRoom {
	s.mu.Lock()
	out := make([]*fedchatRoom, 0, len(s.state.Rooms))
	for _, room := range s.state.Rooms {
		cp := *room
		out = append(out, &cp)
	}
	s.mu.Unlock()
	sort.Slice(out, func(i, j int) bool { return out[i].LastTS > out[j].LastTS })
	return out
}

func (s *fedchatStore) getRoom(id string) (*fedchatRoom, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	room, ok := s.state.Rooms[id]
	if !ok {
		return nil, false
	}
	cp := *room
	return &cp, true
}

func (s *fedchatStore) addMessage(m fedchatMessage) {
	s.mu.Lock()
	defer s.mu.Unlock()
	room, ok := s.state.Rooms[m.Room]
	if !ok {
		return
	}
	for _, old := range s.state.History[m.Room] {
		if old.Kind == m.Kind && old.TS == m.TS && old.Text == m.Text && old.FileID == m.FileID {
			return
		}
	}
	list := append(s.state.History[m.Room], m)
	if len(list) > fedchatMaxHistory {
		list = list[len(list)-fedchatMaxHistory:]
	}
	s.state.History[m.Room] = list
	if m.TS > room.LastTS {
		room.LastTS = m.TS
	}
	if err := s.saveLocked(); err != nil {
		log.Printf("fedchat: save state: %v", err)
	}
}

func (s *fedchatStore) messages(roomID string, after int64, limit int) []fedchatMessage {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]fedchatMessage, 0)
	for _, m := range s.state.History[roomID] {
		if m.TS > after {
			out = append(out, m)
		}
	}
	if limit > 0 && len(out) > limit {
		out = out[len(out)-limit:]
	}
	return out
}

func init() {
	p2put.OnEvent(onFedchatEvent)
	http.HandleFunc("/fedlet/fedchat", handleFedchatPage)
	http.HandleFunc("/api/fedchat/rooms", handleFedchatRooms)
	http.HandleFunc("/api/fedchat/rooms/join", handleFedchatRoomJoin)
	http.HandleFunc("/api/fedchat/rooms/leave", handleFedchatRoomLeave)
	http.HandleFunc("/api/fedchat/messages", handleFedchatMessages)
	http.HandleFunc("/api/fedchat/files/upload", handleFedchatFileUpload)
	http.HandleFunc("/api/fedchat/files/fetch", handleFedchatFileFetch)
	http.HandleFunc("/api/fedchat/files/download", handleFedchatFileDownload)
	http.HandleFunc("/api/fedchat/peers", handleFedchatPeers)
}

func handleFedchatPage(w http.ResponseWriter, r *http.Request) {
	serveAsset(w, "fedchat.html", fedchatHTML, "text/html; charset=utf-8")
}

func onFedchatEvent(raw any) {
	data, from := extractPubsubData(raw)
	if pm, ok := raw.(*pubsub.Message); ok && pm != nil {
		from = pm.GetFrom().String()
	}
	if len(data) == 0 {
		return
	}
	var env fedchatEnvelope
	if err := json.Unmarshal(data, &env); err != nil || env.V != 1 {
		return
	}
	if env.Kind != "text" && env.Kind != "file" {
		return
	}
	room, ok := fedchats.getRoom(env.Room)
	if !ok || !room.Joined {
		return
	}
	ts := env.TS
	if ts <= 0 {
		ts = time.Now().UnixMilli()
	}
	fedchats.addMessage(fedchatMessage{
		ID:     fmt.Sprintf("%d-%s", ts, from),
		Room:   env.Room,
		From:   from,
		Kind:   env.Kind,
		Text:   env.Text,
		FileID: env.FileID,
		Name:   env.Name,
		Size:   env.Size,
		TS:     ts,
	})
}

func fedchatPublish(room *fedchatRoom, env fedchatEnvelope) error {
	data, err := json.Marshal(env)
	if err != nil {
		return err
	}
	err = publishBytes(room.ID, data)
	if err != nil && strings.Contains(err.Error(), "no peers") {
		return nil
	}
	return err
}

func fedchatGuard(w http.ResponseWriter, r *http.Request) bool {
	if !unicntvSameOrigin(r) {
		writeUnicntvErr(w, http.StatusForbidden, "request rejected (same-origin page only)")
		return false
	}
	return true
}

func handleFedchatRooms(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		writeUnicntvJSON(w, map[string]any{"rooms": fedchats.listRooms()})
	case http.MethodPost:
		if !fedchatGuard(w, r) {
			return
		}
		var req struct {
			Name   string `json:"name"`
			RoomID string `json:"room_id"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&req); err != nil {
			writeUnicntvErr(w, unicntvErrStatus(err, http.StatusBadRequest), "invalid json: "+err.Error())
			return
		}
		id := strings.TrimSpace(req.RoomID)
		name := strings.TrimSpace(req.Name)
		if id == "" {
			if name == "" {
				writeUnicntvErr(w, http.StatusBadRequest, "name or room_id is required")
				return
			}
			id = fedchatRoomIDFromName(name)
		}
		if !validFedchatRoomID(id) {
			writeUnicntvErr(w, http.StatusBadRequest, "invalid room_id")
			return
		}
		if name == "" {
			name = id
		}
		if len([]rune(name)) > 64 {
			writeUnicntvErr(w, http.StatusBadRequest, "name too long")
			return
		}
		s := fedchats
		s.mu.Lock()
		defer s.mu.Unlock()
		if room, exists := s.state.Rooms[id]; exists {
			if strings.TrimSpace(req.RoomID) != "" {
				writeUnicntvErr(w, http.StatusConflict, "room already exists")
				return
			}
			room.Joined = true
			if err := s.saveLocked(); err != nil {
				log.Printf("fedchat: save state %s: %v", s.path, err)
				writeUnicntvErr(w, http.StatusInternalServerError, err.Error())
				return
			}
			cp := *room
			writeUnicntvJSON(w, map[string]any{"ok": true, "room": cp})
			return
		}
		if len(s.state.Rooms) >= fedchatMaxRooms {
			writeUnicntvErr(w, http.StatusConflict, "too many rooms")
			return
		}
		now := time.Now().UnixMilli()
		room := &fedchatRoom{
			ID: id, Name: name,
			Joined: true, Created: now, LastTS: now,
		}
		s.state.Rooms[id] = room
		if err := s.saveLocked(); err != nil {
			log.Printf("fedchat: save state %s: %v", s.path, err)
			writeUnicntvErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		cp := *room
		writeUnicntvJSON(w, map[string]any{"ok": true, "room": cp})
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func handleFedchatRoomJoin(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST only", http.StatusMethodNotAllowed)
		return
	}
	if !fedchatGuard(w, r) {
		return
	}
	var req struct{ RoomID string `json:"room_id"` }
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&req); err != nil {
		writeUnicntvErr(w, unicntvErrStatus(err, http.StatusBadRequest), "invalid json: "+err.Error())
		return
	}
	s := fedchats
	s.mu.Lock()
	defer s.mu.Unlock()
	room, ok := s.state.Rooms[strings.TrimSpace(req.RoomID)]
	if !ok {
		writeUnicntvErr(w, http.StatusNotFound, "room not found")
		return
	}
	room.Joined = true
	if err := s.saveLocked(); err != nil {
		log.Printf("fedchat: save state %s: %v", s.path, err)
		writeUnicntvErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	cp := *room
	writeUnicntvJSON(w, map[string]any{"ok": true, "room": cp})
}

func handleFedchatRoomLeave(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST only", http.StatusMethodNotAllowed)
		return
	}
	if !fedchatGuard(w, r) {
		return
	}
	var req struct{ RoomID string `json:"room_id"` }
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&req); err != nil {
		writeUnicntvErr(w, unicntvErrStatus(err, http.StatusBadRequest), "invalid json: "+err.Error())
		return
	}
	room, ok := fedchats.getRoom(strings.TrimSpace(req.RoomID))
	if !ok {
		writeUnicntvErr(w, http.StatusNotFound, "room not found")
		return
	}
	if err := p2put.UnsubscribeTopic(room.ID); err != nil {
		log.Printf("fedchat: unsubscribe %s: %v", room.ID, err)
	}
	if err := p2put.LeaveTopic(room.ID); err != nil {
		writeUnicntvErr(w, http.StatusBadGateway, err.Error())
		return
	}
	s := fedchats
	s.mu.Lock()
	delete(s.state.Rooms, room.ID)
	delete(s.state.History, room.ID)
	if err := s.saveLocked(); err != nil {
		log.Printf("fedchat: save state %s: %v", s.path, err)
	}
	s.mu.Unlock()
	writeUnicntvJSON(w, map[string]any{"ok": true, "room_id": room.ID, "joined": false})
}

func handleFedchatMessages(w http.ResponseWriter, r *http.Request) {
	room, ok := fedchats.getRoom(strings.TrimSpace(r.URL.Query().Get("room_id")))
	if !ok {
		writeUnicntvErr(w, http.StatusNotFound, "room not found")
		return
	}
	switch r.Method {
	case http.MethodGet:
		var after int64
		if raw := r.URL.Query().Get("after"); raw != "" {
			n, err := strconv.ParseInt(raw, 10, 64)
			if err != nil || n < 0 {
				writeUnicntvErr(w, http.StatusBadRequest, "invalid after")
				return
			}
			after = n
		}
		limit := 100
		if raw := r.URL.Query().Get("limit"); raw != "" {
			n, err := strconv.Atoi(raw)
			if err != nil || n <= 0 || n > fedchatMaxHistory {
				writeUnicntvErr(w, http.StatusBadRequest, "invalid limit")
				return
			}
			limit = n
		}
		writeUnicntvJSON(w, map[string]any{"messages": fedchats.messages(room.ID, after, limit)})
	case http.MethodPost:
		if !fedchatGuard(w, r) {
			return
		}
		var req struct{ Text string `json:"text"` }
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, fedchatMaxText+4096)).Decode(&req); err != nil {
			writeUnicntvErr(w, unicntvErrStatus(err, http.StatusBadRequest), "invalid json: "+err.Error())
			return
		}
		text := strings.TrimSpace(req.Text)
		if text == "" {
			writeUnicntvErr(w, http.StatusBadRequest, "text is required")
			return
		}
		now := time.Now().UnixMilli()
		env := fedchatEnvelope{V: 1, Kind: "text", Room: room.ID, Text: text, TS: now}
		if err := fedchatPublish(room, env); err != nil {
			writeUnicntvErr(w, http.StatusBadGateway, err.Error())
			return
		}
		id, _ := unicntvNewID()
		fedchats.addMessage(fedchatMessage{
			ID: id, Room: room.ID, From: unicntvLocalPeerID(), Kind: "text",
			Text: text, TS: now, Self: true,
		})
		writeUnicntvJSON(w, map[string]any{"ok": true, "id": id, "ts": now})
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func handleFedchatFileUpload(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST only", http.StatusMethodNotAllowed)
		return
	}
	if !fedchatGuard(w, r) {
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, fedchatMaxUpload)
	mr, err := r.MultipartReader()
	if err != nil {
		writeUnicntvErr(w, unicntvErrStatus(err, http.StatusBadRequest), "multipart required: "+err.Error())
		return
	}
	roomID, fileID, name := "", "", ""
	var size int64
	for {
		part, err := mr.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			writeUnicntvErr(w, unicntvErrStatus(err, http.StatusBadRequest), err.Error())
			return
		}
		switch part.FormName() {
		case "room_id":
			b, e := io.ReadAll(io.LimitReader(part, 4096))
			part.Close()
			if e != nil {
				writeUnicntvErr(w, http.StatusBadRequest, e.Error())
				return
			}
			roomID = strings.TrimSpace(string(b))
		case "file":
			if fileID != "" {
				part.Close()
				continue
			}
			id, e := unicntvNewID()
			if e != nil {
				part.Close()
				writeUnicntvErr(w, http.StatusInternalServerError, e.Error())
				return
			}
			if e := os.MkdirAll(unicntvFiles.dir, 0o755); e != nil {
				part.Close()
				writeUnicntvErr(w, http.StatusInternalServerError, e.Error())
				return
			}
			path := filepath.Join(unicntvFiles.dir, id)
			f, e := os.Create(path)
			if e != nil {
				part.Close()
				writeUnicntvErr(w, http.StatusInternalServerError, e.Error())
				return
			}
			n, copyErr := io.Copy(f, io.LimitReader(part, unicntv.MaxFileSize+1))
			closeErr := f.Close()
			fileName := filepath.Base(part.FileName())
			part.Close()
			if copyErr != nil || closeErr != nil || n > unicntv.MaxFileSize {
				_ = os.Remove(path)
				writeUnicntvErr(w, http.StatusBadRequest, "file upload failed or too large")
				return
			}
			fileID, name, size = id, fileName, n
			if name == "" || name == "." || name == string(filepath.Separator) {
				name = id
			}
		default:
			part.Close()
		}
	}
	room, ok := fedchats.getRoom(roomID)
	if !ok || fileID == "" {
		if fileID != "" {
			_ = os.Remove(filepath.Join(unicntvFiles.dir, fileID))
		}
		writeUnicntvErr(w, http.StatusBadRequest, "room_id and file are required")
		return
	}
	if err := unicntvFiles.add(unicntvFileMeta{
		ID: fileID, Name: name, Size: size, TS: time.Now().UnixMilli(),
		Dir: "shared", Path: filepath.Join(unicntvFiles.dir, fileID),
	}); err != nil {
		_ = os.Remove(filepath.Join(unicntvFiles.dir, fileID))
		writeUnicntvErr(w, http.StatusInternalServerError, "save file meta: "+err.Error())
		return
	}
	now := time.Now().UnixMilli()
	env := fedchatEnvelope{
		V: 1, Kind: "file", Room: room.ID, FileID: fileID,
		Name: name, Size: size, TS: now,
	}
	pubErr := fedchatPublish(room, env)
	pubErrStr := ""
	if pubErr != nil {
		pubErrStr = pubErr.Error()
	}
	msgID, _ := unicntvNewID()
	fedchats.addMessage(fedchatMessage{
		ID: msgID, Room: room.ID, From: unicntvLocalPeerID(), Kind: "file",
		FileID: fileID, Name: name, Size: size, TS: now, Self: true,
	})
	writeUnicntvJSON(w, map[string]any{
		"ok": true, "id": msgID, "file_id": fileID,
		"name": name, "size": size, "publish_error": pubErrStr,
	})
}

func handleFedchatFileFetch(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST only", http.StatusMethodNotAllowed)
		return
	}
	if !fedchatGuard(w, r) {
		return
	}
	var req struct {
		PeerID string `json:"peer_id"`
		FileID string `json:"file_id"`
		Name   string `json:"name"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req); err != nil {
		writeUnicntvErr(w, unicntvErrStatus(err, http.StatusBadRequest), "invalid json: "+err.Error())
		return
	}
	req.PeerID = strings.TrimSpace(req.PeerID)
	req.FileID = strings.TrimSpace(req.FileID)
	if req.PeerID == "" || !validUnicntvFileID(req.FileID) {
		writeUnicntvErr(w, http.StatusBadRequest, "peer_id and valid file_id are required")
		return
	}
	if err := os.MkdirAll(unicntvFiles.dir, 0o755); err != nil {
		writeUnicntvErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	tmpPath := filepath.Join(unicntvFiles.dir, req.FileID+".part")
	finalPath := filepath.Join(unicntvFiles.dir, req.FileID)
	f, err := os.Create(tmpPath)
	if err != nil {
		writeUnicntvErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	n, fetchErr := unicntv.FetchFile(r.Context(), openUnicntvStream, req.PeerID, req.FileID, f, unicntv.MaxFileSize)
	closeErr := f.Close()
	if fetchErr != nil || closeErr != nil {
		_ = os.Remove(tmpPath)
		if fetchErr == nil {
			fetchErr = closeErr
		}
		writeUnicntvErr(w, unicntvErrStatus(fetchErr, http.StatusBadGateway), fetchErr.Error())
		return
	}
	if err := os.Rename(tmpPath, finalPath); err != nil {
		_ = os.Remove(tmpPath)
		writeUnicntvErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	name := filepath.Base(strings.TrimSpace(req.Name))
	if name == "" || name == "." || name == string(filepath.Separator) {
		name = req.FileID
	}
	meta := unicntvFileMeta{
		ID: req.FileID, Name: name, Size: n, TS: time.Now().UnixMilli(),
		Dir: "received", Path: finalPath,
	}
	if err := unicntvFiles.add(meta); err != nil {
		_ = os.Remove(finalPath)
		writeUnicntvErr(w, http.StatusInternalServerError, "save file meta: "+err.Error())
		return
	}
	writeUnicntvJSON(w, map[string]any{"ok": true, "id": meta.ID, "name": name, "size": n})
}

func handleFedchatFileDownload(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "GET only", http.StatusMethodNotAllowed)
		return
	}
	meta, ok := unicntvFiles.get(r.URL.Query().Get("id"))
	if !ok {
		writeUnicntvErr(w, http.StatusNotFound, "file not found")
		return
	}
	f, err := os.Open(meta.Path)
	if err != nil {
		status := http.StatusInternalServerError
		if os.IsNotExist(err) {
			status = http.StatusNotFound
		}
		writeUnicntvErr(w, status, err.Error())
		return
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		writeUnicntvErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if cd := mime.FormatMediaType("attachment", map[string]string{"filename": meta.Name}); cd != "" {
		w.Header().Set("Content-Disposition", cd)
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	http.ServeContent(w, r, meta.Name, info.ModTime(), f)
}

func handleFedchatPeers(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "GET only", http.StatusMethodNotAllowed)
		return
	}
	room, ok := fedchats.getRoom(strings.TrimSpace(r.URL.Query().Get("room_id")))
	if !ok {
		writeUnicntvErr(w, http.StatusNotFound, "room not found")
		return
	}
	peers := []string{}
	for _, entry := range p2put.CollectTopics() {
		if entry.Topic == room.ID {
			peers = entry.Peers
			break
		}
	}
	writeUnicntvJSON(w, map[string]any{"peers": peers})
}
