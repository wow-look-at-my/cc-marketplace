// loadaddr.go maps file offsets to the addresses a loader gives them. The
// payload's interned string records name character-pool bytes by load
// address, so resolving a record needs this map.

package main

import (
	"encoding/binary"
	"fmt"
	"io"
)

// loadVaddr returns the load address of fileOff in an ELF64 or a later
// mach-o binary and the end of the load segment's file window. This
// bounds where the loader maps the payload's writable data.
func loadVaddr(f io.ReaderAt, fileOff int64) (uint64, int64, error) {
	head := make([]byte, 4)
	if _, err := f.ReadAt(head, 0); err != nil {
		return 0, 0, fmt.Errorf("reading header: %w", err)
	}
	switch binary.LittleEndian.Uint32(head) {
	case 0x464c457f:
		return elf64Vaddr(f, fileOff)
	case 0xfeedfacf:
		return macho64Vaddr(f, fileOff, false)
	case 0xcffaedfe:
		return macho64Vaddr(f, fileOff, true)
	}
	return 0, 0, fmt.Errorf("file offset 0x%x: neither ELF64 nor Mach-O 64: layout changed", fileOff)
}

// elf64Vaddr walks PT_LOAD entries for the one whose file window holds
// fileOff.
func elf64Vaddr(f io.ReaderAt, fileOff int64) (uint64, int64, error) {
	hdr := make([]byte, 64)
	if _, err := f.ReadAt(hdr, 0); err != nil {
		return 0, 0, fmt.Errorf("reading ELF header: %w", err)
	}
	phOff := int64(binary.LittleEndian.Uint64(hdr[0x20:]))
	entSize := binary.LittleEndian.Uint16(hdr[0x36:])
	num := int(binary.LittleEndian.Uint16(hdr[0x38:]))
	if entSize < 56 || num <= 0 || num > 64 {
		return 0, 0, fmt.Errorf("ELF program header table (entsize %d, %d entries): layout changed", entSize, num)
	}
	ent := make([]byte, entSize)
	for i := 0; i < num; i++ {
		if _, err := f.ReadAt(ent, phOff+int64(i)*int64(entSize)); err != nil {
			return 0, 0, fmt.Errorf("reading ELF program header %d: %w", i, err)
		}
		if binary.LittleEndian.Uint32(ent) != 1 {
			continue
		}
		off := int64(binary.LittleEndian.Uint64(ent[8:]))
		vaddr := binary.LittleEndian.Uint64(ent[16:])
		filesz := int64(binary.LittleEndian.Uint64(ent[32:]))
		if off <= fileOff && fileOff < off+filesz {
			return vaddr + uint64(fileOff-off), off + filesz, nil
		}
	}
	return 0, 0, fmt.Errorf("no load segment covers file offset 0x%x: layout changed", fileOff)
}

// macho64Vaddr walks LC_SEGMENT_64 commands for the segment whose file
// window holds fileOff.
func macho64Vaddr(f io.ReaderAt, fileOff int64, swapped bool) (uint64, int64, error) {
	hdr := make([]byte, 32)
	if _, err := f.ReadAt(hdr, 0); err != nil {
		return 0, 0, fmt.Errorf("reading Mach-O header: %w", err)
	}
	u32 := binary.LittleEndian.Uint32
	u64 := binary.LittleEndian.Uint64
	if swapped {
		u32 = binary.BigEndian.Uint32
		u64 = binary.BigEndian.Uint64
	}
	ncmds := int(u32(hdr[16:]))
	cmd := int64(32)
	buf := make([]byte, 72)
	for i := 0; i < ncmds && i < 1024; i++ {
		if _, err := f.ReadAt(buf[:8], cmd); err != nil {
			return 0, 0, fmt.Errorf("reading Mach-O load command %d: %w", i, err)
		}
		size := int64(u32(buf[4:]))
		if size < 8 {
			return 0, 0, fmt.Errorf("Mach-O load command %d of size %d: layout changed", i, size)
		}
		if u32(buf) == 0x19 && size >= 72 {
			if _, err := f.ReadAt(buf, cmd); err != nil {
				return 0, 0, fmt.Errorf("reading Mach-O segment %d: %w", i, err)
			}
			vmAddr := u64(buf[24:])
			off := int64(u64(buf[40:]))
			filesz := int64(u64(buf[48:]))
			if off <= fileOff && fileOff < off+filesz {
				return vmAddr + uint64(fileOff-off), off + filesz, nil
			}
		}
		cmd += size
	}
	return 0, 0, fmt.Errorf("no load segment covers file offset 0x%x: layout changed", fileOff)
}
