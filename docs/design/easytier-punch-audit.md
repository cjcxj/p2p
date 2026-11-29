# EasyTier 打洞策略对审

> 对审基线：
> - 本项目 `p2p`，分支 `master`，提交 `a21516e`
> - 参考树 `D:\SRC\rust\EasyTier`，分支 `main`，提交 `ea2d6be5`（2026-11-29 从 `a0890336` 快进 24 个提交）
>
> 本文所有行号都在上述两个提交上逐一读文件核实过。EasyTier 路径相对其仓库根，本项目路径相对 `D:\SRC\p2p`。
> 目的不是"谁更好"，而是把两边在同一问题上的取舍摊开，据此决定哪些值得移植。

## 0. 本轮上游更新中与打洞相关的部分

| 提交 | 内容 |
|---|---|
| `ea2d6be5` (#2910) | IPv6 公网地址发现优先用 EasyTier 自建 TCP STUN（仅当 UDPv6 无结果时才试 TCPv6） |
| `5fd772b9` (#2844) | 通告的接口 IPv4 候选比公网候选早 200ms 尝试 |
| `dad0cf46` (#2855) | 拒绝会绕回 overlay 的 UDP IPv6 直连 |
| `4bf3c9e9` (#2877) | 对离线 manual peer 的指数重连退避（最长 60s） |
| `28ab1a9c` (#2884) | STUN 探测超时改为报错而非 panic |

## 1. 架构前提差异（决定了后面很多细节不能照抄）

| 维度 | EasyTier | 本项目 |
|---|---|---|
| 拓扑 | OSPF 网状，节点间可直连 RPC | 单信令服务器，纯 P2P |
| 拿到对端地址的方式 | **按需拉取**：`GetIpList` RPC 现问现答 | **推送**：`MsgCandidate` 经服务器逐条原样转发，不缓存不重放 |
| 打洞能否借道 | 能：已连通的第三方节点可代发包（`MAX_UDP_HOLE_PUNCH_CONNECTOR_ADDRS = 16`，3 遍 × ≤16 地址 × 30ms，见 `easytier-core/src/connectivity/direct/mod.rs:69`） | 不能：中继与中间节点借道已按产品决定删除 |
| 打洞引擎数量 | 三条**并发**：direct / udp punch / tcp punch，各自 5s 采集循环 | 一条 UDP 引擎，内部按策略矩阵分腿 |
| 兜底 | 中继/借道始终在 | 打洞失败即不连接 |

结论：EasyTier 的"少采样、宽限期、慢慢来"是建立在**它有大量落点能持续回灌观测**之上的；本项目只有单信令观测点，必须先靠自身把候选覆盖做厚。凡是依赖 peer 间 RPC 或借道的机制都不在可移植范围内（见 §9）。

## 2. NAT 分类对审

### 2.1 EasyTier

- 观测点**刻意窄采样**：`sampled_servers()` 只取前 2 个 hostname + 其余里随机 1 个（`easytier-core/src/connectivity/stun/collector.rs:590-597`），配 `max_ip_per_domain = 1`。即 ≤3 个观测目的地。
- 单个 socket 对每个目的地发 3 组 CHANGE_IP/CHANGE_PORT 组合 `(F,F) (F,T) (T,T)`，`req_repeat = 2`、`resp_timeout = 3000ms` → ≤9 事务。
- 判定链（`easytier-core/src/connectivity/stun/client.rs:445-500`）：
  - `stun_server_count() < 2` → 直接 `Unknown`；
  - cone = 所有 mapped 地址去重后集合大小为 1（`is_cone()`，`:445-452`）；
  - cone 内部再按 change-IP / change-port 是否有回复分 `OpenInternet` / `NoPat` / `FullCone` / `Restricted` / `PortRestricted`；
  - 非 cone 时若 `public_ips == 1 && usable_stun_resp > 1 && max_port - min_port <= 15`，**另开一个新 socket** 复探一次，端口差非零且 <100 判为 `SymmetricEasyInc` / `SymmetricEasyDec`，否则 `Symmetric`（`:474-493`）。
- 失败/含糊一律 `Unknown`，不猜 cone。重探节奏：不确定 10s，确定 600s；IPv6 循环 60s / 360s。
- TCP 另有一套，但因为 TCP 永远置不了 `real_ip_changed` / `real_port_changed`，只能给出 `OpenInternet`/`NoPat`/`FullCone`/`Symmetric`/`Unknown` 五档。

默认 STUN 列表（`easytier-core/src/config/mod.rs:25-42`）：

- UDP：`txt:stun.easytier.cn`、`stun.miwifi.com`、`stun.chat.bilibili.com`、`stun.hitv.com`
- TCP：`txt:stun-tcp.easytier.cn` + 7 个公网 TCP STUN
- IPv6：`txt:stun-v6.easytier.cn`、`txt:stun-tcp-v6.easytier.cn`
- `txt:` 前缀表示从 DNS TXT 记录取服务器清单

### 2.2 本项目

- 分类与候选采集**严格分离**，这是本项目的一个刻意设计，EasyTier 没有：
  - 分类走同一 socket 的串行比较（`core/stun/nat.go:356-487`），避免"新 socket 把锥形误判成对称"；
  - 候选采集走**独立临时 socket 并发**探测全量配置 STUN（`observeEgressIPs`），结果只并入 `ObservedIPs`，不参与分类。
- 把"换目的地"和"换本地源端口"两个维度分开量化，产出四个可核对的测量值而不只是一个枚举：
  - `PortDelta`（每目的地的端口变化）
  - `PortStep`（每新绑定端口增量，靠多 socket 实测）
  - `PortPreserve` / `PortPreserveOffset`（端口保持型分配器：外部口 = 本地口 + 固定偏移）
  - `PortBlockMin/Max`（端口块分配范围）
- 档位里有 `NatUnmeasurable`（"至少是端口相关的，但没第二个目的地应答，cone 与 sym 从没分开过"）并在策略层与 symmetric 同等对待。
- fail-safe 收口在 `isHardNAT()`：`symmetric`、`unmeasurable`、`unknown`、`blocked` 四类**全部**当硬端走 plant+spray（`core/punch/strategy.go:764`）。

### 2.3 差异结论

| | EasyTier | 本项目 |
|---|---|---|
| 哲学 | 少问快判，用 `SymmetricEasyInc/Dec` 子类赌端口递增 | 多问慢判，用量化测量替代二分类 |
| 观测目的地数 | 3（窄） | 配置全量（`ResolveAllUDPAddr` 把域名展成全部 A 记录，宽） |
| Unknown 之后 | 落到"哪条路都弱" | 强制进最激进路径 |
| 易对称的判定成本 | **一个额外 socket 复探一次** | 多 socket `MeasurePortStep` |

**这里唯一值得学的是"易对称"的廉价判定式**（§8 第 4 项）：`public_ips==1 && max-min<=15` 才追加一次探测，用一次往返换到"能不能做端口预测"的结论；本项目现在每次都跑完整的端口模式测量。

**本项目的宽采样有真实代价**：候选数从 2（headless）到 36（app 手填 + A 记录展开）不等，曾经把一轮打成 36×1024+64×512 = 36864 目标、25s/轮，直接超过连接窗口造成**假超时失败**（已由 `hotIPsPerRound = 4` + 窗口轮转收窄，`core/punch/strategy.go:168`）。EasyTier 因为窄采样不会踩到这个坑。这是采样宽度取舍账上必须记的一笔。

## 3. 候选地址的表达力：本项目独有的一条

- EasyTier 的打洞路径里**完全没有 IPv4 出口池/前缀概念**。在 `easytier-core/src/connectivity/**` 全量 grep `cidr|prefix|pool|subnet|range`，命中的只有域名字符串解析和端口区间；喷射目标类型就是 `Vec<Ipv4Addr>` 具体地址。它对等 gossip 的 `RoutePeerInfo` 甚至**不带公网 IP 列表**（只有 `udp_nat_type` / `tcp_nat_type` / `proxy_cidrs` / `ipv6_public_addr_prefix`），公网地址要远端按需 `GetIpList` 拉。前缀机制只服务于 IPv6 地址租用与代理路由，不在打洞路径上。
- 本项目有 `CoveringPool()`：把采样到的出口地址聚成"**不超过 64 个地址的块里，含样本最多的那一块**"（`core/stun/nat.go:144-200`，等票取更小前缀、同票取更低基址），作为 CIDR token 拼进 `Candidate.PublicAddr` 逗号串通告；对端 `SprayIPs()` 按轮把这个块对齐窗口往前推（`core/punch/strategy.go:225-276`）。

这条是**治"单服务器观测不到对端方向出口 IP"的正解**（现场案例：出口池 `.68.177/.179/.183` 的 /29，真实出口 `.68.181` 从没被任何 STUN 采到过）。EasyTier 靠 mesh 多落点补同一件事，结构上不可移植。

顺带一条教训：`CoveringPool` 早期写法是"全体样本求最长公共前缀"，一个离群地址就能把 /29 撑成 /20（4096 地址，压根喷不完）。

## 4. 喷射方式对审（最值得改的一条）

### EasyTier：由对端扫，且跨轮不重复

- 服务器构造时把 `1..=65535` **洗牌一次**存成 `shuffled_port_vec`（`hole_punch/udp/server.rs:82-83`）。
- 每轮 RPC 请求带 `port_index`，响应回 `next_port_index`，**扫描游标由发起方跨轮携带**，所以同一轮次序列里端口不重复（`server.rs:232-255`）。
- 每轮预算 `max_k2 = rand(600..800)`；`round > 2` 时放大为 `(max_k2 * 2 / round).max(180)`。
- 每个 (port, 通告 IP) 发 **3 包**、包间 sleep 1ms，一轮跑两遍（`server.rs:835-863`）。
- 铺映射的一侧：`UDP_ARRAY_SIZE_FOR_HARD_SYM = 84` 个 socket，每 socket 3 包，每 200ms 一轮；双易对称用 25 个 socket + `DST_PORT_OFFSET = 20`（`hole_punch/udp/client.rs:38-41`）。

### 本项目：两端各自规划，每轮重掷

- `planTargets()` 在两端**各算各的**同一份矩阵（`core/punch/strategy.go:346`），腿序为 `lan → ipv6 → public → upnp → predicted → preserve → plant → block → pba → spray`。
- plant 腿 128 个 socket 全指向对端通告地址；spray 腿 `distinctPorts(1024)` **每轮重新随机**、每口 1 包，只在 socket 0 上发（`core/punch/strategy.go:594-611`，日志里的 `re-rolled each round`）。
- 参数默认：`PredictionSockets = 128`、`SymmetricSpray = 1024`、`ProbeIntervalMs = 200`、`PunchTimeoutMs = 4000`、`PunchPPS = 1500`（`sdk/config.go:124-134`）。

### 差异的量化

同样跑 3 轮（`public_ips` 取 1 时最好算）：

| | 每轮覆盖的端口 | 跨轮是否重叠 | 每口包数 |
|---|---|---|---|
| EasyTier | ≈1400 个不同口（`2 × max_k2`，游标前进） | **不重叠**，游标跨轮携带 | 3 |
| 本项目 | 1024 个（`distinctPorts` 重新掷） | **会重叠**，每轮独立同分布 | 1 |

本项目 3 轮的累计去重覆盖 = `64512 × (1 − (1 − 1024/64512)³)` ≈ **3030 个口**，而 EasyTier 3 轮是 3700+ 个**互不相同**的口且每口 3 包。

两边的形状是一组对偶取舍：**"口少而每口多打几包" vs "口多而每口只打一包"**。本项目选后者有依据（cone 侧入包过滤按四元组，一次就够建映射），且本项目的 spray 目标集可以扩到整簇 CIDR 而 EasyTier 只能打在通告的具体 IP 上——这是本项目换到的一侧优势。但**跨轮重掷造成的重复是纯浪费**：端口空间有限，游标化即可零成本消除。

## 5. 发包预算与自我防护

| | EasyTier | 本项目 |
|---|---|---|
| 手段 | **禁止并发**：全局 `UdpSymPunchLock` 用 `try_lock()`，拿不到就直接回 `busy_signal_error` 放弃这一轮（`server.rs:311-342`）；另有 `admission: RwLock` 与 ≤4 个 punch listener | **摊平速率**：全引擎共享 `PunchPPS = 1500` 时隙预算（`core/punch/punch.go:174`），round≥2 的 plant 腿按 1/8 错峰轮转（`strategy.go:39-41`） |
| 治的病 | 对称打洞并发时新建映射速率翻倍 | 同一件事，以及整机网卡/路由器 conntrack |

本项目曾因 spray 腿**零限速**打爆家用路由器的 NAT conntrack 表，导致全网断（已记为安全底线）。CGNAT 的真实约束是"**每秒新建映射数**"，而 1500pps 摊给 2 个 peer 仍然是 2 场同时开打的映射申请，只是各自慢一半。**"不允许并发"比"允许但均分"更贴合这个约束**，这是 §8 第 2 项的由来。

## 6. 定案、绑路与善后

### 6.1 成功判据

- EasyTier **两段式**：recv 任务抓到 `tid` 已注册的 HolePunch 包 → **先停 recv 循环、先删 map 表项、再把 socket 移交**给消费者（`socket_array.rs:106-118`）→ 用这条 socket 跑 `SYN(conn_id, magic)` / SACK（200ms 重发、3s 超时）→ 升级为 Tunnel → 之后还要 `HandshakeRequest{magic}` + Noise 才算数据面。
- 本项目**一段式**：`PktProbe` / `PktAck` 一发一收即 `connected via punched`，WG 数据面跟随获胜 socket（`SendWireGuard` 按 peer endpoint 选 `Conns[sockIdx]`）。

### 6.2 用入包证据改写外发目标

- EasyTier：connect 时登记 `PendingUdpSessionConnect{expected_addr, magic, control}`；一个源地址等于 `expected_addr` 的入包会把 `HolePunch{recv_addr}` 推进控制通道，SYN 等待循环**立刻**朝 `recv_addr` 重发而不等定时器（`socket/udp/layer.rs:335-358`）；cone 侧还会把包同时发给"信令地址"和"观测地址"并去重（`server.rs:772-832`）。会话密钥只在 magic 匹配的 SACK 时才搬，所以重定向不削弱校验。
- 本项目 **已经具备**：`note()` 用入包地址刷新 `ps.endpoint` / `ps.sockIdx`（`core/punch/punch.go:1062`），且 read loop 从引擎启动就在收，等价于 EasyTier 的"在 listener 选择阶段就登记观察"（`select_punch_listener` 在 `server.rs:265`，其中 `:280` 调用 `prepare_hole_punch`（实现 `:489`））这一整个提交。
- 本项目还多一条 EasyTier 没有的**永不降级**规则：链路已确认在 LAN / UPnP 档时，公网口上的迟到包不许把它拽回慢路（`core/punch/punch.go:1052`，档位表 `strategy.go:627-633`：`public 20 < upnp 30 < ipv6 40 < lan 50`）。

→ **这一项不算待学，已在。** 唯一可补的小点：本项目后续的持续探测仍只朝"通告地址"打，没有把"观测到的源地址"作为一条额外候选加进计划里。

### 6.3 keepalive 与放弃语义

| | EasyTier | 本项目 |
|---|---|---|
| 保活 | **自适应**：`1<<backoff_idx` 秒，UDP punch/direct 上限 32s，TCP punch 恒 1s，多于一条链路数据活跃时强制 1s；连续 5 次丢判死（`peers/conn/peer_conn.rs:476-485` 上限分档、`peer_conn_ping.rs:150` 退避式间隔、`:310` 有流量时强制 1s、`:295` 连续 5 次丢判死） | 固定 15s（`core/punch/punch.go:51`） |
| 放弃 | 永不放弃，退避向量 cone `[1000,1000,2000,4000,4000,8000,8000,16000]`ms、sym 到 `64000`ms；失败**回滚**退避档位与 round 以便快速重试（`connector.rs:184-213`） | `PunchTimeoutMs = 4000` 窗口 + 两档升级 `escalateStage`（>2s 重判对端、>6s 才重判自己并展开 plant 池，`core/punch/punch.go:605-614`）；SDK 层 `TimeoutSec(15)+5s` 报 `connect timeout` |
| 抑制 | 只对 `InvalidServiceKey` 拉黑 3600s，`Timeout`/`RemoteRejected`/`Transport` 一律继续退避重试；direct URL 300s 黑名单（`direct/mod.rs:63-64`，`udp/runtime.rs:154-167`） | 无黑名单，靠 PPS 与升级窗口兜 |

放弃语义的差异是**产品定位差**（App 必须给结果 vs 常驻节点要自愈），不是对错。但"只拉黑一类错误 + 退避可回滚"这条组合，本项目在长跑节点场景下确实缺。

## 7. 生命周期与长跑健壮性

这些是一个从零写的引擎在"节点跑几天"之后才会踩到的：

1. **监听器两段式退役**：5s 清扫线程把 `last_active < 40s` **或** `last_select < 30s` 的留下，其余挪进 `retiring` 集合，再由 `drain_retiring_listeners` 逐个 `abort_all` + join 后停掉（`server.rs:392-413`、`:727-745`）。在途打洞不受影响是因为记录和 socket 都是 `Arc` 克隆，`running = false` 把它们从所有查找里排除。并且 `last_active_time` **只在 `conn_count() != 0` 时前进**——有流量的监听器永不被扫掉。
2. **move-before-publish 的 socket 所有权**：先把 recv 循环停掉、把 `socket_map` 里该 `local_addr` 表项删掉，**再**推给消费者（`socket_array.rs:106-118`）。不这么做会出两种静默故障：数组的 recv 循环继续从一个已交出去的 socket 上抽包；以及旧 guard 的 `Drop` 按地址删表项时，把**重新绑定到同一端口**的新 listener 删掉——而 `create_port_bound_listener(port)` 恰恰会重绑刚打中的那个口（`server.rs:966`）。
3. **握手失败的 socket 归还池子**而不是丢弃，并只补被消耗的槽位（`udp/client.rs:225-228`、`:331`）。
4. **端口预测钳制**：`base_port_num` 先校验落在 `1..=u16::MAX`，再 `max(1)` / `min(u16::MAX)` 收边、空区间直接 bail——此前 u16 回绕会产生端口 0 并让**整个预测区间作废**（`server.rs:165-181`，端口偏移钳制见 `client.rs:42-49`）。
5. **每个 spawn 的任务都是 `AbortOnDropHandle`**；用 `Weak` 让 JoinSet 收割器不反向延长集合寿命；`defer! { remove_intreast_tid(tid) }` 保证迟到的命中不会把 socket 挂在一个已死的 tid 上；`PendingUdpSessionGuard` 在所有提前 return 路径上注销登记。
6. **全程单调钟**（`quanta::Instant`），从不用墙上时间做超时判断——对时钟跳变和夏令时免疫。
7. **NAT 不再对称时重置旧的 socket 池**（`connector.rs:404-406`），避免升级完降级不回。

与本项目已记录的一条经验同构：「任何"通知触发重规划"的机制，其节流状态必须放在跨循环存活的对象上，否则重规划本身会重新武装节流，形成自激」（曾造成单 peer 3 分钟 3968 次 plan、WG peer 每 17ms 删建）。上面 1/2/3 是同一类错误在资源所有权维度上的表现。

## 8. 测试与验证策略

### EasyTier 的做法

- **接缝化到骨子里**：`UdpHolePunchRuntime` trait 提供 `bind_udp` / `resolve_udp_public_addr` / `create_listener` / `create_port_bound_listener` / `connect_with_socket`（`udp/runtime.rs:313`）。架构文档明写"Core 不做真实 OS socket 操作"（`docs/core-architecture.md:617`）。mock 是**每个测试模块自带一套**（`server.rs:1042`、`client.rs:622`、`socket_array.rs:235`、`runtime.rs:380`、`binding.rs:476` 各有一份 `MockSocket`），不用共享 mock crate，且测试里跑的是真实的 `UdpSessionLayer`，也就是会话/移交逻辑没被打桩。
- **虚拟时间闸门**：所有生产 sleep 走 `crate::foundation::time::sleep`，该模块在 `cfg(any(test, target_os = "wasi"))` 下换成 deadline 注册表（`foundation/time.rs:7-12`、`wasi/time.rs`），配合 `#[tokio::test(start_paused = true)]`，让"过期清扫"类测试零墙上时间（`cleanup_expires_abandoned_listener_registration`，`server.rs:1389`），全仓 `start_paused` 实测 29 处在用。
- **断因不断果**：不止断言"通了"，还断言**该不该发生**——`cone_punch_does_not_bind_or_resolve_before_listener_rpc_succeeds` 断言信令成功前 `bind_count == 0`（`client.rs:833`）；`sym_to_cone_replenishes_candidates_after_connected_socket_is_dropped` 断言每轮 `bind_count` 精确增长（`client.rs:1138`）；`cancelling_cone_connect_releases_socket_and_receive_task` 用 `Weak::upgrade()` 变 None 做**泄漏测试**（`client.rs:918`）。另有 `predictable_sender_uses_valid_boundary_ports`（`server.rs:1655`）、`predictable_sender_keeps_packet_budget_with_multiple_public_ips`（`:1702`）、`symmetric_packet_sender_returns_next_port_index`（`:1737`）三个直接钉死预算与游标的用例。
- **黄金形状测试**：把线上协议字节钉死，`builds_syn_and_sack_packets_without_changing_wire_shape`（`socket/udp/tests.rs:2446`）、`v6_hole_punch_packet_preserves_preferred_source`、配置反向兼容 `config/toml.rs:1408`。
- **调度策略**：`.config/nextest.toml` **不配 retries**（flaky 不许被掩盖），只对"碰主机级接口/路由/BPF 状态"和"要求 100ms 内回包或吞吐下限"两类用例标 `threads-required = 'num-test-threads'` 独占 + `priority = 100` 先跑；`subnet-proxy` 组限 8 并发；`slow-timeout 60s`。
- **e2e 是真的，但不打洞**：Linux network namespace + veth + bridge 起真实实例（`easytier/src/tests/three_node.rs:119`），用 `ping_test` 断言；绝大多数 e2e 测试**显式关闭打洞**（`three_node.rs:2934`）。CI 的测试 job 只有 ubuntu-latest（`nextest`），跨 OS/arch 的矩阵只做 `cargo check`/build。UPnP 测试对真实 `miniupnpd` 跑。跨版本兼容测试存在但被 `#[ignore]`（用环境变量拉起一个已发布 v2.6.4 二进制），不在 CI 里。

### 本项目已有的

- 内存 NAT 仿真（`core/punch/nat34_test.go`）：真 `punch.Punch` 跑在带 `sentTo` 过滤的模型上，5 类 NAT4 谱系、池大小 1–8 扫描、可靠性 12 连跑、正负对照、NAT4↔NAT4 best-effort。
- 每条修复都要求"改回去必挂"的对照实验（4 条重连回归全部做过）。
- 离线参数对比 `TestParamSweepAgainstRivalConfig`（opt-in `P2P_PARAMSWEEP=1`）。
- CI 跑 `-race ./...` + linux amd64/arm64、windows、android arm64 交叉编译。

### 本项目的已知短板（且 EasyTier 恰好治）

- 超时断言全是墙上时间：`deadline := time.Now().Add(raceAwareBudget(20 * time.Second))` + `time.Sleep(15ms)`（`core/punch/nat34_test.go:271-280`、`:467`、`:587`）。两个测试二进制并行时三条用例**假 FAIL** 已发生过两次。
- 仿真里 `PunchPPS = 1000000` → 槽位 1µs，而"每包睡一个槽"的实现会白睡 ~1ms，把限速器放大成 75 倍慢（`TestNat34ConvergenceReliable` 0.79s → 59.44s）。**根因是同一个**：测试跑在真实时钟上，于是被测逻辑与被观测的粒度混在一起。
- `core/protocol`、`core/signaling` 里**零个** wire-shape 测试——而本项目的承重不变式恰恰是"线上旧服务器把 `Candidate.PublicAddr` 原样透传"和"老 peer 见 `/` 解析失败自动忽略"。这两条现在靠记忆维持。

## 9. 移植清单

按性价比排序。**都不碰已真机验证的发送路径的判定语义**，除第 1 项外都可离线仿真验证。

| # | 项 | 落点 | 风险 | 验证方式 |
|---|---|---|---|---|
| P0-1 | **跨轮端口游标**：`distinctPorts` 每轮重掷 → 一次性洗牌 + 持久游标 | `core/punch/strategy.go:594` | 低（纯目标集合） | 仿真断言"跨轮端口零重复 + 第 N 轮覆盖 N×1024 个不同口"。**游标必须存在 peer 结构上，绝不能放 `probeLoop` 局部变量**（否则重规划会重置游标，正是 §7 末尾那条自激教训） |
| P0-2 | **虚拟时钟接缝**：把 `raceAwareBudget` 升级成可注入的 Clock/调度器，仿真侧走假时钟 | `core/punch/nat34_test.go`、`paramsweep_test.go`、`rejoin_test.go` | 低（只动测试） | 并行跑两轮全量，超时类用例结果必须完全一致 |
| P0-3 | **CI 独占组 + 零重试**：把碰主机状态（真实 socket、30000 端口块、tundev）与按墙上时间超时的用例标为独占；不设 retries | `.github/workflows/ci.yml` | 极低 | 看 Actions 里同类用例不再翻绿翻红 |
| P1-4 | **对称打洞串行锁**：在 `PunchPPS` 之外加一层"同一时刻只允许一个对称 peer 在铺 plant 池"，用 try-lock 语义拿不到就跳过本轮而不是排队 | `core/punch/punch.go` 的 `probeLoop` 入口 | 中（改变多 peer 时序） | 三 peer 仿真：断言总新建映射速率有上限；真机需先降 PPS 并征得同意 |
| P1-5 | **因果计数器断言**：在仿真里统计每轮 `bind`/`resolve` 次数，断言"信令成功前为 0""连接后不再新增" | `core/punch/*_test.go` | 极低 | 加断言即可，先跑一遍看现有实现是否已经违例 |
| P1-6 | **黄金形状测试**：把 `Candidate` JSON、`PktProbe`/`PktAck` 的 41 字节定长头（`core/punch/packet.go:33`）、`PublicAddr` 逗号串（含 `/prefix` token）的字节/字段布局固化为不变量测试 | 新建 `core/protocol/shape_test.go` | 极低 | 测试本身即验证；这条直接守住了"旧服务器透传"和"老 peer 忽略"两条线上依赖 |
| P2-7 | **自适应 keepalive**：有数据流量时压到 ~5s、空闲退到 30s+ | `core/punch/punch.go:51` | 中（映射寿命是新变量，蜂窝网关超时未测） | 先只读日志统计"多久不发包后映射失效"再定上限 |
| P2-8 | **廉价易对称判定**：`len(ObservedIPs)==1 && max-min<=15` 才追加一次单 socket 复探，得 `delta<100` 判 inc/dec | `core/stun/client.go` / `nat.go` | 中（多一次公网往返，蜂窝首包常 >800ms） | 与现有 `MeasurePortStep` 结果对表，看一致率 |
| P2-9 | **错误分类抑制**：区分"明确被拒"与"超时"，前者进 TTL 黑名单，后者继续退避；退避档位可回滚 | `core/punch/punch.go` + `sdk/session.go` | 中 | 重连回归套件里加一条"被明确拒绝的 peer 不再每 5s 重试" |
| P2-10 | **监听器/资源两段式退役 + move-before-publish + 单调钟** | `core/punch/punch.go`、`wgengine` | 中高（涉及 socket 生命周期） | 泄漏测试（对齐 EasyTier 的 `Weak::upgrade() == None` 断言）+ 长跑 |
| P2-11 | **MTU 从"是否重建 peer"的比较谓词里剔除** + generation 计数/尝试上限的串行重启队列 | `wgengine/tunnel.go`、`sdk/tunnel.go` | 中 | 复刻 11-28 那次"每 17ms 删建 peer"的场景，断言 plan/重建次数为常数 |

## 10. 明确不移植

| 项 | 不移植的理由 |
|---|---|
| `GetIpList` 按需拉取对端地址 | 需要 peer 间可直接 RPC；本项目单信令架构下要改服务器 |
| connector 第三方节点代发包 | 就是"中间节点借道"，已按产品决定删除 |
| TCP punch 引擎 | 多一套并发引擎，与"越简单越好"冲突；本项目 UDP 打洞已覆盖验收目标 |
| relay / OSPF 路由 gossip / `avoid-relay cost` | 已定案不做 |
| `OH_NetConn_BindSocket` + 物理 net id 轮询/回调（HarmonyOS） | 依赖 `libnet_connection` 与 bearer 模型，Android 无对应物；照抄只会增加死代码 |
| `txt:` 从 DNS TXT 取 STUN 清单 | 本项目已有 `ResolveAllUDPAddr` 展 A 记录达成同类效果 |

## 11. 本项目已等价或更强的部分

| 能力 | 状态 |
|---|---|
| 入包证据改写外发 endpoint | 已有（`core/punch/punch.go:1062`） |
| 观察窗口常开（不等自己先发再记） | 天然已有，等价于 EasyTier 的 `prepare_hole_punch` 整个提交 |
| 路由档位永不降级 `lan > ipv6 > upnp > public` | 已有，EasyTier 无对应机制 |
| IPv4 出口池 CIDR 通告 + 按轮对齐窗口 | 已有，EasyTier 完全无 IPv4 池概念 |
| 端口分配器的三维量化测量（Step / Preserve / Block） | 已有，比 EasyTier 的 inc/dec 二枚举信息量大 |
| UPnP/NAT-PMP 映射作为候选并给路由优先级 | 已有（EasyTier 也有映射续租 240s，但没进路由分层） |
| 目的地轮转型对称 NAT 的**可重复仿真** | EasyTier 侧不存在——它的 `MockSocket` 只有一个固定 `local_addr`，结构上表达不了对称 NAT |
| 跨 NAT 组合的端到端成功断言 | EasyTier 的打洞测试止于"第 N 包发到地址 X"；本项目断言整条隧道建成 |

## 12. 负面结论：EasyTier 也没解决的

这几条要如实记录，**不能因为"EasyTier 是成熟实现"就假设它有现成答案**：

1. **灭屏 / doze 完全没有处理。** 全仓 grep `wakelock|doze|battery|suspend` 零命中，只有 `specialUse` 前台服务 + `START_STICKY`；时间用的是 tokio 普通时钟，对 CPU suspend 是瞎的。本项目"电脑后进要 2 分 45 秒"的那类故障在 EasyTier 上会以同样方式发生。**没有可抄对象，WakeLock + 忽略电池优化仍是本项目要自己走的路。**
2. **没有事后补保护**：`set_socket_protect_enabled(true)` 之前创建的 socket 永远不会被追溯 protect，也没有对齐逻辑。
3. **没有 PMTUD**：Android 侧 MTU 硬编 1300。
4. **没有第三方 VPN / per-UID 路由共存逻辑**：本项目在一台测试机上遇到的 `tun0` 归属不清问题，EasyTier 同样无解。
5. **打洞路径没有 NAT 行为仿真测试，e2e 又基本关掉打洞**——它在这一块的验证强度低于本项目。

## 13. 如何复做本次对审

```bash
cd D:/SRC/rust/EasyTier && git fetch origin main && git merge --ff-only origin/main
git log --oneline -40 -- easytier-core/src/connectivity easytier-core/src/socket/udp
```

关键入口文件：

- `easytier-core/src/connectivity/stun/client.rs`、`collector.rs` — 分类与候选
- `easytier-core/src/connectivity/hole_punch/udp/{client,server,connector,socket_array,runtime,common,binding}.rs` — UDP 打洞
- `easytier-core/src/connectivity/hole_punch/port_mapping.rs` — UPnP/NAT-PMP
- `easytier-core/src/connectivity/direct/mod.rs` — 直连与 connector 代打
- `easytier-core/src/socket/udp/layer.rs` — 隧道层、SYN/SACK、入包改写外发
- `easytier-core/src/config/mod.rs:25-42` — STUN 默认清单
- `.config/nextest.toml`、`docs/core-architecture.md` — 测试与架构约定
