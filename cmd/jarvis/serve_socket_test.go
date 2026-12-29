package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/serve"
)

func TestServeListenUnixSocketWithoutBankBinary(t *testing.T) {
	root := t.TempDir()
	for _, dir := range []string{"profiles", "policies"} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"profiles/vani.json", "policies/vani.json"} {
		raw, err := os.ReadFile(filepath.Join("..", "..", name))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, name), raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	// Keep socket path short (<= 100 bytes for sockaddr_un.sun_path).
	sockBase, err := os.MkdirTemp("/tmp", "jsock-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockBase) })
	sockDir := filepath.Join(sockBase, "run")
	sockPath := filepath.Join(sockDir, "jarvis.sock")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var stdout, stderr bytes.Buffer
	opts := &serveFlags{
		rootFlags: rootFlags{root: root},
		listen:    sockPath,
		idleExit:  time.Minute,
	}
	done := make(chan error, 1)
	go func() {
		done <- runServe(ctx, opts, nil, strings.NewReader(""), &stdout, &stderr)
	}()

	// Wait for socket to be ready.
	var conn net.Conn
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		var dialErr error
		conn, dialErr = net.DialTimeout("unix", sockPath, 200*time.Millisecond)
		if dialErr == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if conn == nil {
		cancel()
		t.Fatalf("jarvis serve --listen did not bind %s: stderr=%s err=%v", sockPath, stderr.String(), <-done)
	}
	defer conn.Close()

	// Verify 0700 directory and 0600 socket permissions.
	dirInfo, err := os.Lstat(sockDir)
	if err != nil {
		t.Fatal(err)
	}
	if dirInfo.Mode().Perm() != 0o700 {
		t.Fatalf("socket dir perm = %04o, want 0700", dirInfo.Mode().Perm())
	}
	sockInfo, err := os.Lstat(sockPath)
	if err != nil {
		t.Fatal(err)
	}
	if sockInfo.Mode().Perm() != 0o600 {
		t.Fatalf("socket file perm = %04o, want 0600", sockInfo.Mode().Perm())
	}

	// Perform hello, put, list-keys, and get over the single persistent Unix socket without any jarvis-bank binary.
	enc := json.NewEncoder(conn)
	dec := json.NewDecoder(conn)

	send := func(id, op string, params any) serve.Response {
		t.Helper()
		raw, err := json.Marshal(params)
		if err != nil {
			t.Fatal(err)
		}
		if err := enc.Encode(serve.Request{ID: id, Op: op, Params: raw}); err != nil {
			t.Fatalf("encode %s: %v", op, err)
		}
		var resp serve.Response
		if err := dec.Decode(&resp); err != nil {
			t.Fatalf("decode %s: %v", op, err)
		}
		return resp
	}

	if r := send("h", "hello", map[string]any{"protocol": 1, "host": "test-sock"}); !r.OK {
		t.Fatalf("hello failed: %+v", r)
	}
	if r := send("p1", "jarvis.inputs.put", map[string]any{
		"application": "vani",
		"key":         "email",
		"value":       map[string]string{"type": "string", "text": "sock@example.com"},
	}); !r.OK {
		t.Fatalf("put failed: %+v", r)
	}
	if r := send("l1", "jarvis.inputs.list-keys", map[string]string{"application": "vani"}); !r.OK || string(r.Result) != `{"keys":["email"]}` {
		t.Fatalf("list-keys = %+v %s", r, r.Result)
	}
	if r := send("g1", "jarvis.inputs.get", map[string]string{"application": "vani", "key": "email"}); !r.OK || !strings.Contains(string(r.Result), "sock@example.com") {
		t.Fatalf("get = %+v %s", r, r.Result)
	}

	_ = conn.Close()
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("runServe returned error: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("jarvis serve --listen did not shut down cleanly")
	}
}
