package app

import (
	"errors"
	"fmt"
	"strings"
)

// TargetAdapter holds what differs between applications. It deliberately has no
// say in policy checks, program validation, privacy or how a session is opened:
// those run once, for every application, in App.profile, validateProgram,
// bankPrivacy and App.openAppSession.
type TargetAdapter interface {
	// Application returns the application this adapter handles, or empty for
	// the fallback desktop adapter.
	Application() string

	// NarrowBinding applies application rules to a binding that already passed
	// the reviewed policy. It may refuse or narrow it.
	NarrowBinding(a *App, binding tenantBinding) (tenantBinding, error)

	// ValidateStartOptions validates application-specific StartRequest fields.
	ValidateStartOptions(req StartRequest, binding tenantBinding) error

	// ValidateDiscoveryOptions validates application-specific DiscoveryRequest fields.
	ValidateDiscoveryOptions(req DiscoveryRequest, binding tenantBinding) error

	// LaunchArgs returns extra arguments for an owned target process. Only the
	// synthetic bank is ever launched; other targets are attached by PID.
	LaunchArgs(req StartRequest) []string
}

// RegisterAdapter registers a TargetAdapter for a specific application name.
// Passing an empty application name replaces the fallback desktop adapter.
func (a *App) RegisterAdapter(application string, adapter TargetAdapter) error {
	if adapter == nil {
		return errors.New("target adapter must not be nil")
	}
	if application != "" && (strings.Contains(application, "/") || strings.Contains(application, `\`) || strings.Contains(application, "..")) {
		return errors.New("invalid adapter application id")
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if application == "" {
		a.defaultAdapter = adapter
		return nil
	}
	if a.adapters == nil {
		a.adapters = map[string]TargetAdapter{}
	}
	a.adapters[application] = adapter
	return nil
}

// adapterFor resolves the registered TargetAdapter for an application name,
// falling back to the default DesktopAdapter.
func (a *App) adapterFor(application string) TargetAdapter {
	a.mu.Lock()
	defer a.mu.Unlock()
	if adapter, ok := a.adapters[application]; ok && adapter != nil {
		return adapter
	}
	if a.defaultAdapter != nil {
		return a.defaultAdapter
	}
	return &DesktopAdapter{}
}

// errPIDRequired is the one refusal for a target Jarvis cannot launch itself.
func errPIDRequired(application string) error {
	return fmt.Errorf("target PID is required for non-bank application %q: attach an existing pid", application)
}
