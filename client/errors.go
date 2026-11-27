// Package client implements the thin Go HTTP/Unix client for the hostres broker
// (docs/client-integration.md §5; FR-96).
package client

import (
	"errors"
	"fmt"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/Shiftuia/hostres/contractv1"
)

// Sentinel errors matched with errors.Is (docs/client-integration.md §5).
var (
	ErrUnavailable    = errors.New("hostres: daemon unavailable")
	ErrWaitTimeout    = errors.New("hostres: wait timed out")
	ErrSessionEnded   = errors.New("hostres: session ended")
	ErrCursorUnknown  = errors.New("hostres: event cursor unknown")
	ErrUnknownLease   = errors.New("hostres: unknown lease")
	ErrOutcomeUnknown = errors.New("hostres: request outcome unknown after transport error")
)

// Error represents a structured non-2xx reply from the hostres daemon.
type Error struct {
	StatusCode       int
	Code             contractv1.ErrorCode
	Message          string
	LeaseID          uuid.UUID
	LeaseState       contractv1.LeaseState
	EndReason        contractv1.EndReason
	SessionEndReason contractv1.SessionEndReason
	RetryAfterS      int
}

func (e *Error) Error() string {
	if e.Message != "" {
		return fmt.Sprintf("hostres %s: %s", e.Code, e.Message)
	}
	return fmt.Sprintf("hostres %s", e.Code)
}

// Unwrap maps contract error codes onto their matching package sentinels.
func (e *Error) Unwrap() error {
	switch e.Code {
	case contractv1.ErrorCodeSessionEnded:
		return ErrSessionEnded
	case contractv1.ErrorCodeUnknownLease:
		return ErrUnknownLease
	case contractv1.ErrorCodeCursorUnknown:
		return ErrCursorUnknown
	default:
		return nil
	}
}

// Retryable reports whether the wire contract classifies this error as retryable:
// daemon_recovering, or an unknown error code from a newer minor version with a 5xx HTTP status
// (contracts/README.md; error.schema.json).
func (e *Error) Retryable() bool {
	if e.Code == contractv1.ErrorCodeDaemonRecovering {
		return true
	}
	if !isKnownErrorCode(e.Code) {
		return e.StatusCode >= 500 && e.StatusCode < 600
	}
	return false
}

func isKnownErrorCode(code contractv1.ErrorCode) bool {
	switch code {
	case contractv1.ErrorCodeInvalidRequest,
		contractv1.ErrorCodeUnauthorized,
		contractv1.ErrorCodeForbidden,
		contractv1.ErrorCodeUnsupportedVersion,
		contractv1.ErrorCodeUnknownSession,
		contractv1.ErrorCodeSessionEnded,
		contractv1.ErrorCodeUnknownLease,
		contractv1.ErrorCodeNotOwner,
		contractv1.ErrorCodeLeaseReleased,
		contractv1.ErrorCodeLeaseExpired,
		contractv1.ErrorCodeLeaseCancelled,
		contractv1.ErrorCodeLeaseTimedOut,
		contractv1.ErrorCodeLeaseRejected,
		contractv1.ErrorCodeLeaseRevoked,
		contractv1.ErrorCodeInvalidTransition,
		contractv1.ErrorCodeIdempotencyConflict,
		contractv1.ErrorCodeNotPlaced,
		contractv1.ErrorCodeCursorUnknown,
		contractv1.ErrorCodeDaemonRecovering,
		contractv1.ErrorCodeInternal:
		return true
	default:
		return false
	}
}

func truncateUTF8(s string, maxLen int) string {
	if len(s) <= maxLen {
		return s
	}
	const ellipsis = "..."
	if maxLen <= len(ellipsis) {
		return ellipsis[:maxLen]
	}
	n := maxLen - len(ellipsis)
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n] + ellipsis
}

func decodeAPIError(status int, raw []byte) *Error {
	if val, err := contractv1.DecodeLenient("error.schema.json", raw); err == nil {
		er := val.(*contractv1.ErrorReply)
		out := &Error{
			StatusCode: status,
			Code:       er.Code,
			Message:    er.Message,
		}
		if er.LeaseID != nil {
			if id, err := uuid.Parse(string(*er.LeaseID)); err == nil {
				out.LeaseID = id
			}
		}
		if er.LeaseState != nil {
			out.LeaseState = *er.LeaseState
		}
		if er.EndReason != nil {
			out.EndReason = *er.EndReason
		}
		if er.SessionEndReason != nil {
			out.SessionEndReason = *er.SessionEndReason
		}
		if er.RetryAfterS != nil {
			out.RetryAfterS = *er.RetryAfterS
		}
		return out
	}
	return &Error{
		StatusCode: status,
		Code:       contractv1.ErrorCodeInternal,
		Message:    fmt.Sprintf("HTTP %d: %s", status, truncateUTF8(string(raw), 200)),
	}
}
