# Changelog

## v0.36 (2026-11-29)
- **切网不再拆会话：换网卡只做重通告**（用户现象是「每次离开 app 再回来就又重新连接」。服务器权威账本给出硬证据：房间 `1` 里蜂窝那台 `223.104.68.229` 在 21:07:29–21:14:20 共 **14 组 joined/left**，每组都是**先干净 `left`、1–3 秒后才 `joined`**、`peer id` 全新、`vip` 仍是 `10.9.0.2`、且**一条 `resumed` 都没有**——没有 resumed 就是客户端主动退房，不是超时回收，也不是服务器踢人；同房间两台家用宽带节点这段时间一次没掉）。链路是这样断的：`MeshController.onPhysicalNetworkChanged` 立刻 `doDisconnect`（发 `MsgLeave`，正好解释服务器先看到 left）+ 等 `NETWORK_SETTLE_MS` + `reconnect()`；而它的触发器 `NetworkMonitor.pickPrimaryLabelLocked()` 把**所有** INTERNET 且非 VPN 的网络按「以太网 > Wi-Fi > 移动数据」固定偏好取第一个当标签，`onAvailable`/`onCapabilitiesChanged`/`onLost` 任一回调都会重算——**这个标签跟"我们的会话实际走哪张网卡"无关**，于是灭屏省电让 Wi-Fi 的 NetworkAgent 闪断一次，标签翻两次，一路好着的套接字被判成"切网了"。原来 `next == "离线"` 那一支只 `return` 不落账，等于每次闪断都欠下一笔「回来必重连」。代价不止难看：重建扔掉 X25519 密钥、信令 TCP 和已打好的洞，**其他节点收到 left+join 也得重打一遍**——用户贴的那张 21:13:39 全新 plan（`spray 1024 random ports`、一个 peer 从 round 1 起步而同房间另一个已在 round 11）就是这么来的。
- **先对齐业界做法，再动手**（第一版我改成了「自己算会话承载在哪张网卡」，方向对但仍是自己猜政策；查过之后按标准做法重做，净效果是**删代码**）：
  - **触发器交给系统**：`registerNetworkCallback(request)` → **`registerDefaultNetworkCallback`**（API 24+，minSdk 24）。它就是为「应用发包走的默认网络变了没有」这个问句设计的，`registerNetworkCallback` 会把所有满足条件的网络都推给你，逼调用方自己猜主网卡——正是这次的错判来源。自己的 VPN 会被算进默认网络，而 `protect()` 过的套接字不走它，所以 VPN 的上上下下一律忽略。参考 [Android: Read network state](https://developer.android.com/develop/connectivity/network-ops/reading-network-state)。
  - **动作从重建成重通告**：套接字从没 `bindSocket` 到具体 `Network`，新默认网卡一确立，同一套接字就从新地址发包；会过期的只有「别人以为我们在哪」这份知识。于是新增 **`Session.RefreshNetwork()`**：重测公网映射**一次**（全房间共用一个答案），然后给每个已知节点发 `MsgPunchSync`。**不动成员槽、不动 VIP、不动 WG 密钥、不换 peer id**——服务器上一条 joined/left 都不会多，别的节点不必重打洞。这也是 WireGuard/Tailscale 一类客户端的做法：切网是 rebind 传输，不是重建身份（[Android VpnService 文档](https://developer.android.google.cn/reference/android/net/VpnService.html) 明确 `setUnderlyingNetworks` 只在你把套接字 bind 到 Network 时才需要调，而我们只 `protect()`）。
  - **重建必须拿证据**：默认不重建。只有 (a) 状态机不再 Connected，或 (b) `Session.SignalingAlive()` 为假——即 SDK 自己那一轮带 `device_id` 的重连（1+2+4+8+15+15s）彻底放弃、房间视图从此冻结——才 `reconnect()`，判定抽成纯函数 `needsSessionRebuild` 并保留 30 秒最小间隔。信令自己恢复时服务器打的是 `resumed`，成员槽与虚拟 IP 都不变，那种抖动根本传不到别的节点。
  - 顺带修掉一个并发缺陷：`refreshMapping` 的 STUN 事务槽一次只容一个待配对的 tid，原来引擎的 `OnRefreshNeeded` 与应用触发的刷新可以并发，后者会覆盖前者的 `stunCh`，前者只能等到超时、还顺手把后者的应答清成 nil。现在整段由 `refreshMu` 串行化。
- 测试：Go 侧 `TestRefreshNetworkReannouncesWithoutRejoining`（真信令服务器 + 真第二个成员：必须收到发给它的 `MsgPunchSync` 且带候选，同时**信令客户端指针、peer id、VIP 三者都没变**）与 `TestRefreshNetworkWithNoPeersIsHarmless`；对照实验把通告那两行删掉，前者立刻 FAIL 且报错文本就是现场症状（`RefreshNetwork announced nothing to the peer; it would keep aiming at the old mapping`）。Kotlin 侧 `NetworkRebuildPolicyTest` 4 条把政策钉死（健康的会话切网不拆 / 已在重连时不抢 / 状态机断了要拆 / 信令放弃但状态机还"连着"也要拆）。全量 `go test ./...` exit 0（11 包），`./gradlew testDebugUnitTest assembleRelease --offline` 全绿，出包 **3.12 / versionCode 31**（`unzip -p app-release.apk lib/arm64-v8a/libgojni.so | grep -c RefreshNetwork` 命中才算真带上了新引擎）。


## v0.35 (2026-11-29)
- **打洞不再把自己的链路打瘫**（真机实测的闭环：app 在 hunt 时，同一条家宽链路 ICMP 到服务器 **33% 丢包、avg 932ms**、`nat-check` 直接 `stun: no response`；把 app 停掉，同一条链路 **0% 丢包、avg 33.5ms**、STUN 正常。服务器侧 load 0.04、UDP 在听、同 household 的 PC 走有线一切正常 —— 所以堵点在客户端的喷射本身）。病根是**每秒新建 NAT 会话数**而不是带宽：每包打向不同目的端口 = 每秒向路由器/CGNAT 要 1500 次新映射。按 EasyTier 源码逐条对齐三件事（数值直接抄，不自己拍）：
  - **同一引擎同时只允许一场对称喷射**：`Punch.trySymPunch()` 用 `sync.Mutex.TryLock()`，抢不到就**跳过本轮**而不是排队（对齐 `udp/server.rs:306-332` 的 `try_lock` + `busy_signal_error`）。此前我 v0.29 做的"共享 pps 预算"只是把同一份过载对半分，两个 peer 仍在同时申请映射 —— 文档 §124 早就点出"不允许并发比允许但均分更贴合这个约束"，这次是被实测证实。
  - **失败退避表 `[1,1,2,4,4,8,8,16,64]s`**（`policy.rs:17-33`）：本轮没有任何入包就把档位加深，收到任何包立刻归零回到全速。稳态从"恒速猛灌几分钟"变成最长 64 秒一轮。仿真通过新增的 `Config.ProbeBackoffMs` 显式关掉这条（它保护的是物理设备，仿真里没有），与既有的 `PunchPPS: 1000000` 同一惯例。
  - **每个目的端口发 3 包**（`udp/server.rs:853`）：映射在第一个包之后就存在了，第 2/3 包不增加 conntrack 成本却把到达概率提到三倍；在固定 pps 天花板下等效于把"新端口数/秒"降到约 1/3。
  - **明确放弃的一条**：EasyTier 的预算随轮次衰减 `max_k2*(2/round)`（下限 180）我先试过，`TestNat34AnnouncedPoolRescues*` 与两个 NAT44 用例立刻挂 —— 那正是"未采样出口 IP"兜底所依赖的覆盖面，衰减与我们的验收目标冲突；拥塞已由上面三条解决，故撤掉。EasyTier 能这么干是因为它永不放弃且靠 64s 退避摊薄，我们的场景里这条不划算。
  - **这条退避同时暴露成 `--probe-backoff-ms`**（CLI → `p2p.Config.ProbeBackoffMs` → `punch.Config`，0=用表）：仿真里能证"包数少了 300 倍"，但真机的判据是同一条链路的 ICMP 不再被 hunt 拖垮，而那需要**同一个二进制、同一时刻**跑两种模式对照。用两个版本互测会把"版本差异"混进结论，所以把仿真用的开关顺着既有配置面（`escalate-ms`、`spray-ip-max` 走的那条链）一路透传下来，不新开设置面。它只用于测量，默认值就是保护路由器的表。
- 测试：`TestTrySymPunchAllowsOneSprayAtATime`（8 个竞争者，实测最大并发数必须为 1）、`TestPunchBackoffDeepensAndSaturates`（表单调不减、饱和在 64s、负数钳到头部）、`TestSprayCopiesAreThreePerPort`。全量 `go test ./...` exit 0（11 包；`core/punch` 因每端口 3 包从 206s 涨到 290s，属预期）。


## v0.34 (2026-11-29)
- **信令通道断掉之后终于有人重连了**（真机日志逼出来的：`10:54:27 ERR signaling: connection closed (read tcp 10.122.47.207:37022->175.178.155.56:8080: read: software caused connection abort); existing p2p links remain active`）。代码事实是：`signaling.Client.Run()` 读出错就 `Close()` → 回调 → `return`，**从不重拨**；SDK 的 `OnClose` 只发一条错误事件；app 的自动重连只认**物理网络变化**。所以"TCP 在还活着的链路上断了"这个组合两层都不管，而它偏偏最隐蔽——数据面照常通，于是：成员列表冻结、我刚上线的"心跳带回权威快照"失效、新成员永远发现不了、`MsgPunchSync` 送不出去，同时服务器 30s 后把这台回收、app 却仍显示"会话在线"。这正是我们花两轮消除的"视图不一致"，只是这次起因换了。改法：`reconnectSignaling` 带退避（1s 起、翻倍、上限 15s、共 6 次）重拨，**重拨时带上同一个 `device_id`**，所以服务器把同一个成员槽和同一个虚拟 IP 交还、对端已有路由不作废；成功后 `refreshMapping()`（网络可能已经变了）、对每个已知 peer 重发候选、重新置 `StateConnected`。`reconnecting atomic.Bool` 保证一轮只有一个循环（每次失败读都会触发 OnClose，否则会堆出几十个重连协程），且守卫会释放——第二次断线同样能恢复。顺带把 `dialSignaling`/`serveSignaling`/`sendCandidateTo` 抽出来复用，首连与重连不可能对"新会话该设哪些字段"理解不一致；重构过程中漏删的一个 `s.mu.Unlock()` 被新测试当场炸出来（`sync: unlock of unlocked mutex`），说明测试确实在跑真路径。回归 `TestSignalingReconnectsAfterTheChannelDies`（关掉活客户端→必须装上新连接、VIP 不变、守卫释放、第二次断线也能恢复）与 `TestReconnectKeepsTheSameMemberSlot`；对照实验把 `go s.reconnectSignaling(room)` 摘掉，前者立刻 FAIL 且报错文本就是现场症状：`the control channel was never re-established after it closed`。
- **已连通的 peer 不再打「still probing」**：那行心跳日志（`punch.go` 的 announce）没有 `connected` 门控，所以在 3 秒升级窗口里，一条已经承载流量的链路每 2 秒被播报一次"still probing 257 target(s)"，紧接着 `round 25` 又只剩 `1 target`——现场读起来就像"没打通"。现在按状态分开措辞：未连通仍是 `still probing N target(s)`，已连通则 `probing N better path(s)`，说的就是升级窗口在做的事。


## v0.33 (2026-11-29)
- **虚拟 IP 不再被当成局域网地址**（真机回归时挖出来的 bug，现场证据是蜂窝端一行 `peer 49faf754: <- ack from 10.9.0.1:59368 -> punched[lan] (socket 0, rtt=76ms)`，而 `10.9.0.1` 正是**它自己的虚拟 IP**）。机理：`stun.enumerateLocalAddrs` 遍历所有 up 且非 loopback 的接口，只看"是不是回环/链路本地"，**不排除隧道接口、也不认识房间子网**；于是开着 VPN 的节点会把自己的 `tun0` 地址连同 `10.9.0.0/24` 一起当作"局域网私有地址/子网"通告出去。对端收到自己 TUN 弹回来的包时源地址就落在那个网段里，`classifyPacketTier` 于是判成 `tierLAN`——而路径分级**只升不降**，这条"LAN"会在对端收起网卡之后仍然占着路由，表现成"连上了但不通"，且无法自愈。修法三层：① `NATInfo.VirtualCIDR`（SDK 用 `s.ipnet` 填），`classifyPacketTier` 对落在自家子网内的源直接返回 `tierNone`；② `peer.note()` 明确拒绝采纳这种源，避免它把端点改成 TUN 里回环的地址；③ 通告侧与规划侧都过滤——`buildCandidate` 不再把子网内地址/网段写进 `extra_private_addrs`/`private_cidrs`（新节点根本不播这个信息），`planTargets` 的 LAN 腿跳过落在自家子网的对端地址（防**旧版对端**仍然这么通告，那种包发出去就是写进产生它的 TUN）。回归 `TestMeshEchoIsNotALanePath`、`TestPlanTargetsSkipMeshLanLeg`、`TestCandidateNeverAnnouncesMeshAddresses`；对照实验把 `isMeshAddress` 改成恒 false，第一条立刻 FAIL（`classified as public`——即该包被采纳为真路径），恢复后全绿。全量 `go test ./...` exit 0（11 包）。


## v0.32 (2026-11-29)
房间成员一致性的四条不变式 + 一个可重复跑的端到端检查。设计取向参照 `D:\SRC\rust\EasyTier`（子代理逐文件读过的结论：身份分两层、服务端按 identity upsert + epoch 淘汰、VIP 记在成员上不记在连接上）。

- **不变式 1「一台设备在房间里最多一个成员」**：`MsgHello` 新增 `device_id`。它是**设备级**身份（app 首启生成 UUID 存 Prefs；CLI 用 `--device-id`），与每次连接随机的 `peer_id` 分层——这正是 EasyTier 的 `machine_id` / `peer_id` 分工。服务端 `Hub.takeOver` 在 join 时按 device 找已有成员，**继承它的虚拟 IP、把旧连接关掉、并且不打 `left` 日志**（槽位是交接不是腾空）；旧连接的 handler 用 `member.replaced`（atomic）跳过 leave 路径，否则会误删新成员。token 校验与 join 一致——device id 不是凭据，否则任何人可顶掉别人。为什么必须这样：切网时旧 TCP 没有 FIN 传到服务器，靠 75s idle 回收期间房间里有两台同设备成员、两个 IP，客户端之间视图就此分叉（现场实测 `16:56:10 joined 10.9.0.2` 一直没有 left，`17:04:21` 同 IP 又拿到 `.3`）。
- **不变式 2「离开必须让 VIP 立刻可用」**：`signaling.Client.Leave()` 发协议里早已存在、服务端也早已处理、**但客户端从没发过**的 `MsgLeave`；SDK 在 `Disconnect` 关 TCP 之前调用它。App 侧把告别提前到"物理网络变化回调立刻断开"，只把 `doConnect` 延后 2s 稳定窗口——原来先等 2s 再断，那时旧路径已经没了。
- **不变式 3「会话对象唯一」**：`MeshController.createSession` 里强制先断开已存在的会话（原来只在 `activeConfig != cfg` 时断，任何让 `session` 变 null 而对象仍活着的路径都会漏掉一条永久心跳的会话）。
- **不变式 4「所有客户端视图来自同一份服务端快照」**：服务端处理 `MsgPing` 时单播回一份 `MsgMembers`，于是丢掉的 join/leave 广播会在下一个心跳被全量覆盖纠正；同时心跳 25s→10s、`idleTimeout` 75s→30s（EasyTier 是 3.5s/15s，这里取保守折中以免给共享服务器加太多流量）。
- **`scripts/room-consistency.sh`**：端到端一致性检查，四步——全部入房 / 同设备第二条连接顶替 / 强杀重连 / 优雅离开释放延迟。它把「服务端 joined-resumed-left 重放」当作权威账本，与每个客户端自己事件流推出的房间视图逐一对比。`--self` 用本工作树构建的服务器（127.0.0.1:18080）跑，因此验证的是**代码**而不是云上部署的旧二进制；默认用云服务器 + adb 真机。写这个脚本的原因很直白：这类 bug 只有在"服务器账本 + 至少两个客户端视图"三处同时观察时才看得见，单进程单测看不见。
- 测试：`TestSameDeviceReplacesItsPreviousConnection`（同 device 顶替、IP 不变、peer id 必须换新、旧连接被关闭、第三方视角只有一个成员）、`TestOtherDeviceDoesNotTakeOver`（不同 device 绝不能互相顶替）、`TestPingReturnsTheMemberSnapshot`（丢事件后靠心跳收敛）。真机自托管四步全过。

对另一条线的审计逐条对真实代码复核后落地（其 7 项里 4 项成立、2 项与代码不符、1 项当晚已修）。

- **升级改成两级，昂贵的半步往后推**（`escalateStage`）：原先 `EscalateAfterMs`(2s) 一到就把 `planInfo` 与 `planMy` 同时置为对称，于是**同一步既开启喷射、又把 128 socket 的 plant 池全数铺开**——后者每个 socket 都要向 NAT 索取一条新映射，正是实测过能把家用路由器 conntrack 与蜂窝端口配额打穿的那一半，而触发它的场景常常只是两端启动差了几秒。现在 stage 1（>2s）只重判**对端**：开喷射、仍只走 socket 0，几乎不新增映射；stage 2（>3×窗口，默认 6s）才重判**自己**、展开 plant 池。代价说清楚：本机自己被误判成 cone 的场景，恢复时间由 2s 变成最多 6s。回归 `TestEscalateStageHoldsThePlantFanBack`（0/1/2 三段边界），既有 `TestNat34EscalatesMisdetectedCone`、`TestNat34EscalatePlusPoolRescuesRotating`、`TestNat34SelfMisdetectedConeEscalatesPlant` 全过。

- **`block` 腿不再被 plant 的错峰降频误伤**（真自毁型 bug）：错峰条件 `(Socket+round)%8 != 0` 同时作用于 `plant` 与 `block`，而 block 的每个端点 `Socket` 恒为 0 —— 条件不轮转，只把整条 PBA 腿**每 8 轮放行 1 轮**，计划里写着 256 个目标，实际 7/8 的时间一个都不发。现在错峰只作用于 plant（它的每个端点带自己的 socket 索引，轮转是真有含义的）。回归 `TestProbeDeferredOnlyThinsPlant`：block/spray/public/pba/preserve/lan/upnp/ipv6 在任意轮都发；plant 每 socket 在任意 8 连续轮里恰好发 1 次；前两轮仍全量铺开。判定抽成 `probeDeferred` 以便单测。
- **信令握手提到首次探测之前**：原顺序是 `detect()` → `Dial` → 合并 `sig.STUNServers()`，意味着**部署在服务器上配置的观测点永远赶不上第一次 NAT 分类**，而分类决定整套打洞计划。现在先握手、拿到下发列表、再探测（顺带清掉合并遗留的一段重复注释）。
- **重播锚点前刷新公网映射**（补上一条既有机制的空转）：`OnRefreshNeeded`/`MsgPunchSync` 的设计目的就是「蜂窝重拨换了地址后告诉对端」，但它播报的是启动时那次 `detect` 的冻结结果——**地址真变了反而学不到**。新增 `punch.SetSTUNSink`：共享 socket 的唯一读者是打洞引擎，STUN 报文现在被分流出去而不是当作坏帧丢弃（`IsWireGuard` 之后的第二个 demux），SDK 用 `stun.RefreshRequest()` 发单发请求、按事务号在 sink 里配对，`sendPunchSync` 先刷再播。回归 `TestReadLoopRoutesSTUNToSink`（环回真跑一遍 readLoop，含卸载后不再投递）与 `TestOnSTUNDeliversOnlyThePendingAnswer`（事务号不符/非 STUN/空包都必须丢弃）。
- **候选地址按出口簇排序**：`CandidateIPs()` 现在把落在通告 `PoolCIDR` 内的样本排在前面（组内按地址升序，跨进程确定），簇外的离群点殿后但仍通告。理由是真机数据：主地址 `223.104.77.183` 是**观察者所在桶**，对端实际由 `.68.181` 打进来自另一簇——第 0 轮就该先打簇。`SprayIPMax` 的语义同时收紧为「每轮地址预算的上限，只能收窄、不能放宽」，因为宽过 `hotIPsPerRound` 的一轮在限速天花板下根本跑不完。
- **CLI 与 SDK 参数统一**：`--punch-sockets` 256→128、`--sym-spray` 512→1024，与 `sdk.Defaults()` 和 app 里真机验证过的那一组对齐（此前同一引擎两套默认值，测的是 A 跑的是 B）。
- **网关映射探测本身（另一条线写的代码，我逐文件复核后收下）**：`MapExternalUDP` 的内部默认预算 400ms→**1200ms**，并新增 `defaultGatewayIP`——Windows 用 `syscall` 直调 `iphlpapi!GetBestRoute`、Linux 读 `/proc/net/route`、其它平台返回 nil 走 `x.y.z.1`/`x.y.z.254` 启发式，`discoverGateways` 把真实路由网关排在候选首位。CGO-free、零新依赖（没动 go.mod）。同时 `AnalyzeAllocation` 的 `30000` 冲突修好：`measurePatternWithPrimary` 把主 socket 已经拿到的映射当作第 0 个样本喂进去（`analyzeWithSeed`），采样不再从必然失败的 `StepProbePort` 起步、也不会因回退到 ephemeral 而把 `BlockMin/BlockMax` 拉宽失真。验收：`core/stun` 全量 `ok 12.9s`、`go build ./...` 与 `go vet` 干净。**为什么记在这里**：这两处对应它审计清单里的 #3 与 #6 的网关那半，我第一轮把它们误判成"HEAD 里已经做了"——因为我读的是它改过、尚未提交的工作树。对 HEAD 的实测是 `git show HEAD:core/stun/step.go | grep -c measurePatternWithPrimary` = 0、`... upnp.go | grep -c defaultGatewayIP` = 0。
- **网关映射与 IPv6 共用一个窗口**：SDK 侧把两条腿的预算统一成 `gatewayBudget = 1.2s`（原先 400ms / 500ms 两条各自为政，慢速 IGD 的 SSDP 应答会超时丢；两条腿本就并发，所以代价是一个窗口而不是两个之和），数字与上面 `MapExternalUDP` 的内部默认值对齐，避免同一语义两处定义。

- **修掉「spray 轮次被候选 IP 数乘爆」+ 出口块通告过宽——真机今晚打不通的两个直接原因**。第一，spray 那条腿原本是 `distinctPorts(SymmetricSpray) × 对端通告的每一个候选 IP`，**候选数既不上限也不轮转**（`SprayIPMax` 只管住冷池展开，管不到 `CandidateIPs()`）；当对端把多点观测到的地址全部通告出来时一轮变成 `1024 × 36 = 36864` 目标，`PunchPPS=1500` 下要 24 秒，而 SDK 判定是 `TimeoutSec(15)+5s=20s`——**第一轮还没喷完就被判 `connect timeout`**。第二，`CoveringPool` 取全部样本的最长公共前缀，一个离群出口就把块撑成 `223.104.64.0/20`（4096 地址，根本喷不完），而真正有用的 `.68.176/29` 反而被淹掉。改法：每轮最多 `4` 个观测 IP 拿满窗口 + `4` 个池内 IP 各 `coldSprayFloor(128)` 端口，窗口按轮次轮转（`hotWindow`），一轮约 `4.6k` 目标 ≈ 3 秒；`CoveringPool` 改为「在 ≤`poolMaxHosts(64)` 地址的块里选含样本最多的那块，等票时取更小的块、同块取更低基址」，样本彼此不在任何 /26 内就不通告。**真机闭环验证（移动蜂窝 ↔ 家宽 WiFi 手机，headless 二进制）**：改前家宽端 `spray 36864`、两端 40 秒**零入包**；改后 `nat-check` 输出 `egressPool: 223.104.68.176/29`，家宽端一轮 `2561` 目标，**5/5 全部双向 `punched[public]`，自首包起 0–3 秒命中**，且命中的 `223.104.68.181` **从不在采样集里**（样本是 .177/.179/.183/.77.183）——这正是簇通告要买的东西。诚实边界：这 5 轮复用同一次 PDP 会话的映射（两端源地址端口全程未变），不是 5 次独立出口分配；要拿独立样本需重拨蜂窝网关。回归 `TestCoveringPoolPrefersClusterOverOutlier`、`TestCoveringPoolSilentWhenSamplesAreScattered`、`TestPlanTargetsSprayRoundStaysBounded`、`TestHotWindowRotatesAcrossEveryCandidate`；既有的 `TestCoveringPoolRealUnicomSample`（四样本跨多个 /29、真值 /27）与 `TestPlanTargetsSprayCoversAnnouncedPool`（未采样 .102 兜底）仍过——后者改为断言**跨轮**覆盖而非首轮。
- **修掉 v0.29「共享时隙预算」留下的实现错误**：`sendTurn` 原本**每个探测包等一次定时器**，而仿真里 `PunchPPS` 是刻意设成 1000000（不限速）的，槽位只有 1µs，Go 的定时器粒度在 Windows 上约 1ms——每包白睡一毫秒。实测同一组用例 59.44s 对基线 0.79s（慢 75 倍），并把三条按轮数收敛、按墙上时间超时的 `TestNat34*` 打成**假失败**（我一开始还把"看起来过了"信以为真，因为 `go test | tail` 吞掉了返回码）。现在债务累积在 `nextSlot`，只在欠账超过 `minPaceSleep`（2ms）时睡一次：上限依旧成立（1500pps 仍受限），没人要的高速路径不再逐包阻塞。回归 `TestSendTurnDoesNotSleepForSubGranularitySlots`（1e6 pps 下 20000 次预约 <50ms，旧实现约 20s）。对照方法记下来：把改动前的提交单独开 worktree 跑同一选择集——`17ef471` 13/13 过 128.5s，修完后本树 13/13 过 129.6s，时间曲线一致才算数。
- **删掉「中间节点借道」，可达性只有一种定义**。此前两套平面的语义不一致且没人能一眼说清：IP 网卡平面（WireGuard）只给已直连 peer 装 `/32`，从不转发；而消息 API 平面（`SendToIP`/`Broadcast`）保留着泛洪 + TTL + 反向路由学习，会把别人的帧继续往外发。后果是现场会出现"A 的消息到得了 B、`ping 10.9.0.x` 却不通过"这种无法解释的中间态，而且它给打洞失败留了一条没人测试过的隐蔽兜底路径，反而掩盖真正需要修的穿透问题。现在 `core/mesh` 只做**虚拟地址 → 直达链路**的映射：`SendTo` 无直达链路即返回新的 `mesh.ErrNoDirectPath`（不再退化为全网泛洪），`Handle` 只投递给本机或本地子网广播/组播，**第三方目的的帧直接丢弃**；`Broadcast` 仍是本地向自己的每条直达链路扇出（这不构成借道），收到的广播只本地投递不再重发。删掉的是 `routes` 路由表、`learnRoute`、`known` 成员表（`AddKnownIP`/`RemoveKnownIP`）与 `forward`/`othersExcept` 的泛洪分支；`TTL` 字段保留在 42 字节帧头里（线上兼容），但不再有人据此转发。回归 `TestUnicastUsesOnlyItsDirectLink`、`TestUnicastWithoutDirectLinkFails`、`TestFrameForThirdPartyIsNotForwarded`（目的地特意选成"有直达链路的第三方"，正是旧代码会替 A 转给 B 的那个分支）、`TestBroadcastFansOutOnceAndStops`：**四条里三条在旧实现下必挂**（把 `mesh.go` 换回提交前版本实测 3 FAIL）。`core/netstack` 与 `Config.LegacyMesh` 未动——`LegacyMesh` 唯一的闸门仍在 `AttachTUN`，只是它现在也拿不到多跳了。

## v0.29 (2026-11-28)
- **打洞速率上限改成全引擎共享**：`PunchPPS` 的语义原本是「每个 peer 每秒多少探测包」，而 `probeLoop` 就是一个 peer 一条 goroutine、`pace/nextSend` 全是循环局部变量。于是三节点房间里一台手机同时跑两条打洞循环，**实际上行新建流速率 = 2×1500 pps**——恰好是当初把路由器打到全网断连的那个量级，也是「打洞时手机自己的网络明显变差」的直接原因（伤到的不是带宽，约 1 Mbps，而是运营商 CGNAT 的会话分配速率/配额：对称 NAT 下每个新目的端口都要申请一次映射）。现在预算搬到 `Puncher` 上由所有 peer 共用，单对端行为与时序完全不变，多对端不再叠加。回归：`TestSendTurnSharesOneBudget`（对照实测：两条独立预算发完 80 个包用 39ms，共用预算 79ms）、`TestSendTurnReturnsOnStop`（等待槽位时必须能被拆链打断，限速不能变成停不下来的发包循环）。
- **修掉合并自己引入的自激环**（真机三节点跑出来的，`-race` 与单元测试都发现不了）：`MsgPunchSync` 被接到「收到候选 = 对端重启」那条拆链逻辑上，而刷新节流变量 `lastRefresh` 又是 `probeLoop` 的局部变量、每次重启循环就归零。于是 A 发 sync → B 拆链重规划 → B 一重启立刻又发 sync → 互相喂养，速率等于循环速率。现场计数：单个 peer 三分钟 **3968 次 `punching plan`**、WireGuard peer 每 ~17ms 删建一次、`node connected` 刷出 3191 条、日志 9.5 万行。修法两条：`punch.UpdatePeer` 只更新地址信息、**不**清 `connected`/端点/分级（仅「地址变了且当前没连通」才重规划），`MsgCandidate` 仍走 `AddPeer` 的重启语义；节流移到 `peer` 结构上，跨循环存活。回归：`TestUpdatePeerKeepsALiveLink`、`TestCandidateStillMeansRestart`、`TestSDKAnchorSyncKeepsTunnelEntry`（把 sync 改回当重启处理即失败，症状与现场一致）。
- **补上「确认后继续追更优路径」这一整块缺失机制**：移植路径分级时只搬了判定，没搬「已连通后仍朝更高档目标补打」，结果是先经公网见面的节点永远不会升级到 LAN / 网关映射 / IPv6——而分级又只升不降，差路径会贴到会话结束。现在确认链路后在 3s 窗口内只补打严格更高档目标（80ms 间隔），代价约 37 个包。回归 `TestLiveUpgradeToHigherTierThenNoDowngrade`（更优路径先堵 400ms 再放开；退回「连接即 keepalive」即失败）。
- **补上「确认后继续追更优路径」这一整块缺失机制**：移植路径分级时只搬了判定，没搬「已连通后仍朝更高档目标补打」的行为，结果是先经公网见面的对端永远不会升级到 LAN / 网关映射 / IPv6——又因为分级只升不降，差路径会贴到会话结束。现在确认链路后在 3s 窗口内只补打严格更高档的目标（80ms 间隔），窗口过后或无更高目标才转 keepalive。回归用例 `TestLiveUpgradeToHigherTierThenNoDowngrade`（更优路径先堵 400ms 再放开）——它同时也是发现这个缺口的东西。
- **参数不再靠嘴比**：新增 opt-in 测量 `P2P_PARAMSWEEP=1 go test ./core/punch -run TestParamSweepAgainstRivalConfig`，在三种仿真形态上各 8 次对比本地已验证参数与另一套提议参数：出口池已通告 8/8 对 8/8（均值 46ms 对 53ms，属平手）；**NAT4↔NAT4 6/8 对 8/8**（我们的尾时延 23.1s 对 17.9s）；出口池未通告 0/8 对 0/8。结论：喷涂宽度与插座数不是决定项（第三行说明起作用的是出口池通告本身），但**提前升级确有收益**，故 `EscalateAfterMs` 默认 3000→2000。插座数/喷涂宽度不动——仿真器里 `PunchPPS` 是刻意不设限的，而 128/1024/1500pps 是在真实蜂窝 CGNAT（曾把路由器打到全网断连）上换来的，这组对比要留给真机 A/B。
- 顺手修掉三处升级阈值不一致：CLI 早已传 2000、引擎兜底 3000、安卓从未设置因而实际吃到 3000。
- **修掉「断开再接入永久打不通」——四层各有一个独立致死的原因**，逐层证据与离线复现见下。此前症状是：手机/电脑离开房间再回来，打洞层日志显示已 `punched`，但隧道里过不去，只能重启一端。
  1. **打洞层残留 `connected`**：`AddPeer` 命中已存在的 peer 时只换 NATInfo、不清 `connected/endpoint/sockIdx/tier`，于是新一轮 `probeLoop` 第一步就看到「已连接」，直接进 `keepaliveLoop` 朝**上一个会话**的端点发保活，一个探测包都不发。被 NAT 挡住的重连方进不来（进得来就会回 ack），只能空转 `still probing 1153 target(s)` 到 45s 空闲超时。判据是协议本身：候选只在「新发现对端」时发、服务器逐字转发且不重放，所以**已连接却又收到候选 = 对端重启**，据此重置是安全的。离线复现 `TestRejoinClearsStaleLink`（环回）与 `TestNat34RejoinRepunchesAfterPeerRestart`（内存过滤 NAT 模型，唯一能复现「永久黑洞」的那个——关掉重置后 12s 仍进不来，存活端死咬旧地址）。
  2. **隧道条目只记端点、不记公钥**：`remote` 原来只有 `wgEndpoint`，而重连常常是「同 VIP、同端点、只换新 X25519 公钥」，于是 `tunnelPeer()` 误判「已配好」跳过安装，WireGuard 继续对一个没人再持有的旧公钥握手。现在记住**整条已安装条目**（`wgApplied tunnelPeer`）并整条比较，同时回传被替换的旧公钥真正 `RemovePeer`——原先 `onPeerConnected` 里那对 `gonePub/goneEndpoint` 从未赋值，`dropTunnelPeer` 恒为空操作，旧条目会和新条目抢同一个 `/32`。
  3. **握手重试会用旧端点覆盖新配置**：`wgengine.recoverHandshake` 抱着进入时捕获的端点，最多 2.4s 内会把隧道**改回**已经死掉的那个地址，而会话侧以为新地址还在，于是永久不可恢复。现在隧道为每个公钥记 `specs`，重试前发现配置已被更新就退出。
  4. **`tunMu` 串行化**：attach/detach/装 peer 三条序列原先只靠会话锁，`AttachTUN` 甚至不在锁内判 `s.tunnel != nil`；现在整段由 `tunMu` 保护（锁序 `tunMu → mu`，helper 改名 `*Locked` 把约束写进签名）。
- **存活判定只认双向证据**：`lastSeen` 此前被**任何**入向包刷新，包括单向 probe，结果半开路由永远显得活着、`restartPeer` 这条唯一自愈通路失效。现在只有 `PktAck`/`PktData` 续命（我们的保活包本身就是 `PktAck`，健康链路两侧照常互相续命）。
- **路径分级 LAN > IPv6 > 网关映射 > 公网，只升不降**：此前所有直连路径是同质的，公网上的迟到包可以把已经建好的 LAN/映射链路抢回去。现在 `classifyPacketTier` 判定入向包所属路径并禁止降级，升级到更优路径按 `EventPathChanged` 上报；`Punch.PeerRoute(id)` 一并返回类别、端点与**实测往返时延**（按 seq 关联，且要求 ack 来自我们真正探测过的那个地址——否则迟到/换源的 ack 会测出不存在的时延）。
- **网关映射通告（NAT-PMP + UPnP IGD，明确不含 PCP）**：由自家网关钉住的端口不依赖出向流量，对端可以冷启动直连。PCP 未实现——可用的 MAP 请求必须携带网关先前发下的 nonce，而实测这类路由器只响应 NAT-PMP/IGD，无 nonce 的 PCP 只是白耗预算。`Candidate.upnp_addr` 为新增字段（带自己的端口，故不塞进 `public_addr` 的裸 IP 逗号串）。
- **IPv6 双栈探测与直连**：检测期并行开一个 `udp6` 插座探测全局可达地址，只有拿到 global unicast 映射才保留该插座（作为池索引 `-1`，因此 `connFor()` 成为唯一取插座入口，顺带消掉最后一处可能越界 panic 的裸 `p.Conns[idx]`）。策略在**两侧都有** v6 地址时才规划 ipv6 目标；`Bind.Ingest` 之前用 `To4()` 判地址族，导致**所有 IPv6 入包被直接丢弃**，一并修正。`--no-ipv6` / `Config.EnableIPv6`，安卓显式开启（gomobile 的 `Config()` 是零值结构而非 `Defaults()`，不设即关）。
- **STUN 编码对 IPv6 的修正（RFC 8489 §14.2）**：`SetXORMappedAddress` 先 `ip = ip.To4()`、再对 nil 结果调 `To16()`，于是 v6 反射地址被编成长度 0 的属性——我们自建 STUN 服务器发给 IPv6 对端的响应等于没带地址。同时 XOR 掩码此前是「cookie + 4 字节零 + TID[0:8]」（编解码两侧自洽因而测试察觉不到），规范是 cookie 紧接 96 位事务 ID。
- **分配器特征被测量并据此定向**：`AnalyzeAllocation()` 并发采样把分类细化为 port-preserving（映射端口 = 本地端口 + 常数偏移）与窄块 PBA，二者经 `Candidate` 通告；cone 侧据此要么直接算出对端整池端口（`preserve` 腿），要么在块内密集扫描并逐轮错相位（`pba` 腿），而不是把预算扔进 1..65535。**未测出即不启用也不通告**；旧的单 socket 顺序测量被同一个分析器取代。
- **出口池轮转窗**：`SprayIPs(max, round)`——池大于单轮预算时此前永远喷同一个对齐窗口，块外地址再多轮也碰不到（实测 5 轮只覆盖 /28 里 16 个地址中的 5 个）。现在第 0 轮从采样地址所在窗口起，其后按整窗轮转，`total/budget + 1` 轮内覆盖全池；通告宽于 `/20` 的块在消费侧同样忽略。
- **同 LAN 判定改用真实子网**：`enumerateLocalAddrs()` 枚举本机各网卡（跳过 loopback/link-local），`Candidate.private_cidrs` + `extra_private_addrs` 让「宣布的子网包含双方地址」而非「比前三字节」决定同网——运营商 `/29`、企业 `/21`、多网卡主机原来一律判错。子网只做加法，不撤销旧兜底，因此老对端行为不变。
- **单信令服务器配置探测点 + 锚点重通告**：`p2p server --stun-servers` 经 `MsgWelcome` 下发，客户端与本地配置去重合并（首检已跑完才拿到信令，故作用于此后每次检测，含重连路径）；长期打不通时引擎每 10s 触发 `OnRefreshNeeded`，会话以 `MsgPunchSync`（按 `target_id` 单播）重发本机当前出口地址，载荷可为完整候选或轻量 `anchor_addr`。
- **CLI 收束**：`p2p up <server[:port]> <room>`、`p2p://[user:secret@]host[:port]/room?tls=1&stun=…`、位置参数可后置、`--help` / `--help-advanced` 分层；旧的 `p2p client mesh …` 保持可用（现有 `bin/run-win-tun.cmd`、部署单元与文档都用它），`cli_test.go` / `main_test.go` 覆盖两种入口。
- **测试与工具链**：新增 `core/punch/rejoin_test.go`、`core/punch/tier_test.go`、`core/stun/message_test.go`、`core/stun/upnp_test.go`、`core/stun/local_test.go`、`core/signaling/server_test.go` 及隧道重连用例；每条新规则都做过「改回去必挂」的对照。修掉两处 `go test -race` 报出的真实竞态（`signaling` 的无锁 `bytes.Buffer`、`FakeTUN.raw` 跨线程读写）。新增 GitHub Actions `ci`：开发机无任何 C 工具链（`CGO_ENABLED=0` 且无 gcc/clang/zig），`-race` 在本地**根本跑不起来**，因此该门禁从「口头通过」变成每次 push 客观执行，并顺带交叉编译 linux amd64/arm64、windows、android arm64。
- **明确未采纳**（另一实现里有、但我们按证据拒绝）：检测超时 350/700ms（蜂窝首包常超 400ms，正是已取证过的误判根因，保持 1200/1200）、`note()` 拒收单向 probe 更新端点（会造成陈旧路由）、以及手机端 192/512/60ms/2000ms 的参数改动——今晚「同秒建链、0% 丢包」是在 128 插座 + 1024 喷涂上跑出来的，换数字需要新的测量而不是合并。
- 文档：`docs/开发文档.md` 与 `README.md` 清零对**现行架构**的中继描述（历史版本条目保留），补 §6.6 客户端单 socket 分流、修正 `Candidate` 字段表（删掉从未实现的 `pool_ports`）、写明候选即「新发现」信号与只升不降/双向续命规则。

## v0.28 (2026-11-25)
- **出口池通告：把「侥幸采样到正确 IP」变成确定命中**。按目的地换出口的运营商 CGNAT 只会把它出口块里的**少数几个**地址露给 STUN，而**它朝某个对端真正使用的那个地址往往不在采样集里**——现场样本里 STUN 探到 4 个地址，对端方向的第 5 个始终采不到；这不是观测点不够多能解决的（选哪个出口由运营商按目的地决定，单服务器没有足够落点，加 STUN 也只是继续采样到同一簇的几个）。改法：硬端把自己全部采样地址（含主映射）的**最长公共前缀**算成一个 CIDR 通告出去——`stun.Detection.CoveringPool()`，样本不足 2 个 IPv4、或 LCP 短于 `/20`（簇太散不像同一个运营商块）一律返回 nil **不通告**，绝不甩出荒谬的范围。token 拼在 `Candidate.PublicAddr` 的逗号串尾部，因此**旧服务器逐字转发、不需要重新部署**，旧 peer 按 IP 解析失败就自动忽略，属于纯增量。cone 侧 `punch.NATInfo.SprayIPs(cfg.SprayIPMax)` 先把采样地址照旧喷一遍（通告只**加宽**目标集，绝不替代），再把整块展开，块内地址数受 `Config.SprayIPMax`（默认 64）封顶，防止一个误通告的 `/24` 把生日攻击乘成洪水。放开目标数的代价是算得出来的：`64 × 1024` 就是六万多个目标一轮，所以这条改动必须和下面的 `PunchPPS` 一起看，而不是单独调大。
- **`--punch-pps`（默认 1500）是安全底线，不是性能选项**：目标集变成「候选 IP 块 × 端口窗口」之后一轮就是几万个目标，不限速地猛灌会**打穿家用路由器的 NAT 会话表和网卡 TX**——实测发生过，代价是整网断连而不是本应用变慢。现在 `probeLoop` 按 `1/pps` 的时隙逐个下发（`nextSend` 递增调度，等待时同时监听 `done` 与 `stop`，所以限速不会变成「停不下来的发包循环」）。EasyTier 级的硬对称打洞也就几千 pps、几秒内命中，限速不损成功率；`scripts/nat34-check.sh` 默认带 `--pps 800`。
- **误判自愈 `--escalate-ms`（默认 3000）**：蜂窝对称 NAT 的「第二个目的地」探测有时会重复返回同一映射，于是被判成 cone，而 cone 计划只给一个公网目标、**永不重掷**——一次误判就把链路永久困在中继上。现在软计划跑满 3 秒仍未连通就重新规划成 hard（plant + spray），并且**把本机自己也按对称对待**：本机自己误判成 cone 时从来不会 plant，对端就只有一个外部端口可撞，两侧都可能抽风所以两侧都要兜。真正是 cone 的网络此刻早就连上了，升级只多花一点受限速保护的流量，换来「分类偶发错误不再等于永久失败」。离线复现：`TestNat34EscalatesMisdetectedCone` 1.57s 命中。
- **修掉一个反直觉的目标 socket**：`predicted` 与 `block` 两条腿原来按 socket 池轮转发送（`Socket: k`），可是对端 plant 的时候瞄准的是**主 socket 的公网端口**——从其它 socket 发出的探测会被对端那个映射的过滤器直接丢弃，发得越卖力越像在干活，实际一条都到不了。现在这两条腿固定走 `Socket: 0`，只有 plant 腿（本机自己是硬端、需要铺开自己的映射）才使用池。
- `nat-check` 新增 `egress pool:` 一行，直接打印本机将要通告的出口块；配合 `candidates` 就能判断「对端有没有可能覆盖到它的真实出口」，不用等打洞失败再猜。`scripts/nat34-check.sh` 把这行收进诊断输出，排障建议也从「加更多 STUN」改成看 `egress pool` 是否出现。
- 测试：现场样本（换出口的蜂窝 CGNAT 与只换端口的 IP-stable 对称 NAT）直接喂给**生产函数** `CoveringPool` 并断言前缀；补 `buildCandidate` → 线上字节 → `candidateToNAT` → `SprayIPs` 的完整往返（不手搓中间结构）。`core/punch/nat34_test.go` 里 NAT3↔NAT4 的「采样未覆盖 + 有通告」实测 0.26s 建立直连，8 IP 大池 2.36s；负向对照「未采样 + 无通告」8.01s 仍打不通（证明命中来自通告的块而不是过滤被绕过）。**NAT4↔NAT4 只按 best-effort 断言**（两端都是严格对称过滤＝双重生日碰撞，6 次里偶有 1 次不中），不声称必通；验收目标 NAT3↔NAT4 才是被严格保证的那条。

## v0.27 (2026-11-24)
- **多候选 IP 宽喷不再被 socket 池开关顺带关掉**：`planTargets()` 的「硬对称」分支整体挂在 `PredictionSockets > 1` 上，而 `--punch-sockets 0`（关池）会把这个分支一起跳过——可宽喷那条腿**只用主 socket**，恰恰是打穿「按目的地轮换出口 IP」的 CGNAT 的唯一手段。现在 plant / block / step 对角线这三条池相关的腿各自按池大小门控，宽喷无条件规划。回归用例 `TestPlanTargetsSprayWithoutPool`。
- **对端报了 PortStep 也照样宽喷**：step 对齐的前提是出口 IP 稳定，轮换型 CGNAT 不满足，所以对称对端即使测出 step，step 对角线也只能当**额外一份赌注**，不再作为独占分支把宽喷顶掉（原逻辑 `else if` 就是这个互斥）。反向保护 `TestPlanTargetsConeStepDiagonal`：双方都是 cone 且测出 step 时仍走廉价对角线，不做宽喷。
- **认不出来的 NAT 一律按硬对称处理**：新增 `isHardNAT()`，把 `unknown` / `blocked` 与 `symmetric` / `unmeasurable` 同等对待。之前分类含糊会掉进 cone 快路径，等于**悄悄丢掉了对称 NAT 本来需要的遍历**，最后无声退回中继；现在是失败安全地走激进路径（plant+spray 是 cone 的超集， cone 对端仍会被普通公网目标打通，不亏）。同时删掉 `PortPrediction` 那条单 socket 的 PortDelta 老式扫描分支，池化的 plant+spray 已覆盖。
- **一个 `--stun-list` 条目可以贡献多个观测点**：新增 `stun.ResolveAllUDPAddr()`，把主机名的每条 IPv4 A 记录都当成独立目的地去探测（多宿主 / 负载均衡的公共 STUN 一个条目就能多枚举几个出口），`secondaryAddrs()` 随之去重。IPv4 字面量原样返回、不依赖 DNS（`adb shell` 那类无解析器环境不受影响），解析失败回退单地址解析，只会更好不会更坏。运维含义：与其逼用户抄一堆 IP，不如给一个多 A 记录的域名。
- **`nat-check` 补上同一套能力**：以前只有 `connect` / `mesh` 认 `-stun-list`，现在 `nat-check` 也认，并新增一行 `candidates: [...]` 打印本机在该组观测点下暴露的全部公网出口 IP。调网络时先看这个数字：**candidates 只有 1 个**要么是真 cone（没事），要么是轮换 CGNAT 没被现有 STUN 列表枚举到（需要加观测点）。
- **对称对端只有一个候选 IP 时给可执行提示**：SDK debug 日志会明确说「该对端是 symmetric 但只暴露一个候选出口，若退回中继请为它所在网络加 `--stun-list` 观测点」，把「打不通是玄学」变成有指向性的下一步。
- **真机验证工具**：新增 `scripts/nat34-check.sh`（两台机器各自跑同一个 `--server`/`--room`，逐轮报本机 NAT 类型、是否 `connected via punched`、建连耗时、命中并取胜的对端端点、候选 IP 数；把「某一次侥幸成功」变成 N/N 的成功率账）与 `scripts/cloud-symtest.sh`（在云服务器上用一个临时 netns + `MASQUERADE --random-fully` 造出**真·按目的地轮换端口**的对称 NAT，和另一个真实网络的 cone 客户端跨公网做 NAT3↔NAT4，不需要手机）。**前提：做 SNAT 的那台机器不能同时是信令/STUN 服务器**——命名空间里的客户端发往宿主机自身公网 IP 的包会被本地投递、不从 `eth0` 出，`MASQUERADE -o eth0` 永不触发，测到的是回环而不是端口轮换（Docker 同理），所以要么信令另起一台主机，要么这一侧仍得用真设备。后者会动共享主机的 netfilter：作用域限定在专用链和 veth 子网，并由 `trap cleanup EXIT` 必回滚，脚本头部写明「先读再跑」。**两个脚本都不落任何管理端点**——SSH 主机与端口只能从参数或 `P2P_SSH` / `P2P_SSH_PORT` 环境变量传入。
- 测试：新增 `core/punch/nat34_test.go`（纯内存 NAT3↔NAT4 模型驱动**真实** Punch 引擎，带负向对照——对端出口 IP 不在候选集内时必须打不通，证明宽喷是真命中了轮换地址，而不是严格过滤被绕过）以及 `ResolveAllUDPAddr` / 候选枚举 / 上述三条策略门控的用例。

## v0.26 (2026-11-23)
- **修复 NAT 类型误判**：对称判定要往「第二个目的地」发一次 STUN，代码写的是 `server 端口+1`；而实际部署的信令+STUN+中继只监听一个 UDP 端口（腾讯云安全组也只放行了 8080），那次探测必然无应答，于是**任何 NAT 都被记成 `port_restricted_cone`**——对称 NAT 拿不到 `PortDelta`、也永远不会触发对称策略。现在备选目的地列表为「服务端 port+1 + 公网 STUN（`stun.miwifi.com:3478`、`stun1.l.google.com:19302`）」逐个实测：同一个 socket 在两个目的地拿到不同映射即判 `symmetric` 并测出 delta，拿到同一映射才判 `port_restricted_cone`，全都无应答则新增 `unmeasurable`（不再当作 cone 蒙）。`Detection.Method()` 把判据本身暴露出来，`nat-check` 与 SDK debug 日志都会打印「第二个目的地 X 给出的映射不同/相同」。
- **中继接通后不再终止直连探测**：`probeLoop` 原来只要链路 connected（哪怕是中继）就转 keepalive，直连目标只发一轮（一次突发）就永久停止；而对称 NAT 的映射是按秒轮换的，一轮根本撞不上。现在中继状态下每 1 秒继续扫描直连目标（同时保留中继 keepalive），直连一旦命中就升级为直连；3 分钟仍无直连才认中继。
- **链路只升不降**：`peer.note()` 取代 `classifyTransport()`——已确认的直连端点不会被中继上的 keepalive 覆盖，否则隧道会在直连与中继之间来回摆。
- 疑似对称（`symmetric`/`unmeasurable` 且没有实测 delta）时，端口预测窗口从 4 扩到 12，覆盖 CGNAT 的端口漂移。
- `wgengine.Tunnel.Dump()` 对 `private_key` / `preshared_key` 脱敏：调试日志在手机上会显示在应用自己的日志页里，之前实测泄漏过 WG 私钥。

## v0.25 (2026-11-23)
- **Android Demo 重写（逻辑 + 界面）**：界面换成 Compose + Material 3，分「总览 / 节点 / 工具 / 日志」四页，参数集中在设置面板（含 `legacyMesh` A/B 开关）。
- **一台设备只有一个会话**：会话、节点表、隧道开关统一由进程级 `MeshController` 持有（StateFlow + 事件通道 + 2 秒心跳快照），`MeshVpnService` 不再自建 Session。旧版 Activity 与服务各建一个会话，同一台手机上有两个虚拟 IP 互相打洞，界面显示的链路也不是真正在跑的那条。
- **虚拟网卡与房间解耦**：界面开关只调 `closeTUN()`（会话保持），离开房间才 `disconnect()`；`MeshVpnService` 退化为能力提供者，只注册 `protect(fd)` 与 `Builder().establish()` 两件事到 `VpnBridge`。
- **修正描述符交接 API**：`ParcelFileDescriptor.detachFileDescriptor()` 不是公开 API（编译不过），改用公开的 `detachFd()`；交出后由 Go 关闭，Kotlin 侧不再关。
- **重新 protect 的时机写进流程**：`setSocketProtector` 在虚拟网卡建立之后再调一次——接口一出现默认路由就归 VPN，mesh 的 UDP socket 若不当场摘出隧道，打洞包会绕回自己。
- **连通性自测改为真走隧道**：删掉 `InetAddress.isReachable`（Android 上不保证发 ICMP，且应用 socket 未走隧道会假阴性），改成系统 `/system/bin/ping` 解析 RTT/丢包 + TCP 7000 往返计时；旧的 Kotlin 逐包桥接文件（`MeshClient.kt`、`AppBus.kt`、`MeshConfig.kt`、`activity_main.xml`、`styles.xml`）随之下线。
- 构建：工程离线可编译（`--offline` 用缓存里的 Gradle 9.1.0 与本地已缓存的 Compose 组件；Compose 编译器插件用 `resolutionStrategy.eachPlugin` 直接指到 `compose-compiler-gradle-plugin`，因为插件 marker 不在缓存里）。`:app:assembleDebug` 通过。

## v0.24 (2026-11)
- 数据面换成 WireGuard 隧道：打洞完成后在同一个 UDP socket 上跑 WG，发现帧与隧道帧按首字节分流，IP 流量不再逐包 AEAD + mesh 转发。回环实测每包分配从 6.8 KB/34 次降到 0.3 KB/6 次，1420 字节包吞吐 14–18 万 pkt/s（≈1.6–2.0 Gbit/s），丢包 ≤0.07%。
- 建连不再等 5 秒：WG 的 initiator 由两端 PeerID 排序唯一决定，只有一端发握手；另一端配晚了的坏顺序由 600ms 看门狗重开握手，首包实测从 5.2s 降到 ~1ms（坏顺序 ~0.6s）。
- SDK 新增 `OpenTUN(mtu)` / `TUNName()`（桌面自己创建并配置虚拟网卡）；`AttachTUN(fd, mtu)` 改为把描述符直接交给 WG 接口读写（Android 走 `CreateUnmonitoredTUNFromFD`），不再有逐包桥接。Android 侧的 fd 归 SDK 所有：调用返回后（无论成败）描述符已由 Go 关闭，调用方再关一次会误伤已复用的 fd。
- Android Demo 的 `MeshVpnService` 只剩一次 `attachTUN(pfd.detachFileDescriptor(), mtu)`：删掉 tun 读循环、逐包 IPv4 解析、`sendToIP`/`broadcast` 转发和 ICMP 内核兜底/复探那一整套 Kotlin 桥接（约 200 行），`Ipv4.kt` 随之下线；本机 ICMP 由内核应答，TCP 7000 直接监听即可从虚拟网访问，「用户态协议栈」开关对隧道无效（仅记一条日志）。Android WG 接口的 MTU 由请求值上报（`tundev.fixedMTU`），避免依赖应用可能无权的 `SIOCGIFMTU`。
- CLI `p2p client mesh --tun` 默认走 WG 隧道；新增 `--legacy-mesh`（SDK 为 `Config.LegacyMesh`）退回旧 mesh 网桥，便于真机 A/B 对比与回滚。
- 中继链路暂不进隧道：WG 直接向端点写原始帧，中继只认自己的分帧，因此 relay 节点仍走旧路径；对称 NAT 打不通直连的场景留待后续。

## v0.23 (2026-08)
- CLI 客户端与服务端合二为一：新增统一 `cmd/p2p`（`p2p server` / `p2p client ...`，并接受旧式 `p2p mesh/connect/nat-check` 子命令）。
- 构建产物保留 `p2p-server` / `p2p-client` 兼容副本（同一二进制按 `argv[0]` 自动识别角色）。
- 服务器新增 `--verbose`：输出房间创建、成员加入/离开、拒绝原因等详细日志。
- Linux TUN 模式新增 iptables 放行规则：允许虚拟子网经 p2p0 入站/转发的 TCP/UDP/ICMP，修复 Linux 云主机默认防火墙导致 iperf3、TCP 服务无法访问的问题。
- Android Demo 修复自 ping：发给本机虚拟 IP 的 ICMP echo reply 不再丢弃，而是注入 VPN 接口让内核 ping socket 收到。
- netstack 增加 TCP 用户态转发能力（Android 用户态协议栈场景使用），可把入站 TCP 转发到本机 `127.0.0.1:同端口`。
- 桌面 TUN 默认保持内核 TUN；新增 `--userspace-stack` 测试选项，显式开启时才使用用户态协议栈。
- Android Demo 默认改为内核 TUN（“用户态协议栈”默认关闭），与 Windows/Linux 默认行为一致；仍保留开关供测试。
- Android ICMP 改为“内核优先、应用层兜底”：先注入 TUN 等内核回包，超时未回才由应用层代答，并定期复探内核。
- Android Demo 改为 Go 原生 TUN 桥接：TUN 读写直接由 Go SDK 完成，不再每包走 Java/JNI 拷贝，提升 iperf3 吞吐。
- Android Demo 构建时自动把最新 `android/p2p.aar` 同步到 `android-demo/app/libs/p2p.aar`，避免测试用旧 AAR。
- 信令服务器断开时客户端现在会收到 `EventError` 提示（已有 P2P 数据链路保持可用，便于诊断“服务器断开后客户端仍连着”的现象）。

## v0.22 (2026-08)
- 实现单播端到端加密（E2E）：应用载荷在源节点用目的节点密钥加密，中间节点只能路由不能解密。
- 新增 `cmd/gencert` 自签名证书生成工具，简化信令 TLS 启用。
- 新增 `cmd/stress` 本地数据面压测工具（临时信令 + STUN + 双 Session 吞吐测试）。

## v0.21 (2026-08)
- P5：新增 C ABI 头文件、C# P/Invoke 设计、iOS/macOS 接入设计文档。
- 文档：更新 `docs/开发文档.md` 至 v0.21，补全路线图状态。

## v0.20 (2026-08)
- P6：批量 IO。Linux 使用 `ipv4.PacketConn.ReadBatch`，其他平台回退单包读取。

## v0.19 (2026-08)
- P6：双路径择优。直连与中继并行探测，先通先用，后续直连打通自动切换。

## v0.18 (2026-08)
- P6：新增 `core/fec` XOR 前向纠错原语。

## v0.17 (2026-08)
- P6：mesh 反向路由学习，单播优先走已学路由，泛洪降为兜底。

## v0.16 (2026-08)
- P3：L7 新增 `Ping` / `PingStats`，支持 RTT 与丢包率统计。

## v0.15 (2026-08)
- P3：`Member` 新增 `BytesSent` / `BytesReceived` 连接字节统计。

## v0.14 (2026-08)
- P3：新增 L7 API（datagram / pub-sub / reliable ordered stream）。

## v0.13 (2026-08)
- P6：`core/punch` 热路径改用 `sync.Pool` 缓冲复用。

## v0.12 (2026-08)
- P6：新增 `core/punch` / `core/mesh` Encode/Decode benchmarks。

## v0.11 (2026-08)
- P5：新增 Dockerfile、docker-compose、systemd 单元、`scripts/p2p-ctl.sh`。

## v0.10 (2026-08)
- P4：新增 High-Level API（`HighLevel` / `Peer` / `Connection`）。

## v0.9 (2026-08)
- P1：中继注册加固，信令为每个成员签发独立 relay token。

## v0.8 (2026-08)
- P1：信令 TLS 支持（服务器 `--tls-cert/--tls-key`，客户端 `--tls`）。

## v0.7 (2026-08)
- P2：45s 静默超时检测与自动重打洞。

## v0.6 (2026-08)
- P2：新增 `EventPathChanged` 路径切换事件。

## v0.5 (2026-08)
- P1：服务器限流（`--max-conns-per-ip` / `--max-room-members`）。

## v0.4 (2026-08)
- P0/P1：修复 K1/K2/K3/K4/K7/K8；数据面 X25519 + HKDF + ChaCha20-Poly1305 AEAD。

## v0.3 (2026-08)
- 修复 K5/K6/K9；与全量源码对账。

## v0.2 (2026-08)
- 新增质量属性章节、平台支持矩阵。

## v0.1 (2026-08)
- 初稿：架构、模块设计、协议规范、SDK/CLI、构建、路线图。
