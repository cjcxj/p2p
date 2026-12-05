package p2p

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"strings"
	"sync"
	"time"

	wgnetstack "golang.zx2c4.com/wireguard/tun/netstack"
)

// proxyPort maps a loopback listen port to the same-numbered port on the
// peer. Sunshine's defaults are used in production; tests pass their own.
type proxyPort struct{ listen, target int }

// streamProxyTCPPorts and streamProxyUDPPorts are the ports Moonlight dials on
// a host, in Sunshine's defaults. The userspace proxy listens on the same
// numbers on loopback, so Moonlight only needs to be pointed at 127.0.0.1.
var (
	streamProxyTCPPorts = []proxyPort{{47984, 47984}, {47989, 47989}, {48010, 48010}}
	streamProxyUDPPorts = []proxyPort{{47998, 47998}, {47999, 47999}, {48000, 48000}, {48002, 48002}}
)

// AttachNetstack brings the session's WireGuard interface up inside a gVisor
// userspace stack instead of a kernel/vpn-service TUN device. The session then
// has no system interface at all: traffic is injected with StartStreamProxy,
// which dials the peer's virtual address through the stack. This is the
// no-VPN mode -- no VpnService consent, no tun descriptor, no system VPN slot.
func (s *Session) AttachNetstack(mtu int) error {
	s.tunMu.Lock()
	defer s.tunMu.Unlock()

	s.mu.Lock()
	legacy := s.cfg.LegacyMesh
	attached := s.tunFile != nil || s.tunnel != nil
	closed := s.closed
	vip := s.vip
	s.mu.Unlock()
	if legacy {
		return errors.New("p2p: AttachNetstack needs the WireGuard data plane (Config.LegacyMesh is set)")
	}
	if attached {
		return errors.New("p2p: tun already attached")
	}
	if closed {
		return net.ErrClosed
	}
	if vip == nil {
		return errors.New("p2p: session not ready (no virtual address)")
	}
	v4 := vip.To4()
	if v4 == nil {
		return errors.New("p2p: virtual address is not IPv4")
	}
	addr, ok := netip.AddrFromSlice(v4)
	if !ok {
		return errors.New("p2p: virtual address is not IPv4")
	}
	if mtu <= 0 {
		mtu = 1280
	}
	dev, ns, err := wgnetstack.CreateNetTUN([]netip.Addr{addr}, nil, mtu)
	if err != nil {
		return err
	}
	if err := s.startTunnelLocked(dev, "netstack"); err != nil {
		return err
	}
	s.mu.Lock()
	s.wgNetstack = ns
	s.mu.Unlock()
	return nil
}

// StartStreamProxy listens on Moonlight's ports on 127.0.0.1 and forwards each
// connection or flow to targetIP through the userspace stack. It returns the
// loopback addresses it bound (comma-separated) for the UI to show. Requires
// AttachNetstack.
func (s *Session) StartStreamProxy(targetIP string) (string, error) {
	return s.startStreamProxy(targetIP, streamProxyTCPPorts, streamProxyUDPPorts)
}

func (s *Session) startStreamProxy(targetIP string, tcpPorts, udpPorts []proxyPort) (string, error) {
	target := net.ParseIP(strings.TrimSpace(targetIP))
	if target == nil || target.To4() == nil {
		return "", errors.New("p2p: target virtual IP is invalid")
	}
	s.mu.Lock()
	ns := s.wgNetstack
	existing := s.streamProxy
	s.mu.Unlock()
	if ns == nil {
		return "", errors.New("p2p: netstack not attached (call AttachNetstack first)")
	}
	if existing != nil {
		return "", errors.New("p2p: stream proxy already running")
	}

	p := &streamProxy{ns: ns, target: target.To4(), stop: make(chan struct{})}
	var addrs []string
	for _, pp := range tcpPorts {
		ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", pp.listen))
		if err != nil {
			p.Close()
			return "", fmt.Errorf("p2p: listen 127.0.0.1:%d: %w", pp.listen, err)
		}
		p.tcp = append(p.tcp, ln)
		addrs = append(addrs, ln.Addr().String())
		go p.serveTCP(ln, pp.target)
	}
	for _, pp := range udpPorts {
		pc, err := net.ListenPacket("udp", fmt.Sprintf("127.0.0.1:%d", pp.listen))
		if err != nil {
			p.Close()
			return "", fmt.Errorf("p2p: listen 127.0.0.1:%d: %w", pp.listen, err)
		}
		p.udp = append(p.udp, pc)
		addrs = append(addrs, pc.LocalAddr().String())
		go p.serveUDP(pc, pp.target)
	}
	s.mu.Lock()
	if s.closed || s.wgNetstack != ns {
		s.mu.Unlock()
		p.Close()
		return "", net.ErrClosed
	}
	s.streamProxy = p
	s.mu.Unlock()
	return strings.Join(addrs, ","), nil
}

// StopStreamProxy closes the loopback listeners. The session and the tunnel
// stay up, so a later StartStreamProxy works without re-punching.
func (s *Session) StopStreamProxy() {
	s.mu.Lock()
	p := s.streamProxy
	s.streamProxy = nil
	s.mu.Unlock()
	if p != nil {
		p.Close()
	}
}

// StreamProxy listens on loopback and relays Moonlight's traffic into the
// userspace WireGuard stack.
type streamProxy struct {
	ns     *wgnetstack.Net
	target net.IP
	stop   chan struct{}
	once   sync.Once

	mu  sync.Mutex
	tcp []net.Listener
	udp []net.PacketConn
}

func (p *streamProxy) Close() {
	p.once.Do(func() {
		close(p.stop)
		p.mu.Lock()
		for _, ln := range p.tcp {
			_ = ln.Close()
		}
		for _, pc := range p.udp {
			_ = pc.Close()
		}
		p.mu.Unlock()
	})
}

func (p *streamProxy) serveTCP(ln net.Listener, port int) {
	for {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		go func(c net.Conn) {
			defer c.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			rc, err := p.ns.DialContextTCP(ctx, &net.TCPAddr{IP: p.target, Port: port})
			cancel()
			if err != nil {
				return
			}
			defer rc.Close()
			done := make(chan struct{}, 2)
			go func() { _, _ = io.Copy(rc, c); done <- struct{}{} }()
			go func() { _, _ = io.Copy(c, rc); done <- struct{}{} }()
			<-done
		}(c)
	}
}

func (p *streamProxy) serveUDP(pc net.PacketConn, port int) {
	clients := make(map[string]*streamUDPClient)
	var mu sync.Mutex
	closeAll := func() {
		mu.Lock()
		for _, c := range clients {
			_ = c.conn.Close()
		}
		clients = map[string]*streamUDPClient{}
		mu.Unlock()
	}
	go func() {
		t := time.NewTicker(2 * time.Minute)
		defer t.Stop()
		for {
			select {
			case <-p.stop:
				return
			case <-t.C:
				mu.Lock()
				for k, c := range clients {
					c.mu.Lock()
					idle := time.Since(c.lastSeen)
					c.mu.Unlock()
					if idle > 5*time.Minute {
						_ = c.conn.Close()
						delete(clients, k)
					}
				}
				mu.Unlock()
			}
		}
	}()

	buf := make([]byte, 65535)
	for {
		n, addr, err := pc.ReadFrom(buf)
		if err != nil {
			closeAll()
			return
		}
		key := addr.String()
		mu.Lock()
		c := clients[key]
		if c == nil {
			rc, err := p.ns.DialUDP(nil, &net.UDPAddr{IP: p.target, Port: port})
			if err != nil {
				mu.Unlock()
				continue
			}
			c = &streamUDPClient{conn: rc, lastSeen: time.Now()}
			clients[key] = c
			go func(c *streamUDPClient, to net.Addr) {
				b := make([]byte, 65535)
				for {
					n, err := c.conn.Read(b)
					if err != nil {
						return
					}
					c.mu.Lock()
					c.lastSeen = time.Now()
					c.mu.Unlock()
					if _, err := pc.WriteTo(b[:n], to); err != nil {
						return
					}
				}
			}(c, addr)
		}
		c.mu.Lock()
		c.lastSeen = time.Now()
		c.mu.Unlock()
		mu.Unlock()
		_, _ = c.conn.Write(buf[:n])
	}
}

type streamUDPClient struct {
	conn     net.Conn
	mu       sync.Mutex
	lastSeen time.Time
}
