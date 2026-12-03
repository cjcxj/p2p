package signaling

import (
	"net"
	"testing"

	"p2p/core/protocol"
)

func TestHubMaxMembers(t *testing.T) {
	h := NewHub()
	h.SetMaxMembers(1)
	_, network, err := net.ParseCIDR("10.9.0.0/24")
	if err != nil {
		t.Fatal(err)
	}

	m1 := &member{id: protocol.NewPeerID()}
	if _, _, err := h.join("room", "tok", m1, network); err != nil {
		t.Fatalf("first join: %v", err)
	}

	m2 := &member{id: protocol.NewPeerID()}
	if _, _, err := h.join("room", "tok", m2, network); err == nil {
		t.Fatal("expected room-full error")
	}
}

// TestPreferredIPHonouredAndFallback covers the fixed-address contract: a free
// preferred address is honoured, a taken one falls back to automatic
// allocation, and network/broadcast/out-of-subnet/garbage values are ignored.
func TestPreferredIPHonouredAndFallback(t *testing.T) {
	h := NewHub()
	_, network, err := net.ParseCIDR("10.9.0.0/24")
	if err != nil {
		t.Fatal(err)
	}
	join := func(preferred string) string {
		t.Helper()
		m := &member{id: protocol.NewPeerID(), preferredIP: preferred}
		vip, _, err := h.join("r", "", m, network)
		if err != nil {
			t.Fatalf("join(preferred=%q): %v", preferred, err)
		}
		return vip
	}

	if vip := join(""); vip != "10.9.0.1" {
		t.Fatalf("first automatic address = %q, want 10.9.0.1", vip)
	}
	if vip := join("10.9.0.42"); vip != "10.9.0.42" {
		t.Fatalf("free preferred address = %q, want 10.9.0.42", vip)
	}
	if vip := join("10.9.0.42"); vip != "10.9.0.2" {
		t.Fatalf("taken preferred address = %q, want fallback 10.9.0.2", vip)
	}
	for _, bad := range []string{"10.9.0.0", "10.9.0.255", "192.168.1.5", "not-an-ip", "10.9.0.1"} {
		vip := join(bad)
		if vip == bad {
			t.Fatalf("preferred %q must not be honoured", bad)
		}
	}
}
