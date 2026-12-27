package transcript

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/TheSlopMachine/llm-router-asterisk-bridge/internal/openai"
)

func TestAssistantHashMatchesEchoedMessage(t *testing.T) {
	seed := Seed("rules")
	user := openai.Message{Role: "user", Content: openai.TextContent("hi")}
	prefix, err := Next(seed, user)
	if err != nil {
		t.Fatal(err)
	}
	calls := []openai.ToolCall{{ID: "toolu_1", Type: "function", Function: openai.FunctionCall{Name: "search", Arguments: `{"b":1,"a":"x"}`}}}
	produced, err := Next(prefix, AssistantMessage("Looking.", calls))
	if err != nil {
		t.Fatal(err)
	}
	var echoed []openai.Message
	body := `[{"role":"user","content":[{"type":"text","text":"hi"}]},
		{"role":"assistant","content":"Looking.\n","tool_calls":[{"id":"toolu_1","type":"function","function":{"name":"search","arguments":"{ \"a\": \"x\", \"b\": 1 }"}}]}]`
	if err := json.Unmarshal([]byte(body), &echoed); err != nil {
		t.Fatal(err)
	}
	hashes, err := Prefixes(seed, echoed)
	if err != nil {
		t.Fatal(err)
	}
	if hashes[1] != produced {
		t.Fatalf("echoed history hash %s differs from the produced %s", hashes[1], produced)
	}
}

func TestSeedSeparatesSystemPrompts(t *testing.T) {
	if Seed("a") == Seed("b") {
		t.Fatal("different system prompts gave one seed")
	}
}

func TestSplitTakesLeadingSystemMessages(t *testing.T) {
	messages := []openai.Message{
		{Role: "system", Content: openai.TextContent("one")},
		{Role: "developer", Content: openai.TextContent("two")},
		{Role: "user", Content: openai.TextContent("hi")},
		{Role: "system", Content: openai.TextContent("later")},
	}
	system, rest, err := Split(messages)
	if err != nil {
		t.Fatal(err)
	}
	if system != "one\n\ntwo" || len(rest) != 2 {
		t.Fatalf("system %q, rest %d", system, len(rest))
	}
}

func TestFreshMovesToolResultsIntoHistory(t *testing.T) {
	history := []openai.Message{
		{Role: "user", Content: openai.TextContent("weather?")},
		{Role: "assistant", ToolCalls: []openai.ToolCall{{ID: "toolu_1", Function: openai.FunctionCall{Name: "weather", Arguments: "{}"}}}},
	}
	tail := []openai.Message{{Role: "tool", ToolCallID: "toolu_1", Content: openai.TextContent("sunny")}}
	parts, err := FreshParts(history, tail, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	text := parts[0].Text
	if !strings.Contains(text, `<tool_call id="toolu_1" name="weather">{}</tool_call>`) || !strings.Contains(text, "sunny") {
		t.Fatalf("history lacks the tool exchange: %s", text)
	}
}

func TestFreshPartsMapsToolNamesWhenProvided(t *testing.T) {
	history := []openai.Message{
		{Role: "user", Content: openai.TextContent("read it")},
		{Role: "assistant", ToolCalls: []openai.ToolCall{{ID: "call_1", Function: openai.FunctionCall{Name: "read_file", Arguments: `{"path":"a"}`}}}},
	}
	tail := []openai.Message{{Role: "tool", ToolCallID: "call_1", Content: openai.TextContent("ok")}}
	parts, err := FreshParts(history, tail, "", func(name string) string {
		if name == "read_file" {
			return "tool_01"
		}
		return name
	})
	if err != nil {
		t.Fatal(err)
	}
	text := parts[0].Text
	if !strings.Contains(text, `<tool_call id="call_1" name="tool_01">{"path":"a"}</tool_call>`) {
		t.Fatalf("mapped history missing alias: %s", text)
	}
	if strings.Contains(text, "read_file") {
		t.Fatalf("mapped history leaked original tool name: %s", text)
	}
}

func TestTailPartsWrapApplicationNotesAndRequirements(t *testing.T) {
	tail := []openai.Message{
		{Role: "system", Content: openai.TextContent("be brief")},
		{Role: "user", Content: json.RawMessage(`[{"type":"text","text":""},{"type":"text","text":"hi"}]`)},
	}
	parts, err := TailParts(tail, "Reply with JSON.")
	if err != nil {
		t.Fatal(err)
	}
	if len(parts) != 3 || !strings.Contains(parts[0].Text, "<application_note>") || parts[1].Text != "hi" || !strings.Contains(parts[2].Text, "<reply_requirements>") {
		t.Fatalf("parts %+v", parts)
	}
	if _, err := TailParts([]openai.Message{{Role: "assistant"}}, ""); err == nil {
		t.Fatal("an assistant message in the tail passed")
	}
}
