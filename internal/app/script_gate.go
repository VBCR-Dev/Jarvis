package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strings"

	"github.com/bharathvbcr/Jarvis/internal/evidence"
	"github.com/bharathvbcr/Manvi/manvi/computer"
	"github.com/bharathvbcr/Manvi/manvi/serve"
)

// ScriptAction is the wire contract for sandboxed script actions sent to
// desktop-core (run_command, run_script, eval_browser_script).
type ScriptAction struct {
	ActionID      string   `json:"action_id"`
	ObservationID string   `json:"observation_id"`
	TargetID      string   `json:"target_id"`
	Kind          string   `json:"kind"`
	Argv          []string `json:"argv,omitempty"`
	Script        string   `json:"script,omitempty"`
	Interpreter   string   `json:"interpreter,omitempty"`
	WorkingDir    string   `json:"working_dir,omitempty"`
	TimeoutMS     uint64   `json:"timeout_ms,omitempty"`
	Origin        string   `json:"origin,omitempty"`
	Effect        string   `json:"effect"`
	ApprovalID    string   `json:"approval_id,omitempty"`
	RecoveryScope string   `json:"recovery_scope,omitempty"`
}

// ScriptReceipt mirrors desktop-core's Receipt for sandboxed script actions.
type ScriptReceipt struct {
	ActionID           string                    `json:"action_id"`
	Delivery           string                    `json:"delivery"`
	DispatchedAtMillis uint64                    `json:"dispatched_at_ms"`
	Verified           bool                      `json:"verified"`
	ScriptResult       *evidence.ScriptExecution `json:"script_result,omitempty"`
}

// ScriptGateVerdict is the pre-dispatch decision before calling Rust.
type ScriptGateVerdict struct {
	Allowed bool
	Rule    string
	Reason  string
}

type scriptHardDenyRule struct {
	rule    string
	reason  string
	pattern *regexp.Regexp
}

// scriptInjectionDenyRules mirrors the hard shell-injection deny rules from
// freefall/src/freefall/safety/gate.py.
var scriptInjectionDenyRules = []scriptHardDenyRule{
	{
		rule:    "script.injection.command_substitution",
		reason:  "command substitution ($(...) or backticks) is denied",
		pattern: regexp.MustCompile("(?s)(\\$\\(|`|<\\(|>\\()"),
	},
	{
		rule:    "script.injection.pipe_to_shell",
		reason:  "piping remote downloads into a shell interpreter is denied",
		pattern: regexp.MustCompile(`(?i)\b(curl|wget)\b[^|]*\|\s*(sh|bash|zsh|dash|ksh|python3?|node)\b`),
	},
	{
		rule:    "script.injection.destructive_rm",
		reason:  "destructive recursive delete on root or home is denied",
		pattern: regexp.MustCompile(`(?i)\brm\s+(-\S+\s+)*-\S*r\S*\s+(-\S+\s+)*["']?(/|~|\$HOME|\$\{HOME\})`),
	},
	{
		rule:    "script.injection.privilege_escalation",
		reason:  "privilege escalation commands (sudo/su/doas) are denied",
		pattern: regexp.MustCompile(`(?i)(^|[;&|\s])(sudo|su|doas|pkexec)\b`),
	},
	{
		rule:    "script.injection.reverse_shell",
		reason:  "raw socket or reverse-shell redirection is denied",
		pattern: regexp.MustCompile(`(?i)(/dev/tcp/|/dev/udp/|\bnc\s+.*-e\b|\bmkfifo\b)`),
	},
	{
		rule:    "script.injection.sensitive_state",
		reason:  "access to .local, .devcouncil, or credential files is denied",
		pattern: regexp.MustCompile(`(?i)(^|[/\\\s"'])(\.local|\.devcouncil|\.ssh|\.aws|\.gnupg|\.kube|\.netrc|\.git-credentials|/etc/shadow)(/|\\|\s|"|'|$)`),
	},
	{
		rule:    "script.injection.eval_exec",
		reason:  "dynamic shell eval/source indirection is denied",
		pattern: regexp.MustCompile(`(?i)(^|[;&|\s])(eval|source)\s+`),
	},
}

// CheckScriptCommand evaluates a script action against the reviewed
// PolicyDocument sandbox rules and the command gate before dispatching to the
// native Rust broker.
func CheckScriptCommand(doc PolicyDocument, action ScriptAction, root string) ScriptGateVerdict {
	if doc.Sandbox == nil {
		return ScriptGateVerdict{Allowed: false, Rule: "sandbox.missing", Reason: "policy does not declare sandbox capabilities"}
	}
	if !doc.AllowsEffect(action.Effect) {
		return ScriptGateVerdict{Allowed: false, Rule: "policy.effect_denied", Reason: fmt.Sprintf("effect %q is outside reviewed policy", action.Effect)}
	}
	if action.Effect == "change" && strings.TrimSpace(action.ApprovalID) == "" {
		return ScriptGateVerdict{Allowed: false, Rule: "approval_required", Reason: "change-effect script action requires a valid approval_id"}
	}

	if limit := doc.CompileSandboxManifest().MaxTimeoutMS; action.TimeoutMS > limit {
		return ScriptGateVerdict{Allowed: false, Rule: "sandbox.timeout_denied", Reason: fmt.Sprintf("timeout_ms %d exceeds the policy maximum %d", action.TimeoutMS, limit)}
	}

	var commandLine string
	var binary string
	switch action.Kind {
	case "run_command":
		if len(action.Argv) == 0 || strings.TrimSpace(action.Argv[0]) == "" {
			return ScriptGateVerdict{Allowed: false, Rule: "script.invalid", Reason: "run_command requires non-empty argv"}
		}
		binary = action.Argv[0]
		commandLine = strings.Join(action.Argv, " ")
		for _, arg := range action.Argv {
			if strings.ContainsAny(arg, "\x00\n\r") {
				return ScriptGateVerdict{Allowed: false, Rule: "script.injection.control_char", Reason: "control characters in argv are denied"}
			}
		}
	case "run_script":
		if strings.TrimSpace(action.Script) == "" {
			return ScriptGateVerdict{Allowed: false, Rule: "script.invalid", Reason: "run_script requires non-empty script"}
		}
		binary = action.Interpreter
		if binary == "" {
			binary = "/bin/sh"
		}
		commandLine = action.Script
	case "eval_browser_script":
		if strings.TrimSpace(action.Script) == "" {
			return ScriptGateVerdict{Allowed: false, Rule: "script.invalid", Reason: "eval_browser_script requires non-empty script"}
		}
		if !slices.Contains(doc.Sandbox.AllowedOrigins, action.Origin) {
			return ScriptGateVerdict{Allowed: false, Rule: "sandbox.origin_denied", Reason: fmt.Sprintf("browser origin %q is not allowlisted", action.Origin)}
		}
		binary = action.Interpreter
		if binary == "" {
			binary = "/bin/sh"
		}
		commandLine = action.Script
	default:
		return ScriptGateVerdict{Allowed: false, Rule: "script.unsupported_kind", Reason: fmt.Sprintf("unsupported script action kind %q", action.Kind)}
	}

	if !sandboxAllowsBinary(doc.Sandbox.AllowedBinaries, binary) {
		return ScriptGateVerdict{Allowed: false, Rule: "sandbox.binary_denied", Reason: fmt.Sprintf("binary %q is not in policy allowed_binaries", binary)}
	}
	if action.WorkingDir != "" && pathHitsDefaultDenied(action.WorkingDir) {
		return ScriptGateVerdict{Allowed: false, Rule: "script.injection.sensitive_state", Reason: "working directory targets denied state or credential path"}
	}

	if action.Kind == "eval_browser_script" {
		if deny, hit := scriptHardDeny(commandLine); hit {
			return ScriptGateVerdict{Allowed: false, Rule: deny.rule, Reason: deny.reason}
		}
		return ScriptGateVerdict{Allowed: true}
	}

	// The policy must name the commands it allows: with no allowed_commands,
	// nothing runs.
	decision, err := newCommandGate().CheckCommand(context.Background(), computer.CommandPolicyRequest{
		Command:          commandLine,
		AllowedCommands:  doc.Sandbox.AllowedCommands,
		EnforceAllowlist: true,
		Root:             root,
	})
	if err != nil {
		return ScriptGateVerdict{Allowed: false, Rule: "policy.command_gate_error", Reason: err.Error()}
	}
	if decision.Blocked() {
		return ScriptGateVerdict{Allowed: false, Rule: decision.Rule, Reason: "policy.check.command denied: " + decision.Reason}
	}
	return ScriptGateVerdict{Allowed: true}
}

// commandGate is the one judge of command lines, for the sandboxed broker
// actions and the host-plane steps alike: Jarvis's hard deny rules first, then
// Manvi's policy.check.command with DevCouncil's hard rules on.
type commandGate struct {
	server *serve.Server
}

func newCommandGate() computer.CommandPolicyGate {
	return commandGate{server: serve.New(io.Discard, serve.Options{Posture: serve.PostureHost, HardRules: true})}
}

func (g commandGate) CheckCommand(ctx context.Context, req computer.CommandPolicyRequest) (computer.CommandPolicyDecision, error) {
	if err := ctx.Err(); err != nil {
		return computer.CommandPolicyDecision{}, err
	}
	if deny, hit := scriptHardDeny(req.Command); hit {
		return computer.CommandPolicyDecision{Action: "deny", Rule: deny.rule, Severity: "hard", Reason: deny.reason}, nil
	}
	params := serve.CommandCheckParams{
		Command:          req.Command,
		HostArgv:         append([]string(nil), req.HostArgv...),
		AllowedCommands:  append([]string(nil), req.AllowedCommands...),
		EnforceAllowlist: req.EnforceAllowlist,
		Root:             req.Root,
	}
	if req.SecretGateStatus != "" {
		params.SecretGate = &serve.SecretGateReport{
			Status:    req.SecretGateStatus,
			Gate:      "script",
			Engine:    "jarvis-script-gate",
			Reason:    req.SecretGateReason,
			HitsTotal: req.SecretGateHits,
		}
	}
	d, serveErr := g.server.CheckCommand(params)
	if serveErr != nil {
		return computer.CommandPolicyDecision{}, fmt.Errorf("%s: %s", serveErr.Code, serveErr.Message)
	}
	return computer.CommandPolicyDecision{
		Action:   string(d.Action),
		Rule:     string(d.Rule),
		Severity: string(d.Severity),
		Reason:   d.Reason,
		Demoted:  d.Demoted,
	}, nil
}

func scriptHardDeny(commandLine string) (scriptHardDenyRule, bool) {
	for _, deny := range scriptInjectionDenyRules {
		if deny.pattern.MatchString(commandLine) {
			return deny, true
		}
	}
	return scriptHardDenyRule{}, false
}

// sandboxAllowsBinary matches exactly. A bare name admits only the bare name,
// not a file of that name in some other directory.
func sandboxAllowsBinary(allowed []string, binary string) bool {
	if len(allowed) == 0 {
		return false
	}
	return slices.Contains(allowed, binary)
}

// DispatchSandboxedScript pre-checks a script action against policy and hard
// injection rules, then dispatches it through the native desktop-core broker.
func DispatchSandboxedScript(ctx context.Context, client *computer.Client, session computer.Session, doc PolicyDocument, root string, action ScriptAction) (ScriptReceipt, error) {
	if client == nil {
		return ScriptReceipt{}, errors.New("native broker client required")
	}
	verdict := CheckScriptCommand(doc, action, root)
	if !verdict.Allowed {
		return ScriptReceipt{}, fmt.Errorf("%s: %s", verdict.Rule, verdict.Reason)
	}
	payload, err := json.Marshal(action)
	if err != nil {
		return ScriptReceipt{}, err
	}
	raw, err := client.Call(ctx, "act", &session, payload)
	if err != nil {
		return ScriptReceipt{}, err
	}
	var receipt ScriptReceipt
	if err := json.Unmarshal(raw, &receipt); err != nil {
		return ScriptReceipt{}, err
	}
	if receipt.ActionID != action.ActionID {
		return ScriptReceipt{}, errors.New("script receipt identity mismatch")
	}
	return receipt, nil
}
