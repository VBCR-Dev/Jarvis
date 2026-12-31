// Package axdiff encodes desktop accessibility observations into compact,
// cache-friendly text snapshots and incremental deltas.
//
// Turn 1 emits a full normalized snapshot (anchor) with repeated browser
// static-text nodes deduplicated. Subsequent turns emit compact +#id, ~#id,
// and -#id diffs, automatically re-anchoring every ReanchorTurns turns or
// whenever the delta exceeds MaxDiffRatio of the full snapshot. Volatile
// per-turn metadata is placed in a compact tail section so earlier messages
// remain byte-identical for provider KV-cache reuse.
package axdiff

import (
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/bharathvbcr/Manvi/manvi/computer"
)

const (
	// ReanchorTurns forces a full AX snapshot after this many consecutive
	// turns since the last full anchor (e.g. turn 1 anchor, turns 2..6 deltas,
	// turn 7 forced re-anchor).
	ReanchorTurns = 6

	// MaxDiffRatio forces a full AX snapshot whenever either the delta line
	// ratio or the delta character ratio is at least 0.65.
	MaxDiffRatio = 0.65
)

// Encoded holds the compact model-facing text representation of an observation
// alongside encoding metadata.
type Encoded struct {
	Text           string
	IsFull         bool
	ReanchorReason string
	Turn           int
	NodeCount      int
	DedupedCount   int
}

// Encoder maintains per-run accessibility anchor state across turns.
type Encoder struct {
	mu               sync.Mutex
	turn             int
	turnsSinceAnchor int
	hasAnchor        bool
	prevOrder        []string
	prevLines        map[string]string
}

// NewEncoder constructs a fresh AX delta encoder for a multi-turn run.
func NewEncoder() *Encoder {
	return &Encoder{}
}

// Encode encodes obs as a full anchor on turn 1 or a compact delta on turns 2+,
// placing volatile metadata in a compact [META] tail section. It never mutates
// obs or any slice/pointer reachable from obs.
func (e *Encoder) Encode(obs computer.Observation) Encoded {
	e.mu.Lock()
	defer e.mu.Unlock()

	e.turn++
	order, lines, deduped := normalizeNodes(obs.Nodes)
	fullBody := formatFullBody(order, lines)

	isFull := false
	reason := ""
	var body string

	if !e.hasAnchor {
		isFull = true
		reason = "initial"
		body = fullBody
	} else {
		e.turnsSinceAnchor++
		if e.turnsSinceAnchor >= ReanchorTurns {
			isFull = true
			reason = "interval"
			body = fullBody
		} else {
			diffLines := diffElementLines(e.prevOrder, e.prevLines, order, lines)
			diffBody := strings.Join(diffLines, "\n")
			lineDenom := max(len(order), len(e.prevOrder), 1)
			charDenom := max(len(fullBody), 1)
			lineRatio := float64(len(diffLines)) / float64(lineDenom)
			charRatio := float64(len(diffBody)) / float64(charDenom)
			if len(diffLines) > 0 && (lineRatio >= MaxDiffRatio || charRatio >= MaxDiffRatio) {
				isFull = true
				reason = "ratio"
				body = fullBody
			} else {
				body = diffBody
			}
		}
	}

	e.prevOrder = order
	e.prevLines = lines
	if isFull {
		e.hasAnchor = true
		e.turnsSinceAnchor = 0
	}

	var b strings.Builder
	if isFull {
		b.WriteString("[AX SNAPSHOT]")
	} else {
		b.WriteString("[AX DELTA]")
	}
	writeWindowHeader(&b, obs)
	b.WriteByte('\n')
	if body == "" {
		if isFull {
			b.WriteString("(no ax nodes)\n")
		} else {
			b.WriteString("(no ax changes)\n")
		}
	} else {
		b.WriteString(body)
		b.WriteByte('\n')
	}
	writeVolatileTail(&b, obs)

	return Encoded{
		Text:           b.String(),
		IsFull:         isFull,
		ReanchorReason: reason,
		Turn:           e.turn,
		NodeCount:      len(order),
		DedupedCount:   deduped,
	}
}

// EncodeCompact encodes a single-shot observation with browser static-text
// deduplication and volatile per-turn fields (observation_id, epoch,
// captured_at_ms, tree_at_ms) stripped. It never mutates obs.
func EncodeCompact(obs computer.Observation) string {
	order, lines, _ := normalizeNodes(obs.Nodes)
	body := formatFullBody(order, lines)

	var b strings.Builder
	b.WriteString("[AX SNAPSHOT]")
	writeWindowHeader(&b, obs)
	b.WriteByte('\n')
	if body == "" {
		b.WriteString("(no ax nodes)")
	} else {
		b.WriteString(body)
	}
	return b.String()
}

func writeWindowHeader(b *strings.Builder, obs computer.Observation) {
	if obs.Window.Title != "" {
		b.WriteString(" window=")
		b.WriteString(strconv.Quote(collapseWhitespace(obs.Window.Title)))
	}
	if obs.Window.ProcessIdentity != "" {
		b.WriteString(" process=")
		b.WriteString(obs.Window.ProcessIdentity)
	}
	b.WriteString(" complete=")
	b.WriteString(strconv.FormatBool(obs.Complete))
	if obs.PointerMotion {
		b.WriteString(" pointer_motion=true")
	}
	if obs.TruncatedReason != "" {
		b.WriteString(" truncated=")
		b.WriteString(strconv.Quote(obs.TruncatedReason))
	}
}

func writeVolatileTail(b *strings.Builder, obs computer.Observation) {
	b.WriteString("[META]")
	if obs.ID != "" {
		b.WriteString(" observation_id=")
		b.WriteString(obs.ID)
	}
	b.WriteString(" epoch=")
	b.WriteString(strconv.FormatUint(obs.Epoch, 10))
	b.WriteString(" captured_at_ms=")
	b.WriteString(strconv.FormatUint(obs.CapturedAtMillis, 10))
	b.WriteString(" tree_at_ms=")
	b.WriteString(strconv.FormatUint(obs.TreeAtMillis, 10))
}

func normalizeNodes(nodes []computer.Node) ([]string, map[string]string, int) {
	order := make([]string, 0, len(nodes))
	lines := make(map[string]string, len(nodes))
	seenStaticText := make(map[staticTextKey]struct{})
	deduped := 0

	for i, n := range nodes {
		if isDeduplicableStaticText(n) {
			key := staticTextKey{
				role:  normalizeRole(n.Role),
				name:  collapseWhitespace(n.Name),
				value: collapseWhitespace(derefString(n.Value)),
			}
			if _, seen := seenStaticText[key]; seen {
				deduped++
				continue
			}
			seenStaticText[key] = struct{}{}
		}

		id := strings.TrimSpace(n.ID)
		if id == "" {
			id = "idx_" + strconv.Itoa(i)
		}
		// Ensure unique key even if an upstream tree emits duplicate IDs.
		if _, exists := lines[id]; exists {
			suffix := 2
			for {
				candidate := id + "_" + strconv.Itoa(suffix)
				if _, taken := lines[candidate]; !taken {
					id = candidate
					break
				}
				suffix++
			}
		}

		order = append(order, id)
		lines[id] = formatNodeLine(id, n)
	}

	return order, lines, deduped
}

type staticTextKey struct {
	role  string
	name  string
	value string
}

func isDeduplicableStaticText(n computer.Node) bool {
	if n.Editable || len(n.Actions) > 0 {
		return false
	}
	return isStaticTextRole(n.Role)
}

func isStaticTextRole(role string) bool {
	switch normalizeRole(role) {
	case "static_text", "axstatictext", "text", "label":
		return true
	default:
		return false
	}
}

func normalizeRole(role string) string {
	return strings.ToLower(strings.TrimSpace(role))
}

func formatNodeLine(id string, n computer.Node) string {
	var b strings.Builder
	b.WriteByte('#')
	b.WriteString(id)
	role := strings.TrimSpace(n.Role)
	if role != "" {
		b.WriteByte(' ')
		b.WriteString(role)
	}
	name := collapseWhitespace(n.Name)
	if name != "" {
		b.WriteByte(' ')
		b.WriteString(strconv.Quote(name))
	}
	if n.Value != nil {
		val := collapseWhitespace(*n.Value)
		if val != "" {
			b.WriteString(" val=")
			b.WriteString(strconv.Quote(val))
		}
	}
	if n.Identifier != nil {
		ident := strings.TrimSpace(*n.Identifier)
		if ident != "" {
			b.WriteString(" ident=")
			b.WriteString(ident)
		}
	}
	if n.Parent != nil {
		parent := strings.TrimSpace(*n.Parent)
		if parent != "" {
			b.WriteString(" parent=")
			b.WriteString(parent)
		}
	}
	if n.Bounds != nil {
		fmt.Fprintf(&b, " bounds=%d,%d,%dx%d",
			int(math.Round(n.Bounds.X)),
			int(math.Round(n.Bounds.Y)),
			int(math.Round(n.Bounds.Width)),
			int(math.Round(n.Bounds.Height)),
		)
	}
	if !n.Enabled {
		b.WriteString(" disabled")
	}
	if n.Editable {
		b.WriteString(" editable")
	}
	if len(n.Actions) > 0 {
		actions := slices.Clone(n.Actions)
		slices.Sort(actions)
		b.WriteString(" actions=[")
		b.WriteString(strings.Join(actions, ","))
		b.WriteByte(']')
	}
	return b.String()
}

func formatFullBody(order []string, lines map[string]string) string {
	if len(order) == 0 {
		return ""
	}
	out := make([]string, len(order))
	for i, id := range order {
		out[i] = lines[id]
	}
	return strings.Join(out, "\n")
}

func diffElementLines(prevOrder []string, prevLines map[string]string, currOrder []string, currLines map[string]string) []string {
	var diff []string
	for _, id := range currOrder {
		currLine := currLines[id]
		prevLine, existed := prevLines[id]
		if !existed {
			diff = append(diff, "+"+currLine)
		} else if currLine != prevLine {
			diff = append(diff, "~"+currLine)
		}
	}
	for _, id := range prevOrder {
		if _, exists := currLines[id]; !exists {
			diff = append(diff, "-#"+id)
		}
	}
	return diff
}

func collapseWhitespace(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

func derefString(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}
