package codex

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/TheSlopMachine/llm-router-asterisk-bridge/internal/failure"
	"github.com/TheSlopMachine/llm-router-asterisk-bridge/internal/harness"
	"github.com/TheSlopMachine/llm-router-asterisk-bridge/internal/openai"
)

// fakeVariable makes the test binary act as the app server. Its value names
// the turn script.
const fakeVariable = "ASTERISK_FAKE_CODEX"

func TestMain(m *testing.M) {
	if script := os.Getenv(fakeVariable); script != "" {
		os.Exit(fakeAppServer(script))
	}
	os.Exit(m.Run())
}

// turnScripts are the notifications a turn/start produces.
var turnScripts = map[string][]string{
	"text": {
		`{"method":"turn/started","params":{"threadId":"thread-1","turn":{"id":"turn-1"}}}`,
		`{"method":"item/started","params":{"item":{"type":"agentMessage","id":"item-1"}}}`,
		`{"method":"item/reasoning/summaryTextDelta","params":{"delta":"thinking"}}`,
		`{"method":"item/agentMessage/delta","params":{"delta":"Hello!"}}`,
		`{"method":"thread/tokenUsage/updated","params":{"tokenUsage":{"last":{"inputTokens":100,"cachedInputTokens":80,"outputTokens":5},"total":{"inputTokens":100,"cachedInputTokens":80,"outputTokens":5}}}}`,
		`{"method":"turn/completed","params":{"turn":{"id":"turn-1","status":"completed"}}}`,
	},
	"tool": {
		`{"method":"item/started","params":{"item":{"type":"mcpToolCall","id":"call_1","server":"router","tool":"weather","arguments":{"city":"Oslo"}}}}`,
	},
	"builtin": {
		`{"method":"item/started","params":{"item":{"type":"commandExecution","id":"item-1"}}}`,
	},
	"limit": {
		`{"method":"account/rateLimits/updated","params":{"rateLimits":{"primary":{"usedPercent":100,"windowDurationMins":300,"resetsAt":1900000000}}}}`,
		`{"method":"turn/completed","params":{"turn":{"id":"turn-1","status":"failed","error":{"message":"usage limit reached","codexErrorInfo":"usageLimitExceeded"}}}}`,
	},
}

func fakeAppServer(script string) int {
	reader := bufio.NewScanner(os.Stdin)
	reader.Buffer(make([]byte, 0, 1<<20), 1<<24)
	reply := func(id json.RawMessage, result string) {
		fmt.Printf(`{"id":%s,"result":%s}`+"\n", id, result)
	}
	for reader.Scan() {
		var request struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		if json.Unmarshal(reader.Bytes(), &request) != nil || len(request.ID) == 0 {
			continue
		}
		switch request.Method {
		case "initialize":
			reply(request.ID, `{"userAgent":"fake"}`)
		case "model/list":
			reply(request.ID, `{"data":[{"id":"gpt-6.2-sol","displayName":"GPT-6.2-Sol","hidden":false,"inputModalities":["text","image"],"supportedReasoningEfforts":[{"reasoningEffort":"low"},{"reasoningEffort":"high"}]},{"id":"hidden-model","hidden":true}],"nextCursor":null}`)
		case "account/read":
			reply(request.ID, `{"account":{"type":"chatgpt","email":"person@example.com","planType":"plus"},"requiresOpenaiAuth":true}`)
		case "account/login/start":
			reply(request.ID, `{"type":"chatgptDeviceCode","loginId":"login-1","verificationUrl":"https://auth.openai.com/codex/device","userCode":"ABCD-1234"}`)
			fmt.Println(`{"method":"account/login/completed","params":{"loginId":"login-1","success":true,"error":null}}`)
		case "thread/start", "thread/fork":
			if !strings.Contains(string(request.Params), `"baseInstructions":"SYSTEM"`) {
				fmt.Printf(`{"id":%s,"error":{"code":-32602,"message":"missing base instructions"}}`+"\n", request.ID)
				continue
			}
			reply(request.ID, `{"thread":{"id":"thread-1"}}`)
		case "turn/start":
			reply(request.ID, `{"turn":{"id":"turn-1","status":"inProgress"}}`)
			for _, line := range turnScripts[script] {
				fmt.Println(line)
			}
		default:
			fmt.Printf(`{"id":%s,"error":{"code":-32601,"message":"unknown"}}`+"\n", request.ID)
		}
	}
	return 0
}

func fakeHarness(t *testing.T, script string) *Harness {
	t.Helper()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return &Harness{Binary: executable, CurrentVersion: "0.172.0", Environment: []string{fakeVariable + "=" + script}}
}

func collect(t *testing.T, session harness.Session, stop func(harness.Event) bool) []harness.Event {
	t.Helper()
	var events []harness.Event
	timeout := time.After(10 * time.Second)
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

func startTurn(t *testing.T, script string) harness.Session {
	t.Helper()
	current := fakeHarness(t, script)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	session, err := current.Start(ctx, harness.Launch{Home: t.TempDir(), WorkDir: t.TempDir(), Model: "gpt-6.2-sol", Effort: "max", System: "SYSTEM", Relay: harness.Relay{URL: "http://127.0.0.1:1/mcp/x", Secret: "secret"}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(session.Kill)
	if err := session.Send([]openai.ContentPart{{Type: "text", Text: "hi"}}); err != nil {
		t.Fatal(err)
	}
	return session
}

func TestTurnStreamsTextAndUsage(t *testing.T) {
	session := startTurn(t, "text")
	events := collect(t, session, func(event harness.Event) bool {
		return event.Kind == harness.TurnEnd || event.Kind == harness.TurnFailed
	})
	if events[0].Kind != harness.Started || events[0].Session != "thread-1" {
		t.Fatalf("first event %+v", events[0])
	}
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
	if text != "Hello!" || reasoning != "thinking" || last.Kind != harness.TurnEnd || last.Position != "turn-1" {
		t.Fatalf("events %+v", events)
	}
	if tokens != (harness.Tokens{Input: 20, CachedRead: 80, Output: 5}) {
		t.Fatalf("tokens %+v", tokens)
	}
}

func TestRelayToolCallStopsTheReply(t *testing.T) {
	session := startTurn(t, "tool")
	events := collect(t, session, func(event harness.Event) bool { return event.Kind == harness.ToolsIssued })
	start := events[len(events)-2]
	if start.Kind != harness.ToolStart || start.Call.ID != "call_1" || start.Call.Tool != "weather" || start.Call.Arguments != `{"city":"Oslo"}` {
		t.Fatalf("events %+v", events)
	}
}

func TestBuiltInItemFailsClosed(t *testing.T) {
	session := startTurn(t, "builtin")
	events := collect(t, session, func(event harness.Event) bool { return event.Kind == harness.TurnFailed })
	if events[len(events)-1].Failure.Code != failure.Upstream {
		t.Fatalf("events %+v", events)
	}
}

func TestUsageLimitCarriesTheReset(t *testing.T) {
	session := startTurn(t, "limit")
	events := collect(t, session, func(event harness.Event) bool { return event.Kind == harness.TurnFailed })
	failed := events[len(events)-1].Failure
	if failed.Code != failure.RateLimit || failed.ResetAt != 1900000000 || failed.Window != "primary" {
		t.Fatalf("failure %+v", failed)
	}
	reported := false
	for _, event := range events {
		if event.Kind == harness.Limits {
			window := event.Windows[0]
			reported = window.Name == "primary" && *window.UsedPercent == 100 && window.WindowMinutes == 300
		}
	}
	if !reported {
		t.Fatalf("events %+v", events)
	}
}

func TestModelsSkipHiddenOnes(t *testing.T) {
	models, err := fakeHarness(t, "text").Models(context.Background(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if len(models) != 1 || models[0].ID != "gpt-6.2-sol" || !slices.Equal(models[0].Efforts, []string{"low", "high"}) || !slices.Equal(models[0].Input, []string{"text", "image"}) {
		t.Fatalf("models %+v", models)
	}
}

func TestStatusNeedsAChatGPTAccount(t *testing.T) {
	status, err := fakeHarness(t, "text").Status(context.Background(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if !status.SignedIn || status.Email != "person@example.com" || status.Plan != "plus" {
		t.Fatalf("status %+v", status)
	}
}

func TestDeviceLoginCompletesOnItsOwn(t *testing.T) {
	flow, err := fakeHarness(t, "text").Login(context.Background(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer flow.Close()
	prompt := flow.Prompt()
	if prompt.Kind != harness.DeviceLogin || prompt.UserCode != "ABCD-1234" || prompt.URL == "" {
		t.Fatalf("prompt %+v", prompt)
	}
	select {
	case <-flow.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("the sign-in did not complete")
	}
	if flow.Err() != nil {
		t.Fatal(flow.Err())
	}
}

func TestConfigTurnsBuiltInToolsOff(t *testing.T) {
	settings := strings.Join(append(baseConfig(), relayConfig(harness.Relay{URL: "http://127.0.0.1:8081/mcp/a"}, time.Minute)...), "\n")
	for _, required := range []string{
		"features.shell_tool=false", "features.unified_exec=false", "features.apply_patch_freeform=false",
		"features.multi_agent_v2=false",
		`web_search="disabled"`, `approval_policy="never"`, `sandbox_mode="danger-full-access"`,
		`mcp_servers.router.url="http://127.0.0.1:8081/mcp/a"`, `mcp_servers.router.bearer_token_env_var="ASTERISK_RELAY_TOKEN"`,
		"mcp_servers.router.supports_parallel_tool_calls=false", `mcp_servers.router.default_tools_approval_mode="approve"`,
		"mcp_servers.router.tool_timeout_sec=60",
	} {
		if !strings.Contains(settings, required) {
			t.Fatalf("missing %s in\n%s", required, settings)
		}
	}
	if strings.Contains(settings, "secret") {
		t.Fatal("the relay secret reached the command line")
	}
}
