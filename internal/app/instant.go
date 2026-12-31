package app

import (
	"fmt"
	"runtime"
	"strings"
	"time"

	"github.com/bharathvbcr/Jarvis/internal/instant"
	"github.com/bharathvbcr/Manvi/manvi/computer"
	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

// fastPathAuditEvent records whether an ad-hoc command matched the deterministic
// grammar, passed PolicyDocument validation, or declined to escalate to the LLM.
type fastPathAuditEvent struct {
	Command  string `json:"command"`
	Matched  bool   `json:"matched"`
	Executed bool   `json:"executed"`
	// Planned is set in place of Executed by a dry run, which carries nothing out.
	Planned       bool   `json:"planned,omitempty"`
	Kind          string `json:"kind,omitempty"`
	Target        string `json:"target,omitempty"`
	Effect        string `json:"effect,omitempty"`
	DeclineReason string `json:"decline_reason,omitempty"`
	// Warning is what keeps the step from being proven.
	Warning string `json:"warning,omitempty"`
}

type instantMatch struct {
	StepArgs discoveryStepArgs
	ScrollY  int64
	Effect   string
	Target   string
	Role     string
}

// matchInstantCommand reads a command of the instant grammar and checks it
// against PolicyDocument and the current sanitized observation. Its effect is
// derived like any other step's, so a control that is not reviewed as read-only
// never takes the fast path. A key chord does, as a change that waits for a
// person, because the planner has no step for one. Any ambiguity, complex
// phrasing, or policy refusal declines and the task goes to the planner.
func matchInstantCommand(task string, obs *computer.Observation, profile Profile, policy PolicyDocument, inputs map[string]workflow.Value) (instantMatch, fastPathAuditEvent, bool) {
	trimmed := strings.TrimSpace(task)
	audit := fastPathAuditEvent{Command: trimmed}
	decline := func(reason string) (instantMatch, fastPathAuditEvent, bool) {
		audit.DeclineReason = reason
		return instantMatch{}, audit, false
	}
	if trimmed == "" || strings.ContainsAny(trimmed, "\n\r;") {
		return decline("multi_line_or_empty")
	}
	// Multi-step instructions must escalate to the full planner.
	lower := strings.ToLower(trimmed)
	for _, sep := range []string{" then ", " and then ", ", then "} {
		if strings.Contains(lower, sep) {
			return decline("multi_step_command")
		}
	}

	cand, reason, ok := parseInstantGrammar(trimmed, obs, policy)
	if !ok {
		return decline(reason)
	}
	kind := cand.StepArgs.Kind
	audit.Matched = true
	audit.Kind = kind
	if cand.Target == "" {
		return decline(kind + "_requires_target")
	}
	cand.Effect = stepEffect(kind, workflow.Selector{Strategies: cand.StepArgs.Strategies}, profile, policy)
	audit.Target = cand.Target
	audit.Effect = cand.Effect

	// Enforce PolicyDocument invariants: never widen windows, targets, kinds,
	// effects, or unattended_change.
	if obs != nil && obs.Surface.Title != "" && !policy.AllowsWindow(obs.Surface.Title) {
		return decline("policy_window_denied")
	}
	if !policy.AllowsStepKind(kind) {
		return decline("policy_step_kind_denied")
	}
	if !policy.AllowsEffect(cand.Effect) {
		return decline("policy_effect_denied")
	}
	if cand.Effect == "change" && !policy.UnattendedChange && kind != "key_chord" {
		return decline("policy_unattended_change_denied")
	}

	editable := false
	switch kind {
	case "press", "click", "scroll":
		if !policy.AllowsReadOnly(computer.Selector{Role: cand.Role, Name: cand.Target}) {
			return decline("policy_target_denied")
		}
	case "key_chord":
	case "set_value":
		editable = true
		if !policy.AllowsEditable(workflow.Selector{Role: cand.Role, Name: cand.Target}) {
			return decline("policy_editable_target_denied")
		}
		if _, exists := inputs[cand.StepArgs.Parameter]; !exists {
			return decline("unknown_input_parameter")
		}
	default:
		return decline("unsupported_fast_path_kind")
	}
	if obs != nil {
		if err := requireUniqueEnabledNode(obs, cand.Role, cand.Target, editable); err != nil {
			return decline(err.Error())
		}
	}
	return cand, audit, true
}

// parseInstantGrammar turns a command of the instant grammar into one step on a
// named control. Without an observation it only says whether the task could be
// one. The reason says why a command it knows is left to the planner.
func parseInstantGrammar(trimmed string, obs *computer.Observation, policy PolicyDocument) (instantMatch, string, bool) {
	// A button on the screen comes before a shortcut of the same name, as in
	// "Back".
	if name, ok := matchNamedButton(trimQuotes(trimmed), obs, policy); ok {
		return namedMatch("press", name, "button"), "", true
	}
	cmd, ok := instant.Parse(trimmed, runtime.GOOS)
	if !ok {
		return instantMatch{}, "grammar_no_match", false
	}
	switch cmd.Kind {
	case instant.KindNamedPress:
		kind := "press"
		if cmd.UseClick {
			kind = "click"
		}
		name, role := resolvePressTarget(cmd.TargetName, cmd.TargetRole, obs, policy)
		return namedMatch(kind, name, role), "", true
	case instant.KindClickPoint:
		if obs == nil {
			return instantMatch{StepArgs: discoveryStepArgs{Kind: "press"}}, "", true
		}
		name, role, err := controlAt(obs, cmd.X, cmd.Y)
		if err != nil {
			return instantMatch{}, "no_control_at_point", false
		}
		return namedMatch("press", name, role), "", true
	case instant.KindFill:
		match := namedMatch("set_value", resolveCanonicalName(cmd.TargetName, "text_field", obs, policy), "text_field")
		match.StepArgs.Parameter = cmd.Parameter
		return match, "", true
	case instant.KindScroll:
		name, role := scrollTarget(cmd.TargetName, obs, policy)
		match := namedMatch("scroll", name, role)
		match.ScrollY = int64(cmd.ScrollY)
		match.StepArgs.ScrollY = match.ScrollY
		return match, "", true
	case instant.KindKeyChord:
		if obs == nil {
			return instantMatch{StepArgs: discoveryStepArgs{Kind: "key_chord"}}, "", true
		}
		if cmd.BrowserOnly && !instant.AllowsBrowserShortcuts(obs.Surface, policy.Application) {
			return instantMatch{}, "browser_only_shortcut", false
		}
		name, role := chordTarget(obs, policy)
		match := namedMatch("key_chord", name, role)
		match.StepArgs.Key, match.StepArgs.Modifiers = cmd.Key, cmd.Modifiers
		return match, "", true
	case instant.KindOpen:
		// A run is attached to one window and starts no other application.
		return instantMatch{}, "open_needs_planner", false
	case instant.KindTypeText:
		// Text enters a field only as a declared input, and never into a field
		// that was not named.
		return instantMatch{}, "literal_text_needs_input", false
	default:
		return instantMatch{}, "nothing_to_repeat", false
	}
}

func namedMatch(kind, name, role string) instantMatch {
	return instantMatch{
		StepArgs: discoveryStepArgs{
			Kind:       kind,
			Name:       name,
			Rationale:  "deterministic fast-path " + kind + " command",
			Stability:  "semantic",
			Strategies: []workflow.Selector{{Role: role, Name: name}},
		},
		Target: name,
		Role:   role,
	}
}

// resolvePressTarget finds the control a press names. The role word, "button"
// if there is none, picks between controls of one name; a reviewed control comes
// before one that is only on the screen.
func resolvePressTarget(name, roleWord string, obs *computer.Observation, policy PolicyDocument) (string, string) {
	if roleWord == "" {
		roleWord = "button"
	}
	for _, sel := range policy.ReadOnlyTargets {
		if strings.EqualFold(sel.Name, name) && instant.RoleMatches(sel.Role, roleWord) {
			return sel.Name, sel.Role
		}
	}
	if obs != nil {
		if found := instant.FindControls(obs.Nodes, name, roleWord); len(found) > 0 {
			return found[0].Name, found[0].Role
		}
	}
	return name, instant.RoleWords[roleWord][0]
}

// scrollTarget is the reviewed control a scroll names, or the only reviewed
// scroll area on the screen. The broker scrolls a named read-only control and
// nothing else, so the role comes from the policy.
func scrollTarget(name string, obs *computer.Observation, policy PolicyDocument) (string, string) {
	if name != "" {
		for _, sel := range policy.ReadOnlyTargets {
			if strings.EqualFold(sel.Name, name) {
				return sel.Name, sel.Role
			}
		}
		return name, ""
	}
	if obs == nil {
		return "", ""
	}
	role := ""
	for _, n := range obs.Nodes {
		if n.Role != "scroll_area" || !n.Enabled || n.Name == "" || !policy.AllowsReadOnly(computer.Selector{Role: n.Role, Name: n.Name}) {
			continue
		}
		if role != "" {
			return "", ""
		}
		name, role = n.Name, n.Role
	}
	return name, role
}

// chordTarget names the control a chord is bound to. The keys go to whatever has
// the focus, so that is the focused control, or else the window.
func chordTarget(obs *computer.Observation, policy PolicyDocument) (string, string) {
	sensitive := policy.SensitiveComputerSelectors()
	fallback := computer.Node{}
	for _, n := range obs.Nodes {
		if !n.Enabled || n.Name == "" || instant.IsSensitive(n, sensitive) || requireUniqueEnabledNode(obs, n.Role, n.Name, false) != nil {
			continue
		}
		if n.Focused {
			return n.Name, n.Role
		}
		if n.Role == "window" && fallback.Name == "" {
			fallback = n
		}
	}
	return fallback.Name, fallback.Role
}

// repeatScope is the window that "again" refers to.
func repeatScope(s computer.Session) string {
	return fmt.Sprintf("%d:%d:%s", s.Window.PID, s.Window.ID, s.Window.ProcessIdentity)
}

// expandRepeat writes "again" and its variants out as the scroll they stand for.
func expandRepeat(task string, repeat *instant.RepeatState, scope string) string {
	cmd, ok := instant.Parse(task, runtime.GOOS)
	if !ok || cmd.Kind != instant.KindRepeat || repeat == nil {
		return task
	}
	control, y, ok := repeat.Resolve(scope, cmd.Repeat, time.Now())
	if !ok {
		return task
	}
	direction := "down"
	if y < 0 {
		direction, y = "up", -y
	}
	return fmt.Sprintf("scroll %s %d in %q", direction, y, control)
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

func trimQuotes(s string) string {
	s = strings.TrimSpace(s)
	if len(s) >= 2 && (s[0] == '"' || s[0] == '\'') && s[len(s)-1] == s[0] {
		return strings.TrimSpace(s[1 : len(s)-1])
	}
	return s
}
