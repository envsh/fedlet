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

func TestParseTermuxConn(t *testing.T) {
	out := `{"ssid":"MyWifi","bssid":"aa:bb:cc:dd:ee:ff","ip":"192.168.1.5","rssi":-55,"frequency":2412,"link_speed":72}`
	w, ok := parseTermuxConn(out)
	if !ok {
		t.Fatal("parseTermuxConn failed")
	}
	if w.SSID != "MyWifi" || w.BSSID != "aa:bb:cc:dd:ee:ff" || w.IP != "192.168.1.5" {
		t.Fatalf("wifi = %+v", w)
	}
	if w.SignalDBM != -55 || w.SignalPct != 90 || w.FreqMHz != 2412 || w.Channel != 1 || w.TxRate != "72 Mbps" {
		t.Fatalf("derived = %+v", w)
	}
	if _, ok := parseTermuxConn("not json"); ok {
		t.Fatal("bad json must not parse")
	}
}

func TestParseTermuxScan(t *testing.T) {
	out := `[{"ssid":"A","bssid":"11:22:33:44:55:66","frequency":2412,"level":-50,"capabilities":"[WPA2-PSK-CCMP][ESS]"},{"ssid":"B","bssid":"22:33:44:55:66:77","frequency":2437,"level":-80,"capabilities":"[ESS]"}]`
	aps, ok := parseTermuxScan(out)
	if !ok || len(aps) != 2 {
		t.Fatalf("aps = %+v ok=%v", aps, ok)
	}
	if aps[0].SSID != "A" || aps[0].Signal != 100 || aps[0].Security != "WPA2" {
		t.Fatalf("first = %+v", aps[0])
	}
	if aps[1].Signal != 40 || aps[1].Security != "open" {
		t.Fatalf("second = %+v", aps[1])
	}
}

func TestParseIwLinkDetails(t *testing.T) {
	out := "Connected to 3c:bc:d0:27:d2:c3 (on wlan0)\n" +
		"\tSSID: 102\n\tfreq: 2412.0\n" +
		"\tRX: 893448800 bytes (1904747 packets)\n\tTX: 473032886 bytes (1192519 packets)\n" +
		"\tsignal: -68 dBm\n" +
		"\trx bitrate: 7.2 MBit/s MCS 0 short GI\n" +
		"\ttx bitrate: 28.9 MBit/s MCS 3 short GI\n"
	w, ok := parseIwLinkDetails(out)
	if !ok {
		t.Fatal("parseIwLinkDetails failed")
	}
	if w.SSID != "102" || w.BSSID != "3c:bc:d0:27:d2:c3" || w.Iface != "wlan0" {
		t.Fatalf("identity = %+v", w)
	}
	if w.FreqMHz != 2412 || w.SignalDBM != -68 || !strings.Contains(w.TxRate, "28.9") || !strings.Contains(w.RxRate, "7.2") {
		t.Fatalf("details = %+v", w)
	}
}

func TestSplitNmcliLine(t *testing.T) {
	got := splitNmcliLine(`*:102:3C\:BC\:D0\:27\:D2\:C3:53:WPA2:2412 MHz`)
	want := []string{"*", "102", "3C:BC:D0:27:D2:C3", "53", "WPA2", "2412 MHz"}
	if len(got) != len(want) {
		t.Fatalf("fields = %#v", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("field %d = %q want %q", i, got[i], want[i])
		}
	}
}

func TestParseNmcliAPs(t *testing.T) {
	out := " :OPR9spfwd:E6\\:47\\:90\\:C2\\:C5\\:77:75:WPA2:2412 MHz\n" +
		"*:102:3C\\:BC\\:D0\\:27\\:D2\\:C3:53:WPA2:2412 MHz\n" +
		" ::42\\:FF\\:A6\\:9A\\:FA\\:5B:55:WPA2:2422 MHz\n"
	aps := parseNmcliAPs(out)
	if len(aps) != 3 {
		t.Fatalf("aps = %+v", aps)
	}
	w, ok := parseNmcliConnected(out)
	if !ok {
		t.Fatal("no IN-USE row parsed")
	}
	if w.SSID != "102" || w.BSSID != "3C:BC:D0:27:D2:C3" || w.SignalPct != 53 || w.Channel != 1 || w.Security != "WPA2" {
		t.Fatalf("connected = %+v", w)
	}
}

func TestParseWpaStatus(t *testing.T) {
	out := "bssid=02:00:01:02:03:04\nssid=test network\n" +
		"key_mgmt=WPA-PSK\nwpa_state=COMPLETED\nip_address=192.168.1.21\nfreq=2437\n"
	w, ok := parseWpaStatus(out)
	if !ok || w.SSID != "test network" || w.IP != "192.168.1.21" || w.Channel != 6 {
		t.Fatalf("wifi = %+v ok=%v", w, ok)
	}
}

func TestParseWpaScan(t *testing.T) {
	out := "bssid / frequency / signal level / flags / ssid\n" +
		"00:09:5b:95:e0:4e\t2412\t208\t[WPA-PSK-CCMP]\tjkm private\n" +
		"02:55:24:33:77:a3\t2462\t187\t[WPA-PSK-TKIP]\ttesting\n"
	aps, ok := parseWpaScan(out)
	if !ok || len(aps) != 2 {
		t.Fatalf("aps = %+v ok=%v", aps, ok)
	}
	if aps[0].SSID != "jkm private" || aps[0].Signal != 100 {
		t.Fatalf("first = %+v", aps[0])
	}
	if aps[1].Signal != 62 {
		t.Fatalf("second = %+v", aps[1])
	}
}

func TestParseNetshInterfaces(t *testing.T) {
	out := "    Name : Onboard 802.11ac\n    SSID : TestNet\n" +
		"    BSSID : 70:d3:79:e0:8e:ee\n    Signal : 85%\n    Channel : 64\n" +
		"    Receive rate (Mbps) : 1300\n    Transmit rate (Mbps) : 600\n" +
		"    Authentication : WPA2-Personal\n"
	w, ok := parseNetshInterfaces(out)
	if !ok {
		t.Fatal("parseNetshInterfaces failed")
	}
	if w.SSID != "TestNet" || w.BSSID != "70:d3:79:e0:8e:ee" || w.SignalPct != 85 || w.Channel != 64 {
		t.Fatalf("wifi = %+v", w)
	}
	if w.RxRate != "1300 Mbps" || w.TxRate != "600 Mbps" || w.Security != "WPA2-Personal" {
		t.Fatalf("rates/security = %+v", w)
	}
}

func TestParseNetshNetworks(t *testing.T) {
	out := "SSID 3 : TestNet\n    Network type : Infrastructure\n    Authentication : WPA2-Personal\n" +
		"    BSSID 1 : 70:d3:79:d6:8c:ee\n        Signal : 30%\n        Channel : 36\n" +
		"    BSSID 2 : 70:d3:79:e0:8e:ee\n        Signal : 85%\n        Channel : 64\n" +
		"SSID 4 : \n    Authentication : WPA2-Personal\n" +
		"    BSSID 1 : 00:11:22:33:44:55\n        Signal : 10%\n        Channel : 1\n"
	aps, ok := parseNetshNetworks(out)
	if !ok || len(aps) != 3 {
		t.Fatalf("aps = %+v ok=%v", aps, ok)
	}
	if aps[0].SSID != "TestNet" || aps[0].Signal != 30 || aps[0].Channel != 36 {
		t.Fatalf("first = %+v", aps[0])
	}
	if aps[1].SSID != "TestNet" || aps[1].Signal != 85 {
		t.Fatalf("second = %+v", aps[1])
	}
	if aps[2].SSID != "(hidden)" || aps[2].Security != "WPA2-Personal" {
		t.Fatalf("hidden = %+v", aps[2])
	}
}

func TestParseMacSSID(t *testing.T) {
	if w, ok := parseNetworksetupSSID("Current Wi-Fi Network: MyWifi\n"); !ok || w.SSID != "MyWifi" || w.Iface != "en0" {
		t.Fatalf("networksetup = %+v ok=%v", w, ok)
	}
	if _, ok := parseNetworksetupSSID("You are not associated with an AirPort network.\n"); ok {
		t.Fatal("unassociated must not parse")
	}
	if w, ok := parseIpconfigSSID("  SSID : MyWifi\n"); !ok || w.SSID != "MyWifi" {
		t.Fatalf("ipconfig = %+v ok=%v", w, ok)
	}
}

func TestFreqChannel(t *testing.T) {
	cases := map[int]int{2412: 1, 2437: 6, 2484: 14, 5180: 36, 5955: 1, 1234: 0}
	for mhz, want := range cases {
		if got := freqChannel(mhz); got != want {
			t.Fatalf("freqChannel(%d)=%d want %d", mhz, got, want)
		}
	}
}

func TestDbmToPct(t *testing.T) {
	cases := map[int]int{-68: 64, -30: 100, -100: 0, -110: 0, 0: 0}
	for dbm, want := range cases {
		if got := dbmToPct(dbm); got != want {
			t.Fatalf("dbmToPct(%d)=%d want %d", dbm, got, want)
		}
	}
}

func TestFinalizeAPs(t *testing.T) {
	in := []sysinfoAP{
		{SSID: "weak", BSSID: "b1", Signal: 10},
		{SSID: "strong", BSSID: "b2", Signal: 90},
		{SSID: "dup", BSSID: "b2", Signal: 50},
	}
	out := finalizeAPs(in)
	if len(out) != 2 || out[0].SSID != "strong" || out[1].SSID != "weak" {
		t.Fatalf("out = %+v", out)
	}
	many := make([]sysinfoAP, 35)
	for i := range many {
		many[i] = sysinfoAP{SSID: "s", BSSID: string(rune('a' + i)), Signal: i}
	}
	if got := finalizeAPs(many); len(got) != 30 {
		t.Fatalf("cap = %d, want 30", len(got))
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
