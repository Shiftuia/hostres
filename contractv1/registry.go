package contractv1

func strictDecoder[T any](validate func(map[string]any) error) func([]byte) (any, error) {
	return func(data []byte) (any, error) {
		obj, err := parseSingleJSONObject(data)
		if err != nil {
			return nil, err
		}
		if err := validate(obj); err != nil {
			return nil, err
		}
		return decodeInto[T](data)
	}
}

// Decoders maps each message schema file name of contracts/v1 to its strict decoder.
var Decoders = map[string]func([]byte) (any, error){
	"error.schema.json":              strictDecoder[Error](validateError),
	"event.schema.json":              strictDecoder[Event](validateEvent),
	"grant.schema.json":              strictDecoder[Grant](validateGrant),
	"health.schema.json":             strictDecoder[Health](validateHealth),
	"heartbeat-request.schema.json":  strictDecoder[HeartbeatRequest](validateHeartbeatRequest),
	"heartbeat-response.schema.json": strictDecoder[HeartbeatResponse](validateHeartbeatResponse),
	"lease-request.schema.json":      strictDecoder[LeaseRequest](validateLeaseRequest),
	"lease.schema.json":              strictDecoder[Lease](validateLease),
	"metrics.schema.json":            strictDecoder[Metrics](validateMetrics),
	"release-receipt.schema.json":    strictDecoder[ReleaseReceipt](validateReleaseReceipt),
	"release-request.schema.json":    strictDecoder[ReleaseRequest](validateReleaseRequest),
	"revoke-request.schema.json":     strictDecoder[RevokeRequest](validateRevokeRequest),
	"session-close.schema.json":      strictDecoder[SessionClose](validateSessionClose),
	"session-open.schema.json":       strictDecoder[SessionOpen](validateSessionOpen),
	"session.schema.json":            strictDecoder[Session](validateSession),
	"status.schema.json":             strictDecoder[Status](validateStatus),
	"switch-record.schema.json":      strictDecoder[SwitchRecord](validateSwitchRecord),
	"switch-set.schema.json":         strictDecoder[SwitchSet](validateSwitchSet),
	"usage-summary.schema.json":      strictDecoder[UsageSummary](validateUsageSummary),
	"wait-status.schema.json":        strictDecoder[WaitStatus](validateWaitStatus),
}
