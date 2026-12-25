// live.go holds liveAOT.

package main

import (
	"bytes"
	"debug/elf"
	"encoding/binary"
	"errors"
	"fmt"
	"github.com/wow-look-at-my/go-containers/set"
	"io"
	"os"
	"strconv"
	"strings"
)

// The web sandbox never restarts claude, so the file patch alone never takes effect there.

// errAlreadyLive reports a process that already carries the live patch.
var errAlreadyLive = errors.New("already live-patched")

// liveAOT rewrites every site of an AOT patch in the running process.
type liveAOT struct {
	act  *aotAction
	path string
}

// liveScanRegion picks a mapping worth hunting records in: one that maps the
// binary, or an anonymous or bracketed-labeled one (heap, stack, the
// zero-filled tail of a data segment).
func liveScanRegion(m mapRange, path string) bool {
	return m.writable || m.path == path
}

// liveBypassAlias resolves and applies the bypass alias against the running
// process, hunting the record ids in its address space rather than the file.
// A payload it cannot resolve is left for the file-side note, so it counts as
// neither written nor already.
func liveBypassAlias(rw readWriterAt, ranges []mapRange, path string) (int, int, error) {
	const maxScan, fileKeyTag = 1 << 30, int64(1) << 62
	var slots []stringRecord
	var seen set.Set[int64]
	isSeen := func(k int64) bool {
		for s := range seen.All() {
			if s == k {
				return true
			}
		}
		return false
	}
	for _, m := range ranges {
		if !liveScanRegion(m, path) || m.size > maxScan {
			continue
		}
		for _, rec := range scanRecordSlots(rw, m.start, m.end, autoRecordID, bypassRecordID) {
			key := rec.fileOff
			if m.path == path {
				key = rec.fileOff + (m.offset - m.start) + fileKeyTag
			}
			if isSeen(key) {
				continue
			}
			seen.Add(key)
			slots = append(slots, rec)
		}
	}
	site, done, err := decideBypassAlias(slots, func(rec *stringRecord, spell string) bool {
		if rec.flags != recFlags || int(rec.length) != len(spell) {
			return false
		}
		buf := make([]byte, len(spell))
		n, _ := rw.ReadAt(buf, int64(rec.chars))
		return n == len(buf) && string(buf) == spell
	})
	if err != nil {
		return 0, 0, nil
	}
	if done {
		return 0, 1, nil
	}
	cur := make([]byte, len(site.want))
	if _, err := rw.ReadAt(cur, site.fileOff); err != nil {
		return 0, 0, nil
	}
	switch {
	case bytes.Equal(cur, site.want):
		if _, err := rw.WriteAt(site.give, site.fileOff); err != nil {
			return 0, 0, fmt.Errorf("writing bypass alias at 0x%x: %w", site.fileOff, err)
		}
		return 1, 0, nil
	case bytes.Equal(cur, site.give):
		return 0, 1, nil
	}
	return 0, 0, nil
}

func (l *liveAOT) liveApply(rw readWriterAt, ranges []mapRange) (int, error) {
	writes, already := 0, 0
	for _, s := range l.act.sites {
		va, ok := fileOffsetToVA(ranges, l.path, s.fileOff)
		if !ok {
			continue
		}
		cur := make([]byte, len(s.want))
		if _, err := rw.ReadAt(cur, va); err != nil {
			continue
		}
		switch {
		case bytes.Equal(cur, s.want):
			if _, err := rw.WriteAt(s.give, va); err != nil {
				return writes, fmt.Errorf("writing at 0x%x: %w", va, err)
			}
			writes++
		case bytes.Equal(cur, s.give):
			already++
		}
	}
	w, a, err := liveBypassAlias(rw, ranges, l.path)
	if err != nil {
		return writes, err
	}
	writes, already = writes+w, already+a
	if writes == 0 {
		if already > 0 {
			return 0, errAlreadyLive
		}
		return 0, errors.New("no write site matched the running process's memory; next start uses the patched file")
	}
	return writes, nil
}

// liveAOTPatched rebuilds the live patch for a binary whose file already
// carries it.
type liveAOTPatched struct {
	path string
	lay  *aotLayout
}

func (l *liveAOTPatched) liveApply(rw readWriterAt, ranges []mapRange) (int, error) {
	f, err := os.Open(l.path)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	pool := make([]byte, l.lay.strLen)
	if _, err := f.ReadAt(pool, l.lay.blobOff+int64(l.lay.strOff)); err != nil && !errors.Is(err, io.EOF) {
		return 0, fmt.Errorf("reading pool: %w", err)
	}
	poolOff := l.lay.blobOff + int64(l.lay.strOff)
	poolVA, poolOK := fileOffsetToVA(ranges, l.path, poolOff)
	writes, already := 0, 0
	for _, t := range []struct {
		off       int64
		length    uint32
		entrySize int
		lenBits   uint
	}{
		{l.lay.blobOff + int64(l.lay.e8Off), l.lay.e8Len, 4, 7},
		{l.lay.blobOff + int64(l.lay.f8Off), l.lay.f8Len, 8, 8},
	} {
		if t.length == 0 || !poolOK {
			continue
		}
		fileTbl, err := readTable(f, t.off, t.length, t.entrySize, "file")
		if err != nil {
			return writes, err
		}
		tblVA, ok := fileOffsetToVA(ranges, l.path, t.off)
		if !ok {
			continue
		}
		memTbl := make([]byte, t.length)
		if _, err := rw.ReadAt(memTbl, tblVA); err != nil {
			continue
		}
		for i := 0; i+4 <= len(memTbl); i += t.entrySize {
			v := binary.LittleEndian.Uint32(memTbl[i:])
			l2 := int(v & (uint32(1)<<t.lenBits - 1))
			off := int(v >> t.lenBits)
			if l2 == 0 || off+l2 > len(pool) {
				continue
			}
			// The entry is matched by the bytes the process itself holds at the pooled offset.
			cur := make([]byte, l2)
			if _, err := rw.ReadAt(cur, poolVA+int64(off)); err != nil {
				continue
			}
			if !namesPairWant(string(cur)) {
				continue
			}
			give := fileTbl[i : i+4]
			if bytes.Equal(give, memTbl[i:i+4]) {
				already++
				continue
			}
			if _, err := rw.WriteAt(give, tblVA+int64(i)); err != nil {
				return writes, fmt.Errorf("writing at 0x%x: %w", tblVA+int64(i), err)
			}
			writes++
		}
	}
	// The marker sites: the patched file's pool carries each marker where the
	// process still holds the orphaned literal.
	for _, p := range aotPairs {
		markerOff, marks := poolOccurrence(pool, p.marker)
		if marks != 1 || !poolOK {
			continue
		}
		mva, ok := fileOffsetToVA(ranges, l.path, poolOff+int64(markerOff))
		if !ok {
			continue
		}
		cur := make([]byte, len(p.marker))
		if _, err := rw.ReadAt(cur, mva); err == nil {
			switch string(cur) {
			case p.marker:
				already++
			case p.want:
				if _, err := rw.WriteAt([]byte(p.marker), mva); err != nil {
					return writes, fmt.Errorf("writing at 0x%x: %w", mva, err)
				}
				writes++
			}
		}
	}
	w, a, err := liveBypassAlias(rw, ranges, l.path)
	if err != nil {
		return writes, err
	}
	writes, already = writes+w, already+a
	if writes == 0 {
		if already > 0 {
			return 0, errAlreadyLive
		}
		return 0, errors.New("no write site matched the running process's memory; next start uses the patched file")
	}
	return writes, nil
}

// jsFlagBranchLive replaces the flag branch in a running process's heap copy.
const jsFlagBranchLive = `?"keep_local":"o"`

const jsFuncContext = "CLAUDE_CODE_USER_DELEGATED_SESSION_DIRECT_API"

// liveJS rewrites every occurrence of the flag branch found in writable mappings whose surrounding bytes look like the mode function.
type liveJS struct{}

func (liveJS) liveApply(rw readWriterAt, ranges []mapRange) (int, error) {
	orig := []byte(jsFlagBranchOrig)
	live := []byte(jsFlagBranchLive)
	writes := 0
	for _, m := range ranges {
		if !m.writable {
			continue
		}
		n, err := liveApplyMapping(rw, m, orig, live)
		if err != nil {
			return writes, err
		}
		writes += n
	}
	if writes == 0 {
		// A contextual copy of the patched branch means an earlier pass
		// already rewrote this process.
		for _, m := range ranges {
			if !m.writable {
				continue
			}
			if n, _ := liveApplyMapping(rw, m, live, nil); n > 0 {
				return 0, errAlreadyLive
			}
		}
		return 0, errors.New("no heap copy of the mode function matched; next start uses the patched file")
	}
	return writes, nil
}

// liveApplyMapping scans one mapping in windows, rewriting each contextual
// match of from with to. A nil to counts the contextual matches without
// writing. Windows always advance by the chunk length, so no read pattern
// can stall the loop.
func liveApplyMapping(rw readWriterAt, m mapRange, from, to []byte) (int, error) {
	const chunk = 4 << 20
	L := int64(len(from))
	buf := make([]byte, chunk+L-1)
	writes := 0
	for rel := int64(0); rel < m.size; rel += chunk {
		want := min(int64(len(buf)), m.size-rel)
		n, _ := rw.ReadAt(buf[:want], m.start+rel)
		if n > 0 {
			data := buf[:n]
			lim := min(int64(n), chunk)
			for _, hit := range allIndexes(data, from) {
				if int64(hit) >= lim {
					break
				}
				if !hasFuncContext(rw, m, rel+int64(hit)) {
					continue
				}
				if to == nil {
					writes++
					continue
				}
				if _, err := rw.WriteAt(to, m.start+rel+int64(hit)); err != nil {
					return writes, fmt.Errorf("writing at 0x%x: %w", m.start+rel+int64(hit), err)
				}
				writes++
			}
		}
		if int64(n) < want {
			break
		}
	}
	return writes, nil
}

// hasFuncContext accepts a hit whose preceding window (read from the process
// so chunk boundaries don't matter) contains the mode function's env-var
// constant. This appears a short distance before the flag branch in the
// function text.
func hasFuncContext(rw io.ReaderAt, m mapRange, hit int64) bool {
	ctx := []byte(jsFuncContext)
	back := min(hit, int64(16*len(ctx)))
	if back < int64(len(ctx)) {
		return false
	}
	buf := make([]byte, back)
	n, err := rw.ReadAt(buf, m.start+hit-back)
	if n <= 0 && !errors.Is(err, io.EOF) {
		return false
	}
	return bytes.Contains(buf[:n], ctx)
}

func allIndexes(hay, needle []byte) []int {
	var out []int
	for i := 0; ; {
		j := bytes.Index(hay[i:], needle)
		if j < 0 {
			return out
		}
		out = append(out, i+j)
		i += j + 1
	}
}

// liveTarget applies a patch to a running process's address space.
type liveTarget interface {
	liveApply(rw readWriterAt, ranges []mapRange) (int, error)
}

// liveTargetFor pairs a file-layout action with its in-process counterpart. A
// nil action means the file already carries the patch; the target is then
// rebuilt from the file's own layout. The running process keeps the inode, so
// its memory still shows the unpatched bytes and the patched file supplies
// the replacement values.
func liveTargetFor(path string, act applier) (liveTarget, bool) {
	if act != nil {
		switch a := act.(type) {
		case *aotAction:
			return &liveAOT{act: a, path: path}, true
		case *jsAction:
			return liveJS{}, true
		}
		return nil, false
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, false
	}
	st, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, false
	}
	lay, err := findAOT(f, st.Size())
	f.Close()
	if err == nil && lay != nil {
		return &liveAOTPatched{path: path, lay: lay}, true
	}
	img, err := os.ReadFile(path)
	if err != nil {
		return nil, false
	}
	if jsModePatched.Match(img) || jsModeFunc.Match(img) {
		return liveJS{}, true
	}
	return nil, false
}

// livePatchProcess runs the target's liveApply against the process.
func livePatchProcess(pid int, target liveTarget, exePath string) error {
	maps, err := os.ReadFile(fmt.Sprintf("/proc/%d/maps", pid))
	if err != nil {
		return err
	}
	mem, err := os.OpenFile(fmt.Sprintf("/proc/%d/mem", pid), os.O_RDWR, 0)
	if err != nil {
		return err
	}
	defer mem.Close()
	switch target.(type) {
	case *liveAOT, *liveAOTPatched:
		ef, err := elf.Open(exePath)
		if err != nil {
			return fmt.Errorf("not an ELF binary anymore: %w", err)
		}
		ef.Close()
	}
	_, err = target.liveApply(mem, parseMaps(maps))
	return err
}

// fileOffsetToVA returns the runtime address of a byte of the binary, via any
// mapping of that file whose window contains the offset.
func fileOffsetToVA(ranges []mapRange, path string, fileOff int64) (int64, bool) {
	for _, m := range ranges {
		if m.path != path {
			continue
		}
		if m.offset <= fileOff && fileOff < m.offset+m.size {
			return m.start + (fileOff - m.offset), true
		}
	}
	return 0, false
}

type mapRange struct {
	start, end, offset int64
	path               string
	size               int64
	writable           bool
}

// parseMaps reads /proc/pid/maps lines: address range, permissions, file
// offset, and pathname.
func parseMaps(maps []byte) []mapRange {
	var out []mapRange
	for _, line := range strings.Split(string(maps), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 5 {
			continue
		}
		rng := strings.SplitN(fields[0], "-", 2)
		if len(rng) != 2 {
			continue
		}
		start, err1 := strconv.ParseInt(rng[0], 16, 64)
		end, err2 := strconv.ParseInt(rng[1], 16, 64)
		offset, err3 := strconv.ParseInt(fields[2], 16, 64)
		if err1 != nil || err2 != nil || err3 != nil || end <= start {
			continue
		}
		out = append(out, mapRange{
			start:    start,
			end:      end,
			offset:   offset,
			size:     end - start,
			path:     fields[len(fields)-1],
			writable: len(fields[1]) > 1 && fields[1][1] == 'w',
		})
	}
	return out
}

func le32(v uint32) []byte {
	return []byte{byte(v), byte(v >> 8), byte(v >> 16), byte(v >> 24)}
}
