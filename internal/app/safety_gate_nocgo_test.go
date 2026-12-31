//go:build !cgo || (!linux && !darwin)

package app

import (
	"context"
	"errors"
	"testing"

	"github.com/bharathvbcr/Jarvis/internal/safety"
)

func TestSafetyGateFailsClosedWhenNotLinked(t *testing.T) {
	ctx := context.Background()
	if safety.Linked() {
		t.Fatal("safety.Linked() = true in nocgo build")
	}
	if err := CheckInputSafety(ctx, "echo hello"); !errors.Is(err, safety.ErrNotLinked) {
		t.Fatalf("CheckInputSafety err = %v, want ErrNotLinked", err)
	}
	a := &App{}
	if err := a.ActHuman(ctx, "run-1", "type_text Terminal echo hello"); !errors.Is(err, safety.ErrNotLinked) {
		t.Fatalf("ActHuman err = %v, want ErrNotLinked", err)
	}
	if _, err := ChunkInputForTyping(ctx, "hello"); !errors.Is(err, safety.ErrNotLinked) {
		t.Fatalf("ChunkInputForTyping err = %v, want ErrNotLinked", err)
	}
	if _, _, err := MaskAndEncodePNG(ctx, 2, 2, make([]byte, 16), safety.PrivacyPlanRequest{}); !errors.Is(err, safety.ErrNotLinked) {
		t.Fatalf("MaskAndEncodePNG err = %v, want ErrNotLinked", err)
	}
}
