// Package login runs `claude auth login` in a pseudo-terminal, as a web
// terminal would. The person opens the sign-in URL on claude.ai and types
// the code into the form; the code goes to Claude Code's own prompt.
// Claude Code exchanges it and stores the sign-in in the account's
// configuration directory. The bridge never reads or keeps the tokens and
// never logs the code.
package login

import (
	"context"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/creack/pty"

	"github.com/TheSlopMachine/llm-router-asterisk-bridge/internal/account"
	"github.com/TheSlopMachine/llm-router-asterisk-bridge/internal/claude"
	"github.com/TheSlopMachine/llm-router-asterisk-bridge/internal/failure"
)

// State is the progress of one sign-in.
type State string

// Sign-in states.
const (
	None         State = "none"
	AwaitingCode State = "awaiting_code"
	Succeeded    State = "succeeded"
	Failed       State = "failed"
)

// Status is what the dashboard shows for a sign-in.
type Status struct {
	State   State  `json:"state"`
	URL     string `json:"url,omitempty"`
	Message string `json:"message,omitempty"`
}

var (
	escapeSequence = regexp.MustCompile(`\x1b\[[0-9;?]*[ -/]*[@-~]|\x1b\][^\x07\x1b]*(\x07|\x1b\\)|\x1b[@-Z\\-_]`)
	signInURL      = regexp.MustCompile(`https://[^\s"'<>]*(oauth|authorize)[^\s"'<>]*`)
)

const (
	urlTimeout     = 45 * time.Second
	successTimeout = 90 * time.Second
	flowLifetime   = 15 * time.Minute
)

// Manager runs at most one sign-in per account.
type Manager struct {
	Binary   func() (string, error)
	Accounts account.Store

	mutex sync.Mutex
	flows map[string]*flow
}

type flow struct {
	command  *exec.Cmd
	terminal *os.File
	screen   *screen
	done     chan struct{}
	started  time.Time

	mutex  sync.Mutex
	status Status
}

// Start begins a sign-in and returns the URL to open.
func (m *Manager) Start(ctx context.Context, slot string) (Status, error) {
	binary, err := m.Binary()
	if err != nil {
		return Status{}, err
	}
	directory, err := m.Accounts.ConfigDir(slot)
	if err != nil {
		return Status{}, failure.New(failure.InvalidRequest, "%v", err)
	}
	m.Cancel(slot)
	command := exec.Command(binary, "auth", "login", "--claudeai")
	command.Dir = directory
	command.Env = append(claude.Options{ConfigDir: directory}.Environment(os.Environ()), "TERM=xterm-256color", "BROWSER=true")
	terminal, err := pty.StartWithSize(command, &pty.Winsize{Cols: 1000, Rows: 50})
	if err != nil {
		return Status{}, failure.New(failure.Upstream, "start claude auth login: %v", err)
	}
	current := &flow{command: command, terminal: terminal, screen: &screen{}, done: make(chan struct{}), started: time.Now()}
	go current.read()
	m.mutex.Lock()
	if m.flows == nil {
		m.flows = map[string]*flow{}
	}
	m.flows[slot] = current
	m.mutex.Unlock()

	deadline := time.Now().Add(urlTimeout)
	for time.Now().Before(deadline) {
		text := current.screen.text()
		if url := signInURL.FindString(text); url != "" {
			current.setStatus(Status{State: AwaitingCode, URL: url})
			return current.currentStatus(), nil
		}
		select {
		case <-current.done:
			m.Cancel(slot)
			return Status{}, failure.New(failure.Upstream, "claude auth login exited: %s", lastLines(current.screen.text(), 3))
		case <-ctx.Done():
			m.Cancel(slot)
			return Status{}, ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
	m.Cancel(slot)
	return Status{}, failure.New(failure.Upstream, "claude auth login showed no sign-in URL: %s", lastLines(current.screen.text(), 3))
}

// SubmitCode types the code into the waiting sign-in and waits for the
// result.
func (m *Manager) SubmitCode(ctx context.Context, slot, code string) (Status, error) {
	code = strings.TrimSpace(code)
	if code == "" || len(code) > 1024 || strings.IndexFunc(code, unicode.IsControl) >= 0 {
		return Status{}, failure.New(failure.InvalidRequest, "the code must be one line of printable text")
	}
	m.mutex.Lock()
	current := m.flows[slot]
	m.mutex.Unlock()
	if current == nil || current.currentStatus().State != AwaitingCode {
		return Status{}, failure.New(failure.NotFound, "no sign-in waits for a code on this account")
	}
	mark := current.screen.length()
	if _, err := current.terminal.Write([]byte(code + "\r")); err != nil {
		m.Cancel(slot)
		return Status{}, failure.New(failure.Upstream, "send the code: %v", err)
	}
	deadline := time.Now().Add(successTimeout)
	succeeded := false
	for !succeeded && time.Now().Before(deadline) {
		after := current.screen.since(mark)
		if strings.Contains(strings.ToLower(after), "login successful") {
			succeeded = true
			break
		}
		select {
		case <-current.done:
			deadline = time.Now()
		case <-ctx.Done():
			return current.currentStatus(), ctx.Err()
		case <-time.After(250 * time.Millisecond):
		}
	}
	if succeeded {
		// Claude Code waits for Enter after a successful sign-in.
		_, _ = current.terminal.Write([]byte("\r"))
		select {
		case <-current.done:
		case <-time.After(10 * time.Second):
		}
	}
	m.Cancel(slot)
	status := m.verify(ctx, slot, succeeded, strings.ReplaceAll(current.screen.since(mark), code, "[code]"))
	m.mutex.Lock()
	m.flows[slot] = &flow{status: status, done: closedChannel(), started: time.Now()}
	m.mutex.Unlock()
	return status, nil
}

func (m *Manager) verify(ctx context.Context, slot string, succeeded bool, screenText string) Status {
	binary, err := m.Binary()
	if err != nil {
		return Status{State: Failed, Message: err.Error()}
	}
	reported, err := m.Accounts.ReadStatus(ctx, binary, slot)
	switch {
	case err != nil:
		return Status{State: Failed, Message: "sign-in status unknown: " + err.Error()}
	case reported.LoggedIn && reported.AuthMethod == "claude.ai":
		return Status{State: Succeeded, Message: "signed in"}
	case reported.LoggedIn:
		return Status{State: Failed, Message: "signed in with " + reported.AuthMethod + ", not a Claude subscription"}
	case succeeded:
		return Status{State: Failed, Message: "Claude Code reported success but the account is not signed in"}
	default:
		return Status{State: Failed, Message: "sign-in failed: " + lastLines(screenText, 3)}
	}
}

// Status returns the sign-in state of an account.
func (m *Manager) Status(slot string) Status {
	m.mutex.Lock()
	defer m.mutex.Unlock()
	current := m.flows[slot]
	if current == nil || time.Since(current.started) > flowLifetime {
		return Status{State: None}
	}
	return current.currentStatus()
}

// Cancel stops the sign-in of an account.
func (m *Manager) Cancel(slot string) {
	m.mutex.Lock()
	current := m.flows[slot]
	delete(m.flows, slot)
	m.mutex.Unlock()
	if current == nil || current.command == nil {
		return
	}
	_ = current.command.Process.Kill()
	_ = current.terminal.Close()
	<-current.done
}

// Expire cancels sign-ins left waiting too long.
func (m *Manager) Expire() {
	m.mutex.Lock()
	var stale []string
	for slot, current := range m.flows {
		if time.Since(current.started) > flowLifetime {
			stale = append(stale, slot)
		}
	}
	m.mutex.Unlock()
	for _, slot := range stale {
		m.Cancel(slot)
	}
}

func (f *flow) read() {
	buffer := make([]byte, 4096)
	for {
		count, err := f.terminal.Read(buffer)
		if count > 0 {
			f.screen.write(buffer[:count])
		}
		if err != nil {
			break
		}
	}
	_ = f.command.Wait()
	close(f.done)
}

func (f *flow) setStatus(status Status) {
	f.mutex.Lock()
	defer f.mutex.Unlock()
	f.status = status
}

func (f *flow) currentStatus() Status {
	f.mutex.Lock()
	defer f.mutex.Unlock()
	return f.status
}

// screen keeps the terminal output as plain text.
type screen struct {
	mutex sync.Mutex
	raw   []byte
}

func (s *screen) write(data []byte) {
	s.mutex.Lock()
	defer s.mutex.Unlock()
	s.raw = append(s.raw, data...)
	if len(s.raw) > 1<<20 {
		s.raw = s.raw[len(s.raw)-(1<<20):]
	}
}

func (s *screen) length() int {
	s.mutex.Lock()
	defer s.mutex.Unlock()
	return len(s.raw)
}

func (s *screen) text() string { return s.since(0) }

func (s *screen) since(mark int) string {
	s.mutex.Lock()
	defer s.mutex.Unlock()
	if mark > len(s.raw) {
		mark = len(s.raw)
	}
	return Clean(string(s.raw[mark:]))
}

// Clean removes terminal escape sequences and carriage returns.
func Clean(text string) string {
	text = escapeSequence.ReplaceAllString(text, "")
	return strings.ReplaceAll(text, "\r", "")
}

func lastLines(text string, count int) string {
	var lines []string
	for _, line := range strings.Split(text, "\n") {
		if trimmed := strings.TrimSpace(line); trimmed != "" {
			lines = append(lines, trimmed)
		}
	}
	if len(lines) > count {
		lines = lines[len(lines)-count:]
	}
	if len(lines) == 0 {
		return "no output"
	}
	return strings.Join(lines, " | ")
}

func closedChannel() chan struct{} {
	channel := make(chan struct{})
	close(channel)
	return channel
}
