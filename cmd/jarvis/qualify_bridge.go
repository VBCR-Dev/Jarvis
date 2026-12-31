package main

import (
	"context"
	"fmt"
	"io"
	"time"

	"github.com/bharathvbcr/Jarvis/internal/qualifybridge"
)

func startQualifyBridge(host qualifybridge.Host, stderr io.Writer, opts qualifybridge.Options) (*qualifybridge.Server, func() error, error) {
	srv, err := qualifybridge.New(host, opts)
	if err != nil {
		return nil, nil, err
	}
	if stderr != nil {
		fmt.Fprintf(stderr, "qualification bridge listening on %s (token: %s)\n", srv.URL(), srv.Token())
	}
	cleanup := func() error {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		return srv.Close(ctx)
	}
	return srv, cleanup, nil
}
