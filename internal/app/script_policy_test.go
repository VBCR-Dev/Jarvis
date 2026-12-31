package app

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/computer"
	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

func hostPolicy(root string) PolicyDocument {
	return PolicyDocument{
		SchemaVersion:      2,
		Application:        "demo-app",
		Windows:            []string{"Demo"},
		PermittedStepKinds: []string{"run_command", "exec_script", "http_request"},
		PermittedEffects:   []string{"read", "change"},
		ScriptPolicy: &ScriptPolicy{
			AllowedBinaries: []string{"cat", "echo", "git"},
			AllowedRoots:    []string{root},
			AllowedHosts:    []string{"api.example.com", "127.0.0.1:8080"},
		},
	}
}

func TestPolicyRefusesSandboxAndHostPlaneTogether(t *testing.T) {
	doc := hostPolicy(t.TempDir())
	if err := doc.validate(); err != nil {
		t.Fatal(err)
	}
	doc.Sandbox = &SandboxPolicy{}
	if err := doc.validate(); err == nil {
		t.Fatal("a policy promised a sandbox for steps that run outside it")
	}
	doc.Sandbox, doc.SchemaVersion = nil, 1
	if err := doc.validate(); err == nil {
		t.Fatal("schema 1 accepted a script_policy")
	}
}

func TestScriptPolicyHosts(t *testing.T) {
	sp := hostPolicy(t.TempDir()).ScriptPolicy
	for host, want := range map[string]bool{
		"api.example.com:443": true, "API.example.com:8443": true, "127.0.0.1:8080": true,
		"127.0.0.1:9090": false, "evil.example.com:443": false, "api.example.com.evil.test:443": false,
	} {
		if got := sp.allowsHost(host); got != want {
			t.Errorf("allowsHost(%q) = %v, want %v", host, got, want)
		}
	}
	for _, bad := range []string{"", "*", "*.example.com", "https://api.example.com", "api.example.com/x", "user@host", "host:http", "host:", "a b"} {
		if err := (ScriptPolicy{AllowedHosts: []string{bad}}).validate(); err == nil {
			t.Errorf("allowed_hosts entry %q was accepted", bad)
		}
	}
	if err := (ScriptPolicy{AllowedHosts: []string{"api.example.com"}}).validate(); err != nil {
		t.Errorf("an HTTP-only policy was refused: %v", err)
	}
}

// The tenant's overlay is held to what the tenant's profile left, not to the
// wider policy, and a list a profile leaves out keeps the reviewed questions.
func TestScriptPolicyNarrowingIsCumulative(t *testing.T) {
	root := t.TempDir()
	base := hostPolicy(root).ScriptPolicy
	base.AlwaysConfirmBinaries = []string{"git"}
	profile, err := narrowScriptPolicy(base, narrowing{binaries: []string{"echo", "git"}, roots: []string{filepath.Join(root, "sub")}, confirm: []string{"echo"}, hosts: []string{}})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(profile.AlwaysConfirmBinaries, []string{"git", "echo"}) {
		t.Fatalf("always_confirm_binaries = %v, want the reviewed entry kept", profile.AlwaysConfirmBinaries)
	}
	if len(profile.AllowedHosts) != 0 {
		t.Fatalf("an empty allowed_hosts kept %v", profile.AllowedHosts)
	}
	for name, over := range map[string]workflow.ScriptPolicyOverlay{
		"binary":  {AllowedBinaries: []string{"cat"}},
		"root":    {AllowedRoots: []string{root}},
		"timeout": {TimeoutSeconds: 60},
		"output":  {MaxOutputBytes: 1 << 20},
	} {
		if _, err := narrowScriptPolicy(profile, overlayNarrowing(over)); err == nil {
			t.Errorf("overlay widened %s past the profile", name)
		}
	}
	if len(base.AllowedBinaries) != 3 || len(base.AlwaysConfirmBinaries) != 1 {
		t.Fatalf("narrowing changed the reviewed base: %+v", base)
	}
}

// The deny rules written for the sandboxed broker actions hold for a host-plane
// step too: both ask the same gate.
func TestHostPlaneCommandsMeetJarvisDenyRules(t *testing.T) {
	root := t.TempDir()
	runner := hostPolicy(root).newScriptRunner(t.TempDir())
	step := workflow.Step{ID: "s", Kind: "run_command", Effect: "read", Root: root, Argv: []string{"cat", filepath.Join(root, ".local", "state.json")}}
	decision, rec := runner.Check(context.Background(), step, computer.PrivacyPolicy{})
	if decision != computer.SafetyDeny || rec.PolicyRule != "script.injection.sensitive_state" {
		t.Fatalf("decision = %s, rule = %s", decision, rec.PolicyRule)
	}
	if (PolicyDocument{}).newScriptRunner(root) != nil || (PolicyDocument{}).offDesktopPolicy() != nil {
		t.Fatal("a policy without script_policy got a host-plane runner")
	}
}

// linkFolder makes link lead to the folder target. On Windows it is a junction,
// which needs no privilege, so any program can leave one behind.
func linkFolder(t *testing.T, target, link string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		if out, err := exec.Command("cmd", "/c", "mklink", "/J", link, target).CombinedOutput(); err != nil {
			t.Fatalf("mklink /J: %v: %s", err, out)
		}
	} else if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(link); err != nil {
		t.Fatalf("the link does not lead anywhere: %v", err)
	}
}

// A program that reads a folder reads what is in it, so a folder that holds
// private state is as private as the state.
func TestHostStepsStayOutOfPrivateState(t *testing.T) {
	product, work := t.TempDir(), t.TempDir()
	for _, dir := range []string{".local/inputs", "docs", "evidence"} {
		if err := os.MkdirAll(filepath.Join(product, dir), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	link := filepath.Join(work, "link")
	linkFolder(t, filepath.Join(product, ".local"), link)
	for root, ok := range map[string]bool{
		product: false, filepath.Dir(product): false, filepath.Join(product, "evidence"): false, link: false,
		filepath.Join(product, "docs"): true, work: true,
	} {
		if err := (&ScriptPolicy{AllowedRoots: []string{root}}).keepsOutOfPrivateState(product); (err == nil) != ok {
			t.Errorf("allowed_roots %s: %v, want admitted=%v", root, err, ok)
		}
	}
	doc := hostPolicy(work)
	doc.ScriptPolicy.AllowedBinaries = []string{"grep", "cat"}
	runner := doc.newScriptRunner(product)
	up, err := filepath.Rel(work, product)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		argv []string
		want computer.SafetyDecision
	}{
		{[]string{"grep", "-rh", "hunter", "."}, computer.SafetyAllow},
		{[]string{"grep", "-rh", "hunter", filepath.Join(product, "docs")}, computer.SafetyAllow},
		{[]string{"grep", "-rh", "hunter", product}, computer.SafetyDeny},
		{[]string{"grep", "-rh", "hunter", up}, computer.SafetyDeny},
		{[]string{"grep", "-rh", "hunter", "/"}, computer.SafetyDeny},
		{[]string{"grep", "-rh", "hunter", strings.ToUpper(product)}, computer.SafetyDeny},
		{[]string{"grep", "--file=" + product, "x"}, computer.SafetyDeny},
		{[]string{"grep", "-f" + product, "x"}, computer.SafetyDeny},
		{[]string{"cat", "link/inputs/vani.json"}, computer.SafetyDeny},
	} {
		step := workflow.Step{ID: "s", Kind: "run_command", Effect: "read", Root: work, Argv: tc.argv}
		got, rec := runner.Check(context.Background(), step, computer.PrivacyPolicy{})
		if got != tc.want || strings.Contains(rec.Reason, product) {
			t.Errorf("%q: %s %s (%s), want %s", tc.argv, got, rec.PolicyRule, rec.Reason, tc.want)
		}
	}
	// State that turned up in the folder after the policy was loaded.
	if err := os.Mkdir(filepath.Join(work, ".local"), 0o700); err != nil {
		t.Fatal(err)
	}
	if got, _ := runner.Check(context.Background(), workflow.Step{ID: "s", Kind: "run_command", Effect: "read", Root: work, Argv: []string{"grep", "-rh", "hunter"}}, computer.PrivacyPolicy{}); got != computer.SafetyDeny {
		t.Errorf("a recursive read of a folder with private state: %s", got)
	}
}

// The system takes ".." from where a link leads, not from where it stands, and a
// file URL names a file.
func TestArgumentsAreFollowedAsTheSystemDoes(t *testing.T) {
	product, work := t.TempDir(), t.TempDir()
	for _, dir := range []string{"evidence/private", "evidence/public"} {
		if err := os.MkdirAll(filepath.Join(product, dir), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	private := privateLocations(product)
	hidden := filepath.ToSlash(filepath.Join(product, "evidence", "private", "k.txt"))
	for _, arg := range []string{"file://" + hidden, "file:" + hidden, "file://localhost" + hidden, "--url=file://" + hidden, "file:" + strings.Replace(hidden, "private", "%70rivate", 1)} {
		if err := refusePrivateArguments(work, []string{arg}, private); err == nil {
			t.Errorf("%q was admitted", arg)
		}
	}
	linkFolder(t, filepath.Join(product, "evidence", "public"), filepath.Join(work, "link"))
	if err := refusePrivateArguments(work, []string{"link/../private/k.txt"}, private); err == nil {
		t.Error(`a path through a link and ".." was admitted`)
	}
	if err := refusePrivateArguments(work, []string{"link/k.txt", "link/../public/k.txt", "file:notes.txt"}, private); err != nil {
		t.Error(err)
	}
}

func TestGateExecScriptsJudgesTheRealArguments(t *testing.T) {
	root := t.TempDir()
	doc := hostPolicy(root)
	compile := func(arg workflow.Ref) *workflow.Program {
		t.Helper()
		raw, err := json.Marshal(workflow.Capability{
			SchemaVersion: 2, ID: "x", Revision: "1", Application: "demo-app", Description: "d",
			Parameters: []workflow.Parameter{{Name: "file", Type: "string", Sensitive: true}},
			Targets:    map[string]workflow.Selector{},
			Outcomes:   []workflow.OutcomeDef{{ID: "ok", Kind: "success", Description: "ok"}},
			Steps: []workflow.Step{
				{ID: "run", Kind: "exec_script", Effect: "read", Script: &workflow.ExecScriptSpec{Binary: "cat", Args: []workflow.Ref{arg}}, Output: "out", OutputType: "string", Next: "done"},
				{ID: "done", Kind: "conclude", Outcome: "ok"},
			},
			Limits: workflow.DefaultLimits(),
		})
		if err != nil {
			t.Fatal(err)
		}
		p, err := workflow.Compile(raw)
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	fromInput := compile(workflow.Ref{Source: "input", Key: "file"})
	inputs := func(text string) map[string]workflow.Value {
		return map[string]workflow.Value{"file": {Type: "string", Text: text}}
	}
	if err := doc.gateExecScripts(context.Background(), fromInput, inputs("notes.txt"), root); err != nil {
		t.Fatal(err)
	}
	secretPath := "/home/someone/.ssh/id_secret_name"
	err := doc.gateExecScripts(context.Background(), fromInput, inputs(secretPath), root)
	if err == nil || strings.Contains(err.Error(), "id_secret_name") {
		t.Fatalf("err = %v, want a refusal that does not repeat the input", err)
	}
	if err := doc.gateExecScripts(context.Background(), fromInput, inputs(root), root); err == nil || strings.Contains(err.Error(), root) {
		t.Fatalf("err = %v, want a refusal of the folder that holds private state", err)
	}
	doc.ScriptPolicy.AllowedArgvPatterns = []string{"cat notes.txt"}
	if err := doc.gateExecScripts(context.Background(), fromInput, inputs("other.txt"), root); err == nil {
		t.Fatal("exec_script ignored allowed_argv_patterns")
	}
	step := workflow.Step{ID: "run", Kind: "exec_script", Script: &workflow.ExecScriptSpec{Binary: "cat", Args: []workflow.Ref{{Source: "output", Key: "out"}}}}
	if err := validateHostStep(step, doc.ScriptPolicy); err == nil {
		t.Fatal("an argument no gate can judge was admitted")
	}
}

// The bundle must never say a script succeeded because it was allowed to run.
func TestScriptDispositionsFollowTheDispatch(t *testing.T) {
	root := t.TempDir()
	for _, tc := range []struct {
		name string
		argv []string
		// deny refuses the approval a program not known to be read-only needs.
		deny bool
		want []string
	}{
		{name: "completed", argv: []string{"echo", "hi"}, want: []string{"succeeded"}},
		{name: "refused by policy", argv: []string{"curl", "http://127.0.0.1"}, want: []string{"denied"}},
		{name: "refused by a person", argv: []string{"git", "status"}, deny: true},
		{name: "failed", argv: []string{"cat", filepath.Join(root, "absent")}, want: []string{"failed"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := json.Marshal(workflow.Capability{
				SchemaVersion: 2, ID: "x", Revision: "1", Application: "demo-app", Description: "d",
				Targets:  map[string]workflow.Selector{},
				Outcomes: []workflow.OutcomeDef{{ID: "ok", Kind: "success", Description: "ok"}},
				Steps: []workflow.Step{
					{ID: "run", Kind: "run_command", Effect: "read", Argv: tc.argv, Root: root, Next: "done"},
					{ID: "done", Kind: "conclude", Outcome: "ok"},
				},
				Limits: workflow.DefaultLimits(),
			})
			if err != nil {
				t.Fatal(err)
			}
			program, err := workflow.Compile(raw)
			if err != nil {
				t.Fatal(err)
			}
			doc := hostPolicy(root)
			session := computer.Session{ID: "s", RunID: "r", Epoch: 1, Window: computer.Window{PID: 100, ID: 7, Title: "Demo", Foreground: true}}
			recorder, err := NewRecorder(filepath.Join(t.TempDir(), "e"), program, []byte(`{"schema_version":1,"id":"c","criteria":[{"id":"c1","fact":"script.decision","required":true,"predicate":{"op":"exists"}}]}`), session, "")
			if err != nil {
				t.Fatal(err)
			}
			run, err := computer.StartRun(context.Background(), computer.RunOptions{Program: program, Desktop: stubDesktop{}, Session: session, ScriptRunner: doc.newScriptRunner(t.TempDir()), OnRecord: recorder.Record})
			if err != nil {
				t.Fatal(err)
			}
			if tc.deny {
				deadline := time.Now().Add(5 * time.Second)
				for run.Snapshot().Phase != workflow.AwaitingApproval {
					if time.Now().After(deadline) {
						t.Fatalf("no approval was asked for: %+v", run.Snapshot())
					}
					time.Sleep(5 * time.Millisecond)
				}
				state := run.Snapshot()
				if err := run.Send(context.Background(), computer.Control{Kind: "deny", ActionID: state.ActionID(program), ObservationID: state.Observation.ID, Epoch: state.Epoch}); err != nil {
					t.Fatal(err)
				}
			}
			result, _ := run.Wait(context.Background())
			if err := recorder.Finish(result, run.Interventions()); err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, action := range recorder.bundle.Actions {
				got = append(got, action.Disposition)
			}
			if !slices.Equal(got, tc.want) {
				t.Fatalf("dispositions = %v, want %v (phase %s: %s)", got, tc.want, result.State.Phase, result.State.Reason)
			}
		})
	}
}
