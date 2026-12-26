const assert = require("node:assert/strict");
const { readFileSync } = require("node:fs");
const { join } = require("node:path");
const { test } = require("node:test");
const vm = require("node:vm");

const source = readFileSync(join(__dirname, "relay-overview.js"), "utf8");
const settle = () => new Promise(setImmediate);
const knownFailure = {
  id: "fail-1", model: "gpt-5", protocol: "responses", station_id: 2, station_name: "请求时的北站",
  group_id: 20, group_name: "请求时的标准组", status: "error", error: "上游返回 HTTP 429",
  started_at: "2026-12-11T03:00:00Z", finished_at: "2026-12-11T03:00:02Z", duration_ms: 2000,
};
const oldFailure = { id: "old-fail", model: "gpt-5", group_id: 20, group_name: "旧记录标准组", status: "error" };
const groups = [{ id: 10, station: "南站", name: "新线路", models: ["gpt-5"] }];
const emptyCacheMetrics = () => ({ requests: 0, cache_samples: 0, cache_rate: null, input_tokens: 0, cached_tokens: 0,
  input_missing: 0, cache_missing: 0, cache_assumed_zero: 0, invalid_usage: 0, cache_exceeds_input: 0 });
const stations = [
  { id: 1, name: "南站", imported: true, groups: [{ ...groups[0], codex_routable: true }] },
  { id: 2, name: "改名后的北站", imported: true, groups: [
    { id: 20, name: "改名后的标准组", relay_unavailable: true, codex_routable: false, models: ["gpt-5"] },
  ] },
];

function fixture(initialRequests = [], readChannels = () => assert.fail("unexpected channel request"), serviceNodes) {
  let activeElement;
  let now = Date.parse("2026-12-11T12:30:00Z");
  class Node extends EventTarget {
    children = [];
    dataset = {};
    hidden = false;
    open = false;
    scrollLeft = 0;
    scrollTop = 0;
    scrollWidth = 300;
    style = { setProperty() {} };
    value = "";
    classList = {
      add: (...names) => {
        const current = new Set(this.className.split(/\s+/).filter(Boolean));
        names.forEach((name) => current.add(name));
        this.className = [...current].join(" ");
      },
      remove: (...names) => {
        const current = new Set(this.className.split(/\s+/).filter(Boolean));
        names.forEach((name) => current.delete(name));
        this.className = [...current].join(" ");
      },
      contains: (name) => (this.className ?? "").split(/\s+/).includes(name),
    };

    constructor(tag, className, text = "") {
      super();
      this.tagName = tag;
      this.className = className;
      this.textContent = text;
      this.parent = null;
    }

    append(...children) {
      for (const child of children) this.insertBefore(child, null);
    }
    prepend(...children) {
      for (const child of [...children].reverse()) this.insertBefore(child, this.children[0] ?? null);
    }
    insertBefore(child, reference) {
      if (child === reference) return;
      child.remove?.();
      const index = reference === null ? this.children.length : this.children.indexOf(reference);
      assert.notEqual(index, -1, "reference is a child of the container");
      this.children.splice(index, 0, child);
      child.parent = this;
    }
    after(...siblings) {
      if (!this.parent) return;
      const reference = this.nextElementSibling;
      for (const sibling of siblings) this.parent.insertBefore(sibling, reference);
    }
    get nextElementSibling() {
      if (!this.parent) return null;
      return this.parent.children[this.parent.children.indexOf(this) + 1] ?? null;
    }
    replaceChildren(...children) {
      for (const child of this.children) child.parent = null;
      this.children = [];
      this.append(...children);
    }
    remove() {
      if (!this.parent) return;
      const index = this.parent.children.indexOf(this);
      if (index >= 0) this.parent.children.splice(index, 1);
      this.parent = null;
    }
    toggleAttribute(name, force) {
      const enabled = force === undefined ? !this[name] : Boolean(force);
      this[name] = enabled;
      return enabled;
    }
    querySelectorAll(selector) {
      const matches = [];
      for (const child of this.children) {
        const classMatch = selector.startsWith(".") && child.className?.split(" ").includes(selector.slice(1));
        const tagMatch = !selector.startsWith(".") && child.tagName === selector.toUpperCase();
        if (classMatch || tagMatch) matches.push(child);
        matches.push(...(child.querySelectorAll?.(selector) ?? []));
      }
      return matches;
    }
    querySelector(selector) { return this.querySelectorAll(selector)[0] ?? null; }
    get selectedOptions() { return this.children.filter(node => node.value === this.value); }
    get options() { return this.children; }
    get disabled() { return this.isDisabled; }
    set disabled(value) {
      this.isDisabled = value;
      if (value && activeElement === this) activeElement = body;
    }
    setAttribute(name, value) { this[name] = value; }
    showModal() { this.open = true; }
    close() {
      this.open = false;
      this.dispatchEvent(new Event("close"));
    }
    focus() {
      if (activeElement === this) return;
      activeElement = this;
      this.dispatchEvent(new Event("focus"));
    }
    getBoundingClientRect() { return { left: 100, top: 100, right: 900, bottom: 700 }; }
    click() {
      assert.ok(!this.disabled && !this.hidden);
      this.dispatchEvent(new Event("click"));
    }
  }

  const list = new Node("div");
  const overview = new Node("div");
  const channels = new Node("div");
  const channelRequests = new Node("div");
  const body = new Node("body");
  const document = {
    body,
    querySelector: () => ({ content: JSON.stringify(serviceNodes) }),
    get activeElement() { return activeElement; },
    createTextNode(value) { return new Node("#text", "", String(value)); },
  };
  const window = { location: { assign(url) { this.destination = url; } }, scrollX: 0, scrollY: 0, scrollTo(x, y) { this.scrollX = x; this.scrollY = y; } };
  const nav = [];
  const reads = [];
  const activeReads = [];
  const eventSources = [];
  const cacheReads = [];
  const timers = new Map();
  const intervals = new Map();
  const storedPageSizes = new Map();
  let timerNumber = 0;
  let response = initialRequests;
  let activeRequestResponse;
  let overviewResponse;
  let minuteResponse = { requests: [] };
  let periodStats = {};
  let periodRequests = { requests: [], total: 0 };
  let cacheResponse = { as_of: "2026-12-11T06:26:27.123456Z", from: "2026-12-11T06:11:27.123456Z",
    summary: emptyCacheMetrics(), trend: [], combinations: [], total: 0, page: 1, page_size: 3,
    models: [], stations: [], groups: [] };
  let cacheRequestResponse = { requests: [], total: 0, page: 1, page_size: 10 };
  let settingsReads = 0;
  let routeReturn;
  class TestEventSource {
    listeners = new Map();
    closed = false;

    constructor(path) {
      this.url = new URL(path, "https://relaygauge.example.test");
      eventSources.push(this);
      setImmediate(() => {
        if (this.closed) return;
        this.onopen?.();
        const configured = activeRequestResponse ?? (() => ({
          as_of: "2026-12-11T06:26:27.123456Z",
          requests: response instanceof Error ? [] : response.filter((item) => item.status === "running"),
        }));
        const snapshot = typeof configured === "function" ? configured(this.url) : configured;
        if (!(snapshot instanceof Promise)) this.emit("snapshot", snapshot);
      });
    }

    addEventListener(name, listener) {
      const listeners = this.listeners.get(name) ?? [];
      listeners.push(listener);
      this.listeners.set(name, listeners);
    }

    emit(name, value) {
      for (const listener of this.listeners.get(name) ?? []) {
        listener({ type: name, data: JSON.stringify(value) });
      }
    }

    close() { this.closed = true; }

    fail() { this.onerror?.(); }
  }
  const context = vm.createContext({
    document, window, AbortController, URLSearchParams,
    EventSource: TestEventSource,
    localStorage: {
      getItem(key) { return storedPageSizes.get(key) ?? null; },
      setItem(key, value) { storedPageSizes.set(key, String(value)); },
    },
    Date: class extends Date { static now() { return now; } },
    setTimeout(callback, delay) {
      if (delay === 0) return setImmediate(callback);
      assert.ok(delay === 15000 || delay === 1000, `Unexpected overview timer delay: ${delay}`);
      timers.set(++timerNumber, { callback, delay });
      return timerNumber;
    },
    clearTimeout(id) { timers.delete(id); },
    setInterval(callback, delay) {
      intervals.set(++timerNumber, { callback, delay });
      return timerNumber;
    },
    clearInterval(id) { intervals.delete(id); },
    byId: (id) => ({ "relay-overview": overview, "relay-requests": list,
      "relay-channels": channels, "relay-channel-requests": channelRequests })[id],
    element: (...args) => new Node(...args),
    request: async (path, _, options) => {
      const url = new URL(path, "https://relaygauge.example.test");
      if (url.pathname.startsWith("/api/codex/overview/cache")) {
        cacheReads.push({ url, signal: options?.signal });
        const configured = url.pathname.endsWith("/requests") ? cacheRequestResponse : cacheResponse;
        if (configured instanceof Error) throw configured;
        return typeof configured === "function" ? configured(url, options?.signal) : configured;
      }
      if (url.pathname === "/api/codex/active-requests") {
        activeReads.push({ url, signal: options?.signal });
        const configured = activeRequestResponse ?? (() => ({
          as_of: "2026-12-11T06:26:27.123456Z",
          requests: response instanceof Error ? [] : response.filter((item) => item.status === "running"),
        }));
        if (configured instanceof Error) throw configured;
        return typeof configured === "function" ? configured(url, options?.signal) : configured;
      }
      reads.push({ url, signal: options?.signal, refresh: options?.refresh });
      if (url.pathname === "/api/codex/requests" && typeof response === "function") return response(url, options);
      if (url.pathname === "/api/codex/channel-stats" || url.pathname === "/api/codex/channel-requests") {
        return readChannels(url, options);
      }
      const data = {
        "/api/codex/overview/live": overviewResponse ?? liveOverview,
        "/api/codex/overview/trend": { as_of: (overviewResponse ?? liveOverview).as_of, trend: (overviewResponse ?? liveOverview).trend },
        "/api/codex/overview/latency": { as_of: liveOverview.as_of, samples: 0, average_ms: null, minutes: 5, requests: [] },
        "/api/codex/overview/period": ((url) => {
          const selectedPeriod = url.searchParams.get("period");
          return {
            period: selectedPeriod, as_of: liveOverview.as_of,
            requests: { total: 0, success: 0, error: 0, disconnected: 0, interrupted: 0, running: 0 },
            input_tokens: { known_sum: "0", known_count: 0, missing_count: 0 },
            output_tokens: { known_sum: "0", known_count: 0, missing_count: 0 },
            total_tokens: { known_sum: "0", known_count: 0, missing_count: 0 },
            estimated_requests: 0, unestimated_requests: 0, estimates: [], estimate_reasons: [], trend: [], granularity: "minute",
            ...periodStats,
          };
        }),
        "/api/codex/overview/period/requests": periodRequests,
        "/api/codex/overview/minute": minuteResponse,
        "/api/codex/requests": response instanceof Error ? response : (() => {
          const rows = response.filter((item) => !url.searchParams.has("status") || item.status === "error");
          const pageNumber = Number(url.searchParams.get("page") || 1);
          const pageSize = Number(url.searchParams.get("page_size") || 10);
          return { requests: rows.slice((pageNumber - 1) * pageSize, pageNumber * pageSize), total: rows.length };
        })(),
      }[url.pathname];
      assert.ok(data, `Unexpected request: ${url.pathname}`);
      if (data instanceof Error) throw data;
      const result = typeof data === "function" ? await data(url, options?.signal) : data;
      if (url.pathname === "/api/codex/overview/minute" && Array.isArray(result?.requests) && result.total === undefined) {
        return { ...result, total: result.requests.length };
      }
      if (url.pathname === "/api/codex/overview/live") {
        const { as_of, rpm, tpm, cache_rate, output_tps, duration } = result;
        return { as_of, rpm, tpm, cache_rate, output_tps, duration };
      }
      return result;
    },
    stationGroups: (station) => station.groups,
  });
  const create = vm.runInContext(`${source}\ncreateRelayOverview`, context);
  function showPage(page, options) {
    nav.push({ page, step: options?.step });
    window.scrollTo(0, 0);
    controller.showPage(page);
  }
  const controller = create({
    showPage,
    openRoute(model, onReturn) {
      nav.push({ model });
      routeReturn = onReturn;
      showPage("models");
    },
    refreshSettings() { settingsReads += 1; },
  });
  return {
    controller, showPage, nav, document, window, overview, list, channels, channelRequests, dialog: body.children[0],
    get reads() { return reads.length; },
    requested: reads,
    activeRequested: activeReads,
    eventSources,
    get cacheReads() { return cacheReads; },
    setPeriod(data) { periodStats = data; },
    setPeriodRequests(data) { periodRequests = data; },
    setCache(data) { cacheResponse = data; },
    setCacheRequests(data) { cacheRequestResponse = data; },
    timers,
    intervals,
    get now() { return now; },
    runTimer() {
      const entry = [...timers.entries()].find(([, timer]) => timer.delay === 15000);
      assert.ok(entry, "Expected the 15 second overview refresh timer");
      const [id, timer] = entry;
      timers.delete(id);
      timer.callback();
    },
    runCountdown() {
      const entry = [...timers.entries()].find(([, timer]) => timer.delay === 1000);
      assert.ok(entry, "Expected the one second countdown timer");
      timers.delete(entry[0]);
      entry[1].callback();
    },
    get settingsReads() { return settingsReads; },
    setResponse(data) { response = data; },
    storedPageSizes,
    setOverview(data) { overviewResponse = data; },
    setActiveRequests(data) { activeRequestResponse = data; },
    setMinute(data) { minuteResponse = data; },
    advance(milliseconds) { now += milliseconds; },
    background() {
      document.hidden = true;
      controller.pageVisibilityChanged(false);
    },
    foreground() {
      document.hidden = false;
      controller.pageVisibilityChanged(true);
    },
    returnFromRoute() { routeReturn(); },
  };
}

function nodes(root) {
  return root.hidden ? [] : [root, ...root.children.flatMap(nodes)];
}

function click(root, label) {
  const button = nodes(root).find((node) => node.tagName === "button" && node.textContent === label);
  assert.ok(button, `Expected button ${label}`);
  button.click();
  return button;
}

const text = (root) => nodes(root).map((node) => node.textContent).join(" ");
const requestButtons = (root) => nodes(root).filter((node) => node.dataset.requestId);

function requestDetails(dialog) {
  assert.ok(dialog.open);
  const fields = nodes(dialog).filter((node) => node.tagName === "dl").flatMap((list) => list.children);
  const entries = [];
  for (let i = 0; i < fields.length; i += 2) {
    const [label, value] = fields.slice(i, i + 2);
    entries.push([label.textContent, value.children[0] ?? value.textContent]);
  }
  return Object.fromEntries(entries);
}

test("the overview presents live requests and period statistics while routing stays on its own page", () => {
  const page = fixture();
  assert.match(text(page.overview), /实时状态/);
  assert.match(text(page.overview), /正在请求/);
  assert.match(text(page.overview), /时段统计/);
  assert.doesNotMatch(text(page.overview), /当前模型路由|生成客户端 Key/);
});

test("the overview shows local in-flight requests while request statistics keeps history filters", async () => {
  const chatFailure = { ...knownFailure, id: "chat-fail", protocol: "chat_completions" };
  const rows = [knownFailure, chatFailure, { ...chatFailure, id: "disconnected", status: "disconnected" }, oldFailure,
    ...Array.from({ length: 7 }, (_, index) => ({ ...knownFailure, id: `ok-${index}`, status: "success" })),
    ...Array.from({ length: 12 }, (_, index) => ({
      ...knownFailure, id: `active-${index}`, status: "running", finished_at: null, duration_ms: null,
      started_at: new Date(Date.parse(knownFailure.started_at) + index * 1000).toISOString(), received_bytes: index,
    }))];
  const page = fixture(rows);
  page.showPage("overview");
  await settle();
  assert.equal(requestButtons(page.overview).length, 12);
  assert.match(text(page.overview), /显示当前节点仍在处理的 Responses 和 Chat Completions 请求/);
  assert.doesNotMatch(text(page.overview), /只看失败/);
  assert.equal(page.eventSources[0].url.searchParams.get("scope"), "current");
  assert.equal(page.eventSources[0].url.pathname, "/api/codex/active-requests/events");
  assert.ok(requestButtons(page.overview).every((button) => button.dataset.requestId.startsWith("active-")));
  click(page.overview, "查看全部请求");
  await settle();
  assert.equal(page.nav.at(-1).page, "requests");
  assert.equal(requestButtons(page.list).length, 10);
  assert.match(text(page.list), /1–10 \/ 共 23 条/);
  click(page.list, "只看失败");
  await settle();
  assert.deepEqual(requestButtons(page.list).map((button) => button.dataset.requestId), ["fail-1", "chat-fail", "old-fail"]);
  click(page.list, "全部");
  await settle();
  assert.equal(requestButtons(page.list).length, 10);
  assert.match(text(page.list), /1–10 \/ 共 23 条/);
  assert.equal(page.requested.filter(read => read.url.pathname === "/api/codex/requests").length, 3);
  page.setResponse(new Error("暂时不可用"));
  click(page.list, "刷新");
  await settle();
  assert.match(text(page.list), /读取中转请求失败。 暂时不可用/);
  assert.equal(requestButtons(page.list).length, 0);
  page.setResponse([]);
  click(page.list, "刷新");
  await settle();
  assert.match(text(page.list), /暂无中转请求/);
  click(page.list, "只看失败");
  await settle();
  assert.match(text(page.list), /最近记录中没有失败请求/);
});

test("request statistics page through server results and reset after changing the failure filter", async () => {
  const rows = Array.from({ length: 123 }, (_, index) => ({
    ...knownFailure,
    id: `page-${index}`,
    status: index % 3 === 0 ? "error" : "success",
  }));
  const page = fixture(rows);
  page.showPage("requests");
  await settle();
  assert.equal(requestButtons(page.list).length, 10);
  assert.match(text(page.list), /1–10 \/ 共 123 条/);
  click(page.list, "下一页");
  await settle();
  assert.equal(page.requested.at(-1).url.searchParams.get("page"), "2");
  assert.equal(requestButtons(page.list).length, 10);
  assert.match(text(page.list), /11–20 \/ 共 123 条/);
  click(page.list, "只看失败");
  await settle();
  assert.equal(page.requested.at(-1).url.searchParams.get("page"), "1");
  assert.equal(page.requested.at(-1).url.searchParams.get("status"), "error");
  assert.equal(requestButtons(page.list).length, 10);
  assert.match(text(page.list), /1–10 \/ 共 41 条/);
});

test("request statistics show green or yellow duration indicators at their thresholds", async () => {
  const requests = [
    { ...knownFailure, id: "before", status: "success", first_byte_ms: 4999, duration_ms: 59999 },
    { ...knownFailure, id: "at-threshold", status: "success", first_byte_ms: 5000, duration_ms: 60000 },
    { ...knownFailure, id: "after", status: "success", first_byte_ms: 5001, duration_ms: 60001 },
    { ...knownFailure, id: "missing", status: "error", first_byte_ms: null, duration_ms: null },
    { ...knownFailure, id: "running", status: "running", first_byte_ms: null, duration_ms: null },
  ];
  const page = fixture(requests);
  page.showPage("requests");
  await settle();
  const requestTable = nodes(page.list).find((node) => node["aria-label"] === "中转请求列表");
  const rowFor = (id) => nodes(requestTable).find((node) => node.tagName === "tr" && requestButtons(node)[0]?.dataset.requestId === id);
  const indicator = (row, label) => {
    return row.children.find((item) => item["data-label"] === label)?.className ?? "";
  };
  assert.match(indicator(rowFor("before"), "首字耗时"), /is-normal/);
  assert.match(indicator(rowFor("before"), "完整耗时"), /is-normal/);
  assert.match(indicator(rowFor("at-threshold"), "首字耗时"), /is-long/);
  assert.match(indicator(rowFor("at-threshold"), "完整耗时"), /is-long/);
  assert.match(indicator(rowFor("after"), "首字耗时"), /is-long/);
  assert.match(indicator(rowFor("after"), "完整耗时"), /is-long/);
  assert.doesNotMatch(indicator(rowFor("missing"), "首字耗时"), /has-duration-indicator/);
  assert.doesNotMatch(indicator(rowFor("missing"), "完整耗时"), /has-duration-indicator/);
  assert.doesNotMatch(indicator(rowFor("running"), "首字耗时"), /has-duration-indicator/);
  assert.doesNotMatch(indicator(rowFor("running"), "完整耗时"), /has-duration-indicator/);
});

test("request pagination supports page-size choices, direct jumps and first/last navigation", async () => {
  const rows = Array.from({ length: 123 }, (_, index) => ({ ...knownFailure, id: `jump-${index}`, status: "success" }));
  const page = fixture(rows);
  page.showPage("requests");
  await settle();
  const size = nodes(page.list).find((node) => node.tagName === "select" && node["aria-label"] === "每页条数");
  assert.deepEqual(size.children.map((option) => option.value), ["10", "20", "50", "100", "200"]);
  const input = nodes(page.list).find((node) => node["aria-label"] === "跳转到页码");
  input.value = "0";
  click(page.list, "跳转");
  assert.equal(nodes(page.list).find((node) => node.textContent === "请输入有效页码").hidden, false);
  input.value = "99";
  click(page.list, "跳转");
  await settle();
  assert.equal(page.requested.at(-1).url.searchParams.get("page"), "13");
  assert.match(text(page.list), /121–123 \/ 共 123 条/);
  click(page.list, "首页");
  await settle();
  assert.equal(page.requested.at(-1).url.searchParams.get("page"), "1");
  size.value = "20";
  size.dispatchEvent(new Event("change"));
  await settle();
  assert.equal(page.requested.at(-1).url.searchParams.get("page_size"), "20");
  assert.equal(page.requested.at(-1).url.searchParams.get("page"), "1");
  assert.equal(page.storedPageSizes.get("relay-page-size:requests"), "20");
  click(page.list, "尾页");
  await settle();
  assert.equal(page.requested.at(-1).url.searchParams.get("page"), "7");
});

test("failure details use the saved location and return from the current route even after a refresh", async () => {
  const page = fixture([knownFailure, oldFailure]);
  page.controller.renderSettings({ groups, routes: { "gpt-5": 10 }, key_id: "issued" }, stations);
  page.showPage("requests");
  await settle();
  click(page.list, "只看失败");
  await settle();
  const requestTable = () => nodes(page.list).find((node) => node.className?.split(/\s+/).includes("relay-overview-table"));
  requestTable().scrollLeft = 70;
  assert.match(requestTable().className, /relay-overview-request-table/);
  assert.equal(nodes(requestTable()).find((node) => node.tagName === "td")?.["data-label"], "开始时间");
  page.window.scrollTo(0, 540);
  click(page.list, "查看详情");
  assert.match(text(page.dialog), /请求详情.*fail-1.*完整耗时 2\.0 秒.*失败原因 上游返回 HTTP 429.*请求时的北站.*请求时的标准组/);
  assert.doesNotMatch(text(page.dialog), /南站|新线路|改名后/);
  click(page.dialog, "查看请求当时的分组");
  assert.match(text(page.dialog), /请求当时的分组.*请求时的北站.*请求时的标准组.*分组当前不可用/);
  assert.ok(nodes(page.dialog).some((node) => node.textContent === "前往中转站同步"));
  click(page.dialog, "返回这笔请求");
  assert.match(text(page.dialog), /请求详情.*fail-1/);
  click(page.dialog, "查看模型当前路由");
  assert.equal(page.dialog.open, false);
  assert.equal(page.nav.at(-2).model, "gpt-5");
  page.setResponse([oldFailure]);
  page.returnFromRoute();
  await settle();
  assert.equal(page.nav.at(-1).page, "requests");
  assert.equal(page.dialog.open, true);
  assert.equal(requestTable().scrollLeft, 0);
  assert.equal(page.window.scrollY, 540);
  assert.match(text(page.dialog), /请求详情.*fail-1.*请求时的北站/);
  click(page.dialog, "关闭");
  assert.equal(page.document.activeElement.textContent, "只看失败");
  assert.equal(page.document.activeElement["aria-pressed"], "true");

  click(page.list, "查看详情");
  assert.match(text(page.dialog), /old-fail.*历史记录未采集.*旧记录标准组/);
  click(page.dialog, "查看请求当时的分组");
  assert.match(text(page.dialog), /缺少请求当时的站点或分组标识/);
  assert.doesNotMatch(text(page.dialog), /北站|南站|不可用/);
});

const recordedRequest = {
  id: "request-1", model: "gpt-5", protocol: "responses", node: "relay-1",
  station_id: 2, station_name: "请求时的北站", group_id: 20, group_name: "请求时的标准组",
  egress_mode: "proxy", proxy_node_id: "proxy-id", proxy_name: "我的代理",
  started_at: "2026-12-11T12:00:00.000000Z", first_byte_at: "2026-12-11T12:00:00.200000Z",
  finished_at: "2026-12-11T12:00:07.000000Z", first_byte_ms: 200, duration_ms: 7000,
  reasoning_effort: "medium", reasoning_effort_recorded: true,
  status: "success", input_tokens: 300, output_tokens: 100, total_tokens: 400, cached_tokens: 0,
  output_tps: 100 / 7, cost_amount: "0.0060", cost_unit: "USD",
  standard_cost: { amount: "0.01", currency: "USD" },
  estimate: { amount: "0.008", currency: "USD" },
};

test("the active-request table shows live fields while historical details retain both protocols", async () => {
  const chatRequest = { ...recordedRequest, estimate_basis: {
    version: 2, original: "0.009", amount: "0.008", quote: "0.035", difference: "0.001", percent: "14.29",
    check_quote: true, uncached: 300, input_price: "2", cache_price: "0.1", output_price: "10",
    input_amount: "0.003", cache_amount: "0", output_amount: "0.005", calculated_at: recordedRequest.finished_at,
  }, id: "chat-1", protocol: "chat_completions", reasoning_effort: "xhigh" };
  const activeRequest = { ...recordedRequest, id: "live-1", status: "running", finished_at: null, duration_ms: null,
    received_bytes: 12000, last_output_at: "2026-12-11T12:00:06.000000Z" };
  const page = fixture([recordedRequest, chatRequest, activeRequest]);
  page.setActiveRequests({ as_of: "2026-12-11T12:00:07.000000Z", requests: [activeRequest] });
  page.controller.renderSettings({ groups, routes: { "gpt-5": 10 }, key_id: "issued" }, stations);
  page.showPage("overview");
  await settle();
  const activeTable = nodes(page.overview).find((node) => node["aria-label"] === "正在处理的请求列表");
  assert.ok(activeTable);
  assert.deepEqual(nodes(activeTable).filter((node) => node.tagName === "th").map((node) => node.textContent),
    ["模型", "请求时的线路", "思考强度", "首字耗时", "已接收字节", "已用时间", "最近输出", "实时传输速度", "操作"]);
  const activeRow = nodes(activeTable).find((node) => node.tagName === "tr" && requestButtons(node)[0]?.dataset.requestId === activeRequest.id);
  assert.ok(activeRow);
  assert.match(text(activeRow), /gpt-5 处理节点 · relay-1 请求时的北站 \/ 请求时的标准组 medium 0\.2 秒 12\.0 KB 7\.0 秒 1\.0 秒前 0\.0 B\/s/);
  const activeDetailsButton = click(activeRow, "查看详情");
  assert.equal(requestDetails(page.dialog)["状态"], "处理中");
  click(page.dialog, "关闭");
  assert.equal(page.document.activeElement, activeDetailsButton);

  click(page.overview, "查看全部请求");
  await settle();
  const historyTable = nodes(page.list).find((node) => node["aria-label"] === "中转请求列表");
  assert.ok(historyTable);
  assert.deepEqual(nodes(historyTable).filter((node) => node.tagName === "th").map((node) => node.textContent),
    ["开始时间", "模型", "请求时的线路", "出站方式", "首字耗时", "完整耗时", "缓存率", "状态", "输出速度", "操作"]);
  for (const [item, protocol, effort] of [[recordedRequest, "Responses", "medium"], [chatRequest, "Chat Completions", "xhigh"]]) {
    const row = nodes(historyTable).find((node) => node.tagName === "tr" && requestButtons(node)[0]?.dataset.requestId === item.id);
    assert.ok(row);
    assert.ok(text(row).includes(`2026/12/11 20:00:00 gpt-5 ${effort} 请求时的北站 / 请求时的标准组 代理 · 我的代理 0.2 秒 7.0 秒 0%`));
    assert.equal(row.children.find((cell) => cell["data-label"] === "出站方式")?.textContent, "代理 · 我的代理");
    assert.equal(row.children.find((cell) => cell["data-label"] === "输出速度")?.textContent, "14.3 t/s");
    const button = click(row, "查看详情");
    const details = requestDetails(page.dialog);
    assert.equal(details["请求 ID"], item.id);
    assert.equal(details["官方标准费用"], undefined);
    assert.equal(details["估算费用"], "0.008 USD");
    if (item === chatRequest) {
      assert.equal(details["估算偏差"], undefined);
      assert.equal(details["请求时分组报价"], "0.035×");
      assert.equal(details["原估算"], "0.009 USD");
      assert.equal(details["偏差提示"], undefined);
    }
    assert.equal(details["模型"], item.model);
    assert.equal(details["协议"], protocol);
    assert.equal(details["思考强度"], effort);
    assert.equal(details["缓存率"], "0%");
    assert.equal(details["处理节点"], "relay-1");
    assert.equal(details["请求时的站点"], item.station_name);
    assert.equal(details["请求时的分组"], item.group_name);
    assert.equal(details["出站方式"], "代理 · 我的代理");
    assert.equal(details["状态"], "成功");
    assert.equal(details["开始时间"].dateTime, item.started_at);
    assert.equal(details["首字时间"].dateTime, item.first_byte_at);
    assert.equal(details["结束时间"].dateTime, item.finished_at);
    assert.equal(details["首字耗时"], "0.2 秒");
    assert.equal(details["完整耗时"], "7.0 秒");
    assert.equal(details["输出速度"], "14.3 Token/秒");
    assert.deepEqual([details["输入 Token"], details["输出 Token"], details["总 Token"], details["缓存命中 Token"]], ["300", "100", "400", "0"]);
    assert.equal(details["本笔消费（上游回报）"], undefined);
    assert.equal(details["消费单位"], undefined);
    click(page.dialog, "关闭");
    assert.equal(page.dialog.open, false);
    assert.equal(page.document.activeElement, button);
  }
});

test("request egress labels distinguish direct, unselected, and uncaptured history", async () => {
  const rows = [
    { ...recordedRequest, id: "direct", egress_mode: "direct", proxy_node_id: undefined, proxy_name: undefined },
    { ...recordedRequest, id: "unselected", egress_mode: "unselected", proxy_node_id: undefined, proxy_name: undefined },
    { ...oldFailure, started_at: "2026-12-11T02:00:00Z" },
  ];
  const page = fixture(rows);
  page.showPage("requests");
  await settle();
  const table = nodes(page.list).find((node) => node["aria-label"] === "中转请求列表");
  const row = (id) => nodes(table).find((node) => node.tagName === "tr" && requestButtons(node)[0]?.dataset.requestId === id);
  for (const [id, label] of [["direct", "直连"], ["unselected", "未选择线路"], ["old-fail", "历史记录未采集"]]) {
    assert.equal(row(id).children.find((cell) => cell["data-label"] === "出站方式")?.textContent, label);
    click(row(id), "查看详情");
    assert.equal(requestDetails(page.dialog)["出站方式"], label);
    click(page.dialog, "关闭");
  }
});

test("active request waiting fields and elapsed values update on the one-second clock", async () => {
  const activeRequest = { ...recordedRequest, id: "waiting", status: "running", first_byte_at: null, first_byte_ms: null,
    started_at: "2026-12-11T12:30:00.000000Z", finished_at: null, duration_ms: null,
    received_bytes: 0, last_output_at: null };
  const page = fixture([activeRequest]);
  page.setActiveRequests(() => {
    const elapsedBase = page.now;
    const hasOutput = elapsedBase > Date.parse("2026-12-11T12:30:00Z");
    return {
      as_of: new Date(elapsedBase + 5000).toISOString(),
      requests: [{ ...activeRequest,
        first_byte_ms: hasOutput ? 200 : null,
        received_bytes: hasOutput ? 12 : 0,
        last_output_at: hasOutput ? new Date(elapsedBase + 4000).toISOString() : null,
      }],
    };
  });
  page.showPage("overview");
  await settle();
  const table = () => nodes(page.overview).find((node) => node["aria-label"] === "正在处理的请求列表");
  const row = () => nodes(table()).find((node) => node.tagName === "tr" && requestButtons(node)[0]?.dataset.requestId === activeRequest.id);
  const value = (label) => row().children.find((cell) => cell["data-label"] === label)?.textContent;
  assert.equal(value("首字耗时"), "等待首字 · 5.0 秒");
  assert.equal(value("已接收字节"), "0 B");
  assert.equal(value("最近输出"), "未输出");
  assert.equal(value("实时传输速度"), "0.0 B/s");

  page.advance(1000);
  page.runCountdown();
  await settle();
  assert.equal(value("首字耗时"), "等待首字 · 6.0 秒");
  page.eventSources[0].emit("upsert", { ...activeRequest,
    first_byte_ms: 200, received_bytes: 12,
    last_output_at: new Date(page.now + 4000).toISOString(),
  });
  assert.equal(value("首字耗时"), "0.2 秒");
  assert.equal(value("已接收字节"), "12 B");
  assert.equal(value("已用时间"), "6.0 秒");
  assert.equal(value("最近输出"), "1.0 秒前");
  assert.equal(value("实时传输速度"), "12.0 B/s");
  page.eventSources[0].emit("upsert", { ...activeRequest,
    first_byte_ms: 200, received_bytes: 12345,
    last_output_at: new Date(page.now).toISOString(),
  });
  assert.equal(value("已接收字节"), "12.3 KB");
  assert.equal(value("实时传输速度"), "12.3 KB/s");

  page.advance(1000);
  page.runCountdown();
  assert.equal(value("实时传输速度"), "0.0 B/s");
});

test("active rows use elapsed and output-age thresholds with red taking precedence", async () => {
  const page = fixture();
  const start = page.now - 5000;
  const item = { ...recordedRequest, id: "elapsed", status: "running", received_bytes: 0,
    last_output_at: null, started_at: new Date(start).toISOString() };
  page.setActiveRequests({ as_of: new Date(page.now).toISOString(), requests: [item] });
  page.showPage("overview");
  await settle();
  function tickTo(elapsedMs) {
    page.advance(start + elapsedMs - page.now);
    page.runCountdown();
  }
  function output() {
    item.received_bytes += 100;
    page.eventSources[0].emit("upsert", { ...item, last_output_at: new Date(page.now).toISOString() });
  }
  function check(level, hint) {
    const row = nodes(page.overview).find(node => node.tagName === "tr" && requestButtons(node)[0]?.dataset.requestId === item.id);
    const cell = row.children.find(cell => cell["data-label"] === "已用时间");
    const seconds = `${((page.now - start) / 1000).toFixed(1)} 秒`;
    assert.equal(row["data-stall"], level, seconds);
    assert.equal(cell.textContent, seconds);
    assert.equal(cell.title, hint ?? seconds);
    assert.equal(cell["aria-label"], hint ? `已用时间 ${seconds}，${hint}` : undefined);
  }
  check();
  tickTo(5100);
  check("warning", "已超过 5 秒未收到输出");
  tickTo(10000);
  check("warning", "已超过 5 秒未收到输出");
  tickTo(10100);
  check("critical", "已超过 10 秒未收到输出");
  output();
  check();

  tickTo(30000);
  output();
  check();
  tickTo(30100);
  check("warning", "已用时间超过 30 秒");
  tickTo(40000);
  check("warning", "已用时间超过 30 秒");
  tickTo(40100);
  check("critical", "已超过 10 秒未收到输出");
  output();
  check("warning", "已用时间超过 30 秒");

  tickTo(60000);
  output();
  check("warning", "已用时间超过 30 秒");
  tickTo(60100);
  check("critical", "已用时间超过 60 秒");
  tickTo(66000);
  check("critical", "已用时间超过 60 秒");
  output();
  check("critical", "已用时间超过 60 秒");
});

test("active request speed baselines snapshots and counts only recent byte deltas", async () => {
  const activeRequest = { ...recordedRequest, id: "rate-window", status: "running", finished_at: null,
    duration_ms: null, received_bytes: 6000 };
  const page = fixture();
  page.setActiveRequests({ as_of: "2026-12-11T12:30:00.000000Z", requests: [activeRequest] });
  page.showPage("overview");
  await settle();
  const speed = () => {
    const table = nodes(page.overview).find((node) => node["aria-label"] === "正在处理的请求列表");
    const row = nodes(table).find((node) => node.tagName === "tr" && requestButtons(node)[0]?.dataset.requestId === activeRequest.id);
    return row.children.find((cell) => cell["data-label"] === "实时传输速度")?.textContent;
  };
  const source = page.eventSources[0];
  assert.equal(speed(), "0.0 B/s");

  source.emit("upsert", { ...activeRequest, received_bytes: 6000 });
  assert.equal(speed(), "0.0 B/s");
  source.emit("upsert", { ...activeRequest, received_bytes: 6100 });
  assert.equal(speed(), "100.0 B/s");

  source.emit("snapshot", { as_of: "2026-12-11T12:30:00.000000Z",
    requests: [{ ...activeRequest, received_bytes: 9500 }] });
  assert.equal(speed(), "0.0 B/s");
  source.emit("upsert", { ...activeRequest, received_bytes: 9550 });
  assert.equal(speed(), "50.0 B/s");

  page.advance(1000);
  page.runCountdown();
  assert.equal(speed(), "0.0 B/s");
});

test("active request HTTP fallback samples byte deltas after SSE disconnect", async () => {
  const activeRequest = { ...recordedRequest, id: "rate-fallback", status: "running", finished_at: null,
    duration_ms: null, received_bytes: 400 };
  const page = fixture();
  page.setActiveRequests({ as_of: "2026-12-11T12:30:00.000000Z", requests: [activeRequest] });
  page.showPage("overview");
  await settle();
  page.setActiveRequests({ as_of: "2026-12-11T12:30:01.000000Z",
    requests: [{ ...activeRequest, received_bytes: 460 }] });
  page.eventSources[0].fail();
  await settle();

  const table = nodes(page.overview).find((node) => node["aria-label"] === "正在处理的请求列表");
  const row = nodes(table).find((node) => node.tagName === "tr" && requestButtons(node)[0]?.dataset.requestId === activeRequest.id);
  assert.equal(row.children.find((cell) => cell["data-label"] === "实时传输速度")?.textContent, "60.0 B/s");
});

test("active request SSE applies removals, falls back during reconnect, and closes off the overview", async () => {
  const page = fixture();
  page.showPage("overview");
  await settle();
  const source = page.eventSources[0];
  source.emit("upsert", { ...recordedRequest, id: "live-request", status: "running", finished_at: null,
    duration_ms: null, received_bytes: 3 });
  assert.deepEqual(requestButtons(page.overview).map((item) => item.dataset.requestId), ["live-request"]);
  source.emit("remove", { id: "live-request" });
  assert.deepEqual(requestButtons(page.overview), []);

  source.fail();
  await settle();
  assert.equal(page.activeRequested.at(-1).url.pathname, "/api/codex/active-requests");
  assert.equal(page.intervals.size, 1);
  source.onopen?.();
  assert.equal(page.activeRequested.at(-1).url.searchParams.get("scope"), "current");
  for (const data of [{}, { as_of: liveOverview.as_of, requests: [], partial: true },
    { as_of: liveOverview.as_of, requests: [{ status: "running", started_at: liveOverview.as_of, received_bytes: 0 }] }]) {
    source.emit("snapshot", data);
    assert.equal(page.intervals.size, 1);
  }
  source.emit("snapshot", { as_of: liveOverview.as_of, requests: [] });
  assert.equal(page.intervals.size, 0);
  page.showPage("requests");
  assert.equal(source.closed, true);
});

test("active requests keep oldest-first order in snapshots and after SSE updates", async () => {
  const live = (id, started_at) => ({ ...recordedRequest, id, started_at, status: "running",
    finished_at: null, duration_ms: null, received_bytes: 0 });
  const page = fixture();
  page.setActiveRequests({ as_of: "2026-12-11T12:03:00.000000Z", requests: [
    live("newest", "2026-12-11T12:02:00.000000Z"),
    live("tie-b", "2026-12-11T12:01:00.000000Z"),
    live("oldest", "2026-12-11T12:00:00.000000Z"),
    live("a-late", "2026-12-11T12:00:00.000002Z"),
    live("z-early", "2026-12-11T12:00:00.000001Z"),
    live("tie-a", "2026-12-11T12:01:00.000000Z"),
  ] });
  page.showPage("overview");
  await settle();
  const orderedIds = () => requestButtons(page.overview).map((button) => button.dataset.requestId);
  assert.deepEqual(orderedIds(), ["oldest", "z-early", "a-late", "tie-a", "tie-b", "newest"]);

  page.eventSources[0].emit("upsert", live("later", "2026-12-11T12:03:00.000000Z"));
  assert.deepEqual(orderedIds(), ["oldest", "z-early", "a-late", "tie-a", "tie-b", "newest", "later"]);
  page.eventSources[0].emit("upsert", { ...live("oldest", "2026-12-11T12:00:00.000000Z"), received_bytes: 99 });
  assert.deepEqual(orderedIds(), ["oldest", "z-early", "a-late", "tie-a", "tie-b", "newest", "later"]);
});

test("request details preserve zero and distinguish missing usage, cancellation, and historical data", async () => {
  const { model, protocol, node, station_id, station_name, group_id, group_name, started_at, finished_at, duration_ms } = recordedRequest;
  const base = { model, protocol, node, station_id, station_name, group_id, group_name, started_at, finished_at, duration_ms, reasoning_effort_recorded: true };
  const noRoute = { station_id: null, station_name: null, group_id: 0, group_name: "" };
  const page = fixture([
    { ...base, id: "partial", protocol: "chat_completions", status: "success", output_tokens: 0, output_tps: 0, cost_amount: "0.00",
      upstream_request: { id: "client:sample-193", source: "X-Oneapi-Request-Id", id_status: "protocol", forwarding: "forwarded", http_status: 200 } },
    { ...base, id: "lost", status: "interrupted", finished_at: null, duration_ms: null, error: "实际结束时间未知。" },
    { ...base, id: "early-cancel", protocol: "chat_completions", status: "disconnected", error: "客户端在上游响应前断开。" },
    { ...base, id: "late-cancel", status: "disconnected", first_byte_at: recordedRequest.first_byte_at, first_byte_ms: 200 },
    { ...base, ...noRoute, id: "unmatched", status: "error", error: "未配置模型。" },
    { ...base, ...noRoute, id: "running", status: "running", finished_at: null, duration_ms: null },
    { ...base, id: "zero-duration", status: "success", duration_ms: 0, output_tokens: 0, output_tps: null },
    { ...base, id: "old-station", status: "success", protocol: null, node: null, reasoning_effort_recorded: false },
    { ...oldFailure, started_at, finished_at },
    { ...base, ...noRoute, id: "old-unmatched", status: "error", protocol: null, node: null, reasoning_effort_recorded: false },
  ]);
  page.showPage("requests");
  await settle();
  const show = (id) => {
    if (page.dialog.open) click(page.dialog, "关闭");
    requestButtons(page.list).find((button) => button.dataset.requestId === id).click();
    return requestDetails(page.dialog);
  };

  const partial = show("partial");
  assert.equal(partial["协议"], "Chat Completions");
  assert.equal(partial["输入 Token"], "上游未返回");
  assert.equal(partial["总 Token"], "上游未返回");
  assert.equal(partial["缓存命中 Token"], "上游未返回");
  assert.equal(partial["输出 Token"], "0");
  assert.equal(partial["缓存率"], "—");
  assert.equal(partial["输出速度"], "0 Token/秒");
  assert.equal(partial["估算费用"], "无法估算 · 上游未返回");
  assert.equal(partial["上游请求编号"], "client:sample-193");
  assert.equal(partial["编号来源"], "X-Oneapi-Request-Id");
  assert.equal(partial["编号状态"], "协议编号");
  assert.equal(partial["上游转发"], "已转发");
  assert.equal(partial["上游 HTTP 状态"], "200");

  const disconnected = show("early-cancel");
  assert.equal(disconnected["协议"], "Chat Completions");
  assert.equal(disconnected["状态"], "客户端断开");
  assert.equal(disconnected["状态说明"], "客户端在上游响应前断开。");
  assert.equal(disconnected["首字时间"].textContent, "—");
  assert.equal(disconnected["首字耗时"], "—");
  assert.equal(disconnected["完整耗时"], "7.0 秒");
  assert.equal(disconnected["输出速度"], "—");
  assert.equal(disconnected["估算费用"], "无法估算 · 请求已取消，未收到此字段");
  assert.equal(show("late-cancel")["首字耗时"], "0.2 秒");

  const failure = show("unmatched");
  assert.equal(failure["状态"], "失败");
  assert.equal(failure["失败原因"], "未配置模型。");
  assert.equal(failure["请求时的站点"], "未匹配站点");
  assert.equal(failure["请求时的分组"], "未匹配分组");
  assert.equal(failure["输出 Token"], "未转发至上游");
  assert.equal(failure["估算费用"], "无法估算 · 未转发至上游");

  const lost = show("lost");
  assert.equal(lost["状态"], "服务中断");
  assert.equal(lost["状态说明"], "实际结束时间未知。");
  assert.equal(lost["完整耗时"], "—");
  assert.equal(lost["总 Token"], "服务中断，未记录此字段");
  const running = show("running");
  assert.equal(running["状态"], "处理中");
  assert.equal(running["估算费用"], "等待响应完成");
  assert.equal(running["请求时的站点"], "等待匹配站点");
  assert.equal(running["请求时的分组"], "等待匹配分组");
  assert.equal(running["结束时间"].textContent, "—");
  assert.equal(running["完整耗时"], "进行中");
  assert.equal(running["思考强度"], "未指定");
  assert.equal(running["总 Token"], "等待响应完成");

  const noElapsedTime = show("zero-duration");
  assert.equal(noElapsedTime["完整耗时"], "0.0 秒");
  assert.equal(noElapsedTime["输出速度"], "—");

  const oldStation = show("old-station");
  assert.equal(oldStation["请求时的站点"], station_name);
  assert.equal(oldStation["请求时的分组"], group_name);
  for (const label of ["协议", "处理节点", "输入 Token", "输出 Token", "总 Token", "缓存命中 Token"]) {
    assert.equal(oldStation[label], "历史记录未采集");
  }
  const oldGroup = show(oldFailure.id);
  assert.equal(oldGroup["请求时的站点"], "历史记录未采集");
  assert.equal(oldGroup["请求时的分组"], oldFailure.group_name);
  assert.equal(oldGroup["完整耗时"], "7.0 秒");
  assert.match(oldGroup["估算费用"], /^无法估算/);
  const oldUnmatched = show("old-unmatched");
  assert.equal(oldUnmatched["请求时的站点"], "历史记录未采集");
  assert.equal(oldUnmatched["请求时的分组"], "历史记录未采集");
});

test("only estimates appear regardless of bill availability or amount", async () => {
  const item = {
    ...recordedRequest, cost_amount: "0.99",
    billing: { source: "station_bill", status: "matched", amount: "0.77", currency: "USD",
      raw_amount: "385000", raw_unit: "quota", detail_id: "bill-row-7" },
  };
  const cases = [
    [item, "0.008 USD"],
    [{ ...item, id: "pending", billing: { status: "pending" } }, "0.008 USD"],
    [{ ...item, id: "missing", billing: null }, "0.008 USD"],
    [{ ...item, id: "zero", estimate: { amount: "0", currency: "USD" } }, "0 USD"],
    [{ ...item, id: "bill-only", estimate: null }, "无法估算 · 缺少计价依据"],
    [{ ...item, id: "missing-price", estimate: { reason: "official_price_missing" } }, "无法估算 · 缺少官方价"],
    [{ ...item, id: "missing-quote", estimate: { reason: "group_quote_missing" } }, "无法估算 · 缺少请求时的分组报价"],
    [{ ...item, id: "invalid", estimate: { reason: "cache_usage_invalid" } }, "无法估算 · 缓存用量异常"],
  ];
  const page = fixture(cases.map(([request]) => request));
  page.showPage("requests");
  await settle();
  for (const [request, expected] of cases) {
    requestButtons(page.list).find(button => button.dataset.requestId === request.id).click();
    assert.equal(requestDetails(page.dialog)["估算费用"], expected);
    assert.doesNotMatch(text(page.dialog), /账单|账面消费|上游回报|官方标准费用|0\.99|0\.77|385000|bill-row-7|偏差提示/);
    click(page.dialog, "关闭");
  }
});

test("request cache rate, omitted reasoning effort, partial routes, and time precision are explicit", async () => {
  const page = fixture([
    { ...recordedRequest, id: "cache-rate", cached_tokens: 75 },
    { ...recordedRequest, id: "unspecified", reasoning_effort: "", station_id: 2, station_name: "站点 A", group_id: 0, group_name: "" },
    { ...recordedRequest, id: "empty-input", input_tokens: 0, cached_tokens: 0 },
    { ...recordedRequest, id: "running-rate", status: "running", finished_at: null, duration_ms: null },
  ]);
  page.showPage("requests");
  await settle();
  const table = nodes(page.list).find((node) => node["aria-label"] === "中转请求列表");
  const row = (id) => nodes(table).find((node) => node.tagName === "tr" && requestButtons(node)[0]?.dataset.requestId === id);
  assert.match(text(row("cache-rate")), /25%/);
  assert.match(text(row("unspecified")), /未指定 站点 A \/ 分组未记录/);
  assert.match(text(row("empty-input")), /0\.2 秒 7\.0 秒 —/);
  assert.match(text(row("running-rate")), /进行中/);
  click(row("cache-rate"), "查看详情");
  assert.equal(requestDetails(page.dialog)["缓存率"], "25%");
  assert.equal(requestDetails(page.dialog)["思考强度"], "medium");
});

const chartMinutes = ["2026-12-11T06:24:00Z", "2026-12-11T06:25:00Z", "2026-12-11T06:26:00Z"];
const liveOverview = {
  as_of: "2026-12-11T06:26:27.123456789Z",
  rpm: 8, tpm: 16490, cache_rate: 0.3,
  output_tps: { samples: 3, average_tps: 20 }, duration: { samples: 2, average_ms: 7300 },
  trend: chartMinutes.map((minute, index) => ({ minute, rpm: index === 1 ? 4 : 0, tpm: index === 1 ? 23 : 0 })),
};

function setScope(root, label, value) {
  const input = nodes(root).find((node) => node["aria-label"] === label);
  input.value = value;
  input.dispatchEvent(new Event("change"));
}

function metricCard(root, label) {
  return nodes(root).find((node) => node.classList.contains("relay-overview-metric") && node.children[0].textContent === label);
}

async function openMetricAnalysis(page, label) {
  const card = metricCard(page.overview, label);
  assert.ok(card, `Expected overview metric ${label}`);
  card.click();
  await settle();
  return page.dialog.children[1].children[0];
}

test("overview countdown tracks refreshes, failures, navigation, and background recovery", async () => {
  const page = fixture();
  page.setOverview(liveOverview);
  page.showPage("overview");
  await settle();
  const updated = nodes(page.overview).find((node) => node.tagName === "p" && node.className === "field-note" && /最近更新/.test(node.textContent));
  assert.ok(updated);
  assert.match(updated.textContent, /15 秒/);
  assert.equal(page.timers.size, 2);

  page.advance(1000);
  page.runCountdown();
  assert.match(updated.textContent, /14 秒/);
  const overviewReads = () => page.requested.filter((item) => item.url.pathname === "/api/codex/overview/live").length;
  assert.equal(overviewReads(), 1, "the one second countdown does not fetch overview data");
  page.runTimer();
  await settle();
  assert.equal(overviewReads(), 2, "the overview fetch starts at 15 seconds");
  assert.match(updated.textContent, /15 秒/);

  page.setOverview(new Error("暂时不可用"));
  click(page.overview, "立即刷新");
  assert.equal(updated.textContent, "正在更新…");
  await settle();
  assert.match(updated.textContent, /自动重试 · 15 秒/);
  page.advance(15000);
  page.runTimer();
  await settle();
  assert.equal(overviewReads(), 4);
  assert.match(updated.textContent, /自动重试 · 15 秒/);

  page.setOverview(liveOverview);
  page.showPage("requests");
  assert.equal(updated.hidden, true);
  assert.deepEqual([...page.timers.values()].map((timer) => timer.delay), []);
  page.showPage("overview");
  await settle();
  assert.match(updated.textContent, /自动刷新 · 15 秒/);

  page.background();
  assert.equal(updated.hidden, true);
  assert.equal(page.timers.size, 0);
  const beforeForeground = overviewReads();
  page.foreground();
  await settle();
  assert.equal(overviewReads(), beforeForeground + 1);
  assert.match(updated.textContent, /15 秒/);
});

function chartPoint(root, index) {
  return nodes(root).find((node) => node.dataset.minute === chartMinutes[index]);
}

test("overview uses the current scope, disregards stale responses, and refreshes only while visible", async () => {
  const page = fixture();
  const activeRequest = { ...recordedRequest, status: "running", finished_at: null, duration_ms: null, received_bytes: 4 };
  page.setActiveRequests({ as_of: "2026-12-11T12:30:00Z", requests: [activeRequest] });
  let finishAll;
  const pendingAll = new Promise((resolve) => { finishAll = resolve; });
  page.setOverview(() => pendingAll);
  const overviewReads = () => page.requested.filter((item) => item.url.pathname === "/api/codex/overview/live");
  page.showPage("overview");
  const headings = nodes(page.overview).filter((node) => node.tagName === "h2").map((node) => node.textContent);
  assert.deepEqual(headings, ["实时状态", "正在请求", "时段统计"]);
  assert.equal(overviewReads()[0].url.searchParams.get("scope"), "current");
  page.background();
  page.setOverview(liveOverview);
  page.foreground();
  assert.equal(overviewReads()[0].signal.aborted, true);
  assert.equal(page.eventSources[0].closed, true);
  await settle();
  assert.equal(overviewReads()[1].url.searchParams.get("scope"), "current");
  assert.equal(page.eventSources[1].url.searchParams.get("scope"), "current");
  assert.equal(page.eventSources[1].url.pathname, "/api/codex/active-requests/events");
  assert.equal(metricCard(page.overview, "当前并发").children[1].textContent, "1");
  assert.equal(metricCard(page.overview, "RPM").children[1].textContent, "8");
  assert.match(text(metricCard(page.overview, "TPM")), /TPM 16,490/);
  const activeTable = nodes(page.overview).find((node) => node["aria-label"] === "正在处理的请求列表");
  const modelCell = nodes(activeTable).find((node) => node.tagName === "td" && node.className === "relay-overview-model");
  assert.equal(modelCell["data-label"], "模型");
  assert.equal(modelCell.title, `${recordedRequest.model} · 处理节点 · relay-1`);
  finishAll({ ...liveOverview, total: 99, requests: [knownFailure] });
  await settle();
  assert.equal(metricCard(page.overview, "RPM").children[1].textContent, "8", "late all-node data does not replace current-node data");
  assert.deepEqual(requestButtons(page.overview).map((trigger) => trigger.dataset.requestId), [activeRequest.id]);

  page.eventSources[1].emit("remove", { id: activeRequest.id });
  page.setOverview({ ...liveOverview, active: 0, tpm: 0 });
  page.runTimer();
  await settle();
  assert.equal(metricCard(page.overview, "当前并发").children[1].textContent, "0");
  assert.match(text(metricCard(page.overview, "TPM")), /TPM 0/);
  page.background();
  const beforeForeground = overviewReads().length;
  page.foreground();
  await settle();
  assert.equal(overviewReads().length, beforeForeground + 1);
  page.showPage("requests");
  await settle();
  assert.equal(page.requested.at(-1).url.pathname, "/api/codex/requests");
  assert.equal(page.timers.size, 0);
});

function cacheMetrics(overrides = {}) {
  return { requests: 2, cache_samples: 2, cache_rate: 0.2, input_tokens: 400, cached_tokens: 80,
    input_missing: 0, cache_missing: 1, cache_assumed_zero: 1, invalid_usage: 0, cache_exceeds_input: 0, ...overrides };
}

function cacheCombination(index, overrides = {}) {
  return { model: index === 2 ? "gpt-5-mini" : "gpt-5", station_id: index === 1 ? 3 : 2,
    station_name: index === 1 ? "请求时的南站" : "请求时的北站", group_id: index === 1 ? 30 : 20,
    group_name: index === 1 ? "请求时的优先组" : "请求时的标准组", ...cacheMetrics({ requests: 12 - index, cache_rate: 0.9 - index * 0.1 }), ...overrides };
}

const liveCache = {
  as_of: liveOverview.as_of,
  from: "2026-12-11T06:11:27.123456Z",
  summary: cacheMetrics(),
  trend: chartMinutes.map((minute, index) => ({ minute, ...cacheMetrics({ requests: index + 1, cache_rate: index === 1 ? 0.2 : null }) })),
  combinations: [cacheCombination(0), cacheCombination(1, { invalid_usage: 2, cache_exceeds_input: 3 }), cacheCombination(2)],
  total: 12, page: 1, page_size: 3,
  models: ["gpt-5", "gpt-5-mini"],
  stations: [{ id: 2, name: "请求时的北站" }, { id: 3, name: "请求时的南站" }],
  groups: [{ id: 20, station_id: 2, name: "请求时的标准组" }, { id: 30, station_id: 3, name: "请求时的优先组" }],
};

test("cache metrics filter by model, channel, protocol and period while keeping the weighted summary", async () => {
  const page = fixture();
  page.setOverview(liveOverview);
  page.setCache(liveCache);
  page.showPage("overview");
  await settle();
  const cachePanel = await openMetricAnalysis(page, "缓存命中率");
  assert.match(text(cachePanel), /缓存命中率/);
  assert.match(text(cachePanel), /总体缓存命中率 20%.*输入 400 Token.*命中 80 Token.*2 \/ 2 笔可计算/);
  assert.match(text(cachePanel), /缓存命中缺报 1 笔，其中 1 笔按 0 计入/);
  assert.match(text(cachePanel), /输入缺报与缓存命中缺报计数可能重叠/);
  assert.match(text(cachePanel), /异常用量 2 笔 · 缓存命中超过输入 3 笔/);
  assert.doesNotMatch(text(cachePanel), /异常 5 笔/);
  const trendPoint = nodes(cachePanel).find((node) => node.dataset.minute === chartMinutes[1]);
  assert.match(trendPoint.title, /缓存命中缺报 1，其中 1 笔按 0 计入/);
  assert.equal(nodes(cachePanel).filter((node) => node.tagName === "tr" && node.children.some((child) => child.tagName === "td")).length, 3);
  assert.equal(page.cacheReads.at(-1).url.searchParams.get("minutes"), "15");
  assert.equal(page.cacheReads.at(-1).url.searchParams.get("scope"), "current");

  const filter = (key, value) => {
    const select = nodes(cachePanel).find((node) => node.dataset.cacheFilter === key);
    assert.ok(select, `Expected cache filter ${key}`);
    assert.ok(select.children.some((option) => option.value === value), `Expected cache option ${key}=${value}`);
    select.value = value;
    select.dispatchEvent(new Event("change"));
  };
  filter("model", "gpt-5");
  await settle();
  assert.equal(page.cacheReads.at(-1).url.searchParams.get("model"), "gpt-5");
  filter("station", "2");
  await settle();
  assert.equal(page.cacheReads.at(-1).url.searchParams.get("station_id"), "2");
  const group = nodes(cachePanel).find((node) => node.dataset.cacheFilter === "group");
  assert.deepEqual(group.children.map((option) => option.value), ["", "20"]);
  filter("group", "20");
  filter("protocol", "responses");
  await settle();
  assert.deepEqual(Object.fromEntries(["model", "station_id", "group_id", "protocol"].map((key) =>
    [key, page.cacheReads.at(-1).url.searchParams.get(key)])),
  { model: "gpt-5", station_id: "2", group_id: "20", protocol: "responses" });
  click(cachePanel, "5 分钟");
  await settle();
  assert.equal(page.cacheReads.at(-1).url.searchParams.get("minutes"), "5");
  assert.equal(page.cacheReads.at(-1).url.searchParams.get("page_size"), "3");
});

test("cache chart and combination rows open scoped paged dialogs and restore the overview", async () => {
  const page = fixture();
  const cacheRequest = { ...recordedRequest, id: "cache-missing", group_name: "长分组名".repeat(20), input_tokens: 177183, cached_tokens: null,
    input_tokens_status: "valid", cached_tokens_status: "missing" };
  const invalidCacheRequest = { ...recordedRequest, id: "cache-invalid", input_tokens: 10, cached_tokens: null,
    input_tokens_status: "valid", cached_tokens_status: "invalid" };
  page.setOverview(liveOverview);
  page.setCache(liveCache);
  page.setCacheRequests({ requests: [cacheRequest, invalidCacheRequest], total: 12, page: 1, page_size: 10 });
  page.showPage("overview");
  await settle();
  const cachePanel = await openMetricAnalysis(page, "缓存命中率");
  const point = nodes(cachePanel).find((node) => node.dataset.minute === chartMinutes[1]);
  assert.ok(point);
  point.focus();
  page.window.scrollTo(0, 540);
  point.click();
  await settle();
  const requestQuery = page.cacheReads.at(-1).url;
  assert.equal(requestQuery.pathname, "/api/codex/overview/cache/requests");
  assert.equal(requestQuery.searchParams.get("minute"), chartMinutes[1]);
  assert.equal(requestQuery.searchParams.get("as_of"), liveCache.as_of);
  assert.equal(requestQuery.searchParams.get("page_size"), "10");
  assert.match(text(page.dialog), /缓存命中缺报，按 0/);
  assert.match(text(page.dialog), /0%/);
  assert.ok(nodes(page.dialog).some((node) => node.tagName === "tr" && node.children[4]?.textContent === "—（异常）"));
  const route = nodes(page.dialog).find(node => node.className === "cache-route");
  assert.equal(route.children[1].title, cacheRequest.group_name);
  assert.match(text(page.dialog), /177,183/);
  click(page.dialog, "查看详情");
  page.runTimer();
  await settle();
  assert.equal(requestDetails(page.dialog)["请求时的分组"], cacheRequest.group_name);
  assert.equal(requestDetails(page.dialog)["请求 ID"], cacheRequest.id);
  click(page.dialog, "返回缓存明细");
  assert.match(text(page.dialog), /1–10 \/ 共 12 条/);
  const pageSize = nodes(page.dialog).find((node) => node.tagName === "select" && node["aria-label"] === "每页条数");
  pageSize.value = "20";
  pageSize.dispatchEvent(new Event("change"));
  await settle();
  assert.equal(page.cacheReads.at(-1).url.searchParams.get("page_size"), "20");
  click(page.dialog, "关闭");
  assert.equal(page.window.scrollY, 540);
  assert.equal(page.document.activeElement?.dataset.minute, point.dataset.minute);

  await openMetricAnalysis(page, "缓存命中率");
  const combination = nodes(cachePanel).find((node) => node.tagName === "tr" && node.role === "button");
  combination.focus();
  combination.click();
  await settle();
  const combinationQuery = page.cacheReads.at(-1).url;
  assert.equal(combinationQuery.pathname, "/api/codex/overview/cache/requests");
  assert.equal(combinationQuery.searchParams.get("model"), "gpt-5");
  assert.equal(combinationQuery.searchParams.get("station_id"), "2");
  assert.equal(combinationQuery.searchParams.get("group_id"), "20");
  click(page.dialog, "关闭");
  assert.equal(page.document.activeElement?.dataset.cacheCombination, combination.dataset.cacheCombination);

  await openMetricAnalysis(page, "缓存命中率");
  click(cachePanel, "查看全部组合");
  await settle();
  assert.equal(page.cacheReads.at(-1).url.pathname, "/api/codex/overview/cache");
  assert.equal(page.cacheReads.at(-1).url.searchParams.get("page_size"), "10");
  assert.match(text(page.dialog), /模型与渠道缓存表现/);
  click(page.dialog, "下一页");
  await settle();
  assert.equal(page.cacheReads.at(-1).url.searchParams.get("page"), "2");
  assert.match(text(page.dialog), /异常用量 2 笔 · 缓存命中超过输入 3 笔/);
  click(page.dialog, "关闭");
});

test("cache combination dialogs refresh their page, filters and size, then clamp to the last page", async () => {
  const page = fixture();
  let asOf = liveCache.as_of;
  let total = 42;
  page.setOverview(liveOverview);
  page.setCache((url) => {
    const pageSize = Number(url.searchParams.get("page_size")) || 3;
    const requestedPage = Number(url.searchParams.get("page")) || 1;
    return { ...liveCache, as_of: asOf, total, page: Math.min(requestedPage, Math.max(1, Math.ceil(total / pageSize))), page_size: pageSize };
  });
  page.showPage("overview");
  await settle();
  await openMetricAnalysis(page, "缓存命中率");
  const filter = async (key, value) => {
    const select = nodes(page.dialog).find((node) => node.dataset.cacheFilter === key);
    assert.ok(select, `Expected cache filter ${key}`);
    select.value = value;
    select.dispatchEvent(new Event("change"));
    await settle();
  };
  await filter("model", "gpt-5");
  await filter("station", "2");
  await filter("group", "20");
  await filter("protocol", "responses");
  click(page.dialog, "5 分钟");
  await settle();
  click(page.dialog, "查看全部组合");
  await settle();
  const size = nodes(page.dialog).find((node) => node.tagName === "select" && node["aria-label"] === "每页条数");
  size.value = "20";
  size.dispatchEvent(new Event("change"));
  await settle();
  click(page.dialog, "下一页");
  await settle();
  assert.match(text(page.dialog), /21–40 \/ 共 42 条/);

  asOf = "2026-12-11T06:26:42.123456Z";
  total = 12;
  page.setOverview({ ...liveOverview, as_of: asOf });
  page.runTimer();
  await settle();

  const refreshed = page.cacheReads.at(-1).url;
  assert.equal(refreshed.pathname, "/api/codex/overview/cache");
  assert.equal(refreshed.searchParams.get("view"), "combinations");
  assert.equal(refreshed.searchParams.get("as_of"), asOf);
  assert.equal(refreshed.searchParams.get("minutes"), "5");
  assert.equal(refreshed.searchParams.get("model"), "gpt-5");
  assert.equal(refreshed.searchParams.get("station_id"), "2");
  assert.equal(refreshed.searchParams.get("group_id"), "20");
  assert.equal(refreshed.searchParams.get("protocol"), "responses");
  assert.equal(refreshed.searchParams.get("page"), "2");
  assert.equal(refreshed.searchParams.get("page_size"), "20");
  assert.match(text(page.dialog), /1–12 \/ 共 12 条/);
  nodes(page.dialog).find(node => node.tagName === "tr" && node.role === "button").click();
  await settle();
  assert.equal(page.cacheReads.at(-1).url.searchParams.get("as_of"), asOf);
});

test("cache request dialogs refresh the current page and filters after the window rolls", async () => {
  const page = fixture();
  const request = { ...recordedRequest, input_tokens_status: "valid", cached_tokens_status: "valid" };
  let asOf = liveCache.as_of;
  let total = 42;
  page.setOverview(liveOverview);
  page.setCache((url) => ({ ...liveCache, as_of: asOf, total, page: Number(url.searchParams.get("page")) || 1 }));
  page.setCacheRequests((url) => {
    const pageSize = Number(url.searchParams.get("page_size")) || 10;
    const requestedPage = Number(url.searchParams.get("page")) || 1;
    return { requests: [request], total, page: Math.min(requestedPage, Math.max(1, Math.ceil(total / pageSize))), page_size: pageSize };
  });
  page.showPage("overview");
  await settle();
  const cachePanel = await openMetricAnalysis(page, "缓存命中率");
  nodes(cachePanel).find((node) => node.tagName === "tr" && node.role === "button").click();
  await settle();
  const size = nodes(page.dialog).find((node) => node.tagName === "select" && node["aria-label"] === "每页条数");
  size.value = "20";
  size.dispatchEvent(new Event("change"));
  await settle();
  click(page.dialog, "下一页");
  await settle();
  assert.match(text(page.dialog), /21–40 \/ 共 42 条/);

  asOf = "2026-12-11T06:26:42.123456Z";
  total = 12;
  page.setOverview({ ...liveOverview, as_of: asOf });
  page.runTimer();
  await settle();

  const refreshed = page.cacheReads.at(-1).url;
  assert.equal(refreshed.pathname, "/api/codex/overview/cache/requests");
  assert.equal(refreshed.searchParams.get("as_of"), asOf);
  assert.equal(refreshed.searchParams.get("model"), "gpt-5");
  assert.equal(refreshed.searchParams.get("station_id"), "2");
  assert.equal(refreshed.searchParams.get("group_id"), "20");
  assert.equal(refreshed.searchParams.get("page"), "2");
  assert.equal(refreshed.searchParams.get("page_size"), "20");
  assert.match(text(page.dialog), /1–12 \/ 共 12 条/);
});

test("trend minutes open from the keyboard and keep their scope, request order, scroll and focus", async () => {
  const page = fixture();
  const items = [20, 3, 0, null].map((tokens, i) => ({
    ...recordedRequest, protocol: i === 2 ? "chat_completions" : "responses", id: `minute-${i}`, total_tokens: tokens,
    started_at: "2026-12-11T06:24:59Z", finished_at: `2026-12-11T06:25:0${i + 1}Z`,
  }));
  page.setOverview(liveOverview);
  page.setMinute((url) => ({ requests: url.searchParams.get("metric") === "rpm" ? items.slice().reverse() : items }));
  page.showPage("overview");
  await settle();
  await settle();
  const trendPanel = await openMetricAnalysis(page, "TPM");
  const last = chartPoint(trendPanel, 2);
  const target = chartPoint(trendPanel, 1);
  last.focus();
  const key = new Event("keydown", { cancelable: true });
  key.key = "ArrowLeft";
  last.dispatchEvent(key);
  assert.equal(key.defaultPrevented, true);
  assert.equal(page.document.activeElement, target);
  assert.equal(target.tabIndex, 0);
  assert.equal(last.tabIndex, -1);
  assert.match(target["aria-label"], /23 Token/);
  assert.equal(target["aria-haspopup"], "dialog");
  const chartScroll = () => nodes(trendPanel).find((node) => node.className === "relay-trend-scroll");
  const minuteTable = () => nodes(page.dialog).find((node) => node.className?.split(/\s+/).includes("relay-overview-table"));
  const minuteBody = () => page.dialog.children[1];
  chartScroll().scrollLeft = 64;
  const savedChartScroll = chartScroll();
  page.window.scrollTo(0, 812);
  target.click();
  await settle();
  assert.deepEqual(Array.from(page.requested.at(-1).url.searchParams), [
    ["scope", "current"], ["minute", chartMinutes[1]], ["metric", "tpm"], ["as_of", liveOverview.as_of], ["page", "1"], ["page_size", "10"],
  ]);
  assert.match(text(page.dialog), /当前节点 · 共 4 笔成功请求 · 本页已知 23 Token · 1 笔用量未知/);
  assert.doesNotMatch(text(page.dialog), /当前明细为/);
  assert.deepEqual(requestButtons(page.dialog).map((trigger) => trigger.dataset.requestId), items.map((item) => item.id));
  assert.match(text(minuteTable()), /Chat Completions.*标准组 0 .*Responses.*标准组 未知/);
  assert.deepEqual(nodes(minuteTable()).filter((node) => node.tagName === "td").slice(0, 7).map((cell) => cell["data-label"]),
    ["完成时间", "模型", "协议", "请求时的站点", "请求时的分组", "总 Token", "操作"]);
  minuteBody().scrollTop = 90;
  requestButtons(page.dialog)[2].click();
  assert.equal(requestDetails(page.dialog)["总 Token"], "0");
  assert.equal(requestDetails(page.dialog)["协议"], "Chat Completions");
  click(page.dialog, "查看模型当前路由");
  page.returnFromRoute();
  await settle();
  assert.equal(requestDetails(page.dialog)["请求 ID"], items[2].id);
  click(page.dialog, "返回分钟明细");
  assert.equal(page.document.activeElement.dataset.requestId, items[2].id);
  assert.equal(minuteBody().scrollTop, 90);
  click(page.dialog, "关闭");
  assert.equal(page.document.activeElement, metricCard(page.overview, "TPM"));
  assert.equal(page.window.scrollY, 812);
  assert.equal(savedChartScroll.scrollLeft, 64);

  const rpmTrend = await openMetricAnalysis(page, "RPM");
  chartPoint(rpmTrend, 1).click();
  await settle();
  assert.deepEqual(requestButtons(page.dialog).map((trigger) => trigger.dataset.requestId), items.map((item) => item.id).reverse());
  requestButtons(page.dialog)[0].click();
  assert.equal(requestDetails(page.dialog)["总 Token"], "上游未返回");
  click(page.dialog, "关闭");
  assert.equal(page.document.activeElement, metricCard(page.overview, "RPM"));
});

test("minute lookup can be closed during loading, retried after errors, and opened at zero", async () => {
  const page = fixture();
  page.setOverview(liveOverview);
  page.showPage("overview");
  await settle();
  let finish;
  page.setMinute(() => new Promise((resolve) => { finish = resolve; }));
  const trendPanel = await openMetricAnalysis(page, "RPM");
  chartPoint(trendPanel, 0).click();
  const pending = page.requested.at(-1);
  assert.match(text(page.dialog), /正在读取分钟请求/);
  const insideDialogClick = new Event("click");
  Object.assign(insideDialogClick, { clientX: 200, clientY: 200 });
  page.dialog.dispatchEvent(insideDialogClick);
  assert.equal(page.dialog.open, true, "clicking inside the dialog keeps it open");
  const backdropClick = new Event("click");
  Object.assign(backdropClick, { clientX: 50, clientY: 50 });
  page.dialog.dispatchEvent(backdropClick);
  assert.equal(page.dialog.open, false, "clicking the backdrop closes the dialog");
  assert.ok(pending.signal.aborted);

  page.setMinute(new Error("暂时不可用"));
  const reopenedTrend = await openMetricAnalysis(page, "RPM");
  chartPoint(reopenedTrend, 2).click();
  await settle();
  finish({ requests: [recordedRequest] });
  await settle();
  assert.match(text(page.dialog), /读取分钟请求失败。 暂时不可用/);
  page.setMinute({ requests: [] });
  click(page.dialog, "重试");
  await settle();
  assert.equal(page.requested.at(-1).url.searchParams.get("minute"), chartMinutes[2]);
  assert.equal(page.requested.at(-1).url.searchParams.get("as_of"), liveOverview.as_of);
  assert.match(text(page.dialog), /这一分钟没有成功完成的请求/);
});

test("a minute keeps its chart snapshot when later refreshes roll it out of the trend", async () => {
  const page = fixture();
  const laterOverview = { ...liveOverview, as_of: "2026-12-11T06:27:12.123456780Z", rpm: 3, trend: [
    ...liveOverview.trend.slice(1), { minute: "2026-12-11T06:27:00Z", rpm: 3, tpm: 10 },
  ] };
  page.setOverview(liveOverview);
  page.setMinute({ requests: [recordedRequest] });
  page.showPage("overview");
  await settle();
  const trendPanel = await openMetricAnalysis(page, "RPM");
  const point = chartPoint(trendPanel, 0);
  point.click();
  await settle();
  assert.equal(page.requested.at(-1).url.searchParams.get("scope"), "current");
  assert.equal(page.requested.at(-1).url.searchParams.get("as_of"), liveOverview.as_of);
  click(page.dialog, "查看详情");

  page.setOverview(laterOverview);
  page.runTimer();
  await settle();
  assert.equal(metricCard(page.overview, "RPM").children[1].textContent, "3");
  assert.equal(requestDetails(page.dialog)["请求 ID"], recordedRequest.id);
  click(page.dialog, "关闭");
  assert.equal(page.document.activeElement, metricCard(page.overview, "RPM"));

  const restoredTrend = await openMetricAnalysis(page, "RPM");
  assert.equal(chartPoint(restoredTrend, 0), undefined);
  chartPoint(restoredTrend, 1).click();
  await settle();
  assert.equal(page.requested.at(-1).url.searchParams.get("as_of"), laterOverview.as_of);
});

test("a minute reports records committed after the chart fetched its counts", async () => {
  const page = fixture();
  page.setOverview(liveOverview);
  page.setMinute({ requests: [20, 3, 0, null, 7].map((totalTokens, i) => ({
    ...recordedRequest, id: `late-${i}`, total_tokens: totalTokens,
  })) });
  page.showPage("overview");
  await settle();
  const trendPanel = await openMetricAnalysis(page, "TPM");
  chartPoint(trendPanel, 1).click();
  await settle();
  assert.match(text(page.dialog), /图中为 4 笔成功请求，当前明细共 5 笔。部分记录可能在图表取数后才写入/);
  const lateRequest = requestButtons(page.dialog).at(-1);
  lateRequest.click();
  assert.equal(requestDetails(page.dialog)["总 Token"], "7");
  click(page.dialog, "返回分钟明细");
  assert.match(text(page.dialog), /共 5 笔成功请求/);
  assert.equal(page.document.activeElement.dataset.requestId, lateRequest.dataset.requestId);
});

const observedChannel = {
  station_id: 2, station_name: "请求时的北站", group_id: 20, group_name: "请求时的标准组",
  requests: 3, success: 1, failed: 1, canceled: 1, running: 0,
  success_rate: 0.5, avg_duration_ms: 7000, avg_first_byte_ms: 200, output_tps: 100 / 7,
  cache_rate: 0, cache_samples: 1,
};
const unmatchedChannel = {
  ...observedChannel, station_id: 0, station_name: "", group_id: 0, group_name: "",
  requests: 1, success: 0, failed: 0, running: 0, cache_samples: 0,
  success_rate: null, avg_duration_ms: null, avg_first_byte_ms: null, output_tps: null, cache_rate: null,
};
const historicalChannel = { ...unmatchedChannel, group_id: 21, group_name: "历史组" };
function channelPage(url, rows = channelStats.channels) {
  const q = url.searchParams;
  const size = Number(q.get("page_size"));
  const offset = (Number(q.get("page")) - 1) * size;
  const filtered = rows.filter(item => ["station_id", "group_id"].every(key => !q.has(key) || String(item[key]) === q.get(key)));
  return { from: "2026-12-11T12:00:00.000Z", to: "2026-12-11T12:30:00.000Z", snapshot: "scope",
    channels: filtered.slice(offset, offset + size).map(item => ({ ...item, snapshot: "row" })),
    options: rows, total: filtered.length, models: channelStats.models };
}
const channelStats = { channels: [observedChannel, unmatchedChannel, historicalChannel], models: ["gpt-5", "retired-model"] };

test("channel statistics paginate after applying station and group filters", async () => {
  const original = channelStats.channels;
  channelStats.channels = Array.from({ length: 53 }, (_, index) => ({
    ...observedChannel,
    station_id: 2,
    station_name: "请求时的北站",
    group_id: 100 + index,
    group_name: `渠道 ${String(index).padStart(2, "0")}`,
  }));
  try {
    const page = fixture([], url => channelPage(url));
    page.showPage("overview");
    await settle();
    click(page.overview, "查看渠道统计");
    await settle();
    const rows = () => nodes(page.channels).filter((node) => node.tagName === "tr" && node.children.some((cell) => cell.tagName === "td"));
    assert.equal(rows().length, 10);
    assert.match(text(page.channels), /1–10 \/ 共 53 条/);
    const pageSize = nodes(page.channels).find((node) => node.tagName === "select" && node["aria-label"] === "每页条数");
    pageSize.value = "50";
    pageSize.dispatchEvent(new Event("change"));
    await settle();
    assert.equal(rows().length, 50);
    assert.match(text(page.channels), /1–50 \/ 共 53 条/);
    click(page.channels, "下一页");
    await settle();
    assert.equal(rows().length, 3);
    assert.match(text(page.channels), /51–53 \/ 共 53 条/);
    channelFilter(page, "station_id", "2");
    await settle();
    assert.equal(rows().length, 50);
    assert.match(text(page.channels), /1–50 \/ 共 53 条/);
    assert.equal(page.storedPageSizes.get("relay-page-size:channels"), "50");
  } finally {
    channelStats.channels = original;
  }
});

function channelFilter(page, key, value) {
  const select = nodes(page.channels).find((node) => node.dataset.channelFilter === key);
  assert.ok(select, `Expected ${key} filter`);
  if (value !== undefined) {
    assert.ok(select.children.some((option) => option.value === value), `Expected ${key} option ${value}`);
    select.value = value;
    select.dispatchEvent(new Event("change"));
  }
  return select.value;
}

test("channel drilldown keeps the selected scope across pages and restores the list after details", async () => {
  const reads = [];
  const firstRequest = { ...knownFailure, started_at: "2026-12-11T12:00:02.456789Z" };
  const lastOnFirstPage = { ...knownFailure, id: "first-page-tail", started_at: "2026-12-11T12:00:01.123456Z" };
  const page = fixture([], ({ pathname, searchParams }) => {
    const params = Object.fromEntries(searchParams);
    reads.push([pathname, params]);
    if (pathname === "/api/codex/channel-stats") return channelPage({ searchParams });
    assert.equal(pathname, "/api/codex/channel-requests");
    return params.before_id ? { requests: [recordedRequest], has_more: false }
      : { requests: [firstRequest, lastOnFirstPage], has_more: true };
  });
  page.showPage("overview");
  await settle();
  assert.equal(page.timers.size, 2);
  click(page.overview, "查看渠道统计");
  await settle();
  assert.equal(page.timers.size, 0);
  const scope = { from: "2026-12-11T12:00:00.000Z", to: "2026-12-11T12:30:00.000Z" };
  const paging = { page: "1", page_size: "10" };
  assert.deepEqual(reads[0], ["/api/codex/channel-stats", { minutes: "30", ...paging }]);
  assert.match(text(page.channels), /仅统计已结束的 Responses 和 Chat Completions 请求。/);
  assert.match(text(page.channels), /请求数 成功 失败 用户取消 服务中断 成功率/);
  assert.match(text(page.channels), /请求时的北站 请求时的标准组 3 1 1 1 0 50% 7\.0 秒 0\.2 秒 14\.3 Token\/秒 0% 1 \/ 3 笔/);
  const channelTable = nodes(page.channels).find((node) => node.className?.split(/\s+/).includes("relay-overview-table"));
  assert.deepEqual(nodes(channelTable).filter((node) => node.tagName === "td").slice(0, 13).map((cell) => cell["data-label"]),
    ["站点", "分组", "请求数", "成功", "失败", "用户取消", "服务中断", "成功率", "成功请求平均耗时", "平均首字耗时", "平均输出速度", "缓存命中率", "操作"]);
  assert.match(text(page.channels), /未匹配站点 未匹配分组 1 0 0 1 0 — — — — — 0 \/ 1 笔/);
  assert.match(text(page.channels), /站点未记录 历史组/);

  channelFilter(page, "node", "current");
  channelFilter(page, "model", "retired-model");
  channelFilter(page, "protocol", "responses");
  page.advance(60_000);
  await settle();
  const selectedScope = { ...scope, node: "current", model: "retired-model", protocol: "responses" };
  assert.deepEqual(reads.at(-1), ["/api/codex/channel-stats", { ...selectedScope, ...paging }]);
  channelFilter(page, "station_id", "2");
  channelFilter(page, "group_id", "20");
  await settle();
  assert.doesNotMatch(text(page.channels), /未匹配站点 未匹配分组 1/);
  channelFilter(page, "station_id", "0");
  assert.equal(channelFilter(page, "group_id"), "");
  channelFilter(page, "group_id", "0");
  await settle();
  const unmatched = nodes(page.channels).find((node) => node.tagName === "button" && node.textContent === "查看请求");
  unmatched.click();
  await settle();
  assert.deepEqual(reads.at(-1), ["/api/codex/channel-requests", { ...selectedScope, summary: "1", snapshot: "row", station_id: "0", group_id: "0" }]);
  click(page.channelRequests, "返回渠道统计");
  assert.equal(channelFilter(page, "station_id"), "0");
  assert.equal(channelFilter(page, "group_id"), "0");
  assert.equal(page.document.activeElement, unmatched);
  channelFilter(page, "station_id", "");
  channelFilter(page, "group_id", "");

  const table = (root) => nodes(root).find((node) => node.className?.split(/\s+/).includes("relay-overview-table"));
  await settle();
  const statsTable = table(page.channels);
  statsTable.scrollTop = 28;
  page.window.scrollTo(11, 450);
  const drilldown = click(page.channels, "查看请求");
  await settle();
  const scopedChannel = { ...selectedScope, summary: "1", snapshot: "row", station_id: "2", group_id: "20" };
  assert.deepEqual(reads.at(-1), ["/api/codex/channel-requests", scopedChannel]);
  assert.match(text(page.channelRequests), /请求时的北站.*请求时的标准组.*当前节点.*retired-model.*Responses.*最近 30 分钟/);
  const more = nodes(page.channelRequests).find((node) => node.tagName === "button" && node.textContent === "加载更多请求");
  more.focus();
  more.click();
  assert.equal(page.document.activeElement, page.document.body);
  await settle();
  assert.deepEqual(reads.at(-1), ["/api/codex/channel-requests", {
    ...scopedChannel, before_time: lastOnFirstPage.started_at, before_id: lastOnFirstPage.id,
  }]);
  assert.deepEqual(requestButtons(page.channelRequests).map((node) => node.dataset.requestId), [firstRequest.id, lastOnFirstPage.id, recordedRequest.id]);
  assert.match(text(page.channelRequests), /已显示 3 笔请求/);

  const detail = requestButtons(page.channelRequests).at(-1);
  assert.equal(page.document.activeElement, detail);
  page.window.scrollTo(5, 310);
  detail.click();
  assert.equal(requestDetails(page.dialog)["首字耗时"], "0.2 秒");
  click(page.dialog, "查看模型当前路由");
  page.returnFromRoute();
  assert.equal(requestDetails(page.dialog)["请求 ID"], recordedRequest.id);
  click(page.dialog, "关闭");
  assert.equal(page.document.activeElement, detail);
  assert.equal(page.window.scrollY, 310);
  assert.equal(table(page.channelRequests).scrollLeft, 0);
  detail.click();
  click(page.dialog, "返回渠道统计");
  assert.equal(page.dialog.open, false);
  assert.equal(page.nav.at(-1).page, "channels");
  assert.deepEqual([page.window.scrollX, page.window.scrollY, statsTable.scrollTop], [11, 450, 28]);
  assert.equal(page.document.activeElement, drilldown);
  assert.deepEqual(Object.fromEntries(["node", "model", "protocol", "minutes", "station_id", "group_id"].map((key) => [key, channelFilter(page, key)])),
    { node: "current", model: "retired-model", protocol: "responses", minutes: "30", station_id: "", group_id: "" });
  assert.equal(reads.filter(([path]) => path === "/api/codex/channel-stats").length, 10);
  click(page.channels, "返回中转概览");
  await settle();
  assert.equal(page.timers.size, 2);
  click(page.overview, "查看渠道统计");
  await settle();
  assert.deepEqual(reads.at(-1), ["/api/codex/channel-stats", { ...paging, node: "current", protocol: "responses", model: "retired-model", minutes: "30" }]);
  channelFilter(page, "minutes", "15");
  await settle();
  assert.deepEqual(reads.at(-1), ["/api/codex/channel-stats", { ...paging, node: "current", protocol: "responses", model: "retired-model", minutes: "15" }]);
});

test("channel statistics ignore superseded reads and a failed request page can be retried", async () => {
  let finishOldRead;
  let finishNextPage;
  let oldSignal;
  let detailsReads = 0;
  const page = fixture([], ({ pathname, searchParams }, { signal }) => {
    if (pathname === "/api/codex/channel-stats") {
      if (searchParams.get("protocol") === "responses") {
        oldSignal = signal;
        return new Promise((resolve) => { finishOldRead = resolve; });
      }
      return searchParams.get("protocol") === "chat_completions"
        ? channelPage({ searchParams }, [{ ...observedChannel, group_name: "最新筛选的渠道" }]) : channelPage({ searchParams });
    }
    detailsReads += 1;
    if (detailsReads === 1) throw new Error("数据库暂时不可用");
    if (detailsReads === 2) return { requests: [{ ...recordedRequest, protocol: "chat_completions" }], has_more: true };
    return new Promise((resolve) => { finishNextPage = resolve; });
  });
  click(page.overview, "查看渠道统计");
  await settle();
  channelFilter(page, "protocol", "responses");
  channelFilter(page, "protocol", "chat_completions");
  await settle();
  assert.equal(oldSignal.aborted, true);
  finishOldRead(channelStats);
  await settle();
  assert.match(text(page.channels), /最新筛选的渠道/);
  assert.doesNotMatch(text(page.channels), /请求时的标准组/);
  click(page.channels, "查看请求");
  await settle();
  assert.match(text(page.channelRequests), /数据库暂时不可用/);
  click(page.channelRequests, "重试");
  await settle();
  click(page.channelRequests, "查看详情");
  assert.equal(requestDetails(page.dialog)["协议"], "Chat Completions");
  click(page.dialog, "关闭");
  const nextPage = nodes(page.channelRequests).find((node) => node.tagName === "button" && node.textContent === "加载更多请求");
  const back = nodes(page.channelRequests).find((node) => node.tagName === "button" && node.textContent === "返回渠道统计");
  nextPage.focus();
  nextPage.click();
  back.focus();
  finishNextPage({ requests: [{ ...recordedRequest, id: "next-request", protocol: "chat_completions" }], has_more: false });
  await settle();
  assert.equal(requestButtons(page.channelRequests).length, 2);
  assert.equal(page.document.activeElement, back);
});

test("historical fee details disclose the price version and observed-date backfill basis", async () => {
  const item = { ...recordedRequest, price_backfill: { version: "sync-17", kind: "confirmed", at: "2026-12-17T03:00:00Z", observed_at: "2026-12-17T02:00:00Z", input: "8", output: "40" } };
  const page = fixture([item]);
  page.showPage("requests");
  await settle();
  click(page.list, "查看详情");
  const details = requestDetails(page.dialog);
  assert.equal(details["价格补算依据"], "历史补算 · 管理员确认价格");
  assert.equal(details["补算价格版本"], "sync-17");
  assert.match(details["补算单价"], /输入 \$8 \/ 输出 \$40/);
  assert.match(details["历史价格说明"], /未核实请求当日价格/);
});

test("foreground snapshots replace stale requests and closed streams cannot affect the new stream", async () => {
  const page = fixture();
  const live = id => ({ ...recordedRequest, id, status: "running", finished_at: null,
    duration_ms: null, received_bytes: 10 });
  const snapshot = id => ({ as_of: "2026-12-11T12:30:00Z", requests: [live(id)] });
  const ids = () => requestButtons(page.overview).map(button => button.dataset.requestId);
  page.setActiveRequests(snapshot("old"));
  page.showPage("overview");
  await settle();
  assert.deepEqual(ids(), ["old"]);
  for (let i = 0; i < 10; i++) {
    const previous = page.eventSources.at(-1);
    page.background();
    assert.equal(previous.closed, true);
    assert.equal(page.intervals.size, 0);
    const id = "current-" + i;
    page.setActiveRequests(snapshot(id));
    page.foreground();
    page.foreground();
    await settle();
    assert.equal(page.eventSources.length, i + 2);
    assert.deepEqual(ids(), [id]);
    previous.emit("snapshot", snapshot("old"));
    previous.emit("upsert", live("late"));
    previous.emit("remove", { id });
    assert.deepEqual(ids(), [id]);
    page.eventSources.at(-1).fail();
    previous.onopen?.();
    assert.equal(page.intervals.size, 1);
    await settle();
  }
  page.background();
});

test("request lists and details show estimates without exposing station billing", async () => {
  const billing = { provider: "newapi-generic-browser", status: "matched", amount: "0.770000", currency: "USD", quota: "385000", quota_per_unit: "500000" };
  const page = fixture([{ ...recordedRequest, billing }, { ...recordedRequest, id: "unpaid", billing: { ...billing, status: "conflict" } }]);
  page.showPage("requests");
  await settle();
  assert.match(text(page.list), /估算 0\.008 USD/);
  assert.doesNotMatch(text(page.list), /站点费用|0\.77|385000|记录冲突/);
  requestButtons(page.list).find(button => button.dataset.requestId === recordedRequest.id).click();
  assert.equal(requestDetails(page.dialog)["估算费用"], "0.008 USD");
  assert.doesNotMatch(text(page.dialog), /站点费用|0\.77|385000/);
});

test("service switching uses only configured entries and retires previous reads, rows and metrics", async () => {
  const a = "a".repeat(32), b = "b".repeat(32);
  const page = fixture([], undefined, { current: a, nodes: [
    { id: a, name: "A", url: "https://a.example" }, { id: b, name: "B", url: "https://b.example" },
  ] });
  const live = { ...recordedRequest, id: "previous", status: "running", received_bytes: 0 };
  page.setActiveRequests({ as_of: liveOverview.as_of, requests: [live] });
  page.setOverview(liveOverview);
  page.showPage("overview");
  await settle();
  const source = page.eventSources[0];
  setScope(page.overview, "服务节点", "https://untrusted.example");
  assert.equal(page.window.location.destination, undefined);
  page.setActiveRequests(() => new Promise(() => {}));
  source.fail();
  assert.equal(requestButtons(page.overview).length, 1);
  setScope(page.overview, "服务节点", b);
  assert.equal(source.closed, true);
  assert.equal(page.intervals.size, 0);
  assert.equal(page.activeRequested.at(-1).signal.aborted, true);
  assert.equal(page.window.location.destination, `https://b.example/service-node/${b}`);
  source.emit("snapshot", { as_of: liveOverview.as_of, requests: [live] });
  assert.equal(requestButtons(page.overview).length, 0);
  for (const metric of ["当前并发", "RPM", "TPM"]) assert.equal(metricCard(page.overview, metric).children[1].textContent, "—");
});

test("history and period scopes are independent from the local stream", async () => {
  const page = fixture();
  page.showPage("overview");
  await settle();
  assert.ok(!nodes(page.overview).some(node => node["aria-label"] === "服务节点"));
  const period = () => page.requested.filter(r => r.url.pathname.endsWith("/period")).at(-1).url;
  assert.equal(period().searchParams.get("scope"), "all");
  setScope(page.overview, "时段节点范围", "current");
  await settle();
  assert.equal(period().searchParams.get("scope"), "current");
  assert.equal(page.eventSources[0].closed, false);
  page.showPage("requests");
  await settle();
  assert.equal(page.requested.at(-1).url.searchParams.has("scope"), false);
  setScope(page.list, "历史节点范围", "current");
  await settle();
  assert.equal(page.requested.at(-1).url.searchParams.get("scope"), "current");
});

test("visible overview reads each summary once per round and loads analyses only on demand", async () => {
  const page = fixture();
  const round = ["/api/codex/overview/live?scope=current&minutes=5", "/api/codex/overview/period?scope=all&period=today&granularity=auto"];
  const paths = () => page.requested.map(({ url }) => url.pathname + url.search);
  page.showPage("overview");
  await settle();
  await page.controller.refreshRequests();
  assert.deepEqual(paths(), round);
  assert.equal(page.cacheReads.length, 0);
  assert.match(text(metricCard(page.overview, "缓存命中率")), /30%/);
  assert.match(text(metricCard(page.overview, "平均输出速度")), /20.*有效 3 笔/);
  assert.match(text(metricCard(page.overview, "平均完整耗时")), /7.3 秒.*有效 2 笔/);
  page.runTimer();
  await settle();
  assert.deepEqual(paths(), [...round, ...round]);
  assert.equal(page.cacheReads.length, 0);
  click(page.overview, "立即刷新");
  await settle();
  assert.deepEqual(paths().slice(4), round);
  assert.ok(page.requested.slice(4).every(read => read.refresh));
  await openMetricAnalysis(page, "平均完整耗时");
  assert.equal(paths().at(-1), "/api/codex/overview/latency?scope=current&kind=duration&minutes=5");
  click(page.dialog, "关闭");
  await openMetricAnalysis(page, "RPM");
  assert.equal(paths().at(-1), "/api/codex/overview/trend?scope=current");
  click(page.dialog, "关闭");
  await openMetricAnalysis(page, "TPM");
  assert.equal(paths().filter(path => path.includes("/trend?")).length, 1);
  click(page.dialog, "关闭");
  await openMetricAnalysis(page, "缓存命中率");
  assert.equal(page.cacheReads.length, 1);
  page.background();
  const count = page.reads;
  await page.controller.refreshRequests();
  assert.equal(page.reads, count);
  assert.equal(page.timers.size, 0);
  page.foreground();
  await settle();
  assert.equal(page.cacheReads.length, 2);
  click(page.dialog, "关闭");
  page.runTimer();
  await settle();
  assert.equal(page.cacheReads.length, 2);
  assert.deepEqual(paths().slice(count), [...round, ...round]);
});

test("period pages keep the selected bucket snapshot across polling and reload the dashboard on conflict", async () => {
  const page = fixture();
  const from = "2026-12-11T03:00:00Z", to = "2026-12-11T03:01:00.123456Z";
  const stats = snapshot => ({ from, to, requests: { total: 11, success: 0, error: 11, disconnected: 0, interrupted: 0, running: 0 },
    trend: [{ from, to, requests: 11, snapshot }] });
  page.setPeriod(stats("original"));
  page.setPeriodRequests({ snapshot: "original", total: 11, requests: Array.from({ length: 10 }, (_, n) => ({ ...knownFailure, id: `row-${n}` })) });
  page.showPage("overview");
  await settle();
  page.overview.querySelector(".relay-period-bar").click();
  await settle();
  assert.equal(page.requested.at(-1).url.searchParams.get("snapshot"), "original");
  assert.match(text(page.dialog), /gpt-5/);
  page.setPeriod(stats("newer"));
  page.runTimer();
  await settle();
  page.setPeriodRequests(Object.assign(new Error("历史数据已变化"), { status: 409, code: "history_changed" }));
  click(page.dialog, "下一页");
  const next = page.requested.at(-1).url.searchParams;
  assert.deepEqual([next.get("snapshot"), next.get("to"), next.get("page")], ["original", to, "2"]);
  await settle();
  assert.match(text(page.dialog), /记录已变化/);
  assert.doesNotMatch(text(page.dialog), /gpt-5|下一页|重试/);
  assert.equal(page.requested.at(-1).url.pathname, "/api/codex/overview/period");
  assert.equal(page.requested.at(-1).refresh, true);
});

test("late period conflict cannot replace a different dialog before the queued close event", async () => {
  const page = fixture();
  const from = "2026-12-11T03:00:00Z", to = liveOverview.as_of;
  page.setPeriod({ from, to, requests: { total: 1, success: 1, error: 0, disconnected: 0, interrupted: 0, running: 0 },
    trend: [{ from, to, requests: 1, snapshot: "old" }] });
  let reject;
  page.setPeriodRequests(() => new Promise((_, fail) => { reject = fail; }));
  page.showPage("overview");
  await settle();
  page.overview.querySelector(".relay-period-bar").click();
  // Native dialog.close() clears open synchronously but queues the close event.
  page.dialog.open = false;
  await openMetricAnalysis(page, "RPM");
  page.dialog.dispatchEvent(new Event("close"));
  const before = text(page.dialog);
  const reads = page.reads;
  reject(Object.assign(new Error("历史数据已变化"), { status: 409 }));
  await settle();
  assert.equal(page.reads, reads);
  assert.equal(text(page.dialog), before);
});

test("period drilldown pins bounds and rejects changed totals or same-size replacement pages", async () => {
  const page = fixture();
  const from = "2026-12-10T16:00:00Z", to = liveOverview.as_of;
  page.setPeriod({ from, to, requests: { total: 1, success: 1, error: 0, disconnected: 0, interrupted: 0, running: 0 },
    estimate_reasons: [{ code: "usage_missing", requests: 1, ratio: 1, snapshot: "coverage" }], trend: [{ from, to, requests: 1, snapshot: "trend" }] });
  page.showPage("overview");
  await settle();
  assert.match(text(page.overview), /时段更新/);
  for (const [selector, reason] of [["relay-period-reason", "usage_missing"], ["relay-period-bar", null]]) {
    page.setPeriodRequests(reason ? { requests: [], total: 0, snapshot: "coverage" } :
      { requests: [knownFailure], total: 1, snapshot: "other" });
    nodes(page.overview).find(node => node.classList?.contains(selector)).click();
    const { pathname, searchParams } = page.requested.at(-1).url;
    assert.equal(pathname, "/api/codex/overview/period/requests");
    await settle();
    assert.equal(searchParams.get("snapshot"), reason ? "coverage" : "trend");
    assert.deepEqual(["scope", "period", "from", "to", "reason"].map(key => searchParams.get(key)), ["all", "bucket", from, to, reason]);
    assert.match(text(page.dialog), /记录已变化/);
    assert.doesNotMatch(text(page.dialog), /gpt-5|查看详情/);
    click(page.dialog, "关闭");
  }
});

test("period drilldown does not request unpinned detail from an older server", async () => {
  const page = fixture();
  const from = "2026-12-11T03:00:00Z", to = liveOverview.as_of;
  page.setPeriod({ from, to, requests: { total: 1, success: 1, error: 0, disconnected: 0, interrupted: 0, running: 0 },
    trend: [{ from, to, requests: 1 }] });
  page.showPage("overview");
  await settle();
  page.overview.querySelector(".relay-period-bar").click();
  await settle();
  assert.ok(!page.requested.some(read => read.url.pathname.endsWith("/period/requests")));
  assert.match(text(page.dialog), /快照.*升级/);
});

test("request summaries pin pages, reject late results and fetch details only on demand", async () => {
  const page = fixture([]);
  let release;
  page.setResponse(({ searchParams: q }) => {
    if (q.has("id")) return knownFailure;
    if (q.has("snapshot")) return new Promise(resolve => { release = resolve; });
    return { requests: [{ ...knownFailure, error: undefined, summary: true }], total: 12, snapshot: "first" };
  });
  page.showPage("requests");
  await settle();
  assert.equal(page.requested.at(-1).url.searchParams.get("summary"), "1");
  click(page.list, "下一页");
  const second = page.requested.at(-1);
  assert.equal(second.url.searchParams.get("snapshot"), "first");
  click(page.list, "只看失败");
  assert.equal(second.signal.aborted, true);
  release({ requests: [], total: 0 });
  await settle();
  click(page.list, "查看详情");
  await settle();
  assert.equal(page.requested.at(-1).url.searchParams.get("id"), knownFailure.id);
  assert.match(text(page.dialog), /上游返回 HTTP 429/);
  click(page.dialog, "关闭");
  click(page.list, "刷新");
  assert.equal(page.requested.at(-1).refresh, true);
  assert.equal(page.requested.at(-1).url.searchParams.has("snapshot"), false);
});

test("channel pages keep server window and discard the drill on a conflict", async () => {
  const page = fixture([], ({ pathname, searchParams: q }) => {
    if (pathname.endsWith("stats")) return {
      from: "2026-12-11T10:00:00Z", to: "2026-12-11T10:30:00Z", snapshot: "window", total: 11,
      channels: [{ ...observedChannel, snapshot: "channel", estimates: [{ amount: "0", currency: "USD", requests: 1 }], unestimated_requests: 2 }],
      options: [observedChannel, unmatchedChannel], models: [],
    };
    if (q.has("before_id")) throw Object.assign(new Error("请刷新"), { status: 409 });
    return { requests: [knownFailure], has_more: true };
  });
  click(page.overview, "查看渠道统计");
  await settle();
  assert.equal(page.requested.at(-1).url.searchParams.get("minutes"), "30");
  assert.match(text(page.channels), /0 USD/);
  click(page.channels, "下一页");
  await settle();
  assert.equal(page.requested.at(-1).url.searchParams.get("snapshot"), "window");
  click(page.channels, "查看请求");
  await settle();
  assert.equal(page.requested.at(-1).url.searchParams.get("snapshot"), "channel");
  assert.equal(page.requested.at(-1).url.searchParams.get("to"), "2026-12-11T10:30:00Z");
  click(page.channelRequests, "加载更多请求");
  await settle();
  assert.equal(requestButtons(page.channelRequests).length, 0);
  assert.match(text(page.channelRequests), /请刷新/);
});

test("same-turn history reads reuse a completed list but not manual refresh", async () => {
  const page = fixture([knownFailure]);
  page.showPage("requests");
  await page.controller.refreshRequests();
  await page.controller.refreshRequests();
  assert.equal(page.reads, 1);
  click(page.list, "刷新");
  assert.equal(page.reads, 2);
  assert.equal(page.requested.at(-1).refresh, true);
  await page.controller.refreshRequests();
  assert.equal(page.reads, 2);
  await settle();
  await page.controller.refreshRequests();
  assert.equal(page.reads, 3);
});

test("隐藏时取消历史翻页，恢复时沿用原页和快照，迟到结果不覆盖新页", async () => {
  const page = fixture();
  let release;
  page.setResponse(({ searchParams: q }) => {
    if (!q.has("snapshot")) return { requests: [knownFailure], total: 11, snapshot: "fixed" };
    if (!release) return new Promise(resolve => { release = resolve; });
    return { requests: [knownFailure], total: 11, snapshot: "fixed" };
  });
  page.showPage("requests");
  await settle();
  click(page.list, "下一页");
  const pending = page.requested.at(-1);
  page.background();
  assert.equal(pending.signal.aborted, true);
  page.foreground();
  assert.equal(page.reads, 3);
  assert.equal(page.requested.at(-1).url.search, pending.url.search);
  release({ requests: [], total: 0 });
  await settle();
  assert.equal(requestButtons(page.list).length, 1);
});

test("渠道翻页和下钻被隐藏中止后沿用窗口和游标，已完成的读取不再请求", async () => {
  const held = [];
  const page = fixture([], ({ pathname, searchParams: q }) => {
    if (q.has("before_id") && held.length === 1 || q.get("page") === "2" && !held.length) {
      return new Promise(resolve => held.push(resolve));
    }
    if (pathname.endsWith("stats")) return {
      from: "2026-12-11T10:00:00Z", to: "2026-12-11T10:30:00Z", snapshot: "window", total: 11,
      channels: [{ ...observedChannel, snapshot: "channel" }], models: [],
    };
    return { requests: [{ ...knownFailure, id: q.has("before_id") ? "older" : "newer" }], has_more: !q.has("before_id") };
  });
  async function resume() {
    const pending = page.requested.at(-1);
    const before = page.reads;
    page.background();
    assert.equal(pending.signal.aborted, true);
    page.foreground();
    assert.equal(page.reads, before + 1);
    assert.equal(page.requested.at(-1).url.search, pending.url.search);
    held.at(-1)({});
    await settle();
    page.background();
    page.foreground();
    assert.equal(page.reads, before + 1);
  }
  click(page.overview, "查看渠道统计");
  await settle();
  click(page.channels, "下一页");
  await resume();
  click(page.channels, "查看请求");
  await settle();
  click(page.channelRequests, "加载更多请求");
  await resume();
  assert.equal(requestButtons(page.channelRequests).length, 2);
});
