package app

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"strings"

	"github.com/bharathvbcr/Manvi/manvi/computer"
	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

// TargetSession represents an attached desktop session owned by a TargetAdapter.
type TargetSession interface {
	Client() *computer.Client
	Session() computer.Session
	Close(failure *error, resolve func() computer.Session)
}

// TargetSessionOptions holds the parameters for opening a desktop session.
type TargetSessionOptions struct {
	RunID               string
	Tenant              string
	PID                 uint32
	StateDirName        string
	Fault               string
	Variant             string
	ReadOnlyTargets     []computer.Selector
	ExpectedTitle       string
	OnAdmission         func(computer.AttachmentReadiness)
	MismatchError       func(actualTitle string) error
	IgnoreCleanupErrors bool
}

// TargetAdapter encapsulates application-class-specific binding resolution,
// run/discovery option validation, program validation, privacy policy, and
// desktop session lifecycle.
type TargetAdapter interface {
	// Application returns the canonical application name this adapter handles,
	// or empty string for the default/fallback desktop adapter.
	Application() string

	// ResolveBinding validates a decoded desktop Profile against its reviewed
	// PolicyDocument and any application-specific rules and returns the
	// resolved tenantBinding.
	ResolveBinding(a *App, tenant string, p Profile, raw []byte) (tenantBinding, error)

	// ValidateStartOptions validates application-specific StartRequest fields.
	ValidateStartOptions(req StartRequest, binding tenantBinding) error

	// ValidateDiscoveryOptions validates application-specific DiscoveryRequest fields.
	ValidateDiscoveryOptions(req DiscoveryRequest, binding tenantBinding) error

	// ValidateProgram validates a compiled workflow.Program against the tenant
	// binding's profile and reviewed policy document.
	ValidateProgram(p *workflow.Program, binding tenantBinding) error

	// PrivacyPolicy builds the computer.PrivacyPolicy for a run or discovery session.
	PrivacyPolicy(binding tenantBinding, inputs map[string]workflow.Value) computer.PrivacyPolicy

	// OpenSession attaches (or launches, for owned synthetic targets) the
	// application window and returns a TargetSession that must be closed when done.
	OpenSession(ctx context.Context, a *App, opts TargetSessionOptions) (TargetSession, error)
}

// RegisterAdapter registers a TargetAdapter for a specific application name.
// Passing an empty application name replaces the default fallback desktop adapter.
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

func validTenantName(tenant string) error {
	if tenant == "" || strings.Contains(tenant, "/") || strings.Contains(tenant, `\`) || strings.Contains(tenant, "..") || !parameterName.MatchString(tenant) {
		return errors.New("unknown tenant binding")
	}
	return nil
}

// resolveDesktopBinding performs the shared desktop profile-to-policy binding
// checks enforced by all desktop TargetAdapters. It fails closed whenever a
// profile or overlay attempts to widen its reviewed PolicyDocument allowlist.
func resolveDesktopBinding(a *App, p Profile, raw []byte, allowPolicyOverride func(Profile) (string, bool)) (tenantBinding, error) {
	var out tenantBinding
	if p.WindowTitle == "" {
		return out, errors.New("profile identity mismatch")
	}
	if err := validateParameterList(p.Parameters, false); err != nil {
		return out, err
	}
	if p.Policy == "" {
		p.Policy = p.Application
	}
	expectedPolicyApp := p.Application
	if p.Policy != p.Application {
		if allowPolicyOverride != nil {
			if overrideApp, ok := allowPolicyOverride(p); ok {
				expectedPolicyApp = overrideApp
			} else {
				return out, errors.New("profile policy reference must match application")
			}
		} else {
			return out, errors.New("profile policy reference must match application")
		}
	}
	supported := false
	for _, platform := range p.Platforms {
		if platform == runtime.GOOS {
			supported = true
		}
	}
	if !supported {
		return out, errors.New("profile does not support this platform")
	}
	policy, policyBytes, policySHA, err := a.loadPolicy(p.Policy)
	if err != nil {
		return out, err
	}
	if policy.Application != expectedPolicyApp {
		return out, errors.New("profile application does not match reviewed policy")
	}
	if !policy.AllowsWindow(p.WindowTitle) {
		return out, fmt.Errorf("profile window %q is outside reviewed policy", p.WindowTitle)
	}
	for _, target := range p.ReadOnlyTargets {
		if !policy.AllowsReadOnly(target) {
			return out, fmt.Errorf("binding attempts to widen input policy for %s", target.Name)
		}
	}
	out = tenantBinding{
		Profile:      p,
		Policy:       policy,
		PolicyBytes:  policyBytes,
		PolicySHA256: policySHA,
		BindingBytes: raw,
	}
	paths := p.Overlays
	if p.Overlay != "" {
		paths = append([]string{p.Overlay}, paths...)
	}
	for _, path := range paths {
		overlayRaw, err := readBounded(a.resolve(path), workflow.MaxArtifactBytes)
		if err != nil {
			return out, err
		}
		o, err := workflow.DecodeOverlay(overlayRaw)
		if err != nil {
			return out, err
		}
		if o.Tenant != p.Tenant {
			return out, errors.New("overlay tenant does not match profile")
		}
		if err = assertOverlayWithinPolicy(o, policy); err != nil {
			return out, err
		}
		// Two overlays naming one capability revision would make the applied
		// specialization depend on ordering. Refuse rather than pick.
		if _, duplicate := out.overlayFor(o.CapabilityID, o.Revision); duplicate {
			return out, fmt.Errorf("tenant declares two overlays for %s revision %s", o.CapabilityID, o.Revision)
		}
		out.Overlays = append(out.Overlays, tenantOverlay{Path: path, Bytes: overlayRaw, Overlay: o})
	}
	return out, nil
}

// defaultPrivacyPolicy builds a computer.PrivacyPolicy from the reviewed
// PolicyDocument's sensitive selectors and any non-empty string input values.
func defaultPrivacyPolicy(policy PolicyDocument, inputs map[string]workflow.Value) computer.PrivacyPolicy {
	p := computer.PrivacyPolicy{SensitiveTargets: policy.SensitiveComputerSelectors()}
	for _, v := range inputs {
		if v.Type == "string" && v.Text != "" {
			p.Watched = append(p.Watched, v.Text)
		}
	}
	return p
}
