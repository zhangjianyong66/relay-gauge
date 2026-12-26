"""Two local HTTPS workbenches, a shared disposable database and real SSE."""
import asyncio
import math
import sys
import traceback
from time import monotonic
from urllib.parse import urlsplit

from playwright.async_api import async_playwright, expect


A, B = sys.argv[1:]
PASSWORD = sys.stdin.read()
ACTIVE = "/api/codex/active-requests"


async def login(page, node):
    await page.locator("#password").fill(PASSWORD)
    await page.locator("#submit").click()
    await check_node(page, node)


async def check_node(page, node):
    await expect(page.get_by_label("服务节点", exact=True)).to_have_value(node * 32)
    rows = page.locator(".relay-overview-active-table tbody tr")
    await expect(rows).to_have_count(1)
    await expect(rows).to_contain_text("live-" + node.upper())
    await expect(page.locator('[data-metric="active"] strong')).to_have_text("1")
    await expect(page.locator('[data-metric="tpm"] strong')).to_have_text("1" if node == "a" else "2")


async def viewer(browser):
    # Separate contexts give each viewer its own session and foreground window.
    # Two tabs in one window can throttle background animation frames to 1 Hz.
    page = await browser.new_page(ignore_https_errors=True, service_workers="block")
    page.set_default_timeout(8000)
    reads = []

    async def local_only(route):
        request = route.request
        if not request.url.startswith((A + "/", B + "/")):
            await route.abort()
            return
        path = urlsplit(request.url).path
        if path.startswith(ACTIVE):
            reads.append((path, request.resource_type))
        await route.continue_()

    await page.context.route("**/*", local_only)
    await page.goto(A)
    await login(page, "a")
    return page, reads


async def displayed(page, event):
    await page.wait_for_function("""event => {
        const table = document.querySelector('.relay-overview-active-table');
        if (document.hidden || !table?.offsetHeight || !table.querySelector('[data-request-id="live-A"]')) return false;
        const row = table.querySelector('[data-request-id="sample"]')?.closest('tr');
        const count = document.querySelector('[data-metric="active"] strong').textContent;
        if (event === 'finish') return !row && count === '1';
        const bytes = event === 'start' ? '0 B' : '123 B';
        return count === '2' && row?.offsetHeight && [...row.cells].some(cell => cell.innerText === bytes);
    }""", arg=event)
    await page.evaluate("() => new Promise(resolve => requestAnimationFrame(() => requestAnimationFrame(resolve)))")


async def measure(viewers):
    # One monotonic clock: include the trigger and wait for BOTH viewers to paint.
    pages = [page for page, _ in viewers]
    samples = {event: [] for event in ("start", "progress", "finish")}
    for _ in range(20):
        for event, values in samples.items():
            start = monotonic()
            status = await pages[0].evaluate("""async event =>
                (await fetch('/fixture/event?' + event, {method: 'POST'})).status""", event)
            assert status == 204
            rendered = asyncio.gather(*(displayed(page, event) for page in pages))
            await asyncio.wait_for(rendered, timeout=8)
            values.append((monotonic() - start) * 1000)
    for _, reads in viewers:
        assert reads == [(ACTIVE + "/events", "eventsource")]  # no reconnect or HTTP fallback
    for event, values in samples.items():
        p95 = sorted(values)[math.ceil(len(values) * 0.95) - 1]
        print(f"双观看者 SSE {event} P95: {p95:.1f} ms (n={len(values)})", flush=True)
        assert p95 <= 500


async def switch_nodes(page):
    # Catch stale rows even if the next snapshot replaces them before login() returns.
    await page.add_init_script("""(() => {
        const expected = 'live-' + location.hostname[0].toUpperCase();
        window.foreignRow = false;
        new MutationObserver(() => {
            const rows = document.querySelectorAll('.relay-overview-active-table [data-request-id]');
            if ([...rows].some(row => row.dataset.requestId !== expected)) window.foreignRow = true;
        }).observe(document, {subtree: true, childList: true});
    })()""")
    for index, (target, node) in enumerate([(B, "b"), (A, "a")] * 3):
        async with page.expect_request(lambda req: req.is_navigation_request()) as navigation:
            await page.get_by_label("服务节点", exact=True).select_option(node * 32)
        request = await navigation.value
        assert request.url == target + "/service-node/" + node * 32
        # Cross-site navigation omits SameSite=Strict cookies even on return.
        for header in ("referer", "authorization", "cookie"):
            assert not await request.header_value(header)
        await expect(page).to_have_url(request.url)
        if index == 0:
            await login(page, node)
        else:
            await check_node(page, node)  # reuse only the destination’s own session
        assert await page.evaluate("window.foreignRow") is False
    response = await page.goto(B + "/service-node/" + "a" * 32)
    assert response.status == 409
    await expect(page.locator("body")).to_contain_text("身份不符")


async def main():
    async with async_playwright() as pw:
        browser = await pw.chromium.launch(channel="chromium", args=[
            "--no-proxy-server",
            "--host-resolver-rules=MAP a.example 127.0.0.1, MAP b.example 127.0.0.1, MAP * ~NOTFOUND",
        ])
        try:
            first = await viewer(browser)
            second = await viewer(browser)
            await measure([first, second])
            await second[0].close()
            await switch_nodes(first[0])
        finally:
            await browser.close()


if __name__ == "__main__":
    try:
        asyncio.run(main())
    except Exception as error:
        # Playwright exceptions can contain form values, headers and local URLs.
        frames = traceback.extract_tb(error.__traceback__)
        lines = [frame.lineno for frame in frames if frame.filename == __file__]
        print(f"双节点浏览器验收失败: {type(error).__name__}，脚本行号 {lines}")
        sys.exit(1)
