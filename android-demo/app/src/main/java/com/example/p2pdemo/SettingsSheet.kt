package com.example.p2pdemo

import android.content.ClipData
import android.content.ClipboardManager
import android.content.Context
import android.content.Intent
import android.net.Uri
import android.os.PowerManager
import android.provider.Settings
import android.widget.Toast
import androidx.compose.foundation.horizontalScroll
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.Spacer
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.height
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.widthIn
import androidx.compose.foundation.rememberScrollState
import androidx.compose.foundation.text.KeyboardOptions
import androidx.compose.foundation.verticalScroll
import androidx.compose.material3.AlertDialog
import androidx.compose.material3.AssistChip
import androidx.compose.material3.HorizontalDivider
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.OutlinedTextField
import androidx.compose.material3.Switch
import androidx.compose.material3.Text
import androidx.compose.material3.TextButton
import androidx.compose.runtime.Composable
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.setValue
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.platform.LocalContext
import androidx.compose.ui.text.input.KeyboardType
import androidx.compose.ui.unit.dp

/**
 * 连接参数面板。支持 `p2p://` 链接导入导出、多环境配置预设、TLS、切网重连及底层参数。
 */
@Composable
fun SettingsSheet(
    current: ConnConfig,
    profiles: List<ConnProfile>,
    onDismiss: () -> Unit,
    onSave: (ConnConfig) -> Unit,
    onSaveProfile: (name: String, cfg: ConnConfig) -> Unit,
    onDeleteProfile: (id: String) -> Unit,
) {
    val context = LocalContext.current
    var draft by remember { mutableStateOf(current) }
    var urlInput by remember { mutableStateOf("") }
    var urlError by remember { mutableStateOf("") }
    var profileName by remember { mutableStateOf("") }
    var showAdvanced by remember { mutableStateOf(current.tls || current.escalateAfterMs != 2000 || current.plaintext || current.legacyMesh) }

    AlertDialog(
        onDismissRequest = onDismiss,
        confirmButton = { TextButton(onClick = { onSave(draft) }) { Text("保存") } },
        dismissButton = { TextButton(onClick = onDismiss) { Text("取消") } },
        title = { Text("连接参数") },
        text = {
            Column(
                modifier = Modifier
                    .widthIn(max = 460.dp)
                    .verticalScroll(rememberScrollState()),
                verticalArrangement = Arrangement.spacedBy(6.dp),
            ) {
                if (profiles.isNotEmpty()) {
                    Text("已保存配置", style = MaterialTheme.typography.labelMedium, color = MaterialTheme.colorScheme.onSurfaceVariant)
                    Row(
                        modifier = Modifier.fillMaxWidth().horizontalScroll(rememberScrollState()),
                        horizontalArrangement = Arrangement.spacedBy(6.dp),
                    ) {
                        profiles.forEach { profile ->
                            AssistChip(
                                onClick = { draft = profile.config },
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
                    label = { Text("快速导入 p2p:// 链接") },
                    placeholder = { Text("p2p://host:8080/room?tls=1&stun=...") },
                    singleLine = true,
                    modifier = Modifier.fillMaxWidth(),
                    textStyle = MaterialTheme.typography.bodySmall,
                )
                Row(horizontalArrangement = Arrangement.spacedBy(8.dp)) {
                    TextButton(onClick = {
                        val candidate = urlInput.trim().ifEmpty { readClipboard(context) }
                        P2pUrl.parse(candidate, draft)
                            .onSuccess { parsed ->
                                draft = parsed
                                urlInput = candidate
                                urlError = ""
                                Toast.makeText(context, "已解析：${parsed.room}@${parsed.serverAddr}", Toast.LENGTH_SHORT).show()
                            }
                            .onFailure { err ->
                                urlError = err.message ?: "链接格式无效"
                            }
                    }) { Text(if (urlInput.isBlank()) "从剪贴板导入" else "解析导入") }
                    TextButton(
                        enabled = draft.isValid,
                        onClick = {
                            val link = P2pUrl.format(draft)
                            copyToClipboard(context, "p2p link", link)
                            Toast.makeText(context, "已复制 p2p:// 链接", Toast.LENGTH_SHORT).show()
                        },
                    ) { Text("复制分享链接") }
                }
                if (urlError.isNotEmpty()) {
                    Text(urlError, style = MaterialTheme.typography.bodySmall, color = MaterialTheme.colorScheme.error)
                }

                HorizontalDivider(Modifier.padding(vertical = 2.dp))

                TextField(
                    label = "服务器地址（host:port）",
                    value = draft.serverAddr,
                    placeholder = "例如 192.168.1.100:8080",
                    onChange = { draft = draft.copy(serverAddr = it.trim()) },
                )
                TextField(
                    label = "房间",
                    value = draft.room,
                    placeholder = "同一房间才能互通",
                    onChange = { draft = draft.copy(room = it.trim()) },
                )
                TextField(
                    label = "房间密钥（可选）",
                    value = draft.token,
                    onChange = { draft = draft.copy(token = it.trim()) },
                )
                TextField(
                    label = "用户名（服务器按用户鉴权时）",
                    value = draft.authUser,
                    onChange = { draft = draft.copy(authUser = it.trim()) },
                )
                TextField(
                    label = "密码 / 密钥",
                    value = draft.authSecret,
                    onChange = { draft = draft.copy(authSecret = it.trim()) },
                )
                TextField(
                    label = "扩展 STUN 服务器（可选，逗号分隔）",
                    value = draft.stunList,
                    placeholder = "留空则使用信令下发与内置多 STUN",
                    onChange = { draft = draft.copy(stunList = it.trim()) },
                )

                Row(verticalAlignment = Alignment.CenterVertically) {
                    OutlinedTextField(
                        value = profileName,
                        onValueChange = { profileName = it },
                        label = { Text("方案名（可选）") },
                        placeholder = { Text("例如 公司/测试房") },
                        singleLine = true,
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

                Spacer(Modifier.height(4.dp))

                Text(
                    text = "纯直连打洞模式（自动启用多 STUN / IPv6 / UPnP）",
                    style = MaterialTheme.typography.bodySmall,
                    color = MaterialTheme.colorScheme.onSurfaceVariant,
                )

                BatteryRow()

                ToggleRow(
                    label = "切网自动重连",
                    support = "Wi-Fi 与移动数据切换时自动重建会话与底层网络",
                    checked = draft.autoReconnectOnNetworkChange,
                    onChange = { draft = draft.copy(autoReconnectOnNetworkChange = it) },
                )

                ToggleRow(
                    label = "详细打洞日志",
                    support = "把探测、候选地址、握手过程写进日志页",
                    checked = draft.debug,
                    onChange = { draft = draft.copy(debug = it) },
                )

                TextButton(onClick = { showAdvanced = !showAdvanced }) {
                    Text(if (showAdvanced) "收起高级 / TLS 选项" else "展开高级 / TLS 选项")
                }

                if (showAdvanced) {
                    ToggleRow(
                        label = "信令 TLS 加密",
                        support = "对应桌面 CLI 的 ?tls=1 参数",
                        checked = draft.tls,
                        onChange = { draft = draft.copy(tls = it) },
                    )
                    if (draft.tls) {
                        TextField(
                            label = "TLS 服务器域名（可选 SNI）",
                            value = draft.tlsServerName,
                            placeholder = "留空则按服务器地址校验",
                            onChange = { draft = draft.copy(tlsServerName = it.trim()) },
                        )
                        ToggleRow(
                            label = "跳过证书校验",
                            support = "仅用于自签名证书内网测试",
                            checked = draft.tlsInsecureSkipVerify,
                            onChange = { draft = draft.copy(tlsInsecureSkipVerify = it) },
                        )
                    }
                    TextField(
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
                    ToggleRow(
                        label = "旧版 mesh 数据面",
                        support = "A/B 对照：回到逐包转发，用于比较隧道性能",
                        checked = draft.legacyMesh,
                        onChange = { draft = draft.copy(legacyMesh = it) },
                    )
                }
            }
        },
    )
}

@Composable
private fun TextField(
    label: String,
    value: String,
    onChange: (String) -> Unit,
    placeholder: String = "",
    isNumeric: Boolean = false,
) {
    OutlinedTextField(
        value = value,
        onValueChange = onChange,
        label = { Text(label) },
        placeholder = { if (placeholder.isNotEmpty()) Text(placeholder) },
        singleLine = true,
        keyboardOptions = KeyboardOptions(
            autoCorrect = false,
            keyboardType = when {
                isNumeric -> KeyboardType.Number
                label.contains("地址") -> KeyboardType.Uri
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
        modifier = Modifier.fillMaxWidth(),
        verticalAlignment = Alignment.CenterVertically,
    ) {
        Column(Modifier.weight(1f)) {
            Text(label, style = MaterialTheme.typography.bodyLarge)
            Text(
                text = support,
                style = MaterialTheme.typography.bodySmall,
                color = MaterialTheme.colorScheme.onSurfaceVariant,
            )
        }
        Switch(checked = checked, onCheckedChange = onChange)
    }
}

/**
 * 「忽略电池优化」入口。
 */
@Composable
private fun BatteryRow() {
    val context = LocalContext.current
    var ignoring by remember { mutableStateOf(ignoringBatteryOptimizations(context)) }

    Row(
        modifier = Modifier.fillMaxWidth(),
        verticalAlignment = Alignment.CenterVertically,
    ) {
        Column(Modifier.weight(1f)) {
            Text("忽略电池优化", style = MaterialTheme.typography.bodyLarge)
            Text(
                text = if (ignoring) "已加入白名单：灭屏后打洞与保活不受系统冻结"
                else "未加入：灭屏后系统可能冻结收发，重连会显著变慢",
                style = MaterialTheme.typography.bodySmall,
                color = MaterialTheme.colorScheme.onSurfaceVariant,
            )
        }
        if (!ignoring) {
            TextButton(onClick = {
                requestIgnoringBatteryOptimizations(context)
                ignoring = ignoringBatteryOptimizations(context)
            }) { Text("去设置") }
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
