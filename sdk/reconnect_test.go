package p2p

import (
	"net"
	"testing"
	"time"

	"p2p/core/signaling"
)

// The control channel dying used to be terminal in a way that was easy to miss:
// the punched links keep working, so the session looks alive, while the room list
// freezes, the heartbeat snapshots stop arriving, new peers are never discovered,
// and the server reaps this member after its idle timeout. Nothing rebuilt it,
// because the app only reacts to a *physical* network change.
//
// This drives the real failure: close the live signaling client, then require a
// new one to be installed and the same virtual address to come back.
func TestSignalingReconnectsAfterTheChannelDies(t *testing.T) {
	srv, err := signaling.NewServer("127.0.0.1:0", signaling.Options{})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	defer srv.Close()
	addr := srv.Addr().String()

	s, err := NewSession(&Config{
		ServerAddr: addr,
		STUNAddr:   addr,
		DeviceID:   "device-reconnect",
		TimeoutSec: 3,
	}, nullListener{})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer s.Disconnect()

	s.Connect("recon")

	waitClient := func(why string) *signaling.Client {
		t.Helper()
		deadline := time.Now().Add(15 * time.Second)
		for time.Now().Before(deadline) {
			s.mu.Lock()
			sig := s.sig
			s.mu.Unlock()
			if sig != nil {
				return sig
			}
			time.Sleep(50 * time.Millisecond)
		}
		t.Fatalf("no signaling client %s", why)
		return nil
	}

	first := waitClient("after Connect")
	vip := s.LocalIP()
	if vip == "" {
		t.Fatal("session never got a virtual address")
	}

	// Simulate the abort the field showed: the TCP dies on a link that still works.
	first.Close()

	deadline := time.Now().Add(20 * time.Second)
	for {
		s.mu.Lock()
		cur := s.sig
		s.mu.Unlock()
		if cur != nil && cur != first {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the control channel was never re-established after it closed")
		}
		time.Sleep(100 * time.Millisecond)
	}

	if got := s.LocalIP(); got != vip {
		t.Fatalf("address moved on reconnect: %s -> %s; peers' routes key off it", vip, got)
	}

	// One reconnect cycle at a time, and it must have finished.
	deadline = time.Now().Add(5 * time.Second)
	for s.reconnecting.Load() {
		if time.Now().After(deadline) {
			t.Fatal("the reconnect loop never released its guard")
		}
		time.Sleep(50 * time.Millisecond)
	}

	// A second death must be handled too: the guard is released, not latched.
	s.mu.Lock()
	second := s.sig
	s.mu.Unlock()
	second.Close()
	deadline = time.Now().Add(20 * time.Second)
	for {
		s.mu.Lock()
		third := s.sig
		s.mu.Unlock()
		if third != nil && third != second {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the session refused to reconnect a second time")
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// A device id is what makes the reconnect cheap: the server hands the same member
// slot back instead of leaving a phantom of the previous connection.
func TestReconnectKeepsTheSameMemberSlot(t *testing.T) {
	srv, err := signaling.NewServer("127.0.0.1:0", signaling.Options{})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	defer srv.Close()
	addr := srv.Addr().String()

	s, err := NewSession(&Config{
		ServerAddr: addr,
		STUNAddr:   addr,
		DeviceID:   "device-slot",
		TimeoutSec: 3,
	}, nullListener{})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer s.Disconnect()
	s.Connect("slot")

	deadline := time.Now().Add(15 * time.Second)
	for s.LocalIP() == "" {
		if time.Now().After(deadline) {
			t.Fatal("never joined the room")
		}
		time.Sleep(50 * time.Millisecond)
	}
	vip := net.ParseIP(s.LocalIP())
	deadline = time.Now().Add(15 * time.Second)
	for {
		s.mu.Lock()
		ph := s.ph
		s.mu.Unlock()
		if ph != nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("punch engine never started")
		}
		time.Sleep(50 * time.Millisecond)
	}

	s.mu.Lock()
	first, firstID := s.sig, s.id
	s.mu.Unlock()
	first.Close()

	deadline = time.Now().Add(20 * time.Second)
	for {
		s.mu.Lock()
		cur, id := s.sig, s.id
		s.mu.Unlock()
		if cur != nil && cur != first {
			if got := net.ParseIP(s.LocalIP()); got == nil || !got.Equal(vip) {
				t.Fatalf("reconnect changed the virtual address: %v -> %v", vip, s.LocalIP())
			}
			if id.String() == "" || id == firstID {
				t.Fatalf("reconnect did not rotate peer id cleanly: %v -> %v", firstID, id)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("no reconnect")
		}
		time.Sleep(100 * time.Millisecond)
	}
}
