package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"slices"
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
	writeFreshFixture := func(t *testing.T) (string, buildVerification) {
		t.Helper()
		root := t.TempDir()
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
		sum := sha256.Sum256(lockRaw)
		manifest := buildVerification{
			SchemaVersion:        1,
			RecordedDate:         "2026-12-29",
			Platform:             "linux/amd64",
			JarvisSourceRevision: strings.Repeat("4", 40),
			Upstream: buildVerificationUpstream{
				Manvi:      pins.Manvi.Revision,
				DevCouncil: pins.DevCouncil.Revision,
				Gusset:     pins.Gusset.Revision,
			},
			Files: []packageFile{
				{Path: "upstream.lock.json", SHA256: hex.EncodeToString(sum[:]), Bytes: int64(len(lockRaw))},
			},
		}
		manifestRaw, err := json.MarshalIndent(manifest, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		writeFixture(t, root, "evidence/build-verification.json", manifestRaw)
		return root, manifest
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
		{"stale_lock_sha256", func(m *buildVerification) { m.Files[0].SHA256 = strings.Repeat("f", 64) }, "upstream.lock.json sha256"},
		{"missing_lock_file_entry", func(m *buildVerification) { m.Files = nil }, "missing files entry for upstream.lock.json"},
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
}
