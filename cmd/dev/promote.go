package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

var reGoRequireLine = regexp.MustCompile(`^(\s*(?:require\s+)?)(github\.com/bharathvbcr/\S+)(\s+)(\S+)(.*)$`)

type promoteTrainOptions struct {
	Root            string
	ManifestPath    string
	LocalWorkspace  string
	SkipPaused      bool
	SkipTidy        bool
	AncestryChecker AncestryChecker
	Now             func() time.Time
	Out             io.Writer
}

type promoteTrainResult struct {
	TrainID string
	Skipped bool
	Reason  string
	Changed bool
}

// promoteTrain updates upstream.lock.json, go.mod (all github.com/bharathvbcr
// modules including indirect sub-modules), go.sum (via `go mod tidy`), and
// evidence/build-verification.json to match an active DevCouncil release-train
// manifest after verifying every upstream commit is an ancestor of its default
// branch.
func promoteTrain(ctx context.Context, opts promoteTrainOptions) (promoteTrainResult, error) {
	if opts.ManifestPath == "" {
		return promoteTrainResult{}, errors.New("promote-train requires --manifest")
	}
	raw, err := os.ReadFile(opts.ManifestPath)
	if err != nil {
		return promoteTrainResult{}, fmt.Errorf("read manifest: %w", err)
	}
	var manifest trainManifest
	if err := json.Unmarshal(raw, &manifest); err != nil {
		return promoteTrainResult{}, fmt.Errorf("parse manifest %s: %w", opts.ManifestPath, err)
	}
	res := promoteTrainResult{TrainID: manifest.TrainID}
	if manifest.Paused {
		reason := manifest.PauseReason
		if reason == "" {
			reason = "release-train.json has paused=true"
		}
		if opts.SkipPaused {
			res.Skipped = true
			res.Reason = reason
			return res, nil
		}
		return res, fmt.Errorf("release train %q is paused: %s", manifest.TrainID, reason)
	}

	requiredUpstreams := []string{"DevCouncil", "Manvi", "gusset"}
	targetPins := make(map[string]string, len(requiredUpstreams))
	targetPseudos := make(map[string]string, len(requiredUpstreams))
	for _, name := range requiredUpstreams {
		up, ok := manifest.Upstreams[name]
		if !ok {
			return res, fmt.Errorf("manifest missing upstream %q", name)
		}
		if !reSHA40.MatchString(up.Commit) {
			return res, fmt.Errorf("manifest upstream %s commit %q is not a 40-char lowercase SHA", name, up.Commit)
		}
		pm := rePseudoCommit12.FindStringSubmatch(up.PseudoVersion)
		if pm == nil || !strings.HasPrefix(up.Commit, pm[1]) {
			return res, fmt.Errorf("manifest upstream %s pseudo_version %q does not match commit %s", name, up.PseudoVersion, up.Commit)
		}
		targetPins[name] = up.Commit
		targetPseudos[name] = up.PseudoVersion
	}

	ancestryProblems := verifyPinnedAncestry(ctx, requiredUpstreams, targetPins, &manifest, pinParityOptions{
		LocalWorkspace:  opts.LocalWorkspace,
		AncestryChecker: opts.AncestryChecker,
	})
	if len(ancestryProblems) > 0 {
		return res, errors.New(strings.Join(ancestryProblems, "; "))
	}

	lockPath := filepath.Join(opts.Root, "upstream.lock.json")
	lockBefore, err := os.ReadFile(lockPath)
	if err != nil {
		return res, fmt.Errorf("read upstream.lock.json: %w", err)
	}
	var pins lock
	if err := json.Unmarshal(lockBefore, &pins); err != nil {
		return res, fmt.Errorf("parse upstream.lock.json: %w", err)
	}
	pins.DevCouncil.Revision = targetPins["DevCouncil"]
	pins.Manvi.Revision = targetPins["Manvi"]
	pins.Gusset.Revision = targetPins["gusset"]
	lockAfter, err := json.MarshalIndent(pins, "", "  ")
	if err != nil {
		return res, fmt.Errorf("encode upstream.lock.json: %w", err)
	}
	lockAfter = append(lockAfter, '\n')
	if !bytes.Equal(lockBefore, lockAfter) {
		if err := os.WriteFile(lockPath, lockAfter, 0o644); err != nil {
			return res, fmt.Errorf("write upstream.lock.json: %w", err)
		}
		res.Changed = true
	}

	goModPath := filepath.Join(opts.Root, "go.mod")
	goModBefore, err := os.ReadFile(goModPath)
	if err != nil {
		return res, fmt.Errorf("read go.mod: %w", err)
	}
	goModAfter := rewriteGoModForTrain(string(goModBefore), manifest.Toolchains.Go, manifest.Toolchains.GoToolchain, targetPseudos)
	if string(goModBefore) != goModAfter {
		if err := os.WriteFile(goModPath, []byte(goModAfter), 0o644); err != nil {
			return res, fmt.Errorf("write go.mod: %w", err)
		}
		res.Changed = true
	}

	if !opts.SkipTidy && res.Changed {
		out := opts.Out
		if out == nil {
			out = io.Discard
		}
		if err := runCommand(ctx, nil, out, out, []string{"GOWORK=off"}, opts.Root, "go", "mod", "tidy"); err != nil {
			return res, fmt.Errorf("go mod tidy: %w", err)
		}
	}

	nowFn := opts.Now
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}
	evChanged, err := refreshBuildVerificationEvidence(opts.Root, pins, lockAfter, nowFn().UTC().Format("2006-01-02"))
	if err != nil {
		return res, err
	}
	if evChanged {
		res.Changed = true
	}

	problems := checkPinParity(pinParityOptions{
		Root:            opts.Root,
		ManifestPath:    opts.ManifestPath,
		LocalWorkspace:  opts.LocalWorkspace,
		StrictManifest:  true,
		VerifyAncestry:  true,
		AncestryChecker: opts.AncestryChecker,
	})
	if len(problems) > 0 {
		return res, fmt.Errorf("post-promotion pin-parity failed: %s", strings.Join(problems, "; "))
	}
	if err := checkBuildVerificationFreshness(opts.Root); err != nil {
		return res, fmt.Errorf("post-promotion freshness check failed: %w", err)
	}
	return res, nil
}

func rewriteGoModForTrain(goModText, goVer, goTC string, targetPseudos map[string]string) string {
	lines := strings.Split(goModText, "\n")
	for i, line := range lines {
		if goVer != "" && strings.HasPrefix(line, "go ") {
			lines[i] = "go " + goVer
			continue
		}
		if goTC != "" && strings.HasPrefix(line, "toolchain ") {
			if goVer != "" && goTC == "go"+goVer {
				continue
			}
			lines[i] = "toolchain " + goTC
			continue
		}
		m := reGoRequireLine.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		rest := strings.TrimPrefix(m[2], "github.com/bharathvbcr/")
		repoName, _, _ := strings.Cut(rest, "/")
		if pseudo, ok := targetPseudos[repoName]; ok && pseudo != "" {
			lines[i] = m[1] + m[2] + m[3] + pseudo + m[5]
		}
	}
	out := strings.Join(lines, "\n")
	if goVer != "" && goTC != "" && goTC != "go"+goVer && !reToolchainDirective.MatchString(out) {
		out = reGoDirective.ReplaceAllString(out, "go "+goVer+"\n\ntoolchain "+goTC)
	}
	return out
}

func refreshBuildVerificationEvidence(root string, pins lock, lockRaw []byte, recordedDate string) (bool, error) {
	evPath := filepath.Join(root, "evidence", "build-verification.json")
	before, err := os.ReadFile(evPath)
	if err != nil {
		return false, fmt.Errorf("read evidence/build-verification.json: %w", err)
	}
	var doc map[string]any
	if err := json.Unmarshal(before, &doc); err != nil {
		return false, fmt.Errorf("parse evidence/build-verification.json: %w", err)
	}
	upstreamMap, ok := doc["upstream"].(map[string]any)
	if !ok {
		upstreamMap = map[string]any{}
		doc["upstream"] = upstreamMap
	}
	upstreamChanged := upstreamMap["manvi"] != pins.Manvi.Revision ||
		upstreamMap["devcouncil"] != pins.DevCouncil.Revision ||
		upstreamMap["gusset"] != pins.Gusset.Revision
	upstreamMap["manvi"] = pins.Manvi.Revision
	upstreamMap["devcouncil"] = pins.DevCouncil.Revision
	upstreamMap["gusset"] = pins.Gusset.Revision

	sum := sha256.Sum256(lockRaw)
	lockSHA := hex.EncodeToString(sum[:])
	lockBytes := float64(len(lockRaw))

	filesSlice, _ := doc["files"].([]any)
	foundLock := false
	lockHashChanged := false
	for _, entry := range filesSlice {
		m, ok := entry.(map[string]any)
		if !ok || m["path"] != "upstream.lock.json" {
			continue
		}
		foundLock = true
		if m["sha256"] != lockSHA || m["bytes"] != lockBytes {
			lockHashChanged = true
		}
		m["sha256"] = lockSHA
		m["bytes"] = lockBytes
		break
	}
	if !foundLock {
		filesSlice = append(filesSlice, map[string]any{
			"path":   "upstream.lock.json",
			"sha256": lockSHA,
			"bytes":  lockBytes,
		})
		doc["files"] = filesSlice
		lockHashChanged = true
	}
	if !upstreamChanged && !lockHashChanged {
		return false, nil
	}
	doc["recorded_date"] = recordedDate
	after, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return false, fmt.Errorf("encode evidence/build-verification.json: %w", err)
	}
	after = append(after, '\n')
	if bytes.Equal(before, after) {
		return false, nil
	}
	if err := os.WriteFile(evPath, after, 0o644); err != nil {
		return false, fmt.Errorf("write evidence/build-verification.json: %w", err)
	}
	return true, nil
}
