package com.example.p2pdemo

import android.content.Context
import android.net.ConnectivityManager
import android.net.Network
import android.net.NetworkCapabilities
import android.net.NetworkRequest

/**
 * 监听物理网络切换（Wi-Fi <-> 移动数据 / 断网恢复）。
 *
 * 只订阅带 [NetworkCapabilities.NET_CAPABILITY_NOT_VPN] 的网络，避免本应用开启
 * [MeshVpnService] 建立虚拟网卡时触发自激通知。
 */
class NetworkMonitor(
    context: Context,
    private val onTransportChanged: (prev: String, next: String) -> Unit,
) {
    private val cm = context.applicationContext
        .getSystemService(Context.CONNECTIVITY_SERVICE) as ConnectivityManager

    private val lock = Any()
    private val transports = LinkedHashMap<Long, String>()
    private var registered = false
    private var lastLabel: String = readCurrentLabel()

    private val callback = object : ConnectivityManager.NetworkCallback() {
        override fun onAvailable(network: Network) {
            updateNetwork(network, cm.getNetworkCapabilities(network))
        }

        override fun onCapabilitiesChanged(network: Network, caps: NetworkCapabilities) {
            updateNetwork(network, caps)
        }

        override fun onLost(network: Network) {
            val transition: Pair<String, String>?
            synchronized(lock) {
                transports.remove(network.networkHandle)
                transition = computeTransitionLocked()
            }
            if (transition != null) {
                onTransportChanged(transition.first, transition.second)
            }
        }
    }

    fun start() {
        synchronized(lock) {
            if (registered) return
            registered = true
            lastLabel = readCurrentLabel()
        }
        val request = NetworkRequest.Builder()
            .addCapability(NetworkCapabilities.NET_CAPABILITY_INTERNET)
            .addCapability(NetworkCapabilities.NET_CAPABILITY_NOT_VPN)
            .build()
        runCatching { cm.registerNetworkCallback(request, callback) }
    }

    fun stop() {
        val shouldUnregister: Boolean
        synchronized(lock) {
            shouldUnregister = registered
            registered = false
            transports.clear()
        }
        if (shouldUnregister) {
            runCatching { cm.unregisterNetworkCallback(callback) }
        }
    }

    fun currentLabel(): String = synchronized(lock) {
        pickPrimaryLabelLocked() ?: readCurrentLabel()
    }

    private fun updateNetwork(network: Network, caps: NetworkCapabilities?) {
        if (caps == null) return
        if (caps.hasTransport(NetworkCapabilities.TRANSPORT_VPN)) return
        val label = labelOf(caps) ?: return
        val transition: Pair<String, String>?
        synchronized(lock) {
            transports[network.networkHandle] = label
            transition = computeTransitionLocked()
        }
        if (transition != null) {
            onTransportChanged(transition.first, transition.second)
        }
    }

    private fun computeTransitionLocked(): Pair<String, String>? {
        val next = pickPrimaryLabelLocked() ?: "离线"
        val prev = lastLabel
        if (next == prev) return null
        lastLabel = next
        return prev to next
    }

    private fun pickPrimaryLabelLocked(): String? {
        if (transports.isEmpty()) return null
        val values = transports.values
        return when {
            "以太网" in values -> "以太网"
            "Wi-Fi" in values -> "Wi-Fi"
            "移动数据" in values -> "移动数据"
            else -> values.firstOrNull()
        }
    }

    private fun readCurrentLabel(): String {
        return runCatching {
            for (net in cm.allNetworks) {
                val caps = cm.getNetworkCapabilities(net) ?: continue
                if (caps.hasTransport(NetworkCapabilities.TRANSPORT_VPN)) continue
                if (!caps.hasCapability(NetworkCapabilities.NET_CAPABILITY_INTERNET)) continue
                labelOf(caps)?.let { return@runCatching it }
            }
            "离线"
        }.getOrDefault("未知")
    }

    private fun labelOf(caps: NetworkCapabilities): String? = when {
        caps.hasTransport(NetworkCapabilities.TRANSPORT_ETHERNET) -> "以太网"
        caps.hasTransport(NetworkCapabilities.TRANSPORT_WIFI) -> "Wi-Fi"
        caps.hasTransport(NetworkCapabilities.TRANSPORT_CELLULAR) -> "移动数据"
        else -> null
    }
}
