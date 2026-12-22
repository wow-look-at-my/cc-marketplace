package main

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

const transcriptLine = `{"version":"2.1.354","message":{"content":[{"type":"text","text":"about toolu_1"},{"type":"tool_use","id":"toolu_1","name":"Bash","input":{"command":"ls a 2>/dev/null"}}]}}`

// deny feeds one PermissionDenied event through the hook entry and returns the log.
func deny(t *testing.T, transcript, command string) string {
	t.Helper()
	t.Setenv("AUTO_MODE_KEEP_LOCAL", "")
	dir := t.TempDir()
	log := filepath.Join(dir, "cache", "denials.jsonl")
	t.Setenv("AUTO_MODE_KEEP_LOCAL_DENIALS", log)
	t.Setenv("AUTO_MODE_KEEP_LOCAL_STATE", filepath.Join(dir, "state.json"))
	path := filepath.Join(dir, "transcript.jsonl")
	require.NoError(t, os.WriteFile(path, []byte(transcript), 0o600))
	payload, err := json.Marshal(map[string]any{
		"hook_event_name": "PermissionDenied",
		"session_id":      "s1",
		"transcript_path": path,
		"cwd":             "/repo",
		"permission_mode": "auto",
		"tool_name":       "Bash",
		"tool_input":      map[string]any{"command": command},
		"tool_use_id":     "toolu_1",
		"reason":          "[Undermining Oversight]",
	})
	require.NoError(t, err)
	require.NoError(t, runHook(strings.NewReader(string(payload)), io.Discard))
	return log
}

func readDenial(t *testing.T, log string) denial {
	t.Helper()
	b, err := os.ReadFile(log)
	require.NoError(t, err)
	var d denial
	require.NoError(t, json.Unmarshal(b, &d))
	return d
}

func TestADenialIsRecordedWithItsReason(t *testing.T) {
	d := readDenial(t, deny(t, transcriptLine+"\n", "ls a 2>/dev/null"))
	require.Equal(t, "[Undermining Oversight]", d.Reason)
	require.Equal(t, "Bash", d.Tool)
	require.Equal(t, "s1", d.SessionID)
	require.Equal(t, "2.1.354", d.Version)
	require.JSONEq(t, `{"command":"ls a 2>/dev/null"}`, string(d.Input))
	require.Nil(t, d.WrittenInput, "nothing rewrote the call")
}

func TestARewrittenCallKeepsWhatTheModelWrote(t *testing.T) {
	log := deny(t, `{"message":{"content":"mentions toolu_1"}}`+"\n"+transcriptLine, "ls a")
	d := readDenial(t, log)
	require.JSONEq(t, `{"command":"ls a"}`, string(d.Input))
	require.JSONEq(t, `{"command":"ls a 2>/dev/null"}`, string(d.WrittenInput))

	var out strings.Builder
	require.NoError(t, run([]string{"denials"}, strings.NewReader(""), &out, io.Discard))
	require.Contains(t, out.String(), "Bash  [Undermining Oversight]")
	require.Contains(t, out.String(), "written: ls a 2>/dev/null\n")
	require.Contains(t, out.String(), "denied:  ls a\n")
}

func TestACallTheTranscriptLacksIsStillRecorded(t *testing.T) {
	d := readDenial(t, deny(t, "", "ls a"))
	require.JSONEq(t, `{"command":"ls a"}`, string(d.Input))
	require.Nil(t, d.WrittenInput)
}

func TestAnUnreadableTranscriptIsReportedAndTheDenialKept(t *testing.T) {
	log := filepath.Join(t.TempDir(), "denials.jsonl")
	t.Setenv("AUTO_MODE_KEEP_LOCAL_DENIALS", log)
	err := runHook(strings.NewReader(`{"hook_event_name":"PermissionDenied","transcript_path":"/nonexistent/t","tool_use_id":"x","tool_name":"Read","tool_input":{},"reason":"r"}`), io.Discard)
	require.ErrorContains(t, err, "transcript")
	require.Equal(t, "r", readDenial(t, log).Reason)
}

func TestOnlyTheOwnerReadsTheLog(t *testing.T) {
	st, err := os.Stat(deny(t, "", "ls a"))
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o600), st.Mode().Perm())
}

func TestDenialsWithNoLogSaysSo(t *testing.T) {
	t.Setenv("AUTO_MODE_KEEP_LOCAL_DENIALS", filepath.Join(t.TempDir(), "none.jsonl"))
	var out strings.Builder
	require.NoError(t, run([]string{"denials"}, strings.NewReader(""), &out, io.Discard))
	require.Contains(t, out.String(), "no denials recorded")
}
