//go:build cgo && (linux || darwin)

package app

import (
	"bytes"
	"context"
	"errors"
	"image/png"
	"strings"
	"testing"

	"github.com/bharathvbcr/Jarvis/internal/safety"
)

func TestSafetyGateDeniesDestructiveCommandsBeforeBroker(t *testing.T) {
	t.Cleanup(func() { _ = safety.Close() })

	ctx := context.Background()
	a := &App{}
	deniedCommands := []string{
		`rm -rf /`,
		`cmd /v:on /c "set x=del&!x! /q file"`,
		`Clear-Content C:\important.txt`,
		`eval "$(echo cm0gLXJmIC8= | base64 -d)"`,
		`wipefs -a /dev/sda`,
	}
	for _, cmd := range deniedCommands {
		// ActHuman must fail closed with safety.ErrDenied BEFORE looking up
		// the run or dispatching anything to the desktop broker.
		err := a.ActHuman(ctx, "nonexistent-run", "type_text Terminal "+cmd)
		if !errors.Is(err, safety.ErrDenied) {
			t.Errorf("ActHuman(%q) err = %v, want errors.Is(_, safety.ErrDenied)", cmd, err)
		}
	}

	if err := CheckInputSafety(ctx, "BRANCH-7741"); err != nil {
		t.Fatalf("CheckInputSafety rejected safe input: %v", err)
	}
}

func TestSafetyGateGraphemeChunksPreserveClusters(t *testing.T) {
	t.Cleanup(func() { _ = safety.Close() })

	sample := "e\u0301👨\u200d👩\u200d👧\u200d👦👍🏽🇺🇸"
	chunks, err := ChunkInputForTyping(context.Background(), sample)
	if err != nil {
		t.Fatalf("ChunkInputForTyping: %v", err)
	}
	if strings.Join(chunks, "") != sample {
		t.Fatalf("rejoined chunks %q != %q", strings.Join(chunks, ""), sample)
	}
	// 2 (é) + 11 (👨‍👩‍👧‍👦) + 4 (👍🏽) + 4 (🇺🇸) = 21 UTF-16 code units > TYPE_CHUNK (20),
	// so the chunker must keep the 🇺🇸 regional-indicator flag pair intact in chunk 2.
	if len(chunks) != 2 || chunks[1] != "🇺🇸" {
		t.Fatalf("expected 2 chunks with intact flag pair in chunk 2, got %q", chunks)
	}
}

func TestMaskAndEncodePNGBlacksOutPasswordManagersAndUnfocusedFields(t *testing.T) {
	t.Cleanup(func() { _ = safety.Close() })

	const w, h = 20, 20
	rgba := make([]byte, w*h*4)
	for i := 0; i < len(rgba); i += 4 {
		rgba[i] = 120   // R
		rgba[i+1] = 180 // G
		rgba[i+2] = 240 // B
		rgba[i+3] = 255 // A
	}

	planReq := safety.PrivacyPlanRequest{
		Scope:         safety.CaptureScope{Mode: "full_screen", Display: 0},
		DisplayBounds: [4]float64{0, 0, w, h},
		WindowsBefore: nil,
		// Password manager opens during the grab (hidden_after_grab).
		WindowsAfter: []safety.WindowInfo{
			{
				Owner:    safety.TargetBinding{PID: 77, StartTime: 5000},
				Exe:      "Bitwarden",
				Title:    "Bitwarden",
				Rect:     [4]float64{2, 2, 4, 4},
				OnScreen: true,
				Opaque:   true,
			},
		},
		// Unfocused web password field (Freefall PR #3608).
		AxNodes: []safety.AxNode{
			{
				Role:    "AXTextField",
				Secure:  true,
				Focused: false,
				Rect:    [4]float64{12, 12, 4, 4},
			},
		},
		HidePasswordManagers: true,
	}

	pngBytes, planResp, err := MaskAndEncodePNG(context.Background(), w, h, rgba, planReq)
	if err != nil {
		t.Fatalf("MaskAndEncodePNG: %v", err)
	}
	if len(planResp.HideRects) < 2 {
		t.Fatalf("expected >= 2 hide rects, got %v", planResp.HideRects)
	}

	decoded, err := png.Decode(bytes.NewReader(pngBytes))
	if err != nil {
		t.Fatalf("png.Decode: %v", err)
	}

	assertBlack := func(x, y int, label string) {
		t.Helper()
		r, g, b, a := decoded.At(x, y).RGBA()
		if r != 0 || g != 0 || b != 0 || a != 0xffff {
			t.Errorf("%s pixel (%d,%d) = (%d,%d,%d,%d), want opaque black", label, x, y, r, g, b, a)
		}
	}
	assertBlack(3, 3, "post-grab Bitwarden window")
	assertBlack(13, 13, "unfocused web password field")

	// Unmasked corner (0, 0) must keep its original color.
	r, g, b, a := decoded.At(0, 0).RGBA()
	if r>>8 != 120 || g>>8 != 180 || b>>8 != 240 || a>>8 != 255 {
		t.Errorf("unmasked pixel (0,0) = (%d,%d,%d,%d), want (120,180,240,255)", r>>8, g>>8, b>>8, a>>8)
	}

	// Post-capture text redaction in redact.go remains intact.
	if got := redactWatched("token=SECRET-123", []string{"SECRET-123"}); got != "token=[redacted]" {
		t.Fatalf("redactWatched = %q, want %q", got, "token=[redacted]")
	}
}

func TestMaskAndEncodePNGEncodesAFrameWithNothingToHide(t *testing.T) {
	t.Cleanup(func() { _ = safety.Close() })

	rgba := bytes.Repeat([]byte{10, 20, 30, 255}, 4)
	raw, plan, err := MaskAndEncodePNG(context.Background(), 2, 2, rgba, safety.PrivacyPlanRequest{
		Scope:                safety.CaptureScope{Mode: "full_screen"},
		DisplayBounds:        [4]float64{0, 0, 2, 2},
		HidePasswordManagers: true,
	})
	if err != nil {
		t.Fatalf("MaskAndEncodePNG: %v", err)
	}
	if len(plan.HideRects) != 0 {
		t.Fatalf("hide rects = %v, want none", plan.HideRects)
	}
	img, err := png.Decode(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	if r, g, b, _ := img.At(1, 1).RGBA(); r>>8 != 10 || g>>8 != 20 || b>>8 != 30 {
		t.Fatalf("pixel = %d,%d,%d, want 10,20,30", r>>8, g>>8, b>>8)
	}
}

func TestMaskAndEncodePNGPrivateModeHidesOtherWindows(t *testing.T) {
	t.Cleanup(func() { _ = safety.Close() })

	target := safety.TargetBinding{PID: 7, StartTime: 1}
	const size = 20
	rgba := bytes.Repeat([]byte{200, 200, 200, 255}, size*size)
	raw, _, err := MaskAndEncodePNG(context.Background(), size, size, rgba, safety.PrivacyPlanRequest{
		Scope:         safety.CaptureScope{Mode: "private", Binding: &target, Name: "bank"},
		DisplayBounds: [4]float64{0, 0, size, size},
		WindowsBefore: []safety.WindowInfo{{Owner: target, Rect: [4]float64{8, 8, 4, 4}, OnScreen: true, Opaque: true}},
	})
	if err != nil {
		t.Fatalf("MaskAndEncodePNG: %v", err)
	}
	img, err := png.Decode(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	if r, _, _, _ := img.At(10, 10).RGBA(); r>>8 != 200 {
		t.Fatalf("target window pixel = %d, want 200", r>>8)
	}
	if r, g, b, _ := img.At(2, 2).RGBA(); r|g|b != 0 {
		t.Fatal("pixels outside the target's windows were encoded")
	}
}
