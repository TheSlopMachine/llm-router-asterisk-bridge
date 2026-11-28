// Package conversation maps chat requests to Claude Code sessions.
//
// A conversation is one Claude Code process with its relay MCP server. It
// stays alive between requests. A request whose history ends where a live
// conversation stopped continues it on the hot path: the new user message
// goes to the process input, or the tool results answer the waiting relay
// calls. Without a live match, a finished reply recorded in the index is
// resumed in a fork. Anything else starts a fresh session with the history
// as text.
package conversation

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/TheSlopMachine/llm-router-asterisk-bridge/internal/account"
	"github.com/TheSlopMachine/llm-router-asterisk-bridge/internal/claude"
	"github.com/TheSlopMachine/llm-router-asterisk-bridge/internal/failure"
	"github.com/TheSlopMachine/llm-router-asterisk-bridge/internal/openai"
	"github.com/TheSlopMachine/llm-router-asterisk-bridge/internal/relay"
	"github.com/TheSlopMachine/llm-router-asterisk-bridge/internal/transcript"
)

// bridgeInstructions open the appended system prompt of every session.
const bridgeInstructions = `You are answering an application through its API. Your replies go to the application as they are.
You have no tools of your own. Tools whose names start with mcp__router__ belong to the application: call them when its instructions or the task need them, then continue with their results.
A <reply_requirements> block in a user message applies to that reply only.`

// Process is a running Claude Code. claude.Process implements it.
type Process interface {
	Send(content []map[string]any) error
	Events() <-chan claude.Event
	Done() <-chan struct{}
	Close()
	Kill()
	Failure() string
}

// Starter launches a process.
type Starter func(ctx context.Context, options claude.Options) (Process, error)

// Config configures the manager.
type Config struct {
	// DataDir holds prompt files, the working directory and the index.
	DataDir  string
	Accounts account.Store
	// Binary returns the Claude Code path, or a NotReady failure while it
	// installs.
	Binary func() (string, error)
	// RelayURL is the loopback base URL of the relay server.
	RelayURL          string
	MaxLivePerAccount int
	IdleTimeout       time.Duration
	ToolTimeout       time.Duration
	SessionMaxAge     time.Duration
	Start             Starter
	Logger            *slog.Logger
}

// Emit receives the chunks of one reply.
type Emit func(openai.Chunk) error

type state int

const (
	idle state = iota
	running
	awaitingTools
)

type mode int

const (
	continueTurn mode = iota
	answerTools
	resumeSnapshot
	freshSession
)

type pendingCall struct {
	modelName string
	arguments string
}

type conversation struct {
	id      string
	account string
	model   string
	effort  string
	process Process
	session *relay.Session

	// Guarded by Manager.mutex.
	state    state
	head     transcript.Hash
	lastUsed time.Time

	// Owned by the request that runs the conversation.
	sessionID   string
	lastMessage string
	pending     map[string]pendingCall
}

// Manager owns every live conversation.
type Manager struct {
	config Config
	relay  *relay.Server
	index  *Index

	mutex sync.Mutex
	live  map[string]*conversation
}

// New returns a manager. The relay server must be the one RelayURL serves.
func New(config Config, relayServer *relay.Server) (*Manager, error) {
	index, err := OpenIndex(filepath.Join(config.DataDir, "index.jsonl"), config.SessionMaxAge)
	if err != nil {
		return nil, fmt.Errorf("open session index: %w", err)
	}
	if config.Logger == nil {
		config.Logger = slog.Default()
	}
	return &Manager{config: config, relay: relayServer, index: index, live: map[string]*conversation{}}, nil
}

type plan struct {
	request      *openai.ChatRequest
	system       string
	messages     []openai.Message
	hashes       []transcript.Hash
	last         int
	tail         []openai.Message
	tailKind     tailKind
	effort       string
	requirements string
}

type tailKind int

const (
	userTail tailKind = iota
	toolTail
	mixedTail
)

// Complete serves one chat request and returns the account that served it.
func (m *Manager) Complete(ctx context.Context, request *openai.ChatRequest, emit Emit) (string, error) {
	current, err := newPlan(request)
	if err != nil {
		return "", err
	}
	selected, chosen, snapshot, err := m.acquire(current)
	if err != nil {
		return "", err
	}
	err = m.run(ctx, selected, chosen, snapshot, current, emit)
	if err != nil {
		var known *failure.Error
		if errors.As(err, &known) && known.Account == "" {
			known.Account = selected.account
		}
		m.drop(selected)
	}
	return selected.account, err
}

func newPlan(request *openai.ChatRequest) (*plan, error) {
	if request.Model == "" {
		return nil, failure.New(failure.InvalidRequest, "model is required")
	}
	if len(request.Accounts) == 0 {
		return nil, failure.New(failure.InvalidRequest, "accounts must list at least one account")
	}
	system, messages, err := transcript.Split(request.Messages)
	if err != nil {
		return nil, failure.New(failure.InvalidRequest, "%v", err)
	}
	hashes, err := transcript.Prefixes(transcript.Seed(system), messages)
	if err != nil {
		return nil, failure.New(failure.InvalidRequest, "%v", err)
	}
	last := -1
	for index, message := range messages {
		if message.Role == "assistant" {
			last = index
		}
	}
	tail := messages[last+1:]
	if len(tail) == 0 {
		return nil, failure.New(failure.InvalidRequest, "the conversation must end with a user or tool message")
	}
	requirements, err := replyRequirements(request)
	if err != nil {
		return nil, err
	}
	return &plan{
		request:      request,
		system:       system,
		messages:     messages,
		hashes:       hashes,
		last:         last,
		tail:         tail,
		tailKind:     classifyTail(tail),
		effort:       normalizeEffort(request.ReasoningEffort),
		requirements: requirements,
	}, nil
}

func classifyTail(tail []openai.Message) tailKind {
	tools, others := 0, 0
	for _, message := range tail {
		if message.Role == "tool" {
			if others > 0 {
				return mixedTail
			}
			tools++
			continue
		}
		others++
	}
	switch {
	case tools == 0:
		return userTail
	case others == 0:
		return toolTail
	default:
		return mixedTail
	}
}

// acquire picks the conversation that serves the plan and marks it running.
func (m *Manager) acquire(current *plan) (*conversation, mode, *Snapshot, error) {
	allowed := map[string]bool{}
	for _, slot := range current.request.Accounts {
		allowed[slot] = true
	}
	m.mutex.Lock()
	defer m.mutex.Unlock()
	if current.last >= 0 {
		head := current.hashes[current.last]
		for _, candidate := range m.live {
			if candidate.head != head || !allowed[candidate.account] || candidate.state == running {
				continue
			}
			if candidate.state == awaitingTools && current.tailKind == toolTail && covers(candidate.pending, current.tail) {
				candidate.state = running
				return candidate, answerTools, nil, nil
			}
			if candidate.state == idle && current.tailKind == userTail &&
				candidate.model == current.request.Model && candidate.effort == current.effort {
				candidate.state = running
				return candidate, continueTurn, nil, nil
			}
		}
	}
	var snapshot *Snapshot
	preferred := ""
	if current.last >= 0 && current.tailKind == userTail {
		if found, ok := m.index.Get(current.hashes[current.last]); ok {
			snapshot = &found
			preferred = found.Account
		}
	}
	slot, err := m.pickAccount(current.request.Accounts, preferred)
	if err != nil {
		return nil, 0, nil, err
	}
	created := &conversation{
		id:      randomHex(16),
		account: slot,
		model:   current.request.Model,
		effort:  current.effort,
		state:   running,
	}
	m.live[created.id] = created
	if snapshot != nil {
		return created, resumeSnapshot, snapshot, nil
	}
	return created, freshSession, nil, nil
}

func covers(pending map[string]pendingCall, tail []openai.Message) bool {
	if len(pending) != len(tail) {
		return false
	}
	seen := map[string]bool{}
	for _, message := range tail {
		if _, found := pending[message.ToolCallID]; !found || seen[message.ToolCallID] {
			return false
		}
		seen[message.ToolCallID] = true
	}
	return true
}

// pickAccount returns the first allowed account with room for one more
// conversation. A full account makes room by closing its oldest idle
// conversation. Called with the mutex held.
func (m *Manager) pickAccount(slots []string, preferred string) (string, error) {
	ordered := slots
	if preferred != "" {
		ordered = append([]string{preferred}, slots...)
	}
	missing := ""
	for _, slot := range ordered {
		if slot == preferred && preferred != "" && !contains(slots, slot) {
			continue
		}
		if !m.config.Accounts.Exists(slot) {
			if missing == "" {
				missing = slot
			}
			continue
		}
		count := 0
		var oldest *conversation
		for _, candidate := range m.live {
			if candidate.account != slot {
				continue
			}
			count++
			if candidate.state == idle && (oldest == nil || candidate.lastUsed.Before(oldest.lastUsed)) {
				oldest = candidate
			}
		}
		if count < m.config.MaxLivePerAccount {
			return slot, nil
		}
		if oldest != nil {
			m.dropLocked(oldest)
			return slot, nil
		}
	}
	if missing != "" {
		return "", &failure.Error{Code: failure.NotSignedIn, Message: "the account has no sign-in", Account: missing}
	}
	return "", failure.New(failure.Busy, "every allowed account runs its maximum of conversations")
}

func contains(slots []string, slot string) bool {
	for _, candidate := range slots {
		if candidate == slot {
			return true
		}
	}
	return false
}

func (m *Manager) run(ctx context.Context, selected *conversation, chosen mode, snapshot *Snapshot, current *plan, emit Emit) error {
	switch chosen {
	case continueTurn:
		if err := selected.session.SetTools(current.request.Tools); err != nil {
			return failure.New(failure.InvalidRequest, "%v", err)
		}
		blocks, err := transcript.TailBlocks(current.tail, current.requirements)
		if err != nil {
			return failure.New(failure.InvalidRequest, "%v", err)
		}
		if err := selected.process.Send(blocks); err != nil {
			return failure.New(failure.Upstream, "%v", err)
		}
	case answerTools:
		if err := selected.session.SetTools(current.request.Tools); err != nil {
			return failure.New(failure.InvalidRequest, "%v", err)
		}
		if err := m.deliverResults(selected, current); err != nil {
			return err
		}
	case resumeSnapshot, freshSession:
		if err := m.start(ctx, selected, snapshot, current); err != nil {
			return err
		}
	}
	return m.readSegment(ctx, selected, current, emit)
}

func (m *Manager) deliverResults(selected *conversation, current *plan) error {
	for index, message := range current.tail {
		parts, err := message.Parts()
		if err != nil {
			return failure.New(failure.InvalidRequest, "%v", err)
		}
		if index == len(current.tail)-1 && current.requirements != "" {
			parts = append(parts, openai.ContentPart{Type: "text", Text: "<reply_requirements>\n" + current.requirements + "\n</reply_requirements>"})
		}
		call := selected.pending[message.ToolCallID]
		selected.session.Deliver(message.ToolCallID, call.modelName, call.arguments, relay.Result{Parts: parts})
	}
	selected.pending = nil
	return nil
}

// start launches the process of a new conversation and sends its first
// turn.
func (m *Manager) start(ctx context.Context, selected *conversation, snapshot *Snapshot, current *plan) error {
	binary, err := m.config.Binary()
	if err != nil {
		return err
	}
	configDir, err := m.config.Accounts.ConfigDir(selected.account)
	if err != nil {
		return failure.New(failure.InvalidRequest, "%v", err)
	}
	workDir := filepath.Join(m.config.DataDir, "work")
	if err := os.MkdirAll(workDir, 0o700); err != nil {
		return failure.New(failure.Upstream, "create working directory: %v", err)
	}
	promptFile, err := m.promptFile(current.system)
	if err != nil {
		return failure.New(failure.Upstream, "write system prompt: %v", err)
	}
	selected.session = m.relay.Open(selected.id, randomHex(32))
	if err := selected.session.SetTools(current.request.Tools); err != nil {
		return failure.New(failure.InvalidRequest, "%v", err)
	}
	options := claude.Options{
		Binary:                 binary,
		ConfigDir:              configDir,
		WorkDir:                workDir,
		Model:                  current.request.Model,
		Effort:                 current.effort,
		AppendSystemPromptFile: promptFile,
		MCPConfig:              selected.session.Config(m.config.RelayURL),
		ToolTimeout:            m.config.ToolTimeout,
	}
	// A snapshot resumes by session id in its own account and by
	// transcript path from another one. A pruned transcript starts fresh.
	if snapshot != nil {
		if path, found := m.config.Accounts.SessionFile(snapshot.Account, snapshot.Session); found {
			options.Resume = snapshot.Session
			if snapshot.Account != selected.account {
				options.Resume = path
			}
			options.ResumeAt = snapshot.Message
		}
	}
	var blocks []transcript.Block
	if options.Resume == "" {
		options.SessionID = newUUID()
	}
	if options.Resume != "" || current.last < 0 {
		blocks, err = transcript.TailBlocks(current.tail, current.requirements)
	} else {
		blocks, err = transcript.Fresh(current.messages[:current.last+1], current.tail, current.requirements)
	}
	if err != nil {
		return failure.New(failure.InvalidRequest, "%v", err)
	}
	process, err := m.config.Start(ctx, options)
	if err != nil {
		return failure.New(failure.Upstream, "%v", err)
	}
	selected.process = process
	if err := process.Send(blocks); err != nil {
		return failure.New(failure.Upstream, "%v", err)
	}
	return nil
}

// promptFile writes the appended system prompt once per distinct text.
func (m *Manager) promptFile(system string) (string, error) {
	text := bridgeInstructions
	if system != "" {
		text += "\n\nFollow these instructions from the application for this conversation:\n<application_instructions>\n" + system + "\n</application_instructions>"
	}
	sum := sha256.Sum256([]byte(text))
	path := filepath.Join(m.config.DataDir, "prompts", hex.EncodeToString(sum[:])+".txt")
	if _, err := os.Stat(path); err == nil {
		return path, nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return "", err
	}
	temporary := path + "." + randomHex(4)
	if err := os.WriteFile(temporary, []byte(text), 0o600); err != nil {
		return "", err
	}
	return path, os.Rename(temporary, path)
}

// finishTools records a reply that stopped for tool calls.
func (m *Manager) finishTools(selected *conversation, current *plan, text string, calls []openai.ToolCall, modelNames map[string]string) error {
	head, err := transcript.Next(current.hashes[len(current.hashes)-1], transcript.AssistantMessage(text, calls))
	if err != nil {
		return failure.New(failure.Upstream, "%v", err)
	}
	selected.pending = map[string]pendingCall{}
	for _, call := range calls {
		selected.pending[call.ID] = pendingCall{modelName: modelNames[call.ID], arguments: call.Function.Arguments}
	}
	m.mutex.Lock()
	selected.head = head
	selected.state = awaitingTools
	selected.lastUsed = time.Now()
	m.mutex.Unlock()
	return nil
}

// finishTurn records a finished reply and stores it in the index.
func (m *Manager) finishTurn(selected *conversation, current *plan, text string) error {
	head, err := transcript.Next(current.hashes[len(current.hashes)-1], transcript.AssistantMessage(text, nil))
	if err != nil {
		return failure.New(failure.Upstream, "%v", err)
	}
	if selected.sessionID != "" && selected.lastMessage != "" {
		snapshot := Snapshot{Account: selected.account, Session: selected.sessionID, Message: selected.lastMessage}
		if err := m.index.Put(head, snapshot); err != nil {
			m.config.Logger.Warn("session index write failed", "error", err)
		}
	}
	m.mutex.Lock()
	selected.head = head
	selected.state = idle
	selected.lastUsed = time.Now()
	m.mutex.Unlock()
	return nil
}

func (m *Manager) drop(selected *conversation) {
	m.mutex.Lock()
	defer m.mutex.Unlock()
	m.dropLocked(selected)
}

func (m *Manager) dropLocked(selected *conversation) {
	delete(m.live, selected.id)
	m.relay.Close(selected.id)
	if selected.process != nil {
		go selected.process.Kill()
	}
}

// Run closes idle conversations, abandoned tool waits and old sessions
// until ctx ends.
func (m *Manager) Run(ctx context.Context) {
	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()
	lastPrune := time.Time{}
	for {
		select {
		case <-ctx.Done():
			m.closeAll()
			return
		case now := <-ticker.C:
			m.expire(now)
			if now.Sub(lastPrune) > time.Hour {
				lastPrune = now
				m.prune()
			}
		}
	}
}

func (m *Manager) expire(now time.Time) {
	m.mutex.Lock()
	defer m.mutex.Unlock()
	for _, candidate := range m.live {
		switch {
		case candidate.state == idle && now.Sub(candidate.lastUsed) > m.config.IdleTimeout,
			candidate.state == awaitingTools && now.Sub(candidate.lastUsed) > m.config.ToolTimeout:
			m.dropLocked(candidate)
		}
	}
}

func (m *Manager) prune() {
	if err := m.index.Prune(); err != nil {
		m.config.Logger.Warn("session index prune failed", "error", err)
	}
	removed, err := m.config.Accounts.PruneSessions(m.config.SessionMaxAge)
	if err != nil {
		m.config.Logger.Warn("session prune failed", "error", err)
		return
	}
	if removed > 0 {
		m.config.Logger.Info("old sessions removed", "count", removed)
	}
}

func (m *Manager) closeAll() {
	m.mutex.Lock()
	defer m.mutex.Unlock()
	for _, candidate := range m.live {
		m.dropLocked(candidate)
	}
}

// Live returns the number of live conversations per account.
func (m *Manager) Live() map[string]int {
	m.mutex.Lock()
	defer m.mutex.Unlock()
	counts := map[string]int{}
	for _, candidate := range m.live {
		counts[candidate.account]++
	}
	return counts
}

// CloseAccount closes every conversation of an account.
func (m *Manager) CloseAccount(slot string) {
	m.mutex.Lock()
	defer m.mutex.Unlock()
	for _, candidate := range m.live {
		if candidate.account == slot {
			m.dropLocked(candidate)
		}
	}
}

func normalizeEffort(effort string) string {
	switch strings.ToLower(effort) {
	case "none", "minimal", "low":
		return "low"
	case "medium", "high", "xhigh", "max":
		return strings.ToLower(effort)
	default:
		return ""
	}
}

// replyRequirements turns tool_choice and response_format into rules for
// one reply. Claude Code has no switch that forces either.
func replyRequirements(request *openai.ChatRequest) (string, error) {
	var lines []string
	if len(request.ToolChoice) > 0 && string(request.ToolChoice) != "null" {
		var choice string
		if json.Unmarshal(request.ToolChoice, &choice) == nil {
			switch choice {
			case "none":
				lines = append(lines, "Do not call any tool in this reply.")
			case "required", "any":
				lines = append(lines, "Call at least one tool in this reply.")
			}
		} else {
			var named struct {
				Type     string `json:"type"`
				Name     string `json:"name"`
				Function struct {
					Name string `json:"name"`
				} `json:"function"`
			}
			if err := json.Unmarshal(request.ToolChoice, &named); err != nil {
				return "", failure.New(failure.InvalidRequest, "tool_choice has an unknown shape")
			}
			name := named.Function.Name
			if name == "" {
				name = named.Name
			}
			switch {
			case name != "":
				lines = append(lines, "Call the tool "+claude.ToolPrefix+relay.RelayName(name)+" in this reply.")
			case named.Type == "none":
				lines = append(lines, "Do not call any tool in this reply.")
			case named.Type == "any" || named.Type == "required":
				lines = append(lines, "Call at least one tool in this reply.")
			}
		}
	}
	if format := request.ResponseFormat; format != nil {
		switch format.Type {
		case "json_object":
			lines = append(lines, "Reply with one JSON object and nothing else: no prose, no code fence.")
		case "json_schema":
			var wrapper struct {
				Schema json.RawMessage `json:"schema"`
			}
			schema := format.JSONSchema
			if json.Unmarshal(format.JSONSchema, &wrapper) == nil && len(wrapper.Schema) > 0 {
				schema = wrapper.Schema
			}
			lines = append(lines, "Reply with one JSON value that matches this JSON Schema and nothing else: no prose, no code fence.\n"+string(schema))
		}
	}
	return strings.Join(lines, "\n"), nil
}

func randomHex(size int) string {
	buffer := make([]byte, size)
	if _, err := rand.Read(buffer); err != nil {
		panic(err)
	}
	return hex.EncodeToString(buffer)
}

func newUUID() string {
	buffer := make([]byte, 16)
	if _, err := rand.Read(buffer); err != nil {
		panic(err)
	}
	buffer[6] = buffer[6]&0x0f | 0x40
	buffer[8] = buffer[8]&0x3f | 0x80
	encoded := hex.EncodeToString(buffer)
	return encoded[0:8] + "-" + encoded[8:12] + "-" + encoded[12:16] + "-" + encoded[16:20] + "-" + encoded[20:]
}
