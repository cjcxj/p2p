package signaling

import (
	"net"
	"sync"
	"testing"
	"time"

	"p2p/core/protocol"
)

func TestServerMultiSTUNAndPunchSync(t *testing.T) {
	wantSTUN := []string{"1.1.1.1:3478", "2.2.2.2:3478", "3.3.3.3:19302"}
	srv, err := NewServer("127.0.0.1:0", Options{
		STUNServers: wantSTUN,
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	defer srv.Close()

	addr := srv.Addr().String()
	c1, err := Dial(addr, "room-1", "", nil, "")
	if err != nil {
		t.Fatalf("dial c1: %v", err)
	}
	defer c1.Close()

	got := c1.STUNServers()
	if len(got) != len(wantSTUN) {
		t.Fatalf("c1 STUNServers = %v, want %v", got, wantSTUN)
	}
	for i := range wantSTUN {
		if got[i] != wantSTUN[i] {
			t.Fatalf("c1 STUNServers[%d] = %q, want %q", i, got[i], wantSTUN[i])
		}
	}

	c2, err := Dial(addr, "room-1", "", nil, "")
	if err != nil {
		t.Fatalf("dial c2: %v", err)
	}
	defer c2.Close()

	syncCh := make(chan protocol.Message, 1)
	c2.OnMessage = func(m protocol.Message) error {
		if m.Type == protocol.MsgPunchSync {
			syncCh <- m
		}
		return nil
	}
	go c1.Run()
	go c2.Run()

	if err := c1.Send(protocol.Message{
		Type:       protocol.MsgPunchSync,
		TargetID:   c2.PeerID().String(),
		AnchorAddr: "203.0.113.10:45123",
	}); err != nil {
		t.Fatalf("send punch_sync: %v", err)
	}

	select {
	case msg := <-syncCh:
		if msg.PeerID != c1.PeerID().String() {
			t.Fatalf("PeerID = %q, want %q", msg.PeerID, c1.PeerID().String())
		}
		if msg.AnchorAddr != "203.0.113.10:45123" {
			t.Fatalf("AnchorAddr = %q, want 203.0.113.10:45123", msg.AnchorAddr)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for MsgPunchSync forwarding")
	}
}

// memberFeed records the most recent MsgMembers a client has been sent, and pings
// a channel with its length so a test can wait for convergence instead of sleeping.
func memberFeed(c *Client) (func() []protocol.MemberInfo, chan int) {
	var mu sync.Mutex
	var last []protocol.MemberInfo
	updates := make(chan int, 32)
	c.OnMessage = func(m protocol.Message) error {
		if m.Type != protocol.MsgMembers {
			return nil
		}
		mu.Lock()
		last = append([]protocol.MemberInfo(nil), m.Members...)
		mu.Unlock()
		select {
		case updates <- len(m.Members):
		default:
		}
		return nil
	}
	return func() []protocol.MemberInfo {
		mu.Lock()
		defer mu.Unlock()
		return append([]protocol.MemberInfo(nil), last...)
	}, updates
}

// awaitMembers waits for n snapshots of exactly want members, returning the last.
func awaitMembers(t *testing.T, latest func() []protocol.MemberInfo, updates chan int, want int) []protocol.MemberInfo {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		got := latest()
		if len(got) == want {
			return got
		}
		if time.Now().After(deadline) {
			t.Fatalf("member list never reached %d entries, last saw %d", want, len(got))
		}
		select {
		case <-updates:
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// One device, one member. A second connection carrying the same device id takes
// the slot back -- same virtual address, old connection closed -- even though its
// peer id is new, because the peer id identifies a process and the device id
// identifies the machine. Without this the room keeps a phantom next to a
// connection whose FIN never arrived after a network switch, and clients end up
// showing different member lists.
func TestSameDeviceReplacesItsPreviousConnection(t *testing.T) {
	srv, err := NewServer("127.0.0.1:0", Options{})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	defer srv.Close()
	addr := srv.Addr().String()

	first, err := Dial(addr, "room-d", "", nil, "device-A")
	if err != nil {
		t.Fatalf("dial first: %v", err)
	}
	defer first.Close()
	firstDone := make(chan struct{})
	go func() { first.Run(); close(firstDone) }()
	vip := first.VirtualIP()

	second, err := Dial(addr, "room-d", "", nil, "device-A")
	if err != nil {
		t.Fatalf("dial second with the same device id: %v", err)
	}
	defer second.Close()
	go second.Run()

	if got := second.VirtualIP(); got != vip {
		t.Fatalf("reconnected device got %s, want the address it already held (%s): drift means a third member", got, vip)
	}
	if got := second.PeerID(); got == first.PeerID() {
		t.Fatalf("peer id was reused (%s); it must stay per-connection so peers can tell incarnations apart", got)
	}

	select {
	case <-firstDone:
	case <-time.After(3 * time.Second):
		t.Fatal("the previous connection was never closed after the same device rejoined")
	}

	// A third client must see exactly one member for that device, plus itself.
	third, err := Dial(addr, "room-d", "", nil, "device-B")
	if err != nil {
		t.Fatalf("dial third: %v", err)
	}
	defer third.Close()
	latest, updates := memberFeed(third)
	go third.Run()
	seen := awaitMembers(t, latest, updates, 2)
	held := 0
	for _, m := range seen {
		if m.VirtualIP == vip {
			held++
		}
	}
	if held != 1 {
		t.Fatalf("virtual address %s is held by %d members, want exactly 1", vip, held)
	}
}

// A different device must never be able to take over someone else's slot: the
// device id is not a credential, so only the token gates room entry.
func TestOtherDeviceDoesNotTakeOver(t *testing.T) {
	srv, err := NewServer("127.0.0.1:0", Options{})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	defer srv.Close()
	addr := srv.Addr().String()

	a, err := Dial(addr, "room-x", "", nil, "device-1")
	if err != nil {
		t.Fatalf("dial a: %v", err)
	}
	defer a.Close()
	aDone := make(chan struct{})
	go func() { a.Run(); close(aDone) }()

	b, err := Dial(addr, "room-x", "", nil, "device-2")
	if err != nil {
		t.Fatalf("dial b: %v", err)
	}
	defer b.Close()
	go b.Run()

	if b.VirtualIP() == a.VirtualIP() {
		t.Fatalf("two different devices share %s", b.VirtualIP())
	}
	select {
	case <-aDone:
		t.Fatal("an unrelated device took over the connection")
	case <-time.After(300 * time.Millisecond):
	}
}

// A heartbeat is answered with the authoritative member list, so a client that
// missed a join/leave broadcast re-converges on its next ping instead of showing
// a peer that has been gone for a minute.
func TestPingReturnsTheMemberSnapshot(t *testing.T) {
	srv, err := NewServer("127.0.0.1:0", Options{})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	defer srv.Close()
	addr := srv.Addr().String()

	a, err := Dial(addr, "room-s", "", nil, "")
	if err != nil {
		t.Fatalf("dial a: %v", err)
	}
	defer a.Close()
	go a.Run()

	b, err := Dial(addr, "room-s", "", nil, "")
	if err != nil {
		t.Fatalf("dial b: %v", err)
	}
	defer b.Close()
	latest, updates := memberFeed(b)
	go b.Run()
	awaitMembers(t, latest, updates, 2)

	// The departure is acknowledged, then b's own heartbeat has to bring the list
	// back down to one. Closing a is enough here: the point under test is that a
	// ping replies, so no later broadcast can be mistaken for the mechanism.
	a.Close()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if err := b.Send(protocol.Message{Type: protocol.MsgPing}); err != nil {
			t.Fatalf("ping: %v", err)
		}
		if len(latest()) == 1 {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("b never converged on the real room size after a left, still sees %d", len(latest()))
}

func TestVerifyAliveDetectsDeadSocket(t *testing.T) {
	srv, err := NewServer("127.0.0.1:0", Options{})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	defer srv.Close()

	live, err := Dial(srv.Addr().String(), "room-alive", "", nil, "dev-alive")
	if err != nil {
		t.Fatalf("dial live: %v", err)
	}
	defer live.Close()
	go live.Run()

	if !live.VerifyAlive(time.Second) {
		t.Fatal("VerifyAlive returned false on a live signaling connection")
	}

	// Half-open peer: accepts writes (drained in background) but never replies.
	clientConn, serverConn := net.Pipe()
	defer serverConn.Close()
	go func() {
		buf := make([]byte, 256)
		for {
			if _, err := serverConn.Read(buf); err != nil {
				return
			}
		}
	}()

	dead := &Client{conn: clientConn}
	closedCh := make(chan error, 1)
	dead.OnClose = func(err error) { closedCh <- err }
	go dead.Run()

	if dead.VerifyAlive(80 * time.Millisecond) {
		t.Fatal("VerifyAlive returned true on an unresponsive signaling socket")
	}
	select {
	case <-closedCh:
	case <-time.After(time.Second):
		t.Fatal("VerifyAlive did not close dead signaling socket")
	}
}
