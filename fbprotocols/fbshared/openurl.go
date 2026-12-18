package fbshared

// Cross-platform browser opening for login pages.
//
// On Linux the order is: $BROWSER, then the platform opener when Firefox is
// already running (so the URL lands in the existing Firefox), then a running
// Opera instance (single-instance browsers forward the URL to it), then
// NetSurf when neither process runs, then the platform opener and well-known
// browser names. Process detection is dynamic on every call (no cache).

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"time"
)

// OpenBrowserURL opens url with the first working candidate. logf may be nil;
// callers pass their protocol-prefixed logger to keep the messages uniform.
func OpenBrowserURL(url string, logf func(format string, args ...any)) error {
	if logf == nil {
		logf = func(string, ...any) {}
	}
	if b := strings.Fields(os.Getenv("BROWSER")); len(b) > 0 {
		if err := runOpen(b[0], append(b[1:], url)); err == nil {
			return nil
		}
	}
	switch runtime.GOOS {
	case "darwin":
		return runOpen("open", []string{url})
	case "windows":
		return runOpen("cmd", []string{"/c", "start", "", url})
	default:
		if !firefoxRunning() {
			if openWithOpera(url, logf) {
				return nil
			}
			if openWithNetsurf(url, logf) {
				return nil
			}
			logf("no firefox process detected; netsurf not available, falling back")
		}
		if err := runOpen("xdg-open", []string{url}); err == nil {
			return nil
		}
	}
	var errs []string
	for _, name := range []string{"firefox", "firefox-esr", "chromium", "chromium-browser", "google-chrome", "microsoft-edge"} {
		p, perr := exec.LookPath(name)
		if perr != nil {
			continue
		}
		if err := runOpen(p, []string{url}); err != nil {
			errs = append(errs, name)
			continue
		}
		return nil
	}
	if len(errs) > 0 {
		return fmt.Errorf("browser candidates failed: %s", strings.Join(errs, ", "))
	}
	return errors.New("no browser opener available")
}

// browserRunning reports whether one of the named browser processes runs.
// Checked dynamically on each open (no cache).
func browserRunning(names ...string) bool {
	if runtime.GOOS != "linux" {
		return false
	}
	for _, name := range names {
		if err := exec.Command("pgrep", "-x", name).Run(); err == nil {
			return true
		}
	}
	return false
}

func firefoxRunning() bool {
	return browserRunning("firefox", "firefox-esr", "firefox-bin")
}

func operaRunning() bool {
	return browserRunning("opera", "opera-bin")
}

// openWith starts the first available launcher with url and reports whether
// one succeeded. what is the log reason ("no firefox process detected").
func openWith(names []string, url string, logf func(string, ...any), what string) bool {
	for _, name := range names {
		p, err := exec.LookPath(name)
		if err != nil {
			continue
		}
		if err := runOpen(p, []string{url}); err == nil {
			logf("%s; opened with %s: %s", what, name, url)
			return true
		}
	}
	return false
}

// openWithOpera hands url to the running Opera instance; a missing launcher
// or a failed start falls through to NetSurf.
func openWithOpera(url string, logf func(string, ...any)) bool {
	if !operaRunning() {
		return false
	}
	return openWith([]string{"opera", "opera-stable"}, url, logf, "opera process detected (running instance)")
}

func openWithNetsurf(url string, logf func(string, ...any)) bool {
	return openWith([]string{"netsurf-gtk3", "netsurf-gtk", "netsurf"}, url, logf, "no firefox process detected")
}

// runOpen starts one opener and watches it up to 2s: a quick nonzero exit
// (the xdg-open no-handler class) is surfaced instead of swallowed; an atom
// still running after the window is treated as a successful handoff. The 8s
// context is a backstop so a wedged opener can never block us.
func runOpen(name string, args []string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	if err := cmd.Start(); err != nil {
		return err
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case <-time.After(2 * time.Second):
		return nil
	case err := <-done:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}
