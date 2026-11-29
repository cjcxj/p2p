// Package mesh is the message plane that sits on top of the punch engine's
// direct links: it maps virtual addresses to the link that reaches them and
// emulates subnet broadcast/multicast by fanning a frame out to every direct
// link.
//
// It does not forward traffic for anyone else. A frame whose destination is not
// this node is dropped, and a unicast to a peer we have not punched directly
// fails with ErrNoDirectPath instead of flooding the room. So a node is
// reachable through this plane exactly when it is reachable directly -- there is
// no routing through an intermediate node, and no loop-avoidance machinery to
// keep.
package mesh

import (
	"encoding/binary"
	"errors"
	"net"
	"sync"

	"p2p/core/protocol"
)

// ErrNoDirectPath reports that no direct link reaches the destination. Since
// this plane never relays, that is final: the caller must punch the peer or the
// send cannot happen.
var ErrNoDirectPath = errors.New("mesh: no direct path to destination")

// Magic marks every mesh frame carried inside a punch data packet.
const Magic = 0x4D53484D // "MSHM"

// frameHeaderLen is the fixed mesh frame header size.
const frameHeaderLen = 4 + 1 + 1 + 4 + 16 + 16

// Frame flags.
const (
	flagBroadcast uint8 = 0x01
)

// MaxTTL is still written into every frame header. Nothing honors it any more --
// frames are never forwarded -- but the field is part of the on-wire layout, so
// dropping it would break decoding against older peers.
const MaxTTL = 16

// Frame is a routed mesh frame.
type Frame struct {
	Broadcast bool
	Src       net.IP
	Dst       net.IP
	PktID     uint32
	TTL       uint8
	Payload   []byte
}

// Encode serialises a frame.
func Encode(f *Frame) []byte {
	buf := make([]byte, frameHeaderLen+len(f.Payload))
	binary.BigEndian.PutUint32(buf[0:4], Magic)
	flags := byte(0)
	if f.Broadcast {
		flags |= flagBroadcast
	}
	buf[4] = flags
	buf[5] = f.TTL
	binary.BigEndian.PutUint32(buf[6:10], f.PktID)
	copyIP(buf[10:26], f.Src)
	copyIP(buf[26:42], f.Dst)
	copy(buf[42:], f.Payload)
	return buf
}

// Decode parses a frame, rejecting foreign or short packets.
func Decode(b []byte) (*Frame, error) {
	if len(b) < frameHeaderLen {
		return nil, errors.New("mesh: short frame")
	}
	if binary.BigEndian.Uint32(b[0:4]) != Magic {
		return nil, errors.New("mesh: bad magic")
	}
	f := &Frame{
		Broadcast: b[4]&flagBroadcast != 0,
		TTL:       b[5],
		PktID:     binary.BigEndian.Uint32(b[6:10]),
		Src:       net.IPv4(b[10], b[11], b[12], b[13]),
		Dst:       net.IPv4(b[26], b[27], b[28], b[29]),
	}
	f.Payload = append([]byte(nil), b[42:]...)
	return f, nil
}

func copyIP(dst []byte, ip net.IP) {
	if v4 := ip.To4(); v4 != nil {
		// store the v4 address at the head of the 16-byte field
		copy(dst[0:4], v4)
		return
	}
	copy(dst, ip)
}

// Link is a direct link to a peer.
type Link struct {
	PeerID    protocol.PeerID
	Vip       net.IP
	Transport string
	Send      func(payload []byte) error
}

// Node is a mesh node. It is safe for concurrent use.
type Node struct {
	ID  protocol.PeerID
	Vip net.IP
	Net *net.IPNet

	// OnData is invoked for frames delivered to this node (from the calling
	// goroutine). It must not block.
	OnData func(srcIP net.IP, payload []byte) error

	mu        sync.Mutex
	links     map[protocol.PeerID]*Link
	byIP      map[string]protocol.PeerID
	seen      map[seenKey]struct{}
	seenOrder []seenKey
	lastID    uint32
}

// seenKey identifies a frame for deduplication. Using a fixed-size struct
// avoids per-packet fmt/string allocation on the hot path.
type seenKey struct {
	src [4]byte
	id  uint32
}

// maxSeen bounds the mesh deduplication table. Older entries are evicted in
// FIFO order instead of clearing the whole table.
const maxSeen = 8192

// NewNode creates a node with the given virtual address and subnet.
func NewNode(id protocol.PeerID, vip net.IP, network *net.IPNet) *Node {
	return &Node{
		ID:    id,
		Vip:   vip,
		Net:   network,
		links: make(map[protocol.PeerID]*Link),
		byIP:  make(map[string]protocol.PeerID),
		seen:  make(map[seenKey]struct{}),
	}
}

// AddLink registers or refreshes a direct link.
func (n *Node) AddLink(l *Link) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.links[l.PeerID] = l
	if l.Vip != nil {
		n.byIP[l.Vip.String()] = l.PeerID
	}
}

// RemoveLink drops a direct link.
func (n *Node) RemoveLink(peerID protocol.PeerID) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if l := n.links[peerID]; l != nil && l.Vip != nil {
		if n.byIP[l.Vip.String()] == peerID {
			delete(n.byIP, l.Vip.String())
		}
	}
	delete(n.links, peerID)
}

// SendTo delivers a payload to a virtual address over the direct link that
// reaches it. There is no alternative path: without a punched link the send
// fails rather than asking someone else to carry it.
func (n *Node) SendTo(dst net.IP, payload []byte) error {
	n.mu.Lock()
	f := &Frame{Src: n.Vip, Dst: dst, PktID: n.nextID(), TTL: MaxTTL, Payload: payload}
	link := n.links[n.byIP[dst.String()]]
	n.mu.Unlock()

	if link == nil || link.Send == nil {
		return ErrNoDirectPath
	}
	n.markSeen(f)
	return link.Send(Encode(f))
}

// Broadcast fans a payload out to every direct link. The peer that receives it
// delivers it locally and does not pass it on, so coverage is exactly the set of
// links this node actually punched.
func (n *Node) Broadcast(payload []byte) error {
	n.mu.Lock()
	f := &Frame{
		Broadcast: true,
		Src:       n.Vip,
		Dst:       n.broadcastIP(),
		PktID:     n.nextID(),
		TTL:       MaxTTL,
		Payload:   payload,
	}
	links := n.snapshot()
	n.mu.Unlock()

	n.markSeen(f)
	encoded := Encode(f)
	for _, l := range links {
		if l.Send != nil {
			l.Send(encoded)
		}
	}
	return nil
}

// Handle processes a frame received on a direct link: it is delivered when it
// is addressed to this node, or when it is a subnet broadcast/multicast. A frame
// for a third destination is dropped -- this plane carries nothing for anyone
// else, so there is no next hop to pick and no echo to avoid.
func (n *Node) Handle(_ protocol.PeerID, payload []byte) error {
	f, err := Decode(payload)
	if err != nil {
		return err
	}
	if n.duplicate(f) {
		return nil
	}
	n.markSeen(f)

	if n.OnData == nil {
		return nil
	}
	if f.Dst != nil && f.Dst.Equal(n.Vip) {
		return n.OnData(f.Src, f.Payload)
	}
	if f.Broadcast || n.isBroadcast(f.Dst) {
		return n.OnData(f.Src, f.Payload)
	}
	return nil
}

func (n *Node) snapshot() []*Link {
	out := make([]*Link, 0, len(n.links))
	for _, l := range n.links {
		out = append(out, l)
	}
	return out
}

// isBroadcast reports whether dst is the subnet broadcast or a multicast
// address.
func (n *Node) isBroadcast(ip net.IP) bool {
	if ip == nil {
		return false
	}
	if ip.IsMulticast() {
		return true
	}
	if n.Net != nil {
		return ip.Equal(n.broadcastIP())
	}
	return false
}

func (n *Node) broadcastIP() net.IP {
	if n.Net == nil {
		return nil
	}
	ip := make(net.IP, len(n.Net.IP))
	for i := range ip {
		ip[i] = n.Net.IP[i] | ^n.Net.Mask[i]
	}
	return ip.To4()
}

func (n *Node) duplicate(f *Frame) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	_, ok := n.seen[n.seenKey(f)]
	return ok
}

func (n *Node) markSeen(f *Frame) {
	n.mu.Lock()
	defer n.mu.Unlock()
	key := n.seenKey(f)
	if _, ok := n.seen[key]; ok {
		return
	}
	n.seen[key] = struct{}{}
	n.seenOrder = append(n.seenOrder, key)
	if len(n.seenOrder) > maxSeen {
		old := n.seenOrder[0]
		n.seenOrder = n.seenOrder[1:]
		delete(n.seen, old)
	}
}

func (n *Node) seenKey(f *Frame) seenKey {
	var k seenKey
	if v4 := f.Src.To4(); v4 != nil {
		copy(k.src[:], v4)
	}
	k.id = f.PktID
	return k
}

func (n *Node) nextID() uint32 {
	n.lastID++
	if n.lastID == 0 {
		n.lastID = 1
	}
	return n.lastID
}
