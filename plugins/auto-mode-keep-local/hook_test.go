package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestRunHookIgnoresOtherEvents(t *testing.T) {
	err := runHook(strings.NewReader(`{"hook_event_name":"PreToolUse"}`), io.Discard)
	require.NoError(t, err)
}

func TestRunHookNeverOptOut(t *testing.T) {
	t.Setenv("AUTO_MODE_KEEP_LOCAL", "never")
	err := runHook(strings.NewReader(`{"hook_event_name":"SessionStart"}`), io.Discard)
	require.NoError(t, err)
}

func TestRunHookPatchesEnvOverrideTarget(t *testing.T) {
	t.Setenv("AUTO_MODE_KEEP_LOCAL", "")
	file, _ := buildAOT(t, []string{"deny_all", "keep_local"}, "")
	path := writeTmp(t, file)
	t.Setenv("CLAUDE_CLI_PATH", path)
	t.Setenv("AUTO_MODE_KEEP_LOCAL_STATE", filepath.Join(t.TempDir(), "state.json"))
	var stderr strings.Builder
	require.NoError(t, runHook(strings.NewReader(`{"hook_event_name":"SessionStart"}`), &stderr))
	status, _, err := inspect(path)
	require.NoError(t, err)
	require.Equal(t, "patched", status)
	require.Contains(t, stderr.String(), "patched "+path)

	// Second invocation: the state cache short-circuits the rescan.
	var again strings.Builder
	require.NoError(t, runHook(strings.NewReader(`{"hook_event_name":"SessionStart"}`), &again))
	require.NotContains(t, again.String(), "patched "+path)
}

func TestIsClaudeExe(t *testing.T) {
	require.True(t, isClaudeExe("/home/user/.local/share/claude/versions/2.1.339"))
	require.True(t, isClaudeExe("/usr/local/bin/claude"))
	require.False(t, isClaudeExe("/usr/local/bin/bash"))
}

func TestWalkParentChainFindsNothingHere(t *testing.T) {
	// The test binary's ancestors are the Go toolchain, not claude, on either
	// platform. Walking must terminate cleanly rather than error.
	if runtime.GOOS == "linux" {
		_, _, ok := findRunningCLI_linux()
		require.False(t, ok)
	}
	_, _, ok := findRunningCLI_ps(os.Getpid(), psLookup)
	require.False(t, ok)
}

func TestWalkLinuxBranches(t *testing.T) {
	links := map[int]string{100: "/bin/bash", 99: "/x/claude/versions/1"}
	statuses := map[int]string{100: "Name: bash\nPPid:\t99\n", 99: "PPid:\t1\n"}
	readLink := func(pid int) (string, error) {
		if s, ok := links[pid]; ok {
			return s, nil
		}
		return "", os.ErrNotExist
	}
	readStatus := func(pid int) ([]byte, error) {
		if s, ok := statuses[pid]; ok {
			return []byte(s), nil
		}
		return nil, os.ErrNotExist
	}
	path, pid, ok := walkLinux(100, readLink, readStatus)
	require.True(t, ok)
	require.Equal(t, "/x/claude/versions/1", path)
	require.Equal(t, 99, pid)

	// readStatus failure aborts.
	_, _, ok = walkLinux(12345, func(int) (string, error) { return "", os.ErrNotExist }, readStatus)
	require.False(t, ok)

	// A status with no PPid line aborts.
	badStatus := func(int) ([]byte, error) { return []byte("Name: x\n"), nil }
	_, _, ok = walkLinux(7, func(int) (string, error) { return "", os.ErrNotExist }, badStatus)
	require.False(t, ok)

	// A status whose PPid equals the pid (self-parent) aborts.
	self := func(int) ([]byte, error) { return []byte("PPid:\t7\n"), nil }
	_, _, ok = walkLinux(7, func(int) (string, error) { return "", os.ErrNotExist }, self)
	require.False(t, ok)

	// Malformed PPid value aborts.
	junk := func(int) ([]byte, error) { return []byte("PPid:\tzz\n"), nil }
	_, _, ok = walkLinux(7, func(int) (string, error) { return "", os.ErrNotExist }, junk)
	require.False(t, ok)
}

func TestRunHookTargetWithoutAnchorsLoud(t *testing.T) {
	file := bytes.Repeat([]byte("q"), 16<<20)
	path := writeTmp(t, file)
	t.Setenv("AUTO_MODE_KEEP_LOCAL", "")
	t.Setenv("CLAUDE_CLI_PATH", path)
	state := filepath.Join(t.TempDir(), "state.json")
	t.Setenv("AUTO_MODE_KEEP_LOCAL_STATE", state)
	err := runHook(strings.NewReader(`{"hook_event_name":"SessionStart"}`), io.Discard)
	require.ErrorContains(t, err, "layout changed")
	b, rerr := os.ReadFile(state)
	require.NoError(t, rerr)
	require.Contains(t, string(b), "error:")
}

func TestStateCorruptFileIgnored(t *testing.T) {
	dir := t.TempDir()
	state := filepath.Join(dir, "state.json")
	require.NoError(t, os.WriteFile(state, []byte("not json"), 0o644))
	t.Setenv("AUTO_MODE_KEEP_LOCAL_STATE", state)
	_, ok := cachedEntry(state)
	require.False(t, ok)
}

func TestLivePatchBranches(t *testing.T) {
	var out strings.Builder
	require.True(t, livePatch(&out, 12, "/x", liveJS{}, func(int, liveTarget, string) error { return nil }))
	require.Contains(t, out.String(), "live-patched")

	out.Reset()
	require.True(t, livePatch(&out, 12, "/x", liveJS{}, func(int, liveTarget, string) error { return errAlreadyLive }))
	require.Contains(t, out.String(), "already carries the patch")

	out.Reset()
	require.False(t, livePatch(&out, 12, "/x", liveJS{}, func(int, liveTarget, string) error { return errors.New("nope") }))
	require.Contains(t, out.String(), "live patch skipped: nope")
}

func TestLiveTargetFor(t *testing.T) {
	lt, ok := liveTargetFor("/x", &aotAction{})
	require.True(t, ok)
	a, isAOT := lt.(*liveAOT)
	require.True(t, isAOT)
	require.Equal(t, "/x", a.path)
	lt, ok = liveTargetFor("/x", &jsAction{})
	require.True(t, ok)
	_, isJS := lt.(liveJS)
	require.True(t, isJS)
	_, ok = liveTargetFor("/x", struct{ applier }{})
	require.False(t, ok)
	// A missing file cannot be rebuilt.
	_, ok = liveTargetFor(filepath.Join(t.TempDir(), "missing"), nil)
	require.False(t, ok)
}

// TestPatchSessionGatesLive covers when the live step is skipped: a non-Linux
// host has no /proc, and the CLAUDE_CLI_PATH override names no process.
func TestPatchSessionGatesLive(t *testing.T) {
	file, _ := buildAOT(t, []string{"deny_all", "keep_local"}, "")
	path := writeTmp(t, file)
	t.Setenv("AUTO_MODE_KEEP_LOCAL_STATE", filepath.Join(t.TempDir(), "state.json"))

	var calls int
	liveApply := func(int, liveTarget, string) error { calls++; return nil }

	var out strings.Builder
	require.NoError(t, patchSession(&out, path, 12, "darwin", liveApply))
	require.Zero(t, calls)
	require.Contains(t, out.String(), "patched "+path)

	out.Reset()
	require.NoError(t, patchSession(&out, path, 0, "linux", liveApply))
	require.Zero(t, calls)
}

// TestPatchSessionReadonlyTarget is the web sandbox case: the binary's
// filesystem is read-only, so the staged file write fails. However, the live
// step still runs and its success makes the session a success.
func TestPatchSessionReadonlyTarget(t *testing.T) {
	file, _ := buildAOT(t, []string{"deny_all", "keep_local"}, "")
	path := writeTmp(t, file)
	dir := filepath.Dir(path)
	require.NoError(t, os.Chmod(dir, 0o555))
	t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
	state := filepath.Join(t.TempDir(), "state.json")
	t.Setenv("AUTO_MODE_KEEP_LOCAL_STATE", state)

	var seen []liveTarget
	liveApply := func(_ int, lt liveTarget, _ string) error {
		seen = append(seen, lt)
		return nil
	}

	var out strings.Builder
	require.NoError(t, patchSession(&out, path, 42, "linux", liveApply))
	require.Len(t, seen, 1)
	_, isAOT := seen[0].(*liveAOT)
	require.True(t, isAOT)
	require.Contains(t, out.String(), "file patch failed")
	require.Contains(t, out.String(), "live-patched")

	// The state records the file error and the live pid together.
	b, err := os.ReadFile(state)
	require.NoError(t, err)
	var s map[string]struct {
		Status  string `json:"status"`
		LivePid int64  `json:"live_pid"`
	}
	require.NoError(t, json.Unmarshal(b, &s))
	require.Contains(t, s[path].Status, "error:")
	require.Equal(t, int64(42), s[path].LivePid)

	// A second session of the same process skips the live step.
	var again strings.Builder
	seen = nil
	require.NoError(t, patchSession(&again, path, 42, "linux", liveApply))
	require.Empty(t, seen)
	require.NotContains(t, again.String(), "live-patched")

	// A restarted process is live-patched again.
	var restarted strings.Builder
	require.NoError(t, patchSession(&restarted, path, 43, "linux", liveApply))
	require.Len(t, seen, 1)
	require.Contains(t, restarted.String(), "live-patched")
}

// TestPatchSessionReadonlyTargetLiveFails covers both halves failing: the
// session reports the file error.
func TestPatchSessionReadonlyTargetLiveFails(t *testing.T) {
	file, _ := buildAOT(t, []string{"deny_all", "keep_local"}, "")
	path := writeTmp(t, file)
	dir := filepath.Dir(path)
	require.NoError(t, os.Chmod(dir, 0o555))
	t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
	t.Setenv("AUTO_MODE_KEEP_LOCAL_STATE", filepath.Join(t.TempDir(), "state.json"))

	var out strings.Builder
	err := patchSession(&out, path, 42, "linux", func(int, liveTarget, string) error { return errors.New("no proc") })
	require.Error(t, err)
	require.Contains(t, out.String(), "file patch failed")
	require.Contains(t, out.String(), "live patch skipped: no proc")
}

// TestPatchSessionErrorStateRetries: an "error:" state entry records a
// failed attempt and must not silence the next one.
func TestPatchSessionErrorStateRetries(t *testing.T) {
	file, _ := buildAOT(t, []string{"deny_all", "keep_local"}, "")
	path := writeTmp(t, file)
	st, err := os.Stat(path)
	require.NoError(t, err)
	state := filepath.Join(t.TempDir(), "state.json")
	entry, err := json.Marshal(map[string]any{path: map[string]any{
		"size":   st.Size(),
		"mtime":  st.ModTime().Unix(),
		"status": "error: boom",
	}})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(state, entry, 0o644))
	t.Setenv("AUTO_MODE_KEEP_LOCAL_STATE", state)

	var out strings.Builder
	require.NoError(t, patchSession(&out, path, 0, "darwin", func(int, liveTarget, string) error { return nil }))
	status, _, err := inspect(path)
	require.NoError(t, err)
	require.Equal(t, "patched", status)
	require.Contains(t, out.String(), "patched "+path)
}
