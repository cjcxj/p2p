package com.example.p2pdemo

import android.content.ClipData
import android.content.ClipboardManager
import android.content.Context
import android.widget.Toast
import androidx.compose.foundation.BorderStroke
import androidx.compose.foundation.background
import androidx.compose.foundation.clickable
import androidx.compose.foundation.horizontalScroll
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Box
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.PaddingValues
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.Spacer
import androidx.compose.foundation.layout.fillMaxSize
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.height
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.size
import androidx.compose.foundation.layout.width
import androidx.compose.foundation.layout.widthIn
import androidx.compose.foundation.lazy.LazyColumn
import androidx.compose.foundation.lazy.items
import androidx.compose.foundation.lazy.rememberLazyListState
import androidx.compose.foundation.pager.HorizontalPager
import androidx.compose.foundation.pager.rememberPagerState
import androidx.compose.foundation.rememberScrollState
import androidx.compose.foundation.shape.CircleShape
import androidx.compose.foundation.shape.RoundedCornerShape
import androidx.compose.foundation.verticalScroll
import androidx.compose.material.icons.Icons
import androidx.compose.material.icons.filled.Build
import androidx.compose.material.icons.filled.Home
import androidx.compose.material.icons.filled.List
import androidx.compose.material.icons.filled.Person
import androidx.compose.material.icons.filled.Refresh
import androidx.compose.material.icons.filled.Settings
import androidx.compose.material3.Button
import androidx.compose.material3.ButtonDefaults
import androidx.compose.material3.CircularProgressIndicator
import androidx.compose.material3.ExperimentalMaterial3Api
import androidx.compose.material3.FilterChip
import androidx.compose.material3.FilledTonalButton
import androidx.compose.material3.HorizontalDivider
import androidx.compose.material3.Icon
import androidx.compose.material3.IconButton
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.NavigationBar
import androidx.compose.material3.NavigationBarItem
import androidx.compose.material3.OutlinedButton
import androidx.compose.material3.OutlinedTextField
import androidx.compose.material3.Scaffold
import androidx.compose.material3.Surface
import androidx.compose.material3.Switch
import androidx.compose.material3.Text
import androidx.compose.material3.TextButton
import androidx.compose.material3.TopAppBar
import androidx.compose.material3.TopAppBarDefaults
import androidx.compose.runtime.Composable
import androidx.compose.runtime.LaunchedEffect
import androidx.compose.runtime.collectAsState
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.rememberCoroutineScope
import androidx.compose.runtime.setValue
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.draw.clip
import androidx.compose.ui.graphics.Brush
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.platform.LocalContext
import androidx.compose.ui.text.font.FontFamily
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.text.style.TextOverflow
import androidx.compose.ui.unit.dp
import androidx.compose.ui.unit.sp
import kotlinx.coroutines.launch

/**
 * 主界面：4 个清晰聚焦的视图（总览 / 节点 / 工具 / 日志）。
 */
@OptIn(ExperimentalMaterial3Api::class)
@Composable
fun MainScreen(controller: MeshController, requestVpn: () -> Unit) {
    val state by controller.state.collectAsState()
    val logs by controller.logs.collectAsState()
    val messages by controller.messages.collectAsState()
    val context = LocalContext.current

    var showSettings by remember { mutableStateOf(false) }
    var detail by remember { mutableStateOf<PeerRow?>(null) }
    val tabs = listOf("总览", "节点", "工具", "日志")
    val icons = listOf(Icons.Default.Home, Icons.Default.Person, Icons.Default.Build, Icons.Default.List)
    val pager = rememberPagerState(pageCount = { tabs.size })
    val scope = rememberCoroutineScope()

    Scaffold(
        containerColor = MaterialTheme.colorScheme.background,
        topBar = {
            TopAppBar(
                colors = TopAppBarDefaults.topAppBarColors(
                    containerColor = MaterialTheme.colorScheme.background,
                ),
                title = {
                    Row(
                        verticalAlignment = Alignment.CenterVertically,
                        horizontalArrangement = Arrangement.spacedBy(8.dp),
                    ) {
                        Text("P2P 组网", fontWeight = FontWeight.Bold)
                        if (state.config.room.isNotBlank()) {
                            Surface(
                                color = MaterialTheme.colorScheme.surfaceVariant,
                                shape = RoundedCornerShape(999.dp),
                            ) {
                                Text(
                                    text = "#${state.config.room}",
                                    style = MaterialTheme.typography.labelMedium,
                                    color = MaterialTheme.colorScheme.onSurfaceVariant,
                                    modifier = Modifier.padding(horizontal = 9.dp, vertical = 3.dp),
                                )
                            }
                        }
                    }
                },
                actions = {
                    if (state.hasSession) {
                        IconButton(onClick = { controller.refreshNow() }) {
                            Icon(Icons.Default.Refresh, contentDescription = "刷新状态")
                        }
                    }
                    IconButton(onClick = { showSettings = true }) {
                        Icon(Icons.Default.Settings, contentDescription = "连接设置")
                    }
                },
            )
        },
        bottomBar = {
            NavigationBar(
                containerColor = MaterialTheme.colorScheme.surface,
                tonalElevation = 0.dp,
            ) {
                tabs.forEachIndexed { index, label ->
                    val displayLabel = if (index == 1 && state.peers.isNotEmpty()) {
                        "节点(${state.peers.size})"
                    } else {
                        label
                    }
                    NavigationBarItem(
                        selected = pager.currentPage == index,
                        onClick = { scope.launch { pager.animateScrollToPage(index) } },
                        icon = { Icon(icons[index], contentDescription = label) },
                        label = { Text(displayLabel) },
                    )
                }
            }
        },
    ) { padding ->
        HorizontalPager(
            state = pager,
            modifier = Modifier
                .padding(padding)
                .fillMaxSize(),
        ) { page ->
            Box(
                modifier = Modifier
                    .fillMaxSize()
                    .padding(horizontal = 16.dp, vertical = 8.dp),
            ) {
                when (page) {
                    0 -> OverviewDashboard(
                        state = state,
                        onConnectOrReconnect = {
                            if (!state.config.isValid) {
                                Toast.makeText(context, "请先填写服务器与房间或导入 p2p:// 链接", Toast.LENGTH_SHORT).show()
                                showSettings = true
                            } else if (state.hasSession) {
                                controller.reconnect()
                            } else {
                                controller.connect()
                            }
                        },
                        onDisconnect = { controller.disconnect() },
                        onTunnel = { on ->
                            if (on) {
                                if (!state.config.isValid) {
                                    Toast.makeText(context, "请先配置服务器与房间", Toast.LENGTH_SHORT).show()
                                    showSettings = true
                                } else {
                                    requestVpn()
                                }
                            } else {
                                controller.setTunnel(false)
                            }
                        },
                        onOpenSettings = { showSettings = true },
                    )
                    1 -> PeersTab(state) { row -> detail = row }
                    2 -> ToolsTab(state, messages, controller)
                    else -> LogsTab(logs, controller)
                }
            }
        }
    }

    detail?.let { row ->
        PeerDetailScreen(
            row = row,
            onBack = { detail = null },
            onSetTarget = {
                controller.selectTarget(row.virtualIp)
                Toast.makeText(context, "测试目标：${row.virtualIp}", Toast.LENGTH_SHORT).show()
                detail = null
            },
            onPing = {
                controller.selectTarget(row.virtualIp)
                controller.runPing()
                detail = null
                scope.launch { pager.animateScrollToPage(2) }
            },
        )
    }

    if (showSettings) {
        SettingsSheet(
            current = state.config,
            profiles = state.profiles,
            onDismiss = { showSettings = false },
            onSave = {
                controller.saveConfig(it)
                showSettings = false
            },
            onSaveProfile = { name, cfg -> controller.saveProfile(name, cfg) },
            onDeleteProfile = { id -> controller.deleteProfile(id) },
        )
    }
}

@Composable
private fun OverviewDashboard(
    state: MeshUiState,
    onConnectOrReconnect: () -> Unit,
    onDisconnect: () -> Unit,
    onTunnel: (Boolean) -> Unit,
    onOpenSettings: () -> Unit,
) {
    val context = LocalContext.current
    val ext = LocalMeshColors.current

    Column(
        modifier = Modifier
            .fillMaxSize()
            .verticalScroll(rememberScrollState()),
        verticalArrangement = Arrangement.spacedBy(12.dp),
    ) {
        // 1. Hero 连接状态卡
        Surface(
            modifier = Modifier.fillMaxWidth(),
            shape = RoundedCornerShape(22.dp),
            color = Color.Transparent,
            border = if (state.hasSession) null else BorderStroke(1.dp, ext.cardBorder),
        ) {
            val heroBrush = if (state.hasSession) {
                Brush.linearGradient(listOf(ext.heroStart, ext.heroEnd))
            } else {
                Brush.linearGradient(
                    listOf(MaterialTheme.colorScheme.surface, MaterialTheme.colorScheme.surface)
                )
            }
            val titleColor = if (state.hasSession) Color.White else MaterialTheme.colorScheme.onSurface
            val mutedColor = if (state.hasSession) Color(0xFFB7D6CE) else MaterialTheme.colorScheme.onSurfaceVariant

            Column(
                modifier = Modifier
                    .background(heroBrush)
                    .padding(18.dp),
                verticalArrangement = Arrangement.spacedBy(12.dp),
            ) {
                Row(
                    modifier = Modifier.fillMaxWidth(),
                    verticalAlignment = Alignment.CenterVertically,
                ) {
                    PhasePill(state.phase, state.tunnel == TunnelPhase.On)
                    Spacer(Modifier.weight(1f))
                    Text(
                        text = if (state.config.isValid) state.config.serverAddr else "未配置服务器",
                        style = MaterialTheme.typography.labelMedium,
                        fontFamily = FontFamily.Monospace,
                        color = mutedColor,
                        maxLines = 1,
                        overflow = TextOverflow.Ellipsis,
                        modifier = Modifier.widthIn(max = 170.dp),
                    )
                }

                Column(verticalArrangement = Arrangement.spacedBy(2.dp)) {
                    Text(
                        text = if (state.localIp.isNotEmpty()) state.localIp else if (state.config.isValid) "准备就绪" else "请先设置房间",
                        fontSize = if (state.localIp.isNotEmpty()) 30.sp else 24.sp,
                        fontWeight = FontWeight.Bold,
                        fontFamily = if (state.localIp.isNotEmpty()) FontFamily.Monospace else FontFamily.Default,
                        color = titleColor,
                        modifier = Modifier.clickable(enabled = state.localIp.isNotEmpty()) {
                            copyText(context, "virtual ip", state.localIp)
                            Toast.makeText(context, "已复制虚拟 IP：${state.localIp}", Toast.LENGTH_SHORT).show()
                        },
                    )
                    Text(
                        text = when {
                            state.localIp.isNotEmpty() -> "子网 ${state.subnet.ifEmpty { "10.9.0.0/24" }} · 点击 IP 可复制"
                            state.hasSession -> "房间 #${state.joinedRoom.ifEmpty { state.config.room }} · 纯直连 WireGuard 打洞"
                            state.config.isValid -> "未接入 · 将进入 #${state.config.room}"
                            else -> "点击下方按钮填写或粘贴 p2p:// 分享链接"
                        },
                        style = MaterialTheme.typography.bodySmall,
                        color = mutedColor,
                    )
                }

                if (state.error.isNotEmpty()) {
                    Surface(
                        color = MaterialTheme.colorScheme.errorContainer,
                        shape = RoundedCornerShape(12.dp),
                        modifier = Modifier.fillMaxWidth(),
                    ) {
                        Text(
                            text = state.error,
                            style = MaterialTheme.typography.bodySmall,
                            color = MaterialTheme.colorScheme.onErrorContainer,
                            modifier = Modifier.padding(horizontal = 12.dp, vertical = 8.dp),
                        )
                    }
                }

                Row(horizontalArrangement = Arrangement.spacedBy(10.dp)) {
                    if (state.config.isValid) {
                        Button(
                            onClick = onConnectOrReconnect,
                            enabled = !state.busy,
                            shape = RoundedCornerShape(14.dp),
                            colors = if (state.hasSession) {
                                ButtonDefaults.buttonColors(
                                    containerColor = Color.White.copy(alpha = 0.16f),
                                    contentColor = Color.White,
                                )
                            } else {
                                ButtonDefaults.buttonColors()
                            },
                            modifier = Modifier.weight(1f).height(46.dp),
                        ) {
                            if (state.busy) {
                                CircularProgressIndicator(
                                    modifier = Modifier.size(18.dp),
                                    strokeWidth = 2.dp,
                                    color = if (state.hasSession) Color.White else MaterialTheme.colorScheme.onPrimary,
                                )
                                Spacer(Modifier.width(8.dp))
                            }
                            Text(if (state.hasSession) "重连会话" else "接入房间", fontWeight = FontWeight.SemiBold)
                        }
                        if (state.hasSession) {
                            OutlinedButton(
                                onClick = onDisconnect,
                                shape = RoundedCornerShape(14.dp),
                                border = BorderStroke(1.dp, Color.White.copy(alpha = 0.35f)),
                                colors = ButtonDefaults.outlinedButtonColors(contentColor = Color.White),
                                modifier = Modifier.weight(1f).height(46.dp),
                            ) { Text("离开房间", fontWeight = FontWeight.SemiBold) }
                        }
                    } else {
                        Button(
                            onClick = onOpenSettings,
                            shape = RoundedCornerShape(14.dp),
                            modifier = Modifier.fillMaxWidth().height(46.dp),
                        ) { Text("配置服务器与房间", fontWeight = FontWeight.SemiBold) }
                    }
                }
            }
        }

        // 2. 2x2 关键指标瓷砖
        Row(horizontalArrangement = Arrangement.spacedBy(10.dp)) {
            MetricTile(
                label = "直连节点",
                value = "${state.directPeers} / ${state.peers.size}",
                accent = if (state.directPeers > 0) ext.success else null,
                monospace = true,
                modifier = Modifier.weight(1f),
            )
            MetricTile(
                label = "本机 NAT",
                value = shortNat(state.natType),
                monospace = true,
                modifier = Modifier.weight(1f),
            )
        }
        Row(horizontalArrangement = Arrangement.spacedBy(10.dp)) {
            MetricTile(
                label = "物理网络",
                value = state.networkLabel,
                modifier = Modifier.weight(1f),
            )
            MetricTile(
                label = "灭屏保活",
                value = if (state.wakeLockHeld) "已持唤醒锁" else "待机",
                accent = if (state.wakeLockHeld) ext.success else MaterialTheme.colorScheme.onSurfaceVariant,
                modifier = Modifier.weight(1f),
            )
        }

        // 3. 虚拟网卡控制卡
        Surface(
            modifier = Modifier.fillMaxWidth(),
            shape = RoundedCornerShape(18.dp),
            color = MaterialTheme.colorScheme.surface,
            border = BorderStroke(1.dp, ext.cardBorder),
        ) {
            Row(
                modifier = Modifier.padding(horizontal = 16.dp, vertical = 14.dp),
                verticalAlignment = Alignment.CenterVertically,
            ) {
                Column(Modifier.weight(1f).padding(end = 12.dp), verticalArrangement = Arrangement.spacedBy(3.dp)) {
                    Row(verticalAlignment = Alignment.CenterVertically, horizontalArrangement = Arrangement.spacedBy(8.dp)) {
                        Text(
                            text = "WireGuard 虚拟网卡",
                            style = MaterialTheme.typography.titleSmall,
                            fontWeight = FontWeight.SemiBold,
                        )
                        if (state.tunnel == TunnelPhase.On) {
                            Surface(
                                color = ext.successContainer,
                                shape = RoundedCornerShape(6.dp),
                            ) {
                                Text(
                                    text = state.tunName.ifEmpty { "p2p-tun" },
                                    style = MaterialTheme.typography.labelSmall,
                                    fontFamily = FontFamily.Monospace,
                                    color = ext.onSuccessContainer,
                                    modifier = Modifier.padding(horizontal = 6.dp, vertical = 2.dp),
                                )
                            }
                        }
                    }
                    Hint(
                        when (state.tunnel) {
                            TunnelPhase.On -> "本机已获得虚拟 IP，可直接 ping 或访问对端端口"
                            TunnelPhase.Starting -> "正在向系统请求 VPN 接口…"
                            TunnelPhase.Off -> "开启后建立隧道；关闭仅收起网卡，房间会话与唤醒锁保持"
                        }
                    )
                }
                if (state.tunnel == TunnelPhase.Starting) {
                    CircularProgressIndicator(modifier = Modifier.size(24.dp), strokeWidth = 2.5.dp)
                } else {
                    Switch(
                        checked = state.tunnel != TunnelPhase.Off,
                        onCheckedChange = onTunnel,
                        enabled = !state.busy,
                    )
                }
            }
        }

        // 4. 链路详情与快速分享
        SectionCard(
            title = "会话与策略参数",
            trailing = {
                if (state.config.isValid) {
                    TextButton(onClick = {
                        copyText(context, "p2p link", P2pUrl.format(state.config))
                        Toast.makeText(context, "已复制 p2p:// 分享链接", Toast.LENGTH_SHORT).show()
                    }) { Text("复制 p2p://") }
                } else {
                    TextButton(onClick = onOpenSettings) { Text("去设置") }
                }
            },
        ) {
            InfoRow("会话 ID", shortId(state.localId))
            InfoRow("信令协议", if (state.config.tls) "TLS 加密" else "明文 TCP")
            InfoRow("升级阈值", "${state.config.escalateAfterMs} ms · 切网自动重连${if (state.config.autoReconnectOnNetworkChange) "开启" else "关闭"}")
            InfoRow("STUN 列表", state.config.stunList.ifEmpty { "信令下发 + 内置多点" })
        }

        Spacer(Modifier.height(6.dp))
    }
}

@Composable
private fun PeersTab(state: MeshUiState, onOpen: (PeerRow) -> Unit) {
    Column(
        modifier = Modifier.fillMaxSize(),
        verticalArrangement = Arrangement.spacedBy(10.dp),
    ) {
        if (state.peers.isEmpty()) {
            EmptyStateCard(
                title = if (state.hasSession) "等待其他节点加入" else "还没有接入房间",
                body = if (state.hasSession) {
                    "在另一台设备填入同一服务器地址与房间名（或导入同一条 p2p:// 链接），对方上线后会自动发起双向直连打洞。"
                } else {
                    "先在「总览」页点击接入房间，即可查看房间内成员、实时打洞端点与链路状态。"
                },
            )
        } else {
            Text(
                text = "共 ${state.peers.size} 个成员 · ${state.directPeers} 个已直连",
                style = MaterialTheme.typography.labelMedium,
                color = MaterialTheme.colorScheme.onSurfaceVariant,
                modifier = Modifier.padding(horizontal = 2.dp),
            )
            LazyColumn(
                verticalArrangement = Arrangement.spacedBy(10.dp),
                contentPadding = PaddingValues(bottom = 16.dp),
            ) {
                items(state.peers, key = { it.virtualIp + it.peerId }) { row ->
                    PeerCard(row, selected = row.virtualIp == state.targetIp, onOpen = { onOpen(row) })
                }
            }
        }
    }
}

@Composable
private fun PeerCard(row: PeerRow, selected: Boolean, onOpen: () -> Unit) {
    val ext = LocalMeshColors.current
    val accent = when {
        row.isDirect -> ext.success
        row.connected -> MaterialTheme.colorScheme.secondary
        else -> ext.warning
    }
    Surface(
        modifier = Modifier
            .fillMaxWidth()
            .clickable(onClick = onOpen),
        shape = RoundedCornerShape(18.dp),
        color = MaterialTheme.colorScheme.surface,
        border = BorderStroke(
            width = if (selected) 1.5.dp else 1.dp,
            color = if (selected) MaterialTheme.colorScheme.primary else ext.cardBorder,
        ),
    ) {
        Row(
            modifier = Modifier.padding(14.dp),
            verticalAlignment = Alignment.CenterVertically,
            horizontalArrangement = Arrangement.spacedBy(12.dp),
        ) {
            Box(
                modifier = Modifier
                    .width(4.dp)
                    .height(48.dp)
                    .clip(RoundedCornerShape(4.dp))
                    .background(accent)
            )
            Column(modifier = Modifier.weight(1f), verticalArrangement = Arrangement.spacedBy(4.dp)) {
                Row(verticalAlignment = Alignment.CenterVertically, horizontalArrangement = Arrangement.spacedBy(8.dp)) {
                    Text(
                        text = row.virtualIp.ifEmpty { "分配中…" },
                        style = MaterialTheme.typography.titleMedium,
                        fontWeight = FontWeight.Bold,
                        fontFamily = FontFamily.Monospace,
                    )
                    LinkBadge(row)
                    if (selected) {
                        Surface(
                            color = MaterialTheme.colorScheme.primaryContainer,
                            shape = RoundedCornerShape(6.dp),
                        ) {
                            Text(
                                text = "目标",
                                style = MaterialTheme.typography.labelSmall,
                                color = MaterialTheme.colorScheme.onPrimaryContainer,
                                modifier = Modifier.padding(horizontal = 6.dp, vertical = 2.dp),
                            )
                        }
                    }
                }
                Text(
                    text = "${row.endpoint.ifEmpty { "等待打洞端点" }} · ${shortNat(row.natType)}",
                    style = MaterialTheme.typography.bodySmall,
                    fontFamily = FontFamily.Monospace,
                    color = MaterialTheme.colorScheme.onSurfaceVariant,
                    maxLines = 1,
                    overflow = TextOverflow.Ellipsis,
                )
                Text(
                    text = "ID ${shortId(row.peerId)}",
                    style = MaterialTheme.typography.labelSmall,
                    fontFamily = FontFamily.Monospace,
                    color = MaterialTheme.colorScheme.onSurfaceVariant,
                )
            }
        }
    }
}

@Composable
private fun ToolsTab(state: MeshUiState, messages: List<PeerMessage>, controller: MeshController) {
    val ext = LocalMeshColors.current
    var draftText by remember { mutableStateOf("") }

    Column(
        modifier = Modifier
            .fillMaxSize()
            .verticalScroll(rememberScrollState()),
        verticalArrangement = Arrangement.spacedBy(12.dp),
    ) {
        // 目标速选条
        if (state.peers.isNotEmpty()) {
            Row(
                modifier = Modifier.fillMaxWidth().horizontalScroll(rememberScrollState()),
                horizontalArrangement = Arrangement.spacedBy(8.dp),
                verticalAlignment = Alignment.CenterVertically,
            ) {
                Text("目标:", style = MaterialTheme.typography.labelMedium, color = MaterialTheme.colorScheme.onSurfaceVariant)
                state.peers.filter { it.virtualIp.isNotEmpty() }.forEach { peer ->
                    FilterChip(
                        selected = peer.virtualIp == state.targetIp,
                        onClick = { controller.selectTarget(peer.virtualIp) },
                        label = { Text(peer.virtualIp, fontFamily = FontFamily.Monospace) },
                    )
                }
            }
        }

        SectionCard(title = "隧道连通性自测") {
            InfoRow("当前目标", state.targetIp.ifEmpty { "请从上方或节点页点选目标" })
            Row(horizontalArrangement = Arrangement.spacedBy(10.dp)) {
                FilledTonalButton(
                    onClick = { controller.runPing() },
                    enabled = state.targetIp.isNotEmpty() && !state.test.running,
                    shape = RoundedCornerShape(12.dp),
                    modifier = Modifier.weight(1f),
                ) { Text("ICMP Ping") }
                FilledTonalButton(
                    onClick = { controller.runEcho() },
                    enabled = state.targetIp.isNotEmpty() && !state.test.running,
                    shape = RoundedCornerShape(12.dp),
                    modifier = Modifier.weight(1f),
                ) { Text("TCP ${MeshController.ECHO_PORT}") }
            }
            val test = state.test
            if (test.target.isNotEmpty()) {
                val (bg, fg) = when {
                    test.running -> MaterialTheme.colorScheme.surfaceVariant to MaterialTheme.colorScheme.onSurfaceVariant
                    test.ok == true -> ext.successContainer to ext.onSuccessContainer
                    else -> MaterialTheme.colorScheme.errorContainer to MaterialTheme.colorScheme.onErrorContainer
                }
                Surface(
                    color = bg,
                    shape = RoundedCornerShape(12.dp),
                    modifier = Modifier.fillMaxWidth(),
                ) {
                    Column(Modifier.padding(12.dp), verticalArrangement = Arrangement.spacedBy(2.dp)) {
                        Text(
                            text = if (test.kind == TestKind.Ping) "PING ${test.target}" else "TCP ECHO ${test.target}:${MeshController.ECHO_PORT}",
                            style = MaterialTheme.typography.labelMedium,
                            fontFamily = FontFamily.Monospace,
                            fontWeight = FontWeight.SemiBold,
                            color = fg,
                        )
                        Text(
                            text = if (test.running) "正在测试…" else test.summary,
                            style = MaterialTheme.typography.bodySmall,
                            color = fg,
                        )
                    }
                }
            }
            Hint("本机已在入房后监听 TCP ${MeshController.ECHO_PORT} 回显与内核 ICMP。")
        }

        SectionCard(
            title = "直连房间消息（无网卡也可测）",
            trailing = {
                if (messages.isNotEmpty()) {
                    TextButton(onClick = { controller.clearMessages() }) { Text("清空") }
                }
            },
        ) {
            if (messages.isEmpty()) {
                Hint("不开虚拟网卡也可在此收发端到端加密消息，验证纯会话保活与打洞连通。")
            } else {
                Column(verticalArrangement = Arrangement.spacedBy(6.dp)) {
                    messages.takeLast(8).forEach { msg ->
                        Row(
                            modifier = Modifier.fillMaxWidth(),
                            horizontalArrangement = if (msg.outgoing) Arrangement.End else Arrangement.Start,
                        ) {
                            Surface(
                                shape = RoundedCornerShape(14.dp),
                                color = if (msg.outgoing) MaterialTheme.colorScheme.primaryContainer else MaterialTheme.colorScheme.surfaceVariant,
                                modifier = Modifier.widthIn(max = 270.dp),
                            ) {
                                Column(Modifier.padding(horizontal = 12.dp, vertical = 8.dp)) {
                                    Text(
                                        text = if (msg.outgoing) "发往 ${msg.peerLabel}" else "来自 ${msg.peerLabel}",
                                        style = MaterialTheme.typography.labelSmall,
                                        color = if (msg.outgoing) MaterialTheme.colorScheme.onPrimaryContainer else MaterialTheme.colorScheme.onSurfaceVariant,
                                    )
                                    Text(
                                        text = msg.text,
                                        style = MaterialTheme.typography.bodyMedium,
                                        color = if (msg.outgoing) MaterialTheme.colorScheme.onPrimaryContainer else MaterialTheme.colorScheme.onSurface,
                                    )
                                }
                            }
                        }
                    }
                }
            }

            OutlinedTextField(
                value = draftText,
                onValueChange = { draftText = it },
                label = { Text("输入消息") },
                placeholder = { Text("发给选定目标或全房间广播") },
                singleLine = true,
                shape = RoundedCornerShape(12.dp),
                modifier = Modifier.fillMaxWidth(),
            )
            Row(horizontalArrangement = Arrangement.spacedBy(10.dp)) {
                FilledTonalButton(
                    onClick = {
                        controller.sendMessage(state.targetIp, draftText)
                        draftText = ""
                    },
                    enabled = state.hasSession && state.targetIp.isNotEmpty() && draftText.isNotBlank(),
                    shape = RoundedCornerShape(12.dp),
                    modifier = Modifier.weight(1f),
                ) { Text("发给目标") }
                OutlinedButton(
                    onClick = {
                        controller.sendMessage("", draftText)
                        draftText = ""
                    },
                    enabled = state.hasSession && draftText.isNotBlank(),
                    shape = RoundedCornerShape(12.dp),
                    modifier = Modifier.weight(1f),
                ) { Text("全房广播") }
            }
        }
        Spacer(Modifier.height(6.dp))
    }
}

@Composable
private fun LogsTab(logs: List<LogLine>, controller: MeshController) {
    val context = LocalContext.current
    val ext = LocalMeshColors.current
    var filter by remember { mutableStateOf<Set<LogKind>>(emptySet()) }
    val visible = if (filter.isEmpty()) logs else logs.filter { it.kind in filter }
    val listState = rememberLazyListState()
    LaunchedEffect(visible.size) {
        if (visible.isNotEmpty()) listState.animateScrollToItem(visible.lastIndex)
    }

    Column(
        modifier = Modifier.fillMaxSize(),
        verticalArrangement = Arrangement.spacedBy(8.dp),
    ) {
        Row(
            modifier = Modifier.fillMaxWidth().horizontalScroll(rememberScrollState()),
            horizontalArrangement = Arrangement.spacedBy(6.dp),
            verticalAlignment = Alignment.CenterVertically,
        ) {
            LogKind.entries.forEach { kind ->
                val label = when (kind) {
                    LogKind.Info -> "信息"
                    LogKind.Punch -> "打洞"
                    LogKind.Tunnel -> "隧道"
                    LogKind.Error -> "错误"
                }
                FilterChip(
                    selected = kind in filter,
                    onClick = { filter = if (kind in filter) filter - kind else filter + kind },
                    label = { Text(label) },
                )
            }
            Spacer(Modifier.width(4.dp))
            TextButton(onClick = {
                val dump = visible.joinToString("\n") { "${timeOf(it.at)} [${it.kind.name}] ${it.text}" }
                copyText(context, "p2p logs", dump)
                Toast.makeText(context, "已复制 ${visible.size} 条日志", Toast.LENGTH_SHORT).show()
            }) { Text("复制") }
            TextButton(onClick = { controller.clearLogs() }) { Text("清空") }
        }

        Surface(
            modifier = Modifier.fillMaxSize(),
            shape = RoundedCornerShape(16.dp),
            color = ext.terminalBg,
        ) {
            if (visible.isEmpty()) {
                Box(Modifier.fillMaxSize(), contentAlignment = Alignment.Center) {
                    Text(
                        text = "暂无日志",
                        style = MaterialTheme.typography.bodyMedium,
                        color = ext.terminalText.copy(alpha = 0.5f),
                    )
                }
            } else {
                LazyColumn(
                    state = listState,
                    contentPadding = PaddingValues(horizontal = 12.dp, vertical = 10.dp),
                    modifier = Modifier.fillMaxSize(),
                ) {
                    items(visible) { line ->
                        LogRow(line, ext.terminalText)
                        HorizontalDivider(color = Color.White.copy(alpha = 0.06f))
                    }
                }
            }
        }
    }
}

@Composable
private fun LogRow(line: LogLine, baseText: Color) {
    val (tag, color) = when (line.kind) {
        LogKind.Error -> "ERR" to Color(0xFFF87171)
        LogKind.Punch -> "P2P" to Color(0xFF94A3B8)
        LogKind.Tunnel -> "TUN" to Color(0xFF34D399)
        LogKind.Info -> "INF" to Color(0xFF60A5FA)
    }
    Row(
        modifier = Modifier.fillMaxWidth().padding(vertical = 5.dp),
        horizontalArrangement = Arrangement.spacedBy(8.dp),
    ) {
        Text(
            text = timeOf(line.at),
            style = MaterialTheme.typography.labelSmall,
            fontFamily = FontFamily.Monospace,
            color = baseText.copy(alpha = 0.55f),
        )
        Text(
            text = tag,
            style = MaterialTheme.typography.labelSmall,
            fontWeight = FontWeight.Bold,
            fontFamily = FontFamily.Monospace,
            color = color,
        )
        Text(
            text = line.text,
            style = MaterialTheme.typography.bodySmall,
            fontFamily = FontFamily.Monospace,
            color = if (line.kind == LogKind.Error) color else baseText,
            modifier = Modifier.weight(1f),
        )
    }
}

private fun shortId(id: String): String = if (id.length <= 12) id else id.substring(0, 12) + "…"

private fun shortNat(nat: String): String = when (nat) {
    "port_restricted_cone" -> "受限锥 (NAT3)"
    "symmetric" -> "对称 (NAT4)"
    "open" -> "开放公网"
    "full_cone" -> "全锥形 (NAT1)"
    "restricted_cone" -> "受限锥 (NAT2)"
    "unmeasurable" -> "待判/对称"
    "" -> "—"
    else -> nat
}

private fun timeOf(millis: Long): String {
    val total = (millis / 1000L)
    val second = (total % 60L).toInt()
    val minute = ((total / 60L) % 60L).toInt()
    val hour = ((total / 3600L) % 24L).toInt()
    return String.format("%02d:%02d:%02d", hour, minute, second)
}

private fun copyText(context: Context, label: String, text: String) {
    val cm = context.getSystemService(Context.CLIPBOARD_SERVICE) as? ClipboardManager ?: return
    cm.setPrimaryClip(ClipData.newPlainText(label, text))
}
