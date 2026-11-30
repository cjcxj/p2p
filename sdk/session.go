package p2p

import (
	"crypto/ecdh"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"p2p/core/mesh"
	"p2p/core/netstack"
	"p2p/core/protocol"
	"p2p/core/punch"
	"p2p/core/signaling"
	"p2p/core/stun"
	"p2p/core/tundev"
	"p2p/wgengine"
)

var errBadIP = errors.New("p2p: invalid ip address")

// udpSocketBufferSize is the target UDP socket buffer size used by Session.
// 4 MiB is a reasonable high-BDP default; OS limits may cap the actual value.
const udpSocketBufferSize = 4 << 20

// Member describes a node in the virtual network.
type Member struct {
	PeerID        string
	VirtualIP     string
	NATType       string
	Transport     string
	Endpoint      string // actual remote UDP endpoint (IP:port) when connected
	Connected     bool
	// Confirmed means a data-plane frame came back from this peer: the link is
	// proven two-way, not merely "we saw them once". UI may call it direct only then.
	Confirmed     bool
	BytesSent     uint64
	BytesReceived uint64
}

// Session connects this peer to a room and the virtual network within it.
type Session struct {
	cfg Config
	l   Listener

	conn       net.PacketConn
	extraConns []*net.UDPConn // spray pool; closed in Close
	det        *stun.Detection
	// Mapping refresh. The punch engine owns the only reader on the shared UDP
	// socket, so a refresh is an out-of-band request/response pair matched here
	// rather than a synchronous stun.Client call, which would steal the reply.
	// refreshMu serialises the exchange: the slot holds one transaction id, so two
	// concurrent refreshes would let the later one answer the earlier one's timeout.
	refreshMu sync.Mutex
	stunMu    sync.Mutex
	stunTID   [12]byte
	stunCh    chan *net.UDPAddr
	id      protocol.PeerID
	vip     net.IP
	ipnet   *net.IPNet
	sig     *signaling.Client
	ph      *punch.Punch
	mesh    *mesh.Node
	room    string

	x25519        *ecdh.PrivateKey
	protector     SocketProtector
	physicalAddrs []physicalAddr
	// serverSTUNs are observation points the signalling server advertised. They are
	// merged with the operator's list when a detection runs, under the session lock.
	serverSTUNs []string
	// ip6Conn is the dual-stack socket kept from detection when this host has a
	// globally reachable IPv6 address; the punch engine drives it as pool index -1.
	ip6Conn    net.PacketConn
	localStack *netstack.LocalStack

	tunnel     *wgengine.Tunnel
	tunnelName string

	tunFile      *os.File
	tunWriteMu   sync.Mutex
	tunWriteCh   chan []byte
	tunWriteStop chan struct{}

	// tunMu serialises the tunnel's attach/detach and peer-install sequences.
	// Without it a punching callback can install a peer into a device that is
	// being torn down, or a dead link's callback can overwrite the entry a rejoin
	// just installed under a new key.
	// Lock order: always acquire tunMu before mu.
	tunMu  sync.Mutex
	mu     sync.Mutex
	peers  map[string]*remote
	closed bool
	done   chan struct{}
	once   sync.Once
	// reconnecting keeps a single signaling-reconnect cycle per session: every
	// failed read fires OnClose, and without this a flaky link would start a
	// reconnect goroutine per attempt.
	reconnecting atomic.Bool
}

type remote struct {
	id        protocol.PeerID
	vip       net.IP
	connected bool
	transport string
	endpoint  string // actual remote UDP endpoint (IP:port)
	key       []byte // per-pair data-plane AEAD key; nil means plaintext fallback
	wgPub     string // peer's X25519 key, hex, as advertised in signaling
	// info is the peer's most recent punching plan input, kept so a lightweight
	// punch sync (an address only) can be merged instead of thrown away.
	info punch.NATInfo
	// wgApplied is the tunnel entry actually installed for this peer, or the
	// zero value while none is. Comparing the whole entry -- not just the
	// endpoint -- is what makes a rejoin under a fresh key take effect: the
	// endpoint is often identical after a reconnect from the same network, and
	// the stale key inside the tunnel would keep the link dark.
	wgApplied     tunnelPeer
	bytesSent     uint64
	bytesReceived uint64
}

// SocketProtector protects the session's UDP socket from being routed back
// through a VPN tunnel (Android VpnService integration). Implementations
// call VpnService.protect(fd) and return whether it succeeded.
type SocketProtector interface {
	Protect(fd int) bool
}

// SetSocketProtector installs a protector for the session's UDP socket and
// applies it immediately. Call before Connect when a VPN may route the
// socket's traffic.
func (s *Session) SetSocketProtector(p SocketProtector) {
	s.mu.Lock()
	s.protector = p
	extras := s.extraConns
	s.mu.Unlock()
	protectConn(s.conn, p)
	for _, c := range extras {
		protectConn(c, p)
	}
}

func protectConn(conn net.PacketConn, p SocketProtector) {
	if p == nil {
		return
	}
	uc, ok := conn.(*net.UDPConn)
	if !ok {
		return
	}
	raw, err := uc.SyscallConn()
	if err != nil {
		return
	}
	raw.Control(func(fd uintptr) { p.Protect(int(fd)) })
}

type physicalAddr struct {
	ip   net.IP
	cidr string
}

// SetPhysicalAddrs updates the physical IPv4 interface addresses and masks
// observed by the host OS (e.g. Android ConnectivityManager LinkProperties),
// passed as comma-separated CIDRs such as "192.168.1.50/24". Required on
// Android 11+ where Go's net.Interfaces() is blocked by SELinux.
func (s *Session) SetPhysicalAddrs(cidrsCSV string) {
	var parsed []physicalAddr
	seen := map[string]bool{}
	for _, item := range splitCSV(cidrsCSV) {
		ip, ipnet, err := net.ParseCIDR(item)
		if err != nil || ip == nil || ipnet == nil {
			continue
		}
		ip4 := ip.To4()
		if ip4 == nil || ip4.IsLoopback() || ip4.IsLinkLocalUnicast() || ip4.IsUnspecified() {
			continue
		}
		netIP := ip4.Mask(ipnet.Mask)
		norm := (&net.IPNet{IP: netIP, Mask: ipnet.Mask}).String()
		key := ip4.String() + "|" + norm
		if seen[key] {
			continue
		}
		seen[key] = true
		parsed = append(parsed, physicalAddr{ip: ip4, cidr: norm})
	}
	s.mu.Lock()
	s.physicalAddrs = parsed
	det := s.det
	ph := s.ph
	var my punch.NATInfo
	if det != nil {
		s.applyPhysicalAddrsLocked(det, nil)
		my = s.buildPunchSelfLocked(det)
	}
	s.mu.Unlock()
	if ph != nil && det != nil {
		ph.UpdateSelf(my)
	}
}

// protectedLocalIP asks the OS kernel for the physical source IPv4 used to
// reach the STUN server, running SocketProtector before connect() so an active
// Android VPN tunnel never hijacks the route lookup.
func (s *Session) protectedLocalIP() net.IP {
	s.mu.Lock()
	addr := s.cfg.STUNAddr
	p := s.protector
	ipnet := s.ipnet
	s.mu.Unlock()
	if addr == "" {
		return nil
	}
	d := net.Dialer{
		Control: func(_, _ string, rc syscall.RawConn) error {
			if p != nil {
				_ = rc.Control(func(fd uintptr) { p.Protect(int(fd)) })
			}
			return nil
		},
	}
	c, err := d.Dial("udp4", addr)
	if err != nil {
		return nil
	}
	defer c.Close()
	ua, ok := c.LocalAddr().(*net.UDPAddr)
	if !ok || ua == nil || ua.IP == nil {
		return nil
	}
	ip4 := ua.IP.To4()
	if ip4 == nil || ip4.IsUnspecified() || ip4.IsLoopback() || ip4.IsLinkLocalUnicast() || insideNet(ipnet, ip4) {
		return nil
	}
	return ip4
}

// applyPhysicalAddrsLocked folds any OS-supplied physical addresses (and an
// optional freshly resolved primary IP) into det. Caller holds s.mu.
func (s *Session) applyPhysicalAddrsLocked(det *stun.Detection, primaryIP net.IP) {
	if det == nil {
		return
	}
	port := 0
	if det.LocalAddr != nil && det.LocalAddr.Port > 0 {
		port = det.LocalAddr.Port
	} else if ua := localUDP(s.conn); ua != nil && ua.Port > 0 {
		port = ua.Port
	}
	if primaryIP != nil && port > 0 {
		det.LocalAddr = &net.UDPAddr{IP: primaryIP, Port: port}
	}
	if len(s.physicalAddrs) == 0 {
		return
	}
	// Drop any physical entries falling inside the virtual mesh subnet.
	var valid []physicalAddr
	for _, pa := range s.physicalAddrs {
		if insideNet(s.ipnet, pa.ip) {
			continue
		}
		valid = append(valid, pa)
	}
	if len(valid) == 0 {
		return
	}
	if det.LocalAddr == nil || det.LocalAddr.IP == nil || det.LocalAddr.IP.IsUnspecified() || insideNet(s.ipnet, det.LocalAddr.IP) {
		if port > 0 {
			det.LocalAddr = &net.UDPAddr{IP: valid[0].ip, Port: port}
		}
	} else if primaryIP == nil {
		// Ensure det.LocalAddr isn't stuck on an IP that no longer exists in valid
		// when the OS supplied a fresh physical interface list.
		matched := false
		for _, pa := range valid {
			if pa.ip.Equal(det.LocalAddr.IP) {
				matched = true
				break
			}
		}
		if !matched && port > 0 {
			det.LocalAddr = &net.UDPAddr{IP: valid[0].ip, Port: port}
		}
	}
	if port <= 0 {
		return
	}
	var addrs []*net.UDPAddr
	var cidrs []string
	seenIP := map[string]bool{}
	seenCIDR := map[string]bool{}
	if det.LocalAddr != nil && det.LocalAddr.IP != nil && !det.LocalAddr.IP.IsUnspecified() && !insideNet(s.ipnet, det.LocalAddr.IP) {
		ip4 := det.LocalAddr.IP.To4()
		if ip4 != nil {
			seenIP[ip4.String()] = true
			addrs = append(addrs, &net.UDPAddr{IP: ip4, Port: port})
		}
	}
	for _, pa := range valid {
		if !seenCIDR[pa.cidr] {
			seenCIDR[pa.cidr] = true
			cidrs = append(cidrs, pa.cidr)
		}
		if !seenIP[pa.ip.String()] {
			seenIP[pa.ip.String()] = true
			addrs = append(addrs, &net.UDPAddr{IP: pa.ip, Port: port})
		}
	}
	det.LocalAddrs = addrs
	det.LocalCIDRs = cidrs
}

// buildPunchSelfLocked builds our punch.NATInfo from det. Caller holds s.mu.
func (s *Session) buildPunchSelfLocked(det *stun.Detection) punch.NATInfo {
	privateAddr := det.LocalAddr
	if privateAddr == nil {
		privateAddr = localUDP(s.conn)
	}
	my := punch.NATInfo{
		Type:        det.NATType,
		PrivateAddr: privateAddr,
	}
	if det.MappedAddr != nil {
		my.PublicAddr = det.MappedAddr
	}
	my.PortDelta = det.PortDelta
	my.PortStep = det.PortStep
	my.UPnPAddr = det.UPnPAddr
	my.IPv6Addr = det.IPv6Addr
	my.PrivateCIDRs = parseCIDRs(det.LocalCIDRs)
	for _, a := range det.LocalAddrs {
		if a == nil || insideNet(s.ipnet, a.IP) {
			continue
		}
		if det.LocalAddr == nil || !a.IP.Equal(det.LocalAddr.IP) {
			my.ExtraPrivateAddrs = append(my.ExtraPrivateAddrs, a)
		}
	}
	my.VirtualCIDR = s.ipnet
	return my
}

// AttachTUN attaches a raw TUN file descriptor (e.g. Android VpnService) and
// runs the tunnel in Go. The session takes ownership of fd: once this call
// returns -- success or failure -- the descriptor is closed and the caller must
// not close it again. That is what lets a mobile app skip the per-packet
// Java/JNI bridge, which was the slowest part of the old data plane.
//
// By default the descriptor is handed to a WireGuard interface that reads and
// writes it directly. With Config.LegacyMesh it is bridged through the retired
// mesh data plane instead, which is how IP traffic travelled before the
// tunnel existed.
func (s *Session) AttachTUN(fd int, mtu int) error {
	s.tunMu.Lock()
	defer s.tunMu.Unlock()

	if fd < 0 {
		return errors.New("p2p: invalid tun fd")
	}
	s.mu.Lock()
	legacy := s.cfg.LegacyMesh
	attached := s.tunFile != nil || s.tunnel != nil
	closed := s.closed
	s.mu.Unlock()
	if attached {
		tundev.CloseFD(fd)
		return errors.New("p2p: tun already attached")
	}
	if closed {
		tundev.CloseFD(fd)
		return net.ErrClosed
	}
	if !legacy {
		dev, err := tundev.FromFD(fd, mtu)
		if err != nil {
			return err
		}
		return s.startTunnelLocked(dev.TUN(), dev.Name())
	}
	f := os.NewFile(uintptr(fd), "p2p-tun")
	if f == nil {
		return errors.New("p2p: invalid tun fd")
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		f.Close()
		return net.ErrClosed
	}
	if s.tunFile != nil {
		s.mu.Unlock()
		f.Close()
		return errors.New("p2p: tun already attached")
	}
	writeCh := make(chan []byte, 4096)
	writeStop := make(chan struct{})
	s.tunFile = f
	s.tunWriteCh = writeCh
	s.tunWriteStop = writeStop
	s.mu.Unlock()
	if mtu <= 0 {
		mtu = 1280
	}
	go s.tunWriteWorker(f, writeCh, writeStop)
	go s.tunReadLoop(f, mtu)
	return nil
}

func (s *Session) tunWriteWorker(f *os.File, ch <-chan []byte, stop <-chan struct{}) {
	for {
		select {
		case pkt := <-ch:
			s.tunWriteMu.Lock()
			_, _ = f.Write(pkt)
			s.tunWriteMu.Unlock()
		case <-stop:
			return
		}
	}
}

func (s *Session) tunReadLoop(f *os.File, mtu int) {
	buf := make([]byte, mtu+256)
	for {
		n, err := f.Read(buf)
		if n > 0 {
			pkt := buf[:n]
			dst := ipv4Dst(pkt)
			if dst == nil {
				continue
			}
			if dst.IsMulticast() || dst.Equal(net.IPv4bcast) || dst.IsUnspecified() {
				_ = s.Broadcast(pkt)
			} else {
				_ = s.SendToIP(dst.String(), pkt)
			}
		}
		if err != nil {
			return
		}
	}
}

// EnableLocalStack creates a userspace IP endpoint for this node's virtual
// address. Inbound IP packets addressed to the local virtual IP are then
// handled in-process (e.g. ICMP echo replies) instead of being delivered as
// EventData -- required on platforms where the kernel cannot route replies
// back through a VPN tun (Android). Call after Connect once LocalIP is set.
func (s *Session) EnableLocalStack() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.localStack != nil {
		return nil
	}
	if s.vip == nil || s.ipnet == nil {
		return errors.New("p2p: session not ready (no virtual address)")
	}
	ls, err := netstack.NewLocalStack(s.vip, s.ipnet, func(ipPkt []byte) {
		if d := ipv4Dst(ipPkt); d != nil {
			_ = s.SendToIP(d.String(), ipPkt)
		}
	})
	if err != nil {
		return err
	}
	s.localStack = ls
	return nil
}

// ExposeTCP makes this device's virtual address accept TCP connections on
// port and forwards them to 127.0.0.1:port locally, so other nodes can reach
// TCP services running on this device through the virtual IP. Requires
// EnableLocalStack.
func (s *Session) ExposeTCP(port int) error {
	s.mu.Lock()
	ls := s.localStack
	s.mu.Unlock()
	if ls == nil {
		return errors.New("p2p: local stack not enabled (call EnableLocalStack first)")
	}
	return ls.ExposeTCP(uint16(port))
}

// ipv4Dst returns the destination IPv4 of a raw IP packet, or nil.
func ipv4Dst(pkt []byte) net.IP {
	if len(pkt) < 20 || pkt[0]>>4 != 4 {
		return nil
	}
	return net.IPv4(pkt[16], pkt[17], pkt[18], pkt[19])
}

// newPrimaryConn creates the session's main UDP socket. When the block spray
// is active it binds the socket to the block base (StepProbePort) so the
// public port advertised to peers is the base of the contiguous local block;
// the peer's aim at advertised+offset then lands on pool socket `offset`.
// Falls back to an ephemeral port if the base is unavailable.
func newPrimaryConn(cfg *Config) (*net.UDPConn, error) {
	if cfg.PredictionSockets > 1 {
		if c, err := net.ListenUDP("udp4", &net.UDPAddr{Port: stun.StepProbePort}); err == nil {
			return c, nil
		}
	}
	return net.ListenUDP("udp4", nil)
}

// NewSession creates a session over a fresh UDP socket.
func NewSession(cfg *Config, l Listener) (*Session, error) {
	if cfg == nil {
		cfg = Defaults()
	}
	cfg.applyDefaults()
	if l == nil {
		l = nullListener{}
	}
	conn, err := newPrimaryConn(cfg)
	if err != nil {
		return nil, err
	}
	// High-latency WAN paths need large UDP socket buffers; the OS defaults are
	// often far too small for mesh throughput over mobile/home NAT links.
	_ = conn.SetReadBuffer(udpSocketBufferSize)
	_ = conn.SetWriteBuffer(udpSocketBufferSize)
	key, err := newDataKey()
	if err != nil {
		conn.Close()
		return nil, err
	}
	s := &Session{cfg: *cfg, l: l, conn: conn, peers: make(map[string]*remote), x25519: key}
	return s, nil
}

type nullListener struct{}

func (nullListener) OnEvent(int, string, []byte) {}

func (s *Session) localID() protocol.PeerID {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.id
}

// LocalID returns this peer's identifier (valid after Connect).
func (s *Session) LocalID() string {
	return s.localID().String()
}

// LocalIP returns this peer's virtual address (valid after Connect).
func (s *Session) LocalIP() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.vip == nil {
		return ""
	}
	return s.vip.String()
}

// Subnet returns the room's virtual subnet (e.g. "10.9.0.0/24").
func (s *Session) Subnet() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ipnet == nil {
		return ""
	}
	return s.ipnet.String()
}

// NATType returns the detected NAT type (valid after Connect).
func (s *Session) NATType() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.det == nil {
		return string(stun.NatUnknown)
	}
	return string(s.det.NATType)
}

// Members lists the known nodes of the virtual network.
func (s *Session) Members() []*Member {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.memberList()
}

// MemberCount returns the number of known nodes (mobile-friendly accessor).
func (s *Session) MemberCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.peers)
}

// MemberAt returns the i-th known node (mobile-friendly accessor).
func (s *Session) MemberAt(i int) *Member {
	s.mu.Lock()
	defer s.mu.Unlock()
	list := s.memberList()
	if i < 0 || i >= len(list) {
		return nil
	}
	return list[i]
}

func (s *Session) memberList() []*Member {
	out := make([]*Member, 0, len(s.peers))
	for _, r := range s.peers {
		confirmed := false
		if tun := s.tunnel; tun != nil && r.wgApplied.pub != "" {
			confirmed = tun.Handshook(r.wgApplied.pub)
		}
		m := &Member{PeerID: r.id.String(), Connected: r.connected, Confirmed: confirmed, Transport: r.transport, Endpoint: r.endpoint, BytesSent: r.bytesSent, BytesReceived: r.bytesReceived}
		if r.vip != nil {
			m.VirtualIP = r.vip.String()
		}
		out = append(out, m)
	}
	// Deterministic order: MemberAt(i) re-snapshots the map on every call, and
	// Go map iteration is randomized. Without sorting, the app's
	// "for i in 0..MemberCount(): MemberAt(i)" loop can return the same peer at
	// two indices (and skip another) whenever there are 2+ nodes -- producing
	// duplicate LazyColumn keys and a crash. Sorting makes indices stable.
	sort.Slice(out, func(i, j int) bool { return out[i].PeerID < out[j].PeerID })
	return out
}

// Connect joins a room and begins the connection pipeline asynchronously.
func (s *Session) Connect(room string) error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return net.ErrClosed
	}
	if s.done != nil {
		s.mu.Unlock()
		return nil
	}
	s.done = make(chan struct{})
	s.room = room
	s.mu.Unlock()

	go s.run(room)
	return nil
}

// SendToIP sends a payload to a virtual address over its direct link. There is
// no relay and no intermediate node: if this session has not punched a path to
// that peer the call fails with mesh.ErrNoDirectPath.
func (s *Session) SendToIP(dstIP string, data []byte) error {
	ip := net.ParseIP(dstIP)
	if ip == nil {
		return errBadIP
	}
	return s.sendToMesh(ip, data)
}

// Broadcast sends a payload to every peer this node has a direct link to.
func (s *Session) Broadcast(data []byte) error {
	s.mu.Lock()
	m := s.mesh
	s.mu.Unlock()
	if m == nil {
		return net.ErrClosed
	}
	return m.Broadcast(data)
}

// Send delivers a payload to a peer (by peer id or virtual address), routed
// through the mesh.
func (s *Session) Send(peerID string, data []byte) error {
	s.mu.Lock()
	r := s.peers[peerID]
	if r == nil {
		if ip := net.ParseIP(peerID); ip != nil {
			for _, rr := range s.peers {
				if rr.vip != nil && rr.vip.Equal(ip) {
					r = rr
					break
				}
			}
		}
	}
	var vip net.IP
	if r != nil {
		vip = r.vip
	}
	s.mu.Unlock()
	if r == nil || vip == nil {
		return errors.New("p2p: no route to peer")
	}
	return s.sendToMesh(vip, data)
}

// sendSecure sends a mesh payload to a peer, encrypting it with the per-pair
// data-plane key when one has been negotiated. Without a key it falls back to
// the historical plaintext path for compatibility with older peers.
func (s *Session) sendSecure(id protocol.PeerID, payload []byte) error {
	s.mu.Lock()
	r := s.peers[id.String()]
	ph := s.ph
	var key []byte
	if r != nil {
		r.bytesSent += uint64(len(payload))
		if len(r.key) > 0 {
			key = append([]byte(nil), r.key...)
		}
	}
	s.mu.Unlock()
	if ph == nil {
		return net.ErrClosed
	}
	if len(key) > 0 && !s.cfg.Plaintext {
		sealed, err := sealData(key, payload)
		if err != nil {
			return err
		}
		payload = sealed
	}
	return ph.Send(id, payload)
}

// sendToMesh sends an application payload to a virtual IP. When a per-pair
// key with the final destination is available, the payload is encrypted
// end-to-end before entering the mesh, so intermediate nodes cannot read it.
func (s *Session) sendToMesh(dst net.IP, data []byte) error {
	s.mu.Lock()
	m := s.mesh
	var key []byte
	for _, r := range s.peers {
		if r.vip != nil && r.vip.Equal(dst) && len(r.key) > 0 {
			key = append([]byte(nil), r.key...)
			break
		}
	}
	s.mu.Unlock()
	if m == nil {
		return net.ErrClosed
	}
	if len(key) > 0 && !s.cfg.Plaintext {
		sealed, err := sealE2E(key, data)
		if err != nil {
			return err
		}
		data = sealed
	}
	return m.SendTo(dst, data)
}

// watchHandshake is the only liveness check a link needs: WireGuard either answers
// the handshake or it does not. If the endpoint we just installed stays silent for
// ten seconds, that claim of a direct path was wrong -- ask the peer to re-announce
// and let the engine search again, instead of showing a direct link nobody can use.
func (s *Session) watchHandshake(id protocol.PeerID) {
	for i := 0; i < 10; i++ {
		s.mu.Lock()
		r := s.peers[id.String()]
		done := r == nil || s.closed
		var pub string
		if r != nil {
			pub = r.wgApplied.pub
		}
		tun := s.tunnel
		s.mu.Unlock()
		if done {
			return
		}
		if tun != nil && pub != "" && tun.Handshook(pub) {
			return
		}
		select {
		case <-s.done:
			return
		case <-time.After(time.Second):
		}
	}
	s.mu.Lock()
	r := s.peers[id.String()]
	if r == nil || s.closed {
		s.mu.Unlock()
		return
	}
	r.connected = false
	info := r.info
	s.mu.Unlock()
	if ph := s.ph; ph != nil {
		ph.UpdatePeer(id, info)
	}
	if m := s.mesh; m != nil {
		m.RemoveLink(id)
	}
	s.sendPunchSync(id)
}

// openInbound decrypts an end-to-end encrypted payload received from src.
// Broadcast and legacy plaintext payloads are returned unchanged.
func (s *Session) openInbound(src net.IP, payload []byte) []byte {
	if s.cfg.Plaintext {
		return payload
	}
	s.mu.Lock()
	var key []byte
	for _, r := range s.peers {
		if r.vip != nil && r.vip.Equal(src) && len(r.key) > 0 {
			key = append([]byte(nil), r.key...)
			break
		}
	}
	s.mu.Unlock()
	if len(key) == 0 {
		return payload
	}
	dec, marked, err := openE2E(key, payload)
	if err != nil {
		if s.cfg.Debug {
			s.emit(EventDebug, "", []byte("p2p: dropped undecryptable e2e packet from "+src.String()))
		}
		return nil
	}
	if marked {
		return dec
	}
	return payload
}

// Disconnect tears the session down. It is safe to call before Connect; in
// that case the session is simply marked closed and the socket released.
func (s *Session) Disconnect() {
	s.once.Do(func() {
		s.mu.Lock()
		s.closed = true
		done := s.done
		if done != nil {
			close(done)
		}
		sig := s.sig
		ph := s.ph
		tun := s.tunnel
		tf := s.tunFile
		ch := s.tunWriteCh
		stop := s.tunWriteStop
		extraConns := s.extraConns
		ip6 := s.ip6Conn
		s.ip6Conn = nil
		s.tunnel = nil
		s.tunnelName = ""
		s.tunFile = nil
		s.tunWriteCh = nil
		s.tunWriteStop = nil
		s.extraConns = nil
		s.mu.Unlock()
		if sig != nil {
			// Say goodbye first. If the network is already gone the FIN never
			// arrives either, but on a graceful leave this releases the virtual
			// address and updates the room immediately instead of after the idle
			// reap, which is the difference between a clean handover and a
			// phantom member everyone else keeps showing for a minute.
			sig.Leave()
			sig.Close()
		}
		// Stop the tunnel before the socket: its device would otherwise try to
		// write WireGuard frames onto a closed conn.
		if tun != nil {
			tun.Stop()
		}
		// close the socket first so the punch read loop unblocks
		s.conn.Close()
		if ip6 != nil {
			ip6.Close()
		}
		for _, ec := range extraConns {
			ec.Close()
		}
		if ph != nil {
			ph.Stop()
		}
		if stop != nil {
			close(stop)
		}
		if tf != nil {
			_ = tf.Close()
		}
		_ = ch
		s.emit(EventStateChanged, "", []byte(StateClosed))
	})
}

// signalingReconnectAttempts bounds one reconnect cycle. A network that is really
// gone is handled by the app's physical-network rebuild; this loop exists for the
// control channel dying on a link that still works, which recovers in a couple of
// tries or not at all.
const signalingReconnectAttempts = 6

// dialSignaling performs the handshake and installs whatever the server hands
// back. It is used both by the first connect and by a reconnect, so the two can
// never disagree about which fields a fresh session sets.
func (s *Session) dialSignaling(room string) (*signaling.Client, error) {
	var sigAuth *signaling.Auth
	if s.cfg.AuthSecret != "" {
		sigAuth = &signaling.Auth{User: s.cfg.AuthUser, Secret: s.cfg.AuthSecret}
	}
	var (
		sig *signaling.Client
		err error
	)
	if s.cfg.TLS {
		tlsCfg := &tls.Config{
			ServerName:         s.cfg.TLSServerName,
			InsecureSkipVerify: s.cfg.TLSInsecureSkipVerify,
		}
		sig, err = signaling.DialTLS(s.cfg.ServerAddr, room, s.cfg.Token, sigAuth, tlsCfg, s.cfg.DeviceID)
	} else {
		sig, err = signaling.Dial(s.cfg.ServerAddr, room, s.cfg.Token, sigAuth, s.cfg.DeviceID)
	}
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	s.id = sig.PeerID()
	if v := sig.VirtualIP(); v != "" {
		s.vip = net.ParseIP(v)
	}
	if n := sig.Network(); n != "" {
		_, s.ipnet, _ = net.ParseCIDR(n)
	}
	s.sig = sig
	// Kept separate from cfg: cfg is read without a lock in many places, so
	// rewriting a field of it at runtime is a data race that only shows up on the
	// next reconnect.
	if extra := sig.STUNServers(); len(extra) > 0 {
		s.serverSTUNs = extra
	}
	s.mu.Unlock()
	return sig, nil
}

// serveSignaling wires the read loop and the failure hook, then runs it.
func (s *Session) serveSignaling(sig *signaling.Client, room string) {
	sig.OnMessage = func(m protocol.Message) error {
		return s.onSignaling(m)
	}
	sig.OnClose = func(err error) {
		s.mu.Lock()
		closed := s.closed
		s.mu.Unlock()
		if closed {
			return
		}
		s.emit(EventError, "", []byte("signaling: connection closed ("+err.Error()+"); existing p2p links remain active"))
		go s.reconnectSignaling(room)
	}
	go sig.Run()
}

// reconnectSignaling brings the control channel back after it dies by itself.
//
// The data plane survives, which is what made this path look harmless: with no
// signaling the room list freezes, the heartbeat snapshots that make client views
// converge stop arriving, new peers are never discovered and punch-syncs never
// get through -- while the server reaps this member after its idle timeout and
// the app still reports the session online. Nothing used to recover it, because
// the app only rebuilds on a *physical* network change.
//
// Re-dialing carries the same device id, so the server hands back the same virtual
// address and peers' existing routes stay meaningful. The mapping is refreshed and
// candidates re-announced afterwards, because the reason the TCP died is often
// exactly that the path changed.
func (s *Session) reconnectSignaling(room string) {
	if !s.reconnecting.CompareAndSwap(false, true) {
		return
	}
	defer s.reconnecting.Store(false)

	backoff := time.Second
	for attempt := 0; attempt < signalingReconnectAttempts; attempt++ {
		select {
		case <-s.done:
			return
		case <-time.After(backoff):
		}
		s.mu.Lock()
		closed := s.closed
		s.mu.Unlock()
		if closed {
			return
		}
		sig, err := s.dialSignaling(room)
		if err != nil {
			s.debugf("p2p: signaling reconnect attempt " + strconv.Itoa(attempt+1) + " failed: " + err.Error())
			if backoff < 15*time.Second {
				backoff *= 2
			}
			continue
		}
		s.mu.Lock()
		newID := s.id
		ph := s.ph
		s.mu.Unlock()
		if ph != nil {
			ph.SetMyID(newID)
		}
		s.serveSignaling(sig, room)
		s.debugf("p2p: signaling reconnected")
		// The anchor and local interface may have moved while we had no way to report it.
		s.refreshLocalAddrs()
		s.refreshMapping()
		s.mu.Lock()
		det := s.det
		ph = s.ph
		var my punch.NATInfo
		if det != nil {
			my = s.buildPunchSelfLocked(det)
		}
		peers := make([]string, 0, len(s.peers))
		for idStr := range s.peers {
			peers = append(peers, idStr)
		}
		s.mu.Unlock()
		if ph != nil {
			if det != nil {
				ph.UpdateSelf(my)
			}
			ph.ProbeNow()
		}
		for _, idStr := range peers {
			s.sendCandidateTo(idStr)
		}
		s.emit(EventStateChanged, "", []byte(StateConnected))
		return
	}
	s.emit(EventError, "", []byte("signaling: reconnect failed; room membership is no longer being updated"))
}

// sendCandidateTo delivers our candidate to one peer without the join event that
// onNewPeer emits -- used when the peer is already known and only the control
// channel is new.
func (s *Session) sendCandidateTo(idStr string) {
	s.mu.Lock()
	sig := s.sig
	s.mu.Unlock()
	if sig == nil {
		return
	}
	c := *s.buildCandidate()
	c.PeerID = idStr
	_ = sig.Send(protocol.Message{
		Type:      protocol.MsgCandidate,
		PeerID:    s.localID().String(),
		Candidate: &c,
	})
}

// run is the connection pipeline.
func (s *Session) run(room string) {
	// 1. Signaling handshake first. It assigns our peer id and virtual address, and
	// it is what tells us which observation points this deployment actually publishes.
	// Doing it before detection is the only way the server's STUN list can influence
	// the very first NAT classification -- the one that decides the whole plan.
	sig, err := s.dialSignaling(room)
	if err != nil {
		s.emit(EventError, "", []byte(err.Error()))
		s.emit(EventStateChanged, "", []byte(StateFailed))
		return
	}
	s.emit(EventStateChanged, "", []byte(StateConnecting))

	// 2. NAT detection over our UDP socket, now carrying every observation point the
	// deployment publishes. The classification decides the whole punching plan, and a
	// wrong one is invisible unless the evidence is printed: "port_restricted_cone"
	// learned from a reachable alternate destination and the same guess learned from
	// nothing look identical otherwise.
	det, err := s.detect()
	if err != nil {
		det = &stun.Detection{NATType: stun.NatUnknown, LocalAddr: localUDP(s.conn)}
	}
	if ip := s.protectedLocalIP(); ip != nil {
		if ua := localUDP(s.conn); ua != nil && ua.Port > 0 {
			det.LocalAddr = &net.UDPAddr{IP: ip, Port: ua.Port}
		}
	}
	s.mu.Lock()
	s.applyPhysicalAddrsLocked(det, nil)
	s.det = det
	s.mu.Unlock()
	if m := det.Method(); m != "" {
		s.debugf("p2p: NAT " + string(det.NATType) + ": " + m)
	}
	// Detection sets a read deadline on the socket; clear it so the punch
	// engine can block freely.
	if dc, ok := s.conn.(interface{ SetReadDeadline(time.Time) error }); ok {
		dc.SetReadDeadline(time.Time{})
	}

	// 3. Mesh node (virtual addressing + routing).
	meshNode := mesh.NewNode(s.id, s.vip, s.ipnet)
	meshNode.OnData = func(src net.IP, payload []byte) error {
		payload = s.openInbound(src, payload)
		if payload == nil {
			return nil
		}
		s.mu.Lock()
		ls := s.localStack
		s.mu.Unlock()
		if ls != nil && ls.Wants(payload) {
			// IP packet the userspace stack should answer (ICMP echo / TCP to
			// our virtual address): handled in-process, no EventData.
			ls.HandleInbound(payload)
			return nil
		}
		s.mu.Lock()
		tf := s.tunFile
		ch := s.tunWriteCh
		s.mu.Unlock()
		if tf != nil {
			if ch != nil {
				// Never block the punch read loop on a slow TUN write; drop
				// only when the write queue is full.
				select {
				case ch <- payload:
				default:
				}
			} else {
				s.tunWriteMu.Lock()
				_, _ = tf.Write(payload)
				s.tunWriteMu.Unlock()
			}
			return nil
		}
		s.emit(EventData, src.String(), payload)
		return nil
	}
	s.mu.Lock()
	s.mesh = meshNode
	s.mu.Unlock()

	// 4. Punch engine over the same UDP socket.
	s.mu.Lock()
	my := s.buildPunchSelfLocked(det)
	s.mu.Unlock()

	ph := punch.New(s.conn, s.id, my, punch.Config{
		PortPrediction:    s.cfg.PortPrediction,
		EnableLAN:         s.cfg.EnableLAN,
		ProbeIntervalMs:   s.cfg.ProbeIntervalMs,
		PunchTimeoutMs:    s.cfg.PunchTimeoutMs,
		PredictionSockets: s.cfg.PredictionSockets,
		PeerPortOffset:    s.cfg.PeerPortOffset,
		SymmetricSpray:    s.cfg.SymmetricSpray,
		SprayIPMax:        s.cfg.SprayIPMax,
		PunchPPS:          s.cfg.PunchPPS,
		EscalateAfterMs:   s.cfg.EscalateAfterMs,
		ProbeBackoffMs:    s.cfg.ProbeBackoffMs,
	})
	if s.cfg.Debug {
		ph.Config.OnLog = func(format string, args ...interface{}) {
			s.emit(EventDebug, "", []byte(fmt.Sprintf(format, args...)))
		}
	}
	ph.OnData = func(src protocol.PeerID, pkt *punch.Packet) error {
		payload := pkt.Payload
		s.mu.Lock()
		r := s.peers[src.String()]
		var key []byte
		if r != nil && len(r.key) > 0 {
			key = append([]byte(nil), r.key...)
		}
		s.mu.Unlock()
		if len(key) > 0 && !s.cfg.Plaintext {
			dec, err := openData(key, payload)
			if err != nil {
				// Drop undecryptable/tampered packets. They cannot be
				// routed safely.
				if s.cfg.Debug {
					s.emit(EventDebug, "", []byte("p2p: dropped undecryptable data packet from "+src.String()[:8]))
				}
				return nil
			}
			payload = dec
		}
		s.mu.Lock()
		if r := s.peers[src.String()]; r != nil {
			r.bytesReceived += uint64(len(payload))
		}
		s.mu.Unlock()
		return meshNode.Handle(src, payload)
	}
	// The dual-stack socket found during detection, if any: the engine gives it
	// pool index -1 so an IPv6-reachable peer is probed over IPv6.
	s.mu.Lock()
	ph.IPv6Conn = s.ip6Conn
	s.mu.Unlock()
	// A peer we cannot reach is the one case where re-announcing pays: its retry
	// loop is aiming at an address a re-dial may already have replaced.
	ph.OnRefreshNeeded = func(peerID protocol.PeerID) { s.sendPunchSync(peerID) }
	ph.OnState = func(id protocol.PeerID, t string, endpoint string) {
		s.onPeerConnected(id, t, endpoint)
	}
	// Build the spray socket pool before starting the punch engine.
	if s.cfg.PredictionSockets > 1 {
		pool := make([]net.PacketConn, s.cfg.PredictionSockets)
		pool[0] = s.conn
		extra := make([]*net.UDPConn, 0, s.cfg.PredictionSockets-1)
		for i := 1; i < s.cfg.PredictionSockets; i++ {
			c, err := net.ListenUDP("udp4", &net.UDPAddr{Port: stun.StepProbePort + i})
			if err != nil {
				c, err = net.ListenUDP("udp4", nil)
				if err != nil {
					break
				}
			}
			_ = c.SetReadBuffer(udpSocketBufferSize)
			_ = c.SetWriteBuffer(udpSocketBufferSize)
			protectConn(c, s.protector)
			pool[i] = c
			extra = append(extra, c)
		}
		s.mu.Lock()
		s.extraConns = extra
		s.mu.Unlock()
		ph.Conns = pool
	}
	// Register before Start: the engine becomes the socket's only reader, and a
	// mid-session mapping refresh has to have somewhere to deliver its answer.
	ph.SetSTUNSink(s.onSTUN)
	ph.Start()
	s.mu.Lock()
	s.ph = ph
	tun := s.tunnel
	s.mu.Unlock()
	// A tunnel attached before the punch engine existed -- possible with
	// AttachTUN, which takes a descriptor the app already owns -- has had
	// nowhere to receive its frames. Hook this socket up now.
	if tun != nil {
		wireTunnel(tun, ph)
		s.tunMu.Lock()
		s.applyTunnelPeersLocked(s.pendingTunnelPeers())
		s.tunMu.Unlock()
	}

	s.serveSignaling(sig, room)

	// Session is now fully connected to the room: signaling is running,
	// the mesh node exists and the punch engine is listening.
	s.emit(EventStateChanged, "", []byte(StateConnected))

	// Timeout watchdog: after TimeoutSec, wait a grace period for late
	// joiners before reporting an empty/unreachable room.
	go func() {
		sec := s.cfg.TimeoutSec
		select {
		case <-time.After(time.Duration(sec) * time.Second):
			select {
			case <-s.done:
				return
			case <-time.After(5 * time.Second):
			}
			s.mu.Lock()
			peerCount := len(s.peers)
			anyConnected := false
			for _, r := range s.peers {
				if r.connected {
					anyConnected = true
					break
				}
			}
			s.mu.Unlock()
			if !anyConnected {
				if peerCount == 0 {
					s.emit(EventError, "", []byte("房间内暂无其他节点：请在其他设备用相同房间名启动客户端"))
				} else {
					s.emit(EventError, "", []byte("connect timeout: peers in room not reachable"))
				}
			}
		case <-s.done:
		}
	}()
}

// stunSecondaries is the effective observation-point list: what the operator
// configured plus what the server advertised, deduplicated so one point is not
// probed twice out of a bounded sampling budget.
func (s *Session) stunSecondaries() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return splitCSV(mergeCSV(s.cfg.STUNSecondaries, s.serverSTUNs))
}

func (s *Session) detect() (*stun.Detection, error) {
	server, err := net.ResolveUDPAddr("udp", s.cfg.STUNAddr)
	if err != nil {
		return nil, err
	}
	// Timeout/SecondaryTimeout must be generous: a cellular CGNAT's path to a
	// public STUN observation point routinely exceeds 400ms on the first packet,
	// and if the alternate probes time out we sample only the primary egress IP,
	// announce no egress pool, and the cone peer cannot reach the rotating
	// address it uses toward us. The concurrent observeEgressIPs sweep needs this
	// window to collect the multi-IP candidate set that the pool is derived from.
	c := &stun.Client{Conn: s.conn, Server: server, Retries: 1, Timeout: 1200 * time.Millisecond, SecondaryTimeout: 1200 * time.Millisecond, StepSamples: stun.DefaultStepSamples}
	// Operator-supplied observation points override the built-in (China-carrier
	// reachable) defaults, so the CGNAT candidate discovery generalizes to the
	// deployment's own network instead of a fixed public STUN list.
	if list := s.stunSecondaries(); len(list) > 0 {
		c.Secondaries = list
	}
	det, err := c.Detect()
	if err != nil {
		return nil, err
	}
	// A gateway mapping is worth more than any port guess -- the peer can reach
	// us on it before we have sent a packet -- but only where there is a gateway
	// to ask. A host STUN already sees as open needs none, and the attempt is
	// budget-bounded so a network without an IGD costs at most that window.
	// Gateway mapping and the IPv6 probe are independent and both bounded, so they
	// run at once instead of stacking their worst cases onto connect latency.
	var wg sync.WaitGroup
	if s.cfg.EnableUPnP && det.NATType != stun.NatOpen &&
		det.LocalAddr != nil && det.LocalAddr.Port > 0 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			// One shared post-detection window for both optional probes. A gateway
			// mapping is worth more than any port guess -- the peer can reach us on
			// it before a single probe is sent -- and 400ms was short enough to lose
			// a slow IGD's SSDP response on Wi-Fi. The IPv6 probe below runs in the
			// same goroutine group, so widening both costs one window, not two.
			if ua := stun.MapExternalUDP(det.LocalAddr.IP, det.LocalAddr.Port, gatewayBudget); ua != nil {
				det.UPnPAddr = ua
			}
		}()
	}
	if s.cfg.EnableIPv6 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			conn, mapped := s.probeIPv6()
			if conn != nil {
				s.mu.Lock()
				s.ip6Conn = conn
				s.mu.Unlock()
			}
			det.IPv6Addr = mapped
		}()
	}
	wg.Wait()
	return det, nil
}

// probeIPv6 opens a udp6 socket and asks every resolvable STUN point what it sees.
// The socket is kept only when a globally reachable IPv6 mapping comes back: a
// host with no v6 route, a NATed v6, or a silent responder all leave the session
// exactly as it was, with one closed socket and no extra state.
func (s *Session) probeIPv6() (net.PacketConn, *net.UDPAddr) {
	c6, err := net.ListenUDP("udp6", &net.UDPAddr{Port: 0})
	if err != nil {
		return nil, nil
	}
	protectConn(c6, s.protector)
	var addrs []*net.UDPAddr
	seen := map[string]bool{}
	list := append(s.stunSecondaries(), stun.DefaultIPv6Secondaries...)
	for _, st := range list {
		a, rerr := net.ResolveUDPAddr("udp6", st)
		if rerr != nil || a == nil || a.IP == nil || a.IP.To4() != nil || seen[a.String()] {
			continue
		}
		seen[a.String()] = true
		addrs = append(addrs, a)
	}
	if len(addrs) == 0 {
		c6.Close()
		return nil, nil
	}
	sc := &stun.Client{Conn: c6}
	for _, r := range sc.ConcurrentBindAll(addrs, gatewayBudget) {
		if r.Mapped != nil && r.Mapped.IP != nil && r.Mapped.IP.IsGlobalUnicast() {
			return c6, r.Mapped
		}
	}
	c6.Close()
	return nil, nil
}

// refreshBudget bounds one mid-session mapping probe. It matches the STUN client's
// own per-request timeout so a cellular path that needs a resend still answers.
const refreshBudget = 1200 * time.Millisecond

// gatewayBudget is the single window the two optional post-detection probes share:
// a gateway port mapping and a global IPv6 address each turn punching from a
// probability into a certainty, and they run concurrently so the worst case is this
// window rather than the sum of two. It matches stun.MapExternalUDP's own default
// so the caller and the library do not disagree about one timeout.
const gatewayBudget = 1200 * time.Millisecond

// onSTUN is the punch engine's STUN sink. The engine is the only reader of the
// shared socket, so a mapping-refresh answer lands here and is matched against the
// transaction id refreshMapping registered. Anything else -- a stale answer, an
// unsolicited request -- is dropped, and the send never blocks because the read
// loop must not wait on anyone.
func (s *Session) onSTUN(b []byte) {
	m, err := stun.Decode(b)
	if err != nil || m.Type != stun.BindingSuccess {
		return
	}
	s.stunMu.Lock()
	tid, ch := s.stunTID, s.stunCh
	s.stunMu.Unlock()
	if ch == nil || tid != m.TID {
		return
	}
	ua, err := m.MappedAddress()
	if err != nil || ua == nil {
		return
	}
	select {
	case ch <- ua:
	default:
	}
}

// refreshMapping asks the server -- over the very socket the punched path uses --
// what our public address is right now, and updates the detection record if it
// moved. It reports whether the address changed.
//
// Without this the periodic anchor re-announcement is a no-op for exactly the case
// it was built for: a CGNAT that re-dials gives us a new port, the old mapping
// stops forwarding, and sendPunchSync would republish the address measured at
// startup, leaving the peer aiming at a dead mapping indefinitely.
func (s *Session) refreshMapping() bool {
	s.refreshMu.Lock()
	defer s.refreshMu.Unlock()
	s.mu.Lock()
	ph, conn, addr := s.ph, s.conn, s.cfg.STUNAddr
	s.mu.Unlock()
	if ph == nil || conn == nil {
		return false
	}
	server, err := net.ResolveUDPAddr("udp", addr)
	if err != nil {
		return false
	}
	payload, tid := stun.RefreshRequest()
	ch := make(chan *net.UDPAddr, 1)
	s.stunMu.Lock()
	s.stunTID, s.stunCh = tid, ch
	s.stunMu.Unlock()
	defer func() {
		s.stunMu.Lock()
		s.stunCh = nil
		s.stunMu.Unlock()
	}()
	if _, err := conn.WriteTo(payload, server); err != nil {
		return false
	}
	select {
	case ua := <-ch:
		// The listener runs on this goroutine, so the log line is emitted after the
		// lock is dropped -- a UI callback that reads session state would otherwise
		// re-enter s.mu.
		changed := false
		s.mu.Lock()
		if s.det != nil && ua != nil &&
			(s.det.MappedAddr == nil || s.det.MappedAddr.String() != ua.String()) {
			// Only a change is worth printing: it is the one event meaning the peer
			// has been aiming at a dead mapping until now, and nothing else in the
			// log would show it.
			s.det.MappedAddr = ua
			changed = true
		}
		s.mu.Unlock()
		if changed {
			s.debugf("p2p: public mapping moved to " + ua.String())
		}
		return changed
	case <-time.After(refreshBudget):
		return false
	}
}

// sendPunchSync re-announces our current external address to a single peer through
// the server. A CGNAT that re-dials changes its anchor mid-session, and a peer
// still probing the old one has no way to learn better: candidates are only sent
// when a node is first discovered. Targeted rather than broadcast, so a room does
// not pay for one link's failure.
func (s *Session) sendPunchSync(peerID protocol.PeerID) {
	s.punchSync(peerID, true)
}

func (s *Session) punchSync(peerID protocol.PeerID, remeasure bool) {
	s.mu.Lock()
	sig, closed := s.sig, s.closed
	s.mu.Unlock()
	if sig == nil || closed {
		return
	}
	// Re-announcing the address we measured at startup would teach the peer
	// nothing new, which is precisely the failure this message exists to fix.
	if remeasure {
		s.refreshMapping()
	}
	c := *s.buildCandidate()
	c.PeerID = peerID.String()
	_ = sig.Send(protocol.Message{
		Type:      protocol.MsgPunchSync,
		PeerID:    s.localID().String(),
		TargetID:  peerID.String(),
		Candidate: &c,
	})
}

// RefreshNetwork is what an app calls when the physical path may have changed
// (Wi-Fi <-> cellular, screen-off radio power saving). It deliberately tears down
// nothing: an unbound UDP socket follows the system's default route, so the same
// sockets simply start speaking from the new address, and the room membership, the
// virtual address and the WireGuard keys all stay put. Only the *knowledge* goes
// stale -- peers still aim at the mapping we had on the old network. So: measure
// once, then tell every peer. A rebuild, by contrast, costs the whole room a fresh
// hole-punch and shows the server a needless leave/join pair.
func (s *Session) refreshLocalAddrs() {
	ip := s.protectedLocalIP()
	s.mu.Lock()
	det := s.det
	ph := s.ph
	var my punch.NATInfo
	if det != nil {
		s.applyPhysicalAddrsLocked(det, ip)
		my = s.buildPunchSelfLocked(det)
	}
	s.mu.Unlock()
	if ph != nil && det != nil {
		ph.UpdateSelf(my)
	}
}

func (s *Session) RefreshNetwork() {
	// If the physical interface bounced (e.g. Wi-Fi off 10s -> on), the old
	// signaling TCP socket may be half-open and silently swallow MsgPunchSync.
	// Probe it first with a short timeout so a dead socket triggers immediate
	// reconnectSignaling instead of stalling for minutes.
	s.mu.Lock()
	sig := s.sig
	s.mu.Unlock()
	if sig != nil {
		sig.VerifyAlive(1500 * time.Millisecond)
	}
	// Refresh both our local physical addresses and our public STUN mapping,
	// push the updated self-view into the punch engine, immediately probe peers
	// over the new interface, and announce the updated candidate to every peer.
	s.refreshLocalAddrs()
	s.refreshMapping()
	s.mu.Lock()
	det := s.det
	ph := s.ph
	var my punch.NATInfo
	if det != nil {
		my = s.buildPunchSelfLocked(det)
	}
	s.mu.Unlock()
	if ph != nil {
		if det != nil {
			ph.UpdateSelf(my)
		}
		ph.ProbeNow()
	}
	for _, id := range s.knownPeerIDs() {
		s.punchSync(id, false)
	}
}

// knownPeerIDs lists everyone this session has a record for, in no particular
// order -- a refresh has to reach all of them, and none of them cares about order.
func (s *Session) knownPeerIDs() []protocol.PeerID {
	s.mu.Lock()
	defer s.mu.Unlock()
	ids := make([]protocol.PeerID, 0, len(s.peers))
	for _, r := range s.peers {
		ids = append(ids, r.id)
	}
	return ids
}

// applyAnchor folds an address-only punch sync into what we already know about the
// peer and re-plans. A peer that re-dials behind a CGNAT otherwise leaves us
// hammering an address its carrier stopped using, with no signal to stop on.
func (s *Session) applyAnchor(peerID, addr string) {
	if peerID == "" || peerID == s.localID().String() || addr == "" {
		return
	}
	ua, err := net.ResolveUDPAddr("udp", addr)
	if err != nil {
		return
	}
	s.mu.Lock()
	r := s.peers[peerID]
	ph := s.ph
	if r == nil || ph == nil || (r.info.PublicAddr != nil && r.info.PublicAddr.String() == ua.String()) {
		s.mu.Unlock()
		return
	}
	info := r.info
	info.PublicAddr = ua
	r.info = info
	s.mu.Unlock()
	if id, perr := protocol.ParsePeerID(peerID); perr == nil {
		s.debugf("p2p: peer " + peerID[:8] + " re-announced anchor " + addr + ", re-planning")
		ph.AddPeer(id, info)
	}
}

// mergeCSV joins two address lists into one comma string, dropping duplicates so a
// server that advertises what the operator already configured does not probe twice.
func mergeCSV(existing string, add []string) string {
	seen := map[string]bool{}
	var out []string
	for _, p := range splitCSV(existing) {
		if !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	for _, p := range add {
		if p = trimOne(p); p != "" && !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	return strings.Join(out, ",")
}

func trimOne(s string) string {
	for len(s) > 0 && (s[0] == ' ' || s[0] == '	') {
		s = s[1:]
	}
	for len(s) > 0 && (s[len(s)-1] == ' ' || s[len(s)-1] == '	') {
		s = s[:len(s)-1]
	}
	return s
}

// splitCSV trims a comma-separated list into non-empty tokens.
func splitCSV(s string) []string {
	if s == "" {
		return nil
	}
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func localUDP(conn net.PacketConn) *net.UDPAddr {
	if a, ok := conn.LocalAddr().(*net.UDPAddr); ok {
		return a
	}
	return nil
}

// onSignaling handles inbound signaling frames.
func (s *Session) onSignaling(m protocol.Message) error {
	switch m.Type {
	case protocol.MsgMembers:
		s.syncMembers(m.Members)
	case protocol.MsgCandidate:
		if m.Candidate == nil {
			return nil
		}
		s.onPeerCandidate(m, true)
	case protocol.MsgPunchSync:
		// Same addressing update, deliberately without the restart semantics: the
		// sender is telling us where it is now, not that it has come back.
		if m.Candidate != nil {
			s.onPeerCandidate(m, false)
			return nil
		}
		s.applyAnchor(m.PeerID, m.AnchorAddr)
	case protocol.MsgError:
		s.emit(EventError, "", []byte(m.Error))
	}
	return nil
}

// syncMembers reconciles the room membership from the full member list.
func (s *Session) syncMembers(list []protocol.MemberInfo) {
	myID := s.localID().String()
	seen := make(map[string]bool, len(list))
	for _, mi := range list {
		if mi.PeerID == myID {
			continue // never treat ourselves as a peer
		}
		seen[mi.PeerID] = true
		ip := net.ParseIP(mi.VirtualIP)
		s.mu.Lock()
		r, ok := s.peers[mi.PeerID]
		if !ok {
			r = &remote{}
			if id, err := protocol.ParsePeerID(mi.PeerID); err == nil {
				r.id = id
			}
			s.peers[mi.PeerID] = r
		}
		if ip != nil {
			r.vip = ip
		}
		s.mu.Unlock()
		if !ok {
			s.onNewPeer(mi.PeerID)
		}
	}
	// leave detection
	s.mu.Lock()
	var gone []string
	for id := range s.peers {
		if !seen[id] {
			gone = append(gone, id)
		}
	}
	s.mu.Unlock()
	for _, id := range gone {
		s.onPeerLeave(id)
	}
}

// onNewPeer starts the candidate exchange with a newly discovered node.
func (s *Session) onNewPeer(idStr string) {
	s.mu.Lock()
	r := s.peers[idStr]
	vip := ""
	if r != nil && r.vip != nil {
		vip = r.vip.String()
	}
	s.mu.Unlock()

	s.emit(EventPeerJoined, vip, []byte(idStr))
	// send our candidate to them
	s.sendCandidateTo(idStr)
}

// onPeerCandidate feeds a received candidate into the punch engine and, when
// both sides advertise X25519 keys, derives the per-pair data-plane AEAD key.
func (s *Session) onPeerCandidate(m protocol.Message, restart bool) {
	sender := m.PeerID
	if sender == "" || sender == s.localID().String() {
		return
	}
	senderID, err := protocol.ParsePeerID(sender)
	if err != nil {
		return
	}
	c := m.Candidate
	info, err := candidateToNAT(c)
	if err != nil {
		return
	}
	// 对端公网地址和我们一样 = 两台挂在同一个 NAT 后面。计划据此只试 lan+public，
	// 不朝自家路由器喷上千个端口（见 planTargets 的同出口分支）。
	s.mu.Lock()
	var myPub net.IP
	if s.det != nil && s.det.MappedAddr != nil {
		myPub = s.det.MappedAddr.IP
	}
	s.mu.Unlock()
	if myPub != nil && info.PublicAddr != nil && info.PublicAddr.IP.Equal(myPub) {
		info.SameEgress = true
	}
	key := s.negotiateDataKey(senderID, c.X25519Pub)
	s.mu.Lock()
	// record the peer's virtual address and negotiated key
	r := s.peers[sender]
	if r == nil {
		r = &remote{id: senderID}
		s.peers[sender] = r
	}
	r.id = senderID
	if ip := net.ParseIP(c.VirtualIP); ip != nil {
		r.vip = ip
	}
	if key != nil {
		r.key = key
	}
	if c.X25519Pub != "" {
		r.wgPub = c.X25519Pub
	}
	// Remembered under the lock: applyAnchor merges a lightweight address-only sync
	// into exactly this record, so it must never be observed half-updated.
	r.info = info
	// A candidate for a peer we already consider connected means the far side
	// restarted: a node only (re)announces when it newly discovers us, and the
	// server forwards candidates verbatim without replaying them to anyone
	// already connected. Everything the old session produced -- the punched path,
	// the data key, the tunnel entry -- is then stale, even when the peer kept the
	// same X25519 key: a tunnel device rebuilt on the far side holds no session for
	// ours, so the entry has to be dropped and re-established rather than trusted.
	// Only a candidate means "newly discovered, so the old session is gone". An
	// anchor sync is the same peer telling us its address moved, and tearing the
	// link down for that made both sides re-announce to each other at loop rate.
	restarted := restart && (r.connected || r.wgApplied.pub != "")
	appliedPub := r.wgApplied.pub
	if restarted {
		r.connected = false
		r.transport = ""
		r.endpoint = ""
		r.wgApplied = tunnelPeer{}
	}
	// A candidate can also arrive after the link was already punched, with a
	// better endpoint -- or a fresh key after a rejoin -- than the one the tunnel
	// is using.
	tp, stalePub, needTunnel := s.tunnelPeer(sender, r)
	ph := s.ph
	s.mu.Unlock()
	s.tunMu.Lock()
	if restarted {
		s.dropTunnelPeerLocked(appliedPub)
	}
	s.tunMu.Unlock()
	if ph == nil {
		return
	}
	// Actionable diagnostic for the one case that can still defeat a symmetric
	// peer: its candidate set enumerates only one public IP AND it announced no
	// egress pool. If that IP is not the address it uses toward us (a
	// destination-rotating CGNAT), the spray has nothing correct to aim at and
	// the link will not connect (pure P2P: no relay to fall back to). Surface
	// the fix: configure more STUN observation points.
	if s.cfg.Debug && info.Type == stun.NatSymmetric && info.PoolCIDR == nil && len(info.CandidateIPs()) <= 1 {
		s.debugf("p2p: peer " + sender + " is symmetric but exposes a single candidate IP; " +
			"if punching fails, add more --stun-list observation points so its egress pool is enumerated")
	}
	if restart {
		ph.AddPeer(senderID, info)
	} else {
		ph.UpdatePeer(senderID, info)
	}
	if needTunnel {
		s.tunMu.Lock()
		s.dropTunnelPeerLocked(stalePub)
		s.applyTunnelPeersLocked([]tunnelPeer{tp})
		s.tunMu.Unlock()
	}
}

func (s *Session) onPeerConnected(id protocol.PeerID, transport, endpoint string) {
	if id == s.localID() {
		return
	}
	s.mu.Lock()
	r, ok := s.peers[id.String()]
	if !ok {
		r = &remote{id: id}
		s.peers[id.String()] = r
	}
	first := !r.connected
	oldTransport := r.transport
	r.connected = true
	r.transport = transport
	r.endpoint = endpoint
	idStr := id.String()
	tp, stalePub, needTunnel := s.tunnelPeer(idStr, r)
	vip := ""
	var vipIP net.IP
	if r.vip != nil {
		vip = r.vip.String()
		vipIP = r.vip
	}
	meshNode := s.mesh
	ph := s.ph
	peerID := id
	s.mu.Unlock()

	// register the direct link in the mesh so it can route through it
	if meshNode != nil && ph != nil {
		meshNode.AddLink(&mesh.Link{
			PeerID:    peerID,
			Vip:       vipIP,
			Transport: transport,
			Send: func(payload []byte) error {
				return s.sendSecure(peerID, payload)
			},
		})
	}
	if first {
		s.emit(EventPeerConnected, vip, []byte(transport))
	} else if oldTransport != "" && oldTransport != transport {
		s.emit(EventPathChanged, vip, []byte(transport))
	}
	s.tunMu.Lock()
	s.dropTunnelPeerLocked(stalePub)
	if needTunnel {
		s.applyTunnelPeersLocked([]tunnelPeer{tp})
	}
	s.tunMu.Unlock()
	if vipIP != nil {
		go s.watchHandshake(peerID)
	}
}

func (s *Session) onPeerLeave(idStr string) {
	s.mu.Lock()
	r := s.peers[idStr]
	delete(s.peers, idStr)
	meshNode := s.mesh
	ph := s.ph
	var vipIP net.IP
	var gonePub string
	if r != nil {
		// Remove the key that is actually in the tunnel, which is not always the
		// one last advertised: a candidate can arrive for a peer whose link has
		// not been punched yet, so nothing was ever installed for that key.
		gonePub = r.wgApplied.pub
		if r.vip != nil {
			vipIP = r.vip
		}
	}
	s.mu.Unlock()
	vip := ""
	if vipIP != nil {
		vip = vipIP.String()
	}
	if ph != nil {
		if id, err := protocol.ParsePeerID(idStr); err == nil {
			ph.RemovePeer(id)
			if meshNode != nil {
				meshNode.RemoveLink(id)
			}
		}
	}
	s.emit(EventPeerLeft, vip, []byte(idStr))
	s.tunMu.Lock()
	stillUsed := false
	if gonePub != "" {
		s.mu.Lock()
		for _, other := range s.peers {
			if other.wgApplied.pub == gonePub {
				stillUsed = true
				break
			}
		}
		s.mu.Unlock()
	}
	if !stillUsed {
		s.dropTunnelPeerLocked(gonePub)
	}
	s.tunMu.Unlock()
}

// buildCandidate assembles this peer's punching candidate.
func (s *Session) buildCandidate() *protocol.Candidate {
	s.mu.Lock()
	defer s.mu.Unlock()
	det := s.det
	c := &protocol.Candidate{
		NATType:     string(stun.NatUnknown),
		PrivateAddr: "",
		PortDelta:   0,
	}
	if s.vip != nil {
		c.VirtualIP = s.vip.String()
	}
	if det != nil {
		c.NATType = string(det.NATType)
		c.PortDelta = det.PortDelta
		c.PortStep = det.PortStep
		if det.MappedAddr != nil {
			// Smuggle the observation-point IPs (destination-rotating CGNAT)
			// into the string field the server forwards verbatim, as
			// "ip:port,ip2,ip3". A peer that understands them sprays each;
			// anything else only ever sees the first token.
			c.PublicAddr = det.MappedAddr.String()
			for _, ip := range det.ObservedIPs {
				if ip == nil || ip.Equal(det.MappedAddr.IP) {
					continue
				}
				c.PublicAddr += "," + ip.String()
			}
			// Announce the egress POOL, not just the sampled addresses. A
			// carrier CGNAT re-dials inside a contiguous block and only shows a
			// few of its IPs to any STUN point, so the address it uses toward a
			// given peer is often absent from the sample above. Carriers pick
			// that address by destination and no fixed observation list can
			// guarantee seeing it, but the block can be inferred from the
			// sampled addresses: advertise their smallest covering prefix as a
			// CIDR token and let the easy side spray the whole block. Tokens
			// containing "/" are ignored by older peers, so this stays on the
			// verbatim-forwarded string field and needs no server redeploy.
			if pool := coveringPrefix(det); pool != nil {
				c.PublicAddr += "," + pool.String()
			}
		}
		if det.LocalAddr != nil {
			c.PrivateAddr = det.LocalAddr.String()
		}
		// Separate field, not another token in PublicAddr: a mapping has its own
		// port, and peers that predate it must still read the address list.
		if det.UPnPAddr != nil {
			c.UPnPAddr = det.UPnPAddr.String()
		}
		if det.IPv6Addr != nil {
			c.IPv6Addr = det.IPv6Addr.String()
		}
		if len(det.LocalCIDRs) > 0 {
			// Never announce the mesh subnet or the virtual address as a LAN: a peer
			// that reads them as physical would classify traffic coming back through
			// our own TUN as a same-link path.
			for _, cidr := range det.LocalCIDRs {
				if ip, _, err := net.ParseCIDR(cidr); err == nil && insideNet(s.ipnet, ip) {
					continue
				}
				c.PrivateCIDRs = append(c.PrivateCIDRs, cidr)
			}
		}
		// Allocator behaviour is only worth announcing when it was measured.
		c.PortPreserve = det.PortPreserve
		c.PortPreserveOffset = det.PortPreserveOffset
		c.PortBlockMin = det.PortBlockMin
		c.PortBlockMax = det.PortBlockMax
		// enumerateLocalAddrs puts the primary first, and the primary already
		// travels in PrivateAddr; the rest are the extra interfaces.
		for _, a := range det.LocalAddrs {
			if a == nil || (det.LocalAddr != nil && a.IP.Equal(det.LocalAddr.IP)) {
				continue
			}
			if insideNet(s.ipnet, a.IP) {
				continue
			}
			c.ExtraPrivateAddrs = append(c.ExtraPrivateAddrs, a.String())
		}
	}
	c.X25519Pub = dataPublicHex(s.x25519)
	return c
}

func candidateToNAT(c *protocol.Candidate) (punch.NATInfo, error) {
	info := punch.NATInfo{
		Type:      stun.NATType(c.NATType),
		PortDelta: c.PortDelta,
		PortStep:  c.PortStep,
	}
	var err error
	if c.PublicAddr != "" {
		// The sender may smuggle extra observation-point IPs after the primary
		// address as a comma list, carried in this string field so an older
		// signaling server that forwards Candidate verbatim still delivers
		// them. First token is the primary ip:port; the rest are bare IPs.
		primary, extras := splitCandidateAddr(c.PublicAddr)
		if info.PublicAddr, err = net.ResolveUDPAddr("udp", primary); err != nil {
			return info, err
		}
		for _, e := range extras {
			if strings.IndexByte(e, '/') >= 0 {
				// An announced egress pool (CIDR). Older senders never emit
				// it; peers that do not expand it simply ignore it.
				if _, ipnet, err := net.ParseCIDR(e); err == nil {
					info.PoolCIDR = ipnet
				}
				continue
			}
			if ip := net.ParseIP(e); ip != nil {
				info.PublicIPs = append(info.PublicIPs, ip)
			}
		}
	}
	if c.PrivateAddr != "" {
		if info.PrivateAddr, err = net.ResolveUDPAddr("udp", c.PrivateAddr); err != nil {
			return info, err
		}
	}
	// A gateway-mapped address the peer pinned on its router. A bad value is
	// dropped rather than failing the candidate: it is an extra bet, and losing
	// it must not cost the addresses we did parse.
	if c.UPnPAddr != "" {
		if ua, upErr := net.ResolveUDPAddr("udp", c.UPnPAddr); upErr == nil {
			info.UPnPAddr = ua
		}
	}
	if c.IPv6Addr != "" {
		if ua, eErr := net.ResolveUDPAddr("udp6", c.IPv6Addr); eErr == nil && ua.IP != nil {
			info.IPv6Addr = ua
		}
	}
	// Subnets the peer shares with us, so the LAN shortcut is decided by the real
	// mask rather than the third octet. Bad entries are dropped: the list is an
	// optimisation, and a malformed one must not lose the candidate.
	if len(c.PrivateCIDRs) > 0 {
		info.PrivateCIDRs = parseCIDRs(c.PrivateCIDRs)
	}
	for _, s := range c.ExtraPrivateAddrs {
		if ua, aErr := net.ResolveUDPAddr("udp", s); aErr == nil && ua.IP != nil {
			info.ExtraPrivateAddrs = append(info.ExtraPrivateAddrs, ua)
		}
	}
	info.PortPreserve = c.PortPreserve
	info.PortPreserveOffset = c.PortPreserveOffset
	info.PortBlockMin = c.PortBlockMin
	info.PortBlockMax = c.PortBlockMax
	return info, nil
}

// parseCIDRs turns CIDR strings into networks, skipping anything unparseable.
func parseCIDRs(list []string) []*net.IPNet {
	var out []*net.IPNet
	for _, s := range list {
		if _, n, err := net.ParseCIDR(s); err == nil {
			out = append(out, n)
		}
	}
	return out
}

// insideNet reports whether an address belongs to the given subnet. It exists to
// keep the room's virtual addresses out of the physical-address announcements:
// enumerateLocalAddrs sees the tunnel adapter as just another interface, and a
// peer that reads a mesh VIP as a LAN address would classify the echo of its own
// tunnelled traffic as a same-link path -- a route that dies when the adapter
// closes, and tiers never go down.
func insideNet(n *net.IPNet, ip net.IP) bool {
	return n != nil && ip != nil && n.Contains(ip)
}

// splitCandidateAddr separates a candidate public address ("ip:port" optionally
// followed by ",ip2,ip3" observation-point extras) into its primary token and
// the extra bare-IP tokens.
func splitCandidateAddr(s string) (string, []string) {
	idx := strings.IndexByte(s, ',')
	if idx < 0 {
		return s, nil
	}
	head := s[:idx]
	var extras []string
	for _, part := range strings.Split(s[idx+1:], ",") {
		if part != "" {
			extras = append(extras, part)
		}
	}
	return head, extras
}

// coveringPrefix returns the peer's announced egress pool: the smallest prefix
// covering its mapped address and every STUN-observed address. The CGNAT block
// is inferable from clustered samples even though the specific egress IP used
// toward a given peer was never observed, so the easy peer can spray the whole
// block. nil means there is nothing to expand. The logic lives in one place
// (stun.Detection.CoveringPool) so nat-check reports exactly what a session
// would advertise.
func coveringPrefix(det *stun.Detection) *net.IPNet {
	return det.CoveringPool()
}

// emit dispatches an event to the listener.
func (s *Session) emit(event int, peerID string, data []byte) {
	s.l.OnEvent(event, peerID, data)
}

// debugf reports an internal failure only when verbose flow logging is on.
func (s *Session) debugf(msg string) {
	if s.cfg.Debug {
		s.emit(EventDebug, "", []byte(msg))
	}
}
