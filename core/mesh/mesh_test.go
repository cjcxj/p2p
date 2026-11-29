package mesh

import (
	"net"
	"testing"

	"p2p/core/protocol"
)

func BenchmarkEncode(b *testing.B) {
	f := &Frame{
		Broadcast: true,
		Src:       net.IPv4(10, 9, 0, 1),
		Dst:       net.IPv4(10, 9, 0, 255),
		PktID:     1234,
		TTL:       MaxTTL,
		Payload:   make([]byte, 1200),
	}
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		Encode(f)
	}
}

func BenchmarkDecode(b *testing.B) {
	f := &Frame{
		Broadcast: true,
		Src:       net.IPv4(10, 9, 0, 1),
		Dst:       net.IPv4(10, 9, 0, 255),
		PktID:     1234,
		TTL:       MaxTTL,
		Payload:   make([]byte, 1200),
	}
	data := Encode(f)
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		if _, err := Decode(data); err != nil {
			b.Fatal(err)
		}
	}
}

// twoLinks builds a node with two direct links and records what each one is
// handed, so a test can tell "delivered" from "relayed on".
func twoLinks() (*Node, *Link, *Link, *[]int, *[]int) {
	_, ipnet, _ := net.ParseCIDR("10.0.0.0/24")
	n := NewNode(protocol.NewPeerID(), net.IPv4(10, 0, 0, 1), ipnet)
	var a, b []int
	linkA := &Link{PeerID: protocol.NewPeerID(), Vip: net.IPv4(10, 0, 0, 2),
		Send: func([]byte) error { a = append(a, 1); return nil }}
	linkB := &Link{PeerID: protocol.NewPeerID(), Vip: net.IPv4(10, 0, 0, 3),
		Send: func([]byte) error { b = append(b, 1); return nil }}
	n.AddLink(linkA)
	n.AddLink(linkB)
	return n, linkA, linkB, &a, &b
}

// A unicast must leave through the one link that reaches the destination.
func TestUnicastUsesOnlyItsDirectLink(t *testing.T) {
	n, _, _, a, b := twoLinks()
	if err := n.SendTo(net.IPv4(10, 0, 0, 2), []byte("data")); err != nil {
		t.Fatal(err)
	}
	if len(*a) != 1 || len(*b) != 0 {
		t.Fatalf("unicast reached A=%d B=%d, want A=1 B=0", len(*a), len(*b))
	}
}

// A virtual address we have not punched is unreachable: the call must fail
// instead of handing the payload to the rest of the room.
func TestUnicastWithoutDirectLinkFails(t *testing.T) {
	n, _, _, a, b := twoLinks()
	if err := n.SendTo(net.IPv4(10, 0, 0, 9), []byte("data")); err != ErrNoDirectPath {
		t.Fatalf("got %v, want ErrNoDirectPath", err)
	}
	if len(*a) != 0 || len(*b) != 0 {
		t.Fatalf("a failed unicast still flooded the room: A=%d B=%d", len(*a), len(*b))
	}
}

// A frame that is not for us is dropped, not relayed. The destination here is a
// peer we do have a direct link to, which is precisely the case the old code
// carried: A addressed a frame to B, and we forwarded it, making B reachable
// "through" us. After the cut each peer must have its own punched path.
func TestFrameForThirdPartyIsNotForwarded(t *testing.T) {
	n, linkA, _, a, b := twoLinks()
	delivered := 0
	n.OnData = func(net.IP, []byte) error { delivered++; return nil }

	f := &Frame{Src: net.IPv4(10, 0, 0, 4), Dst: net.IPv4(10, 0, 0, 3),
		PktID: 1, TTL: MaxTTL, Payload: []byte("transit")}
	if err := n.Handle(linkA.PeerID, Encode(f)); err != nil {
		t.Fatal(err)
	}
	if len(*a) != 0 || len(*b) != 0 {
		t.Fatalf("carried A's frame to B: A=%d B=%d", len(*a), len(*b))
	}
	if delivered != 0 {
		t.Fatalf("delivered a frame addressed to someone else (%d times)", delivered)
	}
}

// Broadcast reaches every direct link exactly once and stops there. Each node
// emits its own broadcast, so re-emitting one we received would rebuild exactly
// the intermediate-node path this plane no longer has.
func TestBroadcastFansOutOnceAndStops(t *testing.T) {
	n, linkA, _, a, b := twoLinks()
	var got []string
	n.OnData = func(src net.IP, _ []byte) error { got = append(got, src.String()); return nil }

	if err := n.Broadcast([]byte("hey")); err != nil {
		t.Fatal(err)
	}
	if len(*a) != 1 || len(*b) != 1 {
		t.Fatalf("broadcast reached A=%d B=%d, want one copy each", len(*a), len(*b))
	}

	(*a) = (*a)[:0]
	(*b) = (*b)[:0]
	f := &Frame{Broadcast: true, Src: net.IPv4(10, 0, 0, 2), Dst: net.IPv4(10, 0, 0, 255),
		PktID: 7, TTL: MaxTTL, Payload: []byte("from A")}
	if err := n.Handle(linkA.PeerID, Encode(f)); err != nil {
		t.Fatal(err)
	}
	if len(*a) != 0 || len(*b) != 0 {
		t.Fatalf("re-flooded a received broadcast: A=%d B=%d", len(*a), len(*b))
	}
	if len(got) != 1 {
		t.Fatalf("local broadcast deliveries = %d, want 1 (our own Broadcast is not echoed back to us)", len(got))
	}
}
