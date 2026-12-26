const assert = require("node:assert/strict");
const { readFileSync } = require("node:fs");
const { join } = require("node:path");
const { test } = require("node:test");
const vm = require("node:vm");

const appSource = readFileSync(join(__dirname, "app.js"), "utf8");
const overviewSource = readFileSync(join(__dirname, "relay-overview.js"), "utf8");
const detectionSource = readFileSync(join(__dirname, "detection.js"), "utf8");
const workspaceSource = readFileSync(join(__dirname, "workspace-settings.js"), "utf8");
const primaryModel = "gpt-5";
const secondaryModel = "gpt-5-mini";
const unreviewedModel = "gpt-5.4";
const primaryGroup = { id: 10, name: "主分组", models: [primaryModel], codex_routable: true };
const secondaryGroup = { id: 20, name: "备用分组", models: [primaryModel, secondaryModel], codex_routable: true };
const unreviewedGroup = { id: 21, name: "待评审分组", models: [primaryModel, unreviewedModel], codex_routable: true };
const alternateUnreviewedGroup = { id: 22, name: "待检测备用组", models: [primaryModel, unreviewedModel], codex_routable: true };
const sidebarPreference = "relaygauge.workspace.sidebar-collapsed";
const settle = () => new Promise(setImmediate);

class Element extends EventTarget {
  children = [];
  dataset = {};
  value = "";
  open = false;
  classList = { toggle() {} };
  hidden = false;
  disabled = false;
  type = "";
  checked = false;

  constructor(tagName) {
    super();
    this.tagName = tagName;
  }

  get options() { return this.children; }
  get textContent() { return (this.text ?? "") + this.children.map(child => child?.textContent ?? "").join(""); }
  set textContent(text) { this.text = String(text ?? ""); this.replaceChildren(); }
  get firstElementChild() { return this.children[0] ?? null; }
  get nextElementSibling() {
    const siblings = this.parent?.children;
    return siblings?.[siblings.indexOf(this) + 1] ?? null;
  }

  replaceChildren(...children) {
    for (const child of [...this.children]) child?.remove();
    this.append(...children);
  }

  insertBefore(child, reference) {
    child?.remove();
    const index = reference === null ? this.children.length : this.children.indexOf(reference);
    assert.notEqual(index, -1);
    this.children.splice(index, 0, child);
    if (child) {
      child.parent = this;
      const assignDocument = node => {
        node.ownerDocument = this.ownerDocument ?? this.parent?.ownerDocument ?? node.ownerDocument;
        for (const descendant of node.children) assignDocument(descendant);
      };
      assignDocument(child);
    }
  }

  append(...children) {
    for (const child of children) this.insertBefore(child, null);
  }

  remove() {
    if (!this.parent) return;
    this.parent.children.splice(this.parent.children.indexOf(this), 1);
    this.parent = null;
  }

  get isConnected() { return Boolean(this.parent); }
  closest(selector) { return selector === "[hidden]" && this.hidden ? this : this.parent?.closest(selector) ?? null; }
  getBoundingClientRect() { return { top: 0 }; }

  contains(node) { return node === this || this.children.some(child => child?.contains(node)); }
  setAttribute(name, value) { this[name] = value; }
  getAttribute(name) { return this[name] ?? null; }
  removeAttribute(name) { delete this[name]; }
  showModal() { this.open = true; }
  close() {
    this.open = false;
    this.dispatchEvent(new Event("close"));
  }

  focus() {
    const document = this.ownerDocument ?? this.parent?.ownerDocument;
    if (document) document.activeElement = this;
  }
  scrollIntoView(options) { this.lastScrollIntoView = options; }
  querySelector(selector) { return this.querySelectorAll(selector)[0] ?? null; }
  querySelectorAll(selector) {
    const result = [];
    const matches = (node) => {
      if (!(node instanceof Element)) return false;
      if (selector.startsWith(".")) return node.className?.split(/\s+/).includes(selector.slice(1)) ?? false;
      const [tagName, attribute] = selector.split("[");
      if (node.tagName !== tagName.toLowerCase()) return false;
      if (!attribute) return true;
      const match = /^([^=\]]+)=['"]?([^'"\]]+)['"]?\]$/.exec(attribute);
      return Boolean(match && String(node[match[1]]) === match[2]);
    };
    const visit = (node) => {
      for (const child of node.children || []) {
        if (matches(child)) result.push(child);
        visit(child);
      }
    };
    visit(this);
    return result;
  }

  click() {
    if (!this.disabled && !this.hidden) this.dispatchEvent(new Event("click"));
  }
}

class Option extends Element {
  constructor(textContent, value) {
    super("option");
    this.textContent = textContent;
    this.value = value;
  }
}

async function routePage({
  initialRoutes = {}, initialKeyID = "key-id", failRead = false, rankingOverrides = {},
  quality, recovery,
  sidebarStorage = new Map(), sidebarMobile = false,
} = {}) {
  const document = new Element("document");
  const nodes = new Map();
  const byId = document.getElementById = id => {
    if (!nodes.has(id)) nodes.set(id, Object.assign(new Element(), { id, ownerDocument: document }));
    return nodes.get(id);
  };
  document.createElement = tag => new Element(tag);
  document.body = new Element("body");
  document.activeElement = document.body;
  const window = new EventTarget();
  const mobileLayout = Object.assign(new EventTarget(), { matches: sidebarMobile });
  window.matchMedia = () => mobileLayout;
  Object.defineProperty(window, "localStorage", {
    get() {
      if (!sidebarStorage) throw new Error("Storage unavailable");
      return {
        getItem: key => sidebarStorage.get(key),
        setItem: (key, value) => sidebarStorage.set(key, value),
      };
    },
  });
  const nav = ["overview", "groups", "models", "stations", "requests"].map(page => {
    const link = new Element("button");
    link.dataset = { page };
    link.textContent = page;
    return link;
  });
  byId("workspace-nav").append(...nav);
  byId("workspace-sidebar").append(byId("sidebar-toggle"), byId("sidebar-close"), byId("workspace-nav"), byId("sidebar-profile"));
  byId("sidebar-profile").append(byId("sidebar-admin-toggle"), byId("workspace-password-open"), byId("logout"));
  for (const { dataset: { page } } of nav) byId(`page-${page}`).append(new Element("h1"));
  const groupsPage = byId("page-groups");
  groupsPage.hidden = true;
  groupsPage.append(
    byId("detection-title"), byId("detection-back"), byId("default-model-open"), byId("detection-prompt"),
    byId("detection-form"), byId("detection-target-note"), byId("detection-message"), byId("detection-attempt"),
    byId("detection-jobs"), byId("detection-empty"), byId("detection-works"), byId("detection-work-actions"),
    byId("detection-groups"),
  );
  byId("detection-groups").append(
    byId("history-title"), byId("history-count"), byId("history-ranking-period"), byId("history-ranking-model"),
    byId("history-passed-only"), byId("history-ranking-status"), byId("history-ranking-retry"),
    byId("history-progress"), byId("history-placeholder"), byId("history"),
  );
  byId("route-model-step").append(new Element("label"));
  delete byId("codex-config-example").value;
  document.querySelectorAll = selector => selector === "nav [data-page]" ? nav : Element.prototype.querySelectorAll.call(document, selector);
  document.querySelector = selector => document.querySelectorAll(selector)[0] ?? null;
  window.location = { origin: "https://fixture.example" };
  window.scrollTo = () => {};
  window.clearTimeout = () => {};
  window.setInterval = () => 1;
  window.setTimeout = () => {};
  window.scrollX = 0;
  window.scrollY = 0;
  const confirmations = [];
  window.confirm = () => {
    assert.ok(confirmations.length, "unexpected confirmation");
    return confirmations.shift();
  };
  const routes = new Map(Object.entries(initialRoutes));
  const overviewCalls = [];
  const mutations = [];
  const requests = [];
  let keyID = initialKeyID;
  let issuedKeyCount = 0;
  const copiedKeys = [];
  let state = {
    runs: [],
    detection_conclusions: [
      { station_id: 1, group_id: primaryGroup.id, model: primaryModel, judgment: "pass" },
      { station_id: 2, group_id: secondaryGroup.id, model: primaryModel, judgment: "pass" },
      { station_id: 2, group_id: secondaryGroup.id, model: secondaryModel, judgment: "pass" },
    ],
    stations: [
      { id: 1, name: "主站", imported: true, groups: [
        primaryGroup,
        { id: 11, name: "手动组", models: [primaryModel], codex_routable: false },
      ] },
      { id: 2, name: "备用站", imported: true, groups: [secondaryGroup, unreviewedGroup, alternateUnreviewedGroup] },
      { id: 3, name: "已下架站", imported: true, groups: [
        { id: 30, name: "已下架组", models: [primaryModel, "gpt-5.3", unreviewedModel], relay_unavailable: true, codex_routable: false },
      ] },
    ],
  };
  const rankingMetrics = new Map([
    [primaryGroup.id, { actual_multiplier: 0.1, estimated_count: 4, declared_multiplier: 1.1, avg_first_byte_ms: 1230, output_tps: 32, multiplier: 0.8, total: 10, matched: 3, comparable: 2 }],
    [secondaryGroup.id, { actual_multiplier: null, declared_multiplier: 0.9, avg_first_byte_ms: null, output_tps: 0, multiplier: null, total: 2, matched: 1, comparable: 0 }],
    [unreviewedGroup.id, { actual_multiplier: null, declared_multiplier: null, avg_first_byte_ms: null, output_tps: null, multiplier: null }],
    [alternateUnreviewedGroup.id, { actual_multiplier: null, declared_multiplier: null, avg_first_byte_ms: null, output_tps: null, multiplier: null }],
  ]);
  let saveError, outletMode = "direct";
  const context = vm.createContext({
    document, window, Option, AbortController, URLSearchParams,
    requestAnimationFrame(callback) { callback(); },
    createOfficialPrices: () => ({ open() {}, leave() {} }),
    createRelayOverview: () => ({
      renderSettings() {}, showPage() {},
      refreshRequests() { overviewCalls.push("requests"); },
      pageVisibilityChanged(visible) { overviewCalls.push(visible); },
    }),
    navigator: { clipboard: { async writeText(value) { copiedKeys.push(value); } } },
    async fetch(path, options) {
      requests.push(path);
      const url = new URL(path, window.location.origin);
      switch (url.pathname) {
        case "/api/site-egress": {
          if (options.body) {
            const input = JSON.parse(options.body);
            mutations.push(input);
            outletMode = input.mode === "stop" ? "direct" : input.mode;
          }
          return Response.json({node:"fixture", nodes:[], sites:state.stations.map(s => ({station_id:s.id,
            station_name:s.name, mode:s.id === 2 ? outletMode : "direct", current:"direct",config_version:0,routes:{}}))});
        }
        case "/api/workbench/config": return Response.json({stations: state.stations, config: JSON.stringify(state.stations)});
        case "/api/workbench/changes": return Response.json({config: JSON.stringify(state.stations), reviews: JSON.stringify(state.detection_conclusions), works: 0, runs: []});
        case "/api/workbench/filter": return Response.json({failed: []});
        case "/api/workbench/summary": return Response.json({runs: [], detection_conclusions: state.detection_conclusions});
        case "/api/workbench/history": return Response.json({runs: [], cursor: ""});
        case "/api/relay/sync/status": return Response.json({ status: "idle" });
        case "/api/codex/relay-settings": {
          if (failRead && !byId("page-models").hidden) {
            failRead = false;
            return Response.json({ error: "暂不可用" }, { status: 503 });
          }
          const groups = state.stations.flatMap(station => station.groups.filter(group => group.codex_routable)
            .map(group => ({ id: group.id, station_id: station.id, station: station.name,
              name: group.name, models: group.models })));
          const route_channels = Object.fromEntries([...routes].map(([model, id]) => [model, [id]]));
          return Response.json({ key_id: keyID, key_viewable: Boolean(keyID && issuedKeyCount), routes: Object.fromEntries(routes), groups, route_channels });
        }
        case "/api/group-rankings": {
          const model = url.searchParams.get("model");
          if (url.searchParams.has("group_ids")) {
            const ids = url.searchParams.get("group_ids").split(",").map(Number);
            const groups = state.stations.flatMap(station => station.groups.filter(group => ids.includes(group.id))
              .map(group => ({ station_id: station.id, station_name: station.name, group_id: group.id,
                group_name: group.name, ...rankingMetrics.get(group.id) })));
            return Response.json({ groups, page: 1, total: groups.length, snapshot: "selected" });
          }
          const groups = state.stations.flatMap(station => station.groups
            .filter(group => group.models.includes(model) && group.codex_routable && state.detection_conclusions.some(review =>
              review.station_id === station.id && review.group_id === group.id && review.model === model && review.judgment === "pass"))
            .map(group => ({ station_id: station.id, station_name: station.name, group_id: group.id,
              group_name: group.name, ...rankingMetrics.get(group.id), ...rankingOverrides[group.id] })));
          return Response.json({ groups });
        }
        case "/api/codex/key/issue": {
          assert.equal(options.method, "POST");
          assert.deepEqual(JSON.parse(options.body), {});
          issuedKeyCount += 1;
          keyID = `fixture-key-id-${issuedKeyCount}`;
          return Response.json({ key_id: keyID, client_key: `fixture-client-key-${issuedKeyCount}` });
        }
        case "/api/codex/key/reveal": {
          assert.equal(options.method, "POST");
          assert.deepEqual(JSON.parse(options.body), {});
          assert.ok(keyID && issuedKeyCount);
          return Response.json({ key_id: keyID, client_key: `fixture-client-key-${issuedKeyCount}` });
        }
        case "/api/codex/key/revoke": {
          assert.equal(options.method, "POST");
          assert.deepEqual(JSON.parse(options.body), {});
          keyID = "";
          return Response.json({ ok: true });
        }
        case "/api/codex/quality/recovery/restart": {
          assert.equal(options.method, "POST");
          mutations.push(JSON.parse(options.body));
          recovery = { state: "waiting", remaining: 3, due_ms: 1798191000000 };
          return Response.json({ ok: true });
        }
        case "/api/codex/quality": {
          assert.equal(options.method, "POST");
          quality = { ...JSON.parse(options.body), needs_confirmation: false };
          return Response.json(quality);
        }
        case "/api/codex/routes": {
          if (quality && !options.method) {
            return Response.json({ quality, routes: [{ model: primaryModel, group_id: primaryGroup.id,
              quality_status: quality.policy === "strict" ? "paused" : "fail", strict_paused: true,
              channels: [{ station_id: 1, station_name: "主站", group_id: primaryGroup.id, group_name: primaryGroup.name,
                judgment: "fail", status: "available", recovery }] }] });
          }
          if (!options.method) {
            const items = [...routes].map(([model, group_id]) => ({model, group_id,
              quality_status: state.detection_conclusions.find(c => c.group_id === group_id && c.model === model)?.judgment || "pending"}));
            return Response.json({quality: {policy: "notify_only"}, routes: items});
          }
          assert.ok(["POST", "DELETE"].includes(options.method));
          const data = JSON.parse(options.body);
          mutations.push({ method: options.method, ...data });
          if (saveError) return Response.json({ error: saveError }, { status: 400 });
          if (options.method === "DELETE") routes.delete(data.model);
          else routes.set(data.model, data.group_id);
          return Response.json({ ok: true });
        }
        default: throw new Error(`Unexpected request ${path}`);
      }
    },
  });
  const overviewStub = context.createRelayOverview;
  vm.runInContext(overviewSource, context);
  context.createRelayOverview = overviewStub;
  vm.runInContext(appSource, context);
  vm.runInContext(detectionSource, context);
  vm.runInContext(workspaceSource, context);
  await settle();
  const tableBody = byId("codex-relay-models");
  const modelsPage = byId("page-models");
  const modelSearch = byId("route-model");
  const candidateSearch = byId("route-search");
  const modelResults = byId("route-model-results");
  const candidates = byId("route-candidates");
  const setSearch = (input, value) => {
    input.value = value;
    input.dispatchEvent(new Event("input"));
  };
  const visibleCandidates = () => candidates.children.filter(row => row.tagName === "label" && !row.hidden);
  const updateState = async (changes) => {
    state = { ...state, ...changes };
    document.visibilityState = "visible";
    document.dispatchEvent(new Event("visibilitychange"));
    await vm.runInContext("loadState()", context);
    await settle();
  };
  return {
    overviewCalls,
    mutations,
    requests,
    node: byId,
    document,
    nav,
    mobileLayout,
    copiedKeys,
    message: byId("codex-relay-message"),
    retryButton: byId("codex-relay-retry"),
    keyState: byId("codex-key-state"),
    keyPanel: byId("codex-new-key"),
    keyValue: byId("codex-key-value"),
    issueButton: byId("codex-key-issue"),
    revokeButton: byId("codex-key-revoke"),
    copyButton: byId("codex-key-copy"),
    leaveModels: () => nav[0].click(),
    config: byId("codex-config-example"),
    configModel: byId("codex-config-model"),
    baseURL: byId("codex-base-url"),
    access: byId("route-access"),
    dialog: byId("route-dialog"),
    feedback: byId("route-feedback"),
    saveButton: byId("route-save"),
    cancelButton: byId("route-cancel"),
    confirmButton: byId("route-confirm"),
    detectButton: byId("route-detect"),
    answerConfirmation(confirmed) { confirmations.push(confirmed); },
    visibleModels() { return tableBody.children.filter(row => !row.hidden).map(row => row.children[0].textContent); },
    models() { return modelResults.children.filter(button => !button.hidden).map(button => button.textContent); },
    searchModels(query) { setSearch(modelSearch, query); },
    searchCandidates(query) { setSearch(candidateSearch, query); },
    rankingQueries() {
      return requests.filter(path => path.startsWith("/api/group-rankings?"))
        .map(path => Object.fromEntries(new URL(path, window.location.origin).searchParams));
    },
    candidates(caption) {
      return visibleCandidates().map(row => {
        const [radio, name, ...metrics] = row.children;
        const values = metrics.filter(metric => !caption || metric.dataset.caption === caption)
          .map(metric => metric.textContent);
        return { id: Number(radio.value), name: name.textContent, metrics: values };
      });
    },
    historyGroup(groupID) {
      const group = byId("history").children.find(entry =>
        entry.querySelector(".history-group-name")?.textContent ===
          state.stations.flatMap(station => station.groups).find(candidate => candidate.id === groupID)?.name);
      assert.ok(group, `history group ${groupID}`);
      return group;
    },
    visibleHistoryGroups() {
      return byId("history").children.filter(group => !group.hidden)
        .map(group => group.querySelector(".history-group-name")?.textContent);
    },
    async setRankingModel(model) {
      const select = byId("history-ranking-model");
      select.value = model;
      select.dispatchEvent(new Event("change"));
      await settle();
    },
    async chooseModel(model) {
      const choice = modelResults.children.find(button => button.textContent === model && !button.hidden);
      assert.ok(choice, `choice for ${model}`);
      choice.click();
      await settle();
    },
    chooseGroup(id) {
      const radio = visibleCandidates().map(row => row.children[0]).find(input => Number(input.value) === id);
      assert.ok(radio, `candidate group ${id}`);
      assert.equal(radio.disabled, false);
      for (const row of candidates.children) if (row.children[0]?.type === "radio") row.children[0].checked = false;
      radio.checked = true;
      radio.dispatchEvent(new Event("change"));
      return radio;
    },
    async save() {
      byId("route-save").click();
      await settle();
    },
    row(model) {
      const row = tableBody.children.find(row => row.children[0].textContent === model);
      assert.ok(row, `row for ${model}`);
      assert.deepEqual(row.children.map(cell => cell["data-label"]), ["模型", "中转站", "分组", "状态", "站点出口", "操作"]);
      const [, station, group, status, outlet, actions] = row.children;
      const buttons = actions.children[0].children;
      const editButton = buttons.find(button => button.textContent === "修改");
      const retestButton = buttons.find(button => button.textContent === "复测");
      const removeButton = buttons.find(button => button.textContent === "删除");
      return { station, group, status, outlet, editButton, retestButton, removeButton };
    },
    async open() {
      nav.find((link) => link.dataset.page === "models").click();
      assert.equal(modelsPage.hidden, false);
      await settle();
    },
    async retry() {
      byId("codex-relay-retry").click();
      await settle();
    },
    updateStations(stations) { return updateState({ stations }); },
    review(stationID, groupID, model, judgment) {
      const conclusions = state.detection_conclusions.filter(review =>
        review.station_id !== stationID || review.group_id !== groupID || review.model !== model);
      if (judgment) conclusions.push({ station_id: stationID, group_id: groupID, model, judgment });
      return updateState({ detection_conclusions: conclusions });
    },
    rejectSave(reason) { saveError = reason; },
  };
}

test("the desktop sidebar keeps its expanded preference while navigating and after reload", async () => {
  const storage = new Map();
  const page = await routePage({ sidebarStorage: storage });
  const shell = page.node("workspace-shell");
  const toggle = page.node("sidebar-toggle");
  assert.equal(shell.dataset.sidebarCollapsed, "false");
  assert.equal(toggle["aria-expanded"], "true");
  toggle.click();
  assert.equal(shell.dataset.sidebarCollapsed, "true");
  assert.equal(toggle["aria-expanded"], "false");
  assert.equal(toggle["aria-label"], "展开侧栏");
  assert.equal(storage.get(sidebarPreference), "true");
  const stations = page.nav.find(link => link.dataset.page === "stations");
  stations.click();
  assert.equal(shell.dataset.sidebarCollapsed, "true");
  assert.equal(stations["aria-current"], "page");
  const reloaded = await routePage({ sidebarStorage: storage });
  assert.equal(reloaded.node("workspace-shell").dataset.sidebarCollapsed, "true");
  reloaded.node("sidebar-toggle").click();
  assert.equal(storage.get(sidebarPreference), "false");
});

test("the desktop sidebar remains usable when local storage is blocked", async () => {
  const page = await routePage({ sidebarStorage: null });
  assert.equal(page.node("sidebar-toggle")["aria-expanded"], "true");
  page.node("sidebar-toggle").click();
  assert.equal(page.node("sidebar-toggle")["aria-expanded"], "false");
  page.node("sidebar-toggle").click();
  assert.equal(page.node("sidebar-toggle")["aria-expanded"], "true");
});

test("the mobile drawer restores focus and leaves the desktop sidebar preference intact", async () => {
  const storage = new Map([[sidebarPreference, "true"]]);
  const { node, document, nav, mobileLayout } = await routePage({ sidebarStorage: storage, sidebarMobile: true });
  const sidebar = node("workspace-sidebar");
  const launcher = node("menu");
  const close = node("sidebar-close");
  const requestsNav = nav.find(link => link.dataset.page === "requests");
  const press = (key, shiftKey = false) => {
    const event = Object.assign(new Event("keydown", { cancelable: true }), { key, shiftKey });
    assert.equal(document.dispatchEvent(event), false);
  };
  assert.equal(sidebar.inert, true);
  launcher.click();
  assert.equal(launcher["aria-expanded"], "true");
  assert.equal(sidebar.role, "dialog");
  assert.equal(sidebar.inert, false);
  assert.equal(node("workspace-content").inert, true);
  assert.equal(document.activeElement, close);
  press("Tab", true);
  assert.equal(document.activeElement, requestsNav);
  press("Tab");
  assert.equal(document.activeElement, close);
  press("Escape");
  assert.equal(launcher["aria-expanded"], "false");
  assert.equal(document.activeElement, launcher);
  assert.equal(node("workspace-content").inert, false);
  launcher.click();
  node("sidebar-backdrop").click();
  assert.equal(document.activeElement, launcher);
  launcher.click();
  const requests = nav.find(link => link.dataset.page === "requests");
  requests.click();
  assert.equal(requests["aria-current"], "page");
  assert.equal(sidebar.inert, true);
  assert.equal(document.activeElement, node("page-requests").querySelector("h1"));
  launcher.click();
  mobileLayout.matches = false;
  mobileLayout.dispatchEvent(new Event("change"));
  assert.equal(sidebar.inert, false);
  assert.equal(launcher["aria-expanded"], "false");
  assert.equal(document.activeElement, node("sidebar-toggle"));
  assert.equal(storage.get(sidebarPreference), "true");
});

test("retesting locates and expands the saved group, preselects its model, and returns to models", async () => {
  const page = await routePage({ initialRoutes: { [primaryModel]: primaryGroup.id } });
  await page.open();
  page.access.open = true;
  page.row(primaryModel).retestButton.click();
  await settle();
  assert.equal(page.node("page-models").hidden, true);
  assert.equal(page.node("page-groups").hidden, false);
  assert.equal(page.nav.find(link => link.dataset.page === "groups").getAttribute("aria-current"), "page");
  assert.equal(page.node("history-ranking-model").value, primaryModel);
  const group = page.historyGroup(primaryGroup.id);
  assert.equal(group.querySelector(".history-toggle").getAttribute("aria-expanded"), "true");
  assert.equal(group.querySelector(".history-row").querySelector(".history-model").value, primaryModel);
  assert.equal(group.lastScrollIntoView?.block, "center");
  assert.equal(page.document.activeElement, group.querySelector(".history-model"));
  assert.equal(page.node("detection-back").hidden, false);
  assert.equal(page.requests.includes("/api/detection/runs"), false);

  page.node("detection-back").click();
  assert.equal(page.node("page-models").hidden, false);
  assert.equal(page.node("page-groups").hidden, true);
  assert.equal(page.access.open, true);
  assert.deepEqual(page.visibleModels(), [primaryModel]);
  assert.equal(page.row(primaryModel).group.textContent, primaryGroup.name);
});

test("a digest-only client key stays valid and explains why it cannot be shown", async () => {
  const page = await routePage();
  await page.open();
  assert.equal(page.node("codex-key-toggle").hidden, true);
  assert.equal(page.node("codex-key-legacy").hidden, false);
  assert.equal(page.issueButton.textContent, "轮换 Key");
  assert.equal(page.requests.some(path => path.startsWith("/api/codex/key/")), false);
});

test("a Codex client key can be revealed on demand, copied, hidden, rotated, and revoked", async () => {
  const page = await routePage({ initialKeyID: "" });
  await page.open();
  page.access.open = true;
  const toggle = page.node("codex-key-toggle");
  assert.equal(toggle.hidden, true);
  assert.equal(page.node("codex-key-legacy").hidden, true);
  assert.equal(page.keyState.textContent, "尚无有效 Key");
  assert.equal(page.issueButton.textContent, "生成 Key");
  assert.equal(page.revokeButton.disabled, true);
  assert.equal(page.keyPanel.hidden, true);

  page.issueButton.click();
  await settle();
  assert.equal(page.keyState.textContent, "当前标识 fixture-key-id-1");
  assert.equal(page.keyPanel.hidden, false);
  assert.equal(page.keyValue.value, "fixture-client-key-1");
  page.copyButton.click();
  await settle();
  assert.deepEqual(page.copiedKeys, ["fixture-client-key-1"]);
  assert.equal(page.message.textContent, "已复制客户端 Key。");

  page.leaveModels();
  assert.equal(page.keyValue.value, "");
  await page.open();
  assert.equal(page.keyState.textContent, "当前标识 fixture-key-id-1");
  assert.equal(page.keyPanel.hidden, true);
  assert.equal(page.keyValue.value, "");
  assert.equal(page.issueButton.textContent, "轮换 Key");
  assert.equal(page.revokeButton.disabled, false);
  page.access.open = true;
  assert.equal(toggle.hidden, false);
  assert.equal(toggle.textContent, "查看 Key");
  assert.equal(page.requests.includes("/api/codex/key/reveal"), false);
  toggle.click();
  await settle();
  assert.equal(page.keyValue.value, "fixture-client-key-1");
  assert.equal(toggle.textContent, "隐藏 Key");
  assert.equal(toggle.getAttribute("aria-expanded"), "true");
  toggle.click();
  assert.equal(page.keyValue.value, "");
  assert.equal(page.keyPanel.hidden, true);
  assert.equal(toggle.getAttribute("aria-expanded"), "false");
  toggle.click();
  page.access.open = false;
  page.access.dispatchEvent(new Event("toggle"));
  page.access.open = true;
  await settle();
  assert.equal(page.keyValue.value, "");
  toggle.click();
  await settle();
  assert.equal(page.keyValue.value, "fixture-client-key-1");
  page.document.visibilityState = "hidden";
  page.document.dispatchEvent(new Event("visibilitychange"));
  assert.equal(page.keyValue.value, "");
  page.document.visibilityState = "visible";

  page.answerConfirmation(false);
  page.issueButton.click();
  await settle();
  assert.equal(page.keyState.textContent, "当前标识 fixture-key-id-1");
  assert.equal(page.keyPanel.hidden, true);

  page.answerConfirmation(true);
  page.issueButton.click();
  await settle();
  assert.equal(page.keyState.textContent, "当前标识 fixture-key-id-2");
  assert.equal(page.keyPanel.hidden, false);
  assert.equal(page.keyValue.value, "fixture-client-key-2");

  page.answerConfirmation(false);
  page.revokeButton.click();
  await settle();
  assert.equal(page.keyState.textContent, "当前标识 fixture-key-id-2");

  page.answerConfirmation(true);
  page.revokeButton.click();
  await settle();
  assert.equal(page.message.textContent, "已撤销客户端 Key。");
  assert.equal(toggle.hidden, true);
  assert.equal(page.keyPanel.hidden, true);
  assert.equal(page.keyValue.value, "");
  await page.open();
  assert.equal(page.keyState.textContent, "尚无有效 Key");
  assert.equal(page.revokeButton.disabled, true);
});

test("an empty route table can add a model from the all-history passed rankings", async () => {
  const page = await routePage();
  await page.open();
  assert.deepEqual(page.visibleModels(), []);
  assert.equal(page.access.open, false);
  assert.equal(page.node("route-blank").hidden, false);

  page.node("route-add-empty").click();
  assert.equal(page.dialog.open, true);
  page.searchModels("mini");
  assert.deepEqual(page.models(), [secondaryModel]);
  page.searchModels("");
  await page.chooseModel(primaryModel);
  assert.equal(page.saveButton.disabled, true);
  const [query] = page.rankingQueries();
  assert.equal(query.period, "all");
  assert.equal(query.model, primaryModel);
  assert.equal(query.passed_only, "true");
  assert.deepEqual(page.candidates(), [
    { id: primaryGroup.id, name: "主站 / 主分组", metrics: ["0.8×", "1.1×", "1.2 秒", "32.0 Token/秒", "有效样本 4 / 10 笔"] },
    { id: secondaryGroup.id, name: "备用站 / 备用分组", metrics: ["—", "0.9×", "—", "0.0 Token/秒", "暂无有效样本"] },
  ]);
  page.chooseGroup(primaryGroup.id);
  page.searchCandidates("备用站");
  assert.deepEqual(page.candidates().map(candidate => candidate.id), [secondaryGroup.id]);
  assert.equal(page.saveButton.disabled, true);
  page.searchCandidates("");
  page.chooseGroup(primaryGroup.id);

  await page.save();
  assert.deepEqual(page.mutations, [{ method: "POST", model: primaryModel, group_id: primaryGroup.id }]);
  assert.equal(page.dialog.open, false);
  assert.deepEqual(page.visibleModels(), [primaryModel]);
  const saved = page.row(primaryModel);
  assert.equal(saved.station.textContent, "主站");
  assert.equal(saved.group.textContent, primaryGroup.name);
  assert.equal(saved.status.textContent, "可用");
  await page.open();
  assert.deepEqual(page.visibleModels(), [primaryModel]);

  page.node("route-add").click();
  assert.equal(page.models().includes(primaryModel), false);
  await page.chooseModel(secondaryModel);
  assert.deepEqual(page.candidates().map(candidate => candidate.id), [secondaryGroup.id]);
  page.chooseGroup(secondaryGroup.id);
  await page.save();
  assert.deepEqual(page.mutations.at(-1), { method: "POST", model: secondaryModel, group_id: secondaryGroup.id });
  assert.deepEqual(page.visibleModels(), [primaryModel, secondaryModel]);
});

test("editing a saved route uses all history and separates estimated and declared multipliers", async () => {
  const page = await routePage({
    initialRoutes: { [primaryModel]: primaryGroup.id },
    rankingOverrides: {
      [primaryGroup.id]: { actual_multiplier: 0.01, declared_multiplier: 0.12, multiplier: 0.01 },
      [secondaryGroup.id]: { actual_multiplier: 0.02, declared_multiplier: 0.25, multiplier: 0.02 },
      [unreviewedGroup.id]: { declared_multiplier: 0.048, multiplier: null },
    },
  });
  await page.review(2, unreviewedGroup.id, primaryModel, "pass");
  await page.open();
  page.row(primaryModel).editButton.click();
  await settle();

  assert.equal(page.dialog.open, true);
  assert.equal(page.node("route-title").textContent, "修改路由");
  assert.equal(page.node("route-results").hidden, false);
  assert.deepEqual(page.rankingQueries(), [{ period: "all", model: primaryModel, passed_only: "true" }]);
  assert.deepEqual(page.candidates("计算倍率 · 80% 基准").map(({ id, metrics }) => [id, ...metrics]), [
    [primaryGroup.id, "0.01×"],
    [secondaryGroup.id, "0.02×"],
    [unreviewedGroup.id, "—"],
  ]);
  assert.deepEqual(page.candidates("标称倍率").map(({ id, metrics }) => [id, ...metrics]), [
    [primaryGroup.id, "0.12×"],
    [secondaryGroup.id, "0.25×"],
    [unreviewedGroup.id, "0.048×"],
  ]);
  assert.deepEqual(page.mutations, []);
});

test("zero multipliers stay visible and deleting the last route makes its model selectable again", async () => {
  const page = await routePage({
    initialRoutes: { [primaryModel]: primaryGroup.id },
    rankingOverrides: {
      [primaryGroup.id]: { actual_multiplier: 0, declared_multiplier: null, multiplier: 0 },
      [secondaryGroup.id]: { actual_multiplier: null, declared_multiplier: 0, multiplier: 0 },
    },
  });
  await page.open();
  page.row(primaryModel).removeButton.click();
  page.confirmButton.click();
  await settle();
  assert.deepEqual(page.visibleModels(), []);
  page.node("route-add-empty").click();
  await page.chooseModel(primaryModel);
  assert.deepEqual(page.candidates().map(({ metrics }) => metrics.slice(0, 2)), [["0×", "—"], ["0×", "0×"]]);
  page.chooseGroup(secondaryGroup.id);
  await page.save();
  assert.deepEqual(page.visibleModels(), [primaryModel]);
  assert.equal(page.row(primaryModel).group.textContent, secondaryGroup.name);
});

test("client access starts collapsed and copies the base URL and selected Codex config", async () => {
  const page = await routePage({ initialRoutes: { [primaryModel]: primaryGroup.id, [secondaryModel]: secondaryGroup.id } });
  await page.open();
  assert.equal(page.access.open, false);
  assert.equal(page.baseURL.value, "https://fixture.example/v1");
  page.access.open = true;
  page.node("codex-base-copy").click();
  page.configModel.value = secondaryModel;
  page.configModel.dispatchEvent(new Event("change"));
  assert.match(page.config.textContent, /model = "gpt-5-mini"/);
  assert.match(page.config.textContent, /^model_provider = "relaygauge"$/m);
  assert.match(page.config.textContent, /^\[model_providers\.relaygauge\]\nname = "RelayGauge"$/m);
  assert.match(page.config.textContent, /^env_key = "RELAYGAUGE_API_KEY"$/m);
  assert.match(page.config.textContent, /model_catalog_url = "https:\/\/fixture\.example\/v1\/models"/);
  page.node("codex-config-copy").click();
  await settle();
  assert.deepEqual(page.copiedKeys, [page.baseURL.value, page.config.textContent]);
});

test("adding or editing a route without passing candidates visits matching groups and resumes its filtered dialog", async () => {
  for (const entry of ["add", "edit"]) {
    const page = await routePage({
      initialRoutes: entry === "edit" ? { [unreviewedModel]: unreviewedGroup.id } : {},
    });
    await page.open();
    if (entry === "add") {
      page.node("route-add-empty").click();
      await page.chooseModel(unreviewedModel);
    } else {
      page.row(unreviewedModel).editButton.click();
      await settle();
    }

    assert.deepEqual(page.candidates(), []);
    assert.equal(page.node("route-no-groups").hidden, false);
    assert.equal(page.saveButton.disabled, true);
    page.searchCandidates("待评审");
    page.detectButton.click();
    await settle();

    assert.equal(page.dialog.open, false);
    assert.equal(page.node("page-groups").hidden, false);
    assert.equal(page.node("history-ranking-model").value, unreviewedModel);
    assert.deepEqual(page.visibleHistoryGroups().sort(), [unreviewedGroup.name, alternateUnreviewedGroup.name].sort());
    const firstGroup = page.historyGroup(unreviewedGroup.id);
    const otherGroup = page.historyGroup(alternateUnreviewedGroup.id);
    assert.equal(firstGroup.querySelector(".history-toggle").getAttribute("aria-expanded"), "false");
    assert.equal(otherGroup.querySelector(".history-toggle").getAttribute("aria-expanded"), "false");
    assert.equal(page.node("detection-back").hidden, false);
    assert.equal(page.requests.includes("/api/detection/runs"), false);

    if (entry === "add") {
      firstGroup.querySelector(".history-group-detect").click();
      await settle();
    } else {
      firstGroup.querySelector(".history-toggle").click();
      assert.equal(firstGroup.querySelector(".history-row").querySelector(".history-model").value, unreviewedModel);
    }
    assert.equal(page.node("page-groups").hidden, false);
    assert.equal(firstGroup.querySelector(".history-toggle").getAttribute("aria-expanded"), "true");
    assert.equal(firstGroup.querySelector(".history-row").querySelector(".history-model").value, unreviewedModel);
    if (entry === "add") {
      assert.equal(firstGroup.lastScrollIntoView?.block, "center");
      assert.equal(page.document.activeElement, firstGroup.querySelector(".history-model"));
    }
    assert.equal(page.node("detection-back").id, "detection-back");
    assert.equal(page.node("detection-back").hidden, false);
    assert.equal(page.requests.includes("/api/detection/runs"), false);

    await page.review(2, unreviewedGroup.id, unreviewedModel, "pass");
    page.node("detection-back").click();
    await settle();
    assert.equal(page.node("page-models").hidden, false);
    assert.equal(page.dialog.open, true);
    assert.equal(page.node("route-model-step").hidden, true);
    assert.equal(page.node("route-target-model").textContent, unreviewedModel);
    assert.equal(page.node("route-search").value, "待评审");
    assert.deepEqual(page.rankingQueries()
      .filter(query => query.period === "all" && query.passed_only === "true")
      .map(query => query.model), [unreviewedModel, unreviewedModel]);
    assert.deepEqual(page.candidates().map(candidate => candidate.id), [unreviewedGroup.id]);
    assert.deepEqual(page.mutations, []);
  }
});

test("available saved routes warn after a missing or failing manual review", async () => {
  const page = await routePage({ initialRoutes: { [primaryModel]: primaryGroup.id } });
  await page.open();
  await page.review(1, primaryGroup.id, primaryModel, "");
  assert.match(page.row(primaryModel).status.textContent, /未评审.*仍在转发/);
  await page.review(1, primaryGroup.id, primaryModel, "fail");
  assert.match(page.row(primaryModel).status.textContent, /复测不过关.*仍在转发/);
  assert.equal(page.row(primaryModel).retestButton.hidden, false);
  assert.deepEqual(page.mutations, []);
});

test("升级预览严格模式影响，确认后暂停并可立即复测或修改路由", async () => {
  const page = await routePage({ initialRoutes: { [primaryModel]: primaryGroup.id },
    quality: { policy: "notify_only", needs_confirmation: true } });
  await page.open();
  const policy = page.node("route-quality-policy");
  assert.equal(policy.value, "notify_only");
  assert.match(page.node("route-quality-preview").textContent, /升级.*不会自动切换.*严格模式可能暂停.*gpt-5/);
  assert.match(page.row(primaryModel).status.textContent, /复测不过关.*仍在转发/);
  policy.value = "strict";
  policy.dispatchEvent(new Event("change"));
  page.answerConfirmation(false);
  page.node("route-quality-save").click();
  assert.equal(page.requests.includes("/api/codex/quality"), false);
  page.answerConfirmation(true);
  page.node("route-quality-save").click();
  await settle();
  assert.equal(page.requests.filter(path => path === "/api/codex/quality").length, 1);
  assert.match(page.row(primaryModel).status.textContent, /无过关渠道.*暂停/);
  assert.doesNotMatch(page.row(primaryModel).status.textContent, /仍在转发/);
  assert.equal(page.row(primaryModel).editButton.disabled, false);
  page.row(primaryModel).retestButton.click();
  await settle();
  assert.equal(page.node("history-ranking-model").value, primaryModel);
  assert.deepEqual(page.mutations, []);
});

test("恢复计划区分待评审、技术退避和耗尽，只有确认后才能重启", async () => {
  const open = async recovery => {
    const page = await routePage({ initialRoutes: { [primaryModel]: primaryGroup.id },
      quality: { policy: "strict", needs_confirmation: false }, recovery });
    await page.open();
    return page;
  };
  const pending = await open({ state: "review", remaining: 0 });
  assert.match(pending.row(primaryModel).status.textContent, /等待人工评审/);
  assert.doesNotMatch(pending.row(primaryModel).status.textContent, /耗尽|重启/);
  const failed = await open({ state: "backoff", remaining: 2, due_ms: 1798191000000 });
  assert.match(failed.row(primaryModel).status.textContent, /技术退避.*2026.*剩余 2/);
  const page = await open({ state: "exhausted", remaining: 0 });
  const status = () => page.row(primaryModel).status;
  assert.match(status().textContent, /恢复额度耗尽/);
  const restart = status().querySelectorAll("button").find(button => button.textContent === "重启恢复计划");
  page.answerConfirmation(false);
  restart.click();
  assert.deepEqual(page.mutations, []);
  page.answerConfirmation(true);
  restart.click();
  await settle();
  assert.deepEqual(page.mutations, [{ station_id: 1, group_id: primaryGroup.id, model: primaryModel, confirm: true }]);
  assert.match(status().textContent, /等待复测.*剩余 3/);
});

test("暂停提示拒绝无效时长，取消临时放行不提交", async () => {
  const page = await routePage({ initialRoutes: { [primaryModel]: primaryGroup.id },
    quality: { policy: "strict", needs_confirmation: false } });
  await page.open();
  const status = page.row(primaryModel).status;
  const duration = status.querySelector("select");
  const action = status.querySelector("button");
  assert.match(action.getAttribute("aria-label"), /临时放行.*主站.*主分组.*gpt-5/);
  duration.value = "45";
  action.click();
  assert.match(page.node("codex-relay-message").textContent, /有效的临时放行时长/);
  duration.value = "60";
  page.answerConfirmation(false);
  action.click();
  await settle();
  assert.equal(page.requests.includes("/api/codex/quality/override"), false);
  assert.match(status.textContent, /无过关渠道/);
});

test("an unavailable saved route can be rebound and requires confirmation to delete", async () => {
  const page = await routePage({ initialRoutes: { [primaryModel]: primaryGroup.id } });
  await page.open();
  await page.updateStations([
    { id: 1, name: "主站", imported: true, groups: [{ ...primaryGroup, relay_unavailable: true, codex_routable: false }] },
    { id: 2, name: "备用站", imported: true, groups: [secondaryGroup] },
  ]);
  const unavailable = page.row(primaryModel);
  assert.equal(unavailable.group.textContent, primaryGroup.name);
  assert.match(unavailable.status.textContent, /不可用/);
  assert.equal(unavailable.retestButton, undefined);
  unavailable.editButton.click();
  await settle();
  assert.equal(page.dialog.open, true);
  assert.equal(page.node("route-model-step").hidden, true);
  assert.equal(page.node("route-target-model").textContent, primaryModel);
  assert.equal(page.saveButton.disabled, true);
  assert.deepEqual(page.candidates().map(candidate => candidate.id), [secondaryGroup.id]);
  page.chooseGroup(secondaryGroup.id);
  await page.save();

  const rebound = page.row(primaryModel);
  assert.equal(rebound.station.textContent, "备用站");
  assert.equal(rebound.group.textContent, secondaryGroup.name);
  rebound.removeButton.click();
  assert.equal(page.dialog.open, true);
  assert.equal(page.node("route-delete-model").textContent, primaryModel);
  assert.deepEqual(page.mutations, [{ method: "POST", model: primaryModel, group_id: secondaryGroup.id }]);
  page.cancelButton.click();
  assert.equal(page.dialog.open, false);
  assert.deepEqual(page.visibleModels(), [primaryModel]);

  rebound.removeButton.click();
  page.confirmButton.click();
  await settle();
  assert.deepEqual(page.visibleModels(), []);
  assert.equal(page.node("route-blank").hidden, false);
  assert.deepEqual(page.mutations, [
    { method: "POST", model: primaryModel, group_id: secondaryGroup.id },
    { method: "DELETE", model: primaryModel },
  ]);
});

test("a saved model whose group no longer exists stays visible and can be deleted", async () => {
  const retiredModel = "gpt-5-retired";
  const page = await routePage({ initialRoutes: { [retiredModel]: 99 } });
  await page.open();
  const row = page.row(retiredModel);
  assert.match(row.group.textContent, /#99/);
  assert.match(row.status.textContent, /不可用/);
  row.removeButton.click();
  page.confirmButton.click();
  await settle();
  assert.deepEqual(page.visibleModels(), []);
  assert.deepEqual(page.mutations, [{ method: "DELETE", model: retiredModel }]);
});

test("a failed read can retry and a rejected save keeps the saved route and selection", async () => {
  const page = await routePage({ initialRoutes: { [primaryModel]: primaryGroup.id }, failRead: true });
  await page.open();
  assert.deepEqual(page.visibleModels(), []);
  assert.match(page.message.textContent, /读取中转配置失败/);
  await page.retry();
  assert.equal(page.retryButton.hidden, true);
  const row = page.row(primaryModel);
  row.editButton.click();
  await settle();
  const selection = page.chooseGroup(secondaryGroup.id);
  page.rejectSave("所选分组不可用。");
  await page.save();
  assert.equal(page.dialog.open, true);
  assert.equal(selection.checked, true);
  assert.equal(page.row(primaryModel).group.textContent, primaryGroup.name);
  assert.equal(page.feedback.textContent, "所选分组不可用。");
});

test("visibility changes resume the overview stream and refresh history only on requests", async () => {
  const page = await routePage();
  const switchTabs = () => {
    for (const state of ["hidden", "visible"]) {
      page.document.visibilityState = state;
      page.document.dispatchEvent(new Event("visibilitychange"));
    }
  };
  page.nav.find(link => link.dataset.page === "overview").click();
  page.overviewCalls.length = 0;
  switchTabs();
  assert.deepEqual(page.overviewCalls, [false, true]);
  page.nav.find(link => link.dataset.page === "requests").click();
  page.overviewCalls.length = 0;
  switchTabs();
  assert.deepEqual(page.overviewCalls, [false, true]);
});

test("same-site model rows share one egress switch and one inline detail", async () => {
  const page = await routePage({initialRoutes: {[primaryModel]: 20, [secondaryModel]: 20}});
  await page.open();
  page.answerConfirmation(true);
  page.row(primaryModel).outlet.querySelector(".eg-switch").click();
  await settle();
  assert.deepEqual(page.mutations, [{station_id: 2, mode: "auto", proxy_node_id: "", config_version: 0}]);
  const other = page.row(secondaryModel).outlet;
  assert.equal(other.querySelector(".eg-switch"), null);
  assert.match(other.textContent, /共用 直连/);
  other.querySelector(".button-text").click();
  assert.match(page.node("codex-relay-models").querySelector(".eg-expanded").textContent, /共同分组等权平均/);
  page.answerConfirmation(true);
  page.row(primaryModel).outlet.querySelector(".eg-switch").click();
  await settle();
  assert.equal(page.row(primaryModel).outlet.querySelector(".eg-switch").getAttribute("aria-checked"), "false");
});
