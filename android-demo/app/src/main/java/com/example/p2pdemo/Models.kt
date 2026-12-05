package com.example.p2pdemo

import p2p.Config
import p2p.P2p

/**
 * 入房所需的全部参数。设置面板、控制器和 VPN 服务共用同一份定义，
 * 避免以前“UI 一套、服务再拼一套”的重复。
 */
data class ConnConfig(
    val serverAddr: String = "",
    val room: String = "",
    val token: String = "",
    val authUser: String = "",
    val authSecret: String = "",
    val stunList: String = "",
    val tls: Boolean = false,
    val tlsServerName: String = "",
    val tlsInsecureSkipVerify: Boolean = false,
    val escalateAfterMs: Int = 2000,
    val autoReconnectOnNetworkChange: Boolean = true,
    val debug: Boolean = true,
    val plaintext: Boolean = false,
    /** 房间里其他成员看到的名称；留空则使用手机型号。 */
    val deviceName: String = "",
    /** 固定虚拟 IP（如 10.9.0.10）；留空按加入顺序自动分配。 */
    val fixedIp: String = "",
) {
    val isValid: Boolean
        get() = serverAddr.isNotBlank() && room.isNotBlank()

    fun toP2p(deviceID: String = "", deviceName: String = ""): Config {
        val cfg = Config()
        cfg.setServerAddr(serverAddr)
        // 本机身份：服务器据此把「同一台设备的重连」当成顶替而不是新增成员，
        // 虚拟 IP 也跟着留在原成员上，不会漂成第三个。
        if (deviceID.isNotEmpty()) cfg.setDeviceID(deviceID)
        // 节点名称：房间里其他成员在节点列表里看到的名字。
        if (deviceName.isNotEmpty()) cfg.setName(deviceName)
        // 固定虚拟 IP：服务器在地址空闲时优先分配它。
        if (fixedIp.isNotEmpty()) cfg.setPreferredIP(fixedIp)
        // One server address carries signalling and the primary STUN endpoint.
        cfg.setSTUNAddr(serverAddr)
        // Observation points the user added by hand; the server may push more (see
        // sdk), and both are merged without duplicates.
        cfg.setSTUNSecondaries(stunList)
        cfg.setToken(token)
        cfg.setAuthUser(authUser)
        cfg.setAuthSecret(authSecret)
        cfg.setTLS(tls)
        cfg.setTLSServerName(tlsServerName)
        cfg.setTLSInsecureSkipVerify(tlsInsecureSkipVerify)
        cfg.setPortPrediction(true)
        cfg.setEnableLAN(true)
        // gomobile binds Config as a zero-valued struct, not Defaults(): every
        // flag the app wants has to be set here explicitly. A gateway mapping is
        // worth asking for on a phone -- it hands the peer an address that works
        // before we have sent a packet -- and the probe is budget-bounded, so a
        // network without an IGD costs 400ms of detection at most.
        cfg.setEnableUPnP(true)
        // Same reason: a zero-valued Config means IPv6 is off unless asked for.
        // On carriers with real IPv6 this is the path that skips the CGNAT entirely.
        cfg.setEnableIPv6(true)
        cfg.setTimeoutSec(15L)
        cfg.setProbeIntervalMs(200L)
        cfg.setPunchTimeoutMs(4000L)
        // Hard-symmetric birthday attack. The phone is the CGNAT (hard) side:
        // a contiguous local block lets it PLANT one mapping per socket at the
        // peer's advertised port, so the cone peer's wide random SPRAY has
        // mappings to collide with. PeerPortOffset keeps n4's cheap block bet
        // for port-preserving NATs. 128 sockets + PunchPPS cap match the
        // live-verified tuning (rotating-pool NAT3<->NAT4 direct, tail 51s->9s);
        // the engine staggers the plant refresh from round 2 so the larger pool
        // does not flood the cellular port quota.
        cfg.setPredictionSockets(128L)
        cfg.setPeerPortOffset(20L)
        cfg.setSymmetricSpray(1024L)
        cfg.setSprayIPMax(64L)
        cfg.setPunchPPS(1500L)
        cfg.setEscalateAfterMs(escalateAfterMs.coerceIn(500, 30_000).toLong())
        cfg.setDebug(debug)
        cfg.setPlaintext(plaintext)
        return cfg
    }
}

/** 已保存的房间预设，方便在本地测试与云端环境间一键切换。 */
data class ConnProfile(
    val id: String,
    val name: String,
    val config: ConnConfig,
)

/** 直连房间的数据面消息记录。 */
data class PeerMessage(
    val at: Long,
    val peerLabel: String,
    val text: String,
    val outgoing: Boolean,
)

/** 会话阶段：UI 只显示这五种，SDK 的字符串状态在控制器里翻译。 */
enum class SessionPhase { Idle, Connecting, Connected, Closed, Failed }

fun sessionPhaseOf(state: String): SessionPhase = when (state) {
    P2p.StateConnecting -> SessionPhase.Connecting
    P2p.StateConnected -> SessionPhase.Connected
    P2p.StateClosed -> SessionPhase.Closed
    P2p.StateFailed -> SessionPhase.Failed
    else -> SessionPhase.Idle
}

/** 虚拟网卡阶段。Starting 让开关在建立期间显示等待而不是假成功。 */
enum class TunnelPhase { Off, Starting, On }

/** 一个节点的展示行，字段直接来自 SDK 的 Member 快照。 */
data class PeerRow(
    val virtualIp: String,
    val peerId: String,
    val name: String,
    val transport: String,
    val endpoint: String,
    val natType: String,
    val connected: Boolean,
) {
    val isDirect: Boolean
        get() = transport == P2p.TransportPunched

    val linkLabel: String
        get() = when {
            !connected -> "未连通"
            isDirect -> "直连"
            else -> transport
        }
}

enum class LogKind { Info, Punch, Error, Tunnel }

data class LogLine(val at: Long, val kind: LogKind, val text: String)

enum class TestKind { Ping, Echo }

/** 连通性自测的一次结果。running 让按钮在等待期间显示进行中而不是假成功。 */
data class TestRun(
    val kind: TestKind = TestKind.Ping,
    val target: String = "",
    val running: Boolean = false,
    val ok: Boolean? = null,
    val summary: String = "",
)

/** UI 的唯一数据源。 */
data class MeshUiState(
    val phase: SessionPhase = SessionPhase.Idle,
    val busy: Boolean = false,
    val localId: String = "",
    val localIp: String = "",
    val subnet: String = "",
    val natType: String = "",
    val networkLabel: String = "检测中",
    val wakeLockHeld: Boolean = false,
    val peers: List<PeerRow> = emptyList(),
    val tunnel: TunnelPhase = TunnelPhase.Off,
    val tunName: String = "",
    val error: String = "",
    val config: ConnConfig = ConnConfig(),
    val profiles: List<ConnProfile> = emptyList(),
    val targetIp: String = "",
    val test: TestRun = TestRun(),
    val streamProxyOn: Boolean = false,
    val streamProxyTarget: String = "",
    val streamProxyAddrs: String = "",
) {
    val hasSession: Boolean
        get() = phase == SessionPhase.Connecting || phase == SessionPhase.Connected

    val directPeers: Int
        get() = peers.count { it.isDirect }
}
