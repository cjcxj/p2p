package com.example.p2pdemo

import androidx.activity.compose.BackHandler
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.Spacer
import androidx.compose.foundation.layout.fillMaxSize
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.width
import androidx.compose.foundation.rememberScrollState
import androidx.compose.foundation.shape.RoundedCornerShape
import androidx.compose.foundation.verticalScroll
import androidx.compose.material3.Button
import androidx.compose.material3.ExperimentalMaterial3Api
import androidx.compose.material3.IconButton
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.OutlinedButton
import androidx.compose.material3.Scaffold
import androidx.compose.material3.Surface
import androidx.compose.material3.Text
import androidx.compose.material3.TopAppBar
import androidx.compose.material3.TopAppBarDefaults
import androidx.compose.runtime.Composable
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.text.font.FontFamily
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.unit.dp

/**
 * 节点详情页。支持系统返回手势，呈现清晰链路卡片与快捷操作。
 */
@OptIn(ExperimentalMaterial3Api::class)
@Composable
fun PeerDetailScreen(
    row: PeerRow,
    onBack: () -> Unit,
    onSetTarget: () -> Unit,
    onPing: () -> Unit,
) {
    BackHandler(onBack = onBack)

    Scaffold(
        containerColor = MaterialTheme.colorScheme.background,
        topBar = {
            TopAppBar(
                colors = TopAppBarDefaults.topAppBarColors(
                    containerColor = MaterialTheme.colorScheme.background,
                ),
                title = {
                    Text(
                        text = row.virtualIp.ifEmpty { "节点详情" },
                        fontFamily = FontFamily.Monospace,
                        fontWeight = FontWeight.SemiBold,
                    )
                },
                navigationIcon = {
                    IconButton(onClick = onBack) {
                        BackChevronIcon()
                    }
                },
            )
        },
    ) { padding ->
        Column(
            modifier = Modifier
                .padding(padding)
                .fillMaxSize()
                .verticalScroll(rememberScrollState())
                .padding(horizontal = 16.dp, vertical = 12.dp),
            verticalArrangement = Arrangement.spacedBy(12.dp),
        ) {
            Surface(
                shape = RoundedCornerShape(18.dp),
                color = MaterialTheme.colorScheme.surface,
                modifier = Modifier.fillMaxWidth(),
            ) {
                Row(
                    modifier = Modifier.padding(16.dp),
                    verticalAlignment = Alignment.CenterVertically,
                ) {
                    LinkBadge(row)
                    Spacer(Modifier.width(12.dp))
                    Column {
                        Text(
                            text = if (row.isDirect) "点对点加密直连已建立" else "正在尝试 NAT 打洞直连",
                            style = MaterialTheme.typography.titleSmall,
                            fontWeight = FontWeight.SemiBold,
                        )
                        Hint(
                            if (row.isDirect) "数据直接走 WireGuard UDP 通道，不经信令服务器。"
                            else "命中路径后会自动切换进入隧道。"
                        )
                    }
                }
            }

            SectionCard(title = "链路与地址") {
                InfoRow("虚拟 IP", row.virtualIp.ifEmpty { "未分配" }, highlight = row.virtualIp.isNotEmpty())
                InfoRow("节点 ID", row.peerId)
                InfoRow("UDP 端点", row.endpoint)
                InfoRow("NAT 类型", row.natType)
                InfoRow("传输方式", row.transport)
            }

            Row(horizontalArrangement = Arrangement.spacedBy(10.dp)) {
                Button(
                    onClick = onSetTarget,
                    modifier = Modifier.weight(1f),
                    shape = RoundedCornerShape(14.dp),
                ) { Text("设为测试目标") }
                OutlinedButton(
                    onClick = onPing,
                    modifier = Modifier.weight(1f),
                    shape = RoundedCornerShape(14.dp),
                ) { Text("立即 Ping") }
            }
        }
    }
}
