package app

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/bharathvbcr/Manvi/manvi/computer"
	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

// fastPathAuditEvent records whether an ad-hoc command matched the deterministic
// grammar, passed PolicyDocument validation, or declined to escalate to the LLM.
type fastPathAuditEvent struct {
	Command       string `json:"command"`
	Matched       bool   `json:"matched"`
	Executed      bool   `json:"executed"`
	Kind          string `json:"kind,omitempty"`
	Target        string `json:"target,omitempty"`
	Effect        string `json:"effect,omitempty"`
	DeclineReason string `json:"decline_reason,omitempty"`
}

type instantMatch struct {
	StepArgs discoveryStepArgs
	ScrollY  int64
	Effect   string
	Target   string
	Role     string
}

// matchInstantCommand parses high-frequency single-step ad-hoc UI commands
// (modeled on Freefall instant.py) and validates every candidate action against
// PolicyDocument and the current sanitized observation. Any ambiguity, complex
// phrasing, or policy refusal declines cleanly so discovery escalates to
// gemini-3.8-flash.
func matchInstantCommand(task string, obs *computer.Observation, policy PolicyDocument, inputs map[string]workflow.Value) (instantMatch, fastPathAuditEvent, bool) {
	trimmed := strings.TrimSpace(task)
	audit := fastPathAuditEvent{Command: trimmed}
	if trimmed == "" || strings.ContainsAny(trimmed, "\n\r;") {
		audit.DeclineReason = "multi_line_or_empty"
		return instantMatch{}, audit, false
	}
	lower := strings.ToLower(trimmed)
	// Multi-step instructions must escalate to the full planner.
	for _, sep := range []string{" then ", " and then ", ", then "} {
		if strings.Contains(lower, sep) {
			audit.DeclineReason = "multi_step_command"
			return instantMatch{}, audit, false
		}
	}

	cand, ok := parseInstantGrammar(trimmed, obs, policy)
	if !ok {
		audit.DeclineReason = "grammar_no_match"
		return instantMatch{}, audit, false
	}
	audit.Matched = true
	audit.Kind = cand.StepArgs.Kind
	audit.Target = cand.Target
	audit.Effect = cand.Effect

	// Enforce PolicyDocument invariants: never widen windows, targets, kinds,
	// effects, or unattended_change.
	if obs != nil && obs.Window.Title != "" && !policy.AllowsWindow(obs.Window.Title) {
		audit.DeclineReason = "policy_window_denied"
		return instantMatch{}, audit, false
	}
	if !policy.AllowsStepKind(cand.StepArgs.Kind) {
		audit.DeclineReason = "policy_step_kind_denied"
		return instantMatch{}, audit, false
	}
	if !policy.AllowsEffect(cand.Effect) {
		audit.DeclineReason = "policy_effect_denied"
		return instantMatch{}, audit, false
	}
	if cand.Effect == "change" && !policy.UnattendedChange {
		audit.DeclineReason = "policy_unattended_change_denied"
		return instantMatch{}, audit, false
	}

	switch cand.StepArgs.Kind {
	case "press", "click":
		sel := computer.Selector{Role: cand.Role, Name: cand.Target}
		if !policy.AllowsReadOnly(sel) {
			audit.DeclineReason = "policy_target_denied"
			return instantMatch{}, audit, false
		}
		if obs != nil {
			if err := requireUniqueEnabledNode(obs, cand.Role, cand.Target, false); err != nil {
				audit.DeclineReason = err.Error()
				return instantMatch{}, audit, false
			}
		}
	case "set_value", "type_text":
		wfSel := workflow.Selector{Role: cand.Role, Name: cand.Target}
		if !policy.AllowsEditable(wfSel) {
			audit.DeclineReason = "policy_editable_target_denied"
			return instantMatch{}, audit, false
		}
		if _, exists := inputs[cand.StepArgs.Parameter]; !exists {
			audit.DeclineReason = "unknown_input_parameter"
			return instantMatch{}, audit, false
		}
		if obs != nil {
			if err := requireUniqueEnabledNode(obs, cand.Role, cand.Target, true); err != nil {
				audit.DeclineReason = err.Error()
				return instantMatch{}, audit, false
			}
		}
	case "scroll":
		if cand.ScrollY == 0 || cand.ScrollY < -20 || cand.ScrollY > 20 {
			audit.DeclineReason = "invalid_scroll_delta"
			return instantMatch{}, audit, false
		}
		if cand.Target == "" {
			audit.DeclineReason = "scroll_requires_target"
			return instantMatch{}, audit, false
		}
		if cand.Role == "" || !policy.AllowsReadOnly(computer.Selector{Role: cand.Role, Name: cand.Target}) {
			audit.DeclineReason = "policy_target_denied"
			return instantMatch{}, audit, false
		}
		if obs != nil {
			if err := requireUniqueEnabledNode(obs, cand.Role, cand.Target, false); err != nil {
				audit.DeclineReason = err.Error()
				return instantMatch{}, audit, false
			}
		}
	default:
		audit.DeclineReason = "unsupported_fast_path_kind"
		return instantMatch{}, audit, false
	}

	return cand, audit, true
}

func parseInstantGrammar(trimmed string, obs *computer.Observation, policy PolicyDocument) (instantMatch, bool) {
	lower := strings.ToLower(trimmed)

	// 1. Scroll commands: "scroll down|up [N] in <control>"
	if strings.HasPrefix(lower, "scroll ") {
		return parseScrollCommand(trimmed, policy)
	}

	// 2. Type / fill / set commands referencing a declared input parameter:
	//    "type <param> into <field>"
	//    "fill <field> with <param>"
	//    "set <field> to <param>"
	if param, field, ok := parseTypeCommand(trimmed); ok {
		canonical := resolveCanonicalName(field, "text_field", obs, policy)
		return instantMatch{
			StepArgs: discoveryStepArgs{
				Kind:      "set_value",
				Name:      canonical,
				Parameter: param,
				Rationale: "deterministic fast-path fill command",
				Stability: "semantic",
				Strategies: []workflow.Selector{
					{Role: "text_field", Name: canonical},
				},
			},
			Effect: "read",
			Target: canonical,
			Role:   "text_field",
		}, true
	}

	// 3. Press / click / tap commands:
	//    "press [button] <name>", "click [button] <name>", "tap [button] <name>", "hit [button] <name>"
	for _, verb := range []struct {
		prefix string
		kind   string
	}{
		{"press ", "press"},
		{"hit ", "press"},
		{"click ", "click"},
		{"tap ", "click"},
	} {
		if strings.HasPrefix(lower, verb.prefix) {
			rest := strings.TrimSpace(trimmed[len(verb.prefix):])
			rest = stripOptionalButtonPrefix(rest)
			rest = trimQuotes(rest)
			if rest == "" {
				return instantMatch{}, false
			}
			canonical := resolveCanonicalName(rest, "button", obs, policy)
			effect := "read"
			if strings.EqualFold(canonical, "Confirm creation") {
				effect = "change"
			}
			return instantMatch{
				StepArgs: discoveryStepArgs{
					Kind:      verb.kind,
					Name:      canonical,
					Rationale: "deterministic fast-path button command",
					Stability: "semantic",
					Strategies: []workflow.Selector{
						{Role: "button", Name: canonical},
					},
				},
				Effect: effect,
				Target: canonical,
				Role:   "button",
			}, true
		}
	}

	// 4. Bare named button (e.g. "Back", "Dismiss", "Search", "Continue", "Review")
	bare := trimQuotes(trimmed)
	if canonical, matched := matchNamedButton(bare, obs, policy); matched {
		effect := "read"
		if strings.EqualFold(canonical, "Confirm creation") {
			effect = "change"
		}
		return instantMatch{
			StepArgs: discoveryStepArgs{
				Kind:      "press",
				Name:      canonical,
				Rationale: "deterministic fast-path named button",
				Stability: "semantic",
				Strategies: []workflow.Selector{
					{Role: "button", Name: canonical},
				},
			},
			Effect: effect,
			Target: canonical,
			Role:   "button",
		}, true
	}

	return instantMatch{}, false
}

// parseScrollCommand reads "scroll down|up [N] [in|on <control>]". The broker
// scrolls a named read-only control and nothing else, so the control's role
// comes from the policy; without a control the match later declines.
func parseScrollCommand(trimmed string, policy PolicyDocument) (instantMatch, bool) {
	fields := strings.Fields(trimmed)
	if len(fields) < 2 {
		return instantMatch{}, false
	}
	amount := int64(3)
	rest := fields[2:]
	if len(rest) > 0 {
		if n, err := strconv.ParseInt(rest[0], 10, 64); err == nil {
			if n <= 0 || n > 20 {
				return instantMatch{}, false
			}
			amount, rest = n, rest[1:]
		}
	}
	switch strings.ToLower(fields[1]) {
	case "down":
	case "up":
		amount = -amount
	default:
		return instantMatch{}, false
	}
	match := instantMatch{
		StepArgs: discoveryStepArgs{
			Kind:      "scroll",
			Rationale: "deterministic fast-path scroll command",
			Stability: "semantic",
			ScrollY:   amount,
		},
		ScrollY: amount,
		Effect:  "read",
	}
	if len(rest) == 0 {
		return match, true
	}
	if prep := strings.ToLower(rest[0]); len(rest) < 2 || (prep != "in" && prep != "on") {
		return instantMatch{}, false
	}
	name := trimQuotes(strings.Join(rest[1:], " "))
	role := ""
	for _, sel := range policy.ReadOnlyTargets {
		if strings.EqualFold(sel.Name, name) {
			name, role = sel.Name, sel.Role
			break
		}
	}
	match.Target, match.Role = name, role
	match.StepArgs.Name = name
	match.StepArgs.Strategies = []workflow.Selector{{Role: role, Name: name}}
	return match, true
}

func parseTypeCommand(trimmed string) (param, field string, ok bool) {
	lower := strings.ToLower(trimmed)
	switch {
	case strings.HasPrefix(lower, "type "):
		rest := trimmed[len("type "):]
		idx := strings.Index(strings.ToLower(rest), " into ")
		if idx <= 0 {
			return "", "", false
		}
		param = trimQuotes(strings.TrimSpace(rest[:idx]))
		field = trimQuotes(strings.TrimSpace(rest[idx+len(" into "):]))
		return param, field, param != "" && field != ""
	case strings.HasPrefix(lower, "fill "):
		rest := trimmed[len("fill "):]
		idx := strings.Index(strings.ToLower(rest), " with ")
		if idx <= 0 {
			return "", "", false
		}
		field = trimQuotes(strings.TrimSpace(rest[:idx]))
		param = trimQuotes(strings.TrimSpace(rest[idx+len(" with "):]))
		return param, field, param != "" && field != ""
	case strings.HasPrefix(lower, "set "):
		rest := trimmed[len("set "):]
		idx := strings.Index(strings.ToLower(rest), " to ")
		if idx <= 0 {
			return "", "", false
		}
		field = trimQuotes(strings.TrimSpace(rest[:idx]))
		param = trimQuotes(strings.TrimSpace(rest[idx+len(" to "):]))
		return param, field, param != "" && field != ""
	default:
		return "", "", false
	}
}

func stripOptionalButtonPrefix(s string) string {
	lower := strings.ToLower(s)
	for _, p := range []string{"the button ", "button ", "the "} {
		if strings.HasPrefix(lower, p) {
			s = strings.TrimSpace(s[len(p):])
			lower = strings.ToLower(s)
		}
	}
	if strings.HasSuffix(lower, " button") {
		s = strings.TrimSpace(s[:len(s)-len(" button")])
	}
	return s
}

func trimQuotes(s string) string {
	s = strings.TrimSpace(s)
	if len(s) >= 2 && ((s[0] == '"' && s[len(s)-1] == '"') || (s[0] == '\'' && s[len(s)-1] == '\'')) {
		return strings.TrimSpace(s[1 : len(s)-1])
	}
	return s
}

func resolveCanonicalName(raw, role string, obs *computer.Observation, policy PolicyDocument) string {
	for _, sel := range policy.ReadOnlyTargets {
		if (sel.Role == "" || sel.Role == role) && strings.EqualFold(sel.Name, raw) {
			return sel.Name
		}
	}
	for _, sel := range policy.EditableFields {
		if (sel.Role == "" || sel.Role == role) && strings.EqualFold(sel.Name, raw) {
			return sel.Name
		}
	}
	if obs != nil {
		for _, n := range obs.Nodes {
			if n.Role == role && strings.EqualFold(n.Name, raw) {
				return n.Name
			}
		}
	}
	return raw
}

func matchNamedButton(raw string, obs *computer.Observation, policy PolicyDocument) (string, bool) {
	if raw == "" {
		return "", false
	}
	for _, sel := range policy.ReadOnlyTargets {
		if sel.Role == "button" && strings.EqualFold(sel.Name, raw) {
			return sel.Name, true
		}
	}
	if strings.EqualFold(raw, "Confirm creation") {
		return "Confirm creation", true
	}
	if obs != nil {
		for _, n := range obs.Nodes {
			if n.Role == "button" && n.Enabled && strings.EqualFold(n.Name, raw) {
				return n.Name, true
			}
		}
	}
	return "", false
}

func requireUniqueEnabledNode(obs *computer.Observation, role, name string, needEditable bool) error {
	count := 0
	for _, n := range obs.Nodes {
		if n.Role == role && n.Name == name && n.Enabled {
			if needEditable && !n.Editable {
				continue
			}
			count++
		}
	}
	if count == 0 {
		return fmt.Errorf("target_missing:%s", name)
	}
	if count > 1 {
		return fmt.Errorf("target_ambiguous:%s", name)
	}
	return nil
}
