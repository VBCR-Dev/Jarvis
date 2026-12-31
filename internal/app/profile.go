package app

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/bharathvbcr/Manvi/manvi/computer"
	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

// BankApplication is the synthetic bank. North and south are layouts of it,
// not separate applications.
const BankApplication = "jarvis-bank"

// InputsApplication is Vani's contact catalog. It is not a tenant of the bank.
const InputsApplication = "vani"

// ProfileKindInputs marks a profile the desktop loader must refuse. An empty
// window title is not this marker and is not a successful desktop load.
const ProfileKindInputs = "inputs"

// ErrDesktopRefusesInputs is returned by the desktop loader. Drift and qualify
// load profiles through that loader, so an inputs profile cannot be admitted
// by leaving its window title empty.
var ErrDesktopRefusesInputs = errors.New("desktop loader refuses an inputs profile")

// Profiles select a tenant/platform surface. Their policy can only narrow the
// reviewed application policy loaded from policies/<application>.json.
//
// A tenant runs many capabilities but an overlay specializes exactly one, which
// it names by capability_id and revision. Profiles therefore carry a set of
// overlays and each compile applies only the one naming that capability; a
// capability no overlay names compiles from the reviewed base. Overlay is the
// single-entry shorthand and is equivalent to a one-element Overlays.
//
// Kind "inputs" is a different loader (no window, no broker, no discovery).
// profile stays the desktop loader and refuses that kind.
type Profile struct {
	SchemaVersion   int                  `json:"schema_version"`
	Tenant          string               `json:"tenant"`
	Application     string               `json:"application"`
	Policy          string               `json:"policy"`
	Platforms       []string             `json:"platforms"`
	WindowTitle     string               `json:"window_title"`
	ReadOnlyTargets []computer.Selector  `json:"read_only_targets"`
	Overlay         string               `json:"overlay,omitempty"`
	Overlays        []string             `json:"overlays,omitempty"`
	Kind            string               `json:"kind,omitempty"`
	Parameters      []workflow.Parameter `json:"parameters,omitempty"`
}

// tenantOverlay is one reviewed specialization and the exact bytes it was read
// from, so evidence records what was applied rather than a re-serialization.
type tenantOverlay struct {
	Path    string
	Bytes   []byte
	Overlay workflow.Overlay
}

type tenantBinding struct {
	Profile      Profile
	Policy       PolicyDocument
	PolicyBytes  []byte
	PolicySHA256 string
	BindingBytes []byte
	// Overlays holds every reviewed specialization this tenant declares.
	Overlays []tenantOverlay
	// The remaining fields describe the overlay selected for one compile and
	// stay empty until compileForTenant chooses one.
	OverlayPath  string
	OverlayBytes []byte
	Overlay      *workflow.Overlay
}

// overlayFor returns the reviewed specialization naming this exact capability
// revision. Selection is by identity, never by position, so adding an overlay
// for one capability cannot change how another compiles.
func (b tenantBinding) overlayFor(id, revision string) (tenantOverlay, bool) {
	for _, o := range b.Overlays {
		if o.Overlay.CapabilityID == id && o.Overlay.Revision == revision {
			return o, true
		}
	}
	return tenantOverlay{}, false
}

func (a *App) profile(tenant string) (tenantBinding, error) {
	var out tenantBinding
	if err := validTenantName(tenant); err != nil {
		return out, errors.New("unknown tenant binding")
	}
	raw, err := readBounded(filepath.Join(a.cfg.Root, "profiles", tenant+".json"), 1<<20)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return out, errors.New("unknown tenant binding")
		}
		return out, err
	}
	var p Profile
	if err = workflow.DecodeStrict(raw, &p); err != nil {
		return out, err
	}
	if p.SchemaVersion != 1 || p.Tenant != tenant || p.Application == "" {
		return out, errors.New("profile identity mismatch")
	}
	// An inputs profile is refused here even when its window title is empty.
	// Empty is not rewritten into a successful inputs load.
	if p.Kind == ProfileKindInputs {
		return out, ErrDesktopRefusesInputs
	}
	if p.Kind != "" {
		return out, errors.New("unknown profile kind")
	}
	adapter := a.adapterFor(p.Application)
	return adapter.ResolveBinding(a, tenant, p, raw)
}

// assertOverlayWithinPolicy refuses overlay target rungs outside the reviewed
// allowlists. Overlays may only replace ladders with already-permitted selectors.
func assertOverlayWithinPolicy(o workflow.Overlay, policy PolicyDocument) error {
	for name, sel := range o.Targets {
		for i, rung := range sel.Ladder() {
			want := policySelectorFromWorkflow(rung)
			if policy.containsSelector(policy.ReadOnlyTargets, want) || policy.containsSelector(policy.EditableFields, want) {
				continue
			}
			return fmt.Errorf("overlay target %s rung %d widens policy with %s", name, i, want.label())
		}
	}
	return nil
}

func validateProgram(p *workflow.Program, profile Profile, policy PolicyDocument, unattended bool) error {
	for _, step := range p.Capability().Steps {
		if step.Kind == "conclude" {
			if !policy.AllowsStepKind(step.Kind) {
				return fmt.Errorf("step %s uses kind %q outside reviewed policy", step.ID, step.Kind)
			}
			continue
		}
		if !policy.AllowsStepKind(step.Kind) {
			return fmt.Errorf("step %s uses kind %q outside reviewed policy", step.ID, step.Kind)
		}
		if !policy.AllowsEffect(step.Effect) {
			return fmt.Errorf("step %s uses effect %q outside reviewed policy", step.ID, step.Effect)
		}
		if step.Effect == "change" && !policy.UnattendedChange && unattended {
			return fmt.Errorf("step %s requires unattended_change=true for unattended execution", step.ID)
		}
		selector := p.Capability().Targets[step.Target]
		if step.Kind == "extract" || step.Kind == "assert" || step.Kind == "branch" || step.Kind == "wait" {
			continue
		}
		if step.Kind == "set_value" || step.Kind == "type_text" {
			if !policyAllowsEditableLadder(policy, selector) {
				return errors.New("binding permits value entry only in reviewed editable fields")
			}
		}
		if step.Effect == "change" {
			continue
		}
		if !profileAllowsReadLadder(profile, selector) {
			return fmt.Errorf("read-effect step %s lacks a trusted profile binding", step.ID)
		}
	}
	return nil
}

func policyAllowsReadOnlyLadder(policy PolicyDocument, selector workflow.Selector) bool {
	for _, rung := range selector.Ladder() {
		if !policy.containsSelector(policy.ReadOnlyTargets, policySelectorFromWorkflow(rung)) {
			return false
		}
	}
	return len(selector.Ladder()) > 0
}

func policyAllowsEditableLadder(policy PolicyDocument, selector workflow.Selector) bool {
	for _, rung := range selector.Ladder() {
		if !policy.AllowsEditable(rung) {
			return false
		}
	}
	return len(selector.Ladder()) > 0
}

func profileAllowsReadLadder(profile Profile, selector workflow.Selector) bool {
	for _, rung := range selector.Ladder() {
		want := policySelectorFromWorkflow(rung)
		found := false
		for _, allowed := range profile.ReadOnlyTargets {
			if policySelectorFromComputer(allowed).equal(want) {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return len(selector.Ladder()) > 0
}
