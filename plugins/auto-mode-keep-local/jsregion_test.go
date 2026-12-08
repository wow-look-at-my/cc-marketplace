package main

import (
	"bytes"
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// The patched image must stay byte-for-byte the same length: module records after it are addressed by absolute offsets.
const yie2337 = `function yie(){if(r.CLAUDE_CODE_USER_DELEGATED_SESSION_DIRECT_API)return"deny_all";let e=S(g8d,"off");if(e==="off"||e===!1||e===null)return unt()?"deny_all":"off";return e==="keep_local"?"keep_local":"deny_all"}`

func TestAnalyzeJSBuildsLengthPreservingPatch(t *testing.T) {
	img := append([]byte(strings.Repeat("x", 4096)), []byte(yie2337)...)
	img = append(img, []byte("function after(){return 1}")...)
	act, err := analyzeJSBytes(img)
	require.NoError(t, err)
	require.NotNil(t, act)
	require.Equal(t, int64(4096+len("function yie(){")), act.off)

	require.Len(t, act.body, len(yie2337)-len("function yie(){")-1)
	require.Equal(t, 1, bytes.Count(act.body, []byte(`"deny_all"`)), "only the DIRECT_API branch keeps deny_all")
	require.Contains(t, string(act.body), `unt()?"keep_local":"off"`)
	require.Contains(t, string(act.body), `return"keep_local"`)

	patched := append([]byte{}, img[:act.off]...)
	patched = append(patched, act.body...)
	patched = append(patched, img[act.off+int64(len(act.body)):]...)
	require.Len(t, patched, len(img))

	_, err = analyzeJSBytes(patched)
	require.True(t, errors.Is(err, errAlreadyPatched), "got %v", err)

	// The bytes past the function did not move.
	require.True(t, bytes.HasSuffix(patched, []byte("function after(){return 1}")))
}

func TestAnalyzeJSMissingFunction(t *testing.T) {
	act, err := analyzeJSBytes([]byte(strings.Repeat("y", 8192)))
	require.NoError(t, err)
	require.Nil(t, act)
}

func TestAnalyzeJSTwoCopiesLoud(t *testing.T) {
	img := []byte(yie2337 + "garbage" + yie2337)
	_, err := analyzeJSBytes(img)
	require.ErrorContains(t, err, "copies of the mode function")
}

func TestAnalyzeJSStrangersLoud(t *testing.T) {
	// A function carrying the fingerprint ternary but no DIRECT_API branch is not the mode function.
	img := []byte(`function zzz(){if(q)return"deny_all";return q?"deny_all":"off";return"deny_all"}`)
	_, err := analyzeJSBytes(img)
	require.ErrorContains(t, err, "DIRECT_API")
}

func TestAnalyzeJSRenamedLocals(t *testing.T) {
	// Minifier names vary; the anchors are the env var and the literals.
	fn := `function q7t(){if(n.CLAUDE_CODE_USER_DELEGATED_SESSION_DIRECT_API)return"deny_all";let z=S(b8d,"off");if(z==="off"||z===!1||z===null)return cnt()?"deny_all":"off";return z==="keep_local"?"keep_local":"deny_all"}`
	act, err := analyzeJSBytes([]byte(fn))
	require.NoError(t, err)
	require.NotNil(t, act)
	require.Contains(t, string(act.body), `?"keep_local":"off"`)
}
