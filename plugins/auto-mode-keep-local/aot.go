// aot.go holds the literal-pair redirects the patch performs on a BUNAOT01
// payload.

package main

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"strings"
)

const (
	aotMagic    = "BUNAOT01"
	aotHdrSize  = 0x150
	aotTotalOff = 0x20 // u64: blob size
	aotS1Off    = 0x28 // u64: data section size
	aotS2Off    = 0x30 // u64: code section size
	aotStrOff   = 0xd8 // u32 pair: character pool
	aotE8Off    = 0xe8 // u32 pair: literal index, 4-byte entries of (pool offset << 7) | length
	aotF8Off    = 0xf8 // u32 pair: identifier index, 8-byte entries, word0 (pool offset << 8) | length
	aotMinSect  = 1 << 20
)

// poolMarker replaces the orphaned pooled bytes of "deny_all" after patching.
const poolMarker = "deny_al1"

// The literals the patch trades between. The file patch and the live patch
// share them, so both halves cannot drift apart.
const (
	denyAllLiteral   = "deny_all"
	keepLocalLiteral = "keep_local"
)

// literalPair is one interned-string redirect.
type literalPair struct {
	want, keep, marker string
	// poolScan demands each literal's bytes appear exactly once in the pool.
	poolScan bool
}

// aotPairs is the whole patch, in apply order.
var aotPairs = []literalPair{
	{want: denyAllLiteral, keep: keepLocalLiteral, marker: poolMarker, poolScan: true},
}

type aotLayout struct {
	blobOff        int64
	strOff, strLen uint32
	e8Off, e8Len   uint32
	f8Off, f8Len   uint32
}

// patchSite is one verified, in-place write of the patch.
type patchSite struct {
	label      string
	fileOff    int64
	want, give []byte
}

// aotAction is every write that flips deny_all to keep_local: one.
type aotAction struct {
	sites []patchSite
}

func (a *aotAction) Describe() string {
	parts := make([]string, 0, len(a.sites))
	for _, s := range a.sites {
		parts = append(parts, fmt.Sprintf("%s at file 0x%x: %x -> %x", s.label, s.fileOff, s.want, s.give))
	}
	return strings.Join(parts, "; ")
}

// apply verifies every site before writing any, so a binary that moved under
// the patcher is left whole.
func (a *aotAction) apply(w readWriterAt) error {
	for _, s := range a.sites {
		cur := make([]byte, len(s.want))
		if _, err := w.ReadAt(cur, s.fileOff); err != nil {
			return fmt.Errorf("reading %s: %w", s.label, err)
		}
		if !bytes.Equal(cur, s.want) {
			return fmt.Errorf("%s at 0x%x changed under the patcher", s.label, s.fileOff)
		}
	}
	for _, s := range a.sites {
		if _, err := w.WriteAt(s.give, s.fileOff); err != nil {
			return fmt.Errorf("writing %s at 0x%x: %w", s.label, s.fileOff, err)
		}
	}
	return nil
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
		f8Off:   binary.LittleEndian.Uint32(hdr[aotF8Off:]),
		f8Len:   binary.LittleEndian.Uint32(hdr[aotF8Off+4:]),
	}
	for _, t := range []struct {
		off, len uint32
	}{{lay.strOff, lay.strLen}, {lay.e8Off, lay.e8Len}} {
		if t.len == 0 || uint64(blobOff)+uint64(t.off)+uint64(t.len) > uint64(size) {
			return nil, false
		}
	}
	// The identifier table is scanned when present and ignored when the slot
	// does not describe one.
	if lay.f8Len%8 != 0 || uint64(blobOff)+uint64(lay.f8Off)+uint64(lay.f8Len) > uint64(size) {
		lay.f8Off, lay.f8Len = 0, 0
	}
	return lay, true
}

// readTable loads an index table and enforces its entry size.
func readTable(f io.ReaderAt, off int64, length uint32, entrySize int, name string) ([]byte, error) {
	if length == 0 {
		return nil, nil
	}
	tbl := make([]byte, length)
	if _, err := f.ReadAt(tbl, off); err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("reading %s table: %w", name, err)
	}
	if len(tbl)%entrySize != 0 {
		return nil, fmt.Errorf("%s table length %d is not a multiple of %d: layout changed", name, len(tbl), entrySize)
	}
	return tbl, nil
}

// litRef is one index entry whose pooled bytes spell a literal the patcher
// cares about.
type litRef struct {
	label    string
	entryOff int64
	cur      uint32
	poolOff  int
	lenBits  uint
}

// analyzeAOT resolves every pair in aotPairs against the payload's index
// tables. It returns the combined action for a binary missing any pair,
// errAlreadyPatched when every pair is already applied. A named failure for
// any layout it cannot explain. Entries are matched by the bytes they name.
// A release that interns a literal from more entries, renames functions, or
// moves tables still resolves to the same writes.
func analyzeAOT(f io.ReaderAt, lay *aotLayout) (*aotAction, error) {
	pool := make([]byte, lay.strLen)
	if _, err := f.ReadAt(pool, lay.blobOff+int64(lay.strOff)); err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("reading pool: %w", err)
	}
	e8, err := readTable(f, lay.blobOff+int64(lay.e8Off), lay.e8Len, 4, "e8")
	if err != nil {
		return nil, err
	}
	f8, err := readTable(f, lay.blobOff+int64(lay.f8Off), lay.f8Len, 8, "f8")
	if err != nil {
		return nil, err
	}
	refs := make([]pairRefs, len(aotPairs))
	scan := func(tbl []byte, label string, base int64, entrySize int, lenBits uint) {
		limit := uint32(1)<<lenBits - 1
		for i := 0; i < len(tbl); i += entrySize {
			v := binary.LittleEndian.Uint32(tbl[i:])
			l := int(v & limit)
			off := int(v >> lenBits)
			if l == 0 || off+l > len(pool) {
				continue
			}
			named := string(pool[off : off+l])
			ref := litRef{label: label + " entry", entryOff: base + int64(i), cur: v, poolOff: off, lenBits: lenBits}
			for pi := range aotPairs {
				switch named {
				case aotPairs[pi].want:
					refs[pi].want = append(refs[pi].want, ref)
				case aotPairs[pi].keep:
					refs[pi].keep = append(refs[pi].keep, ref)
				}
			}
		}
	}
	scan(e8, "e8", lay.blobOff+int64(lay.e8Off), 4, 7)
	scan(f8, "f8", lay.blobOff+int64(lay.f8Off), 8, 8)

	var sites []patchSite
	patched := 0
	for pi, p := range aotPairs {
		got, isPatched, err := analyzePair(pool, lay, p, refs[pi])
		if err != nil {
			return nil, err
		}
		if isPatched {
			patched++
			continue
		}
		sites = append(sites, got...)
	}
	if patched == len(aotPairs) {
		return nil, errAlreadyPatched
	}
	return &aotAction{sites: sites}, nil
}

// pairRefs are the index entries that name one pair's literals exactly.
type pairRefs struct {
	want, keep []litRef
}

// analyzePair builds one pair's writes. Every entry naming want re-pointed at
// the pooled bytes the entries name as keep, plus the marker over want's
// orphaned bytes. Offsets come from the entries themselves. A pool that holds
// a literal's bytes at several entry offsets is a layout the patcher cannot
// account for, and says so.
func analyzePair(pool []byte, lay *aotLayout, p literalPair, refs pairRefs) ([]patchSite, bool, error) {
	if len(p.marker) != len(p.want) {
		return nil, false, fmt.Errorf("marker %q cannot replace %q in place", p.marker, p.want)
	}
	if len(refs.want) > 0 {
		if _, ok := soleRefOffset(refs.want); !ok {
			return nil, false, fmt.Errorf("%q entries point at different pool copies: layout changed", p.want)
		}
	}
	if len(refs.keep) > 0 {
		if _, ok := soleRefOffset(refs.keep); !ok {
			return nil, false, fmt.Errorf("%q entries point at different pool copies: layout changed", p.keep)
		}
	}
	if len(refs.want) == 0 {
		_, marks := poolOccurrence(pool, p.marker)
		redirected := len(refs.keep) > 0
		if p.poolScan && redirected {
			keepOff, err := solePoolOccurrence(pool, p.keep)
			redirected = err == nil
			for _, r := range refs.keep {
				if r.poolOff != keepOff {
					redirected = false
				}
			}
		}
		if marks == 1 && redirected {
			return nil, true, nil
		}
		return nil, false, fmt.Errorf("no %q entry in the index tables and no single %q marker (%d): layout changed", p.want, p.marker, marks)
	}
	wantOff := refs.want[0].poolOff
	if p.poolScan {
		off, err := solePoolOccurrence(pool, p.want)
		if err != nil {
			return nil, false, err
		}
		wantOff = off
	}
	keepOff, hasKeep := soleRefOffset(refs.keep)
	if !hasKeep {
		if !p.poolScan {
			return nil, false, fmt.Errorf("no index entry names %q: layout changed", p.keep)
		}
		off, err := solePoolOccurrence(pool, p.keep)
		if err != nil {
			return nil, false, err
		}
		keepOff = off
	}
	sites := make([]patchSite, 0, len(refs.want)+1)
	for _, r := range refs.want {
		give := uint32(keepOff)<<r.lenBits | uint32(len(p.keep))
		sites = append(sites, patchSite{label: r.label, fileOff: r.entryOff, want: le32(r.cur), give: le32(give)})
	}
	sites = append(sites, patchSite{
		label:   "pool marker",
		fileOff: lay.blobOff + int64(lay.strOff) + int64(wantOff),
		want:    []byte(p.want),
		give:    []byte(p.marker),
	})
	return sites, false, nil
}

// namesPairWant reports whether s names some pair's want literal exactly.
func namesPairWant(s string) bool {
	for _, p := range aotPairs {
		if s == p.want {
			return true
		}
	}
	return false
}

// soleRefOffset returns the pool offset every ref names, and false when the
// refs disagree or there are none.
func soleRefOffset(refs []litRef) (int, bool) {
	if len(refs) == 0 {
		return 0, false
	}
	for _, r := range refs[1:] {
		if r.poolOff != refs[0].poolOff {
			return 0, false
		}
	}
	return refs[0].poolOff, true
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
