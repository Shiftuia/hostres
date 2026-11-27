// Package client implements the thin Go HTTP/Unix client for the hostres broker
// (docs/client-integration.md §5; FR-96).
package client

import (
	"errors"
	"fmt"

	"github.com/google/uuid"

	"github.com/Shiftuia/hostres/contractv1"
)

// Sentinel errors matched with errors.Is (docs/client-integration.md §5).
var (
	ErrUnavailable   = errors.New("hostres: daemon unavailable")
	ErrWaitTimeout   = errors.New("hostres: wait timed out")
	ErrSessionEnded  = errors.New("hostres: session ended")
	ErrCursorUnknown = errors.New("hostres: event cursor unknown")
	ErrUnknownLease  = errors.New("hostres: unknown lease")
)

// Error represents a structured non-2xx reply from the hostres daemon.
type Error struct {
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

func decodeAPIError(status int, raw []byte) *Error {
	if val, err := contractv1.Decode("error.schema.json", raw); err == nil {
		er := val.(*contractv1.ErrorReply)
		out := &Error{
			Code:    er.Code,
			Message: er.Message,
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
		Code:    contractv1.ErrorCodeInternal,
		Message: fmt.Sprintf("HTTP %d: %s", status, string(raw)),
	}
}
