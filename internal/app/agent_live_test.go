package app

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestAdmitAgentLivePreservesHumanOnlyBeforeProcessScoped(t *testing.T) {
	root := t.TempDir()
	a, err := New(context.Background(), Config{Root: root})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer a.Close()

	// Agent ops are admitted.
	for _, op := range []string{"jarvis.catalog.list", "jarvis.doctor", "jarvis.budget.get"} {
		if e := a.AdmitAgentLive(op, json.RawMessage(`{}`), AgentModeDefault); e != nil {
			t.Errorf("AdmitAgentLive(%q) = %v, want nil", op, e)
		}
	}

	// Process-scoped ops are admitted on a live transport.
	for _, op := range []string{"jarvis.job.get", "jarvis.job.cancel", "jarvis.run.list"} {
		if e := a.AdmitAgentLive(op, json.RawMessage(`{}`), AgentModeDefault); e != nil {
			t.Errorf("AdmitAgentLive(%q) = %v, want nil", op, e)
		}
	}

	// Safe jarvis.run.control kinds are admitted on a live transport.
	if e := a.AdmitAgentLive("jarvis.run.control", json.RawMessage(`{"run_id":"r1","control":{"kind":"pause"}}`), AgentModeDefault); e != nil {
		t.Errorf("AdmitAgentLive safe control = %v, want nil", e)
	}

	// Unsafe jarvis.run.control kinds are refused BEFORE process scope with E_AGENT_REFUSED.
	for _, kind := range []string{"approve", "resume", "takeover", "human_act", ""} {
		params := json.RawMessage(`{"run_id":"r1","control":{"kind":"` + kind + `"}}`)
		e := a.AdmitAgentLive("jarvis.run.control", params, AgentModeDefault)
		if e == nil || e.Code != ErrAgentRefused {
			t.Errorf("AdmitAgentLive(jarvis.run.control kind=%q) = %v, want %s", kind, e, ErrAgentRefused)
		}
	}

	// All OpHumanOnly ops and jarvis.inputs.get stay refused in default mode.
	humanOnly := []string{
		"jarvis.inputs.get",
		"jarvis.inputs.put",
		"jarvis.inputs.delete",
		"jarvis.catalog.promote",
		"jarvis.run.assist",
		"jarvis.run.takeover",
		"jarvis.run.handback",
		"jarvis.run.act",
		"jarvis.key.set",
		"jarvis.evidence.export",
	}
	for _, op := range humanOnly {
		e := a.AdmitAgentLive(op, json.RawMessage(`{}`), AgentModeDefault)
		if e == nil || e.Code != ErrAgentRefused {
			t.Errorf("AdmitAgentLive(%q, default) = %v, want %s", op, e, ErrAgentRefused)
		}
	}

	// jarvis.inputs.get stays refused even in yolo mode.
	if e := a.AdmitAgentLive("jarvis.inputs.get", json.RawMessage(`{}`), AgentModeYolo); e == nil || e.Code != ErrAgentRefused {
		t.Errorf("AdmitAgentLive(jarvis.inputs.get, yolo) = %v, want %s", e, ErrAgentRefused)
	}

	// Path confinement is still enforced on live transports.
	localDir := filepath.Join(root, ".local")
	if err := os.MkdirAll(localDir, 0700); err != nil {
		t.Fatal(err)
	}
	secretFile := filepath.Join(localDir, "secret.json")
	if err := os.WriteFile(secretFile, []byte(`{}`), 0600); err != nil {
		t.Fatal(err)
	}
	if e := a.AdmitAgentLive("jarvis.capability.read", json.RawMessage(`{"path":".local/secret.json"}`), AgentModeDefault); e == nil || e.Code != ErrAgentRefused {
		t.Errorf("AdmitAgentLive(.local path) = %v, want %s", e, ErrAgentRefused)
	}
}
