package cu

import (
	"testing"
	"time"
)

func TestUnknownExpiryFollowsRealExpiry(t *testing.T) {
	now := time.Now().UTC()
	bs := Batches{{ID: "invalid", RemainingCU: 10, ExpiresAt: "unknown", ExpiryConfirmed: true}, {ID: "due", RemainingCU: 2, ExpiresAt: now.Add(time.Hour).Format(time.RFC3339), ExpiryConfirmed: true}}
	bs.Prepare(now)
	total, soon := bs.Totals(0)
	if bs[0].ID != "due" || total != 12 || soon != 2 {
		t.Fatalf("首批 %s，余额 %g，临期 %g", bs[0].ID, total, soon)
	}
}
