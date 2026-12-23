"""Persist benchmark stations and run the fixed prompt against their models."""

import json
import logging
import re
import time
from concurrent.futures import ThreadPoolExecutor
from contextlib import contextmanager
from datetime import datetime, timezone
from html.parser import HTMLParser
from urllib.error import HTTPError, URLError
from urllib.parse import urlsplit, urlunsplit
from urllib.request import HTTPRedirectHandler, Request, build_opener

from pymysql.err import OperationalError


PROMPT = (
    "每次独立完成同一道题：创建一个可直接在浏览器中打开的 HTML，用内联 SVG 绘制一只鹈鹕骑自行车的 2D 动画。"
    "打开即播放。构图、造型与运动实现由本次生成决定。\n\n"
    "仅使用当前提示中的信息，从零编写完整 HTML。不要读取任何文件、查找示例、联网、调用其他技能或委派任务。"
    "将所需样式与动画逻辑包含在文件内，不引用外部资源。"
)
REQUEST_TIMEOUT = 180
MAX_RESPONSE_BYTES = 8 * 1024 * 1024
MAX_WORKERS = 4


class GenerationError(Exception):
    """A generation failure with a message safe to expose in public state."""


class NoRedirect(HTTPRedirectHandler):
    def redirect_request(self, req, fp, code, msg, headers, newurl):
        return None


class GeneratedDocument(HTMLParser):
    """Locate a complete HTML document with a closed inline SVG element."""

    # An SVG spelled out as script, text, or an inert template is not a preview.
    _inert_tags = {"template", "title", "textarea", "xmp", "iframe", "noembed", "noframes", "noscript"}

    def __init__(self, source):
        super().__init__(convert_charrefs=False)
        self.source = source
        self.line_offsets = [0, *(match.end() for match in re.finditer("\n", source))]
        self.document = None
        self._doctype = None
        self._start = None
        self._inert = []
        self._svg_depth = 0
        self._has_svg = False

    def _offset(self):
        line, column = self.getpos()
        return self.line_offsets[line - 1] + column

    def handle_decl(self, decl):
        if self._start is None and re.match(r"doctype\s+html(?:\s|$)", decl, re.IGNORECASE):
            self._doctype = self._offset()

    def handle_data(self, data):
        if self._start is None and data.strip():
            self._doctype = None

    def handle_starttag(self, tag, attrs):
        if self.document is not None:
            return
        if tag == "html" and self._start is None:
            self._start = self._offset() if self._doctype is None else self._doctype
        elif self._start is None:
            self._doctype = None
        elif self._inert and self._inert[-1] != "template":
            return
        elif tag in self._inert_tags:
            self._inert.append(tag)
        elif tag == "svg" and not self._inert:
            self._svg_depth += 1

    def handle_endtag(self, tag):
        if self._start is None or self.document is not None:
            return
        if self._inert:
            if tag == self._inert[-1]:
                self._inert.pop()
            return
        if tag == "svg" and self._svg_depth:
            self._svg_depth -= 1
            self._has_svg = self._svg_depth == 0
        elif tag == "html":
            if self._has_svg and not self._svg_depth:
                end = self.source.index(">", self._offset()) + 1
                self.document = self.source[self._start:end]
            self._start = None
            self._doctype = None
            self._svg_depth = 0
            self._has_svg = False


def _chat_endpoint(base_url):
    if any(not (33 <= ord(char) <= 126) or char in "\\?#" for char in base_url):
        raise ValueError("Base URL 必须是有效的 HTTP 或 HTTPS 地址。")
    try:
        parts = urlsplit(base_url)
        port = parts.port
    except ValueError:
        raise ValueError("Base URL 必须是有效的 HTTP 或 HTTPS 地址。") from None
    if parts.scheme not in ("http", "https") or not parts.hostname or parts.username is not None or port == 0:
        raise ValueError("Base URL 必须是有效的 HTTP 或 HTTPS 地址，且不能包含认证信息。")
    path = parts.path.rstrip("/") or "/v1"
    if not path.endswith("/chat/completions"):
        path += "/chat/completions"
    return urlunsplit((parts.scheme, parts.netloc, path, "", ""))


def _required_text(payload, field, label):
    value = payload.get(field)
    if not isinstance(value, str) or not value.strip():
        raise ValueError(f"{label}不能为空。")
    value = value.strip()
    try:
        value.encode("utf-8")
    except UnicodeError:
        raise ValueError(f"{label}含有无效字符。") from None
    return value


def _valid_id(value):
    return type(value) is int and 0 < value <= 2**63 - 1


def _generate(station):
    request = Request(
        _chat_endpoint(station["base_url"]),
        data=json.dumps({"model": station["model"], "messages": [{"role": "user", "content": PROMPT}]}).encode("utf-8"),
        headers={"Authorization": f"Bearer {station['api_key']}", "Content-Type": "application/json"},
        method="POST",
    )
    try:
        with build_opener(NoRedirect()).open(request, timeout=REQUEST_TIMEOUT) as response:
            body = response.read(MAX_RESPONSE_BYTES + 1)
    except HTTPError as exc:
        exc.close()
        if 300 <= exc.code < 400:
            raise GenerationError(f"API 返回重定向（HTTP {exc.code}），请检查 Base URL。") from None
        raise GenerationError(f"API 请求失败（HTTP {exc.code}）。") from None
    except TimeoutError:
        raise GenerationError("等待 API 响应超时。") from None
    except URLError as exc:
        if isinstance(exc.reason, TimeoutError):
            raise GenerationError("连接 API 超时。") from None
        raise GenerationError("无法连接 API，请检查 Base URL 和网络连接。") from None

    if len(body) > MAX_RESPONSE_BYTES:
        raise GenerationError("API 响应超出大小限制。")
    try:
        choice = json.loads(body)["choices"][0]
        content = choice["message"]["content"]
    except (KeyError, IndexError, TypeError, ValueError, RecursionError):
        raise GenerationError("API 响应缺少 Chat Completions 正文。") from None
    if isinstance(content, list):
        content = "".join(
            part["text"]
            for part in content
            if isinstance(part, dict) and part.get("type") == "text" and isinstance(part.get("text"), str)
        )
    if not isinstance(content, str) or not content.strip():
        raise GenerationError("模型返回的正文为空。")

    document = GeneratedDocument(content)
    document.feed(content)
    document.close()
    if document.document is None:
        if choice.get("finish_reason") == "length":
            raise GenerationError("模型达到输出长度限制，返回的 HTML 不完整。")
        raise GenerationError("模型正文里没有包含完整内联 SVG 的 HTML 文档。")
    try:
        document.document.encode("utf-8")
    except UnicodeError:
        raise GenerationError("模型返回的 HTML 含有无效字符。") from None
    return document.document


class Benchmark:
    def __init__(self, create_connection):
        self._create_connection = create_connection
        with self._transaction() as cursor:
            cursor.execute(
                """
                CREATE TABLE IF NOT EXISTS stations (
                    id BIGINT NOT NULL AUTO_INCREMENT PRIMARY KEY,
                    name TEXT NOT NULL,
                    base_url TEXT NOT NULL,
                    model TEXT NOT NULL,
                    api_key TEXT NOT NULL
                ) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4
                """
            )
            cursor.execute(
                """
                CREATE TABLE IF NOT EXISTS runs (
                    id BIGINT NOT NULL AUTO_INCREMENT PRIMARY KEY,
                    station_id BIGINT NOT NULL,
                    station_name TEXT NOT NULL,
                    base_url TEXT NOT NULL,
                    model TEXT NOT NULL,
                    created_at VARCHAR(32) NOT NULL,
                    status ENUM('running', 'success', 'error') NOT NULL,
                    error TEXT,
                    html LONGTEXT
                ) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4
                """
            )
            cursor.execute(
                "UPDATE runs SET status = 'error', error = %s WHERE status = 'running'",
                ("服务重启时任务尚未完成。",),
            )
        self._executor = ThreadPoolExecutor(max_workers=MAX_WORKERS, thread_name_prefix="benchmark")

    def close(self):
        self._executor.shutdown(wait=True, cancel_futures=True)

    @contextmanager
    def _transaction(self):
        connection = self._create_connection()
        try:
            with connection.cursor() as cursor:
                yield cursor
            connection.commit()
        finally:
            # Closing rolls back a transaction that did not reach commit.
            connection.close()

    def state(self):
        with self._transaction() as cursor:
            cursor.execute("SELECT id, name, base_url, model FROM stations ORDER BY id")
            stations = list(cursor.fetchall())
            cursor.execute(
                """
                SELECT id, station_id, station_name, model, created_at, status, error
                FROM runs ORDER BY id DESC
                """
            )
            runs = list(cursor.fetchall())
        return {"stations": stations, "runs": runs, "prompt": PROMPT}

    def save_station(self, payload: dict):
        if not isinstance(payload, dict):
            raise ValueError("站点配置必须是对象。")
        station_id = payload.get("id")
        if station_id is not None and not _valid_id(station_id):
            raise ValueError("站点编号无效。")
        name = _required_text(payload, "name", "站点名称")
        base_url = _required_text(payload, "base_url", "Base URL")
        _chat_endpoint(base_url)
        model = _required_text(payload, "model", "模型")
        api_key = payload.get("api_key", "")
        if not isinstance(api_key, str):
            raise ValueError("API Key 必须是字符串。")
        api_key = api_key.strip()
        if any(not 33 <= ord(char) <= 126 for char in api_key):
            raise ValueError("API Key 含有无效字符。")

        if station_id is None and not api_key:
            raise ValueError("新增站点需要填写 API Key。")
        with self._transaction() as cursor:
            if station_id is None:
                cursor.execute(
                    "INSERT INTO stations (name, base_url, model, api_key) VALUES (%s, %s, %s, %s)",
                    (name, base_url, model, api_key),
                )
                station_id = cursor.lastrowid
            else:
                cursor.execute(
                    """
                    UPDATE stations SET name = %s, base_url = %s, model = %s,
                        api_key = COALESCE(NULLIF(%s, ''), api_key)
                    WHERE id = %s
                    """,
                    (name, base_url, model, api_key, station_id),
                )
                if cursor.rowcount == 0:
                    cursor.execute("SELECT id FROM stations WHERE id = %s", (station_id,))
                    if cursor.fetchone() is None:
                        raise ValueError("指定站点不存在。")
        return {"id": station_id, "name": name, "base_url": base_url, "model": model}

    def start_runs(self, station_ids: list[int]):
        if not isinstance(station_ids, list) or not station_ids or any(not _valid_id(item) for item in station_ids):
            raise ValueError("请选择至少一个有效站点。")
        station_ids = tuple(dict.fromkeys(station_ids))
        created_at = datetime.now(timezone.utc).isoformat(timespec="milliseconds")
        tasks = []
        with self._transaction() as cursor:
            placeholders = ", ".join(["%s"] * len(station_ids))
            cursor.execute(
                f"SELECT id, name, base_url, model, api_key FROM stations WHERE id IN ({placeholders})",
                station_ids,
            )
            stations = {station["id"]: station for station in cursor.fetchall()}
            if len(stations) != len(station_ids):
                raise ValueError("指定站点不存在。")
            for station_id in station_ids:
                station = stations[station_id]
                cursor.execute(
                    """
                    INSERT INTO runs (station_id, station_name, base_url, model, created_at, status)
                    VALUES (%s, %s, %s, %s, %s, 'running')
                    """,
                    (station_id, station["name"], station["base_url"], station["model"], created_at),
                )
                tasks.append((cursor.lastrowid, station))

        for run_id, station in tasks:
            self._executor.submit(self._complete_run, run_id, station)
        return [run_id for run_id, _ in tasks]

    def _complete_run(self, run_id, station):
        html = None
        error = None
        try:
            html = _generate(station)
        except GenerationError as exc:
            error = str(exc)
        except Exception:
            error = "生成失败，请检查 API 站点和模型配置。"

        for delay in (0, 1, 2):
            if delay:
                time.sleep(delay)
            try:
                with self._transaction() as cursor:
                    cursor.execute(
                        "UPDATE runs SET status = %s, error = %s, html = %s WHERE id = %s AND status = 'running'",
                        ("error" if error else "success", error, html, run_id),
                    )
                return
            except (OperationalError, OSError):
                continue
        logging.error("保存运行结果失败，任务编号 %d。", run_id)

    def preview(self, run_id: int):
        if not _valid_id(run_id):
            raise KeyError(run_id)
        with self._transaction() as cursor:
            cursor.execute("SELECT html FROM runs WHERE id = %s AND status = 'success'", (run_id,))
            row = cursor.fetchone()
        if row is None:
            raise KeyError(run_id)
        return row["html"]
