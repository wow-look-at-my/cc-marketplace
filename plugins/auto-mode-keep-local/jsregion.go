// jsregion.go holds jsAction.

package main

import (
	"bytes"
	"errors"
	"fmt"
	"regexp"
)

var jsModeFunc = regexp.MustCompile(`function [A-Za-z_$][\w$]*\(\)\{[^{}]*\?"deny_all":"off"[^{}]*\}`)

var jsModePatched = regexp.MustCompile(`function [A-Za-z_$][\w$]*\(\)\{[^{}]*\?"keep_local":"off"[^{}]*\}`)

const (
	jsFlagBranchOrig = `?"deny_all":"off"`
	jsFlagBranchNew  = `?"keep_local":"off"`
	jsTailNew        = "return\"keep_local\""
)

var jsTailReturn = regexp.MustCompile(`return[ \t]*[A-Za-z_$][\w$]*==="keep_local"\?"keep_local":"deny_all";?`)

// jsAction is the length-preserving body rewrite at a fixed offset.
type jsAction struct {
	off  int64
	body []byte
}

func (a *jsAction) Describe() string {
	return fmt.Sprintf("mode function body rewritten at file 0x%x (%d bytes, length preserved)", a.off, len(a.body))
}

func (a *jsAction) apply(w readWriterAt) error {
	_, err := w.WriteAt(a.body, a.off)
	return err
}

// analyzeJSBytes locates the mode function in a whole-file image and builds
// the replacement. The status is "patchable" with an action, "patched" with
// errAlreadyPatched, or a named error when the layout cannot be explained.
func analyzeJSBytes(img []byte) (*jsAction, error) {
	locs := jsModeFunc.FindAllIndex(img, 3)
	if len(locs) == 0 {
		if jsModePatched.Match(img) && bytes.Contains(img, []byte("CLAUDE_CODE_USER_DELEGATED_SESSION_DIRECT_API")) {
			return nil, errAlreadyPatched
		}
		return nil, nil
	}
	if len(locs) > 1 {
		return nil, fmt.Errorf("%d copies of the mode function: layout changed", len(locs))
	}
	fn := img[locs[0][0]:locs[0][1]]
	open := bytes.IndexByte(fn, '{')
	closing := bytes.LastIndexByte(fn, '}')
	body := fn[open+1 : closing]
	if !bytes.Contains(body, []byte("CLAUDE_CODE_USER_DELEGATED_SESSION_DIRECT_API")) {
		return nil, errors.New("flagged function does not branch on the DIRECT_API variable: layout changed")
	}
	if n := bytes.Count(body, []byte(`"deny_all"`)); n != 3 {
		return nil, fmt.Errorf("mode function returns \"deny_all\" %d times (need 3): layout changed", n)
	}
	if n := bytes.Count(body, []byte(`"keep_local"`)); n != 2 {
		return nil, fmt.Errorf("mode function mentions \"keep_local\" %d times (need 2): layout changed", n)
	}
	tail := jsTailReturn.FindIndex(body)
	if tail == nil {
		return nil, errors.New("mode function does not end in the keep_local/deny_all ternary: layout changed")
	}
	if tail[1] != len(body) {
		return nil, errors.New("bytes follow the tail return in the mode function: layout changed")
	}
	prefix := bytes.Replace(body[:tail[0]], []byte(jsFlagBranchOrig), []byte(jsFlagBranchNew), 1)
	grown := len(jsFlagBranchNew) - len(jsFlagBranchOrig)
	pad := tail[1] - tail[0] - len(jsTailNew) - grown
	if pad < 0 {
		return nil, errors.New("mode function rewrite does not fit the original length")
	}
	out := make([]byte, 0, len(body))
	out = append(out, prefix...)
	out = append(out, []byte(jsTailNew)...)
	out = append(out, bytes.Repeat([]byte(" "), pad)...)
	if len(out) != len(body) {
		return nil, fmt.Errorf("patched body is %d bytes, original is %d", len(out), len(body))
	}
	return &jsAction{off: int64(locs[0][0]) + int64(open+1), body: out}, nil
}
