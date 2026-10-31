package work

import (
	"testing"

	"github.com/CADMonkey21/p2pool-go-VTC/config"
)

// /local_stats reports a fee of 0 (chargedFeePercent in web/legacy.go)
// because payouts ignore config.Active.Fee. If payouts start taking a fee,
// this test fails and that constant must change with it.
func TestPPLNSIgnoresConfiguredFee(t *testing.T) {
	oldFee, oldAddr := config.Active.Fee, config.Active.PoolAddress
	defer func() { config.Active.Fee, config.Active.PoolAddress = oldFee, oldAddr }()
	config.Active.Fee = 5
	config.Active.PoolAddress = "vtc1qx9wlulctjps59jnlcg04z3jwnkku5tgwkj0j0l"

	sc := newTestShareChain()
	root := testShare(1, 0, nil, 1)
	child := testShare(1, 1, root.Hash, 1)
	if sc.AddShares([]Share{root, child}) != 2 {
		t.Fatal("shares not added")
	}

	const reward = 625000000
	var total int64
	for _, out := range CalculatePPLNSOutputs(reward, "", sc) {
		if out.Address == config.Active.PoolAddress {
			t.Errorf("pool address paid %d sats; payouts now take a fee", out.Amount)
		}
		total += out.Amount
	}
	if total != reward {
		t.Fatalf("outputs pay %d sats, want the full %d", total, reward)
	}
}
