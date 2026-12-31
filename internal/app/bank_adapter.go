package app

import "errors"

// BankAdapter holds the synthetic jarvis-bank rules: its north and south
// layouts, and the fault and variant switches of the owned bank process.
type BankAdapter struct{}

func (b *BankAdapter) Application() string { return BankApplication }

func (b *BankAdapter) NarrowBinding(_ *App, binding tenantBinding) (tenantBinding, error) {
	if binding.Profile.Tenant != "north" && binding.Profile.Tenant != "south" {
		return tenantBinding{}, errors.New("unknown tenant binding")
	}
	return binding, nil
}

func (b *BankAdapter) ValidateStartOptions(req StartRequest, binding tenantBinding) error {
	switch req.Fault {
	case "", "none", "overlay", "delay", "missing-control", "duplicate-control", "commit-noop", "false-ack", "crash-after-commit", "uncertain-delivery", "permission-denied", "session-expired":
	default:
		return errors.New("unsupported bank fault")
	}
	switch req.Variant {
	case "", "none", "renamed-controls":
	default:
		return errors.New("unsupported bank variant")
	}
	if req.Variant == "renamed-controls" && binding.Profile.Tenant != "south" {
		return errors.New("renamed-controls variant requires south tenant")
	}
	return nil
}

func (b *BankAdapter) ValidateDiscoveryOptions(DiscoveryRequest, tenantBinding) error { return nil }

func (b *BankAdapter) LaunchArgs(req StartRequest) []string {
	var args []string
	if req.Fault != "" && req.Fault != "none" {
		args = append(args, "--fault", req.Fault)
	}
	if req.Variant != "" && req.Variant != "none" {
		args = append(args, "--variant", req.Variant)
	}
	return args
}
