package claudecode

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/creack/pty"

	"github.com/TheSlopMachine/llm-router-asterisk-bridge/internal/failure"
	"github.com/TheSlopMachine/llm-router-asterisk-bridge/internal/harness"
)

// A sign-in runs `claude auth login` in a pseudo-terminal, as a web terminal
// would. The person opens the sign-in URL on claude.ai and types the code
// into the form; the code goes to Claude Code's own prompt. Claude Code
// exchanges it and stores the sign-in in the account's configuration
// directory. The bridge never reads or keeps the tokens and never logs the
// code.

var (
	escapeSequence = regexp.MustCompile(`\x1b\[[0-9;?]*[ -/]*[@-~]|\x1b\][^\x07\x1b]*(\x07|\x1b\\)|\x1b[@-Z\\-_]`)
	signInURL      = regexp.MustCompile(`https://[^\s"'<>]*(oauth|authorize)[^\s"'<>]*`)
)

const (
	urlTimeout     = 45 * time.Second
	successTimeout = 90 * time.Second
)

// codeFlow is one `claude auth login` waiting for the code.
type codeFlow struct {
	command  *exec.Cmd
	terminal *os.File
	screen   *screen
	done     chan struct{}
	url      string
	close    sync.Once
}

func startLogin(ctx context.Context, binary, home string) (*codeFlow, error) {
	command := exec.Command(binary, "auth", "login", "--claudeai")
	command.Dir = home
	command.Env = append(Options{ConfigDir: home}.Environment(os.Environ()), "TERM=xterm-256color", "BROWSER=true")
	terminal, err := pty.StartWithSize(command, &pty.Winsize{Cols: 1000, Rows: 50})
	if err != nil {
		return nil, failure.New(failure.Upstream, "start claude auth login: %v", err)
	}
	flow := &codeFlow{command: command, terminal: terminal, screen: &screen{}, done: make(chan struct{})}
	go flow.read()
	deadline := time.Now().Add(urlTimeout)
	for time.Now().Before(deadline) {
		if url := signInURL.FindString(flow.screen.text()); url != "" {
			flow.url = url
			return flow, nil
		}
		select {
		case <-flow.done:
			flow.Close()
			return nil, failure.New(failure.Upstream, "claude auth login exited: %s", lastLines(flow.screen.text(), 3))
		case <-ctx.Done():
			flow.Close()
			return nil, ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
	flow.Close()
	return nil, failure.New(failure.Upstream, "claude auth login showed no sign-in URL: %s", lastLines(flow.screen.text(), 3))
}

func (f *codeFlow) Prompt() harness.LoginPrompt {
	return harness.LoginPrompt{Kind: harness.CodeLogin, URL: f.url}
}

// Submit types the code and waits until Claude Code reports success or
// exits.
func (f *codeFlow) Submit(ctx context.Context, code string) error {
	mark := f.screen.length()
	if _, err := f.terminal.Write([]byte(code + "\r")); err != nil {
		return failure.New(failure.Upstream, "send the code: %v", err)
	}
	deadline := time.Now().Add(successTimeout)
	for time.Now().Before(deadline) {
		if strings.Contains(strings.ToLower(f.screen.since(mark)), "login successful") {
			// Claude Code waits for Enter after a successful sign-in.
			_, _ = f.terminal.Write([]byte("\r"))
			select {
			case <-f.done:
			case <-time.After(10 * time.Second):
			}
			return nil
		}
		select {
		case <-f.done:
			return errors.New("sign-in failed: " + lastLines(strings.ReplaceAll(f.screen.since(mark), code, "[code]"), 3))
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(250 * time.Millisecond):
		}
	}
	return errors.New("Claude Code reported no result for the code")
}

// Done never closes on its own: a code sign-in ends with Submit.
func (f *codeFlow) Done() <-chan struct{} { return nil }

func (f *codeFlow) Err() error { return nil }

func (f *codeFlow) Close() {
	f.close.Do(func() {
		_ = f.command.Process.Kill()
		_ = f.terminal.Close()
		<-f.done
	})
}

func (f *codeFlow) read() {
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
