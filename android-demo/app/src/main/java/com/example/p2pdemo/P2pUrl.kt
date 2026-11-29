package com.example.p2pdemo

import java.net.URI
import java.net.URLDecoder
import java.net.URLEncoder
import java.nio.charset.StandardCharsets

/**
 * 与桌面 CLI (`cmd/internal/cli/client.go`) 兼容的 `p2p://` 链接编解码器。
 *
 * 格式：
 *   `p2p://[user:secret@|secret@]host[:port]/room[?token=...&tls=1&stun=a:3478,b:3478&insecure=1&tls_name=...]`
 *
 * 保持纯 Kotlin/JDK 实现（不依赖 android.*），便于离线复用和逻辑校验。
 */
object P2pUrl {

    private const val DEFAULT_PORT = 8080

    fun parse(rawInput: String, base: ConnConfig = ConnConfig()): Result<ConnConfig> {
        val raw = rawInput.trim()
        if (raw.isEmpty()) {
            return Result.failure(IllegalArgumentException("链接不能为空"))
        }
        if (!raw.startsWith("p2p://", ignoreCase = true)) {
            return Result.failure(IllegalArgumentException("链接必须以 p2p:// 开头"))
        }
        val uri = try {
            URI(raw)
        } catch (e: Exception) {
            return Result.failure(IllegalArgumentException("链接格式无效：${e.message}"))
        }
        val host = uri.host?.trim().orEmpty()
        if (host.isEmpty()) {
            return Result.failure(IllegalArgumentException("链接缺少服务器地址"))
        }
        val port = if (uri.port > 0) uri.port else DEFAULT_PORT
        val formattedHost = if (host.contains(':') && !host.startsWith("[")) "[$host]" else host
        val serverAddr = "$formattedHost:$port"

        val pathRoom = uri.rawPath.orEmpty().trim('/').let(::decode)

        var room = pathRoom.ifEmpty { base.room }
        var authUser = base.authUser
        var authSecret = base.authSecret

        val rawUserInfo = uri.rawUserInfo.orEmpty()
        if (rawUserInfo.isNotEmpty()) {
            val colon = rawUserInfo.indexOf(':')
            if (colon >= 0) {
                val u = decode(rawUserInfo.substring(0, colon))
                val p = decode(rawUserInfo.substring(colon + 1))
                if (u.isNotEmpty()) authUser = u
                if (p.isNotEmpty()) authSecret = p
            } else {
                val single = decode(rawUserInfo)
                if (single.isNotEmpty()) {
                    if (pathRoom.isEmpty()) {
                        room = single
                    } else {
                        authSecret = single
                    }
                }
            }
        }

        val query = parseQuery(uri.rawQuery.orEmpty())
        val token = query["token"] ?: base.token
        val stunList = query["stun"] ?: base.stunList
        val tls = query["tls"]?.let(::isTruthy) ?: base.tls
        val tlsInsecure = query["insecure"]?.let(::isTruthy)
            ?: query["tls_insecure"]?.let(::isTruthy)
            ?: base.tlsInsecureSkipVerify
        val tlsName = query["tls_name"] ?: query["sni"] ?: base.tlsServerName

        if (room.isBlank()) {
            return Result.failure(IllegalArgumentException("链接缺少房间名（例如 p2p://$serverAddr/demo）"))
        }

        return Result.success(
            base.copy(
                serverAddr = serverAddr,
                room = room,
                token = token.trim(),
                authUser = authUser.trim(),
                authSecret = authSecret.trim(),
                stunList = stunList.trim(),
                tls = tls,
                tlsServerName = tlsName.trim(),
                tlsInsecureSkipVerify = tlsInsecure,
            )
        )
    }

    fun format(cfg: ConnConfig): String {
        if (!cfg.isValid) return ""
        val authPart = when {
            cfg.authUser.isNotBlank() && cfg.authSecret.isNotBlank() ->
                "${encode(cfg.authUser)}:${encode(cfg.authSecret)}@"
            cfg.authSecret.isNotBlank() -> "${encode(cfg.authSecret)}@"
            else -> ""
        }
        val params = buildList {
            if (cfg.token.isNotBlank()) add("token=${encode(cfg.token)}")
            if (cfg.tls) add("tls=1")
            if (cfg.tlsServerName.isNotBlank()) add("tls_name=${encode(cfg.tlsServerName)}")
            if (cfg.tlsInsecureSkipVerify) add("insecure=1")
            if (cfg.stunList.isNotBlank()) add("stun=${encode(cfg.stunList)}")
        }
        val querySuffix = if (params.isEmpty()) "" else "?" + params.joinToString("&")
        return "p2p://$authPart${cfg.serverAddr.trim()}/${encode(cfg.room.trim())}$querySuffix"
    }

    private fun parseQuery(rawQuery: String): Map<String, String> {
        if (rawQuery.isEmpty()) return emptyMap()
        val map = LinkedHashMap<String, String>()
        for (pair in rawQuery.split('&')) {
            if (pair.isEmpty()) continue
            val idx = pair.indexOf('=')
            val key = decode(if (idx >= 0) pair.substring(0, idx) else pair)
            val value = if (idx >= 0) decode(pair.substring(idx + 1)) else ""
            if (key.isNotEmpty()) map[key] = value
        }
        return map
    }

    private fun isTruthy(v: String): Boolean =
        v == "1" || v.equals("true", ignoreCase = true) || v.equals("yes", ignoreCase = true)

    private fun decode(s: String): String =
        URLDecoder.decode(s, StandardCharsets.UTF_8.name())

    private fun encode(s: String): String =
        URLEncoder.encode(s, StandardCharsets.UTF_8.name()).replace("+", "%20")
}
