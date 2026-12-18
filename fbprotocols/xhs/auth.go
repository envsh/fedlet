package xhs

// Session credential handling for the xhs (xiaohongshu) web API.
//
// A single cookie jar (a1 / webId / web_session / websectiga ...) is shared by
// every endpoint; it persists to ~/.config/fedlet/xhs-auth.json (0600). The
// visitor cookies a1 + webId are generated fresh and feed the signature; a
// guest web_session can be obtained anonymously via login/activate, and a real
// one via the QR or phone+code routes of the web login API. Both the hot list
// and the notification feeds run under that jar.
//
// Endpoint details are cross-checks against xhshow-0.2.0 and the actively
// maintained xiaohongshu-cli / Spider_XHS projects are marked 待实测 (to be
// verified against the live site) where the exact field layout was not
// individually confirmed.

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// ErrNotLoggedIn is returned when an authenticated endpoint rejects the stored
// session. It triggers the expired-session handler but is not a network or
// rate-limit failure.
var ErrNotLoggedIn = errors.New("xhs: not logged in or session expired")

// ErrRiskControl is returned when a request is blocked with a risk challenge
// (HTTP 461/471/472) whose captcha could not be cleared interactively.
var ErrRiskControl = errors.New("xhs: blocked by risk control")

// Auth status values reported by AuthStatus().
const (
	AuthStatusEmpty   = ""
	AuthStatusReady   = "ready"
	AuthStatusInvalid = "invalid"
)

// auth user/me identity envelope (GET /api/sns/web/v2/user/me).
type meEnvelope struct {
	Nickname   string `json:"nickname"`
	UserID     string `json:"user_id"`
	Guest      bool   `json:"guest"`
	IPLocation string `json:"ip_location"`
}

const (
	activateURL    = "/api/sns/web/v1/login/activate"
	qrCreateURL    = "/api/sns/web/v1/login/qrcode/create"
	qrStatusURL    = "/api/sns/web/v1/login/qrcode/status"
	qrUserInfoURL  = "/api/qrcode/userinfo"
	sendCodeURL    = "/api/sns/web/v2/login/send_code"
	checkCodeURL   = "/api/sns/web/v1/login/check_code"
	loginCodeURL   = "/api/sns/web/v2/login/code"
	loginStatusURL = "/api/sns/web/v2/user/me"

	// webSessionSecCookie mirrors the web_session_sec login cookie; it is
	// persisted alongside the main session and cleared on every relogin.
	webSessionSecCookie = "web_session_sec"
)

// authFileJSON is the persisted credential shape in xhs-auth.json.
type authFileJSON struct {
	Cookies     map[string]string `json:"cookies"`
	User        string            `json:"user,omitempty"`
	Status      string            `json:"status"`
	LoginMethod string            `json:"login_method,omitempty"`
}

// authDiagMaxEvents caps the diagnostic ring: several days of session events
// without unbounded growth.
const authDiagMaxEvents = 50

// authDiagEvent is one session-lifecycle observation persisted for offline
// analysis. It never stores cookie values, tokens or phone numbers: only
// cookie names, HTTP statuses and a short error snippet.
type authDiagEvent struct {
	Time           string            `json:"time"`
	Source         string            `json:"source"`
	Endpoint       string            `json:"endpoint,omitempty"`
	HTTPStatus     int               `json:"http_status,omitempty"`
	ErrClass       string            `json:"err_class,omitempty"`
	Err            string            `json:"err,omitempty"`
	AuthBefore     string            `json:"auth_before,omitempty"`
	AuthAfter      string            `json:"auth_after,omitempty"`
	SessionPresent bool              `json:"session_present"`
	CookiesPresent []string          `json:"cookies_present,omitempty"`
	CookieExpiry   map[string]string `json:"cookie_expiry,omitempty"`
}

// authDiagFileJSON is the on-disk shape of the diagnostic ring.
type authDiagFileJSON struct {
	Events []authDiagEvent `json:"events"`
}

var (
	authDiagMu   sync.Mutex
	authDiagRing []authDiagEvent
	// authDiagPathFn is injectable so tests never touch the real config dir.
	authDiagPathFn = authDiagFilePath
)

// diagCookieNames are the jar entries whose presence matters for diagnosis.
var diagCookieNames = []string{
	"a1", "webId", "web_session", "WebSession", "web_session_sec",
	"websectiga", "sec_poison_id", "gid", "ets", "loadts", "acw_tc",
}

// errClass labels an error for the diagnostic ring without side effects.
func errClass(err error, status int) string {
	if err == nil {
		return "ok"
	}
	if status == httpStatusRisk || status == 471 || status == 472 || errors.Is(err, ErrRiskControl) {
		return "risk"
	}
	if errors.Is(err, ErrNotLoggedIn) || isAuthRejectedText(err) {
		return "auth"
	}
	if status == 0 || status >= 500 {
		return "transient"
	}
	return "other"
}

// newAuthDiagEvent builds one event; cookie names/expiry are filled in by
// recordAuthDiag at append time.
func newAuthDiagEvent(source, endpoint string, status int, err error, before, after string) authDiagEvent {
	ev := authDiagEvent{Source: source, Endpoint: endpoint, HTTPStatus: status, AuthBefore: before, AuthAfter: after}
	if err != nil {
		ev.ErrClass = errClass(err, status)
		ev.Err = truncate(err.Error(), 300)
	}
	return ev
}

// diagCookieSnapshot lists the present diagnostic cookies and the expiry
// metadata seen in Set-Cookie headers (names only, never values). It reads the
// shared session without creating one, so tests stay offline.
func diagCookieSnapshot() ([]string, map[string]string) {
	sessionMu.Lock()
	c := session
	sessionMu.Unlock()
	if c == nil {
		return nil, nil
	}
	c.cookies.mu.RLock()
	defer c.cookies.mu.RUnlock()
	present := make([]string, 0, len(diagCookieNames))
	for _, n := range diagCookieNames {
		if _, ok := c.cookies.m[n]; ok {
			present = append(present, n)
		}
	}
	expiry := make(map[string]string, len(c.cookies.expiry))
	for k, v := range c.cookies.expiry {
		expiry[k] = v
	}
	return present, expiry
}

// recordAuthDiag appends one event to the ring and persists it. Failures are
// silent: diagnostics must never break the protocol.
func recordAuthDiag(ev authDiagEvent) {
	ev.Time = time.Now().Format(time.RFC3339)
	ev.CookiesPresent, ev.CookieExpiry = diagCookieSnapshot()
	for _, n := range ev.CookiesPresent {
		if n == "web_session" || n == xhsWebSessionName {
			ev.SessionPresent = true
		}
	}
	authDiagMu.Lock()
	if authDiagRing == nil {
		authDiagRing = loadAuthDiag(authDiagPathFn())
	}
	authDiagRing = append(authDiagRing, ev)
	if len(authDiagRing) > authDiagMaxEvents {
		authDiagRing = authDiagRing[len(authDiagRing)-authDiagMaxEvents:]
	}
	events := append([]authDiagEvent(nil), authDiagRing...)
	authDiagMu.Unlock()
	saveAuthDiag(authDiagPathFn(), events)
}

var (
	authMu      sync.Mutex
	lastAuthErr error
	// authSaveMu serializes writes to the auth file: the poll loop and the
	// login UI can persist concurrently.
	authSaveMu sync.Mutex
)

// session is the shared client: cookie jar + signed transport. It is created
// lazily (fresh visitor cookies) and replaced incrementally by the login UI.
var session *xhsClient

// sessionMu guards the session pointer itself.
var sessionMu sync.Mutex

// newSession builds a fresh client with generated visitor cookies. If a
// persisted jar exists it is loaded instead so the a1/webId stay stable.
func newSession() *xhsClient {
	sessionMu.Lock()
	defer sessionMu.Unlock()
	if session != nil {
		return session
	}
	c := newXHSClient(clientOptions{})
	loadAuthInto(c)
	session = c
	warmupVisitor(c)
	return c
}

// client returns the shared session, creating it on first use.
func client() *xhsClient {
	sessionMu.Lock()
	defer sessionMu.Unlock()
	if session == nil {
		session = newXHSClient(clientOptions{})
		loadAuthInto(session)
		warmupVisitor(session)
	}
	return session
}

// warmupOnce keeps the homepage warmup to the first session lazily (a fresh
// browser visits the page before its first API call; the WAF/visitor cookies it
// sets — gid, websectiga, acw_* — complete the cookie set the signature
// headers assume).
var warmupOnce sync.Once

func warmupVisitor(c *xhsClient) {
	if os.Getenv("XHS_DISABLE_WARMUP") != "" {
		return
	}
	warmupOnce.Do(func() {
		req, _ := http.NewRequest(http.MethodGet, xhsBaseURL+"/", nil)
		req.Header.Set("User-Agent", xhsUA)
		req.Header.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8")
		resp, err := hc.Do(req)
		if err != nil {
			logPrefix("warmup GET / failed: %v", err)
			return
		}
		defer resp.Body.Close()
		_, _ = io.Copy(io.Discard, resp.Body)
		var jar map[string]string
		for _, ck := range resp.Cookies() {
			if jar == nil {
				jar = map[string]string{}
			}
			jar[ck.Name] = ck.Value
		}
		if len(jar) > 0 {
			// Merge, never replace: load() would wipe the persisted jar (a1,
			// webId, and the logged-in WebSession) with just the visitor-cookie
			// set, which silently kills the real session and the signature.
			for k, v := range jar {
				c.cookies.set(k, v)
			}
			c.syncFromJar()
			persistWarmupJar(c)
		}
		logPrefix("warmup absorbed %d cookies", len(jar))
	})
}

// AuthStatus returns the current credential state: empty/ready/invalid.
func AuthStatus() string {
	c := client()
	if c.cookies.get(xhsWebSessionName) == "" {
		return AuthStatusEmpty
	}
	a := c.opts.auth
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.status
}

// AuthUser returns the logged-in account nickname, if known from a verify.
func AuthUser() string {
	c := client()
	a := c.opts.auth
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.user
}

// AuthUserID returns the logged-in account user_id, if known from a verify.
// It feeds the xhs self-referencing endpoints (favorites list).
func AuthUserID() string {
	c := client()
	a := c.opts.auth
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.userID
}

// LastAuthErr returns the last auth failure (nil when none/ok).
func LastAuthErr() error {
	authMu.Lock()
	defer authMu.Unlock()
	return lastAuthErr
}

// httpStatusRisk and the risk set the api uses for captcha challenges.
const (
	httpStatusRisk  = 461
	authStatusGuest = "guest"
)

// isHttpAuthErr flags statuses/signals that mean "session rejected/expired"
// rather than a transient failure.
func isHttpAuthErr(err error, status int) bool {
	if status == http.StatusUnauthorized || status == http.StatusForbidden {
		// 401/403 also fires for risk control / rate limiting; only trust it
		// when the response body carries explicit not-logged-in markers. The
		// error string embeds the first 200 bytes of the body (client.go
		// getJSONOpts), so matching on it IS matching the actual response.
		if isAuthRejectedText(err) {
			return true
		}
		logPrefix("http %d auth-suspect but body lacks not-logged-in markers, keeping session: %v", status, err)
		return false
	}
	return errors.Is(err, ErrNotLoggedIn) || isAuthRejectedText(err)
}

// isAuthRejectedText flags error texts that mean "session rejected/expired"
// (the API answers -100 / 未登录 inside HTTP 200 envelopes). Deliberately
// narrow: the old free-form "auth" substring also matched "author",
// "authorized" and risk-control bodies.
func isAuthRejectedText(err error) bool {
	if err == nil {
		return false
	}
	s := strings.ToLower(err.Error())
	return strings.Contains(s, "未登录") || strings.Contains(s, "-100") ||
		strings.Contains(s, "http 401") ||
		strings.Contains(s, "unauthorized") ||
		strings.Contains(s, "login required")
}

// authStatusInvalid marks the stored session as rejected.
func authStatusInvalid() {
	c := client()
	a := c.opts.auth
	a.mu.Lock()
	a.status = AuthStatusInvalid
	a.mu.Unlock()
}

func setAuthStatusReady() {
	c := client()
	a := c.opts.auth
	a.mu.Lock()
	a.status = AuthStatusReady
	a.mu.Unlock()
}

// markSessionInvalid records the rejection reason and flips the auth status.
// The dead web_session cookie is dropped so it stops being replayed; the
// rejection itself is not persisted to the auth file (a restart reloads the
// last-known jar and re-verifies).
func markSessionInvalid(err error) {
	markSessionInvalidFrom(err, 0, "")
}

// markSessionInvalidFrom is markSessionInvalid with the failing endpoint and
// HTTP status, so the diagnostic ring can tell a risk challenge from a real
// session rejection.
func markSessionInvalidFrom(err error, status int, endpoint string) {
	before := AuthStatus()
	authMu.Lock()
	lastAuthErr = err
	authMu.Unlock()
	authStatusInvalid()
	client().cookies.del(xhsWebSessionName)
	recordAuthDiag(newAuthDiagEvent("session_invalid", endpoint, status, err, before, AuthStatus()))
}

func clearAuthErr() {
	authMu.Lock()
	lastAuthErr = nil
	authMu.Unlock()
}

// verifySession checks the stored session against /user/me and refreshes the
// user name and AuthStatus. It returns ErrNotLoggedIn when the session is
// rejected (or missing), which the caller should treat as expired and trigger
// re-login. A guest web_session answers with guest=true and counts as "not
// logged in" for the auth gateway (feeds still work anonymously).
func verifySession() error {
	c := client()
	if c.cookies.get(xhsWebSessionName) == "" {
		markSessionInvalid(ErrNotLoggedIn)
		return ErrNotLoggedIn
	}
	out, status, err := c.getJSON(loginStatusURL, nil)
	if err != nil {
		if status == httpStatusRisk {
			// A captcha challenge is not a session failure: keep the current
			// status (the client-level risk resolver deals with the challenge).
			recordAuthDiag(newAuthDiagEvent("verify_risk", loginStatusURL, status, err, AuthStatus(), AuthStatus()))
			return ErrRiskControl
		}
		if isHttpAuthErr(err, status) {
			markSessionInvalidFrom(ErrNotLoggedIn, status, loginStatusURL)
			return ErrNotLoggedIn
		}
		recordAuthDiag(newAuthDiagEvent("verify_transient", loginStatusURL, status, err, AuthStatus(), AuthStatus()))
		return fmt.Errorf("xhs: verify session: %w", err)
	}
	me := meEnvelope{}
	if b, err := json.Marshal(out); err == nil {
		_ = json.Unmarshal(b, &me)
	}
	if me.Nickname == "" {
		me.Nickname = shortID(me.UserID)
	}
	a := c.opts.auth
	a.mu.Lock()
	a.user = me.Nickname
	a.userID = me.UserID
	a.status = AuthStatusReady
	if me.Guest {
		a.status = authStatusGuest
	}
	a.mu.Unlock()
	clearAuthErr()
	if me.Nickname != "" {
		log.Printf("xhs: session ok for %q", me.Nickname)
	}
	saveAuth()
	return nil
}

// ---- QR login (official web flow, verified 2026-09) ----
//
// POST /api/sns/web/v1/login/qrcode/create {"qr_type":1} -> qr_id/code/url;
// then poll POST /api/qrcode/userinfo {"qrId","code"} until codeStatus==2
// (0 waiting, 1 scanned, 2 confirmed, 3 expired); finally the session comes
// from GET /api/sns/web/v1/login/qrcode/status with the qr_id/code params.
// (The poll and completion calls are also the ones the web client makes.)

// loginQRCode holds the fields of a fresh QR login request.
type loginQRCode struct {
	QRID string `json:"qr_id"`
	Code string `json:"code"`
	URL  string `json:"url"`
}

// qrCreate starts a new QR login and returns the qr_id/code/url triplets.
func qrCreate() (*loginQRCode, error) {
	out, _, err := client().postJSON(qrCreateURL, []kvParam{{key: "qr_type", val: "1"}})
	if err != nil {
		return nil, fmt.Errorf("xhs: qr create: %w", err)
	}
	b, err := json.Marshal(out)
	if err != nil {
		return nil, fmt.Errorf("xhs: qr create marshal: %w", err)
	}
	var q loginQRCode
	if err := json.Unmarshal(b, &q); err != nil {
		return nil, fmt.Errorf("xhs: qr create parse: %w", err)
	}
	if q.QRID == "" || q.Code == "" || q.URL == "" {
		return nil, errors.New("xhs: qr create returned incomplete data")
	}
	return &q, nil
}

// qrPollStatus polls once and reports the codeStatus (0/1/2/3) and the
// confirmed userId (present only when codeStatus==2).
func qrPollStatus(q *loginQRCode) (status int, userID string, err error) {
	out, _, err := client().postJSON(qrUserInfoURL, []kvParam{{key: "qrId", val: q.QRID}, {key: "code", val: q.Code}})
	if err != nil {
		return 0, "", fmt.Errorf("xhs: qr poll: %w", err)
	}
	st64, _ := numAsInt(out["codeStatus"])
	if id, ok := out["userId"].(string); ok {
		userID = id
	}
	if id, ok := out["user_id"].(string); ok {
		userID = id
	}
	return int(st64), userID, nil
}

// qrComplete fetches the session once the poll reports a confirmed login and
// folds login_info.session (and any Set-Cookie) into the shared jar.
func qrComplete(q *loginQRCode, confirmedUserID string) error {
	out, status, err := client().getJSON(qrStatusURL, []kvParam{{key: "qr_id", val: q.QRID}, {key: "code", val: q.Code}})
	if err != nil {
		return fmt.Errorf("xhs: qr complete: %w", err)
	}
	if status != 200 {
		return fmt.Errorf("xhs: qr complete http %d", status)
	}
	if cs, _ := numAsInt(out["code_status"]); cs != 2 {
		return fmt.Errorf("xhs: qr complete status %v", out["code_status"])
	}
	session, _ := out["session"].(string)
	for _, key := range []string{"session", "web_session"} {
		if v, ok := out[key].(string); ok && v != "" {
			session = v
		}
	}
	if li, ok := out["login_info"].(map[string]any); ok {
		if s, ok := li["session"].(string); ok && s != "" {
			session = s
		}
		if id, ok := li["user_id"].(string); ok && id != "" {
			c := client()
			a := c.opts.auth
			a.mu.Lock()
			if a.user == "" {
				a.user = id
			}
			a.mu.Unlock()
		}
	}
	if session == "" {
		return errors.New("xhs: qr complete returned no session")
	}
	client().cookies.set(xhsWebSessionName, session)
	foldSecureSession(out)
	return nil
}

// foldSecureSession persists the login's secure_session when present and
// otherwise clears it, so a stale one never lingers after a relogin.
func foldSecureSession(out map[string]any) {
	sec := ""
	if li, ok := out["login_info"].(map[string]any); ok {
		if s, ok := li["secure_session"].(string); ok && s != "" {
			sec = s
		}
	}
	if sec == "" {
		if s, ok := out["secure_session"].(string); ok {
			sec = s
		}
	}
	client().cookies.set(webSessionSecCookie, sec)
}

// ---- phone + verify code login (web flow, wire aligned with the actively
// maintained Spider_XHS PC client 2026-09) ----
//
// GET /api/sns/web/v2/login/send_code (phone/zone/type) mails the code; the
// code is then exchanged for a mobile_token via GET /api/sns/web/v1/login/
// check_code and finally POST /api/sns/web/v2/login/code
// {"mobile_token","zone","phone"} (zone as the string "86") returns the
// session. mobile_token is relayed verbatim (the "mobile_token:" prefix is
// kept); mobile_token_security from check_code is NOT sent into the body.

// phoneSignOpts is the signing profile for the phone-login API family
// (send_code / check_code / login/code): XYW_ (login/data API family, XYS_
// rejected with HTTP 406 since ~2026-03) plus the current web SDK/build
// versions matching xhshow PR #106 (4.3.3 / 6.3.0).
func phoneSignOpts() signHeadersOptions {
	// Phone-login family (send_code/check_code/login/code) runs WITHOUT session
	// cookies, mirroring ReaJason/xhs login_phone.py: replaying the guest
	// web_session makes login/code answer -104 (guest lacks permission).
	return signHeadersOptions{format: "xyw", sdkVer: "4.3.3", webBuild: "6.3.0", omitSessions: true}
}

// phoneSendCode requests an SMS code to be sent to a mobile number.
func phoneSendCode(phone string, zone string) error {
	if phone == "" {
		return errors.New("xhs: empty phone")
	}
	if zone == "" {
		zone = "86"
	}
	_, status, err := client().getJSONOpts(sendCodeURL, []kvParam{
		{key: "phone", val: phone},
		{key: "zone", val: zone},
		{key: "type", val: "login"},
	}, phoneSignOpts())
	if err != nil {
		if isHttpAuthErr(err, status) {
			return nil // 401-ish means "code throttled/flooded", treated as transient
		}
		return fmt.Errorf("xhs: send code: %w", err)
	}
	return nil
}

// phoneCheckCode exchanges the SMS code for a one-time mobile_token.
func phoneCheckCode(phone, code, zone string) (string, error) {
	if zone == "" {
		zone = "86"
	}
	var before map[string]string
	if xhsDebug {
		before = client().cookies.all()
	}
	out, _, err := client().getJSONOpts(checkCodeURL, []kvParam{
		{key: "phone", val: phone},
		{key: "zone", val: zone},
		{key: "code", val: code},
	}, phoneSignOpts())
	if err != nil {
		return "", fmt.Errorf("xhs: check code: %w", err)
	}
	tok, _ := out["mobile_token"].(string)
	if xhsDebug {
		added := []string{}
		for k, v := range client().cookies.all() {
			if before[k] != v {
				added = append(added, k+"="+v)
			}
		}
		logPrefix("check_code resp=%v cookie_delta=%v", out, added)
	}
	if tok == "" {
		return "", errors.New("xhs: check code returned no mobile_token")
	}
	return tok, nil
}

// phoneLogin exchanges the phone + SMS code for a web_session cookie.
func phoneLogin(phone, code, zone string) error {
	// Single user-visible step: check the code, then finish the login.
	tok, err := phoneCheckCode(phone, code, zone)
	if err != nil {
		return err
	}
	if zone == "" {
		zone = "86"
	}
	o := phoneSignOpts()
	// Wire aligned with the current PC client (Spider_XHS 2026-09): the login
	// params live in the JSON body ONLY on /api/sns/web/v2/login/code, with
	// zone as the string "86" (never a numeral, never in the URL query).
	// postJSONOpts would append params to the query string, which the
	// login-guild answers with -101 "无登录信息".
	o.body = `{"mobile_token":` + marshalJSONScalar(tok) +
		`,"zone":` + marshalJSONScalar(zone) + `,"phone":` + marshalJSONScalar(phone) + `}`
	out, status, err := client().postJSONOpts(loginCodeURL, nil, o)
	if err != nil {
		if xhsDebug {
			logPrefix("login_code failed jar=%v", client().cookies.all())
		}
		if isHttpAuthErr(err, status) {
			return fmt.Errorf("xhs: login code rejected (wrong code?): %v", err)
		}
		return fmt.Errorf("xhs: login code: %w", err)
	}
	if xhsDebug {
		logPrefix("login_code resp=%v jar=%v", out, client().cookies.all())
	}
	sess, _ := out["session"].(string)
	if sess == "" {
		if li, ok := out["login_info"].(map[string]any); ok {
			if s, ok := li["session"].(string); ok {
				sess = s
			}
		}
	}
	if sess == "" {
		return errors.New("xhs: login code returned no session")
	}
	client().cookies.set(xhsWebSessionName, sess)
	foldSecureSession(out)
	return nil
}

// ---- guest session (anonymous) ----

// ensureGuestSession mints a guest web_session via login/activate so the hot
// feed can run without a real account. Fails non-destructively (the jar keeps
// its visitor cookies which are enough for most endpoints).
func ensureGuestSession() {
	c := client()
	if c.cookies.get(xhsWebSessionName) != "" {
		return
	}
	out, _, err := c.postJSON(activateURL, nil)
	if err != nil {
		log.Printf("xhs: guest activate failed: %v", err)
		return
	}
	if s, ok := out["session"].(string); ok && s != "" {
		c.cookies.set(xhsWebSessionName, s)
		foldSecureSession(out)
		log.Printf("xhs: guest session ok")
		c.opts.auth.mu.Lock()
		c.opts.auth.status = authStatusGuest
		c.opts.auth.mu.Unlock()
		saveAuth()
		return
	}
	log.Printf("xhs: guest activate returned no session (data=%v)", keysOf(out))
}

// ---- session persistence ----

func authFilePath() string {
	home, err := os.UserHomeDir()
	if err != nil {
		home = "/tmp"
	}
	return filepath.Join(home, ".config", "fedlet", "xhs-auth.json")
}

// authFilePathFn is injectable so tests never touch the real config dir.
var authFilePathFn = authFilePath

func loadAuthInto(c *xhsClient) {
	data, err := os.ReadFile(authFilePathFn())
	if err != nil {
		return
	}
	var f authFileJSON
	if err := json.Unmarshal(data, &f); err != nil {
		log.Printf("xhs: load auth parse error: %v", err)
		return
	}
	if len(f.Cookies) > 0 {
		c.cookies.load(f.Cookies)
		c.syncFromJar()
	}
	a := c.opts.auth
	a.mu.Lock()
	a.user = f.User
	a.loginMethod = f.LoginMethod
	if f.Status == AuthStatusInvalid {
		a.status = AuthStatusInvalid
	} else if c.cookies.get(xhsWebSessionName) != "" {
		a.status = AuthStatusReady
	} else {
		a.status = AuthStatusEmpty
	}
	a.mu.Unlock()
}

func saveAuth() {
	saveAuthFor(client())
}

// saveAuthFor persists c's cookie jar and auth identity. Writes are
// serialized: the poll loop and the login UI can save concurrently.
func saveAuthFor(c *xhsClient) {
	authSaveMu.Lock()
	defer authSaveMu.Unlock()
	f := authFileJSON{
		Cookies: c.cookies.all(),
	}
	a := c.opts.auth
	a.mu.Lock()
	f.User = a.user
	f.Status = a.status
	f.LoginMethod = a.loginMethod
	a.mu.Unlock()

	data, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		log.Printf("xhs: save auth marshal error: %v", err)
		return
	}
	p := authFilePathFn()
	if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
		log.Printf("xhs: save auth mkdir error: %v", err)
		return
	}
	if err := os.WriteFile(p, data, 0600); err != nil {
		log.Printf("xhs: save auth write error: %v", err)
	}
}

// watchedCookies are the jar entries whose rotation is worth persisting: the
// session identity and the short-lived WAF fingerprint. High-churn cookies
// (acw_tc, sec_poison_id) are deliberately excluded to avoid a write per
// request.
var watchedCookies = []string{"web_session", xhsWebSessionName, webSessionSecCookie, "websectiga"}

// watchedCookieValues snapshots the watched entries before a response is
// folded into the jar.
func watchedCookieValues(c *xhsClient) map[string]string {
	out := make(map[string]string, len(watchedCookies))
	for _, n := range watchedCookies {
		out[n] = c.cookies.get(n)
	}
	return out
}

// watchedCookieValuesChanged reports whether any watched entry rotated.
func watchedCookieValuesChanged(c *xhsClient, before map[string]string) bool {
	for _, n := range watchedCookies {
		if c.cookies.get(n) != before[n] {
			return true
		}
	}
	return false
}

// persistWarmupJar saves the warmed jar only for a logged-in session:
// anonymous runs must not create an auth file.
func persistWarmupJar(c *xhsClient) {
	if c.cookies.get(xhsWebSessionName) != "" || c.cookies.get("web_session") != "" {
		saveAuthFor(c)
	}
}

// authDiagFilePath is the diagnostic ring location (same dir as the auth jar).
func authDiagFilePath() string {
	home, err := os.UserHomeDir()
	if err != nil {
		home = "/tmp"
	}
	return filepath.Join(home, ".config", "fedlet", "xhs-auth-diag.json")
}

// loadAuthDiag reads the persisted ring (missing/broken file = empty).
func loadAuthDiag(path string) []authDiagEvent {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var f authDiagFileJSON
	if err := json.Unmarshal(data, &f); err != nil {
		return nil
	}
	return f.Events
}

// saveAuthDiag persists the ring; errors are intentionally ignored.
func saveAuthDiag(path string, events []authDiagEvent) {
	data, err := json.MarshalIndent(authDiagFileJSON{Events: events}, "", "  ")
	if err != nil {
		return
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return
	}
	_ = os.WriteFile(path, data, 0600)
}

// ---- small helpers ----

func numAsInt(v any) (int64, bool) {
	switch n := v.(type) {
	case float64:
		return int64(n), true
	case int:
		return int64(n), true
	case int64:
		return n, true
	case json.Number:
		if i, err := n.Int64(); err == nil {
			return i, true
		}
	case string:
		var i int64
		if _, err := fmt.Sscanf(n, "%d", &i); err == nil {
			return i, true
		}
	}
	return 0, false
}

// shortID is a compact display fallback for the user id.
func shortID(id string) string {
	if len(id) <= 8 {
		return id
	}
	return id[:4] + "…" + id[len(id)-4:]
}

func keysOf(m map[string]any) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}
