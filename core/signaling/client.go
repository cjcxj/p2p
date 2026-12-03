package signaling

import (
	"crypto/tls"
	"errors"
	"net"
	"sync"
	"time"

	"p2p/core/auth"
	"p2p/core/protocol"
)

// Auth carries the client's credential for the mutual auth handshake. Secret
// is a pre-shared key or, when User is set, the user's password.
type Auth struct {
	User   string
	Secret string
}

// Client is a signaling connection.
type Client struct {
	conn net.Conn

	mu      sync.Mutex
	peerID  protocol.PeerID
	vip     string
	network string
	// stunServers is the observation-point list the server pushed in MsgWelcome;
	// one deployment configures it once instead of every client repeating flags.
	stunServers []string
	closed      bool

	// OnMessage is invoked from the read goroutine for each inbound frame.
	OnMessage func(protocol.Message) error
	// OnClose is invoked once when the connection ends.
	OnClose func(err error)
}

// Hello carries the optional device attributes announced in MsgHello.
type Hello struct {
	DeviceID    string
	Name        string
	PreferredIP string
}

// Dial connects to a signaling server and performs the handshake. deviceID names
// this device and is stable across processes and network changes: it is what lets
// the server keep one device to one member instead of accumulating a phantom per
// reconnect. deviceName is the human-readable label peers will see; both may be
// empty.
func Dial(addr, room, token string, a *Auth, deviceID, deviceName string) (*Client, error) {
	return DialHello(addr, room, token, a, Hello{DeviceID: deviceID, Name: deviceName})
}

// DialHello is Dial with the full hello payload (device identity, display name,
// preferred virtual address).
func DialHello(addr, room, token string, a *Auth, h Hello) (*Client, error) {
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		return nil, err
	}
	return handshake(conn, room, token, a, h)
}

// DialTLS connects to a signaling server over TLS and performs the same
// handshake. The caller supplies the client TLS configuration (ServerName,
// root CAs, InsecureSkipVerify, etc.).
func DialTLS(addr, room, token string, a *Auth, cfg *tls.Config, deviceID, deviceName string) (*Client, error) {
	return DialTLSHello(addr, room, token, a, cfg, Hello{DeviceID: deviceID, Name: deviceName})
}

// DialTLSHello is DialTLS with the full hello payload.
func DialTLSHello(addr, room, token string, a *Auth, cfg *tls.Config, h Hello) (*Client, error) {
	conn, err := tls.Dial("tcp", addr, cfg)
	if err != nil {
		return nil, err
	}
	return handshake(conn, room, token, a, h)
}

func handshake(conn net.Conn, room, token string, a *Auth, h Hello) (*Client, error) {
	c := &Client{conn: conn}

	hello := protocol.Message{
		Type:        protocol.MsgHello,
		Room:        room,
		Token:       token,
		DeviceID:    h.DeviceID,
		Name:        h.Name,
		PreferredIP: h.PreferredIP,
	}
	clientNonce := ""
	didAuth := false
	if a != nil {
		clientNonce = auth.RandomNonce()
		hello.User = a.User
		hello.Nonce = clientNonce
	}
	if err := WriteMsg(conn, hello); err != nil {
		conn.Close()
		return nil, err
	}

	for {
		m, err := ReadMsg(conn)
		if err != nil {
			conn.Close()
			return nil, err
		}
		switch m.Type {
		case protocol.MsgChallenge:
			if a == nil {
				conn.Close()
				return nil, errors.New("signaling: server requires authentication")
			}
			// client proves itself to the server
			key := auth.CredKey(a.Secret, a.User)
			serverNonce := m.Nonce
			proof := auth.Proof(key, "client", clientNonce, serverNonce)
			if err := WriteMsg(conn, protocol.Message{Type: protocol.MsgAuth, User: a.User, Proof: proof}); err != nil {
				conn.Close()
				return nil, err
			}
			// server proves itself to the client
			ok, err := ReadMsg(conn)
			if err != nil {
				conn.Close()
				return nil, err
			}
			if ok.Type != protocol.MsgAuthOK {
				conn.Close()
				return nil, &ServerError{"authentication failed"}
			}
			want := auth.Proof(key, "server", serverNonce, clientNonce)
			if !auth.Equal(ok.Proof, want) {
				conn.Close()
				return nil, errors.New("signaling: server authentication failed")
			}
			didAuth = true
		case protocol.MsgWelcome:
			if a != nil && !didAuth {
				// client configured auth but the server never challenged:
				// refuse to talk to a server that cannot prove itself
				conn.Close()
				return nil, errors.New("signaling: server does not require authentication")
			}
			id, err := protocol.ParsePeerID(m.PeerID)
			if err != nil {
				conn.Close()
				return nil, err
			}
			c.peerID = id
			c.vip = m.VirtualIP
			c.network = m.Network
			if len(m.STUNServers) > 0 {
				c.stunServers = append([]string(nil), m.STUNServers...)
			}
			return c, nil
		case protocol.MsgError:
			conn.Close()
			return nil, &ServerError{m.Error}
		}
	}
}

// ServerError reports a signaling-side rejection.
type ServerError struct{ Reason string }

func (e *ServerError) Error() string { return "signaling: " + e.Reason }

// PeerID returns the identifier assigned by the server.
func (c *Client) PeerID() protocol.PeerID {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.peerID
}

// VirtualIP returns the virtual address assigned by the server (may be empty
// when the server does not allocate addresses).
func (c *Client) VirtualIP() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.vip
}

// Network returns the room's virtual subnet (may be empty).
func (c *Client) Network() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.network
}

// STUNServers returns the STUN observation points the signaling server advertised,
// or nil when it advertises none. Copied so a caller cannot mutate client state.
func (c *Client) STUNServers() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.stunServers) == 0 {
		return nil
	}
	return append([]string(nil), c.stunServers...)
}

// Send writes a message.
func (c *Client) Send(m protocol.Message) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return net.ErrClosed
	}
	return WriteMsg(c.conn, m)
}

// Run starts the read loop; blocks until the connection closes.
func (c *Client) Run() {
	// periodic heartbeat: lets the server reap us if the TCP half-opens, and each
	// beat brings back the authoritative member list so a missed broadcast cannot
	// leave this client showing a peer that has been gone for a while.
	heartbeat := time.NewTicker(10 * time.Second)
	defer heartbeat.Stop()
	done := make(chan struct{})
	defer close(done)
	go func() {
		for {
			select {
			case <-heartbeat.C:
				if err := c.Send(protocol.Message{Type: protocol.MsgPing}); err != nil {
					return
				}
			case <-done:
				return
			}
		}
	}()
	for {
		m, err := ReadMsg(c.conn)
		if err != nil {
			c.Close()
			if c.OnClose != nil {
				c.OnClose(err)
			}
			return
		}
		if c.OnMessage != nil {
			if err := c.OnMessage(m); err != nil {
				c.Close()
				if c.OnClose != nil {
					c.OnClose(err)
				}
				return
			}
		}
	}
}

// Close terminates the connection.
// Leave announces the departure to the server so it can free our virtual address
// and tell the room immediately. A TCP close on a network that is already gone
// carries no FIN, and without this the server would keep us as a member until the
// idle reap -- tens of seconds of a phantom node for everyone else. Best effort:
// a failure here is exactly the case the reap exists for.
func (c *Client) Leave() {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}
	c.mu.Unlock()
	_ = c.Send(protocol.Message{Type: protocol.MsgLeave})
}

func (c *Client) Close() {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}
	c.closed = true
	c.conn.Close()
	c.mu.Unlock()
}
