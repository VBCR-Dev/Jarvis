package app

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// compatStub writes a dc-compat that reports the pinned contract and answers
// check with reply.
func compatStub(t *testing.T, dir, reply string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell stubs require unix")
	}
	if err := os.WriteFile(filepath.Join(dir, "reply.json"), []byte(reply), 0o600); err != nil {
		t.Fatal(err)
	}
	return writeJarvisStub(t, dir, "dc-compat", fmt.Sprintf(`
if [ "$1" = "--version" ]; then
  printf '{"ok":true,"id":"dc-compat","protocol_version":%d,"manifest_digest":"%s"}\n'
  exit 0
fi
cat >'%s'
cat '%s'`, compatProtocolVersion, compatManifestDigest, filepath.Join(dir, "request.json"), filepath.Join(dir, "reply.json")))
}

func compatReply(ok bool, results ...string) string {
	return fmt.Sprintf(`{"ok":%v,"protocol_version":%d,"manifest_digest":%q,"results":[%s]}`, ok, compatProtocolVersion, compatManifestDigest, strings.Join(results, ","))
}

func compatResult(name, path string, ok bool, status string) string {
	return fmt.Sprintf(`{"name":%q,"path":%q,"ok":%v,"status":%q,"mismatches":[],"missing_fields":[]}`, name, path, ok, status)
}

// A verdict counts only when it answers for exactly what was asked and does
// not contradict itself. Each of these replies would otherwise read as a pass
// for a binary nobody checked.
func TestCompatReplyMustAnswerExactlyWhatWasAsked(t *testing.T) {
	broker, bank := "/x/manvi-desktop", "/x/jarvis-bank"
	targets := []CompatBinaryTarget{{"broker", broker}, {"bank", bank}}
	good := []string{compatResult("broker", broker, true, "compatible"), compatResult("bank", bank, true, "compatible")}
	for _, tc := range []struct{ name, reply, want string }{
		{"complete", compatReply(true, good...), ""},
		{"one refused", compatReply(false, good[0], compatResult("bank", bank, false, "stale")), ""},
		{"missing binary", compatReply(true, good[0]), "answered for 1 of 2"},
		{"other path", compatReply(true, good[0], compatResult("bank", "/elsewhere/jarvis-bank", true, "compatible")), "not asked about"},
		{"other binary", compatReply(true, append(good, compatResult("dcgrep", "/x/dcgrep", true, "compatible"))...), "not asked about"},
		{"twice", compatReply(true, append(good, good[1])...), "twice"},
		{"ok but stale", compatReply(true, good[0], compatResult("bank", bank, true, "stale")), "contradicts itself"},
		{"ok with a missing field", compatReply(true, good[0], strings.Replace(good[1], `"missing_fields":[]`, `"missing_fields":["schema_version"]`, 1)), "contradicts itself"},
		{"overall ok over a refusal", compatReply(true, good[0], compatResult("bank", bank, false, "stale")), "contradicts itself"},
		{"no results", compatReply(true), "answered for 0 of 2"},
		{"too long", compatReply(true, good...) + strings.Repeat(" ", compatOutputLimit), "wrote more than"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(envCompatBinary, compatStub(t, t.TempDir(), tc.reply))
			results, err := verifyBinariesCompat(t.Context(), "", targets)
			if tc.want == "" {
				if err != nil || len(results) != 2 || !results["broker"].OK {
					t.Fatalf("verifyBinariesCompat() = %+v, %v", results, err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) || results != nil {
				t.Fatalf("verifyBinariesCompat() = %+v, %v, want an error containing %q", results, err, tc.want)
			}
		})
	}
}

// dc-compat runs from a neutral directory, so what it is asked about must not
// depend on the working directory or on PATH.
func TestCompatIsAskedAboutAbsolutePaths(t *testing.T) {
	dir := t.TempDir()
	stub := compatStub(t, dir, compatReply(true))
	t.Setenv(envCompatBinary, stub)
	_, _ = verifyBinariesCompat(t.Context(), "", []CompatBinaryTarget{{"broker", "manvi-desktop"}, {"bank", ""}})
	raw, err := os.ReadFile(filepath.Join(dir, "request.json"))
	if err != nil {
		t.Fatal(err)
	}
	var req compatCheckRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		t.Fatal(err)
	}
	if len(req.Binaries) != 2 || !filepath.IsAbs(req.Binaries[0].Path) || req.Binaries[1].Path != "" {
		t.Fatalf("asked about %+v, want an absolute broker path and the unset bank path left empty", req.Binaries)
	}
}

// `dev build` and the archives put dc-compat beside dcverify, so doctor works
// from a build directory that is on nobody's PATH.
func TestResolveCompatBinaryOrder(t *testing.T) {
	name := "dc-compat"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	build, onPath := t.TempDir(), t.TempDir()
	verifier := filepath.Join(build, "dcverify")
	beside := filepath.Join(build, name)
	installed := filepath.Join(onPath, name)
	t.Setenv("PATH", onPath)
	t.Setenv(envCompatBinary, "")
	if _, err := resolveCompatBinary(verifier); err == nil || !strings.Contains(err.Error(), compatManifestDigest) {
		t.Fatalf("no dc-compat anywhere = %v, want an error naming the expected digest", err)
	}
	if err := os.WriteFile(installed, []byte("x"), 0o700); err != nil {
		t.Fatal(err)
	}
	if got, err := resolveCompatBinary(verifier); err != nil || got != installed {
		t.Fatalf("resolveCompatBinary() = %q, %v, want %q from PATH", got, err, installed)
	}
	// A directory of that name is not the binary.
	if err := os.Mkdir(beside, 0o700); err != nil {
		t.Fatal(err)
	}
	if got, err := resolveCompatBinary(verifier); err != nil || got != installed {
		t.Fatalf("resolveCompatBinary() beside a directory = %q, %v, want %q", got, err, installed)
	}
	if err := os.Remove(beside); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(beside, []byte("x"), 0o700); err != nil {
		t.Fatal(err)
	}
	if got, err := resolveCompatBinary(verifier); err != nil || got != beside {
		t.Fatalf("resolveCompatBinary() = %q, %v, want %q beside the verifier", got, err, beside)
	}
	t.Setenv(envCompatBinary, "/override/dc-compat")
	if got, err := resolveCompatBinary(verifier); err != nil || got != "/override/dc-compat" {
		t.Fatalf("resolveCompatBinary() = %q, %v, want the override", got, err)
	}
}

func TestCompatCommandStopsAtItsBudget(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell stubs require unix")
	}
	// The background sleep keeps the output pipe open after the kill.
	stub := writeJarvisStub(t, t.TempDir(), "dc-compat", "sleep 20 &\nsleep 20")
	start := time.Now()
	_, err := runCompatCommand(context.Background(), 200*time.Millisecond, stub, nil, "check")
	if err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("runCompatCommand() = %v, want a timeout", err)
	}
	if took := time.Since(start); took > 10*time.Second {
		t.Fatalf("a hung verifier held doctor for %s", took)
	}
}

// The operation's own bound must cover the bounds inside it, or doctor reports
// a cancelled job instead of which binary was slow.
func TestDoctorBudgetCoversTheChecksInsideIt(t *testing.T) {
	if inside := compatBudget(3) + 5*time.Second + 5*time.Second; doctorBudget < inside {
		t.Fatalf("doctorBudget %s is less than the %s its checks may take", doctorBudget, inside)
	}
}
