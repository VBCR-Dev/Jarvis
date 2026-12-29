package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/bharathvbcr/Jarvis/internal/app"
	"github.com/bharathvbcr/Manvi/manvi/mcp"
	"github.com/bharathvbcr/Manvi/manvi/serve"
)

const (
	maxMCPFrameBytes      = 16 << 20
	mcpDaemonStartTimeout = 10 * time.Second
	mcpSocketDialTimeout  = 5 * time.Second
	mcpBusyRetryBudget    = 5 * time.Second
	mcpCallTimeout        = 2 * time.Minute
	maxUnixSocketPathLen  = 100
)

// supportedMCPVersions matches Manvi/manvi/mcp/protocol.go handshakeVersions.
var supportedMCPVersions = []string{
	mcp.ProtocolVersionLegacy,
	mcp.ProtocolVersion20250326,
	"2025-06-18",
	mcp.ProtocolVersionLatest,
}

type mcpRPCRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type mcpRPCResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *mcp.RPCError   `json:"error,omitempty"`
}

type mcpBridge struct {
	root       string
	socketPath string
	idleExit   time.Duration
	broker     string
	verifier   string
	bank       string
	mode       app.AgentMode
	gateApp    *app.App
	stderr     io.Writer
	startMu    sync.Mutex
	// serveBinary overrides os.Executable() in tests.
	serveBinary string
}

func runMCP(ctx context.Context, rawOpts any, _ []string, stdin io.Reader, stdout, stderr io.Writer) error {
	opts := rawOpts.(*mcpFlags)
	if opts.idleExit <= 0 || opts.idleExit > serve.MaxIdleExit {
		return &exitError{code: exitUsage, err: fmt.Errorf("--idle-exit needs a duration between 1ns and %s, not %s", serve.MaxIdleExit, opts.idleExit)}
	}
	mode, err := resolveAgentMode(opts.yolo)
	if err != nil {
		return &exitError{code: exitUsage, err: err}
	}
	absRoot, err := resolveMCPRoot(opts.root)
	if err != nil {
		return err
	}
	sockPath, err := resolveMCPSocketPath(opts.socket, absRoot)
	if err != nil {
		return &exitError{code: exitUsage, err: err}
	}
	gateApp, err := app.New(ctx, app.Config{Root: absRoot, Operator: operatorFor(mode)})
	if err != nil {
		return err
	}
	defer gateApp.Close()

	bridge := &mcpBridge{
		root:       absRoot,
		socketPath: sockPath,
		idleExit:   opts.idleExit,
		broker:     opts.broker,
		verifier:   opts.verifier,
		bank:       opts.bank,
		mode:       mode,
		gateApp:    gateApp,
		stderr:     stderr,
	}
	return bridge.serveStdio(ctx, stdin, stdout)
}

// resolveMCPRoot resolves the Jarvis product root. When launched via the
// Agent Plugin manifest under plugins/jarvis/ with the default --root ".",
// it walks up to find the Jarvis repository root containing profiles/ and
// examples/ so plugins/jarvis/mcp.json keeps a clone-independent fingerprint.
func resolveMCPRoot(raw string) (string, error) {
	absRoot, err := filepath.Abs(raw)
	if err != nil {
		return "", err
	}
	if raw != "." {
		return absRoot, nil
	}
	if isJarvisRoot(absRoot) {
		return absRoot, nil
	}
	dir := absRoot
	for range 4 {
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
		if isJarvisRoot(dir) {
			return dir, nil
		}
	}
	return absRoot, nil
}

func isJarvisRoot(dir string) bool {
	if _, err := os.Stat(filepath.Join(dir, "profiles")); err != nil {
		return false
	}
	if _, err := os.Stat(filepath.Join(dir, "examples")); err != nil {
		return false
	}
	return true
}

func resolveMCPSocketPath(flagSocket, absRoot string) (string, error) {
	raw := strings.TrimSpace(flagSocket)
	if raw == "" {
		raw = strings.TrimSpace(os.Getenv("JARVIS_MCP_SOCKET"))
	}
	if raw != "" {
		if !filepath.IsAbs(raw) || strings.ContainsRune(raw, '\x00') {
			return "", errors.New("--socket needs an absolute Unix socket path")
		}
		cleaned := filepath.Clean(raw)
		if len(cleaned) > maxUnixSocketPathLen {
			return "", fmt.Errorf("socket path is %d bytes; unix socket address holds at most %d", len(cleaned), maxUnixSocketPathLen)
		}
		return cleaned, nil
	}
	sum := sha256.Sum256([]byte(absRoot))
	name := hex.EncodeToString(sum[:8]) + ".sock"
	uid := os.Geteuid()
	if runtimeDir := strings.TrimSpace(os.Getenv("XDG_RUNTIME_DIR")); runtimeDir != "" && filepath.IsAbs(runtimeDir) {
		candidate := filepath.Join(filepath.Clean(runtimeDir), "jarvis", name)
		if len(candidate) <= maxUnixSocketPathLen {
			return candidate, nil
		}
	}
	candidate := filepath.Join(os.TempDir(), fmt.Sprintf("jarvis-%d", uid), name)
	if len(candidate) <= maxUnixSocketPathLen {
		return candidate, nil
	}
	return filepath.Join("/tmp", fmt.Sprintf("jarvis-%d", uid), name), nil
}

func (b *mcpBridge) serveStdio(ctx context.Context, stdin io.Reader, stdout io.Writer) error {
	reader := bufio.NewReaderSize(stdin, 64<<10)
	var writeMu sync.Mutex
	writeResp := func(resp mcpRPCResponse) error {
		payload, err := json.Marshal(resp)
		if err != nil {
			return err
		}
		writeMu.Lock()
		defer writeMu.Unlock()
		_, err = stdout.Write(append(payload, '\n'))
		return err
	}

	for {
		if err := ctx.Err(); err != nil {
			return nil
		}
		line, err := readMCPLine(reader)
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			_, _ = fmt.Fprintf(b.stderr, "jarvis mcp: read error: %v\n", err)
			return err
		}
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) == 0 {
			continue
		}
		var req mcpRPCRequest
		if err := json.Unmarshal(trimmed, &req); err != nil {
			if werr := writeResp(mcpRPCResponse{
				JSONRPC: mcp.JSONRPCVersion,
				ID:      json.RawMessage("null"),
				Error:   &mcp.RPCError{Code: mcp.CodeParseError, Message: fmt.Sprintf("parse error: %v", err)},
			}); werr != nil {
				return werr
			}
			continue
		}
		// JSON-RPC 2.0 notifications omit "id" and expect no reply.
		isNotification := len(bytes.TrimSpace(req.ID)) == 0
		if req.JSONRPC != mcp.JSONRPCVersion || req.Method == "" {
			if isNotification {
				continue
			}
			if werr := writeResp(mcpRPCResponse{
				JSONRPC: mcp.JSONRPCVersion,
				ID:      req.ID,
				Error:   &mcp.RPCError{Code: mcp.CodeInvalidRequest, Message: "invalid JSON-RPC 2.0 request"},
			}); werr != nil {
				return werr
			}
			continue
		}

		resp, reply := b.dispatch(ctx, req, isNotification)
		if !reply {
			continue
		}
		if err := writeResp(resp); err != nil {
			return err
		}
	}
}

func readMCPLine(r *bufio.Reader) ([]byte, error) {
	var line []byte
	for {
		chunk, err := r.ReadSlice('\n')
		line = append(line, chunk...)
		if len(line) > maxMCPFrameBytes {
			return nil, fmt.Errorf("JSON-RPC frame exceeds %d bytes", maxMCPFrameBytes)
		}
		if err == nil {
			return line, nil
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		if errors.Is(err, io.EOF) && len(line) > 0 {
			return line, nil
		}
		return nil, err
	}
}

func (b *mcpBridge) dispatch(ctx context.Context, req mcpRPCRequest, isNotification bool) (mcpRPCResponse, bool) {
	switch req.Method {
	case "notifications/initialized", "notifications/cancelled":
		return mcpRPCResponse{}, false
	case "initialize":
		if isNotification {
			return mcpRPCResponse{}, false
		}
		return b.handleInitialize(req), true
	case "ping":
		if isNotification {
			return mcpRPCResponse{}, false
		}
		return mcpRPCResponse{
			JSONRPC: mcp.JSONRPCVersion,
			ID:      req.ID,
			Result:  map[string]any{},
		}, true
	case "tools/list":
		if isNotification {
			return mcpRPCResponse{}, false
		}
		return b.handleToolsList(req), true
	case "tools/call":
		if isNotification {
			return mcpRPCResponse{}, false
		}
		return b.handleToolsCall(ctx, req), true
	default:
		if isNotification {
			return mcpRPCResponse{}, false
		}
		return mcpRPCResponse{
			JSONRPC: mcp.JSONRPCVersion,
			ID:      req.ID,
			Error:   &mcp.RPCError{Code: mcp.CodeMethodNotFound, Message: fmt.Sprintf("method %q not found", req.Method)},
		}, true
	}
}

func (b *mcpBridge) handleInitialize(req mcpRPCRequest) mcpRPCResponse {
	var params mcp.InitializeParams
	if len(req.Params) > 0 {
		if err := json.Unmarshal(req.Params, &params); err != nil {
			return mcpRPCResponse{
				JSONRPC: mcp.JSONRPCVersion,
				ID:      req.ID,
				Error:   &mcp.RPCError{Code: mcp.CodeInvalidParams, Message: fmt.Sprintf("invalid initialize params: %v", err)},
			}
		}
	}
	version := mcp.ProtocolVersionLatest
	if slices.Contains(supportedMCPVersions, params.ProtocolVersion) {
		version = params.ProtocolVersion
	}
	return mcpRPCResponse{
		JSONRPC: mcp.JSONRPCVersion,
		ID:      req.ID,
		Result: mcp.InitializeResult{
			ProtocolVersion: version,
			Capabilities: mcp.ServerCapabilities{
				Tools: &mcp.ToolsCapability{ListChanged: false},
			},
			ServerInfo: mcp.Implementation{
				Name:    "jarvis",
				Version: buildVersion(),
			},
		},
	}
}

func (b *mcpBridge) handleToolsList(req mcpRPCRequest) mcpRPCResponse {
	appTools := app.MCPTools(b.mode)
	tools := make([]mcp.Tool, 0, len(appTools))
	for _, t := range appTools {
		tools = append(tools, mcp.Tool{
			Name:        t.Name,
			Description: t.Description,
			InputSchema: t.InputSchema,
			ReadOnly:    t.ReadOnly,
		})
	}
	return mcpRPCResponse{
		JSONRPC: mcp.JSONRPCVersion,
		ID:      req.ID,
		Result:  mcp.ListToolsResult{Tools: tools},
	}
}

func (b *mcpBridge) handleToolsCall(ctx context.Context, req mcpRPCRequest) mcpRPCResponse {
	var params struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	}
	if err := json.Unmarshal(req.Params, &params); err != nil || strings.TrimSpace(params.Name) == "" {
		return mcpRPCResponse{
			JSONRPC: mcp.JSONRPCVersion,
			ID:      req.ID,
			Error:   &mcp.RPCError{Code: mcp.CodeInvalidParams, Message: "tools/call requires name and optional arguments object"},
		}
	}
	rawArgs := bytes.TrimSpace(params.Arguments)
	if len(rawArgs) == 0 || bytes.Equal(rawArgs, []byte("null")) {
		rawArgs = json.RawMessage(`{}`)
	}
	if !bytes.HasPrefix(rawArgs, []byte("{")) || !json.Valid(rawArgs) {
		return mcpRPCResponse{
			JSONRPC: mcp.JSONRPCVersion,
			ID:      req.ID,
			Error:   &mcp.RPCError{Code: mcp.CodeInvalidParams, Message: "tools/call arguments must be a JSON object"},
		}
	}

	// Enforce AdmitAgentPersistent before contacting the daemon.
	if refused := b.gateApp.AdmitAgentPersistent(params.Name, rawArgs, b.mode); refused != nil {
		return mcpRPCResponse{
			JSONRPC: mcp.JSONRPCVersion,
			ID:      req.ID,
			Result:  mcpToolErrorResult(params.Name, refused.Code, refused.Message),
		}
	}

	callCtx, cancel := context.WithTimeout(ctx, mcpCallTimeout)
	defer cancel()

	result, hostErr, err := b.invokeDaemon(callCtx, params.Name, rawArgs)
	if err != nil {
		_, _ = fmt.Fprintf(b.stderr, "jarvis mcp: daemon call %s failed: %v\n", params.Name, err)
		return mcpRPCResponse{
			JSONRPC: mcp.JSONRPCVersion,
			ID:      req.ID,
			Result:  mcpToolErrorResult(params.Name, "E_DAEMON_UNAVAILABLE", err.Error()),
		}
	}
	if hostErr != nil {
		return mcpRPCResponse{
			JSONRPC: mcp.JSONRPCVersion,
			ID:      req.ID,
			Result:  mcpToolErrorResult(params.Name, hostErr.Code, hostErr.Message),
		}
	}
	trimmed := bytes.TrimSpace(result)
	if len(trimmed) == 0 {
		trimmed = []byte("{}")
	}
	toolRes := mcp.CallToolResult{
		Content: []mcp.ContentBlock{{
			Type: "text",
			Text: string(trimmed),
		}},
	}
	if bytes.HasPrefix(trimmed, []byte("{")) {
		toolRes.StructuredContent = json.RawMessage(trimmed)
	}
	return mcpRPCResponse{
		JSONRPC: mcp.JSONRPCVersion,
		ID:      req.ID,
		Result:  toolRes,
	}
}

func mcpToolErrorResult(op, code, message string) mcp.CallToolResult {
	payload, _ := json.Marshal(struct {
		Op      string `json:"op"`
		Code    string `json:"code"`
		Message string `json:"message"`
	}{
		Op:      op,
		Code:    code,
		Message: message,
	})
	return mcp.CallToolResult{
		Content: []mcp.ContentBlock{{
			Type: "text",
			Text: string(payload),
		}},
		StructuredContent: json.RawMessage(payload),
		IsError:           true,
	}
}

func (b *mcpBridge) invokeDaemon(ctx context.Context, op string, params json.RawMessage) (json.RawMessage, *serve.Error, error) {
	if err := b.ensureDaemon(ctx); err != nil {
		return nil, nil, err
	}
	deadline := time.Now().Add(mcpBusyRetryBudget)
	for {
		res, hostErr, retryBusy, err := b.callSocketOnce(ctx, op, params)
		if !retryBusy {
			return res, hostErr, err
		}
		if time.Now().After(deadline) {
			return nil, hostErr, nil
		}
		select {
		case <-ctx.Done():
			return nil, nil, ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
}

func (b *mcpBridge) callSocketOnce(ctx context.Context, op string, params json.RawMessage) (json.RawMessage, *serve.Error, bool, error) {
	dialer := net.Dialer{Timeout: mcpSocketDialTimeout}
	conn, err := dialer.DialContext(ctx, "unix", b.socketPath)
	if err != nil {
		return nil, nil, false, fmt.Errorf("connect to %s: %w", b.socketPath, err)
	}
	defer func() { _ = conn.Close() }()

	if dl, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
	}
	reader := bufio.NewReaderSize(conn, 64<<10)
	sendAndRead := func(id, reqOp string, reqParams json.RawMessage) (serve.Response, error) {
		rawReq, err := json.Marshal(serve.Request{ID: id, Op: reqOp, Params: reqParams})
		if err != nil {
			return serve.Response{}, err
		}
		if _, err := conn.Write(append(rawReq, '\n')); err != nil {
			return serve.Response{}, err
		}
		line, err := readLine(reader)
		if err != nil {
			return serve.Response{}, err
		}
		var resp serve.Response
		if err := json.Unmarshal(line, &resp); err != nil {
			return serve.Response{}, err
		}
		if resp.ID != id {
			return serve.Response{}, fmt.Errorf("unexpected response id %q (want %q)", resp.ID, id)
		}
		return resp, nil
	}

	hello, err := sendAndRead("h", serve.OpHello, json.RawMessage(`{"protocol":1,"host":"jarvis-mcp"}`))
	if err != nil {
		return nil, nil, false, fmt.Errorf("daemon hello: %w", err)
	}
	if !hello.OK {
		if hello.Error != nil && hello.Error.Code == serve.ErrControllerBusy {
			return nil, hello.Error, true, nil
		}
		return nil, hello.Error, false, nil
	}

	resp, err := sendAndRead("c", op, params)
	if err != nil {
		return nil, nil, false, fmt.Errorf("daemon %s: %w", op, err)
	}
	if !resp.OK {
		if resp.Error != nil && resp.Error.Code == serve.ErrControllerBusy {
			return nil, resp.Error, true, nil
		}
		return nil, resp.Error, false, nil
	}
	if !app.AgentAsync(op) {
		return resp.Result, nil, false, nil
	}

	var job app.JobView
	if err := json.Unmarshal(resp.Result, &job); err != nil || job.JobID == "" {
		return nil, nil, false, fmt.Errorf("%s answered without a job: %s", op, resp.Result)
	}
	query, err := json.Marshal(struct {
		ID string `json:"id"`
	}{ID: job.JobID})
	if err != nil {
		return nil, nil, false, err
	}
	ticker := time.NewTicker(jobPollInterval)
	defer ticker.Stop()
	for poll := 1; ; poll++ {
		select {
		case <-ctx.Done():
			return nil, nil, false, ctx.Err()
		case <-ticker.C:
		}
		polled, err := sendAndRead("p-"+strconv.Itoa(poll), "jarvis.job.get", query)
		if err != nil {
			return nil, nil, false, fmt.Errorf("poll %s: %w", op, err)
		}
		if !polled.OK {
			return nil, polled.Error, false, nil
		}
		if err := json.Unmarshal(polled.Result, &job); err != nil {
			return nil, nil, false, fmt.Errorf("decode jarvis.job.get: %w", err)
		}
		switch job.Status {
		case "succeeded":
			return job.Result, nil, false, nil
		case "failed", "cancelled":
			return nil, &serve.Error{Code: "E_JARVIS", Message: fmt.Sprintf("%s %s: %s", op, job.Status, job.Error)}, false, nil
		}
	}
}

func (b *mcpBridge) ensureDaemon(ctx context.Context) error {
	if b.canDial(ctx) {
		return nil
	}
	b.startMu.Lock()
	defer b.startMu.Unlock()
	if b.canDial(ctx) {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(b.socketPath), 0o700); err != nil {
		return fmt.Errorf("create socket directory: %w", err)
	}
	bin := b.serveBinary
	if bin == "" {
		exe, err := os.Executable()
		if err != nil {
			return fmt.Errorf("resolve jarvis executable: %w", err)
		}
		bin = exe
	}
	args := []string{
		"serve",
		"--listen", b.socketPath,
		"--idle-exit", b.idleExit.String(),
		"--root", b.root,
	}
	if b.broker != "" {
		args = append(args, "--broker", b.broker)
	}
	if b.verifier != "" {
		args = append(args, "--verifier", b.verifier)
	}
	if b.bank != "" {
		args = append(args, "--bank", b.bank)
	}
	cmd := exec.Command(bin, args...)
	// Keep daemon stdio strictly detached from the MCP JSON-RPC stdout pipe.
	cmd.Stdin = nil
	cmd.Stdout = io.Discard
	cmd.Stderr = io.Discard
	detachDaemonCmd(cmd)
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start jarvis serve daemon: %w", err)
	}
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()

	deadline := time.Now().Add(mcpDaemonStartTimeout)
	for {
		if b.canDial(ctx) {
			return nil
		}
		select {
		case err := <-exited:
			if b.canDial(ctx) {
				return nil
			}
			return fmt.Errorf("jarvis serve daemon exited before listening on %s: %v", b.socketPath, err)
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(25 * time.Millisecond):
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("timed out waiting for jarvis serve daemon on %s", b.socketPath)
		}
	}
}

func (b *mcpBridge) canDial(ctx context.Context) bool {
	dialer := net.Dialer{Timeout: 200 * time.Millisecond}
	conn, err := dialer.DialContext(ctx, "unix", b.socketPath)
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}
