package fbshared

// Browser-order tests with fake executables on PATH (no real browser, no
// network): pgrep decides which browser "runs", each fake browser records its
// invocation to a flag file.

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func writeOpenScript(t *testing.T, dir, name, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
}

// flagCmd is a fake browser that appends its args to flag and exits 0.
func flagCmd(flag string) string {
	return "#!/bin/sh\nprintf '%s\\n' \"$*\" >> " + flag + "\nexit 0\n"
}

func readFlag(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return string(b)
}

func TestOpenBrowserURLPrefersRunningOpera(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("linux browser order")
	}
	dir := t.TempDir()
	operaFlag := filepath.Join(dir, "opera.flag")
	netsurfFlag := filepath.Join(dir, "netsurf.flag")
	writeOpenScript(t, dir, "pgrep", "#!/bin/sh\n[ \"$2\" = opera ] && exit 0\nexit 1\n")
	writeOpenScript(t, dir, "opera", flagCmd(operaFlag))
	writeOpenScript(t, dir, "netsurf-gtk3", flagCmd(netsurfFlag))
	writeOpenScript(t, dir, "xdg-open", "#!/bin/sh\nexit 1\n")
	t.Setenv("PATH", dir)
	t.Setenv("BROWSER", "")

	url := "http://127.0.0.1:1/"
	if err := OpenBrowserURL(url, nil); err != nil {
		t.Fatalf("OpenBrowserURL: %v", err)
	}
	if got := readFlag(operaFlag); !strings.Contains(got, url) {
		t.Fatalf("opera got %q, want the url", got)
	}
	if got := readFlag(netsurfFlag); got != "" {
		t.Fatalf("netsurf must not run while opera runs, got %q", got)
	}
}

func TestOpenBrowserURLNetsurfWhenNoBrowserRuns(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("linux browser order")
	}
	dir := t.TempDir()
	netsurfFlag := filepath.Join(dir, "netsurf.flag")
	writeOpenScript(t, dir, "pgrep", "#!/bin/sh\nexit 1\n")
	writeOpenScript(t, dir, "netsurf-gtk3", flagCmd(netsurfFlag))
	writeOpenScript(t, dir, "xdg-open", "#!/bin/sh\nexit 1\n")
	t.Setenv("PATH", dir)
	t.Setenv("BROWSER", "")

	if err := OpenBrowserURL("http://127.0.0.1:1/", nil); err != nil {
		t.Fatalf("OpenBrowserURL: %v", err)
	}
	if got := readFlag(netsurfFlag); got == "" {
		t.Fatal("netsurf should run when no browser process exists")
	}
}

func TestOpenBrowserURLFirefoxWins(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("linux browser order")
	}
	dir := t.TempDir()
	xdgFlag := filepath.Join(dir, "xdg.flag")
	operaFlag := filepath.Join(dir, "opera.flag")
	netsurfFlag := filepath.Join(dir, "netsurf.flag")
	writeOpenScript(t, dir, "pgrep", "#!/bin/sh\n[ \"$2\" = firefox ] && exit 0\nexit 1\n")
	writeOpenScript(t, dir, "xdg-open", flagCmd(xdgFlag))
	writeOpenScript(t, dir, "opera", flagCmd(operaFlag))
	writeOpenScript(t, dir, "netsurf-gtk3", flagCmd(netsurfFlag))
	t.Setenv("PATH", dir)
	t.Setenv("BROWSER", "")

	if err := OpenBrowserURL("http://127.0.0.1:1/", nil); err != nil {
		t.Fatalf("OpenBrowserURL: %v", err)
	}
	if got := readFlag(xdgFlag); got == "" {
		t.Fatal("firefox running should hand off to xdg-open")
	}
	if readFlag(operaFlag) != "" || readFlag(netsurfFlag) != "" {
		t.Fatal("opera/netsurf must not run while firefox runs")
	}
}

func TestOpenBrowserURLFallsBackWhenOperaLauncherMissing(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("linux browser order")
	}
	dir := t.TempDir()
	netsurfFlag := filepath.Join(dir, "netsurf.flag")
	writeOpenScript(t, dir, "pgrep", "#!/bin/sh\n[ \"$2\" = opera ] && exit 0\nexit 1\n")
	writeOpenScript(t, dir, "netsurf-gtk3", flagCmd(netsurfFlag))
	writeOpenScript(t, dir, "xdg-open", "#!/bin/sh\nexit 1\n")
	t.Setenv("PATH", dir)
	t.Setenv("BROWSER", "")

	if err := OpenBrowserURL("http://127.0.0.1:1/", nil); err != nil {
		t.Fatalf("OpenBrowserURL: %v", err)
	}
	if got := readFlag(netsurfFlag); got == "" {
		t.Fatal("missing opera launcher should fall back to netsurf")
	}
}

func TestOpenBrowserURLBROWSERFirst(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("linux browser order")
	}
	dir := t.TempDir()
	customFlag := filepath.Join(dir, "custom.flag")
	operaFlag := filepath.Join(dir, "opera.flag")
	writeOpenScript(t, dir, "pgrep", "#!/bin/sh\n[ \"$2\" = opera ] && exit 0\nexit 1\n")
	writeOpenScript(t, dir, "custombr", flagCmd(customFlag))
	writeOpenScript(t, dir, "opera", flagCmd(operaFlag))
	t.Setenv("PATH", dir)
	t.Setenv("BROWSER", "custombr")

	if err := OpenBrowserURL("http://127.0.0.1:1/", nil); err != nil {
		t.Fatalf("OpenBrowserURL: %v", err)
	}
	if got := readFlag(customFlag); got == "" {
		t.Fatal("$BROWSER must be tried first")
	}
	if got := readFlag(operaFlag); got != "" {
		t.Fatalf("opera must not run when $BROWSER succeeded, got %q", got)
	}
}
