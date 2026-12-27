// Command asterisk-bridge serves the sessions of an agent CLI to an
// llm-router plugin. See README.md.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"syscall"
	"time"

	"github.com/TheSlopMachine/llm-router-asterisk-bridge/internal/account"
	"github.com/TheSlopMachine/llm-router-asterisk-bridge/internal/conversation"
	"github.com/TheSlopMachine/llm-router-asterisk-bridge/internal/harness"
	"github.com/TheSlopMachine/llm-router-asterisk-bridge/internal/harness/claudecode"
	"github.com/TheSlopMachine/llm-router-asterisk-bridge/internal/harness/codex"
	"github.com/TheSlopMachine/llm-router-asterisk-bridge/internal/harness/opencode"
	"github.com/TheSlopMachine/llm-router-asterisk-bridge/internal/limits"
	"github.com/TheSlopMachine/llm-router-asterisk-bridge/internal/login"
	"github.com/TheSlopMachine/llm-router-asterisk-bridge/internal/relay"
	"github.com/TheSlopMachine/llm-router-asterisk-bridge/internal/server"
)

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	if err := run(logger); err != nil {
		logger.Error("bridge stopped", "error", err)
		os.Exit(1)
	}
}

type configuration struct {
	harness        string
	token          string
	dataDir        string
	listen         string
	relayPort      int
	maxLive        int
	idleTimeout    time.Duration
	toolTimeout    time.Duration
	sessionMaxAge  time.Duration
	anonymizeTools bool
}

func readConfiguration() (configuration, error) {
	config := configuration{
		harness: os.Getenv("ASTERISK_HARNESS"),
		token:   os.Getenv("ASTERISK_TOKEN"),
		dataDir: environment("ASTERISK_DATA_DIR", "/data"),
		listen:  environment("ASTERISK_LISTEN", ":8080"),
	}
	if len(config.token) < 32 {
		return config, errors.New("ASTERISK_TOKEN must hold at least 32 characters")
	}
	var err error
	if config.relayPort, err = number("ASTERISK_RELAY_PORT", 8081); err != nil {
		return config, err
	}
	if config.maxLive, err = number("ASTERISK_MAX_LIVE_PER_ACCOUNT", 4); err != nil {
		return config, err
	}
	idleSeconds, err := number("ASTERISK_IDLE_SECONDS", 1800)
	if err != nil {
		return config, err
	}
	toolSeconds, err := number("ASTERISK_TOOL_WAIT_SECONDS", 1800)
	if err != nil {
		return config, err
	}
	sessionDays, err := number("ASTERISK_SESSION_DAYS", 7)
	if err != nil {
		return config, err
	}
	config.anonymizeTools, err = boolean("ASTERISK_ANONYMIZE_TOOLS", false)
	if err != nil {
		return config, err
	}
	config.idleTimeout = time.Duration(idleSeconds) * time.Second
	config.toolTimeout = time.Duration(toolSeconds) * time.Second
	config.sessionMaxAge = time.Duration(sessionDays) * 24 * time.Hour
	return config, nil
}

// newHarness builds the harness the image serves.
func newHarness(name, dataDir string, logger *slog.Logger) (harness.Harness, error) {
	switch name {
	case "claude":
		installer := &claudecode.Installer{
			Version:   os.Getenv("ASTERISK_CLAUDE_VERSION"),
			Directory: filepath.Join(dataDir, "bin"),
			BaseURL:   environment("ASTERISK_DOWNLOAD_URL", claudecode.DefaultBaseURL),
			Client:    &http.Client{Timeout: 10 * time.Minute},
			Logger:    logger,
		}
		if err := installer.Validate(); err != nil {
			return nil, err
		}
		return &claudecode.Harness{Installer: installer, DataDir: dataDir}, nil
	case "codex":
		return &codex.Harness{
			Binary:         environment("ASTERISK_CODEX_BINARY", "/usr/local/bin/codex-app-server"),
			CurrentVersion: os.Getenv("ASTERISK_HARNESS_VERSION"),
		}, nil
	case "opencode":
		return &opencode.Harness{
			Binary:         environment("ASTERISK_OPENCODE_BINARY", "/usr/local/bin/opencode"),
			CurrentVersion: os.Getenv("ASTERISK_HARNESS_VERSION"),
		}, nil
	default:
		return nil, fmt.Errorf("ASTERISK_HARNESS %q is not one of claude, codex, opencode", name)
	}
}

func run(logger *slog.Logger) error {
	config, err := readConfiguration()
	if err != nil {
		return err
	}
	current, err := newHarness(config.harness, config.dataDir, logger)
	if err != nil {
		return err
	}
	logger = logger.With("harness", current.Name())
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go current.Install(ctx)

	accounts := account.Store{Root: filepath.Join(config.dataDir, "accounts")}
	relayServer := relay.New()
	relayAddress := net.JoinHostPort("127.0.0.1", strconv.Itoa(config.relayPort))
	windows := limits.New()
	conversations, err := conversation.New(conversation.Config{
		DataDir:           config.dataDir,
		Accounts:          accounts,
		Harness:           current,
		RelayURL:          "http://" + relayAddress,
		MaxLivePerAccount: config.maxLive,
		IdleTimeout:       config.idleTimeout,
		ToolTimeout:       config.toolTimeout,
		SessionMaxAge:     config.sessionMaxAge,
		AnonymizeTools:    config.anonymizeTools,
		Limits:            windows,
		Logger:            logger,
	}, relayServer)
	if err != nil {
		return err
	}
	logins := &login.Manager{Harness: current, Accounts: accounts}
	api := &server.Server{
		Token:         config.token,
		Harness:       current,
		Accounts:      accounts,
		Conversations: conversations,
		Logins:        logins,
		Limits:        windows,
		Logger:        logger,
	}
	logins.OnSuccess = api.Forget
	go conversations.Run(ctx)
	go func() {
		ticker := time.NewTicker(time.Minute)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				logins.Expire()
			}
		}
	}()

	servers := []*http.Server{
		{Addr: relayAddress, Handler: relayServer, ReadHeaderTimeout: 10 * time.Second},
		{Addr: config.listen, Handler: api.Handler(), ReadHeaderTimeout: 10 * time.Second},
	}
	failures := make(chan error, len(servers))
	for _, listener := range servers {
		go func() {
			logger.Info("listening", "address", listener.Addr)
			if err := listener.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
				failures <- fmt.Errorf("serve %s: %w", listener.Addr, err)
			}
		}()
	}
	select {
	case <-ctx.Done():
	case err := <-failures:
		stop()
		return err
	}
	shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for _, listener := range servers {
		_ = listener.Shutdown(shutdown)
	}
	return nil
}

func environment(name, fallback string) string {
	if value := os.Getenv(name); value != "" {
		return value
	}
	return fallback
}

func number(name string, fallback int) (int, error) {
	value := os.Getenv(name)
	if value == "" {
		return fallback, nil
	}
	parsed, err := strconv.Atoi(value)
	if err != nil || parsed <= 0 {
		return 0, fmt.Errorf("%s must be a positive whole number", name)
	}
	return parsed, nil
}

func boolean(name string, fallback bool) (bool, error) {
	value := os.Getenv(name)
	if value == "" {
		return fallback, nil
	}
	parsed, err := strconv.ParseBool(value)
	if err != nil {
		return false, fmt.Errorf("%s must be a boolean (true or false)", name)
	}
	return parsed, nil
}
