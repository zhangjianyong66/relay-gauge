# 各环境部署、回滚

共库模式下可独立部署各节点。两端部署脚本都只提供检查、部署和回滚三个操作。

```bash
./deploy/deploy-local.sh --check
./deploy/deploy-local.sh --deploy
./deploy/deploy-local.sh --rollback

./deploy/deploy-ecs2.sh --check
./deploy/deploy-ecs2.sh --deploy
./deploy/deploy-ecs2.sh --rollback
```

## 检查

`--check` 构建本次候选程序、只读核对数据库身份，并检查当前服务及登录页。ECS2 还会检查服务依赖、证书、DNS 和 Nginx 配置。检查不会停止或启动服务，也不会执行数据库备份。

## 首次切换前准备安全版本

所有环境都必须使用新版脚本。`--check` 不证明回滚点可用。当前程序仍会查账或本机服务已停止时，不能把当前文件当作健康回滚点。首次切换须预置独立演练过的仅估算版本，或已有符合要求的 `previous-good`。没有安全版本时拒绝替换，不要先重启旧程序。

1. 在已复核、仅估算的基线源码上构建，`SAFE_DIR` 指向私有构建目录。保留构建来源和摘要，核对目标平台。能力标识防止误选旧版，不能代替可信来源校验。

   ```bash
   CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -buildvcs=false -o "$SAFE_DIR/relaygauge" ./cmd/relaygauge
   "$SAFE_DIR/relaygauge" -rollback-capability
   sha256sum "$SAFE_DIR/relaygauge"
   ```

2. 确认输出 `relaygauge:estimate-only:v1`。在隔离共库用模拟上游验证候选切换、安全版本恢复、重新启动和旧积压：查账队列无增量、主动查账为零，请求终态、费用及历史完整。每个目标程序目录下按 `.relaygauge-releases/<sha256>/relaygauge` 留存演练过的可执行普通文件，限制目录写权限，复核摘要。通过私有部署配置设置 `RELAYGAUGE_SAFE_ROLLBACK_SHA256` 为对应小写摘要。该值在需要预置版本以及显式回滚时优先于 `previous-good`；切换成功并确认记录可用后取消设置。
3. 选择无在途请求的窗口逐节点切换。共库结构变更前另行备份并排空全部写入。部署脚本不备份或恢复数据库。保留历史账单、任务、元数据及表结构，不清库、不重放。混跑旧节点可能继续查账，不能在混跑期间验收。

## 部署与回滚

`--deploy` 核验候选和数据库身份。当前程序健康且支持仅估算时，保存为本次回滚点；否则按上文校验安全版本。本机允许 `inactive` 或 `failed`，运行中但不健康则拒绝替换。ECS2 要求当前 MC 健康；停用归档旧服务后不再自动启动旧服务或还原旧布局。

安装前检查程序标识和 SHA-256，失败不得启动未核验的程序。候选启动或健康检查失败时尝试自动恢复安全版本；恢复失败则保持停止，排查依赖、端口和服务日志。`--rollback` 也只允许安全版本；回滚前健康且安全的程序可作为下一次回滚点。禁止使用旧脚本、归档服务或仅凭旧摘要恢复查账版本。

每个节点核对进程、登录页、请求终态、历史与费用，再继续下一节点。异常时停止推进，回退至已验证版本。全部升级、重启及回退演练后都应复核队列和上游调用；单独记录取消查账产生的 SQL/s 和双向字节变化，不归入调度优化。
