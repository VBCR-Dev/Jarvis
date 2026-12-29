package app

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"strings"
	"time"

	"github.com/bharathvbcr/Jarvis/internal/instant"
	"github.com/bharathvbcr/Manvi/manvi/computer"
	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

// ListInterventions returns typed intervention requests for a run.
func (a *App) ListInterventions(runID string) ([]computer.InterventionRequest, error) {
	e, err := a.entry(runID)
	if err != nil {
		return nil, err
	}
	e.mu.Lock()
	run := e.run
	e.mu.Unlock()
	if run == nil {
		return []computer.InterventionRequest{}, nil
	}
	return run.Interventions(), nil
}

// Takeover transfers controller to the human on a live paused/pausable run.
func (a *App) Takeover(ctx context.Context, runID string) error {
	e, err := a.entry(runID)
	if err != nil {
		return err
	}
	e.mu.Lock()
	run := e.run
	done := e.view.Finished
	e.mu.Unlock()
	if done || run == nil {
		return errors.New("takeover requires a live run")
	}
	return run.Send(ctx, computer.Control{Kind: "takeover", Epoch: run.Snapshot().Epoch})
}

// Handback returns controller to automation after a human intervention.
func (a *App) Handback(ctx context.Context, runID string) error {
	e, err := a.entry(runID)
	if err != nil {
		return err
	}
	e.mu.Lock()
	run := e.run
	done := e.view.Finished
	e.mu.Unlock()
	if done || run == nil {
		return errors.New("handback requires a live run")
	}
	s := run.Snapshot()
	return run.Send(ctx, computer.Control{Kind: "handback", Epoch: s.Epoch})
}

// ActHuman performs one human action against a named control or instant
// command (key chords, scroll, repeat, role-qualified named press) while paused.
// Spec is e.g. "press Dismiss", "set_value Passcode BRANCH-7741", "next tab",
// "zoom in", "press cmd+f", "scroll down", or "again".
func (a *App) ActHuman(ctx context.Context, runID, spec string) error {
	e, err := a.entry(runID)
	if err != nil {
		return err
	}
	e.mu.Lock()
	run := e.run
	done := e.view.Finished
	appName := e.view.Capability.Application
	e.mu.Unlock()
	if done || run == nil {
		return errors.New("act requires a live run")
	}
	s := run.Snapshot()
	if s.Phase != workflow.Paused {
		return errors.New("act requires a paused run")
	}
	o := run.Observation()
	if o == nil || o.Epoch != s.Epoch {
		return errors.New("fresh paused observation required; refresh first")
	}
	if !o.Complete {
		return errors.New("refusing human act on truncated observation; refresh first")
	}

	// Try the instant grammar first for key chords, scroll, repeat, and
	// role-qualified named controls, falling back to legacy parseActSpec for
	// explicit set_value / type_text / exact-name verbs.
	if action, handled, err := a.buildHumanInstantAction(runID, s, *o, appName, spec); handled {
		if err != nil {
			return err
		}
		return run.Send(ctx, computer.Control{
			Kind:          "human_act",
			Epoch:         s.Epoch,
			ActionID:      action.ActionID,
			ObservationID: o.ID,
			Action:        action,
		})
	}

	kind, name, text, err := parseActSpec(spec)
	if err != nil {
		return err
	}
	var target *computer.Node
	for i := range o.Nodes {
		n := &o.Nodes[i]
		if n.Name == name && n.Enabled {
			target = n
			break
		}
	}
	if target == nil {
		return fmt.Errorf("no enabled control named %q in the current observation", name)
	}
	actionID := s.RunID + ":human:" + name
	action := computer.Action{
		ActionID:      actionID,
		ObservationID: o.ID,
		TargetID:      target.ID,
		Kind:          kind,
		Effect:        "read",
	}
	if text != nil {
		action.Text = text
	}
	return run.Send(ctx, computer.Control{
		Kind:          "human_act",
		Epoch:         s.Epoch,
		ActionID:      actionID,
		ObservationID: o.ID,
		Action:        action,
	})
}

func (a *App) buildHumanInstantAction(runID string, s workflow.State, o computer.Observation, appName, spec string) (computer.Action, bool, error) {
	// Keep explicit "set_value <name> <value>" and "type_text <name> <value>"
	// on the legacy parser so control-targeted value entry stays unchanged.
	lower := strings.ToLower(strings.TrimSpace(spec))
	if strings.HasPrefix(lower, "set_value ") || strings.HasPrefix(lower, "type_text ") {
		return computer.Action{}, false, nil
	}
	cmd, ok := instant.Parse(spec, runtime.GOOS)
	if !ok {
		return computer.Action{}, false, nil
	}
	var policy PolicyDocument
	hasPolicy := false
	if appName != "" {
		if p, _, _, err := a.loadPolicy(appName); err == nil {
			policy = p
			hasPolicy = true
		}
	}
	if cmd.BrowserOnly && !instant.AllowsBrowserShortcuts(o.Window, appName, nil) {
		return computer.Action{}, true, fmt.Errorf("browser-only shortcut %q is not permitted for window %q", cmd.ShortcutName, o.Window.Title)
	}
	repeatState := instantRepeatStateFor("run:" + runID)
	now := time.Now()
	if cmd.Kind == instant.KindRepeat {
		dx, dy, resolved := repeatState.Resolve(cmd.Repeat, now)
		if !resolved {
			return computer.Action{}, true, errors.New("no recent scroll within 15s to repeat")
		}
		cmd.Kind = instant.KindScroll
		cmd.ScrollDX = dx
		cmd.ScrollDY = dy
	}
	if cmd.Kind == instant.KindOpen {
		return computer.Action{}, false, nil
	}
	actionKind, err := instantActionKind(cmd)
	if err != nil {
		return computer.Action{}, true, err
	}
	if hasPolicy && !policy.AllowsStepKind(actionKind) {
		return computer.Action{}, true, fmt.Errorf("policy %q does not permit step kind %q", policy.Application, actionKind)
	}
	seq := instantActionSeq.Add(1)
	action := computer.Action{
		ActionID:      fmt.Sprintf("%s:human:%s:%d", s.RunID, actionKind, seq),
		ObservationID: o.ID,
		Kind:          actionKind,
		Effect:        "read",
	}
	switch cmd.Kind {
	case instant.KindNamedPress:
		var matches []computer.Node
		for _, n := range o.Nodes {
			if strings.EqualFold(strings.TrimSpace(n.Name), cmd.TargetName) && instant.RoleMatches(n.Role, cmd.TargetRole) {
				matches = append(matches, n)
			}
		}
		if len(matches) == 0 {
			return computer.Action{}, true, fmt.Errorf("no enabled control named %q in the current observation", cmd.TargetName)
		}
		if len(matches) > 1 {
			return computer.Action{}, true, fmt.Errorf("control %q matched %d elements; disambiguate with a role alias", cmd.TargetName, len(matches))
		}
		if !matches[0].Enabled {
			return computer.Action{}, true, fmt.Errorf("control %q is disabled", matches[0].Name)
		}
		if hasPolicy && isNodeSensitiveByPolicy(matches[0], policy) {
			return computer.Action{}, true, fmt.Errorf("refusing human instant press on sensitive control %q", matches[0].Name)
		}
		action.TargetID = matches[0].ID
	case instant.KindKeyChord:
		if err := workflow.ValidateKeyChord(cmd.Modifiers, cmd.Key); err != nil {
			return computer.Action{}, true, err
		}
		target, err := selectInstantTargetNode(o, cmd, policy)
		if err != nil {
			return computer.Action{}, true, err
		}
		action.TargetID = target.ID
		action.Modifiers = append([]string(nil), cmd.Modifiers...)
		action.Key = cmd.Key
	case instant.KindScroll:
		target, err := selectInstantTargetNode(o, cmd, policy)
		if err != nil {
			return computer.Action{}, true, err
		}
		dy := cmd.ScrollDY
		if dy == 0 {
			dy = cmd.ScrollDX
		}
		if dy > 20 {
			dy = 20
		} else if dy < -20 {
			dy = -20
		}
		action.TargetID = target.ID
		action.ScrollY = &dy
		repeatState.RecordScroll(cmd.ScrollDX, cmd.ScrollDY, now)
	case instant.KindClickPoint:
		target, err := selectInstantTargetNode(o, cmd, policy)
		if err != nil {
			return computer.Action{}, true, err
		}
		x, y := cmd.X, cmd.Y
		action.TargetID = target.ID
		action.X = &x
		action.Y = &y
	case instant.KindTypeText:
		target, err := selectInstantTargetNode(o, cmd, policy)
		if err != nil {
			return computer.Action{}, true, err
		}
		text := cmd.Text
		action.TargetID = target.ID
		action.Text = &text
	default:
		return computer.Action{}, false, nil
	}
	return action, true, nil
}

func parseActSpec(spec string) (kind, name string, text *string, err error) {
	spec = strings.TrimSpace(spec)
	if spec == "" {
		return "", "", nil, errors.New("act requires kind and control name")
	}
	parts := strings.SplitN(spec, " ", 2)
	if len(parts) != 2 || strings.TrimSpace(parts[1]) == "" {
		return "", "", nil, errors.New("act requires kind and control name, e.g. press Dismiss")
	}
	kind = strings.ToLower(strings.TrimSpace(parts[0]))
	rest := strings.TrimSpace(parts[1])
	switch kind {
	case "press", "click":
		return kind, rest, nil, nil
	case "set_value", "type_text":
		nameAndValue := strings.SplitN(rest, " ", 2)
		if len(nameAndValue) != 2 || strings.TrimSpace(nameAndValue[1]) == "" {
			return "", "", nil, errors.New("set_value requires control name and text, e.g. set_value Passcode BRANCH-7741")
		}
		value := strings.TrimSpace(nameAndValue[1])
		return kind, strings.TrimSpace(nameAndValue[0]), &value, nil
	default:
		return "", "", nil, fmt.Errorf("unsupported act kind %q", kind)
	}
}
