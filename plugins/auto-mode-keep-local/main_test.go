package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestRunSubcommands(t *testing.T) {
	var out, errb bytes.Buffer
	require.NoError(t, run([]string{"version"}, &out, &out, &errb))
	require.Contains(t, out.String(), "auto-mode-keep-local")

	out.Reset()
	require.ErrorIs(t, run(nil, &out, &out, &errb), errUsage)

	out.Reset()
	require.ErrorContains(t, run([]string{"nope"}, &out, &out, &errb), "unknown subcommand")

	require.ErrorContains(t, run([]string{"patch"}, &out, &out, &errb), "needs the CLI binary path")
	require.ErrorContains(t, run([]string{"check"}, &out, &out, &errb), "needs the CLI binary path")

	t.Setenv("AUTO_MODE_KEEP_LOCAL", "never")
	out.Reset()
	require.NoError(t, run([]string{"hook"}, strings.NewReader(`{"hook_event_name":"SessionStart"}`), &out, &errb))
}

func TestMainVersionSubcommand(t *testing.T) {
	old := os.Args
	defer func() { os.Args = old }()
	os.Args = []string{"auto-mode-keep-local", "version"}
	main() // prints; must not exit non-zero
}

func TestRunPatchAndRunCheck(t *testing.T) {
	file, _ := buildAOT(t, []string{"deny_all", "keep_local"}, "")
	path := writeTmp(t, file)
	var out bytes.Buffer
	require.NoError(t, runPatch(&out, path))
	require.Contains(t, out.String(), "patched-now")
	out.Reset()
	require.NoError(t, runCheck(&out, path))
	require.Contains(t, out.String(), "patched")
	out.Reset()
	require.Error(t, runCheck(&out, filepath.Join(t.TempDir(), "missing")))
}

func TestInspectTooSmall(t *testing.T) {
	path := writeTmp(t, []byte("tiny"))
	_, _, err := inspect(path)
	require.ErrorContains(t, err, "not a Claude Code CLI binary")
}

func TestPatchFileAlreadyPatchedBranch(t *testing.T) {
	file, _ := buildAOT(t, []string{"deny_all", "keep_local"}, "")
	path := writeTmp(t, file)
	status, act, err := patchFile(path)
	require.NoError(t, err)
	require.Equal(t, "patched-now", status)
	require.Contains(t, act.Describe(), "e8 entry")
	status, act, err = patchFile(path)
	require.NoError(t, err)
	require.Equal(t, "already-patched", status)
	require.Nil(t, act)
}

func TestPatchFileNoAnchorsLoud(t *testing.T) {
	path := writeTmp(t, bytes.Repeat([]byte("z"), 16<<20))
	_, _, err := patchFile(path)
	require.ErrorContains(t, err, "layout changed")
}

func TestPatchFileBlockedStage(t *testing.T) {
	file, _ := buildAOT(t, []string{"deny_all", "keep_local"}, "")
	path := writeTmp(t, file)
	// A directory where the staging copy goes makes the copy fail loudly.
	require.NoError(t, os.Mkdir(path+".akl-stage", 0o755))
	_, _, err := patchFile(path)
	require.Error(t, err)
}

func TestAnalyzeJSKeepCountLoud(t *testing.T) {
	img := []byte(`function yie(){if(r.CLAUDE_CODE_USER_DELEGATED_SESSION_DIRECT_API)return"deny_all";let e=S(g8d,"off");if(e==="off")return unt()?"deny_all":"off";return e==="keep_local"?"keep_local":"deny_all";"keep_local"}`)
	_, err := analyzeJSBytes(img)
	require.Error(t, err)
}

func TestFindAOTTwoBlobsLoud(t *testing.T) {
	file, _ := buildAOT(t, []string{"deny_all", "keep_local"}, "")
	joined := append(append([]byte{}, file...), file...)
	f := openTmp(t, writeTmp(t, joined))
	st, err := f.Stat()
	require.NoError(t, err)
	_, err = findAOT(f, st.Size())
	require.ErrorContains(t, err, "two valid")
}

func TestAnalyzeJSTailNotAtEndLoud(t *testing.T) {
	img := []byte(`function yie(){if(r.CLAUDE_CODE_USER_DELEGATED_SESSION_DIRECT_API)return"deny_all";let e=S(g8d,"off");if(e==="off")return unt()?"deny_all":"off";return e==="keep_local"?"keep_local":"deny_all";junk}`)
	_, err := analyzeJSBytes(img)
	require.ErrorContains(t, err, "bytes follow the tail return")
}

func TestIsMachOHead(t *testing.T) {
	require.True(t, isMachO([]byte{0xcf, 0xfa, 0xed, 0xfe}))
	require.True(t, isMachO([]byte{0xce, 0xfa, 0xed, 0xfe}))
	require.True(t, isMachO([]byte{0xfe, 0xed, 0xfa, 0xcf}))
	require.False(t, isMachO([]byte{0x7f, 'E', 'L', 'F'}))
	require.False(t, isMachO([]byte{0xcf}))
}

func TestWalkPSBranches(t *testing.T) {
	lookup := func(table map[int]string) func(int) ([]byte, error) {
		return func(pid int) ([]byte, error) {
			line, ok := table[pid]
			if !ok {
				return nil, os.ErrNotExist
			}
			return []byte(line), nil
		}
	}
	path, pid, ok := findRunningCLI_ps(100, lookup(map[int]string{
		100: "99 /bin/bash",
		99:  "1 /opt/claude/versions/2.1.339",
	}))
	require.True(t, ok)
	require.Equal(t, "/opt/claude/versions/2.1.339", path)
	require.Equal(t, 99, pid)

	_, _, ok = findRunningCLI_ps(100, lookup(nil))
	require.False(t, ok)

	_, _, ok = findRunningCLI_ps(100, lookup(map[int]string{100: "garbage"}))
	require.False(t, ok)

	_, _, ok = findRunningCLI_ps(100, lookup(map[int]string{100: "100 /bin/bash"}))
	require.False(t, ok)

	_, _, ok = findRunningCLI_ps(100, lookup(map[int]string{100: "x /bin/bash"}))
	require.False(t, ok)
}
