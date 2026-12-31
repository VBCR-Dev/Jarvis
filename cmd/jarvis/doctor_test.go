package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/bharathvbcr/Jarvis/internal/app"
	"github.com/bharathvbcr/Manvi/manvi/gussetcheck"
)

func writeExecutableStub(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o700); err != nil {
		t.Fatal(err)
	}
}

func passingProbeJSONForGOOS() string {
	switch runtime.GOOS {
	case "darwin":
		return `{"protocol_version":1,"platform":"macos","accessibility":{"state":"granted"},"screen_capture":{"state":"granted"}}`
	case "windows":
		return `{"protocol_version":1,"platform":"windows","accessibility":{"state":"available"},"screen_capture":{"state":"available"}}`
	default:
		return `{"protocol_version":1,"platform":"linux","session":"x11","accessibility":{"backend":"atspi","state":"enabled"},"screen_capture":{"backend":"x11_get_image","state":"available"}}`
	}
}

func TestRunDoctorFailsExitCodeWhenCoreChecksFailAndWritesJSON(t *testing.T) {
	dir := t.TempDir()
	originalArgs := os.Args
	os.Args = []string{"jarvis", "doctor", "--root", dir}
	t.Cleanup(func() { os.Args = originalArgs })

	raw, err := captureStdout(t, run)
	var exitErr *exitError
	if !errors.As(err, &exitErr) || exitErr.code != exitFailed {
		t.Fatalf("expected exitError(code=%d), got err=%v out=%s", exitFailed, err, string(raw))
	}

	var report doctorReport
	if unmarshalErr := json.Unmarshal(raw, &report); unmarshalErr != nil {
		t.Fatalf("doctor stdout is not valid JSON: %v\n%s", unmarshalErr, string(raw))
	}
	if report.Ready {
		t.Fatalf("expected report.Ready=false, got %+v", report)
	}
	if len(report.Checks) != 6 {
		t.Fatalf("expected 6 checks, got %d", len(report.Checks))
	}
}

func TestRunDoctorPassesWhenCoreChecksPassAndHonorsRequireGemini(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell stub broker")
	}
	dir := t.TempDir()
	brokerPath := filepath.Join(dir, "broker-stub")
	bankPath := filepath.Join(dir, "bank-stub")
	verifierPath := filepath.Join(dir, "verifier-stub")
	compatPath := filepath.Join(dir, "dc-compat-stub")

	probe := passingProbeJSONForGOOS()
	brokerScript := "#!/bin/sh\nif [ \"$1\" = \"probe\" ]; then\n  printf '{\"id\":\"probe\",\"ok\":true,\"result\":%s}\\n' '" + probe + "'\n  exit 0\nfi\nwhile IFS= read -r line; do\n  id=$(printf '%s' \"$line\" | sed -n 's/.*\"id\":\"\\([^\"]*\\)\".*/\\1/p')\n  printf '{\"id\":\"%s\",\"ok\":true,\"result\":%s}\\n' \"$id\" '" + probe + "'\ndone\n"
	bankScript := "#!/bin/sh\nif [ \"$1\" = \"--version\" ]; then\n  printf '%s\\n' '{\"ok\":true,\"id\":\"jarvis-bank\",\"component\":\"jarvis-bank\",\"version\":\"0.2.0\",\"schema_version\":1}'\n  exit 0\nfi\nexit 0\n"
	verifierScript := "#!/bin/sh\nif [ \"$1\" = \"health\" ]; then\n  printf '%s\\n' '{\"ok\":true,\"id\":\"dcverify\",\"component\":\"dc-verify\",\"version\":\"0.2.5\",\"verifier\":\"dc-verify\",\"schema_version\":2,\"evidence_schema_versions\":[1]}'\n  exit 0\nfi\nexit 0\n"
	writeExecutableStub(t, brokerPath, brokerScript)
	writeExecutableStub(t, bankPath, bankScript)
	writeExecutableStub(t, verifierPath, verifierScript)
	compatScript := fmt.Sprintf(`#!/bin/sh
if [ "$1" = "--version" ]; then
  printf '{"ok":true,"id":"dc-compat","component":"dc-compat","version":"0.2.5","protocol_version":%d,"manifest_digest":"%s"}\n'
  exit 0
fi
cat >/dev/null
printf '{"ok":true,"protocol_version":%d,"manifest_digest":"%s","verifier_version":"0.2.5","results":[{"name":"broker","path":"%s","ok":true,"status":"compatible","expected":{"protocol_version":1},"reported":{"protocol_version":1},"mismatches":[],"missing_fields":[],"detail":"ok"},{"name":"bank","path":"%s","ok":true,"status":"compatible","expected":{"schema_version":1},"reported":{"schema_version":1},"mismatches":[],"missing_fields":[],"detail":"ok"},{"name":"verifier","path":"%s","ok":true,"status":"compatible","expected":{"schema_version":2,"evidence_schema_versions":[1]},"reported":{"schema_version":2,"evidence_schema_versions":[1]},"mismatches":[],"missing_fields":[],"detail":"ok"}]}\n'
`, app.CompatProtocolVersion, app.CompatManifestDigest, app.CompatProtocolVersion, app.CompatManifestDigest, brokerPath, bankPath, verifierPath)
	writeExecutableStub(t, compatPath, compatScript)

	t.Setenv(app.EnvCompatBinary, compatPath)
	t.Setenv("GEMINI_API_KEY", "")
	originalArgs := os.Args
	t.Cleanup(func() { os.Args = originalArgs })

	// A Unix build that does not link the engine (CGO_ENABLED=0) is not ready,
	// and that is then the only core check that fails.
	unlinked := gussetcheck.Matcher() == nil && (runtime.GOOS == "linux" || runtime.GOOS == "darwin")
	readyReport := func(raw []byte, err error) doctorReport {
		t.Helper()
		var report doctorReport
		if jsonErr := json.Unmarshal(raw, &report); jsonErr != nil {
			t.Fatalf("invalid JSON: %v\n%s", jsonErr, raw)
		}
		var exitErr *exitError
		if unlinked != (errors.As(err, &exitErr) && exitErr.code == exitFailed) || (!unlinked && err != nil) || report.Ready == unlinked {
			t.Fatalf("unlinked=%v: err=%v ready=%v checks=%+v", unlinked, err, report.Ready, report.Checks)
		}
		for _, check := range report.Checks {
			if check.Scope == app.DiagnosticScopeCore && check.Status == app.DiagnosticStatusFail && check.ID != "gusset" {
				t.Fatalf("unexpected core failure: %+v", check)
			}
		}
		return report
	}

	// 1. Without --require-gemini, a missing Gemini credential fails nothing.
	os.Args = []string{
		"jarvis", "doctor",
		"--root", dir,
		"--broker", brokerPath,
		"--bank", bankPath,
		"--verifier", verifierPath,
	}
	raw, err := captureStdout(t, run)
	report := readyReport(raw, err)
	if report.GeminiConfigured {
		t.Fatalf("expected gemini_configured=false, checks=%+v", report.Checks)
	}

	// 2. With --require-gemini and no GEMINI_API_KEY, doctor writes JSON and exits 1.
	os.Args = []string{
		"jarvis", "doctor",
		"--root", dir,
		"--broker", brokerPath,
		"--bank", bankPath,
		"--verifier", verifierPath,
		"--require-gemini",
	}
	raw, err = captureStdout(t, run)
	var exitErr *exitError
	if !errors.As(err, &exitErr) || exitErr.code != exitFailed {
		t.Fatalf("expected exitError(code=%d) with --require-gemini, got err=%v out=%s", exitFailed, err, string(raw))
	}
	var gatedReport doctorReport
	if err := json.Unmarshal(raw, &gatedReport); err != nil {
		t.Fatalf("invalid JSON with --require-gemini: %v\n%s", err, string(raw))
	}
	if gatedReport.GeminiConfigured {
		t.Fatalf("expected gemini_configured=false, got true")
	}

	// 3. With --require-gemini and GEMINI_API_KEY set, that gate passes.
	t.Setenv("GEMINI_API_KEY", "test-gemini-key-1234567890")
	raw, err = captureStdout(t, run)
	if configured := readyReport(raw, err); !configured.GeminiConfigured {
		t.Fatal("expected gemini_configured=true with GEMINI_API_KEY set")
	}
}

func TestRequireGeminiRejectedOnOtherCommands(t *testing.T) {
	originalArgs := os.Args
	os.Args = []string{"jarvis", "catalog", "--root", t.TempDir(), "--require-gemini"}
	t.Cleanup(func() { os.Args = originalArgs })

	err := run()
	var exitErr *exitError
	if !errors.As(err, &exitErr) || exitErr.code != exitUsage {
		t.Fatalf("expected exitUsage for --require-gemini on catalog, got %v", err)
	}
}
