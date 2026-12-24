package main

import (
	"bytes"
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// buildAOT makes a file that passes every structural check, with a pool and
// an e8 table carrying the given literals.
func buildAOT(t *testing.T, entries []string, extraPool string) ([]byte, map[string]int) {
	t.Helper()
	return buildAOTF8(t, entries, nil, extraPool)
}

// buildAOTF8 adds an identifier table: 8-byte entries whose word0 packs the
// pool offset at a later shift, the encoding the real payload uses.
func buildAOTF8(t *testing.T, e8Entries, f8Entries []string, extraPool string) ([]byte, map[string]int) {
	t.Helper()
	const hdr = aotHdrSize
	pool := []byte{}
	offsets := map[string]int{}
	put := func(s string) int {
		if _, ok := offsets[s]; !ok {
			offsets[s] = len(pool)
		}
		pool = append(pool, s...)
		return len(pool) - len(s)
	}
	put("keep_local")
	put("deny_all")
	if extraPool != "" {
		put(extraPool)
	}
	for _, e := range append(append([]string{}, e8Entries...), f8Entries...) {
		if _, ok := offsets[e]; !ok {
			put(e)
		}
	}
	e8 := make([]byte, 0, 4*len(e8Entries))
	for _, e := range e8Entries {
		off := offsets[e]
		e8 = append(e8, 0, 0, 0, 0)
		binary.LittleEndian.PutUint32(e8[len(e8)-4:], uint32(off)<<7|uint32(len(e)))
	}
	f8 := make([]byte, 0, 8*len(f8Entries))
	for _, e := range f8Entries {
		f8 = append(f8, 0, 0, 0, 0, 0, 0, 0, 0)
		binary.LittleEndian.PutUint32(f8[len(f8)-8:], uint32(offsets[e])<<8|uint32(len(e)))
		binary.LittleEndian.PutUint32(f8[len(f8)-4:], 0x12000000) // word1: unrelated hash
	}
	strOff := hdr
	e8Off := strOff + len(pool)
	f8Off := e8Off + len(e8)
	total := f8Off + len(f8)
	// parseAOTHeader demands big s1/s2/total; the padding lives after the tables.
	pad := 12<<20 - total
	if pad < 1<<16 {
		pad = 1 << 16
	}
	blob := make([]byte, total+int(pad))
	copy(blob, []byte(aotMagic))
	binary.LittleEndian.PutUint64(blob[aotTotalOff:], uint64(len(blob)))
	binary.LittleEndian.PutUint64(blob[aotS1Off:], uint64(len(blob)-(1<<20)))
	binary.LittleEndian.PutUint64(blob[aotS2Off:], uint64(1<<20))
	binary.LittleEndian.PutUint32(blob[aotStrOff:], uint32(strOff))
	binary.LittleEndian.PutUint32(blob[aotStrOff+4:], uint32(len(pool)))
	binary.LittleEndian.PutUint32(blob[aotE8Off:], uint32(e8Off))
	binary.LittleEndian.PutUint32(blob[aotE8Off+4:], uint32(len(e8)))
	binary.LittleEndian.PutUint32(blob[aotF8Off:], uint32(f8Off))
	binary.LittleEndian.PutUint32(blob[aotF8Off+4:], uint32(len(f8)))
	copy(blob[strOff:], pool)
	copy(blob[e8Off:], e8)
	copy(blob[f8Off:], f8)
	// The fake file must itself be big enough for the inspect() size floor.
	file := make([]byte, 16<<20)
	copy(file, blob)
	return file, offsets
}

// siteLabeled picks one write out of an action for assertion.
func siteLabeled(t *testing.T, a *aotAction, label string) patchSite {
	t.Helper()
	for _, s := range a.sites {
		if s.label == label {
			return s
		}
	}
	t.Fatalf("no %q site in %s", label, a.Describe())
	return patchSite{}
}

func writeTmp(t *testing.T, data []byte) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "claude")
	require.NoError(t, os.WriteFile(path, data, 0o755))
	return path
}

func openTmp(t *testing.T, path string) *os.File {
	t.Helper()
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	require.NoError(t, err)
	t.Cleanup(func() { f.Close() })
	return f
}

func TestFindAndPatchAOT(t *testing.T) {
	file, offs := buildAOT(t, []string{"tengu_bright_dragonfly", "deny_all", "keep_local", "server_input_rewritten"}, "")
	path := writeTmp(t, file)
	f := openTmp(t, path)
	st, err := f.Stat()
	require.NoError(t, err)

	lay, err := findAOT(f, st.Size())
	require.NoError(t, err)
	require.NotNil(t, lay)

	act, err := analyzeAOT(f, lay)
	require.NoError(t, err)
	require.Len(t, act.sites, 2, "one entry redirect plus the marker")
	site := siteLabeled(t, act, "e8 entry")
	require.Equal(t, le32(uint32(offs["keep_local"])<<7|uint32(len("keep_local"))), site.give)

	require.NoError(t, act.apply(f))

	_, err = analyzeAOT(f, lay)
	require.True(t, errors.Is(err, errAlreadyPatched), "second pass must report already-patched, got %v", err)

	// The pooled deny_all bytes became the marker; nothing else moved.
	pool := make([]byte, lay.strLen)
	_, err = f.ReadAt(pool, int64(lay.strOff))
	require.NoError(t, err)
	require.Equal(t, poolMarker, string(pool[offs["deny_all"]:offs["deny_all"]+8]))

	grown, err := f.Stat()
	require.NoError(t, err)
	require.Equal(t, st.Size(), grown.Size(), "patching must not change the file length")
}

func TestAOTNoBlob(t *testing.T) {
	path := writeTmp(t, bytes.Repeat([]byte("x"), 16<<20))
	status, act, err := inspect(path)
	require.Error(t, err)
	require.Empty(t, status)
	require.Nil(t, act)
	require.Contains(t, err.Error(), "layout changed")
}

// A release that names deny_all from several index entries still patches:
// every entry is redirected, so none can observe the orphaned bytes.
func TestAOTTwoDenyEntriesPatched(t *testing.T) {
	file, _ := buildAOT(t, []string{"deny_all", "keep_local", "deny_all"}, "")
	f := openTmp(t, writeTmp(t, file))
	st, err := f.Stat()
	require.NoError(t, err)
	lay, err := findAOT(f, st.Size())
	require.NoError(t, err)
	act, err := analyzeAOT(f, lay)
	require.NoError(t, err)
	require.Len(t, act.sites, 3)
	require.NoError(t, act.apply(f))
	_, err = analyzeAOT(f, lay)
	require.True(t, errors.Is(err, errAlreadyPatched))
}

// A pool carrying the literal's bytes twice makes the marker write ambiguous,
// so it fails loudly with the count.
func TestAOTDenyPoolTwiceLoud(t *testing.T) {
	file, _ := buildAOT(t, []string{"deny_all", "keep_local"}, "Adeny_all")
	f := openTmp(t, writeTmp(t, file))
	st, err := f.Stat()
	require.NoError(t, err)
	lay, err := findAOT(f, st.Size())
	require.NoError(t, err)
	_, err = analyzeAOT(f, lay)
	require.ErrorContains(t, err, "appears 2 times in the pool")
}

// An upgrade that interns the string in the identifier table instead of the
// literal table patches with that table's encoding.
func TestAOTDenyInF8Only(t *testing.T) {
	file, offs := buildAOTF8(t, []string{"server_input_rewritten"}, []string{"deny_all", "keep_local"}, "")
	f := openTmp(t, writeTmp(t, file))
	st, err := f.Stat()
	require.NoError(t, err)
	lay, err := findAOT(f, st.Size())
	require.NoError(t, err)
	act, err := analyzeAOT(f, lay)
	require.NoError(t, err)
	site := siteLabeled(t, act, "f8 entry")
	require.Equal(t, le32(uint32(offs["keep_local"])<<8|uint32(len("keep_local"))), site.give)
	require.NoError(t, act.apply(f))
	_, err = analyzeAOT(f, lay)
	require.True(t, errors.Is(err, errAlreadyPatched))
}

// Entries in both tables are redirected with their own table's encoding.
func TestAOTDenyInBothTables(t *testing.T) {
	file, offs := buildAOTF8(t, []string{"deny_all"}, []string{"keep_local"}, "")
	path := writeTmp(t, file)
	f := openTmp(t, path)
	st, err := f.Stat()
	require.NoError(t, err)
	lay, err := findAOT(f, st.Size())
	require.NoError(t, err)
	act, err := analyzeAOT(f, lay)
	require.NoError(t, err)
	require.Len(t, act.sites, 2)
	require.Equal(t, le32(uint32(offs["keep_local"])<<7|uint32(len("keep_local"))),
		siteLabeled(t, act, "e8 entry").give)
	require.NoError(t, act.apply(f))

	// After the write the literal has no entry left, the marker stands once.
	_, err = analyzeAOT(f, lay)
	require.True(t, errors.Is(err, errAlreadyPatched))
}

// A header slot that does not describe an identifier table is ignored rather
// than rejected: the literal table still carries the patch.
func TestAOTBadF8SlotIgnored(t *testing.T) {
	file, _ := buildAOT(t, []string{"deny_all", "keep_local"}, "")
	binary.LittleEndian.PutUint32(file[aotF8Off+4:], 5)
	f := openTmp(t, writeTmp(t, file))
	st, err := f.Stat()
	require.NoError(t, err)
	lay, err := findAOT(f, st.Size())
	require.NoError(t, err)
	require.Zero(t, lay.f8Len)
	act, err := analyzeAOT(f, lay)
	require.NoError(t, err)
	require.Len(t, act.sites, 2) // e8 entry + marker, as if the slot were empty
}

func TestAOTTwoKeepPoolCopiesLoud(t *testing.T) {
	// keep_local occurs twice in the pool and is not indexed: ambiguous target.
	file, _ := buildAOT(t, []string{"deny_all"}, "keep_local")
	f := openTmp(t, writeTmp(t, file))
	st, err := f.Stat()
	require.NoError(t, err)
	lay, err := findAOT(f, st.Size())
	require.NoError(t, err)
	_, err = analyzeAOT(f, lay)
	require.ErrorContains(t, err, "appears 2 times in the pool")
}

func TestAOTNoMarkerNoLiteralLoud(t *testing.T) {
	file, _ := buildAOT(t, []string{"keep_local", "server_input_rewritten"}, "")
	f := openTmp(t, writeTmp(t, file))
	st, err := f.Stat()
	require.NoError(t, err)
	lay, err := findAOT(f, st.Size())
	require.NoError(t, err)
	_, err = analyzeAOT(f, lay)
	require.ErrorContains(t, err, "layout changed")
}

func TestPoolOccurrence(t *testing.T) {
	pool := []byte("xxdeny_all yy deny_all")
	first, count := poolOccurrence(pool, "deny_all")
	require.Equal(t, 2, count)
	require.Equal(t, 2, first)
}

func TestPatchFileFlowOnAOT(t *testing.T) {
	file, _ := buildAOT(t, []string{"deny_all", "keep_local"}, "")
	path := writeTmp(t, file)
	status, desc, err := patchFile(path)
	require.NoError(t, err)
	require.Equal(t, "patched-now", status)
	require.NotEmpty(t, desc)
	require.Equal(t, os.FileMode(0o755), mustMode(t, path))

	status, _, err = patchFile(path)
	require.NoError(t, err)
	require.Equal(t, "already-patched", status)

	status, act, err := inspect(path)
	require.NoError(t, err)
	require.Equal(t, "patched", status)
	require.Nil(t, act)
}

func mustMode(t *testing.T, path string) os.FileMode {
	t.Helper()
	st, err := os.Stat(path)
	require.NoError(t, err)
	return st.Mode().Perm()
}

// aliasOpts bends the ELF fixture away from the happy path.
type aliasOpts struct {
	tombstone bool
	noAuto    bool // no auto record at all
	perturb   bool // pooled bypassPermissions bytes corrupted
}

type aliasFixture struct {
	file      []byte
	blobOff   int64
	poolAddr  uint64
	autoRec   int64
	bypassRec int64
	offs      map[string]int
}

// writeRecAt lays one 24-byte string record into an image at off.
func writeRecAt(b []byte, off int64, id uint64, length int, chars uint64) {
	binary.LittleEndian.PutUint64(b[off:], id)
	binary.LittleEndian.PutUint32(b[off+recFlOff:], recFlags)
	binary.LittleEndian.PutUint32(b[off+recLnOff:], uint32(length))
	binary.LittleEndian.PutUint64(b[off+recChOff:], chars)
}

// buildELFAlias lays out a loadable fake CLI: an ELF64 header whose single
// PT_LOAD maps vaddr==file offset, the blob at 0x1000, and string records for
// the alias after the index tables.
func buildELFAlias(t *testing.T, opts aliasOpts) aliasFixture {
	t.Helper()
	body, offs := buildAOTF8(t, []string{"deny_all", "keep_local", autoLiteral, bypassLiteral}, nil, "")
	const blobOff = 0x1000
	file := make([]byte, len(body)+blobOff)
	copy(file[blobOff:], body)
	copy(file, []byte{0x7f, 'E', 'L', 'F'})
	binary.LittleEndian.PutUint64(file[0x20:], 64) // e_phoff
	binary.LittleEndian.PutUint16(file[0x36:], 56) // e_phentsize
	binary.LittleEndian.PutUint16(file[0x38:], 1)  // e_phnum
	binary.LittleEndian.PutUint32(file[64:], 1)    // PT_LOAD
	binary.LittleEndian.PutUint64(file[72:], 0)    // p_offset
	binary.LittleEndian.PutUint64(file[80:], 0)    // p_vaddr
	binary.LittleEndian.PutUint64(file[88:], 0)    // p_paddr
	binary.LittleEndian.PutUint64(file[96:], uint64(len(file)))
	binary.LittleEndian.PutUint64(file[104:], uint64(len(file)))

	poolAddr := blobOff + aotHdrSize
	fx := aliasFixture{file: file, blobOff: blobOff, poolAddr: uint64(poolAddr), offs: offs}
	put := func(off int64, id uint64, length int, chars uint64) {
		writeRecAt(file, off, id, length, chars)
	}
	// Records live in the blob's own trailing pad, inside the declared total.
	blobTotal := int64(binary.LittleEndian.Uint64(body[aotTotalOff:]))
	fx.autoRec = blobOff + blobTotal - 0x80
	fx.bypassRec = fx.autoRec + recSize
	if !opts.noAuto {
		put(fx.autoRec, autoRecordID, len(autoLiteral), fx.poolAddr+uint64(offs["auto"]))
	}
	if opts.tombstone {
		binary.LittleEndian.PutUint64(file[fx.bypassRec:], bypassRecordID)
	} else {
		put(fx.bypassRec, bypassRecordID, len(bypassLiteral), fx.poolAddr+uint64(offs["bypassPermissions"]))
	}
	if opts.perturb {
		file[poolAddr+int64(offs["bypassPermissions"])+int64(len(bypassLiteral)-1)] = 'x'
	}
	return fx
}

func openFixture(t *testing.T, fx aliasFixture) (*os.File, *aotLayout) {
	t.Helper()
	path := writeTmp(t, fx.file)
	f := openTmp(t, path)
	st, err := f.Stat()
	require.NoError(t, err)
	lay, err := findAOT(f, st.Size())
	require.NoError(t, err)
	require.NotNil(t, lay)
	return f, lay
}

func TestELFAliasAliases(t *testing.T) {
	fx := buildELFAlias(t, aliasOpts{})
	f, lay := openFixture(t, fx)
	act, err := analyzeAOT(f, lay)
	require.NoError(t, err)
	site := siteLabeled(t, act, "bypass alias record")
	require.Equal(t, fx.bypassRec+recLnOff, site.fileOff)
	want := append(le32(uint32(len(bypassLiteral))), le64(fx.poolAddr+uint64(fx.offs["bypassPermissions"]))...)
	give := append(le32(uint32(len(autoLiteral))), le64(fx.poolAddr+uint64(fx.offs["auto"]))...)
	require.Equal(t, want, site.want)
	require.Equal(t, give, site.give)
	require.NoError(t, act.apply(f))
	after := make([]byte, recSize)
	_, err = f.ReadAt(after, fx.bypassRec)
	require.NoError(t, err)
	require.Equal(t, give, after[recLnOff:])

	_, err = analyzeAOT(f, lay)
	require.True(t, errors.Is(err, errAlreadyPatched), "aliased payload must report already-patched, got %v", err)
}

// The literal pair still patches; the alias reports itself unavailable, and
// the payload then counts as fully patched.
func TestELFAliasTombstoneNotes(t *testing.T) {
	fx := buildELFAlias(t, aliasOpts{tombstone: true})
	f, lay := openFixture(t, fx)
	act, err := analyzeAOT(f, lay)
	require.NoError(t, err)
	require.Len(t, act.Notes(), 1)
	require.Contains(t, act.Notes()[0], "bypass alias")
	require.Contains(t, act.Notes()[0], "layout changed")
	require.NoError(t, act.apply(f))
	_, err = analyzeAOT(f, lay)
	require.True(t, errors.Is(err, errAlreadyPatched))
}

func TestELFAliasNoDonorLoud(t *testing.T) {
	fx := buildELFAlias(t, aliasOpts{noAuto: true})
	f, lay := openFixture(t, fx)
	act, err := analyzeAOT(f, lay)
	require.NoError(t, err, "a missing donor notes the alias instead of failing the patch")
	require.Contains(t, act.Notes()[0], `no live "auto" string record`)
	require.NoError(t, act.apply(f))
	_, err = analyzeAOT(f, lay)
	require.True(t, errors.Is(err, errAlreadyPatched))
}

// A pool that no longer spells bypassPermissions where the record points is
// an anchor the alias cannot trust: it names the slots it found.
func TestELFAliasPerturbedAnchorLoud(t *testing.T) {
	fx := buildELFAlias(t, aliasOpts{perturb: true})
	f, lay := openFixture(t, fx)
	act, err := analyzeAOT(f, lay)
	require.NoError(t, err)
	require.Contains(t, act.Notes()[0], "hold neither")
	require.Contains(t, act.Notes()[0], "layout changed")
}

func TestLoadVaddrOnFixture(t *testing.T) {
	fx := buildELFAlias(t, aliasOpts{})
	f := openTmp(t, writeTmp(t, fx.file))
	vaddr, end, err := loadVaddr(f, int64(fx.poolAddr))
	require.NoError(t, err)
	require.Equal(t, fx.poolAddr, vaddr)
	require.Equal(t, int64(len(fx.file)), end)
}
