package conversation

import (
	"context"
	"strings"
	"time"

	"github.com/TheSlopMachine/llm-router-asterisk-bridge/internal/failure"
	"github.com/TheSlopMachine/llm-router-asterisk-bridge/internal/harness"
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
	calls     []openai.ToolCall
	callIndex map[string]int
	// relayNames maps a tool call id to its relay tool name.
	relayNames map[string]string
	tokens     harness.Tokens
}

// readSegment streams one reply and records where the conversation stopped.
func (m *Manager) readSegment(ctx context.Context, selected *conversation, current *plan, emit Emit) error {
	reply := &segment{
		id:         "chatcmpl-" + randomHex(12),
		created:    time.Now().Unix(),
		model:      current.request.Model,
		emit:       emit,
		callIndex:  map[string]int{},
		relayNames: map[string]string{},
	}
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case event, open := <-selected.session.Events():
			if !open {
				return sessionEnded(selected.session)
			}
			switch event.Kind {
			case harness.Started:
				selected.sessionID = event.Session
			case harness.TextDelta:
				if event.Text == "" {
					continue
				}
				reply.text.WriteString(event.Text)
				if err := reply.send(openai.Delta{Content: event.Text}); err != nil {
					return err
				}
			case harness.ReasoningDelta:
				if event.Text == "" {
					continue
				}
				if err := reply.send(openai.Delta{ReasoningContent: event.Text}); err != nil {
					return err
				}
			case harness.ToolStart:
				if err := reply.startCall(selected, event.Call); err != nil {
					return err
				}
			case harness.ToolArguments:
				if err := reply.addArguments(event.Call); err != nil {
					return err
				}
			case harness.ToolsIssued:
				if len(reply.calls) == 0 {
					continue
				}
				for index := range reply.calls {
					if reply.calls[index].Function.Arguments == "" {
						reply.calls[index].Function.Arguments = "{}"
					}
				}
				if err := reply.finish("tool_calls"); err != nil {
					return err
				}
				return m.finishTools(selected, current, reply.text.String(), reply.calls, reply.relayNames)
			case harness.Usage:
				reply.tokens = reply.tokens.Add(event.Tokens)
			case harness.Limits:
				m.config.Limits.Record(selected.account, event.Windows)
			case harness.TurnEnd:
				selected.lastMessage = event.Position
				reason := event.StopReason
				if reason == "" {
					reason = "stop"
				}
				if err := reply.finish(reason); err != nil {
					return err
				}
				return m.finishTurn(selected, current, reply.text.String())
			case harness.TurnFailed:
				if event.Failure == nil {
					return failure.New(failure.Upstream, "the harness failed without a reason")
				}
				return event.Failure
			}
		}
	}
}

func (s *segment) startCall(selected *conversation, call harness.ToolCall) error {
	name, known := selected.relay.ClientName(call.Tool)
	if !known {
		return failure.New(failure.Upstream, "the model called %s, which is not a client tool", call.Tool)
	}
	if _, seen := s.callIndex[call.ID]; seen || call.ID == "" {
		return failure.New(failure.Upstream, "the harness reported the tool call id %q twice or empty", call.ID)
	}
	index := len(s.calls)
	s.callIndex[call.ID] = index
	s.relayNames[call.ID] = call.Tool
	s.calls = append(s.calls, openai.ToolCall{ID: call.ID, Type: "function", Function: openai.FunctionCall{Name: name, Arguments: call.Arguments}})
	return s.send(openai.Delta{ToolCalls: []openai.ToolCallDelta{{
		Index: index, ID: call.ID, Type: "function",
		Function: openai.FunctionCallDelta{Name: name, Arguments: call.Arguments},
	}}})
}

func (s *segment) addArguments(call harness.ToolCall) error {
	index, found := s.callIndex[call.ID]
	if !found || call.Arguments == "" {
		return nil
	}
	s.calls[index].Function.Arguments += call.Arguments
	return s.send(openai.Delta{ToolCalls: []openai.ToolCallDelta{{
		Index: index, Function: openai.FunctionCallDelta{Arguments: call.Arguments},
	}}})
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
	prompt := s.tokens.Input + s.tokens.CachedRead + s.tokens.CacheWrite
	usage := &openai.Usage{
		PromptTokens:        prompt,
		CompletionTokens:    s.tokens.Output,
		TotalTokens:         prompt + s.tokens.Output,
		PromptTokensDetails: &openai.PromptTokensDetails{CachedTokens: s.tokens.CachedRead},
	}
	return s.emit(s.chunk([]openai.ChunkChoice{}, usage))
}

func (s *segment) chunk(choices []openai.ChunkChoice, usage *openai.Usage) openai.Chunk {
	return openai.Chunk{ID: s.id, Object: "chat.completion.chunk", Created: s.created, Model: s.model, Choices: choices, Usage: usage}
}

func sessionEnded(session harness.Session) error {
	message := session.Failure()
	if message == "" {
		message = "the harness exited during the reply"
	}
	return failure.New(failure.Upstream, "%s", message)
}
