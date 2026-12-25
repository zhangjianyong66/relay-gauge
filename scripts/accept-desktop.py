import io
import os
import zipfile
from importlib import import_module
from pathlib import Path
from tempfile import TemporaryDirectory

from playwright.sync_api import expect, sync_playwright


BASE = "http://127.0.0.1:" + str(int(os.environ["RELAYGAUGE_TEST_PORT"])) + "/"
CONFIG = Path(os.environ["RELAYGAUGE_TEST_WORKSPACE"])
fixture = import_module("seed-codex-overview-fixture")


def check(context, connection, works):
    page = context.new_page()
    page.goto(BASE)
    page.bring_to_front()
    page.locator("#notification-bell").click()
    page.locator("#notification-settings").click()
    form = page.locator("#notification-browser")
    enabled = form.locator('input[value="browser"]')
    expect(enabled).not_to_be_checked()
    enabled.check()
    expect(form.locator('input[value="manual"]')).not_to_be_checked()
    expect(form.locator('input[value="first"]')).to_be_checked()
    form.locator('input[value="count"]').uncheck()
    form.locator('button[type="submit"]').click()
    expect(form.locator(".action-message")).to_contain_text("已保存")
    expect(page.locator('#notification-feishu input[value="feishu"]')).not_to_be_checked()
    expect(form.get_by_role("button", name="授权此浏览器")).to_be_visible()
    with context.expect_page() as opened:
        form.get_by_role("button", name="授权此浏览器").click()
    grant = opened.value
    grant.wait_for_load_state()
    assert grant.url.startswith("chrome-extension://edeohaoiifolceckohblbpaacjehfjaa/desktop.html#")
    worker = context.service_workers[0]
    worker.evaluate("""() => {
        globalThis.mock = { granted: false, notices: [], polls: 0 };
        const contains = chrome.permissions.contains.bind(chrome.permissions);
        chrome.permissions.contains = options => options.permissions?.includes('notifications')
            ? Promise.resolve(mock.granted) : contains(options);
        chrome.permissions.remove = async options => {
            if (options.permissions.join() !== 'notifications') return false;
            mock.granted = false;
            return true;
        };
        Object.defineProperty(chrome, 'notifications', { value: {
            getPermissionLevel: async () => mock.granted ? 'granted' : 'denied',
            onClicked: { addListener(listener) { mock.click = listener; } },
            async clear() { return true; },
            async create(id, options) {
                if (mock.fail) { mock.fail = false; throw Error('mock rejection'); }
                mock.notices.push({ id, ...options });
                return id;
            },
        }});
        const send = fetch;
        globalThis.fetch = async (...args) => {
            const response = await send(...args);
            if (String(args[0]).includes('/api/notifications/browser')) mock.polls++;
            return response;
        };
    }""")
    grant.evaluate("() => { chrome.permissions.request = async () => false; }")
    grant.locator("#allow").click()
    expect(grant.locator("#status")).to_contain_text("未授予")
    assert worker.evaluate("mock.polls === 0 && mock.notices.length === 0")
    worker.evaluate("mock.granted = true")
    grant.evaluate("() => { chrome.permissions.request = async request => request.permissions.join() === 'notifications'; }")
    grant.locator("#allow").click()
    expect(grant.locator("#status")).to_contain_text("已授权")
    assert worker.evaluate("(async () => (await chrome.alarms.getAll()).some(alarm => alarm.periodInMinutes > 0))()")
    grant.close()
    page.bring_to_front()

    def seed(reason="first", status="success"):
        result = connection.query(f"""
            INSERT INTO runs(station_id,station_name,base_url,model,created_at,status,html)
              VALUES (@desktop_station,'private-label','https://example.test','gpt-5','2026-12-07T00:00:00Z',
                      '{status}','<html><svg></svg></html>');
            SET @work=LAST_INSERT_ID();
            INSERT INTO run_groups(run_id,group_id,group_name) VALUES (@work,@desktop_group,'组');
            INSERT INTO notification_triggers(run_id,reason) VALUES (@work,'{reason}');
            INSERT INTO workspace_notifications(kind,source_id,outcome) VALUES ('detection',@work,'{status}');
            SELECT @work;
        """)
        works.append(int(result))
        return works[-1]

    def tick(count):
        worker.evaluate("""async count => {
            const [alarm] = await chrome.alarms.getAll();
            const before = mock.polls;
            await chrome.alarms.create(alarm.name, {when: Date.now() + 30, periodInMinutes: 1});
            for (let attempt = 0; attempt < 100; attempt++) {
                await new Promise(done => setTimeout(done, 40));
                if (mock.polls > before && mock.notices.length >= count) return;
            }
            throw Error('no desktop poll');
        }""", count)
        assert worker.evaluate("mock.notices.length") == count

    seed()
    tick(0)
    other = context.new_page()
    other.bring_to_front()
    seed("count")
    tick(0)
    seed("expired")
    tick(1)
    page.close()
    worker.evaluate("mock.fail = true")
    seed()
    tick(1)
    latest = seed("recovery")
    tick(2)
    tick(2)
    assert worker.evaluate("mock.notices[1].message.includes('恢复检测') && !JSON.stringify(mock.notices).includes('private-label')")
    seed("first", "error")
    tick(3)
    assert worker.evaluate("mock.notices[2].message.includes('自动任务最终失败')")
    with context.expect_page() as opened:
        worker.evaluate("mock.click(mock.notices[2].id)")
    exception = opened.value
    expect(exception.locator("#detection-back")).to_be_visible()
    exception.close()
    context.clear_cookies()
    with context.expect_page() as opened:
        worker.evaluate("mock.click(mock.notices[1].id)")
    returned = opened.value
    returned.locator("#password").fill((CONFIG / "access-password").read_text().strip())
    returned.locator("#submit").click()
    expect(returned.locator("#single-preview")).to_have_attribute("src", f"/api/runs/{latest}/preview")
    returned.locator("#preview-pass").click()
    expect(returned.locator("#preview-review-message")).to_contain_text("已保存判断")
    returned.locator("#preview-dialog [data-close]").click()
    returned.locator("#notification-bell").click()
    returned.locator("#notification-settings").click()
    expect(returned.locator('#notification-browser input[value="count"]')).not_to_be_checked()
    returned.get_by_role("button", name="取消此浏览器授权").click()
    expect(returned.get_by_role("button", name="授权此浏览器")).to_be_visible()
    assert worker.evaluate("!mock.granted")
    assert worker.evaluate("(async () => (await chrome.alarms.getAll()).length === 0)()")
    print("正式扩展包：模拟拒绝、授权与取消、订阅筛选、前后台切换、关闭工作台、失败隔离、去重、异常定位、登录返回评审通过")


with fixture.open_connection(CONFIG) as connection, TemporaryDirectory() as tmp, sync_playwright() as playwright:
    extension = Path(tmp) / "extension"
    api = playwright.request.new_context(base_url=BASE)
    password = (CONFIG / "access-password").read_text().strip()
    assert api.post("api/login", data={"password": password}, max_redirects=0).ok
    with zipfile.ZipFile(io.BytesIO(api.get("browser-extension.zip").body())) as archive:
        archive.extractall(extension)
    context = playwright.chromium.launch_persistent_context(
        Path(tmp) / "profile", channel="chromium", headless=True,
        args=[f"--disable-extensions-except={extension}", f"--load-extension={extension}",
              "--no-proxy-server", "--host-resolver-rules=MAP * ~NOTFOUND, EXCLUDE 127.0.0.1"],
    )
    context.set_default_timeout(7000)
    context.add_cookies(api.storage_state()["cookies"])
    works = []
    try:
        connection.query("""
            INSERT INTO stations(name,base_url,model,api_key) VALUES ('private-label','https://example.test','gpt-5','');
            SET @desktop_station=LAST_INSERT_ID();
            INSERT INTO station_groups(station_id,position,name,model) VALUES (@desktop_station,1,'组','gpt-5');
            SET @desktop_group=LAST_INSERT_ID();
        """)
        check(context, connection, works)
    finally:
        context.close()
        connection.query("""
            DELETE FROM notification_subscriptions WHERE channel='browser';
            DELETE FROM station_groups WHERE id=@desktop_group;
            DELETE FROM stations WHERE id=@desktop_station;
        """)
        if works:
            ids = ",".join(map(str, works))
            connection.query(f"""
                DELETE FROM workspace_notifications WHERE source_id IN ({ids});
                DELETE FROM notification_triggers WHERE run_id IN ({ids});
                DELETE FROM run_detection WHERE run_id IN ({ids});
                DELETE FROM run_groups WHERE run_id IN ({ids});
                DELETE FROM runs WHERE id IN ({ids});
            """)
