package com.example.p2pdemo

import android.app.Notification
import android.app.NotificationChannel
import android.app.NotificationManager
import android.app.PendingIntent
import android.app.Service
import android.content.Context
import android.content.Intent
import android.content.pm.ServiceInfo
import android.os.Build
import android.os.IBinder
import android.os.PowerManager
import android.util.Log

/**
 * 与 VPN 无关的会话保活前台服务。
 *
 * 解决了原先锁和前台服务都挂在 [MeshVpnService] 上的两个缺口：
 * 1. 只进房、不开虚拟网卡的纯会话/消息模式下，原先没有前台服务也没有唤醒锁，灭屏后 CPU 立刻休眠；
 * 2. 开房后再把虚拟网卡关掉时，原先会 stopVpnService 并一起放掉锁，导致房间会话断连。
 *
 * 现在由本服务严格跟随「房间会话」生命周期持有 [PowerManager.PARTIAL_WAKE_LOCK]，
 * 离开房间或从通知栏点击断开时再统一释放。
 */
class MeshSessionService : Service() {

    private var wakeLock: PowerManager.WakeLock? = null

    override fun onBind(intent: Intent?): IBinder? = null

    override fun onStartCommand(intent: Intent?, flags: Int, startId: Int): Int {
        if (!bringUpForeground()) {
            stopSelf()
            return START_NOT_STICKY
        }
        when (intent?.action) {
            ACTION_DISCONNECT -> {
                log("通知栏触发离开房间，准备释放会话与唤醒锁")
                meshController(this).disconnect()
                releaseWakeLock()
                stopSelf()
                return START_NOT_STICKY
            }
            ACTION_UPDATE_STATUS -> {
                // 前台通知已在 bringUpForeground 中用最新 state 刷新。
                if (!meshController(this).state.value.hasSession) {
                    releaseWakeLock()
                    stopSelf()
                    return START_NOT_STICKY
                }
            }
            ACTION_START_SESSION -> {
                acquireWakeLock()
            }
            else -> {
                // 系统把服务拉起来时 intent 是 null（进程被杀后的重启）。用户没有说要
                // 离开，就把会话接回来：会话属于服务，不该跟 Activity 或进程的生死走。
                val ctl = meshController(this)
                if (Prefs.sessionWanted(this)) {
                    ctl.restoreIfWanted()
                }
                if (!ctl.state.value.hasSession) {
                    releaseWakeLock()
                    stopSelf()
                    return START_NOT_STICKY
                }
            }
        }
        return START_STICKY
    }

    override fun onDestroy() {
        releaseWakeLock()
        runCatching { meshController(this).setWakeLockHeld(false) }
        log("会话保活服务已停止")
        super.onDestroy()
    }

    private fun acquireWakeLock() {
        if (wakeLock?.isHeld == true) {
            runCatching { meshController(this).setWakeLockHeld(true) }
            return
        }
        val pm = getSystemService(Context.POWER_SERVICE) as PowerManager
        wakeLock = pm.newWakeLock(PowerManager.PARTIAL_WAKE_LOCK, WAKE_LOCK_TAG).apply {
            setReferenceCounted(false)
            // 12 小时兜底上限：正常由 disconnect() / onDestroy() 释放，仅防异常漏放。
            acquire(MAX_WAKE_MS)
        }
        runCatching { meshController(this).setWakeLockHeld(true) }
        log("已持有会话级部分唤醒锁（纯会话与灭屏保活已生效）")
    }

    private fun releaseWakeLock() {
        wakeLock?.takeIf { it.isHeld }?.release()
        wakeLock = null
        runCatching { meshController(this).setWakeLockHeld(false) }
    }

    private fun bringUpForeground(): Boolean {
        return try {
            val notification = buildNotification()
            if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.UPSIDE_DOWN_CAKE) {
                startForeground(
                    NOTIFICATION_ID,
                    notification,
                    ServiceInfo.FOREGROUND_SERVICE_TYPE_SPECIAL_USE,
                )
            } else {
                startForeground(NOTIFICATION_ID, notification)
            }
            true
        } catch (e: Exception) {
            log("会话前台服务启动失败: ${e.message}")
            false
        }
    }

    private fun buildNotification(): Notification {
        if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.O) {
            val manager = getSystemService(Context.NOTIFICATION_SERVICE) as NotificationManager
            manager.createNotificationChannel(
                NotificationChannel(CHANNEL_ID, "P2P 会话保活", NotificationManager.IMPORTANCE_LOW)
            )
        }
        val st = runCatching { meshController(this).state.value }.getOrNull()
        // 显示**实际加入**的房间；config.room 只是下次接入的草稿。
        val room = st?.joinedRoom?.takeIf { it.isNotEmpty() }
            ?: st?.config?.room?.ifEmpty { "—" } ?: "—"
        val ipPart = st?.localIp?.takeIf { it.isNotEmpty() }?.let { " · $it" } ?: ""
        val modePart = when (st?.tunnel) {
            TunnelPhase.On -> "虚拟网卡运行中 · 直连 ${st.directPeers}/${st.peers.size}"
            TunnelPhase.Starting -> "虚拟网卡启动中…"
            else -> "纯会话保活中（直连 ${st?.directPeers ?: 0}/${st?.peers?.size ?: 0}）"
        }

        val contentIntent = PendingIntent.getActivity(
            this, 0, Intent(this, MainActivity::class.java), PendingIntent.FLAG_IMMUTABLE
        )
        val disconnectIntent = PendingIntent.getService(
            this,
            2,
            Intent(this, MeshSessionService::class.java).setAction(ACTION_DISCONNECT),
            PendingIntent.FLAG_IMMUTABLE,
        )
        val builder = if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.O) {
            Notification.Builder(this, CHANNEL_ID)
        } else {
            @Suppress("DEPRECATION")
            Notification.Builder(this)
        }
        return builder
            .setContentTitle("P2P 组网 · 房间 $room$ipPart")
            .setContentText(modePart)
            .setSmallIcon(android.R.drawable.ic_menu_compass)
            .setOngoing(true)
            .setOnlyAlertOnce(true)
            .setContentIntent(contentIntent)
            .addAction(0, "离开房间", disconnectIntent)
            .build()
    }

    private fun log(message: String) {
        Log.i(TAG, message)
        runCatching { meshController(this).appendExternalLog(message) }
    }

    companion object {
        const val ACTION_START_SESSION = "com.example.p2pdemo.SESSION_START"
        const val ACTION_UPDATE_STATUS = "com.example.p2pdemo.SESSION_UPDATE"
        const val ACTION_DISCONNECT = "com.example.p2pdemo.SESSION_DISCONNECT"

        private const val TAG = "MeshSessionSvc"
        private const val NOTIFICATION_ID = 1002
        private const val CHANNEL_ID = "p2p-session"
        private const val WAKE_LOCK_TAG = "p2p:mesh-session"
        private const val MAX_WAKE_MS = 12L * 60 * 60 * 1000

        fun start(context: Context) {
            val intent = Intent(context, MeshSessionService::class.java).setAction(ACTION_START_SESSION)
            runCatching {
                if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.O) {
                    context.startForegroundService(intent)
                } else {
                    context.startService(intent)
                }
            }.onFailure { e ->
                Log.e(TAG, "启动会话保活服务失败: ${e.message}")
            }
        }

        fun updateStatus(context: Context) {
            val intent = Intent(context, MeshSessionService::class.java).setAction(ACTION_UPDATE_STATUS)
            runCatching { context.startService(intent) }
        }

        fun stop(context: Context) {
            runCatching { context.stopService(Intent(context, MeshSessionService::class.java)) }
        }
    }
}
