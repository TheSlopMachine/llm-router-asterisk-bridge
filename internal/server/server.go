// Package server is the HTTP API the llm-router plugin calls.
package server

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/TheSlopMachine/llm-router-asterisk-bridge/internal/account"
	"github.com/TheSlopMachine/llm-router-asterisk-bridge/internal/claude"
	"github.com/TheSlopMachine/llm-router-asterisk-bridge/internal/conversation"
	"github.com/TheSlopMachine/llm-router-asterisk-bridge/internal/failure"
	"github.com/TheSlopMachine/llm-router-asterisk-bridge/internal/install"
	"github.com/TheSlopMachine/llm-router-asterisk-bridge/internal/login"
	"github.com/TheSlopMachine/llm-router-asterisk-bridge/internal/openai"
)

// maxRequestBody bounds one chat request, images included.
const maxRequestBody = 64 << 20

// modelListTTL is how long the model list of an account stays cached.
const modelListTTL = time.Hour

// Server serves the bridge API.
type Server struct {
	Token         string
	Installer     *install.Installer
	Accounts      account.Store
	Conversations *conversation.Manager
	Logins        *login.Manager
	Logger        *slog.Logger

	models modelCache
}

// modelCache keeps the model list of each account. A sign-in, a sign-out or
// a removal drops the entry of that account.
type modelCache struct {
	mutex   sync.Mutex
	entries map[string]cachedModels
}

type cachedModels struct {
	models  []claude.Model
	fetched time.Time
}

func (c *modelCache) get(slot string) ([]claude.Model, bool) {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	entry, found := c.entries[slot]
	if !found || time.Since(entry.fetched) > modelListTTL {
		return nil, false
	}
	return entry.models, true
}

func (c *modelCache) put(slot string, models []claude.Model) {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	if c.entries == nil {
		c.entries = map[string]cachedModels{}
	}
	c.entries[slot] = cachedModels{models: models, fetched: time.Now()}
}

func (c *modelCache) forget(slot string) {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	delete(c.entries, slot)
}

// Handler returns the routes. Every route needs the bearer token.
func (s *Server) Handler() http.Handler {
	routes := http.NewServeMux()
	routes.HandleFunc("GET /health", s.health)
	routes.HandleFunc("GET /accounts", s.listAccounts)
	routes.HandleFunc("GET /accounts/{slot}", s.accountStatus)
	routes.HandleFunc("DELETE /accounts/{slot}", s.removeAccount)
	routes.HandleFunc("GET /accounts/{slot}/models", s.accountModels)
	routes.HandleFunc("POST /accounts/{slot}/login", s.startLogin)
	routes.HandleFunc("POST /accounts/{slot}/login/code", s.submitCode)
	routes.HandleFunc("DELETE /accounts/{slot}/login", s.cancelLogin)
	routes.HandleFunc("POST /accounts/{slot}/logout", s.logout)
	routes.HandleFunc("POST /v1/chat/completions", s.chat)
	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		token, _ := strings.CutPrefix(request.Header.Get("Authorization"), "Bearer ")
		if subtle.ConstantTimeCompare([]byte(token), []byte(s.Token)) != 1 {
			writeFailure(writer, &failure.Error{Code: failure.NotSignedIn, Message: "missing or wrong bridge token"})
			return
		}
		routes.ServeHTTP(writer, request)
	})
}

func (s *Server) health(writer http.ResponseWriter, _ *http.Request) {
	state, _, message := s.Installer.Status()
	writeJSON(writer, http.StatusOK, map[string]any{
		"status":         state,
		"message":        message,
		"claude_version": s.Installer.Version,
		"live":           s.Conversations.Live(),
	})
}

func (s *Server) listAccounts(writer http.ResponseWriter, _ *http.Request) {
	slots, err := s.Accounts.List()
	if err != nil {
		writeFailure(writer, failure.New(failure.Upstream, "%v", err))
		return
	}
	writeJSON(writer, http.StatusOK, map[string]any{"accounts": slots})
}

func (s *Server) accountStatus(writer http.ResponseWriter, request *http.Request) {
	slot := request.PathValue("slot")
	response := map[string]any{"account": slot, "login": s.Logins.Status(slot)}
	if !s.Accounts.Exists(slot) {
		response["status"] = account.Status{AuthMethod: "none"}
		writeJSON(writer, http.StatusOK, response)
		return
	}
	binary, err := s.Installer.Path()
	if err != nil {
		writeFailure(writer, err)
		return
	}
	status, err := s.Accounts.ReadStatus(request.Context(), binary, slot)
	if err != nil {
		writeFailure(writer, failure.New(failure.Upstream, "%v", err))
		return
	}
	response["status"] = status
	writeJSON(writer, http.StatusOK, response)
}

// accountModels lists the models Claude Code offers the account.
func (s *Server) accountModels(writer http.ResponseWriter, request *http.Request) {
	slot := request.PathValue("slot")
	if !s.Accounts.Exists(slot) {
		writeFailure(writer, failure.New(failure.NotFound, "account %s does not exist", slot))
		return
	}
	if models, found := s.models.get(slot); found {
		writeJSON(writer, http.StatusOK, map[string]any{"account": slot, "models": models})
		return
	}
	binary, err := s.Installer.Path()
	if err != nil {
		writeFailure(writer, err)
		return
	}
	directory, err := s.Accounts.ConfigDir(slot)
	if err != nil {
		writeFailure(writer, failure.New(failure.InvalidRequest, "%v", err))
		return
	}
	ctx, cancel := context.WithTimeout(request.Context(), time.Minute)
	defer cancel()
	models, err := claude.ListModels(ctx, claude.Options{Binary: binary, ConfigDir: directory, WorkDir: directory})
	if err != nil {
		writeFailure(writer, failure.New(failure.Upstream, "list models: %v", err))
		return
	}
	s.models.put(slot, models)
	writeJSON(writer, http.StatusOK, map[string]any{"account": slot, "models": models})
}

func (s *Server) removeAccount(writer http.ResponseWriter, request *http.Request) {
	slot := request.PathValue("slot")
	s.Logins.Cancel(slot)
	s.Conversations.CloseAccount(slot)
	s.models.forget(slot)
	if err := s.Accounts.Remove(slot); err != nil {
		writeFailure(writer, failure.New(failure.InvalidRequest, "%v", err))
		return
	}
	writeJSON(writer, http.StatusOK, map[string]any{"removed": slot})
}

func (s *Server) startLogin(writer http.ResponseWriter, request *http.Request) {
	status, err := s.Logins.Start(request.Context(), request.PathValue("slot"))
	if err != nil {
		writeFailure(writer, err)
		return
	}
	writeJSON(writer, http.StatusOK, status)
}

func (s *Server) submitCode(writer http.ResponseWriter, request *http.Request) {
	var body struct {
		Code string `json:"code"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(writer, request.Body, 4096)).Decode(&body); err != nil {
		writeFailure(writer, failure.New(failure.InvalidRequest, "body must be {\"code\": string}"))
		return
	}
	slot := request.PathValue("slot")
	status, err := s.Logins.SubmitCode(request.Context(), slot, body.Code)
	if err != nil {
		writeFailure(writer, err)
		return
	}
	if status.State == login.Succeeded {
		s.Conversations.CloseAccount(slot)
		s.models.forget(slot)
	}
	writeJSON(writer, http.StatusOK, status)
}

func (s *Server) cancelLogin(writer http.ResponseWriter, request *http.Request) {
	s.Logins.Cancel(request.PathValue("slot"))
	writeJSON(writer, http.StatusOK, login.Status{State: login.None})
}

func (s *Server) logout(writer http.ResponseWriter, request *http.Request) {
	slot := request.PathValue("slot")
	if !s.Accounts.Exists(slot) {
		writeJSON(writer, http.StatusOK, map[string]any{"account": slot, "logged_out": true})
		return
	}
	binary, err := s.Installer.Path()
	if err != nil {
		writeFailure(writer, err)
		return
	}
	directory, err := s.Accounts.ConfigDir(slot)
	if err != nil {
		writeFailure(writer, failure.New(failure.InvalidRequest, "%v", err))
		return
	}
	s.Conversations.CloseAccount(slot)
	s.models.forget(slot)
	ctx, cancel := context.WithTimeout(request.Context(), 30*time.Second)
	defer cancel()
	command := exec.CommandContext(ctx, binary, "auth", "logout")
	command.Dir = directory
	command.Env = claude.Options{ConfigDir: directory}.Environment(os.Environ())
	if output, err := command.CombinedOutput(); err != nil {
		writeFailure(writer, failure.New(failure.Upstream, "claude auth logout: %v: %s", err, strings.TrimSpace(login.Clean(string(output)))))
		return
	}
	writeJSON(writer, http.StatusOK, map[string]any{"account": slot, "logged_out": true})
}

func (s *Server) chat(writer http.ResponseWriter, request *http.Request) {
	var body openai.ChatRequest
	if err := json.NewDecoder(http.MaxBytesReader(writer, request.Body, maxRequestBody)).Decode(&body); err != nil {
		writeFailure(writer, failure.New(failure.InvalidRequest, "request body: %v", err))
		return
	}
	if body.Stream {
		s.stream(writer, request, &body)
		return
	}
	collected := &collector{}
	used, err := s.Conversations.Complete(request.Context(), &body, collected.add)
	if err != nil {
		s.logFailure(err, used)
		writeFailure(writer, err)
		return
	}
	writer.Header().Set("X-Asterisk-Account", used)
	writeJSON(writer, http.StatusOK, collected.response())
}

func (s *Server) stream(writer http.ResponseWriter, request *http.Request, body *openai.ChatRequest) {
	flusher, _ := writer.(http.Flusher)
	started := false
	emit := func(chunk openai.Chunk) error {
		if !started {
			writer.Header().Set("Content-Type", "text/event-stream")
			writer.Header().Set("Cache-Control", "no-cache")
			writer.WriteHeader(http.StatusOK)
			started = true
		}
		encoded, err := json.Marshal(chunk)
		if err != nil {
			return err
		}
		if _, err := writer.Write([]byte("data: " + string(encoded) + "\n\n")); err != nil {
			return err
		}
		if flusher != nil {
			flusher.Flush()
		}
		return nil
	}
	used, err := s.Conversations.Complete(request.Context(), body, emit)
	if err != nil {
		s.logFailure(err, used)
		if !started {
			writeFailure(writer, err)
			return
		}
		encoded, _ := json.Marshal(map[string]any{"error": asFailure(err)})
		_, _ = writer.Write([]byte("data: " + string(encoded) + "\n\n"))
		return
	}
	_, _ = writer.Write([]byte("data: [DONE]\n\n"))
}

func (s *Server) logFailure(err error, used string) {
	known := asFailure(err)
	s.Logger.Warn("chat failed", "code", known.Code, "account", known.Account, "fallback_account", used, "message", known.Message)
}

// collector builds a unary response from the chunks of a reply.
type collector struct {
	chunks []openai.Chunk
}

func (c *collector) add(chunk openai.Chunk) error {
	c.chunks = append(c.chunks, chunk)
	return nil
}

func (c *collector) response() openai.ChatResponse {
	response := openai.ChatResponse{Object: "chat.completion"}
	message := openai.ResponseMessage{Role: "assistant"}
	var content, reasoning strings.Builder
	finish := "stop"
	for _, chunk := range c.chunks {
		response.ID, response.Created, response.Model = chunk.ID, chunk.Created, chunk.Model
		if chunk.Usage != nil {
			response.Usage = chunk.Usage
		}
		for _, choice := range chunk.Choices {
			content.WriteString(choice.Delta.Content)
			reasoning.WriteString(choice.Delta.ReasoningContent)
			for _, delta := range choice.Delta.ToolCalls {
				for len(message.ToolCalls) <= delta.Index {
					message.ToolCalls = append(message.ToolCalls, openai.ToolCall{Type: "function"})
				}
				call := &message.ToolCalls[delta.Index]
				if delta.ID != "" {
					call.ID = delta.ID
				}
				if delta.Function.Name != "" {
					call.Function.Name = delta.Function.Name
				}
				call.Function.Arguments += delta.Function.Arguments
			}
			if choice.FinishReason != nil {
				finish = *choice.FinishReason
			}
		}
	}
	message.Content = content.String()
	message.ReasoningContent = reasoning.String()
	response.Choices = []openai.Choice{{Index: 0, Message: message, FinishReason: finish}}
	return response
}

func asFailure(err error) *failure.Error {
	var known *failure.Error
	if errors.As(err, &known) {
		return known
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return failure.New(failure.Upstream, "the request ended before the reply: %v", err)
	}
	return failure.New(failure.Upstream, "%v", err)
}

func writeFailure(writer http.ResponseWriter, err error) {
	known := asFailure(err)
	writeJSON(writer, known.Code.Status(), map[string]any{"error": known})
}

func writeJSON(writer http.ResponseWriter, status int, value any) {
	writer.Header().Set("Content-Type", "application/json")
	writer.WriteHeader(status)
	_ = json.NewEncoder(writer).Encode(value)
}
