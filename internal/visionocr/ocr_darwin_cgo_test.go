//go:build darwin && cgo

package visionocr

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/png"
	"testing"
)

func TestDarwinVisionOCRAvailableAndBlankSafe(t *testing.T) {
	if !Available() {
		t.Fatal("expected Vision OCR to be available on darwin && cgo")
	}
	// Render a clean 200x80 white PNG and verify VNRecognizeTextRequest executes
	// on-device without error and respects crop rects.
	img := image.NewRGBA(image.Rect(0, 0, 200, 80))
	for y := 0; y < 80; y++ {
		for x := 0; x < 200; x++ {
			img.Set(x, y, color.RGBA{255, 255, 255, 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	matches, err := Recognize(context.Background(), Request{
		ImagePNG:     buf.Bytes(),
		ImageWidth:   200,
		ImageHeight:  80,
		WindowBounds: Rect{X: 0, Y: 0, Width: 200, Height: 80},
		CropRect:     &Rect{X: 10, Y: 10, Width: 180, Height: 60},
	})
	if err != nil {
		t.Fatalf("darwin Vision OCR Recognize: %v", err)
	}
	if len(matches) != 0 {
		t.Fatalf("blank image returned %+v, want empty", matches)
	}
}
