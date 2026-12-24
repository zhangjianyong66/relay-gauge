"use strict";

const assert = require("node:assert/strict");
const { createHash, webcrypto } = require("node:crypto");
const { readFileSync } = require("node:fs");
const { test } = require("node:test");
const { runInNewContext } = require("node:vm");

const source = readFileSync(require.resolve("./site.js"), "utf8");
const origin = "https://panel.example";
const zAPI = { origin: "https://api.zicc.cc", pathname: "/keys" };
const totkn = { origin: "https://totkn.com", pathname: "/keys" };
const standardCatalog = "GET /api/v1/channels/available";
const modelSquare = "GET /api/v1/model-square/catalog";
const name = "model-check-0123456789abcdef01234567";
const account = "browser:sub2api:" + createHash("sha256").update("42").digest("hex");
const record = { id: 17, user_id: 42, group_id: 8, name, status: "active", key: "mock_" + "a".repeat(64) };
const group = { id: 8, name: "Regular", platform: "openai", rate_multiplier: 1 };
const imageGroup = { ...group, id: 9, name: "GPT Image" };

function section(group, model) {
  return { platform: "openai", groups: [group], supported_models: [{ name: model, platform: "openai" }] };
}

function page(items, page = 1, total = items.length) {
  return { page, page_size: 100, total, pages: Math.max(1, Math.ceil(total / 100)), items };
}

function response(status, json = async () => ({ code: status })) {
  return () => ({ status, ok: status >= 200 && status < 300, json });
}

function harness(overrides = {}, location = { origin, pathname: "/keys" }) {
  let listener;
  const calls = [];
  const debugLogs = [];
  const window = {};
  window.top = window;
  const routes = {
    "GET /api/v1/auth/me": { id: 42 },
    "GET /api/v1/settings/public": { site_name: "Example", version: "0.2.28" },
    "GET /api/v1/groups/available": [group, imageGroup],
    "GET /api/v1/groups/rates": { 8: 0.75 },
    [standardCatalog]: [
      { platforms: [section(group, "gpt-5"), section(imageGroup, "gpt-image-1")] },
    ],
    "GET /api/v1/keys": page([]),
    "POST /api/v1/keys": record,
    "GET /api/v1/keys/17": record,
    ...overrides,
  };
  let token = "mock-session-token";
  runInNewContext(source, {
    chrome: { runtime: { id: "extension", onMessage: { addListener(fn) { listener = fn; } } } },
    relaygaugeDebugLog(entry) { debugLogs.push(entry); },
    window, location,
    localStorage: { getItem(key) { return key === "auth_token" ? token : null; } },
    crypto: webcrypto, TextEncoder, URLSearchParams, AbortSignal,
    async fetch(url, init) {
      const parsed = new URL(url);
      const route = init.method + " " + parsed.pathname;
      const call = {
        route, query: parsed.searchParams, idempotency: init.headers["Idempotency-Key"],
        body: init.body && JSON.parse(init.body),
      };
      calls.push(call);
      assert.equal(parsed.origin, location.origin);
      assert.equal(init.credentials, "same-origin");
      assert.equal(init.redirect, "error");
      if (parsed.pathname !== "/api/v1/settings/public") assert.equal(init.headers.Authorization, "Bearer mock-session-token");
      assert.ok(Object.hasOwn(routes, route), route);
      const data = typeof routes[route] === "function" ? await routes[route](call) : routes[route];
      if (typeof data?.json === "function") return data;
      return { status: 200, ok: true, json: async () => ({ code: 0, data }) };
    },
  });
  const send = (message = {}) => new Promise(resolve => listener(
    { type: "relaygauge-site", origin: location.origin, site_id: "sub2api", version: "v0.2.28", action: "list", ...message },
    { id: "extension" }, result => setImmediate(() => resolve(JSON.parse(JSON.stringify(result)))),
  ));
  const prepare = (message = {}) => send({
    action: "prepare", account_id: account, official_account_id: "42",
    group_id: "8", official_id: "8", name, recovery_only: false, ...message,
  });
  return { send, prepare, calls, debugLogs, switchAccount() { token = "new-session-token"; } };
}

test("records HTTP status once for early failures in Sub2API and Neko requests", async () => {
  const sub2api = harness({ "GET /api/v1/auth/me": response(429) });
  const status = await sub2api.send();
  assert.equal(status.code, "site_rate_limited");
  assert.deepEqual(
    sub2api.debugLogs.map(({ path, status, result }) => ({ path, status, result })),
    [{ path: "/api/v1/auth/me", status: 429, result: "site_rate_limited" }],
  );

  const neko = harness({
    "GET /api/v1/user/aff": response(401),
    "GET /api/v1/groups/available": response(401),
  }, { origin: "https://www.999555999.com", pathname: "/keys" });
  assert.equal((await neko.send({ site_id: "neko" })).code, "login_required");
  const logged = neko.debugLogs.filter(entry => entry.path === "/api/v1/user/aff");
  assert.equal(logged.length, 1);
  assert.equal(logged[0].status, 401);
  assert.equal(logged[0].result, "login_required");
});

test("lists eligible fixed groups, preserves legacy Key names, and exposes only metadata", async () => {
  const { send, calls } = harness({
    "GET /api/v1/keys": ({ query }) => Number(query.get("page")) === 1
      ? page(Array.from({ length: 100 }, (_, i) => ({ ...record, id: i + 100, group_id: null })), 1, 101)
      : page([record], 2, 101),
  });
  assert.deepEqual(await send(), {
    ok: true, account_id: account, official_account_id: "42", station_name: "Example",
    groups: [{ id: "8", official_id: "8", name: "Regular", multiplier: 0.75 }, { id: "9", official_id: "9", name: "GPT Image", multiplier: 1 }],
    keys: [{ id: "17", name, group_id: "8", usable: true }],
    blocked_groups: [],
  });
  assert.equal(calls.filter(({ route }) => route === "GET /api/v1/keys").length, 2);
  assert.equal(calls.some(({ route }) => route.startsWith("POST")), false);
});

test("quote-only reads Sub2API groups without reading Keys or settings", async () => {
  const { send, calls } = harness();
  const result = await send({ quote_only: true });
  assert.equal(result.ok, true);
  assert.deepEqual(result.keys, []);
  assert.equal(result.groups[0].multiplier, 0.75);
  assert.equal(calls.some(({ route }) => route.includes("/api/v1/keys") || route === "GET /api/v1/settings/public"), false);
});

test("quote-only reads Neko group quotes without reading Keys or settings", async () => {
  const { send, calls } = harness({
    "GET /api/v1/user/aff": { aff_code: "fixture", user_id: 42 },
    "GET /api/v1/groups/available": [group, imageGroup],
    "GET /api/v1/groups/rates": { 8: 0.75, 9: 1 },
  }, { origin: "https://www.999555999.com", pathname: "/keys" });
  const result = await send({ site_id: "neko", quote_only: true });
  assert.equal(result.ok, true);
  assert.deepEqual(result.keys, []);
  assert.deepEqual(result.groups.map(item => item.multiplier), [0.75, 1]);
  assert.equal(calls.some(({ route }) => route.includes("/api/v1/keys") || route === "GET /api/v1/settings/public"), false);
});

test("trims Sub2API group labels before checking eligibility in import and batch reads", async () => {
  const drawing = { ...imageGroup, id: 124, name: "\t  gpt-原生绘画 《0.15已张图》" };
  const { send } = harness({
    "GET /api/v1/groups/available": [drawing, { ...group, name: " Regular  GPT\t" }],
  });
  for (const batch of [false, true]) {
    const listed = await send({ batch });
    assert.deepEqual(listed.groups.map(g => [g.id, g.name]), [["124", drawing.name.trim()], ["8", "Regular  GPT"]]);
    assert.deepEqual(listed.blocked_groups, []);
    if (batch) {
      assert.equal(listed.catalog_complete, true);
      assert.deepEqual(listed.present_groups.map(g => g.id), ["124", "8"]);
    }
  }
});

test("uses the same-group name once to recover a timed out create from the complete key list", async () => {
  let attempted = false;
  const { prepare, calls } = harness({
    "POST /api/v1/keys": () => { attempted = true; throw new Error("request timeout"); },
    "GET /api/v1/keys": ({ query }) => {
      assert.equal(query.get("group_id"), "8");
      return page(attempted ? [record] : []);
    },
  });
  assert.deepEqual(await prepare(), {
    ok: true, key: { id: "17", name, group_id: "8", usable: true }, secret: record.key,
  });
  assert.deepEqual(calls.filter(({ route }) => route === "POST /api/v1/keys").map(
    ({ body, idempotency }) => ({ body, idempotency }),
  ), [{ body: { name, group_id: 8 }, idempotency: name }]);
});

test("stops after an ambiguous timeout or unreadable pagination", async () => {
  let attempted = false;
  const uncertain = harness({
    "POST /api/v1/keys": () => { attempted = true; throw new Error("request timeout"); },
    "GET /api/v1/keys": () => page(attempted ? [record, { ...record, id: 18, status: "disabled" }] : []),
  });
  assert.deepEqual(await uncertain.prepare(), { ok: false, code: "create_uncertain", stage: "prepare" });
  assert.deepEqual(await uncertain.prepare({ recovery_only: true }), { ok: false, code: "create_uncertain", stage: "prepare" });
  assert.equal(uncertain.calls.filter(({ route }) => route === "POST /api/v1/keys").length, 1);
  assert.equal(uncertain.calls.some(({ route }) => route === "GET /api/v1/keys/17"), false);

  const incomplete = harness({ "GET /api/v1/keys": page([record], 1, 101) });
  assert.deepEqual(await incomplete.prepare(), { ok: false, code: "site_incompatible", stage: "keys" });
  assert.equal(incomplete.calls.some(({ route }) => route.startsWith("POST")), false);

  const recovery = harness();
  assert.deepEqual(await recovery.prepare({ recovery_only: true }), { ok: false, code: "create_uncertain", stage: "prepare" });
  assert.equal(recovery.calls.some(({ route }) => route.startsWith("POST")), false);
});

test("recovery-only reveals a matching existing Key and never creates one", async () => {
  const recovery = harness({ "GET /api/v1/keys": page([record]) });
  assert.deepEqual(await recovery.prepare({ recovery_only: true }), {
    ok: true, key: { id: "17", name, group_id: "8", usable: true }, secret: record.key,
  });
  assert.equal(recovery.calls.some(({ route }) => route.startsWith("POST")), false);
});

test("blocks origin, account, group and key mismatches", async () => {
  const wrongContext = harness();
  assert.deepEqual(await wrongContext.send({ origin: "https://elsewhere.example" }), { ok: false, code: "invalid_request" });
  assert.equal(wrongContext.calls.length, 0);

  const wrongAccount = harness({ "GET /api/v1/auth/me": { id: 43 } });
  assert.deepEqual(await wrongAccount.prepare(), { ok: false, code: "account_changed", stage: "account" });
  const wrongGroup = harness({ "GET /api/v1/groups/available": [imageGroup], [standardCatalog]: [] });
  assert.deepEqual(await wrongGroup.prepare(), { ok: false, code: "group_unavailable", stage: "prepare" });
  const wrongKey = harness({ "GET /api/v1/keys/17": { ...record, user_id: 43 } });
  assert.deepEqual(await wrongKey.prepare({ key_id: "17" }), { ok: false, code: "account_changed", stage: "prepare" });
  const movedKey = harness({ "GET /api/v1/keys/17": { ...record, group_id: 9 } });
  assert.deepEqual(await movedKey.prepare({ key_id: "17" }), { ok: false, code: "key_unusable", stage: "prepare" });
  const changedSession = harness({ "GET /api/v1/keys/17": () => { changedSession.switchAccount(); return record; } });
  assert.deepEqual(await changedSession.prepare({ key_id: "17" }), { ok: false, code: "account_changed", stage: "prepare" });
  for (const h of [wrongContext, wrongAccount, wrongGroup, wrongKey, movedKey, changedSession]) {
    assert.equal(h.calls.some(({ route }) => route.startsWith("POST")), false);
  }
});

test("empty Sub2API catalogue allows fixed OpenAI groups to prepare and reuse their own Keys", async () => {
  const cheap = { ...group, id: 2, name: "gpt不降智", rate_multiplier: 0.01 };
  const expensive = { ...group, id: 11, name: "管理专属", rate_multiplier: 999999 };
  const other = { ...group, id: 12, platform: "anthropic" };
  for (const batch of [false, true]) {
    const existing = { ...record, group_id: 2 };
    const created = { ...record, id: 18, group_id: 11, key: "mock_" + "b".repeat(64) };
    const { send, prepare, calls } = harness({
      "GET /api/v1/groups/available": [cheap, expensive, imageGroup, other],
      "GET /api/v1/groups/rates": {},
      [standardCatalog]: [],
      "GET /api/v1/keys": ({ query }) => page(query.has("group_id") ? [] : [existing]),
      "GET /api/v1/keys/17": existing,
      "POST /api/v1/keys": created,
      "GET /api/v1/keys/18": created,
    }, { origin: "https://apikey.casa", pathname: "/keys" });
    const result = await send({ batch });
    assert.deepEqual(result.groups, [
      { id: "2", official_id: "2", name: cheap.name, multiplier: 0.01 },
      { id: "11", official_id: "11", name: expensive.name, multiplier: 999999 },
      { id: "9", official_id: "9", name: "GPT Image", multiplier: 1 },
    ]);
    assert.deepEqual(result.blocked_groups.map(g => g.id), []);
    if (batch) assert.deepEqual(result.present_groups.map(g => g.id), ["2", "11", "9", "12"]);
    assert.equal((await prepare({ batch, group_id: "2", official_id: "2", key_id: "17" })).secret, existing.key);
    assert.equal((await prepare({ batch, group_id: "11", official_id: "11" })).secret, created.key);
    for (const id of ["12"]) {
      assert.equal((await prepare({ batch, group_id: id, official_id: id })).code, "group_unavailable");
    }
    assert.deepEqual(calls.filter(c => c.route.startsWith("POST")).map(c => c.body), [{ name, group_id: 11 }]);
    assert.equal(calls.some(c => c.route === modelSquare), false);
  }
});

test("missing platform still permits fixed groups regardless of model directory availability", async () => {
  for (const catalog of [[], response(404), response(503), { malformed: true }]) {
    const { send, calls, prepare } = harness({
      "GET /api/v1/groups/available": [{ ...group, platform: undefined }],
      [standardCatalog]: catalog,
    });
    assert.deepEqual((await send()).groups.map(g => g.id), ["8"]);
    assert.equal((await prepare({ key_id: "17" })).secret, record.key);
    assert.equal(calls.some(c => c.route === standardCatalog), false);
  }
});

test("uses authenticated standard routes with absent, changed, or custom version metadata", async () => {
  for (const [version, settings] of [
    [undefined, { site_name: "No version" }],
    ["v0.2.28", { site_name: "Changed", version: "0.3.0" }],
    ["v2.0.0-custom.9", { site_name: "Custom", version: "v2.0.0-custom.9" }],
    [undefined, response(404)],
  ]) {
    const { send, prepare, calls } = harness({ "GET /api/v1/settings/public": settings });
    const result = await send({ version });
    assert.equal(result.ok, true);
    assert.equal(result.station_name, settings.site_name || "");
    assert.ok(calls[0]?.route === "GET /api/v1/auth/me");
    assert.equal((await prepare({ version, key_id: "17" })).key?.id, "17");
    assert.equal(calls.some(({ route }) => route === modelSquare), false);
  }
});

test("Z-API checks all seven OpenAI groups with dedicated keys without Model Square", async () => {
  const names = ["GPT-特惠", "GPT-Ultra Fast", "GPT生图", "OAI协议按次生图", "AD原生图", "按秒官渠视频", "混合视频模型"];
  const groups = names.map((name, index) => ({ ...group, name, id: 8 + index }));
  const { send, prepare, calls } = harness({
    "GET /api/v1/groups/available": groups,
    "GET /api/v1/keys": () => page([]),
    "POST /api/v1/keys": ({ body }) => ({ ...record, id: body.group_id + 100, group_id: body.group_id }),
    ...Object.fromEntries(groups.map(({ id }) => [`GET /api/v1/keys/${id + 100}`, { ...record, id: id + 100, group_id: id }])),
  }, zAPI);
  for (const batch of [false, true]) assert.deepEqual((await send({ batch })).groups.map(g => g.name), names);
  for (const { id } of groups) {
    const result = await prepare({ group_id: String(id), official_id: String(id) });
    assert.equal(result.secret, record.key);
  }
  assert.deepEqual(calls.filter(c => c.route.startsWith("POST")).map(c => c.body.group_id), groups.map(g => g.id));
  assert.equal(calls.some(c => [standardCatalog, modelSquare].includes(c.route)), false);
});

test("uses Totkn's authenticated personal groups for discovery, reuse, and creation", async () => {
  const personalGroup = {
    id: 8, name: "Regular", display_name: "GPT 文本", rate_multiplier: 1,
    models: ["gpt-6.2-astra"], model_protocols: { "gpt-6.2-astra": ["openai_responses"] },
  };
  const nonTextGroups = [
    { ...personalGroup, id: 9, name: "绘画", display_name: "Image" },
    { ...personalGroup, id: 10, display_name: "Images", model_protocols: { "gpt-6.2-astra": ["openai_images_generations"] } },
    { ...personalGroup, id: 11, display_name: "Wildcard", models: ["gpt-6*"], model_protocols: { "gpt-6*": ["openai_chat_completions"] } },
    { ...personalGroup, id: 12, display_name: "No evidence", model_protocols: {} },
  ];
  const personalKey = { ...record, scope: "personal", is_composite: false };
  const routes = {
    "GET /api/v1/groups/available": ({ query }) => {
      assert.equal(query.get("scope"), "personal");
      return [personalGroup, ...nonTextGroups];
    },
    "GET /api/v1/groups/rates": ({ query }) => {
      assert.equal(query.get("scope"), "personal");
      return { 8: 0.75 };
    },
    [standardCatalog]: response(404),
    "GET /api/v1/keys/17": personalKey,
  };
  const existing = harness({ ...routes, "GET /api/v1/keys": ({ query }) => {
    assert.equal(query.get("scope"), "personal");
    return page([personalKey]);
  } }, totkn);
  const listed = await existing.send();
  assert.deepEqual(listed.groups.map(g => g.id), ["8", "9", "10", "11", "12"]);
  assert.equal(listed.groups[0].name, "GPT 文本");
  assert.equal(listed.groups[0].multiplier, 0.75);
  assert.deepEqual(listed.blocked_groups, []);
  assert.equal(listed.keys[0].usable, true);
  assert.equal(JSON.stringify(listed).includes(personalKey.key), false);
  assert.equal((await existing.prepare({ key_id: "17" })).secret, personalKey.key);
  assert.equal(existing.calls.some(({ route }) => route.startsWith("POST")), false);

  const missing = harness({ ...routes, "POST /api/v1/keys": ({ body }) => {
    assert.deepEqual(body, { name, group_id: 8, scope: "personal", is_composite: false, billing_mode: "auto" });
    return personalKey;
  } }, totkn);
  assert.equal((await missing.prepare()).key.id, "17");
  assert.equal(missing.calls.filter(({ route }) => route === "POST /api/v1/keys").length, 1);

  const ineligible = harness(routes, totkn);
  assert.deepEqual(await ineligible.prepare({ group_id: "99", official_id: "99" }), {
    ok: false, code: "group_unavailable", stage: "prepare",
  });
  assert.equal(ineligible.calls.some(({ route }) => route.includes("/api/v1/keys")), false);

  const composite = harness({ ...routes, "GET /api/v1/keys/17": { ...personalKey, is_composite: true } }, totkn);
  assert.deepEqual(await composite.prepare({ key_id: "17" }), { ok: false, code: "key_unusable", stage: "prepare" });
});

test("Totkn does not continue to Keys without a readable group directory or current session", async () => {
  const groupsRoute = "GET /api/v1/groups/available";
  const missing = harness({ [groupsRoute]: {} }, totkn);
  assert.deepEqual(await missing.send(), { ok: false, code: "site_incompatible", stage: "groups" });

  const denied = harness({ "GET /api/v1/groups/available": response(403) }, totkn);
  assert.deepEqual(await denied.send(), { ok: false, code: "site_permission_denied", stage: "groups" });

  const challenged = harness({ "GET /api/v1/groups/available": () => ({
    ...response(404)(), headers: new Headers({ "cf-mitigated": "challenge" }),
  }) }, totkn);
  assert.deepEqual(await challenged.send(), { ok: false, code: "site_permission_denied", stage: "groups" });

  const changed = harness({ "GET /api/v1/groups/available": () => { changed.switchAccount(); return []; } }, totkn);
  assert.deepEqual(await changed.send(), { ok: false, code: "account_changed", stage: "groups" });
  for (const instance of [missing, denied, challenged, changed]) {
    assert.equal(instance.calls.some(({ route }) => route.includes("/api/v1/keys")), false);
  }
});

test("does not fall back after login, permission, rate limit, timeout, or transient failures", async () => {
  for (const [standard, code] of [
    [response(401), "login_required"],
    [response(403), "site_permission_denied"],
    [response(429), "site_rate_limited"],
    [response(200, async () => ({ code: 429 })), "site_rate_limited"],
    [response(504), "site_timeout"],
    [() => { throw Object.assign(new Error("sensitive detail"), { name: "TimeoutError" }); }, "site_timeout"],
    [response(503), "site_api_unavailable"],
    [response(200, async () => ({ code: 503 })), "site_api_unavailable"],
    [() => { throw new TypeError("sensitive detail"); }, "site_api_unavailable"],
  ]) {
    const { send, calls } = harness({ "GET /api/v1/groups/available": standard }, zAPI);
    assert.deepEqual(await send(), { ok: false, code, stage: "groups" });
    assert.equal(calls.some(({ route }) => route === modelSquare), false);
  }

  const changed = harness({ "GET /api/v1/groups/available": () => { changed.switchAccount(); return []; } }, zAPI);
  assert.deepEqual(await changed.send(), { ok: false, code: "account_changed", stage: "groups" });
  assert.equal(changed.calls.some(({ route }) => route === modelSquare), false);
});

test("cannot read private data before login", async () => {
  const loggedOut = harness({ "GET /api/v1/auth/me": response(401) }, zAPI);
  assert.deepEqual(await loggedOut.send(), { ok: false, code: "login_required", stage: "account" });
  assert.deepEqual(loggedOut.calls.map(({ route }) => route), ["GET /api/v1/auth/me"]);
  const groupsUnavailable = harness({ "GET /api/v1/groups/available": response(503) });
  assert.deepEqual(await groupsUnavailable.send(), { ok: false, code: "site_api_unavailable", stage: "groups" });
  const keysDenied = harness({ "GET /api/v1/keys": response(403) });
  assert.deepEqual(await keysDenied.prepare(), { ok: false, code: "site_permission_denied", stage: "keys" });
  assert.equal(keysDenied.calls.some(({ route }) => route.startsWith("POST")), false);
});

test("keeps the static Neko identity and custom key flow", async () => {
  const neko = { origin: "https://www.999555999.com", pathname: "/keys" };
  const secret = "sk-" + "a".repeat(64);
  const { send, calls } = harness({
    "GET /api/v1/user/aff": { aff_code: "mock-code", user_id: 42 },
    "POST /api/v1/keys": { ...record, key: secret },
  }, neko);
  const result = await send({ origin: neko.origin, site_id: undefined });
  assert.equal(result.account_id, "browser:aff:" + createHash("sha256").update("mock-code").digest("hex"));
  assert.deepEqual(await send({
    origin: neko.origin, site_id: "neko", action: "prepare", account_id: result.account_id,
    official_account_id: "42", group_id: "Regular", official_id: "8", name, secret,
  }), { ok: true, key: { id: "17", name, group_id: "Regular", usable: true } });
  assert.deepEqual(calls.find(({ route }) => route === "POST /api/v1/keys").body, { name, group_id: 8, custom_key: secret });
  assert.equal(calls.some(({ route }) => route === "GET /api/v1/channels/available"), false);
});

test("batch Sub2API keeps the full group directory when rate or model eligibility is missing", async () => {
  const anthropic = { id: 10, name: "Other platform", platform: "anthropic" };
  const { send, calls } = harness({
    "GET /api/v1/groups/available": [{ ...group, rate_multiplier: undefined }, imageGroup, anthropic],
    "GET /api/v1/groups/rates": {},
    "GET /api/v1/keys": page([record]),
  });
  const result = await send({ batch: true });
  assert.equal(result.catalog_complete, true);
  assert.deepEqual(result.present_groups, [
    { id: "8", official_id: "8", name: "Regular" },
    { id: "9", official_id: "9", name: "GPT Image" },
    { id: "10", official_id: "10", name: "Other platform" },
  ]);
  assert.deepEqual(result.groups, [{ id: "8", official_id: "8", name: "Regular", multiplier: null }, { id: "9", official_id: "9", name: "GPT Image", multiplier: 1 }]);
  assert.deepEqual(result.blocked_groups, []);
  assert.equal(result.keys[0].id, "17");
  assert.equal(calls.some(({ route }) => route.startsWith("POST")), false);
});

test("batch accepts verified empty Sub2API and Neko catalogues and rejects malformed group entries", async () => {
  const neko = { origin: "https://www.999555999.com", pathname: "/keys" };
  for (const [location, siteID] of [[neko, "neko"], [totkn, "sub2api"]]) {
    const routes = {
      "GET /api/v1/user/aff": { aff_code: "mock-code", user_id: 42 },
      "GET /api/v1/groups/available": [],
      [standardCatalog]: response(404),
    };
    const empty = await harness(routes, location).send({ batch: true, site_id: siteID });
    assert.equal(empty.ok, true);
    assert.equal(empty.catalog_complete, true);
    assert.deepEqual(empty.present_groups, []);

    const broken = await harness({ ...routes,
      "GET /api/v1/groups/available": [{ platform: "other", name: "Malformed" }],
      [standardCatalog]: [],
    }, location).send({ batch: true, site_id: siteID });
    assert.equal(broken.ok, false);
    assert.equal(broken.catalog_complete, undefined);
  }
});

test("batch Neko retains stable official IDs when a group is renamed or lacks its rate", async () => {
  const neko = { origin: "https://www.999555999.com", pathname: "/keys" };
  const { send } = harness({
    "GET /api/v1/user/aff": { aff_code: "mock-code", user_id: 42 },
    "GET /api/v1/groups/available": [{ ...group, name: "Renamed", rate_multiplier: undefined }, imageGroup],
    "GET /api/v1/groups/rates": {},
  }, neko);
  const result = await send({ batch: true, site_id: "neko" });
  assert.equal(result.catalog_complete, true);
  assert.deepEqual(result.present_groups, [
    { id: "Renamed", official_id: "8", name: "Renamed" },
    { id: "GPT Image", official_id: "9", name: "GPT Image" },
  ]);
  assert.deepEqual(result.groups, [{ id: "Renamed", official_id: "8", name: "Renamed", multiplier: null }, { id: "GPT Image", official_id: "9", name: "GPT Image", multiplier: 1 }]);
});

test("a 401 during the site's login redirect still asks for login", async () => {
  const location = { ...zAPI };
  const app = harness({ "GET /api/v1/auth/me": () => {
    location.pathname = "/login";
    return response(401)();
  } }, location);
  assert.deepEqual(await app.send({ quote_only: true }), { ok: false, code: "login_required", stage: "account" });
  assert.equal(app.calls.length, 1);
});
