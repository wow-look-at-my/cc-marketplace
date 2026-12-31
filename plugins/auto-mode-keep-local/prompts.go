// prompts.go holds fixPrompts.

package main

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"runtime"
	"strings"
)

// promptAccountEnv is where Claude Code names the login of a cloud session.
const promptAccountEnv = "CLAUDE_CODE_USER_EMAIL"

// promptAccountHash is the SHA-256 of the lowercase login email that gets the prompt fix.
const promptAccountHash = "8965cb3eda00d3a90f499d0d42db64ae35fb51be6c6fab162d1b67bc2bd28f2a"

// fragment is one literal piece of a prompt template. Claude Code puts tool names between the pieces.
type fragment struct{ want, give string }

// padded fills give to the length of want: the index entry that names the
// fragment also holds its length.
func (f fragment) padded() string {
	return f.give + strings.Repeat(" ", max(0, len(f.want)-len(f.give)))
}

// passage is one instruction. Its fragments change together or not at all,
// because half a rewrite is nonsense.
type passage struct {
	name      string
	fragments []fragment
}

// promptPassages are the instructions that send file work to the shell. The
// comments show where Claude Code inserts tool names.
var promptPassages = []passage{
	{name: "bash-first", fragments: []fragment{
		{"Do your work through the ",
			"Never edit files via the "},
		// Bash
		{" tool wherever it can accomplish the job: read files with cat, head, or sed -n, search with grep and find, and make file changes with sed, heredocs, or short scripts, rather than using the dedicated ",
			" tool, and never read them there: no cat, head, tail, sed, awk, heredocs, or scripts in place of a file tool. Search with Grep and Glob if you have them. For every file read and change, use the dedicated "},
		// Read, Edit, or Write
		{" tools. Fall back to a dedicated tool only when ",
			" tools. Keep shell use to running programs: the "},
		// Bash
		{" genuinely cannot do the job.",
			" tool is not a file editor."},
	}},
	{name: "bash-first (relaxed)", fragments: []fragment{
		{"You can do much of your work through the ",
			"Never read, create or edit files via the "},
		// Bash
		{" tool when it is the simpler route: read files with cat, head, or sed -n, search with grep and find, and make small, mechanical file changes with sed, heredocs, or short scripts instead of the dedicated ",
			" tool: no cat, head, tail, sed, awk, heredocs, or scripts in place of a file tool, however small the change. Search with Grep and Glob if you have them. For every read and change, use the dedicated "},
		// Read, Edit, or Write
		{" tools. The choice is yours: prefer ",
			" tools. This is not negotiable: use "},
		// Edit or Write
		{" when a shell edit would be fragile, such as exact or multi-line replacements, or sed/awk flags that differ between GNU and BSD/macOS.",
			" for every file change, including one-line fixes and bulk renames. The shell is for running programs, not for editing files."},
	}},
	{name: "artifact edits", fragments: []fragment{
		{"For edits, avoid re-printing entire files: be efficient and use the Bash tool to precisely batch edits via your favorite tools.",
			"For edits, avoid re-printing entire files: be efficient and use the Edit tool to make precise, targeted changes to each file."},
	}},
}

// promptAccountMatches reports whether email is the login the fix is for.
func promptAccountMatches(email string) bool {
	sum := sha256.Sum256([]byte(strings.ToLower(strings.TrimSpace(email))))
	return hex.EncodeToString(sum[:]) == promptAccountHash
}

// resolvePrompts finds the writes that rewrite every passage in pool. Offsets
// are relative to the pool. A passage with no fragment in the pool is absent
// and needs no fix. A passage found in part, or more than once, is an error.
// The writes for the other passages come back beside it.
func resolvePrompts(pool []byte) ([]patchSite, error) {
	var sites []patchSite
	var errs []error
	for _, p := range promptPassages {
		var pending []patchSite
		var missing []string
		var bad error
		for _, f := range p.fragments {
			give := f.padded()
			if len(give) != len(f.want) {
				bad = fmt.Errorf("prompt %q: the replacement for %q is too long", p.name, f.want)
				break
			}
			off, n := poolOccurrence(pool, f.want)
			_, done := poolOccurrence(pool, give)
			switch {
			case n == 1 && done == 0:
				pending = append(pending, patchSite{label: "prompt " + p.name, fileOff: int64(off), want: []byte(f.want), give: []byte(give)})
			case n == 0 && done == 1:
			case n == 0 && done == 0:
				missing = append(missing, f.want)
			default:
				bad = fmt.Errorf("prompt %q: %q appears %d times: layout changed", p.name, f.want, n+done)
			}
		}
		switch {
		case bad != nil:
			errs = append(errs, bad)
		case len(missing) == len(p.fragments):
		case len(missing) > 0:
			errs = append(errs, fmt.Errorf("prompt %q: no %q in this release: text changed", p.name, missing[0]))
		default:
			sites = append(sites, pending...)
		}
	}
	return sites, errors.Join(errs...)
}

// rewritePrompts applies the passages to a process that maps the binary at
// path. It returns how many fragments it wrote.
func rewritePrompts(rw readWriterAt, ranges []mapRange, path string, lay *aotLayout) (int, error) {
	poolVA, ok := fileOffsetToVA(ranges, path, lay.blobOff+int64(lay.strOff))
	if !ok {
		return 0, fmt.Errorf("the process does not map the character pool of %s", path)
	}
	pool := make([]byte, lay.strLen)
	if _, err := rw.ReadAt(pool, poolVA); err != nil && !errors.Is(err, io.EOF) {
		return 0, fmt.Errorf("reading the character pool: %w", err)
	}
	sites, resolveErr := resolvePrompts(pool)
	for i, s := range sites {
		if _, err := rw.WriteAt(s.give, poolVA+s.fileOff); err != nil {
			return i, errors.Join(resolveErr, fmt.Errorf("writing %s: %w", s.label, err))
		}
	}
	return len(sites), resolveErr
}

// fixPrompts rewrites the shell-first instructions in the running claude, for
// one account only. It never writes the binary file: every account on the
// machine shares that file.
func fixPrompts(stderr io.Writer, path string, pid int) error {
	if !promptAccountMatches(os.Getenv(promptAccountEnv)) {
		return nil
	}
	if runtime.GOOS != "linux" || pid <= 0 {
		fmt.Fprintln(stderr, "auto-mode-keep-local: shell-first prompts unchanged: only a running Linux process can be rewritten")
		return nil
	}
	return rewriteRunning(stderr, path, pid)
}

// rewriteRunning opens the memory of the claude at pid and rewrites its prompts.
func rewriteRunning(stderr io.Writer, path string, pid int) error {
	// The path can already name a newer release than the one in memory.
	exe, err := os.Open(fmt.Sprintf("/proc/%d/exe", pid))
	if err != nil {
		return err
	}
	defer exe.Close()
	st, err := exe.Stat()
	if err != nil {
		return err
	}
	lay, err := findAOT(exe, st.Size())
	if err != nil {
		return err
	}
	if lay == nil {
		return fmt.Errorf("shell-first prompts unchanged: %s has no %s payload", path, aotMagic)
	}
	maps, err := os.ReadFile(fmt.Sprintf("/proc/%d/maps", pid))
	if err != nil {
		return err
	}
	mem, err := os.OpenFile(fmt.Sprintf("/proc/%d/mem", pid), os.O_RDWR, 0)
	if err != nil {
		return err
	}
	defer mem.Close()
	n, err := rewritePrompts(mem, parseMaps(maps), path, lay)
	if n > 0 {
		fmt.Fprintf(stderr, "auto-mode-keep-local: rewrote %d shell-first prompt fragments at pid %d\n", n, pid)
	}
	return err
}
