// Package harness defines what the bridge needs from an agent CLI. Each
// subpackage adapts one CLI: claudecode, codex and opencode.
//
// A harness runs with its built-in tools off. The only tools the model sees
// come from the relay MCP server of the conversation.
package harness

import (
	"context"
	"errors"
	"time"

	"github.com/TheSlopMachine/llm-router-asterisk-bridge/internal/failure"
	"github.com/TheSlopMachine/llm-router-asterisk-bridge/internal/openai"
)

// ErrNoCode reports a code sent to a sign-in that takes none.
var ErrNoCode = errors.New("this sign-in takes no code")

// State is the install progress of the CLI.
type State string

// Install states.
const (
	Installing State = "installing"
	Ready      State = "ready"
	Failed     State = "failed"
)

// Harness is one agent CLI.
type Harness interface {
	// Name is the harness id: claude, codex or opencode.
	Name() string
	// Version is the CLI version the bridge runs.
	Version() string
	// Install prepares the CLI and returns when it is ready or ctx ends.
	Install(ctx context.Context)
	// InstallState reports the install progress and the failure message.
	InstallState() (State, string)
	// SignIn is false when accounts need no sign-in. Such accounts exist
	// as soon as a request names them.
	SignIn() bool
	// Status reads the sign-in of the account in home.
	Status(ctx context.Context, home string) (AccountStatus, error)
	// Login starts a sign-in for the account in home.
	Login(ctx context.Context, home string) (LoginFlow, error)
	// Logout signs the account in home out.
	Logout(ctx context.Context, home string) error
	// Models lists the models the CLI offers the account in home.
	Models(ctx context.Context, home string) ([]Model, error)
	// Start launches one conversation.
	Start(ctx context.Context, launch Launch) (Session, error)
	// ResumeReference names a recorded session for a launch in the target
	// account. False means the session cannot resume there.
	ResumeReference(recordedHome, targetHome string, position Position) (string, bool)
	// PruneSessions deletes the session records of an account older than
	// maxAge.
	PruneSessions(home string, maxAge time.Duration) (int, error)
	// ToolName is the name the model sees for a relay tool.
	ToolName(relayName string) string
}

// AccountStatus is the sign-in of one account.
type AccountStatus struct {
	// SignedIn is true when the account may serve requests.
	SignedIn  bool   `json:"signed_in"`
	Method    string `json:"method,omitempty"`
	Email     string `json:"email,omitempty"`
	Plan      string `json:"plan,omitempty"`
	ExpiresAt string `json:"expires_at,omitempty"`
}

// Login kinds.
const (
	// CodeLogin: the person opens the URL and pastes the code it shows.
	CodeLogin = "code"
	// DeviceLogin: the person opens the URL and types UserCode there. The
	// sign-in completes on its own.
	DeviceLogin = "device"
)

// LoginPrompt is what the person does to sign in.
type LoginPrompt struct {
	Kind     string `json:"kind"`
	URL      string `json:"url"`
	UserCode string `json:"user_code,omitempty"`
}

// LoginFlow is one running sign-in.
type LoginFlow interface {
	Prompt() LoginPrompt
	// Submit types the code into a code sign-in and waits for the outcome.
	// Device sign-ins return ErrNoCode.
	Submit(ctx context.Context, code string) error
	// Done closes when a device sign-in ends.
	Done() <-chan struct{}
	// Err is the outcome of an ended device sign-in.
	Err() error
	Close()
}

// Model is one model the CLI offers.
type Model struct {
	ID          string
	DisplayName string
	Description string
	// Efforts lists the reasoning effort levels, lowest first.
	Efforts       []string
	ContextWindow int
	MaxOutput     int
	// Input lists the input modalities: text, image, file.
	Input []string
}

// Position is a point in a recorded session that a later conversation can
// resume from.
type Position struct {
	// Session is the CLI session or thread id.
	Session string
	// Message is the last message or turn of the recorded reply.
	Message string
}

// Relay is the MCP endpoint of one conversation.
type Relay struct {
	URL    string
	Secret string
}

// Launch describes one conversation.
type Launch struct {
	// Home is the account directory.
	Home string
	// WorkDir is the shared working directory of every conversation.
	WorkDir string
	// Scratch is a directory of this conversation alone. The bridge
	// deletes it after the conversation.
	Scratch string
	Model   string
	// Effort is the reasoning effort the client asked for, as sent.
	Effort string
	// System is the system prompt of the conversation.
	System      string
	Relay       Relay
	ToolTimeout time.Duration
	// Resume is a ResumeReference result. Empty starts a new session.
	Resume   string
	ResumeAt string
}

// Session is one running conversation.
type Session interface {
	// Send starts a turn with this user content.
	Send(parts []openai.ContentPart) error
	// Events delivers the turn events. It closes when the session ends.
	Events() <-chan Event
	Done() <-chan struct{}
	// Close ends the session and waits for it.
	Close()
	// Kill stops the session at once.
	Kill()
	// Failure describes how the session ended.
	Failure() string
}

// EventKind names one kind of session event.
type EventKind int

// Event kinds.
const (
	// Started carries the session id once the CLI reports it.
	Started EventKind = iota
	// TextDelta and ReasoningDelta carry Text.
	TextDelta
	ReasoningDelta
	// ToolStart opens a tool call with Call.ID, Call.Tool and the first
	// part of Call.Arguments.
	ToolStart
	// ToolArguments continues the arguments of Call.ID.
	ToolArguments
	// ToolsIssued: every tool call of the reply is final. The reply stops
	// here until the client returns the results.
	ToolsIssued
	// Usage adds token counts.
	Usage
	// TurnEnd ends the reply with StopReason. Position names the reply
	// for a later resume.
	TurnEnd
	// TurnFailed ends the reply with Failure.
	TurnFailed
	// Limits carries the usage limit windows the CLI reported for the
	// account.
	Limits
)

// Window is one usage limit window of an account, as the CLI reports it.
type Window struct {
	// Name is the window id: primary or secondary for Codex, the rate
	// limit type for Claude Code, free for OpenCode.
	Name string `json:"name"`
	// Status is the state Claude Code reports: allowed, allowed_warning or
	// rejected. Other harnesses set rejected on a limit failure only.
	Status string `json:"status,omitempty"`
	// UsedPercent is the share of the window used, 0 to 100 (Codex).
	UsedPercent *float64 `json:"used_percent,omitempty"`
	// Utilization is the utilization Claude Code reports, as sent.
	Utilization *float64 `json:"utilization,omitempty"`
	// WindowMinutes is the window length (Codex).
	WindowMinutes int `json:"window_minutes,omitempty"`
	// ResetsAt is the Unix time the window resets, when known.
	ResetsAt int64 `json:"resets_at,omitempty"`
}

// Event is one session event.
type Event struct {
	Kind EventKind
	Text string
	// Session is the CLI session id of a Started event.
	Session string
	Call    ToolCall
	Tokens  Tokens
	// StopReason is stop, length or content_filter.
	StopReason string
	Position   string
	Failure    *failure.Error
	// Windows are the limit windows of a Limits event.
	Windows []Window
}

// ToolCall is one relay tool call of the model.
type ToolCall struct {
	ID string
	// Tool is the relay tool name.
	Tool      string
	Arguments string
}

// Tokens is one token count. Input excludes cached input.
type Tokens struct {
	Input      int
	CachedRead int
	CacheWrite int
	Output     int
}

// Add sums two counts.
func (t Tokens) Add(other Tokens) Tokens {
	return Tokens{
		Input:      t.Input + other.Input,
		CachedRead: t.CachedRead + other.CachedRead,
		CacheWrite: t.CacheWrite + other.CacheWrite,
		Output:     t.Output + other.Output,
	}
}

// Fail returns a TurnFailed event.
func Fail(err *failure.Error) Event { return Event{Kind: TurnFailed, Failure: err} }
