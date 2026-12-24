const assert = require("node:assert/strict");
const { createHash, webcrypto } = require("node:crypto");
const { readFileSync } = require("node:fs");
const { join } = require("node:path");
const { test } = require("node:test");
const vm = require("node:vm");

const source = readFileSync(join(__dirname, "newapi.js"), "utf8");
const origin = "https://relay.example";
const dedicated = "relaygauge-" + "a".repeat(18);
const legacyDedicated = "model-check-" + "b".repeat(18);
const account = {
  account_id: "browser:newapi:" + createHash("sha256").update("42").digest("hex"),
  official_account_id: "42",
};

function response(data) {
  return { ok: true, status: 200, async json() { return { success: true, data }; } };
}

function failure(status, result = { success: false }) {
  return { ok: status >= 200 && status < 300, status, async json() { return result; } };
}

function login(id = 42, sid = "session-42") {
  return response({ user: { id }, session: { sid }, access_token: "bearer-only",
    access_expires_at: Math.floor(Date.now() / 1000) + 900 });
}

function models(url, entries) {
  return response(entries[url.searchParams.get("group")] ?? []);
}

function key(id, name, group, secret = "official-only") {
  return {
    id, name, group, user_id: 42, status: 1, expired_time: -1, unlimited_quota: true,
    model_limits_enabled: false, key: secret,
  };
}

function browser(handler, { siteOrigin = origin, page = "/keys", legacyID = 42, legacyUID = null } = {}) {
  let listener;
  let authNotice;
  const calls = [];
  const lockNames = [];
  const window = {};
  const location = { origin: siteOrigin, pathname: page };
  window.top = window;
  vm.runInNewContext(source, {
    window, location,
    chrome: { runtime: { id: "extension", onMessage: { addListener(cb) { listener = cb; } } } },
    localStorage: { getItem(name) {
      if (name === "uid" && legacyUID != null) return String(legacyUID);
      return name === "user" && legacyID ? JSON.stringify({ id: legacyID }) : null;
    } },
    navigator: { locks: { request(name, options, callback) { lockNames.push(name); return callback(); } } },
    BroadcastChannel: class { addEventListener(name, callback) { authNotice = callback; } },
    crypto: webcrypto, TextEncoder, URLSearchParams, AbortSignal,
    async fetch(rawURL, options) {
      const url = new URL(rawURL);
      assert.equal(url.origin, siteOrigin);
      assert.equal(options.redirect, "error");
      calls.push({ path: url.pathname, search: url.search, options });
      return handler(url, options);
    },
  });
  function send(message) {
    return new Promise(resolve => listener({
      type: "relaygauge-site", site_id: "newapi", origin: siteOrigin, ...message,
    }, { id: "extension" }, result => resolve(JSON.parse(JSON.stringify(result)))));
  }
  return { send, calls, lockNames, location, authNotice: data => authNotice({ data }) };
}

test("legacy account listing recognizes persisted dedicated Key names without exposing secrets", async () => {
  const records = [
    ...Array.from({ length: 100 }, (_, index) => key(index + 1, "ordinary", "text")),
    key(101, legacyDedicated, "text", "hidden-list-secret"),
  ];
  const app = browser((url, options) => {
    if (url.pathname === "/api/user/auth/refresh") return failure(404);
    if (url.pathname === "/api/pricing") {
      assert.equal(options.credentials, "same-origin");
      assert.equal(options.headers["New-Api-User"], "42");
      return response([
        { model_name: "gpt-5-mini", enable_groups: ["text", "auto", "not-mine"] },
        { model_name: "gpt-4o-realtime-preview", enable_groups: ["voice"] },
      ]);
    }
    if (url.pathname === "/api/status") return response({ system_name: "Legacy" });
    assert.equal(options.headers["New-Api-User"], "42");
    assert.equal(options.credentials, "same-origin");
    if (url.pathname === "/api/user/self") return response({ id: 42 });
    if (url.pathname === "/api/user/self/groups") return response({
      text: { desc: "Text", ratio: 2 }, voice: { desc: "Voice", ratio: 1 }, auto: { desc: "Auto", ratio: 1 },
    });
    if (url.pathname === "/api/token/") {
      const page = Number(url.searchParams.get("p"));
      assert.equal(url.searchParams.get("page_size"), "100");
      return response({ page, page_size: 100, total: 101, items: records.slice((page - 1) * 100, page * 100) });
    }
    if (url.pathname === "/api/token/101") return response(key(101, legacyDedicated, "text", "selected-only"));
    assert.fail(url.pathname);
  }, { page: "/console/token" });
  const listed = await app.send({ action: "list" });
  assert.equal(listed.ok, true);
  assert.equal(listed.account_id, account.account_id);
  assert.deepEqual(listed.groups, [{ id: "text", official_id: "text", name: "Text", multiplier: 2 },
    { id: "voice", official_id: "voice", name: "Voice", multiplier: 1 }]);
  assert.deepEqual(listed.blocked_groups, []);
  assert.equal(listed.keys.length, 101);
  assert.equal(JSON.stringify(listed).includes("hidden-list-secret"), false);
  const reused = await app.send({
    action: "prepare", ...account, group_id: "text", official_id: "text", name: legacyDedicated, key_id: "101", recovery_only: false,
  });
  assert.equal(reused.secret, "sk-selected-only");
  assert.equal(app.calls.some(call => call.options.method === "POST" && call.path.startsWith("/api/token/")), false);
});

test("legacy uses the official reveal endpoint when the selected Key detail is masked", async () => {
  const selected = key(17, dedicated, "text", "sk-abcd****wxyz");
  const other = key(18, "ordinary", "text");
  const app = browser((url, options) => {
    if (url.pathname === "/api/user/auth/refresh") return failure(404);
    assert.equal(options.credentials, "same-origin");
    assert.equal(options.headers["New-Api-User"], "42");
    if (url.pathname === "/api/user/self") return response({ id: 42 });
    if (url.pathname === "/api/user/self/groups") return response({ text: { ratio: 0.12 } });
    if (url.pathname === "/api/pricing") return response([{ model_name: "gpt-5", enable_groups: ["text"] }]);
    if (url.pathname === "/api/token/") return response({ page: 1, page_size: 100, total: 2, items: [selected, other] });
    if (url.pathname === "/api/token/17") return response(selected);
    if (url.pathname === "/api/token/17/key") return response({ key: "official-secret" });
    assert.fail(url.pathname);
  });
  const prepared = await app.send({
    action: "prepare", ...account, group_id: "text", official_id: "text", name: dedicated, key_id: "17", recovery_only: false,
  });
  assert.deepEqual(prepared, {
    ok: true, key: { id: "17", name: dedicated, group_id: "text", usable: true }, secret: "sk-official-secret",
  });
  assert.deepEqual(app.calls.filter(call => call.path.startsWith("/api/token/")).map(call => [call.options.method, call.path]), [
    ["GET", "/api/token/"], ["GET", "/api/token/17"], ["POST", "/api/token/17/key"],
  ]);
});

test("current uses the native refresh lock and recovers a lost create once", async () => {
  let createCount = 0;
  let refreshed = 0;
  const app = browser((url, options) => {
    if (url.pathname === "/api/user/auth/refresh") {
      refreshed += 1;
      assert.equal(options.credentials, "same-origin");
      assert.equal(options.headers["X-Auth-Session"], refreshed > 1 ? "session-42" : undefined);
      return login();
    }
    if (url.pathname === "/api/status") return response({ system_name: "Current" });
    assert.equal(options.headers.Authorization, "Bearer bearer-only");
    assert.equal(options.credentials, "omit");
    if (url.pathname === "/api/user/self") return response({ id: 42 });
    if (url.pathname === "/api/user/self/groups") return response({ "gpt-text": { ratio: 1 } });
    if (url.pathname === "/api/user/models") return models(url, { "gpt-text": ["gpt-5"] });
    if (url.pathname === "/api/token/") {
      if (options.method === "POST") {
        const body = JSON.parse(options.body);
        assert.equal(body.group, "gpt-text");
        assert.equal(body.name, dedicated);
        assert.equal(body.cross_group_retry, false);
        createCount += 1;
        throw new Error("response lost");
      }
      const items = createCount ? [key(17, dedicated, "gpt-text", "masked***")] : [];
      return response({ page: 1, page_size: 100, total: items.length, items });
    }
    if (url.pathname === "/api/token/17") return response(key(17, dedicated, "gpt-text", "masked***"));
    if (url.pathname === "/api/token/17/key") return response({ key: "official-secret" });
    assert.fail(url.pathname);
  });
  const listed = await app.send({ action: "list", version: "v9.9.9-local+changes" });
  assert.equal(listed.ok, true);
  assert.equal(JSON.stringify(listed).includes("bearer-only"), false);
  const prepared = await app.send({
    action: "prepare", ...account, group_id: "gpt-text", official_id: "gpt-text", name: dedicated, recovery_only: false,
  });
  assert.deepEqual(prepared, {
    ok: true, key: { id: "17", name: dedicated, group_id: "gpt-text", usable: true }, secret: "sk-official-secret",
  });
  assert.equal(createCount, 1);
  assert.deepEqual(app.lockNames, ["new-api:auth-refresh", "new-api:auth-refresh"]);
});

test("rejects other origins and non-management pages before making requests", async () => {
  const app = browser(() => assert.fail("unexpected fetch"), { page: "/login" });
  assert.deepEqual(await app.send({ action: "list", origin: "https://other.example" }), { ok: false, code: "invalid_request" });
  assert.deepEqual(await app.send({ action: "list" }), { ok: false, code: "login_required", stage: "account" });
});

test("uses the current login and fixed group checks on the verified YY API build", async () => {
  const version = "v1.0.0-rc.51-main+5521268";
  const app = browser((url, options) => {
    if (url.pathname === "/api/user/auth/refresh") {
      assert.equal(options.method, "POST");
      return login();
    }
    if (url.pathname === "/api/status") return response({ system_name: "YY API" });
    assert.equal(options.headers.Authorization, "Bearer bearer-only");
    if (url.pathname === "/api/user/self") return response({ id: 42 });
    if (url.pathname === "/api/user/self/groups") return response({ text: { ratio: 1 }, image: { ratio: 1 } });
    if (url.pathname === "/api/user/models") {
      return models(url, { text: ["gpt-6.2-astra"], image: ["gpt-image-1"] });
    }
    if (url.pathname === "/api/token/") {
      assert.equal(url.searchParams.get("size"), "100");
      return response({ page: 1, page_size: 100, total: 0, items: [] });
    }
    assert.fail(url.pathname);
  }, { siteOrigin: "https://www.yyapi.cloud" });
  const listed = await app.send({ action: "list", version });
  assert.equal(listed.ok, true);
  assert.deepEqual(listed.groups.map(group => group.id), ["text", "image"]);
  const beforeQuote = app.calls.length;
  const quote = await app.send({ action: "list", version, quote_only: true });
  assert.equal(quote.ok, true);
  assert.deepEqual(quote.keys, []);
  assert.equal(app.calls.slice(beforeQuote).some(call => call.path.startsWith("/api/token/") || call.path === "/api/status"), false);
  assert.deepEqual(await app.send({ action: "list", version: "" }), listed);
});

test("opens the legacy login route only after finding an incompatible native refresh", async () => {
  const app = browser(() => failure(404), { legacyID: null });
  assert.deepEqual(await app.send({ action: "list" }), {
    ok: false, code: "legacy_login_required", stage: "account",
  });
  app.location.pathname = "/console/token";
  assert.deepEqual(await app.send({ action: "list" }), { ok: false, code: "login_required", stage: "account" });

  const stale = browser(url => url.pathname === "/api/user/auth/refresh" ? failure(405) : failure(401));
  assert.deepEqual(await stale.send({ action: "list" }), {
    ok: false, code: "legacy_login_required", stage: "account",
  });
});

test("native auth restrictions and temporary failures never switch to the cookie session", async () => {
  const cases = [
    [failure(401), "login_required"],
    [failure(403), "site_permission_denied"],
    [failure(429), "site_rate_limited"],
    [failure(503), "site_api_unavailable"],
    [failure(409, { code: "AUTH_SESSION_MISMATCH" }), "account_changed"],
    [Object.assign(new Error("timed out"), { name: "TimeoutError" }), "site_timeout"],
    [new Error("network down"), "site_api_unavailable"],
  ];
  for (const [outcome, code] of cases) {
    const app = browser(() => {
      if (outcome instanceof Error) throw outcome;
      return outcome;
    }, { page: "/console/token" });
    assert.deepEqual(await app.send({ action: "list" }), { ok: false, code, stage: "account" });
    assert.deepEqual(app.calls.map(call => call.path), ["/api/user/auth/refresh"]);
  }
});

test("a known native session cannot switch to legacy auth after a malformed refresh", async () => {
  let refreshed = false;
  const app = browser((url, options) => {
    if (url.pathname === "/api/user/auth/refresh") {
      if (refreshed) {
        assert.equal(options.headers["X-Auth-Session"], "session-42");
        return response({});
      }
      refreshed = true;
      return login();
    }
    if (url.pathname === "/api/user/self") return response({ id: 42 });
    if (url.pathname === "/api/user/self/groups") return response({});
    if (url.pathname === "/api/status") return response({});
    assert.fail(url.pathname);
  });
  assert.equal((await app.send({ action: "list" })).ok, true);
  assert.deepEqual(await app.send({ action: "list", refresh_groups: false }), {
    ok: false, code: "site_incompatible", stage: "account",
  });
  assert.equal(app.calls.some(call => call.options.headers["New-Api-User"]), false);
});

test("only account groups are candidates even when pricing omits them", async () => {
  function appWithPricing(modelResult) {
    return browser((url, options) => {
      if (url.pathname === "/api/user/auth/refresh") return login();
      if (url.pathname === "/api/status") return response({});
      if (url.pathname === "/api/user/self") return response({ id: 42 });
      if (url.pathname === "/api/user/self/groups") return response({ text: { ratio: 1 }, other: { ratio: 2 } });
      if (url.pathname === "/api/user/models") return modelResult;
      if (url.pathname === "/api/pricing") {
        assert.equal(options.headers.Authorization, "Bearer bearer-only");
        return response([{ model_name: "gpt-5", enable_groups: ["text", "not-mine"] }]);
      }
      if (url.pathname === "/api/token/") return response({ page: 1, page_size: 100, total: 0, items: [] });
      assert.fail(url.pathname);
    });
  }

  for (const outcome of [failure(404), response(["gpt-5"]), response({ models: ["gpt-5"] })]) {
    const app = appWithPricing(outcome);
    const result = await app.send({ action: "list" });
    assert.deepEqual(result.groups.map(g => g.id), ["text", "other"]);
    assert.deepEqual(result.blocked_groups, []);
    assert.equal(app.calls.some(({ path }) => ["/api/pricing", "/api/user/models"].includes(path)), false);
  }
});

test("fixed groups survive empty model rows in the LinkAGI catalogue", async () => {
  const existing = key(17, dedicated, "Codex | Plus号池");
  const app = browser((url, options) => {
    if (url.pathname === "/api/user/auth/refresh") return failure(404);
    if (url.pathname === "/api/status") return response({ system_name: "LinkAGI" });
    assert.equal(options.headers["New-Api-User"], "42");
    if (url.pathname === "/api/user/self") return response({ id: 42 });
    if (url.pathname === "/api/user/self/groups") return response({
      "Codex | Plus号池": { ratio: 0.15 }, "Codex | Pro号池": { ratio: 0.25 },
      GLM: { ratio: 0.4 }, "Codex ｜Image": { ratio: 1 },
    });
    if (url.pathname === "/api/pricing") return response([
      { model_name: "gpt-6.2-sol", enable_groups: ["Codex | Plus号池", "Codex | Pro号池", "Codex | Sale号池"] },
      { model_name: "", enable_groups: ["MiniMax", "GLM"] },
      { model_name: "claude-sonnet-5-5", enable_groups: ["ClaudeCode-Max"] },
      { model_name: "gpt-image-2", enable_groups: ["Codex ｜Image"] },
    ]);
    if (url.pathname === "/api/token/") {
      assert.equal(url.searchParams.get("size"), "100");
      return response({ page: 1, page_size: 100, total: 1, items: [existing] });
    }
    if (url.pathname === "/api/token/17") return response(existing);
    assert.fail(`${options.method} ${url.pathname}`);
  }, { siteOrigin: "https://api.linktoagi.com", legacyID: null, legacyUID: 42 });

  const result = await app.send({ action: "list" });
  assert.equal(result.ok, true);
  assert.deepEqual(result.groups, [
    { id: "Codex | Plus号池", official_id: "Codex | Plus号池", name: "Codex | Plus号池", multiplier: 0.15 },
    { id: "Codex | Pro号池", official_id: "Codex | Pro号池", name: "Codex | Pro号池", multiplier: 0.25 },
    { id: "GLM", official_id: "GLM", name: "GLM", multiplier: 0.4 },
    { id: "Codex ｜Image", official_id: "Codex ｜Image", name: "Codex ｜Image", multiplier: 1 },
  ]);
  assert.deepEqual(result.blocked_groups, []);
  const batch = await app.send({ action: "list", batch: true });
  assert.deepEqual(batch.groups, result.groups);
  const prepared = await app.send({ action: "prepare", ...account, group_id: existing.group,
    official_id: existing.group, name: dedicated, key_id: "17", recovery_only: false });
  assert.equal(prepared.secret, "sk-official-only");
});

test("pending recovery looks up an exact key and never creates another one", async () => {
  let items = [key(20, dedicated, "other"), key(21, "different-name", "text")];
  const app = browser((url, options) => {
    if (url.pathname === "/api/user/auth/refresh") return login();
    if (url.pathname === "/api/user/self") return response({ id: 42 });
    if (url.pathname === "/api/user/self/groups") return response({ text: { ratio: 1 } });
    if (url.pathname === "/api/user/models") return models(url, { text: ["gpt-5"] });
    if (url.pathname === "/api/token/" && options.method === "GET") {
      return response({ page: 1, page_size: 100, total: items.length, items });
    }
    if (url.pathname === "/api/token/22") return response(key(22, dedicated, "text", "masked***"));
    if (url.pathname === "/api/token/22/key") return response({ key: "selected-only" });
    assert.fail(url.pathname);
  });
  const prepare = {
    action: "prepare", ...account, group_id: "text", official_id: "text", name: dedicated, recovery_only: true,
  };
  assert.deepEqual(await app.send(prepare), { ok: false, code: "create_uncertain", stage: "prepare" });
  items.push(key(22, dedicated, "text"));
  const recovered = await app.send(prepare);
  assert.equal(recovered.secret, "sk-selected-only");
  items.push(key(23, dedicated, "text"));
  assert.deepEqual(await app.send(prepare), { ok: false, code: "create_uncertain", stage: "prepare" });
  assert.equal(app.calls.some(call => call.path === "/api/token/" && call.options.method === "POST"), false);
});

test("an auth session change stops the read at the endpoint in progress", async () => {
  const app = browser(url => {
    if (url.pathname === "/api/user/auth/refresh") return login();
    if (url.pathname === "/api/status") return response({});
    if (url.pathname === "/api/user/self") return response({ id: 42 });
    if (url.pathname === "/api/user/self/groups") {
      app.authNotice({ kind: "authenticated", sid: "session-43" });
      return response({ text: { ratio: 1 } });
    }
    assert.fail(url.pathname);
  });
  assert.deepEqual(await app.send({ action: "list" }), { ok: false, code: "account_changed", stage: "groups" });
  assert.equal(app.calls.some(call => call.path === "/api/user/models" || call.path === "/api/token/"), false);
});

test("a partial Key list or a different account's Key stops preparation before any write", async () => {
  let items = [key(20, dedicated, "text")];
  const app = browser((url, options) => {
    if (url.pathname === "/api/user/auth/refresh") return login();
    if (url.pathname === "/api/user/self") return response({ id: 42 });
    if (url.pathname === "/api/user/self/groups") return response({ text: { ratio: 1 } });
    if (url.pathname === "/api/user/models") return models(url, { text: ["gpt-5"] });
    if (url.pathname === "/api/token/" && options.method === "GET") {
      return response({ page: 1, page_size: 100, total: 2, items });
    }
    assert.fail(url.pathname);
  });
  const prepare = {
    action: "prepare", ...account, group_id: "text", official_id: "text", name: dedicated, key_id: "20",
    recovery_only: false,
  };
  assert.deepEqual(await app.send(prepare), { ok: false, code: "site_api_unavailable", stage: "keys" });
  items = [key(20, dedicated, "text"), { ...key(21, "different-name", "text"), user_id: 43 }];
  assert.deepEqual(await app.send(prepare), { ok: false, code: "account_changed", stage: "keys" });
  assert.equal(app.calls.some(call => call.path.startsWith("/api/token/") && call.options.method === "POST"), false);
});

test("batch New API ignores pricing and keeps a complete directory", async () => {
  const app = browser(url => {
    if (url.pathname === "/api/user/auth/refresh") return login();
    if (url.pathname === "/api/user/self") return response({ id: 42 });
    if (url.pathname === "/api/user/self/groups") return response({
      text: { desc: "Text" }, interrupted: { ratio: 2 }, auto: {}, drawing: { desc: "GPT Image" },
    });
    if (url.pathname === "/api/pricing") return response([{ model_name: "gpt-5", enable_groups: ["text"] }]);
    if (url.pathname === "/api/status") return response({ system_name: "New API" });
    if (url.pathname === "/api/token/") return response({ page: 1, page_size: 100, total: 0, items: [] });
    assert.fail(url.pathname);
  });
  const result = await app.send({ action: "list", batch: true });
  assert.equal(result.catalog_complete, true);
  assert.deepEqual(result.present_groups.map(group => group.id), ["text", "interrupted", "auto", "drawing"]);
  assert.deepEqual(result.groups.map(g => [g.id, g.multiplier]), [["text", null], ["interrupted", 2], ["drawing", null]]);
  assert.deepEqual(result.blocked_groups, []);
  assert.equal(app.calls.filter(call => call.path === "/api/pricing").length, 0);
  assert.equal(app.calls.some(call => call.path === "/api/user/models"), false);
});

test("batch New API skips pricing while refreshing Key metadata", async () => {
  let total = 0;
  const app = browser(url => {
    if (url.pathname === "/api/user/auth/refresh") return login();
    if (url.pathname === "/api/user/self") return response({ id: 42 });
    if (url.pathname === "/api/user/self/groups") return response({ text: { ratio: 1 } });
    if (url.pathname === "/api/pricing") return response([{ model_name: "gpt-5", enable_groups: ["text"] }]);
    if (url.pathname === "/api/status") return response({});
    if (url.pathname === "/api/token/") return response({
      page: 1, page_size: 100, total, items: total ? [key(17, dedicated, "text")] : [],
    });
    assert.fail(url.pathname);
  });
  assert.deepEqual((await app.send({ action: "list", batch: true })).keys, []);
  total = 1;
  assert.equal((await app.send({ action: "list", batch: true, refresh_groups: false })).keys[0].id, "17");
  assert.equal(app.calls.filter(({ path }) => path === "/api/user/self/groups").length, 1);
  assert.equal(app.calls.filter(({ path }) => path === "/api/pricing").length, 0);
  total = 0;
  assert.deepEqual((await app.send({ action: "list", batch: true, refresh_groups: true })).keys, []);
  assert.equal(app.calls.filter(({ path }) => path === "/api/user/self/groups").length, 2);
  assert.equal(app.calls.filter(({ path }) => path === "/api/pricing").length, 0);
});

test("verified created Keys are reused across batch reads without repeating list or account requests", async () => {
  const app = browser(url => {
    if (url.pathname === "/api/user/auth/refresh") return login();
    if (url.pathname === "/api/user/self") return response({ id: 42 });
    if (url.pathname === "/api/user/self/groups") return response({ text: { ratio: 1 } });
    if (url.pathname === "/api/status") return response({});
    if (url.pathname === "/api/token/" && url.search) return response({ page: 1, page_size: 100, total: 0, items: [] });
    if (url.pathname === "/api/token/" && url.search === "") return response(17);
    if (url.pathname === "/api/token/17") return response(key(17, dedicated, "text", "masked***"));
    if (url.pathname === "/api/token/17/key") return response({ key: "verified-key" });
    assert.fail(url.pathname);
  });
  const operation = { batch: true, operation_id: "batch-create-cache", refresh_groups: true };
  const initial = await app.send({ ...operation, action: "list" });
  const prepared = await app.send({ ...operation, action: "prepare", account_id: initial.account_id,
    official_account_id: initial.official_account_id, group_id: "text", official_id: "text", name: dedicated,
    recovery_only: false });
  assert.equal(prepared.ok, true, JSON.stringify(prepared));
  const resumed = await app.send({ ...operation, action: "list", refresh_groups: false });
  assert.equal(resumed.keys.length, 1);
  assert.equal(resumed.keys[0].id, "17");
  assert.equal(app.calls.filter(call => call.path === "/api/token/" && call.search).length, 1);
  assert.equal(app.calls.filter(call => call.path === "/api/user/self").length, 1);
});

test("batch reuses one verified New API session across 36 group reads", async () => {
  const groups = Object.fromEntries(Array.from({ length: 36 }, (_, index) => [`group-${index + 1}`, { ratio: 1 }]));
  let refreshes = 0;
  let accountChecks = 0;
  let groupReads = 0;
  const app = browser(url => {
    if (url.pathname === "/api/user/auth/refresh") {
      refreshes += 1;
      return login();
    }
    if (url.pathname === "/api/user/self") {
      accountChecks += 1;
      return response({ id: 42 });
    }
    if (url.pathname === "/api/user/self/groups") {
      groupReads += 1;
      return response(groups);
    }
    if (url.pathname === "/api/status") return response({});
    if (url.pathname === "/api/token/") {
      return response({ page: 1, page_size: 100, total: 0, items: [] });
    }
    assert.fail(url.pathname);
  });
  const operation = { action: "list", batch: true, operation_id: "batch-operation-36", refresh_groups: true };
  const initial = await app.send(operation);
  assert.equal(initial.groups.length, 36);
  for (let index = 0; index < 36; index += 1) {
    await app.send({ ...operation, refresh_groups: false });
  }
  await app.send(operation);
  assert.equal(refreshes, 1);
  assert.equal(accountChecks, 2);
  assert.equal(groupReads, 2);
});

test("batch reuses the verified legacy Cookie session across 36 group reads", async () => {
  const groups = Object.fromEntries(Array.from({ length: 36 }, (_, index) => [`group-${index + 1}`, { ratio: 1 }]));
  let refreshes = 0;
  let accountChecks = 0;
  const app = browser((url, options) => {
    if (url.pathname === "/api/user/auth/refresh") {
      refreshes += 1;
      return failure(404);
    }
    if (url.pathname === "/api/user/self") {
      accountChecks += 1;
      assert.equal(options.credentials, "same-origin");
      assert.equal(options.headers["New-Api-User"], "42");
      return response({ id: 42 });
    }
    if (url.pathname === "/api/user/self/groups") return response(groups);
    if (url.pathname === "/api/status") return response({});
    if (url.pathname === "/api/token/") {
      return response({ page: 1, page_size: 100, total: 0, items: [] });
    }
    assert.fail(url.pathname);
  });
  const operation = { action: "list", batch: true, operation_id: "legacy-batch-operation", refresh_groups: true };
  assert.equal((await app.send(operation)).groups.length, 36);
  for (let index = 0; index < 36; index += 1) {
    await app.send({ ...operation, refresh_groups: false });
  }
  assert.equal(refreshes, 1);
  assert.equal(accountChecks, 1);
});

test("reused batch session rechecks account after an authentication change", async () => {
  let accountChecks = 0;
  let currentAccount = 42;
  const app = browser(url => {
    if (url.pathname === "/api/user/auth/refresh") return login(currentAccount);
    if (url.pathname === "/api/user/self") {
      accountChecks += 1;
      return response({ id: currentAccount });
    }
    if (url.pathname === "/api/user/self/groups") return response({ text: { ratio: 1 } });
    if (url.pathname === "/api/status") return response({});
    if (url.pathname === "/api/token/") return response({ page: 1, page_size: 100, total: 0, items: [] });
    assert.fail(url.pathname);
  });
  const operation = { action: "list", batch: true, operation_id: "batch-account-change" };
  assert.equal((await app.send(operation)).ok, true);
  currentAccount = 43;
  app.authNotice({ kind: "authenticated", sid: "session-43" });
  const changed = await app.send({ ...operation, refresh_groups: false });
  assert.equal(changed.official_account_id, "43");
  assert.equal(accountChecks, 2);
});

test("New API missing-key retry bypasses stale lists and verifies every creation, including lost responses", async () => {
  for (const scenario of ["found", "missing", "lost", "unknown", "duplicate", "disabled", "other", "partial", "changed"]) {
    let items = [];
    let posts = 0;
    let reads = 0;
    const app = browser((url, options) => {
      if (url.pathname === "/api/user/auth/refresh") return login();
      if (url.pathname === "/api/user/self") return response({ id: scenario === "changed" && reads ? 43 : 42 });
      if (url.pathname === "/api/user/self/groups") return response({ text: { ratio: 1 } });
      if (url.pathname === "/api/status") return response({});
      if (url.pathname === "/api/token/" && options.method === "GET") {
        reads++;
        return response({ page: 1, page_size: 100, total: scenario === "partial" && reads > 1 ? 5 : items.length, items });
      }
      if (url.pathname === "/api/token/") {
        posts++;
        assert.equal(JSON.parse(options.body).name, dedicated);
        if (scenario !== "unknown") items = [key(22, dedicated, "text")];
        if (scenario === "lost") throw new Error("response lost");
        return response({ id: 22 });
      }
      if (url.pathname === "/api/token/22") return response(key(22, dedicated, "text"));
      if (url.pathname === "/api/token/22/key") return response({ key: "fixture" });
      assert.fail(url.pathname);
    });
    const operation_id = "same-run";
    assert.equal((await app.send({ action: "list", operation_id })).ok, true);
    if (scenario === "duplicate" || scenario === "found") items.push(key(22, dedicated, "text"));
    if (scenario === "duplicate") items.push(key(23, dedicated, "text"));
    if (scenario === "disabled") items.push({ ...key(22, dedicated, "text"), status: 2 });
    if (scenario === "other") items.push(key(21, dedicated + "b", "text"));
    const result = await app.send({ action: "prepare", operation_id, ...account, group_id: "text",
      official_id: "text", name: dedicated, recovery_only: true, retry_missing: true });
    const errors = { duplicate: "key_duplicate", disabled: "key_unusable", other: "key_exists",
      unknown: "retry_uncertain", partial: "key_list_incomplete", changed: "account_changed" };
    assert.equal(result.code, errors[scenario], scenario);
    if (!errors[scenario]) assert.equal(result.key.id, "22", scenario);
    assert.equal(posts, ["missing", "lost", "unknown"].includes(scenario) ? 1 : 0, scenario);
    if (posts) assert.equal(reads, 3);
  }
});
