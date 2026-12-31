package main

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func initPreCommitTestRepo(t *testing.T) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	repo := t.TempDir()
	if _, err := git(ctx, repo, "init", "-b", "main"); err != nil {
		t.Fatal(err)
	}
	if _, err := git(ctx, repo, "config", "user.name", "Test User"); err != nil {
		t.Fatal(err)
	}
	if _, err := git(ctx, repo, "config", "user.email", "test@example.com"); err != nil {
		t.Fatal(err)
	}
	writeFixture(t, repo, ".gitignore", []byte("ignored.txt\n"))
	writeFixture(t, repo, "desktop/Cargo.toml", []byte("[workspace]\nmembers = []\n\n[workspace.package]\nversion = \"0.2.0\"\nedition = \"2024\"\n"))
	if _, err := git(ctx, repo, "add", ".gitignore", "desktop/Cargo.toml"); err != nil {
		t.Fatal(err)
	}
	if _, err := git(ctx, repo, "commit", "-m", "init"); err != nil {
		t.Fatal(err)
	}
	return repo
}

func writeFakeTool(t *testing.T, dir, name, script string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
}

func symlinkRealTool(t *testing.T, dir, name string) string {
	t.Helper()
	p, err := exec.LookPath(name)
	if err != nil {
		t.Fatalf("%s not found on PATH: %v", name, err)
	}
	if err := os.Symlink(p, filepath.Join(dir, name)); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestParseRustEdition(t *testing.T) {
	cases := []struct {
		name    string
		toml    string
		want    string
		wantErr bool
	}{
		{
			name: "workspace package edition 2024",
			toml: "[workspace]\nresolver = \"3\"\n\n[workspace.package]\nversion = \"0.2.0\"\nedition = \"2024\"\n",
			want: "2024",
		},
		{
			name: "package edition with inline comment and single quotes",
			toml: "[package]\nname = \"demo\"\nedition = '2021' # comment\n",
			want: "2021",
		},
		{
			name: "ignores edition in dependencies section",
			toml: "[workspace.dependencies]\nedition = \"2015\"\n\n[workspace.package]\nedition = \"2024\"\n",
			want: "2024",
		},
		{
			name:    "missing edition",
			toml:    "[workspace.package]\nversion = \"0.2.0\"\n",
			wantErr: true,
		},
		{
			name:    "invalid non-numeric edition",
			toml:    "[workspace.package]\nedition = \"next\"\n",
			wantErr: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseRustEdition([]byte(tc.toml))
			if tc.wantErr {
				if err == nil {
					t.Fatalf("parseRustEdition() = %q, want error", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("parseRustEdition() unexpected error: %v", err)
			}
			if got != tc.want {
				t.Fatalf("parseRustEdition() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestPreCommitSucceedsInFreshCloneWithoutWorkspace(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake shell tools require unix")
	}
	repo := initPreCommitTestRepo(t)
	bin := t.TempDir()
	symlinkRealTool(t, bin, "git")
	writeFakeTool(t, bin, "gitleaks", "#!/bin/sh\nexit 0\n")

	if err := runDev(t, repo, bin, "pre-commit"); err != nil {
		t.Fatalf("pre-commit in fresh repo without .local/upstream or go.work failed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(repo, "go.work")); !os.IsNotExist(err) {
		t.Fatalf("pre-commit unexpectedly created go.work: %v", err)
	}
}

func TestPreCommitDetectsTrackedIgnoredFiles(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake shell tools require unix")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	repo := initPreCommitTestRepo(t)
	writeFixture(t, repo, "ignored.txt", []byte("should not be tracked\n"))
	if _, err := git(ctx, repo, "add", "-f", "ignored.txt"); err != nil {
		t.Fatal(err)
	}

	bin := t.TempDir()
	symlinkRealTool(t, bin, "git")
	writeFakeTool(t, bin, "gitleaks", "#!/bin/sh\nexit 0\n")
	t.Setenv("PATH", bin)

	var out bytes.Buffer
	err := runPreCommit(ctx, repo, &out)
	if err == nil {
		t.Fatalf("pre-commit passed despite tracked ignored file:\n%s", out.String())
	}
	if !strings.Contains(err.Error(), "tracked-ignored") || !strings.Contains(err.Error(), "ignored.txt") {
		t.Fatalf("error = %v, want tracked-ignored naming ignored.txt\n%s", err, out.String())
	}
}

func TestPreCommitPartialStagingChecksIndexBlobsNotWorkingTree(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake shell tools require unix")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	repo := initPreCommitTestRepo(t)
	bin := t.TempDir()
	symlinkRealTool(t, bin, "git")
	symlinkRealTool(t, bin, "gofmt")
	symlinkRealTool(t, bin, "rustfmt")
	writeFakeTool(t, bin, "gitleaks", "#!/bin/sh\nexit 0\n")
	// Fake actionlint fails whenever the staged workflow file contains "INVALID_WORKFLOW".
	writeFakeTool(t, bin, "actionlint", "#!/bin/sh\nfor f in \"$@\"; do\n  while IFS= read -r line || [ -n \"$line\" ]; do\n    case \"$line\" in\n      *INVALID_WORKFLOW*)\n        printf '%s:1:1: invalid workflow marker\\n' \"$f\" >&2\n        exit 1\n        ;;\n    esac\n  done < \"$f\"\ndone\nexit 0\n")
	t.Setenv("PATH", bin)

	// Stage invalid/unformatted .go, .rs, and workflow blobs.
	badGo := "package sample\nfunc   Bad(  )int{return 1}\n"
	goodGo := "package sample\n\nfunc Good() int { return 1 }\n"
	badRust := "fn   main(  ){let x=1;println!(\"{}\",x);}\n"
	goodRust := "fn main() {\n    let x = 1;\n    println!(\"{}\", x);\n}\n"
	badWF := "name: bad\n# INVALID_WORKFLOW\n"
	goodWF := "name: good\n"

	writeFixture(t, repo, "internal/sample/sample.go", []byte(badGo))
	writeFixture(t, repo, "desktop/crates/demo/src/main.rs", []byte(badRust))
	writeFixture(t, repo, ".github/workflows/ci.yml", []byte(badWF))
	if _, err := git(ctx, repo, "add", "internal/sample/sample.go", "desktop/crates/demo/src/main.rs", ".github/workflows/ci.yml"); err != nil {
		t.Fatal(err)
	}

	// Fix working-tree copies WITHOUT staging them (partial staging).
	writeFixture(t, repo, "internal/sample/sample.go", []byte(goodGo))
	writeFixture(t, repo, "desktop/crates/demo/src/main.rs", []byte(goodRust))
	writeFixture(t, repo, ".github/workflows/ci.yml", []byte(goodWF))

	var out bytes.Buffer
	err := runPreCommit(ctx, repo, &out)
	if err == nil {
		t.Fatalf("pre-commit passed when staged blobs were invalid:\n%s", out.String())
	}
	for _, want := range []string{"pre-commit [gofmt]", "sample.go", "pre-commit [rustfmt]", "pre-commit [actionlint]"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error missing %q:\nerr=%v\nout=%s", want, err, out.String())
		}
	}

	// Verify working tree files and staged blobs were not mutated.
	gotWorkGo, err := os.ReadFile(filepath.Join(repo, "internal/sample/sample.go"))
	if err != nil || string(gotWorkGo) != goodGo {
		t.Fatalf("working tree Go file mutated: got %q, err %v", gotWorkGo, err)
	}
	gotStagedGo, err := gitStdout(ctx, repo, "show", ":internal/sample/sample.go")
	if err != nil || string(gotStagedGo) != badGo {
		t.Fatalf("staged Go blob mutated: got %q, err %v", gotStagedGo, err)
	}

	// Now stage the valid copies and corrupt the working tree: pre-commit MUST pass!
	if _, err := git(ctx, repo, "add", "internal/sample/sample.go", "desktop/crates/demo/src/main.rs", ".github/workflows/ci.yml"); err != nil {
		t.Fatal(err)
	}
	writeFixture(t, repo, "internal/sample/sample.go", []byte(badGo))
	writeFixture(t, repo, "desktop/crates/demo/src/main.rs", []byte(badRust))
	writeFixture(t, repo, ".github/workflows/ci.yml", []byte(badWF))

	out.Reset()
	if err := runPreCommit(ctx, repo, &out); err != nil {
		t.Fatalf("pre-commit failed when staged blobs were valid (working tree dirty): %v\n%s", err, out.String())
	}
}

func TestPreCommitActionlintChecksOutActionsTreeFromIndex(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake shell tools require unix")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	repo := initPreCommitTestRepo(t)
	bin := t.TempDir()
	symlinkRealTool(t, bin, "git")
	writeFakeTool(t, bin, "gitleaks", "#!/bin/sh\nexit 0\n")
	// Fake actionlint requires the local composite action to exist in its
	// working directory and rejects any indexed action containing INVALID_ACTION.
	writeFakeTool(t, bin, "actionlint", `#!/bin/sh
if [ ! -d ".git" ]; then
  printf 'missing .git project root marker\n' >&2
  exit 1
fi
action=".github/actions/setup-build-env/action.yml"
if [ ! -f "$action" ]; then
  printf 'missing local action: %s\n' "$action" >&2
  exit 1
fi
if [ ! -f ".github/actionlint.yaml" ]; then
  printf 'missing actionlint config\n' >&2
  exit 1
fi
while IFS= read -r line || [ -n "$line" ]; do
  case "$line" in
    *INVALID_ACTION*)
      printf '%s:1:1: invalid action marker\n' "$action" >&2
      exit 1
      ;;
  esac
done < "$action"
exit 0
`)
	t.Setenv("PATH", bin)

	const (
		wfPath     = ".github/workflows/ci.yml"
		actionPath = ".github/actions/setup-build-env/action.yml"
		cfgPath    = ".github/actionlint.yaml"
		goodAction = "name: Setup\nruns:\n  using: composite\n"
		badAction  = "name: Setup\n# INVALID_ACTION\n"
	)

	writeFixture(t, repo, wfPath, []byte("name: ci\n"))
	writeFixture(t, repo, actionPath, []byte(goodAction))
	writeFixture(t, repo, cfgPath, []byte("self-hosted-runner:\n  labels: []\n"))
	if _, err := git(ctx, repo, "add", wfPath, actionPath, cfgPath); err != nil {
		t.Fatal(err)
	}
	if _, err := git(ctx, repo, "commit", "-m", "add workflow and action"); err != nil {
		t.Fatal(err)
	}

	// Stage only the workflow while the local action is committed and unstaged:
	// actionlint must still see .github/actions/ and .github/actionlint.yaml.
	writeFixture(t, repo, wfPath, []byte("name: ci-updated\n"))
	if _, err := git(ctx, repo, "add", wfPath); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := runPreCommit(ctx, repo, &out); err != nil {
		t.Fatalf("staged workflow with committed local action failed: %v\n%s", err, out.String())
	}

	// Stage an invalid action blob while fixing the working-tree copy (partial
	// staging): pre-commit must read the index blob and fail.
	writeFixture(t, repo, actionPath, []byte(badAction))
	if _, err := git(ctx, repo, "add", actionPath); err != nil {
		t.Fatal(err)
	}
	writeFixture(t, repo, actionPath, []byte(goodAction))

	out.Reset()
	err := runPreCommit(ctx, repo, &out)
	if err == nil || !strings.Contains(err.Error(), "pre-commit [actionlint]") {
		t.Fatalf("invalid staged action blob with clean working tree: err = %v, want actionlint failure\n%s", err, out.String())
	}

	// Verify neither working tree nor index was mutated.
	gotWork, err := os.ReadFile(filepath.Join(repo, filepath.FromSlash(actionPath)))
	if err != nil || string(gotWork) != goodAction {
		t.Fatalf("working tree action mutated: got %q, err %v", gotWork, err)
	}
	gotStaged, err := gitStdout(ctx, repo, "show", ":"+actionPath)
	if err != nil || string(gotStaged) != badAction {
		t.Fatalf("staged action blob mutated: got %q, err %v", gotStaged, err)
	}

	// Stage the valid action blob and corrupt the working tree: pre-commit MUST pass.
	if _, err := git(ctx, repo, "add", actionPath); err != nil {
		t.Fatal(err)
	}
	writeFixture(t, repo, actionPath, []byte(badAction))

	out.Reset()
	if err := runPreCommit(ctx, repo, &out); err != nil {
		t.Fatalf("valid staged action blob with dirty working tree failed: %v\n%s", err, out.String())
	}
}

func TestPreCommitStagedLocalActionTriggersActionlintOnIndexedWorkflows(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake shell tools require unix")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	repo := initPreCommitTestRepo(t)
	bin := t.TempDir()
	argsLog := filepath.Join(t.TempDir(), "actionlint-args.txt")
	symlinkRealTool(t, bin, "git")
	writeFakeTool(t, bin, "gitleaks", "#!/bin/sh\nexit 0\n")
	writeFakeTool(t, bin, "actionlint", `#!/bin/sh
printf '%s\n' "$@" > "`+argsLog+`"
if [ ! -f ".github/actions/setup-build-env/action.yml" ]; then
  printf 'action deleted\n' >&2
  exit 1
fi
exit 0
`)
	t.Setenv("PATH", bin)

	writeFixture(t, repo, ".github/workflows/ci.yml", []byte("name: ci\n"))
	writeFixture(t, repo, ".github/workflows/release.yaml", []byte("name: release\n"))
	writeFixture(t, repo, ".github/actions/setup-build-env/action.yml", []byte("name: Setup\n"))
	if _, err := git(ctx, repo, "add", "."); err != nil {
		t.Fatal(err)
	}
	if _, err := git(ctx, repo, "commit", "-m", "add workflows and action"); err != nil {
		t.Fatal(err)
	}

	// Stage ONLY a local action edit (no workflow files staged).
	writeFixture(t, repo, ".github/actions/setup-build-env/action.yml", []byte("name: Setup v2\n"))
	if _, err := git(ctx, repo, "add", ".github/actions/setup-build-env/action.yml"); err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	if err := runPreCommit(ctx, repo, &out); err != nil {
		t.Fatalf("pre-commit with staged local action failed: %v\n%s", err, out.String())
	}
	gotArgs, err := os.ReadFile(argsLog)
	if err != nil {
		t.Fatalf("actionlint was not invoked for staged local action: %v", err)
	}
	wantArgs := ".github/workflows/ci.yml\n.github/workflows/release.yaml\n"
	if string(gotArgs) != wantArgs {
		t.Fatalf("actionlint args = %q, want %q", string(gotArgs), wantArgs)
	}

	// Staging a deletion of the local action must also trigger actionlint and
	// exclude the deleted file from the checked-out tree.
	if _, err := git(ctx, repo, "rm", "-f", ".github/actions/setup-build-env/action.yml"); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	err = runPreCommit(ctx, repo, &out)
	if err == nil || !strings.Contains(err.Error(), "pre-commit [actionlint]") {
		t.Fatalf("staged deletion of local action: err = %v, want actionlint failure\n%s", err, out.String())
	}
}

func TestPreCommitStagedLocalActionWithNoWorkflowsReturnsCleanly(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake shell tools require unix")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	repo := initPreCommitTestRepo(t)
	bin := t.TempDir()
	symlinkRealTool(t, bin, "git")
	writeFakeTool(t, bin, "gitleaks", "#!/bin/sh\nexit 0\n")
	writeFakeTool(t, bin, "actionlint", "#!/bin/sh\nprintf 'actionlint should not run with zero workflows\\n' >&2\nexit 1\n")
	t.Setenv("PATH", bin)

	writeFixture(t, repo, ".github/actions/setup-build-env/action.yml", []byte("name: Setup\n"))
	if _, err := git(ctx, repo, "add", ".github/actions/setup-build-env/action.yml"); err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	if err := runPreCommit(ctx, repo, &out); err != nil {
		t.Fatalf("pre-commit with staged local action and zero workflows failed: %v\n%s", err, out.String())
	}
}

func TestPreCommitMissingToolsFailClosedWithInstructions(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake shell tools require unix")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	repo := initPreCommitTestRepo(t)
	writeFixture(t, repo, "cmd/a/main.go", []byte("package main\n\nfunc main() {}\n"))
	writeFixture(t, repo, "desktop/crates/demo/src/main.rs", []byte("fn main() {}\n"))
	writeFixture(t, repo, ".github/workflows/ci.yml", []byte("name: ci\n"))
	if _, err := git(ctx, repo, "add", "cmd/a/main.go", "desktop/crates/demo/src/main.rs", ".github/workflows/ci.yml"); err != nil {
		t.Fatal(err)
	}

	// PATH has only git, so gitleaks, gofmt, rustfmt, and actionlint are all missing.
	bin := t.TempDir()
	symlinkRealTool(t, bin, "git")
	t.Setenv("PATH", bin)

	var out bytes.Buffer
	err := runPreCommit(ctx, repo, &out)
	if err == nil {
		t.Fatal("pre-commit passed when all external tools were missing")
	}
	combined := err.Error() + "\n" + out.String()
	for _, want := range []string{
		"gitleaks", "github.com/zricethezav/gitleaks/v8@v8.30.1",
		"gofmt",
		"rustfmt", "rustup component add rustfmt",
		"actionlint", "github.com/rhysd/actionlint/cmd/actionlint@v1.7.12",
		"--no-verify",
	} {
		if !strings.Contains(combined, want) {
			t.Errorf("missing expected diagnostic %q in:\n%s", want, combined)
		}
	}
}

func TestPreCommitHookWrapperFailsClosedWithoutGo(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell hook requires unix")
	}
	hookPath := filepath.Join(repoRoot(t), ".githooks", "pre-commit")
	info, err := os.Stat(hookPath)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode()&0111 == 0 {
		t.Fatalf("%s is not executable (mode %o)", hookPath, info.Mode())
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "/bin/sh", hookPath)
	cmd.Env = []string{"PATH=" + t.TempDir()}
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf(".githooks/pre-commit succeeded without go on PATH:\n%s", out)
	}
	if !strings.Contains(string(out), "go is required") || !strings.Contains(string(out), "--no-verify") {
		t.Fatalf("unexpected hook output without go:\n%s", out)
	}
}

func TestPreCommitRustfmtResolvesOutOfLineModulesAgainstTheIndex(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake shell tools require unix")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	repo := initPreCommitTestRepo(t)
	bin := t.TempDir()
	symlinkRealTool(t, bin, "git")
	symlinkRealTool(t, bin, "rustfmt")
	writeFakeTool(t, bin, "gitleaks", "#!/bin/sh\nexit 0\n")
	t.Setenv("PATH", bin)

	const crate = "desktop/crates/demo/src/"
	writeFixture(t, repo, crate+"lib.rs", []byte("pub fn one() {}\n"))
	writeFixture(t, repo, crate+"foo.rs", []byte("pub fn foo() {}\n"))
	if _, err := git(ctx, repo, "add", "."); err != nil {
		t.Fatal(err)
	}
	if _, err := git(ctx, repo, "commit", "-m", "crate"); err != nil {
		t.Fatal(err)
	}

	// Stage only the crate root; foo.rs is committed but not staged.
	writeFixture(t, repo, crate+"lib.rs", []byte("mod foo;\n\npub fn one() {}\n"))
	if _, err := git(ctx, repo, "add", crate+"lib.rs"); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := runPreCommit(ctx, repo, &out); err != nil {
		t.Fatalf("formatted lib.rs declaring an unstaged module failed: %v\n%s", err, out.String())
	}

	// A misformatted staged file must still fail.
	writeFixture(t, repo, crate+"lib.rs", []byte("mod foo;\n\npub fn   one( ){}\n"))
	if _, err := git(ctx, repo, "add", crate+"lib.rs"); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	err := runPreCommit(ctx, repo, &out)
	if err == nil || !strings.Contains(err.Error(), "pre-commit [rustfmt]") {
		t.Fatalf("misformatted staged lib.rs: err = %v, want rustfmt failure\n%s", err, out.String())
	}
}

func TestLintGoFmtStepUsesGitFileListNotTheWholeTree(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	repo := initPreCommitTestRepo(t)
	writeFixture(t, repo, ".gitignore", []byte("ignored.txt\n.gitpulse/\n"))
	writeFixture(t, repo, "ok/ok.go", []byte("package ok\n"))
	writeFixture(t, repo, ".gitpulse/worktrees/other/bad.go", []byte("package bad\nfunc   Bad(  )int{return 1}\n"))
	if _, err := git(ctx, repo, "add", ".gitignore", "ok/ok.go"); err != nil {
		t.Fatal(err)
	}

	var gofmtStep testStep
	for _, s := range lintSteps(repo) {
		if s.id == "go-fmt" {
			gofmtStep = s
		}
	}
	if gofmtStep.run == nil {
		t.Fatal("lint plan has no go-fmt step")
	}
	var out bytes.Buffer
	if err := gofmtStep.run(ctx, &out); err != nil {
		t.Fatalf("go-fmt failed on a file under an ignored directory: %v\n%s", err, out.String())
	}

	// An unformatted tracked file must fail.
	writeFixture(t, repo, "ok/bad.go", []byte("package ok\nfunc   Bad(  )int{return 1}\n"))
	if _, err := git(ctx, repo, "add", "ok/bad.go"); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	err := gofmtStep.run(ctx, &out)
	if err == nil || !strings.Contains(err.Error(), "ok/bad.go") {
		t.Fatalf("go-fmt err = %v, want unformatted ok/bad.go\n%s", err, out.String())
	}
}

func TestCheckGofmtRefusesAnEmptyPathList(t *testing.T) {
	var out bytes.Buffer
	if err := checkGofmt(context.Background(), t.TempDir(), nil, &out); err == nil {
		t.Fatal("checkGofmt(nil paths) = nil, want an error")
	}
}
