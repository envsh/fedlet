package main

// ADBd page/API: check/start/stop Android adbd TCP adb (default port 5566),
// incremental logcat tail/cursor and local shell. No extra flags.
// Root commands go through RootExec: direct when uid==0, else "su -c".

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

//go:embed adbd.html
var adbdHTML string

const (
	adbdDefaultPort     = 5566
	adbdJSONLimit       = 8 << 10
	adbdCheckTimeout    = 3 * time.Second
	adbdOpTimeout       = 8 * time.Second
	adbdShellTimeout    = 15 * time.Second
	adbdShellOutMax     = 64 << 10
	adbdLogTimeout      = 3 * time.Second
	adbdLogAutoMax      = 120
	adbdLogResumeMaxGap = 10 * time.Second
	adbdLogMaxGapMs     = int64(7 * 24 * 60 * 60 * 1000)
	adbdLogMaxCursorLen = 4096
	adbdLogMaxCursorRaw = 1024
	adbdLogLineMax      = 512
	adbdLogRespMax      = 512 << 10
	adbdDetailMax       = 8 << 10
	adbdRootCacheTTL    = 10 * time.Second
)

func init() {
	http.HandleFunc("/fedlet/adbd", handleAdbdPage)
	http.HandleFunc("/api/adbd", handleAdbdAPI)
}

// ---- errors / output ----

type adbdAPIError struct {
	Status   int
	Code     string
	Msg      string
	Detail   string
	ExitCode int
}

func adbdNewErr(status int, code, msg, detail string) *adbdAPIError {
	return &adbdAPIError{Status: status, Code: code, Msg: msg, Detail: detail, ExitCode: -1}
}

func adbdOneLine(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	r := []rune(s)
	if len(r) > 200 {
		s = string(r[:197]) + "..."
	}
	return s
}

func adbdCut(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	if max <= 3 {
		return string(r[:max])
	}
	return string(r[:max-3]) + "..."
}

func adbdWriteJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func adbdWriteErr(w http.ResponseWriter, e *adbdAPIError) {
	if e == nil {
		e = adbdNewErr(http.StatusInternalServerError, "internal_error", "internal error", "")
	}
	body := map[string]any{
		"ok":    false,
		"code":  e.Code,
		"error": adbdOneLine(e.Msg),
	}
	if e.Detail != "" {
		body["detail"] = adbdCut(e.Detail, adbdDetailMax)
	}
	if e.ExitCode >= 0 {
		body["exit_code"] = e.ExitCode
	}
	adbdWriteJSON(w, e.Status, body)
}

func adbdSameOrigin(r *http.Request) bool {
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

// ---- command helpers ----

type adbdCmdResult struct {
	Stdout   string
	Stderr   string
	ExitCode int
	TimedOut bool
	Err      error
}

func adbdSetProcGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		if err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); err != nil && err != syscall.ESRCH {
			return err
		}
		return nil
	}
	cmd.WaitDelay = 500 * time.Millisecond
}

func adbdRunCmd(timeout time.Duration, name string, args ...string) adbdCmdResult {
	return adbdRunCmdStdin(timeout, "", name, args...)
}

func adbdRunCmdStdin(timeout time.Duration, stdin string, name string, args ...string) adbdCmdResult {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	adbdSetProcGroup(cmd)
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	var out, errBuf bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errBuf
	err := cmd.Run()
	res := adbdCmdResult{Stdout: out.String(), Stderr: errBuf.String()}
	if err == nil {
		return res
	}
	if ctx.Err() == context.DeadlineExceeded {
		res.TimedOut = true
		res.ExitCode = -1
		return res
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		res.ExitCode = ee.ExitCode()
		return res
	}
	res.ExitCode = -1
	res.Err = err
	return res
}

func adbdCmdDetail(res adbdCmdResult) string {
	out := strings.TrimSpace(res.Stderr)
	if o := strings.TrimSpace(res.Stdout); o != "" {
		if out != "" {
			out += "\n"
		}
		out += o
	}
	return out
}

func adbdCmdErr(res adbdCmdResult, code, msg string) *adbdAPIError {
	if res.TimedOut {
		return adbdNewErr(http.StatusGatewayTimeout, "command_timeout", msg+" (timeout)", adbdCmdDetail(res))
	}
	if res.ExitCode == 0 && res.Err == nil {
		return nil
	}
	detail := adbdCmdDetail(res)
	if res.Err != nil {
		if detail != "" {
			detail += "\n"
		}
		detail += res.Err.Error()
	}
	e := adbdNewErr(http.StatusBadGateway, code, msg, detail)
	if res.ExitCode >= 0 {
		e.ExitCode = res.ExitCode
	}
	return e
}

// adbdRootArgv builds the command used to run one shell command as root:
// uid 0 executes directly, otherwise su -c.
func adbdRootArgv(command string) (string, []string) {
	if os.Geteuid() == 0 {
		return "sh", []string{"-c", command}
	}
	return "su", []string{"-c", command}
}

// RootExec runs one shell command as root.
func RootExec(timeout time.Duration, command string) adbdCmdResult {
	name, args := adbdRootArgv(command)
	return adbdRunCmd(timeout, name, args...)
}

var adbdOpMu sync.Mutex

var adbdTransitionMu sync.Mutex
var adbdTransition string

func adbdSetTransition(s string) {
	adbdTransitionMu.Lock()
	adbdTransition = s
	adbdTransitionMu.Unlock()
}

func adbdGetTransition() string {
	adbdTransitionMu.Lock()
	defer adbdTransitionMu.Unlock()
	return adbdTransition
}

var adbdRootCache struct {
	mu    sync.Mutex
	known bool
	ok    bool
	at    time.Time
}

func adbdProbeRoot(force bool) (bool, *adbdAPIError) {
	if runtime.GOOS != "android" {
		return false, nil
	}
	if os.Geteuid() == 0 {
		return true, nil
	}
	if _, err := exec.LookPath("su"); err != nil {
		return false, nil
	}
	if !force {
		adbdRootCache.mu.Lock()
		if adbdRootCache.known && time.Since(adbdRootCache.at) < adbdRootCacheTTL {
			ok := adbdRootCache.ok
			adbdRootCache.mu.Unlock()
			return ok, nil
		}
		adbdRootCache.mu.Unlock()
	}
	res := RootExec(adbdCheckTimeout, "id")
	if res.TimedOut {
		return false, adbdNewErr(http.StatusGatewayTimeout, "command_timeout", "root check timed out", adbdCmdDetail(res))
	}
	if res.Err != nil || res.ExitCode == -1 {
		detail := adbdCmdDetail(res)
		if res.Err != nil {
			if detail != "" {
				detail += "\n"
			}
			detail += res.Err.Error()
		}
		return false, adbdNewErr(http.StatusBadGateway, "check_failed", "root check failed", detail)
	}
	ok := res.ExitCode == 0 && strings.Contains(res.Stdout, "uid=0")
	adbdRootCache.mu.Lock()
	adbdRootCache.known = true
	adbdRootCache.ok = ok
	adbdRootCache.at = time.Now()
	adbdRootCache.mu.Unlock()
	return ok, nil
}

// ---- status / check ----

type AdbdStatus struct {
	Supported      bool   `json:"supported"`
	Platform       string `json:"platform"`
	Root           bool   `json:"root"`
	DefaultPort    int    `json:"default_port"`
	PropPort       string `json:"prop_port"`
	TCPPort        int    `json:"tcp_port"`
	TCPEnabled     bool   `json:"tcp_enabled"`
	AdbdRunning    bool   `json:"adbd_running"`
	AdbdService    string `json:"adbd_service"`
	PID            string `json:"pid"`
	Listen         string `json:"listen"`
	ListenVerified bool   `json:"listen_verified"`
	State          string `json:"state"`
	Transition     string `json:"transition"`
	NextAction     string `json:"next_action"`
	CanStart       bool   `json:"can_start"`
	CanStop        bool   `json:"can_stop"`
	BlockedReason  string `json:"blocked_reason"`
	StartupError   string `json:"startup_error"`
}

type adbdStatusResp struct {
	OK bool `json:"ok"`
	AdbdStatus
}

var adbdStartupMu sync.Mutex
var adbdStartupErr string

func adbdSetStartupError(s string) {
	adbdStartupMu.Lock()
	adbdStartupErr = s
	adbdStartupMu.Unlock()
}

func adbdGetStartupError() string {
	adbdStartupMu.Lock()
	defer adbdStartupMu.Unlock()
	return adbdStartupErr
}

func adbdHasPort(line, suffix string) bool {
	for i := 0; i < len(line); {
		j := strings.Index(line[i:], suffix)
		if j < 0 {
			return false
		}
		end := i + j + len(suffix)
		if end == len(line) || line[end] == ' ' || line[end] == '\t' {
			return true
		}
		i += j + 1
	}
	return false
}

func adbdListenCheck(port int) (string, bool) {
	var res adbdCmdResult
	if _, err := exec.LookPath("ss"); err == nil {
		res = adbdRunCmd(adbdCheckTimeout, "ss", "-ltn")
	} else if _, err := exec.LookPath("netstat"); err == nil {
		res = adbdRunCmd(adbdCheckTimeout, "netstat", "-ltn")
	} else {
		return "", false
	}
	if res.TimedOut || res.ExitCode != 0 || res.Err != nil {
		return "", false
	}
	suffix := ":" + strconv.Itoa(port)
	for _, line := range strings.Split(res.Stdout, "\n") {
		if adbdHasPort(line, suffix) {
			return suffix, true
		}
	}
	return "", true
}

func adbdCheckStatus() (AdbdStatus, *adbdAPIError) {
	st := AdbdStatus{
		Platform:     runtime.GOOS,
		DefaultPort:  adbdDefaultPort,
		StartupError: adbdGetStartupError(),
		Transition:   adbdGetTransition(),
	}
	if runtime.GOOS != "android" {
		st.State = "unknown"
		st.BlockedReason = "unsupported_platform"
		return st, nil
	}
	st.Supported = true
	root, rerr := adbdProbeRoot(false)
	if rerr != nil {
		return st, rerr
	}
	st.Root = root

	res := adbdRunCmd(adbdCheckTimeout, "getprop", "service.adb.tcp.port")
	if res.TimedOut {
		return st, adbdNewErr(http.StatusGatewayTimeout, "command_timeout", "getprop timed out", adbdCmdDetail(res))
	}
	if res.ExitCode != 0 || res.Err != nil {
		e := adbdNewErr(http.StatusBadGateway, "check_failed", "getprop service.adb.tcp.port failed", adbdCmdDetail(res))
		if res.ExitCode >= 0 {
			e.ExitCode = res.ExitCode
		}
		return st, e
	}
	st.PropPort = strings.TrimSpace(res.Stdout)

	svc := adbdRunCmd(adbdCheckTimeout, "getprop", "init.svc.adbd")
	if svc.TimedOut {
		return st, adbdNewErr(http.StatusGatewayTimeout, "command_timeout", "getprop init.svc.adbd timed out", adbdCmdDetail(svc))
	}
	if svc.ExitCode != 0 || svc.Err != nil {
		e := adbdNewErr(http.StatusBadGateway, "check_failed", "getprop init.svc.adbd failed", adbdCmdDetail(svc))
		if svc.ExitCode >= 0 {
			e.ExitCode = svc.ExitCode
		}
		return st, e
	}
	st.AdbdService = strings.TrimSpace(svc.Stdout)

	pid := adbdRunCmd(adbdCheckTimeout, "pidof", "adbd")
	if pid.TimedOut {
		return st, adbdNewErr(http.StatusGatewayTimeout, "command_timeout", "pidof adbd timed out", adbdCmdDetail(pid))
	}
	if pid.ExitCode == 0 && pid.Err == nil {
		st.PID = strings.TrimSpace(pid.Stdout)
	}
	st.AdbdRunning = st.AdbdService == "running" || st.PID != ""

	switch st.PropPort {
	case "", "-1", "0":
		st.TCPEnabled = false
	default:
		if p, err := strconv.Atoi(st.PropPort); err == nil && p > 0 && p <= 65535 {
			st.TCPEnabled = true
			st.TCPPort = p
		} else {
			st.State = "unknown"
			st.BlockedReason = "state_unknown"
		}
	}
	if st.State != "unknown" {
		if st.TCPEnabled && st.AdbdRunning {
			st.State = "enabled"
		} else {
			st.State = "stopped"
		}
	}
	if st.TCPEnabled && st.TCPPort > 0 {
		st.Listen, st.ListenVerified = adbdListenCheck(st.TCPPort)
	}

	if !root {
		st.BlockedReason = "root_required"
	} else if st.State == "unknown" {
		st.BlockedReason = "state_unknown"
	}
	st.CanStart = root && st.State == "stopped"
	st.CanStop = root && st.TCPEnabled
	if st.CanStop && st.State == "enabled" {
		st.NextAction = "stop"
	} else if st.CanStart {
		st.NextAction = "start"
	}
	if st.Transition != "" {
		st.NextAction = ""
		st.CanStart = false
		st.CanStop = false
	}
	return st, nil
}

func adbdVerifyLoop(wantPort int, wantEnabled bool) (bool, AdbdStatus, *adbdAPIError) {
	var last AdbdStatus
	for i := 0; i < 6; i++ {
		if i > 0 {
			time.Sleep(200 * time.Millisecond)
		}
		s, e := adbdCheckStatus()
		if e != nil {
			return false, last, e
		}
		last = s
		if wantEnabled {
			if s.State == "enabled" && s.TCPPort == wantPort {
				return true, s, nil
			}
		} else if !s.TCPEnabled {
			return true, s, nil
		}
	}
	if wantEnabled {
		return false, last, adbdNewErr(http.StatusBadGateway, "adbd_verify_failed",
			fmt.Sprintf("adbd not enabled on port %d", wantPort),
			fmt.Sprintf("prop_port=%q state=%s adbd_running=%v", last.PropPort, last.State, last.AdbdRunning))
	}
	return false, last, adbdNewErr(http.StatusBadGateway, "adbd_verify_failed",
		"adbd tcp port still enabled",
		fmt.Sprintf("prop_port=%q state=%s adbd_running=%v", last.PropPort, last.State, last.AdbdRunning))
}

func adbdApply(enable bool, port int) (bool, AdbdStatus, *adbdAPIError) {
	var st AdbdStatus
	if runtime.GOOS != "android" {
		return false, st, adbdNewErr(http.StatusNotImplemented, "unsupported_platform", "adbd control requires Android", "")
	}
	if enable {
		if port == 0 {
			port = adbdDefaultPort
		}
		if port < 1024 || port > 65535 {
			return false, st, adbdNewErr(http.StatusBadRequest, "bad_port", "port must be 1024-65535", "")
		}
	}
	if !adbdOpMu.TryLock() {
		return false, st, adbdNewErr(http.StatusConflict, "busy", "adbd operation already running", "")
	}
	defer adbdOpMu.Unlock()

	root, rerr := adbdProbeRoot(true)
	if rerr != nil {
		return false, st, rerr
	}
	if !root {
		return false, st, adbdNewErr(http.StatusForbidden, "root_denied", "root is required for adbd control", "")
	}
	cur, cerr := adbdCheckStatus()
	if cerr != nil {
		return false, cur, cerr
	}
	if enable {
		if cur.State == "enabled" && cur.TCPPort == port {
			adbdSetStartupError("")
			return false, cur, nil
		}
		adbdSetTransition("starting")
		defer adbdSetTransition("")
		script := fmt.Sprintf("set -e\nsetprop service.adb.tcp.port %d\nstop adbd\nstart adbd\n", port)
		res := RootExec(adbdOpTimeout, script)
		if e := adbdCmdErr(res, "adbd_command_failed", "adbd start failed"); e != nil {
			return false, cur, e
		}
		ok, after, e := adbdVerifyLoop(port, true)
		if e != nil {
			return false, after, e
		}
		adbdSetTransition("")
		after.Transition = ""
		adbdSetStartupError("")
		return ok, after, nil
	}
	if !cur.TCPEnabled {
		adbdSetStartupError("")
		return false, cur, nil
	}
	adbdSetTransition("stopping")
	defer adbdSetTransition("")
	script := "set -e\nsetprop service.adb.tcp.port -1\nstop adbd\nstart adbd\n"
	res := RootExec(adbdOpTimeout, script)
	if e := adbdCmdErr(res, "adbd_command_failed", "adbd stop failed"); e != nil {
		return false, cur, e
	}
	ok, after, e := adbdVerifyLoop(0, false)
	if e != nil {
		return false, after, e
	}
	adbdSetTransition("")
	after.Transition = ""
	adbdSetStartupError("")
	return ok, after, nil
}

func adbdStartupHook() {
	if runtime.GOOS != "android" {
		return
	}
	st, e := adbdCheckStatus()
	if e != nil {
		msg := e.Code + ": " + e.Msg
		adbdSetStartupError(msg)
		log.Printf("adbd: startup check: %s %s", msg, adbdOneLine(e.Detail))
		return
	}
	if !st.Root {
		adbdSetStartupError("root_denied")
		return
	}
	if st.State == "enabled" {
		return
	}
	port := adbdDefaultPort
	if st.TCPEnabled && st.TCPPort > 0 {
		port = st.TCPPort
	}
	if _, _, e := adbdApply(true, port); e != nil {
		msg := e.Code + ": " + e.Msg
		adbdSetStartupError(msg)
		log.Printf("adbd: autostart failed: %s %s", msg, adbdOneLine(e.Detail))
		return
	}
	adbdSetStartupError("")
}

// ---- logcat incremental tail/cursor ----

type adbdParsedLog struct {
	ts  string
	raw string
}

func adbdValidTS(s string) bool {
	if len(s) == 0 || len(s) > 32 {
		return false
	}
	dot := false
	digits := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= '0' && c <= '9' {
			digits++
			continue
		}
		if c == '.' && !dot {
			dot = true
			continue
		}
		return false
	}
	return digits > 0
}

func adbdTSKey(s string) (int64, int64, bool) {
	if !adbdValidTS(s) {
		return 0, 0, false
	}
	secPart, fracPart := s, ""
	if i := strings.IndexByte(s, '.'); i >= 0 {
		secPart = s[:i]
		fracPart = s[i+1:]
	}
	if secPart == "" {
		return 0, 0, false
	}
	sec, err := strconv.ParseInt(secPart, 10, 64)
	if err != nil {
		return 0, 0, false
	}
	for len(fracPart) < 9 {
		fracPart += "0"
	}
	if len(fracPart) > 9 {
		fracPart = fracPart[:9]
	}
	var frac int64
	if fracPart != "" {
		frac, err = strconv.ParseInt(fracPart, 10, 64)
		if err != nil {
			return 0, 0, false
		}
	}
	return sec, frac, true
}

func adbdCompareTS(a, b string) int {
	as, af, aok := adbdTSKey(a)
	bs, bf, bok := adbdTSKey(b)
	if !aok || !bok {
		return strings.Compare(a, b)
	}
	if as != bs {
		if as < bs {
			return -1
		}
		return 1
	}
	if af != bf {
		if af < bf {
			return -1
		}
		return 1
	}
	return 0
}

func adbdParseLogLines(out string) []adbdParsedLog {
	var list []adbdParsedLog
	for _, raw := range strings.Split(out, "\n") {
		raw = strings.TrimRight(raw, "\r")
		if strings.TrimSpace(raw) == "" {
			continue
		}
		f := strings.Fields(raw)
		if len(f) == 0 || !adbdValidTS(f[0]) {
			continue
		}
		list = append(list, adbdParsedLog{ts: f[0], raw: raw})
	}
	return list
}

func adbdLooksLogSeparator(line string) bool {
	return strings.HasPrefix(strings.TrimSpace(line), "---------")
}

type adbdLogCursor struct {
	V         int    `json:"v"`
	TS        string `json:"ts"`
	Seen      int    `json:"seen"`
	Precision string `json:"precision,omitempty"`
}

func adbdEncodeCursor(c adbdLogCursor) string {
	b, _ := json.Marshal(c)
	return base64.RawURLEncoding.EncodeToString(b)
}

func adbdDecodeCursor(s string) (*adbdLogCursor, *adbdAPIError) {
	if len(s) == 0 || len(s) > adbdLogMaxCursorLen {
		return nil, adbdNewErr(http.StatusBadRequest, "bad_cursor", "invalid cursor length", "")
	}
	raw, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		return nil, adbdNewErr(http.StatusBadRequest, "bad_cursor", "invalid cursor", err.Error())
	}
	if len(raw) > adbdLogMaxCursorRaw {
		return nil, adbdNewErr(http.StatusBadRequest, "bad_cursor", "cursor too large", "")
	}
	var c adbdLogCursor
	if err := json.Unmarshal(raw, &c); err != nil {
		return nil, adbdNewErr(http.StatusBadRequest, "bad_cursor", "invalid cursor", err.Error())
	}
	if c.V != 1 || c.Seen < 0 || c.Seen > (1<<30) {
		return nil, adbdNewErr(http.StatusBadRequest, "bad_cursor", "invalid cursor", "")
	}
	if _, _, ok := adbdTSKey(c.TS); !ok {
		return nil, adbdNewErr(http.StatusBadRequest, "bad_cursor", "invalid cursor timestamp", "")
	}
	if c.Precision == "" {
		c.Precision = "usec"
	}
	if c.Precision != "usec" && c.Precision != "ms" {
		return nil, adbdNewErr(http.StatusBadRequest, "bad_cursor", "invalid cursor precision", "")
	}
	return &c, nil
}

type adbdLogResp struct {
	OK        bool     `json:"ok"`
	Mode      string   `json:"mode"`
	Lines     []string `json:"lines"`
	Cursor    string   `json:"cursor"`
	HasMore   bool     `json:"has_more"`
	Skipped   bool     `json:"skipped"`
	Reason    string   `json:"reason"`
	GapMs     int64    `json:"gap_ms"`
	MaxLines  int      `json:"max_lines"`
	FromTS    string   `json:"from_ts"`
	ToTS      string   `json:"to_ts"`
	Precision string   `json:"precision"`
}

func adbdParseGapMs(raw string) (int64, bool) {
	if raw == "" || len(raw) > 16 {
		return 0, false
	}
	for i := 0; i < len(raw); i++ {
		if raw[i] < '0' || raw[i] > '9' {
			return 0, false
		}
	}
	gap, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || gap < 0 || gap > adbdLogMaxGapMs {
		return 0, false
	}
	return gap, true
}

func adbdLooksOptionErr(res adbdCmdResult) bool {
	s := strings.ToLower(res.Stderr + " " + res.Stdout)
	return strings.Contains(s, "unknown option") ||
		strings.Contains(s, "invalid option") ||
		strings.Contains(s, "unrecognized option") ||
		strings.Contains(s, "invalid format") ||
		strings.Contains(s, "unknown format") ||
		strings.Contains(s, "usage:")
}

func adbdLogCmd(root, useUsec bool, tail int, since string, noSince bool) adbdCmdResult {
	args := []string{"-d", "-v", "epoch,usec"}
	if !useUsec {
		args[2] = "epoch"
	}
	if tail > 0 {
		args = append(args, "-t", strconv.Itoa(tail))
	}
	if !noSince && since != "" {
		args = append(args, "-T", since)
	}
	if root {
		script := "exec logcat " + strings.Join(args, " ") + "\n"
		return RootExec(adbdLogTimeout, script)
	}
	return adbdRunCmd(adbdLogTimeout, "logcat", args...)
}

func adbdParseLogResult(res adbdCmdResult) ([]adbdParsedLog, *adbdAPIError) {
	if res.TimedOut {
		return nil, adbdNewErr(http.StatusGatewayTimeout, "command_timeout", "logcat timed out", adbdCmdDetail(res))
	}
	if res.Err != nil || res.ExitCode != 0 {
		code := "logcat_failed"
		msg := "logcat failed"
		if adbdLooksOptionErr(res) {
			code = "logcat_unsupported"
			msg = "logcat options not supported"
		}
		detail := adbdCmdDetail(res)
		if res.Err != nil {
			if detail != "" {
				detail += "\n"
			}
			detail += res.Err.Error()
		}
		e := adbdNewErr(http.StatusBadGateway, code, msg, detail)
		if res.ExitCode >= 0 {
			e.ExitCode = res.ExitCode
		}
		return nil, e
	}
	parsed := adbdParseLogLines(res.Stdout)
	if len(parsed) == 0 {
		for _, line := range strings.Split(res.Stdout, "\n") {
			line = strings.TrimSpace(line)
			if line == "" || adbdLooksLogSeparator(line) {
				continue
			}
			return nil, adbdNewErr(http.StatusBadGateway, "logcat_failed", "logcat output could not be parsed", adbdCut(res.Stdout, 2048))
		}
	}
	return parsed, nil
}

func adbdLogLatestQuery(root bool) ([]adbdParsedLog, string, *adbdAPIError) {
	useUsec := true
	precision := "usec"
	res := adbdLogCmd(root, useUsec, adbdLogAutoMax, "", true)
	if !res.TimedOut && (res.Err != nil || res.ExitCode != 0) && adbdLooksOptionErr(res) {
		useUsec = false
		precision = "ms"
		res = adbdLogCmd(root, useUsec, adbdLogAutoMax, "", true)
	}
	parsed, e := adbdParseLogResult(res)
	return parsed, precision, e
}

func adbdLogSinceQuery(root bool, cur *adbdLogCursor, allowFull bool) ([]adbdParsedLog, string, *adbdAPIError) {
	useUsec := true
	precision := "usec"
	if cur.Precision == "ms" {
		useUsec = false
		precision = "ms"
	}
	res := adbdLogCmd(root, useUsec, 0, cur.TS, false)
	if !res.TimedOut && (res.Err != nil || res.ExitCode != 0) && adbdLooksOptionErr(res) {
		if useUsec {
			useUsec = false
			precision = "ms"
			res = adbdLogCmd(root, useUsec, 0, cur.TS, false)
		}
		if allowFull && !res.TimedOut && (res.Err != nil || res.ExitCode != 0) && adbdLooksOptionErr(res) {
			res = adbdLogCmd(root, useUsec, 0, "", true)
		}
	}
	parsed, e := adbdParseLogResult(res)
	return parsed, precision, e
}

func adbdLogLineTS(line string) string {
	f := strings.Fields(line)
	if len(f) > 0 && adbdValidTS(f[0]) {
		return f[0]
	}
	return ""
}

func adbdConsumeLog(parsed []adbdParsedLog, cur *adbdLogCursor, precision string) ([]string, adbdLogCursor, bool) {
	lines := make([]string, 0)
	next := adbdLogCursor{V: 1, Precision: precision}
	lastTS := ""
	lastSeen := 0
	skip := 0
	if cur != nil {
		next.TS = cur.TS
		next.Seen = cur.Seen
		lastTS = cur.TS
		lastSeen = cur.Seen
		skip = cur.Seen
	}
	total := 0
	hasMore := false
	for _, p := range parsed {
		if cur != nil {
			cmp := adbdCompareTS(p.ts, cur.TS)
			if cmp < 0 {
				continue
			}
			if cmp == 0 && skip > 0 {
				skip--
				continue
			}
		}
		if len(lines) >= adbdLogAutoMax {
			hasMore = true
			break
		}
		line := adbdCut(p.raw, adbdLogLineMax)
		if len(lines) > 0 && total+len(line) > adbdLogRespMax {
			hasMore = true
			break
		}
		lines = append(lines, line)
		total += len(line)
		if lastTS == p.ts {
			lastSeen++
		} else {
			lastTS = p.ts
			lastSeen = 1
		}
	}
	if len(lines) > 0 {
		next.TS = lastTS
		next.Seen = lastSeen
	} else if cur != nil {
		next = *cur
		next.Precision = precision
	} else {
		next = adbdLogCursor{V: 1, Precision: precision}
	}
	return lines, next, hasMore
}

func adbdLogRead(cur *adbdLogCursor, gapMs *int64) (*adbdLogResp, *adbdAPIError) {
	root, rerr := adbdProbeRoot(false)
	if rerr != nil {
		return nil, rerr
	}
	makeResp := func(mode string, lines []string, next adbdLogCursor, hasMore bool, skipped bool, reason string, gap int64, precision string) *adbdLogResp {
		resp := &adbdLogResp{
			OK:        true,
			Mode:      mode,
			Lines:     lines,
			HasMore:   hasMore,
			Skipped:   skipped,
			Reason:    reason,
			GapMs:     gap,
			MaxLines:  adbdLogAutoMax,
			Precision: precision,
		}
		if next.TS != "" {
			resp.Cursor = adbdEncodeCursor(next)
		}
		if len(lines) > 0 {
			resp.FromTS = adbdLogLineTS(lines[0])
			resp.ToTS = adbdLogLineTS(lines[len(lines)-1])
		}
		return resp
	}
	latest := func(reason string, skipped bool, gap int64) (*adbdLogResp, *adbdAPIError) {
		parsed, precision, e := adbdLogLatestQuery(root)
		if e != nil {
			return nil, e
		}
		lines, next, _ := adbdConsumeLog(parsed, nil, precision)
		return makeResp("latest", lines, next, false, skipped, reason, gap, precision), nil
	}
	if cur == nil {
		return latest("", false, 0)
	}
	if gapMs != nil {
		gap := *gapMs
		if gap >= adbdLogResumeMaxGap.Milliseconds() {
			return latest("paused_too_long", true, gap)
		}
		parsed, precision, e := adbdLogSinceQuery(root, cur, false)
		if e != nil {
			reason := "since_failed"
			if e.Status == http.StatusGatewayTimeout || e.Code == "command_timeout" {
				reason = "since_timeout"
			}
			return latest(reason, true, gap)
		}
		lines, next, more := adbdConsumeLog(parsed, cur, precision)
		if more {
			return latest("too_many_logs", true, gap)
		}
		return makeResp("since", lines, next, false, false, "", gap, precision), nil
	}
	parsed, precision, e := adbdLogSinceQuery(root, cur, true)
	if e != nil {
		return nil, e
	}
	lines, next, more := adbdConsumeLog(parsed, cur, precision)
	return makeResp("since", lines, next, more, false, "", 0, precision), nil
}

// ---- shell ----

type adbdLimitBuffer struct {
	mu        sync.Mutex
	buf       bytes.Buffer
	max       int
	truncated bool
}

func (b *adbdLimitBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	remain := b.max - b.buf.Len()
	if remain > 0 {
		if len(p) > remain {
			_, _ = b.buf.Write(p[:remain])
			b.truncated = true
		} else {
			_, _ = b.buf.Write(p)
		}
	} else if len(p) > 0 {
		b.truncated = true
	}
	return len(p), nil
}

func (b *adbdLimitBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func adbdShellRun(cmdStr string, root bool) (string, int, bool, bool, error) {
	ctx, cancel := context.WithTimeout(context.Background(), adbdShellTimeout)
	defer cancel()
	var cmd *exec.Cmd
	if root {
		name, args := adbdRootArgv(cmdStr)
		cmd = exec.CommandContext(ctx, name, args...)
	} else {
		cmd = exec.CommandContext(ctx, "sh", "-c", cmdStr)
	}
	adbdSetProcGroup(cmd)
	lb := &adbdLimitBuffer{max: adbdShellOutMax}
	cmd.Stdout = lb
	cmd.Stderr = lb
	err := cmd.Run()
	out := lb.String()
	truncated := lb.truncated
	timedOut := ctx.Err() == context.DeadlineExceeded
	if err == nil {
		return out, 0, truncated, timedOut, nil
	}
	if timedOut {
		return out, -1, truncated, true, nil
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return out, ee.ExitCode(), truncated, false, nil
	}
	return out, -1, truncated, false, err
}

// ---- HTTP handlers ----

func handleAdbdPage(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		adbdWriteErr(w, adbdNewErr(http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed", ""))
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("Content-Security-Policy", "default-src 'self'; script-src 'self' 'unsafe-inline'; style-src 'self' 'unsafe-inline'; connect-src 'self'; frame-ancestors 'none'")
	_, _ = io.WriteString(w, adbdHTML)
}

func handleAdbdAPI(w http.ResponseWriter, r *http.Request) {
	defer func() {
		if rec := recover(); rec != nil {
			adbdWriteErr(w, adbdNewErr(http.StatusInternalServerError, "internal_error", fmt.Sprintf("internal error: %v", rec), ""))
		}
	}()
	switch r.Method {
	case http.MethodGet:
		handleAdbdGet(w, r)
	case http.MethodPost:
		handleAdbdPost(w, r)
	default:
		w.Header().Set("Allow", "GET, POST")
		adbdWriteErr(w, adbdNewErr(http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed", ""))
	}
}

func handleAdbdGet(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	for k, vals := range q {
		if len(vals) > 1 {
			adbdWriteErr(w, adbdNewErr(http.StatusBadRequest, "bad_request", "duplicate query parameter: "+k, ""))
			return
		}
	}
	action := strings.TrimSpace(q.Get("action"))
	switch action {
	case "", "adbd_check":
		for k := range q {
			if k != "action" {
				adbdWriteErr(w, adbdNewErr(http.StatusBadRequest, "bad_request", "unsupported query parameter: "+k, ""))
				return
			}
		}
		st, e := adbdCheckStatus()
		if e != nil {
			adbdWriteErr(w, e)
			return
		}
		adbdWriteJSON(w, http.StatusOK, adbdStatusResp{OK: true, AdbdStatus: st})
	case "log":
		for k := range q {
			switch k {
			case "action", "cursor", "gap_ms":
			default:
				adbdWriteErr(w, adbdNewErr(http.StatusBadRequest, "bad_request", "unsupported query parameter: "+k, ""))
				return
			}
		}
		var cur *adbdLogCursor
		cursorRaw, hasCursor := q["cursor"]
		if hasCursor {
			raw := cursorRaw[0]
			if raw == "" {
				adbdWriteErr(w, adbdNewErr(http.StatusBadRequest, "bad_cursor", "cursor is empty", ""))
				return
			}
			c, e := adbdDecodeCursor(raw)
			if e != nil {
				adbdWriteErr(w, e)
				return
			}
			cur = c
		}
		var gapPtr *int64
		if vals, ok := q["gap_ms"]; ok {
			if cur == nil {
				adbdWriteErr(w, adbdNewErr(http.StatusBadRequest, "bad_request", "gap_ms requires cursor", ""))
				return
			}
			gap, ok := adbdParseGapMs(vals[0])
			if !ok {
				adbdWriteErr(w, adbdNewErr(http.StatusBadRequest, "bad_gap", fmt.Sprintf("gap_ms must be 0-%d", adbdLogMaxGapMs), ""))
				return
			}
			gapPtr = &gap
		}
		resp, e := adbdLogRead(cur, gapPtr)
		if e != nil {
			adbdWriteErr(w, e)
			return
		}
		adbdWriteJSON(w, http.StatusOK, resp)
	default:
		adbdWriteErr(w, adbdNewErr(http.StatusBadRequest, "unknown_action", "unknown action: "+action, ""))
	}
}

func handleAdbdPost(w http.ResponseWriter, r *http.Request) {
	if !adbdSameOrigin(r) {
		adbdWriteErr(w, adbdNewErr(http.StatusForbidden, "forbidden_origin", "cross-origin request rejected", ""))
		return
	}
	if r.Header.Get("X-Adbd") != "1" {
		adbdWriteErr(w, adbdNewErr(http.StatusForbidden, "csrf", "missing X-Adbd: 1 header", ""))
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, adbdJSONLimit)
	var req struct {
		Action string `json:"action"`
		Enable *bool  `json:"enable"`
		Port   int    `json:"port"`
		Cmd    string `json:"cmd"`
		Root   bool   `json:"root"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			adbdWriteErr(w, adbdNewErr(http.StatusRequestEntityTooLarge, "body_too_large", "request body too large", ""))
			return
		}
		adbdWriteErr(w, adbdNewErr(http.StatusBadRequest, "bad_json", "invalid json body", err.Error()))
		return
	}
	switch req.Action {
	case "adbd":
		if req.Enable == nil {
			adbdWriteErr(w, adbdNewErr(http.StatusBadRequest, "bad_request", "enable is required", ""))
			return
		}
		port := req.Port
		if *req.Enable {
			if port == 0 {
				port = adbdDefaultPort
			}
			if port < 1024 || port > 65535 {
				adbdWriteErr(w, adbdNewErr(http.StatusBadRequest, "bad_port", "port must be 1024-65535", ""))
				return
			}
		}
		changed, st, e := adbdApply(*req.Enable, port)
		if e != nil {
			adbdWriteErr(w, e)
			return
		}
		adbdWriteJSON(w, http.StatusOK, map[string]any{"ok": true, "changed": changed, "status": st})
	case "shell":
		cmdStr := strings.TrimSpace(req.Cmd)
		if cmdStr == "" {
			adbdWriteErr(w, adbdNewErr(http.StatusBadRequest, "bad_request", "cmd is required", ""))
			return
		}
		if len(cmdStr) > 4096 {
			adbdWriteErr(w, adbdNewErr(http.StatusBadRequest, "bad_request", "cmd too long", ""))
			return
		}
		if req.Root {
			ok, e := adbdProbeRoot(true)
			if e != nil {
				adbdWriteErr(w, e)
				return
			}
			if !ok {
				adbdWriteErr(w, adbdNewErr(http.StatusForbidden, "root_denied", "root is not available", ""))
				return
			}
		}
		out, code, truncated, timedOut, err := adbdShellRun(cmdStr, req.Root)
		if timedOut {
			adbdWriteErr(w, adbdNewErr(http.StatusGatewayTimeout, "shell_timeout", "shell command timed out", adbdCut(out, adbdShellOutMax)))
			return
		}
		if err != nil {
			adbdWriteErr(w, adbdNewErr(http.StatusBadGateway, "shell_failed", "shell command failed", err.Error()))
			return
		}
		adbdWriteJSON(w, http.StatusOK, map[string]any{
			"ok":        true,
			"output":    out,
			"exit_code": code,
			"truncated": truncated,
		})
	default:
		adbdWriteErr(w, adbdNewErr(http.StatusBadRequest, "unknown_action", "unknown action: "+req.Action, ""))
	}
}
