"""在隔离工作台用两个独立登录会话验收评审中心。"""
import os
from importlib import import_module
from pathlib import Path

from playwright.sync_api import expect, sync_playwright

BASE = "http://127.0.0.1:" + str(int(os.environ["RELAYGAUGE_TEST_PORT"])) + "/"
CONFIG = Path(os.environ["RELAYGAUGE_TEST_WORKSPACE"])
fixture = import_module("seed-codex-overview-fixture")


def seed(connection):
    works = []
    for index, station in enumerate((1, 2, 1, 1)):
        status = "error" if index == 3 else "success"
        outcome = "timeout" if index == 3 else status
        ids = connection.query(f"""
            INSERT INTO runs(station_id,station_name,base_url,model,created_at,status,html)
              VALUES ({station},'评审站{station}','https://example.test','gpt-5',
              '2026-12-07T00:00:0{index}Z','{status}','<html><svg></svg></html>');
            SET @work=LAST_INSERT_ID();
            INSERT INTO run_groups(run_id,group_id,group_name) VALUES (@work,{station},'组{station}');
            INSERT INTO workspace_notifications(kind,source_id,outcome) VALUES ('detection',@work,'{outcome}');
            SELECT @work,LAST_INSERT_ID();
        """)
        works.append(tuple(map(int, ids.split())))
    return works


def check(browser, works):
    password = (CONFIG / "access-password").read_text().strip()

    def login(path):
        page = browser.new_page()
        page.set_default_timeout(8000)
        page.route("**/*", lambda route: route.continue_() if route.request.url.startswith(BASE) else route.abort())
        page.goto(BASE + path)
        page.locator("#password").fill(password)
        page.locator("#submit").click()
        page.locator("#notification-bell").wait_for()
        return page

    observer = login("")
    observer.locator("#notification-bell").click()
    rows = observer.locator("#notification-list .notification-item")
    expect(rows).to_have_count(2)
    observer.locator("#notification-exceptions").click()
    expect(rows).to_have_count(1)
    expect(rows.first).to_contain_text("超时")
    observer.locator("#notification-all").click()
    expect(rows).to_have_count(4)
    observer.locator("#notification-pending").click()
    reviewer = login(f"#notification={works[2][1]}")
    preview = reviewer.locator("#single-preview")
    expect(preview).to_have_attribute("src", f"/api/runs/{works[2][0]}/preview")
    expect(rows.first).to_have_attribute("data-unread", "false", timeout=10000)
    expect(rows).to_have_count(2)
    reviewer.locator("#preview-pass").click()
    expect(preview).to_have_attribute("src", f"/api/runs/{works[1][0]}/preview")
    expect(rows).to_have_count(1, timeout=10000)
    reviewer.locator("#preview-fail").click()
    expect(rows).to_have_count(0, timeout=10000)
    observer.locator("#notification-all").click()
    expect(rows).to_have_count(4)
    rows.last.click()
    expect(observer.locator("#single-preview")).to_have_attribute("src", f"/api/runs/{works[0][0]}/preview")
    observer.locator("#preview-pass").click()
    expect(observer.locator("#preview-review-message")).to_contain_text("已保存判断")
    observer.locator("#preview-dialog [data-close]").click()
    observer.locator("#notification-bell").click()
    observer.locator("#notification-settings").click()
    form = observer.locator("#notification-browser")
    expect(form.locator('input[value="browser"]')).not_to_be_checked()
    expect(form.locator('input[value="manual"]')).not_to_be_checked()
    form.locator('input[value="manual"]').check()
    form.locator('button[type="submit"]').click()
    expect(form.locator(".action-message")).to_contain_text("已保存")
    observer.locator("#notification-settings-dialog [data-close]").click()
    observer.locator("#notification-bell").click()
    observer.locator("#notification-settings").click()
    expect(form.locator('input[value="manual"]')).to_be_checked()
    expect(observer.locator('#notification-feishu input[value="manual"]')).not_to_be_checked()
    form.locator('input[value="manual"]').uncheck()
    form.locator('button[type="submit"]').click()
    expect(form.locator(".action-message")).to_contain_text("已保存")
    print("评审中心登录返回、分类、已读未评、跨站连续评审、跨设备移除和历史评审通过")


with fixture.open_connection(CONFIG) as connection:
    connection.query("START TRANSACTION;")
    records = seed(connection)
    connection.query("COMMIT;")
    try:
        with sync_playwright() as playwright:
            browser = playwright.chromium.launch(channel="chromium", args=[
                "--no-proxy-server", "--host-resolver-rules=MAP * ~NOTFOUND, EXCLUDE 127.0.0.1",
            ])
            try:
                check(browser, records)
            finally:
                browser.close()
    finally:
        ids = ",".join(str(work) for work, _ in records)
        connection.query(f"""
            DELETE FROM workspace_notifications WHERE source_id IN ({ids}) AND kind='detection';
            DELETE FROM run_detection WHERE run_id IN ({ids});
            DELETE FROM run_groups WHERE run_id IN ({ids});
            DELETE FROM runs WHERE id IN ({ids});
        """)
