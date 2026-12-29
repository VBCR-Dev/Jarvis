package mcpserver

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/bharathvbcr/Jarvis/internal/app"
	"github.com/bharathvbcr/Manvi/manvi/serve"
)

const (
	mcpProtocolVersion = "2025-03-26"
	maxHTTPBodyBytes   = 4 << 20
	asyncPollInterval  = 50 * time.Millisecond
	defaultToolTimeout = 35 * time.Second
	tokenFilePerm      = 0o600
	stateDirPerm       = 0o700
)

// Config configures the loopback-only HTTP and WebSocket MCP gateway.
type Config struct {
	// ListenAddr must bind strictly to 127.0.0.1:<port> (e.g. "127.0.0.1:0" or "127.0.0.1:8787").
	ListenAddr string
	// TokenFile is the optional absolute path where the per-launch random Bearer
	// token is written with mode 0600. When empty, a path under the user's
	// private state directory is used.
	TokenFile string
	// App provides AdmitAgentLive gating when non-nil.
	App *app.App
	// Caller executes admitted host-plane operations. Required.
	Caller Caller
	// Mode controls AdmitAgentLive mode (defaults to app.AgentModeDefault).
	Mode app.AgentMode
	// Log receives startup and shutdown diagnostics. The Bearer token is never
	// written to Log or stdout.
	Log io.Writer
}

// Gateway serves MCP over loopback HTTP (POST /mcp) and WebSocket (GET /mcp/ws
// or GET /mcp with Upgrade: websocket).
type Gateway struct {
	cfg       Config
	listener  net.Listener
	server    *http.Server
	token     string
	tokenFile string

	closeOnce sync.Once
}

// Start validates cfg, binds strictly to 127.0.0.1, writes a fresh random
// Bearer token to a 0600 file, and starts serving HTTP and WebSocket MCP
// requests in the background.
func Start(cfg Config) (*Gateway, error) {
	if cfg.Caller == nil {
		return nil, errors.New("mcp gateway requires a Caller")
	}
	if cfg.Log == nil {
		cfg.Log = io.Discard
	}
	if err := validateLoopbackAddr(cfg.ListenAddr); err != nil {
		return nil, err
	}
	token, err := generateBearerToken()
	if err != nil {
		return nil, err
	}
	tokenPath, err := resolveTokenFile(cfg.TokenFile)
	if err != nil {
		return nil, err
	}
	if err := writeTokenFile(tokenPath, token); err != nil {
		return nil, err
	}

	ln, err := net.Listen("tcp4", cfg.ListenAddr)
	if err != nil {
		_ = os.Remove(tokenPath)
		return nil, fmt.Errorf("listen %s: %w", cfg.ListenAddr, err)
	}

	g := &Gateway{
		cfg:       cfg,
		listener:  ln,
		token:     token,
		tokenFile: tokenPath,
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/mcp", g.handleMCP)
	mux.HandleFunc("/mcp/ws", g.handleMCPWS)
	mux.HandleFunc("/healthz", g.handleHealthz)

	g.server = &http.Server{
		Handler:           g.authMiddleware(mux),
		ReadHeaderTimeout: 10 * time.Second,
	}
	go func() {
		if err := g.server.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			_, _ = fmt.Fprintf(g.cfg.Log, "jarvis mcp: server error: %v\n", err)
		}
	}()
	_, _ = fmt.Fprintf(g.cfg.Log, "jarvis mcp: listening on http://%s/mcp (ws: ws://%s/mcp/ws, token file: %s)\n",
		ln.Addr().String(), ln.Addr().String(), tokenPath)
	return g, nil
}

// Addr returns the bound loopback address (127.0.0.1:<port>).
func (g *Gateway) Addr() string {
	return g.listener.Addr().String()
}

// TokenFile returns the path to the 0600 file holding the launch Bearer token.
func (g *Gateway) TokenFile() string {
	return g.tokenFile
}

// Close shuts down the HTTP/WebSocket server and removes the launch token file.
func (g *Gateway) Close(ctx context.Context) error {
	var err error
	g.closeOnce.Do(func() {
		err = g.server.Shutdown(ctx)
		if rmErr := os.Remove(g.tokenFile); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
			err = errors.Join(err, rmErr)
		}
	})
	return err
}

func validateLoopbackAddr(addr string) error {
	host, port, err := net.SplitHostPort(strings.TrimSpace(addr))
	if err != nil {
		return fmt.Errorf("invalid --mcp-listen address %q: %w", addr, err)
	}
	if host != "127.0.0.1" {
		return fmt.Errorf("--mcp-listen must bind strictly to 127.0.0.1, got %q", host)
	}
	if port == "" {
		return errors.New("--mcp-listen requires a port (use 127.0.0.1:0 for an ephemeral port)")
	}
	return nil
}

func generateBearerToken() (string, error) {
	var buf [32]byte
	if _, err := io.ReadFull(rand.Reader, buf[:]); err != nil {
		return "", fmt.Errorf("generate bearer token: %w", err)
	}
	return hex.EncodeToString(buf[:]), nil
}

func resolveTokenFile(explicit string) (string, error) {
	if p := strings.TrimSpace(explicit); p != "" {
		if !filepath.IsAbs(p) || strings.ContainsRune(p, '\x00') {
			return "", errors.New("mcp token file must be an absolute path")
		}
		return filepath.Clean(p), nil
	}
	dir, err := defaultStateDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "mcp.token"), nil
}

func defaultStateDir() (string, error) {
	if env := strings.TrimSpace(os.Getenv("JARVIS_STATE_DIR")); env != "" {
		if !filepath.IsAbs(env) {
			return "", fmt.Errorf("JARVIS_STATE_DIR must be an absolute path, got %q", env)
		}
		return filepath.Clean(env), nil
	}
	switch runtime.GOOS {
	case "darwin":
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		return filepath.Join(home, "Library", "Application Support", "Jarvis"), nil
	case "windows":
		base := os.Getenv("LOCALAPPDATA")
		if base == "" {
			var err error
			base, err = os.UserConfigDir()
			if err != nil {
				return "", err
			}
		}
		return filepath.Join(base, "Jarvis"), nil
	default:
		if xdg := strings.TrimSpace(os.Getenv("XDG_STATE_HOME")); xdg != "" && filepath.IsAbs(xdg) {
			return filepath.Join(filepath.Clean(xdg), "jarvis"), nil
		}
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		return filepath.Join(home, ".local", "state", "jarvis"), nil
	}
}

func writeTokenFile(path, token string) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, stateDirPerm); err != nil {
		return fmt.Errorf("create state dir %s: %w", dir, err)
	}
	if runtime.GOOS != "windows" {
		_ = os.Chmod(dir, stateDirPerm)
	}
	tmp, err := os.CreateTemp(dir, ".mcp-token-*")
	if err != nil {
		return fmt.Errorf("create temp token file: %w", err)
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if runtime.GOOS != "windows" {
		if err := tmp.Chmod(tokenFilePerm); err != nil {
			_ = tmp.Close()
			return fmt.Errorf("chmod token file: %w", err)
		}
	}
	if _, err := tmp.WriteString(token + "\n"); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write token file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("sync token file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close token file: %w", err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		return fmt.Errorf("install token file: %w", err)
	}
	cleanup = false
	return nil
}

func (g *Gateway) authMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := validateOrigin(r.Header.Get("Origin")); err != nil {
			http.Error(w, "forbidden origin", http.StatusForbidden)
			return
		}
		if !g.validBearer(r.Header.Get("Authorization")) {
			w.Header().Set("WWW-Authenticate", `Bearer realm="jarvis-mcp"`)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func validateOrigin(origin string) error {
	trimmed := strings.TrimSpace(origin)
	if trimmed == "" {
		return nil
	}
	u, err := url.Parse(trimmed)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return errors.New("invalid origin")
	}
	host := strings.ToLower(u.Hostname())
	if host != "127.0.0.1" && host != "localhost" {
		return fmt.Errorf("non-loopback origin %q", origin)
	}
	return nil
}

func (g *Gateway) validBearer(authHeader string) bool {
	parts := strings.SplitN(strings.TrimSpace(authHeader), " ", 2)
	if len(parts) != 2 || !strings.EqualFold(parts[0], "Bearer") {
		return false
	}
	provided := strings.TrimSpace(parts[1])
	if len(provided) != len(g.token) {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(provided), []byte(g.token)) == 1
}

func (g *Gateway) handleHealthz(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(`{"ok":true}` + "\n"))
}

// JSON-RPC 2.0 wire structures for MCP.
type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    any    `json:"data,omitempty"`
}

type mcpTool struct {
	Name        string         `json:"name"`
	Description string         `json:"description,omitempty"`
	InputSchema map[string]any `json:"inputSchema"`
}

func (g *Gateway) handleMCP(w http.ResponseWriter, r *http.Request) {
	if isWebSocketUpgrade(r) {
		g.handleMCPWS(w, r)
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST, GET")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, maxHTTPBodyBytes+1))
	if err != nil {
		http.Error(w, "read error", http.StatusBadRequest)
		return
	}
	if len(body) > maxHTTPBodyBytes {
		http.Error(w, "request too large", http.StatusRequestEntityTooLarge)
		return
	}
	resp, isNotification := g.dispatchJSONRPC(r.Context(), body)
	if isNotification {
		w.WriteHeader(http.StatusAccepted)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resp)
}

func (g *Gateway) handleMCPWS(w http.ResponseWriter, r *http.Request) {
	ws, err := upgradeWebSocket(w, r)
	if err != nil {
		return
	}
	defer func() { _ = ws.Close() }()

	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()

	var wg sync.WaitGroup
	for {
		msg, err := ws.ReadText()
		if err != nil {
			break
		}
		wg.Add(1)
		go func(payload []byte) {
			defer wg.Done()
			resp, isNotification := g.dispatchJSONRPC(ctx, payload)
			if isNotification {
				return
			}
			b, mErr := json.Marshal(resp)
			if mErr != nil {
				return
			}
			_ = ws.WriteText(b)
		}(msg)
	}
	wg.Wait()
}

func (g *Gateway) dispatchJSONRPC(ctx context.Context, raw []byte) (rpcResponse, bool) {
	var req rpcRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		return rpcResponse{
			JSONRPC: "2.0",
			Error:   &rpcError{Code: -32700, Message: "parse error: " + err.Error()},
		}, false
	}
	if req.JSONRPC != "2.0" || req.Method == "" {
		return rpcResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Error:   &rpcError{Code: -32600, Message: "invalid JSON-RPC 2.0 request"},
		}, false
	}
	if req.Method == "notifications/initialized" || len(req.ID) == 0 {
		return rpcResponse{}, true
	}

	switch req.Method {
	case "initialize":
		return rpcResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result: map[string]any{
				"protocolVersion": mcpProtocolVersion,
				"capabilities": map[string]any{
					"tools": map[string]any{},
				},
				"serverInfo": map[string]any{
					"name":    "jarvis-mcp",
					"version": "1.0.0",
				},
			},
		}, false

	case "ping":
		return rpcResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result:  map[string]any{},
		}, false

	case "tools/list":
		return rpcResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result: map[string]any{
				"tools": g.listTools(),
			},
		}, false

	case "tools/call":
		res, rpcErr := g.callTool(ctx, req.Params)
		if rpcErr != nil {
			return rpcResponse{JSONRPC: "2.0", ID: req.ID, Error: rpcErr}, false
		}
		return rpcResponse{JSONRPC: "2.0", ID: req.ID, Result: res}, false

	default:
		return rpcResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Error:   &rpcError{Code: -32601, Message: fmt.Sprintf("method %q not found", req.Method)},
		}, false
	}
}

func (g *Gateway) listTools() []mcpTool {
	infos := app.AgentOps(g.cfg.Caller.Ops())
	tools := make([]mcpTool, 0, len(infos))
	for _, info := range infos {
		if !strings.HasPrefix(info.Op, "jarvis.") {
			continue
		}
		// Only advertise ops admitted in live agent mode (OpAgent and
		// OpProcessScoped). OpHumanOnly ops and jarvis.inputs.get are excluded
		// from tools/list and also refused by AdmitAgentLive on tools/call.
		if info.Class != app.OpAgent && info.Class != app.OpProcessScoped {
			continue
		}
		desc := fmt.Sprintf("Jarvis host-plane operation %s (class: %s)", info.Op, info.Class)
		if info.Async {
			desc += "; background job polled automatically"
		}
		if info.Note != "" {
			desc += ". " + info.Note
		}
		tools = append(tools, mcpTool{
			Name:        info.Op,
			Description: desc,
			InputSchema: map[string]any{
				"type":                 "object",
				"additionalProperties": true,
			},
		})
	}
	return tools
}

func (g *Gateway) callTool(ctx context.Context, rawParams json.RawMessage) (any, *rpcError) {
	var p struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	}
	if err := json.Unmarshal(rawParams, &p); err != nil {
		return nil, &rpcError{Code: -32602, Message: "invalid tools/call params: " + err.Error()}
	}
	if strings.TrimSpace(p.Name) == "" {
		return nil, &rpcError{Code: -32602, Message: "tools/call requires non-empty tool name"}
	}
	args := p.Arguments
	if len(args) == 0 || string(args) == "null" {
		args = json.RawMessage(`{}`)
	}

	// Gate through AdmitAgentLive before dispatching, preserving
	// OpHumanOnly-before-OpProcessScoped evaluation.
	if g.cfg.App != nil {
		if sErr := g.cfg.App.AdmitAgentLive(p.Name, args, g.cfg.Mode); sErr != nil {
			return nil, serveErrToRPC(sErr)
		}
	}

	callCtx, cancel := context.WithTimeout(ctx, defaultToolTimeout)
	defer cancel()

	res, sErr := g.cfg.Caller.Call(callCtx, p.Name, args)
	if sErr != nil {
		return nil, serveErrToRPC(sErr)
	}

	if app.AgentAsync(p.Name) {
		polled, pollErr := g.pollAsyncJob(callCtx, p.Name, res)
		if pollErr != nil {
			return nil, pollErr
		}
		res = polled
	}

	var structured any
	_ = json.Unmarshal(res, &structured)
	return map[string]any{
		"content": []map[string]any{
			{"type": "text", "text": string(res)},
		},
		"structuredContent": structured,
		"isError":           false,
	}, nil
}

func (g *Gateway) pollAsyncJob(ctx context.Context, op string, initial json.RawMessage) (json.RawMessage, *rpcError) {
	var job app.JobView
	if err := json.Unmarshal(initial, &job); err != nil || job.JobID == "" {
		return initial, nil
	}
	query, err := json.Marshal(struct {
		ID string `json:"id"`
	}{ID: job.JobID})
	if err != nil {
		return nil, &rpcError{Code: -32603, Message: err.Error()}
	}
	ticker := time.NewTicker(asyncPollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil, &rpcError{
				Code:    -32000,
				Message: fmt.Sprintf("%s job %s did not finish: %v", op, job.JobID, ctx.Err()),
			}
		case <-ticker.C:
		}
		raw, sErr := g.cfg.Caller.Call(ctx, "jarvis.job.get", query)
		if sErr != nil {
			return nil, serveErrToRPC(sErr)
		}
		if err := json.Unmarshal(raw, &job); err != nil {
			return nil, &rpcError{Code: -32603, Message: "decode jarvis.job.get: " + err.Error()}
		}
		switch job.Status {
		case "succeeded":
			return json.RawMessage(job.Result), nil
		case "failed", "cancelled":
			return nil, &rpcError{
				Code:    -32000,
				Message: fmt.Sprintf("%s %s: %s", op, job.Status, job.Error),
				Data:    map[string]any{"code": "E_JARVIS"},
			}
		}
	}
}

func serveErrToRPC(e *serve.Error) *rpcError {
	code := -32000
	switch e.Code {
	case app.ErrAgentRefused, app.ErrProcessScoped:
		code = -32003
	case serve.ErrBadRequest:
		code = -32602
	}
	return &rpcError{
		Code:    code,
		Message: e.Error(),
		Data:    map[string]any{"code": e.Code},
	}
}
