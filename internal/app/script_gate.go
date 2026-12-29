package app

import (
	"context"
	"fmt"
	"io"

	"github.com/bharathvbcr/Manvi/manvi/computer"
	"github.com/bharathvbcr/Manvi/manvi/serve"
)

// serveCommandGate adapts Manvi's in-process serve.Server (policy.check.command)
// to computer.CommandPolicyGate with PostureHost and HardRules enabled.
type serveCommandGate struct {
	server *serve.Server
}

func newServeCommandGate() *serveCommandGate {
	return &serveCommandGate{
		server: serve.New(io.Discard, serve.Options{
			Posture:   serve.PostureHost,
			HardRules: true,
		}),
	}
}

func (g *serveCommandGate) CheckCommand(_ context.Context, req computer.CommandPolicyRequest) (computer.CommandPolicyDecision, error) {
	params := serve.CommandCheckParams{
		Command:          req.Command,
		HostArgv:         append([]string(nil), req.HostArgv...),
		AllowedCommands:  append([]string(nil), req.AllowedCommands...),
		EnforceAllowlist: true,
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

func newScriptRunnerForBinding(binding tenantBinding) *computer.ScriptRunner {
	eff := effectiveScriptPolicy(binding.Policy, binding.Profile, binding.Overlay)
	if eff == nil {
		return nil
	}
	return computer.NewScriptRunner(eff.ToComputerScriptPolicy(binding.Policy.UnattendedChange), newServeCommandGate())
}
