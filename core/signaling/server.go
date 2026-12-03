package signaling

import (
	"crypto/tls"
	"log"
	"net"
	"strings"
	"sync"
	"time"

	"p2p/core/auth"
	"p2p/core/protocol"
)

// DefaultNetwork is the virtual subnet used when Options.Network is empty.
const DefaultNetwork = "10.9.0.0/24"

// Server is the signaling TCP server.
type Server struct {
	ln            net.Listener
	hub           *Hub
	stunServers   []string
	network       *net.IPNet
	auth          *authConfig
	logger        *log.Logger
	verbose       bool
	mu            sync.Mutex
	conns         map[net.Conn]struct{}
	connIPs       map[string]int
	lastSeen      map[net.Conn]time.Time
	maxConnsPerIP int
	wg            sync.WaitGroup
	done          chan struct{}
	once          sync.Once
}

// idleTimeout is how long a member may stay silent before the server reaps its
// connection (frees its virtual address). Clients heartbeat every 10s, so this is
// three missed beats plus margin. It is now only a backstop: a device that comes
// back takes its slot over immediately, and the reap exists for the case where it
// never returns at all. EasyTier runs 3.5s/15s; 10s/30s keeps the same order of
// magnitude without quadrupling signalling traffic on the shared box.
const idleTimeout = 30 * time.Second

// Options configures the server.
type Options struct {
	// STUNServers is a list of STUN server host:port addresses pushed to every
	// client in MsgWelcome so clients probe multiple public STUN endpoints.
	STUNServers []string
	// Logger receives operational messages; nil disables logging.
	Logger *log.Logger
	// Verbose enables per-member join/leave and rejection logs in addition
	// to the startup/shutdown messages.
	Verbose bool
	// Network is the virtual subnet for per-room address allocation.
	// Empty defaults to DefaultNetwork. Set to "0.0.0.0/0" to disable
	// virtual IP assignment.
	Network string
	// Secret is a service-level pre-shared key. When set (or Users is set),
	// every signaling connection must complete the mutual auth handshake.
	Secret string
	// Users maps username -> password for per-user authentication. When set,
	// the client must present a valid username and password.
	Users map[string]string
	// MaxConnsPerIP limits concurrent signaling connections per source IP.
	// 0 means unlimited.
	MaxConnsPerIP int
	// MaxRoomMembers limits members per room. 0 means unlimited.
	MaxRoomMembers int
	// TLSConfig, when set, makes the signaling listener serve TLS.
	TLSConfig *tls.Config
}

// NewServer listens on addr and serves signaling.
func NewServer(addr string, opts Options) (*Server, error) {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, err
	}
	if opts.TLSConfig != nil {
		ln = tls.NewListener(ln, opts.TLSConfig)
	}
	network := opts.Network
	if network == "" {
		network = DefaultNetwork
	}
	var ipnet *net.IPNet
	if network != "0.0.0.0/0" {
		if _, ipnet, err = net.ParseCIDR(network); err != nil {
			ln.Close()
			return nil, err
		}
	}
	var stuns []string
	if len(opts.STUNServers) > 0 {
		stuns = append([]string(nil), opts.STUNServers...)
	}
	s := &Server{
		ln:            ln,
		hub:           NewHub(),
		stunServers:   stuns,
		network:       ipnet,
		logger:        opts.Logger,
		verbose:       opts.Verbose,
		conns:         make(map[net.Conn]struct{}),
		connIPs:       make(map[string]int),
		lastSeen:      make(map[net.Conn]time.Time),
		maxConnsPerIP: opts.MaxConnsPerIP,
		done:          make(chan struct{}),
	}
	if opts.MaxRoomMembers > 0 {
		s.hub.SetMaxMembers(opts.MaxRoomMembers)
	}
	if opts.Secret != "" || len(opts.Users) > 0 {
		s.auth = newAuthConfig(opts.Secret, opts.Users)
	}
	s.wg.Add(1)
	go s.acceptLoop()
	s.wg.Add(1)
	go s.reapLoop()
	return s, nil
}

// reapLoop closes member connections that have been silent too long, so
// crashed/half-open clients release their virtual addresses and rooms stay
// clean.
func (s *Server) reapLoop() {
	defer s.wg.Done()
	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-s.done:
			return
		case <-ticker.C:
			s.mu.Lock()
			now := time.Now()
			for c, last := range s.lastSeen {
				if now.Sub(last) > idleTimeout {
					c.Close()
				}
			}
			s.mu.Unlock()
		}
	}
}

// logf emits a verbose operational log line when enabled.
func (s *Server) logf(format string, args ...interface{}) {
	if s.verbose && s.logger != nil {
		s.logger.Printf(format, args...)
	}
}

// tokenState renders a room token for logs without leaking secrets.
// cleanName bounds a client-announced display name: display-only, but it is
// echoed to every other client, so keep it short and free of control bytes.
func cleanName(s string) string {
	s = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, s)
	s = strings.TrimSpace(s)
	if len(s) > 48 {
		s = strings.ToValidUTF8(s[:48], "")
	}
	return s
}

func tokenState(token string) string {
	if token == "" {
		return "open"
	}
	return "protected"
}

// Network returns the configured virtual subnet.
func (s *Server) Network() string {
	if s.network == nil {
		return ""
	}
	return s.network.String()
}

// Addr returns the listen address.
func (s *Server) Addr() net.Addr { return s.ln.Addr() }

func (s *Server) acceptLoop() {
	defer s.wg.Done()
	for {
		conn, err := s.ln.Accept()
		if err != nil {
			select {
			case <-s.done:
				return
			default:
			}
			continue
		}
		s.wg.Add(1)
		go s.handleConn(conn)
	}
}

// handleConn runs the per-connection state machine.
func (s *Server) handleConn(conn net.Conn) {
	defer s.wg.Done()
	defer conn.Close()
	ip := remoteIP(conn)
	if ip != "" && s.maxConnsPerIP > 0 {
		s.mu.Lock()
		if s.connIPs[ip] >= s.maxConnsPerIP {
			s.mu.Unlock()
			s.fail(conn, "too many connections from this IP")
			return
		}
		s.connIPs[ip]++
		s.mu.Unlock()
		defer func() {
			s.mu.Lock()
			s.connIPs[ip]--
			if s.connIPs[ip] == 0 {
				delete(s.connIPs, ip)
			}
			s.mu.Unlock()
		}()
	}
	s.mu.Lock()
	s.conns[conn] = struct{}{}
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.conns, conn)
		delete(s.lastSeen, conn)
		s.mu.Unlock()
	}()

	// First frame must be a hello.
	hello, err := ReadMsg(conn)
	if err != nil || hello.Type != protocol.MsgHello {
		s.fail(conn, "expected hello")
		return
	}
	// Mutual authentication handshake (server auth + client auth).
	if s.auth != nil {
		if !s.authenticate(conn, hello) {
			return
		}
	}
	s.touch(conn)
	id := protocol.NewPeerID()
	roomID := hello.Room
	token := hello.Token

	mem := &member{id: id, conn: conn, deviceID: hello.DeviceID, name: cleanName(hello.Name), preferredIP: strings.TrimSpace(hello.PreferredIP)}

	// One device is one member. A second connection carrying the same device id
	// takes the slot back -- and with it the virtual address -- instead of adding
	// an entry next to a previous connection that a network switch left half-open
	// with no FIN to deliver. That residue is what made two clients show different
	// room lists.
	var vip string
	created := false
	replaced := false
	if v, ok := s.hub.takeOver(roomID, hello.DeviceID, token, mem); ok {
		vip, replaced = v, true
	}
	if !replaced {
		var err error
		vip, created, err = s.hub.join(roomID, token, mem, s.network)
		if err != nil {
			s.fail(conn, err.Error())
			s.logf("member rejected room %q from %s: %v", roomID, conn.RemoteAddr(), err)
			return
		}
	}
	if created {
		s.logf("room %q created (token %s)", roomID, tokenState(token))
	}
	if replaced {
		s.logf("member resumed room %q: peer=%s vip=%s device=%s remote=%s (previous connection replaced)", roomID, id.String(), vip, hello.DeviceID, conn.RemoteAddr())
	} else {
		s.logf("member joined room %q: peer=%s vip=%s remote=%s", roomID, id.String(), vip, conn.RemoteAddr())
	}

	// All writes to a member's conn go through member.mu to avoid concurrent
	// frame interleaving with broadcast/forward goroutines.
	members := s.hub.membersInfo(roomID)
	mem.mu.Lock()
	WriteMsg(conn, protocol.Message{
		Type:        protocol.MsgWelcome,
		PeerID:      id.String(),
		VirtualIP:   vip,
		Network:     s.Network(),
		STUNServers: s.stunServers,
	})
	WriteMsg(conn, protocol.Message{Type: protocol.MsgMembers, Members: members})
	mem.mu.Unlock()
	// Announce the full member list to everyone else.
	s.hub.broadcast(roomID, id, protocol.Message{Type: protocol.MsgMembers, Members: members})

	for {
		msg, err := ReadMsg(conn)
		if err != nil {
			break
		}
		s.touch(conn)
		switch msg.Type {
		case protocol.MsgCandidate:
			if msg.Candidate == nil {
				continue
			}
			// forward the candidate to the targeted peer
			tid, err := protocol.ParsePeerID(msg.Candidate.PeerID)
			if err != nil {
				continue
			}
			s.hub.sendTo(roomID, tid, msg)
		case protocol.MsgPunchSync:
			if msg.TargetID == "" {
				continue
			}
			tid, err := protocol.ParsePeerID(msg.TargetID)
			if err != nil {
				continue
			}
			msg.PeerID = id.String()
			s.hub.sendTo(roomID, tid, msg)
		case protocol.MsgPing:
			// Heartbeat -- and the authoritative snapshot. Answering every ping
			// with the current member list is what makes client views converge:
			// a join/leave broadcast lost while a connection was flaky used to
			// leave that client showing a peer that had already gone, and no
			// later event would correct it.
			mem.mu.Lock()
			_ = WriteMsg(conn, protocol.Message{Type: protocol.MsgMembers, Members: s.hub.membersInfo(roomID)})
			mem.mu.Unlock()
		case protocol.MsgLeave:
			goto done
		default:
			// ignore unknown frames
		}
	}
done:
	// A replaced connection is not a departure. Its peer id and virtual address
	// belong to the newcomer now, so running the leave path here would evict a
	// live member and free an address that is in use.
	if !mem.replaced.Load() {
		s.logf("member left room %q: peer=%s vip=%s remote=%s", roomID, id.String(), mem.vip, conn.RemoteAddr())
		s.hub.freeOnLeave(roomID, id)
		s.hub.leave(roomID, id)
		s.hub.broadcast(roomID, id, protocol.Message{Type: protocol.MsgMembers, Members: s.hub.membersInfo(roomID)})
	}
}

func remoteIP(conn net.Conn) string {
	if a, ok := conn.RemoteAddr().(*net.TCPAddr); ok {
		return a.IP.String()
	}
	return ""
}

func (s *Server) fail(conn net.Conn, reason string) {
	WriteMsg(conn, protocol.Message{Type: protocol.MsgError, Error: reason})
}

// touch records that a connection is alive.
func (s *Server) touch(conn net.Conn) {
	s.mu.Lock()
	s.lastSeen[conn] = time.Now()
	s.mu.Unlock()
}

// authConfig holds the server's credential material. credKeys maps username
// to the derived HMAC key; when Users is empty, secret is a shared PSK.
type authConfig struct {
	secret   string
	credKeys map[string][]byte // user -> derived key
}

func newAuthConfig(secret string, users map[string]string) *authConfig {
	a := &authConfig{secret: secret}
	if len(users) > 0 {
		a.credKeys = make(map[string][]byte, len(users))
		for u, p := range users {
			a.credKeys[u] = auth.CredKey(p, u)
		}
	}
	return a
}

// keyFor returns the credential key for a user, or nil when unauthorised.
func (a *authConfig) keyFor(user string) []byte {
	if a.credKeys != nil {
		return a.credKeys[user]
	}
	if a.secret != "" {
		return auth.CredKey(a.secret, user)
	}
	return nil
}

// authenticate runs the mutual handshake: the server proves it knows the
// shared credential (client auth) and requires the client to prove it too
// (server auth). Returns false (closing the connection) on failure.
func (s *Server) authenticate(conn net.Conn, hello protocol.Message) bool {
	clientNonce := hello.Nonce
	key := s.auth.keyFor(hello.User)
	if key == nil {
		s.fail(conn, "unauthorized")
		return false
	}
	serverNonce := auth.RandomNonce()
	if err := WriteMsg(conn, protocol.Message{Type: protocol.MsgChallenge, Nonce: serverNonce}); err != nil {
		return false
	}
	authMsg, err := ReadMsg(conn)
	if err != nil || authMsg.Type != protocol.MsgAuth {
		s.fail(conn, "authentication required")
		return false
	}
	want := auth.Proof(key, "client", clientNonce, serverNonce)
	if !auth.Equal(authMsg.Proof, want) {
		s.fail(conn, "invalid credentials")
		return false
	}
	proof := auth.Proof(key, "server", serverNonce, clientNonce)
	return WriteMsg(conn, protocol.Message{Type: protocol.MsgAuthOK, Proof: proof}) == nil
}

// Close shuts the server down.
func (s *Server) Close() {
	s.once.Do(func() {
		close(s.done)
		s.ln.Close()
		s.mu.Lock()
		for c := range s.conns {
			c.Close()
		}
		s.mu.Unlock()
		s.wg.Wait()
	})
}
