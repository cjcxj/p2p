package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseAndFormatP2PURL(t *testing.T) {
	base := DefaultConnConfig()
	cfg, err := ParseP2PURL("p2p://alice:s3cr3t@1.2.3.4:9000/my-room?token=tok1&tls=1&stun=a:3478,b:3478&insecure=1&tls_name=sig.example.com", base)
	if err != nil {
		t.Fatalf("ParseP2PURL failed: %v", err)
	}
	if cfg.ServerAddr != "1.2.3.4:9000" {
		t.Fatalf("serverAddr = %q, want 1.2.3.4:9000", cfg.ServerAddr)
	}
	if cfg.Room != "my-room" || cfg.AuthUser != "alice" || cfg.AuthSecret != "s3cr3t" {
		t.Fatalf("unexpected auth/room: %+v", cfg)
	}
	if cfg.Token != "tok1" || !cfg.TLS || !cfg.TLSInsecureSkipVerify || cfg.TLSServerName != "sig.example.com" {
		t.Fatalf("unexpected tls/token flags: %+v", cfg)
	}
	if cfg.STUNList != "a:3478,b:3478" {
		t.Fatalf("stunList = %q", cfg.STUNList)
	}

	formatted := FormatP2PURL(cfg)
	roundtrip, err := ParseP2PURL(formatted, DefaultConnConfig())
	if err != nil {
		t.Fatalf("roundtrip failed: %v (%s)", err, formatted)
	}
	if roundtrip.ServerAddr != cfg.ServerAddr || roundtrip.Room != cfg.Room || roundtrip.AuthUser != cfg.AuthUser || roundtrip.AuthSecret != cfg.AuthSecret || roundtrip.Token != cfg.Token || roundtrip.TLS != cfg.TLS {
		t.Fatalf("roundtrip mismatch: got %+v want %+v", roundtrip, cfg)
	}

	// Default port + secret-only userinfo
	cfg2, err := ParseP2PURL("p2p://roompass@example.com/demo", DefaultConnConfig())
	if err != nil {
		t.Fatalf("secret-only parse failed: %v", err)
	}
	if cfg2.ServerAddr != "example.com:8080" || cfg2.AuthSecret != "roompass" || cfg2.Room != "demo" {
		t.Fatalf("unexpected cfg2: %+v", cfg2)
	}
}

func TestConfigPersistenceRoundtrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sub", "config.json")
	cfg := DefaultConnConfig()
	cfg.ServerAddr = "10.0.0.1:8080"
	cfg.Room = "office"
	cfg.TLS = true
	in := PersistedState{
		Config:   cfg,
		TargetIP: "10.9.0.5",
		Profiles: []Profile{{ID: "p1", Name: "办公室", Config: cfg}},
	}
	if err := SavePersistedState(path, in); err != nil {
		t.Fatalf("SavePersistedState: %v", err)
	}
	out := LoadPersistedState(path)
	if out.Config.ServerAddr != cfg.ServerAddr || out.Config.Room != cfg.Room || !out.Config.TLS {
		t.Fatalf("config mismatch: %+v", out.Config)
	}
	if len(out.Profiles) != 1 || out.Profiles[0].Name != "办公室" {
		t.Fatalf("profiles mismatch: %+v", out.Profiles)
	}
	if out.TargetIP != "10.9.0.5" {
		t.Fatalf("targetIp = %q", out.TargetIP)
	}
}

func TestParsePingOutput(t *testing.T) {
	winEN := `
Pinging 10.9.0.2 with 32 bytes of data:
Reply from 10.9.0.2: bytes=32 time=18ms TTL=64
Reply from 10.9.0.2: bytes=32 time=22ms TTL=64

Ping statistics for 10.9.0.2:
    Packets: Sent = 2, Received = 2, Lost = 0 (0% loss),
Approximate round trip times in milli-seconds:
    Minimum = 18ms, Maximum = 22ms, Average = 20ms`
	r1 := ParsePingOutput(winEN, 4)
	if !r1.Reachable || r1.Transmitted != 2 || r1.Received != 2 || r1.AvgMs != 20 {
		t.Fatalf("unexpected winEN parse: %+v", r1)
	}

	winZH := `
正在 Ping 10.9.0.3 具有 32 字节的数据:
来自 10.9.0.3 的回复: 字节=32 时间=6ms TTL=64
来自 10.9.0.3 的回复: 字节=32 时间=10ms TTL=64

10.9.0.3 的 Ping 统计信息:
    数据包: 已发送 = 4，已接收 = 2，丢失 = 2 (50% 丢失)，
往返行程的估计时间(以毫秒为单位):
    最短 = 6ms，最长 = 10ms，平均 = 8ms`
	r2 := ParsePingOutput(winZH, 4)
	if !r2.Reachable || r2.Transmitted != 4 || r2.Received != 2 || r2.AvgMs != 8 {
		t.Fatalf("unexpected winZH parse: %+v", r2)
	}

	if _, err := ValidatePingHost("10.9.0.2; calc"); err == nil {
		t.Fatalf("expected invalid IP error")
	}
	if ip, err := ValidatePingHost("10.9.0.2"); err != nil || ip != "10.9.0.2" {
		t.Fatalf("unexpected valid IP parse: %q %v", ip, err)
	}
}

func TestServerTokenAuthGuard(t *testing.T) {
	ctrl := NewController(filepath.Join(t.TempDir(), "cfg.json"))
	defer ctrl.Shutdown()

	srv, err := NewLocalServer(ctrl, "127.0.0.1:0", "secret-token-123")
	if err != nil {
		t.Fatalf("NewLocalServer: %v", err)
	}
	defer srv.Close()

	// Unauthenticated request must fail
	req1 := httptest.NewRequest(http.MethodGet, "/api/state", nil)
	rec1 := httptest.NewRecorder()
	srv.httpServer.Handler.ServeHTTP(rec1, req1)
	if rec1.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated /api/state = %d, want 401", rec1.Code)
	}

	// Authenticated via header succeeds
	req2 := httptest.NewRequest(http.MethodGet, "/api/state", nil)
	req2.Header.Set("X-Session-Token", "secret-token-123")
	rec2 := httptest.NewRecorder()
	srv.httpServer.Handler.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusOK {
		t.Fatalf("authenticated /api/state = %d, want 200", rec2.Code)
	}
	var st UIState
	if err := json.Unmarshal(rec2.Body.Bytes(), &st); err != nil {
		t.Fatalf("invalid json state: %v", err)
	}
	if st.Phase != "idle" {
		t.Fatalf("phase = %q, want idle", st.Phase)
	}

	// Launch index with token sets cookie and renders HTML
	req3 := httptest.NewRequest(http.MethodGet, "/?token=secret-token-123", nil)
	rec3 := httptest.NewRecorder()
	srv.httpServer.Handler.ServeHTTP(rec3, req3)
	if rec3.Code != http.StatusOK || !strings.Contains(rec3.Body.String(), "P2P") {
		t.Fatalf("index response failed: code=%d", rec3.Code)
	}
}
