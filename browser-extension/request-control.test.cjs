"use strict";

const assert = require("node:assert/strict");
const { readFileSync } = require("node:fs");
const { test } = require("node:test");
const { createContext, runInContext } = require("node:vm");

const source = readFileSync(require.resolve("./request-control.js"), "utf8");

function control(fetchImpl) {
  const context = createContext({
    URL, Response, AbortController, DOMException, clearTimeout,
    location: { href: "https://relay.example/keys" },
    fetch: (input, init) => fetchImpl(new URL(input, "https://relay.example/").href, init),
    setTimeout(callback, milliseconds) {
      if (milliseconds === 1000) { queueMicrotask(callback); return 0; }
      return setTimeout(callback, milliseconds);
    },
  });
  runInContext(source, context);
  return context.relaygaugeRequestControl;
}

test("reuses valid directory responses in one task and clears cache for a new task", async () => {
  let calls = 0;
  const requests = control(async () => Response.json({ count: ++calls, code: 0, data: [] }));
  requests.begin("task-a", true);
  const cacheIf = async response => (await response.json()).code === 0;
  await requests.fetch("https://relay.example/api/user/self/groups", { cacheIf });
  await requests.fetch("https://relay.example/api/user/self/groups", { cacheIf });
  assert.equal(calls, 1);
  requests.begin("task-b", true);
  await requests.fetch("https://relay.example/api/user/self/groups", { cacheIf });
  assert.equal(calls, 2);
});

test("reads explicit remaining-quota reset headers", () => {
  const requests = control(async () => new Response(null));
  const until = Math.floor(Date.now() / 1000) + 90;
  assert.ok(requests.quotaReset(new Response(null, { headers: {
    "X-RateLimit-Remaining": "0", "X-RateLimit-Reset": String(until),
  } })).delay > 0);
  const absent = requests.quotaReset(new Response(null, { headers: {
    "X-RateLimit-Remaining": "1", "X-RateLimit-Reset": String(until),
  } }));
  assert.equal(absent.valid, false);
  assert.equal(absent.delay, 0);
});

test("serializes actual network requests and fixes NexoToken paths", async () => {
  const paths = [];
  let active = 0;
  let maximumActive = 0;
  const requests = control(async input => {
    paths.push(new URL(input).pathname);
    active += 1;
    maximumActive = Math.max(maximumActive, active);
    await Promise.resolve();
    active -= 1;
    return Response.json({ success: true, data: [] });
  });
  requests.begin("task", true);
  for (const path of ["/api/user/channel-groups", "/api/models/config", "/api/user/apikeys"]) {
    const first = await requests.fetch(path, { cacheIf: async response => (await response.json()).success });
    const second = await requests.fetch(path, { cacheIf: async response => (await response.json()).success });
    assert.equal(first.status, second.status);
  }
  assert.equal(paths.length, 3);
  assert.equal(maximumActive, 1);
});

test("returns 429 without retrying, retries other temporary reads once, and never retries writes", async () => {
  let limitedCalls = 0;
  const limited = control(async () => {
    limitedCalls += 1;
    return limitedCalls === 1
      ? new Response("limited", { status: 429, headers: { "Retry-After": "0" } })
      : Response.json({ ok: true });
  });
  const result = await limited.fetch("https://relay.example/api/user/self/groups");
  assert.equal(result.status, 429);
  assert.equal(limitedCalls, 1);

  let failedCalls = 0;
  const temporary = control(async () => {
    failedCalls += 1;
    return new Response("temporary", { status: failedCalls === 1 ? 503 : 200 });
  });
  await temporary.fetch("https://relay.example/api/user/self/groups");
  assert.equal(failedCalls, 2);

  let writeCalls = 0;
  const write = control(async () => {
    writeCalls += 1;
    return new Response("uncertain", { status: 503 });
  });
  await write.fetch("https://relay.example/api/user/apikeys", { method: "POST" });
  assert.equal(writeCalls, 1);
});

test("a final 429 cancels queued site requests and obeys Retry-After limits", async () => {
  const calls = [];
  const requests = control(async input => {
    calls.push(new URL(input).pathname);
    return new Response("limited", { status: 429, headers: { "Retry-After": "120" } });
  });
  requests.begin("task", true);
  const first = requests.fetch("/api/v1/groups/available");
  const second = requests.fetch("/api/v1/groups/rates");
  const response = await first;
  assert.equal(response.status, 429);
  await assert.rejects(second, error => error.code === "site_rate_limited");
  assert.deepEqual(calls, ["/api/v1/groups/available"]);
  assert.equal(requests.retryDelay(new Response("", { status: 429, headers: { "Retry-After": "120" } })), 120000);
});

test("cancellation aborts an in-flight read and prevents queued requests", async () => {
  const calls = [];
  const requests = control((input, init) => new Promise((resolve, reject) => {
    calls.push(new URL(input).pathname);
    init.signal.addEventListener("abort", () => reject(init.signal.reason), { once: true });
  }));
  requests.begin("task", true);
  const first = requests.fetch("/api/v1/groups/available");
  const second = requests.fetch("/api/v1/groups/rates");
  const firstRejected = assert.rejects(first, error => error.name === "AbortError");
  const secondRejected = assert.rejects(second, error => error.name === "AbortError");
  await new Promise(resolve => setImmediate(resolve));
  requests.clear("task");
  await Promise.all([firstRejected, secondRejected]);
  assert.deepEqual(calls, ["/api/v1/groups/available"]);
});

test("waits in the queue before starting the network request timeout", async () => {
  const starts = [];
  let release;
  const requests = control(async input => {
    starts.push(new URL(input).pathname);
    if (starts.length === 1) await new Promise(resolve => { release = resolve; });
    return Response.json({ ok: true });
  });
  requests.begin("task", true);
  const first = requests.fetch("/first", { requestTimeoutMs: 10000 });
  const second = requests.fetch("/second", { requestTimeoutMs: 10 });
  await new Promise(resolve => setImmediate(resolve));
  assert.deepEqual(starts, ["/first"]);
  await new Promise(resolve => setTimeout(resolve, 30));
  release();
  await Promise.all([first, second]);
  assert.deepEqual(starts, ["/first", "/second"]);
});

test("does not cache business failures and invalidates key lists after writes", async () => {
  let calls = 0;
  const requests = control(async () => Response.json({ success: ++calls > 1 }));
  requests.begin("task", true);
  const cacheIf = async response => (await response.json()).success;
  await requests.fetch("/api/user/channel-groups", { cacheIf });
  await requests.fetch("/api/user/channel-groups", { cacheIf });
  assert.equal(calls, 2);

  let keys = 0;
  const keyRequests = control(async (_input, init) => {
    if (init.method === "POST") return new Response("{}", { status: 200 });
    return Response.json({ count: ++keys });
  });
  keyRequests.begin("key-task", true);
  const initial = await keyRequests.fetch("/api/user/apikeys", { cacheIf: () => true });
  const before = await initial.json();
  await keyRequests.fetch("/api/user/apikeys", { method: "POST" });
  const after = await keyRequests.fetch("/api/user/apikeys", { cacheIf: () => true });
  assert.equal(before.count, 1);
  assert.equal((await after.json()).count, 2);
});

test("aborts reads on their request timeout and retries with a fresh timeout", async () => {
  let calls = 0;
  const signals = [];
  const requests = control(async (_input, init) => {
    calls += 1;
    signals.push(init.signal);
    if (calls === 1) await new Promise((_, reject) => init.signal.addEventListener("abort", () => reject(init.signal.reason)));
    return Response.json({ ok: true });
  });
  requests.begin("task", true);
  const stats = {};
  const result = await requests.fetch("/api/v1/groups/available", { requestTimeoutMs: 10, stats });
  assert.equal(result.status, 200);
  assert.equal(calls, 2);
  assert.notEqual(signals[0], signals[1]);
  assert.equal(stats.network_calls, 2);
  assert.equal(stats.retries, 1);
});

test("does not cache Key details or unrelated endpoints", async () => {
  let calls = 0;
  const requests = control(async () => Response.json({ call: ++calls }));
  requests.begin("task", true);
  await requests.fetch("https://relay.example/api/user/apikeys/17");
  await requests.fetch("https://relay.example/api/user/apikeys/17");
  assert.equal(calls, 2);
});

test("separates queries and accounts and requires explicit validation", async () => {
  let calls = 0;
  const requests = control(async () => Response.json({ call: ++calls }));
  requests.begin("task");
  requests.bindAccount("a");
  const read = page => requests.fetch("/api/v1/keys?page=" + page, { cacheIf: () => true });
  await Promise.all([read(1), read(1), read(2)]);
  assert.equal(calls, 2);
  requests.bindAccount("b");
  await read(1);
  await requests.fetch("/api/v1/keys?page=1");
  assert.equal(calls, 4);
});

test("invalid Retry-After does not trigger an automatic retry", async () => {
  let calls = 0;
  const requests = control(async () => {
    calls++;
    return new Response(null, { status: 429, headers: { "Retry-After": "invalid" } });
  });
  const stats = {};
  await requests.fetch("/api/v1/keys", { stats });
  assert.equal(requests.finish({ ok: true }).code, "site_rate_limited");
  assert.equal(stats.wait_ms, 0);
  assert.equal(calls, 1);
  assert.ok(stats.retry_until > Date.now());
});

test("business throttling codes halt the task even without HTTP 429", async () => {
  for (const code of [429, "429", "AUTH_SESSION_ISSUANCE_LIMIT", "rate_limit_exceeded"]) {
    const requests = control(async () => Response.json({ code }));
    await requests.fetch("/api/user/self");
    assert.equal(requests.finish({ ok: true }).code, "site_rate_limited");
  }
});

test("prepares fresh headers for every network attempt and does not retry coded preparation failures", async () => {
  const seen = [];
  let attempt = 0;
  const requests = control(async (input, init) => {
    seen.push(init.headers["X-Proof"]);
    attempt += 1;
    return new Response("temporary", { status: attempt === 1 ? 503 : 200 });
  });
  requests.begin("task", true);
  let proof = 0;
  const response = await requests.fetch("https://relay.example/api/models/config", {
    headers: { "X-Proof": "static" },
    prepareHeaders: () => ({ "X-Proof": "proof-" + (++proof) }),
  });
  assert.equal(response.status, 200);
  assert.deepEqual(seen, ["proof-1", "proof-2"]);

  let calls = 0;
  const denied = control(async () => {
    calls += 1;
    return Response.json({ ok: true });
  });
  denied.begin("task", true);
  await assert.rejects(denied.fetch("https://relay.example/api/models/config", {
    prepareHeaders: () => { throw Object.assign(new Error("device"), { code: "device_verification_required" }); },
  }), error => error.code === "device_verification_required");
  assert.equal(calls, 0);
});
