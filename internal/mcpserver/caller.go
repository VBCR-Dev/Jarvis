package mcpserver

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bharathvbcr/Jarvis/internal/app"
	"github.com/bharathvbcr/Manvi/manvi/serve"
)

const (
	maxResponseLineBytes = 16 << 20
	callerDialTimeout    = 5 * time.Second
)

// Caller invokes Jarvis host-plane operations on behalf of the MCP gateway.
type Caller interface {
	Call(ctx context.Context, op string, params json.RawMessage) (json.RawMessage, *serve.Error)
	Ops() []string
	Close() error
}

// ndjsonMux multiplexes concurrent NDJSON host-plane RPC calls over a single
// bidirectional stream (either an in-process pipe or a Unix socket connection),
// preventing controller-slot contention when multiple MCP clients connect at
// the same time.
type ndjsonMux struct {
	writeMu sync.Mutex
	w       io.Writer
	closer  func() error

	mu      sync.Mutex
	pending map[string]chan serve.Response
	closed  bool
	readErr error
	seq     atomic.Uint64
	done    chan struct{}
	ops     []string
}

func newNDJSONMux(ctx context.Context, r io.Reader, w io.Writer, closer func() error, hostName string) (*ndjsonMux, error) {
	m := &ndjsonMux{
		w:       w,
		closer:  closer,
		pending: make(map[string]chan serve.Response),
		done:    make(chan struct{}),
	}
	go m.readLoop(r)

	res, sErr := m.Call(ctx, serve.OpHello, json.RawMessage(fmt.Sprintf(`{"protocol":1,"host":%q}`, hostName)))
	if sErr != nil {
		_ = m.Close()
		return nil, fmt.Errorf("host-plane hello: %w", sErr)
	}
	var hello serve.HelloResult
	if err := json.Unmarshal(res, &hello); err != nil {
		_ = m.Close()
		return nil, fmt.Errorf("decode hello result: %w", err)
	}
	m.ops = hello.Ops
	return m, nil
}

func (m *ndjsonMux) Ops() []string {
	return append([]string(nil), m.ops...)
}

func (m *ndjsonMux) Call(ctx context.Context, op string, params json.RawMessage) (json.RawMessage, *serve.Error) {
	if len(params) == 0 {
		params = json.RawMessage(`{}`)
	}
	id := fmt.Sprintf("mcp-%d", m.seq.Add(1))
	ch := make(chan serve.Response, 1)

	m.mu.Lock()
	if m.closed {
		err := m.readErr
		m.mu.Unlock()
		if err == nil {
			err = errors.New("host-plane stream closed")
		}
		return nil, &serve.Error{Code: serve.ErrUnreachable, Message: err.Error(), Retryable: true}
	}
	m.pending[id] = ch
	m.mu.Unlock()

	defer func() {
		m.mu.Lock()
		delete(m.pending, id)
		m.mu.Unlock()
	}()

	line, err := json.Marshal(serve.Request{ID: id, Op: op, Params: params})
	if err != nil {
		return nil, &serve.Error{Code: serve.ErrBadRequest, Message: err.Error()}
	}
	line = append(line, '\n')

	m.writeMu.Lock()
	_, wErr := m.w.Write(line)
	m.writeMu.Unlock()
	if wErr != nil {
		return nil, &serve.Error{Code: serve.ErrUnreachable, Message: fmt.Sprintf("write %s: %v", op, wErr), Retryable: true}
	}

	select {
	case resp, ok := <-ch:
		if !ok {
			m.mu.Lock()
			rErr := m.readErr
			m.mu.Unlock()
			if rErr == nil {
				rErr = errors.New("host-plane connection closed")
			}
			return nil, &serve.Error{Code: serve.ErrUnreachable, Message: rErr.Error(), Retryable: true}
		}
		if !resp.OK {
			if resp.Error == nil {
				return nil, &serve.Error{Code: serve.ErrInternal, Message: "remote returned ok:false without error"}
			}
			return nil, resp.Error
		}
		return resp.Result, nil
	case <-ctx.Done():
		return nil, &serve.Error{Code: serve.ErrCancelled, Message: ctx.Err().Error()}
	}
}

func (m *ndjsonMux) readLoop(r io.Reader) {
	defer close(m.done)
	br := bufio.NewReaderSize(r, 64<<10)
	for {
		line, err := readBoundedLine(br, maxResponseLineBytes)
		if err != nil {
			m.failAll(err)
			return
		}
		var resp serve.Response
		if err := json.Unmarshal(line, &resp); err != nil {
			continue
		}
		m.mu.Lock()
		ch, ok := m.pending[resp.ID]
		if ok {
			delete(m.pending, resp.ID)
		}
		m.mu.Unlock()
		if ok {
			ch <- resp
		}
	}
}

func (m *ndjsonMux) failAll(err error) {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return
	}
	m.closed = true
	m.readErr = err
	for id, ch := range m.pending {
		close(ch)
		delete(m.pending, id)
	}
	m.mu.Unlock()
}

func (m *ndjsonMux) Close() error {
	var err error
	if m.closer != nil {
		err = m.closer()
	}
	m.failAll(errors.New("caller closed"))
	<-m.done
	return err
}

func readBoundedLine(r *bufio.Reader, limit int) ([]byte, error) {
	var line []byte
	for {
		chunk, err := r.ReadSlice('\n')
		line = append(line, chunk...)
		if len(line) > limit {
			return nil, fmt.Errorf("host-plane response exceeds %d bytes", limit)
		}
		if err == nil {
			return line, nil
		}
		if !errors.Is(err, bufio.ErrBufferFull) {
			return nil, err
		}
	}
}

// AppCaller runs an in-process agent-gated serve.Server over io.Pipe, allowing
// concurrent MCP clients to query Jarvis without occupying the Unix socket
// controller slot.
type AppCaller struct {
	mux    *ndjsonMux
	cancel context.CancelFunc
	served chan error
}

// NewAppCaller creates an in-process agent-gated Caller backed by a.
func NewAppCaller(ctx context.Context, a *app.App, mode app.AgentMode) (*AppCaller, error) {
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	srv := serve.New(outW, serve.Options{
		HardRules: true,
		Modules:   []serve.Module{a.AgentModule(mode)},
	})
	sctx, cancel := context.WithCancel(context.Background())
	served := make(chan error, 1)
	go func() {
		err := srv.Serve(sctx, inR)
		_ = outW.CloseWithError(io.EOF)
		served <- err
	}()
	closer := func() error {
		_ = inW.Close()
		cancel()
		var err error
		select {
		case err = <-served:
		case <-time.After(3 * time.Second):
		}
		_ = outR.Close()
		return err
	}
	mux, err := newNDJSONMux(ctx, outR, inW, closer, "jarvis-mcp-inproc")
	if err != nil {
		return nil, err
	}
	return &AppCaller{mux: mux, cancel: cancel, served: served}, nil
}

func (c *AppCaller) Call(ctx context.Context, op string, params json.RawMessage) (json.RawMessage, *serve.Error) {
	return c.mux.Call(ctx, op, params)
}

func (c *AppCaller) Ops() []string { return c.mux.Ops() }
func (c *AppCaller) Close() error  { return c.mux.Close() }

// SocketCaller multiplexes concurrent MCP calls over a single persistent Unix
// socket connection to `jarvis serve --listen`.
type SocketCaller struct {
	mux *ndjsonMux
}

// NewSocketCaller connects to a running `jarvis serve --listen` Unix socket.
func NewSocketCaller(ctx context.Context, socketPath string) (*SocketCaller, error) {
	dialer := net.Dialer{Timeout: callerDialTimeout}
	conn, err := dialer.DialContext(ctx, "unix", socketPath)
	if err != nil {
		return nil, fmt.Errorf("dial jarvis socket %s: %w", socketPath, err)
	}
	mux, err := newNDJSONMux(ctx, conn, conn, conn.Close, "jarvis-mcp-socket")
	if err != nil {
		return nil, err
	}
	return &SocketCaller{mux: mux}, nil
}

func (c *SocketCaller) Call(ctx context.Context, op string, params json.RawMessage) (json.RawMessage, *serve.Error) {
	return c.mux.Call(ctx, op, params)
}

func (c *SocketCaller) Ops() []string { return c.mux.Ops() }
func (c *SocketCaller) Close() error  { return c.mux.Close() }
