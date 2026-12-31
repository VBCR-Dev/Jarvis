package app

import (
	"context"
	"fmt"
	"io"
	"regexp"

	"github.com/bharathvbcr/Manvi/manvi/computer"
	"github.com/bharathvbcr/Manvi/manvi/serve"
)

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
		pattern: regexp.MustCompile(`(?i)\brm\s+(-\S+\s+)*-\S*r\S*\s+(-\S+\s+)*["']?(/|\\|[a-z]:|~|\$HOME|\$\{HOME\})`),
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

// commandGate is the one judge of a host-plane step's command line: Jarvis's hard
// deny rules first, then Manvi's policy.check.command with DevCouncil's hard rules
// on.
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
