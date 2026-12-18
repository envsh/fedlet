package main

// PlainApp page: a local web portal for files, media, notes and bookmarks,
// inspired by plainhub/plain-app (AGPL-3.0: features only, no code copied).
// Like the other fedlet pages it has no login; mutating calls are POSTs that
// must come from the page itself.

import (
	_ "embed"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"
)

//go:embed plainapp.html
var plainappHTML string

func init() {
	http.HandleFunc("/fedlet/plainapp", handlePlainPage)
	http.HandleFunc("/api/plainapp/", handlePlainAPI)
	http.HandleFunc("/plainapp/media", handlePlainMedia)
	http.HandleFunc("/plainapp/dl", handlePlainDownload)
}

// plainDataDir is the PlainApp data root (notes, bookmarks).
func plainDataDir() string {
	home, err := os.UserHomeDir()
	if err != nil {
		home = "/tmp"
	}
	return filepath.Join(home, ".config", "fedlet", "plainapp")
}

// plainDataDirFn is the data-dir seam for tests.
var plainDataDirFn = plainDataDir

// plainRoot is the file sandbox: it follows the same syncDir as /stfile/.
func plainRoot() (string, error) {
	if syncDir == "" {
		return "", errors.New("no sync dir configured")
	}
	return filepath.Clean(syncDir), nil
}

// plainPath resolves rel inside root with the same traversal guard as stfile.
func plainPath(root, rel string) (string, error) {
	rel = path.Clean("/" + strings.TrimPrefix(rel, "/"))[1:]
	abs := filepath.Join(root, filepath.FromSlash(rel))
	if abs != root && !strings.HasPrefix(abs, root+string(filepath.Separator)) {
		return "", errors.New("path escapes the root")
	}
	return abs, nil
}

// plainJSON writes one JSON reply.
func plainJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_ = json.NewEncoder(w).Encode(v)
}

// plainErr writes the uniform failure envelope.
func plainErr(w http.ResponseWriter, msg string) {
	plainJSON(w, map[string]any{"success": false, "error": msg})
}

// plainStr reads a payload string field.
func plainStr(m map[string]any, k string) string {
	if v, ok := m[k].(string); ok {
		return strings.TrimSpace(v)
	}
	return ""
}

// handlePlainPage serves the PlainApp page.
func handlePlainPage(w http.ResponseWriter, r *http.Request) {
	serveAsset(w, "plainapp.html", plainappHTML, "text/html; charset=utf-8")
}

// plainSameOrigin rejects drive-by requests from other websites: a
// cross-origin POST carries an Origin (or a mismatched Referer).
func plainSameOrigin(r *http.Request) bool {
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

// handlePlainAPI dispatches the JSON actions; upload is multipart.
func handlePlainAPI(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST only", http.StatusMethodNotAllowed)
		return
	}
	if r.Header.Get("X-Plainapp") != "1" || !plainSameOrigin(r) {
		http.Error(w, "request rejected (same-origin page only)", http.StatusForbidden)
		return
	}
	action := strings.TrimPrefix(r.URL.Path, "/api/plainapp/")
	if action == "files/upload" {
		plainUpload(w, r)
		return
	}
	payload := map[string]any{}
	_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&payload)

	var (
		res any
		err error
	)
	switch action {
	case "files/list":
		res, err = plainListFiles(payload)
	case "files/mkdir":
		res, err = plainMkdir(payload)
	case "files/rename":
		res, err = plainRename(payload)
	case "files/delete":
		res, err = plainDelete(payload)
	case "notes/list":
		res, err = plainNotesList(payload)
	case "notes/get":
		res, err = plainNotesGet(payload)
	case "notes/save":
		res, err = plainNotesSave(payload)
	case "notes/delete":
		res, err = plainNotesDelete(payload)
	case "bookmarks/list":
		res, err = plainBookmarksList(payload)
	case "bookmarks/add":
		res, err = plainBookmarksAdd(payload)
	case "bookmarks/delete":
		res, err = plainBookmarksDelete(payload)
	case "rss/list":
		res, err = plainRSSList(payload)
	case "rss/add":
		res, err = plainRSSAdd(payload)
	case "rss/remove":
		res, err = plainRSSRemove(payload)
	case "rss/fetch":
		res, err = plainRSSFetch(payload)
	case "rss/items":
		res, err = plainRSSItemsReply(payload)
	case "apps":
		res, err = plainApps(payload)
	case "notifications":
		res, err = plainNotifications(payload)
	default:
		http.NotFound(w, r)
		return
	}
	if err != nil {
		plainErr(w, err.Error())
		return
	}
	plainJSON(w, res)
}

// ---- files ----

// plainEntry is one directory entry.
type plainEntry struct {
	Name  string `json:"name"`
	Dir   bool   `json:"dir"`
	Size  int64  `json:"size"`
	Mtime int64  `json:"mtime"`
}

// plainListFiles lists one directory inside the sandbox.
func plainListFiles(p map[string]any) (any, error) {
	root, err := plainRoot()
	if err != nil {
		return nil, err
	}
	rel := plainStr(p, "path")
	abs, err := plainPath(root, rel)
	if err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(abs)
	if err != nil {
		return nil, err
	}
	out := make([]plainEntry, 0, len(entries))
	for _, e := range entries {
		info, ierr := e.Info()
		if ierr != nil {
			continue
		}
		out = append(out, plainEntry{Name: e.Name(), Dir: e.IsDir(), Size: info.Size(), Mtime: info.ModTime().Unix()})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Dir != out[j].Dir {
			return out[i].Dir
		}
		return out[i].Name < out[j].Name
	})
	return map[string]any{"success": true, "path": rel, "entries": out}, nil
}

// plainMkdir creates a directory inside the sandbox.
func plainMkdir(p map[string]any) (any, error) {
	root, err := plainRoot()
	if err != nil {
		return nil, err
	}
	abs, err := plainPath(root, plainStr(p, "path"))
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(abs, 0755); err != nil {
		return nil, err
	}
	return map[string]any{"success": true}, nil
}

// plainRename renames one entry, keeping both ends inside the sandbox.
func plainRename(p map[string]any) (any, error) {
	root, err := plainRoot()
	if err != nil {
		return nil, err
	}
	from, err := plainPath(root, plainStr(p, "path"))
	if err != nil {
		return nil, err
	}
	name := filepath.Base(plainStr(p, "name"))
	if name == "" || name == "." || name == "/" {
		return nil, errors.New("invalid name")
	}
	to := filepath.Join(filepath.Dir(from), name)
	if err := os.Rename(from, to); err != nil {
		return nil, err
	}
	return map[string]any{"success": true}, nil
}

// plainDelete removes one entry (never the sandbox root itself).
func plainDelete(p map[string]any) (any, error) {
	root, err := plainRoot()
	if err != nil {
		return nil, err
	}
	abs, err := plainPath(root, plainStr(p, "path"))
	if err != nil {
		return nil, err
	}
	if abs == root {
		return nil, errors.New("refusing to delete the root")
	}
	if err := os.RemoveAll(abs); err != nil {
		return nil, err
	}
	return map[string]any{"success": true}, nil
}

// plainUpload stores one multipart file under the given directory.
func plainUpload(w http.ResponseWriter, r *http.Request) {
	root, err := plainRoot()
	if err != nil {
		plainErr(w, err.Error())
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 32<<20)
	if err := r.ParseMultipartForm(32 << 20); err != nil {
		plainErr(w, err.Error())
		return
	}
	dir, err := plainPath(root, r.FormValue("path"))
	if err != nil {
		plainErr(w, err.Error())
		return
	}
	if err := os.MkdirAll(dir, 0755); err != nil {
		plainErr(w, err.Error())
		return
	}
	headers := r.MultipartForm.File["file"]
	if len(headers) == 0 {
		plainErr(w, "no file")
		return
	}
	saved := make([]string, 0, len(headers))
	for _, hdr := range headers {
		name := filepath.Base(hdr.Filename)
		if name == "" || name == "." || name == "/" {
			plainJSON(w, map[string]any{"success": false, "error": "invalid filename", "files": saved})
			return
		}
		src, err := hdr.Open()
		if err != nil {
			plainJSON(w, map[string]any{"success": false, "error": err.Error(), "files": saved})
			return
		}
		dst, err := os.Create(filepath.Join(dir, name))
		if err != nil {
			src.Close()
			plainJSON(w, map[string]any{"success": false, "error": err.Error(), "files": saved})
			return
		}
		_, cerr := io.Copy(dst, src)
		dst.Close()
		src.Close()
		if cerr != nil {
			plainJSON(w, map[string]any{"success": false, "error": cerr.Error(), "files": saved})
			return
		}
		saved = append(saved, name)
	}
	plainJSON(w, map[string]any{"success": true, "files": saved})
}

// plainMediaExt is the stream/download extension allowlist.
var plainMediaExt = map[string]bool{
	".jpg": true, ".jpeg": true, ".png": true, ".gif": true, ".webp": true,
	".mp3": true, ".m4a": true, ".ogg": true, ".wav": true, ".flac": true,
	".mp4": true, ".webm": true, ".mkv": true,
}

// handlePlainMedia streams one media file (Range is handled by ServeFile).
func handlePlainMedia(w http.ResponseWriter, r *http.Request) {
	plainServeFile(w, r, true)
}

// handlePlainDownload serves any sandbox file as an attachment.
func handlePlainDownload(w http.ResponseWriter, r *http.Request) {
	plainServeFile(w, r, false)
}

// plainServeFile resolves ?path= inside the sandbox and serves it.
func plainServeFile(w http.ResponseWriter, r *http.Request, mediaOnly bool) {
	root, err := plainRoot()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	abs, err := plainPath(root, r.URL.Query().Get("path"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	info, err := os.Stat(abs)
	if err != nil || info.IsDir() {
		http.NotFound(w, r)
		return
	}
	if mediaOnly && !plainMediaExt[strings.ToLower(filepath.Ext(abs))] {
		http.NotFound(w, r)
		return
	}
	if !mediaOnly {
		w.Header().Set("Content-Disposition", `attachment; filename="`+filepath.Base(abs)+`"`)
	}
	http.ServeFile(w, r, abs)
}

// ---- notes ----

// plainNotesDir is where markdown notes live.
func plainNotesDir() string {
	return filepath.Join(plainDataDirFn(), "notes")
}

// plainNotePath resolves one note name (basename, .md).
func plainNotePath(name string) (string, error) {
	name = filepath.Base(strings.TrimSpace(name))
	if name == "" || name == "." || name == "/" {
		return "", errors.New("invalid note name")
	}
	if !strings.HasSuffix(strings.ToLower(name), ".md") {
		name += ".md"
	}
	return filepath.Join(plainNotesDir(), name), nil
}

// plainNotesList lists the notes (newest first).
func plainNotesList(p map[string]any) (any, error) {
	entries, err := os.ReadDir(plainNotesDir())
	if err != nil {
		if os.IsNotExist(err) {
			return map[string]any{"success": true, "notes": []plainEntry{}}, nil
		}
		return nil, err
	}
	out := make([]plainEntry, 0, len(entries))
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(strings.ToLower(e.Name()), ".md") {
			continue
		}
		info, ierr := e.Info()
		if ierr != nil {
			continue
		}
		out = append(out, plainEntry{Name: e.Name(), Size: info.Size(), Mtime: info.ModTime().Unix()})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Mtime > out[j].Mtime })
	return map[string]any{"success": true, "notes": out}, nil
}

// plainNotesGet returns one note's content.
func plainNotesGet(p map[string]any) (any, error) {
	abs, err := plainNotePath(plainStr(p, "name"))
	if err != nil {
		return nil, err
	}
	b, err := os.ReadFile(abs)
	if err != nil {
		return nil, err
	}
	return map[string]any{"success": true, "name": filepath.Base(abs), "content": string(b)}, nil
}

// plainNotesSave writes one note (1MB cap).
func plainNotesSave(p map[string]any) (any, error) {
	abs, err := plainNotePath(plainStr(p, "name"))
	if err != nil {
		return nil, err
	}
	content := plainStr(p, "content")
	if len(content) > 1<<20 {
		return nil, errors.New("note too large")
	}
	if err := os.MkdirAll(plainNotesDir(), 0700); err != nil {
		return nil, err
	}
	if err := os.WriteFile(abs, []byte(content), 0600); err != nil {
		return nil, err
	}
	return map[string]any{"success": true, "name": filepath.Base(abs)}, nil
}

// plainNotesDelete removes one note.
func plainNotesDelete(p map[string]any) (any, error) {
	abs, err := plainNotePath(plainStr(p, "name"))
	if err != nil {
		return nil, err
	}
	if err := os.Remove(abs); err != nil {
		return nil, err
	}
	return map[string]any{"success": true}, nil
}

// ---- bookmarks ----

// plainBookmark is one saved link.
type plainBookmark struct {
	ID      string `json:"id"`
	Title   string `json:"title"`
	URL     string `json:"url"`
	Created int64  `json:"created"`
}

// plainBookmarksFile is the bookmark store.
func plainBookmarksFile() string {
	return filepath.Join(plainDataDirFn(), "bookmarks.json")
}

// plainLoadBookmarks reads the store (missing file = empty).
func plainLoadBookmarks() []plainBookmark {
	b, err := os.ReadFile(plainBookmarksFile())
	if err != nil {
		return nil
	}
	var list []plainBookmark
	if json.Unmarshal(b, &list) != nil {
		return nil
	}
	return list
}

// plainSaveBookmarks writes the store.
func plainSaveBookmarks(list []plainBookmark) error {
	if err := os.MkdirAll(plainDataDirFn(), 0700); err != nil {
		return err
	}
	b, err := json.MarshalIndent(list, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(plainBookmarksFile(), b, 0600)
}

// plainBookmarksList returns all bookmarks (newest first).
func plainBookmarksList(p map[string]any) (any, error) {
	list := plainLoadBookmarks()
	sort.Slice(list, func(i, j int) bool { return list[i].Created > list[j].Created })
	return map[string]any{"success": true, "bookmarks": list}, nil
}

// plainBookmarksAdd appends one http(s) bookmark.
func plainBookmarksAdd(p map[string]any) (any, error) {
	u := plainStr(p, "url")
	if !strings.HasPrefix(u, "http://") && !strings.HasPrefix(u, "https://") {
		return nil, errors.New("only http/https URLs allowed")
	}
	title := plainStr(p, "title")
	if title == "" {
		title = u
	}
	list := append(plainLoadBookmarks(), plainBookmark{
		ID:      strconv.FormatInt(time.Now().UnixNano(), 36),
		Title:   title,
		URL:     u,
		Created: time.Now().Unix(),
	})
	if err := plainSaveBookmarks(list); err != nil {
		return nil, err
	}
	return map[string]any{"success": true}, nil
}

// plainBookmarksDelete removes one bookmark by id.
func plainBookmarksDelete(p map[string]any) (any, error) {
	id := plainStr(p, "id")
	list := plainLoadBookmarks()
	out := list[:0]
	for _, b := range list {
		if b.ID != id {
			out = append(out, b)
		}
	}
	if err := plainSaveBookmarks(out); err != nil {
		return nil, err
	}
	return map[string]any{"success": true}, nil
}

// ---- apps ----

// plainAppDirs are the Linux .desktop locations (a seam for tests).
var plainAppDirs = []string{"/usr/share/applications", "/usr/local/share/applications"}

// plainAppEntry is one installed application.
type plainAppEntry struct {
	Name   string `json:"name"`
	Detail string `json:"detail,omitempty"`
}

// plainApps lists installed applications: Android packages via pm, Linux
// .desktop entries, macOS /Applications bundles.
func plainApps(p map[string]any) (any, error) {
	var out []plainAppEntry
	switch runtime.GOOS {
	case "android":
		text, err := runCmdsFn(10*time.Second, "", "pm", "list", "packages")
		if err != nil {
			return nil, err
		}
		for _, line := range strings.Split(text, "\n") {
			if name := strings.TrimSpace(strings.TrimPrefix(line, "package:")); name != "" {
				out = append(out, plainAppEntry{Name: name})
			}
		}
	case "darwin":
		entries, err := os.ReadDir("/Applications")
		if err != nil {
			return nil, err
		}
		for _, e := range entries {
			if strings.HasSuffix(e.Name(), ".app") {
				out = append(out, plainAppEntry{Name: strings.TrimSuffix(e.Name(), ".app"), Detail: "app"})
			}
		}
	default:
		dirs := append([]string{}, plainAppDirs...)
		if home, err := os.UserHomeDir(); err == nil {
			dirs = append(dirs, filepath.Join(home, ".local", "share", "applications"))
		}
		for _, dir := range dirs {
			entries, err := os.ReadDir(dir)
			if err != nil {
				continue
			}
			for _, e := range entries {
				if e.IsDir() || !strings.HasSuffix(e.Name(), ".desktop") {
					continue
				}
				b, err := os.ReadFile(filepath.Join(dir, e.Name()))
				if err != nil {
					continue
				}
				name, exec, hidden := parseDesktopEntry(string(b))
				if name == "" || hidden == "true" {
					continue
				}
				out = append(out, plainAppEntry{Name: name, Detail: exec})
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return strings.ToLower(out[i].Name) < strings.ToLower(out[j].Name) })
	return map[string]any{"success": true, "apps": out}, nil
}

// parseDesktopEntry extracts Name, Exec and NoDisplay from a .desktop file.
func parseDesktopEntry(text string) (name, exec, hidden string) {
	inMain := false
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if line == "[Desktop Entry]" {
			inMain = true
			continue
		}
		if strings.HasPrefix(line, "[") {
			inMain = false
			continue
		}
		if !inMain {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		switch k {
		case "Name":
			name = v
		case "Exec":
			exec = v
		case "NoDisplay":
			hidden = v
		}
	}
	return name, exec, hidden
}

// ---- notifications ----

// plainNotifications mirrors phone notifications. Only Termux:API exposes a
// list; the desktop notification daemons do not, so they answer empty.
func plainNotifications(p map[string]any) (any, error) {
	if termuxHas("termux-notification-list") {
		out, err := runCmdsFn(10*time.Second, "", "termux-notification-list")
		if err != nil {
			return nil, err
		}
		var v any
		if json.Unmarshal([]byte(out), &v) == nil {
			return map[string]any{"success": true, "notifications": v}, nil
		}
		return map[string]any{"success": true, "output": out}, nil
	}
	return map[string]any{"success": true, "notifications": []any{}, "note": "notification list needs Termux:API (Android)"}, nil
}
