package p2p

import (
	"testing"
	"time"

	"p2p/core/protocol"
	"p2p/core/signaling"
)

// A physical path change used to be answered by the app with a full session
// rebuild: leave the room, dial again, new peer id, new WireGuard keys. Every other
// node then had to hole-punch from scratch because one phone's radio went to sleep,
// and the server ledger filled with joined/left pairs.
//
// RefreshNetwork is the non-destructive version. This drives it against a real
// server and a real second member, and requires the two things that matter: the
// peer is told our address may have moved, and nothing about who we are changed.
func TestRefreshNetworkReannouncesWithoutRejoining(t *testing.T) {
	srv, err := signaling.NewServer("127.0.0.1:0", signaling.Options{})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	defer srv.Close()
	addr := srv.Addr().String()

	inbound := make(chan protocol.Message, 64)
	peer, err := signaling.Dial(addr, "rebind", "", nil, "peer-observer")
	if err != nil {
		t.Fatalf("peer Dial: %v", err)
	}
	defer peer.Close()
	peer.OnMessage = func(m protocol.Message) error {
		select {
		case inbound <- m:
		default:
		}
		return nil
	}
	go peer.Run()

	s, err := NewSession(&Config{
		ServerAddr: addr,
		STUNAddr:   addr,
		DeviceID:   "device-rebind",
		TimeoutSec: 3,
	}, nullListener{})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer s.Disconnect()
	s.Connect("rebind")

	deadline := time.Now().Add(15 * time.Second)
	for len(s.knownPeerIDs()) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("the session never learned about the other member, so there is nothing to re-announce to")
		}
		time.Sleep(50 * time.Millisecond)
	}

	idBefore, vipBefore := s.LocalID(), s.LocalIP()
	s.mu.Lock()
	sigBefore := s.sig
	s.mu.Unlock()
	if vipBefore == "" || sigBefore == nil {
		t.Fatalf("session not joined: vip=%q sig=%v", vipBefore, sigBefore != nil)
	}

	s.RefreshNetwork()

	var got protocol.Message
	found := false
	deadline = time.Now().Add(10 * time.Second)
	for !found && time.Now().Before(deadline) {
		select {
		case m := <-inbound:
			if m.Type == protocol.MsgPunchSync && m.TargetID == peer.PeerID().String() {
				got = m
				found = true
			}
		case <-time.After(100 * time.Millisecond):
		}
	}
	if !found {
		t.Fatal("RefreshNetwork announced nothing to the peer; it would keep aiming at the old mapping")
	}
	// The loopback server here does not answer STUN, so there is no public mapping
	// to require; what the room needs is that a current candidate reached the peer
	// that was aiming at the old path.
	if got.Candidate == nil || got.Candidate.PrivateAddr == "" {
		t.Fatalf("punch sync carried no candidate: %+v", got.Candidate)
	}
	if got.PeerID != idBefore {
		t.Fatalf("punch sync came from a different identity: %s -> %s", idBefore, got.PeerID)
	}

	// The whole point: no re-dial, no re-join, nothing for the room to re-punch.
	s.mu.Lock()
	sigAfter := s.sig
	s.mu.Unlock()
	if sigAfter != sigBefore {
		t.Fatal("RefreshNetwork replaced the signaling connection; that is a rebuild, not a refresh")
	}
	if s.LocalID() != idBefore || s.LocalIP() != vipBefore {
		t.Fatalf("identity moved: %s/%s -> %s/%s", idBefore, vipBefore, s.LocalID(), s.LocalIP())
	}
}

// With nobody in the room a refresh must be a no-op rather than a panic or a
// signaling write on a half-open session.
func TestRefreshNetworkWithNoPeersIsHarmless(t *testing.T) {
	srv, err := signaling.NewServer("127.0.0.1:0", signaling.Options{})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	defer srv.Close()
	addr := srv.Addr().String()

	s, err := NewSession(&Config{
		ServerAddr: addr,
		STUNAddr:   addr,
		DeviceID:   "device-solo",
		TimeoutSec: 3,
	}, nullListener{})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer s.Disconnect()
	s.Connect("solo")
	deadline := time.Now().Add(15 * time.Second)
	for s.LocalIP() == "" {
		if time.Now().After(deadline) {
			t.Fatal("never joined the room")
		}
		time.Sleep(50 * time.Millisecond)
	}
	s.RefreshNetwork()
	if len(s.knownPeerIDs()) != 0 {
		t.Fatalf("solo room should have no peers, got %d", len(s.knownPeerIDs()))
	}
}
