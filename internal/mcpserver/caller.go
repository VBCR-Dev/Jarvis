package mcpserver

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bharathvbcr/Jarvis/internal/app"
	"github.com/bharathvbcr/Manvi/manvi/serve"
)

// maxResponseLineBytes sits above the 16 MiB job-result bound with JSON overhead.
const maxResponseLineBytes = 64 << 20

// writeStall bounds one request write, so a host that stopped reading fails the
// call instead of holding it.
const writeStall = 30 * time.Second

// Caller invokes Jarvis host-plane operations on behalf of the MCP server.
type Caller interface {
	Call(ctx context.Context, op string, params json.RawMessage) (json.RawMessage, *serve.Error)
	Close() error
}

// ndjsonMux multiplexes concurrent NDJSON host-plane calls over one
// bidirectional stream: an in-process pipe or a Unix socket connection.
type ndjsonMux struct {
	w       io.Writer
	closer  func() error
	writing chan struct{} // held by the one request being written

	mu      sync.Mutex
	pending map[string]chan serve.Response
	closed  bool
	readErr error
	seq     atomic.Uint64
	done    chan struct{}
}

func newNDJSONMux(r io.Reader, w io.Writer, closer func() error) *ndjsonMux {
	m := &ndjsonMux{
		w:       w,
		closer:  sync.OnceValue(closer),
		writing: make(chan struct{}, 1),
		pending: make(map[string]chan serve.Response),
		done:    make(chan struct{}),
	}
	go m.readLoop(r)
	return m
}

func (m *ndjsonMux) hello(ctx context.Context) *serve.Error {
	_, err := m.Call(ctx, serve.OpHello, json.RawMessage(`{"protocol":1,"host":"jarvis-mcp"}`))
	return err
}

func unreachable(format string, args ...any) *serve.Error {
	return &serve.Error{Code: serve.ErrUnreachable, Message: fmt.Sprintf(format, args...), Retryable: true}
}

func (m *ndjsonMux) Call(ctx context.Context, op string, params json.RawMessage) (json.RawMessage, *serve.Error) {
	if len(params) == 0 {
		params = json.RawMessage(`{}`)
	}
	id := fmt.Sprintf("mcp-%d", m.seq.Add(1))
	line, err := json.Marshal(serve.Request{ID: id, Op: op, Params: params})
	if err != nil {
		return nil, &serve.Error{Code: serve.ErrBadRequest, Message: err.Error()}
	}
	line = append(line, '\n')
	ch := make(chan serve.Response, 1)

	m.mu.Lock()
	if m.closed {
		err := m.readErr
		m.mu.Unlock()
		return nil, unreachable("host-plane stream closed: %v", err)
	}
	m.pending[id] = ch
	m.mu.Unlock()
	defer func() {
		m.mu.Lock()
		delete(m.pending, id)
		m.mu.Unlock()
	}()

	select {
	case m.writing <- struct{}{}:
	case <-ctx.Done():
		return nil, contextError(ctx, op)
	}
	written := make(chan error, 1)
	// In its own goroutine: a host busy with a slow request does not read the
	// next one, and this call must still end when ctx does.
	go func() {
		err := m.write(line)
		<-m.writing
		written <- err
	}()
	select {
	case err := <-written:
		if err != nil {
			// The host may have read part of a line; nothing after it can be told
			// apart from a corrupt stream.
			m.failAll(err)
			_ = m.closer()
			return nil, unreachable("write %s: %v", op, err)
		}
	case <-ctx.Done():
		return nil, contextError(ctx, op)
	}
	select {
	case resp, ok := <-ch:
		if !ok {
			m.mu.Lock()
			err := m.readErr
			m.mu.Unlock()
			// Not retryable: the host may have run op before the stream ended.
			return nil, &serve.Error{Code: serve.ErrUnreachable, Message: fmt.Sprintf("host-plane connection closed before %s was answered, so it may or may not have run: %v", op, err)}
		}
		if !resp.OK {
			if resp.Error == nil {
				return nil, &serve.Error{Code: serve.ErrInternal, Message: "host returned ok:false without an error"}
			}
			return nil, resp.Error
		}
		return resp.Result, nil
	case <-ctx.Done():
		return nil, contextError(ctx, op)
	}
}

func (m *ndjsonMux) write(line []byte) error {
	if conn, ok := m.w.(interface{ SetWriteDeadline(time.Time) error }); ok {
		if err := conn.SetWriteDeadline(time.Now().Add(writeStall)); err != nil {
			return err
		}
	}
	_, err := m.w.Write(line)
	return err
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
			m.failAll(fmt.Errorf("malformed host-plane response: %w", err))
			_ = m.closer()
			return
		}
		m.mu.Lock()
		ch, ok := m.pending[resp.ID]
		delete(m.pending, resp.ID)
		m.mu.Unlock()
		if ok {
			ch <- resp
		}
	}
}

func (m *ndjsonMux) isClosed() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.closed
}

func (m *ndjsonMux) failAll(err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return
	}
	m.closed = true
	m.readErr = err
	for id, ch := range m.pending {
		close(ch)
		delete(m.pending, id)
	}
}

func (m *ndjsonMux) Close() error {
	m.failAll(errors.New("caller closed"))
	err := m.closer()
	<-m.done
	return err
}

// readBoundedLine reads one newline-terminated line of at most limit bytes. A
// final line without a newline is returned with io.EOF.
func readBoundedLine(r *bufio.Reader, limit int) ([]byte, error) {
	var line []byte
	for {
		chunk, err := r.ReadSlice('\n')
		if len(line)+len(chunk) > limit {
			return nil, fmt.Errorf("line exceeds %d bytes", limit)
		}
		line = append(line, chunk...)
		if err == nil || !errors.Is(err, bufio.ErrBufferFull) {
			return line, err
		}
	}
}

// AppCaller reaches an App in this process through its own agent-gated
// serve.Server over pipes, so it needs no controller slot on any socket.
type AppCaller struct {
	mux *ndjsonMux
}

// NewAppCaller creates an in-process agent-gated Caller backed by a. ctx bounds
// only the handshake.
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
		// Unblock a caller mid-write to a server that has stopped reading.
		_ = inR.CloseWithError(io.ErrClosedPipe)
		_ = outW.CloseWithError(io.EOF)
		served <- err
	}()
	closer := func() error {
		_ = inW.Close()
		cancel()
		defer func() { _ = outR.Close() }()
		select {
		case err := <-served:
			return err
		case <-time.After(3 * time.Second):
			return errors.New("in-process host plane did not stop within 3s")
		}
	}
	mux := newNDJSONMux(outR, inW, closer)
	if err := mux.hello(ctx); err != nil {
		return nil, errors.Join(fmt.Errorf("host-plane hello: %w", err), mux.Close())
	}
	return &AppCaller{mux: mux}, nil
}

func (c *AppCaller) Call(ctx context.Context, op string, params json.RawMessage) (json.RawMessage, *serve.Error) {
	return c.mux.Call(ctx, op, params)
}

func (c *AppCaller) Close() error { return c.mux.Close() }
