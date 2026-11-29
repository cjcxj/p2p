package com.example.p2pdemo

import android.app.Notification
import android.app.NotificationChannel
import android.app.NotificationManager
import android.app.PendingIntent
import android.content.Context
import android.content.Intent
import android.content.pm.ServiceInfo
import android.net.ConnectivityManager
import android.net.Network
import android.net.NetworkCapabilities
import android.net.VpnService
import android.os.Build
import android.os.ParcelFileDescriptor
import android.util.Log

/**
 * 虚拟网卡的宿主。
 *
 * 这个服务只负责 Android VPN 系统能力——把 UDP socket 摘出隧道、用 [Builder]
 * 造一个 tun 描述符并维护底层物理网络列表——会话与灭屏保活（WakeLock）已独立
 * 交由 [MeshSessionService] 管理，因此关掉虚拟网卡开关不会打断房间会话或灭屏保活。
 */
class MeshVpnService : VpnService(), VpnCapability {

    override fun onCreate() {
        super.onCreate()
        VpnBridge.register(this)
    }

    override fun onStartCommand(intent: Intent?, flags: Int, startId: Int): Int {
        if (!bringUpForeground()) {
            stopSelf()
            return START_NOT_STICKY
        }
        return when (intent?.action) {
            ACTION_STOP -> {
                log("收到关闭虚拟网卡请求")
                meshController(this).setTunnel(false)
                stopSelf()
                START_NOT_STICKY
            }
            ACTION_START -> {
                // 只允许恢复"用户本来就该在房间里"的会话，绝不在这里新建一条。
                meshController(this).restoreIfWanted()
                START_NOT_STICKY
            }
            else -> {
                stopSelf()
                START_NOT_STICKY
            }
        }
    }

    override fun onDestroy() {
        VpnBridge.unregister(this)
        // 进程还在，会话可以留着；但描述符随服务销毁失效，必须先把隧道状态归零。
        runCatching { meshController(this).onVpnRevoked() }
        log("VPN 服务已停止")
        super.onDestroy()
    }

    /** 用户在系统里断开 VPN 时走这里，不会走 ACTION_STOP，状态必须归零。 */
    override fun onRevoke() {
        log("VPN 被系统断开，虚拟网卡已关闭（房间会话保持）")
        runCatching { meshController(this).onVpnRevoked() }
        stopSelf()
        super.onRevoke()
    }

    // ---------- VpnCapability ----------

    override fun protectSocket(fd: Long): Boolean = protect(fd.toInt())

    override fun createTun(vip: String, subnet: String): ParcelFileDescriptor? {
        val network = subnet.substringBefore('/')
        val prefix = subnet.substringAfter('/', DEFAULT_PREFIX.toString())
            .toIntOrNull()
            ?.coerceIn(0, 32)
            ?: DEFAULT_PREFIX

        val builder = Builder()
            .setSession("p2p-mesh")
            .setMtu(VpnBridge.MTU)
            .addAddress(vip, prefix)
            .addRoute(network, prefix)

        bindUnderlyingNetworks(builder)

        return try {
            builder.establish()
        } catch (e: Exception) {
            log("建立 VPN 接口异常: ${e.message}")
            null
        }
    }

    override fun refreshUnderlyingNetworks() {
        if (Build.VERSION.SDK_INT < Build.VERSION_CODES.Q) return
        val physical = physicalNetworks()
        runCatching {
            setUnderlyingNetworks(if (physical.isEmpty()) null else physical)
        }.onSuccess {
            log("已刷新 VPN 底层物理网络（${physical.size} 个）")
        }.onFailure { e ->
            log("刷新 VPN 底层网络失败: ${e.message}")
        }
    }

    // ---------- 辅助 ----------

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
            log("VPN 前台服务启动失败: ${e.message}")
            false
        }
    }

    /**
     * 只绑定非 VPN 的底层物理网络，否则 Wi-Fi/蜂窝切换时 VPN 可能把自己当成底层网络。
     */
    private fun physicalNetworks(): Array<Network> {
        val cm = getSystemService(Context.CONNECTIVITY_SERVICE) as ConnectivityManager
        return cm.allNetworks.filter { net ->
            val caps = cm.getNetworkCapabilities(net)
            caps != null &&
                caps.hasCapability(NetworkCapabilities.NET_CAPABILITY_INTERNET) &&
                !caps.hasTransport(NetworkCapabilities.TRANSPORT_VPN)
        }.toTypedArray()
    }

    /**
     * 不绑底层网络时，默认路由会被 VPN 接管，打洞用的 UDP socket 若没 protect 成功
     * 就彻底出不去。绑上物理网络后，被 protect 的 socket 仍能正常直达公网。
     */
    private fun bindUnderlyingNetworks(builder: Builder) {
        if (Build.VERSION.SDK_INT < Build.VERSION_CODES.Q) return
        try {
            val networks = physicalNetworks()
            if (networks.isNotEmpty()) {
                builder.setUnderlyingNetworks(networks)
                log("底层物理网络已绑定（${networks.size} 个）")
            } else {
                log("警告：未获取到可用底层网络，VPN 路由可能不生效")
            }
        } catch (e: Exception) {
            log("绑定底层网络失败: ${e.message}")
        }
    }

    private fun buildNotification(): Notification {
        if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.O) {
            val manager = getSystemService(Context.NOTIFICATION_SERVICE) as NotificationManager
            manager.createNotificationChannel(
                NotificationChannel(CHANNEL_ID, "P2P 虚拟网卡", NotificationManager.IMPORTANCE_LOW)
            )
        }
        val contentIntent = PendingIntent.getActivity(
            this, 0, Intent(this, MainActivity::class.java), PendingIntent.FLAG_IMMUTABLE
        )
        val stopIntent = PendingIntent.getService(
            this,
            1,
            Intent(this, MeshVpnService::class.java).setAction(ACTION_STOP),
            PendingIntent.FLAG_IMMUTABLE,
        )
        val builder = if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.O) {
            Notification.Builder(this, CHANNEL_ID)
        } else {
            @Suppress("DEPRECATION")
            Notification.Builder(this)
        }
        return builder
            .setContentTitle("P2P 虚拟网卡")
            .setContentText("WireGuard TUN 隧道托管中")
            .setSmallIcon(android.R.drawable.ic_menu_compass)
            .setOngoing(true)
            .setOnlyAlertOnce(true)
            .setContentIntent(contentIntent)
            .addAction(0, "关闭网卡", stopIntent)
            .build()
    }

    private fun log(message: String) {
        Log.i(TAG, message)
        runCatching { meshController(this).appendExternalLog(message) }
    }

    companion object {
        const val ACTION_START = "com.example.p2pdemo.VPN_START"
        const val ACTION_STOP = "com.example.p2pdemo.VPN_STOP"

        private const val TAG = "MeshVpn"
        private const val NOTIFICATION_ID = 1001
        private const val CHANNEL_ID = "p2p-vpn"
        private const val DEFAULT_PREFIX = 24

        fun start(context: Context) {
            val intent = Intent(context, MeshVpnService::class.java).setAction(ACTION_START)
            try {
                if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.O) {
                    context.startForegroundService(intent)
                } else {
                    context.startService(intent)
                }
            } catch (e: Exception) {
                Log.e(TAG, "启动 VPN 服务失败: ${e.message}")
            }
        }

        fun stop(context: Context) {
            runCatching { context.stopService(Intent(context, MeshVpnService::class.java)) }
        }
    }
}
