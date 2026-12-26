import io
import zipfile
from pathlib import Path

from playwright.sync_api import expect


def desktop_context(playwright, tmp, base, password):
    extension = Path(tmp) / "extension"
    api = playwright.request.new_context(base_url=base)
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
    return context


def authorize_desktop(page):
    context = page.context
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
    return worker


def tick(worker, count):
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
