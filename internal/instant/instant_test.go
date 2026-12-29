package instant

import (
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
		if !ok || cmd.Kind != KindScroll || cmd.ScrollDY != -8 {
			t.Fatalf("scroll down 8: %+v", cmd)
		}
		cmd, ok = Parse("scroll up a little", "linux")
		if !ok || cmd.Kind != KindScroll || cmd.ScrollDY != littleScrollUnits {
			t.Fatalf("scroll up a little: %+v", cmd)
		}
		cmd, ok = Parse("page down", "linux")
		if !ok || cmd.Kind != KindScroll || cmd.ScrollDY != -DefaultPageScroll {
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

func TestBrowserShortcutGuard(t *testing.T) {
	bankWin := computer.Window{Title: "Jarvis Bank — North Cooperative", ProcessIdentity: "/usr/bin/jarvis-bank"}
	if AllowsBrowserShortcuts(bankWin, "jarvis-bank", nil) {
		t.Fatal("jarvis-bank must not allow browser-only shortcuts")
	}
	if !AllowsBrowserShortcuts(bankWin, "jarvis-bank", []string{"jarvis-bank"}) {
		t.Fatal("explicitly policy-approved application should allow browser shortcuts")
	}
	chromeWin := computer.Window{Title: "Docs — Google Chrome", ProcessIdentity: "/Applications/Google Chrome.app/Contents/MacOS/Google Chrome"}
	if !AllowsBrowserShortcuts(chromeWin, "google-chrome", nil) {
		t.Fatal("Chrome window must allow browser shortcuts")
	}
	safariWin := computer.Window{Title: "Example", ProcessIdentity: "com.apple.Safari"}
	if !AllowsBrowserShortcuts(safariWin, "", nil) {
		t.Fatal("Safari window must allow browser shortcuts")
	}
}

func TestRepeatState15SecondWindow(t *testing.T) {
	var state RepeatState
	t0 := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)

	if _, _, ok := state.Resolve(RepeatAgain, t0); ok {
		t.Fatal("empty state should not resolve")
	}

	state.RecordScroll(0, -6, t0)

	dx, dy, ok := state.Resolve(RepeatAgain, t0.Add(5*time.Second))
	if !ok || dx != 0 || dy != -6 {
		t.Fatalf("again = (%d,%d,%v), want (0,-6,true)", dx, dy, ok)
	}
	dx, dy, ok = state.Resolve(RepeatLittleMore, t0.Add(10*time.Second))
	if !ok || dx != 0 || dy != -3 {
		t.Fatalf("a little more = (%d,%d,%v), want (0,-3,true)", dx, dy, ok)
	}
	dx, dy, ok = state.Resolve(RepeatAnotherPage, t0.Add(15*time.Second))
	if !ok || dx != 0 || dy != -DefaultPageScroll {
		t.Fatalf("another page at boundary = (%d,%d,%v), want (0,%d,true)", dx, dy, ok, -DefaultPageScroll)
	}
	// Expired after 15 seconds.
	if _, _, ok := state.Resolve(RepeatAgain, t0.Add(15*time.Second+time.Millisecond)); ok {
		t.Fatal("repeat state must expire after 15 seconds")
	}
}
