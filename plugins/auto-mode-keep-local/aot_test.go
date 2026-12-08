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
	for _, e := range entries {
		if _, ok := offsets[e]; !ok {
			put(e)
		}
	}
	e8 := make([]byte, 0, 4*len(entries))
	for _, e := range entries {
		off := offsets[e]
		e8 = append(e8, 0, 0, 0, 0)
		binary.LittleEndian.PutUint32(e8[len(e8)-4:], uint32(off)<<7|uint32(len(e)))
	}
	strOff := hdr
	e8Off := strOff + len(pool)
	total := e8Off + len(e8)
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
	copy(blob[strOff:], pool)
	copy(blob[e8Off:], e8)
	// The fake file must itself be big enough for the inspect() size floor.
	file := make([]byte, 16<<20)
	copy(file, blob)
	return file, offsets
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

	act, err := analyzeAOT(f, lay, "deny_all", "keep_local")
	require.NoError(t, err)
	require.Equal(t, uint32(offs["keep_local"])<<7|uint32(len("keep_local")), act.e8EntryNew)

	require.NoError(t, act.apply(f))

	_, err = analyzeAOT(f, lay, "deny_all", "keep_local")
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

func TestAOTTwoDenyEntriesLoud(t *testing.T) {
	file, _ := buildAOT(t, []string{"deny_all", "keep_local", "deny_all"}, "")
	f := openTmp(t, writeTmp(t, file))
	st, err := f.Stat()
	require.NoError(t, err)
	lay, err := findAOT(f, st.Size())
	require.NoError(t, err)
	_, err = analyzeAOT(f, lay, "deny_all", "keep_local")
	require.ErrorContains(t, err, "interned 2 times")
}

func TestAOTTwoKeepPoolCopiesLoud(t *testing.T) {
	// keep_local occurs twice in the pool and is not indexed: ambiguous target.
	file, _ := buildAOT(t, []string{"deny_all"}, "keep_local")
	f := openTmp(t, writeTmp(t, file))
	st, err := f.Stat()
	require.NoError(t, err)
	lay, err := findAOT(f, st.Size())
	require.NoError(t, err)
	_, err = analyzeAOT(f, lay, "deny_all", "keep_local")
	require.ErrorContains(t, err, "appears 2 times in the pool")
}

func TestAOTNoMarkerNoLiteralLoud(t *testing.T) {
	file, _ := buildAOT(t, []string{"keep_local", "server_input_rewritten"}, "")
	f := openTmp(t, writeTmp(t, file))
	st, err := f.Stat()
	require.NoError(t, err)
	lay, err := findAOT(f, st.Size())
	require.NoError(t, err)
	_, err = analyzeAOT(f, lay, "deny_all", "keep_local")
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
