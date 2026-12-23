#!/usr/bin/env bash
set -euo pipefail

usage() { echo "用法：$0 --check | --deploy | --rollback" >&2; exit 2; }
mode=${1:-}; shift || true
[[ $# == 0 ]] || usage
[[ $mode == --check || $mode == --deploy || $mode == --rollback ]] || usage

cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.."
source deploy/load-config.sh
source deploy/timing.sh
require_deploy_vars MODELCHECK_REMOTE_HOST MODELCHECK_REMOTE_WORK_ROOT MODELCHECK_DNS_TARGET MODELCHECK_MC_DOMAIN MODELCHECK_LEGACY_DOMAIN MODELCHECK_MC_APP_DIR MODELCHECK_LEGACY_APP_DIR MODELCHECK_CONFIG_DIR MODELCHECK_NGINX_CONF MODELCHECK_NGINX_SITE_DIR MODELCHECK_CERT_DIR MODELCHECK_ACME_WEB_ROOT MODELCHECK_MC_PORT MODELCHECK_LEGACY_PORT MODELCHECK_REMOTE_MYSQL_SOCKET MODELCHECK_MC_SERVICE MODELCHECK_LEGACY_SERVICE MODELCHECK_PROXY_SERVICE
prepare_remote_work_root
timing_start ECS2本地 核验环境
trap 'timing_finish "$?"' EXIT
for tool in date go ssh tar sha256sum mktemp rm awk; do command -v "$tool" >/dev/null || { echo "缺少命令 $tool。" >&2; exit 1; }; done
timing_phase 检查SSH连接
remote=(ssh -o BatchMode=yes -o ConnectTimeout=10 "${MODELCHECK_REMOTE_USER:-root}@${MODELCHECK_REMOTE_HOST}")
"${remote[@]}" 'test "$(id -u)" -eq 0'

work=$(mktemp -d)
trap 'timing_finish "$?"; rm -rf -- "$work"' EXIT
if [[ $mode != --rollback ]]; then
  timing_phase 构建程序
  CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -buildvcs=false -o "$work/modelcheck" ./cmd/modelcheck
fi
timing_phase 准备上传文件
cp deploy/timing.sh deploy/ecs2-upgrade.sh "$work/"
render_deploy_template deploy/modelcheck-mc.service "$work/modelcheck-mc.service"
render_deploy_template deploy/modelcheck-mc.nginx.conf "$work/modelcheck-mc.nginx.conf"
render_deploy_template deploy/modelcheck.nginx.conf "$work/modelcheck.nginx.conf"
write_remote_config() {
  local name
  : >"$work/deploy.env"
  for name in MODELCHECK_REMOTE_WORK_ROOT MODELCHECK_DNS_TARGET MODELCHECK_MC_DOMAIN MODELCHECK_LEGACY_DOMAIN MODELCHECK_MC_APP_DIR MODELCHECK_LEGACY_APP_DIR MODELCHECK_CONFIG_DIR MODELCHECK_NGINX_CONF MODELCHECK_NGINX_SITE_DIR MODELCHECK_CERT_DIR MODELCHECK_ACME_WEB_ROOT MODELCHECK_MC_PORT MODELCHECK_LEGACY_PORT MODELCHECK_REMOTE_MYSQL_SOCKET MODELCHECK_MC_SERVICE MODELCHECK_LEGACY_SERVICE MODELCHECK_PROXY_SERVICE; do
    printf '%s=%q\n' "$name" "${!name:-}" >>"$work/deploy.env"
  done
}
write_remote_config
case $mode in
  --check) digest=$(sha256sum "$work/modelcheck" | awk '{print $1}'); args=(--check "$digest") ;;
  --deploy) digest=$(sha256sum "$work/modelcheck" | awk '{print $1}'); args=(--deploy "$digest") ;;
  --rollback) args=(--rollback) ;;
esac

# 同一 SSH 会话上传、核对并运行。远端临时目录与部署程序应位于同一文件系统。
timing_phase 上传并执行远端脚本
tar -C "$work" -cf - . | "${remote[@]}" "bash -c '
  set -eu
  umask 077
  remote_work=\$(mktemp -d ${MODELCHECK_REMOTE_WORK_ROOT}/modelcheck-upgrade.XXXXXXXX)
  cleanup_remote() { status=\$?; trap - EXIT HUP INT TERM; rm -rf -- \"\$remote_work\"; exit \"\$status\"; }
  trap cleanup_remote EXIT
  trap \"exit 129\" HUP
  trap \"exit 130\" INT
  trap \"exit 143\" TERM
  exec 8>/run/modelcheck-billing-upgrade-upload.lock
  flock -n 8 || { echo 已有 ECS2 升级上传正在运行 >&2; exit 1; }
  cd \"\$remote_work\"
  started=\$(date +%s%3N)
  echo \"[ECS2] 开始接收并解包\" >&2
  status=0
  tar -xf - || status=\$?
  result=完成
  if [[ \$status != 0 ]]; then result=失败; fi
  echo \"[ECS2] 接收并解包\$result，耗时 \$((\$(date +%s%3N)-started)) ms\" >&2
  if [[ \$status != 0 ]]; then exit \"\$status\"; fi
  source ./deploy.env
  bash ecs2-upgrade.sh ${args[*]}
'"
