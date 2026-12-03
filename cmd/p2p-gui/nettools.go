package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os/exec"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"p2p/core/stun"
)

type PingResult struct {
	Reachable   bool    `json:"reachable"`
	Transmitted int     `json:"transmitted"`
	Received    int     `json:"received"`
	LossPercent float64 `json:"lossPercent"`
	AvgMs       float64 `json:"avgMs"`
	Detail      string  `json:"detail"`
	Output      string  `json:"output"`
}

type EchoResult struct {
	OK    bool   `json:"ok"`
	RTTMs int64  `json:"rttMs"`
	Reply string `json:"reply"`
	Error string `json:"error"`
}

type NATCheckResult struct {
	OK          bool     `json:"ok"`
	NATType     string   `json:"natType"`
	LocalAddr   string   `json:"localAddr"`
	PublicAddr  string   `json:"publicAddr"`
	Preserve    string   `json:"preserve"`
	PortStep    int      `json:"portStep"`
	BlockRange  string   `json:"blockRange"`
	EgressIPs   []string `json:"egressIPs"`
	EgressPool  string   `json:"egressPool"`
	Evidence    string   `json:"evidence"`
	Error       string   `json:"error"`
	DurationMs  int64    `json:"durationMs"`
}

var (
	reWinStats = regexp.MustCompile(`(?is)(?:Sent|已发送)\s*=\s*(\d+)[,，]\s*(?:Received|已接收)\s*=\s*(\d+)`)
	reWinAvg   = regexp.MustCompile(`(?is)(?:Average|平均)\s*=\s*(\d+)\s*ms`)
	reWinTime  = regexp.MustCompile(`(?is)(?:time|时间)\s*[=<]\s*([\d.]+)\s*ms`)
	reUnixStat = regexp.MustCompile(`(\d+)\s+packets transmitted,\s+(\d+)\s+(?:packets\s+)?received`)
	reUnixRTT  = regexp.MustCompile(`=\s*[\d.]+/([\d.]+)/[\d.]+/`)
)

// ValidatePingHost rejects non-IP strings before calling OS ping.
func ValidatePingHost(host string) (string, error) {
	clean := strings.TrimSpace(host)
	if clean == "" {
		return "", errors.New("请先输入或选择目标虚拟 IP")
	}
	ip := net.ParseIP(clean)
	if ip == nil {
		return "", fmt.Errorf("无效的 IP 地址：%s", clean)
	}
	return ip.String(), nil
}

// ParsePingOutput extracts packet stats and average RTT from Windows or Unix ping output.
func ParsePingOutput(output string, defaultCount int) PingResult {
	res := PingResult{
		Transmitted: defaultCount,
		LossPercent: 100,
		Output:      strings.TrimSpace(output),
	}

	if m := reWinStats.FindStringSubmatch(output); len(m) == 3 {
		res.Transmitted, _ = strconv.Atoi(m[1])
		res.Received, _ = strconv.Atoi(m[2])
	} else if m := reUnixStat.FindStringSubmatch(output); len(m) == 3 {
		res.Transmitted, _ = strconv.Atoi(m[1])
		res.Received, _ = strconv.Atoi(m[2])
	} else {
		// Fallback: count individual reply lines with RTT
		matches := reWinTime.FindAllStringSubmatch(output, -1)
		if len(matches) > 0 {
			res.Received = len(matches)
			if res.Transmitted < res.Received {
				res.Transmitted = res.Received
			}
		}
	}

	if res.Transmitted > 0 {
		res.LossPercent = float64(res.Transmitted-res.Received) * 100.0 / float64(res.Transmitted)
	}
	res.Reachable = res.Received > 0

	if m := reUnixRTT.FindStringSubmatch(output); len(m) == 2 {
		res.AvgMs, _ = strconv.ParseFloat(m[1], 64)
	} else if m := reWinAvg.FindStringSubmatch(output); len(m) == 2 {
		res.AvgMs, _ = strconv.ParseFloat(m[1], 64)
	} else if res.Received > 0 {
		matches := reWinTime.FindAllStringSubmatch(output, -1)
		var sum float64
		for _, mm := range matches {
			if v, err := strconv.ParseFloat(mm[1], 64); err == nil {
				sum += v
			}
		}
		if len(matches) > 0 {
			res.AvgMs = sum / float64(len(matches))
		}
	}

	if res.Reachable {
		res.Detail = fmt.Sprintf("应答 %d/%d，平均 %.1f ms", res.Received, res.Transmitted, res.AvgMs)
	} else {
		res.Detail = firstMeaningfulLine(output)
		if res.Detail == "" {
			res.Detail = "无应答（请确认虚拟网卡已启用、已直连对端，且对端未拦截 ICMP）"
		}
	}
	return res
}

func firstMeaningfulLine(output string) string {
	for _, line := range strings.Split(output, "\n") {
		line = strings.TrimSpace(line)
		low := strings.ToLower(line)
		if line == "" {
			continue
		}
		if strings.Contains(low, "timed out") ||
			strings.Contains(low, "unreachable") ||
			strings.Contains(low, "failure") ||
			strings.Contains(line, "请求超时") ||
			strings.Contains(line, "无法访问") ||
			strings.Contains(line, "一般故障") {
			return line
		}
	}
	return ""
}

func RunPing(ctx context.Context, host string, count int) PingResult {
	ipStr, err := ValidatePingHost(host)
	if err != nil {
		return PingResult{Detail: err.Error(), LossPercent: 100}
	}
	if count <= 0 || count > 20 {
		count = 4
	}
	runCtx, cancel := context.WithTimeout(ctx, time.Duration(count*2+6)*time.Second)
	defer cancel()

	var cmd *exec.Cmd
	if runtime.GOOS == "windows" {
		cmd = exec.CommandContext(runCtx, "ping", "-n", strconv.Itoa(count), "-w", "1500", ipStr)
	} else {
		cmd = exec.CommandContext(runCtx, "ping", "-c", strconv.Itoa(count), "-W", "2", ipStr)
	}
	HideCommandWindow(cmd)
	outBytes, runErr := cmd.CombinedOutput()
	out := string(outBytes)
	res := ParsePingOutput(out, count)
	if runErr != nil && !res.Reachable && res.Detail == "" {
		res.Detail = runErr.Error()
	}
	return res
}

func RunTCPEcho(host string, port int, payload string, timeout time.Duration) EchoResult {
	ipStr, err := ValidatePingHost(host)
	if err != nil {
		return EchoResult{Error: err.Error()}
	}
	if port <= 0 || port > 65535 {
		port = 7000
	}
	if payload == "" {
		payload = "hello-p2p"
	}
	if timeout <= 0 {
		timeout = 4 * time.Second
	}
	target := net.JoinHostPort(ipStr, strconv.Itoa(port))
	start := time.Now()
	conn, err := net.DialTimeout("tcp", target, timeout)
	if err != nil {
		return EchoResult{
			RTTMs: time.Since(start).Milliseconds(),
			Error: err.Error(),
		}
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(timeout))
	reqBytes := []byte(payload)
	if _, err := conn.Write(reqBytes); err != nil {
		return EchoResult{
			RTTMs: time.Since(start).Milliseconds(),
			Error: err.Error(),
		}
	}
	buf := make([]byte, len(reqBytes))
	n, err := io.ReadFull(conn, buf)
	rtt := time.Since(start).Milliseconds()
	if err != nil && n == 0 {
		return EchoResult{RTTMs: rtt, Error: err.Error()}
	}
	return EchoResult{
		OK:    n > 0,
		RTTMs: rtt,
		Reply: string(buf[:n]),
	}
}

// RunNATCheck runs a standalone STUN classification & carrier egress pool probe.
func RunNATCheck(serverAddr, stunList string) NATCheckResult {
	start := time.Now()
	srv := EnsurePort(strings.TrimSpace(serverAddr), defaultSignalPort)
	if srv == "" {
		return NATCheckResult{Error: "请先配置服务器地址"}
	}
	addr, err := net.ResolveUDPAddr("udp4", srv)
	if err != nil {
		return NATCheckResult{Error: fmt.Sprintf("解析服务器地址失败：%v", err)}
	}
	conn, err := net.ListenUDP("udp4", nil)
	if err != nil {
		return NATCheckResult{Error: fmt.Sprintf("创建本地 UDP 套接字失败：%v", err)}
	}
	defer conn.Close()

	var secs []string
	for _, s := range strings.Split(stunList, ",") {
		if s = strings.TrimSpace(s); s != "" {
			secs = append(secs, s)
		}
	}
	c := &stun.Client{
		Conn:             conn,
		Server:           addr,
		SecondaryTimeout: 900 * time.Millisecond,
		StepSamples:      stun.DefaultStepSamples,
		Secondaries:      secs,
	}
	det, err := c.Detect()
	if err != nil {
		return NATCheckResult{
			DurationMs: time.Since(start).Milliseconds(),
			Error:      err.Error(),
		}
	}
	res := NATCheckResult{
		OK:         true,
		NATType:    string(det.NATType),
		LocalAddr:  conn.LocalAddr().String(),
		PublicAddr: det.PublicAddr(),
		PortStep:   det.PortStep,
		Evidence:   det.Method(),
		DurationMs: time.Since(start).Milliseconds(),
	}
	if det.LocalAddr != nil {
		res.LocalAddr = det.LocalAddr.String()
	}
	if det.PortPreserve {
		res.Preserve = fmt.Sprintf("是（偏移 %+d）", det.PortPreserveOffset)
	} else {
		res.Preserve = "否 / 未测得"
	}
	if det.PortBlockMin > 0 {
		res.BlockRange = fmt.Sprintf("%d..%d", det.PortBlockMin, det.PortBlockMax)
	}
	for _, ip := range det.ObservedIPs {
		if ip != nil {
			res.EgressIPs = append(res.EgressIPs, ip.String())
		}
	}
	if pool := det.CoveringPool(); pool != nil {
		res.EgressPool = pool.String()
	}
	return res
}

// TCPEchoServer runs an inbound TCP echo daemon on port 7000 so peers can verify TUN connectivity.
type TCPEchoServer struct {
	mu       sync.Mutex
	ln       net.Listener
	port     int
	running  bool
	lastErr  string
	stopOnce sync.Once
}

func StartTCPEchoServer(port int) *TCPEchoServer {
	s := &TCPEchoServer{port: port}
	// An elevated restart starts the new process before the old one has fully
	// exited, so the port can still be held for a moment. Retry briefly instead
	// of reporting "not listening" for the rest of the session.
	var ln net.Listener
	var err error
	deadline := time.Now().Add(time.Second)
	for {
		ln, err = net.Listen("tcp", fmt.Sprintf("0.0.0.0:%d", port))
		if err == nil || time.Now().After(deadline) {
			break
		}
		time.Sleep(250 * time.Millisecond)
	}
	if err != nil {
		s.lastErr = err.Error()
		return s
	}
	s.ln = ln
	s.running = true
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				s.mu.Lock()
				s.running = false
				s.mu.Unlock()
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				_ = conn.SetDeadline(time.Now().Add(15 * time.Second))
				_, _ = io.CopyN(conn, conn, 64*1024)
			}(c)
		}
	}()
	return s
}

func (s *TCPEchoServer) Status() (bool, int, string) {
	if s == nil {
		return false, 0, ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.running, s.port, s.lastErr
}

func (s *TCPEchoServer) Close() {
	if s == nil {
		return
	}
	s.stopOnce.Do(func() {
		if s.ln != nil {
			_ = s.ln.Close()
		}
	})
}
