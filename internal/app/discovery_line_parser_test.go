package app

import (
	"errors"
	"strings"
	"testing"
)

func TestLineParserChunkBoundariesAndThinkStripping(t *testing.T) {
	input := strings.Join([]string{
		"<think>First I should inspect the screen.",
		"Then click the search button.</think>",
		"```commands",
		"# comment line should be ignored",
		"// another comment",
		"click 120 340",
		"type \"hello world\"",
		"hotkey Ctrl+K",
		"```",
		"<THINK>second thought</THINK>key Enter",
		"done finished lookup",
	}, "\n")

	// Feed 1 byte at a time to stress every possible tag, fence, and line split.
	p := NewLineParser(LineParserConfig{CoordMode: CoordModePixels, Width: 1000, Height: 800})
	var got []ParsedCommand
	for i := 0; i < len(input); i++ {
		cmds, err := p.Feed(input[i : i+1])
		if err != nil {
			t.Fatalf("Feed byte %d (%q): %v", i, input[i:i+1], err)
		}
		got = append(got, cmds...)
	}
	trailing, err := p.Flush()
	if err != nil {
		t.Fatalf("Flush: %v", err)
	}
	got = append(got, trailing...)

	if len(got) != 5 {
		t.Fatalf("got %d commands (%+v), want 5", len(got), got)
	}
	if got[0].Kind != "click" || got[0].X != 120 || got[0].Y != 340 {
		t.Fatalf("cmd[0] = %+v, want click 120 340", got[0])
	}
	if got[1].Kind != "type" || got[1].Text != "hello world" {
		t.Fatalf("cmd[1] = %+v, want type hello world", got[1])
	}
	if got[2].Kind != "hotkey" || len(got[2].Keys) != 2 || got[2].Keys[0] != "Ctrl" || got[2].Keys[1] != "K" {
		t.Fatalf("cmd[2] = %+v, want hotkey Ctrl+K", got[2])
	}
	if got[3].Kind != "key" || got[3].Key != "Enter" {
		t.Fatalf("cmd[3] = %+v, want key Enter", got[3])
	}
	if got[4].Kind != "done" || got[4].Text != "finished lookup" {
		t.Fatalf("cmd[4] = %+v, want done finished lookup", got[4])
	}
}

func TestLineParserEmitsCommandBeforeEOF(t *testing.T) {
	p := NewLineParser(LineParserConfig{CoordMode: CoordModePixels, Width: 1280, Height: 720})
	cmds, err := p.Feed("observe\nclick 10 ")
	if err != nil {
		t.Fatalf("Feed 1: %v", err)
	}
	if len(cmds) != 1 || cmds[0].Kind != "observe" {
		t.Fatalf("expected immediate observe before EOF, got %+v", cmds)
	}
	cmds, err = p.Feed("20\r\n")
	if err != nil {
		t.Fatalf("Feed 2: %v", err)
	}
	if len(cmds) != 1 || cmds[0].Kind != "click" || cmds[0].X != 10 || cmds[0].Y != 20 {
		t.Fatalf("expected click 10 20 on CRLF, got %+v", cmds)
	}
	trailing, err := p.Flush()
	if err != nil || len(trailing) != 0 {
		t.Fatalf("Flush = %+v, %v", trailing, err)
	}
}

func TestLineParserRejectsUnclosedThinkBlock(t *testing.T) {
	p := NewLineParser(LineParserConfig{CoordMode: CoordModePixels, Width: 1000, Height: 800})
	if cmds, err := p.Feed("<think>still reasoning\nclick 10 20\n"); err != nil || len(cmds) != 0 {
		t.Fatalf("inside think block should emit nothing: cmds=%+v err=%v", cmds, err)
	}
	if _, err := p.Flush(); !errors.Is(err, ErrUnclosedThinkBlock) {
		t.Fatalf("Flush err = %v, want ErrUnclosedThinkBlock", err)
	}
}

func TestLineParserNorm1000CoordinateScalingAndValidation(t *testing.T) {
	p := NewLineParser(LineParserConfig{CoordMode: CoordModeNorm1000, Width: 1920, Height: 1080})
	cmds, err := p.Feed("click 500 250\ndrag 0 0 1000 1000\nscroll 500 500 -120\n")
	if err != nil {
		t.Fatalf("Feed: %v", err)
	}
	if len(cmds) != 3 {
		t.Fatalf("got %d cmds, want 3", len(cmds))
	}
	if cmds[0].X != 960 || cmds[0].Y != 270 {
		t.Fatalf("norm1000 click = (%.0f, %.0f), want (960, 270)", cmds[0].X, cmds[0].Y)
	}
	if cmds[1].X != 0 || cmds[1].Y != 0 || cmds[1].X2 != 1920 || cmds[1].Y2 != 1080 {
		t.Fatalf("norm1000 drag = %+v", cmds[1])
	}
	if cmds[2].X != 960 || cmds[2].Y != 540 || cmds[2].DeltaY != -120 {
		t.Fatalf("norm1000 scroll = %+v", cmds[2])
	}

	// Out-of-range norm1000 (> 1000 or < 0) must be rejected.
	if _, err := p.Feed("click 1001 500\n"); err == nil {
		t.Fatal("expected out-of-range norm1000 x=1001 to fail")
	}
	if _, err := p.Feed("click -1 500\n"); err == nil {
		t.Fatal("expected negative norm1000 x=-1 to fail")
	}

	// Pixel bounds validation.
	px := NewLineParser(LineParserConfig{CoordMode: CoordModePixels, Width: 800, Height: 600})
	if _, err := px.Feed("click 801 100\n"); err == nil {
		t.Fatal("expected out-of-bounds pixel x=801 to fail")
	}
	if _, err := px.Feed("click -5 100\n"); err == nil {
		t.Fatal("expected negative pixel x=-5 to fail")
	}
}

func TestLineParserJarvisTypedStepAndPublishCommands(t *testing.T) {
	p := NewLineParser(LineParserConfig{CoordMode: CoordModePixels, Width: 1000, Height: 800})
	lines := strings.Join([]string{
		`step {"kind":"set_value","name":"Member ID","parameter":"member_id","rationale":"Labeled member field","stability":"semantic"}`,
		`publish {"id":"bank.balance","revision":"1","description":"Balance lookup","outputs":[{"name":"balance","type":"money","currency":"USD","description":"Balance"}],"outcomes":[{"id":"success","kind":"success","description":"OK","outputs":["balance"]}]}`,
	}, "\n") + "\n"
	cmds, err := p.Feed(lines)
	if err != nil {
		t.Fatalf("Feed: %v", err)
	}
	if len(cmds) != 2 {
		t.Fatalf("got %d cmds, want 2", len(cmds))
	}
	if cmds[0].Kind != "step" || cmds[0].Step == nil || cmds[0].Step.Parameter != "member_id" {
		t.Fatalf("step cmd = %+v", cmds[0])
	}
	if cmds[1].Kind != "publish" || cmds[1].Publish == nil || cmds[1].Publish.ID != "bank.balance" {
		t.Fatalf("publish cmd = %+v", cmds[1])
	}
}

func TestLineParserSemanticWaitForAndWaitGone(t *testing.T) {
	p := NewLineParser(LineParserConfig{CoordMode: CoordModePixels, Width: 1000, Height: 800})
	input := strings.Join([]string{
		`wait_for "Transfer Complete"`,
		`wait_for "Balance" 1500`,
		`wait_gone "Loading..." 99999`,
	}, "\n") + "\n"
	cmds, err := p.Feed(input)
	if err != nil {
		t.Fatalf("Feed: %v", err)
	}
	if len(cmds) != 3 {
		t.Fatalf("got %d cmds, want 3", len(cmds))
	}
	if cmds[0].Kind != "wait_for" || cmds[0].Text != "Transfer Complete" || cmds[0].WaitMS != 5000 {
		t.Fatalf("cmd[0] = %+v, want wait_for default 5000ms", cmds[0])
	}
	if cmds[1].Kind != "wait_for" || cmds[1].Text != "Balance" || cmds[1].WaitMS != 1500 {
		t.Fatalf("cmd[1] = %+v, want wait_for 1500ms", cmds[1])
	}
	if cmds[2].Kind != "wait_gone" || cmds[2].Text != "Loading..." || cmds[2].WaitMS != 5000 {
		t.Fatalf("cmd[2] = %+v, want wait_gone capped at 5000ms", cmds[2])
	}

	if !looksLikeCommand(`wait_for "Ready" 500`) || !looksLikeCommand(`wait_gone "Spinner"`) {
		t.Fatal("looksLikeCommand should recognize quoted wait_for / wait_gone")
	}
	if looksLikeCommand(`wait_for the screen to settle`) {
		t.Fatal("looksLikeCommand must ignore unquoted prose")
	}
	for _, bad := range []string{`wait_for ""`, `wait_for "ok" -1`, `wait_gone "ok" abc`, `wait_for "unterminated`} {
		bp := NewLineParser(LineParserConfig{CoordMode: CoordModePixels})
		if _, err := bp.Feed(bad + "\n"); err == nil {
			t.Errorf("Feed(%q) succeeded, want error", bad)
		}
	}
}
