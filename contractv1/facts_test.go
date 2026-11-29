package contractv1_test

import (
	"fmt"
	"testing"

	"github.com/Shiftuia/hostres/contractv1"
)

// The capacity switch is bounded by a conditional of switch-set, so its exported
// limits are held to what the decoder accepts.
func TestCPUCapacityLimitsEqualSwitchSet(t *testing.T) {
	for value, valid := range map[int]bool{
		contractv1.MinCPUCapacityTokens - 1: false,
		contractv1.MinCPUCapacityTokens:     true,
		contractv1.MaxCPUCapacityTokens:     true,
		contractv1.MaxCPUCapacityTokens + 1: false,
	} {
		body := fmt.Appendf(nil, `{"key":"cpu_capacity_tokens","value":%d,"actor":%q,"reason_code":"test"}`,
			value, contractv1.ActorCLI)
		if _, err := contractv1.Decode("switch-set.schema.json", body); (err == nil) != valid {
			t.Errorf("capacity %d: %v, want accepted = %t", value, err, valid)
		}
	}
}
