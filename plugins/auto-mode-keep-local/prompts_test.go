package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// promptHookEnv makes the test binary act as the SessionStart hook of the claude that TestPublishedCLISendsFixedPrompts starts.
const promptHookEnv = "AKL_TEST_PROMPT_HOOK"

func TestMain(m *testing.M) {
	if os.Getenv(promptHookEnv) != "" {
		path, pid, ok := findRunningCLI_linux()
		if !ok {
			fmt.Fprintln(os.Stderr, "no claude above the hook")
			os.Exit(1)
		}
		// A runner that is not root lets only an ancestor write the memory of claude, so the test process does the rewrite.
		resp, err := http.PostForm(os.Getenv(promptHookEnv), url.Values{"path": {path}, "pid": {strconv.Itoa(pid)}})
		if err != nil || resp.StatusCode != http.StatusOK {
			fmt.Fprintln(os.Stderr, "rewrite failed:", err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func allFragments() []string {
	var out []string
	for _, p := range promptPassages {
		for _, f := range p.fragments {
			out = append(out, f.want)
		}
	}
	return out
}

func TestPromptReplacementsFit(t *testing.T) {
	for _, p := range promptPassages {
		for _, f := range p.fragments {
			require.Len(t, f.padded(), len(f.want), "%s: %q", p.name, f.give)
			require.Equal(t, strings.HasPrefix(f.want, " "), strings.IndexAny(f.give, " ,") == 0, "%q joins a tool name", f.give)
		}
	}
}

func TestPromptAccountGate(t *testing.T) {
	for _, other := range []string{"", "someone@example.com"} {
		require.False(t, promptAccountMatches(other))
		t.Setenv(promptAccountEnv, other)
		// A pid that does not exist proves that the gate stops before the process.
		var stderr strings.Builder
		require.NoError(t, fixPrompts(&stderr, "/claude", 1<<30))
		require.Empty(t, stderr.String())
	}
}

func TestRewritePromptsInMemory(t *testing.T) {
	file, _ := buildAOT(t, []string{"deny_all", "keep_local"}, strings.Join(allFragments(), "\x00"))
	path := writeTmp(t, file)
	lay, err := findAOT(openTmp(t, path), int64(len(file)))
	require.NoError(t, err)
	const base = int64(0x500000000)
	ranges := mapWholeFile(path, int64(len(file)), base)
	mem := &fakeMem{base: base, b: append([]byte{}, file...)}

	n, err := rewritePrompts(mem, ranges, path, lay)
	require.NoError(t, err)
	require.Equal(t, len(allFragments()), n)
	for _, p := range promptPassages {
		for _, f := range p.fragments {
			require.NotContains(t, string(mem.b), f.want)
			require.Contains(t, string(mem.b), f.padded())
		}
	}
	require.Equal(t, file, mustReadFile(t, path), "the file on disk must not change")

	n, err = rewritePrompts(mem, ranges, path, lay)
	require.NoError(t, err)
	require.Zero(t, n)
}

func TestResolvePromptsPartialPassageLoud(t *testing.T) {
	frags := allFragments()
	sites, err := resolvePrompts([]byte(strings.Join(frags[1:], "\x00")))
	require.ErrorContains(t, err, "text changed")
	require.Len(t, sites, len(frags)-len(promptPassages[0].fragments), "the whole passages still resolve")

	_, err = resolvePrompts([]byte(frags[0] + "\x00" + strings.Join(frags, "\x00")))
	require.ErrorContains(t, err, "appears 2 times")

	sites, err = resolvePrompts([]byte("a release without the instructions"))
	require.NoError(t, err)
	require.Empty(t, sites)
}

// shellFirstTells are words of the shell-first instructions.
var shellFirstTells = []string{"heredocs, or short scripts", "files with cat, head", "batch edits via"}

// requirePromptsResolve checks one published pool.
func requirePromptsResolve(t *testing.T, pool []byte) {
	t.Helper()
	sites, err := resolvePrompts(pool)
	require.NoError(t, err)
	fixed := append([]byte{}, pool...)
	for _, s := range sites {
		copy(fixed[s.fileOff:], s.give)
	}
	for _, tell := range shellFirstTells {
		_, n := poolOccurrence(fixed, tell)
		require.Zero(t, n, "%q survives the prompt fix", tell)
	}
	t.Logf("  %d prompt fragments", len(sites))
}

// TestPublishedCLISendsFixedPrompts starts a real claude with the fix as its
// SessionStart hook and reads the prompt it sends to the API.
func TestPublishedCLISendsFixedPrompts(t *testing.T) {
	if testing.Short() || runtime.GOOS != "linux" || runtime.GOARCH != "amd64" {
		t.Skip("starts a published linux-x64 claude")
	}
	path := extractBinary(t, "@anthropic-ai/claude-code-linux-x64", "2.1.358")
	self, err := os.Executable()
	require.NoError(t, err)

	send := func(t *testing.T, variant string, hook bool) string {
		var mu sync.Mutex
		var bodies, hookLog strings.Builder
		api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/rewrite" {
				mu.Lock()
				defer mu.Unlock()
				pid, err := strconv.Atoi(r.FormValue("pid"))
				if err == nil {
					err = rewriteRunning(&hookLog, r.FormValue("path"), pid)
				}
				if err != nil {
					fmt.Fprintln(&hookLog, err)
					w.WriteHeader(http.StatusInternalServerError)
				}
				return
			}
			body, _ := io.ReadAll(r.Body)
			mu.Lock()
			bodies.Write(body)
			mu.Unlock()
			w.Header().Set("content-type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			io.WriteString(w, `{"type":"error","error":{"type":"invalid_request_error","message":"captured"}}`)
		}))
		defer api.Close()
		home := t.TempDir()
		settings := map[string]any{}
		if hook {
			settings["hooks"] = map[string]any{"SessionStart": []any{map[string]any{"hooks": []any{
				map[string]any{"type": "command", "command": promptHookEnv + "=" + api.URL + "/rewrite " + self},
			}}}}
		}
		b, err := json.Marshal(settings)
		require.NoError(t, err)
		settingsPath := filepath.Join(home, "settings.json")
		require.NoError(t, os.WriteFile(settingsPath, b, 0o600))
		cmd := exec.CommandContext(t.Context(), path, "-p", "hi", "--permission-mode", "auto",
			"--model", "claude-opus-4-6", "--settings", settingsPath, "--setting-sources", "user", "--no-session-persistence")
		cmd.Dir = home
		cmd.WaitDelay = 5 * time.Second
		cmd.Env = []string{
			"HOME=" + home, "PATH=" + os.Getenv("PATH"),
			"ANTHROPIC_BASE_URL=" + api.URL, "ANTHROPIC_API_KEY=test",
			"CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1", "DISABLE_AUTOUPDATER=1",
			"CLAUDE_CODE_THRIFTY_SONIC=1", "CLAUDE_CODE_COZY_TEAPOT=" + variant}
		out, _ := cmd.CombinedOutput()
		t.Logf("claude: %s", out)
		mu.Lock()
		defer mu.Unlock()
		t.Logf("hook: %s", hookLog.String())
		if hook {
			require.Contains(t, hookLog.String(), "rewrote", "the SessionStart hook did not rewrite the process")
		}
		return bodies.String()
	}
	for i, variant := range []string{"strict", "relaxed"} {
		t.Run(variant, func(t *testing.T) {
			stock, got := send(t, variant, false), send(t, variant, true)
			for _, f := range promptPassages[i].fragments {
				require.Contains(t, stock, f.want, "claude no longer sends the instruction")
				require.NotContains(t, got, f.want)
				require.Contains(t, got, f.give)
			}
			_, rest, _ := strings.Cut(got, promptPassages[i].fragments[0].give)
			t.Logf("sent: %s%.560s", promptPassages[i].fragments[0].give, rest)
		})
	}
}
