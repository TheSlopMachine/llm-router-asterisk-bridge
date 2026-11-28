package claude

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"
)

// RelayServer is the MCP server name Claude Code sees. Its tools reach the
// model as mcp__router__<name>.
const RelayServer = "router"

// ToolPrefix starts the name of every relay tool as the model sees it.
const ToolPrefix = "mcp__" + RelayServer + "__"

// maxLine bounds one stream-json line. Replies with large tool arguments
// stay below it.
const maxLine = 64 << 20

// ErrClosed reports a write to a process that already ended.
var ErrClosed = errors.New("claude process ended")

// Options describe one Claude Code launch.
type Options struct {
	Binary    string
	ConfigDir string
	WorkDir   string
	Model     string
	Effort    string
	// AppendSystemPromptFile adds text after the Claude Code system prompt.
	AppendSystemPromptFile string
	// MCPConfig is the JSON of the relay server.
	MCPConfig string
	// SessionID starts a new session with this id.
	SessionID string
	// Resume continues a session id or a transcript path in a fork.
	Resume string
	// ResumeAt keeps the resumed transcript up to this message uuid.
	ResumeAt string
	// ToolTimeout bounds one relay tool call, the time a client may take to
	// return a tool result.
	ToolTimeout time.Duration
	// NonessentialTraffic keeps the traffic Claude Code calls nonessential.
	// It carries the account's model configuration: without it the model
	// list holds only the built-in defaults.
	NonessentialTraffic bool
}

// Arguments returns the command line. Built-in tools, slash commands, other
// MCP servers and settings files stay off: the only tools are the relay
// tools.
func (o Options) Arguments() []string {
	arguments := []string{
		"-p",
		"--input-format", "stream-json",
		"--output-format", "stream-json",
		"--verbose",
		"--include-partial-messages",
		"--tools", "",
		"--restricted",
		"--strict-mcp-config",
		"--disable-slash-commands",
		"--permission-prompts", "none",
		"--exclude-dynamic-system-prompt-sections",
	}
	if o.Model != "" {
		arguments = append(arguments, "--model", o.Model)
	}
	if o.MCPConfig != "" {
		arguments = append(arguments, "--mcp-config", o.MCPConfig, "--allowedTools", "mcp__"+RelayServer)
	}
	if o.Effort != "" {
		arguments = append(arguments, "--effort", o.Effort)
	}
	if o.AppendSystemPromptFile != "" {
		arguments = append(arguments, "--append-system-prompt-file", o.AppendSystemPromptFile)
	}
	switch {
	case o.Resume != "":
		arguments = append(arguments, "--resume", o.Resume, "--fork-session")
		if o.ResumeAt != "" {
			arguments = append(arguments, "--resume-session-at", o.ResumeAt)
		}
	case o.SessionID != "":
		arguments = append(arguments, "--session-id", o.SessionID)
	}
	return arguments
}

// Environment returns the process environment. Every other credential
// source is removed: the process uses the account's own sign-in only.
func (o Options) Environment(base []string) []string {
	var environment []string
	noProxy := "127.0.0.1,localhost"
	for _, entry := range base {
		name, value, _ := strings.Cut(entry, "=")
		switch {
		case name == "NO_PROXY" || name == "no_proxy":
			if value != "" && !strings.Contains(noProxy, value) {
				noProxy = value + "," + noProxy
			}
			continue
		case strings.HasPrefix(name, "ANTHROPIC_"),
			strings.HasPrefix(name, "CLAUDE_CODE_USE_"),
			name == "CLAUDE_CODE_OAUTH_TOKEN",
			name == "CLAUDE_CONFIG_DIR",
			name == "CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC",
			name == "MCP_TOOL_TIMEOUT":
			continue
		}
		environment = append(environment, entry)
	}
	environment = append(environment,
		"CLAUDE_CONFIG_DIR="+o.ConfigDir,
		"DISABLE_AUTOUPDATER=1",
		"NO_PROXY="+noProxy,
		"no_proxy="+noProxy,
	)
	if !o.NonessentialTraffic {
		environment = append(environment, "CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1")
	}
	if o.ToolTimeout > 0 {
		environment = append(environment, fmt.Sprintf("MCP_TOOL_TIMEOUT=%d", o.ToolTimeout.Milliseconds()))
	}
	return environment
}

// Process is one running Claude Code.
type Process struct {
	command *exec.Cmd
	stdin   io.WriteCloser
	events  chan Event
	done    chan struct{}
	stderr  *tail

	writeMutex sync.Mutex
	closeOnce  sync.Once
	waitError  error
}

// Start launches Claude Code. The process lives until Close or until it
// exits; ctx only bounds the launch.
func Start(ctx context.Context, options Options) (*Process, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	command := exec.Command(options.Binary, options.Arguments()...)
	command.Dir = options.WorkDir
	command.Env = options.Environment(os.Environ())
	stdin, err := command.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := command.StdoutPipe()
	if err != nil {
		return nil, err
	}
	process := &Process{
		command: command,
		stdin:   stdin,
		events:  make(chan Event, 256),
		done:    make(chan struct{}),
		stderr:  &tail{limit: 16 << 10},
	}
	command.Stderr = process.stderr
	if err := command.Start(); err != nil {
		return nil, fmt.Errorf("start claude: %w", err)
	}
	go process.read(stdout)
	return process, nil
}

func (p *Process) read(stdout io.Reader) {
	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 0, 1<<20), maxLine)
	for scanner.Scan() {
		var event Event
		if err := json.Unmarshal(scanner.Bytes(), &event); err != nil || event.Type == "" {
			continue
		}
		p.events <- event
	}
	p.waitError = p.command.Wait()
	close(p.events)
	close(p.done)
}

// Events delivers the parsed stream-json lines. It closes when the process
// exits.
func (p *Process) Events() <-chan Event { return p.events }

// Done closes when the process exits.
func (p *Process) Done() <-chan struct{} { return p.done }

// Send writes one user turn.
func (p *Process) Send(content []map[string]any) error {
	return p.write(map[string]any{
		"type":               "user",
		"message":            map[string]any{"role": "user", "content": content},
		"parent_tool_use_id": nil,
	})
}

// Control writes one control request. Its answer arrives as a
// control_response event with the same request id.
func (p *Process) Control(requestID string, request map[string]any) error {
	return p.write(map[string]any{"type": "control_request", "request_id": requestID, "request": request})
}

func (p *Process) write(value any) error {
	line, err := json.Marshal(value)
	if err != nil {
		return err
	}
	p.writeMutex.Lock()
	defer p.writeMutex.Unlock()
	select {
	case <-p.done:
		return ErrClosed
	default:
	}
	if _, err := p.stdin.Write(append(line, '\n')); err != nil {
		return fmt.Errorf("%w: %v", ErrClosed, err)
	}
	return nil
}

// Close ends the input and waits for the exit. A process that keeps
// running is killed.
func (p *Process) Close() {
	p.closeOnce.Do(func() {
		p.writeMutex.Lock()
		_ = p.stdin.Close()
		p.writeMutex.Unlock()
		select {
		case <-p.done:
		case <-time.After(5 * time.Second):
			_ = p.command.Process.Kill()
			<-p.done
		}
	})
}

// Kill stops the process at once.
func (p *Process) Kill() {
	_ = p.command.Process.Kill()
	p.Close()
}

// Failure describes how the process ended, with the end of its stderr.
func (p *Process) Failure() string {
	message := strings.TrimSpace(p.stderr.String())
	if p.waitError != nil {
		if message == "" {
			return p.waitError.Error()
		}
		return p.waitError.Error() + ": " + message
	}
	return message
}

// tail keeps the last bytes written to it.
type tail struct {
	mutex  sync.Mutex
	limit  int
	buffer []byte
}

func (t *tail) Write(data []byte) (int, error) {
	t.mutex.Lock()
	defer t.mutex.Unlock()
	t.buffer = append(t.buffer, data...)
	if len(t.buffer) > t.limit {
		t.buffer = t.buffer[len(t.buffer)-t.limit:]
	}
	return len(data), nil
}

func (t *tail) String() string {
	t.mutex.Lock()
	defer t.mutex.Unlock()
	return string(t.buffer)
}
