package work

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	p2pnet "github.com/CADMonkey21/p2pool-go-VTC/net"
	"github.com/btcsuite/btcd/blockchain"
	"math/big"
	"os"
	"sort"
	"strconv"
	"sync"
	"time"

	"github.com/CADMonkey21/p2pool-go-VTC/config"
	"github.com/CADMonkey21/p2pool-go-VTC/logging"
	"github.com/CADMonkey21/p2pool-go-VTC/rpc"
	"github.com/CADMonkey21/p2pool-go-VTC/util"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/wire"
)

type BlockState int

const (
	StatePending BlockState = iota
	StateMature
	StatePaid
	StateOrphan
)

const blocksFile = "blocks.json"

var submitBlockBackoff = []time.Duration{time.Second, 2 * time.Second, 4 * time.Second}

type PayoutBlock struct {
	BlockHash          *chainhash.Hash
	BlockFindShareHash *chainhash.Hash
	BlockHeight        int32
	FoundTime          time.Time
	State              BlockState
	Confirmed          bool
}

type persistedBlock struct {
	BlockHash   string     `json:"block_hash"`
	ShareHash   string     `json:"share_hash"`
	BlockHeight int32      `json:"block_height"`
	FoundTime   time.Time  `json:"found_time"`
	State       BlockState `json:"state"`
	Confirmed   bool       `json:"confirmed,omitempty"`
}

type peerTmplVote struct {
	peerID string
	pinned bool
	prev   string
	txHash string
	bits   string
	height int64
	txs    []BlockTemplateTx
	ts     time.Time
}
type WorkManager struct {
	rpcClient                   *rpc.Client
	ShareChain                  *ShareChain
	Templates                   map[string]*BlockTemplate
	PendingBlocks               []*PayoutBlock
	TemplateMutex               sync.RWMutex
	PendingMutex                sync.Mutex
	NewBlockChan                chan *BlockTemplate
	ForceNewTemplate            chan bool
	OnTemplateBroadcast         func([]byte)
	RelayBlockHexFunc           func(string) int
	CheckBlockConfirmationsFunc func(string) int
	lastBroadcast               time.Time
	peerTmpl                    map[string]peerTmplVote
	peerScores                  map[string]int
	seenBlocks                  map[string]time.Time
	lastRPCOk                   bool
	lastAgreedTime              time.Time
	lastBlockUpdate             time.Time
	lastBlockUpdateMux          sync.RWMutex
	verifiedBlocks              map[string]bool
	cachedPrevHdrHex            string
	cachedPrevHash              string
	cachedAncestorsHex          []string
}

func NewWorkManager(rpcClient *rpc.Client, sc *ShareChain) *WorkManager {
	wm := &WorkManager{
		rpcClient:        rpcClient,
		ShareChain:       sc,
		Templates:        make(map[string]*BlockTemplate),
		PendingBlocks:    make([]*PayoutBlock, 0),
		NewBlockChan:     make(chan *BlockTemplate, 10),
		ForceNewTemplate: make(chan bool, 1),
		peerTmpl:         make(map[string]peerTmplVote),
		peerScores:       make(map[string]int),
		seenBlocks:       make(map[string]time.Time),
		verifiedBlocks:   make(map[string]bool),
	}
	wm.LoadBlocks()
	return wm
}

// LoadBlocks restores found block history from blocks.json on startup.
func (wm *WorkManager) LoadBlocks() {
	wm.PendingMutex.Lock()
	defer wm.PendingMutex.Unlock()

	data, err := os.ReadFile(blocksFile)
	if err != nil {
		if !os.IsNotExist(err) {
			logging.Warnf("Could not read %s: %v", blocksFile, err)
		}
		return
	}

	var diskBlocks []persistedBlock
	if err := json.Unmarshal(data, &diskBlocks); err != nil {
		logging.Warnf("Failed to unmarshal %s: %v", blocksFile, err)
		return
	}

	loaded := make([]*PayoutBlock, 0, len(diskBlocks))
	for _, db := range diskBlocks {
		bh, _ := chainhash.NewHashFromStr(db.BlockHash)
		sh, _ := chainhash.NewHashFromStr(db.ShareHash)
		if bh == nil {
			bh = &chainhash.Hash{}
		}
		if sh == nil {
			sh = &chainhash.Hash{}
		}
		dup := false
		for _, existing := range loaded {
			if (existing.BlockHeight > 0 && existing.BlockHeight == db.BlockHeight) ||
				(bh != nil && !bh.IsEqual(&chainhash.Hash{}) && existing.BlockHash != nil && existing.BlockHash.IsEqual(bh)) {
				dup = true
				break
			}
		}
		if dup {
			continue
		}
		loaded = append(loaded, &PayoutBlock{
			BlockHash:          bh,
			BlockFindShareHash: sh,
			BlockHeight:        db.BlockHeight,
			FoundTime:          db.FoundTime,
			State:              db.State,
			Confirmed:          db.Confirmed,
		})
	}
	wm.PendingBlocks = loaded
	if len(loaded) < len(diskBlocks) {
		wm.saveBlocksLocked()
	}
	logging.Infof("Loaded %d found block(s) from %s", len(wm.PendingBlocks), blocksFile)
}

// SaveBlocks writes the current found blocks list to blocks.json.
func (wm *WorkManager) SaveBlocks() {
	wm.PendingMutex.Lock()
	defer wm.PendingMutex.Unlock()
	wm.saveBlocksLocked()
}

func (wm *WorkManager) saveBlocksLocked() {
	diskBlocks := make([]persistedBlock, 0, len(wm.PendingBlocks))
	for _, pb := range wm.PendingBlocks {
		bhStr := ""
		if pb.BlockHash != nil {
			bhStr = pb.BlockHash.String()
		}
		shStr := ""
		if pb.BlockFindShareHash != nil {
			shStr = pb.BlockFindShareHash.String()
		}
		diskBlocks = append(diskBlocks, persistedBlock{
			BlockHash:   bhStr,
			ShareHash:   shStr,
			BlockHeight: pb.BlockHeight,
			FoundTime:   pb.FoundTime,
			State:       pb.State,
		})
	}

	data, err := json.MarshalIndent(diskBlocks, "", "  ")
	if err != nil {
		logging.Errorf("Failed to marshal found blocks: %v", err)
		return
	}
	if err := os.WriteFile(blocksFile+".tmp", data, 0644); err != nil {
		logging.Errorf("Failed to write %s.tmp: %v", blocksFile, err)
	} else if err := os.Rename(blocksFile+".tmp", blocksFile); err != nil {
		logging.Errorf("Failed to write %s: %v", blocksFile, err)
	}
}

func (wm *WorkManager) IsSynced() bool {
	wm.lastBlockUpdateMux.RLock()
	defer wm.lastBlockUpdateMux.RUnlock()
	return time.Since(wm.lastBlockUpdate) < 5*time.Minute
}

func (wm *WorkManager) WatchFoundBlocks() {
	for share := range wm.ShareChain.FoundBlockChan {
		wm.PendingMutex.Lock()
		isKnown := false
		for _, pb := range wm.PendingBlocks {
			if pb.BlockFindShareHash != nil && share.Hash != nil && pb.BlockFindShareHash.IsEqual(share.Hash) {
				isKnown = true
				break
			}
			if pb.BlockHeight == share.ShareInfo.AbsHeight {
				isKnown = true
				break
			}
		}

		if !isKnown {
			header, err := share.FullBlockHeader()
			if err != nil {
				logging.Warnf("Could not get header from block-finding share %s", share.Hash)
				wm.PendingMutex.Unlock()
				continue
			}
			blockHash := header.BlockHash()
			for _, pb := range wm.PendingBlocks {
				if pb.BlockHash != nil && pb.BlockHash.IsEqual(&blockHash) {
					isKnown = true
					break
				}
			}
			if isKnown {
				wm.PendingMutex.Unlock()
				continue
			}

			logging.Infof("Adding block found by peer to pending list. Share: %s, Block: %s", share.Hash, blockHash)
			wm.PendingBlocks = append(wm.PendingBlocks, &PayoutBlock{
				BlockHash:          &blockHash,
				BlockFindShareHash: share.Hash,
				BlockHeight:        share.ShareInfo.AbsHeight,
				FoundTime:          time.Unix(int64(share.ShareInfo.Timestamp), 0),
				State:              StatePending,
			})
			wm.saveBlocksLocked()
		}
		wm.PendingMutex.Unlock()
	}
}

func (wm *WorkManager) GetLatestTemplate() *BlockTemplate {
	wm.TemplateMutex.RLock()
	defer wm.TemplateMutex.RUnlock()

	var latestTemplate *BlockTemplate
	for _, t := range wm.Templates {
		if latestTemplate == nil || t.Height > latestTemplate.Height {
			latestTemplate = t
		}
	}
	return latestTemplate
}

func txSetHash(txs []BlockTemplateTx) string {
	h := chainhash.DoubleHashH([]byte(fmt.Sprintf("%d", len(txs))))
	var buf bytes.Buffer
	for _, tx := range txs {
		buf.WriteString(tx.TxID)
		buf.WriteString(tx.Hash)
	}
	return chainhash.DoubleHashH(append(h[:], buf.Bytes()...)).String()
}
func (wm *WorkManager) IsRPCHealthy() bool {
	wm.TemplateMutex.RLock()
	defer wm.TemplateMutex.RUnlock()
	return wm.lastRPCOk
}
func (wm *WorkManager) fetchBlockTemplate() {
	if config.Active.LightMode {
		return
	}
	rawTemplate, err := wm.rpcClient.GetBlockTemplate()
	if err != nil {
		wm.TemplateMutex.Lock()
		wm.lastRPCOk = false
		wm.TemplateMutex.Unlock()
		logging.Errorf("Error getting block template: %v", err)
		return
	}
	var tmpl BlockTemplate
	if err = json.Unmarshal(rawTemplate, &tmpl); err != nil {
		logging.Errorf("Error decoding block template: %v", err)
		return
	}
	tmpl.FullNode = true
	wm.TemplateMutex.RLock()
	cachedMatch := wm.cachedPrevHash == tmpl.PreviousBlockHash && wm.cachedPrevHdrHex != ""
	cHdr := wm.cachedPrevHdrHex
	cAnc := wm.cachedAncestorsHex
	wm.TemplateMutex.RUnlock()
	if !cachedMatch && wm.rpcClient != nil && tmpl.PreviousBlockHash != "" {
		if rawHex, err := wm.rpcClient.GetRawBlockHeaderHex(tmpl.PreviousBlockHash); err == nil && len(rawHex) == 160 {
			cHdr = rawHex
			cAnc = nil
			curHex := rawHex
			for step := 0; step < 4; step++ {
				rawBytes, err := hex.DecodeString(curHex)
				if err != nil || len(rawBytes) != 80 {
					break
				}
				var hdr wire.BlockHeader
				if err := hdr.Deserialize(bytes.NewReader(rawBytes)); err != nil {
					break
				}
				prevStr := hdr.PrevBlock.String()
				if wm.ShareChain.KnowsBlockHash(prevStr) {
					break
				}
				ancHex, err := wm.rpcClient.GetRawBlockHeaderHex(prevStr)
				if err != nil || len(ancHex) != 160 {
					break
				}
				cAnc = append(cAnc, ancHex)
				curHex = ancHex
			}
			wm.TemplateMutex.Lock()
			wm.cachedPrevHash = tmpl.PreviousBlockHash
			wm.cachedPrevHdrHex = cHdr
			wm.cachedAncestorsHex = cAnc
			wm.TemplateMutex.Unlock()
		}
	}
	tmpl.PrevBlockHeaderHex = cHdr
	tmpl.AncestorHeadersHex = cAnc
	wm.ShareChain.SetCurrentBlockTarget(tmpl.PreviousBlockHash, tmpl.Bits)
	wm.lastBlockUpdateMux.Lock()
	wm.lastBlockUpdate = time.Now()
	wm.lastBlockUpdateMux.Unlock()
	wm.TemplateMutex.Lock()
	wm.lastRPCOk = true
	existing, exists := wm.Templates[tmpl.PreviousBlockHash]
	txChanged := exists && existing != nil && txSetHash(tmpl.Transactions) != txSetHash(existing.Transactions)
	if !exists || txChanged {
		if !exists {
			logging.Infof("New block template received for height %d", tmpl.Height)
			wm.Templates = make(map[string]*BlockTemplate)
		}
		wm.Templates[tmpl.PreviousBlockHash] = &tmpl
		select {
		case wm.NewBlockChan <- &tmpl:
		default:
		}
	}
	if (!exists || txChanged || time.Since(wm.lastBroadcast) >= 30*time.Second) && wm.OnTemplateBroadcast != nil {
		wm.lastBroadcast = time.Now()
		if b, err := json.Marshal(&tmpl); err == nil {
			go wm.OnTemplateBroadcast(b)
		}
	}
	wm.TemplateMutex.Unlock()
}
func (wm *WorkManager) WatchBlockTemplate() {
	ticker := time.NewTicker(1 * time.Second)
	defer ticker.Stop()

	wm.fetchBlockTemplate()

	for {
		select {
		case <-ticker.C:
			wm.fetchBlockTemplate()
		case <-wm.ForceNewTemplate:
			logging.Debugf("Forcing immediate template refresh.")
			time.Sleep(250 * time.Millisecond)
			wm.fetchBlockTemplate()
		}
	}
}

func (wm *WorkManager) WatchMaturedBlocks() {
	if config.Active.LightMode {
		return
	}
	ticker := time.NewTicker(1 * time.Minute)
	defer ticker.Stop()

	var requiredConfirmations int64 = 100

	for {
		<-ticker.C
		var keptBlocks []*PayoutBlock
		changed := false

		wm.PendingMutex.Lock()
		for _, pb := range wm.PendingBlocks {
			keep := true
			switch pb.State {
			case StatePaid, StateOrphan:
				// Keep found blocks for 7 days in history so recent_blocks_table stays populated
				if time.Since(pb.FoundTime) > 7*24*time.Hour {
					keep = false
					changed = true
				}
			case StatePending:
				if pb.BlockHash == nil || pb.BlockHash.IsEqual(&chainhash.Hash{}) {
					pb.State = StatePaid
					changed = true
					break
				}
				blockInfo, err := wm.rpcClient.GetBlockHeader(pb.BlockHash)
				if err != nil {
					if rpcErr, ok := err.(*rpc.RPCError); ok && rpcErr.Code == -5 {
						logging.Warnf("Block %s appears orphaned", pb.BlockHash.String())
						pb.State = StateOrphan
						if time.Since(pb.FoundTime) > 7*24*time.Hour {
							keep = false
						}
						changed = true
					}
				} else if blockInfo.Confirmations < 0 {
					logging.Warnf("Block %s was orphaned (confirmations: %d)", pb.BlockHash.String(), blockInfo.Confirmations)
					pb.State = StateOrphan
					if time.Since(pb.FoundTime) > 7*24*time.Hour {
						keep = false
					}
					changed = true
				} else if int64(blockInfo.Confirmations) >= requiredConfirmations {
					logging.Successf("Block %s is now MATURE (%d confirmations)! Direct coinbase PPLNS outputs are now spendable.", pb.BlockHash.String(), blockInfo.Confirmations)
					pb.State = StatePaid
					changed = true
				}
			}

			if keep {
				keptBlocks = append(keptBlocks, pb)
			}
		}

		wm.PendingBlocks = keptBlocks
		if changed {
			wm.saveBlocksLocked()
		}
		wm.PendingMutex.Unlock()
	}
}

// buildMsgBlockFromShare constructs the full wire.MsgBlock from a Share and BlockTemplate.
func (wm *WorkManager) buildMsgBlockFromShare(share *Share, template *BlockTemplate) (*wire.MsgBlock, error) {
	var coinbaseTx wire.MsgTx
	if err := coinbaseTx.Deserialize(bytes.NewReader(share.ShareInfo.ShareData.CoinBase)); err != nil {
		return nil, fmt.Errorf("failed to deserialize coinbase tx: %v", err)
	}

	coinbaseTxHash := coinbaseTx.TxHash()
	merkleRoot := util.ComputeMerkleRootFromLink(&coinbaseTxHash, share.MerkleLink.Branch, share.MerkleLink.Index)

	nBits64, err := strconv.ParseUint(template.Bits, 16, 32)
	if err != nil {
		return nil, fmt.Errorf("could not parse network bits from template: %v", err)
	}

	header := &wire.BlockHeader{
		Version:    share.MinHeader.Version,
		PrevBlock:  *share.MinHeader.PreviousBlock,
		MerkleRoot: *merkleRoot,
		Timestamp:  time.Unix(int64(share.MinHeader.Timestamp), 0),
		Bits:       uint32(nBits64),
		Nonce:      share.MinHeader.Nonce,
	}

	block := wire.NewMsgBlock(header)
	block.AddTransaction(&coinbaseTx)

	for _, txTmpl := range template.Transactions {
		txBytes, _ := hex.DecodeString(txTmpl.Data)
		var msgTx wire.MsgTx
		if err := msgTx.Deserialize(bytes.NewReader(txBytes)); err != nil {
			return nil, fmt.Errorf("failed to deserialize template tx: %v", err)
		}
		block.AddTransaction(&msgTx)
	}

	return block, nil
}

// VerifyCandidateBlock asks vertcoind (via getblocktemplate mode="proposal") to verify that the
// assembled block structure, coinbase PPLNS outputs, SegWit commitment, and Merkle root pass 100% of consensus rules.
func (wm *WorkManager) VerifyCandidateBlock(share *Share, template *BlockTemplate) {
	if config.Active.LightMode {
		return
	}
	block, err := wm.buildMsgBlockFromShare(share, template)
	if err != nil {
		logging.Errorf("Consensus Check: Failed to build candidate block: %v", err)
		return
	}

	reason, err := wm.rpcClient.ProposeBlock(block)
	if err != nil || reason != "accepted" {
		logging.Errorf("CONSENSUS CHECK FAILED for height %d! vertcoind reason: '%s', err: %v", template.Height, reason, err)
		return
	}

	logging.Successf("CONSENSUS VERIFIED: vertcoind validated full candidate block for height %d (Coinbase, PPLNS Outputs, SegWit Commitment & Merkle Root 100%% valid!)", template.Height)
}

func (wm *WorkManager) SubmitBlock(share *Share, template *BlockTemplate) error {
	block, err := wm.buildMsgBlockFromShare(share, template)
	if err != nil {
		logging.Errorf("SubmitBlock: %v", err)
		return err
	}

	blockHash := block.BlockHash()
	txs := make([]*btcutil.Tx, len(block.Transactions))
	for i, tx := range block.Transactions {
		txs[i] = btcutil.NewTx(tx)
	}
	if root := blockchain.CalcMerkleRoot(txs, false); root != block.Header.MerkleRoot {
		logging.Errorf("SubmitBlock: MERKLE ROOT MISMATCH for block %s (Height %d), refusing to submit: header %s, computed %s from %d txs (coinbase %s, link index %d, %d branch hashes, share %s)",
			blockHash.String(), template.Height, block.Header.MerkleRoot.String(), root.String(), len(txs), txs[0].Hash().String(), share.MerkleLink.Index, len(share.MerkleLink.Branch), share.Hash)
		return fmt.Errorf("merkle root mismatch: header %s, computed %s", block.Header.MerkleRoot.String(), root.String())
	}
	logging.Infof("Submitting solved block %s (Height %d) directly to vertcoind...", blockHash.String(), template.Height)

	if wm.RelayBlockHexFunc != nil {
		var buf bytes.Buffer
		relayed := 0
		if block.Serialize(&buf) == nil {
			relayed = wm.RelayBlockHexFunc(hex.EncodeToString(buf.Bytes()))
		}
		if config.Active.LightMode {
			logging.Infof("Light Mode: Solved block %s (Height %d) relayed to %d full-node peer(s), awaiting network confirmation.", blockHash.String(), template.Height, relayed)
		}
	}
	if !config.Active.LightMode {
		if err := wm.submitBlockWithRetry(block); err != nil {
			logging.Errorf("SubmitBlock RPC rejected or failed: %v", err)
			return err
		}
		logging.Successf("SUCCESS! Block %s (Height %d) ACCEPTED by the Vertcoin network!", blockHash.String(), template.Height)
	}

	wm.PendingMutex.Lock()
	alreadyRecorded := false
	for _, pb := range wm.PendingBlocks {
		if (pb.BlockHash != nil && pb.BlockHash.IsEqual(&blockHash)) ||
			(pb.BlockFindShareHash != nil && share.Hash != nil && pb.BlockFindShareHash.IsEqual(share.Hash)) ||
			pb.BlockHeight == int32(template.Height) {
			alreadyRecorded = true
			break
		}
	}
	if !alreadyRecorded {
		wm.PendingBlocks = append(wm.PendingBlocks, &PayoutBlock{
			BlockHash:          &blockHash,
			BlockFindShareHash: share.Hash,
			BlockHeight:        int32(template.Height),
			FoundTime:          time.Now(),
			State:              StatePending,
		})
		wm.saveBlocksLocked()
	}
	wm.PendingMutex.Unlock()

	wm.TemplateMutex.Lock()
	delete(wm.Templates, template.PreviousBlockHash)
	wm.TemplateMutex.Unlock()

	select {
	case wm.ForceNewTemplate <- true:
	default:
	}
	return nil
}

// submitBlockWithRetry retries transient submitblock failures with backoff. A "duplicate"
// rejection means vertcoind already holds the block, e.g. from an earlier attempt or a peer relay.
func (wm *WorkManager) submitBlockWithRetry(block *wire.MsgBlock) error {
	for i := 0; ; i++ {
		err := wm.rpcClient.SubmitBlock(block)
		var rej *rpc.BlockRejectedError
		if errors.As(err, &rej) && rej.Reason == "duplicate" {
			logging.Infof("SubmitBlock: vertcoind already has block %s (attempt %d)", block.BlockHash().String(), i+1)
			return nil
		}
		if !rpc.IsTransient(err) || i >= len(submitBlockBackoff) {
			return err
		}
		logging.Warnf("SubmitBlock attempt %d failed: %v; retrying in %v", i+1, err, submitBlockBackoff[i])
		time.Sleep(submitBlockBackoff[i])
	}
}

func (wm *WorkManager) GetRecentBlocks(count int) ([]PayoutBlock, error) {
	wm.PendingMutex.Lock()
	defer wm.PendingMutex.Unlock()

	sort.Slice(wm.PendingBlocks, func(i, j int) bool {
		return wm.PendingBlocks[i].BlockHeight > wm.PendingBlocks[j].BlockHeight
	})

	if count > len(wm.PendingBlocks) {
		count = len(wm.PendingBlocks)
	}
	result := make([]PayoutBlock, count)
	for i := 0; i < count; i++ {
		result[i] = *wm.PendingBlocks[i]
	}
	return result, nil
}

func (wm *WorkManager) GetLastBlockFoundTime() time.Time {
	wm.PendingMutex.Lock()
	defer wm.PendingMutex.Unlock()
	var lastTime time.Time
	for _, b := range wm.PendingBlocks {
		if b.State != StateOrphan && b.FoundTime.After(lastTime) {
			lastTime = b.FoundTime
		}
	}
	return lastTime
}

func (wm *WorkManager) GetBlocksFoundInLast(window time.Duration) int {
	cutoff := time.Now().Add(-window)
	wm.PendingMutex.Lock()
	defer wm.PendingMutex.Unlock()
	n := 0
	for _, pb := range wm.PendingBlocks {
		if pb.FoundTime.After(cutoff) && pb.State != StateOrphan {
			n++
		}
	}
	return n
}

func (wm *WorkManager) GetCurrentBlockReward() float64 {
	latestTemplate := wm.GetLatestTemplate()
	if latestTemplate == nil {
		return 6.25
	}
	return float64(latestTemplate.CoinbaseValue) / 1e8
}

func (wm *WorkManager) GetPersistedBlocksJSON() []byte {
	wm.PendingMutex.Lock()
	defer wm.PendingMutex.Unlock()

	diskBlocks := make([]persistedBlock, 0, len(wm.PendingBlocks))
	for _, pb := range wm.PendingBlocks {
		bhStr := ""
		if pb.BlockHash != nil {
			bhStr = pb.BlockHash.String()
		}
		shStr := ""
		if pb.BlockFindShareHash != nil {
			shStr = pb.BlockFindShareHash.String()
		}
		diskBlocks = append(diskBlocks, persistedBlock{
			BlockHash:   bhStr,
			ShareHash:   shStr,
			BlockHeight: pb.BlockHeight,
			FoundTime:   pb.FoundTime,
			State:       pb.State,
		})
	}
	b, _ := json.Marshal(diskBlocks)
	return b
}

func (wm *WorkManager) MergeRemoteBlocksJSON(data []byte) int {
	if len(data) == 0 {
		return 0
	}
	var remoteBlocks []persistedBlock
	if err := json.Unmarshal(data, &remoteBlocks); err != nil {
		return 0
	}

	wm.PendingMutex.Lock()
	defer wm.PendingMutex.Unlock()

	added := 0
	for _, rb := range remoteBlocks {
		// Ignore blocks older than the 7-day retention window and remote orphans so
		// WatchMaturedBlocks and peer sync do not repeatedly prune and re-hydrate them.
		if rb.State == StateOrphan || (!rb.FoundTime.IsZero() && time.Since(rb.FoundTime) > 7*24*time.Hour) {
			continue
		}
		exists := false
		for _, pb := range wm.PendingBlocks {
			if (rb.BlockHash != "" && pb.BlockHash != nil && pb.BlockHash.String() == rb.BlockHash) ||
				(pb.State != StateOrphan && pb.BlockHeight == rb.BlockHeight) {
				exists = true
				break
			}
		}
		if !exists {
			bh, _ := chainhash.NewHashFromStr(rb.BlockHash)
			sh, _ := chainhash.NewHashFromStr(rb.ShareHash)
			if bh == nil {
				bh = &chainhash.Hash{}
			}
			if sh == nil {
				sh = &chainhash.Hash{}
			}
			wm.PendingBlocks = append(wm.PendingBlocks, &PayoutBlock{
				BlockHash:          bh,
				BlockFindShareHash: sh,
				BlockHeight:        rb.BlockHeight,
				FoundTime:          rb.FoundTime,
				State:              rb.State,
			})
			added++
		}
	}
	if added > 0 {
		wm.saveBlocksLocked()
	}
	return added
}

func (wm *WorkManager) GetRawBlockHeaderHex(blockHash string) string {
	if config.Active.LightMode || wm.rpcClient == nil || len(blockHash) != 64 {
		return ""
	}
	hdrHex, err := wm.rpcClient.GetRawBlockHeaderHex(blockHash)
	if err != nil || len(hdrHex) != 160 {
		return ""
	}
	return hdrHex
}

func (wm *WorkManager) verifyHeader80(rawHex string, expectedHash string, refDiff float64) (*wire.BlockHeader, bool) {
	if len(rawHex) != 160 {
		return nil, false
	}
	rawBytes, err := hex.DecodeString(rawHex)
	if err != nil || len(rawBytes) != 80 {
		return nil, false
	}
	var hdr wire.BlockHeader
	if err := hdr.Deserialize(bytes.NewReader(rawBytes)); err != nil {
		return nil, false
	}
	if expectedHash != "" && hdr.BlockHash().String() != expectedHash {
		return nil, false
	}
	if hdr.Bits == 0 {
		return nil, false
	}
	hdrDiff := TargetToDiff(blockchain.CompactToBig(hdr.Bits))
	if hdrDiff <= 0 || refDiff <= 0 {
		return nil, false
	}
	if hdrDiff < refDiff*0.5 || hdrDiff > refDiff*2.0 {
		return nil, false
	}
	if p2pnet.ActiveNetwork.Verthash != nil {
		powLE, err := p2pnet.ActiveNetwork.Verthash.Hash(rawBytes)
		if err != nil || len(powLE) != 32 {
			return nil, false
		}
		powInt := new(big.Int).SetBytes(ReverseBytes(powLE))
		if powInt.Cmp(blockchain.CompactToBig(hdr.Bits)) > 0 {
			return nil, false
		}
	}
	return &hdr, true
}

func (wm *WorkManager) verifyTemplatePrevHeader(t *BlockTemplate) bool {
	bInt, err := strconv.ParseUint(t.Bits, 16, 32)
	if err != nil || bInt == 0 {
		return false
	}
	tmplDiff := TargetToDiff(blockchain.CompactToBig(uint32(bInt)))
	if tmplDiff <= 0 {
		return false
	}
	refBits := wm.ShareChain.GetRecentNetworkBits()
	if refBits == 0 {
		// Wait until ShareChain has verified shares before accepting templates
		return false
	}
	refDiff := TargetToDiff(blockchain.CompactToBig(refBits))
	if refDiff <= 0 || tmplDiff < refDiff*0.5 || tmplDiff > refDiff*2.0 {
		logging.Warnf("Light Mode: Rejected template with out-of-range bits %s (diff %.2f vs ref %.2f)", t.Bits, tmplDiff, refDiff)
		return false
	}
	wm.TemplateMutex.RLock()
	alreadyVer := wm.verifiedBlocks[t.PreviousBlockHash]
	wm.TemplateMutex.RUnlock()
	if alreadyVer {
		return true
	}
	if t.PrevBlockHeaderHex == "" {
		logging.Warnf("Light Mode: Rejected template for height %d: missing prev_header_hex for unverified block %s", t.Height, t.PreviousBlockHash[:12])
		return false
	}
	hdr, ok := wm.verifyHeader80(t.PrevBlockHeaderHex, t.PreviousBlockHash, refDiff)
	if !ok {
		logging.Warnf("Light Mode: Rejected template: PreviousBlock %s failed 80-byte header Verthash PoW check", t.PreviousBlockHash[:12])
		return false
	}
	linked := wm.ShareChain.KnowsBlockHash(t.PreviousBlockHash) || wm.ShareChain.KnowsBlockHash(hdr.PrevBlock.String())
	curPrev := hdr.PrevBlock.String()
	for _, ancHex := range t.AncestorHeadersHex {
		if linked {
			break
		}
		ancHdr, ancOk := wm.verifyHeader80(ancHex, curPrev, refDiff)
		if !ancOk {
			return false
		}
		if wm.ShareChain.KnowsBlockHash(curPrev) || wm.ShareChain.KnowsBlockHash(ancHdr.PrevBlock.String()) {
			linked = true
			break
		}
		curPrev = ancHdr.PrevBlock.String()
	}
	if !linked {
		logging.Warnf("Light Mode: Rejected template: PreviousBlock %s does not link to verified ShareChain", t.PreviousBlockHash[:12])
		return false
	}
	wm.TemplateMutex.Lock()
	wm.verifiedBlocks[t.PreviousBlockHash] = true
	wm.TemplateMutex.Unlock()
	return true
}

func intersectTemplateTxs(a, b []BlockTemplateTx) ([]BlockTemplateTx, int64) {
	if len(a) == 0 || len(b) == 0 {
		return nil, 0
	}
	inB := make(map[string]bool, len(b))
	for _, tx := range b {
		k := tx.TxID
		if k == "" {
			k = tx.Hash
		}
		if k != "" {
			inB[k] = true
		}
	}
	var out []BlockTemplateTx
	var fees int64
	for _, tx := range a {
		k := tx.TxID
		if k == "" {
			k = tx.Hash
		}
		if k == "" || !inB[k] || len(tx.Depends) > 0 {
			continue
		}
		out = append(out, tx)
		fees += int64(tx.Fee)
	}
	return out, fees
}

func (wm *WorkManager) GetBlockConfirmations(blockHash string) int {
	if config.Active.LightMode || wm.rpcClient == nil || blockHash == "" {
		return 0
	}
	h, err := chainhash.NewHashFromStr(blockHash)
	if err != nil {
		return 0
	}
	hdr, err := wm.rpcClient.GetBlockHeader(h)
	if err != nil || hdr == nil {
		return 0
	}
	return hdr.Confirmations
}

func (wm *WorkManager) GetLatestTemplateJSON() []byte {
	if config.Active.LightMode {
		return nil
	}
	t := wm.GetLatestTemplate()
	if t == nil {
		return nil
	}
	cp := *t
	cp.FullNode = true
	b, _ := json.Marshal(&cp)
	return b
}

func (wm *WorkManager) ApplyRemoteTemplateJSON(peerID string, voterKey string, raw []byte) bool {
	if !config.Active.LightMode {
		return false
	}
	var t BlockTemplate
	if json.Unmarshal(raw, &t) != nil || !t.FullNode || t.Height <= 0 || t.PreviousBlockHash == "" || t.Bits == "" {
		return false
	}
	if voterKey == "" {
		voterKey = peerID
	}
	sub := int64(5000000000) >> (uint(t.Height) / 840000)
	var fees int64
	for _, tx := range t.Transactions {
		if tx.Fee < 0 || (tx.Data == "" && tx.TxID == "" && tx.Hash == "") {
			return false
		}
		fees += int64(tx.Fee)
	}
	if fees > sub {
		fees = sub
	}
	if !wm.verifyTemplatePrevHeader(&t) {
		return false
	}
	wm.TemplateMutex.Lock()
	if wm.peerScores[peerID] < -2 {
		wm.TemplateMutex.Unlock()
		return false
	}
	if t.CoinbaseValue <= 0 || t.CoinbaseValue > sub+fees {
		wm.peerScores[peerID]--
		wm.TemplateMutex.Unlock()
		return false
	}
	th := txSetHash(t.Transactions)
	isPinned := config.IsTrustedPeer(peerID)
	if voterKey != "" {
		wm.peerTmpl[voterKey] = peerTmplVote{
			peerID: peerID,
			pinned: isPinned,
			prev:   t.PreviousBlockHash,
			txHash: th,
			bits:   t.Bits,
			height: t.Height,
			txs:    t.Transactions,
			ts:     time.Now(),
		}
	}
	var curH int64
	var curPrev, curTH string
	for k, v := range wm.Templates {
		if v != nil && v.Height >= curH {
			curH, curPrev, curTH = v.Height, k, txSetHash(v.Transactions)
		}
	}
	if curH > 0 && time.Since(wm.lastAgreedTime) > 3*time.Minute {
		curH, curPrev, curTH = 0, "", ""
	}
	if curH > 0 && (t.Height < curH || t.Height > curH+100) {
		wm.TemplateMutex.Unlock()
		return false
	}
	agrExact := 0
	agrHeader := 0
	hasTrustedExact := false
	var pinnedVote *peerTmplVote
	var otherVote *peerTmplVote
	for _, v := range wm.peerTmpl {
		if time.Since(v.ts) < 2*time.Minute && v.prev == t.PreviousBlockHash && v.bits == t.Bits {
			agrHeader++
			if v.pinned {
				if pinnedVote == nil {
					vCopy := v
					pinnedVote = &vCopy
				} else if otherVote == nil && v.peerID != pinnedVote.peerID {
					vCopy := v
					otherVote = &vCopy
				}
			} else if otherVote == nil {
				vCopy := v
				otherVote = &vCopy
			}
			if v.txHash == th {
				agrExact++
				if v.pinned {
					hasTrustedExact = true
				}
			}
		}
	}
	if agrExact >= 2 && hasTrustedExact {
		// Full consensus with a pinned/trusted node on exact transaction set
	} else if agrHeader >= 2 && pinnedVote != nil && otherVote != nil {
		commonTxs, commonFees := intersectTemplateTxs(pinnedVote.txs, otherVote.txs)
		t.Transactions = commonTxs
		t.CoinbaseValue = sub + commonFees
		th = txSetHash(t.Transactions)
	} else if (agrHeader >= 2) || (agrHeader == 1 && wm.verifiedBlocks[t.PreviousBlockHash] && (isPinned || len(wm.peerTmpl) == 1)) {
		t.Transactions = nil
		t.CoinbaseValue = sub
		th = txSetHash(nil)
	} else {
		wm.TemplateMutex.Unlock()
		return false
	}
	wm.lastAgreedTime = time.Now()
	prevChanged := t.PreviousBlockHash != curPrev
	txChanged := th != curTH
	if prevChanged || txChanged {
		if prevChanged {
			logging.Infof("Light Mode: Accepted P2P template for height %d", t.Height)
			wm.Templates = make(map[string]*BlockTemplate)
		}
		wm.Templates[t.PreviousBlockHash] = &t
	}
	wm.TemplateMutex.Unlock()

	wm.ShareChain.SetCurrentBlockTarget(t.PreviousBlockHash, t.Bits)
	wm.lastBlockUpdateMux.Lock()
	wm.lastBlockUpdate = time.Now()
	wm.lastBlockUpdateMux.Unlock()

	wm.PendingMutex.Lock()
	chg := false
	var toQuery []string
	for _, pb := range wm.PendingBlocks {
		if pb.BlockHash == nil {
			continue
		}
		bhStr := pb.BlockHash.String()
		if !pb.Confirmed && (bhStr == t.PreviousBlockHash || wm.ShareChain.HasShareWithPrevBlock(bhStr)) {
			pb.Confirmed = true
			chg = true
			logging.Successf("Light Mode: Block %s confirmed on network!", bhStr)
		}
		if pb.State == StatePending && !pb.Confirmed && t.Height-int64(pb.BlockHeight) >= 1 && wm.CheckBlockConfirmationsFunc != nil {
			toQuery = append(toQuery, bhStr)
		} else if pb.State == StatePending && t.Height-int64(pb.BlockHeight) >= 100 {
			if pb.Confirmed {
				pb.State = StatePaid
			} else {
				pb.State = StateOrphan
			}
			chg = true
		} else if pb.State == StatePending && !pb.Confirmed && t.Height-int64(pb.BlockHeight) >= 6 {
			pb.State = StateOrphan
			chg = true
		}
	}
	if chg {
		wm.saveBlocksLocked()
	}
	wm.PendingMutex.Unlock()

	if len(toQuery) > 0 && wm.CheckBlockConfirmationsFunc != nil {
		go func(height int64, hashes []string) {
			results := make(map[string]int, len(hashes))
			for _, h := range hashes {
				results[h] = wm.CheckBlockConfirmationsFunc(h)
			}
			wm.PendingMutex.Lock()
			defer wm.PendingMutex.Unlock()
			updated := false
			for _, pb := range wm.PendingBlocks {
				if pb.BlockHash == nil || pb.State != StatePending {
					continue
				}
				bhStr := pb.BlockHash.String()
				if confs, ok := results[bhStr]; ok && confs > 0 && !pb.Confirmed {
					pb.Confirmed = true
					updated = true
					logging.Successf("Light Mode: Block %s confirmed via full-node header check (%d confs)!", bhStr, confs)
				}
				if height-int64(pb.BlockHeight) >= 100 {
					if pb.Confirmed {
						pb.State = StatePaid
					} else {
						pb.State = StateOrphan
					}
					updated = true
				} else if !pb.Confirmed && height-int64(pb.BlockHeight) >= 6 {
					pb.State = StateOrphan
					updated = true
				}
			}
			if updated {
				wm.saveBlocksLocked()
			}
		}(t.Height, toQuery)
	}

	if prevChanged || txChanged {
		select {
		case wm.NewBlockChan <- &t:
		default:
		}
		return true
	}
	return false
}
func (wm *WorkManager) SubmitRawBlockHex(peerID string, hexStr string) bool {
	raw, err := hex.DecodeString(hexStr)
	if err != nil {
		return false
	}
	var blk wire.MsgBlock
	if blk.Deserialize(bytes.NewReader(raw)) != nil {
		return false
	}
	bh := blk.BlockHash().String()
	wm.TemplateMutex.Lock()
	for k, ts := range wm.seenBlocks {
		if time.Since(ts) > 30*time.Minute {
			delete(wm.seenBlocks, k)
		}
	}
	if !wm.seenBlocks[bh].IsZero() {
		wm.TemplateMutex.Unlock()
		return true
	}
	wm.seenBlocks[bh] = time.Now()
	wm.TemplateMutex.Unlock()
	if config.Active.LightMode {
		if wm.RelayBlockHexFunc != nil {
			go wm.RelayBlockHexFunc(hexStr)
		}
		return false
	}
	if err := wm.rpcClient.SubmitBlock(&blk); err != nil {
		wm.TemplateMutex.Lock()
		wm.peerScores[peerID]--
		wm.TemplateMutex.Unlock()
		return false
	}
	wm.TemplateMutex.Lock()
	wm.peerScores[peerID] += 2
	wm.TemplateMutex.Unlock()
	logging.Successf("P2P Block Relay: Submitted peer-solved block %s to vertcoind!", bh)
	if wm.RelayBlockHexFunc != nil {
		go wm.RelayBlockHexFunc(hexStr)
	}
	return true
}
