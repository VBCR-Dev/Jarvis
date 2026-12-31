package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/bharathvbcr/Jarvis/internal/mcp"
)

func runMCP(ctx context.Context, rawOpts any, _ []string, stdin io.Reader, stdout, stderr io.Writer) error {
	opts := rawOpts.(*mcpFlags)
	mode, err := resolveAgentMode(opts.yolo)
	if err != nil {
		return &exitError{code: exitUsage, err: err}
	}
	var token string
	if opts.httpAddr != "" {
		if err := mcp.ValidateLoopbackAddr(opts.httpAddr); err != nil {
			return &exitError{code: exitUsage, err: err}
		}
		token = os.Getenv("JARVIS_MCP_TOKEN")
		if token == "" {
			return &exitError{code: exitUsage, err: errors.New("JARVIS_MCP_TOKEN must be set when --http is enabled")}
		}
	}
	absRoot, _, err := resolveRoot(opts.root)
	if err != nil {
		return err
	}
	bridge, err := mcp.NewBridge(mcp.BridgeConfig{
		Root:     absRoot,
		Broker:   opts.broker,
		Verifier: opts.verifier,
		Bank:     opts.bank,
		Mode:     mode,
	})
	if err != nil {
		return err
	}
	defer bridge.Close()

	server := mcp.NewServer(bridge)
	if opts.httpAddr != "" {
		return mcp.ServeHTTP(ctx, opts.httpAddr, token, server, func(actualAddr string) {
			fmt.Fprintf(stderr, "jarvis mcp listening on http://%s/mcp\n", actualAddr)
		})
	}
	return server.ServeStdio(ctx, stdin, stdout)
}
