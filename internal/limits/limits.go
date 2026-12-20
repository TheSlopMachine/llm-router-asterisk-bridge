// Package limits keeps the latest usage limit windows of each account, as
// the harness reported them. The store lives in memory: a restart starts
// empty until the next report.
package limits

import (
	"sync"
	"time"

	"github.com/TheSlopMachine/llm-router-asterisk-bridge/internal/failure"
	"github.com/TheSlopMachine/llm-router-asterisk-bridge/internal/harness"
)

// Store holds the windows of every account.
type Store struct {
	mutex    sync.Mutex
	accounts map[string]*account
	now      func() time.Time
}

type account struct {
	windows map[string]Window
	order   []string
}

// Window is one window with the time it was reported.
type Window struct {
	harness.Window
	// UpdatedAt is the Unix time of the report.
	UpdatedAt int64 `json:"updated_at"`
}

// New returns an empty store.
func New() *Store {
	return &Store{accounts: map[string]*account{}, now: time.Now}
}

// Record replaces the windows of an account that share a name with the
// reported ones.
func (s *Store) Record(slot string, windows []harness.Window) {
	s.mutex.Lock()
	defer s.mutex.Unlock()
	entry, found := s.accounts[slot]
	if !found {
		entry = &account{windows: map[string]Window{}}
		s.accounts[slot] = entry
	}
	updated := s.now().Unix()
	for _, window := range windows {
		if _, seen := entry.windows[window.Name]; !seen {
			entry.order = append(entry.order, window.Name)
		}
		entry.windows[window.Name] = Window{Window: window, UpdatedAt: updated}
	}
}

// RecordFailure records the window a rate limit failure names as rejected.
// Other failures change nothing.
func (s *Store) RecordFailure(slot string, failed *failure.Error) {
	if failed.Code != failure.RateLimit || failed.Window == "" {
		return
	}
	s.mutex.Lock()
	entry, found := s.accounts[slot]
	var known Window
	if found {
		known = entry.windows[failed.Window]
	}
	s.mutex.Unlock()
	window := known.Window
	window.Name = failed.Window
	window.Status = "rejected"
	if failed.ResetAt > 0 {
		window.ResetsAt = failed.ResetAt
	}
	s.Record(slot, []harness.Window{window})
}

// Get returns the windows of an account in first-reported order. A window
// whose reset time passed is left out: its reading no longer holds.
func (s *Store) Get(slot string) []Window {
	s.mutex.Lock()
	defer s.mutex.Unlock()
	result := []Window{}
	entry, found := s.accounts[slot]
	if !found {
		return result
	}
	now := s.now().Unix()
	for _, name := range entry.order {
		window := entry.windows[name]
		if window.ResetsAt > 0 && window.ResetsAt <= now {
			continue
		}
		result = append(result, window)
	}
	return result
}

// Forget drops the windows of an account after its sign-in changed.
func (s *Store) Forget(slot string) {
	s.mutex.Lock()
	defer s.mutex.Unlock()
	delete(s.accounts, slot)
}
