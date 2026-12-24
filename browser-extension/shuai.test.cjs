"use strict";

const assert = require("node:assert/strict");
const { createHash, webcrypto } = require("node:crypto");
const { readFileSync } = require("node:fs");
const { test } = require("node:test");
const { runInNewContext } = require("node:vm");

const source = readFileSync(require.resolve("./shuai.js"), "utf8");
const origin = "https://api.shuaiapi.com";
const groupID = "GPT-Fixed";
const name = "model-check-0123456789abcdef01234567";
const account = "browser:shuai:" + createHash("sha256").update("42").digest("hex");
const record = { id: 17, name, group: groupID, status: 1, expired_time: -1, unlimited_quota: true };

function harness(overrides = {}, withCache = false) {
  let listener;
  const calls = [];
  const debugLogs = [];
  const routes = {
    "POST /api/user/auth/refresh": { access_token: "mock-session-token", user: { id: 42 } },
    "GET /api/user/self": { id: 42 },
    "GET /api/user/self/groups": { [groupID]: { name: "Fixed Group", ratio: 0.75 } },
    "GET /api/user/self/coding": { user_id: 42, global_enabled: true, groups: [] },
    "GET /api/status": { system_name: "SHUAI API" },
    "GET /api/token/model-mapping/options": { models: ["gpt-6.2-astra"] },
    "GET /api/token/": { page: 1, page_size: 100, total: 0, items: [] },
    "POST /api/token/search": { page: 1, page_size: 100, total: 0, items: [] },
    "GET /api/token/17": record,
    "POST /api/token/17/key": { key: "mock-generated-key" },
    ...overrides,
  };
  const controller = withCache ? readFileSync(require.resolve("./request-control.js"), "utf8") : "";
  runInNewContext(controller + "\n" + source, {
    URL, Response, AbortController, DOMException, setTimeout, clearTimeout,
    chrome: { runtime: { id: "extension", onMessage: { addListener(fn) { listener = fn; } } } },
    relaygaugeDebugLog(entry) { debugLogs.push(entry); },
    location: { origin, pathname: "/keys" },
    localStorage: { getItem: () => "42" },
    navigator: { locks: { request: async (lock, _, callback) => {
      assert.equal(lock, "hlool-auth-refresh");
      return callback();
    } } },
    BroadcastChannel: class { addEventListener() {} },
    crypto: webcrypto, TextEncoder, URLSearchParams, AbortSignal,
    async fetch(url, init) {
      const parsed = new URL(url);
      const route = init.method + " " + parsed.pathname;
      const call = { route, query: parsed.searchParams, body: init.body ? JSON.parse(init.body) : undefined };
      calls.push(call);
      assert.equal(parsed.origin, origin);
      assert.equal(init.credentials, "same-origin");
      assert.equal(init.redirect, "error");
      if (!["POST /api/user/auth/refresh", "GET /api/status"].includes(route)) {
        assert.equal(init.headers.Authorization, "Bearer mock-session-token");
      }
      assert.ok(Object.hasOwn(routes, route), route);
      const data = typeof routes[route] === "function" ? await routes[route](call) : routes[route];
      if (data instanceof Response) return data;
      if (withCache) return Response.json({ success: true, data });
      return { status: 200, ok: true, json: async () => ({ success: true, data }) };
    },
  });
  const send = (message = {}) => new Promise(resolve => listener(
    { type: "relaygauge-site", origin, action: "list", ...message },
    { id: "extension" }, result => resolve(JSON.parse(JSON.stringify(result))),
  ));
  const prepare = (message = {}) => send({
    action: "prepare", account_id: account, official_account_id: "42",
    group_id: groupID, official_id: groupID, name, recovery_only: false, ...message,
  });
  return { send, prepare, calls, debugLogs };
}

test("records the HTTP status and failure when a successful response has invalid JSON", async () => {
  const app = harness({ "POST /api/user/auth/refresh": new Response("invalid JSON", { status: 200 }) });
  assert.equal((await app.send()).code, "site_api_unavailable");
  assert.deepEqual(
    app.debugLogs.map(({ path, status, result }) => ({ path, status, result })),
    [{ path: "/api/user/auth/refresh", status: 200, result: "site_api_unavailable" }],
  );
});

test("lists fixed groups, checks eligibility, reads all pages, and recognizes persisted legacy Key names", async () => {
  const blockedGroup = "GPT-Needs-Deposit";
  const modelQueries = [];
  const { send, calls } = harness({
    "GET /api/user/self/groups": {
      [groupID]: { name: "Fixed Group", ratio: 0.75 },
      [blockedGroup]: { name: "Needs Deposit", ratio: 1, require_deposit: true },
      "Image-Only": { name: "Image Only", ratio: 1 },
      "GPT-Nontext": { ratio: 1 },
      "auto:sequence": { ratio: 1 },
    },
    "GET /api/user/self/coding": {
      user_id: 42, global_enabled: true, deposit: { status: "none" },
      groups: [{ group_name: blockedGroup, restricted: false, eligibility_met: true, deposit_required: true }],
    },
    "GET /api/token/model-mapping/options": ({ query }) => {
      modelQueries.push(query.get("group"));
      return { models: [query.get("group") === groupID ? "gpt-6.2-astra" : "gpt-4o-realtime-preview"] };
    },
    "GET /api/token/": ({ query }) => {
      const page = Number(query.get("p"));
      const items = page === 1 ? Array.from({ length: 100 }, (_, idx) => ({
        ...record, id: idx + 100, group: "other", key: "unused-mock-value",
      })) : [{ ...record, key: "ignored-masked-value" }];
      return { page, page_size: 100, total: 101, items };
    },
  });
  assert.deepEqual(await send(), {
    ok: true, account_id: account, official_account_id: "42", station_name: "SHUAI API",
    groups: [{ id: groupID, official_id: groupID, name: "Fixed Group", multiplier: 0.75 },
      { id: "Image-Only", official_id: "Image-Only", name: "Image Only", multiplier: 1 },
      { id: "GPT-Nontext", official_id: "GPT-Nontext", name: "GPT-Nontext", multiplier: 1 }],
    keys: [{ id: "17", name, group_id: groupID, usable: true }],
    blocked_groups: [{ id: blockedGroup, name: "Needs Deposit", code: "group_prerequisite" }],
  });
  assert.deepEqual(modelQueries, []);
  assert.equal(calls.filter(call => call.route === "GET /api/token/").length, 2);
});

test("quote-only reads SHUAI group multipliers without reading Keys or settings", async () => {
  const { send, calls } = harness();
  const result = await send({ quote_only: true, batch: true });
  assert.equal(result.ok, true);
  assert.deepEqual(result.keys, []);
  assert.equal(result.groups.some(group => group.id === groupID && group.multiplier === 0.75), true);
  assert.equal(calls.some(call => call.route.includes("/api/token/") || call.route === "GET /api/status"), false);
});

test("internal refreshes re-read Key metadata without repeatedly fetching group options", async () => {
  const { send, calls } = harness();
  assert.equal((await send()).ok, true);
  assert.equal((await send({ refresh_groups: false })).ok, true);
  assert.equal(calls.filter(call => call.route === "GET /api/token/model-mapping/options").length, 0);
  assert.equal(calls.filter(call => call.route === "GET /api/token/").length, 2);
  assert.equal((await send()).ok, true);
  assert.equal(calls.filter(call => call.route === "GET /api/token/model-mapping/options").length, 0);
});

test("batch and interactive discovery ignore model options", async () => {
  const { send } = harness({ "GET /api/token/model-mapping/options": { models: ["gpt-5", " "] } });
  assert.deepEqual((await send()).groups.map(group => group.id), [groupID]);
  const batch = await send({ batch: true });
  assert.deepEqual(batch.groups.map(group => group.id), [groupID]);
  assert.deepEqual(batch.blocked_groups, []);
});

test("checks group, account, and existing key before revealing by official ID", async () => {
  const { prepare, calls } = harness();
  assert.deepEqual(await prepare({ key_id: "17" }), {
    ok: true, key: { id: "17", name, group_id: groupID, usable: true }, secret: "sk-mock-generated-key",
  });
  assert.equal(calls.some(call => call.route === "POST /api/token/"), false);
  const wrongAccount = harness();
  assert.deepEqual(await wrongAccount.prepare({ official_account_id: "41" }), { ok: false, code: "account_changed" });
  assert.equal(wrongAccount.calls.some(call => call.route.startsWith("GET /api/token/")), false);
  const wrongGroup = harness({ "GET /api/token/17": { ...record, group: "Wrong-Group" } });
  assert.deepEqual(await wrongGroup.prepare({ key_id: "17" }), { ok: false, code: "key_unusable" });
  assert.equal(wrongGroup.calls.some(call => call.route === "POST /api/token/17/key"), false);
});

test("creates a fixed generated key and uses the returned official ID", async () => {
  const { prepare, calls } = harness({ "POST /api/token/": { id: 17 } });
  assert.equal((await prepare()).secret, "sk-mock-generated-key");
  const creates = calls.filter(call => call.route === "POST /api/token/");
  assert.equal(creates.length, 1);
  assert.deepEqual(creates[0].body, {
    name, group: groupID, expired_time: -1, unlimited_quota: true, remain_quota: 0,
    allow_user_quota_query: false, allow_group_api: false, allow_group_switch: false,
    model_limits_enabled: false, cross_group_retry: false, switch_group_on_429: false,
  });
});

test("recovers after a timed out create through exact group and name matching", async () => {
  const { prepare, calls } = harness({
    "POST /api/token/": () => { throw new Error("mock request timeout"); },
    "POST /api/token/search": ({ body }) => {
      assert.deepEqual(body, { keyword: name, token: "" });
      return { page: 1, page_size: 100, total: 3, items: [
        record, { ...record, id: 20, group: "Other Group" }, { ...record, id: 21, name: name + "similar" },
      ] };
    },
  });
  assert.equal((await prepare()).key.id, "17");
  assert.equal(calls.filter(call => call.route === "POST /api/token/").length, 1);
});

test("recovery without a unique exact key never submits a create or reveals a key", async () => {
  for (const items of [[], [record, { ...record, id: 20 }]]) {
    const { prepare, calls } = harness({
      "POST /api/token/search": { page: 1, page_size: 100, total: items.length, items },
    });
    assert.deepEqual(await prepare({ recovery_only: true }), { ok: false, code: "create_uncertain" });
    assert.equal(calls.some(call => call.route === "POST /api/token/" || call.route === "POST /api/token/17/key"), false);
  }
});

test("batch Shuai checks eligibility independently of model options and preserves the full catalogue", async () => {
  const emptyGroups = ["Claude-Kiro 自营", "claude-限时活动", "国模-阿里云", "GPT-Empty"];
  const { send } = harness({
    "GET /api/user/self/groups": {
      [groupID]: { name: "Fixed Group" },
      Claude: { ratio: 1 },
      "Temporary": { ratio: 1 },
      ...Object.fromEntries(emptyGroups.map(id => [id, { ratio: 1 }])),
      Missing: { ratio: 1 },
      Malformed: { ratio: 1 },
      Mixed: { ratio: 1 },
      "Deposit-required": { ratio: 1, require_deposit: true },
      "Image-Only": { name: "Image Only", ratio: 0.5 },
      "auto:route": { ratio: 2 },
    },
    "GET /api/token/model-mapping/options": ({ query }) => {
      const id = query.get("group");
      if (id === "Temporary") throw new Error("fixture reports the model endpoint unavailable");
      if (id === "Missing") return {};
      if (emptyGroups.includes(id)) return { models: [] };
      const models = {
        Claude: ["claude-sonnet-4", "gpt-4o-realtime-preview"],
        Malformed: ["claude-sonnet-4", " "],
        Mixed: ["claude-sonnet-4", "openai/gpt-5"],
      };
      return { models: models[id] ?? ["gpt-5"] };
    },
  });

  const result = await send({ batch: true });
  assert.equal(result.catalog_complete, true);
  assert.deepEqual(result.groups.map(g => g.id),
    [groupID, "Claude", "Temporary", ...emptyGroups, "Missing", "Malformed", "Mixed", "Image-Only"]);
  assert.equal(result.groups[0].multiplier, null);
  assert.deepEqual(result.present_groups.map(group => group.id),
    [groupID, "Claude", "Temporary", ...emptyGroups, "Missing", "Malformed", "Mixed", "Deposit-required", "Image-Only", "auto:route"]);
  assert.deepEqual(result.blocked_groups, [
    { id: "Deposit-required", name: "Deposit-required", code: "group_prerequisite" },
  ]);
});

test("batch includes Claude and Gemini without querying model options", async () => {
  const { send, calls } = harness({
    "GET /api/user/self/groups": {
      [groupID]: { ratio: 1 },
      "Claude-A": { ratio: 1 },
      "Gemini-B": { ratio: 1 },
    },
    "GET /api/token/model-mapping/options": ({ query }) => query.get("group") === groupID
      ? { models: ["claude-sonnet-4", "openai/gpt-5"] }
      : new Response(null, { status: 401 }),
  });

  const result = await send({ batch: true });
  assert.equal(result.catalog_complete, true);
  assert.deepEqual(result.present_groups.map(group => group.id), [groupID, "Claude-A", "Gemini-B"]);
  assert.deepEqual(result.groups.map(group => group.id), [groupID, "Claude-A", "Gemini-B"]);
  assert.deepEqual(result.blocked_groups, []);
  assert.equal(calls.some(call => call.route.endsWith("/model-mapping/options")), false);
});

test("batch  stops the full catalogue when the account cannot be confirmed", async () => {
  const accountFailures = [
    [new Response(null, { status: 401 }), "login_required"],
    [{ id: 43 }, "account_changed"],
    [new Response(null, { status: 503 }), "site_api_unavailable"],
  ];
  for (const [accountFailure, code] of accountFailures) {
    let accountReads = 0;
    const { send, calls } = harness({
      "GET /api/user/self": () => { accountReads++; return accountFailure; },
    });

    assert.deepEqual(await send({ batch: true }), { ok: false, code });
    assert.equal(accountReads, 1);
    assert.equal(calls.some(call => call.route === "GET /api/token/"), false);
  }
});

test("interactive import reports login required on group directory 401", async () => {
  const { send, calls } = harness({
    "GET /api/user/self/groups": new Response(null, { status: 401 }),
  });

  assert.deepEqual(await send(), { ok: false, code: "login_required" });
  assert.equal(calls.filter(call => call.route === "GET /api/user/self").length, 1);
});

const retry = { recovery_only: true, retry_missing: true };
const pageOf = (...items) => ({ page: 1, page_size: 100, total: items.length, items });

test("missing key retry verifies the original name and fresh list even after a lost response", async () => {
  for (const timeout of [false, true]) {
    let created = false;
    const app = harness({
      "GET /api/token/": () => created ? pageOf(record) : pageOf(),
      "POST /api/token/": () => {
        created = true;
        if (timeout) throw new DOMException("timeout", "TimeoutError");
        return { id: 17 };
      },
    });
    assert.equal((await app.prepare(retry)).key.id, "17");
    assert.deepEqual(app.calls.filter(c => c.route.endsWith("/api/token/")).map(c => c.route),
      ["GET /api/token/", "POST /api/token/", "GET /api/token/"]);
    assert.equal(app.calls.find(c => c.route === "POST /api/token/").body.name, name);
  }
});

test("retry reuses the exact key and stops on conflicts or incomplete pages", async () => {
  for (const [page, code] of [
    [pageOf(record), undefined],
    [pageOf(record, { ...record, id: 18 }), "key_duplicate"],
    [pageOf({ ...record, status: 2 }), "key_unusable"],
    [pageOf({ ...record, name: name + "2" }), "key_exists"],
    [{ ...pageOf(), items: undefined }, "key_list_incomplete"],
    [{ ...pageOf(), total: 1 }, "key_list_incomplete"],
    [pageOf({ ...record, group: undefined }), "key_list_incomplete"],
  ]) {
    const app = harness({ "GET /api/token/": page });
    const result = await app.prepare(retry);
    assert.equal(result.code, code);
    if (!code) assert.equal(result.key.id, "17");
    assert.equal(app.calls.some(c => c.route === "POST /api/token/"), false);
    assert.equal(app.calls.some(c => c.route.endsWith("/17/key")), !code);
  }
});

test("retry reports rejections, missing confirmation and conflicting IDs without repeating writes", async () => {
  for (const [response, code] of [
    [new Response(null, { status: 403 }), "site_permission_denied"],
    [new Response(null, { status: 429 }), "site_rate_limited"],
    [new Response(null, { status: 401 }), "login_required"],
    [Response.json({ success: false }), "key_create_rejected"],
    [{ id: 18 }, "retry_uncertain"],
    [new Response(null, { status: 503 }), "retry_uncertain"],
  ]) {
    let reads = 0;
    const app = harness({
      "GET /api/token/": () => ++reads > 1 && response.id ? pageOf(record) : pageOf(),
      "POST /api/token/": response,
    });
    assert.equal((await app.prepare(retry)).code, code);
    assert.equal(app.calls.filter(c => c.route === "POST /api/token/").length, 1);
    assert.ok(!app.calls.some(c => c.route.endsWith("/17/key")));
  }
});

test("invalid retry and switched accounts never create a key", async () => {
  for (const invalid of [{ recovery_only: false }, { key_id: "17" }, { action: "list" }]) {
    const app = harness();
    assert.equal((await app.prepare({ ...retry, ...invalid })).code, "invalid_request");
    assert.equal(app.calls.length, 0);
  }
  let reads = 0;
  const app = harness({ "GET /api/user/self": () => ({ id: ++reads === 1 ? 42 : 43 }) });
  assert.equal((await app.prepare(retry)).code, "account_changed");
  assert.ok(!app.calls.some(c => c.route === "POST /api/token/"));
});

test("retry ignores an empty cached list and rechecks all pages before writing", async () => {
  const other = Array.from({ length: 100 }, (_, i) => ({ ...record, id: i + 100, group: "other" }));
  let reads = 0;
  const app = harness({
    "GET /api/token/": ({ query }) => {
      if (!reads++) return pageOf();
      const page = Number(query.get("p"));
      return { page, page_size: 100, total: 101, items: page === 1 ? other : [record] };
    },
  }, true);
  const operation_id = "same-operation";
  assert.deepEqual((await app.send({ operation_id })).keys, []);
  assert.equal((await app.prepare({ ...retry, operation_id })).key.id, "17");
  assert.equal(reads, 3);
  assert.ok(!app.calls.some(c => c.route === "POST /api/token/"));
});
