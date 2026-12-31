package mcp

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/Jarvis/internal/app"
	"github.com/bharathvbcr/Manvi/manvi/computer"
	"github.com/bharathvbcr/Manvi/manvi/serve"
)

func TestStdioInitializeListAndCall(t *testing.T) {
	root := t.TempDir()
	capPath := filepath.Join(root, "cap.json")
	capJSON := `{
		"schema_version": 1,
		"id": "demo.read",
		"version": "1",
		"targets": {"main": {"name": "Main", "role": "window"}},
		"steps": []
	}`
	if err := os.WriteFile(capPath, []byte(capJSON), 0o600); err != nil {
		t.Fatal(err)
	}

	bridge, err := NewBridge(BridgeConfig{Root: root})
	if err != nil {
		t.Fatal(err)
	}
	defer bridge.Close()

	srv := NewServer(bridge)
	input := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","clientInfo":{"name":"test","version":"1.0"}}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"jarvis_run_list","arguments":{}}}`,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"jarvis_catalog_list","arguments":{}}}`,
		`{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"jarvis_doctor","arguments":{}}}`,
	}, "\n") + "\n"

	var out bytes.Buffer
	if err := srv.ServeStdio(context.Background(), strings.NewReader(input), &out); err != nil {
		t.Fatalf("ServeStdio: %v", err)
	}

	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	// Notification produces no output -> expect 5 responses for IDs 1..5.
	if len(lines) != 5 {
		t.Fatalf("got %d response lines, want 5:\n%s", len(lines), out.String())
	}

	// Verify initialize response.
	var initResp struct {
		ID     int `json:"id"`
		Result struct {
			ProtocolVersion string `json:"protocolVersion"`
			ServerInfo      struct {
				Name string `json:"name"`
			} `json:"serverInfo"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(lines[0]), &initResp); err != nil {
		t.Fatalf("decode initialize: %v", err)
	}
	if initResp.ID != 1 || initResp.Result.ServerInfo.Name != "jarvis" {
		t.Fatalf("unexpected initialize response: %s", lines[0])
	}

	// Verify tools/list exposes all 11 curated tools.
	var listResp struct {
		ID     int `json:"id"`
		Result struct {
			Tools []Tool `json:"tools"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(lines[1]), &listResp); err != nil {
		t.Fatalf("decode tools/list: %v", err)
	}
	wantTools := []string{
		"jarvis_frame_get",
		"jarvis_run_start",
		"jarvis_run_list",
		"jarvis_run_get",
		"jarvis_run_control",
		"jarvis_intervention_list",
		"jarvis_discovery_start",
		"jarvis_discovery_get",
		"jarvis_catalog_list",
		"jarvis_capability_read",
		"jarvis_doctor",
	}
	if len(listResp.Result.Tools) != len(wantTools) {
		t.Fatalf("got %d tools, want %d", len(listResp.Result.Tools), len(wantTools))
	}
	gotSet := map[string]bool{}
	for _, tool := range listResp.Result.Tools {
		gotSet[tool.Name] = true
		if !json.Valid(tool.InputSchema) {
			t.Errorf("tool %s has invalid JSON schema", tool.Name)
		}
	}
	for _, name := range wantTools {
		if !gotSet[name] {
			t.Errorf("tools/list missing expected tool %q", name)
		}
	}

	// Verify jarvis_run_list succeeded without E_PROCESS_SCOPED in fallback mode.
	var runListResp struct {
		ID     int            `json:"id"`
		Result ToolCallResult `json:"result"`
	}
	if err := json.Unmarshal([]byte(lines[2]), &runListResp); err != nil {
		t.Fatalf("decode jarvis_run_list: %v", err)
	}
	if runListResp.Result.IsError {
		t.Fatalf("jarvis_run_list failed in fallback mode: %+v", runListResp.Result)
	}
}

func TestHTTPBearerAuthAndLoopbackValidation(t *testing.T) {
	for _, bad := range []string{
		"0.0.0.0:8766",
		":8766",
		"[::]:8766",
		"[::1]:8766",
		"localhost:8766",
		"192.168.1.10:8766",
		"not-an-addr",
		"127.0.0.1:99999",
	} {
		if err := ValidateLoopbackAddr(bad); err == nil {
			t.Errorf("ValidateLoopbackAddr(%q) succeeded, want error", bad)
		}
	}
	for _, good := range []string{"127.0.0.1:8766", "127.0.0.1:0"} {
		if err := ValidateLoopbackAddr(good); err != nil {
			t.Errorf("ValidateLoopbackAddr(%q) failed: %v", good, err)
		}
	}

	bridge, err := NewBridge(BridgeConfig{Root: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer bridge.Close()

	const secret = "test-bearer-token-0123456789abcdef"
	handler := NewHTTPHandler(NewServer(bridge), secret)
	ts := httptest.NewServer(handler)
	defer ts.Close()

	body := `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`

	// Missing Authorization header -> 401 with WWW-Authenticate: Bearer.
	resp, err := http.Post(ts.URL+"/mcp", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("missing auth: got %d, want 401", resp.StatusCode)
	}
	if got := resp.Header.Get("WWW-Authenticate"); got != "Bearer" {
		t.Fatalf("missing auth: WWW-Authenticate=%q, want Bearer", got)
	}

	// Wrong Bearer token -> 401 with WWW-Authenticate: Bearer.
	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/mcp", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer wrong-token")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("wrong auth: got %d, want 401", resp.StatusCode)
	}
	if got := resp.Header.Get("WWW-Authenticate"); got != "Bearer" {
		t.Fatalf("wrong auth: WWW-Authenticate=%q, want Bearer", got)
	}

	// Valid Bearer token -> 200 OK with JSON-RPC result.
	req, _ = http.NewRequest(http.MethodPost, ts.URL+"/mcp", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+secret)
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("valid auth: got %d, want 200", resp.StatusCode)
	}
	var rpc struct {
		Result struct {
			Tools []Tool `json:"tools"`
		} `json:"result"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&rpc); err != nil {
		t.Fatalf("decode HTTP response: %v", err)
	}
	if len(rpc.Result.Tools) != 11 {
		t.Fatalf("got %d tools over HTTP, want 11", len(rpc.Result.Tools))
	}

	// Notification with valid Bearer token -> 202 Accepted.
	notif, _ := http.NewRequest(http.MethodPost, ts.URL+"/mcp", strings.NewReader(`{"jsonrpc":"2.0","method":"notifications/initialized"}`))
	notif.Header.Set("Authorization", "Bearer "+secret)
	resp2, err := http.DefaultClient.Do(notif)
	if err != nil {
		t.Fatal(err)
	}
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusAccepted {
		t.Fatalf("notification: got %d, want 202", resp2.StatusCode)
	}
}

func TestControlChannelPermissionsAuthBridgeAndCleanup(t *testing.T) {
	root := t.TempDir()
	a, err := app.New(context.Background(), app.Config{Root: root})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()

	ctrl, err := StartControlServer(context.Background(), root, a)
	if err != nil {
		t.Fatalf("StartControlServer: %v", err)
	}

	// Verify owner-only permissions on POSIX.
	if runtime.GOOS != "windows" {
		dirInfo, err := os.Stat(ControlDir(root))
		if err != nil {
			t.Fatal(err)
		}
		if perm := dirInfo.Mode().Perm(); perm != 0o700 {
			t.Fatalf("control dir perm = %o, want 0700", perm)
		}
		tokInfo, err := os.Stat(ControlTokenPath(root))
		if err != nil {
			t.Fatal(err)
		}
		if perm := tokInfo.Mode().Perm(); perm != 0o600 {
			t.Fatalf("token file perm = %o, want 0600", perm)
		}
		sockInfo, err := os.Stat(ControlSocketPath(root))
		if err != nil {
			t.Fatal(err)
		}
		if perm := sockInfo.Mode().Perm(); perm != 0o600 {
			t.Fatalf("socket perm = %o, want 0600", perm)
		}
	}

	// Reject missing or wrong control token.
	for name, tok := range map[string]string{"missing": "", "wrong": "deadbeef"} {
		t.Run("token/"+name, func(t *testing.T) {
			resp, connected, err := sendControlRequest(context.Background(), root, tok, controlRequest{
				Op:     "jarvis.run.list",
				Params: json.RawMessage(`{}`),
			})
			if err != nil || !connected {
				t.Fatalf("sendControlRequest(%s): connected=%v err=%v", name, connected, err)
			}
			if resp.OK || resp.Error == nil || resp.Error.Code != ErrUnauthorized {
				t.Fatalf("sendControlRequest(%s): got %+v, want %s", name, resp, ErrUnauthorized)
			}
		})
	}

	// Valid bridge call goes over the live control channel (fallback never created).
	bridge, err := NewBridge(BridgeConfig{Root: root})
	if err != nil {
		t.Fatal(err)
	}
	defer bridge.Close()

	res, srvErr, err := bridge.Call(context.Background(), "jarvis.run.list", json.RawMessage(`{}`), true)
	if err != nil || srvErr != nil {
		t.Fatalf("bridge.Call over live control: srvErr=%+v err=%v", srvErr, err)
	}
	if len(res) == 0 {
		t.Fatal("empty result from live control channel")
	}
	if bridge.FallbackApp() != nil {
		t.Fatal("bridge created fallback App even though live control server was running")
	}

	// Closing ControlServer removes socket/endpoint and token cleanly.
	if err := ctrl.Close(); err != nil {
		t.Fatalf("ctrl.Close: %v", err)
	}
	if _, err := os.Stat(ControlTokenPath(root)); !os.IsNotExist(err) {
		t.Fatalf("token file still exists after Close: %v", err)
	}
	if runtime.GOOS != "windows" {
		if _, err := os.Stat(ControlSocketPath(root)); !os.IsNotExist(err) {
			t.Fatalf("socket file still exists after Close: %v", err)
		}
	}

	// After host stops, Bridge falls back to in-process app.App seamlessly.
	res, srvErr, err = bridge.Call(context.Background(), "jarvis.run.list", json.RawMessage(`{}`), true)
	if err != nil || srvErr != nil || len(res) == 0 {
		t.Fatalf("fallback bridge.Call failed: res=%s srvErr=%+v err=%v", res, srvErr, err)
	}
	if bridge.FallbackApp() == nil {
		t.Fatal("expected bridge to create in-process fallback App after host stopped")
	}
}

func TestFrameGetReturnsMetadataAndImageAndReadOnlyTimeout(t *testing.T) {
	root := t.TempDir()
	a, err := app.New(context.Background(), app.Config{Root: root})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()

	ctrl, err := StartControlServer(context.Background(), root, a)
	if err != nil {
		t.Fatal(err)
	}
	defer ctrl.Close()

	pngBytes := []byte("\x89PNG\r\n\x1a\nfake-png-payload")
	pngB64 := base64.StdEncoding.EncodeToString(pngBytes)

	ctrl.onDispatch = func(ctx context.Context, op string, params json.RawMessage, mode app.AgentMode) (json.RawMessage, *serve.Error) {
		switch op {
		case "jarvis.frame.get":
			obs := computer.Observation{
				ID:               "obs-42",
				Epoch:            3,
				CapturedAtMillis: 12345,
				Complete:         true,
				Screenshot: computer.Screenshot{
					MIMEType: "image/png",
					Base64:   pngB64,
					Width:    640,
					Height:   480,
				},
			}
			b, _ := json.Marshal(struct {
				Observation computer.Observation `json:"observation"`
			}{Observation: obs})
			return b, nil

		case "jarvis.run.list":
			// Simulate a stalled host for read-only timeout test.
			select {
			case <-time.After(2 * time.Second):
				return json.RawMessage(`{"runs":[]}`), nil
			case <-ctx.Done():
				return nil, &serve.Error{Code: "E_TIMEOUT", Message: "cancelled"}
			}

		case "jarvis.run.control":
			// Mutating call takes longer than QueryTimeout; must NOT be cut off by QueryTimeout.
			time.Sleep(150 * time.Millisecond)
			return json.RawMessage(`{}`), nil
		}
		return dispatchAppOp(ctx, a, op, params, mode)
	}

	bridge, err := NewBridge(BridgeConfig{
		Root:         root,
		QueryTimeout: 80 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer bridge.Close()

	srv := NewServer(bridge)

	// 1. jarvis_frame_get returns text metadata (without base64) + image block.
	frameRes := srv.callTool(context.Background(), "jarvis_frame_get", json.RawMessage(`{"run_id":"r1","observation_id":"obs-42"}`))
	if frameRes.IsError {
		t.Fatalf("jarvis_frame_get returned error: %+v", frameRes)
	}
	if len(frameRes.Content) != 2 {
		t.Fatalf("expected 2 content blocks (text + image), got %d: %+v", len(frameRes.Content), frameRes.Content)
	}
	if frameRes.Content[0].Type != "text" || !strings.Contains(frameRes.Content[0].Text, `"obs-42"`) {
		t.Fatalf("block 0 should be metadata JSON text, got %+v", frameRes.Content[0])
	}
	if strings.Contains(frameRes.Content[0].Text, pngB64) {
		t.Fatalf("block 0 metadata should strip base64 image payload")
	}
	if frameRes.Content[1].Type != "image" || frameRes.Content[1].MIMEType != "image/png" || frameRes.Content[1].Data != pngB64 {
		t.Fatalf("block 1 should be PNG image content, got %+v", frameRes.Content[1])
	}

	// 2. Read-only query times out when host stalls.
	stalled := srv.callTool(context.Background(), "jarvis_run_list", json.RawMessage(`{}`))
	if !stalled.IsError || !strings.Contains(stalled.Content[0].Text, "E_TIMEOUT") {
		t.Fatalf("expected E_TIMEOUT on stalled read-only query, got %+v", stalled)
	}

	// 3. Mutating control call is NOT bounded by read-only QueryTimeout.
	mutRes := srv.callTool(context.Background(), "jarvis_run_control", json.RawMessage(`{"run_id":"r1","control":{"kind":"cancel","epoch":1}}`))
	if mutRes.IsError {
		t.Fatalf("mutating call should not be cut off by read-only QueryTimeout, got %+v", mutRes)
	}
}

func TestSecurityBoundariesAndYoloControl(t *testing.T) {
	root := t.TempDir()
	privateDir := filepath.Join(root, ".local", "inputs")
	if err := os.MkdirAll(privateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(privateDir, "secret.json"), []byte(`{"pin":"1234"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	// Default mode bridge.
	defaultBridge, err := NewBridge(BridgeConfig{Root: root, Mode: app.AgentModeDefault})
	if err != nil {
		t.Fatal(err)
	}
	defer defaultBridge.Close()
	defaultSrv := NewServer(defaultBridge)

	// Non-safe control (approve) is refused in default mode before execution.
	res := defaultSrv.callTool(context.Background(), "jarvis_run_control", json.RawMessage(`{"run_id":"r1","control":{"kind":"approve","epoch":1}}`))
	if !res.IsError || !strings.Contains(res.Content[0].Text, app.ErrAgentRefused) {
		t.Fatalf("approve in default mode: got %+v, want E_AGENT_REFUSED", res)
	}

	// .local/ path is refused on jarvis_capability_read.
	res = defaultSrv.callTool(context.Background(), "jarvis_capability_read", json.RawMessage(`{"path":".local/inputs/secret.json"}`))
	if !res.IsError || !strings.Contains(res.Content[0].Text, app.ErrAgentRefused) {
		t.Fatalf(".local path read: got %+v, want E_AGENT_REFUSED", res)
	}

	// Unexposed human-only / secret tools are refused.
	res = defaultSrv.callTool(context.Background(), "jarvis_inputs_get", json.RawMessage(`{}`))
	if !res.IsError || !strings.Contains(res.Content[0].Text, app.ErrAgentRefused) {
		t.Fatalf("jarvis_inputs_get: got %+v, want E_AGENT_REFUSED", res)
	}

	// Direct bridge call for OpHumanOnly and jarvis.inputs.get are refused.
	for _, op := range []string{"jarvis.inputs.get", "jarvis.catalog.promote", "jarvis.run.act", "jarvis.key.set"} {
		_, srvErr, err := defaultBridge.Call(context.Background(), op, json.RawMessage(`{}`), false)
		if err != nil || srvErr == nil || srvErr.Code != app.ErrAgentRefused {
			t.Fatalf("defaultBridge.Call(%s): srvErr=%+v err=%v, want E_AGENT_REFUSED", op, srvErr, err)
		}
	}

	// Yolo mode: jarvis.inputs.get STILL refused, while approve passes admission
	// (and reaches App.Control, which reports "unknown run" rather than E_AGENT_REFUSED).
	yoloBridge, err := NewBridge(BridgeConfig{Root: root, Mode: app.AgentModeYolo})
	if err != nil {
		t.Fatal(err)
	}
	defer yoloBridge.Close()
	yoloSrv := NewServer(yoloBridge)

	_, srvErr, err := yoloBridge.Call(context.Background(), "jarvis.inputs.get", json.RawMessage(`{}`), false)
	if err != nil || srvErr == nil || srvErr.Code != app.ErrAgentRefused {
		t.Fatalf("yolo jarvis.inputs.get: srvErr=%+v err=%v, want E_AGENT_REFUSED", srvErr, err)
	}

	res = yoloSrv.callTool(context.Background(), "jarvis_run_control", json.RawMessage(`{"run_id":"missing","control":{"kind":"approve","epoch":1}}`))
	if !res.IsError || strings.Contains(res.Content[0].Text, app.ErrAgentRefused) {
		t.Fatalf("yolo approve should pass admission gate and fail on missing run, got %+v", res)
	}
	if !strings.Contains(res.Content[0].Text, "unknown run") {
		t.Fatalf("yolo approve expected unknown run error, got %+v", res)
	}
}

func TestYoloRunAttributionViaBridgeAndControlServer(t *testing.T) {
	// Verify that when a discovery run is started in yolo mode through a live
	// ControlServer (whose host App has Operator == ""), the run view and
	// operator.json both record operator: "agent".
	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	// Copy profiles/ and policies/ so a.profile("north") resolves inside our temp root.
	for _, dir := range []string{"profiles", "policies"} {
		if err := os.CopyFS(filepath.Join(root, dir), os.DirFS(filepath.Join(repoRoot, dir))); err != nil {
			t.Fatalf("copy %s: %v", dir, err)
		}
	}

	hostApp, err := app.New(context.Background(), app.Config{
		Root:   root,
		Broker: filepath.Join(root, "missing-broker"),
		Bank:   filepath.Join(root, "missing-bank"),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer hostApp.Close()

	ctrl, err := StartControlServer(context.Background(), root, hostApp)
	if err != nil {
		t.Fatal(err)
	}
	defer ctrl.Close()

	yoloBridge, err := NewBridge(BridgeConfig{Root: root, Mode: app.AgentModeYolo})
	if err != nil {
		t.Fatal(err)
	}
	defer yoloBridge.Close()

	res, srvErr, err := yoloBridge.Call(context.Background(), "jarvis.discovery.start", json.RawMessage(`{
		"tenant": "north",
		"task": "check balance",
		"provider": "fixture"
	}`), false)
	if err != nil || srvErr != nil {
		t.Fatalf("yolo discovery.start over control server: srvErr=%+v err=%v", srvErr, err)
	}
	var started struct {
		RunID string `json:"run_id"`
	}
	if err := json.Unmarshal(res, &started); err != nil || started.RunID == "" {
		t.Fatalf("unexpected start response: %s (%v)", res, err)
	}

	// Poll until finished (will fail quickly because broker is missing, after
	// writing operator.json).
	var view app.RunView
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		v, getErr := hostApp.Get(started.RunID)
		if getErr != nil {
			t.Fatalf("hostApp.Get: %v", getErr)
		}
		view = v
		if view.Finished {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if view.Operator != app.OperatorAgent {
		t.Fatalf("RunView.Operator = %q, want %q", view.Operator, app.OperatorAgent)
	}
	rawSidecar, err := os.ReadFile(filepath.Join(view.EvidenceDir, "operator.json"))
	if err != nil {
		t.Fatalf("read operator.json: %v", err)
	}
	var sidecar struct {
		SchemaVersion  int    `json:"schema_version"`
		Operator       string `json:"operator"`
		Mode           string `json:"mode"`
		HumanQualified bool   `json:"human_qualified"`
	}
	if err := json.Unmarshal(rawSidecar, &sidecar); err != nil {
		t.Fatalf("decode operator.json: %v", err)
	}
	if sidecar.Operator != app.OperatorAgent || sidecar.Mode != "yolo" || sidecar.HumanQualified {
		t.Fatalf("unexpected operator.json: %+v", sidecar)
	}
}
