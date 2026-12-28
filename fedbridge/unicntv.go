package main

import (
	"context"
	"crypto/rand"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/envsh/libp2px/p2put"
	"github.com/envsh/libp2px/unicntv"
	"github.com/libp2p/go-libp2p/core/network"
)

//go:embed unicntv.html
var unicntvHTML string

const (
	unicntvMaxDMHistory  = 200
	unicntvMaxUploadSize = unicntv.MaxFileSize + (1 << 20)
)

type unicntvDMMessage struct {
	From    string `json:"from"`
	To      string `json:"to"`
	Content string `json:"content"`
	TS      int64  `json:"ts"`
	Self    bool   `json:"self"`
}

type unicntvDMHistory struct {
	mu     sync.Mutex
	byPeer map[string][]unicntvDMMessage
	path   string
}

var unicntvDMs = newUnicntvDMHistory()

func unicntvDMHistoryPath() string {
	if home, err := os.UserHomeDir(); err == nil {
		return filepath.Join(home, ".config", "fedlet", "unicntv-dm.json")
	}
	return filepath.Join(os.TempDir(), "fedlet-unicntv-dm.json")
}

func newUnicntvDMHistory() *unicntvDMHistory {
	h := &unicntvDMHistory{
		byPeer: make(map[string][]unicntvDMMessage),
		path:   unicntvDMHistoryPath(),
	}
	h.load()
	return h
}

func (h *unicntvDMHistory) load() {
	data, err := os.ReadFile(h.path)
	if err != nil {
		if !os.IsNotExist(err) {
			log.Printf("unicntv: load dm history: %v", err)
		}
		return
	}
	var loaded map[string][]unicntvDMMessage
	if err := json.Unmarshal(data, &loaded); err != nil {
		log.Printf("unicntv: load dm history: %v", err)
		return
	}
	for peer, list := range loaded {
		if peer == "" || len(list) == 0 {
			continue
		}
		if len(list) > unicntvMaxDMHistory {
			list = list[len(list)-unicntvMaxDMHistory:]
		}
		h.byPeer[peer] = list
	}
}

func (h *unicntvDMHistory) saveLocked() error {
	if h.path == "" {
		return nil
	}
	return unicntvWriteJSONAtomic(h.path, h.byPeer)
}

func (h *unicntvDMHistory) add(peer string, msg unicntvDMMessage) error {
	if peer == "" {
		return nil
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	list := append(h.byPeer[peer], msg)
	if len(list) > unicntvMaxDMHistory {
		list = list[len(list)-unicntvMaxDMHistory:]
	}
	h.byPeer[peer] = list
	return h.saveLocked()
}

func (h *unicntvDMHistory) list(peer string) []unicntvDMMessage {
	h.mu.Lock()
	defer h.mu.Unlock()
	src := h.byPeer[peer]
	out := make([]unicntvDMMessage, len(src))
	copy(out, src)
	return out
}

func (h *unicntvDMHistory) peers() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]string, 0, len(h.byPeer))
	for p := range h.byPeer {
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}

type unicntvFileMeta struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Size int64  `json:"size"`
	TS   int64  `json:"ts"`
	Dir  string `json:"dir"`
	Path string `json:"-"`
}

type unicntvFileStore struct {
	mu   sync.Mutex
	dir  string
	meta map[string]unicntvFileMeta
}

var unicntvFiles = newUnicntvFileStore()

func unicntvFilesDir() string {
	if home, err := os.UserHomeDir(); err == nil {
		return filepath.Join(home, ".config", "fedlet", "unicntv-files")
	}
	return filepath.Join(os.TempDir(), "fedlet-unicntv-files")
}

func (s *unicntvFileStore) metaPath() string {
	return filepath.Join(s.dir, "meta.json")
}

func newUnicntvFileStore() *unicntvFileStore {
	s := &unicntvFileStore{
		dir:  unicntvFilesDir(),
		meta: make(map[string]unicntvFileMeta),
	}
	s.load()
	return s
}

func (s *unicntvFileStore) load() {
	data, err := os.ReadFile(s.metaPath())
	if err != nil {
		if !os.IsNotExist(err) {
			log.Printf("unicntv: load file meta: %v", err)
		}
		s.scanOrphans()
		return
	}
	var metas []unicntvFileMeta
	if err := json.Unmarshal(data, &metas); err != nil {
		log.Printf("unicntv: load file meta: %v", err)
		s.scanOrphans()
		return
	}
	for _, meta := range metas {
		if !validUnicntvFileID(meta.ID) {
			continue
		}
		if meta.Dir != "shared" && meta.Dir != "received" {
			continue
		}
		path := filepath.Join(s.dir, meta.ID)
		info, err := os.Stat(path)
		if err != nil || info.IsDir() {
			continue
		}
		if meta.Name == "" {
			meta.Name = meta.ID
		}
		if meta.TS <= 0 {
			meta.TS = info.ModTime().UnixMilli()
		}
		meta.Path = path
		meta.Size = info.Size()
		s.meta[meta.ID] = meta
	}
}

func (s *unicntvFileStore) scanOrphans() {
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		id := e.Name()
		if id == "meta.json" || id == "meta.json.tmp" || !validUnicntvFileID(id) {
			continue
		}
		info, err := e.Info()
		if err != nil || info.IsDir() {
			continue
		}
		s.meta[id] = unicntvFileMeta{
			ID:   id,
			Name: id,
			Size: info.Size(),
			TS:   info.ModTime().UnixMilli(),
			Dir:  "received",
			Path: filepath.Join(s.dir, id),
		}
	}
}

func (s *unicntvFileStore) saveLocked() error {
	metas := make([]unicntvFileMeta, 0, len(s.meta))
	for _, m := range s.meta {
		metas = append(metas, m)
	}
	sort.Slice(metas, func(i, j int) bool { return metas[i].ID < metas[j].ID })
	return unicntvWriteJSONAtomic(s.metaPath(), metas)
}

func (s *unicntvFileStore) add(meta unicntvFileMeta) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.meta[meta.ID] = meta
	return s.saveLocked()
}

func (s *unicntvFileStore) get(id string) (unicntvFileMeta, bool) {
	s.mu.Lock()
	meta, ok := s.meta[id]
	s.mu.Unlock()
	return meta, ok
}

func (s *unicntvFileStore) list() []unicntvFileMeta {
	s.mu.Lock()
	out := make([]unicntvFileMeta, 0, len(s.meta))
	for _, m := range s.meta {
		out = append(out, m)
	}
	s.mu.Unlock()
	sort.Slice(out, func(i, j int) bool { return out[i].TS > out[j].TS })
	return out
}

func (s *unicntvFileStore) lookup(fileID string) (io.ReadCloser, int64, error) {
	meta, ok := s.get(fileID)
	if !ok {
		return nil, 0, fmt.Errorf("file not found: %s", fileID)
	}
	f, err := os.Open(meta.Path)
	if err != nil {
		return nil, 0, err
	}
	return f, meta.Size, nil
}

func init() {
	p2put.MustRegisterAbsProtocol(unicntv.ProtocolDM, handleUnicntvDMStream)
	p2put.MustRegisterAbsProtocol(unicntv.ProtocolFile, handleUnicntvFileStream)

	http.HandleFunc("/fedlet/unicntv", handleUnicntvPage)
	http.HandleFunc("/api/unicntv/dm", handleUnicntvDM)
	http.HandleFunc("/api/unicntv/files", handleUnicntvFiles)
	http.HandleFunc("/api/unicntv/files/download", handleUnicntvFileDownload)
	http.HandleFunc("/api/unicntv/files/fetch", handleUnicntvFileFetch)
	http.HandleFunc("/api/unicntv/files/announce", handleUnicntvFileAnnounce)
}

func handleUnicntvPage(w http.ResponseWriter, r *http.Request) {
	serveAsset(w, "unicntv.html", unicntvHTML, "text/html; charset=utf-8")
}

func openUnicntvStream(ctx context.Context, peerID, protoID string) (unicntv.Stream, error) {
	s, err := p2put.OpenStreamAbs(ctx, peerID, protoID)
	if err != nil {
		return nil, err
	}
	return s, nil
}

func unicntvLocalPeerID() string {
	if localPeerID != "" {
		return localPeerID
	}
	if board, err := p2put.CollectBoard(); err == nil {
		return board.PeerID
	}
	return ""
}

func writeUnicntvJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_ = json.NewEncoder(w).Encode(v)
}

func writeUnicntvErr(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "error": msg})
}

func unicntvErrStatus(err error, defaultStatus int) int {
	var maxErr *http.MaxBytesError
	switch {
	case errors.As(err, &maxErr):
		return http.StatusRequestEntityTooLarge
	case errors.Is(err, context.DeadlineExceeded):
		return http.StatusGatewayTimeout
	case errors.Is(err, context.Canceled):
		return http.StatusRequestTimeout
	}
	return defaultStatus
}

func unicntvSameOrigin(r *http.Request) bool {
	check := func(raw string) bool {
		u, err := url.Parse(raw)
		return err == nil && u.Host == r.Host
	}
	if o := r.Header.Get("Origin"); o != "" {
		return check(o)
	}
	if ref := r.Header.Get("Referer"); ref != "" {
		return check(ref)
	}
	return true
}

func unicntvGuard(w http.ResponseWriter, r *http.Request) bool {
	if r.Header.Get("X-Unicntv") != "1" || !unicntvSameOrigin(r) {
		writeUnicntvErr(w, http.StatusForbidden, "request rejected (same-origin page only)")
		return false
	}
	return true
}

func unicntvWriteJSONAtomic(path string, v any) error {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

func unicntvNewID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

func validUnicntvFileID(id string) bool {
	if len(id) == 0 || len(id) > unicntv.MaxFileID {
		return false
	}
	if id == "." || id == ".." {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_' || c == '.' {
			continue
		}
		return false
	}
	return !strings.Contains(id, "..")
}

func handleUnicntvDMStream(s network.Stream) {
	defer s.Close()
	remote := s.Conn().RemotePeer().String()
	err := unicntv.ServeDMStream(s, func(req *unicntv.DMRequest) {
		ts := req.Metadata.Timestamp
		if ts == 0 {
			ts = time.Now().UnixMilli()
		}
		if err := unicntvDMs.add(remote, unicntvDMMessage{
			From:    remote,
			To:      unicntvLocalPeerID(),
			Content: req.Content,
			TS:      ts,
			Self:    false,
		}); err != nil {
			log.Printf("unicntv: save dm history: %v", err)
		}
	})
	if err != nil {
		log.Printf("unicntv: dm stream from %s: %v", remote, err)
	}
}

func handleUnicntvDM(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		peerID := r.URL.Query().Get("peer_id")
		if peerID == "" {
			writeUnicntvJSON(w, map[string]any{"peers": unicntvDMs.peers()})
			return
		}
		writeUnicntvJSON(w, map[string]any{"messages": unicntvDMs.list(peerID)})
	case http.MethodPost:
		if !unicntvGuard(w, r) {
			return
		}
		var req struct {
			PeerID  string `json:"peer_id"`
			Content string `json:"content"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req); err != nil {
			writeUnicntvErr(w, unicntvErrStatus(err, http.StatusBadRequest), "invalid json: "+err.Error())
			return
		}
		req.PeerID = strings.TrimSpace(req.PeerID)
		if req.PeerID == "" || req.Content == "" {
			writeUnicntvErr(w, http.StatusBadRequest, "peer_id and content are required")
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		defer cancel()
		if err := unicntv.SendDM(ctx, openUnicntvStream, req.PeerID, req.Content); err != nil {
			writeUnicntvErr(w, http.StatusBadGateway, err.Error())
			return
		}
		if err := unicntvDMs.add(req.PeerID, unicntvDMMessage{
			From:    unicntvLocalPeerID(),
			To:      req.PeerID,
			Content: req.Content,
			TS:      time.Now().UnixMilli(),
			Self:    true,
		}); err != nil {
			log.Printf("unicntv: save dm history: %v", err)
		}
		writeUnicntvJSON(w, map[string]any{"ok": true, "peer_id": req.PeerID})
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func handleUnicntvFileStream(s network.Stream) {
	defer s.Close()
	remote := s.Conn().RemotePeer().String()
	if err := unicntv.HandleFileStream(s, unicntvFiles.lookup); err != nil {
		log.Printf("unicntv: file stream from %s: %v", remote, err)
	}
}

func handleUnicntvFiles(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		writeUnicntvJSON(w, map[string]any{"files": unicntvFiles.list()})
	case http.MethodPost:
		if !unicntvGuard(w, r) {
			return
		}
		handleUnicntvFileUpload(w, r)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func handleUnicntvFileUpload(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, unicntvMaxUploadSize)
	mr, err := r.MultipartReader()
	if err != nil {
		writeUnicntvErr(w, unicntvErrStatus(err, http.StatusBadRequest), "multipart required: "+err.Error())
		return
	}
	if err := os.MkdirAll(unicntvFiles.dir, 0o755); err != nil {
		writeUnicntvErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	for {
		part, err := mr.NextPart()
		if err == io.EOF {
			writeUnicntvErr(w, http.StatusBadRequest, "missing file field")
			return
		}
		if err != nil {
			writeUnicntvErr(w, unicntvErrStatus(err, http.StatusBadRequest), err.Error())
			return
		}
		if part.FormName() != "file" {
			part.Close()
			continue
		}
		name := filepath.Base(part.FileName())
		if name == "" || name == "." || name == string(filepath.Separator) {
			name = "file"
		}
		id, err := unicntvNewID()
		if err != nil {
			part.Close()
			writeUnicntvErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		tmpPath := filepath.Join(unicntvFiles.dir, id+".part")
		finalPath := filepath.Join(unicntvFiles.dir, id)
		f, err := os.Create(tmpPath)
		if err != nil {
			part.Close()
			writeUnicntvErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		n, copyErr := io.Copy(f, io.LimitReader(part, unicntv.MaxFileSize+1))
		closeErr := f.Close()
		part.Close()
		if copyErr != nil {
			_ = os.Remove(tmpPath)
			writeUnicntvErr(w, unicntvErrStatus(copyErr, http.StatusBadRequest), copyErr.Error())
			return
		}
		if closeErr != nil {
			_ = os.Remove(tmpPath)
			writeUnicntvErr(w, http.StatusInternalServerError, closeErr.Error())
			return
		}
		if n > unicntv.MaxFileSize {
			_ = os.Remove(tmpPath)
			writeUnicntvErr(w, http.StatusRequestEntityTooLarge, "file too large")
			return
		}
		if err := os.Rename(tmpPath, finalPath); err != nil {
			_ = os.Remove(tmpPath)
			writeUnicntvErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		meta := unicntvFileMeta{
			ID:   id,
			Name: name,
			Size: n,
			TS:   time.Now().UnixMilli(),
			Dir:  "shared",
			Path: finalPath,
		}
		if err := unicntvFiles.add(meta); err != nil {
			log.Printf("unicntv: save file meta: %v", err)
		}
		announced := true
		announceErr := ""
		if err := publishBytes(unicntv.TopicFile, []byte(id)); err != nil {
			announced = false
			announceErr = err.Error()
		}
		writeUnicntvJSON(w, map[string]any{
			"ok":             true,
			"id":             meta.ID,
			"name":           meta.Name,
			"size":           meta.Size,
			"announced":      announced,
			"announce_error": announceErr,
		})
		return
	}
}

func handleUnicntvFileDownload(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "GET only", http.StatusMethodNotAllowed)
		return
	}
	id := r.URL.Query().Get("id")
	meta, ok := unicntvFiles.get(id)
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

func handleUnicntvFileFetch(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST only", http.StatusMethodNotAllowed)
		return
	}
	if !unicntvGuard(w, r) {
		return
	}
	var req struct {
		PeerID string `json:"peer_id"`
		FileID string `json:"file_id"`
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
	meta := unicntvFileMeta{
		ID:   req.FileID,
		Name: req.FileID,
		Size: n,
		TS:   time.Now().UnixMilli(),
		Dir:  "received",
		Path: finalPath,
	}
	if err := unicntvFiles.add(meta); err != nil {
		log.Printf("unicntv: save file meta: %v", err)
	}
	writeUnicntvJSON(w, map[string]any{"ok": true, "id": meta.ID, "size": meta.Size})
}

func handleUnicntvFileAnnounce(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST only", http.StatusMethodNotAllowed)
		return
	}
	if !unicntvGuard(w, r) {
		return
	}
	var req struct {
		ID string `json:"id"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req); err != nil {
		writeUnicntvErr(w, unicntvErrStatus(err, http.StatusBadRequest), "invalid json: "+err.Error())
		return
	}
	req.ID = strings.TrimSpace(req.ID)
	if _, ok := unicntvFiles.get(req.ID); !ok {
		writeUnicntvErr(w, http.StatusNotFound, "file not found")
		return
	}
	if err := publishBytes(unicntv.TopicFile, []byte(req.ID)); err != nil {
		writeUnicntvErr(w, http.StatusBadGateway, err.Error())
		return
	}
	writeUnicntvJSON(w, map[string]any{"ok": true, "announced": true})
}
