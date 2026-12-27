package codex

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/TheSlopMachine/llm-router-asterisk-bridge/internal/failure"
	"github.com/TheSlopMachine/llm-router-asterisk-bridge/internal/harness"
	"github.com/TheSlopMachine/llm-router-asterisk-bridge/internal/openai"
	"github.com/TheSlopMachine/llm-router-asterisk-bridge/internal/relay"
	"github.com/TheSlopMachine/llm-router-asterisk-bridge/internal/transcript"
)

// allowedItems are the thread items a bridge conversation may produce. Any
// other item is a built-in tool and fails the reply.
var allowedItems = map[string]bool{
	"userMessage": true, "agentMessage": true, "reasoning": true, "contextCompaction": true, "mcpToolCall": true,
}

// efforts maps a requested reasoning effort to the Codex value.
var efforts = map[string]string{
	"none": "none", "minimal": "minimal", "low": "low", "medium": "medium", "high": "high", "xhigh": "xhigh", "max": "xhigh",
}

type session struct {
	client   *client
	threadID string
	model    string
	effort   string
	events   chan harness.Event

	mutex      sync.Mutex
	rateLimits json.RawMessage
}

// Start runs one app server for the conversation and opens its thread: a
// fork of the recorded thread when the launch resumes, a new one otherwise.
func (h *Harness) Start(ctx context.Context, launch harness.Launch) (harness.Session, error) {
	if state, message := h.InstallState(); state != harness.Ready {
		return nil, failure.New(failure.NotReady, "%s", message)
	}
	current := &session{model: launch.Model, effort: efforts[strings.ToLower(launch.Effort)], events: make(chan harness.Event, 256)}
	settings := append(baseConfig(), relayConfig(launch.Relay, launch.ToolTimeout)...)
	started, err := startClient(ctx, h.Binary, arguments(settings), h.environment(launch.Home, relayTokenVariable+"="+launch.Relay.Secret), launch.WorkDir, current.answer)
	if err != nil {
		return nil, failure.New(failure.Upstream, "%v", err)
	}
	current.client = started
	thread := map[string]any{
		"model":            launch.Model,
		"cwd":              launch.WorkDir,
		"approvalPolicy":   "never",
		"sandbox":          "danger-full-access",
		"baseInstructions": launch.System,
	}
	method := "thread/start"
	if launch.Resume != "" {
		method = "thread/fork"
		thread["threadId"] = launch.Resume
		thread["lastTurnId"] = launch.ResumeAt
	} else {
		thread["ephemeral"] = false
	}
	var opened struct {
		Thread struct {
			ID string `json:"id"`
		} `json:"thread"`
	}
	if err := started.call(ctx, method, thread, &opened); err != nil || opened.Thread.ID == "" {
		started.Kill()
		if err == nil {
			err = fmt.Errorf("%s returned no thread", method)
		}
		return nil, classifyCall(err)
	}
	current.threadID = opened.Thread.ID
	current.events <- harness.Event{Kind: harness.Started, Session: current.threadID}
	go current.translate()
	return current, nil
}

// answer refuses every request of the app server. Approvals cannot come:
// the built-in tools are off. The model may still call request_user_input.
func (s *session) answer(method string, _ json.RawMessage) (any, *rpcError) {
	switch method {
	case "item/tool/requestUserInput":
		return map[string]any{"answers": map[string]any{}}, nil
	case "item/commandExecution/requestApproval", "item/fileChange/requestApproval":
		return map[string]any{"decision": "decline"}, nil
	case "mcpServer/elicitation/request":
		return map[string]any{"action": "decline"}, nil
	default:
		return refuse(method, nil)
	}
}

func (s *session) Send(parts []openai.ContentPart) error {
	input, err := inputItems(parts)
	if err != nil {
		return failure.New(failure.InvalidRequest, "%v", err)
	}
	turn := map[string]any{"threadId": s.threadID, "input": input, "model": s.model}
	if s.effort != "" {
		turn["effort"] = s.effort
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if err := s.client.call(ctx, "turn/start", turn, nil); err != nil {
		return classifyCall(err)
	}
	return nil
}

// inputItems converts user content to Codex input. Text files become text;
// Codex takes no other files.
func inputItems(parts []openai.ContentPart) ([]map[string]any, error) {
	var items []map[string]any
	for _, part := range parts {
		switch part.Type {
		case "text":
			if part.Text != "" {
				items = append(items, map[string]any{"type": "text", "text": part.Text})
			}
		case "image_url":
			if part.ImageURL == nil || part.ImageURL.URL == "" {
				return nil, fmt.Errorf("%w: image part without url", transcript.ErrUnsupported)
			}
			items = append(items, map[string]any{"type": "image", "url": part.ImageURL.URL})
		case "file":
			text, err := textFile(part.File)
			if err != nil {
				return nil, err
			}
			items = append(items, map[string]any{"type": "text", "text": text})
		default:
			return nil, fmt.Errorf("%w: %s parts", transcript.ErrUnsupported, part.Type)
		}
	}
	return items, nil
}

func textFile(file *openai.FilePart) (string, error) {
	if file == nil {
		return "", fmt.Errorf("%w: file part without data", transcript.ErrUnsupported)
	}
	mediaType, data, err := transcript.ParseDataURL(file.FileData)
	if err != nil {
		return "", err
	}
	if !strings.HasPrefix(mediaType, "text/") {
		return "", fmt.Errorf("%w: Codex takes text files only, not %s", transcript.ErrUnsupported, mediaType)
	}
	decoded, err := base64.StdEncoding.DecodeString(data)
	if err != nil {
		return "", fmt.Errorf("%w: file data is not base64", transcript.ErrUnsupported)
	}
	return fmt.Sprintf("<file name=%q>\n%s\n</file>", file.Filename, decoded), nil
}

func (s *session) Events() <-chan harness.Event { return s.events }
func (s *session) Done() <-chan struct{}        { return s.client.done }
func (s *session) Close()                       { s.client.Close() }
func (s *session) Kill()                        { s.client.Kill() }
func (s *session) Failure() string              { return s.client.Failure() }

// tokenBreakdown is one Codex token count. Input includes cached input.
type tokenBreakdown struct {
	InputTokens           int `json:"inputTokens"`
	CachedInputTokens     int `json:"cachedInputTokens"`
	CacheWriteInputTokens int `json:"cacheWriteInputTokens"`
	OutputTokens          int `json:"outputTokens"`
}

func (b tokenBreakdown) tokens() harness.Tokens {
	return harness.Tokens{
		Input:      b.InputTokens - b.CachedInputTokens - b.CacheWriteInputTokens,
		CachedRead: b.CachedInputTokens,
		CacheWrite: b.CacheWriteInputTokens,
		Output:     b.OutputTokens,
	}
}

func (b tokenBreakdown) minus(other tokenBreakdown) tokenBreakdown {
	return tokenBreakdown{
		InputTokens:           b.InputTokens - other.InputTokens,
		CachedInputTokens:     b.CachedInputTokens - other.CachedInputTokens,
		CacheWriteInputTokens: b.CacheWriteInputTokens - other.CacheWriteInputTokens,
		OutputTokens:          b.OutputTokens - other.OutputTokens,
	}
}

func (s *session) translate() {
	defer close(s.events)
	// total is the thread total after the last usage update. A forked
	// thread starts with an unknown total, so its first update counts the
	// last response alone.
	var total *tokenBreakdown
	for notification := range s.client.notifications {
		for _, event := range s.handle(notification, &total) {
			s.events <- event
		}
	}
}

func (s *session) handle(notification Notification, total **tokenBreakdown) []harness.Event {
	switch notification.Method {
	case "item/agentMessage/delta", "item/reasoning/summaryTextDelta", "item/reasoning/textDelta":
		var delta struct {
			Delta string `json:"delta"`
		}
		if json.Unmarshal(notification.Params, &delta) != nil || delta.Delta == "" {
			return nil
		}
		if notification.Method == "item/agentMessage/delta" {
			return []harness.Event{{Kind: harness.TextDelta, Text: delta.Delta}}
		}
		return []harness.Event{{Kind: harness.ReasoningDelta, Text: delta.Delta}}
	case "item/started":
		var started struct {
			Item struct {
				Type      string          `json:"type"`
				ID        string          `json:"id"`
				Server    string          `json:"server"`
				Tool      string          `json:"tool"`
				Arguments json.RawMessage `json:"arguments"`
			} `json:"item"`
		}
		if json.Unmarshal(notification.Params, &started) != nil {
			return nil
		}
		item := started.Item
		if !allowedItems[item.Type] {
			return []harness.Event{harness.Fail(failure.New(failure.Upstream, "Codex ran %s; the bridge allows relay tools only", item.Type))}
		}
		if item.Type != "mcpToolCall" {
			return nil
		}
		if item.Server != relay.ServerName {
			return []harness.Event{harness.Fail(failure.New(failure.Upstream, "Codex called %s on the MCP server %s; the bridge allows relay tools only", item.Tool, item.Server))}
		}
		arguments := string(item.Arguments)
		if arguments == "" || arguments == "null" {
			arguments = "{}"
		}
		return []harness.Event{
			{Kind: harness.ToolStart, Call: harness.ToolCall{ID: item.ID, Tool: item.Tool, Arguments: arguments}},
			{Kind: harness.ToolsIssued},
		}
	case "thread/tokenUsage/updated":
		var updated struct {
			TokenUsage struct {
				Last  tokenBreakdown `json:"last"`
				Total tokenBreakdown `json:"total"`
			} `json:"tokenUsage"`
		}
		if json.Unmarshal(notification.Params, &updated) != nil {
			return nil
		}
		counted := updated.TokenUsage.Last
		if *total != nil {
			counted = updated.TokenUsage.Total.minus(**total)
		}
		latest := updated.TokenUsage.Total
		*total = &latest
		return []harness.Event{{Kind: harness.Usage, Tokens: counted.tokens()}}
	case "account/rateLimits/updated":
		var updated struct {
			RateLimits json.RawMessage `json:"rateLimits"`
		}
		if json.Unmarshal(notification.Params, &updated) != nil {
			return nil
		}
		s.mutex.Lock()
		s.rateLimits = updated.RateLimits
		s.mutex.Unlock()
		if windows := limitWindows(updated.RateLimits); len(windows) > 0 {
			return []harness.Event{{Kind: harness.Limits, Windows: windows}}
		}
	case "turn/completed":
		var completed struct {
			Turn struct {
				ID     string     `json:"id"`
				Status string     `json:"status"`
				Error  *turnError `json:"error"`
			} `json:"turn"`
		}
		if json.Unmarshal(notification.Params, &completed) != nil {
			return []harness.Event{harness.Fail(failure.New(failure.Upstream, "Codex sent an unreadable turn/completed"))}
		}
		switch completed.Turn.Status {
		case "completed":
			return []harness.Event{{Kind: harness.TurnEnd, StopReason: "stop", Position: completed.Turn.ID}}
		case "failed":
			return []harness.Event{harness.Fail(s.classify(completed.Turn.Error))}
		default:
			return []harness.Event{harness.Fail(failure.New(failure.Upstream, "the Codex turn ended as %s", completed.Turn.Status))}
		}
	}
	return nil
}

// turnError is the error of a failed turn.
type turnError struct {
	Message        string          `json:"message"`
	CodexErrorInfo json.RawMessage `json:"codexErrorInfo"`
}

// classify maps a failed turn to a bridge failure.
func (s *session) classify(failed *turnError) *failure.Error {
	if failed == nil {
		return failure.New(failure.Upstream, "the Codex turn failed")
	}
	message := failed.Message
	if message == "" {
		message = "the Codex turn failed"
	}
	var kind string
	if json.Unmarshal(failed.CodexErrorInfo, &kind) != nil {
		var detail map[string]struct {
			HTTPStatusCode *int `json:"httpStatusCode"`
		}
		if json.Unmarshal(failed.CodexErrorInfo, &detail) == nil {
			for _, value := range detail {
				if value.HTTPStatusCode != nil {
					return s.byStatus(*value.HTTPStatusCode, message)
				}
			}
		}
		return failure.New(failure.Upstream, "%s", message)
	}
	switch kind {
	case "usageLimitExceeded", "rateLimitExceeded":
		return s.rateLimit(message)
	case "unauthorized":
		return failure.New(failure.NotSignedIn, "%s", message)
	case "apiKeySpendLimitExceeded", "projectSpendLimitExceeded", "organizationSpendLimitExceeded":
		return failure.New(failure.Billing, "%s", message)
	case "contextWindowExceeded", "badRequest", "modelNotFound", "sessionBudgetExceeded":
		return failure.New(failure.InvalidRequest, "%s", message)
	case "serverOverloaded", "policyCapacityUnavailable", "flexUnavailable":
		return failure.New(failure.Overloaded, "%s", message)
	default:
		return failure.New(failure.Upstream, "%s", message)
	}
}

func (s *session) byStatus(status int, message string) *failure.Error {
	switch {
	case status == 429:
		return s.rateLimit(message)
	case status == 401 || status == 403:
		return failure.New(failure.NotSignedIn, "%s", message)
	case status == 402:
		return failure.New(failure.Billing, "%s", message)
	case status == 503 || status == 529:
		return failure.New(failure.Overloaded, "%s", message)
	default:
		return failure.New(failure.Upstream, "%s", message)
	}
}

// rateLimit is a rate limit failure with the exhausted window and its reset
// time, from the last rate limit update or else a fresh read. Both stay
// empty when unknown.
func (s *session) rateLimit(message string) *failure.Error {
	s.mutex.Lock()
	raw := s.rateLimits
	s.mutex.Unlock()
	reset, window := exhausted(limitWindows(raw))
	if reset == 0 {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		var read struct {
			RateLimits json.RawMessage `json:"rateLimits"`
		}
		if s.client.call(ctx, "account/rateLimits/read", nil, &read) == nil {
			reset, window = exhausted(limitWindows(read.RateLimits))
		}
	}
	return &failure.Error{Code: failure.RateLimit, Message: message, ResetAt: reset, Window: window}
}

type rateLimitWindow struct {
	UsedPercent        float64 `json:"usedPercent"`
	WindowDurationMins *int    `json:"windowDurationMins"`
	ResetsAt           *int64  `json:"resetsAt"`
}

// limitWindows reads the primary and secondary windows of a rate limit
// snapshot.
func limitWindows(raw json.RawMessage) []harness.Window {
	var snapshot struct {
		Primary   *rateLimitWindow `json:"primary"`
		Secondary *rateLimitWindow `json:"secondary"`
	}
	if len(raw) == 0 || json.Unmarshal(raw, &snapshot) != nil {
		return nil
	}
	var windows []harness.Window
	for _, named := range []struct {
		name   string
		window *rateLimitWindow
	}{{"primary", snapshot.Primary}, {"secondary", snapshot.Secondary}} {
		if named.window == nil {
			continue
		}
		used := named.window.UsedPercent
		window := harness.Window{Name: named.name, UsedPercent: &used}
		if named.window.WindowDurationMins != nil {
			window.WindowMinutes = *named.window.WindowDurationMins
		}
		if named.window.ResetsAt != nil {
			window.ResetsAt = *named.window.ResetsAt
		}
		windows = append(windows, window)
	}
	return windows
}

// exhausted returns the latest reset among the full windows and the name
// of that window.
func exhausted(windows []harness.Window) (int64, string) {
	latest, name := int64(0), ""
	for _, window := range windows {
		if *window.UsedPercent >= 100 && window.ResetsAt > latest {
			latest, name = window.ResetsAt, window.Name
		}
	}
	return latest, name
}

// classifyCall maps a failed JSON-RPC call to a bridge failure.
func classifyCall(err error) *failure.Error {
	var known *failure.Error
	if errors.As(err, &known) {
		return known
	}
	var rejected *rpcError
	if errors.As(err, &rejected) {
		switch rejected.Code {
		case -32600, -32602:
			return failure.New(failure.InvalidRequest, "%s", rejected.Message)
		case -32001:
			return failure.New(failure.Overloaded, "%s", rejected.Message)
		}
	}
	return failure.New(failure.Upstream, "%v", err)
}
