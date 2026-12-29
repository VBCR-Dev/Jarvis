package app

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"slices"
	"strings"

	"github.com/bharathvbcr/Manvi/manvi/computer"
	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

// Gate profile names admitted in PolicyDocument.
const (
	GateProfileStrict = "strict"
	GateProfileFloor  = "floor"
)

// DefaultRiskThreshold is the default [0, 1] risk gate threshold when a policy
// does not specify risk_threshold explicitly.
const DefaultRiskThreshold = 0.8

// CanonicalFloorCategories are the immutable safety floor categories that
// cannot be removed by any policy or workspace overlay.
var CanonicalFloorCategories = []string{"send", "delete", "purchase", "payment", "credential"}

// PolicySelector is the reviewed allowlist shape for UI targets. It mirrors the
// current Selector fields (role/name/identifier/ancestor/visual) so policy
// documents stay tolerant while Manvi evolves workflow schema in parallel.
type PolicySelector struct {
	Visual     *workflow.VisualAnchor `json:"visual,omitempty"`
	Role       string                 `json:"role,omitempty"`
	Name       string                 `json:"name,omitempty"`
	Identifier string                 `json:"identifier,omitempty"`
	Ancestor   string                 `json:"ancestor,omitempty"`
}

// PolicyDocument is the reviewed application allowlist. Profiles and overlays
// may only narrow it — never widen windows, targets, kinds, effects, or the
// unattended_change flag.
type PolicyDocument struct {
	SchemaVersion      int              `json:"schema_version"`
	Application        string           `json:"application"`
	Windows            []string         `json:"windows"`
	EditableFields     []PolicySelector `json:"editable_fields"`
	ReadOnlyTargets    []PolicySelector `json:"read_only_targets"`
	PermittedStepKinds []string         `json:"permitted_step_kinds"`
	PermittedEffects   []string         `json:"permitted_effects"`
	SensitiveTargets   []PolicySelector `json:"sensitive_targets"`
	UnattendedChange   bool             `json:"unattended_change"`
	GateProfile        string           `json:"gate_profile,omitempty"`
	FloorCategories    []string         `json:"floor_categories,omitempty"`
	RiskThreshold      *float64         `json:"risk_threshold,omitempty"`
}

// PolicySHA256 returns the SHA-256 hex digest of the reviewed policy bytes.
// Callers must hash the exact on-disk document admitted into a run.
func PolicySHA256(raw []byte) string { return digest(raw) }

func (a *App) loadPolicy(application string) (PolicyDocument, []byte, string, error) {
	var p PolicyDocument
	if application == "" || strings.Contains(application, "/") || strings.Contains(application, `\`) || strings.Contains(application, "..") {
		return p, nil, "", errors.New("invalid policy application id")
	}
	raw, err := readBounded(filepath.Join(a.cfg.Root, "policies", application+".json"), 1<<20)
	if err != nil {
		return p, nil, "", err
	}
	if err = workflow.DecodeStrict(raw, &p); err != nil {
		return p, nil, "", err
	}
	if err = p.validate(); err != nil {
		return p, nil, "", err
	}
	if p.Application != application {
		return p, nil, "", errors.New("policy application identity mismatch")
	}
	return p, raw, PolicySHA256(raw), nil
}

func (p PolicyDocument) validate() error {
	if p.SchemaVersion != 1 || p.Application == "" {
		return errors.New("policy identity is invalid")
	}
	if len(p.Windows) == 0 {
		return errors.New("policy requires at least one window title")
	}
	seenWindow := map[string]bool{}
	for _, w := range p.Windows {
		if w == "" || seenWindow[w] {
			return errors.New("policy windows must be non-empty and unique")
		}
		seenWindow[w] = true
	}
	if len(p.PermittedStepKinds) == 0 || len(p.PermittedEffects) == 0 {
		return errors.New("policy requires permitted step kinds and effects")
	}
	for _, kind := range p.PermittedStepKinds {
		if kind == "" {
			return errors.New("policy permitted_step_kinds contains an empty value")
		}
	}
	for _, effect := range p.PermittedEffects {
		if effect != "read" && effect != "change" {
			return fmt.Errorf("policy permits unsupported effect %q", effect)
		}
	}
	for _, field := range []struct {
		name string
		list []PolicySelector
	}{
		{"editable_fields", p.EditableFields},
		{"read_only_targets", p.ReadOnlyTargets},
		{"sensitive_targets", p.SensitiveTargets},
	} {
		for _, s := range field.list {
			if err := s.validate(); err != nil {
				return fmt.Errorf("policy %s: %w", field.name, err)
			}
		}
	}
	switch strings.TrimSpace(p.GateProfile) {
	case "", GateProfileStrict, GateProfileFloor:
	default:
		return fmt.Errorf("policy gate_profile %q is not %q or %q", p.GateProfile, GateProfileStrict, GateProfileFloor)
	}
	if p.RiskThreshold != nil {
		if err := validateRiskThresholdBounds(*p.RiskThreshold); err != nil {
			return fmt.Errorf("policy risk_threshold: %w", err)
		}
	}
	for _, cat := range p.FloorCategories {
		if strings.TrimSpace(cat) == "" {
			return errors.New("policy floor_categories contains an empty value")
		}
	}
	return nil
}

func validateRiskThresholdBounds(v float64) error {
	if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 || v > 1 {
		return fmt.Errorf("must be a finite number in [0, 1], got %v", v)
	}
	return nil
}

// EffectiveGateProfile returns the policy's gate profile, defaulting to strict.
func (p PolicyDocument) EffectiveGateProfile() string {
	if prof := strings.TrimSpace(p.GateProfile); prof != "" {
		return prof
	}
	return GateProfileStrict
}

// EffectiveRiskThreshold returns the policy's risk threshold or DefaultRiskThreshold.
func (p PolicyDocument) EffectiveRiskThreshold() float64 {
	if p.RiskThreshold != nil {
		return *p.RiskThreshold
	}
	return DefaultRiskThreshold
}

// EffectiveFloorCategories returns the union of CanonicalFloorCategories and
// any extra policy-configured FloorCategories, ensuring canonical categories
// are never dropped.
func (p PolicyDocument) EffectiveFloorCategories() []string {
	out := make([]string, 0, len(CanonicalFloorCategories)+len(p.FloorCategories))
	seen := make(map[string]bool, len(CanonicalFloorCategories)+len(p.FloorCategories))
	for _, c := range CanonicalFloorCategories {
		out = append(out, c)
		seen[c] = true
	}
	for _, raw := range p.FloorCategories {
		c := strings.ToLower(strings.TrimSpace(raw))
		if c == "" || seen[c] {
			continue
		}
		out = append(out, c)
		seen[c] = true
	}
	return out
}

func gateProfileStrength(profile string) int {
	switch strings.ToLower(strings.TrimSpace(profile)) {
	case "", GateProfileStrict, "default":
		return 2
	case GateProfileFloor:
		return 1
	default:
		return 0
	}
}

// ValidateWorkspacePolicyOverride refuses untrusted workspace-local overlays or
// configs that attempt to disable confirmations/floor evaluation, downgrade
// GateProfile, remove floor-protected categories, or relax RiskThreshold
// (modeled on Freefall PR #112).
func ValidateWorkspacePolicyOverride(base PolicyDocument, rawOverlay []byte) error {
	if len(strings.TrimSpace(string(rawOverlay))) == 0 {
		return nil
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(rawOverlay, &fields); err != nil {
		return fmt.Errorf("workspace policy override is not a JSON object: %w", err)
	}
	for key, val := range fields {
		lower := strings.ToLower(strings.TrimSpace(key))
		switch lower {
		case "confirmations", "floor_enabled", "evaluator_enabled":
			var b bool
			if err := json.Unmarshal(val, &b); err != nil || !b {
				return fmt.Errorf("untrusted workspace overlay cannot disable %s", key)
			}
		case "disable_floor", "disable_confirmations", "bypass_floor":
			var b bool
			if err := json.Unmarshal(val, &b); err != nil || b {
				return fmt.Errorf("untrusted workspace overlay cannot set %s", key)
			}
		case "unattended_change":
			var b bool
			if err := json.Unmarshal(val, &b); err != nil {
				return fmt.Errorf("untrusted workspace overlay has invalid %s", key)
			}
			if b && !base.UnattendedChange {
				return errors.New("untrusted workspace overlay cannot enable unattended_change")
			}
		case "gate_profile":
			var prof string
			if err := json.Unmarshal(val, &prof); err != nil {
				return fmt.Errorf("untrusted workspace overlay has invalid gate_profile: %w", err)
			}
			norm := strings.ToLower(strings.TrimSpace(prof))
			if norm != GateProfileStrict && norm != GateProfileFloor {
				return fmt.Errorf("untrusted workspace overlay specifies unsupported gate_profile %q", prof)
			}
			if gateProfileStrength(norm) < gateProfileStrength(base.EffectiveGateProfile()) {
				return fmt.Errorf("untrusted workspace overlay cannot downgrade gate_profile from %q to %q", base.EffectiveGateProfile(), norm)
			}
		case "floor_categories":
			var cats []string
			if err := json.Unmarshal(val, &cats); err != nil {
				return fmt.Errorf("untrusted workspace overlay has invalid floor_categories: %w", err)
			}
			present := make(map[string]bool, len(cats))
			for _, c := range cats {
				present[strings.ToLower(strings.TrimSpace(c))] = true
			}
			for _, required := range base.EffectiveFloorCategories() {
				if !present[required] {
					return fmt.Errorf("untrusted workspace overlay cannot remove floor-protected category %q", required)
				}
			}
		case "risk_threshold":
			var threshold float64
			if err := json.Unmarshal(val, &threshold); err != nil {
				return fmt.Errorf("untrusted workspace overlay has invalid risk_threshold: %w", err)
			}
			if err := validateRiskThresholdBounds(threshold); err != nil {
				return fmt.Errorf("untrusted workspace overlay risk_threshold: %w", err)
			}
			if threshold > base.EffectiveRiskThreshold() {
				return fmt.Errorf("untrusted workspace overlay cannot relax risk_threshold from %.3f to %.3f", base.EffectiveRiskThreshold(), threshold)
			}
		}
	}
	return nil
}

func (s PolicySelector) validate() error {
	if s.Name == "" && s.Identifier == "" && s.Visual == nil {
		return errors.New("selector needs a name, identifier, or visual anchor")
	}
	if s.Visual != nil {
		if err := s.Visual.Validate(); err != nil {
			return err
		}
	}
	return nil
}

func (s PolicySelector) equal(other PolicySelector) bool {
	if s.Role != other.Role || s.Name != other.Name || s.Identifier != other.Identifier || s.Ancestor != other.Ancestor {
		return false
	}
	return visualEqual(s.Visual, other.Visual)
}

// visualEqual treats geometry as part of the allowlist identity. The digest
// only names the template; a larger search region or a different click point
// is a different selector.
func visualEqual(a, b *workflow.VisualAnchor) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func (s PolicySelector) label() string {
	if s.Name != "" {
		return s.Name
	}
	if s.Identifier != "" {
		return s.Identifier
	}
	if s.Visual != nil {
		return "visual:" + s.Visual.SHA256
	}
	return s.Role
}

func (s PolicySelector) toComputer() computer.Selector {
	return computer.Selector{Visual: s.Visual, Role: s.Role, Name: s.Name, Identifier: s.Identifier, AncestorName: s.Ancestor}
}

func policySelectorFromComputer(s computer.Selector) PolicySelector {
	return PolicySelector{Visual: s.Visual, Role: s.Role, Name: s.Name, Identifier: s.Identifier, Ancestor: s.AncestorName}
}

func policySelectorFromWorkflow(s workflow.Selector) PolicySelector {
	primary := s.Primary()
	return PolicySelector{Visual: primary.Visual, Role: primary.Role, Name: primary.Name, Identifier: primary.Identifier, Ancestor: primary.Ancestor}
}

func (p PolicyDocument) containsSelector(list []PolicySelector, want PolicySelector) bool {
	for _, allowed := range list {
		if allowed.equal(want) {
			return true
		}
	}
	return false
}

func (p PolicyDocument) AllowsWindow(title string) bool {
	return slices.Contains(p.Windows, title)
}

func (p PolicyDocument) AllowsReadOnly(s computer.Selector) bool {
	return p.containsSelector(p.ReadOnlyTargets, policySelectorFromComputer(s))
}

func (p PolicyDocument) AllowsEditable(s workflow.Selector) bool {
	return p.containsSelector(p.EditableFields, policySelectorFromWorkflow(s))
}

func (p PolicyDocument) AllowsStepKind(kind string) bool {
	return slices.Contains(p.PermittedStepKinds, kind)
}

func (p PolicyDocument) AllowsEffect(effect string) bool {
	return slices.Contains(p.PermittedEffects, effect)
}

func (p PolicyDocument) SensitiveComputerSelectors() []computer.Selector {
	out := make([]computer.Selector, 0, len(p.SensitiveTargets))
	for _, s := range p.SensitiveTargets {
		out = append(out, s.toComputer())
	}
	return out
}
