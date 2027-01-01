// Package visionocr provides an on-device macOS Apple Vision OCR fallback for
// sparse accessibility trees. It runs strictly in-process with zero network
// calls, enforces fail-closed security guards (Secure Input, password focus,
// hidden app), and discards any OCR match within 6 pixels of password or vault
// exclusion rectangles from jarvis-safety's PrivacyPlan.
//
// On non-macOS platforms or CGO_ENABLED=0 builds, the package compiles cleanly
// with a fail-closed stub that disables OCR fallback without failing planner runs.
package visionocr

import (
	"context"
	"errors"
	"strings"
	"sync"

	"github.com/bharathvbcr/Jarvis/internal/safety"
)

// SecureExclusionMargin is the padding in points/pixels around excluded
// password or vault rectangles (matching VisionOCR.swift secureExclusionMargin = 6).
const SecureExclusionMargin = 6.0

// Rect describes an axis-aligned rectangle in top-left window or display points.
type Rect struct {
	X      float64 `json:"x"`
	Y      float64 `json:"y"`
	Width  float64 `json:"width"`
	Height float64 `json:"height"`
}

// Guards captures fail-closed OS and application privacy conditions matching
// Freefall's VisionOCR.swift isSafeForOCR().
type Guards struct {
	SecureInputActive bool
	PasswordFocused   bool
	AppHidden         bool
}

// IsSafeForOCR reports whether OCR may execute on the current frame. Any active
// privacy guard fails closed and blocks OCR.
func (g Guards) IsSafeForOCR() bool {
	return !g.SecureInputActive && !g.PasswordFocused && !g.AppHidden
}

// Match is one visible text observation recognized within the active window crop.
type Match struct {
	Text       string  `json:"text"`
	Bounds     Rect    `json:"bounds"`
	Confidence float64 `json:"confidence"`
}

// Request describes a single cropped on-device OCR lookup.
type Request struct {
	ImagePNG      []byte
	ImageWidth    int
	ImageHeight   int
	WindowBounds  Rect
	CropRect      *Rect
	Guards        Guards
	ExcludedRects [][4]float64
	Margin        float64
}

type recognizerFunc func(ctx context.Context, req Request) ([]Match, error)

var (
	recognizerMu       sync.RWMutex
	recognizerOverride recognizerFunc
)

// setRecognizerForTest replaces the platform OCR backend in unit tests and
// returns a cleanup function that restores the previous backend.
func setRecognizerForTest(fn recognizerFunc) func() {
	recognizerMu.Lock()
	prev := recognizerOverride
	recognizerOverride = fn
	recognizerMu.Unlock()
	return func() {
		recognizerMu.Lock()
		recognizerOverride = prev
		recognizerMu.Unlock()
	}
}

// SetRecognizerForTest allows tests in other packages (such as internal/app) to
// inject a deterministic on-device OCR stub while still exercising all
// fail-closed guards and 6-pixel exclusion filtering.
func SetRecognizerForTest(fn func(ctx context.Context, req Request) ([]Match, error)) func() {
	return setRecognizerForTest(fn)
}

// OverlapsExcluded reports whether rect overlaps any excluded rectangle
// expanded by margin pixels on all four sides (defaulting to
// SecureExclusionMargin = 6 when margin <= 0).
func OverlapsExcluded(rect Rect, excluded [][4]float64, margin float64) bool {
	if margin <= 0 {
		margin = SecureExclusionMargin
	}
	rx1, ry1 := rect.X, rect.Y
	rx2, ry2 := rect.X+rect.Width, rect.Y+rect.Height
	for _, ex := range excluded {
		if ex[2] <= 0 || ex[3] <= 0 {
			continue
		}
		ex1 := ex[0] - margin
		ey1 := ex[1] - margin
		ex2 := ex[0] + ex[2] + margin
		ey2 := ex[1] + ex[3] + margin
		if rx1 < ex2 && rx2 > ex1 && ry1 < ey2 && ry2 > ey1 {
			return true
		}
	}
	return false
}

// FilterMatches drops empty matches and any match within margin pixels of any
// excluded password or vault rectangle.
func FilterMatches(matches []Match, excluded [][4]float64, margin float64) []Match {
	if len(matches) == 0 {
		return nil
	}
	if margin <= 0 {
		margin = SecureExclusionMargin
	}
	out := make([]Match, 0, len(matches))
	for _, m := range matches {
		m.Text = strings.TrimSpace(m.Text)
		if m.Text == "" {
			continue
		}
		if OverlapsExcluded(m.Bounds, excluded, margin) {
			continue
		}
		out = append(out, m)
	}
	return out
}

// Recognize runs on-device OCR on the requested window crop after enforcing
// fail-closed guards, then discards any match within 6 pixels of excluded
// password rectangles.
func Recognize(ctx context.Context, req Request) ([]Match, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	if !req.Guards.IsSafeForOCR() {
		return nil, nil
	}
	if len(req.ImagePNG) == 0 {
		return nil, nil
	}
	recognizerMu.RLock()
	fn := recognizerOverride
	recognizerMu.RUnlock()

	var (
		raw []Match
		err error
	)
	if fn != nil {
		raw, err = fn(ctx, req)
	} else {
		raw, err = recognizePlatform(ctx, req)
	}
	if err != nil {
		return nil, err
	}
	margin := req.Margin
	if margin <= 0 {
		margin = SecureExclusionMargin
	}
	return FilterMatches(raw, req.ExcludedRects, margin), nil
}

// ExcludedRectsFromPrivacyPlan computes password and vault exclusion rectangles
// via jarvis-safety's PrivacyPlan. When CGO_ENABLED=0 omits the linked Rust
// engine (safety.ErrNotLinked), it still extracts any secure/password AxNode
// rects directly as defense-in-depth.
func ExcludedRectsFromPrivacyPlan(ctx context.Context, planReq safety.PrivacyPlanRequest) ([][4]float64, error) {
	resp, err := safety.PrivacyPlan(ctx, planReq)
	if err == nil {
		return resp.HideRects, nil
	}
	if !errors.Is(err, safety.ErrNotLinked) {
		return nil, err
	}
	var rects [][4]float64
	collectSecureAxRects(planReq.AxNodes, &rects)
	return rects, nil
}

func collectSecureAxRects(nodes []safety.AxNode, out *[][4]float64) {
	for _, n := range nodes {
		if n.Secure || isPasswordRole(n.Role) {
			if n.Rect[2] > 0 && n.Rect[3] > 0 {
				*out = append(*out, n.Rect)
			}
		}
		if len(n.Children) > 0 {
			collectSecureAxRects(n.Children, out)
		}
	}
}

func isPasswordRole(role string) bool {
	r := strings.ToLower(strings.TrimSpace(role))
	return strings.Contains(r, "password") || strings.Contains(r, "secure")
}
