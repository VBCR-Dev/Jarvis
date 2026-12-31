package instant

import (
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/computer"
)

func TestParseAllInstantCategories(t *testing.T) {
	t.Run("macOS platform shortcuts", func(t *testing.T) {
		cases := []struct {
			input       string
			kind        CommandKind
			mods        []string
			key         string
			browserOnly bool
		}{
			{"next tab", KindKeyChord, []string{"ctrl"}, "tab", false},
			{"previous tab", KindKeyChord, []string{"ctrl", "shift"}, "tab", false},
			{"zoom in", KindKeyChord, []string{"meta"}, "=", false},
			{"zoom out", KindKeyChord, []string{"meta"}, "-", false},
			{"undo", KindKeyChord, []string{"meta"}, "z", false},
			{"redo", KindKeyChord, []string{"meta", "shift"}, "z", false},
			{"find", KindKeyChord, []string{"meta"}, "f", true},
			{"back", KindKeyChord, []string{"meta"}, "[", true},
			{"forward", KindKeyChord, []string{"meta"}, "]", true},
			{"reload", KindKeyChord, []string{"meta"}, "r", true},
			{"new tab", KindKeyChord, []string{"meta"}, "t", true},
			{"press cmd+f", KindKeyChord, []string{"meta"}, "f", false},
			{"press ctrl+shift+t", KindKeyChord, []string{"ctrl", "shift"}, "t", false},
			{"press escape", KindKeyChord, nil, "escape", false},
		}
		for _, tc := range cases {
			cmd, ok := Parse(tc.input, "darwin")
			if !ok {
				t.Fatalf("Parse(%q) returned ok=false", tc.input)
			}
			if cmd.Kind != tc.kind || cmd.Key != tc.key || !slices.Equal(cmd.Modifiers, tc.mods) || cmd.BrowserOnly != tc.browserOnly {
				t.Fatalf("Parse(%q) = %+v, want kind=%s mods=%v key=%q browserOnly=%v", tc.input, cmd, tc.kind, tc.mods, tc.key, tc.browserOnly)
			}
		}
	})

	t.Run("Linux platform shortcuts", func(t *testing.T) {
		cases := []struct {
			input string
			mods  []string
			key   string
		}{
			{"zoom in", []string{"ctrl"}, "="},
			{"zoom out", []string{"ctrl"}, "-"},
			{"undo", []string{"ctrl"}, "z"},
			{"find", []string{"ctrl"}, "f"},
			{"back", []string{"alt"}, "left"},
			{"forward", []string{"alt"}, "right"},
			{"reload", []string{"ctrl"}, "r"},
			{"new tab", []string{"ctrl"}, "t"},
		}
		for _, tc := range cases {
			cmd, ok := Parse(tc.input, "linux")
			if !ok || cmd.Kind != KindKeyChord || cmd.Key != tc.key || !slices.Equal(cmd.Modifiers, tc.mods) {
				t.Fatalf("Parse(%q, linux) = %+v (ok=%v)", tc.input, cmd, ok)
			}
		}
	})

	t.Run("open scroll page click type repeat named", func(t *testing.T) {
		cmd, ok := Parse("open Safari", "darwin")
		if !ok || cmd.Kind != KindOpen || cmd.App != "Safari" {
			t.Fatalf("open: %+v", cmd)
		}
		cmd, ok = Parse("scroll down 8", "linux")
		if !ok || cmd.Kind != KindScroll || cmd.ScrollY != 8 {
			t.Fatalf("scroll down 8: %+v", cmd)
		}
		cmd, ok = Parse("scroll up a little", "linux")
		if !ok || cmd.Kind != KindScroll || cmd.ScrollY != -littleScrollUnits {
			t.Fatalf("scroll up a little: %+v", cmd)
		}
		cmd, ok = Parse("page down", "linux")
		if !ok || cmd.Kind != KindScroll || cmd.ScrollY != DefaultPageScroll {
			t.Fatalf("page down: %+v", cmd)
		}
		cmd, ok = Parse("click 120 340", "linux")
		if !ok || cmd.Kind != KindClickPoint || cmd.X != 120 || cmd.Y != 340 {
			t.Fatalf("click point: %+v", cmd)
		}
		cmd, ok = Parse(`type "hello world"`, "linux")
		if !ok || cmd.Kind != KindTypeText || cmd.Text != "hello world" {
			t.Fatalf("type: %+v", cmd)
		}
		for phrase, want := range map[string]RepeatKind{
			"again":         RepeatAgain,
			"a little more": RepeatLittleMore,
			"another page":  RepeatAnotherPage,
		} {
			cmd, ok = Parse(phrase, "linux")
			if !ok || cmd.Kind != KindRepeat || cmd.Repeat != want {
				t.Fatalf("repeat %q: %+v", phrase, cmd)
			}
		}
		cmd, ok = Parse("press Continue", "linux")
		if !ok || cmd.Kind != KindNamedPress || cmd.TargetName != "Continue" || cmd.TargetRole != "" || cmd.UseClick {
			t.Fatalf("press Continue: %+v", cmd)
		}
		cmd, ok = Parse("click the Search button", "linux")
		if !ok || cmd.Kind != KindNamedPress || cmd.TargetName != "Search" || cmd.TargetRole != "button" || !cmd.UseClick {
			t.Fatalf("click the Search button: %+v", cmd)
		}
		cmd, ok = Parse("press the Settings tab", "linux")
		if !ok || cmd.Kind != KindNamedPress || cmd.TargetName != "Settings" || cmd.TargetRole != "tab" {
			t.Fatalf("press the Settings tab: %+v", cmd)
		}
		cmd, ok = Parse("click the Remember me check box", "linux")
		if !ok || cmd.Kind != KindNamedPress || cmd.TargetName != "Remember me" || cmd.TargetRole != "checkbox" {
			t.Fatalf("click checkbox: %+v", cmd)
		}
		cmd, ok = Parse(`press "Return"`, "linux")
		if !ok || cmd.Kind != KindNamedPress || cmd.TargetName != "Return" {
			t.Fatalf("quoted Return must be named press, got %+v", cmd)
		}
	})

	t.Run("complex planner tasks do not match instant grammar", func(t *testing.T) {
		for _, task := range []string{
			"Look up member M-1001 and extract the USD balance",
			"Create a new subaccount named Reserve",
			"",
			"   ",
		} {
			if cmd, ok := Parse(task, "linux"); ok {
				t.Fatalf("Parse(%q) unexpectedly matched %+v", task, cmd)
			}
		}
	})
}

func TestParseNamesInputsAndControls(t *testing.T) {
	for phrase, want := range map[string]Command{
		"type member_id into Member ID":   {Kind: KindFill, TargetName: "Member ID", Parameter: "member_id"},
		`Fill "Member ID" With member_id`: {Kind: KindFill, TargetName: "Member ID", Parameter: "member_id"},
		"set Member ID to member_id":      {Kind: KindFill, TargetName: "Member ID", Parameter: "member_id"},
		"scroll up 4 in the Members row":  {Kind: KindScroll, ScrollY: -4, TargetName: "Members", TargetRole: "row"},
		"scroll down a page on Results":   {Kind: KindScroll, ScrollY: DefaultPageScroll, TargetName: "Results"},
		"tap Search":                      {Kind: KindNamedPress, TargetName: "Search", UseClick: true},
		"hit the Search button":           {Kind: KindNamedPress, TargetName: "Search", TargetRole: "button"},
	} {
		got, ok := Parse(phrase, "linux")
		got.Raw = ""
		if !ok || !reflect.DeepEqual(got, want) {
			t.Errorf("Parse(%q) = %+v, %v", phrase, got, ok)
		}
	}
	// The broker scrolls neither sideways nor further than twenty steps.
	for _, phrase := range []string{"scroll left", "scroll right 3", "scroll down 21", "scroll down 0", "scroll up -4", "scroll down 4294967297", "scroll down in", "fill X", "set to y"} {
		if got, ok := Parse(phrase, "linux"); ok {
			t.Errorf("Parse(%q) = %+v", phrase, got)
		}
	}
}

func TestBrowserShortcutGuard(t *testing.T) {
	for _, tc := range []struct {
		application, identity, title string
		want                         bool
	}{
		{"jarvis-bank", "/usr/bin/jarvis-bank", "Jarvis Bank — North Cooperative", false},
		// A window can call itself anything, and a directory proves nothing.
		{"jarvis-bank", "/home/arc/jarvis-bank", "Google Chrome", false},
		{"google-chrome", "", "Docs", true},
		{"docs", "/Applications/Google Chrome.app/Contents/MacOS/Google Chrome", "Docs", true},
		{"docs", `C:\Program Files\Mozilla Firefox\firefox.exe`, "Docs", true},
		{"", "com.apple.Safari", "Example", true},
	} {
		if got := AllowsBrowserShortcuts(computer.Surface{Title: tc.title, ProcessIdentity: tc.identity}, tc.application); got != tc.want {
			t.Errorf("%+v: %v", tc, got)
		}
	}
}

func TestRepeatState15SecondWindow(t *testing.T) {
	var state RepeatState
	t0 := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	if _, _, ok := state.Resolve("w", RepeatAgain, t0); ok {
		t.Fatal("empty state should not resolve")
	}
	state.Record("w", "Results", 6, t0)
	for _, tc := range []struct {
		scope string
		kind  RepeatKind
		after time.Duration
		want  int32
	}{
		{"w", RepeatAgain, 5 * time.Second, 6},
		{"w", RepeatLittleMore, 10 * time.Second, 3},
		{"w", RepeatAnotherPage, 15 * time.Second, DefaultPageScroll},
		{"w", RepeatAgain, 15*time.Second + time.Millisecond, 0},
		{"w", RepeatAgain, -time.Second, 0},
		{"another window", RepeatAgain, time.Second, 0},
	} {
		control, y, ok := state.Resolve(tc.scope, tc.kind, t0.Add(tc.after))
		if y != tc.want || ok != (tc.want != 0) || (ok && control != "Results") {
			t.Errorf("%+v: %q %d %v", tc, control, y, ok)
		}
	}
}
