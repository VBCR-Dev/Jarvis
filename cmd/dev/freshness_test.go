package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestCheckBuildVerificationFreshnessOnRepoRoot(t *testing.T) {
	if err := checkBuildVerificationFreshness(sourceRoot(t)); err != nil {
		t.Fatalf("checked-in evidence/build-verification.json failed freshness check: %v", err)
	}
}

func TestCheckBuildVerificationFreshnessRejectsDriftAndMissingGusset(t *testing.T) {
	gitCommit := func(t *testing.T, root, message string) string {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if _, err := git(ctx, root, "-c", "user.name=Test", "-c", "user.email=test@example.invalid", "-c", "commit.gpgsign=false", "commit", "-m", message); err != nil {
			t.Fatal(err)
		}
		rev, err := git(ctx, root, "rev-parse", "HEAD")
		if err != nil {
			t.Fatal(err)
		}
		return rev
	}

	commitUTCDate := func(t *testing.T, root, rev string) string {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		unixStr, err := git(ctx, root, "show", "-s", "--format=%ct", rev)
		if err != nil {
			t.Fatal(err)
		}
		sec, err := strconv.ParseInt(unixStr, 10, 64)
		if err != nil {
			t.Fatal(err)
		}
		return time.Unix(sec, 0).UTC().Format("2006-01-02")
	}

	buildFullFiles := func(lockRaw []byte, suffix string) []packageFile {
		lockSum := sha256.Sum256(lockRaw)
		files := make([]packageFile, 0, len(shippedBinaries)+4)
		for _, bin := range shippedBinaries {
			data := []byte("binary:" + bin)
			sum := sha256.Sum256(data)
			files = append(files, packageFile{
				Path:   "build/" + bin + suffix,
				SHA256: hex.EncodeToString(sum[:]),
				Bytes:  int64(len(data)),
			})
		}
		for _, bundle := range []string{"Manvi.bundle", "DevCouncil.bundle", "gusset.bundle"} {
			data := []byte("bundle:" + bundle)
			sum := sha256.Sum256(data)
			files = append(files, packageFile{
				Path:   "build/upstream/" + bundle,
				SHA256: hex.EncodeToString(sum[:]),
				Bytes:  int64(len(data)),
			})
		}
		files = append(files, packageFile{
			Path:   "upstream.lock.json",
			SHA256: hex.EncodeToString(lockSum[:]),
			Bytes:  int64(len(lockRaw)),
		})
		return files
	}

	writeFreshFixture := func(t *testing.T) (string, buildVerification) {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		root := t.TempDir()
		if _, err := git(ctx, root, "init", "-b", "main"); err != nil {
			t.Fatal(err)
		}
		pins := lock{
			SchemaVersion: 1,
			Manvi:         source{URL: "https://github.com/bharathvbcr/Manvi.git", Revision: strings.Repeat("1", 40)},
			DevCouncil:    source{URL: "https://github.com/bharathvbcr/DevCouncil.git", Revision: strings.Repeat("2", 40)},
			Gusset:        source{URL: "https://github.com/bharathvbcr/gusset.git", Revision: strings.Repeat("3", 40)},
		}
		lockRaw, err := json.MarshalIndent(pins, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		lockRaw = append(lockRaw, '\n')
		writeFixture(t, root, "upstream.lock.json", lockRaw)
		if _, err := git(ctx, root, "add", "upstream.lock.json"); err != nil {
			t.Fatal(err)
		}
		rev := gitCommit(t, root, "initial lock")

		manifest := buildVerification{
			SchemaVersion:        1,
			RecordedDate:         commitUTCDate(t, root, rev),
			Platform:             "linux/amd64",
			JarvisSourceRevision: rev,
			Upstream: buildVerificationUpstream{
				Manvi:      pins.Manvi.Revision,
				DevCouncil: pins.DevCouncil.Revision,
				Gusset:     pins.Gusset.Revision,
			},
			Files: buildFullFiles(lockRaw, ""),
		}
		manifestRaw, err := json.MarshalIndent(manifest, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		writeFixture(t, root, "evidence/build-verification.json", manifestRaw)
		// Commit the manifest so HEAD is one commit ahead of jarvis_source_revision,
		// matching the normal post-regeneration repository state.
		if _, err := git(ctx, root, "add", "evidence/build-verification.json"); err != nil {
			t.Fatal(err)
		}
		gitCommit(t, root, "record build verification")
		return root, manifest
	}

	removeFile := func(files []packageFile, path string) []packageFile {
		return slices.DeleteFunc(slices.Clone(files), func(f packageFile) bool { return f.Path == path })
	}

	t.Run("fresh_manifest_passes_and_step_succeeds", func(t *testing.T) {
		root, _ := writeFreshFixture(t)
		steps := testSteps(root, "/m", manviGo, "/d", "/tmp/dc", nil)
		i := slices.IndexFunc(steps, func(s testStep) bool { return s.id == "check-build-verification" })
		if i < 0 {
			t.Fatal("testSteps missing check-build-verification")
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		var out bytes.Buffer
		if err := runSteps(ctx, []testStep{steps[i]}, true, &out, execTestStep); err != nil {
			t.Fatalf("fresh manifest failed check-build-verification step: %v\n%s", err, out.String())
		}
	})

	cases := []struct {
		name   string
		mutate func(*buildVerification)
		want   string
	}{
		{"drifted_manvi", func(m *buildVerification) { m.Upstream.Manvi = strings.Repeat("a", 40) }, "upstream.manvi"},
		{"drifted_devcouncil", func(m *buildVerification) { m.Upstream.DevCouncil = strings.Repeat("b", 40) }, "upstream.devcouncil"},
		{"missing_gusset", func(m *buildVerification) { m.Upstream.Gusset = "" }, "missing upstream.gusset"},
		{"drifted_gusset", func(m *buildVerification) { m.Upstream.Gusset = strings.Repeat("c", 40) }, "upstream.gusset"},
		{
			"stale_lock_sha256",
			func(m *buildVerification) {
				for i := range m.Files {
					if m.Files[i].Path == "upstream.lock.json" {
						m.Files[i].SHA256 = strings.Repeat("f", 64)
					}
				}
			},
			"upstream.lock.json sha256",
		},
		{"missing_lock_file_entry", func(m *buildVerification) { m.Files = nil }, "missing files entry for upstream.lock.json"},
		{"missing_gusset_bundle", func(m *buildVerification) { m.Files = removeFile(m.Files, "build/upstream/gusset.bundle") }, "missing files entry for build/upstream/gusset.bundle"},
		{"missing_shipped_binary", func(m *buildVerification) { m.Files = removeFile(m.Files, "build/dc-compat") }, "missing files entry for build/dc-compat"},
		{"duplicate_file_path", func(m *buildVerification) { m.Files = append(m.Files, m.Files[0]) }, "duplicate files entry"},
		{"invalid_sha256", func(m *buildVerification) { m.Files[0].SHA256 = "not-a-digest" }, "invalid sha256"},
		{"zero_bytes", func(m *buildVerification) { m.Files[0].Bytes = 0 }, "non-positive bytes"},
		{"non_empty_jarvis_source_scope", func(m *buildVerification) { m.JarvisSourceScope = "partial refresh" }, "jarvis_source_scope"},
		{"invalid_jarvis_source_revision", func(m *buildVerification) { m.JarvisSourceRevision = "short" }, "40-hex commit hash"},
		{"invalid_recorded_date", func(m *buildVerification) { m.RecordedDate = "2026/12/31" }, "YYYY-MM-DD"},
		{"mismatched_recorded_date", func(m *buildVerification) { m.RecordedDate = "2020-01-01" }, "UTC commit date"},
		{"non_ancestor_jarvis_source_revision", func(m *buildVerification) { m.JarvisSourceRevision = strings.Repeat("9", 40) }, "not an ancestor of HEAD"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root, manifest := writeFreshFixture(t)
			tc.mutate(&manifest)
			raw, err := json.MarshalIndent(manifest, "", "  ")
			if err != nil {
				t.Fatal(err)
			}
			writeFixture(t, root, "evidence/build-verification.json", raw)
			err = checkBuildVerificationFreshness(root)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("expected error containing %q, got %v", tc.want, err)
			}
		})
	}

	t.Run("stale_jarvis_source_revision_older_than_lockfile_commit", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		root, manifest := writeFreshFixture(t)

		// Update upstream.lock.json in a newer commit while keeping jarvis_source_revision
		// pointing at the earlier commit.
		newPins := lock{
			SchemaVersion: 1,
			Manvi:         source{URL: "https://github.com/bharathvbcr/Manvi.git", Revision: strings.Repeat("a", 40)},
			DevCouncil:    source{URL: "https://github.com/bharathvbcr/DevCouncil.git", Revision: strings.Repeat("2", 40)},
			Gusset:        source{URL: "https://github.com/bharathvbcr/gusset.git", Revision: strings.Repeat("3", 40)},
		}
		lockRaw, err := json.MarshalIndent(newPins, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		lockRaw = append(lockRaw, '\n')
		writeFixture(t, root, "upstream.lock.json", lockRaw)
		if _, err := git(ctx, root, "add", "upstream.lock.json"); err != nil {
			t.Fatal(err)
		}
		gitCommit(t, root, "bump manvi pin")

		manifest.Upstream.Manvi = newPins.Manvi.Revision
		manifest.Files = buildFullFiles(lockRaw, "")
		raw, err := json.MarshalIndent(manifest, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		writeFixture(t, root, "evidence/build-verification.json", raw)
		err = checkBuildVerificationFreshness(root)
		if err == nil || !strings.Contains(err.Error(), "older than upstream.lock.json commit") {
			t.Fatalf("expected error about older jarvis_source_revision, got %v", err)
		}
	})

	t.Run("windows_platform_requires_exe_suffix", func(t *testing.T) {
		root, manifest := writeFreshFixture(t)
		manifest.Platform = "windows/amd64"
		raw, err := json.MarshalIndent(manifest, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		writeFixture(t, root, "evidence/build-verification.json", raw)
		if err := checkBuildVerificationFreshness(root); err == nil || !strings.Contains(err.Error(), "build/jarvis.exe") {
			t.Fatalf("expected missing .exe error for windows manifest, got %v", err)
		}

		for i := range manifest.Files {
			if strings.HasPrefix(manifest.Files[i].Path, "build/") && !strings.HasPrefix(manifest.Files[i].Path, "build/upstream/") {
				manifest.Files[i].Path += ".exe"
			}
		}
		raw, err = json.MarshalIndent(manifest, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		writeFixture(t, root, "evidence/build-verification.json", raw)
		if err := checkBuildVerificationFreshness(root); err != nil {
			t.Fatalf("expected valid windows manifest to pass, got %v", err)
		}
	})

	t.Run("shallow_clone_skips_history_but_enforces_inventory_and_scope", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		origin, manifest := writeFreshFixture(t)
		shallowDir := filepath.Join(t.TempDir(), "shallow")
		if _, err := git(ctx, origin, "clone", "--depth", "1", "file://"+filepath.ToSlash(origin), shallowDir); err != nil {
			t.Fatal(err)
		}
		// In the depth-1 shallow clone, jarvis_source_revision (parent commit) is absent
		// from local history, so history checks are skipped and the valid manifest passes.
		if err := checkBuildVerificationFreshness(shallowDir); err != nil {
			t.Fatalf("expected shallow clone with valid manifest to pass, got %v", err)
		}

		// Inventory and scope checks must still fail in a shallow clone.
		bad := manifest
		bad.Files = removeFile(manifest.Files, "build/upstream/gusset.bundle")
		raw, err := json.MarshalIndent(bad, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		writeFixture(t, shallowDir, "evidence/build-verification.json", raw)
		if err := checkBuildVerificationFreshness(shallowDir); err == nil || !strings.Contains(err.Error(), "gusset.bundle") {
			t.Fatalf("expected shallow clone to reject missing gusset.bundle, got %v", err)
		}
	})
}
