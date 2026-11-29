// Package login runs at most one sign-in per account through the harness
// and reports its progress to the dashboard.
package login

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/TheSlopMachine/llm-router-asterisk-bridge/internal/account"
	"github.com/TheSlopMachine/llm-router-asterisk-bridge/internal/failure"
	"github.com/TheSlopMachine/llm-router-asterisk-bridge/internal/harness"
)

// State is the progress of one sign-in.
type State string

// Sign-in states.
const (
	None State = "none"
	// Waiting: the person follows the prompt.
	Waiting   State = "waiting"
	Succeeded State = "succeeded"
	Failed    State = "failed"
)

// Status is what the dashboard shows for a sign-in.
type Status struct {
	State   State                `json:"state"`
	Prompt  *harness.LoginPrompt `json:"prompt,omitempty"`
	Message string               `json:"message,omitempty"`
}

const flowLifetime = 15 * time.Minute

// Manager runs at most one sign-in per account.
type Manager struct {
	Harness  harness.Harness
	Accounts account.Store
	// OnSuccess runs once after an account signs in.
	OnSuccess func(slot string)

	mutex sync.Mutex
	flows map[string]*entry
}

type entry struct {
	flow    harness.LoginFlow
	status  Status
	started time.Time
}

// Start begins a sign-in.
func (m *Manager) Start(ctx context.Context, slot string) (Status, error) {
	if !m.Harness.SignIn() {
		return Status{}, failure.New(failure.InvalidRequest, "this harness needs no sign-in")
	}
	home, err := m.Accounts.Home(slot)
	if err != nil {
		return Status{}, failure.New(failure.InvalidRequest, "%v", err)
	}
	m.Cancel(slot)
	flow, err := m.Harness.Login(ctx, home)
	if err != nil {
		return Status{}, err
	}
	prompt := flow.Prompt()
	status := Status{State: Waiting, Prompt: &prompt}
	m.mutex.Lock()
	if m.flows == nil {
		m.flows = map[string]*entry{}
	}
	m.flows[slot] = &entry{flow: flow, status: status, started: time.Now()}
	m.mutex.Unlock()
	return status, nil
}

// SubmitCode types the code into the waiting sign-in and returns the
// outcome.
func (m *Manager) SubmitCode(ctx context.Context, slot, code string) (Status, error) {
	code = strings.TrimSpace(code)
	if code == "" || len(code) > 1024 || strings.IndexFunc(code, unicode.IsControl) >= 0 {
		return Status{}, failure.New(failure.InvalidRequest, "the code must be one line of printable text")
	}
	current := m.waiting(slot)
	if current == nil {
		return Status{}, failure.New(failure.NotFound, "no sign-in waits for a code on this account")
	}
	err := current.flow.Submit(ctx, code)
	if errors.Is(err, harness.ErrNoCode) {
		return Status{}, failure.New(failure.InvalidRequest, "this sign-in completes on its own: enter the code on the sign-in page")
	}
	return m.finish(ctx, slot, current, err), nil
}

// Status returns the sign-in state of an account. A device sign-in that
// ended is verified here.
func (m *Manager) Status(ctx context.Context, slot string) Status {
	current := m.waiting(slot)
	if current != nil {
		select {
		case <-current.flow.Done():
			return m.finish(ctx, slot, current, current.flow.Err())
		default:
		}
	}
	m.mutex.Lock()
	defer m.mutex.Unlock()
	found := m.flows[slot]
	if found == nil || time.Since(found.started) > flowLifetime {
		return Status{State: None}
	}
	return found.status
}

func (m *Manager) waiting(slot string) *entry {
	m.mutex.Lock()
	defer m.mutex.Unlock()
	current := m.flows[slot]
	if current == nil || current.status.State != Waiting {
		return nil
	}
	return current
}

// finish closes the flow and checks the account the harness reports.
func (m *Manager) finish(ctx context.Context, slot string, current *entry, outcome error) Status {
	current.flow.Close()
	status := m.verify(ctx, slot, outcome)
	m.mutex.Lock()
	if m.flows[slot] == current {
		current.status = status
	}
	m.mutex.Unlock()
	if status.State == Succeeded && m.OnSuccess != nil {
		m.OnSuccess(slot)
	}
	return status
}

func (m *Manager) verify(ctx context.Context, slot string, outcome error) Status {
	home, err := m.Accounts.Home(slot)
	if err != nil {
		return Status{State: Failed, Message: err.Error()}
	}
	reported, err := m.Harness.Status(ctx, home)
	switch {
	case err != nil:
		return Status{State: Failed, Message: "sign-in status unknown: " + err.Error()}
	case reported.SignedIn:
		return Status{State: Succeeded, Message: "signed in"}
	case reported.Method != "":
		return Status{State: Failed, Message: "signed in with " + reported.Method + ", which cannot serve requests"}
	case outcome != nil:
		return Status{State: Failed, Message: outcome.Error()}
	default:
		return Status{State: Failed, Message: "the sign-in reported success but the account is not signed in"}
	}
}

// Cancel stops the sign-in of an account.
func (m *Manager) Cancel(slot string) {
	m.mutex.Lock()
	current := m.flows[slot]
	delete(m.flows, slot)
	m.mutex.Unlock()
	if current != nil {
		current.flow.Close()
	}
}

// Expire cancels sign-ins left waiting too long.
func (m *Manager) Expire() {
	m.mutex.Lock()
	var stale []string
	for slot, current := range m.flows {
		if time.Since(current.started) > flowLifetime {
			stale = append(stale, slot)
		}
	}
	m.mutex.Unlock()
	for _, slot := range stale {
		m.Cancel(slot)
	}
}
