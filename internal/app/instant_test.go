package app

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/Jarvis/internal/instant"
	"github.com/bharathvbcr/Manvi/manvi/computer"
	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

type fakeInstantDesktop struct {
	approved []computer.Action
	acted    []computer.Action
	focused  int
}

func (f *fakeInstantDesktop) Observe(context.Context, computer.Session) (computer.Observation, error) {
	return computer.Observation{}, nil
}

func (f *fakeInstantDesktop) Resolve(context.Context, computer.Session, string, computer.Selector) (computer.Node, error) {
	return computer.Node{}, nil
}

func (f *fakeInstantDesktop) Act(_ context.Context, _ computer.Session, a computer.Action) (computer.Receipt, error) {
	f.acted = append(f.acted, a)
	return computer.Receipt{
		ActionID: a.ActionID,
		Delivery: "dispatched",
		Verified: true,
	}, nil
}

func (f *fakeInstantDesktop) Approve(_ context.Context, _ computer.Session, a computer.Action) (string, error) {
	f.approved = append(f.approved, a)
	return "apr-" + a.ActionID, nil
}

func (f *fakeInstantDesktop) Control(_ context.Context, s computer.Session, _ string) (computer.Session, error) {
	return s, nil
}

func (f *fakeInstantDesktop) Resume(_ context.Context, s computer.Session, _ string) (computer.Session, error) {
	return s, nil
}

func (f *fakeInstantDesktop) HumanAct(_ context.Context, _ computer.Session, a computer.Action) (computer.Receipt, error) {
	f.acted = append(f.acted, a)
	return computer.Receipt{ActionID: a.ActionID, Delivery: "dispatched", Verified: true}, nil
}

func (f *fakeInstantDesktop) Focus(_ context.Context, s computer.Session) (computer.Session, error) {
	f.focused++
	return s, nil
}

func testBankPolicy() PolicyDocument {
	return PolicyDocument{
		SchemaVersion:      1,
		Application:        "jarvis-bank",
		Windows:            []string{"Jarvis Bank — North"},
		PermittedStepKinds: []string{"press", "click", "scroll", "type_text", "set_value", "key_chord", "read_value"},
		PermittedEffects:   []string{"read", "change"},
		ReadOnlyTargets: []PolicySelector{
			{Role: "button", Name: "Refresh"},
		},
		SensitiveTargets: []PolicySelector{
			{Role: "text_field", Name: "Passcode"},
		},
	}
}

func testBankObservation(nodes ...computer.Node) computer.Observation {
	if len(nodes) == 0 {
		nodes = []computer.Node{
			{ID: "n-root", Role: "window", Name: "Jarvis Bank — North", Enabled: true},
			{ID: "n-refresh", Role: "button", Name: "Refresh", Enabled: true},
			{ID: "n-submit", Role: "button", Name: "Submit", Enabled: true},
			{ID: "n-passcode", Role: "text_field", Name: "Passcode", Enabled: true, Editable: true},
		}
	}
	return computer.Observation{
		ID:       "obs-1",
		Epoch:    1,
		Complete: true,
		Window: computer.Window{
			PID:   42,
			ID:    7,
			Title: "Jarvis Bank — North",
		},
		Nodes: nodes,
	}
}

func TestExecuteInstant_ZeroModelKeyChordsAndScrollRepeat(t *testing.T) {
	desk := &fakeInstantDesktop{}
	var records []computer.Record
	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	repeat := &instant.RepeatState{}
	obs := testBankObservation()
	sess := computer.Session{ID: "s-1", RunID: "run-1", Epoch: 1, Window: obs.Window}
	pol := testBankPolicy()

	run := func(task, goos string) instantExecResult {
		t.Helper()
		res, err := executeInstant(context.Background(), instantExecOptions{
			Task:        task,
			GOOS:        goos,
			Session:     sess,
			Desktop:     desk,
			Policy:      pol,
			Observe:     func(context.Context) (computer.Observation, error) { return obs, nil },
			Record:      func(r computer.Record) error { records = append(records, r); return nil },
			RepeatState: repeat,
			Now:         func() time.Time { return now },
		})
		if err != nil {
			t.Fatalf("executeInstant(%q) failed: %v", task, err)
		}
		return res
	}

	// Platform shortcuts + explicit key chord execute locally with zero LLM calls.
	cases := []struct {
		task string
		goos string
		mods []string
		key  string
	}{
		{"next tab", "darwin", []string{"ctrl"}, "tab"},
		{"zoom in", "darwin", []string{"meta"}, "="},
		{"undo", "darwin", []string{"meta"}, "z"},
		{"undo", "linux", []string{"ctrl"}, "z"},
		{"press cmd+k", "darwin", []string{"meta"}, "k"},
	}
	for _, tc := range cases {
		res := run(tc.task, tc.goos)
		if !res.Handled {
			t.Fatalf("%q: expected Handled=true", tc.task)
		}
		if res.Action.Kind != "key_chord" || !reflect.DeepEqual(res.Action.Modifiers, tc.mods) || res.Action.Key != tc.key {
			t.Fatalf("%q: got action kind=%q mods=%v key=%q, want key_chord %v %q",
				tc.task, res.Action.Kind, res.Action.Modifiers, res.Action.Key, tc.mods, tc.key)
		}
	}

	// Scroll + repeat variants within 15s window.
	res := run("scroll down", "darwin")
	if !res.Handled || res.Action.Kind != "scroll" || res.Action.ScrollY == nil || *res.Action.ScrollY != -5 {
		t.Fatalf("scroll down: unexpected action %+v", res.Action)
	}
	now = now.Add(4 * time.Second)
	res = run("again", "darwin")
	if !res.Handled || res.Action.ScrollY == nil || *res.Action.ScrollY != -5 {
		t.Fatalf("again: unexpected action %+v", res.Action)
	}
	now = now.Add(4 * time.Second)
	res = run("a little more", "darwin")
	if !res.Handled || res.Action.ScrollY == nil || *res.Action.ScrollY != -2 {
		t.Fatalf("a little more: unexpected action %+v", res.Action)
	}
	now = now.Add(4 * time.Second)
	res = run("another page", "darwin")
	if !res.Handled || res.Action.ScrollY == nil || *res.Action.ScrollY != -12 {
		t.Fatalf("another page: unexpected action %+v", res.Action)
	}

	// After >15s expiry, "again" falls back to planner (Handled=false, err=nil).
	now = now.Add(16 * time.Second)
	res = run("again", "darwin")
	if res.Handled {
		t.Fatalf("expected expired repeat to fall back (Handled=false), got Handled=true")
	}

	// Every executed action must be journaled in evidence records.
	if len(records) != len(desk.acted) || len(records) != 9 {
		t.Fatalf("expected 9 acted and journaled records, got acted=%d records=%d", len(desk.acted), len(records))
	}
	for _, r := range records {
		if r.Stage != "instant_act" || r.Receipt == nil {
			t.Fatalf("unexpected evidence record: %+v", r)
		}
	}
}

func TestExecuteInstant_BrowserOnlyGuard(t *testing.T) {
	bankObs := testBankObservation()
	bankSess := computer.Session{ID: "s-bank", RunID: "run-bank", Epoch: 1, Window: bankObs.Window}
	pol := testBankPolicy()

	for _, task := range []string{"find", "back", "forward", "reload", "new tab"} {
		desk := &fakeInstantDesktop{}
		res, err := executeInstant(context.Background(), instantExecOptions{
			Task:    task,
			GOOS:    "darwin",
			Session: bankSess,
			Desktop: desk,
			Policy:  pol,
			Observe: func(context.Context) (computer.Observation, error) { return bankObs, nil },
		})
		if err != nil {
			t.Fatalf("jarvis-bank %q: expected nil error fallback, got %v", task, err)
		}
		if res.Handled {
			t.Fatalf("jarvis-bank %q: expected Handled=false fallback to LLM", task)
		}
		if len(desk.acted) != 0 {
			t.Fatalf("jarvis-bank %q: expected 0 desktop actions, got %d", task, len(desk.acted))
		}
	}

	// Known browser window executes browser-only shortcuts locally.
	chromeObs := testBankObservation()
	chromeObs.Window = computer.Window{PID: 99, ID: 10, Title: "Google Chrome — Docs", ProcessIdentity: "Google Chrome"}
	chromeSess := computer.Session{ID: "s-chrome", RunID: "run-chrome", Epoch: 1, Window: chromeObs.Window}
	for _, task := range []string{"find", "back", "forward", "reload", "new tab"} {
		desk := &fakeInstantDesktop{}
		res, err := executeInstant(context.Background(), instantExecOptions{
			Task:    task,
			GOOS:    "darwin",
			Session: chromeSess,
			Desktop: desk,
			Policy:  pol,
			Observe: func(context.Context) (computer.Observation, error) { return chromeObs, nil },
		})
		if err != nil || !res.Handled || res.Action.Kind != "key_chord" || len(desk.acted) != 1 {
			t.Fatalf("chrome %q: expected local key_chord, got handled=%v err=%v acted=%d", task, res.Handled, err, len(desk.acted))
		}
	}

	// Policy-approved app also permits browser-only shortcuts.
	desk := &fakeInstantDesktop{}
	res, err := executeInstant(context.Background(), instantExecOptions{
		Task:         "find",
		GOOS:         "darwin",
		Session:      bankSess,
		Desktop:      desk,
		Policy:       pol,
		ApprovedApps: []string{"jarvis-bank"},
		Observe:      func(context.Context) (computer.Observation, error) { return bankObs, nil },
	})
	if err != nil || !res.Handled || res.Action.Kind != "key_chord" {
		t.Fatalf("approved app find: got handled=%v err=%v action=%+v", res.Handled, err, res.Action)
	}
}

func TestExecuteInstant_NamedPressSettleWaitAndRefusals(t *testing.T) {
	pol := testBankPolicy()
	baseObs := testBankObservation()
	sess := computer.Session{ID: "s-named", RunID: "run-named", Epoch: 1, Window: baseObs.Window}

	// 1. Transient missing control appears after 2 polls and settles cleanly.
	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	polls := 0
	desk := &fakeInstantDesktop{}
	res, err := executeInstant(context.Background(), instantExecOptions{
		Task:    "press Approve button",
		GOOS:    "darwin",
		Session: sess,
		Desktop: desk,
		Policy:  pol,
		Observe: func(context.Context) (computer.Observation, error) {
			polls++
			if polls <= 2 {
				return testBankObservation(
					computer.Node{ID: "n-root", Role: "window", Name: "Jarvis Bank — North", Enabled: true},
				), nil
			}
			return testBankObservation(
				computer.Node{ID: "n-tab", Role: "tab", Name: "Approve", Enabled: true},
				computer.Node{ID: "n-btn", Role: "button", Name: "Approve", Enabled: true},
			), nil
		},
		Now: func() time.Time { return now },
		Sleep: func(_ context.Context, d time.Duration) error {
			now = now.Add(d)
			return nil
		},
	})
	if err != nil || !res.Handled || res.Action.TargetID != "n-btn" || res.Action.Effect != "change" {
		t.Fatalf("settle-wait role disambiguation failed: handled=%v err=%v action=%+v", res.Handled, err, res.Action)
	}
	if len(desk.approved) != 1 || len(desk.acted) != 1 {
		t.Fatalf("expected single approval and act for change control, got approved=%d acted=%d", len(desk.approved), len(desk.acted))
	}

	// 2. Truncated observation refuses immediately.
	desk = &fakeInstantDesktop{}
	truncObs := testBankObservation()
	truncObs.Complete = false
	truncObs.TruncatedReason = "node_limit"
	_, err = executeInstant(context.Background(), instantExecOptions{
		Task:    "press Submit",
		GOOS:    "darwin",
		Session: sess,
		Desktop: desk,
		Policy:  pol,
		Observe: func(context.Context) (computer.Observation, error) { return truncObs, nil },
		Now:     func() time.Time { return now },
		Sleep:   func(_ context.Context, d time.Duration) error { now = now.Add(d); return nil },
	})
	if err == nil || !strings.Contains(err.Error(), "truncated") || len(desk.acted) != 0 {
		t.Fatalf("expected truncated refusal with 0 acts, got err=%v acted=%d", err, len(desk.acted))
	}

	// 3. Sensitive target refuses immediately.
	desk = &fakeInstantDesktop{}
	_, err = executeInstant(context.Background(), instantExecOptions{
		Task:    "press Passcode",
		GOOS:    "darwin",
		Session: sess,
		Desktop: desk,
		Policy:  pol,
		Observe: func(context.Context) (computer.Observation, error) { return baseObs, nil },
		Now:     func() time.Time { return now },
		Sleep:   func(_ context.Context, d time.Duration) error { now = now.Add(d); return nil },
	})
	if err == nil || !strings.Contains(err.Error(), "sensitive") || len(desk.acted) != 0 {
		t.Fatalf("expected sensitive refusal with 0 acts, got err=%v acted=%d", err, len(desk.acted))
	}
}

func TestExecuteInstant_PolicyEnforcesKeyChordAllowlist(t *testing.T) {
	obs := testBankObservation()
	sess := computer.Session{ID: "s-pol", RunID: "run-pol", Epoch: 1, Window: obs.Window}

	// Policy omitting key_chord must refuse key_chord actions.
	pol := testBankPolicy()
	pol.PermittedStepKinds = []string{"press", "scroll"}
	desk := &fakeInstantDesktop{}
	_, err := executeInstant(context.Background(), instantExecOptions{
		Task:    "zoom in",
		GOOS:    "darwin",
		Session: sess,
		Desktop: desk,
		Policy:  pol,
		Observe: func(context.Context) (computer.Observation, error) { return obs, nil },
	})
	if err == nil || !strings.Contains(err.Error(), "key_chord") || len(desk.acted) != 0 {
		t.Fatalf("expected policy denial for key_chord, got err=%v acted=%d", err, len(desk.acted))
	}

	// On-disk policies/jarvis-bank.json must decode cleanly and permit key_chord.
	raw, err := os.ReadFile(filepath.Join("..", "..", "policies", "jarvis-bank.json"))
	if err != nil {
		t.Fatalf("read jarvis-bank.json: %v", err)
	}
	var diskPol PolicyDocument
	if err := workflow.DecodeStrict(raw, &diskPol); err != nil {
		t.Fatalf("decode jarvis-bank.json: %v", err)
	}
	if err := diskPol.validate(); err != nil {
		t.Fatalf("validate jarvis-bank.json: %v", err)
	}
	if !diskPol.AllowsStepKind("key_chord") {
		t.Fatal("expected policies/jarvis-bank.json to permit key_chord")
	}
}

func TestBuildHumanInstantAction(t *testing.T) {
	root := filepath.Join("..", "..")
	a := &App{cfg: Config{Root: root}}
	state := workflow.State{RunID: "run-human", Epoch: 2, Phase: workflow.Paused}
	obs := testBankObservation(
		computer.Node{ID: "n-root", Role: "window", Name: "Jarvis Bank — North", Enabled: true},
		computer.Node{ID: "n-tab", Role: "tab", Name: "Approve", Enabled: true},
		computer.Node{ID: "n-btn", Role: "button", Name: "Approve", Enabled: true},
		computer.Node{ID: "n-pass", Role: "text_field", Name: "Passcode", Enabled: true, Editable: true},
	)

	// 1. Key chord in human intervention.
	act, handled, err := a.buildHumanInstantAction("run-human-1", state, obs, "jarvis-bank", "press ctrl+z")
	if err != nil || !handled || act.Kind != "key_chord" || act.Key != "z" || !reflect.DeepEqual(act.Modifiers, []string{"ctrl"}) {
		t.Fatalf("human key_chord: handled=%v err=%v act=%+v", handled, err, act)
	}

	// 2. Role-disambiguated named press.
	act, handled, err = a.buildHumanInstantAction("run-human-1", state, obs, "jarvis-bank", "press Approve button")
	if err != nil || !handled || act.Kind != "press" || act.TargetID != "n-btn" {
		t.Fatalf("human role press: handled=%v err=%v act=%+v", handled, err, act)
	}

	// 3. Scroll + repeat ("again") in human intervention.
	act, handled, err = a.buildHumanInstantAction("run-human-scroll", state, obs, "jarvis-bank", "scroll down")
	if err != nil || !handled || act.Kind != "scroll" || act.ScrollY == nil || *act.ScrollY != -5 {
		t.Fatalf("human scroll: handled=%v err=%v act=%+v", handled, err, act)
	}
	act, handled, err = a.buildHumanInstantAction("run-human-scroll", state, obs, "jarvis-bank", "again")
	if err != nil || !handled || act.Kind != "scroll" || act.ScrollY == nil || *act.ScrollY != -5 {
		t.Fatalf("human repeat: handled=%v err=%v act=%+v", handled, err, act)
	}

	// 4. Browser-only shortcut refused on jarvis-bank.
	_, handled, err = a.buildHumanInstantAction("run-human-1", state, obs, "jarvis-bank", "reload")
	if !handled || err == nil || !strings.Contains(err.Error(), "browser-only") {
		t.Fatalf("expected browser-only refusal on jarvis-bank, got handled=%v err=%v", handled, err)
	}

	// 5. Legacy set_value falls through (handled=false) to parseActSpec.
	_, handled, err = a.buildHumanInstantAction("run-human-1", state, obs, "jarvis-bank", "set_value Passcode BRANCH-7741")
	if handled || err != nil {
		t.Fatalf("expected set_value to fall through to parseActSpec, got handled=%v err=%v", handled, err)
	}
}
