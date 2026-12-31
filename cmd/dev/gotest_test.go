package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// fakeStepEnv makes this test binary stand in for a step's command, on every
// platform: TestMain hands over to fakeStep when it is set.
const (
	fakeStepEnv = "JARVIS_DEV_FAKE_STEP"
	// fakePulseEnv names the file a fake grandchild keeps writing to while it lives.
	fakePulseEnv = "JARVIS_DEV_FAKE_PULSE"
)

func fakeStep(mode string, args []string) int {
	say := func(lines ...string) {
		for _, line := range lines {
			fmt.Println(line)
		}
	}
	hang := func() int { time.Sleep(time.Minute); return 3 }
	// grandchild starts a process that shares this one's output, and returns
	// once it is running.
	grandchild := func() {
		self, err := os.Executable()
		if err != nil {
			panic(err)
		}
		cmd := exec.Command(self)
		cmd.Env = append(os.Environ(), fakeStepEnv+"=pulse")
		cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
		if err := cmd.Start(); err != nil {
			panic(err)
		}
		for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(10 * time.Millisecond) {
			if info, err := os.Stat(os.Getenv(fakePulseEnv)); err == nil && info.Size() > 0 {
				return
			}
			if time.Now().After(deadline) {
				panic("the grandchild never started")
			}
		}
	}
	if mode == "pulse" {
		// On unix the polite signal is not enough to stop this one.
		signal.Ignore(syscall.SIGTERM)
		f, err := os.OpenFile(os.Getenv(fakePulseEnv), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
		if err != nil {
			return 4
		}
		for range 3000 {
			if _, err := f.WriteString("."); err != nil {
				return 4
			}
			time.Sleep(20 * time.Millisecond)
		}
		return 0
	}
	if len(args) > 0 && args[0] == "list" {
		if mode == "list-hangs" {
			return hang()
		}
		say("m/one", "m/two", "m/three")
		return 0
	}
	one := []string{
		`{"Action":"start","Package":"m/one"}`,
		`{"Action":"run","Package":"m/one","Test":"TestQuiet"}`,
		`{"Action":"output","Package":"m/one","Test":"TestQuiet","Output":"=== RUN   TestQuiet\n"}`,
		`{"Action":"output","Package":"m/one","Test":"TestQuiet","Output":"    quiet_test.go:3: only for a failure\n"}`,
		`{"Action":"pass","Package":"m/one","Test":"TestQuiet"}`,
		`{"Action":"output","Package":"m/one","Output":"PASS\n"}`,
		`{"Action":"output","Package":"m/one","Output":"ok  \tm/one\t0.1s\n"}`,
		`{"Action":"pass","Package":"m/one"}`,
	}
	rest := []string{
		`{"Action":"start","Package":"m/two"}`,
		`{"Action":"output","Package":"m/two","Output":"?   \tm/two\t[no test files]\n"}`,
		`{"Action":"skip","Package":"m/two"}`,
		`{"Action":"start","Package":"m/three"}`,
		`{"Action":"output","Package":"m/three","Output":"ok  \tm/three\t(cached)\n"}`,
		`{"Action":"pass","Package":"m/three"}`,
	}
	stuck := []string{
		`{"Action":"start","Package":"m/two"}`,
		`{"Action":"run","Package":"m/two","Test":"TestDone"}`,
		`{"Action":"pass","Package":"m/two","Test":"TestDone"}`,
		`{"Action":"run","Package":"m/two","Test":"TestQueued"}`,
		`{"Action":"pause","Package":"m/two","Test":"TestQueued"}`,
		`{"Action":"run","Package":"m/two","Test":"TestStuck"}`,
		`{"Action":"run","Package":"m/two","Test":"TestStuck/sub"}`,
		`{"Action":"output","Package":"m/two","Test":"TestStuck/sub","Output":"    stuck_test.go:9: its last words\n"}`,
	}
	switch mode {
	case "pass", "list-hangs":
		say("go: downloading example.com/x v1.0.0")
		say(one...)
		say(rest...)
		return 0
	case "slow":
		say(one...)
		say(stuck...)
		time.Sleep(700 * time.Millisecond)
		say(`{"Action":"pass","Package":"m/two"}`)
		say(rest[3:]...)
		return 0
	case "leftover":
		say(one...)
		say(rest...)
		grandchild()
		return 0
	case "short":
		say(one...)
		return 0
	case "hang":
		say(one...)
		say(stuck...)
		grandchild()
		return hang()
	case "hang-after-ok":
		say(one...)
		say(`{"Action":"start","Package":"m/two"}`, `{"Action":"output","Package":"m/two","Output":"ok  \tm/two\t9.5s\n"}`)
		return hang()
	case "fail":
		say(one...)
		say(stuck...)
		say(`{"Action":"output","Package":"m/two","Output":"panic: boom\n"}`, `{"Action":"output","Package":"m/two","Output":"FAIL\tm/two\t0.2s\n"}`, `{"Action":"fail","Package":"m/two"}`)
		return 1
	}
	if mode == "fail-exit-0" {
		say(one...)
		say(`{"Action":"start","Package":"m/two"}`, `{"Action":"fail","Package":"m/two"}`)
		say(rest[3:]...)
		return 0
	}
	fmt.Println("unknown mode", mode)
	return 2
}

// runFake runs one fake `go test -json` step through the plan's own path.
func runFake(t *testing.T, ctx context.Context, mode string, limit, beat time.Duration) (log string, pulse string, err error) {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	pulse = filepath.Join(t.TempDir(), "pulse")
	s := testStep{id: "fake", dir: t.TempDir(), name: self, args: []string{"test", "-json", "./..."}, env: []string{fakeStepEnv + "=" + mode, fakePulseEnv + "=" + pulse}, limit: limit, beat: beat}
	var out strings.Builder
	start := time.Now()
	err = runSteps(ctx, []testStep{s}, false, &out, execTestStep)
	if took := time.Since(start); took > 40*time.Second {
		t.Fatalf("mode %s held the plan for %s", mode, took)
	}
	t.Logf("mode %s: err=%v\n%s", mode, err, out.String())
	return out.String(), pulse, err
}

func wantText(t *testing.T, log string, wants ...string) {
	t.Helper()
	for _, want := range wants {
		if !strings.Contains(log, want) {
			t.Errorf("log lacks %q", want)
		}
	}
}

// wantStopped fails if the fake grandchild is still writing.
func wantStopped(t *testing.T, pulse string) {
	t.Helper()
	size := func() int64 {
		info, err := os.Stat(pulse)
		if err != nil {
			t.Fatalf("the grandchild never ran, so nothing was tested: %v", err)
		}
		return info.Size()
	}
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); {
		before := size()
		time.Sleep(400 * time.Millisecond)
		if size() == before {
			return
		}
	}
	t.Fatal("the grandchild outlived its step")
}

func TestStreamedStepThatPassesIsConcise(t *testing.T) {
	log, _, err := runFake(t, context.Background(), "pass", time.Minute, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	var lines []string
	for line := range strings.Lines(log) {
		if strings.HasPrefix(line, "[fake] ") {
			lines = append(lines, strings.TrimSuffix(strings.TrimPrefix(line, "[fake] "), "\n"))
		}
	}
	want := []string{"start", "go: downloading example.com/x v1.0.0", "ok  \tm/one\t0.1s", "?   \tm/two\t[no test files]", "ok  \tm/three\t(cached)"}
	if !slices.Equal(lines, want) {
		t.Fatalf("a passing run printed %q, want %q", lines, want)
	}
}

func TestStreamedStepSaysWhatIsRunningWhileItIsQuiet(t *testing.T) {
	log, _, err := runFake(t, context.Background(), "slow", time.Minute, 100*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	wantText(t, log, "running: m/two (1 tests done, longest running TestStuck (", "1 packages done, 1 not started")
}

// The defect this exists for: a step that stalls printed nothing and was ended
// by the CI job's own limit, naming neither a package nor a test.
func TestStreamedStepIsStoppedAtItsLimitAndNamesWhatNeverFinished(t *testing.T) {
	t.Parallel()
	log, pulse, err := runFake(t, context.Background(), "hang", 12*time.Second, time.Minute)
	if err == nil || !strings.Contains(err.Error(), "fake: stopped at its 12s limit") {
		t.Fatalf("err = %v, want the limit", err)
	}
	wantText(t, log,
		"started and never finished", "m/two: started", "1 tests done",
		"running: TestStuck (", "TestStuck/sub (", "waiting to run in parallel: TestQueued (",
		"never started (still building, or waiting for a package before them): m/three",
		"its last words", "processes at that moment:", "(pid ", "FAILED")
	if strings.Contains(log, "m/one: started") || strings.Contains(log, "could not list them") {
		t.Error("the report names a finished package, or could not list processes")
	}
	wantStopped(t, pulse)
}

func TestStreamedStepReportsWhenThePlanIsCancelled(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	log, pulse, err := runFake(t, ctx, "hang", time.Minute, time.Minute)
	if err == nil || strings.Contains(err.Error(), "limit") {
		t.Fatalf("err = %v, want a cancellation that does not blame the step's limit", err)
	}
	wantText(t, log, "started and never finished", "running: TestStuck (", "processes at that moment:")
	wantStopped(t, pulse)
}

// What the Windows run probably did: the tests had passed and go test itself
// never came back.
func TestStreamedStepTellsAHangInGoTestFromOneInATest(t *testing.T) {
	t.Parallel()
	log, _, err := runFake(t, context.Background(), "hang-after-ok", 10*time.Second, 500*time.Millisecond)
	if err == nil {
		t.Fatal("a hung step passed")
	}
	wantText(t, log, "ok  \tm/two\t9.5s", "m/two (its tests passed; go test is not done with it)", "its tests passed, but go test never finished with the package")
}

func TestStreamedStepThatFailsNamesTestsWithoutAResult(t *testing.T) {
	log, _, err := runFake(t, context.Background(), "fail", time.Minute, time.Minute)
	if err == nil || !strings.Contains(err.Error(), "exit status 1") {
		t.Fatalf("err = %v", err)
	}
	wantText(t, log, "its last words", "panic: boom", "FAIL\tm/two\t0.2s", "m/two: failed with no result for ", "TestStuck/sub (", "TestQueued (", "m/three")
	if strings.Contains(log, "only for a failure") {
		t.Error("the output of a passing test was printed")
	}
}

func TestStreamedStepThatLeavesAGrandchildPassesAndStopsIt(t *testing.T) {
	log, pulse, err := runFake(t, context.Background(), "leftover", time.Minute, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	wantText(t, log, "left a process holding its output")
	wantStopped(t, pulse)
}

// Exit status 0 is not enough: every listed package must have a result.
func TestStreamedStepThatSkipsAPackageFails(t *testing.T) {
	_, _, err := runFake(t, context.Background(), "short", time.Minute, time.Minute)
	if err == nil || !strings.Contains(err.Error(), "without a result for m/two, m/three") {
		t.Fatalf("err = %v, want the packages without a result", err)
	}
}

// Nor is it enough when a package's own result is a failure.
func TestStreamedStepThatReportsAFailureFailsWhateverItsExitStatus(t *testing.T) {
	_, _, err := runFake(t, context.Background(), "fail-exit-0", time.Minute, time.Minute)
	if err == nil || !strings.Contains(err.Error(), "reported a failure of m/two") {
		t.Fatalf("err = %v, want the package that failed", err)
	}
}

func TestStreamedStepBoundsThePackageListToo(t *testing.T) {
	_, _, err := runFake(t, context.Background(), "list-hangs", time.Second, time.Minute)
	if err == nil || !strings.Contains(err.Error(), "1s limit") || !strings.Contains(err.Error(), "list the packages") {
		t.Fatalf("err = %v, want the limit while listing", err)
	}
}

// A plain step gets the same bound and the same whole-tree stop.
func TestPlainStepIsStoppedAtItsLimitWithItsGrandchild(t *testing.T) {
	t.Parallel()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	pulse := filepath.Join(t.TempDir(), "pulse")
	s := testStep{id: "plain", dir: t.TempDir(), name: self, env: []string{fakeStepEnv + "=hang", fakePulseEnv + "=" + pulse}, limit: 12 * time.Second}
	err = runSteps(context.Background(), []testStep{s}, false, io.Discard, execTestStep)
	if err == nil || !strings.Contains(err.Error(), "plain: stopped at its 12s limit") {
		t.Fatalf("err = %v", err)
	}
	wantStopped(t, pulse)
}

// The fakes above assume what go prints; this is go itself.
func TestStreamedStepReadsRealGoTest(t *testing.T) {
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("no go command on PATH")
	}
	dir := t.TempDir()
	writeFixture(t, dir, "go.mod", []byte("module m\n\ngo 1.26.6\n"))
	testFile := func(pkg, body string) {
		writeFixture(t, dir, pkg+"/x_test.go", []byte("package "+pkg+"\n\nimport (\n\t\"testing\"\n\t\"time\"\n)\n\nvar _ = time.Now\n\n"+body))
	}
	testFile("good", "func TestGood(t *testing.T) { t.Log(\"not shown\") }\n")
	writeFixture(t, dir, "none/x.go", []byte("package none\n"))
	step := func(patterns ...string) testStep {
		return testStep{id: "real", dir: dir, name: "go", args: append([]string{"test", "-json", "-timeout=2s", "-count=1"}, patterns...), env: []string{"GOWORK=off", "GOFLAGS=", "GOPROXY=off", "GOTOOLCHAIN=local"}, limit: 2 * time.Minute, beat: time.Minute}
	}
	var log strings.Builder
	if err := runSteps(context.Background(), []testStep{step("./...")}, false, &log, execTestStep); err != nil {
		t.Fatalf("%v\n%s", err, log.String())
	}
	wantText(t, log.String(), "ok  \tm/good\t", "?   \tm/none\t[no test files]")
	if strings.Contains(log.String(), "not shown") || strings.Contains(log.String(), "PASS") || strings.Contains(log.String(), "never finished") {
		t.Fatalf("a passing run is not concise:\n%s", log.String())
	}

	testFile("bad", "func TestBad(t *testing.T) { t.Run(\"sub\", func(t *testing.T) { t.Error(\"the reason\") }) }\n")
	testFile("broken", "func TestBroken(t *testing.T) { undefinedName() }\n")
	testFile("stuck", "func TestStuck(t *testing.T) { t.Log(\"last words\"); time.Sleep(time.Hour) }\n")
	log.Reset()
	err := runSteps(context.Background(), []testStep{step("./...")}, false, &log, execTestStep)
	if err == nil {
		t.Fatalf("a failing run passed:\n%s", log.String())
	}
	wantText(t, log.String(), "ok  \tm/good\t", "the reason", "--- FAIL: TestBad/sub", "FAIL\tm/bad\t", "undefined: undefinedName", "FAIL\tm/broken [build failed]",
		"last words", "panic: test timed out after 2s", "FAIL\tm/stuck\t", "m/stuck: failed with no result for TestStuck (")
	if strings.Contains(log.String(), "=== RUN") {
		t.Error("test2json's own lines were printed")
	}
	if t.Failed() {
		t.Log(log.String())
	}
}

func TestHeldOutputKeepsTheEnd(t *testing.T) {
	var h heldOutput
	line := strings.Repeat("x", 1023) + "\n"
	for range 3 << 10 {
		h.add(line)
	}
	h.add("the end")
	text := h.text()
	if len(text) > 2*maxHeld+100 || !strings.HasSuffix(text, "the end\n") || !strings.Contains(text, "bytes of earlier output dropped") {
		t.Fatalf("held %d bytes ending %q", len(text), text[len(text)-20:])
	}
}

// Every step of Manvi's Go tests streams, is not cached, is bounded well inside
// the CI job, and waits for the binaries its tests execute.
func TestManviGoStepsAreStreamedAndBoundedInsideTheCIJob(t *testing.T) {
	root, manvi, dc := "/j", "/j/.local/upstream/Manvi", "/j/.local/upstream/DevCouncil"
	steps := testSteps(root, manvi, manviGo, dc, "/tmp/h/devcouncil", []string{"CGO_ENABLED=1"})
	byID := map[string]testStep{}
	for _, s := range steps {
		byID[s.id] = s
	}
	for _, id := range []string{"go-manvi", "gusset-manvi"} {
		s := byID[id]
		if s.beat <= 0 || s.limit <= 0 || !slices.Contains(s.args, "-json") || !slices.Contains(s.args, "-count=1") || !slices.Contains(s.args, manviTestTimeout) {
			t.Errorf("%s = %+v, want a streamed, uncached and bounded step", id, s)
		}
	}
	if !slices.Contains(byID["go-manvi"].needs, "manvi-binaries") {
		t.Error("go-manvi does not wait for manvi-binaries")
	}
	want := []string{"./workflow/...", "./computer/...", "./llm/budget/...", "./session", "./tools", "./llm/replay", "./llm/gemini", "./llm/transport", "./agent", "./serve", "./gussetcheck", "./internal/treefile", "./internal/winpath"}
	var got []string
	for _, arg := range byID["go-manvi"].args[1:] {
		if !strings.HasPrefix(arg, "-") {
			got = append(got, arg)
		} else if strings.HasPrefix(arg, "-run") || strings.HasPrefix(arg, "-skip") || arg == "-short" {
			t.Errorf("go-manvi leaves tests out with %s", arg)
		}
	}
	if !slices.Equal(got, want) {
		t.Errorf("go-manvi tests %q, want %q", got, want)
	}
	binaries := byID["manvi-binaries"]
	if binaries.name != "cargo" || binaries.dir != filepath.Join(manviGo, "crates") || binaries.limit <= 0 || !slices.Equal(binaries.env, isolatedManviEnv(manvi)) {
		t.Errorf("manvi-binaries = %+v, want a bounded cargo step in the isolated checkout with its environment", binaries)
	}

	// `dev gusset` runs ./serve too, without the rest of the plan.
	alone := append([]testStep{manviBinaries(manvi, manviGo)}, gussetSteps(root, manvi, manviGo, nil)...)
	if err := validateSteps(alone, true); err != nil {
		t.Error(err)
	}

	for _, workflow := range []string{"ci.yml", "release.yml"} {
		raw, err := os.ReadFile(filepath.Join(repoRoot(t), ".github", "workflows", workflow))
		if err != nil {
			t.Fatal(err)
		}
		job, _, found := strings.Cut(string(raw), "./cmd/dev test")
		bounds := regexp.MustCompile(`(?m)^    timeout-minutes: (\d+)`).FindAllStringSubmatch(job, -1)
		if !found || len(bounds) == 0 {
			t.Fatalf("%s has no bounded job that runs dev test", workflow)
		}
		minutes, err := strconv.Atoi(bounds[len(bounds)-1][1])
		if err != nil {
			t.Fatal(err)
		}
		if total, most := binaries.limit+byID["go-manvi"].limit, time.Duration(minutes)*time.Minute*3/4; total > most {
			t.Errorf("%s: the Manvi binaries and tests may take %s, want at most %s of a %d minute job", workflow, total, most, minutes)
		}
	}
}
