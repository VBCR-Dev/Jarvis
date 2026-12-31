package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/bharathvbcr/Jarvis/internal/childenv"
)

const (
	// compatProtocolVersion is the pinned dc-compat JSON-on-stdio wire version.
	compatProtocolVersion = 1

	// compatManifestDigest is the pinned SHA-256 hex digest of
	// DevCouncil/protocols/schema-versions/v1.json at the DevCouncil revision
	// upstream.lock.json pins. Checked against dc-compat before trusting any
	// compatibility verdict; `dev check-pins` refuses a value that is not the
	// pinned file's, so a pin bump cannot leave it behind.
	compatManifestDigest = "965313279b1bfc099bf6c2d6c2015937877fd7bea0403da897af11dda5af3f52"

	envCompatBinary   = "DC_COMPAT_BINARY"
	compatProbeBudget = 4 * time.Second
	// dc-compat probes the binaries one after another, each within
	// compatProbeBudget, so a check gets that long per binary and this much for
	// itself. One shared budget reported a slow broker as a broken verifier.
	compatCheckOverhead = time.Second
	compatOutputLimit   = 256 << 10

	// CompatProtocolVersion, CompatManifestDigest, and EnvCompatBinary expose
	// the pinned dc-compat contract constants for callers and CLI tests.
	CompatProtocolVersion = compatProtocolVersion
	CompatManifestDigest  = compatManifestDigest
	EnvCompatBinary       = envCompatBinary
)

type compatVersionReply struct {
	OK              bool   `json:"ok"`
	ID              string `json:"id"`
	Component       string `json:"component"`
	Version         string `json:"version"`
	ProtocolVersion int    `json:"protocol_version"`
	ManifestDigest  string `json:"manifest_digest"`
}

// CompatBinaryTarget names one companion binary to probe via dc-compat.
type CompatBinaryTarget struct {
	Name string `json:"name"`
	Path string `json:"path"`
}

type compatCheckRequest struct {
	ProtocolVersion int                  `json:"protocol_version"`
	TimeoutMS       int64                `json:"timeout_ms,omitempty"`
	Binaries        []CompatBinaryTarget `json:"binaries"`
}

// CompatFieldMismatch records a single expected vs reported schema mismatch.
type CompatFieldMismatch struct {
	Field    string `json:"field"`
	Expected any    `json:"expected"`
	Reported any    `json:"reported"`
}

// CompatBinaryResult is the structured compatibility verdict for one binary.
type CompatBinaryResult struct {
	Name          string                `json:"name"`
	Path          string                `json:"path"`
	OK            bool                  `json:"ok"`
	Status        string                `json:"status"`
	Version       string                `json:"version,omitempty"`
	Expected      map[string]any        `json:"expected"`
	Reported      map[string]any        `json:"reported"`
	Mismatches    []CompatFieldMismatch `json:"mismatches"`
	MissingFields []string              `json:"missing_fields"`
	Detail        string                `json:"detail"`
	Remediation   string                `json:"remediation,omitempty"`
}

type compatCheckResponse struct {
	OK              bool                 `json:"ok"`
	ProtocolVersion int                  `json:"protocol_version"`
	ManifestDigest  string               `json:"manifest_digest"`
	VerifierVersion string               `json:"verifier_version"`
	Results         []CompatBinaryResult `json:"results"`
}

// compatOutput keeps at most compatOutputLimit bytes and remembers that more
// was written, so a runaway verifier costs bounded memory and is refused.
type compatOutput struct {
	buf  bytes.Buffer
	over bool
}

func (o *compatOutput) Write(p []byte) (int, error) {
	if room := compatOutputLimit - o.buf.Len(); len(p) > room {
		o.over = true
		o.buf.Write(p[:room])
	} else {
		o.buf.Write(p)
	}
	return len(p), nil
}

// resolveCompatBinary finds dc-compat: the DC_COMPAT_BINARY override, then the
// one `dev build` and the release archive put beside the configured verifier,
// then PATH.
func resolveCompatBinary(verifier string) (string, error) {
	if override := strings.TrimSpace(os.Getenv(envCompatBinary)); override != "" {
		return override, nil
	}
	name := "dc-compat"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	if strings.TrimSpace(verifier) != "" {
		if beside, err := filepath.Abs(filepath.Join(filepath.Dir(verifier), name)); err == nil {
			if info, err := os.Stat(beside); err == nil && info.Mode().IsRegular() {
				return beside, nil
			}
		}
	}
	path, err := exec.LookPath("dc-compat")
	if err != nil {
		return "", fmt.Errorf("shared compatibility verifier `dc-compat` not found beside the verifier or on PATH (expected manifest digest %s); build it with `go run ./cmd/dev build` or install the matching DevCouncil release", compatManifestDigest)
	}
	return path, nil
}

func runCompatCommand(ctx context.Context, budget time.Duration, bin string, stdin []byte, args ...string) ([]byte, error) {
	runCtx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()

	cmd := exec.CommandContext(runCtx, bin, args...)
	cmd.Dir = os.TempDir()
	cmd.Env = childenv.Inherit()
	// A grandchild that kept the output pipe open would otherwise hold Run past
	// the budget.
	cmd.WaitDelay = 2 * time.Second
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	var stdout, stderr compatOutput
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	err := cmd.Run()
	if errors.Is(runCtx.Err(), context.DeadlineExceeded) {
		return nil, fmt.Errorf("`dc-compat %s` timed out (budget %s)", strings.Join(args, " "), budget)
	}
	if err != nil {
		msg := strings.TrimSpace(stderr.buf.String())
		if msg == "" {
			msg = strings.TrimSpace(stdout.buf.String())
		}
		if msg == "" {
			msg = err.Error()
		}
		return nil, fmt.Errorf("`dc-compat %s` failed: %s", strings.Join(args, " "), msg)
	}
	if stdout.over {
		return nil, fmt.Errorf("`dc-compat %s` wrote more than %d bytes", strings.Join(args, " "), compatOutputLimit)
	}
	return bytes.TrimSpace(stdout.buf.Bytes()), nil
}

func verifyCompatVerifier(ctx context.Context, bin string) error {
	raw, err := runCompatCommand(ctx, compatProbeBudget, bin, nil, "--version")
	if err != nil {
		return err
	}
	var reply compatVersionReply
	if err := json.Unmarshal(raw, &reply); err != nil {
		return fmt.Errorf("`dc-compat --version` returned invalid JSON: %v", err)
	}
	if !reply.OK || (reply.ID != "dc-compat" && reply.Component != "dc-compat") {
		return fmt.Errorf("`dc-compat --version` reported unexpected identity %q", reply.ID)
	}
	if reply.ProtocolVersion != compatProtocolVersion {
		return fmt.Errorf("stale `dc-compat` verifier: protocol_version=%d, expected=%d; update dc-compat", reply.ProtocolVersion, compatProtocolVersion)
	}
	if reply.ManifestDigest != compatManifestDigest {
		return fmt.Errorf("stale `dc-compat` verifier: manifest_digest=%q, expected=%q; update dc-compat to match DevCouncil v1.json", reply.ManifestDigest, compatManifestDigest)
	}
	return nil
}

// doctorBudget bounds one jarvis.doctor operation: the three companion binaries
// through dc-compat, the FFI self-test and the live broker probe, each of which
// has a bound of its own inside it. It is the longest a background job may run.
const doctorBudget = 30 * time.Second

// compatBudget bounds one verification of n binaries, the version check
// included.
func compatBudget(n int) time.Duration {
	return time.Duration(n+1)*compatProbeBudget + 2*compatCheckOverhead
}

// verifyBinariesCompat delegates companion binary handshake verification to the
// shared DevCouncil `dc-compat` verifier after checking its protocol version
// and manifest digest. verifier is the configured dcverify path, beside which
// dc-compat is looked for. The reply must answer for exactly the binaries asked
// about, at the paths asked about: anything else is an error, not a verdict.
func verifyBinariesCompat(ctx context.Context, verifier string, targets []CompatBinaryTarget) (map[string]CompatBinaryResult, error) {
	ctx, cancel := context.WithTimeout(ctx, compatBudget(len(targets)))
	defer cancel()
	compatBin, err := resolveCompatBinary(verifier)
	if err != nil {
		return nil, err
	}
	if err := verifyCompatVerifier(ctx, compatBin); err != nil {
		return nil, err
	}

	// dc-compat runs elsewhere, so a relative path would name another file, and
	// a bare name would be looked up on PATH.
	want := make(map[string]string, len(targets))
	asked := make([]CompatBinaryTarget, 0, len(targets))
	for _, target := range targets {
		path := target.Path
		if strings.TrimSpace(path) != "" {
			var err error
			if path, err = filepath.Abs(path); err != nil {
				return nil, fmt.Errorf("resolve %s path: %w", target.Name, err)
			}
		}
		want[target.Name] = path
		asked = append(asked, CompatBinaryTarget{Name: target.Name, Path: path})
	}
	reqBytes, err := json.Marshal(compatCheckRequest{
		ProtocolVersion: compatProtocolVersion,
		TimeoutMS:       int64(compatProbeBudget / time.Millisecond),
		Binaries:        asked,
	})
	if err != nil {
		return nil, fmt.Errorf("marshal dc-compat request: %w", err)
	}

	raw, err := runCompatCommand(ctx, time.Duration(len(asked))*compatProbeBudget+compatCheckOverhead, compatBin, reqBytes, "check")
	if err != nil {
		return nil, err
	}
	var resp compatCheckResponse
	if err := json.Unmarshal(raw, &resp); err != nil {
		return nil, fmt.Errorf("`dc-compat check` returned invalid JSON: %v", err)
	}
	if resp.ProtocolVersion != compatProtocolVersion {
		return nil, fmt.Errorf("stale `dc-compat` response: protocol_version=%d, expected=%d", resp.ProtocolVersion, compatProtocolVersion)
	}
	if resp.ManifestDigest != compatManifestDigest {
		return nil, fmt.Errorf("stale `dc-compat` response: manifest_digest=%q, expected=%q", resp.ManifestDigest, compatManifestDigest)
	}
	results := make(map[string]CompatBinaryResult, len(resp.Results))
	allOK := true
	for _, r := range resp.Results {
		path, known := want[r.Name]
		if !known || r.Path != path {
			return nil, fmt.Errorf("`dc-compat check` answered for %q at %q, which was not asked about", r.Name, r.Path)
		}
		if _, dup := results[r.Name]; dup {
			return nil, fmt.Errorf("`dc-compat check` answered twice for %q", r.Name)
		}
		if r.OK && (r.Status != "compatible" || len(r.Mismatches) > 0 || len(r.MissingFields) > 0) {
			return nil, fmt.Errorf("`dc-compat check` contradicts itself for %q: ok with status %q, %d mismatches and %d missing fields", r.Name, r.Status, len(r.Mismatches), len(r.MissingFields))
		}
		allOK = allOK && r.OK
		results[r.Name] = r
	}
	if len(results) != len(want) {
		return nil, fmt.Errorf("`dc-compat check` answered for %d of %d binaries", len(results), len(want))
	}
	if resp.OK != allOK {
		return nil, fmt.Errorf("`dc-compat check` contradicts itself: ok=%v, but its results say %v", resp.OK, allOK)
	}
	return results, nil
}
