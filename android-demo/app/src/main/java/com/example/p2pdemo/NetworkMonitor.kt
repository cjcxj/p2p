package com.example.p2pdemo

import android.content.Context
import android.net.ConnectivityManager
import android.net.Network
import android.net.NetworkCapabilities

/**
 * 只回答一个问题：**我们发包走的那张网卡换了没有**。
 *
 * 用的是官方为这个问题准备的 [ConnectivityManager.registerDefaultNetworkCallback]
 * （API 24+，本工程 minSdk 24）：它只报应用默认网络的变化。上一版用的是
 * `registerNetworkCallback(request, …)`，那会把**所有**满足条件的网络都推过来，于是
 * 得自己从「以太网 > Wi-Fi > 移动数据」里猜哪张算主网卡——灭屏省电让 Wi-Fi 的
 * NetworkAgent 闪断一次，猜出来的标签就翻两次，好好跑着的会话被当成"切网"拆掉重连。
 *
 * 自己的 VPN 会被算进默认网络，而 `protect()` 过的套接字并不走它，所以 VPN 的上上下下
 * 一律忽略，只跟踪非 VPN 的那张承载网卡。认不出确切是哪张时宁可报错也不猜——猜错的后果
 * 现在也很轻：控制器收到变化只做一次重通告，不拆链。
 */
class NetworkMonitor(
    context: Context,
    private val onTransportChanged: (prev: String, next: String) -> Unit,
) {
    private val cm = context.applicationContext
        .getSystemService(Context.CONNECTIVITY_SERVICE) as ConnectivityManager

    private val lock = Any()
    private var carriedHandle = NO_NETWORK
    private var lastLabel = ""
    private var registered = false

    private val callback = object : ConnectivityManager.NetworkCallback() {
        override fun onAvailable(network: Network) {
            val label = labelOf(network) ?: return  // 是我们自己的 VPN，不是路径变化
            val prev: String
            val changed: Boolean
            synchronized(lock) {
                prev = lastLabel
                changed = network.networkHandle != carriedHandle
                carriedHandle = network.networkHandle
                lastLabel = label
            }
            if (changed && prev.isNotEmpty()) onTransportChanged(prev, label)
        }

        /** 应用没了默认网络：真断网，或者只是我们的 VPN 把位置占了。 */
        override fun onLost(network: Network) {
            val prev: String
            val next: String
            synchronized(lock) {
                if (network.networkHandle != carriedHandle) return
                val under = firstCarrier()
                carriedHandle = under?.first ?: NO_NETWORK
                next = under?.second ?: OFFLINE
                prev = lastLabel
                lastLabel = next
            }
            if (next != prev) onTransportChanged(prev, next)
        }
    }

    fun start() {
        val boot = firstCarrier()
        synchronized(lock) {
            if (registered) return
            registered = true
            carriedHandle = boot?.first ?: NO_NETWORK
            lastLabel = boot?.second ?: OFFLINE
        }
        runCatching { cm.registerDefaultNetworkCallback(callback) }
    }

    fun stop() {
        val shouldUnregister: Boolean
        synchronized(lock) {
            shouldUnregister = registered
            registered = false
            carriedHandle = NO_NETWORK
        }
        if (shouldUnregister) {
            runCatching { cm.unregisterNetworkCallback(callback) }
        }
    }

    fun currentLabel(): String = synchronized(lock) {
        lastLabel.ifEmpty { OFFLINE }
    }

    /**
     * 当前承载应用流量（除 VPN 外）的那张网络。`activeNetwork` 是我们的 VPN 时它不算
     * 承载者——那些套接字被 protect() 出来了，真正走的是 VPN 底下的某张物理网络。
     */
    private fun firstCarrier(): Pair<Long, String>? {
        val active = runCatching { cm.activeNetwork }.getOrNull()
        active?.let { labelOf(it)?.let { label -> return it.networkHandle to label } }
        return runCatching {
            for (net in cm.allNetworks ?: return@runCatching null) {
                val label = labelOf(net) ?: continue
                return@runCatching net.networkHandle to label
            }
            null
        }.getOrNull()
    }

    private fun labelOf(network: Network): String? {
        val caps = runCatching { cm.getNetworkCapabilities(network) }.getOrNull() ?: return null
        if (caps.hasTransport(NetworkCapabilities.TRANSPORT_VPN)) return null
        if (!caps.hasCapability(NetworkCapabilities.NET_CAPABILITY_INTERNET)) return null
        return when {
            caps.hasTransport(NetworkCapabilities.TRANSPORT_ETHERNET) -> "以太网"
            caps.hasTransport(NetworkCapabilities.TRANSPORT_WIFI) -> "Wi-Fi"
            caps.hasTransport(NetworkCapabilities.TRANSPORT_CELLULAR) -> "移动数据"
            else -> null
        }
    }

    companion object {
        const val OFFLINE = "离线"
        private const val NO_NETWORK = -1L
    }
}
