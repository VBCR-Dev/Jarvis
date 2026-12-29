// Package instant implements local zero-model command parsing, browser shortcut
// guarding, session scroll repeat state, and bounded settle-wait control
// resolution modeled on Freefall's instant grammar and named_press modules.
package instant

import (
	"runtime"
	"strconv"
	"strings"

	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

// CommandKind identifies the category of an instant command.
type CommandKind string

const (
	KindOpen       CommandKind = "open"
	KindScroll     CommandKind = "scroll"
	KindKeyChord   CommandKind = "key_chord"
	KindClickPoint CommandKind = "click_point"
	KindTypeText   CommandKind = "type_text"
	KindRepeat     CommandKind = "repeat"
	KindNamedPress CommandKind = "named_press"
)

// RepeatKind identifies a scroll repeat phrase.
type RepeatKind string

const (
	RepeatAgain       RepeatKind = "again"
	RepeatLittleMore  RepeatKind = "a_little_more"
	RepeatAnotherPage RepeatKind = "another_page"
)

const (
	defaultScrollUnits int32 = 5
	littleScrollUnits  int32 = 2
	lotScrollUnits     int32 = 10
	DefaultPageScroll  int32 = 12
	maxScrollUnits     int32 = 20
)

// Command is a parsed local instant desktop command.
type Command struct {
	Kind         CommandKind
	Raw          string
	App          string
	ScrollDX     int32
	ScrollDY     int32
	Modifiers    []string
	Key          string
	ShortcutName string
	BrowserOnly  bool
	X            float64
	Y            float64
	Text         string
	Repeat       RepeatKind
	TargetName   string
	TargetRole   string
	UseClick     bool
}

// Parse parses a user command phrase into an instant Command for the target OS
// ("darwin", "linux", "windows"; empty defaults to runtime.GOOS).
// Returns ok=false when the phrase is not a recognized instant command and
// should fall back to the LLM planner.
func Parse(raw string, goos string) (Command, bool) {
	if goos == "" {
		goos = runtime.GOOS
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return Command{}, false
	}
	cleaned := strings.TrimSpace(strings.TrimRight(trimmed, ".!?"))
	if cleaned == "" {
		return Command{}, false
	}
	lower := strings.ToLower(collapseSpaces(cleaned))
	primaryMod := "ctrl"
	if goos == "darwin" {
		primaryMod = "meta"
	}

	// 1. Repeat commands.
	switch lower {
	case "again", "repeat", "more", "scroll again":
		return Command{Kind: KindRepeat, Raw: trimmed, Repeat: RepeatAgain}, true
	case "a little more", "little more", "a bit more", "bit more":
		return Command{Kind: KindRepeat, Raw: trimmed, Repeat: RepeatLittleMore}, true
	case "another page", "one more page", "next page again":
		return Command{Kind: KindRepeat, Raw: trimmed, Repeat: RepeatAnotherPage}, true
	}

	// 2. Tab, zoom, undo/redo, and browser shortcuts.
	switch lower {
	case "next tab", "switch to next tab":
		return Command{
			Kind:         KindKeyChord,
			Raw:          trimmed,
			Modifiers:    []string{"ctrl"},
			Key:          "tab",
			ShortcutName: "next_tab",
		}, true
	case "previous tab", "prev tab", "switch to previous tab":
		return Command{
			Kind:         KindKeyChord,
			Raw:          trimmed,
			Modifiers:    []string{"ctrl", "shift"},
			Key:          "tab",
			ShortcutName: "previous_tab",
		}, true
	case "close tab":
		return Command{
			Kind:         KindKeyChord,
			Raw:          trimmed,
			Modifiers:    []string{primaryMod},
			Key:          "w",
			ShortcutName: "close_tab",
		}, true
	case "new tab", "open new tab":
		return Command{
			Kind:         KindKeyChord,
			Raw:          trimmed,
			Modifiers:    []string{primaryMod},
			Key:          "t",
			ShortcutName: "new_tab",
			BrowserOnly:  true,
		}, true
	case "zoom in":
		return Command{
			Kind:         KindKeyChord,
			Raw:          trimmed,
			Modifiers:    []string{primaryMod},
			Key:          "=",
			ShortcutName: "zoom_in",
		}, true
	case "zoom out":
		return Command{
			Kind:         KindKeyChord,
			Raw:          trimmed,
			Modifiers:    []string{primaryMod},
			Key:          "-",
			ShortcutName: "zoom_out",
		}, true
	case "reset zoom", "actual size":
		return Command{
			Kind:         KindKeyChord,
			Raw:          trimmed,
			Modifiers:    []string{primaryMod},
			Key:          "0",
			ShortcutName: "reset_zoom",
		}, true
	case "undo":
		return Command{
			Kind:         KindKeyChord,
			Raw:          trimmed,
			Modifiers:    []string{primaryMod},
			Key:          "z",
			ShortcutName: "undo",
		}, true
	case "redo":
		mods := []string{primaryMod, "shift"}
		key := "z"
		if goos == "windows" {
			mods = []string{"ctrl"}
			key = "y"
		}
		return Command{
			Kind:         KindKeyChord,
			Raw:          trimmed,
			Modifiers:    mods,
			Key:          key,
			ShortcutName: "redo",
		}, true
	case "find", "find in page", "search page":
		return Command{
			Kind:         KindKeyChord,
			Raw:          trimmed,
			Modifiers:    []string{primaryMod},
			Key:          "f",
			ShortcutName: "find",
			BrowserOnly:  true,
		}, true
	case "back", "go back":
		mods := []string{"alt"}
		key := "left"
		if goos == "darwin" {
			mods = []string{"meta"}
			key = "["
		}
		return Command{
			Kind:         KindKeyChord,
			Raw:          trimmed,
			Modifiers:    mods,
			Key:          key,
			ShortcutName: "back",
			BrowserOnly:  true,
		}, true
	case "forward", "go forward":
		mods := []string{"alt"}
		key := "right"
		if goos == "darwin" {
			mods = []string{"meta"}
			key = "]"
		}
		return Command{
			Kind:         KindKeyChord,
			Raw:          trimmed,
			Modifiers:    mods,
			Key:          key,
			ShortcutName: "forward",
			BrowserOnly:  true,
		}, true
	case "reload", "refresh", "reload page", "refresh page":
		return Command{
			Kind:         KindKeyChord,
			Raw:          trimmed,
			Modifiers:    []string{primaryMod},
			Key:          "r",
			ShortcutName: "reload",
			BrowserOnly:  true,
		}, true
	}

	// 3. Page navigation.
	switch lower {
	case "page down", "pagedown", "next page":
		return Command{Kind: KindScroll, Raw: trimmed, ScrollDY: -DefaultPageScroll}, true
	case "page up", "pageup", "previous page", "prev page":
		return Command{Kind: KindScroll, Raw: trimmed, ScrollDY: DefaultPageScroll}, true
	}

	// 4. Scroll commands: "scroll <dir> [amount | a little | a lot]".
	if strings.HasPrefix(lower, "scroll ") {
		if cmd, ok := parseScroll(trimmed, strings.TrimSpace(lower[len("scroll "):])); ok {
			return cmd, true
		}
	}

	// 5. Open application: "open <app>".
	if strings.HasPrefix(lower, "open ") && len(cleaned) > len("open ") {
		appName := unquote(strings.TrimSpace(cleaned[len("open "):]))
		if appName != "" && !strings.ContainsAny(appName, "\n\r") {
			return Command{Kind: KindOpen, Raw: trimmed, App: appName}, true
		}
	}

	// 6. Type text: "type <text>" or "type_text <text>".
	if strings.HasPrefix(lower, "type ") && len(trimmed) > len("type ") {
		text := unquote(strings.TrimSpace(trimmed[len("type "):]))
		if text != "" {
			return Command{Kind: KindTypeText, Raw: trimmed, Text: text}, true
		}
	}
	if strings.HasPrefix(lower, "type_text ") && len(trimmed) > len("type_text ") {
		text := unquote(strings.TrimSpace(trimmed[len("type_text "):]))
		if text != "" {
			return Command{Kind: KindTypeText, Raw: trimmed, Text: text}, true
		}
	}

	// 7. Explicit key chord or named press: "press ...", "hit ...", "key ...".
	for _, prefix := range []string{"press ", "hit ", "key "} {
		if strings.HasPrefix(lower, prefix) && len(cleaned) > len(prefix) {
			arg := strings.TrimSpace(cleaned[len(prefix):])
			if arg == "" {
				return Command{}, false
			}
			// Quoted arguments are always named controls (e.g. press "Return").
			quoted := isQuoted(arg)
			if !quoted {
				if mods, key, ok := parseChordArg(arg, prefix == "key "); ok {
					return Command{
						Kind:      KindKeyChord,
						Raw:       trimmed,
						Modifiers: mods,
						Key:       key,
					}, true
				}
			}
			if prefix == "press " {
				name, role := splitNameAndRole(arg)
				if name != "" {
					return Command{
						Kind:       KindNamedPress,
						Raw:        trimmed,
						TargetName: name,
						TargetRole: role,
						UseClick:   false,
					}, true
				}
			}
			return Command{}, false
		}
	}

	// 8. Click: coordinate click "click <x> <y>" or named control "click [the] <name> [role]".
	if strings.HasPrefix(lower, "click ") && len(cleaned) > len("click ") {
		arg := strings.TrimSpace(cleaned[len("click "):])
		if x, y, ok := parseCoordinates(arg); ok {
			return Command{Kind: KindClickPoint, Raw: trimmed, X: x, Y: y}, true
		}
		name, role := splitNameAndRole(arg)
		if name != "" {
			return Command{
				Kind:       KindNamedPress,
				Raw:        trimmed,
				TargetName: name,
				TargetRole: role,
				UseClick:   true,
			}, true
		}
	}

	return Command{}, false
}

// NormalizeChord parses a chord string like "cmd+f", "ctrl+shift+t", or "esc"
// into canonical modifier and key tokens accepted by Manvi's key_chord action.
func NormalizeChord(spec string) ([]string, string, bool) {
	spec = strings.TrimSpace(strings.ToLower(spec))
	if spec == "" {
		return nil, "", false
	}
	parts := splitChordParts(spec)
	if len(parts) == 0 {
		return nil, "", false
	}
	if len(parts) == 1 {
		key, ok := normalizeKeyToken(parts[0])
		if !ok {
			return nil, "", false
		}
		if err := workflow.ValidateKeyChord(nil, key); err != nil {
			return nil, "", false
		}
		return nil, key, true
	}
	mods := make([]string, 0, len(parts)-1)
	seen := make(map[string]bool, len(parts)-1)
	for _, p := range parts[:len(parts)-1] {
		m, ok := normalizeModifierToken(p)
		if !ok || seen[m] {
			return nil, "", false
		}
		seen[m] = true
		mods = append(mods, m)
	}
	key, ok := normalizeKeyToken(parts[len(parts)-1])
	if !ok {
		return nil, "", false
	}
	if err := workflow.ValidateKeyChord(mods, key); err != nil {
		return nil, "", false
	}
	return mods, key, true
}

// parseChordArg distinguishes explicit key chords from named controls in
// "press <arg>". A chord with "+" (like "cmd+f") or a standalone non-alphabetic
// special key (like "escape", "enter", "tab", "f5") parses as a chord.
func parseChordArg(arg string, allowSingleChar bool) ([]string, string, bool) {
	lower := strings.TrimSpace(strings.ToLower(arg))
	if strings.Contains(lower, "+") {
		return NormalizeChord(lower)
	}
	if allowSingleChar {
		return NormalizeChord(lower)
	}
	// Without "+", only accept unambiguous special keys so "press a" or
	// "press Continue" resolves as a named control rather than a stray key.
	key, ok := normalizeSpecialKeyToken(lower)
	if !ok {
		return nil, "", false
	}
	return nil, key, true
}

func splitChordParts(spec string) []string {
	// Handle trailing "+" key such as "cmd++".
	if strings.HasSuffix(spec, "++") {
		prefix := strings.TrimSuffix(spec, "++")
		parts := strings.Split(prefix, "+")
		parts = append(parts, "+")
		return parts
	}
	raw := strings.Split(spec, "+")
	out := make([]string, 0, len(raw))
	for _, p := range raw {
		p = strings.TrimSpace(p)
		if p == "" {
			return nil
		}
		out = append(out, p)
	}
	return out
}

func normalizeModifierToken(tok string) (string, bool) {
	switch tok {
	case "ctrl", "control", "ctl":
		return "ctrl", true
	case "alt", "opt", "option":
		return "alt", true
	case "shift":
		return "shift", true
	case "meta", "cmd", "command", "super", "win", "windows":
		return "meta", true
	default:
		return "", false
	}
}

func normalizeSpecialKeyToken(tok string) (string, bool) {
	switch tok {
	case "enter", "return", "ret":
		return "enter", true
	case "tab":
		return "tab", true
	case "escape", "esc":
		return "escape", true
	case "space", "spacebar":
		return "space", true
	case "backspace", "bs":
		return "backspace", true
	case "delete", "del":
		return "delete", true
	case "up", "uparrow":
		return "up", true
	case "down", "downarrow":
		return "down", true
	case "left", "leftarrow":
		return "left", true
	case "right", "rightarrow":
		return "right", true
	case "home":
		return "home", true
	case "end":
		return "end", true
	case "page_up", "pageup", "pgup":
		return "page_up", true
	case "page_down", "pagedown", "pgdn":
		return "page_down", true
	case "f1", "f2", "f3", "f4", "f5", "f6", "f7", "f8", "f9", "f10", "f11", "f12":
		return tok, true
	default:
		return "", false
	}
}

func normalizeKeyToken(tok string) (string, bool) {
	if special, ok := normalizeSpecialKeyToken(tok); ok {
		return special, true
	}
	switch tok {
	case "plus":
		return "+", true
	case "minus":
		return "-", true
	case "equal", "equals":
		return "=", true
	}
	if workflow.IsValidKeyToken(tok) {
		return tok, true
	}
	return "", false
}

func parseScroll(raw, rest string) (Command, bool) {
	fields := strings.Fields(rest)
	if len(fields) == 0 {
		return Command{}, false
	}
	dir := fields[0]
	amount := defaultScrollUnits
	tail := strings.Join(fields[1:], " ")
	switch tail {
	case "":
	case "a little", "little", "a bit", "bit":
		amount = littleScrollUnits
	case "a lot", "lot", "far":
		amount = lotScrollUnits
	case "a page", "page", "one page":
		amount = DefaultPageScroll
	default:
		numStr := strings.TrimPrefix(tail, "by ")
		n, err := strconv.Atoi(strings.TrimSpace(numStr))
		if err != nil || n <= 0 {
			return Command{}, false
		}
		if int32(n) > maxScrollUnits {
			n = int(maxScrollUnits)
		}
		amount = int32(n)
	}
	switch dir {
	case "down":
		return Command{Kind: KindScroll, Raw: raw, ScrollDY: -amount}, true
	case "up":
		return Command{Kind: KindScroll, Raw: raw, ScrollDY: amount}, true
	case "left":
		return Command{Kind: KindScroll, Raw: raw, ScrollDX: -amount}, true
	case "right":
		return Command{Kind: KindScroll, Raw: raw, ScrollDX: amount}, true
	default:
		return Command{}, false
	}
}

func parseCoordinates(arg string) (float64, float64, bool) {
	normalized := strings.ReplaceAll(arg, ",", " ")
	fields := strings.Fields(normalized)
	if len(fields) != 2 {
		return 0, 0, false
	}
	x, err1 := strconv.ParseFloat(fields[0], 64)
	y, err2 := strconv.ParseFloat(fields[1], 64)
	if err1 != nil || err2 != nil {
		return 0, 0, false
	}
	return x, y, true
}

func splitNameAndRole(arg string) (name string, role string) {
	s := strings.TrimSpace(arg)
	if s == "" {
		return "", ""
	}
	if isQuoted(s) {
		return unquote(s), ""
	}
	// Strip leading article "the ".
	if len(s) > 4 && strings.EqualFold(s[:4], "the ") {
		s = strings.TrimSpace(s[4:])
	}
	if isQuoted(s) {
		return unquote(s), ""
	}
	// Check for trailing two-word role alias (e.g. "menu item", "check box", "text field").
	words := strings.Fields(s)
	if len(words) >= 3 {
		twoWord := strings.ToLower(words[len(words)-2] + " " + words[len(words)-1])
		if canon, ok := CanonicalRoleWord(twoWord); ok {
			return unquote(strings.TrimSpace(strings.Join(words[:len(words)-2], " "))), canon
		}
	}
	// Check for trailing single-word role alias (e.g. "Search button", "Settings tab").
	if len(words) >= 2 {
		last := strings.ToLower(words[len(words)-1])
		if canon, ok := CanonicalRoleWord(last); ok {
			return unquote(strings.TrimSpace(strings.Join(words[:len(words)-1], " "))), canon
		}
	}
	return unquote(s), ""
}

func isQuoted(s string) bool {
	if len(s) < 2 {
		return false
	}
	return (s[0] == '"' && s[len(s)-1] == '"') || (s[0] == '\'' && s[len(s)-1] == '\'')
}

func unquote(s string) string {
	s = strings.TrimSpace(s)
	if isQuoted(s) {
		return strings.TrimSpace(s[1 : len(s)-1])
	}
	return s
}

func collapseSpaces(s string) string {
	return strings.Join(strings.Fields(s), " ")
}
