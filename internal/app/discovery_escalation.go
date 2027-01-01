package app

// Freefall v0.6.0 sticky planner escalation limits (brain/escalation.py).
const (
	escalationMaxRequests    = 5
	escalationMaxConsecutive = 3
	escalationMidpointTurn   = 6

	escalationRefusalThreshold     = 2
	escalationIneffectiveThreshold = 2
	escalationStagnantThreshold    = 4
)

// plannerEscalationEvent records one escalated planner request in discovery
// run metadata (discovery.json).
type plannerEscalationEvent struct {
	Turn        int    `json:"turn"`
	Provider    string `json:"provider"`
	Model       string `json:"model"`
	Reason      string `json:"reason"`
	RequestNum  int    `json:"request_num"`
	Consecutive int    `json:"consecutive"`
}

// escalationTurnObservation summarizes the outcome of one completed planner
// turn so plannerEscalation can decide whether to arm sticky escalation.
type escalationTurnObservation struct {
	Refused       bool
	Repeat        bool
	Ineffective   bool
	Stagnant      bool
	ScreenChanged bool
}

// plannerEscalation is the sticky escalation state machine inside linePlanner.
// Once triggered by 2 refusals, a repeat, 2 ineffective turns, 4 stagnant turns,
// or turn 5 midpoint (before turn 6), it holds the escalation model for up to
// escalationMaxConsecutive (3) consecutive turns and stops permanently after
// escalationMaxRequests (5) total escalated requests.
type plannerEscalation struct {
	enabled  bool
	provider string
	model    string

	turns        int
	requests     int
	consecutive  int
	active       bool
	activeReason string

	refusals     int
	ineffective  int
	stagnant     int
	midpointUsed bool

	events []plannerEscalationEvent
}

func newPlannerEscalation(provider, model string) *plannerEscalation {
	return &plannerEscalation{
		enabled:  provider != "" && model != "",
		provider: provider,
		model:    model,
	}
}

// route decides whether the next planner request should use the escalation
// provider/model and returns the trigger reason when escalated.
func (e *plannerEscalation) route() (escalated bool, reason string) {
	if e == nil || !e.enabled || !e.active {
		return false, ""
	}
	if e.requests >= escalationMaxRequests {
		e.active = false
		e.consecutive = 0
		return false, ""
	}
	if e.consecutive >= escalationMaxConsecutive {
		e.active = false
		e.consecutive = 0
		e.refusals = 0
		e.ineffective = 0
		e.stagnant = 0
		return false, ""
	}
	e.requests++
	e.consecutive++
	reason = e.activeReason
	e.events = append(e.events, plannerEscalationEvent{
		Turn:        e.turns + 1,
		Provider:    e.provider,
		Model:       e.model,
		Reason:      reason,
		RequestNum:  e.requests,
		Consecutive: e.consecutive,
	})
	return true, reason
}

// observe records the outcome of the just-completed planner turn and arms
// sticky escalation when any trigger threshold is met.
func (e *plannerEscalation) observe(obs escalationTurnObservation) {
	if e == nil || !e.enabled {
		return
	}
	e.turns++

	// If the just-completed escalated turn exhausted the sticky window, release
	// escalation, clear streak counters, and return so the next turn always
	// returns to the primary planner (never exceeding MAX_CONSECUTIVE = 3).
	if e.active && (e.consecutive >= escalationMaxConsecutive || e.requests >= escalationMaxRequests) {
		e.active = false
		e.consecutive = 0
		e.refusals = 0
		e.ineffective = 0
		e.stagnant = 0
		return
	}

	if obs.Refused {
		e.refusals++
	} else {
		e.refusals = 0
	}
	if obs.Ineffective {
		e.ineffective++
	} else if obs.ScreenChanged {
		e.ineffective = 0
	}
	if obs.Stagnant && !obs.ScreenChanged {
		e.stagnant++
	} else if obs.ScreenChanged {
		e.stagnant = 0
	}

	if e.requests >= escalationMaxRequests {
		e.active = false
		return
	}

	reason := ""
	switch {
	case e.refusals >= escalationRefusalThreshold:
		reason = "refused"
	case obs.Repeat:
		reason = "repeat"
	case e.ineffective >= escalationIneffectiveThreshold:
		reason = "ineffective"
	case e.stagnant >= escalationStagnantThreshold:
		reason = "stagnant"
	case !e.midpointUsed && e.requests == 0 && e.turns == escalationMidpointTurn-1:
		e.midpointUsed = true
		reason = "midpoint"
	}
	if reason != "" && !e.active {
		e.active = true
		e.activeReason = reason
		e.consecutive = 0
	}
}

// snapshot returns a copy of all recorded escalation events for run metadata.
func (e *plannerEscalation) snapshot() []plannerEscalationEvent {
	if e == nil || len(e.events) == 0 {
		return nil
	}
	out := make([]plannerEscalationEvent, len(e.events))
	copy(out, e.events)
	return out
}
