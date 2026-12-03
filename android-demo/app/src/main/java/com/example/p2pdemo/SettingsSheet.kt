package com.example.p2pdemo

import android.content.ClipData
import android.content.ClipboardManager
import android.content.Context
import android.content.Intent
import android.net.Uri
import android.os.PowerManager
import android.provider.Settings
import android.widget.Toast
import androidx.activity.compose.BackHandler
import androidx.compose.animation.AnimatedVisibility
import androidx.compose.foundation.horizontalScroll
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.Spacer
import androidx.compose.foundation.layout.fillMaxSize
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.height
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.rememberScrollState
import androidx.compose.foundation.shape.RoundedCornerShape
import androidx.compose.foundation.text.KeyboardOptions
import androidx.compose.foundation.verticalScroll
import androidx.compose.material3.AssistChip
import androidx.compose.material3.Button
import androidx.compose.material3.ExperimentalMaterial3Api
import androidx.compose.material3.FilledTonalButton
import androidx.compose.material3.IconButton
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.OutlinedButton
import androidx.compose.material3.OutlinedTextField
import androidx.compose.material3.Scaffold
import androidx.compose.material3.Switch
import androidx.compose.material3.Text
import androidx.compose.material3.TextButton
import androidx.compose.material3.TopAppBar
import androidx.compose.material3.TopAppBarDefaults
import androidx.compose.runtime.Composable
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.setValue
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.platform.LocalContext
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.text.input.KeyboardType
import androidx.compose.ui.unit.dp

/**
 * 全屏连接设置页，替代狭小的弹窗表单：分组管理快速链接、服务器参数、保活与高级 TLS。
 */
@OptIn(ExperimentalMaterial3Api::class)
@Composable
fun SettingsSheet(
    current: ConnConfig,
    profiles: List<ConnProfile>,
    onDismiss: () -> Unit,
    onSave: (ConnConfig) -> Unit,
    onSaveProfile: (name: String, cfg: ConnConfig) -> Unit,
    onDeleteProfile: (id: String) -> Unit,
) {
    BackHandler(onBack = onDismiss)

    val context = LocalContext.current
    var draft by remember { mutableStateOf(current) }
    var urlInput by remember { mutableStateOf("") }
    var urlError by remember { mutableStateOf("") }
    var profileName by remember { mutableStateOf("") }
    var showAdvanced by remember {
        mutableStateOf(
            current.tls || current.escalateAfterMs != 2000 || current.plaintext
        )
    }

    Scaffold(
        containerColor = MaterialTheme.colorScheme.background,
        topBar = {
            TopAppBar(
                colors = TopAppBarDefaults.topAppBarColors(
                    containerColor = MaterialTheme.colorScheme.background,
                ),
                title = { Text("连接设置", fontWeight = FontWeight.SemiBold) },
                navigationIcon = {
                    IconButton(onClick = onDismiss) {
                        BackChevronIcon()
                    }
                },
                actions = {
                    Button(
                        onClick = { onSave(draft) },
                        shape = RoundedCornerShape(12.dp),
                        modifier = Modifier.padding(end = 10.dp),
                    ) { Text("保存") }
                },
            )
        },
    ) { padding ->
        Column(
            modifier = Modifier
                .padding(padding)
                .fillMaxSize()
                .verticalScroll(rememberScrollState())
                .padding(horizontal = 16.dp, vertical = 10.dp),
            verticalArrangement = Arrangement.spacedBy(12.dp),
        ) {
            SectionCard(title = "快速导入与方案预设") {
                if (profiles.isNotEmpty()) {
                    Text(
                        text = "已保存方案（点选切换）",
                        style = MaterialTheme.typography.labelMedium,
                        color = MaterialTheme.colorScheme.onSurfaceVariant,
                    )
                    Row(
                        modifier = Modifier.fillMaxWidth().horizontalScroll(rememberScrollState()),
                        horizontalArrangement = Arrangement.spacedBy(8.dp),
                    ) {
                        profiles.forEach { profile ->
                            AssistChip(
                                onClick = {
                                    draft = profile.config
                                    Toast.makeText(context, "已载入：${profile.name}", Toast.LENGTH_SHORT).show()
                                },
                                label = { Text(profile.name) },
                                trailingIcon = {
                                    TextButton(onClick = { onDeleteProfile(profile.id) }) {
                                        Text("×", style = MaterialTheme.typography.labelMedium)
                                    }
                                },
                            )
                        }
                    }
                }

                OutlinedTextField(
                    value = urlInput,
                    onValueChange = {
                        urlInput = it
                        urlError = ""
                    },
                    label = { Text("p2p:// 链接") },
                    placeholder = { Text("p2p://host:8080/room?tls=1&stun=...") },
                    singleLine = true,
                    shape = RoundedCornerShape(12.dp),
                    modifier = Modifier.fillMaxWidth(),
                    textStyle = MaterialTheme.typography.bodySmall,
                )
                Row(horizontalArrangement = Arrangement.spacedBy(8.dp)) {
                    FilledTonalButton(
                        shape = RoundedCornerShape(12.dp),
                        onClick = {
                            val candidate = urlInput.trim().ifEmpty { readClipboard(context) }
                            P2pUrl.parse(candidate, draft)
                                .onSuccess { parsed ->
                                    draft = parsed
                                    urlInput = candidate
                                    urlError = ""
                                    Toast.makeText(
                                        context,
                                        "已导入：${parsed.room}@${parsed.serverAddr}",
                                        Toast.LENGTH_SHORT,
                                    ).show()
                                }
                                .onFailure { err ->
                                    urlError = err.message ?: "链接格式无效"
                                }
                        },
                    ) { Text(if (urlInput.isBlank()) "从剪贴板导入" else "解析导入") }
                    OutlinedButton(
                        shape = RoundedCornerShape(12.dp),
                        enabled = draft.isValid,
                        onClick = {
                            val link = P2pUrl.format(draft)
                            copyToClipboard(context, "p2p link", link)
                            Toast.makeText(context, "已复制 p2p:// 链接", Toast.LENGTH_SHORT).show()
                        },
                    ) { Text("复制分享链接") }
                }
                if (urlError.isNotEmpty()) {
                    Text(
                        text = urlError,
                        style = MaterialTheme.typography.bodySmall,
                        color = MaterialTheme.colorScheme.error,
                    )
                }

                Row(
                    verticalAlignment = Alignment.CenterVertically,
                    horizontalArrangement = Arrangement.spacedBy(8.dp),
                ) {
                    OutlinedTextField(
                        value = profileName,
                        onValueChange = { profileName = it },
                        label = { Text("存为新方案名（可选）") },
                        placeholder = { Text("例如 公司 / 家庭宽带") },
                        singleLine = true,
                        shape = RoundedCornerShape(12.dp),
                        modifier = Modifier.weight(1f),
                        textStyle = MaterialTheme.typography.bodySmall,
                    )
                    TextButton(
                        enabled = draft.isValid,
                        onClick = {
                            onSaveProfile(profileName, draft)
                            profileName = ""
                            Toast.makeText(context, "已保存到方案列表", Toast.LENGTH_SHORT).show()
                        },
                    ) { Text("存为方案") }
                }
            }

            SectionCard(title = "服务器与房间") {
                SettingField(
                    label = "服务器地址（host:port）",
                    value = draft.serverAddr,
                    placeholder = "例如 192.168.1.100:8080",
                    isAddress = true,
                    onChange = { draft = draft.copy(serverAddr = it.trim()) },
                )
                SettingField(
                    label = "房间名",
                    value = draft.room,
                    placeholder = "同一房间内节点互通",
                    onChange = { draft = draft.copy(room = it.trim()) },
                )
                SettingField(
                    label = "设备名称（其他成员看到的名字）",
                    value = draft.deviceName,
                    placeholder = "留空则使用手机型号",
                    onChange = { draft = draft.copy(deviceName = it) },
                )
                SettingField(
                    label = "固定虚拟 IP（可选，如 10.9.0.10）",
                    value = draft.fixedIp,
                    placeholder = "留空则按加入顺序自动分配",
                    isAddress = true,
                    onChange = { draft = draft.copy(fixedIp = it.trim()) },
                )
                SettingField(
                    label = "房间密钥（可选）",
                    value = draft.token,
                    onChange = { draft = draft.copy(token = it.trim()) },
                )
                SettingField(
                    label = "用户名（服务器按用户鉴权时）",
                    value = draft.authUser,
                    onChange = { draft = draft.copy(authUser = it.trim()) },
                )
                SettingField(
                    label = "密码 / 共享密钥",
                    value = draft.authSecret,
                    onChange = { draft = draft.copy(authSecret = it.trim()) },
                )
                SettingField(
                    label = "扩展 STUN 服务器（可选，逗号分隔）",
                    value = draft.stunList,
                    placeholder = "留空则使用信令下发与内置多 STUN",
                    onChange = { draft = draft.copy(stunList = it.trim()) },
                )
            }

            SectionCard(title = "后台保活与网络切换") {
                BatteryRow()
                ToggleRow(
                    label = "切网自动重连",
                    support = "Wi-Fi 与移动数据切换时自动重建会话与底层网络",
                    checked = draft.autoReconnectOnNetworkChange,
                    onChange = { draft = draft.copy(autoReconnectOnNetworkChange = it) },
                )
                ToggleRow(
                    label = "详细打洞日志",
                    support = "记录 NAT 探测、候选地址与握手细节到日志页",
                    checked = draft.debug,
                    onChange = { draft = draft.copy(debug = it) },
                )
            }

            SectionCard(
                title = "高级参数与 TLS",
                trailing = {
                    TextButton(onClick = { showAdvanced = !showAdvanced }) {
                        Text(if (showAdvanced) "收起" else "展开")
                    }
                },
            ) {
                Hint("纯直连打洞引擎（自动开启多 STUN / IPv6 / UPnP 映射）")
                AnimatedVisibility(visible = showAdvanced) {
                    Column(verticalArrangement = Arrangement.spacedBy(8.dp)) {
                        ToggleRow(
                            label = "信令 TLS 加密",
                            support = "对应桌面 CLI 的 ?tls=1 参数",
                            checked = draft.tls,
                            onChange = { draft = draft.copy(tls = it) },
                        )
                        if (draft.tls) {
                            SettingField(
                                label = "TLS 服务器域名（可选 SNI）",
                                value = draft.tlsServerName,
                                placeholder = "留空则按服务器地址校验",
                                onChange = { draft = draft.copy(tlsServerName = it.trim()) },
                            )
                            ToggleRow(
                                label = "跳过证书校验",
                                support = "仅用于自签名证书测试环境",
                                checked = draft.tlsInsecureSkipVerify,
                                onChange = { draft = draft.copy(tlsInsecureSkipVerify = it) },
                            )
                        }
                        SettingField(
                            label = "对称误判升级阈值（ms，默认 2000）",
                            value = draft.escalateAfterMs.toString(),
                            isNumeric = true,
                            onChange = { raw ->
                                val v = raw.filter { it.isDigit() }.toIntOrNull()
                                if (v != null) draft = draft.copy(escalateAfterMs = v)
                            },
                        )
                        ToggleRow(
                            label = "关闭数据面加密",
                            support = "仅测试用，两端必须同时打开",
                            checked = draft.plaintext,
                            onChange = { draft = draft.copy(plaintext = it) },
                        )
                    }
                }
            }

            Spacer(Modifier.height(16.dp))
        }
    }
}

@Composable
private fun SettingField(
    label: String,
    value: String,
    onChange: (String) -> Unit,
    placeholder: String = "",
    isNumeric: Boolean = false,
    isAddress: Boolean = false,
) {
    OutlinedTextField(
        value = value,
        onValueChange = onChange,
        label = { Text(label) },
        placeholder = { if (placeholder.isNotEmpty()) Text(placeholder) },
        singleLine = true,
        shape = RoundedCornerShape(12.dp),
        keyboardOptions = KeyboardOptions(
            autoCorrect = false,
            keyboardType = when {
                isNumeric -> KeyboardType.Number
                isAddress -> KeyboardType.Uri
                else -> KeyboardType.Text
            },
        ),
        modifier = Modifier.fillMaxWidth(),
        textStyle = MaterialTheme.typography.bodyMedium,
    )
}

@Composable
private fun ToggleRow(
    label: String,
    support: String,
    checked: Boolean,
    onChange: (Boolean) -> Unit,
) {
    Row(
        modifier = Modifier.fillMaxWidth().padding(vertical = 2.dp),
        verticalAlignment = Alignment.CenterVertically,
    ) {
        Column(Modifier.weight(1f).padding(end = 12.dp)) {
            Text(label, style = MaterialTheme.typography.bodyLarge, fontWeight = FontWeight.Medium)
            Text(
                text = support,
                style = MaterialTheme.typography.bodySmall,
                color = MaterialTheme.colorScheme.onSurfaceVariant,
            )
        }
        Switch(checked = checked, onCheckedChange = onChange)
    }
}

@Composable
private fun BatteryRow() {
    val context = LocalContext.current
    var ignoring by remember { mutableStateOf(ignoringBatteryOptimizations(context)) }

    Row(
        modifier = Modifier.fillMaxWidth(),
        verticalAlignment = Alignment.CenterVertically,
    ) {
        Column(Modifier.weight(1f).padding(end = 12.dp)) {
            Text("忽略电池优化", style = MaterialTheme.typography.bodyLarge, fontWeight = FontWeight.Medium)
            Text(
                text = if (ignoring) "已加入白名单：灭屏后打洞与保活不受系统冻结"
                else "未加入：灭屏后系统可能冻结收发，重连显著变慢",
                style = MaterialTheme.typography.bodySmall,
                color = MaterialTheme.colorScheme.onSurfaceVariant,
            )
        }
        if (!ignoring) {
            FilledTonalButton(
                shape = RoundedCornerShape(10.dp),
                onClick = {
                    requestIgnoringBatteryOptimizations(context)
                    ignoring = ignoringBatteryOptimizations(context)
                },
            ) { Text("去授权") }
        }
    }
}

private fun ignoringBatteryOptimizations(context: Context): Boolean =
    (context.getSystemService(Context.POWER_SERVICE) as PowerManager)
        .isIgnoringBatteryOptimizations(context.packageName)

private fun requestIgnoringBatteryOptimizations(context: Context) {
    val direct = Intent(Settings.ACTION_REQUEST_IGNORE_BATTERY_OPTIMIZATIONS).apply {
        data = Uri.parse("package:${context.packageName}")
        addFlags(Intent.FLAG_ACTIVITY_NEW_TASK)
    }
    if (runCatching { context.startActivity(direct) }.isSuccess) return

    val list = Intent(Settings.ACTION_IGNORE_BATTERY_OPTIMIZATION_SETTINGS).apply {
        addFlags(Intent.FLAG_ACTIVITY_NEW_TASK)
    }
    runCatching { context.startActivity(list) }
}

private fun readClipboard(context: Context): String {
    val cm = context.getSystemService(Context.CLIPBOARD_SERVICE) as? ClipboardManager ?: return ""
    return cm.primaryClip?.getItemAt(0)?.coerceToText(context)?.toString()?.trim().orEmpty()
}

private fun copyToClipboard(context: Context, label: String, text: String) {
    val cm = context.getSystemService(Context.CLIPBOARD_SERVICE) as? ClipboardManager ?: return
    cm.setPrimaryClip(ClipData.newPlainText(label, text))
}
