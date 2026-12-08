package main

import (
	"bytes"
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
	require.False(t, cachedPatched(state))
}

func TestLivePatchBranches(t *testing.T) {
	var out strings.Builder
	var seen []liveTarget
	apply := func(_ int, lt liveTarget, _ string) error {
		seen = append(seen, lt)
		return nil
	}

	livePatch(&out, 0, "/x", &aotAction{}, "linux", apply)         // no pid
	livePatch(&out, 12, "/x", &aotAction{}, "darwin", apply)       // no /proc
	livePatch(&out, 12, "/x", struct{ applier }{}, "linux", apply) // no live counterpart
	require.Empty(t, seen)
	require.Empty(t, out.String())

	livePatch(&out, 12, "/x", &aotAction{}, "linux", apply)
	livePatch(&out, 12, "/y", &jsAction{}, "linux", apply)
	require.Len(t, seen, 2)
	_, isAOT := seen[0].(*liveAOT)
	_, isJS := seen[1].(liveJS)
	require.True(t, isAOT)
	require.True(t, isJS)
	require.Contains(t, out.String(), "live-patched")

	out.Reset()
	livePatch(&out, 12, "/x", &aotAction{}, "linux", func(int, liveTarget, string) error { return errors.New("nope") })
	require.Contains(t, out.String(), "live patch skipped: nope")
}

func TestLiveTargetFor(t *testing.T) {
	lt, ok := liveTargetFor(&aotAction{}, "/x")
	require.True(t, ok)
	a, isAOT := lt.(*liveAOT)
	require.True(t, isAOT)
	require.Equal(t, "/x", a.path)
	lt, ok = liveTargetFor(&jsAction{}, "/x")
	require.True(t, ok)
	_, isJS := lt.(liveJS)
	require.True(t, isJS)
	_, ok = liveTargetFor(struct{ applier }{}, "/x")
	require.False(t, ok)
}
