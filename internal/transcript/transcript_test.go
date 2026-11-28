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
	blocks, err := Fresh(history, tail, "")
	if err != nil {
		t.Fatal(err)
	}
	text := blocks[0]["text"].(string)
	if !strings.Contains(text, `<tool_call id="toolu_1" name="weather">{}</tool_call>`) || !strings.Contains(text, "sunny") {
		t.Fatalf("history lacks the tool exchange: %s", text)
	}
}

func TestBlocksConvertImagesAndDocuments(t *testing.T) {
	parts := []openai.ContentPart{
		{Type: "text", Text: "look"},
		{Type: "image_url", ImageURL: &openai.ImageURL{URL: "data:image/png;base64,AAAA"}},
		{Type: "image_url", ImageURL: &openai.ImageURL{URL: "https://example.com/a.png"}},
		{Type: "file", File: &openai.FilePart{Filename: "a.pdf", FileData: "data:application/pdf;base64,JVBE"}},
	}
	blocks, err := Blocks(parts)
	if err != nil {
		t.Fatal(err)
	}
	if len(blocks) != 4 || blocks[1]["type"] != "image" || blocks[3]["type"] != "document" {
		t.Fatalf("unexpected blocks: %v", blocks)
	}
	if _, err := Blocks([]openai.ContentPart{{Type: "input_audio", InputAudio: &openai.InputAudio{Data: "AA"}}}); err == nil {
		t.Fatal("audio passed")
	}
}
