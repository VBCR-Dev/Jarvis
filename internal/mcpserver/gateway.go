package mcpserver

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/bharathvbcr/Jarvis/internal/app"
)

const (
	maxHTTPBodyBytes = 4 << 20
	tokenFilePerm    = 0o600
	stateDirPerm     = 0o700
	// maxWSInFlight bounds the messages of one WebSocket answered at once.
	maxWSInFlight = 8
)

// Config configures the loopback-only HTTP and WebSocket gateway.
type Config struct {
	// ListenAddr is 127.0.0.1:PORT; port 0 picks a free one.
	ListenAddr string
	// TokenFile is the absolute path the per-launch random bearer token is
	// written to with mode 0600. Empty uses mcp-PORT.token in the user's private
	// state directory.
	TokenFile string
	// Server answers the messages. Required.
	Server *Server
	// Log receives startup and failure diagnostics, never the token.
	Log io.Writer
	// EventBufferSize optionally bounds each SSE or WebSocket subscriber's
	// notification queue. Zero uses app.DefaultEventBufferSize.
	EventBufferSize int
	// WriteTimeout optionally bounds a single SSE or WebSocket notification
	// write. Zero uses writeStall.
	WriteTimeout time.Duration
}

// Gateway serves MCP over loopback HTTP (POST /mcp, GET /mcp SSE) and
// WebSocket (GET /mcp/ws, or GET /mcp with an upgrade).
type Gateway struct {
	cfg       Config
	listener  net.Listener
	server    *http.Server
	token     string
	tokenFile string
	ctx       context.Context
	cancel    context.CancelFunc

	mu       sync.Mutex
	closed   bool
	socks    map[*wsConn]struct{} // hijacked, so http.Server no longer closes them
	sseConns map[*http.ResponseController]struct{}

	closeOnce sync.Once
	closeErr  error
}

// Start binds 127.0.0.1, writes a fresh bearer token to a 0600 file, and serves
// in the background until Close.
func Start(cfg Config) (*Gateway, error) {
	if cfg.Server == nil {
		return nil, errors.New("the MCP gateway requires a Server")
	}
	if cfg.Log == nil {
		cfg.Log = io.Discard
	}
	if err := ValidateLoopbackAddr(cfg.ListenAddr); err != nil {
		return nil, err
	}
	token, err := generateBearerToken()
	if err != nil {
		return nil, err
	}
	// Bind first: a launch that cannot serve must not replace the token of the
	// gateway that already does.
	ln, err := net.Listen("tcp4", cfg.ListenAddr)
	if err != nil {
		return nil, fmt.Errorf("listen %s: %w", cfg.ListenAddr, err)
	}
	tokenPath, err := resolveTokenFile(cfg.TokenFile, ln.Addr().(*net.TCPAddr).Port)
	if err == nil {
		err = writeTokenFile(tokenPath, token)
	}
	if err != nil {
		return nil, errors.Join(err, ln.Close())
	}

	ctx, cancel := context.WithCancel(context.Background())
	g := &Gateway{
		cfg: cfg, listener: ln, token: token, tokenFile: tokenPath,
		ctx: ctx, cancel: cancel,
		socks:    map[*wsConn]struct{}{},
		sseConns: map[*http.ResponseController]struct{}{},
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/mcp", g.handleMCP)
	mux.HandleFunc("/mcp/ws", g.handleMCPWS)
	mux.HandleFunc("/healthz", g.handleHealthz)
	g.server = &http.Server{
		Handler:           g.authMiddleware(mux),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		IdleTimeout:       2 * time.Minute,
		BaseContext:       func(net.Listener) context.Context { return ctx },
	}
	_, _ = fmt.Fprintf(cfg.Log, "jarvis mcp: listening on http://%s/mcp (ws://%s/mcp/ws); bearer token file %s\n", ln.Addr(), ln.Addr(), tokenPath)
	go func() {
		if err := g.server.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			_, _ = fmt.Fprintf(cfg.Log, "jarvis mcp: gateway stopped: %v\n", err)
		}
	}()
	return g, nil
}

// Addr returns the bound loopback address (127.0.0.1:PORT).
func (g *Gateway) Addr() string { return g.listener.Addr().String() }

// TokenFile returns the path of the 0600 file holding this launch's token.
func (g *Gateway) TokenFile() string { return g.tokenFile }

// Close cancels calls in flight, disconnects every client, and removes the token
// file if it still holds this launch's token.
func (g *Gateway) Close(ctx context.Context) error {
	g.closeOnce.Do(func() {
		g.cancel()
		g.mu.Lock()
		g.closed = true
		for ws := range g.socks {
			_ = ws.Close()
		}
		now := time.Now()
		for rc := range g.sseConns {
			_ = rc.SetWriteDeadline(now)
		}
		g.mu.Unlock()
		err := g.server.Shutdown(ctx)
		if err != nil {
			err = errors.Join(err, g.server.Close())
		}
		g.closeErr = errors.Join(err, removeTokenFile(g.tokenFile, g.token))
	})
	return g.closeErr
}

// track registers ws to be closed with the gateway, or reports that the gateway
// already is.
func (g *Gateway) track(ws *wsConn) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.closed {
		return false
	}
	g.socks[ws] = struct{}{}
	return true
}

func (g *Gateway) untrack(ws *wsConn) {
	g.mu.Lock()
	delete(g.socks, ws)
	g.mu.Unlock()
}

func (g *Gateway) trackSSE(rc *http.ResponseController) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.closed {
		return false
	}
	g.sseConns[rc] = struct{}{}
	return true
}

func (g *Gateway) untrackSSE(rc *http.ResponseController) {
	g.mu.Lock()
	delete(g.sseConns, rc)
	g.mu.Unlock()
}

func (g *Gateway) eventBufferSize() int {
	if g.cfg.EventBufferSize > 0 {
		return g.cfg.EventBufferSize
	}
	return app.DefaultEventBufferSize
}

func (g *Gateway) writeTimeout() time.Duration {
	if g.cfg.WriteTimeout > 0 {
		return g.cfg.WriteTimeout
	}
	return writeStall
}

func removeTokenFile(path, token string) error {
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if strings.TrimSpace(string(raw)) != token {
		return nil // another gateway was given the same file and now owns it
	}
	return os.Remove(path)
}

// ValidateLoopbackAddr accepts only 127.0.0.1:PORT. Port 0 picks a free one.
func ValidateLoopbackAddr(addr string) error {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("gateway address %q: %w", addr, err)
	}
	if host != "127.0.0.1" {
		return fmt.Errorf("the gateway binds only to 127.0.0.1, not %q", host)
	}
	if _, err := strconv.ParseUint(port, 10, 16); err != nil {
		return fmt.Errorf("gateway port %q is not a number from 0 to 65535 (0 picks a free port)", port)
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

// ValidateTokenFile checks a user-supplied token file path; empty is the default.
func ValidateTokenFile(path string) error {
	if path != "" && (!filepath.IsAbs(path) || strings.ContainsRune(path, 0)) {
		return errors.New("the gateway token file needs an absolute path")
	}
	return nil
}

// resolveTokenFile names the default file by port, which one live gateway holds
// at a time, so starting a second gateway cannot replace the first one's token.
func resolveTokenFile(explicit string, port int) (string, error) {
	if err := ValidateTokenFile(explicit); err != nil {
		return "", err
	}
	if explicit != "" {
		return filepath.Clean(explicit), nil
	}
	dir, err := app.StateDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, fmt.Sprintf("mcp-%d.token", port)), nil
}

// writeTokenFile installs the token with mode 0600 whatever the directory's own
// mode is; a directory that already exists is the user's and is left as it is.
func writeTokenFile(path, token string) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, stateDirPerm); err != nil {
		return fmt.Errorf("create state dir %s: %w", dir, err)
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

func (g *Gateway) handleMCP(w http.ResponseWriter, r *http.Request) {
	if isWebSocketUpgrade(r) {
		g.handleMCPWS(w, r)
		return
	}
	if r.Method == http.MethodGet {
		g.handleMCPSSE(w, r)
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodGet+", "+http.MethodPost)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxHTTPBodyBytes))
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			http.Error(w, "request too large", http.StatusRequestEntityTooLarge)
			return
		}
		http.Error(w, "read error", http.StatusBadRequest)
		return
	}
	sessionID := strings.TrimSpace(r.Header.Get("Mcp-Session-Id"))
	ctx := withSubscriptionSet(r.Context(), g.cfg.Server.sessionSubs(sessionID))
	out := g.cfg.Server.Handle(ctx, body)
	if sessionID != "" {
		w.Header().Set("Mcp-Session-Id", sessionID)
	}
	if out == nil {
		w.WriteHeader(http.StatusAccepted)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(out)
}

func acceptsEventStream(accept string) bool {
	trimmed := strings.TrimSpace(accept)
	if trimmed == "" {
		return true
	}
	for _, part := range strings.Split(trimmed, ",") {
		media, _, _ := strings.Cut(part, ";")
		media = strings.ToLower(strings.TrimSpace(media))
		if media == "text/event-stream" || media == "*/*" || media == "text/*" {
			return true
		}
	}
	return false
}

func (g *Gateway) handleMCPSSE(w http.ResponseWriter, r *http.Request) {
	if !acceptsEventStream(r.Header.Get("Accept")) {
		http.Error(w, "not acceptable: text/event-stream required", http.StatusNotAcceptable)
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}
	var querySubs *subscriptionSet
	if uris := r.URL.Query()["uri"]; len(uris) > 0 {
		querySubs = newSubscriptionSet()
		for _, uri := range uris {
			if err := app.ValidateResourceURI(uri); err != nil {
				http.Error(w, "invalid uri: "+err.Error(), http.StatusBadRequest)
				return
			}
			querySubs.Add(uri)
		}
	}
	sessionID := strings.TrimSpace(r.Header.Get("Mcp-Session-Id"))
	sessionSubs := g.cfg.Server.sessionSubs(sessionID)
	rc := http.NewResponseController(w)
	if !g.trackSSE(rc) {
		return
	}
	defer g.untrackSSE(rc)

	sub := g.cfg.Server.SubscribeEvents(g.eventBufferSize())
	defer sub.Close()

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	if sessionID != "" {
		w.Header().Set("Mcp-Session-Id", sessionID)
	}
	w.WriteHeader(http.StatusOK)
	flusher.Flush()

	matches := func(eventURI string) bool {
		if querySubs != nil && querySubs.Matches(eventURI) {
			return true
		}
		return sessionSubs.Matches(eventURI)
	}
	for {
		select {
		case <-r.Context().Done():
			return
		case <-g.ctx.Done():
			return
		case ev, ok := <-sub.Events():
			if !ok {
				return
			}
			if !matches(ev.URI) {
				continue
			}
			payload, emit := encodeResourceNotification(ev)
			if !emit {
				continue
			}
			_ = rc.SetWriteDeadline(time.Now().Add(g.writeTimeout()))
			if _, err := fmt.Fprintf(w, "event: message\ndata: %s\n\n", payload); err != nil {
				return
			}
			flusher.Flush()
		}
	}
}

func (g *Gateway) handleMCPWS(w http.ResponseWriter, r *http.Request) {
	ws, err := upgradeWebSocket(w, r)
	if err != nil {
		return
	}
	ws.writeTimeout = g.writeTimeout()
	defer func() { _ = ws.Close() }()
	if !g.track(ws) {
		return
	}
	defer g.untrack(ws)

	subs := newSubscriptionSet()
	ctx, cancel := context.WithCancel(withSubscriptionSet(g.ctx, subs))
	sub := g.cfg.Server.SubscribeEvents(g.eventBufferSize())
	var wg sync.WaitGroup
	// The peer is gone (or broke the protocol) once reading fails, so nobody is
	// left to answer: cancel, close subscription, then wait for goroutines.
	defer wg.Wait()
	defer sub.Close()
	defer cancel()

	wg.Go(func() {
		for {
			select {
			case <-ctx.Done():
				return
			case ev, ok := <-sub.Events():
				if !ok {
					if sub.Dropped() {
						_ = ws.Close()
					}
					return
				}
				if !subs.Matches(ev.URI) {
					continue
				}
				payload, emit := encodeResourceNotification(ev)
				if !emit {
					continue
				}
				if err := ws.WriteText(payload); err != nil {
					_ = ws.Close()
					return
				}
			}
		}
	})

	slots := make(chan struct{}, maxWSInFlight)
	for {
		msg, err := ws.ReadText()
		if err != nil {
			return
		}
		slots <- struct{}{}
		wg.Go(func() {
			defer func() { <-slots }()
			if out := g.cfg.Server.Handle(ctx, msg); out != nil {
				_ = ws.WriteText(out)
			}
		})
	}
}
