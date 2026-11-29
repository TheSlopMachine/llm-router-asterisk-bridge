package codex

import (
	"context"
	"encoding/json"
	"errors"
	"sync"

	"github.com/TheSlopMachine/llm-router-asterisk-bridge/internal/failure"
	"github.com/TheSlopMachine/llm-router-asterisk-bridge/internal/harness"
)

// deviceFlow is one ChatGPT device sign-in. The person opens the
// verification URL and enters the user code; Codex completes the sign-in on
// its own and stores it in the account's CODEX_HOME. The bridge never reads
// the tokens.
type deviceFlow struct {
	client  *client
	prompt  harness.LoginPrompt
	loginID string
	done    chan struct{}
	err     error
	once    sync.Once
}

// Login starts a device sign-in in a dedicated app server that lives until
// the sign-in ends.
func (h *Harness) Login(ctx context.Context, home string) (harness.LoginFlow, error) {
	if state, message := h.InstallState(); state != harness.Ready {
		return nil, failure.New(failure.NotReady, "%s", message)
	}
	current, err := startClient(ctx, h.Binary, arguments(baseConfig()), h.environment(home), home, refuse)
	if err != nil {
		return nil, failure.New(failure.Upstream, "%v", err)
	}
	var started struct {
		LoginID         string `json:"loginId"`
		VerificationURL string `json:"verificationUrl"`
		UserCode        string `json:"userCode"`
	}
	if err := current.call(ctx, "account/login/start", map[string]any{"type": "chatgptDeviceCode"}, &started); err != nil {
		current.Kill()
		return nil, failure.New(failure.Upstream, "codex sign-in: %v", err)
	}
	if started.VerificationURL == "" || started.UserCode == "" {
		current.Kill()
		return nil, failure.New(failure.Upstream, "codex returned no device code")
	}
	flow := &deviceFlow{
		client:  current,
		prompt:  harness.LoginPrompt{Kind: harness.DeviceLogin, URL: started.VerificationURL, UserCode: started.UserCode},
		loginID: started.LoginID,
		done:    make(chan struct{}),
	}
	go flow.watch()
	return flow, nil
}

func (f *deviceFlow) watch() {
	completed := false
	for notification := range f.client.notifications {
		if notification.Method != "account/login/completed" {
			continue
		}
		var outcome struct {
			LoginID *string `json:"loginId"`
			Success bool    `json:"success"`
			Error   *string `json:"error"`
		}
		if json.Unmarshal(notification.Params, &outcome) != nil {
			continue
		}
		if outcome.LoginID != nil && *outcome.LoginID != f.loginID {
			continue
		}
		if !outcome.Success {
			message := "the sign-in failed"
			if outcome.Error != nil && *outcome.Error != "" {
				message = *outcome.Error
			}
			f.err = errors.New(message)
		}
		completed = true
		break
	}
	if !completed {
		f.err = errors.New("codex ended before the sign-in completed: " + f.client.Failure())
	}
	f.finish()
	for range f.client.notifications {
	}
}

func (f *deviceFlow) finish() { f.once.Do(func() { close(f.done) }) }

func (f *deviceFlow) Prompt() harness.LoginPrompt { return f.prompt }

func (f *deviceFlow) Submit(context.Context, string) error { return harness.ErrNoCode }

func (f *deviceFlow) Done() <-chan struct{} { return f.done }

func (f *deviceFlow) Err() error {
	select {
	case <-f.done:
		return f.err
	default:
		return nil
	}
}

func (f *deviceFlow) Close() { f.client.Close() }
