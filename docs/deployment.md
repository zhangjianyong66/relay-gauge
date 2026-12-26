# 构建与部署 RelayGauge

开发验收使用[本机隔离测试环境](test-environment.md)：`./scripts/test.sh accept` 自动运行浏览器验收，`./scripts/test.sh serve` 启动临时工作台供手动调试。下文的本机和远端部署脚本操作常驻服务，不是测试入口。

## 公开仓库中的部署配置边界

个人域名、远端主机名、DNS 目标、部署目录、服务端口、证书目录、数据库名称和凭据目录属于私有部署配置，不写入仓库，统一通过 `deploy/config.example.env` 中的环境变量或私有配置文件提供。浏览器扩展下载时按当前工作台来源生成精确的 `externally_connectable` 和后台来源白名单，也可通过 `RELAYGAUGE_EXTENSION_WORKSPACE_ORIGINS` 显式指定多个来源。

## 敏感信息检查

### 每次提交前独立预检

每次准备提交（包括合并提交），先在**本次提交的工作树根目录**、与提交相同的环境中运行：

```bash
python3 -I scripts/commit_preflight.py
```

预检核对当前目录、项目入口和 Git 工作树归属（含关联工作树的反向引用），再复用[只读诊断](#只读诊断当前工作树)检查实际生效的两个钩子、工具和规则。它不依赖钩子触发，不安装、修复或改写配置。开发初期可以主动运行；阅读和日常测试不要求当前工作树已安装钩子。

- **退出 0**：只证明当前工作树此刻的检查通过。不保存结果，不跨提交或工作树复用。继续核对文件、暂存差异和提交说明，运行 `./scripts/check-sensitive.sh staged`。提交时仍由 `pre-commit` 扫描暂存内容、`commit-msg` 扫描说明；推送前仍须检查[提交范围](#扫描范围)。预检不拦截任意直接执行的 `git commit`。
- **非零或未完成**：暂停提交。退出 1 按下方诊断状态核对配置、组件和规则；退出 2 先核对工作树根目录、Git 登记、配置和诊断入口，排除 `GIT_DIR`、`GIT_COMMON_DIR`、`GIT_WORK_TREE`、`GIT_CONFIG` 临时覆盖。不要自动安装、修复或降级。核实原模式并经授权处理后，重新运行预检；不要公开私有配置、路径或原始日志。

### 安装安全钩子

本地钩子仅在明确安装的工作树生效，不修改全局配置。使用 Git、Bash、Python 3.9+ 和 Gitleaks 8.30.1。安装脚本在缺少 CLI 时使用 curl 和 tar 下载官方发布包，核对固定 SHA-256 后安装到 `~/.local/bin`，支持 Linux 和 macOS 的 x64/arm64。已有不同版本、钩子或配置冲突时停止，不覆盖。

```bash
# 在项目根目录选择一种安装方式
./scripts/install-security-hooks.sh             # 公共规则，启用 pre-commit 和 commit-msg
# ./scripts/install-security-hooks.sh --private  # 公共规则 + 必需的本机私有规则
# ./scripts/install-security-hooks.sh --tool-only  # 仅安装扫描工具（不修改 Git）
```

如需私有检查，先在仓库外创建 `${XDG_CONFIG_HOME:-$HOME/.config}/relaygauge/sensitive-patterns.json`，仅本人可读写（0600）。格式为非空 JSON 字符串数组，例如 `["private-host.example.invalid"]`。只填需要拦截的非凭据标识，**不要将真实密钥或密码存成匹配规则**。按字面值检查路径、内容和提交说明；配置后缺失、损坏或权限不符都会阻止检查通过。仅在确认配置由本工具安装、没有用户改动时，才用 `./scripts/install-security-hooks.sh --uninstall` 移除当前工作树设置，保留私有文件和工具；切换模式时先卸载再安装。

### 只读诊断当前工作树

在**每个工作树根目录**、与提交相同的环境中运行 `python3 -I scripts/security_hooks.py`。它核对 Git 实际解析的钩子位置、配置来源与安装脚本格式，逐一检查 `pre-commit`（暂存内容）、`commit-msg`（提交说明）、执行权限和扫描入口。启动钩子需要原始 `PATH` 能找到 Bash，且 `HOME` 非空；仅扫描入口启动后才追加 `$HOME/.local/bin` 查找工具。不执行钩子、不改配置、不安装工具、不扫描工作区内容；仅在临时目录用合成样本验证公共规则，按扫描器原有要求校验已启用的私有规则。输出不含路径和规则原文。

- 退出 **0**：`owner=managed config=active` 且各项检查通过。`mode=public` 对应 `private=disabled`；需要私有检查时必须看到 `mode=private` 和 `private=ok`。
- 退出 **1**：未安装、异常或无法确认。`not-installed` 表示未发现安装记录，确认无既有配置后按需安装。`missing-reference`、`missing-file`、`missing-hookspath` 分别表示缺少登记、目标文件或生效路径；`broken-reference` 表示引用不匹配。`legacy` 或 `legacy-*` 提示改名前的引用或键。先核对原设置和备份，模式不明时不要按公共模式重装。
- `owner=custom` 表示自定义配置，`owner=unknown` 表示归属未证实。即使实际目录恰好是 `.githooks`，也不能据此覆盖。`overridden` 时核对配置优先级。`missing`、`not-executable`、`unexpected`、`unsafe` 分别提示缺失、无执行权限、内容不符或符号链接；`invalid` 时检查对应规则和权限。暂停提交，解决后重新诊断。
- 退出 **2**：诊断未完成，先核对 Git 工作树、配置可读性和语法。任何非零结果都不是修复授权，不要公开原始配置或工具日志。

诊断是当前环境的快照，不替代实际提交拦截测试。公共检查分别验证默认规则样本和项目七类规则（令牌、认证头、连接串、私钥头、个人目录、数据库口令、部署标识），任一探针未命中对应规则即异常。变更钩子、扫描器或规则时同步复核入口模板、`SCANNER_SHA256` 和 `PUBLIC_PROBES`。使用已安装的指定版本 Gitleaks，运行 `python3 -I scripts/test_security_hooks.py` 在临时仓库验证多工作树隔离、历史配置、异常分类和只读性。

### 预览与修复旧安全钩子

仅处理改名前安装脚本留下的完整配置：当前工作树的精确 `includeIf` 条件、旧文件和字段均符合安装格式，诊断为 `owner=legacy config=legacy`，模式可证实。**仅剩失效引用或同名文件不能证明原模式**；文件缺失、来源不明、自定义钩子、目标已存在、其他工作树引用同一目标或组件异常时停止。先从可信备份核实并恢复原记录，不要猜测模式或直接重装。

1. 暂停相关工作树的提交和配置编辑。用普通用户在目标工作树根目录运行 `python3 -I scripts/security_hooks.py`。私有模式须在仓库外保留旧规则，并由本人先将副本放在新配置目录：`${XDG_CONFIG_HOME:-$HOME/.config}` 下的 `modelcheck` 和 `relaygauge` 子目录中各有一份 `sensitive-patterns.json`。两份都须满足上述安全要求，解析后的 JSON 数组逐项相同，顺序或大小写变化均拒绝迁移。修复不复制、改写或删除规则，不改变日常扫描的大小写处理。
2. 运行 `python3 -I scripts/repair_security_hooks.py preview`。只读核对原模式、影响范围和 `plan=` 后的摘要。若模式不符，请停止。不要公开摘要、配置或备份。
3. **只有明确授权本次变更后**，在同一环境运行 `python3 -I scripts/repair_security_hooks.py apply <预览摘要>`（用摘要替换整个占位符）。持有共享配置和新旧文件的 Git 锁后再次检查。只新建本工作树的 `relaygauge-security.config`，替换对应条件引用、移除旧文件并复诊；不修改全局配置、其他工作树的登记或钩子脚本。遇到锁冲突或预览失效时不要删锁，核实原因后重新预览。
4. 退出 **0** 表示预览成功、修复并通过复诊，或已健康无需操作；**1** 表示拒绝，**2** 表示用法或执行失败。修复后再次诊断，确认 `config=active` 且原模式不变，私有模式须有 `private=ok`。重复执行不会再写入。

变更前在仓库外的个人主目录新建 `.relaygauge-hooks-*` 私有目录（0700），保留 `config` 和 `modelcheck-security.config` 原文（0600）。共享配置可能包含其他私有设置，禁止上传。备份后、切换引用前、删除旧文件前和复诊时均复核跨工作树配置及引用归属；锁不能阻止其他工作树独立编辑配置。

持锁复诊通过是迁移提交点。在此之前失败会尝试仅撤销本次写入；锁丢失、配置被并发修改或新文件已被其他工作树引用时，不强行覆盖或删除。提交点之后才释放各锁，全部释放后才报告成功。解锁异常返回 **2**，列出异常锁及恢复状态；已提交的迁移保留，不在失锁后回滚。若提示未恢复、残留锁、临时文件残留或进程意外中断，停止提交，核对锁归属、最近备份和现场。先确认旧文件及其原权限，再逐项核对当前工作树的条件引用和新文件，**不要用整份旧 `config` 覆盖并发改动**。确认无冲突后人工恢复并重新诊断。

验证实际提交拦截用 `python3 -I -B scripts/test_security_hooks_repair.py`，仅在临时仓库用合成数据测试双钩子、正常提交、并发冲突与失败回滚；不要在日常仓库试提交违规样本。

### 扫描范围

| 命令 | 范围 |
| --- | --- |
| `./scripts/check-sensitive.sh staged` | 直接读取暂存区新增和变更的完整文件，不读取未暂存版本 |
| `./scripts/check-sensitive.sh message <说明文件>` | 由 `commit-msg` 检查本次提交说明 |
| `./scripts/check-sensitive.sh working` | 检查当前受控文件及未忽略的新文件，含已跟踪的个人记录 |
| `./scripts/check-sensitive.sh range <base> <head>` | 扫描 `base..head` 每次提交涉及的新文件版本和说明，包括后来删除的内容；首次提交用 40 个零作为 base，要求完整历史 |
| `./scripts/check-sensitive.sh snapshot <目录>` | 检查目录中所有普通文件，含隐藏文件；拒绝 Git 元数据和符号链接 |

发布前从已启用私有规则的工作树运行 `snapshot` 检查候选目录，不把私有规则复制进候选。新增个人日志及索引默认忽略，既有跟踪状态不变；公开快照只保留公共工作区索引模板。单独复核图片、二进制、临时包、Issue 和 PR；扫描不能保证识别未知格式或替代人工复核。CI 只执行公共规则，不能撤回已推送的数据。

检查返回 0 表示通过、1 表示命中、2 表示工具或输入异常。输出包含规则和定位信息，不输出命中原文。异常或命中时停止提交，核实、脱敏并重新检查。真实凭据曾公开时先吊销或轮换，再单独评估历史处理。仅对已验证的公开扩展公钥、模拟请求编号及合成测试夹具使用 `scripts/reviewed-lines.json` 中的文件、规则和去除首尾空白后的单行 SHA-256 精确例外。不要对整个目录放行。可运行 `python3 -I scripts/test_check_sensitive.py` 在临时仓库验证拦截逻辑。

## 构建

在项目根目录用 Go 1.25.7 或更高版本构建 Linux amd64 可执行文件。构建前的 `full` 需要[本机回归依赖](mysql-test-environment.md#运行条件和隔离)，不含浏览器验收。仅构建时执行第二条命令。

```bash
./scripts/test.sh full
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -o relaygauge ./cmd/relaygauge
```

## 命名变更的升级边界

RelayGauge 的部署服务名、程序名、默认配置目录、环境变量和私有扫描规则设置均使用新名称，程序不会读取旧名称配置，也不会自动把既有服务切换到新单元。不要把新版本的 `--check`、`--deploy` 或 `--rollback` 当作旧安装的原地升级入口。已有部署需由维护者单独规划并审核服务单元、二进制路径、私有部署配置和回滚方案；本仓库没有自动迁移旧服务的入口。

复用既有数据库前，应先停止旧入口并备份数据库及私有凭据。用新程序和原 `mysql.json`、原主密钥运行 `-init-db-identity`，该操作会验证可读取的历史密文后登记新身份表；不得清除旧表或更换主密钥来绕过验证。新入口通过 `-check-db` 后再单独安排服务切换。

当前扫描器不会加载旧 `modelcheck.sensitivePatterns` 键。使用本机私有规则的维护者应先保留旧文件，按[预览与修复旧安全钩子](#预览与修复旧安全钩子)核实归属和原模式，再迁移至 `relaygauge.sensitivePatterns`。重新诊断并确认 `./scripts/check-sensitive.sh working` 的输出显示私有规则已加载。

## 使用部署脚本

本机、远端服务收到停止信号后，最多等待 3 秒让进行中的 HTTP 请求结束，随后标记服务停止并强制关闭剩余连接。服务额外等待最多 20 秒让中转请求保存结束状态，再执行数据库清理。首次升级仍按旧程序的期限停机。后台清理和启动健康检查另计，systemd 的外层停止期限保持不变。

`deploy-local.sh` 和 `deploy-ecs2.sh` 的 `--check`、`--deploy`、`--rollback` 都向标准错误输出当前阶段、各阶段耗时和总耗时（毫秒，使用 GNU date）。失败时可查看失败阶段和自动回滚耗时。ECS2 本地总耗时已包含上传和远端执行，远端另列接收解包耗时与升级脚本明细，排查时无需相加。

已配置好 Linux amd64 本地入口时，可使用[本地部署脚本](../deploy/deploy-local.sh)。脚本只提供 `--check`、`--deploy` 和 `--rollback`。`--check` 要求当前用户的 `relaygauge.service` 和 `${RELAYGAUGE_LOCAL_TUNNEL_SERVICE}` 正在运行，并且不会停止或启动服务。部署和回滚由操作者明确运行，操作期间保持 `${RELAYGAUGE_LOCAL_TUNNEL_SERVICE}` 运行。脚本需要 Go、Bash、curl、flock、systemctl、ss、pgrep、sha256sum 和 install，无需 sudo。

脚本从服务单元配置定位程序，并核对配置指定的数据库。程序可以安装在 `~/.local/bin/relaygauge` 等位置。部署锁、临时构建目录和旧程序留存副本放在程序所在目录。

先复制 `deploy/config.example.env` 到私有配置文件（例如 `$XDG_CONFIG_HOME/relaygauge/deploy.env`）并填写远端主机、域名、目录、端口、证书目录和凭据目录。脚本以 Bash 加载该文件，请仅使用自己控制的文件并限制读取权限。无配置文件时也可直接导出同名环境变量；两者同时存在时以文件中的赋值为准。配置文件不应提交到仓库。可用 `RELAYGAUGE_DEPLOY_CONFIG` 指定其他路径。手动执行下文引用变量的命令前，先运行 `source deploy/load-config.sh`。

远端打包使用 `RELAYGAUGE_REMOTE_WORK_ROOT` 指定已存在的绝对目录，路径各段仅用英文字母、数字、点、下划线、加号或短横线，不含 `.` 或 `..` 相对路径段。

本机脚本使用 `RELAYGAUGE_LOCAL_PORT` 和 `RELAYGAUGE_LOCAL_TUNNEL_SERVICE` 核对端口及依赖服务。在项目根目录运行以下命令。

```bash
./deploy/deploy-local.sh --check
./deploy/deploy-local.sh --deploy
./deploy/deploy-local.sh --rollback
```

`--deploy` 会构建当前工作区，包含尚未提交的改动。首次替换仍会查账的版本或本机服务已停止时，必须先准备已演练的仅估算回滚版本；缺少安全回滚点拒绝替换。自动恢复和 `--rollback` 都不得恢复查账。配置 `RELAYGAUGE_SAFE_ROLLBACK_SHA256` 和留存文件见[部署与回滚操作手册](billing-upgrade.md)。

共库模式下，应用启动可能执行数据库迁移。迁移保留旧版所需的字段和表，使程序回滚后仍可读写数据库。部署脚本不备份或恢复数据库。

## 部署 ECS2 的 MC 入口

[部署脚本](../deploy/deploy-ecs2.sh) 通过 SSH 只管理 ECS2 主机。脚本使用 `RELAYGAUGE_REMOTE_HOST` 和 `RELAYGAUGE_REMOTE_USER` 连接远端，远端需要 root 权限。本地需要 Go、Bash、tar、sha256sum、awk 和 SSH。进入项目根目录执行以下命令。

远端部署停止应用后仅检查配置指定的应用端口与旧端口。

```bash
./deploy/deploy-ecs2.sh --check
./deploy/deploy-ecs2.sh --deploy
./deploy/deploy-ecs2.sh --rollback
```

远端可独立部署。`--deploy` 会在一次操作中停用并归档旧服务、切换至 MC 服务，并在候选检查失败时只恢复已核验的仅估算 MC 版本，不重启归档服务。`--rollback` 回退 MC 程序，同时保持当前 MC 站点布局。

如需迁移旧站点，应先核实私有配置中的服务、站点与证书，再执行升级。

候选启动失败时 ECS2 脚本自动恢复 MC 健康版本和部署前的旧服务状态。若恢复版本未通过健康检查，MC 服务保持停止。用 `ssh "${RELAYGAUGE_REMOTE_USER:-root}@${RELAYGAUGE_REMOTE_HOST}" journalctl -u "$RELAYGAUGE_MC_SERVICE" -n 100 --no-pager` 查看日志。

## 准备数据库配置

自部署工作台需准备独立的 MySQL 数据库，在私有配置目录中创建以下文件。临时测试工作台不复用这些配置。

| 文件 | 内容 |
| --- | --- |
| `mysql.json` | 含连接参数和预期目标 `expected_target` 的 JSON 对象，见下文。应用账户需要目标库的库级 `CREATE, SELECT, INSERT, UPDATE, DELETE, REFERENCES` 权限。 |
| `access-password` | 初始化共享工作台密码时读取。首次升级时，先从持有正确初始密码的入口启动。后续在工作台修改密码。 |
| `master-key` | 32 字节随机数的十六进制编码。仅为全新数据库生成，例如使用 `openssl rand -hex 32`。 |
| `node-id` | 正常启动时自动生成的节点标识。可写的 `config-dir` 直接保存该文件；systemd 部署通过 `LoadCredential` 传入持久源文件。重启和升级时保留。 |

每个 RelayGauge 节点的 `config-dir` 应单独保存。本机部署脚本从 `relaygauge.service` 的 `-config-dir` 参数读取配置目录，并在该目录中核对数据库配置、主密钥和节点 ID。首次单独安装服务时，在启动前于 `$RELAYGAUGE_CONFIG_DIR` 创建该文件；可运行以下命令生成 16 字节随机 ID。

工作台设置中的上游代理地址和站点开关保存在共享 MySQL，并按此节点 ID 隔离。部署服务无需新增代理配置文件或 systemd 凭据。每个运行节点必须能连接自己工作台设置中填写的代理地址；升级创建的代理配置表由服务启动时初始化，数据库账户需保留上文列出的库级权限。

```bash
openssl rand -hex 16 > $RELAYGAUGE_CONFIG_DIR/node-id
chmod 600 $RELAYGAUGE_CONFIG_DIR/node-id
```

若将可写的本机配置目录复制到新节点，先从新节点的副本中删除旧 `node-id`，再启动服务以生成新标识。

```bash
rm /path/to/copied-private-config/node-id
```

systemd 服务从 `LoadCredential` 源文件读取节点 ID，不能在只读凭据目录里生成新 ID。复制 systemd 配置目录后，应先在新节点的持久源文件中生成新 ID，再启动服务。

```bash
set -euo pipefail
node_id_tmp=$(mktemp $RELAYGAUGE_CONFIG_DIR/node-id.XXXXXXXX)
openssl rand -hex 16 > "$node_id_tmp"
chmod 600 "$node_id_tmp"
mv -T "$node_id_tmp" $RELAYGAUGE_CONFIG_DIR/node-id
```

### 登记数据库身份

首次登记数据库身份时，在可信的数据库主机上用**工作台的 MySQL 账户**连到指定库，执行只读查询 `SELECT @@server_uuid, DATABASE(), CURRENT_USER();`。把这三项结果填入 `expected_target`。在该库首次登记时，用 `openssl rand -hex 16` 生成一个独立的 `database_id`。接入已有库的其他入口从原配置取得这四项预期值和原 `master-key`。保留这些值作为核对依据，修改 socket 或连接参数时沿用。

```json
{
  "unix_socket": "/path/to/db/mysql.sock",
  "database": "example_database",
  "user": "example_user",
  "password": "<数据库密码>",
  "expected_target": {
    "server_uuid": "<查询返回的服务器 UUID>",
    "database": "example_database",
    "account": "example_user@localhost",
    "database_id": "<首次登记时生成的 32 位小写十六进制值>"
  }
}
```

在独立测试库首次登记，或升级已有库并已停止旧服务时，从可信入口运行以下命令。

```bash
./relaygauge -config-dir /path/to/private-config -init-db-identity
```

登记会核对服务器、库名和授权账户，取得数据库初始化锁，用主密钥逐条核验旧库的站点 Key、分组 Key、中转站会话、待确认的 Key 及 New API 管理令牌，再写入单行数据库身份和校验密文。空库和仅含旧版明文的库以本次登记的密钥建立校验依据。重复执行会核对已有记录。备份时保留身份表、私有配置和原主密钥。

### 通过 SSH 接入已有数据库

本地通过 SSH 连接配置的远端主机时，先在可信端核实 MySQL socket 路径（可查询 `SELECT @@socket;`）。以下示例在当前用户的私有目录创建转发 socket。完成后保持此 SSH 会话运行。

```bash
install -d -m 700 "$XDG_RUNTIME_DIR/relaygauge"
ssh -NT -o ExitOnForwardFailure=yes -o StreamLocalBindMask=0177 \
  -L "$XDG_RUNTIME_DIR/relaygauge/mysql.sock:$RELAYGAUGE_REMOTE_MYSQL_SOCKET" "${RELAYGAUGE_REMOTE_USER:-root}@${RELAYGAUGE_REMOTE_HOST}"
```

将本地 `mysql.json` 的 `unix_socket` 填为上述本地 socket 展开后的绝对路径。已有库继续使用首次登记时的 `expected_target` 和原 `master-key`。

## 核对连接并启动

在终端执行以下只读核对。已有工作台运行时也可执行。

```bash
./relaygauge -config-dir /path/to/private-config -check-db
```

Go 服务默认以 `INFO` 级别输出 JSON 结构化日志到标准错误，由 systemd 收集到 journald。可在手动启动时添加 `-log-level debug|info|warn|error` 调整级别。服务日志查询方式和字段约定见[结构化日志](logging.md)。

普通启动在同一条 MySQL 连接上执行相同核对，通过后才监听并初始化数据库。多个新版后端启动时依次执行迁移，每个后端在自己的工作连接上持有独立的运行锁。首次升级会将旧版遗留的未完成任务标记为失败。缺少身份记录、目标不符或无法解密校验密文时，启动日志会指明失败的核对项。

```bash
./relaygauge -listen 127.0.0.1:8769 -config-dir /path/to/private-config
```

如需一个扩展包支持多个工作台，在**运行工作台的进程**中设置 `RELAYGAUGE_EXTENSION_WORKSPACE_ORIGINS`（逗号分隔，包含协议和必要的端口，不允许通配符）。使用 systemd 时应在私有服务配置中设置，部署客户端的环境不会自动传给服务。变更后需重新下载并加载扩展，生成的 ZIP 包含配置的工作台地址，不应作为公开发布附件。

在 HTTPS 反向代理后运行时添加 `-secure-cookie`，并让反向代理保留 `Host`、覆盖 `X-Real-IP`。同一服务也通过本机 HTTP 回环入口访问时，服务会额外接受与请求 Host 完全一致的 HTTP 回环来源，并为该入口发放不带 `Secure` 的会话 Cookie；公网 HTTPS 来源仍按 `-secure-cookie` 和 `Host` 校验，并继续发放带 `Secure` 的 Cookie。其他 HTTP 来源不会因此获准。无 `Origin` 的请求沿用现有 Cookie 安全设置。分别从公网域名和本机回环地址登录，并确认各自会话可用；检查任意非回环 HTTP 来源仍被拒绝。ECS Nginx 站点应保留 `proxy_set_header Host $host;`。

## 部署配置与权限

生产部署的主机、域名、反向代理、systemd 单元、应用目录、监听端口、证书目录和数据库端点均属于私有部署配置。公开仓库只保留模板和变量名，实际值由私有 `deploy.env` 或环境变量提供；公开文档不记录实例数量、网络拓扑、真实域名、主机名、目录或端口。

部署脚本使用以下配置项渲染服务和反向代理模板，并执行健康检查、升级与回滚：

| 配置项 | 用途 |
| --- | --- |
| `RELAYGAUGE_REMOTE_HOST`、`RELAYGAUGE_REMOTE_USER` | 远端连接身份 |
| `RELAYGAUGE_MC_DOMAIN`、`RELAYGAUGE_LEGACY_DOMAIN`、`RELAYGAUGE_DNS_TARGET` | 工作台域名和 DNS 核验目标 |
| `RELAYGAUGE_MC_APP_DIR`、`RELAYGAUGE_LEGACY_APP_DIR`、`RELAYGAUGE_CONFIG_DIR` | 应用和凭据目录 |
| `RELAYGAUGE_NGINX_CONF`、`RELAYGAUGE_NGINX_SITE_DIR`、`RELAYGAUGE_CERT_DIR` | 反向代理和证书位置 |
| `RELAYGAUGE_MC_PORT`、`RELAYGAUGE_LEGACY_PORT`、`RELAYGAUGE_REMOTE_MYSQL_SOCKET` | 监听端口和数据库连接端点 |

`${RELAYGAUGE_DB_USER}@localhost` 对 `${RELAYGAUGE_DATABASE}` 使用库级 `CREATE, SELECT, INSERT, UPDATE, DELETE, REFERENCES` 权限。库名在 MySQL `GRANT` 语句中必须转义下划线，以精确授权给目标库。当前服务运行时只使用这些权限，不授予 `GRANT OPTION`、管理级权限或 `DROP`。启动和 `-check-db` 会核对所需库级权限，缺少时会在监听 HTTP 端口前给出具体缺项。

新环境或权限修复时，由管理员通过私有数据库连接执行以下授权。下面仅为示例，请替换库名和账号。数据库名中的 `\_` 用于匹配字面下划线。

```sql
GRANT CREATE, SELECT, INSERT, UPDATE, DELETE, REFERENCES
ON `example\_database`.*
TO 'example_user'@'localhost';
```

核对授权范围可运行 `SHOW GRANTS FOR 'example_user'@'localhost';`。不要将数据库权限改为公网账户授权。MySQL 配置应只将 ${RELAYGAUGE_MYSQL_PORT} 和 ${RELAYGAUGE_MYSQL_X_PORT} 绑定到 `127.0.0.1`，并在云安全组中禁止公网访问这两个端口。可用 `ss -ltnp | grep -E ":(${RELAYGAUGE_MYSQL_PORT}|${RELAYGAUGE_MYSQL_X_PORT})\b"` 核对监听地址，并从外部网络探测远端公网地址。

- `stations` 保存站点配置，`station_groups` 保存分组配置，`station_group_secrets` 保存每组 API Key 的 AES-256-GCM 密文，`station_group_models` 保存分组最近一次成功查询的模型列表。
- `codex_relay_settings` 保存客户端 Key 的鉴权摘要。新版启动时自动创建 `codex_client_secret`，使用原主密钥以 AES-256-GCM 加密保存新生成、轮换或首次从旧配置导入的客户端 Key。两表应一起备份和恢复。只在新版入口生成或轮换的 Key 才会同时写入密文。 [查看客户端 Key](codex-cli.md#保存模型路由并获取-key)
- `model_settings` 保存工作台的全局默认 GPT 模型。
- `runs` 保存请求时的配置快照、时间、状态和错误信息，`run_groups` 保存分组名和倍率快照，`runs.html` 保存成功生成的完整 HTML。`run_detection` 按作品编号保存人工判断和超时标记，与作品一同备份。新版启动时自动新建 `run_generation_metrics`，按任务编号保存流式进度、耗时、正文字数、输出 Token 和失败分类，备份时一并保留。旧版可继续读写原有表，旧版受理的任务没有流式指标。
- `$RELAYGAUGE_CONFIG_DIR/` 存放 MySQL 连接配置、初始访问密码、加密主密钥和节点 ID。systemd 以只读凭据将配置文件交给服务。节点 ID 用于区分共享数据库的节点设置，与每次启动生成的运行编号分开保存。复制该目录部署新节点前，需从副本删除 `node-id`。数据库备份需要安全保存此目录，以便恢复中转站 API Key 和 New API 管理令牌。
- 各运行入口使用同一套访问控制策略，访问密码摘要和同一来源的连续失败记录保存在共享数据库。五分钟内连续输错十次后，所有入口都会限制后续尝试。通过工作台「修改访问密码」保存后，各入口的新登录均使用新密码。会话保存在各进程内，有效期 12 小时，重启的入口需要重新登录。
- 每次启动会生成独立的运行编号，`run_owners` 记录每个新任务由哪次运行受理。正常停机时，该次运行的未完成任务显示「执行实例已停止」，其他入口继续执行自己的任务。
- 工作进程确认丢失 MySQL 工作会话或运行锁时退出，由 systemd 重新拉起。运行锁探测的短暂查询错误会有限重试；只有确认锁不属于当前连接，或连续探测失败达到上限，才判定实例失效。健康入口确认另一入口的 MySQL 运行锁已释放后，会将该次运行遗留的排队及执行中任务标记为失败，释放分组和名额。所有入口都停止时，由下次启动补记。已完成作品可继续预览，失败任务可手动重试。

### 查看服务状态与日志

在有远端 SSH 访问权限的终端运行以下命令。如需迁移，须核对旧服务是否已停用。

```bash
ssh "${RELAYGAUGE_REMOTE_USER:-root}@${RELAYGAUGE_REMOTE_HOST}" systemctl status "$RELAYGAUGE_MC_SERVICE" --no-pager
ssh "${RELAYGAUGE_REMOTE_USER:-root}@${RELAYGAUGE_REMOTE_HOST}" journalctl -u "$RELAYGAUGE_MC_SERVICE" -n 50 --no-pager
```

### 中转趋势查询索引

新库自动在 `codex_relay_requests` 上创建 `(status, finished_at)` 索引，供实时指标和分钟明细按结束时间读取。升级已有库时，管理员可用 `SHOW INDEX FROM codex_relay_requests` 核对现有索引。如果缺少以这两列为前缀的索引，可在维护时段运行以下 SQL。

```sql
CREATE INDEX codex_relay_requests_finished ON codex_relay_requests (status, finished_at);
```

<a id="双入口升级与回退"></a>

## 共库升级与回退

各部署环境可以独立部署。保留历史账单及表结构。旧节点混跑可能继续查账，全部升级后再验收；任何旧版回退说明均以[仅估算安全回滚](billing-upgrade.md)为前提。

历史数据库备份恢复验证见[共库升级与回退演练](shared-database-rehearsal.md)。

### 服务节点与请求恢复

默认只显示本机活动。需要切换时，在各节点私有配置目录放置 `service-nodes.json`（普通文件，仅所有者可读，建议权限 `0600`）。填写本机和其他节点各自持久 `node-id`、显示名称及固定到该节点的 HTTPS 根地址。示例只含合成值：

```json
[
  {"id":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","name":"节点 A","url":"https://a.example"},
  {"id":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","name":"节点 B","url":"https://b.example"}
]
```

入口必须使用不同主机名，不能只换端口或随机分流。systemd 的只读凭据目录须在私有服务覆盖配置中另用 `LoadCredential=service-nodes.json:__RELAYGAUGE_CONFIG_DIR__/service-nodes.json` 映射该文件（替换占位符）；未启用多节点时无需配置。更新后在空闲窗口重启。缺少文件时隐藏选择器，格式不合法、缺本机或标识重复则拒绝启动。保留节点 ID，不随主机名或展示名变化而重建。

共库结构变更前先备份并排空全部写入。启动时新增 `codex_relay_request_nodes`，仅在新请求受理事务内记录归属；未知归属只参与全部历史。不回填旧请求。旧进度表保留，新版不读取、不发布、不清理；混跑时旧节点仍可能轮询或显示不完整进度，不作为验收环境。节点间不转发凭据、不探测。按[仅估算回退约束](billing-upgrade.md)准备安全版本。

生成调度收到任务变更时立即唤醒，空闲重试每 2 秒一次，自动测试每 5 秒检查一次到期设置，跨实例任务回收每 5 秒一次。排名汇总空闲每 30 秒检查一次，有积压时每批最多 500 笔，批次间隔 100 毫秒。官方价格和缓存估算空闲每分钟检查一次，历史补算有积压时每批最多 200 笔，间隔 250 毫秒。上述轮询只负责发现任务，网络请求和补算仅在任务到期或队列有数据时执行。

中转请求在最终状态事务提交或回滚后释放请求锁。服务启动后立即检查共享库，之后每分钟检查一次，每批最多 500 笔。仅当状态仍为 `running`、无结束时间、间隔至少 30 秒的连续两次检查均确认无锁，且更新时复核通过，才会[标记服务中断](codex-cli.md#查看渠道统计)。不按请求时长或进度过期判断。检查失败会在后续轮次重试。

启动时兼容创建 `codex_relay_interruptions`，主表沿用 `disconnected`，两者在同一事务更新。旧版节点会把服务中断显示为客户端断开并计入取消，升级后按新口径显示。回滚时保留标记表。

### 代理配置升级检查

官方价目表启动时新增 `official_price_proxy_bindings`，按服务节点 ID 引用已有代理。共库中所有运行官方核查的服务都需升级，旧版调度器仍可能直连领取任务。升级后至少在一台在线服务上[配置核查代理](request-billing.md#官方价目表)。回退前先解除价目表绑定，避免旧版删除代理节点时触发外键限制。

节点测速会在启动时新建 `proxy_speed_results` 表，按部署入口、代理节点和测试类型保存最近结果。该表使用应用账户已有的库级建表、读写和删除权限。删除订阅或清理节点时，同一事务会清理关联测速记录。回退到旧程序时可保留该表。

VLESS 使用进程内 Xray-core v1.260206.0（MPL-2.0），无需部署额外服务或监听端口。当前仅供自用或内部部署。依赖中包括 sing v0.5.1（GPL-3.0-or-later），对外分发前需核对许可证义务。VLESS 配置沿用节点密文字段，无需新增数据库迁移。升级后刷新已有订阅即可。回退到不支持 VLESS 的版本前先解除相关绑定。

代理管理迁移保留旧版表 `station_proxy_bindings`、`station_proxy_probe_targets`、`proxy_probe_results`、`upstream_proxy_settings` 与 `station_upstream_proxy_settings`，并新增站点出站表 `station_egress_settings`。新版启动时仍会把当前节点已有的旧 HTTP 地址登记为外部代理候选。新配置只读写 `station_egress_settings`，不将旧站点绑定、开关或默认代理映射到新配置；没有出站配置行的站点按直连且探测关闭处理。此表按运行节点 ID、站点 ID 保存固定/自动模式、当前路线、配置版本、截止时间及健康快照。旧绑定表保留给旧程序回滚读取。

升级完成后，在代理管理页面核对以下项目。

- 有效的旧外部 MM/Mihomo HTTP 地址以未绑定节点显示。无法登记的旧地址需要管理员在代理管理中重新添加。
- 所有原有站点都显示为直连，旧绑定没有映射到 `station_egress_settings`；模型路由相同站点只显示一份可编辑出口，无模型路由站点仍可在折叠列表设置。
- 线路探测选中外部节点后，新 Responses、Chat Completions、指定模型检测与 `/api/models` 请求通过该节点；站点同步仍直连。自动模式另核对探测结果与同站点跨分组共享。
- 关闭探测后，当前订阅路线失效会停止新模型请求并提示不可用；开启探测时按探测结果切换或返回 503，不回退直连。
- 关闭探测后，新请求继续使用关闭前的最后实际路线；设置改变前已开始的请求继续使用开始时捕获的设置。

回退到旧版本前，解除所有新绑定并停止使用订阅节点。旧版本只能读取旧代理表和旧站点开关，不能继承 `proxy_nodes` 中的订阅节点。回退后按原版本的工作台设置核对旧代理地址和站点开关，再通过旧 MM/Mihomo HTTP 端口发起一次模型列表请求。

站点出站升级后的共库滚动兼容和旧程序读取旧绑定表的回滚演练仍需在专用隔离库执行；旧版不读取 `station_egress_settings`，因此回退会丢失新路线语义，恢复新版本前应保持旧绑定表与旧配置快照。路线事件和测速快照可随新表留存。

代理升级回退演练按 [MySQL 集成测试](mysql-test-environment.md) 使用私有临时实例，核对迁移前后的旧代理表、节点 ID、站点开关、绑定表和经受控代理访问模拟上游的请求，只记录脱敏结果。自动化测试不替代完整回退演练。涉及真实订阅或外部站点的操作须独立授权并手动执行，模型请求仍走模拟上游。

### 历史流程：回退到原 Python 版

原 Python 源码保留在项目中。Go 版首次启动会在事务内把旧版明文 API Key 加密，历史作品保持原格式。Python 版需要原明文配置。此历史流程不适用于 Go 版服务的版本回滚。

## 分组排名可选迁移

服务使用 MySQL 驱动在 utf8mb4 下插值绑定参数，减少网络往返，管理命令的主连接保留预处理。排名默认使用最多四条连接的独立压缩池，启动时核对数据库身份。后台汇总空闲时每 30 秒检查一次，有积压时按每批 500 笔、批次间隔 100 毫秒逐步处理。缺少辅助表时仍可查询明细。设置 `RELAYGAUGE_RANKING_LEGACY=1` 并重启应用可停用服务主连接参数插值、排名压缩池、汇总读取和汇总后台任务。应用不会自行安装或删除迁移对象。单独回退插值、池参数、压缩、汇总读取或后台的开关和失效处理见[服务连接策略](db-connections.md)。[隔离对照](db-traffic-pools.md)未证明净收益前保留原默认值。

1. 共享库迁移前核对授权、实例 UUID、库名、数据库身份、空间、已有对象和可恢复备份。先在独立临时 MySQL 演练安装及回滚，分别运行 `RELAYGAUGE_RANKING_WRITES=1 scripts/test.sh billing` 和 `RELAYGAUGE_TEST_INTERPOLATE=1 RELAYGAUGE_RANKING_WRITES=1 scripts/test.sh billing`，每种写入 P95 增幅均须 ≤10%。详见[性能报告](group-ranking-performance.md)。
2. **安装和移除列都要安排所有写入节点空闲的窗口**，排空请求、后台写入和长事务。即时 DDL 仍会获取元数据锁、隐式提交，跨表事务可遇 MySQL 1412。新版请求记录在语句失败回滚后最多重试三次，旧节点无此保护。设置会话 lock_wait_timeout 和 innodb_lock_wait_timeout 为 3 秒。由持久迁移管理员在已初始化的目标库执行 [ranking-install.sql](../deploy/ranking-install.sql)，保持应用账号权限。先确认支持不可见列和 INSTANT 增删列、修改默认值，实测为 MySQL 8.4。失败时停止，逐项核对已建对象后处理，勿直接重跑。
3. 既有 v1 排名安装按空闲窗口执行 [ranking-upgrade-v2.sql](../deploy/ranking-upgrade-v2.sql)，它停用服务并递增价格 epoch，触发 v2 全量重建；v1 窗口行格式不能提供 80% 缓存基准。首次安装 `ranking-install.sql` 已直接写入版本 2。核对四张辅助表、六列 ranking_changed 及 12 个触发器（六个删除和六个价格变更）。列无二级索引。旧行初值 NULL，新写入自动标记。触发器定义者失效或辅助表不可写可能导致业务事务失败。脚本最后打开 enabled，serving 初始关闭。此时启动本地新版，每批最多回填 500 笔或处理 500 个事件。后台断点续跑，完成时核对事实数和小时统计。既有安装在全节点切换后，另选停写窗口备份、核对触发器归属，再执行 `DROP TRIGGER IF EXISTS ranking_codex_relay_billing_delete;`。保留旧账单列，不再读取其标记。已有 v2 汇总内的旧账单字段会被忽略，无需为此重建。

   ```sql
   SELECT version,enabled,ready,serving,last_id,price_epoch,built_epoch FROM group_ranking_meta;
   SELECT COUNT(*) FROM group_ranking_dirty;
   SELECT TRIGGER_NAME FROM information_schema.TRIGGERS
     WHERE TRIGGER_SCHEMA=DATABASE() AND LEFT(TRIGGER_NAME,8)='ranking_';
   SELECT TABLE_NAME, COLUMN_DEFAULT, EXTRA FROM information_schema.COLUMNS
     WHERE TABLE_SCHEMA=DATABASE() AND COLUMN_NAME='ranking_changed';
   ```

4. ready 后用 `go run ./cmd/relaygauge -config-dir "$HOME/.config/relaygauge" -check-rankings` 在同一只读快照对照 7 天、30 天、全部历史和热门模型过关路由。四项 equal 均为 true 才执行下列切换，核对影响一行，再复测首次打开、刷新、路由、自然写入及错误日志。

   ```sql
   UPDATE group_ranking_meta SET serving=1
     WHERE id=1 AND enabled=1 AND ready=1 AND price_epoch=built_epoch AND version=2;
   ```

5. 异常时先将 id=1 的 serving 和 enabled 设为 0，切回明细并暂停后台。变更采集仍生效。请求 ID 必须稳定。手改主键、TRUNCATE、级联删除或触发器缺失可能漏记，修复后执行 `UPDATE group_ranking_meta SET serving=0,price_epoch=price_epoch+1,enabled=1 WHERE id=1`。确保有启动时读到 enabled=1 的新节点，重建完成后重复对照。新版工作器[分批清空旧汇总](ranking-marker-compatibility.md#价格变化后的分批重置)，再重新生成事实和小时数据。清空时价格代次仍不匹配，回填完成前按明细读取。
6. 完整撤销时先停用汇总并让新版节点以明细模式重启，确认无后台任务、无写入，核对对象归属。若临时库做过[独立 marker 索引实验](ranking-marker-compatibility.md#可选索引安装和独立回退)，先单独撤销索引。之后执行 [ranking-rollback.sql](../deploy/ranking-rollback.sql)。脚本按完整安装编写，先禁用汇总，再删除触发器、六个不可见列和辅助表。部分安装只撤销已建对象。复核原始请求、明细排名和业务写入。仅回退应用会留下标记和变更队列。
