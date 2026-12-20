// Package claudecode adapts Claude Code, the official CLI by Anthropic. It
// runs in print mode with stream-json input and output.
package claudecode

import (
	"encoding/json"

	"github.com/TheSlopMachine/llm-router-asterisk-bridge/internal/harness"
)

// Event is one stream-json line. Only the fields the bridge reads are
// decoded; the rest stays in the raw line.
type Event struct {
	Type            string  `json:"type"`
	Subtype         string  `json:"subtype"`
	SessionID       string  `json:"session_id"`
	UUID            string  `json:"uuid"`
	ParentToolUseID *string `json:"parent_tool_use_id"`

	// system/init
	Tools        []string          `json:"tools"`
	MCPServers   []MCPServerStatus `json:"mcp_servers"`
	Model        string            `json:"model"`
	APIKeySource string            `json:"apiKeySource"`

	// stream_event
	Event json.RawMessage `json:"event"`

	// assistant and user
	Message           json.RawMessage `json:"message"`
	Error             string          `json:"error"`
	IsAPIErrorMessage bool            `json:"is_api_error_message"`

	// result
	IsError        bool   `json:"is_error"`
	Result         string `json:"result"`
	APIErrorStatus *int   `json:"api_error_status"`
	TerminalReason string `json:"terminal_reason"`
	StopReason     string `json:"stop_reason"`
	Usage          *Usage `json:"usage"`

	// rate_limit_event
	RateLimitInfo *RateLimitInfo `json:"rate_limit_info"`

	// control_response, decoded as ControlResponse. It stays raw so that
	// another event with a "response" field of a different shape still
	// decodes.
	Response json.RawMessage `json:"response"`
}

// ControlResponse answers one control request.
type ControlResponse struct {
	Subtype   string          `json:"subtype"`
	RequestID string          `json:"request_id"`
	Error     string          `json:"error"`
	Response  json.RawMessage `json:"response"`
}

// MCPServerStatus is the state of one MCP server at startup.
type MCPServerStatus struct {
	Name   string `json:"name"`
	Status string `json:"status"`
}

// Usage is the token count Claude Code reports.
type Usage struct {
	InputTokens              int `json:"input_tokens"`
	OutputTokens             int `json:"output_tokens"`
	CacheCreationInputTokens int `json:"cache_creation_input_tokens"`
	CacheReadInputTokens     int `json:"cache_read_input_tokens"`
}

// RateLimitInfo is the subscription limit state.
type RateLimitInfo struct {
	Status        string   `json:"status"`
	ResetsAt      int64    `json:"resetsAt"`
	RateLimitType string   `json:"rateLimitType"`
	Utilization   *float64 `json:"utilization"`
}

// window is the limit window the info describes. An info without a type
// names the subscription as a whole.
func (r RateLimitInfo) window() harness.Window {
	name := r.RateLimitType
	if name == "" {
		name = "subscription"
	}
	return harness.Window{Name: name, Status: r.Status, Utilization: r.Utilization, ResetsAt: r.ResetsAt}
}

// TopLevel reports whether the event belongs to the main conversation and
// not to a subagent.
func (e Event) TopLevel() bool { return e.ParentToolUseID == nil || *e.ParentToolUseID == "" }

// StreamEvent is one raw Messages API stream event.
type StreamEvent struct {
	Type         string          `json:"type"`
	Index        int             `json:"index"`
	Message      *StreamMessage  `json:"message"`
	ContentBlock *ContentBlock   `json:"content_block"`
	Delta        json.RawMessage `json:"delta"`
	Usage        *Usage          `json:"usage"`
}

// StreamMessage is the message of message_start.
type StreamMessage struct {
	ID    string `json:"id"`
	Model string `json:"model"`
	Usage *Usage `json:"usage"`
}

// ContentBlock is the block of content_block_start.
type ContentBlock struct {
	Type string `json:"type"`
	ID   string `json:"id"`
	Name string `json:"name"`
	Text string `json:"text"`
}

// BlockDelta is the delta of content_block_delta.
type BlockDelta struct {
	Type        string `json:"type"`
	Text        string `json:"text"`
	Thinking    string `json:"thinking"`
	PartialJSON string `json:"partial_json"`
}

// MessageDelta is the delta of message_delta.
type MessageDelta struct {
	StopReason string `json:"stop_reason"`
}
