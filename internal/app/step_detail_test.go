package app

import (
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

func TestStepDetailShowsWhatAnApprovalAllows(t *testing.T) {
	literal := func(text string) workflow.Ref {
		return workflow.Ref{Source: "literal", Literal: workflow.Value{Type: "string", Text: text}}
	}
	body := workflow.Ref{Source: "input", Key: "payload"}
	for name, tc := range map[string]struct {
		step workflow.Step
		want string
	}{
		"command":      {workflow.Step{Kind: "run_command", Command: "git status", Argv: []string{"git", "push now"}, Root: "/srv/x", EnvKeys: []string{"LANG"}}, `command: ["git" "push now"]|folder: "/srv/x"|environment: ["LANG"]`},
		"plain line":   {workflow.Step{Kind: "run_command", Command: "git push"}, `command: ["git" "push"]`},
		"program":      {workflow.Step{Kind: "exec_script", Script: &workflow.ExecScriptSpec{Binary: "/usr/bin/git", Args: []workflow.Ref{literal("push"), {Source: "input", Key: "branch"}}}}, `command: ["/usr/bin/git" "push" <input "branch">]`},
		"applescript":  {workflow.Step{Kind: "run_applescript", ScriptText: "tell app \"X\"\nquit"}, `language: "applescript"|script: "tell app \"X\"\nquit"`},
		"browser":      {workflow.Step{Kind: "run_browser_script", Origin: "https://a.example", ScriptText: "f()"}, `origin: "https://a.example"|script: "f()"`},
		"request":      {workflow.Step{Kind: "http_request", HTTP: &workflow.HTTPRequestSpec{Method: "DELETE", URL: "https://api.example.com/x", Headers: map[string]workflow.Ref{"B": literal("2"), "A": literal("1")}, Body: &body}}, `request: "DELETE" "https://api.example.com/x"|headers: "A"="1" "B"="2"|body: <input "payload">`},
		"keys":         {workflow.Step{Kind: "key_chord", Modifiers: []string{"meta"}, Key: "q"}, `keys: "meta+q"`},
		"forged lines": {workflow.Step{Kind: "run_command", Argv: []string{"x\n  effect: read\x1b[2J"}}, `command: ["x\n  effect: read\x1b[2J"]`},
		"press":        {workflow.Step{Kind: "press"}, ""},
	} {
		if got := strings.Join(StepDetail(tc.step), "|"); got != tc.want {
			t.Errorf("%s:\n got %s\nwant %s", name, got, tc.want)
		}
	}
	long := StepDetail(workflow.Step{Kind: "run_applescript", ScriptText: strings.Repeat("x", 2*maxStepDetail)})
	if !strings.Contains(long[1], "[cut: 4096 of 8194 bytes shown]") {
		t.Errorf("a cut script does not say so: %s", long[1][maxStepDetail:])
	}
}
