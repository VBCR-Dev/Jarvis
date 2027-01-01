//go:build linux || darwin

package mcpserver

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/Jarvis/internal/app"
	"github.com/bharathvbcr/Jarvis/internal/filelock"
	"github.com/bharathvbcr/Manvi/manvi/serve"
)

// socketDir is short: a unix socket address holds about 100 bytes.
func socketDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "jsk-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

func listenAgent(t *testing.T, a *app.App, path string, mode app.AgentMode) (stop func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	srv, err := serve.ListenSocket(ctx, serve.SocketConfig{
		Path:     path,
		Options:  serve.Options{HardRules: true, Modules: []serve.Module{a.AgentModule(mode)}},
		IdleExit: time.Minute,
	})
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		if err := srv.Serve(ctx); err != nil {
			t.Errorf("Serve: %v", err)
		}
	}()
	stop = func() { cancel(); <-done }
	t.Cleanup(stop)
	return stop
}

func TestAgentSocketPath(t *testing.T) {
	t.Setenv(SocketEnv, "")
	root := t.TempDir()
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(root, link); err != nil {
		t.Fatal(err)
	}
	path := func(explicit, root string, mode app.AgentMode) string {
		t.Helper()
		p, err := AgentSocketPath(explicit, root, mode)
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	def := path("", root, app.AgentModeDefault)
	if def != path("", link, app.AgentModeDefault) {
		t.Error("one root under two names has two sockets")
	}
	if def == path("", root, app.AgentModeYolo) || def == path("", t.TempDir(), app.AgentModeDefault) {
		t.Error("another mode or root shares this socket")
	}
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	if def != path("", root, app.AgentModeDefault) {
		t.Error("the path depends on XDG_RUNTIME_DIR, which an agent harness does not pass on")
	}
	t.Setenv("TMPDIR", "/tmp/"+strings.Repeat("x", 120))
	if p := path("", root, app.AgentModeDefault); len(p) > maxSocketPath {
		t.Errorf("default path is %d bytes", len(p))
	}
	// The host binds the resolved path, so that one has to fit as well.
	long := filepath.Join(t.TempDir(), strings.Repeat("y", 100))
	short := filepath.Join(socketDir(t), "l")
	if err := errors.Join(os.Mkdir(long, 0o700), os.Symlink(long, short)); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TMPDIR", short)
	if p := path("", root, app.AgentModeDefault); strings.HasPrefix(p, short) {
		t.Errorf("%s resolves to a path too long to bind", p)
	}
	for _, bad := range []string{"relative.sock", "/tmp/" + strings.Repeat("x", 120)} {
		if _, err := AgentSocketPath(bad, root, app.AgentModeDefault); err == nil {
			t.Errorf("%q was accepted", bad)
		}
	}
}

// An unsafe socket is refused outright: starting a host would not make it safe.
func TestSocketCallerRefusesUnsafeSocket(t *testing.T) {
	setups := map[string]func(dir string) string{
		"open directory": func(dir string) string {
			ln, err := net.Listen("unix", filepath.Join(dir, "j.sock"))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = ln.Close() })
			if err := os.Chmod(dir, 0o755); err != nil {
				t.Fatal(err)
			}
			return filepath.Join(dir, "j.sock")
		},
		"linked directory": func(dir string) string {
			link := filepath.Join(socketDir(t), "d")
			if err := os.Symlink(dir, link); err != nil {
				t.Fatal(err)
			}
			return filepath.Join(link, "j.sock")
		},
		"not a socket": func(dir string) string {
			path := filepath.Join(dir, "j.sock")
			if err := os.WriteFile(path, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			return path
		},
	}
	for name, setup := range setups {
		t.Run(name, func(t *testing.T) {
			caller := NewSocketCaller(SocketConfig{Path: setup(socketDir(t)), Start: func() (<-chan error, error) {
				t.Error("tried to start a host on an unsafe path")
				return nil, errors.New("no")
			}})
			defer caller.Close()
			if _, err := caller.Call(context.Background(), "jarvis.run.list", nil); err == nil || err.Code != serve.ErrUnreachable {
				t.Fatalf("got %v, want %s", err, serve.ErrUnreachable)
			}
		})
	}
}

func TestSocketCallerStartsAndRestartsItsHost(t *testing.T) {
	a, _ := testApp(t)
	path := filepath.Join(socketDir(t), "d", "j.sock")
	var stop func()
	starts := 0
	caller := NewSocketCaller(SocketConfig{Path: path, Start: func() (<-chan error, error) {
		starts++
		stop = listenAgent(t, a, path, app.AgentModeDefault)
		return make(chan error), nil
	}})
	defer caller.Close()
	call := func() {
		t.Helper()
		if _, err := caller.Call(context.Background(), "jarvis.run.list", nil); err != nil {
			t.Fatal(err)
		}
	}
	call()
	call()
	if starts != 1 {
		t.Fatalf("started %d hosts for one socket", starts)
	}
	stop()
	call()
	if starts != 2 {
		t.Fatalf("started %d hosts after the first stopped, want 2", starts)
	}
}

func TestSocketCallerReportsAHostThatDies(t *testing.T) {
	caller := NewSocketCaller(SocketConfig{Path: filepath.Join(socketDir(t), "j.sock"), Start: func() (<-chan error, error) {
		exited := make(chan error, 1)
		exited <- errors.New("exit status 2")
		return exited, nil
	}})
	defer caller.Close()
	if _, err := caller.Call(context.Background(), "jarvis.run.list", nil); err == nil || !strings.Contains(err.Message, "exit status 2") {
		t.Fatalf("got %v", err)
	}
}

// A host that is stopping no longer listens but still holds the socket's lock,
// so the first host started in its place exits.
func TestSocketCallerOutlastsAHostThatIsStopping(t *testing.T) {
	a, _ := testApp(t)
	path := filepath.Join(socketDir(t), "j.sock")
	unlock, err := filelock.Lock(context.Background(), path+".lock")
	if err != nil {
		t.Fatal(err)
	}
	refused := 0
	caller := NewSocketCaller(SocketConfig{Path: path, Start: func() (<-chan error, error) {
		exited := make(chan error, 1)
		if socketLockHeld(path) {
			refused++
			exited <- errors.New("exit status 1")
			time.AfterFunc(100*time.Millisecond, unlock)
			return exited, nil
		}
		listenAgent(t, a, path, app.AgentModeDefault)
		return exited, nil
	}})
	defer caller.Close()
	if _, err := caller.Call(context.Background(), "jarvis.run.list", nil); err != nil {
		t.Fatal(err)
	}
	if refused != 1 {
		t.Fatalf("started %d hosts while the lock was held, want 1", refused)
	}
}

// Two MCP servers on one host take turns, and one that waits too long is told
// the host is busy.
func TestSocketCallersShareAHost(t *testing.T) {
	a, _ := testApp(t)
	path := filepath.Join(socketDir(t), "j.sock")
	listenAgent(t, a, path, app.AgentModeDefault)
	first, second := NewSocketCaller(SocketConfig{Path: path}), NewSocketCaller(SocketConfig{Path: path})
	defer first.Close()
	defer second.Close()
	for range 3 {
		for _, c := range []*SocketCaller{first, second} {
			if _, err := c.Call(context.Background(), "jarvis.run.list", nil); err != nil {
				t.Fatal(err)
			}
		}
	}

	// A client that keeps control blocks the others until it leaves.
	held, sErr := first.acquire(context.Background())
	if sErr != nil {
		t.Fatal(sErr)
	}
	prev := busyWait
	busyWait = 150 * time.Millisecond
	_, err := second.Call(context.Background(), "jarvis.run.list", nil)
	if err == nil || err.Code != serve.ErrControllerBusy {
		t.Fatalf("got %v, want %s", err, serve.ErrControllerBusy)
	}
	busyWait = prev
	got := make(chan *serve.Error, 1)
	go func() {
		_, err := second.Call(context.Background(), "jarvis.run.list", nil)
		got <- err
	}()
	time.Sleep(100 * time.Millisecond)
	first.release(held)
	if err := <-got; err != nil {
		t.Fatalf("the waiting client was not served: %v", err)
	}
}

func TestYoloRunIsAttributedToTheAgentOnAPersonsHost(t *testing.T) {
	repo, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	for _, dir := range []string{"profiles", "policies"} {
		if err := os.CopyFS(filepath.Join(root, dir), os.DirFS(filepath.Join(repo, dir))); err != nil {
			t.Fatal(err)
		}
	}
	// No operator: a person's workbench.
	host, err := app.New(context.Background(), app.Config{Root: root, Broker: filepath.Join(root, "no-broker"), Bank: filepath.Join(root, "no-bank")})
	if err != nil {
		t.Fatal(err)
	}
	defer host.Close()
	path := filepath.Join(socketDir(t), "j.sock")
	defer listenAgent(t, host, path, app.AgentModeYolo)()
	caller := NewSocketCaller(SocketConfig{Path: path})
	defer caller.Close()

	finished := func(id string) app.RunView {
		t.Helper()
		for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(15 * time.Millisecond) {
			v, err := host.Get(id)
			if err != nil {
				t.Fatal(err)
			}
			if v.Finished {
				return v
			}
		}
		t.Fatal("run did not finish")
		return app.RunView{}
	}

	raw, sErr := caller.Call(context.Background(), "jarvis.discovery.start", json.RawMessage(`{"tenant":"north","task":"check balance","provider":"fixture"}`))
	if sErr != nil {
		t.Fatal(sErr)
	}
	var started struct {
		RunID string `json:"run_id"`
	}
	if err := json.Unmarshal(raw, &started); err != nil || started.RunID == "" {
		t.Fatalf("start answered %s (%v)", raw, err)
	}
	view := finished(started.RunID)
	if view.Operator != app.OperatorAgent {
		t.Fatalf("operator = %q, want %q", view.Operator, app.OperatorAgent)
	}
	sidecar, err := os.ReadFile(filepath.Join(view.EvidenceDir, "operator.json"))
	if err != nil {
		t.Fatal(err)
	}
	var record struct {
		Operator       string `json:"operator"`
		Mode           string `json:"mode"`
		HumanQualified bool   `json:"human_qualified"`
	}
	if err := json.Unmarshal(sidecar, &record); err != nil || record.Operator != app.OperatorAgent || record.Mode != "yolo" || record.HumanQualified {
		t.Fatalf("operator.json = %s (%v)", sidecar, err)
	}

	// The person's own run on the same host is not the agent's to decide on.
	mine, err := host.Discover(app.DiscoveryRequest{Tenant: "north", Task: "check balance", Provider: "fixture"})
	if err != nil {
		t.Fatal(err)
	}
	if v := finished(mine); v.Operator != "" {
		t.Fatalf("a person's run is attributed to %q", v.Operator)
	}
	control := func(id, kind string) *serve.Error {
		params, err := json.Marshal(map[string]any{"run_id": id, "control": map[string]any{"kind": kind, "epoch": 1}})
		if err != nil {
			t.Fatal(err)
		}
		_, sErr := caller.Call(context.Background(), "jarvis.run.control", params)
		return sErr
	}
	if err := control(mine, "approve"); err == nil || err.Code != app.ErrAgentRefused {
		t.Fatalf("approve on a person's run: %v, want %s", err, app.ErrAgentRefused)
	}
	params, _ := json.Marshal(map[string]string{"run_id": mine})
	for _, op := range []string{"jarvis.run.takeover", "jarvis.run.act", "jarvis.run.assist", "jarvis.run.handback", "jarvis.run.assist.cancel"} {
		if _, err := caller.Call(context.Background(), op, params); err == nil || err.Code != app.ErrAgentRefused {
			t.Errorf("%s on a person's run: %v, want %s", op, err, app.ErrAgentRefused)
		}
	}
	if err := control(started.RunID, "approve"); err != nil && err.Code == app.ErrAgentRefused {
		t.Fatalf("approve on the agent's own run was refused: %v", err)
	}
	if err := control(mine, "cancel"); err != nil && err.Code == app.ErrAgentRefused {
		t.Fatalf("a safe control on a person's run was refused: %v", err)
	}
}
