//go:build !windows

package mcp

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"time"
)

// ControlSocketPath returns the Unix domain socket path for root.
func ControlSocketPath(root string) string {
	return filepath.Join(ControlDir(root), controlSocketFile)
}

func listenControl(dir string) (net.Listener, string, error) {
	sockPath := filepath.Join(dir, controlSocketFile)
	// Remove a stale socket file left behind by an unclean exit if nobody is
	// listening on it.
	if _, err := os.Lstat(sockPath); err == nil {
		conn, dialErr := net.DialTimeout("unix", sockPath, 200*time.Millisecond)
		if dialErr == nil {
			_ = conn.Close()
		} else {
			_ = os.Remove(sockPath)
		}
	}
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		return nil, "", err
	}
	if err := os.Chmod(sockPath, 0o600); err != nil {
		_ = ln.Close()
		_ = os.Remove(sockPath)
		return nil, "", err
	}
	return ln, sockPath, nil
}

func dialControl(ctx context.Context, dir string) (net.Conn, error) {
	sockPath := filepath.Join(dir, controlSocketFile)
	var d net.Dialer
	return d.DialContext(ctx, "unix", sockPath)
}
