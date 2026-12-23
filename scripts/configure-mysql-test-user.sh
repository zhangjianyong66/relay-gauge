#!/usr/bin/env bash
set -euo pipefail

if ! command -v sudo >/dev/null 2>&1 || ! command -v mysql >/dev/null 2>&1 || ! command -v openssl >/dev/null 2>&1; then
	printf '%s\n' '需要 sudo、mysql 和 openssl 命令。' >&2
	exit 1
fi

if ! sudo -v; then
	printf '%s\n' '无法通过 sudo 验证管理员权限。' >&2
	exit 1
fi

socket_path=$(sudo mysql -NBe 'SELECT @@socket')
if [[ -z "$socket_path" || ! -S "$socket_path" ]]; then
	printf 'MySQL Unix socket 不存在或不可用：%s\n' "$socket_path" >&2
	exit 1
fi

test_user='modelcheck_test_admin'
test_password=$(openssl rand -hex 24)
config_root=${XDG_CONFIG_HOME:-"${HOME:?HOME 未设置}/.config"}
config_dir="$config_root/modelcheck"
env_file="$config_dir/mysql-test.env"
mkdir -p "$config_dir"
chmod 700 "$config_dir"

sudo mysql <<SQL
CREATE USER IF NOT EXISTS '${test_user}'@'localhost' IDENTIFIED BY '${test_password}';
ALTER USER '${test_user}'@'localhost' IDENTIFIED BY '${test_password}';
GRANT ALL PRIVILEGES ON *.* TO '${test_user}'@'localhost' WITH GRANT OPTION;
SQL

temp_defaults=$(mktemp)
trap 'rm -f "$temp_defaults"' EXIT
chmod 600 "$temp_defaults"
cat >"$temp_defaults" <<EOF
[client]
user=$test_user
password=$test_password
protocol=socket
socket=$socket_path
EOF

if ! mysql --defaults-extra-file="$temp_defaults" -NBe 'SELECT CURRENT_USER()' >/dev/null; then
	printf '%s\n' '测试账号已配置，但普通账号登录验证失败。' >&2
	exit 1
fi

umask 077
cat >"$env_file" <<EOF
export PELICAN_TEST_MYSQL_SOCKET='$socket_path'
export PELICAN_TEST_MYSQL_USER='$test_user'
export PELICAN_TEST_MYSQL_PASSWORD='$test_password'
EOF
chmod 600 "$env_file"

printf 'MySQL 测试账号已配置并验证。账号：%s\n环境文件：%s\n' "$test_user" "$env_file"
printf '当前终端载入配置：source %q\n' "$env_file"
printf '随后可普通用户运行 go test，无需 sudo。\n'
