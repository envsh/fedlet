package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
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
	files, err := aryListRes()
	if err != nil {
		t.Fatal(err)
	}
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
	reply := res.(map[string]any)
	avail := reply["available"].(map[string]bool)
	if !avail["termux-battery-status"] {
		t.Fatal("installed command must be reported available")
	}
	if avail["termux-sms-send"] {
		t.Fatal("missing command must be reported unavailable")
	}
	if reply["native"] == nil {
		t.Fatal("native backend map missing")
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

func TestAryHistoryRing(t *testing.T) {
	aryHistoryMu.Lock()
	old := append([]string(nil), aryHistory...)
	aryHistory = nil
	aryHistoryMu.Unlock()
	defer func() {
		aryHistoryMu.Lock()
		aryHistory = old
		aryHistoryMu.Unlock()
	}()

	aryHistoryAdd("a")
	aryHistoryAdd("a") // consecutive duplicate dropped
	aryHistoryAdd("b")
	if got := aryHistoryList(); strings.Join(got, ",") != "a,b" {
		t.Fatalf("history = %v", got)
	}
	for i := 0; i < aryHistoryMax+5; i++ {
		aryHistoryAdd("c" + strconv.Itoa(i))
	}
	if n := len(aryHistoryList()); n != aryHistoryMax {
		t.Fatalf("history len = %d, want %d", n, aryHistoryMax)
	}
}

func TestAryBatteryNativeLinux(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("linux sysfs battery")
	}
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "BAT0"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "BAT0", "capacity"), []byte("77\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "BAT0", "status"), []byte("Charging\n"), 0644); err != nil {
		t.Fatal(err)
	}
	old := aryPowerSupplyDir
	aryPowerSupplyDir = dir
	defer func() { aryPowerSupplyDir = old }()
	v, ok := aryBatteryNative()
	if !ok || v["percentage"] != 77 || v["status"] != "Charging" {
		t.Fatalf("battery = %v ok=%v", v, ok)
	}
}

func TestParsePmsetBatt(t *testing.T) {
	pct, status := parsePmsetBatt("Now drawing from 'Battery Power'\n -InternalBattery-0 (id=1234567)\t85%; discharging; 4:12 remaining present: true")
	if pct != 85 || status != "DISCHARGING" {
		t.Fatalf("pct=%d status=%q", pct, status)
	}
}

func TestAryClipboardNativeGet(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("linux clipboard tools")
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "xclip"), []byte("#!/bin/sh\necho clip-content\n"), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	res, err := aryClipboardGet(map[string]any{})
	if err != nil {
		t.Fatalf("err = %v", err)
	}
	if got := res.(map[string]any)["content"]; got != "clip-content" {
		t.Fatalf("content = %v", got)
	}
}

func TestAryNotifyNative(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("linux notify-send")
	}
	dir := t.TempDir()
	flag := filepath.Join(dir, "notify.flag")
	if err := os.WriteFile(filepath.Join(dir, "notify-send"), []byte("#!/bin/sh\nprintf '%s' \"$*\" > "+flag+"\n"), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	res, ok := aryNotify("title", "body", "")
	if !ok || res["success"] != true {
		t.Fatalf("notify-send stub not used: %v/%v", res, ok)
	}
	b, err := os.ReadFile(flag)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), "title body") {
		t.Fatalf("notify args = %q", b)
	}
}

func TestReadBacklight(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "intel_backlight"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "intel_backlight", "brightness"), []byte("500\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "intel_backlight", "max_brightness"), []byte("1000\n"), 0644); err != nil {
		t.Fatal(err)
	}
	old := aryBacklightDir
	aryBacklightDir = dir
	defer func() { aryBacklightDir = old }()
	cur, max, ok := readBacklight()
	if !ok || cur != 500 || max != 1000 {
		t.Fatalf("cur=%d max=%d ok=%v", cur, max, ok)
	}
}

func TestAryBrightnessNativeQuery(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("linux backlight")
	}
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "intel_backlight"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "intel_backlight", "brightness"), []byte("500\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "intel_backlight", "max_brightness"), []byte("1000\n"), 0644); err != nil {
		t.Fatal(err)
	}
	old := aryBacklightDir
	aryBacklightDir = dir
	defer func() { aryBacklightDir = old }()
	t.Setenv("PATH", t.TempDir()) // no brightnessctl
	v, ok := aryBrightnessNative(false, 0)
	if !ok || v["level"] != 127 {
		t.Fatalf("v=%v ok=%v", v, ok)
	}
}

func TestArySensorNative(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("linux hwmon")
	}
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "hwmon0"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "hwmon0", "name"), []byte("coretemp\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "hwmon0", "temp1_input"), []byte("42000\n"), 0644); err != nil {
		t.Fatal(err)
	}
	old := aryHwmonDir
	aryHwmonDir = dir
	defer func() { aryHwmonDir = old }()
	list, ok := arySensorNative()
	if !ok || len(list) != 1 || list[0] != "coretemp:temp1_input" {
		t.Fatalf("list=%v ok=%v", list, ok)
	}
}

func TestAryDownloadNativeFallback(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix shell stub")
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "curl"), []byte("#!/bin/sh\nexit 0\n"), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	base := t.TempDir()
	old := aryResDirFn
	aryResDirFn = func() string { return base + "/res" }
	defer func() { aryResDirFn = old }()
	res, err := aryDownload(map[string]any{"url": "https://example.com/f.bin"})
	if err != nil {
		t.Fatalf("err = %v", err)
	}
	if m := res.(map[string]any); m["success"] != true {
		t.Fatalf("res = %v", m)
	}
}

func TestAryWakeNativeUnlock(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no desktop wake lock")
	}
	if res, ok := aryWakeNative(false); !ok || res["success"] != true {
		t.Fatalf("unlock must be idempotent on a supported desktop: %v/%v", res, ok)
	}
}

// TestAryCommandFailures pins that a failed native command is reported as
// success:false instead of being hardcoded to true.
func TestAryCommandFailures(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("linux native backends")
	}
	dir := t.TempDir()
	for _, bin := range []string{"nmcli", "notify-send"} {
		if err := os.WriteFile(filepath.Join(dir, bin), []byte("#!/bin/sh\nexit 1\n"), 0755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir)

	cases := []struct {
		name string
		fn   func() (any, error)
	}{
		{"wifi/toggle", func() (any, error) { return aryWifiToggle(map[string]any{"state": "true"}) }},
		{"wifi/scan", func() (any, error) { return aryWifiScan(map[string]any{}) }},
		{"notification", func() (any, error) { return aryNotification(map[string]any{"title": "t", "content": "c"}) }},
	}
	for _, tc := range cases {
		res, err := tc.fn()
		if err != nil {
			t.Fatalf("%s: err = %v", tc.name, err)
		}
		m := res.(map[string]any)
		if m["success"] != false {
			t.Fatalf("%s: success = %v, want false (%v)", tc.name, m["success"], m)
		}
	}
}

// TestAryListResError pins that an unreadable media dir is an error, not an
// empty list.
func TestAryListResError(t *testing.T) {
	file := filepath.Join(t.TempDir(), "notadir")
	if err := os.WriteFile(file, []byte("x"), 0644); err != nil {
		t.Fatal(err)
	}
	old := aryResDirFn
	aryResDirFn = func() string { return filepath.Join(file, "res") }
	defer func() { aryResDirFn = old }()
	if _, err := aryListRes(); err == nil {
		t.Fatal("unreadable media dir must be an error")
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
