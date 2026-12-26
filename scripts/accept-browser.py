"""Run inside the disposable local acceptance workspace."""
import io
import os
import sys
import zipfile
from collections import Counter
from datetime import datetime, timedelta, timezone
from importlib.metadata import version
from pathlib import Path
from tempfile import TemporaryDirectory
from urllib.parse import urlsplit

from playwright.sync_api import sync_playwright

BASE = "http://127.0.0.1:" + str(int(os.environ["RELAYGAUGE_TEST_PORT"])) + "/"
SITE = "https://www.999555999.com/"
CONFIG = Path(os.environ["RELAYGAUGE_TEST_WORKSPACE"])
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


def check_fingerprint(context, width):
    page = context.new_page()
    page.set_default_timeout(5000)
    page.set_viewport_size({"width": width, "height": 800})
    group = dict(id=9, name="旁证组", model="gpt-5-mini", multiplier=1)
    works = [dict(id=number, station_id=7, station_name="验收站", group_id=9, group_name=group["name"],
                  status="success", model=model, created_at=f"2026-01-01T00:00:0{number}Z")
             for number, model in [(8, group["model"]), (7, "gpt-5-nano")]]
    works.extend(dict(works[0], id=i, judgment="pass", created_at=f"2026-01-01T00:00:0{i}Z")
                 for i in range(6, 0, -1))
    reads = Counter()
    history = []
    submitted = []
    judgments = []
    held = []
    delay = False

    def complete(record, leader):
        ranking = [dict(id=name, score=5-index, rank=index+1, probability=probability)
                   for index, (name, probability) in enumerate([(leader, .4), ("beta", .3), ("gamma", .2), (group["model"], .1)])]
        questions = [dict(number=index+1, completed=True, sent=True, status="completed", parsed=count,
                          minimum_count=minimum, expected_count=expected, input_tokens=100, cached_tokens=0,
                          output_tokens=30, total_tokens=130, estimate_usd="0.001", duration_ms=400)
                     for index, (count, minimum, expected) in enumerate([(296, 163, 296), (310, 172, 311), (327, 180, 327)])]
        record.update(status="success", result=dict(questions=questions, estimate_usd="0.003", ranking=ranking,
                      requested_rank=4, requested_match="exact", candidate_count=4, calibration="calibrated"))

    def fixture(route):
        request = route.request
        path = request.url[len(BASE):]
        reads[path] += 1
        if path == "api/state":
            return route.abort()
        if path == "api/workbench/config":
            return route.fulfill(json=dict(config=1, stations=[dict(id=7, name="验收站", groups=[group])], prompt="合成题"))
        if path == "api/workbench/changes":
            return route.fulfill(json=dict(config=1, works=1, reviews=len(judgments), runs=[], revision=0))
        if path == "api/workbench/events":
            return route.fulfill(content_type="text/event-stream", body="event: ready\ndata: 0\n\n")
        if path == "api/workbench/filter":
            return route.fulfill(json=dict(models=[], failed=[], archived=[]))
        if path.startswith("api/workbench/summary?"):
            return route.fulfill(json=dict(runs=works[:1], groups=[], detection_conclusions=[]))
        if path.startswith("api/workbench/history?"):
            if "cursor=" in path:
                return route.fulfill(json=dict(runs=works[4:], cursor=""))
            return route.fulfill(json=dict(runs=works[:4], cursor="older"))
        if path.startswith("api/workbench/review?id="):
            index = next(i for i, work in enumerate(works) if work["id"] == int(path.split("=")[1]))
            return route.fulfill(json=dict(current=works[index], previous=works[index-1] if index else None,
                                           next=works[index+1] if index+1 < len(works) else None,
                                           pending=next((w for w in works[index+1:] if not w.get("judgment")), None)))
        if path.startswith("api/group-rankings?"):
            return route.fulfill(json=dict(groups=[], models=[]))
        if path.endswith("/preview"):
            return route.fulfill(content_type="text/html", body="<p>作品</p>")
        if path.endswith("/judgment"):
            work = next(item for item in works if item["id"] == int(path.split("/")[2]))
            work.update(judgment=request.post_data_json["judgment"])
            judgments.append((work["id"], work["judgment"]))
            return route.fulfill(json=work)
        if path.startswith("api/model-fingerprint/status?work_id="):
            return route.fulfill(json=dict(enabled=True, current_route=dict(mode="direct", node_name="current")))
        if path == "api/model-fingerprint/runs":
            data = request.post_data_json
            assert data["work_id"] == 8
            submitted.append(data["submission_id"])
            number = 41 + len(history)
            history.append(dict(id=number, work_id=8, model=group["model"], status="running",
                                package_version=f"fixture-{number}", source_route=dict(mode="direct"),
                                sampling_route=dict(mode="proxy", name="sample"), parameters=dict(protocol="responses",
                                reasoning_effort="low", store=False, stream=True, max_output_tokens=4096, question_set_sha256="a"*64)))
            return route.fulfill(status=202, json=dict(id=number))
        if path == "api/model-fingerprint/runs/41/cancel":
            assert request.post_data_json["work_id"] == 8
            history[-1].update(status="error", error="模型指纹运行已取消。")
            return route.fulfill(status=202, json=dict(id=41))
        if path.startswith("api/model-fingerprint/runs?work_id="):
            if delay and path.endswith("=8"):
                held.append(route)
                return
            return route.fulfill(json=history if path.endswith("=8") else [])
        return route.fallback()

    page.route(BASE + "api/**", fixture)
    find = page.locator
    details = find("#preview-fingerprint-details")
    summary = details.locator("summary").first
    result = find("#preview-fingerprint-result")
    start = find("#preview-fingerprint-start")
    choices = find("#preview-fingerprint-history button")

    def opened(model):
        find("#preview-title").filter(has_text=model).wait_for()
        assert not details.evaluate("node => node.open")

    page.goto(BASE)
    if width <= 760:
        find("#menu").click()
    find('[data-page="groups"]').click()
    if width == 1366:
        toggle = find(".history-toggle").first
        cards = find(".history-card")
        path = "api/workbench/history?group_id=9"
        find(".history-latest-open").first.wait_for()
        assert not reads[path]
        toggle.click()
        cards.nth(3).wait_for()
        assert cards.count() == 4
        toggle.click()
        toggle.click()
        cards.nth(3).wait_for()
        assert reads[path] == 1
        page.get_by_role("button", name="显示更早记录").click()
        cards.nth(7).wait_for()
        assert reads[path + "&cursor=older"] == 1
        toggle.click()
        with page.expect_request(BASE + "api/workbench/config"):
            find("#history-refresh").click()
    find(".history-latest-open").first.click()
    opened(group["model"])
    summary.click()
    assert "最多 3 次额外请求" in details.inner_text() and "费用" in details.inner_text()
    find("#preview-fingerprint-route").filter(has_text="直连 · 节点 current").wait_for()
    find("#preview-next").click()
    opened("gpt-5-nano")
    find("#preview-previous").click()
    opened(group["model"])
    summary.click()
    if width == 1366:
        find("#preview-pass").click()
        opened("gpt-5-nano")
        find("#preview-fail").click()
        find('#preview-fail[aria-pressed="true"]').wait_for()
        assert judgments == [(8, "pass"), (7, "fail")] and not submitted
        works[0].pop("judgment")
        works[1].pop("judgment")
        judgments.clear()
        page.reload()
        find('[data-page="groups"]').click()
        find(".history-latest-open").first.click()
        opened(group["model"])
        summary.click()
    assert not submitted
    start.click()
    find("#preview-fingerprint-cancel").click()
    result.get_by_text("模型指纹运行已取消。").wait_for()
    assert start.inner_text() == "再次发起旁证"
    start.click()
    choices.nth(1).wait_for()
    delay = True
    with page.expect_request(BASE + "api/model-fingerprint/runs?work_id=8"):
        page.evaluate("document.dispatchEvent(new Event('visibilitychange'))")
    find("#preview-pass").click()
    opened("gpt-5-nano")
    assert held
    delay = False
    complete(history[-1], "alpha")
    find("#preview-fail").focus()
    for pending in held:
        pending.fulfill(json=history)
    page.evaluate("new Promise(resolve => requestAnimationFrame(() => requestAnimationFrame(resolve)))")
    opened("gpt-5-nano")
    assert judgments == [(8, "pass")] and find("#preview-fail").evaluate("node => node === document.activeElement")
    assert "待判断" in find("#preview-judgment").inner_text()
    find("#preview-previous").click()
    opened(group["model"])
    summary.click()
    result.get_by_text("第 1 名 · alpha", exact=True).wait_for()
    start.click()
    choices.nth(2).wait_for()
    complete(history[-1], "delta")
    page.evaluate("document.dispatchEvent(new Event('visibilitychange'))")
    result.get_by_text("第 1 名 · delta", exact=True).wait_for()
    assert "alpha" in choices.nth(1).inner_text() and "delta" in choices.nth(2).inner_text()
    choices.nth(1).click()
    assert "alpha" in result.inner_text() and "fixture-42" in result.inner_text()
    assert "第 4 名" in result.inner_text() and "%" not in result.inner_text()
    warning = find(".preview-fingerprint-warning")
    assert "原作品来源" in warning.inner_text()
    assert warning.bounding_box()["y"] < result.locator("strong").first.bounding_box()["y"]
    result.locator("summary").click()
    assert "40.00%" in result.inner_text() and "0.003 USD" in result.inner_text()
    assert find("#preview-dialog").evaluate("node => node.scrollWidth <= node.clientWidth")
    assert len(set(submitted)) == len(submitted) == 3 and judgments == [(8, "pass")]
    assert not reads["api/state"]
    page.close()
    print(f"模型指纹旁证模拟 API 评审通过：{width}px")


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
            "type": "relaygauge-browser-relay", "action": action, "site_id": "neko",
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
    for viewport in (1366, 390, 320):
        check_fingerprint(context, viewport)
    chromium_version = context.browser.version
    context.close()
    print("工作台、正式 ZIP、模拟分组读取、任务内去重、503 重试和 429 冷却通过")
print("browser_passed workspace", chromium_version, version("playwright"))
