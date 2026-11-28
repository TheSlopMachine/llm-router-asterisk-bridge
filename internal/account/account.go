// Package account keeps one Claude Code configuration directory per
// account slot. The sign-in Claude Code stores there never leaves it: the
// bridge reads only the status Claude Code reports.
package account

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"time"

	"github.com/TheSlopMachine/llm-router-asterisk-bridge/internal/claude"
)

// ErrSlot marks an invalid slot name.
var ErrSlot = errors.New("account slot must match ^[a-z0-9][a-z0-9-]{0,63}$")

var slotPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,63}$`)

// Store is the directory of account slots.
type Store struct {
	Root string
}

// ConfigDir returns the configuration directory of a slot and creates it.
func (s Store) ConfigDir(slot string) (string, error) {
	if !slotPattern.MatchString(slot) {
		return "", ErrSlot
	}
	directory := filepath.Join(s.Root, slot)
	if err := os.MkdirAll(directory, 0o700); err != nil {
		return "", err
	}
	return directory, nil
}

// Exists reports whether the slot has a directory.
func (s Store) Exists(slot string) bool {
	if !slotPattern.MatchString(slot) {
		return false
	}
	info, err := os.Stat(filepath.Join(s.Root, slot))
	return err == nil && info.IsDir()
}

// List returns every slot.
func (s Store) List() ([]string, error) {
	entries, err := os.ReadDir(s.Root)
	if errors.Is(err, os.ErrNotExist) {
		return []string{}, nil
	}
	if err != nil {
		return nil, err
	}
	slots := []string{}
	for _, entry := range entries {
		if entry.IsDir() && slotPattern.MatchString(entry.Name()) {
			slots = append(slots, entry.Name())
		}
	}
	return slots, nil
}

// Remove deletes a slot with its sign-in and sessions.
func (s Store) Remove(slot string) error {
	if !slotPattern.MatchString(slot) {
		return ErrSlot
	}
	return os.RemoveAll(filepath.Join(s.Root, slot))
}

// SessionFile finds the transcript of a session in a slot.
func (s Store) SessionFile(slot, sessionID string) (string, bool) {
	if !slotPattern.MatchString(slot) {
		return "", false
	}
	matches, err := filepath.Glob(filepath.Join(s.Root, slot, "projects", "*", sessionID+".jsonl"))
	if err != nil || len(matches) == 0 {
		return "", false
	}
	return matches[0], true
}

// PruneSessions deletes transcripts older than maxAge in every slot.
func (s Store) PruneSessions(maxAge time.Duration) (int, error) {
	matches, err := filepath.Glob(filepath.Join(s.Root, "*", "projects", "*", "*.jsonl"))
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

// Status is what `claude auth status` reports.
type Status struct {
	LoggedIn         bool   `json:"logged_in"`
	AuthMethod       string `json:"auth_method"`
	Email            string `json:"email,omitempty"`
	SubscriptionType string `json:"subscription_type,omitempty"`
	LoginExpiresAt   string `json:"login_expires_at,omitempty"`
}

// ReadStatus runs `claude auth status` for a slot.
func (s Store) ReadStatus(ctx context.Context, binary, slot string) (Status, error) {
	directory, err := s.ConfigDir(slot)
	if err != nil {
		return Status{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	command := exec.CommandContext(ctx, binary, "auth", "status")
	command.Dir = directory
	command.Env = claude.Options{ConfigDir: directory}.Environment(os.Environ())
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
			return Status{}, fmt.Errorf("claude auth status: %w", runErr)
		}
		return Status{}, fmt.Errorf("claude auth status: %w", err)
	}
	status := Status{
		LoggedIn:         reported.LoggedIn,
		AuthMethod:       reported.AuthMethod,
		Email:            reported.Email,
		SubscriptionType: reported.SubscriptionType,
	}
	if reported.LoginExpiresAt != nil {
		status.LoginExpiresAt = fmt.Sprint(reported.LoginExpiresAt)
	}
	return status, nil
}
