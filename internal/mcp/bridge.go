package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/bharathvbcr/Jarvis/internal/app"
	"github.com/bharathvbcr/Manvi/manvi/serve"
)

// DefaultQueryTimeout bounds read-only bridge queries so a stalled host cannot
// wedge an agent indefinitely. Mutating/interactive calls are not bounded by
// this timeout.
const DefaultQueryTimeout = 10 * time.Second

// BridgeConfig configures a local MCP Bridge.
type BridgeConfig struct {
	Root         string
	Broker       string
	Verifier     string
	Bank         string
	Mode         app.AgentMode
	QueryTimeout time.Duration
}

// Bridge routes MCP operations to a live `jarvis serve` host over the
// authenticated owner-only control channel, falling back to an in-process
// app.App session when no workbench host is listening.
type Bridge struct {
	cfg          BridgeConfig
	queryTimeout time.Duration

	mu       sync.Mutex
	fallback *app.App
	closed   bool
}

// NewBridge constructs a Bridge for cfg.
func NewBridge(cfg BridgeConfig) (*Bridge, error) {
	absRoot, err := filepath.Abs(cfg.Root)
	if err != nil {
		return nil, err
	}
	cfg.Root = absRoot
	if _, err := app.ParseAgentMode(string(cfg.Mode)); err != nil {
		return nil, err
	}
	qt := cfg.QueryTimeout
	if qt <= 0 {
		qt = DefaultQueryTimeout
	}
	return &Bridge{
		cfg:          cfg,
		queryTimeout: qt,
	}, nil
}

// Call executes op with params. When readOnly is true, the call is bounded by
// QueryTimeout (default 10s). Mutating or interactive control calls are not
// bounded by QueryTimeout and instead follow ctx.
func (b *Bridge) Call(ctx context.Context, op string, params json.RawMessage, readOnly bool) (json.RawMessage, *serve.Error, error) {
	callCtx := ctx
	var cancel context.CancelFunc
	if readOnly {
		callCtx, cancel = context.WithTimeout(ctx, b.queryTimeout)
		defer cancel()
	}

	// Attempt to bridge to a live `jarvis serve` host if its control token is present.
	token, tokErr := readControlToken(b.cfg.Root)
	if tokErr == nil {
		resp, connected, err := sendControlRequest(callCtx, b.cfg.Root, token, controlRequest{
			Op:     op,
			Params: params,
			Mode:   b.cfg.Mode,
		})
		if err == nil {
			if !resp.OK {
				return nil, resp.Error, nil
			}
			return resp.Result, nil, nil
		}
		if connected {
			var netErr net.Error
			if errors.Is(err, context.DeadlineExceeded) ||
				errors.Is(callCtx.Err(), context.DeadlineExceeded) ||
				errors.Is(err, os.ErrDeadlineExceeded) ||
				(errors.As(err, &netErr) && netErr.Timeout()) {
				return nil, &serve.Error{
					Code:    "E_TIMEOUT",
					Message: fmt.Sprintf("%s timed out after %s waiting for jarvis serve", op, b.queryTimeout),
				}, nil
			}
			return nil, nil, err
		}
		// Not connected (stale socket/endpoint or host stopped): fall back to in-process app.App.
	} else if !errors.Is(tokErr, os.ErrNotExist) {
		// Unreadable token file (e.g., permission error): surface rather than silently bypassing.
		return nil, nil, tokErr
	}

	a, err := b.getOrCreateFallback()
	if err != nil {
		return nil, nil, err
	}
	res, srvErr := dispatchAppOp(callCtx, a, op, params, b.cfg.Mode)
	if srvErr != nil {
		return nil, srvErr, nil
	}
	return res, nil, nil
}

func (b *Bridge) getOrCreateFallback() (*app.App, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return nil, errors.New("bridge is closed")
	}
	if b.fallback != nil {
		return b.fallback, nil
	}
	a, err := app.New(context.Background(), app.Config{
		Root:     b.cfg.Root,
		Broker:   b.cfg.Broker,
		Verifier: b.cfg.Verifier,
		Bank:     b.cfg.Bank,
		Operator: operatorForMode(b.cfg.Mode),
	})
	if err != nil {
		return nil, err
	}
	b.fallback = a
	return a, nil
}

// FallbackApp returns the in-process fallback App if it has been created
// (primarily for tests).
func (b *Bridge) FallbackApp() *app.App {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.fallback
}

// Close closes any in-process fallback App created by this bridge.
func (b *Bridge) Close() error {
	b.mu.Lock()
	b.closed = true
	a := b.fallback
	b.fallback = nil
	b.mu.Unlock()
	if a != nil {
		return a.Close()
	}
	return nil
}
