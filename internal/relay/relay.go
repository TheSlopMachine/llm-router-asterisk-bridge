// Package relay serves the client's tools to the harness as an MCP server.
//
// Each conversation gets its own MCP server. A tool call does not run
// anything: it waits until the client returns the tool result in its next
// request, and that result becomes the call's answer.
package relay

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/TheSlopMachine/llm-router-asterisk-bridge/internal/harness"
	"github.com/TheSlopMachine/llm-router-asterisk-bridge/internal/openai"
	"github.com/TheSlopMachine/llm-router-asterisk-bridge/internal/transcript"
)

// ServerName is the MCP server name every harness sees.
const ServerName = "router"

// ErrSchema marks a tool whose parameters are not a JSON object schema.
var ErrSchema = errors.New("tool parameters must be a JSON object schema")

// ErrClosed reports a call on a closed conversation.
var ErrClosed = errors.New("conversation closed")

// maxNameLength is the longest tool name the API takes, less the longest
// prefix a harness puts before relay tools.
const maxNameLength = 64 - len("mcp__"+ServerName+"__")

var invalidNameCharacters = regexp.MustCompile(`[^A-Za-z0-9_-]`)

// Result is the client's answer to one tool call.
type Result struct {
	Parts   []openai.ContentPart
	IsError bool
}

// Server routes MCP requests to the conversation named in the path,
// /mcp/<conversation id>.
type Server struct {
	mutex    sync.Mutex
	sessions map[string]*Session
	handler  *mcp.StreamableHTTPHandler
}

// New returns an empty relay server.
func New() *Server {
	server := &Server{sessions: map[string]*Session{}}
	server.handler = mcp.NewStreamableHTTPHandler(func(request *http.Request) *mcp.Server {
		session := server.session(request)
		if session == nil {
			return nil
		}
		return session.server
	}, nil)
	return server
}

// ServeHTTP checks the conversation secret, then serves MCP.
func (s *Server) ServeHTTP(writer http.ResponseWriter, request *http.Request) {
	if s.session(request) == nil {
		http.Error(writer, "unknown conversation", http.StatusNotFound)
		return
	}
	s.handler.ServeHTTP(writer, request)
}

func (s *Server) session(request *http.Request) *Session {
	id, found := strings.CutPrefix(request.URL.Path, "/mcp/")
	if !found || id == "" {
		return nil
	}
	s.mutex.Lock()
	session := s.sessions[id]
	s.mutex.Unlock()
	if session == nil {
		return nil
	}
	token, _ := strings.CutPrefix(request.Header.Get("Authorization"), "Bearer ")
	if subtle.ConstantTimeCompare([]byte(token), []byte(session.secret)) != 1 {
		return nil
	}
	return session
}

// SessionOption configures a relay Session opened by Server.Open.
type SessionOption func(*sessionOptions)

type sessionOptions struct {
	anonymize   bool
	toolAliases []string
}

// WithAnonymization enables or disables neutral tool-name anonymization for
// the session. Disabled by default.
func WithAnonymization(enabled bool) SessionOption {
	return func(options *sessionOptions) {
		options.anonymize = enabled
	}
}

// WithToolAliases pre-populates an anonymized session with previously assigned
// client tool names in alias order.
func WithToolAliases(clientNames []string) SessionOption {
	return func(options *sessionOptions) {
		options.toolAliases = clientNames
	}
}

// Open registers a conversation.
func (s *Server) Open(id, secret string, options ...SessionOption) *Session {
	var configured sessionOptions
	for _, option := range options {
		if option != nil {
			option(&configured)
		}
	}
	var mapper ToolMapper = passthroughMapper{}
	if configured.anonymize {
		anonymizer := NewAnonymizer()
		anonymizer.Restore(configured.toolAliases)
		mapper = anonymizer
	}
	session := &Session{
		id:          id,
		secret:      secret,
		server:      mcp.NewServer(&mcp.Implementation{Name: "llm-router", Version: "1"}, &mcp.ServerOptions{Capabilities: &mcp.ServerCapabilities{Tools: &mcp.ToolCapabilities{ListChanged: true}}}),
		mapper:      mapper,
		signatures:  map[string]string{},
		clientNames: map[string]string{},
		closed:      make(chan struct{}),
	}
	s.mutex.Lock()
	s.sessions[id] = session
	s.mutex.Unlock()
	return session
}

// Close unregisters a conversation and fails its waiting calls.
func (s *Server) Close(id string) {
	s.mutex.Lock()
	session := s.sessions[id]
	delete(s.sessions, id)
	s.mutex.Unlock()
	if session != nil {
		session.close()
	}
}

// Session is the MCP server of one conversation.
type Session struct {
	id     string
	secret string
	server *mcp.Server
	mapper ToolMapper

	mutex       sync.Mutex
	signatures  map[string]string
	clientNames map[string]string
	pending     []*call
	ready       []delivery
	closed      chan struct{}
	closeOnce   sync.Once
}

type call struct {
	// ids are the string values of the call metadata. A harness may put
	// the tool call id among them.
	ids       []string
	name      string
	arguments string
	result    chan Result
}

type delivery struct {
	toolUseID string
	name      string
	arguments string
	result    Result
}

// Endpoint returns the MCP endpoint of this session.
func (s *Session) Endpoint(baseURL string) harness.Relay {
	return harness.Relay{URL: baseURL + "/mcp/" + s.id, Secret: s.secret}
}

// SetTools makes the session serve exactly these tools. Unchanged tools stay
// as they are, so the tool list only changes when the client's does.
func (s *Session) SetTools(tools []openai.Tool) error {
	type validatedTool struct {
		spec   openai.FunctionSpec
		schema json.RawMessage
	}
	validated := make([]validatedTool, 0, len(tools))
	for _, tool := range tools {
		spec := tool.Spec()
		if spec.Name == "" {
			continue
		}
		schema, err := objectSchema(spec.Parameters)
		if err != nil {
			return fmt.Errorf("%w: %s", err, spec.Name)
		}
		validated = append(validated, validatedTool{spec: spec, schema: schema})
	}
	s.mutex.Lock()
	defer s.mutex.Unlock()
	desired := map[string]*mcp.Tool{}
	names := map[string]string{}
	for _, entry := range validated {
		name := s.mapper.RelayName(entry.spec.Name)
		desired[name] = &mcp.Tool{Name: name, Description: entry.spec.Description, InputSchema: entry.schema}
		names[name] = entry.spec.Name
	}
	var removed []string
	for name := range s.signatures {
		if desired[name] == nil {
			removed = append(removed, name)
			delete(s.signatures, name)
		}
	}
	if len(removed) > 0 {
		s.server.RemoveTools(removed...)
	}
	for name, tool := range desired {
		signature := tool.Description + "\x00" + string(tool.InputSchema.(json.RawMessage))
		if s.signatures[name] == signature {
			continue
		}
		s.signatures[name] = signature
		s.server.AddTool(tool, s.handle)
	}
	s.clientNames = names
	return nil
}

// RelayName maps a client tool name to the relay tool name used in this
// session.
func (s *Session) RelayName(clientName string) string {
	s.mutex.Lock()
	defer s.mutex.Unlock()
	return s.mapper.RelayName(clientName)
}

// ToolAliases returns the ordered client tool names assigned aliases in this
// session, or nil when anonymization is disabled.
func (s *Session) ToolAliases() []string {
	s.mutex.Lock()
	defer s.mutex.Unlock()
	return s.mapper.Snapshot()
}

// ClientName maps a relay tool name back to the client's name.
func (s *Session) ClientName(relayName string) (string, bool) {
	s.mutex.Lock()
	defer s.mutex.Unlock()
	client, known := s.clientNames[relayName]
	return client, known
}

// Deliver answers the call with this tool use id, or else the waiting call
// with this relay tool name and these arguments. A call that has not arrived
// yet takes the result when it does.
func (s *Session) Deliver(toolUseID, relayName, arguments string, result Result) {
	arguments = normalizeArguments(arguments)
	s.mutex.Lock()
	defer s.mutex.Unlock()
	for index, waiting := range s.pending {
		if toolUseID != "" && slices.Contains(waiting.ids, toolUseID) {
			s.answer(index, result)
			return
		}
	}
	for index, waiting := range s.pending {
		if waiting.name == relayName && waiting.arguments == arguments {
			s.answer(index, result)
			return
		}
	}
	s.ready = append(s.ready, delivery{toolUseID: toolUseID, name: relayName, arguments: arguments, result: result})
}

func (s *Session) answer(index int, result Result) {
	waiting := s.pending[index]
	s.pending = append(s.pending[:index], s.pending[index+1:]...)
	waiting.result <- result
}

func (s *Session) handle(ctx context.Context, request *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	name := request.Params.Name
	arguments := normalizeArguments(string(request.Params.Arguments))
	ids := metaStrings(request.Params.Meta)
	s.mutex.Lock()
	if result, found := s.takeReady(ids, name, arguments); found {
		s.mutex.Unlock()
		return callResult(result), nil
	}
	waiting := &call{ids: ids, name: name, arguments: arguments, result: make(chan Result, 1)}
	s.pending = append(s.pending, waiting)
	s.mutex.Unlock()
	select {
	case result := <-waiting.result:
		return callResult(result), nil
	case <-ctx.Done():
		s.drop(waiting)
		return nil, ctx.Err()
	case <-s.closed:
		return nil, ErrClosed
	}
}

func (s *Session) takeReady(ids []string, name, arguments string) (Result, bool) {
	for index, ready := range s.ready {
		if ready.toolUseID != "" && slices.Contains(ids, ready.toolUseID) {
			s.ready = append(s.ready[:index], s.ready[index+1:]...)
			return ready.result, true
		}
	}
	for index, ready := range s.ready {
		if ready.name == name && ready.arguments == arguments {
			s.ready = append(s.ready[:index], s.ready[index+1:]...)
			return ready.result, true
		}
	}
	return Result{}, false
}

func (s *Session) drop(waiting *call) {
	s.mutex.Lock()
	defer s.mutex.Unlock()
	for index, candidate := range s.pending {
		if candidate == waiting {
			s.pending = append(s.pending[:index], s.pending[index+1:]...)
			return
		}
	}
}

func (s *Session) close() {
	s.closeOnce.Do(func() { close(s.closed) })
}

// RelayName maps a client tool name to a valid relay tool name. Names that
// need changes get a hash suffix, so two client names never collide.
func RelayName(client string) string {
	sanitized := invalidNameCharacters.ReplaceAllString(client, "_")
	if sanitized == client && len(sanitized) <= maxNameLength && sanitized != "" {
		return sanitized
	}
	sum := sha256.Sum256([]byte(client))
	suffix := "_" + hex.EncodeToString(sum[:4])
	if limit := maxNameLength - len(suffix); len(sanitized) > limit {
		sanitized = sanitized[:limit]
	}
	return sanitized + suffix
}

func objectSchema(parameters json.RawMessage) (json.RawMessage, error) {
	if len(parameters) == 0 || string(parameters) == "null" {
		return json.RawMessage(`{"type":"object","properties":{}}`), nil
	}
	var schema map[string]any
	if err := json.Unmarshal(parameters, &schema); err != nil {
		return nil, ErrSchema
	}
	switch kind := schema["type"]; kind {
	case nil:
		schema["type"] = "object"
	case "object":
	default:
		return nil, ErrSchema
	}
	encoded, err := json.Marshal(schema)
	if err != nil {
		return nil, ErrSchema
	}
	return encoded, nil
}

func normalizeArguments(arguments string) string {
	if strings.TrimSpace(arguments) == "" || arguments == "null" {
		return "{}"
	}
	return transcript.CanonicalArguments(arguments)
}

// metaStrings returns the string values of the call metadata. Claude Code
// puts the tool use id there.
func metaStrings(meta mcp.Meta) []string {
	var values []string
	for _, value := range meta {
		if text, ok := value.(string); ok && text != "" {
			values = append(values, text)
		}
	}
	return values
}

func callResult(result Result) *mcp.CallToolResult {
	output := &mcp.CallToolResult{IsError: result.IsError}
	for _, part := range result.Parts {
		switch part.Type {
		case "text":
			output.Content = append(output.Content, &mcp.TextContent{Text: part.Text})
		case "image_url":
			if part.ImageURL == nil {
				continue
			}
			mediaType, data, err := transcript.ParseDataURL(part.ImageURL.URL)
			decoded, decodeErr := base64.StdEncoding.DecodeString(data)
			if err != nil || decodeErr != nil || !strings.HasPrefix(mediaType, "image/") {
				output.Content = append(output.Content, &mcp.TextContent{Text: "[image " + part.ImageURL.URL + "]"})
				continue
			}
			output.Content = append(output.Content, &mcp.ImageContent{Data: decoded, MIMEType: mediaType})
		default:
			output.Content = append(output.Content, &mcp.TextContent{Text: "[" + part.Type + "]"})
		}
	}
	if len(output.Content) == 0 {
		output.Content = []mcp.Content{&mcp.TextContent{Text: ""}}
	}
	return output
}
