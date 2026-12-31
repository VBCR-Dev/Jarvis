package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bharathvbcr/Jarvis/internal/app"
	"github.com/bharathvbcr/Jarvis/internal/mcpserver"
)

// hostAbs is path as an absolute path of this platform: Windows needs a drive.
func hostAbs(path string) string {
	if runtime.GOOS == "windows" {
		return "C:" + path
	}
	return path
}

func TestServeListenFlagValidation(t *testing.T) {
	cases := []struct {
		name string
		args []string
	}{
		{"relative listen", []string{"serve", "--listen", "relative.sock"}},
		{"idle-exit without listen", []string{"serve", "--idle-exit", "1m"}},
		{"mcp-token-file without mcp-listen", []string{"serve", "--mcp-token-file", "/tmp/tok"}},
		{"qualification bridge on an agent host", []string{"serve", "--listen", hostAbs("/tmp/j/j.sock"), "--qualify-bridge"}},
		{"zero idle-exit", []string{"serve", "--listen", hostAbs("/tmp/j/j.sock"), "--idle-exit", "0s"}},
		{"unbounded idle-exit", []string{"serve", "--listen", hostAbs("/tmp/j/j.sock"), "--idle-exit", "48h"}},
		{"mcp-listen beyond loopback", []string{"serve", "--mcp-listen", "0.0.0.0:0"}},
		{"relative mcp-token-file", []string{"serve", "--mcp-listen", "127.0.0.1:0", "--mcp-token-file", "tok"}},
		{"mcp non-loopback", []string{"mcp", "--http", "0.0.0.0:8766"}},
		{"mcp all interfaces", []string{"mcp", "--http", ":8766"}},
		{"mcp LAN address", []string{"mcp", "--http", "192.168.1.5:8766"}},
		{"mcp token-file without http", []string{"mcp", "--token-file", "/tmp/tok"}},
		{"mcp relative socket", []string{"mcp", "--socket", "j.sock"}},
		{"mcp zero idle-exit", []string{"mcp", "--idle-exit", "0s"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			err := runArgs(tc.args, strings.NewReader(""), &stdout, &stderr)
			if exitCode(err) != exitUsage {
				t.Fatalf("args=%v: exit %d (%v), want %d", tc.args, exitCode(err), err, exitUsage)
			}
			if stdout.Len() != 0 {
				t.Fatalf("usage error wrote %q to stdout", stdout.String())
			}
		})
	}
}

func TestServeListenRefusesAnUnknownAgentMode(t *testing.T) {
	t.Setenv("JARVIS_AGENT_MODE", "yollo")
	err := runArgs([]string{"serve", "--listen", shortSocketPath(t)}, strings.NewReader(""), &bytes.Buffer{}, &bytes.Buffer{})
	if exitCode(err) != exitUsage {
		t.Fatalf("exit %d (%v), want %d", exitCode(err), err, exitUsage)
	}
}

// Where the host cannot check who connects, it must not listen at all.
func TestServeListenIsRefusedWithoutAuthenticatedSockets(t *testing.T) {
	if mcpserver.SocketsSupported() {
		t.Skip("this platform authenticates unix sockets")
	}
	sock := shortSocketPath(t)
	err := runArgs([]string{"serve", "--root", t.TempDir(), "--listen", sock}, strings.NewReader(""), &bytes.Buffer{}, &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "not available on this platform") {
		t.Fatalf("serve --listen = %v, want a refusal that names the platform", err)
	}
	if _, err := os.Lstat(sock); !os.IsNotExist(err) {
		t.Fatalf("a refused listener left %s behind (%v)", sock, err)
	}
	if err := runArgs([]string{"mcp", "--root", t.TempDir(), "--socket", sock}, strings.NewReader(""), &bytes.Buffer{}, &bytes.Buffer{}); exitCode(err) != exitUsage {
		t.Fatalf("mcp --socket: exit %d (%v), want %d", exitCode(err), err, exitUsage)
	}
}

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestServeListenSocketAndMCPGatewayEndToEnd(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix socket peer credentials require unix")
	}
	origShutdown := shutdownGusset
	shutdownGusset = func(time.Duration) error { return nil }
	defer func() { shutdownGusset = origShutdown }()

	root := t.TempDir()
	sockDir := filepath.Join(os.TempDir(), fmt.Sprintf("jserv-%d", time.Now().UnixNano()))
	if err := os.MkdirAll(sockDir, 0o700); err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(sockDir)
	sockPath := filepath.Join(sockDir, "jarvis.sock")
	tokenFile := filepath.Join(sockDir, "mcp.token")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var stdout, stderr lockedBuffer
	opts := &serveFlags{
		rootFlags:    rootFlags{root: root},
		listen:       sockPath,
		idleExit:     30 * time.Second,
		idleExitSet:  true,
		mcpListen:    "127.0.0.1:0",
		mcpTokenFile: tokenFile,
	}
	done := make(chan error, 1)
	go func() {
		done <- runServe(ctx, opts, nil, strings.NewReader(""), &stdout, &stderr)
	}()

	// Wait for socket and token file to appear.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(sockPath); err == nil {
			if _, tErr := os.Stat(tokenFile); tErr == nil {
				break
			}
		}
		time.Sleep(25 * time.Millisecond)
	}

	// 1. Verify Unix socket serves agent-gated jarvis.catalog.list and refuses jarvis.inputs.get.
	caller := mcpserver.NewSocketCaller(mcpserver.SocketConfig{Path: sockPath})
	defer caller.Close()

	if _, sErr := caller.Call(ctx, "jarvis.catalog.list", json.RawMessage(`{}`)); sErr != nil {
		t.Fatalf("jarvis.catalog.list: %v (stderr: %s)", sErr, stderr.String())
	}
	if _, sErr := caller.Call(ctx, "jarvis.inputs.get", json.RawMessage(`{}`)); sErr == nil || sErr.Code != app.ErrAgentRefused {
		t.Fatalf("jarvis.inputs.get = %v, want %s", sErr, app.ErrAgentRefused)
	}

	// 2. Verify token file is 0600 and MCP gateway is reachable and rejects unauthenticated requests.
	tokRaw, err := os.ReadFile(tokenFile)
	if err != nil {
		t.Fatalf("read token file: %v", err)
	}
	tok := strings.TrimSpace(string(tokRaw))
	if strings.Contains(stderr.String(), tok) || strings.Contains(stdout.String(), tok) {
		t.Fatalf("bearer token leaked into stdout/stderr")
	}
	// Extract bound MCP URL from stderr log line.
	var mcpURL string
	for _, field := range strings.Fields(stderr.String()) {
		if strings.HasPrefix(field, "http://127.0.0.1:") {
			mcpURL = field
			break
		}
	}
	if mcpURL == "" {
		t.Fatalf("could not find MCP URL in stderr: %s", stderr.String())
	}
	resp, err := http.Post(mcpURL, "application/json", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize"}`))
	if err != nil {
		t.Fatalf("http.Post: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthenticated MCP status = %d, want 401", resp.StatusCode)
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("runServe returned error: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("runServe did not exit after cancel")
	}
}

// An inputs-only host needs no jarvis-bank binary, and the agent gate holds for
// every inputs operation on its socket.
func TestServeListenInputsWithoutBankBinary(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix socket peer credentials require unix")
	}
	origShutdown := shutdownGusset
	shutdownGusset = func(time.Duration) error { return nil }
	defer func() { shutdownGusset = origShutdown }()
	for _, mode := range []app.AgentMode{app.AgentModeDefault, app.AgentModeYolo} {
		t.Run(string(mode), func(t *testing.T) {
			t.Setenv("JARVIS_AGENT_MODE", string(mode))
			root := t.TempDir()
			for _, name := range []string{"profiles/vani.json", "policies/vani.json"} {
				raw, err := os.ReadFile(filepath.Join("..", "..", name))
				if err != nil {
					t.Fatal(err)
				}
				if err := os.MkdirAll(filepath.Dir(filepath.Join(root, name)), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(root, name), raw, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			sockPath := shortSocketPath(t)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			var stdout, stderr lockedBuffer
			done := make(chan error, 1)
			go func() {
				done <- runServe(ctx, &serveFlags{rootFlags: rootFlags{root: root}, listen: sockPath, idleExit: time.Minute}, nil, strings.NewReader(""), &stdout, &stderr)
			}()
			deadline := time.Now().Add(5 * time.Second)
			for !strings.Contains(stderr.String(), "listening on") {
				if time.Now().After(deadline) {
					t.Fatalf("no socket: %s", stderr.String())
				}
				time.Sleep(20 * time.Millisecond)
			}
			for path, want := range map[string]os.FileMode{filepath.Dir(sockPath): 0o700, sockPath: 0o600} {
				info, err := os.Lstat(path)
				if err != nil {
					t.Fatal(err)
				}
				if info.Mode().Perm() != want {
					t.Fatalf("%s perm = %04o, want %04o", path, info.Mode().Perm(), want)
				}
			}
			caller := mcpserver.NewSocketCaller(mcpserver.SocketConfig{Path: sockPath})
			defer caller.Close()
			put := json.RawMessage(`{"application":"vani","key":"email","value":{"type":"string","text":"sock@example.com"}}`)
			_, putErr := caller.Call(ctx, "jarvis.inputs.put", put)
			_, insertErr := caller.Call(ctx, "jarvis.inputs.insert-input", json.RawMessage(`{"application":"vani","key":"email","approved":true,"target":{"name":"Email","pid":1}}`))
			_, getErr := caller.Call(ctx, "jarvis.inputs.get", json.RawMessage(`{"application":"vani","key":"email"}`))
			if getErr == nil || getErr.Code != app.ErrAgentRefused {
				t.Fatalf("get = %v, want %s", getErr, app.ErrAgentRefused)
			}
			want := `{"keys":["email"]}`
			if mode == app.AgentModeYolo {
				if putErr != nil {
					t.Fatalf("put: %v", putErr)
				}
				// Admitted, then refused: the target names no reviewed profile.
				if insertErr == nil || insertErr.Code == app.ErrAgentRefused {
					t.Fatalf("insert-input = %v", insertErr)
				}
			} else {
				want = `{"keys":[]}`
				if putErr == nil || putErr.Code != app.ErrAgentRefused || insertErr == nil || insertErr.Code != app.ErrAgentRefused {
					t.Fatalf("put = %v, insert-input = %v, want %s", putErr, insertErr, app.ErrAgentRefused)
				}
			}
			listed, listErr := caller.Call(ctx, "jarvis.inputs.list-keys", json.RawMessage(`{"application":"vani"}`))
			if listErr != nil || string(listed) != want {
				t.Fatalf("list-keys = %s, %v, want %s", listed, listErr, want)
			}
			_ = caller.Close()
			cancel()
			select {
			case err := <-done:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("runServe did not exit after cancel")
			}
		})
	}
}
