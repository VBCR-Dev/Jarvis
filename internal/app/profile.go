package app

import (
	"errors"
	"fmt"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/bharathvbcr/Manvi/manvi/childenv"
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
	ScriptPolicy    *ScriptPolicy        `json:"script_policy,omitempty"`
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
	if tenant != "north" && tenant != "south" {
		return out, errors.New("unknown tenant binding")
	}
	raw, err := readBounded(filepath.Join(a.cfg.Root, "profiles", tenant+".json"), 1<<20)
	if err != nil {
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
	if p.WindowTitle == "" {
		return out, errors.New("profile identity mismatch")
	}
	if err = validateParameterList(p.Parameters, false); err != nil {
		return out, err
	}
	if p.Policy == "" {
		p.Policy = p.Application
	}
	if p.Policy != p.Application {
		return out, errors.New("profile policy reference must match application")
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
	if policy.Application != p.Application {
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
	if p.ScriptPolicy != nil {
		if err := assertScriptPolicyNarrowing(policy.ScriptPolicy, p.ScriptPolicy); err != nil {
			return out, fmt.Errorf("profile script_policy widens reviewed policy: %w", err)
		}
	}
	out = tenantBinding{Profile: p, Policy: policy, PolicyBytes: policyBytes, PolicySHA256: policySHA, BindingBytes: raw}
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
	if o.ScriptPolicy != nil {
		if err := assertOverlayScriptPolicyNarrowing(policy.ScriptPolicy, o.ScriptPolicy); err != nil {
			return fmt.Errorf("overlay script_policy widens policy: %w", err)
		}
	}
	return nil
}

// assertScriptPolicyNarrowing refuses any profile ScriptPolicy that introduces
// script execution without a reviewed base or widens binaries, argv patterns,
// working directory roots, env keys, browser origins, output limits, or timeout.
func assertScriptPolicyNarrowing(base, narrow *ScriptPolicy) error {
	if narrow == nil {
		return nil
	}
	if base == nil {
		return errors.New("reviewed policy does not declare script_policy")
	}
	if err := narrow.validate(); err != nil {
		return err
	}
	return assertScriptAllowlistsSubset(base, narrow.AllowedBinaries, narrow.AllowedArgvPatterns, narrow.AllowedRoots, narrow.AllowedEnvKeys, narrow.AllowedBrowserOrigins, narrow.MaxOutputBytes, narrow.TimeoutSeconds)
}

func assertOverlayScriptPolicyNarrowing(base *ScriptPolicy, over *workflow.ScriptPolicyOverlay) error {
	if over == nil {
		return nil
	}
	if base == nil {
		return errors.New("reviewed policy does not declare script_policy")
	}
	return assertScriptAllowlistsSubset(base, over.AllowedBinaries, over.AllowedArgvPatterns, over.AllowedRoots, over.AllowedEnvKeys, over.AllowedBrowserOrigins, over.MaxOutputBytes, over.TimeoutSeconds)
}

func assertScriptAllowlistsSubset(base *ScriptPolicy, binaries, argvPatterns, roots, envKeys, origins []string, maxOutput, timeout int) error {
	for _, b := range binaries {
		if !slices.Contains(base.AllowedBinaries, b) {
			return fmt.Errorf("binary %q is outside reviewed allowed_binaries", b)
		}
	}
	if len(base.AllowedArgvPatterns) > 0 {
		for _, pat := range argvPatterns {
			if !slices.Contains(base.AllowedArgvPatterns, pat) {
				return fmt.Errorf("argv pattern %q is outside reviewed allowed_argv_patterns", pat)
			}
		}
	} else if len(argvPatterns) > 0 {
		for _, pat := range argvPatterns {
			trimmed := strings.TrimSpace(pat)
			if trimmed == "" || trimmed == "*" || trimmed == "**" {
				return fmt.Errorf("invalid argv pattern %q", pat)
			}
		}
	}
	for _, r := range roots {
		if !pathWithinAllowedRoots(r, base.AllowedRoots) {
			return fmt.Errorf("root %q is outside reviewed allowed_roots", r)
		}
	}
	allowedEnv := map[string]bool{}
	for _, k := range base.AllowedEnvKeys {
		allowedEnv[childenv.Key(k)] = true
	}
	for _, k := range envKeys {
		if !allowedEnv[childenv.Key(k)] {
			return fmt.Errorf("env key %q is outside reviewed allowed_env_keys", k)
		}
	}
	for _, origin := range origins {
		if !slices.Contains(base.AllowedBrowserOrigins, origin) {
			return fmt.Errorf("browser origin %q is outside reviewed allowed_browser_origins", origin)
		}
	}
	if maxOutput > 0 && base.MaxOutputBytes > 0 && maxOutput > base.MaxOutputBytes {
		return fmt.Errorf("max_output_bytes %d exceeds reviewed limit %d", maxOutput, base.MaxOutputBytes)
	}
	if timeout > 0 && base.TimeoutSeconds > 0 && timeout > base.TimeoutSeconds {
		return fmt.Errorf("timeout_seconds %d exceeds reviewed limit %d", timeout, base.TimeoutSeconds)
	}
	return nil
}

func pathWithinAllowedRoots(candidate string, allowedRoots []string) bool {
	if strings.TrimSpace(candidate) == "" || !strings.HasPrefix(candidate, "/") || strings.ContainsRune(candidate, 0) {
		return false
	}
	for _, seg := range strings.Split(candidate, "/") {
		if seg == ".." {
			return false
		}
	}
	cleanCandidate := filepath.Clean(candidate)
	for _, root := range allowedRoots {
		cleanRoot := filepath.Clean(root)
		if cleanRoot == string(filepath.Separator) || !filepath.IsAbs(cleanRoot) {
			continue
		}
		if cleanCandidate == cleanRoot {
			return true
		}
		rel, err := filepath.Rel(cleanRoot, cleanCandidate)
		if err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel) {
			return true
		}
	}
	return false
}

// effectiveScriptPolicy returns the narrowest ScriptPolicy across the reviewed
// PolicyDocument, Profile, and selected capability Overlay.
func effectiveScriptPolicy(policy PolicyDocument, profile Profile, overlay *workflow.Overlay) *ScriptPolicy {
	if policy.ScriptPolicy == nil {
		return nil
	}
	eff := *policy.ScriptPolicy
	eff.AllowedBinaries = append([]string(nil), eff.AllowedBinaries...)
	eff.AllowedArgvPatterns = append([]string(nil), eff.AllowedArgvPatterns...)
	eff.AllowedRoots = append([]string(nil), eff.AllowedRoots...)
	eff.AllowedEnvKeys = append([]string(nil), eff.AllowedEnvKeys...)
	eff.AllowedBrowserOrigins = append([]string(nil), eff.AllowedBrowserOrigins...)
	eff.AlwaysConfirmBinaries = append([]string(nil), eff.AlwaysConfirmBinaries...)

	if profile.ScriptPolicy != nil {
		eff.AllowedBinaries = append([]string(nil), profile.ScriptPolicy.AllowedBinaries...)
		if len(profile.ScriptPolicy.AllowedArgvPatterns) > 0 {
			eff.AllowedArgvPatterns = append([]string(nil), profile.ScriptPolicy.AllowedArgvPatterns...)
		}
		eff.AllowedRoots = append([]string(nil), profile.ScriptPolicy.AllowedRoots...)
		if profile.ScriptPolicy.AllowedEnvKeys != nil {
			eff.AllowedEnvKeys = append([]string(nil), profile.ScriptPolicy.AllowedEnvKeys...)
		}
		if profile.ScriptPolicy.AllowedBrowserOrigins != nil {
			eff.AllowedBrowserOrigins = append([]string(nil), profile.ScriptPolicy.AllowedBrowserOrigins...)
		}
		if profile.ScriptPolicy.MaxOutputBytes > 0 {
			eff.MaxOutputBytes = profile.ScriptPolicy.MaxOutputBytes
		}
		if profile.ScriptPolicy.TimeoutSeconds > 0 {
			eff.TimeoutSeconds = profile.ScriptPolicy.TimeoutSeconds
		}
	}
	if overlay != nil && overlay.ScriptPolicy != nil {
		ov := overlay.ScriptPolicy
		if len(ov.AllowedBinaries) > 0 {
			eff.AllowedBinaries = append([]string(nil), ov.AllowedBinaries...)
		}
		if len(ov.AllowedArgvPatterns) > 0 {
			eff.AllowedArgvPatterns = append([]string(nil), ov.AllowedArgvPatterns...)
		}
		if len(ov.AllowedRoots) > 0 {
			eff.AllowedRoots = append([]string(nil), ov.AllowedRoots...)
		}
		if ov.AllowedEnvKeys != nil {
			eff.AllowedEnvKeys = append([]string(nil), ov.AllowedEnvKeys...)
		}
		if ov.AllowedBrowserOrigins != nil {
			eff.AllowedBrowserOrigins = append([]string(nil), ov.AllowedBrowserOrigins...)
		}
		if ov.MaxOutputBytes > 0 {
			eff.MaxOutputBytes = ov.MaxOutputBytes
		}
		if ov.TimeoutSeconds > 0 {
			eff.TimeoutSeconds = ov.TimeoutSeconds
		}
	}
	return &eff
}

func validateBankProgram(p *workflow.Program, profile Profile, policy PolicyDocument) error {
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
		if step.Effect == "change" && !policy.UnattendedChange {
			// Change-effect steps remain expressible; unattended_change=false means
			// the host must not treat them as silently auto-approved. Admission of
			// assisted/human control is enforced by the runner, not by deleting the kind.
		}
		if step.IsScript() {
			sp := effectiveScriptPolicy(policy, profile, nil)
			if sp == nil {
				return fmt.Errorf("script step %s rejected: reviewed policy has no script_policy", step.ID)
			}
			if !pathWithinAllowedRoots(step.Root, sp.AllowedRoots) {
				return fmt.Errorf("script step %s root %q is outside allowed_roots", step.ID, step.Root)
			}
			allowedEnv := map[string]bool{}
			for _, k := range sp.AllowedEnvKeys {
				allowedEnv[childenv.Key(k)] = true
			}
			for _, k := range step.EnvKeys {
				if !allowedEnv[childenv.Key(k)] {
					return fmt.Errorf("script step %s env key %q is outside allowed_env_keys", step.ID, k)
				}
			}
			if step.Kind == "run_browser_script" && !slices.Contains(sp.AllowedBrowserOrigins, step.Origin) {
				return fmt.Errorf("script step %s origin %q is outside allowed_browser_origins", step.ID, step.Origin)
			}
			continue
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

// The trusted application boundary owns privacy. Capability metadata can ask
// for additional protection; it cannot make bank entry fields public.
func bankPrivacy(policy PolicyDocument, inputs map[string]workflow.Value) computer.PrivacyPolicy {
	p := computer.PrivacyPolicy{SensitiveTargets: policy.SensitiveComputerSelectors()}
	for _, v := range inputs {
		if v.Type == "string" && v.Text != "" {
			p.Watched = append(p.Watched, v.Text)
		}
	}
	return p
}
