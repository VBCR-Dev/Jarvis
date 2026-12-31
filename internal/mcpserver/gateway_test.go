package mcpserver

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bharathvbcr/Jarvis/internal/app"
	"github.com/bharathvbcr/Manvi/manvi/serve"
)

func startTestGateway(t *testing.T) (*Gateway, string, *bytes.Buffer) {
	t.Helper()
	root := t.TempDir()
	a, err := app.New(context.Background(), app.Config{Root: root})
	if err != nil {
		t.Fatalf("app.New: %v", err)
	}
	t.Cleanup(func() { a.Close() })

	caller, err := NewAppCaller(context.Background(), a, app.AgentModeDefault)
	if err != nil {
		t.Fatalf("NewAppCaller: %v", err)
	}
	t.Cleanup(func() { _ = caller.Close() })

	server, err := NewServer(ServerConfig{App: a, Caller: caller, Mode: app.AgentModeDefault, Version: "test"})
	if err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	tokenFile := filepath.Join(t.TempDir(), "state", "mcp.token")
	gw, err := Start(Config{
		ListenAddr: "127.0.0.1:0",
		TokenFile:  tokenFile,
		Server:     server,
		Log:        &logs,
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = gw.Close(ctx)
	})

	tokenBytes, err := os.ReadFile(gw.TokenFile())
	if err != nil {
		t.Fatalf("read token file: %v", err)
	}
	token := strings.TrimSpace(string(tokenBytes))
	if len(token) < 32 {
		t.Fatalf("unexpected short token %q", token)
	}
	return gw, token, &logs
}

func postMCP(t *testing.T, url, token, origin string, body any) (*http.Response, []byte) {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	req, err := http.NewRequest(http.MethodPost, url, bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if origin != "" {
		req.Header.Set("Origin", origin)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("Do: %v", err)
	}
	defer resp.Body.Close()
	out, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	return resp, out
}

func TestGatewayRejectsNonLoopbackAddresses(t *testing.T) {
	for _, bad := range []string{"0.0.0.0:0", "[::]:0", ":8080", "localhost:8080", "192.168.1.1:8080", "[::1]:8766", "not-an-addr", "127.0.0.1:99999", "127.0.0.1:", "127.0.0.1:http"} {
		if err := ValidateLoopbackAddr(bad); err == nil {
			t.Errorf("ValidateLoopbackAddr(%q) = nil, want error", bad)
		}
	}
	if err := ValidateLoopbackAddr("127.0.0.1:0"); err != nil {
		t.Errorf("ValidateLoopbackAddr(127.0.0.1:0) = %v, want nil", err)
	}
}

func TestGatewayTokenFilePermissionsAndLogRedaction(t *testing.T) {
	gw, token, logs := startTestGateway(t)
	if runtime.GOOS != "windows" {
		info, err := os.Stat(gw.TokenFile())
		if err != nil {
			t.Fatalf("stat token file: %v", err)
		}
		if got := info.Mode().Perm(); got != 0o600 {
			t.Errorf("token file mode = %04o, want 0600", got)
		}
	}
	if strings.Contains(logs.String(), token) {
		t.Errorf("gateway logs leaked bearer token")
	}
}

func TestGatewayAuthAndOriginGuardrails(t *testing.T) {
	gw, token, _ := startTestGateway(t)
	endpoint := "http://" + gw.Addr() + "/mcp"
	initReq := map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize"}

	// Missing Authorization -> 401
	resp, _ := postMCP(t, endpoint, "", "", initReq)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("missing auth status = %d, want 401", resp.StatusCode)
	}
	if got := resp.Header.Get("WWW-Authenticate"); !strings.HasPrefix(got, "Bearer") {
		t.Fatalf("missing auth: WWW-Authenticate = %q, want a Bearer challenge", got)
	}

	// Wrong Bearer token -> 401
	resp, _ = postMCP(t, endpoint, "wrong-token", "", initReq)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("invalid auth status = %d, want 401", resp.StatusCode)
	}

	// Cross-site Origin -> 403 even with valid Bearer token
	for _, badOrigin := range []string{"https://evil.example", "http://attacker.local", "null", "javascript:alert(1)"} {
		resp, _ = postMCP(t, endpoint, token, badOrigin, initReq)
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("origin %q status = %d, want 403", badOrigin, resp.StatusCode)
		}
	}

	// A notification is owed no answer -> 202
	resp, _ = postMCP(t, endpoint, token, "", map[string]any{"jsonrpc": "2.0", "method": "notifications/initialized"})
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("notification status = %d, want 202", resp.StatusCode)
	}

	// Loopback Origin with valid Bearer -> 200
	resp, _ = postMCP(t, endpoint, token, "http://127.0.0.1:3000", initReq)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("loopback origin status = %d, want 200", resp.StatusCode)
	}
}

func TestGatewayConcurrentHTTPAndAdmitAgentRefusals(t *testing.T) {
	gw, token, _ := startTestGateway(t)
	endpoint := "http://" + gw.Addr() + "/mcp"

	// 1. initialize
	resp, body := postMCP(t, endpoint, token, "", map[string]any{"jsonrpc": "2.0", "id": "init", "method": "initialize"})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("initialize status = %d: %s", resp.StatusCode, body)
	}
	var initResp rpcResponse
	if err := json.Unmarshal(body, &initResp); err != nil || initResp.Error != nil {
		t.Fatalf("initialize response = %s (%v)", body, err)
	}

	// 2. tools/list excludes human-only ops
	resp, body = postMCP(t, endpoint, token, "", map[string]any{"jsonrpc": "2.0", "id": "list", "method": "tools/list"})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("tools/list status = %d: %s", resp.StatusCode, body)
	}
	if !strings.Contains(string(body), "jarvis.catalog.list") || !strings.Contains(string(body), "jarvis.doctor") {
		t.Fatalf("tools/list missing expected tools: %s", body)
	}
	if strings.Contains(string(body), "jarvis.inputs.get") || strings.Contains(string(body), "jarvis.catalog.promote") {
		t.Fatalf("tools/list exposed human-only ops: %s", body)
	}

	// 3. Concurrent tools/call across multiple goroutines (including async jarvis.doctor)
	const workers = 6
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			tool := "jarvis.catalog.list"
			if idx%2 == 1 {
				tool = "jarvis.doctor"
			}
			r, b := postMCP(t, endpoint, token, "", map[string]any{
				"jsonrpc": "2.0",
				"id":      fmt.Sprintf("call-%d", idx),
				"method":  "tools/call",
				"params":  map[string]any{"name": tool, "arguments": map[string]any{}},
			})
			if r.StatusCode != http.StatusOK {
				errs <- fmt.Errorf("worker %d (%s): status %d: %s", idx, tool, r.StatusCode, b)
				return
			}
			var out rpcResponse
			if err := json.Unmarshal(b, &out); err != nil {
				errs <- fmt.Errorf("worker %d (%s): decode: %v", idx, tool, err)
				return
			}
			if out.Error != nil || strings.Contains(string(b), `"isError":true`) {
				errs <- fmt.Errorf("worker %d (%s): %s", idx, tool, b)
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}

	// 4. AdmitAgent refuses OpHumanOnly and jarvis.inputs.get
	for _, forbidden := range []string{"jarvis.inputs.get", "jarvis.catalog.promote", "jarvis.key.set", "jarvis.run.takeover"} {
		r, b := postMCP(t, endpoint, token, "", map[string]any{
			"jsonrpc": "2.0",
			"id":      "forbid-" + forbidden,
			"method":  "tools/call",
			"params":  map[string]any{"name": forbidden, "arguments": map[string]any{}},
		})
		if r.StatusCode != http.StatusOK {
			t.Fatalf("%s status = %d, want 200 with a tool error", forbidden, r.StatusCode)
		}
		var out rpcResponse
		if err := json.Unmarshal(b, &out); err != nil {
			t.Fatalf("%s decode: %v", forbidden, err)
		}
		if out.Error != nil || !strings.Contains(string(b), `"isError":true`) || !strings.Contains(string(b), app.ErrAgentRefused) {
			t.Fatalf("%s response = %s, want %s", forbidden, b, app.ErrAgentRefused)
		}
	}
}

// Minimal masked WebSocket test client for verifying /mcp/ws without third-party deps.
func dialTestWS(t *testing.T, addr, path, token string) (net.Conn, *bufio.Reader) {
	t.Helper()
	conn, err := net.DialTimeout("tcp4", addr, 3*time.Second)
	if err != nil {
		t.Fatalf("dial ws: %v", err)
	}
	var keyBytes [16]byte
	_, _ = rand.Read(keyBytes[:])
	key := base64.StdEncoding.EncodeToString(keyBytes[:])
	req := fmt.Sprintf("GET %s HTTP/1.1\r\nHost: %s\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Version: 13\r\nSec-WebSocket-Key: %s\r\nAuthorization: Bearer %s\r\n\r\n",
		path, addr, key, token)
	if _, err := conn.Write([]byte(req)); err != nil {
		_ = conn.Close()
		t.Fatalf("write ws handshake: %v", err)
	}
	br := bufio.NewReader(conn)
	statusLine, err := br.ReadString('\n')
	if err != nil || !strings.Contains(statusLine, "101") {
		_ = conn.Close()
		t.Fatalf("ws handshake failed: %q (%v)", statusLine, err)
	}
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			_ = conn.Close()
			t.Fatalf("read ws headers: %v", err)
		}
		if line == "\r\n" {
			break
		}
	}
	return conn, br
}

func writeMaskedClientText(t *testing.T, w io.Writer, payload []byte) {
	t.Helper()
	var mask [4]byte
	_, _ = rand.Read(mask[:])
	var hdr []byte
	hdr = append(hdr, 0x81)
	switch {
	case len(payload) < 126:
		hdr = append(hdr, 0x80|byte(len(payload)))
	default:
		hdr = append(hdr, 0x80|126, 0, 0)
		binary.BigEndian.PutUint16(hdr[2:4], uint16(len(payload)))
	}
	hdr = append(hdr, mask[:]...)
	masked := make([]byte, len(payload))
	for i, b := range payload {
		masked[i] = b ^ mask[i%4]
	}
	if _, err := w.Write(append(hdr, masked...)); err != nil {
		t.Fatalf("write ws frame: %v", err)
	}
}

func readServerText(t *testing.T, r *bufio.Reader) []byte {
	t.Helper()
	var hdr [2]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		t.Fatalf("read ws header: %v", err)
	}
	length := uint64(hdr[1] & 0x7F)
	switch length {
	case 126:
		var ext [2]byte
		if _, err := io.ReadFull(r, ext[:]); err != nil {
			t.Fatalf("read ws len16: %v", err)
		}
		length = uint64(binary.BigEndian.Uint16(ext[:]))
	case 127:
		var ext [8]byte
		if _, err := io.ReadFull(r, ext[:]); err != nil {
			t.Fatalf("read ws len64: %v", err)
		}
		length = binary.BigEndian.Uint64(ext[:])
	}
	payload := make([]byte, length)
	if _, err := io.ReadFull(r, payload); err != nil {
		t.Fatalf("read ws payload: %v", err)
	}
	return payload
}

func TestGatewayWebSocketConcurrentAndAdmitRefusal(t *testing.T) {
	gw, token, _ := startTestGateway(t)

	var wg sync.WaitGroup
	errs := make(chan error, 3)
	for i := 0; i < 3; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			conn, br := dialTestWS(t, gw.Addr(), "/mcp/ws", token)
			defer conn.Close()

			writeMaskedClientText(t, conn, []byte(`{"jsonrpc":"2.0","id":1,"method":"initialize"}`))
			got := readServerText(t, br)
			if !strings.Contains(string(got), `"name":"jarvis"`) {
				errs <- fmt.Errorf("ws %d init: %s", idx, got)
				return
			}

			writeMaskedClientText(t, conn, []byte(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"jarvis.catalog.list","arguments":{}}}`))
			got = readServerText(t, br)
			if !strings.Contains(string(got), "entries") {
				errs <- fmt.Errorf("ws %d catalog.list: %s", idx, got)
				return
			}

			writeMaskedClientText(t, conn, []byte(`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"jarvis.inputs.get","arguments":{}}}`))
			got = readServerText(t, br)
			if !strings.Contains(string(got), app.ErrAgentRefused) {
				errs <- fmt.Errorf("ws %d inputs.get: want %s, got %s", idx, app.ErrAgentRefused, got)
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
}

func TestSocketCallerMultiplexesOverListenSocket(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix socket peer credentials require unix")
	}
	root := t.TempDir()
	a, err := app.New(context.Background(), app.Config{Root: root})
	if err != nil {
		t.Fatalf("app.New: %v", err)
	}
	defer a.Close()

	sockDir := filepath.Join(os.TempDir(), fmt.Sprintf("jmcp-%d", time.Now().UnixNano()))
	if err := os.MkdirAll(sockDir, 0o700); err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(sockDir)
	sockPath := filepath.Join(sockDir, "j.sock")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	srv, err := serve.ListenSocket(ctx, serve.SocketConfig{
		Path:     sockPath,
		Options:  serve.Options{HardRules: true, Modules: []serve.Module{a.AgentModule(app.AgentModeDefault)}},
		IdleExit: time.Minute,
	})
	if err != nil {
		t.Fatalf("ListenSocket: %v", err)
	}
	done := make(chan error, 1)
	go func() { done <- srv.Serve(ctx) }()
	defer func() {
		cancel()
		<-done
	}()

	caller := NewSocketCaller(SocketConfig{Path: sockPath})
	defer caller.Close()

	// Multiple concurrent calls over one SocketCaller without E_CONTROLLER_BUSY.
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, sErr := caller.Call(ctx, "jarvis.catalog.list", json.RawMessage(`{}`)); sErr != nil {
				t.Errorf("jarvis.catalog.list: %v", sErr)
			}
		}()
	}
	wg.Wait()

	// OpHumanOnly is refused by AgentModule on the socket.
	if _, sErr := caller.Call(ctx, "jarvis.inputs.get", json.RawMessage(`{}`)); sErr == nil || sErr.Code != app.ErrAgentRefused {
		t.Fatalf("jarvis.inputs.get over socket = %v, want %s", sErr, app.ErrAgentRefused)
	}
}

func TestGatewayTokenBelongsToTheLiveGateway(t *testing.T) {
	gw, token, _ := startTestGateway(t)

	// A launch that cannot bind leaves the running gateway's token alone.
	if _, err := Start(Config{ListenAddr: gw.Addr(), TokenFile: gw.TokenFile(), Server: gw.cfg.Server}); err == nil {
		t.Fatal("a second gateway bound the same port")
	}
	if raw, err := os.ReadFile(gw.TokenFile()); err != nil || strings.TrimSpace(string(raw)) != token {
		t.Fatalf("a failed launch changed the live token file (%v)", err)
	}

	// A gateway given the same file owns it from then on; closing the first one
	// must not take the second one's token away.
	second, err := Start(Config{ListenAddr: "127.0.0.1:0", TokenFile: gw.TokenFile(), Server: gw.cfg.Server})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := gw.Close(ctx); err != nil {
		t.Fatal(err)
	}
	if raw, err := os.ReadFile(second.TokenFile()); err != nil || strings.TrimSpace(string(raw)) != second.token {
		t.Fatalf("closing one gateway removed another's token (%v)", err)
	}
	if err := second.Close(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(second.TokenFile()); !os.IsNotExist(err) {
		t.Fatalf("token file outlived its gateway: %v", err)
	}
}

func TestDefaultTokenFileIsPerPort(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("JARVIS_STATE_DIR", dir)
	for port, want := range map[int]string{8787: "mcp-8787.token", 9000: "mcp-9000.token"} {
		if got, err := resolveTokenFile("", port); err != nil || got != filepath.Join(dir, want) {
			t.Errorf("resolveTokenFile(%d) = %q, %v", port, got, err)
		}
	}
	if _, err := resolveTokenFile("relative.token", 1); err == nil {
		t.Error("a relative token file was accepted")
	}
}

func TestGatewayWebSocketFragmentsAndClose(t *testing.T) {
	gw, token, _ := startTestGateway(t)
	conn, br := dialTestWS(t, gw.Addr(), "/mcp", token)
	defer conn.Close()
	frame := func(first byte, payload string) []byte {
		// A zero mask leaves the payload as it is.
		return append([]byte{first, 0x80 | byte(len(payload)), 0, 0, 0, 0}, payload...)
	}
	// One message in two fragments with a ping between them.
	var raw []byte
	raw = append(raw, frame(0x01, `{"jsonrpc":"2.0","id":9,`)...)
	raw = append(raw, frame(0x89, "hi")...)
	raw = append(raw, frame(0x80, `"method":"ping"}`)...)
	if _, err := conn.Write(raw); err != nil {
		t.Fatal(err)
	}
	if got := readServerText(t, br); string(got) != "hi" {
		t.Fatalf("pong = %q", got)
	}
	if got := readServerText(t, br); string(got) != `{"jsonrpc":"2.0","id":9,"result":{}}` {
		t.Fatalf("fragmented ping answered %s", got)
	}

	// Closing the gateway disconnects WebSocket clients too.
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := gw.Close(ctx); err != nil {
		t.Fatal(err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	if _, err := br.ReadByte(); err != io.EOF {
		t.Fatalf("read after gateway close = %v, want EOF", err)
	}
}
