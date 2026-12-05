package p2p

import (
	"net"
	"testing"
	"time"
)

func freeLoopbackPort(t *testing.T, network string) int {
	t.Helper()
	if network == "tcp" {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("probe tcp port: %v", err)
		}
		defer ln.Close()
		return ln.Addr().(*net.TCPAddr).Port
	}
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("probe udp port: %v", err)
	}
	defer pc.Close()
	return pc.LocalAddr().(*net.UDPAddr).Port
}

// netstackPair builds two punched sessions whose WireGuard interfaces live in
// userspace stacks -- the no-VPN shape on the client side.
func netstackPair(t *testing.T) (a, b *Session) {
	t.Helper()
	a = fakeSession(t, net.ParseIP("10.9.0.1"))
	b = fakeSession(t, net.ParseIP("10.9.0.2"))
	if err := a.AttachNetstack(1280); err != nil {
		t.Fatalf("attach netstack a: %v", err)
	}
	if err := b.AttachNetstack(1280); err != nil {
		t.Fatalf("attach netstack b: %v", err)
	}
	publishCandidate(t, a, b)
	publishCandidate(t, b, a)
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if ok, _ := a.ph.Connected(b.id); ok {
			return a, b
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("sessions did not punch each other")
	return nil, nil
}

// TestNetstackStreamProxyCarriesTCP is the Moonlight shape: a local loopback
// listener forwards into the userspace stack, across the punched WireGuard
// tunnel, to a TCP service bound to the peer's virtual address.
func TestNetstackStreamProxyCarriesTCP(t *testing.T) {
	a, b := netstackPair(t)

	ln, err := b.wgNetstack.ListenTCP(&net.TCPAddr{IP: net.ParseIP("10.9.0.2"), Port: 47984})
	if err != nil {
		t.Fatalf("netstack listen: %v", err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				buf := make([]byte, 64)
				n, err := c.Read(buf)
				if err != nil {
					return
				}
				_, _ = c.Write(buf[:n])
			}(c)
		}
	}()

	free := freeLoopbackPort(t, "tcp")
	addrs, err := a.startStreamProxy("10.9.0.2", []proxyPort{{free, 47984}}, nil)
	if err != nil {
		t.Fatalf("start stream proxy: %v", err)
	}
	defer a.StopStreamProxy()

	c, err := net.DialTimeout("tcp", addrs, 5*time.Second)
	if err != nil {
		t.Fatalf("dial proxy %s: %v", addrs, err)
	}
	defer c.Close()
	if _, err := c.Write([]byte("hello-moonlight")); err != nil {
		t.Fatalf("write: %v", err)
	}
	_ = c.SetReadDeadline(time.Now().Add(10 * time.Second))
	buf := make([]byte, 64)
	n, err := c.Read(buf)
	if err != nil {
		t.Fatalf("read echo: %v", err)
	}
	if got := string(buf[:n]); got != "hello-moonlight" {
		t.Fatalf("echo = %q", got)
	}
}

// TestNetstackStreamProxyCarriesUDP covers the video/audio/control legs: a
// loopback UDP socket is relayed per client through the stack.
func TestNetstackStreamProxyCarriesUDP(t *testing.T) {
	a, b := netstackPair(t)

	uc, err := b.wgNetstack.ListenUDP(&net.UDPAddr{IP: net.ParseIP("10.9.0.2"), Port: 47998})
	if err != nil {
		t.Fatalf("netstack listen udp: %v", err)
	}
	defer uc.Close()
	go func() {
		buf := make([]byte, 2048)
		for {
			n, addr, err := uc.ReadFrom(buf)
			if err != nil {
				return
			}
			_, _ = uc.WriteTo(buf[:n], addr)
		}
	}()

	free := freeLoopbackPort(t, "udp")
	addrs, err := a.startStreamProxy("10.9.0.2", nil, []proxyPort{{free, 47998}})
	if err != nil {
		t.Fatalf("start stream proxy: %v", err)
	}
	defer a.StopStreamProxy()

	c, err := net.Dial("udp", addrs)
	if err != nil {
		t.Fatalf("dial proxy %s: %v", addrs, err)
	}
	defer c.Close()
	if _, err := c.Write([]byte("video-packet")); err != nil {
		t.Fatalf("write: %v", err)
	}
	_ = c.SetReadDeadline(time.Now().Add(10 * time.Second))
	buf := make([]byte, 2048)
	n, err := c.Read(buf)
	if err != nil {
		t.Fatalf("read echo: %v", err)
	}
	if got := string(buf[:n]); got != "video-packet" {
		t.Fatalf("echo = %q", got)
	}
}

// TestNetstackStreamProxyNeedsStack pins the precondition: the proxy is only
// meaningful with the userspace stack attached.
func TestNetstackStreamProxyNeedsStack(t *testing.T) {
	s := fakeSession(t, net.ParseIP("10.9.0.1"))
	if _, err := s.StartStreamProxy("10.9.0.2"); err == nil {
		t.Fatal("expected an error without AttachNetstack")
	}
}
