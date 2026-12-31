package app

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/Jarvis/internal/childenv"
	"github.com/bharathvbcr/Jarvis/internal/memory"
	"github.com/bharathvbcr/Manvi/manvi/computer"
)

func TestBackgroundWorkIsBoundedAndContained(t *testing.T) {
	var b backgroundWork
	b.start(func(context.Context) { panic("boom") })
	if !b.wait(10 * time.Second) {
		t.Fatal("panicking work never finished")
	}
	stopped := make(chan struct{})
	b.start(func(ctx context.Context) { <-ctx.Done(); close(stopped) })
	if !b.close(10 * time.Millisecond) {
		t.Fatal("work that honours its context was left behind")
	}
	<-stopped
	if b.start(func(context.Context) {}) {
		t.Fatal("work started after close")
	}
}

// Close must not take the memory store away from a task that is still ending.
func TestCloseWaitsForAStartedTask(t *testing.T) {
	root, a := setupRouterWorkspace(t)
	registerExampleCapability(t, a, root, "examples/balance.json", false, nil)
	started := make(chan struct{})
	ended := false
	a.routerReplayHook = func(ctx context.Context, _ StartRequest) (RunView, error) {
		close(started)
		<-ctx.Done()
		time.Sleep(50 * time.Millisecond)
		ended = true
		return RunView{}, ctx.Err()
	}
	if _, err := a.StartTask(TaskRunRequest{Tenant: "north", Task: "x", CapabilityID: "bank.balance", Inputs: balanceInputs()}); err != nil {
		t.Fatal(err)
	}
	<-started
	if err := a.Close(); err != nil {
		t.Fatal(err)
	}
	if !ended {
		t.Fatal("Close returned while a task was running")
	}
}

func TestAPanickingTaskFailsAndLetsTheNextOneRun(t *testing.T) {
	root, a := setupRouterWorkspace(t)
	registerExampleCapability(t, a, root, "examples/balance.json", false, nil)
	a.routerReplayHook = func(context.Context, StartRequest) (RunView, error) { panic("private detail") }
	req := TaskRunRequest{Tenant: "north", Task: "x", CapabilityID: "bank.balance", Inputs: balanceInputs()}
	for range 2 {
		task, err := a.StartTask(req)
		if err != nil {
			t.Fatal(err)
		}
		a.background.wait(10 * time.Second)
		got, err := a.tasks.get(task.TaskID)
		if err != nil || got.Status != "failed" || got.Error == "" || strings.Contains(got.Error, "private detail") {
			t.Fatalf("task %+v, %v", got, err)
		}
	}
	a.ScheduleDistillation(DistillInput{RunID: "r", Tenant: "north", Scrubber: func(string) string { panic("private detail") }, Task: "x"})
	_ = a.WaitDistillations()
}

// Neither a node too long for the store, nor one that looks like an image, may
// cost the run its memory, and cutting must not hide a secret from the cleaner.
func TestOneBadNodeDoesNotLoseTheRunsMemory(t *testing.T) {
	const secret = "sk-watched-value"
	a, err := New(context.Background(), Config{Root: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	dir := t.TempDir()
	node := func(id, name string) computer.Node {
		return computer.Node{ID: id, Role: "button", Name: name, Enabled: true, Bounds: &computer.Bounds{X: 1, Y: 1, Width: 9, Height: 9}}
	}
	long := strings.Repeat("x", 2048-len(secret)/2) + secret + strings.Repeat("y", 9000)
	if err := writeJSON(filepath.Join(dir, "frame-000001.json"), computer.Observation{
		ID: "o", Complete: true, Surface: computer.OSWindowSurface(computer.Window{PID: 1, ID: 2, Title: "Bank", Bounds: computer.Bounds{Width: 100, Height: 80}, Scale: 1}),
		Nodes: []computer.Node{node("long", long), node("image", "iVBORw0KGgoAAAA"), node("ok", "Search")},
	}); err != nil {
		t.Fatal(err)
	}
	e := &runEntry{application: "app", tenant: "north", view: RunView{RunID: "r", EvidenceDir: dir}, privacy: computer.PrivacyPolicy{PID: 1, WindowID: 2, Watched: []string{secret}}}
	a.ingestFinishedRun(context.Background(), false, e, tenantBinding{}, "replay", nil, errors.New(long))
	store, err := a.MemoryStore()
	if err != nil {
		t.Fatal(err)
	}
	runs, err := store.ListRuns(context.Background(), memory.RunFilter{})
	if err != nil || len(runs.Runs) != 1 || runs.Runs[0].FrameCount != 1 {
		t.Fatalf("runs = %+v, %v", runs, err)
	}
	if text := runs.Runs[0].ErrorText; strings.Contains(text, secret[:8]) {
		t.Fatalf("a cut secret reached the store: %q", text[len(text)-40:])
	}
	res, err := store.QueryContext(context.Background(), memory.QueryOptions{Application: "app", Tenant: "north"})
	if err != nil || len(res.UIPaths) < 3 {
		t.Fatalf("paths = %+v, %v", res.UIPaths, err)
	}
}

// A discovery waits a moment for its memory, not for whoever holds the store.
func TestPromptMemoryDoesNotWaitForTheStoreToOpen(t *testing.T) {
	a, err := New(context.Background(), Config{Root: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	a.memoryMu.Lock() // as a slow open does
	started := time.Now()
	got := a.memoryPromptContext(context.Background(), "app", "north", "q", nil)
	took := time.Since(started)
	a.memoryMu.Unlock()
	if got != "" || took > 5*time.Second {
		t.Fatalf("%q after %s", got, took)
	}
}

// key_env names a variable no resolver slot holds, so every scrubber and every
// child has to be told about it.
func TestProfileKeyIsScrubbedAndWithheldEverywhere(t *testing.T) {
	const key = "opaque-gateway-value-0123456789"
	t.Setenv("JARVIS_TEST_GATEWAY_KEY", key)
	a, err := New(context.Background(), Config{Root: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	profile := DefaultModelProfile()
	profile.Decider = DeciderConfig{Backends: []DeciderBackendConfig{{
		Name: "gw", Provider: ProviderOpenAICompat, Model: "m", Endpoint: "https://llm.example.com/v1", KeyEnv: "JARVIS_TEST_GATEWAY_KEY",
	}}}
	if err := a.SetModelProfile(profile); err != nil {
		t.Fatal(err)
	}
	memoryClean, _ := a.memoryCleaner(computer.PrivacyPolicy{})
	for name, clean := range map[string]func(string) string{
		"memory": memoryClean, "voice": a.scrubVoiceText, "task memory": a.buildTaskScrubber(Profile{}, nil),
	} {
		if got := clean("said " + key); strings.Contains(got, key) {
			t.Errorf("%s kept the profile's key", name)
		}
	}
	for _, entry := range childenv.Inherit() {
		if strings.Contains(entry, key) {
			t.Error("a child gets the profile's key")
		}
	}
}

// dc-compat may be anything found on PATH.
func TestCompatVerifierDoesNotSeeCredentials(t *testing.T) {
	const key = "opaque-openrouter-value-0123456789"
	t.Setenv("OPENROUTER_API_KEY", key)
	out, err := runCompatCommand(context.Background(), 10*time.Second, useStandIn(t, "env"), nil)
	// Windows spells the variable "Path".
	hasPath := slices.ContainsFunc(strings.Split(string(out), "\n"), func(line string) bool {
		return len(line) > 5 && strings.EqualFold(line[:5], "PATH=")
	})
	if err != nil || strings.Contains(string(out), key) || !hasPath {
		t.Fatalf("leaked = %v, err = %v", strings.Contains(string(out), key), err)
	}
}
