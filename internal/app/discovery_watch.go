package app

import (
	"strings"
	"sync"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/computer"
	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

// actionWatch reads a program's own records for what its result leaves out: the
// screen each action was sent to, which control it was sent to, and when.
type actionWatch struct {
	runID    string
	mu       sync.Mutex
	screen   *computer.Observation
	screenAt time.Time
	tookMS   int64 // of the capture of screen
	target   string
	sent     map[string]sentAction // by step ID

	dispatchEnd time.Time // when the last action's receipt came
	dispatchMS  int64     // over every action
	answered    time.Time // the first capture after it
}

type sentAction struct {
	control string // see controlIdentity
	screen  string // the fingerprint of the screen it was sent to
}

func newActionWatch(runID string) *actionWatch {
	return &actionWatch{runID: runID, sent: map[string]sentAction{}}
}

func (w *actionWatch) note(r computer.Record) {
	now := time.Now()
	w.mu.Lock()
	defer w.mu.Unlock()
	if r.Observation != nil {
		w.screen, w.screenAt, w.tookMS = r.Observation, now, 0
		if !w.dispatchEnd.IsZero() && w.answered.IsZero() {
			w.answered = now
		}
	}
	if r.Event == nil {
		return
	}
	t := r.Event.Timings
	switch r.Event.Kind {
	case "observed":
		w.target = r.Event.Observation.TargetID
		if t != nil && t.ObserveMillis != nil {
			w.tookMS = int64(*t.ObserveMillis)
		}
	case "receipt":
		if r.Event.Delivery == "not_sent" {
			return
		}
		action := sentAction{}
		if w.screen != nil {
			action = sentAction{control: controlIdentity(w.screen.Nodes, w.target), screen: AXElementFingerprint(w.screen.Nodes)}
		}
		w.sent[actedStep(r.Event.ActionID, w.runID)] = action
		w.dispatchEnd, w.answered = now, time.Time{}
		if t != nil && t.DispatchMillis != nil {
			w.dispatchMS += int64(*t.DispatchMillis)
		}
	}
}

// actedStep names the step an action was for, whichever attempt at it this was.
func actedStep(actionID, runID string) string {
	step, _, _ := strings.Cut(stepIDFromAction(actionID, runID), ":attempt:")
	return step
}

// wasSent reports what a step's action met, and whether it reached the application.
func (w *actionWatch) wasSent(stepID string) (sentAction, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	action, ok := w.sent[stepID]
	return action, ok
}

// dispatch is the time the program's actions took themselves, without the wait
// for a person or the captures around them.
func (w *actionWatch) dispatch() (start, end, answered time.Time) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.dispatchEnd.IsZero() {
		return time.Time{}, time.Time{}, time.Time{}
	}
	return w.dispatchEnd.Add(-time.Duration(w.dispatchMS) * time.Millisecond), w.dispatchEnd, w.answered
}

// capture is when the program last captured the screen.
func (w *actionWatch) capture() (start, end time.Time) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.screenAt.IsZero() {
		return time.Time{}, time.Time{}
	}
	return w.screenAt.Add(-time.Duration(w.tookMS) * time.Millisecond), w.screenAt
}

// controlIdentity names a control by what stays the same from one capture to the
// next: its role, name and identifier, and those of what it is in. Node IDs and
// labels do not serve, since IDs are a capture's own and two controls can share
// a label.
func controlIdentity(nodes []computer.Node, id string) string {
	byID := make(map[string]computer.Node, len(nodes))
	for _, n := range nodes {
		byID[n.ID] = n
	}
	var parts []string
	n, ok := byID[id]
	for left := len(nodes); ok && left > 0; left-- {
		identifier := ""
		if n.Identifier != nil {
			identifier = *n.Identifier
		}
		parts = append(parts, strings.Join([]string{n.Role, n.Name, identifier}, "\x00"))
		if n.Parent == nil {
			break
		}
		n, ok = byID[*n.Parent]
	}
	return strings.Join(parts, "\x01")
}

// selectorIdentity stands in for controlIdentity when the control was not seen.
func selectorIdentity(s workflow.Selector) string {
	var parts []string
	for _, rung := range s.Ladder() {
		parts = append(parts, strings.Join([]string{rung.Role, rung.Name, rung.Identifier, rung.Ancestor}, "\x00"))
	}
	return strings.Join(parts, "\x01")
}
