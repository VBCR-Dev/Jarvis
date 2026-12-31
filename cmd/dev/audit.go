package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
)

// rustWorkspaces names every Rust workspace that `dev build` compiles or links
// into Jarvis, so `dev build`, `gussetEnv`, and `dev audit` derive their paths
// from one shared definition and cannot drift.
type rustWorkspaces struct {
	desktop      string
	manviNative  string
	devCouncil   string
	gussetEngine string
	umbrella     string
}

func shippedRustWorkspaces(root, manvi, dc string) rustWorkspaces {
	return rustWorkspaces{
		desktop:      filepath.Join(root, "desktop"),
		manviNative:  filepath.Join(manvi, "native"),
		devCouncil:   filepath.Join(dc, "rust"),
		gussetEngine: filepath.Join(dc, "rust", "gusset-engine"),
		umbrella:     filepath.Join(root, "desktop", "gusset-umbrella"),
	}
}

type auditTarget struct {
	name     string
	lockfile string
}

type auditRunner func(dir, name string, args ...string) error

// auditLockfiles resolves the Cargo.lock files for every shipped Rust
// workspace and verifies each required lockfile exists on disk before any
// `cargo audit` invocation runs. DevCouncil's gusset-engine lockfile and the
// lockfile of Jarvis's own umbrella archive are included when they exist as
// lockfiles distinct from the others; gussetEnv refuses to build without the
// latter.
func auditLockfiles(root, manvi, dc string) ([]auditTarget, error) {
	ws := shippedRustWorkspaces(root, manvi, dc)
	required := []auditTarget{
		{name: "desktop", lockfile: filepath.Join(ws.desktop, "Cargo.lock")},
		{name: "manvi-native", lockfile: filepath.Join(ws.manviNative, "Cargo.lock")},
		{name: "devcouncil-rust", lockfile: filepath.Join(ws.devCouncil, "Cargo.lock")},
	}

	var targets []auditTarget
	var seen []os.FileInfo
	var missing []error

	for _, t := range required {
		info, err := os.Stat(t.lockfile)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				missing = append(missing, fmt.Errorf("%s: missing lockfile %s (run `go run ./cmd/dev bootstrap` if upstreams are not checked out)", t.name, t.lockfile))
			} else {
				missing = append(missing, fmt.Errorf("%s: cannot stat lockfile %s: %w", t.name, t.lockfile, err))
			}
			continue
		}
		if info.IsDir() {
			missing = append(missing, fmt.Errorf("%s: lockfile path %s is a directory", t.name, t.lockfile))
			continue
		}
		targets = append(targets, t)
		seen = append(seen, info)
	}
	if len(missing) > 0 {
		return nil, errors.Join(missing...)
	}

	for _, t := range []auditTarget{
		{name: "devcouncil-gusset-engine", lockfile: filepath.Join(ws.gussetEngine, "Cargo.lock")},
		{name: "jarvis-gusset-umbrella", lockfile: filepath.Join(ws.umbrella, "Cargo.lock")},
	} {
		info, err := os.Stat(t.lockfile)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("%s: cannot stat lockfile %s: %w", t.name, t.lockfile, err)
		}
		if info.IsDir() {
			return nil, fmt.Errorf("%s: lockfile path %s is a directory", t.name, t.lockfile)
		}
		if slices.ContainsFunc(seen, func(prev os.FileInfo) bool { return os.SameFile(prev, info) }) {
			continue
		}
		targets = append(targets, t)
		seen = append(seen, info)
	}
	return targets, nil
}

// runAudit runs `cargo audit` against every shipped Rust lockfile. It fetches
// the advisory database on the first lockfile and passes `--no-fetch` on
// subsequent lockfiles to reuse it within one invocation. All lockfiles are
// checked even if an earlier one fails, and every failure is summarized in the
// returned error.
func runAudit(ctx context.Context, root, manvi, dc string, run auditRunner) error {
	targets, err := auditLockfiles(root, manvi, dc)
	if err != nil {
		return err
	}

	var failures []error
	for i, target := range targets {
		if err := ctx.Err(); err != nil {
			return err
		}
		var args []string
		if i == 0 {
			args = []string{"audit", "--file", target.lockfile}
		} else {
			args = []string{"audit", "--no-fetch", "--file", target.lockfile}
		}
		if err := run(root, "cargo", args...); err != nil {
			failures = append(failures, fmt.Errorf("%s (%s): %w", target.name, target.lockfile, err))
		}
	}
	if len(failures) > 0 {
		return fmt.Errorf("cargo audit failed for %d of %d workspace(s):\n%w", len(failures), len(targets), errors.Join(failures...))
	}
	return nil
}
