"""工单与交付检查共用的只读 gh 模拟环境。"""

import json
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest


FAKE_GH = '''
import json
from pathlib import Path
import sys

args = sys.argv[1:]
prefix = ["api", "-X", "GET", "-H", "Accept: application/vnd.github.full+json"]
data = json.loads(Path(__file__).with_name("fixtures.json").read_text())
if args[:5] != prefix or len(args) < 6 or args[5] not in data:
    Path(__file__).with_name("unexpected").touch()
    sys.exit(1)
endpoint = args[5]
options = ["--paginate", "--slurp"] if "per_page=100" in endpoint else []
if args[6:] != options:
    Path(__file__).with_name("unexpected").touch()
    sys.exit(1)
response = data[endpoint]
if isinstance(response, dict) and "sequence" in response:
    sequence = response["sequence"]
    response = sequence[0]
    if len(sequence) > 1:
        sequence.pop(0)
        Path(__file__).with_name("fixtures.json").write_text(json.dumps(data))
if response == "denied":
    print("private-response")
    sys.exit("gh: private-diagnostic (HTTP 403)")
if response == "network":
    sys.exit("Get private-url: dial tcp: i/o timeout")
if response == "truncated":
    print("[[")
    sys.exit(0)
print(json.dumps(response))
'''


CONTROLLED_TIME = '''
import runpy, subprocess, sys, time, types
now = 0
def advance(seconds):
    global now
    now += seconds
clock = types.ModuleType("time")
clock.__dict__.update(vars(time))
clock.monotonic = lambda: now
clock.sleep = advance
sys.modules["time"] = clock
sys.argv.pop(0)
runpy.run_path(sys.argv[0], run_name="__main__")
'''


class GitHubFixture(unittest.TestCase):
    def setUp(self):
        workspace = tempfile.TemporaryDirectory()
        self.addCleanup(workspace.cleanup)
        self.root = Path(workspace.name)
        gh = self.root / "gh"
        gh.write_text(f"#!{sys.executable} -I\n" + FAKE_GH)
        gh.chmod(0o700)

    def prepare_gh(self, data):
        (self.root / "fixtures.json").write_text(json.dumps(data))
        return {"HOME": str(self.root), "PATH": str(self.root)}

    def run_check(self, expected, env, script, *args, controlled_time=False):
        clock = ["-c", CONTROLLED_TIME] if controlled_time else []
        result = subprocess.run([sys.executable, "-I", "-B", *clock, script, *args], cwd=self.root, env=env,
                                capture_output=True, text=True, timeout=10)
        report = result.stdout + result.stderr
        self.stdout, self.stderr = result.stdout, result.stderr
        self.assertFalse((self.root / "unexpected").exists(), report)
        self.assertNotIn("Traceback", report)
        self.assertNotIn("private-", report)
        self.assertEqual(result.returncode, expected, report)
        return report
