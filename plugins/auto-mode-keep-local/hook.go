// hook.go holds runHook.

package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// runHook is the hook entry. SessionStart finds the running claude, patches
// its binary file, and stays silent on success (SessionStart stdout reaches
// the model's context). PermissionDenied records the denial.
func runHook(stdin io.Reader, stderr io.Writer) error {
	payload, _ := io.ReadAll(stdin)
	if os.Getenv("AUTO_MODE_KEEP_LOCAL") == "never" {
		return nil
	}
	var p struct {
		HookEventName string `json:"hook_event_name"`
	}
	_ = json.Unmarshal(payload, &p)
	if p.HookEventName == "PermissionDenied" {
		return logDenial(payload, time.Now(), runningCLIPatched())
	}
	if p.HookEventName != "" && p.HookEventName != "SessionStart" {
		return nil
	}
	target, pid, ok := findRunningCLI()
	if !ok {
		fmt.Fprintln(stderr, "auto-mode-keep-local: no running claude found in the parent chain; nothing patched")
		return nil
	}
	// The prompts go first: the file patch renames a new binary over the path the process maps.
	promptErr := fixPrompts(stderr, target, pid)
	return errors.Join(promptErr, patchSession(stderr, target, pid, runtime.GOOS, livePatchProcess))
}

// runningCLIPatched reports whether the state file records a patch for the
// claude above this process, live or in its file.
func runningCLIPatched() bool {
	target, pid, ok := findRunningCLI()
	if !ok {
		return false
	}
	entry, ok := cachedEntry(target)
	if !ok {
		return false
	}
	live := pid > 0 && entry.LivePid == int64(pid)
	return live || strings.HasPrefix(entry.Status, "patched")
}

// patchSession runs both halves of the patch for one session. The halves are
// gated independently. A read-only filesystem blocks the staged file write
// but never the live step. A recorded live pid silences the live step only
// for the process it names. The process that ran the hook is the one the
// live step matters for. A live success makes the session a success even
// when the file half could not write.
func patchSession(stderr io.Writer, target string, pid int, goos string, liveApply func(int, liveTarget, string) error) error {
	prev, havePrev := cachedEntry(target)
	fileDone := havePrev && prev.Status != "" && !strings.HasPrefix(prev.Status, "error:")
	liveDone := havePrev && pid > 0 && prev.LivePid == int64(pid)

	var act applier
	var fileErr error
	if !fileDone {
		var status string
		status, act, fileErr = patchFile(target)
		if fileErr != nil {
			fmt.Fprintf(stderr, "auto-mode-keep-local: %s: file patch failed: %v\n", target, fileErr)
			recordState(target, "error: "+fileErr.Error())
		} else {
			recordState(target, status)
			if status == "patched-now" {
				fmt.Fprintf(stderr, "auto-mode-keep-local: patched %s (%s)\n", target, act.Describe())
			}
		}
	}

	liveOK := liveDone
	if !liveDone && goos == "linux" && pid > 0 {
		if lt, ok := liveTargetFor(target, act); ok {
			liveOK = livePatch(stderr, pid, target, lt, liveApply)
		}
	}
	if liveOK && pid > 0 {
		recordLivePatched(target, pid)
	}

	if fileErr != nil && !liveOK {
		return fmt.Errorf("%s: %w", target, fileErr)
	}
	return nil
}

// livePatch upgrades the running process. It is advisory: failure is
// reported, and the file patch already guarantees the next start. In the web
// sandbox the process never restarts, so this is the half that matters
// there. A process that already carries the patch counts as patched.
func livePatch(stderr io.Writer, pid int, target string, lt liveTarget, apply func(int, liveTarget, string) error) bool {
	err := apply(pid, lt, target)
	switch {
	case err == nil:
		fmt.Fprintf(stderr, "auto-mode-keep-local: live-patched the running claude at pid %d\n", pid)
		return true
	case errors.Is(err, errAlreadyLive):
		fmt.Fprintf(stderr, "auto-mode-keep-local: pid %d already carries the patch\n", pid)
		return true
	default:
		fmt.Fprintf(stderr, "auto-mode-keep-local: live patch skipped: %v\n", err)
		return false
	}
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
	Size    int64  `json:"size"`
	Mtime   int64  `json:"mtime"`
	Status  string `json:"status"`
	LivePid int64  `json:"live_pid,omitempty"`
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

// cachedEntry returns the state entry for path when the recorded size and
// mtime still match the file. The status is the caller's to interpret: an
// "error:" entry records that the last attempt failed, and must not silence
// the next one.
func cachedEntry(path string) (stateEntry, bool) {
	s := loadState()
	if s == nil {
		return stateEntry{}, false
	}
	st, err := os.Stat(path)
	if err != nil {
		return stateEntry{}, false
	}
	got, ok := s[path]
	return got, ok && got.Size == st.Size() && got.Mtime == st.ModTime().Unix()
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
	// The recorded live pid belongs to the process, not the file.
	prev := s[path]
	live := prev.LivePid
	if prev.Size != st.Size() || prev.Mtime != st.ModTime().Unix() {
		live = 0
	}
	s[path] = stateEntry{Size: st.Size(), Mtime: st.ModTime().Unix(), Status: status, LivePid: live}
	writeState(s)
}

// recordLivePatched notes that the process at pid carries the patch, so
// later sessions of that same process skip the live step.
func recordLivePatched(path string, pid int) {
	s := loadState()
	if s == nil {
		s = stateFile{}
	}
	ent := s[path]
	if ent.LivePid == int64(pid) {
		return
	}
	ent.LivePid = int64(pid)
	s[path] = ent
	writeState(s)
}

func writeState(s stateFile) {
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
