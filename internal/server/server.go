// Package server is the HTTP API the llm-router plugin calls.
package server

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/TheSlopMachine/llm-router-asterisk-bridge/internal/account"
	"github.com/TheSlopMachine/llm-router-asterisk-bridge/internal/conversation"
	"github.com/TheSlopMachine/llm-router-asterisk-bridge/internal/failure"
	"github.com/TheSlopMachine/llm-router-asterisk-bridge/internal/harness"
	"github.com/TheSlopMachine/llm-router-asterisk-bridge/internal/limits"
	"github.com/TheSlopMachine/llm-router-asterisk-bridge/internal/login"
	"github.com/TheSlopMachine/llm-router-asterisk-bridge/internal/openai"
)

// maxRequestBody bounds one chat request, images included.
const maxRequestBody = 64 << 20

// modelListTTL is how long the model list of an account stays cached.
const modelListTTL = time.Hour

// modelListTimeout bounds one model list of one account. A harness may
// start a server and wait for its catalog.
const modelListTimeout = 3 * time.Minute

// Server serves the bridge API.
type Server struct {
	Token         string
	Harness       harness.Harness
	Accounts      account.Store
	Conversations *conversation.Manager
	Logins        *login.Manager
	Limits        *limits.Store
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
	cards   []Card
	fetched time.Time
}

func (c *modelCache) get(slot string) ([]Card, bool) {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	entry, found := c.entries[slot]
	if !found || time.Since(entry.fetched) > modelListTTL {
		return nil, false
	}
	return entry.cards, true
}

func (c *modelCache) put(slot string, cards []Card) {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	if c.entries == nil {
		c.entries = map[string]cachedModels{}
	}
	c.entries[slot] = cachedModels{cards: cards, fetched: time.Now()}
}

// Forget drops the cached state of an account after its sign-in changed.
func (s *Server) Forget(slot string) {
	s.Conversations.CloseAccount(slot)
	s.Limits.Forget(slot)
	s.models.mutex.Lock()
	delete(s.models.entries, slot)
	s.models.mutex.Unlock()
}

// Handler returns the routes. Every route needs the bearer token.
func (s *Server) Handler() http.Handler {
	routes := http.NewServeMux()
	routes.HandleFunc("GET /health", s.health)
	routes.HandleFunc("GET /models", s.listModels)
	routes.HandleFunc("GET /accounts", s.listAccounts)
	routes.HandleFunc("GET /accounts/{slot}", s.accountStatus)
	routes.HandleFunc("DELETE /accounts/{slot}", s.removeAccount)
	routes.HandleFunc("GET /accounts/{slot}/models", s.accountModels)
	routes.HandleFunc("GET /accounts/{slot}/limits", s.accountLimits)
	routes.HandleFunc("POST /accounts/{slot}/login", s.startLogin)
	routes.HandleFunc("GET /accounts/{slot}/login", s.loginStatus)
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
	state, message := s.Harness.InstallState()
	writeJSON(writer, http.StatusOK, map[string]any{
		"harness": s.Harness.Name(),
		"version": s.Harness.Version(),
		"status":  state,
		"message": message,
		"sign_in": s.Harness.SignIn(),
		"live":    s.Conversations.Live(),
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
	response := map[string]any{"account": slot, "login": s.Logins.Status(request.Context(), slot)}
	if !s.Accounts.Exists(slot) && s.Harness.SignIn() {
		response["status"] = harness.AccountStatus{}
		writeJSON(writer, http.StatusOK, response)
		return
	}
	home, err := s.Accounts.Home(slot)
	if err != nil {
		writeFailure(writer, failure.New(failure.InvalidRequest, "%v", err))
		return
	}
	status, err := s.Harness.Status(request.Context(), home)
	if err != nil {
		writeFailure(writer, asFailure(err))
		return
	}
	response["status"] = status
	writeJSON(writer, http.StatusOK, response)
}

// accountModels lists the models the harness offers one account.
func (s *Server) accountModels(writer http.ResponseWriter, request *http.Request) {
	slot := request.PathValue("slot")
	cards, err := s.cards(request.Context(), slot)
	if err != nil {
		writeFailure(writer, err)
		return
	}
	writeJSON(writer, http.StatusOK, map[string]any{"account": slot, "models": cards})
}

// accountLimits lists the latest limit windows the harness reported for one
// account. The list is empty until the account served a request.
func (s *Server) accountLimits(writer http.ResponseWriter, request *http.Request) {
	slot := request.PathValue("slot")
	writeJSON(writer, http.StatusOK, map[string]any{"account": slot, "windows": s.Limits.Get(slot)})
}

// listModels lists the union of the models of the accounts named in the
// query, in first-seen order. It fails only when no account answers.
func (s *Server) listModels(writer http.ResponseWriter, request *http.Request) {
	slots := strings.Split(request.URL.Query().Get("accounts"), ",")
	union := []Card{}
	seen := map[string]bool{}
	failures := []*failure.Error{}
	for _, slot := range slots {
		if slot == "" {
			continue
		}
		cards, err := s.cards(request.Context(), slot)
		if err != nil {
			known := asFailure(err)
			if known.Account == "" {
				known.Account = slot
			}
			failures = append(failures, known)
			continue
		}
		for _, card := range cards {
			if !seen[card.Name] {
				seen[card.Name] = true
				union = append(union, card)
			}
		}
	}
	if len(union) == 0 && len(failures) > 0 {
		writeJSON(writer, failures[0].Code.Status(), map[string]any{"error": failures[0], "account_failures": failures})
		return
	}
	writeJSON(writer, http.StatusOK, map[string]any{"models": union, "account_failures": failures})
}

func (s *Server) cards(ctx context.Context, slot string) ([]Card, error) {
	if !s.Accounts.Exists(slot) && s.Harness.SignIn() {
		return nil, &failure.Error{Code: failure.NotFound, Message: "the account does not exist", Account: slot}
	}
	if cards, found := s.models.get(slot); found {
		return cards, nil
	}
	home, err := s.Accounts.Home(slot)
	if err != nil {
		return nil, failure.New(failure.InvalidRequest, "%v", err)
	}
	ctx, cancel := context.WithTimeout(ctx, modelListTimeout)
	defer cancel()
	models, err := s.Harness.Models(ctx, home)
	if err != nil {
		known := asFailure(err)
		known.Message = "list models: " + known.Message
		return nil, known
	}
	cards := Cards(models)
	s.models.put(slot, cards)
	return cards, nil
}

func (s *Server) removeAccount(writer http.ResponseWriter, request *http.Request) {
	slot := request.PathValue("slot")
	s.Logins.Cancel(slot)
	s.Forget(slot)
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

func (s *Server) loginStatus(writer http.ResponseWriter, request *http.Request) {
	writeJSON(writer, http.StatusOK, s.Logins.Status(request.Context(), request.PathValue("slot")))
}

func (s *Server) submitCode(writer http.ResponseWriter, request *http.Request) {
	var body struct {
		Code string `json:"code"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(writer, request.Body, 4096)).Decode(&body); err != nil {
		writeFailure(writer, failure.New(failure.InvalidRequest, "body must be {\"code\": string}"))
		return
	}
	status, err := s.Logins.SubmitCode(request.Context(), request.PathValue("slot"), body.Code)
	if err != nil {
		writeFailure(writer, err)
		return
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
	home, err := s.Accounts.Home(slot)
	if err != nil {
		writeFailure(writer, failure.New(failure.InvalidRequest, "%v", err))
		return
	}
	s.Forget(slot)
	if err := s.Harness.Logout(request.Context(), home); err != nil {
		writeFailure(writer, err)
		return
	}
	writeJSON(writer, http.StatusOK, map[string]any{"account": slot, "logged_out": true})
}

// chat serves a chat completion. The reply also names the accounts that
// failed before the serving one: account_failures in the unary body, in
// an error body and in the last stream event before [DONE].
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
	outcome, err := s.Conversations.Complete(request.Context(), &body, collected.add)
	failures := failureList(outcome)
	if err != nil {
		s.logFailure(err, outcome)
		known := asFailure(err)
		writeJSON(writer, known.Code.Status(), map[string]any{"error": known, "account_failures": failures})
		return
	}
	writer.Header().Set("X-Asterisk-Account", outcome.Account)
	writeJSON(writer, http.StatusOK, struct {
		openai.ChatResponse
		AccountFailures []*failure.Error `json:"account_failures"`
	}{collected.response(), failures})
}

func (s *Server) stream(writer http.ResponseWriter, request *http.Request, body *openai.ChatRequest) {
	flusher, _ := writer.(http.Flusher)
	started := false
	write := func(value any) error {
		encoded, err := json.Marshal(value)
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
	emit := func(chunk openai.Chunk) error {
		if !started {
			writer.Header().Set("Content-Type", "text/event-stream")
			writer.Header().Set("Cache-Control", "no-cache")
			writer.WriteHeader(http.StatusOK)
			started = true
		}
		return write(chunk)
	}
	outcome, err := s.Conversations.Complete(request.Context(), body, emit)
	failures := failureList(outcome)
	if err != nil {
		s.logFailure(err, outcome)
		known := asFailure(err)
		if !started {
			writeJSON(writer, known.Code.Status(), map[string]any{"error": known, "account_failures": failures})
			return
		}
		_ = write(map[string]any{"error": known, "account_failures": failures})
		return
	}
	_ = write(map[string]any{"account_failures": failures})
	_, _ = writer.Write([]byte("data: [DONE]\n\n"))
}

func failureList(outcome conversation.Outcome) []*failure.Error {
	if outcome.Failures == nil {
		return []*failure.Error{}
	}
	return outcome.Failures
}

func (s *Server) logFailure(err error, outcome conversation.Outcome) {
	known := asFailure(err)
	s.Logger.Warn("chat failed", "code", known.Code, "account", known.Account, "last_account", outcome.Account, "message", known.Message)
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
