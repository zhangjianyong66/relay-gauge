# GitHub 现有项目覆盖情况

## 结论

截至 2026-12-15，GitHub 上已经有多个项目覆盖 ModelCheck 的局部能力，包括中转站账号与分组管理、专用 Key、模型检测、协议转发、成本统计和自动路由。公开仓库中没有发现一个项目同时覆盖 ModelCheck 的完整组合：

- 浏览器扩展导入多个 New API、Sub2API、Neko、帅 API、NexoToken 等站点，读取分组并复用或补建专用 Key
- 按站点、分组和模型保存固定鹈鹕 SVG 作品，保留历史并由管理员人工判定
- 只有本人判定过关的组合才允许新增或改绑路由，复测失败时继续保留已在用线路
- Responses 与 Chat Completions 的 Codex 接入，以及按同一批请求相对官方标准费用计算历史实际倍率

因此，当前项目没有明显的单项目等价替代品。最值得优先验证的是以下组合。

1. **`uni-api-web` + `uni-api`** 最接近 ModelCheck 的站点导入、分组同步、专用 Key、检测后接入和 Codex 网关组合。
2. **`PrismLLM`** 最接近“网关加鹈鹕作品人工评审”，但没有证据表明人工结论会成为新增或改绑路由的强制门槛。
3. **`all-api-hub` + `metapi`** 适合参考跨站资产管理、账号分组和聚合路由。两者组合仍需要自行补齐 ModelCheck 的作品历史、人工门槛和倍率口径。

这里的判断基于公开 README、仓库文档和源码静态核对。没有部署候选项目，也没有使用真实账号或密钥进行运行验证。所谓“未覆盖”均表示在核对范围内未找到相应实现或公开说明，不表示项目未来一定没有该能力。

## ModelCheck 的比较基线

ModelCheck 的现有说明把“导入站点、读取 GPT 文本分组、专用 Key 复用或创建、保留历史”作为工作台主流程，见 [README](../../README.md) 和 [中转站导入说明](../../docs/relay-stations.md)。检测记录按站点、分组、模型保存作品，人工结论决定检测结果，见 [检测规格](../spec/guides/relay-detection.md)。

与候选项目最容易混淆的是两个口径。

- **路由门槛**。新增或修改路由必须找到目标站点、分组和模型的人工“过关”记录。已经在用的线路复测不过关时仍继续转发请求，管理员可以再修改或删除。实现见 `reviewedRouteModels` 和 [路由行为说明](../../docs/codex-cli.md#路由行为与旧配置迁移)。
- **历史实际倍率**。对同一范围内可计算请求，用上游回报金额总和除以同一批请求的官方标准费用总和。缓存输入按普通输入价计算，缺少金额、用量、官方价或币种不一致时跳过。实现见 `loadGroupRankingCosts` 和 [倍率口径说明](../../docs/relay-stations.md#比较分组倍率)。

## 核心候选对照

| 项目 | 已覆盖的能力 | 与 ModelCheck 的关系 | 关键缺口或注意点 |
| --- | --- | --- | --- |
| [`uni-api-web`](https://github.com/yym68686/uni-api-web/tree/7d76489676a8f59848dcc1ad3ee9399fe35ad4b7) + [`uni-api`](https://github.com/yym68686/uni-api/tree/426c9bcd9c55f1ba665bcdba21fa84b4af4b7335) | New API、Sub2API 账号接入，浏览器登录助手，分组同步，检测 Key 和业务 Key，检测结果参与首次接入，Responses、Chat Completions 和 Codex 网关 | **最接近完整流程，首选复用考察对象** | 观察倍率主要是检测账单实际费用 ÷ 倍率前费用，或近期业务账单。没有看到 ModelCheck 的官方标准费用合计口径。首次接入检查的是可用性、协议、价格、指纹和工具能力，不能等同于“人工鹈鹕过关才可改绑”。`uni-api-web` 根目录当前提交未见 LICENSE，复用授权需单独确认。 |
| [`EJCrystal/PrismLLM`](https://github.com/EJCrystal/PrismLLM/tree/2a644f73995ad76913a899e3ab599be7feac8d6c) | OpenAI Responses、Chat Completions 等协议，按凭据路由和故障转移，鹈鹕 SVG/HTML，历史记录，人工判定优先于自动判分 | **最接近质量评审与网关的单项目** | 路由 API 保存的是可用渠道凭据顺序。源码未显示人工判定会阻止新增或改绑路由，也未显示跨站官网登录、分组专用 Key 管理和 ModelCheck 的历史实际倍率。Apache-2.0。 |
| [`apache/casbin-gateway`](https://github.com/apache/casbin-gateway/tree/8658e62f634214330c1fd8c0303d010f9d44aa11) | 对 OpenAI 或 Anthropic 兼容端点做真实性探测，按测试项汇总评分，检查模型身份、工具、事件流、缓存计费和参数行为，支持 Codex provider 和首字耗时 | **最接近 API 真实性核验** | 面向本机代理和厂商端点，不处理中转站官网登录、分组专用 Key、固定 SVG 作品历史或人工过关路由。Apache-2.0。 |
| [`qixing-jk/all-api-hub`](https://github.com/qixing-jk/all-api-hub/tree/a6d071ef573f1b29ab8404c1e65f57c864d8dfc5) | 浏览器扩展，多站点账号、余额、用量和价格比较，API 与模型验证，New API、Sub2API 等网关管理，模型同步和客户端导出 | **最接近浏览器扩展和资产管理** | 价格比较是当前已加载数据的本地比较。绘图验证的 SVG 与调用明细只保留当前会话，重开后保留摘要。没有发现服务端 Responses/Chat 网关、作品人工门槛或按官方标准费用计算的历史倍率。AGPL-3.0。 |
| [`cita-777/metapi`](https://github.com/cita-777/metapi/tree/5ea2f9d50786fee93f7e6d41a0c6ba56b39afc06) | 聚合 New API、One API、OneHub、Sub2API 等平台，按实测成本、账户成本、目录价和回退值选路，自动发现、冷却、重试、日志和成本监控 | **适合做服务端聚合层** | `tokenRouter` 的观测成本是 `totalCost / successCount`，缺失时回退到配置、目录或默认值。它支持按分组读取和建 Key，也支持导入 All API Hub 备份，但没有 ModelCheck 的作品历史与人工结论流程。MIT。 |
| [`dromara/five-api`](https://github.com/dromara/five-api/tree/9c32a8f62607d63908aac2c9d1111cdfdde9dbd4) | OpenAI 和 Anthropic 原生透传，Codex，鹈鹕动画和题目测试，作品留档 | **适合复用检测题和网关协议参考** | 鹈鹕结果是回归信号，项目说明明确不会自动停用渠道。没有看到人工结论驱动远端分组路由。MIT。 |
| [`ZYH1207/ManageAPI`](https://github.com/ZYH1207/ManageAPI/tree/396dc959551a4f3e3badc30e50fe767bd9532fd1) | 多站点同步分组，按完整性、可用率、价格和体验自动选站，失败自动回退，Codex Responses 转 Chat | **覆盖自动路由和协议转换** | 选站是自动质量分和有效成本，非人工作品门槛。Responses 采用转换路径，和 ModelCheck 的上游 Responses 流式校验边界不同。MIT。 |
| [`guliansheng/gateway-ops`](https://github.com/guliansheng/gateway-ops/tree/2ecf6a97362e58744d18a95fc3ae423ccf39069f) | 面向 New API、Sub2API 的运营后台，分组检测，鹈鹕与糖果测试，历史手动改判，倍率和成本分析 | **覆盖运营侧检测和人工改判** | README 要求管理员在 Sub2API 后台为销售分组手动创建和绑定 Key。它是运营管理后台，不是 ModelCheck 的跨站导入与个人路由工作台。 |
| [`Enzo2333/JuanProxy`](https://github.com/Enzo2333/JuanProxy/tree/4873a9fc4aa621d4a8050dbe430c095eeed67c7a) | 双协议转发，同步分组，按优先级或实际倍率选站，失败自动切换 | **覆盖自动成本路由** | “实际倍率”可以是锁定值，或远端倍率乘自定义倍数。没有人工鹈鹕评审门槛。 |
| [`zyh-0905/Super-Router`](https://github.com/zyh-0905/Super-Router/tree/24ea3002cb5331618822e855bee2f214abf33866) | New API、Sub2API、推理探针，余额差反推真实倍率，按实测成本选路 | **覆盖实测倍率和自动选路** | 倍率由余额差、Token 和官网价反推，口径不同于 ModelCheck 的上游账单 ÷ 官方标准费用。检测结论是启发式信号，不是人工过关。 |
| [`LinX-Wang/gpt-relay-price-monitor`](https://github.com/LinX-Wang/gpt-relay-price-monitor/tree/20bd7bcf7b44f67f11b08ac8457c6712c965d18d) | 浏览器连接多个站点，价格、倍率、余额、验纯历史和真实用量看板 | **覆盖价格与验纯分析** | 验纯服务需要另外安装，项目本身不提供 ModelCheck 的固定作品、人工路由门槛或 Codex 网关。 |
| [`taoAIGC/ferrydeck`](https://github.com/taoAIGC/ferrydeck/tree/8312e721795a7079e40d6e09c02a8a1245262ee2) | macOS 桌面端，识别 New API、Sub2API，分组浏览，专用 Key，Codex 配置，近 7 天成本、倍率、缓存命中率和 sayhi 测试 | **覆盖用户侧分组选择和成本查看** | 支持站点类型较少，固定鹈鹕作品和人工路由门槛不是其流程。New API 成本使用有效 Token 口径，文档明确没有“实际倍率”。MIT。 |

## 按功能核对

### 站点导入、分组和 Key

`uni-api-web` 的公开说明明确写出 New API 与 Sub2API 的自动识别、浏览器登录助手、分组同步、专用测试 Key 和业务 Key。首次接入还会校验检测状态、协议、模型匹配、价格异常、工具能力和指纹，见 [`README.md`](https://github.com/yym68686/uni-api-web/blob/7d76489676a8f59848dcc1ad3ee9399fe35ad4b7/README.md#L298-L300)、[L312-L320](https://github.com/yym68686/uni-api-web/blob/7d76489676a8f59848dcc1ad3ee9399fe35ad4b7/README.md#L312-L320) 和 [L396-L404](https://github.com/yym68686/uni-api-web/blob/7d76489676a8f59848dcc1ad3ee9399fe35ad4b7/README.md#L396-L404)。这部分与 ModelCheck 重叠最多。

`metapi` 可以读取 Sub2API 分组并在创建 Token 时携带 `group_id`，见 [`sub2api.ts`](https://github.com/cita-777/metapi/blob/5ea2f9d50786fee93f7e6d41a0c6ba56b39afc06/src/server/services/platforms/sub2api.ts#L1049-L1074)。它更像已知平台的服务端适配器，不负责 ModelCheck 这类浏览器授权和历史工作台。

### 质量检测与人工结论

`PrismLLM` 的鹈鹕检测要求内联、自动播放和循环的 SVG。最终判定顺序明确为人工判定、判分器、结构检查，见 [`docs/iq-test.md`](https://github.com/EJCrystal/PrismLLM/blob/2a644f73995ad76913a899e3ab599be7feac8d6c/docs/iq-test.md#L12-L24) 和 [`IqTest.kt`](https://github.com/EJCrystal/PrismLLM/blob/2a644f73995ad76913a899e3ab599be7feac8d6c/prism-app/src/main/kotlin/dev/soven/prismllm/proxy/IqTest.kt#L171-L186)。管理 API 提供人工判定入口，见 [`AdminRoutes.kt`](https://github.com/EJCrystal/PrismLLM/blob/2a644f73995ad76913a899e3ab599be7feac8d6c/prism-app/src/main/kotlin/dev/soven/prismllm/api/AdminRoutes.kt#L1028-L1060)。这证明“人工评审”已有重复实现，但没有证明它被接到了路由改绑限制。

`five-api`、`gateway-ops`、`new-api-cockpit`、`pelican-iq` 和多个小型工具也实现了鹈鹕作品或人工清单。其中 `five-api` 把鹈鹕结果定义为回归信号，不自动停用渠道，见 [`README.md`](https://github.com/dromara/five-api/blob/9c32a8f62607d63908aac2c9d1111cdfdde9dbd4/README.md#L173-L178)。`pelican-iq` 更像独立的人工画廊，提供八项勾选并保存历史，见 [`README.md`](https://github.com/cjw414522569/pelican-iq/blob/3fe3ef6c6368fe6d4cfaf472fae39f159a4ce6f0/README.md#L40-L54)。

`casbin-gateway` 走另一条路线。它把真实性测试拆成公开测试项和报告，覆盖模型身份、缓存计费、参数和事件行为，还能对兼容端点单独探测。它适合借鉴测试报告模型，不能替代 ModelCheck 的站点分组与作品评审工作流，见 [`README.md`](https://github.com/apache/casbin-gateway/blob/8658e62f634214330c1fd8c0303d010f9d44aa11/README.md#L242-L289)。

### 路由和 Codex

`PrismLLM` 的路由保存接口只允许选择当前存在、启用、支持模型和协议的凭据，见 [`ModelCredentialRoutes.kt`](https://github.com/EJCrystal/PrismLLM/blob/2a644f73995ad76913a899e3ab599be7feac8d6c/prism-app/src/main/kotlin/dev/soven/prismllm/api/ModelCredentialRoutes.kt#L89-L121) 和 [`ModelCredentialRouteDirectory.kt`](https://github.com/EJCrystal/PrismLLM/blob/2a644f73995ad76913a899e3ab599be7feac8d6c/prism-app/src/main/kotlin/dev/soven/prismllm/repo/ModelCredentialRouteDirectory.kt#L59-L83)。这与“凭据当前可用”相近，与“本人对具体作品判过关”不同。

`uni-api` 原生支持 Responses、Chat Completions 和 Codex 引擎，并提供 `automatic_engine`、`temporary_channel_import` 等控制面能力，见 [`README.md`](https://github.com/yym68686/uni-api/blob/426c9bcd9c55f1ba665bcdba21fa84b4af4b7335/README.md#L22-L22) 和 [`README.md`](https://github.com/yym68686/uni-api/blob/426c9bcd9c55f1ba665bcdba21fa84b4af4b7335/README.md#L392-L432)。它适合作为候选网关后端，但仍需要控制台决定哪些分组可以进入路由。

### 倍率和成本

`uni-api-web` 区分近期业务账单、检测账单、公布倍率和历史倍率，检测倍率的源码是 `actual_cost / total_cost`，见 [`sub2api_observed_rates.go`](https://github.com/yym68686/uni-api-web/blob/7d76489676a8f59848dcc1ad3ee9399fe35ad4b7/analytics-api/sub2api_observed_rates.go#L34-L44) 和 [`channelBilling.ts`](https://github.com/yym68686/uni-api-web/blob/7d76489676a8f59848dcc1ad3ee9399fe35ad4b7/src/channelBilling.ts#L36-L49)。它与 ModelCheck 都使用真实账单，但分母和筛选范围不同，不能直接视为同一指标。

`metapi` 用成功次数和总成本得到观测单位成本，见 [`tokenRouter.ts`](https://github.com/cita-777/metapi/blob/5ea2f9d50786fee93f7e6d41a0c6ba56b39afc06/src/server/services/tokenRouter.ts#L1577-L1611)。`Super-Router` 用余额差、Token 和官网价反推倍率，见 [`README.md`](https://github.com/zyh-0905/Super-Router/blob/24ea3002cb5331618822e855bee2f214abf33866d/README.md#L39-L47)。`ferrydeck` 的文档则明确写出 Sub2API 才计算“实际倍率”，New API 没有官方价合计，因此没有实际倍率，见 [`docs/DESIGN.md`](https://github.com/taoAIGC/ferrydeck/blob/8312e721795a7079e40d6e09c02a8a1245262ee2/docs/DESIGN.md#L100-L107)。这些项目的指标可以参考，不能直接替换 ModelCheck 的排名结果。

## 复用建议

| 目标 | 建议 | 原因 |
| --- | --- | --- |
| 尽量少写站点适配和 Codex 网关 | 先评估 `uni-api-web` + `uni-api` | 已有站点识别、登录助手、分组同步、检测 Key、业务 Key、检测参与首次接入和双协议网关。需要补齐人工作品门槛、历史倍率口径和 ModelCheck 的复测保留规则。 |
| 复用鹈鹕作品和人工判定 | 参考 `PrismLLM`、`five-api`、`pelican-iq` | 已有题目、HTML/SVG 提取、历史记录和人工结论。需要把判定绑定到站点×分组×模型，并接入新增/改绑路由事务。 |
| 建立跨站资产管理 | 评估 `all-api-hub`，再看 `metapi` 的平台适配 | `all-api-hub` 强在浏览器扩展和账号资产，`metapi` 强在服务端聚合和分组 Token。两者都需要 ModelCheck 的人工门槛和指标口径适配。 |
| 只替换通用网关 | 可比较 `PrismLLM`、`metapi`、`ManageAPI`、`five-api` | 它们已有协议、凭据、路由或故障切换，但替换范围会丢失当前项目的站点导入和质量评审流程。 |

## 许可与实施风险

- `PrismLLM`、`uni-api`、`all-api-hub`、`metapi`、`ManageAPI`、`five-api`、`Ferrydeck` 均在核对提交中带有公开许可证，分别以 Apache-2.0、AGPL-3.0、MIT 等为准。组合或改造前仍需检查依赖许可证和分发方式。
- `uni-api-web` 当前核对提交的仓库根目录没有发现 LICENSE 文件。可以研究其公开实现，不能据此默认允许复制、分发或嵌入。
- 上述项目都只做了源码和文档核对。真实兼容性还需要用测试账号验证登录、分组权限、账单字段、流式事件和协议边界。

## 主要来源

- [ModelCheck README](../../README.md)
- [ModelCheck 中转站与检测说明](../../docs/relay-stations.md)
- [ModelCheck Codex 接入说明](../../docs/codex-cli.md)
- [uni-api-web](https://github.com/yym68686/uni-api-web/tree/7d76489676a8f59848dcc1ad3ee9399fe35ad4b7)
- [uni-api](https://github.com/yym68686/uni-api/tree/426c9bcd9c55f1ba665bcdba21fa84b4af4b7335)
- [PrismLLM](https://github.com/EJCrystal/PrismLLM/tree/2a644f73995ad76913a899e3ab599be7feac8d6c)
- [Casbin Gateway](https://github.com/apache/casbin-gateway/tree/8658e62f634214330c1fd8c0303d010f9d44aa11)
- [all-api-hub](https://github.com/qixing-jk/all-api-hub/tree/a6d071ef573f1b29ab8404c1e65f57c864d8dfc5)
- [metapi](https://github.com/cita-777/metapi/tree/5ea2f9d50786fee93f7e6d41a0c6ba56b39afc06)
- [five-api](https://github.com/dromara/five-api/tree/9c32a8f62607d63908aac2c9d1111cdfdde9dbd4)
- [ManageAPI](https://github.com/ZYH1207/ManageAPI/tree/396dc959551a4f3e3badc30e50fe767bd9532fd1)
- [Super-Router](https://github.com/zyh-0905/Super-Router/tree/24ea3002cb5331618822e855bee2f214abf33866d)
- [Ferrydeck](https://github.com/taoAIGC/ferrydeck/tree/8312e721795a7079e40d6e09c02a8a1245262ee2)
