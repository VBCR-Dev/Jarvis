package visionocr

import (
	"context"
	"testing"

	"github.com/bharathvbcr/Jarvis/internal/safety"
)

func TestGuardsFailClosed(t *testing.T) {
	called := false
	cleanup := setRecognizerForTest(func(_ context.Context, _ Request) ([]Match, error) {
		called = true
		return []Match{{Text: "Submit", Bounds: Rect{X: 10, Y: 10, Width: 50, Height: 20}, Confidence: 0.99}}, nil
	})
	defer cleanup()

	cases := []struct {
		name   string
		guards Guards
	}{
		{"secure input active", Guards{SecureInputActive: true}},
		{"password focused", Guards{PasswordFocused: true}},
		{"app hidden", Guards{AppHidden: true}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			called = false
			matches, err := Recognize(context.Background(), Request{
				ImagePNG:     []byte{0x89, 0x50, 0x4e, 0x47},
				WindowBounds: Rect{X: 0, Y: 0, Width: 200, Height: 100},
				Guards:       tc.guards,
			})
			if err != nil {
				t.Fatalf("Recognize(%s) err = %v, want nil", tc.name, err)
			}
			if len(matches) != 0 {
				t.Fatalf("Recognize(%s) returned %+v, want empty", tc.name, matches)
			}
			if called {
				t.Fatalf("Recognize(%s) invoked OCR backend despite active guard", tc.name)
			}
		})
	}
}

func TestSixPixelPasswordExclusionMargin(t *testing.T) {
	// Password field at [100, 100, 120, 30] -> X=[100..220], Y=[100..130].
	// With 6px margin: X=[94..226], Y=[94..136].
	excluded := [][4]float64{{100, 100, 120, 30}}

	cleanup := setRecognizerForTest(func(_ context.Context, _ Request) ([]Match, error) {
		return []Match{
			// Directly overlapping password field.
			{Text: "secret", Bounds: Rect{X: 110, Y: 105, Width: 40, Height: 15}, Confidence: 0.98},
			// Within 5px of password field's left edge (X+Width = 95 > 94).
			{Text: "near-left", Bounds: Rect{X: 50, Y: 105, Width: 45, Height: 15}, Confidence: 0.95},
			// Within 5px below password field (Y = 135 < 136).
			{Text: "near-bottom", Bounds: Rect{X: 110, Y: 135, Width: 40, Height: 15}, Confidence: 0.95},
			// Safely outside 6px margin (Y = 137 > 136).
			{Text: "Sign In", Bounds: Rect{X: 110, Y: 137, Width: 60, Height: 24}, Confidence: 0.99},
		}, nil
	})
	defer cleanup()

	matches, err := Recognize(context.Background(), Request{
		ImagePNG:      []byte{0x89, 0x50, 0x4e, 0x47},
		WindowBounds:  Rect{X: 0, Y: 0, Width: 400, Height: 300},
		ExcludedRects: excluded,
	})
	if err != nil {
		t.Fatalf("Recognize: %v", err)
	}
	if len(matches) != 1 || matches[0].Text != "Sign In" {
		t.Fatalf("matches = %+v, want only 'Sign In'", matches)
	}
}

func TestExcludedRectsFromPrivacyPlanFallback(t *testing.T) {
	rects, err := ExcludedRectsFromPrivacyPlan(context.Background(), safety.PrivacyPlanRequest{
		Scope:         safety.CaptureScope{Mode: "full_screen", Display: 0},
		DisplayBounds: [4]float64{0, 0, 800, 600},
		AxNodes: []safety.AxNode{
			{Role: "AXTextField", Secure: true, Rect: [4]float64{20, 30, 100, 24}},
			{Role: "AXButton", Secure: false, Rect: [4]float64{20, 80, 80, 24}},
		},
		HidePasswordManagers: true,
	})
	if err != nil {
		t.Fatalf("ExcludedRectsFromPrivacyPlan: %v", err)
	}
	if len(rects) == 0 {
		t.Fatal("expected at least one excluded password rect")
	}
	if !OverlapsExcluded(Rect{X: 25, Y: 35, Width: 40, Height: 10}, rects, SecureExclusionMargin) {
		t.Fatalf("expected overlap with password rect %v", rects)
	}
}
