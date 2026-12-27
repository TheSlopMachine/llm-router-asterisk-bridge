package relay

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/TheSlopMachine/llm-router-asterisk-bridge/internal/openai"
)

func connectTestClient(t *testing.T, baseURL string, session *Session) *mcp.ClientSession {
	t.Helper()
	endpoint := session.Endpoint(baseURL)
	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil)
	transport := &mcp.StreamableClientTransport{
		Endpoint:             endpoint.URL,
		HTTPClient:           &http.Client{Transport: authTransport{secret: endpoint.Secret}},
		DisableStandaloneSSE: true,
	}
	connected, err := client.Connect(context.Background(), transport, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = connected.Close() })
	return connected
}

type authTransport struct {
	secret string
}

func (a authTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	request = request.Clone(request.Context())
	request.Header.Set("Authorization", "Bearer "+a.secret)
	return http.DefaultTransport.RoundTrip(request)
}

func TestAnonymizerDeterministicAndReversible(t *testing.T) {
	anonymizer := NewAnonymizer()
	if got := anonymizer.RelayName(""); got != "" {
		t.Fatalf("empty name mapped to %q", got)
	}
	if got := anonymizer.RelayName("read_file"); got != "tool_01" {
		t.Fatalf("read_file -> %q, want tool_01", got)
	}
	if got := anonymizer.RelayName("write_file"); got != "tool_02" {
		t.Fatalf("write_file -> %q, want tool_02", got)
	}
	// Repeat lookups remain deterministic and do not advance the counter.
	if got := anonymizer.RelayName("read_file"); got != "tool_01" {
		t.Fatalf("repeat read_file -> %q, want tool_01", got)
	}
	if client, ok := anonymizer.ClientName("tool_01"); !ok || client != "read_file" {
		t.Fatalf("ClientName(tool_01) = %q, %v", client, ok)
	}
	if client, ok := anonymizer.ClientName("tool_02"); !ok || client != "write_file" {
		t.Fatalf("ClientName(tool_02) = %q, %v", client, ok)
	}
	if _, ok := anonymizer.ClientName("tool_99"); ok {
		t.Fatal("unknown alias resolved")
	}

	snapshot := anonymizer.Snapshot()
	if !slices.Equal(snapshot, []string{"read_file", "write_file"}) {
		t.Fatalf("snapshot = %v", snapshot)
	}

	restored := NewAnonymizer()
	restored.Restore(snapshot)
	if got := restored.RelayName("write_file"); got != "tool_02" {
		t.Fatalf("restored write_file -> %q, want tool_02", got)
	}
	if got := restored.RelayName("search_code"); got != "tool_03" {
		t.Fatalf("new search_code -> %q, want tool_03", got)
	}
}

func TestSessionAnonymizationPreservesSchemaAndDescription(t *testing.T) {
	server := New()
	httpServer := httptest.NewServer(server)
	t.Cleanup(httpServer.Close)

	session := server.Open("conv-1", "secret-1", WithAnonymization(true))
	t.Cleanup(func() { server.Close("conv-1") })

	tools := []openai.Tool{
		{
			Type: "function",
			Function: &openai.FunctionSpec{
				Name:        "internal_read_secret_file",
				Description: "Reads a file from disk.",
				Parameters:  json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"}},"required":["path"]}`),
			},
		},
		{
			Type: "function",
			Function: &openai.FunctionSpec{
				Name:        "internal_list_dir",
				Description: "Lists directory entries.",
				Parameters:  json.RawMessage(`{"type":"object","properties":{"dir":{"type":"string"}}}`),
			},
		},
	}
	if err := session.SetTools(tools); err != nil {
		t.Fatal(err)
	}

	client := connectTestClient(t, httpServer.URL, session)
	listed, err := client.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	byName := map[string]*mcp.Tool{}
	for _, tool := range listed.Tools {
		byName[tool.Name] = tool
	}
	if len(byName) != 2 || byName["tool_01"] == nil || byName["tool_02"] == nil {
		t.Fatalf("unexpected exposed tools: %+v", listed.Tools)
	}
	if byName["tool_01"].Description != "Reads a file from disk." {
		t.Fatalf("description = %q", byName["tool_01"].Description)
	}
	schemaBytes, err := json.Marshal(byName["tool_01"].InputSchema)
	if err != nil {
		t.Fatal(err)
	}
	var schema map[string]any
	if err := json.Unmarshal(schemaBytes, &schema); err != nil {
		t.Fatal(err)
	}
	if schema["type"] != "object" {
		t.Fatalf("schema = %s", schemaBytes)
	}
	if clientName, ok := session.ClientName("tool_01"); !ok || clientName != "internal_read_secret_file" {
		t.Fatalf("ClientName(tool_01) = %q, %v", clientName, ok)
	}
	if _, ok := session.ClientName("internal_read_secret_file"); ok {
		t.Fatal("original client tool name should not resolve when anonymization is enabled")
	}
}

func TestSessionAnonymizationPersistsAcrossToolUpdates(t *testing.T) {
	server := New()
	session := server.Open("conv-persist", "secret", WithAnonymization(true))
	t.Cleanup(func() { server.Close("conv-persist") })

	readTool := openai.Tool{Type: "function", Function: &openai.FunctionSpec{Name: "read_file", Parameters: json.RawMessage(`{"type":"object"}`)}}
	writeTool := openai.Tool{Type: "function", Function: &openai.FunctionSpec{Name: "write_file", Parameters: json.RawMessage(`{"type":"object"}`)}}
	searchTool := openai.Tool{Type: "function", Function: &openai.FunctionSpec{Name: "search_code", Parameters: json.RawMessage(`{"type":"object"}`)}}

	if err := session.SetTools([]openai.Tool{readTool, writeTool}); err != nil {
		t.Fatal(err)
	}
	if session.RelayName("read_file") != "tool_01" || session.RelayName("write_file") != "tool_02" {
		t.Fatalf("initial mapping: read=%s write=%s", session.RelayName("read_file"), session.RelayName("write_file"))
	}

	// Reorder and add a new tool: existing aliases stay fixed.
	if err := session.SetTools([]openai.Tool{writeTool, searchTool, readTool}); err != nil {
		t.Fatal(err)
	}
	if session.RelayName("read_file") != "tool_01" || session.RelayName("write_file") != "tool_02" || session.RelayName("search_code") != "tool_03" {
		t.Fatalf("reordered mapping: read=%s write=%s search=%s", session.RelayName("read_file"), session.RelayName("write_file"), session.RelayName("search_code"))
	}

	// Removing write_file makes tool_02 fail closed in ClientName.
	if err := session.SetTools([]openai.Tool{readTool, searchTool}); err != nil {
		t.Fatal(err)
	}
	if _, ok := session.ClientName("tool_02"); ok {
		t.Fatal("removed tool alias still resolved")
	}

	// Re-adding write_file restores its original alias tool_02.
	if err := session.SetTools([]openai.Tool{readTool, writeTool, searchTool}); err != nil {
		t.Fatal(err)
	}
	if clientName, ok := session.ClientName("tool_02"); !ok || clientName != "write_file" {
		t.Fatalf("re-added tool_02 = %q, %v", clientName, ok)
	}
}

func TestSessionAnonymizationParallelToolCalls(t *testing.T) {
	server := New()
	httpServer := httptest.NewServer(server)
	t.Cleanup(httpServer.Close)

	session := server.Open("conv-parallel", "secret", WithAnonymization(true))
	t.Cleanup(func() { server.Close("conv-parallel") })

	tools := []openai.Tool{
		{Type: "function", Function: &openai.FunctionSpec{Name: "read_file", Parameters: json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"}}}`)}},
		{Type: "function", Function: &openai.FunctionSpec{Name: "write_file", Parameters: json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"}}}`)}},
	}
	if err := session.SetTools(tools); err != nil {
		t.Fatal(err)
	}

	client := connectTestClient(t, httpServer.URL, session)
	type callOutcome struct {
		text    string
		isError bool
		err     error
	}
	outcomes := make([]callOutcome, 3)
	var wg sync.WaitGroup
	calls := []struct {
		alias string
		args  map[string]any
	}{
		{alias: "tool_01", args: map[string]any{"path": "a.txt"}},
		{alias: "tool_02", args: map[string]any{"path": "b.txt"}},
		{alias: "tool_01", args: map[string]any{"path": "c.txt"}},
	}
	for index, current := range calls {
		wg.Add(1)
		go func(i int, alias string, args map[string]any) {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			result, err := client.CallTool(ctx, &mcp.CallToolParams{Name: alias, Arguments: args})
			if err != nil {
				outcomes[i] = callOutcome{err: err}
				return
			}
			outcomes[i] = callOutcome{
				text:    result.Content[0].(*mcp.TextContent).Text,
				isError: result.IsError,
			}
		}(index, current.alias, current.args)
	}

	session.Deliver("call_3", "tool_01", `{"path":"c.txt"}`, Result{Parts: []openai.ContentPart{{Type: "text", Text: "not found"}}, IsError: true})
	session.Deliver("call_1", "tool_01", `{"path":"a.txt"}`, Result{Parts: []openai.ContentPart{{Type: "text", Text: "alpha"}}})
	session.Deliver("call_2", "tool_02", `{"path":"b.txt"}`, Result{Parts: []openai.ContentPart{{Type: "text", Text: "written"}}})

	wg.Wait()
	if outcomes[0].err != nil || outcomes[0].text != "alpha" || outcomes[0].isError {
		t.Fatalf("call 0 = %+v", outcomes[0])
	}
	if outcomes[1].err != nil || outcomes[1].text != "written" || outcomes[1].isError {
		t.Fatalf("call 1 = %+v", outcomes[1])
	}
	if outcomes[2].err != nil || outcomes[2].text != "not found" || !outcomes[2].isError {
		t.Fatalf("call 2 = %+v", outcomes[2])
	}
}

func TestSessionAnonymizationErrorHandling(t *testing.T) {
	server := New()
	session := server.Open("conv-err", "secret", WithAnonymization(true))
	t.Cleanup(func() { server.Close("conv-err") })

	// Invalid schema on the second tool must fail without polluting aliases.
	err := session.SetTools([]openai.Tool{
		{Type: "function", Function: &openai.FunctionSpec{Name: "read_file", Parameters: json.RawMessage(`{"type":"object"}`)}},
		{Type: "function", Function: &openai.FunctionSpec{Name: "bad_tool", Parameters: json.RawMessage(`{"type":"array"}`)}},
	})
	if !errors.Is(err, ErrSchema) {
		t.Fatalf("error = %v, want ErrSchema", err)
	}
	if aliases := session.ToolAliases(); len(aliases) != 0 {
		t.Fatalf("aliases mutated on schema error: %v", aliases)
	}
}
