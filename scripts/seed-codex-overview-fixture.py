#!/usr/bin/env python3
"""Manage Codex overview fixtures in the current local serve workspace."""
from __future__ import annotations

import argparse
import hashlib
import json
import os
import re
import socket
import struct
import subprocess
import sys
from contextlib import contextmanager
from dataclasses import dataclass
from datetime import datetime, timedelta, timezone
from pathlib import Path
from typing import Iterator

DEFAULT_RUN_ID = "homepage"
ID_PREFIX = "codex-fixture-overview-"
LOCK_PREFIX = "relaygauge:request:"
UTC = timezone.utc


class FixtureError(RuntimeError):
    pass


@dataclass
class Connection:
    process: subprocess.Popen[str]
    node_id: str

    def query(self, sql: str) -> str:
        # Keep identity checks, transactions and named locks on the same session.
        self.process.stdin.write(sql + "\nSELECT 'fixture-done';\n")
        self.process.stdin.flush()
        rows = []
        for line in self.process.stdout:
            if line == "fixture-done\n":
                return "".join(rows).rstrip("\n")
            rows.append(line)
        fail("MySQL 会话中断或 SQL 执行失败，请检查本次工作台是否就绪。")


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


def read_config(config_dir: Path) -> dict:
    root = config_dir.parent
    info = root.stat()
    if (config_dir.name != "workspace" or config_dir.resolve(strict=True) != config_dir
            or info.st_uid != os.getuid() or info.st_mode & 0o077
            or (root / "data").is_symlink() or not (root / "data").is_dir()):
        fail("需要本次 serve 的私有临时实例和 workspace 目录。")
    for path in (config_dir / "mysql.json", config_dir / "node-id", root / "mysqld.pid"):
        if path.is_symlink() or not path.is_file():
            fail("临时实例配置文件缺失或类型不符。")
    node_id = (config_dir / "node-id").read_text(encoding="utf-8").strip()
    if not re.fullmatch(r"[0-9a-fA-F]{32}", node_id):
        fail("工作台节点身份无效。")
    config = json.loads((config_dir / "mysql.json").read_text(encoding="utf-8"))
    if not isinstance(config, dict) or not isinstance(config.get("expected_target"), dict):
        fail("缺少临时 MySQL 目标配置。")
    target = config["expected_target"]
    database = config.get("database")
    password = config.get("password")
    if (not isinstance(database, str) or not re.fullmatch(r"pelican_test_[0-9a-f]{16}", database)
            or config.get("user") != database or target.get("database") != database
            or target.get("account") != database + "@localhost"
            or not isinstance(password, str) or not password.strip() or "\0" in password
            or not isinstance(target.get("server_uuid"), str) or not target["server_uuid"].strip()
            or not isinstance(target.get("database_id"), str)
            or not re.fullmatch(r"[0-9a-f]{32}", target["database_id"])):
        fail("临时测试库、账号或登记身份不符。")

    path = root / "mysql.sock"
    pid = (root / "mysqld.pid").read_text(encoding="ascii").strip()
    if (config.get("unix_socket") != str(path) or path.is_symlink() or not path.is_socket()
            or not re.fullmatch(r"[1-9][0-9]{0,9}", pid) or not hasattr(socket, "SO_PEERCRED")):
        fail("临时实例的 socket 或 PID 配置无效。")
    with socket.socket(socket.AF_UNIX) as peer:
        peer.settimeout(3)
        peer.connect(str(path))
        peer_pid, uid, _ = struct.unpack("3i", peer.getsockopt(socket.SOL_SOCKET, socket.SO_PEERCRED, 12))
    if peer_pid != int(pid) or uid != os.getuid():
        fail("socket 对端不是本次临时实例进程。")
    config["node_id"] = node_id
    return config


@contextmanager
def open_connection(config_dir: Path) -> Iterator[Connection]:
    config = read_config(config_dir)
    target = config["expected_target"]
    mysql = [
        "mysql", "--no-defaults", "--protocol=SOCKET", "--connect-timeout=3", "--skip-reconnect",
        "--batch", "--raw", "--skip-column-names", "--unbuffered", "--default-character-set=utf8mb4",
        "--socket", config["unix_socket"], "--user", config["user"], "--database", config["database"],
    ]
    # As in run_tests.py, --no-defaults alone still permits .mylogin.cnf.
    env = {"PATH": os.getenv("PATH", os.defpath),
           "MYSQL_TEST_LOGIN_FILE": "/dev/null/.mylogin.cnf", "MYSQL_PWD": config["password"]}
    try:
        process = subprocess.Popen(mysql, stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=subprocess.DEVNULL,
                                   encoding="utf-8", env=env, start_new_session=True)
    except OSError:
        fail("无法启动 mysql 客户端。")
    with process:
        connection = Connection(process, config["node_id"])
        identity = connection.query(
            "SELECT DATABASE(), CURRENT_USER(), @@server_uuid, "
            "(SELECT database_id FROM relaygauge_database_identity WHERE id=1), "
            "@@socket, @@datadir, @@skip_networking, @@hostname;"
        ).split("\t")
        if (len(identity) != 8 or identity[0] != target["database"] or identity[1] != target["account"]
                or identity[2].lower() != target["server_uuid"].lower() or identity[3] != target["database_id"]
                or identity[4] != config["unix_socket"] or Path(identity[5]) != config_dir.parent / "data"
                or identity[6] != "1" or identity[7] != socket.gethostname()):
            fail("临时 MySQL 实例或测试库身份校验失败。")
        yield connection


def delete_sql(ids: list[str]) -> str:
    # A prefix match would also delete e.g. run-id 'a-b' when cleaning 'a'.
    values = ", ".join(map(sql_string, ids))
    tables = [
        "codex_relay_interruptions", "codex_relay_active_progress", "codex_relay_request_live_metrics",
        "codex_relay_cli_requests", "codex_relay_request_stations", "codex_relay_request_egress",
        "codex_relay_request_reasoning", "codex_relay_request_upstreams", "codex_relay_request_costs",
        "codex_relay_request_usage", "codex_relay_billing_metadata", "codex_relay_billing",
        "codex_relay_request_nodes", "codex_relay_request_details", "codex_relay_requests",
    ]
    return "\n".join(
        f"DELETE FROM {table} WHERE request_id IN ({values});" if table != "codex_relay_requests"
        else f"DELETE FROM {table} WHERE id IN ({values});"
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


def build_seed_sql(rows: dict[str, Row], current_node: str, now: datetime) -> str:
    statements = ["START TRANSACTION;", delete_sql(list(rows))]
    other_node = "b" * 32 if current_node != "b" * 32 else "a" * 32
    for request_id, row in rows.items():
        started = now + timedelta(minutes=row.offset_minutes)
        finished = started + timedelta(seconds=row.duration_seconds) if row.duration_seconds is not None else None
        first_byte = started + timedelta(seconds=row.first_byte_seconds) if row.first_byte_seconds is not None else None
        node = current_node if row.suffix != "remote-node" else other_node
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
            "INSERT INTO codex_relay_request_nodes (request_id, node_id) VALUES "
            f"({sql_string(request_id)}, {sql_string(node)});"
        )
        statements.append(
            "INSERT INTO codex_relay_request_details "
            "(request_id, protocol, node, station_name, first_byte_at, input_tokens, output_tokens, total_tokens, cached_tokens, cost_amount, cost_unit) VALUES ("
            + ", ".join([
                sql_string(request_id), sql_string("responses"), sql_string("fixture-host"), sql_string("Fixture Station"),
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
    return "\n".join(statements) + "\n"


def clean(connection: Connection, ids: list[str]) -> None:
    connection.query("START TRANSACTION;\n" + delete_sql(ids) + "\nCOMMIT;\n")


def status(connection: Connection, ids: list[str]) -> None:
    values = ", ".join(map(sql_string, ids))
    result = connection.query(
        "SELECT COUNT(*), COALESCE(SUM(status='running'),0), COALESCE(SUM(status='success'),0), "
        "COALESCE(SUM(status='error'),0), COALESCE(SUM(status='disconnected'),0) "
        f"FROM codex_relay_requests WHERE id IN ({values});"
    ).strip()
    if not re.fullmatch(r"[0-9]+(?:\t[0-9]+){4}", result):
        fail("夹具统计结果格式异常。")
    print(f"fixture requests: {result}")


def lock_name(request_id: str) -> str:
    digest = hashlib.sha256(request_id.encode()).hexdigest()[:40]
    return LOCK_PREFIX + digest


def hold_active(connection: Connection, request_id: str, seconds: int) -> None:
    lock = sql_string(lock_name(request_id))
    if connection.query(f"SELECT GET_LOCK({lock}, 0);") != "1":
        fail("未取得活动请求锁，请检查是否已有相同 run-id 的验收。")
    print(f"保持活动请求锁 {seconds} 秒；在浏览器完成验收后按 Ctrl-C 提前结束。", flush=True)
    try:
        connection.process.wait(timeout=seconds)
        fail("MySQL 会话提前退出，活动请求锁已中断。")
    except (subprocess.TimeoutExpired, KeyboardInterrupt):
        pass
    if connection.query(f"SELECT RELEASE_LOCK({lock});") != "1":
        fail("无法确认活动请求锁已释放。")
    print("已释放活动请求锁。")


def parse_args() -> argparse.Namespace:
    parser = argparse.ArgumentParser(description="构造并清理首页实时/时段统计验收数据。", allow_abbrev=False)
    parser.add_argument("command", choices=["seed", "status", "clean"])
    parser.add_argument("--run-id", default=DEFAULT_RUN_ID, help="数据隔离标识，默认 homepage")
    parser.add_argument("--config-dir", default=os.getenv("RELAYGAUGE_TEST_WORKSPACE"),
                        help="本次 serve 提供的 workspace 目录，也可设置 RELAYGAUGE_TEST_WORKSPACE")
    parser.add_argument("--hold-active", type=int, metavar="SECONDS", help="seed 后保持 running 请求的 MySQL 命名锁")
    args = parser.parse_args()
    if not args.config_dir or not args.config_dir.strip():
        parser.error("必须指定 --config-dir 或设置 RELAYGAUGE_TEST_WORKSPACE。")
    if args.hold_active is not None and (args.command != "seed" or not 1 <= args.hold_active <= 3600):
        parser.error("--hold-active 仅用于 seed，秒数必须在 1 到 3600 之间。")
    return args


def main() -> int:
    args = parse_args()
    run_id = validate_run_id(args.run_id)
    rows = {f"{ID_PREFIX}{run_id}-{i:02d}-{row.suffix}": row for i, row in enumerate(fixture_rows(), 1)}
    with open_connection(Path(args.config_dir).absolute()) as connection:
        if args.command == "clean":
            clean(connection, list(rows))
            print("已清理本组首页验收请求。")
        elif args.command == "status":
            status(connection, list(rows))
        else:
            now = datetime.now(UTC).replace(microsecond=0)
            connection.query(build_seed_sql(rows, connection.node_id, now))
            print(f"已写入 {len(rows)} 条首页验收请求。")
            if args.hold_active:
                running_id = next(request_id for request_id, row in rows.items() if row.status == "running")
                hold_active(connection, running_id, args.hold_active)
    return 0


if __name__ == "__main__":
    try:
        raise SystemExit(main())
    except FixtureError as exc:
        print(f"错误：{exc}", file=sys.stderr)
        raise SystemExit(1)
    except (OSError, ValueError, RuntimeError):
        print("错误：无法读取临时配置或访问本次 MySQL 实例。", file=sys.stderr)
        raise SystemExit(1)
