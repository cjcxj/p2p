// Package punch implements UDP hole punching with a strategy matrix that
// handles every NAT combination. Pure P2P: there is no relay fallback.
package punch

import (
	"errors"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/net/ipv4"

	"p2p/core/protocol"
	"p2p/core/stun"
)

// States reported through OnState. Pure P2P: a link is either still punching or
// punched -- there is no relay state.
const (
	StatePunching = "punching"
	StatePunched  = "punched"
)

// WireGuardSink consumes a WireGuard datagram received on the punch socket. It
// is called from the read goroutine and must not block.
type WireGuardSink func(data []byte, src *net.UDPAddr)

// SetWireGuardSink attaches a tunnel to this socket, or detaches it when sink
// is nil. Packets are dropped rather than queued until a sink is attached.
func (p *Punch) SetWireGuardSink(sink WireGuardSink) {
	if sink == nil {
		p.wgHook.Store(nil)
		return
	}
	p.wgHook.Store(&sink)
}

// SetSTUNSink receives datagrams that parse as STUN, or detaches when fn is nil.
// Called from the read goroutine; it must not block.
func (p *Punch) SetSTUNSink(fn func([]byte)) {
	if fn == nil {
		p.stunHook.Store(nil)
		return
	}
	p.stunHook.Store(&fn)
}

// keepaliveInterval keeps established NAT mappings alive. It is shorter than
// common NAT mapping timeouts (30s–120s) while staying low-overhead.
const keepaliveInterval = 15 * time.Second

// peerIdleTimeout is how long a connected peer may stay silent before the
// link is considered stale and hole punching is restarted.
const peerIdleTimeout = 45 * time.Second

// ackCorrelationWindow bounds how late a PktAck may arrive and still be credited
// as the answer to the probe its sequence names. Beyond it the ack most likely
// answers a probe that was lost and re-sent, so timing it would report a round
// trip the path never had.
const ackCorrelationWindow = 10 * time.Second

// refreshAnchorEvery is how often an unconnected peer may ask the session to
// re-announce our current external address. Ten seconds trades a handful of extra
// signalling messages against noticing a carrier re-dial inside a human timescale.
const refreshAnchorEvery = 10 * time.Second

// After a direct link is confirmed on a lesser path, the engine keeps firing ONLY
// the strictly better targets for this long, at this interval. Without it a peer
// that met first on the public mapping never learns that a LAN or gateway-mapped
// path had opened, because a connected peer stops probing altogether -- and the
// route never downgrades, so the lesser path sticks for the life of the session.
// The window bounds the cost: once it passes, the link keeps its ordinary
// keepalive and no upgrade traffic is spent.
const (
	upgradeProbeWindow   = 3 * time.Second
	upgradeProbeInterval = 80 * time.Millisecond
)

// Punch drives hole punching for a set of remote peers over one or more shared
// UDP sockets.
type Punch struct {
	Conn  net.PacketConn
	Conns []net.PacketConn // socket pool; Conns[0] == Conn after Start
	// IPv6Conn is an optional dual-stack socket. It gets pool index -1 because
	// it is not part of the IPv4 pool: a peer with a global v6 address is
	// reachable without traversing the IPv4 NAT at all.
	IPv6Conn net.PacketConn
	MyID     protocol.PeerID
	My       NATInfo
	Config   Config

	// OnData is called for inbound data packets (from the read goroutine).
	OnData func(src protocol.PeerID, pkt *Packet) error
	// OnRefreshNeeded is invoked while a peer stays unconnected, at most once per
	// refreshAnchorEvery. A CGNAT that re-dials changes its external address
	// mid-session, and the only way the peer learns the new anchor is for us to
	// announce it again -- signalling never re-sends a candidate on its own.
	OnRefreshNeeded func(peerID protocol.PeerID)
	// OnState reports per-peer punching progress (from the read goroutine).
	// The third argument is the actual remote UDP endpoint (IP:port) used for
	// the connection, or an empty string when not available.
	OnState func(peerID protocol.PeerID, state string, endpoint string)
	// wgHook routes datagrams that are not punch frames to a WireGuard tunnel
	// sharing this socket -- and therefore this NAT mapping. Swapped atomically
	// because the tunnel may attach while the read loop is already running.
	wgHook atomic.Pointer[WireGuardSink]
	// stunHook routes datagrams that parse as STUN. The engine and the STUN client
	// share one UDP socket on purpose -- a mapping refresh has to describe the same
	// NAT binding as the punched path -- and the engine is the only reader, so
	// without this the SDK could never see the answer to its own request.
	stunHook atomic.Pointer[func([]byte)]

	myMu   sync.RWMutex
	mu     sync.Mutex
	peers  map[protocol.PeerID]*peer
	done   chan struct{}
	once   sync.Once
	wg     sync.WaitGroup
	sendCh chan sendItem
	// One pacing budget for the engine, not one per peer: the ceiling exists to
	// protect the device's NIC and its NAT's session-allocation rate, both of
	// which are shared by every peer. With a budget per probe loop, a 3-node room
	// doubled the rate the phone puts on its carrier NAT.
	sendMu   sync.Mutex
	nextSlot time.Time
	slotPace time.Duration
	// symPunchMu serialises birthday sprays across the peers of one engine: see
	// trySymPunch.
	symPunchMu sync.Mutex
}

type sendItem struct {
	sockIdx  int
	endpoint *net.UDPAddr
	buf      []byte
}

type peer struct {
	info      NATInfo
	mu        sync.Mutex
	endpoint  *net.UDPAddr
	sockIdx   int // which Conns entry carries this peer's data path
	transport string
	// tier is the class of path the endpoint belongs to. A route never downgrades,
	// so a packet arriving later on the public mapping cannot replace a LAN or
	// gateway-mapped path already in use.
	tier      routeTier
	rtt       time.Duration // round trip measured from a probe to its matching ack
	connected bool
	seq       uint16
	stop      chan struct{}
	lastSeen  time.Time
	// probeSent records probes by sequence so an arriving ack can be matched to
	// the packet it answers. 512 slots is more than one round of probes and the
	// sequence wraps, so an old stamp can only ever be replaced, never trusted.
	probeSent [512]probeStamp
	// lastRefresh also lives on the peer, not on the probe loop: a loop restart
	// used to reset it to the zero time, so two peers that re-plan each other
	// could fire a refresh on every single round instead of once per window.
	// That turned the anchor-sync path into a self-sustaining ping-pong.
	lastRefresh time.Time
}

// probeStamp is one outbound probe awaiting its answer. ep is kept so an ack can
// only be credited to the address we actually probed.
type probeStamp struct {
	seq  uint16
	sent time.Time
	ep   *net.UDPAddr
	ok   bool
}

// New creates an idle Punch over conn. The single socket is installed as the
// pool right away: AddPeer starts probing immediately, so a caller that adds a
// peer before Start must already find a socket to write through.
func New(conn net.PacketConn, myID protocol.PeerID, my NATInfo, cfg Config) *Punch {
	pps := cfg.PunchPPS
	if pps <= 0 {
		pps = defaultPunchPPS
	}
	return &Punch{
		Conn:     conn,
		Conns:    []net.PacketConn{conn},
		MyID:     myID,
		My:       my,
		Config:   cfg,
		sendCh:   make(chan sendItem, 4096),
		peers:    make(map[protocol.PeerID]*peer),
		done:     make(chan struct{}),
		slotPace: time.Second / time.Duration(pps),
	}
}

// logf emits a verbose punch-flow message when OnLog is configured.
func (p *Punch) logf(format string, args ...interface{}) {
	if p.Config.OnLog != nil {
		p.Config.OnLog(format, args...)
	}
}

// AddPeer registers a remote peer and starts probing it. If the peer already
// exists its info is refreshed and the old probe loop is stopped before a new
// one starts with the updated targets.
func (p *Punch) AddPeer(id protocol.PeerID, info NATInfo) {
	p.mu.Lock()
	ps, ok := p.peers[id]
	if !ok {
		ps = &peer{info: info, stop: make(chan struct{}), lastSeen: time.Now()}
		p.peers[id] = ps
		stop := ps.stop
		p.mu.Unlock()
		p.wg.Add(1)
		go p.probeLoop(id, stop)
		return
	}
	ps.mu.Lock()
	if ps.stop != nil {
		close(ps.stop)
	}
	ps.stop = make(chan struct{})
	stop := ps.stop
	ps.info = info
	ps.lastSeen = time.Now()
	// Reaching an existing peer here means the far side restarted: a candidate is
	// only ever (re)sent when a node newly discovers us, and the server forwards
	// it verbatim without replaying it to anyone already connected. The endpoint
	// and socket on record belong to the dead session. Leaving the peer marked
	// connected would send this fresh probe loop straight into keepalive mode on a
	// path the peer no longer uses -- and because a rejoined peer cannot reach us
	// until WE open its side of the mapping, its own probes would meet a closed
	// door for the whole idle timeout. That is the "disconnect, reconnect, never
	// reconnects again" deadlock.
	ps.connected = false
	ps.transport = ""
	ps.endpoint = nil
	ps.sockIdx = 0
	ps.tier = tierNone
	ps.rtt = 0
	ps.probeSent = [512]probeStamp{}
	ps.lastRefresh = time.Time{}
	ps.mu.Unlock()
	p.mu.Unlock()
	p.wg.Add(1)
	go p.probeLoop(id, stop)
}

// myInfo returns a thread-safe snapshot of our own NAT info.
func (p *Punch) myInfo() NATInfo {
	p.myMu.RLock()
	defer p.myMu.RUnlock()
	return p.My
}

func (p *Punch) myID() protocol.PeerID {
	p.myMu.RLock()
	defer p.myMu.RUnlock()
	return p.MyID
}

// SetMyID updates our local PeerID after signaling reconnects with a new
// session identity while keeping the existing punch engine alive.
func (p *Punch) SetMyID(id protocol.PeerID) {
	p.myMu.Lock()
	p.MyID = id
	p.myMu.Unlock()
}

func sharesLAN(my, peer NATInfo) bool {
	for _, pa := range peer.allPrivateAddrs() {
		for _, ma := range my.allPrivateAddrs() {
			if sameLAN(ma.IP, pa.IP, my.PrivateCIDRs, peer.PrivateCIDRs) {
				return true
			}
		}
	}
	return false
}

// UpdateSelf refreshes our own local/public NAT addresses after a physical
// network change without tearing down existing peers.
func (p *Punch) UpdateSelf(my NATInfo) {
	p.myMu.Lock()
	p.My = my
	p.myMu.Unlock()

	p.mu.Lock()
	list := make([]*peer, 0, len(p.peers))
	for _, ps := range p.peers {
		list = append(list, ps)
	}
	p.mu.Unlock()
	for _, ps := range list {
		ps.mu.Lock()
		if ps.tier == tierLAN && !sharesLAN(my, ps.info) {
			ps.tier = tierNone
		}
		ps.mu.Unlock()
	}
}

// ProbeNow fires an immediate probe toward every peer's known endpoints so a
// freshly restored Wi-Fi/cellular link re-establishes reachability without
// waiting for keepalive or idle timeouts.
func (p *Punch) ProbeNow() {
	p.mu.Lock()
	list := make([]*peer, 0, len(p.peers))
	for _, ps := range p.peers {
		list = append(list, ps)
	}
	p.mu.Unlock()
	for _, ps := range list {
		ps.mu.Lock()
		info := ps.info
		ep := ps.endpoint
		ps.mu.Unlock()
		sent := map[string]bool{}
		probeAddr := func(addr *net.UDPAddr, kind string) {
			if addr == nil || addr.IP == nil || addr.Port <= 0 {
				return
			}
			k := addr.String()
			if sent[k] {
				return
			}
			sent[k] = true
			p.sendProbe(ps, Endpoint{Addr: addr, Kind: kind})
		}
		probeAddr(info.PrivateAddr, "lan")
		for _, extra := range info.ExtraPrivateAddrs {
			probeAddr(extra, "lan")
		}
		probeAddr(info.PublicAddr, "public")
		probeAddr(ep, "public")
	}
}

func sameUDPAddr(a, b *net.UDPAddr) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return a.String() == b.String()
}

// UpdatePeer refreshes what we know about a peer's addressing WITHOUT treating it
// as a new session. It is the anchor-sync path: the same live peer reports that
// its external or private address moved. AddPeer deliberately resets everything, because a
// candidate means the peer newly discovered us; using it for a sync made each
// side tear down a working link and immediately re-announce, which fed back into
// the other side's restart at loop rate.
func (p *Punch) UpdatePeer(id protocol.PeerID, info NATInfo) {
	ps := p.peer(id)
	if ps == nil {
		p.AddPeer(id, info)
		return
	}
	my := p.myInfo()
	ps.mu.Lock()
	prev := ps.info
	connected := ps.connected
	ps.info = info
	moved := !sameUDPAddr(prev.PublicAddr, info.PublicAddr) ||
		!sameUDPAddr(prev.PrivateAddr, info.PrivateAddr)
	if connected && ps.tier == tierLAN && !sharesLAN(my, info) {
		ps.tier = tierNone
	}
	ep := ps.endpoint
	ps.mu.Unlock()
	if !connected {
		if moved {
			p.restartPeer(id)
		}
		return
	}
	sent := map[string]bool{}
	probeAddr := func(addr *net.UDPAddr) {
		if addr == nil || addr.IP == nil || addr.Port <= 0 {
			return
		}
		k := addr.String()
		if sent[k] {
			return
		}
		sent[k] = true
		p.sendProbe(ps, Endpoint{Addr: addr})
	}
	for _, addr := range info.allPrivateAddrs() {
		probeAddr(addr)
	}
	probeAddr(info.PublicAddr)
	probeAddr(ep)
}

// RemovePeer drops a remote peer and stops its probe loop.
func (p *Punch) RemovePeer(id protocol.PeerID) {
	p.mu.Lock()
	ps := p.peers[id]
	delete(p.peers, id)
	if ps != nil {
		ps.mu.Lock()
		if ps.stop != nil {
			close(ps.stop)
			ps.stop = nil
		}
		ps.mu.Unlock()
	}
	p.mu.Unlock()
}

// Start begins the shared read and batch-send loops.
func (p *Punch) Start() {
	if len(p.Conns) == 0 {
		p.Conns = []net.PacketConn{p.Conn}
	}
	for i, conn := range p.Conns {
		p.wg.Add(1)
		go p.readLoop(conn, i)
	}
	if p.IPv6Conn != nil {
		p.wg.Add(1)
		go p.readLoop(p.IPv6Conn, -1)
	}
	p.wg.Add(1)
	go p.sendLoop()
}

func (p *Punch) intervalMs() int {
	if p.Config.ProbeIntervalMs <= 0 {
		return 200
	}
	return p.Config.ProbeIntervalMs
}

func (p *Punch) punchTimeout() time.Duration {
	if p.Config.PunchTimeoutMs <= 0 {
		return 4 * time.Second
	}
	return time.Duration(p.Config.PunchTimeoutMs) * time.Millisecond
}

// escalateMs is how long a soft (cone-classified) plan may run without
// connecting before we re-plan the peer as hard. A few seconds is enough for a
// true cone peer to have connected via its public address, so waiting this long
// before spraying only delays recovery from a misclassification and never
// slows a correctly-classified link.
func (p *Punch) escalateMs() int {
	if p.Config.EscalateAfterMs > 0 {
		return p.Config.EscalateAfterMs
	}
	// Measured on the simulated networks (P2P_PARAMSWEEP=1, 8 trials): against a
	// double-symmetric pair, escalating at 2s completed 8/8 with a 17.9s worst case
	// where 3s managed 6/8 with 23.1s. Earlier escalation costs only traffic that the
	// PPS cap bounds, and a genuinely cone peer is usually connected long before it.
	return 2000
}

// Send delivers a data payload to a connected peer.
func (p *Punch) Send(id protocol.PeerID, data []byte) error {
	ps := p.peer(id)
	if ps == nil {
		return errors.New("punch: unknown peer")
	}
	ps.mu.Lock()
	defer ps.mu.Unlock()
	if !ps.connected || ps.endpoint == nil {
		return errors.New("punch: peer not connected")
	}
	ps.seq++
	pkt := &Packet{Type: PktData, Seq: ps.seq, Src: p.myID(), Dst: id, Payload: data}
	buf := encodePooled(pkt)
	select {
	case p.sendCh <- sendItem{sockIdx: ps.sockIdx, endpoint: ps.endpoint, buf: buf}:
		return nil
	default:
		_, err := p.connFor(ps.sockIdx).WriteTo(buf, ps.endpoint)
		putEncode(buf)
		return err
	}
}

const (
	sendBatchSize     = 64
	sendBatchInterval = time.Millisecond
)

// sendLoop batches outbound UDP datagrams and flushes them with sendmmsg
// (WriteBatch) where supported. This reduces syscall overhead dramatically on
// high-packet-rate paths such as Android TUN bridging.
func (p *Punch) sendLoop() {
	defer p.wg.Done()
	var batchWriter *ipv4.PacketConn
	if uc, ok := p.Conn.(*net.UDPConn); ok {
		batchWriter = ipv4.NewPacketConn(uc)
	}
	msgs := make([]ipv4.Message, 0, sendBatchSize)
	ticker := time.NewTicker(sendBatchInterval)
	defer ticker.Stop()
	for {
		select {
		case <-p.done:
			p.flushBatch(msgs, batchWriter)
			return
		case item := <-p.sendCh:
			if item.sockIdx != 0 {
				_, _ = p.connFor(item.sockIdx).WriteTo(item.buf, item.endpoint)
				putEncode(item.buf)
				continue
			}
			msgs = append(msgs, ipv4.Message{Addr: item.endpoint, Buffers: [][]byte{item.buf}})
		drain:
			for len(msgs) < sendBatchSize {
				select {
				case more := <-p.sendCh:
					if more.sockIdx != 0 {
						_, _ = p.connFor(more.sockIdx).WriteTo(more.buf, more.endpoint)
						putEncode(more.buf)
						continue
					}
					msgs = append(msgs, ipv4.Message{Addr: more.endpoint, Buffers: [][]byte{more.buf}})
				default:
					break drain
				}
			}
			p.flushBatch(msgs, batchWriter)
			msgs = msgs[:0]
		case <-ticker.C:
			if len(msgs) > 0 {
				p.flushBatch(msgs, batchWriter)
				msgs = msgs[:0]
			}
		}
	}
}

func (p *Punch) flushBatch(msgs []ipv4.Message, batchWriter *ipv4.PacketConn) {
	if len(msgs) == 0 {
		return
	}
	if batchWriter != nil {
		if _, err := batchWriter.WriteBatch(msgs, 0); err == nil {
			for _, m := range msgs {
				if len(m.Buffers) > 0 {
					putEncode(m.Buffers[0])
				}
			}
			return
		}
		// WriteBatch is not supported on this platform/conn; fall back to
		// individual writes so packets are not silently dropped.
	}
	for _, m := range msgs {
		if m.Addr != nil && len(m.Buffers) > 0 {
			_, _ = p.Conn.WriteTo(m.Buffers[0], m.Addr)
		}
	}
	for _, m := range msgs {
		if len(m.Buffers) > 0 {
			putEncode(m.Buffers[0])
		}
	}
}

// Connected reports whether the peer has a confirmed endpoint.
func (p *Punch) Connected(id protocol.PeerID) (bool, string) {
	ps := p.peer(id)
	if ps == nil {
		return false, ""
	}
	ps.mu.Lock()
	defer ps.mu.Unlock()
	return ps.connected, ps.transport
}

// SendWireGuard writes an outbound WireGuard datagram to dst through the socket
// that actually punched the peer owning that endpoint, so the frame shares the
// peer's live NAT mapping instead of a different pool socket's unmapped source.
// It falls back to the primary socket when no confirmed peer owns the endpoint:
// a peer still roaming, or an address the tunnel has no punched path for. There
// is no relay to hand it to -- the datagram simply goes out the main socket and
// WireGuard re-drives the handshake if the peer's NAT discards it.
func (p *Punch) SendWireGuard(buf []byte, dst *net.UDPAddr) error {
	if dst == nil {
		return errors.New("punch: nil wireguard destination")
	}
	idx := 0
	target := dst.String()
	p.mu.Lock()
	for _, ps := range p.peers {
		ps.mu.Lock()
		if ps.connected && ps.transport == StatePunched && ps.endpoint != nil &&
			ps.endpoint.String() == target && ps.sockIdx < len(p.Conns) {
			idx = ps.sockIdx
		}
		ps.mu.Unlock()
	}
	p.mu.Unlock()
	if idx >= len(p.Conns) {
		idx = 0
	}
	_, err := p.connFor(idx).WriteTo(buf, dst)
	return err
}

// ackRTT returns the round trip for an ack, but only if it answers a probe we
// sent to the very address the ack came from. An uncorrelated or absurdly old
// ack reports nothing rather than a fabricated number.
func (ps *peer) ackRTT(seq uint16, ua *net.UDPAddr) time.Duration {
	st := ps.probeSent[seq&511]
	if !st.ok || st.seq != seq || st.ep == nil || ua == nil || st.ep.String() != ua.String() {
		return 0
	}
	d := time.Since(st.sent)
	if d <= 0 || d > ackCorrelationWindow {
		return 0
	}
	return d
}

// PeerRoute reports the class of path in use for a peer, the address it is
// carried on, and the last measured round trip. The application shows these so a
// user can tell a LAN session from one that fell back to the public mapping.
func (p *Punch) PeerRoute(id protocol.PeerID) (tier string, endpoint string, rtt time.Duration) {
	ps := p.peer(id)
	if ps == nil {
		return "none", "", 0
	}
	ps.mu.Lock()
	defer ps.mu.Unlock()
	ep := ""
	if ps.endpoint != nil {
		ep = ps.endpoint.String()
	}
	return ps.tier.String(), ep, ps.rtt
}

// connFor resolves a pool index to a socket. -1 is the IPv6 socket when the
// caller attached one; anything out of range falls back to the primary socket
// rather than panicking, because a plan built against a wider pool than this
// engine has must still send something.
func (p *Punch) connFor(idx int) net.PacketConn {
	if idx == -1 {
		if p.IPv6Conn != nil {
			return p.IPv6Conn
		}
		return p.Conn
	}
	if idx < 0 || idx >= len(p.Conns) {
		return p.Conn
	}
	return p.Conns[idx]
}

func (p *Punch) peer(id protocol.PeerID) *peer {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.peers[id]
}

// minPaceSleep is the smallest wait worth a timer. Go's timer granularity on
// Windows is around a millisecond, so sleeping for a sub-millisecond slot costs
// far more time than it saves -- a spray paced one timer per packet runs ~1000x
// slower than its nominal rate, which turned the uncapped simulations into
// deadline failures. Instead the debt accumulates in nextSlot and is paid back in
// chunks, so the ceiling still holds while a rate nobody needs never blocks.
const minPaceSleep = 2 * time.Millisecond

// sendTurn reserves this probe's slot in the engine-wide rate budget and blocks
// until it is due. The ceiling is deliberately shared by all peers: it exists to
// keep the device's own link usable while punching, and a per-peer budget made
// the load grow with the room size instead of staying at the configured cap.
// It reports false when the peer or the engine stopped while waiting, so pacing
// can never turn into a send loop that ignores teardown.
func (p *Punch) sendTurn(stop <-chan struct{}) bool {
	pace := p.slotPace
	if pace <= 0 {
		pace = time.Second / time.Duration(defaultPunchPPS)
	}
	p.sendMu.Lock()
	now := time.Now()
	if p.nextSlot.Before(now) {
		p.nextSlot = now
	}
	slot := p.nextSlot
	p.nextSlot = slot.Add(pace)
	p.sendMu.Unlock()
	if d := time.Until(slot); d > minPaceSleep {
		select {
		case <-p.done:
			return false
		case <-stop:
			return false
		case <-time.After(d):
		}
	}
	return true
}

// probeDeferred reports whether this endpoint's probe is skipped in this round.
//
// Only the plant pool is staggered. A 128-socket plant pool re-sent in full every
// round floods the cellular CGNAT's port quota / anti-flood (measured: pps 3000
// with a full re-send dropped to 1/4 of its hit rate), and UDP mappings live
// 15-60s, so after the first two rounds only a rotating 1/plantStaggerDiv slice
// needs refreshing -- freeing the rate budget for the spray that actually
// collides. That works because each plant endpoint carries its own socket index,
// so (Socket+round)%div walks the whole pool over div rounds.
//
// Every other leg must send every round. block and spray endpoints all sit on
// socket 0, and applying the same condition to them rotates nothing -- it silences
// the entire leg for div-1 rounds out of div. That was the PBA sweep running once
// every eight rounds while the plan still listed all 256 targets.
func probeDeferred(ep Endpoint, round int) bool {
	return round >= 2 && ep.Kind == "plant" &&
		(ep.Socket+round)%plantStaggerDiv != 0
}

// escalateStage reports how far the plan must be hardened for a peer that is still
// not linked after this long.
//
// Stage 1 reclassifies the *peer*, which switches on the spray -- the leg that
// actually collides with its planted mappings -- while still sending from socket 0.
// Stage 2 additionally reclassifies ourselves, which fans the whole plant pool and
// therefore asks the NAT for one new mapping per socket. That fan is the part
// measuredly able to exhaust a home router's session table and a cellular port
// quota, so it waits until the cheap half has had its chance: escalating straight to
// both, two seconds into a room where the two ends simply started a few seconds
// apart, was spending the expensive budget before the cheap one had run.
func escalateStage(elapsed, window time.Duration) int {
	switch {
	case elapsed <= window:
		return 0
	case elapsed <= 3*window:
		return 1
	default:
		return 2
	}
}

// sprayCopies is how many probes to send at each sprayed port. EasyTier sends
// three per destination port (udp/server.rs:853) rather than one: the NAT session
// cost is the same -- the mapping already exists after the first packet -- while
// the chance of one arriving triples. Under a fixed packets-per-second ceiling that
// trade means roughly a third as many *new* destination ports per second, which is
// the quantity a home router's conntrack table actually runs out of.
const sprayCopies = 3

// punchBackoff is the interval between spray rounds while a peer stays unreachable.
// The table is EasyTier's (connectivity/hole_punch/policy.rs:17-33): deepen on a
// round that produced nothing, so a hopeless link costs almost no traffic, and
// reset to the front as soon as anything arrives, so a live exchange is never
// slowed down.
//
// Without this the loop sprays at full rate indefinitely, which is what saturated
// the home router tonight: with the app hunting, ICMP to the server measured 33%
// loss at 932ms average and STUN got no reply at all; stop the app and the same
// link returns to 0% loss at 33ms.
var punchBackoff = []time.Duration{
	time.Second, time.Second, 2 * time.Second, 4 * time.Second, 4 * time.Second,
	8 * time.Second, 8 * time.Second, 16 * time.Second, 64 * time.Second,
}

func punchBackoffFor(deep int) time.Duration {
	if deep < 0 {
		deep = 0
	}
	if deep >= len(punchBackoff) {
		return punchBackoff[len(punchBackoff)-1]
	}
	return punchBackoff[deep]
}

// nextBackoffStep decides the backoff depth for the next round: any inbound packet
// resets it, silence deepens it.
//
// Note this only ever applies while a peer is still unreachable -- as soon as a
// probe is answered the engine marks the link and drops into keepalive, so "the
// peer answered" ends the hunt rather than speeding it back up. The reset matters
// for partial progress: a peer whose acks arrive but whose data path keeps failing
// must not be pushed out to a 64-second cadence.
func nextBackoffStep(deep int, sawInbound bool) int {
	if sawInbound {
		return 0
	}
	return deep + 1
}

// trySymPunch takes the engine-wide right to run a birthday spray.
//
// Only one peer may spray at a time. The quantity a home router or a CGNAT runs
// out of first is *new mappings per second*, not bandwidth, and two peers spraying
// in parallel double it while each individual round still looks unhurried -- the
// shared packets-per-second budget added tonight does not fix that, it only splits
// the same overload in two. A peer that cannot take the lock skips its round
// instead of queueing, exactly as EasyTier returns busy_signal_error on a failed
// try_lock (udp/server.rs:306-332).
func (p *Punch) trySymPunch() (func(), bool) {
	if !p.symPunchMu.TryLock() {
		return nil, false
	}
	return p.symPunchMu.Unlock, true
}

// probeLoop probes all targets for one peer until connected or the peer's
// generation is replaced/removed.
func (p *Punch) probeLoop(id protocol.PeerID, stop <-chan struct{}) {
	defer p.wg.Done()
	ps := p.peer(id)
	if ps == nil {
		return
	}
	ps.mu.Lock()
	info := ps.info
	ps.mu.Unlock()

	cfg := p.Config

	// Pure P2P: there is no relay fallback, so every peer gets the full direct
	// attempt. canSpray (an active socket pool) enables the step-aligned and
	// n4 block legs; the multi-IP spray leg runs regardless of pool size, so a
	// destination-rotating CGNAT is still attacked even with a single socket.
	planMy := p.myInfo()
	targets := planTargets(planMy, info, cfg, 0)
	var punchEps []Endpoint
	spraying := false
	for i := range targets {
		if targets[i].Kind == "spray" {
			spraying = true
		}
		punchEps = append(punchEps, targets[i])
	}

	interval := time.Duration(p.intervalMs()) * time.Millisecond

	// Verbose flow log: the punching plan for this peer. The spray window is
	// thousands of endpoints; collapse it to one line so the plan is readable.
	p.logf("peer %s (nat=%s): my private=%s peer private=%s", id.String()[:8], info.Type, planMy.PrivateAddr, info.PrivateAddr)
	p.logf("peer %s (nat=%s): punching plan", id.String()[:8], info.Type)
	sprayPorts := 0
	var sprayIP net.IP
	for _, ep := range punchEps {
		if ep.Kind == "spray" {
			sprayPorts++
			if sprayIP == nil {
				sprayIP = ep.Addr.IP
			}
			continue
		}
		p.logf("  target kind=%s %s", ep.Kind, ep.Addr)
	}
	if sprayPorts > 0 {
		p.logf("  target kind=spray %d random ports at %s (re-rolled each round)", sprayPorts, sprayIP)
	}
	start := time.Now()
	lastAnnounce := time.Time{}
	round := 0
	// deep indexes punchBackoff: how many consecutive spray rounds produced no
	// inbound packet at all.
	deep := 0
	// Fail-safe escalation. A cellular symmetric NAT is flakily classified as
	// cone on real networks (the second-destination probe sometimes repeats the
	// mapping), and a "cone" verdict gives the peer only a single public probe
	// that never re-rolls -- so a misclassification permanently strands the
	// link. If a soft (non-spraying) plan has not connected within
	// escalateAfter, re-plan the peer as hard (plant+spray). This is additive:
	// a genuinely-cone peer would already be connected by now, so escalating it
	// costs only a little extra traffic and recovers the misdetected case.
	// stage is how far the plan has been hardened; see escalateStage. A soft
	// (cone-classified) plan that has not connected within escalateAfter re-plans
	// the peer as hard, and if that still has not worked by three times the window
	// it re-plans ourselves too.
	stage := 0
	escalateAfter := time.Duration(p.escalateMs()) * time.Millisecond
	// planInfo is the peer info the plan is built from; escalation switches it
	// from the (possibly misclassified) reported type to hard so every later
	// re-roll keeps the aggressive plan instead of reverting to the soft one.
	planInfo := info
	// planMy mirrors planInfo for our OWN side. A symmetric host can also be
	// flakily misdetected as cone, and then it never PLANTS (fans its socket
	// pool), leaving the peer a single external port to hit. Escalation forces
	// our own type hard too, so the full plant+spray birthday attack runs and
	// self-misdetection is recovered.
	// (Initialized above from p.myInfo().)
	// Probe rate ceiling. A wide CGNAT spray is tens of thousands of targets a
	// round; blasting them as fast as the loop allows saturates the host NIC and
	// overflows the router's NAT conntrack table, which takes the entire network
	// offline. Pace the sweep instead -- EasyTier-class punching lands within
	// seconds at a couple thousand packets/s, so a cap costs nothing real. The
	// budget itself lives on the Puncher so it is shared with every other peer.
	// maxTier is the best path this plan can reach; confirmedAt starts the bounded
	// window in which an already-connected peer keeps probing better paths.
	maxTier := maxPlannedTier(punchEps)
	var confirmedAt time.Time
	for {
		if p.stopped() {
			return
		}
		select {
		case <-stop:
			return
		default:
		}
		connected, transport := p.Connected(id)
		upgrading := false
		var upgradeEps []Endpoint
		if connected && transport == StatePunched {
			cur := routeTier(tierNone)
			if ps := p.peer(id); ps != nil {
				ps.mu.Lock()
				cur = ps.tier
				ps.mu.Unlock()
			}
			if cur < maxTier {
				if confirmedAt.IsZero() {
					confirmedAt = time.Now()
				}
				if time.Since(confirmedAt) < upgradeProbeWindow {
					upgradeEps = filterHigherTierEndpoints(punchEps, cur)
					upgrading = len(upgradeEps) > 0
				}
			}
			if !upgrading {
				p.keepaliveLoop(id, stop)
				return
			}
		}
		// Only an unlinked peer escalates. This check sits after the connected
		// branch, and a connected peer inside its upgrade window falls through here
		// every round -- without this guard it logged a false "not connected",
		// re-planned a plan it was not using, and raised maxTier mid-upgrade.
		if !connected {
			if s := escalateStage(time.Since(start), escalateAfter); s > stage {
				stage = s
				planInfo.Type = stun.NatSymmetric
				// lan+public 已经试够了：此后才允许宽喷（同出口限制见 planTargets）。
				planInfo.Escalated = true
				if stage >= 2 {
					planMy.Type = stun.NatSymmetric
				}
				nt := planTargets(planMy, planInfo, cfg, round)
				replanned := punchEps[:0]
				for i := range nt {
					if nt[i].Kind == "spray" {
						spraying = true
					}
					replanned = append(replanned, nt[i])
				}
				punchEps = replanned
				maxTier = maxPlannedTier(punchEps)
				if stage == 1 {
					p.logf("peer %s: not connected after %s, escalating the peer to hard spray (plant pool held back)", id.String()[:8], escalateAfter)
				} else {
					p.logf("peer %s: still not connected after %s, also treating ourselves as hard and fanning the plant pool", id.String()[:8], 3*escalateAfter)
				}
			}
		}
		wait := interval
		if spraying && round > 0 {
			// Re-roll the spray window each round. A fixed random subset can
			// miss the peer's planted mapping ports forever; new ports every
			// round grow coverage until a collision lands.
			nt := planTargets(planMy, planInfo, cfg, round)
			replanned := punchEps[:0]
			replanned = append(replanned, nt...)
			punchEps = replanned
			maxTier = maxPlannedTier(punchEps)
		}
		eps := punchEps
		if upgrading {
			// Only the better paths, and more often than the full sweep, so an
			// opening window on the peer's side is noticed within a round trip.
			eps = upgradeEps
			if wait > upgradeProbeInterval {
				wait = upgradeProbeInterval
			}
		}
		// One spray at a time across the engine's peers; a peer that loses the race
		// skips this round rather than adding its mapping requests on top.
		var release func()
		sendRound := true
		if spraying && !upgrading {
			rel, ok := p.trySymPunch()
			if !ok {
				sendRound = false
			} else {
				release = rel
			}
		}
		cur := p.peer(id)
		cur.mu.Lock()
		sawBefore := cur.lastSeen
		cur.mu.Unlock()

		if sendRound {
			for _, ep := range eps {
				if p.stopped() {
					return
				}
				select {
				case <-stop:
					return
				default:
				}
				// Staggered plant refresh -- see probeDeferred.
				if probeDeferred(ep, round) {
					continue
				}
				copies := 1
				if ep.Kind == "spray" {
					copies = sprayCopies
				}
				for c := 0; c < copies; c++ {
					// Rate-limit the sweep: take this probe's slot in the engine-wide
					// budget, so peers probing at the same time split one ceiling
					// instead of each running at full rate.
					if !p.sendTurn(stop) {
						if release != nil {
							release()
						}
						return
					}
					p.sendProbe(ps, ep)
				}
			}
		}
		if release != nil {
			release()
		}

		// Deepen the backoff only when the round proved the link is silent. Any
		// inbound packet resets it, so a peer that is answering keeps being probed
		// at full speed.
		if spraying {
			if fixed := cfg.ProbeBackoffMs; fixed > 0 {
				// Simulations have no router to protect; they pin the interval and
				// keep the backoff out of the measurement.
				wait = time.Duration(fixed) * time.Millisecond
			} else {
				cur = p.peer(id)
				cur.mu.Lock()
				sawAfter := cur.lastSeen
				cur.mu.Unlock()
				deep = nextBackoffStep(deep, sawAfter.After(sawBefore))
				if d := punchBackoffFor(deep); d > wait {
					wait = d
				}
			}
		}
		round++
		// periodic activity heartbeat
		if !connected && p.OnRefreshNeeded != nil {
			ps := p.peer(id)
			ps.mu.Lock()
			due := time.Since(ps.lastRefresh) >= refreshAnchorEvery
			if due {
				ps.lastRefresh = time.Now()
			}
			ps.mu.Unlock()
			if due {
				go p.OnRefreshNeeded(id)
			}
		}

		if time.Since(lastAnnounce) > 2*time.Second {
			lastAnnounce = time.Now()
			if connected {
				// A linked peer keeps probing for a better tier during the upgrade
				// window. Calling that "still probing" reads like a failure on a
				// link that is already carrying traffic.
				p.logf("peer %s: probing %d better path(s) (round %d)", id.String()[:8], len(eps), round)
			} else {
				p.logf("peer %s: still probing %d target(s) (round %d)", id.String()[:8], len(eps), round)
			}
		}
		select {
		case <-p.done:
			return
		case <-stop:
			return
		case <-time.After(wait):
		}
	}
}

// keepaliveLoop maintains an established peer's NAT mapping. It sends a
// lightweight ack addressed to that peer on the confirmed endpoint until the
// peer is removed or the engine stops. The non-zero dst matters: readLoop ignores
// a frame addressed to somebody else, so another room member that happens to
// receive this keepalive cannot mistake it for proof of its own link.
func (p *Punch) keepaliveLoop(id protocol.PeerID, stop <-chan struct{}) {
	ticker := time.NewTicker(keepaliveInterval)
	defer ticker.Stop()
	for {
		select {
		case <-p.done:
			return
		case <-stop:
			return
		case <-ticker.C:
		}
		ps := p.peer(id)
		if ps == nil {
			return
		}
		ps.mu.Lock()
		if !ps.connected {
			ps.mu.Unlock()
			return
		}
		if time.Since(ps.lastSeen) > peerIdleTimeout {
			ps.connected = false
			ps.transport = ""
			ps.mu.Unlock()
			p.logf("peer %s: idle for %s, restarting hole punch", id.String()[:8], peerIdleTimeout)
			p.restartPeer(id)
			return
		}
		ps.mu.Unlock()
		if !p.keepAliveOnce(id) {
			return
		}
	}
}

// keepAliveOnce sends the one lightweight ack that maintains a connected
// peer's NAT mapping on its confirmed endpoint. The non-zero dst keeps another
// room member from consuming the keepalive as its own link proof (see
// keepaliveLoop). It returns false when the peer is gone or is no longer
// connected.
func (p *Punch) keepAliveOnce(id protocol.PeerID) bool {
	ps := p.peer(id)
	if ps == nil {
		return false
	}
	ps.mu.Lock()
	if !ps.connected || ps.endpoint == nil {
		ps.mu.Unlock()
		return false
	}
	endpoint := ps.endpoint
	sockIdx := ps.sockIdx
	ps.seq++
	seq := ps.seq
	ps.mu.Unlock()
	pkt := &Packet{Type: PktAck, Seq: seq, Src: p.myID(), Dst: id}
	buf := encodePooled(pkt)
	p.connFor(sockIdx).WriteTo(buf, endpoint)
	putEncode(buf)
	return true
}

// restartPeer stops the current probe/keepalive generation for a peer and
// starts a fresh probe loop with the latest NAT info. Used after a connected
// peer goes idle for too long.
func (p *Punch) restartPeer(id protocol.PeerID) {
	p.mu.Lock()
	ps := p.peers[id]
	if ps == nil {
		p.mu.Unlock()
		return
	}
	ps.mu.Lock()
	if ps.stop != nil {
		close(ps.stop)
	}
	ps.stop = make(chan struct{})
	stop := ps.stop
	ps.mu.Unlock()
	p.mu.Unlock()
	p.wg.Add(1)
	go p.probeLoop(id, stop)
}

func (p *Punch) sendProbe(ps *peer, ep Endpoint) {
	ps.mu.Lock()
	ps.seq++
	seq := ps.seq
	// Remember when and where this sequence left, so the answer can be timed.
	ps.probeSent[seq&511] = probeStamp{seq: seq, sent: time.Now(), ep: ep.Addr, ok: true}
	ps.mu.Unlock()
	pkt := &Packet{Type: PktProbe, Seq: seq, Src: p.myID(), Dst: protocol.PeerID{}, Payload: nil}
	buf := encodePooled(pkt)
	// A target planned against a wider pool than this engine has -- an AddPeer
	// that raced a pool swap -- still has to reach the peer on some socket, and
	// indexing past the end would take the whole process down.
	idx := ep.Socket
	if idx >= len(p.Conns) {
		idx = 0
	}
	p.connFor(idx).WriteTo(buf, ep.Addr)
	putEncode(buf)
}

func (p *Punch) readLoop(conn net.PacketConn, sockIdx int) {
	defer p.wg.Done()
	bufs := make([][]byte, readBatchSize)
	for i := range bufs {
		bufs[i] = make([]byte, 65536)
	}
	for {
		batches, err := readBatch(conn, bufs)
		if err != nil {
			return
		}
		for _, bp := range batches {
			if IsWireGuard(bp.data) {
				if sink := p.wgHook.Load(); sink != nil {
					if ua, ok := bp.src.(*net.UDPAddr); ok {
						(*sink)(bp.data, ua)
					}
				}
				continue
			}
			if stun.IsSTUN(bp.data) {
				// Neither a punch frame nor WireGuard: the answer to a mapping
				// refresh the SDK issued on this same socket.
				if sink := p.stunHook.Load(); sink != nil {
					(*sink)(bp.data)
				}
				continue
			}
			pkt, err := Decode(bp.data)
			if err != nil {
				continue
			}
			switch pkt.Type {
			case PktProbe, PktProbe2, PktAck, PktData:
				myID := p.myID()
				if pkt.Dst != myID && pkt.Dst != (protocol.PeerID{}) {
					continue
				}
			}
			p.handle(pkt, bp.src, sockIdx)
		}
	}
}

func (p *Punch) handle(pkt *Packet, src net.Addr, sockIdx int) {
	ua, _ := src.(*net.UDPAddr)

	ps := p.peer(pkt.Src)
	if ps == nil {
		return
	}
	// Liveness is proven only by traffic that needs a working path in both
	// directions. Our keepalives are PktAck, so a healthy peer refreshes this
	// clock on its own; a peer whose packets only reach us one way does not, and
	// that is exactly the half-open route the idle restart exists to recover.
	// Refreshing it on any inbound packet made a stale endpoint look alive for
	// ever, which is how a reconnect stayed unreachable.
	ps.mu.Lock()
	switch pkt.Type {
	case PktProbe, PktProbe2:
		first, upgraded := ps.note(p, ua, sockIdx, 0)
		transport, tier := ps.transport, ps.tier
		ps.mu.Unlock()
		if first || upgraded {
			p.logf("peer %s: <- probe from %s -> connected via %s[%s] (socket %d)", pkt.Src.String()[:8], ua, transport, tier, sockIdx)
		}
		ack := &Packet{Type: PktAck, Seq: pkt.Seq, Src: p.myID(), Dst: pkt.Src}
		buf := encodePooled(ack)
		p.connFor(sockIdx).WriteTo(buf, ua)
		putEncode(buf)
		p.report(ps, pkt.Src)
		return
	case PktAck:
		ps.lastSeen = time.Now()
		first, upgraded := ps.note(p, ua, sockIdx, ps.ackRTT(pkt.Seq, ua))
		transport, tier, rtt := ps.transport, ps.tier, ps.rtt
		ps.mu.Unlock()
		if first || upgraded {
			p.logf("peer %s: <- ack from %s -> %s[%s] (socket %d, rtt=%s)", pkt.Src.String()[:8], ua, transport, tier, sockIdx, rtt.Round(time.Millisecond))
		}
		p.report(ps, pkt.Src)
		return
	case PktData:
		ps.lastSeen = time.Now()
		first, upgraded := ps.note(p, ua, sockIdx, 0)
		ps.mu.Unlock()
		if first || upgraded {
			p.report(ps, pkt.Src)
		}
		if p.OnData != nil {
			p.OnData(pkt.Src, pkt)
		}
	}
}

// note records the endpoint and socket a peer's packet arrived from and labels
// the link.
//
// A direct path, once confirmed, is never replaced by a worse one. Keepalives and
// acks also arrive on the public mapping and on pool sockets that were only ever
// a probe path, so letting any inbound packet rewrite the endpoint would pull a
// LAN or gateway-mapped link back onto the slow path every few seconds. There is
// no relay path in this engine to be pulled back to. Caller must hold ps.mu.
func (ps *peer) note(p *Punch, ua *net.UDPAddr, sockIdx int, sampleRTT time.Duration) (first, upgraded bool) {
	first = !ps.connected
	if ua == nil {
		return first, false
	}
	my := p.myInfo()
	if isMeshAddress(my, ua.IP) {
		// Never adopt a source from inside our own room subnet. It is an echo of
		// traffic our TUN already sent, so aiming the data path at it means
		// writing into the tunnel that produced it -- and the "tiers only upgrade"
		// rule below would then keep that dead route for the rest of the session.
		return first, false
	}
	newTier := classifyPacketTier(my, ps.info, p.Config, ua, sockIdx)
	// A route never downgrades. Once a LAN or gateway-mapped path is confirmed, a
	// straggler on the public mapping must not become the data path again.
	if ps.connected && newTier < ps.tier {
		return false, false
	}
	// Whether this packet came in on the path we already use decides if a previous
	// measurement may be kept, but it must not skip the state below: keepalive
	// clears connected without clearing the endpoint, and an answer that then
	// arrives on that same endpoint has to bring the link back up.
	sameAddr := ps.endpoint != nil && ps.sockIdx == sockIdx && ps.endpoint.String() == ua.String()
	was := ps.transport
	prevTier := ps.tier
	ps.endpoint = ua
	ps.sockIdx = sockIdx
	ps.tier = newTier
	ps.transport = StatePunched
	ps.connected = true
	if sampleRTT > 0 {
		ps.rtt = sampleRTT
	} else if !sameAddr {
		// The address changed and nothing on this packet measured the new one, so
		// the old timing belongs to the address before it. A plain probe on the
		// same path carries no sample either, and must not erase what we know.
		ps.rtt = 0
	}
	// Pure P2P: any inbound packet from the peer confirms the direct punched
	// endpoint. "upgraded" marks the first punched link and each move to a better
	// class of path, both of which the caller reports as a path change.
	upgraded = was != StatePunched || newTier > prevTier
	return first, upgraded
}

func (p *Punch) report(ps *peer, id protocol.PeerID) {
	if p.OnState == nil {
		return
	}
	ps.mu.Lock()
	t := ps.transport
	endpoint := ""
	if ps.endpoint != nil {
		endpoint = ps.endpoint.String()
	}
	ps.mu.Unlock()
	p.OnState(id, t, endpoint)
}

func (p *Punch) stopped() bool {
	select {
	case <-p.done:
		return true
	default:
		return false
	}
}

// Stop halts all loops and releases the engine.
func (p *Punch) Stop() {
	p.once.Do(func() {
		close(p.done)
		p.wg.Wait()
	})
}
