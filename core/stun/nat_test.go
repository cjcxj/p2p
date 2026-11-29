package stun

import (
	"fmt"
	"net"
	"strconv"
	"sync/atomic"
	"testing"
	"time"
)

// fakeResponder answers plain binding requests with a fixed mapped address.
// That is what a client sees through a NAT: the address the server reports has
// nothing to do with the socket the request came from.
type fakeResponder struct {
	conn       *net.UDPConn
	mappedPort int
	plainOnly  bool
}

func newFakeResponder(t *testing.T, mappedPort int, plainOnly bool) *fakeResponder {
	t.Helper()
	conn, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	return newFakeResponderOn(t, conn, mappedPort, plainOnly)
}

// newFakeResponderOn serves an already bound socket, so a test can pin a
// responder to an exact port -- which the cone subtype needs, because the
// question "did the server answer from port+1?" is only well defined when the
// test controls what lives at port+1.
func newFakeResponderOn(t *testing.T, conn *net.UDPConn, mappedPort int, plainOnly bool) *fakeResponder {
	t.Helper()
	f := &fakeResponder{conn: conn, mappedPort: mappedPort, plainOnly: plainOnly}
	t.Cleanup(func() { conn.Close() })
	go func() {
		buf := make([]byte, 2048)
		for {
			n, src, err := conn.ReadFrom(buf)
			if err != nil {
				return
			}
			msg, err := Decode(buf[:n])
			if err != nil || msg.Type != BindingRequest {
				continue
			}
			changeIP, changePort, ok := msg.ChangeRequest()
			if f.plainOnly && ok && (changeIP || changePort) {
				continue // a single-port deployment stays silent
			}
			resp := NewBindingSuccess(msg.TID)
			resp.SetXORMappedAddress(net.IPv4(127, 0, 0, 1), f.mappedPort)
			if ua, ok := src.(*net.UDPAddr); ok {
				conn.WriteToUDP(resp.Encode(), ua)
			}
		}
	}()
	return f
}

func (f *fakeResponder) addr() *net.UDPAddr {
	return f.conn.LocalAddr().(*net.UDPAddr)
}

// newFakeResponderMapped is a responder that reports a chosen public IP (not
// just 127.0.0.1) so a test can emulate a destination-rotating CGNAT: the same
// client is seen at a different address by each observation point.
func newFakeResponderMapped(t *testing.T, mappedIP string, mappedPort int) *fakeResponder {
	t.Helper()
	conn, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { conn.Close() })
	ip := net.ParseIP(mappedIP)
	go func() {
		buf := make([]byte, 2048)
		for {
			n, src, err := conn.ReadFrom(buf)
			if err != nil {
				return
			}
			msg, err := Decode(buf[:n])
			if err != nil || msg.Type != BindingRequest {
				continue
			}
			if _, _, ok := msg.ChangeRequest(); ok {
				continue // single-port, change-request stays silent
			}
			resp := NewBindingSuccess(msg.TID)
			resp.SetXORMappedAddress(ip, mappedPort)
			if ua, ok := src.(*net.UDPAddr); ok {
				conn.WriteToUDP(resp.Encode(), ua)
			}
		}
	}()
	return &fakeResponder{conn: conn, mappedPort: mappedPort, plainOnly: true}
}

func (f *fakeResponder) hostPort() string {
	return net.JoinHostPort("127.0.0.1", strconv.Itoa(f.addr().Port))
}

func detectAgainst(t *testing.T, primary *fakeResponder, secondaries []string) *Detection {
	t.Helper()
	conn, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatalf("client socket: %v", err)
	}
	defer conn.Close()
	c := &Client{
		Conn:             conn,
		Server:           primary.addr(),
		Retries:          0,
		Timeout:          400 * time.Millisecond,
		Secondaries:      secondaries,
		SecondaryTimeout: 400 * time.Millisecond,
	}
	det, err := c.Detect()
	if err != nil {
		t.Fatalf("detect: %v", err)
	}
	return det
}

// A STUN server that listens on one UDP port -- which is how a combined
// signaling+STUN+relay deployment normally runs -- cannot tell a symmetric NAT
// from a cone one by itself. Before the alternate-destination list existed,
// that case silently fell through to "port_restricted_cone" and every
// symmetric peer got the wrong punching plan.
// consecutiveResponders binds two responders on two adjacent UDP ports, which
// is how a test emulates "the server also answers from port+1".
func consecutiveResponders(t *testing.T, mappedA, mappedB int) (*fakeResponder, *fakeResponder) {
	t.Helper()
	stride := int(time.Now().UnixNano()%900) * 2
	for port := 40000 + stride; port < 60000; port += 2 {
		ca, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: port})
		if err != nil {
			continue
		}
		cb, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: port + 1})
		if err != nil {
			ca.Close()
			continue
		}
		a := newFakeResponderOn(t, ca, mappedA, true)
		b := newFakeResponderOn(t, cb, mappedB, true)
		t.Cleanup(func() { ca.Close(); cb.Close() })
		return a, b
	}
	t.Fatal("no two consecutive free UDP ports")
	return nil, nil
}

func TestDetectUsesAlternateDestinations(t *testing.T) {
	primary := newFakeResponder(t, 41000, true)

	t.Run("same mapping from a second destination is cone", func(t *testing.T) {
		alt := newFakeResponder(t, 41000, true)
		det := detectAgainst(t, primary, []string{alt.hostPort()})
		// The grade depends only on whether the server's own second port was
		// reachable, and here it was not: an unrelated host answered.
		if det.NATType != NatCone && det.NATType != NatPortRestrictedCone {
			t.Fatalf("NAT type = %s, want a cone result (%s)", det.NATType, det.Method())
		}
		if det.Secondary != alt.addr().String() {
			t.Errorf("secondary = %q, want the destination that answered", det.Secondary)
		}
	})

	t.Run("different mapping per destination is symmetric", func(t *testing.T) {
		alt := newFakeResponder(t, 41012, true)
		det := detectAgainst(t, primary, []string{alt.hostPort()})
		if det.NATType != NatSymmetric {
			t.Fatalf("NAT type = %s, want %s", det.NATType, NatSymmetric)
		}
		if det.PortDelta != 12 {
			t.Errorf("port delta = %d, want 12", det.PortDelta)
		}
	})

	t.Run("no second destination is an unmeasured result, not a guess", func(t *testing.T) {
		dead := newFakeResponder(t, 41000, true)
		addr := dead.addr().Port
		dead.conn.Close()
		det := detectAgainst(t, primary, []string{fmt.Sprintf("127.0.0.1:%d", addr)})
		if det.NATType != NatUnmeasurable {
			t.Fatalf("NAT type = %s, want %s", det.NATType, NatUnmeasurable)
		}
		if det.Method() != "no alternate destination answered" {
			t.Errorf("method = %q", det.Method())
		}
	})

	t.Run("first reachable alternate decides", func(t *testing.T) {
		dead := newFakeResponder(t, 41000, true)
		deadPort := dead.addr().Port
		dead.conn.Close()
		alt := newFakeResponder(t, 41003, true)
		det := detectAgainst(t, primary, []string{
			fmt.Sprintf("127.0.0.1:%d", deadPort),
			alt.hostPort(),
		})
		if det.NATType != NatSymmetric || det.PortDelta != 3 {
			t.Fatalf("NAT type = %s delta = %d, want symmetric delta 3", det.NATType, det.PortDelta)
		}
	})
}

// Grading full vs address vs port restricted rests on the change-port test,
// and that test is only evidence when something can answer from the server's
// second port. A single-port deployment used to report every cone network as
// "port_restricted_cone", which is what made a home router look stricter than
// it is and hid whether a symmetric peer's first probe can reach it at all.
func TestConeSubtypeNeedsSecondServerPort(t *testing.T) {
	t.Run("second server port answers, subtype is graded", func(t *testing.T) {
		primary, altPort := consecutiveResponders(t, 42000, 42000)
		det := detectAgainst(t, primary, nil)
		if det.NATType != NatPortRestrictedCone {
			t.Fatalf("NAT type = %s, want %s (%s)", det.NATType, NatPortRestrictedCone, det.Method())
		}
		if !det.FilterMeasured {
			t.Error("FilterMeasured = false, want the grade to be evidence-based")
		}
		if det.Secondary != altPort.addr().String() {
			t.Errorf("secondary = %q, want the server's second port", det.Secondary)
		}
	})

	t.Run("no second server port, subtype stays unmeasured", func(t *testing.T) {
		primary, dead := consecutiveResponders(t, 42000, 42000)
		dead.conn.Close() // leave primary.port+1 unanswered
		alt := newFakeResponder(t, 42000, true)
		det := detectAgainst(t, primary, []string{alt.hostPort()})
		if det.NATType != NatCone {
			t.Fatalf("NAT type = %s, want %s (%s)", det.NATType, NatCone, det.Method())
		}
		if det.FilterMeasured {
			t.Error("FilterMeasured = true, want the grade withheld")
		}
		if det.Note == "" {
			t.Error("Note empty, want the reason recorded")
		}
	})
}

// The generalization the deployment relies on: with several configured STUN
// observation points, a destination-rotating CGNAT is seen at a DIFFERENT public
// IP by each, and Detect must collect the whole candidate set (not just the
// primary). The easy peer sprays at every one of them, which is what turns a
// "we happened to sample the right IP" case into a configurable mechanism.
// ResolveAllUDPAddr must be safe with no DNS: an IPv4 literal resolves to
// itself (so adb-shell and offline paths are unaffected), and empty is nil.
func TestResolveAllUDPAddrLiteralSafe(t *testing.T) {
	got := ResolveAllUDPAddr("203.0.113.7:3478")
	if len(got) != 1 || got[0].IP.String() != "203.0.113.7" || got[0].Port != 3478 {
		t.Fatalf("literal IPv4 must resolve to itself, got %v", got)
	}
	if len(ResolveAllUDPAddr("")) != 0 {
		t.Fatal("empty must yield no addresses")
	}
}

func TestDetectCollectsMultiSTUNCandidateIPs(t *testing.T) {
	primary := newFakeResponderMapped(t, "203.0.113.212", 43000)
	s1 := newFakeResponderMapped(t, "203.0.113.216", 43000)
	s2 := newFakeResponderMapped(t, "203.0.113.220", 43000)
	dead := newFakeResponderMapped(t, "203.0.113.224", 43000)
	deadPort := dead.addr().Port
	dead.conn.Close() // an unreachable observation point must be skipped, not fatal

	det := detectAgainst(t, primary, []string{
		s1.hostPort(),
		fmt.Sprintf("127.0.0.1:%d", deadPort),
		s2.hostPort(),
	})

	if det.NATType != NatSymmetric {
		t.Fatalf("different egress IP per destination must classify symmetric, got %s", det.NATType)
	}
	seen := map[string]bool{}
	for _, ip := range det.ObservedIPs {
		seen[ip.String()] = true
	}
	for _, want := range []string{"203.0.113.212", "203.0.113.216", "203.0.113.220"} {
		if !seen[want] {
			t.Fatalf("candidate set missing %s; got %v", want, det.ObservedIPs)
		}
	}
	if seen["203.0.113.224"] {
		t.Fatal("unreachable observation point must not contribute a candidate")
	}
}

// The exact China Unicom 111.55 field sample, run through the PRODUCTION
// CoveringPool (the function buildCandidate advertises and nat-check prints).
// STUN saw .114/.98/.110/.106 but never the .102 the carrier uses toward a
// given peer; the covering prefix must still contain .102 so the cone peer's
// whole-block spray reaches it. This pins the real-world numbers that the
// 111.55 NAT3<->NAT4 rescue depends on.
func TestCoveringPoolRealUnicomSample(t *testing.T) {
	d := &Detection{
		MappedAddr: &net.UDPAddr{IP: net.ParseIP("111.55.212.114"), Port: 7857},
		ObservedIPs: []net.IP{
			net.ParseIP("111.55.212.114"),
			net.ParseIP("111.55.212.98"),
			net.ParseIP("111.55.212.110"),
			net.ParseIP("111.55.212.106"),
		},
	}
	pool := d.CoveringPool()
	if pool == nil {
		t.Fatal("clustered Unicom sample must yield a covering pool")
	}
	if ones, _ := pool.Mask.Size(); ones != 27 {
		t.Fatalf("Unicom sample should collapse to /27, got /%d (%s)", ones, pool)
	}
	for _, ip := range []string{"111.55.212.102", "111.55.212.114", "111.55.212.98"} {
		if !pool.Contains(net.ParseIP(ip)) {
			t.Fatalf("pool %s must contain %s (the un-sampled .102 is the whole point)", pool, ip)
		}
	}
}

// The China Mobile 223.104 field sample: a symmetric NAT that keeps ONE egress
// IP across all destinations (only the port rotates). CoveringPool must return
// nil -- there is nothing to expand, and a single candidate already reaches the
// peer, so no wide spray is triggered.
func TestCoveringPoolIPStableSymmetric(t *testing.T) {
	d := &Detection{
		MappedAddr:  &net.UDPAddr{IP: net.ParseIP("223.104.80.77"), Port: 15684},
		ObservedIPs: []net.IP{net.ParseIP("223.104.80.77")},
	}
	if pool := d.CoveringPool(); pool != nil {
		t.Fatalf("single egress IP must not announce a pool, got %s", pool)
	}
}

// Today's China Mobile 223.104 sample: the server direction egresses from
// .77.183 while three other destinations came from .68.17x/18x. A common prefix
// over everything gives 223.104.64.0/20 -- 4096 hosts, impossible to walk -- but
// the block that actually holds the majority is the /29 around .68.176-183. The
// outlier is not lost: it is published as a sampled candidate and sprayed at full
// window regardless.
func TestCoveringPoolPrefersClusterOverOutlier(t *testing.T) {
	d := &Detection{
		MappedAddr: &net.UDPAddr{IP: net.ParseIP("223.104.77.183"), Port: 39189},
		ObservedIPs: []net.IP{
			net.ParseIP("223.104.68.177"),
			net.ParseIP("223.104.68.179"),
			net.ParseIP("223.104.68.183"),
		},
	}
	pool := d.CoveringPool()
	if pool == nil {
		t.Fatal("three addresses sharing a /29 must produce an announcement")
	}
	if ones, _ := pool.Mask.Size(); ones != 29 {
		t.Fatalf("want the 8-host /29 the samples actually cluster in, got /%d (%s)", ones, pool)
	}
	for _, ip := range []string{"223.104.68.177", "223.104.68.183"} {
		if !pool.Contains(net.ParseIP(ip)) {
			t.Fatalf("pool %s must contain the sampled %s", pool, ip)
		}
	}
	if pool.Contains(net.ParseIP("223.104.77.183")) {
		t.Fatalf("announcement widened back over the outlier: %s", pool)
	}
}

// Samples that never share a sprayable block must announce nothing: guessing a
// range wider than 64 hosts costs more round time than it buys coverage.
func TestCoveringPoolSilentWhenSamplesAreScattered(t *testing.T) {
	d := &Detection{
		MappedAddr:  &net.UDPAddr{IP: net.ParseIP("223.104.77.212"), Port: 4184},
		ObservedIPs: []net.IP{net.ParseIP("223.104.10.9"), net.ParseIP("223.104.200.9")},
	}
	if pool := d.CoveringPool(); pool != nil {
		t.Fatalf("no two samples share a /26 block, want nil, got %s", pool)
	}
}

func findFreePortBlock(t *testing.T, start, count int) int {
	t.Helper()
	for base := start; base < 32000-count; base += count {
		var conns []*net.UDPConn
		ok := true
		for i := 0; i < count; i++ {
			c, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: base + i})
			if err != nil {
				ok = false
				break
			}
			conns = append(conns, c)
		}
		for _, c := range conns {
			c.Close()
		}
		if ok {
			return base
		}
	}
	return start
}

func TestAnalyzeAllocationPatterns(t *testing.T) {
	startDynamicSTUN := func(t *testing.T, mapper func(srcPort int) int) *net.UDPAddr {
		t.Helper()
		conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { conn.Close() })
		go func() {
			buf := make([]byte, 2048)
			for {
				n, src, err := conn.ReadFromUDP(buf)
				if err != nil {
					return
				}
				msg, err := Decode(buf[:n])
				if err != nil || msg.Type != BindingRequest {
					continue
				}
				resp := NewBindingSuccess(msg.TID)
				resp.SetXORMappedAddress(net.IPv4(127, 0, 0, 1), mapper(src.Port))
				conn.WriteToUDP(resp.Encode(), src)
			}
		}()
		return conn.LocalAddr().(*net.UDPAddr)
	}

	t.Run("port preserving with offset", func(t *testing.T) {
		base := findFreePortBlock(t, 24000, 4)
		srv := startDynamicSTUN(t, func(srcPort int) int { return srcPort + 1000 })
		pat := AnalyzeAllocation(srv, base, 4, 300*time.Millisecond)
		if !pat.PortPreserve || pat.PortPreserveOffset != 1000 {
			t.Fatalf("expected PortPreserve offset +1000, got %+v", pat)
		}
	})

	t.Run("linear port step and PBA block", func(t *testing.T) {
		base := findFreePortBlock(t, 24100, 4)
		var seq atomic.Int32
		seq.Store(0)
		// Note: concurrent goroutines might arrive out of order, so base on
		// srcPort delta for deterministic step simulation.
		srv := startDynamicSTUN(t, func(srcPort int) int {
			return 45000 + (srcPort-base)*25
		})
		pat := AnalyzeAllocation(srv, base, 4, 300*time.Millisecond)
		if pat.PortStep != 25 {
			t.Fatalf("expected PortStep 25, got %+v", pat)
		}
		if pat.BlockMin != 45000 || pat.BlockMax != 45075 {
			t.Fatalf("expected PBA block 45000..45075, got %d..%d", pat.BlockMin, pat.BlockMax)
		}
	})

	t.Run("seeded primary port avoids port collision on block and step", func(t *testing.T) {
		base := findFreePortBlock(t, 24200, 4)
		// Hold base+0 just like Session's primary socket holds StepProbePort.
		primary, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: base})
		if err != nil {
			t.Fatalf("hold base port: %v", err)
		}
		defer primary.Close()

		srv := startDynamicSTUN(t, func(srcPort int) int {
			if srcPort < base || srcPort >= base+4 {
				// Ephemeral fallback would map far outside the PBA block!
				return 61000
			}
			return 46000 + (srcPort-base)*16
		})
		pat := analyzeWithSeed(srv, base, 4, 300*time.Millisecond, base, 46000)
		if pat.PortStep != 16 {
			t.Fatalf("expected PortStep 16, got %+v", pat)
		}
		if pat.BlockMin != 46000 || pat.BlockMax != 46048 {
			t.Fatalf("expected PBA block 46000..46048, got %d..%d", pat.BlockMin, pat.BlockMax)
		}
	})
}

func TestDetectPrioritizesSameCarrierObservedIPs(t *testing.T) {
	primary := newFakeResponderMapped(t, "223.104.68.10", 43000)
	outlier := newFakeResponderMapped(t, "198.51.100.99", 43000)
	sameNet := newFakeResponderMapped(t, "223.104.77.20", 43000)

	det := detectAgainst(t, primary, []string{outlier.hostPort(), sameNet.hostPort()})
	if len(det.ObservedIPs) < 3 {
		t.Fatalf("expected at least 3 observed IPs, got %v", det.ObservedIPs)
	}
	if !det.ObservedIPs[0].Equal(net.ParseIP("223.104.68.10")) {
		t.Fatalf("index 0 must be primary IP, got %v", det.ObservedIPs[0])
	}
	if !det.ObservedIPs[1].Equal(net.ParseIP("223.104.77.20")) {
		t.Fatalf("same /16 IP should precede outlier, got %v", det.ObservedIPs)
	}
}
