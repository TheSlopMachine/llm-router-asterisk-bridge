// Package opencode adapts OpenCode, the open source agent CLI, for its free
// models. Each conversation runs its own `opencode serve` with an agent
// whose only tools are the relay tools.
package opencode

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	"github.com/TheSlopMachine/llm-router-asterisk-bridge/internal/failure"
	"github.com/TheSlopMachine/llm-router-asterisk-bridge/internal/harness"
)

// startupTimeout bounds the wait for a new server.
const startupTimeout = 90 * time.Second

// server is one running `opencode serve`.
type server struct {
	command  *exec.Cmd
	base     string
	password string
	stderr   *harness.Tail
	client   *http.Client
	done     chan struct{}
	err      error
	stop     sync.Once
}

// startServer launches OpenCode with this configuration in directory and
// waits until its API answers.
func (h *Harness) startServer(ctx context.Context, home, directory string, configuration map[string]any) (*server, error) {
	if state, message := h.InstallState(); state != harness.Ready {
		return nil, failure.New(failure.NotReady, "%s", message)
	}
	port, err := freePort()
	if err != nil {
		return nil, failure.New(failure.Upstream, "pick a port: %v", err)
	}
	encoded, err := json.Marshal(configuration)
	if err != nil {
		return nil, failure.New(failure.Upstream, "encode the configuration: %v", err)
	}
	password := randomHex(24)
	command := exec.Command(h.Binary, "serve", "--hostname", "127.0.0.1", "--port", strconv.Itoa(port))
	command.Dir = directory
	command.Env = harness.ChildEnvironment(os.Environ(), append([]string{
		"HOME=" + home,
		"OPENCODE_SERVER_PASSWORD=" + password,
		"OPENCODE_CONFIG_CONTENT=" + string(encoded),
		"OPENCODE_DB=" + filepath.Join(directory, "opencode.db"),
		"OPENCODE_DISABLE_PROJECT_CONFIG=1",
		"OPENCODE_DISABLE_CLAUDE_CODE=1",
		"OPENCODE_DISABLE_AUTOUPDATE=1",
		"OPENCODE_DISABLE_FILEWATCHER=1",
	}, h.Environment...)...)
	stderr := &harness.Tail{Limit: 16 << 10}
	command.Stdout = stderr
	command.Stderr = stderr
	if err := command.Start(); err != nil {
		return nil, failure.New(failure.Upstream, "start opencode: %v", err)
	}
	current := &server{
		command:  command,
		base:     "http://127.0.0.1:" + strconv.Itoa(port),
		password: password,
		stderr:   stderr,
		client:   &http.Client{},
		done:     make(chan struct{}),
	}
	go func() {
		current.err = command.Wait()
		close(current.done)
	}()
	if err := current.waitReady(ctx); err != nil {
		current.Kill()
		return nil, err
	}
	return current, nil
}

func (s *server) waitReady(ctx context.Context) error {
	deadline := time.Now().Add(startupTimeout)
	for time.Now().Before(deadline) {
		probe, cancel := context.WithTimeout(ctx, 2*time.Second)
		err := s.call(probe, http.MethodGet, "/api/info", nil, nil)
		cancel()
		if err == nil {
			return nil
		}
		select {
		case <-s.done:
			return failure.New(failure.Upstream, "opencode exited at start: %s", s.Failure())
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
	return failure.New(failure.Upstream, "opencode did not answer within %s: %s", startupTimeout, s.Failure())
}

func (s *server) request(ctx context.Context, method, path string, body any) (*http.Request, error) {
	var reader io.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		reader = bytes.NewReader(encoded)
	}
	request, err := http.NewRequestWithContext(ctx, method, s.base+path, reader)
	if err != nil {
		return nil, err
	}
	request.SetBasicAuth("opencode", s.password)
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	return request, nil
}

// call sends one API request and decodes the data field of the answer.
func (s *server) call(ctx context.Context, method, path string, body, result any) error {
	request, err := s.request(ctx, method, path, body)
	if err != nil {
		return err
	}
	response, err := s.client.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	payload, err := io.ReadAll(io.LimitReader(response.Body, 64<<20))
	if err != nil {
		return err
	}
	if response.StatusCode/100 != 2 {
		return fmt.Errorf("opencode %s %s: status %d: %s", method, path, response.StatusCode, bytes.TrimSpace(payload))
	}
	if result == nil {
		return nil
	}
	var envelope struct {
		Data json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(payload, &envelope); err != nil {
		return fmt.Errorf("opencode %s %s: %w", method, path, err)
	}
	return json.Unmarshal(envelope.Data, result)
}

// events opens the event stream.
func (s *server) events(ctx context.Context) (io.ReadCloser, error) {
	request, err := s.request(ctx, http.MethodGet, "/api/event", nil)
	if err != nil {
		return nil, err
	}
	request.Header.Set("Accept", "text/event-stream")
	response, err := s.client.Do(request)
	if err != nil {
		return nil, err
	}
	if response.StatusCode != http.StatusOK {
		response.Body.Close()
		return nil, fmt.Errorf("opencode event stream: status %d", response.StatusCode)
	}
	return response.Body, nil
}

// Kill stops the server at once.
func (s *server) Kill() {
	s.stop.Do(func() {
		_ = s.command.Process.Kill()
	})
	<-s.done
}

// Failure describes how the server ended, with the end of its output.
func (s *server) Failure() string {
	select {
	case <-s.done:
		return s.stderr.ExitMessage(s.err)
	default:
		return s.stderr.String()
	}
}

func freePort() (int, error) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer listener.Close()
	return listener.Addr().(*net.TCPAddr).Port, nil
}

func randomHex(size int) string {
	buffer := make([]byte, size)
	if _, err := rand.Read(buffer); err != nil {
		panic(err)
	}
	return hex.EncodeToString(buffer)
}
