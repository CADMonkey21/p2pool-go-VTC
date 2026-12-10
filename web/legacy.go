package web

import (
	"encoding/json"
	"math"
	"net/http"
	"strings"
	"time"

	"github.com/CADMonkey21/p2pool-go-VTC/config"
	p2pnet "github.com/CADMonkey21/p2pool-go-VTC/net"
	"github.com/CADMonkey21/p2pool-go-VTC/work"
)

// chargedFeePercent is the operator fee this node actually takes. Payouts are
// derived deterministically from the share chain (CalculatePPLNSOutputsAtTip
// in work/coinbase.go) and ignore config.Active.Fee, so the fee is zero.
const chargedFeePercent = 0.0

// nodeReady is the readiness rule /api/status reports as "ready": the node has
// a current template and either peers, shares, or solo mode.
func nodeReady(synced, hasTemplate, soloMode bool, peerCount, sharesTotal int) bool {
	return synced && hasTemplate && (soloMode || peerCount > 0 || sharesTotal > 0)
}

// payoutsVTC turns coinbase outputs into the address-to-VTC map legacy p2pool
// serves at /current_payouts. With an empty share chain the whole reward sits
// on address "", which is not a payout.
func payoutsVTC(outputs []work.PayoutOutput) map[string]float64 {
	payouts := make(map[string]float64, len(outputs))
	for _, out := range outputs {
		if out.Address == "" || out.Amount <= 0 {
			continue
		}
		payouts[out.Address] = float64(out.Amount) / 1e8
	}
	return payouts
}

type workerRate struct {
	worker string
	rate   float64
}

// sumWorkerRates adds up hashrate per worker name (the miner's payout
// address), skipping connections that haven't named one. Legacy p2pool lists
// one miner per address in miner_hash_rates.
func sumWorkerRates(clients []workerRate) map[string]float64 {
	rates := map[string]float64{}
	for _, c := range clients {
		worker := strings.TrimSpace(c.worker)
		if worker == "" {
			continue
		}
		rates[worker] += c.rate
	}
	return rates
}

func (d *Dashboard) connectedPeers() int {
	if d.p2pNode != nil && d.p2pNode.Host != nil {
		return len(d.p2pNode.Host.Network().Peers())
	}
	return 0
}

func (d *Dashboard) isReady() bool {
	d.workManager.TemplateMutex.Lock()
	hasTemplate := len(d.workManager.Templates) > 0
	d.workManager.TemplateMutex.Unlock()
	return nodeReady(d.workManager.IsSynced(), hasTemplate, config.Active.SoloMode,
		d.connectedPeers(), d.workManager.ShareChain.GetStats().SharesTotal)
}

// ServeLocalStats serves the subset of legacy p2pool's /local_stats that One
// Click Miner reads when it picks a node.
func (d *Dashboard) ServeLocalStats(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")

	var clients []workerRate
	for _, c := range d.stratum.GetClients() {
		c.Mutex.Lock()
		worker := c.WorkerName
		c.Mutex.Unlock()
		clients = append(clients, workerRate{worker, d.stratum.GetHashrateForClient(c.ID)})
	}
	rates := sumWorkerRates(clients)

	_ = json.NewEncoder(w).Encode(map[string]interface{}{
		// Legacy p2pool nodes report the same protocol_version, so say which
		// network this is: OCM keeps p2pool-go nodes out of the node list
		// that releases without its payout check read.
		"network":             "p2pool-go",
		"fee":                 chargedFeePercent,
		"donation_proportion": 0.0,
		"miner_hash_rates":    rates,
		// Only report synced once the payout window is loaded: a node still
		// downloading shares would list the wrong payouts.
		"synced":           d.isReady() && d.workManager.ShareChain.PayoutWindowLoaded(),
		"version":          config.Version,
		"protocol_version": p2pnet.ActiveNetwork.ProtocolVersion,
		"uptime":           time.Since(d.startTime).Seconds(),
	})
}

// ServeCurrentPayouts serves what each address would be paid if a block were
// found now, in VTC, like legacy p2pool's /current_payouts.
func (d *Dashboard) ServeCurrentPayouts(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	rewardSats := int64(math.Round(d.workManager.GetCurrentBlockReward() * 1e8))
	outputs := work.CalculatePPLNSOutputs(rewardSats, "", d.workManager.ShareChain)
	_ = json.NewEncoder(w).Encode(payoutsVTC(outputs))
}
