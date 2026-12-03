package work

import "testing"

func TestPayoutWindowLoadedEmpty(t *testing.T) {
	if newTestShareChain().PayoutWindowLoaded() {
		t.Fatal("an empty share chain has no payout window loaded")
	}
}

// A young chain shorter than the window is complete once it reaches genesis.
func TestPayoutWindowLoadedReachesGenesis(t *testing.T) {
	sc := newTestShareChain()
	root := testShare(1, 0, nil, 1)
	child := testShare(1, 1, root.Hash, 1)
	if sc.AddShares([]Share{root, child}) != 2 {
		t.Fatal("shares not added")
	}
	if !sc.PayoutWindowLoaded() {
		t.Fatal("a chain that reaches genesis has its whole payout window")
	}
}

// A node still downloading has a tip whose parents are missing.
func TestPayoutWindowLoadedMissingParent(t *testing.T) {
	sc := newTestShareChain()
	sc.loadTrusted([]Share{testShare(2, 1, testHash(9, 0), 1)})
	if sc.GetTipHash() == nil || sc.GetTipHash().IsEqual(sc.genesisHash) {
		t.Fatal("test setup: expected the loaded share to become the tip")
	}
	if sc.PayoutWindowLoaded() {
		t.Fatal("a tip with missing parents does not have its payout window loaded")
	}
}
