// Package mcpserver implements the line-delimited JSON-RPC 2.0 MCP stdio
// protocol for mssql-mcp.
package mcpserver

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"

	"github.com/romeldev/mssql-mcp/internal/tools"
)

const (
	fallbackProtocolVersion = "2025-06-18"
	serverName              = "mssql-mcp"
)

var supportedProtocolVersions = map[string]bool{
	"2024-11-05": true,
	"2025-03-26": true,
	"2025-06-18": true,
	"2025-11-25": true,
}

// ToolService is the subset of tools.Service used by the protocol server.
type ToolService interface {
	ListTools() []tools.ToolDef
	Call(ctx context.Context, name string, rawArgs json.RawMessage) (tools.Result, *tools.ProtocolError)
}

// Server handles MCP JSON-RPC requests.
type Server struct {
	tools   ToolService
	version string
	logger  io.Writer
}

// New creates a protocol server around a tool service and build version.
func New(toolService ToolService, version string, logger io.Writer) *Server {
	if version == "" {
		version = "dev"
	}
	if logger == nil {
		logger = io.Discard
	}
	return &Server{tools: toolService, version: version, logger: logger}
}

type inputLine struct {
	data []byte
	err  error
}

// Serve processes line-delimited JSON-RPC messages until EOF or context
// cancellation. Only protocol messages are written to out.
func (s *Server) Serve(ctx context.Context, in io.Reader, out io.Writer) error {
	lines := make(chan inputLine)
	go func() {
		defer close(lines)
		reader := bufio.NewReaderSize(in, 64*1024)
		for {
			line, err := reader.ReadBytes('\n')
			if len(line) > 0 {
				select {
				case lines <- inputLine{data: line}:
				case <-ctx.Done():
					return
				}
			}
			if err != nil {
				if err != io.EOF {
					select {
					case lines <- inputLine{err: err}:
					case <-ctx.Done():
					}
				}
				return
			}
		}
	}()

	for {
		select {
		case <-ctx.Done():
			return nil
		case item, ok := <-lines:
			if !ok {
				return nil
			}
			if item.err != nil {
				return item.err
			}
			if err := s.handleLine(ctx, item.data, out); err != nil {
				return err
			}
		}
	}
}

type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type successResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result"`
}

type errorResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Error   *rpcError       `json:"error"`
}

func (s *Server) handleLine(ctx context.Context, line []byte, out io.Writer) error {
	trimmed := bytes.TrimSpace(line)
	if len(trimmed) == 0 {
		return nil
	}

	var generic any
	if err := json.Unmarshal(trimmed, &generic); err != nil {
		return writeError(out, nil, -32700, "Parse error")
	}
	if _, ok := generic.(map[string]any); !ok {
		return writeError(out, nil, -32600, "Invalid Request")
	}

	var req rpcRequest
	if err := json.Unmarshal(trimmed, &req); err != nil {
		return writeError(out, nil, -32600, "Invalid Request")
	}
	isNotification := len(req.ID) == 0
	if req.JSONRPC != "2.0" || req.Method == "" {
		if isNotification {
			return nil
		}
		return writeError(out, req.ID, -32600, "Invalid Request")
	}

	switch req.Method {
	case "notifications/initialized":
		return nil
	case "initialize":
		if isNotification {
			return nil
		}
		return s.handleInitialize(req, out)
	case "ping":
		if isNotification {
			return nil
		}
		return writeResult(out, req.ID, map[string]any{})
	case "tools/list":
		if isNotification {
			return nil
		}
		list := s.tools.ListTools()
		if list == nil {
			list = []tools.ToolDef{}
		}
		return writeResult(out, req.ID, map[string]any{"tools": list})
	case "tools/call":
		if isNotification {
			// Still execute the tool call, but notifications get no response.
			_, _ = s.handleToolCall(ctx, req.Params)
			return nil
		}
		result, rpcErr := s.handleToolCall(ctx, req.Params)
		if rpcErr != nil {
			return writeError(out, req.ID, rpcErr.Code, rpcErr.Message)
		}
		return writeResult(out, req.ID, result)
	default:
		if isNotification {
			return nil
		}
		return writeError(out, req.ID, -32601, fmt.Sprintf("Method not found: %s", req.Method))
	}
}

type initializeParams struct {
	ProtocolVersion string `json:"protocolVersion"`
}

type initializeResult struct {
	ProtocolVersion string            `json:"protocolVersion"`
	Capabilities    map[string]any    `json:"capabilities"`
	ServerInfo      map[string]string `json:"serverInfo"`
}

func (s *Server) handleInitialize(req rpcRequest, out io.Writer) error {
	var params initializeParams
	if len(bytes.TrimSpace(req.Params)) > 0 {
		if err := json.Unmarshal(req.Params, &params); err != nil {
			return writeError(out, req.ID, -32602, "Invalid params")
		}
	}
	version := fallbackProtocolVersion
	if supportedProtocolVersions[params.ProtocolVersion] {
		version = params.ProtocolVersion
	}
	result := initializeResult{
		ProtocolVersion: version,
		Capabilities: map[string]any{
			"tools": map[string]any{},
		},
		ServerInfo: map[string]string{
			"name":    serverName,
			"version": s.version,
		},
	}
	return writeResult(out, req.ID, result)
}

type toolCallParams struct {
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
}

type textContent struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type toolCallResult struct {
	Content []textContent `json:"content"`
	IsError bool          `json:"isError"`
}

func (s *Server) handleToolCall(ctx context.Context, rawParams json.RawMessage) (toolCallResult, *rpcError) {
	if len(bytes.TrimSpace(rawParams)) == 0 {
		return toolCallResult{}, &rpcError{Code: -32602, Message: "Invalid params: missing tool name"}
	}
	var params toolCallParams
	if err := json.Unmarshal(rawParams, &params); err != nil {
		return toolCallResult{}, &rpcError{Code: -32602, Message: "Invalid params"}
	}
	if params.Name == "" {
		return toolCallResult{}, &rpcError{Code: -32602, Message: "Invalid params: missing tool name"}
	}
	result, perr := s.tools.Call(ctx, params.Name, params.Arguments)
	if perr != nil {
		code := perr.Code
		if code == 0 {
			code = -32602
		}
		return toolCallResult{}, &rpcError{Code: code, Message: perr.Message}
	}
	return toolCallResult{
		Content: []textContent{{Type: "text", Text: result.Text}},
		IsError: result.IsError,
	}, nil
}

func writeResult(out io.Writer, id json.RawMessage, result any) error {
	if len(id) == 0 {
		id = json.RawMessage("null")
	}
	payload, err := json.Marshal(successResponse{
		JSONRPC: "2.0",
		ID:      id,
		Result:  result,
	})
	if err != nil {
		return err
	}
	payload = append(payload, '\n')
	_, err = out.Write(payload)
	return err
}

func writeError(out io.Writer, id json.RawMessage, code int, message string) error {
	if len(id) == 0 {
		id = json.RawMessage("null")
	}
	payload, err := json.Marshal(errorResponse{
		JSONRPC: "2.0",
		ID:      id,
		Error:   &rpcError{Code: code, Message: message},
	})
	if err != nil {
		return err
	}
	payload = append(payload, '\n')
	_, err = out.Write(payload)
	return err
}

// ErrServerClosed is reserved for future transport implementations.
var ErrServerClosed = errors.New("mcp server closed")
