package app

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
)

// CoordMode selects how numeric screen coordinates in streamed line commands
// are validated and scaled.
type CoordMode string

const (
	// CoordModePixels interprets coordinates directly as viewport pixels.
	CoordModePixels CoordMode = "pixels"
	// CoordModeNorm1000 interprets coordinates in [0, 1000] and scales them to
	// viewport pixel dimensions.
	CoordModeNorm1000 CoordMode = "norm1000"
)

// ErrUnclosedThinkBlock is returned by LineParser.Flush when a streamed
// <think> block was never closed with </think>.
var ErrUnclosedThinkBlock = errors.New("line parser: unclosed <think> block")

// LineParserConfig configures coordinate validation and scaling for LineParser.
type LineParserConfig struct {
	CoordMode CoordMode
	Width     int
	Height    int
}

// ParsedCommand represents one validated single-line command emitted by the
// streaming planner.
type ParsedCommand struct {
	Kind    string
	Raw     string
	Line    int
	X       float64
	Y       float64
	X2      float64
	Y2      float64
	DeltaX  int
	DeltaY  int
	Text    string
	Key     string
	Keys    []string
	WaitMS  int
	Step    *discoveryStepArgs
	Publish *discoveryPublishArgs
}

// LineParser incrementally parses streamed planner text chunks into validated
// commands. Modeled on Freefall's LineParser (commands.py), it splits on
// newlines across arbitrary chunk boundaries, strips <think>...</think> blocks,
// unwraps markdown code fences, validates coordinates in pixels or norm1000,
// and rejects unclosed thinking blocks on Flush.
type LineParser struct {
	cfg     LineParserConfig
	inThink bool
	rawBuf  string
	lineBuf string
	lineNum int
}

// NewLineParser creates a new incremental LineParser. If cfg.CoordMode is
// empty it defaults to CoordModePixels.
func NewLineParser(cfg LineParserConfig) *LineParser {
	if cfg.CoordMode == "" {
		cfg.CoordMode = CoordModePixels
	}
	return &LineParser{cfg: cfg}
}

// SetViewport updates the viewport dimensions used for coordinate scaling and
// bounds checking (for example after an initial desktop observation).
func (p *LineParser) SetViewport(width, height int) {
	p.cfg.Width = width
	p.cfg.Height = height
}

// Feed ingests the next streamed text chunk and immediately returns any
// complete, validated commands whose terminating newline has arrived.
func (p *LineParser) Feed(chunk string) ([]ParsedCommand, error) {
	if chunk == "" {
		return nil, nil
	}
	visible := p.stripThinkIncremental(chunk, false)
	if visible == "" {
		return nil, nil
	}
	p.lineBuf += visible
	return p.drainCompleteLines()
}

// parsedLine is one command line for the live planner: a command, or the reason
// the line could not be one.
type parsedLine struct {
	Raw     string
	Command ParsedCommand
	Err     error
}

// feedLines is Feed for a live model, whose text also holds prose. A line that is
// not a command is ignored, and a malformed command is returned with its error so
// the model can be told, without stopping the lines after it.
func (p *LineParser) feedLines(chunk string) []parsedLine {
	p.lineBuf += p.stripThinkIncremental(chunk, false)
	var out []parsedLine
	for {
		nl := strings.IndexByte(p.lineBuf, '\n')
		if nl < 0 {
			return out
		}
		line := p.lineBuf[:nl]
		p.lineBuf = p.lineBuf[nl+1:]
		out = p.appendLine(out, line)
	}
}

// flushLines ends the stream. An unclosed <think> block yields nothing.
func (p *LineParser) flushLines() []parsedLine {
	if p.inThink {
		p.rawBuf, p.lineBuf = "", ""
		return nil
	}
	line := p.lineBuf + p.rawBuf
	p.rawBuf, p.lineBuf = "", ""
	return p.appendLine(nil, line)
}

func (p *LineParser) appendLine(out []parsedLine, line string) []parsedLine {
	line = strings.TrimSpace(line)
	p.lineNum++
	if !looksLikeCommand(line) {
		return out
	}
	cmd, ok, err := p.parseLine(line, p.lineNum)
	if err != nil {
		return append(out, parsedLine{Raw: line, Err: err})
	}
	if ok {
		out = append(out, parsedLine{Raw: line, Command: cmd})
	}
	return out
}

// looksLikeCommand separates a command from a sentence that starts with the same
// word ("Observe the window", "Click the button").
func looksLikeCommand(line string) bool {
	verb, rest := splitVerb(line)
	rest = strings.TrimSpace(rest)
	switch strings.ToLower(verb) {
	case "observe", "desktop_observe":
		return rest == ""
	case "done":
		return true
	case "step", "desktop_step", "publish", "capability_publish":
		return strings.HasPrefix(rest, "{")
	case "click", "double_click", "right_click", "move", "drag", "scroll", "wait":
		return rest != "" && strings.ContainsRune("-0123456789", rune(rest[0]))
	case "type", "wait_for", "wait_gone":
		return strings.HasPrefix(rest, "\"")
	case "key", "hotkey":
		return rest != "" && !strings.ContainsAny(rest, " \t")
	default:
		return false
	}
}

// Flush finishes the stream, validating that no <think> block remains unclosed
// and parsing any trailing command line without a final newline.
func (p *LineParser) Flush() ([]ParsedCommand, error) {
	if p.inThink {
		return nil, ErrUnclosedThinkBlock
	}
	if p.rawBuf != "" {
		p.lineBuf += p.rawBuf
		p.rawBuf = ""
	}
	cmds, err := p.drainCompleteLines()
	if err != nil {
		return cmds, err
	}
	if p.lineBuf != "" {
		line := strings.TrimSuffix(p.lineBuf, "\r")
		p.lineBuf = ""
		p.lineNum++
		cmd, ok, err := p.parseLine(line, p.lineNum)
		if err != nil {
			return cmds, err
		}
		if ok {
			cmds = append(cmds, cmd)
		}
	}
	return cmds, nil
}

const (
	thinkOpenTag  = "<think>"
	thinkCloseTag = "</think>"
)

// stripThinkIncremental removes <think>...</think> blocks across arbitrary
// chunk boundaries while retaining only the shortest possible partial tag
// suffix in p.rawBuf.
func (p *LineParser) stripThinkIncremental(chunk string, final bool) string {
	p.rawBuf += chunk
	var out strings.Builder
	for len(p.rawBuf) > 0 {
		lower := strings.ToLower(p.rawBuf)
		if p.inThink {
			idx := strings.Index(lower, thinkCloseTag)
			if idx >= 0 {
				p.rawBuf = p.rawBuf[idx+len(thinkCloseTag):]
				p.inThink = false
				continue
			}
			// Discard everything except a potential trailing prefix of </think>.
			keep := partialTagSuffixLen(lower, thinkCloseTag)
			if keep > 0 && !final {
				p.rawBuf = p.rawBuf[len(p.rawBuf)-keep:]
			} else {
				p.rawBuf = ""
			}
			break
		}
		idx := strings.Index(lower, thinkOpenTag)
		if idx >= 0 {
			out.WriteString(p.rawBuf[:idx])
			p.rawBuf = p.rawBuf[idx+len(thinkOpenTag):]
			p.inThink = true
			continue
		}
		if final {
			out.WriteString(p.rawBuf)
			p.rawBuf = ""
			break
		}
		keep := partialTagSuffixLen(lower, thinkOpenTag)
		emitLen := len(p.rawBuf) - keep
		if emitLen > 0 {
			out.WriteString(p.rawBuf[:emitLen])
			p.rawBuf = p.rawBuf[emitLen:]
		}
		break
	}
	return out.String()
}

// partialTagSuffixLen returns the length of the longest proper suffix of s
// that is a prefix of tag (both already lowercased).
func partialTagSuffixLen(s, tag string) int {
	maxLen := len(tag) - 1
	if len(s) < maxLen {
		maxLen = len(s)
	}
	for n := maxLen; n > 0; n-- {
		if strings.HasSuffix(s, tag[:n]) {
			return n
		}
	}
	return 0
}

func (p *LineParser) drainCompleteLines() ([]ParsedCommand, error) {
	var cmds []ParsedCommand
	for {
		nl := strings.IndexByte(p.lineBuf, '\n')
		if nl < 0 {
			break
		}
		line := strings.TrimSuffix(p.lineBuf[:nl], "\r")
		p.lineBuf = p.lineBuf[nl+1:]
		p.lineNum++
		cmd, ok, err := p.parseLine(line, p.lineNum)
		if err != nil {
			return cmds, err
		}
		if ok {
			cmds = append(cmds, cmd)
		}
	}
	return cmds, nil
}

func (p *LineParser) parseLine(rawLine string, lineNum int) (ParsedCommand, bool, error) {
	trimmed := strings.TrimSpace(rawLine)
	if trimmed == "" {
		return ParsedCommand{}, false, nil
	}
	// Unwrap markdown code fences (``` or ```lang).
	if strings.HasPrefix(trimmed, "```") {
		return ParsedCommand{}, false, nil
	}
	// Ignore comment lines.
	if strings.HasPrefix(trimmed, "#") || strings.HasPrefix(trimmed, "//") {
		return ParsedCommand{}, false, nil
	}

	verb, rest := splitVerb(trimmed)
	verbLower := strings.ToLower(verb)

	switch verbLower {
	case "observe", "desktop_observe":
		if strings.TrimSpace(rest) != "" {
			return ParsedCommand{}, false, fmt.Errorf("line %d: %s takes no arguments", lineNum, verbLower)
		}
		return ParsedCommand{Kind: "observe", Raw: trimmed, Line: lineNum}, true, nil

	case "step", "desktop_step":
		payload := strings.TrimSpace(rest)
		if payload == "" {
			return ParsedCommand{}, false, fmt.Errorf("line %d: %s requires JSON step arguments", lineNum, verbLower)
		}
		var args discoveryStepArgs
		if err := json.Unmarshal([]byte(payload), &args); err != nil {
			return ParsedCommand{}, false, fmt.Errorf("line %d: invalid %s JSON: %w", lineNum, verbLower, err)
		}
		if strings.TrimSpace(args.Kind) == "" {
			return ParsedCommand{}, false, fmt.Errorf("line %d: %s requires kind", lineNum, verbLower)
		}
		return ParsedCommand{Kind: "step", Raw: trimmed, Line: lineNum, Step: &args}, true, nil

	case "publish", "capability_publish":
		payload := strings.TrimSpace(rest)
		if payload == "" {
			return ParsedCommand{}, false, fmt.Errorf("line %d: %s requires JSON publish arguments", lineNum, verbLower)
		}
		var args discoveryPublishArgs
		if err := json.Unmarshal([]byte(payload), &args); err != nil {
			return ParsedCommand{}, false, fmt.Errorf("line %d: invalid %s JSON: %w", lineNum, verbLower, err)
		}
		return ParsedCommand{Kind: "publish", Raw: trimmed, Line: lineNum, Publish: &args}, true, nil

	case "done":
		return ParsedCommand{Kind: "done", Raw: trimmed, Line: lineNum, Text: strings.TrimSpace(rest)}, true, nil

	case "click", "double_click", "right_click", "move":
		fields := strings.Fields(rest)
		if len(fields) != 2 {
			return ParsedCommand{}, false, fmt.Errorf("line %d: %s requires 2 coordinates (x y)", lineNum, verbLower)
		}
		x, y, err := p.parsePoint(fields[0], fields[1], lineNum)
		if err != nil {
			return ParsedCommand{}, false, err
		}
		return ParsedCommand{Kind: verbLower, Raw: trimmed, Line: lineNum, X: x, Y: y}, true, nil

	case "drag":
		fields := strings.Fields(rest)
		if len(fields) != 4 {
			return ParsedCommand{}, false, fmt.Errorf("line %d: drag requires 4 coordinates (x1 y1 x2 y2)", lineNum)
		}
		x1, y1, err := p.parsePoint(fields[0], fields[1], lineNum)
		if err != nil {
			return ParsedCommand{}, false, err
		}
		x2, y2, err := p.parsePoint(fields[2], fields[3], lineNum)
		if err != nil {
			return ParsedCommand{}, false, err
		}
		return ParsedCommand{Kind: "drag", Raw: trimmed, Line: lineNum, X: x1, Y: y1, X2: x2, Y2: y2}, true, nil

	case "scroll":
		fields := strings.Fields(rest)
		switch len(fields) {
		case 1:
			dy, err := strconv.Atoi(fields[0])
			if err != nil {
				return ParsedCommand{}, false, fmt.Errorf("line %d: scroll delta must be integer: %w", lineNum, err)
			}
			return ParsedCommand{Kind: "scroll", Raw: trimmed, Line: lineNum, DeltaY: dy}, true, nil
		case 3:
			x, y, err := p.parsePoint(fields[0], fields[1], lineNum)
			if err != nil {
				return ParsedCommand{}, false, err
			}
			dy, err := strconv.Atoi(fields[2])
			if err != nil {
				return ParsedCommand{}, false, fmt.Errorf("line %d: scroll delta must be integer: %w", lineNum, err)
			}
			return ParsedCommand{Kind: "scroll", Raw: trimmed, Line: lineNum, X: x, Y: y, DeltaY: dy}, true, nil
		case 4:
			x, y, err := p.parsePoint(fields[0], fields[1], lineNum)
			if err != nil {
				return ParsedCommand{}, false, err
			}
			dx, err := strconv.Atoi(fields[2])
			if err != nil {
				return ParsedCommand{}, false, fmt.Errorf("line %d: scroll dx must be integer: %w", lineNum, err)
			}
			dy, err := strconv.Atoi(fields[3])
			if err != nil {
				return ParsedCommand{}, false, fmt.Errorf("line %d: scroll dy must be integer: %w", lineNum, err)
			}
			return ParsedCommand{Kind: "scroll", Raw: trimmed, Line: lineNum, X: x, Y: y, DeltaX: dx, DeltaY: dy}, true, nil
		default:
			return ParsedCommand{}, false, fmt.Errorf("line %d: scroll requires (dy), (x y dy), or (x y dx dy)", lineNum)
		}

	case "type":
		text := strings.TrimSpace(rest)
		if text == "" {
			return ParsedCommand{}, false, fmt.Errorf("line %d: type requires text", lineNum)
		}
		if len(text) >= 2 && text[0] == '"' && text[len(text)-1] == '"' {
			unquoted, err := strconv.Unquote(text)
			if err != nil {
				return ParsedCommand{}, false, fmt.Errorf("line %d: invalid quoted text: %w", lineNum, err)
			}
			text = unquoted
		}
		return ParsedCommand{Kind: "type", Raw: trimmed, Line: lineNum, Text: text}, true, nil

	case "key":
		k := strings.TrimSpace(rest)
		if k == "" || strings.ContainsAny(k, " \t") {
			return ParsedCommand{}, false, fmt.Errorf("line %d: key requires a single key name", lineNum)
		}
		return ParsedCommand{Kind: "key", Raw: trimmed, Line: lineNum, Key: k}, true, nil

	case "hotkey":
		spec := strings.TrimSpace(rest)
		if spec == "" {
			return ParsedCommand{}, false, fmt.Errorf("line %d: hotkey requires keys", lineNum)
		}
		parts := strings.Split(spec, "+")
		var keys []string
		for _, part := range parts {
			part = strings.TrimSpace(part)
			if part == "" {
				return ParsedCommand{}, false, fmt.Errorf("line %d: empty key in hotkey %q", lineNum, spec)
			}
			keys = append(keys, part)
		}
		return ParsedCommand{Kind: "hotkey", Raw: trimmed, Line: lineNum, Keys: keys}, true, nil

	case "wait":
		fields := strings.Fields(rest)
		if len(fields) != 1 {
			return ParsedCommand{}, false, fmt.Errorf("line %d: wait requires duration in ms", lineNum)
		}
		ms, err := strconv.Atoi(fields[0])
		if err != nil || ms < 0 {
			return ParsedCommand{}, false, fmt.Errorf("line %d: wait ms must be non-negative integer", lineNum)
		}
		return ParsedCommand{Kind: "wait", Raw: trimmed, Line: lineNum, WaitMS: ms}, true, nil

	case "wait_for", "wait_gone":
		text, ms, err := parseSemanticWaitArgs(rest, lineNum, verbLower)
		if err != nil {
			return ParsedCommand{}, false, err
		}
		return ParsedCommand{Kind: verbLower, Raw: trimmed, Line: lineNum, Text: text, WaitMS: ms}, true, nil

	default:
		return ParsedCommand{}, false, fmt.Errorf("line %d: unknown command %q", lineNum, verb)
	}
}

func parseSemanticWaitArgs(rest string, lineNum int, verb string) (string, int, error) {
	s := strings.TrimSpace(rest)
	if len(s) < 2 || s[0] != '"' {
		return "", 0, fmt.Errorf("line %d: %s requires quoted text argument", lineNum, verb)
	}
	end := -1
	escaped := false
	for i := 1; i < len(s); i++ {
		if escaped {
			escaped = false
			continue
		}
		if s[i] == '\\' {
			escaped = true
			continue
		}
		if s[i] == '"' {
			end = i
			break
		}
	}
	if end < 0 {
		return "", 0, fmt.Errorf("line %d: %s has unterminated quoted text", lineNum, verb)
	}
	text, err := strconv.Unquote(s[:end+1])
	if err != nil {
		return "", 0, fmt.Errorf("line %d: %s invalid quoted text: %w", lineNum, verb, err)
	}
	if strings.TrimSpace(text) == "" {
		return "", 0, fmt.Errorf("line %d: %s text must be non-empty", lineNum, verb)
	}
	maxMS := int(maxLineWait.Milliseconds())
	tail := strings.TrimSpace(s[end+1:])
	if tail == "" {
		return text, maxMS, nil
	}
	fields := strings.Fields(tail)
	if len(fields) != 1 {
		return "", 0, fmt.Errorf("line %d: %s takes at most one optional timeout in ms", lineNum, verb)
	}
	ms, err := strconv.Atoi(fields[0])
	if err != nil || ms < 0 {
		return "", 0, fmt.Errorf("line %d: %s timeout ms must be a non-negative integer", lineNum, verb)
	}
	if ms > maxMS {
		ms = maxMS
	}
	return text, ms, nil
}

func splitVerb(line string) (string, string) {
	idx := strings.IndexAny(line, " \t")
	if idx < 0 {
		return line, ""
	}
	return line[:idx], line[idx+1:]
}

func (p *LineParser) parsePoint(rawX, rawY string, lineNum int) (float64, float64, error) {
	x, err := strconv.ParseFloat(rawX, 64)
	if err != nil || math.IsNaN(x) || math.IsInf(x, 0) {
		return 0, 0, fmt.Errorf("line %d: invalid x coordinate %q", lineNum, rawX)
	}
	y, err := strconv.ParseFloat(rawY, 64)
	if err != nil || math.IsNaN(y) || math.IsInf(y, 0) {
		return 0, 0, fmt.Errorf("line %d: invalid y coordinate %q", lineNum, rawY)
	}
	switch p.cfg.CoordMode {
	case CoordModeNorm1000:
		if x < 0 || x > 1000 || y < 0 || y > 1000 {
			return 0, 0, fmt.Errorf("line %d: norm1000 coordinates (%g, %g) out of range [0, 1000]", lineNum, x, y)
		}
		if p.cfg.Width <= 0 || p.cfg.Height <= 0 {
			return 0, 0, fmt.Errorf("line %d: norm1000 requires positive viewport dimensions (got %dx%d)", lineNum, p.cfg.Width, p.cfg.Height)
		}
		return math.Round(x * float64(p.cfg.Width) / 1000.0), math.Round(y * float64(p.cfg.Height) / 1000.0), nil
	case CoordModePixels:
		if x < 0 || y < 0 {
			return 0, 0, fmt.Errorf("line %d: pixel coordinates (%g, %g) must be non-negative", lineNum, x, y)
		}
		if p.cfg.Width > 0 && x > float64(p.cfg.Width) {
			return 0, 0, fmt.Errorf("line %d: pixel x=%g exceeds viewport width %d", lineNum, x, p.cfg.Width)
		}
		if p.cfg.Height > 0 && y > float64(p.cfg.Height) {
			return 0, 0, fmt.Errorf("line %d: pixel y=%g exceeds viewport height %d", lineNum, y, p.cfg.Height)
		}
		return x, y, nil
	default:
		return 0, 0, fmt.Errorf("line %d: unsupported coord mode %q", lineNum, p.cfg.CoordMode)
	}
}
