// The wire facts of the leaf contractv1/enum, for callers that import this
// package alone.

package contractv1

import "github.com/Shiftuia/hostres/contractv1/enum"

// Names, versions, exit codes and limits; the leaf documents each.
const (
	ActorCLI              = enum.ActorCLI
	VersionHeader         = enum.VersionHeader
	WireMajor             = enum.WireMajor
	WireVersion           = enum.WireVersion
	ExitSuccess           = enum.ExitSuccess
	ExitFailure           = enum.ExitFailure
	ExitUsage             = enum.ExitUsage
	ExitRejected          = enum.ExitRejected
	ExitUnavailable       = enum.ExitUnavailable
	ExitTempFail          = enum.ExitTempFail
	ExitLeaseLost         = enum.ExitLeaseLost
	ExitInterrupted       = enum.ExitInterrupted
	MinNameLength         = enum.MinNameLength
	MaxNameLength         = enum.MaxNameLength
	MaxNameBytes          = enum.MaxNameBytes
	MinRequestIDLength    = enum.MinRequestIDLength
	MaxRequestIDLength    = enum.MaxRequestIDLength
	MinLabelLength        = enum.MinLabelLength
	MaxLabelLength        = enum.MaxLabelLength
	MaxNoteLength         = enum.MaxNoteLength
	MaxEndpointLength     = enum.MaxEndpointLength
	MaxHostIDLength       = enum.MaxHostIDLength
	MaxUnitNameLength     = enum.MaxUnitNameLength
	MinSecretLength       = enum.MinSecretLength
	MaxSecretLength       = enum.MaxSecretLength
	MinTTLSeconds         = enum.MinTTLSeconds
	MaxTTLSeconds         = enum.MaxTTLSeconds
	DefaultTTLSeconds     = enum.DefaultTTLSeconds
	MinCPUTokens          = enum.MinCPUTokens
	MaxCPUTokens          = enum.MaxCPUTokens
	MinMemMiB             = enum.MinMemMiB
	MaxMemMiB             = enum.MaxMemMiB
	MinHoldSeconds        = enum.MinHoldSeconds
	MaxHoldSeconds        = enum.MaxHoldSeconds
	MinWaitTimeoutSeconds = enum.MinWaitTimeoutSeconds
	MaxWaitTimeoutSeconds = enum.MaxWaitTimeoutSeconds
	MaxLeasePollSeconds   = enum.MaxLeasePollSeconds
	MinCPUCapacityTokens  = enum.MinCPUCapacityTokens
	MaxCPUCapacityTokens  = enum.MaxCPUCapacityTokens
	MinRetryAfterSeconds  = enum.MinRetryAfterSeconds
	MaxRetryAfterSeconds  = enum.MaxRetryAfterSeconds
	ContractMajor         = enum.ContractMajor
	ContractMinor         = enum.ContractMinor
	ContractPatch         = enum.ContractPatch
)

// The routing exceptions; the leaf documents each.
const (
	StatusUnknownRoute     = enum.StatusUnknownRoute
	StatusMethodNotAllowed = enum.StatusMethodNotAllowed
)

// HTTPStatuses returns the HTTP statuses a reply with this error code can have,
// or nil for a code this version does not know.
func HTTPStatuses(code ErrorCode) []int { return enum.HTTPStatuses(code) }
