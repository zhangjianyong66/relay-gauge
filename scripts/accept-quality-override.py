"""在独立双入口工作台验证质量暂停、临时放行和提前结束。"""
import sys

from playwright.sync_api import expect, sync_playwright


def check(browser, base):
    page = browser.new_page()
    page.set_default_timeout(6000)
    page.route("**/*", lambda route: route.continue_() if route.request.url.startswith(base) else route.abort())
    page.goto(base)
    page.locator("#password").fill(sys.stdin.read())
    page.locator("#submit").click()
    page.get_by_role("button", name="模型与接入").click()
    row = page.locator("#codex-relay-models tr").filter(has_text="gpt-5.5")
    expect(row).to_contain_text("无过关渠道")
    issued = page.request.post(base + "api/codex/key/issue", data={})
    assert issued.ok
    key = issued.json()["client_key"]

    def relay(status):
        response = page.request.post(base + "v1/chat/completions", headers={"Authorization": "Bearer " + key},
                                     data={"model": "gpt-5.5", "messages": [{"role": "user", "content": "fixture"}]})
        assert response.status == status
        if status == 503:
            assert response.json()["error"]["code"] == "relay_quality_unavailable"

    relay(503)
    duration = row.get_by_role("combobox", name="放行时长", exact=False)
    expect(duration).to_have_value("30")
    expect(duration.locator("option")).to_have_text(["15 分钟", "30 分钟", "60 分钟", "120 分钟"])
    duration.select_option("15")
    page.on("dialog", lambda dialog: dialog.accept())
    row.get_by_role("button", name="临时放行").click()
    expect(row).to_contain_text("放行至")
    expect(row).to_contain_text("不过关")
    relay(200)
    page.reload()
    page.get_by_role("button", name="模型与接入").click()
    row.get_by_role("button", name="提前结束").click()
    expect(row).to_contain_text("无过关渠道")
    relay(503)
    print("质量暂停、临时放行恢复转发、刷新后提前结束通过")


with sync_playwright() as playwright:
    chromium = playwright.chromium.launch(channel="chromium", args=[
        "--no-proxy-server", "--host-resolver-rules=MAP * ~NOTFOUND, EXCLUDE 127.0.0.1",
    ])
    try:
        check(chromium, sys.argv[1] + "/")
    finally:
        chromium.close()
