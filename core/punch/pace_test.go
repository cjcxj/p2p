package punch

import (
	"sync"
	"testing"
	"time"

	"p2p/core/protocol"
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
