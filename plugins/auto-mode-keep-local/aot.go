// aot.go holds poolMarker.

package main

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
)

const (
	aotMagic    = "BUNAOT01"
	aotHdrSize  = 0x150
	aotTotalOff = 0x20 // u64: blob size
	aotS1Off    = 0x28 // u64: data section size
	aotS2Off    = 0x30 // u64: code section size
	aotStrOff   = 0xd8 // u32 pair: character pool
	aotE8Off    = 0xe8 // u32 pair: literal index table, 4-byte entries
	aotMinSect  = 1 << 20
)

// poolMarker replaces the orphaned pooled bytes of "deny_all" after patching.
const poolMarker = "deny_al1"

type aotLayout struct {
	blobOff        int64
	strOff, strLen uint32
	e8Off, e8Len   uint32
}

// aotAction is the pair of writes that flip deny_all to keep_local.
type aotAction struct {
	e8EntryFileOff int64  // absolute file offset of the deny_all e8 entry
	e8EntryWant    uint32 // entry value expected before patching
	e8EntryNew     uint32
	markerFileOff  int64 // absolute file offset of the pooled "deny_all" bytes
}

func (a *aotAction) Describe() string {
	return fmt.Sprintf("e8 entry at file 0x%x: 0x%08x -> 0x%08x; pool marker at file 0x%x",
		a.e8EntryFileOff, a.e8EntryWant, a.e8EntryNew, a.markerFileOff)
}

func (a *aotAction) apply(w readWriterAt) error {
	var cur [4]byte
	if _, err := w.ReadAt(cur[:], a.e8EntryFileOff); err != nil {
		return fmt.Errorf("reading e8 entry: %w", err)
	}
	if binary.LittleEndian.Uint32(cur[:]) != a.e8EntryWant {
		return fmt.Errorf("e8 entry at 0x%x changed under the patcher", a.e8EntryFileOff)
	}
	var buf [4]byte
	binary.LittleEndian.PutUint32(buf[:], a.e8EntryNew)
	if _, err := w.WriteAt(buf[:], a.e8EntryFileOff); err != nil {
		return err
	}
	_, err := w.WriteAt([]byte(poolMarker), a.markerFileOff)
	return err
}

// findAOT locates the BUNAOT01 blob by scanning the file in fixed windows. A
// window reads one magic-length of slack past its span so a magic on a window
// boundary is still found whole. Only matches inside the window's own span
// are reported, so nothing is seen twice. It returns nil with a nil error
// when the file carries no payload of this layout.
func findAOT(f io.ReaderAt, size int64) (*aotLayout, error) {
	const chunk = 16 << 20
	magic := []byte(aotMagic)
	buf := make([]byte, chunk+len(magic))
	var found *aotLayout
	for base := int64(0); base < size; base += chunk {
		want := int64(len(buf))
		if base+want > size {
			want = size - base
		}
		n, err := f.ReadAt(buf[:want], base)
		if n <= 0 {
			if errors.Is(err, io.EOF) {
				break
			}
			return nil, fmt.Errorf("scanning for %s: %w", aotMagic, err)
		}
		hi := min(min(n, chunk)+len(magic)-1, n)
		for pos := 0; pos < min(n, chunk) && pos < hi; {
			i := bytes.Index(buf[pos:hi], magic)
			if i < 0 || pos+i >= min(n, chunk) {
				break
			}
			abs := base + int64(pos+i)
			lay, ok := parseAOTHeader(f, size, abs)
			if ok {
				if found != nil && found.blobOff != abs {
					return nil, fmt.Errorf("two valid %s blobs at 0x%x and 0x%x", aotMagic, found.blobOff, abs)
				}
				found = lay
			}
			pos += i + len(magic)
		}
		if int64(n) < want || int64(n) < int64(len(buf)) {
			break
		}
	}
	return found, nil
}

func parseAOTHeader(f io.ReaderAt, size int64, blobOff int64) (*aotLayout, bool) {
	if blobOff+aotHdrSize > size {
		return nil, false
	}
	hdr := make([]byte, aotHdrSize)
	if _, err := f.ReadAt(hdr, blobOff); err != nil {
		return nil, false
	}
	total := binary.LittleEndian.Uint64(hdr[aotTotalOff:])
	s1 := binary.LittleEndian.Uint64(hdr[aotS1Off:])
	s2 := binary.LittleEndian.Uint64(hdr[aotS2Off:])
	if total < 10<<20 || s1 < aotMinSect || s2 < aotMinSect || s1+s2 > total+65536 {
		return nil, false
	}
	lay := &aotLayout{
		blobOff: blobOff,
		strOff:  binary.LittleEndian.Uint32(hdr[aotStrOff:]),
		strLen:  binary.LittleEndian.Uint32(hdr[aotStrOff+4:]),
		e8Off:   binary.LittleEndian.Uint32(hdr[aotE8Off:]),
		e8Len:   binary.LittleEndian.Uint32(hdr[aotE8Off+4:]),
	}
	for _, t := range []struct {
		off, len uint32
	}{{lay.strOff, lay.strLen}, {lay.e8Off, lay.e8Len}} {
		if t.len == 0 || uint64(blobOff)+uint64(t.off)+uint64(t.len) > uint64(size) {
			return nil, false
		}
	}
	return lay, true
}

// analyzeAOT resolves the deny_all entry and the replacement value. It
// returns the action for an unpatched binary, errAlreadyPatched for a
// patched one, and a named failure for any layout it cannot explain.
func analyzeAOT(f io.ReaderAt, lay *aotLayout, want, keep string) (*aotAction, error) {
	pool := make([]byte, lay.strLen)
	if _, err := f.ReadAt(pool, lay.blobOff+int64(lay.strOff)); err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("reading pool: %w", err)
	}
	e8 := make([]byte, lay.e8Len)
	if _, err := f.ReadAt(e8, lay.blobOff+int64(lay.e8Off)); err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("reading e8 table: %w", err)
	}
	if len(e8)%4 != 0 {
		return nil, fmt.Errorf("e8 table length %d is not a multiple of 4", len(e8))
	}
	var denyIdx []int
	var denyPoolOff int
	newVal := uint32(0)
	keepIndexed := false
	for i := 0; i < len(e8); i += 4 {
		v := binary.LittleEndian.Uint32(e8[i:])
		l := int(v & 0x7f)
		off := int(v >> 7)
		if l == 0 || off+l > len(pool) {
			continue
		}
		switch string(pool[off : off+l]) {
		case want:
			denyIdx = append(denyIdx, i/4)
			denyPoolOff = off
		case keep:
			newVal = v
			keepIndexed = true
		}
	}
	switch {
	case len(denyIdx) == 1:
		if !keepIndexed {
			ko, err := solePoolOccurrence(pool, keep)
			if err != nil {
				return nil, err
			}
			newVal = uint32(ko)<<7 | uint32(len(keep))
		}
		dv := binary.LittleEndian.Uint32(e8[denyIdx[0]*4:])
		return &aotAction{
			e8EntryFileOff: lay.blobOff + int64(lay.e8Off) + int64(denyIdx[0]*4),
			e8EntryWant:    dv,
			e8EntryNew:     newVal,
			markerFileOff:  lay.blobOff + int64(lay.strOff) + int64(denyPoolOff),
		}, nil
	case len(denyIdx) == 0:
		_, marks := poolOccurrence(pool, poolMarker)
		keepOff, keepErr := solePoolOccurrence(pool, keep)
		if marks == 1 && keepErr == nil && keepIndexed && newVal == uint32(keepOff)<<7|uint32(len(keep)) {
			return nil, errAlreadyPatched
		}
		return nil, fmt.Errorf("no %q entry in the e8 table and no single %q marker (%d): layout changed", want, poolMarker, marks)
	default:
		return nil, fmt.Errorf("%q is interned %d times in the e8 table: layout changed", want, len(denyIdx))
	}
}

// errAlreadyPatched reports a binary that already carries the patch.
var errAlreadyPatched = errors.New("already patched")

func solePoolOccurrence(pool []byte, s string) (int, error) {
	first, count := poolOccurrence(pool, s)
	if count == 1 {
		return first, nil
	}
	return 0, fmt.Errorf("%q appears %d times in the pool (need exactly one): layout changed", s, count)
}

// poolOccurrence returns the first index of s in pool and how often it appears.
func poolOccurrence(pool []byte, s string) (first, count int) {
	first, count = -1, 0
	for i := 0; i+len(s) <= len(pool); {
		j := bytes.Index(pool[i:], []byte(s))
		if j < 0 {
			break
		}
		if count == 0 {
			first = i + j
		}
		count++
		i += j + 1
	}
	return first, count
}
