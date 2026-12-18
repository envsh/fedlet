package main

// Termux:API bridge for the AryterLink page: bounded command execution,
// feature availability probing, the captured-media directory and the shared
// shell state (the page has no login, so there is one shell session).

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// termuxCmdTimeout bounds one Termux API call; captures pass their own.
const termuxCmdTimeout = 15 * time.Second

// runCmdsFn runs one command and returns its trimmed combined output. It is a
// variable so tests can stub the Termux side.
var runCmdsFn = func(timeout time.Duration, cwd string, name string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	if cwd != "" {
		cmd.Dir = cwd
	}
	out, err := cmd.CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

// runCmdsStdin runs one command feeding stdin and returns trimmed combined
// output (clipboard setters read stdin).
func runCmdsStdin(timeout time.Duration, stdin string, name string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Stdin = strings.NewReader(stdin)
	out, err := cmd.CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

// termuxHas reports whether a Termux:API command is installed.
func termuxHas(name string) bool {
	_, err := exec.LookPath(name)
	return err == nil
}

// runTermux runs one Termux API command, reporting a clear error when the
// companion app is not installed.
func runTermux(name string, args ...string) (string, error) {
	if !termuxHas(name) {
		return "", fmt.Errorf("%s not installed (Termux:API)", name)
	}
	return runCmdsFn(termuxCmdTimeout, "", name, args...)
}

// ---- captured media directory ----

// aryResDir is where captured photos, audio and downloads live.
func aryResDir() string {
	home, err := os.UserHomeDir()
	if err != nil {
		home = "/tmp"
	}
	return filepath.Join(home, ".config", "fedlet", "aryterlink", "res")
}

// aryResDirFn is the media-dir seam for tests.
var aryResDirFn = aryResDir

// aryAllowedExt is the media extension allowlist (mirrors AryterLink).
var aryAllowedExt = map[string]string{
	".jpg": "image/jpeg", ".jpeg": "image/jpeg", ".png": "image/png",
	".3gp": "audio/3gpp", ".mp4": "video/mp4", ".m4a": "audio/mp4",
	".aac": "audio/aac", ".mp3": "audio/mpeg", ".wav": "audio/wav",
}

// aryResPath resolves name inside the media dir with no traversal.
func aryResPath(name string) string {
	return filepath.Join(aryResDirFn(), filepath.Base(name))
}

// aryNextResName builds a timestamped capture name.
func aryNextResName(prefix, ext string) string {
	return prefix + "_" + time.Now().Format("20060102_150405") + ext
}

// aryResFile is one entry of the media listing.
type aryResFile struct {
	Name  string `json:"name"`
	Size  int64  `json:"size"`
	Mtime int64  `json:"mtime"`
	Type  string `json:"type"`
	Mime  string `json:"mime"`
}

// aryListRes lists the media dir (newest first), whitelisting extensions.
func aryListRes() ([]aryResFile, error) {
	if err := os.MkdirAll(aryResDirFn(), 0700); err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(aryResDirFn())
	if err != nil {
		return nil, err
	}
	out := make([]aryResFile, 0, len(entries))
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		ext := strings.ToLower(filepath.Ext(e.Name()))
		mime, ok := aryAllowedExt[ext]
		if !ok {
			continue
		}
		info, ierr := e.Info()
		if ierr != nil {
			continue
		}
		typ := "audio"
		switch {
		case strings.HasPrefix(mime, "image/"):
			typ = "image"
		case strings.HasPrefix(mime, "video/"):
			typ = "video"
		}
		out = append(out, aryResFile{Name: e.Name(), Size: info.Size(), Mtime: info.ModTime().Unix(), Type: typ, Mime: mime})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Mtime > out[j].Mtime })
	return out, nil
}

// ---- shared terminal state ----

// aryHistoryMax caps the shared shell history.
const aryHistoryMax = 100

var (
	aryHistoryMu sync.Mutex
	aryHistory   []string
)

// aryHistoryAdd appends cmd unless it repeats the newest entry.
func aryHistoryAdd(cmd string) {
	cmd = strings.TrimSpace(cmd)
	if cmd == "" {
		return
	}
	aryHistoryMu.Lock()
	defer aryHistoryMu.Unlock()
	if n := len(aryHistory); n > 0 && aryHistory[n-1] == cmd {
		return
	}
	aryHistory = append(aryHistory, cmd)
	if len(aryHistory) > aryHistoryMax {
		aryHistory = aryHistory[len(aryHistory)-aryHistoryMax:]
	}
}

// aryHistoryList returns a copy of the history (oldest first).
func aryHistoryList() []string {
	aryHistoryMu.Lock()
	defer aryHistoryMu.Unlock()
	return append([]string(nil), aryHistory...)
}

var (
	aryCwdMu   sync.Mutex
	aryCwd     string
	aryPrevCwd string
)

// aryHome is the fallback working directory.
func aryHome() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return "/"
	}
	return home
}

// aryShellCwd returns the shared shell working directory.
func aryShellCwd() string {
	aryCwdMu.Lock()
	defer aryCwdMu.Unlock()
	if aryCwd == "" {
		aryCwd = aryHome()
	}
	return aryCwd
}

// arySetCwd stores the shared shell working directory without touching the
// `cd -` history.
func arySetCwd(dir string) {
	aryCwdMu.Lock()
	aryCwd = dir
	aryCwdMu.Unlock()
}

// arySwapCwd stores dir and remembers the previous one for `cd -`.
func arySwapCwd(dir string) {
	aryCwdMu.Lock()
	if aryCwd == "" {
		aryCwd = aryHome()
	}
	aryPrevCwd, aryCwd = aryCwd, dir
	aryCwdMu.Unlock()
}

// aryPreviousCwd returns the directory before the last cd.
func aryPreviousCwd() string {
	aryCwdMu.Lock()
	defer aryCwdMu.Unlock()
	if aryPrevCwd == "" {
		return aryHome()
	}
	return aryPrevCwd
}
