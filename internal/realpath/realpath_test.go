package realpath

import (
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestResolveFollowsLinks(t *testing.T) {
	dir, err := Resolve(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(dir, "Target Folder")
	if err := os.MkdirAll(filepath.Join(target, "sub"), 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link")
	if runtime.GOOS == "windows" {
		// A junction: a symbolic link needs a privilege there.
		if out, err := exec.Command("cmd", "/c", "mklink", "/J", link, target).CombinedOutput(); err != nil {
			t.Fatalf("mklink /J: %v: %s", err, out)
		}
	} else if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(target, "sub")
	if got, err := Resolve(filepath.Join(link, "sub")); err != nil || got != want {
		t.Fatalf("Resolve through a link = %q, %v, want %q", got, err, want)
	}
	if runtime.GOOS == "windows" {
		if got, err := Resolve(strings.ToUpper(want)); err != nil || got != want {
			t.Fatalf("Resolve of another spelling = %q, %v, want %q", got, err, want)
		}
	}
	if _, err := Resolve(filepath.Join(dir, "absent")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("Resolve of an absent path = %v, want not exist", err)
	}
}
