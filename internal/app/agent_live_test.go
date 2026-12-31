package app

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/serve"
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

func TestAdmitAgentLiveConfinesDiscoveryPaths(t *testing.T) {
	a, root := agentApp(t)
	outside := filepath.Join(t.TempDir(), "transcript.json")
	inside := filepath.Join(root, "transcript.json")
	session := filepath.Join(root, ".local", "session.json")
	if err := os.MkdirAll(filepath.Dir(session), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{outside, inside, session} {
		if err := os.WriteFile(path, []byte(`[]`), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct{ key, path, code string }{
		{"fixture", outside, ErrAgentRefused},
		{"fixture", session, ErrAgentRefused},
		{"fixture", "transcript.json", ""},
		{"resume_session", outside, ErrAgentRefused},
		{"resume_session", ".local/session.json", ErrAgentRefused},
		{"resume_session", "transcript.json", ""},
	} {
		params, err := json.Marshal(map[string]string{"tenant": "north", "task": "t", tc.key: tc.path})
		if err != nil {
			t.Fatal(err)
		}
		t.Run(tc.key+" "+tc.path, func(t *testing.T) {
			wantCode(t, a.AdmitAgentLive("jarvis.discovery.start", params, AgentModeYolo), tc.code)
		})
	}
}

// An agent transport on a person's App records its own operator; the App's
// stays the default for everything else.
func TestRequestOperatorFollowsTheTransport(t *testing.T) {
	a, _ := agentApp(t)
	person, agent := context.Background(), withOperator(context.Background(), OperatorAgent)
	if got := a.requestOperator(person) + "/" + a.actor(person); got != "/person" {
		t.Errorf("person's request = %q", got)
	}
	if got := a.requestOperator(agent) + "/" + a.actor(agent); got != "agent/agent" {
		t.Errorf("agent's request = %q", got)
	}
}

// Manvi's own operations are served beside the jarvis.* ones, and the host has
// to refuse them itself: a client need not come through `jarvis mcp`.
func TestAgentModuleRefusesManviBuiltins(t *testing.T) {
	_, a := setupRouterWorkspace(t)
	for _, mode := range []AgentMode{AgentModeDefault, AgentModeYolo} {
		var in, out bytes.Buffer
		fmt.Fprintln(&in, `{"id":"h","op":"hello","params":{"protocol":1}}`)
		builtins := []string{"governance.status", "local.scan", "capability.probe", "policy.bundle.verify_and_apply", "policy.check.command", "chat.prepare", "host.resources.status"}
		for _, op := range builtins {
			fmt.Fprintf(&in, `{"id":%q,"op":%q,"params":{}}`+"\n", op, op)
		}
		server := serve.New(&out, serve.Options{HardRules: true, Modules: []serve.Module{a.AgentModule(mode)}})
		if err := server.Serve(context.Background(), &in); err != nil {
			t.Fatal(err)
		}
		refused := map[string]bool{}
		decoder := json.NewDecoder(&out)
		for {
			var reply serve.Response
			if err := decoder.Decode(&reply); err != nil {
				break
			}
			refused[reply.ID] = reply.Error != nil && reply.Error.Code == ErrAgentRefused
			if reply.ID == "h" && !reply.OK {
				t.Fatalf("hello: %+v", reply.Error)
			}
		}
		for _, op := range builtins {
			if !refused[op] {
				t.Errorf("mode %q: %s was not refused", mode, op)
			}
		}
	}
}
