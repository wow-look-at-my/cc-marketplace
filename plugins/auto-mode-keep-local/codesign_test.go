package main

import (
	"errors"
	"os"
	"testing"

	"github.com/stretchr/testify/require"
)

// withCodesignFakes swaps the codesign seams for the duration of fn.
func withCodesignFakes(t *testing.T, output func(...string) ([]byte, error), run func(...string) ([]byte, error)) {
	t.Helper()
	so, sr := codesignOutput, codesignRun
	codesignOutput, codesignRun = output, run
	t.Cleanup(func() { codesignOutput, codesignRun = so, sr })
}

func TestCodesignAdHocKeepsEntitlements(t *testing.T) {
	var calls [][]string
	var entSeen string
	withCodesignFakes(t,
		func(args ...string) ([]byte, error) {
			calls = append(calls, args)
			return []byte(`<?xml version="1.0"?><plist version="1.0"><dict/></plist>`), nil
		},
		func(args ...string) ([]byte, error) {
			calls = append(calls, args)
			for k, a := range args {
				if a == "--entitlements" && k+1 < len(args) {
					b, err := os.ReadFile(args[k+1])
					require.NoError(t, err)
					entSeen = string(b)
				}
			}
			return nil, nil
		})
	require.NoError(t, codesignAdHoc("/bin/claude"))
	require.Len(t, calls, 3)
	require.Equal(t, []string{"-d", "--entitlements", ":-", "--", "/bin/claude"}, calls[0])
	require.Equal(t, "--force", calls[1][0])
	require.Contains(t, calls[1], "--options")
	require.Contains(t, calls[1], "runtime")
	require.Contains(t, calls[1], "--entitlements")
	require.Contains(t, entSeen, "<plist") // the file was readable while the patcher held it
	require.Equal(t, "/bin/claude", calls[1][len(calls[1])-1])
	require.Equal(t, "--verify", calls[2][0])
}

func TestCodesignAdHocNoEntitlementsSignsPlain(t *testing.T) {
	var calls [][]string
	withCodesignFakes(t,
		func(...string) ([]byte, error) { return nil, errors.New("code object has no entitlements") },
		func(args ...string) ([]byte, error) { calls = append(calls, args); return nil, nil })
	require.NoError(t, codesignAdHoc("/x"))
	require.Len(t, calls, 2)
	require.NotContains(t, calls[0], "--entitlements")
}

func TestCodesignAdHocSignFailure(t *testing.T) {
	withCodesignFakes(t,
		func(...string) ([]byte, error) { return nil, errors.New("none") },
		func(args ...string) ([]byte, error) {
			if args[0] == "--force" {
				return []byte("internal error"), errors.New("exit 1")
			}
			return nil, nil
		})
	err := codesignAdHoc("/x")
	require.ErrorContains(t, err, "codesign failed")
}

func TestCodesignAdHocVerifyFailure(t *testing.T) {
	withCodesignFakes(t,
		func(...string) ([]byte, error) { return []byte("<plist/>"), nil },
		func(args ...string) ([]byte, error) {
			if args[0] == "--verify" {
				return []byte("invalid signature"), errors.New("exit 1")
			}
			return nil, nil
		})
	err := codesignAdHoc("/x")
	require.ErrorContains(t, err, "codesign verify failed")
}
