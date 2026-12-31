package app

import (
	"context"
	"errors"
	"fmt"

	"github.com/bharathvbcr/Manvi/manvi/computer"
	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

// BankAdapter encapsulates all synthetic jarvis-bank logic: north and south
// layouts, fault/variant validation, bank program allowlist checks, and owned
// jarvis-bank process lifecycle.
type BankAdapter struct{}

func (b *BankAdapter) Application() string { return BankApplication }

func (b *BankAdapter) ResolveBinding(a *App, tenant string, p Profile, raw []byte) (tenantBinding, error) {
	if tenant != "north" && tenant != "south" {
		return tenantBinding{}, errors.New("unknown tenant binding")
	}
	return resolveDesktopBinding(a, p, raw, nil)
}

func (b *BankAdapter) ValidateStartOptions(req StartRequest, _ tenantBinding) error {
	switch req.Fault {
	case "", "none", "overlay", "delay", "missing-control", "duplicate-control", "commit-noop", "false-ack", "crash-after-commit", "permission-denied", "session-expired":
	default:
		return errors.New("unsupported bank fault")
	}
	switch req.Variant {
	case "", "none", "renamed-controls":
	default:
		return errors.New("unsupported bank variant")
	}
	if req.Variant == "renamed-controls" && req.Tenant != "south" {
		return errors.New("renamed-controls variant requires south tenant")
	}
	return nil
}

func (b *BankAdapter) ValidateDiscoveryOptions(_ DiscoveryRequest, _ tenantBinding) error {
	return nil
}

func (b *BankAdapter) PrivacyPolicy(binding tenantBinding, inputs map[string]workflow.Value) computer.PrivacyPolicy {
	return bankPrivacy(binding.Policy, inputs)
}

func (b *BankAdapter) OpenSession(ctx context.Context, a *App, opts TargetSessionOptions) (TargetSession, error) {
	var extraArgs []string
	if opts.Fault != "" && opts.Fault != "none" {
		extraArgs = append(extraArgs, "--fault", opts.Fault)
	}
	if opts.Variant != "" && opts.Variant != "none" {
		extraArgs = append(extraArgs, "--variant", opts.Variant)
	}
	mismatchErr := opts.MismatchError
	if mismatchErr == nil {
		mismatchErr = func(actualTitle string) error {
			return fmt.Errorf("attached window %q does not match expected title %q", actualTitle, opts.ExpectedTitle)
		}
	}
	return a.openBankSession(ctx, bankSessionOptions{
		RunID:               opts.RunID,
		Tenant:              opts.Tenant,
		PID:                 opts.PID,
		BankDirName:         opts.StateDirName,
		ExtraArgs:           extraArgs,
		ReadOnlyTargets:     opts.ReadOnlyTargets,
		ExpectedTitle:       opts.ExpectedTitle,
		OnAdmission:         opts.OnAdmission,
		MismatchError:       mismatchErr,
		IgnoreCleanupErrors: opts.IgnoreCleanupErrors,
	})
}

// The trusted application boundary owns privacy. Capability metadata can ask
// for additional protection; it cannot make bank entry fields public.
func bankPrivacy(policy PolicyDocument, inputs map[string]workflow.Value) computer.PrivacyPolicy {
	return defaultPrivacyPolicy(policy, inputs)
}
