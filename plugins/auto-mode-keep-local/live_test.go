package main

import (
	"io"
	"os"
	"runtime"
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

// TestLivePatchLinuxSelf exercises the /proc plumbing against the test
// process itself. The fixture offsets do not correspond to this binary, so
// the run must land on the loud "no write site" path rather than corrupting
// anything.
func TestLivePatchLinuxSelf(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("reads /proc")
	}
	exe, err := os.Executable()
	require.NoError(t, err)
	err = livePatchLinux(os.Getpid(), exe, liveAct())
	require.ErrorContains(t, err, "no write site")

	err = livePatchLinux(os.Getpid(), "/definitely/not/an/elf", liveAct())
	require.ErrorContains(t, err, "not an ELF")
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
	return &aotAction{
		e8EntryFileOff: 0x100,
		e8EntryWant:    0xdeadbeef,
		e8EntryNew:     0x12345678,
		markerFileOff:  0x200,
	}
}

func TestLivePatchSitesWritesBoth(t *testing.T) {
	ranges := []mapRange{{start: 0x500000000, end: 0x500001000, offset: 0, size: 0x1000, path: "/claude"}}
	mem := &fakeMem{base: 0x500000000, b: make([]byte, 0x1000)}
	copy(mem.b[0x100:], le32(0xdeadbeef))
	copy(mem.b[0x200:], []byte("deny_all"))
	n, err := livePatchSites(mem, ranges, "/claude", liveAct())
	require.NoError(t, err)
	require.Equal(t, 2, n)
	require.Equal(t, le32(0x12345678), mem.b[0x100:0x104])
	require.Equal(t, poolMarker, string(mem.b[0x200:0x208]))

	// Second pass: values are already moved, nothing matches, loud error.
	n, err = livePatchSites(mem, ranges, "/claude", liveAct())
	require.Error(t, err)
	require.Equal(t, 0, n)
}

func TestLivePatchSitesUnmappedAndUnreadable(t *testing.T) {
	ranges := []mapRange{{start: 0x500000000, end: 0x500000104, offset: 0, size: 0x104, path: "/claude"}}
	mem := &fakeMem{base: 0x500000000, b: make([]byte, 0x104)}
	copy(mem.b[0x100:], le32(0xdeadbeef))
	n, err := livePatchSites(mem, ranges, "/claude", liveAct())
	require.NoError(t, err) // entry written; marker site unmapped
	require.Equal(t, 1, n)

	_, err = livePatchSites(mem, nil, "/claude", liveAct())
	require.Error(t, err) // no mapping at all
}
