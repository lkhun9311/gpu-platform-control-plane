package gateway

import (
	"math"
	"testing"
)

// The budget counts a request's share in whole thousandths of a resend.
// A share that is not a whole thousandth would be rounded to one, and the budget would then earn at another rate than
// the one configured, so it is refused.
// Mutation that turns this red: accept any share between a thousandth and one.
func TestAResendShareMustBeAWholeThousandth(t *testing.T) {
	for _, share := range []float64{0.0015, 0.0014, 0.1234567, 0.9995, 0.00149999} {
		if err := (ResendConfig{Share: share, Burst: 1}).Validate(); err == nil {
			t.Errorf("a share of %v was accepted, and the budget would earn %v per request", share, math.Round(share*wholeResend)/wholeResend)
		}
	}
	// Every whole thousandth is accepted, and earns exactly itself.
	for k := 1; k <= wholeResend; k++ {
		share := float64(k) / wholeResend
		if err := (ResendConfig{Share: share, Burst: 1}).Validate(); err != nil {
			t.Fatalf("a share of %v was refused: %v", share, err)
		}
		b := &resendBudgets{cfg: ResendConfig{Share: share, Burst: 2}, left: map[resendKey]int{{}: 0}}
		b.earn(resendKey{})
		if b.left[resendKey{}] != k {
			t.Fatalf("a share of %v earned %d thousandths, want %d", share, b.left[resendKey{}], k)
		}
	}
	// A share written as a decimal in a flag is the same number.
	for _, share := range []float64{0.1, 0.3, 0.7, 0.001, 0.025} {
		if err := (ResendConfig{Share: share, Burst: 1}).Validate(); err != nil {
			t.Errorf("a share of %v was refused: %v", share, err)
		}
	}
}
