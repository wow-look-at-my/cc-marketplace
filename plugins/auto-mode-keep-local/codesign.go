// codesign.go holds codesignAdHoc.

package main

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
)

// codesignAdHoc re-signs a patched Mach-O with an ad-hoc signature, keeping
// the original entitlements and the hardened runtime flag. arm64 macOS kills
// any process whose pages fail signature checks, so a patched binary must
// carry some signature to run.
func codesignAdHoc(path string) error {
	dir, err := os.MkdirTemp("", "auto-mode-keep-local")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	ent := filepath.Join(dir, "entitlements.plist")
	// ":-" prints the embedded entitlements as an XML plist on stdout, the form codesign --entitlements accepts back.
	out, err := exec.Command("codesign", "-d", "--entitlements", ":-", "--", path).Output()
	haveEnt := err == nil && bytes.Contains(out, []byte("<plist"))
	if haveEnt {
		if err := os.WriteFile(ent, out, 0o600); err != nil {
			return err
		}
	}
	args := []string{"--force", "--options", "runtime", "-s", "-"}
	if haveEnt {
		args = append(args, "--entitlements", ent)
	}
	args = append(args, "--", path)
	if out, err := exec.Command("codesign", args...).CombinedOutput(); err != nil {
		return fmt.Errorf("codesign failed: %v: %s", err, out)
	}
	if out, err := exec.Command("codesign", "--verify", "--strict", "--", path).CombinedOutput(); err != nil {
		return fmt.Errorf("codesign verify failed: %v: %s", err, out)
	}
	return nil
}
