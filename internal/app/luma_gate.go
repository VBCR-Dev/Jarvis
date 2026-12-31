package app

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"image"
	"image/png"
	"sync"

	"github.com/bharathvbcr/Jarvis/internal/capture"
	"github.com/bharathvbcr/Manvi/manvi/computer"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

const (
	lumaGridWidth          = 256
	lumaGridHeight         = 160
	lumaExcursionThreshold = uint8(6)
)

type lumaDiff struct {
	Changed     bool                `json:"changed"`
	DirtyCells  int                 `json:"dirty_cells"`
	MaxDelta    uint8               `json:"max_delta"`
	DirtyBounds *computer.PixelRect `json:"dirty_bounds,omitempty"`
}

// lumaFrameGate says whether the model already has a frame. Only an identical
// one is withheld: the 256x160 BT.601 luma grid (threshold 6, as in Manvi's
// computer.LumaGate) samples points and brightness, so it misses a small label
// and a change of hue alone. It reports where a changed frame differs.
type lumaFrameGate struct {
	mu        sync.Mutex
	width     int
	height    int
	threshold uint8
	hasPrev   bool
	prevW     uint32
	prevH     uint32
	prev      []uint8
	prevSum   [sha256.Size]byte
	skips     int
}

func newLumaFrameGate() *lumaFrameGate {
	return &lumaFrameGate{
		width:     lumaGridWidth,
		height:    lumaGridHeight,
		threshold: lumaExcursionThreshold,
	}
}

func (g *lumaFrameGate) reset() {
	if g == nil {
		return
	}
	g.mu.Lock()
	g.hasPrev = false
	g.prev = nil
	g.prevW, g.prevH = 0, 0
	g.mu.Unlock()
}

func (g *lumaFrameGate) skipCount() int {
	if g == nil {
		return 0
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.skips
}

func (g *lumaFrameGate) evaluateImage(img image.Image, sum [sha256.Size]byte) lumaDiff {
	if g == nil || img == nil {
		return lumaDiff{Changed: true}
	}
	b := img.Bounds()
	srcW, srcH := b.Dx(), b.Dy()
	if srcW <= 0 || srcH <= 0 {
		return lumaDiff{Changed: true}
	}
	gridW, gridH := g.width, g.height
	cur := make([]uint8, gridW*gridH)
	switch m := img.(type) {
	case *image.RGBA:
		for gy := 0; gy < gridH; gy++ {
			sy := clampLumaInt((gy*srcH+srcH/2)/gridH, 0, srcH-1)
			rowOff := sy * m.Stride
			dstRow := gy * gridW
			for gx := 0; gx < gridW; gx++ {
				sx := clampLumaInt((gx*srcW+srcW/2)/gridW, 0, srcW-1)
				off := rowOff + sx*4
				cur[dstRow+gx] = lumaBT601(m.Pix[off], m.Pix[off+1], m.Pix[off+2])
			}
		}
	case *image.NRGBA:
		for gy := 0; gy < gridH; gy++ {
			sy := clampLumaInt((gy*srcH+srcH/2)/gridH, 0, srcH-1)
			rowOff := sy * m.Stride
			dstRow := gy * gridW
			for gx := 0; gx < gridW; gx++ {
				sx := clampLumaInt((gx*srcW+srcW/2)/gridW, 0, srcW-1)
				off := rowOff + sx*4
				cur[dstRow+gx] = lumaBT601(m.Pix[off], m.Pix[off+1], m.Pix[off+2])
			}
		}
	default:
		for gy := 0; gy < gridH; gy++ {
			sy := b.Min.Y + clampLumaInt((gy*srcH+srcH/2)/gridH, 0, srcH-1)
			dstRow := gy * gridW
			for gx := 0; gx < gridW; gx++ {
				sx := b.Min.X + clampLumaInt((gx*srcW+srcW/2)/gridW, 0, srcW-1)
				r, gr, bl, _ := img.At(sx, sy).RGBA()
				cur[dstRow+gx] = lumaBT601(uint8(r>>8), uint8(gr>>8), uint8(bl>>8))
			}
		}
	}

	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.hasPrev || g.prevW != uint32(srcW) || g.prevH != uint32(srcH) || len(g.prev) != len(cur) {
		g.prev, g.prevSum = cur, sum
		g.prevW = uint32(srcW)
		g.prevH = uint32(srcH)
		g.hasPrev = true
		return lumaDiff{
			Changed:     true,
			DirtyCells:  len(cur),
			MaxDelta:    255,
			DirtyBounds: &computer.PixelRect{X: 0, Y: 0, Width: uint32(srcW), Height: uint32(srcH)},
		}
	}
	minGX, minGY := gridW, gridH
	maxGX, maxGY := -1, -1
	dirty := 0
	var maxDelta uint8
	for gy := 0; gy < gridH; gy++ {
		row := gy * gridW
		for gx := 0; gx < gridW; gx++ {
			idx := row + gx
			d := lumaAbsDiff(cur[idx], g.prev[idx])
			if d > maxDelta {
				maxDelta = d
			}
			if d > g.threshold {
				dirty++
				if gx < minGX {
					minGX = gx
				}
				if gx > maxGX {
					maxGX = gx
				}
				if gy < minGY {
					minGY = gy
				}
				if gy > maxGY {
					maxGY = gy
				}
			}
		}
	}
	if sum == g.prevSum {
		g.skips++
		return lumaDiff{}
	}
	g.prev, g.prevSum = cur, sum
	if dirty == 0 {
		return lumaDiff{Changed: true, MaxDelta: maxDelta}
	}
	px0 := minGX * srcW / gridW
	py0 := minGY * srcH / gridH
	px1 := ((maxGX+1)*srcW + gridW - 1) / gridW
	py1 := ((maxGY+1)*srcH + gridH - 1) / gridH
	if px1 > srcW {
		px1 = srcW
	}
	if py1 > srcH {
		py1 = srcH
	}
	if px1 <= px0 {
		px1 = min(px0+1, srcW)
	}
	if py1 <= py0 {
		py1 = min(py0+1, srcH)
	}
	return lumaDiff{
		Changed:    true,
		DirtyCells: dirty,
		MaxDelta:   maxDelta,
		DirtyBounds: &computer.PixelRect{
			X:      uint32(px0),
			Y:      uint32(py0),
			Width:  uint32(px1 - px0),
			Height: uint32(py1 - py0),
		},
	}
}

func (g *lumaFrameGate) evaluatePNG(pngBytes []byte) (lumaDiff, error) {
	if len(pngBytes) == 0 {
		return lumaDiff{Changed: true}, errors.New("empty png")
	}
	img, err := png.Decode(bytes.NewReader(pngBytes))
	if err != nil {
		return lumaDiff{Changed: true}, err
	}
	return g.evaluateImage(img, sha256.Sum256(pngBytes)), nil
}

type discoveryObservationPayload struct {
	computer.Observation
	FrameStatus string              `json:"frame_status"`
	Unchanged   bool                `json:"unchanged,omitempty"`
	DirtyCells  int                 `json:"dirty_cells"`
	DirtyBounds *computer.PixelRect `json:"dirty_bounds,omitempty"`
}

// formatDiscoveryObservationResult applies the frame gate to a sanitized
// observation. The image is omitted, and the frame reported unchanged, only when
// it is the one sent before. The broker's changed_rect cannot decide that: it
// compares with the broker's last capture, which the model may never have seen.
// A heartbeat frame is attached even when nothing changed, and so is one that
// does not decode.
func formatDiscoveryObservationResult(o computer.Observation, gate *lumaFrameGate) (tools.Result, lumaDiff) {
	pngBytes, err := capture.PNG(o)
	if err != nil {
		return tools.Result{Text: err.Error(), IsError: true}, lumaDiff{Changed: true}
	}
	o = capture.WithoutPixels(o)
	diff := lumaDiff{Changed: true}
	if gate != nil && len(pngBytes) > 0 {
		if evaluated, evalErr := gate.evaluatePNG(pngBytes); evalErr == nil {
			diff = evaluated
		}
	}
	payload := discoveryObservationPayload{
		Observation: o,
		FrameStatus: "changed",
		Unchanged:   !diff.Changed,
		DirtyCells:  diff.DirtyCells,
		DirtyBounds: diff.DirtyBounds,
	}
	if !diff.Changed {
		payload.FrameStatus = "unchanged"
	}
	if !diff.Changed && !o.Heartbeat {
		raw, err := json.Marshal(payload)
		if err != nil {
			return tools.Result{Text: err.Error(), IsError: true}, diff
		}
		return tools.Result{Content: llm.Content{llm.TextBlock{Text: string(raw)}}}, diff
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return tools.Result{Text: err.Error(), IsError: true}, diff
	}
	content := llm.Content{llm.TextBlock{Text: string(raw)}}
	if len(pngBytes) > 0 {
		content = append(content, llm.ImageBlock{MediaType: "image/png", Data: pngBytes})
	}
	return tools.Result{Content: content}, diff
}

func lumaBT601(r, g, b uint8) uint8 {
	return uint8((77*uint32(r) + 150*uint32(g) + 29*uint32(b)) >> 8)
}

func lumaAbsDiff(a, b uint8) uint8 {
	if a >= b {
		return a - b
	}
	return b - a
}

func clampLumaInt(v, lo, hi int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}
