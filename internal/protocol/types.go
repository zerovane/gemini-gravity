package protocol

import "context"

// Version is the canonical release version of gemini-gravity (overrideable via -ldflags -X).
var Version = "0.2.0"

// Lane separates low-latency read/control operations from potentially slow I/O or waits.
type Lane string

const (
	LaneFast Lane = "fast"
	LaneSlow Lane = "slow"
)

// ToolAnnotations follows MCP tool hint conventions so clients can reduce unnecessary prompts.
type ToolAnnotations struct {
	ReadOnlyHint    bool `json:"readOnlyHint"`
	DestructiveHint bool `json:"destructiveHint"`
	IdempotentHint  bool `json:"idempotentHint"`
	OpenWorldHint   bool `json:"openWorldHint"`
}

// ToolSpec describes a single flat-schema MCP tool.
type ToolSpec struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	InputSchema map[string]any  `json:"inputSchema"`
	Annotations ToolAnnotations `json:"annotations"`
	Lane        Lane            `json:"-"`
}

// ContentBlock represents an MCP content item (text or image).
type ContentBlock struct {
	Type     string `json:"type"`
	Text     string `json:"text,omitempty"`
	Data     string `json:"data,omitempty"`
	MimeType string `json:"mimeType,omitempty"`
}

// ToolResult is the unified response envelope across all built-in and downstream tools.
type ToolResult struct {
	Content []ContentBlock `json:"content"`
	IsError bool           `json:"isError,omitempty"`
	Meta    map[string]any `json:"meta,omitempty"`
}

// TextResult creates a standard text ToolResult with optional metadata.
func TextResult(text string, meta map[string]any) *ToolResult {
	return &ToolResult{
		Content: []ContentBlock{{Type: "text", Text: text}},
		Meta:    meta,
	}
}

// ErrorResult creates a tool-level error response.
func ErrorResult(msg string) *ToolResult {
	return &ToolResult{
		Content: []ContentBlock{{Type: "text", Text: msg}},
		IsError: true,
	}
}

// ToolProvider is the unified plugin interface for built-in engines and downstream MCP hubs.
type ToolProvider interface {
	Name() string
	ListTools() []ToolSpec
	Call(ctx context.Context, toolName string, args map[string]any) (*ToolResult, error)
}

// RPCRequest is the internal Unix Socket multiplexing request frame.
type RPCRequest struct {
	ID     string         `json:"id"`
	Method string         `json:"method"`
	Params map[string]any `json:"params,omitempty"`
}

// RPCResponse is the internal Unix Socket multiplexing response frame.
type RPCResponse struct {
	ID     string `json:"id"`
	Result any    `json:"result,omitempty"`
	Error  string `json:"error,omitempty"`
}
