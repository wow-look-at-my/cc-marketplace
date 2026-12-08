// live.go holds livePatchLinux.

package main

import (
	"debug/elf"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
)

// livePatchLinux writes the patch into the address space of the running
// claude. At pid, so the session that paid for the file patch stops resending
// immediately. A file-backed mapping of the binary exposes its file offset on
// each /proc/pid/maps line. This turns any patched file offset into the
// virtual address the kernel materialised it at. A site whose in-memory value
// is no longer the pre-patch value is left alone.
func livePatchLinux(pid int, exePath string, act *aotAction) error {
	ef, err := elf.Open(exePath)
	if err != nil {
		return fmt.Errorf("not an ELF binary anymore: %w", err)
	}
	ef.Close()
	maps, err := os.ReadFile(fmt.Sprintf("/proc/%d/maps", pid))
	if err != nil {
		return err
	}
	mem, err := os.OpenFile(fmt.Sprintf("/proc/%d/mem", pid), os.O_RDWR, 0)
	if err != nil {
		return err
	}
	defer mem.Close()
	_, err = livePatchSites(mem, parseMaps(maps), exePath, act)
	return err
}

// livePatchSites applies both writes through rw, the process's address space,
// and refuses to call it a success when neither site matched.
func livePatchSites(rw readWriterAt, ranges []mapRange, path string, act *aotAction) (int, error) {
	sites := []struct {
		fileOff int64
		want    []byte
		give    []byte
	}{
		{act.e8EntryFileOff, le32(act.e8EntryWant), le32(act.e8EntryNew)},
		{act.markerFileOff, []byte("deny_all"), []byte(poolMarker)},
	}
	writes := 0
	for _, s := range sites {
		va, ok := fileOffsetToVA(ranges, path, s.fileOff)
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
		out = append(out, mapRange{start: start, end: end, offset: offset, size: end - start, path: fields[len(fields)-1]})
	}
	return out
}

func le32(v uint32) []byte {
	return []byte{byte(v), byte(v >> 8), byte(v >> 16), byte(v >> 24)}
}
