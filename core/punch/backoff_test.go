package punch

import (
	"sync"
	"testing"
	"time"
)

// Backoff deepens to a bounded worst case and never goes backwards, so a peer that
// has not answered in eight rounds costs one round every 64 seconds instead of
// full rate forever. Tonight's measurement is why this exists: while the app was
// hunting, ICMP on the same link ran at 33% loss and 932ms average and STUN got no
// answer at all; stop the app and the same link is 0% loss at 33ms.
func TestPunchBackoffDeepensAndSaturates(t *testing.T) {
	for i := 1; i < len(punchBackoff); i++ {
		if punchBackoff[i] < punchBackoff[i-1] {
			t.Fatalf("backoff table decreases at index %d: %v after %v", i, punchBackoff[i], punchBackoff[i-1])
		}
	}
	if last := punchBackoff[len(punchBackoff)-1]; punchBackoffFor(1000) != last || last != 64*time.Second {
		t.Fatalf("deep rounds must saturate at 64s, got %v", punchBackoffFor(1000))
	}
	if punchBackoffFor(-5) != time.Second {
		t.Fatal("negative index must clamp to the front")
	}
	// Simulations opt out entirely: they have no router to protect, and the table
	// would otherwise dominate the measurement.
	if (Config{}).ProbeBackoffMs != 0 {
		t.Fatal("production default must use the table")
	}
}

// Two peers must never spray at the same time. The binding constraint is new NAT
// mappings per second, and parallel sprays double that while each round still looks
// leisurely on its own -- a shared packets-per-second budget only splits the same
// overload in two. The loser skips the round instead of queueing, because a queue
// would just move the overlap by one round.
func TestTrySymPunchAllowsOneSprayAtATime(t *testing.T) {
	p := &Punch{Config: Config{SymmetricSpray: 8}}

	rel1, ok1 := p.trySymPunch()
	if !ok1 {
		t.Fatal("the first taker should get the lock")
	}
	if _, ok2 := p.trySymPunch(); ok2 {
		rel1()
		t.Fatal("a second spray started while the first held the lock")
	}
	rel1()

	rel2, ok := p.trySymPunch()
	if !ok {
		t.Fatal("the lock was not released after the first spray finished")
	}
	rel2()

	var mu sync.Mutex
	held, maxHeld := 0, 0
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for attempt := 0; attempt < 200; attempt++ {
				rel, ok := p.trySymPunch()
				if !ok {
					time.Sleep(time.Millisecond)
					continue
				}
				mu.Lock()
				held++
				if held > maxHeld {
					maxHeld = held
				}
				mu.Unlock()
				time.Sleep(2 * time.Millisecond)
				mu.Lock()
				held--
				mu.Unlock()
				rel()
				return
			}
		}()
	}
	wg.Wait()
	if maxHeld != 1 {
		t.Fatalf("%d sprays overlapped at once, want 1", maxHeld)
	}
}

// Three packets per sprayed port is the trade that buys hit probability without
// buying conntrack pressure: the NAT mapping already exists after the first packet,
// so the second and third cost nothing new while tripling the chance one arrives.
// Under a fixed packets-per-second ceiling this necessarily means fewer *new*
// destination ports per second, which is the quantity that saturates a home router.
func TestSprayCopiesAreThreePerPort(t *testing.T) {
	if sprayCopies != 3 {
		t.Fatalf("sprayCopies = %d, want 3 (EasyTier udp/server.rs:853)", sprayCopies)
	}
}
