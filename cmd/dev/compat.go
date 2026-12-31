package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// shippedBinaries are the programs `dev build` puts in build/, and the ones an
// archive and a build verification must contain. dc-compat is among them
// because `jarvis doctor` refuses to report readiness without it.
var shippedBinaries = []string{"jarvis", "jarvis-bank", "jarvis-workbench", "manvi-desktop", "dcverify", "dc-compat"}

var compatDigestPattern = regexp.MustCompile(`(?m)^\s*compatManifestDigest\s*=\s*"([0-9a-f]{64})"$`)

// hostCompatDigest reads the schema-manifest digest the Jarvis host was
// written against. This command is dependency-free, so it reads the constant's
// source rather than importing the host.
func hostCompatDigest(root string) (string, error) {
	path := filepath.Join(root, "internal", "app", "compat.go")
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("host compatibility contract: %w", err)
	}
	m := compatDigestPattern.FindStringSubmatch(normalizeNewlines(raw))
	if m == nil {
		return "", fmt.Errorf("%s does not define compatManifestDigest", path)
	}
	return m[1], nil
}

// checkCompatDigest requires the host's pinned digest to be that of the pinned
// DevCouncil's schema manifest. dc-compat embeds that file and reports its
// digest, and the host refuses any other, so a DevCouncil bump that left the
// constant behind would make every doctor report fail.
func checkCompatDigest(root, dc string) error {
	want, err := hostCompatDigest(root)
	if err != nil {
		return err
	}
	raw, err := os.ReadFile(filepath.Join(dc, "protocols", "schema-versions", "v1.json"))
	if err != nil {
		return fmt.Errorf("DevCouncil schema manifest: %w", err)
	}
	sum := sha256.Sum256(raw)
	if got := hex.EncodeToString(sum[:]); got != want {
		return fmt.Errorf("internal/app/compat.go pins schema manifest digest %s, but the pinned DevCouncil's protocols/schema-versions/v1.json is %s; `jarvis doctor` would refuse the matching dc-compat", want, got)
	}
	return nil
}

// checkBuiltCompanions asks the dc-compat just built whether the binaries just
// built speak the versions its manifest names, which is what `jarvis doctor`
// will ask on the user's machine.
func checkBuiltCompanions(ctx context.Context, root, suffix string) error {
	want, err := hostCompatDigest(root)
	if err != nil {
		return err
	}
	type binary struct {
		Name string `json:"name"`
		Path string `json:"path"`
	}
	build := func(name string) string { return filepath.Join(root, "build", name+suffix) }
	request, err := json.Marshal(map[string]any{
		"protocol_version": 1,
		"timeout_ms":       10_000,
		"binaries":         []binary{{"broker", build("manvi-desktop")}, {"bank", build("jarvis-bank")}, {"verifier", build("dcverify")}},
	})
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	cmd := newCommand(ctx, nil, os.TempDir(), build("dc-compat"), "check")
	cmd.Stdin, cmd.Stderr = bytes.NewReader(request), os.Stderr
	out, err := cmd.Output()
	if err != nil {
		return fmt.Errorf("dc-compat check: %w", err)
	}
	var reply struct {
		OK             bool   `json:"ok"`
		ManifestDigest string `json:"manifest_digest"`
		Results        []struct {
			Name   string `json:"name"`
			OK     bool   `json:"ok"`
			Detail string `json:"detail"`
		} `json:"results"`
	}
	if err := json.Unmarshal(out, &reply); err != nil {
		return fmt.Errorf("dc-compat check reply: %w", err)
	}
	if reply.ManifestDigest != want {
		return fmt.Errorf("built dc-compat embeds schema manifest %s, but the host expects %s", reply.ManifestDigest, want)
	}
	var problems []string
	for _, result := range reply.Results {
		if !result.OK {
			problems = append(problems, result.Name+": "+result.Detail)
		}
	}
	if len(problems) > 0 {
		return errors.New("built binaries are incompatible: " + strings.Join(problems, "; "))
	}
	if !reply.OK || len(reply.Results) != 3 {
		return fmt.Errorf("dc-compat check did not vouch for all three binaries: %s", out)
	}
	return nil
}

// normalizeNewlines reads text whose checkout may have CRLF line endings, as a
// Windows clone made with core.autocrlf=true does.
func normalizeNewlines(raw []byte) string {
	return strings.ReplaceAll(string(raw), "\r\n", "\n")
}
