package safety

import (
	"encoding/json"
	"testing"
)

func TestComponentOpcodeMatchesFNV1a(t *testing.T) {
	got := ComponentOpcode(ComponentNamespace)
	if got == 0 {
		t.Fatal("ComponentOpcode returned 0")
	}
	// Deterministic FNV-1a 32-bit hash of "jarvis.safety".
	const want uint32 = 0x11719f1c
	if got != want {
		t.Fatalf("ComponentOpcode(%q) = 0x%08x, want 0x%08x", ComponentNamespace, got, want)
	}
}

func TestByteArrayJSONRoundTrip(t *testing.T) {
	in := ByteArray{0, 1, 128, 255}
	raw, err := json.Marshal(in)
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != "[0,1,128,255]" {
		t.Fatalf("marshaled = %s, want [0,1,128,255]", raw)
	}
	var out ByteArray
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	if len(out) != len(in) {
		t.Fatalf("len(out) = %d, want %d", len(out), len(in))
	}
	for i := range in {
		if out[i] != in[i] {
			t.Fatalf("out[%d] = %d, want %d", i, out[i], in[i])
		}
	}
}
