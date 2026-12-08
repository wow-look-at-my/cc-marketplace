package main

import (
	"archive/tar"
	"compress/gzip"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestPublishedCLIsCarryTheAnchors downloads the published CLI sidecars and
// asserts every anchor in this patcher resolves against them. It is the
// version-drift tripwire: a new Claude Code layout fails here, loudly,
// instead of silently never patching. Run with -short to skip the network.
//
// latest is checked in whatever layout it ships.
func TestPublishedCLIsCarryTheAnchors(t *testing.T) {
	if testing.Short() {
		t.Skip("network test")
	}
	type spec struct {
		pkg     string
		version string
		wantAOT bool
	}
	for _, s := range []spec{
		{"@anthropic-ai/claude-code-linux-x64", "latest", false},
		{"@anthropic-ai/claude-code-darwin-arm64", "latest", false},
		{"@anthropic-ai/claude-code-linux-x64", "2.1.339", true},
	} {
		t.Run(s.pkg+"@"+s.version, func(t *testing.T) {
			path := extractBinary(t, s.pkg, s.version)
			if s.wantAOT {
				f, err := os.Open(path)
				require.NoError(t, err)
				st, err := f.Stat()
				require.NoError(t, err)
				lay, err := findAOT(f, st.Size())
				f.Close()
				require.NoError(t, err)
				require.NotNil(t, lay, "expected a BUNAOT01 payload in %s %s", s.pkg, s.version)
			}
			status, act, err := inspect(path)
			require.NoError(t, err, "%s %s: anchors did not resolve", s.pkg, s.version)
			t.Logf("%s %s: %s", s.pkg, s.version, status)
			if act != nil {
				t.Logf("  %s", act.Describe())
			}
			status2, _, err := patchFile(path)
			require.NoError(t, err)
			require.Contains(t, []string{"patched-now", "already-patched"}, status2)
			status3, _, err := inspect(path)
			require.NoError(t, err)
			require.Equal(t, "patched", status3)
		})
	}
}

func extractBinary(t *testing.T, pkg, version string) string {
	t.Helper()
	esc := filepath.Base(pkg) // @scope/name -> scope-name
	resp, err := http.Get("https://registry.npmjs.org/" + pkg + "/" + version)
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var meta struct {
		Version string `json:"version"`
	}
	// npm's latest document carries dist.tarball under "dist".
	var raw map[string]json.RawMessage
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(body, &raw))
	require.NoError(t, json.Unmarshal(raw["version"], &meta.Version))
	var dist struct {
		Tarball string `json:"tarball"`
	}
	require.NoError(t, json.Unmarshal(raw["dist"], &dist))
	require.NotEmpty(t, dist.Tarball, pkg)
	t.Logf("%s %s is %s", esc, version, meta.Version)

	resp, err = http.Get(dist.Tarball)
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	gz, err := gzip.NewReader(resp.Body)
	require.NoError(t, err)
	tr := tar.NewReader(gz)
	var out string
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		require.NoError(t, err)
		if h.Name != "package/claude" {
			continue
		}
		out = filepath.Join(t.TempDir(), "claude")
		f, err := os.OpenFile(out, os.O_CREATE|os.O_WRONLY, 0o755)
		require.NoError(t, err)
		_, err = io.Copy(f, tr)
		require.NoError(t, err)
		require.NoError(t, f.Close())
		break
	}
	require.NotEmpty(t, out, "%s tarball carried no package/claude", pkg)
	st, err := os.Stat(out)
	require.NoError(t, err)
	t.Logf("%s binary is %d bytes", esc, st.Size())
	return out
}
