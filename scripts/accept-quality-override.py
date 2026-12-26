"""双入口工作台：从双渠道通知处理质量暂停和恢复额度耗尽。"""
import json
import sys
from importlib import import_module
from tempfile import TemporaryDirectory

from playwright.sync_api import expect, sync_playwright


desktop = import_module("accept-desktop-fixture")


def configure(page, robot):
    def settings():
        page.locator("#notification-bell").click()
        page.locator("#notification-settings").click()

    settings()
    worker = desktop.authorize_desktop(page)
    interval = page.locator("#review-reminder-interval")
    expect(interval).to_have_value("15")
    interval.fill("7")
    page.locator("#review-reminder-save").click()
    expect(page.locator("#review-reminder-status")).to_contain_text("已保存")
    for field in ("webhook", "secret"):
        page.locator("#feishu-" + field).fill(robot[field])
    page.locator("#feishu-save").click()
    expect(page.locator("#feishu-message")).to_contain_text("已保存")
    page.locator("#feishu-test").click()
    expect(page.locator("#feishu-result")).to_contain_text("签名")
    form = page.locator("#notification-feishu")
    form.locator('input[value="feishu"]').check()
    form.locator('input[value="first"]').uncheck()
    form.locator('button[type="submit"]').click()
    expect(form.locator(".action-message")).to_contain_text("已保存")
    page.reload()
    settings()
    expect(interval).to_have_value("7")
    expect(page.locator("#review-reminder-enabled")).to_be_checked()
    expect(form.locator('input[value="feishu"]')).to_be_checked()
    expect(form.locator('input[value="first"]')).not_to_be_checked()
    expect(page.locator('#notification-browser input[value="first"]')).to_be_checked()
    expect(page.locator('#notification-browser input[value="browser"]')).to_be_checked()
    expect(page.locator("#feishu-result")).to_contain_text("签名")
    assert "fixture-" not in page.locator("#feishu-robot").inner_text()
    for field in ("webhook", "secret"):
        control = page.locator("#feishu-" + field)
        expect(control).to_have_value("")
        assert control.get_attribute("placeholder").startswith("已设置")
    page.locator("#notification-settings-dialog [data-close]").click()
    return worker


def check(context, base, robot):
    page = context.new_page()
    page.route("**/*", lambda route: route.continue_() if route.request.url.startswith(base) else route.abort())
    page.goto(base)
    worker = configure(page, robot)
    row = page.locator("#codex-relay-models tr").filter(has_text="gpt-5.5")
    issued = page.request.post(base + "api/codex/key/issue", data={})
    assert issued.ok
    key = issued.json()["client_key"]

    def relay(status):
        response = page.request.post(base + "v1/chat/completions", headers={"Authorization": "Bearer " + key},
                                     data={"model": "gpt-5.5", "messages": [{"role": "user", "content": "fixture"}]})
        assert response.status == status
        if status == 503:
            assert response.json()["error"]["code"] == "relay_quality_unavailable"

    other = context.new_page()
    other.bring_to_front()
    relay(503)
    relay(503)
    desktop.tick(worker, 1)
    assert worker.evaluate("mock.notices[0].message.includes('质量暂停')")
    other.close()
    page.locator("#notification-bell").click()
    page.locator("#notification-exceptions").click()
    paused = page.locator("#notification-list .notification-item").filter(has_text="因质量暂停转发")
    expect(paused).to_have_count(1)
    events = page.request.get(base + "api/notifications?view=exceptions").json()["items"]
    event, = [item for item in events if item["event"] == "quality_paused"]
    assert worker.evaluate("mock.notices[0].id.split(':').pop()") == str(event["id"])
    paused.click()
    expect(row).to_be_visible()
    expect(row).to_contain_text("无过关渠道")
    expect(row).to_have_attribute("aria-current", "true")
    expect(row.get_by_role("button", name="复测")).to_be_visible()
    expect(row.get_by_role("button", name="修改")).to_be_visible()
    expect(row).to_contain_text("恢复额度耗尽 · 剩余 0/3")
    duration = row.get_by_role("combobox", name="放行时长", exact=False)
    expect(duration).to_have_value("30")
    expect(duration.locator("option")).to_have_text(["15 分钟", "30 分钟", "60 分钟", "120 分钟"])
    duration.select_option("15")
    page.on("dialog", lambda dialog: dialog.accept())
    row.get_by_role("button", name="临时放行").click()
    expect(row).to_contain_text("放行至")
    expect(row).to_contain_text("不过关")
    expect(row).to_contain_text("恢复额度耗尽 · 剩余 0/3")
    relay(200)
    page.reload()
    page.get_by_role("button", name="模型与接入").click()
    row.get_by_role("button", name="提前结束").click()
    expect(row).to_contain_text("无过关渠道")
    relay(503)
    page.reload()
    page.locator("#notification-bell").click()
    page.locator("#notification-exceptions").click()
    exhausted = page.locator("#notification-list .notification-item").filter(has_text="恢复额度耗尽")
    expect(exhausted).to_have_count(1)
    expect(exhausted).to_contain_text("失败")
    exhausted.click()
    expect(row).to_have_attribute("aria-current", "true")
    expect(row).to_contain_text("恢复额度耗尽 · 剩余 0/3")
    row.get_by_role("button", name="重启恢复计划").click()
    expect(row).to_contain_text("剩余 3/3")
    print("质量暂停、放行与提前结束不补额度、耗尽通知定位和确认重启通过")


with TemporaryDirectory() as tmp, sync_playwright() as playwright:
    base = sys.argv[1] + "/"
    password, config = sys.stdin.read().splitlines()
    browser = desktop.desktop_context(playwright, tmp, base, password)
    try:
        check(browser, base, json.loads(config))
    finally:
        browser.close()
