# 数据库流量基线与归因测量方案

## 当前结论

#333 的[服务连接策略](../../docs/db-connections.md)和[独立实验](../../docs/db-traffic-pools.md)保留主池与独立排名压缩池的默认范围。连接身份验证与汇总可用性是不同判定；读侧断线重试不适用于提交结果未知的写入。未取得完整资源、并发和延迟证据前不扩大默认范围。

#328 已有[后台调度候选](../../docs/db-traffic.md#后台调度候选328)，尚未正式验收；[旧版排名 marker 兼容发现](../../docs/ranking-marker-compatibility.md)合并了空闲查询。默认仍扫描六表；可独立撤销的索引在隔离实验中降低了顺序读量，未进一步降低 SQL 或字节，不默认安装。

2026-12-25 确认的是[优化目标和范围](https://github.com/zhangjianyong66/relay-gauge/issues/310)，不是已测得的降幅。以下为[基线研究](https://github.com/zhangjianyong66/relay-gauge/issues/311)建议。#326 已实现 Go 采集器和隔离回放，见[实测与复跑](../../docs/db-traffic.md)。目标实例仍需另行授权；不能拿浏览器响应量、主机总流量或单个定时器推算数据库日流量。

| 独立验收项 | 同一批实例、等长窗口的计算 | 等价混合负载门槛 |
| --- | --- | --- |
| SQL 操作频率 | 所有池发出的 SQL 执行次数增量 ÷ 实际秒数，含空闲期 | 候选 ≤ 基线的 50% |
| 数据库连接字节 | 所有池底层连接的读字节增量 + 写字节增量 | 候选 ≤ 基线的 50% |

**2026-12-25 补充确认（原规划，实施状态见上，未验收）。** 纯空闲后台的 SQL 频率和数据库连接双向总字节另行验收，两项均须降低至少 90%。不能以牺牲业务时限、正确性或把开销转移到其他节点换取降幅。

- [统一后台任务的退避、唤醒与批处理规则](https://github.com/zhangjianyong66/relay-gauge/issues/314#issuecomment-8055548791)：复用调度机制，各业务独立执行，不新增外部服务或依赖节点直连。管理员只配置业务周期，程序管理批量和退避，保留灰度回滚开关。
- 本节点变化立即唤醒，普通跨节点变化最多延迟 30 秒。正常运行时已知任务到期后 1 秒内触发调度；运行中的取消检查间隔最多 2 秒，有相关任务时失效实例检查间隔最多 5 秒。普通空闲轻量兜底间隔最多 30 秒，无任务不完整扫描；不得用普通退避推迟业务时限。
- 按[单笔费用规划](../spec/guides/relay-workspace.md#单笔费用)取消上游查账，不再优化查账轮次。旧版成本仅作对照：`codex_requests_store.go` 在保存快照后入队，只停执行器会积压；请求读取、排名聚合和变更标记仍涉及账单表。应单列取消查账的节省和同等工作量下的调度收益。
- 出口探测缓存配置，变化唤醒、按期执行，保留开启即探、5 分钟周期、提前复测与故障恢复。自动鹈鹕按配置时间执行，关闭时停止完整扫描，不重定义触发和重试规则。生成队列事件驱动，仅有排队任务时重试；仅有指纹任务时检查指纹队列和取消。
- 排名写入唤醒并每 30 秒轻量兜底；官方价格和代理订阅分别在下次同步、刷新时唤醒，保留估算补算检查。中转请求恢复保留每分钟检查并精简查询，实例运行锁保留 30 秒检查。
- 可合并 100～500 毫秒内的非关键调度通知，不延迟请求开始、终态或权限变更的提交。批量发现到期任务，按各业务约束领取执行；排名每批最多 500，价格补算最多 200。普通后台失败按 1、2、4、8、15、30 秒退避并随机错峰，恢复后重算到期时间；运行锁、租约等独立处理。
- [确定活动请求同步与进度写入语义](https://github.com/zhangjianyong66/relay-gauge/issues/313#issuecomment-8055951878)：按[工作台规划](../spec/guides/relay-workspace.md)仅隔离实时数据，历史数据等仍共享。下文 `scope=all` 描述的是旧基线；对照时单列查看范围变化和同范围优化收益。

**单节点实时视图验收（已有[双观看者专项](../../docs/db-traffic-results.md#独立检查)，待整体验收）。** 使用两个共库节点，固定请求轨迹与观看时长，覆盖无人查看时的并发请求、单节点多人查看、两节点反复切换、等待首字、进度停滞、SSE 中断恢复、节点重启、数据库短暂故障、新旧版混跑与回滚。

- 正常网络、隔离模拟负载且 SSE 连接正常时，从本地事件产生到浏览器展示，活动出现、结束和流式进度三项延迟分别要求 P95 ≤ 500 毫秒。该门槛不适用于 HTTP 回退或已完成请求的聚合刷新。SSE 断流时每秒一次 HTTP 回退，重连首次完整快照正确；切换后混入旧节点数据 0 条。
- 新版活动列表和进度展示专用 SQL、进度定时写入、心跳和清理 SQL 均为 0，无活动且无订阅时活动同步 SQL 为 0。请求持久化、锁和已完成请求的 RPM/TPM 等聚合 SQL 不属于活动同步，仍计入总量。

在等价混合负载上分别用 `1 − 候选值 / 基线值` 计算降幅。先合计同一版本配对窗口的次数、秒数和字节再计算，不平均不同场景的百分比。基线为零不算降幅，单报新增量。另列各场景、收发方向、每次业务成本、配对降幅中位数与范围。样本不足或结论受波动影响时扩样，不用五组样本宣称统计显著。中转终态、计费、探测、实时可见性和工作台正确性必须同时通过。

**目标实例。** 上线优化前另获授权并采集目标实例基线。仅被动采样，优化前与全节点升级后各至少覆盖一个完整自然日（至少 24 小时），不要求每批单独等待一天。以 5 分钟分桶，匹配时段、业务量、并发、页面活跃时长、订阅与任务结构。报告缺失窗口与匹配率；不完整的日总量不得外推。无可比窗口或无法覆盖全部相关实例时只给诊断，不做线上验收。不得在线上合成业务请求。

**报告每行**：匿名版本、场景、窗口起止和秒数、数据规模档位、工作量与成功/错误数、积压前后、池和任务类别、SQL 次数与频率、读写字节与总量、返回/影响/检查行数、延迟 P95、采样覆盖与异常原因。只发布脱敏汇总，不记录原始 SQL、参数、连接信息、用户或业务标识。

## 实施顺序与总体验收

2026-12-25 已发布[实施规格：降低 RelayGauge 数据库流量与 SQL 操作频率](https://github.com/zhangjianyong66/relay-gauge/issues/325)。测试以外部可观察行为为准：复用隔离 MySQL 与模拟上游验证中转终态、费用、调度及故障恢复，复用浏览器验收验证分页、缓存、实时展示与节点切换。仅在 SQL 执行和底层连接读写边界新增流量计量，统一由下述流量入口对照验证。本文档与规格均不代表已通过性能验收。

2026-12-25 [锁定数据库流量优化优先级、灰度与验收路线](https://github.com/zhangjianyong66/relay-gauge/issues/316#issuecomment-8057526217)已确认并完成规划交接。已有[分批实现与隔离短窗](../../docs/db-traffic-results.md)，不等于正式验收。目标实例尚无基线时，可先在隔离 MySQL 和模拟上游上开发及验证，不据此判断线上达标。

**个人部署。** 单人使用，允许多节点。分批开发、本地测试、空闲时部署；确认没有在途模型请求后逐节点升级，不专门建设无损发布、审批、自动止损、监控告警平台或管理页面。涉及共库结构变更仍遵守既有备份和全节点排空写入要求。

- 已确定的新业务逻辑直接替换旧逻辑，不为每批长期保留双实现。按批保留可回退的安全版本；出现功能或性能回归时停止继续升级，回退相关配置或安全版本。只为压缩、连接池、预汇总等有环境差异或性能风险的策略保留必要的独立配置。任何回退都不得恢复上游查账。
- 沿用 `./scripts/test.sh affected`，按项目约定补充 `full`、`race`、`accept` 等回归。`./scripts/test.sh db-traffic` 是流量入口，自动对照主要场景、按既定门槛判定并标明证据不足项。功能回归通过不代表流量达标。
- 应用使用轻量内存计数器定期输出脱敏汇总，不逐条记录 SQL，不为统计额外写数据库，不要求每天人工采集。实际使用对照按上方目标实例口径执行。

**分批路线。** P0 全池计量与可复跑基准 → P1 取消上游查账并统一估算费用 → P2 后台唤醒与批处理 → P3 单节点内存与 SSE → P4 工作台按需读取与聚合 → P5 连接池与协议优化 → P6 最终组合验收与逐节点发布。P0 后按实测调整 P2～P4 顺序。

- 分别按 SQL 频率和连接双向字节排列贡献，标注实测、估算或待测。同一调用链不重复归因。每批重测，优先优化未达标指标的主要来源，不累加各批降幅。仅一项达标时继续针对另一项优化；达标后不强制引入高风险方案。
- 缺少真实负载分布时，按时间分配纯空闲后台 20%、仅浏览工作台 20%、仅并发中转 20%、并发中转与工作台及后台任务同时运行 40%。固定业务输入、数据规模、观看时长、订阅组合和完成量，汇总后再算降幅。取得目标基线后另按真实比例在隔离环境回放。
- 对照原始版本、仅调整功能范围（取消查账、取消跨节点实时聚合）、完整优化版本。最终组合相对原始版本验收两项各降至少 50%，另列范围变化和同范围技术优化的收益，不把取消功能当成技术优化。
- 总体、纯空闲后台、工作台各专项分别通过，不相互抵扣。活动展示和进度同步专用 SQL、新增查账任务、主动查账请求均为零；核心写入 P95 增幅不超过 10%。同时满足已确认的正确性、实时性、资源与连接安全要求，专项更严的限制继续适用。

## 工作台读路径专项验收

2026-12-25 [确定工作台读路径的分页、缓存与一致性策略](https://github.com/zhangjianyong66/relay-gauge/issues/312#issuecomment-8056632361)确认以下初始目标。分组、作品、首页与历史页已改用按需读取、快照分页或精确聚合。已提供[页面配对回放](../../docs/db-traffic.md#页面专项)和[单次读取矩阵](../../docs/db-traffic-reads.md)，各项预算和降幅仍待实测。读取与回退规则见[工作台读路径](../spec/guides/relay-workspace.md#工作台读路径)。

**单次读取。** 正常规模下一次完整业务读取合计所有相关数据库连接的收发字节，不按单条 SQL 或浏览器 HTTP 响应大小计算。自定义超长范围、200 条大分页和特殊大字段单列，不截断数据换取达标。

| 读取场景 | 数据库收发总量上限 |
| --- | ---: |
| 分组页无变化轻量检查 | 5 KB |
| 生成任务进度检查 | 10 KB |
| 首页已完成请求实时聚合 | 30 KB |
| 默认时段统计和趋势 | 100 KB |
| 请求统计列表（10 条） | 30 KB |
| 渠道统计默认页 | 50 KB |
| 分组默认页及作品摘要 | 100 KB |
| 最近 7 天分组排名 | 200 KB |
| 单笔请求详情 | 50 KB |

**规模与延迟。** 使用 1.6 万、10 万、100 万笔合成请求，固定查询范围、结果数量、分组数量和字段长度。普通分页和固定窗口聚合在 100 万笔时的数据库传输量原则上不超过 1.6 万笔时的 1.2 倍。另行扩大作品历史，验证日常读取不取全量历史。

正常网络、常用规模下，后端 P95 上限为：无变化轻量检查 100 毫秒；请求列表、单笔详情、首页实时聚合 200 毫秒；分组页、渠道统计、默认时段统计 300 毫秒；分组排名 350 毫秒；全部历史复杂统计 1500 毫秒。冷读和缓存命中分开测，保留[排名性能要求](../../docs/group-ranking-performance.md)中首次读取 350 毫秒、点击至最新结果可见 500 毫秒的上限。

**并发。** 分别用 1、5、10、50 名用户查看，覆盖相同和不同筛选、不同节点以及反复手动刷新。同节点、同权限、范围和条件完全相同的并发查询只发起一轮数据库读取；不同权限、节点范围或筛选不得错误复用。另测前端同轮先后完成的重复请求。

**专项降幅。** 固定同等数据范围、功能和观看时长，以下各场景的两项降幅分别验收，不替代等价混合负载总目标（两项各至少 50%）或纯空闲后台目标（两项各至少 90%）。

| 场景 | SQL 频率至少降低 | 数据库收发总字节至少降低 |
| --- | ---: | ---: |
| 分组页空闲停留 | 80% | 95% |
| 分组页持续生成 | 50% | 80% |
| 首页持续查看 | 50% | 70% |
| 工作台代表性混合读取 | 50% | 70% |

核心请求各写入场景 P95 增幅不得超过 10%。不得削减功能、历史或正确性，也不得延迟写入换取降幅。

## 数据库连接层优化边界

2026-12-25 [决定数据库连接层压缩与连接池优化边界](https://github.com/zhangjianyong66/relay-gauge/issues/315#issuecomment-8057045322)已形成正式决议，服务现已提供[连接策略候选和独立回退](../../docs/db-connections.md)，大读取复用排名池，不另建第三池。以下门槛不代表实测结果，未取得完整对照证据前保留原默认值。

- **先减少读取，再评估压缩。** 必须按展示需求裁剪结果字段，大文本、作品正文和错误详情按需读取，不先搬到 Go 再丢弃，避免一次载入大型结果集。保留完整历史、费用精度和必需字段，与[工作台读路径](../spec/guides/relay-workspace.md#工作台读路径)的收益不重复计算。协议压缩仅补充节省字节，不能替代 SQL 频率优化。
- **对照三种模式。** 保留仅排名池压缩的基线；选择性压缩对照覆盖排名、首页概览、时段趋势、请求和渠道统计、分组和作品历史及大批量后台读取；另测包括普通业务主池在内的全面压缩。选择性模式下请求开始和结束写入、心跳、锁及小检查默认不压缩。管理命令及数据库身份验证策略不变。按双向字节、CPU、延迟和稳定性实测选默认策略。
- **分层计量。** 优先评估 MySQL 协议压缩，不要求开启 SSH 压缩，不自动修改隧道配置。已有外层压缩时单独对照重复压缩成本，数据库连接字节与隧道实际网络字节分开报告。
- **复用与容量。** 长期复用连接池，不按请求建池。按并发实测确定最大连接数，评估适当增加空闲连接保留量以减少反复建连；为运行锁、请求写入、恢复和后台任务预留容量。按所有节点、所有池合计预算，不通过限制正常并发换取降幅。
- **参数与预处理。** 保留驱动在 `utf8mb4` 下的参数插值及参数绑定，不自行拼接 SQL。仅在高频固定语句实测有明显净收益时针对性复用预处理语句并限制容量，不引入全局语句缓存。预处理协议交互与 SQL 执行分开归因。
- **独立回滚。** 主池压缩、大结果集压缩读取、参数插值、池容量与复用参数、排名汇总读取和后台汇总任务应能分别控制；关闭某项不能连带撤销其他有效优化，不能恢复上游查账。现有[兼容开关](../../docs/deployment.md#分组排名可选迁移)同时改变多项行为，不能单独证明某一项的收益。

**现状依据。** [排名读取](https://github.com/zhangjianyong66/relay-gauge/blob/baf2346/internal/relaygauge/group_rankings.go#L103-L121)在排名池可用时优先使用该池，汇总退回明细不等于退回主池。[工作会话](https://github.com/zhangjianyong66/relay-gauge/blob/baf2346/internal/relaygauge/store.go#L1235-L1253)由互斥锁串行使用；[站点命名锁](https://github.com/zhangjianyong66/relay-gauge/blob/baf2346/internal/relaygauge/store_named_lock.go#L23-L109)独占连接，持锁时还通过池中其他连接检查所有权。仅凭请求并发数不能确定安全的主池上限。

### 连接池候选与故障恢复

保留当前配置作对照。优先测试复用排名压缩池，确有需要才增加独立大结果集池。按每节点各池分别测试下列候选，排除阻塞锁检查、写入或恢复的方案，选满足性能要求且连接占用最小的配置。

| 连接池 | 最大连接数候选 | 最大空闲连接数候选 |
| --- | --- | --- |
| 主池 | 16 / 32 / 64 | 4 / 8 / 16 |
| 排名压缩池 | 4 / 8 | 2 / 4 |
| 大结果集压缩池（如需独立） | 4 / 8 / 16 | 2 / 4 |

普通连接最大空闲时间对照不限制、5 分钟、15 分钟，最大生命周期对照不限制、30 分钟、60 分钟。保留建连 8 秒、读写各 25 秒超时。优先复用健康连接，普通池回收不得强制中断长期持锁的工作会话。

- 失效空闲连接丢弃后按需重建。普通只读查询断线仅允许在原超时预算内自动重试至多一次。写入结果未知不得盲目重提；运行锁或工作会话丢失沿用安全停止和恢复机制。
- 压缩池初始化不可用时只允许回退到已核验身份的普通池；数据库身份不匹配时禁止回退或继续访问该目标。运行中异常须记录并限制重试，避免反复切换；隧道中断时限制重连频率。回退产生的额外字节、延迟和连接都计入实际成本。

### 连接层对照与选择门槛

分别测 A 当前基线、B 业务查询裁剪与分页、汇总和缓存、C 参数插值开关、D 池容量与复用、E 选择性压缩、F 全面压缩、G 最终组合。每次归因仅改变待测条件，必要时交叉对照，不直接累加各组降幅。逐组记录 SQL 执行次数、协议往返、双向字节、CPU、内存、延迟、连接数和业务完成量。

| 压缩范围 | 双向字节最低额外降幅 | 对照口径 |
| --- | ---: | --- |
| 单类大结果集查询 | 30% | 同类查询完成业务优化后，其他条件不变 |
| 选择性压缩 | 10% | 业务优化后的等价混合负载，仅排名池压缩 |
| 全面压缩替代选择性压缩 | 10% | 同等负载下的选择性压缩方案 |

既有排名压缩收益不重复计入。未达相应门槛不默认扩大压缩范围。相同业务完成量下还须满足：

- RelayGauge 的 CPU 消耗与峰值内存各增幅 ≤15%，MySQL 两项各 ≤10%。不能持续增长内存或因并发解压造成不可控峰值。CPU 接近饱和时不能仅凭相对增幅放行；缺少可信数据库资源指标时不得宣称资源验收通过。
- 仅连接层改动造成的 P95 增幅：中转请求开始写入、终态写入、路由选择分别 ≤5%；工作台普通读取、批量统计与历史读取分别 ≤10%。仍须满足既定绝对延迟上限及全部优化叠加后核心写入各场景 P95 增幅 ≤10%。
- 核心业务申请连接等待 P95 正常负载 ≤10 毫秒，高并发压力 ≤100 毫秒。正常负载不得因池耗尽而超时，稳定负载不得持续反复建连和释放。分池记录创建、关闭、活跃、空闲连接数及等待次数与时长，另查工作会话自身的锁等待。

按正确性（中转请求、费用、锁和数据）、正常吞吐与延迟、全局两项各降至少 50%、资源允许时进一步节省字节的顺序取舍。收益接近时选池更少、配置更简单、易回滚的方案。不引入额外数据库代理、Redis 或自定义压缩协议，不修改 MySQL 服务端全局配置。

## MySQL 侧的交叉核验

以 MySQL 8.4 手册为准，涉及实现差异处固定核对官方 8.4.8 源码。**全局差值看总量，同一存活线程的差值看局部，不把两者相加。** 窗口两端用独立、常驻的观察连接按相同顺序取数，记录各次读取时间，不为测量清零。

**字节与语句计数**

- [SHOW GLOBAL STATUS](https://dev.mysql.com/doc/refman/8.4/en/show-status.html) 看全部连接；`SHOW SESSION STATUS`（默认）只看执行者，纯全局变量会回显全局值。[P_S 状态表](https://dev.mysql.com/doc/refman/8.4/en/performance-schema-status-variable-tables.html)中，`global_status`、`session_status` 分别对应全局、本连接；观察其他连接要按 `THREAD_ID` 查 `status_by_thread`，仅有仍存活的前台会话。手册限定 P_S 全局统计只覆盖 `INSTRUMENTED=YES` 的线程，会话状态则不受此开关限制；线程记录容量不足也会缺行。
- [`Bytes_sent`、`Bytes_received`](https://dev.mysql.com/doc/refman/8.4/en/server-status-variables.html#statvar_Bytes_received) 分别为服务端发往、收自客户端的字节，三表均可读。经典协议按[写入](https://github.com/mysql/mysql-server/blob/mysql-8.4.8/sql-common/net_serv.cc#L1001-L1015)和[读出](https://github.com/mysql/mysql-server/blob/mysql-8.4.8/sql-common/net_serv.cc#L1381-L1400)的实际长度[记入当前线程](https://github.com/mysql/mysql-server/blob/mysql-8.4.8/sql/sql_thd_internal_api.cc#L231-L247)，含[协议头](https://github.com/mysql/mysql-server/blob/mysql-8.4.8/sql-common/net_serv.cc#L1482-L1505)，启用[协议压缩](https://github.com/mysql/mysql-server/blob/mysql-8.4.8/sql-common/net_serv.cc#L1317-L1335)时按压缩封装后的长度计，不含 [TLS 记录开销](https://github.com/mysql/mysql-server/blob/mysql-8.4.8/vio/viossl.cc#L275-L325)，不能当成结果集净大小。
- [`Questions`](https://dev.mysql.com/doc/refman/8.4/en/server-status-variables.html#statvar_Questions) 三表均可读，计客户端语句，不含存储程序内部语句；[多语句逐条计](https://github.com/mysql/mysql-server/blob/mysql-8.4.8/sql/sql_parse.cc#L2208-L2215)，[跳过](https://github.com/mysql/mysql-server/blob/mysql-8.4.8/sql/sql_parse.cc#L521-L531) `COM_PING`、`COM_STATISTICS`、`COM_STMT_PREPARE`、`COM_STMT_CLOSE`、`COM_STMT_RESET`，不跳过 `COM_STMT_EXECUTE`。不是往返数或成功数。
- [`Queries`](https://dev.mysql.com/doc/refman/8.4/en/server-status-variables.html#statvar_Queries) 手册含存储程序内部语句、排除前两种命令。但[全局和会话均注册](https://github.com/mysql/mysql-server/blob/mysql-8.4.8/sql/mysqld.cc#L11484-L11486)的[取值函数](https://github.com/mysql/mysql-server/blob/mysql-8.4.8/sql/mysqld.cc#L10893-L10897)读的是线程最近取得的[全局序号](https://github.com/mysql/mysql-server/blob/mysql-8.4.8/sql/mysqld.h#L734-L742)，[命令分发先取号再判断是否增加 Questions](https://github.com/mysql/mysql-server/blob/mysql-8.4.8/sql/sql_parse.cc#L1821-L1828)。因此即使按线程可见，也不能作会话计数、跨线程求和或用两指标之差推算内部语句数。
- [`Com_*`](https://dev.mysql.com/doc/refman/8.4/en/server-status-variables.html#statvar_Com_xxx) 按类别看全局或本连接 `SHOW`。预处理命令失败也可计数，自动重预处理同时增加两项，勿求和。直接查 P_S 状态表会[过滤 Com 数组](https://github.com/mysql/mysql-server/blob/mysql-8.4.8/storage/perfschema/pfs_variable.cc#L941-L954)（[单列注册的 Com_stmt_reprepare 例外](https://github.com/mysql/mysql-server/blob/mysql-8.4.8/sql/mysqld.cc#L11322-L11329)），跨连接分类改看语句事件，不假定一一对应。

**行数与扫描量**

查[语句汇总](https://dev.mysql.com/doc/refman/8.4/en/performance-schema-statement-summary-tables.html) `events_statements_summary_global_by_event_name`，按 `EVENT_NAME` 差分；单会话改查 `events_statements_summary_by_thread_by_event_name`，再限定 `THREAD_ID`。先核对[全局和线程采集开关](https://dev.mysql.com/doc/refman/8.4/en/performance-schema-consumer-filtering.html)、目标[线程](https://dev.mysql.com/doc/refman/8.4/en/performance-schema-threads-table.html)和对应语句采集项。[关闭线程采集可只保留全局汇总](https://github.com/mysql/mysql-server/blob/mysql-8.4.8/storage/perfschema/pfs.cc#L6452-L6471)，关闭当前事件明细不等于关闭汇总。未采集不能解释为零。

`COUNT_STAR` 计事件；[`SUM_ROWS_SENT`、`SUM_ROWS_AFFECTED`、`SUM_ROWS_EXAMINED`](https://dev.mysql.com/doc/refman/8.4/en/performance-schema-events-statements-current-table.html) 分别计返回、受影响、服务层检查的行，末项不含引擎内部处理，不代表物理读。[`SUM_SELECT_SCAN`](https://dev.mysql.com/doc/refman/8.4/en/server-status-variables.html#statvar_Select_scan) 计首表全扫的连接操作次数，不是行数。语句在[结束时汇总](https://github.com/mysql/mysql-server/blob/mysql-8.4.8/storage/perfschema/pfs.cc#L6922-L7117)，跨窗长语句的行数和字节可能落在不同窗口。算每次平均检查行数时，用同一事件类别的行数增量除以事件数增量，分母为零时不报均值。

**断点与采样误差**

- [断连](https://github.com/mysql/mysql-server/blob/mysql-8.4.8/sql/sql_class.cc#L1438-L1448)后全局仍含已累计状态，[语句统计也向上汇总](https://github.com/mysql/mysql-server/blob/mysql-8.4.8/storage/perfschema/pfs_instr.cc#L2137-L2197)，但线程行消失。只配对两端连续存活的线程，标明漏掉的尾段及窗口内生灭的短连接；缺行不补零，重连不拼接。
- [`COM_RESET_CONNECTION`](https://github.com/mysql/mysql-server/blob/mysql-8.4.8/sql/sql_parse.cc#L1906-L1912) 会[先转入全局再清本连接状态](https://github.com/mysql/mysql-server/blob/mysql-8.4.8/sql/sql_class.cc#L1193-L1197)，线程号不变也要切窗。[`FLUSH STATUS`](https://github.com/mysql/mysql-server/blob/mysql-8.4.8/sql/mysqld.cc#L13258-L13299) 对所有活跃会话做此操作，并重置账户等聚合及部分全局项，不把[全局字节、Questions 和命令累计](https://github.com/mysql/mysql-server/blob/mysql-8.4.8/sql/sql_show.cc#L3346-L3354)归零，也不是清空语句汇总。
- [状态表 TRUNCATE](https://dev.mysql.com/doc/refman/8.4/en/performance-schema-status-variable-tables.html) 不支持 `session_status`；手册称截断 `status_by_thread` 会先汇总再重置，截断 `global_status` 还波及账户等和可重置全局项。但 8.4.8 [线程重置路径](https://github.com/mysql/mysql-server/blob/mysql-8.4.8/sql/mysqld.cc#L13303-L13328)只见[聚合](https://github.com/mysql/mysql-server/blob/mysql-8.4.8/storage/perfschema/pfs_instr.cc#L1938-L1966)，勿假设字节已归零。[截断线程语句汇总](https://github.com/mysql/mysql-server/blob/mysql-8.4.8/storage/perfschema/table_esms_by_thread_by_event_name.cc#L131-L134)重置所有线程的汇总列而非删行；[截断全局语句汇总](https://github.com/mysql/mysql-server/blob/mysql-8.4.8/storage/perfschema/table_esms_global_by_event_name.cc#L122-L129)连带重置线程等汇总。
- 重启[重建 P_S](https://dev.mysql.com/doc/refman/8.4/en/performance-schema.html) 并[重新初始化状态](https://dev.mysql.com/doc/refman/8.4/en/server-status-variables.html#statvar_Com_xxx)。同步记录 [`Uptime`、`Uptime_since_flush_status`](https://dev.mysql.com/doc/refman/8.4/en/server-status-variables.html#statvar_Uptime)，结合经过时间判断重启或刷新；不能靠它们发现所有重置。遇已知重置或计数回退，废弃受影响差值并重采。
- 采样请求和响应也产生流量与计数；[`SHOW STATUS` 还会增加全局临时表数](https://dev.mysql.com/doc/refman/8.4/en/show-status.html)，且[部分增量直接计入全局](https://github.com/mysql/mysql-server/blob/mysql-8.4.8/sql/sql_show.cc#L761-L775)。线程统计排除观察线程，全局用同频、同字段的空采样估计扰动，不精确扣减；多次读取不视为同一瞬间。

## 可复跑基线与归因

**比较对象。** 固定各版本的构建、[驱动版本](https://github.com/zhangjianyong66/relay-gauge/blob/baf2346/go.mod#L1-L9)、MySQL 配置、权限和合成数据，除待测变量外保持一致。源码依据 [baf2346](https://github.com/zhangjianyong66/relay-gauge/commit/baf2346)，不代表目标实例已部署版本。每个进程的[远端定时刷新](https://github.com/zhangjianyong66/relay-gauge/blob/baf2346/internal/relaygauge/codex_active_sync.go#L25-L60)由 `scope=all` 订阅触发，还会与初始读取、HTTP 回退合并；[进度发布](https://github.com/zhangjianyong66/relay-gauge/blob/baf2346/internal/relaygauge/codex_active_sync.go#L143-L220)每 500 ms 检查，未变化跳过，约每 5 秒续约，批量写入。不能把定时器直接换算为 SQL 频率。

**建议的最小采样。** A 为基线，B 为候选。每场景每版暖机 2 分钟后至少取 5 个有效的 5 分钟窗口，按 AB/BA 交替配对，每次从相同数据和队列状态开始。连续窗口不视作独立重复。场景包括空闲、可见概览、本地或跨节点订阅、分组历史、持续或停滞的并发中转、到期任务和代表性混合负载。固定输入轨迹、并发、历史规模、可见时长、订阅和到期任务，不固定待优化的内部轮询次数。长周期任务必须覆盖完整周期或用合成到期事件单测。记录完成量、终态、队列积压和排空开销，不能丢工作或延迟到窗口外。计数重置、覆盖缺失或外部干扰须标注并重采；业务失败、积压和延迟回归保留为失败证据，不得挑窗。

同一个只读观察器在窗口开始和结束各取一次快照，使用固定顺序。下例只用于独占的隔离实例；排除观察线程，仅在内存配对本轮已确认的目标连接和 socket，标识不写入报告。共享环境须先限定授权的目标线程集合，不能将其他连接归给目标应用。

```sql
SHOW GLOBAL STATUS WHERE Variable_name IN
  ('Questions','Bytes_sent','Bytes_received','Threads_connected','Uptime','Uptime_since_flush_status');

SELECT threads.THREAD_ID, threads.PROCESSLIST_ID, counters.VARIABLE_NAME, counters.VARIABLE_VALUE
FROM performance_schema.threads AS threads
JOIN performance_schema.status_by_thread AS counters USING (THREAD_ID)
WHERE threads.TYPE = 'FOREGROUND' AND threads.PROCESSLIST_ID <> CONNECTION_ID()
  AND counters.VARIABLE_NAME IN ('Bytes_sent','Bytes_received','Questions');

SELECT sockets.THREAD_ID, sockets.OBJECT_INSTANCE_BEGIN,
       totals.SUM_NUMBER_OF_BYTES_READ, totals.SUM_NUMBER_OF_BYTES_WRITE
FROM performance_schema.socket_instances AS sockets
JOIN performance_schema.socket_summary_by_instance AS totals USING (OBJECT_INSTANCE_BEGIN, EVENT_NAME)
JOIN performance_schema.threads AS threads ON threads.THREAD_ID = sockets.THREAD_ID
WHERE sockets.EVENT_NAME = 'wait/io/socket/sql/client_connection'
  AND threads.PROCESSLIST_ID <> CONNECTION_ID();
```

线程级 `Questions` 和字节仅覆盖两端均存活且未 reset 的会话；短连、连接池替换、丢失/重置线程不得悄悄记零。socket 汇总实例在连接终止时删除，也要在同一连接生命周期内配对。每轮再差分 P_S 语句事件的全局或线程级 `COUNT_STAR`、`SUM_ROWS_SENT`、`SUM_ROWS_AFFECTED`、`SUM_ROWS_EXAMINED`；先核对 consumers/instruments 开启和采集完整。全局状态和汇总会包括工作集外的服务端活动，窗口应独占或保持其他负载不变；遇计数回退、已知 `FLUSH STATUS`、截断或重启，整窗作废。P_S 语句计时用于定位工作量，不拿它替代连接字节。[P_S socket 汇总表](https://dev.mysql.com/doc/refman/8.4/en/performance-schema-socket-summary-tables.html) [socket 实例生命周期](https://dev.mysql.com/doc/refman/8.4/en/performance-schema-socket-instances-table.html) [状态与线程关联](https://dev.mysql.com/doc/refman/8.4/en/performance-schema-status-variable-tables.html) [语句汇总](https://dev.mysql.com/doc/refman/8.4/en/performance-schema-statement-summary-tables.html)。

**SQL 计数。** 以从应用发到数据库的语句执行尝试为单位。一次直接执行或预处理执行计一次，已发送的失败、重试、事务控制和会话设置均计入；仅在本地取消、未发送的回滚、驱动 `ErrSkip` 回退不重复计。多行单语句只计一次、批内多语句逐条计，另外记录批大小。准备、关闭和协议保活单列，不当成 SQL 执行。实现时在驱动执行路径记录低基数分类，用独占合成用例对照 `Questions`，覆盖直连执行、预处理、事务、错误重试和重连；对不上时先解释初始化、非 SQL 命令与观察器开销，不能用 Go 调用数冒充 SQL 频率。[驱动接口](https://pkg.go.dev/database/sql/driver) [执行路径](https://github.com/go-sql-driver/mysql/blob/v1.10.0/connection.go#L396-L460) [DBStats](https://pkg.go.dev/database/sql#DBStats) 只辅助看池等待与连接数。

**连接字节按层分别报。** 在 [Config.DialFunc](https://github.com/go-sql-driver/mysql/blob/v1.10.0/dsn.go#L58-L59) 返回的底层 [net.Conn](https://pkg.go.dev/net#Conn) 上累计所有 `Read`/`Write` 返回的 `n > 0`，即使同时返回错误也计入[部分传输](https://pkg.go.dev/io#Reader)。每次直接累加到进程内的连接池总计，连接关闭不减、不重复加，覆盖短连接与重连。驱动[先拨号](https://github.com/go-sql-driver/mysql/blob/v1.10.0/connector.go#L90-L115)再[在其上包装 TLS](https://github.com/go-sql-driver/mysql/blob/v1.10.0/packets.go#L366-L385)，因此此处包含 MySQL 协议压缩后的流量，若启用驱动 TLS 也包含其握手和记录开销，与服务端协议计数不必相等。应用读对应服务端发送，写对应服务端接收。若另经 [SSH 转发](https://man.openbsd.org/ssh.1)，不含外层隧道开销；本地 [Unix socket](https://man7.org/linux/man-pages/man7/unix.7.html) 本身不经外部网卡。同期取同一接口的 [rx_bytes/tx_bytes](https://docs.kernel.org/networking/statistics.html) 增量作环境旁证，不跨接口累加，不把其他进程或隧道的流量归给数据库。

**归因和低开销边界。** 每个进程启动时生成不含机器/环境身份的短生命周期 `instance_tag`，每个 `*sql.DB` 池再用固定枚举 `pool=primary|ranking` 区分。当前实现主池来自 `openPool(false, runtimePool)`；排名池是独立压缩池、上限 4 条，因此不得把一条池的客户端连接数/字节推广成总量。[主池建立](https://github.com/zhangjianyong66/relay-gauge/blob/baf2346/internal/relaygauge/app_startup.go#L108-L112) [排名池](https://github.com/zhangjianyong66/relay-gauge/blob/baf2346/internal/relaygauge/app_startup.go#L294-L311)。用调用点的固定 `operation_class` 命名端点类别（如 `overview`、`active_snapshot`、`request_record`），由批处理入口额外记 `batch_size`；高层 HTTP route 与 background job 两个静态维度分开标记，不能用敏感 URL 或高基数请求 ID。主池现有无压缩、排名池开启压缩；比较时保持配置相同，并在报告分池结果，跨池总量可加、不可遗漏控制面初始化流量。[连接配置](https://github.com/zhangjianyong66/relay-gauge/blob/baf2346/internal/relaygauge/app_startup.go#L54-L68) [排名压缩验收](https://github.com/zhangjianyong66/relay-gauge/blob/baf2346/internal/relaygauge/ranking_bench_test.go#L82-L89)。

读写语义（查、改、控制）和收发方向正交。以物理连接的独占执行区间关联固定接口或任务标签；范围从驱动开始发送延续至结果耗尽或关闭，包括重试。批操作只归入一个批任务，不按成员重复记账。连接建立、保活和无法安全关联的字节单列为控制或未归因，必须与已归因字节一起对齐池总量；不能按查询数摊分字节。仅用内存计数和分桶直方图，不逐笔记录，不为每条语句额外查询。先用相同合成负载开关采集做对照，报告 CPU、延迟和计数误差。

## 生产遥测缺失时的降级

1. **首选项目隔离测试入口。** 使用 `./scripts/test.sh` 管理的私有临时 MySQL 和一次性合成数据；默认 tmpfs、不可用时私有磁盘、`disk` 强制磁盘，拒绝常驻服务并复核数据库实际被选中。详见[本机隔离测试约定](https://github.com/zhangjianyong66/relay-gauge/blob/baf2346/docs/test-environment.md)和[MySQL 测试环境](https://github.com/zhangjianyong66/relay-gauge/blob/baf2346/docs/mysql-test-environment.md)。将上述轨迹封成 opt-in benchmark：输出固定字段的窗口摘要（计数、bytes、row 指标和状态）、跳过原因；不写原始日志、敏感标签、SQL 正文、环境或文件系统标识。[现有大夹具测试的显式 opt-in 模式](https://github.com/zhangjianyong66/relay-gauge/blob/baf2346/internal/relaygauge/ranking_bench_test.go#L15-L25)可作入口风格参照。必要时在独占测试实例中临时读全局状态和 P_S；这提供可复核服务端基线，但不能代表共享生产实例的来源分布或真实物理网卡流量。
2. **若隔离实例不能读全局计数**，仍可用应用侧全连接的读写计数和经校准的 SQL 计数器做配对比较。标注缺少服务端交叉核验、是否有未覆盖路径；连接或 SQL 计数不完整时不报达标。隔离环境的结果不能证明线上降幅。
3. **生产只有常规日志/面板时**，仅使用已授权、最小权限可见的聚合状态，先确认统计作用域、采样时间和重置/重启记录；用匿名固定窗口与主机/平台已暴露的接口聚合计数作旁证。若无法区分本应用连接、其它客户端、接口或转发层，明确降级为“环境级旁证、无法归因”，不声称达成 50% 连接字节下降；不部署代理、不抓包、不读业务 SQL 或访问凭据，也不为补指标临时打开未授权的生产权限。

## 结论与未证实项

目标以**每秒执行的 SQL 操作数**与**等长窗口内全部应用数据库连接的收发总字节**分别相对基线降低至少 50% 为准；两个方向单列，不要求每个方向各降 50%。每业务单位的开销用于解释差异，不是频率，也无法衡量纯空闲窗口。仅有浏览器 HTTP、主机网卡或共享数据库的全局变化不能验收。

原始基线包含 all 订阅门控和进度批写，当前已改为本节点内存实时视图，保留终态持久化和连接池分离；**无法仅凭代码推知**生产实例数、连接复用寿命、真实负载比例、当前 SQL/字节量、代理/网络拓扑或观察者噪声，更无法推断已实现 50% 优化。上述指标、低基数归因钩子和受限合成基准是改造前的首选准备工作；没有其前后实测时，父级目标应保持未验收，而不是把静态 500 ms 频率当成基线。
