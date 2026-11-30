package com.example.p2pdemo

import android.content.Context
import android.net.ConnectivityManager
import android.net.LinkProperties
import android.net.Network
import android.net.NetworkCapabilities
import android.net.NetworkRequest
import java.net.Inet4Address

/**
 * 物理承载网络监视器（不含我们自己的 VPN）。
 *
 * 必须直接监听带 `NET_CAPABILITY_NOT_VPN` 的物理互联网网卡，而不是只用
 * `registerDefaultNetworkCallback`：开启 VPN 之后，系统的"默认网络"就变成了 `tun0`，
 * Wi-Fi 断开 10 秒再连回来时默认网络仍然是 VPN，default callback 根本不会触发
 * `onAvailable(wifi)`，导致既不刷新 VPN 底层网络，也不通知打洞层重测映射。
 *
 * 同时从 [LinkProperties] 提取物理网卡的 IPv4 地址与掩码传给 Go SDK：Android 11+
 * 限制 `net.Interfaces()`，没有这步同局域网可能拿不到真实掩码或多网卡私网地址。
 */
class NetworkMonitor(
    context: Context,
    private val onPhysicalChanged: (prev: String, next: String, physicalCidrs: String) -> Unit,
) {
    private val cm = context.applicationContext
        .getSystemService(Context.CONNECTIVITY_SERVICE) as ConnectivityManager

    private data class PhysicalNet(
        val handle: Long,
        val label: String,
        val rank: Int,
        val cidrs: String,
    )

    private val lock = Any()
    private val live = LinkedHashMap<Long, PhysicalNet>()
    private var carriedHandle = NO_NETWORK
    private var lastLabel = ""
    private var lastCidrs = ""
    private var registered = false

    private val callback = object : ConnectivityManager.NetworkCallback() {
        override fun onAvailable(network: Network) {
            updateNetwork(network, null, null)
        }

        override fun onCapabilitiesChanged(network: Network, caps: NetworkCapabilities) {
            updateNetwork(network, caps, null)
        }

        override fun onLinkPropertiesChanged(network: Network, linkProperties: LinkProperties) {
            updateNetwork(network, null, linkProperties)
        }

        override fun onLost(network: Network) {
            var notify: Triple<String, String, String>? = null
            synchronized(lock) {
                live.remove(network.networkHandle)
                notify = recomputeLocked(emitIfChanged = true)
            }
            notify?.let { (prev, next, cidrs) -> onPhysicalChanged(prev, next, cidrs) }
        }
    }

    fun start() {
        val request = NetworkRequest.Builder()
            .addCapability(NetworkCapabilities.NET_CAPABILITY_INTERNET)
            .addCapability(NetworkCapabilities.NET_CAPABILITY_NOT_VPN)
            .build()
        synchronized(lock) {
            if (registered) return
            registered = true
            @Suppress("DEPRECATION")
            for (net in cm.allNetworks.orEmpty()) {
                val info = inspect(net, null, null) ?: continue
                live[info.handle] = info
            }
            recomputeLocked(emitIfChanged = false)
        }
        runCatching { cm.registerNetworkCallback(request, callback) }
    }

    fun stop() {
        val shouldUnregister: Boolean
        synchronized(lock) {
            shouldUnregister = registered
            registered = false
            carriedHandle = NO_NETWORK
            live.clear()
        }
        if (shouldUnregister) {
            runCatching { cm.unregisterNetworkCallback(callback) }
        }
    }

    fun currentLabel(): String = synchronized(lock) {
        lastLabel.ifEmpty { OFFLINE }
    }

    fun currentPhysicalCidrs(): String = synchronized(lock) {
        allCidrsLocked()
    }

    private fun updateNetwork(
        network: Network,
        caps: NetworkCapabilities?,
        lp: LinkProperties?,
    ) {
        val info = inspect(network, caps, lp)
        var notify: Triple<String, String, String>? = null
        synchronized(lock) {
            if (info == null) {
                live.remove(network.networkHandle)
            } else {
                val existing = live[info.handle]
                val mergedCidrs = info.cidrs.ifEmpty { existing?.cidrs.orEmpty() }
                live[info.handle] = info.copy(cidrs = mergedCidrs)
            }
            notify = recomputeLocked(emitIfChanged = true)
        }
        notify?.let { (prev, next, cidrs) -> onPhysicalChanged(prev, next, cidrs) }
    }

    private fun recomputeLocked(emitIfChanged: Boolean): Triple<String, String, String>? {
        val best = live.values.maxByOrNull { it.rank }
        val nextHandle = best?.handle ?: NO_NETWORK
        val nextLabel = best?.label ?: OFFLINE
        val nextCidrs = allCidrsLocked()
        val prevLabel = lastLabel
        val changed = nextHandle != carriedHandle ||
            nextLabel != lastLabel ||
            (nextCidrs.isNotEmpty() && nextCidrs != lastCidrs)
        carriedHandle = nextHandle
        lastLabel = nextLabel
        lastCidrs = nextCidrs
        if (!emitIfChanged || !changed || prevLabel.isEmpty()) {
            return null
        }
        return Triple(prevLabel, nextLabel, nextCidrs)
    }

    private fun allCidrsLocked(): String {
        val out = LinkedHashSet<String>()
        // 优先放主承载网络的网段，再补充其他活跃物理口（如双卡/Wi-Fi+蜂窝）。
        val primary = live[carriedHandle]
        if (primary != null && primary.cidrs.isNotEmpty()) {
            primary.cidrs.split(',').filterTo(out) { it.isNotEmpty() }
        }
        for (entry in live.values) {
            if (entry.cidrs.isNotEmpty()) {
                entry.cidrs.split(',').filterTo(out) { it.isNotEmpty() }
            }
        }
        return out.joinToString(",")
    }

    private fun inspect(
        network: Network,
        capsOverride: NetworkCapabilities?,
        lpOverride: LinkProperties?,
    ): PhysicalNet? {
        val caps = capsOverride ?: runCatching { cm.getNetworkCapabilities(network) }.getOrNull() ?: return null
        if (caps.hasTransport(NetworkCapabilities.TRANSPORT_VPN)) return null
        if (!caps.hasCapability(NetworkCapabilities.NET_CAPABILITY_INTERNET)) return null
        val (label, rank) = when {
            caps.hasTransport(NetworkCapabilities.TRANSPORT_ETHERNET) -> "以太网" to 3
            caps.hasTransport(NetworkCapabilities.TRANSPORT_WIFI) -> "Wi-Fi" to 2
            caps.hasTransport(NetworkCapabilities.TRANSPORT_CELLULAR) -> "移动数据" to 1
            else -> return null
        }
        val lp = lpOverride ?: runCatching { cm.getLinkProperties(network) }.getOrNull()
        val cidrs = lp?.linkAddresses.orEmpty().mapNotNull { la ->
            val addr = la.address as? Inet4Address ?: return@mapNotNull null
            if (addr.isLoopbackAddress || addr.isLinkLocalAddress || addr.isAnyLocalAddress) {
                return@mapNotNull null
            }
            "${addr.hostAddress}/${la.prefixLength}"
        }.joinToString(",")
        return PhysicalNet(network.networkHandle, label, rank, cidrs)
    }

    companion object {
        const val OFFLINE = "离线"
        private const val NO_NETWORK = -1L
    }
}
