#!/usr/bin/env bash
set -Eeuo pipefail

usage() { echo "用法：$0 --setup | --deploy | --check" >&2; exit 2; }
mode=${1:-}
shift || true
[[ $# == 0 && ( $mode == --setup || $mode == --deploy || $mode == --check ) ]] || usage

cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.."
source deploy/load-config.sh
require_deploy_vars MODELCHECK_BROWSER_TEST_LOCAL_CONFIG_DIR MODELCHECK_DATABASE MODELCHECK_REMOTE_HOST MODELCHECK_REMOTE_WORK_ROOT MODELCHECK_REMOTE_MYSQL_SOCKET MODELCHECK_BROWSER_TEST_REMOTE_CONFIG_DIR MODELCHECK_BROWSER_TEST_REMOTE_APP_DIR MODELCHECK_BROWSER_TEST_SERVICE MODELCHECK_BROWSER_TEST_DATABASE MODELCHECK_BROWSER_TEST_DB_USER MODELCHECK_BROWSER_TEST_PORT MODELCHECK_BROWSER_TEST_LOCAL_PORT
prepare_remote_work_root
[[ $MODELCHECK_BROWSER_TEST_DATABASE =~ ^[A-Za-z0-9_]+_test$ && $MODELCHECK_BROWSER_TEST_DB_USER =~ ^[A-Za-z0-9_]+$ && ${MODELCHECK_BROWSER_TEST_DATABASE,,} != "${MODELCHECK_DATABASE,,}" ]] || {
  echo "需要独立的测试库（以 _test 结尾）和专用账号。" >&2; exit 1;
}
for tool in go ssh tar sha256sum awk mktemp rm install openssl python3; do
  command -v "$tool" >/dev/null || { echo "缺少命令 $tool。" >&2; exit 1; }
done
remote=(ssh -o BatchMode=yes -o ConnectTimeout=10 "${MODELCHECK_REMOTE_USER:-root}@${MODELCHECK_REMOTE_HOST}")
[[ $("${remote[@]}" 'id -u') == 0 ]] || { echo "远端 SSH 需要 root 身份。" >&2; exit 1; }

work=$(mktemp -d)
trap 'rm -rf -- "$work"' EXIT
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -buildvcs=false -o "$work/modelcheck" ./cmd/modelcheck
render_deploy_template deploy/modelcheck-browser-test.service "$work/modelcheck-browser-test.service"
install -m 700 deploy/ecs2-browser-test-remote.sh "$work/remote.sh"

if [[ $mode == --setup ]]; then
  config_root=${MODELCHECK_BROWSER_TEST_LOCAL_CONFIG_DIR/#\~/$HOME}
  printf -v mysql_socket %q "$MODELCHECK_REMOTE_MYSQL_SOCKET"
  remote_uuid=$("${remote[@]}" "mysql --protocol=SOCKET --socket=$mysql_socket -NBe 'SELECT @@server_uuid'")
  [[ $remote_uuid =~ ^[0-9a-f-]{36}$ ]] || { echo "无法核对 ECS2 MySQL 实例身份。" >&2; exit 1; }
  if [[ ! -e $config_root ]]; then
    install -d -m 700 "$config_root"
    db_password=$(openssl rand -hex 24)
    access_password=$(openssl rand -hex 24)
    database_id=$(openssl rand -hex 16)
    master_key=$(openssl rand -hex 32)
    node_id=$(openssl rand -hex 16)
    printf '%s' "$db_password" >"$config_root/database-password"
    printf '%s\n' "$access_password" >"$config_root/access-password"
    printf '%s' "$master_key" >"$config_root/master-key"
    printf '%s' "$node_id" >"$config_root/node-id"
    chmod 600 "$config_root"/*
    MC_SERVER_UUID=$remote_uuid MC_DATABASE_ID=$database_id MC_DB_PASSWORD=$db_password \
      MC_DATABASE=$MODELCHECK_BROWSER_TEST_DATABASE MC_DB_USER=$MODELCHECK_BROWSER_TEST_DB_USER \
      MC_MYSQL_SOCKET=$MODELCHECK_REMOTE_MYSQL_SOCKET python3 - "$config_root/mysql.json" <<'PY'
import json, os, sys
with open(sys.argv[1], "w", encoding="utf-8") as target:
    json.dump({
        "unix_socket": os.environ["MC_MYSQL_SOCKET"],
        "database": os.environ["MC_DATABASE"],
        "user": os.environ["MC_DB_USER"],
        "password": os.environ["MC_DB_PASSWORD"],
        "expected_target": {
            "server_uuid": os.environ["MC_SERVER_UUID"],
            "database": os.environ["MC_DATABASE"],
            "account": os.environ["MC_DB_USER"] + "@localhost",
            "database_id": os.environ["MC_DATABASE_ID"],
        },
    }, target, ensure_ascii=False)
    target.write("\n")
PY
    chmod 600 "$config_root/mysql.json"
  fi
  [[ -d $config_root && ! -L $config_root ]] || { echo "本机测试凭据路径不是普通目录。" >&2; exit 1; }
  for name in mysql.json master-key node-id access-password database-password; do
    [[ -f $config_root/$name && ! -L $config_root/$name ]] || { echo "本机测试凭据不完整。" >&2; exit 1; }
    chmod 600 "$config_root/$name"
  done
  expected_local_uuid=$(python3 -c 'import json,sys; print(json.load(open(sys.argv[1]))["expected_target"]["server_uuid"])' "$config_root/mysql.json")
  [[ $expected_local_uuid == "$remote_uuid" ]] || { echo "本机凭据对应的 MySQL 实例与 ECS2 当前实例不符。" >&2; exit 1; }
  db_password=$(<"$config_root/database-password")
  [[ $db_password =~ ^[0-9a-f]{48}$ ]] || { echo "测试数据库凭据格式异常。" >&2; exit 1; }
  cp "$config_root/mysql.json" "$work/mysql.json"
  cp "$config_root/master-key" "$work/master-key"
  cp "$config_root/node-id" "$work/node-id"
  cp "$config_root/access-password" "$work/access-password"
  chmod 600 "$work/mysql.json" "$work/master-key" "$work/node-id" "$work/access-password"
  escaped_database=${MODELCHECK_BROWSER_TEST_DATABASE//_/\\_}
  cat >"$work/setup.sql" <<SQL
CREATE DATABASE \`$MODELCHECK_BROWSER_TEST_DATABASE\` CHARACTER SET utf8mb4 COLLATE utf8mb4_0900_ai_ci;
CREATE USER '$MODELCHECK_BROWSER_TEST_DB_USER'@'localhost' IDENTIFIED BY '$db_password';
GRANT CREATE, SELECT, INSERT, UPDATE, DELETE, REFERENCES ON \`$escaped_database\`.* TO '$MODELCHECK_BROWSER_TEST_DB_USER'@'localhost';
SQL
  chmod 600 "$work/setup.sql"
  echo "准备创建独立的 ECS2 浏览器验收环境。凭据保存在 $config_root。"
fi

: >"$work/deploy.env"
for name in MODELCHECK_REMOTE_WORK_ROOT MODELCHECK_REMOTE_MYSQL_SOCKET MODELCHECK_BROWSER_TEST_REMOTE_CONFIG_DIR MODELCHECK_BROWSER_TEST_REMOTE_APP_DIR MODELCHECK_BROWSER_TEST_SERVICE MODELCHECK_BROWSER_TEST_DATABASE MODELCHECK_BROWSER_TEST_DB_USER MODELCHECK_BROWSER_TEST_PORT; do
  printf '%s=%q\n' "$name" "${!name:-}" >>"$work/deploy.env"
done
tar -C "$work" -cf - . | "${remote[@]}" "bash -c '
  set -Eeuo pipefail
  mode=$mode
  umask 077
  temp=\$(mktemp -d ${MODELCHECK_REMOTE_WORK_ROOT}/modelcheck-browser-test.XXXXXXXX)
  cleanup() { status=\$?; trap - EXIT HUP INT TERM; rm -rf -- \"\$temp\"; exit \"\$status\"; }
  trap cleanup EXIT
  trap \"exit 129\" HUP
  trap \"exit 130\" INT
  trap \"exit 143\" TERM
  tar -xf - -C \"\$temp\"
  cd \"\$temp\"
  bash remote.sh \"\$mode\"
'"
