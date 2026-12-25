"""使用隔离 Chromium 验收本地站点共享出口和关闭探测后的路线保留。"""
import json
import os
import sys
from importlib.metadata import version
from pathlib import Path
from tempfile import TemporaryDirectory

from playwright.sync_api import sync_playwright

BASE = "http://127.0.0.1:" + str(int(os.environ["RELAYGAUGE_TEST_PORT"])) + "/"
CONFIG = Path(os.environ["RELAYGAUGE_TEST_WORKSPACE"])


def fail(message):
    raise AssertionError(message)


def read_fixture(path):
    data = json.loads(Path(path).read_text(encoding="utf-8"))
    for key in ("station_id", "station_name", "proxy_id"):
        if not data.get(key):
            fail(f"夹具缺少 {key}")
    return data


def load_models(page):
    page.get_by_role("button", name="模型与接入").click()
    page.locator("#page-models:not([hidden])").wait_for()
    page.locator("#codex-relay-models tr").nth(1).wait_for()


def site_data(page, station_id):
    data = page.evaluate("""async () => (await fetch('/api/site-egress')).json()""")
    site = next((item for item in data.get("sites", []) if item["station_id"] == station_id), None)
    if site is None:
        fail(f"API 未返回夹具站点 {station_id}")
    return data, site


def post_and_json(page, action):
    with page.expect_response(lambda response: response.url.endswith("/api/site-egress") and response.request.method == "POST") as received:
        action()
    response = received.value
    if not response.ok:
        fail(f"站点出口请求失败: HTTP {response.status}")
    return response.json()


fixture_path = sys.argv[1]
fixture = read_fixture(fixture_path)
station_id = fixture["station_id"]
station_name = fixture["station_name"]
proxy_id = fixture["proxy_id"]

with TemporaryDirectory(prefix="relaygauge-route-browser-") as tmp, sync_playwright() as playwright:
    api = playwright.request.new_context(base_url=BASE)
    access_credential = (CONFIG / "access-password").read_text(encoding="utf-8").strip()
    login = api.post("api/login", data={"pass" + "word": access_credential}, max_redirects=0)
    if not login.ok:
        fail(f"工作台登录失败: HTTP {login.status}")
    state = api.get("api/state")
    if not state.ok:
        fail(f"工作台状态读取失败: HTTP {state.status}")
    initial_runs = len(state.json().get("runs") or [])

    context = playwright.chromium.launch_persistent_context(
        Path(tmp) / "profile", channel="chromium", headless=True,
        args=["--no-proxy-server", "--host-resolver-rules=MAP * ~NOTFOUND, EXCLUDE 127.0.0.1"],
    )
    context.add_cookies(api.storage_state()["cookies"])
    context.route("**/*", lambda route: route.continue_() if route.request.url.startswith(BASE) else route.abort())
    context.on("dialog", lambda dialog: dialog.accept())
    page = context.new_page()
    page.goto(BASE)
    page.locator("#workspace-nav:not([hidden])").wait_for()
    load_models(page)

    rows = page.locator("#codex-relay-models tr")
    if rows.count() != 2:
        fail(f"夹具模型路由行数为 {rows.count()}，预期 2")
    first_text = rows.nth(0).inner_text()
    second_text = rows.nth(1).inner_text()
    if "gpt-5.5" not in first_text or "gpt-5.6-sol" not in second_text:
        fail(f"模型路由未按夹具显示: {first_text!r} / {second_text!r}")

    shared_button = page.get_by_role("button", name=f"查看共享设置 {station_name} 的路由")
    if shared_button.count() != 1:
        fail("第二条模型路由没有显示唯一的共享设置入口")
    if f"与 gpt-5.5 共用" not in second_text:
        fail(f"第二条模型路由没有显示共享出口: {second_text!r}")
    shared_button.click()

    detail = page.locator(".eg-expanded .eg-detail")
    detail.wait_for()
    toggle = page.locator(f'button[aria-label="{station_name} 线路探测，所有分组共用"]')
    if toggle.get_attribute("aria-checked") != "false":
        fail("夹具初始探测状态不是关闭")
    auto = post_and_json(page, lambda: toggle.click())
    auto_site = next(item for item in auto["sites"] if item["station_id"] == station_id)
    if auto_site["mode"] != "auto":
        fail(f"开启探测后的模式为 {auto_site['mode']!r}")
    detail.get_by_text("候选排名 · 共同分组等权平均", exact=True).wait_for()
    detail.get_by_text("没有共同有效分组，等待下一轮", exact=True).wait_for()

    if detail.locator('select[aria-label="固定站点出口"]').count() != 0:
        fail("详情仍显示手动固定路线选择器")
    if detail.get_by_role("button", name=f"固定所选路线 {station_name} 的路由").count() != 0:
        fail("详情仍显示“固定所选路线”按钮")

    stopped = post_and_json(page, lambda: toggle.click())
    stopped_site = next(item for item in stopped["sites"] if item["station_id"] == station_id)
    if stopped_site["mode"] != "fixed" or stopped_site["current"] != proxy_id:
        fail("关闭探测后没有保留当前代理路线")

    page.reload()
    load_models(page)
    second_row = page.locator("#codex-relay-models tr").nth(1)
    second_row.get_by_text("与 gpt-5.5 共用", exact=False).wait_for(
        state="visible", timeout=10000
    )
    if "与 gpt-5.5 共用" not in second_row.inner_text():
        fail(f"刷新后同站两条模型路由没有共同显示出口: {second_row.inner_text()!r}")
    data, persisted = site_data(page, station_id)
    if persisted["mode"] != "fixed" or persisted["current"] != proxy_id:
        fail("刷新后的 API 状态没有保留关闭探测前的路线")
    final_state = api.get("api/state").json()
    if len(final_state.get("runs") or []) != initial_runs:
        fail("页面验收期间运行作品数量发生变化")
    print("本地页面验收通过：两模型同站共享出口、候选排名空样本提示、关闭探测保留当前路线；未生成作品")
    chromium_version = context.browser.version
    context.close()
    api.dispose()
print("browser_passed route", chromium_version, version("playwright"))
