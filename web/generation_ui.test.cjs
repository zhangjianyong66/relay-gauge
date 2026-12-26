const assert = require("node:assert/strict");
const { readFileSync } = require("node:fs");
const { join } = require("node:path");
const { test } = require("node:test");
const vm = require("node:vm");

const appSource = readFileSync(join(__dirname, "app.js"), "utf8");
const detectionSource = readFileSync(join(__dirname, "detection.js"), "utf8");
const relaySource = readFileSync(join(__dirname, "relay-overview.js"), "utf8");
const workspaceSource = readFileSync(join(__dirname, "workspace-settings.js"), "utf8");
const indexSource = readFileSync(join(__dirname, "index.html"), "utf8");
const station = { id: 7, name: "测试站" };
const primary = { id: 9, name: "主分组", model: "gpt-5-nano", multiplier: 1 };
const secondary = { id: 10, name: "备用分组", model: "gpt-5-mini", multiplier: 2 };

class Element extends EventTarget {
  constructor(tag = "div") {
    super();
    this.tagName = tag.toUpperCase();
    this.children = [];
    this.dataset = {};
    this.className = "";
    this.classList = { toggle() {}, add() {}, remove() {} };
    this.style = { setProperty() {} };
    this.attributes = new Map();
    this.hidden = false;
    this.scrollLeft = 0;
    this.content = "";
    this.parent = null;
  }

  get textContent() {
    return this.content + this.children.map(node => node.textContent).join("");
  }

  set textContent(value) {
    this.replaceChildren();
    this.content = String(value ?? "");
  }

  get isConnected() { return this.tagName === "#DOCUMENT" || Boolean(this.parent?.isConnected); }
  get firstElementChild() { return this.children[0] ?? null; }
  get nextElementSibling() {
    const siblings = this.parent?.children;
    return siblings?.[siblings.indexOf(this) + 1] ?? null;
  }

  setAttribute(name, value) { this.attributes.set(name, String(value)); }
  getAttribute(name) { return this.attributes.get(name) ?? null; }
  removeAttribute(name) { this.attributes.delete(name); }
  toggleAttribute(name, force) {
    const enabled = force === undefined ? !this.attributes.has(name) : Boolean(force);
    if (enabled) this.attributes.set(name, "");
    else this.attributes.delete(name);
    return enabled;
  }

  insertBefore(node, reference) {
    if (node === reference) return;
    node.remove();
    const index = reference === null ? this.children.length : this.children.indexOf(reference);
    assert.notEqual(index, -1, "reference is a child of the container");
    this.children.splice(index, 0, node);
    node.parent = this;
  }

  append(...nodes) {
    for (const node of nodes) this.insertBefore(node, null);
  }

  replaceChildren(...nodes) {
    for (const node of [...this.children]) node.remove();
    this.content = "";
    this.append(...nodes);
  }

  remove() {
    if (!this.parent) return;
    const siblings = this.parent.children;
    siblings.splice(siblings.indexOf(this), 1);
    this.parent = null;
  }

  querySelectorAll(selector) {
    const matches = [];
    for (const child of this.children) {
      const matched = selector.startsWith(".")
        ? child.className.split(" ").includes(selector.slice(1))
        : selector === "button[type=submit]" ? child.tagName === "BUTTON" && child.type === "submit"
          : child.tagName === selector.toUpperCase();
      if (matched) matches.push(child);
      matches.push(...child.querySelectorAll(selector));
    }
    return matches;
  }

  querySelector(selector) { return this.querySelectorAll(selector)[0] ?? null; }
  closest(selector) {
    assert.equal(selector, "[hidden]");
    return this.hidden ? this : this.parent?.closest(selector);
  }
  getBoundingClientRect() { return { top: 0 }; }
  click() { if (!this.disabled) this.dispatchEvent(new Event("click")); }
  showModal() { this.open = true; }
  close() {
    this.open = false;
    this.dispatchEvent(new Event("close"));
  }
  focus() {
    if (this.closest("[hidden]")) return;
    let document = this;
    while (document.parent) document = document.parent;
    if (document.tagName === "#DOCUMENT") document.activeElement = this;
  }
  scrollTo({ left }) { this.scrollLeft = left; }
  scrollIntoView(options) { this.scrollIntoViewOptions = options; }
}

class Option extends Element {
  constructor(text, value) {
    super("option");
    this.textContent = text;
    this.value = value;
  }
}

function run(id, group, status = "success", error) {
  return {
    id, station_id: station.id, station_name: station.name,
    group_id: group.id, group_name: group.name, group_multiplier: group.multiplier,
    model: group.model, created_at: new Date(Date.UTC(2026, 0, 1, 0, 0, id)).toISOString(),
    status, error,
  };
}

function deferred() {
  let resolve;
  const promise = new Promise(done => { resolve = done; });
  return { promise, resolve };
}

const settle = () => new Promise(setImmediate);

async function generationPage(initialRuns = [], groups = [primary], readRankings, relayRequests, pageStorage = new Map(), IntersectionObserver, startOnOverview = false) {
  const document = new Element("#document");
  document.visibilityState = "visible";
  const nodes = new Map();
  document.createElement = tag => new Element(tag);
  document.createTextNode = value => {
    const node = new Element("#text");
    node.textContent = value;
    return node;
  };
  document.body = new Element("body");
  document.append(document.body);
  document.activeElement = document.body;
  document.getElementById = id => {
    if (!nodes.has(id)) {
      const node = new Element();
      node.id = id;
      nodes.set(id, node);
      document.append(node);
      if (id === "page-groups") node.hidden = true;
    }
    return nodes.get(id);
  };
  const edit = document.getElementById("edit-station");
  edit.append(new Option("选择站点", ""));
  Object.defineProperty(edit, "options", { get: () => edit.children });
  const saveDefault = new Element("button");
  saveDefault.type = "submit";
  document.getElementById("default-model-form").append(saveDefault);

  const timers = new Map();
  const intervals = new Map();
  let timerId = 0;
  const window = new EventTarget();
  window.location = { origin: "https://fixture.example" };
  window.matchMedia = () => Object.assign(new EventTarget(), { matches: false });
  window.setTimeout = (callback, delay) => {
    if (delay === 0) return setImmediate(callback);
    timers.set(++timerId, { callback, delay });
    return timerId;
  };
  window.clearTimeout = id => timers.delete(id);
  window.setInterval = (callback, delay) => { intervals.set(++timerId, { callback, delay }); return timerId; };
  window.clearInterval = id => intervals.delete(id);
  window.scrollTo = (left, top) => { window.scrollX = left; window.scrollY = top; };
  const navigation = Object.entries({
    overview: "中转概览", groups: "全部分组", models: "模型与接入", stations: "中转站", requests: "请求统计",
  }).map(([page, label]) => {
    if (page !== "groups") document.getElementById("page-" + page).append(new Element("h1"));
    const link = new Element("button");
    link.dataset.page = page;
    link.textContent = label;
    return link;
  });
  const groupsSection = document.getElementById("page-groups");
  groupsSection.append(document.getElementById("detection-timeout-open"), document.getElementById("detection-back"), document.getElementById("default-model-open"), document.getElementById("detection-prompt"), document.getElementById("detection-groups"));
  document.getElementById("detection-groups").append(document.getElementById("history-title"), document.getElementById("history"));
  const progress = document.getElementById("history-progress");
  progress.tagName = "DETAILS";
  const progressSummary = document.getElementById("history-progress-summary");
  progressSummary.tagName = "SUMMARY";
  const jobList = document.getElementById("detection-job-list");
  jobList.tagName = "UL";
  progress.append(progressSummary, jobList);
  document.querySelectorAll = selector => selector === "nav [data-page]" ? navigation : [];
  document.getElementById("page-channel-requests").append(new Element("h1"));
  const submissions = [];
  const defaultSaves = [];
  const workspaceSettings = { proxy_url: "" };
  const workspaceSaves = [];
  let saveError;
  const reviews = [];
  const fingerprintSubmissions = [];
  const fingerprintCancellations = [];
  let fingerprintRuns = [];
  const requests = [];
  let runs = initialRuns;
  let demands = [];
  let conclusions = [];
  let nextRead;
  let now = Date.now();
  function updateState(updatedRuns, updatedConclusions = conclusions, updatedGroups = groups, updatedDemands = []) {
    runs = updatedRuns;
    demands = updatedDemands;
    conclusions = updatedConclusions;
    groups = updatedGroups;
  }
  const ordered = () => [...runs].sort((a,b) => Date.parse(b.created_at) - Date.parse(a.created_at) || b.id - a.id);
  const active = work => ["running", "queued"].includes(work.status);
  const state = () => Response.json({
    config: JSON.stringify(groups), works: JSON.stringify(runs.map(({id,status}) => [id,status])),
    reviews: JSON.stringify([conclusions,runs.map(w => w.judgment)]), runs: runs.filter(active), pelican_demands: demands,
  });
  function workbench(path) {
    const { pathname, searchParams: q } = new URL(path, window.location.origin);
    const ids = [...new Set(runs.map(w => w.group_id))];
    const history = id => ordered().filter(w => w.group_id === id);
    const judgments = ids.map(group_id => {
      const success = history(group_id).filter(w => w.status === "success");
      return {group_id, judgment: success.find(w => w.judgment)?.judgment, pending: !success[0]?.judgment};
    });
    switch (pathname) {
      case "/api/workbench/config": return Response.json({stations: [{ ...station, groups }], prompt: "鹈鹕骑自行车", config: JSON.stringify(groups)});
      case "/api/workbench/changes": {
        const read = nextRead;
        nextRead = undefined;
        return read?.promise ?? state();
      }
      case "/api/workbench/filter": return Response.json({
        failed: judgments.filter(w => w.judgment === "fail").map(w => w.group_id), models: runs.map(w => w.model),
        archived: ids.filter(id => !groups.some(g => g.id === id)).map(id => history(id)[0]),
      });
      case "/api/workbench/summary": {
        const targets = q.get("groups").split(",").map(Number);
        const selected = targets.map(id => {
          const works = history(id).filter(w => !active(w) && (!q.get("model") || q.get("model") === w.model));
          return works.find(w => w.status === "success") || works[0];
        });
        return Response.json({runs: selected.filter(Boolean), groups: judgments.filter(w => targets.includes(w.group_id)),
          detection_conclusions: conclusions.filter(w => targets.includes(w.group_id))});
      }
      case "/api/workbench/history": {
        const items = history(Number(q.get("group_id")));
        const offset = q.has("anchor") ? items.findIndex(w => w.id === Number(q.get("anchor"))) : Number(q.get("cursor"));
        return Response.json({runs: items.slice(offset, offset + 4), cursor: offset + 4 < items.length ? String(offset + 4) : ""});
      }
      case "/api/workbench/review": {
        const current = runs.find(w => w.id === Number(q.get("id")));
        const items = history(current?.group_id).filter(w => w.status === "success");
        const i = items.indexOf(current);
        return Response.json({current, previous: items[i-1], next: items[i+1], pending: items.slice(i+1).find(w => !w.judgment)});
      }
      default: throw new Error("unknown workbench read");
    }
  }

  const context = vm.createContext({
    createOfficialPrices: () => ({ open() {}, leave() {} }),
    document, window, Option, AbortController, URL, URLSearchParams, IntersectionObserver,
    localStorage: {
      getItem(key) { return pageStorage.get(key) ?? null; },
      setItem(key, value) { pageStorage.set(key, String(value)); },
    },
    Date: class extends Date { static now() { return now; } },
    crypto: { randomUUID: () => "00000000-0000-4000-8000-000000000001" },
    requestAnimationFrame(callback) { callback(); },
    setTimeout: window.setTimeout, clearTimeout: window.clearTimeout,
    setInterval: window.setInterval, clearInterval: window.clearInterval,
    async fetch(path, options) {
      requests.push(path);
      if (path.startsWith("/api/group-rankings?")) {
        return readRankings?.(new URLSearchParams(path.split("?")[1]), options.signal) ?? Response.json({ groups: [], models: [] });
      }
      if (path.startsWith("/api/group-rankings/requests?")) {
        return relayRequests(new URLSearchParams(path.split("?")[1]), options);
      }
      if (path.startsWith("/api/workbench/")) return workbench(path);
      if (path.startsWith("/api/codex/overview/live?")) return Response.json({
        as_of: "2026-12-11T06:26:27Z", rpm: 0, tpm: 0, cache_rate: null,
        output_tps: { samples: 0, average_tps: null }, duration: { samples: 0, average_ms: null },
      });
      switch (path) {
        case "/api/detection/runs": {
          const response = deferred();
          submissions.push({ body: JSON.parse(options.body), ...response });
          return response.promise;
        }
        case "/api/detection/default-model": {
          const body = JSON.parse(options.body);
          defaultSaves.push(body);
          if (saveError) return Response.json({ error: saveError }, { status: 400 });
          assert.equal(body.station_id, station.id);
          assert.ok(groups.some((group) => group.id === body.group_id));
          const settings = { default_generation_model: body.model };
          groups = groups.map((group) => group.id === body.group_id ? { ...group, ...settings } : group);
          return Response.json(settings);
        }
        case "/api/workspace-settings": {
          if (!options.method || options.method === "GET") {
            return Response.json({ node_name: "node-a", node_id_short: "01234567", auto_pelican_enabled: false, ...workspaceSettings,
              detection_timeouts: { total_timeout_ms: 600000, idle_timeout_ms: 120000 } });
          }
          const body = JSON.parse(options.body);
          workspaceSaves.push(body);
          return Response.json({ ...body, node_name: "node-a", node_id_short: "01234567" });
        }
        case "/api/relay/sync/status": return Response.json({ status: "idle" });
        case "/api/codex/relay-settings": return Response.json({ routes: {}, groups: [] });
        default: {
          if (path.startsWith("/api/model-fingerprint/status?work_id=")) return Response.json({ enabled: true, current_route: { mode: "direct", node_name: "current" } });
          if (path.startsWith("/api/model-fingerprint/runs?work_id=")) {
            const workID = Number(path.split("=")[1]);
            return Response.json(fingerprintRuns.filter(run => run.work_id === workID));
          }
          if (path === "/api/model-fingerprint/runs") {
            const body = JSON.parse(options.body);
            fingerprintSubmissions.push(body);
            fingerprintRuns = [...fingerprintRuns, {
              id: 100, work_id: body.work_id, status: "running", created_at: new Date(now).toISOString(),
              result: { questions: [] },
            }];
            return Response.json({ id: 100 }, { status: 202 });
          }
          const fingerprintCancel = /^\/api\/model-fingerprint\/runs\/(\d+)\/cancel$/.exec(path);
          if (fingerprintCancel) {
            const body = JSON.parse(options.body);
            fingerprintCancellations.push({ id: Number(fingerprintCancel[1]), ...body });
            fingerprintRuns = fingerprintRuns.map(run => run.id === Number(fingerprintCancel[1]) ? { ...run, cancel_requested: true } : run);
            return Response.json({ id: Number(fingerprintCancel[1]) }, { status: 202 });
          }
          const detail = /^\/api\/runs\/(\d+)\/details$/.exec(path);
          if (detail) return Response.json(runs.find(run => run.id === Number(detail[1])) || {});
          const review = /^\/api\/runs\/(\d+)\/judgment$/.exec(path);
          if (!review) throw new Error(`Unexpected request ${path}`);
          const body = JSON.parse(options.body);
          reviews.push({ runId: Number(review[1]), ...body });
          return Response.json(body);
        }
      }
    },
  });
  vm.runInContext(appSource, context);
  vm.runInContext(detectionSource, context);
  vm.runInContext(relaySource, context);
  vm.runInContext(workspaceSource, context);
  await settle();
  const startupRequests = [...requests];
  if (!startOnOverview) vm.runInContext("setWorkspaceDataPage('groups')", context);
  await settle();
  const workbenchTimers = () => [...timers].filter(([, timer]) => timer.callback.name === "loadState");
  const historyRow = (group) => vm.runInContext(
    `historyGroups.get(historyGroupKey(${JSON.stringify({ station_id: group.station_id ?? station.id, group_id: group.id })}))?.row`, context,
  );
  return {
    startupRequests,
    submissions,
    defaultSaves,
    workspaceSettings,
    workspaceSaves,
    rejectDefault(message) { saveError = message; },
    fireRankingTimer() {
      const [id, timer] = [...timers].find(([, timer]) => timer.delay === 150);
      timers.delete(id);
      timer.callback();
    },
    setNow(time) { now = time; },
    reviews,
    fingerprintSubmissions,
    fingerprintCancellations,
    requests,
    pageStorage,
    node: document.getElementById,
    window,
    dialog() { return document.body.children.find((item) => item.id === "relay-request-dialog"); },
    navigation(page) { return navigation.find((link) => link.dataset.page === page); },
    document,
    context,
    progress: document.getElementById("history-progress"),
    progressSummary: document.getElementById("history-progress-summary"),
    jobList: document.getElementById("detection-job-list"),
    historyRow,
    row(group) { return historyRow(group)?.node; },
    openRow(group) {
      const row = this.row(group);
      assert.ok(row, `history row for group ${group.id}`);
      if (row.parent.hidden) row.parent.parent.querySelector(".history-toggle").click();
      return row;
    },
    selectModel(group, model) {
      const { model: input } = historyRow(group);
      assert.equal(input.disabled, false);
      input.value = model;
      input.dispatchEvent(new Event("input"));
    },
    delayState() {
      const response = deferred();
      nextRead = response;
      return updatedRuns => { runs = updatedRuns; response.resolve(state()); };
    },
    updateState,
    async refresh(...updatedState) {
      await settle();
      updateState(...updatedState);
      document.visibilityState = "visible";
      document.dispatchEvent(new Event("visibilitychange"));
      await settle();
    },
    hide() {
      document.visibilityState = "hidden";
      document.dispatchEvent(new Event("visibilitychange"));
      assert.equal(workbenchTimers().length, 0, "workbench polling pauses while the page is hidden");
    },
    async poll(updatedRuns, delay, updatedConclusions = conclusions) {
      runs = updatedRuns;
      conclusions = updatedConclusions;
      const scheduled = workbenchTimers();
      assert.equal(scheduled.length, 1, "one workbench refresh is scheduled");
      const [[id, timer]] = scheduled;
      timers.delete(id);
      if (delay !== undefined) assert.equal(timer.delay, delay);
      await timer.callback();
      await settle();
    },
  };
}

test("workbench settings hide the legacy proxy and preserve its value when saving timeouts", async () => {
  const page = await generationPage();
  assert.doesNotMatch(indexSource, /旧版代理回滚快照|workspace-proxy-|workspace-upstream-proxy/);
  page.workspaceSettings.proxy_url = "http://127.0.0.1:7890";
  page.node("detection-timeout-open").click();
  await settle();
  assert.ok(page.requests.includes("/api/workspace-settings"));
  assert.equal(page.node("workspace-node-identity").textContent, "node-a · 节点 ID 01234567");
  assert.equal(page.node("detection-total-timeout").value, 10);
  assert.equal(page.node("detection-idle-timeout").value, 120);
  page.node("detection-total-timeout").value = 15;
  const submit = new Event("submit", { cancelable: true });
  page.node("detection-timeout-form").dispatchEvent(submit);
  await settle();
  assert.deepEqual(page.workspaceSaves, [{
    proxy_url: "http://127.0.0.1:7890", total_timeout_ms: 900000, idle_timeout_ms: 120000,
  }]);
});

test("作品预览可发起并取消活动模型指纹运行", async () => {
  const current = run(4, primary);
  const page = await generationPage([current], [primary]);
  page.navigation("groups").click();
  await settle();
  page.openRow(primary);
  await settle();
  page.historyRow(primary).cards.get(4).preview.click();
  await settle();
  const panel = page.node("preview-fingerprint");
  const details = page.node("preview-fingerprint-details");
  assert.equal(panel.hidden, false);
  assert.equal(details.open, false);
  details.open = true;
  page.node("preview-fingerprint-start").click();
  await settle();
  assert.deepEqual(page.fingerprintSubmissions, [{
    work_id: 4, submission_id: "00000000-0000-4000-8000-000000000001",
  }]);
  assert.match(page.node("preview-fingerprint-status").textContent, /采样中/);
  assert.equal(page.node("preview-fingerprint-cancel").hidden, false);
  page.node("preview-fingerprint-cancel").click();
  await settle();
  assert.deepEqual(page.fingerprintCancellations, [{ id: 100, work_id: 4 }]);
  assert.match(page.node("preview-fingerprint-status").textContent, /正在取消/);
  page.node("preview-dialog").close();
});

test("workspace settings enable combined checks without overwriting other entries", async () => {
  const page = await generationPage();
  page.node("detection-timeout-open").click();
  await settle();
  assert.equal(page.node("auto-pelican-enabled").checked, false);
  assert.doesNotMatch(indexSource, /auto-pelican-(mode|interval|custom-interval|legacy-note)/);
  page.node("auto-pelican-enabled").checked = true;
  page.node("detection-timeout-form").dispatchEvent(new Event("submit", { cancelable: true }));
  await settle();
  assert.equal(page.workspaceSaves[0].proxy_url, "");
  assert.equal(page.workspaceSaves[0].auto_pelican_enabled, true);
  assert.equal(page.workspaceSaves[0].auto_pelican_request_threshold, undefined);
});

test("combined checks show rolling validity without sending a legacy timer", async () => {
  const page = await generationPage();
  page.node("detection-timeout-open").click();
  await settle();
  const validity = page.node("auto-pelican-validity");
  assert.match(indexSource, /id="auto-pelican-validity"[^>]*min="5" max="1440" step="1" required/);
  assert.equal(validity.value, "120");
  validity.value = "60";
  page.node("auto-pelican-enabled").checked = true;
  page.node("detection-timeout-form").dispatchEvent(new Event("submit", { cancelable: true }));
  await settle();
  assert.equal(page.workspaceSaves[0].auto_pelican_validity_minutes, 60);
  assert.equal(page.workspaceSaves[0].auto_pelican_mode, undefined);
  assert.equal(page.workspaceSaves[0].auto_pelican_interval_minutes, undefined);
  page.node("detection-timeout-close").click();
  page.workspaceSettings.auto_pelican_validity_minutes = 60;
  page.node("detection-timeout-open").click();
  await settle();
  assert.equal(validity.value, "60");
});

test("combined checks share a base threshold and cap cooldown at the current validity", async () => {
  const page = await generationPage();
  page.node("detection-timeout-open").click();
  await settle();
  const threshold = page.node("auto-pelican-request-threshold");
  const cooldown = page.node("auto-pelican-cooldown");
  assert.match(indexSource, /id="auto-pelican-request-threshold"[^>]*min="1" max="4294967295" step="1" required/);
  assert.equal(threshold.value, "200");
  assert.match(indexSource, /id="auto-pelican-cooldown"[^>]*min="1" max="120" step="1" required/);
  assert.equal(cooldown.value, "15");
  assert.equal(cooldown.max, "120");
  const validity = page.node("auto-pelican-validity");
  validity.value = "5";
  validity.dispatchEvent(new Event("input"));
  assert.equal(cooldown.max, "5");
  threshold.value = "4294967295";
  cooldown.value = "5";
  page.node("detection-timeout-form").dispatchEvent(new Event("submit", { cancelable: true }));
  await settle();
  assert.equal(page.workspaceSaves[0].auto_pelican_request_threshold, 4294967295);
  assert.equal(page.workspaceSaves[0].auto_pelican_cooldown_minutes, 5);
  page.node("detection-timeout-close").click();
  page.workspaceSettings.auto_pelican_cooldown_minutes = 5;
  page.node("detection-timeout-open").click();
  await settle();
  assert.equal(cooldown.value, "5");
});

test("combined checks save and restore each review switch independently", async () => {
  const page = await generationPage();
  const slowdown = page.node("auto-pelican-pass-slowdown");
  const limit = page.node("auto-pelican-pending-limit");
  const recovery = page.node("auto-pelican-recovery-enabled");
  const open = async () => {
    page.node("detection-timeout-open").click();
    await settle();
  };
  const save = async () => {
    page.node("detection-timeout-form").dispatchEvent(new Event("submit", { cancelable: true }));
    await settle();
    return page.workspaceSaves.at(-1);
  };
  await open();
  assert.match(indexSource, /<div id="auto-pelican-review-fields">/);
  assert.equal(slowdown.checked, true);
  assert.equal(limit.checked, true);
  assert.equal(recovery.checked, true);
  slowdown.checked = false;
  const first = await save();
  assert.equal(first.auto_pelican_pass_slowdown, false);
  assert.equal(first.auto_pelican_pending_limit, undefined);
  assert.equal(first.auto_pelican_enabled, undefined);
  limit.checked = false;
  const second = await save();
  assert.equal(second.auto_pelican_pending_limit, false);
  assert.equal(second.auto_pelican_pass_slowdown, undefined);
  recovery.checked = false;
  const third = await save();
  assert.equal(third.auto_pelican_recovery_enabled, false);
  assert.equal(third.auto_pelican_pending_limit, undefined);
  page.node("detection-timeout-close").click();
  page.workspaceSettings.auto_pelican_pass_slowdown = true;
  page.workspaceSettings.auto_pelican_pending_limit = false;
  page.workspaceSettings.auto_pelican_recovery_enabled = false;
  await open();
  assert.equal(slowdown.checked, true);
  assert.equal(limit.checked, false);
  assert.equal(recovery.checked, false);
});

test("workspace settings save retry-only changes without overwriting the shared threshold", async () => {
  const page = await generationPage();
  page.node("detection-timeout-open").click();
  await settle();
  const retries = page.node("auto-pelican-retry-count");
  assert.equal(retries.value, "3");
  const save = async () => {
    page.node("detection-timeout-form").dispatchEvent(new Event("submit", { cancelable: true }));
    await settle();
    return page.workspaceSaves.at(-1);
  };
  retries.value = "2";
  const updated = await save();
  assert.equal(updated.auto_pelican_retry_count, 2);
  assert.deepEqual(Object.keys(updated).sort(), ["auto_pelican_retry_count", "idle_timeout_ms", "proxy_url", "total_timeout_ms"]);
  assert.equal((await save()).auto_pelican_retry_count, undefined);
  page.node("detection-timeout-close").click();
  page.workspaceSettings.auto_pelican_retry_count = 10;
  page.node("detection-timeout-open").click();
  await settle();
  assert.equal(retries.value, "10");
  page.node("auto-pelican-request-threshold").value = "37";
  const trigger = await save();
  assert.equal(trigger.auto_pelican_request_threshold, 37);
  assert.equal(trigger.auto_pelican_enabled, undefined);
  assert.equal(trigger.auto_pelican_retry_count, undefined);
  page.workspaceSettings.auto_pelican_request_threshold = 37;
  retries.value = "0";
  const disabled = await save();
  assert.equal(disabled.auto_pelican_retry_count, 0);
  assert.equal(disabled.auto_pelican_request_threshold, undefined);
  page.node("detection-timeout-close").click();
  page.workspaceSettings.auto_pelican_retry_count = 0;
  page.node("detection-timeout-open").click();
  await settle();
  assert.equal(retries.value, "0");
});

test("workspace settings share threshold and retry limits even when disabled", async () => {
  const page = await generationPage();
  page.node("detection-timeout-open").click();
  await settle();
  assert.match(indexSource, /id="auto-pelican-retry-count"[^>]*min="0" max="10" step="1" required/);
  assert.match(indexSource, /推荐 3 次，升级保留原值/);
  assert.equal(page.node("auto-pelican-request-threshold").value, "200");
  page.node("auto-pelican-request-threshold").value = "37";
  page.node("auto-pelican-retry-count").value = "2";
  page.node("detection-timeout-form").dispatchEvent(new Event("submit", { cancelable: true }));
  await settle();
  assert.equal(page.workspaceSaves[0].auto_pelican_mode, undefined);
  assert.equal(page.workspaceSaves[0].auto_pelican_request_threshold, 37);
  assert.equal(page.workspaceSaves[0].auto_pelican_retry_count, 2);
});

test("history cards open request details and use the saved model in the preview heading", async () => {
  const item = { ...run(1, primary), metrics: { input_tokens: 120, cached_tokens: 96, output_tokens: 24, characters: 9, duration_ms: 1400 } };
  const page = await generationPage([item], [primary]);
  page.navigation("groups").click(); await settle();
  page.openRow(primary);
  await settle();
  const card = page.node("history").querySelector(".history-card");
  card.querySelector("button").click(); await settle();
  assert.equal(page.node("run-detail-dialog").open, true);
  assert.match(page.node("run-detail-content").textContent, /gpt-5/);
  assert.match(page.node("run-detail-content").textContent, /120/);
  assert.match(page.node("run-detail-content").textContent, /上游请求 ID未采集/);
  page.node("run-detail-dialog").close();
  item.upstream_request_id = "upstream-fixture-42";
  card.querySelector("button").click(); await settle();
  assert.match(page.node("run-detail-content").textContent, /上游请求 IDupstream-fixture-42/);
  card.querySelector(".history-card-footer").children.find(button => button.textContent === "放大").click();
  assert.equal(page.node("preview-title").textContent, item.model);
});

test("group rankings show one entry per site and group with the selected scope, source, and sample count", async () => {
  const historical = { ...primary, model: "openai/gpt-4.1" };
  const oldest = { ...run(1, historical), judgment: "pass" };
  const olderRanking = deferred();
  const rankedPrimary = { station_id: station.id, station_name: station.name, group_id: primary.id, group_name: primary.name };
  const rankedSecondary = { ...rankedPrimary, group_id: secondary.id, group_name: secondary.name };
  const otherSite = { station_id: 12, station_name: "另一站", group_id: 14, group_name: primary.name };
  const baseRankings = [
    { ...otherSite, multiplier: null, source: "unknown", total: 0, matched: 0, comparable: 0 },
    { ...rankedPrimary, multiplier: 1, ranking_cache_rate: 0.9, source: "estimated", estimated_count: 1, total: 2, matched: 1, comparable: 0 },
    { ...rankedSecondary, multiplier: 0, source: "estimated", estimated_count: 1, total: 3, matched: 2, comparable: 1 },
  ];
  const options = [primary.model, secondary.model, historical.model, "gpt-5.1"];
  const page = await generationPage([oldest, run(2, primary)], [primary, secondary], (query) => {
    if (query.get("period") === "30d" && !query.get("model")) return olderRanking.promise;
    const groups = query.get("model") ? [
      { ...rankedPrimary, multiplier: 0.25, source: "estimated", estimated_count: 1, total: 1, matched: 1, comparable: 1 },
      { ...rankedSecondary, multiplier: 2, source: "estimated", estimated_count: 1, total: 0, matched: 0, comparable: 0 },
    ] : baseRankings;
    return Response.json({ groups, models: options });
  });
  const node = page.node;
  const groupList = () => node("history").children.filter((group) => !group.hidden);
  const value = (group, name) => group.querySelector(`.history-ranking-${name}`).textContent;
  const setFilter = async (id, selected) => {
    node(id).value = selected;
    node(id).dispatchEvent(new Event("change"));
    await settle();
  };
  page.navigation("groups").click();
  await settle();
  assert.equal(page.requests.findLast(path => path.startsWith("/api/group-rankings?")), "/api/group-rankings?period=7d&page=1&page_size=10");
  assert.deepEqual(groupList().map((group) => group.querySelector(".history-station").textContent), [station.name, station.name, otherSite.station_name]);
  assert.deepEqual(groupList().map((group) => value(group, "value")), ["×0", "×1", "—"]);
  assert.deepEqual(groupList().map((group) => value(group, "source")), ["计算倍率 · 80% 基准", "计算倍率 · 80% 基准 · 样本缓存率 90%", "缺少报价"]);
  assert.deepEqual(groupList().map((group) => value(group, "samples")), ["有效样本 1 / 3 笔", "有效样本 1 / 2 笔", "有效样本 0 / 0 笔"]);
  assert.equal(groupList()[1].querySelectorAll(".history-row").length, 1);
  assert.ok(node("history-ranking-model").children.some((option) => option.value === "gpt-5.1"));

  await setFilter("history-ranking-period", "30d");
  assert.equal(page.requests.findLast(path => path.startsWith("/api/group-rankings?")), "/api/group-rankings?period=30d&page=1&page_size=10");
  await setFilter("history-ranking-model", historical.model);
  assert.equal(page.requests.findLast(path => path.startsWith("/api/group-rankings?")), "/api/group-rankings?period=30d&model=openai%2Fgpt-4.1&page=1&page_size=10");
  assert.deepEqual(groupList().map((group) => value(group, "value")), ["×0.25", "×2"]);
  const row = page.openRow(primary);
  await settle();
  assert.equal(page.historyRow(primary).model.value, primary.model);
  const cards = row.querySelectorAll(".history-card");
  assert.deepEqual(cards.map((card) => card.querySelector(".run-model").textContent), [primary.model, historical.model]);
  assert.equal(cards[1].querySelector(".run-judgment").textContent, "过关");
  cards[1].querySelector(".history-preview").click();
  assert.equal(node("single-preview").src, "/api/runs/1/preview");

  olderRanking.resolve(Response.json({ groups: baseRankings, models: options }));
  await settle();
  assert.deepEqual(groupList().map((group) => value(group, "value")), ["×0.25", "×2"]);
  await setFilter("history-ranking-period", "all");
  assert.equal(page.requests.findLast(path => path.startsWith("/api/group-rankings?")), "/api/group-rankings?period=all&model=openai%2Fgpt-4.1&page=1&page_size=10");
  await setFilter("history-ranking-model", "");
  assert.equal(page.requests.findLast(path => path.startsWith("/api/group-rankings?")), "/api/group-rankings?period=all&page=1&page_size=10");
  assert.equal(page.historyRow(primary).model.value, primary.model);
});

test("group rankings paginate while preserving the complete multiplier sort order", async () => {
  const manyGroups = Array.from({ length: 55 }, (_, index) => ({
    id: 100 + index, name: `分组 ${String(index).padStart(2, "0")}`, model: primary.model, multiplier: index + 1,
  }));
  const ranked = manyGroups.map((group) => ({
    station_id: station.id, station_name: station.name, group_id: group.id, group_name: group.name,
    multiplier: group.multiplier, source: "estimated", estimated_count: 1, total: 0, comparable: 0,
  }));
  let changed = false;
  const page = await generationPage([], manyGroups, query => {
    if (changed && query.has("snapshot")) return Response.json({ error: "历史数据已变化，请刷新。" }, { status: 409 });
    const size = Number(query.get("page_size"));
    const start = (Number(query.get("page")) - 1) * size;
    return Response.json({ groups: ranked.slice(start, start + size), models: [primary.model], total: ranked.length, snapshot: "fixed" });
  });
  const lastRanking = () => page.requests.findLast(path => path.startsWith("/api/group-rankings?"));
  page.navigation("groups").click();
  await settle();
  const visible = () => page.node("history").children.filter((group) => !group.hidden);
  assert.equal(visible().length, 10);
  assert.equal(page.node("history").children.length, 10);
  assert.match(page.node("history-pagination-count").textContent, /1–10 \/ 共 55 条/);
  page.node("history-page-next").click();
  await settle();
  assert.match(lastRanking(), /page=2&page_size=10&snapshot=fixed/);
  assert.equal(visible().length, 10);
  assert.equal(page.node("history").children.length, 10);
  assert.match(page.node("history-pagination-count").textContent, /11–20 \/ 共 55 条/);
  page.node("history-page-input").value = "99";
  page.node("history-page-go").click();
  await settle();
  assert.match(lastRanking(), /page=6&page_size=10&snapshot=fixed/);
  assert.equal(visible().length, 5);
  assert.equal(page.node("history").children.length, 5);
  assert.match(page.node("history-pagination-count").textContent, /51–55 \/ 共 55 条/);
  assert.equal(visible()[0].querySelector(".history-group-name").textContent, "分组 50");
  page.node("history-page-size").value = "50";
  page.node("history-page-size").dispatchEvent(new Event("change"));
  await settle();
  assert.match(lastRanking(), /page=1&page_size=50&snapshot=fixed/);
  assert.equal(visible().length, 50);
  assert.match(page.node("history-pagination-count").textContent, /1–50 \/ 共 55 条/);
  assert.equal(page.pageStorage.get("relay-page-size:rankings"), "50");
  changed = true;
  page.node("history-page-next").click();
  await settle();
  assert.match(page.node("history-ranking-status").textContent, /历史数据已变化/);
  assert.equal(visible().length, 0);
  page.node("history-ranking-retry").click();
  await settle();
  assert.match(lastRanking(), /page=1&page_size=50$/);
  assert.equal(visible().length, 50);
  const reopened = await generationPage([], manyGroups, () => Response.json({ groups: ranked, models: [primary.model] }), undefined, page.pageStorage);
  reopened.navigation("groups").click();
  await settle();
  assert.equal(reopened.node("history-page-size").value, "50");
});

test("exclude failed targets but keep unreviewed groups and prior passes", async () => {
  const otherModel = { ...primary, model: secondary.model };
  const otherSite = { ...run(5, primary), station_id: 12, station_name: "另一站", group_id: 14, judgment: "fail" };
  const passed = { ...run(1, primary), judgment: "pass" };
  const pending = run(4, primary);
  const failed = { ...run(3, otherModel), judgment: "fail" };
  const conclusion = (work, latest = work) => ({
    station_id: work.station_id, group_id: work.group_id, model: work.model,
    judgment: work.judgment, judged_run_id: work.id, latest_work_id: latest.id, pending: work !== latest,
  });
  const page = await generationPage([otherSite, pending, failed, passed], [primary, secondary]);
  page.navigation("groups").click();
  await page.refresh([otherSite, pending, failed, passed], [conclusion(passed, pending), conclusion(failed), conclusion(otherSite)]);

  assert.match(indexSource, /隐藏最新判定不过关的分组/);
  const checkbox = page.node("history-passed-only");
  const groups = () => page.node("history").children.filter(group => !group.hidden);
  const model = page.node("history-ranking-model");
  assert.equal(groups().length, 3);
  checkbox.checked = true;
  checkbox.dispatchEvent(new Event("change"));
  await settle();
  assert.equal(groups().length, 1);
  assert.match(groups()[0].textContent, /备用分组/);
  checkbox.checked = false;
  checkbox.dispatchEvent(new Event("change"));
  await settle();
  assert.match(groups().find(group => group.textContent.includes(primary.name)).textContent, /上次不过关 · 新作品待判断/);
  page.openRow(primary);
  await settle();
  assert.deepEqual(page.row(primary).querySelectorAll(".history-card").map(card => card.querySelector(".run-model").textContent), [primary.model, otherModel.model, primary.model]);
  checkbox.checked = true;
  model.value = otherModel.model;
  model.dispatchEvent(new Event("change"));
  await settle();
  assert.equal(groups().length, 1);
  assert.match(groups()[0].textContent, /备用分组/);
  checkbox.checked = false;
  checkbox.dispatchEvent(new Event("change"));
  assert.equal(groups().length, 3);
});

test("historical requests cannot override the latest group failure", async () => {
  const failed = { ...run(1, primary), judgment: "fail" };
  const page = await generationPage([failed], [primary], query => {
    const include = query.get("period") === "30d" && !query.has("model");
    return Response.json({ groups: include ? [{
      station_id: station.id, station_name: station.name, group_id: primary.id, group_name: primary.name, total: 1,
    }] : [] });
  });
  page.navigation("groups").click();
  await page.refresh([failed], [{
    station_id: station.id, group_id: primary.id, model: failed.model,
    judgment: "fail", judged_run_id: failed.id, latest_work_id: failed.id,
  }]);
  const filter = page.node("history-passed-only");
  filter.checked = true;
  filter.dispatchEvent(new Event("change"));
  await settle();
  assert.equal(page.node("history-count").textContent, "0");
  const period = page.node("history-ranking-period");
  period.value = "30d";
  period.dispatchEvent(new Event("change"));
  await settle();
  assert.equal(page.node("history-count").textContent, "0");
  const model = page.node("history-ranking-model");
  model.value = primary.model;
  model.dispatchEvent(new Event("change"));
  await settle();
  assert.equal(page.node("history-count").textContent, "0");
});

test("a ranked group shows its request metrics and opens its latest successful work", async () => {
  const latestWork = run(1, primary);
  const attempts = [2, 3, 4, 5, 6].map((id) => run(id, primary, "timeout")).reverse();
  const page = await generationPage([...attempts, latestWork], [primary], () => Response.json({
    groups: [{
      station_id: station.id, station_name: station.name, group_id: primary.id, group_name: primary.name,
      multiplier: 0.45, source: "estimated", estimated_count: 1, total: 5, matched: 3, comparable: 1, success_rate: 2 / 3,
      avg_first_byte_ms: 250, avg_duration_ms: 2000, output_tps: 6.7, cache_rate: 0, cache_samples: 2,
    }],
  }));
  page.navigation("groups").click();
  await settle();
  const group = page.node("history").children[0];
  assert.match(group.textContent, /计算倍率 · 80% 基准.*有效样本 1 \/ 5 笔/);
  for (const label of [/成功率66.7%/, /平均首字耗时0.3 秒/, /平均完整耗时2\.0 秒/, /平均输出速度6.7 Token\/秒/, /缓存命中率0%.*2 \/ 5 笔/]) {
    assert.match(group.textContent, label);
  }
  const artwork = group.querySelector(".history-latest-work");
  assert.match(artwork.textContent, /gpt-5-nano/);
  assert.equal(artwork.querySelector("time").dateTime, latestWork.created_at);
  assert.equal(artwork.querySelector("time").textContent, "2026/01/01 08:00:01");
  assert.equal(artwork.querySelector("iframe").src, "/api/runs/1/preview");
  artwork.querySelector("button").click();
  assert.equal(page.node("single-preview").src, "/api/runs/1/preview");
  assert.equal(page.node("preview-dialog").open, true);
  page.node("preview-dialog").close();
  const row = page.row(primary);
  const toggle = group.querySelector(".history-toggle");
  assert.equal(toggle.getAttribute("aria-expanded"), "false");
  assert.equal(row.querySelector(".history-card"), null);
  toggle.click();
  await settle();
  const history = row.querySelector(".history-track");
  assert.equal(history.querySelectorAll(".history-card").length, 4);
  assert.equal(toggle.getAttribute("aria-expanded"), "true");
  assert.equal(row.querySelector(".history-detect"), null);
  assert.equal(row.querySelector(".history-generate").textContent, "生成");
  assert.equal(page.submissions.length, 0);
});

test("group history is lazy, expands independently, survives polling and resets on filter changes", async () => {
  const first = run(1, primary);
  const second = run(2, secondary);
  const page = await generationPage([first, second], [primary, secondary]);
  page.navigation("groups").click();
  await settle();
  const history = page.node("history");
  const [a, b] = history.querySelectorAll(".history-toggle");
  const cards = () => history.querySelectorAll(".history-card");
  assert.equal(page.node("history-count").textContent, "2");
  assert.equal(cards().length, 0);
  a.click();
  await settle();
  const firstCard = cards()[0];
  b.click();
  await settle();
  assert.equal(cards().length, 2);
  await page.refresh([first, second, run(3, secondary)]);
  assert.equal(cards()[0], firstCard);
  assert.equal(cards().length, 3);
  b.click();
  await settle();
  assert.equal(cards().length, 1);
  assert.equal(a.getAttribute("aria-expanded"), "true");
  assert.equal(b.getAttribute("aria-expanded"), "false");
  const period = page.node("history-ranking-period");
  period.value = "30d";
  period.dispatchEvent(new Event("change"));
  assert.equal(a.getAttribute("aria-expanded"), "false");
  assert.equal(cards().length, 0);
});

test("one group track keeps both models' cards and judgments when the generation model changes", async () => {
  const alternative = { ...primary, model: "gpt-5.1" };
  const history = [
    { ...run(1, primary), judgment: "fail" },
    run(2, alternative),
    { ...run(3, primary), judgment: "pass" },
    { ...run(4, alternative), judgment: "fail" },
    run(5, primary),
    run(6, alternative),
  ];
  const group = { ...primary, models: [primary.model, alternative.model] };
  const page = await generationPage(history, [group]);
  await page.refresh(history, [
    { station_id: station.id, group_id: primary.id, model: primary.model, judgment: "pass", latest_work_id: 5, pending: true },
    { station_id: station.id, group_id: primary.id, model: alternative.model, judgment: "fail", latest_work_id: 6, pending: true },
  ]);
  page.navigation("groups").click();
  await settle();
  page.openRow(group);
  await settle();
  const row = page.historyRow(group);
  const previewURLs = () => row.track.querySelectorAll("iframe").map((frame) => frame.src);
  const judgments = () => row.track.querySelectorAll(".run-judgment").map((label) => label.textContent);
  assert.deepEqual(previewURLs(), [6, 5, 4, 3].map((id) => `/api/runs/${id}/preview`));
  assert.deepEqual(judgments(), ["待判断", "待判断", "不过关", "过关"]);
  assert.match(row.conclusion.textContent, /上次过关/);
  assert.match(row.more.textContent, /显示更早记录/);
  row.more.click();
  await settle();
  assert.deepEqual(previewURLs(), [6, 5, 4, 3, 2, 1].map((id) => `/api/runs/${id}/preview`));

  const oldFrame = row.cards.get(1).node.querySelector("iframe");
  row.track.scrollLeft = 180;
  page.selectModel(group, alternative.model);
  assert.match(row.conclusion.textContent, /上次不过关/);
  assert.equal(row.track.scrollLeft, 180);
  assert.equal(row.cards.get(1).node.querySelector("iframe"), oldFrame);
  assert.equal(row.track.children.length, 6);
  row.cards.get(1).preview.click();
  assert.equal(page.node("single-preview").src, "/api/runs/1/preview");
  assert.match(page.node("preview-judgment").textContent, /不过关/);
});

test("generation picker opens the full group list and filters only while typing", async () => {
  const astra = "openai/GPT6.3Astra";
  const group = { ...primary, models: [
    primary.model, "gpt-6.2-astra", "gpt-6.3-mini", "gpt-5.9", astra, "gpt-5.10",
    "gpt-6.3-sol", "gpt-6.3-image", "gpt-5-2026-01-01", astra, "claude-sonnet",
  ] };
  const page = await generationPage([], [group, { ...secondary, models: [secondary.model] }]);
  page.navigation("groups").click();
  await settle();
  page.openRow(group);
  await settle();
  const { model, options, generate } = page.historyRow(group);
  const visible = () => options.children.filter(item => !item.hidden).map(item => item.textContent);
  const key = key => model.dispatchEvent(Object.assign(new Event("keydown", { cancelable: true }), { key }));
  model.dispatchEvent(new Event("focus"));
  model.click();
  assert.equal(model.getAttribute("aria-expanded"), "true");
  assert.equal(model.value, primary.model);
  assert.deepEqual(visible(), [astra, "gpt-6.3-mini", "gpt-6.3-sol", "gpt-6.2-astra",
    "gpt-5.10", "gpt-5.9", primary.model, "gpt-5-2026-01-01"]);
  page.selectModel(group, "ASTRA");
  assert.deepEqual(visible(), [astra, "gpt-6.2-astra"]);
  key("ArrowUp");
  assert.equal(model.getAttribute("aria-activedescendant"), options.children[3].id);
  await page.refresh([]);
  key("ArrowDown");
  key("Enter");
  assert.equal(model.value, astra);
  assert.equal(options.hidden, true);
  assert.equal(page.submissions.length, 0);
  model.click();
  assert.equal(visible().length, 8);
  key("Escape");
  assert.equal(options.hidden, true);
  assert.equal(model.value, astra);
  model.click();
  options.children[1].click();
  assert.equal(model.value, "gpt-6.3-mini");
  model.click();
  options.children[0].click();
  generate.click();
  assert.equal(page.submissions[0].body.model, astra);
  assert.equal(options.hidden, true);
});

test("only thumbnails suppress scrolling and retain their sandbox", async () => {
  const page = await generationPage([run(1, primary)]);
  page.openRow(primary);
  await settle();
  const frames = page.node("history").querySelectorAll("iframe");
  assert.equal(frames.length, 2);
  for (const frame of frames) {
    assert.equal(frame.getAttribute("scrolling"), "no");
    assert.equal(frame.getAttribute("sandbox"), "allow-scripts");
  }
  page.row(primary).querySelector(".history-preview").click();
  assert.equal(page.node("single-preview").getAttribute("scrolling"), null);
});

test("only saving changes the selected group default", async () => {
  const alternative = "gpt-5.1";
  const manual = "gpt-5.2-codex";
  const group = { ...primary, models: [primary.model, alternative, "gpt-image-1", "gpt-5-realtime"] };
  const page = await generationPage([], [group, secondary]);
  page.navigation("groups").click();
  await settle();
  page.openRow(group);
  await settle();
  page.openRow(secondary);
  await settle();
  const row = page.historyRow(group);
  const otherRow = page.historyRow(secondary);
  assert.equal(row.model.value, primary.model);
  assert.equal(otherRow.model.value, secondary.model);
  assert.deepEqual(row.options.children.map((option) => option.textContent).sort(), [alternative, primary.model].sort());

  page.selectModel(group, "gpt-5-realtime");
  assert.equal(row.generate.disabled, true);
  assert.equal(row.saveDefault.disabled, true);
  page.selectModel(group, alternative);
  row.generate.click();
  assert.deepEqual(page.submissions[0].body, { station_id: station.id, group_id: primary.id, model: alternative });
  assert.deepEqual(page.defaultSaves, []);
  assert.equal(row.model.disabled, true);
  assert.equal(row.saveDefault.disabled, true);
  assert.equal(otherRow.model.disabled, false);
  page.updateState([run(1, { ...primary, model: alternative })]);
  page.submissions[0].resolve(Response.json({ ids: [1] }, { status: 202 }));
  await settle();
  assert.equal(row.model.value, alternative);
  assert.equal(row.model.disabled, false);
  page.selectModel(group, manual);
  row.saveDefault.click();
  await settle();
  assert.deepEqual(page.defaultSaves, [{ station_id: station.id, group_id: primary.id, model: manual }]);
  assert.equal(row.model.value, manual);
  assert.equal(otherRow.model.value, secondary.model);
  assert.equal(row.defaultNote.hidden, false);
  assert.match(row.defaultNote.textContent, /模型/);
  assert.deepEqual(row.options.children.map((option) => option.textContent).sort(), [alternative, primary.model].sort());
  const syncedGroup = { ...group, model: alternative, models: [alternative], default_generation_model: manual };
  const freshPage = await generationPage([], [syncedGroup, secondary]);
  freshPage.navigation("groups").click();
  await settle();
  freshPage.openRow(syncedGroup);
  await settle();
  assert.equal(freshPage.historyRow(syncedGroup).model.value, manual);
  assert.equal(freshPage.historyRow(syncedGroup).defaultNote.hidden, false);
  assert.match(freshPage.historyRow(syncedGroup).defaultNote.textContent, /未找到/);
  assert.equal(freshPage.historyRow(secondary).model.value, secondary.model);
});

test("a rejected save retains the temporary model and leaves the saved default intact", async () => {
  const group = { ...primary, default_generation_model: "gpt-5.1" };
  const page = await generationPage([], [group]);
  page.navigation("groups").click();
  await settle();
  page.openRow(group);
  await settle();
  const row = page.historyRow(group);
  page.selectModel(group, "gpt-5.2");
  page.rejectDefault("暂时无法保存。");
  row.saveDefault.click();
  await settle();
  assert.equal(row.feedback.textContent, "暂时无法保存。");
  assert.equal(row.model.value, "gpt-5.2");
  assert.equal(row.saveDefault.disabled, false);
  assert.equal(row.generate.disabled, false);
  assert.match(row.defaultNote.textContent, /gpt-5\.1/);
  assert.deepEqual(page.submissions, []);
  assert.equal(page.historyRow(group).model.value, "gpt-5.2");
});

test("group detection expands the model selector without submitting", async () => {
  const first = { ...run(1, primary), judgment: "pass" };
  const second = run(2, { ...primary, model: secondary.model });
  const page = await generationPage([first, second], [primary]);
  page.navigation("groups").click();
  await page.refresh([first, second], [first, second].map(work => ({
    station_id: work.station_id, group_id: work.group_id, model: work.model,
    judgment: work.judgment, latest_work_id: work.id,
  })));
  const group = page.node("history").children[0];
  const count = group.querySelector(".history-passed-count");
  const judgment = group.querySelector(".history-judgment");
  const detect = group.querySelector(".history-group-detect");
  assert.equal(count.textContent, "1 个模型过关");
  assert.equal(count.hidden, false);
  assert.equal(judgment.textContent, "上次过关 · 新作品待判断");
  assert.equal(detect.textContent, "检测");
  assert.equal(group.querySelector(".history-group-models").hidden, true);
  detect.click();
  await settle();
  assert.equal(group.querySelector(".history-group-models").hidden, false);
  assert.equal(page.document.activeElement, page.historyRow(primary).model);
  assert.equal(page.historyRow(primary).model.value, primary.model);
  assert.equal(page.submissions.length, 0);
  page.openRow(primary);
  await settle();
  page.selectModel(primary, secondary.model);
  const model = page.node("history-ranking-model");
  model.value = primary.model;
  model.dispatchEvent(new Event("change"));
  await settle();
  assert.equal(count.hidden, true);
  assert.equal(judgment.textContent, "上次过关 · 新作品待判断");
  detect.click();
  assert.equal(page.historyRow(primary).model.value, secondary.model);
  assert.equal(page.submissions.length, 0);
});

test("the latest group work compares absolute generation times and breaks ties by ID", async () => {
  const mini = { ...primary, model: secondary.model };
  const other = { ...primary, model: "gpt-5.1" };
  const earlierWithLaterOffset = { ...run(4, mini), created_at: "2026-01-01T10:00:00+09:00" };
  const winner = { ...run(3, primary), created_at: "2026-01-01T02:00:00Z" };
  const tied = { ...run(2, other), created_at: "2026-01-01T11:00:00+09:00" };
  const page = await generationPage([earlierWithLaterOffset, winner, tied], [primary]);
  page.navigation("groups").click();
  await settle();

  const artwork = page.node("history").querySelector(".history-latest-work");
  assert.equal(artwork.querySelector("time").dateTime, winner.created_at);
  artwork.querySelector("button").click();
  assert.equal(page.node("single-preview").src, "/api/runs/3/preview");
});

test("opening a group's request details returns to the same reviewed ranking and scroll position", async () => {
  const work = { ...run(1, primary), judgment: "pass" };
  const from = "2026-11-11T04:56:00.123456Z";
  const expected = { station_id: String(station.id), group_id: String(primary.id), model: primary.model, from, exclude_failed: "true" };
  const ranking = {
    station_id: station.id, station_name: station.name, group_id: primary.id, group_name: primary.name,
    multiplier: 0.45, source: "estimated", estimated_count: 1, total: 1, comparable: 1,
  };
  const page = await generationPage([work], [primary],
    () => Response.json({ groups: [ranking], from }), (query) => {
      assert.deepEqual(Object.fromEntries(query), expected);
      return Response.json({ requests: [{
        id: "ranked-request", model: primary.model, protocol: "responses", status: "success",
        station_id: station.id, station_name: station.name, group_id: primary.id, group_name: primary.name,
        started_at: "2026-12-11T04:56:00Z", first_byte_ms: 250,
      }] });
    });
  page.navigation("groups").click();
  await page.refresh([work], [{
    station_id: station.id, group_id: primary.id, model: primary.model,
    judgment: "pass", judged_run_id: work.id, latest_work_id: work.id,
  }]);
  const period = page.node("history-ranking-period");
  period.value = "30d";
  period.dispatchEvent(new Event("change"));
  const model = page.node("history-ranking-model");
  model.value = primary.model;
  model.dispatchEvent(new Event("change"));
  const checkbox = page.node("history-passed-only");
  checkbox.checked = true;
  checkbox.dispatchEvent(new Event("change"));
  await settle();

  page.window.scrollTo(0, 420);
  const group = page.node("history").children[0];
  const button = (node, text) => node.querySelectorAll("button").find((item) => item.textContent === text);
  group.querySelector(".history-toggle").click();
  button(group, "查看请求").click();
  await settle();
  const requests = page.node("relay-channel-requests");
  assert.equal(page.node("page-groups").hidden, true);
  assert.equal(page.node("page-channel-requests").hidden, false);
  assert.equal(page.navigation("groups").getAttribute("aria-current"), "page");
  assert.match(requests.textContent, /近 30 天/);
  assert.match(requests.textContent, /首字耗时.*0.3 秒/);
  button(requests, "查看详情").click();
  const dialog = page.dialog();
  assert.equal(dialog.open, true);
  assert.match(dialog.textContent, /ranked-request/);
  button(dialog, "查看模型当前路由").click();
  await settle();
  assert.equal(page.node("page-models").hidden, false);
  assert.equal(page.requests.includes("/api/codex/routes"), false);
  page.node("return-to-request").click();
  assert.equal(dialog.open, true);
  assert.equal(page.navigation("groups").getAttribute("aria-current"), "page");
  button(dialog, "返回分组列表").click();

  assert.equal(dialog.open, false);
  assert.equal(page.node("page-channel-requests").hidden, true);
  assert.equal(page.node("page-groups").hidden, false);
  assert.equal(page.navigation("groups").getAttribute("aria-current"), "page");
  assert.equal(period.value, "30d");
  assert.equal(model.value, primary.model);
  assert.equal(checkbox.checked, true);
  assert.equal(page.window.scrollY, 420);
  assert.equal(group.hidden, false);
  assert.equal(group.querySelector(".history-toggle").getAttribute("aria-expanded"), "true");
});

test("a first failure refreshes filtered rankings and the request filter travels on each page", async () => {
  const reviewed = { ...run(3, primary), judgment: "pass" };
  const next = run(2, { ...primary, model: secondary.model });
  const conclusion = (work, judgment) => ({
    station_id: station.id, group_id: primary.id, model: work.model,
    judgment, judged_run_id: judgment ? work.id : null, latest_work_id: work.id, pending: !judgment,
  });
  const base = {
    station_id: station.id, station_name: station.name, group_id: primary.id, group_name: primary.name,
    source: "estimated", estimated_count: 1,
  };
  let newlyFailed = false;
  const page = await generationPage([reviewed, next], [primary], (query) => {
    const filtered = query.get("exclude_failed") === "true";
    const total = filtered && newlyFailed ? 1 : 2;
    return Response.json({ groups: [{ ...base, total, comparable: total, multiplier: total / 10 }] });
  }, (query) => {
    assert.equal(query.get("exclude_failed"), "true");
    if (query.has("before_id")) {
      assert.equal(query.get("before_id"), "first-page");
      assert.equal(query.get("before_time"), "2026-12-10T02:00:00Z");
      return Response.json({ requests: [], has_more: false });
    }
    return Response.json({ has_more: true, requests: [{
      id: "first-page", status: "success", model: primary.model, started_at: "2026-12-10T02:00:00Z",
    }] });
  });
  await page.refresh([reviewed, next], [conclusion(reviewed, "pass"), conclusion(next, null)]);
  page.navigation("groups").click();
  await settle();
  const checkbox = page.node("history-passed-only");
  const row = page.node("history").children[0];
  const multiplier = row.querySelector(".history-ranking-value");
  assert.equal(multiplier.textContent, "×0.2");
  checkbox.checked = true;
  checkbox.dispatchEvent(new Event("change"));
  await settle();
  assert.equal(multiplier.textContent, "×0.2");
  newlyFailed = true;
  await page.poll([reviewed, { ...next, judgment: "fail" }], undefined, [conclusion(reviewed, "pass"), conclusion(next, "fail")]);
  assert.equal(multiplier.textContent, "×0.1");
  row.querySelectorAll("button").find(button => button.textContent === "查看请求").click();
  await settle();
  const more = page.node("relay-channel-requests").querySelectorAll("button").find(button => button.textContent === "加载更多请求");
  assert.equal(more.hidden, false);
  more.click();
  await settle();
  assert.equal(more.hidden, true);
});

test("returning from group requests reloads ranking invalidated by station changes", async () => {
  const changed = { ...primary, name: "更新后的分组", multiplier: 0.35 };
  const updatedRanking = deferred();
  let group = primary;
  const rankings = () => Response.json({
    groups: [{
      station_id: station.id, station_name: station.name, group_id: group.id, group_name: group.name,
      multiplier: group.multiplier, source: "estimated", estimated_count: 1, total: 0, comparable: 0,
    }],
    models: [group.model],
  });
  const page = await generationPage([], [primary], () => group === primary ? rankings() : updatedRanking.promise,
    () => Response.json({ requests: [] }));
  page.navigation("groups").click();
  await settle();
  const row = page.node("history").children[0];
  const viewRequests = row.querySelectorAll("button").find(button => button.textContent === "查看请求");
  let anchorPosition = 500;
  let focusRestored = false;
  viewRequests.getBoundingClientRect = () => ({ top: anchorPosition - page.window.scrollY });
  viewRequests.focus = () => { focusRestored = true; };
  page.window.scrollTo(0, 420);
  viewRequests.click();
  await settle();
  assert.equal(page.node("page-channel-requests").hidden, false);
  group = changed;
  page.updateState([], [], [changed]);
  page.node("relay-channel-requests").querySelectorAll("button")
    .find(button => button.textContent === "返回分组列表").click();
  await settle();
  assert.equal(focusRestored, false);
  anchorPosition = 750;
  updatedRanking.resolve(rankings());
  await settle();

  assert.equal(page.node("page-groups").hidden, false);
  assert.equal(page.window.scrollY, 670);
  assert.equal(focusRestored, true);
  assert.equal(row.querySelector(".history-ranking-value").textContent, "×0.35");
  assert.equal(viewRequests.hidden, false);
});

test("station updates replace a pending ranking of the same scope and ignore its delayed results", async () => {
  const previousResponse = deferred();
  const updatedResponse = deferred();
  const readSignals = [];
  const updated = { ...primary, name: "更新后的分组", multiplier: 0.35 };
  const response = (groups) => Response.json({
    groups: groups.map((group) => ({
      station_id: station.id, station_name: station.name, group_id: group.id, group_name: group.name,
      multiplier: group.multiplier, source: "estimated", estimated_count: 1, total: 0, comparable: 0,
    })),
    models: [primary.model, secondary.model],
  });
  const page = await generationPage([], [primary, secondary], (query, signal) => {
    readSignals.push(signal);
    if (readSignals.length > 2) return Response.json({ error: "排名暂不可用。" }, { status: 503 });
    return readSignals.length === 1 ? previousResponse.promise : updatedResponse.promise;
  }, undefined, undefined, undefined, true);
  const history = page.node("history");
  const sources = () => history.querySelectorAll(".history-ranking-source").map((node) => node.textContent);
  const names = () => history.querySelectorAll(".history-group-name").map((node) => node.textContent);

  page.navigation("groups").click();
  assert.equal(history.hidden, true);
  assert.deepEqual(sources(), []);
  assert.equal(page.node("history-ranking-status").hidden, true);
  page.fireRankingTimer();
  assert.match(page.node("history-ranking-status").textContent, /正在读取/);
  await page.refresh([], [], [updated]);
  assert.equal(readSignals.length, 2);
  assert.equal(readSignals[0].aborted, true);
  assert.deepEqual(names(), []);
  assert.deepEqual(summaryReads(page), []);

  updatedResponse.resolve(response([updated]));
  await settle();
  previousResponse.resolve(response([primary, secondary]));
  await settle();
  assert.deepEqual(names(), [updated.name]);
  assert.deepEqual(sources(), ["计算倍率 · 80% 基准"]);
  assert.equal(history.querySelector(".history-ranking-value").textContent, "×0.35");

  page.node("history-ranking-retry").click();
  await settle();
  assert.match(page.node("history-ranking-status").textContent, /当前显示上次结果/);
  assert.equal(history.querySelector(".history-ranking-value").textContent, "×0.35");

  const period = page.node("history-ranking-period");
  period.value = "30d";
  period.dispatchEvent(new Event("change"));
  await settle();
  assert.match(page.node("history-ranking-status").textContent, /读取分组倍率排名失败/);
  assert.equal(page.node("history-ranking-retry").hidden, false);
  assert.equal(history.querySelector(".history-ranking").hidden, true);
  assert.deepEqual(sources(), ["缺少报价"]);
});

test("the workbench exposes import, direct routing and generation controls without target-channel controls", async () => {
  assert.match(indexSource, /id="relay-browser-connect"/);
  assert.match(indexSource, /data-page="models"[^\n]*>模型与接入</);
  assert.match(indexSource, /data-page="groups"/);
  assert.match(indexSource, /id="page-groups"/);
  assert.match(indexSource, /id="default-model-open"/);
  assert.match(indexSource, /id="detection-prompt"/);
  assert.match(indexSource, /id="detection-back"/);
  assert.match(indexSource, /id="detection-groups"/);
  assert.doesNotMatch(indexSource, /data-page="detection"|id="page-detection"|id="detection-form"/);
  assert.match(indexSource, /src="\/detection\.js" defer/);
  assert.match(indexSource, /id="codex-relay-models"/);
  assert.doesNotMatch(indexSource, /channel-settings|channel-target|history-channel|New API 渠道/);

  const page = await generationPage([run(1, primary)]);
  assert.equal(page.navigation("detection"), undefined);
  assert.deepEqual(page.startupRequests.filter(path => path.startsWith("/api/workbench/")), ["/api/workbench/config"]);
  for (const name of ["overview/live", "overview/period", "active-requests", "relay-settings"]) {
    assert.equal(page.startupRequests.filter(path => path.split("?")[0] === `/api/codex/${name}`).length, 1);
  }
  const row = page.openRow(primary);
  await settle();
  assert.equal(page.requests.includes("/api/state"), false);
  assert.equal(page.requests.filter(p => p === "/api/workbench/config").length, 1);
  assert.equal(row.querySelector(".history-generate").hidden, false);
  assert.equal(row.querySelector(".history-preview").querySelector("iframe").src, "/api/runs/1/preview");
  assert.doesNotMatch(row.textContent, /切到此分组|使用中/);
});

test("station workspace rows expose batch, group, and egress state and keep search filters local", async () => {
  const page = await generationPage([], [primary]);
  vm.runInContext("workspaceDataPage = 'stations'", page.context);
  await page.refresh();
  const rows = page.node("station-rows").children;
  assert.equal(rows.length, 1);
  assert.deepEqual(rows[0].children.map(cell => cell.attributes.get("data-label")), ["站点", "可用分组", "出站方式", "最近更新", "操作"]);
  assert.equal(rows[0].children[1].textContent, "1 / 1");
  assert.equal(rows[0].children[2].textContent, "直连");
  assert.equal(rows[0].children[3].textContent, "暂无更新记录");
  assert.equal(rows[0].children[4].children[0].textContent, "同步");
  assert.equal(rows[0].children[4].children[1].textContent, "设置");
  const search = page.node("station-search");
  search.value = "absent";
  search.dispatchEvent(new Event("input"));
  assert.equal(rows[0].hidden, true);
  assert.match(page.node("station-list-empty").textContent, /没有匹配的站点/);
  search.value = "测试";
  search.dispatchEvent(new Event("input"));
  page.node("station-egress-filter").value = "proxy";
  page.node("station-egress-filter").dispatchEvent(new Event("change"));
  assert.equal(rows[0].hidden, true);
  page.node("station-egress-filter").value = "direct";
  page.node("station-egress-filter").dispatchEvent(new Event("change"));
  assert.equal(rows[0].hidden, false);
});

test("generation opens the first card immediately and keeps that card and both scroll positions through polling", async () => {
  const history = [run(2, primary), run(1, primary), run(4, secondary), run(3, secondary)];
  const page = await generationPage(history, [primary, secondary]);
  const row = page.openRow(primary);
  await settle();
  const track = row.querySelector(".history-track");
  const otherTrack = page.openRow(secondary).querySelector(".history-track");
  await settle();
  const oldCard = track.firstElementChild;
  const generate = row.querySelector(".history-generate");
  track.scrollLeft = 240;
  otherTrack.scrollLeft = 180;

  generate.click();

  assert.equal(page.submissions.length, 1);
  assert.deepEqual(page.submissions[0].body, { station_id: station.id, group_id: primary.id, model: primary.model });
  assert.equal(track.scrollLeft, 0);
  assert.equal(otherTrack.scrollLeft, 180);
  const card = track.firstElementChild;
  assert.equal(card.querySelector(".run-status").textContent, "正在提交…");
  assert.ok(card.querySelector(".history-preview").querySelector(".run-placeholder"));
  assert.equal(track.children.length, 3);
  assert.ok(track.children[1] === oldCard);
  generate.click();
  assert.equal(page.submissions.length, 1);

  track.scrollLeft = 175;
  const releaseState = page.delayState();
  page.submissions[0].resolve(Response.json({ ids: [5] }, { status: 202 }));
  await settle();
  assert.ok(track.firstElementChild === card);
  assert.equal(card.querySelector(".run-status").textContent, "已受理");
  assert.equal(track.scrollLeft, 175);

  const active = [run(5, primary, "running"), ...history];
  releaseState(active);
  await settle();
  await page.poll(active);
  assert.ok(track.firstElementChild === card);
  assert.equal(track.children.length, 3);
  assert.equal(track.scrollLeft, 175);
  assert.equal(otherTrack.scrollLeft, 180);

  track.scrollLeft = 230;
  await page.poll([run(5, primary), ...history]);
  assert.ok(track.firstElementChild === card);
  assert.equal(card.querySelector(".run-status").textContent, "已完成");
  assert.equal(card.querySelector("iframe").src, "/api/runs/5/preview");
  assert.equal(track.children.length, 3);
  assert.ok(track.children[1] === oldCard);
  assert.equal(track.scrollLeft, 230);
  assert.equal(otherTrack.scrollLeft, 180);
  assert.equal(generate.disabled, false);
});

test("an empty row shows the first submission and restores the empty state after rejection", async () => {
  const page = await generationPage();
  const row = page.openRow(primary);
  await settle();
  const track = row.querySelector(".history-track");
  const empty = row.querySelector(".history-empty");
  const generate = row.querySelector(".history-generate");
  assert.equal(track.hidden, true);
  assert.equal(empty.hidden, false);

  generate.click();
  assert.equal(track.hidden, false);
  assert.equal(empty.hidden, true);
  assert.equal(track.children.length, 1);
  assert.equal(track.firstElementChild.querySelector(".run-status").textContent, "正在提交…");

  const reason = "该分组的 GPT 模型已变更。";
  page.submissions[0].resolve(Response.json({ error: reason }, { status: 400 }));
  await settle();
  assert.equal(track.children.length, 0);
  assert.equal(track.hidden, true);
  assert.equal(empty.hidden, false);
  const feedback = row.querySelectorAll(".history-row-feedback");
  assert.ok(feedback.some(node => !node.hidden && node.textContent === reason));
  assert.equal(generate.disabled, false);
});

test("an accepted generation displays the failure reason on the same card", async () => {
  const page = await generationPage();
  const row = page.openRow(primary);
  await settle();
  const track = row.querySelector(".history-track");
  row.querySelector(".history-generate").click();
  const card = track.firstElementChild;
  assert.ok(card);

  const releaseState = page.delayState();
  page.submissions[0].resolve(Response.json({ ids: [1] }, { status: 202 }));
  await settle();
  releaseState([run(1, primary, "running")]);
  await settle();

  const reason = "上游请求超时。";
  await page.poll([run(1, primary, "error", reason)]);
  assert.equal(track.children.length, 1);
  assert.ok(track.firstElementChild === card);
  assert.equal(card.querySelector(".run-status").textContent, "失败");
  assert.equal(card.querySelector(".history-preview").textContent, reason);
  assert.equal(row.querySelector(".history-generate").disabled, false);
});

test("streaming cards show receipt and advance local timing during silent polls", async () => {
  const old = run(1, primary);
  const started = Date.parse("2026-01-01T00:00:02Z");
  const waiting = {
    ...run(2, primary, "running"),
    metrics: { started_at_ms: started, first_text_ms: null, last_output_at_ms: null, characters: 0 },
  };
  const page = await generationPage([old]);
  const track = page.openRow(primary).querySelector(".history-track");
  await settle();
  const oldPreview = track.firstElementChild.querySelector("iframe");
  assert.equal(track.firstElementChild.querySelector(".run-metrics").hidden, true);
  page.setNow(started + 1000);
  await page.poll([waiting, old], 30000);

  const card = track.firstElementChild;
  const metrics = card.querySelector(".run-metrics");
  const readMetrics = () => metrics.children.map((field) => field.children.map((part) => part.textContent));
  assert.equal(card.querySelector(".run-status").textContent, "等待模型输出");
  assert.equal(metrics.hidden, false);
  assert.deepEqual(readMetrics(), [
    ["首字耗时", "—"], ["已用时间", "1.0 秒"], ["已接收字符", "0"], ["最近输出", "—"],
  ]);

  await page.poll([{ ...waiting, metrics: { ...waiting.metrics, characters: 2 } }, old], 2000);
  assert.equal(card.querySelector(".run-status").textContent, "等待模型输出");

  const streaming = {
    ...waiting,
    metrics: { ...waiting.metrics, first_text_ms: 1500, last_output_at_ms: started + 2000, characters: 1234 },
  };
  page.setNow(started + 3000);
  await page.poll([streaming, old], 2000);
  assert.equal(card.querySelector(".run-status").textContent, "正在生成");
  assert.deepEqual(readMetrics(), [
    ["首字耗时", "1.5 秒"], ["已用时间", "3.0 秒"], ["已接收字符", "1,234"], ["最近输出", "1.0 秒前"],
  ]);
  page.setNow(started + 5000);
  await page.poll([streaming, old], 2000);
  assert.deepEqual(readMetrics(), [
    ["首字耗时", "1.5 秒"], ["已用时间", "5.0 秒"], ["已接收字符", "1,234"], ["最近输出", "3.0 秒前"],
  ]);

  const finished = { ...streaming, status: "success", metrics: { ...streaming.metrics, duration_ms: 5200, output_tokens: 876 } };
  await page.poll([finished, old], 2000);
  assert.equal(track.firstElementChild, card);
  assert.equal(track.children[1].querySelector("iframe"), oldPreview);
  assert.equal(card.querySelector("iframe").src, "/api/runs/2/preview");
  assert.deepEqual(readMetrics(), [
    ["首字耗时", "1.5 秒"], ["总耗时", "5.2 秒"], ["正文字数", "1,234"], ["输出 Token", "876"],
  ]);
});

test("a state read that sees the new run before the submission response keeps one card for it", async () => {
  const history = run(1, primary);
  const page = await generationPage([history]);
  const row = page.openRow(primary);
  await settle();
  const track = row.querySelector(".history-track");
  row.querySelector(".history-generate").click();
  const card = track.firstElementChild;
  assert.equal(card.querySelector(".run-status").textContent, "正在提交…");

  const active = [run(2, primary, "running"), history];
  await page.refresh(active);
  assert.ok(track.firstElementChild === card);
  assert.equal(card.querySelector(".run-status").textContent, "正在提交…");
  assert.equal(track.children.length, 2);

  page.submissions[0].resolve(Response.json({ ids: [2] }, { status: 202 }));
  await settle();
  assert.ok(track.firstElementChild === card);
  assert.equal(card.querySelector(".run-status").textContent, "生成中");
  assert.equal(track.children.length, 2);

  await page.poll([run(2, primary), history]);
  assert.ok(track.firstElementChild === card);
  assert.equal(card.querySelector("iframe").src, "/api/runs/2/preview");
  assert.equal(track.children.length, 2);
});

test("a conflicting submission reports rejection and shows the active run from the workbench state", async () => {
  const page = await generationPage();
  const row = page.openRow(primary);
  await settle();
  const track = row.querySelector(".history-track");
  const generate = row.querySelector(".history-generate");
  generate.click();
  const card = track.firstElementChild;
  assert.equal(card.querySelector(".run-status").textContent, "正在提交…");

  const reason = "该分组已有生成任务。";
  const releaseState = page.delayState();
  page.submissions[0].resolve(Response.json({ error: reason, code: "group_run_active" }, { status: 409 }));
  await settle();
  assert.equal(track.children.length, 0);
  assert.ok(row.querySelectorAll(".history-row-feedback").some(node => !node.hidden && node.textContent === reason));

  releaseState([run(1, primary, "running")]);
  await settle();
  assert.equal(track.children.length, 1);
  assert.equal(track.firstElementChild.querySelector(".run-status").textContent, "生成中");
  assert.equal(generate.disabled, true);
});

test("waiting pelican demand shows merged reasons without blocking manual generation", async () => {
  const page = await generationPage();
  const demand = { station_id: station.id, group_id: primary.id, model: primary.model, reasons: ["expired", "count"] };
  await page.refresh([], [], [primary], [demand]);
  assert.equal(page.progress.hidden, false);
  assert.equal(page.progressSummary.textContent, "1 个组合待测");
  assert.equal(page.jobList.children.length, 1);
  assert.match(page.jobList.firstElementChild.textContent, /测试站.*主分组.*gpt-5-nano.*检测过期.*请求量达标/);
  assert.equal(page.openRow(primary).querySelector(".history-generate").disabled, false);
  await settle();
  await page.refresh([]);
  assert.equal(page.progress.hidden, true);
});

test("separate workbench sessions follow the same queued run through completion", async () => {
  const pages = await Promise.all([generationPage(), generationPage()]);
  const tracks = pages.map(page => page.openRow(primary).querySelector(".history-track"));
  await settle();
  for (const page of pages) page.openRow(primary).querySelector(".history-generate").click();
  await settle();
  const cards = tracks.map(track => track.firstElementChild);
  const queued = [run(1, primary, "queued")];
  const releases = pages.map(page => page.delayState());
  pages[0].submissions[0].resolve(Response.json({ ids: [1] }, { status: 202 }));
  pages[1].submissions[0].resolve(Response.json({ error: "该分组已有生成任务。", code: "group_run_active" }, { status: 409 }));
  await settle();
  for (const release of releases) release(queued);
  await settle();

  for (const [index, page] of pages.entries()) {
    const track = tracks[index];
    const card = track.firstElementChild;
    const generate = page.openRow(primary).querySelector(".history-generate");
  await settle();
    assert.equal(track.children.length, 1);
    if (index === 0) assert.equal(card, cards[0]);
    else assert.notEqual(card, cards[1]);
    assert.equal(card.querySelector(".run-status").textContent, "排队中");
    assert.equal(page.progress.tagName, "DETAILS");
    assert.equal(page.progressSummary.tagName, "SUMMARY");
    assert.equal(page.progressSummary.id, "history-progress-summary");
    assert.equal(page.progressSummary.textContent, "1 个任务排队中");
    assert.equal(page.jobList.tagName, "UL");
  assert.ok(page.jobList.children.some((item) => /主分组.*gpt-5-nano.*排队中/.test(item.textContent)));
    assert.equal(generate.disabled, true);

    const running = [run(1, primary, "running")];
    await page.poll(running, 2000);
    assert.equal(card.querySelector(".run-status").textContent, "生成中");
    assert.equal(page.progressSummary.textContent, "1 个任务生成中");
    assert.ok(page.jobList.children.some((item) => /主分组.*gpt-5-nano.*生成中/.test(item.textContent)));

    await page.poll([run(1, primary)], 2000);
    assert.equal(track.children.length, 1);
    assert.equal(track.firstElementChild, card);
    assert.equal(card.querySelector("iframe").src, "/api/runs/1/preview");
    assert.equal(page.progress.hidden, true);
    assert.equal(generate.disabled, false);
  }
});

test("an idle page discovers remote runs and preserves visible cards and scroll positions", async () => {
  const history = [run(4, primary), run(3, primary), run(2, primary), run(1, primary), run(5, secondary)];
  const page = await generationPage(history, [primary, secondary]);
  const row = page.openRow(primary);
  await settle();
  const generate = row.querySelector(".history-generate");
  const track = row.querySelector(".history-track");
  const otherTrack = page.openRow(secondary).querySelector(".history-track");
  await settle();
  const previews = track.querySelectorAll("iframe");
  track.scrollLeft = 243;
  otherTrack.scrollLeft = 65;

  const failedRun = run(6, primary, "running");
  const successfulRun = run(7, secondary, "queued");
  await page.poll([failedRun, successfulRun, ...history], 30000);
  const card = track.firstElementChild;
  const otherCard = otherTrack.firstElementChild;
  assert.equal(card.querySelector(".run-status").textContent, "生成中");
  assert.equal(otherCard.querySelector(".run-status").textContent, "排队中");
  assert.equal(page.progressSummary.textContent, "1 个任务排队中 · 1 个任务生成中");
  assert.ok(page.jobList.children.some((item) => /主分组/.test(item.textContent)));
  assert.ok(page.jobList.children.some((item) => /备用分组/.test(item.textContent)));
  assert.equal(generate.disabled, true);
  assert.deepEqual(track.querySelectorAll("iframe"), previews);

  const failed = run(6, primary, "error", "上游请求超时。");
  const successful = run(7, secondary);
  await page.poll([failed, successful, ...history], 2000);
  assert.equal(track.firstElementChild, card);
  assert.equal(otherTrack.firstElementChild, otherCard);
  assert.equal(card.querySelector(".history-preview").textContent, failed.error);
  assert.equal(otherCard.querySelector("iframe").src, "/api/runs/7/preview");
  assert.deepEqual(track.querySelectorAll("iframe"), previews);
  assert.equal(track.scrollLeft, 243);
  assert.equal(otherTrack.scrollLeft, 65);
  assert.equal(generate.disabled, false);

  await page.poll([run(8, primary, "queued"), failed, successful, ...history], 30000);
  assert.equal(track.firstElementChild.querySelector(".run-status").textContent, "排队中");
  assert.equal(generate.disabled, true);

  page.hide();
  await page.refresh([run(8, primary), failed, successful, ...history]);
  assert.equal(track.firstElementChild.querySelector("iframe").src, "/api/runs/8/preview");
  assert.equal(generate.disabled, false);
});

test("a conflicting older-model run appears in the same group track and locks its generation controls", async () => {
  const olderModel = { ...primary, model: "gpt-4.1" };
  const page = await generationPage();
  const row = page.openRow(primary);
  await settle();
  const track = row.querySelector(".history-track");
  row.querySelector(".history-generate").click();

  const queued = run(1, olderModel, "queued");
  await page.refresh([queued]);
  assert.equal(track.firstElementChild.querySelector(".run-status").textContent, "正在提交…");
  const release = page.delayState();
  page.submissions[0].resolve(Response.json({ error: "该分组已有生成任务。", code: "group_run_active" }, { status: 409 }));
  await settle();
  const card = track.firstElementChild;
  assert.equal(track.children.length, 1);
  assert.equal(card.querySelector(".run-status").textContent, "排队中");
  assert.equal(card.querySelector(".run-model").textContent, olderModel.model);
  assert.equal(row.querySelector(".history-generate").disabled, true);
  assert.equal(page.historyRow(primary).model.disabled, true);
  release([run(1, olderModel)]);
  await settle();
  assert.equal(track.firstElementChild, card);
  assert.equal(card.querySelector("iframe").src, "/api/runs/1/preview");
  assert.equal(row.querySelector(".history-generate").disabled, false);
  assert.equal(page.historyRow(primary).model.disabled, false);
});

test("failed and timed-out cards retry their original model in place and respect their group lock", async () => {
  const old = { ...run(1, primary), judgment: "pass" };
  const retest = run(2, primary, "timeout");
  const first = {
    ...run(3, { ...secondary, model: "gpt-4.1" }, "error", "上游中断了输出。"),
    metrics: { first_text_ms: 1250, duration_ms: 6000, characters: 74, output_tokens: null },
  };
  const active = run(4, { ...primary, model: secondary.model }, "running");
  const conclusion = [{
    station_id: station.id, group_id: primary.id, model: primary.model,
    judgment: "pass", judged_run_id: old.id, latest_work_id: old.id,
  }];
  const page = await generationPage([old, retest, first, active], [primary, secondary]);
  page.navigation("groups").click();
  await page.refresh([old, retest, first, active], conclusion);
  page.openRow(secondary);
  await settle();
  page.openRow(primary);
  await settle();
  const firstRow = page.historyRow(secondary);
  const retestRow = page.historyRow(primary);
  const preview = retestRow.cards.get(old.id).preview.querySelector("iframe");
  const work = page.node("history").querySelector(".history-latest-work");
  assert.equal(work.querySelector("iframe").src, "/api/runs/1/preview");
  assert.match(retestRow.conclusion.textContent, /过关/);
  const retestCard = retestRow.cards.get(retest.id);
  assert.equal(retestCard.status.textContent, "超时");
  assert.equal(retestCard.retry.hidden, false);
  assert.equal(retestCard.retry.disabled, true);
  const firstCard = firstRow.cards.get(first.id);
  const firstRetry = firstCard.retry;
  assert.equal(firstCard.status.textContent, "失败");
  assert.equal(firstCard.preview.textContent, first.error);
  assert.deepEqual(firstCard.metrics.children.map((field) => field.children.map((part) => part.textContent)), [
    ["首字耗时", "1.3 秒"], ["总耗时", "6.0 秒"], ["正文字数", "74"], ["输出 Token", "—"],
  ]);
  assert.equal(firstCard.node.querySelectorAll("button").includes(firstRetry), true);
  assert.equal(firstRetry.disabled, false);
  const temporaryModel = "gpt-5.1";
  page.selectModel(secondary, temporaryModel);
  firstRetry.click();
  assert.deepEqual(page.submissions[0].body, { station_id: station.id, group_id: secondary.id, model: first.model });
  assert.equal(firstRow.model.value, temporaryModel);
  assert.equal(firstRow.model.disabled, true);
  assert.deepEqual(page.defaultSaves, []);
  assert.equal(page.node("page-groups").hidden, false);
  assert.ok(firstRetry.hidden || firstRetry.disabled);
  assert.equal(retestRow.cards.get(old.id).preview.querySelector("iframe"), preview);

  await page.refresh([old, retest, first], conclusion);
  assert.equal(retestCard.retry.disabled, false);
  retestCard.retry.click();
  assert.deepEqual(page.submissions[1].body, { station_id: station.id, group_id: primary.id, model: retest.model });
  assert.equal(retestRow.cards.get(old.id).preview.querySelector("iframe"), preview);

  await page.refresh([old, retest, first], conclusion, [{ ...primary, relay_unavailable: true }, secondary]);
  assert.equal(retestRow.node.parent.parent.hidden, true);
  assert.equal(retestCard.retry.disabled, true);
  assert.equal(work.querySelector("iframe").src, "/api/runs/1/preview");
});

test("group detection expands and focuses its model without submitting", async () => {
  const historicalModel = { ...primary, model: "openai/gpt-4.1" };
  const old = { ...run(1, historicalModel), judgment: "pass" };
  const timeout = run(2, historicalModel, "timeout", "上游请求超时。");
  const page = await generationPage([timeout, old], [primary, secondary]);
  const conclusion = {
    station_id: old.station_id, group_id: old.group_id, model: old.model,
    judgment: "pass", judged_run_id: 1, latest_work_id: 1, pending: false,
  };
  await page.refresh([timeout, old], [conclusion]);
  page.navigation("groups").click();
  const group = page.node("history").children[0];
  const detect = group.querySelector(".history-group-detect");
  const models = group.querySelector(".history-group-models");
  const row = page.historyRow(primary);
  page.selectModel(primary, historicalModel.model);
  assert.equal(detect.textContent, "检测");
  assert.equal(models.hidden, true);
  detect.click();
  await settle();
  assert.equal(models.hidden, false);
  assert.equal(page.document.activeElement, page.historyRow(primary).model);
  assert.equal(page.historyRow(primary).model.value, historicalModel.model);
  assert.equal(page.submissions.length, 0);
  assert.equal(row.node.querySelector(".history-detect"), null);
  assert.equal(row.node.querySelectorAll(".history-generate").length, 1);
  const cards = row.node.querySelectorAll(".history-card");
  assert.equal(cards.length, 2);
  assert.equal(cards[0].querySelector(".run-status").textContent, "超时");
  assert.equal(cards[1].querySelector("iframe").src, "/api/runs/1/preview");
});

test("opening and changing a historical review keeps the newer conclusion and follows later server changes", async () => {
  const oldest = { ...run(1, primary), judgment: "fail" };
  const judged = { ...run(2, primary), judgment: "pass" };
  const pending = run(3, primary);
  const page = await generationPage([pending, judged, oldest], [primary]);
  const conclusion = {
    station_id: station.id, group_id: primary.id, model: primary.model,
    judgment: "pass", judged_run_id: 2, latest_work_id: 3, pending: true,
  };
  await page.refresh([pending, judged, oldest], [conclusion]);
  const node = page.node;
  page.navigation("groups").click();
  const row = page.openRow(primary);
  await settle();
  assert.match(page.historyRow(primary).conclusion.textContent, /上次过关 · 新作品待判断/);
  row.querySelectorAll(".history-card")
    .find((card) => card.querySelector("iframe")?.src === "/api/runs/1/preview")
    .querySelector(".history-preview").click();
  assert.equal(node("preview-dialog").open, true);
  assert.equal(node("single-preview").src, "/api/runs/1/preview");
  assert.match(node("preview-judgment").textContent, /不过关/);
  node("preview-pass").click();
  assert.deepEqual(page.reviews, [{ runId: 1, judgment: "pass" }]);
  await page.refresh([pending, judged, { ...oldest, judgment: "pass" }], [conclusion]);
  assert.equal(node("preview-pass").getAttribute("aria-pressed"), "true");
  assert.match(page.historyRow(primary).conclusion.textContent, /上次过关 · 新作品待判断/);
  await page.refresh([pending, judged, oldest], [conclusion]);
  assert.equal(node("preview-fail").getAttribute("aria-pressed"), "true");
  node("preview-dialog").close();
  assert.equal(node("page-groups").hidden, false);
  assert.equal(page.requests.includes("/api/codex/routes"), false);
});

test("评审保存成功后自动打开同组历史中下一张未判断作品", async () => {
  const alternative = { ...primary, model: "gpt-5.1" };
  const newest = run(3, primary);
  const current = run(2, alternative);
  const older = run(1, primary);
  const group = { ...primary, models: [primary.model, alternative.model] };
  const page = await generationPage([newest, current, older], [group]);
  page.navigation("groups").click();
  await settle();
  page.openRow(group);
  await settle();
  page.historyRow(group).cards.get(3).preview.click();
  await settle();
  assert.equal(page.node("single-preview").src, "/api/runs/3/preview");
  assert.equal(page.node("preview-previous").disabled, true);
  assert.equal(page.node("preview-next").disabled, false);

  page.node("preview-pass").click();
  await settle();
  assert.deepEqual(page.reviews, [{ runId: 3, judgment: "pass" }]);
  assert.equal(page.node("single-preview").src, "/api/runs/2/preview");
  assert.equal(page.node("preview-title").textContent, alternative.model);
  assert.equal(page.node("preview-detail").textContent.includes("主分组"), true);
  assert.match(page.node("preview-judgment").textContent, /待判断/);

  page.node("preview-next").click();
  await settle();
  assert.equal(page.node("single-preview").src, "/api/runs/1/preview");
  assert.deepEqual(page.reviews, [{ runId: 3, judgment: "pass" }]);
  page.node("preview-previous").click();
  assert.equal(page.node("single-preview").src, "/api/runs/2/preview");
});

test("没有更多待判断作品时保留当前预览并明确提示", async () => {
  const current = run(2, primary);
  const older = { ...run(1, primary), judgment: "fail" };
  const page = await generationPage([current, older], [primary]);
  page.navigation("groups").click();
  await settle();
  page.openRow(primary);
  await settle();
  page.historyRow(primary).cards.get(2).preview.click();
  page.node("preview-pass").click();
  await settle();
  assert.deepEqual(page.reviews, [{ runId: 2, judgment: "pass" }]);
  assert.equal(page.node("single-preview").src, "/api/runs/2/preview");
  assert.match(page.node("preview-review-message").textContent, /已保存判断/);
  assert.match(page.node("preview-review-message").textContent, /没有更多待判断作品/);
});

test("保存判断失败时不切换预览作品", async () => {
  const current = run(2, primary);
  const older = run(1, primary);
  const page = await generationPage([current, older], [primary]);
  const originalFetch = page.context.fetch;
  page.context.fetch = async (path, options) => {
    if (path === "/api/runs/1/judgment") return Response.json({ error: "判断保存失败" }, { status: 500 });
    return originalFetch(path, options);
  };
  page.navigation("groups").click();
  await settle();
  page.openRow(primary);
  await settle();
  page.historyRow(primary).cards.get(1).preview.click();
  page.node("preview-pass").click();
  await settle();
  assert.deepEqual(page.reviews, []);
  assert.equal(page.node("single-preview").src, "/api/runs/1/preview");
  assert.match(page.node("preview-review-message").textContent, /判断保存失败/);
});

test("通知设置独立加载与保存补提醒，拒绝越界间隔，关闭时保留分钟数", async () => {
  const { context, node } = await generationPage();
  const saves = [];
  context.fetch = async (path, options) => {
    assert.equal(path, "/api/notifications/reminder");
    if (options.body) saves.push(JSON.parse(options.body));
    return Response.json(saves.at(-1) ?? { enabled: true, interval_minutes: 15 });
  };
  vm.runInContext(readFileSync(join(__dirname, "review-reminders.js"), "utf8"), context);
  node("notification-settings").click();
  await settle();
  const enabled = node("review-reminder-enabled");
  const interval = node("review-reminder-interval");
  const submit = () => node("review-reminder-form").dispatchEvent(new Event("submit", { cancelable: true }));
  assert.equal(enabled.checked, true);
  assert.equal(interval.value, "15");
  for (const value of ["", "0", "1.5", "1441"]) {
    interval.value = value;
    submit();
    assert.match(node("review-reminder-status").textContent, /1–1440/);
  }
  interval.value = "1440";
  submit();
  await settle();
  enabled.checked = false;
  enabled.dispatchEvent(new Event("change"));
  assert.equal(interval.disabled, true);
  submit();
  await settle();
  assert.deepEqual(saves, [{ enabled: true, interval_minutes: 1440 }, { enabled: false, interval_minutes: 1440 }]);
  node("notification-settings").click();
  await settle();
  assert.equal(enabled.checked, false);
  assert.equal(interval.value, "1440");
  assert.equal(interval.disabled, true);
});

test("站内通知只弹出新增消息，点击打开对应作品，全部已读限定在列表最新编号", async () => {
  const page = await generationPage();
  const { node, context, document } = page;
  const items = [{ id: 1, created_ms: Date.now(), run: run(7, primary), read: false }];
  const writes = [];
  const originalFetch = context.fetch;
  context.fetch = async (path, options) => {
    if (!path.startsWith("/api/notifications")) return originalFetch(path, options);
    if (path.endsWith("/summary")) return Response.json({
      unread: items.filter(item => !item.read).length, latest_id: items.at(-1).id,
    });
    if (options.body) {
      writes.push([path, JSON.parse(options.body)]);
      for (const item of items) {
        if (path.endsWith("/" + item.id + "/read") || item.id <= JSON.parse(options.body).through_id) item.read = true;
      }
      return Response.json({ read: true });
    }
    if (path.includes("?after=")) return Response.json({ items: items.filter(item => item.id > Number.parseInt(path.split("=")[1], 10)) });
    return Response.json({ items: items.toReversed() });
  };
  const toasts = node("notification-toasts");
  toasts.prepend = child => toasts.insertBefore(child, toasts.firstElementChild);
  node("notification-panel").hidden = true;
  vm.runInContext(readFileSync(join(__dirname, "notifications.js"), "utf8"), context);
  await settle();
  assert.equal(node("notification-count").textContent, "1");
  assert.equal(toasts.children.length, 0);
  items.push({ id: 2, created_ms: Date.now(), run: run(19, primary), read: false });
  document.dispatchEvent(new Event("visibilitychange"));
  await settle();
  assert.equal(toasts.children.length, 1);
  toasts.querySelector(".notification-item").click();
  await settle();
  assert.equal(node("single-preview").src, "/api/runs/19/preview");
  assert.equal(node("notification-count").textContent, "1");
  node("preview-dialog").close();
  node("notification-bell").click();
  await settle();
  assert.equal(writes.length, 1);
  assert.equal(node("notification-list").children.length, 2);
  node("notification-read-all").click();
  await settle();
  assert.deepEqual(writes, [["/api/notifications/2/read", {}], ["/api/notifications/read-all", { through_id: 2 }]]);
  assert.equal(node("notification-count").hidden, true);
});

test("铃铛分类保留已读异常和历史，评审后跨组合继续，不回到旧作品", async () => {
  const latest = run(8, primary);
  const previous = run(7, primary);
  const other = { ...run(6, secondary), station_id: 12, station_name: "第二站" };
  const page = await generationPage([latest, previous, other]);
  const { node, context } = page;
  const records = [
    { id: 4, run: latest, event: "quality_paused", result: "fail" },
    { id: 3, run: latest, event: "count" },
    { id: 2, run: previous, event: "manual" },
    { id: 1, run: other, event: "recovery" },
  ].map(item => ({ ...item, created_ms: Date.now(), read: true }));
  const originalFetch = context.fetch;
  context.fetch = async (path, options) => {
    if (!path.startsWith("/api/notifications")) return originalFetch(path, options);
    if (path.endsWith("/summary")) return Response.json({ latest_id: 4, unread: 0, judged: page.reviews.length });
    const view = new URL(path, "https://example.test").searchParams.get("view");
    const items = records.filter(item => view === "all" || (view === "exceptions" && item.id === 4) ||
      (view === "pending" && [1, 3].includes(item.id) && !page.reviews.some(review => review.runId === item.run.id)));
    return Response.json({ items });
  };
  node("notification-panel").hidden = true;
  vm.runInContext(readFileSync(join(__dirname, "notifications.js"), "utf8"), context);
  await settle();
  node("notification-bell").click();
  await settle();
  const list = node("notification-list");
  assert.equal(list.children.length, 2);
  node("notification-exceptions").click();
  await settle();
  assert.match(list.textContent, /质量暂停/);
  node("notification-all").click();
  await settle();
  assert.equal(list.children.length, 4);
  node("notification-pending").click();
  await settle();
  list.children[0].click();
  node("preview-pass").click();
  await settle();
  assert.equal(node("single-preview").src, "/api/runs/6/preview");
  node("preview-fail").click();
  await settle();
  assert.match(node("preview-review-message").textContent, /没有更多待评审作品/);
});

test("耗尽通知显示最后结果并直达模型路由处理", async () => {
  const latest = run(8, primary);
  const { node, context } = await generationPage([latest]);
  const originalFetch = context.fetch;
  context.fetch = async (path, options) => {
    if (!path.startsWith("/api/notifications")) return originalFetch(path, options);
    if (path.endsWith("/summary")) return Response.json({ latest_id: 1, unread: 0, judged: 1 });
    return Response.json({ items: [{ id: 1, run: latest, event: "recovery_exhausted", result: "fail", read: true, created_ms: Date.now() }] });
  };
  node("notification-panel").hidden = true;
  vm.runInContext(readFileSync(join(__dirname, "notifications.js"), "utf8"), context);
  node("notification-bell").click();
  await settle();
  const item = node("notification-list").children[0];
  assert.match(item.textContent, /恢复额度耗尽.*仍不过关.*处理计划/);
  item.click();
  await settle();
  assert.equal(node("page-crumb").textContent, "模型与接入");
});

test("飞书机器人配置不回填凭据，测试只使用已保存的地址并展示失败", async () => {
  const { node, context } = await generationPage();
  const posts = [];
  context.fetch = async (path, options) => {
    if (options.body) posts.push([path, JSON.parse(options.body)]);
    return Response.json({ configured: posts.length > 0, signed: posts.length > 0,
      origin: "https://workspace.example.test", last_ms: posts.length === 2 ? Date.now() : 0,
      last_result: posts.length === 2 ? "测试失败：连接飞书超时。" : "" });
  };
  assert.match(indexSource, /src="\/feishu.js"/);
  vm.runInContext(readFileSync(join(__dirname, "feishu.js"), "utf8"), context);
  node("notification-settings").click();
  await settle();
  assert.equal(node("feishu-test").disabled, true);
  node("feishu-webhook").value = "fixture-address";
  node("feishu-secret").value = "fixture-signature";
  node("feishu-robot").dispatchEvent(new Event("submit"));
  await settle();
  assert.equal(node("feishu-webhook").value, "");
  assert.equal(node("feishu-secret").value, "");
  assert.match(node("feishu-secret").placeholder, /已设置/);
  node("feishu-test").click();
  await settle();
  assert.match(node("feishu-result").textContent, /超时/);
  assert.deepEqual(posts, [
    ["/api/notifications/feishu", { webhook: "fixture-address", secret: "fixture-signature" }],
    ["/api/notifications/feishu/test", {}],
  ]);
});

test("通知设置分别保存浏览器和飞书订阅", async () => {
  const { node, context } = await generationPage();
  const saved = [];
  context.fetch = async (path, options) => {
    if (path.endsWith("/summary")) return Response.json({ latest_id: 0, unread: 0 });
    assert.equal(path, "/api/notifications/subscriptions");
    if (options.body) {
      saved.push(JSON.parse(options.body));
      return Response.json(saved.at(-1));
    }
    return Response.json({ browser: { enabled: false, events: ["first"] }, feishu: { enabled: true, events: ["count"] } });
  };
  vm.runInContext(readFileSync(join(__dirname, "notifications.js"), "utf8"), context);
  node("notification-settings").click();
  await settle();
  const form = node("notification-browser");
  const inputs = form.querySelectorAll("input");
  const { triggers, exceptions } = require("../testdata/pelican-events.json");
  assert.deepEqual(Array.from(inputs).slice(1).map(input => input.value).sort(), [...Object.keys(triggers), ...exceptions].sort());
  for (const [event, label] of Object.entries(triggers)) {
    assert.ok(form.textContent.includes(label));
    assert.equal(context.pelicanReasonLabel([event]), label);
  }
  assert.equal(inputs[0].checked, false);
  assert.equal(node("notification-feishu").querySelector("input").checked, true);
  inputs[0].checked = true;
  inputs.find(input => input.value === "manual").checked = true;
  form.dispatchEvent(new Event("submit"));
  await settle();
  assert.deepEqual(saved, [{ channel: "browser", enabled: true, events: ["first", "manual"] }]);
});

test("分组缩略图仅加载可见作品，并为连续刷新保留连接", async () => {
  let intersect;
  class Observer {
    constructor(callback) { intersect = callback; }
    observe() {}
    unobserve() {}
  }
  const { context } = await generationPage([], [primary], undefined, undefined, new Map(), Observer);
  const frames = Array.from({ length: 4 }, () => new Element("iframe"));
  context.document.body.append(...frames);
  frames.forEach((frame, i) => context.setGroupPreview(frame, { id: i + 1 }));
  intersect(frames.map((target, i) => ({ target, isIntersecting: i !== 3 })));
  assert.deepEqual(frames.map(frame => frame.src), ["/api/runs/1/preview", "/api/runs/2/preview", undefined, undefined]);
  frames[0].dispatchEvent(new Event("load"));
  assert.equal(frames[2].src, "/api/runs/3/preview");
  context.setGroupPreview(frames[3], null);
  intersect([{ target: frames[3], isIntersecting: true }]);
  frames[1].dispatchEvent(new Event("load"));
  assert.equal(frames[3].src, undefined);
});

function savedFingerprint(id = 41) {
  return {
    id, work_id: 8, status: "success", model: primary.model, package_version: "fixture-" + id,
    source_route: { mode: "direct", node_name: "original" }, sampling_route: { mode: "proxy", name: "sample" },
    parameters: { protocol: "responses", reasoning_effort: "low", stream: true, store: false, max_output_tokens: 4096 },
    result: {
      calibration: "calibrated", candidate_count: 4, requested_match: "exact", requested_rank: 4,
      ranking: ["alpha", "beta", "gamma", primary.model].map((name, index) => ({
        id: name, rank: index + 1, score: [4.0000002, 4.0000001, 2, 1][index], probability: [0.4, 0.3, 0.2, 0.1][index],
      })),
      questions: [296, 310, 327].map((parsed, index) => ({
        sent: true, completed: true, status: "completed", parsed, minimum_count: [163, 172, 180][index],
        returned_model: index ? "other" : "", input_tokens: 100, output_tokens: 32, cached_tokens: 0, duration_ms: 500,
      })),
    },
  };
}

async function fingerprintPreview(history) {
  const page = await generationPage([run(8, primary), run(7, primary)]);
  const original = page.context.fetch;
  page.context.fetch = async (path, options) => path === "/api/model-fingerprint/runs?work_id=8"
    ? Response.json(history) : original(path, options);
  page.navigation("groups").click();
  await settle();
  page.openRow(primary);
  await settle();
  page.historyRow(primary).cards.get(8).preview.click();
  await settle();
  return page;
}

test("旁证新提交只预览当前入口路线，不复用历史路线", async () => {
  for (const history of [[], [savedFingerprint()]]) {
    const page = await fingerprintPreview(history);
    assert.equal(page.node("preview-fingerprint-route").textContent, "直连 · 节点 current");
    if (history.length) assert.match(page.node("preview-fingerprint-result").textContent, /本轮采样路线：代理 sample/);
    assert.equal(page.fingerprintSubmissions.length, 0);
  }
});

test("旁证旧排名按原请求模型精确回看，缺少依据不宣称未收录", async () => {
  const record = savedFingerprint();
  delete record.result.requested_match;
  delete record.result.requested_rank;
  const page = await fingerprintPreview([record]);
  assert.match(page.node("preview-fingerprint-result").textContent, /请求模型在本轮排名第 4 名.*gpt-5-nano/);
  record.result.ranking[3].id += "-alias";
  const unknown = await fingerprintPreview([record]);
  assert.match(unknown.node("preview-fingerprint-result").textContent, /请求模型.*未知/);
  assert.doesNotMatch(unknown.node("preview-fingerprint-result").textContent, /请求模型未收录|alias/);
});

test("旁证保留未舍入排名与前三外原名位置，明细只用全库校准概率", async () => {
  const record = savedFingerprint();
  const page = await fingerprintPreview([record]);
  const result = page.node("preview-fingerprint-result");
  assert.match(result.textContent, /分数不是百分比.*alpha.*4\.0000002.*beta.*4\.0000001.*gamma.*第 4 名.*gpt-5-nano/);
  assert.match(result.querySelector("details").textContent, /全库.*40\.00%.*10\.00%/);
  const uncalibrated = savedFingerprint();
  uncalibrated.result.calibration = "unavailable";
  uncalibrated.result.requested_match = "not_in_reference";
  uncalibrated.result.requested_rank = -1;
  uncalibrated.result.ranking[3].id += "-alias";
  uncalibrated.result.ranking.forEach(item => delete item.probability);
  const other = await fingerprintPreview([uncalibrated]);
  const text = other.node("preview-fingerprint-result").textContent;
  assert.match(text, /请求模型未收录.*无适用校准/);
  assert.doesNotMatch(text, /%|alias/);
});

test("旁证失败仍显示两次路线、请求设置、逐题事实及未知费用，不给部分排名", async () => {
  const record = savedFingerprint();
  record.status = "error";
  record.error = "有效数字不足。";
  record.result.questions.pop();
  record.result.questions[0].estimate_usd = "0.001";
  Object.assign(record.result.questions[1], { completed: false, status: "insufficient_numbers", parsed: 171, output_tokens: null });
  const page = await fingerprintPreview([record]);
  const text = page.node("preview-fingerprint-result").textContent;
  for (const label of ["有效数字不足", "请求 2 次", "成功 1 次", "估算费用合计：未知", "作品路线：直连", "采样路线：代理 sample", "store=false", "响应模型：未返回", "0.001 USD", "解析 171", "最低 172", "输出 未知", "不能据此判定换模"]) assert.ok(text.includes(label), label);
  assert.doesNotMatch(text, /alpha|%|第 1 名/);
});

test("旁证中断按结构化标记及两种旧描述显示未知发送与合计", async () => {
  for (const reason of ["受理实例已停止", "请求是否发出未知", "请求是否已发出未知"]) {
    const record = savedFingerprint();
    record.status = "error";
    record.error = reason;
    record.result.send_unknown = reason === "受理实例已停止";
    record.result.estimate_usd = "0.001";
    record.result.questions = [{ sent: true, completed: true, estimate_usd: "0.001" }, { sent: false, status: "send_unknown" }];
    const page = await fingerprintPreview([record]);
    const text = page.node("preview-fingerprint-result").textContent;
    assert.match(text, /请求次数未知.*估算费用合计：未知.*0.001 USD.*第 2 题 · 发送情况未知/);
    assert.doesNotMatch(text, /未发送/);
  }
});

test("旁证历史分别显示不同首位，回看旧包不替换最新运行操作", async () => {
  const first = savedFingerprint();
  const second = savedFingerprint(53);
  second.result.ranking[0].id = "delta";
  const history = [first, second, { id: 55, work_id: 8, status: "running" }];
  const page = await fingerprintPreview(history);
  const choices = page.node("preview-fingerprint-history");
  assert.match(choices.textContent, /第 1 次.*alpha.*第 2 次.*delta/);
  choices.children[0].click();
  assert.equal(page.node("preview-fingerprint-start").disabled, true);
  assert.equal(page.node("preview-fingerprint-cancel").hidden, false);
  history[2].status = "error";
  await page.refresh([run(8, primary), run(7, primary)]);
  assert.equal(page.node("preview-fingerprint-package").textContent, "fixture-41");
  assert.equal(page.node("preview-fingerprint-start").textContent, "再次发起旁证");
  assert.equal(page.fingerprintSubmissions.length, 0);
});

test("旁证迟到提交不覆盖另一作品或触发另一作品重读", async () => {
  const page = await fingerprintPreview([]);
  const original = page.context.fetch;
  const late = deferred();
  let reads = 0;
  page.context.fetch = (path, options) => {
    if (path === "/api/model-fingerprint/runs") return late.promise;
    if (path === "/api/model-fingerprint/runs?work_id=7") reads++;
    return original(path, options);
  };
  page.node("preview-fingerprint-start").click();
  page.node("preview-next").click();
  await settle();
  late.resolve(Response.json({ id: 77 }, { status: 202 }));
  await settle();
  assert.equal(reads, 1);
  assert.equal(page.node("preview-fingerprint-message").hidden, true);
  assert.equal(page.node("preview-fingerprint-details").open, false);
  assert.equal(page.node("single-preview").src, "/api/runs/7/preview");
});

test("作品预览旁证默认只读历史，明确点击后才提交", async () => {
  const current = run(8, primary);
  const page = await generationPage([current], [primary]);
  const originalFetch = page.context.fetch;
  const fingerprint = [];
  const submissions = [];
  page.context.fetch = async (path, options) => {
    if (path === "/api/model-fingerprint/runs?work_id=8") return Response.json(fingerprint);
    if (path === "/api/model-fingerprint/runs") {
      submissions.push(JSON.parse(options.body));
      fingerprint.push({ id: 11, work_id: 8, status: "queued", model: primary.model, created_at: new Date().toISOString() });
      return Response.json({ id: 11 }, { status: 202 });
    }
    return originalFetch(path, options);
  };
  page.navigation("groups").click();
  await settle();
  page.openRow(primary);
  await settle();
  page.historyRow(primary).cards.get(8).preview.click();
  await settle();
  assert.equal(submissions.length, 0);
  assert.match(page.node("preview-fingerprint-status").textContent, /未运行/);
  page.node("preview-fingerprint-start").click();
  await settle();
  assert.equal(submissions.length, 1);
  assert.equal(submissions[0].work_id, 8);
  assert.match(page.node("preview-fingerprint-status").textContent, /排队中/);
});

test("作品预览旁证显示运行中的当前题次和已记录事实", async () => {
  const current = run(8, primary);
  const page = await generationPage([current], [primary]);
  const originalFetch = page.context.fetch;
  page.context.fetch = async (path, options) => {
    if (path === "/api/model-fingerprint/runs?work_id=8") return Response.json([{
      id: 11, work_id: 8, status: "running", model: primary.model,
      package_version: "dubias-fixed-zh-en-zh-v1", sampling_route: { mode: "direct" },
      created_at: new Date(Date.now() - 2500).toISOString(), started_at: new Date(Date.now() - 2000).toISOString(),
      result: { candidate_count: 89, questions: [{ completed: true, parsed: 296, duration_ms: 700, returned_model: "gpt-5-nano" }] },
    }]);
    return originalFetch(path, options);
  };
  page.navigation("groups").click();
  await settle();
  page.openRow(primary);
  await settle();
  page.historyRow(primary).cards.get(8).preview.click();
  await settle();
  assert.match(page.node("preview-fingerprint-status").textContent, /采样中/);
  assert.match(page.node("preview-fingerprint-result").textContent, /正在采样第 2\/3 题/);
  assert.match(page.node("preview-fingerprint-result").textContent, /gpt-5-nano/);
});

test("作品预览旁证可以取消排队中的运行", async () => {
  const current = run(8, primary);
  const page = await generationPage([current], [primary]);
  const originalFetch = page.context.fetch;
  const writes = [];
  let active = { id: 11, work_id: 8, status: "queued", model: primary.model, created_at: new Date().toISOString() };
  page.context.fetch = async (path, options) => {
    if (path === "/api/model-fingerprint/runs?work_id=8") return Response.json(active ? [active] : []);
    if (path === "/api/model-fingerprint/runs") {
      active = { ...active, status: "queued" };
      return Response.json({ id: active.id }, { status: 202 });
    }
    const fingerprintCancel = /^\/api\/model-fingerprint\/runs\/(\d+)\/cancel$/.exec(path);
    if (fingerprintCancel) {
      writes.push({ id: Number(fingerprintCancel[1]), ...JSON.parse(options.body) });
      active = { ...active, status: "error", error: "模型指纹运行已取消。" };
      return Response.json({ id: Number(fingerprintCancel[1]) }, { status: 202 });
    }
    return originalFetch(path, options);
  };
  page.navigation("groups").click();
  await settle();
  page.openRow(primary);
  await settle();
  page.historyRow(primary).cards.get(8).preview.click();
  await settle();
  page.node("preview-fingerprint-start").click();
  await settle();
  assert.equal(page.node("preview-fingerprint-cancel").hidden, false);
  page.node("preview-fingerprint-cancel").click();
  await settle();
  assert.deepEqual(writes, [{ id: 11, work_id: 8 }]);
  assert.equal(page.node("preview-fingerprint-cancel").hidden, true);
});

test("分组只读取当前页，游标和跨页评审不依赖全量状态，空闲和重复展开复用结果", async () => {
  const history = Array.from({length: 13}, (_, i) => run(i + 1, primary));
  const groups = [primary, ...Array.from({length: 12}, (_, i) => ({...secondary, id: 100 + i}))];
  const page = await generationPage(history, groups);
  page.navigation("groups").click();
  await settle();
  const calls = name => page.requests.filter(path => path.startsWith(`/api/workbench/${name}`));
  assert.ok(!page.requests.includes("/api/state"));
  assert.equal(calls("history").length, 0);
  assert.equal(new URLSearchParams(calls("summary").at(-1).split("?")[1]).get("groups").split(",").length, 10);
  page.openRow(primary);
  await settle();
  const row = page.historyRow(primary);
  assert.equal(row.cards.size, 4);
  const toggle = row.node.parent.parent.querySelector(".history-toggle");
  toggle.click(); toggle.click();
  await settle();
  assert.equal(calls("history").length, 1);
  const count = page.requests.length;
  await page.poll(history, 30000);
  assert.deepEqual(page.requests.slice(count), ["/api/workbench/changes"]);
  row.cards.get(10).preview.click();
  await settle();
  page.node("preview-pass").click();
  await settle();
  assert.equal(page.node("single-preview").src, "/api/runs/9/preview");
  page.node("preview-dialog").close();
  row.more.click();
  await settle();
  assert.ok(calls("history").some(path => path.includes("&cursor=")));
  assert.equal(row.cards.size, 8);
  const before = calls("config").length;
  page.node("history-refresh").click();
  await settle();
  assert.equal(calls("config").length, before + 1);
  await page.context.focusGroupDetectionTarget({...history[0], run_id: 1});
  assert.ok(calls("history").some(path => path.includes("&anchor=1")));
  assert.ok(row.cards.has(1));
  page.hide();
});

test("隐藏中止在途历史，恢复后补读；游标过期不拼接旧页", async () => {
  const history = Array.from({ length: 9 }, (_, i) => run(i + 1, primary));
  const page = await generationPage(history, [primary]);
  page.navigation("groups").click();
  await settle();
  const original = page.context.fetch;
  const held = deferred();
  const reads = [];
  page.context.fetch = (path, options) => {
    if (path.startsWith("/api/workbench/history?")) {
      reads.push(options.signal);
      if (reads.length === 1) return held.promise;
      if (reads.length === 3) return Response.json({ error: "历史已变化" }, { status: 409 });
    }
    return original(path, options);
  };
  page.openRow(primary);
  const row = page.historyRow(primary);
  page.hide();
  assert.equal(reads[0].aborted, true);
  await page.refresh(history);
  held.resolve(Response.json({runs: []}));
  await settle();
  assert.equal(row.cards.size, 4);
  row.more.click();
  await settle();
  assert.equal(reads.length, 4);
  assert.equal(row.cards.size, 4);
  row.more.click();
  await settle();
  assert.equal(row.cards.size, 8);
});

test("收起分组取消历史，关闭评审中止导航和旁证读取", async () => {
  const page = await generationPage([run(1, primary)], [primary]);
  page.navigation("groups").click();
  await settle();
  const original = page.context.fetch;
  const held = deferred();
  const signals = [];
  page.context.fetch = (path, options) => {
    if ((path.includes("/history?") && !signals.length) || path.includes("/review?") || path.includes("/model-fingerprint/")) {
      signals.push(options.signal);
      return held.promise;
    }
    return original(path, options);
  };
  page.openRow(primary);
  const row = page.historyRow(primary);
  const toggle = row.node.parent.parent.querySelector(".history-toggle");
  toggle.click();
  assert.equal(signals[0].aborted, true);
  toggle.click();
  await settle();
  row.cards.get(1).preview.click();
  page.node("preview-dialog").close();
  assert.equal(signals.length, 4);
  assert.ok(signals.every(signal => signal.aborted));
  held.resolve(Response.json({runs: []}));
  await settle();
});

test("异常通知可定位被筛掉的旧作，重试沿用原模型，返回最近作品恢复四条", async () => {
  const timeout = run(1, { ...primary, model: secondary.model }, "timeout");
  const history = [timeout, ...Array.from({ length: 8 }, (_, i) => run(i + 2, primary))];
  history.at(-1).judgment = "fail";
  const page = await generationPage(history, [primary, secondary]);
  page.navigation("groups").click();
  const hide = page.node("history-passed-only");
  hide.checked = true;
  hide.dispatchEvent(new Event("change"));
  await settle();
  assert.equal(page.node("history-count").textContent, "1");
  const original = page.context.fetch;
  page.context.fetch = (path, options) => {
    if (path === "/api/notifications/summary") return Response.json({ latest_id: 1, unread: 0 });
    if (path.startsWith("/api/notifications?")) return Response.json({ items: [
      { id: 1, event: "manual_failed", run: timeout, result: "timeout", read: true, created_ms: Date.now() },
    ] });
    return original(path, options);
  };
  page.node("notification-panel").hidden = true;
  vm.runInContext(readFileSync(join(__dirname, "notifications.js"), "utf8"), page.context);
  page.node("notification-bell").click();
  await settle();
  page.node("notification-list").children[0].click();
  await settle();
  const row = page.historyRow(primary);
  assert.equal(hide.checked, false);
  assert.equal(page.node("history-count").textContent, "2");
  assert.ok(row.cards.has(1));
  assert.equal(row.collapse.textContent, "返回最近作品");
  row.cards.get(1).retry.click();
  assert.equal(page.submissions[0].body.model, timeout.model);
  page.submissions[0].resolve(Response.json({ error: "合成拒绝" }, { status: 400 }));
  await settle();
  row.collapse.click();
  await settle();
  assert.deepEqual([...row.cards.keys()], [9, 8, 7, 6]);
});

function rankedPage(groups, page = 1, total = groups.length) {
  return Response.json({
    groups: groups.map(group => ({ station_id: station.id, station_name: station.name,
      group_id: group.id, group_name: group.name, total: 0, directory_only: true, source: "unknown" })),
    page, page_size: 10, total, snapshot: "fixed", models: [primary.model, secondary.model],
  });
}

async function openRankedGroups(runs, groups, rankings, excludeFailed = false) {
  const page = await generationPage(runs, groups, rankings, undefined, undefined, undefined, true);
  page.node("history-passed-only").checked = excludeFailed;
  page.navigation("groups").click();
  await settle();
  return page;
}

const summaryReads = page => page.requests.filter(path => path.startsWith("/api/workbench/summary?"));

test("服务端分页期间不从本地目录预取摘要，筛选后严格按返回顺序和范围加载", async () => {
  const filtered = deferred();
  const page = await openRankedGroups([run(1, primary), run(2, secondary)], [primary, secondary],
    q => q.has("model") ? filtered.promise : rankedPage([secondary, primary]));
  assert.deepEqual(summaryReads(page), ["/api/workbench/summary?groups=10,9"]);
  assert.equal(page.node("history").querySelector(".history-ranking").hidden, true);
  const model = page.node("history-ranking-model");
  model.value = secondary.model;
  model.dispatchEvent(new Event("change"));
  await settle();
  assert.equal(summaryReads(page).length, 1);
  assert.equal(page.node("history").hidden, true);
  assert.equal(page.node("history-pagination").hidden, true);
  filtered.resolve(rankedPage([secondary]));
  await settle();
  assert.deepEqual(summaryReads(page).slice(1), ["/api/workbench/summary?groups=10&model=gpt-5-mini"]);
  assert.equal(page.node("history-count").textContent, "1");
  assert.ok(!page.node("history").textContent.includes(primary.name));
});

test("异常通知解除不过关筛选时一次定位服务端目标页，只请求命中页的摘要和锚点", async () => {
  const failed = { ...run(1, primary), judgment: "fail" };
  const timeout = run(2, primary, "timeout");
  const first = Array.from({ length: 10 }, (_, i) => ({ ...secondary, id: 100 + i }));
  const page = await openRankedGroups([failed, timeout], [...first, primary], q => {
    if (q.has("exclude_failed")) return rankedPage(first);
    if (q.get("locate_group") === "9") return rankedPage([primary], 2, 11);
    return rankedPage(first, 1, 11);
  }, true);
  const start = page.requests.length;
  const focused = await page.context.focusGroupDetectionTarget({ ...timeout, run_id: 2 });
  assert.equal(focused, true);
  assert.equal(page.node("history-pagination-page").textContent, "第 2 / 2 页");
  assert.deepEqual(page.requests.slice(start), [
    "/api/group-rankings?period=7d&page=1&page_size=10&locate_group=9",
    "/api/workbench/summary?groups=9", "/api/workbench/history?group_id=9&anchor=2",
  ]);
  assert.equal(page.document.activeElement.textContent, "重试");
});

test("刷新分组保持服务端页码，绕过旧缓存，不读取旧页或本地目录的作品", async () => {
  const first = Array.from({ length: 10 }, (_, i) => ({ ...secondary, id: 100 + i }));
  const next = deferred();
  let refreshing = false;
  const page = await openRankedGroups([run(1, primary)], [...first, primary, secondary], q => {
    if (refreshing) return next.promise;
    return q.get("page") === "2" ? rankedPage([primary], 2, 11) : rankedPage(first, 1, 11);
  });
  page.node("history-page-next").click();
  await settle();
  page.openRow(primary);
  await settle();
  const reads = [];
  const original = page.context.fetch;
  page.context.fetch = (path, options) => {
    reads.push({path, cache: options.headers?.["Cache-Control"]});
    return original(path, options);
  };
  refreshing = true;
  page.node("history-refresh").click();
  await settle();
  assert.deepEqual(reads.filter(r => r.path.startsWith("/api/group-rankings?")), [
    {path: "/api/group-rankings?period=7d&page=2&page_size=10", cache: "no-cache"},
  ]);
  assert.ok(!reads.some(r => /summary|history/.test(r.path)));
  next.resolve(rankedPage([secondary], 2, 11));
  await settle();
  assert.equal(page.node("history-pagination-page").textContent, "第 2 / 2 页");
  assert.deepEqual(reads.filter(r => /summary|history/.test(r.path)).map(r => r.path), ["/api/workbench/summary?groups=10"]);
  assert.ok(reads.every(r => r.cache === "no-cache"));
});

test("翻页立即中止旧摘要和展开历史，迟到响应及轮询不重启旧页读取", async () => {
  const next = deferred();
  const page = await openRankedGroups([], [primary, secondary], q => q.get("page") === "2" ? next.promise : rankedPage([primary], 1, 11));
  const held = deferred();
  const original = page.context.fetch;
  const signals = [];
  page.context.fetch = (path, options) => {
    if (/workbench\/(summary\?groups|history\?group_id)=9/.test(path)) {
      signals.push(options.signal);
      return held.promise;
    }
    return original(path, options);
  };
  await page.poll([run(1, primary)]);
  page.openRow(primary);
  assert.equal(signals.length, 2);
  page.node("history-page-next").click();
  assert.ok(signals.every(signal => signal.aborted));
  await page.poll([run(2, primary)]);
  assert.equal(signals.length, 2);
  next.resolve(rankedPage([secondary], 2, 11));
  await settle();
  held.resolve(Response.json({runs: [run(1, primary)]}));
  await settle();
  assert.equal(page.node("history").children.length, 1);
  assert.equal(page.node("history").querySelector(".history-group-name").textContent, secondary.name);
  assert.equal(summaryReads(page).at(-1), "/api/workbench/summary?groups=10");
});

test("重新进入分组等待本轮版本，排名先返回也不按上一轮版本读取新页摘要", async () => {
  let group = primary;
  const page = await openRankedGroups([run(1, primary)], [primary, secondary], () => rankedPage([group]));
  page.navigation("overview").click();
  await settle();
  const resume = page.delayState();
  group = secondary;
  page.navigation("groups").click();
  await settle();
  assert.equal(summaryReads(page).length, 1);
  resume([run(2, secondary)]);
  await settle();
  assert.deepEqual(summaryReads(page).slice(1), ["/api/workbench/summary?groups=10"]);
  assert.equal(page.requests.filter(path => path.startsWith("/api/group-rankings?")).length, 2);
});

test("首页通知可预选尚未挂载的模型，返回时不发起隐藏的排名或作品定位", async () => {
  const held = deferred();
  const timeout = run(1, primary, "timeout");
  const page = await generationPage([timeout], [primary], () => held.promise, undefined, undefined, undefined, true);
  const select = page.node("history-ranking-model");
  let value = "";
  Object.defineProperty(select, "value", {
    get: () => value,
    set: model => { value = select.children.some(option => option.value === model) ? model : ""; },
  });
  const original = page.context.fetch;
  page.context.fetch = (path, options) => {
    if (path === "/api/notifications/summary") return Response.json({ latest_id: 1, unread: 0 });
    if (path.startsWith("/api/notifications?")) return Response.json({ items: [
      { id: 1, event: "manual_failed", run: timeout, result: "timeout", read: true, created_ms: Date.now() },
    ] });
    return original(path, options);
  };
  page.node("notification-panel").hidden = true;
  vm.runInContext(readFileSync(join(__dirname, "notifications.js"), "utf8"), page.context);
  page.node("notification-bell").click();
  await settle();
  page.node("notification-list").children[0].click();
  await settle();
  const rankings = () => page.requests.filter(path => path.startsWith("/api/group-rankings?"));
  assert.deepEqual(rankings(), ["/api/group-rankings?period=7d&model=gpt-5-nano&group_ids=9&page=1&page_size=10"]);
  page.node("detection-back").click();
  held.resolve(rankedPage([primary]));
  await settle();
  assert.equal(rankings().length, 1);
  assert.equal(select.value, "");
  assert.equal(page.node("page-groups").hidden, true);
  assert.ok(!page.requests.some(path => path.startsWith("/api/workbench/history?")));
});

test("服务端页大小请求失败时保留原页，回滚选择且不覆盖偏好", async () => {
  const held = deferred();
  const page = await openRankedGroups([], [primary], q => q.get("page_size") === "50" ? held.promise : rankedPage([primary]));
  const size = page.node("history-page-size");
  size.value = "50";
  size.dispatchEvent(new Event("change"));
  assert.equal(page.pageStorage.has("relay-page-size:rankings"), false);
  held.resolve(Response.json({ error: "暂不可用" }, { status: 503 }));
  await settle();
  assert.equal(size.value, "10");
  assert.equal(page.pageStorage.has("relay-page-size:rankings"), false);
  assert.equal(page.node("history").children.length, 1);
  assert.equal(summaryReads(page).length, 1);
});

test("同轮分组排名合并并发与已完成的读取，手动刷新和下一轮不复用旧结果", async () => {
  let calls = 0;
  const page = await openRankedGroups([], [primary], () => { calls++; return rankedPage([primary]); });
  await settle();
  const read = page.context.loadGroupRankings;
  await Promise.all([read(), read()]);
  await read();
  assert.equal(calls, 2);
  page.node("history-ranking-retry").click();
  await read();
  assert.equal(calls, 3);
  await settle();
  await read();
  assert.equal(calls, 4);
  assert.equal(summaryReads(page).length, 1);
});

test("重进分组版本先更新时也只为新排名读取作品，不恢复旧页展开请求", async () => {
  const held = deferred();
  let returning = false;
  const page = await openRankedGroups([run(1, primary)], [primary, secondary], () => returning ? held.promise : rankedPage([primary]));
  page.openRow(primary);
  await settle();
  page.navigation("overview").click();
  await settle();
  page.updateState([run(2, secondary)]);
  const start = page.requests.length;
  returning = true;
  page.navigation("groups").click();
  await settle();
  const works = () => page.requests.slice(start).filter(path => /workbench\/(summary|history)/.test(path));
  assert.deepEqual(works(), []);
  held.resolve(rankedPage([secondary]));
  await settle();
  assert.deepEqual(works(), ["/api/workbench/summary?groups=10"]);
});

test("首次服务端排名失败不把配置目录当作第一页，重试成功才读取摘要", async () => {
  let retry = false;
  const page = await openRankedGroups([], [primary, secondary], () => retry ? rankedPage([secondary]) :
    Response.json({ error: "暂不可用" }, { status: 503 }));
  assert.deepEqual(summaryReads(page), []);
  assert.equal(page.node("history").hidden, true);
  assert.equal(page.node("history-ranking-retry").hidden, false);
  retry = true;
  page.node("history-ranking-retry").click();
  await settle();
  assert.deepEqual(summaryReads(page), ["/api/workbench/summary?groups=10"]);
});
