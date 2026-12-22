// denials.go records what auto mode denies, and prints the record.

package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"time"
)

// denial is one line of the log.
type denial struct {
	Time      string `json:"time"`
	SessionID string `json:"session_id"`
	Version   string `json:"version,omitempty"`
	// Patched says whether this process or its binary carries the patch.
	Patched   bool            `json:"patched"`
	Cwd       string          `json:"cwd"`
	Tool      string          `json:"tool"`
	Reason    string          `json:"reason"`
	ToolUseID string          `json:"tool_use_id"`
	Input     json.RawMessage `json:"input"`
	// WrittenInput is the call as the model wrote it.
	WrittenInput json.RawMessage `json:"written_input,omitempty"`
}

type deniedPayload struct {
	SessionID      string          `json:"session_id"`
	TranscriptPath string          `json:"transcript_path"`
	Cwd            string          `json:"cwd"`
	ToolName       string          `json:"tool_name"`
	ToolInput      json.RawMessage `json:"tool_input"`
	ToolUseID      string          `json:"tool_use_id"`
	Reason         string          `json:"reason"`
}

// logDenial appends the denial to the log. It prints no decision, so the
// denial stands.
func logDenial(payload []byte, now time.Time, patched bool) error {
	var p deniedPayload
	if err := json.Unmarshal(payload, &p); err != nil {
		return fmt.Errorf("PermissionDenied payload: %w", err)
	}
	d := denial{
		Time:      now.UTC().Format(time.RFC3339),
		SessionID: p.SessionID,
		Patched:   patched,
		Cwd:       p.Cwd,
		Tool:      p.ToolName,
		Reason:    p.Reason,
		ToolUseID: p.ToolUseID,
		Input:     p.ToolInput,
	}
	written, version, err := writtenCall(p.TranscriptPath, p.ToolUseID)
	d.Version = version
	if written != nil && !sameJSON(written, p.ToolInput) {
		d.WrittenInput = written
	}
	// A transcript that cannot be read costs one field, not the record.
	return errors.Join(appendDenial(d), err)
}

func appendDenial(d denial) error {
	path, err := denialsPath()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	line, err := json.Marshal(d)
	if err != nil {
		return err
	}
	// A denied command can hold a credential, so only the owner reads the log.
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(append(line, '\n'))
	return errors.Join(err, f.Close())
}

func denialsPath() (string, error) {
	if env := os.Getenv("AUTO_MODE_KEEP_LOCAL_DENIALS"); env != "" {
		return env, nil
	}
	dir, err := os.UserCacheDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "auto-mode-keep-local", "denials.jsonl"), nil
}

// writtenCall finds a tool call in the transcript. It returns the input the
// model wrote and the Claude Code version that ran. A transcript that does
// not hold the call gives a nil input.
func writtenCall(path, id string) (json.RawMessage, string, error) {
	if path == "" || id == "" {
		return nil, "", nil
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, "", fmt.Errorf("transcript: %w", err)
	}
	defer func() { _ = f.Close() }()
	r := bufio.NewReader(f)
	for {
		line, readErr := r.ReadBytes('\n')
		if bytes.Contains(line, []byte(id)) {
			if input, version, ok := callInLine(line, id); ok {
				return input, version, nil
			}
		}
		if errors.Is(readErr, io.EOF) {
			return nil, "", nil
		}
		if readErr != nil {
			return nil, "", fmt.Errorf("transcript: %w", readErr)
		}
	}
}

func callInLine(line []byte, id string) (json.RawMessage, string, bool) {
	var entry struct {
		Version string `json:"version"`
		Message struct {
			Content json.RawMessage `json:"content"`
		} `json:"message"`
	}
	if json.Unmarshal(line, &entry) != nil {
		return nil, "", false
	}
	var blocks []struct {
		Type  string          `json:"type"`
		ID    string          `json:"id"`
		Input json.RawMessage `json:"input"`
	}
	// The content of a plain text message is a string, which holds no call.
	if json.Unmarshal(entry.Message.Content, &blocks) != nil {
		return nil, "", false
	}
	for _, b := range blocks {
		if b.Type == "tool_use" && b.ID == id {
			return b.Input, entry.Version, true
		}
	}
	return nil, "", false
}

func sameJSON(a, b json.RawMessage) bool {
	var x, y any
	if json.Unmarshal(a, &x) != nil || json.Unmarshal(b, &y) != nil {
		return bytes.Equal(a, b)
	}
	return reflect.DeepEqual(x, y)
}

// runDenials prints the log, oldest first.
func runDenials(stdout io.Writer) error {
	path, err := denialsPath()
	if err != nil {
		return err
	}
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		fmt.Fprintf(stdout, "no denials recorded in %s\n", path)
		return nil
	}
	if err != nil {
		return err
	}
	for i, line := range bytes.Split(bytes.TrimSpace(b), []byte("\n")) {
		var d denial
		if err := json.Unmarshal(line, &d); err != nil {
			return fmt.Errorf("%s:%d: %w", path, i+1, err)
		}
		printDenial(stdout, d)
	}
	return nil
}

func printDenial(w io.Writer, d denial) {
	fmt.Fprintf(w, "%s  %s  %s\n", d.Time, d.Tool, d.Reason)
	fmt.Fprintf(w, "  session %s  version %s  patched %t  cwd %s\n", d.SessionID, d.Version, d.Patched, d.Cwd)
	if d.WrittenInput != nil {
		fmt.Fprintf(w, "  written: %s\n", shownInput(d.WrittenInput))
	}
	fmt.Fprintf(w, "  denied:  %s\n\n", shownInput(d.Input))
}

// shownInput is the command of a shell call, and the whole input of any other.
func shownInput(input json.RawMessage) string {
	var shell struct {
		Command string `json:"command"`
	}
	if json.Unmarshal(input, &shell) == nil && shell.Command != "" {
		return shell.Command
	}
	return string(input)
}
