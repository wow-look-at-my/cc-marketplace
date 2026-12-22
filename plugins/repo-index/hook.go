// repo-index suggests repositories that look relevant to a prompt. It injects
// the link and the repository's own description, a single time per session,
// from an index built out of the GitHub API.
package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
)

type hookInput struct {
	HookEventName string `json:"hook_event_name"`
	SessionID     string `json:"session_id"`
	Prompt        string `json:"prompt"`
	Cwd           string `json:"cwd"`
	ToolName      string `json:"tool_name"`
	ToolInput     struct {
		FilePath string `json:"file_path"`
		Content  string `json:"content"`
	} `json:"tool_input"`
}

type hookOutput struct {
	HookSpecificOutput *hookSpecificOutput `json:"hookSpecificOutput,omitempty"`
}

type hookSpecificOutput struct {
	HookEventName     string `json:"hookEventName"`
	AdditionalContext string `json:"additionalContext"`
}

// env carries the parts of the machine this program reads, so a test can
// supply its own home and temp directory.
type env struct {
	home    string
	stateIn string
	stdout  io.Writer
	stderr  io.Writer
	now     time.Time
}

func main() {
	e := env{
		home:    os.Getenv("HOME"),
		stateIn: os.TempDir(),
		stdout:  os.Stdout,
		stderr:  os.Stderr,
		now:     time.Now(),
	}
	if len(os.Args) > 1 && os.Args[1] == "--refresh" {
		cwd, _ := os.Getwd()
		if err := refresh(e, cwd, e.now); err != nil {
			fmt.Fprintf(e.stderr, "repo-index: refresh failed: %v\n", err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(run(os.Stdin, e))
}

// run returns the process exit code.
func run(r io.Reader, e env) int {
	data, err := io.ReadAll(r)
	if err != nil {
		fmt.Fprintf(e.stderr, "repo-index: cannot read hook input: %v\n", err)
		return 1
	}
	var in hookInput
	if err := json.Unmarshal(data, &in); err != nil {
		fmt.Fprintf(e.stderr, "repo-index: hook input is not valid JSON: %v\n", err)
		return 1
	}
	if in.HookEventName == "PreToolUse" {
		return e.suggestSiblings(in)
	}
	if in.HookEventName != "UserPromptSubmit" || strings.TrimSpace(in.Prompt) == "" {
		fmt.Fprint(e.stdout, "{}\n")
		return 0
	}

	repos := e.serveIndex(in.Cwd)
	if len(repos) == 0 {
		fmt.Fprint(e.stdout, "{}\n")
		return 0
	}

	hits := match(in.Prompt, repos)
	if len(hits) == 0 {
		fmt.Fprint(e.stdout, "{}\n")
		return 0
	}

	dedupe := in.SessionID != ""
	if !dedupe {
		fmt.Fprintln(e.stderr, "repo-index: hook input carries no session_id, so this prompt's suggestions are not deduplicated")
	}

	seen := map[string]bool{}
	if dedupe {
		seen = readState(e.stateIn, in.SessionID)
	}
	fresh := make([]Hit, 0, len(hits))
	for _, h := range hits {
		if !seen[h.Repo.Name] {
			fresh = append(fresh, h)
		}
	}
	if len(fresh) == 0 {
		fmt.Fprint(e.stdout, "{}\n")
		return 0
	}

	if len(fresh) > maxSuggestions {
		dropped := make([]string, 0, len(fresh)-maxSuggestions)
		for _, h := range fresh[maxSuggestions:] {
			dropped = append(dropped, h.Repo.Name)
		}
		fmt.Fprintf(e.stderr, "repo-index: %d repo(s) matched beyond the cap of %d and were not suggested: %s\n",
			len(dropped), maxSuggestions, strings.Join(dropped, ", "))
		fresh = fresh[:maxSuggestions]
	}

	if dedupe {
		for _, h := range fresh {
			seen[h.Repo.Name] = true
		}
		if err := writeState(e.stateIn, in.SessionID, seen); err != nil {
			fmt.Fprintf(e.stderr, "repo-index: %v -- these suggestions can repeat later in the session\n", err)
		}
	}

	out := hookOutput{HookSpecificOutput: &hookSpecificOutput{
		HookEventName:     "UserPromptSubmit",
		AdditionalContext: render(fresh),
	}}
	encoded, err := json.Marshal(out)
	if err != nil {
		fmt.Fprintf(e.stderr, "repo-index: cannot encode output: %v\n", err)
		return 1
	}
	fmt.Fprintf(e.stdout, "%s\n", encoded)
	return 0
}

// suggestSiblings names the files that a new file resembles, each at most once
// per session. It never decides about the write.
func (e env) suggestSiblings(in hookInput) int {
	quiet := func() int {
		fmt.Fprint(e.stdout, "{}\n")
		return 0
	}
	path := in.ToolInput.FilePath
	if in.ToolName != "Write" || path == "" || !isNewFile(path) {
		return quiet()
	}
	found, err := survey(path, in.ToolInput.Content, time.Now().Add(surveyTime))
	if err != nil {
		fmt.Fprintf(e.stderr, "repo-index: cannot survey the repository of %s: %v\n", path, err)
		return quiet()
	}
	if found.unread > 0 {
		fmt.Fprintf(e.stderr, "repo-index: %d file(s) of %s were not compared with %s\n", found.unread, found.root, path)
	}

	seen := map[string]bool{}
	if in.SessionID != "" {
		seen = readState(e.stateIn, in.SessionID)
	}
	var fresh []Sibling
	for _, s := range found.siblings {
		key := filepath.Join(found.root, s.Path)
		if len(fresh) < maxSiblings && !seen[key] {
			seen[key] = true
			fresh = append(fresh, s)
		}
	}
	if len(fresh) == 0 {
		return quiet()
	}
	if in.SessionID != "" {
		if err := writeState(e.stateIn, in.SessionID, seen); err != nil {
			fmt.Fprintf(e.stderr, "repo-index: %v -- these suggestions can repeat later in the session\n", err)
		}
	}
	encoded, err := json.Marshal(hookOutput{HookSpecificOutput: &hookSpecificOutput{
		HookEventName:     "PreToolUse",
		AdditionalContext: renderSiblings(path, fresh),
	}})
	if err != nil {
		fmt.Fprintf(e.stderr, "repo-index: cannot encode output: %v\n", err)
		return 1
	}
	fmt.Fprintf(e.stdout, "%s\n", encoded)
	return 0
}

// serveIndex returns the cached index and starts a refresh when a single is
// due. A stale index still suggests: a description from last week beats
// silence. An absent a single suggests nothing, and says so.
func (e env) serveIndex(cwd string) []Repo {
	cached := readCache(e.home)
	// A nil client keeps this path off the network entirely.
	owners, err := discoverOwners(e.home, cwd, nil)
	if err != nil {
		fmt.Fprintf(e.stderr, "repo-index: %v\n", err)
		return nil
	}

	fresh, sameOwners := cached.covers(owners, e.now)
	if !fresh && claimRefresh(e.home, e.now) {
		if err := spawnRefresh(e.home, cwd); err != nil {
			fmt.Fprintf(e.stderr, "repo-index: %v\n", err)
		}
	}
	if cached == nil {
		fmt.Fprintf(e.stderr, "repo-index: no index yet, so this prompt gets no suggestions. A refresh runs in the background; its report lands in %s\n", refreshLog(e.home))
		return nil
	}
	if !sameOwners {
		fmt.Fprintf(e.stderr, "repo-index: the index covers %v and this checkout needs %v, so it is being rebuilt; this prompt uses the old one\n", cached.Owners, owners)
	}
	return cached.Repos
}
