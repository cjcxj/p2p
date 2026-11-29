package com.example.p2pdemo

import org.junit.Assert.assertFalse
import org.junit.Assert.assertTrue
import org.junit.Test

/**
 * 切网之后「要不要重建整段会话」的政策回归。
 *
 * 现场故障：手机灭屏让 Wi-Fi 的 NetworkAgent 闪断，旧实现把「网络列表里的偏好标签翻了」
 * 当成切网，于是 leave + 重新入房——服务器账本里 7 分钟十几组 joined/left，房间里每台
 * 设备都得为这一台手机的省电策略重打一遍洞。现在的政策是：换网卡只做重通告，重建必须
 * 拿证据。
 */
class NetworkRebuildPolicyTest {

    @Test
    fun aHealthySessionSurvivesANetworkChange() {
        // 状态机连着、信令活着：这正是灭屏闪断的样子，一次都不该拆。
        assertFalse(needsSessionRebuild(connected = true, controlAlive = true, busy = false))
    }

    @Test
    fun reconnectIsSuppressedWhileOneIsAlreadyRunning() {
        assertFalse(needsSessionRebuild(connected = false, controlAlive = false, busy = true))
    }

    @Test
    fun deadStateMachineRebuilds() {
        assertTrue(needsSessionRebuild(connected = false, controlAlive = true, busy = false))
    }

    /** SDK 一轮重连跑完仍失败：房间视图从此冻结，只有重建能救，此时状态机还是「连着」。 */
    @Test
    fun abandonedControlChannelRebuildsEvenWhileMarkedConnected() {
        assertTrue(needsSessionRebuild(connected = true, controlAlive = false, busy = false))
    }
}
