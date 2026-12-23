"""通过本地 MySQL 连接或 OpenSSH 转发访问专用数据库。"""
import json
import os
from pathlib import Path
import subprocess
import tempfile
import threading
import time

import pymysql
from pymysql.cursors import DictCursor


class Database:
    def __init__(self, config_path):
        self.config = json.loads(config_path.read_text())
        self.guard = threading.Lock()
        self.tunnel = None
        runtime_dir = os.environ.get("XDG_RUNTIME_DIR")
        self.temp = tempfile.TemporaryDirectory(prefix="pelican-mysql-", dir=runtime_dir or None)
        self.socket = Path(self.temp.name) / "mysql.sock"

    def __enter__(self):
        return self

    def __exit__(self, *_):
        with self.guard:
            if self.tunnel is not None and self.tunnel.poll() is None:
                self.tunnel.terminate()
                self.tunnel.wait()
            self.temp.cleanup()

    def forwarded_socket(self):
        with self.guard:
            if self.tunnel is not None and self.tunnel.poll() is None:
                return str(self.socket)
            self.socket.unlink(missing_ok=True)
            self.tunnel = subprocess.Popen([
                "ssh", "-NT", "-o", "BatchMode=yes", "-o", "ConnectTimeout=8",
                "-o", "ExitOnForwardFailure=yes", "-o", "ServerAliveInterval=15",
                "-o", "ServerAliveCountMax=2", "-L",
                f"{self.socket}:{self.config['remote_socket']}", "--", self.config["ssh_host"],
            ], stdin=subprocess.DEVNULL)
            for _ in range(200):
                if self.tunnel.poll() is not None:
                    raise ConnectionError("无法建立到数据库的 SSH 转发。")
                if self.socket.exists():
                    return str(self.socket)
                time.sleep(0.05)
            self.tunnel.terminate()
            self.tunnel.wait()
            raise ConnectionError("等待数据库 SSH 转发超时。")

    def connect(self):
        c = self.config
        if c.get("ssh_host"):
            destination = {"unix_socket": self.forwarded_socket()}
        elif c.get("unix_socket"):
            destination = {"unix_socket": c["unix_socket"]}
        else:
            destination = {"host": c.get("host", "127.0.0.1"), "port": c.get("port", 3306)}
        return pymysql.connect(**destination, user=c["user"], password=c["password"],
                               database=c["database"], charset="utf8mb4", autocommit=False,
                               cursorclass=DictCursor, connect_timeout=8, read_timeout=20, write_timeout=20)
