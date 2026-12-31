//go:build windows

package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
)

type windowsControlEndpoint struct {
	Addr string `json:"addr"`
}

func listenControl(dir string) (net.Listener, string, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, "", err
	}
	endpointPath := filepath.Join(dir, controlEndptFile)
	data, err := json.Marshal(windowsControlEndpoint{Addr: ln.Addr().String()})
	if err != nil {
		_ = ln.Close()
		return nil, "", err
	}
	if err := writeFileAtomic0600(endpointPath, append(data, '\n')); err != nil {
		_ = ln.Close()
		return nil, "", err
	}
	return ln, endpointPath, nil
}

func dialControl(ctx context.Context, dir string) (net.Conn, error) {
	endpointPath := filepath.Join(dir, controlEndptFile)
	raw, err := os.ReadFile(endpointPath)
	if err != nil {
		return nil, err
	}
	var ep windowsControlEndpoint
	if err := json.Unmarshal(raw, &ep); err != nil {
		return nil, err
	}
	if err := ValidateLoopbackAddr(ep.Addr); err != nil {
		return nil, errors.New("control endpoint is not loopback")
	}
	var d net.Dialer
	return d.DialContext(ctx, "tcp", ep.Addr)
}
