package claudecode

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/TheSlopMachine/llm-router-asterisk-bridge/internal/failure"
	"github.com/TheSlopMachine/llm-router-asterisk-bridge/internal/harness"
)

type fakeRunner struct {
	events chan Event
	done   chan struct{}
}

func (f *fakeRunner) Send([]map[string]any) error { return nil }
func (f *fakeRunner) Events() <-chan Event        { return f.events }
func (f *fakeRunner) Done() <-chan struct{}       { return f.done }
func (f *fakeRunner) Close()                      {}
func (f *fakeRunner) Kill()                       {}
func (f *fakeRunner) Failure() string             { return "" }

func stream(raw string) Event {
	return Event{Type: "stream_event", Event: json.RawMessage(raw)}
}

// translated feeds the events to a session and returns what it emitted.
func translated(t *testing.T, events ...Event) []harness.Event {
	t.Helper()
	runner := &fakeRunner{events: make(chan Event, len(events)), done: make(chan struct{})}
	for _, event := range events {
		runner.events <- event
	}
	close(runner.events)
	current := newSession(runner)
	var result []harness.Event
	timeout := time.After(5 * time.Second)
	for {
		select {
		case event, open := <-current.Events():
			if !open {
				return result
			}
			result = append(result, event)
		case <-timeout:
			t.Fatal("timed out")
		}
	}
}

func kinds(events []harness.Event) []harness.EventKind {
	var result []harness.EventKind
	for _, event := range events {
		result = append(result, event.Kind)
	}
	return result
}

func TestToolUseStopsForTheClient(t *testing.T) {
	events := translated(t,
		Event{Type: "system", Subtype: "init", SessionID: "session-1", Tools: []string{"mcp__router__weather"}},
		stream(`{"type":"message_start","message":{"usage":{"input_tokens":5,"cache_read_input_tokens":7}}}`),
		stream(`{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_1","name":"mcp__router__weather"}}`),
		stream(`{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"city\":\"Oslo\"}"}}`),
		stream(`{"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":7}}`),
		stream(`{"type":"message_stop"}`),
	)
	want := []harness.EventKind{harness.Started, harness.Usage, harness.ToolStart, harness.ToolArguments, harness.Usage, harness.ToolsIssued}
	got := kinds(events)
	if len(got) != len(want) {
		t.Fatalf("kinds %v, want %v", got, want)
	}
	for index := range want {
		if got[index] != want[index] {
			t.Fatalf("kinds %v, want %v", got, want)
		}
	}
	if events[2].Call.Tool != "weather" || events[3].Call.Arguments != `{"city":"Oslo"}` || events[4].Tokens.Output != 7 {
		t.Fatalf("events %+v", events)
	}
}

func TestBuiltInToolFailsClosed(t *testing.T) {
	events := translated(t, Event{Type: "system", Subtype: "init", SessionID: "session-1", Tools: []string{"Bash"}})
	if len(events) != 1 || events[0].Kind != harness.TurnFailed || events[0].Failure.Code != failure.Upstream {
		t.Fatalf("events %+v", events)
	}
}

func TestRateLimitCarriesTheReset(t *testing.T) {
	events := translated(t,
		Event{Type: "rate_limit_event", RateLimitInfo: &RateLimitInfo{Status: "rejected", ResetsAt: 1900000000, RateLimitType: "five_hour"}},
		Event{Type: "assistant", Error: "rate_limit", IsAPIErrorMessage: true, Message: json.RawMessage(`{"content":[{"type":"text","text":"limit reached"}]}`)},
		Event{Type: "result", IsError: true},
	)
	if first := events[0]; first.Kind != harness.Limits || len(first.Windows) != 1 || first.Windows[0].Name != "five_hour" || first.Windows[0].Status != "rejected" {
		t.Fatalf("events %+v", events)
	}
	last := events[len(events)-1]
	if last.Kind != harness.TurnFailed || last.Failure.Code != failure.RateLimit || last.Failure.ResetAt != 1900000000 || last.Failure.Window != "five_hour" || last.Failure.Message != "limit reached" {
		t.Fatalf("events %+v", events)
	}
}

func TestAllowedLimitIsReported(t *testing.T) {
	utilization := 0.8
	events := translated(t, Event{Type: "rate_limit_event", RateLimitInfo: &RateLimitInfo{Status: "allowed_warning", ResetsAt: 1900000000, Utilization: &utilization}})
	if len(events) != 1 || events[0].Kind != harness.Limits || events[0].Windows[0].Name != "subscription" || *events[0].Windows[0].Utilization != 0.8 {
		t.Fatalf("events %+v", events)
	}
}

func TestTurnEndNamesTheLastMessage(t *testing.T) {
	events := translated(t,
		stream(`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Hi"}}`),
		stream(`{"type":"message_delta","delta":{"stop_reason":"max_tokens"}}`),
		Event{Type: "assistant", UUID: "uuid-1"},
		Event{Type: "result", Subtype: "success", Usage: &Usage{InputTokens: 3}},
	)
	last := events[len(events)-1]
	if last.Kind != harness.TurnEnd || last.Position != "uuid-1" || last.StopReason != "length" {
		t.Fatalf("events %+v", events)
	}
}
