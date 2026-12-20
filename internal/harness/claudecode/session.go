package claudecode

import (
	"encoding/json"
	"strings"

	"github.com/TheSlopMachine/llm-router-asterisk-bridge/internal/failure"
	"github.com/TheSlopMachine/llm-router-asterisk-bridge/internal/harness"
	"github.com/TheSlopMachine/llm-router-asterisk-bridge/internal/openai"
)

// Runner is a running Claude Code. Process implements it; tests replace it.
type Runner interface {
	Send(content []map[string]any) error
	Events() <-chan Event
	Done() <-chan struct{}
	Close()
	Kill()
	Failure() string
}

// session turns the stream-json events of one Claude Code into harness
// events.
type session struct {
	process Runner
	events  chan harness.Event
}

func newSession(process Runner) *session {
	current := &session{process: process, events: make(chan harness.Event, 256)}
	go current.translate()
	return current
}

func (s *session) Send(parts []openai.ContentPart) error {
	blocks, err := Blocks(parts)
	if err != nil {
		return failure.New(failure.InvalidRequest, "%v", err)
	}
	if err := s.process.Send(blocks); err != nil {
		return failure.New(failure.Upstream, "%v", err)
	}
	return nil
}

func (s *session) Events() <-chan harness.Event { return s.events }
func (s *session) Done() <-chan struct{}        { return s.process.Done() }
func (s *session) Close()                       { s.process.Close() }
func (s *session) Kill()                        { s.process.Kill() }
func (s *session) Failure() string              { return s.process.Failure() }

// turn is the state of one reply while it streams.
type turn struct {
	// blockCalls maps a stream block index to its tool call id.
	blockCalls     map[int]string
	calls          int
	usageSeen      bool
	messageOutput  int
	stopReason     string
	lastMessage    string
	assistantError string
	errorText      string
	rateLimit      *RateLimitInfo
}

func (s *session) translate() {
	defer close(s.events)
	current := &turn{blockCalls: map[int]string{}}
	for event := range s.process.Events() {
		if !event.TopLevel() {
			continue
		}
		for _, translated := range current.handle(event) {
			s.events <- translated
		}
		if event.Type == "result" {
			current = &turn{blockCalls: map[int]string{}}
		}
	}
}

func (t *turn) handle(event Event) []harness.Event {
	switch event.Type {
	case "system":
		if event.Subtype != "init" {
			return nil
		}
		for _, tool := range event.Tools {
			if !strings.HasPrefix(tool, ToolPrefix) {
				return []harness.Event{harness.Fail(failure.New(failure.Upstream, "Claude Code offered the tool %s; the bridge allows relay tools only", tool))}
			}
		}
		return []harness.Event{{Kind: harness.Started, Session: event.SessionID}}
	case "rate_limit_event":
		if event.RateLimitInfo == nil {
			return nil
		}
		if event.RateLimitInfo.Status == "rejected" {
			t.rateLimit = event.RateLimitInfo
		}
		return []harness.Event{{Kind: harness.Limits, Windows: []harness.Window{event.RateLimitInfo.window()}}}
	case "assistant":
		if event.UUID != "" {
			t.lastMessage = event.UUID
		}
		if event.Error != "" {
			t.assistantError = event.Error
			t.errorText = messageText(event.Message)
		}
	case "stream_event":
		return t.stream(event.Event)
	case "result":
		var events []harness.Event
		if event.Usage != nil && !t.usageSeen {
			events = append(events, harness.Event{Kind: harness.Usage, Tokens: tokens(*event.Usage)})
		}
		if event.IsError || t.assistantError != "" {
			return append(events, harness.Fail(t.failure(event)))
		}
		if t.stopReason == "" {
			t.stopReason = event.StopReason
		}
		return append(events, harness.Event{Kind: harness.TurnEnd, StopReason: finishReason(t.stopReason), Position: t.lastMessage})
	}
	return nil
}

func (t *turn) stream(raw json.RawMessage) []harness.Event {
	var event StreamEvent
	if err := json.Unmarshal(raw, &event); err != nil {
		return nil
	}
	switch event.Type {
	case "message_start":
		t.messageOutput = 0
		if event.Message != nil && event.Message.Usage != nil {
			t.usageSeen = true
			usage := *event.Message.Usage
			usage.OutputTokens = 0
			return []harness.Event{{Kind: harness.Usage, Tokens: tokens(usage)}}
		}
	case "content_block_start":
		if event.ContentBlock == nil || event.ContentBlock.Type != "tool_use" {
			return nil
		}
		name, relayTool := strings.CutPrefix(event.ContentBlock.Name, ToolPrefix)
		if !relayTool {
			return []harness.Event{harness.Fail(failure.New(failure.Upstream, "the model called %s, which is not a client tool", event.ContentBlock.Name))}
		}
		t.blockCalls[event.Index] = event.ContentBlock.ID
		t.calls++
		return []harness.Event{{Kind: harness.ToolStart, Call: harness.ToolCall{ID: event.ContentBlock.ID, Tool: name}}}
	case "content_block_delta":
		var delta BlockDelta
		if json.Unmarshal(event.Delta, &delta) != nil {
			return nil
		}
		switch delta.Type {
		case "text_delta":
			return []harness.Event{{Kind: harness.TextDelta, Text: delta.Text}}
		case "thinking_delta":
			if delta.Thinking != "" {
				return []harness.Event{{Kind: harness.ReasoningDelta, Text: delta.Thinking}}
			}
		case "input_json_delta":
			if id, found := t.blockCalls[event.Index]; found && delta.PartialJSON != "" {
				return []harness.Event{{Kind: harness.ToolArguments, Call: harness.ToolCall{ID: id, Arguments: delta.PartialJSON}}}
			}
		}
	case "message_delta":
		var delta MessageDelta
		if json.Unmarshal(event.Delta, &delta) == nil && delta.StopReason != "" {
			t.stopReason = delta.StopReason
		}
		if event.Usage != nil {
			t.messageOutput = event.Usage.OutputTokens
		}
	case "message_stop":
		events := []harness.Event{{Kind: harness.Usage, Tokens: harness.Tokens{Output: t.messageOutput}}}
		t.messageOutput = 0
		if t.stopReason == "tool_use" && t.calls > 0 {
			t.calls = 0
			t.blockCalls = map[int]string{}
			events = append(events, harness.Event{Kind: harness.ToolsIssued})
		}
		return events
	}
	return nil
}

func tokens(usage Usage) harness.Tokens {
	return harness.Tokens{
		Input:      usage.InputTokens,
		CachedRead: usage.CacheReadInputTokens,
		CacheWrite: usage.CacheCreationInputTokens,
		Output:     usage.OutputTokens,
	}
}

// failure classifies a failed turn.
func (t *turn) failure(result Event) *failure.Error {
	message := t.errorText
	if message == "" {
		message = result.Result
	}
	if message == "" {
		message = "Claude Code ended the turn with an error"
	}
	resetAt, window := int64(0), ""
	if t.rateLimit != nil {
		resetAt, window = t.rateLimit.ResetsAt, t.rateLimit.window().Name
	}
	status := 0
	if result.APIErrorStatus != nil {
		status = *result.APIErrorStatus
	}
	switch {
	case t.assistantError == "authentication_failed" || status == 401 || status == 403:
		return failure.New(failure.NotSignedIn, "%s", message)
	case t.assistantError == "rate_limit" || t.rateLimit != nil || status == 429:
		return &failure.Error{Code: failure.RateLimit, Message: message, ResetAt: resetAt, Window: window}
	case t.assistantError == "billing_error" || status == 402:
		return failure.New(failure.Billing, "%s", message)
	case t.assistantError == "invalid_request" || status == 400 || status == 413:
		return failure.New(failure.InvalidRequest, "%s", message)
	case status == 529 || status == 503:
		return failure.New(failure.Overloaded, "%s", message)
	default:
		return failure.New(failure.Upstream, "%s", message)
	}
}

func finishReason(stopReason string) string {
	switch stopReason {
	case "max_tokens":
		return "length"
	case "refusal":
		return "content_filter"
	default:
		return "stop"
	}
}

func messageText(raw json.RawMessage) string {
	var message struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	}
	if json.Unmarshal(raw, &message) != nil {
		return ""
	}
	var parts []string
	for _, block := range message.Content {
		if block.Type == "text" {
			parts = append(parts, block.Text)
		}
	}
	return strings.Join(parts, "\n")
}
