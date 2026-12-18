package main

// AryterLink page: a Termux:API control panel ported from
// giriaryan694-a11y/AryterLink (Apache-2.0). Like the other fedlet pages it has
// no login; every action is a POST under /api/aryterlink/ and the page is
// plain ES5 for the Opera 12 target.

import (
	_ "embed"
	"encoding/json"
	"errors"
	"flag"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"
)

//go:embed aryterlink.html
var aryterlinkHTML string

var aryTerminalOn bool

// aryActions maps the /api/aryterlink/<action> suffix to its handler.
var aryActions map[string]func(map[string]any) (any, error)

func init() {
	flag.BoolVar(&aryTerminalOn, "aryterlink-terminal", false, "enable the AryterLink remote shell")
	http.HandleFunc("/fedlet/aryterlink", handleAryPage)
	http.HandleFunc("/api/aryterlink/", handleAryAPI)
	http.HandleFunc("/aryterlink/res/", handleAryRes)
	aryActions = map[string]func(map[string]any) (any, error){
		"terminal":            aryTerminal,
		"battery":             aryBattery,
		"fingerprint":         aryFingerprint,
		"brightness":          aryBrightness,
		"sms/list":            arySMSList,
		"sms/send":            arySMSSend,
		"torch":               aryTorch,
		"call-log":            aryCallLog,
		"call":                aryCall,
		"camera/photo":        aryCameraPhoto,
		"location":            aryLocation,
		"clipboard/get":       aryClipboardGet,
		"clipboard/set":       aryClipboardSet,
		"contacts":            aryContacts,
		"wifi/info":           aryWifiInfo,
		"wifi/toggle":         aryWifiToggle,
		"wifi/scan":           aryWifiScan,
		"notification":        aryNotification,
		"notification/remove": aryNotificationRemove,
		"tts":                 aryTTS,
		"tts/engines":         aryTTSEngines,
		"toast":               aryToast,
		"vibrate":             aryVibrate,
		"audio/record":        aryAudioRecord,
		"res/list":            aryResList,
		"res/delete":          aryResDelete,
		"sensor/list":         arySensorList,
		"wakelock":            aryWakeLock,
		"open-url":            aryOpenURL,
		"download":            aryDownload,
		"capabilities":        aryCapabilities,
		"terminal/history":    aryTerminalHistory,
	}
}

// handleAryPage serves the control panel.
func handleAryPage(w http.ResponseWriter, r *http.Request) {
	// The panel embeds inline ES5 handlers; CSP still locks it to this origin.
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("Content-Security-Policy", "default-src 'self'; script-src 'self' 'unsafe-inline'; style-src 'self' 'unsafe-inline'; img-src 'self' data:; media-src 'self'; connect-src 'self'; frame-ancestors 'none'")
	serveAsset(w, "aryterlink.html", aryterlinkHTML, "text/html; charset=utf-8")
}

// writeAryJSON writes one JSON response.
func writeAryJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_ = json.NewEncoder(w).Encode(v)
}

// handleAryAPI dispatches one action. The custom header plus the Origin check
// keep arbitrary websites from driving the phone APIs through a cross-origin
// POST; they are not authentication, the page stays open like the others.
func handleAryAPI(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST only", http.StatusMethodNotAllowed)
		return
	}
	if r.Header.Get("X-Aryterlink") != "1" || !arySameOrigin(r) {
		http.Error(w, "request rejected (same-origin page only)", http.StatusForbidden)
		return
	}
	action := strings.TrimPrefix(r.URL.Path, "/api/aryterlink/")
	fn, ok := aryActions[action]
	if !ok {
		http.NotFound(w, r)
		return
	}
	payload := map[string]any{}
	if r.Body != nil {
		_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&payload)
	}
	res, err := fn(payload)
	if err != nil {
		writeAryJSON(w, map[string]any{"success": false, "output": err.Error()})
		return
	}
	writeAryJSON(w, res)
}

// arySameOrigin rejects drive-by requests from other websites: a cross-origin
// POST always carries an Origin (or a mismatched Referer). Requests without
// either header (curl, native clients) are allowed.
func arySameOrigin(r *http.Request) bool {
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

// handleAryRes serves captured media: auth-free like the rest of the page,
// but basename-only and restricted to the media allowlist.
func handleAryRes(w http.ResponseWriter, r *http.Request) {
	name := filepath.Base(strings.TrimPrefix(r.URL.Path, "/aryterlink/res/"))
	mime, ok := aryAllowedExt[strings.ToLower(filepath.Ext(name))]
	if !ok || name == "." || name == "/" || name == "" {
		http.NotFound(w, r)
		return
	}
	data, err := os.ReadFile(aryResPath(name))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	disp := "inline"
	if r.URL.Query().Get("download") != "" {
		disp = "attachment"
	}
	w.Header().Set("Content-Type", mime)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("Content-Disposition", disp+`; filename="`+name+`"`)
	_, _ = w.Write(data)
}

// ---- payload helpers ----

var (
	aryPhoneRe = regexp.MustCompile(`^[\+\d\s\-\(\)]+$`)
	aryCtrlRe  = regexp.MustCompile(`[\x00-\x08\x0b\x0c\x0e-\x1f\x7f]`)
	aryCdRe    = regexp.MustCompile(`(?s)^\s*cd\s+(.*)$`)
)

// aryStr reads a string (or number) payload field.
func aryStr(m map[string]any, k string) string {
	switch v := m[k].(type) {
	case string:
		return v
	case float64:
		return strconv.FormatFloat(v, 'f', -1, 64)
	}
	return ""
}

// aryInt reads an int payload field with a default.
func aryInt(m map[string]any, k string, def int) int {
	switch v := m[k].(type) {
	case float64:
		return int(v)
	case string:
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return def
}

// aryFloat reads a float payload field with a default.
func aryFloat(m map[string]any, k string, def float64) float64 {
	switch v := m[k].(type) {
	case float64:
		return v
	case string:
		if n, err := strconv.ParseFloat(v, 64); err == nil {
			return n
		}
	}
	return def
}

// aryClamp bounds v to [lo,hi].
func aryClamp(v, lo, hi int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

// aryClean strips control characters and caps the length (in runes).
func aryClean(s string, max int) string {
	s = aryCtrlRe.ReplaceAllString(s, "")
	r := []rune(s)
	if len(r) > max {
		r = r[:max]
	}
	return string(r)
}

// errStr flattens an optional error.
func errStr(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// jsonResult wraps a Termux command's JSON output, keeping raw text when the
// output is not JSON.
func jsonResult(out string) map[string]any {
	var v any
	if err := json.Unmarshal([]byte(out), &v); err == nil {
		return map[string]any{"success": true, "data": v}
	}
	return map[string]any{"success": true, "output": out}
}

// cmdResult reports one command's output and success flag.
func cmdResult(out string, err error) map[string]any {
	if err != nil {
		if out == "" {
			out = err.Error()
		} else {
			out += "\n" + err.Error()
		}
		return map[string]any{"success": false, "output": out}
	}
	return map[string]any{"success": true, "output": out}
}

// runTermuxTimeout is runTermux with an explicit timeout for slow captures.
func runTermuxTimeout(timeout time.Duration, name string, args ...string) (string, error) {
	if !termuxHas(name) {
		return "", errors.New(name + " not installed (Termux:API)")
	}
	return runCmdsFn(timeout, "", name, args...)
}

// ---- actions ----

// aryTerminal runs the shared shell: cd updates the working directory, every
// other command runs through /bin/sh in it.
func aryTerminal(p map[string]any) (any, error) {
	if !aryTerminalOn {
		return nil, errors.New("terminal disabled (start fedbridge with -aryterlink-terminal)")
	}
	cmd := strings.TrimSpace(aryStr(p, "cmd"))
	if cmd == "" {
		return nil, errors.New("no command")
	}
	aryHistoryAdd(cmd)
	cwd := aryShellCwd()
	if m := aryCdRe.FindStringSubmatch(cmd); m != nil {
		target := strings.Trim(strings.TrimSpace(m[1]), `"'`)
		switch target {
		case "", "~":
			target, _ = os.UserHomeDir()
		case "-":
			target = aryPreviousCwd()
		}
		if !filepath.IsAbs(target) {
			target = filepath.Join(cwd, target)
		}
		target = filepath.Clean(target)
		if info, err := os.Stat(target); err != nil || !info.IsDir() {
			return map[string]any{"success": false, "output": "cd: " + target + ": No such directory", "cwd": cwd}, nil
		}
		arySwapCwd(target)
		return map[string]any{"success": true, "output": "", "cwd": target}, nil
	}
	shell, args := shellCommand(cmd)
	out, err := runCmdsFn(30*time.Second, cwd, shell, args...)
	res := map[string]any{"success": err == nil, "output": out, "cwd": cwd}
	if err != nil && out == "" {
		res["output"] = err.Error()
	}
	return res, nil
}

// aryTerminalHistory returns the shared shell history (oldest first).
func aryTerminalHistory(p map[string]any) (any, error) {
	return map[string]any{"success": true, "history": aryHistoryList()}, nil
}

// aryBattery reports the device battery status.
func aryBattery(p map[string]any) (any, error) {
	if termuxHas("termux-battery-status") {
		out, err := runTermux("termux-battery-status")
		if err != nil {
			return nil, err
		}
		return jsonResult(out), nil
	}
	if v, ok := aryBatteryNative(); ok {
		return map[string]any{"success": true, "data": v}, nil
	}
	return nil, errNoBackend
}

// aryFingerprint triggers the biometric prompt.
func aryFingerprint(p map[string]any) (any, error) {
	if termuxHas("termux-fingerprint") {
		out, err := runTermuxTimeout(30*time.Second, "termux-fingerprint")
		if err != nil {
			return nil, err
		}
		var v map[string]any
		if json.Unmarshal([]byte(out), &v) == nil {
			result, _ := v["auth_result"].(string)
			return map[string]any{
				"success":         true,
				"auth_result":     result,
				"authenticated":   result == "AUTH_RESULT_SUCCESS",
				"failed_attempts": v["failed_attempts"],
				"errors":          v["errors"],
			}, nil
		}
		return map[string]any{"success": false, "output": out}, nil
	}
	if v, ok := aryFingerprintNative(); ok {
		return v, nil
	}
	return nil, errNoBackend
}

// aryBrightness sets (level 0..255) or queries the screen brightness.
func aryBrightness(p map[string]any) (any, error) {
	set := false
	level := 0
	if v, ok := p["level"]; ok && v != nil {
		set = true
		level = aryClamp(aryInt(p, "level", 0), 0, 255)
	}
	if termuxHas("termux-brightness") {
		if set {
			_, err := runTermux("termux-brightness", strconv.Itoa(level))
			return map[string]any{"success": err == nil, "level": level, "output": errStr(err)}, nil
		}
	} else if v, ok := aryBrightnessNative(set, level); ok {
		return v, nil
	}
	if set {
		return nil, errNoBackend
	}
	out, err := runCmdsFn(termuxCmdTimeout, "", "settings", "get", "system", "screen_brightness")
	if err != nil {
		return map[string]any{"success": true, "output": "unknown"}, nil
	}
	return map[string]any{"success": true, "output": strings.TrimSpace(out)}, nil
}

// arySMSList reads the SMS inbox.
func arySMSList(p map[string]any) (any, error) {
	limit := aryClamp(aryInt(p, "limit", 20), 1, 200)
	out, err := runTermux("termux-sms-list", "-l", strconv.Itoa(limit))
	if err != nil {
		return nil, err
	}
	return jsonResult(out), nil
}

// arySMSSend sends one SMS after validating the number.
func arySMSSend(p map[string]any) (any, error) {
	number := aryClean(aryStr(p, "number"), 20)
	message := aryClean(aryStr(p, "message"), 500)
	if !aryPhoneRe.MatchString(number) {
		return nil, errors.New("invalid phone number")
	}
	out, err := runTermux("termux-sms-send", "-n", number, message)
	return cmdResult(out, err), nil
}

// aryTorch toggles the flashlight.
func aryTorch(p map[string]any) (any, error) {
	state := "off"
	if aryStr(p, "state") == "on" {
		state = "on"
	}
	_, err := runTermux("termux-torch", state)
	return map[string]any{"success": err == nil, "state": state, "output": errStr(err)}, nil
}

// aryCallLog reads the call history.
func aryCallLog(p map[string]any) (any, error) {
	out, err := runTermux("termux-call-log")
	if err != nil {
		return nil, err
	}
	return jsonResult(out), nil
}

// aryCall places a call after validating the number.
func aryCall(p map[string]any) (any, error) {
	number := aryClean(aryStr(p, "number"), 20)
	if !aryPhoneRe.MatchString(number) {
		return nil, errors.New("invalid phone number")
	}
	out, err := runTermux("termux-telephony-call", number)
	return cmdResult(out, err), nil
}

// aryCameraPhoto captures one photo into the media dir.
func aryCameraPhoto(p map[string]any) (any, error) {
	cam := aryInt(p, "camera", 0)
	if cam < 0 {
		cam = 0
	}
	cam %= 2
	if err := os.MkdirAll(aryResDirFn(), 0700); err != nil {
		return nil, err
	}
	name := aryNextResName("photo", ".jpg")
	if termuxHas("termux-camera-photo") {
		out, err := runTermuxTimeout(20*time.Second, "termux-camera-photo", "-c", strconv.Itoa(cam), aryResPath(name))
		if err != nil {
			return map[string]any{"success": false, "output": strings.TrimSpace(out + " " + errStr(err))}, nil
		}
		return map[string]any{"success": true, "file": name}, nil
	}
	if out, ok := aryCameraNative(cam, aryResPath(name)); ok {
		return map[string]any{"success": true, "file": name, "output": out}, nil
	} else if out != "" {
		return map[string]any{"success": false, "output": out}, nil
	}
	return nil, errNoBackend
}

// aryLocation reads the GPS location.
func aryLocation(p map[string]any) (any, error) {
	out, err := runTermuxTimeout(20*time.Second, "termux-location")
	if err != nil {
		return nil, err
	}
	return jsonResult(out), nil
}

// aryClipboardGet reads the clipboard (Termux, then the desktop tools).
func aryClipboardGet(p map[string]any) (any, error) {
	if termuxHas("termux-clipboard-get") {
		out, err := runTermux("termux-clipboard-get")
		if err != nil {
			return nil, err
		}
		return map[string]any{"success": true, "content": out}, nil
	}
	switch runtime.GOOS {
	case "darwin":
		if hasBin("pbpaste") {
			if out, err := runNative("pbpaste"); err == nil {
				return map[string]any{"success": true, "content": out}, nil
			}
		}
	case "windows":
		if hasBin("powershell") {
			if out, err := runNative("powershell", "-NoProfile", "-Command", "Get-Clipboard"); err == nil {
				return map[string]any{"success": true, "content": out}, nil
			}
		}
	default:
		if bin := firstBin("wl-paste"); bin != "" {
			if out, err := runNative(bin); err == nil {
				return map[string]any{"success": true, "content": out}, nil
			}
		}
		if bin := firstBin("xclip"); bin != "" {
			if out, err := runNative(bin, "-selection", "clipboard", "-o"); err == nil {
				return map[string]any{"success": true, "content": out}, nil
			}
		}
		if bin := firstBin("xsel"); bin != "" {
			if out, err := runNative(bin, "--clipboard", "--output"); err == nil {
				return map[string]any{"success": true, "content": out}, nil
			}
		}
	}
	return nil, errNoBackend
}

// aryClipboardSet writes the clipboard (Termux, then the desktop tools).
func aryClipboardSet(p map[string]any) (any, error) {
	text := aryClean(aryStr(p, "text"), 4096)
	if termuxHas("termux-clipboard-set") {
		_, err := runCmdsFn(termuxCmdTimeout, "", "/bin/sh", "-c", `printf '%s' "$1" | termux-clipboard-set`, "sh", text)
		return map[string]any{"success": err == nil, "output": errStr(err)}, nil
	}
	var name string
	var args []string
	switch runtime.GOOS {
	case "darwin":
		name = "pbcopy"
	case "windows":
		name, args = "powershell", []string{"-NoProfile", "-Command", "$input | Set-Clipboard"}
	default:
		if name = firstBin("wl-copy"); name == "" {
			if name = firstBin("xclip"); name != "" {
				args = []string{"-selection", "clipboard"}
			} else if name = firstBin("xsel"); name != "" {
				args = []string{"--clipboard", "--input"}
			}
		}
	}
	if name == "" {
		return nil, errNoBackend
	}
	var err error
	if runtime.GOOS == "windows" {
		_, err = runStdinFn(5*time.Second, text, name, args...)
	} else {
		// wl-copy/xclip keep owning the selection after we return.
		err = runDetachedFn(text, name, args...)
	}
	return map[string]any{"success": err == nil, "output": errStr(err)}, nil
}

// aryContacts lists the contacts.
func aryContacts(p map[string]any) (any, error) {
	out, err := runTermux("termux-contact-list")
	if err != nil {
		return nil, err
	}
	return jsonResult(out), nil
}

// aryWifiInfo reports the current WiFi connection.
func aryWifiInfo(p map[string]any) (any, error) {
	if termuxHas("termux-wifi-connectioninfo") {
		out, err := runTermux("termux-wifi-connectioninfo")
		if err != nil {
			return nil, err
		}
		return jsonResult(out), nil
	}
	w := collectWifi()
	if w.Source == "none" {
		return nil, errNoBackend
	}
	return map[string]any{"success": true, "data": w}, nil
}

// aryWifiToggle enables or disables WiFi.
func aryWifiToggle(p map[string]any) (any, error) {
	state := "false"
	if s := aryStr(p, "state"); s == "true" || s == "1" || s == "on" {
		state = "true"
	}
	if termuxHas("termux-wifi-enable") {
		_, err := runTermux("termux-wifi-enable", state)
		return map[string]any{"success": err == nil, "output": errStr(err)}, nil
	}
	if out, ok := aryWifiToggleNative(state == "true"); ok {
		return map[string]any{"success": true, "output": out}, nil
	}
	return nil, errNoBackend
}

// aryWifiScan lists nearby networks from Android's scan cache.
func aryWifiScan(p map[string]any) (any, error) {
	if termuxHas("termux-wifi-scaninfo") {
		out, err := runTermux("termux-wifi-scaninfo")
		if err != nil {
			return nil, err
		}
		return jsonResult(out), nil
	}
	if aps, src, ok := aryWifiScanNative(); ok {
		return map[string]any{"success": true, "data": aps, "source": src}, nil
	}
	return nil, errNoBackend
}

// aryNotification posts a notification (Termux, then the desktop).
func aryNotification(p map[string]any) (any, error) {
	title := aryClean(aryStr(p, "title"), 100)
	if title == "" {
		title = "AryterLink"
	}
	content := aryClean(aryStr(p, "content"), 300)
	id := aryClamp(aryInt(p, "id", 42), 1, 9999)
	if termuxHas("termux-notification") {
		_, err := runTermux("termux-notification", "-t", title, "-c", content, "-i", strconv.Itoa(id))
		return map[string]any{"success": err == nil, "output": errStr(err)}, nil
	}
	if ok, out := aryNotify(title, content, ""); ok {
		return map[string]any{"success": true, "output": out}, nil
	}
	return nil, errNoBackend
}

// aryNotificationRemove removes a posted notification (Termux only: the
// desktop notification daemons do not expose a remove command).
func aryNotificationRemove(p map[string]any) (any, error) {
	if !termuxHas("termux-notification-remove") {
		return nil, errors.New("notification removal needs Termux:API")
	}
	id := aryClamp(aryInt(p, "id", 42), 1, 9999)
	_, err := runTermux("termux-notification-remove", strconv.Itoa(id))
	return map[string]any{"success": err == nil, "output": errStr(err)}, nil
}

// aryTTS speaks text through Termux TTS or espeak.
func aryTTS(p map[string]any) (any, error) {
	text := aryClean(aryStr(p, "text"), 1000)
	if text == "" {
		return nil, errors.New("empty text")
	}
	rate := aryFloat(p, "rate", 1.0)
	if rate < 0.1 {
		rate = 0.1
	}
	if rate > 3.0 {
		rate = 3.0
	}
	if aryStr(p, "engine") == "espeak" {
		bin := "espeak-ng"
		if !termuxHas(bin) {
			bin = "espeak"
		}
		words := 80 + int((rate-0.1)/2.9*270)
		out, err := runCmdsFn(termuxCmdTimeout, "", bin, "-s", strconv.Itoa(words), text)
		return map[string]any{"success": err == nil, "engine": "espeak", "output": strings.TrimSpace(out + " " + errStr(err))}, nil
	}
	if termuxHas("termux-tts-speak") {
		out, err := runTermux("termux-tts-speak", "-r", strconv.FormatFloat(rate, 'f', 2, 64), text)
		return map[string]any{"success": err == nil, "engine": "termux", "output": strings.TrimSpace(out + " " + errStr(err))}, nil
	}
	if ok, out := aryTTSNative(text, rate); ok {
		return map[string]any{"success": true, "engine": "native", "output": out}, nil
	}
	return nil, errNoBackend
}

// aryTTSEngines lists the available TTS engines.
func aryTTSEngines(p map[string]any) (any, error) {
	engines := []map[string]any{}
	if out, err := runTermux("termux-tts-engines"); err == nil {
		var list []map[string]any
		if json.Unmarshal([]byte(out), &list) == nil {
			for _, e := range list {
				name, _ := e["name"].(string)
				label, _ := e["label"].(string)
				if label == "" {
					label = name
				}
				engines = append(engines, map[string]any{"id": name, "label": label, "type": "termux"})
			}
		}
	}
	for _, bin := range []string{"espeak-ng", "espeak"} {
		if hasBin(bin) {
			engines = append(engines, map[string]any{"id": "espeak", "label": "eSpeak (" + bin + ")", "type": "espeak"})
			break
		}
	}
	switch runtime.GOOS {
	case "darwin":
		if hasBin("say") {
			engines = append(engines, map[string]any{"id": "say", "label": "macOS say", "type": "native"})
		}
	case "windows":
		if hasBin("powershell") {
			engines = append(engines, map[string]any{"id": "sapi", "label": "Windows SAPI", "type": "native"})
		}
	}
	return map[string]any{"success": true, "engines": engines}, nil
}

// aryToast shows a toast (Termux) or a short desktop notification.
func aryToast(p map[string]any) (any, error) {
	msg := aryClean(aryStr(p, "message"), 200)
	bg := aryStr(p, "bg")
	switch bg {
	case "gray", "red", "green", "blue", "black", "white", "yellow":
	default:
		bg = "gray"
	}
	if termuxHas("termux-toast") {
		_, err := runTermux("termux-toast", "-b", bg, msg)
		return map[string]any{"success": err == nil, "output": errStr(err)}, nil
	}
	urgency := "normal"
	switch bg {
	case "red":
		urgency = "critical"
	case "gray":
		urgency = "low"
	}
	if ok, out := aryNotify("AryterLink", msg, urgency); ok {
		return map[string]any{"success": true, "output": out}, nil
	}
	return nil, errNoBackend
}

// aryVibrate vibrates the device.
func aryVibrate(p map[string]any) (any, error) {
	ms := aryClamp(aryInt(p, "ms", 1000), 50, 5000)
	args := []string{"-d", strconv.Itoa(ms)}
	if p["force"] != false {
		args = append(args, "-f")
	}
	_, err := runTermux("termux-vibrate", args...)
	return map[string]any{"success": err == nil, "output": errStr(err)}, nil
}

// aryAudioRecord records microphone audio into the media dir.
func aryAudioRecord(p map[string]any) (any, error) {
	secs := aryClamp(aryInt(p, "seconds", 5), 1, 120)
	if err := os.MkdirAll(aryResDirFn(), 0700); err != nil {
		return nil, err
	}
	if termuxHas("termux-record-audio") {
		name := aryNextResName("audio", ".3gp")
		out, err := runTermuxTimeout(time.Duration(secs+10)*time.Second, "termux-record-audio", "-l", strconv.Itoa(secs), aryResPath(name))
		if err != nil {
			return map[string]any{"success": false, "output": strings.TrimSpace(out + " " + errStr(err))}, nil
		}
		return map[string]any{"success": true, "file": name}, nil
	}
	name := aryNextResName("audio", ".wav")
	if out, ok := aryAudioNative(secs, aryResPath(name)); ok {
		return map[string]any{"success": true, "file": name, "output": out}, nil
	} else if out != "" {
		return map[string]any{"success": false, "output": out}, nil
	}
	return nil, errNoBackend
}

// aryResList lists captured media.
func aryResList(p map[string]any) (any, error) {
	return map[string]any{"success": true, "files": aryListRes()}, nil
}

// aryResDelete removes one captured file.
func aryResDelete(p map[string]any) (any, error) {
	name := filepath.Base(aryStr(p, "name"))
	if name == "." || name == "/" || name == "" {
		return nil, errors.New("invalid name")
	}
	if err := os.Remove(aryResPath(name)); err != nil {
		return map[string]any{"success": false, "output": err.Error()}, nil
	}
	return map[string]any{"success": true}, nil
}

// arySensorList lists the device sensors.
func arySensorList(p map[string]any) (any, error) {
	if termuxHas("termux-sensor") {
		out, err := runTermux("termux-sensor", "-l")
		if err != nil {
			return nil, err
		}
		var v map[string]any
		if json.Unmarshal([]byte(out), &v) == nil {
			if sensors, ok := v["sensors"]; ok {
				return map[string]any{"success": true, "sensors": sensors}, nil
			}
			return map[string]any{"success": true, "sensors": v}, nil
		}
		var lines []string
		for _, line := range strings.Split(out, "\n") {
			if line = strings.TrimSpace(line); line != "" {
				lines = append(lines, line)
			}
		}
		return map[string]any{"success": true, "sensors": lines}, nil
	}
	if list, ok := arySensorNative(); ok {
		return map[string]any{"success": true, "sensors": list}, nil
	}
	return nil, errNoBackend
}

// aryWakeLock acquires or releases the wake lock.
func aryWakeLock(p map[string]any) (any, error) {
	lock := aryStr(p, "action") == "lock"
	if termuxHas("termux-wake-lock") {
		cmd := "termux-wake-unlock"
		if lock {
			cmd = "termux-wake-lock"
		}
		_, err := runTermux(cmd)
		return map[string]any{"success": err == nil, "output": errStr(err)}, nil
	}
	if out, ok := aryWakeNative(lock); ok {
		return map[string]any{"success": true, "output": out}, nil
	}
	return nil, errNoBackend
}

// aryOpenURL opens an http(s) URL on the device.
func aryOpenURL(p map[string]any) (any, error) {
	u := aryClean(aryStr(p, "url"), 2048)
	if !strings.HasPrefix(u, "http://") && !strings.HasPrefix(u, "https://") {
		return nil, errors.New("only http/https URLs allowed")
	}
	if termuxHas("termux-open-url") {
		_, err := runTermux("termux-open-url", u)
		return map[string]any{"success": err == nil, "output": errStr(err)}, nil
	}
	var name string
	var args []string
	switch runtime.GOOS {
	case "darwin":
		name, args = "open", []string{u}
	case "windows":
		name, args = "cmd", []string{"/c", "start", "", u}
	default:
		name, args = "xdg-open", []string{u}
	}
	out, err := runNative(name, args...)
	return map[string]any{"success": err == nil, "output": strings.TrimSpace(out + " " + errStr(err))}, nil
}

// aryDownloadDir is where wget downloads land (kept apart from media).
func aryDownloadDir() string {
	return filepath.Join(filepath.Dir(aryResDirFn()), "downloads")
}

// aryDownload fetches a URL via termux-download or wget.
func aryDownload(p map[string]any) (any, error) {
	u := aryClean(aryStr(p, "url"), 2048)
	if !strings.HasPrefix(u, "http://") && !strings.HasPrefix(u, "https://") {
		return nil, errors.New("only http/https URLs allowed")
	}
	if aryStr(p, "method") == "wget" {
		dir := aryDownloadDir()
		if err := os.MkdirAll(dir, 0700); err != nil {
			return nil, err
		}
		out, err := runCmdsFn(60*time.Second, "", "wget", "-q", "-P", dir, u)
		return map[string]any{"success": err == nil, "output": strings.TrimSpace(out + " " + errStr(err)), "dir": dir}, nil
	}
	if !termuxHas("termux-download") {
		dir := aryDownloadDir()
		if err := os.MkdirAll(dir, 0700); err != nil {
			return nil, err
		}
		if hasBin("curl") {
			out, err := runCmdsFn(60*time.Second, dir, "curl", "-fsSLO", u)
			return map[string]any{"success": err == nil, "output": strings.TrimSpace(out + " " + errStr(err)), "dir": dir}, nil
		}
		if hasBin("wget") {
			out, err := runCmdsFn(60*time.Second, "", "wget", "-q", "-P", dir, u)
			return map[string]any{"success": err == nil, "output": strings.TrimSpace(out + " " + errStr(err)), "dir": dir}, nil
		}
		return nil, errNoBackend
	}
	out, err := runTermuxTimeout(30*time.Second, "termux-download", u)
	return cmdResult(out, err), nil
}

// ---- terminal history ----
// (the ring lives in aryterlinkexec.go; the action above exposes it)

// aryTermuxFeatures lists the Termux:API commands the page can use.
var aryTermuxFeatures = []string{
	"termux-battery-status", "termux-fingerprint", "termux-brightness",
	"termux-sms-list", "termux-sms-send", "termux-torch", "termux-call-log",
	"termux-telephony-call", "termux-camera-photo", "termux-location",
	"termux-clipboard-get", "termux-clipboard-set", "termux-contact-list",
	"termux-wifi-connectioninfo", "termux-wifi-enable", "termux-wifi-scaninfo",
	"termux-notification", "termux-notification-remove", "termux-tts-speak",
	"termux-tts-engines", "termux-toast", "termux-vibrate",
	"termux-record-audio", "termux-sensor", "termux-wake-lock",
	"termux-wake-unlock", "termux-open-url", "termux-download",
}

// aryCapabilities reports which Termux:API commands and the terminal are
// available (the page uses it to explain missing features).
func aryCapabilities(p map[string]any) (any, error) {
	avail := make(map[string]bool, len(aryTermuxFeatures))
	for _, n := range aryTermuxFeatures {
		avail[n] = termuxHas(n)
	}
	native := map[string]string{
		"clipboard":    clipboardBackend(),
		"notification": notifyBackend(),
		"tts":          ttsBackend(),
		"open-url":     openURLBackend(),
		"battery":      batteryBackend(),
		"wifi":         wifiBackend(),
		"brightness":   brightnessBackend(),
		"download":     downloadBackend(),
	}
	return map[string]any{"success": true, "available": avail, "native": native, "terminal": aryTerminalOn}, nil
}

// clipboardBackend names the tool that would serve clipboard actions.
func clipboardBackend() string {
	if termuxHas("termux-clipboard-get") {
		return "termux"
	}
	switch runtime.GOOS {
	case "darwin":
		if hasBin("pbpaste") {
			return "pbpaste"
		}
	case "windows":
		if hasBin("powershell") {
			return "powershell"
		}
	default:
		if b := firstBin("wl-paste", "xclip", "xsel"); b != "" {
			return b
		}
	}
	return "none"
}

// notifyBackend names the tool that would serve notifications.
func notifyBackend() string {
	if termuxHas("termux-notification") {
		return "termux"
	}
	switch runtime.GOOS {
	case "darwin":
		if hasBin("osascript") {
			return "osascript"
		}
	case "windows":
		if hasBin("msg") {
			return "msg"
		}
	default:
		if hasBin("notify-send") {
			return "notify-send"
		}
	}
	return "none"
}

// ttsBackend names the tool that would serve speech.
func ttsBackend() string {
	if termuxHas("termux-tts-speak") {
		return "termux"
	}
	switch runtime.GOOS {
	case "darwin":
		if hasBin("say") {
			return "say"
		}
	case "windows":
		if hasBin("powershell") {
			return "sapi"
		}
	}
	if b := firstBin("espeak-ng", "espeak"); b != "" {
		return b
	}
	return "none"
}

// openURLBackend names the tool that would open URLs.
func openURLBackend() string {
	if termuxHas("termux-open-url") {
		return "termux"
	}
	switch runtime.GOOS {
	case "darwin":
		if hasBin("open") {
			return "open"
		}
	case "windows":
		return "cmd"
	}
	if hasBin("xdg-open") {
		return "xdg-open"
	}
	return "none"
}

// batteryBackend names the battery source.
func batteryBackend() string {
	if termuxHas("termux-battery-status") {
		return "termux"
	}
	switch runtime.GOOS {
	case "darwin":
		if hasBin("pmset") {
			return "pmset"
		}
	case "windows":
		if hasBin("powershell") {
			return "powershell"
		}
	default:
		if _, _, ok := readLinuxBattery(); ok {
			return "sysfs"
		}
	}
	return "none"
}

// wifiBackend names the WiFi info source.
func wifiBackend() string {
	if termuxHas("termux-wifi-connectioninfo") {
		return "termux"
	}
	if w := collectWifi(); w.Source != "none" {
		return w.Source
	}
	return "none"
}

// brightnessBackend names the brightness source.
func brightnessBackend() string {
	if termuxHas("termux-brightness") {
		return "termux"
	}
	if runtime.GOOS == "linux" {
		if hasBin("brightnessctl") {
			return "brightnessctl"
		}
		if _, _, ok := readBacklight(); ok {
			return "sysfs"
		}
	}
	return "none"
}

// downloadBackend names the download source.
func downloadBackend() string {
	if termuxHas("termux-download") {
		return "termux"
	}
	if b := firstBin("curl", "wget"); b != "" {
		return b
	}
	return "none"
}
