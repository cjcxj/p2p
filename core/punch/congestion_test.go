package punch

import (
	"net"
	"sync/atomic"
	"testing"
	"time"

	"p2p/core/protocol"
	"p2p/core/stun"
)

// countingConn wraps a real socket so a test can count what the engine actually
// puts on the wire, while reads still behave like a normal socket.
type countingConn struct {
	net.PacketConn
	writes atomic.Int64
}

func (c *countingConn) WriteTo(b []byte, addr net.Addr) (int, error) {
	c.writes.Add(1)
	return c.PacketConn.WriteTo(b, addr)
}

// runSilentPeer sprays at a peer that never answers and reports how many packets
// the engine sent in the window. The peer socket exists and receives everything;
// it just never replies, which is what a blocked or wrong-bucket path looks like.
func runSilentPeer(t *testing.T, backoff bool, window time.Duration) int64 {
	t.Helper()

	silent, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
	if err != nil {
		t.Fatal(err)
	}
	defer silent.Close()

	own, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
	if err != nil {
		t.Fatal(err)
	}
	cc := &countingConn{PacketConn: own}

	cfg := Config{
		SymmetricSpray:    256,
		PredictionSockets: 1,
		ProbeIntervalMs:   20,
		// No pacing: this test measures rounds-per-window, not the pps ceiling.
		PunchPPS:        1000000,
		EscalateAfterMs: 200,
	}
	if !backoff {
		// The same opt-out simulations use: a fixed 1ms interval, i.e. flat rate.
		cfg.ProbeBackoffMs = 1
	}

	p := New(cc, protocol.NewPeerID(), NATInfo{
		Type:        stun.NatPortRestrictedCone,
		PrivateAddr: own.LocalAddr().(*net.UDPAddr),
	}, cfg)
	p.Start()

	id := protocol.NewPeerID()
	p.AddPeer(id, NATInfo{
		Type:       stun.NatSymmetric,
		PublicAddr: silent.LocalAddr().(*net.UDPAddr),
	})

	time.Sleep(window)
	got := cc.writes.Load()
	// Close the socket first: Stop joins the read loops, and a loop parked in
	// ReadFrom on a still-open socket never returns.
	own.Close()
	p.Stop()
	return got
}

// A peer that never answers must stop costing full spray rate. This is the whole
// point of the backoff: tonight a failing hunt sprayed for minutes and saturated
// the home router's NAT table until ICMP on the same link ran at 33% loss and STUN
// stopped answering at all -- which then made punching impossible for the reason it
// was already impossible for.
//
// The test compares the engine against itself rather than against a constant, so
// it does not depend on how fast the machine is.
func TestSilentPeerCostsFarFewerPacketsThanFlatSpraying(t *testing.T) {
	const window = 4 * time.Second

	flat := runSilentPeer(t, false, window)
	backed := runSilentPeer(t, true, window)
	if flat < 1000 {
		t.Skipf("flat run only sent %d packets; machine too slow to compare", flat)
	}
	// Four rounds of 256 ports x 3 copies is the flat baseline; the backed-off run
	// should manage a small fraction of that in the same wall-clock window.
	if backed*3 > flat {
		t.Fatalf("backoff did not bite: silent peer cost %d packets vs %d at flat rate", backed, flat)
	}
	t.Logf("flat=%d packets, backed off=%d (%.0f%% of flat)", flat, backed, float64(backed)*100/float64(flat))
}

// Partial progress must not be pushed out to a 64-second cadence: any inbound
// packet resets the backoff, silence deepens it. Tested as a decision rather than
// as a whole loop, because a peer that answers outright ends the hunt (the engine
// marks the link and switches to keepalive), which would make a live-loop
// assertion measure the wrong thing.
func TestBackoffResetsOnAnyInbound(t *testing.T) {
	deep := 0
	for i := 0; i < 6; i++ {
		deep = nextBackoffStep(deep, false)
	}
	if deep != 6 {
		t.Fatalf("six silent rounds gave depth %d, want 6", deep)
	}
	if punchBackoffFor(deep) != punchBackoff[6] {
		t.Fatalf("depth 6 interval = %v, want %v", punchBackoffFor(deep), punchBackoff[6])
	}
	if got := nextBackoffStep(deep, true); got != 0 {
		t.Fatalf("inbound packet left the depth at %d, want a reset to 0", got)
	}
	// A single silent round after the reset must not jump back to the slow end.
	if got := nextBackoffStep(0, false); got != 1 {
		t.Fatalf("after reset, one silent round gave depth %d, want 1", got)
	}
}
