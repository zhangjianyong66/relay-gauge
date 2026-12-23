#!/usr/bin/env python3
"""Seed and remove isolated Codex overview data in the ECS2 browser test DB.

The default connection is an SSH stream-local tunnel to ECS2. The script refuses
anything except the configured browser test database identity.
"""
from __future__ import annotations

import argparse
import hashlib
import json
import os
import re
import socket
import subprocess
import sys
import tempfile
import time
from dataclasses import dataclass
from datetime import datetime, timedelta, timezone
from pathlib import Path

DEFAULT_CONFIG = Path(os.path.expanduser(os.getenv("MODELCHECK_BROWSER_TEST_LOCAL_CONFIG_DIR", str(Path(os.getenv("XDG_CONFIG_HOME", Path.home() / ".config")) / "modelcheck-browser-test"))))
DEFAULT_RUN_ID = "homepage"
ID_PREFIX = "codex-fixture-overview-"
REMOTE_MYSQL_SOCKET = os.getenv("MODELCHECK_REMOTE_MYSQL_SOCKET")
LOCK_PREFIX = "modelcheck:request:"
UTC = timezone.utc


class FixtureError(RuntimeError):
    pass


@dataclass
class Connection:
    mysql: list[str]
    env: dict[str, str]
    tunnel: subprocess.Popen[bytes] | None = None
    tempdir: tempfile.TemporaryDirectory[str] | None = None

    def query(self, sql: str) -> str:
        return run_mysql(self.mysql, self.env, sql)

    def close(self) -> None:
        if self.tunnel is not None:
            self.tunnel.terminate()
            try:
                self.tunnel.wait(timeout=3)
            except subprocess.TimeoutExpired:
                self.tunnel.kill()
                self.tunnel.wait(timeout=3)
        if self.tempdir is not None:
            self.tempdir.cleanup()


def fail(message: str) -> None:
    raise FixtureError(message)


def sql_string(value: str) -> str:
    return "'" + value.replace("\\", "\\\\").replace("'", "''") + "'"


def sql_nullable(value: str | None) -> str:
    return "NULL" if value is None else sql_string(value)


def iso(dt: datetime) -> str:
    return dt.astimezone(UTC).strftime("%Y-%m-%d %H:%M:%S.%f")


def validate_run_id(value: str) -> str:
    if not re.fullmatch(r"[a-z0-9][a-z0-9-]{0,29}", value):
        fail("run-id 只能使用小写字母、数字和连字符，长度不超过 30。")
    return value


def request_prefix(run_id: str) -> str:
    return f"{ID_PREFIX}{run_id}-"


def read_config(config_dir: Path) -> tuple[dict, str, str]:
    try:
        mysql_config = json.loads((config_dir / "mysql.json").read_text())
        db_credential = (config_dir / "database-password").read_text().strip()
        node = (config_dir / "node-id").read_text().strip()
    except OSError as exc:
        fail(f"无法读取测试环境配置 {config_dir}: {exc}")
    database = os.getenv("MODELCHECK_BROWSER_TEST_DATABASE", "")
    user = os.getenv("MODELCHECK_BROWSER_TEST_DB_USER", "")
    business = os.getenv("MODELCHECK_DATABASE", "")
    target = mysql_config.get("expected_target") or {}
    if (not business or database.lower() == business.lower()
            or not re.fullmatch(r"[A-Za-z0-9_]+_test", database)
            or not re.fullmatch(r"[A-Za-z0-9_]+", user)
            or mysql_config.get("database") != database or mysql_config.get("user") != user
            or target.get("database") != database or target.get("account") != user + "@localhost"
            or not target.get("server_uuid") or not target.get("database_id")):
        fail("缺少独立测试库配置或登记身份不符，拒绝写入。")
    if not db_credential or not node:
        fail("测试数据库密码或节点 ID 配置为空。")
    return mysql_config, db_credential, node


def wait_for_socket(path: Path, process: subprocess.Popen[bytes]) -> None:
    for _ in range(100):
        if process.poll() is not None:
            fail(f"SSH 隧道提前退出，状态码 {process.returncode}。")
        if path.exists():
            return
        time.sleep(0.1)
    fail(f"等待 SSH MySQL socket 超时：{path}")


def open_connection(args: argparse.Namespace) -> Connection:
    config_dir = Path(args.config_dir).expanduser()
    mysql_config, db_credential, _ = read_config(config_dir)
    tunnel: subprocess.Popen[bytes] | None = None
    tempdir: tempfile.TemporaryDirectory[str] | None = None
    socket_path = args.mysql_socket
    if socket_path:
        socket_path = str(Path(socket_path).expanduser())
    else:
        tempdir = tempfile.TemporaryDirectory(prefix="modelcheck-overview-fixture-")
        socket_path = str(Path(tempdir.name) / "mysql.sock")
        tunnel = subprocess.Popen([
            "ssh", "-NT", "-o", "BatchMode=yes", "-o", "ExitOnForwardFailure=yes",
            "-o", "StreamLocalBindMask=0177", "-L",
            f"{socket_path}:{args.remote_mysql_socket}", args.ssh_host,
        ], stdout=subprocess.DEVNULL, stderr=subprocess.PIPE)
        try:
            wait_for_socket(Path(socket_path), tunnel)
        except Exception:
            tunnel.terminate()
            tunnel.wait(timeout=3)
            if tunnel.stderr:
                detail = tunnel.stderr.read().decode(errors="replace").strip()
                if detail:
                    raise FixtureError(f"SSH 隧道失败：{detail}")
            raise
    mysql = [
        "mysql", "--protocol=SOCKET", "--batch", "--raw", "--skip-column-names",
        "--socket", socket_path, "--user", mysql_config["user"],
        "--database", mysql_config["database"],
    ]
    env = os.environ.copy()
    env["MYSQL_PWD"] = db_credential
    connection = Connection(mysql=mysql, env=env, tunnel=tunnel, tempdir=tempdir)
    try:
        identity = connection.query(
            "SELECT DATABASE(), CURRENT_USER(), @@server_uuid, "
            "(SELECT database_id FROM modelcheck_database_identity WHERE id=1);"
        ).strip().split("\t")
        expected = mysql_config.get("expected_target", {})
        if len(identity) != 4 or identity[:2] != [expected["database"], expected["account"]]:
            fail("数据库身份不符合 ECS2 测试库要求。")
        if identity[2] != expected["server_uuid"]:
            fail("MySQL server UUID 与本机测试配置不一致，拒绝写入。")
        if identity[3] != expected["database_id"]:
            fail("测试库 database_id 与本机测试配置不一致，拒绝写入。")
    except Exception:
        connection.close()
        raise
    return connection


def run_mysql(command: list[str], env: dict[str, str], sql: str) -> str:
    try:
        result = subprocess.run(command, input=sql, text=True, capture_output=True, env=env, check=False)
    except FileNotFoundError:
        fail("找不到 mysql 命令，请安装 MySQL 客户端。")
    if result.returncode != 0:
        detail = result.stderr.strip() or result.stdout.strip()
        fail(f"mysql 执行失败：{detail}")
    return result.stdout



def delete_sql(prefix: str) -> str:
    prefix_sql = sql_string(prefix + "%")
    tables = [
        "codex_relay_interruptions", "codex_relay_active_progress", "codex_relay_request_live_metrics",
        "codex_relay_cli_requests", "codex_relay_request_stations", "codex_relay_request_egress",
        "codex_relay_request_reasoning", "codex_relay_request_upstreams", "codex_relay_request_costs",
        "codex_relay_request_usage", "codex_relay_billing_metadata", "codex_relay_billing",
        "codex_relay_request_details", "codex_relay_requests",
    ]
    return "\n".join(
        f"DELETE FROM {table} WHERE request_id LIKE {prefix_sql};" if table != "codex_relay_requests"
        else f"DELETE FROM {table} WHERE id LIKE {prefix_sql};"
        for table in tables
    )


@dataclass(frozen=True)
class Row:
    suffix: str
    offset_minutes: int
    status: str
    duration_seconds: int | None
    first_byte_seconds: int | None
    input_tokens: int | None
    output_tokens: int | None
    total_tokens: int | None
    cached_tokens: int | None
    input_usage: str | None
    cached_usage: str | None
    currency: str | None
    estimate: str | None
    standard: str | None
    estimate_reason: str | None
    price_version: str | None
    group_multiplier: str | None
    error: str | None = None
    interrupted: bool = False


def fixture_rows() -> list[Row]:
    return [
        Row("estimated-usd", -2, "success", 4, 1, 1200, 300, 1500, 400, "valid", "valid", "USD", "0.1234", "0.1234", None, "fixture-v1", "1.00000000"),
        Row("estimated-cny", -8, "success", 8, 2, 2000, 500, 2500, 0, "valid", "valid", "CNY", "0.8800", "0.8800", None, "fixture-v1", "0.80000000"),
        Row("slow-first-byte", -3, "success", 70, 12, 900, 100, 1000, 0, "valid", "valid", "USD", "0.0500", "0.0500", None, "fixture-v1", "1.00000000"),
        Row("usage-missing", -5, "error", 20, 6, None, None, None, None, "missing", "missing", "USD", None, None, "usage_missing", "fixture-v1", "1.00000000", "上游未返回用量。"),
        Row("price-missing", -12, "success", 10, 3, 500, 100, 600, 0, "valid", "valid", "USD", None, "0.0200", "official_price_missing", None, "1.00000000"),
        Row("quote-missing", -16, "success", 12, 4, 600, 150, 750, 0, "valid", "valid", "USD", None, "0.0300", "group_quote_missing", "fixture-v1", None),
        Row("cache-invalid", -20, "success", 15, 5, 100, 30, 130, 120, "invalid", "invalid", "USD", None, None, "cache_usage_invalid", "fixture-v1", "1.00000000"),
        Row("disconnected", -28, "disconnected", 25, 7, 700, 100, 800, 0, "valid", "valid", "USD", "0.0400", "0.0400", None, "fixture-v1", "1.00000000"),
        Row("interrupted", -35, "disconnected", 18, 5, 400, 80, 480, 0, "valid", "valid", "USD", "0.0250", "0.0250", None, "fixture-v1", "1.00000000", "客户端主动中断。", True),
        Row("running", -1, "running", None, 5, 300, None, None, None, "valid", "missing", None, None, None, "usage_missing", None, None),
        Row("remote-node", -65, "success", 9, 2, 1000, 200, 1200, 0, "valid", "valid", "USD", "0.0600", "0.0600", None, "fixture-v1", "1.00000000"),
        Row("two-days-old", -(2 * 24 * 60 + 30), "success", 11, 3, 800, 120, 920, 0, "valid", "valid", "USD", "0.0450", "0.0450", None, "fixture-v1", "1.00000000"),
        Row("eight-days-old", -(8 * 24 * 60), "success", 13, 3, 750, 100, 850, 0, "valid", "valid", "USD", "0.0400", "0.0400", None, "fixture-v1", "1.00000000"),
        Row("twelve-years-old", -(12 * 365 * 24 * 60), "success", 16, 4, 650, 90, 740, 0, "valid", "valid", "USD", "0.0350", "0.0350", None, "fixture-v1", "1.00000000"),
    ]


def resolve_current_node(args: argparse.Namespace) -> str:
    if args.current_node:
        return args.current_node
    if args.mysql_socket:
        return socket.gethostname()
    try:
        result = subprocess.run(
            ["ssh", "-o", "BatchMode=yes", args.ssh_host, "hostname"],
            capture_output=True, text=True, check=False, timeout=10,
        )
    except (FileNotFoundError, subprocess.TimeoutExpired) as exc:
        fail(f"无法读取当前服务主机名：{exc}")
    if result.returncode != 0 or not result.stdout.strip():
        fail(f"无法读取当前服务主机名：{result.stderr.strip()}")
    return result.stdout.strip()


def build_seed_sql(prefix: str, current_node: str, now: datetime) -> tuple[str, list[str]]:
    statements = ["START TRANSACTION;", delete_sql(prefix)]
    ids: list[str] = []
    for index, row in enumerate(fixture_rows(), start=1):
        request_id = f"{prefix}{index:02d}-{row.suffix}"
        ids.append(request_id)
        started = now + timedelta(minutes=row.offset_minutes)
        finished = started + timedelta(seconds=row.duration_seconds) if row.duration_seconds is not None else None
        first_byte = started + timedelta(seconds=row.first_byte_seconds) if row.first_byte_seconds is not None else None
        node = current_node if row.suffix != "remote-node" else "fixture-remote-node"
        status = sql_string(row.status)
        statements.append(
            "INSERT INTO codex_relay_requests "
            "(id, model, group_id, group_name, started_at, finished_at, status, error) VALUES ("
            + ", ".join([
                sql_string(request_id), sql_string("fixture-gpt-5"), "NULL", sql_string("fixture-overview"),
                sql_string(iso(started)), sql_nullable(iso(finished) if finished else None), status, sql_nullable(row.error),
            ]) + ");"
        )
        statements.append(
            "INSERT INTO codex_relay_request_details "
            "(request_id, protocol, node, station_name, first_byte_at, input_tokens, output_tokens, total_tokens, cached_tokens, cost_amount, cost_unit) VALUES ("
            + ", ".join([
                sql_string(request_id), sql_string("responses"), sql_string(node), sql_string("Fixture Station"),
                sql_nullable(iso(first_byte) if first_byte else None),
                "NULL" if row.input_tokens is None else str(row.input_tokens),
                "NULL" if row.output_tokens is None else str(row.output_tokens),
                "NULL" if row.total_tokens is None else str(row.total_tokens),
                "NULL" if row.cached_tokens is None else str(row.cached_tokens), "NULL", "NULL",
            ]) + ");"
        )
        if row.input_usage is not None or row.cached_usage is not None:
            statements.append(
                "INSERT INTO codex_relay_request_usage (request_id, input_status, cached_status) VALUES ("
                + ", ".join([sql_string(request_id), sql_string(row.input_usage or "missing"), sql_string(row.cached_usage or "missing")]) + ");"
            )
        if any(value is not None for value in (row.currency, row.estimate, row.standard, row.price_version, row.group_multiplier)):
            statements.append(
                "INSERT INTO codex_relay_request_costs "
                "(request_id, provider, panel_origin, gateway_base_url, currency, price_version, input_price_per_million, output_price_per_million, group_multiplier, standard_amount, estimate_amount, estimate_reason, estimate_recorded) VALUES ("
                + ", ".join([
                    sql_string(request_id), sql_string("fixture"), sql_string("https://fixture.example"), sql_string("https://fixture.example/v1"),
                    sql_nullable(row.currency), sql_nullable(row.price_version), sql_nullable("1.0" if row.price_version else None),
                    sql_nullable("2.0" if row.price_version else None), sql_nullable(row.group_multiplier), sql_nullable(row.standard),
                    sql_nullable(row.estimate), sql_nullable(row.estimate_reason), "1",
                ]) + ");"
            )
        if row.interrupted:
            statements.append(f"INSERT INTO codex_relay_interruptions (request_id) VALUES ({sql_string(request_id)});")
    statements.extend(["COMMIT;"])
    return "\n".join(statements) + "\n", ids


def clean(connection: Connection, prefix: str) -> None:
    connection.query("START TRANSACTION;\n" + delete_sql(prefix) + "\nCOMMIT;\n")


def status(connection: Connection, prefix: str) -> None:
    pattern = sql_string(prefix + "%")
    result = connection.query(
        "SELECT COUNT(*), COALESCE(SUM(status='running'),0), COALESCE(SUM(status='success'),0), "
        "COALESCE(SUM(status='error'),0), COALESCE(SUM(status='disconnected'),0) "
        f"FROM codex_relay_requests WHERE id LIKE {pattern};"
    ).strip()
    print(f"fixture requests: {result or '0\\t0\\t0\\t0\\t0'}")
    details = connection.query(
        "SELECT id, started_at, status FROM codex_relay_requests "
        f"WHERE id LIKE {pattern} ORDER BY started_at, id;"
    ).strip()
    if details:
        print(details)


def lock_name(request_id: str) -> str:
    digest = hashlib.sha256(request_id.encode()).hexdigest()[:40]
    return LOCK_PREFIX + digest


def hold_active(connection: Connection, request_id: str, seconds: int) -> None:
    lock = lock_name(request_id)
    if seconds < 1 or seconds > 3600:
        fail("--hold-active 秒数必须在 1 到 3600 之间。")
    print(f"保持活动请求锁 {request_id} {seconds} 秒；在浏览器完成验收后按 Ctrl-C 提前结束。", flush=True)
    sql = f"SELECT GET_LOCK({sql_string(lock)}, 0); SELECT SLEEP({seconds}); SELECT RELEASE_LOCK({sql_string(lock)});"
    process = subprocess.Popen(connection.mysql + ["--execute", sql], env=connection.env, stdout=subprocess.PIPE, stderr=subprocess.PIPE)
    try:
        time.sleep(0.3)
        if process.poll() is not None:
            detail = process.stderr.read().decode(errors="replace").strip()
            fail(f"活动请求锁未能建立：{detail}")
        process.wait()
    except KeyboardInterrupt:
        process.terminate()
        try:
            process.wait(timeout=3)
        except subprocess.TimeoutExpired:
            process.kill()
            process.wait(timeout=3)
        print("已释放活动请求锁。")


def parse_args() -> argparse.Namespace:
    parser = argparse.ArgumentParser(description="构造并清理首页实时/时段统计验收数据。")
    parser.add_argument("command", choices=["seed", "status", "clean"])
    parser.add_argument("--run-id", default=DEFAULT_RUN_ID, help="数据隔离标识，默认 homepage")
    parser.add_argument("--config-dir", default=str(DEFAULT_CONFIG), help="ECS2 浏览器验收配置目录")
    parser.add_argument("--ssh-host", default=os.getenv("MODELCHECK_REMOTE_HOST"), help="SSH 主机")
    parser.add_argument("--remote-mysql-socket", default=REMOTE_MYSQL_SOCKET, help="远端 MySQL Unix socket")
    parser.add_argument("--mysql-socket", help="直接使用已有的本地 MySQL Unix socket，不建立 SSH 隧道")
    parser.add_argument("--current-node", help="显式指定当前服务主机名；默认通过 SSH 读取")
    parser.add_argument("--hold-active", type=int, metavar="SECONDS", help="seed 后保持 running 请求的 MySQL 命名锁")
    args = parser.parse_args()
    if not args.mysql_socket:
        if not args.ssh_host or not args.remote_mysql_socket:
            parser.error("请配置 SSH 主机和远端 MySQL socket，或使用 --mysql-socket。")
        if "@" not in args.ssh_host and os.getenv("MODELCHECK_REMOTE_USER"):
            args.ssh_host = os.environ["MODELCHECK_REMOTE_USER"] + "@" + args.ssh_host
    return args


def main() -> int:
    args = parse_args()
    args.run_id = validate_run_id(args.run_id)
    prefix = request_prefix(args.run_id)
    connection = open_connection(args)
    try:
        if args.command == "clean":
            clean(connection, prefix)
            print(f"已清理 {prefix}*")
        elif args.command == "status":
            status(connection, prefix)
        else:
            current_node = resolve_current_node(args)
            now = datetime.now(UTC).replace(microsecond=0)
            sql, ids = build_seed_sql(prefix, current_node, now)
            connection.query(sql)
            print(f"已写入 {len(ids)} 条首页验收请求，前缀 {prefix}")
            print(f"当前节点：{current_node}")
            print("清理命令：scripts/seed-codex-overview-fixture.py clean")
            if args.hold_active:
                running_id = next(request_id for request_id in ids if request_id.endswith("-running"))
                hold_active(connection, running_id, args.hold_active)
    finally:
        connection.close()
    return 0


if __name__ == "__main__":
    try:
        raise SystemExit(main())
    except FixtureError as exc:
        print(f"错误：{exc}", file=sys.stderr)
        raise SystemExit(1)
