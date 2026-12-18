package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestArySameOrigin(t *testing.T) {
	cases := []struct {
		name, origin, referer string
		want                  bool
	}{
		{"none", "", "", true},
		{"same origin", "http://127.0.0.1:4004", "", true},
		{"cross origin", "https://evil.example", "", false},
		{"same referer", "", "http://127.0.0.1:4004/fedlet/aryterlink", true},
		{"cross referer", "", "https://evil.example/x", false},
	}
	for _, tc := range cases {
		req := httptest.NewRequest("POST", "http://127.0.0.1:4004/api/aryterlink/battery", strings.NewReader("{}"))
		if tc.origin != "" {
			req.Header.Set("Origin", tc.origin)
		}
		if tc.referer != "" {
			req.Header.Set("Referer", tc.referer)
		}
		if got := arySameOrigin(req); got != tc.want {
			t.Fatalf("%s: arySameOrigin = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestAryAPIRejectsMissingHeader(t *testing.T) {
	req := httptest.NewRequest("POST", "/api/aryterlink/battery", strings.NewReader("{}"))
	req.Header.Set("Origin", "http://"+req.Host)
	w := httptest.NewRecorder()
	handleAryAPI(w, req)
	if w.Code != http.StatusForbidden {
		t.Fatalf("code = %d, want 403", w.Code)
	}
}

func TestAryAPIUnknownAction(t *testing.T) {
	req := httptest.NewRequest("POST", "/api/aryterlink/nope", strings.NewReader("{}"))
	req.Header.Set("Origin", "http://"+req.Host)
	req.Header.Set("X-Aryterlink", "1")
	w := httptest.NewRecorder()
	handleAryAPI(w, req)
	if w.Code != http.StatusNotFound {
		t.Fatalf("code = %d, want 404", w.Code)
	}
}

func TestAryTerminalDisabled(t *testing.T) {
	old := aryTerminalOn
	aryTerminalOn = false
	defer func() { aryTerminalOn = old }()
	if _, err := aryTerminal(map[string]any{"cmd": "echo hi"}); err == nil {
		t.Fatal("terminal must be disabled by default")
	}
}

func TestAryTerminalRunsAndChangesDir(t *testing.T) {
	oldOn, oldRun := aryTerminalOn, runCmdsFn
	aryTerminalOn = true
	defer func() {
		aryTerminalOn = oldOn
		runCmdsFn = oldRun
	}()
	var gotCwd string
	runCmdsFn = func(timeout time.Duration, cwd string, name string, args ...string) (string, error) {
		gotCwd = cwd
		return "hi", nil
	}
	oldCwd := aryShellCwd()
	defer arySetCwd(oldCwd)

	res, err := aryTerminal(map[string]any{"cmd": "echo hi"})
	if err != nil {
		t.Fatalf("err = %v", err)
	}
	if m := res.(map[string]any); m["output"] != "hi" || m["success"] != true {
		t.Fatalf("res = %v", m)
	}
	if gotCwd == "" {
		t.Fatal("command must run in the shell cwd")
	}

	dir := t.TempDir()
	if _, err := aryTerminal(map[string]any{"cmd": "cd " + dir}); err != nil {
		t.Fatalf("cd err = %v", err)
	}
	if got := aryShellCwd(); got != dir {
		t.Fatalf("cwd = %q, want %q", got, dir)
	}
}

func TestArySMSSendValidatesNumber(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "termux-sms-send"), []byte("#!/bin/sh\nexit 0\n"), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	oldRun := runCmdsFn
	defer func() { runCmdsFn = oldRun }()
	var gotArgs []string
	runCmdsFn = func(timeout time.Duration, cwd string, name string, args ...string) (string, error) {
		gotArgs = args
		return "", nil
	}
	if _, err := arySMSSend(map[string]any{"number": "abc", "message": "x"}); err == nil {
		t.Fatal("invalid number must be rejected")
	}
	res, err := arySMSSend(map[string]any{"number": "+8613800138000", "message": "hi"})
	if err != nil {
		t.Fatalf("err = %v", err)
	}
	if m := res.(map[string]any); m["success"] != true {
		t.Fatalf("res = %v", m)
	}
	if len(gotArgs) < 2 || gotArgs[0] != "-n" {
		t.Fatalf("args = %v", gotArgs)
	}
}

func TestAryResServing(t *testing.T) {
	dir := t.TempDir()
	old := aryResDirFn
	aryResDirFn = func() string { return dir }
	defer func() { aryResDirFn = old }()
	if err := os.WriteFile(filepath.Join(dir, "a.jpg"), []byte("img"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "a.exe"), []byte("bin"), 0600); err != nil {
		t.Fatal(err)
	}

	w := httptest.NewRecorder()
	handleAryRes(w, httptest.NewRequest("GET", "/aryterlink/res/a.jpg", nil))
	if w.Code != 200 || w.Header().Get("Content-Type") != "image/jpeg" {
		t.Fatalf("code=%d ct=%q", w.Code, w.Header().Get("Content-Type"))
	}

	w = httptest.NewRecorder()
	handleAryRes(w, httptest.NewRequest("GET", "/aryterlink/res/a.exe", nil))
	if w.Code != 404 {
		t.Fatalf("disallowed ext code = %d, want 404", w.Code)
	}

	w = httptest.NewRecorder()
	handleAryRes(w, httptest.NewRequest("GET", "/aryterlink/res/..%2f..%2fetc%2fpasswd", nil))
	if w.Code != 404 {
		t.Fatalf("traversal code = %d, want 404", w.Code)
	}
}

func TestAryListResFiltersExtensions(t *testing.T) {
	dir := t.TempDir()
	old := aryResDirFn
	aryResDirFn = func() string { return dir }
	defer func() { aryResDirFn = old }()
	if err := os.WriteFile(filepath.Join(dir, "b.mp3"), []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	time.Sleep(10 * time.Millisecond)
	if err := os.WriteFile(filepath.Join(dir, "a.jpg"), []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "skip.txt"), []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	files := aryListRes()
	if len(files) != 2 {
		t.Fatalf("files = %+v", files)
	}
	if files[0].Name != "a.jpg" {
		t.Fatalf("newest first: %+v", files)
	}
}

func TestAryPageServes(t *testing.T) {
	w := httptest.NewRecorder()
	handleAryPage(w, httptest.NewRequest("GET", "/fedlet/aryterlink", nil))
	if w.Code != 200 {
		t.Fatalf("code = %d", w.Code)
	}
	if ct := w.Header().Get("Content-Type"); !strings.Contains(ct, "text/html") {
		t.Fatalf("content-type = %q", ct)
	}
	if w.Header().Get("Content-Security-Policy") == "" {
		t.Fatal("page must carry a CSP")
	}
	if !strings.Contains(w.Body.String(), "AryterLink") {
		t.Fatal("page body missing the title")
	}
}

func TestAryAPIDispatchStubbed(t *testing.T) {
	old, had := aryActions["__test__"]
	aryActions["__test__"] = func(map[string]any) (any, error) {
		return map[string]any{"success": true, "echo": "hello"}, nil
	}
	defer func() {
		if had {
			aryActions["__test__"] = old
		} else {
			delete(aryActions, "__test__")
		}
	}()
	req := httptest.NewRequest("POST", "/api/aryterlink/__test__", strings.NewReader(`{"x":1}`))
	req.Header.Set("Origin", "http://"+req.Host)
	req.Header.Set("X-Aryterlink", "1")
	w := httptest.NewRecorder()
	handleAryAPI(w, req)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "hello") {
		t.Fatalf("code=%d body=%s", w.Code, w.Body.String())
	}
}

func TestAryDownloadValidatesURL(t *testing.T) {
	if _, err := aryDownload(map[string]any{"url": "ftp://x"}); err == nil {
		t.Fatal("non-http URL must be rejected")
	}
	if _, err := aryDownload(map[string]any{"url": "file:///etc/passwd", "method": "wget"}); err == nil {
		t.Fatal("file URL must be rejected")
	}
}

func TestAryCapabilities(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "termux-battery-status"), []byte("#!/bin/sh\nexit 0\n"), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	res, err := aryCapabilities(map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	avail := res.(map[string]any)["available"].(map[string]bool)
	if !avail["termux-battery-status"] {
		t.Fatal("installed command must be reported available")
	}
	if avail["termux-sms-send"] {
		t.Fatal("missing command must be reported unavailable")
	}
}

func TestAryTerminalCdPrev(t *testing.T) {
	oldOn, oldRun := aryTerminalOn, runCmdsFn
	aryTerminalOn = true
	defer func() {
		aryTerminalOn = oldOn
		runCmdsFn = oldRun
	}()
	runCmdsFn = func(timeout time.Duration, cwd string, name string, args ...string) (string, error) {
		return "", nil
	}
	oldCwd := aryShellCwd()
	defer arySetCwd(oldCwd)

	first := t.TempDir()
	second := t.TempDir()
	if _, err := aryTerminal(map[string]any{"cmd": "cd " + first}); err != nil {
		t.Fatal(err)
	}
	if _, err := aryTerminal(map[string]any{"cmd": "cd " + second}); err != nil {
		t.Fatal(err)
	}
	if got := aryShellCwd(); got != second {
		t.Fatalf("cwd = %q, want %q", got, second)
	}
	if _, err := aryTerminal(map[string]any{"cmd": "cd -"}); err != nil {
		t.Fatal(err)
	}
	if got := aryShellCwd(); got != first {
		t.Fatalf("cd - = %q, want %q", got, first)
	}
}

func TestAryClampAndClean(t *testing.T) {
	if got := aryClamp(300, 0, 255); got != 255 {
		t.Fatalf("clamp high = %d", got)
	}
	if got := aryClamp(-5, 0, 255); got != 0 {
		t.Fatalf("clamp low = %d", got)
	}
	if got := aryClean("a\x00b\x01c", 10); got != "abc" {
		t.Fatalf("clean = %q", got)
	}
	if got := aryClean("abcdef", 3); got != "abc" {
		t.Fatalf("truncate = %q", got)
	}
}
