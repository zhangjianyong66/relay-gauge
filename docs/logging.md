# 结构化日志

Go 服务统一使用标准库 `log/slog` 输出一行一个 JSON 对象到标准错误。systemd 会将标准输出和标准错误收集到 journald。默认日志级别为 `INFO`，可通过 `-log-level debug|info|warn|error` 调整。现有标准库 `log` 调用经由 `slog.SetDefault` 进入同一 JSON 输出。

每条日志包含时间、级别和消息。应用事件另带稳定的 `event` 字段，以及事件相关的字段。HTTP 服务错误含内部 `request_id`、方法、路径、HTTP 状态和耗时。Codex 中转完成及请求记录保存失败含内部 `request_id`、协议、模型、终态、保存阶段和 HTTP 关联编号（如有）。数据库错误记录错误类型、错误文本和可用的 MySQL 错误码、SQLSTATE。

日志不记录请求或响应正文、查询参数、授权头、Key、密码、Cookie、数据库连接串、账单站点请求编号或 IP 地址。HTTP 路径仅记录不含查询串的 `URL.Path`。普通成功 HTTP 请求不逐笔记录。业务事件、Codex 中转请求完成、异常 HTTP 状态和操作失败仍会记录。实例运行锁探测短暂失败并恢复时记录 `instance.lease_probe_recovered`；确认锁丢失或连续探测失败达到上限时记录 `instance.lease_lost`，其中 `reason` 区分 `lock_not_owned` 与 `probe_failed`，便于判断任务为何显示「执行实例已停止」。

## 数据库流量

每五分钟和正常关闭时，`database.traffic` 输出进程窗口总量，`database.contribution` 给出同一匿名 `node` 下按池、业务、类别分组的实际收发、SQL/s 和占比。两者不相加。节点标记每次启动重新生成，`INFO` 以上的日志阈值会隐藏汇总。字段口径与独占库验证见[数据库流量](db-traffic.md)。

## 查询服务日志

本机用户服务：

```bash
journalctl --user -u relaygauge.service --since today --no-pager -o json
```

ECS2 MC 服务：

```bash
ssh "${RELAYGAUGE_REMOTE_USER:-root}@${RELAYGAUGE_REMOTE_HOST}" journalctl -u "$RELAYGAUGE_MC_SERVICE" --since today --no-pager -o json
```

过滤请求记录保存失败事件：

```bash
journalctl --user -u relaygauge.service --since today --no-pager -o cat | jq -R 'fromjson? | select(.event == "codex.request_record_write_failed")'
```

重点检查 `request_id`、`phase`、`storage_phase`、`error_type`、`mysql_code` 和 `sqlstate`。其中 `phase` 表示代理调用所处的大阶段，`storage_phase` 表示存储事务内失败的操作。HTTP 错误的 `request_id` 是 HTTP 关联编号；Codex 事件另含中转请求 `request_id`。

路由快照提交后的自动检测提交失败单独记录 `codex.pelican_submit_failed`（`pelican_channel_selected`）；质量暂停通知写入失败记录 `codex.quality_notification_failed`（`notify_quality_paused`）。两者可按 `request_id` 关联中转结果，不表示请求记录写入失败，也不改变业务响应。

查看 `codex.requests_recovered` 的 `count` 可核对每批恢复数量，`codex.request_recovery_failed` 表示检查或更新失败。日志用于诊断失败，不能补全历史请求缺失的真实终态。日志留存和轮转沿用 journald 的主机配置。
