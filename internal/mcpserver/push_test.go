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
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/Jarvis/internal/app"
	"github.com/bharathvbcr/Manvi/manvi/mcp"
)

func startCustomTestGateway(t *testing.T, mode app.AgentMode, eventBuf int, writeTimeout time.Duration) (*Gateway, *app.App, string) {
	t.Helper()
	root := t.TempDir()
	a, err := app.New(context.Background(), app.Config{Root: root})
	if err != nil {
		t.Fatalf("app.New: %v", err)
	}
	t.Cleanup(func() { _ = a.Close() })

	caller, err := NewAppCaller(context.Background(), a, mode)
	if err != nil {
		t.Fatalf("NewAppCaller: %v", err)
	}
	t.Cleanup(func() { _ = caller.Close() })

	server, err := NewServer(ServerConfig{App: a, Caller: caller, Mode: mode, Version: "test"})
	if err != nil {
		t.Fatal(err)
	}
	tokenFile := filepath.Join(t.TempDir(), "state", "mcp.token")
	gw, err := Start(Config{
		ListenAddr:      "127.0.0.1:0",
		TokenFile:       tokenFile,
		Server:          server,
		Log:             io.Discard,
		EventBufferSize: eventBuf,
		WriteTimeout:    writeTimeout,
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = gw.Close(ctx)
	})
	rawToken, err := os.ReadFile(gw.TokenFile())
	if err != nil {
		t.Fatalf("read token: %v", err)
	}
	return gw, a, strings.TrimSpace(string(rawToken))
}

func TestInitializeAdvertisesResourceSubscriptions(t *testing.T) {
	a, _ := testApp(t)
	s := appServer(t, a, app.AgentModeDefault)

	raw := s.Handle(context.Background(), []byte(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26"}}`))
	var initResp struct {
		Result mcp.InitializeResult `json:"result"`
	}
	if err := json.Unmarshal(raw, &initResp); err != nil {
		t.Fatalf("decode initialize: %v", err)
	}
	if initResp.Result.Capabilities.Resources == nil || !initResp.Result.Capabilities.Resources.Subscribe {
		t.Fatalf("initialize capabilities did not advertise resources.subscribe: %+v", initResp.Result.Capabilities)
	}

	// Valid subscribe / unsubscribe succeed.
	for _, msg := range []string{
		`{"jsonrpc":"2.0","id":2,"method":"resources/subscribe","params":{"uri":"jarvis://runs/r1"}}`,
		`{"jsonrpc":"2.0","id":3,"method":"resources/unsubscribe","params":{"uri":"jarvis://runs/r1"}}`,
	} {
		var resp rpcResponse
		if err := json.Unmarshal(s.Handle(context.Background(), []byte(msg)), &resp); err != nil || resp.Error != nil {
			t.Fatalf("%s failed: %+v (%v)", msg, resp.Error, err)
		}
	}

	// Invalid URI is rejected with CodeInvalidParams.
	for _, msg := range []string{
		`{"jsonrpc":"2.0","id":4,"method":"resources/subscribe","params":{"uri":"http://evil/x"}}`,
		`{"jsonrpc":"2.0","id":5,"method":"resources/subscribe","params":{}}`,
		`{"jsonrpc":"2.0","id":6,"method":"resources/unsubscribe","params":{"uri":"jarvis://unknown"}}`,
	} {
		var resp rpcResponse
		if err := json.Unmarshal(s.Handle(context.Background(), []byte(msg)), &resp); err != nil || resp.Error == nil || resp.Error.Code != mcp.CodeInvalidParams {
			t.Fatalf("%s: got %+v, want CodeInvalidParams", msg, resp.Error)
		}
	}
}

func TestVoiceStartOmittedAndRefusedDirectly(t *testing.T) {
	for _, mode := range []app.AgentMode{app.AgentModeDefault, app.AgentModeYolo} {
		a, _ := testApp(t)
		s := appServer(t, a, mode)

		listRaw := s.Handle(context.Background(), []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
		if strings.Contains(string(listRaw), `"jarvis.voice.start"`) {
			t.Fatalf("mode %q: tools/list must omit jarvis.voice.start", mode)
		}
		if !strings.Contains(string(listRaw), `"jarvis.ax.observe"`) || !strings.Contains(string(listRaw), `"jarvis.ax.query"`) {
			t.Fatalf("mode %q: tools/list missing jarvis.ax.* tools", mode)
		}

		// Direct call to jarvis.voice.start returns a clear refusal.
		callRes := s.callTool(context.Background(), "jarvis.voice.start", json.RawMessage(`{}`))
		if !callRes.IsError {
			t.Fatalf("mode %q: direct jarvis.voice.start call succeeded, want refusal", mode)
		}
		if code := resultCode(t, callRes); code != app.ErrAgentRefused {
			t.Fatalf("mode %q: direct jarvis.voice.start code = %q, want %s", mode, code, app.ErrAgentRefused)
		}
	}
}

func TestGatewaySSEPushNotificationsAndAuth(t *testing.T) {
	gw, a, token := startCustomTestGateway(t, app.AgentModeDefault, 32, 2*time.Second)
	endpoint := "http://" + gw.Addr() + "/mcp"

	// Auth guardrails apply to GET /mcp SSE.
	reqNoAuth, _ := http.NewRequest(http.MethodGet, endpoint, nil)
	reqNoAuth.Header.Set("Accept", "text/event-stream")
	respNoAuth, err := http.DefaultClient.Do(reqNoAuth)
	if err != nil {
		t.Fatal(err)
	}
	_ = respNoAuth.Body.Close()
	if respNoAuth.StatusCode != http.StatusUnauthorized {
		t.Fatalf("GET /mcp without auth = %d, want 401", respNoAuth.StatusCode)
	}

	reqBadOrigin, _ := http.NewRequest(http.MethodGet, endpoint, nil)
	reqBadOrigin.Header.Set("Authorization", "Bearer "+token)
	reqBadOrigin.Header.Set("Origin", "https://evil.example")
	reqBadOrigin.Header.Set("Accept", "text/event-stream")
	respBadOrigin, err := http.DefaultClient.Do(reqBadOrigin)
	if err != nil {
		t.Fatal(err)
	}
	_ = respBadOrigin.Body.Close()
	if respBadOrigin.StatusCode != http.StatusForbidden {
		t.Fatalf("GET /mcp with bad origin = %d, want 403", respBadOrigin.StatusCode)
	}

	// Subscribe via POST /mcp with a session ID, then stream on GET /mcp SSE.
	const sessionID = "sse-client-1"
	postWithSession := func(body any) {
		t.Helper()
		raw, _ := json.Marshal(body)
		req, _ := http.NewRequest(http.MethodPost, endpoint, bytes.NewReader(raw))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Mcp-Session-Id", sessionID)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("POST /mcp status = %d", resp.StatusCode)
		}
	}
	for _, uri := range []string{"jarvis://runs/r1", "jarvis://sessions/s1"} {
		postWithSession(map[string]any{
			"jsonrpc": "2.0",
			"id":      "sub-" + uri,
			"method":  "resources/subscribe",
			"params":  map[string]any{"uri": uri},
		})
	}

	sseCtx, cancelSSE := context.WithCancel(context.Background())
	defer cancelSSE()
	sseReq, _ := http.NewRequestWithContext(sseCtx, http.MethodGet, endpoint, nil)
	sseReq.Header.Set("Authorization", "Bearer "+token)
	sseReq.Header.Set("Accept", "text/event-stream")
	sseReq.Header.Set("Mcp-Session-Id", sessionID)
	sseResp, err := http.DefaultClient.Do(sseReq)
	if err != nil {
		t.Fatalf("GET /mcp SSE: %v", err)
	}
	defer sseResp.Body.Close()
	if sseResp.StatusCode != http.StatusOK || !strings.HasPrefix(sseResp.Header.Get("Content-Type"), "text/event-stream") {
		t.Fatalf("unexpected SSE response: status=%d content-type=%q", sseResp.StatusCode, sseResp.Header.Get("Content-Type"))
	}

	// Publish run, intervention, session, and binary PCM16 audio events.
	a.PublishEvent(app.AppEvent{URI: app.RunResourceURI("r1"), Topic: app.EventTopicRun, ID: "r1", Kind: "run_record", Payload: map[string]any{"step": 1}})
	a.PublishEvent(app.AppEvent{URI: app.RunInterventionsResourceURI("r1"), Topic: app.EventTopicIntervention, ID: "r1", Kind: "intervention_requested", Payload: map[string]any{"reason": "approval"}})
	a.PublishEvent(app.AppEvent{URI: app.SessionResourceURI("s1"), Topic: app.EventTopicSession, ID: "s1", Kind: "voice_audio", Payload: app.SessionEvent{Type: "voice_audio", SessionID: "s1", Audio: []byte{1, 0, 2, 0}}})
	a.PublishEvent(app.AppEvent{URI: app.SessionResourceURI("s1"), Topic: app.EventTopicSession, ID: "s1", Kind: "mode_changed", Payload: app.SessionEvent{Type: "mode_changed", SessionID: "s1", Reason: "switched"}})

	reader := bufio.NewReader(sseResp.Body)
	readSSEData := func() string {
		t.Helper()
		for {
			line, err := reader.ReadString('\n')
			if err != nil {
				t.Fatalf("read SSE: %v", err)
			}
			if strings.HasPrefix(line, "data: ") {
				return strings.TrimSpace(strings.TrimPrefix(line, "data: "))
			}
		}
	}

	gotKinds := make([]string, 0, 3)
	for i := 0; i < 3; i++ {
		data := readSSEData()
		var notif struct {
			Method string `json:"method"`
			Params struct {
				URI  string `json:"uri"`
				Kind string `json:"kind"`
			} `json:"params"`
		}
		if err := json.Unmarshal([]byte(data), &notif); err != nil {
			t.Fatalf("decode SSE notification %q: %v", data, err)
		}
		if notif.Method != "notifications/resources/updated" {
			t.Fatalf("unexpected notification method: %q", notif.Method)
		}
		gotKinds = append(gotKinds, notif.Params.Kind)
	}
	wantKinds := []string{"run_record", "intervention_requested", "mode_changed"}
	for i, want := range wantKinds {
		if gotKinds[i] != want {
			t.Fatalf("SSE notification %d kind = %q, want %q (all=%v)", i, gotKinds[i], want, gotKinds)
		}
	}
}

func dialPushWS(t *testing.T, addr, path, token string) (net.Conn, *bufio.Reader) {
	t.Helper()
	conn, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		t.Fatalf("dial ws: %v", err)
	}
	var keyBytes [16]byte
	_, _ = rand.Read(keyBytes[:])
	key := base64.StdEncoding.EncodeToString(keyBytes[:])
	req := fmt.Sprintf("GET %s HTTP/1.1\r\nHost: %s\r\nAuthorization: Bearer %s\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: %s\r\nSec-WebSocket-Version: 13\r\n\r\n",
		path, addr, token, key)
	if _, err := conn.Write([]byte(req)); err != nil {
		t.Fatalf("write ws handshake: %v", err)
	}
	br := bufio.NewReader(conn)
	status, err := br.ReadString('\n')
	if err != nil || !strings.Contains(status, "101") {
		t.Fatalf("ws handshake failed: %q (%v)", status, err)
	}
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			t.Fatalf("read ws header: %v", err)
		}
		if line == "\r\n" {
			break
		}
	}
	return conn, br
}

func writePushWSText(t *testing.T, conn net.Conn, payload []byte) {
	t.Helper()
	var mask [4]byte
	_, _ = rand.Read(mask[:])
	var hdr []byte
	hdr = append(hdr, 0x81) // FIN + text
	n := len(payload)
	switch {
	case n < 126:
		hdr = append(hdr, 0x80|byte(n))
	case n <= 65535:
		hdr = append(hdr, 0x80|126, byte(n>>8), byte(n))
	default:
		var ext [8]byte
		binary.BigEndian.PutUint64(ext[:], uint64(n))
		hdr = append(hdr, 0x80|127)
		hdr = append(hdr, ext[:]...)
	}
	hdr = append(hdr, mask[:]...)
	masked := make([]byte, n)
	for i := range payload {
		masked[i] = payload[i] ^ mask[i%4]
	}
	if _, err := conn.Write(append(hdr, masked...)); err != nil {
		t.Fatalf("write ws text: %v", err)
	}
}

func readPushWSText(t *testing.T, conn net.Conn, br *bufio.Reader) []byte {
	t.Helper()
	_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	var hdr [2]byte
	if _, err := io.ReadFull(br, hdr[:]); err != nil {
		t.Fatalf("read ws hdr: %v", err)
	}
	length := uint64(hdr[1] & 0x7F)
	switch length {
	case 126:
		var ext [2]byte
		if _, err := io.ReadFull(br, ext[:]); err != nil {
			t.Fatalf("read ws ext16: %v", err)
		}
		length = uint64(binary.BigEndian.Uint16(ext[:]))
	case 127:
		var ext [8]byte
		if _, err := io.ReadFull(br, ext[:]); err != nil {
			t.Fatalf("read ws ext64: %v", err)
		}
		length = binary.BigEndian.Uint64(ext[:])
	}
	payload := make([]byte, length)
	if _, err := io.ReadFull(br, payload); err != nil {
		t.Fatalf("read ws payload: %v", err)
	}
	return payload
}

func TestGatewayWebSocketPushNotifications(t *testing.T) {
	gw, a, token := startCustomTestGateway(t, app.AgentModeDefault, 32, 2*time.Second)
	conn, br := dialPushWS(t, gw.Addr(), "/mcp/ws", token)
	defer conn.Close()

	// Subscribe to runs/r2 and sessions/s2 on this WebSocket.
	writePushWSText(t, conn, []byte(`{"jsonrpc":"2.0","id":1,"method":"resources/subscribe","params":{"uri":"jarvis://runs/r2"}}`))
	reply := readPushWSText(t, conn, br)
	if !strings.Contains(string(reply), `"id":1`) || strings.Contains(string(reply), `"error"`) {
		t.Fatalf("subscribe reply = %s", reply)
	}

	writePushWSText(t, conn, []byte(`{"jsonrpc":"2.0","id":2,"method":"resources/subscribe","params":{"uri":"jarvis://sessions/s2"}}`))
	reply = readPushWSText(t, conn, br)
	if !strings.Contains(string(reply), `"id":2`) || strings.Contains(string(reply), `"error"`) {
		t.Fatalf("subscribe reply = %s", reply)
	}

	// Publish run, intervention, and session events.
	a.PublishEvent(app.AppEvent{URI: app.RunResourceURI("r2"), Topic: app.EventTopicRun, ID: "r2", Kind: "run_started"})
	a.PublishEvent(app.AppEvent{URI: app.RunInterventionsResourceURI("r2"), Topic: app.EventTopicIntervention, ID: "r2", Kind: "intervention_requested"})
	a.PublishEvent(app.AppEvent{URI: app.SessionResourceURI("s2"), Topic: app.EventTopicSession, ID: "s2", Kind: "session_opened"})

	wantKinds := []string{"run_started", "intervention_requested", "session_opened"}
	for _, want := range wantKinds {
		msg := readPushWSText(t, conn, br)
		if !strings.Contains(string(msg), `"method":"notifications/resources/updated"`) || !strings.Contains(string(msg), `"`+want+`"`) {
			t.Fatalf("unexpected WS push frame: %s (want %s)", msg, want)
		}
	}
}

func TestStalledSSEAndWSClientsDetachWithoutDelayingGatewayClose(t *testing.T) {
	gw, a, token := startCustomTestGateway(t, app.AgentModeDefault, 2, 100*time.Millisecond)

	// Open a stalled SSE client (never reads body after handshake).
	sseReq, _ := http.NewRequest(http.MethodGet, "http://"+gw.Addr()+"/mcp?uri=jarvis://runs", nil)
	sseReq.Header.Set("Authorization", "Bearer "+token)
	sseReq.Header.Set("Accept", "text/event-stream")
	sseResp, err := http.DefaultClient.Do(sseReq)
	if err != nil {
		t.Fatalf("GET /mcp SSE: %v", err)
	}
	defer sseResp.Body.Close()

	// Open a stalled WS client (subscribes, then never reads again).
	wsConn, br := dialPushWS(t, gw.Addr(), "/mcp/ws", token)
	defer wsConn.Close()
	writePushWSText(t, wsConn, []byte(`{"jsonrpc":"2.0","id":1,"method":"resources/subscribe","params":{"uri":"jarvis://runs"}}`))
	_ = readPushWSText(t, wsConn, br)

	// Flood with large payloads; PublishEvent must remain non-blocking.
	big := strings.Repeat("x", 64*1024)
	pubStart := time.Now()
	for i := 0; i < 64; i++ {
		a.PublishEvent(app.AppEvent{
			URI:     app.RunResourceURI("r-flood"),
			Topic:   app.EventTopicRun,
			ID:      "r-flood",
			Kind:    "run_record",
			Payload: map[string]any{"pad": big},
		})
	}
	if elapsed := time.Since(pubStart); elapsed > 200*time.Millisecond {
		t.Fatalf("PublishEvent delayed by stalled clients: %v", elapsed)
	}

	// Gateway.Close must complete quickly despite stalled SSE and WS clients.
	closeStart := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := gw.Close(ctx); err != nil {
		t.Fatalf("Gateway.Close: %v", err)
	}
	if elapsed := time.Since(closeStart); elapsed > time.Second {
		t.Fatalf("Gateway.Close took too long (%v) with stalled clients", elapsed)
	}
}
