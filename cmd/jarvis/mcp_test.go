package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/mcp"
	"github.com/bharathvbcr/Manvi/manvi/serve"
)

func shortSocketPath(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "jvs-")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return filepath.Join(dir, "j.sock")
}

func dialAndRequest(t *testing.T, sock string, reqs ...serve.Request) []serve.Response {
	t.Helper()
	conn, err := net.DialTimeout("unix", sock, 2*time.Second)
	if err != nil {
		t.Fatalf("dial %s: %v", sock, err)
	}
	defer func() { _ = conn.Close() }()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	reader := bufio.NewReader(conn)
	out := make([]serve.Response, 0, len(reqs))
	for _, req := range reqs {
		raw, err := json.Marshal(req)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := conn.Write(append(raw, '\n')); err != nil {
			t.Fatalf("write %s: %v", req.Op, err)
		}
		line, err := reader.ReadBytes('\n')
		if err != nil {
			t.Fatalf("read %s: %v", req.Op, err)
		}
		var resp serve.Response
		if err := json.Unmarshal(line, &resp); err != nil {
			t.Fatalf("decode %s: %v (%s)", req.Op, err, line)
		}
		out = append(out, resp)
	}
	return out
}

func TestServeListenUnixSocketStatusTakeoverAndIdleExit(t *testing.T) {
	origShutdown := shutdownGusset
	shutdownGusset = func(time.Duration) error { return nil }
	t.Cleanup(func() { shutdownGusset = origShutdown })

	root := t.TempDir()
	sock := shortSocketPath(t)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var stderr bytes.Buffer
	done := make(chan error, 1)
	go func() {
		opts := &serveFlags{
			rootFlags:   rootFlags{root: root},
			listen:      sock,
			idleExit:    400 * time.Millisecond,
			idleExitSet: true,
		}
		done <- runServe(ctx, opts, nil, bytes.NewReader(nil), io.Discard, &stderr)
	}()

	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Lstat(sock); err == nil {
			conn, dialErr := net.DialTimeout("unix", sock, 100*time.Millisecond)
			if dialErr == nil {
				_ = conn.Close()
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("socket %s never became ready; stderr=%s", sock, stderr.String())
		}
		time.Sleep(15 * time.Millisecond)
	}

	info, err := os.Lstat(sock)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode()&os.ModeSocket == 0 {
		t.Fatalf("%s is not a Unix socket: %v", sock, info.Mode())
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("socket permissions = %04o, want 0600", perm)
	}

	// Client 1 connects, checks serve.status, and holds the controller slot.
	conn1, err := net.DialTimeout("unix", sock, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn1.Close() }()
	_ = conn1.SetDeadline(time.Now().Add(5 * time.Second))
	r1 := bufio.NewReader(conn1)
	send1 := func(id, op string, params string) serve.Response {
		t.Helper()
		raw, _ := json.Marshal(serve.Request{ID: id, Op: op, Params: json.RawMessage(params)})
		if _, err := conn1.Write(append(raw, '\n')); err != nil {
			t.Fatal(err)
		}
		line, err := r1.ReadBytes('\n')
		if err != nil {
			t.Fatal(err)
		}
		var resp serve.Response
		if err := json.Unmarshal(line, &resp); err != nil {
			t.Fatal(err)
		}
		return resp
	}

	if resp := send1("h1", serve.OpHello, `{"protocol":1,"host":"test1"}`); !resp.OK {
		t.Fatalf("client1 hello failed: %+v", resp)
	}
	statusResp := send1("s1", "serve.status", `{}`)
	if !statusResp.OK {
		t.Fatalf("serve.status failed: %+v", statusResp)
	}
	var st serve.ServeStatusResult
	if err := json.Unmarshal(statusResp.Result, &st); err != nil {
		t.Fatal(err)
	}
	if !st.Controller || !st.HasController {
		t.Fatalf("expected client1 to be controller, got %+v", st)
	}

	// Client 2 arrives while client 1 holds control, queries serve.status, then calls serve.takeover.
	resps := dialAndRequest(t, sock,
		serve.Request{ID: "s2", Op: "serve.status", Params: json.RawMessage(`{}`)},
		serve.Request{ID: "t2", Op: "serve.takeover", Params: json.RawMessage(`{}`)},
		serve.Request{ID: "h2", Op: serve.OpHello, Params: json.RawMessage(`{"protocol":1,"host":"test2"}`)},
		serve.Request{ID: "l2", Op: "jarvis.catalog.list", Params: json.RawMessage(`{}`)},
	)
	if !resps[0].OK {
		t.Fatalf("waiting serve.status failed: %+v", resps[0])
	}
	if !resps[1].OK {
		t.Fatalf("serve.takeover failed: %+v", resps[1])
	}
	if !resps[2].OK || !resps[3].OK {
		t.Fatalf("post-takeover calls failed: %+v", resps[2:])
	}
	_ = conn1.Close()

	// With all clients disconnected and no active runs/jobs, the daemon exits cleanly after IdleExit.
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("runServe returned error on idle exit: %v", err)
		}
	case <-time.After(5 * time.Second):
		cancel()
		t.Fatal("daemon did not exit after IdleExit")
	}
}

func TestServeIdleExitWithoutListenIsUsageError(t *testing.T) {
	opts := &serveFlags{
		rootFlags:   rootFlags{root: t.TempDir()},
		idleExit:    time.Minute,
		idleExitSet: true,
	}
	err := runServe(context.Background(), opts, nil, bytes.NewReader(nil), io.Discard, io.Discard)
	if err == nil {
		t.Fatal("expected usage error for --idle-exit without --listen")
	}
	var exit *exitError
	if !strings.Contains(err.Error(), "--idle-exit") {
		t.Fatalf("unexpected error: %v", err)
	}
	_ = exit
}

func TestMCPStdioBridgeOverUnixSocket(t *testing.T) {
	origShutdown := shutdownGusset
	shutdownGusset = func(time.Duration) error { return nil }
	t.Cleanup(func() { shutdownGusset = origShutdown })

	root := t.TempDir()
	sock := shortSocketPath(t)

	daemonCtx, daemonCancel := context.WithCancel(context.Background())
	defer daemonCancel()

	daemonDone := make(chan error, 1)
	go func() {
		opts := &serveFlags{
			rootFlags:   rootFlags{root: root},
			listen:      sock,
			idleExit:    30 * time.Second,
			idleExitSet: true,
		}
		daemonDone <- runServe(daemonCtx, opts, nil, bytes.NewReader(nil), io.Discard, io.Discard)
	}()

	deadline := time.Now().Add(5 * time.Second)
	for {
		conn, err := net.DialTimeout("unix", sock, 100*time.Millisecond)
		if err == nil {
			_ = conn.Close()
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("daemon socket %s did not start", sock)
		}
		time.Sleep(15 * time.Millisecond)
	}

	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	var mcpStderr bytes.Buffer

	mcpDone := make(chan error, 1)
	go func() {
		opts := &mcpFlags{
			rootFlags: rootFlags{root: root},
			socket:    sock,
			idleExit:  30 * time.Second,
		}
		mcpDone <- runMCP(context.Background(), opts, nil, inR, outW, &mcpStderr)
		_ = outW.Close()
	}()

	reader := bufio.NewReader(outR)
	send := func(frame string) map[string]any {
		t.Helper()
		if _, err := io.WriteString(inW, frame+"\n"); err != nil {
			t.Fatal(err)
		}
		line, err := reader.ReadBytes('\n')
		if err != nil {
			t.Fatalf("read MCP response for %s: %v (stderr=%s)", frame, err, mcpStderr.String())
		}
		var resp map[string]any
		if err := json.Unmarshal(line, &resp); err != nil {
			t.Fatalf("stdout emitted non-JSON-RPC line %q: %v", string(line), err)
		}
		return resp
	}

	// 1. Initialize handshake (2025-11-25)
	initResp := send(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"test","version":"1.0"}}}`)
	initResult := initResp["result"].(map[string]any)
	if initResult["protocolVersion"] != mcp.ProtocolVersionLatest {
		t.Fatalf("negotiated protocolVersion = %v, want %s", initResult["protocolVersion"], mcp.ProtocolVersionLatest)
	}

	// 2. Notification (no response expected)
	if _, err := io.WriteString(inW, `{"jsonrpc":"2.0","method":"notifications/initialized"}`+"\n"); err != nil {
		t.Fatal(err)
	}

	// 3. tools/list
	listResp := send(`{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}`)
	listResult := listResp["result"].(map[string]any)
	rawTools := listResult["tools"].([]any)
	toolNames := map[string]bool{}
	for _, item := range rawTools {
		tool := item.(map[string]any)
		toolNames[tool["name"].(string)] = true
	}
	for _, want := range []string{"jarvis.catalog.list", "jarvis.run.get", "jarvis.run.list", "jarvis.run.control"} {
		if !toolNames[want] {
			t.Fatalf("tools/list missing %s", want)
		}
	}
	for _, forbidden := range []string{"jarvis.inputs.get", "jarvis.catalog.promote", "jarvis.run.act"} {
		if toolNames[forbidden] {
			t.Fatalf("tools/list in default mode must not advertise %s", forbidden)
		}
	}

	// 4. Call jarvis.catalog.list over the Unix-socket daemon
	catResp := send(`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"jarvis.catalog.list","arguments":{}}}`)
	catResult := catResp["result"].(map[string]any)
	if isErr, _ := catResult["isError"].(bool); isErr {
		t.Fatalf("jarvis.catalog.list returned error: %+v", catResult)
	}

	// 5. Call jarvis.run.get for an unknown run_id -> reaches daemon (not refused as process-scoped!)
	runResp := send(`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"jarvis.run.get","arguments":{"run_id":"missing-run"}}}`)
	runResult := runResp["result"].(map[string]any)
	if isErr, _ := runResult["isError"].(bool); !isErr {
		t.Fatalf("expected error for missing run_id, got %+v", runResult)
	}
	runStruct := runResult["structuredContent"].(map[string]any)
	if runStruct["code"] == "E_PROCESS_SCOPED" || runStruct["code"] == "E_AGENT_REFUSED" {
		t.Fatalf("jarvis.run.get should reach daemon, not be refused by agent gate: %+v", runStruct)
	}

	// 6. OpHumanOnly refusal: jarvis.catalog.promote
	promoteResp := send(`{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"jarvis.catalog.promote","arguments":{"id":"x","revision":"1"}}}`)
	promoteResult := promoteResp["result"].(map[string]any)
	if isErr, _ := promoteResult["isError"].(bool); !isErr {
		t.Fatalf("expected OpHumanOnly refusal for jarvis.catalog.promote, got %+v", promoteResult)
	}
	if promoteResult["structuredContent"].(map[string]any)["code"] != "E_AGENT_REFUSED" {
		t.Fatalf("expected E_AGENT_REFUSED, got %+v", promoteResult["structuredContent"])
	}

	// 7. Non-safe jarvis.run.control refusal
	approveResp := send(`{"jsonrpc":"2.0","id":6,"method":"tools/call","params":{"name":"jarvis.run.control","arguments":{"run_id":"r1","control":{"kind":"approve","epoch":1}}}}`)
	approveResult := approveResp["result"].(map[string]any)
	if isErr, _ := approveResult["isError"].(bool); !isErr {
		t.Fatalf("expected refusal for jarvis.run.control approve, got %+v", approveResult)
	}
	if approveResult["structuredContent"].(map[string]any)["code"] != "E_AGENT_REFUSED" {
		t.Fatalf("expected E_AGENT_REFUSED, got %+v", approveResult["structuredContent"])
	}

	// 8. jarvis.inputs.get refusal
	secretResp := send(`{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"jarvis.inputs.get","arguments":{"application":"vani","key":"email"}}}`)
	secretResult := secretResp["result"].(map[string]any)
	if isErr, _ := secretResult["isError"].(bool); !isErr {
		t.Fatalf("expected refusal for jarvis.inputs.get, got %+v", secretResult)
	}
	if secretResult["structuredContent"].(map[string]any)["code"] != "E_AGENT_REFUSED" {
		t.Fatalf("expected E_AGENT_REFUSED, got %+v", secretResult["structuredContent"])
	}

	_ = inW.Close()
	if err := <-mcpDone; err != nil {
		t.Fatalf("runMCP error: %v", err)
	}
	daemonCancel()
	<-daemonDone
}
