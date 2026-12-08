// live.go holds liveAOT.

package main

import (
	"bytes"
	"debug/elf"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
)

// The web sandbox never restarts claude, so the file patch alone never takes
// effect there.

// liveAOT rewrites both fixed sites of an AOT patch.
type liveAOT struct {
	act  *aotAction
	path string
}

func (l *liveAOT) liveApply(rw readWriterAt, ranges []mapRange) (int, error) {
	sites := []struct {
		fileOff int64
		want    []byte
		give    []byte
	}{
		{l.act.e8EntryFileOff, le32(l.act.e8EntryWant), le32(l.act.e8EntryNew)},
		{l.act.markerFileOff, []byte("deny_all"), []byte(poolMarker)},
	}
	writes := 0
	for _, s := range sites {
		va, ok := fileOffsetToVA(ranges, l.path, s.fileOff)
		if !ok {
			continue
		}
		cur := make([]byte, len(s.want))
		if _, err := rw.ReadAt(cur, va); err != nil {
			continue
		}
		if string(cur) != string(s.want) {
			continue
		}
		if _, err := rw.WriteAt(s.give, va); err != nil {
			return writes, fmt.Errorf("writing at 0x%x: %w", va, err)
		}
		writes++
	}
	if writes == 0 {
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
	writes := 0
	for _, m := range ranges {
		if !m.writable {
			continue
		}
		n, err := liveApplyMapping(rw, m)
		if err != nil {
			return writes, err
		}
		writes += n
	}
	if writes == 0 {
		return 0, errors.New("no heap copy of the mode function matched; next start uses the patched file")
	}
	return writes, nil
}

// liveApplyMapping scans one mapping in windows, rewriting each contextual
// match with a direct write. Windows always advance by the chunk length, so
// no read pattern can stall the loop.
func liveApplyMapping(rw readWriterAt, m mapRange) (int, error) {
	const chunk = 4 << 20
	orig := []byte(jsFlagBranchOrig)
	live := []byte(jsFlagBranchLive)
	L := int64(len(orig))
	buf := make([]byte, chunk+L-1)
	writes := 0
	for rel := int64(0); rel < m.size; rel += chunk {
		want := min(int64(len(buf)), m.size-rel)
		n, _ := rw.ReadAt(buf[:want], m.start+rel)
		if n > 0 {
			data := buf[:n]
			lim := min(int64(n), chunk)
			for _, hit := range allIndexes(data, orig) {
				if int64(hit) >= lim {
					break
				}
				if !hasFuncContext(rw, m, rel+int64(hit)) {
					continue
				}
				if _, err := rw.WriteAt(live, m.start+rel+int64(hit)); err != nil {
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

// liveTargetFor pairs a file-layout action with its in-process counterpart.
func liveTargetFor(act applier, exePath string) (liveTarget, bool) {
	switch a := act.(type) {
	case *aotAction:
		return &liveAOT{act: a, path: exePath}, true
	case *jsAction:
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
	if _, ok := target.(*liveAOT); ok {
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
