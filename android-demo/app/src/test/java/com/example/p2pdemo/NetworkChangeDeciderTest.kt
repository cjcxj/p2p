package com.example.p2pdemo

import org.junit.Assert.assertEquals
import org.junit.Assert.assertNotNull
import org.junit.Assert.assertNull
import org.junit.Test

/**
 * 切网自动重建的判据回归。
 *
 * 现场故障：手机灭屏让 Wi-Fi 的 NetworkAgent 闪断，旧实现按「以太网 > Wi-Fi >
 * 移动数据」的偏好标签判定，于是标签一翻就把好着的会话拆掉重连——服务器账本里
 * 7 分钟十几组 joined/left，用户看到的是「每次离开 app 再回来就又重新连接」。
 */
class NetworkChangeDeciderTest {

    private val wifi = 11L
    private val cell = 22L

    @Test
    fun idleWifiBlipDoesNotRebuildASessionRidingCellular() {
        val d = NetworkChangeDecider()
        d.bind(cell)
        // Wi-Fi 进来又出去：偏好标签会翻成 Wi-Fi，但会话的承载网卡从头到尾没动。
        assertNull(d.evaluate(setOf(cell, wifi), cell))
        assertNull(d.evaluate(setOf(cell), cell))
    }

    @Test
    fun carriedNetworkDisappearingRebuilds() {
        val d = NetworkChangeDecider()
        d.bind(wifi)
        assertEquals("会话所在网卡已消失", d.evaluate(setOf(cell), cell))
    }

    @Test
    fun defaultMovingOffTheCarriedNetworkRebuildsEvenIfItStillExists() {
        val d = NetworkChangeDecider()
        d.bind(wifi)
        // Wi-Fi 还连着但默认已经换到移动数据：套接字的出口确实变了。
        assertEquals("默认网卡已切换", d.evaluate(setOf(wifi, cell), cell))
    }

    @Test
    fun totalOfflineWaitsUntilTheNetworkComesBack() {
        val d = NetworkChangeDecider()
        d.bind(wifi)
        // 全离线不当成重建时机：回来的那张卡必然是新句柄，那时再拆更准，也不会给
        // 每一次瞬时闪断欠下一笔「回来必重连」的账。
        assertNull(d.evaluate(emptySet(), NO_NETWORK))
        assertEquals("会话所在网卡已消失", d.evaluate(setOf(cell), cell))
    }

    @Test
    fun oneConditionIsReportedOnlyOnce() {
        val d = NetworkChangeDecider()
        d.bind(wifi)
        assertNotNull(d.evaluate(setOf(cell), cell))
        // 同一次切换会连着送来好几个回调，不能每个都拆一次链。
        assertNull(d.evaluate(setOf(cell), cell))
    }

    @Test
    fun noSessionMeansNoRebuild() {
        val d = NetworkChangeDecider()
        assertNull(d.evaluate(setOf(wifi), wifi))
        assertNull(d.evaluate(setOf(cell), cell))
        d.bind(wifi)
        assertNotNull(d.evaluate(setOf(cell), cell))
        d.unbind()
        assertNull(d.evaluate(setOf(wifi), wifi))
    }

    /** VPN 在场且两张网都在时认不出承载网卡，这时宁可不动，等能认出来再补基准。 */
    @Test
    fun unknownCarrierStaysQuietUntilItCanBeNamed() {
        val d = NetworkChangeDecider()
        d.bind(NO_NETWORK)
        assertNull(d.evaluate(setOf(wifi, cell), NO_NETWORK))
        d.adopt(cell)
        assertEquals("会话所在网卡已消失", d.evaluate(setOf(wifi), wifi))
    }

    /** 会话结束之后的回调不得凭旧基准凭空触发一次重建。 */
    @Test
    fun adoptDoesNothingWithoutASession() {
        val d = NetworkChangeDecider()
        d.unbind()
        d.adopt(cell)
        assertNull(d.evaluate(setOf(wifi), wifi))
    }
}
