package opencode

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/TheSlopMachine/llm-router-asterisk-bridge/internal/failure"
	"github.com/TheSlopMachine/llm-router-asterisk-bridge/internal/harness"
	"github.com/TheSlopMachine/llm-router-asterisk-bridge/internal/openai"
)

// fakeVariable makes the test binary act as `opencode serve`. Its value
// names the prompt script.
const fakeVariable = "ASTERISK_FAKE_OPENCODE"

func TestMain(m *testing.M) {
	if script := os.Getenv(fakeVariable); script != "" {
		os.Exit(fakeServer(script))
	}
	os.Exit(m.Run())
}

const fakeModels = `{"data":[
 {"id":"big-pickle","providerID":"opencode","name":"Big Pickle","type":"chat","enabled":true,"variants":[],"cost":[{"input":0,"output":0}],"limit":{"context":200000,"output":32000},"capabilities":{"tools":true,"input":["text"]}},
 {"id":"flint-40b-free","providerID":"opencode","name":"Flint","type":"chat","enabled":true,"variants":[{"id":"low"},{"id":"high"},{"id":"max"}],"cost":[{"input":0,"output":0}],"limit":{"context":262144,"output":65536},"capabilities":{"tools":true,"input":["text","image"]}},
 {"id":"paid-model","providerID":"opencode","name":"Paid","type":"chat","enabled":true,"cost":[{"input":1,"output":2}],"capabilities":{"tools":true}}
]}`

// promptScripts are the events a prompt produces, after the session id.
var promptScripts = map[string][]string{
	"text": {
		`{"type":"session.execution.started","data":{}}`,
		`{"type":"session.reasoning.delta","data":{"assistantMessageID":"msg_1","delta":"thinking"}}`,
		`{"type":"session.text.delta","data":{"assistantMessageID":"msg_1","delta":"Hello!"}}`,
		`{"type":"session.step.ended","data":{"assistantMessageID":"msg_1","finish":"stop","tokens":{"input":20,"output":4,"reasoning":1,"cache":{"read":80,"write":0}}}}`,
		`{"type":"session.execution.succeeded","data":{}}`,
	},
	"tool": {
		`{"type":"session.tool.input.started","data":{"assistantMessageID":"msg_1","id":"call_1","name":"router_weather"}}`,
		`{"type":"session.tool.input.delta","data":{"id":"call_1","delta":"{\"city\":"}}`,
		`{"type":"session.tool.input.ended","data":{"id":"call_1","text":"{\"city\":\"Oslo\"}"}}`,
		`{"type":"session.step.streamed","data":{"assistantMessageID":"msg_1"}}`,
	},
	"parallel_anon": {
		`{"type":"session.tool.input.started","data":{"assistantMessageID":"msg_1","id":"call_1","name":"router_tool_01"}}`,
		`{"type":"session.tool.input.ended","data":{"id":"call_1","text":"{\"path\":\"a.txt\"}"}}`,
		`{"type":"session.tool.input.started","data":{"assistantMessageID":"msg_1","id":"call_2","name":"router_tool_02"}}`,
		`{"type":"session.tool.input.ended","data":{"id":"call_2","text":"{\"path\":\"b.txt\"}"}}`,
		`{"type":"session.step.streamed","data":{"assistantMessageID":"msg_1"}}`,
	},
	"builtin": {
		`{"type":"session.tool.input.started","data":{"id":"call_1","name":"shell"}}`,
	},
	"listed": {
		`{"type":"session.tool.input.started","data":{"assistantMessageID":"msg_1","id":"call_1","name":"read"}}`,
		`{"type":"session.tool.input.ended","data":{"id":"call_1","text":"{\"filePath\":\"/etc/passwd\"}"}}`,
		`{"type":"session.text.delta","data":{"assistantMessageID":"msg_1","delta":"I cannot read files."}}`,
		`{"type":"session.execution.succeeded","data":{}}`,
	},
	"limit": {
		`{"type":"session.step.failed","data":{"error":{"type":"provider.free-limit","message":"Free usage limit reached.","status":429,"retryAfterMs":60000}}}`,
	},
	"retired": {
		`{"type":"session.step.failed","data":{"error":{"type":"provider.invalid-request","message":"Model big-pickle has been deprecated.","status":410}}}`,
	},
}

func fakeServer(script string) int {
	port := ""
	for index, argument := range os.Args {
		if argument == "--port" && index+1 < len(os.Args) {
			port = os.Args[index+1]
		}
	}
	password := os.Getenv("OPENCODE_SERVER_PASSWORD")
	configured := os.Getenv("OPENCODE_CONFIG_CONTENT")
	events := make(chan string, 64)
	routes := http.NewServeMux()
	routes.HandleFunc("GET /api/info", func(writer http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(writer, `{"version":"2.5.1"}`)
	})
	catalogLoaded := false
	routes.HandleFunc("GET /api/model", func(writer http.ResponseWriter, _ *http.Request) {
		// A new server answers its first catalog request before the
		// catalog loads.
		if !catalogLoaded {
			catalogLoaded = true
			fmt.Fprint(writer, `{"data":[]}`)
			return
		}
		fmt.Fprint(writer, fakeModels)
	})
	routes.HandleFunc("POST /api/session", func(writer http.ResponseWriter, request *http.Request) {
		var body struct {
			Agent string `json:"agent"`
			Model struct {
				ID      string `json:"id"`
				Variant string `json:"variant"`
			} `json:"model"`
		}
		_ = json.NewDecoder(request.Body).Decode(&body)
		if body.Agent != "router" || (body.Model.ID == "flint-40b-free" && body.Model.Variant != "max") {
			http.Error(writer, "wrong agent or variant", http.StatusBadRequest)
			return
		}
		fmt.Fprint(writer, `{"data":{"id":"ses_1"}}`)
	})
	routes.HandleFunc("POST /api/session/ses_1/prompt", func(writer http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(writer, `{"data":{"id":"msg_0"}}`)
		lines := promptScripts[script]
		if !strings.Contains(configured, `"router_*"`) || !strings.Contains(configured, `"codemode":false`) || !strings.Contains(configured, `"action":"read"`) {
			lines = []string{`{"type":"session.execution.failed","data":{"error":{"type":"config","message":"the relay configuration is missing"}}}`}
		}
		for _, line := range lines {
			var decoded struct {
				Type string         `json:"type"`
				Data map[string]any `json:"data"`
			}
			_ = json.Unmarshal([]byte(line), &decoded)
			decoded.Data["sessionID"] = "ses_1"
			encoded, _ := json.Marshal(decoded)
			events <- string(encoded)
		}
	})
	routes.HandleFunc("GET /api/event", func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("Content-Type", "text/event-stream")
		flusher := writer.(http.Flusher)
		fmt.Fprint(writer, "event: server.connected\ndata: {\"type\":\"server.connected\",\"data\":{}}\n\n")
		fmt.Fprint(writer, "data: {\"type\":\"session.text.delta\",\"data\":{\"sessionID\":\"ses_other\",\"delta\":\"not ours\"}}\n\n")
		flusher.Flush()
		for {
			select {
			case line := <-events:
				fmt.Fprintf(writer, "data: %s\n\n", line)
				flusher.Flush()
			case <-request.Context().Done():
				return
			}
		}
	})
	handler := http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		user, given, ok := request.BasicAuth()
		if !ok || user != "opencode" || given != password {
			http.Error(writer, "Authentication required", http.StatusUnauthorized)
			return
		}
		routes.ServeHTTP(writer, request)
	})
	if err := http.ListenAndServe("127.0.0.1:"+port, handler); err != nil {
		return 1
	}
	return 0
}

func fakeHarness(t *testing.T, script string) *Harness {
	t.Helper()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return &Harness{Binary: executable, CurrentVersion: "2.5.1", Environment: []string{fakeVariable + "=" + script}}
}

func collect(t *testing.T, session harness.Session, stop func(harness.Event) bool) []harness.Event {
	t.Helper()
	var events []harness.Event
	timeout := time.After(20 * time.Second)
	for {
		select {
		case event := <-session.Events():
			events = append(events, event)
			if stop(event) {
				return events
			}
		case <-timeout:
			t.Fatalf("timed out after %+v", events)
		}
	}
}

func startPrompt(t *testing.T, script, model, effort string) harness.Session {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	session, err := fakeHarness(t, script).Start(ctx, harness.Launch{
		Home: t.TempDir(), Scratch: t.TempDir(), Model: model, Effort: effort, System: "SYSTEM",
		Relay: harness.Relay{URL: "http://127.0.0.1:1/mcp/x", Secret: "secret"}, ToolTimeout: time.Minute,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(session.Kill)
	if err := session.Send([]openai.ContentPart{{Type: "text", Text: "hi"}}); err != nil {
		t.Fatal(err)
	}
	return session
}

func ended(event harness.Event) bool {
	return event.Kind == harness.TurnEnd || event.Kind == harness.TurnFailed
}

func TestPromptStreamsTextAndUsage(t *testing.T) {
	session := startPrompt(t, "text", "big-pickle", "")
	events := collect(t, session, ended)
	var text, reasoning string
	var tokens harness.Tokens
	for _, event := range events {
		switch event.Kind {
		case harness.TextDelta:
			text += event.Text
		case harness.ReasoningDelta:
			reasoning += event.Text
		case harness.Usage:
			tokens = tokens.Add(event.Tokens)
		}
	}
	last := events[len(events)-1]
	if events[0].Kind != harness.Started || text != "Hello!" || reasoning != "thinking" || last.Kind != harness.TurnEnd || last.Position != "msg_1" {
		t.Fatalf("events %+v", events)
	}
	if tokens != (harness.Tokens{Input: 20, CachedRead: 80, Output: 5}) {
		t.Fatalf("tokens %+v", tokens)
	}
}

func TestRelayToolCallStopsAfterTheStepStreamed(t *testing.T) {
	session := startPrompt(t, "tool", "flint-40b-free", "xhigh")
	events := collect(t, session, func(event harness.Event) bool { return event.Kind == harness.ToolsIssued || ended(event) })
	if events[len(events)-1].Kind != harness.ToolsIssued {
		t.Fatalf("events %+v", events)
	}
	arguments := ""
	for _, event := range events {
		if event.Kind == harness.ToolStart && (event.Call.Tool != "weather" || event.Call.ID != "call_1") {
			t.Fatalf("tool start %+v", event)
		}
		if event.Kind == harness.ToolArguments {
			arguments += event.Call.Arguments
		}
	}
	if arguments != `{"city":"Oslo"}` {
		t.Fatalf("arguments %q", arguments)
	}
}

func TestParallelAnonymizedRelayToolCalls(t *testing.T) {
	session := startPrompt(t, "parallel_anon", "big-pickle", "")
	events := collect(t, session, func(event harness.Event) bool { return event.Kind == harness.ToolsIssued || ended(event) })
	if events[len(events)-1].Kind != harness.ToolsIssued {
		t.Fatalf("events %+v", events)
	}
	tools := map[string]string{}
	args := map[string]string{}
	for _, event := range events {
		if event.Kind == harness.ToolStart {
			tools[event.Call.ID] = event.Call.Tool
		}
		if event.Kind == harness.ToolArguments {
			args[event.Call.ID] += event.Call.Arguments
		}
	}
	if tools["call_1"] != "tool_01" || args["call_1"] != `{"path":"a.txt"}` || tools["call_2"] != "tool_02" || args["call_2"] != `{"path":"b.txt"}` {
		t.Fatalf("tools=%v args=%v", tools, args)
	}
}

func TestOtherToolFailsClosed(t *testing.T) {
	session := startPrompt(t, "builtin", "big-pickle", "")
	events := collect(t, session, ended)
	if last := events[len(events)-1]; last.Kind != harness.TurnFailed || last.Failure.Code != failure.Upstream {
		t.Fatalf("events %+v", events)
	}
}

func TestListedToolStaysInsideOpenCode(t *testing.T) {
	session := startPrompt(t, "listed", "big-pickle", "")
	events := collect(t, session, ended)
	text := ""
	for _, event := range events {
		if event.Kind == harness.ToolStart || event.Kind == harness.ToolArguments {
			t.Fatalf("listed tool reached the client: %+v", events)
		}
		if event.Kind == harness.TextDelta {
			text += event.Text
		}
	}
	if last := events[len(events)-1]; last.Kind != harness.TurnEnd || text != "I cannot read files." {
		t.Fatalf("events %+v", events)
	}
}

func TestFreeLimitIsARateLimit(t *testing.T) {
	session := startPrompt(t, "limit", "big-pickle", "")
	events := collect(t, session, ended)
	failed := events[len(events)-1].Failure
	if failed == nil || failed.Code != failure.RateLimit || failed.ResetAt <= time.Now().Unix() {
		t.Fatalf("events %+v", events)
	}
}

func TestModelsListTheFreeOnes(t *testing.T) {
	models, err := fakeHarness(t, "text").Models(context.Background(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if len(models) != 2 || models[1].ID != "flint-40b-free" || !slices.Equal(models[1].Efforts, []string{"low", "high", "max"}) || models[1].ContextWindow != 262144 {
		t.Fatalf("models %+v", models)
	}
}

func TestVariantPicksTheNearestEffort(t *testing.T) {
	variants := []string{"low", "high", "max"}
	for effort, want := range map[string]string{"high": "high", "minimal": "low", "xhigh": "max", "medium": "", "": ""} {
		if got := variant(variants, effort); got != want {
			t.Fatalf("variant(%q) = %q, want %q", effort, got, want)
		}
	}
}

func TestGatewayRetiredModelIsNotFound(t *testing.T) {
	session := startPrompt(t, "retired", "big-pickle", "")
	events := collect(t, session, ended)
	failed := events[len(events)-1].Failure
	if failed == nil || failed.Code != failure.NotFound || failed.Message != "Model big-pickle has been deprecated." {
		t.Fatalf("events %+v", events)
	}
}

func TestModelOutsideTheCatalogIsNotFound(t *testing.T) {
	_, err := fakeHarness(t, "text").Start(context.Background(), harness.Launch{Model: "no-such-model", Scratch: t.TempDir(), Home: t.TempDir()})
	var failed *failure.Error
	if !errors.As(err, &failed) || failed.Code != failure.NotFound {
		t.Fatalf("error %v, want not_found", err)
	}
}

func TestOtherProvidersAreRefused(t *testing.T) {
	_, err := fakeHarness(t, "text").Start(context.Background(), harness.Launch{Model: "anthropic/claude", Scratch: t.TempDir(), Home: t.TempDir()})
	if err == nil || !strings.Contains(err.Error(), "free") {
		t.Fatalf("error %v", err)
	}
}
