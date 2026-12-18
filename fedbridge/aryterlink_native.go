package main

// Native desktop backends for the AryterLink page: every action keeps its
// JSON shape, so the panel works with or without Termux. Android still uses
// Termux:API first; desktop systems fall back to their standard tools.

import (
	"errors"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

// hasBin reports whether name is on PATH.
func hasBin(name string) bool {
	_, err := exec.LookPath(name)
	return err == nil
}

// firstBin returns the first available name, or "".
func firstBin(names ...string) string {
	for _, n := range names {
		if hasBin(n) {
			return n
		}
	}
	return ""
}

// runNative runs one desktop command with a short timeout.
func runNative(name string, args ...string) (string, error) {
	return runCmdsFn(5*time.Second, "", name, args...)
}

// runStdinFn runs one command feeding stdin. It is a seam like runCmdsFn.
var runStdinFn = func(timeout time.Duration, stdin string, name string, args ...string) (string, error) {
	return runCmdsStdin(timeout, stdin, name, args...)
}

// aryNotify shows a desktop notification; urgency is notify-send's
// low/normal/critical.
func aryNotify(title, content, urgency string) (map[string]any, bool) {
	switch runtime.GOOS {
	case "darwin":
		if hasBin("osascript") {
			out, err := runNative("osascript",
				"-e", "on run argv",
				"-e", "display notification (item 2 of argv) with title (item 1 of argv)",
				"-e", "end run",
				title, content)
			return map[string]any{"success": err == nil, "output": strings.TrimSpace(out + " " + errStr(err))}, true
		}
	case "windows":
		if hasBin("msg") {
			out, err := runNative("msg", "*", title+": "+content)
			return map[string]any{"success": err == nil, "output": strings.TrimSpace(out + " " + errStr(err))}, true
		}
	default:
		if hasBin("notify-send") {
			args := []string{title, content}
			if urgency != "" {
				args = append([]string{"-u", urgency}, args...)
			}
			out, err := runNative("notify-send", args...)
			return map[string]any{"success": err == nil, "output": strings.TrimSpace(out + " " + errStr(err))}, true
		}
	}
	return nil, false
}

// ---- battery ----

// aryPowerSupplyDir is the Linux battery source (a seam for tests).
var aryPowerSupplyDir = "/sys/class/power_supply"

// aryBatteryNative reads the battery without Termux.
func aryBatteryNative() (map[string]any, bool) {
	switch runtime.GOOS {
	case "darwin":
		if hasBin("pmset") {
			out, err := runNative("pmset", "-g", "batt")
			if err == nil {
				pct, status := parsePmsetBatt(out)
				return map[string]any{"percentage": pct, "status": status}, true
			}
		}
	case "windows":
		if hasBin("powershell") {
			out, err := runNative("powershell", "-NoProfile", "-Command", "(Get-CimInstance Win32_Battery).EstimatedChargeRemaining")
			if err == nil {
				pct, _ := strconv.Atoi(strings.TrimSpace(out))
				return map[string]any{"percentage": pct}, true
			}
		}
	default:
		if pct, status, ok := readLinuxBattery(); ok {
			return map[string]any{"percentage": pct, "status": status}, true
		}
	}
	return nil, false
}

// readLinuxBattery reads the first /sys/class/power_supply battery.
func readLinuxBattery() (int, string, bool) {
	entries, err := os.ReadDir(aryPowerSupplyDir)
	if err != nil {
		return 0, "", false
	}
	for _, e := range entries {
		dir := aryPowerSupplyDir + "/" + e.Name()
		capRaw, err := os.ReadFile(dir + "/capacity")
		if err != nil {
			continue
		}
		pct, err := strconv.Atoi(strings.TrimSpace(string(capRaw)))
		if err != nil {
			continue
		}
		status := ""
		if b, err := os.ReadFile(dir + "/status"); err == nil {
			status = strings.TrimSpace(string(b))
		}
		return pct, status, true
	}
	return 0, "", false
}

// parsePmsetBatt extracts the percentage and charging state from pmset.
func parsePmsetBatt(out string) (int, string) {
	pct := 0
	if i := strings.Index(out, "%"); i > 0 {
		j := i - 1
		for j >= 0 && out[j] >= '0' && out[j] <= '9' {
			j--
		}
		pct, _ = strconv.Atoi(out[j+1 : i])
	}
	status := ""
	switch {
	case strings.Contains(out, "discharging"):
		status = "DISCHARGING"
	case strings.Contains(out, "charging"):
		status = "CHARGING"
	case strings.Contains(out, "AC Power"):
		status = "AC"
	}
	return pct, status
}

// ---- TTS ----

// aryTTSNative speaks through the platform voice; rate is 0.1..3.
func aryTTSNative(text string, rate float64) (bool, string) {
	switch runtime.GOOS {
	case "darwin":
		if hasBin("say") {
			wpm := int(90 + rate*90)
			out, err := runNative("say", "-r", strconv.Itoa(wpm), text)
			return err == nil, strings.TrimSpace(out)
		}
	case "windows":
		if hasBin("powershell") {
			out, err := runNative("powershell", "-NoProfile", "-Command",
				"Add-Type -AssemblyName System.Speech; (New-Object System.Speech.Synthesis.SpeechSynthesizer).Speak($args[0])", text)
			return err == nil, strings.TrimSpace(out)
		}
	default:
		for _, bin := range []string{"espeak-ng", "espeak"} {
			if hasBin(bin) {
				out, err := runNative(bin, "-s", strconv.Itoa(int(80+rate*130)), text)
				return err == nil, strings.TrimSpace(out)
			}
		}
	}
	return false, ""
}

// ---- helpers shared with the web layer ----

// errNoBackend is returned when neither Termux nor the desktop tools exist.
var errNoBackend = errors.New("no backend available on this system")

// ---- platform shell ----

// shellCommand returns the platform shell invocation for the terminal.
func shellCommand(cmd string) (string, []string) {
	if runtime.GOOS == "windows" {
		return "cmd", []string{"/c", cmd}
	}
	return "/bin/sh", []string{"-c", cmd}
}

// ---- detached commands (clipboard owners must outlive the request) ----

// runDetachedFn starts a command that must keep running after the handler
// returns (wl-copy/xclip own the clipboard selection) and reaps it later.
var runDetachedFn = func(stdin string, name string, args ...string) error {
	cmd := exec.Command(name, args...)
	cmd.Stdin = strings.NewReader(stdin)
	if err := cmd.Start(); err != nil {
		return err
	}
	go func() { _ = cmd.Wait() }()
	return nil
}

// ---- brightness ----

// aryBacklightDir is the Linux backlight source (a seam for tests).
var aryBacklightDir = "/sys/class/backlight"

// readIntFile reads one integer sysfs attribute.
func readIntFile(path string) (int, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0, err
	}
	return strconv.Atoi(strings.TrimSpace(string(b)))
}

// readBacklight reads the first backlight device (current, max).
func readBacklight() (int, int, bool) {
	entries, err := os.ReadDir(aryBacklightDir)
	if err != nil {
		return 0, 0, false
	}
	for _, e := range entries {
		dir := aryBacklightDir + "/" + e.Name()
		cur, err1 := readIntFile(dir + "/brightness")
		max, err2 := readIntFile(dir + "/max_brightness")
		if err1 == nil && err2 == nil && max > 0 {
			return cur, max, true
		}
	}
	return 0, 0, false
}

// aryBrightnessNative sets (0..255) or queries the screen brightness.
func aryBrightnessNative(set bool, level int) (map[string]any, bool) {
	if runtime.GOOS != "linux" {
		return nil, false
	}
	if hasBin("brightnessctl") {
		if set {
			out, err := runNative("brightnessctl", "-q", "set", strconv.Itoa(level*100/255)+"%")
			return map[string]any{"success": err == nil, "level": level, "output": strings.TrimSpace(out + " " + errStr(err))}, true
		}
		out, err := runNative("brightnessctl", "get")
		maxOut, _ := runNative("brightnessctl", "max")
		cur, _ := strconv.Atoi(strings.TrimSpace(out))
		max, _ := strconv.Atoi(strings.TrimSpace(maxOut))
		if err == nil && max > 0 {
			return map[string]any{"success": true, "level": cur * 255 / max, "raw": cur, "max": max}, true
		}
	}
	if cur, max, ok := readBacklight(); ok && !set {
		return map[string]any{"success": true, "level": cur * 255 / max, "raw": cur, "max": max}, true
	}
	return nil, false
}

// ---- WiFi switch / explicit scan ----

// aryWifiToggleNative switches WiFi through NetworkManager.
func aryWifiToggleNative(on bool) (map[string]any, bool) {
	if runtime.GOOS != "linux" || !hasBin("nmcli") {
		return nil, false
	}
	state := "off"
	if on {
		state = "on"
	}
	out, err := runNative("nmcli", "radio", "wifi", state)
	return map[string]any{"success": err == nil, "output": strings.TrimSpace(out + " " + errStr(err))}, true
}

// aryWifiScanNative performs an explicit rescan (the Scan button) and returns
// the access points.
func aryWifiScanNative() (map[string]any, bool) {
	if runtime.GOOS != "linux" || !hasBin("nmcli") {
		return nil, false
	}
	out, err := runNative("nmcli", "-t", "-f", "IN-USE,SSID,BSSID,SIGNAL,SECURITY,FREQ", "dev", "wifi", "list", "--rescan", "yes")
	if err != nil {
		return map[string]any{"success": false, "output": errStr(err)}, true
	}
	return map[string]any{"success": true, "data": finalizeAPs(parseNmcliAPs(out)), "source": "nmcli"}, true
}

// ---- fingerprint ----

// aryFingerprintNative verifies a fingerprint with fprintd (Linux).
func aryFingerprintNative() (map[string]any, bool) {
	if runtime.GOOS != "linux" || !hasBin("fprintd-verify") {
		return nil, false
	}
	out, err := runCmdsFn(30*time.Second, "", "fprintd-verify")
	return map[string]any{"success": err == nil, "authenticated": err == nil, "output": strings.TrimSpace(out + " " + errStr(err))}, true
}

// ---- camera / audio / sensors ----

// aryCameraNative captures one frame into path (Linux v4l2 / macOS imagesnap).
func aryCameraNative(cam int, path string) (string, bool) {
	switch runtime.GOOS {
	case "linux":
		dev := "/dev/video" + strconv.Itoa(cam)
		if hasBin("ffmpeg") {
			out, err := runCmdsFn(20*time.Second, "", "ffmpeg", "-loglevel", "error", "-y", "-f", "v4l2", "-i", dev, "-frames:v", "1", path)
			return strings.TrimSpace(out + " " + errStr(err)), err == nil
		}
		if hasBin("fswebcam") {
			out, err := runCmdsFn(20*time.Second, "", "fswebcam", "-q", "-d", dev, "--no-banner", path)
			return strings.TrimSpace(out + " " + errStr(err)), err == nil
		}
	case "darwin":
		if hasBin("imagesnap") {
			out, err := runCmdsFn(20*time.Second, "", "imagesnap", "-q", path)
			return strings.TrimSpace(out + " " + errStr(err)), err == nil
		}
	}
	return "", false
}

// aryAudioNative records secs of audio into path.
func aryAudioNative(secs int, path string) (string, bool) {
	switch runtime.GOOS {
	case "linux":
		if hasBin("arecord") {
			out, err := runCmdsFn(time.Duration(secs+10)*time.Second, "", "arecord", "-q", "-d", strconv.Itoa(secs), "-f", "cd", "-t", "wav", path)
			return strings.TrimSpace(out + " " + errStr(err)), err == nil
		}
		if hasBin("ffmpeg") {
			out, err := runCmdsFn(time.Duration(secs+10)*time.Second, "", "ffmpeg", "-loglevel", "error", "-y", "-f", "alsa", "-i", "default", "-t", strconv.Itoa(secs), path)
			return strings.TrimSpace(out + " " + errStr(err)), err == nil
		}
	case "darwin":
		if hasBin("sox") {
			out, err := runCmdsFn(time.Duration(secs+10)*time.Second, "", "sox", "-q", "-d", path, "trim", "0", strconv.Itoa(secs))
			return strings.TrimSpace(out + " " + errStr(err)), err == nil
		}
	}
	return "", false
}

// aryHwmonDir is the Linux sensor source (a seam for tests).
var aryHwmonDir = "/sys/class/hwmon"

// arySensorNative lists Linux hwmon temperature inputs.
func arySensorNative() ([]string, bool) {
	if runtime.GOOS != "linux" {
		return nil, false
	}
	entries, err := os.ReadDir(aryHwmonDir)
	if err != nil {
		return nil, false
	}
	var list []string
	for _, e := range entries {
		dir := aryHwmonDir + "/" + e.Name()
		name := e.Name()
		if b, err := os.ReadFile(dir + "/name"); err == nil {
			name = strings.TrimSpace(string(b))
		}
		files, _ := os.ReadDir(dir)
		for _, f := range files {
			if strings.HasPrefix(f.Name(), "temp") && strings.HasSuffix(f.Name(), "_input") {
				list = append(list, name+":"+f.Name())
			}
		}
	}
	return list, true
}

// ---- wake lock (desktop) ----

var (
	aryWakeMu  sync.Mutex
	aryWakeCmd *exec.Cmd
)

// aryWakeNative starts/stops a sleep inhibitor (macOS caffeinate or Linux
// systemd-inhibit); ok is false when no tool exists.
func aryWakeNative(lock bool) (map[string]any, bool) {
	if runtime.GOOS == "windows" {
		return nil, false
	}
	aryWakeMu.Lock()
	defer aryWakeMu.Unlock()
	if !lock {
		if aryWakeCmd != nil {
			_ = aryWakeCmd.Process.Kill()
			aryWakeCmd = nil
		}
		return map[string]any{"success": true}, true
	}
	if aryWakeCmd != nil {
		return map[string]any{"success": true, "output": "already locked"}, true
	}
	var cmd *exec.Cmd
	if runtime.GOOS == "darwin" {
		if !hasBin("caffeinate") {
			return nil, false
		}
		cmd = exec.Command("caffeinate", "-d", "-t", "3600")
	} else {
		if !hasBin("systemd-inhibit") {
			return nil, false
		}
		cmd = exec.Command("systemd-inhibit", "--what=idle:sleep", "--who=aryterlink", "--why=web panel", "sleep", "3600")
	}
	if err := cmd.Start(); err != nil {
		return map[string]any{"success": false, "output": errStr(err)}, true
	}
	aryWakeCmd = cmd
	go func() { _ = cmd.Wait() }()
	return map[string]any{"success": true}, true
}
