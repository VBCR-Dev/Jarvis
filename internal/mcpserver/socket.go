package mcpserver

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/bharathvbcr/Jarvis/internal/app"
	"github.com/bharathvbcr/Jarvis/internal/filelock"
	"github.com/bharathvbcr/Manvi/manvi/serve"
)

const (
	callerDialTimeout = 5 * time.Second
	hostStartTimeout  = 15 * time.Second
	startPollInterval = 25 * time.Millisecond
	busyPollInterval  = 50 * time.Millisecond
	connectAttempts   = 3
	// maxSocketPath matches serve.ListenSocket's own bound on a socket path.
	maxSocketPath = 100

	// SocketEnv overrides the default agent socket path for a host and the MCP
	// clients that look for it.
	SocketEnv = "JARVIS_MCP_SOCKET"
)

// busyWait bounds how long a call queues behind another client that controls the
// host. A variable only so that a test can shorten it.
var busyWait = 10 * time.Second

// SocketsSupported reports whether this platform can host and authenticate the
// agent socket (serve.ListenSocket refuses elsewhere).
func SocketsSupported() bool { return runtime.GOOS == "linux" || runtime.GOOS == "darwin" }

// AgentSocketPath is the agent socket for root and mode: explicit, else
// $JARVIS_MCP_SOCKET, else a per-user, per-root path. A default-mode and a yolo
// host have different default paths, so a client meets a host of its own mode.
//
// The default depends only on TMPDIR, the user and the root. It must be the same
// for a host started by a desktop session and a client started by an agent
// harness, which passes few variables through (XDG_RUNTIME_DIR is not one).
func AgentSocketPath(explicit, root string, mode app.AgentMode) (string, error) {
	raw := strings.TrimSpace(explicit)
	if raw == "" {
		raw = strings.TrimSpace(os.Getenv(SocketEnv))
	}
	if raw != "" {
		if !filepath.IsAbs(raw) || strings.ContainsRune(raw, 0) {
			return "", errors.New("the agent socket needs an absolute path")
		}
		cleaned := filepath.Clean(raw)
		if len(cleaned) > maxSocketPath {
			return "", fmt.Errorf("the agent socket path is %d bytes; a unix socket address holds at most %d", len(cleaned), maxSocketPath)
		}
		return cleaned, nil
	}
	resolved, err := filepath.EvalSymlinks(root)
	if err != nil {
		return "", fmt.Errorf("product root: %w", err)
	}
	sum := sha256.Sum256([]byte(resolved))
	name := hex.EncodeToString(sum[:8])
	if mode == app.AgentModeYolo {
		name += "-yolo"
	}
	dir := fmt.Sprintf("jarvis-%d", os.Geteuid())
	base := os.TempDir()
	path, bound := filepath.Join(base, dir, name+".sock"), ""
	// The host binds the path with its links resolved, which can be longer:
	// macOS keeps its temporary folders under /var, a link to /private/var.
	if real, err := filepath.EvalSymlinks(base); err == nil {
		bound = filepath.Join(real, dir, name+".sock")
	}
	if !filepath.IsAbs(path) || max(len(path), len(bound)) > maxSocketPath {
		path = filepath.Join("/tmp", dir, name+".sock")
	}
	return path, nil
}

// checkSocket reports whether path may be dialed: a socket this user owns, in a
// real directory only this user can enter. The host checks who connects; this is
// the other half, so that a directory another user made first in a shared /tmp
// cannot put an impostor in front of a client's inputs.
func checkSocket(path string) error {
	if err := checkSocketDir(filepath.Dir(path)); err != nil {
		return err
	}
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSocket == 0 || !ownedByUser(info) {
		return fmt.Errorf("%s is not a socket owned by this user", path)
	}
	return nil
}

func checkSocketDir(dir string) error {
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	switch {
	case !info.IsDir():
		return fmt.Errorf("%s is not a real directory", dir)
	case !ownedByUser(info):
		return fmt.Errorf("%s is not owned by this user", dir)
	case info.Mode().Perm()&0o077 != 0:
		return fmt.Errorf("%s is accessible to other users (mode %04o)", dir, info.Mode().Perm())
	}
	return nil
}

func dialSocket(ctx context.Context, path string) (net.Conn, error) {
	if err := checkSocket(path); err != nil {
		return nil, err
	}
	dialer := net.Dialer{Timeout: callerDialTimeout}
	return dialer.DialContext(ctx, "unix", path)
}

// SocketConfig configures a SocketCaller.
type SocketConfig struct {
	// Path is the agent socket of a `jarvis serve` host.
	Path string
	// Start launches a host on Path when none answers, and returns a channel that
	// receives its exit. Nil never starts one.
	Start func() (exited <-chan error, err error)
}

// SocketCaller reaches a `jarvis serve` host over its agent socket. A socket has
// one controlling client at a time, so the caller connects when a call arrives,
// shares that connection between calls in flight, and leaves when the last one is
// answered: several MCP servers can then use one host in turn.
type SocketCaller struct {
	cfg SocketConfig
	// connecting admits one connection attempt at a time.
	connecting chan struct{}

	mu     sync.Mutex
	cur    *sharedMux
	closed bool
}

type sharedMux struct {
	*ndjsonMux
	refs int // guarded by SocketCaller.mu
}

// NewSocketCaller returns a Caller for cfg. It connects on the first call.
func NewSocketCaller(cfg SocketConfig) *SocketCaller {
	return &SocketCaller{cfg: cfg, connecting: make(chan struct{}, 1)}
}

func (c *SocketCaller) Call(ctx context.Context, op string, params json.RawMessage) (json.RawMessage, *serve.Error) {
	m, sErr := c.acquire(ctx)
	if sErr != nil {
		return nil, sErr
	}
	defer c.release(m)
	return m.Call(ctx, op, params)
}

// Close ends the caller. It does not stop the host, which other clients may use.
func (c *SocketCaller) Close() error {
	c.mu.Lock()
	c.closed = true
	m := c.cur
	c.cur = nil
	c.mu.Unlock()
	if m != nil {
		return m.Close()
	}
	return nil
}

func (c *SocketCaller) share() (*sharedMux, *serve.Error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return nil, unreachable("caller closed")
	}
	if c.cur == nil || c.cur.isClosed() {
		return nil, nil
	}
	c.cur.refs++
	return c.cur, nil
}

func (c *SocketCaller) acquire(ctx context.Context) (*sharedMux, *serve.Error) {
	select {
	case c.connecting <- struct{}{}:
		defer func() { <-c.connecting }()
	case <-ctx.Done():
		return nil, contextError(ctx, "connecting to the Jarvis host")
	}
	if m, err := c.share(); m != nil || err != nil {
		return m, err
	}
	mux, sErr := c.connect(ctx)
	if sErr != nil {
		return nil, sErr
	}
	m := &sharedMux{ndjsonMux: mux, refs: 1}
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		_ = mux.Close()
		return nil, unreachable("caller closed")
	}
	c.cur = m
	c.mu.Unlock()
	return m, nil
}

func (c *SocketCaller) release(m *sharedMux) {
	c.mu.Lock()
	m.refs--
	last := m.refs == 0
	if last && c.cur == m {
		c.cur = nil
	}
	c.mu.Unlock()
	if last {
		_ = m.Close()
	}
}

// connect opens a connection that controls the host. A host that goes away
// before hello is answered (an idle exit racing this call) has run nothing, so
// connecting again is safe; nothing after hello is ever retried.
func (c *SocketCaller) connect(ctx context.Context) (*ndjsonMux, *serve.Error) {
	var last *serve.Error
	for range connectAttempts {
		conn, err := c.dial(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return nil, contextError(ctx, "connecting to the Jarvis host")
			}
			return nil, unreachable("jarvis host at %s: %v", c.cfg.Path, err)
		}
		mux := newNDJSONMux(conn, conn, conn.Close)
		last = helloWhenFree(ctx, mux)
		if last == nil {
			return mux, nil
		}
		_ = mux.Close()
		if last.Code != serve.ErrUnreachable {
			return nil, last
		}
		select {
		case <-ctx.Done():
			return nil, contextError(ctx, "connecting to the Jarvis host")
		case <-time.After(busyPollInterval):
		}
	}
	return nil, last
}

// helloWhenFree says hello, waiting its turn while another client controls the
// host. The connection keeps its place in the host's queue, so waiters are
// served in order.
func helloWhenFree(ctx context.Context, mux *ndjsonMux) *serve.Error {
	deadline := time.Now().Add(busyWait)
	for {
		err := mux.hello(ctx)
		if err == nil || err.Code != serve.ErrControllerBusy || !err.Retryable || time.Now().After(deadline) {
			return err
		}
		select {
		case <-ctx.Done():
			return contextError(ctx, "waiting for the Jarvis host")
		case <-time.After(busyPollInterval):
		}
	}
}

func (c *SocketCaller) dial(ctx context.Context) (net.Conn, error) {
	conn, err := dialSocket(ctx, c.cfg.Path)
	if err == nil || c.cfg.Start == nil || !hostAbsent(err) {
		return conn, err
	}
	exited, err := c.cfg.Start()
	if err != nil {
		return nil, fmt.Errorf("start host: %w", err)
	}
	timeout := time.NewTimer(hostStartTimeout)
	defer timeout.Stop()
	// A new host exits at once when it cannot have the socket's lock: an old one
	// that no longer listens keeps it until its runs have stopped, and one that
	// another client started a moment earlier may have won it. So an exit is
	// final only when a second host exits too with nobody holding the lock.
	starts, contended := 1, false
	var exitErr error
	for {
		if conn, err = dialSocket(ctx, c.cfg.Path); err == nil {
			return conn, nil
		}
		if exited == nil {
			switch {
			case socketLockHeld(c.cfg.Path):
				contended = true
			case starts > 1 && !contended:
				return nil, fmt.Errorf("host exited before it was listening (%v); `jarvis logs` has its log", exitErr)
			default:
				var startErr error
				if exited, startErr = c.cfg.Start(); startErr != nil {
					return nil, fmt.Errorf("start host: %w", startErr)
				}
				starts++
				contended = false
			}
		}
		select {
		case exitErr = <-exited:
			exited = nil
		case <-timeout.C:
			return nil, fmt.Errorf("host was not listening after %s: %w", hostStartTimeout, err)
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(startPollInterval):
		}
	}
}

// socketLockHeld reports whether a host holds the lock serve.ListenSocket keeps
// beside its socket.
func socketLockHeld(path string) bool {
	if checkSocketDir(filepath.Dir(path)) != nil {
		return false
	}
	once, cancel := context.WithCancel(context.Background())
	cancel() // one attempt, no waiting
	unlock, err := filelock.Lock(once, path+".lock")
	if err != nil {
		return errors.Is(err, context.Canceled)
	}
	unlock()
	return false
}

// hostAbsent reports a dial failure that means no host is there. Any other (an
// unsafe directory, a file that is not a socket) is a reason not to start one.
func hostAbsent(err error) bool {
	return errors.Is(err, fs.ErrNotExist) || connectionRefused(err)
}
