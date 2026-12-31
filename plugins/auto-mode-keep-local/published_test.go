package main

import (
	"archive/tar"
	"compress/gzip"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestPublishedCLIsCarryTheAnchors downloads the published CLI sidecars and
// asserts every anchor in this patcher resolves against them. It is the
// version-drift tripwire: an upstream layout change fails CI on the day it
// ships, loudly, instead of silently never patching. The newest releases the
// registry carries are checked as they are, so ordinary upgrades - new flag
// names, moved chunks, more interned entries. It keep passing with no edit.
// Run with -short to skip the network.
func TestPublishedCLIsCarryTheAnchors(t *testing.T) {
	if testing.Short() {
		t.Skip("network test")
	}
	const linuxPkg = "@anthropic-ai/claude-code-linux-x64"
	type spec struct {
		pkg     string
		version string
		layout  string // "aot", "js", or "any"
	}
	pinned := []spec{
		{"@anthropic-ai/claude-code-darwin-arm64", "latest", "any"},
		{linuxPkg, "2.1.339", "aot"},
		{linuxPkg, "2.1.337", "js"},
	}
	has := func(version string) bool {
		for _, s := range pinned {
			if s.version == version {
				return true
			}
		}
		return false
	}
	for _, v := range newestVersions(t, linuxPkg, 3) {
		if !has(v) {
			pinned = append(pinned, spec{linuxPkg, v, "any"})
		}
	}
	for _, s := range pinned {
		t.Run(filepath.Base(s.pkg)+"@"+s.version, func(t *testing.T) {
			path := extractBinary(t, s.pkg, s.version)
			f, err := os.Open(path)
			require.NoError(t, err)
			st, err := f.Stat()
			require.NoError(t, err)
			lay, err := findAOT(f, st.Size())
			f.Close()
			require.NoError(t, err)
			switch s.layout {
			case "aot":
				require.NotNil(t, lay, "expected a BUNAOT01 payload in %s %s", s.pkg, s.version)
			case "js":
				require.Nil(t, lay, "expected no BUNAOT01 payload in %s %s", s.pkg, s.version)
			}
			status, act, err := inspect(path)
			require.NoError(t, err, "%s %s: anchors did not resolve", s.pkg, s.version)
			t.Logf("%s %s: %s", s.pkg, s.version, status)
			if act != nil {
				t.Logf("  %s", act.Describe())
			}
			if s.layout != "any" {
				require.Equal(t, "patchable", status)
				_, isAOT := act.(*aotAction)
				require.Equal(t, s.layout == "aot", isAOT, "%s %s resolved to the wrong layout", s.pkg, s.version)
				if s.layout == "aot" {
					require.Contains(t, act.Describe(), "bypass alias record",
						"the pinned AOT release must carry the alias records")
				}
			}
			img := mustReadFile(t, path)
			if lay != nil {
				requirePromptsResolve(t, poolSlice(img, lay))
			}
			status2, act2, err := patchFile(path)
			require.NoError(t, err)
			require.Contains(t, []string{"patched-now", "already-patched"}, status2)
			if a, ok := act2.(*aotAction); ok && a != nil {
				if isMachO(img) {
					// Mach-O keeps the record table out of the file.
					require.Contains(t, a.Describe(), "bypass alias")
				} else {
					require.Contains(t, a.Describe(), "bypass alias record",
						"%s %s: a Linux AOT release must carry the alias records", s.pkg, s.version)
				}
			}
			if status2 == "patched-now" && !isMachO(img) {
				// Mach-O re-signing rewrites the signature region out of
				// necessity. The confined-diff check belongs to the patch
				// writes alone. It runs on ELF where nothing else moves.
				if a, ok := act2.(*aotAction); ok && a != nil {
					after := mustReadFile(t, path)
					assertDiffConfined(t, img, after, a)
					for _, lit := range []string{"auto", "bypassPermissions", "acceptEdits", "plan", "dontAsk"} {
						_, was := poolOccurrence(poolSlice(img, lay), lit)
						_, now := poolOccurrence(poolSlice(after, lay), lit)
						require.Equal(t, was, now, "the patch touched a pooled mode literal %q", lit)
					}
				}
			}
			status3, _, err := inspect(path)
			require.NoError(t, err)
			require.Equal(t, "patched", status3)
		})
	}
}

func mustReadFile(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	require.NoError(t, err)
	return b
}

func poolSlice(img []byte, lay *aotLayout) []byte {
	off := lay.blobOff + int64(lay.strOff)
	hi := min(int64(len(img)), off+int64(lay.strLen))
	return img[off:hi]
}

// assertDiffConfined requires every byte the patch changed to sit inside one
// of the action's declared sites, and every declared site to have landed.
func assertDiffConfined(t *testing.T, before, after []byte, act *aotAction) {
	t.Helper()
	require.Equal(t, len(before), len(after), "patching must not resize the binary")
	inSite := func(i int) bool {
		for _, s := range act.sites {
			if int64(i) >= s.fileOff && int64(i) < s.fileOff+int64(len(s.want)) {
				return true
			}
		}
		return false
	}
	changed := 0
	for i := range before {
		if before[i] != after[i] {
			changed++
			require.True(t, inSite(i), "byte at 0x%x changed outside every declared site", i)
		}
	}
	require.Positive(t, changed, "patched-now must have changed at least one byte")
	for _, s := range act.sites {
		require.Equal(t, s.give, after[s.fileOff:s.fileOff+int64(len(s.give))], "site %s did not land", s.label)
	}
}

// newestVersions returns the n highest published versions of pkg, per the
// registry document.
func newestVersions(t *testing.T, pkg string, n int) []string {
	t.Helper()
	resp, err := http.Get("https://registry.npmjs.org/" + pkg)
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var doc struct {
		Versions map[string]json.RawMessage `json:"versions"`
	}
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(body, &doc))
	var vs []string
	for v := range doc.Versions {
		vs = append(vs, v)
	}
	require.NotEmpty(t, vs, "%s document carried no versions", pkg)
	sort.Slice(vs, func(i, j int) bool { return versionLess(vs[j], vs[i]) })
	if len(vs) > n {
		vs = vs[:n]
	}
	t.Logf("newest %s versions: %v", pkg, vs)
	return vs
}

// A prerelease suffix sorts below the release it names; anything unparseable
// sorts below everything.
func versionLess(a, b string) bool {
	as, bs := versionParts(a), versionParts(b)
	if as == nil || bs == nil {
		return as == nil && bs != nil
	}
	for i := range min(len(as), len(bs)) {
		if as[i] != bs[i] {
			return as[i] < bs[i]
		}
	}
	if len(as) != len(bs) {
		return len(as) < len(bs)
	}
	return strings.Contains(a, "-") && !strings.Contains(b, "-")
}

func versionParts(v string) []int64 {
	var out []int64
	for _, p := range strings.SplitN(v, "-", 2)[0:1] {
		for _, part := range strings.Split(p, ".") {
			n, err := strconv.ParseInt(part, 10, 64)
			if err != nil {
				return nil
			}
			out = append(out, n)
		}
	}
	return out
}

func TestVersionLess(t *testing.T) {
	require.True(t, versionLess("2.1.337", "2.1.339"))
	require.True(t, versionLess("2.1.9", "2.1.337"))
	require.True(t, versionLess("2.9.0", "2.10.0"))
	require.False(t, versionLess("2.1.339", "2.1.337"))
	require.True(t, versionLess("2.1.339-beta.1", "2.1.339"))
	require.True(t, versionLess("garbage", "0.0.1"))
	vs := []string{"2.1.337", "2.1.9", "2.10.1", "2.1.339", "2.2.0"}
	sort.Slice(vs, func(i, j int) bool { return versionLess(vs[j], vs[i]) })
	require.Equal(t, []string{"2.10.1", "2.2.0", "2.1.339", "2.1.337", "2.1.9"}, vs)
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
