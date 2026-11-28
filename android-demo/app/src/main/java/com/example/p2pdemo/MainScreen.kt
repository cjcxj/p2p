package com.example.p2pdemo

import android.content.ClipData
import android.content.ClipboardManager
import android.content.Context
import android.widget.Toast
import androidx.compose.foundation.clickable
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.PaddingValues
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.Spacer
import androidx.compose.foundation.layout.fillMaxSize
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.width
import androidx.compose.foundation.lazy.LazyColumn
import androidx.compose.foundation.lazy.items
import androidx.compose.foundation.lazy.rememberLazyListState
import androidx.compose.foundation.pager.HorizontalPager
import androidx.compose.foundation.pager.rememberPagerState
import androidx.compose.foundation.rememberScrollState
import androidx.compose.foundation.verticalScroll
import androidx.compose.material.icons.Icons
import androidx.compose.material.icons.filled.Info
import androidx.compose.material.icons.filled.List
import androidx.compose.material.icons.filled.Menu
import androidx.compose.material.icons.filled.Refresh
import androidx.compose.material.icons.filled.Settings
import androidx.compose.material3.AssistChip
import androidx.compose.material3.Button
import androidx.compose.material3.Card
import androidx.compose.material3.ExperimentalMaterial3Api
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
import androidx.compose.material3.Switch
import androidx.compose.material3.Text
import androidx.compose.material3.TextButton
import androidx.compose.material3.TopAppBar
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
import androidx.compose.ui.platform.LocalContext
import androidx.compose.ui.text.font.FontFamily
import androidx.compose.ui.unit.dp
import kotlinx.coroutines.launch

/**
 * 主界面。数据全部来自 [MeshController] 的 StateFlow。
 *
 * @param requestVpn 打开虚拟网卡的入口，由 Activity 提供——只有它能弹系统 VPN 授权框。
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
    val tabs = listOf("控制", "状态", "节点", "工具", "日志")
    val pager = rememberPagerState(pageCount = { tabs.size })
    val scope = rememberCoroutineScope()

    Scaffold(
        topBar = {
            TopAppBar(
                title = { Text("P2P 组网") },
                actions = {
                    IconButton(onClick = { showSettings = true }) {
                        Icon(Icons.Default.Settings, contentDescription = "连接参数")
                    }
                },
            )
        },
        bottomBar = {
            NavigationBar {
                val icons = listOf(
                    Icons.Default.Settings, Icons.Default.Info, Icons.Default.List,
                    Icons.Default.Refresh, Icons.Default.Menu,
                )
                tabs.forEachIndexed { index, label ->
                    NavigationBarItem(
                        selected = pager.currentPage == index,
                        onClick = { scope.launch { pager.animateScrollToPage(index) } },
                        icon = { Icon(icons[index], contentDescription = label) },
                        label = { Text(label) },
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
            Column(
                modifier = Modifier
                    .fillMaxSize()
                    .padding(horizontal = 12.dp, vertical = 8.dp),
                verticalArrangement = Arrangement.spacedBy(10.dp),
            ) {
                when (page) {
                    0 -> StatusCard(
                        state = state,
                        onTunnel = { on ->
                            if (on) {
                                if (!state.config.isValid) {
                                    Toast.makeText(context, "请先填写服务器地址和房间", Toast.LENGTH_SHORT).show()
                                    showSettings = true
                                } else {
                                    requestVpn()
                                }
                            } else {
                                controller.setTunnel(false)
                            }
                        },
                        onConnect = {
                            if (!state.config.isValid) {
                                Toast.makeText(context, "请先填写服务器地址和房间", Toast.LENGTH_SHORT).show()
                                showSettings = true
                            } else if (state.hasSession) {
                                controller.reconnect()
                            } else {
                                controller.connect()
                            }
                        },
                        onDisconnect = { controller.disconnect() },
                        onRefresh = { controller.refreshNow() },
                    )
                    1 -> OverviewTab(state, onOpenSettings = { showSettings = true })
                    2 -> PeersTab(state) { row -> detail = row }
                    3 -> ToolsTab(state, messages, controller)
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
private fun StatusCard(
    state: MeshUiState,
    onTunnel: (Boolean) -> Unit,
    onConnect: () -> Unit,
    onDisconnect: () -> Unit,
    onRefresh: () -> Unit,
) {
    Column(
        modifier = Modifier
            .fillMaxSize()
            .verticalScroll(rememberScrollState()),
        verticalArrangement = Arrangement.spacedBy(10.dp),
    ) {
        SectionCard(title = "本机", trailing = { IconButton(onClick = onRefresh) { Icon(Icons.Default.Refresh, "刷新") } }) {
            Row(verticalAlignment = Alignment.CenterVertically) {
                PhaseBadge(state.phase)
                Spacer(Modifier.width(10.dp))
                Hint(
                    text = when (state.tunnel) {
                        TunnelPhase.On -> "虚拟网卡 ${state.tunName}"
                        TunnelPhase.Starting -> "虚拟网卡建立中…"
                        TunnelPhase.Off -> if (state.hasSession) "纯会话在线（网卡关闭）" else "虚拟网卡未开启"
                    }
                )
            }
            InfoRow("虚拟 IP", state.localIp)
            InfoRow("子网", state.subnet)
            InfoRow("NAT", state.natType)
            InfoRow("物理网络", state.networkLabel)
            InfoRow(
                label = "灭屏保活",
                value = if (state.wakeLockHeld) "会话唤醒锁已持有" else "未启用",
                highlight = state.wakeLockHeld,
            )
            InfoRow("节点", "${state.peers.size} 个（直连 ${state.directPeers}）")

            HorizontalDivider(Modifier.padding(vertical = 4.dp))

            Row(verticalAlignment = Alignment.CenterVertically) {
                Column(Modifier.weight(1f)) {
                    Text("接入组网虚拟网卡", style = MaterialTheme.typography.bodyLarge)
                    Hint("打开后本机获得虚拟 IP，可直接 ping / 连对端；关闭只收掉网卡，会话与保活继续")
                }
                Switch(
                    checked = state.tunnel != TunnelPhase.Off,
                    onCheckedChange = onTunnel,
                    enabled = !state.busy,
                )
            }

            if (state.error.isNotEmpty()) {
                Text(
                    text = state.error,
                    style = MaterialTheme.typography.bodySmall,
                    color = MaterialTheme.colorScheme.error,
                )
            }

            Row(horizontalArrangement = Arrangement.spacedBy(10.dp)) {
                Button(
                    onClick = onConnect,
                    enabled = !state.busy,
                    modifier = Modifier.weight(1f),
                ) { Text(if (state.hasSession) "重连会话" else "接入房间") }
                OutlinedButton(
                    onClick = onDisconnect,
                    enabled = state.hasSession,
                    modifier = Modifier.weight(1f),
                ) { Text("离开房间") }
            }
        }
    }
}

@Composable
private fun OverviewTab(state: MeshUiState, onOpenSettings: () -> Unit) {
    val context = LocalContext.current
    Column(
        modifier = Modifier
            .fillMaxSize()
            .verticalScroll(rememberScrollState())
            .padding(top = 6.dp),
        verticalArrangement = Arrangement.spacedBy(10.dp),
    ) {
        SectionCard(
            title = "链路与参数",
            trailing = {
                if (state.config.isValid) {
                    TextButton(onClick = {
                        val link = P2pUrl.format(state.config)
                        val cm = context.getSystemService(Context.CLIPBOARD_SERVICE) as? ClipboardManager
                        cm?.setPrimaryClip(ClipData.newPlainText("p2p link", link))
                        Toast.makeText(context, "已复制 p2p:// 链接", Toast.LENGTH_SHORT).show()
                    }) { Text("复制链接") }
                }
            },
        ) {
            InfoRow("本机会话 ID", shortId(state.localId))
            InfoRow("房间", state.config.room)
            InfoRow("服务器", state.config.serverAddr)
            InfoRow("信令加密", if (state.config.tls) "TLS" else "明文 TCP")
            InfoRow("数据面", if (state.config.legacyMesh) "旧版逐包转发（A/B）" else "WireGuard 隧道")
            InfoRow("传输模式", "纯直连打洞")
            InfoRow("升级阈值", "${state.config.escalateAfterMs} ms")
            InfoRow("切网重连", if (state.config.autoReconnectOnNetworkChange) "开启" else "关闭")
            InfoRow("自定义 STUN", state.config.stunList.ifEmpty { "信令下发 / 内置多 STUN" })
            if (!state.config.isValid) {
                TextButton(onClick = onOpenSettings) { Text("去设置填写或导入 p2p:// 链接") }
            }
        }
        SectionCard(title = "怎么用") {
            Hint("1. 另一台设备填同一个服务器地址和房间名（或直接导入同一个 p2p:// 链接）。")
            Hint("2. 只点“接入房间”即启用后台会话保活与唤醒锁，可在工具页收发房间消息。")
            Hint("3. 打开“接入组网虚拟网卡”后获得虚拟 IP，可在工具页 ping 或连 TCP 7000。")
            Hint("隧道由内核收发，ping 和 7000 端口无需在应用里实现；两端都要开虚拟网卡才能互通。")
        }
    }
}

@Composable
private fun PeersTab(state: MeshUiState, onOpen: (PeerRow) -> Unit) {
    Column(
        modifier = Modifier.fillMaxSize().padding(top = 6.dp),
        verticalArrangement = Arrangement.spacedBy(10.dp),
    ) {
        if (state.peers.isEmpty()) {
            EmptyHint(
                if (state.hasSession) "房间里还没有其他节点：在另一台设备填同样的服务器地址与房间名接入。"
                else "还没有接入房间。"
            )
        } else {
            LazyColumn(
                verticalArrangement = Arrangement.spacedBy(8.dp),
                contentPadding = PaddingValues(bottom = 12.dp),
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
    Card(
        modifier = Modifier
            .fillMaxWidth()
            .clickable(onClick = onOpen),
    ) {
        Column(Modifier.padding(12.dp), verticalArrangement = Arrangement.spacedBy(4.dp)) {
            Row(verticalAlignment = Alignment.CenterVertically) {
                Text(
                    text = row.virtualIp.ifEmpty { "未分配" },
                    style = MaterialTheme.typography.titleMedium,
                    fontFamily = FontFamily.Monospace,
                )
                Spacer(Modifier.width(10.dp))
                LinkBadge(row)
                if (selected) {
                    Spacer(Modifier.width(8.dp))
                    Text("测试目标", style = MaterialTheme.typography.labelMedium, color = MaterialTheme.colorScheme.primary)
                }
            }
            InfoRow("节点 ID", shortId(row.peerId))
            InfoRow("UDP 地址", row.endpoint)
            InfoRow("NAT", row.natType)
            if (!row.isDirect && row.connected) {
                Hint("等待直连打洞路径确认。")
            }
        }
    }
}

@Composable
private fun ToolsTab(state: MeshUiState, messages: List<PeerMessage>, controller: MeshController) {
    var draftText by remember { mutableStateOf("") }

    Column(
        modifier = Modifier
            .fillMaxSize()
            .verticalScroll(rememberScrollState())
            .padding(top = 6.dp),
        verticalArrangement = Arrangement.spacedBy(10.dp),
    ) {
        SectionCard(title = "连通性自测（需开虚拟网卡）") {
            InfoRow("目标", state.targetIp)
            Hint("测试从本机应用发出，流量真的经过虚拟网卡和隧道。")
            Row(horizontalArrangement = Arrangement.spacedBy(10.dp)) {
                FilledTonalButton(
                    onClick = { controller.runPing() },
                    enabled = state.targetIp.isNotEmpty() && !state.test.running,
                    modifier = Modifier.weight(1f),
                ) { Text("ping") }
                FilledTonalButton(
                    onClick = { controller.runEcho() },
                    enabled = state.targetIp.isNotEmpty() && !state.test.running,
                    modifier = Modifier.weight(1f),
                ) { Text("TCP ${MeshController.ECHO_PORT}") }
            }
            if (state.targetIp.isEmpty()) {
                Hint("先在节点页点选一个节点作为目标。")
            }
        }

        SectionCard(title = "最近测试结果") {
            val test = state.test
            if (test.target.isEmpty()) {
                Hint("还没有测试记录。")
            } else {
                val kindLabel = if (test.kind == TestKind.Ping) "ping" else "tcp echo"
                InfoRow(
                    label = kindLabel,
                    value = if (test.running) "进行中…" else test.summary,
                    highlight = test.ok == true,
                )
                InfoRow("目标", test.target)
            }
        }

        SectionCard(
            title = "房间消息测试（纯会话 / 无网卡也可用）",
            trailing = {
                if (messages.isNotEmpty()) {
                    TextButton(onClick = { controller.clearMessages() }) { Text("清空") }
                }
            },
        ) {
            OutlinedTextField(
                value = draftText,
                onValueChange = { draftText = it },
                label = { Text("消息内容") },
                placeholder = { Text("支持单播给测试目标或全房间广播") },
                singleLine = true,
                modifier = Modifier.fillMaxWidth(),
            )
            Row(horizontalArrangement = Arrangement.spacedBy(10.dp)) {
                FilledTonalButton(
                    onClick = {
                        controller.sendMessage(state.targetIp, draftText)
                        draftText = ""
                    },
                    enabled = state.hasSession && state.targetIp.isNotEmpty() && draftText.isNotBlank(),
                    modifier = Modifier.weight(1f),
                ) { Text("发给目标") }
                OutlinedButton(
                    onClick = {
                        controller.sendMessage("", draftText)
                        draftText = ""
                    },
                    enabled = state.hasSession && draftText.isNotBlank(),
                    modifier = Modifier.weight(1f),
                ) { Text("广播") }
            }
            if (messages.isEmpty()) {
                Hint("收到或发送的直连应用消息会显示在这里。")
            } else {
                messages.takeLast(8).forEach { msg ->
                    val prefix = if (msg.outgoing) "-> ${msg.peerLabel}" else "<- ${msg.peerLabel}"
                    InfoRow(prefix, msg.text, highlight = msg.outgoing)
                }
            }
        }

        SectionCard(title = "本机可被测试的服务") {
            InfoRow("ICMP", "内核应答（无需应用参与）")
            InfoRow("TCP", "${MeshController.ECHO_PORT} 端口回声，接入房间后自动监听")
            Hint("对端把本机 IP 设为目标即可反向验证。")
        }
    }
}

@Composable
private fun LogsTab(logs: List<LogLine>, controller: MeshController) {
    var filter by remember { mutableStateOf<Set<LogKind>>(emptySet()) }
    val visible = if (filter.isEmpty()) logs else logs.filter { it.kind in filter }
    val listState = rememberLazyListState()
    LaunchedEffect(visible.size) {
        if (visible.isNotEmpty()) listState.animateScrollToItem(visible.lastIndex)
    }

    Column(
        modifier = Modifier.fillMaxSize().padding(top = 6.dp),
        verticalArrangement = Arrangement.spacedBy(8.dp),
    ) {
        Row(horizontalArrangement = Arrangement.spacedBy(8.dp), verticalAlignment = Alignment.CenterVertically) {
            LogKind.entries.forEach { kind ->
                val label = when (kind) {
                    LogKind.Info -> "信息"
                    LogKind.Punch -> "打洞"
                    LogKind.Tunnel -> "隧道"
                    LogKind.Error -> "错误"
                }
                AssistChip(
                    onClick = {
                        filter = if (kind in filter) filter - kind else filter + kind
                    },
                    label = { Text(label) },
                )
            }
            Spacer(Modifier.weight(1f))
            OutlinedButton(onClick = { controller.clearLogs() }) { Text("清空") }
        }
        if (filter.isNotEmpty()) {
            Hint("过滤：${filter.joinToString("、")}")
        }
        LazyColumn(state = listState, modifier = Modifier.fillMaxSize()) {
            items(visible) { line ->
                LogRow(line)
                HorizontalDivider()
            }
        }
    }
}

@Composable
private fun LogRow(line: LogLine) {
    val color = when (line.kind) {
        LogKind.Error -> MaterialTheme.colorScheme.error
        LogKind.Punch -> MaterialTheme.colorScheme.onSurfaceVariant
        LogKind.Tunnel -> MaterialTheme.colorScheme.primary
        LogKind.Info -> MaterialTheme.colorScheme.onSurface
    }
    Row(Modifier.fillMaxWidth().padding(vertical = 5.dp), horizontalArrangement = Arrangement.spacedBy(8.dp)) {
        Text(
            text = timeOf(line.at),
            style = MaterialTheme.typography.labelSmall,
            fontFamily = FontFamily.Monospace,
            color = MaterialTheme.colorScheme.onSurfaceVariant,
        )
        Text(
            text = line.text,
            style = MaterialTheme.typography.bodySmall,
            fontFamily = FontFamily.Monospace,
            color = color,
            modifier = Modifier.weight(1f, fill = false),
        )
    }
}

private fun shortId(id: String): String = if (id.length <= 12) id else id.substring(0, 12) + "…"

private fun timeOf(millis: Long): String {
    val total = (millis / 1000L)
    val second = (total % 60L).toInt()
    val minute = ((total / 60L) % 60L).toInt()
    val hour = ((total / 3600L) % 24L).toInt()
    return String.format("%02d:%02d:%02d", hour, minute, second)
}
