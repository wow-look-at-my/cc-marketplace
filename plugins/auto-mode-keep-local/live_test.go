package main

import (
	"bytes"
	"io"
	"os"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

const fakeMaps = `55a100000000-55a102460000 r-xp 00000000 08:01 12 /usr/local/bin/claude
55a102460000-55a102560000 r--p 02460000 08:01 12 /usr/local/bin/claude
7f0000000000-7f0001000000 rw-p 00000000 00:00 0
55a102560000-55a102e60000 rw-p 02470000 08:01 12 [heap]
`

func TestParseMapsAndTranslate(t *testing.T) {
	ranges := parseMaps([]byte(fakeMaps))
	require.Len(t, ranges, 4) // file entries plus the anonymous window
	require.False(t, ranges[0].writable)
	require.False(t, ranges[1].writable)
	require.True(t, ranges[2].writable)
	va, ok := fileOffsetToVA(ranges, "/usr/local/bin/claude", 0x1000)
	require.True(t, ok)
	require.Equal(t, int64(0x55a100001000), va)

	// Offset inside the second mapping's window.
	va, ok = fileOffsetToVA(ranges, "/usr/local/bin/claude", 0x02460100)
	require.True(t, ok)
	require.Equal(t, int64(0x55a102460100), va)

	// Offset past every window of that file.
	_, ok = fileOffsetToVA(ranges, "/usr/local/bin/claude", 0x30000000)
	require.False(t, ok)

	// A path not in the maps.
	_, ok = fileOffsetToVA(ranges, "/bin/bash", 0x10)
	require.False(t, ok)
}

func TestParseMapsSkipsGarbage(t *testing.T) {
	ranges := parseMaps([]byte("not a maps line\n55a100000000 junk\n"))
	require.Empty(t, ranges)
}

func TestLe32(t *testing.T) {
	require.Equal(t, []byte{0x0a, 0x5c, 0xb7, 0x1f}, le32(0x1fb75c0a))
}

// fakeMem is an address space: it is indexed by virtual address relative to
// base, like /proc/pid/mem is indexed by absolute address.
type fakeMem struct {
	base int64
	b    []byte
}

func (f *fakeMem) ReadAt(p []byte, off int64) (int, error) {
	if off < f.base || off-f.base+int64(len(p)) > int64(len(f.b)) {
		return 0, io.EOF
	}
	return copy(p, f.b[off-f.base:]), nil
}

func (f *fakeMem) WriteAt(p []byte, off int64) (int, error) {
	if off < f.base || off-f.base+int64(len(p)) > int64(len(f.b)) {
		return 0, io.ErrShortWrite
	}
	return copy(f.b[off-f.base:], p), nil
}

func liveAct() *aotAction {
	return &aotAction{sites: []patchSite{
		{label: "e8 entry", fileOff: 0x100, want: le32(0xdeadbeef), give: le32(0x12345678)},
		{label: "pool marker", fileOff: 0x200, want: []byte("deny_all"), give: []byte(poolMarker)},
	}}
}

func writableRange(start, size int64, path string) mapRange {
	return mapRange{start: start, end: start + size, size: size, path: path, writable: true}
}

func TestLiveAOTWritesBoth(t *testing.T) {
	ranges := []mapRange{{start: 0x500000000, end: 0x500001000, offset: 0, size: 0x1000, path: "/claude"}}
	mem := &fakeMem{base: 0x500000000, b: make([]byte, 0x1000)}
	copy(mem.b[0x100:], le32(0xdeadbeef))
	copy(mem.b[0x200:], []byte("deny_all"))
	lt := &liveAOT{act: liveAct(), path: "/claude"}
	n, err := lt.liveApply(mem, ranges)
	require.NoError(t, err)
	require.Equal(t, 2, n)
	require.Equal(t, le32(0x12345678), mem.b[0x100:0x104])
	require.Equal(t, poolMarker, string(mem.b[0x200:0x208]))

	// Second pass: values are already moved; the process is recognized as carrying the patch.
	_, err = lt.liveApply(mem, ranges)
	require.ErrorIs(t, err, errAlreadyLive)
}

// TestLiveAOTPatchedWritesBoth drives the rebuild path: the file already
// carries the patch while the process still maps the inode's bytes.
func TestLiveAOTPatchedWritesBoth(t *testing.T) {
	file, offs := buildAOT(t, []string{"deny_all", "keep_local"}, "")
	path := writeTmp(t, file)
	status, _, err := patchFile(path)
	require.NoError(t, err)
	require.Equal(t, "patched-now", status)

	lt, ok := liveTargetFor(path, nil)
	require.True(t, ok)
	patched, isPatched := lt.(*liveAOTPatched)
	require.True(t, isPatched)

	const base = int64(0x500000000)
	size := int64(len(file))
	ranges := []mapRange{{start: base, end: base + size, offset: 0, size: size, path: path}}
	mem := &fakeMem{base: base, b: append([]byte{}, file...)}

	n, err := patched.liveApply(mem, ranges)
	require.NoError(t, err)
	require.Equal(t, 2, n) // the entry redirect and the marker

	// The entry and the marker now match the patched file.
	patchedBytes, err := os.ReadFile(path)
	require.NoError(t, err)
	e8Off := int(patched.lay.blobOff + int64(patched.lay.e8Off))
	require.Equal(t, patchedBytes[e8Off:e8Off+4], mem.b[e8Off:e8Off+4])
	markerOff := int(patched.lay.blobOff+int64(patched.lay.strOff)) + offs["deny_all"]
	require.Equal(t, poolMarker, string(mem.b[markerOff:markerOff+len(poolMarker)]))

	// Second pass: the process is recognized as already carrying the patch.
	_, err = patched.liveApply(mem, ranges)
	require.ErrorIs(t, err, errAlreadyLive)
}

func TestLiveAOTUnmapped(t *testing.T) {
	mem := &fakeMem{base: 0, b: make([]byte, 16)}
	lt := &liveAOT{act: liveAct(), path: "/claude"}
	_, err := lt.liveApply(mem, nil)
	require.ErrorContains(t, err, "no write site")
}

// modeFuncText is a plausible in-heap copy of the mode function text.
func modeFuncText(prefix int) []byte {
	gap := strings.Repeat("x", prefix)
	body := `function yie(){if(r.CLAUDE_CODE_USER_DELEGATED_SESSION_DIRECT_API)return"deny_all";let e=S(g8d,"off");if(e==="off"||e===!1||e===null)return unt()?"deny_all":"off";return e==="keep_local"?"keep_local":"deny_all"}`
	return append([]byte(gap), []byte(body)...)
}

func TestLiveJSHeapRewrite(t *testing.T) {
	require.Len(t, jsFlagBranchLive, len(jsFlagBranchOrig)) // in-place rewrite needs equal length

	const base = int64(0x70000000)
	const size = int64(0x2000)
	mem := &fakeMem{base: base, b: make([]byte, size)}
	// A genuine copy, and a contextless collision.
	fn := modeFuncText(0x100)
	copy(mem.b[0x100:], fn)
	copy(mem.b[0x1000:], []byte(`random?"deny_all":"off"bytes`))
	ranges := []mapRange{
		{start: base, end: base + size, size: size, path: "[heap]", writable: true},
		{start: base + size, end: base + 2*size, size: size, path: "/x", writable: false},
	}
	n, err := liveJS{}.liveApply(mem, ranges)
	require.NoError(t, err)
	require.Equal(t, 1, n)
	require.Contains(t, string(mem.b[0x100:0x400]), `?"keep_local":"o"`)
	require.Contains(t, string(mem.b[0x100:0x400]), "keep_local")          // DIRECT_API tail untouched
	require.Contains(t, string(mem.b[0x1000:0x1100]), `?"deny_all":"off"`) // no context, untouched

	// No writable mappings: loud.
	_, err = liveJS{}.liveApply(mem, ranges[1:])
	require.ErrorContains(t, err, "no heap copy")
}

func TestLiveJSNoFalsePositiveWithoutContext(t *testing.T) {
	const base = int64(0x71000000)
	mem := &fakeMem{base: base, b: make([]byte, 0x100)}
	copy(mem.b[0x10:], []byte(`?"deny_all":"off"`)) // at the mapping start, nothing before it
	_, err := liveJS{}.liveApply(mem, []mapRange{writableRange(base, 0x100, "a")})
	require.ErrorContains(t, err, "no heap copy")
	require.Contains(t, string(mem.b), `?"deny_all":"off"`) // bytes untouched
}

func TestLiveJSAlreadyLive(t *testing.T) {
	const base = int64(0x72000000)
	mem := &fakeMem{base: base, b: make([]byte, 0x400)}
	fn := modeFuncText(0x100)
	copy(mem.b[0x100:], fn)
	// An earlier live pass already rewrote the branch.
	i := bytes.Index(mem.b[0x100:0x300], []byte(jsFlagBranchOrig))
	require.Greater(t, i, 0)
	copy(mem.b[0x100+i:], []byte(jsFlagBranchLive))
	_, err := liveJS{}.liveApply(mem, []mapRange{writableRange(base, 0x400, "[heap]")})
	require.ErrorIs(t, err, errAlreadyLive)
}

// TestLivePatchProcessSelf exercises the /proc plumbing against the test
// process itself. The fixture offsets do not correspond to this binary, so
// the run must land on the loud "no write site" path rather than corrupting
// anything.
func TestLivePatchProcessSelf(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("reads /proc")
	}
	exe, err := os.Executable()
	require.NoError(t, err)
	err = livePatchProcess(os.Getpid(), &liveAOT{act: liveAct(), path: exe}, exe)
	require.ErrorContains(t, err, "no write site")

	err = livePatchProcess(os.Getpid(), &liveAOT{act: liveAct(), path: exe}, "/definitely/not/an/elf")
	require.ErrorContains(t, err, "not an ELF")
}

func TestAllIndexes(t *testing.T) {
	require.Equal(t, []int{2, 9, 13}, allIndexes([]byte("xxab yy  abzzab"), []byte("ab")))
	require.Empty(t, allIndexes([]byte("nope"), []byte("ab")))
}

// openFixtureAnalyze resolves the action for an ELF alias fixture on disk.
func openFixtureAnalyze(t *testing.T, fx aliasFixture) (*aotAction, string) {
	t.Helper()
	path := writeTmp(t, fx.file)
	f := openTmp(t, path)
	st, err := f.Stat()
	require.NoError(t, err)
	lay, err := findAOT(f, st.Size())
	require.NoError(t, err)
	require.NotNil(t, lay)
	act, err := analyzeAOT(f, lay)
	require.NoError(t, err)
	return act, path
}

func mapWholeFile(path string, size int64, base int64) []mapRange {
	return []mapRange{{start: base, end: base + size, offset: 0, size: size, path: path, writable: true}}
}

func TestLiveAliasFromSites(t *testing.T) {
	fx := buildELFAlias(t, aliasOpts{})
	act, path := openFixtureAnalyze(t, fx)
	const base = int64(0x500000000)
	ranges := mapWholeFile(path, int64(len(fx.file)), base)
	mem := &fakeMem{base: base, b: append([]byte{}, fx.file...)}
	lt := &liveAOT{act: act, path: path}
	n, err := lt.liveApply(mem, ranges)
	require.NoError(t, err)
	require.Equal(t, len(act.sites), n)
	require.Equal(t,
		append(le32(uint32(len(autoLiteral))), le64(fx.poolAddr+uint64(fx.offs["auto"]))...),
		mem.b[fx.bypassRec+recLnOff:fx.bypassRec+recSize])

	_, err = lt.liveApply(mem, ranges)
	require.ErrorIs(t, err, errAlreadyLive)
}

func TestLiveAliasTombstoneMaterializedInMemory(t *testing.T) {
	fx := buildELFAlias(t, aliasOpts{tombstone: true})
	act, path := openFixtureAnalyze(t, fx)
	require.Empty(t, aliasSitesOf(act))
	const base = int64(0x500000000)
	ranges := mapWholeFile(path, int64(len(fx.file)), base)
	mem := &fakeMem{base: base, b: append([]byte{}, fx.file...)}
	writeRecAt(mem.b, fx.bypassRec, bypassRecordID, len(bypassLiteral),
		fx.poolAddr+uint64(fx.offs["bypassPermissions"]))
	lt := &liveAOT{act: act, path: path}
	n, err := lt.liveApply(mem, ranges)
	require.NoError(t, err)
	require.Equal(t, len(act.sites)+1, n, "the alias applies in memory although the file has no site")
	require.Equal(t,
		append(le32(uint32(len(autoLiteral))), le64(fx.poolAddr+uint64(fx.offs["auto"]))...),
		mem.b[fx.bypassRec+recLnOff:fx.bypassRec+recSize])
}

// The patched-file rebuild: the file holds the alias, the process still maps
// the unpatched bytes.
func TestLiveAliasPatchedFileMemoryLive(t *testing.T) {
	fx := buildELFAlias(t, aliasOpts{})
	path := writeTmp(t, fx.file)
	status, _, err := patchFile(path)
	require.NoError(t, err)
	require.Equal(t, "patched-now", status)
	lt, ok := liveTargetFor(path, nil)
	require.True(t, ok)
	pt, isPatched := lt.(*liveAOTPatched)
	require.True(t, isPatched)
	const base = int64(0x500000000)
	ranges := mapWholeFile(path, int64(len(fx.file)), base)
	mem := &fakeMem{base: base, b: append([]byte{}, fx.file...)}
	n, err := pt.liveApply(mem, ranges)
	require.NoError(t, err)
	require.Positive(t, n)
	require.Equal(t,
		append(le32(uint32(len(autoLiteral))), le64(fx.poolAddr+uint64(fx.offs["auto"]))...),
		mem.b[fx.bypassRec+recLnOff:fx.bypassRec+recSize])
}

func aliasSitesOf(a *aotAction) []patchSite {
	var out []patchSite
	for _, s := range a.sites {
		if s.label == "bypass alias record" {
			out = append(out, s)
		}
	}
	return out
}
