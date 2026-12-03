SCHEMA_BASE := https://hostres.invalid/contracts/v1/
CONTRACT_SCHEMAS := $(sort $(wildcard contracts/v1/*.schema.json))

SCHEMA_ROOT_TYPES := \
	--schema-root-type $(SCHEMA_BASE)error.schema.json=ErrorReply \
	--schema-root-type $(SCHEMA_BASE)event.schema.json=EventRecord \
	--schema-root-type $(SCHEMA_BASE)grant.schema.json=Grant \
	--schema-root-type $(SCHEMA_BASE)health.schema.json=Health \
	--schema-root-type $(SCHEMA_BASE)heartbeat-request.schema.json=HeartbeatRequest \
	--schema-root-type $(SCHEMA_BASE)heartbeat-response.schema.json=HeartbeatResponse \
	--schema-root-type $(SCHEMA_BASE)lease-request.schema.json=LeaseRequest \
	--schema-root-type $(SCHEMA_BASE)lease.schema.json=LeaseView \
	--schema-root-type $(SCHEMA_BASE)metrics.schema.json=Metrics \
	--schema-root-type $(SCHEMA_BASE)release-receipt.schema.json=ReleaseReceipt \
	--schema-root-type $(SCHEMA_BASE)release-request.schema.json=ReleaseRequest \
	--schema-root-type $(SCHEMA_BASE)revoke-request.schema.json=RevokeRequest \
	--schema-root-type $(SCHEMA_BASE)session-close.schema.json=SessionClose \
	--schema-root-type $(SCHEMA_BASE)session-open.schema.json=SessionOpen \
	--schema-root-type $(SCHEMA_BASE)session.schema.json=SessionView \
	--schema-root-type $(SCHEMA_BASE)status.schema.json=Status \
	--schema-root-type $(SCHEMA_BASE)summary.schema.json=Summary \
	--schema-root-type $(SCHEMA_BASE)switch-record.schema.json=SwitchRecord \
	--schema-root-type $(SCHEMA_BASE)switch-set.schema.json=SwitchSet \
	--schema-root-type $(SCHEMA_BASE)usage-summary.schema.json=UsageSummary \
	--schema-root-type $(SCHEMA_BASE)wait-status.schema.json=WaitStatus

.PHONY: contracts contract-manifest check-contract-manifest queries check realproc perf

# Fails when a schema differs from the hashes recorded with the contract version.
check-contract-manifest:
	@go run ./tools/contractmanifest check

# Records changed schemas under a new version; BUMP is patch, minor or major.
contract-manifest:
	go run ./tools/contractmanifest update -bump "$(BUMP)"

contracts:
	@mkdir -p contractv1 contractv1/enum contractv1/types
	go tool go-jsonschema \
		-p types \
		--tags json \
		--disable-omitempty \
		--only-models \
		--capitalization ID \
		--capitalization CPU \
		--capitalization GPU \
		--capitalization PSI \
		--capitalization UUID \
		--capitalization TTL \
		--capitalization MiB \
		$(SCHEMA_ROOT_TYPES) \
		-o contractv1/types/types_gen.go \
		$(CONTRACT_SCHEMAS)
	go run ./internal/contractgen $(SCHEMA_ROOT_TYPES)

queries:
	go tool sqlc generate

check:
	./scripts/check.sh

realproc:
	go test -tags realproc -count=1 -v ./acceptance/step5/realproc/

# Wall-clock grant latency on fake systemd (p99 < 100 ms, no race detector); run it on a quiet host.
perf:
	go test -tags perf -race=false -count=1 -run '^TestGrantP99DuringCloseAndRescan$$' -v ./acceptance/step4/
