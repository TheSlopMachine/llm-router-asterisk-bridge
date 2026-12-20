// Package failure holds the error codes the bridge API returns. The plugin
// branches on Code, never on Message.
package failure

import (
	"fmt"
	"net/http"
)

// Code names one kind of failure.
type Code string

// Failure codes.
const (
	// InvalidRequest: the request cannot be served as sent.
	InvalidRequest Code = "invalid_request"
	// NotSignedIn: the account has no valid sign-in.
	NotSignedIn Code = "not_signed_in"
	// RateLimit: the account reached a subscription limit until ResetAt.
	RateLimit Code = "rate_limit"
	// Billing: the subscription does not cover the request.
	Billing Code = "billing"
	// Overloaded: the upstream is overloaded.
	Overloaded Code = "overloaded"
	// Busy: every allowed account runs its maximum of conversations.
	Busy Code = "busy"
	// NotReady: Claude Code is still installing.
	NotReady Code = "not_ready"
	// NotFound: the account or the resource does not exist.
	NotFound Code = "not_found"
	// Upstream: Claude Code failed in another way.
	Upstream Code = "upstream_error"
)

// Status is the HTTP status of the code.
func (c Code) Status() int {
	switch c {
	case InvalidRequest:
		return http.StatusBadRequest
	case NotSignedIn:
		return http.StatusUnauthorized
	case Billing:
		return http.StatusPaymentRequired
	case NotFound:
		return http.StatusNotFound
	case RateLimit:
		return http.StatusTooManyRequests
	case Overloaded, Busy, NotReady:
		return http.StatusServiceUnavailable
	default:
		return http.StatusBadGateway
	}
}

// AccountScoped reports whether the code concerns one account, so another
// account may still answer.
func (c Code) AccountScoped() bool {
	return c == RateLimit || c == Billing || c == NotSignedIn
}

// Error is a failure with the account it concerns.
type Error struct {
	Code    Code   `json:"code"`
	Message string `json:"message"`
	Account string `json:"account,omitempty"`
	// ResetAt is the Unix time a rate limit ends, when known.
	ResetAt int64 `json:"reset_at,omitempty"`
	// Window names the limit window a rate limit hit, as in the limits
	// endpoint.
	Window string `json:"window,omitempty"`
}

func (e *Error) Error() string { return string(e.Code) + ": " + e.Message }

// New returns a failure without an account.
func New(code Code, format string, arguments ...any) *Error {
	return &Error{Code: code, Message: fmt.Sprintf(format, arguments...)}
}
