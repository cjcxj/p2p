package main

import (
	"context"
	"fmt"
	"net"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"p2p/core/tundev"
	p2p "p2p/sdk"
)

type PeerRow struct {
	PeerID        string `json:"peerId"`
	VirtualIP     string `json:"virtualIp"`
	Name          string `json:"name"`
	NATType       string `json:"natType"`
	Transport     string `json:"transport"`
	Endpoint      string `json:"endpoint"`
	Connected     bool   `json:"connected"`
	BytesSent     uint64 `json:"bytesSent"`
	BytesReceived uint64 `json:"bytesReceived"`
}

type LogEntry struct {
	ID   uint64 `json:"id"`
	TS   string `json:"ts"`
	Kind string `json:"kind"` // info | punch | err | warn
	Text string `json:"text"`
}

type ChatMessage struct {
	ID       uint64 `json:"id"`
	TS       string `json:"ts"`
	Peer     string `json:"peer"`
	Text     string `json:"text"`
	Outbound bool   `json:"outbound"`
}

type UIState struct {
	Phase        string         `json:"phase"`  // idle | connecting | connected | failed | closed
	Tunnel       string         `json:"tunnel"` // off | starting | on
	TunName      string         `json:"tunName"`
	TunError     string         `json:"tunError"`
	FirewallOK   bool           `json:"firewallOk"`
	FirewallNote string         `json:"firewallNote"`
	EchoListening bool          `json:"echoListening"`
	EchoPort     int            `json:"echoPort"`
	LocalID      string         `json:"localId"`
	LocalIP      string         `json:"localIp"`
	Subnet       string         `json:"subnet"`
	NATType      string         `json:"natType"`
	Peers        []PeerRow      `json:"peers"`
	DirectPeers  int            `json:"directPeers"`
	TargetIP     string         `json:"targetIp"`
	Busy         bool           `json:"busy"`
	HasSession   bool           `json:"hasSession"`
	Error        string         `json:"error"`
	Config       ConnConfig     `json:"config"`
	Profiles     []Profile      `json:"profiles"`
	Platform     PlatformStatus `json:"platform"`
	PingBusy     bool           `json:"pingBusy"`
	PingResult   *PingResult    `json:"pingResult"`
	EchoBusy     bool           `json:"echoBusy"`
	EchoResult   *EchoResult    `json:"echoResult"`
	NatBusy      bool           `json:"natBusy"`
	NatResult    *NATCheckResult `json:"natResult"`
	Logs         []LogEntry     `json:"logs"`
	Messages     []ChatMessage  `json:"messages"`
}

type Controller struct {
	mu          sync.Mutex
	cfgPath     string
	state       UIState
	sess        *p2p.Session
	sessionGen  uint64
	fwTunName   string
	echoSrv     *TCPEchoServer
	tray        TrayHandle
	logSeq      uint64
	msgSeq      uint64
	subs        map[chan string]struct{}
	subsMu      sync.Mutex
	quitCh      chan struct{}
	// autoReconnect is armed by Connect and disarmed by Disconnect: an
	// unattended client (the Windows service, or a login-started GUI) must
	// come back by itself after a drop, while an explicit leave stays left.
	autoReconnect    atomic.Bool
	reconnectPending atomic.Bool
	reconnectAttempt atomic.Int32
	// logFile mirrors log entries to disk when running as a service (where
	// there is no console and nobody can open the UI).
	logFile *os.File
	quitOnce    sync.Once
	onTrayTip   func(string)
}

func NewController(cfgPath string) *Controller {
	persisted := LoadPersistedState(cfgPath)
	echo := StartTCPEchoServer(7000)
	echoOK, echoPort, _ := echo.Status()

	c := &Controller{
		cfgPath: cfgPath,
		echoSrv: echo,
		subs:    make(map[chan string]struct{}),
		quitCh:  make(chan struct{}),
		state: UIState{
			Phase:         "idle",
			Tunnel:        "off",
			EchoListening: echoOK,
			EchoPort:      echoPort,
			Config:        persisted.Config,
			Profiles:      persisted.Profiles,
			TargetIP:      persisted.TargetIP,
			Platform:      ProbePlatformStatus(),
			Peers:         []PeerRow{},
			Logs:          []LogEntry{},
			Messages:      []ChatMessage{},
		},
	}
	c.appendLogLocked("info", "P2P 组网桌面控制台已就绪")
	if c.state.Config.DeviceID == "" {
		c.state.Config.DeviceID = randomHex(16)
		c.saveLocked()
	}
	if c.state.Config.DeviceName == "" {
		if host, err := os.Hostname(); err == nil {
			c.state.Config.DeviceName = strings.TrimSpace(host)
			c.saveLocked()
		}
	}
	if echoOK {
		c.appendLogLocked("info", fmt.Sprintf("本地 TCP 回声验证服务已监听 :%d", echoPort))
	}
	go c.statsLoop()
	return c
}

func (c *Controller) SetTray(t TrayHandle) {
	c.mu.Lock()
	c.tray = t
	c.mu.Unlock()
	c.updateTrayTooltip()
}

func (c *Controller) Done() <-chan struct{} {
	return c.quitCh
}

func (c *Controller) Subscribe() (chan string, func()) {
	ch := make(chan string, 32)
	c.subsMu.Lock()
	c.subs[ch] = struct{}{}
	c.subsMu.Unlock()
	return ch, func() {
		c.subsMu.Lock()
		delete(c.subs, ch)
		c.subsMu.Unlock()
	}
}

func (c *Controller) notify() {
	c.subsMu.Lock()
	defer c.subsMu.Unlock()
	for ch := range c.subs {
		select {
		case ch <- "update":
		default:
		}
	}
}

func (c *Controller) Snapshot() UIState {
	c.mu.Lock()
	defer c.mu.Unlock()
	st := c.state
	st.Platform = ProbePlatformStatus()
	st.Peers = append([]PeerRow(nil), c.state.Peers...)
	st.Profiles = append([]Profile(nil), c.state.Profiles...)
	st.Logs = append([]LogEntry(nil), c.state.Logs...)
	st.Messages = append([]ChatMessage(nil), c.state.Messages...)
	return st
}

func (c *Controller) appendLogLocked(kind, text string) {
	c.logSeq++
	entry := LogEntry{
		ID:   c.logSeq,
		TS:   time.Now().Format("15:04:05"),
		Kind: kind,
		Text: text,
	}
	if c.logFile != nil {
		fmt.Fprintf(c.logFile, "%s %s [%s] %s\n", time.Now().Format("2006-01-02"), entry.TS, kind, text)
	}
	c.state.Logs = append(c.state.Logs, entry)
	if len(c.state.Logs) > 400 {
		c.state.Logs = append([]LogEntry(nil), c.state.Logs[len(c.state.Logs)-400:]...)
	}
}

func (c *Controller) addLog(kind, text string) {
	c.mu.Lock()
	c.appendLogLocked(kind, text)
	c.mu.Unlock()
	c.notify()
}

// PreheatTUN pays the first-tunnel creation cost in the background (on
// Windows, loading the wintun driver after boot). The first real OpenTUN
// waits for it, so the cost is paid once instead of racing.
func (c *Controller) PreheatTUN() {
	tundev.Preheat()
}

// SetLogFile mirrors every log line to path (used by the service mode).
func (c *Controller) SetLogFile(path string) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	c.mu.Lock()
	c.logFile = f
	c.mu.Unlock()
	return nil
}

// SetAutoStart registers or removes the login auto-start entry (HKCU Run).
func (c *Controller) SetAutoStart(enable bool) error {
	if err := setAutoStart(enable); err != nil {
		return err
	}
	c.mu.Lock()
	c.state.Platform.AutoStart = enable
	if enable {
		c.appendLogLocked("info", "已开启开机自启动（登录后静默进托盘并自动接入上次房间）")
	} else {
		c.appendLogLocked("info", "已关闭开机自启动")
	}
	c.mu.Unlock()
	c.notify()
	return nil
}

func (c *Controller) saveLocked() {
	_ = SavePersistedState(c.cfgPath, PersistedState{
		Config:   c.state.Config,
		Profiles: c.state.Profiles,
		TargetIP: c.state.TargetIP,
	})
}

func (c *Controller) updateTrayTooltip() {
	c.mu.Lock()
	t := c.tray
	phase := c.state.Phase
	ip := c.state.LocalIP
	room := c.state.Config.Room
	direct := c.state.DirectPeers
	total := len(c.state.Peers)
	c.mu.Unlock()
	if t == nil {
		return
	}
	var tip string
	switch phase {
	case "connected":
		if ip != "" {
			tip = fmt.Sprintf("P2P 组网 [%s] %s · 直连 %d/%d", room, ip, direct, total)
		} else {
			tip = fmt.Sprintf("P2P 组网 [%s] 已接入 · 直连 %d/%d", room, direct, total)
		}
	case "connecting":
		tip = fmt.Sprintf("P2P 组网 [%s] 正在接入…", room)
	default:
		tip = "P2P 组网 · 未连接（点击打开控制台）"
	}
	t.UpdateTooltip(tip)
}

func (c *Controller) SaveConfig(cfg ConnConfig) error {
	cfg = NormalizeConnConfig(cfg)
	if err := ValidateConnConfig(cfg); err != nil {
		return err
	}
	c.mu.Lock()
	if cfg.DeviceID == "" {
		// The UI submits the form fields it knows about; never let a save wipe
		// the persisted machine identity.
		cfg.DeviceID = c.state.Config.DeviceID
	}
	c.state.Config = cfg
	c.saveLocked()
	c.appendLogLocked("info", fmt.Sprintf("已保存配置：%s / #%s", cfg.ServerAddr, cfg.Room))
	c.mu.Unlock()
	c.notify()
	return nil
}

func (c *Controller) SaveProfile(name string, cfg ConnConfig) (Profile, error) {
	name = strings.TrimSpace(name)
	cfg = NormalizeConnConfig(cfg)
	if err := ValidateConnConfig(cfg); err != nil {
		return Profile{}, err
	}
	if name == "" {
		name = cfg.Room + " @ " + cfg.ServerAddr
	}
	prof := Profile{
		ID:     randomHex(6),
		Name:   name,
		Config: cfg,
	}
	c.mu.Lock()
	c.state.Profiles = append([]Profile{prof}, c.state.Profiles...)
	if len(c.state.Profiles) > 20 {
		c.state.Profiles = c.state.Profiles[:20]
	}
	c.saveLocked()
	c.appendLogLocked("info", "已保存预设档案："+name)
	c.mu.Unlock()
	c.notify()
	return prof, nil
}

func (c *Controller) DeleteProfile(id string) {
	c.mu.Lock()
	out := c.state.Profiles[:0]
	for _, p := range c.state.Profiles {
		if p.ID != id {
			out = append(out, p)
		}
	}
	c.state.Profiles = out
	c.saveLocked()
	c.mu.Unlock()
	c.notify()
}

func (c *Controller) SelectTarget(ip string) {
	c.mu.Lock()
	c.state.TargetIP = strings.TrimSpace(ip)
	c.saveLocked()
	c.mu.Unlock()
	c.notify()
}

func (c *Controller) ClearLogs() {
	c.mu.Lock()
	c.state.Logs = []LogEntry{}
	c.appendLogLocked("info", "日志已清空")
	c.mu.Unlock()
	c.notify()
}

func toSDKConfig(cfg ConnConfig) *p2p.Config {
	sc := p2p.Defaults()
	sc.ServerAddr = cfg.ServerAddr
	sc.STUNAddr = cfg.ServerAddr
	sc.Token = cfg.Token
	sc.DeviceID = cfg.DeviceID
	sc.Name = cfg.DeviceName
	sc.PreferredIP = cfg.FixedIP
	sc.AuthUser = cfg.AuthUser
	sc.AuthSecret = cfg.AuthSecret
	sc.STUNSecondaries = cfg.STUNList
	sc.TLS = cfg.TLS
	sc.TLSServerName = cfg.TLSServerName
	sc.TLSInsecureSkipVerify = cfg.TLSInsecureSkipVerify
	sc.PortPrediction = cfg.PortPrediction
	sc.EnableLAN = cfg.EnableLAN
	sc.EnableUPnP = cfg.EnableUPnP
	sc.EnableIPv6 = cfg.EnableIPv6
	sc.Plaintext = cfg.Plaintext
	sc.LegacyMesh = cfg.LegacyMesh
	sc.Debug = cfg.Debug
	sc.TimeoutSec = cfg.TimeoutSec
	sc.PredictionSockets = cfg.PredictionSockets
	sc.PeerPortOffset = cfg.PeerPortOffset
	sc.SymmetricSpray = cfg.SymmetricSpray
	sc.SprayIPMax = cfg.SprayIPMax
	sc.PunchPPS = cfg.PunchPPS
	sc.EscalateAfterMs = cfg.EscalateAfterMs
	return sc
}

func (c *Controller) Connect() error {
	c.autoReconnect.Store(true)
	c.mu.Lock()
	cfg := NormalizeConnConfig(c.state.Config)
	if err := ValidateConnConfig(cfg); err != nil {
		c.state.Error = err.Error()
		c.mu.Unlock()
		c.notify()
		return err
	}
	oldSess := c.sess
	oldFW := c.fwTunName
	c.fwTunName = ""
	c.sess = nil
	c.sessionGen++
	gen := c.sessionGen
	c.state.Phase = "connecting"
	c.state.Tunnel = "off"
	c.state.TunName = ""
	c.state.TunError = ""
	c.state.FirewallOK = false
	c.state.FirewallNote = ""
	c.state.LocalID = ""
	c.state.LocalIP = ""
	c.state.Subnet = ""
	c.state.NATType = ""
	c.state.Peers = []PeerRow{}
	c.state.DirectPeers = 0
	c.state.Error = ""
	c.state.Busy = true
	c.state.HasSession = true
	c.appendLogLocked("info", fmt.Sprintf("正在加入房间 #%s (%s)...", cfg.Room, cfg.ServerAddr))
	c.mu.Unlock()
	c.notify()
	c.updateTrayTooltip()

	if oldFW != "" {
		_ = tundev.RemoveInterfaceFirewallRules(oldFW)
	}
	if oldSess != nil {
		oldSess.Disconnect()
	}

	listener := &sessionListener{ctrl: c, gen: gen}
	sess, err := p2p.NewSession(toSDKConfig(cfg), listener)
	if err != nil {
		c.mu.Lock()
		if c.sessionGen == gen {
			c.state.Busy = false
			c.state.HasSession = false
			c.state.Phase = "failed"
			c.state.Error = err.Error()
			c.appendLogLocked("err", "创建会话失败："+err.Error())
		}
		c.mu.Unlock()
		c.notify()
		c.updateTrayTooltip()
		return err
	}

	c.mu.Lock()
	if c.sessionGen != gen {
		c.mu.Unlock()
		sess.Disconnect()
		return nil
	}
	c.sess = sess
	c.mu.Unlock()

	if err := sess.Connect(cfg.Room); err != nil {
		sess.Disconnect()
		c.mu.Lock()
		if c.sessionGen == gen {
			c.sess = nil
			c.state.Busy = false
			c.state.HasSession = false
			c.state.Phase = "failed"
			c.state.Error = err.Error()
			c.appendLogLocked("err", "连接房间失败："+err.Error())
		}
		c.mu.Unlock()
		c.notify()
		c.updateTrayTooltip()
		return err
	}
	return nil
}

func (c *Controller) Disconnect() {
	c.autoReconnect.Store(false)
	c.mu.Lock()
	sess := c.sess
	fw := c.fwTunName
	c.sess = nil
	c.fwTunName = ""
	c.sessionGen++
	c.state.Phase = "idle"
	c.state.Tunnel = "off"
	c.state.TunName = ""
	c.state.TunError = ""
	c.state.FirewallOK = false
	c.state.FirewallNote = ""
	c.state.Busy = false
	c.state.HasSession = false
	c.state.LocalID = ""
	c.state.LocalIP = ""
	c.state.Subnet = ""
	c.state.NATType = ""
	c.state.Peers = []PeerRow{}
	c.state.DirectPeers = 0
	c.appendLogLocked("info", "已离开房间并释放会话")
	c.mu.Unlock()
	c.notify()
	c.updateTrayTooltip()

	if fw != "" {
		if err := tundev.RemoveInterfaceFirewallRules(fw); err != nil {
			c.addLog("warn", "清理防火墙规则提示："+err.Error())
		}
	}
	if sess != nil {
		sess.Disconnect()
	}
}

func (c *Controller) SetTunnel(enable bool) error {
	c.mu.Lock()
	sess := c.sess
	gen := c.sessionGen
	fw := c.fwTunName
	if !enable {
		c.fwTunName = ""
		c.state.Tunnel = "off"
		c.state.TunName = ""
		c.state.FirewallOK = false
		c.state.FirewallNote = ""
		c.appendLogLocked("info", "正在关闭 WireGuard 虚拟网卡（会话保持在线）")
		c.mu.Unlock()
		c.notify()
		if fw != "" {
			_ = tundev.RemoveInterfaceFirewallRules(fw)
		}
		if sess != nil {
			sess.CloseTUN()
		}
		return nil
	}
	if sess == nil {
		c.mu.Unlock()
		return fmt.Errorf("请先接入房间再开启虚拟网卡")
	}
	if c.state.Tunnel == "on" || c.state.Tunnel == "starting" {
		c.mu.Unlock()
		return nil
	}
	c.state.Tunnel = "starting"
	c.state.TunError = ""
	c.mu.Unlock()
	c.notify()

	go c.openTunnelAsync(sess, gen)
	return nil
}

func (c *Controller) openTunnelAsync(sess *p2p.Session, gen uint64) {
	// Wait briefly if LocalIP hasn't settled yet.
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		c.mu.Lock()
		stillSame := c.sessionGen == gen && c.sess == sess
		c.mu.Unlock()
		if !stillSame {
			return
		}
		if sess.LocalIP() != "" {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}

	tunStart := time.Now()
	if err := sess.OpenTUN(1280); err != nil {
		c.mu.Lock()
		if c.sessionGen == gen {
			c.state.Tunnel = "off"
			c.state.TunError = err.Error()
			c.appendLogLocked("err", "开启 WireGuard 虚拟网卡失败："+err.Error())
		}
		c.mu.Unlock()
		c.notify()
		return
	}

	tunName := sess.TUNName()
	if d := time.Since(tunStart); d > 300*time.Millisecond {
		c.addLog("info", fmt.Sprintf("虚拟网卡创建耗时 %d ms", d.Milliseconds()))
	}
	subnet := sess.Subnet()
	if subnet == "" {
		if lip := sess.LocalIP(); lip != "" {
			if ip4 := net.ParseIP(lip).To4(); ip4 != nil {
				subnet = fmt.Sprintf("%d.%d.%d.0/24", ip4[0], ip4[1], ip4[2])
			}
		}
	}

	fwOK := false
	fwNote := ""
	if subnet != "" {
		if err := tundev.AddInterfaceFirewallRules(tunName, subnet); err != nil {
			fwNote = "防火墙放行失败（需管理员权限，可能影响入站 ping）"
			c.addLog("warn", fwNote+": "+err.Error())
		} else {
			fwOK = true
			fwNote = fmt.Sprintf("已为 %s (%s) 添加入站/出站放行规则", tunName, subnet)
			c.addLog("info", fwNote)
		}
	}

	c.mu.Lock()
	if c.sessionGen != gen {
		c.mu.Unlock()
		if fwOK {
			_ = tundev.RemoveInterfaceFirewallRules(tunName)
		}
		sess.CloseTUN()
		return
	}
	c.fwTunName = tunName
	c.state.Tunnel = "on"
	c.state.TunName = tunName
	c.state.TunError = ""
	c.state.FirewallOK = fwOK
	c.state.FirewallNote = fwNote
	lip := sess.LocalIP()
	c.appendLogLocked("info", fmt.Sprintf("WireGuard 虚拟网卡已启动：%s (%s)", tunName, lip))
	c.mu.Unlock()
	c.notify()
	c.updateTrayTooltip()
}

func (c *Controller) RefreshNow() {
	c.mu.Lock()
	sess := c.sess
	gen := c.sessionGen
	c.mu.Unlock()
	if sess != nil {
		c.syncSession(sess, gen)
	}
}

func (c *Controller) syncSession(sess *p2p.Session, gen uint64) {
	if sess == nil {
		return
	}
	members := sess.Members()
	localID := sess.LocalID()
	localIP := sess.LocalIP()
	subnet := sess.Subnet()
	natType := sess.NATType()
	tunName := sess.TUNName()

	rows := make([]PeerRow, 0, len(members))
	directCount := 0
	for _, m := range members {
		if m.Connected {
			directCount++
		}
		rows = append(rows, PeerRow{
			PeerID:        m.PeerID,
			VirtualIP:     m.VirtualIP,
			Name:          m.Name,
			NATType:       m.NATType,
			Transport:     m.Transport,
			Endpoint:      m.Endpoint,
			Connected:     m.Connected,
			BytesSent:     m.BytesSent,
			BytesReceived: m.BytesReceived,
		})
	}

	c.mu.Lock()
	if c.sessionGen != gen || c.sess != sess {
		c.mu.Unlock()
		return
	}
	if localID != "" && !strings.HasPrefix(localID, "00000000") {
		c.state.LocalID = localID
	}
	if localIP != "" {
		c.state.LocalIP = localIP
	}
	if subnet != "" {
		c.state.Subnet = subnet
	}
	if natType != "" && natType != "unknown" {
		c.state.NATType = natType
	}
	if tunName != "" {
		c.state.TunName = tunName
		c.state.Tunnel = "on"
	}
	c.state.Peers = rows
	c.state.DirectPeers = directCount
	if c.state.TargetIP == "" {
		for _, r := range rows {
			if r.VirtualIP != "" {
				c.state.TargetIP = r.VirtualIP
				break
			}
		}
	}
	c.mu.Unlock()
	c.notify()
	c.updateTrayTooltip()
}

func (c *Controller) statsLoop() {
	tk := time.NewTicker(1500 * time.Millisecond)
	defer tk.Stop()
	for {
		select {
		case <-c.quitCh:
			return
		case <-tk.C:
			c.mu.Lock()
			sess := c.sess
			gen := c.sessionGen
			c.mu.Unlock()
			if sess != nil {
				c.syncSession(sess, gen)
			}
		}
	}
}

func (c *Controller) SendChat(target, text string) error {
	text = strings.TrimSpace(text)
	if text == "" {
		return fmt.Errorf("消息内容不能为空")
	}
	c.mu.Lock()
	sess := c.sess
	c.mu.Unlock()
	if sess == nil {
		return fmt.Errorf("请先接入房间")
	}
	var err error
	label := "广播"
	if target == "" || target == "broadcast" {
		err = sess.Broadcast([]byte(text))
	} else {
		label = target
		err = sess.Send(target, []byte(text))
	}
	if err != nil {
		return err
	}
	c.mu.Lock()
	c.msgSeq++
	c.state.Messages = append(c.state.Messages, ChatMessage{
		ID:       c.msgSeq,
		TS:       time.Now().Format("15:04:05"),
		Peer:     label,
		Text:     text,
		Outbound: true,
	})
	if len(c.state.Messages) > 200 {
		c.state.Messages = append([]ChatMessage(nil), c.state.Messages[len(c.state.Messages)-200:]...)
	}
	c.mu.Unlock()
	c.notify()
	return nil
}

func (c *Controller) RunPingAsync(target string) {
	c.mu.Lock()
	if c.state.PingBusy {
		c.mu.Unlock()
		return
	}
	if target == "" {
		target = c.state.TargetIP
	} else {
		c.state.TargetIP = target
	}
	c.state.PingBusy = true
	c.mu.Unlock()
	c.notify()

	go func() {
		res := RunPing(context.Background(), target, 4)
		c.mu.Lock()
		c.state.PingBusy = false
		c.state.PingResult = &res
		kind := "info"
		if !res.Reachable {
			kind = "warn"
		}
		c.appendLogLocked(kind, fmt.Sprintf("Ping %s: %s", target, res.Detail))
		c.mu.Unlock()
		c.notify()
	}()
}

func (c *Controller) RunTCPEchoAsync(target string, payload string) {
	c.mu.Lock()
	if c.state.EchoBusy {
		c.mu.Unlock()
		return
	}
	if target == "" {
		target = c.state.TargetIP
	} else {
		c.state.TargetIP = target
	}
	c.state.EchoBusy = true
	c.mu.Unlock()
	c.notify()

	go func() {
		res := RunTCPEcho(target, 7000, payload, 4*time.Second)
		c.mu.Lock()
		c.state.EchoBusy = false
		c.state.EchoResult = &res
		if res.OK {
			c.appendLogLocked("info", fmt.Sprintf("TCP 回声 %s:7000 成功 (%d ms): %s", target, res.RTTMs, res.Reply))
		} else {
			c.appendLogLocked("warn", fmt.Sprintf("TCP 回声 %s:7000 失败: %s", target, res.Error))
		}
		c.mu.Unlock()
		c.notify()
	}()
}

func (c *Controller) RunNATCheckAsync() {
	c.mu.Lock()
	if c.state.NatBusy {
		c.mu.Unlock()
		return
	}
	srv := c.state.Config.ServerAddr
	stuns := c.state.Config.STUNList
	c.state.NatBusy = true
	c.mu.Unlock()
	c.notify()

	go func() {
		res := RunNATCheck(srv, stuns)
		c.mu.Lock()
		c.state.NatBusy = false
		c.state.NatResult = &res
		if res.OK {
			c.appendLogLocked("info", fmt.Sprintf("NAT 诊断完成：%s · 公网 %s", res.NATType, res.PublicAddr))
		} else {
			c.appendLogLocked("err", "NAT 诊断失败："+res.Error)
		}
		c.mu.Unlock()
		c.notify()
	}()
}

// scheduleAutoReconnect retries the session after a drop. It is armed by
// Connect and disarmed by Disconnect, so an unattended service (or a
// login-started GUI) comes back by itself while an explicit leave stays left.
// The delay ramps up: right after boot the network stack is often not ready
// yet, and quick retries reach the first usable window seconds sooner than a
// flat five-second wait.
func (c *Controller) scheduleAutoReconnect() {
	c.scheduleReconnect(false)
}

// scheduleReconnect retries the session after a drop. force is used when the
// data plane is alive but room membership went stale (signaling lost): the
// phase still reads "connected", so the state check must be bypassed.
func (c *Controller) scheduleReconnect(force bool) {
	if !c.autoReconnect.Load() {
		return
	}
	if !c.reconnectPending.CompareAndSwap(false, true) {
		return
	}
	attempt := c.reconnectAttempt.Add(1)
	delays := []time.Duration{time.Second, time.Second, 2 * time.Second, 3 * time.Second}
	delay := delays[len(delays)-1]
	if int(attempt) <= len(delays) {
		delay = delays[attempt-1]
	}
	if force && delay > 2*time.Second {
		delay = 2 * time.Second
	}
	go func() {
		defer c.reconnectPending.Store(false)
		time.Sleep(delay)
		if !c.autoReconnect.Load() {
			return
		}
		st := c.Snapshot()
		if !st.Config.IsValid() {
			return
		}
		rebuild := false
		switch st.Phase {
		case "failed", "closed", "idle":
			rebuild = true
		}
		if force {
			rebuild = true
		}
		if !rebuild {
			return
		}
		c.mu.Lock()
		c.appendLogLocked("info", "断线自动重连…")
		c.mu.Unlock()
		c.notify()
		_ = c.Connect()
	}()
}

func (c *Controller) Shutdown() {
	c.Disconnect()
	c.echoSrv.Close()
	c.mu.Lock()
	t := c.tray
	c.tray = nil
	c.mu.Unlock()
	if t != nil {
		t.Close()
	}
	c.quitOnce.Do(func() { close(c.quitCh) })
}

type sessionListener struct {
	ctrl *Controller
	gen  uint64
}

func (l *sessionListener) OnEvent(event int, peerID string, data []byte) {
	c := l.ctrl
	msg := string(data)

	c.mu.Lock()
	if c.sessionGen != l.gen {
		c.mu.Unlock()
		return
	}
	sess := c.sess
	autoTun := c.state.Config.AutoTunnel

	switch event {
	case p2p.EventStateChanged:
		c.state.Phase = msg
		if msg == p2p.StateConnected {
			c.state.Busy = false
			c.state.Error = ""
			c.reconnectAttempt.Store(0)
			c.appendLogLocked("info", "已连接信令与打洞引擎")
		} else if msg == p2p.StateFailed || msg == p2p.StateClosed {
			c.state.Busy = false
			c.appendLogLocked("warn", "会话状态变更："+msg)
		}
	case p2p.EventPeerJoined:
		c.appendLogLocked("info", fmt.Sprintf("节点加入：%s (%s)", peerID, msg))
	case p2p.EventPeerLeft:
		c.appendLogLocked("info", fmt.Sprintf("节点离开：%s", peerID))
	case p2p.EventPeerConnected:
		c.appendLogLocked("info", fmt.Sprintf("节点直连成功：%s [%s]", peerID, msg))
	case p2p.EventPathChanged:
		c.appendLogLocked("info", fmt.Sprintf("链路路径切换：%s -> %s", peerID, msg))
	case p2p.EventData:
		c.msgSeq++
		c.state.Messages = append(c.state.Messages, ChatMessage{
			ID:       c.msgSeq,
			TS:       time.Now().Format("15:04:05"),
			Peer:     peerID,
			Text:     msg,
			Outbound: false,
		})
		if len(c.state.Messages) > 200 {
			c.state.Messages = append([]ChatMessage(nil), c.state.Messages[len(c.state.Messages)-200:]...)
		}
	case p2p.EventError:
		c.state.Error = msg
		c.appendLogLocked("err", msg)
	case p2p.EventSignalingLost:
		// Data plane is still up, so the phase stays connected -- but the room
		// view is frozen and the server will reap us. Rebuild the session.
		c.appendLogLocked("warn", "信令连接已断开（直连链路保持），准备重建会话")
		c.scheduleReconnect(true)
	case p2p.EventDebug:
		c.appendLogLocked("punch", msg)
	}
	c.mu.Unlock()

	c.notify()
	// Never call back into sess synchronously from OnEvent!
	if event == p2p.EventStateChanged && (msg == p2p.StateFailed || msg == p2p.StateClosed) {
		c.scheduleAutoReconnect()
	}
	if sess != nil {
		go func() {
			c.syncSession(sess, l.gen)
			if event == p2p.EventStateChanged && msg == p2p.StateConnected && autoTun {
				_ = c.SetTunnel(true)
			}
		}()
	}
}
