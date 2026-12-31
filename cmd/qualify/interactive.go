package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/bharathvbcr/Jarvis/internal/app"
	"github.com/bharathvbcr/Jarvis/internal/qualifybridge"
	"github.com/bharathvbcr/Manvi/manvi/computer"
	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

type trialApprovals struct {
	Denied  bool
	Granted []string
}
type expectedForm = qualifybridge.ExpectedForm
type formField = qualifybridge.FormField
type approvalForm = qualifybridge.ApprovalForm
type approvalPrompt = qualifybridge.ApprovalPrompt

type approver interface {
	Decide(context.Context, approvalPrompt) (bool, error)
}

func makeApprovalPrompt(view app.RunView, id string, expected expectedForm) (approvalPrompt, error) {
	return qualifybridge.MakeApprovalPrompt(view, id, expected)
}

type inputLine struct {
	text string
	err  error
}
type terminalApprover struct {
	lines  <-chan inputLine
	output io.Writer
}

// One bounded reader lives for the campaign. Cancellation never creates a new
// blocked stdin reader, and a stale/prefetched line cannot match a future identity.
func newTerminalApprover(ctx context.Context, input *os.File, output io.Writer) (*terminalApprover, error) {
	info, err := input.Stat()
	if err != nil {
		return nil, err
	}
	if info.Mode()&os.ModeCharDevice == 0 {
		return nil, errors.New("--interactive requires an attached terminal; piped approval is refused")
	}
	lines := make(chan inputLine, 1)
	go func() {
		defer close(lines)
		scanner := bufio.NewScanner(input)
		scanner.Buffer(make([]byte, 256), 4096)
		for scanner.Scan() {
			select {
			case lines <- inputLine{text: scanner.Text()}:
			case <-ctx.Done():
				return
			}
		}
		if err := scanner.Err(); err != nil {
			select {
			case lines <- inputLine{err: err}:
			case <-ctx.Done():
			}
		}
	}()
	return &terminalApprover{lines, output}, nil
}

// chooseBridge asks how this campaign's approvals are given: through the
// loopback operator bridge, or by typing the bound command in this terminal.
// The bridge starts only on an explicit "enable". Takeover needs the bridge; a
// terminal campaign still cancels a run that pauses.
func (t *terminalApprover) chooseBridge(ctx context.Context) (bool, error) {
	if _, err := fmt.Fprint(t.output, "Type 'enable' to start the loopback (127.0.0.1) operator bridge for this campaign, 'terminal' to approve in this terminal instead, or 'cancel' to abort.\n> "); err != nil {
		return false, err
	}
	for {
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case line, ok := <-t.lines:
			if !ok {
				return false, io.EOF
			}
			if line.err != nil {
				return false, line.err
			}
			switch strings.ToLower(strings.TrimSpace(line.text)) {
			case "enable":
				return true, nil
			case "terminal":
				return false, nil
			case "cancel":
				return false, context.Canceled
			default:
				if _, err := fmt.Fprintln(t.output, "Type 'enable', 'terminal' or 'cancel'."); err != nil {
					return false, err
				}
			}
		}
	}
}

func (t *terminalApprover) Decide(ctx context.Context, prompt approvalPrompt) (bool, error) {
	raw, err := json.MarshalIndent(prompt.Form, "", "  ")
	if err != nil {
		return false, err
	}
	if _, err = fmt.Fprintf(t.output, "\nSynthetic bank approval checkpoint\n%s\nCaptured sensitive fields may be redacted. Inspect the native bank form and compare the independently requested member/name above. This authorizes one action only; the broker revalidates the captured form.\nType exactly:\n%s\nOr type deny or cancel. The run deadline still applies.\n> ", raw, prompt.Command); err != nil {
		return false, err
	}
	for {
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case line, ok := <-t.lines:
			if !ok {
				return false, io.EOF
			}
			if line.err != nil {
				return false, line.err
			}
			switch strings.TrimSpace(line.text) {
			case prompt.Command:
				return true, nil
			case "deny":
				return false, nil
			case "cancel":
				return false, context.Canceled
			default:
				if _, err = fmt.Fprintln(t.output, "No approval sent: input did not match the current full identity. Type the displayed command, deny, or cancel."); err != nil {
					return false, err
				}
			}
		}
	}
}

func waitTrialWithApproval(ctx context.Context, host trialHost, id string, human approver, expected expectedForm) (app.RunView, trialApprovals, error) {
	return waitTrialWithBridge(ctx, host, id, human, nil, expected)
}

func waitTrialWithBridge(ctx context.Context, host trialHost, id string, human approver, bridge *qualifybridge.Server, expected expectedForm) (app.RunView, trialApprovals, error) {
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	approvals := trialApprovals{Granted: []string{}}
	lastSubmitted := ""
	mergeBridgeDecisions := func() {
		if bridge == nil {
			return
		}
		granted, denied := bridge.TrialDecisions(id)
		approvals.Granted = granted
		if approvals.Granted == nil {
			approvals.Granted = []string{}
		}
		approvals.Denied = denied
	}
	var bridgeEvents <-chan struct{}
	if bridge != nil {
		bridgeEvents = bridge.Events()
	}
	for {
		view, err := host.Get(id)
		if err != nil {
			mergeBridgeDecisions()
			return view, approvals, err
		}
		// A yolo-mode run is operated by an agent; nothing it records is a
		// human grant, so it can never count toward qualification.
		if view.Operator != "" {
			refused := fmt.Errorf("run is %s-operated and cannot count toward qualification", view.Operator)
			if view.Finished {
				return view, approvals, refused
			}
			v, e := cancelTrial(host, id, view, refused)
			return v, approvals, e
		}
		if view.Finished {
			mergeBridgeDecisions()
			return view, approvals, nil
		}
		if err := ctx.Err(); err != nil {
			mergeBridgeDecisions()
			v, e := cancelTrial(host, id, view, err)
			return v, approvals, e
		}
		if bridge != nil {
			mergeBridgeDecisions()
			// In interactive bridge mode, the attached local workbench operator
			// session drives takeover, human_act, handback, and bound approval
			// actions over the loopback bridge rather than canceling on pause.
			select {
			case <-ctx.Done():
				mergeBridgeDecisions()
				v, e := cancelTrial(host, id, view, ctx.Err())
				return v, approvals, e
			case <-bridgeEvents:
			case <-ticker.C:
			}
			continue
		}
		if view.State.Phase == workflow.AwaitingApproval && !approvals.Denied {
			kind := "deny"
			if human != nil {
				prompt, err := makeApprovalPrompt(view, id, expected)
				if err != nil {
					v, e := cancelTrial(host, id, view, err)
					return v, approvals, e
				}
				if prompt.Command == lastSubmitted {
					select {
					case <-ctx.Done():
					case <-ticker.C:
					}
					continue
				}
				approved, err := human.Decide(ctx, prompt)
				if err != nil {
					v, e := cancelTrial(host, id, view, err)
					return v, approvals, e
				}
				fresh, err := host.Get(id)
				if err != nil {
					v, e := cancelTrial(host, id, view, err)
					return v, approvals, e
				}
				current, err := makeApprovalPrompt(fresh, id, expected)
				if err != nil || current.Command != prompt.Command {
					continue
				}
				view = fresh
				lastSubmitted = current.Command
				if approved {
					kind = "approve"
				}
			}
			if err = host.Control(ctx, id, computer.Control{Kind: kind, Epoch: view.State.Epoch, ActionID: view.PendingActionID, ObservationID: view.State.Observation.ID}); err != nil {
				v, e := cancelTrial(host, id, view, err)
				return v, approvals, e
			}
			if kind == "approve" {
				approvals.Granted = append(approvals.Granted, view.PendingActionID)
			} else {
				approvals.Denied = true
			}
		}
		if view.State.Phase == workflow.Paused {
			v, e := cancelTrial(host, id, view, errors.New("native run paused: "+view.State.Reason))
			return v, approvals, e
		}
		select {
		case <-ctx.Done():
			v, e := cancelTrial(host, id, view, ctx.Err())
			return v, approvals, e
		case <-ticker.C:
		}
	}
}
