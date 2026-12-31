package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"
)

// isolateManvi checks the Manvi checkout's HEAD out into a new directory under
// the user cache directory and returns its root, with a cleanup that removes
// it. Every step that runs Manvi's own Go tests runs there.
//
// Manvi's tests cannot run in place. `dev workspace` writes Jarvis's go.work,
// and that file encloses .local/upstream: Manvi's affected-tests gate starts
// `go test` for a throwaway module it creates beside its own sources, inside a
// sandbox whose environment is an allowlist without GOWORK, so go finds
// Jarvis's go.work by walking up and refuses a module it does not list.
// GOWORK=off on the step cannot reach that child; only a directory with no
// go.work above it can. The directory is not under the system temporary
// directory because the same sandbox hides /tmp.
//
// What runs is exactly the checkout's HEAD. A checkout with local changes is
// refused: testing HEAD instead would report on code other than what is there.
// HEAD need not be the pin (`dev gusset` runs against working checkouts); the
// revision is written to log.
func isolateManvi(ctx context.Context, manvi, dc, gusset string, log io.Writer) (root string, cleanup func() error, err error) {
	head, err := git(ctx, manvi, "rev-parse", "HEAD")
	if err != nil {
		return "", nil, fmt.Errorf("Manvi checkout: %w", err)
	}
	dirty, err := git(ctx, manvi, "status", "--porcelain", "--untracked-files=normal")
	if err != nil {
		return "", nil, fmt.Errorf("Manvi checkout: %w", err)
	}
	if dirty != "" {
		return "", nil, fmt.Errorf("Manvi checkout %s has local changes, and its Go tests run from a clean copy of its HEAD; commit them there first:\n%s", manvi, dirty)
	}
	cache, err := os.UserCacheDir()
	if err != nil {
		return "", nil, fmt.Errorf("no user cache directory for the isolated Manvi checkout: %w", err)
	}
	base := filepath.Join(cache, "jarvis", "manvi-test")
	if err := os.MkdirAll(base, 0o700); err != nil {
		return "", nil, err
	}
	dir, err := os.MkdirTemp(base, "run-")
	if err != nil {
		return "", nil, err
	}
	cleanup = func() error { return removeIsolated(dir) }
	defer func() {
		if err != nil {
			err = errors.Join(err, cleanup())
			root, cleanup = "", nil
		}
	}()
	// A symlinked cache directory would hide an enclosing go.work from the walk.
	real, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return "", cleanup, err
	}
	if work := enclosingGoWork(real); work != "" {
		return "", cleanup, fmt.Errorf("%s encloses the user cache directory, so Manvi's nested test modules would resolve against it", work)
	}
	root = filepath.Join(real, "Manvi")
	// --shared borrows the checkout's objects, so this copies no history. The
	// line-ending override keeps Windows' autocrlf from rewriting fixtures.
	if _, err = git(ctx, real, "clone", "--quiet", "--shared", "--no-checkout", "-c", "core.autocrlf=false", manvi, root); err != nil {
		return "", cleanup, err
	}
	if _, err = git(ctx, root, "checkout", "--quiet", "--detach", head); err != nil {
		return "", cleanup, err
	}
	// Manvi's crates/ are links to ../DevCouncil/rust, so the sibling has to be
	// beside this copy too.
	for _, sibling := range []struct{ name, path string }{{"DevCouncil", dc}, {"gusset", gusset}} {
		if err = linkDir(ctx, sibling.path, filepath.Join(real, sibling.name)); err != nil {
			return "", cleanup, fmt.Errorf("link %s beside the isolated Manvi checkout: %w", sibling.name, err)
		}
	}
	if err = repairCrateLinks(ctx, root); err != nil {
		return "", cleanup, err
	}
	fmt.Fprintf(log, "dev: Manvi's Go tests run from %s, a copy of %s at %s\n", root, manvi, head)
	if runtime.GOOS == "linux" && strings.HasPrefix(root, "/tmp/") {
		fmt.Fprintln(log, "dev: note: the user cache directory is under /tmp, which Manvi's sandbox hides; its sandboxed tests may fail there (set XDG_CACHE_HOME)")
	}
	for _, note := range moduleCheckoutNotes(ctx, root, dc, gusset) {
		fmt.Fprintln(log, "dev: note:", note)
	}
	return root, cleanup, nil
}

// isolatedManviEnv is the environment of a Go step in the isolated checkout.
// GOWORK=off resolves DevCouncil and gusset as Manvi ships them, from its
// go.mod. The target directory stays the original checkout's, so the Rust
// binaries Manvi's tests build are not compiled cold on every run.
func isolatedManviEnv(manvi string) []string {
	env := []string{"GOWORK=off"}
	if os.Getenv("CARGO_TARGET_DIR") == "" {
		env = append(env, "CARGO_TARGET_DIR="+filepath.Join(manvi, "crates", "target"))
	}
	return env
}

// removeIsolated deletes the copy. A test process that was just stopped can
// hold a file open for a moment on Windows, hence the short retry.
func removeIsolated(dir string) error {
	var err error
	for range 10 {
		if err = os.RemoveAll(dir); err == nil {
			return nil
		}
		time.Sleep(200 * time.Millisecond)
	}
	return fmt.Errorf("remove isolated Manvi checkout: %w", err)
}

// enclosingGoWork returns the go.work file in dir or an ancestor, or "".
func enclosingGoWork(dir string) string {
	for {
		path := filepath.Join(dir, "go.work")
		if info, err := os.Stat(path); err == nil && !info.IsDir() {
			return path
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return ""
		}
		dir = parent
	}
}

// linkDir makes link refer to the directory target. Creating a symlink needs a
// privilege on Windows that a junction does not.
func linkDir(ctx context.Context, target, link string) error {
	info, err := os.Stat(target)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("%s is not a directory", target)
	}
	if runtime.GOOS != "windows" {
		return os.Symlink(target, link)
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "cmd", "/c", "mklink", "/J", link, target).CombinedOutput()
	if err != nil {
		return fmt.Errorf("mklink /J %s %s: %w: %s", link, target, err, strings.TrimSpace(string(out)))
	}
	return nil
}

// repairCrateLinks replaces each of Manvi's crates/ links that Git could not
// create as a link to a directory. Git for Windows writes a symlink as a text
// file (core.symlinks=false), and cargo then loads the workspace without that
// member. Elsewhere every entry already is a directory and nothing changes.
func repairCrateLinks(ctx context.Context, root string) error {
	out, err := gitStdout(ctx, root, "ls-files", "-s", "-z", "--", "crates")
	if err != nil {
		return err
	}
	for _, entry := range strings.Split(string(out), "\x00") {
		meta, rel, ok := strings.Cut(entry, "\t")
		fields := strings.Fields(meta)
		if !ok || len(fields) != 3 || fields[0] != "120000" {
			continue
		}
		path := filepath.Join(root, filepath.FromSlash(rel))
		if info, err := os.Stat(path); err == nil && info.IsDir() {
			continue
		}
		target, err := git(ctx, root, "cat-file", "-p", fields[1])
		if err != nil {
			return err
		}
		if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		if err := linkDir(ctx, filepath.Join(filepath.Dir(path), filepath.FromSlash(target)), path); err != nil {
			return fmt.Errorf("Manvi crate link %s: %w", rel, err)
		}
	}
	return nil
}

// moduleCheckoutNotes names each sibling checkout that Manvi's go.mod does not
// describe. The isolated Go tests compile the version go.mod requires, so a
// DevCouncil or gusset checkout that differs is not what they cover.
func moduleCheckoutNotes(ctx context.Context, manvi, dc, gusset string) []string {
	raw, err := os.ReadFile(filepath.Join(manvi, "manvi", "go.mod"))
	if err != nil {
		return []string{fmt.Sprintf("Manvi's go.mod is unreadable: %v", err)}
	}
	var notes []string
	for _, module := range []struct{ name, path, checkout string }{
		{"DevCouncil", "github.com/bharathvbcr/DevCouncil/backend/go_orchestrator", dc},
		{"gusset", "github.com/bharathvbcr/gusset", gusset},
	} {
		version := requiredVersion(string(raw), module.path)
		if version == "" {
			notes = append(notes, fmt.Sprintf("Manvi's go.mod does not require %s", module.path))
			continue
		}
		head, err := git(ctx, module.checkout, "rev-parse", "HEAD")
		if err != nil {
			notes = append(notes, fmt.Sprintf("%s checkout %s: revision unknown", module.name, module.checkout))
			continue
		}
		commit := version[strings.LastIndex(version, "-")+1:]
		if len(commit) != 12 || !strings.HasPrefix(head, commit) {
			notes = append(notes, fmt.Sprintf("Manvi's Go tests compile %s %s from its go.mod, not the checkout at %s", module.name, version, head))
			continue
		}
		if dirty, err := git(ctx, module.checkout, "status", "--porcelain", "--untracked-files=no"); err != nil || dirty != "" {
			notes = append(notes, fmt.Sprintf("Manvi's Go tests compile %s %s from its go.mod, not the local changes in %s", module.name, version, module.checkout))
		}
	}
	return notes
}

// requiredVersion returns the version go.mod requires of module, in either the
// single-line or the block form, or "".
func requiredVersion(gomod, module string) string {
	for _, line := range strings.Split(gomod, "\n") {
		line, _, _ = strings.Cut(line, "//")
		fields := strings.Fields(line)
		if len(fields) > 0 && fields[0] == "require" {
			fields = slices.Delete(fields, 0, 1)
		}
		if len(fields) >= 2 && fields[0] == module {
			return fields[1]
		}
	}
	return ""
}
