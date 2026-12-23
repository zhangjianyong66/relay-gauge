#!/usr/bin/env bash
# 由 deploy-ecs2.sh 在 ECS2 的私有临时目录中执行。
set -Eeuo pipefail

usage() { echo "用法：$0 --check SHA256 | --deploy SHA256 | --rollback" >&2; exit 2; }
mode=${1:-}; shift || true
digest=${1:-}
case $mode in
  --check|--deploy) [[ $# == 1 && $digest =~ ^[0-9a-f]{64}$ ]] || usage ;;
  --rollback) [[ -z $digest && $# == 0 ]] || usage ;;
  *) usage ;;
esac

source ./deploy.env
source ./timing.sh
timing_start ECS2 核验主机
trap 'timing_finish "$?"' EXIT

domain=${MODELCHECK_MC_DOMAIN:?}
old_domain=${MODELCHECK_LEGACY_DOMAIN:?}
dir=${MODELCHECK_MC_APP_DIR:?}
binary=$dir/modelcheck
unit=${MODELCHECK_MC_SERVICE:?}
unit_file=/etc/systemd/system/$unit
old_unit=${MODELCHECK_LEGACY_SERVICE:?}
old_unit_file=/etc/systemd/system/$old_unit
old_dir=${MODELCHECK_LEGACY_APP_DIR:?}
old_binary=$old_dir/modelcheck
retired_dir=$old_dir/retired
retired_unit=$retired_dir/$old_unit
nginx_conf=${MODELCHECK_NGINX_CONF:?}
nginx_site_dir=${MODELCHECK_NGINX_SITE_DIR:?}
site=$nginx_site_dir/$domain.conf
old_site=$nginx_site_dir/$old_domain.conf
proxy=${MODELCHECK_PROXY_SERVICE:?}
config=${MODELCHECK_CONFIG_DIR:?}
cert_dir=${MODELCHECK_CERT_DIR:?}
mc_port=${MODELCHECK_MC_PORT:?}
legacy_port=${MODELCHECK_LEGACY_PORT:?}
remote_work_root=${MODELCHECK_REMOTE_WORK_ROOT:?}
releases=$dir/.modelcheck-releases
previous_file=$releases/previous-good
[[ $PWD == "$remote_work_root"/modelcheck-upgrade.* ]] || usage

fail() { echo "$*" >&2; exit 1; }
pid_of() { systemctl show "$1" --property=MainPID --value; }
local_ready() {
  local pid
  systemctl is-active --quiet "$unit" || return 1
  pid=$(pid_of "$unit") || return 1
  [[ $pid =~ ^[1-9][0-9]*$ && /proc/$pid/exe -ef "$binary" ]] || return 1
  ss -H -lntp "sport = :$mc_port" | grep -F "127.0.0.1:$mc_port " | grep -Fq "pid=$pid," || return 1
  [[ $(curl -q --noproxy '*' --max-time 3 -s -o /dev/null -w '%{http_code}' http://127.0.0.1:$mc_port/login) == 200 ]]
}
https_ready() {
  [[ $(curl -q --noproxy '*' --max-time 4 -s --resolve "$domain:443:127.0.0.1" \
    -o /dev/null -w '%{http_code}' "https://$domain/login") == 200 ]]
}
installed_digest() { sha256sum "$binary" | awk '{print $1}'; }
reload_proxy() {
  nginx -t -c "$nginx_conf" && systemctl reload "$proxy"
}
normalize_nginx_proxy_directive_order() {
  awk '
    {
      if ((previous == "        proxy_http_version 1.1;" && $0 == "        proxy_read_timeout 160s;") ||
          (previous == "        proxy_read_timeout 160s;" && $0 == "        proxy_http_version 1.1;")) {
        print "        proxy_http_version 1.1;"
        print "        proxy_read_timeout 160s;"
        previous = ""
        next
      }
      if (previous != "") print previous
      previous = $0
    }
    END { if (previous != "") print previous }
  ' "$1"
}
site_matches_template() {
  normalize_nginx_proxy_directive_order "$1" | cmp -s <(normalize_nginx_proxy_directive_order "$2")
}
ensure_node_id() {
  local node_id_tmp node_id_value
  [[ ! -L $config/node-id ]] || fail "ECS2 节点 ID 路径不能是符号链接。"
  if [[ -e $config/node-id ]]; then
    [[ -f $config/node-id ]] || fail "ECS2 节点 ID 路径不是普通文件。"
    node_id_value=$(<"$config/node-id")
    [[ $node_id_value =~ ^[0-9a-f]{32}$ ]] || fail "ECS2 节点 ID 文件格式无效。"
    return
  fi
  node_id_tmp=$(mktemp "$config/node-id.XXXXXXXX")
  if ! openssl rand -hex 16 >"$node_id_tmp" || ! chmod 600 "$node_id_tmp"; then
    rm -f -- "$node_id_tmp"
    fail "无法创建 ECS2 持久节点 ID。"
  fi
  mv -T -- "$node_id_tmp" "$config/node-id" || {
    rm -f -- "$node_id_tmp"
    fail "无法安装 ECS2 持久节点 ID。"
  }
}
check_host() {
  [[ $(uname -m) == x86_64 && $EUID == 0 ]] || fail "请核对 ECS2 主机与 SSH root 账户。"
  for tool in systemctl flock sha256sum curl ss nginx getent cmp mv cp install sleep awk openssl grep sort mkdir date; do
    command -v "$tool" >/dev/null || fail "ECS2 缺少命令 $tool。"
  done
  for service in mysql.service "$proxy" certbot.timer; do systemctl is-active --quiet "$service" || fail "$service 未运行。"; done
  [[ -d $dir && ! -L $dir && -x $binary && ! -L $binary && -d $old_dir && ! -L $old_dir && -x $old_binary && ! -L $old_binary ]] || fail "缺少 ECS2 现有程序或程序路径为符号链接。"
  [[ -d $config && ! -L $config && -f $config/mysql.json && -f $config/master-key && ! -L $config/node-id ]] || fail "缺少配置目录中的数据库配置，或节点 ID 路径为符号链接。"
  if [[ -e $config/node-id ]]; then
    [[ -f $config/node-id && $(<"$config/node-id") =~ ^[0-9a-f]{32}$ ]] || fail "ECS2 节点 ID 文件格式无效。"
  fi
  [[ -f $unit_file && ! -L $unit_file && ! -L $old_unit_file && ! -L $retired_dir && ! -L $retired_unit ]] ||
    fail "ECS2 MC 服务或旧主站 unit 文件路径为符号链接。"
  [[ $(systemctl show "$unit" --property=FragmentPath --value) == "$unit_file" ]] || fail "MC 服务 unit 路径与预期不符。"
  if [[ -f $old_unit_file ]]; then
    [[ $(systemctl show "$old_unit" --property=FragmentPath --value) == "$old_unit_file" ]] || fail "旧主站服务 unit 路径与预期不符。"
    [[ $(systemctl show "$old_unit" --property=ExecStart --value) == *"path=$old_binary "* ]] || fail "旧主站程序配置与预期不符。"
  elif [[ -f $retired_unit ]]; then
    [[ $(systemctl show "$old_unit" --property=LoadState --value) == not-found ]] || fail "已归档旧主站 unit 仍被 systemd 加载。"
    grep -Fq "ExecStart=$old_binary" "$retired_unit" || fail "归档旧主站 unit 与预期不符。"
  else
    fail "ECS2 旧主站 unit 文件缺失。"
  fi
  if [[ $mode != --rollback ]] && ! cmp -s modelcheck-mc.service "$unit_file"; then
    grep -Fvx "LoadCredential=node-id:$config/node-id" modelcheck-mc.service | cmp -s "$unit_file" - ||
      fail "现有 MC 服务配置与项目模板不符，请先核对差异。"
  fi
  [[ $(systemctl show "$unit" --property=ExecStart --value) == *"path=$binary "* ]] || fail "MC 服务程序配置与预期不符。"
  [[ ! -L $site && ! -L $old_site && ! -L "$old_site.disabled" ]] || fail "Nginx 站点路径不能是符号链接。"
  if [[ -f $site ]]; then site_matches_template "$site" modelcheck-mc.nginx.conf || fail "MC 站点配置与项目模板不符。"; fi
  if [[ -f $old_site ]]; then site_matches_template "$old_site" modelcheck.nginx.conf || fail "旧主站点配置与项目模板不符，拒绝自动停用。"; fi
  if [[ -f $old_site.disabled ]]; then site_matches_template "$old_site.disabled" modelcheck.nginx.conf || fail "旧主站点停用文件与模板不符。"; fi
  if [[ -f $old_unit_file && ! -f $old_site ]]; then fail "旧主站服务存在，但启用的旧站点配置缺失。"; fi
  if [[ ! -f $old_unit_file && ! -f $old_site.disabled && ! -f $old_site ]]; then fail "旧主站已归档，但未找到旧站点配置归档。"; fi
  nginx -t -c "$nginx_conf" >/dev/null || fail "Nginx 配置检查失败。"
  openssl x509 -in "$cert_dir/$domain/fullchain.pem" -noout -checkend 86400 >/dev/null || fail "MC 证书缺失或将在 24 小时内过期。"
  [[ -s "$cert_dir/$domain/privkey.pem" ]] || fail "MC 证书私钥缺失。"
  if [[ -f $old_site && -f $old_unit_file ]]; then
    systemctl is-active --quiet "$old_unit" || fail "旧主站点仍启用，但旧服务未运行。"
    old_pid=$(pid_of "$old_unit")
    [[ $old_pid =~ ^[1-9][0-9]*$ && /proc/$old_pid/exe -ef "$old_binary" ]] || fail "旧主站进程与程序文件不符。"
    [[ $(curl -q --noproxy '*' --max-time 4 -s --resolve "$old_domain:443:127.0.0.1" \
      -o /dev/null -w '%{http_code}' "https://$old_domain/login") == 200 ]] || fail "旧主站 HTTPS 健康检查失败。"
  fi
  if getent ahostsv4 "$domain" | awk '{print $1}' | sort -u >mc.address &&
      getent ahostsv4 "$MODELCHECK_DNS_TARGET" | awk '{print $1}' | sort -u >dns.address; then
    [[ -s mc.address ]] && cmp -s mc.address dns.address || fail "$domain DNS 未指向配置的远端目标。"
  else
    fail "无法核对 $domain DNS。"
  fi
}

if [[ $mode != --rollback ]]; then
  [[ -x ./modelcheck && ! -L ./modelcheck ]] || fail "缺少候选程序。"
fi

check_host
if [[ $mode != --rollback ]]; then
  timing_phase 校验程序
  computed_digest=$(sha256sum modelcheck | awk '{print $1}')
  [[ $computed_digest == "$digest" ]] || fail "候选程序 SHA-256 与上传声明不符。"
  timing_phase 核验数据库
  ./modelcheck -config-dir "$config" -check-db
fi
if [[ $mode == --check ]]; then
  timing_phase 检查当前服务
  systemctl is-active --quiet "$unit" || fail "$unit 未运行。"
  local_ready && https_ready || fail "现有 MC 入口健康检查失败。"
  echo "ECS2 预检通过。未停止服务或修改 Nginx。"
  exit 0
fi

timing_phase 获取部署锁
exec 9>"${MODELCHECK_UPGRADE_LOCK:-/run/modelcheck-billing-upgrade.lock}"
flock -n 9 || fail "ECS2 已有升级操作正在运行。"
deploy_tag=$(date -u +%Y%m%dT%H%M%S%N)
hash_file() { sha256sum -- "$1" | awk '{print $1}'; }
release_path() { printf '%s/%s/modelcheck' "$releases" "$1"; }
save_release() {
  local source=$1 version=$2 release_dir
  release_dir="$releases/$version"
  mkdir -p -m 700 -- "$release_dir"
  if [[ -e $release_dir/modelcheck ]]; then
    [[ -f $release_dir/modelcheck && ! -L $release_dir/modelcheck && $(hash_file "$release_dir/modelcheck") == "$version" ]] ||
      fail "版本留存文件校验失败：$release_dir/modelcheck"
  else
    install -m 755 -- "$source" "$release_dir/modelcheck.tmp.$deploy_tag"
    mv -T -- "$release_dir/modelcheck.tmp.$deploy_tag" "$release_dir/modelcheck"
  fi
  install -m 644 -- "$unit_file" "$release_dir/modelcheck-mc.service"
}
write_previous() {
  local version=$1 temporary="$releases/previous-good.tmp.$deploy_tag"
  if [[ -n $version ]]; then
    printf '%s\n' "$version" >"$temporary"
    chmod 600 "$temporary"
    mv -T -- "$temporary" "$previous_file"
  else
    rm -f -- "$previous_file"
  fi
}
install_binary() {
  local source=$1 temporary="$dir/modelcheck.new.$deploy_tag"
  install -m 755 -- "$source" "$temporary"
  mv -T -- "$temporary" "$binary"
}
wait_ready() {
  local attempt
  for ((attempt=0; attempt<30; attempt++)); do
    local_ready && https_ready && return 0
    sleep 1
  done
  local_ready && https_ready
}

if [[ $mode == --rollback ]]; then
  timing_phase 校验回滚版本
  [[ -f $previous_file && ! -L $previous_file ]] || fail "没有可回滚的健康版本。"
  previous=$(<"$previous_file")
  [[ $previous =~ ^[0-9a-f]{64}$ ]] || fail "回滚版本记录格式无效。"
  rollback_binary=$(release_path "$previous")
  [[ -f $rollback_binary && ! -L $rollback_binary && $(hash_file "$rollback_binary") == "$previous" ]] ||
    fail "回滚版本文件缺失或校验失败。"
  current_digest=$(hash_file "$binary")
  current_was_healthy=false
  timing_phase 检查当前服务
  local_ready && https_ready && current_was_healthy=true
  timing_phase 保存当前版本
  save_release "$binary" "$current_digest"
  timing_phase 停止服务
  systemctl stop "$unit" || fail "无法停止 MC 服务。"
  if [[ -n $(ss -H -lnt "sport = :$mc_port") ]]; then
    systemctl start "$unit" >/dev/null 2>&1 || true
    fail "$mc_port 端口仍有监听进程，已恢复原服务，拒绝回滚。"
  fi
  timing_phase 安装回滚版本
  install_binary "$rollback_binary"
  if ! cmp -s "$releases/$previous/modelcheck-mc.service" "$unit_file"; then
    install -m 644 -- "$releases/$previous/modelcheck-mc.service" "$unit_file"
    systemctl daemon-reload
  fi
  timing_phase 启动回滚版本
  if ! systemctl start "$unit" || ! { timing_phase 等待服务就绪; wait_ready; }; then
    systemctl stop "$unit" >/dev/null 2>&1 || true
    fail "回滚版本未通过健康检查，MC 服务已停止。目标程序已恢复为回滚版本。"
  fi
  timing_phase 更新版本记录
  if [[ $current_was_healthy == true ]]; then write_previous "$current_digest"; else write_previous ""; fi
  echo "ECS2 MC 已回滚到健康版本 $previous。"
  exit 0
fi

timing_phase 检查当前服务
local_ready && https_ready || fail "当前 MC 版本未通过健康检查，无法建立自动回滚点。"
timing_phase 保存当前版本
old_digest=$(hash_file "$binary")
save_release "$binary" "$old_digest"
legacy_unit_was_active=false
legacy_unit_was_enabled=false
legacy_unit_moved=false
legacy_site_moved=false
deployment_complete=false
cleanup_deploy() {
  local status=$?
  trap - EXIT HUP INT TERM
  if [[ $deployment_complete != true && $status -ne 0 ]]; then
    timing_phase 自动回滚 "$status"
    local recovery_status=1
    systemctl stop "$unit" >/dev/null 2>&1 || true
    install_binary "$(release_path "$old_digest")" || true
    if ! cmp -s "$releases/$old_digest/modelcheck-mc.service" "$unit_file"; then
      install -m 644 -- "$releases/$old_digest/modelcheck-mc.service" "$unit_file" || true
      systemctl daemon-reload >/dev/null 2>&1 || true
    fi
    if [[ $legacy_site_moved == true && -e $old_site.disabled ]]; then mv -T -- "$old_site.disabled" "$old_site" || true; fi
    if [[ $legacy_unit_moved == true && -e $retired_unit ]]; then
      mv -T -- "$retired_unit" "$old_unit_file" || true
      systemctl daemon-reload >/dev/null 2>&1 || true
    fi
    if [[ $legacy_unit_was_enabled == true && -f $old_unit_file ]]; then systemctl enable "$old_unit" >/dev/null 2>&1 || true; fi
    reload_proxy >/dev/null 2>&1 || true
    if [[ $legacy_unit_was_active == true && -f $old_unit_file ]]; then systemctl start "$old_unit" >/dev/null 2>&1 || true; fi
    if systemctl start "$unit" >/dev/null 2>&1 && wait_ready; then
      recovery_status=0
      echo "ECS2 候选部署失败，已自动恢复 MC 健康版本 $old_digest。" >&2
    else
      systemctl stop "$unit" >/dev/null 2>&1 || true
      echo "ECS2 候选部署失败，已恢复旧程序文件，但服务未通过健康检查并保持停止。" >&2
    fi
    timing_finish "$recovery_status"
  else
    timing_finish "$status"
  fi
  exit "$status"
}
trap cleanup_deploy EXIT
trap 'exit 130' INT
trap 'exit 143' TERM HUP

timing_phase 核对并归档旧站点
if [[ $(systemctl show "$old_unit" --property=LoadState --value) != not-found ]]; then
  systemctl is-active --quiet "$old_unit" && legacy_unit_was_active=true
  systemctl is-enabled --quiet "$old_unit" && legacy_unit_was_enabled=true
  systemctl stop "$old_unit" || fail "无法停止旧主站服务。"
  systemctl disable "$old_unit" || fail "无法禁用旧主站服务。"
  [[ ! -e $retired_unit ]] || fail "旧主站 unit 归档文件已存在。"
  mkdir -p -m 755 -- "$retired_dir"
  mv -T -- "$old_unit_file" "$retired_unit"
  legacy_unit_moved=true
  systemctl daemon-reload
fi
if [[ -f $old_site ]]; then
  [[ ! -e $old_site.disabled ]] || fail "旧主站点停用目标已存在。"
  mv -T -- "$old_site" "$old_site.disabled"
  legacy_site_moved=true
  reload_proxy || fail "Nginx 停用旧主站配置失败。"
fi
if nginx -T -c "$nginx_conf" 2>&1 | grep -Fq "$old_domain"; then fail "Nginx 仍配置旧主站域名。"; fi

timing_phase 停止服务
systemctl stop "$unit" || fail "无法停止现有 MC 服务。"
remaining_listeners=$(ss -H -lntp "sport = :$legacy_port or sport = :$mc_port")
if [[ -n $remaining_listeners ]]; then
  printf 'MC 服务停止后目标端口仍有监听进程：\n%s\n' "$remaining_listeners" >&2
  fail "$legacy_port 或 $mc_port 端口仍有监听，拒绝替换程序。"
fi
timing_phase 安装新版本
ensure_node_id
install_binary modelcheck
if ! cmp -s modelcheck-mc.service "$unit_file"; then
  install -m 644 -- modelcheck-mc.service "$unit_file"
  systemctl daemon-reload
fi
timing_phase 启动服务
systemctl start "$unit" || fail "MC 候选服务启动失败。"
timing_phase 等待服务就绪
wait_ready || fail "候选服务或公网入口健康检查失败。"
timing_phase 复验入口
local_ready && https_ready || fail "ECS2 候选服务复验失败。"
timing_phase 更新版本记录
write_previous "$old_digest"
deployment_complete=true
echo "ECS2 已部署健康版本 $digest。上一个健康版本为 $old_digest。"
