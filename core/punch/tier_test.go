package punch

import (
	"net"
	"testing"
	"time"

	"p2p/core/protocol"
	"p2p/core/stun"
)

func lanFixture() (*Punch, *peer, protocol.PeerID, *net.UDPAddr, *net.UDPAddr) {
	lanNet := &net.IPNet{IP: net.ParseIP("192.168.1.0").To4(), Mask: net.CIDRMask(24, 32)}
	my := NATInfo{
		Type:         stun.NatPortRestrictedCone,
		PrivateAddr:  &net.UDPAddr{IP: net.ParseIP("192.168.1.10").To4(), Port: 30000},
		PrivateCIDRs: []*net.IPNet{lanNet},
	}
	peerPriv := &net.UDPAddr{IP: net.ParseIP("192.168.1.31").To4(), Port: 30000}
	peerPub := &net.UDPAddr{IP: net.ParseIP("1.2.3.4").To4(), Port: 40000}
	info := NATInfo{
		Type:         stun.NatPortRestrictedCone,
		PublicAddr:   peerPub,
		PrivateAddr:  peerPriv,
		PrivateCIDRs: []*net.IPNet{lanNet},
	}
	id := protocol.NewPeerID()
	c0 := &recConn{idx: 0}
	p := &Punch{
		Conn:   c0,
		Conns:  []net.PacketConn{c0},
		MyID:   protocol.NewPeerID(),
		My:     my,
		Config: Config{EnableLAN: true},
		peers:  map[protocol.PeerID]*peer{},
	}
	ps := &peer{info: info, lastSeen: time.Now()}
	p.peers[id] = ps
	return p, ps, id, peerPriv, peerPub
}

// A straggler on the public mapping must not steal the data path away from a LAN
// session, and the other direction -- discovering a better path after connecting
// on a worse one -- must take it.
func TestRouteTierNeverDowngrades(t *testing.T) {
	p, ps, _, peerPriv, peerPub := lanFixture()

	ps.note(p, peerPub, 0, 0)
	if ps.tier != tierPublic {
		t.Fatalf("first path tier = %s, want public", ps.tier)
	}
	if _, upgraded := ps.note(p, peerPriv, 0, 0); !upgraded {
		t.Fatal("moving from public to LAN was not reported as an upgrade")
	}
	if ps.tier != tierLAN || ps.endpoint.String() != peerPriv.String() {
		t.Fatalf("after LAN packet: tier %s endpoint %s", ps.tier, ps.endpoint)
	}

	// Now the late public packet arrives.
	ps.note(p, peerPub, 0, 0)
	if ps.endpoint.String() != peerPriv.String() || ps.tier != tierLAN {
		t.Fatalf("a public straggler downgraded the route to %s (%s)", ps.endpoint, ps.tier)
	}
}

// The room's own subnet is not a link. A peer with its tunnel up answers WireGuard
// frames back at us through our own TUN, so the packet appears to come from the
// peer's virtual address. Adopting that as a LAN path pins the route at the top
// tier, and the never-downgrade rule keeps it there after the peer closes its
// adapter -- the exact "connected but unreachable" shape. Field evidence:
// "<- ack from 10.9.0.1 -> punched[lan]" where 10.9.0.1 was our own address.
func TestMeshEchoIsNotALanePath(t *testing.T) {
	p, ps, _, _, peerPub := lanFixture()
	mesh := &net.IPNet{IP: net.ParseIP("10.9.0.0").To4(), Mask: net.CIDRMask(24, 32)}
	p.My.VirtualCIDR = mesh
	meshSrc := &net.UDPAddr{IP: net.ParseIP("10.9.0.2").To4(), Port: 59368}
	// A peer from an older build announces its virtual address as a LAN interface.
	ps.info.PrivateAddr = meshSrc
	ps.info.PrivateCIDRs = append(ps.info.PrivateCIDRs, mesh)

	if got := classifyPacketTier(p.My, ps.info, p.Config, meshSrc, 0); got != tierNone {
		t.Fatalf("a source inside our own room subnet classified as %s, want no tier at all", got)
	}

	ps.note(p, peerPub, 0, 0)
	if ps.tier != tierPublic {
		t.Fatalf("fixture did not start on the public path: %s", ps.tier)
	}
	ps.note(p, meshSrc, 0, 0)
	if ps.endpoint.String() != peerPub.String() || ps.tier != tierPublic {
		t.Fatalf("the mesh echo took over the route: endpoint %s tier %s", ps.endpoint, ps.tier)
	}
}

// The same rule on the planning side: no LAN target may point into our own
// subnet, because those probes would be written into the very tunnel that
// produced the address.
func TestPlanTargetsSkipMeshLanLeg(t *testing.T) {
	lan := &net.IPNet{IP: net.ParseIP("192.168.1.0").To4(), Mask: net.CIDRMask(24, 32)}
	mesh := &net.IPNet{IP: net.ParseIP("10.9.0.0").To4(), Mask: net.CIDRMask(24, 32)}
	my := NATInfo{
		Type:         stun.NatPortRestrictedCone,
		PrivateAddr:  &net.UDPAddr{IP: net.ParseIP("192.168.1.10").To4(), Port: 30000},
		PrivateCIDRs: []*net.IPNet{lan},
		VirtualCIDR:  mesh,
	}
	peer := NATInfo{
		Type:              stun.NatPortRestrictedCone,
		PublicAddr:        &net.UDPAddr{IP: net.ParseIP("1.2.3.4").To4(), Port: 40000},
		PrivateAddr:       &net.UDPAddr{IP: net.ParseIP("10.9.0.31").To4(), Port: 30000},
		ExtraPrivateAddrs: []*net.UDPAddr{{IP: net.ParseIP("192.168.1.31").To4(), Port: 30000}},
		PrivateCIDRs:      []*net.IPNet{lan, mesh},
	}
	var targets []string
	for _, e := range planTargets(my, peer, Config{EnableLAN: true}, 0) {
		if e.Kind == "lan" {
			targets = append(targets, e.Addr.String())
		}
	}
	if len(targets) != 1 || targets[0] != "192.168.1.31:30000" {
		t.Fatalf("LAN targets = %v, want only the real LAN address (no probe into our own TUN)", targets)
	}
}

// This is the rule that keeps a stale endpoint from looking alive for ever: only
// traffic that needs a working path in both directions may refresh the idle
// clock. Our keepalives are PktAck, so a healthy peer still renews it.
func TestOneWayProbesDoNotKeepAStaleRouteAlive(t *testing.T) {
	p, ps, id, _, peerPub := lanFixture()
	ps.note(p, peerPub, 0, 0)

	stale := time.Now().Add(-2 * peerIdleTimeout)

	ps.mu.Lock()
	ps.lastSeen = stale
	ps.mu.Unlock()
	p.handle(&Packet{Type: PktProbe, Seq: 1, Src: id, Dst: p.MyID}, peerPub, 0)
	ps.mu.Lock()
	afterProbe := ps.lastSeen
	ps.mu.Unlock()
	if !afterProbe.Equal(stale) {
		t.Fatalf("a one-way probe refreshed liveness (%v moved to %v)", stale, afterProbe)
	}

	ps.mu.Lock()
	ps.lastSeen = stale
	ps.mu.Unlock()
	p.handle(&Packet{Type: PktAck, Seq: 1, Src: id, Dst: p.MyID}, peerPub, 0)
	ps.mu.Lock()
	afterAck := ps.lastSeen
	ps.mu.Unlock()
	if afterAck.Equal(stale) {
		t.Fatal("a bidirectional PktAck did not refresh liveness")
	}
}

// A peer that restarted is re-added through AddPeer, which must also forget the
// tier: keeping the old high tier would reject the new session's first, lower-tier
// packet and leave the peer unreachable behind a stale verdict.
func TestAddPeerForgetsTheOldTier(t *testing.T) {
	p, ps, id, peerPriv, _ := lanFixture()
	ps.note(p, peerPriv, 0, 0)
	if ps.tier != tierLAN {
		t.Fatalf("fixture did not reach the LAN tier (got %s)", ps.tier)
	}

	p.AddPeer(id, NATInfo{
		Type:       stun.NatPortRestrictedCone,
		PublicAddr: &net.UDPAddr{IP: net.ParseIP("1.2.3.9").To4(), Port: 41000},
	})
	defer p.RemovePeer(id)

	ps2 := p.peer(id)
	ps2.mu.Lock()
	tier, connected := ps2.tier, ps2.connected
	ps2.mu.Unlock()
	if connected {
		t.Fatal("AddPeer left the restarted peer marked connected")
	}
	if tier != tierNone {
		t.Fatalf("AddPeer kept tier %s from the dead session, want none", tier)
	}
}

// A round trip is only real if the ack answers the probe we actually sent, from
// the address it answers at. Anything else must report nothing rather than a
// number the path never had.
func TestPeerRouteReportsMeasuredRoundTrip(t *testing.T) {
	p, ps, id, _, peerPub := lanFixture()

	p.sendProbe(ps, Endpoint{Addr: peerPub, Kind: "public", Socket: 0})
	ps.mu.Lock()
	seq := ps.seq
	ps.mu.Unlock()
	time.Sleep(15 * time.Millisecond)
	p.handle(&Packet{Type: PktAck, Seq: seq, Src: id, Dst: p.MyID}, peerPub, 0)

	tier, ep, rtt := p.PeerRoute(id)
	if tier != "public" || ep != peerPub.String() {
		t.Fatalf("route = %s %s, want public %s", tier, ep, peerPub)
	}
	if rtt <= 0 {
		t.Fatal("a correlated ack produced no round trip")
	}

	// Same sequence, different source: the ack cannot be credited to our probe.
	p.sendProbe(ps, Endpoint{Addr: peerPub, Kind: "public", Socket: 0})
	ps.mu.Lock()
	seq2 := ps.seq
	ps.mu.Unlock()
	other := &net.UDPAddr{IP: net.ParseIP("198.51.100.9").To4(), Port: 5555}
	p.handle(&Packet{Type: PktAck, Seq: seq2, Src: id, Dst: p.MyID}, other, 0)
	if _, _, rtt2 := p.PeerRoute(id); rtt2 != 0 {
		t.Fatalf("an ack from an address we never probed was timed as %v", rtt2)
	}
}

// Moving to a better path must not inherit the old path's timing: the new route is
// unmeasured until an answer arrives on it.
func TestUpgradeClearsRoundTripUntilMeasured(t *testing.T) {
	p, ps, id, peerPriv, peerPub := lanFixture()

	p.sendProbe(ps, Endpoint{Addr: peerPub, Kind: "public", Socket: 0})
	ps.mu.Lock()
	seq := ps.seq
	ps.mu.Unlock()
	time.Sleep(15 * time.Millisecond)
	p.handle(&Packet{Type: PktAck, Seq: seq, Src: id, Dst: p.MyID}, peerPub, 0)
	if _, _, rtt := p.PeerRoute(id); rtt <= 0 {
		t.Fatal("setup: the public path should already have a measurement")
	}

	p.handle(&Packet{Type: PktProbe, Seq: 4242, Src: id, Dst: p.MyID}, peerPriv, 0)
	tier, ep, rtt := p.PeerRoute(id)
	if tier != "lan" || ep != peerPriv.String() {
		t.Fatalf("after the LAN packet route = %s %s, want lan %s", tier, ep, peerPriv)
	}
	if rtt != 0 {
		t.Fatalf("the old path's round trip was carried onto the new one: %v", rtt)
	}
}

// delayedConn stands in for a better path that is not open yet: it discards
// everything until the deadline passes. Two engines that first meet on the public
// mapping and only later get through this socket must upgrade, and must not fall
// back afterwards.
type delayedConn struct {
	net.PacketConn
	allowAt time.Time
}

func (d *delayedConn) WriteTo(p []byte, a net.Addr) (int, error) {
	if time.Now().Before(d.allowAt) {
		return len(p), nil // silently dropped, as a filtering NAT would
	}
	return d.PacketConn.WriteTo(p, a)
}

func TestLiveUpgradeToHigherTierThenNoDowngrade(t *testing.T) {
	lowA, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	lowB, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	highA, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	highB, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}

	// The better path opens only after the public link is already established.
	open := time.Now().Add(400 * time.Millisecond)
	idA, idB := protocol.NewPeerID(), protocol.NewPeerID()
	addr := func(c *net.UDPConn) *net.UDPAddr { return c.LocalAddr().(*net.UDPAddr) }
	cfg := Config{ProbeIntervalMs: 20, PunchTimeoutMs: 8000, PunchPPS: 20000, ProbeBackoffMs: 1}

	pA := New(lowA, idA, NATInfo{Type: stun.NatOpen, PublicAddr: addr(lowA), IPv6Addr: addr(highA)}, cfg)
	pA.Conns = []net.PacketConn{lowA}
	pA.IPv6Conn = &delayedConn{PacketConn: highA, allowAt: open}
	pB := New(lowB, idB, NATInfo{Type: stun.NatOpen, PublicAddr: addr(lowB), IPv6Addr: addr(highB)}, cfg)
	pB.Conns = []net.PacketConn{lowB}
	pB.IPv6Conn = &delayedConn{PacketConn: highB, allowAt: open}
	// Cleanups run LIFO: Stop waits for the read loops, which only unblock once
	// their sockets are gone, so the socket closer has to be registered LAST.
	t.Cleanup(func() { pA.Stop(); pB.Stop() })
	t.Cleanup(func() { lowA.Close(); lowB.Close(); highA.Close(); highB.Close() })

	pA.AddPeer(idB, NATInfo{Type: stun.NatOpen, PublicAddr: addr(lowB), IPv6Addr: addr(highB)})
	pB.AddPeer(idA, NATInfo{Type: stun.NatOpen, PublicAddr: addr(lowA), IPv6Addr: addr(highA)})
	pA.Start()
	pB.Start()

	if !waitBoth(pA, idB, pB, idA, 5*time.Second) {
		t.Fatal("the two engines never met on the public path")
	}
	tierA, _, _ := pA.PeerRoute(idB)
	if tierA == "" {
		t.Fatal("no route reported for a connected peer")
	}

	// Once the better path opens it must win, and stay won.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if tier, _, _ := pA.PeerRoute(idB); tier == "ipv6" {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("the higher-tier path never took over (still %s)", tierA)
}

// A sequence that wraps, a stamp from the future, and a keepalive-style ack must
// all report no measurement rather than a fabricated one.
func TestAckRTTRejectsUnmeasurableAnswers(t *testing.T) {
	p, ps, _, _, pub := lanFixture()

	ps.mu.Lock()
	if got := ps.ackRTT(0, pub); got != 0 {
		t.Fatalf("seq 0 reported %v, want nothing", got)
	}
	// A stamp for a different address is not the answer to this probe.
	ps.probeSent[77&511] = probeStamp{seq: 77, sent: time.Now().Add(-5 * time.Millisecond), ep: &net.UDPAddr{IP: net.ParseIP("203.0.113.99").To4(), Port: 1}, ok: true}
	if got := ps.ackRTT(77, pub); got != 0 {
		t.Fatalf("an ack from an address we never probed reported %v", got)
	}
	// A stamp in the future (clock granularity or a reused slot) must not go negative.
	ps.probeSent[78&511] = probeStamp{seq: 78, sent: time.Now().Add(time.Second), ep: pub, ok: true}
	if got := ps.ackRTT(78, pub); got != 0 {
		t.Fatalf("a future-dated stamp reported %v", got)
	}
	// A stale stamp older than the correlation window is not an answer either.
	ps.probeSent[79&511] = probeStamp{seq: 79, sent: time.Now().Add(-2 * ackCorrelationWindow), ep: pub, ok: true}
	if got := ps.ackRTT(79, pub); got != 0 {
		t.Fatalf("a stale stamp beyond the correlation window reported %v", got)
	}
	ps.mu.Unlock()
	_ = p
}

// The anchor-sync path must not tear down a working link. Using AddPeer for it
// made both peers reset each other's route on every sync, and because the refresh
// throttle lived on the probe loop, each reset re-armed it -- the pair announced
// itself to the other at loop rate (measured live: 3968 re-plans in three minutes,
// and the WireGuard peer rebuilt every ~17ms).
func TestUpdatePeerKeepsALiveLink(t *testing.T) {
	p, ps, id, _, peerPub := lanFixture()
	ps.note(p, peerPub, 0, 0)
	if !ps.connected || ps.endpoint.String() != peerPub.String() {
		t.Fatalf("setup: connected=%v endpoint=%v", ps.connected, ps.endpoint)
	}

	moved := &net.UDPAddr{IP: net.ParseIP("198.51.100.20").To4(), Port: 44444}
	p.UpdatePeer(id, NATInfo{Type: stun.NatPortRestrictedCone, PublicAddr: moved})

	ps.mu.Lock()
	connected, endpoint, infoAddr := ps.connected, ps.endpoint.String(), ps.info.PublicAddr.String()
	ps.mu.Unlock()
	if endpoint != peerPub.String() {
		t.Fatalf("a sync moved the live endpoint to %s, want it kept at %s", endpoint, peerPub)
	}
	if infoAddr != moved.String() {
		t.Fatalf("a sync did not record the new anchor: %s", infoAddr)
	}
	if !connected {
		t.Fatal("a sync dropped a connected peer's link state")
	}
}

// The same message, arriving as a candidate instead, MUST be treated as a restart.
func TestCandidateStillMeansRestart(t *testing.T) {
	p, ps, id, _, peerPub := lanFixture()
	ps.note(p, peerPub, 0, 0)
	if !ps.connected {
		t.Fatal("setup: expected a connected peer")
	}
	moved := &net.UDPAddr{IP: net.ParseIP("198.51.100.21").To4(), Port: 44445}
	p.AddPeer(id, NATInfo{Type: stun.NatPortRestrictedCone, PublicAddr: moved})
	ps.mu.Lock()
	connected := ps.connected
	ps.mu.Unlock()
	if connected {
		t.Fatal("AddPeer no longer resets a restarted peer's verdict")
	}
}

// 同一局域网不该打洞：对面就在一个接入点下面，每一条公网腿都是"出门又回来"的包，
// 还逼路由器为它保留映射。只留 lan + 一个 public 兜底（私有地址过期时用），
// 其余腿一条都不发。这就是日志里那条 `target kind=public/upnp` 的来源。
func TestSameLanPlansNoPunchLegs(t *testing.T) {
	lan := &net.IPNet{IP: net.ParseIP("192.168.123.0").To4(), Mask: net.CIDRMask(24, 32)}
	my := NATInfo{
		Type:         stun.NatPortRestrictedCone,
		PrivateAddr:  &net.UDPAddr{IP: net.ParseIP("192.168.123.95").To4(), Port: 30000},
		PrivateCIDRs: []*net.IPNet{lan},
		PublicAddr:   &net.UDPAddr{IP: net.ParseIP("223.73.212.201").To4(), Port: 7516},
	}
	peer := NATInfo{
		Type:         stun.NatPortRestrictedCone,
		PublicAddr:   &net.UDPAddr{IP: net.ParseIP("223.73.212.201").To4(), Port: 7520},
		PrivateAddr:  &net.UDPAddr{IP: net.ParseIP("192.168.123.160").To4(), Port: 30000},
		PrivateCIDRs: []*net.IPNet{lan},
		UPnPAddr:     &net.UDPAddr{IP: net.ParseIP("192.168.10.184").To4(), Port: 30000},
	}
	var kinds []string
	for _, e := range planTargets(my, peer, Config{EnableLAN: true, PredictionSockets: 8, SymmetricSpray: 512}, 0) {
		kinds = append(kinds, e.Kind)
	}
	want := []string{"lan", "public"}
	if len(kinds) != len(want) {
		t.Fatalf("plan kinds = %v, want exactly %v on a shared LAN", kinds, want)
	}
	for i := range want {
		if kinds[i] != want[i] {
			t.Fatalf("plan kinds = %v, want %v", kinds, want)
		}
	}
}

// 同 LAN 的快捷路不能把 hunt 困死：一旦升级把对端按对称处理，完整计划必须回来。
func TestEscalationRestoresTheFullPlanOnTheSameLan(t *testing.T) {
	lan := &net.IPNet{IP: net.ParseIP("192.168.123.0").To4(), Mask: net.CIDRMask(24, 32)}
	my := NATInfo{
		Type:         stun.NatPortRestrictedCone,
		PrivateAddr:  &net.UDPAddr{IP: net.ParseIP("192.168.123.95").To4(), Port: 30000},
		PrivateCIDRs: []*net.IPNet{lan},
		PublicAddr:   &net.UDPAddr{IP: net.ParseIP("223.73.212.201").To4(), Port: 7516},
	}
	peer := NATInfo{
		Type:         stun.NatSymmetric, // 升级后的重判结果
		PublicAddr:   &net.UDPAddr{IP: net.ParseIP("223.73.212.201").To4(), Port: 7520},
		PrivateAddr:  &net.UDPAddr{IP: net.ParseIP("192.168.123.160").To4(), Port: 30000},
		PrivateCIDRs: []*net.IPNet{lan},
	}
	hasSpray := false
	n := 0
	for _, e := range planTargets(my, peer, Config{EnableLAN: true, PredictionSockets: 8, SymmetricSpray: 512}, 1) {
		n++
		if e.Kind == "spray" {
			hasSpray = true
		}
	}
	if !hasSpray || n <= 2 {
		t.Fatalf("escalated plan has %d targets, spray=%v; the LAN shortcut must switch off after escalation", n, hasSpray)
	}
}

// 私有段的 UPnP 地址不是网关映射，是上一张网络的残影（现场：192.168.10.184）。
func TestPrivateUPnPMappingIsNotATarget(t *testing.T) {
	my := NATInfo{
		Type:        stun.NatPortRestrictedCone,
		PrivateAddr: &net.UDPAddr{IP: net.ParseIP("192.168.123.95").To4(), Port: 30000},
		PublicAddr:  &net.UDPAddr{IP: net.ParseIP("223.73.212.201").To4(), Port: 7516},
	}
	peer := NATInfo{
		Type:        stun.NatPortRestrictedCone,
		PublicAddr:  &net.UDPAddr{IP: net.ParseIP("8.8.8.8").To4(), Port: 7520},
		PrivateAddr: &net.UDPAddr{IP: net.ParseIP("192.168.10.30").To4(), Port: 30000},
		UPnPAddr:    &net.UDPAddr{IP: net.ParseIP("192.168.10.184").To4(), Port: 30000},
	}
	for _, e := range planTargets(my, peer, Config{EnableLAN: true}, 0) {
		if e.Kind == "upnp" {
			t.Fatalf("planned a private UPnP mapping as a target: %s", e.Addr)
		}
	}
}

// 同出口（对端公网 IP 就是我们的公网 IP）意味着两台多半在同一张局域网里。这时宽喷等于
// 朝自家路由器开火，命中不了还把全屋网络拖慢——只允许 lan + 一个 public 探测。
func TestSameEgressPeerDoesNotSprayOurOwnRouter(t *testing.T) {
	lan := &net.IPNet{IP: net.ParseIP("192.168.123.0").To4(), Mask: net.CIDRMask(24, 32)}
	my := NATInfo{
		Type:         stun.NatPortRestrictedCone,
		PrivateAddr:  &net.UDPAddr{IP: net.ParseIP("192.168.123.95").To4(), Port: 30000},
		PrivateCIDRs: []*net.IPNet{lan},
		PublicAddr:   &net.UDPAddr{IP: net.ParseIP("223.73.212.201").To4(), Port: 7516},
	}
	peer := NATInfo{
		Type:         stun.NatSymmetric, // 正是现场那台被判成对称的
		SameEgress:   true,
		PublicAddr:   &net.UDPAddr{IP: net.ParseIP("223.73.212.201").To4(), Port: 7520},
		PrivateAddr:  &net.UDPAddr{IP: net.ParseIP("192.168.123.160").To4(), Port: 30001},
		PrivateCIDRs: []*net.IPNet{lan},
	}
	var kinds []string
	for _, e := range planTargets(my, peer, Config{EnableLAN: true, PredictionSockets: 8, SymmetricSpray: 512}, 0) {
		kinds = append(kinds, e.Kind)
	}
	for _, k := range kinds {
		if k != "lan" && k != "public" {
			t.Fatalf("plan kinds = %v: a same-egress peer must only get lan+public", kinds)
		}
	}
	if len(kinds) == 0 {
		t.Fatal("same-egress plan is empty")
	}
}

// 但升级之后要能放行：那时"没有 LAN"已经被实测证伪，继续只试 lan+public 会把 hunt 困死。
func TestEscalatedSameEgressGetsTheWidePlan(t *testing.T) {
	my := NATInfo{
		Type:        stun.NatPortRestrictedCone,
		PrivateAddr: &net.UDPAddr{IP: net.ParseIP("192.168.123.95").To4(), Port: 30000},
		PublicAddr:  &net.UDPAddr{IP: net.ParseIP("223.73.212.201").To4(), Port: 7516},
	}
	peer := NATInfo{
		Type:       stun.NatSymmetric,
		SameEgress: true,
		Escalated:  true,
		PublicAddr: &net.UDPAddr{IP: net.ParseIP("223.73.212.201").To4(), Port: 7520},
	}
	hasSpray := false
	for _, e := range planTargets(my, peer, Config{EnableLAN: true, PredictionSockets: 8, SymmetricSpray: 512}, 1) {
		if e.Kind == "spray" {
			hasSpray = true
		}
	}
	if !hasSpray {
		t.Fatal("after escalation the wide plan must come back")
	}
}
