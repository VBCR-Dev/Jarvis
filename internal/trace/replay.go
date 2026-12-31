// Package trace reconstructs deterministic state without a desktop or provider.
package trace

import (
	"bufio"
	"bytes"
	"encoding/json/v2"
	"errors"
	"fmt"
	"reflect"
	"strings"

	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

// The two forms of an events.jsonl record. Only the second carries timings.
const (
	recordSchemaV1 = 1
	recordSchemaV2 = 2
)

// Timing is the six clocks of one action as Manvi's computer.ActionTiming writes
// them. It is declared again here, as Record is, because replay is offline and
// must not depend on the desktop client.
type Timing struct {
	ObservationMS int64  `json:"observation"`
	TransportMS   int64  `json:"transport"`
	InferenceMS   int64  `json:"inference"`
	DispatchMS    int64  `json:"dispatch"`
	AppResponseMS int64  `json:"app_response"`
	FeedbackMS    int64  `json:"feedback"`
	LineMS        int64  `json:"line"`
	TotalMS       int64  `json:"total"`
	Action        string `json:"action,omitempty"`
	Mode          string `json:"mode,omitempty"`
	Label         string `json:"label,omitempty"`
}

// Validate refuses negative durations and unbounded text.
func (t Timing) Validate() error {
	if min(t.ObservationMS, t.TransportMS, t.InferenceMS, t.DispatchMS, t.AppResponseMS, t.FeedbackMS, t.LineMS, t.TotalMS) < 0 {
		return errors.New("six-clock timing durations must be non-negative")
	}
	for _, s := range []string{t.Action, t.Mode, t.Label} {
		if len(s) > 8192 || strings.ContainsRune(s, 0) {
			return errors.New("six-clock timing metadata must be bounded and contain no NUL")
		}
	}
	return nil
}

// Record is the part of an events.jsonl line that a replay reads.
type Record struct {
	SchemaVersion int             `json:"schema_version,omitempty"`
	Kind          string          `json:"kind"`
	Stage         string          `json:"stage,omitempty"`
	ActionID      string          `json:"action_id"`
	Event         *workflow.Event `json:"event,omitempty"`
	Timing        *Timing         `json:"timing,omitempty"`
}

type Journal struct {
	SchemaVersion int              `json:"schema_version,omitempty"`
	Initial       workflow.State   `json:"initial"`
	State         workflow.State   `json:"state"`
	Events        []workflow.Event `json:"events"`
	Timings       []Timing         `json:"timings,omitempty"`
	Error         string           `json:"error,omitempty"`
}

// TimingRow is one aligned per-action row in a six-clock latency summary table.
type TimingRow struct {
	ActionID string `json:"action_id"`
	Stage    string `json:"stage,omitempty"`
	Timing   Timing `json:"timing"`
}

// FormatTimingTable renders an aligned per-action six-clock latency table in milliseconds.
func FormatTimingTable(rows []TimingRow) string {
	var b strings.Builder
	b.WriteString(fmt.Sprintf("%-24s %-8s %7s %9s %9s %8s %7s %8s %8s %9s\n",
		"ACTION", "MODE", "OBS(ms)", "XPORT(ms)", "INFER(ms)", "DISP(ms)", "APP(ms)", "FDBK(ms)", "LINE(ms)", "TOTAL(ms)"))
	for _, r := range rows {
		action := r.Timing.Action
		if action == "" {
			action = r.ActionID
		}
		if action == "" {
			action = r.Stage
		}
		if len(action) > 24 {
			action = action[:21] + "..."
		}
		mode := r.Timing.Mode
		if mode == "" {
			mode = "-"
		}
		t := r.Timing
		b.WriteString(fmt.Sprintf("%-24s %-8s %7d %9d %9d %8d %7d %8d %8d %9d\n",
			action, mode, t.ObservationMS, t.TransportMS, t.InferenceMS, t.DispatchMS, t.AppResponseMS, t.FeedbackMS, t.LineMS, t.TotalMS))
	}
	return b.String()
}

// MaxReplayStepsBytes bounds the encoded size of the stepped replay returned to
// clients so the whole response stays well under the workbench's response cap.
const MaxReplayStepsBytes = 8 << 20

// ReplayStep captures a single replayed event along with the reconstructed
// workflow.State immediately after reducing it. The state before a step is
// the previous step's After (or ReplayResult.Initial for the first step), so
// it is not repeated on the wire.
type ReplayStep struct {
	Index int            `json:"index"`
	Event workflow.Event `json:"event"`
	After workflow.State `json:"after"`
}

// BoundSteps returns steps unchanged when their JSON encoding fits in limit
// bytes. Otherwise it returns no steps and true, so callers can report that
// the stepped view was omitted instead of sending an oversized response.
func BoundSteps(steps []ReplayStep, limit int) ([]ReplayStep, bool, error) {
	encoded, err := json.Marshal(steps)
	if err != nil {
		return nil, false, err
	}
	if len(encoded) > limit {
		return nil, true, nil
	}
	return steps, false, nil
}

// ReplayResult holds the initial admission state, terminal reconstructed state,
// per-event stepped snapshots bounded by the 4096-event replay limit, and any
// reconstructed six-clock latency rows/table from v2 journals.
type ReplayResult struct {
	SchemaVersion int            `json:"schema_version,omitempty"`
	Initial       workflow.State `json:"initial"`
	State         workflow.State `json:"state"`
	Steps         []ReplayStep   `json:"steps"`
	Timings       []TimingRow    `json:"timings,omitempty"`
	TimingTable   string         `json:"timing_table,omitempty"`
}

func Replay(capability, raw []byte, inputs map[string]workflow.Value) (workflow.State, error) {
	res, err := ReplaySteps(capability, raw, inputs)
	return res.State, err
}

func ReplaySteps(capability, raw []byte, inputs map[string]workflow.Value) (ReplayResult, error) {
	p, err := workflow.Compile(capability)
	if err != nil {
		return ReplayResult{}, err
	}
	if len(raw) > 16<<20 {
		return ReplayResult{}, errors.New("trace exceeds16 MiB")
	}
	var j Journal
	if err = workflow.DecodeStrict(raw, &j); err != nil {
		return ReplayResult{}, err
	}
	version := j.SchemaVersion
	if version == 0 {
		version = recordSchemaV1
	}
	if version != recordSchemaV1 && version != recordSchemaV2 {
		return ReplayResult{}, fmt.Errorf("unsupported trace schema_version %d", version)
	}
	initial, err := workflow.NewState(p, j.Initial.RunID, j.Initial.SessionID, j.Initial.Epoch)
	if err != nil {
		return ReplayResult{}, err
	}
	if !reflect.DeepEqual(initial, j.Initial) {
		return ReplayResult{}, errors.New("trace initial state is not canonical admission")
	}
	if len(j.Events) > 4096 {
		return ReplayResult{}, errors.New("trace event limit exceeded")
	}
	steps := make([]ReplayStep, 0, len(j.Events))
	s := j.Initial
	for i, e := range j.Events {
		next, _, err := workflow.Reduce(p, s, e, inputs)
		if err != nil {
			return ReplayResult{SchemaVersion: version, Initial: j.Initial, State: s, Steps: steps}, fmt.Errorf("event %d: %w", e.Sequence, err)
		}
		steps = append(steps, ReplayStep{
			Index: i,
			Event: e,
			After: next,
		})
		s = next
	}
	if !reflect.DeepEqual(s, j.State) {
		return ReplayResult{SchemaVersion: version, Initial: j.Initial, State: s, Steps: steps}, errors.New("reconstructed state disagrees with recorded terminal state")
	}
	var timings []TimingRow
	for _, t := range j.Timings {
		if err := t.Validate(); err != nil {
			return ReplayResult{}, err
		}
		timings = append(timings, TimingRow{ActionID: t.Action, Timing: t})
	}
	table := ""
	if len(timings) > 0 {
		table = FormatTimingTable(timings)
	}
	return ReplayResult{
		SchemaVersion: version,
		Initial:       j.Initial,
		State:         s,
		Steps:         steps,
		Timings:       timings,
		TimingTable:   table,
	}, nil
}

// MaxEventsBytes bounds an events.jsonl file, as the journal that writes one does.
const MaxEventsBytes = 64 << 20

// DecodeEventsJSONL decodes a unified v1 or v2 events.jsonl journal, validating
// schema versions and any embedded six-clock timing payloads.
func DecodeEventsJSONL(raw []byte) ([]Record, int, error) {
	if len(raw) > MaxEventsBytes {
		return nil, 0, errors.New("events.jsonl exceeds 64 MiB")
	}
	scanner := bufio.NewScanner(bytes.NewReader(raw))
	scanner.Buffer(make([]byte, 64<<10), 2<<20)
	var records []Record
	version := recordSchemaV1
	lineNo := 0
	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		lineNo++
		var rec Record
		if err := json.Unmarshal(line, &rec); err != nil {
			return nil, 0, fmt.Errorf("events.jsonl line %d: %w", lineNo, err)
		}
		switch rec.SchemaVersion {
		case 0, recordSchemaV1:
		case recordSchemaV2:
			version = recordSchemaV2
		default:
			return nil, 0, fmt.Errorf("events.jsonl line %d: unsupported schema_version %d", lineNo, rec.SchemaVersion)
		}
		if rec.Timing != nil {
			if rec.SchemaVersion != recordSchemaV2 {
				return nil, 0, fmt.Errorf("events.jsonl line %d: timing payload requires schema_version 2", lineNo)
			}
			if err := rec.Timing.Validate(); err != nil {
				return nil, 0, fmt.Errorf("events.jsonl line %d: %w", lineNo, err)
			}
		}
		records = append(records, rec)
		if len(records) > 4096 {
			return nil, 0, errors.New("events.jsonl record limit exceeded")
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, 0, err
	}
	if len(records) == 0 {
		return nil, 0, errors.New("events.jsonl contains no records")
	}
	return records, version, nil
}

// ReplayEventsJSONL reconstructs both workflow state transitions and aligned
// six-clock latency tables directly from a unified v1 or v2 events.jsonl file.
func ReplayEventsJSONL(capability, raw []byte, inputs map[string]workflow.Value) (ReplayResult, error) {
	records, version, err := DecodeEventsJSONL(raw)
	if err != nil {
		return ReplayResult{}, err
	}
	var events []workflow.Event
	var timings []TimingRow
	for _, rec := range records {
		if rec.Event != nil {
			events = append(events, *rec.Event)
		}
		if rec.Timing != nil {
			timings = append(timings, TimingRow{
				ActionID: rec.ActionID,
				Stage:    rec.Stage,
				Timing:   *rec.Timing,
			})
		}
	}
	res := ReplayResult{
		SchemaVersion: version,
		Timings:       timings,
	}
	if len(timings) > 0 {
		res.TimingTable = FormatTimingTable(timings)
	}
	if len(capability) == 0 || len(events) == 0 {
		return res, nil
	}
	p, err := workflow.Compile(capability)
	if err != nil {
		return ReplayResult{}, err
	}
	first := events[0]
	initial, err := workflow.NewState(p, first.RunID, first.SessionID, first.Epoch)
	if err != nil {
		return ReplayResult{}, err
	}
	res.Initial = initial
	s := initial
	steps := make([]ReplayStep, 0, len(events))
	for i, e := range events {
		next, _, err := workflow.Reduce(p, s, e, inputs)
		if err != nil {
			res.State = s
			res.Steps = steps
			return res, fmt.Errorf("event %d: %w", e.Sequence, err)
		}
		steps = append(steps, ReplayStep{Index: i, Event: e, After: next})
		s = next
	}
	res.State = s
	res.Steps = steps
	return res, nil
}
