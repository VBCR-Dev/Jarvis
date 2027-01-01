package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/Jarvis/internal/app"
	"github.com/bharathvbcr/Jarvis/internal/mcpserver"
	"github.com/bharathvbcr/Manvi/manvi/mcp"
	"github.com/bharathvbcr/Manvi/manvi/serve"
)

func shortSocketPath(t *testing.T) string {
	t.Helper()
	// The system's own folder can be too long for a socket address on macOS;
	// Windows has no /tmp.
	base := "/tmp"
	if runtime.GOOS == "windows" {
		base = os.TempDir()
	}
	dir, err := os.MkdirTemp(base, "jvs-")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return filepath.Join(dir, "j.sock")
}

// dialAndRequest sends reqs over one connection. A host may not have noticed yet
// that the client before it left, so, like mcpserver's caller, it reconnects
// while the host says so.
func dialAndRequest(t *testing.T, sock string, reqs ...serve.Request) []serve.Response {
	t.Helper()
	busy := func(r serve.Response) bool {
		return r.Error != nil && r.Error.Code == serve.ErrControllerBusy && r.Error.Retryable
	}
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		out := requestOnce(t, sock, reqs...)
		if !slices.ContainsFunc(out, busy) || time.Now().After(deadline) {
			return out
		}
	}
}

func requestOnce(t *testing.T, sock string, reqs ...serve.Request) []serve.Response {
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
	if !mcpserver.SocketsSupported() {
		t.Skip("needs authenticated unix sockets")
	}
	origShutdown := shutdownGusset
	shutdownGusset = func(time.Duration) error { return nil }
	t.Cleanup(func() { shutdownGusset = origShutdown })

	root := t.TempDir()
	sock := shortSocketPath(t)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var stderr lockedBuffer
	done := make(chan error, 1)
	exited := make(chan struct{})
	// The host reads shutdownGusset as it exits, so wait before restoring it.
	t.Cleanup(func() { cancel(); <-exited })
	go func() {
		defer close(exited)
		opts := &serveFlags{
			rootFlags:   rootFlags{root: root},
			listen:      sock,
			idleExit:    400 * time.Millisecond,
			idleExitSet: true,
		}
		done <- runServe(ctx, opts, nil, bytes.NewReader(nil), io.Discard, &stderr)
	}()

	// The connection that finds the socket ready is client 1. Probing with one
	// and dialing another would race the host's notice that the first left.
	var conn1 net.Conn
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Lstat(sock); err == nil {
			conn, dialErr := net.DialTimeout("unix", sock, 100*time.Millisecond)
			if dialErr == nil {
				conn1 = conn
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("socket %s never became ready; stderr=%s", sock, stderr.String())
		}
		time.Sleep(15 * time.Millisecond)
	}

	defer func() { _ = conn1.Close() }()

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

	// Client 1 checks serve.status and holds the controller slot.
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
	if exitCode(err) != exitUsage || !strings.Contains(err.Error(), "--idle-exit") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestMCPStdioBridgeOverUnixSocket(t *testing.T) {
	if !mcpserver.SocketsSupported() {
		t.Skip("needs authenticated unix sockets")
	}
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
	var mcpStderr lockedBuffer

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

	// An underscore name, for clients that allow no dots in one.
	aliasResp := send(`{"jsonrpc":"2.0","id":41,"method":"tools/call","params":{"name":"jarvis_run_list","arguments":{}}}`)
	if isErr, _ := aliasResp["result"].(map[string]any)["isError"].(bool); isErr {
		t.Fatalf("jarvis_run_list: %+v", aliasResp)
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

// TestMain also runs this binary as jarvis, so a test can have `jarvis mcp` start
// a real daemon, and keeps the default agent sockets of the tests out of the
// user's own directory.
func TestMain(m *testing.M) {
	if os.Getenv("JARVIS_TEST_AS_CLI") == "1" {
		main()
		return
	}
	dir, err := os.MkdirTemp("", "jt-")
	if err != nil {
		panic(err)
	}
	if err := errors.Join(os.Setenv("TMPDIR", dir), os.Unsetenv("JARVIS_AGENT_MODE"), os.Unsetenv(mcpserver.SocketEnv)); err != nil {
		panic(err)
	}
	code := m.Run()
	_ = os.RemoveAll(dir)
	os.Exit(code)
}

func callJarvis(t *testing.T, args []string, messages ...string) []string {
	t.Helper()
	var stdout, stderr lockedBuffer
	if err := runArgs(append([]string{"mcp"}, args...), strings.NewReader(strings.Join(messages, "\n")+"\n"), &stdout, &stderr); err != nil {
		t.Fatalf("jarvis mcp: %v (stderr: %s)", err, stderr.String())
	}
	return strings.Split(strings.TrimSpace(stdout.String()), "\n")
}

const runListCall = `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"jarvis.run.list"}}`

func TestMCPStartsADaemonThatOutlivesIt(t *testing.T) {
	if !mcpserver.SocketsSupported() {
		t.Skip("needs authenticated unix sockets")
	}
	t.Setenv("JARVIS_TEST_AS_CLI", "1")
	t.Setenv("JARVIS_LOG_DIR", t.TempDir())
	root, sock := t.TempDir(), shortSocketPath(t)
	args := []string{"--root", root, "--socket", sock, "--idle-exit", "2s"}
	status := func() serve.ServeStatusResult {
		t.Helper()
		resp := dialAndRequest(t, sock, serve.Request{ID: "s", Op: "serve.status", Params: json.RawMessage(`{}`)})[0]
		var st serve.ServeStatusResult
		if err := json.Unmarshal(resp.Result, &st); err != nil || !resp.OK {
			t.Fatalf("serve.status: %+v (%v)", resp, err)
		}
		return st
	}
	if out := callJarvis(t, args, runListCall); len(out) != 1 || strings.Contains(out[0], "isError") {
		t.Fatalf("first call: %q", out)
	}
	first := status()
	if out := callJarvis(t, args, runListCall); len(out) != 1 || strings.Contains(out[0], "isError") {
		t.Fatalf("second call: %q", out)
	}
	if again := status(); again.OwnerID != first.OwnerID {
		t.Fatalf("the second client got another daemon: %s then %s", first.OwnerID, again.OwnerID)
	}
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		if _, err := os.Lstat(sock); errors.Is(err, os.ErrNotExist) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the daemon did not exit when idle")
		}
	}
}

// The workbench's own stdio host is the one an agent on that root reaches.
func TestMCPReachesAStdioHost(t *testing.T) {
	if !mcpserver.SocketsSupported() {
		t.Skip("needs authenticated unix sockets")
	}
	origShutdown := shutdownGusset
	shutdownGusset = func(time.Duration) error { return nil }
	t.Cleanup(func() { shutdownGusset = origShutdown })
	root := t.TempDir()
	sock, err := mcpserver.AgentSocketPath("", root, app.AgentModeDefault)
	if err != nil {
		t.Fatal(err)
	}
	in, w := io.Pipe()
	var stderr lockedBuffer
	done := make(chan error, 1)
	go func() {
		done <- runServe(context.Background(), &serveFlags{rootFlags: rootFlags{root: root}}, nil, in, io.Discard, &stderr)
	}()
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if _, err := os.Lstat(sock); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("no agent socket at %s: %s", sock, stderr.String())
		}
	}
	// JARVIS_TEST_AS_CLI is unset: a daemon started here would be this test
	// binary refusing serve's flags, and the call would fail.
	if out := callJarvis(t, []string{"--root", root}, runListCall); len(out) != 1 || strings.Contains(out[0], "isError") {
		t.Fatalf("call: %q (host: %s)", out, stderr.String())
	}
	// The person's plane is ungated; the agents' socket on the same App is not.
	resps := dialAndRequest(t, sock,
		serve.Request{ID: "h", Op: serve.OpHello, Params: json.RawMessage(`{"protocol":1,"host":"t"}`)},
		serve.Request{ID: "p", Op: "jarvis.catalog.promote", Params: json.RawMessage(`{}`)})
	if resps[1].OK || resps[1].Error.Code != app.ErrAgentRefused {
		t.Fatalf("promote over the agent socket: %+v", resps[1])
	}
	_ = w.Close()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(sock); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the agent socket outlived its host: %v", err)
	}
}

func TestMCPHTTPServesTheGateway(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	token := filepath.Join(t.TempDir(), "mcp.token")
	var stderr lockedBuffer
	done := make(chan error, 1)
	go func() {
		done <- runMCP(ctx, &mcpFlags{rootFlags: rootFlags{root: t.TempDir()}, idleExit: time.Minute, http: "127.0.0.1:0", tokenFile: token}, nil, strings.NewReader(""), io.Discard, &stderr)
	}()
	for deadline := time.Now().Add(5 * time.Second); !strings.Contains(stderr.String(), "listening on"); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("gateway did not start: %s", stderr.String())
		}
	}
	raw, err := os.ReadFile(token)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(stderr.String(), strings.TrimSpace(string(raw))) {
		t.Fatal("the bearer token is in the log")
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(token); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("token file outlived the gateway: %v", err)
	}
}

// Manvi's own loader reads the manifest, so a change it would skip fails here.
func TestPluginManifestIsWhatManviLoads(t *testing.T) {
	plugins, skipped, err := mcp.DiscoverPlugins(filepath.Join("..", "..", "plugins"))
	if err != nil || len(skipped) != 0 {
		t.Fatalf("skipped %+v, err %v", skipped, err)
	}
	var servers []mcp.ServerConfig
	for _, p := range plugins {
		// plugin.json only describes the plugin; mcp.json has what to run.
		if cfg, err := p.ToServerConfig(); err == nil {
			servers = append(servers, cfg)
		}
	}
	if len(servers) != 1 {
		t.Fatalf("servers = %+v", servers)
	}
	server := servers[0]
	if server.Name != "jarvis" || server.Command != "jarvis" || !slices.Equal(server.Args, []string{"mcp"}) || filepath.Base(server.Cwd) != "jarvis" {
		t.Fatalf("server = %+v", server)
	}
	for _, wantVar := range []string{"JARVIS_AGENT_MODE", "JARVIS_MCP_SOCKET", "JARVIS_STATE_DIR", "GEMINI_API_KEY", "OPENAI_API_KEY", "ANTHROPIC_API_KEY"} {
		if !slices.Contains(server.EnvPassthrough, wantVar) {
			t.Fatalf("plugins/jarvis/mcp.json env_passthrough missing %q: %v", wantVar, server.EnvPassthrough)
		}
	}
	t.Setenv("JARVIS_AGENT_MODE", "default")
	t.Setenv("GEMINI_API_KEY", "test-gemini-passthrough-key")
	t.Setenv("UNDECLARED_SECRET_KEY", "must-not-leak")
	childEnv := mcp.ChildEnv(server, server.Cwd)
	if !slices.Contains(childEnv, "JARVIS_AGENT_MODE=default") || !slices.Contains(childEnv, "GEMINI_API_KEY=test-gemini-passthrough-key") {
		t.Fatalf("ChildEnv did not forward declared env_passthrough vars: %v", childEnv)
	}
	for _, entry := range childEnv {
		if strings.HasPrefix(entry, "UNDECLARED_SECRET_KEY=") {
			t.Fatalf("ChildEnv leaked undeclared env var: %q", entry)
		}
	}
	if _, _, err := lookupCommand(server.Args); err != nil {
		t.Fatal(err)
	}
	// The manifest names no root: the command finds the checkout above it.
	t.Chdir(filepath.Join("..", "..", "plugins", "jarvis"))
	root, err := resolveMCPRoot(".")
	if err != nil || !isJarvisRoot(root) {
		t.Fatalf("root = %q (%v)", root, err)
	}
}

// A workbench opened from a shell that exports the yolo mode serves its agents
// in it, so the host has to say so.
func TestStdioHostReportsAYoloAgentSocket(t *testing.T) {
	if !mcpserver.SocketsSupported() {
		t.Skip("needs authenticated unix sockets")
	}
	t.Setenv("JARVIS_LOG_DIR", t.TempDir())
	for mode, want := range map[string]bool{"yolo": true, "": false} {
		t.Setenv("JARVIS_AGENT_MODE", mode)
		var stdout, stderr lockedBuffer
		if err := runArgs([]string{"serve", "--root", t.TempDir()}, strings.NewReader(""), &stdout, &stderr); err != nil {
			t.Fatal(err)
		}
		if got := strings.Contains(stderr.String(), "JARVIS_AGENT_MODE=yolo"); got != want {
			t.Errorf("mode %q: reported yolo = %v; stderr: %s", mode, got, stderr.String())
		}
	}
}
