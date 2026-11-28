package claude

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"testing"
	"time"
)

// fakeClaudeVariable makes the test binary act as Claude Code.
const fakeClaudeVariable = "ASTERISK_FAKE_CLAUDE"

func TestMain(m *testing.M) {
	if os.Getenv(fakeClaudeVariable) == "1" {
		os.Exit(fakeClaude())
	}
	os.Exit(m.Run())
}

// pickerModels is an initialize answer of Claude Code 2.1.296, cut down.
const pickerModels = `[
 {"value":"default","resolvedModel":"claude-sonnet-5-5","displayName":"Default (recommended)","supportsEffort":true,"supportedEffortLevels":["low","medium","high","xhigh","max"],"supportsAdaptiveThinking":true},
 {"value":"opus","resolvedModel":"claude-opus-5-5","displayName":"Opus 5.5","supportsEffort":true,"supportedEffortLevels":["low","medium","high","xhigh","max"],"supportsAdaptiveThinking":true},
 {"value":"sonnet","resolvedModel":"claude-sonnet-5-5","displayName":"Sonnet 5.5","supportsEffort":true,"supportedEffortLevels":["low","medium","high","xhigh","max"],"supportsAdaptiveThinking":true},
 {"value":"fable","resolvedModel":"claude-fable-5-1","displayName":"Fable 5.1","supportsEffort":true,"supportedEffortLevels":["low","medium","high","xhigh","max"],"supportsAdaptiveThinking":true},
 {"value":"claude-haiku-4-5-20251001","resolvedModel":"claude-haiku-4-5-20251001","displayName":"Haiku 4.5"},
 {"value":"claude-opus-4-6","resolvedModel":"claude-opus-4-6","displayName":"Opus 4.6","supportsEffort":true,"supportedEffortLevels":["low","medium","high","max"],"supportsAdaptiveThinking":true}
]`

// fakeClaude answers one initialize request the way Claude Code does.
func fakeClaude() int {
	reader := bufio.NewReader(os.Stdin)
	line, err := reader.ReadBytes('\n')
	if err != nil {
		return 2
	}
	var request struct {
		Type      string `json:"type"`
		RequestID string `json:"request_id"`
		Request   struct {
			Subtype string `json:"subtype"`
		} `json:"request"`
	}
	if json.Unmarshal(line, &request) != nil || request.Type != "control_request" || request.Request.Subtype != "initialize" {
		return 3
	}
	fmt.Println(`{"type":"system","subtype":"status","response":"a string"}`)
	fmt.Printf(`{"type":"control_response","response":{"subtype":"success","request_id":%q,"response":{"models":%s}}}`+"\n",
		request.RequestID, strings.ReplaceAll(pickerModels, "\n", ""))
	_, _ = io.Copy(io.Discard, reader)
	return 0
}

func TestListModelsResolvesAliases(t *testing.T) {
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv(fakeClaudeVariable, "1")
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	models, err := ListModels(ctx, Options{Binary: executable, ConfigDir: t.TempDir(), WorkDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, model := range models {
		ids = append(ids, model.ID)
	}
	want := []string{"claude-opus-5-5", "claude-sonnet-5-5", "claude-fable-5-1", "claude-haiku-4-5-20251001", "claude-opus-4-6"}
	if !slices.Equal(ids, want) {
		t.Fatalf("ids = %v, want %v", ids, want)
	}
	if models[1].DisplayName != "Sonnet 5.5" {
		t.Fatalf("the default entry must not name a listed model: %+v", models[1])
	}
	if len(models[3].Efforts) != 0 || models[3].AdaptiveThinking {
		t.Fatalf("haiku 4.5 takes no effort: %+v", models[3])
	}
	if slices.Contains(models[4].Efforts, "xhigh") {
		t.Fatalf("opus 4.6 efforts: %v", models[4].Efforts)
	}
}

func TestArgumentsOmitAnEmptyModel(t *testing.T) {
	if slices.Contains(Options{}.Arguments(), "--model") {
		t.Fatal("--model without a value")
	}
}
