package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/policy"
	"github.com/bharathvbcr/Jarvis/internal/evidence"
	"github.com/bharathvbcr/Manvi/manvi/computer"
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
		pattern: regexp.MustCompile(`(?i)\brm\s+-[a-z]*r[a-z]*f[a-z]*\s+(/|~|\$HOME)\b|\brm\s+-[a-z]*f[a-z]*r[a-z]*\s+(/|~|\$HOME)\b`),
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
// PolicyDocument sandbox rules, hard shell-injection deny rules, and
// policy.check.command (DevCouncil policy.CommandGate) before dispatching to
// the native Rust broker.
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
		if len(doc.Sandbox.AllowedOrigins) > 0 && !slices.Contains(doc.Sandbox.AllowedOrigins, action.Origin) {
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

	for _, deny := range scriptInjectionDenyRules {
		if deny.pattern.MatchString(commandLine) {
			return ScriptGateVerdict{Allowed: false, Rule: deny.rule, Reason: deny.reason}
		}
	}

	if action.Kind == "eval_browser_script" {
		return ScriptGateVerdict{Allowed: true}
	}

	// Pre-check command string via DevCouncil policy.CommandGate (matching
	// Manvi/manvi/serve/policy.go policy.check.command).
	gate := policy.CommandGate{Root: root}
	var task *dc.Task
	enforceAllowlist := len(doc.Sandbox.AllowedCommands) > 0
	if enforceAllowlist {
		task = &dc.Task{
			ID:              "jarvis-sandbox-script",
			Title:           "Jarvis reviewed sandbox script policy",
			AllowedCommands: doc.Sandbox.AllowedCommands,
		}
	}
	decision := gate.EvaluateCommand(commandLine, task)
	if decision.Blocked() {
		if !enforceAllowlist && (decision.Rule == policy.RuleCommandNoLease || decision.Rule == policy.RuleCommandNotAllowed) {
			return ScriptGateVerdict{Allowed: true}
		}
		return ScriptGateVerdict{
			Allowed: false,
			Rule:    string(decision.Rule),
			Reason:  fmt.Sprintf("policy.check.command denied: %s", decision.Reason),
		}
	}
	return ScriptGateVerdict{Allowed: true}
}

func sandboxAllowsBinary(allowed []string, binary string) bool {
	if len(allowed) == 0 {
		return false
	}
	base := filepath.Base(binary)
	for _, entry := range allowed {
		if entry == binary {
			return true
		}
		if !strings.ContainsAny(entry, `/\`) && entry == base {
			return true
		}
	}
	return false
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
