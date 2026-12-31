package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	defaultGoVersion   = "1.27.5"
	defaultGoToolchain = "go1.27.5"
	defaultMaxLag      = 50
)

var (
	reGoDirective        = regexp.MustCompile(`(?m)^go\s+(\S+)\s*$`)
	reToolchainDirective = regexp.MustCompile(`(?m)^toolchain\s+(\S+)\s*$`)
	reGoRequire          = regexp.MustCompile(`(?m)^\s*(?:require\s+)?(github\.com/bharathvbcr/\S+)\s+(\S+)`)
	rePseudoCommit12     = regexp.MustCompile(`-([0-9a-f]{12})$`)
	reSHA40              = regexp.MustCompile(`^[0-9a-f]{40}$`)
)

type trainManifest struct {
	// A paused train's revisions are the baseline it stopped at, not the pins
	// its consumers should hold.
	Paused      bool   `json:"paused"`
	TrainID     string `json:"train_id"`
	PauseReason string `json:"pause_reason"`
	LagLimits   struct {
		MaxCommits int `json:"max_commits"`
	} `json:"lag_limits"`
	Toolchains struct {
		Go          string `json:"go"`
		GoToolchain string `json:"go_toolchain"`
	} `json:"toolchains"`
	Upstreams map[string]struct {
		Commit        string `json:"commit"`
		PseudoVersion string `json:"pseudo_version"`
	} `json:"upstreams"`
}

type pinParityOptions struct {
	Root           string
	ManifestPath   string
	LocalWorkspace string
	MaxLag         int
	LagOverrides   map[string]int
	// Notes, when set, receives what was not compared and why, so a pass does
	// not read as more than was checked.
	Notes func(string)
}

func measureLocalCommitLag(repoDir, pinnedSHA string) (int, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	out, err := gitStdout(ctx, repoDir, "rev-list", "--count", pinnedSHA+"..HEAD")
	if err != nil {
		return 0, err
	}
	return strconv.Atoi(strings.TrimSpace(string(out)))
}

// checkPinParity compares Jarvis's own pins with each other: upstream.lock.json
// against the versions go.mod requires of all three upstreams, and the Go
// toolchain. It needs no checkout. check-pins is the check of the checkouts.
//
// A release-train manifest and local sibling checkouts are compared only when
// named. What was asked for and could not be read is a problem, never a pass.
func checkPinParity(opts pinParityOptions) []string {
	note := opts.Notes
	if note == nil {
		note = func(string) {}
	}
	var problems []string
	expectedGo := defaultGoVersion
	expectedTC := defaultGoToolchain
	maxLag := opts.MaxLag
	if maxLag <= 0 {
		maxLag = defaultMaxLag
	}

	var manifest *trainManifest
	manifestPath, explicit := opts.ManifestPath, opts.ManifestPath != ""
	if manifestPath == "" && opts.LocalWorkspace != "" {
		manifestPath = filepath.Join(opts.LocalWorkspace, "DevCouncil", "release-train.json")
	}
	if manifestPath == "" {
		note("no release-train manifest given (--manifest); only Jarvis's own pins were compared")
	} else if raw, err := os.ReadFile(manifestPath); errors.Is(err, fs.ErrNotExist) && !explicit {
		note(fmt.Sprintf("no release-train manifest at %s; only Jarvis's own pins were compared", manifestPath))
	} else if err != nil {
		problems = append(problems, fmt.Sprintf("cannot read manifest: %v", err))
	} else {
		var m trainManifest
		if err := json.Unmarshal(raw, &m); err != nil {
			problems = append(problems, fmt.Sprintf("failed to parse manifest %s: %v", manifestPath, err))
		} else {
			manifest = &m
			if m.Toolchains.Go != "" {
				expectedGo = m.Toolchains.Go
			}
			if m.Toolchains.GoToolchain != "" {
				expectedTC = m.Toolchains.GoToolchain
			}
			if opts.MaxLag <= 0 && m.LagLimits.MaxCommits > 0 {
				maxLag = m.LagLimits.MaxCommits
			}
		}
	}

	lockBytes, err := os.ReadFile(filepath.Join(opts.Root, "upstream.lock.json"))
	if err != nil {
		return []string{fmt.Sprintf("missing upstream.lock.json: %v", err)}
	}
	var l lock
	if err := json.Unmarshal(lockBytes, &l); err != nil {
		return []string{fmt.Sprintf("invalid upstream.lock.json: %v", err)}
	}

	lockPins := map[string]string{
		"DevCouncil": l.DevCouncil.Revision,
		"Manvi":      l.Manvi.Revision,
		"gusset":     l.Gusset.Revision,
	}
	names := slices.Sorted(maps.Keys(lockPins))
	for _, name := range names {
		if sha := lockPins[name]; !reSHA40.MatchString(sha) {
			problems = append(problems, fmt.Sprintf("upstream.lock.json: %s revision %q is not a 40-char lowercase SHA", name, sha))
		}
	}

	goModBytes, err := os.ReadFile(filepath.Join(opts.Root, "go.mod"))
	if err != nil {
		return append(problems, fmt.Sprintf("missing go.mod: %v", err))
	}
	goModText := string(goModBytes)

	if m := reGoDirective.FindStringSubmatch(goModText); m == nil || m[1] != expectedGo {
		got := "(missing)"
		if m != nil {
			got = m[1]
		}
		problems = append(problems, fmt.Sprintf("go.mod: declares go %s, expected go %s", got, expectedGo))
	}
	needsExplicitTC := expectedTC != "go"+expectedGo
	if m := reToolchainDirective.FindStringSubmatch(goModText); m == nil {
		if needsExplicitTC {
			problems = append(problems, fmt.Sprintf("go.mod: missing toolchain directive (expected toolchain %s)", expectedTC))
		}
	} else if m[1] != expectedTC {
		problems = append(problems, fmt.Sprintf("go.mod: declares toolchain %s, expected toolchain %s", m[1], expectedTC))
	}

	requires := map[string]string{}
	for _, m := range reGoRequire.FindAllStringSubmatch(goModText, -1) {
		requires[m[1]] = m[2]
	}

	moduleMap := map[string]string{
		"DevCouncil": "github.com/bharathvbcr/DevCouncil/backend/go_orchestrator",
		"Manvi":      "github.com/bharathvbcr/Manvi/manvi",
		"gusset":     "github.com/bharathvbcr/gusset",
	}
	for _, name := range names {
		modPath := moduleMap[name]
		ver, ok := requires[modPath]
		if !ok {
			problems = append(problems, fmt.Sprintf("go.mod: missing require for %s", modPath))
			continue
		}
		pm := rePseudoCommit12.FindStringSubmatch(ver)
		if pm == nil || !strings.HasPrefix(lockPins[name], pm[1]) {
			problems = append(problems, fmt.Sprintf(
				"internal pin conflict: go.mod requires %s %s while upstream.lock.json pins %s at %s",
				modPath, ver, name, lockPins[name],
			))
		}
	}

	if manifest != nil && manifest.Paused {
		note(fmt.Sprintf("release train %q is paused, so its revisions were not compared: %s", manifest.TrainID, manifest.PauseReason))
	} else if manifest != nil {
		for _, name := range names {
			sha := lockPins[name]
			if up, ok := manifest.Upstreams[name]; ok && up.Commit != "" && sha != up.Commit {
				problems = append(problems, fmt.Sprintf(
					"manifest mismatch: upstream.lock.json pins %s at %s but release-train manifest expects %s",
					name, sha, up.Commit,
				))
			}
		}
	}

	if opts.LagOverrides == nil && opts.LocalWorkspace == "" {
		note("no sibling checkouts given (--local-workspace); how far the pins lag their upstreams was not measured")
		return problems
	}
	for _, name := range names {
		sha := lockPins[name]
		if !reSHA40.MatchString(sha) {
			continue
		}
		lag, measured := opts.LagOverrides[name]
		if !measured {
			var err error
			if lag, err = measureLocalCommitLag(filepath.Join(opts.LocalWorkspace, name), sha); err != nil {
				problems = append(problems, fmt.Sprintf("cannot measure how far the %s pin lags: %v", name, err))
				continue
			}
		}
		if lag > maxLag {
			problems = append(problems, fmt.Sprintf(
				"upstream %s pin %s lags HEAD by %d commits (limit: %d)",
				name, sha[:12], lag, maxLag,
			))
		}
	}

	return problems
}
