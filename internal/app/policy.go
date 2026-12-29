package app

import (
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/bharathvbcr/Manvi/manvi/childenv"
	"github.com/bharathvbcr/Manvi/manvi/computer"
	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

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

// ScriptPolicy defines reviewed host-plane allowlists for run_command,
// run_applescript, and run_browser_script steps in schema version 2 policies.
// Profiles and tenant overlays may only narrow these allowlists — never widen
// binaries, argv patterns, working directory roots, environment keys, or
// browser URL origins.
type ScriptPolicy struct {
	AllowedBinaries       []string `json:"allowed_binaries"`
	AllowedArgvPatterns   []string `json:"allowed_argv_patterns,omitempty"`
	AllowedRoots          []string `json:"allowed_roots"`
	AllowedEnvKeys        []string `json:"allowed_env_keys,omitempty"`
	AllowedBrowserOrigins []string `json:"allowed_browser_origins,omitempty"`
	AlwaysConfirmBinaries []string `json:"always_confirm_binaries,omitempty"`
	MaxOutputBytes        int      `json:"max_output_bytes,omitempty"`
	TimeoutSeconds        int      `json:"timeout_seconds,omitempty"`
}

// PolicyDocument is the reviewed application allowlist. Profiles and overlays
// may only narrow it — never widen windows, targets, kinds, effects, script
// policy rules, or the unattended_change flag.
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
	ScriptPolicy       *ScriptPolicy    `json:"script_policy,omitempty"`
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
	if (p.SchemaVersion != 1 && p.SchemaVersion != 2) || p.Application == "" {
		return errors.New("policy identity is invalid")
	}
	if p.SchemaVersion == 1 && p.ScriptPolicy != nil {
		return errors.New("schema_version 1 policy cannot declare script_policy; bump to schema_version 2")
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
	if p.ScriptPolicy != nil {
		if err := p.ScriptPolicy.validate(); err != nil {
			return fmt.Errorf("policy script_policy: %w", err)
		}
	}
	return nil
}

func (sp ScriptPolicy) validate() error {
	if len(sp.AllowedBinaries) == 0 {
		return errors.New("allowed_binaries must be non-empty")
	}
	seenBin := map[string]bool{}
	for _, b := range sp.AllowedBinaries {
		trimmed := strings.TrimSpace(b)
		if trimmed == "" || trimmed != b || strings.ContainsAny(b, "*? \t\r\n\x00") || strings.Contains(b, "..") {
			return fmt.Errorf("invalid or wildcard binary allowlist entry %q", b)
		}
		if seenBin[b] {
			return fmt.Errorf("duplicate allowed_binaries entry %q", b)
		}
		seenBin[b] = true
	}
	for _, pat := range sp.AllowedArgvPatterns {
		trimmed := strings.TrimSpace(pat)
		if trimmed == "" || trimmed == "*" || trimmed == "**" || strings.Trim(trimmed, "* ") == "" {
			return fmt.Errorf("invalid or wildcard-only argv pattern %q", pat)
		}
	}
	if len(sp.AllowedRoots) == 0 {
		return errors.New("allowed_roots must be non-empty")
	}
	seenRoot := map[string]bool{}
	for _, r := range sp.AllowedRoots {
		if strings.TrimSpace(r) == "" || !strings.HasPrefix(r, "/") || strings.ContainsRune(r, 0) {
			return fmt.Errorf("allowed_roots entry %q must be an absolute path", r)
		}
		for _, seg := range strings.Split(r, "/") {
			if seg == ".." {
				return fmt.Errorf("allowed_roots entry %q must not contain traversal", r)
			}
		}
		clean := filepath.Clean(r)
		if clean == string(filepath.Separator) {
			return errors.New("allowed_roots cannot permit filesystem root '/'")
		}
		if seenRoot[clean] {
			return fmt.Errorf("duplicate allowed_roots entry %q", r)
		}
		seenRoot[clean] = true
	}
	withheld := map[string]bool{}
	for _, k := range childenv.Withheld() {
		withheld[childenv.Key(k)] = true
	}
	seenEnv := map[string]bool{}
	for _, k := range sp.AllowedEnvKeys {
		if strings.TrimSpace(k) == "" || strings.ContainsAny(k, "=*? \t\r\n\x00") {
			return fmt.Errorf("invalid allowed_env_keys entry %q", k)
		}
		ck := childenv.Key(k)
		if withheld[ck] {
			return fmt.Errorf("allowed_env_keys cannot permit withheld secret %q", k)
		}
		if seenEnv[ck] {
			return fmt.Errorf("duplicate allowed_env_keys entry %q", k)
		}
		seenEnv[ck] = true
	}
	seenOrigin := map[string]bool{}
	for _, origin := range sp.AllowedBrowserOrigins {
		if err := validateOrigin(origin); err != nil {
			return fmt.Errorf("allowed_browser_origins %q: %w", origin, err)
		}
		if seenOrigin[origin] {
			return fmt.Errorf("duplicate allowed_browser_origins entry %q", origin)
		}
		seenOrigin[origin] = true
	}
	for _, b := range sp.AlwaysConfirmBinaries {
		if strings.TrimSpace(b) == "" || strings.ContainsAny(b, "*? \t\r\n\x00") {
			return fmt.Errorf("invalid always_confirm_binaries entry %q", b)
		}
	}
	if sp.MaxOutputBytes < 0 || sp.MaxOutputBytes > workflow.MaxArtifactBytes {
		return errors.New("max_output_bytes must be within 0..1048576")
	}
	if sp.TimeoutSeconds < 0 || sp.TimeoutSeconds > 300 {
		return errors.New("timeout_seconds must be within 0..300")
	}
	return nil
}

func validateOrigin(origin string) error {
	rest := ""
	switch {
	case strings.HasPrefix(origin, "https://"):
		rest = strings.TrimPrefix(origin, "https://")
	case strings.HasPrefix(origin, "http://"):
		rest = strings.TrimPrefix(origin, "http://")
	default:
		return errors.New("origin must start with http:// or https://")
	}
	if rest == "" || strings.ContainsAny(rest, "/*?# \t\r\n@") {
		return errors.New("origin must be scheme://host[:port] without wildcards or paths")
	}
	return nil
}

// ToComputerScriptPolicy converts a reviewed ScriptPolicy into the host-plane
// runner's ScriptPolicyConfig.
func (sp ScriptPolicy) ToComputerScriptPolicy(unattendedChange bool) computer.ScriptPolicyConfig {
	return computer.ScriptPolicyConfig{
		AllowedBinaries:       append([]string(nil), sp.AllowedBinaries...),
		AllowedArgvPatterns:   append([]string(nil), sp.AllowedArgvPatterns...),
		AllowedRoots:          append([]string(nil), sp.AllowedRoots...),
		AllowedEnvKeys:        append([]string(nil), sp.AllowedEnvKeys...),
		AllowedBrowserOrigins: append([]string(nil), sp.AllowedBrowserOrigins...),
		AlwaysConfirmBinaries: append([]string(nil), sp.AlwaysConfirmBinaries...),
		UnattendedChange:      unattendedChange,
		MaxOutputBytes:        sp.MaxOutputBytes,
		TimeoutSeconds:        sp.TimeoutSeconds,
	}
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
