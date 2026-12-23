const assert = require("node:assert/strict");
const { readFileSync } = require("node:fs");
const { join } = require("node:path");
const { test } = require("node:test");
const vm = require("node:vm");
const source = readFileSync(join(__dirname, "official-prices.js"), "utf8");
const settle = () => new Promise(setImmediate);
const original = { input: "8", output: "40", cached: "0.4", long_input: "16", long_output: "60", long_cached: "0.8", threshold: 272000 };
const changed = { ...original, input: "10", output: "50" };

function fixture(proxyNodes) {
  class Node extends EventTarget {
    children = [];
    dataset = {};
    hidden = false;
    disabled = false;
    value = "";
    open = false;
    constructor(tag) { super(); this.tagName = tag; }
    append(...nodes) { this.children.push(...nodes); }
    replaceChildren(...nodes) { this.children = nodes; this.text = ""; }
    get textContent() { return (this.text || "") + this.children.map(node => node.textContent).join(""); }
    set textContent(value) { this.text = String(value); this.children = []; }
    setAttribute(name, value) { this[name] = value; }
    showModal() { this.open = true; }
    close() { this.open = false; this.dispatchEvent(new Event("close")); }
    click() { assert.equal(this.disabled, false); this.dispatchEvent(new Event("click")); }
  }
  const nodes = new Map();
  const byId = id => { if (!nodes.has(id)) nodes.set(id, new Node("div")); return nodes.get(id); };
  const calls = [];
  const timers = new Map();
  let response = { proxy: { node: "local", node_id_short: "test", proxy_node_id: "p1", name: "A", available: true }, prices: [
    { model: "gpt-6.3-astra", active: original, version: "old", status: "pending", candidate: changed, candidate_id: "candidate-1", first_at: "2026-12-17T00:00:00Z", checked_at: "2026-12-17T01:00:00Z", backfilled: 2 },
    { model: "gpt-unknown", active: null, status: "missing", missing: 3 },
  ], last_success: "2026-12-17T01:00:00Z", next_at: "2026-12-18T01:00:00Z", running: false };
  let failure;
  const context = vm.createContext({

    byId, URLSearchParams, dateFormat: new Intl.DateTimeFormat("zh-CN", { timeZone: "Asia/Shanghai" }),
    element(tag, className, text) { const node = new Node(tag); node.className = className; if (text !== undefined) node.textContent = text; return node; },
    setTimeout(fn) { const id = timers.size + 1; timers.set(id, fn); return id; },
    clearTimeout(id) { timers.delete(id); },
    async request(path, data) {
      calls.push({ path, data });
      if (failure) throw failure;
      if (path === "/api/proxy-management") return { nodes: proxyNodes || [{id:"p1", name:"A", type:"http", available:true}, {id:"p2", name:"B", type:"socks5", available:true}, {id:"p3", name:"C", type:"vless", available:false}] };
      if (path === "/api/official-prices") return response;
      if (path.startsWith("/api/official-prices/history?")) return { history: [{ model: "gpt-6.3-astra", price: changed, previous: original, event: "confirmed", version: "new", at: "2026-12-17T01:00:00Z", backfilled: 2 }] };
      return {};
    },
  });
  vm.runInContext(readFileSync(join(__dirname, "proxy-management.js"), "utf8"), context);
  vm.runInContext(source, context);
  const ui = vm.runInContext("createOfficialPrices()", context);
  function descendants(node) { return [node, ...node.children.flatMap(descendants)]; }
  function button(text, root = byId("official-prices")) { return descendants(root).find(node => node.tagName === "button" && node.textContent === text); }
  return { ui, byId, calls, timers, button, descendants, set response(value) { response = value; }, set failure(value) { failure = value; } };
}

test("official prices show preserved and missing prices and filter locally", async () => {
  const f = fixture();
  await f.ui.open();
  assert.match(f.byId("official-prices").textContent, /gpt-6.3-astra/);
  assert.match(f.byId("official-prices").textContent, /gpt-unknown/);
  assert.match(f.byId("official-prices").textContent, /\$8/);
  assert.doesNotMatch(f.byId("official-prices").textContent, /\$10/);
  const input = f.descendants(f.byId("official-prices")).find(node => node.type === "search");
  input.value = "unknown";
  input.dispatchEvent(new Event("input"));
  assert.doesNotMatch(f.byId("official-prices").textContent, /gpt-6.3-astra/);
  assert.match(f.byId("official-prices").textContent, /3 笔请求缺价/);
  f.ui.leave();
  assert.equal(f.timers.size, 0);
});

test("price confirmation shows changes and posts the exact candidate version", async () => {
  const f = fixture();
  await f.ui.open();
  f.button("核对变更").click();
  const dialog = f.byId("official-price-dialog");
  const content = f.byId("official-price-dialog-content");
  assert.equal(dialog.open, true);
  assert.match(content.textContent, /\+25%/);
  assert.match(content.textContent, /\$8/);
  assert.match(content.textContent, /\$10/);
  f.button("确认启用新价", content).click();
  await settle();
  const call = f.calls.find(item => item.path.endsWith("/confirm"));
  assert.equal(call.data.model, "gpt-6.3-astra");
  assert.equal(call.data.candidate_id, "candidate-1");
  assert.equal(dialog.open, false);
  f.ui.leave();
});

test("reject and history use the selected model and price errors stay visible", async () => {
  const f = fixture();
  await f.ui.open();
  f.button("核对变更").click();
  f.button("保留原价", f.byId("official-price-dialog-content")).click();
  await settle();
  assert.equal(f.calls.find(item => item.path.endsWith("/reject")).data.candidate_id, "candidate-1");
  f.button("详情与历史").click();
  await settle();
  assert.match(f.byId("official-price-dialog-content").textContent, /确认启用/);
  assert.match(f.byId("official-price-dialog-content").textContent, /补算 2 笔/);
  f.failure = new Error("官网暂时不可用");
  f.byId("official-prices-sync").click();
  await settle();
  assert.match(f.byId("official-prices-message").textContent, /官网暂时不可用/);
  assert.equal(f.byId("official-prices-sync").disabled, false);
  f.ui.leave();
});

test("sync and backfill progress poll until completion and stop on leaving", async () => {
  const f = fixture();
  f.response = { prices: [], running: true, backfilling: true };
  await f.ui.open();
  assert.equal(f.byId("official-prices-sync").disabled, true);
  assert.match(f.byId("official-prices").textContent, /正在补算/);
  assert.equal(f.timers.size, 1);
  f.ui.leave();
  assert.equal(f.timers.size, 0);
});

test("price proxy selection and immediate check use the selected available node", async () => {
  const f = fixture();
  await f.ui.open();
  f.byId("official-prices-proxy").click();
  await settle();
  const content = f.byId("official-price-dialog-content");
  const radios = f.descendants(content).filter(n => n.type === "radio");
  assert.equal(radios[0].checked, true);
  assert.equal(radios[2].disabled, true);
  radios[1].dispatchEvent(new Event("change"));
  f.button("保存并立即核查", content).click();
  await settle();
  const call = f.calls.find(c => c.path.endsWith("/proxy"));
  assert.equal(call.data.proxy_node_id, "p2");
  assert.equal(call.data.sync, true);
  f.ui.leave();
});

test("unavailable binding pauses checks and can be removed", async () => {
  const f = fixture();
  f.response = { prices: [], proxy: { proxy_node_id: "p3", name: "C", available: false } };
  await f.ui.open();
  assert.equal(f.byId("official-prices-sync").disabled, true);
  assert.match(f.byId("official-prices").textContent, /暂停核查/);
  f.byId("official-prices-proxy").click();
  await settle();
  f.button("解除绑定", f.byId("official-price-dialog-content")).click();
  await settle();
  assert.equal(f.calls.find(c => c.path.endsWith("/proxy")).data.proxy_node_id, "");
  f.ui.leave();
});

test("price proxy search preserves ascending latency and the existing binding", async () => {
  const node = (id, ms) => ({
    id, name: id, type: "http", available: true,
    latency: { successes: ms ? 3 : 0, median_ms: ms, expired: true },
  });
  const f = fixture([node("failed", null), node("p1", 301), node("p2", 185)]);
  await f.ui.open();
  f.byId("official-prices-proxy").click();
  await settle();
  const content = f.byId("official-price-dialog-content");
  const rows = () => f.descendants(content).filter(n => n.tagName === "label");
  assert.deepEqual(rows().map(n => n.textContent.split(" ")[0]), ["p2", "p1", "failed"]);
  const search = f.descendants(content).find(n => n.type === "search");
  search.value = "p";
  search.dispatchEvent(new Event("input"));
  assert.match(rows()[0].textContent, /185 ms/);
  assert.equal(rows()[1].children[0].checked, true);
  f.ui.leave();
});

test("newer GPT versions lead the price list after searching and filtering", async () => {
  const f = fixture();
  f.response = { prices: ["gpt-4.1", "gpt-6.3-astra", "gpt-6.10", "gpt-6", "gpt-6.2-sol", "gpt-6.2-astra"]
    .map(model => ({ model, first_at: model === "gpt-6.2-sol" ? "2026-12-17" : "2026-12-11", status: "active", active: original })) };
  await f.ui.open();
  const nodes = () => f.descendants(f.byId("official-prices"));
  const models = () => nodes().filter(n => n.className === "official-price-model").map(n => n.textContent);
  const expected = ["gpt-6.10", "gpt-6.3-astra", "gpt-6.2-sol", "gpt-6.2-astra", "gpt-6", "gpt-4.1"];
  assert.deepEqual(models(), expected);
  const input = nodes().find(n => n.type === "search");
  input.value = "gpt-6.";
  input.dispatchEvent(new Event("input"));
  const filter = nodes().find(n => n.tagName === "select");
  filter.value = "active";
  filter.dispatchEvent(new Event("change"));
  assert.deepEqual(models(), expected.slice(0, 4));
  f.ui.leave();
});
