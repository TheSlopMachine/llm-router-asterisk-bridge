// Package codex adapts Codex, the official agent CLI by OpenAI. It runs the
// app server and drives it with JSON-RPC over stdin and stdout.
package codex

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"sync"
	"time"

	"github.com/TheSlopMachine/llm-router-asterisk-bridge/internal/harness"
)

// ErrClosed reports a call to an app server that ended.
var ErrClosed = errors.New("codex app server ended")

// maxLine bounds one JSON-RPC line.
const maxLine = 64 << 20

// message is one JSON-RPC message in either direction.
type message struct {
	ID     json.RawMessage `json:"id,omitempty"`
	Method string          `json:"method,omitempty"`
	Params json.RawMessage `json:"params,omitempty"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

func (e *rpcError) Error() string { return fmt.Sprintf("codex error %d: %s", e.Code, e.Message) }

// RequestHandler answers a request the app server sends to the client.
type RequestHandler func(method string, params json.RawMessage) (any, *rpcError)

// Notification is one server notification.
type Notification struct {
	Method string
	Params json.RawMessage
}

// client is one running app server.
type client struct {
	command *exec.Cmd
	stdin   io.WriteCloser
	stderr  *harness.Tail
	answer  RequestHandler

	writeMutex sync.Mutex
	mutex      sync.Mutex
	next       int64
	pending    map[int64]chan message

	notifications chan Notification
	done          chan struct{}
	waitError     error
	closeOnce     sync.Once
}

// startClient launches the app server and completes the handshake.
func startClient(ctx context.Context, binary string, arguments, environment []string, directory string, answer RequestHandler) (*client, error) {
	command := exec.Command(binary, arguments...)
	command.Env = environment
	command.Dir = directory
	stdin, err := command.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := command.StdoutPipe()
	if err != nil {
		return nil, err
	}
	current := &client{
		command:       command,
		stdin:         stdin,
		stderr:        &harness.Tail{Limit: 16 << 10},
		answer:        answer,
		pending:       map[int64]chan message{},
		notifications: make(chan Notification, 1024),
		done:          make(chan struct{}),
	}
	command.Stderr = current.stderr
	if err := command.Start(); err != nil {
		return nil, fmt.Errorf("start codex app server: %w", err)
	}
	go current.read(stdout)
	initialize := map[string]any{
		"clientInfo":   map[string]any{"name": "asterisk-bridge", "title": "asterisk bridge", "version": "1"},
		"capabilities": map[string]any{"experimentalApi": false},
	}
	if err := current.call(ctx, "initialize", initialize, nil); err != nil {
		current.Kill()
		return nil, fmt.Errorf("initialize codex app server: %w", err)
	}
	if err := current.notify("initialized", nil); err != nil {
		current.Kill()
		return nil, err
	}
	return current, nil
}

func (c *client) read(stdout io.Reader) {
	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 0, 1<<20), maxLine)
	for scanner.Scan() {
		var incoming message
		if err := json.Unmarshal(scanner.Bytes(), &incoming); err != nil {
			continue
		}
		switch {
		case incoming.Method != "" && len(incoming.ID) > 0:
			c.respond(incoming)
		case incoming.Method != "":
			c.notifications <- Notification{Method: incoming.Method, Params: incoming.Params}
		case len(incoming.ID) > 0:
			var id int64
			if json.Unmarshal(incoming.ID, &id) != nil {
				continue
			}
			c.mutex.Lock()
			waiting := c.pending[id]
			delete(c.pending, id)
			c.mutex.Unlock()
			if waiting != nil {
				waiting <- incoming
			}
		}
	}
	c.waitError = c.command.Wait()
	close(c.notifications)
	close(c.done)
}

// respond answers a server request with the handler's result.
func (c *client) respond(request message) {
	result, failed := c.answer(request.Method, request.Params)
	reply := map[string]any{"id": request.ID}
	if failed != nil {
		reply["error"] = failed
	} else {
		reply["result"] = result
	}
	_ = c.write(reply)
}

func (c *client) call(ctx context.Context, method string, params, result any) error {
	c.mutex.Lock()
	c.next++
	id := c.next
	waiting := make(chan message, 1)
	c.pending[id] = waiting
	c.mutex.Unlock()
	request := map[string]any{"id": id, "method": method}
	if params != nil {
		request["params"] = params
	}
	if err := c.write(request); err != nil {
		return err
	}
	select {
	case reply := <-waiting:
		if reply.Error != nil {
			return reply.Error
		}
		if result != nil && len(reply.Result) > 0 {
			return json.Unmarshal(reply.Result, result)
		}
		return nil
	case <-c.done:
		return fmt.Errorf("%w: %s", ErrClosed, c.Failure())
	case <-ctx.Done():
		c.mutex.Lock()
		delete(c.pending, id)
		c.mutex.Unlock()
		return ctx.Err()
	}
}

func (c *client) notify(method string, params any) error {
	notification := map[string]any{"method": method}
	if params != nil {
		notification["params"] = params
	}
	return c.write(notification)
}

func (c *client) write(value any) error {
	line, err := json.Marshal(value)
	if err != nil {
		return err
	}
	c.writeMutex.Lock()
	defer c.writeMutex.Unlock()
	select {
	case <-c.done:
		return ErrClosed
	default:
	}
	if _, err := c.stdin.Write(append(line, '\n')); err != nil {
		return fmt.Errorf("%w: %v", ErrClosed, err)
	}
	return nil
}

// Close ends the input and waits for the exit. A server that keeps running
// is killed.
func (c *client) Close() {
	c.closeOnce.Do(func() {
		c.writeMutex.Lock()
		_ = c.stdin.Close()
		c.writeMutex.Unlock()
		select {
		case <-c.done:
		case <-time.After(5 * time.Second):
			_ = c.command.Process.Kill()
			<-c.done
		}
	})
}

// Kill stops the server at once.
func (c *client) Kill() {
	_ = c.command.Process.Kill()
	c.Close()
}

// Failure describes how the server ended, with the end of its stderr.
func (c *client) Failure() string { return c.stderr.ExitMessage(c.waitError) }
