package app

import (
	"bytes"
	"context"
	"fmt"
	"image"
	"image/png"

	"github.com/bharathvbcr/Jarvis/internal/safety"
)

// CheckInputSafety scans text input through the in-process jarvis.safety
// Gusset component opcode before it can be dispatched to a desktop broker.
// Fails closed when the text matches a hard-deny rule or when CGO_ENABLED=0
// omits the linked engine (returning safety.ErrNotLinked).
func CheckInputSafety(ctx context.Context, text string) error {
	return safety.CheckText(ctx, text)
}

// ChunkInputForTyping splits text into grapheme-safe UTF-16 chunks via
// jarvis.safety so combining marks, ZWJ emoji sequences, variation selectors,
// skin-tone modifiers, and regional indicator flag pairs are never torn apart.
func ChunkInputForTyping(ctx context.Context, text string) ([]string, error) {
	return safety.TypeChunks(ctx, text, safety.DefaultTypeChunk)
}

// MaskAndEncodePNG layers pre-encode pixel privacy masking in front of PNG
// encoding (and ahead of post-capture text redaction in redact.go).
//
// It computes the union of pre-grab password-manager windows, post-grab
// password-manager windows (hidden_after_grab), and focused/unfocused web
// password fields via jarvis.safety, blacks out those rectangles on the raw
// RGBA pixel buffer in Rust, and only then encodes the masked frame to PNG. In
// Private mode everything outside the target's own windows is blacked out too.
//
// rgba must cover exactly the planned region. No capture path calls this yet:
// the pinned Manvi broker returns frames already encoded, and computer.Sanitize
// masks those.
func MaskAndEncodePNG(
	ctx context.Context,
	width, height uint32,
	rgba []byte,
	planReq safety.PrivacyPlanRequest,
) ([]byte, safety.PrivacyPlanResponse, error) {
	planResp, err := safety.PrivacyPlan(ctx, planReq)
	if err != nil {
		return nil, safety.PrivacyPlanResponse{}, err
	}
	masked, err := safety.MaskFrame(ctx, safety.MaskFrameRequest{
		Width:    width,
		Height:   height,
		Channels: 4,
		Region:   planResp.Plan.Region,
		Hide:     planResp.HideRects,
		Keep:     planResp.Plan.Keep,
		Pixels:   safety.ByteArray(rgba),
	})
	if err != nil {
		return nil, planResp, err
	}
	img := &image.NRGBA{
		Pix:    masked,
		Stride: int(width) * 4,
		Rect:   image.Rect(0, 0, int(width), int(height)),
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		return nil, planResp, fmt.Errorf("encode masked png: %w", err)
	}
	return buf.Bytes(), planResp, nil
}
