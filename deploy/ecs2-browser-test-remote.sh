#!/usr/bin/env bash
set -Eeuo pipefail

mode=${1:-}
[[ $# == 1 && ( $mode == --setup || $mode == --deploy || $mode == --check ) ]] || {
  echo "用法：$0 --setup | --deploy | --check" >&2
  exit 2
}
source ./deploy.env
remote_work_root=${MODELCHECK_REMOTE_WORK_ROOT:?}
[[ $PWD == "$remote_work_root"/modelcheck-browser-test.* && $EUID == 0 ]] || {
  echo "远程临时目录或权限不符合预期。" >&2
  exit 1
}

config=${MODELCHECK_BROWSER_TEST_REMOTE_CONFIG_DIR:?}
app_dir=${MODELCHECK_BROWSER_TEST_REMOTE_APP_DIR:?}
unit=${MODELCHECK_BROWSER_TEST_SERVICE:?}
unit_file=/etc/systemd/system/$unit
database=${MODELCHECK_BROWSER_TEST_DATABASE:?}
db_user=${MODELCHECK_BROWSER_TEST_DB_USER:?}
port=${MODELCHECK_BROWSER_TEST_PORT:?}
binary=$app_dir/modelcheck
staged_binary=$PWD/modelcheck
staged_unit=$PWD/modelcheck-browser-test.service

fail() { echo "$*" >&2; exit 1; }
hash_file() { sha256sum -- "$1" | awk '{print $1}'; }
ready() {
  local pid
  systemctl is-active --quiet "$unit" || return 1
  pid=$(systemctl show "$unit" --property=MainPID --value) || return 1
  [[ $pid =~ ^[1-9][0-9]*$ && /proc/$pid/exe -ef "$binary" ]] || return 1
  ss -H -lntp "sport = :$port" | grep -F "127.0.0.1:$port " | grep -Fq "pid=$pid," || return 1
  [[ $(curl -q --noproxy '*' --max-time 3 -s -o /dev/null -w '%{http_code}' "http://127.0.0.1:$port/login") == 200 ]]
}
wait_ready() {
  local attempt
  for ((attempt=0; attempt<30; attempt++)); do
    ready && return 0
    sleep 1
  done
  ready
}
check_host() {
  [[ $(uname -m) == x86_64 && $EUID == 0 ]] || fail "远程主机不是预期的 ECS2 root 环境。"
  for tool in systemctl mysql ss curl sha256sum awk grep sleep install cmp openssl python3; do
    command -v "$tool" >/dev/null || fail "ECS2 缺少命令 $tool。"
  done
  systemctl is-active --quiet mysql.service || fail "mysql.service 未运行。"
}

check_host
exec 9>"${MODELCHECK_BROWSER_TEST_LOCK:-/run/lock/modelcheck-browser-test.lock}"
flock -n 9 || fail "另一个测试部署正在运行。"
candidate=$(hash_file "$staged_binary")
echo "候选 SHA256 $candidate"
mysql_admin=(mysql --protocol=SOCKET --socket="${MODELCHECK_REMOTE_MYSQL_SOCKET:?}")
settings=$config/mysql.json
if [[ $mode == --setup ]]; then settings=$PWD/mysql.json; fi
python3 - "$settings" "$database" "$db_user" "$MODELCHECK_REMOTE_MYSQL_SOCKET" <<'CHECK'
import json, sys
config = json.load(open(sys.argv[1]))
target = config["expected_target"]
database, user, socket = sys.argv[2:5]
if not (config["database"] == target["database"] == database
        and config["user"] == user and target["account"] == user + "@localhost" and target["database_id"] and target["server_uuid"]
        and config["unix_socket"] == socket):
    sys.exit("拒绝连接非测试目标")
CHECK

running_digest() {
  local pid
  pid=$(systemctl show "$unit" --property=MainPID --value) || return 1
  hash_file "/proc/$pid/exe"
}

case $mode in
  --setup)
    [[ -x $staged_binary && -f $staged_unit && -f $PWD/mysql.json && -f $PWD/master-key &&
      -f $PWD/node-id && -f $PWD/access-password && -f $PWD/setup.sql ]] || fail "缺少测试环境初始化文件。"
    for path in "$config" "$app_dir" "$unit_file"; do
      [[ ! -e $path && ! -L $path ]] || fail "测试环境路径已存在，拒绝覆盖：$path"
    done
    [[ -z $(ss -H -lnt "sport = :$port") ]] || fail "端口 $port 已被占用。"
    [[ $("${mysql_admin[@]}" -NBe "SELECT COUNT(*) FROM information_schema.schemata WHERE schema_name = '$database'") == 0 ]] ||
      fail "测试数据库已存在，拒绝覆盖。"
    [[ $("${mysql_admin[@]}" -NBe "SELECT COUNT(*) FROM mysql.user WHERE User = '$db_user' AND Host = 'localhost'") == 0 ]] ||
      fail "测试数据库账号已存在，拒绝覆盖。"
    expected_uuid=$(python3 -c 'import json,sys; print(json.load(open(sys.argv[1]))["expected_target"]["server_uuid"])' "$PWD/mysql.json")
    actual_uuid=$("${mysql_admin[@]}" -NBe 'SELECT @@server_uuid') || fail "无法读取 MySQL 实例身份。"
    [[ $expected_uuid == "$actual_uuid" ]] || fail "测试配置中的 MySQL 实例身份不匹配。"
    "${mysql_admin[@]}" <"$PWD/setup.sql" >/dev/null 2>/dev/null || fail "无法创建专用测试库和账号。"
    install -d -m 700 "$config"
    for name in mysql.json master-key node-id access-password; do
      install -m 600 "$PWD/$name" "$config/$name"
    done
    install -d -m 755 "$app_dir"
    install -m 755 "$staged_binary" "$app_dir/modelcheck.tmp"
    mv -T "$app_dir/modelcheck.tmp" "$binary"
    install -m 644 "$staged_unit" "$unit_file"
    if ! "$binary" -config-dir "$config" -init-db-identity; then
      fail "测试库身份初始化失败。保留隔离测试库供排查，未启动服务。"
    fi
    systemctl daemon-reload
    systemctl enable --now "$unit" >/dev/null || fail "无法启用测试服务。"
    wait_ready || fail "测试服务健康检查失败。"
    echo "浏览器验收环境已建立。监听 127.0.0.1:$port，数据库 $database。"
    ;;
  --deploy)
    [[ -x $staged_binary && -f $staged_unit ]] || fail "缺少候选程序或服务单元。"
    [[ -d $config && ! -L $config && -f $config/mysql.json && -f $config/master-key &&
      -f $config/node-id && -f $config/access-password && -d $app_dir && -x $binary ]] || fail "测试环境尚未初始化。"
    [[ -f $unit_file && ! -L $unit_file ]] || fail "测试服务单元缺失。"
    cmp -s "$staged_unit" "$unit_file" || fail "已安装的测试服务单元与仓库模板不同。"
    "$staged_binary" -config-dir "$config" -check-db >/dev/null || fail "候选程序的测试库核对失败。"
    [[ -z $(ss -H -lnt "sport = :$port") || $(systemctl is-active "$unit" 2>/dev/null || true) == active ]] ||
      fail "端口 $port 被其他服务占用。"
    ready || fail "更新前测试服务健康检查失败。"
    current_digest=$(running_digest)
    echo "运行 SHA256 $current_digest"
    if [[ $current_digest == "$candidate" ]]; then echo "已运行当前版本。"; exit 0; fi
    available=$(df -B1 --output=avail "$app_dir" | tail -1)
    (( available > $(stat -c%s "$binary") + $(stat -c%s "$staged_binary") + 104857600 )) || fail "测试目录磁盘余量不足。"
    mkdir -p -m 700 "$app_dir/previous-good"
    previous="$app_dir/previous-good/$current_digest"
    if [[ ! -e $previous ]]; then install -m 700 "$binary" "$previous"; fi
    [[ $(hash_file "$previous") == "$current_digest" ]] || fail "回滚程序校验失败。"
    touch "$previous"
    install -m 755 "$staged_binary" "$app_dir/modelcheck.tmp"
    systemctl stop "$unit" || fail "无法停止测试服务。"
    if mv -T "$app_dir/modelcheck.tmp" "$binary" && systemctl start "$unit" && wait_ready &&
       [[ $(running_digest) == "$candidate" ]]; then
      echo "更新后 SHA256 $candidate"
      while read -r digest; do
        file="$app_dir/previous-good/$digest"
        if [[ $digest =~ ^[0-9a-f]{64}$ && -f $file && ! -L $file && $(hash_file "$file") == "$digest" ]]; then
          rm -- "$file"
        fi
      done < <(find "$app_dir/previous-good" -maxdepth 1 -type f -printf '%T@ %f\n' |
        awk 'length($2)==64 && $2~/^[0-9a-f]+$/ {print}' | sort -rn | tail -n +4 | awk '{print $2}')
      echo "测试服务已更新并通过健康检查。"
      exit 0
    fi
    systemctl stop "$unit" >/dev/null 2>&1 || true
    install -m 755 "$previous" "$app_dir/modelcheck.rollback"
    mv -T "$app_dir/modelcheck.rollback" "$binary"
    systemctl start "$unit" && wait_ready && [[ $(running_digest) == "$current_digest" ]] ||
      fail "更新失败且回滚核验失败，请检查测试服务。"
    fail "测试服务更新失败，已恢复上一个程序版本。"
    ;;
  --check)
    [[ -d $config && ! -L $config && -f $config/mysql.json && -f $config/master-key &&
      -f $config/node-id && -d $app_dir && -x $binary && -f $unit_file ]] || fail "测试环境未完整安装。"
    cmp -s "$staged_unit" "$unit_file" || fail "测试服务单元与仓库模板不同。"
    "$binary" -config-dir "$config" -check-db >/dev/null || fail "测试库身份核对失败。"
    ready || fail "测试服务健康检查失败。"
    running=$(running_digest)
    echo "运行 SHA256 $running"
    [[ $running == "$candidate" ]] || { echo "测试服务与候选版本不同。" >&2; exit 3; }
    echo "浏览器验收环境检查通过。"
    ;;
esac
