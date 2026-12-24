#!/usr/bin/env bash
set -Eeuo pipefail

usage() {
  echo "用法：$0 --check | --deploy | --rollback" >&2
  exit 2
}

mode=${1:-}
shift || true
[[ $# == 0 ]] || usage
[[ $mode == --check || $mode == --deploy || $mode == --rollback ]] || usage

cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.."
source deploy/load-config.sh
require_deploy_vars RELAYGAUGE_LOCAL_TUNNEL_SERVICE RELAYGAUGE_LOCAL_PORT
source deploy/timing.sh
timing_start 本机 核验环境
trap 'timing_finish "$?"' EXIT

service=relaygauge.service
tunnel=$RELAYGAUGE_LOCAL_TUNNEL_SERVICE
url=http://127.0.0.1:$RELAYGAUGE_LOCAL_PORT/login

fail() { echo "$*" >&2; exit 1; }
for tool in systemctl curl flock sha256sum awk ss pgrep install date mkdir mktemp mv rm cp go sleep chmod; do
  command -v "$tool" >/dev/null || fail "缺少命令 $tool。"
done

exec_start=$(systemctl --user show "$service" --property=ExecStart --value) || fail "无法读取 $service 配置。"
[[ $exec_start =~ (^|[[:space:]])-secure-cookie([;[:space:]]|$) ]] ||
  fail "$service 缺少 -secure-cookie；经 HTTPS 反向代理访问时请修复服务单元，执行 daemon-reload 并重启服务。"
target=${exec_start#*path=}
target=${target%%[[:space:]]*}
[[ $target == */relaygauge && -f $target && -x $target && ! -L $target ]] ||
  fail "无法从 $service 配置定位可更新的 relaygauge 程序。"
target_dir=${target%/*}
config_dir=$(awk '
  {
    for (i = 1; i < NF; i++) {
      if ($i == "-config-dir") {
        print $(i + 1)
        exit
      }
    }
  }
' <<<"$exec_start")
config_dir=${config_dir%;}
[[ $config_dir == /* ]] || fail "无法从 $service 配置定位绝对路径的数据库配置目录。"
releases="$target_dir/.relaygauge-releases"
previous_file="$releases/previous-good"
[[ -d $config_dir && ! -L $config_dir ]] || fail "本机配置目录不存在或是符号链接。"

ready_check() {
  local pid
  systemctl --user is-active --quiet "$service" || return 1
  pid=$(systemctl --user show "$service" --property=MainPID --value) || return 1
  [[ $pid =~ ^[1-9][0-9]*$ && /proc/$pid/exe -ef "$target" ]] || return 1
  [[ $(curl -q --noproxy '*' --max-time 3 -s -o /dev/null -w '%{http_code}' "$url") == 200 ]]
}

wait_ready() {
  local attempt
  for ((attempt=0; attempt<30; attempt++)); do
    ready_check && return 0
    sleep 1
  done
  ready_check
}

hash_file() { sha256sum -- "$1" | awk '{print $1}'; }
release_path() { printf '%s/%s/relaygauge' "$releases" "$1"; }

save_release() {
  local source=$1 digest=$2 destination directory
  directory="$releases/$digest"
  destination="$directory/relaygauge"
  mkdir -p -m 700 -- "$directory"
  if [[ -e $destination ]]; then
    [[ -f $destination && ! -L $destination && $(hash_file "$destination") == "$digest" ]] ||
      fail "版本留存文件校验失败：$destination"
    return
  fi
  install -m 755 -- "$source" "$destination.tmp.$$"
  mv -T -- "$destination.tmp.$$" "$destination"
}

load_previous() {
  [[ -f $previous_file && ! -L $previous_file ]] || fail "没有可回滚的健康版本。"
  previous=$(<"$previous_file")
  [[ $previous =~ ^[0-9a-f]{64}$ ]] || fail "回滚版本记录格式无效。"
  rollback_binary=$(release_path "$previous")
  [[ -f $rollback_binary && ! -L $rollback_binary && $(hash_file "$rollback_binary") == "$previous" ]] ||
    fail "回滚版本文件缺失或校验失败。"
}

write_previous() {
  local digest=$1 temporary="$releases/previous-good.tmp.$$"
  if [[ -n $digest ]]; then
    printf '%s\n' "$digest" >"$temporary"
    chmod 600 "$temporary"
    mv -T -- "$temporary" "$previous_file"
  else
    rm -f -- "$previous_file"
  fi
}

install_binary() {
  local source=$1 temporary="$target_dir/.relaygauge-install.$$"
  install -m 755 -- "$source" "$temporary" || return 1
  mv -T -- "$temporary" "$target"
}

systemctl --user is-active --quiet "$tunnel" || fail "$tunnel 未运行。请保持数据库隧道在线。"
[[ -f $config_dir/mysql.json && -f $config_dir/master-key ]] || fail "缺少数据库配置或主密钥文件。"

if [[ $mode == --rollback ]]; then
  timing_phase 校验回滚版本
  exec 9>"$target_dir/.relaygauge-deploy.lock"
  flock -n 9 || fail "已有本机部署操作正在运行。"
  load_previous
  current_digest=$(hash_file "$target")
  current_was_healthy=false
  timing_phase 检查当前服务
  ready_check && current_was_healthy=true
  timing_phase 保存当前版本
  save_release "$target" "$current_digest"
  timing_phase 停止服务
  systemctl --user stop "$service" || fail "无法停止本机候选服务。"
  if [[ -n $(ss -H -lnt "sport = :$RELAYGAUGE_LOCAL_PORT") ]]; then
    systemctl --user start "$service" >/dev/null 2>&1 || true
    fail "$RELAYGAUGE_LOCAL_PORT 端口仍有监听进程，已恢复原服务，拒绝回滚。"
  fi
  timing_phase 安装回滚版本
  install_binary "$rollback_binary"
  timing_phase 启动回滚版本
  if ! systemctl --user start "$service" || ! { timing_phase 等待服务就绪; wait_ready; }; then
    systemctl --user stop "$service" >/dev/null 2>&1 || true
    fail "回滚版本未通过健康检查，服务已停止。目标程序已恢复为回滚版本。"
  fi
  timing_phase 更新版本记录
  if [[ $current_was_healthy == true ]]; then
    write_previous "$current_digest"
  else
    write_previous ""
  fi
  echo "本机已回滚到健康版本 $previous。"
  exit 0
fi

work=$(mktemp -d "$target_dir/.relaygauge-deploy.XXXXXXXX")
cleanup_work() { rm -rf -- "$work"; }
trap 'timing_finish "$?"; cleanup_work' EXIT
timing_phase 构建程序
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -buildvcs=false -o "$work/relaygauge" ./cmd/relaygauge
timing_phase 核验数据库
"$work/relaygauge" -config-dir "$config_dir" -check-db

if [[ $mode == --check ]]; then
  timing_phase 检查当前服务
  ready_check || fail "本机服务或登录页健康检查失败。"
  echo "本机预检通过。未停止服务或修改程序。"
  exit 0
fi

timing_phase 检查当前服务
exec 9>"$target_dir/.relaygauge-deploy.lock"
flock -n 9 || fail "已有本机部署操作正在运行。"
previous=
current_was_healthy=false
if ready_check; then
  current_was_healthy=true
else
  state=$(systemctl --user show "$service" --property=ActiveState --value) || fail "无法读取本机服务状态。"
  [[ $state == inactive || $state == failed ]] ||
    fail "本机服务状态为 $state，未通过健康检查，拒绝替换。"
  if [[ -e $previous_file || -L $previous_file ]]; then
    load_previous
    echo "本机服务已停止，沿用健康回滚版本 $previous。" >&2
  else
    echo "本机服务已停止且无健康回滚记录，部署失败时将恢复原文件并保持停止。" >&2
  fi
fi
timing_phase 保存当前版本
old_digest=$(hash_file "$target")
save_release "$target" "$old_digest"

if [[ $current_was_healthy == true ]]; then
  previous=$old_digest
fi
rollback_on_exit=$current_was_healthy
rollback_deploy() {
  local status=$?
  trap - EXIT HUP INT TERM
  if [[ $rollback_on_exit == true ]]; then
    timing_phase 自动回滚 "$status"
    local recovery_status=1
    systemctl --user stop "$service" >/dev/null 2>&1 || true
    if ! install_binary "$(release_path "${previous:-$old_digest}")"; then
      echo "候选部署失败，恢复程序文件失败，请检查 $target。" >&2
    elif [[ -z $previous ]]; then
      echo "候选部署失败，已恢复原程序文件，服务保持停止。" >&2
      recovery_status=0
    elif systemctl --user start "$service" >/dev/null 2>&1 && wait_ready; then
      recovery_status=0
      echo "候选部署失败，已自动恢复并启动健康版本 $previous。" >&2
    else
      systemctl --user stop "$service" >/dev/null 2>&1 || true
      echo "候选部署失败，健康版本文件已恢复，但服务未通过健康检查并保持停止。" >&2
    fi
    timing_finish "$recovery_status"
  else
    timing_finish "$status"
  fi
  cleanup_work
  exit "$status"
}
trap rollback_deploy EXIT
trap 'exit 130' INT
trap 'exit 143' TERM HUP

timing_phase 停止服务
systemctl --user stop "$service" || fail "无法停止本机服务。"
[[ -z $(ss -H -lnt "sport = :$RELAYGAUGE_LOCAL_PORT") ]] || fail "$RELAYGAUGE_LOCAL_PORT 端口仍有监听进程。"
if pgrep -x relaygauge >/dev/null; then fail "本机仍有 relaygauge 进程。"; fi
rollback_on_exit=true
timing_phase 安装新版本
install_binary "$work/relaygauge"
timing_phase 启动服务
systemctl --user start "$service" || fail "候选程序启动失败。"
timing_phase 等待服务就绪
wait_ready || fail "候选服务或登录页健康检查失败。"
timing_phase 更新版本记录
if [[ $current_was_healthy == true ]]; then
  write_previous "$old_digest"
fi
rollback_on_exit=false
echo "本机部署成功。上一个健康版本为 ${previous:-无}。"
