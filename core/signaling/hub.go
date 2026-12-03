package signaling

import (
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"sync"
	"sync/atomic"

	"p2p/core/protocol"
)

// member is a connected peer inside a room.
type member struct {
	id   protocol.PeerID
	conn net.Conn
	vip  string
	// deviceID names the device this connection came from, empty when the client
	// did not say. It is what keeps one phone to one member across reconnects.
	deviceID string
	// name is the human-readable label announced in MsgHello (hostname, phone
	// model). Display-only; the server never interprets it.
	name string
	// preferredIP is the virtual address the client asked for. Honoured only
	// when it is a free host address inside the room subnet; otherwise the room
	// falls back to automatic allocation.
	preferredIP string
	mu          sync.Mutex // serialises writes to conn
	// replaced marks a connection that lost its slot to a newer connection of the
	// same device. Its handler must then skip the leave path: the virtual address
	// now belongs to the newcomer, and freeing it would evict a live member.
	replaced atomic.Bool
}

// Room tracks members sharing a coordination context.
type Room struct {
	id      string
	token   string
	network *net.IPNet
	usedIP  map[string]bool
	mu      sync.Mutex
	members map[string]*member
}

// Hub manages rooms.
type Hub struct {
	mu         sync.Mutex
	rooms      map[string]*Room
	maxMembers int // 0 means unlimited
}

// NewHub creates an empty hub.
func NewHub() *Hub {
	return &Hub{rooms: make(map[string]*Room)}
}

// SetMaxMembers caps the number of members per room. 0 disables the cap.
func (h *Hub) SetMaxMembers(n int) {
	h.mu.Lock()
	h.maxMembers = n
	h.mu.Unlock()
}

// ErrBadToken is returned when a room secret does not match.
var ErrBadToken = errors.New("signaling: room token mismatch")

// join adds a member to a room, creating it on first use. When the room is
// created the given token becomes its secret; later joiners must match it.
// network is the virtual subnet addresses are allocated from.
func (h *Hub) join(roomID, token string, m *member, network *net.IPNet) (vip string, created bool, err error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	r, ok := h.rooms[roomID]
	if !ok {
		r = &Room{
			id:      roomID,
			token:   token,
			network: network,
			usedIP:  make(map[string]bool),
			members: make(map[string]*member),
		}
		h.rooms[roomID] = r
		created = true
	} else if r.token != "" && r.token != token {
		return "", false, ErrBadToken
	}
	if h.maxMembers > 0 && len(r.members) >= h.maxMembers {
		return "", created, fmt.Errorf("signaling: room %q is full", roomID)
	}
	if r.network != nil {
		vip, err = r.assignIP(m.preferredIP)
		if err != nil {
			return "", created, err
		}
	}
	m.vip = vip
	r.mu.Lock()
	r.members[m.id.String()] = m
	r.mu.Unlock()
	return vip, created, nil
}

// takeOver hands an existing device's slot -- virtual address included -- to a new
// connection and closes the old one.
//
// Keyed by device rather than by connection, and applied even when the old
// connection is still nominally open: after a network switch the stale TCP
// produces no FIN, so waiting for it to disappear means waiting for the idle reap,
// during which the room holds two members and two addresses for one phone and the
// clients disagree about who is present. The newcomer inherits the address, so a
// reconnect does not drift to a third one either.
//
// The room token is enforced exactly as join does: a device id is not a
// credential, so without this check anyone who learned one could displace a live
// peer.
func (h *Hub) takeOver(roomID, deviceID, token string, m *member) (string, bool) {
	if deviceID == "" {
		return "", false
	}
	h.mu.Lock()
	r, ok := h.rooms[roomID]
	h.mu.Unlock()
	if !ok || r.token != "" && r.token != token {
		return "", false
	}
	var (
		old   *member
		vip   string
		found bool
	)
	r.mu.Lock()
	for _, cand := range r.members {
		if cand.deviceID != deviceID || cand.conn == m.conn {
			continue
		}
		// Deterministic when more than one entry survived an earlier bug: the
		// lowest address is the one that has been in use longest.
		if !found || vipLess(cand.vip, vip) {
			old, vip, found = cand, cand.vip, true
		}
	}
	if !found {
		r.mu.Unlock()
		return "", false
	}
	m.vip = vip
	old.replaced.Store(true)
	delete(r.members, old.id.String())
	r.members[m.id.String()] = m
	r.mu.Unlock()

	// Closed outside the lock: the old handler wakes, finds its slot already taken
	// over, and must not run the leave path.
	old.conn.Close()
	return vip, true
}

// vipLess orders IPv4 dotted strings numerically, which plain string comparison
// gets wrong at the third octet boundary (10.9.0.10 < 10.9.0.9 as text).
func vipLess(a, b string) bool {
	var na, nb [4]int
	naN, _ := fmt.Sscanf(a, "%d.%d.%d.%d", &na[0], &na[1], &na[2], &na[3])
	nbN, _ := fmt.Sscanf(b, "%d.%d.%d.%d", &nb[0], &nb[1], &nb[2], &nb[3])
	if naN != 4 || nbN != 4 {
		return a < b
	}
	for i := range na {
		if na[i] != nb[i] {
			return na[i] < nb[i]
		}
	}
	return false
}

// assignIP returns the next free host address in the subnet.
// usableIP reports whether ip is an assignable host address inside the room
// subnet (IPv4, not the network address, not the broadcast address).
func usableIP(network *net.IPNet, ip net.IP) bool {
	ip4 := ip.To4()
	if ip4 == nil || network == nil || !network.Contains(ip4) {
		return false
	}
	ones, bits := network.Mask.Size()
	if bits != 32 || ones >= 32 {
		return false
	}
	addr := binary.BigEndian.Uint32(ip4)
	mask := binary.BigEndian.Uint32(network.Mask)
	hostMask := ^mask
	return addr&hostMask != 0 && addr&hostMask != hostMask
}

// assignIP hands out a virtual address: the preferred one when it is valid and
// free, otherwise the lowest free host address.
func (r *Room) assignIP(preferred string) (string, error) {
	if preferred != "" {
		if ip := net.ParseIP(preferred); usableIP(r.network, ip) {
			s := ip.To4().String()
			if !r.usedIP[s] {
				r.usedIP[s] = true
				return s, nil
			}
		}
	}
	ones, bits := r.network.Mask.Size()
	if bits != 32 {
		return "", errors.New("signaling: only IPv4 subnets supported")
	}
	maxHosts := 1 << (32 - ones)
	if maxHosts > 256 {
		maxHosts = 256
	}
	for i := 1; i < maxHosts-1; i++ {
		ip := ipAt(r.network, i)
		if ip == nil {
			break
		}
		s := ip.String()
		if !r.usedIP[s] {
			r.usedIP[s] = true
			return s, nil
		}
	}
	return "", fmt.Errorf("signaling: no free address in %v", r.network)
}

// freeIP releases an address back to the pool.
func (r *Room) freeIP(ip string) {
	if ip != "" {
		delete(r.usedIP, ip)
	}
}

// ipAt computes the host-th address in a subnet (host is the offset added to
// the network base). Returns nil when the result falls outside the subnet.
func ipAt(n *net.IPNet, host int) net.IP {
	ip := make(net.IP, len(n.IP))
	copy(ip, n.IP)
	add := host
	for j := len(ip) - 1; j >= 0 && add > 0; j-- {
		total := int(ip[j]) + add
		ip[j] = byte(total)
		add = total >> 8
	}
	if !n.Contains(ip) {
		return nil
	}
	return ip
}

// leave removes a member and returns the remaining member ids.
func (h *Hub) leave(roomID string, id protocol.PeerID) []string {
	h.mu.Lock()
	r, ok := h.rooms[roomID]
	h.mu.Unlock()
	if !ok {
		return nil
	}
	key := id.String()
	r.mu.Lock()
	delete(r.members, key)
	var rest []string
	for k := range r.members {
		rest = append(rest, k)
	}
	r.mu.Unlock()
	return rest
}

// freeOnLeave releases the address of a departing member.
func (h *Hub) freeOnLeave(roomID string, id protocol.PeerID) {
	h.mu.Lock()
	r, ok := h.rooms[roomID]
	h.mu.Unlock()
	if !ok {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if m := r.members[id.String()]; m != nil {
		r.freeIP(m.vip)
	}
}

// membersInfo returns the peer id + virtual ip of every member.
func (h *Hub) membersInfo(roomID string) []protocol.MemberInfo {
	h.mu.Lock()
	r, ok := h.rooms[roomID]
	h.mu.Unlock()
	if !ok {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]protocol.MemberInfo, 0, len(r.members))
	for _, m := range r.members {
		out = append(out, protocol.MemberInfo{PeerID: m.id.String(), VirtualIP: m.vip, Name: m.name})
	}
	return out
}

// networkOf returns the virtual subnet of a room.
func (h *Hub) networkOf(roomID string) string {
	h.mu.Lock()
	r, ok := h.rooms[roomID]
	h.mu.Unlock()
	if !ok || r.network == nil {
		return ""
	}
	return r.network.String()
}

// lookup returns a member of a room.
func (h *Hub) lookup(roomID string, id protocol.PeerID) *member {
	h.mu.Lock()
	r, ok := h.rooms[roomID]
	h.mu.Unlock()
	if !ok {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.members[id.String()]
}

// broadcast sends a message to every member of a room except skip.
func (h *Hub) broadcast(roomID string, skip protocol.PeerID, m protocol.Message) {
	h.mu.Lock()
	r, ok := h.rooms[roomID]
	h.mu.Unlock()
	if !ok {
		return
	}
	r.mu.Lock()
	mm := make([]*member, 0, len(r.members))
	for k, mem := range r.members {
		if k == skip.String() {
			continue
		}
		mm = append(mm, mem)
	}
	r.mu.Unlock()
	for _, mem := range mm {
		mem.mu.Lock()
		WriteMsg(mem.conn, m)
		mem.mu.Unlock()
	}
}

// sendTo delivers a message to one member of a room.
func (h *Hub) sendTo(roomID string, id protocol.PeerID, m protocol.Message) bool {
	mem := h.lookup(roomID, id)
	if mem == nil {
		return false
	}
	mem.mu.Lock()
	defer mem.mu.Unlock()
	return WriteMsg(mem.conn, m) == nil
}
