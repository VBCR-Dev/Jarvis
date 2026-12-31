package main

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestCheckCompatDigestRefusesAManifestTheHostWasNotWrittenAgainst(t *testing.T) {
	root, dc := t.TempDir(), t.TempDir()
	digest := writeCompatFixture(t, root)
	writeFixture(t, dc, "protocols/schema-versions/v1.json", []byte(fixtureSchemaManifest))
	if err := checkCompatDigest(root, dc); err != nil {
		t.Fatalf("matching manifest refused: %v", err)
	}
	writeFixture(t, dc, "protocols/schema-versions/v1.json", []byte(fixtureSchemaManifest+" "))
	if err := checkCompatDigest(root, dc); err == nil || !strings.Contains(err.Error(), digest) {
		t.Fatalf("a changed manifest = %v, want a refusal naming %s", err, digest)
	}
	writeFixture(t, root, "internal/app/compat.go", []byte("package app\n"))
	if err := checkCompatDigest(root, dc); err == nil || !strings.Contains(err.Error(), "does not define") {
		t.Fatalf("a host without the constant = %v", err)
	}
}

// The pattern must keep matching the real source, not only the fixture's.
func TestHostCompatDigestReadsTheRealHost(t *testing.T) {
	if _, err := hostCompatDigest(sourceRoot(t)); err != nil {
		t.Fatal(err)
	}
}

func TestCheckBuiltCompanionsRefusesWhatDoctorWouldRefuse(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell stub")
	}
	root := t.TempDir()
	digest := writeCompatFixture(t, root)
	reply := func(ok, digest, results string) string {
		return `{"ok":` + ok + `,"manifest_digest":"` + digest + `","results":[` + results + `]}`
	}
	all := `{"name":"broker","ok":true},{"name":"bank","ok":true},{"name":"verifier","ok":true}`
	for _, tc := range []struct{ name, reply, want string }{
		{"compatible", reply("true", digest, all), ""},
		{"stale broker", reply("false", digest, `{"name":"broker","ok":false,"detail":"protocol_version reported 0"},{"name":"bank","ok":true},{"name":"verifier","ok":true}`), "protocol_version reported 0"},
		{"other manifest", reply("true", strings.Repeat("0", 64), all), "the host expects"},
		{"one unanswered", reply("true", digest, `{"name":"broker","ok":true}`), "did not vouch"},
		{"not JSON", "nope", "reply"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stub := filepath.Join(root, "build", "dc-compat")
			writeFixture(t, root, "build/dc-compat", []byte("#!/bin/sh\ncat >/dev/null\nprintf '%s' '"+tc.reply+"'\n"))
			if err := os.Chmod(stub, 0o700); err != nil {
				t.Fatal(err)
			}
			err := checkBuiltCompanions(context.Background(), root, "")
			if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
				t.Fatalf("checkBuiltCompanions() = %v, want %q", err, tc.want)
			}
		})
	}
}
