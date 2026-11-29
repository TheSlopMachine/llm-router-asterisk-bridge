package claudecode

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/TheSlopMachine/llm-router-asterisk-bridge/internal/failure"
	"github.com/TheSlopMachine/llm-router-asterisk-bridge/internal/harness"
	"github.com/TheSlopMachine/llm-router-asterisk-bridge/internal/relay"
)

// Starter launches a Claude Code process. Tests replace it.
type Starter func(ctx context.Context, options Options) (Runner, error)

// Harness serves Claude Code signed in with a Claude subscription.
type Harness struct {
	Installer *Installer
	// DataDir holds the system prompt files.
	DataDir string
	// Launch starts a process. Nil starts the real Claude Code.
	Launch Starter
}

var _ harness.Harness = (*Harness)(nil)

func (h *Harness) Name() string                     { return "claude" }
func (h *Harness) Version() string                  { return h.Installer.Version }
func (h *Harness) Install(ctx context.Context)      { h.Installer.Run(ctx) }
func (h *Harness) SignIn() bool                     { return true }
func (h *Harness) ToolName(relayName string) string { return ToolPrefix + relayName }

func (h *Harness) InstallState() (harness.State, string) {
	state, _, message := h.Installer.Status()
	return state, message
}

// Status runs `claude auth status`. Only a claude.ai sign-in serves
// requests.
func (h *Harness) Status(ctx context.Context, home string) (harness.AccountStatus, error) {
	binary, err := h.Installer.Path()
	if err != nil {
		return harness.AccountStatus{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	command := exec.CommandContext(ctx, binary, "auth", "status")
	command.Dir = home
	command.Env = Options{ConfigDir: home}.Environment(os.Environ())
	output, runErr := command.Output()
	var reported struct {
		LoggedIn         bool   `json:"loggedIn"`
		AuthMethod       string `json:"authMethod"`
		Email            string `json:"email"`
		SubscriptionType string `json:"subscriptionType"`
		LoginExpiresAt   any    `json:"loginExpiresAt"`
	}
	if err := json.Unmarshal(output, &reported); err != nil {
		if runErr != nil {
			return harness.AccountStatus{}, fmt.Errorf("claude auth status: %w", runErr)
		}
		return harness.AccountStatus{}, fmt.Errorf("claude auth status: %w", err)
	}
	status := harness.AccountStatus{
		SignedIn: reported.LoggedIn && reported.AuthMethod == "claude.ai",
		Method:   reported.AuthMethod,
		Email:    reported.Email,
		Plan:     reported.SubscriptionType,
	}
	if !reported.LoggedIn {
		status.Method = ""
	}
	if reported.LoginExpiresAt != nil {
		status.ExpiresAt = fmt.Sprint(reported.LoginExpiresAt)
	}
	return status, nil
}

func (h *Harness) Login(ctx context.Context, home string) (harness.LoginFlow, error) {
	binary, err := h.Installer.Path()
	if err != nil {
		return nil, err
	}
	return startLogin(ctx, binary, home)
}

func (h *Harness) Logout(ctx context.Context, home string) error {
	binary, err := h.Installer.Path()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	command := exec.CommandContext(ctx, binary, "auth", "logout")
	command.Dir = home
	command.Env = Options{ConfigDir: home}.Environment(os.Environ())
	if output, err := command.CombinedOutput(); err != nil {
		return failure.New(failure.Upstream, "claude auth logout: %v: %s", err, strings.TrimSpace(Clean(string(output))))
	}
	return nil
}

func (h *Harness) Models(ctx context.Context, home string) ([]harness.Model, error) {
	binary, err := h.Installer.Path()
	if err != nil {
		return nil, err
	}
	return ListModels(ctx, Options{Binary: binary, ConfigDir: home, WorkDir: home})
}

func (h *Harness) Start(ctx context.Context, launch harness.Launch) (harness.Session, error) {
	binary, err := h.Installer.Path()
	if err != nil {
		return nil, err
	}
	promptFile, err := h.promptFile(launch.System)
	if err != nil {
		return nil, failure.New(failure.Upstream, "write system prompt: %v", err)
	}
	options := Options{
		Binary:                 binary,
		ConfigDir:              launch.Home,
		WorkDir:                launch.WorkDir,
		Model:                  launch.Model,
		Effort:                 normalizeEffort(launch.Effort),
		AppendSystemPromptFile: promptFile,
		MCPConfig:              mcpConfig(launch.Relay),
		ToolTimeout:            launch.ToolTimeout,
		Resume:                 launch.Resume,
		ResumeAt:               launch.ResumeAt,
	}
	if options.Resume == "" {
		options.SessionID = newUUID()
	}
	start := h.Launch
	if start == nil {
		start = func(ctx context.Context, options Options) (Runner, error) { return Start(ctx, options) }
	}
	process, err := start(ctx, options)
	if err != nil {
		return nil, failure.New(failure.Upstream, "%v", err)
	}
	return newSession(process), nil
}

// ResumeReference resumes by session id in the same account and by
// transcript path from another one. A pruned transcript cannot resume.
func (h *Harness) ResumeReference(recordedHome, targetHome string, position harness.Position) (string, bool) {
	path, found := sessionFile(recordedHome, position.Session)
	if !found {
		return "", false
	}
	if filepath.Clean(recordedHome) == filepath.Clean(targetHome) {
		return position.Session, true
	}
	return path, true
}

// PruneSessions deletes transcripts older than maxAge.
func (h *Harness) PruneSessions(home string, maxAge time.Duration) (int, error) {
	matches, err := filepath.Glob(filepath.Join(home, "projects", "*", "*.jsonl"))
	if err != nil {
		return 0, err
	}
	removed := 0
	cutoff := time.Now().Add(-maxAge)
	for _, path := range matches {
		info, err := os.Stat(path)
		if err != nil || info.ModTime().After(cutoff) {
			continue
		}
		if err := os.Remove(path); err == nil {
			removed++
		}
	}
	return removed, nil
}

func sessionFile(home, sessionID string) (string, bool) {
	if sessionID == "" {
		return "", false
	}
	matches, err := filepath.Glob(filepath.Join(home, "projects", "*", sessionID+".jsonl"))
	if err != nil || len(matches) == 0 {
		return "", false
	}
	return matches[0], true
}

// mcpConfig is the --mcp-config JSON that points Claude Code at the relay.
func mcpConfig(endpoint harness.Relay) string {
	encoded, _ := json.Marshal(map[string]any{
		"mcpServers": map[string]any{
			relay.ServerName: map[string]any{
				"type":    "http",
				"url":     endpoint.URL,
				"headers": map[string]string{"Authorization": "Bearer " + endpoint.Secret},
			},
		},
	})
	return string(encoded)
}

// promptFile writes the appended system prompt once per distinct text.
func (h *Harness) promptFile(text string) (string, error) {
	sum := sha256.Sum256([]byte(text))
	path := filepath.Join(h.DataDir, "prompts", hex.EncodeToString(sum[:])+".txt")
	if _, err := os.Stat(path); err == nil {
		return path, nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return "", err
	}
	random := make([]byte, 4)
	if _, err := rand.Read(random); err != nil {
		return "", err
	}
	temporary := path + "." + hex.EncodeToString(random)
	if err := os.WriteFile(temporary, []byte(text), 0o600); err != nil {
		return "", err
	}
	return path, os.Rename(temporary, path)
}

func normalizeEffort(effort string) string {
	switch strings.ToLower(effort) {
	case "none", "minimal", "low":
		return "low"
	case "medium", "high", "xhigh", "max":
		return strings.ToLower(effort)
	default:
		return ""
	}
}

func newUUID() string {
	buffer := make([]byte, 16)
	if _, err := rand.Read(buffer); err != nil {
		panic(err)
	}
	buffer[6] = buffer[6]&0x0f | 0x40
	buffer[8] = buffer[8]&0x3f | 0x80
	encoded := hex.EncodeToString(buffer)
	return encoded[0:8] + "-" + encoded[8:12] + "-" + encoded[12:16] + "-" + encoded[16:20] + "-" + encoded[20:]
}
