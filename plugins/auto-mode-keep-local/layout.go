// layout.go holds applier.

package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"runtime"
)

// layout is one resolved patch site in a CLI binary.
type readWriterAt interface {
	io.ReaderAt
	io.WriterAt
}

type applier interface {
	apply(w readWriterAt) error
	Describe() string
}

// inspect opens the CLI binary and reports its state: "patchable" (with the
// action), "patched", or an error naming the anchor that did not resolve.
func inspect(path string) (string, applier, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", nil, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return "", nil, err
	}
	size := st.Size()
	if size < 1<<20 {
		return "", nil, fmt.Errorf("%s is %d bytes: not a Claude Code CLI binary", path, size)
	}
	lay, err := findAOT(f, size)
	if err != nil {
		return "", nil, err
	}
	if lay != nil {
		act, err := analyzeAOT(f, lay, denyAllLiteral, keepLocalLiteral)
		if errors.Is(err, errAlreadyPatched) {
			return "patched", nil, nil
		}
		if err != nil {
			return "", nil, err
		}
		return "patchable", act, nil
	}
	img, err := os.ReadFile(path)
	if err != nil {
		return "", nil, err
	}
	act, err := analyzeJSBytes(img)
	if errors.Is(err, errAlreadyPatched) {
		return "patched", nil, nil
	}
	if err != nil {
		return "", nil, err
	}
	if act == nil {
		return "", nil, fmt.Errorf("%s carries neither a %s payload nor the plaintext mode function: layout changed", path, aotMagic)
	}
	return "patchable", act, nil
}

// patchFile rewrites the CLI binary at path atomically. A staged copy is
// patched, re-signed when it is a Mach-O, then renamed over the original so a
// running process keeps the inode. The next exec sees the patch. The resolved
// applier comes back for the live-memory follow-up, including when the staged
// write fails: a read-only filesystem blocks the file. The caller can still
// live-patch the process. It is nil when the binary was already patched.
func patchFile(path string) (string, applier, error) {
	status, act, err := inspect(path)
	if err != nil {
		return "", nil, err
	}
	if status == "patched" {
		return "already-patched", nil, nil
	}
	orig, err := os.Stat(path)
	if err != nil {
		return "", act, err
	}
	stage := path + ".akl-stage"
	src, err := os.Open(path)
	if err != nil {
		return "", act, err
	}
	dst, err := os.OpenFile(stage, os.O_CREATE|os.O_TRUNC|os.O_RDWR, orig.Mode().Perm())
	if err != nil {
		src.Close()
		return "", act, err
	}
	if _, err := dst.ReadFrom(src); err != nil {
		src.Close()
		dst.Close()
		os.Remove(stage)
		return "", act, err
	}
	src.Close()
	if err := act.apply(dst); err != nil {
		dst.Close()
		os.Remove(stage)
		return "", act, err
	}
	if err := dst.Close(); err != nil {
		os.Remove(stage)
		return "", act, err
	}
	if err := resignIfNeeded(stage); err != nil {
		os.Remove(stage)
		return "", act, err
	}
	if err := os.Rename(stage, path); err != nil {
		os.Remove(stage)
		return "", act, err
	}
	return "patched-now", act, nil
}

// resignIfNeeded re-signs a patched Mach-O ad-hoc, keeping the original
// entitlements and the hardened runtime. An ELF needs nothing.
func resignIfNeeded(path string) error {
	head := make([]byte, 4)
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	_, err = f.Read(head)
	f.Close()
	if err != nil {
		return err
	}
	if !isMachO(head) {
		return nil
	}
	if runtime.GOOS != "darwin" {
		return nil
	}
	return codesignAdHoc(path)
}

func isMachO(head []byte) bool {
	if len(head) < 4 {
		return false
	}
	switch {
	case head[0] == 0xcf && head[1] == 0xfa && head[2] == 0xed && head[3] == 0xfe:
		return true
	case head[0] == 0xce && head[1] == 0xfa && head[2] == 0xed && head[3] == 0xfe:
		return true
	case head[0] == 0xfe && head[1] == 0xed && head[2] == 0xfa && head[3] == 0xcf:
		return true
	}
	return false
}
