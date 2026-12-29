package main

import (
	"bytes"
	"strings"
	"testing"
)

func TestMCPRejectsNonLoopbackHTTPWithExitUsage(t *testing.T) {
	t.Setenv("JARVIS_MCP_TOKEN", "test-token")
	for _, addr := range []string{"0.0.0.0:8766", ":8766", "192.168.1.5:8766"} {
		t.Run(addr, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			err := runArgs([]string{"mcp", "--http", addr}, strings.NewReader(""), &stdout, &stderr)
			if exitCode(err) != exitUsage {
				t.Fatalf("--http %s: exit %d (%v), want %d", addr, exitCode(err), err, exitUsage)
			}
			if stdout.Len() != 0 {
				t.Fatalf("--http %s: unexpected stdout %q", addr, stdout.String())
			}
		})
	}
}

func TestMCPHTTPRequiresToken(t *testing.T) {
	t.Setenv("JARVIS_MCP_TOKEN", "")
	var stdout, stderr bytes.Buffer
	err := runArgs([]string{"mcp", "--http", "127.0.0.1:0"}, strings.NewReader(""), &stdout, &stderr)
	if exitCode(err) != exitUsage {
		t.Fatalf("missing token: exit %d (%v), want %d", exitCode(err), err, exitUsage)
	}
}

func TestMCPStdioEndToEnd(t *testing.T) {
	root := t.TempDir()
	in := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26"}}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"jarvis_run_list","arguments":{}}}`,
	}, "\n") + "\n"

	var stdout, stderr bytes.Buffer
	err := runArgs([]string{"mcp", "--root", root}, strings.NewReader(in), &stdout, &stderr)
	if err != nil {
		t.Fatalf("jarvis mcp stdio: %v (stderr: %s)", err, stderr.String())
	}
	lines := strings.Split(strings.TrimSpace(stdout.String()), "\n")
	if len(lines) != 3 {
		t.Fatalf("got %d stdout lines, want 3:\n%s", len(lines), stdout.String())
	}
	if !strings.Contains(lines[1], "jarvis_frame_get") {
		t.Fatalf("tools/list missing jarvis_frame_get:\n%s", lines[1])
	}
	if strings.Contains(lines[2], "E_PROCESS_SCOPED") {
		t.Fatalf("jarvis_run_list returned E_PROCESS_SCOPED:\n%s", lines[2])
	}
}
