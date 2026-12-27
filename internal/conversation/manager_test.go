package conversation

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/TheSlopMachine/llm-router-asterisk-bridge/internal/account"
	"github.com/TheSlopMachine/llm-router-asterisk-bridge/internal/failure"
	"github.com/TheSlopMachine/llm-router-asterisk-bridge/internal/harness"
	"github.com/TheSlopMachine/llm-router-asterisk-bridge/internal/limits"
	"github.com/TheSlopMachine/llm-router-asterisk-bridge/internal/openai"
	"github.com/TheSlopMachine/llm-router-asterisk-bridge/internal/relay"
)

type fakeSession struct {
	launch harness.Launch
	events chan harness.Event
	done   chan struct{}
	sent   chan []openai.ContentPart
	once   sync.Once
}

func (f *fakeSession) Send(parts []openai.ContentPart) error {
	f.sent <- parts
	return nil
}
func (f *fakeSession) Events() <-chan harness.Event { return f.events }
func (f *fakeSession) Done() <-chan struct{}        { return f.done }
func (f *fakeSession) Close()                       { f.once.Do(func() { close(f.done) }) }
func (f *fakeSession) Kill()                        { f.Close() }
func (f *fakeSession) Failure() string              { return "" }

// fakeHarness records every launch. Sessions resume when their position is
// in resumable.
type fakeHarness struct {
	signIn    bool
	started   chan *fakeSession
	mutex     sync.Mutex
	sessions  []*fakeSession
	resumable map[string]bool
}

func (f *fakeHarness) Name() string                          { return "fake" }
func (f *fakeHarness) Version() string                       { return "1" }
func (f *fakeHarness) Install(context.Context)               {}
func (f *fakeHarness) InstallState() (harness.State, string) { return harness.Ready, "" }
func (f *fakeHarness) SignIn() bool                          { return f.signIn }
func (f *fakeHarness) Logout(context.Context, string) error  { return nil }
func (f *fakeHarness) ToolName(relayName string) string      { return "fake_" + relayName }
func (f *fakeHarness) PruneSessions(string, time.Duration) (int, error) {
	return 0, nil
}
func (f *fakeHarness) Status(context.Context, string) (harness.AccountStatus, error) {
	return harness.AccountStatus{SignedIn: true}, nil
}
func (f *fakeHarness) Login(context.Context, string) (harness.LoginFlow, error) {
	return nil, errors.New("no sign-in")
}
func (f *fakeHarness) Models(context.Context, string) ([]harness.Model, error) { return nil, nil }

func (f *fakeHarness) Start(_ context.Context, launch harness.Launch) (harness.Session, error) {
	session := &fakeSession{launch: launch, events: make(chan harness.Event, 64), done: make(chan struct{}), sent: make(chan []openai.ContentPart, 4)}
	f.mutex.Lock()
	f.sessions = append(f.sessions, session)
	f.mutex.Unlock()
	f.started <- session
	return session, nil
}

func (f *fakeHarness) ResumeReference(_, _ string, position harness.Position) (string, bool) {
	f.mutex.Lock()
	defer f.mutex.Unlock()
	return position.Session, f.resumable[position.Session]
}

func (f *fakeHarness) count() int {
	f.mutex.Lock()
	defer f.mutex.Unlock()
	return len(f.sessions)
}

func (f *fakeHarness) allowResume(session string) {
	f.mutex.Lock()
	defer f.mutex.Unlock()
	f.resumable[session] = true
}

type testBench struct {
	manager *Manager
	harness *fakeHarness
}

func newBench(t *testing.T, signIn bool, slots ...string) *testBench {
	t.Helper()
	dataDir := t.TempDir()
	accounts := account.Store{Root: filepath.Join(dataDir, "accounts")}
	for _, slot := range slots {
		if _, err := accounts.Home(slot); err != nil {
			t.Fatal(err)
		}
	}
	relayServer := relay.New()
	relayHTTP := httptest.NewServer(relayServer)
	t.Cleanup(relayHTTP.Close)
	fake := &fakeHarness{signIn: signIn, started: make(chan *fakeSession, 8), resumable: map[string]bool{}}
	manager, err := New(Config{
		DataDir:           dataDir,
		Accounts:          accounts,
		Harness:           fake,
		RelayURL:          relayHTTP.URL,
		MaxLivePerAccount: 2,
		IdleTimeout:       time.Minute,
		ToolTimeout:       time.Minute,
		SessionMaxAge:     time.Hour,
		Limits:            limits.New(),
	}, relayServer)
	if err != nil {
		t.Fatal(err)
	}
	return &testBench{manager: manager, harness: fake}
}

type reply struct {
	outcome Outcome
	chunks  []openai.Chunk
	err     error
}

func (b *testBench) complete(request *openai.ChatRequest) chan reply {
	result := make(chan reply, 1)
	go func() {
		var chunks []openai.Chunk
		outcome, err := b.manager.Complete(context.Background(), request, func(chunk openai.Chunk) error {
			chunks = append(chunks, chunk)
			return nil
		})
		result <- reply{outcome: outcome, chunks: chunks, err: err}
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

func textTurn(session *fakeSession, id, position, text string) {
	session.events <- harness.Event{Kind: harness.Started, Session: id}
	session.events <- harness.Event{Kind: harness.Usage, Tokens: harness.Tokens{Input: 5, CachedRead: 100}}
	session.events <- harness.Event{Kind: harness.TextDelta, Text: text}
	session.events <- harness.Event{Kind: harness.Usage, Tokens: harness.Tokens{Output: 3}}
	session.events <- harness.Event{Kind: harness.TurnEnd, StopReason: "stop", Position: position}
}

func user(text string) openai.Message {
	return openai.Message{Role: "user", Content: openai.TextContent(text)}
}

func assistant(text string) openai.Message {
	return openai.Message{Role: "assistant", Content: openai.TextContent(text)}
}

func content(chunks []openai.Chunk) (string, string, *openai.Usage) {
	text, finish := "", ""
	var usage *openai.Usage
	for _, chunk := range chunks {
		if chunk.Usage != nil {
			usage = chunk.Usage
		}
		for _, choice := range chunk.Choices {
			text += choice.Delta.Content
			if choice.FinishReason != nil {
				finish = *choice.FinishReason
			}
		}
	}
	return text, finish, usage
}

func TestContinuationReusesTheLiveSession(t *testing.T) {
	bench := newBench(t, true, "main")
	first := bench.complete(&openai.ChatRequest{Model: "opus", Accounts: []string{"main"}, Messages: []openai.Message{user("hi")}})
	session := wait(t, bench.harness.started)
	if session.launch.Resume != "" {
		t.Fatalf("first launch resumed: %+v", session.launch)
	}
	sent := wait(t, session.sent)
	if len(sent) != 1 || sent[0].Text != "hi" {
		t.Fatalf("first turn content: %v", sent)
	}
	textTurn(session, "session-1", "uuid-1", "Hello!")
	answer := wait(t, first)
	if answer.err != nil {
		t.Fatal(answer.err)
	}
	text, finish, usage := content(answer.chunks)
	if text != "Hello!" || finish != "stop" || usage == nil || usage.PromptTokens != 105 || usage.CompletionTokens != 3 {
		t.Fatalf("reply %q finish %q usage %+v", text, finish, usage)
	}

	second := bench.complete(&openai.ChatRequest{Model: "opus", Accounts: []string{"main"}, Messages: []openai.Message{user("hi"), assistant(" Hello! "), user("more")}})
	sent = wait(t, session.sent)
	if len(sent) != 1 || sent[0].Text != "more" {
		t.Fatalf("second turn sent %v, want only the new message", sent)
	}
	textTurn(session, "session-1", "uuid-2", "Sure.")
	if answer := wait(t, second); answer.err != nil {
		t.Fatal(answer.err)
	}
	if bench.harness.count() != 1 {
		t.Fatalf("started %d sessions, want 1", bench.harness.count())
	}
}

func TestSnapshotResumesAfterTheSessionIsGone(t *testing.T) {
	bench := newBench(t, true, "main")
	first := bench.complete(&openai.ChatRequest{Model: "opus", Accounts: []string{"main"}, Messages: []openai.Message{user("hi")}})
	session := wait(t, bench.harness.started)
	wait(t, session.sent)
	textTurn(session, "session-1", "uuid-1", "Hello!")
	if answer := wait(t, first); answer.err != nil {
		t.Fatal(answer.err)
	}
	bench.harness.allowResume("session-1")
	bench.manager.expire(time.Now().Add(time.Hour))

	second := bench.complete(&openai.ChatRequest{Model: "opus", Accounts: []string{"main"}, Messages: []openai.Message{user("hi"), assistant("Hello!"), user("again")}})
	resumed := wait(t, bench.harness.started)
	if resumed.launch.Resume != "session-1" || resumed.launch.ResumeAt != "uuid-1" {
		t.Fatalf("resume launch: %+v", resumed.launch)
	}
	if sent := wait(t, resumed.sent); len(sent) != 1 || sent[0].Text != "again" {
		t.Fatalf("resumed turn sent %v", sent)
	}
	textTurn(resumed, "session-2", "uuid-3", "Again.")
	if answer := wait(t, second); answer.err != nil {
		t.Fatal(answer.err)
	}
}

func TestUnresumableSnapshotStartsFreshWithHistory(t *testing.T) {
	bench := newBench(t, true, "main")
	first := bench.complete(&openai.ChatRequest{Model: "opus", Accounts: []string{"main"}, Messages: []openai.Message{user("hi")}})
	session := wait(t, bench.harness.started)
	wait(t, session.sent)
	textTurn(session, "session-1", "uuid-1", "Hello!")
	if answer := wait(t, first); answer.err != nil {
		t.Fatal(answer.err)
	}
	bench.manager.expire(time.Now().Add(time.Hour))
	second := bench.complete(&openai.ChatRequest{Model: "opus", Accounts: []string{"main"}, Messages: []openai.Message{user("hi"), assistant("Hello!"), user("again")}})
	fresh := wait(t, bench.harness.started)
	sent := wait(t, fresh.sent)
	if fresh.launch.Resume != "" || len(sent) != 2 || sent[1].Text != "again" {
		t.Fatalf("fresh launch %+v sent %v", fresh.launch, sent)
	}
	textTurn(fresh, "session-2", "uuid-2", "Again.")
	if answer := wait(t, second); answer.err != nil {
		t.Fatal(answer.err)
	}
}

func TestToolCallWaitsForTheClientResult(t *testing.T) {
	bench := newBench(t, true, "main")
	tools := []openai.Tool{{Type: "function", Function: &openai.FunctionSpec{Name: "weather", Parameters: json.RawMessage(`{"type":"object","properties":{"city":{"type":"string"}}}`)}}}
	first := bench.complete(&openai.ChatRequest{Model: "opus", Accounts: []string{"main"}, Tools: tools, Messages: []openai.Message{user("weather in Oslo?")}})
	session := wait(t, bench.harness.started)
	wait(t, session.sent)
	session.events <- harness.Event{Kind: harness.Started, Session: "session-1"}
	session.events <- harness.Event{Kind: harness.ToolStart, Call: harness.ToolCall{ID: "call_1", Tool: "weather"}}
	session.events <- harness.Event{Kind: harness.ToolArguments, Call: harness.ToolCall{ID: "call_1", Arguments: `{"city":"Oslo"}`}}
	session.events <- harness.Event{Kind: harness.ToolsIssued}
	answer := wait(t, first)
	if answer.err != nil {
		t.Fatal(answer.err)
	}
	if _, finish, _ := content(answer.chunks); finish != "tool_calls" {
		t.Fatalf("finish %q, want tool_calls", finish)
	}

	// The harness calls the relay tool and waits.
	toolResult := make(chan string, 1)
	go func() {
		client := connectRelay(t, session.launch.Relay)
		if client == nil {
			toolResult <- "error: no relay connection"
			return
		}
		result, err := client.CallTool(context.Background(), &mcp.CallToolParams{Name: "weather", Arguments: map[string]any{"city": "Oslo"}})
		if err != nil {
			toolResult <- "error: " + err.Error()
			return
		}
		toolResult <- result.Content[0].(*mcp.TextContent).Text
	}()

	second := bench.complete(&openai.ChatRequest{Model: "opus", Accounts: []string{"main"}, Tools: tools, Messages: []openai.Message{
		user("weather in Oslo?"),
		{Role: "assistant", ToolCalls: []openai.ToolCall{{ID: "call_1", Type: "function", Function: openai.FunctionCall{Name: "weather", Arguments: `{"city": "Oslo"}`}}}},
		{Role: "tool", ToolCallID: "call_1", Content: openai.TextContent("sunny")},
	}})
	if got := wait(t, toolResult); got != "sunny" {
		t.Fatalf("relay call answered %q, want sunny", got)
	}
	textTurn(session, "session-1", "uuid-2", "It is sunny.")
	answer = wait(t, second)
	if answer.err != nil {
		t.Fatal(answer.err)
	}
	if text, _, _ := content(answer.chunks); text != "It is sunny." {
		t.Fatalf("reply %q", text)
	}
	if bench.harness.count() != 1 {
		t.Fatalf("started %d sessions, want 1", bench.harness.count())
	}
}

func TestUnknownToolFailsClosed(t *testing.T) {
	bench := newBench(t, true, "main")
	first := bench.complete(&openai.ChatRequest{Model: "opus", Accounts: []string{"main"}, Messages: []openai.Message{user("hi")}})
	session := wait(t, bench.harness.started)
	wait(t, session.sent)
	session.events <- harness.Event{Kind: harness.ToolStart, Call: harness.ToolCall{ID: "call_1", Tool: "shell"}}
	answer := wait(t, first)
	var known *failure.Error
	if !errors.As(answer.err, &known) || known.Code != failure.Upstream {
		t.Fatalf("error %v, want an upstream failure", answer.err)
	}
	select {
	case <-session.done:
	case <-time.After(5 * time.Second):
		t.Fatal("the session that called an unknown tool kept running")
	}
}

func TestRateLimitMovesToTheNextAccount(t *testing.T) {
	bench := newBench(t, true, "first", "second")
	request := &openai.ChatRequest{Model: "opus", Accounts: []string{"first", "second"}, Messages: []openai.Message{user("hi")}}
	answer := bench.complete(request)
	limited := wait(t, bench.harness.started)
	wait(t, limited.sent)
	limited.events <- harness.Event{Kind: harness.Limits, Windows: []harness.Window{{Name: "five_hour", Status: "allowed_warning", ResetsAt: 1900000000}}}
	limited.events <- harness.Fail(&failure.Error{Code: failure.RateLimit, Message: "limit reached", ResetAt: 1900000000, Window: "five_hour"})
	serving := wait(t, bench.harness.started)
	wait(t, serving.sent)
	if serving.launch.Home == limited.launch.Home {
		t.Fatal("the rate limited account served again")
	}
	textTurn(serving, "session-2", "uuid-1", "Hello!")
	result := wait(t, answer)
	if result.err != nil {
		t.Fatal(result.err)
	}
	if result.outcome.Account != "second" || len(result.outcome.Failures) != 1 {
		t.Fatalf("outcome %+v", result.outcome)
	}
	if failed := result.outcome.Failures[0]; failed.Code != failure.RateLimit || failed.Account != "first" || failed.ResetAt != 1900000000 {
		t.Fatalf("failure %+v", failed)
	}
	windows := bench.manager.config.Limits.Get("first")
	if len(windows) != 1 || windows[0].Name != "five_hour" || windows[0].Status != "rejected" || windows[0].ResetsAt != 1900000000 {
		t.Fatalf("windows %+v", windows)
	}
}

func TestLastAccountFailureIsReturned(t *testing.T) {
	bench := newBench(t, true, "main")
	answer := bench.complete(&openai.ChatRequest{Model: "opus", Accounts: []string{"main"}, Messages: []openai.Message{user("hi")}})
	session := wait(t, bench.harness.started)
	wait(t, session.sent)
	session.events <- harness.Fail(&failure.Error{Code: failure.RateLimit, Message: "limit reached"})
	result := wait(t, answer)
	var known *failure.Error
	if !errors.As(result.err, &known) || known.Code != failure.RateLimit || known.Account != "main" {
		t.Fatalf("error %+v", result.err)
	}
}

func TestHarnessWithoutSignInCreatesTheAccount(t *testing.T) {
	bench := newBench(t, false)
	answer := bench.complete(&openai.ChatRequest{Model: "free", Accounts: []string{"free"}, Messages: []openai.Message{user("hi")}})
	session := wait(t, bench.harness.started)
	wait(t, session.sent)
	textTurn(session, "session-1", "message-1", "Hello!")
	if result := wait(t, answer); result.err != nil || result.outcome.Account != "free" {
		t.Fatalf("outcome %+v error %v", result.outcome, result.err)
	}
}

func TestFullAccountEvictsOldestAwaitingToolsWhenNoneIdle(t *testing.T) {
	bench := newBench(t, true, "main")
	tools := []openai.Tool{{Type: "function", Function: &openai.FunctionSpec{Name: "weather", Parameters: json.RawMessage(`{"type":"object"}`)}}}
	for _, prompt := range []string{"first", "second"} {
		turn := bench.complete(&openai.ChatRequest{Model: "opus", Accounts: []string{"main"}, Tools: tools, Messages: []openai.Message{user(prompt)}})
		session := wait(t, bench.harness.started)
		wait(t, session.sent)
		session.events <- harness.Event{Kind: harness.Started, Session: "s-" + prompt}
		session.events <- harness.Event{Kind: harness.ToolStart, Call: harness.ToolCall{ID: "call_" + prompt, Tool: "weather", Arguments: "{}"}}
		session.events <- harness.Event{Kind: harness.ToolsIssued}
		if result := wait(t, turn); result.err != nil {
			t.Fatalf("%s: %v", prompt, result.err)
		}
	}
	third := bench.complete(&openai.ChatRequest{Model: "opus", Accounts: []string{"main"}, Messages: []openai.Message{user("third")}})
	session := wait(t, bench.harness.started)
	wait(t, session.sent)
	textTurn(session, "s-third", "msg-3", "ok")
	if result := wait(t, third); result.err != nil {
		t.Fatalf("third turn failed instead of evicting awaitingTools: %v", result.err)
	}
}

func connectRelay(t *testing.T, endpoint harness.Relay) *mcp.ClientSession {
	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil)
	transport := &mcp.StreamableClientTransport{
		Endpoint:             endpoint.URL,
		HTTPClient:           &http.Client{Transport: headerTransport{headers: map[string]string{"Authorization": "Bearer " + endpoint.Secret}}},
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
