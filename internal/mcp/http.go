package mcp

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const maxHTTPBodyBytes = 16 << 20

// ValidateLoopbackAddr verifies that addr is strictly a 127.0.0.1:PORT
// loopback address and rejects wildcard (0.0.0.0, ::) or non-loopback hosts.
func ValidateLoopbackAddr(addr string) error {
	host, portStr, err := net.SplitHostPort(strings.TrimSpace(addr))
	if err != nil {
		return fmt.Errorf("invalid --http address %q: %w", addr, err)
	}
	if host != "127.0.0.1" {
		return fmt.Errorf("--http must bind strictly to 127.0.0.1, got %q", host)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port < 0 || port > 65535 {
		return fmt.Errorf("invalid --http port %q", portStr)
	}
	return nil
}

// NewHTTPHandler returns an http.Handler implementing Streamable HTTP MCP
// protected by constant-time Authorization: Bearer token authentication.
func NewHTTPHandler(s *Server, token string) http.Handler {
	mux := http.NewServeMux()
	handleMCP := func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodPost:
			body, err := io.ReadAll(io.LimitReader(r.Body, maxHTTPBodyBytes+1))
			if err != nil {
				writeJSONHTTPError(w, http.StatusBadRequest, "failed to read request body")
				return
			}
			if len(body) > maxHTTPBodyBytes {
				writeJSONHTTPError(w, http.StatusRequestEntityTooLarge, "request body exceeds size limit")
				return
			}
			respBytes, send := s.HandleMessage(r.Context(), body)
			if !send {
				w.WriteHeader(http.StatusAccepted)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(append(respBytes, '\n'))

		case http.MethodDelete:
			w.WriteHeader(http.StatusNoContent)

		default:
			w.Header().Set("Allow", "POST, DELETE")
			writeJSONHTTPError(w, http.StatusMethodNotAllowed, "method not allowed")
		}
	}
	mux.HandleFunc("/mcp", handleMCP)
	mux.HandleFunc("/", handleMCP)
	return bearerAuthMiddleware(token, mux)
}

func bearerAuthMiddleware(expectedToken string, next http.Handler) http.Handler {
	expected := []byte(expectedToken)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		const prefix = "Bearer "
		if len(expected) == 0 || !strings.HasPrefix(auth, prefix) {
			writeUnauthorized(w)
			return
		}
		provided := []byte(auth[len(prefix):])
		if subtle.ConstantTimeCompare(provided, expected) != 1 {
			writeUnauthorized(w)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func writeUnauthorized(w http.ResponseWriter) {
	w.Header().Set("WWW-Authenticate", "Bearer")
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusUnauthorized)
	_, _ = w.Write([]byte(`{"error":"unauthorized"}` + "\n"))
}

func writeJSONHTTPError(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = fmt.Fprintf(w, `{"error":%q}`+"\n", msg)
}

// ServeHTTP validates addr and token, binds strictly on 127.0.0.1, and serves
// Streamable HTTP MCP requests until ctx is cancelled.
func ServeHTTP(ctx context.Context, addr, token string, s *Server, onListen func(actualAddr string)) error {
	if err := ValidateLoopbackAddr(addr); err != nil {
		return err
	}
	if token == "" {
		return errors.New("JARVIS_MCP_TOKEN must be set for --http mode")
	}
	ln, err := net.Listen("tcp4", addr)
	if err != nil {
		return err
	}
	if onListen != nil {
		onListen(ln.Addr().String())
	}
	srv := &http.Server{
		Handler:           NewHTTPHandler(s, token),
		ReadHeaderTimeout: 10 * time.Second,
	}
	errCh := make(chan error, 1)
	go func() {
		err := srv.Serve(ln)
		if errors.Is(err, http.ErrServerClosed) {
			errCh <- nil
			return
		}
		errCh <- err
	}()
	select {
	case <-ctx.Done():
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutCtx)
		return <-errCh
	case err := <-errCh:
		return err
	}
}
