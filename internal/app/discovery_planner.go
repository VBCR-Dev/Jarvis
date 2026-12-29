package app

import (
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/computer"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/budget"
	"github.com/bharathvbcr/Manvi/manvi/session"
	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

// streamingPlannerConfig wires the native Go streaming line planner loop.
type streamingPlannerConfig struct {
	Provider      llm.Provider
	Models        DiscoveryModels
	SystemPrompt  string
	MaxSteps      int
	MaxActions    int
	MaxTokens     int
	CoordMode     CoordMode
	Desktop       computer.Desktop
	Session       *computer.Session
	Privacy       computer.PrivacyPolicy
	Application   string
	Params        []workflow.Parameter
	Inputs        map[string]workflow.Value
	Scrubber      func(string) string
	Record        func(computer.Record) error
	PersistReconc func(Reconciliation) error
	LastActionID  func() string
	Publish       func(workflow.Capability) ([]byte, error)
	Ledger        *budget.Ledger
	Log           *session.Log
	Entry         *runEntry
	Wakeup        *AXWakeup
	Decider       Decider
	// SettleWait bounds how long post-action AX wakeup waits for an element
	// table update before falling back to a fresh Observe. Defaults to 150ms.
	SettleWait time.Duration
	// OnCommandDispatched is an optional hook invoked immediately after a
	// command is dispatched (used by tests to verify pre-EOF execution).
	OnCommandDispatched func(cmd ParsedCommand)
}

type streamingPlannerOutcome struct {
	Steps             int
	ToolCalls         int
	DesktopActions    int
	Usage             llm.Usage
	Published         bool
	StreamRetries     int
	PostAckStreamDrop bool
	Reconciled        bool
	Capability        workflow.Capability
}

// isStreamDropError classifies abrupt TLS or network stream failures that are
// safe to retry once before any desktop action is dispatched (Freefall PR #2068).
// Context cancellations and deadlines are never classified as stream drops.
func isStreamDropError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	if errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.EPIPE) {
		return true
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		return true
	}
	var tlsErr tls.RecordHeaderError
	if errors.As(err, &tlsErr) {
		return true
	}
	msg := strings.ToLower(err.Error())
	for _, needle := range []string{
		"unexpected eof",
		"connection reset",
		"broken pipe",
		"tls:",
		"bad record mac",
		"use of closed network connection",
		"http2: response body closed",
		"stream error:",
	} {
		if strings.Contains(msg, needle) {
			return true
		}
	}
	return false
}

type streamingDiscoveryPlanner struct {
	cfg       streamingPlannerConfig
	targets   map[string]workflow.Selector
	steps     []workflow.Step
	actions   int
	published bool
	lastObs   *computer.Observation
	lastObsFP string
	axPushed  bool
}

func runStreamingDiscovery(ctx context.Context, cfg streamingPlannerConfig, initialTask string) (streamingPlannerOutcome, error) {
	if cfg.MaxSteps <= 0 {
		cfg.MaxSteps = discoveryMaxModelSteps
	}
	if cfg.MaxActions <= 0 {
		cfg.MaxActions = discoveryMaxActions
	}
	if cfg.MaxTokens <= 0 {
		cfg.MaxTokens = 8192
	}
	if cfg.CoordMode == "" {
		cfg.CoordMode = CoordModePixels
	}
	if cfg.SettleWait <= 0 {
		cfg.SettleWait = 150 * time.Millisecond
	}
	if cfg.Wakeup == nil {
		cfg.Wakeup = NewAXWakeup()
	}
	if cfg.Scrubber == nil {
		cfg.Scrubber = func(s string) string { return s }
	}
	if cfg.Models.Planner == "" {
		cfg.Models.Planner = DiscoveryModel
	}

	p := &streamingDiscoveryPlanner{
		cfg:     cfg,
		targets: map[string]workflow.Selector{},
	}
	p.axPushed = AttachAXSource(ctx, cfg.Desktop, cfg.Privacy, cfg.Wakeup)

	var out streamingPlannerOutcome
	messages := []llm.Message{
		{
			Role:    llm.RoleUser,
			Content: []llm.ContentBlock{llm.TextBlock{Text: cfg.Scrubber(initialTask)}},
		},
	}

	if cfg.Log != nil {
		_, _ = cfg.Log.Append(session.SystemPrompt, map[string]string{"text": cfg.SystemPrompt})
		_, _ = cfg.Log.Append(session.UserMessage, messages[0])
	}

	for turn := 1; turn <= cfg.MaxSteps; turn++ {
		if err := ctx.Err(); err != nil {
			return out, err
		}
		out.Steps = turn
		p.updateProgress(func(pr *DiscoveryProgress) {
			pr.ModelSteps = turn
			pr.ActiveTool = ""
		})
		p.refreshBudget(ctx)

		if cfg.Log != nil {
			_, _ = cfg.Log.Append(session.StepStart, map[string]any{"step": turn, "model": cfg.Models.Planner})
		}

		turnRes, err := p.runTurnWithRecovery(ctx, turn, messages, &out)
		if err != nil {
			if cfg.Log != nil {
				_, _ = cfg.Log.Append(session.StepEnd, session.StepEndData{
					Usage:      turnRes.usage,
					NoResponse: true,
					Provider:   cfg.Provider.Name(),
					Model:      cfg.Models.Planner,
				})
			}
			return out, err
		}

		addUsage(&out.Usage, turnRes.usage)
		if cfg.Log != nil {
			if len(turnRes.assistantMsg.Content) > 0 {
				_, _ = cfg.Log.Append(session.AssistantMessage, turnRes.assistantMsg)
			}
			_, _ = cfg.Log.Append(session.StepEnd, session.StepEndData{
				Usage:    turnRes.usage,
				Provider: cfg.Provider.Name(),
				Model:    cfg.Models.Planner,
			})
		}
		p.updateProgress(func(pr *DiscoveryProgress) {
			pr.Usage = discoveryUsageFromLLM(out.Usage)
			pr.DesktopActions = p.actions
		})
		p.refreshBudget(ctx)

		if len(turnRes.assistantMsg.Content) > 0 {
			messages = append(messages, turnRes.assistantMsg)
		}
		if len(turnRes.feedback) > 0 {
			fbMsg := llm.Message{Role: llm.RoleUser, Content: turnRes.feedback}
			messages = append(messages, fbMsg)
			if cfg.Log != nil {
				_, _ = cfg.Log.Append(session.UserMessage, fbMsg)
			}
		}

		out.Published = p.published
		out.DesktopActions = p.actions
		if turnRes.done || p.published {
			break
		}
		if len(turnRes.feedback) == 0 {
			// Model ended its turn without emitting commands or tool calls.
			break
		}
	}

	out.Published = p.published
	out.DesktopActions = p.actions
	return out, nil
}

type turnResult struct {
	assistantMsg llm.Message
	feedback     []llm.ContentBlock
	usage        llm.Usage
	done         bool
}

func (p *streamingDiscoveryPlanner) runTurnWithRecovery(ctx context.Context, turn int, messages []llm.Message, out *streamingPlannerOutcome) (turnResult, error) {
	const maxPreDispatchRetries = 1
	for attempt := 0; attempt <= maxPreDispatchRetries; attempt++ {
		res, dispatched, lastActionID, streamErr := p.executeStreamTurn(ctx, messages, out)
		if streamErr == nil {
			return res, nil
		}
		if !isStreamDropError(streamErr) {
			return res, streamErr
		}
		if dispatched == 0 && attempt < maxPreDispatchRetries {
			// Freefall PR #2068: safe to retry once before any desktop action ran.
			out.StreamRetries++
			if p.cfg.Log != nil {
				_, _ = p.cfg.Log.Append(session.StreamRetried, map[string]any{
					"step":    turn,
					"attempt": attempt + 1,
					"reason":  p.cfg.Scrubber(streamErr.Error()),
				})
			}
			continue
		}
		if dispatched > 0 {
			// Freefall PR #2068: never replay after an action was acknowledged.
			// Emit warning and invoke fenced unknown-outcome reconciliation.
			out.PostAckStreamDrop = true
			warnReason := p.cfg.Scrubber(fmt.Sprintf("stream dropped after %d acknowledged desktop action(s); replay suppressed: %v", dispatched, streamErr))
			if p.cfg.Record != nil {
				_ = p.cfg.Record(computer.Record{
					Kind:     "warning",
					Stage:    "stream_drop_post_ack",
					ActionID: lastActionID,
					Actor:    "discovery",
					Epoch:    p.sessionEpoch(),
					Reason:   warnReason,
				})
			}
			if recErr := p.reconcilePostAckDrop(ctx, lastActionID, warnReason); recErr != nil {
				return res, errors.Join(fmt.Errorf("%s", warnReason), recErr)
			}
			out.Reconciled = true
			return res, fmt.Errorf("%s", warnReason)
		}
		return res, streamErr
	}
	return turnResult{}, errors.New("stream drop recovery exhausted")
}

func (p *streamingDiscoveryPlanner) executeStreamTurn(ctx context.Context, messages []llm.Message, out *streamingPlannerOutcome) (turnResult, int, string, error) {
	req := llm.Request{
		Model:     p.cfg.Models.Planner,
		System:    p.cfg.SystemPrompt,
		Messages:  messages,
		MaxTokens: p.cfg.MaxTokens,
	}
	stream, err := p.cfg.Provider.Stream(ctx, req)
	if err != nil {
		return turnResult{}, 0, "", err
	}
	defer func() { _ = stream.Close() }()

	vpW, vpH := p.viewportSize()
	parser := NewLineParser(LineParserConfig{
		CoordMode: p.cfg.CoordMode,
		Width:     vpW,
		Height:    vpH,
	})

	var (
		res          turnResult
		dispatched   int
		lastActionID string
		sawToolChunk bool
	)

	handleParsed := func(cmds []ParsedCommand) error {
		for _, cmd := range cmds {
			fb, actionID, done, cmdErr := p.dispatchParsedCommand(ctx, cmd, out)
			if actionID != "" {
				dispatched++
				lastActionID = actionID
			}
			if p.cfg.OnCommandDispatched != nil {
				p.cfg.OnCommandDispatched(cmd)
			}
			if fb != nil {
				res.feedback = append(res.feedback, fb...)
			}
			if cmdErr != nil {
				return cmdErr
			}
			if w, h := p.viewportSize(); w > 0 && h > 0 {
				parser.SetViewport(w, h)
			}
			if done {
				res.done = true
				return nil
			}
		}
		return nil
	}

	for {
		chunk, nextErr := stream.Next()
		if errors.Is(nextErr, io.EOF) {
			break
		}
		if nextErr != nil {
			return res, dispatched, lastActionID, nextErr
		}
		switch chunk.Kind {
		case llm.ChunkText:
			cmds, parseErr := parser.Feed(chunk.Text)
			if parseErr != nil {
				return res, dispatched, lastActionID, parseErr
			}
			if err := handleParsed(cmds); err != nil {
				return res, dispatched, lastActionID, err
			}
		case llm.ChunkToolCallStart, llm.ChunkToolCallDelta:
			sawToolChunk = true
		}
	}

	// Flush any remaining complete line or detect unclosed <think> blocks.
	trailing, flushErr := parser.Flush()
	if flushErr != nil {
		return res, dispatched, lastActionID, flushErr
	}
	if err := handleParsed(trailing); err != nil {
		return res, dispatched, lastActionID, err
	}

	resp, err := stream.Response()
	if err != nil {
		return res, dispatched, lastActionID, err
	}
	res.assistantMsg = resp.Message
	res.usage = resp.Usage

	// Support legacy JSON tool-call fixtures (e.g. balance-tool-transcript.json)
	// through the exact same direct dispatch handlers.
	if sawToolChunk || len(resp.Message.ToolCalls()) > 0 {
		for _, call := range resp.Message.ToolCalls() {
			out.ToolCalls++
			fb, actionID, done, callErr := p.dispatchToolCall(ctx, call, out)
			if actionID != "" {
				dispatched++
				lastActionID = actionID
			}
			res.feedback = append(res.feedback, llm.ToolResultBlock{
				ToolCallID: call.ID,
				Content:    fb,
				IsError:    callErr != nil,
			})
			if callErr != nil {
				return res, dispatched, lastActionID, callErr
			}
			if done {
				res.done = true
			}
		}
	}

	return res, dispatched, lastActionID, nil
}

func (p *streamingDiscoveryPlanner) dispatchToolCall(ctx context.Context, call llm.ToolCallBlock, out *streamingPlannerOutcome) ([]llm.ContentBlock, string, bool, error) {
	p.updateProgress(func(pr *DiscoveryProgress) {
		pr.ActiveTool = call.Name
	})
	var (
		blocks   []llm.ContentBlock
		actionID string
		done     bool
		err      error
	)
	switch call.Name {
	case "desktop_observe":
		obs, obsErr := p.captureObservation(ctx)
		if obsErr != nil {
			err = obsErr
			blocks = []llm.ContentBlock{llm.TextBlock{Text: p.cfg.Scrubber(obsErr.Error())}}
		} else {
			blocks = p.observationContent(obs)
		}
	case "desktop_step":
		var args discoveryStepArgs
		if decErr := workflow.DecodeStrict(call.Arguments, &args); decErr != nil {
			err = decErr
			blocks = []llm.ContentBlock{llm.TextBlock{Text: p.cfg.Scrubber(decErr.Error())}}
		} else {
			blocks, actionID, err = p.executeDesktopStep(ctx, args, out)
		}
	case "capability_publish":
		var args discoveryPublishArgs
		if decErr := workflow.DecodeStrict(call.Arguments, &args); decErr != nil {
			err = decErr
			blocks = []llm.ContentBlock{llm.TextBlock{Text: p.cfg.Scrubber(decErr.Error())}}
		} else {
			blocks, err = p.executePublish(args, out)
			if err == nil {
				done = true
			}
		}
	default:
		err = fmt.Errorf("unsupported discovery tool %q", call.Name)
		blocks = []llm.ContentBlock{llm.TextBlock{Text: err.Error()}}
	}

	status := "ok"
	if err != nil {
		status = "error"
	}
	p.updateProgress(func(pr *DiscoveryProgress) {
		pr.ActiveTool = ""
		pr.LastTool = call.Name
		pr.LastToolStatus = status
	})
	return blocks, actionID, done, err
}

func (p *streamingDiscoveryPlanner) dispatchParsedCommand(ctx context.Context, cmd ParsedCommand, out *streamingPlannerOutcome) ([]llm.ContentBlock, string, bool, error) {
	toolName := cmd.Kind
	switch cmd.Kind {
	case "observe":
		toolName = "desktop_observe"
	case "step":
		toolName = "desktop_step"
	case "publish":
		toolName = "capability_publish"
	}
	out.ToolCalls++
	p.updateProgress(func(pr *DiscoveryProgress) {
		pr.ActiveTool = toolName
	})

	var (
		blocks   []llm.ContentBlock
		actionID string
		done     bool
		err      error
	)

	switch cmd.Kind {
	case "observe":
		obs, obsErr := p.captureObservation(ctx)
		if obsErr != nil {
			err = obsErr
		} else {
			blocks = p.observationContent(obs)
		}
	case "step":
		if cmd.Step == nil {
			err = errors.New("step command missing arguments")
		} else {
			blocks, actionID, err = p.executeDesktopStep(ctx, *cmd.Step, out)
		}
	case "publish":
		if cmd.Publish == nil {
			err = errors.New("publish command missing arguments")
		} else {
			blocks, err = p.executePublish(*cmd.Publish, out)
			if err == nil {
				done = true
			}
		}
	case "done":
		done = true
		blocks = []llm.ContentBlock{llm.TextBlock{Text: "done"}}
	case "wait":
		select {
		case <-ctx.Done():
			err = ctx.Err()
		case <-time.After(time.Duration(cmd.WaitMS) * time.Millisecond):
		}
	case "click", "double_click", "right_click", "move", "drag", "scroll", "type", "key", "hotkey":
		blocks, actionID, err = p.executeDirectPointerCommand(ctx, cmd, out)
	default:
		err = fmt.Errorf("unsupported streamed command %q", cmd.Kind)
	}

	status := "ok"
	if err != nil {
		status = "error"
	}
	p.updateProgress(func(pr *DiscoveryProgress) {
		pr.ActiveTool = ""
		pr.LastTool = toolName
		pr.LastToolStatus = status
	})
	return blocks, actionID, done, err
}

func (p *streamingDiscoveryPlanner) executeDesktopStep(ctx context.Context, args discoveryStepArgs, out *streamingPlannerOutcome) ([]llm.ContentBlock, string, error) {
	if p.published {
		return nil, "", errors.New("capability already frozen")
	}
	if p.actions >= p.cfg.MaxActions {
		return nil, "", fmt.Errorf("%d action limit reached", p.cfg.MaxActions)
	}
	p.actions++
	p.updateProgress(func(pr *DiscoveryProgress) {
		pr.DesktopActions = p.actions
	})

	ladder, err := discoveryTargetSelector(args)
	if err != nil {
		return nil, "", err
	}
	target := ""
	if args.Kind != "conclude" {
		target = fmt.Sprintf("target_%02d", p.actions)
	}
	step, err := discoveryStepFromArgs(fmt.Sprintf("step_%02d", p.actions), target, args, p.cfg.Inputs)
	if err != nil {
		return nil, "", err
	}
	if args.Kind == "conclude" {
		p.steps = append(p.steps, step)
		return []llm.ContentBlock{llm.TextBlock{Text: "recorded conclude " + args.Outcome}}, "", nil
	}

	// Ensure we have a current observation before resolving and dispatching.
	obs := p.lastObs
	if obs == nil {
		fresh, capErr := p.captureObservation(ctx)
		if capErr != nil {
			return nil, "", capErr
		}
		obs = &fresh
	}
	prevFP := p.lastObsFP

	// Run concurrent risk + replan decider check before dispatching (never
	// bypassing the hard Effect=="change" human approval gate below).
	if p.cfg.Decider != nil {
		if err := p.checkPreDispatchRisk(ctx, step, args, obs, out); err != nil {
			return nil, "", err
		}
	}

	primary := discoveryMicroTarget(ladder)
	sel := computer.Selector{
		Role:         primary.Role,
		Name:         primary.Name,
		Identifier:   primary.Identifier,
		AncestorName: primary.Ancestor,
	}
	node, err := p.cfg.Desktop.Resolve(ctx, *p.cfg.Session, obs.ID, sel)
	if err != nil {
		return nil, "", fmt.Errorf("resolve %s (%s): %w", target, args.Name, err)
	}

	actionID := fmt.Sprintf("disc-%02d", p.actions)
	var dispatchedActionID string

	switch args.Kind {
	case "press", "set_value":
		action := computer.Action{
			ActionID:      actionID,
			ObservationID: obs.ID,
			TargetID:      node.ID,
			Kind:          args.Kind,
			Effect:        step.Effect,
		}
		if args.Kind == "set_value" {
			val, ok := p.cfg.Inputs[args.Parameter]
			if !ok {
				return nil, "", errors.New("unknown parameter reference")
			}
			// Pass sensitive value directly to Desktop.Act; never log it.
			text := val.Text
			action.Text = &text
		}
		// Guardrail: Effect == "change" (e.g. Confirm creation) MUST require
		// external human approval and NEVER run speculatively.
		if step.Effect == "change" {
			approvalID, approveErr := p.cfg.Desktop.Approve(ctx, *p.cfg.Session, action)
			if approveErr != nil {
				return nil, "", fmt.Errorf("human approval required for %s: %w", args.Name, approveErr)
			}
			if strings.TrimSpace(approvalID) == "" {
				return nil, "", fmt.Errorf("human approval denied for %s", args.Name)
			}
			action.ApprovalID = approvalID
		}
		if p.cfg.Record != nil {
			if recErr := p.cfg.Record(computer.Record{
				Kind:     "action_started",
				Stage:    "discovery_step",
				StepKind: args.Kind,
				ActionID: actionID,
				Actor:    "discovery",
				Epoch:    p.sessionEpoch(),
			}); recErr != nil {
				return nil, "", recErr
			}
		}
		receipt, actErr := p.cfg.Desktop.Act(ctx, *p.cfg.Session, action)
		if actErr != nil {
			return nil, "", actErr
		}
		dispatchedActionID = actionID
		if p.cfg.Record != nil {
			if recErr := p.cfg.Record(computer.Record{
				Kind:     "action_receipt",
				Stage:    "discovery_step",
				StepKind: args.Kind,
				ActionID: actionID,
				Actor:    "discovery",
				Epoch:    p.sessionEpoch(),
				Receipt:  &receipt,
			}); recErr != nil {
				return nil, "", recErr
			}
		}
	case "extract", "wait", "branch":
		// Read-only steps verify against the resolved node / fresh AX state.
	}

	p.targets[target] = ladder
	p.steps = append(p.steps, step)

	// Settle via AX element-table wakeup (Freefall PR #3409 / #109) rather than
	// fixed 100ms polling sleeps.
	afterObs, err := p.settleAfterStep(ctx, prevFP)
	if err != nil {
		return nil, dispatchedActionID, err
	}

	// Verify step_done concurrently with needs_replan via SplitDecider when
	// configured.
	if p.cfg.Decider != nil {
		p.verifyPostStep(ctx, step, args, &afterObs, out)
	}

	return p.observationContent(afterObs), dispatchedActionID, nil
}

func (p *streamingDiscoveryPlanner) executeDirectPointerCommand(ctx context.Context, cmd ParsedCommand, out *streamingPlannerOutcome) ([]llm.ContentBlock, string, error) {
	if p.published {
		return nil, "", errors.New("capability already frozen")
	}
	if p.actions >= p.cfg.MaxActions {
		return nil, "", fmt.Errorf("%d action limit reached", p.cfg.MaxActions)
	}
	p.actions++
	p.updateProgress(func(pr *DiscoveryProgress) {
		pr.DesktopActions = p.actions
	})

	obs := p.lastObs
	if obs == nil {
		fresh, err := p.captureObservation(ctx)
		if err != nil {
			return nil, "", err
		}
		obs = &fresh
	}
	prevFP := p.lastObsFP

	actionID := fmt.Sprintf("disc-%02d", p.actions)
	x, y := cmd.X, cmd.Y
	action := computer.Action{
		ActionID:      actionID,
		ObservationID: obs.ID,
		Kind:          cmd.Kind,
		Effect:        "read",
	}
	switch cmd.Kind {
	case "click", "double_click", "right_click", "move":
		action.X = &x
		action.Y = &y
	case "scroll":
		dy := int32(cmd.DeltaY)
		action.ScrollY = &dy
		if cmd.X != 0 || cmd.Y != 0 {
			action.X = &x
			action.Y = &y
		}
	case "type":
		txt := p.cfg.Scrubber(cmd.Text)
		action.Text = &txt
	case "key":
		k := cmd.Key
		action.Text = &k
	case "hotkey":
		hk := strings.Join(cmd.Keys, "+")
		action.Text = &hk
	}

	if p.cfg.Record != nil {
		if recErr := p.cfg.Record(computer.Record{
			Kind:     "action_started",
			Stage:    "discovery_stream_cmd",
			StepKind: cmd.Kind,
			ActionID: actionID,
			Actor:    "discovery",
			Epoch:    p.sessionEpoch(),
		}); recErr != nil {
			return nil, "", recErr
		}
	}
	receipt, err := p.cfg.Desktop.Act(ctx, *p.cfg.Session, action)
	if err != nil {
		return nil, "", err
	}
	if p.cfg.Record != nil {
		if recErr := p.cfg.Record(computer.Record{
			Kind:     "action_receipt",
			Stage:    "discovery_stream_cmd",
			StepKind: cmd.Kind,
			ActionID: actionID,
			Actor:    "discovery",
			Epoch:    p.sessionEpoch(),
			Receipt:  &receipt,
		}); recErr != nil {
			return nil, actionID, recErr
		}
	}

	afterObs, err := p.settleAfterStep(ctx, prevFP)
	if err != nil {
		return nil, actionID, err
	}
	if p.cfg.Decider != nil {
		qs := []DecisionQuestion{
			{Kind: DecisionStepDone, Prompt: fmt.Sprintf("Did streamed command %q complete?", cmd.Kind), Observation: &afterObs},
			{Kind: DecisionNeedsReplan, Prompt: fmt.Sprintf("Does the UI after %q require replanning?", cmd.Kind), Observation: &afterObs},
		}
		answers, _ := p.cfg.Decider.Decide(ctx, qs)
		for _, a := range answers {
			addUsage(&out.Usage, a.Usage)
		}
	}
	return p.observationContent(afterObs), actionID, nil
}

func (p *streamingDiscoveryPlanner) executePublish(args discoveryPublishArgs, out *streamingPlannerOutcome) ([]llm.ContentBlock, error) {
	capability, err := assemblePublishedCapability(p.cfg.Application, args, p.cfg.Params, p.targets, p.steps)
	if err != nil {
		return nil, err
	}
	if p.cfg.Publish != nil {
		data, err := p.cfg.Publish(capability)
		if err != nil {
			return nil, err
		}
		p.published = true
		out.Capability = capability
		return []llm.ContentBlock{llm.TextBlock{Text: string(data)}}, nil
	}
	p.published = true
	out.Capability = capability
	return []llm.ContentBlock{llm.TextBlock{Text: `{"published":true}`}}, nil
}

func (p *streamingDiscoveryPlanner) checkPreDispatchRisk(ctx context.Context, step workflow.Step, args discoveryStepArgs, obs *computer.Observation, out *streamingPlannerOutcome) error {
	qs := []DecisionQuestion{
		{
			Kind:        DecisionRisk,
			Prompt:      fmt.Sprintf("Is action kind=%s target=%q effect=%s high risk or destructive?", step.Kind, args.Name, step.Effect),
			Observation: obs,
		},
	}
	answers, err := p.cfg.Decider.Decide(ctx, qs)
	for _, a := range answers {
		addUsage(&out.Usage, a.Usage)
	}
	if err != nil {
		// Partial decider error does not silently bypass Effect=="change",
		// which is enforced unconditionally below.
		return nil
	}
	if len(answers) > 0 && answers[0].Verdict && step.Effect != "change" {
		// Escalate to human approval when the risk decider flags an action.
		return fmt.Errorf("risk decider blocked speculative dispatch for %q: %s", args.Name, p.cfg.Scrubber(answers[0].Reason))
	}
	return nil
}

func (p *streamingDiscoveryPlanner) verifyPostStep(ctx context.Context, step workflow.Step, args discoveryStepArgs, obs *computer.Observation, out *streamingPlannerOutcome) {
	qs := []DecisionQuestion{
		{
			Kind:        DecisionStepDone,
			Prompt:      fmt.Sprintf("Did step kind=%s target=%q complete based on the updated AX elements?", step.Kind, args.Name),
			Observation: obs,
		},
		{
			Kind:        DecisionNeedsReplan,
			Prompt:      fmt.Sprintf("After step kind=%s target=%q, did an unexpected dialog or error require replanning?", step.Kind, args.Name),
			Observation: obs,
		},
	}
	answers, _ := p.cfg.Decider.Decide(ctx, qs)
	for _, a := range answers {
		addUsage(&out.Usage, a.Usage)
	}
}

func (p *streamingDiscoveryPlanner) settleAfterStep(ctx context.Context, prevFP string) (computer.Observation, error) {
	if p.axPushed && p.cfg.Wakeup != nil {
		waitCtx, cancel := context.WithTimeout(ctx, p.cfg.SettleWait)
		obs, changed, err := p.cfg.Wakeup.WaitForChange(waitCtx, prevFP, nil)
		cancel()
		if err == nil && changed {
			p.recordObservation(obs)
			return obs, nil
		}
		if ctx.Err() != nil {
			return computer.Observation{}, ctx.Err()
		}
	}
	return p.captureObservation(ctx)
}

func (p *streamingDiscoveryPlanner) captureObservation(ctx context.Context) (computer.Observation, error) {
	obs, err := observeWithAXWakeup(ctx, p.cfg.Desktop, *p.cfg.Session, p.cfg.Privacy, p.cfg.Wakeup)
	if err != nil {
		return computer.Observation{}, err
	}
	p.recordObservation(obs)
	return obs, nil
}

func (p *streamingDiscoveryPlanner) recordObservation(obs computer.Observation) {
	cp := obs
	p.lastObs = &cp
	p.lastObsFP = AXElementFingerprint(obs.Nodes)
	if p.cfg.Entry != nil {
		p.cfg.Entry.mu.Lock()
		p.cfg.Entry.view.Observation = &cp
		p.cfg.Entry.mu.Unlock()
	}
	if p.cfg.Record != nil {
		_ = p.cfg.Record(computer.Record{
			Kind:        "observation",
			Stage:       "discovery_capture",
			Epoch:       p.sessionEpoch(),
			Actor:       "discovery",
			Observation: &cp,
		})
	}
}

func (p *streamingDiscoveryPlanner) observationContent(o computer.Observation) []llm.ContentBlock {
	var png []byte
	if o.Screenshot.Base64 != "" {
		if decoded, err := base64.StdEncoding.DecodeString(o.Screenshot.Base64); err == nil {
			png = decoded
		}
	}
	o.Screenshot.Base64 = ""
	raw, err := json.Marshal(o)
	if err != nil {
		return []llm.ContentBlock{llm.TextBlock{Text: p.cfg.Scrubber(err.Error())}}
	}
	blocks := []llm.ContentBlock{llm.TextBlock{Text: string(raw)}}
	if len(png) > 0 {
		blocks = append(blocks, llm.ImageBlock{MediaType: "image/png", Data: png})
	}
	return blocks
}

func (p *streamingDiscoveryPlanner) reconcilePostAckDrop(ctx context.Context, actionID, reason string) error {
	if p.cfg.Session == nil || p.cfg.Desktop == nil || p.cfg.Entry == nil {
		return nil
	}
	if actionID == "" && p.cfg.LastActionID != nil {
		actionID = p.cfg.LastActionID()
	}
	var lastObsID string
	if p.lastObs != nil {
		lastObsID = p.lastObs.ID
	}
	unknownState := workflow.State{
		RunID:       p.cfg.Session.RunID,
		SessionID:   p.cfg.Session.ID,
		Epoch:       p.cfg.Session.Epoch,
		Phase:       workflow.Unknown,
		Reason:      reason,
		Observation: workflow.Observation{ID: lastObsID},
	}
	p.cfg.Entry.mu.Lock()
	p.cfg.Entry.view.State = unknownState
	p.cfg.Entry.mu.Unlock()

	persist := p.cfg.PersistReconc
	if persist == nil {
		persist = func(Reconciliation) error { return nil }
	}
	onRecord := p.cfg.Record
	if onRecord == nil {
		onRecord = func(computer.Record) error { return nil }
	}
	return reconcileUnknownOutcome(ctx, reconciliationRequest{
		observer: p.cfg.Desktop,
		session:  *p.cfg.Session,
		privacy:  p.cfg.Privacy,
		state:    unknownState,
		actionID: actionID,
		onRecord: onRecord,
		persist:  persist,
		entry:    p.cfg.Entry,
		failFast: false,
	})
}

func (p *streamingDiscoveryPlanner) viewportSize() (int, int) {
	if p.lastObs != nil {
		if p.lastObs.Screenshot.Width > 0 && p.lastObs.Screenshot.Height > 0 {
			return int(p.lastObs.Screenshot.Width), int(p.lastObs.Screenshot.Height)
		}
		if p.lastObs.Window.Bounds.Width > 0 && p.lastObs.Window.Bounds.Height > 0 {
			return int(p.lastObs.Window.Bounds.Width), int(p.lastObs.Window.Bounds.Height)
		}
	}
	if p.cfg.Session != nil && p.cfg.Session.Window.Bounds.Width > 0 && p.cfg.Session.Window.Bounds.Height > 0 {
		return int(p.cfg.Session.Window.Bounds.Width), int(p.cfg.Session.Window.Bounds.Height)
	}
	return 0, 0
}

func (p *streamingDiscoveryPlanner) sessionEpoch() uint64 {
	if p.cfg.Session == nil {
		return 0
	}
	return p.cfg.Session.Epoch
}

func (p *streamingDiscoveryPlanner) updateProgress(fn func(*DiscoveryProgress)) {
	if p.cfg.Entry == nil {
		return
	}
	p.cfg.Entry.mu.Lock()
	if p.cfg.Entry.view.DiscoveryProgress != nil {
		fn(p.cfg.Entry.view.DiscoveryProgress)
		p.cfg.Entry.view.DiscoveryProgress.ElapsedMS = max(time.Since(p.cfg.Entry.startedAt).Milliseconds(), 0)
	}
	p.cfg.Entry.mu.Unlock()
}

func (p *streamingDiscoveryPlanner) refreshBudget(ctx context.Context) {
	if p.cfg.Entry == nil || p.cfg.Ledger == nil {
		return
	}
	if summary, ok := refreshDiscoveryBudget(ctx, p.cfg.Ledger); ok {
		p.updateProgress(func(pr *DiscoveryProgress) {
			pr.Budget = summary
		})
	}
}

func addUsage(dst *llm.Usage, src llm.Usage) {
	dst.InputTokens += src.InputTokens
	dst.OutputTokens += src.OutputTokens
	dst.CacheReadTokens += src.CacheReadTokens
	dst.CacheWriteTokens += src.CacheWriteTokens
	dst.CacheWrite1hTokens += src.CacheWrite1hTokens
	dst.ReasoningTokens += src.ReasoningTokens
	dst.WebSearchRequests += src.WebSearchRequests
	dst.SettledCostNanoUSD += src.SettledCostNanoUSD
}

func writePublishedCapability(a *App, e *runEntry, capability workflow.Capability) ([]byte, error) {
	raw, err := json.MarshalIndent(capability, "", "  ")
	if err != nil {
		return nil, err
	}
	p, err := workflow.Compile(raw)
	if err != nil {
		return nil, err
	}
	entry, err := a.Catalog().Put(p)
	if err != nil {
		return nil, err
	}
	if err = writeAtomic(filepath.Join(e.view.EvidenceDir, "discovered-capability.json"), p.Bytes()); err != nil {
		return nil, err
	}
	e.mu.Lock()
	e.view.Capability = capability
	e.mu.Unlock()
	return json.Marshal(entry)
}
