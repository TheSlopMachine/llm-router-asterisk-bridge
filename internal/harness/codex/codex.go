package codex

import (
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/TheSlopMachine/llm-router-asterisk-bridge/internal/failure"
	"github.com/TheSlopMachine/llm-router-asterisk-bridge/internal/harness"
	"github.com/TheSlopMachine/llm-router-asterisk-bridge/internal/relay"
)

// relayTokenVariable carries the relay secret to Codex, so it stays off the
// command line.
const relayTokenVariable = "ASTERISK_RELAY_TOKEN"

// disabledFeatures are the Codex features that add tools or instructions.
// With them off the model sees only the relay tools, the MCP resource tools
// of the relay server and request_user_input, which the bridge refuses.
var disabledFeatures = []string{
	"shell_tool", "unified_exec", "apply_patch_freeform", "view_image", "multi_agent", "multi_agent_v2",
	"goals", "apps", "plugins", "skill_search", "tool_suggest", "sleep_tool", "image_generation",
	"browser_use", "computer_use", "in_app_browser", "hooks", "memories",
}

// Harness serves the Codex app server signed in with a ChatGPT plan.
type Harness struct {
	// Binary is the codex-app-server executable in the image.
	Binary         string
	CurrentVersion string
	// Environment adds NAME=value entries to every app server.
	Environment []string
}

var _ harness.Harness = (*Harness)(nil)

func (h *Harness) Name() string                     { return "codex" }
func (h *Harness) Version() string                  { return h.CurrentVersion }
func (h *Harness) Install(context.Context)          {}
func (h *Harness) SignIn() bool                     { return true }
func (h *Harness) ToolName(relayName string) string { return relayName }

// InstallState checks the binary the image ships.
func (h *Harness) InstallState() (harness.State, string) { return harness.ShippedState(h.Binary) }

// baseConfig is the configuration of every app server the bridge runs.
func baseConfig() []string {
	settings := []string{
		`approval_policy="never"`,
		`sandbox_mode="danger-full-access"`,
		`cli_auth_credentials_store="file"`,
		`check_for_update_on_startup=false`,
		`web_search="disabled"`,
		`skills.bundled.enabled=false`,
		`project_doc_max_bytes=0`,
	}
	for _, feature := range disabledFeatures {
		settings = append(settings, "features."+feature+"=false")
	}
	return settings
}

// relayConfig points Codex at the relay of one conversation. Calls run one
// at a time, so each call the model issues stops the reply exactly once.
func relayConfig(endpoint harness.Relay, toolTimeout time.Duration) []string {
	prefix := "mcp_servers." + relay.ServerName + "."
	settings := []string{
		prefix + "url=" + strconv.Quote(endpoint.URL),
		prefix + "bearer_token_env_var=" + strconv.Quote(relayTokenVariable),
		prefix + "startup_timeout_sec=30",
		prefix + "required=true",
		prefix + "supports_parallel_tool_calls=false",
		prefix + `default_tools_approval_mode="approve"`,
	}
	if toolTimeout > 0 {
		settings = append(settings, prefix+"tool_timeout_sec="+strconv.Itoa(int(toolTimeout.Seconds())))
	}
	return settings
}

func arguments(settings []string) []string {
	var result []string
	for _, setting := range settings {
		result = append(result, "-c", setting)
	}
	return result
}

// environment is the environment of an app server for the account in home.
func (h *Harness) environment(home string, extra ...string) []string {
	entries := append([]string{"HOME=" + home, "CODEX_HOME=" + home}, h.Environment...)
	return harness.ChildEnvironment(os.Environ(), append(entries, extra...)...)
}

// refuse answers every server request of a short-lived app server.
func refuse(method string, _ json.RawMessage) (any, *rpcError) {
	return nil, &rpcError{Code: -32601, Message: "the bridge does not answer " + method}
}

// withClient runs one short-lived app server for an account.
func (h *Harness) withClient(ctx context.Context, home string, run func(*client) error) error {
	if state, message := h.InstallState(); state != harness.Ready {
		return failure.New(failure.NotReady, "%s", message)
	}
	current, err := startClient(ctx, h.Binary, arguments(baseConfig()), h.environment(home), home, refuse)
	if err != nil {
		return failure.New(failure.Upstream, "%v", err)
	}
	defer current.Close()
	go func() {
		for range current.notifications {
		}
	}()
	return run(current)
}

// account is the account/read answer.
type account struct {
	Account *struct {
		Type     string `json:"type"`
		Email    string `json:"email"`
		PlanType string `json:"planType"`
	} `json:"account"`
}

// Status reads the account. Only a ChatGPT sign-in serves requests.
func (h *Harness) Status(ctx context.Context, home string) (harness.AccountStatus, error) {
	var reported account
	err := h.withClient(ctx, home, func(current *client) error {
		return current.call(ctx, "account/read", map[string]any{"refreshToken": false}, &reported)
	})
	if err != nil {
		return harness.AccountStatus{}, err
	}
	if reported.Account == nil {
		return harness.AccountStatus{}, nil
	}
	return harness.AccountStatus{
		SignedIn: reported.Account.Type == "chatgpt",
		Method:   reported.Account.Type,
		Email:    reported.Account.Email,
		Plan:     reported.Account.PlanType,
	}, nil
}

func (h *Harness) Logout(ctx context.Context, home string) error {
	return h.withClient(ctx, home, func(current *client) error {
		if err := current.call(ctx, "account/logout", nil, nil); err != nil {
			return failure.New(failure.Upstream, "codex logout: %v", err)
		}
		return nil
	})
}

type modelList struct {
	Data []struct {
		ID                        string   `json:"id"`
		DisplayName               string   `json:"displayName"`
		Description               string   `json:"description"`
		Hidden                    bool     `json:"hidden"`
		InputModalities           []string `json:"inputModalities"`
		SupportedReasoningEfforts []struct {
			ReasoningEffort string `json:"reasoningEffort"`
		} `json:"supportedReasoningEfforts"`
	} `json:"data"`
	NextCursor *string `json:"nextCursor"`
}

// Models lists the models Codex offers the account.
func (h *Harness) Models(ctx context.Context, home string) ([]harness.Model, error) {
	models := []harness.Model{}
	err := h.withClient(ctx, home, func(current *client) error {
		params := map[string]any{"limit": 100, "includeHidden": false}
		for page := 0; page < 20; page++ {
			var listed modelList
			if err := current.call(ctx, "model/list", params, &listed); err != nil {
				return failure.New(failure.Upstream, "codex model list: %v", err)
			}
			for _, entry := range listed.Data {
				if entry.Hidden || entry.ID == "" {
					continue
				}
				model := harness.Model{ID: entry.ID, DisplayName: entry.DisplayName, Description: entry.Description, Efforts: []string{}}
				for _, effort := range entry.SupportedReasoningEfforts {
					model.Efforts = append(model.Efforts, effort.ReasoningEffort)
				}
				for _, modality := range entry.InputModalities {
					model.Input = append(model.Input, strings.ToLower(modality))
				}
				models = append(models, model)
			}
			if listed.NextCursor == nil || *listed.NextCursor == "" {
				return nil
			}
			params["cursor"] = *listed.NextCursor
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if len(models) == 0 {
		return nil, failure.New(failure.Upstream, "codex reported no models")
	}
	return models, nil
}

// ResumeReference forks a recorded thread in the same account. Threads live
// in the account's CODEX_HOME, so another account cannot resume them.
func (h *Harness) ResumeReference(recordedHome, targetHome string, position harness.Position) (string, bool) {
	if filepath.Clean(recordedHome) != filepath.Clean(targetHome) || position.Session == "" || position.Message == "" {
		return "", false
	}
	if _, found := rollout(targetHome, position.Session); !found {
		return "", false
	}
	return position.Session, true
}

// rollout finds the recorded file of a thread.
func rollout(home, threadID string) (string, bool) {
	found := ""
	_ = filepath.WalkDir(filepath.Join(home, "sessions"), func(path string, entry fs.DirEntry, err error) error {
		if err != nil || found != "" {
			return nil
		}
		if !entry.IsDir() && strings.HasSuffix(entry.Name(), threadID+".jsonl") {
			found = path
		}
		return nil
	})
	return found, found != ""
}

// PruneSessions deletes recorded threads older than maxAge.
func (h *Harness) PruneSessions(home string, maxAge time.Duration) (int, error) {
	removed := 0
	cutoff := time.Now().Add(-maxAge)
	err := filepath.WalkDir(filepath.Join(home, "sessions"), func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			if os.IsNotExist(err) {
				return nil
			}
			return err
		}
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".jsonl") {
			return nil
		}
		info, err := entry.Info()
		if err != nil || info.ModTime().After(cutoff) {
			return nil
		}
		if os.Remove(path) == nil {
			removed++
		}
		return nil
	})
	if err != nil {
		return removed, fmt.Errorf("prune codex sessions: %w", err)
	}
	return removed, nil
}
