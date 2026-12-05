package com.example.p2pdemo

import android.content.Context
import android.net.VpnService
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.Job
import kotlinx.coroutines.SupervisorJob
import kotlinx.coroutines.channels.Channel
import kotlinx.coroutines.delay
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.StateFlow
import kotlinx.coroutines.flow.asStateFlow
import kotlinx.coroutines.flow.update
import kotlinx.coroutines.launch
import kotlinx.coroutines.sync.Mutex
import kotlinx.coroutines.sync.withLock
import kotlinx.coroutines.withContext
import p2p.Listener
import p2p.P2p
import p2p.Session
import p2p.SocketProtector
import java.util.UUID

/**
 * 全应用唯一的组网会话控制器（接入即自动开启 WireGuard 虚拟网卡，不设纯会话模式）。
 *
 * - 会话级灭屏保活由 [MeshSessionService] 承担，严格跟随会话生命周期持有 WakeLock。
 * - 虚拟网卡能力由 [MeshVpnService] 通过 [VpnBridge] 借出；[doSetTunnel] 在已获
 *   VPN 授权时会自动拉起该服务，不需要用户单独点“开网卡”。
 * - [NetworkMonitor] 监听物理网络切换（Wi-Fi <-> 移动数据），刷新底层网络并在启用时防抖重连。
 */
class MeshController(context: Context) {

    private val appContext = context.applicationContext
    private val scope = CoroutineScope(SupervisorJob() + Dispatchers.Default)
    private val lifecycle = Mutex()
    private val testing = Mutex()
    private val events = Channel<SdkEvent>(Channel.UNLIMITED)

    private val _state = MutableStateFlow(
        MeshUiState(
            config = Prefs.load(appContext),
            profiles = Prefs.loadProfiles(appContext),
            targetIp = Prefs.loadTarget(appContext),
        )
    )
    val state: StateFlow<MeshUiState> = _state.asStateFlow()

    private val _logs = MutableStateFlow<List<LogLine>>(emptyList())
    val logs: StateFlow<List<LogLine>> = _logs.asStateFlow()

    private val _messages = MutableStateFlow<List<PeerMessage>>(emptyList())
    val messages: StateFlow<List<PeerMessage>> = _messages.asStateFlow()

    @Volatile
    private var session: Session? = null

    @Volatile
    private var activeConfig: ConnConfig? = null

    /**
     * 本机在房间里的持久身份。重连、切网、甚至进程重启都带着它，服务器就会把这台
     * 设备原来的成员槽（连同虚拟 IP）顶替过来，而不是在旧连接半开时多留一个幻影
     * 成员——那正是两台设备看到不同成员列表的根因。
     */
    private val deviceId: String by lazy { Prefs.deviceId(appContext) }

    /** 房间里其他成员看到的名称（设置页可改，留空用手机型号）；下次接入生效。 */
    private fun currentDeviceName(): String = Prefs.deviceName(appContext)

    private var echoServer: TcpEchoServer? = null
    private var networkReconnectJob: Job? = null

    private val networkMonitor = NetworkMonitor(appContext) { prev, next ->
        onPhysicalNetworkChanged(prev, next)
    }

    private val protector = SocketProtector { fd -> VpnBridge.protect(fd) }

    private val listener = Listener { event, peerID, data ->
        events.trySend(SdkEvent(event, peerID, String(data, Charsets.UTF_8)))
    }

    init {
        networkMonitor.start()
        updateState { copy(networkLabel = networkMonitor.currentLabel()) }
        scope.launch {
            for (e in events) reduce(e)
        }
        scope.launch {
            while (true) {
                delay(REFRESH_MS)
                if (session != null) snapshot()
            }
        }
        log(LogKind.Info, "就绪：填写参数或导入 p2p:// 链接后接入房间")
    }

    // ---------- 对外动作 ----------

    /** 接入组网：连上房间后自动拉起 VPN 服务并挂载 WireGuard 虚拟网卡。 */
    fun startAll() {
        scope.launch {
            val cfg = currentConfig()
            val connected = lifecycle.withLock { doConnect(cfg) }
            if (connected) {
                lifecycle.withLock { doSetTunnel(true) }
            }
        }
    }

    /** 重建会话（切网或手动刷新打洞通道时使用），连接成功后自动恢复虚拟网卡。 */
    fun reconnect() {
        scope.launch {
            lifecycle.withLock {
                val cfg = currentConfig()
                if (!cfg.isValid) {
                    setError("服务器地址和房间名都不能为空")
                    return@withLock
                }
                log(LogKind.Info, "正在重建会话与打洞通道…")
                if (_state.value.tunnel != TunnelPhase.Off) {
                    doSetTunnel(false, "重建会话前暂收虚拟网卡")
                }
                doDisconnect(stopSessionSvc = false)
                val ok = doConnect(cfg)
                if (ok) {
                    doSetTunnel(true)
                }
            }
        }
    }

    fun disconnect() {
        networkReconnectJob?.cancel()
        networkReconnectJob = null
        scope.launch {
            lifecycle.withLock {
                doSetTunnel(false, "离开房间前已收掉虚拟网卡")
                doDisconnect(stopSessionSvc = true)
            }
            // 服务只为虚拟网卡存在，房间一走它就没有存在意义了。
            stopVpnService()
        }
    }

    /** 系统撤销 VPN 权限或服务被外部停止时调，归零隧道状态；下次直连事件会按授权自动补开。 */
    fun onVpnRevoked() {
        scope.launch {
            lifecycle.withLock {
                if (_state.value.tunnel != TunnelPhase.Off) {
                    session?.closeTUN()
                    updateState { copy(tunnel = TunnelPhase.Off, tunName = "") }
                    MeshSessionService.updateStatus(appContext)
                }
            }
        }
    }

    /**
     * 无 VPN 串流模式：不挂系统虚拟网卡，WireGuard 数据面跑在用户态栈里，
     * 本机监听 Moonlight 的端口并转发到目标节点的虚拟 IP。
     */
    fun startStreamProxy(targetIp: String) {
        if (_state.value.tunnel != TunnelPhase.Off) {
            setError("串流代理与系统虚拟网卡互斥，请先关闭虚拟网卡")
            return
        }
        if (_state.value.streamProxyOn) {
            setError("串流代理已在运行，先停止再切换目标")
            return
        }
        scope.launch {
            lifecycle.withLock {
                if (session == null) {
                    val cfg = currentConfig()
                    if (!doConnect(cfg)) return@withLock
                    snapshot()
                }
                var target = targetIp.trim()
                if (target == _state.value.localIp) {
                    // A stale saved target that happens to be our own address now.
                    target = ""
                }
                if (target.isEmpty()) {
                    // No explicit target: wait briefly for the room snapshot and
                    // take the first other member -- the streaming host.
                    var waited = 0
                    while (target.isEmpty() && waited < 10_000) {
                        snapshot()
                        val me = _state.value.localIp
                        target = _state.value.peers
                            .firstOrNull { it.virtualIp.isNotEmpty() && it.virtualIp != me }
                            ?.virtualIp.orEmpty()
                        if (target.isEmpty()) {
                            delay(500)
                            waited += 500
                        }
                    }
                }
                if (target.isEmpty()) {
                    setError("房间内还没有其他节点，无法选择串流目标")
                    return@withLock
                }
                val s = session ?: return@withLock
                try {
                    s.attachNetstack(VpnBridge.MTU.toLong())
                    val addrs = s.startStreamProxy(target)
                    updateState {
                        copy(
                            streamProxyOn = true,
                            streamProxyTarget = target,
                            streamProxyAddrs = addrs,
                        )
                    }
                    log(LogKind.Info, "串流代理已就绪：$addrs → $target（Moonlight 主机填 127.0.0.1）")
                } catch (e: Exception) {
                    setError("串流代理启动失败：${e.message}")
                }
            }
        }
    }

    fun stopStreamProxy() {
        scope.launch {
            lifecycle.withLock {
                runCatching { session?.stopStreamProxy() }
                updateState { copy(streamProxyOn = false, streamProxyTarget = "", streamProxyAddrs = "") }
                log(LogKind.Info, "串流代理已停止")
            }
        }
    }

    fun setWakeLockHeld(held: Boolean) {
        updateState { copy(wakeLockHeld = held) }
    }

    fun saveConfig(cfg: ConnConfig) {
        Prefs.save(appContext, cfg)
        updateState { copy(config = cfg) }
        val old = activeConfig
        if (old != null && old != cfg) {
            log(LogKind.Info, "连接参数已保存，下次接入或重连时生效")
        }
    }

    fun importP2pUrl(rawUrl: String): Result<ConnConfig> {
        val parsed = P2pUrl.parse(rawUrl, _state.value.config)
        parsed.onSuccess { cfg ->
            saveConfig(cfg)
            log(LogKind.Info, "已从 p2p:// 链接导入房间 ${cfg.room}（${cfg.serverAddr}）")
        }
        return parsed
    }

    fun saveProfile(name: String, cfg: ConnConfig) {
        val trimmed = name.trim().ifEmpty { "${cfg.room}@${cfg.serverAddr}" }
        val next = (_state.value.profiles.filterNot { it.name == trimmed } +
            ConnProfile(id = UUID.randomUUID().toString(), name = trimmed, config = cfg))
        Prefs.saveProfiles(appContext, next)
        updateState { copy(profiles = next) }
        log(LogKind.Info, "已保存配置方案「$trimmed」")
    }

    fun applyProfile(profile: ConnProfile) {
        saveConfig(profile.config)
        log(LogKind.Info, "已切换到配置「${profile.name}」")
    }

    fun deleteProfile(id: String) {
        val next = _state.value.profiles.filterNot { it.id == id }
        Prefs.saveProfiles(appContext, next)
        updateState { copy(profiles = next) }
    }

    fun selectTarget(ip: String) {
        Prefs.saveTarget(appContext, ip)
        updateState { copy(targetIp = ip, test = TestRun()) }
    }

    fun sendMessage(targetIpOrBlank: String, text: String) {
        val payload = text.trim()
        if (payload.isEmpty()) return
        scope.launch {
            val s = session ?: run {
                setError("还没有接入房间，无法发送消息")
                return@launch
            }
            val res = withContext(Dispatchers.IO) {
                runCatching {
                    val bytes = payload.toByteArray(Charsets.UTF_8)
                    if (targetIpOrBlank.isBlank()) {
                        s.broadcast(bytes)
                        "全房间广播"
                    } else {
                        s.sendToIP(targetIpOrBlank, bytes)
                        targetIpOrBlank
                    }
                }
            }
            res.onSuccess { dest ->
                appendMessage(PeerMessage(System.currentTimeMillis(), dest, payload, outgoing = true))
                log(LogKind.Info, "已发送消息到 $dest：${payload.take(40)}")
            }.onFailure { e ->
                setError("发送消息失败：${e.message}")
            }
        }
    }

    fun clearMessages() {
        _messages.value = emptyList()
    }

    fun runPing() {
        scope.launch {
            val host = _state.value.targetIp
            if (host.isEmpty()) {
                log(LogKind.Error, "还没有测试目标，先在节点列表里点选一个")
                return@launch
            }
            testing.withLock {
                updateState { copy(test = TestRun(TestKind.Ping, host, running = true)) }
                val r = withContext(Dispatchers.IO) { NetTools.ping(host) }
                updateState { copy(test = TestRun(TestKind.Ping, host, ok = r.reachable, summary = r.detail)) }
                log(if (r.reachable) LogKind.Info else LogKind.Error, "ping $host：${r.detail}")
            }
        }
    }

    fun runEcho() {
        scope.launch {
            val host = _state.value.targetIp
            if (host.isEmpty()) {
                log(LogKind.Error, "还没有测试目标，先在节点列表里点选一个")
                return@launch
            }
            testing.withLock {
                updateState { copy(test = TestRun(TestKind.Echo, host, running = true)) }
                val r = withContext(Dispatchers.IO) {
                    NetTools.tcpEcho(host, ECHO_PORT, PING_PAYLOAD)
                }
                val summary = if (r.ok) {
                    "往返 ${r.rttMs} ms，回包“${r.reply.trim()}”"
                } else {
                    r.error.ifEmpty { "无回包" }
                }
                updateState { copy(test = TestRun(TestKind.Echo, host, ok = r.ok, summary = summary)) }
                log(if (r.ok) LogKind.Info else LogKind.Error, "tcp $host:$ECHO_PORT：$summary")
            }
        }
    }

    fun clearLogs() {
        _logs.value = emptyList()
    }

    /** 手动“刷新”：立刻重读一次会话快照，不等 2 秒心跳。 */
    fun refreshNow() {
        scope.launch { snapshot() }
    }

    /** 服务、系统回调等外部来源的日志入口，取代以前的广播总线。 */
    fun appendExternalLog(text: String) {
        log(LogKind.Tunnel, text)
    }

    // ---------- 物理网络切换 ----------

    private fun onPhysicalNetworkChanged(prev: String, next: String) {
        updateState { copy(networkLabel = next) }
        log(LogKind.Info, "物理网络变化：$prev -> $next")
        if (_state.value.tunnel == TunnelPhase.On) {
            VpnBridge.refreshUnderlyingNetworks()
        }
        val st = _state.value
        val cfg = activeConfig ?: st.config
        if (!st.hasSession || !cfg.autoReconnectOnNetworkChange || next == "离线") {
            return
        }
        networkReconnectJob?.cancel()
        networkReconnectJob = scope.launch {
            // Release the room slot now, while the old interface may still carry a
            // packet. Waiting for the settle window first means the TCP close
            // happens after the path is gone: no FIN reaches the server, so this
            // device stays a member (holding its virtual address) until the idle
            // reap -- that residue is the phantom node clients disagree about.
            lifecycle.withLock {
                if (session != null) doDisconnect(stopSessionSvc = false)
            }
            // Wi-Fi <-> 移动数据切换常伴随短暂并发期，等 2 秒稳定后再重建套接字。
            delay(NETWORK_SETTLE_MS)
            if (networkMonitor.currentLabel() != "离线") {
                log(LogKind.Info, "网络已切换至 $next，自动重建会话保持直连…")
                reconnect()
            }
        }
    }

    // ---------- 会话 ----------

    private suspend fun doConnect(cfg: ConnConfig): Boolean {
        if (!cfg.isValid) {
            setError("服务器地址和房间名都不能为空")
            return false
        }
        val existing = session
        if (existing != null && activeConfig != cfg) {
            log(LogKind.Info, "参数已变更，重建会话")
            doSetTunnel(false)
            doDisconnect(stopSessionSvc = false)
        }
        val s = session ?: createSession(cfg) ?: return false
        if (_state.value.phase == SessionPhase.Connected && _state.value.localIp.isNotEmpty()) {
            MeshSessionService.start(appContext)
            return true
        }
        updateState { copy(busy = true, error = "", phase = SessionPhase.Connecting) }
        MeshSessionService.start(appContext)
        return try {
            s.connect(cfg.room)
            val vip = awaitVip(s)
            if (vip == null) {
                updateState { copy(phase = SessionPhase.Failed) }
                if (_state.value.error.isEmpty()) {
                    setError("连接超时：信令无响应或房间不可达")
                }
                log(LogKind.Error, "连接失败，已断开")
                doDisconnect(stopSessionSvc = true)
                false
            } else {
                val nat = s.natType().orEmpty()
                val subnet = s.subnet().orEmpty().ifEmpty { DEFAULT_SUBNET }
                updateState {
                    copy(
                        phase = SessionPhase.Connected,
                        localIp = vip,
                        subnet = subnet,
                        natType = nat,
                    )
                }
                log(LogKind.Info, "已接入房间 ${cfg.room}：本机 $vip，NAT $nat")
                startEcho()
                snapshot()
                MeshSessionService.updateStatus(appContext)
                true
            }
        } catch (e: Exception) {
            updateState { copy(phase = SessionPhase.Failed, error = e.message ?: "连接异常") }
            log(LogKind.Error, "连接异常：${e.message}")
            doDisconnect(stopSessionSvc = true)
            false
        } finally {
            updateState { copy(busy = false) }
        }
    }

    private fun createSession(cfg: ConnConfig): Session? {
        // One live session per process, enforced here instead of at each caller. A
        // leaked session keeps heartbeating, so the server never reaps it and the
        // room ends up holding two members -- and two virtual addresses -- for one
        // device, which is what made two clients disagree about who was present.
        session?.let { stale ->
            log(LogKind.Info, "检测到未释放的旧会话，先断开")
            session = null
            activeConfig = null
            runCatching { stale.disconnect() }
        }
        return try {
            val s = Session(cfg.toP2p(deviceId, currentDeviceName()), listener)
            s.setSocketProtector(protector)
            session = s
            activeConfig = cfg
            s
        } catch (e: Exception) {
            updateState { copy(phase = SessionPhase.Failed, error = e.message ?: "会话创建失败") }
            log(LogKind.Error, "会话创建失败：${e.message}")
            null
        }
    }

    private suspend fun awaitVip(s: Session): String? {
        var waited = 0L
        while (waited < VIP_TIMEOUT_MS) {
            val ip = s.localIP().orEmpty()
            if (ip.isNotEmpty()) return ip
            if (_state.value.phase == SessionPhase.Failed || _state.value.phase == SessionPhase.Closed) {
                return null
            }
            delay(VIP_POLL_MS)
            waited += VIP_POLL_MS
        }
        return null
    }

    private fun doDisconnect(stopSessionSvc: Boolean = true) {
        val s = session
        session = null
        activeConfig = null
        stopEcho()
        s?.disconnect()
        updateState {
            copy(
                phase = SessionPhase.Closed,
                localId = "",
                localIp = "",
                subnet = "",
                peers = emptyList(),
                tunnel = TunnelPhase.Off,
                tunName = "",
                streamProxyOn = false,
                streamProxyTarget = "",
                streamProxyAddrs = "",
            )
        }
        if (stopSessionSvc) {
            MeshSessionService.stop(appContext)
        }
        log(LogKind.Info, "已离开房间")
    }

    // ---------- 隧道 ----------

    private suspend fun doSetTunnel(on: Boolean, offReason: String = "虚拟网卡已关闭，房间会话与保活继续"): Boolean {
        val st = _state.value
        if (on) {
            if (st.tunnel == TunnelPhase.On) return true
            val s = session ?: run {
                setError("还没有会话，先接入房间")
                return false
            }
            val vip = st.localIp.ifEmpty { s.localIP().orEmpty() }
            if (vip.isEmpty()) {
                setError("房间尚未分配虚拟 IP，稍后重试")
                return false
            }
            updateState { copy(tunnel = TunnelPhase.Starting, error = "") }
            if (!VpnBridge.available) {
                // 已获授权（例如上次用户点“接入组网”时允许过 VPN）就直接把服务拉起来，
                // 不需要再让用户点一次开关——这是“打洞成功即自动开网卡”的另一半。
                val consentNeeded = runCatching { VpnService.prepare(appContext) != null }.getOrDefault(true)
                if (consentNeeded) {
                    updateState { copy(tunnel = TunnelPhase.Off) }
                    setError("尚未获得 VPN 授权，请点「接入组网」允许创建 VPN")
                    return false
                }
                MeshVpnService.start(appContext)
                if (!awaitBridge()) {
                    updateState { copy(tunnel = TunnelPhase.Off) }
                    setError("VPN 服务启动超时，请检查后台服务限制")
                    return false
                }
            }
            val subnet = st.subnet.ifEmpty { s.subnet().orEmpty() }.ifEmpty { DEFAULT_SUBNET }
            val fd = VpnBridge.openTunFd(vip, subnet)
            if (fd < 0L) {
                updateState { copy(tunnel = TunnelPhase.Off) }
                log(LogKind.Error, "虚拟网卡建立失败")
                return false
            }
            // 接口一起来，本机全部流量都会被重新路由。mesh 的 UDP socket 必须在这之后
            // 摘出隧道，否则打洞包会绕回自己，链路永远建不起来。
            s.setSocketProtector(protector)
            try {
                // 描述符从这里起归 SDK：成功失败它都会关闭，这里再关会误伤复用的编号。
                s.attachTUN(fd, VpnBridge.MTU.toLong())
            } catch (e: Exception) {
                updateState { copy(tunnel = TunnelPhase.Off) }
                log(LogKind.Error, "挂载隧道失败：${e.message}")
                return false
            }
            val name = s.tunName().orEmpty().ifEmpty { "p2p-tun" }
            updateState { copy(tunnel = TunnelPhase.On, tunName = name) }
            log(LogKind.Tunnel, "虚拟网卡已接入 $vip/$subnet（MTU ${VpnBridge.MTU}）")
            snapshot()
            MeshSessionService.updateStatus(appContext)
            return true
        }
        if (st.tunnel == TunnelPhase.Off) return true
        session?.closeTUN()
        updateState { copy(tunnel = TunnelPhase.Off, tunName = "") }
        log(LogKind.Tunnel, offReason)
        MeshSessionService.updateStatus(appContext)
        return true
    }

    /** 服务启动与这里并发：等 capability 注册好，最多 5 秒。 */
    private suspend fun awaitBridge(): Boolean {
        var waited = 0L
        while (!VpnBridge.available && waited < BRIDGE_TIMEOUT_MS) {
            delay(BRIDGE_POLL_MS)
            waited += BRIDGE_POLL_MS
        }
        return VpnBridge.available
    }

    private fun stopVpnService() {
        MeshVpnService.stop(appContext)
    }

    // ---------- 快照与事件 ----------

    private fun snapshot() {
        val s = session ?: return
        val rows = ArrayList<PeerRow>(8)
        val count = runCatching { s.memberCount() }.getOrDefault(0L)
        var index = 0L
        while (index < count) {
            val m = runCatching { s.memberAt(index) }.getOrNull()
            if (m != null) {
                rows.add(
                    PeerRow(
                        virtualIp = m.getVirtualIP().orEmpty(),
                        peerId = m.getPeerID().orEmpty(),
                        name = m.getName().orEmpty(),
                        transport = m.getTransport().orEmpty(),
                        endpoint = m.getEndpoint().orEmpty(),
                        natType = m.getNATType().orEmpty(),
                        connected = m.getConnected(),
                    )
                )
            }
            index++
        }
        // 一次性读完再写状态：update 的 lambda 可能重试，重试时不该再回调 Go。
        val vip = s.localIP().orEmpty()
        val subnet = s.subnet().orEmpty()
        val nat = s.natType().orEmpty()
        val name = s.tunName().orEmpty()
        val id = s.localID().orEmpty()
        _state.update { prev ->
            prev.copy(
                peers = rows
                    .distinctBy { it.virtualIp + it.peerId }
                    .sortedWith(compareBy({ !it.connected }, { it.virtualIp })),
                localId = id.ifEmpty { prev.localId },
                localIp = vip.ifEmpty { prev.localIp },
                natType = nat.ifEmpty { prev.natType },
                subnet = subnet.ifEmpty { prev.subnet },
                tunName = name.ifEmpty { prev.tunName },
            )
        }
    }

    private fun reduce(e: SdkEvent) {
        when (e.event) {
            P2p.EventStateChanged -> {
                val phase = sessionPhaseOf(e.data)
                when (phase) {
                    SessionPhase.Connected -> {
                        val s = session
                        val vip = s?.localIP().orEmpty()
                        val subnet = s?.subnet().orEmpty()
                        _state.update { prev ->
                            prev.copy(
                                phase = phase,
                                error = "",
                                localIp = vip.ifEmpty { prev.localIp },
                                subnet = subnet.ifEmpty { prev.subnet },
                            )
                        }
                        snapshot()
                        MeshSessionService.updateStatus(appContext)
                    }
                    SessionPhase.Closed, SessionPhase.Failed -> {
                        if (phase == SessionPhase.Failed) {
                            log(LogKind.Error, "会话中断：${e.data}")
                        }
                        _state.update { prev ->
                            prev.copy(
                                phase = phase,
                                tunnel = TunnelPhase.Off,
                                tunName = "",
                                peers = emptyList(),
                                streamProxyOn = false,
                                streamProxyTarget = "",
                                streamProxyAddrs = "",
                            )
                        }
                        MeshSessionService.stop(appContext)
                    }
                    else -> {
                        _state.update { prev -> prev.copy(phase = phase) }
                    }
                }
            }

            P2p.EventPeerJoined -> {
                log(LogKind.Info, "节点加入 ${e.peerID}（${shortId(e.data)}）")
                snapshot()
            }

            P2p.EventPeerLeft -> {
                log(LogKind.Info, "节点离开 ${e.peerID}")
                snapshot()
                MeshSessionService.updateStatus(appContext)
            }

            P2p.EventPeerConnected -> {
                log(LogKind.Info, "节点 ${e.peerID} 已连通：${linkOf(e.data)}")
                snapshot()
                MeshSessionService.updateStatus(appContext)
                // 打洞成功后隧道必须就绪：若因 VPN 被撤销等原因还没挂上，这里按授权自动补开。
                // 串流代理模式用的是用户态网卡，绝不能在这里再挂系统 TUN。
                if (_state.value.tunnel == TunnelPhase.Off &&
                    !_state.value.streamProxyOn &&
                    runCatching { VpnService.prepare(appContext) == null }.getOrDefault(false)
                ) {
                    scope.launch { lifecycle.withLock { doSetTunnel(true) } }
                }
            }

            P2p.EventPathChanged -> {
                log(LogKind.Tunnel, "节点 ${e.peerID} 切换路径：${linkOf(e.data)}")
                snapshot()
            }

            P2p.EventData -> {
                val src = e.peerID.ifEmpty { "未知节点" }
                appendMessage(PeerMessage(System.currentTimeMillis(), src, e.data, outgoing = false))
                log(LogKind.Info, "收到 [$src] 消息：${e.data.take(60)}")
            }

            P2p.EventError -> {
                updateState { copy(error = e.data) }
                log(LogKind.Error, e.data)
            }

            P2p.EventSignalingLost -> {
                // 信令断了但打洞链路还活着：成员视图已经过期、服务器很快会踢人。
                // 无人值守的手机也应当自愈——重建会话（对端会重新打洞）。
                log(LogKind.Error, "信令连接已断开（直连链路保持），重建会话")
                reconnect()
            }

            P2p.EventDebug -> log(LogKind.Punch, e.data)

            else -> Unit
        }
    }

    private fun appendMessage(msg: PeerMessage) {
        _messages.update { list -> (list + msg).takeLast(MAX_MESSAGES) }
    }

    private val logFile by lazy {
        java.io.File(appContext.getExternalFilesDir(null) ?: appContext.filesDir, "p2p-mesh.log")
    }
    private val logFileLock = Any()

    private fun log(kind: LogKind, text: String) {
        _logs.update { lines ->
            (lines + LogLine(System.currentTimeMillis(), kind, text)).takeLast(MAX_LOGS)
        }
        // 调试通道 1：logcat —— adb logcat -s P2PMesh（release 包也保留）。
        android.util.Log.i("P2PMesh", "[${kind.name}] $text")
        // 调试通道 2：文件 —— adb pull /sdcard/Android/data/com.example.p2pdemo/files/p2p-mesh.log
        try {
            synchronized(logFileLock) {
                if (logFile.length() > 2L * 1024 * 1024) logFile.writeText("")
                logFile.appendText("${System.currentTimeMillis()} [${kind.name}] $text\n")
            }
        } catch (_: Exception) {
        }
    }

    private fun setError(message: String) {
        updateState { copy(error = message) }
        log(LogKind.Error, message)
    }

    private inline fun updateState(block: MeshUiState.() -> MeshUiState) {
        _state.update { it.run(block) }
    }

    private fun currentConfig(): ConnConfig {
        val cfg = Prefs.load(appContext)
        updateState { copy(config = cfg) }
        return cfg
    }

    private fun startEcho() {
        if (echoServer?.isRunning == true) return
        val server = TcpEchoServer(ECHO_PORT) { message -> log(LogKind.Info, message) }
        if (server.start()) {
            echoServer = server
            log(LogKind.Info, "本机 TCP $ECHO_PORT 已监听，其他节点可通过虚拟 IP 连接")
        } else {
            log(LogKind.Error, "TCP $ECHO_PORT 监听失败（端口被占用？）")
        }
    }

    private fun stopEcho() {
        echoServer?.stop()
        echoServer = null
    }

    private fun shortId(id: String): String = if (id.length <= 8) id else id.substring(0, 8)

    private fun linkOf(transport: String): String = when (transport) {
        P2p.TransportPunched -> "直连"
        else -> transport.ifEmpty { "未知" }
    }

    /** SDK 回调载荷先转成可发送的小结构，避免在 Go 线程里做解析。 */
    private data class SdkEvent(
        val event: Long = 0,
        val peerID: String = "",
        val data: String = "",
    )

    companion object {
        private const val REFRESH_MS = 2_000L
        private const val VIP_TIMEOUT_MS = 30_000L
        private const val VIP_POLL_MS = 150L
        private const val BRIDGE_TIMEOUT_MS = 5_000L
        private const val BRIDGE_POLL_MS = 100L
        private const val NETWORK_SETTLE_MS = 2_000L
        private const val MAX_LOGS = 400
        private const val MAX_MESSAGES = 200
        private const val DEFAULT_SUBNET = "10.9.0.0/24"
        const val ECHO_PORT = 7000
        private const val PING_PAYLOAD = "p2p-selftest"
    }
}
