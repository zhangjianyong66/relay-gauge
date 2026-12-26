const assert = require("node:assert/strict");
const { webcrypto } = require("node:crypto");
const { readFileSync } = require("node:fs");
const { join } = require("node:path");
const { test } = require("node:test");
const vm = require("node:vm");

const browserSource = readFileSync(join(__dirname, "browser-relay.js"), "utf8");
const appSource = readFileSync(join(__dirname, "app.js"), "utf8");
const indexSource = readFileSync(join(__dirname, "index.html"), "utf8");
const origin = "https://relay.example";
const task = { site_id: "newapi", origin, gateway: origin, connection_id: 5, station_id: 8, station_name: "测试站" };
const group = { id: "text", official_id: "text", name: "文本", multiplier: 1 };

function node() {
  return {
    hidden: true, textContent: "", style: {}, dataset: {}, value: "",
    children: [], listeners: {}, classList: { toggle() {}, add() {}, remove() {} },
    get childElementCount() { return this.children.length; },
    addEventListener(type, callback) { this.listeners[type] = callback; },
    replaceChildren(...items) { this.children = items; },
    append(...items) { this.children.push(...items); },
    setAttribute(name, value) { this[name] = value; },
    querySelectorAll() { return []; },
    showModal() { this.open = true; },
    close() { this.open = false; this.listeners.close?.(); },
    focus() {},
  };
}

function browser({ extension, backend = async () => ({ results: [] }), resumed, stationLease,
  timers = { setTimeout, clearTimeout } } = {}) {
  const nodes = new Map();
  const extensionCalls = [];
  const backendCalls = [];
  const stationCalls = [];
  const progressCalls = [];
  const cooldowns = [];
  let stored = resumed ? JSON.stringify(resumed) : null;
  let workbenchRefreshes = 0;
  const window = { relaygaugeStationCooldown(key, progress, stop) { cooldowns.push({ key, progress, stop }); },
    relaygaugeBrowserRelayProgress(update) { progressCalls.push(update); }, sessionStorage: {
    getItem() { return stored; }, setItem(_, value) { stored = value; }, removeItem() { stored = null; },
  }, addEventListener() {}, ...timers };
  const context = {
    window, URL, Date, crypto: webcrypto, globalThis: null, byId(id) {
      if (!nodes.has(id)) nodes.set(id, node());
      return nodes.get(id);
    },
    element(tag, className, text = "") { return Object.assign(node(), { tag, className, textContent: text }); },
    multiplierLabel(value) { return `倍率 ×${value}`; },
    async readRelaySync() {},
    loadState() { workbenchRefreshes += 1; },
    chrome: { runtime: { sendMessage(id, message, callback) {
      extensionCalls.push(message);
      Promise.resolve(extension(message)).then(callback);
    } } },
    async request(path, data, options) {
      if (path === "/api/relay/browser/station") {
        stationCalls.push(data);
        return stationLease ? stationLease(data) : { ready: true };
      }
      backendCalls.push({ path, data, options });
      return backend(path, data);
    },
  };
  context.globalThis = context;
  vm.runInNewContext(browserSource, context);
  return {
    cooldowns,
    run: (signal = new AbortController().signal, target = task, parallel = false) => window.relaygaugeBrowserBatch(target, {
      job_id: "job-1", owner: "owner-1", signal, parallel,
    }),
    syncStation: (stationID, force) => window.relaygaugeSyncRelayStation(stationID, force),
    readQuotes: window.relaygaugeReadQuotes,
    detectVersion: window.relaygaugeDetectExtension,
    supportsParallel: window.relaygaugeSupportsParallelBatch,
    authorize: window.relaygaugeOpenAuthorization, extensionCalls, backendCalls, stationCalls, progressCalls, nodes,
    get stored() { return JSON.parse(stored); },
    get workbenchRefreshes() { return workbenchRefreshes; },
  };
}

function listing(extra = {}) {
  return { ok: true, site_id: task.site_id, origin, account_id: "browser:newapi:account", official_account_id: "42",
    groups: [group], keys: [], catalog_complete: true, present_groups: [group], ...extra };
}

function extension(message) {
  if (message.action === "hello") return { ok: true, version: 9, batch: true, authorization_recovery: true };
  if (message.action === "batch_open") return { ok: true, site_id: task.site_id, origin, session: "batch-session" };
  if (message.action === "list") return listing();
  if (message.action === "batch_close") return { ok: true };
  assert.fail(message.action);
}

test("New API upstream sync uses an isolated session, forwards lease fields, and reports group results", async () => {
  const app = browser({ extension, backend(path, data) {
    if (path.endsWith("prepare")) return { results: [{ group_id: group.id, ok: true }] };
    if (path.endsWith("sync")) return { results: [
      { group_id: group.id, name: group.name, ok: true, status: "multiplier_changed", old_value: "1×", new_value: "2×",
        message: "倍率变更", warning: "默认模型不可用" },
      { group_id: group.id, name: group.name, kind: "channel", status: "channel_pending", message: "渠道待确认", detail: "渠道回读失败" },
    ] };
    assert.ok(path.endsWith("reconcile"));
    assert.deepEqual(JSON.parse(JSON.stringify(data.blocked_groups)), []);
    assert.equal(data.catalog_complete, true);
    assert.equal(data.present_groups.length, 1);
    return { results: [{ name: "旧组", status: "unavailable", message: "分组下架" }] };
  } });
  const results = await app.run();
  assert.deepEqual(Array.from(results, item => item.status), ["multiplier_changed", "unavailable"]);
  assert.equal(results[0].old_value, "1×");
  assert.equal(results[0].message, "倍率变更 默认模型不可用");
  assert.equal(app.extensionCalls.every(item => item.batch === true), true);
  assert.equal(app.extensionCalls.filter(item => item.action !== "hello" && item.action !== "batch_open")
    .every(item => item.session === "batch-session"), true);
  assert.equal(app.extensionCalls.at(-1).action, "batch_close");
  for (const call of app.backendCalls) {
    assert.equal(call.data.batch_job_id, "job-1");
    assert.equal(call.data.batch_owner, "owner-1");
    assert.equal(call.data.catalog_complete, true);
  }
});

test("missing extension permission skips the station through batch_open", async () => {
  const app = browser({ extension(message) {
    if (message.action === "batch_open") return { ok: false, code: "permission_required" };
    return extension(message);
  } });
  const result = await app.run();
  assert.equal(result[0].status, "disconnected");
  assert.equal(result[0].code, "permission_required");
  assert.equal(app.backendCalls.length, 0);
  assert.deepEqual(app.extensionCalls.map(item => item.action), ["hello", "batch_open"]);
});

test("login and permission recovery keep distinct reasons and wait for a manual update", async () => {
  const app = browser({ extension(message) {
    if (message.action === "list") return { ok: false, code: "login_required", login_path: "/sign-in" };
    if (message.action === "open_authorization") return { ok: true, site_id: task.site_id, origin };
    return extension(message);
  } });
  const [result] = await app.run();
  assert.equal(result.code, "login_required");
  assert.equal(result.login_path, "/sign-in");
  await app.authorize(task);
  assert.deepEqual(app.extensionCalls.map(item => item.action), ["hello", "batch_open", "list", "batch_close", "hello", "open_authorization"]);
  assert.equal(app.extensionCalls.at(-1).origin, origin);
  assert.equal(app.backendCalls.length, 0);
});

test("an older batch-capable extension still reports the station and asks for an update when opening authorization", async () => {
  const app = browser({ extension(message) {
    if (message.action === "hello") return { ok: true, version: 9, batch: true };
    if (message.action === "batch_open") return { ok: false, code: "permission_required" };
    assert.fail(message.action);
  } });
  assert.equal((await app.run())[0].code, "permission_required");
  await assert.rejects(app.authorize(task), /请下载新版扩展.*重新加载/);
  assert.deepEqual(app.extensionCalls.map(item => item.action), ["hello", "batch_open", "hello"]);
});

test("parallel temporary sessions keep station accounts and close independently", async () => {
  const other = { ...task, origin: "https://other.example", connection_id: 6, station_id: 9 };
  const otherGroup = { ...group, id: "other", official_id: "other", name: "备用文本" };
  let release;
  const slowList = new Promise(resolve => { release = resolve; });
  let slowListing = true;
  const app = browser({ extension(message) {
    if (message.action === "hello") return { ...extension(message), batch_sync_parallel: true };
    assert.equal(message.batch_sync_parallel, true);
    const isSlow = message.origin === origin;
    const session = isSlow ? "slow-session" : "fast-session";
    if (message.action === "batch_open") return { ...extension(message), origin: message.origin, session };
    assert.equal(message.session, session);
    if (message.action === "list") {
      if (!isSlow) return listing({ origin: other.origin, account_id: "other-account", official_account_id: "43",
        groups: [otherGroup], present_groups: [otherGroup] });
      if (slowListing) { slowListing = false; return slowList; }
    }
    return extension(message);
  }, backend(path, data) {
    const isSlow = data.connection_id === task.connection_id;
    assert.equal(data.station_id, isSlow ? task.station_id : other.station_id);
    assert.equal(data.official_account_id, isSlow ? "42" : "43");
    assert.equal(data.groups[0].id, isSlow ? group.id : otherGroup.id);
    if (path.endsWith("reconcile")) return { results: [] };
    return { results: [{ group_id: data.group_ids[0], ok: true }] };
  } });
  assert.equal(await browser({ extension }).supportsParallel(), false);
  assert.equal(await app.supportsParallel(), true);
  const slow = app.run(undefined, task, true);
  const fast = app.run(undefined, other, true);
  assert.equal((await fast)[0].group_name, otherGroup.name);
  assert.deepEqual(app.extensionCalls.filter(call => call.action === "batch_close").map(call => call.session), ["fast-session"]);
  assert.ok(app.backendCalls.every(call => call.data.connection_id === other.connection_id));
  release(listing());
  assert.equal((await slow)[0].group_name, group.name);
  assert.deepEqual(app.extensionCalls.filter(call => call.action === "batch_close").map(call => call.session), ["fast-session", "slow-session"]);
});

test("incomplete catalogs keep all local configuration and skip reconciliation", async () => {
  const app = browser({ extension(message) {
    if (message.action === "list") return listing({ catalog_complete: false });
    return extension(message);
  } });
  assert.equal((await app.run())[0].status, "failed");
  assert.equal(app.backendCalls.length, 0);
  assert.equal(app.extensionCalls.at(-1).action, "batch_close");
});

test("blocked groups are only reported by reconciliation", async () => {
  const app = browser({ extension(message) {
    if (message.action === "list") return listing({ blocked_groups: [{ id: group.id, name: group.name, code: "group_blocked" }] });
    return extension(message);
  } });
  await app.run();
  assert.equal(app.backendCalls.length, 1);
  assert.equal(app.backendCalls[0].path, "/api/relay/browser/reconcile");
});

const nexoTask = { ...task, site_id: "nexotoken", origin: "https://www.nexotoken.net", name: "NexoToken" };
const nexoAccount = { account_id: "browser:nexotoken:account", official_account_id: "42" };

function nexoListing(extra = {}) {
  return listing({ site_id: nexoTask.site_id, origin: nexoTask.origin, station_name: nexoTask.name,
    ...nexoAccount, ...extra });
}

function nexoExtension(message) {
  if (["open", "resume", "batch_open"].includes(message.action)) {
    return { ok: true, site_id: nexoTask.site_id, origin: nexoTask.origin, session: "nexo-session" };
  }
  if (message.action === "list") return nexoListing();
  if (message.action === "close") return { ok: true };
  return extension(message);
}

async function clickNexoShortcut(app) {
  app.nodes.get("relay-browser-connect").listeners.click();
  await new Promise(setImmediate);
  const shortcut = app.nodes.get("browser-relay-shortcuts").children[0];
  assert.equal(shortcut.textContent, "同步 NexoToken");
  shortcut.listeners.click();
  await new Promise(setImmediate);
  assert.equal(app.nodes.get("browser-relay-close").disabled, false);
}

test("a station-row sync opens the matching imported-site shortcut without requiring a second selection", async () => {
  const app = browser({ extension: nexoExtension, backend(path) {
    if (path.endsWith("/sites")) return { sites: [nexoTask] };
    return { results: [] };
  } });
  app.syncStation(nexoTask.station_id);
  await new Promise(setImmediate);
  assert.equal(app.nodes.get("browser-relay-panel").hidden, true);
  assert.equal(app.nodes.get("browser-relay-title").textContent.startsWith("同步 NexoToken"), true);
  assert.equal(app.nodes.get("browser-relay-shortcuts").children[0].textContent, "同步 NexoToken");
  assert.match(app.nodes.get("browser-relay-message").textContent, /已保存/);
  assert.equal(app.stationCalls[0].action, "start");
  assert.equal(app.stationCalls.at(-1).action, "finish");
  assert.equal(app.progressCalls.some(item => item.station_id === nexoTask.station_id && item.active === true), true);
  assert.equal(app.progressCalls.some(item => item.station_id === nexoTask.station_id && item.action === "finish"), true);
});

test("first successful address import replaces the temporary row target and persists results on the station", async () => {
  const app = browser({ extension(message) {
    if (message.action === "hello") return { ok: true, version: 9, batch: true, authorization_recovery: true };
    if (message.action === "open") return { ok: true, site_id: task.site_id, origin, session: "new-session" };
    if (message.action === "list") return listing({ station_name: "新站点" });
    if (message.action === "close") return { ok: true };
    assert.fail(message.action);
  }, backend(path, data) {
    if (path.endsWith("/discover")) return { status: "supported", site_id: task.site_id, origin, gateway: origin,
      proof: "fixture-proof", name: "新站点", station_id: 0 };
    if (path.endsWith("/prepare")) return { connection_id: 55, station_id: 0, results: [{ group_id: group.id, ok: true }] };
    if (path.endsWith("/sync")) {
      assert.equal(data.station_id, undefined);
      return { connection_id: 55, station_id: 91, results: [{ group_id: group.id, name: group.name, ok: true, status: "added" }] };
    }
    assert.fail(path);
  } });
  app.nodes.get("browser-relay-address").value = origin;
  app.nodes.get("browser-relay-address-form").listeners.submit({ preventDefault() {} });
  await new Promise(setImmediate);
  await new Promise(setImmediate);
  await new Promise(setImmediate);
  const progress = app.progressCalls.filter(item => item.importId);
  assert.equal(progress.some(item => item.action === "start" && item.address === origin), true);
  assert.equal(progress.some(item => item.station_id === 91), true);
  assert.equal(app.stationCalls.some(item => item.action === "start" && item.connection_id === 55), true);
  const saved = app.stationCalls.find(item => item.action === "finish" && item.results);
  assert.equal(saved.connection_id, 55);
  assert.equal(saved.results[0].group_name, group.name);
  assert.equal(saved.results[0].status, "added");
});

function groupText(app) {
  return app.nodes.get("browser-relay-groups").children.flatMap((item) =>
    [item.textContent, ...item.children.map((child) => child.textContent)]).join(" ");
}

test("Sub2API import, shortcut and batch automatically verify both OpenAI groups even if the first lookup fails", async () => {
  const groups = [
    { id: "2", official_id: "2", name: "gpt不降智", multiplier: 0.01 },
    { id: "11", official_id: "11", name: "管理专属", multiplier: 999999 },
  ];
  const site = { ...task, site_id: "sub2api", name: "测试站" };
  const failure = "专用 Key 查询超时。";
  const skipped = "专用 Key 未返回 GPT 文本模型，已跳过。";
  for (const status of ["failed", "skipped"]) {
    for (const mode of ["import", "shortcut", "batch"]) {
      const keys = [];
      const app = browser({ extension(message) {
        if (["open", "batch_open"].includes(message.action)) return { ...site, ok: true, session: "sub2api-session" };
        if (message.action === "list") {
          assert.equal(message.sub2api_model_evidence, true);
          return listing({ site_id: site.site_id, account_id: "browser:sub2api:account", groups, present_groups: groups, keys: [...keys] });
        }
        if (message.action === "prepare") {
          const key = { id: String(keys.length + 1), group_id: message.group_id, name: message.name, usable: true };
          keys.push(key);
          return { ok: true, key, secret: "fixture-" + key.group_id };
        }
        return extension(message);
      }, backend(path, data) {
        if (path.endsWith("/sites")) return { sites: [site] };
        if (path.endsWith("/discover")) return { ...site, status: "verify_login", proof: "fixture",
          ...(mode === "import" ? { station_id: undefined, connection_id: undefined } : {}) };
        if (path.endsWith("/reconcile")) {
          assert.equal(data.present_groups.length, 2);
          return { results: [] };
        }
        const id = data.group_ids[0];
        if (path.endsWith("/prepare")) return { create: [{ group_id: id, name: "relaygauge-" + id }] };
        assert.ok(path.endsWith("/sync"));
        assert.equal(data.prepared_key.secret, "fixture-" + id);
        assert.ok(data.keys.some(key => key.group_id === id && key.id === data.prepared_key.id));
        const outcome = status === "skipped" ? { status, message: skipped } : { stage: "查询模型", error: failure };
        return { results: [id === "2" ? { group_id: id, ok: false, ...outcome } : { group_id: id, ok: true }] };
      } });
      if (mode === "batch") {
        const results = await app.run(undefined, site);
        assert.deepEqual(Array.from(results, item => item.status), [status, "updated"]);
        assert.equal(results[0].message, status === "skipped" ? skipped : failure);
        assert.ok(app.backendCalls.at(-1).path.endsWith("/reconcile"));
      } else {
        if (mode === "shortcut") {
          app.nodes.get("relay-browser-connect").listeners.click();
          await new Promise(setImmediate);
          app.nodes.get("browser-relay-shortcuts").children[0].listeners.click();
        } else {
          app.nodes.get("browser-relay-address").value = origin;
          app.nodes.get("browser-relay-address-form").listeners.submit({ preventDefault() {} });
        }
        await new Promise(setImmediate);
        const results = app.progressCalls.findLast(item => item.action === "finish").results;
        assert.deepEqual(Array.from(results, item => item.status), [status, "updated"]);
        assert.equal(results[0].message, status === "skipped" ? skipped : failure);
        assert.doesNotMatch(groupText(app), /已保存|超时|已跳过/);
      }
      assert.deepEqual(keys.map(key => key.group_id), ["2", "11"]);
    }
  }
});

test("NexoToken shortcut binds the existing station and reconciles an empty final directory", async () => {
  const app = browser({ extension(message) {
    if (message.action === "list") return nexoListing({ groups: [], present_groups: [] });
    return nexoExtension(message);
  }, backend(path, data) {
    if (path.endsWith("/sites")) return { sites: [{ ...nexoTask, account_id: nexoAccount.account_id }] };
    assert.equal(path, "/api/relay/browser/reconcile");
    assert.equal(data.connection_id, nexoTask.connection_id);
    assert.equal(data.station_id, nexoTask.station_id);
    assert.equal(data.account_id, nexoAccount.account_id);
    assert.equal(data.official_account_id, nexoAccount.official_account_id);
    assert.equal(data.catalog_complete, true);
    assert.equal(data.present_groups.length, 0);
    assert.equal(data.blocked_groups.length, 0);
    assert.equal(data.group_ids, undefined);
    return { results: [{ name: "旧分组", status: "unavailable", message: "远端已下掉此分组。" }] };
  } });
  await clickNexoShortcut(app);
  assert.equal(app.nodes.get("browser-relay-title").textContent, "同步 NexoToken");
  assert.match(JSON.stringify(app.stationCalls.at(-1).results), /旧分组.*远端已下掉此分组/);
  assert.equal(app.workbenchRefreshes, 1);
  assert.deepEqual(app.stationCalls.map(item => item.action), ["start", "finish"]);
  const reconcile = app.backendCalls.find(item => item.path.endsWith("reconcile"));
  assert.equal(reconcile.data.station_owner, app.stationCalls[0].owner);
  const lists = app.extensionCalls.filter((call) => call.action === "list");
  assert.equal(lists.length, 2);
  assert.ok(lists.every((call) => call.model_evidence && call.refresh_groups && call.expected_account_id === nexoAccount.account_id));
});

test("browser imports keep official GPT group details hidden while preserving status and required actions", () => {
  const section = indexSource.match(/<section[^>]*id="browser-relay-import"[^>]*>[\s\S]*?<\/section>/)?.[0] || "";
  assert.match(section, /\bhidden\b/);
  assert.doesNotMatch(section, /官网 GPT 文本分组|倍率|Key/);
  assert.match(indexSource, /id="browser-relay-message"[^>]*role="status"/);
  assert.match(indexSource, /id="browser-relay-connect-actions"/);
  assert.match(indexSource, /id="browser-relay-read"/);
  assert.match(indexSource, /id="browser-relay-group-actions"/);
  assert.match(indexSource, /id="browser-relay-models"/);
  assert.match(browserSource, /groupActions\.replaceChildren\(\.\.\.actions\)/);
  assert.match(browserSource, /progress\.hidden = true/);
});

test("station import exposes recovery controls without a disclosure or generation address editor", () => {
  const html = readFileSync(join(__dirname, "index.html"), "utf8");
  assert.doesNotMatch(html, /官网操作|browser-relay-access-point|station-generation-editor/);
  assert.doesNotMatch(appSource + browserSource, /station-generation-url|access_points/);
  assert.match(html, /href="\/browser-extension.zip"/);
  const app = browser({ extension });
  for (const id of ["browser-relay-detect", "browser-relay-open", "browser-relay-permission", "browser-relay-read"]) {
    assert.ok(html.includes(`id="${id}"`));
    assert.equal(typeof app.nodes.get(id).listeners.click, "function");
  }
});

test("manual station sync waits for the lease before reading the official catalog and Keys", async () => {
  let ready = false;
  let retry;
  const app = browser({
    stationLease({ action }) { return { ready: action === "start" && ready }; },
    timers: {
      setTimeout(callback, delay) {
        if (delay === 1200) {
          retry = callback;
          return;
        }
        return setTimeout(callback, delay);
      },
      clearTimeout,
    },
    extension(message) {
      if (message.action === "list") {
        assert.equal(ready, true);
        return nexoListing({ groups: [], present_groups: [] });
      }
      return nexoExtension(message);
    },
    backend(path) {
      if (path.endsWith("/sites")) return { sites: [{ ...nexoTask, account_id: nexoAccount.account_id }] };
      return { results: [] };
    },
  });
  app.nodes.get("relay-browser-connect").listeners.click();
  await new Promise(setImmediate);
  app.nodes.get("browser-relay-shortcuts").children[0].listeners.click();
  await new Promise(setImmediate);
  assert.deepEqual(app.stationCalls.map(item => item.action), ["start"]);
  assert.equal(app.extensionCalls.some(item => item.action === "list"), false);
  assert.match(app.nodes.get("browser-relay-message").textContent, /等待站点同步/);

  ready = true;
  retry();
  await new Promise(setImmediate);
  assert.deepEqual(app.stationCalls.map(item => item.action), ["start", "start", "finish"]);
  assert.equal(new Set(app.stationCalls.map(item => item.owner)).size, 1);
  assert.equal(app.backendCalls.at(-1).data.station_owner, app.stationCalls[0].owner);
});

test("reading again in a completed NexoToken shortcut refreshes saved rows and clears earlier reconciliation results", async () => {
  let newMultiplier = 2;
  let reconciled = false;
  const app = browser({ extension(message) {
    if (message.action === "list") return nexoListing({ groups: [{ ...group, multiplier: newMultiplier }] });
    return nexoExtension(message);
  }, backend(path, data) {
    if (path.endsWith("/sites")) return { sites: [nexoTask] };
    if (path.endsWith("/reconcile")) {
      if (reconciled) return { results: [] };
      reconciled = true;
      return { results: [{ name: "旧分组", status: "unavailable", message: "远端已下掉此分组。" }] };
    }
    assert.equal(data.groups[0].multiplier, newMultiplier);
    return { results: [{ group_id: group.id, ok: true }] };
  } });
  await clickNexoShortcut(app);
  assert.match(groupText(app), /倍率 ×2/);
  assert.equal(app.stationCalls.at(-1).results.at(-1).group_name, "旧分组");
  const read = app.nodes.get("browser-relay-read");
  assert.equal(read.hidden, false);
  newMultiplier = 3;
  read.listeners.click();
  await new Promise(setImmediate);
  assert.match(groupText(app), /倍率 ×3/);
  assert.doesNotMatch(groupText(app), /旧分组/);
  assert.equal(app.backendCalls.filter(({ path }) => path.endsWith("/sync")).length, 2);
});

test("NexoToken shortcut updates usable groups independently and shows blocked groups once", async () => {
  const unavailable = { ...group, id: "blocked", official_id: "blocked", name: "资格分组" };
  const failed = { ...group, id: "failed", official_id: "failed", name: "Key 分组" };
  const renamed = { ...group, name: "新名称", multiplier: 2 };
  const blocked = { id: unavailable.id, name: unavailable.name, code: "group_prerequisite" };
  const app = browser({ extension(message) {
    if (message.action === "list") return nexoListing({ groups: [failed, renamed],
      present_groups: [failed, renamed, unavailable], blocked_groups: [blocked] });
    return nexoExtension(message);
  }, backend(path, data) {
    if (path.endsWith("/sites")) return { sites: [nexoTask] };
    assert.equal(data.connection_id, nexoTask.connection_id);
    assert.equal(data.station_id, nexoTask.station_id);
    if (path.endsWith("/reconcile")) return { results: [{ group_id: blocked.id, ...blocked }] };
    if (data.group_ids[0] === failed.id) return { results: [{ group_id: failed.id, error: "专用 Key 验证失败。" }] };
    assert.equal(data.group_ids[0], renamed.id);
    return { results: [{ group_id: renamed.id, ok: true }] };
  } });
  await clickNexoShortcut(app);
  assert.deepEqual(app.backendCalls.slice(1).map(({ path }) => path.split("/").at(-1)),
    ["prepare", "prepare", "sync", "reconcile"]);
  const results = app.stationCalls.at(-1).results;
  assert.deepEqual(Array.from(results, item => [item.group_name, item.status]),
    [["Key 分组", "failed"], ["新名称", "updated"], ["资格分组", "skipped"]]);
  assert.match(results[0].message, /专用 Key 验证失败/);
  assert.match(results[2].message, /核对该分组的使用资格/);
  assert.doesNotMatch(groupText(app), /验证失败|已保存|使用资格/);
});

test("NexoToken shortcut keeps local groups when the final directory or account cannot be verified", async (t) => {
  for (const [name, final, expected] of [
    ["older extension", nexoListing({ catalog_complete: undefined, present_groups: undefined }), /请下载新版扩展/],
    ["incomplete directory", nexoListing({ groups: [], present_groups: [], catalog_complete: false }), /官网分组目录不完整/],
    ["changed account", nexoListing({ account_id: "other", official_account_id: "43" }), /官网登录账号已变更/],
    ["permission denied", { ok: false, code: "site_permission_denied" }, /官网拒绝了此操作/],
  ]) {
    await t.test(name, async () => {
      let listed = false;
      const app = browser({ extension(message) {
        if (message.action !== "list") return nexoExtension(message);
        if (listed) return final;
        listed = true;
        return nexoListing({ groups: [], present_groups: [] });
      }, backend(path) {
        assert.ok(path.endsWith("/sites"));
        return { sites: [nexoTask] };
      } });
      await clickNexoShortcut(app);
      assert.match(app.nodes.get("browser-relay-message").textContent, expected);
      assert.equal(app.backendCalls.length, 1);
      app.nodes.get("browser-relay-close").listeners.click();
    });
  }
});

test("NexoToken shortcut preserves the selected connection through resume and stops for a different saved account", async () => {
  let resumedContext;
  const app = browser({ extension(message) {
    if (message.action === "list") resumedContext = app.stored;
    return nexoExtension(message);
  }, backend(path, data) {
    if (path.endsWith("/sites")) return { sites: [nexoTask] };
    assert.equal(data.connection_id, nexoTask.connection_id);
    throw Object.assign(new Error("请使用原连接的同一官网账号。"), { status: 400 });
  } });
  await clickNexoShortcut(app);
  assert.equal(app.backendCalls.length, 2);
  assert.equal(app.backendCalls[1].path, "/api/relay/browser/prepare");
  assert.match(app.nodes.get("browser-relay-message").textContent, /使用原连接的同一官网账号/);
  const resumed = browser({ extension: nexoExtension, resumed: resumedContext, backend(path, data) {
    assert.equal(data.connection_id, nexoTask.connection_id);
    assert.equal(data.station_id, nexoTask.station_id);
    return { results: [{ group_id: group.id, ok: true }] };
  } });
  await new Promise(setImmediate);
  assert.deepEqual(resumed.backendCalls.map(({ path }) => path.split("/").at(-1)), ["prepare", "sync", "reconcile"]);
});

test("NexoToken address import does not reconcile an empty directory", async () => {
  const app = browser({ extension(message) {
    if (message.action === "list") {
      assert.equal(message.model_evidence, undefined);
      return nexoListing({ groups: [], present_groups: [] });
    }
    return nexoExtension(message);
  }, backend(path) {
    assert.equal(path, "/api/relay/browser/discover");
    return { status: "supported", site_id: nexoTask.site_id, station_id: nexoTask.station_id, name: nexoTask.name };
  } });
  app.nodes.get("browser-relay-address").value = nexoTask.origin;
  app.nodes.get("browser-relay-address-form").listeners.submit({ preventDefault() {} });
  await new Promise(setImmediate);
  assert.equal(app.backendCalls.length, 1);
  assert.equal(app.nodes.get("browser-relay-title").textContent, "导入 NexoToken");
});

test("NexoToken batch uses final model evidence and keeps per-group results", async () => {
  let refreshed = false;
  const downgraded = { ...group, id: "down", official_id: "down", name: "失去资格" };
  const starting = [downgraded, group];
  const app = browser({ extension(message) {
    if (message.action === "prepare") return { ok: false, code: "group_prerequisite" };
    if (message.action !== "list") return nexoExtension(message);
    assert.equal(message.model_evidence, true);
    if (message.refresh_groups && refreshed) return nexoListing({ groups: [group], present_groups: starting,
      blocked_groups: [{ id: downgraded.id, name: downgraded.name, code: "group_prerequisite" }] });
    refreshed = true;
    return nexoListing({ groups: starting, present_groups: starting });
  }, backend(path, data) {
    assert.equal(data.connection_id, nexoTask.connection_id);
    assert.equal(data.station_id, nexoTask.station_id);
    if (path.endsWith("/reconcile")) {
      assert.equal(data.blocked_groups[0].id, downgraded.id);
      return { results: [{ name: downgraded.name, status: "skipped" }] };
    }
    const [id] = data.group_ids;
    if (id === downgraded.id) return { create: [{ group_id: id, name: "relaygauge-fixture" }] };
    return { results: [{ group_id: id, ok: true, status: "multiplier_changed" }] };
  } });
  const results = await app.run(undefined, nexoTask);
  assert.deepEqual(Array.from(results, ({ group_name, status }) => [group_name, status]),
    [[group.name, "multiplier_changed"], [downgraded.name, "skipped"]]);
});

const shuaiTask = { ...task, site_id: "shuai", origin: "https://api.shuaiapi.com" };

function shuaiBatch({ initial, final, refresh = () => initial, prepare, backend }) {
  let firstList = true;
  return browser({ extension(message) {
    const site = { site_id: shuaiTask.site_id, origin: shuaiTask.origin };
    if (message.action === "batch_open") return { ...extension(message), ...site };
    if (message.action === "prepare") return prepare(message);
    if (message.action !== "list") return extension(message);
    let snapshot = refresh();
    if (message.refresh_groups) {
      snapshot = firstList ? initial : final;
      firstList = false;
    }
    return listing({ ...site, ...snapshot });
  }, backend });
}

test("Shuai batch uses the final catalog for groups that stop being syncable during preparation", async () => {
  const transitions = [
    ["Claude-Kiro 自营", "", ""],
    ["Claude-Only", "no_gpt_models", "skipped"],
    ["Missing-Models", "models_unverified", "models_pending"],
    ["GPT-编程专用", "group_prerequisite", "skipped"],
    ["Removed", "", "unavailable"],
  ];
  const changed = transitions.map(([id]) => ({ ...group, id, official_id: id, name: id }));
  const initialGroups = [...changed, group];
  const blocked = transitions.flatMap(([id, code]) => code ? [{ id, name: id, code }] : []);
  const app = shuaiBatch({
    initial: { groups: initialGroups, present_groups: initialGroups },
    final: { groups: [group], present_groups: initialGroups.filter(({ id }) => id !== "Removed"), blocked_groups: blocked },
    prepare({ group_id: id }) {
      return { ok: false, code: id === "GPT-编程专用" ? "group_prerequisite" : "group_unavailable" };
    },
    backend(path, data) {
      if (path.endsWith("reconcile")) {
        assert.ok(data.present_groups.some(({ id }) => id === "Claude-Kiro 自营"));
        assert.equal(data.present_groups.some(({ id }) => id === "Removed"), false);
        return { results: transitions.flatMap(([name, , status]) => status ? [{ name, status }] : []) };
      }
      const [id] = data.group_ids;
      if (path.endsWith("prepare") && id !== group.id) return { create: [{ group_id: id, name: "relaygauge-fixture" }] };
      assert.equal(id, group.id);
      return { results: [{ group_id: id, ok: true }] };
    },
  });
  const results = await app.run(undefined, shuaiTask);
  assert.deepEqual(Array.from(results, item => [item.group_name, item.status]), [
    [group.name, "updated"], ...transitions.flatMap(([name, , status]) => status ? [[name, status]] : []),
  ]);
  const page = controller({});
  const cells = stationCells(page, ["帅 API"]);
  page.context.applyRelaySyncState({ status: "completed", station_statuses: {1: {results}} });
  assert.match(cells()[0].children[0].textContent, /已跳过 · 2 项.*更新失败 · 1 项.*待处理 · 1 项/);
});

test("Shuai batch retries recovered groups by official ID and reports genuine Key failures", async () => {
  const recovered = { ...group, id: "recovered", official_id: "recovered", name: "官网原名" };
  const initiallyBlocked = { ...group, id: "blocked", official_id: "blocked", name: "恢复资格" };
  const goesEmpty = { ...group, id: "empty", official_id: "empty", name: "后续为空" };
  const draft = { name: "relaygauge-fixture" };
  let keyRevealed = false;
  const startingGroups = [recovered, group, goesEmpty];
  const finalGroups = [{ ...recovered, name: "官网新名" }, initiallyBlocked, group];
  const app = shuaiBatch({
    initial: { groups: startingGroups, present_groups: [...startingGroups, initiallyBlocked],
      blocked_groups: [{ id: initiallyBlocked.id, name: initiallyBlocked.name, code: "group_prerequisite" }] },
    final: { groups: finalGroups, present_groups: [...finalGroups, goesEmpty] },
    refresh: () => keyRevealed ? { groups: [recovered, group], present_groups: [...startingGroups, initiallyBlocked] }
      : { groups: startingGroups, present_groups: [...startingGroups, initiallyBlocked] },
    prepare({ group_id: id }) {
      if (id === goesEmpty.id) {
        keyRevealed = true;
        return { ok: true, key: { id: "7", group_id: id, name: draft.name, usable: true }, secret: "sk-fixture" };
      }
      return { ok: false, code: id === recovered.id ? "group_unavailable" : "key_unusable" };
    },
    backend(path, data) {
      if (path.endsWith("reconcile")) return { results: [] };
      assert.ok(path.endsWith("prepare"));
      return { create: [{ group_id: data.group_ids[0], ...draft }] };
    },
  });
  const results = await app.run(undefined, shuaiTask);
  assert.deepEqual(Array.from(results, item => [item.group_name, item.status]), [
    [group.name, "failed"], ["官网新名", "failed"], [initiallyBlocked.name, "failed"],
  ]);
  assert.match(results[0].message, /专用 Key 当前不可用/);
  assert.ok(results.slice(1).every(item => item.message.includes("立即更新")));
});

test("Shuai batch preserves the preparation error when it cannot verify the final account or catalog", async (t) => {
  for (const [name, final, message] of [
    ["catalog unavailable", { ok: false, code: "site_api_unavailable" }, /暂无法读取官网接口/],
    ["account changed", { account_id: "other-account" }, /账号已变更/],
  ]) {
    await t.test(name, async () => {
      const app = shuaiBatch({ initial: {}, final,
        prepare: () => ({ ok: false, code: "group_prerequisite" }),
        backend(path) {
          assert.ok(path.endsWith("prepare"));
          return { create: [{ group_id: group.id, name: "relaygauge-fixture" }] };
        },
      });
      const results = await app.run(undefined, shuaiTask);
      assert.deepEqual(Array.from(results, item => [item.kind, item.status]), [["group", "skipped"], ["station", "failed"]]);
      assert.match(results[0].message, /在官网核对.*使用资格/);
      assert.match(results[1].message, message);
    });
  }
});

test("a failed preparation does not prevent updating the remaining group", async () => {
  const otherGroup = { id: "secondary", official_id: "secondary", name: "备用组", multiplier: 2 };
  const app = browser({ extension(message) {
    if (message.action === "list") return listing({ groups: [group, otherGroup], present_groups: [group, otherGroup] });
    return extension(message);
  }, backend(path, data) {
    if (path.endsWith("prepare") && data.group_ids[0] === group.id) {
      return { results: [{ group_id: group.id, status: "failed", message: "专用 Key 不可用" }] };
    }
    if (path.endsWith("reconcile")) return { results: [] };
    assert.equal(data.group_ids[0], otherGroup.id);
    return { results: [{ group_id: otherGroup.id, ok: true, status: "updated" }] };
  } });
  assert.deepEqual(Array.from(await app.run(), item => item.status), ["failed", "updated"]);
});

test("an aborted opening still closes the batch session returned by the extension", async () => {
  let release;
  const opening = new Promise(resolve => { release = resolve; });
  const controller = new AbortController();
  const app = browser({ extension: message => message.action === "batch_open" ? opening : extension(message) });
  const run = app.run(controller.signal);
  await new Promise(setImmediate);
  controller.abort();
  release(extension({ action: "batch_open" }));
  await assert.rejects(run, { name: "AbortError" });
  assert.equal(app.extensionCalls.at(-1).action, "batch_close");
  assert.equal(app.backendCalls.length, 0);
});

test("creating a key sends its secret only to the backend sync request", async () => {
  const secret = "sk-test-secret";
  const key = { id: "17", group_id: group.id, name: "relaygauge-dedicated", usable: true };
  let prepared = false;
  const app = browser({ extension(message) {
    if (message.action === "prepare") {
      prepared = true;
      return { ok: true, key, secret };
    }
    if (message.action === "list") return listing({ keys: prepared ? [key] : [] });
    return extension(message);
  }, backend(path, data) {
    if (path.endsWith("prepare")) return { create: [{ group_id: group.id, name: key.name }] };
    if (path.endsWith("sync")) {
      assert.equal(data.prepared_key.secret, secret);
      assert.equal(data.keys[0].id, key.id);
      return { results: [{ group_id: group.id, ok: true, message: "已更新" }] };
    }
    return { results: [] };
  } });
  const results = await app.run();
  assert.equal(JSON.stringify(results).includes(secret), false);
  assert.equal(JSON.stringify(app.extensionCalls).includes(secret), false);
  assert.equal(JSON.stringify(app.backendCalls.filter(call => !call.path.endsWith("sync"))).includes(secret), false);
});

function rateExtension(message) {
  if (message.action === "hello") return { ...extension(message), rate_limit_recovery: true };
  if (message.action === "model_start") return { ok: true, permit: "permit" };
  if (message.action === "model_finish") {
    assert.equal(message.permit, "permit");
    return { ok: true };
  }
  return extension(message);
}

const fastTimers = {
  setTimeout(callback, delay) {
    return setTimeout(callback, delay === 90000 || delay === 8000 ? delay : 0);
  }, clearTimeout,
};

test("a limited fifth model query resumes that group and preserves the other 35 results", async () => {
  const groups = Array.from({ length: 36 }, (_, i) => ({ id: String(i), official_id: String(i), name: "组" + i }));
  const synced = [];
  const app = browser({
    timers: fastTimers,
    extension(message) {
      if (message.action === "list") return listing({ groups, present_groups: groups });
      return rateExtension(message);
    },
    backend(path, data) {
      if (path.endsWith("/reconcile")) return { results: [] };
      const [id] = data.group_ids;
      if (path.endsWith("/sync")) {
        synced.push(id);
        if (synced.length === 5) return { results: [{ group_id: id, code: "site_rate_limited", retry_until: Date.now() + 60000 }] };
      }
      return { results: [{ group_id: id, ok: true }] };
    },
  });
  const results = await app.run();
  assert.equal(results.length, 36);
  assert.ok(results.every(item => item.status === "updated"));
  assert.deepEqual(synced, ["0", "1", "2", "3", "4", ...groups.slice(4).map(item => item.id)]);
  assert.equal(app.cooldowns[0].progress.processed_groups, 4);
  assert.equal(app.cooldowns[0].progress.total_groups, 36);
  assert.equal(app.cooldowns.at(-1).progress, null);
  const limited = app.extensionCalls.findIndex(call => call.outcome === "site_rate_limited");
  assert.equal(app.extensionCalls[limited + 1].refresh_groups, true);
  assert.equal(app.extensionCalls.filter(call => call.action === "model_finish").length, 37);
});

test("three recoveries, a long cooldown or a legacy extension terminate once without reconciliation", async () => {
  for (const mode of ["persistent", "long", "legacy"]) {
    const app = browser({ timers: fastTimers, extension(message) {
      if (message.action === "list") return { ok: false, code: "site_rate_limited",
        ...(mode === "long" ? { retry_until: Date.now() + 300000 } : {}) };
      return mode === "legacy" ? extension(message) : rateExtension(message);
    } });
    const results = await app.run();
    assert.equal(results.length, 1);
    assert.equal(results[0].status, "rate_limited");
    assert.equal(results[0].recoveries, mode === "persistent" ? 3 : 0);
    if (mode === "legacy") assert.match(results[0].message, /1\.9\.0/);
    if (mode === "long") assert.ok(results[0].retry_until > Date.now() + 200000);
    assert.equal(app.backendCalls.length, 0);
    assert.equal(app.extensionCalls.at(-1).action, "batch_close");
  }
});

test("stop and lease cancellation interrupt the cooldown without another request", async () => {
  for (const stop of [true, false]) {
    const ctrl = new AbortController();
    const app = browser({ extension(message) {
      if (message.action === "list") return { ok: false, code: "site_rate_limited" };
      return rateExtension(message);
    } });
    const run = app.run(ctrl.signal);
    await new Promise(setImmediate);
    if (stop) {
      app.cooldowns[0].stop();
      assert.match((await run)[0].message, /已停止/);
    } else {
      ctrl.abort();
      await assert.rejects(run, { name: "AbortError" });
    }
    assert.equal(app.cooldowns.at(-1).progress, null);
    assert.equal(app.extensionCalls.filter(c => c.action === "list").length, 1);
  }
});

test("manual sync recovers the final catalog without repeating a completed group", async () => {
  let lists = 0;
  const app = browser({ timers: fastTimers, extension(message) {
    if (message.action === "list" && ++lists === 3) return { ok: false, code: "site_rate_limited" };
    if (["hello", "model_start", "model_finish"].includes(message.action)) return rateExtension(message);
    return nexoExtension(message);
  }, backend(path) {
    if (path.endsWith("/sites")) return { sites: [nexoTask] };
    if (path.endsWith("/reconcile")) return { results: [] };
    return { results: [{ group_id: group.id, ok: true }] };
  } });
  app.syncStation(nexoTask.station_id);
  await new Promise(resolve => setTimeout(resolve, 20));
  assert.equal(app.cooldowns[0].progress.processed_groups, 1);
  assert.equal(app.backendCalls.filter(c => c.path.endsWith("/sync")).length, 1);
  assert.equal(app.backendCalls.filter(c => c.path.endsWith("/reconcile")).length, 1);
  assert.equal(app.stationCalls.at(-1).results[0].status, "updated");
});

function controller({ initial, request, execute, supportsParallel, timers = [], loadState = async () => {} }) {
  const nodes = new Map();
  const window = {
    relaygaugeBrowserBatch: execute,
    relaygaugeSupportsParallelBatch: supportsParallel,
    setTimeout(callback, delay) { const timer = { callback, delay }; timers.push(timer); return timer; },
    clearTimeout(timer) { if (timer) timer.cleared = true; },
  };
  const context = {
    window, URL, Date, crypto: webcrypto, AbortController, request,
    relaySyncUpdates: null, relaySyncState: initial, relaySyncStart: null, relayBrowserRun: null, relaySyncTimer: null, relaySyncReadNumber: 0,
    relayImportProgress: new Map(),
    byId(id) { if (!nodes.has(id)) nodes.set(id, node()); return nodes.get(id); },
    dateLabel() { return ""; }, element(tag, className, textContent) {
      return Object.assign(node(), { tag, className, textContent });
    },
    loadState, showActionMessage() {},
  };
  context.byId("relay-sync-start").dataset.hasStations = "true";
  const start = appSource.indexOf("const relayResultStyles =");
  const end = appSource.indexOf("function renderState(", start);
  vm.createContext(context);
  vm.runInContext(appSource.slice(start, end), context);
  return { context, window, nodes, timers };
}

function stationCells(app, names) {
  Object.assign(app.context, {
    stations: names.map((name, i) => ({id: i + 1, name})),
    stationWebsite: () => "", stationGroups: () => [],
    workspaceDataPage: "stations", stationDialog: {open: false}, dateLabel: value => value,
  });
  return () => app.nodes.get("station-rows").children.map(row => row.children[3]);
}

test("first-time imports show a temporary station row, then transfer progress to the saved station", () => {
  const app = controller({ initial: { status: "idle", station_statuses: {} }, request: async () => ({ status: "idle", station_statuses: {} }) });
  app.context.stations = [];
  app.context.stationGroups = () => [];
  app.context.stationWebsite = value => value;
  app.context.window.relaygaugeBrowserRelayProgress({ importId: "import-1", action: "start", address: "https://relay.example", stage: "识别站点", message: "正在检查站点信息", active: true });
  let rows = app.nodes.get("station-rows").children;
  assert.equal(rows.length, 1);
  assert.match(rows[0].children[0].children[1].textContent, /relay\.example/);
  assert.match(rows[0].children[3].children[0].textContent, /正在检查站点信息/);
  assert.equal(rows[0].children[4].children.length, 2);

  app.context.window.relaygaugeBrowserRelayProgress({ importId: "import-1", station_id: 21, name: "测试站", website: "https://relay.example", stage: "查询模型", message: "文本组", active: true });
  app.context.stations = [{ id: 21, name: "测试站", official_url: "https://relay.example" }];
  app.context.renderStationList();
  rows = app.nodes.get("station-rows").children;
  assert.equal(rows.length, 1);
  assert.match(rows[0].children[3].children[0].textContent, /查询模型 · 文本组/);

  app.context.relaySyncState = { status: "idle", station_statuses: { 21: { results: [{ kind: "group", group_name: "文本组", status: "updated" }], updated_at: new Date().toISOString() } } };
  app.context.window.relaygaugeBrowserRelayProgress({ importId: "import-1", action: "finish", station_id: 21, active: false, complete: true });
  assert.match(app.nodes.get("station-rows").children[0].children[3].children[0].textContent, /更新成功/);
});

test("a failed import before station creation remains available for retry or removal", () => {
  const app = controller({ initial: { status: "idle", station_statuses: {} } });
  const retries = [];
  app.context.window.relaygaugeRetryRelayImport = value => retries.push(value);
  app.context.stations = [];
  app.context.stationGroups = () => [];
  app.context.stationWebsite = value => value;
  app.context.window.relaygaugeBrowserRelayProgress({ importId: "failed-import", address: "https://relay.example",
    stage: "识别站点", message: "暂时无法识别", isError: true, active: false });
  let row = app.nodes.get("station-rows").children[0];
  assert.match(row.children[3].children[0].textContent, /暂时无法识别/);
  row.children[4].children[0].listeners.click();
  assert.deepEqual(retries, ["https://relay.example"]);
  row.children[4].children[1].listeners.click();
  assert.equal(app.nodes.get("station-rows").children.length, 0);
});

test("browser import controls expand within the stations page instead of opening a dialog", () => {
  const html = readFileSync(join(__dirname, "index.html"), "utf8");
  assert.doesNotMatch(html, /relay-sync-(panel|status|progress|results|active)/);
  assert.match(html, /id="relay-sync-start"[^]*?<\/header>\s*<section [^>]*id="browser-relay-panel"[^]*?<\/section>\s*<section [^>]*aria-labelledby="station-list-title"/);
  assert.doesNotMatch(html, /<dialog[^>]*id="browser-relay-dialog"/);
});

test("station rows group identical failures, expose group names and filter actionable stations",()=>{
 const app=controller({initial:{job_id:"batch",status:"completed",processed:2,total:2,results:[
  {station_id:7,station_name:"云影",kind:"group",group_name:"甲",status:"failed",message:"官网接口超时"},
  {station_id:7,station_name:"云影",kind:"group",group_name:"乙",status:"failed",message:"官网接口超时"},
  {station_id:8,station_name:"健康站",kind:"station",status:"updated"},
 ]}});
 app.context.stations=[{id:7,name:"云影",official_url:"https://cloud.example"},{id:8,name:"健康站",official_url:"https://ok.example"}];
 app.context.stationGroups=()=>[];
 app.context.stationWebsite=value=>value;
 app.context.renderStationList();
 const rows=app.nodes.get("station-rows").children;
 assert.equal(rows.length,2);
 const badge=rows[0].children[3].children[0];
 assert.equal(badge.textContent,"待处理 · 2 项");
 badge.listeners.click();
 const detail=rows[0].children[3].children[1];
 assert.equal(detail.hidden,false);
 assert.match(detail.children[0].children[0].textContent,/2 项/);
 assert.match(detail.children[0].children.at(-1).textContent,/甲、乙/);
 app.nodes.get("station-result-filters").children[1].listeners.click();
 assert.equal(app.nodes.get("station-rows").children.length,2);
 assert.equal(app.nodes.get("station-rows").children[1].hidden,true);
});

test("single station retry carries station ID and source batch ID",async()=>{
 const app=controller({initial:{job_id:"batch-old",status:"completed",results:[]},request:async(_path,data)=>{assert.equal(data.station_id,7);assert.equal(data.job_id,"batch-old");return {job_id:"retry-job",status:"running",results:[],total:1,processed:0,active_stations:[]};}});
 await app.context.startRelaySync(7);
});

test("legacy station rows omit saved target-channel results", () => {
  const app = controller({});
  const cells = stationCells(app, ["示例站"]);
  app.context.applyRelaySyncState({ status: "completed", results: [
    { station_name: "示例站", status: "added" },
    { station_name: "示例站", status: "channel_pending" },
    { station_name: "示例站", kind: "channel", status: "failed" },
  ] });
  assert.equal(cells()[0].children[0].textContent, "有变化 · 1 项");
  assert.equal(cells()[0].children[1].children.length, 1);
});

test("batch errors clear on recovery and leave saved results untouched", async () => {
  const app = controller({ request: async () => { throw new Error("无法启动"); } });
  const cells = stationCells(app, ["示例站"]);
  await app.context.startRelaySync();
  const error = app.nodes.get("station-sync-error");
  assert.equal(error.textContent, "无法启动");
  const station_statuses = {1: {results: [{status: "updated"}]}};
  app.context.applyRelaySyncState({status: "error", error: "批次已中断。", station_statuses});
  assert.equal(error.textContent, "更新失败：批次已中断。");
  assert.equal(cells()[0].children[0].textContent, "更新成功");
  app.context.applyRelaySyncState({status: "idle", station_statuses});
  assert.equal(error.hidden, true);
});

test("an observing tab shows each active station and refreshes completed results during a batch", async () => {
  const running = { status: "running", job_id: "job-1", total: 4, processed: 0, active_stations: [
    { connection_id: 1, station_name: "慢站", group_name: "专用分组" },
    { connection_id: 2, station_name: "快站" },
    { connection_id: 3, station_name: "浏览器站", group_name: "文本" },
  ] };
  let snapshot = running;
  let refreshes = 0;
  const app = controller({ initial: null, request: async path => {
    assert.equal(path, "/api/relay/sync/status");
    return snapshot;
  }, loadState: async () => { refreshes += 1; } });
  const cells = stationCells(app, ["慢站", "快站", "浏览器站", "下一站"]);
  const labels = () => cells().map(cell => cell.children[0]?.textContent || cell.textContent);
  await app.context.readRelaySync();
  assert.equal(refreshes, 0);
  assert.deepEqual(labels(), ["更新中… · 专用分组", "更新中…", "更新中… · 文本", "暂无更新记录"]);
  assert.equal(app.nodes.get("relay-sync-start").disabled, true);

  snapshot = { ...running, processed: 1, active_stations: [
    running.active_stations[0], running.active_stations[2], { connection_id: 4, station_name: "下一站" },
  ], results: [{ kind: "station", status: "updated", station_name: "快站" }] };
  await app.context.readRelaySync();
  assert.deepEqual(labels(), ["更新中… · 专用分组", "更新成功", "更新中… · 文本", "更新中…"]);
  snapshot = { ...snapshot, active_stations: [...snapshot.active_stations] };
  await app.context.readRelaySync();
  assert.equal(refreshes, 1);
  assert.equal(app.timers.filter(timer => !timer.cleared && timer.delay === 1200).length, 1);
});

test("station progress uses IDs and falls back only to unambiguous legacy names", () => {
  const app = controller({});
  const cells = stationCells(app, ["同名", "同名", "旧版站点"]);
  const legacy = { status: "running", current_station: "旧版站点", current_group: "基础组" };
  app.context.applyRelaySyncState(legacy);
  assert.equal(cells()[2].children[0].textContent, "更新中… · 基础组");
  app.context.applyRelaySyncState({...legacy, active_stations: [{station_name: "同名"}, {station_id: 2, group_name: "甲"}], retry_station_id: 2});
  assert.equal(cells()[0].textContent, "暂无更新记录");
  assert.equal(cells()[1].children[0].textContent, "重试中… · 甲");
  assert.equal(cells()[2].textContent, "暂无更新记录");
  app.window.relaygaugeStationSyncProgress(1, true, "乙");
  assert.equal(cells()[0].children[0].textContent, "更新中… · 乙");
});

test("a paused browser lease keeps polling until active server stations finish", async () => {
  let state = { status: "paused", job_id: "job-1", total: 2, processed: 0,
    active_stations: [{ connection_id: 2, station_name: "服务端站点" }] };
  let offline = false;
  const app = controller({ request: async () => {
    if (offline) throw new Error("连接中断");
    return state;
  } });
  const cells = stationCells(app, ["服务端站点"]);
  await app.context.readRelaySync();
  assert.equal(cells()[0].children[0].textContent, "更新中…");
  assert.equal(app.nodes.get("relay-sync-start").disabled, false);
  assert.equal(app.timers.filter(timer => !timer.cleared).length, 1);

  offline = true;
  await app.context.readRelaySync();
  assert.match(app.nodes.get("station-sync-error").textContent, /连接中断/);
  assert.equal(app.timers.filter(timer => !timer.cleared).length, 1);
  offline = false;
  state = { ...state, processed: 1, active_stations: [], results: [{ station_name: "服务端站点", status: "updated" }] };
  await app.context.readRelaySync();
  assert.equal(cells()[0].children[0].textContent, "更新成功");
  assert.equal(app.nodes.get("station-sync-error").hidden, true);
  assert.equal(app.timers.filter(timer => !timer.cleared && timer.delay === 30000).length, 1);
});

test("reading status never starts a browser executor and paused state exposes resume", async () => {
  let calls = 0;
  const app = controller({ initial: null, request: async () => ({ status: "paused", job_id: "job-1" }),
    execute: async () => { calls += 1; } });
  await app.context.readRelaySync();
  assert.equal(calls, 0);
  assert.equal(app.nodes.get("relay-sync-start").textContent, "继续更新");
  assert.equal(app.nodes.get("relay-sync-start").disabled, false);
});

test("an explicit resume retries only the completion request when its response is lost", async () => {
  const running = { status: "running", job_id: "job-1" };
  const calls = [];
  let finishes = 0;
  let executed = 0;
  const app = controller({ initial: { ...running, status: "paused" }, request: async (path, data) => {
    calls.push({ path, data });
    if (path.endsWith("start")) return running;
    if (path.endsWith("claim")) return { task };
    if (path.endsWith("finish") && ++finishes === 1) throw new Error("请求中断");
    return finishes === 2 ? { ...running, status: "completed" } : running;
  }, execute: async () => { executed += 1; return [{ status: "updated" }]; } });
  await app.context.startRelaySync();
  await app.context.relayBrowserRun?.finished;
  assert.equal(executed, 1);
  const attempts = calls.filter(call => call.path.endsWith("finish"));
  assert.equal(attempts.length, 2);
  assert.deepEqual(attempts[0].data, attempts[1].data);
});

test("an older batch-capable extension runs two browser stations one at a time", async () => {
  const other = { ...task, connection_id: 6 };
  const pending = [task, other];
  const executing = [];
  const running = { status: "running", job_id: "job-1", browser_parallel: false };
  let completed = 0;
  let release;
  const first = new Promise(resolve => { release = resolve; });
  const legacy = browser({ extension });
  const app = controller({ supportsParallel: legacy.supportsParallel, request: async (path, data) => {
    if (path.endsWith("start")) {
      assert.deepEqual(Object.keys(data), ["owner"]);
      assert.ok(data.owner);
      return { ...running, browser_owned: true };
    }
    if (path.endsWith("claim")) {
      assert.equal(data.browser_parallel, undefined);
      return { task: pending.shift() };
    }
    if (path.endsWith("finish")) {
      completed += 1;
      return {};
    }
    return { ...running, status: completed === 2 ? "completed" : "running" };
  }, execute: async (station, { parallel }) => {
    assert.equal(parallel, false);
    executing.push(station.connection_id);
    if (station.connection_id === task.connection_id) await first;
    return [{ status: "updated" }];
  } });
  await app.context.startRelaySync();
  await new Promise(setImmediate);
  assert.deepEqual(executing, [task.connection_id]);
  const finished = app.context.relayBrowserRun.finished;
  release();
  await finished;
  assert.deepEqual(executing, [task.connection_id, other.connection_id]);
  assert.equal(completed, 2);
});

test("the clicked page renews one owner every eight seconds and finishes the station", async () => {
  const running = { status: "running", job_id: "job-1" };
  const calls = [];
  let release;
  const work = new Promise(resolve => { release = resolve; });
  const app = controller({ initial: running, request: async (path, data) => {
    calls.push({ path, data });
    if (path.endsWith("claim")) return { task };
    if (path.endsWith("status")) return { status: "completed", job_id: "job-1" };
    return {};
  }, execute: async () => work });
  const run = app.context.runRelayBrowserSync(running, "owner-1");
  await new Promise(setImmediate);
  const heartbeat = app.timers.find(timer => timer.delay === 8000);
  assert.ok(heartbeat);
  heartbeat.callback();
  await new Promise(setImmediate);
  release([{ status: "updated", group_name: "文本" }]);
  await run;
  const claims = calls.filter(call => call.path.endsWith("claim"));
  assert.equal(claims.length, 2);
  assert.equal(claims[0].data.owner, "owner-1");
  assert.equal(claims[0].data.owner, claims[1].data.owner);
  const finished = calls.find(call => call.path.endsWith("finish"));
  assert.equal(finished.data.owner, claims[0].data.owner);
  assert.equal(finished.data.connection_id, task.connection_id);
  assert.equal(app.context.relayBrowserRun, null);
});

test("an expired lease aborts browser work without submitting completion", async () => {
  const running = { status: "running", job_id: "job-1" };
  let claims = 0;
  let finished = false;
  let release;
  const work = new Promise(resolve => { release = resolve; });
  const app = controller({ initial: running, request: async path => {
    if (path.endsWith("claim")) return { task: ++claims === 1 ? task : null };
    if (path.endsWith("finish")) finished = true;
    return { status: "paused", job_id: "job-1" };
  }, execute: async () => work });
  const run = app.context.runRelayBrowserSync(running, "owner-1");
  await new Promise(setImmediate);
  app.timers.find(timer => timer.delay === 8000).callback();
  await new Promise(setImmediate);
  release([]);
  await run;
  assert.equal(finished, false);
  assert.equal(app.context.relayBrowserRun, null);
});

test("the clicked page renews each browser station while faster mixed results are displayed", async () => {
  const slow = { ...task, station_name: "慢站" };
  const fast = { ...task, station_id: 9, connection_id: 6, station_name: "快站" };
  const server = { connection_id: 7, station_name: "服务端站点" };
  const running = { status: "running", job_id: "job-1", browser_parallel: true, total: 3 };
  const unclaimed = [slow, fast];
  const active = new Map([slow, fast, server].map(item => [item.connection_id, item]));
  const results = [];
  const execution = new Map();
  const claims = [];
  const finishes = [];
  let owner;
  function complete(station, status) {
    active.delete(station.connection_id);
    results.push({ kind: "station", station_name: station.station_name, status });
  }
  const app = controller({ supportsParallel: async () => true, request: async (path, data) => {
    if (path.endsWith("start")) {
      assert.equal(data.browser_parallel, true);
      assert.ok(data.owner);
      owner = data.owner;
      return { ...running, browser_owned: true };
    }
    if (path.endsWith("claim")) {
      claims.push(data);
      assert.equal(data.owner, owner);
      assert.equal(data.browser_parallel, true);
      return { task: data.connection_id ? active.get(data.connection_id) : unclaimed.shift() };
    }
    if (path.endsWith("finish")) {
      assert.equal(data.owner, owner);
      finishes.push(data);
      if (active.has(data.connection_id)) complete(active.get(data.connection_id), data.results[0].status);
      if (finishes.length === 1) throw new Error("首次完成响应丢失");
      return {};
    }
    assert.ok(path.endsWith("status"));
    return { ...running, status: active.size ? "running" : "completed", processed: results.length,
      active_stations: [...active.values()], results: [...results] };
  }, execute: (station, options) => new Promise(resolve => {
    execution.set(station.connection_id, { resolve, ...options });
  }) });
  await app.context.startRelaySync();
  await new Promise(setImmediate);
  assert.deepEqual([...execution.keys()], [slow.connection_id, fast.connection_id]);
  assert.ok([...execution.values()].every(options => options.parallel && options.owner === owner));
  assert.notEqual(execution.get(slow.connection_id).signal, execution.get(fast.connection_id).signal);
  const waiting = { retry_until: Date.now() + 30000, processed_groups: 4, total_groups: 36, recoveries: 1 };
  stationCells(app, []);
  app.window.relaygaugeStationCooldown(slow.station_id, waiting, () => {});
  for (const heartbeat of app.timers.filter(timer => !timer.cleared && timer.delay === 8000)) heartbeat.callback();
  await new Promise(setImmediate);
  assert.deepEqual(claims.filter(claim => claim.connection_id).map(claim => claim.connection_id), [slow.connection_id, fast.connection_id]);

  assert.deepEqual(JSON.parse(JSON.stringify(claims.find(claim => claim.connection_id === slow.connection_id).cooldown)), waiting);
  assert.equal(claims.find(claim => claim.connection_id === fast.connection_id).cooldown, undefined);
  app.window.relaygaugeStationCooldown(slow.station_id, null);
  const finished = app.context.relayBrowserRun.finished;
  execution.get(fast.connection_id).resolve([{ status: "failed" }]);
  await new Promise(setImmediate);
  complete(server, "updated");
  await app.context.readRelaySync();
  assert.equal(execution.get(slow.connection_id).signal.aborted, false);
  assert.deepEqual(app.context.relaySyncState.active_stations.map(row => row.station_name), [slow.station_name]);
  assert.deepEqual(finishes[0], finishes[1]);
  assert.equal(app.context.relaySyncState.processed, 2);

  execution.get(slow.connection_id).resolve([{ status: "updated" }]);
  await finished;
  assert.deepEqual(finishes.map(item => item.connection_id), [fast.connection_id, fast.connection_id, slow.connection_id]);
  assert.equal(app.nodes.get("relay-sync-start").textContent, "立即更新");
});

test("losing a parallel station lease cancels only that station and discards its late result", async () => {
  const healthy = { ...task, connection_id: 6 };
  const pending = [task, healthy];
  const running = { status: "running", job_id: "job-1", browser_parallel: true };
  const work = new Map();
  const reports = [];
  const app = controller({ initial: running, request: async (path, data) => {
    if (path.endsWith("claim")) {
      if (data.connection_id === task.connection_id) return { task: null };
      if (data.connection_id === healthy.connection_id) return { task: healthy };
      return { task: pending.shift() };
    }
    if (path.endsWith("finish")) {
      reports.push(data.connection_id);
      return {};
    }
    return { ...running, status: reports.length ? "paused" : "running" };
  }, execute: (station, { signal }) => new Promise(resolve => {
    work.set(station.connection_id, { resolve, signal });
  }) });
  const run = app.context.runRelayBrowserSync(running, "owner-1");
  await new Promise(setImmediate);
  for (const heartbeat of app.timers.filter(timer => !timer.cleared && timer.delay === 8000)) heartbeat.callback();
  await new Promise(setImmediate);
  assert.equal(work.get(task.connection_id).signal.aborted, true);
  assert.equal(work.get(healthy.connection_id).signal.aborted, false);
  work.get(task.connection_id).resolve([{ status: "updated" }]);
  work.get(healthy.connection_id).resolve([{ status: "updated" }]);
  await run;
  assert.deepEqual(reports, [healthy.connection_id]);
  assert.equal(app.nodes.get("relay-sync-start").textContent, "继续更新");
});

test("leaving the page aborts unfinished work and explicit resume uses a new owner", async () => {
  const slow = { ...task, station_name: "未完成" };
  const alreadyDone = { ...task, connection_id: 6, station_name: "已完成" };
  const running = { status: "running", job_id: "job-1", browser_parallel: true, total: 2 };
  const owners = [];
  const reports = [];
  const results = [];
  let snapshot = running;
  let pending = [];
  let oldSignal;
  let deliverOldResult;
  const app = controller({ supportsParallel: async () => true, request: async (path, data) => {
    if (path.endsWith("start")) {
      owners.push(data.owner);
      pending = owners.length === 1 ? [slow, alreadyDone] : [slow];
      snapshot = { ...snapshot, status: "running" };
      return { ...snapshot, browser_owned: true };
    }
    if (path.endsWith("claim")) return { task: pending.shift() };
    if (path.endsWith("finish")) {
      reports.push(data);
      results.push({ kind: "station", status: "updated", station_name: data.connection_id === slow.connection_id ? slow.station_name : alreadyDone.station_name });
      snapshot = { ...snapshot, processed: results.length, results: [...results], status: results.length === 2 ? "completed" : "running" };
      return {};
    }
    return snapshot;
  }, execute: async (station, options) => {
    if (station.connection_id !== slow.connection_id || options.owner !== owners[0]) return [{ status: "updated" }];
    oldSignal = options.signal;
    return new Promise(resolve => { deliverOldResult = resolve; });
  } });
  await app.context.startRelaySync();
  await new Promise(setImmediate);
  const prior = app.context.relayBrowserRun.finished;
  assert.deepEqual(reports.map(item => item.connection_id), [alreadyDone.connection_id]);

  app.context.stopRelayBrowserSync();
  assert.equal(oldSignal.aborted, true);
  snapshot = { ...snapshot, status: "paused" };
  await app.context.readRelaySync();
  assert.equal(app.nodes.get("relay-sync-start").textContent, "继续更新");
  await app.context.startRelaySync();
  deliverOldResult([{ status: "failed" }]);
  await prior;
  await new Promise(setImmediate);
  await app.context.relayBrowserRun?.finished;

  assert.equal(owners.length, 2);
  assert.notEqual(owners[0], owners[1]);
  assert.deepEqual(reports.map(item => [item.connection_id, item.owner]), [[alreadyDone.connection_id, owners[0]], [slow.connection_id, owners[1]]]);
  assert.equal(app.nodes.get("relay-sync-start").textContent, "立即更新");
});

test("a duplicate start response leaves browser execution with the page that started the job", async () => {
  const running = { status: "running", job_id: "job-1", browser_parallel: true };
  const calls = [];
  const app = controller({ supportsParallel: async () => true, request: async path => {
    calls.push(path);
    return path.endsWith("start") ? { ...running, browser_owned: false } : running;
  }, execute: () => assert.fail("observer executed a browser station") });
  await app.context.startRelaySync();
  assert.deepEqual(calls, ["/api/relay/sync/start", "/api/relay/sync/status"]);
  assert.equal(app.context.relayBrowserRun, null);
});

test("manual shortcut records group changes without copying account or key data", async () => {
  const app = browser({ extension: nexoExtension, backend(path) {
    if (path.endsWith("/sites")) return { sites: [nexoTask] };
    if (path.endsWith("/reconcile")) return { results: [] };
    return { results: [{ group_id: group.id, ok: true, status: "multiplier_changed", old_value: "1", new_value: "2", key: "private" }] };
  } });
  await clickNexoShortcut(app);
  const {results} = app.stationCalls.at(-1);
  assert.equal(results.length, 1);
  assert.equal(results[0].status, "multiplier_changed");
  assert.equal(results[0].new_value, "2");
  assert.doesNotMatch(JSON.stringify(results), /private|account_id|session/);
});

test("manual shortcut saves a login failure before reading groups", async () => {
  const app = browser({ extension(message) {
    if (message.action === "open") return { ok: false, code: "login_required" };
    return nexoExtension(message);
  }, backend() { return { sites: [nexoTask] }; } });
  await clickNexoShortcut(app);
  assert.equal(app.stationCalls.at(-1).results[0].code, "login_required");
});

test("station timestamps refresh in place and use Beijing calendar days", () => {
  const {context} = controller({});
  const now = Date.parse("2026-12-18T12:00:00+08:00");
  for (const [minutes, expected] of [[0,"刚刚更新"], [3,"3分钟前更新"], [60,"1小时前更新"], [721,"昨天更新"], [4320,"3天前更新"]]) {
    assert.equal(context.stationTimeLabel(now - minutes * 60000, false, now), expected);
  }
  context.dateLabel = () => "2026/12/18 11:57:00";
  context.Date = class extends Date { static now() { return now; } };
  const time = context.stationTime("2026-12-18T11:57:00+08:00", "批次时间");
  assert.equal(time.title, "批次时间 · 2026/12/18 11:57:00");
  context.workspaceDataPage = "stations";
  context.document = { querySelectorAll: () => [time] };
  context.Date.now = () => now + 60000;
  context.refreshStationTimes();
  assert.equal(time.textContent, "4分钟前更新");
});

test("latest station snapshots survive a new batch and update filters independently", () => {
  const app = controller({});
  Object.assign(app.context, { stations: [{id: 7, name: "测试站"}], stationWebsite: () => "", stationGroups: () => [],
    workspaceDataPage: "stations", stationDialog: {open: false}, dateLabel: value => value });
  const now = Date.parse("2026-12-18T12:00:00+08:00");
  app.context.Date = class extends Date { static now() { return now; } };
  const state = { job_id: "old", status: "completed", results: [{station_id: 7, status: "added"}],
    station_statuses: {7: {source: "manual", updated_at: "2026-12-18T11:57:00+08:00", last_success_at: "2026-12-17T23:00:00+08:00",
      results: [{kind: "station", status: "failed"}]}} };
  app.context.applyRelaySyncState(state);
  const cell = () => app.nodes.get("station-rows").children[0].children[3];
  assert.deepEqual(cell().children.slice(-2).map(node => node.textContent), ["3分钟前更新", "上次成功 · 昨天"]);
  assert.equal(app.nodes.get("station-result-filters").children[1].textContent, "待处理 1");
  assert.equal(app.nodes.get("station-result-filters").children[2].textContent, "有变化 0");
  app.context.applyRelaySyncState({job_id: "new", status: "running", active_stations: [{station_id: 7}]});
  assert.equal(cell().children[0].textContent, "更新中…");
  assert.equal(cell().children.at(-1).textContent, "上次成功 · 昨天");
  app.context.applyRelaySyncState({...state, station_statuses: {7: {source: "manual", updated_at: "2026-12-18T12:00:00+08:00", results: [{status:"updated"}]}}});
  assert.equal(cell().children[0].textContent, "更新成功");
  assert.equal(app.nodes.get("station-result-filters").children[1].textContent, "待处理 0");
});

test("station summary distinguishes successful, skipped and failed Key checks", () => {
  const app = controller({});
  const cells = stationCells(app, ["示例站"]);
  app.context.applyRelaySyncState({ status: "completed", station_statuses: { 1: { results: [
    { status: "updated", group_name: "甲", old_value: "1×", new_value: "1×" },
    { status: "updated", group_name: "乙", old_value: "2×", new_value: "2×" },
    { status: "skipped", group_name: "丙", message: "无 GPT 文本模型" },
    { status: "failed", group_name: "丁", message: "官网超时" },
  ] } } });
  const [badge, detail] = cells()[0].children;
  assert.equal(badge.textContent, "已更新 · 2 项 · 已跳过 · 1 项 · 更新失败 · 1 项");
  assert.equal(detail.children.length, 3);
  assert.ok(detail.children.some(line => line.children.at(-1).textContent === "甲、乙"));
});

test("rate-limited stations show progress, a countdown, stop control and remain actionable", () => {
  const retryUntil = Date.now() + 60000;
  const app = controller({ initial: { status: "running", active_stations: [{ station_id: 1,
    cooldown: { retry_until: retryUntil, processed_groups: 4, total_groups: 36, recoveries: 1 } }] } });
  const cells = stationCells(app, ["云影 API"]);
  let stopped = 0;
  app.window.relaygaugeStationCooldown(1,
    { retry_until: retryUntil, processed_groups: 4, total_groups: 36, recoveries: 1 }, () => stopped++);
  const cell = cells()[0];
  assert.match(cell.children[0].textContent, /已处理 4 \/ 36 组/);
  assert.equal(cell.children[1].textContent, "1 分 0 秒后自动继续");
  const row = app.nodes.get("station-rows").children[0];
  const stop = row.children[4].children.find(item => item.textContent === "停止同步");
  assert.ok(stop);
  stop.listeners.click();
  assert.equal(stopped, 1);
  assert.equal(row.dataset.actionable, "true");
});

test("terminal rate limit is a single actionable result and retains its retry explanation", () => {
  const app = controller({ initial: { status: "completed", station_statuses: { 1: {
    source: "manual", updated_at: "2026-12-18T12:00:00+08:00", last_success_at: "2026-12-17T12:00:00+08:00",
    results: [{ kind: "station", status: "rate_limited", code: "site_rate_limited",
      processed_groups: 4, total_groups: 36, recoveries: 3, retry_until: Date.parse("2026-12-18T12:00:30+08:00"),
      message: "官网限流，已完成 4 / 36 组，最早可重试时间 12:00:30。" }],
  } } } });
  const getCells = stationCells(app, ["云影 API"]);
  app.context.renderStationList();
  const cell = getCells()[0];
  assert.equal(cell.children[0].textContent, "限流待重试");
  assert.match(cell.children[2].textContent, /最早可重试时间/);
  cell.children[0].listeners.click();
  assert.match(cell.children[1].children[0].children[1].textContent, /已完成 4 \/ 36 组/);
  assert.match(cell.children.at(-1).textContent, /上次成功/);
  assert.equal(app.nodes.get("station-rows").children[0].dataset.actionable, "true");

  app.context.relaySyncState.station_statuses[1].results[0].message = "官网限流，请更新至 1.9.0 或更高版本的扩展后重试。";
  app.context.renderStationList();
  assert.match(getCells()[0].children[2].textContent, /更新至 1\.9\.0/);
  app.context.relaySyncState.station_statuses[1].results[0].message = "已停止该站同步，冷却结束后可重试。";
  app.context.renderStationList();
  assert.match(getCells()[0].children[2].textContent, /已停止该站同步/);
});


test("legacy prerequisite results count as skipped and preserve the group and reason", () => {
  const app = controller({});
  const cells = stationCells(app, ["帅 API"]);
  const message = "请在官网核对该分组的使用资格、协议或押金要求。";
  app.context.applyRelaySyncState({ status: "completed", station_statuses: { 1: { results: [
    { status: "prerequisite_pending", group_name: "GPT-编程专用", message },
  ] } } });
  const [badge, detail] = cells()[0].children;
  assert.equal(badge.textContent, "已跳过 · 1 项");
  assert.deepEqual(Array.from(detail.children[0].children, item => item.textContent), ["已跳过 · 1 项", message, "GPT-编程专用"]);
  assert.equal(app.nodes.get("station-result-filters").children[1].textContent, "待处理 0");
});

test("a second shortcut cannot change the station of an in-flight sync", async () => {
  let resume;
  const wait = new Promise(resolve => { resume = resolve; });
  const app = browser({ extension: nexoExtension, async backend(path) {
    if (path.endsWith("/sites")) return { sites: [nexoTask] };
    if (path.endsWith("/reconcile")) return { results: [] };
    await wait;
    return { results: [{ group_id: group.id, ok: true }] };
  } });
  app.syncStation(nexoTask.station_id);
  await new Promise(setImmediate);
  app.syncStation(nexoTask.station_id + 1);
  resume();
  await new Promise(setImmediate);
  assert.ok(app.progressCalls.every(item => item.station_id === nexoTask.station_id));
  assert.equal(app.progressCalls.filter(item => item.action === "finish").length, 1);
});

test("failure to persist a shortcut result never reports a successful completion", async () => {
  const app = browser({ extension: nexoExtension, stationLease(data) {
    if (data.action === "finish") throw new Error("保存失败");
    return { ready: true };
  }, backend(path) {
    if (path.endsWith("/sites")) return { sites: [nexoTask] };
    if (path.endsWith("/reconcile")) return { results: [] };
    return { results: [{ group_id: group.id, ok: true }] };
  } });
  await clickNexoShortcut(app);
  assert.ok(app.progressCalls.some(item => item.isError && item.message.includes("保存同步结果失败")));
  assert.equal(app.progressCalls.some(item => item.action === "finish" && !item.isError), false);
  assert.equal(app.progressCalls.at(-1).active, false);
});

test("after an interrupted Key creation, verify the catalog and account before continuing", async () => {
  for (const changed of [false, true]) {
    const key = { id: "17", group_id: group.id, name: "relaygauge-dedicated", usable: true };
    let writes = 0, syncs = 0;
    const app = browser({ timers: fastTimers, extension(message) {
      if (message.action === "prepare") {
        writes++;
        return { ok: false, code: "site_rate_limited" };
      }
      if (message.action === "list" && writes) {
        assert.equal(message.refresh_groups, true);
        return listing({ keys: [key], official_account_id: changed ? "43" : "42" });
      }
      return rateExtension(message);
    }, backend(path, data) {
      if (path.endsWith("prepare") && !data.keys.length) return { create: [{ group_id: group.id, name: key.name }] };
      if (path.endsWith("reconcile")) return { results: [] };
      if (path.endsWith("sync")) syncs++;
      return { results: [{ group_id: group.id, ok: true }] };
    } });
    const results = await app.run();
    assert.equal(writes, 1);
    assert.equal(syncs, changed ? 0 : 1);
    assert.equal(results[0].kind, changed ? "station" : "group");
    assert.equal(app.backendCalls.some(call => call.path.endsWith("reconcile")), !changed);
  }
});

test("paced station status shows compact progress, automatic countdown and a continue action", () => {
  const retryUntil = Date.now() + 65000;
  const app = controller({ initial: { status: "completed", browser_stations: { 1: { pending: true } },
    station_statuses: { 1: { source: "manual", results: [
      { kind: "station", status: "paced", code: "site_paced", processed_groups: 30,
        total_groups: 36, retry_until: retryUntil, message: "等待官网敏感接口额度。" },
    ] } } } });
  const cells = stationCells(app, ["云影 API"]);
  let continued;
  let fullSync;
  app.context.window.relaygaugeSyncRelayStation = (id, force) => {
    if (force) fullSync = id;
    else continued = id;
  };
  app.context.window.relaygaugeStationCooldown(1, {
    retry_until: retryUntil, processed_groups: 30, total_groups: 36, paced: true, automatic: true,
  }, () => {});
  const row = app.nodes.get("station-rows").children[0];
  assert.match(cells()[0].children[0].textContent, /低频核验/);
  assert.match(cells()[0].children[0].textContent, /已处理 30 \/ 36 组，剩余 6 组/);
  assert.equal(cells()[0].children.at(-1).textContent, "1 分 5 秒后自动继续");
  const actions = row.children[4].children;
  const resume = actions.find(button => button.textContent === "继续同步");
  assert.ok(resume);
  resume.listeners.click();
  assert.equal(continued, 1);
  const forced = actions.find(button => button.textContent === "强制全量同步");
  assert.ok(forced);
  forced.listeners.click();
  assert.equal(fullSync, 1);
  assert.match(cells()[0].children.find(item => item.className === "station-result-message").textContent,
    /等待官网敏感接口额度/);
});

test("auto-resume readiness follows relay sync ownership and terminal paced results expose continue", () => {
  const app = controller({ initial: { status: "idle" } });
  assert.equal(app.window.relaygaugeAutoResumeReady(), true);
  app.context.relaySyncState = { status: "paused", active_stations: [{ station_id: 1 }] };
  assert.equal(app.window.relaygaugeAutoResumeReady(), false);
  app.context.relaySyncState = { status: "idle" };
  app.context.relaySyncStart = {};
  assert.equal(app.window.relaygaugeAutoResumeReady(), false);
  app.context.relaySyncStart = null;

  const cells = stationCells(app, ["云影 API"]);
  app.context.relaySyncState = { status: "completed", browser_stations: { "1": { pending: true } },
    station_statuses: { "1": { source: "batch", results: [
      { kind: "station", status: "paced", code: "site_paced", processed_groups: 30,
        total_groups: 36, message: "等待下一批次额外核验。" },
    ] } } };
  app.context.renderStationList();
  assert.equal(app.nodes.get("station-rows").children[0].children[4].children[0].textContent, "继续同步");
  assert.match(cells()[0].children[0].textContent, /低频核验/);
});

test("proactive batch restores completed groups, verifies local Keys first and releases a paced station", async () => {
  const groups = [group, {id:"new",official_id:"new",name:"新增"}, {id:"skip",official_id:"skip",name:"其他"}];
  const calls = [];
  const app = browser({
    extension(message) {
      if (message.action === "hello") return {...rateExtension(message), proactive_sync:true};
      if (message.action === "list") return listing({groups,present_groups:groups});
      return rateExtension(message);
    },
    backend(path, data) {
      calls.push([data.sync_mode,data.group_ids?.[0]]);
      if (data.sync_mode === "plan") return {sync_run:"run",order:[group.id,"new"],
        results:[{group_id:"skip",status:"skipped",name:"其他"}]};
      assert.equal(data.sync_run,"run");
      if (data.group_ids[0] === "new") return {wait_until:Date.now()+110000};
      return {results:[{group_id:group.id,ok:true}]};
    }
  });
  const results = await app.run();
  try {
    assert.deepEqual(Array.from(results,item=>item.status),["skipped","updated","paced"]);
    assert.equal(results.at(-1).code,"site_paced");
    assert.equal(results.at(-1).processed_groups,2);
    assert.equal(app.cooldowns[0].progress.automatic,true);
    assert.equal(app.extensionCalls.at(-1).action,"batch_close");
    assert.equal(app.extensionCalls.filter(item=>item.action==="prepare").length,0);
    assert.deepEqual(calls,[["plan",undefined],["work",group.id],["work",group.id],["work","new"]]);
  } finally { app.cooldowns[0]?.stop(); }
});

test("a proactive batch finishes a fully cached plan without querying models", async () => {
  const calls=[];
  const app=browser({
    extension(message) {
      if (message.action==="hello") return {...rateExtension(message),proactive_sync:true};
      return extension(message);
    },
    backend(path,data) {
      calls.push(data.sync_mode || "reconcile");
      if(data.sync_mode==="plan") return {sync_run:"run",results:[{group_id:group.id,name:group.name,status:"skipped"}]};
      if(data.sync_mode==="finish") assert.equal(data.sync_run,"run");
      return {results:[]};
    }
  });
  assert.deepEqual(Array.from(await app.run(),item=>item.status),["skipped"]);
  assert.deepEqual(calls,["plan","reconcile","finish"]);
});

test("a long cooldown resumes the same manual run without repeating force-full", async t => {
  const now = Date.now();
  let resumeTimer;
  const plans = [];
  const app = browser({
    timers: {
      setTimeout(callback, delay) {
        if (delay > 120000) { resumeTimer = callback; return; }
        return setTimeout(callback, delay);
      }, clearTimeout,
    },
    extension(message) {
      if (message.action === "hello") return { ...rateExtension(message), proactive_sync: true };
      if (message.action.startsWith("model_")) return rateExtension(message);
      return nexoExtension(message);
    },
    backend(path, data) {
      if (path.endsWith("/sites")) return { sites: [nexoTask] };
      if (data.sync_mode === "plan") {
        plans.push([data.force_full, data.resume_run]);
        return { sync_run: "original", order: [group.id] };
      }
      if (data.sync_mode === "limited") return { wait_until: now + 300000 };
      if (path.endsWith("/sync") && plans.length === 1) {
        return { results: [{ code: "site_rate_limited", retry_until: now + 300000 }] };
      }
      if (data.sync_mode === "work") return { results: [{ group_id: group.id, ok: true }] };
      return { results: [] };
    },
  });
  app.syncStation(nexoTask.station_id, true);
  await new Promise(setImmediate);
  assert.equal(app.stationCalls.at(-1).results.at(-1).status, "rate_limited");
  assert.equal(app.stored, null);
  t.mock.method(Date, "now", () => now + 301000);
  resumeTimer();
  await new Promise(setImmediate);
  assert.deepEqual(plans, [[true, ""], [false, "original"]]);
  assert.equal(app.backendCalls.at(-1).data.sync_mode, "finish");
  assert.equal(app.stationCalls.at(-1).results[0].status, "updated");
});

for (const target of [task, shuaiTask]) {
  test(target.site_id + " retry keeps recovery_only and requires site-specific extension support", async () => {
    for (const supported of [true, false]) {
      const app = browser({
        extension(message) {
          if (message.action === "hello") return { ...rateExtension(message), proactive_sync: true, newapi_retry_missing: target !== task || supported,
            shuai_retry_missing: target === shuaiTask && supported };
          if (message.action === "prepare") return { ok: false, code: "retry_uncertain", stage: "prepare" };
          if (["list", "batch_open"].includes(message.action)) {
            return { ...rateExtension(message), site_id: target.site_id, origin: target.origin };
          }
          return rateExtension(message);
        },
        backend(path, data) {
          if (data.sync_mode === "plan") return { sync_run: "run", order: [group.id] };
          if (data.sync_mode === "work") return { create: [{ group_id: group.id, name: "original", retry_missing: true, recovery_only: true }] };
          return { results: [] };
        }
      });
      const results = await app.run(undefined, target);
      const requests = app.extensionCalls.filter(item => item.action === "prepare");
      assert.equal(requests.length, supported ? 1 : 0);
      if (supported) assert.ok(requests[0].retry_missing && requests[0].recovery_only);
      assert.match(results[0].message, supported ? /按原名补建/ : target === task ? /1\.10\.1/ : /1\.11\.2/);
    }
  });
}

test("personal token import bypasses the extension and clears the password field", async () => {
  const app = browser({ extension });
  const method = app.nodes.get("relay-import-method");
  method.value = "personal";
  method.listeners.change();
  app.nodes.get("browser-relay-address").value = origin;
  const token = app.nodes.get("relay-access-token");
  token.value = "nap_fixture";
  await app.nodes.get("browser-relay-address-form").listeners.submit({ preventDefault() {} });
  assert.equal(app.backendCalls[0].path, "/api/relay/access/save");
  assert.equal(app.backendCalls[0].data.access_token, "nap_fixture");
  assert.equal(app.backendCalls[0].data.address, origin);
  assert.equal(token.value, "");
  assert.equal(app.nodes.get("relay-access-feedback").textContent, "");
  assert.equal(app.extensionCalls.length, 0);
  assert.equal(app.stored, null);
});

test("NexoToken import, shortcut and batch skip unpriced marketplace once without preparing a Key", async () => {
  const market = { id: "marketplace", official_id: "marketplace", name: "商家渠道" };
  const blocked = { id: market.id, name: market.name, code: "marketplace_multiplier_unavailable" };
  for (const mode of ["import", "shortcut", "batch", "lost quote"]) {
    let reads = 0;
    const app = browser({ extension(message) {
      if (message.action !== "list") return nexoExtension(message);
      if (mode === "lost quote" && !reads++) return nexoListing({ groups: [market, group], present_groups: [market, group] });
      return nexoListing({ present_groups: [market, group], blocked_groups: [blocked] });
    }, backend(path, data) {
      if (path.endsWith("/discover")) return { status: "supported", site_id: "nexotoken", origin: nexoTask.origin };
      if (path.endsWith("/sites")) return { sites: [nexoTask] };
      if (path.endsWith("/reconcile")) {
        assert.equal(data.blocked_groups[0].id, market.id);
        return { results: [{ ...blocked, group_id: market.id, status: "skipped", message: "商家渠道暂未提供统一计费倍率，已跳过并保留原配置。" }] };
      }
      assert.equal(data.group_ids[0], group.id);
      return { connection_id: 5, station_id: 8, results: [{ group_id: group.id, name: group.name, ok: true }] };
    } });
    let results;
    if (mode === "import") {
      app.nodes.get("browser-relay-address").value = nexoTask.origin;
      app.nodes.get("browser-relay-address-form").listeners.submit({ preventDefault() {} });
      await new Promise(setImmediate);
    } else if (mode === "shortcut") await clickNexoShortcut(app);
    else results = await app.run(undefined, nexoTask);
    results ??= app.stationCalls.at(-1)?.results;
    assert.deepEqual(Array.from(results, x => [x.group_name, x.status]), [[group.name, "updated"], [market.name, "skipped"]], mode);
    assert.match(results[1].message, /统一计费倍率/);
    assert.ok(!app.extensionCalls.some(m => m.action === "prepare"));
  }
});

test("NexoToken final quote changes preserve one result and defer recovered quotes to the next run", async () => {
  const market = { id: "marketplace", official_id: "marketplace", name: "商家渠道", multiplier: 0.25 };
  const blocked = { id: market.id, name: market.name, code: "marketplace_multiplier_unavailable" };
  for (const batch of [false, true]) for (const recovered of [false, true]) {
    let reads = 0;
    const app = browser({ extension(message) {
      if (message.action !== "list") return nexoExtension(message);
      const priced = recovered ? ++reads > 1 : ++reads <= 2;
      return nexoListing({ groups: priced ? [market] : [], present_groups: [market], blocked_groups: priced ? [] : [blocked] });
    }, backend(path, data) {
      if (path.endsWith("/sites")) return { sites: [nexoTask] };
      if (path.endsWith("/reconcile")) return { results: data.blocked_groups.map(g => ({ ...g, group_id: g.id, status: "skipped" })) };
      assert.equal(recovered, false);
      return { results: [{ group_id: market.id, name: market.name, ok: true, status: "updated" }] };
    } });
    if (!batch) await clickNexoShortcut(app);
    const results = batch ? await app.run(undefined, nexoTask) : app.stationCalls.at(-1).results;
    assert.deepEqual(Array.from(results, x => x.status), [recovered ? "skipped" : "updated"]);
    if (recovered) assert.match(results[0].message, /下次同步/);
  }
});

test("a slow quote page can become ready after ten seconds, and always closes", async () => {
  let reads = 0;
  const app = browser({
    timers: { setTimeout(fn, ms) { if (ms < 8000) queueMicrotask(fn); }, clearTimeout() {} },
    extension(message) {
      if (message.action !== "quote_check") return extension(message);
      return ++reads <= 10 ? { ok: false, code: "not_ready" } : listing();
    },
  });
  assert.equal((await app.readQuotes(task)).groups[0].multiplier, 1);
  assert.equal(app.extensionCalls.at(-1).action, "batch_close");
});

test("quote check explains the failing step and names unverified groups in the station row", async () => {
  for (const [failure, expected] of [
    ["site_permission_denied", /官网拒绝/],
    ["device_verification_required", /设备验证/],
    ["not_ready", /页面.*加载/],
    ["site_timeout", /超时/],
    ["missing_quote", /福利组.*保留/],
  ]) {
    const window = { relaygaugeQuoteCapability: async () => true, relaygaugeReadQuotes: async () => listing() };
    const messages = [];
    let done = false;
    vm.runInNewContext(readFileSync(join(__dirname, "relay-quotes.js"), "utf8"), {
      window, hasLoaded: false, workspaceDataPage: "stations", renderStationList() {},
      showActionMessage(text) { messages.push(text); },
      element(tag, className, text) { return Object.assign(node(), { textContent: text }); },
      async request(path) {
        if (path.endsWith("status")) return [{ ...task, failure: done ? failure : "" }];
        if (path.endsWith("claim")) return { task };
        assert.ok(path.endsWith("finish"));
        done = true;
        return { failure, verified: 7, missing: failure === "missing_quote" ? ["福利组"] : [] };
      },
    });
    await window.relaygaugeSyncQuote(task.station_id);
    assert.match(messages.at(-1), expected);
    const result = node();
    window.relaygaugeRenderQuote({ id: task.station_id }, result, node(), false);
    assert.match(result.children[0].children.at(-1).textContent, expected);
  }
});

test("NexoToken token import locks the origin and submits reuse-only mode without the extension", async () => {
  const app = browser({extension});
  const method = app.nodes.get("relay-import-method");
  method.value = "nexotoken";
  method.listeners.change();
  const address = app.nodes.get("browser-relay-address");
  assert.equal(address.value, "https://www.nexotoken.net");
  assert.equal(address.readOnly, true);
  const token = app.nodes.get("relay-access-token");
  token.value = "nexo_pat_fixture";
  app.nodes.get("relay-access-reuse-only").checked = true;
  await app.nodes.get("browser-relay-address-form").listeners.submit({preventDefault() {}});
  assert.equal(app.backendCalls[0].path, "/api/relay/access/save");
  assert.deepEqual({...app.backendCalls[0].data}, {provider: "nexotoken", access_token: "nexo_pat_fixture", reuse_only: true});
  assert.equal(token.value, "");
  assert.equal(app.extensionCalls.length, 0);
  assert.equal(app.stored, null);
  assert.equal(address.readOnly, false);
});

test("station settings keep connection controls while site egress stays in model routes", () => {
  const markup = indexSource.match(/<dialog [^>]*id="station-dialog"[\s\S]*?<\/dialog>/)[0];
  assert.doesNotMatch(markup, /分组模型|role="tab|station-group-search|groups-editor|station-proxy-editor|station-generation-editor/);
  assert.match(markup, /<section [^>]*id="station-panel-connection"(?![^>]*hidden)[^>]*>\s*<h3 [^>]*>连接设置<\/h3>/);
  const app = controller({ initial: { status: "idle", newapi_access: [
    { station_id: 2, connection_id: 7, verified_ms: 1, issue: "令牌失效" },
  ] } });
  stationCells(app, ["正常站", "需更新站"]);
  const dialog = node();
  Object.assign(app.context, {
    stationDialog: dialog, activeStation: null, stationDialogReturnFocus: null,
  });
  vm.runInContext(appSource.slice(appSource.indexOf("async function changePersonalAccess"),
    appSource.indexOf("const defaultModelDialog =")), app.context);
  app.context.renderStationList();
  const settings = i => app.nodes.get("station-rows").children[i].children[4].children.at(-1);
  settings(0).listeners.click();
  assert.equal(dialog.open, true);
  assert.equal(app.context.stationDialogHasChanges(), false);
  app.context.closeStationDialog();
  assert.equal(dialog.open, false);
  settings(1).listeners.click();
  assert.equal(dialog.open, true);
  assert.equal(app.context.stationDialogHasChanges(), false);
  assert.equal(app.nodes.get("station-access-editor").hidden, false);
  assert.match(app.nodes.get("station-access-editor").children[0].textContent, /New API 访问令牌/);
  assert.doesNotMatch(app.nodes.get("station-access-editor").children[1].textContent, /查账|用量|usage:read/);
  app.context.closeStationDialog();
  assert.equal(app.nodes.get("station-access-editor").children.length, 0);
});

test("NexoToken connection settings retain the server sync route across batch updates", async () => {
  const state = {status:"idle", nexotoken_access:[{provider:"nexotoken", connection_id:7, station_id:1, verified_ms:1, reuse_only:true}]};
  const calls = [];
  const app = controller({ initial:state, request:async (path,data) => {calls.push({path,data});return state;} });
  vm.runInContext(appSource.slice(appSource.indexOf("async function changePersonalAccess"),appSource.indexOf("function openStationForm(")),app.context);
  app.context.applyRelaySyncState({status:"idle"});
  app.context.renderAccessEditor({id:1});
  const editor=app.nodes.get("station-access-editor");
  assert.equal(editor.hidden,false);
  assert.match(editor.children[0].textContent,/NexoToken 全局访问令牌/);
  assert.doesNotMatch(editor.children[1].textContent,/查账/);
  assert.ok(editor.children.some(n=>n.children.some(c=>c.type==="checkbox"&&c.checked)));
  assert.equal(app.window.relaygaugeSyncPersonal(1,true),true);
  assert.equal(calls[0].path,"/api/relay/access/sync");
  assert.deepEqual({...calls[0].data},{connection_id:7,force_full:true});
});

test("NexoToken settings explain a deferred sync and refresh quote status after saving", async () => {
  const view = {provider:"nexotoken", connection_id:7, station_id:1, verified_ms:0};
  const state = {status:"paused", nexotoken_access:[view]};
  const calls = [];
  const app = controller({initial:state, request:async (path,data) => {
    calls.push({path,data});
    return path.endsWith("/save") ? {sync_deferred:true} : state;
  }});
  let refreshed = 0;
  app.window.relaygaugeRefreshQuoteStatus = async () => { refreshed++; };
  vm.runInContext(appSource.slice(appSource.indexOf("async function changePersonalAccess"),appSource.indexOf("function openStationForm(")),app.context);
  app.context.renderAccessEditor({id:1});
  const editor = app.nodes.get("station-access-editor");
  editor.querySelector = () => editor.children.at(-1);
  const [token, , save] = editor.children[2].children;
  token.value = "nexo_pat_fixture";
  editor.children[3].children[0].checked = true;
  await save.listeners.click();
  assert.equal(calls[0].data.reuse_only, true);
  assert.equal(token.value, "");
  assert.match(editor.children.at(-1).textContent, /已保存.*继续更新/);
  assert.equal(refreshed, 1);
});

test("paused token rows offer batch resume and restore single sync after completion", async () => {
  const state = {status:"paused", job_id:"old", browser_stations:{1:{}},
    nexotoken_access:[{station_id:1, connection_id:7, verified_ms:1}],
    newapi_access:[{connection_id:9, origin, verified_ms:1}],
    station_statuses:{1:{results:[{kind:"station", status:"failed"}]}}};
  const calls = [];
  const app = controller({initial:state, request:async (path,data) => {
    calls.push({path,data});
    return {...state, status:"completed", browser_owned:false};
  }});
  const cells = stationCells(app, ["NexoToken", "扩展站点"]);
  app.context.renderStationList();
  const actions = i => app.nodes.get("station-rows").children[i].children[4].children;
  assert.equal(actions(0)[0].textContent, "重试");
  assert.equal(actions(0)[0].disabled, true);
  assert.equal(actions(0)[1].disabled, true);
  assert.equal(actions(1)[0].disabled, false);
  assert.equal(actions(2)[0].disabled, true);
  const note = cells()[0].children.at(-1);
  assert.match(note.textContent, /批量更新已暂停/);
  note.children[0].listeners.click();
  await new Promise(resolve => setImmediate(resolve));
  assert.equal(calls[0].path, "/api/relay/sync/start");
  assert.equal(calls[0].data.station_id, undefined);
  assert.equal(actions(0)[0].disabled, false);
  assert.equal(actions(0)[1].disabled, false);
  assert.equal(actions(2)[0].disabled, false);
});

test("token sync errors stay on the originating row across status polling", async () => {
  const state = {status:"idle", nexotoken_access:[{station_id:1, connection_id:7, verified_ms:1}]};
  const app = controller({initial:state, request:async path => {
    if (path.endsWith("/sync")) throw new Error("无法发起同步");
    return state;
  }});
  vm.runInContext(appSource.slice(appSource.indexOf("async function changePersonalAccess"),appSource.indexOf("function openStationForm(")),app.context);
  const cells = stationCells(app, ["NexoToken", "其他"]);
  app.window.relaygaugeSyncPersonal(1,false);
  assert.match(cells()[0].children[0].textContent, /正在发起同步/);
  await new Promise(resolve => setImmediate(resolve));
  await app.context.readRelaySync();
  app.context.renderStationList();
  assert.equal(cells()[0].children.at(-1).textContent, "无法发起同步");
  assert.equal(cells()[1].children.length, 0);
});

test("extension label reports installed manifest version independently of bridge version", async () => {
  for (const [reply, expected] of [
    [{ ok: true, version: 9, extension_version: "1.12.0" }, "扩展 v1.12.0"],
    [{ ok: true, version: 8 }, "扩展已连接 · 版本未知"],
    [null, "扩展未连接"],
  ]) {
    const app = browser({ extension: () => reply });
    await app.detectVersion();
    assert.equal(app.nodes.get("relay-extension-version").textContent, expected);
  }
});

test("current group is one-based and paused row resumes only its station", async () => {
  const group = { pending: true, processed_groups: 3, total_groups: 21, group_name: "文本组", stage: "同步模型" };
  const state = { status: "paused", job_id: "original", paused_stations: [1, 2], browser_stations: {1: group},
    newapi_access: [{station_id:1,connection_id:7,verified_ms:1}] };
  const calls = [];
  const app = controller({initial:state, request:async (path, data) => {
    calls.push({path,data});
    return {...state, status:"running", active_stations:[{station_id:1}], browser_owned:false};
  }});
  const cells = stationCells(app, ["站点一", "站点二"]);
  app.context.renderStationList();
  const button = () => app.nodes.get("station-rows").children[0].children[4].children[0];
  assert.equal(button().textContent, "继续同步");
  assert.equal(button().disabled, false);
  assert.equal(cells()[0].children[0].textContent, "同步已中断 4/21");
  assert.equal(cells()[0].children[1].value, 3);
  assert.equal(cells()[0].children[2].textContent, "同步模型 · 文本组");
  button().listeners.click();
  await new Promise(setImmediate);
  assert.equal(calls[0].data.station_id, 1);
  assert.equal(calls[0].data.resume_station, true);
  assert.equal(calls[0].data.job_id, "original");
  assert.equal(cells()[0].children[0].textContent, "同步中 4/21");
  assert.equal(button().textContent, "同步中");
  assert.equal(button().disabled, true);
});
