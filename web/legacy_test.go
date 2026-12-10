package web

import (
	"encoding/json"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/CADMonkey21/p2pool-go-VTC/stratum"
	"github.com/CADMonkey21/p2pool-go-VTC/work"
)

// With no shares, CalculatePPLNSOutputs puts the whole reward on address "".
// That must not show up as a payout.
func TestPayoutsVTCSkipsEmptyAddress(t *testing.T) {
	got := payoutsVTC([]work.PayoutOutput{{Address: "", Amount: 625000000}, {Address: "VabC", Amount: 150000000}, {Address: "Vzero", Amount: 0}})
	want := map[string]float64{"VabC": 1.5}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func TestPayoutsVTCEmpty(t *testing.T) {
	if got := payoutsVTC(nil); got == nil || len(got) != 0 {
		t.Fatalf("got %#v, want empty non-nil map", got)
	}
}

func TestNodeReady(t *testing.T) {
	cases := []struct {
		synced, tmpl, solo bool
		peers, shares      int
		want               bool
	}{
		{true, true, false, 1, 0, true},
		{true, true, false, 0, 5, true},
		{true, true, true, 0, 0, true},
		{true, true, false, 0, 0, false},
		{false, true, false, 3, 3, false},
		{true, false, false, 3, 3, false},
	}
	for _, c := range cases {
		if got := nodeReady(c.synced, c.tmpl, c.solo, c.peers, c.shares); got != c.want {
			t.Errorf("%+v: got %v", c, got)
		}
	}
}

// OCM reads these two endpoints the way it reads a legacy p2pool node.
func TestLegacyEndpointsShape(t *testing.T) {
	d := NewDashboard(work.NewWorkManager(nil, work.NewShareChain(nil)), nil, &stratum.StratumServer{}, time.Now())

	rec := httptest.NewRecorder()
	d.ServeLocalStats(rec, httptest.NewRequest("GET", "/local_stats", nil))
	var ls map[string]interface{}
	if err := json.Unmarshal(rec.Body.Bytes(), &ls); err != nil {
		t.Fatal(err)
	}
	if ls["fee"] != 0.0 || ls["donation_proportion"] != 0.0 || ls["synced"] != false {
		t.Fatalf("local_stats = %v", ls)
	}
	// The node list OCM's older releases read must stay legacy-only; this is
	// how its maintainers tell a p2pool-go node apart on the same address.
	if ls["network"] != "p2pool-go" {
		t.Fatalf("network = %v, want p2pool-go", ls["network"])
	}
	if _, ok := ls["miner_hash_rates"].(map[string]interface{}); !ok {
		t.Fatalf("miner_hash_rates not an object: %v", ls["miner_hash_rates"])
	}

	rec = httptest.NewRecorder()
	d.ServeCurrentPayouts(rec, httptest.NewRequest("GET", "/current_payouts", nil))
	if body := strings.TrimSpace(rec.Body.String()); body != "{}" {
		t.Fatalf("current_payouts on empty chain = %s, want {}", body)
	}
}
