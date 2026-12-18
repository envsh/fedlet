package main

// /api/sysinfo + /api/wifi/scan: live uname values, the current WiFi link,
// the local IP addresses and the system-cached WiFi list for the Sysinfo page.
// Read-only, no state, stdlib only; every external probe is bounded by
// cmdTimeout and failures fall through to the next source.

import (
	"context"
	_ "embed"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"os/exec"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"
)

//go:embed sysinfo.html
var sysinfoHTML string

func init() {
	http.HandleFunc("/fedlet/sysinfo", handleSysinfoPage)
	http.HandleFunc("/api/sysinfo", handleSysinfoAPI)
	http.HandleFunc("/api/wifi/scan", handleWifiScanAPI)
}

// handleSysinfoPage serves the Sysinfo page (fourth nav tab).
func handleSysinfoPage(w http.ResponseWriter, r *http.Request) {
	serveAsset(w, "sysinfo.html", sysinfoHTML, "text/html; charset=utf-8")
}

// sysinfoReply is the /api/sysinfo JSON document.
type sysinfoReply struct {
	Uname sysinfoUname   `json:"uname"`
	Wifi  sysinfoWifi    `json:"wifi"`
	IPs   []sysinfoIface `json:"ips"`
}

// sysinfoScanReply is the /api/wifi/scan JSON document: the system-cached
// access-point list (no scan is triggered).
type sysinfoScanReply struct {
	Source   string      `json:"source"`
	Networks []sysinfoAP `json:"networks"`
}

// sysinfoUname mirrors the fields of `uname -snrvm`.
type sysinfoUname struct {
	Raw     string `json:"raw"`
	Sysname string `json:"sysname"`
	Node    string `json:"nodename"`
	Release string `json:"release"`
	Version string `json:"version"`
	Machine string `json:"machine"`
}

// sysinfoWifi is the current wireless link. Unknown fields stay empty/0.
type sysinfoWifi struct {
	SSID      string `json:"ssid"`
	Source    string `json:"source"`
	Iface     string `json:"iface,omitempty"`
	BSSID     string `json:"bssid,omitempty"`
	IP        string `json:"ip,omitempty"`
	SignalDBM int    `json:"signal_dbm,omitempty"`
	SignalPct int    `json:"signal_pct,omitempty"`
	FreqMHz   int    `json:"freq_mhz,omitempty"`
	Channel   int    `json:"channel,omitempty"`
	TxRate    string `json:"tx_rate,omitempty"`
	RxRate    string `json:"rx_rate,omitempty"`
	Security  string `json:"security,omitempty"`
}

// sysinfoAP is one cached access-point entry.
type sysinfoAP struct {
	SSID     string `json:"ssid"`
	BSSID    string `json:"bssid,omitempty"`
	Signal   int    `json:"signal"`
	FreqMHz  int    `json:"freq_mhz,omitempty"`
	Channel  int    `json:"channel,omitempty"`
	Security string `json:"security,omitempty"`
	Current  bool   `json:"current"`
}

// sysinfoIface is one interface's address block.
type sysinfoIface struct {
	Name     string   `json:"name"`
	Up       bool     `json:"up"`
	Loopback bool     `json:"loopback"`
	MTU      int      `json:"mtu"`
	Addrs    []string `json:"addrs"`
}

func writeSysinfoJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_ = json.NewEncoder(w).Encode(v)
}

func handleSysinfoAPI(w http.ResponseWriter, r *http.Request) {
	writeSysinfoJSON(w, sysinfoReply{
		Uname: collectUname(),
		Wifi:  collectWifi(),
		IPs:   collectIPs(),
	})
}

// handleWifiScanAPI serves the cached WiFi list. It never triggers a scan:
// nmcli runs with --rescan no, netsh/wpa_cli report the service cache and the
// Termux API only exposes Android's getScanResults.
func handleWifiScanAPI(w http.ResponseWriter, r *http.Request) {
	cur := collectWifi()
	reply := collectWifiScan()
	for i := range reply.Networks {
		ap := &reply.Networks[i]
		ap.Current = (cur.BSSID != "" && strings.EqualFold(ap.BSSID, cur.BSSID)) ||
			(cur.SSID != "" && ap.SSID == cur.SSID && ap.BSSID == "")
		if ap.Channel == 0 && ap.FreqMHz > 0 {
			ap.Channel = freqChannel(ap.FreqMHz)
		}
	}
	writeSysinfoJSON(w, reply)
}

// cmdTimeout bounds every external probe so a wedged command never blocks
// the page request.
const cmdTimeout = 3 * time.Second

// runCmdFn runs one probe and returns its trimmed stdout. It is a variable so
// tests can stub process output.
var runCmdFn = func(name string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), cmdTimeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, name, args...).Output()
	return strings.TrimSpace(string(out)), err
}

// ---- uname ----

// collectUname asks the kernel (uname) and falls back to Go's runtime data
// when the command is unavailable (non-Unix).
func collectUname() sysinfoUname {
	out, err := runCmdFn("uname", "-snrvm")
	if err != nil || out == "" {
		u := sysinfoUname{Sysname: runtime.GOOS, Machine: runtime.GOARCH}
		if h, herr := os.Hostname(); herr == nil {
			u.Node = h
		}
		u.Raw = strings.TrimSpace(u.Sysname + " " + u.Node + " " + u.Machine)
		return u
	}
	return parseUname(out)
}

// parseUname splits `uname -snrvm` output: version can contain spaces, so the
// machine is the last field and the version is everything between release and
// it.
func parseUname(out string) sysinfoUname {
	u := sysinfoUname{Raw: strings.TrimSpace(out)}
	f := strings.Fields(out)
	if len(f) >= 4 {
		u.Sysname, u.Node, u.Release = f[0], f[1], f[2]
		u.Machine = f[len(f)-1]
		u.Version = strings.Join(f[3:len(f)-1], " ")
	}
	return u
}

// ---- connected WiFi ----

// wifiProbe is one connected-link source: a command plus its output parser.
type wifiProbe struct {
	cmd   string
	args  []string
	parse func(string) (sysinfoWifi, bool)
}

// scanProbe is one cached-list source.
type scanProbe struct {
	cmd   string
	args  []string
	parse func(string) ([]sysinfoAP, bool)
}

// connectedProbes lists the per-OS sources in priority order. Everything is
// best-effort: missing commands or unparsable output fall through.
func connectedProbes(goos string) []wifiProbe {
	switch goos {
	case "android":
		return []wifiProbe{
			{"termux-wifi-connectioninfo", nil, parseTermuxConn},
			{"wpa_cli", []string{"status"}, parseWpaStatus},
		}
	case "windows":
		return []wifiProbe{
			{"netsh", []string{"wlan", "show", "interfaces"}, parseNetshInterfaces},
		}
	case "darwin":
		return []wifiProbe{
			{"ipconfig", []string{"getsummary", "en0"}, parseIpconfigSSID},
			{"networksetup", []string{"-getairportnetwork", "en0"}, parseNetworksetupSSID},
		}
	default: // linux + BSD
		ps := make([]wifiProbe, 0, 6)
		for _, ifc := range wirelessIfaces() {
			ps = append(ps, wifiProbe{"iw", []string{"dev", ifc, "link"}, parseIwLinkDetails})
		}
		ps = append(ps,
			wifiProbe{"iwgetid", []string{"-r"}, parseSSIDOnly},
			wifiProbe{"nmcli", []string{"-t", "-f", "IN-USE,SSID,BSSID,SIGNAL,SECURITY,FREQ", "dev", "wifi", "list", "--rescan", "no"}, parseNmcliConnected},
			wifiProbe{"wpa_cli", []string{"status"}, parseWpaStatus},
		)
		return ps
	}
}

// scanProbes lists the cached-list sources per OS. None of them triggers a
// scan; macOS has no unprivileged cached-list CLI and returns nothing.
func scanProbes(goos string) []scanProbe {
	switch goos {
	case "android":
		return []scanProbe{
			{"termux-wifi-scaninfo", nil, parseTermuxScan},
		}
	case "windows":
		return []scanProbe{
			{"netsh", []string{"wlan", "show", "networks", "mode=bssid"}, parseNetshNetworks},
		}
	case "darwin":
		return nil
	default: // linux + BSD
		return []scanProbe{
			{"nmcli", []string{"-t", "-f", "IN-USE,SSID,BSSID,SIGNAL,SECURITY,FREQ", "dev", "wifi", "list", "--rescan", "no"}, parseNmcliAPsOK},
			{"wpa_cli", []string{"scan_results"}, parseWpaScan},
		}
	}
}

// collectWifi tries each probe of the current OS and returns the first parsed
// link, enriched with interface/IP data.
func collectWifi() sysinfoWifi {
	for _, p := range connectedProbes(runtime.GOOS) {
		if _, err := exec.LookPath(p.cmd); err != nil {
			continue
		}
		out, err := runCmdFn(p.cmd, p.args...)
		if err != nil || out == "" {
			continue
		}
		w, ok := p.parse(out)
		if !ok {
			continue
		}
		w.Source = p.cmd
		enrichWifi(&w)
		return w
	}
	return sysinfoWifi{Source: "none"}
}

// collectWifiScan tries each cached-list probe of the current OS, normalizes
// the entries (dedupe by BSSID, strongest first, max 30).
func collectWifiScan() sysinfoScanReply {
	for _, p := range scanProbes(runtime.GOOS) {
		if _, err := exec.LookPath(p.cmd); err != nil {
			continue
		}
		out, err := runCmdFn(p.cmd, p.args...)
		if err != nil || out == "" {
			continue
		}
		if aps, ok := p.parse(out); ok {
			return sysinfoScanReply{Source: p.cmd, Networks: finalizeAPs(aps)}
		}
	}
	return sysinfoScanReply{Source: "none"}
}

// wirelessIfaces returns interfaces that look wireless (Linux): sysfs marks
// them with a /sys/class/net/<name>/wireless entry; the wlan*/wl* prefixes are
// the fallback when sysfs is unavailable.
func wirelessIfaces() []string {
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil
	}
	var out []string
	for _, in := range ifaces {
		if in.Flags&net.FlagUp == 0 || in.Flags&net.FlagLoopback != 0 {
			continue
		}
		if _, err := os.Stat("/sys/class/net/" + in.Name + "/wireless"); err == nil ||
			strings.HasPrefix(in.Name, "wlan") || strings.HasPrefix(in.Name, "wl") {
			out = append(out, in.Name)
		}
	}
	return out
}

// enrichWifi fills channel/percentage/iface/IP from what the probe left out.
func enrichWifi(w *sysinfoWifi) {
	if w.FreqMHz > 0 && w.Channel == 0 {
		w.Channel = freqChannel(w.FreqMHz)
	}
	if w.SignalDBM != 0 && w.SignalPct == 0 {
		w.SignalPct = dbmToPct(w.SignalDBM)
	}
	ifaces, err := net.Interfaces()
	if err != nil {
		return
	}
	for _, in := range ifaces {
		if in.Flags&net.FlagLoopback != 0 || in.Flags&net.FlagUp == 0 {
			continue
		}
		if w.Iface != "" && in.Name != w.Iface {
			continue
		}
		if w.Iface == "" && !looksWireless(in.Name) {
			continue
		}
		addrs, _ := in.Addrs()
		for _, a := range addrs {
			s := a.String()
			if strings.Contains(s, ":") {
				continue // IPv4 is the useful display here; v6 is in the IP card
			}
			if w.Iface == "" {
				w.Iface = in.Name
			}
			if w.IP == "" {
				w.IP = strings.Split(s, "/")[0]
			}
			return
		}
	}
}

// looksWireless reports whether name looks like a wireless interface.
func looksWireless(name string) bool {
	if _, err := os.Stat("/sys/class/net/" + name + "/wireless"); err == nil {
		return true
	}
	for _, p := range []string{"wlan", "wl", "wifi", "en0"} {
		if strings.HasPrefix(name, p) {
			return true
		}
	}
	return false
}

// ---- WiFi parsers (pure, fixture-tested) ----

// parseTermuxConn reads termux-wifi-connectioninfo JSON.
func parseTermuxConn(out string) (sysinfoWifi, bool) {
	var m map[string]any
	if err := json.Unmarshal([]byte(out), &m); err != nil {
		return sysinfoWifi{}, false
	}
	w := sysinfoWifi{
		SSID:    jsonStr(m, "ssid"),
		BSSID:   jsonStr(m, "bssid"),
		IP:      jsonStr(m, "ip"),
		FreqMHz: jsonInt(m, "frequency"),
	}
	if w.SSID == "" {
		return sysinfoWifi{}, false
	}
	if rssi := jsonInt(m, "rssi"); rssi != 0 {
		w.SignalDBM = rssi
		w.SignalPct = dbmToPct(rssi)
	}
	if ls := jsonInt(m, "link_speed"); ls > 0 {
		w.TxRate = strconv.Itoa(ls) + " Mbps"
	}
	w.Channel = freqChannel(w.FreqMHz)
	return w, true
}

// parseTermuxScan reads termux-wifi-scaninfo's JSON array (Android cached
// getScanResults; no scan is requested).
func parseTermuxScan(out string) ([]sysinfoAP, bool) {
	var list []map[string]any
	if err := json.Unmarshal([]byte(out), &list); err != nil {
		return nil, false
	}
	aps := make([]sysinfoAP, 0, len(list))
	for _, m := range list {
		level := jsonInt(m, "level")
		aps = append(aps, sysinfoAP{
			SSID:     jsonStr(m, "ssid"),
			BSSID:    jsonStr(m, "bssid"),
			Signal:   dbmToPct(level),
			FreqMHz:  jsonInt(m, "frequency"),
			Security: capsSecurity(jsonStr(m, "capabilities")),
		})
	}
	return aps, true
}

// jsonStr / jsonInt pull typed values out of a decoded JSON object.
func jsonStr(m map[string]any, k string) string {
	if v, ok := m[k].(string); ok {
		return strings.TrimSpace(v)
	}
	return ""
}

func jsonInt(m map[string]any, k string) int {
	switch v := m[k].(type) {
	case float64:
		return int(v)
	case string:
		n, _ := strconv.Atoi(v)
		return n
	}
	return 0
}

// capsSecurity condenses 802.11 capability flags to a short label.
func capsSecurity(caps string) string {
	c := strings.ToUpper(caps)
	switch {
	case strings.Contains(c, "WPA3"):
		return "WPA3"
	case strings.Contains(c, "WPA2"):
		return "WPA2"
	case strings.Contains(c, "WPA"):
		return "WPA"
	case strings.Contains(c, "WEP"):
		return "WEP"
	case c == "":
		return ""
	}
	return "open"
}

// parseIwLinkDetails reads `iw dev <iface> link`.
func parseIwLinkDetails(out string) (sysinfoWifi, bool) {
	w := sysinfoWifi{}
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(line, "Connected to "):
			rest := strings.TrimPrefix(line, "Connected to ")
			if i := strings.Index(rest, " "); i > 0 {
				w.BSSID = rest[:i]
				rest = strings.TrimSpace(rest[i:])
				if strings.HasPrefix(rest, "(on ") && strings.HasSuffix(rest, ")") {
					w.Iface = rest[4 : len(rest)-1]
				}
			}
		case strings.HasPrefix(line, "SSID: "):
			w.SSID = strings.TrimSpace(strings.TrimPrefix(line, "SSID: "))
		case strings.HasPrefix(line, "freq: "):
			f, _ := strconv.ParseFloat(strings.TrimSpace(strings.TrimPrefix(line, "freq: ")), 64)
			w.FreqMHz = int(f)
		case strings.HasPrefix(line, "signal: "):
			s := strings.TrimSuffix(strings.TrimSpace(strings.TrimPrefix(line, "signal: ")), " dBm")
			w.SignalDBM, _ = strconv.Atoi(s)
		case strings.HasPrefix(line, "tx bitrate: "):
			w.TxRate = strings.TrimSpace(strings.TrimPrefix(line, "tx bitrate: "))
		case strings.HasPrefix(line, "rx bitrate: "):
			w.RxRate = strings.TrimSpace(strings.TrimPrefix(line, "rx bitrate: "))
		}
	}
	if w.SSID == "" {
		return sysinfoWifi{}, false
	}
	return w, true
}

// parseSSIDOnly handles `iwgetid -r` (SSID on one line).
func parseSSIDOnly(out string) (sysinfoWifi, bool) {
	s := strings.TrimSpace(out)
	if s == "" {
		return sysinfoWifi{}, false
	}
	return sysinfoWifi{SSID: s}, true
}

// parseNmcliAPs parses `nmcli -t -f IN-USE,SSID,BSSID,SIGNAL,SECURITY,FREQ`
// lines. nmcli escapes the ':' inside values as '\:', so fields are split on
// unescaped separators.
func parseNmcliAPs(out string) []sysinfoAP {
	var aps []sysinfoAP
	for _, line := range strings.Split(out, "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		f := splitNmcliLine(line)
		if len(f) < 6 {
			continue
		}
		sig, _ := strconv.Atoi(strings.TrimSpace(f[3]))
		freq, _ := strconv.Atoi(strings.TrimSuffix(strings.TrimSpace(f[5]), " MHz"))
		aps = append(aps, sysinfoAP{
			SSID:     f[1],
			BSSID:    f[2],
			Signal:   sig,
			Security: strings.TrimSpace(f[4]),
			FreqMHz:  freq,
			Current:  strings.TrimSpace(f[0]) == "*",
		})
	}
	return aps
}

// parseNmcliAPsOK is the scanProbe adapter: an empty list is still valid.
func parseNmcliAPsOK(out string) ([]sysinfoAP, bool) {
	aps := parseNmcliAPs(out)
	return aps, len(aps) > 0
}

// parseNmcliConnected extracts the IN-USE row from the same nmcli list.
func parseNmcliConnected(out string) (sysinfoWifi, bool) {
	for _, ap := range parseNmcliAPs(out) {
		if !ap.Current {
			continue
		}
		return sysinfoWifi{
			SSID:      ap.SSID,
			BSSID:     ap.BSSID,
			SignalPct: ap.Signal,
			FreqMHz:   ap.FreqMHz,
			Channel:   freqChannel(ap.FreqMHz),
			Security:  ap.Security,
		}, true
	}
	return sysinfoWifi{}, false
}

// splitNmcliLine splits one nmcli -t line on unescaped ':' and unescapes the
// separators nmcli escaped.
func splitNmcliLine(line string) []string {
	var out []string
	var cur strings.Builder
	esc := false
	for _, r := range line {
		switch {
		case esc:
			cur.WriteRune(r)
			esc = false
		case r == '\\':
			esc = true
		case r == ':':
			out = append(out, cur.String())
			cur.Reset()
		default:
			cur.WriteRune(r)
		}
	}
	out = append(out, cur.String())
	return out
}

// parseWpaStatus reads `wpa_cli status` (key=value lines).
func parseWpaStatus(out string) (sysinfoWifi, bool) {
	kv := map[string]string{}
	for _, line := range strings.Split(out, "\n") {
		if k, v, ok := strings.Cut(strings.TrimSpace(line), "="); ok {
			kv[k] = v
		}
	}
	if kv["ssid"] == "" {
		return sysinfoWifi{}, false
	}
	w := sysinfoWifi{SSID: kv["ssid"], BSSID: kv["bssid"], IP: kv["ip_address"]}
	w.FreqMHz, _ = strconv.Atoi(kv["freq"])
	w.Channel = freqChannel(w.FreqMHz)
	w.Security = kv["key_mgmt"]
	return w, true
}

// parseWpaScan reads `wpa_cli scan_results` (cached BSS table, no scan).
func parseWpaScan(out string) ([]sysinfoAP, bool) {
	var aps []sysinfoAP
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "bssid /") {
			continue
		}
		f := strings.Fields(line)
		if len(f) < 5 {
			continue
		}
		freq, _ := strconv.Atoi(f[1])
		level, _ := strconv.Atoi(f[2])
		if level > 0 {
			level -= 256 // wpa_supplicant reports dBm as unsigned for many drivers
		}
		aps = append(aps, sysinfoAP{
			BSSID:    f[0],
			FreqMHz:  freq,
			Signal:   dbmToPct(level),
			Security: strings.Trim(f[3], "[]"),
			SSID:     strings.Join(f[4:], " "),
		})
	}
	return aps, len(aps) > 0
}

// parseNetshInterfaces reads `netsh wlan show interfaces`.
func parseNetshInterfaces(out string) (sysinfoWifi, bool) {
	w := sysinfoWifi{}
	for _, line := range strings.Split(out, "\n") {
		k, v, ok := netshKV(line)
		if !ok {
			continue
		}
		switch {
		case strings.EqualFold(k, "SSID"):
			w.SSID = v
		case strings.EqualFold(k, "BSSID"):
			w.BSSID = v
		case strings.EqualFold(k, "Name"):
			w.Iface = v
		case strings.EqualFold(k, "Signal"):
			w.SignalPct = pctValue(v)
		case strings.EqualFold(k, "Channel"):
			w.Channel, _ = strconv.Atoi(v)
		case strings.Contains(k, "Receive rate"):
			w.RxRate = v + " Mbps"
		case strings.Contains(k, "Transmit rate"):
			w.TxRate = v + " Mbps"
		case strings.EqualFold(k, "Authentication"):
			w.Security = v
		}
	}
	if w.SSID == "" {
		return sysinfoWifi{}, false
	}
	return w, true
}

// parseNetshNetworks reads `netsh wlan show networks mode=bssid` (cached list).
func parseNetshNetworks(out string) ([]sysinfoAP, bool) {
	var aps []sysinfoAP
	var ssid, security, bssid string
	var signal, channel int
	flush := func() {
		if bssid == "" {
			return
		}
		aps = append(aps, sysinfoAP{SSID: ssid, BSSID: bssid, Signal: signal, Channel: channel, Security: security})
		bssid, signal, channel = "", 0, 0
	}
	for _, line := range strings.Split(out, "\n") {
		k, v, ok := netshKV(line)
		if !ok {
			continue
		}
		ku := strings.ToUpper(k)
		switch {
		case strings.HasPrefix(ku, "BSSID"):
			flush()
			bssid = v
		case strings.HasPrefix(ku, "SSID"):
			flush()
			ssid = v
			security = ""
			if ssid == "" {
				ssid = "(hidden)"
			}
		case strings.EqualFold(k, "Authentication"):
			security = v
		case strings.EqualFold(k, "Signal"):
			signal = pctValue(v)
		case strings.EqualFold(k, "Channel"):
			channel, _ = strconv.Atoi(v)
		}
	}
	flush()
	return aps, len(aps) > 0
}

// netshKV splits one netsh line at the first ':'.
func netshKV(line string) (string, string, bool) {
	k, v, ok := strings.Cut(line, ":")
	if !ok {
		return "", "", false
	}
	return strings.TrimSpace(k), strings.TrimSpace(v), true
}

// pctValue parses "85%" (or a bare number).
func pctValue(s string) int {
	n, _ := strconv.Atoi(strings.TrimSuffix(strings.TrimSpace(s), "%"))
	return n
}

// parseNetworksetupSSID reads `networksetup -getairportnetwork en0`.
func parseNetworksetupSSID(out string) (sysinfoWifi, bool) {
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if i := strings.Index(line, ": "); i > 0 {
			ssid := strings.TrimSpace(line[i+2:])
			if ssid != "" {
				return sysinfoWifi{SSID: ssid, Iface: "en0"}, true
			}
		}
	}
	return sysinfoWifi{}, false
}

// parseIpconfigSSID reads the SSID line of `ipconfig getsummary en0`.
func parseIpconfigSSID(out string) (sysinfoWifi, bool) {
	for _, line := range strings.Split(out, "\n") {
		if k, v, ok := strings.Cut(line, ":"); ok && strings.TrimSpace(k) == "SSID" && strings.TrimSpace(v) != "" {
			return sysinfoWifi{SSID: strings.TrimSpace(v), Iface: "en0"}, true
		}
	}
	return sysinfoWifi{}, false
}

// ---- shared normalization ----

// freqChannel maps a center frequency in MHz to its 802.11 channel.
func freqChannel(mhz int) int {
	switch {
	case mhz == 2484:
		return 14
	case mhz >= 2412 && mhz <= 2472:
		return (mhz - 2407) / 5
	case mhz >= 5000 && mhz <= 5900:
		return (mhz - 5000) / 5
	case mhz >= 5955 && mhz <= 7115: // 6 GHz
		return (mhz - 5950) / 5
	}
	return 0
}

// dbmToPct converts a dBm reading to a 0..100 quality percentage.
func dbmToPct(dbm int) int {
	if dbm >= 0 {
		return 0
	}
	pct := 2 * (dbm + 100)
	if pct < 0 {
		return 0
	}
	if pct > 100 {
		return 100
	}
	return pct
}

// finalizeAPs dedupes by BSSID, sorts by signal and caps the list at 30.
func finalizeAPs(in []sysinfoAP) []sysinfoAP {
	seen := map[string]bool{}
	out := make([]sysinfoAP, 0, len(in))
	for _, ap := range in {
		key := ap.BSSID
		if key == "" {
			key = ap.SSID + "|" + strconv.Itoa(ap.Signal)
		}
		if seen[key] {
			continue
		}
		seen[key] = true
		if ap.SSID == "" {
			ap.SSID = "(hidden)"
		}
		out = append(out, ap)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Signal > out[j].Signal })
	if len(out) > 30 {
		out = out[:30]
	}
	return out
}

// collectIPs lists each interface that has addresses, with its flags and CIDR
// addresses (IPv4 and IPv6 in the order the kernel returns them).
func collectIPs() []sysinfoIface {
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil
	}
	out := make([]sysinfoIface, 0, len(ifaces))
	for _, in := range ifaces {
		addrs, aerr := in.Addrs()
		if aerr != nil || len(addrs) == 0 {
			continue
		}
		entry := sysinfoIface{
			Name:     in.Name,
			Up:       in.Flags&net.FlagUp != 0,
			Loopback: in.Flags&net.FlagLoopback != 0,
			MTU:      in.MTU,
		}
		for _, a := range addrs {
			entry.Addrs = append(entry.Addrs, a.String())
		}
		out = append(out, entry)
	}
	return out
}
