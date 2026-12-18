package main

import (
	"bytes"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// withSyncDir points the file sandbox at a temp dir for one test.
func withSyncDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	old := syncDir
	syncDir = dir
	t.Cleanup(func() { syncDir = old })
	return dir
}

// withPlainDataDir points the PlainApp data root at a temp dir.
func withPlainDataDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	old := plainDataDirFn
	plainDataDirFn = func() string { return dir }
	t.Cleanup(func() { plainDataDirFn = old })
	return dir
}

func TestPlainPathStaysInRoot(t *testing.T) {
	root := t.TempDir()
	for _, rel := range []string{"a/b", "/etc/passwd", "../../etc/passwd", `..\..\x`} {
		abs, err := plainPath(root, rel)
		if err != nil {
			continue // rejected is fine
		}
		if abs != root && !strings.HasPrefix(abs, root+string(filepath.Separator)) {
			t.Fatalf("%q escaped the root: %s", rel, abs)
		}
	}
}

func TestPlainFilesCRUD(t *testing.T) {
	dir := withSyncDir(t)
	if _, err := plainMkdir(map[string]any{"path": "sub"}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "sub", "a.txt"), []byte("x"), 0644); err != nil {
		t.Fatal(err)
	}
	res, err := plainListFiles(map[string]any{"path": "sub"})
	if err != nil {
		t.Fatal(err)
	}
	if n := len(res.(map[string]any)["entries"].([]plainEntry)); n != 1 {
		t.Fatalf("entries = %d, want 1", n)
	}
	if _, err := plainRename(map[string]any{"path": "sub/a.txt", "name": "b.txt"}); err != nil {
		t.Fatal(err)
	}
	if _, err := plainDelete(map[string]any{"path": "sub"}); err != nil {
		t.Fatal(err)
	}
	if _, err := plainDelete(map[string]any{"path": ""}); err == nil {
		t.Fatal("deleting the root must be refused")
	}
}

func TestPlainUpload(t *testing.T) {
	dir := withSyncDir(t)
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	fw, err := mw.CreateFormFile("file", "hello.txt")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = fw.Write([]byte("hi"))
	_ = mw.WriteField("path", "sub")
	_ = mw.Close()

	req := httptest.NewRequest("POST", "/api/plainapp/files/upload", &body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("Origin", "http://"+req.Host)
	req.Header.Set("X-Plainapp", "1")
	w := httptest.NewRecorder()
	handlePlainAPI(w, req)
	if w.Code != 200 {
		t.Fatalf("code = %d body = %s", w.Code, w.Body.String())
	}
	if _, err := os.Stat(filepath.Join(dir, "sub", "hello.txt")); err != nil {
		t.Fatal(err)
	}
}

func TestPlainMediaWhitelist(t *testing.T) {
	dir := withSyncDir(t)
	if err := os.WriteFile(filepath.Join(dir, "a.mp3"), []byte("ID3"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("x"), 0644); err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	handlePlainMedia(w, httptest.NewRequest("GET", "/plainapp/media?path=a.mp3", nil))
	if w.Code != 200 {
		t.Fatalf("mp3 code = %d", w.Code)
	}
	w = httptest.NewRecorder()
	handlePlainMedia(w, httptest.NewRequest("GET", "/plainapp/media?path=a.txt", nil))
	if w.Code != 404 {
		t.Fatalf("txt code = %d, want 404", w.Code)
	}
}

func TestPlainNotesCRUD(t *testing.T) {
	withPlainDataDir(t)
	if _, err := plainNotesSave(map[string]any{"name": "n1", "content": "# hi"}); err != nil {
		t.Fatal(err)
	}
	res, err := plainNotesGet(map[string]any{"name": "n1.md"})
	if err != nil {
		t.Fatal(err)
	}
	if got := res.(map[string]any)["content"]; got != "# hi" {
		t.Fatalf("content = %v", got)
	}
	list, err := plainNotesList(map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	if n := len(list.(map[string]any)["notes"].([]plainEntry)); n != 1 {
		t.Fatalf("notes = %d, want 1", n)
	}
	if _, err := plainNotesDelete(map[string]any{"name": "n1"}); err != nil {
		t.Fatal(err)
	}
}

func TestPlainBookmarks(t *testing.T) {
	withPlainDataDir(t)
	if _, err := plainBookmarksAdd(map[string]any{"url": "ftp://x"}); err == nil {
		t.Fatal("non-http URL must be rejected")
	}
	if _, err := plainBookmarksAdd(map[string]any{"title": "t", "url": "https://example.com"}); err != nil {
		t.Fatal(err)
	}
	res, err := plainBookmarksList(map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	list := res.(map[string]any)["bookmarks"].([]plainBookmark)
	if len(list) != 1 {
		t.Fatalf("bookmarks = %+v", list)
	}
	if _, err := plainBookmarksDelete(map[string]any{"id": list[0].ID}); err != nil {
		t.Fatal(err)
	}
	if got := plainLoadBookmarks(); len(got) != 0 {
		t.Fatalf("after delete = %+v", got)
	}
}

func TestPlainPageServes(t *testing.T) {
	w := httptest.NewRecorder()
	handlePlainPage(w, httptest.NewRequest("GET", "/fedlet/plainapp", nil))
	if w.Code != 200 {
		t.Fatalf("code = %d", w.Code)
	}
	if !strings.Contains(w.Body.String(), "PlainApp") {
		t.Fatal("page body missing the title")
	}
}

func TestPlainAPIRejectsMissingHeader(t *testing.T) {
	req := httptest.NewRequest("POST", "/api/plainapp/notes/list", strings.NewReader("{}"))
	req.Header.Set("Origin", "http://"+req.Host)
	w := httptest.NewRecorder()
	handlePlainAPI(w, req)
	if w.Code != http.StatusForbidden {
		t.Fatalf("code = %d, want 403", w.Code)
	}
}
