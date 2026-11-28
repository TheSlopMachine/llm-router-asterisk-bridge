package conversation

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/TheSlopMachine/llm-router-asterisk-bridge/internal/account"
	"github.com/TheSlopMachine/llm-router-asterisk-bridge/internal/claude"
	"github.com/TheSlopMachine/llm-router-asterisk-bridge/internal/failure"
	"github.com/TheSlopMachine/llm-router-asterisk-bridge/internal/openai"
	"github.com/TheSlopMachine/llm-router-asterisk-bridge/internal/relay"
)

type fakeProcess struct {
	options claude.Options
	events  chan claude.Event
	done    chan struct{}
	sent    chan []map[string]any
	once    sync.Once
}

func (f *fakeProcess) Send(content []map[string]any) error {
	f.sent <- content
	return nil
}
func (f *fakeProcess) Events() <-chan claude.Event { return f.events }
func (f *fakeProcess) Done() <-chan struct{}       { return f.done }
func (f *fakeProcess) Close()                      { f.once.Do(func() { close(f.done) }) }
func (f *fakeProcess) Kill()                       { f.Close() }
func (f *fakeProcess) Failure() string             { return "" }

type harness struct {
	t         *testing.T
	manager   *Manager
	relay     *httptest.Server
	mutex     sync.Mutex
	processes []*fakeProcess
	started   chan *fakeProcess
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	dataDir := t.TempDir()
	accounts := account.Store{Root: filepath.Join(dataDir, "accounts")}
	if _, err := accounts.ConfigDir("main"); err != nil {
		t.Fatal(err)
	}
	relayServer := relay.New()
	h := &harness{t: t, relay: httptest.NewServer(relayServer), started: make(chan *fakeProcess, 8)}
	t.Cleanup(h.relay.Close)
	manager, err := New(Config{
		DataDir:           dataDir,
		Accounts:          accounts,
		Binary:            func() (string, error) { return "claude", nil },
		RelayURL:          h.relay.URL,
		MaxLivePerAccount: 2,
		IdleTimeout:       time.Minute,
		ToolTimeout:       time.Minute,
		SessionMaxAge:     time.Hour,
		Start: func(_ context.Context, options claude.Options) (Process, error) {
			process := &fakeProcess{options: options, events: make(chan claude.Event, 64), done: make(chan struct{}), sent: make(chan []map[string]any, 4)}
			h.mutex.Lock()
			h.processes = append(h.processes, process)
			h.mutex.Unlock()
			h.started <- process
			return process, nil
		},
	}, relayServer)
	if err != nil {
		t.Fatal(err)
	}
	h.manager = manager
	return h
}

type reply struct {
	account string
	chunks  []openai.Chunk
	err     error
}

func (h *harness) complete(request *openai.ChatRequest) chan reply {
	result := make(chan reply, 1)
	go func() {
		var chunks []openai.Chunk
		used, err := h.manager.Complete(context.Background(), request, func(chunk openai.Chunk) error {
			chunks = append(chunks, chunk)
			return nil
		})
		result <- reply{account: used, chunks: chunks, err: err}
	}()
	return result
}

func wait[T any](t *testing.T, channel <-chan T) T {
	t.Helper()
	select {
	case value := <-channel:
		return value
	case <-time.After(5 * time.Second):
		t.Fatal("timed out")
	}
	var zero T
	return zero
}

func stream(raw string) claude.Event {
	return claude.Event{Type: "stream_event", Event: json.RawMessage(raw)}
}

func textTurn(process *fakeProcess, session, uuid, text string) {
	process.events <- claude.Event{Type: "system", Subtype: "init", SessionID: session, Tools: []string{}}
	process.events <- stream(`{"type":"message_start","message":{"usage":{"input_tokens":5,"cache_read_input_tokens":100}}}`)
	process.events <- stream(`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`)
	encoded, _ := json.Marshal(text)
	process.events <- stream(`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":` + string(encoded) + `}}`)
	process.events <- stream(`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":3}}`)
	process.events <- stream(`{"type":"message_stop"}`)
	process.events <- claude.Event{Type: "assistant", UUID: uuid}
	process.events <- claude.Event{Type: "result", Subtype: "success"}
}

func user(text string) openai.Message {
	return openai.Message{Role: "user", Content: openai.TextContent(text)}
}

func assistant(text string) openai.Message {
	return openai.Message{Role: "assistant", Content: openai.TextContent(text)}
}

func content(chunks []openai.Chunk) (string, string) {
	text, finish := "", ""
	for _, chunk := range chunks {
		for _, choice := range chunk.Choices {
			text += choice.Delta.Content
			if choice.FinishReason != nil {
				finish = *choice.FinishReason
			}
		}
	}
	return text, finish
}

func TestContinuationReusesTheLiveProcess(t *testing.T) {
	h := newHarness(t)
	first := h.complete(&openai.ChatRequest{Model: "opus", Accounts: []string{"main"}, Messages: []openai.Message{user("hi")}})
	process := wait(t, h.started)
	if process.options.SessionID == "" || process.options.Resume != "" {
		t.Fatalf("first launch options: %+v", process.options)
	}
	sent := wait(t, process.sent)
	if len(sent) != 1 || sent[0]["text"] != "hi" {
		t.Fatalf("first turn content: %v", sent)
	}
	textTurn(process, "session-1", "uuid-1", "Hello!")
	answer := wait(t, first)
	if answer.err != nil {
		t.Fatal(answer.err)
	}
	if text, finish := content(answer.chunks); text != "Hello!" || finish != "stop" {
		t.Fatalf("reply %q finish %q", text, finish)
	}

	second := h.complete(&openai.ChatRequest{Model: "opus", Accounts: []string{"main"}, Messages: []openai.Message{user("hi"), assistant(" Hello! "), user("more")}})
	sent = wait(t, process.sent)
	if len(sent) != 1 || sent[0]["text"] != "more" {
		t.Fatalf("second turn sent %v, want only the new message", sent)
	}
	textTurn(process, "session-1", "uuid-2", "Sure.")
	if answer := wait(t, second); answer.err != nil {
		t.Fatal(answer.err)
	}
	if len(h.processes) != 1 {
		t.Fatalf("started %d processes, want 1", len(h.processes))
	}
}

func TestSnapshotResumesAfterTheProcessIsGone(t *testing.T) {
	h := newHarness(t)
	first := h.complete(&openai.ChatRequest{Model: "opus", Accounts: []string{"main"}, Messages: []openai.Message{user("hi")}})
	process := wait(t, h.started)
	wait(t, process.sent)
	textTurn(process, "session-1", "uuid-1", "Hello!")
	if answer := wait(t, first); answer.err != nil {
		t.Fatal(answer.err)
	}
	transcriptDir := filepath.Join(h.manager.config.Accounts.Root, "main", "projects", "work")
	if err := os.MkdirAll(transcriptDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(transcriptDir, "session-1.jsonl"), []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	h.manager.expire(time.Now().Add(time.Hour))

	second := h.complete(&openai.ChatRequest{Model: "opus", Accounts: []string{"main"}, Messages: []openai.Message{user("hi"), assistant("Hello!"), user("again")}})
	resumed := wait(t, h.started)
	if resumed.options.Resume != "session-1" || resumed.options.ResumeAt != "uuid-1" {
		t.Fatalf("resume options: %+v", resumed.options)
	}
	if sent := wait(t, resumed.sent); len(sent) != 1 || sent[0]["text"] != "again" {
		t.Fatalf("resumed turn sent %v", sent)
	}
	textTurn(resumed, "session-2", "uuid-3", "Again.")
	if answer := wait(t, second); answer.err != nil {
		t.Fatal(answer.err)
	}
}

func TestToolCallWaitsForTheClientResult(t *testing.T) {
	h := newHarness(t)
	tools := []openai.Tool{{Type: "function", Function: &openai.FunctionSpec{Name: "weather", Parameters: json.RawMessage(`{"type":"object","properties":{"city":{"type":"string"}}}`)}}}
	first := h.complete(&openai.ChatRequest{Model: "opus", Accounts: []string{"main"}, Tools: tools, Messages: []openai.Message{user("weather in Oslo?")}})
	process := wait(t, h.started)
	wait(t, process.sent)
	process.events <- claude.Event{Type: "system", Subtype: "init", SessionID: "session-1", Tools: []string{"mcp__router__weather"}}
	process.events <- stream(`{"type":"message_start","message":{"usage":{"input_tokens":5}}}`)
	process.events <- stream(`{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_1","name":"mcp__router__weather"}}`)
	process.events <- stream(`{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"city\":\"Oslo\"}"}}`)
	process.events <- stream(`{"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":7}}`)
	process.events <- stream(`{"type":"message_stop"}`)
	answer := wait(t, first)
	if answer.err != nil {
		t.Fatal(answer.err)
	}
	if _, finish := content(answer.chunks); finish != "tool_calls" {
		t.Fatalf("finish %q, want tool_calls", finish)
	}

	// Claude Code calls the relay tool and waits.
	toolResult := make(chan string, 1)
	go func() {
		session := connectRelay(t, process.options.MCPConfig)
		result, err := session.CallTool(context.Background(), &mcp.CallToolParams{Name: "weather", Arguments: map[string]any{"city": "Oslo"}})
		if err != nil {
			toolResult <- "error: " + err.Error()
			return
		}
		toolResult <- result.Content[0].(*mcp.TextContent).Text
	}()

	second := h.complete(&openai.ChatRequest{Model: "opus", Accounts: []string{"main"}, Tools: tools, Messages: []openai.Message{
		user("weather in Oslo?"),
		{Role: "assistant", ToolCalls: []openai.ToolCall{{ID: "toolu_1", Type: "function", Function: openai.FunctionCall{Name: "weather", Arguments: `{"city": "Oslo"}`}}}},
		{Role: "tool", ToolCallID: "toolu_1", Content: openai.TextContent("sunny")},
	}})
	if got := wait(t, toolResult); got != "sunny" {
		t.Fatalf("relay call answered %q, want sunny", got)
	}
	textTurn(process, "session-1", "uuid-2", "It is sunny.")
	answer = wait(t, second)
	if answer.err != nil {
		t.Fatal(answer.err)
	}
	if text, _ := content(answer.chunks); text != "It is sunny." {
		t.Fatalf("reply %q", text)
	}
	if len(h.processes) != 1 {
		t.Fatalf("started %d processes, want 1", len(h.processes))
	}
}

func TestBuiltInToolFailsClosed(t *testing.T) {
	h := newHarness(t)
	first := h.complete(&openai.ChatRequest{Model: "opus", Accounts: []string{"main"}, Messages: []openai.Message{user("hi")}})
	process := wait(t, h.started)
	wait(t, process.sent)
	process.events <- claude.Event{Type: "system", Subtype: "init", SessionID: "session-1", Tools: []string{"Bash"}}
	answer := wait(t, first)
	var known *failure.Error
	if !errors.As(answer.err, &known) || known.Code != failure.Upstream {
		t.Fatalf("error %v, want an upstream failure", answer.err)
	}
	select {
	case <-process.done:
	case <-time.After(5 * time.Second):
		t.Fatal("the process with a built-in tool kept running")
	}
}

func TestRateLimitNamesTheAccount(t *testing.T) {
	h := newHarness(t)
	first := h.complete(&openai.ChatRequest{Model: "opus", Accounts: []string{"main"}, Messages: []openai.Message{user("hi")}})
	process := wait(t, h.started)
	wait(t, process.sent)
	process.events <- claude.Event{Type: "rate_limit_event", RateLimitInfo: &claude.RateLimitInfo{Status: "rejected", ResetsAt: 1900000000}}
	process.events <- claude.Event{Type: "assistant", Error: "rate_limit", IsAPIErrorMessage: true, Message: json.RawMessage(`{"content":[{"type":"text","text":"limit reached"}]}`)}
	process.events <- claude.Event{Type: "result", IsError: true}
	answer := wait(t, first)
	var known *failure.Error
	if !errors.As(answer.err, &known) || known.Code != failure.RateLimit || known.Account != "main" || known.ResetAt != 1900000000 {
		t.Fatalf("error %+v", answer.err)
	}
}

func connectRelay(t *testing.T, config string) *mcp.ClientSession {
	var parsed struct {
		MCPServers map[string]struct {
			URL     string            `json:"url"`
			Headers map[string]string `json:"headers"`
		} `json:"mcpServers"`
	}
	if err := json.Unmarshal([]byte(config), &parsed); err != nil {
		t.Error(err)
		return nil
	}
	server := parsed.MCPServers[claude.RelayServer]
	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil)
	transport := &mcp.StreamableClientTransport{
		Endpoint:             server.URL,
		HTTPClient:           &http.Client{Transport: headerTransport{headers: server.Headers}},
		DisableStandaloneSSE: true,
	}
	session, err := client.Connect(context.Background(), transport, nil)
	if err != nil {
		t.Error(err)
		return nil
	}
	t.Cleanup(func() { _ = session.Close() })
	return session
}

type headerTransport struct {
	headers map[string]string
}

func (h headerTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	request = request.Clone(request.Context())
	for name, value := range h.headers {
		request.Header.Set(name, value)
	}
	return http.DefaultTransport.RoundTrip(request)
}
