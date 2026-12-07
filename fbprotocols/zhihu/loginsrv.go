package zhihu

// Self-contained login UI.
//
// When a session is needed the protocol starts a throwaway HTTP server on a
// random 127.0.0.1 port (never localhost, to avoid ::1/dual-stack surprises),
// opens the system browser on it, and shuts itself down once the login
// finishes (or times out). The page offers the login routes:
//
//   - QR scan (auto-started: token, poll scan_info, capture z_c0)
//   - phone + verify code (Android account protocol on api.zhihu.com:
//     encrypted body, optional picture captcha, SMS, then cookie mapping)
//   - Cookie paste (user copies z_c0/_xsrf from browser DevTools)
//
// QR is the primary route and mirrors the zhihu-plus-plus ceremony. When the
// poll hits the 403/40352 network risk-control gate the page surfaces the
// human verification link while polling continues.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	loginTimeout   = 10 * time.Minute
	qrPollInterval = 3 * time.Second
	qrExpireAfter  = 120 * time.Second
	successHoldMs  = 1500
	// verifyDeadline caps the whole /api/verify chain so the phone login page
	// never waits silently when zhihu stalls a sign_in request (server-side
	// risk control can black-hole the connection for the full 30s client
	// timeout, and the follow-up web steps stack behind it).
	verifyDeadline = 55 * time.Second
)

// login stages surfaced to the page.
const (
	stageIdle    = "idle"
	stageWaiting = "waiting" // QR shown, awaiting scan
	stageScanned = "scanned"
	stageCaptcha = "captcha" // phone flow: picture captcha must be solved
	stageRisk    = "risk"    // network risk-control: human must verify
	stageDone    = "done"
	stageExpired = "expired"
	stageFailed  = "failed"
)

type loginState struct {
	mu      sync.Mutex
	stage   string
	qrURL   string
	qrCode  int
	errMsg  string
	riskURL string
	user    string
}

func (s *loginState) snapshot() map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	m := map[string]any{
		"stage": s.stage,
		"user":  s.user,
	}
	if s.qrURL != "" {
		m["qr_code_url"] = "https://api.qrserver.com/v1/create-qr-code/?size=220x220&data=" + s.qrURL
		m["qr_url"] = s.qrURL
	}
	if s.errMsg != "" {
		m["error"] = s.errMsg
	}
	if s.riskURL != "" {
		m["risk_url"] = s.riskURL
	}
	return m
}

func (s *loginState) set(stage, errMsg string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.stage = stage
	if errMsg != "" {
		s.errMsg = errMsg
	}
}

// reset clears every field so a QR attempt can re-run in-place (the page's
// "重新尝试" after a risk-control round) without leaking errors or stale links.
func (s *loginState) reset() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.stage = stageIdle
	s.qrURL = ""
	s.qrCode = 0
	s.errMsg = ""
	s.riskURL = ""
	s.user = ""
}

var ui struct {
	mu     sync.Mutex
	active bool
	opened bool
	lnAddr string
	stop   chan struct{}
	state  *loginState
}

// startLoginUI launches the self-contained login server on a random port and
// opens the browser. It returns the local URL. It is safe to call repeatedly;
// a second call while one UI is already running returns the existing URL.
func startLoginUI() (string, error) {
	ui.mu.Lock()
	if ui.active && uiAddrUsable(ui.lnAddr) {
		url := "http://" + ui.lnAddr + "/"
		ui.mu.Unlock()
		return url, nil
	}
	// Previous instance (if any) is dead/unusable: clear markers, build fresh.
	ui.active = false
	ui.opened = false
	ui.lnAddr = ""

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		ui.mu.Unlock()
		return "", fmt.Errorf("zhihu: login listen: %w", err)
	}
	addr := ln.Addr().String()
	if !uiAddrUsable(addr) {
		_ = ln.Close()
		ui.mu.Unlock()
		return "", fmt.Errorf("zhihu: login listener unusable addr %q", addr)
	}
	ui.lnAddr = addr
	ui.active = true
	ui.opened = false
	ui.state = &loginState{stage: stageIdle}
	ui.stop = make(chan struct{})
	url := "http://" + addr + "/"
	ui.mu.Unlock()

	// uiAddrUsable accepts only a real, bound loopback endpoint: a non-empty
	// 127.0.0.1 host with a numeric port above 0. Anything else (the empty
	// address, a port-0 placeholder, a non-loopback host) is rejected so the
	// "http://host:0/" style invalid links can never be produced or reused.
	// -- see uiAddrUsable below.
	mux := http.NewServeMux()
	ls := ui.state
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		serveLoginPage(w, ls)
	})
	mux.HandleFunc("/api/state", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "GET only", http.StatusMethodNotAllowed)
			return
		}
		writeJSONMap(w, ls.snapshot())
	})
	mux.HandleFunc("/api/qrstart", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "POST only", http.StatusMethodNotAllowed)
			return
		}
		ls.reset()
		go runQRFlow(ls)
		writeJSONMap(w, map[string]any{"ok": true})
	})
	mux.HandleFunc("/api/phone", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "POST only", http.StatusMethodNotAllowed)
			return
		}
		var req struct {
			Phone string `json:"phone"`
		}
		defer r.Body.Close()
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Phone == "" {
			http.Error(w, "phone required", http.StatusBadRequest)
			return
		}
		outcome, err := phoneSendDigits(req.Phone)
		if err != nil {
			ls.set(stageFailed, err.Error())
			writeJSONMap(w, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		if outcome.Captcha {
			ls.mu.Lock()
			ls.stage = stageCaptcha
			ls.mu.Unlock()
			writeJSONMap(w, map[string]any{"ok": false, "captcha": true, "img": outcome.ImageB64})
			return
		}
		writeJSONMap(w, map[string]any{"ok": true})
	})
	mux.HandleFunc("/api/captcha", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "POST only", http.StatusMethodNotAllowed)
			return
		}
		var req struct {
			Phone     string `json:"phone"`
			InputText string `json:"input_text"`
		}
		defer r.Body.Close()
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Phone == "" || req.InputText == "" {
			http.Error(w, "phone and input_text required", http.StatusBadRequest)
			return
		}
		outcome, err := phoneVerifyCaptcha(req.Phone, req.InputText)
		if err != nil {
			ls.set(stageFailed, err.Error())
			writeJSONMap(w, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		if outcome.Captcha {
			writeJSONMap(w, map[string]any{"ok": false, "captcha": true, "img": outcome.ImageB64})
			return
		}
		ls.mu.Lock()
		ls.stage = stageWaiting
		ls.mu.Unlock()
		writeJSONMap(w, map[string]any{"ok": true})
	})
	mux.HandleFunc("/api/verify", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "POST only", http.StatusMethodNotAllowed)
			return
		}
		var req struct {
			Phone string `json:"phone"`
			Code  string `json:"code"`
		}
		defer r.Body.Close()
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Phone == "" || req.Code == "" {
			http.Error(w, "phone and code required", http.StatusBadRequest)
			return
		}
		start := time.Now()
		logf("zhihu: verify: phone=%s start", req.Phone)
		done := make(chan map[string]any, 1)
		go func() {
			token, err := zhihuPhoneSignIn(req.Phone, req.Code)
			if err != nil {
				ls.set(stageFailed, err.Error())
				done <- map[string]any{"ok": false, "error": err.Error()}
				return
			}
			if err := applyPhoneWebSession(token); err != nil {
				ls.set(stageFailed, err.Error())
				done <- map[string]any{"ok": false, "error": err.Error()}
				return
			}
			if err := verifySession(); err != nil {
				ls.set(stageFailed, err.Error())
				done <- map[string]any{"ok": false, "error": err.Error()}
				return
			}
			saveAuth()
			finalizeLogin(ls, "phone")
			done <- map[string]any{"ok": true, "user": AuthUser()}
		}()
		select {
		case m := <-done:
			logf("zhihu: verify: ok=%v elapsed=%s", m["ok"], time.Since(start).Round(time.Millisecond))
			writeJSONMap(w, m)
		case <-time.After(verifyDeadline):
			logf("zhihu: verify: timeout after %s (zhihu side unresponsive)", time.Since(start).Round(time.Millisecond))
			writeJSONMap(w, map[string]any{"ok": false, "error": "登录请求超时(知乎侧无响应),请重试"})
		}
	})
	mux.HandleFunc("/api/cookie", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "POST only", http.StatusMethodNotAllowed)
			return
		}
		var req struct {
			ZC0  string `json:"z_c0"`
			XSRF string `json:"_xsrf"`
			DC0  string `json:"d_c0"`
		}
		defer r.Body.Close()
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "invalid json", http.StatusBadRequest)
			return
		}
		req.ZC0 = strings.TrimSpace(req.ZC0)
		req.XSRF = strings.TrimSpace(req.XSRF)
		if req.ZC0 == "" || req.XSRF == "" {
			writeJSONMap(w, map[string]any{"ok": false, "error": "z_c0 和 _xsrf 为必填项"})
			return
		}
		sess.mu.Lock()
		sess.zC0 = req.ZC0
		sess.xsrf = req.XSRF
		if req.DC0 != "" {
			sess.dC0 = strings.TrimSpace(req.DC0)
			sess.dC0Real = true
		}
		sess.mu.Unlock()
		if err := verifySession(); err != nil {
			ls.set(stageFailed, err.Error())
			writeJSONMap(w, map[string]any{"ok": false, "error": "Cookie 无效或已过期: " + err.Error()})
			return
		}
		saveAuth()
		finalizeLogin(ls, "cookie")
		writeJSONMap(w, map[string]any{"ok": true, "user": AuthUser()})
	})

	srv := &http.Server{Handler: mux}
	go func() {
		_ = srv.Serve(ln)
	}()
	// Hand the URL to the browser only once the listener accepts: dial until
	// ready or give up (2s) instead of racing the Serve goroutine above.
	if !waitServing(addr, 2*time.Second) {
		_ = srv.Close()
		ui.mu.Lock()
		ui.active, ui.opened = false, false
		ui.mu.Unlock()
		return "", errors.New("zhihu: login server did not start serving")
	}
	go func() {
		select {
		case <-ui.stop:
		case <-time.After(loginTimeout): // hard cap: exit even if abandoned
		}
		// Invalidate immediately: any concurrent relogin must build a fresh
		// instance, never reuse a URL that is about to die.
		ui.mu.Lock()
		ui.active = false
		ui.opened = false
		ui.lnAddr = ""
		ui.mu.Unlock()
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
		ui.mu.Lock()
		ui.state = nil
		ui.mu.Unlock()
	}()
	// Kick off the QR flow immediately; the page just displays it.
	go runQRFlow(ls)

	return url, nil
}

// uiAddrUsable accepts only a real, bound loopback endpoint: a non-empty
// 127.0.0.1 host with a numeric port above 0. Anything else — the empty
// address, a port-0 placeholder, a non-loopback host — is rejected so invalid
// "http://host:0/" style links can never be produced or reused as a live URL.
func uiAddrUsable(addr string) bool {
	host, port, err := net.SplitHostPort(addr)
	if err != nil || host != "127.0.0.1" || port == "" {
		return false
	}
	p, err := strconv.Atoi(port)
	return err == nil && p > 0
}

// waitServing polls a TCP endpoint until it accepts a connection or the
// timeout elapses. It guarantees the login page is actually listening before
// the browser is pointed at it.
func waitServing(addr string, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for {
		c, err := net.DialTimeout("tcp", addr, 200*time.Millisecond)
		if err == nil {
			_ = c.Close()
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(25 * time.Millisecond)
	}
}

// qrFlowMu serializes QR flows so a "重新尝试" never double-runs the poller
// while a previous attempt is still scanning.
var qrFlowMu sync.Mutex

// runQRFlow drives the QR login state machine in the background. It polls the
// official scan_info endpoint: status 0 = waiting for scan, 1 = scanned, and
// a confirmed login surfaces a z_c0 (in the body or Set-Cookie). A 403 code
// 40352 response is the network risk-control gate: the poll continues while
// the page surfaces the /account/unhuman verification link for the user.
func runQRFlow(ls *loginState) {
	if !qrFlowMu.TryLock() {
		return
	}
	defer qrFlowMu.Unlock()
	token, qrURL, expiresAt, err := qrBegin()
	if err != nil {
		if errors.Is(err, errAlreadyLoggedIn) {
			logf("zhihu: qr begin: already logged in; resuming session")
			if err := verifySession(); err != nil {
				ls.set(stageFailed, err.Error())
				return
			}
			saveAuth()
			finalizeLogin(ls, "qr_resume")
			return
		}
		if risk, ok := sess.getQrRiskURL(); ok {
			logf("zhihu: qr begin under risk control, paused for human verification: %s", risk)
			ls.setRisk(stageRisk, risk)
			return
		}
		ls.set(stageFailed, err.Error())
		return
	}
	ls.mu.Lock()
	ls.qrURL = qrURL
	ls.stage = stageWaiting
	ls.mu.Unlock()

	deadline := normalizeQrDeadline(expiresAt, time.Now())
	for {
		select {
		case <-ui.stop:
			return
		default:
		}
		if time.Now().After(deadline) {
			if ls.hasRisk() {
				ls.set(stageFailed, "风控未解除(网络环境验证未完成),请刷新页面重试")
			} else {
				ls.set(stageExpired, "")
			}
			return
		}
		body, status, err := qrScanInfo(token)
		if err != nil {
			select {
			case <-ui.stop:
				return
			case <-time.After(qrPollInterval):
			}
			continue
		}
		// Network risk-control gate (403 / code 40352): keep polling, but
		// surface the human verification link once.
		if status == http.StatusForbidden {
			if redirect, ok := scanInfoRiskControl(body); ok {
				ls.setRisk(stageRisk, redirect)
				select {
				case <-ui.stop:
					return
				case <-time.After(qrPollInterval):
				}
				continue
			}
		}
		done, scanned, zc0, failed := parseScanInfo(body)
		if failed != "" {
			ls.set(stageFailed, failed)
			return
		}
		if done {
			if zc0 != "" {
				sess.setZC0(zc0)
			}
			ls.set(stageScanned, "")
			if !sess.hasZ() {
				ls.set(stageFailed, "qr 登录未获得 z_c0")
				return
			}
			if err := verifySession(); err != nil {
				ls.set(stageFailed, err.Error())
				return
			}
			saveAuth()
			finalizeLogin(ls, "qr")
			return
		}
		if scanned {
			ls.set(stageScanned, "")
		}
		select {
		case <-ui.stop:
			return
		case <-time.After(qrPollInterval):
		}
	}
}

// setRisk records the network risk-control state (once) so the page can show
// the verification link while the poll keeps running.
func (s *loginState) setRisk(stage, redirect string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.riskURL != "" {
		return
	}
	s.stage = stage
	s.riskURL = redirect
	if redirect == "" {
		s.riskURL = "https://www.zhihu.com/account/risk_control/"
	}
}

func (s *loginState) hasRisk() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.riskURL != ""
}

// normalizeQrDeadline converts the qrBegin expires_at (epoch seconds, epoch
// millis, or a remaining-TTL) into a wall-clock deadline; absent/absurd values
// fall back to the default poll window (mirrors zhihu-plus-plus).
func normalizeQrDeadline(expiresAt int64, now time.Time) time.Time {
	if expiresAt <= 0 {
		return now.Add(qrExpireAfter)
	}
	nowSec := now.Unix()
	var t time.Time
	switch {
	case expiresAt < nowSec: // TTL semantics when behind "now" in seconds
		if expiresAt <= int64(qrExpireAfter/time.Second) {
			t = now.Add(time.Duration(expiresAt) * time.Second)
		} else {
			t = now.Add(time.Duration(expiresAt) * time.Millisecond)
		}
	case expiresAt < 10_000_000_000: // epoch seconds in the future
		t = time.Unix(expiresAt, 0)
	default: // epoch millis in the future
		t = time.UnixMilli(expiresAt)
	}
	if t.After(now) && t.Before(now.Add(24*time.Hour)) {
		return t
	}
	return now.Add(qrExpireAfter)
}

// finalizeLogin marks the successful login and shuts the UI down shortly after
// so the user can see the success page.
func finalizeLogin(ls *loginState, via string) {
	user := AuthUser()
	ls.mu.Lock()
	ls.stage = stageDone
	ls.user = user
	ls.mu.Unlock()
	sess.mu.Lock()
	sess.loginMethod = via
	sess.mu.Unlock()
	saveAuth()
	// A successful login means a fresh verified session: clear the re-login
	// cooldown so the gateway can react immediately if the new session dies.
	authMu.Lock()
	reLogin.nextAt = time.Time{}
	authMu.Unlock()
	logf("zhihu: %s login ok user=%s", via, user)
	time.AfterFunc(successHoldMs, func() {
		ui.mu.Lock()
		defer ui.mu.Unlock()
		if ui.stop != nil {
			close(ui.stop)
		}
	})
}

func writeJSONMap(w http.ResponseWriter, m map[string]any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(m)
}

// isDesktop reports whether the process can reach a desktop GUI launcher
// (mirrors outlookgraph oauth.go): darwin/windows always, linux needs
// DISPLAY or WAYLAND_DISPLAY.
func isDesktop() bool {
	switch runtime.GOOS {
	case "darwin", "windows":
		return true
	case "linux":
		return os.Getenv("DISPLAY") != "" || os.Getenv("WAYLAND_DISPLAY") != ""
	}
	return false
}

// firefoxRunning reports whether a Firefox process is currently running.
// Checked dynamically on each open (no cache).
func firefoxRunning() bool {
	if runtime.GOOS != "linux" {
		return false
	}
	for _, name := range []string{"firefox", "firefox-esr", "firefox-bin"} {
		if err := exec.Command("pgrep", "-x", name).Run(); err == nil {
			return true
		}
	}
	return false
}

func openWithNetsurf(url string) bool {
	for _, name := range []string{"netsurf-gtk3", "netsurf-gtk", "netsurf"} {
		p, err := exec.LookPath(name)
		if err != nil {
			continue
		}
		if err := exec.Command(p, url).Start(); err == nil {
			logf("zhihu: no firefox process detected; opened with %s: %s", name, url)
			return true
		}
	}
	return false
}

// openURL launches the platform URL opener (outlookgraph parity), returning
// the Start() error so callers can print a manual fallback URL.
func openURL(url string) error {
	switch runtime.GOOS {
	case "windows":
		return exec.Command("rundll32", "url.dll,FileProtocolHandler", url).Start()
	case "darwin":
		return exec.Command("open", url).Start()
	default:
		if !firefoxRunning() {
			if openWithNetsurf(url) {
				return nil
			}
			logf("zhihu: no firefox process detected; netsurf not available, falling back to xdg-open")
		}
		return exec.Command("xdg-open", url).Start()
	}
}

// openLoginBrowserOnce opens the login page at most once per UI lifetime. All
// the re-login triggers (cooldown expiry, authCheck, session flap clearing the
// cooldown) funnel into scheduleLogin; without the guard every pass would stack
// a new browser tab even though startLoginUI serves the same live instance.
func openLoginBrowserOnce(url string) {
	ui.mu.Lock()
	if ui.opened {
		ui.mu.Unlock()
		logf("zhihu: login UI already open at %s", url)
		return
	}
	ui.opened = true
	ui.mu.Unlock()
	openLoginBrowser(url)
}

// openLoginBrowser opens the login page when a desktop is available; headless
// runs get a manual-URL hint instead (no silent failure).
func openLoginBrowser(url string) {
	if !isDesktop() {
		logf("zhihu: no desktop session; login page (open manually): %s", url)
		return
	}
	if err := openURL(url); err != nil {
		logf("zhihu: open browser failed: %v; open manually: %s", err, url)
		return
	}
	logf("zhihu: browser opened: %s", url)
}

func serveLoginPage(w http.ResponseWriter, _ *loginState) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write([]byte(loginPageHTML))
}

const loginPageHTML = `<!DOCTYPE html>
<html lang="zh">
<head>
<meta charset="utf-8">
<title>知乎登录 - fedlet</title>
<style>
body{font-family:sans-serif;max-width:560px;margin:48px auto;padding:0 16px;color:#222}
h1{font-size:21px}
.card{border:1px solid #ddd;padding:19px;margin:16px 0}
.qrimg{width:220px;height:220px;border:1px solid #eee}
input{padding:8px;width:100%;margin:5px 0;border:1px solid #ccc}
button{padding:9px 22px;border:0;background:#0d69d5;color:#fff;margin-top:8px}
button.blue{background:#0d69d5}
#state{font-weight:600}
.err{color:#b00020}
pre{white-space:pre;word-break:break-all;background:#f6f6f6;padding:10px}
</style>
</head>
<body>
<h1>知乎登录(fedlet zhihu)</h1>
<div class="card">
<p id="state">初始化…</p>
<div id="qrbox" style="display:none">
  <img class="qrimg" id="qr" alt="QR">
  <p>用 <b>知乎 App</b> 的「扫一扫」登录;<br>或手机浏览器打开:<pre id="qrl"></pre></p>
</div>
<div id="riskbox" style="display:none">
  <p class="err">检测到网络环境风控,已暂停自动登录。<br>请先完成知乎人工验证后,再回到本页继续:</p>
  <p><a id="risklink" href="#" target="_blank" rel="noopener">打开验证页面</a></p>
  <button onclick="qrRetry()">完成验证后,重新尝试</button>
</div>
<div id="userbox" style="display:none">登录成功:<b id="user"></b></div>
<div id="failed" class="err" style="display:none"></div>
</div>
<div class="card">
<h2>手机号 + 验证码</h2>
<div id="phoneform">
  <input id="phone" type="tel" placeholder="手机号" autocomplete="tel">
  <button onclick="sendCode()">发送验证码</button>
</div>
<div id="captchaform" style="display:none">
  <img id="captchaimg" alt="验证码" style="max-width:220px;border:1px solid #eee">
  <input id="captchainput" type="text" placeholder="图形验证码" autocomplete="off">
  <button onclick="submitCaptcha()">提交验证码并发送短信</button>
</div>
<div id="codeform" style="display:none">
  <input id="code" type="text" placeholder="短信验证码" autocomplete="one-time-code">
  <button id="verifybtn" onclick="doVerify()">登录</button>
</div>
<p id="phonemsg" class="err" style="display:none;white-space:pre-wrap"></p>
</div>
<div class="card">
<h2>Cookie 登录(从浏览器复制)</h2>
<div style="font-size:14px;color:#555;line-height:1.6">
<p><b>获取方法:</b></p>
<ol>
<li>电脑浏览器打开 <b>zhihu.com</b> 并登录</li>
<li>F12 打开开发者工具 → <b>Application</b> → <b>Cookies</b> → <code>zhihu.com</code></li>
<li>找到并复制以下字段的值:</li>
</ol>
<p><b>z_c0</b>(必填) 登录会话令牌; <b>_xsrf</b>(必填) CSRF 令牌; <b>d_c0</b>(可选) 访客令牌</p>
<p>注意:z_c0 有效期约 30 天,过期后需重新获取</p>
</div>
<div id="cookieform">
  <input id="cookie_zc0" type="text" placeholder="z_c0(必填)" autocomplete="off">
  <input id="cookie_xsrf" type="text" placeholder="_xsrf(必填)" autocomplete="off">
  <input id="cookie_dc0" type="text" placeholder="d_c0(可选)" autocomplete="off">
  <button class="blue" onclick="cookieLogin()">使用 Cookie 登录</button>
</div>
<p id="cookiemsg" class="err" style="display:none;white-space:pre-wrap"></p>
</div>
<script>
function $(id){return document.getElementById(id);}
function setText(el,t){if(!el)return;el.textContent=t;if(el.innerText!==undefined)el.innerText=t;}
function show(el){if(el)el.style.display='';}
function hide(el){if(el)el.style.display='none';}
function trim(s){return (s||'').replace(/^\s+|\s+$/g,'');}
function ajax(method,url,body,ok,err){
  var xhr=new XMLHttpRequest();
  xhr.open(method,url,true);
  xhr.onreadystatechange=function(){
    if(xhr.readyState!==4)return;
    var j=null; try{ j=JSON.parse(xhr.responseText); }catch(e){}
    if(xhr.status>=200 && xhr.status<300){ ok(j||{}); }
    else { err(j||{error:'HTTP '+xhr.status}); }
  };
  xhr.onerror=function(){ err({error:'network error'}); };
  if(body!==null){ xhr.setRequestHeader('Content-Type','application/json'); xhr.send(JSON.stringify(body)); }
  else { xhr.send(null); }
}
function getJSON(url,ok,err){ ajax('GET',url,null,ok,err); }
function postJSON(url,body,ok,err){ ajax('POST',url,body,ok,err); }
var stageMap={'idle':'准备二维码…','waiting':'等待扫码…','scanned':'已扫码,确认中…','captcha':'请完成图形验证码','risk':'网络环境风控','done':'登录成功','expired':'二维码已过期,请刷新页面','failed':'登录失败'};
function poll(){
  getJSON('/api/state', function(s){
    setText($('state'), stageMap[s.stage]||s.stage||'');
    if(s.qr_code_url){ show($('qrbox')); $('qr').src=s.qr_code_url; setText($('qrl'), s.qr_url||''); }
    if(s.stage==='risk'){ show($('riskbox')); $('risklink').href=s.risk_url||'https://www.zhihu.com/account/risk_control/'; }
    if(s.stage==='done'){ hide($('qrbox')); show($('userbox')); setText($('user'), s.user||''); }
    if(s.stage==='failed'){ show($('failed')); setText($('failed'), s.error||'未知错误'); }
  }, function(){});
}
function showCaptcha(img){
  show($('captchaform'));
  if(img){ $('captchaimg').src=img; show($('captchaimg')); } else { hide($('captchaimg')); }
  hide($('codeform'));
}
function sendCode(){
  var phone=trim($('phone').value);
  postJSON('/api/phone',{phone:phone}, function(j){
    if(j.ok){ hide($('phoneform')); show($('codeform')); hide($('phonemsg')); }
    else if(j.captcha){ showCaptcha(j.img); hide($('phonemsg')); }
    else { show($('phonemsg')); setText($('phonemsg'),'发送验证码失败:\n'+(j.error||'')); }
  }, function(e){ show($('phonemsg')); setText($('phonemsg'),'发送验证码失败:\n'+((e&&e.error)||'网络错误')); });
}
function submitCaptcha(){
  var phone=trim($('phone').value);
  var input_text=trim($('captchainput').value);
  if(!input_text){return;}
  postJSON('/api/captcha',{phone:phone,input_text:input_text}, function(j){
    if(j.ok){ hide($('captchaform')); show($('codeform')); hide($('phonemsg')); }
    else if(j.captcha){ $('captchaimg').src=j.img||''; hide($('phonemsg')); }
    else { show($('phonemsg')); setText($('phonemsg'),'发送验证码失败:\n'+(j.error||'')); }
  }, function(e){ show($('phonemsg')); setText($('phonemsg'),'发送验证码失败:\n'+((e&&e.error)||'网络错误')); });
}
function doVerify(){
  var phone=trim($('phone').value);
  var code=trim($('code').value);
  var btn=$('verifybtn');
  btn.disabled=true; show($('phonemsg')); setText($('phonemsg'),'验证中…');
  postJSON('/api/verify',{phone:phone,code:code}, function(j){
    btn.disabled=false;
    if(j.ok){ hide($('qrbox')); hide($('phoneform')); hide($('codeform')); hide($('captchaform')); hide($('phonemsg'));
      setText($('state'),'登录成功'); show($('userbox')); setText($('user'), j.user||'');
    } else { show($('phonemsg')); setText($('phonemsg'),'登录失败:\n'+(j.error||'')); }
  }, function(e){
    btn.disabled=false; show($('phonemsg')); setText($('phonemsg'),'登录失败:\n'+((e&&e.error)||'网络错误'));
  });
}
poll();setInterval(poll,1500);
function qrRetry(){
  postJSON('/api/qrstart',{}, function(j){
    if(!j.ok){ setText($('state'),'重试失败: '+(j.error||'未知错误')); show($('failed')); setText($('failed'), j.error||'未知错误'); }
  }, function(){ show($('failed')); setText($('failed'),'重试失败'); });
}
function cookieLogin(){
  var z_c0=trim($('cookie_zc0').value);
  var _xsrf=trim($('cookie_xsrf').value);
  var d_c0=trim($('cookie_dc0').value);
  var msg=$('cookiemsg'); hide(msg);
  if(!z_c0||!_xsrf){ show(msg); setText(msg,'z_c0 和 _xsrf 为必填项'); return; }
  postJSON('/api/cookie',{z_c0:z_c0,_xsrf:_xsrf,d_c0:d_c0}, function(j){
    if(j.ok){
      hide($('cookieform')); hide(msg);
      hide($('qrbox')); hide($('phoneform')); hide($('codeform')); hide($('captchaform'));
      setText($('state'),'登录成功'); show($('userbox')); setText($('user'), j.user||'');
    } else { show(msg); setText(msg,'Cookie 登录失败:\n'+(j.error||'')); }
  }, function(e){ show(msg); setText(msg,'Cookie 登录失败:\n'+((e&&e.error)||'网络错误')); });
}
</script>
</body>
</html>
`

func logf(format string, args ...any) {
	log.Printf(format, args...)
}
