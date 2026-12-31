package app

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/gussetfn"
	"github.com/bharathvbcr/Manvi/manvi/gussetcheck"
)

// DefaultFloorTimeout bounds each Gusset floor safety evaluation crossing.
const DefaultFloorTimeout = 2 * time.Second

// ErrFloorEngineNotLinked is returned when floor mode or the floor safety
// evaluator is requested in a CGO_ENABLED=0 (or unsupported platform) build
// without the linked Gusset Rust umbrella archive.
var ErrFloorEngineNotLinked = fmt.Errorf("floor safety evaluator requires the linked Gusset Rust archive (run `go run ./cmd/dev gusset`): %w", gussetcheck.ErrNotLinked)

// FloorDecision is the verdict decision returned by the floor safety evaluator.
type FloorDecision = gussetfn.FloorDecision

const (
	FloorDecisionAllow        = gussetfn.FloorDecisionAllow
	FloorDecisionFloorUnasked = gussetfn.FloorDecisionFloorUnasked
	FloorDecisionConfirm      = gussetfn.FloorDecisionConfirm
)

// FloorRequest is the input sent to the Gusset-hosted floor safety evaluator.
type FloorRequest = gussetfn.FloorRequest

// FloorVerdict is the deterministic verdict returned by the floor safety evaluator.
type FloorVerdict = gussetfn.FloorVerdict

// FloorClient wraps DevCouncil's Gusset-hosted floor safety evaluator with
// bounded context timeouts, fail-closed error handling, and untrusted
// workspace overlay rejection.
type FloorClient struct {
	policy  PolicyDocument
	timeout time.Duration
}

// NewFloorClient constructs a FloorClient enforcing policy with bounded call
// timeouts. If timeout <= 0, DefaultFloorTimeout is used.
func NewFloorClient(policy PolicyDocument, timeout time.Duration) *FloorClient {
	if timeout <= 0 {
		timeout = DefaultFloorTimeout
	}
	return &FloorClient{
		policy:  policy,
		timeout: timeout,
	}
}

// CheckFloorEngineLinked reports whether this binary links the Gusset Rust
// umbrella archive required for floor mode. On CGO_ENABLED=0 builds it returns
// ErrFloorEngineNotLinked so floor mode fails closed with an explicit diagnostic.
func CheckFloorEngineLinked() error {
	return checkFloorEngineLinked()
}

// Evaluate calls the Gusset Rust floor safety evaluator with a bounded timeout.
// On any error (including ErrPoisoned, ErrPanic, timeout, or ErrNotLinked), it
// fails closed by returning a FloorDecisionConfirm verdict alongside the error.
func (c *FloorClient) Evaluate(ctx context.Context, req FloorRequest) (FloorVerdict, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	callCtx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()

	verdict, err := evaluateFloorEngine(callCtx, req)
	if err != nil {
		return FloorVerdict{
			Decision: FloorDecisionConfirm,
			Code:     "FAIL_CLOSED",
			Reason:   fmt.Sprintf("floor evaluator failed closed: %v", err),
		}, err
	}
	return verdict, nil
}

// EvaluateGate extracts candidate action metadata from a RunView at a human
// gate and evaluates it under the floor safety policy.
func (c *FloorClient) EvaluateGate(ctx context.Context, v RunView) (FloorVerdict, error) {
	req := FloorRequest{
		GateProfile:     GateProfileFloor,
		Reason:          v.State.Reason,
		RiskThreshold:   c.policy.EffectiveRiskThreshold(),
		FloorCategories: c.policy.EffectiveFloorCategories(),
	}
	if c.policy.GateProfile != "" {
		req.GateProfile = c.policy.EffectiveGateProfile()
	}
	if v.State.StepIndex >= 0 && v.State.StepIndex < len(v.Capability.Steps) {
		step := v.Capability.Steps[v.State.StepIndex]
		req.ActionKind = step.Kind
		req.Effect = step.Effect
		if step.Target != "" {
			if sel, ok := v.Capability.Targets[step.Target]; ok {
				primary := sel.Primary()
				req.TargetName = primary.Name
				req.TargetRole = primary.Role
			} else {
				req.TargetName = step.Target
			}
		}
	}
	if req.TargetName == "" {
		req.TargetName = v.PendingActionID
	}
	return c.Evaluate(ctx, req)
}

// ValidateRiskThreshold validates that threshold is finite and within [0, 1]
// through the Gusset Rust evaluator.
func (c *FloorClient) ValidateRiskThreshold(ctx context.Context, threshold float64) error {
	if ctx == nil {
		ctx = context.Background()
	}
	callCtx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	return validateFloorRiskThreshold(callCtx, threshold)
}

// RedactAuthorization scrubs an Authorization header value fail-closed through
// the Gusset Rust evaluator. On any engine error, non-empty inputs fail closed
// to "[REDACTED]".
func (c *FloorClient) RedactAuthorization(ctx context.Context, headerValue string) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	callCtx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	redacted, err := redactFloorAuthorization(callCtx, headerValue)
	if err != nil {
		if strings.TrimSpace(headerValue) == "" {
			return "", err
		}
		return "[REDACTED]", err
	}
	return redacted, nil
}

// ValidateWorkspaceOverlay refuses untrusted workspace policy overrides that
// attempt to weaken GateProfile, remove floor categories, disable confirmations,
// or relax RiskThreshold.
func (c *FloorClient) ValidateWorkspaceOverlay(rawOverlay []byte) error {
	return ValidateWorkspacePolicyOverride(c.policy, rawOverlay)
}

// FloorSelfTestPanic verifies Gusset's I2 panic firewall against the floor
// evaluator handler on a throwaway handle.
func FloorSelfTestPanic(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	callCtx, cancel := context.WithTimeout(ctx, DefaultFloorTimeout)
	defer cancel()
	return floorSelfTestPanic(callCtx)
}

func wrapFloorEngineErr(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, gussetfn.ErrUnsupported) || errors.Is(err, gussetcheck.ErrNotLinked) {
		return ErrFloorEngineNotLinked
	}
	return err
}
