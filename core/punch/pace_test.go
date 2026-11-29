package punch

import (
	"net"
	"sync"
	"testing"
	"time"

	"p2p/core/protocol"
	"p2p/core/stun"
)

// The rate ceiling is a per-device safety limit, so every peer's probe loop has
// to draw from one budget. With a budget per loop, a room of N peers put N times
// the configured packets/s on the phone's uplink -- which is what makes the
// device's own network unusable while punching.
func TestSendTurnSharesOneBudget(t *testing.T) {
	const (
		loops  = 2
		probes = 40
	)
	pace := time.Millisecond
	p := &Punch{
		done:     make(chan struct{}),
		peers:    make(map[protocol.PeerID]*peer),
		slotPace: pace,
	}

	start := time.Now()
	var mu sync.Mutex
	stamps := make([]time.Time, 0, loops*probes)
	var wg sync.WaitGroup
	for i := 0; i < loops; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < probes; j++ {
				if !p.sendTurn(nil) {
					return
				}
				mu.Lock()
				stamps = append(stamps, time.Now())
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	span := time.Since(start)

	// Reservations interleave from one counter, so the last one cannot land
	// before its slot: (loops*probes - 1) slots after the start. Separate budgets
	// would finish in roughly half that, which is exactly the bug.
	want := time.Duration(loops*probes-1) * pace
	if span < want/2 {
		t.Fatalf("%d probes over %d peers finished in %s, want at least %s: each peer ran its own budget",
			loops*probes, loops, span, want)
	}
	if len(stamps) != loops*probes {
		t.Fatalf("recorded %d sends, want %d", len(stamps), loops*probes)
	}
}

// A rate nobody asked for must not cost a timer per packet. Go's sleep
// granularity is around a millisecond on Windows, so pacing an "uncapped" spray
// one sleep at a time turns a microsecond slot into a millisecond one: measured
// 75x slower, which pushed three deadline-based simulations into failing.
func TestSendTurnDoesNotSleepForSubGranularitySlots(t *testing.T) {
	p := New(nil, protocol.NewPeerID(), NATInfo{}, Config{PunchPPS: 1000000})
	start := time.Now()
	for i := 0; i < 20000; i++ {
		if !p.sendTurn(nil) {
			t.Fatal("sendTurn reported a stop that never happened")
		}
	}
	if d := time.Since(start); d > 50*time.Millisecond {
		t.Fatalf("20000 reservations at 1e6 pps took %s: pacing slept per probe", d)
	}
}

// The stagger exists to thin the plant pool, not to mute the other legs. block
// carried Socket 0 on every endpoint while sharing the stagger condition, so the
// PBA sweep only actually ran once every plantStaggerDiv rounds even though the
// plan listed all 256 targets.
func TestProbeDeferredOnlyThinsPlant(t *testing.T) {
	for round := 2; round < 2+2*plantStaggerDiv; round++ {
		for _, kind := range []string{"block", "spray", "public", "pba", "preserve", "lan", "upnp", "ipv6"} {
			if probeDeferred(Endpoint{Kind: kind, Socket: 0}, round) {
				t.Fatalf("round %d: the %s leg was silenced by the plant stagger", round, kind)
			}
		}
	}

	// The pool still has to stay warm: any div consecutive rounds must contain
	// exactly one probe per socket.
	for sock := 0; sock < 8; sock++ {
		fired := 0
		for round := 2; round < 2+plantStaggerDiv; round++ {
			if !probeDeferred(Endpoint{Kind: "plant", Socket: sock}, round) {
				fired++
			}
		}
		if fired != 1 {
			t.Fatalf("plant socket %d fired %d times per %d-round cycle, want exactly 1",
				sock, fired, plantStaggerDiv)
		}
	}

	// The first two rounds send the whole pool, which is what spreads the mappings.
	for sock := 0; sock < 8; sock++ {
		if probeDeferred(Endpoint{Kind: "plant", Socket: sock}, 0) ||
			probeDeferred(Endpoint{Kind: "plant", Socket: sock}, 1) {
			t.Fatalf("plant socket %d was thinned during the initial spread", sock)
		}
	}
}

// The engine is the only reader on the shared UDP socket, so a STUN datagram that
// arrives while punching is in progress must reach the SDK instead of being
// dropped as an undecodable punch frame.
func TestReadLoopRoutesSTUNToSink(t *testing.T) {
	sock, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
	if err != nil {
		t.Skipf("loopback udp unavailable: %v", err)
	}
	p := New(sock, protocol.NewPeerID(), NATInfo{}, Config{})
	got := make(chan []byte, 4)
	p.SetSTUNSink(func(b []byte) {
		select {
		case got <- b:
		default:
		}
	})
	p.Start()
	closer, err2 := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
	if err2 != nil {
		t.Fatal(err2)
	}
	// Registered last so teardown closes the sockets before Stop joins the loops.
	defer func() {
		closer.Close()
		sock.Close()
		p.Stop()
	}()

	var tid [12]byte
	copy(tid[:], "refresh-test")
	msg := stun.NewBindingSuccess(tid).SetXORMappedAddress(net.IPv4(203, 0, 113, 5), 41000)
	if _, err := closer.WriteTo(msg.Encode(), sock.LocalAddr()); err != nil {
		t.Fatal(err)
	}
	select {
	case b := <-got:
		m, derr := stun.Decode(b)
		if derr != nil || m.Type != stun.BindingSuccess || m.TID != tid {
			t.Fatalf("sink got a damaged answer: %v", derr)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the STUN answer was dropped instead of routed to the sink")
	}

	// Detaching must restore the old behaviour rather than panic on nil.
	p.SetSTUNSink(nil)
	if _, err := closer.WriteTo(msg.Encode(), sock.LocalAddr()); err != nil {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond)
	select {
	case <-got:
		t.Fatal("a detached sink still received data")
	default:
	}
}

// The expensive half of the escalation -- fanning the plant pool, one NAT mapping
// per socket -- must wait for the cheap half to have its chance first, so a room
// where the two ends simply started a few seconds apart does not spend the router's
// session table on a guess.
func TestEscalateStageHoldsThePlantFanBack(t *testing.T) {
	w := 2 * time.Second
	for _, tc := range []struct {
		elapsed time.Duration
		want    int
	}{
		{0, 0},
		{w, 0},
		{w + time.Millisecond, 1},
		{3 * w, 1},
		{3*w + time.Millisecond, 2},
		{time.Minute, 2},
	} {
		if got := escalateStage(tc.elapsed, w); got != tc.want {
			t.Fatalf("stage after %v = %d, want %d", tc.elapsed, got, tc.want)
		}
	}
}

// Pacing must never outlive teardown: a loop blocked on its slot still has to
// exit when the peer is removed or the engine stops.
func TestSendTurnReturnsOnStop(t *testing.T) {
	p := New(nil, protocol.NewPeerID(), NATInfo{}, Config{PunchPPS: 10})
	stop := make(chan struct{})
	p.sendTurn(stop) // take the first slot so the next one has to wait
	close(stop)
	done := make(chan bool, 1)
	go func() { done <- p.sendTurn(stop) }()
	select {
	case ok := <-done:
		if ok {
			t.Fatal("sendTurn sent a probe after the peer stopped")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("sendTurn stayed blocked after the peer stopped")
	}
}
