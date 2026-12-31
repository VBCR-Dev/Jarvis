package app

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// standInEnv makes the test binary act as another program, so that a test can
// give the product a real executable on every platform. A shell script is not
// one on Windows.
const standInEnv = "JARVIS_TEST_STAND_IN"

// useStandIn is the path of a program that acts as name until t ends.
func useStandIn(t *testing.T, name string) string {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv(standInEnv, name)
	return self
}

func standIn(name string, args []string) int {
	var err error
	switch name {
	case "env":
		fmt.Println(strings.Join(os.Environ(), "\n"))
	case "dcverify":
		err = standInVerifier(args)
	default:
		err = fmt.Errorf("no stand-in is called %q", name)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 3
	}
	return 0
}

// standInVerifier checks a script run's bundle the way dcverify's contract says
// and prints a report that it passed.
func standInVerifier(args []string) error {
	flags := map[string]string{}
	for i := 0; i+1 < len(args); i++ {
		if strings.HasPrefix(args[i], "--") {
			flags[args[i]] = args[i+1]
			i++
		}
	}
	raw, err := os.ReadFile(flags["--bundle"])
	if err != nil {
		return err
	}
	var bundle struct {
		SchemaVersion  int    `json:"schema_version"`
		RunID          string `json:"run_id"`
		ContractSHA256 string `json:"contract_sha256"`
		Artifacts      []struct {
			Path      string `json:"path"`
			SHA256    string `json:"sha256"`
			SizeBytes int    `json:"size_bytes"`
		} `json:"artifacts"`
		Observations []struct {
			Facts map[string]any `json:"facts"`
		} `json:"observations"`
	}
	if err := json.Unmarshal(raw, &bundle); err != nil {
		return err
	}
	if bundle.SchemaVersion != 1 || bundle.RunID == "" || bundle.RunID != flags["--expected-run-id"] {
		return fmt.Errorf("schema %d, run %q", bundle.SchemaVersion, bundle.RunID)
	}
	if len(bundle.Artifacts) != 2 {
		return fmt.Errorf("%d artifacts, want 2", len(bundle.Artifacts))
	}
	for _, art := range bundle.Artifacts {
		data, err := os.ReadFile(filepath.Join(flags["--artifacts-root"], art.Path))
		if err != nil {
			return err
		}
		if digest(data) != art.SHA256 || len(data) != art.SizeBytes {
			return fmt.Errorf("artifact %s is not what the bundle says", art.Path)
		}
	}
	if len(bundle.Observations) == 0 {
		return errors.New("no observations")
	}
	facts := bundle.Observations[0].Facts
	stdout, _ := facts["script.stdout_sha256"].(string)
	if facts["script.exit_code"] != float64(0) || facts["script.sandbox_backend"] != "linux-ns-seccomp" || len(stdout) != 64 {
		return fmt.Errorf("facts = %v", facts)
	}
	return json.NewEncoder(os.Stdout).Encode(map[string]any{
		"ok": true, "evidence_schema_version": 1, "verdict": "passed",
		"contract_sha256": bundle.ContractSHA256, "bundle_sha256": digest(raw),
		"run_id": bundle.RunID, "criteria": []any{}, "issues": []any{},
	})
}
