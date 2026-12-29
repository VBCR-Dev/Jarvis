package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/Jarvis/internal/app"
	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

type stubFloorEvaluator struct {
	verdict app.FloorVerdict
	err     error
	calls   int
}

func (s *stubFloorEvaluator) EvaluateGate(_ context.Context, _ app.RunView) (app.FloorVerdict, error) {
	s.calls++
	return s.verdict, s.err
}

func decodeRunEvents(t *testing.T, raw string) []runEvent {
	t.Helper()
	var out []runEvent
	for _, line := range strings.Split(strings.TrimSpace(raw), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var e runEvent
		if err := json.Unmarshal([]byte(line), &e); err != nil {
			t.Fatalf("malformed event line %q: %v", line, err)
		}
		out = append(out, e)
	}
	return out
}

func TestWatchRunFloorAllowsRoutineGate(t *testing.T) {
	h := &fakeHost{
		finishOn: "approve",
		views:    []app.RunView{view(workflow.AwaitingApproval, 3, "act-1", "o-1")},
	}
	eval := &stubFloorEvaluator{
		verdict: app.FloorVerdict{
			Decision: app.FloorDecisionAllow,
			Reason:   "allowed under floor safety policy",
		},
	}
	var stdout, stderr bytes.Buffer
	err := watchRun(context.Background(), h, "run-1", watchOptions{
		events:         true,
		mode:           app.AgentModeFloor,
		floorEvaluator: eval,
		stdout:         &stdout,
		stderr:         &stderr,
		poll:           time.Millisecond,
		cancelGrace:    2 * time.Second,
	})
	if err != nil {
		t.Fatalf("watchRun floor allow returned error: %v", err)
	}
	if eval.calls != 1 {
		t.Fatalf("evaluator called %d times, want 1", eval.calls)
	}
	if got := strings.Join(h.kinds(), ","); got != "approve" {
		t.Fatalf("controls = %q, want approve", got)
	}
	var sawAllow bool
	for _, e := range decodeRunEvents(t, stdout.String()) {
		if e.Event == "floor_verdict" && e.Decision == "allow" {
			sawAllow = true
		}
	}
	if !sawAllow {
		t.Fatalf("expected floor_verdict allow event:\n%s", stdout.String())
	}
}

func TestWatchRunFloorSurfacesNonFatalFloorUnaskedRefusal(t *testing.T) {
	h := &fakeHost{
		finishOn: "deny",
		views:    []app.RunView{view(workflow.AwaitingApproval, 4, "act-unasked", "o-2")},
	}
	eval := &stubFloorEvaluator{
		verdict: app.FloorVerdict{
			Decision: app.FloorDecisionFloorUnasked,
			Code:     "FLOOR_UNASKED",
			Reason:   "unasked action refused non-fatally under floor profile",
		},
	}
	var stdout, stderr bytes.Buffer
	err := watchRun(context.Background(), h, "run-1", watchOptions{
		events:         true,
		mode:           app.AgentModeFloor,
		floorEvaluator: eval,
		stdout:         &stdout,
		stderr:         &stderr,
		poll:           time.Millisecond,
		cancelGrace:    2 * time.Second,
	})
	if err != nil {
		t.Fatalf("non-fatal FLOOR_UNASKED should not exit with error: %v", err)
	}
	if got := strings.Join(h.kinds(), ","); got != "deny" {
		t.Fatalf("controls = %q, want deny", got)
	}
	var sawRefusal bool
	for _, e := range decodeRunEvents(t, stdout.String()) {
		if e.Event == "floor_refusal" && e.Code == "FLOOR_UNASKED" && e.Decision == "floor_unasked" {
			sawRefusal = true
		}
	}
	if !sawRefusal {
		t.Fatalf("expected floor_refusal event:\n%s", stdout.String())
	}
}

func TestWatchRunFloorGatesProtectedActionWithExitNeedsHuman(t *testing.T) {
	h := &fakeHost{
		finishOnCancel: true,
		views:          []app.RunView{view(workflow.AwaitingApproval, 5, "act-pay", "o-3")},
	}
	eval := &stubFloorEvaluator{
		verdict: app.FloorVerdict{
			Decision: app.FloorDecisionConfirm,
			Code:     "FLOOR_PROTECTED",
			Category: "payment",
			Reason:   "floor-protected category payment requires human confirmation",
		},
	}
	var stdout, stderr bytes.Buffer
	err := watchRun(context.Background(), h, "run-1", watchOptions{
		events:         true,
		mode:           app.AgentModeFloor,
		floorEvaluator: eval,
		stdout:         &stdout,
		stderr:         &stderr,
		poll:           time.Millisecond,
		cancelGrace:    2 * time.Second,
	})
	if exitCode(err) != exitNeedsHuman {
		t.Fatalf("exit code = %d (%v), want %d", exitCode(err), err, exitNeedsHuman)
	}
	if got := strings.Join(h.kinds(), ","); got != "cancel" {
		t.Fatalf("controls = %q, want cancel", got)
	}
	var sawVerdict, sawNeedsHuman bool
	for _, e := range decodeRunEvents(t, stdout.String()) {
		if e.Event == "floor_verdict" && e.Decision == "confirm" && e.Category == "payment" && e.Code == "FLOOR_PROTECTED" {
			sawVerdict = true
		}
		if e.Event == "needs_human" && e.Category == "payment" && e.Code == "FLOOR_PROTECTED" {
			sawNeedsHuman = true
		}
	}
	if !sawVerdict || !sawNeedsHuman {
		t.Fatalf("expected floor_verdict confirm and needs_human events:\n%s", stdout.String())
	}
}

func TestWatchRunFloorFailsClosedOnEvaluatorError(t *testing.T) {
	h := &fakeHost{
		finishOnCancel: true,
		views:          []app.RunView{view(workflow.AwaitingApproval, 6, "act-err", "o-4")},
	}
	eval := &stubFloorEvaluator{
		err: errors.New("jarvis floor evaluator handle poisoned: gusset: handle is poisoned"),
	}
	var stdout, stderr bytes.Buffer
	err := watchRun(context.Background(), h, "run-1", watchOptions{
		events:         true,
		mode:           app.AgentModeFloor,
		floorEvaluator: eval,
		stdout:         &stdout,
		stderr:         &stderr,
		poll:           time.Millisecond,
		cancelGrace:    2 * time.Second,
	})
	if exitCode(err) != exitNeedsHuman {
		t.Fatalf("exit code = %d (%v), want %d (fail-closed)", exitCode(err), err, exitNeedsHuman)
	}
	if got := strings.Join(h.kinds(), ","); got != "cancel" {
		t.Fatalf("controls = %q, want cancel", got)
	}
	var sawFailClosed bool
	for _, e := range decodeRunEvents(t, stdout.String()) {
		if e.Event == "floor_verdict" && e.Code == "FAIL_CLOSED" && e.Decision == "confirm" {
			sawFailClosed = true
		}
	}
	if !sawFailClosed {
		t.Fatalf("expected FAIL_CLOSED floor_verdict event:\n%s", stdout.String())
	}
}

func TestValidateWatchFlagsRefusesYoloAndFloorTogether(t *testing.T) {
	_, err := validateWatchFlags(runWatchFlags{yolo: true, floor: true, gateTimeout: time.Minute}, time.Hour)
	if exitCode(err) != exitUsage {
		t.Fatalf("validateWatchFlags(yolo+floor) exit = %d (%v), want %d", exitCode(err), err, exitUsage)
	}
}

func TestValidateWatchFlagsFloorModeChecksLinkedEngine(t *testing.T) {
	mode, err := validateWatchFlags(runWatchFlags{floor: true, gateTimeout: time.Minute}, time.Hour)
	if linkErr := app.CheckFloorEngineLinked(); linkErr != nil {
		if err == nil || !errors.Is(err, app.ErrFloorEngineNotLinked) {
			t.Fatalf("CGO_ENABLED=0 validateWatchFlags(--floor) = (%q, %v), want ErrFloorEngineNotLinked", mode, err)
		}
		if exitCode(err) != exitRefused {
			t.Fatalf("exit code = %d, want %d", exitCode(err), exitRefused)
		}
	} else {
		if err != nil || mode != app.AgentModeFloor {
			t.Fatalf("cgo validateWatchFlags(--floor) = (%q, %v), want (floor, nil)", mode, err)
		}
	}
}
