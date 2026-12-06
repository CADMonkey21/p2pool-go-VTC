package p2p

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"io"
	"net"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/CADMonkey21/p2pool-go-VTC/logging"
	"github.com/libp2p/go-libp2p"
	dht "github.com/libp2p/go-libp2p-kad-dht"
	pubsub "github.com/libp2p/go-libp2p-pubsub"
	"github.com/libp2p/go-libp2p/core/crypto"
	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/protocol"
	"github.com/libp2p/go-libp2p/p2p/discovery/mdns"
	"github.com/libp2p/go-libp2p/p2p/transport/tcp"
	"github.com/multiformats/go-multiaddr"
)

const P2PNetworkTopic = "vtc-p2pool-shares-v1"
const SyncProtocolID = protocol.ID("/p2pool/sync/1.0.0")
const ShareReqProtocolID = protocol.ID("/p2pool/sharereq/1.0.0")
const TemplateProtocolID = protocol.ID("/p2pool/template/1.0.0")
const BlockRelayProtocolID = protocol.ID("/p2pool/blockrelay/1.0.0")
const PeerExProtocolID = protocol.ID("/p2pool/peers/1.0.0")
const BlockCheckProtocolID = protocol.ID("/p2pool/blockcheck/1.0.0")
const HeaderProofProtocolID = protocol.ID("/p2pool/headerproof/1.0.0")
const VersionProtocolID = protocol.ID("/p2pool/version/1.0.0")

// ShareReq asks a peer for the shares in Hashes, each followed by up to Parents
// ancestors. The walk back from each hash ends before any hash in Stops. Peers
// that predate Stops ignore it.
type ShareReq struct {
	Hashes  []string `json:"hashes"`
	Parents int      `json:"parents"`
	Stops   []string `json:"stops,omitempty"`
}

// VersionMsg is swapped when a node contacts a peer, like p2pool's version message,
// so each side can request the other's best share right away.
type VersionMsg struct {
	BestShareHash string `json:"best_share_hash,omitempty"`
}

const peerKeyFile = "peer.key"
const peerCacheFile = "peers.json"
const maxCachedPeers = 64

// Stream message size limits, so a peer cannot make us buffer an unbounded message.
const (
	maxSmallMsgSize   = 1 << 20
	maxShareReplySize = 32 << 20
	maxBlockMsgSize   = 32 << 20
	maxSyncMsgSize    = 128 << 20
)

func decodeLimited(r io.Reader, limit int64, v interface{}) error {
	return json.NewDecoder(io.LimitReader(r, limit)).Decode(v)
}

type SyncPayload struct {
	Shares   json.RawMessage `json:"shares"`
	Blocks   json.RawMessage `json:"blocks"`
	FullNode bool            `json:"full_node,omitempty"`
	// Pull is set by a sender that fetches shares with share requests instead. It
	// sends no shares, and a responder that understands the field replies with none.
	Pull bool `json:"pull,omitempty"`
}

type Node struct {
	Host                 host.Host
	DHT                  *dht.IpfsDHT
	PubSub               *pubsub.PubSub
	Topic                *pubsub.Topic
	Sub                  *pubsub.Subscription
	ctx                  context.Context
	cancel               context.CancelFunc
	IncomingShares       chan IncomingShare
	bootstrapMu          sync.Mutex
	bootstrapPeers       []string
	dialCooldown         map[peer.ID]time.Time
	persistPeers         bool
	syncMutex            sync.Mutex
	GetSyncDataFunc      func(withShares bool) ([]byte, []byte)
	OnSyncDataFunc       func(sharesJSON []byte, blocksJSON []byte)
	GetSharesByHashFunc  func(hashes []string, parents int, stops []string) []byte
	GetMissingSharesFunc func() []string
	GetStopHashesFunc    func() []string
	GetBestShareFunc     func() string
	HasShareFunc         func(hash string) bool
	GetTemplateFunc      func() []byte
	OnTemplateFunc       func(peerID string, voterKey string, tmplJSON []byte)
	OnRawBlockFunc       func(peerID string, rawHex string) bool
	CheckBlockFunc       func(blockHash string) int
	GetRawHeaderFunc     func(blockHash string) string
	GetChallengeHashFunc func() string
	peerMu               sync.RWMutex
	peerFullMode         map[string]bool
	peerVerifiedFull     map[string]bool
	downloadWake         chan struct{}
	scores               peerScores
}

type mdnsNotifee struct {
	n   *Node
	h   host.Host
	ctx context.Context
}

func (m *mdnsNotifee) HandlePeerFound(pi peer.AddrInfo) {
	if pi.ID == m.h.ID() {
		return
	}
	logging.Infof("P2P mDNS: Discovered local LAN peer %s, connecting...", pi.ID)
	if err := m.h.Connect(m.ctx, pi); err != nil {
		logging.Warnf("P2P mDNS: Failed to connect to local peer %s: %v", pi.ID, err)
	} else {
		logging.Successf("P2P mDNS: Connected to local LAN peer %s!", pi.ID)
		go m.n.SyncWithPeer(pi.ID)
	}
}

func loadOrCreateIdentity() (crypto.PrivKey, error) {
	if data, err := os.ReadFile(peerKeyFile); err == nil {
		if priv, err := crypto.UnmarshalPrivateKey(data); err == nil {
			return priv, nil
		}
	}

	priv, _, err := crypto.GenerateEd25519Key(rand.Reader)
	if err != nil {
		return nil, err
	}

	if data, err := crypto.MarshalPrivateKey(priv); err == nil {
		_ = os.WriteFile(peerKeyFile, data, 0600)
	}
	return priv, nil
}

// listenMultiaddr builds the libp2p TCP listen multiaddr for an IPv4 or IPv6
// bind address (brackets around IPv6 are optional). An empty address means 0.0.0.0.
func listenMultiaddr(bindAddr string, port int) (string, net.IP, error) {
	bindAddr = strings.TrimSuffix(strings.TrimPrefix(strings.TrimSpace(bindAddr), "["), "]")
	if bindAddr == "" {
		bindAddr = "0.0.0.0"
	}
	ip := net.ParseIP(bindAddr)
	if ip == nil {
		return "", nil, fmt.Errorf("invalid P2P bind address %q: must be an IPv4 or IPv6 address", bindAddr)
	}
	if ip4 := ip.To4(); ip4 != nil {
		return fmt.Sprintf("/ip4/%s/tcp/%d", ip4, port), ip4, nil
	}
	return fmt.Sprintf("/ip6/%s/tcp/%d", ip, port), ip, nil
}

// NewNode starts the libp2p host on bindAddr:listenPort. When bindAddr is a
// loopback address the node runs outbound-only: it opens no non-loopback
// sockets (no UPnP, mDNS or UDP transports), advertises no addresses and uses
// the DHT in client mode, so peers never try to dial it.
func NewNode(listenPort int, bindAddr string, disableUPnP bool) (*Node, error) {
	if listenPort <= 0 {
		listenPort = 4001
	}
	listenAddr, bindIP, err := listenMultiaddr(bindAddr, listenPort)
	if err != nil {
		return nil, err
	}
	outboundOnly := bindIP.IsLoopback()

	ctx, cancel := context.WithCancel(context.Background())

	privKey, err := loadOrCreateIdentity()
	if err != nil {
		cancel()
		return nil, fmt.Errorf("failed to load or generate peer identity: %w", err)
	}

	opts := []libp2p.Option{
		libp2p.Identity(privKey),
		libp2p.ListenAddrStrings(listenAddr),
	}
	if outboundOnly {
		opts = append(opts,
			// TCP only: QUIC/WebRTC/WebTransport dials would bind UDP sockets on all interfaces.
			libp2p.Transport(tcp.NewTCPTransport),
			// Loopback addresses are useless to remote peers; advertise nothing.
			libp2p.AddrsFactory(func([]multiaddr.Multiaddr) []multiaddr.Multiaddr { return nil }),
		)
	} else if !disableUPnP {
		opts = append(opts, libp2p.NATPortMap())
	}
	h, err := libp2p.New(opts...)
	if err != nil {
		cancel()
		return nil, fmt.Errorf("failed to create host: %w", err)
	}

	dhtMode := dht.ModeServer
	if outboundOnly {
		dhtMode = dht.ModeClient
	}
	kaddht, err := dht.New(ctx, h, dht.Mode(dhtMode))
	if err != nil {
		cancel()
		return nil, fmt.Errorf("failed to create dht: %w", err)
	}

	ps, err := pubsub.NewGossipSub(ctx, h)
	if err != nil {
		cancel()
		return nil, fmt.Errorf("failed to create gossipsub: %w", err)
	}

	topic, err := ps.Join(P2PNetworkTopic)
	if err != nil {
		cancel()
		return nil, fmt.Errorf("failed to join topic: %w", err)
	}

	sub, err := topic.Subscribe()
	if err != nil {
		cancel()
		return nil, fmt.Errorf("failed to subscribe: %w", err)
	}

	node := &Node{
		Host:             h,
		DHT:              kaddht,
		PubSub:           ps,
		Topic:            topic,
		Sub:              sub,
		ctx:              ctx,
		cancel:           cancel,
		IncomingShares:   make(chan IncomingShare, 1000),
		peerFullMode:     make(map[string]bool),
		peerVerifiedFull: make(map[string]bool),
		persistPeers:     !outboundOnly,
		downloadWake:     make(chan struct{}, 1),
		scores:           peerScores{m: make(map[peer.ID]*peerScore)},
	}
	if !outboundOnly {
		node.loadPeerCache()
	}
	h.Network().Notify(&network.NotifyBundle{DisconnectedF: func(nw network.Network, c network.Conn) {
		if nw.Connectedness(c.RemotePeer()) != network.Connected {
			node.scores.forget(c.RemotePeer())
		}
	}})

	h.SetStreamHandler(SyncProtocolID, node.handleSyncStream)
	h.SetStreamHandler(SyncZProtocolID, node.handleSyncStream)
	h.SetStreamHandler(ShareReqProtocolID, node.handleShareReqStream)
	h.SetStreamHandler(ShareReqZProtocolID, node.handleShareReqStream)
	h.SetStreamHandler(TemplateProtocolID, node.handleTemplateStream)
	h.SetStreamHandler(BlockRelayProtocolID, node.handleBlockRelayStream)
	h.SetStreamHandler(PeerExProtocolID, node.handlePeerExStream)
	h.SetStreamHandler(BlockCheckProtocolID, node.handleBlockCheckStream)
	h.SetStreamHandler(HeaderProofProtocolID, node.handleHeaderProofStream)
	h.SetStreamHandler(VersionProtocolID, node.handleVersionStream)

	// mDNS listens on UDP 5353 on every interface, so it is skipped for loopback binds.
	if !outboundOnly {
		mdnsService := mdns.NewMdnsService(h, P2PNetworkTopic, &mdnsNotifee{n: node, h: h, ctx: ctx})
		if err := mdnsService.Start(); err != nil {
			logging.Warnf("P2P: mDNS discovery could not start: %v", err)
		}
	}

	logging.Infof("P2P Node started! Persistent Peer ID: %s", h.ID())
	if outboundOnly {
		logging.Infof("P2P: Listening on loopback %s only; outbound-only mode (no mDNS, UPnP or advertised addresses, DHT client)", listenAddr)
	}
	for _, addr := range h.Addrs() {
		logging.Infof("P2P Connect Multiaddr: %s/p2p/%s", addr.String(), h.ID())
	}

	go node.listenLoop()
	go node.periodicSyncLoop()

	return node, nil
}

func (n *Node) handleSyncStream(s network.Stream) {
	defer s.Close()
	if n.GetSyncDataFunc == nil || n.OnSyncDataFunc == nil {
		return
	}

	_ = s.SetDeadline(time.Now().Add(60 * time.Second))

	var incoming SyncPayload
	if err := readJSON(s, &incoming); err != nil {
		return
	}
	n.setPeerFullMode(s.Conn().RemotePeer().String(), incoming.FullNode)
	go n.OnSyncDataFunc(incoming.Shares, incoming.Blocks)

	sharesJSON, blocksJSON := n.GetSyncDataFunc(!incoming.Pull)
	outgoing := SyncPayload{
		Shares:   sharesJSON,
		Blocks:   blocksJSON,
		FullNode: n.GetTemplateFunc != nil,
	}
	if err := writeJSON(s, &outgoing); err != nil {
		logging.Debugf("P2P Sync: Failed sending sync response to peer %s: %v", s.Conn().RemotePeer(), err)
		return
	}
	_ = s.CloseWrite()
	time.Sleep(500 * time.Millisecond)
}

func (n *Node) versionMsg() VersionMsg {
	var v VersionMsg
	if n.GetBestShareFunc != nil {
		v.BestShareHash = n.GetBestShareFunc()
	}
	return v
}

func (n *Node) handleVersionStream(s network.Stream) {
	defer s.Close()
	_ = s.SetDeadline(time.Now().Add(10 * time.Second))
	var incoming VersionMsg
	if err := decodeLimited(s, maxSmallMsgSize, &incoming); err != nil {
		return
	}
	_ = json.NewEncoder(s).Encode(n.versionMsg())
	_ = s.CloseWrite()
	go n.requestBestShare(s.Conn().RemotePeer(), incoming.BestShareHash)
}

// exchangeVersion swaps version messages with pid and requests its best share if it
// is new to us. It returns false if pid does not speak the version protocol.
func (n *Node) exchangeVersion(pid peer.ID) bool {
	ctx, cancel := context.WithTimeout(n.ctx, 10*time.Second)
	defer cancel()
	s, err := n.Host.NewStream(ctx, pid, VersionProtocolID)
	if err != nil {
		return false
	}
	defer s.Close()
	_ = s.SetDeadline(time.Now().Add(10 * time.Second))
	if err := json.NewEncoder(s).Encode(n.versionMsg()); err != nil {
		return false
	}
	_ = s.CloseWrite()
	var incoming VersionMsg
	if err := decodeLimited(s, maxSmallMsgSize, &incoming); err != nil {
		return false
	}
	n.requestBestShare(pid, incoming.BestShareHash)
	return true
}

// requestBestShare asks pid for its best share and the ancestors we lack, unless we
// already hold it. The download loop fetches any parents still missing.
func (n *Node) requestBestShare(pid peer.ID, hash string) {
	if hash == "" || n.HasShareFunc == nil || n.HasShareFunc(hash) || n.OnSyncDataFunc == nil {
		return
	}
	var stops []string
	if n.GetStopHashesFunc != nil {
		stops = n.GetStopHashesFunc()
	}
	if _, err := n.fetchShares(pid, ShareReq{Hashes: []string{hash}, Parents: maxDownloadParents, Stops: stops}); err != nil {
		logging.Debugf("P2P: Best share request to peer %s failed: %v", pid, err)
	}
	n.wakeDownload()
}

func (n *Node) SyncWithPeer(pid peer.ID) {
	if pid == n.Host.ID() || n.GetSyncDataFunc == nil || n.OnSyncDataFunc == nil {
		return
	}
	// A peer that speaks the version protocol serves share requests, so neither
	// side sends its share window and the sync only swaps found blocks.
	pull := n.exchangeVersion(pid)
	if !pull {
		if !n.syncMutex.TryLock() {
			return
		}
		defer n.syncMutex.Unlock()
	}

	ctx, cancel := context.WithTimeout(n.ctx, 60*time.Second)
	defer cancel()

	s, err := n.Host.NewStream(ctx, pid, SyncZProtocolID, SyncProtocolID)
	if err != nil {
		logging.Debugf("P2P Sync: Peer %s stream open err: %v", pid, err)
		return
	}
	defer s.Close()

	_ = s.SetDeadline(time.Now().Add(60 * time.Second))

	sharesJSON, blocksJSON := n.GetSyncDataFunc(!pull)
	outgoing := SyncPayload{
		Shares:   sharesJSON,
		Blocks:   blocksJSON,
		FullNode: n.GetTemplateFunc != nil,
		Pull:     pull,
	}
	if err := writeJSON(s, &outgoing); err != nil {
		logging.Debugf("P2P Sync: Failed sending sync request to %s: %v", pid, err)
		return
	}
	_ = s.CloseWrite()

	var incoming SyncPayload
	if err := readJSON(s, &incoming); err != nil {
		logging.Debugf("P2P Sync: Failed decoding sync response from %s: %v", pid, err)
		return
	}
	n.setPeerFullMode(pid.String(), incoming.FullNode)

	n.OnSyncDataFunc(incoming.Shares, incoming.Blocks)
}

func (n *Node) periodicSyncLoop() {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	tickCount := 0
	for {
		select {
		case <-n.ctx.Done():
			return
		case <-ticker.C:
			tickCount++
			peers := n.Host.Network().Peers()
			if len(peers) == 0 {
				if saved := n.getBootstrapPeers(); len(saved) > 0 {
					go n.Bootstrap(saved)
					continue
				}
			}
			runPeerEx := tickCount == 1 || tickCount%10 == 0
			for _, pid := range peers {
				go n.SyncWithPeer(pid)
				if runPeerEx {
					go n.ExchangePeers(pid)
				}
			}
		}
	}
}

func (n *Node) loadPeerCache() {
	data, err := os.ReadFile(peerCacheFile)
	if err != nil {
		return
	}
	var cached []string
	if err := json.Unmarshal(data, &cached); err != nil {
		return
	}
	n.bootstrapMu.Lock()
	defer n.bootstrapMu.Unlock()
	for _, a := range cached {
		n.addBootstrapPeerLocked(a)
	}
	if len(n.bootstrapPeers) > 0 {
		logging.Infof("P2P: Loaded %d cached peer(s) from %s", len(n.bootstrapPeers), peerCacheFile)
	}
}

func (n *Node) addBootstrapPeerLocked(addr string) bool {
	addr = strings.TrimSpace(addr)
	if addr == "" {
		return false
	}
	ma, err := multiaddr.NewMultiaddr(addr)
	if err != nil {
		return false
	}
	pi, err := peer.AddrInfoFromP2pAddr(ma)
	if err != nil || pi == nil || pi.ID == n.Host.ID() {
		return false
	}
	suffix := "/p2p/" + pi.ID.String()
	endpoint, _, _ := strings.Cut(addr, "/p2p/")
	replacedIdx := -1
	changed := false
	for i := 0; i < len(n.bootstrapPeers); i++ {
		existing := n.bootstrapPeers[i]
		existingEndpoint, _, _ := strings.Cut(existing, "/p2p/")
		if strings.HasSuffix(existing, suffix) || (endpoint != "" && existingEndpoint == endpoint) {
			if replacedIdx == -1 {
				replacedIdx = i
				if existing != addr {
					n.bootstrapPeers[i] = addr
					changed = true
				}
			} else {
				n.bootstrapPeers = append(n.bootstrapPeers[:i], n.bootstrapPeers[i+1:]...)
				i--
				changed = true
			}
		}
	}
	if replacedIdx != -1 {
		return changed
	}
	if len(n.bootstrapPeers) >= maxCachedPeers {
		n.bootstrapPeers = append(n.bootstrapPeers[1:], addr)
	} else {
		n.bootstrapPeers = append(n.bootstrapPeers, addr)
	}
	return true
}

func (n *Node) rememberPeer(addr string) {
	n.bootstrapMu.Lock()
	changed := n.addBootstrapPeerLocked(addr)
	if !changed || !n.persistPeers {
		n.bootstrapMu.Unlock()
		return
	}
	snapshot := make([]string, len(n.bootstrapPeers))
	copy(snapshot, n.bootstrapPeers)
	n.bootstrapMu.Unlock()

	if data, err := json.MarshalIndent(snapshot, "", "  "); err == nil {
		tmp := peerCacheFile + ".tmp"
		if os.WriteFile(tmp, data, 0600) == nil {
			_ = os.Rename(tmp, peerCacheFile)
		}
	}
}

func (n *Node) getBootstrapPeers() []string {
	n.bootstrapMu.Lock()
	defer n.bootstrapMu.Unlock()
	out := make([]string, len(n.bootstrapPeers))
	copy(out, n.bootstrapPeers)
	return out
}

func (n *Node) mergeBootstrapPeers(incoming []string) []string {
	n.bootstrapMu.Lock()
	defer n.bootstrapMu.Unlock()
	if len(n.bootstrapPeers) == 0 {
		for _, a := range incoming {
			n.addBootstrapPeerLocked(a)
		}
	}
	combined := make([]string, 0, len(incoming)+len(n.bootstrapPeers))
	seen := make(map[string]bool)
	for _, list := range [][]string{incoming, n.bootstrapPeers} {
		for _, a := range list {
			if a != "" && !seen[a] {
				seen[a] = true
				combined = append(combined, a)
			}
		}
	}
	return combined
}

const peerDialCooldown = 5 * time.Minute

func (n *Node) reserveDial(id peer.ID, respectCooldown bool) bool {
	n.bootstrapMu.Lock()
	defer n.bootstrapMu.Unlock()
	if n.dialCooldown == nil {
		n.dialCooldown = make(map[peer.ID]time.Time)
	}
	if respectCooldown {
		if until, ok := n.dialCooldown[id]; ok && time.Now().Before(until) {
			return false
		}
	}
	n.dialCooldown[id] = time.Now().Add(peerDialCooldown)
	return true
}

func (n *Node) clearDialCooldown(id peer.ID) {
	n.bootstrapMu.Lock()
	defer n.bootstrapMu.Unlock()
	delete(n.dialCooldown, id)
}

func (n *Node) dialPeers(dialList []string, respectCooldown bool) {
	seenPeers := make(map[peer.ID]bool)
	var wg sync.WaitGroup
	for _, peerAddr := range dialList {
		if peerAddr == "" {
			continue
		}
		ma, err := multiaddr.NewMultiaddr(peerAddr)
		if err != nil {
			logging.Warnf("P2P: Invalid bootstrap multiaddr '%s': %v", peerAddr, err)
			continue
		}
		peerinfo, err := peer.AddrInfoFromP2pAddr(ma)
		if err != nil || peerinfo == nil {
			logging.Warnf("P2P: Bootstrap address '%s' is missing /p2p/<PeerID>: %v", peerAddr, err)
			continue
		}
		if peerinfo.ID == n.Host.ID() {
			continue
		}
		if n.Host.Network().Connectedness(peerinfo.ID) == network.Connected {
			n.clearDialCooldown(peerinfo.ID)
			n.rememberPeer(peerAddr)
			continue
		}
		if seenPeers[peerinfo.ID] {
			continue
		}
		seenPeers[peerinfo.ID] = true
		if !n.reserveDial(peerinfo.ID, respectCooldown) {
			continue
		}

		wg.Add(1)
		go func(pi peer.AddrInfo, rawAddr string) {
			defer wg.Done()
			if err := n.Host.Connect(n.ctx, pi); err != nil {
				if respectCooldown {
					logging.Warnf("P2P: Failed to connect to peer %s (retry in %v): %v", pi.ID, peerDialCooldown, err)
				} else {
					logging.Warnf("P2P: Failed to connect to bootstrap peer %s: %v", pi.ID, err)
				}
			} else {
				n.clearDialCooldown(pi.ID)
				logging.Successf("P2P: Connected to bootstrap node: %s", pi.ID)
				n.rememberPeer(rawAddr)
				n.SyncWithPeer(pi.ID)
			}
		}(*peerinfo, peerAddr)
	}
	wg.Wait()
}

func (n *Node) Bootstrap(bootstrapPeers []string) error {
	dialList := n.mergeBootstrapPeers(bootstrapPeers)
	if err := n.DHT.Bootstrap(n.ctx); err != nil {
		return err
	}
	n.dialPeers(dialList, false)
	return nil
}

// ShareVerdict is a gossip share validator's decision.
type ShareVerdict int

const (
	ShareAccept ShareVerdict = iota
	// ShareReject drops an invalid share so it is neither delivered nor forwarded.
	ShareReject
	// ShareIgnore drops a share without counting it as invalid, for checks against
	// our own clock that a peer could pass honestly.
	ShareIgnore
)

// SetShareValidator runs f on every gossip share before it is delivered or forwarded.
func (n *Node) SetShareValidator(f func(data []byte) ShareVerdict) error {
	return n.PubSub.RegisterTopicValidator(P2PNetworkTopic, func(_ context.Context, _ peer.ID, msg *pubsub.Message) pubsub.ValidationResult {
		switch f(msg.Data) {
		case ShareAccept:
			return pubsub.ValidationAccept
		case ShareIgnore:
			return pubsub.ValidationIgnore
		}
		return pubsub.ValidationReject
	})
}

func (n *Node) BroadcastShare(shareData []byte) error {
	return n.Topic.Publish(n.ctx, shareData)
}

func (n *Node) listenLoop() {
	for {
		msg, err := n.Sub.Next(n.ctx)
		if err != nil {
			if n.ctx.Err() != nil {
				return
			}
			logging.Warnf("P2P: Error reading GossipSub message: %v", err)
			continue
		}

		if msg.ReceivedFrom == n.Host.ID() {
			continue
		}

		n.IncomingShares <- IncomingShare{Data: msg.Data, From: msg.ReceivedFrom}
	}
}

func (n *Node) Close() {
	n.cancel()
	if err := n.Host.Close(); err != nil {
		logging.Warnf("P2P: Error closing host: %v", err)
	}
}

func (n *Node) handleShareReqStream(s network.Stream) {
	defer s.Close()
	if n.GetSharesByHashFunc == nil {
		return
	}
	_ = s.SetDeadline(time.Now().Add(30 * time.Second))
	var req ShareReq
	if err := readJSON(s, &req); err != nil || len(req.Hashes) == 0 {
		return
	}
	resp := n.GetSharesByHashFunc(req.Hashes, req.Parents, req.Stops)
	_ = writePayload(s, resp)
	_ = s.CloseWrite()
}

func (n *Node) setPeerFullMode(pid string, isFull bool) {
	n.peerMu.Lock()
	n.peerFullMode[pid] = isFull
	n.peerMu.Unlock()
}

func (n *Node) isPeerAllowedTemplate(pid string) bool {
	n.peerMu.RLock()
	isFull, known := n.peerFullMode[pid]
	n.peerMu.RUnlock()
	return !known || isFull
}

func (n *Node) voterKeyForPeer(pid peer.ID) string {
	conns := n.Host.Network().ConnsToPeer(pid)
	for _, c := range conns {
		parts := strings.Split(c.RemoteMultiaddr().String(), "/")
		if len(parts) >= 3 {
			switch parts[1] {
			case "ip4":
				ip := net.ParseIP(parts[2])
				if ip != nil && !ip.IsLoopback() && !ip.IsPrivate() {
					if ip4 := ip.To4(); ip4 != nil {
						return fmt.Sprintf("ip4:%d.%d.%d.0/24", ip4[0], ip4[1], ip4[2])
					}
				}
			case "ip6":
				ip := net.ParseIP(parts[2])
				if ip != nil && !ip.IsLoopback() && !ip.IsPrivate() && !ip.IsLinkLocalUnicast() {
					masked := ip.Mask(net.CIDRMask(48, 128))
					if masked != nil {
						return fmt.Sprintf("ip6:%s/48", masked.String())
					}
				}
			}
		}
	}
	return pid.String()
}

func (n *Node) handleHeaderProofStream(s network.Stream) {
	defer s.Close()
	if n.GetRawHeaderFunc == nil {
		return
	}
	_ = s.SetDeadline(time.Now().Add(8 * time.Second))
	var bh string
	if decodeLimited(s, maxSmallMsgSize, &bh) == nil && len(bh) == 64 {
		_ = json.NewEncoder(s).Encode(n.GetRawHeaderFunc(bh))
	}
}

func (n *Node) verifyPeerHeaderChallenge(pid peer.ID) bool {
	pStr := pid.String()
	n.peerMu.RLock()
	if n.peerVerifiedFull[pStr] {
		n.peerMu.RUnlock()
		return true
	}
	n.peerMu.RUnlock()

	if n.GetChallengeHashFunc == nil {
		return true
	}
	chal := n.GetChallengeHashFunc()
	if chal == "" {
		return true
	}
	ctx, cancel := context.WithTimeout(n.ctx, 6*time.Second)
	defer cancel()
	s, err := n.Host.NewStream(ctx, pid, HeaderProofProtocolID)
	if err != nil {
		return true
	}
	defer s.Close()
	_ = s.SetDeadline(time.Now().Add(6 * time.Second))
	_ = json.NewEncoder(s).Encode(chal)
	_ = s.CloseWrite()
	var hexHdr string
	if decodeLimited(s, maxSmallMsgSize, &hexHdr) != nil || len(hexHdr) != 160 {
		n.setPeerFullMode(pStr, false)
		return false
	}
	raw, err := hex.DecodeString(hexHdr)
	if err != nil || len(raw) != 80 || chainhash.DoubleHashH(raw).String() != chal {
		n.setPeerFullMode(pStr, false)
		return false
	}
	n.peerMu.Lock()
	n.peerVerifiedFull[pStr] = true
	n.peerMu.Unlock()
	return true
}

func (n *Node) handleTemplateStream(s network.Stream) {
	defer s.Close()
	_ = s.SetDeadline(time.Now().Add(15 * time.Second))
	rPeer := s.Conn().RemotePeer()
	pid := rPeer.String()
	var raw json.RawMessage
	if decodeLimited(s, maxBlockMsgSize, &raw) == nil && len(raw) > 4 && n.OnTemplateFunc != nil {
		if n.isPeerAllowedTemplate(pid) && n.verifyPeerHeaderChallenge(rPeer) {
			n.setPeerFullMode(pid, true)
			n.OnTemplateFunc(pid, n.voterKeyForPeer(rPeer), raw)
		}
	} else if n.GetTemplateFunc != nil {
		if b := n.GetTemplateFunc(); len(b) > 0 {
			_, _ = s.Write(b)
		}
	}
}
func (n *Node) BroadcastTemplate(b []byte) {
	for _, pid := range n.Host.Network().Peers() {
		go func(p peer.ID) {
			ctx, cancel := context.WithTimeout(n.ctx, 10*time.Second)
			defer cancel()
			if s, err := n.Host.NewStream(ctx, p, TemplateProtocolID); err == nil {
				_, _ = s.Write(b)
				_ = s.CloseWrite()
				s.Close()
			}
		}(pid)
	}
}
func (n *Node) PullTemplateFromPeers() {
	if n.OnTemplateFunc == nil {
		return
	}
	for _, pid := range n.Host.Network().Peers() {
		if !n.isPeerAllowedTemplate(pid.String()) {
			continue
		}
		ctx, cancel := context.WithTimeout(n.ctx, 10*time.Second)
		s, err := n.Host.NewStream(ctx, pid, TemplateProtocolID)
		if err != nil {
			cancel()
			continue
		}
		_, _ = s.Write([]byte("null\n"))
		_ = s.CloseWrite()
		var raw json.RawMessage
		if decodeLimited(s, maxBlockMsgSize, &raw) == nil && len(raw) > 4 {
			if n.verifyPeerHeaderChallenge(pid) {
				n.setPeerFullMode(pid.String(), true)
				n.OnTemplateFunc(pid.String(), n.voterKeyForPeer(pid), raw)
			}
		}
		s.Close()
		cancel()
	}
}
func (n *Node) handleBlockCheckStream(s network.Stream) {
	defer s.Close()
	if n.CheckBlockFunc == nil {
		return
	}
	_ = s.SetDeadline(time.Now().Add(10 * time.Second))
	var bh string
	if decodeLimited(s, maxSmallMsgSize, &bh) == nil && len(bh) > 0 {
		_ = json.NewEncoder(s).Encode(n.CheckBlockFunc(bh))
	}
}
func (n *Node) QueryBlockConfirmations(blockHash string) int {
	best := 0
	for _, pid := range n.Host.Network().Peers() {
		if !n.isPeerAllowedTemplate(pid.String()) {
			continue
		}
		ctx, cancel := context.WithTimeout(n.ctx, 8*time.Second)
		s, err := n.Host.NewStream(ctx, pid, BlockCheckProtocolID)
		if err != nil {
			cancel()
			continue
		}
		_ = json.NewEncoder(s).Encode(blockHash)
		_ = s.CloseWrite()
		var confs int
		if decodeLimited(s, maxSmallMsgSize, &confs) == nil {
			if confs > best {
				best = confs
			}
		}
		s.Close()
		cancel()
	}
	return best
}
func (n *Node) handleBlockRelayStream(s network.Stream) {
	defer s.Close()
	_ = s.SetDeadline(time.Now().Add(30 * time.Second))
	var hexStr string
	if decodeLimited(s, maxBlockMsgSize, &hexStr) == nil && len(hexStr) > 0 && n.OnRawBlockFunc != nil {
		if n.OnRawBlockFunc(s.Conn().RemotePeer().String(), hexStr) {
			_, _ = s.Write([]byte("OK"))
		}
	}
}
func (n *Node) RelaySolvedBlockHex(hexStr string) int {
	peers := n.Host.Network().Peers()
	sent := 0
	var mu sync.Mutex
	var wg sync.WaitGroup
	for _, pid := range peers {
		wg.Add(1)
		go func(p peer.ID) {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(n.ctx, 15*time.Second)
			defer cancel()
			if s, err := n.Host.NewStream(ctx, p, BlockRelayProtocolID); err == nil {
				_ = json.NewEncoder(s).Encode(hexStr)
				_ = s.CloseWrite()
				buf := make([]byte, 8)
				nr, _ := s.Read(buf)
				s.Close()
				if nr >= 2 && string(buf[:2]) == "OK" {
					mu.Lock()
					sent++
					mu.Unlock()
				}
			}
		}(pid)
	}
	wg.Wait()
	return sent
}
func (n *Node) peerAddrs() []string {
	var out []string
	for _, c := range n.Host.Network().Conns() {
		// An inbound peer running the DHT in client mode (an outbound-only node
		// bound to loopback) cannot be dialed back, so don't hand it out. Note that
		// Peerstore().Addrs() can be empty for normal NATed home nodes because libp2p
		// filters private RFC1918 listen addresses on public hosts.
		if c.Stat().Direction == network.DirInbound {
			if sup, err := n.Host.Peerstore().SupportsProtocols(c.RemotePeer(), dht.ProtocolDHT); err != nil || len(sup) == 0 {
				continue
			}
		}
		a := c.RemoteMultiaddr().String()
		if strings.HasPrefix(a, "/ip4/127.") || strings.HasPrefix(a, "/ip4/192.168.") || strings.HasPrefix(a, "/ip4/10.") {
			continue
		}
		if i := strings.Index(a, "/tcp/"); i > 0 {
			a = a[:i] + "/tcp/9348"
		}
		out = append(out, fmt.Sprintf("%s/p2p/%s", a, c.RemotePeer().String()))
	}
	return out
}
func (n *Node) handlePeerExStream(s network.Stream) {
	defer s.Close()
	_ = s.SetDeadline(time.Now().Add(10 * time.Second))
	_ = json.NewEncoder(s).Encode(n.peerAddrs())
}
func (n *Node) ExchangePeers(pid peer.ID) {
	ctx, cancel := context.WithTimeout(n.ctx, 10*time.Second)
	defer cancel()
	s, err := n.Host.NewStream(ctx, pid, PeerExProtocolID)
	if err != nil {
		return
	}
	defer s.Close()
	var addrs []string
	if decodeLimited(s, maxSmallMsgSize, &addrs) == nil && len(addrs) > 0 {
		go n.dialPeers(addrs, true)
	}
}
