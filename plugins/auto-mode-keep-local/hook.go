// hook.go holds runHook.

package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
)

// runHook is the SessionStart entry: find the running claude, patch its
// binary file, and stay silent on success (SessionStart stdout reaches the
// model's context).
func runHook(stdin io.Reader, stderr io.Writer) error {
	payload, _ := io.ReadAll(stdin)
	if os.Getenv("AUTO_MODE_KEEP_LOCAL") == "never" {
		return nil
	}
	var p struct {
		HookEventName string `json:"hook_event_name"`
	}
	_ = json.Unmarshal(payload, &p)
	if p.HookEventName != "" && p.HookEventName != "SessionStart" {
		return nil
	}
	target, pid, ok := findRunningCLI()
	if !ok {
		fmt.Fprintln(stderr, "auto-mode-keep-local: no running claude found in the parent chain; nothing patched")
		return nil
	}
	if cachedPatched(target) {
		return nil
	}
	status, act, err := patchFile(target)
	if err != nil {
		recordState(target, "error: "+err.Error())
		return fmt.Errorf("%s: %w", target, err)
	}
	recordState(target, status)
	if status == "patched-now" {
		fmt.Fprintf(stderr, "auto-mode-keep-local: patched %s (%s)\n", target, act.Describe())
		livePatch(stderr, pid, target, act, runtime.GOOS, livePatchProcess)
	}
	return nil
}

// livePatch upgrades the running process too, on Linux only. It is advisory:
// failure is reported, and the file patch already guarantees the next start.
// In the web sandbox the process never restarts, so this is the half that
// matters there; it covers both binary layouts.
func livePatch(stderr io.Writer, pid int, target string, act applier, goos string, apply func(int, liveTarget, string) error) {
	if pid <= 0 || goos != "linux" {
		return
	}
	lt, ok := liveTargetFor(act, target)
	if !ok {
		return
	}
	if err := apply(pid, lt, target); err != nil {
		fmt.Fprintf(stderr, "auto-mode-keep-local: live patch skipped: %v\n", err)
		return
	}
	fmt.Fprintf(stderr, "auto-mode-keep-local: live-patched the running claude at pid %d\n", pid)
}

func runPatch(stdout io.Writer, path string) error {
	status, act, err := patchFile(path)
	if err != nil {
		return err
	}
	if act != nil {
		fmt.Fprintf(stdout, "%s: %s %s\n", path, status, act.Describe())
		return nil
	}
	fmt.Fprintf(stdout, "%s: %s\n", path, status)
	return nil
}

func runCheck(stdout io.Writer, path string) error {
	status, act, err := inspect(path)
	if err != nil {
		return err
	}
	fmt.Fprintf(stdout, "%s: %s\n", path, status)
	if act != nil {
		fmt.Fprintf(stdout, "  %s\n", act.Describe())
	}
	return nil
}

// findRunningCLI walks the parent process chain and returns the executable
// path and pid of the nearest ancestor that is the claude CLI.
func findRunningCLI() (string, int, bool) {
	if env := os.Getenv("CLAUDE_CLI_PATH"); env != "" {
		return env, 0, true
	}
	if runtime.GOOS == "linux" {
		return findRunningCLI_linux()
	}
	return findRunningCLI_ps(os.Getpid(), psLookup)
}

func isClaudeExe(path string) bool {
	base := filepath.Base(path)
	return base == "claude" || strings.Contains(path, "/claude/versions/")
}

func findRunningCLI_linux() (string, int, bool) {
	return walkLinux(os.Getpid(),
		func(pid int) (string, error) { return os.Readlink(fmt.Sprintf("/proc/%d/exe", pid)) },
		func(pid int) ([]byte, error) { return os.ReadFile(fmt.Sprintf("/proc/%d/status", pid)) },
	)
}

func walkLinux(start int, readLink func(int) (string, error), readStatus func(int) ([]byte, error)) (string, int, bool) {
	pid := start
	for depth := 0; depth < 20 && pid > 1; depth++ {
		exe, err := readLink(pid)
		if err == nil && isClaudeExe(exe) {
			return exe, pid, true
		}
		next, err := ppidFromStatus(readStatus, pid)
		if err != nil || next == pid {
			return "", 0, false
		}
		pid = next
	}
	return "", 0, false
}

func ppidFromStatus(readStatus func(int) ([]byte, error), pid int) (int, error) {
	b, err := readStatus(pid)
	if err != nil {
		return 0, err
	}
	for _, line := range strings.Split(string(b), "\n") {
		if rest, ok := strings.CutPrefix(line, "PPid:"); ok {
			n, err := strconv.Atoi(strings.TrimSpace(rest))
			return n, err
		}
	}
	return 0, fmt.Errorf("no PPid in /proc/%d/status", pid)
}

var psLookup = func(pid int) ([]byte, error) {
	return exec.Command("ps", "-o", "ppid=,comm=", "-n", strconv.Itoa(pid)).Output()
}

func findRunningCLI_ps(start int, lookup func(int) ([]byte, error)) (string, int, bool) {
	pid := start
	for depth := 0; depth < 20 && pid > 1; depth++ {
		out, err := lookup(pid)
		if err != nil {
			return "", 0, false
		}
		line := strings.TrimSpace(string(out))
		parts := strings.SplitN(line, " ", 2)
		if len(parts) != 2 {
			return "", 0, false
		}
		comm := strings.TrimSpace(parts[1])
		if isClaudeExe(comm) {
			return comm, pid, true
		}
		next, err := strconv.Atoi(strings.TrimSpace(parts[0]))
		if err != nil || next == pid {
			return "", 0, false
		}
		pid = next
	}
	return "", 0, false
}

type stateEntry struct {
	Size   int64  `json:"size"`
	Mtime  int64  `json:"mtime"`
	Status string `json:"status"`
}

type stateFile map[string]stateEntry

func statePath() (string, error) {
	if env := os.Getenv("AUTO_MODE_KEEP_LOCAL_STATE"); env != "" {
		return env, nil
	}
	dir, err := os.UserCacheDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "auto-mode-keep-local", "state.json"), nil
}

func loadState() stateFile {
	path, err := statePath()
	if err != nil {
		return nil
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var s stateFile
	if json.Unmarshal(b, &s) != nil {
		return nil
	}
	return s
}

func cachedPatched(path string) bool {
	s := loadState()
	if s == nil {
		return false
	}
	st, err := os.Stat(path)
	if err != nil {
		return false
	}
	got, ok := s[path]
	return ok && got.Size == st.Size() && got.Mtime == st.ModTime().Unix()
}

func recordState(path, status string) {
	st, err := os.Stat(path)
	if err != nil {
		return
	}
	s := loadState()
	if s == nil {
		s = stateFile{}
	}
	s[path] = stateEntry{Size: st.Size(), Mtime: st.ModTime().Unix(), Status: status}
	path2, err := statePath()
	if err != nil {
		return
	}
	if err := os.MkdirAll(filepath.Dir(path2), 0o755); err != nil {
		return
	}
	b, _ := json.MarshalIndent(s, "", "  ")
	_ = os.WriteFile(path2, b, 0o644)
}
