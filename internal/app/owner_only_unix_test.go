//go:build unix

package app

import (
	"os"
	"testing"
)

// requireOwnerOnly fails unless only the file's owner can read or write it.
func requireOwnerOnly(t *testing.T, path string) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("%s permissions = %o, want 0600", path, perm)
	}
}
