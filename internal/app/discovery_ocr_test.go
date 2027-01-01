package app

import (
	"bytes"
	"context"
	"encoding/base64"
	"image"
	"image/png"
	"testing"

	"github.com/bharathvbcr/Jarvis/internal/visionocr"
	"github.com/bharathvbcr/Manvi/manvi/computer"
)

func sparseTestObservation(t *testing.T, foreground bool, nodes []computer.Node) *computer.Observation {
	t.Helper()
	var buf bytes.Buffer
	if err := png.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 400, 300))); err != nil {
		t.Fatal(err)
	}
	scale := 1.0
	return &computer.Observation{
		ID:       "obs-sparse-1",
		Complete: true,
		Surface: computer.Surface{
			PID:        101,
			WindowID:   7,
			Title:      "Canvas App",
			Bounds:     &computer.Bounds{X: 0, Y: 0, Width: 400, Height: 300},
			Foreground: foreground,
			Scale:      &scale,
		},
		Nodes: nodes,
		Screenshot: &computer.Screenshot{
			MIMEType: "image/png",
			Base64:   base64.StdEncoding.EncodeToString(buf.Bytes()),
			Width:    400,
			Height:   300,
		},
	}
}

func TestSparseAXOCRFallbackGuardsAndPasswordExclusion(t *testing.T) {
	cleanup := visionocr.SetRecognizerForTest(func(_ context.Context, _ visionocr.Request) ([]visionocr.Match, error) {
		return []visionocr.Match{
			// Inside 6px margin of password field [100, 100, 120, 30] -> must be dropped.
			{Text: "Hidden Secret", Bounds: visionocr.Rect{X: 105, Y: 133, Width: 80, Height: 20}, Confidence: 0.98},
			// Safely outside password field -> must be returned.
			{Text: "Submit Order", Bounds: visionocr.Rect{X: 250, Y: 200, Width: 100, Height: 30}, Confidence: 0.99},
		}, nil
	})
	defer cleanup()

	pwdNode := computer.Node{
		ID:      "n-pwd",
		Role:    "password_field",
		Name:    "Password",
		Bounds:  &computer.Bounds{X: 100, Y: 100, Width: 120, Height: 30},
		Enabled: true,
		Focused: false,
	}

	// 1. Sparse AX lookup locates "Submit Order" via OCR and drops match within 6px of password rect.
	obs := sparseTestObservation(t, true, []computer.Node{pwdNode})
	name, bounds, fromOCR := lookupLabelWithOCRFallback(context.Background(), obs, "Submit Order", false)
	if !fromOCR || name != "Submit Order" || bounds == nil {
		t.Fatalf("lookupLabelWithOCRFallback = (%q, %+v, fromOCR=%v), want OCR match", name, bounds, fromOCR)
	}
	if nearName, _, nearOCR := lookupLabelWithOCRFallback(context.Background(), obs, "Hidden Secret", false); nearOCR || nearName != "" {
		t.Fatalf("expected match within 6px of password field to be dropped, got (%q, fromOCR=%v)", nearName, nearOCR)
	}

	// 2. ocrControlAtPoint resolves canvas button at (280, 215).
	if ptName, ptRole, ok := ocrControlAtPoint(context.Background(), obs, 280, 215); !ok || ptName != "Submit Order" || ptRole != "button" {
		t.Fatalf("ocrControlAtPoint = (%q, %q, %v), want (Submit Order, button, true)", ptName, ptRole, ok)
	}

	// 3. Fail-closed when Secure Input is active.
	if name, _, fromOCR := lookupLabelWithOCRFallback(context.Background(), obs, "Submit Order", true); fromOCR || name != "" {
		t.Fatalf("expected empty on Secure Input, got (%q, fromOCR=%v)", name, fromOCR)
	}

	// 4. Fail-closed when focus is in a password field.
	pwdFocused := pwdNode
	pwdFocused.Focused = true
	obsFocusedPwd := sparseTestObservation(t, true, []computer.Node{pwdFocused})
	if name, _, fromOCR := lookupLabelWithOCRFallback(context.Background(), obsFocusedPwd, "Submit Order", false); fromOCR || name != "" {
		t.Fatalf("expected empty when password field focused, got (%q, fromOCR=%v)", name, fromOCR)
	}

	// 5. Fail-closed when app/window is hidden (!Foreground).
	obsHidden := sparseTestObservation(t, false, []computer.Node{pwdNode})
	if name, _, fromOCR := lookupLabelWithOCRFallback(context.Background(), obsHidden, "Submit Order", false); fromOCR || name != "" {
		t.Fatalf("expected empty when app hidden, got (%q, fromOCR=%v)", name, fromOCR)
	}
}
