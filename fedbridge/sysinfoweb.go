package main

// /api/sysinfo: live uname values, the current WiFi SSID and the local IP
// address list for the Sysinfo page (fourth nav tab). Read-only, no state,
// stdlib only; every external probe is bounded by cmdTimeout.

import (
	"context"
	_ "embed"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"time"
)

//go:embed sysinfo.html
var sysinfoHTML string

func init() {
	http.HandleFunc("/fedlet/sysinfo", handleSysinfoPage)
	http.HandleFunc("/api/sysinfo", handleSysinfoAPI)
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

// sysinfoUname mirrors the fields of `uname -snrvm`.
type sysinfoUname struct {
	Raw     string `json:"raw"`
	Sysname string `json:"sysname"`
	Node    string `json:"nodename"`
	Release string `json:"release"`
	Version string `json:"version"`
	Machine string `json:"machine"`
}

// sysinfoWifi is the current wireless network; Source names the probe that
// answered ("none" when nothing did).
type sysinfoWifi struct {
	SSID   string `json:"ssid"`
	Source string `json:"source"`
}

// sysinfoIface is one interface's address block.
type sysinfoIface struct {
	Name     string   `json:"name"`
	Up       bool     `json:"up"`
	Loopback bool     `json:"loopback"`
	MTU      int      `json:"mtu"`
	Addrs    []string `json:"addrs"`
}

func handleSysinfoAPI(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_ = json.NewEncoder(w).Encode(sysinfoReply{
		Uname: collectUname(),
		Wifi:  collectWifi(),
		IPs:   collectIPs(),
	})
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

// collectWifi probes for the current SSID in order of specificity: the Termux
// API on Android, iwgetid/nmcli on Linux, then `iw dev <iface> link`.
func collectWifi() sysinfoWifi {
	if _, err := exec.LookPath("termux-wifi-connectioninfo"); err == nil {
		if out, err := runCmdFn("termux-wifi-connectioninfo"); err == nil {
			if ssid := parseTermuxWifi(out); ssid != "" {
				return sysinfoWifi{SSID: ssid, Source: "termux-wifi-connectioninfo"}
			}
		}
	}
	if _, err := exec.LookPath("iwgetid"); err == nil {
		if out, err := runCmdFn("iwgetid", "-r"); err == nil && out != "" {
			return sysinfoWifi{SSID: out, Source: "iwgetid"}
		}
	}
	if _, err := exec.LookPath("nmcli"); err == nil {
		if out, err := runCmdFn("nmcli", "-t", "-f", "active,ssid", "dev", "wifi"); err == nil {
			if ssid := parseNmcliWifi(out); ssid != "" {
				return sysinfoWifi{SSID: ssid, Source: "nmcli"}
			}
		}
	}
	if _, err := exec.LookPath("iw"); err == nil {
		if ifaces, err := net.Interfaces(); err == nil {
			for _, in := range ifaces {
				// Only live, non-loopback interfaces can own a WiFi link.
				if in.Flags&net.FlagUp == 0 || in.Flags&net.FlagLoopback != 0 {
					continue
				}
				out, err := runCmdFn("iw", "dev", in.Name, "link")
				if err != nil {
					continue
				}
				if ssid := parseIwLink(out); ssid != "" {
					return sysinfoWifi{SSID: ssid, Source: "iw"}
				}
			}
		}
	}
	return sysinfoWifi{Source: "none"}
}

// parseTermuxWifi extracts ssid from termux-wifi-connectioninfo JSON.
func parseTermuxWifi(out string) string {
	var v struct {
		SSID string `json:"ssid"`
	}
	if err := json.Unmarshal([]byte(out), &v); err != nil {
		return ""
	}
	return strings.TrimSpace(v.SSID)
}

// parseNmcliWifi returns the SSID of the active network from
// `nmcli -t -f active,ssid dev wifi` lines ("yes:ssid").
func parseNmcliWifi(out string) string {
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "yes:") {
			continue
		}
		if ssid := strings.TrimSpace(strings.TrimPrefix(line, "yes:")); ssid != "" {
			return ssid
		}
	}
	return ""
}

// parseIwLink extracts SSID from `iw dev <iface> link` output.
func parseIwLink(out string) string {
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "SSID:") {
			return strings.TrimSpace(strings.TrimPrefix(line, "SSID:"))
		}
	}
	return ""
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
