// Package protocol defines the shared wire types used across the P2P stack:
// peer identifiers, signaling messages and NAT candidates.
package protocol

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
)

// PeerID is a 16-byte random identifier assigned by the signaling server.
type PeerID [16]byte

// NewPeerID returns a fresh random peer identifier.
func NewPeerID() PeerID {
	var id PeerID
	if _, err := rand.Read(id[:]); err != nil {
		panic(err)
	}
	return id
}

// String renders the identifier as 32 lowercase hex characters.
func (id PeerID) String() string {
	return hex.EncodeToString(id[:])
}

// Less orders identifiers so both peers can elect the same role from the pair
// of IDs alone, without an extra round trip.
func (id PeerID) Less(other PeerID) bool {
	for i := range id {
		if id[i] != other[i] {
			return id[i] < other[i]
		}
	}
	return false
}

// ParsePeerID parses a 32-char hex string into a PeerID.
func ParsePeerID(s string) (PeerID, error) {
	var id PeerID
	b, err := hex.DecodeString(s)
	if err != nil || len(b) != 16 {
		return id, errors.New("invalid peer id")
	}
	copy(id[:], b)
	return id, nil
}

// Signaling message types.
const (
	MsgHello = "hello"
	// MsgPunchSync asks the server to relay our current external address to one
	// peer: a CGNAT that re-dials changes its anchor while the session lives.
	MsgPunchSync = "punch_sync"
	MsgChallenge = "challenge"
	MsgAuth      = "auth"
	MsgAuthOK    = "auth_ok"
	MsgWelcome   = "welcome"
	MsgMembers   = "members"
	MsgCandidate = "candidate"
	MsgPing      = "ping"
	MsgError     = "error"
	MsgLeave     = "leave"
)

// MemberInfo describes one node of the virtual network.
type MemberInfo struct {
	PeerID    string `json:"peer_id"`
	VirtualIP string `json:"virtual_ip"`
	// Name is the human-readable device name the client announced (hostname /
	// phone model). Empty when the client predates the field.
	Name string `json:"name,omitempty"`
}

// Candidate carries everything a peer needs to attempt hole punching
// against another peer.
type Candidate struct {
	PeerID      string `json:"peer_id"`
	VirtualIP   string `json:"virtual_ip"`
	NATType     string `json:"nat_type"`
	PublicAddr  string `json:"public_addr"`
	PrivateAddr string `json:"private_addr"`
	// ExtraPrivateAddrs carries the sender's other interface addresses (ip:port)
	// so a peer that shares one of them, but not the primary, still gets a
	// same-LAN path. Absent from older senders.
	ExtraPrivateAddrs []string `json:"extra_private_addrs,omitempty"`
	PortDelta         int      `json:"port_delta"`
	PortStep          int      `json:"port_step,omitempty"`
	// X25519Pub is the sender's X25519 public key (hex, 32 bytes) used to
	// derive a per-pair data-plane AEAD key. Older peers omit it and the
	// session falls back to plaintext data.
	X25519Pub string `json:"x25519_pub,omitempty"`
	// UPnPAddr is an externally mapped address the sender pinned on its own
	// gateway (NAT-PMP / UPnP IGD). Unlike a hole punched by traffic, it is
	// reachable before the sender sends anything, so a peer that learns it can
	// connect without waiting for a guess to collide. Empty for peers that have
	// no gateway mapping; older peers neither send nor read this field.
	UPnPAddr string `json:"upnp_addr,omitempty"`
	// PrivateCIDRs are the sender's interface subnets in CIDR form. Same-LAN
	// detection needs the real mask: a carrier link can be a /29 and a corporate
	// VLAN a /21, and comparing the first three octets gets both wrong. Peers
	// that predate this field simply fall back to the coarse comparison.
	PrivateCIDRs []string `json:"private_cidrs,omitempty"`
	// PortPreserve / PortPreserveOffset describe a measured port-preserving
	// allocator: the peer can then compute our mapped port from our local one
	// instead of searching for it. Omitted when the property was not measured.
	PortPreserve       bool `json:"port_preserve,omitempty"`
	PortPreserveOffset int  `json:"port_preserve_offset,omitempty"`
	// PortBlockMin/PortBlockMax bound the allocation block our NAT was measured to
	// hand ports from, letting a peer sweep that block instead of 1..65535.
	PortBlockMin int `json:"port_block_min,omitempty"`
	PortBlockMax int `json:"port_block_max,omitempty"`
	// IPv6Addr is a globally reachable IPv6 address for the sender. A peer that is
	// dual-stack too can use it directly, which skips IPv4 NAT traversal entirely.
	IPv6Addr string `json:"ipv6_addr,omitempty"`
}

// Message is the JSON-over-TCP wire frame exchanged over signaling.
type Message struct {
	Type      string `json:"type"`
	Room      string `json:"room,omitempty"`
	Token     string `json:"token,omitempty"`
	PeerID    string `json:"peer_id,omitempty"`
	VirtualIP string `json:"virtual_ip,omitempty"`
	Network   string `json:"network,omitempty"`
	// DeviceID is sent in MsgHello and names the *device*, not the process: the
	// same phone on Wi-Fi and on cellular, or an app restarted after a crash, all
	// present the same value. The server uses it to enforce "one device, one
	// member" -- a second connection from the same device takes over the slot and
	// its virtual address, instead of leaving a phantom next to a connection whose
	// FIN never arrived because the network disappeared. PeerID stays per-connection.
	DeviceID string `json:"device_id,omitempty"`
	// Name is the human-readable device name (hostname, phone model) announced in
	// MsgHello and carried on to every member snapshot, so peers can show names
	// instead of bare addresses. Optional; older clients simply omit it.
	Name string `json:"name,omitempty"`
	// PreferredIP asks the server for a specific virtual address. Honoured only
	// when it lies inside the room subnet and is free; otherwise the server falls
	// back to automatic allocation, so a stale or colliding value is harmless.
	PreferredIP string `json:"preferred_ip,omitempty"`
	// STUNServers is pushed by the server in MsgWelcome so one deployment can
	// configure the observation points once instead of every client repeating them
	// -- the multi-STUN sampling an egress-pool announcement depends on.
	STUNServers []string `json:"stun_servers,omitempty"`
	// TargetID names the single peer a message is meant for, used by MsgPunchSync
	// so a re-dialled CGNAT can hand its new external address to the peer that is
	// still failing to reach it, without broadcasting to the whole room.
	TargetID string `json:"target_id,omitempty"`
	// AnchorAddr is the lightweight form of a punch sync: just the sender's current
	// external address. A full Candidate may be carried instead, which also refreshes
	// the egress pool and allocator facts.
	AnchorAddr string       `json:"anchor_addr,omitempty"`
	Members    []MemberInfo `json:"members,omitempty"`
	Candidate  *Candidate   `json:"candidate,omitempty"`
	User       string       `json:"user,omitempty"`
	Nonce      string       `json:"nonce,omitempty"`
	Proof      string       `json:"proof,omitempty"`
	Error      string       `json:"error,omitempty"`
}
