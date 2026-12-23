#!/usr/bin/env bash
set -Eeuo pipefail
cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.."
source deploy/load-config.sh
require_deploy_vars MODELCHECK_BROWSER_TEST_LOCAL_CONFIG_DIR MODELCHECK_DATABASE MODELCHECK_REMOTE_HOST MODELCHECK_REMOTE_WORK_ROOT MODELCHECK_REMOTE_MYSQL_SOCKET MODELCHECK_BROWSER_TEST_LOCAL_PORT MODELCHECK_BROWSER_TEST_PORT MODELCHECK_BROWSER_TEST_DATABASE MODELCHECK_BROWSER_TEST_DB_USER
export MODELCHECK_BROWSER_TEST_LOCAL_CONFIG_DIR=${MODELCHECK_BROWSER_TEST_LOCAL_CONFIG_DIR/#\~/$HOME}
unset PELICAN_TEST_MYSQL_SOCKET MODELCHECK_ACCEPTANCE_SOCKET PYTHONOPTIMIZE
[[ $# == 0 || ( $# == 1 && $1 == --deploy ) ]] || { echo "用法：$0 [--deploy]" >&2; exit 2; }
python3 -c 'import playwright.sync_api'
if [[ $# == 1 ]]; then ./deploy/deploy-ecs2-browser-test.sh --deploy; fi
./deploy/deploy-ecs2-browser-test.sh --check
work=$(mktemp -d)
cleanup() {
  if [[ -n ${tunnel:-} ]]; then
    kill "$tunnel" 2>/dev/null || true
    wait "$tunnel" || true
  fi
  rm -rf -- "$work"
}
trap cleanup EXIT
forward=127.0.0.1:$MODELCHECK_BROWSER_TEST_LOCAL_PORT:127.0.0.1:$MODELCHECK_BROWSER_TEST_PORT
http=()
listener=$(ss -H -lntp "sport = :$MODELCHECK_BROWSER_TEST_LOCAL_PORT")
if [[ -z $listener ]]; then
  http=(-L "$forward")
else
  [[ $listener =~ pid=([0-9]+), ]] || exit 1
  mapfile -d '' -t args <"/proc/${BASH_REMATCH[1]}/cmdline"
  [[ ${args[0]##*/} == ssh && ${args[-1]} == "${MODELCHECK_REMOTE_USER:-root}@$MODELCHECK_REMOTE_HOST" && " ${args[*]} " == *" -L $forward "* ]] ||
    { echo "本地端口未指向配置的测试服务。" >&2; exit 1; }
fi
ssh -NT -o BatchMode=yes -o ExitOnForwardFailure=yes -o StreamLocalBindMask=0177 \
  "${http[@]}" -L "$work/mysql.sock:$MODELCHECK_REMOTE_MYSQL_SOCKET" "${MODELCHECK_REMOTE_USER:-root}@$MODELCHECK_REMOTE_HOST" &
tunnel=$!
for ((i=0; i<100; i++)); do
  kill -0 "$tunnel"
  [[ -S $work/mysql.sock ]] && break
  sleep 0.1
done
[[ -S $work/mysql.sock ]]
baseline() {
  MODELCHECK_ACCEPTANCE_SOCKET="$work/mysql.sock" go test -count=1 -v -run '^TestECS2Acceptance$' ./internal/modelcheck |
    tee /dev/stderr | grep -oE 'stations=[0-9]+ groups=[0-9]+ connections=[0-9]+'
}
before=$(baseline)
status=0
python3 scripts/accept-browser.py "${before%% *}" || status=$?
after=$(baseline)
[[ $before == "$after" ]] || { echo "测试库基线已变化，请核对。" >&2; exit 1; }
exit "$status"
