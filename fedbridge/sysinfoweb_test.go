package main

import (
	"strings"
	"testing"
)

func TestParseUname(t *testing.T) {
	u := parseUname("Linux myhost 6.1.0-13-amd64 #1 SMP PREEMPT_DYNAMIC Debian 6.1.55-1 (2023-09-29) x86_64")
	if u.Sysname != "Linux" || u.Node != "myhost" || u.Release != "6.1.0-13-amd64" || u.Machine != "x86_64" {
		t.Fatalf("uname = %+v", u)
	}
	if !strings.Contains(u.Version, "SMP") || u.Raw == "" {
		t.Fatalf("version/raw = %+v", u)
	}
}

func TestCollectUnameStubbed(t *testing.T) {
	old := runCmdFn
	runCmdFn = func(name string, args ...string) (string, error) {
		return "Linux host 6.1 x86_64", nil
	}
	defer func() { runCmdFn = old }()
	u := collectUname()
	if u.Sysname != "Linux" || u.Node != "host" || u.Release != "6.1" || u.Machine != "x86_64" {
		t.Fatalf("uname = %+v", u)
	}
}

func TestParseTermuxWifi(t *testing.T) {
	if got := parseTermuxWifi(`{"ssid":"MyWifi","ip":"192.168.1.5"}`); got != "MyWifi" {
		t.Fatalf("ssid = %q", got)
	}
	if got := parseTermuxWifi("not json"); got != "" {
		t.Fatalf("bad json = %q, want empty", got)
	}
}

func TestParseNmcliWifi(t *testing.T) {
	if got := parseNmcliWifi("no:Other\nyes:MyWifi\nyes:\n"); got != "MyWifi" {
		t.Fatalf("ssid = %q", got)
	}
	if got := parseNmcliWifi("no:Other\n"); got != "" {
		t.Fatalf("no active = %q, want empty", got)
	}
}

func TestParseIwLink(t *testing.T) {
	out := "Connected to aa:bb (on wlan0)\n\tSSID: MyWifi\n\tfreq: 2412\n"
	if got := parseIwLink(out); got != "MyWifi" {
		t.Fatalf("ssid = %q", got)
	}
	if got := parseIwLink("Not connected.\n"); got != "" {
		t.Fatalf("not connected = %q, want empty", got)
	}
}

func TestCollectIPsShapes(t *testing.T) {
	for _, e := range collectIPs() {
		if e.Name == "" {
			t.Fatalf("empty interface name: %+v", e)
		}
		for _, a := range e.Addrs {
			if a == "" {
				t.Errorf("empty address on %s", e.Name)
			}
		}
	}
}
