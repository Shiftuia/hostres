package contractv1

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"strconv"
	"unicode/utf8"
)

// parseSingleJSONObject verifies that data contains exactly one JSON object
// (surrounding whitespace allowed) and parses it with exact json.Number values.
func parseSingleJSONObject(data []byte) (map[string]any, error) {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return nil, errors.New("input must be a single JSON object")
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("trailing data after JSON object")
	}
	obj, ok := v.(map[string]any)
	if !ok || obj == nil {
		return nil, errors.New("input must be a JSON object")
	}
	return obj, nil
}

// decodeInto unmarshals data into dst with UseNumber so interface{} fields preserve integer precision.
func decodeInto[T any](data []byte) (*T, error) {
	var dst T
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	if err := dec.Decode(&dst); err != nil {
		return nil, err
	}
	return &dst, nil
}

// Primitive validation helpers.

func keySet(keys ...string) map[string]bool {
	m := make(map[string]bool, len(keys))
	for _, k := range keys {
		m[k] = true
	}
	return m
}

func checkObjectKeys(obj map[string]any, required []string, allowed map[string]bool) error {
	for k := range obj {
		if !allowed[k] {
			return fmt.Errorf("unknown member %q", k)
		}
	}
	for _, k := range required {
		if _, ok := obj[k]; !ok {
			return fmt.Errorf("missing required member %q", k)
		}
	}
	return nil
}

func asObject(v any) (map[string]any, error) {
	m, ok := v.(map[string]any)
	if !ok || m == nil {
		return nil, fmt.Errorf("expected object, got %T", v)
	}
	return m, nil
}

func asArray(v any, minItems int) ([]any, error) {
	a, ok := v.([]any)
	if !ok || a == nil {
		return nil, fmt.Errorf("expected array, got %T", v)
	}
	if len(a) < minItems {
		return nil, fmt.Errorf("array length %d < %d", len(a), minItems)
	}
	return a, nil
}

func asString(v any, minLen, maxLen int) (string, error) {
	s, ok := v.(string)
	if !ok {
		return "", fmt.Errorf("expected string, got %T", v)
	}
	n := utf8.RuneCountInString(s)
	if n < minLen {
		return "", fmt.Errorf("string length %d < %d", n, minLen)
	}
	if maxLen >= 0 && n > maxLen {
		return "", fmt.Errorf("string length %d > %d", n, maxLen)
	}
	return s, nil
}

func asInt(v any, hasMin bool, min int64, hasMax bool, max int64) (int64, error) {
	num, ok := v.(json.Number)
	if !ok {
		return 0, fmt.Errorf("expected integer, got %T", v)
	}
	s := num.String()
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		r, okRat := new(big.Rat).SetString(s)
		if !okRat || !r.IsInt() || !r.Num().IsInt64() {
			return 0, fmt.Errorf("expected integer, got %q", s)
		}
		n = r.Num().Int64()
	}
	if hasMin && n < min {
		return 0, fmt.Errorf("integer %d < %d", n, min)
	}
	if hasMax && n > max {
		return 0, fmt.Errorf("integer %d > %d", n, max)
	}
	return n, nil
}

func asBool(v any) (bool, error) {
	b, ok := v.(bool)
	if !ok {
		return false, fmt.Errorf("expected boolean, got %T", v)
	}
	return b, nil
}

func asEnum(v any, allowed map[string]bool) (string, error) {
	s, ok := v.(string)
	if !ok {
		return "", fmt.Errorf("expected string enum, got %T", v)
	}
	if !allowed[s] {
		return "", fmt.Errorf("invalid enum value %q", s)
	}
	return s, nil
}

func asNullable(v any, fn func(any) error) error {
	if v == nil {
		return nil
	}
	return fn(v)
}

func hasKey(obj map[string]any, key string) bool {
	_, ok := obj[key]
	return ok
}

// Common enum sets.

var (
	enumTenant = keySet(
		string(TenantFaro),
		string(TenantVideoStudio),
		string(TenantVariants),
		string(TenantAdhoc),
	)
	enumClass = keySet(
		string(ClassInteractive),
		string(ClassProd),
		string(ClassWork),
		string(ClassBg),
	)
	enumGPU = keySet(
		string(GPUNone),
		string(GPUExclusive),
	)
	enumMode = keySet(
		string(ModeCgroup),
		string(ModeSlots),
	)
	enumResource = keySet(
		string(ResourceCPU),
		string(ResourceMem),
		string(ResourceGPU),
	)
	enumSeverity = keySet(
		string(SeverityInfo),
		string(SeverityWarning),
		string(SeverityAlert),
	)
	enumLeaseState = keySet(
		string(LeaseStateQueued),
		string(LeaseStateGranted),
		string(LeaseStateDraining),
		string(LeaseStateReleased),
		string(LeaseStateExpired),
		string(LeaseStateCancelled),
		string(LeaseStateTimedOut),
		string(LeaseStateRejected),
		string(LeaseStateRevoked),
	)
	enumEndReason = keySet(
		string(EndReasonClientRelease),
		string(EndReasonClientCancel),
		string(EndReasonSessionClosed),
		string(EndReasonSessionExpired),
		string(EndReasonWaitTimeout),
		string(EndReasonHostReboot),
		string(EndReasonOperatorRevoke),
		string(EndReasonInfeasible),
		string(EndReasonClassNotAllowed),
	)
	enumPendingEndReason = keySet(
		string(PendingEndReasonClientRelease),
		string(PendingEndReasonSessionClosed),
		string(PendingEndReasonSessionExpired),
	)
	enumSessionState = keySet(
		string(SessionStateActive),
		string(SessionStateClosed),
		string(SessionStateExpired),
	)
	enumSessionEndReason = keySet(
		string(SessionEndReasonClientClose),
		string(SessionEndReasonTTLElapsed),
		string(SessionEndReasonPeerExited),
		string(SessionEndReasonHostReboot),
	)
	enumOutcome = keySet(
		string(OutcomeSuccess),
		string(OutcomeFailure),
		string(OutcomeAbandoned),
	)
	enumWaitReason = keySet(
		string(WaitReasonDaemonRecovering),
		string(WaitReasonEnforcementUnavailable),
		string(WaitReasonClassPaused),
		string(WaitReasonInteractiveTenantLimit),
		string(WaitReasonReservedForEarlier),
		string(WaitReasonGPUHeld),
		string(WaitReasonGPULockDelay),
		string(WaitReasonCPUCapacity),
		string(WaitReasonMemCapacity),
		string(WaitReasonMemLiveFloor),
		string(WaitReasonGrantPreparing),
	)
	enumActor = keySet(
		string(ActorDima),
		string(ActorRandy),
		string(ActorFaro),
		string(ActorHq),
		string(ActorCli),
		string(ActorSystem),
	)
	enumReasonCode = keySet(
		string(ReasonCodeMaintenance),
		string(ReasonCodeIncident),
		string(ReasonCodeDeploy),
		string(ReasonCodeCapacityChange),
		string(ReasonCodeTest),
		string(ReasonCodeOperatorRequest),
	)
	enumSwitchKey = keySet(
		string(SwitchKeyCPUCapacityTokens),
		string(SwitchKeyPauseInteractive),
		string(SwitchKeyPauseProd),
		string(SwitchKeyPauseWork),
		string(SwitchKeyPauseBg),
	)
	enumErrorCode = keySet(
		string(ErrorCodeInvalidRequest),
		string(ErrorCodeUnauthorized),
		string(ErrorCodeForbidden),
		string(ErrorCodeUnsupportedVersion),
		string(ErrorCodeUnknownSession),
		string(ErrorCodeSessionEnded),
		string(ErrorCodeUnknownLease),
		string(ErrorCodeNotOwner),
		string(ErrorCodeLeaseReleased),
		string(ErrorCodeLeaseExpired),
		string(ErrorCodeLeaseCancelled),
		string(ErrorCodeLeaseTimedOut),
		string(ErrorCodeLeaseRejected),
		string(ErrorCodeLeaseRevoked),
		string(ErrorCodeInvalidTransition),
		string(ErrorCodeIdempotencyConflict),
		string(ErrorCodeNotPlaced),
		string(ErrorCodeCursorUnknown),
		string(ErrorCodeDaemonRecovering),
		string(ErrorCodeInternal),
	)
	enumEventKind = keySet(
		string(KindSessionOpened),
		string(KindSessionClosed),
		string(KindSessionExpired),
		string(KindLeaseQueued),
		string(KindLeaseRejected),
		string(KindLeaseGranted),
		string(KindLeaseWaitChanged),
		string(KindLeaseReleased),
		string(KindLeaseCancelled),
		string(KindLeaseTimedOut),
		string(KindLeaseExpired),
		string(KindLeaseDraining),
		string(KindLeaseRevoked),
		string(KindLeaseZombie),
		string(KindHoldOverdue),
		string(KindLeaseWaitLong),
		string(KindLeaseMemThrottled),
		string(KindLeaseConfirmDenied),
		string(KindGPUUnleasedDetected),
		string(KindGPUUnleasedCleared),
		string(KindOrphanSlice),
		string(KindSwitchChanged),
		string(KindDaemonStarted),
		string(KindReclaimDone),
		string(KindEnforcementError),
		string(KindClockRebased),
		string(KindWriterStall),
	)
	enumHealthStatus = keySet(
		string(HealthStatusOk),
		string(HealthStatusDegraded),
		string(HealthStatusFailing),
	)
	enumHealthCheck = keySet(
		string(HealthChecksElemCheckDbWritable),
		string(HealthChecksElemCheckDbusReachable),
		string(HealthChecksElemCheckModePrerequisites),
		string(HealthChecksElemCheckClassSlicesPresent),
		string(HealthChecksElemCheckGPUScan),
		string(HealthChecksElemCheckRecoveryDone),
		string(HealthChecksElemCheckClockMonotonic),
	)
	enumHealthResult = keySet(
		string(HealthChecksElemResultOk),
		string(HealthChecksElemResultFailed),
		string(HealthChecksElemResultNotApplicable),
	)
	enumReleaseReceiptState = keySet(
		string(ReleaseReceiptStateReleased),
		string(ReleaseReceiptStateCancelled),
		string(ReleaseReceiptStateDraining),
	)
	enumReleaseReceiptEndReason = keySet(
		string(ReleaseReceiptEndReasonClientRelease),
		string(ReleaseReceiptEndReasonClientCancel),
	)
	enumScanScope = keySet(
		string(StatusCapacityGPUScanScanScopeOwnUid),
		string(StatusCapacityGPUScanScanScopeUnavailable),
	)
	enumSwitchSource = keySet(
		string(SwitchRecordSourceRow),
		string(SwitchRecordSourceDefault),
	)
	enumConfirmDeniedCause = keySet(
		string(ConfirmDeniedPayloadCauseNotGranted),
		string(ConfirmDeniedPayloadCauseNotPlaced),
	)
	enumResetCause = keySet(
		string(DaemonPayloadResetCauseNone),
		string(DaemonPayloadResetCauseNewBoot),
		string(DaemonPayloadResetCauseManagerRestarted),
	)
	enumEnforcementOp = keySet(
		string(EnforcementPayloadOperationStartUnit),
		string(EnforcementPayloadOperationSetProperty),
		string(EnforcementPayloadOperationStopUnit),
		string(EnforcementPayloadOperationListUnits),
		string(EnforcementPayloadOperationReadCgroup),
		string(EnforcementPayloadOperationJobWait),
	)
)

// Common scalar & object validators.

func checkUUID(v any) error {
	s, err := asString(v, 36, 36)
	if err != nil {
		return err
	}
	if !isUUID(s) {
		return fmt.Errorf("invalid uuid %q", s)
	}
	return nil
}

func checkTimestamp(v any) error {
	s, err := asString(v, 20, -1)
	if err != nil {
		return err
	}
	if !isDateTime(s) {
		return fmt.Errorf("invalid date-time %q", s)
	}
	return nil
}

func checkHostID(v any) error {
	s, err := asString(v, 1, 63)
	if err != nil {
		return err
	}
	if !isHostname(s) {
		return fmt.Errorf("invalid hostname %q", s)
	}
	return nil
}

func checkEndpoint(v any) error {
	s, err := asString(v, 1, 512)
	if err != nil {
		return err
	}
	if !isURI(s) {
		return fmt.Errorf("invalid uri %q", s)
	}
	return nil
}

func checkSecret(v any) error {
	_, err := asString(v, 32, 64)
	return err
}

func checkRequestID(v any) error {
	_, err := asString(v, 1, 128)
	return err
}

func checkLabel(v any) error {
	_, err := asString(v, 1, 200)
	return err
}

func checkNote(v any) error {
	_, err := asString(v, 0, 500)
	return err
}

func checkUnitName(v any) error {
	_, err := asString(v, 1, 255)
	return err
}

func checkSeq(v any) error {
	_, err := asInt(v, true, 1, false, 0)
	return err
}

func checkNonNegInt(v any) error {
	_, err := asInt(v, true, 0, false, 0)
	return err
}

var contractVersionKeys = keySet("major", "minor", "patch")

func validateContractVersion(v any) error {
	obj, err := asObject(v)
	if err != nil {
		return err
	}
	if err := checkObjectKeys(obj, []string{"major", "minor", "patch"}, contractVersionKeys); err != nil {
		return err
	}
	major, err := asInt(obj["major"], true, 1, true, 1)
	if err != nil || major != 1 {
		return errors.New("contract_version.major must be 1")
	}
	if err := checkNonNegInt(obj["minor"]); err != nil {
		return fmt.Errorf("minor: %w", err)
	}
	if err := checkNonNegInt(obj["patch"]); err != nil {
		return fmt.Errorf("patch: %w", err)
	}
	return nil
}

func validateWaitMsByReason(v any) error {
	obj, err := asObject(v)
	if err != nil {
		return err
	}
	if err := checkObjectKeys(obj, nil, enumWaitReason); err != nil {
		return err
	}
	for k, val := range obj {
		if err := checkNonNegInt(val); err != nil {
			return fmt.Errorf("%s: %w", k, err)
		}
	}
	return nil
}

var leaseBriefKeys = keySet("lease_id", "seq", "state", "rev")

func validateLeaseBrief(v any) error {
	obj, err := asObject(v)
	if err != nil {
		return err
	}
	if err := checkObjectKeys(obj, []string{"lease_id", "seq", "state", "rev"}, leaseBriefKeys); err != nil {
		return err
	}
	if err := checkUUID(obj["lease_id"]); err != nil {
		return fmt.Errorf("lease_id: %w", err)
	}
	if err := checkSeq(obj["seq"]); err != nil {
		return fmt.Errorf("seq: %w", err)
	}
	if _, err := asEnum(obj["state"], enumLeaseState); err != nil {
		return fmt.Errorf("state: %w", err)
	}
	if err := checkNonNegInt(obj["rev"]); err != nil {
		return fmt.Errorf("rev: %w", err)
	}
	return nil
}

var unleasedGPUHolderKeys = keySet("pid", "comm", "cgroup", "active", "first_seen", "engine_ns", "vram_bytes")

func validateUnleasedGPUHolder(v any) error {
	obj, err := asObject(v)
	if err != nil {
		return err
	}
	if err := checkObjectKeys(obj, []string{"pid", "comm", "cgroup", "active", "first_seen"}, unleasedGPUHolderKeys); err != nil {
		return err
	}
	if _, err := asInt(obj["pid"], true, 1, false, 0); err != nil {
		return fmt.Errorf("pid: %w", err)
	}
	if _, err := asString(obj["comm"], 0, 64); err != nil {
		return fmt.Errorf("comm: %w", err)
	}
	if _, err := asString(obj["cgroup"], 0, 1024); err != nil {
		return fmt.Errorf("cgroup: %w", err)
	}
	if _, err := asBool(obj["active"]); err != nil {
		return fmt.Errorf("active: %w", err)
	}
	if err := checkTimestamp(obj["first_seen"]); err != nil {
		return fmt.Errorf("first_seen: %w", err)
	}
	if val, ok := obj["engine_ns"]; ok {
		if err := asNullable(val, checkNonNegInt); err != nil {
			return fmt.Errorf("engine_ns: %w", err)
		}
	}
	if val, ok := obj["vram_bytes"]; ok {
		if err := asNullable(val, checkNonNegInt); err != nil {
			return fmt.Errorf("vram_bytes: %w", err)
		}
	}
	return nil
}

var unleasedSliceKeys = keySet("unit", "populated", "first_seen")

func validateUnleasedSlice(v any) error {
	obj, err := asObject(v)
	if err != nil {
		return err
	}
	if err := checkObjectKeys(obj, []string{"unit", "populated", "first_seen"}, unleasedSliceKeys); err != nil {
		return err
	}
	if err := checkUnitName(obj["unit"]); err != nil {
		return fmt.Errorf("unit: %w", err)
	}
	if _, err := asBool(obj["populated"]); err != nil {
		return fmt.Errorf("populated: %w", err)
	}
	if err := checkTimestamp(obj["first_seen"]); err != nil {
		return fmt.Errorf("first_seen: %w", err)
	}
	return nil
}

// Per-schema validators.

var (
	errorKeys      = keySet("code", "message", "lease_id", "lease_state", "end_reason", "session_end_reason", "retry_after_s", "field_errors")
	fieldErrorKeys = keySet("pointer", "keyword")
)

func validateError(obj map[string]any) error {
	if err := checkObjectKeys(obj, []string{"code", "message"}, errorKeys); err != nil {
		return err
	}
	codeStr, err := asEnum(obj["code"], enumErrorCode)
	if err != nil {
		return fmt.Errorf("code: %w", err)
	}
	if _, err := asString(obj["message"], 0, 2000); err != nil {
		return fmt.Errorf("message: %w", err)
	}
	if v, ok := obj["lease_id"]; ok {
		if err := checkUUID(v); err != nil {
			return fmt.Errorf("lease_id: %w", err)
		}
	}
	if v, ok := obj["lease_state"]; ok {
		if _, err := asEnum(v, enumLeaseState); err != nil {
			return fmt.Errorf("lease_state: %w", err)
		}
	}
	if v, ok := obj["end_reason"]; ok {
		if _, err := asEnum(v, enumEndReason); err != nil {
			return fmt.Errorf("end_reason: %w", err)
		}
	}
	if v, ok := obj["session_end_reason"]; ok {
		if _, err := asEnum(v, enumSessionEndReason); err != nil {
			return fmt.Errorf("session_end_reason: %w", err)
		}
	}
	if v, ok := obj["retry_after_s"]; ok {
		if _, err := asInt(v, true, 1, true, 3600); err != nil {
			return fmt.Errorf("retry_after_s: %w", err)
		}
	}
	if v, ok := obj["field_errors"]; ok {
		arr, err := asArray(v, 0)
		if err != nil {
			return fmt.Errorf("field_errors: %w", err)
		}
		for i, item := range arr {
			fe, err := asObject(item)
			if err != nil {
				return fmt.Errorf("field_errors[%d]: %w", i, err)
			}
			if err := checkObjectKeys(fe, []string{"pointer", "keyword"}, fieldErrorKeys); err != nil {
				return fmt.Errorf("field_errors[%d]: %w", i, err)
			}
			if _, err := asString(fe["pointer"], 0, 512); err != nil {
				return fmt.Errorf("field_errors[%d].pointer: %w", i, err)
			}
			if _, err := asString(fe["keyword"], 0, 64); err != nil {
				return fmt.Errorf("field_errors[%d].keyword: %w", i, err)
			}
		}
	}
	switch ErrorCode(codeStr) {
	case ErrorCodeLeaseReleased, ErrorCodeLeaseExpired, ErrorCodeLeaseCancelled, ErrorCodeLeaseTimedOut, ErrorCodeLeaseRejected, ErrorCodeLeaseRevoked:
		if !hasKey(obj, "lease_id") || !hasKey(obj, "lease_state") || !hasKey(obj, "end_reason") {
			return fmt.Errorf("error code %s requires lease_id, lease_state, and end_reason", codeStr)
		}
	case ErrorCodeNotPlaced, ErrorCodeInvalidTransition:
		if !hasKey(obj, "lease_id") || !hasKey(obj, "lease_state") {
			return fmt.Errorf("error code %s requires lease_id and lease_state", codeStr)
		}
	case ErrorCodeSessionEnded:
		if !hasKey(obj, "session_end_reason") {
			return errors.New("error code session_ended requires session_end_reason")
		}
	case ErrorCodeDaemonRecovering:
		if !hasKey(obj, "retry_after_s") {
			return errors.New("error code daemon_recovering requires retry_after_s")
		}
	default:
	}
	return nil
}

var (
	grantKeys    = keySet("mode", "slice", "cpu_weight", "mem_high_mib", "mem_max_mib", "threads", "env")
	grantEnvKeys = keySet(
		"HOSTRES_LEASE", "HOSTRES_SLICE", "HOSTRES_CPU", "HOSTRES_MEM_MIB", "HOSTRES_GPU", "HOSTRES_ENDPOINT",
		"OMP_NUM_THREADS", "OPENBLAS_NUM_THREADS", "MKL_NUM_THREADS", "NUMEXPR_MAX_THREADS",
	)
	grantEnvReq = []string{
		"HOSTRES_LEASE", "HOSTRES_CPU", "HOSTRES_MEM_MIB", "HOSTRES_GPU", "HOSTRES_ENDPOINT",
		"OMP_NUM_THREADS", "OPENBLAS_NUM_THREADS", "MKL_NUM_THREADS", "NUMEXPR_MAX_THREADS",
	}
)

func validateGrant(obj map[string]any) error {
	if err := checkObjectKeys(obj, []string{"mode", "slice", "cpu_weight", "mem_high_mib", "mem_max_mib", "threads", "env"}, grantKeys); err != nil {
		return err
	}
	modeStr, err := asEnum(obj["mode"], enumMode)
	if err != nil {
		return fmt.Errorf("mode: %w", err)
	}
	if err := asNullable(obj["slice"], checkUnitName); err != nil {
		return fmt.Errorf("slice: %w", err)
	}
	if err := asNullable(obj["cpu_weight"], func(v any) error {
		_, err := asInt(v, true, 1, true, 10000)
		return err
	}); err != nil {
		return fmt.Errorf("cpu_weight: %w", err)
	}
	if err := asNullable(obj["mem_high_mib"], checkSeq); err != nil {
		return fmt.Errorf("mem_high_mib: %w", err)
	}
	if err := asNullable(obj["mem_max_mib"], checkSeq); err != nil {
		return fmt.Errorf("mem_max_mib: %w", err)
	}
	if _, err := asInt(obj["threads"], true, 1, true, 256); err != nil {
		return fmt.Errorf("threads: %w", err)
	}
	env, err := asObject(obj["env"])
	if err != nil {
		return fmt.Errorf("env: %w", err)
	}
	if err := checkObjectKeys(env, grantEnvReq, grantEnvKeys); err != nil {
		return fmt.Errorf("env: %w", err)
	}
	if err := checkUUID(env["HOSTRES_LEASE"]); err != nil {
		return fmt.Errorf("env.HOSTRES_LEASE: %w", err)
	}
	if v, ok := env["HOSTRES_SLICE"]; ok {
		if err := checkUnitName(v); err != nil {
			return fmt.Errorf("env.HOSTRES_SLICE: %w", err)
		}
	}
	for _, k := range []string{"HOSTRES_CPU", "OMP_NUM_THREADS", "OPENBLAS_NUM_THREADS", "MKL_NUM_THREADS", "NUMEXPR_MAX_THREADS"} {
		if _, err := asString(env[k], 1, 3); err != nil {
			return fmt.Errorf("env.%s: %w", k, err)
		}
	}
	if _, err := asString(env["HOSTRES_MEM_MIB"], 1, 7); err != nil {
		return fmt.Errorf("env.HOSTRES_MEM_MIB: %w", err)
	}
	if _, err := asEnum(env["HOSTRES_GPU"], enumGPU); err != nil {
		return fmt.Errorf("env.HOSTRES_GPU: %w", err)
	}
	if err := checkEndpoint(env["HOSTRES_ENDPOINT"]); err != nil {
		return fmt.Errorf("env.HOSTRES_ENDPOINT: %w", err)
	}
	switch Mode(modeStr) {
	case ModeSlots:
		if obj["slice"] != nil || obj["cpu_weight"] != nil || obj["mem_high_mib"] != nil || obj["mem_max_mib"] != nil {
			return errors.New("slots mode grant requires slice, cpu_weight, mem_high_mib, mem_max_mib to be null")
		}
		if hasKey(env, "HOSTRES_SLICE") {
			return errors.New("slots mode grant must not include env.HOSTRES_SLICE")
		}
	case ModeCgroup:
		if obj["slice"] == nil || obj["cpu_weight"] == nil {
			return errors.New("cgroup mode grant requires non-null slice and cpu_weight")
		}
		if !hasKey(env, "HOSTRES_SLICE") {
			return errors.New("cgroup mode grant requires env.HOSTRES_SLICE")
		}
	}
	return nil
}

var (
	healthKeys      = keySet("status", "contract_version", "host_id", "mode", "instance_id", "recovering", "started_at", "checks")
	healthCheckKeys = keySet("check", "result")
)

func validateHealth(obj map[string]any) error {
	if err := checkObjectKeys(obj, []string{"status", "contract_version", "host_id", "mode", "instance_id", "recovering", "started_at", "checks"}, healthKeys); err != nil {
		return err
	}
	if _, err := asEnum(obj["status"], enumHealthStatus); err != nil {
		return fmt.Errorf("status: %w", err)
	}
	if err := validateContractVersion(obj["contract_version"]); err != nil {
		return fmt.Errorf("contract_version: %w", err)
	}
	if err := checkHostID(obj["host_id"]); err != nil {
		return fmt.Errorf("host_id: %w", err)
	}
	if _, err := asEnum(obj["mode"], enumMode); err != nil {
		return fmt.Errorf("mode: %w", err)
	}
	if err := checkUUID(obj["instance_id"]); err != nil {
		return fmt.Errorf("instance_id: %w", err)
	}
	if _, err := asBool(obj["recovering"]); err != nil {
		return fmt.Errorf("recovering: %w", err)
	}
	if err := checkTimestamp(obj["started_at"]); err != nil {
		return fmt.Errorf("started_at: %w", err)
	}
	checks, err := asArray(obj["checks"], 0)
	if err != nil {
		return fmt.Errorf("checks: %w", err)
	}
	for i, item := range checks {
		c, err := asObject(item)
		if err != nil {
			return fmt.Errorf("checks[%d]: %w", i, err)
		}
		if err := checkObjectKeys(c, []string{"check", "result"}, healthCheckKeys); err != nil {
			return fmt.Errorf("checks[%d]: %w", i, err)
		}
		if _, err := asEnum(c["check"], enumHealthCheck); err != nil {
			return fmt.Errorf("checks[%d].check: %w", i, err)
		}
		if _, err := asEnum(c["result"], enumHealthResult); err != nil {
			return fmt.Errorf("checks[%d].result: %w", i, err)
		}
	}
	return nil
}

func validateHeartbeatRequest(obj map[string]any) error {
	if len(obj) != 0 {
		return errors.New("heartbeat-request must be an empty object")
	}
	return nil
}

var heartbeatResponseKeys = keySet("session_id", "state", "expires_at", "leases")

func validateHeartbeatResponse(obj map[string]any) error {
	if err := checkObjectKeys(obj, []string{"session_id", "state", "expires_at", "leases"}, heartbeatResponseKeys); err != nil {
		return err
	}
	if err := checkUUID(obj["session_id"]); err != nil {
		return fmt.Errorf("session_id: %w", err)
	}
	if s, ok := obj["state"].(string); !ok || s != string(SessionStateActive) {
		return errors.New("state must be \"active\"")
	}
	if err := checkTimestamp(obj["expires_at"]); err != nil {
		return fmt.Errorf("expires_at: %w", err)
	}
	leases, err := asArray(obj["leases"], 0)
	if err != nil {
		return fmt.Errorf("leases: %w", err)
	}
	for i, item := range leases {
		if err := validateLeaseBrief(item); err != nil {
			return fmt.Errorf("leases[%d]: %w", i, err)
		}
	}
	return nil
}

var leaseRequestKeys = keySet("request_id", "class", "cpu_tokens", "mem_mib", "gpu", "max_hold_s", "wait_timeout_s", "holder_label")

func validateLeaseRequest(obj map[string]any) error {
	if err := checkObjectKeys(obj, []string{"request_id", "class", "cpu_tokens", "mem_mib", "gpu"}, leaseRequestKeys); err != nil {
		return err
	}
	if err := checkRequestID(obj["request_id"]); err != nil {
		return fmt.Errorf("request_id: %w", err)
	}
	if _, err := asEnum(obj["class"], enumClass); err != nil {
		return fmt.Errorf("class: %w", err)
	}
	cpuTokens, err := asInt(obj["cpu_tokens"], true, 0, true, 256)
	if err != nil {
		return fmt.Errorf("cpu_tokens: %w", err)
	}
	memMiB, err := asInt(obj["mem_mib"], true, 0, true, 1048576)
	if err != nil {
		return fmt.Errorf("mem_mib: %w", err)
	}
	gpuStr, err := asEnum(obj["gpu"], enumGPU)
	if err != nil {
		return fmt.Errorf("gpu: %w", err)
	}
	if v, ok := obj["max_hold_s"]; ok {
		if _, err := asInt(v, true, 1, true, 604800); err != nil {
			return fmt.Errorf("max_hold_s: %w", err)
		}
	}
	if v, ok := obj["wait_timeout_s"]; ok {
		if err := asNullable(v, func(x any) error {
			_, err := asInt(x, true, 0, true, 604800)
			return err
		}); err != nil {
			return fmt.Errorf("wait_timeout_s: %w", err)
		}
	}
	if v, ok := obj["holder_label"]; ok {
		if err := checkLabel(v); err != nil {
			return fmt.Errorf("holder_label: %w", err)
		}
	}
	if cpuTokens == 0 && memMiB == 0 && GPU(gpuStr) == GPUNone {
		return errors.New("at least one resource (cpu_tokens, mem_mib, or gpu) must be requested")
	}
	return nil
}

var (
	waitStatusKeys       = keySet("position", "class_position", "eligible_wait_ms", "reasons", "wait_deadline_at", "wait_ms_by_reason")
	waitStatusReasonKeys = keySet("reason", "resource", "short_by", "blocked_by", "eta_at")
)

func validateWaitStatus(obj map[string]any) error {
	if err := checkObjectKeys(obj, []string{"position", "class_position", "eligible_wait_ms", "reasons", "wait_deadline_at", "wait_ms_by_reason"}, waitStatusKeys); err != nil {
		return err
	}
	if err := checkSeq(obj["position"]); err != nil {
		return fmt.Errorf("position: %w", err)
	}
	if err := checkSeq(obj["class_position"]); err != nil {
		return fmt.Errorf("class_position: %w", err)
	}
	if err := checkNonNegInt(obj["eligible_wait_ms"]); err != nil {
		return fmt.Errorf("eligible_wait_ms: %w", err)
	}
	if err := asNullable(obj["wait_deadline_at"], checkTimestamp); err != nil {
		return fmt.Errorf("wait_deadline_at: %w", err)
	}
	if err := validateWaitMsByReason(obj["wait_ms_by_reason"]); err != nil {
		return fmt.Errorf("wait_ms_by_reason: %w", err)
	}
	reasons, err := asArray(obj["reasons"], 1)
	if err != nil {
		return fmt.Errorf("reasons: %w", err)
	}
	for i, item := range reasons {
		r, err := asObject(item)
		if err != nil {
			return fmt.Errorf("reasons[%d]: %w", i, err)
		}
		if err := checkObjectKeys(r, []string{"reason", "resource", "short_by", "blocked_by", "eta_at"}, waitStatusReasonKeys); err != nil {
			return fmt.Errorf("reasons[%d]: %w", i, err)
		}
		if _, err := asEnum(r["reason"], enumWaitReason); err != nil {
			return fmt.Errorf("reasons[%d].reason: %w", i, err)
		}
		if err := asNullable(r["resource"], func(x any) error {
			_, err := asEnum(x, enumResource)
			return err
		}); err != nil {
			return fmt.Errorf("reasons[%d].resource: %w", i, err)
		}
		if err := asNullable(r["short_by"], checkSeq); err != nil {
			return fmt.Errorf("reasons[%d].short_by: %w", i, err)
		}
		blocked, err := asArray(r["blocked_by"], 0)
		if err != nil {
			return fmt.Errorf("reasons[%d].blocked_by: %w", i, err)
		}
		seen := make(map[string]bool, len(blocked))
		for j, b := range blocked {
			if err := checkUUID(b); err != nil {
				return fmt.Errorf("reasons[%d].blocked_by[%d]: %w", i, j, err)
			}
			id, _ := b.(string)
			if seen[id] {
				return fmt.Errorf("reasons[%d].blocked_by: duplicate %q", i, id)
			}
			seen[id] = true
		}
		if err := asNullable(r["eta_at"], checkTimestamp); err != nil {
			return fmt.Errorf("reasons[%d].eta_at: %w", i, err)
		}
	}
	return nil
}

var usageSummaryKeys = keySet(
	"measured", "wall_ms", "cpu_usec", "mem_peak_bytes",
	"cpu_pressure_some_usec", "mem_pressure_some_usec",
	"mem_high_events", "mem_max_events", "mem_oom_kills",
)

func validateUsageSummary(obj map[string]any) error {
	req := []string{
		"measured", "wall_ms", "cpu_usec", "mem_peak_bytes",
		"cpu_pressure_some_usec", "mem_pressure_some_usec",
		"mem_high_events", "mem_max_events", "mem_oom_kills",
	}
	if err := checkObjectKeys(obj, req, usageSummaryKeys); err != nil {
		return err
	}
	measured, err := asBool(obj["measured"])
	if err != nil {
		return fmt.Errorf("measured: %w", err)
	}
	if err := checkNonNegInt(obj["wall_ms"]); err != nil {
		return fmt.Errorf("wall_ms: %w", err)
	}
	allCounters := []string{
		"cpu_usec", "mem_peak_bytes", "cpu_pressure_some_usec",
		"mem_pressure_some_usec", "mem_high_events", "mem_max_events", "mem_oom_kills",
	}
	for _, k := range allCounters {
		if err := asNullable(obj[k], checkNonNegInt); err != nil {
			return fmt.Errorf("%s: %w", k, err)
		}
	}
	if !measured {
		for _, k := range allCounters {
			if obj[k] != nil {
				return fmt.Errorf("unmeasured usage summary requires %s to be null", k)
			}
		}
	} else {
		for _, k := range []string{"cpu_usec", "mem_peak_bytes", "mem_high_events", "mem_max_events", "mem_oom_kills"} {
			if obj[k] == nil {
				return fmt.Errorf("measured usage summary requires non-null %s", k)
			}
		}
	}
	return nil
}

var leaseKeys = keySet(
	"lease_id", "seq", "host_id", "session_id", "tenant", "session_holder", "class",
	"state", "end_reason", "outcome", "rev", "request", "enqueued_at", "granted_at",
	"confirmed_at", "ended_at", "wait", "waited_ms", "wait_ms_by_reason", "grant", "usage",
)

func validateLease(obj map[string]any) error {
	req := []string{"lease_id", "seq", "host_id", "session_id", "tenant", "session_holder", "class", "state", "rev", "request", "enqueued_at"}
	if err := checkObjectKeys(obj, req, leaseKeys); err != nil {
		return err
	}
	if err := checkUUID(obj["lease_id"]); err != nil {
		return fmt.Errorf("lease_id: %w", err)
	}
	if err := checkSeq(obj["seq"]); err != nil {
		return fmt.Errorf("seq: %w", err)
	}
	if err := checkHostID(obj["host_id"]); err != nil {
		return fmt.Errorf("host_id: %w", err)
	}
	if err := checkUUID(obj["session_id"]); err != nil {
		return fmt.Errorf("session_id: %w", err)
	}
	if _, err := asEnum(obj["tenant"], enumTenant); err != nil {
		return fmt.Errorf("tenant: %w", err)
	}
	if err := checkLabel(obj["session_holder"]); err != nil {
		return fmt.Errorf("session_holder: %w", err)
	}
	if _, err := asEnum(obj["class"], enumClass); err != nil {
		return fmt.Errorf("class: %w", err)
	}
	stateStr, err := asEnum(obj["state"], enumLeaseState)
	if err != nil {
		return fmt.Errorf("state: %w", err)
	}
	var endReasonStr string
	if v, ok := obj["end_reason"]; ok {
		endReasonStr, err = asEnum(v, enumEndReason)
		if err != nil {
			return fmt.Errorf("end_reason: %w", err)
		}
	}
	if v, ok := obj["outcome"]; ok {
		if _, err := asEnum(v, enumOutcome); err != nil {
			return fmt.Errorf("outcome: %w", err)
		}
	}
	if err := checkNonNegInt(obj["rev"]); err != nil {
		return fmt.Errorf("rev: %w", err)
	}
	reqObj, err := asObject(obj["request"])
	if err != nil {
		return fmt.Errorf("request: %w", err)
	}
	if err := validateLeaseRequest(reqObj); err != nil {
		return fmt.Errorf("request: %w", err)
	}
	if err := checkTimestamp(obj["enqueued_at"]); err != nil {
		return fmt.Errorf("enqueued_at: %w", err)
	}
	if v, ok := obj["granted_at"]; ok {
		if err := checkTimestamp(v); err != nil {
			return fmt.Errorf("granted_at: %w", err)
		}
	}
	if v, ok := obj["confirmed_at"]; ok {
		if err := checkTimestamp(v); err != nil {
			return fmt.Errorf("confirmed_at: %w", err)
		}
		if !hasKey(obj, "granted_at") {
			return errors.New("confirmed_at requires granted_at")
		}
	}
	if v, ok := obj["ended_at"]; ok {
		if err := checkTimestamp(v); err != nil {
			return fmt.Errorf("ended_at: %w", err)
		}
	}
	if v, ok := obj["wait"]; ok {
		w, err := asObject(v)
		if err != nil {
			return fmt.Errorf("wait: %w", err)
		}
		if err := validateWaitStatus(w); err != nil {
			return fmt.Errorf("wait: %w", err)
		}
	}
	if v, ok := obj["waited_ms"]; ok {
		if err := checkNonNegInt(v); err != nil {
			return fmt.Errorf("waited_ms: %w", err)
		}
	}
	if v, ok := obj["wait_ms_by_reason"]; ok {
		if err := validateWaitMsByReason(v); err != nil {
			return fmt.Errorf("wait_ms_by_reason: %w", err)
		}
	}
	if v, ok := obj["grant"]; ok {
		g, err := asObject(v)
		if err != nil {
			return fmt.Errorf("grant: %w", err)
		}
		if err := validateGrant(g); err != nil {
			return fmt.Errorf("grant: %w", err)
		}
	}
	if v, ok := obj["usage"]; ok {
		u, err := asObject(v)
		if err != nil {
			return fmt.Errorf("usage: %w", err)
		}
		if err := validateUsageSummary(u); err != nil {
			return fmt.Errorf("usage: %w", err)
		}
		if !hasKey(obj, "granted_at") || !hasKey(obj, "ended_at") {
			return errors.New("usage requires granted_at and ended_at")
		}
	}

	state := LeaseState(stateStr)
	if state == LeaseStateQueued {
		if !hasKey(obj, "wait") {
			return errors.New("queued lease requires wait")
		}
		for _, k := range []string{"grant", "granted_at", "end_reason", "ended_at", "outcome", "waited_ms"} {
			if hasKey(obj, k) {
				return fmt.Errorf("queued lease must not have %s", k)
			}
		}
		return nil
	}
	if !hasKey(obj, "waited_ms") || !hasKey(obj, "wait_ms_by_reason") {
		return fmt.Errorf("%s lease requires waited_ms and wait_ms_by_reason", state)
	}
	if state != LeaseStateTimedOut && hasKey(obj, "wait") {
		return fmt.Errorf("%s lease must not have wait", state)
	}

	switch state {
	case LeaseStateQueued:
		// handled above
	case LeaseStateGranted:
		if !hasKey(obj, "grant") || !hasKey(obj, "granted_at") {
			return errors.New("granted lease requires grant and granted_at")
		}
		for _, k := range []string{"end_reason", "ended_at", "usage"} {
			if hasKey(obj, k) {
				return fmt.Errorf("granted lease must not have %s", k)
			}
		}
	case LeaseStateDraining:
		if !hasKey(obj, "grant") || !hasKey(obj, "granted_at") || !hasKey(obj, "end_reason") {
			return errors.New("draining lease requires grant, granted_at, and end_reason")
		}
		if !enumPendingEndReason[endReasonStr] {
			return fmt.Errorf("draining lease end_reason %q is not a pending_end_reason", endReasonStr)
		}
		for _, k := range []string{"ended_at", "usage"} {
			if hasKey(obj, k) {
				return fmt.Errorf("draining lease must not have %s", k)
			}
		}
	case LeaseStateReleased, LeaseStateExpired, LeaseStateCancelled, LeaseStateTimedOut, LeaseStateRejected, LeaseStateRevoked:
		if !hasKey(obj, "end_reason") || !hasKey(obj, "ended_at") {
			return fmt.Errorf("terminal lease %s requires end_reason and ended_at", state)
		}
		if hasKey(obj, "grant") {
			return fmt.Errorf("terminal lease %s must not have grant", state)
		}
		switch state {
		case LeaseStateQueued, LeaseStateGranted, LeaseStateDraining:
		case LeaseStateReleased:
			if !hasKey(obj, "granted_at") || !hasKey(obj, "usage") {
				return errors.New("released lease requires granted_at and usage")
			}
			if endReasonStr != string(EndReasonClientRelease) && endReasonStr != string(EndReasonSessionClosed) {
				return fmt.Errorf("released lease invalid end_reason %q", endReasonStr)
			}
		case LeaseStateExpired:
			if !hasKey(obj, "granted_at") || !hasKey(obj, "usage") {
				return errors.New("expired lease requires granted_at and usage")
			}
			if endReasonStr != string(EndReasonSessionExpired) && endReasonStr != string(EndReasonHostReboot) {
				return fmt.Errorf("expired lease invalid end_reason %q", endReasonStr)
			}
		case LeaseStateCancelled:
			if hasKey(obj, "granted_at") {
				return errors.New("cancelled lease must not have granted_at")
			}
			switch EndReason(endReasonStr) {
			case EndReasonClientCancel, EndReasonSessionClosed, EndReasonSessionExpired, EndReasonHostReboot:
			default:
				return fmt.Errorf("cancelled lease invalid end_reason %q", endReasonStr)
			}
		case LeaseStateTimedOut:
			if hasKey(obj, "granted_at") {
				return errors.New("timed_out lease must not have granted_at")
			}
			if endReasonStr != string(EndReasonWaitTimeout) {
				return fmt.Errorf("timed_out lease invalid end_reason %q", endReasonStr)
			}
		case LeaseStateRejected:
			if hasKey(obj, "granted_at") {
				return errors.New("rejected lease must not have granted_at")
			}
			if endReasonStr != string(EndReasonInfeasible) && endReasonStr != string(EndReasonClassNotAllowed) {
				return fmt.Errorf("rejected lease invalid end_reason %q", endReasonStr)
			}
		case LeaseStateRevoked:
			if hasKey(obj, "granted_at") && !hasKey(obj, "usage") {
				return errors.New("revoked lease with granted_at requires usage")
			}
			if endReasonStr != string(EndReasonOperatorRevoke) {
				return fmt.Errorf("revoked lease invalid end_reason %q", endReasonStr)
			}
		}
	}
	return nil
}

var (
	metricsKeys         = keySet("host_id", "mode", "instance_id", "now", "started_at", "last_event_seq", "classes", "capacity", "alerts")
	metricsClassesKeys  = keySet("interactive", "prod", "work", "bg")
	classMetricsKeys    = keySet("queued", "charged", "granted", "timed_out")
	metricsCapacityKeys = keySet("cpu_capacity_tokens", "cpu_charged_tokens", "mem_budget_mib", "mem_charged_mib", "gpu_held")
	metricsAlertsKeys   = keySet(
		"lease_zombie", "hold_overdue", "lease_wait_long", "lease_mem_throttled", "lease_confirm_denied",
		"gpu_unleased_detected", "orphan_slice", "enforcement_error", "clock_rebased", "writer_stall",
	)
)

func validateMetrics(obj map[string]any) error {
	req := []string{"host_id", "mode", "instance_id", "now", "started_at", "last_event_seq", "classes", "capacity", "alerts"}
	if err := checkObjectKeys(obj, req, metricsKeys); err != nil {
		return err
	}
	if err := checkHostID(obj["host_id"]); err != nil {
		return fmt.Errorf("host_id: %w", err)
	}
	if _, err := asEnum(obj["mode"], enumMode); err != nil {
		return fmt.Errorf("mode: %w", err)
	}
	if err := checkUUID(obj["instance_id"]); err != nil {
		return fmt.Errorf("instance_id: %w", err)
	}
	if err := checkTimestamp(obj["now"]); err != nil {
		return fmt.Errorf("now: %w", err)
	}
	if err := checkTimestamp(obj["started_at"]); err != nil {
		return fmt.Errorf("started_at: %w", err)
	}
	if err := asNullable(obj["last_event_seq"], checkSeq); err != nil {
		return fmt.Errorf("last_event_seq: %w", err)
	}
	classes, err := asObject(obj["classes"])
	if err != nil {
		return fmt.Errorf("classes: %w", err)
	}
	if err := checkObjectKeys(classes, []string{"interactive", "prod", "work", "bg"}, metricsClassesKeys); err != nil {
		return fmt.Errorf("classes: %w", err)
	}
	for cls, val := range classes {
		cm, err := asObject(val)
		if err != nil {
			return fmt.Errorf("classes.%s: %w", cls, err)
		}
		if err := checkObjectKeys(cm, []string{"queued", "charged", "granted", "timed_out"}, classMetricsKeys); err != nil {
			return fmt.Errorf("classes.%s: %w", cls, err)
		}
		for k, n := range cm {
			if err := checkNonNegInt(n); err != nil {
				return fmt.Errorf("classes.%s.%s: %w", cls, k, err)
			}
		}
	}
	capObj, err := asObject(obj["capacity"])
	if err != nil {
		return fmt.Errorf("capacity: %w", err)
	}
	if err := checkObjectKeys(capObj, []string{"cpu_capacity_tokens", "cpu_charged_tokens", "mem_budget_mib", "mem_charged_mib", "gpu_held"}, metricsCapacityKeys); err != nil {
		return fmt.Errorf("capacity: %w", err)
	}
	if err := checkSeq(capObj["cpu_capacity_tokens"]); err != nil {
		return fmt.Errorf("capacity.cpu_capacity_tokens: %w", err)
	}
	if err := checkNonNegInt(capObj["cpu_charged_tokens"]); err != nil {
		return fmt.Errorf("capacity.cpu_charged_tokens: %w", err)
	}
	if _, err := asInt(capObj["mem_budget_mib"], false, 0, false, 0); err != nil {
		return fmt.Errorf("capacity.mem_budget_mib: %w", err)
	}
	if err := checkNonNegInt(capObj["mem_charged_mib"]); err != nil {
		return fmt.Errorf("capacity.mem_charged_mib: %w", err)
	}
	if _, err := asBool(capObj["gpu_held"]); err != nil {
		return fmt.Errorf("capacity.gpu_held: %w", err)
	}
	alerts, err := asObject(obj["alerts"])
	if err != nil {
		return fmt.Errorf("alerts: %w", err)
	}
	if err := checkObjectKeys(alerts, nil, metricsAlertsKeys); err != nil {
		return fmt.Errorf("alerts: %w", err)
	}
	for k, n := range alerts {
		if err := checkNonNegInt(n); err != nil {
			return fmt.Errorf("alerts.%s: %w", k, err)
		}
	}
	return nil
}

var releaseReceiptKeys = keySet("lease_id", "seq", "state", "end_reason", "outcome", "replay", "waited_ms", "wait_ms_by_reason", "usage")

func validateReleaseReceipt(obj map[string]any) error {
	req := []string{"lease_id", "seq", "state", "end_reason", "outcome", "replay", "waited_ms", "wait_ms_by_reason", "usage"}
	if err := checkObjectKeys(obj, req, releaseReceiptKeys); err != nil {
		return err
	}
	if err := checkUUID(obj["lease_id"]); err != nil {
		return fmt.Errorf("lease_id: %w", err)
	}
	if err := checkSeq(obj["seq"]); err != nil {
		return fmt.Errorf("seq: %w", err)
	}
	stateStr, err := asEnum(obj["state"], enumReleaseReceiptState)
	if err != nil {
		return fmt.Errorf("state: %w", err)
	}
	endReasonStr, err := asEnum(obj["end_reason"], enumReleaseReceiptEndReason)
	if err != nil {
		return fmt.Errorf("end_reason: %w", err)
	}
	if _, err := asEnum(obj["outcome"], enumOutcome); err != nil {
		return fmt.Errorf("outcome: %w", err)
	}
	if _, err := asBool(obj["replay"]); err != nil {
		return fmt.Errorf("replay: %w", err)
	}
	if err := checkNonNegInt(obj["waited_ms"]); err != nil {
		return fmt.Errorf("waited_ms: %w", err)
	}
	if err := validateWaitMsByReason(obj["wait_ms_by_reason"]); err != nil {
		return fmt.Errorf("wait_ms_by_reason: %w", err)
	}
	if err := asNullable(obj["usage"], func(x any) error {
		u, err := asObject(x)
		if err != nil {
			return err
		}
		return validateUsageSummary(u)
	}); err != nil {
		return fmt.Errorf("usage: %w", err)
	}
	switch ReleaseReceiptState(stateStr) {
	case ReleaseReceiptStateCancelled:
		if endReasonStr != string(ReleaseReceiptEndReasonClientCancel) {
			return errors.New("cancelled release-receipt requires end_reason client_cancel")
		}
		if obj["usage"] != nil {
			return errors.New("cancelled release-receipt requires usage to be null")
		}
	case ReleaseReceiptStateDraining:
		if endReasonStr != string(ReleaseReceiptEndReasonClientRelease) {
			return errors.New("draining release-receipt requires end_reason client_release")
		}
		if obj["usage"] != nil {
			return errors.New("draining release-receipt requires usage to be null")
		}
	case ReleaseReceiptStateReleased:
		if endReasonStr != string(ReleaseReceiptEndReasonClientRelease) {
			return errors.New("released release-receipt requires end_reason client_release")
		}
		if obj["usage"] == nil {
			return errors.New("released release-receipt requires non-null usage")
		}
	}
	return nil
}

var outcomeOnlyKeys = keySet("outcome")

func validateReleaseRequest(obj map[string]any) error {
	if err := checkObjectKeys(obj, []string{"outcome"}, outcomeOnlyKeys); err != nil {
		return err
	}
	if _, err := asEnum(obj["outcome"], enumOutcome); err != nil {
		return fmt.Errorf("outcome: %w", err)
	}
	return nil
}

var revokeRequestKeys = keySet("actor", "reason_code", "note")

func validateRevokeRequest(obj map[string]any) error {
	if err := checkObjectKeys(obj, []string{"actor", "reason_code"}, revokeRequestKeys); err != nil {
		return err
	}
	if _, err := asEnum(obj["actor"], enumActor); err != nil {
		return fmt.Errorf("actor: %w", err)
	}
	if _, err := asEnum(obj["reason_code"], enumReasonCode); err != nil {
		return fmt.Errorf("reason_code: %w", err)
	}
	if v, ok := obj["note"]; ok {
		if err := checkNote(v); err != nil {
			return fmt.Errorf("note: %w", err)
		}
	}
	return nil
}

func validateSessionClose(obj map[string]any) error {
	return validateReleaseRequest(obj)
}

var sessionOpenKeys = keySet("tenant", "tenant_token", "holder", "ttl_s", "bind_peer")

func validateSessionOpen(obj map[string]any) error {
	if err := checkObjectKeys(obj, []string{"tenant", "holder"}, sessionOpenKeys); err != nil {
		return err
	}
	tenantStr, err := asEnum(obj["tenant"], enumTenant)
	if err != nil {
		return fmt.Errorf("tenant: %w", err)
	}
	if err := checkLabel(obj["holder"]); err != nil {
		return fmt.Errorf("holder: %w", err)
	}
	if v, ok := obj["tenant_token"]; ok {
		if err := checkSecret(v); err != nil {
			return fmt.Errorf("tenant_token: %w", err)
		}
	}
	if v, ok := obj["ttl_s"]; ok {
		if _, err := asInt(v, true, 10, true, 600); err != nil {
			return fmt.Errorf("ttl_s: %w", err)
		}
	}
	if v, ok := obj["bind_peer"]; ok {
		if _, err := asBool(v); err != nil {
			return fmt.Errorf("bind_peer: %w", err)
		}
	}
	if Tenant(tenantStr) == TenantAdhoc {
		if hasKey(obj, "tenant_token") {
			return errors.New("adhoc session must not provide tenant_token")
		}
	} else {
		if !hasKey(obj, "tenant_token") {
			return fmt.Errorf("tenant %s requires tenant_token", tenantStr)
		}
	}
	return nil
}

var sessionKeys = keySet("session_id", "secret", "host_id", "tenant", "holder", "ttl_s", "bind_peer", "state", "end_reason", "opened_at", "expires_at", "ended_at")

func validateSession(obj map[string]any) error {
	req := []string{"session_id", "host_id", "tenant", "holder", "ttl_s", "bind_peer", "state", "opened_at", "expires_at"}
	if err := checkObjectKeys(obj, req, sessionKeys); err != nil {
		return err
	}
	if err := checkUUID(obj["session_id"]); err != nil {
		return fmt.Errorf("session_id: %w", err)
	}
	if v, ok := obj["secret"]; ok {
		if err := checkSecret(v); err != nil {
			return fmt.Errorf("secret: %w", err)
		}
	}
	if err := checkHostID(obj["host_id"]); err != nil {
		return fmt.Errorf("host_id: %w", err)
	}
	if _, err := asEnum(obj["tenant"], enumTenant); err != nil {
		return fmt.Errorf("tenant: %w", err)
	}
	if err := checkLabel(obj["holder"]); err != nil {
		return fmt.Errorf("holder: %w", err)
	}
	if _, err := asInt(obj["ttl_s"], true, 10, true, 600); err != nil {
		return fmt.Errorf("ttl_s: %w", err)
	}
	bindPeer, err := asBool(obj["bind_peer"])
	if err != nil {
		return fmt.Errorf("bind_peer: %w", err)
	}
	stateStr, err := asEnum(obj["state"], enumSessionState)
	if err != nil {
		return fmt.Errorf("state: %w", err)
	}
	var endReasonStr string
	if v, ok := obj["end_reason"]; ok {
		endReasonStr, err = asEnum(v, enumSessionEndReason)
		if err != nil {
			return fmt.Errorf("end_reason: %w", err)
		}
	}
	if err := checkTimestamp(obj["opened_at"]); err != nil {
		return fmt.Errorf("opened_at: %w", err)
	}
	if err := checkTimestamp(obj["expires_at"]); err != nil {
		return fmt.Errorf("expires_at: %w", err)
	}
	if v, ok := obj["ended_at"]; ok {
		if err := checkTimestamp(v); err != nil {
			return fmt.Errorf("ended_at: %w", err)
		}
	}
	switch SessionState(stateStr) {
	case SessionStateActive:
		if hasKey(obj, "end_reason") || hasKey(obj, "ended_at") {
			return errors.New("active session must not have end_reason or ended_at")
		}
	case SessionStateClosed:
		if !hasKey(obj, "end_reason") || !hasKey(obj, "ended_at") {
			return errors.New("closed session requires end_reason and ended_at")
		}
		if hasKey(obj, "secret") {
			return errors.New("closed session must not include secret")
		}
		if endReasonStr != string(SessionEndReasonClientClose) {
			return fmt.Errorf("closed session invalid end_reason %q", endReasonStr)
		}
	case SessionStateExpired:
		if !hasKey(obj, "end_reason") || !hasKey(obj, "ended_at") {
			return errors.New("expired session requires end_reason and ended_at")
		}
		if hasKey(obj, "secret") {
			return errors.New("expired session must not include secret")
		}
		switch SessionEndReason(endReasonStr) {
		case SessionEndReasonTTLElapsed, SessionEndReasonPeerExited, SessionEndReasonHostReboot:
		case SessionEndReasonClientClose:
			return fmt.Errorf("expired session invalid end_reason %q", endReasonStr)
		}
	}
	if endReasonStr == string(SessionEndReasonPeerExited) && !bindPeer {
		return errors.New("peer_exited requires bind_peer == true")
	}
	return nil
}

var switchRecordKeys = keySet("source", "switch_seq", "key", "value", "actor", "reason_code", "note", "at")

func validateSwitchRecord(obj map[string]any) error {
	req := []string{"source", "switch_seq", "key", "value", "actor", "reason_code", "note", "at"}
	if err := checkObjectKeys(obj, req, switchRecordKeys); err != nil {
		return err
	}
	sourceStr, err := asEnum(obj["source"], enumSwitchSource)
	if err != nil {
		return fmt.Errorf("source: %w", err)
	}
	if err := asNullable(obj["switch_seq"], checkSeq); err != nil {
		return fmt.Errorf("switch_seq: %w", err)
	}
	keyStr, err := asEnum(obj["key"], enumSwitchKey)
	if err != nil {
		return fmt.Errorf("key: %w", err)
	}
	val, err := asInt(obj["value"], true, 0, true, 256)
	if err != nil {
		return fmt.Errorf("value: %w", err)
	}
	if err := asNullable(obj["actor"], func(x any) error {
		_, err := asEnum(x, enumActor)
		return err
	}); err != nil {
		return fmt.Errorf("actor: %w", err)
	}
	if err := asNullable(obj["reason_code"], func(x any) error {
		_, err := asEnum(x, enumReasonCode)
		return err
	}); err != nil {
		return fmt.Errorf("reason_code: %w", err)
	}
	if err := asNullable(obj["note"], checkNote); err != nil {
		return fmt.Errorf("note: %w", err)
	}
	if err := asNullable(obj["at"], checkTimestamp); err != nil {
		return fmt.Errorf("at: %w", err)
	}
	switch SwitchRecordSource(sourceStr) {
	case SwitchRecordSourceRow:
		if obj["switch_seq"] == nil || obj["actor"] == nil || obj["reason_code"] == nil || obj["at"] == nil {
			return errors.New("switch-record with source=row requires non-null switch_seq, actor, reason_code, at")
		}
	case SwitchRecordSourceDefault:
		if obj["switch_seq"] != nil || obj["actor"] != nil || obj["reason_code"] != nil || obj["note"] != nil || obj["at"] != nil {
			return errors.New("switch-record with source=default requires null switch_seq, actor, reason_code, note, at")
		}
	}
	switch SwitchKey(keyStr) {
	case SwitchKeyPauseInteractive, SwitchKeyPauseProd, SwitchKeyPauseWork, SwitchKeyPauseBg:
		if val != 0 && val != 1 {
			return fmt.Errorf("%s value must be 0 or 1, got %d", keyStr, val)
		}
	case SwitchKeyCPUCapacityTokens:
	}
	return nil
}

var switchSetKeys = keySet("key", "value", "actor", "reason_code", "note")

func validateSwitchSet(obj map[string]any) error {
	if err := checkObjectKeys(obj, []string{"key", "value", "actor", "reason_code"}, switchSetKeys); err != nil {
		return err
	}
	keyStr, err := asEnum(obj["key"], enumSwitchKey)
	if err != nil {
		return fmt.Errorf("key: %w", err)
	}
	val, err := asInt(obj["value"], true, 0, true, 256)
	if err != nil {
		return fmt.Errorf("value: %w", err)
	}
	if _, err := asEnum(obj["actor"], enumActor); err != nil {
		return fmt.Errorf("actor: %w", err)
	}
	if _, err := asEnum(obj["reason_code"], enumReasonCode); err != nil {
		return fmt.Errorf("reason_code: %w", err)
	}
	if v, ok := obj["note"]; ok {
		if err := checkNote(v); err != nil {
			return fmt.Errorf("note: %w", err)
		}
	}
	switch SwitchKey(keyStr) {
	case SwitchKeyCPUCapacityTokens:
		if val < 1 {
			return errors.New("cpu_capacity_tokens value must be >= 1")
		}
	case SwitchKeyPauseInteractive, SwitchKeyPauseProd, SwitchKeyPauseWork, SwitchKeyPauseBg:
		if val != 0 && val != 1 {
			return fmt.Errorf("%s value must be 0 or 1, got %d", keyStr, val)
		}
	}
	return nil
}

var (
	statusKeys            = keySet("host_id", "mode", "instance_id", "boot_id", "contract_version", "now", "recovering", "capacity", "switches", "leases", "unleased_slices", "psi")
	statusCapacityKeys    = keySet("cpu", "mem", "gpu")
	statusCapacityCPUKeys = keySet("capacity_tokens", "charged_tokens", "free_tokens")
	statusCapacityMemKeys = keySet("total_mib", "reserve_mib", "budget_mib", "charged_mib", "free_mib", "available_mib")
	statusCapacityGPUKeys = keySet("present", "render_minor", "holder_lease_id", "lock_delay_until", "scan")
	statusGPUScanKeys     = keySet("scan_scope", "scanned_at", "unleased")
	statusPSIKeys         = keySet("cpu_some_avg10_bp", "mem_some_avg10_bp")
)

func validateStatus(obj map[string]any) error {
	req := []string{"host_id", "mode", "instance_id", "boot_id", "contract_version", "now", "recovering", "capacity", "switches", "leases", "unleased_slices", "psi"}
	if err := checkObjectKeys(obj, req, statusKeys); err != nil {
		return err
	}
	if err := checkHostID(obj["host_id"]); err != nil {
		return fmt.Errorf("host_id: %w", err)
	}
	if _, err := asEnum(obj["mode"], enumMode); err != nil {
		return fmt.Errorf("mode: %w", err)
	}
	if err := checkUUID(obj["instance_id"]); err != nil {
		return fmt.Errorf("instance_id: %w", err)
	}
	if err := checkUUID(obj["boot_id"]); err != nil {
		return fmt.Errorf("boot_id: %w", err)
	}
	if err := validateContractVersion(obj["contract_version"]); err != nil {
		return fmt.Errorf("contract_version: %w", err)
	}
	if err := checkTimestamp(obj["now"]); err != nil {
		return fmt.Errorf("now: %w", err)
	}
	if _, err := asBool(obj["recovering"]); err != nil {
		return fmt.Errorf("recovering: %w", err)
	}
	capObj, err := asObject(obj["capacity"])
	if err != nil {
		return fmt.Errorf("capacity: %w", err)
	}
	if err := checkObjectKeys(capObj, []string{"cpu", "mem", "gpu"}, statusCapacityKeys); err != nil {
		return fmt.Errorf("capacity: %w", err)
	}
	cpuObj, err := asObject(capObj["cpu"])
	if err != nil {
		return fmt.Errorf("capacity.cpu: %w", err)
	}
	if err := checkObjectKeys(cpuObj, []string{"capacity_tokens", "charged_tokens", "free_tokens"}, statusCapacityCPUKeys); err != nil {
		return fmt.Errorf("capacity.cpu: %w", err)
	}
	if err := checkSeq(cpuObj["capacity_tokens"]); err != nil {
		return fmt.Errorf("capacity.cpu.capacity_tokens: %w", err)
	}
	if err := checkNonNegInt(cpuObj["charged_tokens"]); err != nil {
		return fmt.Errorf("capacity.cpu.charged_tokens: %w", err)
	}
	if _, err := asInt(cpuObj["free_tokens"], false, 0, false, 0); err != nil {
		return fmt.Errorf("capacity.cpu.free_tokens: %w", err)
	}

	memObj, err := asObject(capObj["mem"])
	if err != nil {
		return fmt.Errorf("capacity.mem: %w", err)
	}
	if err := checkObjectKeys(memObj, []string{"total_mib", "reserve_mib", "budget_mib", "charged_mib", "free_mib", "available_mib"}, statusCapacityMemKeys); err != nil {
		return fmt.Errorf("capacity.mem: %w", err)
	}
	for _, k := range []string{"total_mib", "reserve_mib", "charged_mib", "available_mib"} {
		if err := checkNonNegInt(memObj[k]); err != nil {
			return fmt.Errorf("capacity.mem.%s: %w", k, err)
		}
	}
	for _, k := range []string{"budget_mib", "free_mib"} {
		if _, err := asInt(memObj[k], false, 0, false, 0); err != nil {
			return fmt.Errorf("capacity.mem.%s: %w", k, err)
		}
	}

	gpuObj, err := asObject(capObj["gpu"])
	if err != nil {
		return fmt.Errorf("capacity.gpu: %w", err)
	}
	if err := checkObjectKeys(gpuObj, []string{"present", "render_minor", "holder_lease_id", "lock_delay_until", "scan"}, statusCapacityGPUKeys); err != nil {
		return fmt.Errorf("capacity.gpu: %w", err)
	}
	if _, err := asBool(gpuObj["present"]); err != nil {
		return fmt.Errorf("capacity.gpu.present: %w", err)
	}
	if err := asNullable(gpuObj["render_minor"], func(x any) error {
		_, err := asInt(x, true, 128, true, 255)
		return err
	}); err != nil {
		return fmt.Errorf("capacity.gpu.render_minor: %w", err)
	}
	if err := asNullable(gpuObj["holder_lease_id"], checkUUID); err != nil {
		return fmt.Errorf("capacity.gpu.holder_lease_id: %w", err)
	}
	if err := asNullable(gpuObj["lock_delay_until"], checkTimestamp); err != nil {
		return fmt.Errorf("capacity.gpu.lock_delay_until: %w", err)
	}
	scanObj, err := asObject(gpuObj["scan"])
	if err != nil {
		return fmt.Errorf("capacity.gpu.scan: %w", err)
	}
	if err := checkObjectKeys(scanObj, []string{"scan_scope", "scanned_at", "unleased"}, statusGPUScanKeys); err != nil {
		return fmt.Errorf("capacity.gpu.scan: %w", err)
	}
	if _, err := asEnum(scanObj["scan_scope"], enumScanScope); err != nil {
		return fmt.Errorf("capacity.gpu.scan.scan_scope: %w", err)
	}
	if err := asNullable(scanObj["scanned_at"], checkTimestamp); err != nil {
		return fmt.Errorf("capacity.gpu.scan.scanned_at: %w", err)
	}
	unleased, err := asArray(scanObj["unleased"], 0)
	if err != nil {
		return fmt.Errorf("capacity.gpu.scan.unleased: %w", err)
	}
	for i, item := range unleased {
		if err := validateUnleasedGPUHolder(item); err != nil {
			return fmt.Errorf("capacity.gpu.scan.unleased[%d]: %w", i, err)
		}
	}

	switches, err := asArray(obj["switches"], 0)
	if err != nil {
		return fmt.Errorf("switches: %w", err)
	}
	for i, item := range switches {
		sw, err := asObject(item)
		if err != nil {
			return fmt.Errorf("switches[%d]: %w", i, err)
		}
		if err := validateSwitchRecord(sw); err != nil {
			return fmt.Errorf("switches[%d]: %w", i, err)
		}
	}
	leases, err := asArray(obj["leases"], 0)
	if err != nil {
		return fmt.Errorf("leases: %w", err)
	}
	for i, item := range leases {
		l, err := asObject(item)
		if err != nil {
			return fmt.Errorf("leases[%d]: %w", i, err)
		}
		if err := validateLease(l); err != nil {
			return fmt.Errorf("leases[%d]: %w", i, err)
		}
	}
	slices, err := asArray(obj["unleased_slices"], 0)
	if err != nil {
		return fmt.Errorf("unleased_slices: %w", err)
	}
	for i, item := range slices {
		if err := validateUnleasedSlice(item); err != nil {
			return fmt.Errorf("unleased_slices[%d]: %w", i, err)
		}
	}
	if err := asNullable(obj["psi"], func(x any) error {
		p, err := asObject(x)
		if err != nil {
			return err
		}
		if err := checkObjectKeys(p, []string{"cpu_some_avg10_bp", "mem_some_avg10_bp"}, statusPSIKeys); err != nil {
			return err
		}
		if _, err := asInt(p["cpu_some_avg10_bp"], true, 0, true, 10000); err != nil {
			return fmt.Errorf("cpu_some_avg10_bp: %w", err)
		}
		if _, err := asInt(p["mem_some_avg10_bp"], true, 0, true, 10000); err != nil {
			return fmt.Errorf("mem_some_avg10_bp: %w", err)
		}
		return nil
	}); err != nil {
		return fmt.Errorf("psi: %w", err)
	}
	return nil
}

// Event & payload validators.

var (
	eventKeys              = keySet("seq", "event_id", "at", "instance_id", "host_id", "kind", "severity", "lease_id", "session_id", "payload")
	sessionPayloadKeys     = keySet("tenant", "holder", "ttl_s", "bind_peer", "end_reason")
	transitionPayloadKeys  = keySet("seq", "from_state", "to_state", "class", "tenant", "end_reason", "outcome", "waited_ms", "wait_ms_by_reason", "usage")
	overduePayloadKeys     = keySet("since", "overdue_s")
	confirmDeniedKeys      = keySet("cause", "lease_state", "peer_pid")
	throttlePayloadKeys    = keySet("mem_high_events", "mem_max_events", "mem_oom_kills", "mem_high_mib", "mem_current_bytes")
	gpuUnleasedPayloadKeys = keySet("holders")
	daemonPayloadKeys      = keySet("boot_id", "mode", "contract_version", "reset_cause")
	reclaimPayloadKeys     = keySet("sessions_renewed", "sessions_ended", "slices_kept", "slices_stopped", "slices_orphaned", "leases_ended")
	enforcementPayloadKeys = keySet("operation", "unit", "dbus_error")
	clockPayloadKeys       = keySet("wall_minus_mono_ms")
	stallPayloadKeys       = keySet("stall_ms", "sessions_extended")
)

func validateEvent(obj map[string]any) error {
	req := []string{"seq", "event_id", "at", "instance_id", "host_id", "kind", "severity", "payload"}
	if err := checkObjectKeys(obj, req, eventKeys); err != nil {
		return err
	}
	if err := checkSeq(obj["seq"]); err != nil {
		return fmt.Errorf("seq: %w", err)
	}
	if err := checkUUID(obj["event_id"]); err != nil {
		return fmt.Errorf("event_id: %w", err)
	}
	if err := checkTimestamp(obj["at"]); err != nil {
		return fmt.Errorf("at: %w", err)
	}
	if err := checkUUID(obj["instance_id"]); err != nil {
		return fmt.Errorf("instance_id: %w", err)
	}
	if err := checkHostID(obj["host_id"]); err != nil {
		return fmt.Errorf("host_id: %w", err)
	}
	kindStr, err := asEnum(obj["kind"], enumEventKind)
	if err != nil {
		return fmt.Errorf("kind: %w", err)
	}
	sevStr, err := asEnum(obj["severity"], enumSeverity)
	if err != nil {
		return fmt.Errorf("severity: %w", err)
	}
	if v, ok := obj["lease_id"]; ok {
		if err := checkUUID(v); err != nil {
			return fmt.Errorf("lease_id: %w", err)
		}
	}
	if v, ok := obj["session_id"]; ok {
		if err := checkUUID(v); err != nil {
			return fmt.Errorf("session_id: %w", err)
		}
	}
	payload, err := asObject(obj["payload"])
	if err != nil {
		return fmt.Errorf("payload: %w", err)
	}

	var wantSev Severity
	var needSession, needLease bool
	var checkPayload func(map[string]any) error

	switch Kind(kindStr) {
	case KindSessionOpened, KindSessionClosed, KindSessionExpired:
		wantSev, needSession, checkPayload = SeverityInfo, true, validateSessionPayload
	case KindLeaseQueued, KindLeaseRejected, KindLeaseGranted, KindLeaseReleased,
		KindLeaseCancelled, KindLeaseTimedOut, KindLeaseExpired, KindLeaseDraining, KindLeaseRevoked:
		wantSev, needSession, needLease, checkPayload = SeverityInfo, true, true, validateTransitionPayload
	case KindLeaseWaitChanged:
		wantSev, needSession, needLease, checkPayload = SeverityInfo, true, true, validateWaitStatus
	case KindLeaseZombie, KindHoldOverdue, KindLeaseWaitLong:
		wantSev, needSession, needLease, checkPayload = SeverityWarning, true, true, validateOverduePayload
	case KindLeaseConfirmDenied:
		wantSev, needSession, needLease, checkPayload = SeverityWarning, true, true, validateConfirmDeniedPayload
	case KindLeaseMemThrottled:
		wantSev, needSession, needLease, checkPayload = SeverityWarning, true, true, validateThrottlePayload
	case KindGPUUnleasedDetected:
		wantSev, checkPayload = SeverityAlert, validateGPUUnleasedPayload
	case KindGPUUnleasedCleared:
		wantSev, checkPayload = SeverityInfo, validateGPUUnleasedPayload
	case KindOrphanSlice:
		wantSev, checkPayload = SeverityWarning, func(p map[string]any) error { return validateUnleasedSlice(p) }
	case KindSwitchChanged:
		wantSev, checkPayload = SeverityInfo, validateSwitchRecord
	case KindDaemonStarted:
		wantSev, checkPayload = SeverityInfo, validateDaemonPayload
	case KindReclaimDone:
		wantSev, checkPayload = SeverityInfo, validateReclaimPayload
	case KindEnforcementError:
		wantSev, checkPayload = SeverityAlert, validateEnforcementPayload
	case KindClockRebased:
		wantSev, checkPayload = SeverityWarning, validateClockPayload
	case KindWriterStall:
		wantSev, checkPayload = SeverityWarning, validateStallPayload
	}

	if Severity(sevStr) != wantSev {
		return fmt.Errorf("event kind %s requires severity %s, got %s", kindStr, wantSev, sevStr)
	}
	if needSession && !hasKey(obj, "session_id") {
		return fmt.Errorf("event kind %s requires session_id", kindStr)
	}
	if needLease && !hasKey(obj, "lease_id") {
		return fmt.Errorf("event kind %s requires lease_id", kindStr)
	}
	if err := checkPayload(payload); err != nil {
		return fmt.Errorf("payload: %w", err)
	}
	return nil
}

func validateSessionPayload(obj map[string]any) error {
	if err := checkObjectKeys(obj, []string{"tenant", "holder", "ttl_s", "bind_peer"}, sessionPayloadKeys); err != nil {
		return err
	}
	if _, err := asEnum(obj["tenant"], enumTenant); err != nil {
		return fmt.Errorf("tenant: %w", err)
	}
	if err := checkLabel(obj["holder"]); err != nil {
		return fmt.Errorf("holder: %w", err)
	}
	if _, err := asInt(obj["ttl_s"], true, 10, true, 600); err != nil {
		return fmt.Errorf("ttl_s: %w", err)
	}
	if _, err := asBool(obj["bind_peer"]); err != nil {
		return fmt.Errorf("bind_peer: %w", err)
	}
	if v, ok := obj["end_reason"]; ok {
		if _, err := asEnum(v, enumSessionEndReason); err != nil {
			return fmt.Errorf("end_reason: %w", err)
		}
	}
	return nil
}

func validateTransitionPayload(obj map[string]any) error {
	req := []string{"seq", "from_state", "to_state", "class", "tenant", "end_reason"}
	if err := checkObjectKeys(obj, req, transitionPayloadKeys); err != nil {
		return err
	}
	if err := checkSeq(obj["seq"]); err != nil {
		return fmt.Errorf("seq: %w", err)
	}
	var fromStateStr string
	if err := asNullable(obj["from_state"], func(x any) error {
		s, err := asEnum(x, enumLeaseState)
		fromStateStr = s
		return err
	}); err != nil {
		return fmt.Errorf("from_state: %w", err)
	}
	toStateStr, err := asEnum(obj["to_state"], enumLeaseState)
	if err != nil {
		return fmt.Errorf("to_state: %w", err)
	}
	if _, err := asEnum(obj["class"], enumClass); err != nil {
		return fmt.Errorf("class: %w", err)
	}
	if _, err := asEnum(obj["tenant"], enumTenant); err != nil {
		return fmt.Errorf("tenant: %w", err)
	}
	if err := asNullable(obj["end_reason"], func(x any) error {
		_, err := asEnum(x, enumEndReason)
		return err
	}); err != nil {
		return fmt.Errorf("end_reason: %w", err)
	}
	if v, ok := obj["outcome"]; ok {
		if _, err := asEnum(v, enumOutcome); err != nil {
			return fmt.Errorf("outcome: %w", err)
		}
	}
	if v, ok := obj["waited_ms"]; ok {
		if err := checkNonNegInt(v); err != nil {
			return fmt.Errorf("waited_ms: %w", err)
		}
	}
	if v, ok := obj["wait_ms_by_reason"]; ok {
		if err := validateWaitMsByReason(v); err != nil {
			return fmt.Errorf("wait_ms_by_reason: %w", err)
		}
	}
	if v, ok := obj["usage"]; ok {
		u, err := asObject(v)
		if err != nil {
			return fmt.Errorf("usage: %w", err)
		}
		if err := validateUsageSummary(u); err != nil {
			return fmt.Errorf("usage: %w", err)
		}
	}
	if LeaseState(toStateStr) != LeaseStateQueued {
		if !hasKey(obj, "waited_ms") || !hasKey(obj, "wait_ms_by_reason") {
			return errors.New("transition to non-queued state requires waited_ms and wait_ms_by_reason")
		}
	}
	fromHolding := fromStateStr == string(LeaseStateGranted) || fromStateStr == string(LeaseStateDraining)
	toTerminal := toStateStr == string(LeaseStateReleased) || toStateStr == string(LeaseStateExpired) || toStateStr == string(LeaseStateRevoked)
	if fromHolding && toTerminal {
		if !hasKey(obj, "usage") {
			return errors.New("transition from holding to terminal state requires usage")
		}
	} else {
		if hasKey(obj, "usage") {
			return errors.New("usage is only allowed on transitions from granted/draining to released/expired/revoked")
		}
	}
	return nil
}

func validateOverduePayload(obj map[string]any) error {
	if err := checkObjectKeys(obj, []string{"since", "overdue_s"}, overduePayloadKeys); err != nil {
		return err
	}
	if err := checkTimestamp(obj["since"]); err != nil {
		return fmt.Errorf("since: %w", err)
	}
	if err := checkNonNegInt(obj["overdue_s"]); err != nil {
		return fmt.Errorf("overdue_s: %w", err)
	}
	return nil
}

func validateConfirmDeniedPayload(obj map[string]any) error {
	if err := checkObjectKeys(obj, []string{"cause", "lease_state", "peer_pid"}, confirmDeniedKeys); err != nil {
		return err
	}
	if _, err := asEnum(obj["cause"], enumConfirmDeniedCause); err != nil {
		return fmt.Errorf("cause: %w", err)
	}
	if _, err := asEnum(obj["lease_state"], enumLeaseState); err != nil {
		return fmt.Errorf("lease_state: %w", err)
	}
	if err := checkSeq(obj["peer_pid"]); err != nil {
		return fmt.Errorf("peer_pid: %w", err)
	}
	return nil
}

func validateThrottlePayload(obj map[string]any) error {
	req := []string{"mem_high_events", "mem_max_events", "mem_oom_kills", "mem_high_mib", "mem_current_bytes"}
	if err := checkObjectKeys(obj, req, throttlePayloadKeys); err != nil {
		return err
	}
	for _, k := range []string{"mem_high_events", "mem_max_events", "mem_oom_kills", "mem_current_bytes"} {
		if err := checkNonNegInt(obj[k]); err != nil {
			return fmt.Errorf("%s: %w", k, err)
		}
	}
	if err := checkSeq(obj["mem_high_mib"]); err != nil {
		return fmt.Errorf("mem_high_mib: %w", err)
	}
	return nil
}

func validateGPUUnleasedPayload(obj map[string]any) error {
	if err := checkObjectKeys(obj, []string{"holders"}, gpuUnleasedPayloadKeys); err != nil {
		return err
	}
	holders, err := asArray(obj["holders"], 0)
	if err != nil {
		return fmt.Errorf("holders: %w", err)
	}
	for i, item := range holders {
		if err := validateUnleasedGPUHolder(item); err != nil {
			return fmt.Errorf("holders[%d]: %w", i, err)
		}
	}
	return nil
}

func validateDaemonPayload(obj map[string]any) error {
	if err := checkObjectKeys(obj, []string{"boot_id", "mode", "contract_version", "reset_cause"}, daemonPayloadKeys); err != nil {
		return err
	}
	if err := checkUUID(obj["boot_id"]); err != nil {
		return fmt.Errorf("boot_id: %w", err)
	}
	if _, err := asEnum(obj["mode"], enumMode); err != nil {
		return fmt.Errorf("mode: %w", err)
	}
	if err := validateContractVersion(obj["contract_version"]); err != nil {
		return fmt.Errorf("contract_version: %w", err)
	}
	if _, err := asEnum(obj["reset_cause"], enumResetCause); err != nil {
		return fmt.Errorf("reset_cause: %w", err)
	}
	return nil
}

func validateReclaimPayload(obj map[string]any) error {
	req := []string{"sessions_renewed", "sessions_ended", "slices_kept", "slices_stopped", "slices_orphaned", "leases_ended"}
	if err := checkObjectKeys(obj, req, reclaimPayloadKeys); err != nil {
		return err
	}
	for _, k := range req {
		if err := checkNonNegInt(obj[k]); err != nil {
			return fmt.Errorf("%s: %w", k, err)
		}
	}
	return nil
}

func validateEnforcementPayload(obj map[string]any) error {
	if err := checkObjectKeys(obj, []string{"operation", "unit", "dbus_error"}, enforcementPayloadKeys); err != nil {
		return err
	}
	if _, err := asEnum(obj["operation"], enumEnforcementOp); err != nil {
		return fmt.Errorf("operation: %w", err)
	}
	if err := checkUnitName(obj["unit"]); err != nil {
		return fmt.Errorf("unit: %w", err)
	}
	if _, err := asString(obj["dbus_error"], 0, 256); err != nil {
		return fmt.Errorf("dbus_error: %w", err)
	}
	return nil
}

func validateClockPayload(obj map[string]any) error {
	if err := checkObjectKeys(obj, []string{"wall_minus_mono_ms"}, clockPayloadKeys); err != nil {
		return err
	}
	if _, err := asInt(obj["wall_minus_mono_ms"], false, 0, false, 0); err != nil {
		return fmt.Errorf("wall_minus_mono_ms: %w", err)
	}
	return nil
}

func validateStallPayload(obj map[string]any) error {
	if err := checkObjectKeys(obj, []string{"stall_ms", "sessions_extended"}, stallPayloadKeys); err != nil {
		return err
	}
	if _, err := asInt(obj["stall_ms"], true, 1000, false, 0); err != nil {
		return fmt.Errorf("stall_ms: %w", err)
	}
	if err := checkNonNegInt(obj["sessions_extended"]); err != nil {
		return fmt.Errorf("sessions_extended: %w", err)
	}
	return nil
}
