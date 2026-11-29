package enum

// The wire facts a client needs besides the message shapes. They are data here
// so that no client copies them from prose; tests hold the limits equal to the
// schemas of contracts/v1.

// ActorCLI is the actor the hostres command line sends unless told otherwise.
// It is the only actor hostres itself emits: every other name is the caller's.
const ActorCLI = "cli"

// The wire namespace: routes live under /v1/, a client names the namespace it
// speaks in the VersionHeader request header, and every reply carries
// WireVersion. The version of the schema content is ContractMajor,
// ContractMinor and ContractPatch.
const (
	VersionHeader = "Hostres-Contract"
	WireMajor     = 1
	WireVersion   = "1.0"
)

// Exit codes of hostres run and hostres exec. A command that ran passes its own
// exit code through, or 128 plus its terminating signal number, so a payload can
// return any of these too. The operator commands exit ExitSuccess or
// ExitFailure.
const (
	ExitSuccess = 0
	// ExitFailure is an operator command that did not do what was asked.
	ExitFailure = 1
	// ExitUsage is bad arguments, a bad lease environment or a command that cannot be started.
	ExitUsage = 2
	// ExitRejected is a lease request the broker rejected, or one above the inherited lease.
	ExitRejected = 65
	// ExitUnavailable is an unreachable or failing broker.
	ExitUnavailable = 69
	// ExitTempFail is a wait timeout.
	ExitTempFail = 75
	// ExitLeaseLost is a lease lost or denied before the command started, or an interrupted wait.
	ExitLeaseLost = 77
	// ExitInterrupted is Ctrl-C of a command running as a service unit.
	ExitInterrupted = 130
)

// Names: tenants and actors. Lengths of the schemas count characters; a name is
// also limited in UTF-8 bytes and excludes dot, slash and backslash.
const (
	MinNameLength = 1
	MaxNameLength = 64
	MaxNameBytes  = 255
)

// String lengths of the requests and replies, in characters.
const (
	MinRequestIDLength = 1
	MaxRequestIDLength = 128
	MinLabelLength     = 1
	MaxLabelLength     = 200
	MaxNoteLength      = 500
	MaxEndpointLength  = 512
	MaxHostIDLength    = 63
	MaxUnitNameLength  = 255
	MinSecretLength    = 32
	MaxSecretLength    = 64
)

// Numeric limits of sessions, leases, switches and replies.
const (
	MinTTLSeconds     = 10
	MaxTTLSeconds     = 600
	DefaultTTLSeconds = 60

	MinCPUTokens = 0
	MaxCPUTokens = 256
	MinMemMiB    = 0
	MaxMemMiB    = 1048576

	MinHoldSeconds        = 1
	MaxHoldSeconds        = 604800
	MinWaitTimeoutSeconds = 0
	MaxWaitTimeoutSeconds = 604800

	// MaxLeasePollSeconds bounds wait_s of a lease long poll.
	MaxLeasePollSeconds = 60

	MinCPUCapacityTokens = 1
	MaxCPUCapacityTokens = 256

	MinRetryAfterSeconds = 1
	MaxRetryAfterSeconds = 3600
)

// Routing exceptions: a request that reaches no route of the contract answers
// invalid_request with one of these statuses instead of 400.
const (
	// StatusUnknownRoute answers a path outside the route table, and a method
	// that a route does not take unless StatusMethodNotAllowed applies.
	StatusUnknownRoute = 404
	// StatusMethodNotAllowed answers another method than GET on the URL of one lease.
	StatusMethodNotAllowed = 405
)

// HTTPStatuses returns the HTTP statuses a reply with this error code can have,
// the routing exceptions included, in a slice the caller owns, or nil for a code
// this version does not know.
func HTTPStatuses(code ErrorCode) []int {
	switch code {
	case ErrorCodeInvalidRequest:
		return []int{400, StatusUnknownRoute, StatusMethodNotAllowed}
	case ErrorCodeUnauthorized:
		return []int{401}
	case ErrorCodeForbidden, ErrorCodeNotOwner, ErrorCodeNotPlaced:
		return []int{403}
	case ErrorCodeUnknownSession, ErrorCodeUnknownLease:
		return []int{404}
	case ErrorCodeIdempotencyConflict, ErrorCodeInvalidTransition:
		return []int{409}
	case ErrorCodeSessionEnded, ErrorCodeLeaseReleased, ErrorCodeLeaseExpired, ErrorCodeLeaseCancelled,
		ErrorCodeLeaseTimedOut, ErrorCodeLeaseRevoked, ErrorCodeCursorUnknown:
		return []int{410}
	case ErrorCodeLeaseRejected:
		return []int{422}
	case ErrorCodeUnsupportedVersion:
		return []int{426}
	case ErrorCodeDaemonRecovering:
		return []int{503}
	case ErrorCodeInternal:
		return []int{500, 503}
	default:
		return nil
	}
}
