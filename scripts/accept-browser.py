"""Run inside the disposable local acceptance workspace."""
import io
import os
import sys
import zipfile
from collections import Counter
from datetime import datetime, timedelta, timezone
from pathlib import Path
from tempfile import TemporaryDirectory
from urllib.parse import urlsplit

from playwright.sync_api import sync_playwright

BASE = "http://127.0.0.1:" + str(int(os.environ["MODELCHECK_TEST_PORT"])) + "/"
SITE = "https://www.999555999.com/"
CONFIG = Path(os.environ["MODELCHECK_TEST_WORKSPACE"])
calls = Counter()
blocked = False


def intercept(route):
    url = route.request.url
    if url.startswith(BASE):
        return route.continue_()
    if not url.startswith(SITE) or route.request.method != "GET":
        return route.abort()
    if url == SITE + "keys":
        return route.fulfill(content_type="text/html", body='<html><body id="fixture">Fixture</body></html>')
    path = urlsplit(url).path
    data = {
        "/api/v1/user/aff": {"aff_code": "fixture", "user_id": 42},
        "/api/v1/groups/available": [
            {"platform": "openai", "id": 13, "name": "Text", "rate_multiplier": 1},
            {"platform": "openai", "id": 14, "name": "GPT Image", "rate_multiplier": 1},
            {"id": 15, "name": "Video"},
            {"platform": "gemini", "id": 16, "name": "GPT Other"},
        ],
        "/api/v1/groups/rates": {},
        "/api/v1/settings/public": {"site_name": "Fixture"},
        "/api/v1/keys": {"items": [], "total": 0, "page": 1, "pages": 1, "page_size": 100},
    }
    if path not in data:
        return route.abort()
    calls[path] += 1
    if blocked:
        return route.fulfill(status=429, headers={"Retry-After": "180"}, body="")
    if path == "/api/v1/groups/available" and calls[path] == 1:
        return route.fulfill(status=503, headers={"Retry-After": "0"}, body="")
    return route.fulfill(json={"code": 0, "data": data[path]})


def check_request_stalls(context):
    page = context.new_page()
    page.clock.set_fixed_time("2026-12-21T12:00:00Z")
    page.add_init_script("""{
        const NativeSource = window.EventSource;
        window.EventSource = class extends EventTarget {
            constructor(url) {
                super();
                if (!url.startsWith('/api/codex/active-requests/events')) return new NativeSource(url);
                window.activeStream = this;
            }
            close() { if (window.activeStream === this) delete window.activeStream; }
        };
    }""")
    page.goto(BASE)
    page.wait_for_function("!!window.activeStream")
    row = page.locator(".relay-overview-active-table tbody tr")
    start = datetime(2026, 12, 21, 11, 59, tzinfo=timezone.utc)
    item = dict(id="fixture", status="running", model="gpt-5", protocol="responses",
                started_at=start.isoformat(), received_bytes=0)

    def emit(event, data):
        page.evaluate("""([type, data]) => window.activeStream.dispatchEvent(
            new MessageEvent(type, {data: JSON.stringify(data)}))""", [event, data])
        assert row.is_visible()

    yellow, red = "rgb(255, 251, 235)", "rgb(254, 242, 242)"

    def check(seconds, color):
        assert row.locator(".relay-active-elapsed").inner_text() == f"{seconds:.1f} 秒"
        if color:
            assert row.evaluate("el => getComputedStyle(el).backgroundColor") == color
        else:
            assert row.get_attribute("data-stall") is None

    # Total elapsed, time since last output (None before first byte), row color, color after fresh output.
    for seconds, silence, color, after_output in [
        (5.0, None, None, None), (5.1, None, yellow, None),
        (10.0, None, yellow, None), (10.1, None, red, None),
        (30.0, 5.0, None, None), (30.1, 0.1, yellow, yellow),
        (40.0, 10.0, yellow, yellow), (40.1, 10.1, red, yellow),
        (60.0, 0, yellow, yellow), (60.1, 0.1, red, red),
    ]:
        now = start + timedelta(seconds=seconds)
        request = item.copy()
        if silence is not None:
            request.update(received_bytes=100, last_output_at=(now - timedelta(seconds=silence)).isoformat())
        emit("snapshot", dict(as_of=now.isoformat(), requests=[request]))
        check(seconds, color)
        emit("upsert", dict(request, received_bytes=200, last_output_at=now.isoformat()))
        check(seconds, after_output)
    page.close()
    print("正在请求的已用时间与最近输出阈值、边界、黄红底色和收到输出后重新分级通过")


with TemporaryDirectory() as tmp, sync_playwright() as pw:
    api = pw.request.new_context(base_url=BASE)
    password = (CONFIG / "access-password").read_text().strip()
    assert api.post("api/login", data={"password": password}, max_redirects=0).ok
    state = api.get("api/state").json()
    assert len(state["stations"] or []) == int(sys.argv[1].split("=")[1])
    extension = Path(tmp) / "extension"
    with zipfile.ZipFile(io.BytesIO(api.get("browser-extension.zip").body())) as archive:
        assert "request-control.js" in archive.namelist()
        assert "access-points.js" not in archive.namelist()
        archive.extractall(extension)
    context = pw.chromium.launch_persistent_context(
        Path(tmp) / "profile", channel="chromium", headless=True,
        args=[f"--disable-extensions-except={extension}", f"--load-extension={extension}",
              "--no-proxy-server", "--host-resolver-rules=MAP * ~NOTFOUND, EXCLUDE 127.0.0.1"],
    )
    context.route("**/*", intercept)
    context.add_init_script("""if (location.origin === 'https://www.999555999.com')
        localStorage.setItem('auth_token', 'fixture')""")
    context.add_cookies(api.storage_state()["cookies"])
    page = context.new_page()
    page.goto(BASE)
    page.bring_to_front()
    assert page.url == BASE

    def send(action, **extra):
        return page.evaluate("""payload => chrome.runtime.sendMessage(
          'edeohaoiifolceckohblbpaacjehfjaa', payload)""", {
            "type": "modelcheck-browser-relay", "action": action, "site_id": "neko",
            "origin": SITE.rstrip("/"), **extra,
        })

    assert send("hello")["rate_limit_recovery"]
    with context.expect_page() as opened:
        result = send("open")
        assert result.get("ok"), result.get("code")
        session = result["session"]
    site = opened.value
    # tabs.create may navigate before Playwright attaches. Chromium cannot
    # resolve external hosts; replay only the expected navigation under route().
    if site.url.startswith("chrome-error:"):
        cdp = context.new_cdp_session(site)
        frame = cdp.send("Page.getFrameTree")["frameTree"]["frame"]
        cdp.detach()
        assert frame.get("unreachableUrl") == SITE + "keys", "扩展未打开预期的模拟站点页面"
        site.goto(SITE + "keys")
    site.locator("body#fixture").wait_for()
    assert site.url == SITE + "keys"
    for refresh in (True, False):
        result = send("list", session=session, refresh_groups=refresh)
        assert result["ok"], result.get("code")
        assert [group["id"] for group in result["groups"]] == ["Text", "GPT Image", "Video"]
        assert result["groups"][2]["multiplier"] is None
    assert calls["/api/v1/user/aff"] == 2 and calls["/api/v1/groups/available"] == 2
    assert sum(calls.values()) == 7, calls
    blocked = True
    limited = send("list", session=session)
    assert limited["code"] == "site_rate_limited" and limited["retry_until"] > 0
    assert send("list", session=session)["retry_until"] == limited["retry_until"]
    assert send("model_start", session=session)["retry_until"] == limited["retry_until"]
    assert sum(calls.values()) == 8, calls
    assert send("close", session=session)["ok"]
    check_request_stalls(context)
    context.close()
    print("工作台、正式 ZIP、模拟分组读取、任务内去重、503 重试和 429 冷却通过")
