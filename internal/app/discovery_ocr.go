package app

import (
	"context"
	"encoding/base64"
	"strings"

	"github.com/bharathvbcr/Jarvis/internal/safety"
	"github.com/bharathvbcr/Jarvis/internal/visionocr"
	"github.com/bharathvbcr/Manvi/manvi/computer"
)

// ocrGuardsForObservation derives fail-closed Vision OCR guards from the live
// observation: blocks OCR when Secure Input is active (also checked natively on
// macOS), focus is in a password/secure field, or the source app/window is hidden.
func ocrGuardsForObservation(o *computer.Observation, secureInput bool) visionocr.Guards {
	if o == nil {
		return visionocr.Guards{AppHidden: true}
	}
	g := visionocr.Guards{
		SecureInputActive: secureInput,
		AppHidden:         !o.Surface.Foreground,
	}
	for _, n := range o.Nodes {
		if isPasswordAXNode(n) && n.Focused {
			g.PasswordFocused = true
			break
		}
	}
	return g
}

func isPasswordAXNode(n computer.Node) bool {
	role := strings.ToLower(strings.TrimSpace(n.Role))
	if strings.Contains(role, "password") || strings.Contains(role, "secure") {
		return true
	}
	name := strings.ToLower(strings.TrimSpace(n.Name))
	return strings.Contains(name, "password") || strings.Contains(name, "passcode")
}

// ocrExcludedRects builds password/vault exclusion rectangles using
// jarvis-safety's PrivacyPlan (falling back to secure AX node bounds when
// CGO_ENABLED=0 omits the linked Rust engine).
func ocrExcludedRects(ctx context.Context, o *computer.Observation) [][4]float64 {
	if o == nil {
		return nil
	}
	w, ok := o.Surface.EffectiveBounds()
	if !ok {
		return nil
	}
	axNodes := make([]safety.AxNode, 0, len(o.Nodes))
	for _, n := range o.Nodes {
		if n.Bounds == nil {
			continue
		}
		axNodes = append(axNodes, safety.AxNode{
			Role:    n.Role,
			Secure:  isPasswordAXNode(n),
			Focused: n.Focused,
			Rect:    [4]float64{n.Bounds.X, n.Bounds.Y, n.Bounds.Width, n.Bounds.Height},
		})
	}
	rects, err := visionocr.ExcludedRectsFromPrivacyPlan(ctx, safety.PrivacyPlanRequest{
		Scope:                safety.CaptureScope{Mode: "full_screen", Display: 0},
		DisplayBounds:        [4]float64{w.X, w.Y, w.Width, w.Height},
		AxNodes:              axNodes,
		HidePasswordManagers: true,
	})
	if err != nil {
		// Fail closed on error by returning the whole window as excluded so OCR
		// discards every match rather than leaking unmasked regions.
		return [][4]float64{{w.X, w.Y, w.Width, w.Height}}
	}
	return rects
}

// ocrMatchesForObservation runs local on-device Vision OCR cropped to the
// active window when accessibility trees are sparse, enforcing fail-closed
// guards and 6-pixel password exclusion margins.
func ocrMatchesForObservation(ctx context.Context, o *computer.Observation, secureInput bool) ([]visionocr.Match, error) {
	if o == nil || o.Screenshot == nil || strings.TrimSpace(o.Screenshot.Base64) == "" {
		return nil, nil
	}
	w, ok := o.Surface.EffectiveBounds()
	if !ok || w.Width <= 0 || w.Height <= 0 {
		return nil, nil
	}
	guards := ocrGuardsForObservation(o, secureInput)
	if !guards.IsSafeForOCR() {
		return nil, nil
	}
	pngBytes, err := base64.StdEncoding.DecodeString(o.Screenshot.Base64)
	if err != nil {
		return nil, err
	}
	excluded := ocrExcludedRects(ctx, o)
	req := visionocr.Request{
		ImagePNG:      pngBytes,
		ImageWidth:    int(o.Screenshot.Width),
		ImageHeight:   int(o.Screenshot.Height),
		WindowBounds:  visionocr.Rect{X: w.X, Y: w.Y, Width: w.Width, Height: w.Height},
		Guards:        guards,
		ExcludedRects: excluded,
		Margin:        visionocr.SecureExclusionMargin,
	}
	return visionocr.Recognize(ctx, req)
}

// ocrControlAtPoint resolves a visible label at screenshot point (x, y) via
// local Vision OCR when accessibility matching returns zero controls.
func ocrControlAtPoint(ctx context.Context, o *computer.Observation, x, y float64) (name, role string, ok bool) {
	if o == nil || o.Screenshot == nil || o.Screenshot.Width == 0 || o.Screenshot.Height == 0 {
		return "", "", false
	}
	w, hasBounds := o.Surface.EffectiveBounds()
	if !hasBounds || w.Width <= 0 || w.Height <= 0 {
		return "", "", false
	}
	matches, err := ocrMatchesForObservation(ctx, o, false)
	if err != nil || len(matches) == 0 {
		return "", "", false
	}
	wx := w.X + x*w.Width/float64(o.Screenshot.Width)
	wy := w.Y + y*w.Height/float64(o.Screenshot.Height)
	bestIdx := -1
	bestArea := 0.0
	for i, m := range matches {
		b := m.Bounds
		if b.Width <= 0 || b.Height <= 0 {
			continue
		}
		if wx < b.X || wy < b.Y || wx >= b.X+b.Width || wy >= b.Y+b.Height {
			continue
		}
		area := b.Width * b.Height
		if bestIdx < 0 || area < bestArea {
			bestIdx = i
			bestArea = area
		}
	}
	if bestIdx < 0 {
		return "", "", false
	}
	return matches[bestIdx].Text, "button", true
}

// lookupLabelWithOCRFallback searches AX nodes first; if AX returns zero
// matching controls, it falls back to on-device Vision OCR cropped to the
// active window (respecting fail-closed guards and 6px password exclusions).
func lookupLabelWithOCRFallback(ctx context.Context, o *computer.Observation, label string, secureInput bool) (name string, bounds *computer.Bounds, fromOCR bool) {
	if o == nil || strings.TrimSpace(label) == "" {
		return "", nil, false
	}
	needle := strings.ToLower(strings.TrimSpace(label))
	for _, n := range o.Nodes {
		if n.Enabled && strings.EqualFold(strings.TrimSpace(n.Name), needle) {
			return n.Name, n.Bounds, false
		}
	}
	matches, err := ocrMatchesForObservation(ctx, o, secureInput)
	if err != nil || len(matches) == 0 {
		return "", nil, false
	}
	for _, m := range matches {
		if strings.Contains(strings.ToLower(m.Text), needle) {
			b := &computer.Bounds{X: m.Bounds.X, Y: m.Bounds.Y, Width: m.Bounds.Width, Height: m.Bounds.Height}
			return m.Text, b, true
		}
	}
	return "", nil, false
}
