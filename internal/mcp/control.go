package mcp

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/bharathvbcr/Jarvis/internal/app"
	"github.com/bharathvbcr/Manvi/manvi/computer"
	"github.com/bharathvbcr/Manvi/manvi/serve"
	"github.com/bharathvbcr/Manvi/manvi/workflow"
	"github.com/bharathvbcr/Manvi/manvi/workflow/catalog"
)

const (
	// ErrUnauthorized is returned when a local control request carries a
	// missing or invalid per-launch control token.
	ErrUnauthorized = "E_UNAUTHORIZED"

	controlDirRel     = ".local/control"
	controlTokenFile  = "token"
	controlSocketFile = "serve.sock"
	controlEndptFile  = "endpoint.json"
	maxControlLine    = 64 << 20
)

type controlRequest struct {
	Token  string          `json:"token"`
	Op     string          `json:"op"`
	Params json.RawMessage `json:"params,omitempty"`
	Mode   app.AgentMode   `json:"mode,omitempty"`
}

type controlResponse struct {
	OK     bool            `json:"ok"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  *serve.Error    `json:"error,omitempty"`
}

// ControlDir returns the owner-only control directory path for root.
func ControlDir(root string) string {
	return filepath.Join(root, filepath.FromSlash(controlDirRel))
}

// ControlTokenPath returns the per-launch control token file path for root.
func ControlTokenPath(root string) string {
	return filepath.Join(ControlDir(root), controlTokenFile)
}

func generateToken() (string, error) {
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(raw[:]), nil
}

// writeFileAtomic0600 writes data to path via a mode-0600 temporary file in the
// same directory, fsyncs, closes, and atomically renames it into place.
func writeFileAtomic0600(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	_ = os.Chmod(dir, 0o700)
	f, err := os.CreateTemp(dir, ".jarvis-ctrl-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmp)
		}
	}()
	if err := f.Chmod(0o600); err != nil {
		_ = f.Close()
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}

// ControlServer exposes an authenticated, owner-only local control channel for
// a running `jarvis serve` host so `jarvis mcp` can bridge live operations.
type ControlServer struct {
	root       string
	token      string
	tokenPath  string
	endpoint   string
	listener   net.Listener
	app        *app.App
	ctx        context.Context
	cancel     context.CancelFunc
	wg         sync.WaitGroup
	closeOnce  sync.Once
	onDispatch func(ctx context.Context, op string, params json.RawMessage, mode app.AgentMode) (json.RawMessage, *serve.Error)
}

// StartControlServer opens the owner-only control channel under
// <root>/.local/control/, writes the per-launch 0600 token atomically, and
// begins serving authenticated control requests until ctx is cancelled or
// Close is called.
func StartControlServer(ctx context.Context, root string, a *app.App) (*ControlServer, error) {
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	dir := ControlDir(absRoot)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return nil, err
	}

	token, err := generateToken()
	if err != nil {
		return nil, err
	}
	tokenPath := ControlTokenPath(absRoot)
	if err := writeFileAtomic0600(tokenPath, []byte(token+"\n")); err != nil {
		return nil, err
	}

	ln, endpointPath, err := listenControl(dir)
	if err != nil {
		_ = os.Remove(tokenPath)
		return nil, err
	}

	sctx, cancel := context.WithCancel(ctx)
	s := &ControlServer{
		root:      absRoot,
		token:     token,
		tokenPath: tokenPath,
		endpoint:  endpointPath,
		listener:  ln,
		app:       a,
		ctx:       sctx,
		cancel:    cancel,
	}
	s.wg.Add(1)
	go s.acceptLoop()
	context.AfterFunc(sctx, func() {
		_ = ln.Close()
	})
	return s, nil
}

// Close stops accepting new control connections, waits for active handlers to
// drain, and removes the socket/endpoint and token files cleanly.
func (s *ControlServer) Close() error {
	if s == nil {
		return nil
	}
	var closeErr error
	s.closeOnce.Do(func() {
		s.cancel()
		if err := s.listener.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
			closeErr = err
		}
		s.wg.Wait()
		if s.endpoint != "" {
			if err := os.Remove(s.endpoint); err != nil && !errors.Is(err, os.ErrNotExist) {
				closeErr = errors.Join(closeErr, err)
			}
		}
		if s.tokenPath != "" {
			if err := os.Remove(s.tokenPath); err != nil && !errors.Is(err, os.ErrNotExist) {
				closeErr = errors.Join(closeErr, err)
			}
		}
	})
	return closeErr
}

func (s *ControlServer) acceptLoop() {
	defer s.wg.Done()
	for {
		conn, err := s.listener.Accept()
		if err != nil {
			if s.ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return
			}
			continue
		}
		s.wg.Add(1)
		go func(c net.Conn) {
			defer s.wg.Done()
			defer c.Close()
			s.handleConn(c)
		}(conn)
	}
}

func (s *ControlServer) handleConn(conn net.Conn) {
	reader := bufio.NewReaderSize(conn, 64<<10)
	line, err := readBoundedLine(reader, maxControlLine)
	if err != nil {
		if !errors.Is(err, io.EOF) {
			writeControlResponse(conn, controlResponse{
				Error: &serve.Error{Code: serve.ErrBadRequest, Message: err.Error()},
			})
		}
		return
	}
	var req controlRequest
	if err := json.Unmarshal(line, &req); err != nil {
		writeControlResponse(conn, controlResponse{
			Error: &serve.Error{Code: serve.ErrBadRequest, Message: "malformed control request"},
		})
		return
	}
	if len(req.Token) == 0 || subtle.ConstantTimeCompare([]byte(req.Token), []byte(s.token)) != 1 {
		writeControlResponse(conn, controlResponse{
			Error: &serve.Error{Code: ErrUnauthorized, Message: "invalid or missing control token"},
		})
		return
	}
	if _, err := app.ParseAgentMode(string(req.Mode)); err != nil {
		writeControlResponse(conn, controlResponse{
			Error: &serve.Error{Code: serve.ErrBadRequest, Message: err.Error()},
		})
		return
	}
	var (
		res    json.RawMessage
		srvErr *serve.Error
	)
	if s.onDispatch != nil {
		res, srvErr = s.onDispatch(s.ctx, req.Op, req.Params, req.Mode)
	} else {
		res, srvErr = dispatchAppOp(s.ctx, s.app, req.Op, req.Params, req.Mode)
	}
	if srvErr != nil {
		writeControlResponse(conn, controlResponse{Error: srvErr})
		return
	}
	writeControlResponse(conn, controlResponse{OK: true, Result: res})
}

func writeControlResponse(w io.Writer, resp controlResponse) {
	b, err := json.Marshal(resp)
	if err != nil {
		return
	}
	_, _ = w.Write(append(b, '\n'))
}

func readBoundedLine(r *bufio.Reader, limit int) ([]byte, error) {
	var line []byte
	for {
		chunk, err := r.ReadSlice('\n')
		line = append(line, chunk...)
		if len(line) > limit {
			return nil, fmt.Errorf("control message exceeds %d bytes", limit)
		}
		if err == nil {
			return line, nil
		}
		if !errors.Is(err, bufio.ErrBufferFull) {
			return nil, err
		}
	}
}

func readControlToken(root string) (string, error) {
	b, err := os.ReadFile(ControlTokenPath(root))
	if err != nil {
		return "", err
	}
	tok := strings.TrimSpace(string(b))
	if tok == "" {
		return "", errors.New("empty control token")
	}
	return tok, nil
}

func operatorForMode(mode app.AgentMode) string {
	if mode == app.AgentModeYolo {
		return app.OperatorAgent
	}
	return ""
}

// dispatchAppOp enforces live-transport agent admission and executes one
// curated Jarvis operation directly against a.
func dispatchAppOp(ctx context.Context, a *app.App, op string, params json.RawMessage, mode app.AgentMode) (json.RawMessage, *serve.Error) {
	if len(params) == 0 {
		params = json.RawMessage(`{}`)
	}
	if err := a.AdmitAgentLive(op, params, mode); err != nil {
		return nil, err
	}
	var (
		out any
		err error
	)
	switch op {
	case "jarvis.frame.get":
		var p struct {
			RunID         string `json:"run_id"`
			ObservationID string `json:"observation_id"`
		}
		if err := workflow.DecodeStrict(params, &p); err != nil {
			return nil, &serve.Error{Code: serve.ErrBadRequest, Message: err.Error()}
		}
		obs, callErr := a.Frame(ctx, p.RunID, p.ObservationID)
		err = callErr
		out = struct {
			Observation computer.Observation `json:"observation"`
		}{Observation: obs}

	case "jarvis.run.start":
		var p app.StartRequest
		if err := workflow.DecodeStrict(params, &p); err != nil {
			return nil, &serve.Error{Code: serve.ErrBadRequest, Message: err.Error()}
		}
		id, callErr := a.StartWithOperator(p, operatorForMode(mode))
		err = callErr
		out = struct {
			RunID string `json:"run_id"`
		}{RunID: id}

	case "jarvis.run.list":
		var p struct{}
		if err := workflow.DecodeStrict(params, &p); err != nil {
			return nil, &serve.Error{Code: serve.ErrBadRequest, Message: err.Error()}
		}
		out = a.ListRuns()

	case "jarvis.run.get":
		var p app.RunQuery
		if err := workflow.DecodeStrict(params, &p); err != nil {
			return nil, &serve.Error{Code: serve.ErrBadRequest, Message: err.Error()}
		}
		out, err = a.QueryRun(p)

	case "jarvis.run.control":
		var p struct {
			RunID   string           `json:"run_id"`
			Control computer.Control `json:"control"`
		}
		if err := workflow.DecodeStrict(params, &p); err != nil {
			return nil, &serve.Error{Code: serve.ErrBadRequest, Message: err.Error()}
		}
		err = a.Control(ctx, p.RunID, p.Control)
		out = struct{}{}

	case "jarvis.intervention.list":
		var p struct {
			RunID string `json:"run_id"`
		}
		if err := workflow.DecodeStrict(params, &p); err != nil {
			return nil, &serve.Error{Code: serve.ErrBadRequest, Message: err.Error()}
		}
		list, callErr := a.ListInterventions(p.RunID)
		err = callErr
		out = struct {
			Interventions []computer.InterventionRequest `json:"interventions"`
		}{Interventions: list}

	case "jarvis.discovery.start":
		var p app.DiscoveryRequest
		if err := workflow.DecodeStrict(params, &p); err != nil {
			return nil, &serve.Error{Code: serve.ErrBadRequest, Message: err.Error()}
		}
		id, callErr := a.DiscoverWithOperator(p, operatorForMode(mode))
		err = callErr
		out = struct {
			RunID string `json:"run_id"`
		}{RunID: id}

	case "jarvis.discovery.get":
		var p struct {
			RunID              string `json:"run_id"`
			CursorRecords      int    `json:"cursor_records,omitempty"`
			KnownObservationID string `json:"known_observation_id,omitempty"`
			OmitScreenshot     bool   `json:"omit_screenshot,omitempty"`
		}
		if err := workflow.DecodeStrict(params, &p); err != nil {
			return nil, &serve.Error{Code: serve.ErrBadRequest, Message: err.Error()}
		}
		out, err = a.QueryRun(app.RunQuery{
			RunID:              p.RunID,
			CursorRecords:      p.CursorRecords,
			KnownObservationID: p.KnownObservationID,
			OmitScreenshot:     p.OmitScreenshot,
		})

	case "jarvis.catalog.list":
		var p struct{}
		if err := workflow.DecodeStrict(params, &p); err != nil {
			return nil, &serve.Error{Code: serve.ErrBadRequest, Message: err.Error()}
		}
		entries, callErr := a.Catalog().List()
		err = callErr
		out = struct {
			Entries []catalog.Entry `json:"entries"`
		}{Entries: entries}

	case "jarvis.capability.read":
		var p struct {
			Path string `json:"path"`
		}
		if err := workflow.DecodeStrict(params, &p); err != nil {
			return nil, &serve.Error{Code: serve.ErrBadRequest, Message: err.Error()}
		}
		prog, callErr := a.Compile(p.Path)
		if callErr != nil {
			err = callErr
		} else {
			resolved := p.Path
			if !filepath.IsAbs(resolved) {
				resolved = filepath.Join(a.Root(), resolved)
			}
			out = struct {
				Digest     string              `json:"digest"`
				Capability workflow.Capability `json:"capability"`
				Source     string              `json:"source,omitempty"`
				Path       string              `json:"path,omitempty"`
			}{
				Digest:     prog.Digest(),
				Capability: prog.Capability(),
				Source:     string(prog.Bytes()),
				Path:       resolved,
			}
		}

	case "jarvis.doctor":
		var p struct{}
		if err := workflow.DecodeStrict(params, &p); err != nil {
			return nil, &serve.Error{Code: serve.ErrBadRequest, Message: err.Error()}
		}
		diag := a.Doctor(ctx)
		if ctxErr := ctx.Err(); ctxErr != nil {
			err = ctxErr
		} else {
			out = diag
		}

	default:
		return nil, &serve.Error{
			Code:    app.ErrAgentRefused,
			Message: fmt.Sprintf("%s is not exposed on the MCP control bridge", op),
		}
	}

	if err != nil {
		return nil, &serve.Error{Code: "E_JARVIS", Message: err.Error()}
	}
	raw, err := json.Marshal(out)
	if err != nil {
		return nil, &serve.Error{Code: "E_JARVIS", Message: err.Error()}
	}
	return raw, nil
}

// sendControlRequest dials the control channel, sends one authenticated
// request, and returns the decoded response.
func sendControlRequest(ctx context.Context, root, token string, req controlRequest) (controlResponse, bool, error) {
	conn, err := dialControl(ctx, ControlDir(root))
	if err != nil {
		return controlResponse{}, false, err
	}
	defer conn.Close()

	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	}
	stopCancel := context.AfterFunc(ctx, func() {
		_ = conn.SetDeadline(time.Now())
	})
	defer stopCancel()

	req.Token = token
	payload, err := json.Marshal(req)
	if err != nil {
		return controlResponse{}, true, err
	}
	if _, err := conn.Write(append(payload, '\n')); err != nil {
		return controlResponse{}, true, err
	}
	line, err := readBoundedLine(bufio.NewReaderSize(conn, 64<<10), maxControlLine)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return controlResponse{}, true, ctxErr
		}
		return controlResponse{}, true, err
	}
	var resp controlResponse
	if err := json.Unmarshal(line, &resp); err != nil {
		return controlResponse{}, true, fmt.Errorf("malformed control response: %w", err)
	}
	return resp, true, nil
}
