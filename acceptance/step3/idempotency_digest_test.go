package acceptance_test

// Golden idempotency digests (INV-18). The stored request_sha256 is the SHA-256 of the daemon's marshalled
// lease request after strict decoding and defaults. A client that retries a submit across an upgrade replays
// against the digest the old daemon stored, so any change of that marshalled form (a new defaulted request
// field, another member spelling, another encoder) answers idempotency_conflict to a request it should
// replay. These digests are pinned so such a change fails the check and has to come with a versioned
// canonical form instead of silently moving the digest.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/Shiftuia/hostres/contractv1"
	"github.com/Shiftuia/hostres/store"
)

const leaseRequestExamples = repoRoot + "/contracts/examples/lease-request/"

// goldenLeaseRequestDigests is the hex SHA-256 of the canonical body of every valid lease-request example.
// Never update a value to make the test pass: a changed digest breaks replay across an upgrade (INV-18).
var goldenLeaseRequestDigests = map[string]string{
	"client-a-agent.json": "3e7ca85d72f7668357890b8e8bb5ade81b9f08261199c6bd6de29c3d863c6c8f",
	"gpu-step.json":       "5b194bc6b00e7086bfa07f88ed775dfdb31bd3ded166038e8fa731c5571fd40d",
	"interactive.json":    "32a75f23318bac0909a16ae3441c63bff5deaaeb49aed35b41d0e74b45f78ab2",
	"prod-render.json":    "bfb0c7c5b44b6bf66d6d6ea54a4c5d5ddc27b37813e9e1863a39e0edf24c594f",
}

// validLeaseRequestExamples lists the lease-request examples that are not invalid-*.json, sorted.
func validLeaseRequestExamples(t *testing.T) []string {
	t.Helper()
	entries, err := os.ReadDir(leaseRequestExamples)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") || strings.HasPrefix(e.Name(), "invalid-") {
			continue
		}
		names = append(names, e.Name())
	}
	slices.Sort(names)
	if len(names) == 0 {
		t.Fatalf("no valid lease-request examples in %s", leaseRequestExamples)
	}
	return names
}

func readLeaseRequestExample(t *testing.T, name string) ([]byte, contractv1.LeaseRequest) {
	t.Helper()
	raw, err := os.ReadFile(leaseRequestExamples + name)
	if err != nil {
		t.Fatal(err)
	}
	v, err := contractv1.Decode("lease-request.schema.json", raw)
	if err != nil {
		t.Fatalf("example %s does not decode strictly: %v", name, err)
	}
	return raw, *v.(*contractv1.LeaseRequest)
}

func hexDigest(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// TestGoldenLeaseRequestDigestsCoverEveryExample: the golden table names exactly the valid lease-request
// examples, so a new example needs its digest pinned and a removed one cannot leave a stale entry behind.
func TestGoldenLeaseRequestDigestsCoverEveryExample(t *testing.T) {
	names := validLeaseRequestExamples(t)
	var golden []string
	for name := range goldenLeaseRequestDigests {
		golden = append(golden, name)
	}
	slices.Sort(golden)
	if !slices.Equal(names, golden) {
		t.Fatalf("golden digests cover %v, the valid lease-request examples are %v", golden, names)
	}
}

// TestLeaseRequestDigestIsGolden pins the digest of every valid lease-request example twice: as the SHA-256 of
// json.Marshal of the strictly decoded request (the canonical form the daemon hashes), and as the
// request_sha256 the daemon actually stores for a submit of the example's bytes, which a replay of the same
// bytes must then match. INV-18
func TestLeaseRequestDigestIsGolden(t *testing.T) {
	names := validLeaseRequestExamples(t)

	t.Run("canonical marshalled form", func(t *testing.T) {
		for _, name := range names {
			_, req := readLeaseRequestExample(t, name)
			canonical, err := json.Marshal(req)
			if err != nil {
				t.Fatalf("%s: json.Marshal: %v", name, err)
			}
			if got, want := hexDigest(canonical), goldenLeaseRequestDigests[name]; got != want {
				t.Errorf("%s: canonical digest %s, golden %s; canonical body %s\n"+
					"a changed digest makes a retry across the upgrade an idempotency_conflict (INV-18)",
					name, got, want, canonical)
			}
		}
	})

	t.Run("stored by the daemon and matched on replay", func(t *testing.T) {
		h := newHarness(t)
		s := h.open("client-a", 600)
		for _, name := range names {
			raw, _ := readLeaseRequestExample(t, name)
			first := h.submit(s, raw)
			if first.status != http.StatusCreated && (first.status < 300 || first.code() != "lease_rejected") {
				t.Fatalf("%s: submit: want 201 or lease_rejected, got %v", name, first)
			}
			leaseID := str(t, first.obj, "lease_id")
			if got, want := h.storedRequestDigest(leaseID), goldenLeaseRequestDigests[name]; got != want {
				t.Errorf("%s: stored request_sha256 %s, golden %s\n"+
					"a changed digest makes a retry across the upgrade an idempotency_conflict (INV-18)", name, got, want)
			}
			again := h.submit(s, raw)
			switch {
			case first.status == http.StatusCreated && again.status != http.StatusOK:
				t.Errorf("%s: replay of the same bytes: want 200, got %v", name, again)
			case first.status != http.StatusCreated && again.code() != "lease_rejected":
				t.Errorf("%s: replay of a rejected request: want lease_rejected, got %v", name, again)
			}
			if got := str(t, again.obj, "lease_id"); got != leaseID {
				t.Errorf("%s: replay answered lease %s, want %s", name, got, leaseID)
			}
		}
	})
}

// storedRequestDigest reads the hex request_sha256 the daemon stored for a lease.
func (h *harness) storedRequestDigest(leaseID string) string {
	h.t.Helper()
	var sum []byte
	err := h.st.Read(context.Background(), func(tx store.Tx) error {
		return tx.QueryRowContext(context.Background(), `SELECT request_sha256 FROM leases WHERE id = ?`, leaseID).Scan(&sum)
	})
	if err != nil {
		h.t.Fatalf("read request_sha256 of lease %s: %v", leaseID, err)
	}
	if len(sum) != sha256.Size {
		h.t.Fatalf("lease %s: request_sha256 has %d bytes, want %d", leaseID, len(sum), sha256.Size)
	}
	return hex.EncodeToString(sum)
}

// TestAddedRequestFieldChangesGoldenDigest shows what the golden digests guard against: the generated
// LeaseRequest rebuilt field for field still hashes to the golden digest, and the same request with one added
// defaulted field (as a contract change that adds a nullable request member would generate) hashes to
// another digest, which an old stored row would answer with idempotency_conflict. INV-18
func TestAddedRequestFieldChangesGoldenDigest(t *testing.T) {
	reqType := reflect.TypeOf(contractv1.LeaseRequest{})
	fields := make([]reflect.StructField, 0, reqType.NumField()+1)
	for i := range reqType.NumField() {
		f := reqType.Field(i)
		fields = append(fields, reflect.StructField{Name: f.Name, Type: f.Type, Tag: f.Tag})
	}
	sameShape := reflect.StructOf(fields)
	withAdded := reflect.StructOf(append(slices.Clone(fields), reflect.StructField{
		Name: "AddedDefaulted",
		Type: reflect.TypeOf((*int)(nil)),
		Tag:  `json:"added_defaulted"`,
	}))

	rebuild := func(typ reflect.Type, req contractv1.LeaseRequest) []byte {
		t.Helper()
		src := reflect.ValueOf(req)
		dst := reflect.New(typ).Elem()
		for i := range src.NumField() {
			dst.Field(i).Set(src.Field(i))
		}
		out, err := json.Marshal(dst.Interface())
		if err != nil {
			t.Fatal(err)
		}
		return out
	}

	for _, name := range validLeaseRequestExamples(t) {
		t.Run(name, func(t *testing.T) {
			_, req := readLeaseRequestExample(t, name)
			golden := goldenLeaseRequestDigests[name]
			if got := hexDigest(rebuild(sameShape, req)); got != golden {
				t.Fatalf("control: LeaseRequest rebuilt with the same fields hashes to %s, golden %s", got, golden)
			}
			added := rebuild(withAdded, req)
			if got := hexDigest(added); got == golden {
				t.Fatalf("a request with an added defaulted field %s still hashes to the golden digest %s", added, golden)
			}
		})
	}
}
