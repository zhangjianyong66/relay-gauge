# New API 使用日志的流吞吐

## 当前结论

核对截图标注的官方版本 [v1.0.0-rc.52](https://github.com/QuantumNous/new-api/releases/tag/v1.0.0-rc.52)。使用日志的「流」列以输出 Token 数除以请求日志的总耗时秒数。只有 `completion_tokens > 0` 且 `use_time > 0` 才计算，桌面日志单元格用 `Math.round` 四舍五入显示整数 t/s。输入和缓存 Token 不参与分子，首字等待包含在分母中。[日志列](https://github.com/QuantumNous/new-api/blob/04dfcbb7128982d78b63a2ecb15f6d20c7305f44/web/src/features/usage-logs/components/columns/common-logs-columns.tsx#L707-L727) · [显示格式](https://github.com/QuantumNous/new-api/blob/04dfcbb7128982d78b63a2ecb15f6d20c7305f44/web/src/features/usage-logs/components/timing-metrics-cell.tsx#L171-L180)

文本请求结算用当前 Unix 整秒减开始时的 Unix 整秒，两个时间戳分别取整。因此日志页面的 8.0 秒只有整秒精度。移动端通用日志卡片使用相同除法。[耗时来源](https://github.com/QuantumNous/new-api/blob/04dfcbb7128982d78b63a2ecb15f6d20c7305f44/service/text_quota.go#L233) · [结算写日志](https://github.com/QuantumNous/new-api/blob/04dfcbb7128982d78b63a2ecb15f6d20c7305f44/service/text_quota.go#L554) · [移动端](https://github.com/QuantumNous/new-api/blob/04dfcbb7128982d78b63a2ecb15f6d20c7305f44/web/src/features/usage-logs/components/common-log-mobile-card.tsx#L198-L203)

用户截图前三行分别为 183 ÷ 8 = 22.875 → 23 t/s、281 ÷ 14 ≈ 20.07 → 20 t/s、968 ÷ 24 ≈ 40.33 → 40 t/s。

## 分组性能统计的区别

该版本另有性能统计 `avg_tps`，按累计输出 Token 除以累计生成秒数。对有首响应时间的流式请求，生成耗时从首响应算起；没有有效首响应或生成耗时非正时，使用请求总耗时。这个数字可能与按上面日志的总耗时汇总得到的数值不同。[请求采样](https://github.com/QuantumNous/new-api/blob/04dfcbb7128982d78b63a2ecb15f6d20c7305f44/pkg/perf_metrics/metrics.go#L45-L68) · [聚合公式](https://github.com/QuantumNous/new-api/blob/04dfcbb7128982d78b63a2ecb15f6d20c7305f44/pkg/perf_metrics/metrics.go#L323-L331)
