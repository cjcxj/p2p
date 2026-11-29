package com.example.p2pdemo

import android.content.Context
import android.net.ConnectivityManager
import android.net.Network
import android.net.NetworkCapabilities
import android.net.NetworkRequest

/** 会话没有绑定任何网卡时的哨兵值（Android 的 networkHandle 恒为正数）。 */
internal const val NO_NETWORK = -1L

/**
 * 决定「这次网络回调到底要不要拆掉正在跑的会话」。
 *
 * 判据是**会话承载在哪张网卡上**，不是「系统里现在能列出哪些网络」：早先按
 * 「以太网 > Wi-Fi > 移动数据」的固定偏好取标签，于是灭屏省电让 Wi-Fi 的 NetworkAgent
 * 闪断一次，标签就从移动数据翻到 Wi-Fi 再翻回来，而我们的 socket 其实一直好着——
 * 真机上表现为「每次离开 app 再回来都重新连接」，服务器账本里是几分钟十几组
 * joined/left。
 *
 * 全部离线时不报：`onLost` 之后紧接着的 `onAvailable` 一定会给一个**新的** handle，
 * 那时承载网卡必然已消失，重建自然会发生，比在离线那一刻拆链更准，也不会给无线电
 * 抖动欠下一笔「回来必重连」的账。
 */
internal class NetworkChangeDecider {

    private var sessionActive = false
    private var carriedHandle = NO_NETWORK
    private var lastSig = ""

    fun bind(handle: Long) {
        sessionActive = true
        carriedHandle = handle
        lastSig = ""
    }

    fun unbind() {
        sessionActive = false
        carriedHandle = NO_NETWORK
        lastSig = ""
    }

    /** 当时认不出承载网卡（VPN 在场且有多张网），后来认得出来了就补上基准。 */
    fun adopt(handle: Long) {
        if (sessionActive && carriedHandle == NO_NETWORK && handle != NO_NETWORK) bind(handle)
    }

    /**
     * @param handles 当前可用的非 VPN 网络句柄
     * @param defaultHandle 会话承载在哪张网卡；认不出来时传 [NO_NETWORK]
     * @return 需要重建会话的原因，null 表示什么都不该动
     */
    fun evaluate(handles: Set<Long>, defaultHandle: Long): String? {
        if (!sessionActive || carriedHandle == NO_NETWORK) return null
        if (handles.isEmpty()) return null
        val carriedGone = carriedHandle !in handles
        if (!carriedGone && (defaultHandle == NO_NETWORK || defaultHandle == carriedHandle)) return null
        val sig = if (carriedGone) "gone:$carriedHandle" else "moved:$defaultHandle"
        if (sig == lastSig) return null
        lastSig = sig
        return if (carriedGone) "会话所在网卡已消失" else "默认网卡已切换"
    }
}

/**
 * 监听物理网络：任何变化都通报一次（控制器要刷 UI 标签、给虚拟网卡刷新底层网络），
 * 但只在「会话确实没网卡可骑了」时才要求重建会话——第三个参数区分这两件事。
 *
 * 只订阅带 [NetworkCapabilities.NET_CAPABILITY_NOT_VPN] 的网络，避免本应用开启
 * [MeshVpnService] 建立虚拟网卡时触发自激通知。
 */
class NetworkMonitor(
    context: Context,
    private val onTransportChanged: (prev: String, next: String, rebuild: Boolean) -> Unit,
) {
    private val cm = context.applicationContext
        .getSystemService(Context.CONNECTIVITY_SERVICE) as ConnectivityManager

    private val lock = Any()
    private val decider = NetworkChangeDecider()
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
            val note: String
            synchronized(lock) {
                transports.remove(network.networkHandle)
                note = lastLabel
            }
            maybeReport(note)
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

    /**
     * 会话建起来时调用：把此刻真正承载它的那张网卡记成基准，返回它的名字；
     * 认不出来返回 null。
     *
     * 我们的 VPN 在场时 `activeNetwork` 就是 VPN 自己，protect() 过的 socket 并不走它，
     * 系统也不提供「默认的非 VPN 网卡」这个查询。这时只有**恰好一张**可用网络才敢认下来；
     * 多张就宁可认不出（不再自动重建），因为拿展示偏好去猜承载网卡正是「灭屏一次、
     * 房间被刷十几轮 joined/left」的病根。漏重建的代价小得多：信令有 SDK 自己的重连，
     * 打洞有锚点重通告。
     */
    fun bindSession(): String? {
        val carrier: Pair<Long, String>
        synchronized(lock) {
            carrier = carrierLocked()
            decider.bind(carrier.first)
        }
        return if (carrier.first == NO_NETWORK) null else carrier.second
    }

    fun unbindSession() {
        synchronized(lock) { decider.unbind() }
    }

    fun currentLabel(): String = synchronized(lock) {
        pickPrimaryLabelLocked() ?: readCurrentLabel()
    }

    private fun updateNetwork(network: Network, caps: NetworkCapabilities?) {
        if (caps == null) return
        if (caps.hasTransport(NetworkCapabilities.TRANSPORT_VPN)) return
        val label = labelOf(caps) ?: return
        val prev: String
        synchronized(lock) {
            prev = lastLabel
            transports[network.networkHandle] = label
        }
        maybeReport(prev)
    }

    /** 标签变了就报一次（刷 UI 与底层网络），判定要拆链时额外带上 rebuild。 */
    private fun maybeReport(prevLabel: String) {
        val reason: String?
        val label: String
        synchronized(lock) {
            val carrier = carrierLocked()
            label = pickPrimaryLabelLocked() ?: "离线"
            decider.adopt(carrier.first)
            reason = decider.evaluate(transports.keys.toSet(), carrier.first)
            lastLabel = label
        }
        if (reason != null || (prevLabel.isNotEmpty() && label != prevLabel)) {
            onTransportChanged(prevLabel, label, reason != null)
        }
    }

    /**
     * 我们的 socket 究竟骑在哪张网卡上，返回 (句柄, 名字)；认不出把句柄留成
     * [NO_NETWORK]。
     *
     * 我们的 VPN 在跑时 `activeNetwork` 就是 VPN 本身，而 protect() 过的 socket 根本
     * 不走它——这时宁肯认不出来，也不要把 VPN 句柄当成承载网卡，否则挂上虚拟网卡的
     * 每一刻都像切了网。VPN 在场时若只有一张可用网络，那张必然是承载者，可以认；
     * 多张就没有可靠依据，只能不认（见 [bindSession]）。
     */
    private fun carrierLocked(): Pair<Long, String> {
        val active = runCatching { cm.activeNetwork }.getOrNull()
        val caps = active?.let { runCatching { cm.getNetworkCapabilities(it) }.getOrNull() }
        if (caps != null && !caps.hasTransport(NetworkCapabilities.TRANSPORT_VPN) &&
            caps.hasCapability(NetworkCapabilities.NET_CAPABILITY_INTERNET)
        ) {
            val label = labelOf(caps)
            if (label != null && active != null) return active.networkHandle to label
        }
        if (transports.size == 1) return transports.entries.first().toPair()
        return NO_NETWORK to (pickPrimaryLabelLocked() ?: "离线")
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
