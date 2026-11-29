package stun

import (
	"fmt"
	"net"
	"time"
)

// NATType classifies the behaviour of the network address translation in
// front of the client.
type NATType string

// NAT types.
const (
	NatOpen               NATType = "open"
	NatFullCone           NATType = "full_cone"
	NatRestrictedCone     NATType = "restricted_cone"
	NatPortRestrictedCone NATType = "port_restricted_cone"
	NatSymmetric          NATType = "symmetric"
	// NatCone means the NAT repeats one mapping for every destination (so it is
	// cone, which is all hole punching needs to know) but the inbound filter
	// level was never measured: grading full vs address vs port restricted
	// requires the server to answer from a second port and a second IP, and a
	// combined server normally has neither. Reporting a guessed subtype is what
	// made a single-port deployment claim "port restricted" everywhere.
	NatCone NATType = "cone"
	// NatUnmeasurable means filtering was at least port-dependent, but no
	// alternate destination answered, so cone and symmetric were never told
	// apart. Treat it as "may well be symmetric", not as cone.
	NatUnmeasurable NATType = "unmeasurable"
	NatUnknown      NATType = "unknown"
	NatBlocked      NATType = "blocked"
)

// Detection holds the result of a NAT classification.
type Detection struct {
	NATType NATType
	// MappedAddr is the public mapping observed for the primary STUN server.
	MappedAddr *net.UDPAddr
	// LocalAddr is the address of the client socket.
	LocalAddr *net.UDPAddr
	// LocalAddrs lists the same socket port on every active non-loopback IPv4
	// interface, so a multi-homed host (VPN adapter, phone hotspot, VMware,
	// wired plus Wi-Fi) can offer a same-LAN path on whichever network the peer
	// actually shares with it.
	LocalAddrs []*net.UDPAddr
	// LocalCIDRs are the interface subnets those addresses live on (for example
	// "192.168.10.5/24"), paired with LocalAddrs. A /29 carrier link and a /24
	// office VLAN are both real local links, and guessing the mask from the
	// first three octets gets both wrong.
	LocalCIDRs []string
	// PortDelta is the per-mapping port increment observed for a symmetric
	// NAT (0 when not symmetric or not measurable).
	PortDelta int
	// Secondary records which alternate destination produced the comparison
	// that decided a symmetric/port-restricted classification. Empty means no
	// alternate destination was usable.
	Secondary string
	// PortStep is how far this NAT's public port moves per new binding
	// (0 = not measured or not predictable). It is the number symmetric NAT
	// port prediction needs: the increment is per binding, not per destination,
	// so it can only be learned by creating several sockets.
	PortStep int
	// PortPreserve reports a port-preserving allocator: the public port keeps the
	// same offset from the local source port, so a peer can compute our external
	// port from the local one instead of searching. Measured, never assumed; false
	// when the samples were too few or too scattered to conclude.
	PortPreserve bool
	// PortPreserveOffset is that constant mapped-minus-local port offset, valid
	// only when PortPreserve is true.
	PortPreserveOffset int
	// PortBlockMin/PortBlockMax bound the block this NAT allocates ports inside
	// (port-block allocation). Zero means no block was established; a narrow block
	// is what makes a blind spray tractable: aim inside it instead of 1..65535.
	PortBlockMin int
	PortBlockMax int
	// ObservedIPs is the set of distinct public IPv4 addresses this host was
	// seen at across the primary and every alternate destination that answered
	// (index 0 is the primary mapping). A CGNAT that rotates its egress address
	// per destination yields several; the easy peer sprays at all of them so a
	// destination-dependent mapping can still be collided with.
	ObservedIPs []net.IP
	// FilterMeasured reports whether the cone subtype (full / address / port
	// restricted) was actually observed rather than assumed.
	FilterMeasured bool
	// UPnPAddr is a UDP mapping this host pinned on its own gateway through
	// NAT-PMP or UPnP IGD, if it managed to. It is a reachable address that
	// does not depend on outbound traffic first, so peers can hit it cold.
	UPnPAddr *net.UDPAddr
	// IPv6Addr is a globally reachable IPv6 address observed for this host. A
	// dual-stack peer can talk to it directly, bypassing the IPv4 CGNAT entirely.
	IPv6Addr *net.UDPAddr
	// Note carries the caveat for what could not be tested, so a reader of the
	// log knows how far to trust NATType.
	Note string
}

// PublicAddr returns the mapped public address as a host:port string.
// applyPattern folds the allocator measurement into the detection result. Each
// field stays zero when the samples could not support it, so a peer never acts on
// a guess that was never measured.
func (d *Detection) applyPattern(pat PortPattern) {
	d.PortStep = pat.PortStep
	d.PortPreserve = pat.PortPreserve
	d.PortPreserveOffset = pat.PortPreserveOffset
	if len(pat.SamplePorts) >= 2 && pat.BlockMin > 0 && pat.BlockMax >= pat.BlockMin {
		d.PortBlockMin = pat.BlockMin
		d.PortBlockMax = pat.BlockMax
	}
}

func (d *Detection) PublicAddr() string {
	if d.MappedAddr == nil {
		return ""
	}
	return d.MappedAddr.String()
}

// CoveringPool returns the smallest IPv4 prefix that contains the mapped
// address and every observed egress address. A destination-rotating CGNAT only
// shows STUN a few of the public IPs in its contiguous block, so the address it
// uses toward a particular peer is often absent from the sample -- but the
// block is inferable from the clustered samples. Advertising this prefix lets
// the easy peer spray the whole block instead of guessing the one egress IP.
// Returns nil when there is nothing to expand (fewer than two distinct IPv4
// addresses) or when the samples are too far apart to be one carrier block
// (covering prefix shorter than /20), so an absurd range is never announced.
// poolMaxHosts bounds the block CoveringPool will announce: 64 addresses is what
// one spray round can actually walk. Wider blocks cannot be covered inside the
// connect window, and announcing them only multiplies the target count.
const poolMaxHosts = 64

// CoveringPool announces the block of at most poolMaxHosts addresses that holds
// the largest number of the sampled egress addresses.
//
// The old form took the longest common prefix over every sample, which one
// outlier destroys: the field sample {223.104.77.183, .68.177, .68.179, .68.183}
// collapses to 223.104.64.0/20 -- 4096 addresses, unsprayable -- when the three
// .68 addresses are a /29 (176-183) and .77.183 simply belongs to another
// destination bucket. Most-samples-in-a-small-block keeps the useful cluster and
// still covers the Unicom case, whose four samples straddle several /29s but sit
// together in one /27. Addresses left out of the block are not lost: they are
// published individually as sampled candidates and sprayed at full window.
func (d *Detection) CoveringPool() *net.IPNet {
	if d.MappedAddr == nil {
		return nil
	}
	ips := make([]net.IP, 0, len(d.ObservedIPs)+1)
	seen := map[string]bool{}
	add := func(ip net.IP) {
		ip4 := ip.To4()
		if ip4 == nil || seen[ip4.String()] {
			return
		}
		seen[ip4.String()] = true
		ips = append(ips, ip4)
	}
	if d.MappedAddr != nil {
		add(d.MappedAddr.IP)
	}
	for _, ip := range d.ObservedIPs {
		add(ip)
	}
	if len(ips) < 2 {
		return nil
	}

	bestMembers := 1
	bestOnes := 0
	var bestBase uint32
	// ones = 32-log2(poolMaxHosts) is the widest announceable block. Tighter
	// prefixes are scanned first so an equal member count resolves to the smaller,
	// cheaper block, and an equal (members, ones) pair resolves to the lowest base
	// rather than to whatever Go's map iteration happens to yield.
	for ones := 32; ones >= 32-bitsOf(poolMaxHosts); ones-- {
		mask := uint32(0xFFFFFFFF) << (32 - ones)
		counts := make(map[uint32]int, len(ips))
		for _, ip := range ips {
			counts[u32(ip)&mask]++
		}
		var best uint32
		n := 0
		for base, c := range counts {
			if c > n || (c == n && base < best) {
				best, n = base, c
			}
		}
		if n > bestMembers {
			bestMembers, bestOnes, bestBase = n, ones, best
		}
	}
	if bestOnes == 0 {
		return nil
	}
	mask := net.CIDRMask(bestOnes, 32)
	return &net.IPNet{
		IP:   net.IPv4(byte(bestBase>>24), byte(bestBase>>16), byte(bestBase>>8), byte(bestBase)).Mask(mask),
		Mask: mask,
	}
}

// bitsOf returns the number of bits needed to count n hosts, so a 64-host block
// is a /26.
func bitsOf(n int) int {
	bits := 0
	for n > 1 {
		n >>= 1
		bits++
	}
	return bits
}

func u32(ip net.IP) uint32 {
	ip4 := ip.To4()
	if ip4 == nil {
		return 0
	}
	return uint32(ip4[0])<<24 | uint32(ip4[1])<<16 | uint32(ip4[2])<<8 | uint32(ip4[3])
}

// Method explains what the classification actually rested on, which is the
// first thing to look at when a peer's punching plan seems wrong: a symmetric
// NAT only ever shows up if an alternate destination answered.
func (d *Detection) Method() string {
	var s string
	switch {
	case d.NATType == NatSymmetric:
		s = fmt.Sprintf("second destination %s gave a different mapping (delta %+d)", d.Secondary, d.PortDelta)
	case d.NATType == NatPortRestrictedCone:
		s = fmt.Sprintf("second destination %s repeated the mapping, change-port answer dropped", d.Secondary)
	case d.NATType == NatFullCone:
		s = "change-IP answer arrived: no address filtering"
	case d.NATType == NatRestrictedCone:
		s = "change-IP answer dropped: address-filtered but not port-filtered"
	case d.NATType == NatCone:
		s = fmt.Sprintf("second destination %s repeated the mapping", d.Secondary)
	case d.NATType == NatUnmeasurable:
		s = "no alternate destination answered"
	}
	if d.PortStep != 0 {
		s += fmt.Sprintf("; port step %+d per new binding", d.PortStep)
	}
	if d.Note != "" {
		s += "; " + d.Note
	}
	return s
}

// localIPFor returns the local IPv4 address the OS would use to reach server.
func localIPFor(server *net.UDPAddr) net.IP {
	if server == nil {
		return nil
	}
	c, err := net.DialUDP("udp", nil, server)
	if err != nil {
		return nil
	}
	defer c.Close()
	if a, ok := c.LocalAddr().(*net.UDPAddr); ok {
		return a.IP
	}
	return nil
}

// Detect runs the RFC 3489 style test sequence and classifies the NAT.
//
// With a single-IP STUN server the change-IP test is never answered, so
// full-cone is conservatively reported as port-restricted cone (the two behave
// the same for hole punching). The cone/symmetric distinction does not depend
// on the server having a second port: an alternate destination from
// DefaultSecondaries is enough, and if none of them answers the result is
// NatUnmeasurable rather than a guess.
// enumerateLocalAddrs returns the given port on every active non-loopback IPv4
// interface address, plus those interfaces' subnets. The primary address is
// first so a caller that only uses the head of the list keeps behaving as
// before. Link-local addresses are skipped: they cannot be reached by a peer
// across the gateway, so offering them only adds a dead candidate.
func enumerateLocalAddrs(port int, primary *net.UDPAddr) ([]*net.UDPAddr, []string) {
	if port <= 0 {
		return nil, nil
	}
	var addrs []*net.UDPAddr
	var cidrs []string
	seenIP := map[string]bool{}
	if primary != nil && primary.IP != nil && !primary.IP.IsUnspecified() {
		if ip4 := primary.IP.To4(); ip4 != nil {
			seenIP[ip4.String()] = true
			addrs = append(addrs, &net.UDPAddr{IP: ip4, Port: port})
		}
	}
	ifaces, err := net.Interfaces()
	if err != nil {
		return addrs, cidrs
	}
	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		ifAddrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, a := range ifAddrs {
			ipNet, ok := a.(*net.IPNet)
			if !ok || ipNet.IP == nil {
				continue
			}
			ip4 := ipNet.IP.To4()
			if ip4 == nil || ip4.IsLoopback() || ip4.IsLinkLocalUnicast() {
				continue
			}
			cidrs = append(cidrs, (&net.IPNet{IP: ip4, Mask: ipNet.Mask}).String())
			if !seenIP[ip4.String()] {
				seenIP[ip4.String()] = true
				addrs = append(addrs, &net.UDPAddr{IP: ip4, Port: port})
			}
		}
	}
	return addrs, cidrs
}

func (c *Client) Detect() (*Detection, error) {
	// Test I: plain binding to primary.
	t1, _, err := c.BindRequest(false, false)
	if err != nil {
		return nil, err
	}
	mapped1, err := t1.MappedAddress()
	if err != nil {
		return nil, fmt.Errorf("stun: %w", err)
	}
	local := c.Conn.LocalAddr()
	localUDP, _ := local.(*net.UDPAddr)
	// A socket bound to 0.0.0.0 reports a wildcard local IP. Resolve the
	// concrete source IP used to reach the STUN server so same-LAN peers can
	// find each other via the private-network shortcut.
	if localUDP != nil && (localUDP.IP == nil || localUDP.IP.IsUnspecified()) {
		if ip := localIPFor(c.Server); ip != nil {
			localUDP = &net.UDPAddr{IP: ip, Port: localUDP.Port}
		}
	}
	var localAddrs []*net.UDPAddr
	var localCIDRs []string
	if localUDP != nil && localUDP.Port > 0 {
		localAddrs, localCIDRs = enumerateLocalAddrs(localUDP.Port, localUDP)
	}
	d := &Detection{
		NATType:    NatUnknown,
		MappedAddr: mapped1,
		LocalAddr:  localUDP,
		LocalAddrs: localAddrs,
		LocalCIDRs: localCIDRs,
	}

	// Not behind a NAT: public mapping equals local socket address.
	if localUDP != nil && mapped1.IP.Equal(localUDP.IP) && mapped1.Port == localUDP.Port {
		d.NATType = NatOpen
		return d, nil
	}

	// Test III: ask the server to answer from its port+1. A reply proves the
	// NAT does not filter by source port. Silence proves nothing on its own:
	// a combined signaling+STUN server usually listens on one UDP port
	// only, so there may be nobody to answer from port+1 even on a full-cone
	// network. The alternate loop below records whether server:port+1 ever
	// answered and grades the cone subtype from that instead of guessing.
	// Use a bounded short timeout so a single-port server never stalls connect
	// latency for multiple seconds before concurrent secondary probing runs.
	t3Timeout := c.Timeout
	if t3Timeout <= 0 || t3Timeout > 400*time.Millisecond {
		t3Timeout = 400 * time.Millisecond
	}
	t3, _, _ := c.bindRequestWith(false, true, t3Timeout, 1)
	if t3 != nil {
		// Not port-filtered. Telling full cone from address-restricted cone
		// needs a reply from a *second server address*, which a single-address
		// deployment cannot produce.
		t2, _, _ := c.bindRequestWith(true, false, t3Timeout, 1)
		if t2 != nil {
			d.NATType = NatFullCone
			d.FilterMeasured = true
		} else {
			d.NATType = NatCone
			d.Note = "not port-filtered; full vs address-restricted needs a second server address"
		}
		return d, nil
	}

	// Filtering is port-dependent: either port-restricted cone or symmetric.
	// Probe every alternate destination concurrently on c.Conn so reachable STUN
	// servers answer within one round trip instead of timing out sequentially
	// behind closed server:port+1 or blocked public entries.
	secTimeout := c.SecondaryTimeout
	if secTimeout <= 0 {
		secTimeout = 1200 * time.Millisecond
	}
	altAnswered := false
	answered := false
	differs := false
	delta := 0
	firstSec := ""
	observed := []net.IP{}
	seen := map[string]bool{}
	if mapped1.IP != nil {
		seen[mapped1.IP.String()] = true
		observed = append(observed, mapped1.IP)
	}
	// Enumerate the whole configured STUN list in parallel (from ephemeral
	// sockets) while the shared-socket classification runs concurrently.
	altAddrs := c.secondaryAddrs()
	obsDone := make(chan []net.IP, 1)
	go func() {
		per := secTimeout / 2
		if per < 300*time.Millisecond {
			per = secTimeout
		}
		obsDone <- c.observeEgressIPs(altAddrs, per, secTimeout)
	}()
	results := c.ConcurrentBindAll(altAddrs, secTimeout)
	for _, res := range results {
		if res.Mapped == nil {
			continue
		}
		answered = true
		fromServerAltPort := c.Server != nil && res.Server != nil && res.Server.IP != nil &&
			res.Server.IP.Equal(c.Server.IP) && res.Server.Port == c.Server.Port+1
		if fromServerAltPort {
			altAnswered = true
			firstSec = res.Server.String()
		} else if firstSec == "" && res.Server != nil {
			firstSec = res.Server.String()
		}
		m4 := res.Mapped
		if m4.IP != nil && !seen[m4.IP.String()] {
			seen[m4.IP.String()] = true
			observed = append(observed, m4.IP)
		}
		if m4.Port != mapped1.Port || !m4.IP.Equal(mapped1.IP) {
			if !differs {
				delta = m4.Port - mapped1.Port
			}
			differs = true
		}
	}
	// Fold in every egress IP the parallel multi-STUN sweep found, so the
	// published candidate set covers the full configured observation list.
	for _, ip := range <-obsDone {
		if ip != nil && !seen[ip.String()] {
			seen[ip.String()] = true
			observed = append(observed, ip)
		}
	}
	d.ObservedIPs = prioritizeObservedIPs(mapped1.IP, observed)
	localPort := 0
	if localUDP != nil {
		localPort = localUDP.Port
	}
	if differs {
		d.NATType = NatSymmetric
		d.Secondary = firstSec
		d.PortDelta = delta
		d.applyPattern(c.measurePatternWithPrimary(localPort, mapped1.Port))
		return d, nil
	}
	if answered {
		d.Secondary = firstSec
		// Cone: every alternate that answered repeated the primary mapping.
		// Grading the inbound filter needs the change-port test to have been
		// possible, and the only evidence that it was is the server's second
		// port answering.
		if altAnswered {
			d.NATType = NatPortRestrictedCone
			d.FilterMeasured = true
		} else {
			d.NATType = NatCone
			d.Note = "inbound filter level untested: nothing answered from the server's second port"
		}
		return d, nil
	}

	// No alternate destination answered, so the mapping was never observed
	// against a second destination. Guessing "port restricted" here is what
	// makes a symmetric NAT get the wrong punching plan: report the ambiguity
	// and let the strategy probe for both.
	d.NATType = NatUnmeasurable
	d.applyPattern(c.measurePatternWithPrimary(localPort, mapped1.Port))
	return d, nil
}

// prioritizeObservedIPs keeps primary first and orders candidates in the same
// /16 prefix ahead of distant/outlier addresses (such as cross-border STUN
// paths), so rotating-window spray probes the peer's main carrier block first.
func prioritizeObservedIPs(primary net.IP, ips []net.IP) []net.IP {
	if len(ips) <= 2 || primary == nil {
		return ips
	}
	p4 := primary.To4()
	if p4 == nil {
		return ips
	}
	p16 := u32(p4) & 0xFFFF0000
	same := make([]net.IP, 0, len(ips))
	other := make([]net.IP, 0, len(ips))
	for _, ip := range ips {
		ip4 := ip.To4()
		if ip4 != nil && ip4.Equal(p4) {
			continue
		}
		if ip4 != nil && (u32(ip4)&0xFFFF0000) == p16 {
			same = append(same, ip)
		} else {
			other = append(other, ip)
		}
	}
	out := make([]net.IP, 0, len(ips))
	out = append(out, p4)
	out = append(out, same...)
	out = append(out, other...)
	return out
}
