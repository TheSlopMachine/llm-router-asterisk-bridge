package conversation

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"github.com/TheSlopMachine/llm-router-asterisk-bridge/internal/claude"
	"github.com/TheSlopMachine/llm-router-asterisk-bridge/internal/failure"
	"github.com/TheSlopMachine/llm-router-asterisk-bridge/internal/openai"
)

// segment is one reply to the client: the stream from the request until a
// stop for tool calls or the end of the turn.
type segment struct {
	id      string
	created int64
	model   string
	emit    Emit

	started   bool
	text      strings.Builder
	reasoning strings.Builder
	calls     []openai.ToolCall
	// modelNames maps a tool call id to the name the model used.
	modelNames map[string]string
	// blockCalls maps a stream block index to its tool call index.
	blockCalls map[int]int
	blockTypes map[int]string

	usage         claude.Usage
	messageOutput int
	stopReason    string

	assistantError string
	errorText      string
	rateLimit      *claude.RateLimitInfo
}

// readSegment streams one reply and records where the conversation stopped.
func (m *Manager) readSegment(ctx context.Context, selected *conversation, current *plan, emit Emit) error {
	reply := &segment{
		id:         "chatcmpl-" + randomHex(12),
		created:    time.Now().Unix(),
		model:      current.request.Model,
		emit:       emit,
		modelNames: map[string]string{},
		blockCalls: map[int]int{},
		blockTypes: map[int]string{},
	}
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case event, open := <-selected.process.Events():
			if !open {
				return processEnded(selected.process)
			}
			done, err := m.handleEvent(selected, reply, event)
			if err != nil {
				return err
			}
			switch done {
			case toolStop:
				if err := reply.finish("tool_calls"); err != nil {
					return err
				}
				return m.finishTools(selected, current, reply.text.String(), reply.calls, reply.modelNames)
			case turnEnd:
				if err := reply.finish(finishReason(reply.stopReason)); err != nil {
					return err
				}
				return m.finishTurn(selected, current, reply.text.String())
			}
		}
	}
}

type outcome int

const (
	streaming outcome = iota
	toolStop
	turnEnd
)

func (m *Manager) handleEvent(selected *conversation, reply *segment, event claude.Event) (outcome, error) {
	if !event.TopLevel() {
		return streaming, nil
	}
	switch event.Type {
	case "system":
		if event.Subtype == "init" {
			if err := checkTools(event.Tools); err != nil {
				return streaming, err
			}
			selected.sessionID = event.SessionID
		}
	case "rate_limit_event":
		if event.RateLimitInfo != nil && event.RateLimitInfo.Status == "rejected" {
			reply.rateLimit = event.RateLimitInfo
		}
	case "assistant":
		if event.UUID != "" {
			selected.lastMessage = event.UUID
		}
		if event.Error != "" {
			reply.assistantError = event.Error
			reply.errorText = messageText(event.Message)
		}
	case "stream_event":
		return m.handleStream(selected, reply, event.Event)
	case "result":
		if event.Usage != nil && reply.usage == (claude.Usage{}) {
			reply.usage = *event.Usage
		}
		if event.IsError || reply.assistantError != "" {
			return streaming, reply.failure(event)
		}
		if reply.stopReason == "" {
			reply.stopReason = event.StopReason
		}
		return turnEnd, nil
	}
	return streaming, nil
}

func (m *Manager) handleStream(selected *conversation, reply *segment, raw json.RawMessage) (outcome, error) {
	var event claude.StreamEvent
	if err := json.Unmarshal(raw, &event); err != nil {
		return streaming, nil
	}
	switch event.Type {
	case "message_start":
		if event.Message != nil && event.Message.Usage != nil {
			reply.usage.InputTokens += event.Message.Usage.InputTokens
			reply.usage.CacheReadInputTokens += event.Message.Usage.CacheReadInputTokens
			reply.usage.CacheCreationInputTokens += event.Message.Usage.CacheCreationInputTokens
		}
		reply.messageOutput = 0
	case "content_block_start":
		if event.ContentBlock == nil {
			return streaming, nil
		}
		reply.blockTypes[event.Index] = event.ContentBlock.Type
		if event.ContentBlock.Type == "tool_use" {
			name, known := selected.session.ClientName(event.ContentBlock.Name)
			if !known {
				return streaming, failure.New(failure.Upstream, "the model called %s, which is not a client tool", event.ContentBlock.Name)
			}
			reply.blockCalls[event.Index] = len(reply.calls)
			reply.modelNames[event.ContentBlock.ID] = event.ContentBlock.Name
			reply.calls = append(reply.calls, openai.ToolCall{ID: event.ContentBlock.ID, Type: "function", Function: openai.FunctionCall{Name: name}})
			return streaming, reply.send(openai.Delta{ToolCalls: []openai.ToolCallDelta{{
				Index: len(reply.calls) - 1, ID: event.ContentBlock.ID, Type: "function",
				Function: openai.FunctionCallDelta{Name: name},
			}}})
		}
	case "content_block_delta":
		var delta claude.BlockDelta
		if json.Unmarshal(event.Delta, &delta) != nil {
			return streaming, nil
		}
		switch delta.Type {
		case "text_delta":
			reply.text.WriteString(delta.Text)
			return streaming, reply.send(openai.Delta{Content: delta.Text})
		case "thinking_delta":
			if delta.Thinking == "" {
				return streaming, nil
			}
			reply.reasoning.WriteString(delta.Thinking)
			return streaming, reply.send(openai.Delta{ReasoningContent: delta.Thinking})
		case "input_json_delta":
			callIndex, found := reply.blockCalls[event.Index]
			if !found || delta.PartialJSON == "" {
				return streaming, nil
			}
			reply.calls[callIndex].Function.Arguments += delta.PartialJSON
			return streaming, reply.send(openai.Delta{ToolCalls: []openai.ToolCallDelta{{
				Index: callIndex, Function: openai.FunctionCallDelta{Arguments: delta.PartialJSON},
			}}})
		}
	case "message_delta":
		var delta claude.MessageDelta
		if json.Unmarshal(event.Delta, &delta) == nil && delta.StopReason != "" {
			reply.stopReason = delta.StopReason
		}
		if event.Usage != nil {
			reply.messageOutput = event.Usage.OutputTokens
		}
	case "message_stop":
		reply.usage.OutputTokens += reply.messageOutput
		reply.messageOutput = 0
		if reply.stopReason == "tool_use" && len(reply.calls) > 0 {
			for index := range reply.calls {
				if reply.calls[index].Function.Arguments == "" {
					reply.calls[index].Function.Arguments = "{}"
				}
			}
			return toolStop, nil
		}
	}
	return streaming, nil
}

// checkTools fails closed when Claude Code offers any tool besides the
// relay tools.
func checkTools(tools []string) error {
	for _, tool := range tools {
		if !strings.HasPrefix(tool, claude.ToolPrefix) {
			return failure.New(failure.Upstream, "Claude Code offered the tool %s; the bridge allows relay tools only", tool)
		}
	}
	return nil
}

func (s *segment) send(delta openai.Delta) error {
	if !s.started {
		delta.Role = "assistant"
		s.started = true
	}
	return s.emit(s.chunk([]openai.ChunkChoice{{Index: 0, Delta: delta}}, nil))
}

func (s *segment) finish(reason string) error {
	if !s.started {
		if err := s.send(openai.Delta{}); err != nil {
			return err
		}
	}
	if err := s.emit(s.chunk([]openai.ChunkChoice{{Index: 0, Delta: openai.Delta{}, FinishReason: &reason}}, nil)); err != nil {
		return err
	}
	prompt := s.usage.InputTokens + s.usage.CacheReadInputTokens + s.usage.CacheCreationInputTokens
	usage := &openai.Usage{
		PromptTokens:        prompt,
		CompletionTokens:    s.usage.OutputTokens,
		TotalTokens:         prompt + s.usage.OutputTokens,
		PromptTokensDetails: &openai.PromptTokensDetails{CachedTokens: s.usage.CacheReadInputTokens},
	}
	return s.emit(s.chunk([]openai.ChunkChoice{}, usage))
}

func (s *segment) chunk(choices []openai.ChunkChoice, usage *openai.Usage) openai.Chunk {
	return openai.Chunk{ID: s.id, Object: "chat.completion.chunk", Created: s.created, Model: s.model, Choices: choices, Usage: usage}
}

// failure classifies a failed turn.
func (s *segment) failure(result claude.Event) error {
	message := s.errorText
	if message == "" {
		message = result.Result
	}
	if message == "" {
		message = "Claude Code ended the turn with an error"
	}
	resetAt := int64(0)
	if s.rateLimit != nil {
		resetAt = s.rateLimit.ResetsAt
	}
	status := 0
	if result.APIErrorStatus != nil {
		status = *result.APIErrorStatus
	}
	switch {
	case s.assistantError == "authentication_failed" || status == 401 || status == 403:
		return failure.New(failure.NotSignedIn, "%s", message)
	case s.assistantError == "rate_limit" || s.rateLimit != nil || status == 429:
		return &failure.Error{Code: failure.RateLimit, Message: message, ResetAt: resetAt}
	case s.assistantError == "billing_error" || status == 402:
		return failure.New(failure.Billing, "%s", message)
	case s.assistantError == "invalid_request" || status == 400 || status == 413:
		return failure.New(failure.InvalidRequest, "%s", message)
	case status == 529 || status == 503:
		return failure.New(failure.Overloaded, "%s", message)
	default:
		return failure.New(failure.Upstream, "%s", message)
	}
}

func processEnded(process Process) error {
	message := process.Failure()
	if message == "" {
		message = "Claude Code exited during the reply"
	}
	return failure.New(failure.Upstream, "%s", message)
}

func finishReason(stopReason string) string {
	switch stopReason {
	case "max_tokens":
		return "length"
	case "refusal":
		return "content_filter"
	case "tool_use":
		return "tool_calls"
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
