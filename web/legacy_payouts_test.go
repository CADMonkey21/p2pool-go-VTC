package web

import (
	"bytes"
	"encoding/json"
	"math"
	"net/http/httptest"
	"reflect"
	"testing"
	"time"

	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/wire"

	"github.com/CADMonkey21/p2pool-go-VTC/stratum"
	"github.com/CADMonkey21/p2pool-go-VTC/work"
)

// payoutShare returns a share by the miner whose 20-byte key hash is all
// minerByte, on top of parent, that passes validation without Verthash.
func payoutShare(i int, minerByte byte, parent *chainhash.Hash) work.Share {
	var hb [32]byte
	hb[0], hb[1] = 0xa0, byte(i)
	hash, _ := chainhash.NewHash(hb[:])
	var pow chainhash.Hash
	pow[31] = 1
	now := int32(time.Now().Unix())
	sh := work.Share{Hash: hash, POWHash: &pow, Target: work.DiffToTarget(1), Type: work.ShareVersionV2}
	sh.ShareInfo.ShareData.PreviousShareHash = parent
	sh.ShareInfo.ShareData.PubKeyHash = bytes.Repeat([]byte{minerByte}, 20)
	sh.ShareInfo.Timestamp = now
	sh.MinHeader.Timestamp = uint32(now)
	em := work.ComputeShareMetadataCommitment(sh.Type, sh.ShareInfo.ShareData.PreviousShareHash, sh.Target,
		sh.ShareInfo.ShareData.PubKeyHashVersion, sh.ShareInfo.ShareData.PubKeyHash, sh.ShareInfo.ShareData.Subsidy,
		sh.ShareInfo.ShareData.Donation, sh.ShareInfo.ShareData.StaleInfo, sh.ShareInfo.AbsHeight)
	tx := wire.NewMsgTx(wire.TxVersion)
	tx.AddTxIn(&wire.TxIn{SignatureScript: []byte{0x01, 0x00}})
	tx.AddTxOut(&wire.TxOut{Value: 0, PkScript: em})
	var buf bytes.Buffer
	_ = tx.Serialize(&buf)
	sh.ShareInfo.ShareData.CoinBase = buf.Bytes()
	return sh
}

// With shares on the chain, /current_payouts splits the block reward between
// the miners in VTC and pays out all of it.
func TestCurrentPayoutsPopulatedChain(t *testing.T) {
	sc := work.NewShareChain(nil)
	a1 := payoutShare(1, 0x01, nil)
	a2 := payoutShare(2, 0x01, a1.Hash)
	b1 := payoutShare(3, 0x02, a2.Hash)
	if sc.AddShares([]work.Share{a1, a2, b1}) != 3 {
		t.Fatal("shares not added")
	}
	d := NewDashboard(work.NewWorkManager(nil, sc), nil, &stratum.StratumServer{}, time.Now())

	rec := httptest.NewRecorder()
	d.ServeCurrentPayouts(rec, httptest.NewRequest("GET", "/current_payouts", nil))
	var got map[string]float64
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	minerA, minerB := work.DecodeShareAddress(&a1), work.DecodeShareAddress(&b1)
	if len(got) != 2 || got[minerA] <= got[minerB] || got[minerB] <= 0 {
		t.Fatalf("payouts = %v; want miner A (2 shares) paid more than miner B (1 share)", got)
	}
	reward := d.workManager.GetCurrentBlockReward()
	if total := got[minerA] + got[minerB]; math.Abs(total-reward) > 1e-8 {
		t.Fatalf("payouts total %v VTC, want the whole %v VTC reward", total, reward)
	}
	if math.Abs(got[minerA]-2*got[minerB]) > 1e-7 {
		t.Fatalf("payouts = %v; want A at twice B for equal-difficulty shares", got)
	}
}

// Two Stratum connections for one address count as one miner with their
// hashrates added, as legacy p2pool reports a miner per payout address.
func TestSumWorkerRates(t *testing.T) {
	got := sumWorkerRates([]workerRate{{"VabC", 100}, {" VabC ", 50}, {"", 70}, {"Vxyz", 10}})
	want := map[string]float64{"VabC": 150, "Vxyz": 10}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	if got := sumWorkerRates(nil); got == nil || len(got) != 0 {
		t.Fatalf("got %#v, want empty non-nil map", got)
	}
}
