package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net/http"
	"net/url"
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
	defaultBranch      = "main"
)

var (
	reGoDirective        = regexp.MustCompile(`(?m)^go\s+(\S+)\s*$`)
	reToolchainDirective = regexp.MustCompile(`(?m)^toolchain\s+(\S+)\s*$`)
	reGoRequire          = regexp.MustCompile(`(?m)^\s*(?:require\s+)?(github\.com/bharathvbcr/\S+)\s+(\S+)`)
	rePseudoCommit12     = regexp.MustCompile(`-([0-9a-f]{12})$`)
	reSHA40              = regexp.MustCompile(`^[0-9a-f]{40}$`)
)

type trainUpstream struct {
	Repo          string `json:"repo"`
	Branch        string `json:"branch"`
	Commit        string `json:"commit"`
	PseudoVersion string `json:"pseudo_version"`
}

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
	Upstreams map[string]trainUpstream `json:"upstreams"`
}

// AncestryChecker reports whether sha is an ancestor of branch in repo
// (in "owner/name" format).
type AncestryChecker func(ctx context.Context, repo, branch, sha string) (bool, error)

type pinParityOptions struct {
	Root                string
	ManifestPath        string
	LocalWorkspace      string
	MaxLag              int
	LagOverrides        map[string]int
	StrictManifest      bool
	AllowPausedManifest bool
	VerifyAncestry      bool
	AncestryChecker     AncestryChecker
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

func checkLocalAncestry(ctx context.Context, repoDir, branch, sha string) (bool, error) {
	if branch == "" {
		branch = defaultBranch
	}
	ref := "HEAD"
	if _, err := gitStdout(ctx, repoDir, "rev-parse", "--verify", "refs/remotes/origin/"+branch); err == nil {
		ref = "refs/remotes/origin/" + branch
	} else if _, err := gitStdout(ctx, repoDir, "rev-parse", "--verify", "refs/heads/"+branch); err == nil {
		ref = "refs/heads/" + branch
	}
	if _, err := gitStdout(ctx, repoDir, "cat-file", "-e", sha+"^{commit}"); err != nil {
		return false, nil
	}
	if _, err := gitStdout(ctx, repoDir, "merge-base", "--is-ancestor", sha, ref); err != nil {
		return false, nil
	}
	return true, nil
}

func isAncestorCompareStatus(status string, behindBy int) bool {
	return behindBy == 0 && (status == "identical" || status == "ahead")
}

func parseCompareStatusAndBehind(r io.Reader) (string, int, error) {
	dec := json.NewDecoder(r)
	tok, err := dec.Token()
	if err != nil {
		return "", 0, err
	}
	delim, ok := tok.(json.Delim)
	if !ok || delim != '{' {
		return "", 0, fmt.Errorf("expected JSON object, got %v", tok)
	}
	var (
		status     string
		behindBy   int
		seenStatus bool
		seenBehind bool
	)
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return "", 0, err
		}
		key, ok := keyTok.(string)
		if !ok {
			return "", 0, fmt.Errorf("expected JSON key string, got %T", keyTok)
		}
		switch key {
		case "status":
			if err := dec.Decode(&status); err != nil {
				return "", 0, err
			}
			seenStatus = true
		case "behind_by":
			if err := dec.Decode(&behindBy); err != nil {
				return "", 0, err
			}
			seenBehind = true
		default:
			var discard json.RawMessage
			if err := dec.Decode(&discard); err != nil {
				return "", 0, err
			}
		}
		if seenStatus && seenBehind {
			return status, behindBy, nil
		}
	}
	return "", 0, errors.New("compare response missing status or behind_by")
}

func checkGitHubAncestry(ctx context.Context, repo, branch, sha string) (bool, error) {
	if branch == "" {
		branch = defaultBranch
	}
	owner, name, ok := strings.Cut(repo, "/")
	if !ok || owner == "" || name == "" {
		return false, fmt.Errorf("invalid upstream repo %q", repo)
	}
	endpoint := fmt.Sprintf(
		"https://api.github.com/repos/%s/%s/compare/%s...%s?per_page=1",
		url.PathEscape(owner),
		url.PathEscape(name),
		url.PathEscape(sha),
		url.PathEscape(branch),
	)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return false, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("User-Agent", "jarvis-pin-parity")
	if tok := strings.TrimSpace(os.Getenv("GITHUB_TOKEN")); tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	} else if tok := strings.TrimSpace(os.Getenv("GH_TOKEN")); tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}

	client := &http.Client{Timeout: 30 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return false, nil
	}
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return false, fmt.Errorf("GitHub compare API returned HTTP %d for %s (%s...%s): %s", resp.StatusCode, repo, sha, branch, strings.TrimSpace(string(body)))
	}
	status, behindBy, err := parseCompareStatusAndBehind(resp.Body)
	if err != nil {
		return false, fmt.Errorf("parse GitHub compare response for %s: %w", repo, err)
	}
	return isAncestorCompareStatus(status, behindBy), nil
}

func upstreamRepoSlug(name string, manifest *trainManifest) (repo, branch string) {
	repo = "bharathvbcr/" + name
	branch = defaultBranch
	if manifest != nil {
		if up, ok := manifest.Upstreams[name]; ok {
			if up.Repo != "" {
				repo = up.Repo
			}
			if up.Branch != "" {
				branch = up.Branch
			}
		}
	}
	return repo, branch
}

func verifyPinnedAncestry(ctx context.Context, names []string, lockPins map[string]string, manifest *trainManifest, opts pinParityOptions) []string {
	var problems []string
	checker := opts.AncestryChecker
	if checker == nil {
		if opts.LocalWorkspace != "" {
			ws := opts.LocalWorkspace
			checker = func(ctx context.Context, repo, branch, sha string) (bool, error) {
				_, repoName, ok := strings.Cut(repo, "/")
				if !ok || repoName == "" {
					repoName = repo
				}
				return checkLocalAncestry(ctx, filepath.Join(ws, repoName), branch, sha)
			}
		} else {
			checker = checkGitHubAncestry
		}
	}
	for _, name := range names {
		sha := lockPins[name]
		if !reSHA40.MatchString(sha) {
			continue
		}
		repo, branch := upstreamRepoSlug(name, manifest)
		isAnc, err := checker(ctx, repo, branch, sha)
		if err != nil {
			problems = append(problems, fmt.Sprintf(
				"ancestry check failed for %s pin %s on %s@%s: %v",
				name, sha, repo, branch, err,
			))
			continue
		}
		if !isAnc {
			problems = append(problems, fmt.Sprintf(
				"ancestry violation: %s pin %s is not an ancestor of %s@%s",
				name, sha, repo, branch,
			))
		}
	}
	return problems
}

// checkPinParity compares Jarvis's own pins with each other: upstream.lock.json
// against the versions go.mod requires of all three upstreams (including
// indirect sub-modules), and the Go toolchain. It needs no checkout.
// check-pins is the check of the checkouts.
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
		if _, ok := requires[modPath]; !ok {
			problems = append(problems, fmt.Sprintf("go.mod: missing require for %s", modPath))
		}
	}

	// Validate every github.com/bharathvbcr/<REPO>/... module in go.mod
	// (including indirect sub-modules such as Manvi/hosttelemetry) against
	// upstream.lock.json.
	for _, modPath := range slices.Sorted(maps.Keys(requires)) {
		rest := strings.TrimPrefix(modPath, "github.com/bharathvbcr/")
		repoName, _, _ := strings.Cut(rest, "/")
		lockSHA, tracked := lockPins[repoName]
		if !tracked {
			continue
		}
		ver := requires[modPath]
		pm := rePseudoCommit12.FindStringSubmatch(ver)
		if pm == nil || !strings.HasPrefix(lockSHA, pm[1]) {
			problems = append(problems, fmt.Sprintf(
				"internal pin conflict: go.mod requires %s %s while upstream.lock.json pins %s at %s",
				modPath, ver, repoName, lockSHA,
			))
		}
	}

	shouldVerifyAncestry := opts.VerifyAncestry
	if manifest != nil && manifest.Paused {
		reason := manifest.PauseReason
		if reason == "" {
			reason = "no pause_reason provided"
		}
		if opts.StrictManifest && !opts.AllowPausedManifest {
			problems = append(problems, fmt.Sprintf(
				"release train %q is paused (%s); refusing paused manifest in strict mode without --allow-paused-manifest",
				manifest.TrainID, reason,
			))
		} else {
			note(fmt.Sprintf("release train %q is paused, so its revisions were not compared: %s", manifest.TrainID, reason))
		}
		// When the release train is paused in strict/override mode or when an
		// ancestry checker is configured, still enforce upstream default-branch
		// ancestry so unmerged branch commits cannot slip through a paused train.
		if opts.StrictManifest || opts.AllowPausedManifest || opts.AncestryChecker != nil {
			shouldVerifyAncestry = true
		}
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

	if shouldVerifyAncestry {
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		problems = append(problems, verifyPinnedAncestry(ctx, names, lockPins, manifest, opts)...)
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
