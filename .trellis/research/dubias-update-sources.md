# Dubias 上游版本发现与特征数据校验依据

**2026-12-26 · 能固定数据来源，不能从 SDK 版本推导受信包。** [上游发布任务](https://github.com/Ikaleio/dubias/actions/runs/51051161888/job/157624497370)第二次尝试的构建和发布记录均指向 `lmfpd-data@0.0.1797940686959`，对应[源码提交](https://github.com/Ikaleio/dubias/commit/567fb2bf8c381a30f5871a7311babc1530cb7492) `567fb2bf8c381a30f5871a7311babc1530cb7492`。这是可复查的发布实例，不是长期有效的 latest 声明。仅核对公开 GitHub 文件、摘要和发布元数据；未下载 npm 包或验证其来源证明，未采样、评分或测试准确率。

## 怎样发现和固定版本

- 查询上游 [Tags](https://api.github.com/repos/Ikaleio/dubias/tags) 见 12 个 SDK 标签，最高 `sdk/v0.4.0` 和 `sdk/go/v0.4.0` 指向[另一提交](https://github.com/Ikaleio/dubias/commit/103600fbfaab6fc03487810d52a11ab918a3ee0b)；[公开 Releases](https://api.github.com/repos/Ikaleio/dubias/releases) 为空。核对时 main 比上述数据提交[多三次提交](https://github.com/Ikaleio/dubias/compare/567fb2bf8c381a30f5871a7311babc1530cb7492...fec1f13a4a747eddbe6b787dd07d4d70a6eb5c08)，未改 `data/`。分支移动不代表数据变化。
- 从[数据发布记录](https://api.github.com/repos/Ikaleio/dubias/actions/workflows/publish-data.yml/runs)找候选，核对实际发布步骤、精确包版本与运行的 `head_sha`。[工作流](https://github.com/Ikaleio/dubias/blob/567fb2bf8c381a30f5871a7311babc1530cb7492/.github/workflows/publish-data.yml#L45-L73)通常跳过相同 `bundle.json`，也可强制重发；成功运行不一定发包。发布请求 npm provenance；[打包脚本](https://github.com/Ikaleio/dubias/blob/567fb2bf8c381a30f5871a7311babc1530cb7492/sdk/scripts/build-data-package.ts#L9-L32)默认用 `0.0.<毫秒时间戳>`，可覆盖。包版本、库构建时间和检测器摘要各有含义，不能互换。

## 固定快照能拿到什么

[源码数据目录](https://github.com/Ikaleio/dubias/tree/567fb2bf8c381a30f5871a7311babc1530cb7492/data)含参考样本、完整派生库和检测器，另有入库题集、分词器库、色图和[采样归档索引说明](https://github.com/Ikaleio/dubias/blob/567fb2bf8c381a30f5871a7311babc1530cb7492/data/collections/README.md)。以下是本次对固定提交原文件逐一计算的 SHA-256，不是上游签名清单：

| `data/` 文件 | SHA-256 |
| --- | --- |
| `unified_reference.jsonl` | `d3d749df723de233549c136d1d7457de48daa812f30bc11455bb82a231a8dba5` |
| `unified_bank.json` | `1968cc40427d4f6b437c7630975fe60e58eb010bd53ae15e325bf34eaaae7899` |
| `shared_detector.bin` | `3910a6041914fdcee18b55bbd7e210a1d59164087365d81e934023549a8b0a82` |

库和检测器头均指向上述参考摘要、89 个候选和 `2026-12-22T07:32:45.044Z` 这一库构建时间。三项摘要与 [RelayGauge 固定值](../../internal/dubiaspackage/package.go#L22-L34)一致。

- **SDK 数据包**：[打包清单](https://github.com/Ikaleio/dubias/blob/567fb2bf8c381a30f5871a7311babc1530cb7492/sdk/scripts/build-data-package.ts#L20-L32)生成 `package.json`，声明 MIT，复制根 [LICENSE](https://github.com/Ikaleio/dubias/blob/567fb2bf8c381a30f5871a7311babc1530cb7492/LICENSE)、`bundle.json` 和检测器分块，不含完整库和参考文件。再分发保留版权及许可声明；该快照未见 `data/` 另设许可证，不外推到外部归档或未来版本。
- **传输摘要**：[生成逻辑](https://github.com/Ikaleio/dubias/blob/567fb2bf8c381a30f5871a7311babc1530cb7492/web/scripts/sync-data.ts#L45-L102)在 `bundle.json` 内联构建时间、候选 ID、显示名、家族及回答数。`parts` 指明拼接顺序，`bytes` 是压缩总长，`sha256` 只覆盖解压后的检测器，不覆盖候选元数据。块名仅带整份压缩内容的截短摘要。网页 `manifest.json` 另列多文件分块及长度；网页参考和库经处理，不能直接套用源码摘要。
- **兼容性**：[Go SDK](https://github.com/Ikaleio/dubias/blob/567fb2bf8c381a30f5871a7311babc1530cb7492/sdk/go/data.go#L29-L92)本地读取库和检测器，核对 `shared-detector-v2`、构建时间、候选顺序和回答数。[联网刷新](https://github.com/Ikaleio/dubias/blob/567fb2bf8c381a30f5871a7311babc1530cb7492/sdk/go/data.go#L198-L249)还核对 `lmfpd-data-v1`，但把声明的 SHA-256 当缓存版本，未重算解压内容摘要。检测器[内嵌校准元数据](https://github.com/Ikaleio/dubias/blob/567fb2bf8c381a30f5871a7311babc1530cb7492/sdk/go/codec.go#L108-L116)；[概率计算](https://github.com/Ikaleio/dubias/blob/567fb2bf8c381a30f5871a7311babc1530cb7492/sdk/go/ranker.go#L219-L231)另查 `shared-confidence-v2`、方法、温度、基础与参考摘要及候选顺序。加载成功不保证有有效校准。

## RelayGauge 仍须独立提供什么

按[现有设计](../../docs/model-fingerprint-design.md#L106-L110)，同源摘要重算只能确认字节一致，核实上游发布来源也不能替代本项目批准。需独立提供受信清单摘要与准入记录，绑定来源提交、原文件及精简索引、检测器与校准、候选顺序、固定三题和采样配置、SDK 与构建器版本，并核对许可、兼容性及撤销状态。上游包不含这套清单，也不是本地运行目录。

[现有校验器](../../internal/dubiaspackage/package.go#L530-L539)固定来源提交、三项摘要、SDK 和候选数；即使新版沿用相同 schema，也不能直接替换。在线更新怎样分发独立信任依据、批准新兼容组合并保留可回退版本，仍是产品与工程决策，不是本次研究已实现的能力。
