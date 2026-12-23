"""鹈鹕对比台的访问控制、静态页面和 HTTP 接口。"""
import argparse
from collections import deque
from contextlib import contextmanager
from datetime import timedelta
import fcntl
import hashlib
import hmac
from http.cookies import CookieError, SimpleCookie
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import json
import os
from pathlib import Path
import re
import secrets
import signal
import threading
import time
from urllib.parse import urlsplit

from benchmark import Benchmark
from mysql_store import Database
from pymysql import MySQLError

ROOT = Path(__file__).resolve().parent
ASSETS = ROOT / "web"
SESSION_SECONDS = int(timedelta(hours=12).total_seconds())
COOKIE = "pelican_session"
SITE_POLICY = ("default-src 'none'; script-src 'self'; style-src 'self'; "
               "img-src 'self' data:; connect-src 'self'; frame-src 'self'; "
               "base-uri 'none'; form-action 'self'; frame-ancestors 'none'")
PREVIEW_POLICY = ("sandbox allow-scripts; default-src 'none'; script-src 'unsafe-inline'; "
                  "style-src 'unsafe-inline'; img-src data: blob:; font-src data:; media-src data: blob:; "
                  "base-uri 'none'; form-action 'none'; frame-ancestors 'self'")

class Login:
    def __init__(self, password):
        self.password_hash = self.digest(password)
        self.sessions = {}
        self.attempts = deque()
        self.lock = threading.Lock()

    @staticmethod
    def digest(value):
        return hashlib.sha256(value.encode("utf-8")).digest()

    def authenticate(self, address, password):
        now = time.monotonic()
        with self.lock:
            while self.attempts and self.attempts[0][0] <= now - 300:
                self.attempts.popleft()
            if sum(client == address for _, client in self.attempts) >= 10:
                raise OverflowError
            if not hmac.compare_digest(self.digest(password), self.password_hash):
                self.attempts.append((now, address))
                return None
            self.sessions = {k: expiry for k, expiry in self.sessions.items() if expiry > now}
            token = secrets.token_urlsafe(32)
            self.sessions[token] = now + SESSION_SECONDS
            return token

    def active(self, token):
        with self.lock:
            return self.sessions.get(token, 0) > time.monotonic()

    def logout(self, token):
        with self.lock:
            self.sessions.pop(token, None)


class Handler(BaseHTTPRequestHandler):
    server_version = "Pelican"
    sys_version = ""

    def send(self, status, body=b"", mime="text/plain; charset=utf-8", headers=None, policy=SITE_POLICY):
        self.send_response(status)
        self.send_header("Content-Type", mime)
        self.send_header("Content-Length", str(len(body)))
        self.send_header("Cache-Control", "no-store")
        self.send_header("X-Content-Type-Options", "nosniff")
        self.send_header("Referrer-Policy", "no-referrer")
        self.send_header("Content-Security-Policy", policy)
        for key, value in (headers or {}).items():
            self.send_header(key, value)
        self.end_headers()
        if body:
            self.wfile.write(body)

    def json(self, status, data, headers=None):
        self.send(status, json.dumps(data, ensure_ascii=False).encode(), "application/json; charset=utf-8", headers)

    def asset(self, name, mime):
        self.send(200, (ASSETS / name).read_bytes(), mime + "; charset=utf-8")

    def token(self):
        jar = SimpleCookie()
        try:
            jar.load(self.headers.get("Cookie", ""))
        except CookieError:
            return ""
        return jar[COOKIE].value if COOKIE in jar else ""

    def require_login(self):
        if self.server.login.active(self.token()):
            return True
        self.json(401, {"error": "请先输入访问密码。"})
        return False

    def cookie(self, token, age):
        secure = "; Secure" if self.server.secure_cookie else ""
        return f"{COOKIE}={token}; Path=/; HttpOnly; SameSite=Strict; Max-Age={age}{secure}"

    def do_GET(self):
        try:
            self.handle_get()
        except (MySQLError, ConnectionError, TimeoutError):
            self.json(503, {"error": "暂时无法连接数据库，请稍后重试。"})

    def handle_get(self):
        path = self.path.partition("?")[0]
        if path in ("/", "/login"):
            active = self.server.login.active(self.token())
            if active == (path == "/"):
                self.asset("index.html" if active else "login.html", "text/html")
            else:
                self.send(303, headers={"Location": "/" if active else "/login"})
            return
        if path in ("/login.css", "/login.js"):
            self.asset(path[1:], "text/css" if path.endswith(".css") else "text/javascript")
            return
        if not self.require_login():
            return
        if path in ("/app.css", "/app.js"):
            self.asset(path[1:], "text/css" if path.endswith(".css") else "text/javascript")
        elif path == "/api/state":
            self.json(200, self.server.benchmark.state())
        elif match := re.fullmatch(r"/api/runs/([0-9]{1,18})/preview", path):
            try:
                html = self.server.benchmark.preview(int(match[1]))
                self.send(200, html.encode(), "text/html; charset=utf-8", policy=PREVIEW_POLICY)
            except KeyError:
                self.json(404, {"error": "作品尚未生成或不存在。"})
        else:
            self.json(404, {"error": "页面不存在。"})

    def do_POST(self):
        path = self.path.partition("?")[0]
        if path != "/api/login" and not self.require_login():
            return
        try:
            origin = self.headers.get("Origin")
            if origin and urlsplit(origin).netloc != self.headers.get("Host"):
                self.json(403, {"error": "请从本站页面提交。"})
                return
            if self.headers.get_content_type() != "application/json":
                self.json(415, {"error": "请求需要使用 JSON 格式。"})
                return
            length = int(self.headers.get("Content-Length", 0))
            if not 0 < length <= 65536:
                self.json(413, {"error": "请求大小超出范围或为空。"})
                return
            try:
                data = json.loads(self.rfile.read(length))
            except (ValueError, RecursionError):
                raise ValueError("无法读取 JSON 请求。") from None
            if not isinstance(data, dict):
                raise ValueError("请求格式有误。")
            if path == "/api/login":
                password = data.get("password")
                if not isinstance(password, str):
                    raise ValueError("请输入访问密码。")
                token = self.server.login.authenticate(self.client_address[0], password)
                if token:
                    self.json(200, {"ok": True}, {"Set-Cookie": self.cookie(token, SESSION_SECONDS)})
                else:
                    self.json(401, {"error": "访问密码有误，请重新输入。"})
            elif path == "/api/logout":
                self.server.login.logout(self.token())
                self.json(200, {"ok": True}, {"Set-Cookie": self.cookie("", 0)})
            elif path == "/api/stations":
                self.json(200, self.server.benchmark.save_station(data))
            elif path == "/api/runs":
                ids = self.server.benchmark.start_runs(data.get("station_ids"))
                self.json(202, {"ids": ids})
            else:
                self.json(404, {"error": "接口不存在。"})
        except (MySQLError, ConnectionError, TimeoutError):
            self.json(503, {"error": "暂时无法连接数据库，请稍后重试。"})
        except OverflowError:
            self.json(429, {"error": "尝试次数过多，请在五分钟后重试。"}, {"Retry-After": "300"})
        except ValueError as exc:
            self.json(400, {"error": str(exc)})


@contextmanager
def data_lock(directory):
    directory.mkdir(mode=0o700, parents=True, exist_ok=True)
    with (directory / "server.lock").open("a") as lock:
        try:
            fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
        except BlockingIOError:
            raise SystemExit("已有进程正在使用此数据目录。") from None
        yield


def load_password(directory):
    password = os.environ.get("PELICAN_PASSWORD")
    if password is not None:
        if not password.strip():
            raise SystemExit("PELICAN_PASSWORD 不能为空。")
        return password
    path = directory / "access-password"
    if not path.exists():
        with path.open("x") as target:
            target.write(secrets.token_urlsafe(18) + "\n")
    password = path.read_text().strip()
    if not password:
        raise SystemExit("访问密码文件为空，请设置 PELICAN_PASSWORD。")
    print(f"访问密码文件：{path}", flush=True)
    return password


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--host", default="127.0.0.1")
    parser.add_argument("--port", type=int, default=8769)
    parser.add_argument("--data-dir", type=Path, default=ROOT / ".pelican")
    parser.add_argument("--secure-cookie", action="store_true", help="在 HTTPS 反向代理后启用 Secure Cookie")
    args = parser.parse_args()
    os.umask(0o077)
    directory = args.data_dir.resolve()
    config_path = directory / "mysql.json"
    if not config_path.is_file():
        raise SystemExit(f"缺少 MySQL 配置文件：{config_path}，请参阅 README.md。")
    with data_lock(directory), Database(config_path) as database, ThreadingHTTPServer((args.host, args.port), Handler) as server:
        server.secure_cookie = args.secure_cookie
        server.login = Login(load_password(directory))
        server.benchmark = Benchmark(database.connect)
        print(f"鹈鹕对比台已启动：http://{args.host}:{server.server_port}", flush=True)
        signal.signal(signal.SIGTERM, signal.default_int_handler)
        try:
            server.serve_forever()
        except KeyboardInterrupt:
            pass
        finally:
            server.benchmark.close()


if __name__ == "__main__":
    main()
