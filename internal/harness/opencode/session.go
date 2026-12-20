package opencode

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"

	"github.com/TheSlopMachine/llm-router-asterisk-bridge/internal/failure"
	"github.com/TheSlopMachine/llm-router-asterisk-bridge/internal/harness"
	"github.com/TheSlopMachine/llm-router-asterisk-bridge/internal/openai"
	"github.com/TheSlopMachine/llm-router-asterisk-bridge/internal/relay"
	"github.com/TheSlopMachine/llm-router-asterisk-bridge/internal/transcript"
)

// toolPrefix starts the name of every relay tool in OpenCode.
const toolPrefix = relay.ServerName + "_"

type session struct {
	server    *server
	sessionID string
	stream    io.ReadCloser
	events    chan harness.Event
	closeOnce sync.Once
}

// Start runs one server for the conversation and opens its session. The
// launch never resumes: see ResumeReference.
func (h *Harness) Start(ctx context.Context, launch harness.Launch) (harness.Session, error) {
	providerID, modelID := freeProvider, launch.Model
	if provider, name, found := strings.Cut(launch.Model, "/"); found {
		providerID, modelID = provider, name
	}
	if providerID != freeProvider {
		return nil, failure.New(failure.InvalidRequest, "the bridge serves the free %s models only, not %s", freeProvider, providerID)
	}
	current, err := h.startServer(ctx, launch.Home, launch.Scratch, configuration(launch.System, &launch.Relay, launch.ToolTimeout))
	if err != nil {
		return nil, err
	}
	stream, err := current.events(context.Background())
	if err != nil {
		current.Kill()
		return nil, failure.New(failure.Upstream, "%v", err)
	}
	reference := map[string]any{"providerID": providerID, "id": modelID}
	listed, err := current.catalog(ctx)
	if err != nil {
		stream.Close()
		current.Kill()
		return nil, err
	}
	found := false
	for _, entry := range listed {
		if entry.ProviderID != providerID || entry.ID != modelID {
			continue
		}
		found = true
		var variants []string
		for _, candidate := range entry.Variants {
			variants = append(variants, candidate.ID)
		}
		if chosen := variant(variants, launch.Effort); chosen != "" {
			reference["variant"] = chosen
		}
	}
	if !found {
		stream.Close()
		current.Kill()
		return nil, failure.New(failure.NotFound, "opencode has no model %s/%s", providerID, modelID)
	}
	var created struct {
		ID string `json:"id"`
	}
	if err := current.call(ctx, "POST", "/api/session", map[string]any{"agent": agentName, "model": reference}, &created); err != nil || created.ID == "" {
		stream.Close()
		current.Kill()
		if err == nil {
			err = fmt.Errorf("opencode created no session")
		}
		return nil, failure.New(failure.Upstream, "%v", err)
	}
	opened := &session{server: current, sessionID: created.ID, stream: stream, events: make(chan harness.Event, 256)}
	opened.events <- harness.Event{Kind: harness.Started, Session: created.ID}
	go opened.translate()
	return opened, nil
}

func (s *session) Send(parts []openai.ContentPart) error {
	prompt, err := promptBody(parts)
	if err != nil {
		return failure.New(failure.InvalidRequest, "%v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if err := s.server.call(ctx, "POST", "/api/session/"+s.sessionID+"/prompt", prompt, nil); err != nil {
		return failure.New(failure.Upstream, "%v", err)
	}
	return nil
}

// promptBody joins the text parts and attaches images and files as data
// URLs.
func promptBody(parts []openai.ContentPart) (map[string]any, error) {
	var texts []string
	files := []map[string]any{}
	for _, part := range parts {
		switch part.Type {
		case "text":
			if part.Text != "" {
				texts = append(texts, part.Text)
			}
		case "image_url":
			if part.ImageURL == nil || !strings.HasPrefix(part.ImageURL.URL, "data:") {
				return nil, fmt.Errorf("%w: OpenCode takes images as data: URLs", transcript.ErrUnsupported)
			}
			files = append(files, map[string]any{"uri": part.ImageURL.URL})
		case "file":
			if part.File == nil || !strings.HasPrefix(part.File.FileData, "data:") {
				return nil, fmt.Errorf("%w: OpenCode takes files as data: URLs", transcript.ErrUnsupported)
			}
			file := map[string]any{"uri": part.File.FileData}
			if part.File.Filename != "" {
				file["name"] = part.File.Filename
			}
			files = append(files, file)
		default:
			return nil, fmt.Errorf("%w: %s parts", transcript.ErrUnsupported, part.Type)
		}
	}
	body := map[string]any{"text": strings.Join(texts, "\n\n")}
	if len(files) > 0 {
		body["files"] = files
	}
	return body, nil
}

func (s *session) Events() <-chan harness.Event { return s.events }
func (s *session) Done() <-chan struct{}        { return s.server.done }
func (s *session) Failure() string              { return s.server.Failure() }

func (s *session) Close() {
	s.closeOnce.Do(func() { _ = s.stream.Close() })
	s.server.Kill()
}

func (s *session) Kill() { s.Close() }

// event is one OpenCode event.
type event struct {
	Type string `json:"type"`
	Data struct {
		SessionID          string          `json:"sessionID"`
		AssistantMessageID string          `json:"assistantMessageID"`
		ID                 string          `json:"id"`
		Name               string          `json:"name"`
		Delta              string          `json:"delta"`
		Text               string          `json:"text"`
		Finish             string          `json:"finish"`
		Tokens             *tokenUsage     `json:"tokens"`
		Error              *structured     `json:"error"`
		Reason             string          `json:"reason"`
		Input              json.RawMessage `json:"input"`
	} `json:"data"`
}

type tokenUsage struct {
	Input     float64 `json:"input"`
	Output    float64 `json:"output"`
	Reasoning float64 `json:"reasoning"`
	Cache     struct {
		Read  float64 `json:"read"`
		Write float64 `json:"write"`
	} `json:"cache"`
}

// structured is an OpenCode error.
type structured struct {
	Type         string `json:"type"`
	Message      string `json:"message"`
	Status       int    `json:"status"`
	RetryAfterMs int64  `json:"retryAfterMs"`
}

// turn is the state of one reply while it streams.
type turn struct {
	stepCalls   int
	arguments   map[string]string
	stopReason  string
	lastMessage string
}

func (s *session) translate() {
	defer close(s.events)
	scanner := bufio.NewScanner(s.stream)
	scanner.Buffer(make([]byte, 0, 1<<20), 64<<20)
	current := &turn{arguments: map[string]string{}}
	for scanner.Scan() {
		line, found := strings.CutPrefix(scanner.Text(), "data:")
		if !found {
			continue
		}
		var incoming event
		if json.Unmarshal([]byte(strings.TrimSpace(line)), &incoming) != nil || incoming.Data.SessionID != s.sessionID {
			continue
		}
		for _, translated := range current.handle(incoming) {
			s.events <- translated
		}
		if strings.HasPrefix(incoming.Type, "session.execution.") && incoming.Type != "session.execution.started" {
			current = &turn{arguments: map[string]string{}}
		}
	}
}

func (t *turn) handle(incoming event) []harness.Event {
	data := incoming.Data
	if data.AssistantMessageID != "" {
		t.lastMessage = data.AssistantMessageID
	}
	switch incoming.Type {
	case "session.text.delta":
		return []harness.Event{{Kind: harness.TextDelta, Text: data.Delta}}
	case "session.reasoning.delta":
		return []harness.Event{{Kind: harness.ReasoningDelta, Text: data.Delta}}
	case "session.tool.input.started":
		name, relayTool := strings.CutPrefix(data.Name, toolPrefix)
		if !relayTool && data.Name == listedTool {
			return nil
		}
		if !relayTool {
			return []harness.Event{harness.Fail(failure.New(failure.Upstream, "OpenCode offered the tool %s; the bridge allows relay tools only", data.Name))}
		}
		t.stepCalls++
		t.arguments[data.ID] = ""
		return []harness.Event{{Kind: harness.ToolStart, Call: harness.ToolCall{ID: data.ID, Tool: name}}}
	case "session.tool.input.delta":
		if _, known := t.arguments[data.ID]; !known || data.Delta == "" {
			return nil
		}
		t.arguments[data.ID] += data.Delta
		return []harness.Event{{Kind: harness.ToolArguments, Call: harness.ToolCall{ID: data.ID, Arguments: data.Delta}}}
	case "session.tool.input.ended":
		streamed, known := t.arguments[data.ID]
		if !known || data.Text == streamed {
			return nil
		}
		rest, extends := strings.CutPrefix(data.Text, streamed)
		if !extends {
			return []harness.Event{harness.Fail(failure.New(failure.Upstream, "OpenCode changed the arguments of tool call %s after streaming them", data.ID))}
		}
		t.arguments[data.ID] = data.Text
		return []harness.Event{{Kind: harness.ToolArguments, Call: harness.ToolCall{ID: data.ID, Arguments: rest}}}
	case "session.step.streamed":
		if t.stepCalls == 0 {
			return nil
		}
		t.stepCalls = 0
		t.arguments = map[string]string{}
		return []harness.Event{{Kind: harness.ToolsIssued}}
	case "session.step.ended":
		var events []harness.Event
		if data.Tokens != nil {
			events = append(events, harness.Event{Kind: harness.Usage, Tokens: harness.Tokens{
				Input:      int(data.Tokens.Input),
				CachedRead: int(data.Tokens.Cache.Read),
				CacheWrite: int(data.Tokens.Cache.Write),
				Output:     int(data.Tokens.Output + data.Tokens.Reasoning),
			}})
		}
		switch data.Finish {
		case "length":
			t.stopReason = "length"
		case "content-filter":
			t.stopReason = "content_filter"
		case "stop":
			t.stopReason = "stop"
		}
		return events
	case "session.step.failed", "session.execution.failed":
		return []harness.Event{harness.Fail(classify(data.Error))}
	case "session.execution.interrupted":
		return []harness.Event{harness.Fail(failure.New(failure.Upstream, "the OpenCode run was interrupted: %s", data.Reason))}
	case "session.execution.succeeded":
		reason := t.stopReason
		if reason == "" {
			reason = "stop"
		}
		return []harness.Event{{Kind: harness.TurnEnd, StopReason: reason, Position: t.lastMessage}}
	}
	return nil
}

// classify maps an OpenCode error to a bridge failure. The free limit is a
// rate limit until its retry time.
func classify(failed *structured) *failure.Error {
	if failed == nil {
		return failure.New(failure.Upstream, "the OpenCode run failed")
	}
	message := failed.Message
	if message == "" {
		message = failed.Type
	}
	switch {
	case failed.Type == "provider.free-limit" || failed.Status == 429:
		result := &failure.Error{Code: failure.RateLimit, Message: message, Window: "free"}
		if failed.RetryAfterMs > 0 {
			result.ResetAt = time.Now().Add(time.Duration(failed.RetryAfterMs) * time.Millisecond).Unix()
		}
		return result
	// The gateway answers a retired model with 410 even while the catalog
	// OpenCode loaded still lists it.
	case failed.Type == "provider.no-route" || failed.Status == 410:
		return failure.New(failure.NotFound, "%s", message)
	case failed.Status == 400 || failed.Status == 413:
		return failure.New(failure.InvalidRequest, "%s", message)
	case failed.Status == 503 || failed.Status == 529:
		return failure.New(failure.Overloaded, "%s", message)
	default:
		return failure.New(failure.Upstream, "%s", message)
	}
}
