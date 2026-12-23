#!/usr/bin/env bash
set -Eeuo pipefail

cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.."
source deploy/load-config.sh
require_deploy_vars MODELCHECK_DATABASE MODELCHECK_REMOTE_HOST MODELCHECK_REMOTE_WORK_ROOT MODELCHECK_REMOTE_MYSQL_SOCKET MODELCHECK_BROWSER_TEST_LOCAL_CONFIG_DIR MODELCHECK_BROWSER_TEST_LOCAL_PORT MODELCHECK_BROWSER_TEST_PORT MODELCHECK_BROWSER_TEST_DATABASE MODELCHECK_BROWSER_TEST_DB_USER
export MODELCHECK_BROWSER_TEST_LOCAL_CONFIG_DIR=${MODELCHECK_BROWSER_TEST_LOCAL_CONFIG_DIR/#\~/$HOME}
unset PELICAN_TEST_MYSQL_SOCKET MODELCHECK_ACCEPTANCE_SOCKET PYTHONOPTIMIZE

usage() {
  cat >&2 <<'USAGE'
用法：scripts/ecs2-route-fixture.sh create [fixture.json]
      scripts/ecs2-route-fixture.sh cleanup [fixture.json]
      scripts/ecs2-route-fixture.sh test [fixture.json]

create 会在 ECS2 测试库创建可供页面验收的站点、两个分组、固定代理和过关作品，
并把精确清理所需的 ID 写入 fixture.json。cleanup 会恢复原始 Codex 路由并删除本次对象。
test 会自动创建夹具、用隔离 Chromium 完成页面验收、验证关闭探测保留当前路线、清理夹具并核对数据库基线。
USAGE
  exit 2
}

[[ $# == 1 || $# == 2 ]] || usage
action=$1
[[ $action == create || $action == cleanup || $action == test ]] || usage
fixture=${2:-/tmp/modelcheck-ecs2-route-fixture.json}
fixture=$(python3 - "$fixture" <<'PY'
from pathlib import Path
import sys
print(Path(sys.argv[1]).expanduser().resolve())
PY
)

config_root=${MODELCHECK_BROWSER_TEST_LOCAL_CONFIG_DIR/#\~/$HOME}
[[ -d $config_root ]] || {
  echo "缺少浏览器验收凭据目录 $config_root。" >&2
  exit 1
}
./deploy/deploy-ecs2-browser-test.sh --check

work=$(mktemp -d)
tunnel=''
cleanup_processes() {
  status=$?
  if [[ -n ${tunnel:-} ]]; then
    kill "$tunnel" 2>/dev/null || true
    wait "$tunnel" 2>/dev/null || true
  fi
  rm -rf -- "$work"
  exit "$status"
}
trap cleanup_processes EXIT
trap 'exit 129' HUP
trap 'exit 130' INT
trap 'exit 143' TERM

http=()
if [[ $action == test ]]; then
  listener=$(ss -H -lntp "sport = :$MODELCHECK_BROWSER_TEST_LOCAL_PORT")
  if [[ -z $listener ]]; then
    http=(-L 127.0.0.1:$MODELCHECK_BROWSER_TEST_LOCAL_PORT:127.0.0.1:$MODELCHECK_BROWSER_TEST_PORT)
  else
    [[ $listener =~ pid=([0-9]+), ]] || { echo "测试入口监听进程无法核对。" >&2; exit 1; }
    mapfile -d '' -t args <"/proc/${BASH_REMATCH[1]}/cmdline"
    [[ ${args[0]##*/} == ssh && ${args[-1]} == "${MODELCHECK_REMOTE_USER:-root}@$MODELCHECK_REMOTE_HOST" && " ${args[*]} " == *" -L 127.0.0.1:$MODELCHECK_BROWSER_TEST_LOCAL_PORT:127.0.0.1:$MODELCHECK_BROWSER_TEST_PORT "* ]] || {
      echo "本地端口未指向配置的测试服务。" >&2
      exit 1
    }
  fi
fi
ssh -NT -o BatchMode=yes -o ExitOnForwardFailure=yes -o StreamLocalBindMask=0177 \
  "${http[@]}" -L "$work/mysql.sock:$MODELCHECK_REMOTE_MYSQL_SOCKET" "${MODELCHECK_REMOTE_USER:-root}@$MODELCHECK_REMOTE_HOST" &
tunnel=$!
for ((i=0; i<100; i++)); do
  kill -0 "$tunnel" 2>/dev/null || { echo "ECS2 隧道启动失败。" >&2; exit 1; }
  [[ -S $work/mysql.sock ]] && break
  sleep 0.1
done
[[ -S $work/mysql.sock ]] || { echo "ECS2 MySQL Unix socket 未建立。" >&2; exit 1; }

run_go() {
  local mode=$1
  MODELCHECK_ECS2_SOCKET="$work/mysql.sock" \
  MODELCHECK_ECS2_FIXTURE="$fixture" \
  MODELCHECK_ECS2_FIXTURE_ACTION="$mode" \
  go test ./internal/modelcheck -run '^TestECS2RouteFixture$' -count=1 -v
}

baseline() {
  local output counts
  output=$(MODELCHECK_ACCEPTANCE_SOCKET="$work/mysql.sock" go test -count=1 -v -run '^TestECS2Acceptance$' ./internal/modelcheck 2>&1)
  printf '%s\n' "$output" >&2
  counts=$(printf '%s\n' "$output" | grep -oE 'baseline stations=[0-9]+ groups=[0-9]+ connections=[0-9]+' | tail -n 1)
  [[ -n $counts ]] || { echo "无法读取 ECS2 测试库基线。" >&2; return 1; }
  printf '%s' "$counts"
}

if [[ $action != test ]]; then
  run_go "$action"
  if [[ $action == create ]]; then
    echo "夹具文件：$fixture"
    echo "完成页面验收后运行：$0 cleanup $fixture"
  else
    echo "已清理夹具：$fixture"
  fi
  exit 0
fi

before=$(baseline)
status=0
run_go create || status=$?
if (( status == 0 )); then
  MODELCHECK_ECS2_BASE=http://127.0.0.1:$MODELCHECK_BROWSER_TEST_LOCAL_PORT/ python3 scripts/accept-ecs2-route.py "$fixture" || status=$?
fi
if [[ -f $fixture ]]; then
  cleanup_status=0
  run_go cleanup || cleanup_status=$?
  (( status == 0 )) && status=$cleanup_status
elif (( status == 0 )); then
  echo "创建夹具失败且没有生成清理文件。" >&2
  status=1
fi
after=$(baseline) || status=1
if [[ $before != "$after" ]]; then
  echo "ECS2 测试库基线已变化：$before -> $after" >&2
  status=1
fi
if (( status == 0 )); then
  echo "ECS2 路线验收通过，夹具已清理且数据库基线未变化。"
fi
exit "$status"
