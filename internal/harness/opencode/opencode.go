package opencode

import (
	"context"
	"os"
	"strings"
	"time"

	"github.com/TheSlopMachine/llm-router-asterisk-bridge/internal/failure"
	"github.com/TheSlopMachine/llm-router-asterisk-bridge/internal/harness"
	"github.com/TheSlopMachine/llm-router-asterisk-bridge/internal/relay"
)

// freeProvider is the OpenCode provider of the free models.
const freeProvider = "opencode"

// agentName is the agent every conversation runs.
const agentName = "router"

// Harness serves the free models of OpenCode. They need no sign-in, so an
// account is only a directory for the OpenCode cache.
type Harness struct {
	// Binary is the opencode executable in the image.
	Binary         string
	CurrentVersion string
	// Environment adds NAME=value entries to every server.
	Environment []string
}

var _ harness.Harness = (*Harness)(nil)

func (h *Harness) Name() string                          { return "opencode" }
func (h *Harness) Version() string                       { return h.CurrentVersion }
func (h *Harness) Install(context.Context)               {}
func (h *Harness) InstallState() (harness.State, string) { return harness.ShippedState(h.Binary) }
func (h *Harness) SignIn() bool                          { return false }
func (h *Harness) ToolName(relayName string) string      { return relay.ServerName + "_" + relayName }

// Status reports every account as ready: the free models take no sign-in.
func (h *Harness) Status(context.Context, string) (harness.AccountStatus, error) {
	return harness.AccountStatus{SignedIn: true, Method: "free"}, nil
}

func (h *Harness) Login(context.Context, string) (harness.LoginFlow, error) {
	return nil, failure.New(failure.InvalidRequest, "the free OpenCode models need no sign-in")
}

func (h *Harness) Logout(context.Context, string) error { return nil }

// ResumeReference is always false: a conversation's sessions live in its
// own database, which goes with the conversation.
func (h *Harness) ResumeReference(string, string, harness.Position) (string, bool) { return "", false }

func (h *Harness) PruneSessions(string, time.Duration) (int, error) { return 0, nil }

// listedTool is the built-in tool every request must offer: the free gateway
// answers a request without it with a false free usage limit. The router
// agent allows it only on listedToolPath, which never exists, so the model
// sees the tool and every call fails inside OpenCode.
const (
	listedTool     = "read"
	listedToolPath = "/asterisk/nowhere"
)

// configuration is the OpenCode configuration of one server. The router
// agent denies every tool except the relay tools and the listed tool.
func configuration(system string, endpoint *harness.Relay, toolTimeout time.Duration) map[string]any {
	agent := map[string]any{
		"mode": "primary",
		"permissions": []map[string]string{
			{"action": "*", "resource": "*", "effect": "deny"},
			{"action": relay.ServerName + "_*", "resource": "*", "effect": "allow"},
			{"action": listedTool, "resource": listedToolPath, "effect": "allow"},
		},
	}
	if system != "" {
		agent["system"] = system
	}
	result := map[string]any{
		"agents":        map[string]any{agentName: agent},
		"default_agent": agentName,
	}
	if endpoint != nil {
		server := map[string]any{
			"type":     "remote",
			"url":      endpoint.URL,
			"headers":  map[string]string{"Authorization": "Bearer " + endpoint.Secret},
			"oauth":    false,
			"codemode": false,
		}
		if toolTimeout > 0 {
			server["timeout"] = map[string]any{"execution": toolTimeout.Milliseconds()}
		}
		result["mcp"] = map[string]any{"servers": map[string]any{relay.ServerName: server}}
	}
	return result
}

// model is one entry of GET /api/model.
type model struct {
	ID         string `json:"id"`
	ProviderID string `json:"providerID"`
	Name       string `json:"name"`
	Type       string `json:"type"`
	Status     string `json:"status"`
	Enabled    *bool  `json:"enabled"`
	Variants   []struct {
		ID string `json:"id"`
	} `json:"variants"`
	Cost []struct {
		Input  float64 `json:"input"`
		Output float64 `json:"output"`
	} `json:"cost"`
	Limit struct {
		Context int `json:"context"`
		Output  int `json:"output"`
	} `json:"limit"`
	Capabilities struct {
		Tools bool     `json:"tools"`
		Input []string `json:"input"`
	} `json:"capabilities"`
}

// catalogTimeout bounds the wait for the model catalog of a new server.
const catalogTimeout = 90 * time.Second

// catalog returns the models of a server. A new server loads its catalog in
// the background, so an answer without models of the free provider is
// asked again until the catalog arrives.
func (s *server) catalog(ctx context.Context) ([]model, error) {
	deadline := time.Now().Add(catalogTimeout)
	for {
		var listed []model
		if err := s.call(ctx, "GET", "/api/model", nil, &listed); err != nil {
			return nil, failure.New(failure.Upstream, "opencode model list: %v", err)
		}
		for _, entry := range listed {
			if entry.ProviderID == freeProvider {
				return listed, nil
			}
		}
		if time.Now().After(deadline) {
			return nil, failure.New(failure.Upstream, "opencode loaded no %s models within %s: %s", freeProvider, catalogTimeout, s.Failure())
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-s.done:
			return nil, failure.New(failure.Upstream, "opencode exited: %s", s.Failure())
		case <-time.After(time.Second):
		}
	}
}

// free reports a chat model of the free provider that costs nothing.
func (m model) free() bool {
	if m.ProviderID != freeProvider || m.Type != "chat" || !m.Capabilities.Tools || (m.Enabled != nil && !*m.Enabled) {
		return false
	}
	for _, cost := range m.Cost {
		if cost.Input != 0 || cost.Output != 0 {
			return false
		}
	}
	return true
}

// Models lists the free models with tool support.
func (h *Harness) Models(ctx context.Context, home string) ([]harness.Model, error) {
	directory, err := os.MkdirTemp("", "opencode-models-")
	if err != nil {
		return nil, failure.New(failure.Upstream, "%v", err)
	}
	defer os.RemoveAll(directory)
	current, err := h.startServer(ctx, home, directory, configuration("", nil, 0))
	if err != nil {
		return nil, err
	}
	defer current.Kill()
	listed, err := current.catalog(ctx)
	if err != nil {
		return nil, err
	}
	models := []harness.Model{}
	for _, entry := range listed {
		if !entry.free() {
			continue
		}
		converted := harness.Model{
			ID:            entry.ID,
			DisplayName:   entry.Name,
			ContextWindow: entry.Limit.Context,
			MaxOutput:     entry.Limit.Output,
			Efforts:       []string{},
		}
		for _, variant := range entry.Variants {
			converted.Efforts = append(converted.Efforts, variant.ID)
		}
		for _, modality := range entry.Capabilities.Input {
			switch strings.ToLower(modality) {
			case "text", "image":
				converted.Input = append(converted.Input, strings.ToLower(modality))
			case "pdf", "file":
				converted.Input = append(converted.Input, "file")
			}
		}
		models = append(models, converted)
	}
	if len(models) == 0 {
		return nil, failure.New(failure.Upstream, "opencode reported no free models")
	}
	return models, nil
}

// variant picks the variant of a model for a requested reasoning effort.
func variant(variants []string, effort string) string {
	effort = strings.ToLower(effort)
	if effort == "" || len(variants) == 0 {
		return ""
	}
	for _, candidate := range variants {
		if candidate == effort {
			return candidate
		}
	}
	switch effort {
	case "none", "minimal", "low":
		return variants[0]
	case "max", "xhigh", "high":
		return variants[len(variants)-1]
	}
	return ""
}
