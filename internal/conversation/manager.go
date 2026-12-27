// Package conversation maps chat requests to harness sessions.
//
// A conversation is one harness session with its relay MCP server. It stays
// alive between requests. A request whose history ends where a live
// conversation stopped continues it on the hot path: the new user message
// goes to the session, or the tool results answer the waiting relay calls.
// Without a live match, a finished reply recorded in the index is resumed in
// a fork when the harness can. Anything else starts a fresh session with the
// history as text.
package conversation

import (
	"context"
	"crypto/rand"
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
	"github.com/TheSlopMachine/llm-router-asterisk-bridge/internal/failure"
	"github.com/TheSlopMachine/llm-router-asterisk-bridge/internal/harness"
	"github.com/TheSlopMachine/llm-router-asterisk-bridge/internal/limits"
	"github.com/TheSlopMachine/llm-router-asterisk-bridge/internal/openai"
	"github.com/TheSlopMachine/llm-router-asterisk-bridge/internal/relay"
	"github.com/TheSlopMachine/llm-router-asterisk-bridge/internal/transcript"
)

// bridgeInstructions open the system prompt of every session.
const bridgeInstructions = `You are answering an application through its API. Your replies go to the application as they are.
You have no tools of your own. The tools of the ` + relay.ServerName + ` MCP server belong to the application: call them when its instructions or the task need them, then continue with their results.
Never call built-in tools such as apply_patch or collaboration.* directly; always use the ` + relay.ServerName + ` MCP server's tools (for example mcp__` + relay.ServerName + `__* or ` + relay.ServerName + `_*).
A <reply_requirements> block in a user message applies to that reply only.`

// Config configures the manager.
type Config struct {
	// DataDir holds the working directories and the index.
	DataDir  string
	Accounts account.Store
	Harness  harness.Harness
	// RelayURL is the loopback base URL of the relay server.
	RelayURL          string
	MaxLivePerAccount int
	IdleTimeout       time.Duration
	ToolTimeout       time.Duration
	SessionMaxAge     time.Duration
	// AnonymizeTools replaces client tool names with neutral aliases by
	// default when a request does not specify anonymize_tools.
	AnonymizeTools bool
	// Limits receives the limit windows the sessions report.
	Limits *limits.Store
	Logger *slog.Logger
}

// Emit receives the chunks of one reply.
type Emit func(openai.Chunk) error

// Outcome names the account that served a request and the accounts that
// failed before it.
type Outcome struct {
	Account  string
	Failures []*failure.Error
}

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
	relayName string
	arguments string
}

type conversation struct {
	id             string
	account        string
	model          string
	effort         string
	anonymizeTools bool
	scratch        string
	session        harness.Session
	relay          *relay.Session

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
	if config.Limits == nil {
		return nil, errors.New("the manager needs a limits store")
	}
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
	request        *openai.ChatRequest
	system         string
	messages       []openai.Message
	hashes         []transcript.Hash
	last           int
	tail           []openai.Message
	tailKind       tailKind
	anonymizeTools bool
	requirements   replyRequirementsSpec
}

type tailKind int

const (
	userTail tailKind = iota
	toolTail
	mixedTail
)

// Complete serves one chat request. An account that fails with a failure
// of its own before the reply starts gives way to the next allowed account.
func (m *Manager) Complete(ctx context.Context, request *openai.ChatRequest, emit Emit) (Outcome, error) {
	current, err := newPlan(request, m.config.AnonymizeTools)
	if err != nil {
		return Outcome{}, err
	}
	outcome := Outcome{}
	excluded := map[string]bool{}
	for {
		selected, chosen, snapshot, err := m.acquire(current, excluded)
		if err != nil {
			if len(outcome.Failures) > 0 {
				return outcome, outcome.Failures[len(outcome.Failures)-1]
			}
			return outcome, err
		}
		outcome.Account = selected.account
		emitted := false
		err = m.run(ctx, selected, chosen, snapshot, current, func(chunk openai.Chunk) error {
			emitted = true
			return emit(chunk)
		})
		if err == nil {
			return outcome, nil
		}
		m.drop(selected)
		var known *failure.Error
		if !errors.As(err, &known) {
			return outcome, err
		}
		if known.Account == "" {
			known.Account = selected.account
		}
		m.config.Limits.RecordFailure(known.Account, known)
		if emitted || !known.Code.AccountScoped() {
			return outcome, known
		}
		m.config.Logger.Warn("account failed before the reply", "code", known.Code, "account", known.Account, "message", known.Message)
		outcome.Failures = append(outcome.Failures, known)
		excluded[selected.account] = true
	}
}

func newPlan(request *openai.ChatRequest, defaultAnonymizeTools bool) (*plan, error) {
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
	requirements, err := parseReplyRequirements(request)
	if err != nil {
		return nil, err
	}
	anonymizeTools := defaultAnonymizeTools
	if request.AnonymizeTools != nil {
		anonymizeTools = *request.AnonymizeTools
	}
	return &plan{
		request:        request,
		system:         system,
		messages:       messages,
		hashes:         hashes,
		last:           last,
		tail:           tail,
		tailKind:       classifyTail(tail),
		anonymizeTools: anonymizeTools,
		requirements:   requirements,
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
func (m *Manager) acquire(current *plan, excluded map[string]bool) (*conversation, mode, *Snapshot, error) {
	var slots []string
	allowed := map[string]bool{}
	for _, slot := range current.request.Accounts {
		if !excluded[slot] {
			slots = append(slots, slot)
			allowed[slot] = true
		}
	}
	if len(slots) == 0 {
		return nil, 0, nil, failure.New(failure.Busy, "no allowed account is left")
	}
	m.mutex.Lock()
	defer m.mutex.Unlock()
	if current.last >= 0 {
		head := current.hashes[current.last]
		for _, candidate := range m.live {
			if candidate.head != head || !allowed[candidate.account] || candidate.state == running || candidate.anonymizeTools != current.anonymizeTools {
				continue
			}
			if candidate.state == awaitingTools && current.tailKind == toolTail && covers(candidate.pending, current.tail) {
				candidate.state = running
				return candidate, answerTools, nil, nil
			}
			if candidate.state == idle && current.tailKind == userTail &&
				candidate.model == current.request.Model && candidate.effort == current.request.ReasoningEffort {
				candidate.state = running
				return candidate, continueTurn, nil, nil
			}
		}
	}
	var snapshot *Snapshot
	preferred := ""
	if current.last >= 0 && current.tailKind == userTail {
		if found, ok := m.index.Get(current.hashes[current.last]); ok && allowed[found.Account] && found.AnonymizeTools == current.anonymizeTools {
			snapshot = &found
			preferred = found.Account
		}
	}
	slot, err := m.pickAccount(slots, preferred)
	if err != nil {
		return nil, 0, nil, err
	}
	created := &conversation{
		id:             randomHex(16),
		account:        slot,
		model:          current.request.Model,
		effort:         current.request.ReasoningEffort,
		anonymizeTools: current.anonymizeTools,
		state:          running,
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

// pickAccount returns the first account with room for one more
// conversation, the preferred one first. A full account makes room by
// closing its oldest idle conversation. Called with the mutex held.
func (m *Manager) pickAccount(slots []string, preferred string) (string, error) {
	ordered := slots
	if preferred != "" {
		ordered = append([]string{preferred}, slots...)
	}
	missing := ""
	for _, slot := range ordered {
		if !m.accountReady(slot) {
			if missing == "" {
				missing = slot
			}
			continue
		}
		count := 0
		var oldestIdle, oldestWaiting *conversation
		for _, candidate := range m.live {
			if candidate.account != slot {
				continue
			}
			count++
			if candidate.state == idle && (oldestIdle == nil || candidate.lastUsed.Before(oldestIdle.lastUsed)) {
				oldestIdle = candidate
			}
			if candidate.state == awaitingTools && (oldestWaiting == nil || candidate.lastUsed.Before(oldestWaiting.lastUsed)) {
				oldestWaiting = candidate
			}
		}
		if count < m.config.MaxLivePerAccount {
			return slot, nil
		}
		if oldestIdle != nil {
			m.dropLocked(oldestIdle)
			return slot, nil
		}
		if oldestWaiting != nil {
			m.dropLocked(oldestWaiting)
			return slot, nil
		}
	}
	if missing != "" {
		return "", &failure.Error{Code: failure.NotSignedIn, Message: "the account has no sign-in", Account: missing}
	}
	return "", failure.New(failure.Busy, "every allowed account runs its maximum of conversations")
}

// accountReady reports whether a slot can serve. A harness without sign-in
// creates its accounts on first use.
func (m *Manager) accountReady(slot string) bool {
	if m.config.Accounts.Exists(slot) {
		return true
	}
	if m.config.Harness.SignIn() {
		return false
	}
	_, err := m.config.Accounts.Home(slot)
	return err == nil
}

func (m *Manager) run(ctx context.Context, selected *conversation, chosen mode, snapshot *Snapshot, current *plan, emit Emit) error {
	switch chosen {
	case continueTurn:
		if err := selected.relay.SetTools(current.request.Tools); err != nil {
			return failure.New(failure.InvalidRequest, "%v", err)
		}
		requirements := current.requirements.render(m.config.Harness, selected.relay)
		parts, err := transcript.TailParts(current.tail, requirements)
		if err != nil {
			return failure.New(failure.InvalidRequest, "%v", err)
		}
		if err := selected.session.Send(parts); err != nil {
			return asFailure(err)
		}
	case answerTools:
		if err := selected.relay.SetTools(current.request.Tools); err != nil {
			return failure.New(failure.InvalidRequest, "%v", err)
		}
		requirements := current.requirements.render(m.config.Harness, selected.relay)
		if err := m.deliverResults(selected, current, requirements); err != nil {
			return err
		}
	case resumeSnapshot, freshSession:
		if err := m.start(ctx, selected, snapshot, current); err != nil {
			return err
		}
	}
	return m.readSegment(ctx, selected, current, emit)
}

func (m *Manager) deliverResults(selected *conversation, current *plan, requirements string) error {
	for index, message := range current.tail {
		parts, err := message.Parts()
		if err != nil {
			return failure.New(failure.InvalidRequest, "%v", err)
		}
		if index == len(current.tail)-1 && requirements != "" {
			parts = append(parts, transcript.RequirementsPart(requirements))
		}
		call := selected.pending[message.ToolCallID]
		selected.relay.Deliver(message.ToolCallID, call.relayName, call.arguments, relay.Result{Parts: parts})
	}
	selected.pending = nil
	return nil
}

// start launches the session of a new conversation and sends its first
// turn.
func (m *Manager) start(ctx context.Context, selected *conversation, snapshot *Snapshot, current *plan) error {
	home, err := m.config.Accounts.Home(selected.account)
	if err != nil {
		return failure.New(failure.InvalidRequest, "%v", err)
	}
	workDir := filepath.Join(m.config.DataDir, "work")
	selected.scratch = filepath.Join(m.config.DataDir, "scratch", selected.id)
	for _, directory := range []string{workDir, selected.scratch} {
		if err := os.MkdirAll(directory, 0o700); err != nil {
			return failure.New(failure.Upstream, "create working directory: %v", err)
		}
	}
	var resume, resumeAt string
	if snapshot != nil {
		position := harness.Position{Session: snapshot.Session, Message: snapshot.Message}
		if reference, found := m.config.Harness.ResumeReference(m.config.Accounts.Path(snapshot.Account), home, position); found {
			resume = reference
			resumeAt = snapshot.Message
		}
	}
	relayOptions := []relay.SessionOption{relay.WithAnonymization(current.anonymizeTools)}
	if resume != "" && snapshot != nil && len(snapshot.ToolAliases) > 0 {
		relayOptions = append(relayOptions, relay.WithToolAliases(snapshot.ToolAliases))
	}
	selected.relay = m.relay.Open(selected.id, randomHex(32), relayOptions...)
	if err := selected.relay.SetTools(current.request.Tools); err != nil {
		return failure.New(failure.InvalidRequest, "%v", err)
	}
	launch := harness.Launch{
		Home:        home,
		WorkDir:     workDir,
		Scratch:     selected.scratch,
		Model:       current.request.Model,
		Effort:      current.request.ReasoningEffort,
		System:      systemPrompt(current.system),
		Relay:       selected.relay.Endpoint(m.config.RelayURL),
		ToolTimeout: m.config.ToolTimeout,
		Resume:      resume,
		ResumeAt:    resumeAt,
	}
	requirements := current.requirements.render(m.config.Harness, selected.relay)
	var parts []openai.ContentPart
	if launch.Resume != "" || current.last < 0 {
		parts, err = transcript.TailParts(current.tail, requirements)
	} else {
		var mapTool func(string) string
		if current.anonymizeTools {
			mapTool = selected.relay.RelayName
		}
		parts, err = transcript.FreshParts(current.messages[:current.last+1], current.tail, requirements, mapTool)
	}
	if err != nil {
		return failure.New(failure.InvalidRequest, "%v", err)
	}
	session, err := m.config.Harness.Start(ctx, launch)
	if err != nil {
		return asFailure(err)
	}
	selected.session = session
	if err := session.Send(parts); err != nil {
		return asFailure(err)
	}
	return nil
}

// systemPrompt joins the bridge instructions and the application's system
// prompt.
func systemPrompt(system string) string {
	if system == "" {
		return bridgeInstructions
	}
	return bridgeInstructions + "\n\nFollow these instructions from the application for this conversation:\n<application_instructions>\n" + system + "\n</application_instructions>"
}

// finishTools records a reply that stopped for tool calls.
func (m *Manager) finishTools(selected *conversation, current *plan, text string, calls []openai.ToolCall, relayNames map[string]string) error {
	head, err := transcript.Next(current.hashes[len(current.hashes)-1], transcript.AssistantMessage(text, calls))
	if err != nil {
		return failure.New(failure.Upstream, "%v", err)
	}
	selected.pending = map[string]pendingCall{}
	for _, call := range calls {
		selected.pending[call.ID] = pendingCall{relayName: relayNames[call.ID], arguments: call.Function.Arguments}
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
		snapshot := Snapshot{
			Account:        selected.account,
			Session:        selected.sessionID,
			Message:        selected.lastMessage,
			AnonymizeTools: selected.anonymizeTools,
			ToolAliases:    selected.relay.ToolAliases(),
		}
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
	session, scratch := selected.session, selected.scratch
	go func() {
		if session != nil {
			session.Kill()
		}
		if scratch != "" {
			if err := os.RemoveAll(scratch); err != nil {
				m.config.Logger.Warn("scratch directory not removed", "error", err)
			}
		}
	}()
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
	slots, err := m.config.Accounts.List()
	if err != nil {
		m.config.Logger.Warn("session prune failed", "error", err)
		return
	}
	removed := 0
	for _, slot := range slots {
		count, err := m.config.Harness.PruneSessions(m.config.Accounts.Path(slot), m.config.SessionMaxAge)
		if err != nil {
			m.config.Logger.Warn("session prune failed", "account", slot, "error", err)
		}
		removed += count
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

type replyRequirementsSpec struct {
	toolChoiceMode string
	toolName       string
	responseFormat string
}

// parseReplyRequirements validates tool_choice and response_format before a
// conversation is acquired.
func parseReplyRequirements(request *openai.ChatRequest) (replyRequirementsSpec, error) {
	var spec replyRequirementsSpec
	if len(request.ToolChoice) > 0 && string(request.ToolChoice) != "null" {
		var choice string
		if json.Unmarshal(request.ToolChoice, &choice) == nil {
			switch choice {
			case "none":
				spec.toolChoiceMode = "none"
			case "required", "any":
				spec.toolChoiceMode = "required"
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
				return spec, failure.New(failure.InvalidRequest, "tool_choice has an unknown shape")
			}
			name := named.Function.Name
			if name == "" {
				name = named.Name
			}
			switch {
			case name != "":
				spec.toolChoiceMode = "named"
				spec.toolName = name
			case named.Type == "none":
				spec.toolChoiceMode = "none"
			case named.Type == "any" || named.Type == "required":
				spec.toolChoiceMode = "required"
			}
		}
	}
	if format := request.ResponseFormat; format != nil {
		switch format.Type {
		case "json_object":
			spec.responseFormat = "Reply with one JSON object and nothing else: no prose, no code fence."
		case "json_schema":
			var wrapper struct {
				Schema json.RawMessage `json:"schema"`
			}
			schema := format.JSONSchema
			if json.Unmarshal(format.JSONSchema, &wrapper) == nil && len(wrapper.Schema) > 0 {
				schema = wrapper.Schema
			}
			spec.responseFormat = "Reply with one JSON value that matches this JSON Schema and nothing else: no prose, no code fence.\n" + string(schema)
		}
	}
	return spec, nil
}

// render turns tool_choice and response_format into rules for one reply using
// the conversation's relay tool mapping.
func (r replyRequirementsSpec) render(current harness.Harness, session *relay.Session) string {
	var lines []string
	switch r.toolChoiceMode {
	case "none":
		lines = append(lines, "Do not call any tool in this reply.")
	case "required":
		lines = append(lines, "Call at least one tool in this reply.")
	case "named":
		lines = append(lines, "Call the tool "+current.ToolName(session.RelayName(r.toolName))+" in this reply.")
	}
	if r.responseFormat != "" {
		lines = append(lines, r.responseFormat)
	}
	return strings.Join(lines, "\n")
}

// asFailure keeps a known failure and wraps any other error as upstream.
func asFailure(err error) *failure.Error {
	var known *failure.Error
	if errors.As(err, &known) {
		return known
	}
	return failure.New(failure.Upstream, "%v", err)
}

func randomHex(size int) string {
	buffer := make([]byte, size)
	if _, err := rand.Read(buffer); err != nil {
		panic(err)
	}
	return hex.EncodeToString(buffer)
}
