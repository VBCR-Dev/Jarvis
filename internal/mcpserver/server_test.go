package mcpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/Jarvis/internal/app"
	"github.com/bharathvbcr/Manvi/manvi/computer"
	"github.com/bharathvbcr/Manvi/manvi/mcp"
	"github.com/bharathvbcr/Manvi/manvi/serve"
)

type callerFunc func(ctx context.Context, op string, params json.RawMessage) (json.RawMessage, *serve.Error)

func (f callerFunc) Call(ctx context.Context, op string, params json.RawMessage) (json.RawMessage, *serve.Error) {
	return f(ctx, op, params)
}
func (callerFunc) Close() error { return nil }

func testApp(t *testing.T) (*app.App, string) {
	t.Helper()
	root := t.TempDir()
	a, err := app.New(context.Background(), app.Config{Root: root})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.Close() })
	return a, root
}

func appServer(t *testing.T, a *app.App, mode app.AgentMode) *Server {
	t.Helper()
	caller, err := NewAppCaller(context.Background(), a, mode)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = caller.Close() })
	return fakeServer(t, a, mode, caller, 0)
}

func fakeServer(t *testing.T, a *app.App, mode app.AgentMode, caller Caller, query time.Duration) *Server {
	t.Helper()
	s, err := NewServer(ServerConfig{App: a, Caller: caller, Mode: mode, QueryTimeout: query})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func resultCode(t *testing.T, res mcp.CallToolResult) string {
	t.Helper()
	if !res.IsError {
		return ""
	}
	var body struct {
		Code string `json:"code"`
	}
	if err := json.Unmarshal(res.StructuredContent, &body); err != nil {
		t.Fatalf("error result %+v: %v", res, err)
	}
	return body.Code
}

func TestStdioInitializeListAndCall(t *testing.T) {
	a, _ := testApp(t)
	s := appServer(t, a, app.AgentModeDefault)
	input := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26"}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","method":"tools/call","params":{"name":"jarvis.doctor"}}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"jarvis_run_list","arguments":{}}}`,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"jarvis.catalog.list","arguments":null}}`,
		`{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"jarvis_doctor"}}`, // no final newline
	}, "\n")
	var out bytes.Buffer
	if err := s.ServeStdio(context.Background(), strings.NewReader(input), &out); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 5 {
		t.Fatalf("got %d responses, want 5 (none for notifications):\n%s", len(lines), out.String())
	}
	var list struct {
		Result struct {
			Tools []tool `json:"tools"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(lines[1]), &list); err != nil {
		t.Fatal(err)
	}
	listed := map[string]tool{}
	for _, tl := range list.Result.Tools {
		listed[tl.Name] = tl
		if tl.ReadOnly != tl.Annotations.ReadOnlyHint {
			t.Errorf("%s: readOnly %v but readOnlyHint %v", tl.Name, tl.ReadOnly, tl.Annotations.ReadOnlyHint)
		}
	}
	for _, name := range []string{
		"jarvis.frame.get", "jarvis.run.start", "jarvis.run.list", "jarvis.run.get", "jarvis.run.control",
		"jarvis.intervention.list", "jarvis.discovery.start", "jarvis.discovery.get", "jarvis.catalog.list",
		"jarvis.capability.read", "jarvis.doctor",
	} {
		if _, ok := listed[name]; !ok {
			t.Errorf("tools/list lacks %s", name)
		}
	}
	for _, line := range lines[2:] {
		if strings.Contains(line, `"isError":true`) || strings.Contains(line, `"error"`) && !strings.Contains(line, `"result"`) {
			t.Errorf("call failed: %s", line)
		}
	}
}

func TestInitializeNegotiatesVersion(t *testing.T) {
	a, _ := testApp(t)
	s := fakeServer(t, a, app.AgentModeDefault, callerFunc(nil), 0)
	for asked, want := range map[string]string{
		"2024-11-05": "2024-11-05", "2025-03-26": "2025-03-26", "2025-06-18": "2025-06-18", "2025-11-25": "2025-11-25",
		"1999-01-01": mcp.ProtocolVersionLatest, "": mcp.ProtocolVersionLatest,
	} {
		out := s.Handle(context.Background(), []byte(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"`+asked+`"}}`))
		var resp struct {
			Result mcp.InitializeResult `json:"result"`
		}
		if err := json.Unmarshal(out, &resp); err != nil || resp.Result.ProtocolVersion != want {
			t.Errorf("asked %q: %s, want %s", asked, out, want)
		}
	}
}

func TestHandleRejectsMalformedMessages(t *testing.T) {
	a, _ := testApp(t)
	s := fakeServer(t, a, app.AgentModeDefault, callerFunc(func(context.Context, string, json.RawMessage) (json.RawMessage, *serve.Error) {
		t.Error("a malformed message reached the host")
		return nil, nil
	}), 0)
	for raw, code := range map[string]int{
		`{`:  mcp.CodeParseError,
		`[]`: mcp.CodeInvalidRequest,
		`{"jsonrpc":"1.0","id":1,"method":"ping"}`:       mcp.CodeInvalidRequest,
		`{"jsonrpc":"2.0","id":1}`:                       mcp.CodeInvalidRequest,
		`{"jsonrpc":"2.0","id":1,"method":"no/such"}`:    mcp.CodeMethodNotFound,
		`{"jsonrpc":"2.0","id":1,"method":"tools/call"}`: mcp.CodeInvalidParams,
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"jarvis.doctor","arguments":[]}}`: mcp.CodeInvalidParams,
	} {
		var resp rpcResponse
		if err := json.Unmarshal(s.Handle(context.Background(), []byte(raw)), &resp); err != nil || resp.Error == nil || resp.Error.Code != code {
			t.Errorf("%s: %+v (%v), want code %d", raw, resp.Error, err, code)
		}
	}
	for _, raw := range []string{
		`{"jsonrpc":"2.0","method":"tools/call","params":{"name":"jarvis.doctor"}}`,
		`{"jsonrpc":"2.0","id":7,"result":{}}`,
	} {
		if out := s.Handle(context.Background(), []byte(raw)); out != nil {
			t.Errorf("%s was answered: %s", raw, out)
		}
	}
}

func TestServeStdioEndsWithItsContext(t *testing.T) {
	a, _ := testApp(t)
	s := fakeServer(t, a, app.AgentModeDefault, callerFunc(nil), 0)
	in, w := io.Pipe()
	defer w.Close()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.ServeStdio(ctx, in, io.Discard) }()
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("ServeStdio waited for input after its context ended")
	}
}

func TestFrameGetReturnsMetadataAndImage(t *testing.T) {
	a, _ := testApp(t)
	const image = "iVBORw0KGgoAAAA="
	s := fakeServer(t, a, app.AgentModeDefault, callerFunc(func(_ context.Context, op string, _ json.RawMessage) (json.RawMessage, *serve.Error) {
		if op == "jarvis.frame.get" { // a background job
			return json.RawMessage(`{"job_id":"j1","status":"running"}`), nil
		}
		raw, err := json.Marshal(map[string]any{"observation": computer.Observation{
			ID: "obs-42", Epoch: 3,
			Screenshot: &computer.Screenshot{MIMEType: "image/png", Base64: image, Width: 640, Height: 480},
		}})
		if err != nil {
			t.Error(err)
		}
		return json.RawMessage(`{"job_id":"j1","status":"succeeded","result":` + string(raw) + `}`), nil
	}), 0)
	res := s.callTool(context.Background(), "jarvis_frame_get", json.RawMessage(`{"run_id":"r1","observation_id":"obs-42"}`))
	if res.IsError || len(res.Content) != 2 {
		t.Fatalf("frame result = %+v", res)
	}
	if text := res.Content[0]; text.Type != "text" || !strings.Contains(text.Text, `"obs-42"`) || strings.Contains(text.Text, image) || strings.Contains(string(res.StructuredContent), image) {
		t.Fatalf("metadata = %+v", text)
	}
	if got := res.Content[1]; got.Type != "image" || got.MIMEType != "image/png" || got.Data != image {
		t.Fatalf("image = %+v", got)
	}
}

func TestQueryTimeoutBoundsReadOnlyCallsOnly(t *testing.T) {
	a, _ := testApp(t)
	s := fakeServer(t, a, app.AgentModeDefault, callerFunc(func(ctx context.Context, op string, _ json.RawMessage) (json.RawMessage, *serve.Error) {
		wait := 150 * time.Millisecond
		if op == "jarvis.run.list" {
			wait = time.Minute
		}
		select {
		case <-time.After(wait):
			return json.RawMessage(`{}`), nil
		case <-ctx.Done():
			return nil, contextError(ctx, op)
		}
	}), 50*time.Millisecond)
	if code := resultCode(t, s.callTool(context.Background(), "jarvis.run.list", json.RawMessage(`{}`))); code != errTimeout {
		t.Fatalf("stalled read-only call: %q, want %s", code, errTimeout)
	}
	if res := s.callTool(context.Background(), "jarvis.run.control", json.RawMessage(`{"run_id":"r1","control":{"kind":"cancel","epoch":1}}`)); res.IsError {
		t.Fatalf("a control was cut off by the query timeout: %+v", res)
	}
}

func TestServerGatesBeforeTheHost(t *testing.T) {
	a, root := testApp(t)
	private := filepath.Join(root, ".local", "inputs")
	if err := os.MkdirAll(private, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(private, "secret.json"), []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	reached := ""
	host := callerFunc(func(_ context.Context, op string, _ json.RawMessage) (json.RawMessage, *serve.Error) {
		reached = op
		return json.RawMessage(`{}`), nil
	})
	approve := `{"run_id":"r1","control":{"kind":"approve","epoch":1}}`
	for _, tc := range []struct {
		mode         app.AgentMode
		tool, params string
	}{
		{app.AgentModeDefault, "jarvis_run_control", approve},
		{app.AgentModeDefault, "jarvis_capability_read", `{"path":".local/inputs/secret.json"}`},
		{app.AgentModeDefault, "jarvis_inputs_get", `{}`},
		{app.AgentModeDefault, "jarvis.catalog.promote", `{}`},
		{app.AgentModeDefault, "jarvis.run.act", `{}`},
		{app.AgentModeDefault, "jarvis.key.set", `{}`},
		{app.AgentModeDefault, "serve.takeover", `{}`},
		{app.AgentModeDefault, "jarvis.no.such", `{}`},
		{app.AgentModeYolo, "jarvis.inputs.get", `{}`},
		{app.AgentModeYolo, "jarvis_inputs_get", `{}`},
		{app.AgentModeYolo, "serve.takeover", `{}`},
	} {
		if code := resultCode(t, fakeServer(t, a, tc.mode, host, 0).callTool(context.Background(), tc.tool, json.RawMessage(tc.params))); code != app.ErrAgentRefused {
			t.Errorf("%s %q: code %q, want %s", tc.tool, tc.mode, code, app.ErrAgentRefused)
		}
	}
	if reached != "" {
		t.Fatalf("a refused call reached the host as %s", reached)
	}
	if res := fakeServer(t, a, app.AgentModeYolo, host, 0).callTool(context.Background(), "jarvis_run_control", json.RawMessage(approve)); res.IsError || reached != "jarvis.run.control" {
		t.Fatalf("yolo approve: %+v (reached %q)", res, reached)
	}
}

func TestFrameWithoutAScreenshotIsMetadataOnly(t *testing.T) {
	raw, err := json.Marshal(map[string]any{"observation": computer.Observation{ID: "page-1", Surface: computer.DOMFrameSurface("https://bank.example", "main", "Page")}})
	if err != nil {
		t.Fatal(err)
	}
	res := frameResult(raw)
	if res.IsError || len(res.Content) != 1 || !strings.Contains(res.Content[0].Text, `"dom_frame"`) {
		t.Fatalf("frame result = %+v", res)
	}
}
