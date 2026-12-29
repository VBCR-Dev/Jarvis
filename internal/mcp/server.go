package mcp

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"

	"github.com/bharathvbcr/Manvi/manvi/computer"
)

const (
	// ProtocolVersion is the MCP protocol version advertised during initialize.
	ProtocolVersion = "2025-03-26"
	serverName      = "jarvis"
	serverVersion   = "1.0.0"

	// Standard JSON-RPC 2.0 error codes.
	rpcParseError     = -32700
	rpcInvalidRequest = -32600
	rpcMethodNotFound = -32601
	rpcInvalidParams  = -32602
	rpcInternalError  = -32603

	maxStdioLine = 64 << 20
)

type jsonRPCRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type jsonRPCResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *jsonRPCError   `json:"error,omitempty"`
}

type jsonRPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    any    `json:"data,omitempty"`
}

// Tool describes one MCP tool exposed by `jarvis mcp`.
type Tool struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	InputSchema json.RawMessage `json:"inputSchema"`
}

// ContentBlock represents an MCP tool result content block (text or image).
type ContentBlock struct {
	Type     string `json:"type"`
	Text     string `json:"text,omitempty"`
	Data     string `json:"data,omitempty"`
	MIMEType string `json:"mimeType,omitempty"`
}

// ToolCallResult is the MCP tools/call result envelope.
type ToolCallResult struct {
	Content []ContentBlock `json:"content"`
	IsError bool           `json:"isError,omitempty"`
}

type toolSpec struct {
	tool     Tool
	op       string
	readOnly bool
}

var curatedTools = []toolSpec{
	{
		op:       "jarvis.frame.get",
		readOnly: true,
		tool: Tool{
			Name:        "jarvis_frame_get",
			Description: "Fetch a captured observation frame by run_id and observation_id, returning frame metadata as JSON text and the PNG screenshot as MCP image content.",
			InputSchema: json.RawMessage(`{
				"type": "object",
				"properties": {
					"run_id": {"type": "string", "description": "Active or finished run identifier."},
					"observation_id": {"type": "string", "description": "Observation identifier to retrieve."}
				},
				"required": ["run_id", "observation_id"],
				"additionalProperties": false
			}`),
		},
	},
	{
		op:       "jarvis.run.start",
		readOnly: false,
		tool: Tool{
			Name:        "jarvis_run_start",
			Description: "Start a live capability replay run against a target tenant.",
			InputSchema: json.RawMessage(`{
				"type": "object",
				"properties": {
					"capability_path": {"type": "string", "description": "Path to capability JSON inside the product root (outside .local/)."},
					"contract_path": {"type": "string", "description": "Path to acceptance contract JSON inside the product root (outside .local/)."},
					"tenant": {"type": "string", "enum": ["north", "south"], "description": "Target bank tenant."},
					"inputs": {"type": "object", "description": "Typed workflow inputs keyed by name."},
					"pid": {"type": "integer", "minimum": 0, "description": "Optional existing target application PID."},
					"fault": {"type": "string", "description": "Optional seeded bank fault name."},
					"variant": {"type": "string", "description": "Optional bank UI variant (none or renamed-controls)."},
					"assisted": {"type": "boolean", "description": "Enable explicitly requested safe model recovery."},
					"timeout_ms": {"type": "integer", "minimum": 0, "description": "Optional overall run timeout in milliseconds."}
				},
				"required": ["capability_path", "contract_path", "tenant"],
				"additionalProperties": false
			}`),
		},
	},
	{
		op:       "jarvis.run.list",
		readOnly: true,
		tool: Tool{
			Name:        "jarvis_run_list",
			Description: "List active and historical runs held by the Jarvis host.",
			InputSchema: json.RawMessage(`{
				"type": "object",
				"properties": {},
				"additionalProperties": false
			}`),
		},
	},
	{
		op:       "jarvis.run.get",
		readOnly: true,
		tool: Tool{
			Name:        "jarvis_run_get",
			Description: "Inspect a live or finished run, with optional incremental cursor polling or timeline filtering.",
			InputSchema: json.RawMessage(`{
				"type": "object",
				"properties": {
					"run_id": {"type": "string", "description": "Run identifier."},
					"cursor_records": {"type": "integer", "minimum": 0, "description": "Incremental record cursor."},
					"known_observation_id": {"type": "string", "description": "Omit screenshot if current observation matches this ID."},
					"omit_screenshot": {"type": "boolean", "description": "Omit inline screenshot data from the run view."},
					"query": {"type": "string", "description": "Text search filter over timeline records."},
					"kind": {"type": "string", "description": "Filter by record kind."},
					"stage": {"type": "string", "description": "Filter by workflow stage."},
					"actor": {"type": "string", "description": "Filter by actor."},
					"epoch": {"type": "integer", "minimum": 0, "description": "Filter by epoch."},
					"refusals_only": {"type": "boolean", "description": "Return only refusal records."},
					"offset": {"type": "integer", "minimum": 0, "description": "Pagination offset."},
					"limit": {"type": "integer", "minimum": 0, "description": "Pagination limit."}
				},
				"required": ["run_id"],
				"additionalProperties": false
			}`),
		},
	},
	{
		op:       "jarvis.run.control",
		readOnly: false,
		tool: Tool{
			Name:        "jarvis_run_control",
			Description: "Send a control signal to a live run. Safe controls (deny, cancel, pause, refresh, focus) are allowed by default; gate approvals require --yolo or JARVIS_AGENT_MODE=yolo.",
			InputSchema: json.RawMessage(`{
				"type": "object",
				"properties": {
					"run_id": {"type": "string", "description": "Run identifier."},
					"control": {
						"type": "object",
						"properties": {
							"kind": {"type": "string", "description": "Control kind (safe default: deny, cancel, pause, refresh, focus; yolo: approve, resume, etc.)."},
							"epoch": {"type": "integer", "minimum": 0, "description": "Current run epoch."},
							"action_id": {"type": "string", "description": "Pending action identifier for gate controls."},
							"observation_id": {"type": "string", "description": "Observation identifier for gate controls."}
						},
						"required": ["kind"]
					}
				},
				"required": ["run_id", "control"],
				"additionalProperties": false
			}`),
		},
	},
	{
		op:       "jarvis.intervention.list",
		readOnly: true,
		tool: Tool{
			Name:        "jarvis_intervention_list",
			Description: "List pending human intervention requests for a run.",
			InputSchema: json.RawMessage(`{
				"type": "object",
				"properties": {
					"run_id": {"type": "string", "description": "Run identifier."}
				},
				"required": ["run_id"],
				"additionalProperties": false
			}`),
		},
	},
	{
		op:       "jarvis.discovery.start",
		readOnly: false,
		tool: Tool{
			Name:        "jarvis_discovery_start",
			Description: "Start a live discovery run to explore a workflow and publish a capability.",
			InputSchema: json.RawMessage(`{
				"type": "object",
				"properties": {
					"tenant": {"type": "string", "enum": ["north", "south"], "description": "Target bank tenant."},
					"task": {"type": "string", "description": "Discovery objective description."},
					"inputs": {"type": "object", "description": "Typed workflow inputs keyed by name."},
					"pid": {"type": "integer", "minimum": 0, "description": "Optional existing target application PID."},
					"resume_session": {"type": "string", "description": "Optional saved discovery session to resume."},
					"provider": {"type": "string", "description": "Discovery LLM provider (gemini or fixture)."},
					"fixture": {"type": "string", "description": "Optional path to recorded discovery fixture transcript."},
					"timeout_ms": {"type": "integer", "minimum": 0, "description": "Optional overall discovery timeout in milliseconds."}
				},
				"required": ["tenant", "task"],
				"additionalProperties": false
			}`),
		},
	},
	{
		op:       "jarvis.discovery.get",
		readOnly: true,
		tool: Tool{
			Name:        "jarvis_discovery_get",
			Description: "Inspect the progress and records of a discovery run.",
			InputSchema: json.RawMessage(`{
				"type": "object",
				"properties": {
					"run_id": {"type": "string", "description": "Discovery run identifier."},
					"cursor_records": {"type": "integer", "minimum": 0, "description": "Incremental record cursor."},
					"known_observation_id": {"type": "string", "description": "Omit screenshot if current observation matches this ID."},
					"omit_screenshot": {"type": "boolean", "description": "Omit inline screenshot data."}
				},
				"required": ["run_id"],
				"additionalProperties": false
			}`),
		},
	},
	{
		op:       "jarvis.catalog.list",
		readOnly: true,
		tool: Tool{
			Name:        "jarvis_catalog_list",
			Description: "List registered capabilities in the Jarvis catalog.",
			InputSchema: json.RawMessage(`{
				"type": "object",
				"properties": {},
				"additionalProperties": false
			}`),
		},
	},
	{
		op:       "jarvis.capability.read",
		readOnly: true,
		tool: Tool{
			Name:        "jarvis_capability_read",
			Description: "Read and compile a capability file inside the product root (outside .local/).",
			InputSchema: json.RawMessage(`{
				"type": "object",
				"properties": {
					"path": {"type": "string", "description": "Path to capability JSON file inside the product root."}
				},
				"required": ["path"],
				"additionalProperties": false
			}`),
		},
	},
	{
		op:       "jarvis.doctor",
		readOnly: true,
		tool: Tool{
			Name:        "jarvis_doctor",
			Description: "Inspect Jarvis host, broker, verifier, and credential health.",
			InputSchema: json.RawMessage(`{
				"type": "object",
				"properties": {},
				"additionalProperties": false
			}`),
		},
	},
}

// Server implements a curated JSON-RPC 2.0 Model Context Protocol server
// backed by a local Bridge.
type Server struct {
	bridge *Bridge
	tools  map[string]toolSpec
}

// NewServer constructs a curated MCP Server using bridge.
func NewServer(bridge *Bridge) *Server {
	byName := make(map[string]toolSpec, len(curatedTools))
	for _, spec := range curatedTools {
		byName[spec.tool.Name] = spec
	}
	return &Server{
		bridge: bridge,
		tools:  byName,
	}
}

// Tools returns the ordered list of curated MCP tools.
func (s *Server) Tools() []Tool {
	out := make([]Tool, len(curatedTools))
	for i, spec := range curatedTools {
		out[i] = spec.tool
	}
	return out
}

// HandleMessage processes one raw JSON-RPC 2.0 message and returns the encoded
// response bytes, or (nil, false) for a JSON-RPC notification that requires no
// response.
func (s *Server) HandleMessage(ctx context.Context, raw []byte) ([]byte, bool) {
	var req jsonRPCRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		return marshalRPC(jsonRPCResponse{
			JSONRPC: "2.0",
			ID:      json.RawMessage("null"),
			Error:   &jsonRPCError{Code: rpcParseError, Message: "parse error: " + err.Error()},
		}), true
	}
	if req.JSONRPC != "2.0" || strings.TrimSpace(req.Method) == "" {
		id := req.ID
		if len(id) == 0 {
			id = json.RawMessage("null")
		}
		return marshalRPC(jsonRPCResponse{
			JSONRPC: "2.0",
			ID:      id,
			Error:   &jsonRPCError{Code: rpcInvalidRequest, Message: "invalid JSON-RPC 2.0 request"},
		}), true
	}

	// JSON-RPC notifications omit the id field and must not receive a response.
	isNotification := len(req.ID) == 0
	resp := s.dispatch(ctx, req)
	if isNotification {
		return nil, false
	}
	return marshalRPC(resp), true
}

func marshalRPC(resp jsonRPCResponse) []byte {
	b, err := json.Marshal(resp)
	if err != nil {
		return []byte(`{"jsonrpc":"2.0","id":null,"error":{"code":-32603,"message":"failed to encode response"}}`)
	}
	return b
}

func (s *Server) dispatch(ctx context.Context, req jsonRPCRequest) jsonRPCResponse {
	switch req.Method {
	case "initialize":
		var p struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		if len(req.Params) > 0 {
			_ = json.Unmarshal(req.Params, &p)
		}
		version := ProtocolVersion
		if p.ProtocolVersion != "" {
			version = p.ProtocolVersion
		}
		return jsonRPCResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result: map[string]any{
				"protocolVersion": version,
				"capabilities": map[string]any{
					"tools": map[string]any{},
				},
				"serverInfo": map[string]any{
					"name":    serverName,
					"version": serverVersion,
				},
			},
		}

	case "notifications/initialized", "notifications/cancelled":
		return jsonRPCResponse{JSONRPC: "2.0", ID: req.ID, Result: map[string]any{}}

	case "ping":
		return jsonRPCResponse{JSONRPC: "2.0", ID: req.ID, Result: map[string]any{}}

	case "tools/list":
		return jsonRPCResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result: map[string]any{
				"tools": s.Tools(),
			},
		}

	case "tools/call":
		var p struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if err := json.Unmarshal(req.Params, &p); err != nil || strings.TrimSpace(p.Name) == "" {
			return jsonRPCResponse{
				JSONRPC: "2.0",
				ID:      req.ID,
				Error:   &jsonRPCError{Code: rpcInvalidParams, Message: "tools/call requires name and arguments"},
			}
		}
		result := s.callTool(ctx, p.Name, p.Arguments)
		return jsonRPCResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result:  result,
		}

	default:
		return jsonRPCResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Error:   &jsonRPCError{Code: rpcMethodNotFound, Message: fmt.Sprintf("method %q not found", req.Method)},
		}
	}
}

func (s *Server) callTool(ctx context.Context, name string, args json.RawMessage) ToolCallResult {
	spec, ok := s.tools[name]
	if !ok {
		return toolErrorResult("E_AGENT_REFUSED", fmt.Sprintf("tool %q is not exposed by jarvis mcp; human-only approvals and secret reads are refused by default", name))
	}
	if len(args) == 0 || string(args) == "null" {
		args = json.RawMessage(`{}`)
	}
	raw, srvErr, err := s.bridge.Call(ctx, spec.op, args, spec.readOnly)
	if err != nil {
		return toolErrorResult("E_BRIDGE", err.Error())
	}
	if srvErr != nil {
		return toolErrorResult(srvErr.Code, srvErr.Message)
	}
	if spec.op == "jarvis.frame.get" {
		return formatFrameResult(raw)
	}
	return ToolCallResult{
		Content: []ContentBlock{
			{Type: "text", Text: string(raw)},
		},
	}
}

func toolErrorResult(code, message string) ToolCallResult {
	payload, _ := json.Marshal(struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	}{Code: code, Message: message})
	return ToolCallResult{
		IsError: true,
		Content: []ContentBlock{
			{Type: "text", Text: string(payload)},
		},
	}
}

// formatFrameResult splits jarvis.frame.get's Observation into JSON metadata
// (without the raw base64 payload) as a text block and the PNG screenshot as
// an MCP image content block.
func formatFrameResult(raw json.RawMessage) ToolCallResult {
	var resp struct {
		Observation computer.Observation `json:"observation"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return ToolCallResult{
			Content: []ContentBlock{{Type: "text", Text: string(raw)}},
		}
	}
	imgData := resp.Observation.Screenshot.Base64
	mimeType := resp.Observation.Screenshot.MIMEType
	if mimeType == "" {
		mimeType = "image/png"
	}
	metaObs := resp.Observation
	metaObs.Screenshot.Base64 = ""
	metaBytes, err := json.Marshal(struct {
		Observation computer.Observation `json:"observation"`
	}{Observation: metaObs})
	if err != nil {
		metaBytes = raw
	}
	blocks := []ContentBlock{
		{Type: "text", Text: string(metaBytes)},
	}
	if imgData != "" {
		blocks = append(blocks, ContentBlock{
			Type:     "image",
			Data:     imgData,
			MIMEType: mimeType,
		})
	}
	return ToolCallResult{Content: blocks}
}

// ServeStdio serves JSON-RPC 2.0 MCP frames line-by-line from r to w until
// EOF or ctx cancellation. Only JSON-RPC frames are ever written to w.
func (s *Server) ServeStdio(ctx context.Context, r io.Reader, w io.Writer) error {
	reader := bufio.NewReaderSize(r, 64<<10)
	var writeMu sync.Mutex
	for {
		if err := ctx.Err(); err != nil {
			return nil
		}
		line, err := readBoundedLine(reader, maxStdioLine)
		if err != nil {
			if errors.Is(err, io.EOF) {
				if len(strings.TrimSpace(string(line))) == 0 {
					return nil
				}
			} else {
				return err
			}
		}
		trimmed := strings.TrimSpace(string(line))
		if trimmed == "" {
			if errors.Is(err, io.EOF) {
				return nil
			}
			continue
		}
		respBytes, send := s.HandleMessage(ctx, []byte(trimmed))
		if send {
			writeMu.Lock()
			_, werr := w.Write(append(respBytes, '\n'))
			writeMu.Unlock()
			if werr != nil {
				return werr
			}
		}
		if errors.Is(err, io.EOF) {
			return nil
		}
	}
}
