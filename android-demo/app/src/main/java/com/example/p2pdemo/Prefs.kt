package com.example.p2pdemo

import android.content.Context
import org.json.JSONArray
import org.json.JSONObject
import java.util.UUID

/** 连接参数与房间预设持久化：只有一份读写逻辑，UI 和服务都从这里取。 */
object Prefs {

    private const val NAME = "mesh_prefs"

    private const val KEY_SERVER = "server"
    private const val KEY_ROOM = "room"
    private const val KEY_TOKEN = "token"
    private const val KEY_USER = "user"
    private const val KEY_SECRET = "secret"
    private const val KEY_STUN_LIST = "stun_list"
    private const val KEY_TLS = "tls"
    private const val KEY_TLS_NAME = "tls_name"
    private const val KEY_TLS_INSECURE = "tls_insecure"
    private const val KEY_ESCALATE_MS = "escalate_ms"
    private const val KEY_AUTO_RECONNECT = "auto_reconnect"
    private const val KEY_DEBUG = "debug"
    private const val KEY_PLAINTEXT = "plaintext"
    private const val KEY_TARGET = "target_ip"
    private const val KEY_DEVICE_ID = "device_id"
    private const val KEY_DEVICE_NAME = "device_name"
    private const val KEY_FIXED_IP = "fixed_ip"
    private const val KEY_PROFILES = "profiles_json"

    /**
     * 本机在房间里的身份，首次使用时生成并永久保存。服务器按它保证「一台设备只
     * 占一个成员、一个虚拟 IP」：切网重连、甚至进程被杀后重启，都会顶掉自己那条
     * 旧连接而不是留下一个没人认领的幻影成员。
     */
    fun deviceId(context: Context): String {
        val p = context.getSharedPreferences(NAME, Context.MODE_PRIVATE)
        p.getString(KEY_DEVICE_ID, null)?.takeIf { it.isNotEmpty() }?.let { return it }
        val fresh = UUID.randomUUID().toString()
        p.edit().putString(KEY_DEVICE_ID, fresh).apply()
        return fresh
    }

    /**
     * 房间成员看到的名称：用户填过就用用户的，否则用手机型号。空/纯空白一律
     * 视为「没填」，避免房间里出现一个没有名字的成员。
     */
    fun deviceName(context: Context): String {
        val custom = context.getSharedPreferences(NAME, Context.MODE_PRIVATE)
            .getString(KEY_DEVICE_NAME, "").orEmpty().trim()
        if (custom.isNotEmpty()) return custom
        return android.os.Build.MODEL?.trim().orEmpty().ifEmpty { "Android" }
    }

    fun load(context: Context): ConnConfig {
        val p = context.getSharedPreferences(NAME, Context.MODE_PRIVATE)
        return ConnConfig(
            serverAddr = p.getString(KEY_SERVER, "").orEmpty().trim(),
            room = p.getString(KEY_ROOM, DEFAULT_ROOM).orEmpty().trim(),
            token = p.getString(KEY_TOKEN, "").orEmpty().trim(),
            authUser = p.getString(KEY_USER, "").orEmpty().trim(),
            authSecret = p.getString(KEY_SECRET, "").orEmpty().trim(),
            stunList = p.getString(KEY_STUN_LIST, "").orEmpty().trim(),
            tls = p.getBoolean(KEY_TLS, false),
            tlsServerName = p.getString(KEY_TLS_NAME, "").orEmpty().trim(),
            tlsInsecureSkipVerify = p.getBoolean(KEY_TLS_INSECURE, false),
            escalateAfterMs = p.getInt(KEY_ESCALATE_MS, 2000),
            autoReconnectOnNetworkChange = p.getBoolean(KEY_AUTO_RECONNECT, true),
            debug = p.getBoolean(KEY_DEBUG, true),
            plaintext = p.getBoolean(KEY_PLAINTEXT, false),
            deviceName = p.getString(KEY_DEVICE_NAME, "").orEmpty().trim(),
            fixedIp = p.getString(KEY_FIXED_IP, "").orEmpty().trim(),
        )
    }

    fun save(context: Context, cfg: ConnConfig) {
        context.getSharedPreferences(NAME, Context.MODE_PRIVATE).edit()
            .putString(KEY_SERVER, cfg.serverAddr.trim())
            .putString(KEY_ROOM, cfg.room.trim())
            .putString(KEY_TOKEN, cfg.token.trim())
            .putString(KEY_USER, cfg.authUser.trim())
            .putString(KEY_SECRET, cfg.authSecret.trim())
            .putString(KEY_STUN_LIST, cfg.stunList.trim())
            .putBoolean(KEY_TLS, cfg.tls)
            .putString(KEY_TLS_NAME, cfg.tlsServerName.trim())
            .putBoolean(KEY_TLS_INSECURE, cfg.tlsInsecureSkipVerify)
            .putInt(KEY_ESCALATE_MS, cfg.escalateAfterMs.coerceIn(500, 30_000))
            .putBoolean(KEY_AUTO_RECONNECT, cfg.autoReconnectOnNetworkChange)
            .putBoolean(KEY_DEBUG, cfg.debug)
            .putBoolean(KEY_PLAINTEXT, cfg.plaintext)
            .putString(KEY_DEVICE_NAME, cfg.deviceName.trim())
            .putString(KEY_FIXED_IP, cfg.fixedIp.trim())
            .apply()
    }

    fun loadTarget(context: Context): String =
        context.getSharedPreferences(NAME, Context.MODE_PRIVATE)
            .getString(KEY_TARGET, "").orEmpty()

    fun saveTarget(context: Context, ip: String) {
        context.getSharedPreferences(NAME, Context.MODE_PRIVATE)
            .edit().putString(KEY_TARGET, ip).apply()
    }

    fun loadProfiles(context: Context): List<ConnProfile> {
        val raw = context.getSharedPreferences(NAME, Context.MODE_PRIVATE)
            .getString(KEY_PROFILES, "").orEmpty()
        if (raw.isBlank()) return emptyList()
        return runCatching {
            val arr = JSONArray(raw)
            buildList(arr.length()) {
                for (i in 0 until arr.length()) {
                    val item = arr.optJSONObject(i) ?: continue
                    val cfgObj = item.optJSONObject("config") ?: continue
                    add(
                        ConnProfile(
                            id = item.optString("id"),
                            name = item.optString("name"),
                            config = ConnConfig(
                                serverAddr = cfgObj.optString("server"),
                                room = cfgObj.optString("room", DEFAULT_ROOM),
                                token = cfgObj.optString("token"),
                                authUser = cfgObj.optString("user"),
                                authSecret = cfgObj.optString("secret"),
                                stunList = cfgObj.optString("stun"),
                                tls = cfgObj.optBoolean("tls", false),
                                tlsServerName = cfgObj.optString("tlsName"),
                                tlsInsecureSkipVerify = cfgObj.optBoolean("tlsInsecure", false),
                                escalateAfterMs = cfgObj.optInt("escalateMs", 2000),
                                autoReconnectOnNetworkChange = cfgObj.optBoolean("autoReconnect", true),
                                debug = cfgObj.optBoolean("debug", true),
                                plaintext = cfgObj.optBoolean("plaintext", false),
                            ),
                        )
                    )
                }
            }
        }.getOrDefault(emptyList())
    }

    fun saveProfiles(context: Context, profiles: List<ConnProfile>) {
        val arr = JSONArray()
        for (p in profiles) {
            val c = p.config
            val cfgObj = JSONObject()
                .put("server", c.serverAddr)
                .put("room", c.room)
                .put("token", c.token)
                .put("user", c.authUser)
                .put("secret", c.authSecret)
                .put("stun", c.stunList)
                .put("tls", c.tls)
                .put("tlsName", c.tlsServerName)
                .put("tlsInsecure", c.tlsInsecureSkipVerify)
                .put("escalateMs", c.escalateAfterMs)
                .put("autoReconnect", c.autoReconnectOnNetworkChange)
                .put("debug", c.debug)
                .put("plaintext", c.plaintext)
            arr.put(
                JSONObject()
                    .put("id", p.id)
                    .put("name", p.name)
                    .put("config", cfgObj)
            )
        }
        context.getSharedPreferences(NAME, Context.MODE_PRIVATE)
            .edit().putString(KEY_PROFILES, arr.toString()).apply()
    }

    const val DEFAULT_ROOM = "demo"
}
