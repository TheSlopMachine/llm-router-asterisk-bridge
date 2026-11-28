// Command asterisk-bridge serves Claude Code sessions to the llm-router
// plugin. See README.md.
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
	"github.com/TheSlopMachine/llm-router-asterisk-bridge/internal/claude"
	"github.com/TheSlopMachine/llm-router-asterisk-bridge/internal/conversation"
	"github.com/TheSlopMachine/llm-router-asterisk-bridge/internal/install"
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
	token         string
	claudeVersion string
	dataDir       string
	listen        string
	relayPort     int
	downloadURL   string
	maxLive       int
	idleTimeout   time.Duration
	toolTimeout   time.Duration
	sessionMaxAge time.Duration
}

func readConfiguration() (configuration, error) {
	config := configuration{
		token:         os.Getenv("ASTERISK_TOKEN"),
		claudeVersion: os.Getenv("ASTERISK_CLAUDE_VERSION"),
		dataDir:       environment("ASTERISK_DATA_DIR", "/data"),
		listen:        environment("ASTERISK_LISTEN", ":8080"),
		downloadURL:   environment("ASTERISK_DOWNLOAD_URL", install.DefaultBaseURL),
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
	config.idleTimeout = time.Duration(idleSeconds) * time.Second
	config.toolTimeout = time.Duration(toolSeconds) * time.Second
	config.sessionMaxAge = time.Duration(sessionDays) * 24 * time.Hour
	return config, nil
}

func run(logger *slog.Logger) error {
	config, err := readConfiguration()
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	installer := &install.Installer{
		Version:   config.claudeVersion,
		Directory: filepath.Join(config.dataDir, "bin"),
		BaseURL:   config.downloadURL,
		Client:    &http.Client{Timeout: 10 * time.Minute},
		Logger:    logger,
	}
	if err := installer.Validate(); err != nil {
		return err
	}
	go installer.Run(ctx)

	accounts := account.Store{Root: filepath.Join(config.dataDir, "accounts")}
	relayServer := relay.New()
	relayAddress := net.JoinHostPort("127.0.0.1", strconv.Itoa(config.relayPort))
	conversations, err := conversation.New(conversation.Config{
		DataDir:           config.dataDir,
		Accounts:          accounts,
		Binary:            installer.Path,
		RelayURL:          "http://" + relayAddress,
		MaxLivePerAccount: config.maxLive,
		IdleTimeout:       config.idleTimeout,
		ToolTimeout:       config.toolTimeout,
		SessionMaxAge:     config.sessionMaxAge,
		Start: func(ctx context.Context, options claude.Options) (conversation.Process, error) {
			return claude.Start(ctx, options)
		},
		Logger: logger,
	}, relayServer)
	if err != nil {
		return err
	}
	logins := &login.Manager{Binary: installer.Path, Accounts: accounts}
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

	api := &server.Server{
		Token:         config.token,
		Installer:     installer,
		Accounts:      accounts,
		Conversations: conversations,
		Logins:        logins,
		Logger:        logger,
	}
	servers := []*http.Server{
		{Addr: relayAddress, Handler: relayServer, ReadHeaderTimeout: 10 * time.Second},
		{Addr: config.listen, Handler: api.Handler(), ReadHeaderTimeout: 10 * time.Second},
	}
	failures := make(chan error, len(servers))
	for _, current := range servers {
		go func() {
			logger.Info("listening", "address", current.Addr)
			if err := current.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
				failures <- fmt.Errorf("serve %s: %w", current.Addr, err)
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
	for _, current := range servers {
		_ = current.Shutdown(shutdown)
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
