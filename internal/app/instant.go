package app

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bharathvbcr/Jarvis/internal/instant"
	"github.com/bharathvbcr/Manvi/manvi/computer"
	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

var (
	instantRepeatMu      sync.Mutex
	instantRepeatByScope = map[string]*instant.RepeatState{}
	instantActionSeq     atomic.Uint64
)

func instantRepeatStateFor(scope string) *instant.RepeatState {
	if scope == "" {
		return &instant.RepeatState{}
	}
	instantRepeatMu.Lock()
	defer instantRepeatMu.Unlock()
	if s, ok := instantRepeatByScope[scope]; ok {
		return s
	}
	s := &instant.RepeatState{}
	instantRepeatByScope[scope] = s
	return s
}

func instantSessionScope(s computer.Session) string {
	if s.Window.PID != 0 && s.Window.ID != 0 {
		return fmt.Sprintf("win:%d:%d", s.Window.PID, s.Window.ID)
	}
	if s.ID != "" {
		return "session:" + s.ID
	}
	return "run:" + s.RunID
}

// isLikelyInstantTask reports whether task matches the local instant grammar
// (excluding browser-only shortcuts that might fall back to the LLM on
// non-browser windows). Used in Discover to avoid requiring a Gemini API key
// when a routine local command can run with zero model calls.
func isLikelyInstantTask(task string) bool {
	cmd, ok := instant.Parse(task, runtime.GOOS)
	if !ok {
		return false
	}
	if cmd.BrowserOnly || cmd.Kind == instant.KindOpen {
		return false
	}
	return true
}

type instantExecOptions struct {
	Task         string
	GOOS         string
	Session      computer.Session
	Desktop      computer.Desktop
	Policy       PolicyDocument
	ApprovedApps []string
	Observe      func(context.Context) (computer.Observation, error)
	Record       func(computer.Record) error
	RepeatState  *instant.RepeatState
	Now          func() time.Time
	Sleep        func(context.Context, time.Duration) error
	Actor        string
}

type instantExecResult struct {
	Handled  bool
	Command  instant.Command
	Action   computer.Action
	Receipt  computer.Receipt
	Resolved *computer.Node
}

// executeInstant attempts to satisfy opts.Task locally using the Freefall
// instant grammar, policy allowlists, browser-only shortcut guard, and bounded
// settle-wait resolution. When Handled is false and err is nil, the caller
// should fall back to the LLM planner.
func executeInstant(ctx context.Context, opts instantExecOptions) (instantExecResult, error) {
	goos := opts.GOOS
	if goos == "" {
		goos = runtime.GOOS
	}
	cmd, ok := instant.Parse(opts.Task, goos)
	if !ok {
		return instantExecResult{Handled: false}, nil
	}

	// Browser-only shortcuts (find, back, forward, reload, new_tab) execute
	// locally only on known browsers or policy-approved applications.
	if cmd.BrowserOnly && !instant.AllowsBrowserShortcuts(opts.Session.Window, opts.Policy.Application, opts.ApprovedApps) {
		return instantExecResult{Handled: false, Command: cmd}, nil
	}

	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	actor := opts.Actor
	if actor == "" {
		actor = "instant"
	}
	repeatState := opts.RepeatState
	if repeatState == nil {
		repeatState = instantRepeatStateFor(instantSessionScope(opts.Session))
	}

	// Handle "open <app>" locally only when it matches the currently attached window/app.
	if cmd.Kind == instant.KindOpen {
		if strings.EqualFold(cmd.App, opts.Policy.Application) ||
			strings.Contains(strings.ToLower(opts.Session.Window.Title), strings.ToLower(cmd.App)) {
			if f, ok := opts.Desktop.(computer.Focuser); ok {
				if _, err := f.Focus(ctx, opts.Session); err != nil {
					return instantExecResult{Handled: true, Command: cmd}, err
				}
			}
			return instantExecResult{Handled: true, Command: cmd}, nil
		}
		return instantExecResult{Handled: false, Command: cmd}, nil
	}

	// Resolve scroll repeat commands ("again", "a little more", "another page")
	// against the per-session 15-second scroll repeat state.
	if cmd.Kind == instant.KindRepeat {
		dx, dy, ok := repeatState.Resolve(cmd.Repeat, nowFn())
		if !ok {
			return instantExecResult{Handled: false, Command: cmd}, nil
		}
		cmd.Kind = instant.KindScroll
		cmd.ScrollDX = dx
		cmd.ScrollDY = dy
	}

	actionKind, err := instantActionKind(cmd)
	if err != nil {
		return instantExecResult{Handled: true, Command: cmd}, err
	}
	if !opts.Policy.AllowsStepKind(actionKind) {
		return instantExecResult{Handled: true, Command: cmd}, fmt.Errorf("policy %q does not permit instant step kind %q", opts.Policy.Application, actionKind)
	}

	var (
		obs        computer.Observation
		targetNode computer.Node
	)
	if cmd.Kind == instant.KindNamedPress {
		obs, targetNode, err = instant.ResolveNamedControl(ctx, instant.ResolveOptions{
			Observe:          opts.Observe,
			Name:             cmd.TargetName,
			RoleWord:         cmd.TargetRole,
			SensitiveTargets: opts.Policy.SensitiveComputerSelectors(),
			Now:              nowFn,
			Sleep:            opts.Sleep,
		})
		if err != nil {
			return instantExecResult{Handled: true, Command: cmd}, err
		}
	} else {
		obs, err = opts.Observe(ctx)
		if err != nil {
			return instantExecResult{Handled: true, Command: cmd}, err
		}
		if !obs.Complete {
			return instantExecResult{Handled: true, Command: cmd}, fmt.Errorf("refusing instant %s on truncated observation (%s)", actionKind, obs.TruncatedReason)
		}
		targetNode, err = selectInstantTargetNode(obs, cmd, opts.Policy)
		if err != nil {
			return instantExecResult{Handled: true, Command: cmd}, err
		}
	}

	seq := instantActionSeq.Add(1)
	actionID := fmt.Sprintf("%s:instant:%s:%d", opts.Session.RunID, actionKind, seq)
	action := computer.Action{
		ActionID:      actionID,
		ObservationID: obs.ID,
		TargetID:      targetNode.ID,
		Kind:          actionKind,
		Effect:        "read",
	}

	switch cmd.Kind {
	case instant.KindKeyChord:
		if err := workflow.ValidateKeyChord(cmd.Modifiers, cmd.Key); err != nil {
			return instantExecResult{Handled: true, Command: cmd}, err
		}
		if len(cmd.Modifiers) > 0 {
			action.Modifiers = append([]string(nil), cmd.Modifiers...)
		}
		action.Key = cmd.Key
	case instant.KindScroll:
		dy := cmd.ScrollDY
		if dy == 0 {
			dy = cmd.ScrollDX
		}
		if dy == 0 {
			return instantExecResult{Handled: true, Command: cmd}, errors.New("scroll requires non-zero delta")
		}
		if dy > 20 {
			dy = 20
		} else if dy < -20 {
			dy = -20
		}
		action.ScrollY = &dy
	case instant.KindClickPoint:
		x, y := cmd.X, cmd.Y
		action.X = &x
		action.Y = &y
	case instant.KindTypeText:
		if isNodeSensitiveByPolicy(targetNode, opts.Policy) {
			return instantExecResult{Handled: true, Command: cmd}, fmt.Errorf("refusing instant type_text on sensitive control %q", targetNode.Name)
		}
		text := cmd.Text
		action.Text = &text
	case instant.KindNamedPress:
		if !isNodeReadOnlyByPolicy(targetNode, opts.Policy) {
			if !opts.Policy.AllowsEffect("change") {
				return instantExecResult{Handled: true, Command: cmd}, fmt.Errorf("policy %q does not allow change effect on %q", opts.Policy.Application, targetNode.Name)
			}
			action.Effect = "change"
		}
	}

	if !opts.Policy.AllowsEffect(action.Effect) {
		return instantExecResult{Handled: true, Command: cmd}, fmt.Errorf("policy %q does not permit effect %q", opts.Policy.Application, action.Effect)
	}

	// Obtain single-use broker approval when the action targets a control outside
	// the broker's read_only_targets allowlist (e.g. window-level key_chord or
	// change-effect control).
	if action.Effect == "change" || !isNodeReadOnlyByPolicy(targetNode, opts.Policy) {
		approvalID, approveErr := opts.Desktop.Approve(ctx, opts.Session, action)
		if approveErr != nil {
			return instantExecResult{Handled: true, Command: cmd}, approveErr
		}
		action.ApprovalID = approvalID
	}

	receipt, err := opts.Desktop.Act(ctx, opts.Session, action)
	if err != nil {
		return instantExecResult{Handled: true, Command: cmd, Action: action}, err
	}

	if cmd.Kind == instant.KindScroll {
		repeatState.RecordScroll(cmd.ScrollDX, cmd.ScrollDY, nowFn())
	}

	if opts.Record != nil {
		if recErr := opts.Record(computer.Record{
			Kind:     "receipt",
			Stage:    "instant_act",
			StepKind: action.Kind,
			ActionID: action.ActionID,
			Actor:    actor,
			Epoch:    opts.Session.Epoch,
			Receipt:  &receipt,
		}); recErr != nil {
			return instantExecResult{Handled: true, Command: cmd, Action: action, Receipt: receipt}, recErr
		}
	}

	nodeCopy := targetNode
	return instantExecResult{
		Handled:  true,
		Command:  cmd,
		Action:   action,
		Receipt:  receipt,
		Resolved: &nodeCopy,
	}, nil
}

func instantActionKind(cmd instant.Command) (string, error) {
	switch cmd.Kind {
	case instant.KindKeyChord:
		return "key_chord", nil
	case instant.KindScroll:
		return "scroll", nil
	case instant.KindClickPoint:
		return "click", nil
	case instant.KindTypeText:
		return "type_text", nil
	case instant.KindNamedPress:
		if cmd.UseClick {
			return "click", nil
		}
		return "press", nil
	default:
		return "", fmt.Errorf("unsupported instant command kind %q", cmd.Kind)
	}
}

func selectInstantTargetNode(obs computer.Observation, cmd instant.Command, policy PolicyDocument) (computer.Node, error) {
	if len(obs.Nodes) == 0 {
		return computer.Node{}, errors.New("observation contains no target nodes")
	}
	switch cmd.Kind {
	case instant.KindTypeText:
		for _, n := range obs.Nodes {
			if n.Enabled && n.Editable && !isNodeSensitiveByPolicy(n, policy) {
				return n, nil
			}
		}
		return computer.Node{}, errors.New("no enabled non-sensitive editable field in observation")
	case instant.KindClickPoint:
		for _, n := range obs.Nodes {
			if n.Bounds != nil &&
				cmd.X >= n.Bounds.X && cmd.X < n.Bounds.X+n.Bounds.Width &&
				cmd.Y >= n.Bounds.Y && cmd.Y < n.Bounds.Y+n.Bounds.Height {
				return n, nil
			}
		}
		return obs.Nodes[0], nil
	default:
		// Prefer a policy-approved read-only node when available, otherwise the root node.
		for _, n := range obs.Nodes {
			if n.Enabled && isNodeReadOnlyByPolicy(n, policy) {
				return n, nil
			}
		}
		return obs.Nodes[0], nil
	}
}

func isNodeReadOnlyByPolicy(n computer.Node, policy PolicyDocument) bool {
	return policy.AllowsReadOnly(computer.Selector{Role: n.Role, Name: n.Name})
}

func isNodeSensitiveByPolicy(n computer.Node, policy PolicyDocument) bool {
	role := strings.ToLower(strings.TrimSpace(n.Role))
	if strings.Contains(role, "password") || strings.Contains(role, "secure_text") {
		return true
	}
	for _, s := range policy.SensitiveComputerSelectors() {
		if s.Role != "" && !strings.EqualFold(s.Role, n.Role) {
			continue
		}
		if s.Name != "" && !strings.EqualFold(s.Name, n.Name) {
			continue
		}
		if s.Identifier != "" && (n.Identifier == nil || *n.Identifier != s.Identifier) {
			continue
		}
		if s.Role != "" || s.Name != "" || s.Identifier != "" {
			return true
		}
	}
	return false
}
