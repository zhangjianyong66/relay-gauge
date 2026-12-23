"use strict";

const assert = require("node:assert/strict");
const { createHash, webcrypto } = require("node:crypto");
const { readFileSync } = require("node:fs");
const { test } = require("node:test");
const { runInNewContext } = require("node:vm");

const source = readFileSync(require.resolve("./nexotoken.js"), "utf8");
const origin = "https://www.nexotoken.net";

function harness({ controlled = false, token = "nexo-session", routes = {}, onFetch = () => {}, indexedDB } = {}) {
  let listener;
  const calls = [];
  const location = { origin, pathname: "/" };
  const window = {};
  window.top = window;
  const localStorage = { value: token, getItem(key) { return key === "token" ? this.value : null; } };
  const control = controlled ? readFileSync(require.resolve("./request-control.js"), "utf8") : "";
  runInNewContext(control + "\n" + source, {
    AbortController, DOMException, Response, setTimeout, clearTimeout,
    atob, btoa, TextDecoder, indexedDB,
    location, window, crypto: webcrypto, TextEncoder,
    localStorage, AbortSignal, URL,
    chrome: { runtime: { id: "extension", onMessage: { addListener(callback) { listener = callback; } } } },
    async fetch(url, options) {
      calls.push({ url, options });
      onFetch(localStorage);
      const pathname = new URL(url).pathname;
      const response = routes[pathname] || (pathname === "/api/auth/verify"
        ? { success: true, data: { id: 42, username: "fixture", role: "end_user" } }
        : undefined);
      if (typeof response === "function") return response(options);
      if (controlled) return Response.json(response);
      return { ok: true, status: 200, async json() { return response; } };
    },
  });
  const send = message => new Promise(resolve => {
    const accepted = listener({ type: "modelcheck-site", site_id: "nexotoken", origin, action: "list", ...message },
      { id: "extension" }, result => resolve(JSON.parse(JSON.stringify(result))));
    if (!accepted) resolve(null);
  });
  return { send, calls, localStorage };
}

test("verifies the signed-in stable NexoToken account without returning its session token", async () => {
  const app = harness({ routes: {
    "/api/user/channel-groups": { success: true, channels: [] },
    "/api/models/config": { success: true, models: [] },
    "/api/user/apikeys": { success: true, data: [] },
  } });
  const result = await app.send({});
  const digest = createHash("sha256").update("42").digest("hex");
  assert.deepEqual(result, {
    ok: true, account_id: "browser:nexotoken:" + digest, official_account_id: "42", station_name: "NexoToken",
    groups: [], keys: [], blocked_groups: [], catalog_complete: true, present_groups: [],
  });
  assert.equal(app.calls.length, 4);
  assert.equal(app.calls[0].url, origin + "/api/auth/verify");
  assert.equal(app.calls[0].options.headers.Authorization, "Bearer nexo-session");
  assert.equal(app.calls[0].options.credentials, "same-origin");
  assert.equal(JSON.stringify(result).includes("nexo-session"), false);
  assert.deepEqual(app.calls.map(call => new URL(call.url).pathname), [
    "/api/auth/verify", "/api/user/channel-groups", "/api/models/config", "/api/user/apikeys",
  ]);
});

test("quote-only reads NexoToken multipliers without reading API Keys", async () => {
  const app = harness({ routes: {
    "/api/user/channel-groups": { success: true, channels: [
      { group_key: "gpt-fast", display_name: "GPT Fast", selectable: true },
    ] },
    "/api/models/config": { success: true, models: [
      { group_key: "gpt-fast", model_id: "gpt-6.2-astra", provider: "OpenAI", features: ["text"],
        platform_group_multiplier: 0.25, enabled: true,
        supported_protocols: { supported: [{ type: "gpt", endpoint: "/v1/chat/completions" }] } },
    ] },
  } });
  const result = await app.send({ quote_only: true, model_evidence: true });
  assert.equal(result.ok, true);
  assert.deepEqual(result.keys, []);
  assert.equal(result.groups[0].multiplier, 0.25);
  assert.deepEqual(app.calls.map(call => new URL(call.url).pathname), [
    "/api/auth/verify", "/api/user/channel-groups", "/api/models/config",
  ]);
});

test("reports anonymous and expired sessions as login required", async () => {
  const anonymous = harness({ token: "", onFetch: () => assert.fail("must not fetch without a token") });
  assert.deepEqual(await anonymous.send({}), { ok: false, code: "login_required", stage: "account" });

  const expired = harness({ routes: { "/api/auth/verify": () => ({ ok: false, status: 401, async json() { return {}; } }) } });
  assert.deepEqual(await expired.send({}), { ok: false, code: "login_required", stage: "account" });
});

test("rejects invalid verify responses and a token change during verification", async () => {
  const invalid = harness({ routes: { "/api/auth/verify": { success: true, data: { id: 0 } } } });
  assert.deepEqual(await invalid.send({}), { ok: false, code: "site_api_unavailable", stage: "account" });

  const switched = harness({ onFetch(storage) { storage.value = "other-session"; } });
  assert.deepEqual(await switched.send({}), { ok: false, code: "account_changed", stage: "account" });
});

test("lists selectable groups with multipliers and only usable single OpenAI Keys", async () => {
  const apiKey = { id: 7, name: "model-check-fast", channel: "gpt-fast", protocol: "openai", isActive: true,
    accessPolicy: null, expiresAt: null };
  const app = harness({ routes: {
    "/api/user/channel-groups": { success: true, channels: [
      { group_key: "gpt-fast", display_name: "GPT Fast", selectable: true },
      { group_key: "claude-only", display_name: "Claude Only", selectable: true },
      { group_key: "gpt-locked", display_name: "Locked GPT", selectable: false },
    ] },
    "/api/models/config": { success: true, models: [
      { group_key: "gpt-fast", model_id: "gpt-6.2-astra", provider: "OpenAI", features: ["text"],
        platform_group_multiplier: 0.25, enabled: true,
        supported_protocols: { supported: [{ type: "gpt", endpoint: "/v1/chat/completions" }] } },
      { group_key: "gpt-fast", model_id: "gpt-4o-realtime-preview", provider: "OpenAI", features: ["text"],
        platform_group_multiplier: 0.25, enabled: true,
        supported_protocols: { supported: [{ type: "gpt", endpoint: "/v1/chat/completions" }] } },
      { group_key: "claude-only", model_id: "claude-sonnet", provider: "Anthropic", features: ["text"],
        platform_group_multiplier: 1, enabled: true, supported_protocols: { supported: [] } },
    ] },
    "/api/user/apikeys": { success: true, data: [
      apiKey,
      { ...apiKey, id: 8, name: "ordinary", channel: "gpt-fast" },
      { ...apiKey, id: 9, name: "model-check-disabled", isActive: false },
      { ...apiKey, id: 10, name: "model-check-multi", accessPolicy: { mode: "groups", groups: ["gpt-fast"] } },
      { ...apiKey, id: 11, name: "model-check-claude", channel: "claude-only" },
    ] },
  } });
  const result = await app.send({});
  assert.deepEqual(result.groups, [{ id: "gpt-fast", official_id: "gpt-fast", name: "GPT Fast", multiplier: 0.25,
    models: [] }, { id: "claude-only", official_id: "claude-only", name: "Claude Only", multiplier: 1, models: [] }]);
  assert.deepEqual(result.keys, [{ id: "7", name: "model-check-fast", group_id: "gpt-fast", usable: true },
    { id: "8", name: "ordinary", group_id: "gpt-fast", usable: false },
    { id: "9", name: "model-check-disabled", group_id: "gpt-fast", usable: false },
    { id: "10", name: "model-check-multi", group_id: "gpt-fast", usable: false },
    { id: "11", name: "model-check-claude", group_id: "claude-only", usable: true }]);
  assert.deepEqual(result.blocked_groups, []);
  assert.deepEqual(app.calls.map(call => new URL(call.url).pathname), [
    "/api/auth/verify", "/api/user/channel-groups", "/api/models/config", "/api/user/apikeys",
  ]);
  assert.ok(app.calls.every(call => call.options.headers.Authorization === "Bearer nexo-session"));
});

test("reads GPT groups alongside dotted channel IDs and catalog models outside the account", async () => {
  const channel = group_key => ({ group_key, display_name: group_key, selectable: true });
  const model = { group_key: "gpt-fast", model_id: "gpt-6.2-astra", provider: "OpenAI", features: ["text"],
    platform_group_multiplier: 0.25, supported_protocols: { supported: [{ type: "gpt", endpoint: "/v1/chat/completions" }] } };
  const app = harness({ routes: {
    "/api/user/channel-groups": { success: true, channels: ["grok-4.5", "media-video", "gpt-fast", "gpt-other"].map(channel) },
    "/api/models/config": { success: true, models: [
      { group_key: "grok-4.5", model_id: "grok-4.5", platform_group_multiplier: 1 },
      { group_key: "media-video", model_id: "video", platform_group_multiplier: null },
      { ...model, group_key: "membership" },
      { ...model, group_key: "gpt-other", platform_group_multiplier: null },
      model,
    ] },
    "/api/user/apikeys": { success: true, data: [] },
  } });
  const result = await app.send({});
  assert.equal(result.ok, true);
  assert.deepEqual(result.groups.map(group => [group.id, group.multiplier]), [["grok-4.5", 1], ["media-video", null], ["gpt-fast", 0.25], ["gpt-other", null]]);
  assert.deepEqual(result.blocked_groups, []);
  assert.deepEqual(result.present_groups.map(group => group.id), ["grok-4.5", "media-video", "gpt-fast", "gpt-other"]);
  assert.equal(result.catalog_complete, true);
});

test("both update entry points keep ineligible groups present and report individual problems", async () => {
  const ids = ["fast", "locked", "claude", "incomplete", "empty"];
  const channels = ids.map(id => ({ group_key: id, display_name: id, selectable: id !== "locked" }));
  const fast = { group_key: "fast", model_id: "gpt-5", provider: "OpenAI", features: ["text"],
    supported_protocols: { supported: [{ type: "gpt", endpoint: "/v1/chat/completions" }] }, platform_group_multiplier: 1 };
  const app = harness({ routes: {
    "/api/user/channel-groups": { success: true, channels },
    "/api/models/config": { success: true, models: [fast, { group_key: "claude", model_id: "claude-sonnet" },
      { ...fast, group_key: "incomplete", supported_protocols: null }] },
    "/api/user/apikeys": { success: true, data: [] },
  } });
  for (const options of [{ model_evidence: true }, { batch: true }]) {
    channels[0].display_name += " renamed";
    fast.platform_group_multiplier += 0.25;
    const snapshot = await app.send(options);
    assert.deepEqual(snapshot.groups.map(g => g.id), ["fast", "claude", "incomplete", "empty"]);
    assert.equal(snapshot.groups[0].name, channels[0].display_name);
    assert.equal(snapshot.groups[0].multiplier, fast.platform_group_multiplier);
    assert.deepEqual(snapshot.present_groups.map(group => group.official_id), ids);
    assert.deepEqual(snapshot.blocked_groups.map(group => [group.id, group.code]), [
      ["locked", "group_prerequisite"],
    ]);
  }
});

test("an incomplete or forbidden listing never supplies a catalogue for reconciliation", async () => {
  for (const [path, partial, stage] of [
    ["/api/user/channel-groups", { channels: [], has_more: true }, "groups"],
    ["/api/user/apikeys", { data: [], catalog_complete: false }, "keys"],
  ]) {
    const app = harness({ routes: {
      "/api/user/channel-groups": { success: true, channels: [] },
      "/api/models/config": { success: true, models: [] },
      "/api/user/apikeys": { success: true, data: [] },
      [path]: { success: true, ...partial },
    } });
    assert.deepEqual(await app.send({ batch: true }), { ok: false, code: "site_incompatible", stage });
  }
  const denied = harness({ routes: {
    "/api/user/channel-groups": () => ({ status: 403, async json() { return {}; } }),
    "/api/models/config": { success: true, models: [] },
    "/api/user/apikeys": { success: true, data: [] },
  } });
  assert.deepEqual(await denied.send({ model_evidence: true }), { ok: false, code: "site_permission_denied", stage: "groups" });
});

test("reveals only the selected verified key and preserves official security-password errors", async () => {
  const group = { group_key: "gpt-fast", display_name: "GPT Fast", selectable: true };
  const key = { id: 7, name: "model-check-fast", channel: "gpt-fast", protocol: "openai", isActive: true,
    accessPolicy: null, expiresAt: null };
  const digest = createHash("sha256").update("42").digest("hex");
  let revealStatus = 200;
  const app = harness({ routes: {
    "/api/user/channel-groups": { success: true, channels: [group] },
    "/api/user/apikeys": { success: true, data: [key] },
    "/api/user/apikeys/7/reveal": () => ({ ok: revealStatus === 200, status: revealStatus, async json() {
      if (revealStatus === 200) return { success: true, data: { key: "sk-nexo-fixture" } };
      if (revealStatus === 403) return { success: false, error: { code: "KEY_VERIFICATION_REQUIRED" } };
      return { success: false };
    } }),
  } });
  const request = { action: "prepare", account_id: "browser:nexotoken:" + digest, official_account_id: "42",
    group_id: "gpt-fast", official_id: "gpt-fast", name: key.name, key_id: "7", recovery_only: false };
  assert.deepEqual(await app.send(request), {
    ok: true, key: { id: "7", group_id: "gpt-fast", name: key.name, usable: true }, secret: "sk-nexo-fixture",
  });
  const reveal = app.calls.find(call => new URL(call.url).pathname === "/api/user/apikeys/7/reveal");
  assert.equal(reveal.options.method, "POST");
  assert.equal(reveal.options.body, undefined);
  assert.equal(reveal.options.headers["Content-Type"], "application/json");
  revealStatus = 503;
  assert.deepEqual(await app.send(request), { ok: false, code: "site_api_unavailable", stage: "prepare" });
  revealStatus = 403;
  assert.deepEqual(await app.send(request), { ok: false, code: "key_verification_required", stage: "prepare" });
});

test("creates a dedicated single-group OpenAI key once and recovers by the exact group and name", async () => {
  const group = { group_key: "gpt-fast", display_name: "GPT Fast", selectable: true };
  const digest = createHash("sha256").update("42").digest("hex");
  const keyName = "model-check-0123456789abcdef01234567";
  let keys = [];
  let creates = 0;
  let timeoutAfterCreate = true;
  const app = harness({ routes: {
    "/api/user/channel-groups": { success: true, channels: [group] },
    "/api/user/apikeys": options => ({ ok: true, status: 200, async json() {
      if (options.method === "POST") {
        creates += 1;
        const body = JSON.parse(options.body);
        assert.deepEqual(body, { name: keyName, protocol: "openai", channel: "gpt-fast" });
        keys = [{ id: 71, name: keyName, channel: "gpt-fast", protocol: "openai", isActive: true,
          accessPolicy: null, expiresAt: null }];
        if (timeoutAfterCreate) throw new Error("response timed out after remote create");
        return { success: true, data: { id: 71 } };
      }
      return { success: true, data: keys };
    } }),
    "/api/user/apikeys/71/reveal": { success: true, data: { key: "sk-nexo-created-fixture" } },
  } });
  const request = { action: "prepare", account_id: "browser:nexotoken:" + digest, official_account_id: "42",
    group_id: "gpt-fast", official_id: "gpt-fast", name: keyName, recovery_only: false };
  assert.deepEqual(await app.send(request), { ok: false, code: "create_uncertain", stage: "prepare" });
  assert.equal(creates, 1);
  timeoutAfterCreate = false;
  assert.deepEqual(await app.send({ ...request, recovery_only: true }), {
    ok: true, key: { id: "71", group_id: "gpt-fast", name: keyName, usable: true }, secret: "sk-nexo-created-fixture",
  });
  assert.equal(creates, 1);
  assert.equal(app.calls.find(call => call.url.endsWith("/71/reveal")).options.method, "POST");

  keys = [];
  assert.deepEqual(await app.send({ ...request, recovery_only: true }), { ok: false, code: "create_uncertain", stage: "prepare" });
  assert.equal(creates, 1);
  keys = [{ id: 71, name: keyName, channel: "gpt-fast", protocol: "openai", isActive: true,
    accessPolicy: null, expiresAt: null }];
  assert.deepEqual(await app.send(request), {
    ok: true, key: { id: "71", group_id: "gpt-fast", name: keyName, usable: true }, secret: "sk-nexo-created-fixture",
  });
  assert.equal(creates, 1);
});

test("accepts only the NexoToken site bridge and list action", async () => {
  const app = harness();
  assert.equal(await app.send({ site_id: "newapi" }), null);
  assert.deepEqual(await app.send({ action: "prepare" }), { ok: false, code: "invalid_request" });
  assert.equal(app.calls.length, 0);
});

test("NexoToken rechecks account but reuses validated directories within the operation", async () => {
  const app = harness({ controlled: true, routes: {
    "/api/user/channel-groups": { success: true, channels: [] },
    "/api/models/config": { success: true, models: [] },
    "/api/user/apikeys": { success: true, data: [] },
  } });
  for (const operation_id of ["first", "first", "second"]) {
    assert.equal((await app.send({ operation_id, refresh_groups: false })).ok, true);
  }
  assert.equal(app.calls.length, 9);
  assert.equal(app.calls.filter(call => call.url.endsWith("/auth/verify")).length, 3);
});

test("only marketplace needs a uniform quote before preparing a Key", async () => {
  const market = { group_key: "marketplace", display_name: "改名的商家渠道", selectable: true };
  const channels = [market, { ...market, group_key: "ordinary", display_name: "商家渠道" }];
  const catalog = { success: true, models: [] };
  const app = harness({ routes: {
    "/api/user/channel-groups": { success: true, channels },
    "/api/models/config": catalog,
    "/api/user/apikeys": { success: true, data: [
      { id: 42, channel: "marketplace", name: "model-check-market", protocol: "openai", isActive: true },
    ] },
  } });
  for (const values of [[], [1, 2], [null], ["1"], [-1], [1e10], [1e-9], [1, undefined]]) {
    catalog.models = values.map(platform_group_multiplier => ({ group_key: "marketplace", platform_group_multiplier }));
    for (const options of [{}, { batch: true }, { model_evidence: true }]) {
      const result = await app.send(options);
      assert.deepEqual(result.groups.map(g => g.id), ["ordinary"]);
      assert.deepEqual(result.present_groups.map(g => g.id), ["marketplace", "ordinary"]);
      assert.deepEqual(result.blocked_groups, [{ id: "marketplace", name: market.display_name, code: "marketplace_multiplier_unavailable" }]);
      assert.equal(result.keys[0].usable, false);
    }
  }
  for (const rate of [0, 0.25, 1e-8]) {
    catalog.models = [rate, rate].map(platform_group_multiplier => ({ group_key: "marketplace", platform_group_multiplier }));
    const result = await app.send({ batch: true });
    assert.equal(result.groups[0].multiplier, rate);
    assert.deepEqual(result.blocked_groups, []);
    assert.equal(result.keys[0].usable, true);
  }
  market.selectable = false;
  catalog.models = [];
  assert.equal((await app.send({ batch: true })).blocked_groups[0].code, "group_prerequisite");
  assert.ok(app.calls.every(call => call.options.method === "GET"));
});

test("device verification rejection stops NexoToken quote reads without requesting keys", async () => {
  const app = harness({ routes: { "/api/auth/verify": () =>
    Response.json({ success: false, error: { code: "DEVICE_ORIGIN_INVALID" } }, { status: 403 }) } });
  assert.deepEqual(await app.send({ quote_only: true }), { ok: false, code: "device_verification_required", stage: "account" });
  assert.equal(app.calls.length, 1);
});

function base64URL(value) {
  return Buffer.from(value).toString("base64url");
}

function deviceToken({ userId = 42, deviceId = "ac56be57-5078-4448-b9fe-f47b7a30194" } = {}) {
  const header = base64URL(JSON.stringify({ alg: "HS256", typ: "JWT" }));
  const payload = base64URL(JSON.stringify({
    userStyle: "default", username: "fixture", status: 1, id: userId, userId, sessionType: "remembered-device",
    deviceId, sessionStartedAt: Date.now() - 60000, iat: Math.floor(Date.now() / 1000),
    exp: Math.floor(Date.now() / 1000) + 3600,
  }));
  return `${header}.${payload}.fixture`;
}

function deviceRecordKey(userId, deviceId) {
  return `device:${origin}:${userId}:${deviceId}`;
}

function deviceIndexedDB(record) {
  const reads = [];
  return {
    reads,
    open(name, version) {
      const request = {};
      setTimeout(() => {
        if (name !== "nexo-remembered-device-v1" || version !== 1) {
          request.error = new Error("unexpected device database");
          request.onerror?.();
          return;
        }
        request.result = {
          objectStoreNames: { contains: store => store === "keys" },
          close() {},
          transaction(store, mode) {
            const transaction = { objectStore() { return { get(id) {
              reads.push([store, mode, id]);
              const lookup = {};
              setTimeout(() => {
                lookup.result = record(id);
                lookup.onsuccess?.();
                setTimeout(() => transaction.oncomplete?.(), 0);
              }, 0);
              return lookup;
            } }; } };
            return transaction;
          },
        };
        request.onsuccess?.();
      }, 0);
      return request;
    },
  };
}

async function deviceSigningKeys() {
  const generated = await webcrypto.subtle.generateKey({ name: "ECDSA", namedCurve: "P-256" }, true, ["sign", "verify"]);
  const publicKey = await webcrypto.subtle.importKey("jwk", await webcrypto.subtle.exportKey("jwk", generated.publicKey),
    { name: "ECDSA", namedCurve: "P-256" }, true, ["verify"]);
  const privateKey = await webcrypto.subtle.importKey("jwk", await webcrypto.subtle.exportKey("jwk", generated.privateKey),
    { name: "ECDSA", namedCurve: "P-256" }, false, ["sign"]);
  return { privateKey, publicKey };
}

function deviceFixture(userId, deviceId, privateKey) {
  const id = deviceRecordKey(userId, deviceId);
  const storage = deviceIndexedDB(key => key === id ? { id, origin, account: String(userId), deviceId, privateKey } : undefined);
  return { id, storage };
}

function challengeRoute(counters = {}) {
  return () => {
    counters.challenges = (counters.challenges || 0) + 1;
    const now = Date.now();
    return Response.json({ success: true, data: { purpose: "request", nonce: "nonce_0123456789abcdef",
      serverTime: now, expiresAt: now + 30000 } });
  };
}

async function verifyDeviceProof(proof, publicKey) {
  const [header, payload, signature] = proof.split(".");
  assert.deepEqual(JSON.parse(Buffer.from(header, "base64url")),
    { alg: "ES256", typ: "nexo-device-proof+jwt" });
  const ok = await webcrypto.subtle.verify({ name: "ECDSA", hash: "SHA-256" }, publicKey,
    Buffer.from(signature, "base64url"), new TextEncoder().encode(header + "." + payload));
  assert.equal(ok, true);
  return JSON.parse(Buffer.from(payload, "base64url"));
}

test("quote checks attach NexoToken device proof and origin headers from the remembered device", async () => {
  const token = deviceToken();
  const { privateKey, publicKey } = await deviceSigningKeys();
  const { id, storage } = deviceFixture(42, "ac56be57-5078-4448-b9fe-f47b7a30194", privateKey);
  const counters = {};
  const app = harness({ token, indexedDB: storage, routes: {
    "/api/auth/devices/challenge": challengeRoute(counters),
    "/api/user/channel-groups": { success: true, channels: [
      { group_key: "gpt-fast", display_name: "GPT Fast", selectable: true },
    ] },
    "/api/models/config": { success: true, models: [
      { group_key: "gpt-fast", model_id: "gpt-6.2-astra", platform_group_multiplier: 0.25 },
    ] },
  } });
  const result = await app.send({ quote_only: true });
  assert.equal(result.ok, true);
  const challenges = app.calls.filter(call => new URL(call.url).pathname === "/api/auth/devices/challenge");
  const apiCalls = app.calls.filter(call => new URL(call.url).pathname !== "/api/auth/devices/challenge");
  assert.equal(challenges.length, 1);
  assert.equal(counters.challenges, 1);
  assert.equal(challenges[0].options.method, "POST");
  assert.equal(challenges[0].options.body, JSON.stringify({ purpose: "request", deviceId: "ac56be57-5078-4448-b9fe-f47b7a30194" }));
  assert.equal(challenges[0].options.headers.Accept, "application/json");
  assert.equal(challenges[0].options.headers["Content-Type"], "application/json");
  assert.equal(Object.keys(challenges[0].options.headers).length, 2);
  assert.equal(storage.reads.length, 3);
  assert.deepEqual(storage.reads[0], ["keys", "readonly", id]);
  assert.deepEqual(apiCalls.map(call => new URL(call.url).pathname), [
    "/api/auth/verify", "/api/user/channel-groups", "/api/models/config",
  ]);
  const jtis = new Set();
  for (const call of apiCalls) {
    assert.equal(call.options.headers["X-Nexo-Device-Origin"], origin);
    const proof = call.options.headers["X-Nexo-Device-Proof"];
    assert.equal(typeof proof, "string");
    const payload = await verifyDeviceProof(proof, publicKey);
    assert.equal(payload.nonce, "nonce_0123456789abcdef");
    assert.equal(payload.purpose, "request");
    assert.equal(payload.origin, origin);
    assert.equal(payload.method, "GET");
    assert.equal(payload.target, new URL(call.url).pathname);
    assert.equal(payload.ath, createHash("sha256").update(token).digest("hex"));
    assert.equal(payload.bodyHash, undefined);
    assert.match(payload.jti, /^[A-Za-z0-9_-]{32}$/);
    assert.ok(payload.exp > payload.iat && payload.exp - payload.iat <= 55);
    jtis.add(payload.jti);
  }
  assert.equal(jtis.size, 3);
});

test("NexoToken write requests sign their exact JSON body", async () => {
  const token = deviceToken();
  const { privateKey, publicKey } = await deviceSigningKeys();
  const { storage } = deviceFixture(42, "ac56be57-5078-4448-b9fe-f47b7a30194", privateKey);
  const group = { group_key: "gpt-fast", display_name: "GPT Fast", selectable: true };
  const keyName = "model-check-0123456789abcdef01234567";
  let keys = [];
  const app = harness({ token, indexedDB: storage, routes: {
    "/api/auth/devices/challenge": challengeRoute(),
    "/api/user/channel-groups": { success: true, channels: [group] },
    "/api/models/config": { success: true, models: [] },
    "/api/user/apikeys": options => {
      if (options.method === "POST") {
        keys = [{ id: 71, name: keyName, channel: "gpt-fast", protocol: "openai", isActive: true,
          accessPolicy: null, expiresAt: null }];
        return Response.json({ success: true, data: { id: 71 } });
      }
      return Response.json({ success: true, data: keys });
    },
    "/api/user/apikeys/71/reveal": { success: true, data: { key: "sk-nexo-created-fixture" } },
  } });
  const digest = createHash("sha256").update("42").digest("hex");
  const result = await app.send({ action: "prepare", operation_id: "device-post",
    account_id: "browser:nexotoken:" + digest, official_account_id: "42", group_id: "gpt-fast",
    official_id: "gpt-fast", name: keyName, recovery_only: false });
  assert.equal(result.ok, true);
  const create = app.calls.find(call => new URL(call.url).pathname === "/api/user/apikeys" && call.options.method === "POST");
  assert.ok(create);
  const createPayload = await verifyDeviceProof(create.options.headers["X-Nexo-Device-Proof"], publicKey);
  assert.equal(createPayload.method, "POST");
  assert.equal(createPayload.target, "/api/user/apikeys");
  assert.equal(createPayload.bodyHash, createHash("sha256").update(create.options.body).digest("hex"));
  const reveal = app.calls.find(call => call.url.endsWith("/71/reveal"));
  assert.ok(reveal);
  const revealPayload = await verifyDeviceProof(reveal.options.headers["X-Nexo-Device-Proof"], publicKey);
  assert.equal(revealPayload.method, "POST");
  assert.equal(revealPayload.target, "/api/user/apikeys/71/reveal");
  assert.equal(revealPayload.bodyHash, createHash("sha256").update("").digest("hex"));
  assert.equal(reveal.options.headers["X-Nexo-Device-Origin"], origin);
});

test("sessions without a remembered device continue without device headers", async () => {
  const app = harness({ routes: {
    "/api/user/channel-groups": { success: true, channels: [] },
    "/api/models/config": { success: true, models: [] },
  } });
  assert.equal((await app.send({ quote_only: true })).ok, true);
  assert.equal(app.calls.some(call => call.url.includes("/devices/challenge")), false);
  for (const call of app.calls) {
    assert.equal(call.options.headers["X-Nexo-Device-Proof"], undefined);
    assert.equal(call.options.headers["X-Nexo-Device-Origin"], undefined);
  }
});

test("a remembered-device session without its local device key reports device verification", async () => {
  const token = deviceToken();
  const app = harness({ token, indexedDB: deviceIndexedDB(() => undefined) });
  assert.deepEqual(await app.send({ quote_only: true }),
    { ok: false, code: "device_verification_required", stage: "account" });
  assert.equal(app.calls.length, 0);
});

test("a rejected device challenge stops NexoToken requests", async () => {
  const token = deviceToken();
  const { privateKey } = await deviceSigningKeys();
  const { storage } = deviceFixture(42, "ac56be57-5078-4448-b9fe-f47b7a30194", privateKey);
  const app = harness({ token, indexedDB: storage, routes: {
    "/api/auth/devices/challenge": () => Response.json({ success: false,
      error: { code: "DEVICE_PROOF_INVALID" } }, { status: 401 }),
  } });
  assert.deepEqual(await app.send({ quote_only: true }),
    { ok: false, code: "device_verification_required", stage: "account" });
  assert.equal(app.calls.length, 1);
  assert.equal(new URL(app.calls[0].url).pathname, "/api/auth/devices/challenge");
});
