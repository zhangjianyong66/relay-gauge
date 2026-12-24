const assert = require("node:assert/strict");
const { readFileSync } = require("node:fs");
const { join } = require("node:path");
const { test } = require("node:test");
const { runInNewContext } = require("node:vm");
const read = (file) => readFileSync(join(__dirname, file), "utf8");
const source = read("proxy-management.js");
function helpers(overrides = {}) {
  return runInNewContext(
    source.replace(
      "return { open, leave, confirmRisk, protocol, metric, compare };",
      "return { confirmRisk, protocol, compare, queue, selected, toggle, filters, filtered, setData, expired, start, metric };",
    ) + "\nproxyUI",
    { element() {}, byId: () => ({ addEventListener() {} }), ...overrides },
  );
}
test("proxy management separates station settings and node tests", () => {
  assert.match(read("index.html"), /data-page="proxies"[^\n]*代理管理/);
  assert.doesNotMatch(read("app.js"), /proxyUI.stationEditor/);
  assert.match(read("workspace-settings.js"), /api\/site-egress/);
  assert.doesNotMatch(read("app.js"), /request\("\/api\/station-upstream-proxy"/);
  for (const word of [
    "bindings",
    "subscriptions/update",
    "endpoints",
    "Asia/Shanghai",
  ])
    assert.ok(source.includes(word), word);
});
test("proxy page action buttons open the add form and refresh the list", () => {
  assert.match(source, /byId\("proxy-add"\)\.addEventListener\("click", \(\) => edit\(\)\)/);
  assert.match(source, /byId\("proxy-management-refresh"\)\.addEventListener\("click", \(\) => void open\(\)\)/);
});
test("selection spans pages, excludes unavailable nodes and reconciles refresh", () => {
  const h = helpers();
  const nodes = Array.from({ length: 199 }, (_, i) => ({
    id: String(i),
    available: i !== 1,
    subscription_id: (i % 2) + 1,
    name: "香港" + i,
    server: "example.org",
    port: 443,
    type: "vless",
    security: "reality",
  }));
  h.setData({ nodes, subscriptions: [{ id: 1 }, { id: 2 }] });
  h.toggle(nodes.slice(0, 20), true);
  h.toggle(nodes.slice(20, 21), true);
  assert.equal(h.selected.size, 20);
  h.filters.search = "香港1";
  h.filters.source = "1";
  h.filters.protocol = "VLESS · REALITY";
  assert.ok(h.filtered().length > 0);
  assert.ok(h.filtered().every((n) => n.name.startsWith("香港1") && n.subscription_id === 1));
  h.setData({ nodes: nodes.slice(20) });
  assert.equal(h.selected.size, 1);
});
test("expired measurements keep their numeric sort order and missing values use names", () => {
  const h = helpers();
  const node = (name, median_ms, age = 0) => ({
    available: true,
    name,
    latency: { tested_at: new Date(Date.now() - age).toISOString(), successes: 3, samples: 3, median_ms },
  });
  const old = node("旧测速", 1, 300000);
  assert.ok(h.expired(old.latency));
  assert.match(h.metric(old.latency, "latency"), /已过期/);
  const nodes = [old, node("中速", 25), node("高速", 100)];
  for (const dir of [-1, 1]) {
    const rows = [...nodes].sort((a, b) => h.compare(a, b, "latency", dir));
    assert.deepEqual(rows.map((n) => n.latency.median_ms), dir === 1 ? [1, 25, 100] : [100, 25, 1]);
  }
  const missing = [
    { name: "节点 10", available: true },
    { name: "节点 2", available: true },
    node("测速节点", 8),
  ];
  assert.deepEqual(
    missing.sort((a, b) => h.compare(a, b, "latency", 1)).map((n) => n.name),
    ["测速节点", "节点 2", "节点 10"],
  );
  const tie = [node("乙", 50), node("甲", 50)];
  assert.deepEqual(tie.sort((a, b) => h.compare(a, b, "latency", 1)).map((n) => n.name), ["甲", "乙"]);
});
test("bulk risk confirmation is per node ID; cancellation dispatches nothing", async () => {
  const saved = new Map();
  let prompts = 0;
  const h = helpers({
    localStorage: { getItem: (k) => saved.get(k), setItem: (k, v) => saved.set(k, v) },
    window: { confirm: () => ++prompts > 1 },
  });
  const nodes = [
    { id: "a", unencrypted: true },
    { id: "b", unencrypted: true },
  ];
  await h.start("latency", nodes);
  assert.equal(saved.size, 0);
  assert.ok(h.confirmRisk(nodes));
  nodes[0].name = "changed";
  assert.ok(h.confirmRisk(nodes));
  assert.equal(prompts, 2);
  assert.equal(saved.size, 2);
  let text;
  await helpers({
    window: {
      confirm: (msg) => {
        text = msg;
        return false;
      },
    },
  }).start("download", nodes);
  assert.match(text, /10 MiB/);
});
test("queue limits parallel work and stops dispatch after cancellation", async () => {
  for (const limit of [1, 5, 200]) {
    const h = helpers();
    const controller = new AbortController();
    let count = 0;
    await h.queue(Array(limit === 200 ? 250 : 199), limit, controller.signal, async () => {
      count++;
      await Promise.resolve();
      controller.abort();
    });
    assert.equal(count, limit);
  }
});
test("199 selected nodes can run in one latency batch", async () => {
  const h = helpers();
  const controller = new AbortController();
  let active = 0;
  let peak = 0;
  const started = Date.now();
  await h.queue(Array(199), 200, controller.signal, async () => {
    active++;
    peak = Math.max(peak, active);
    await new Promise((resolve) => setTimeout(resolve, 30));
    active--;
  });
  assert.equal(peak, 199);
  assert.ok(Date.now() - started < 1000);
});
