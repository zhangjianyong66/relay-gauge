"use strict";

const assert = require("node:assert/strict");
const { createHash, webcrypto } = require("node:crypto");
const { readFileSync } = require("node:fs");
const { test } = require("node:test");
const { createContext, runInContext } = require("node:vm");

const source = readFileSync(require.resolve("./worker.js"), "utf8");
const debugSource = readFileSync(require.resolve("./debug-log.js"), "utf8");
const debugLogsKey = "relaygauge-debug-logs";
const workspace = "https://workbench.example/";
const neko = { site_id: "neko", origin: "https://www.999555999.com" };
const shuai = { site_id: "shuai", origin: "https://api.shuaiapi.com" };
const nexotoken = { site_id: "nexotoken", origin: "https://www.nexotoken.net" };
const generic = { site_id: "newapi", origin: "https://relay.example" };
const account = { account_id: "browser:aff:" + "a".repeat(64), official_account_id: "42" };
const group = { id: "Text", official_id: "13", name: "Text" };
const shuaiAccount = { account_id: "browser:shuai:" + "b".repeat(64), official_account_id: "43" };
const shuaiGroup = { id: "Shuai Text", official_id: "Shuai Text", name: "Shuai Text" };

function listing(forAccount, forGroup) {
  return { ok: true, ...forAccount, catalog_complete: true, present_groups: [forGroup],
    groups: [{ ...forGroup, multiplier: 1 }], keys: [] };
}

const defaultMatches = [workspace + "*", "https://secondary.workbench.example/*",
  "http://127.0.0.1:8769/*", "http://127.0.0.1:29081/*"];

function browser(workspaceURL = workspace, matches = defaultMatches) {
  const workbench = { id: 1, url: workspaceURL, documentId: "workspace", status: "complete" };
  const sender = {
    origin: new URL(workspaceURL).origin, url: workspaceURL, frameId: 0, documentLifecycle: "active",
    tab: { id: workbench.id, windowId: 7 }, documentId: workbench.documentId,
  };
  const tabs = new Map([[workbench.id, workbench]]);
  const sessionStorage = new Map();
  const grants = new Map();
  const openedTabs = [];
  const injected = [];
  const messages = [];
  let onRemoved;
  let onCommitted;
  let external;
  const internal = [];
  let permitted = false;
  let fixedPermission = true;
  let nextTab = workbench.id + 1;
  let list = { ok: true, ...account, groups: [], keys: [], catalog_complete: true, present_groups: [] };
  let prepare;
  let waitForCreate;
  let debugStorageFailure;
  let siteOperationFailure;
  const storage = values => ({
    async get(key) {
      if (key === debugLogsKey && debugStorageFailure === "get") throw new Error("storage read failed");
      return Object.fromEntries([...values].filter(([name]) => key === null || name === key));
    },
    async set(records) {
      if (debugLogsKey in records && debugStorageFailure === "set") throw new Error("storage write failed");
      for (const [name, value] of Object.entries(records)) values.set(name, value);
    },
    async remove(keys) { for (const key of [].concat(keys)) values.delete(key); },
  });
  const environment = {
    URL, TextEncoder, crypto: webcrypto,
    chrome: {
      runtime: {
        getManifest: () => ({
          ...require("./manifest.json"),
          externally_connectable: { matches },
        }),
        getURL: path => "chrome-extension://test/" + path,
        id: "test", onMessage: { addListener(callback) { internal.push(callback); } },
        onMessageExternal: { addListener(callback) { external = callback; } },
      },
      permissions: {
        async contains({ origins }) {
          return [neko, shuai, nexotoken].some(site => origins.includes(site.origin + "/*")) ? fixedPermission : permitted;
        },
        onRemoved: { addListener() {} },
      },
      storage: { session: storage(sessionStorage), local: storage(grants) },
      tabs: {
        async create(options) {
          const id = nextTab++;
          const tab = { id, documentId: "official-" + id, status: "loading", ...options };
          tabs.set(id, tab);
          openedTabs.push(tab);
          await waitForCreate?.(tab);
          return tab;
        },
        async get(id) {
          if (!tabs.has(id)) throw new Error("tab closed");
          return tabs.get(id);
        },
        async update(id, update) { Object.assign(tabs.get(id), update); },
        async sendMessage(id, message) {
          messages.push({ id, message });
          if (message.type === "relaygauge-site" && siteOperationFailure === "dispatch") {
            throw new Error("Could not establish connection. Receiving end does not exist.");
          }
          if (message.action === "list") return typeof list === "function" ? list(id, message) : list;
          if (prepare) return prepare(id, message);
          return { ok: true, key: { id: "6", name: message.name, group_id: message.group_id, usable: true } };
        },
        async remove(id) {
          if (!tabs.delete(id)) throw new Error("tab closed");
          onRemoved(id);
        },
        onRemoved: { addListener(callback) { onRemoved = callback; } },
      },
      scripting: {
        async executeScript({ target }) {
          injected.push(target);
          if (siteOperationFailure === "injection") throw new Error("Could not load file: request-control.js");
          return [{ documentId: tabs.get(target.tabId).documentId }];
        },
      },
      webNavigation: {
        async getFrame({ tabId }) {
          const tab = tabs.get(tabId);
          return tab && { documentId: tab.documentId, url: tab.url, documentLifecycle: "active" };
        },
        onCommitted: { addListener(callback) { onCommitted = callback; } },
      },
    },
  };
  function restartWorker() {
    internal.length = 0;
    const context = createContext({
      setTimeout, clearTimeout,
      ...environment,
      importScripts(path) {
        if (path === "desktop.js") return;
        assert.equal(path, "debug-log.js");
        runInContext(debugSource, context);
      },
    });
    runInContext(source, context);
  }
  restartWorker();
  const settle = () => new Promise(resolve => setImmediate(resolve));
  const sendInternal = (message, who) => new Promise((resolve, reject) => {
    if (!internal.some(callback => callback(message, who, resolve))) reject(new Error("message rejected"));
  });
  const send = (action, data = {}, who = sender) => new Promise((resolve, reject) => {
    const listened = external({ type: "relaygauge-browser-relay", action, ...data }, who,
      response => resolve(JSON.parse(JSON.stringify(response))));
    if (!listened) reject(new Error("message rejected"));
  });
  return {
    send, sendInternal, tabs, openedTabs, injected, messages, sessionStorage, settle, restartWorker,
    debugLogs() { return JSON.parse(JSON.stringify(grants.get(debugLogsKey) || [])); },
    failDebugStorage(action) { debugStorageFailure = action; },
    workspaceSender() { return { ...sender, documentId: workbench.documentId }; },
    authorize(action, tab, recovery = false) {
      return sendInternal({
        type: "relaygauge-site-authorization", action, workspace_tab_id: workbench.id, recovery,
      }, { id: "test", url: tab.url, frameId: 0, documentLifecycle: "active", tab });
    },
    setList(response) { list = response; },
    setPrepare(response) { prepare = response; },
    failSiteOperation(stage) { siteOperationFailure = stage; },
    setCreateWait(wait) { waitForCreate = wait; },
    denyKnownSite() { fixedPermission = false; },
    allowKnownSite() { fixedPermission = true; },
    allowGenericHost() { permitted = true; },
    grant(hostPermission) {
      grants.set("site-grant:" + generic.origin, "https://relay.example/*");
      permitted = hostPermission;
    },
    async remove(tab) {
      tabs.delete(tab.id);
      onRemoved(tab.id);
      await settle();
    },
    async navigateWorkspace() {
      workbench.documentId = "new-workspace";
      onCommitted({ tabId: workbench.id, frameId: 0, documentId: workbench.documentId });
      await settle();
    },
  };
}

test("debug logging stores response shapes and known metadata without arbitrary text", async () => {
  const app = browser();
  const sender = { id: "test", url: generic.origin + "/keys", frameId: 0 };
  const operationID = webcrypto.randomUUID();
  const sentinel = "fixture-private-value";
  let contentMessage;
  const content = createContext({ chrome: { runtime: { sendMessage(message) { contentMessage = message; } } } });
  runInContext(debugSource, content);
  content.relaygaugeDebugLog({
    operation_id: operationID, event: "request", method: "POST", stage: "request",
    path: "/api/user/auth/refresh?session=" + sentinel, duration_ms: 17, status: 200,
    result: "unexpected response: " + sentinel,
    request_data: JSON.stringify({ authorization: sentinel }),
    response_data: {
      access_token: sentinel, session: { sid: sentinel },
      message: "session value was " + sentinel, items: [sentinel], [sentinel]: true,
    },
  });
  assert.equal(JSON.stringify(contentMessage).includes(sentinel), false);
  await app.sendInternal(contentMessage, sender);
  await app.sendInternal({
    type: "relaygauge-debug-log", operation_id: operationID, event: "request",
    stage: sentinel, result: sentinel, path: "/" + sentinel,
    request_data: { type: "object", fields: 2, data: sentinel, [sentinel]: 1 },
    response_data: { type: "string", text: sentinel },
  }, sender);
  const logs = app.debugLogs();
  assert.equal(logs.length, 2);
  assert.equal(JSON.stringify(logs).includes(sentinel), false);
  assert.deepEqual(logs[0].request_data, { type: "string" });
  assert.deepEqual(logs[0].response_data, { type: "object", fields: 5, items: 1 });
  assert.equal(logs[0].result, "failed");
  assert.equal(logs[0].path, "/api/user/auth/refresh");
  assert.equal(logs[0].stage, "account");
  assert.equal(logs[0].status, 200);
  assert.deepEqual(logs[1].request_data, { type: "object", fields: 2 });
  assert.deepEqual(logs[1].response_data, { type: "string" });
  assert.equal(logs[1].path, undefined);
});

test("derives request stages from the allowlisted endpoint and method", async () => {
  const app = browser();
  const sender = { id: "test", url: generic.origin + "/keys", frameId: 0 };
  const routes = [
    ["GET", "/api/v1/groups/available", "groups"],
    ["GET", "/api/v1/model-square/catalog", "models"],
    ["GET", "/api/v1/keys", "keys"],
    ["POST", "/api/v1/keys", "prepare"],
    ["GET", "/api/v1/keys/123", "prepare"],
    ["POST", "/api/token/search", "keys"],
  ];
  for (const [method, path] of routes) {
    await app.sendInternal({
      type: "relaygauge-debug-log", operation_id: webcrypto.randomUUID(), event: "request",
      stage: "request", method, path, result: "success",
    }, sender);
  }
  assert.deepEqual(app.debugLogs().map(entry => entry.stage), routes.map(([, , stage]) => stage));
  assert.equal(app.debugLogs()[4].path, "/api/v1/keys/:id");
});

test("debug storage read and write failures leave listing and Key preparation usable", async () => {
  const app = browser();
  const opened = await app.send("open", neko);
  app.openedTabs.at(-1).status = "complete";
  app.setList(listing(account, group));
  const session = { ...neko, session: opened.session };

  app.failDebugStorage("get");
  assert.equal((await app.send("list", session)).ok, true);
  await app.settle();
  assert.equal(app.debugLogs().length, 0);

  app.failDebugStorage("set");
  const prepared = await app.send("prepare", {
    ...session, ...account, group_id: group.id, official_id: group.official_id,
    name: "relaygauge-" + "b".repeat(24), secret: "sk-" + "c".repeat(64),
  });
  assert.equal(prepared.ok, true);
  assert.equal(app.messages.at(-1).message.action, "prepare");
  await app.settle();
  assert.equal(app.debugLogs().length, 0);

  app.failDebugStorage();
  assert.equal((await app.send("list", session)).ok, true);
  app.setList(() => { throw new Error("fixture-private-exception-text"); });
  assert.equal((await app.send("list", session)).code, "site_api_unavailable");
  await app.settle();
  assert.deepEqual(app.debugLogs().map(entry => entry.result), [
    "list", "success", "list", "site_api_unavailable", "site_api_unavailable",
  ]);
});

test("the same import ID is used after the service worker restarts and across Key preparation", async () => {
  const app = browser();
  const opened = await app.send("open", neko);
  const session = { ...neko, session: opened.session };
  app.openedTabs.at(-1).status = "complete";
  app.setList(listing(account, group));

  assert.equal((await app.send("list", session)).ok, true);
  const operationID = app.messages.at(-1).message.operation_id;
  assert.match(operationID, /^[0-9a-f-]{36}$/);
  assert.notEqual(operationID, opened.session);
  await app.settle();
  app.restartWorker();
  const resumed = await app.send("resume", session);
  assert.equal(resumed.ok, true);
  assert.notEqual(resumed.session, opened.session);
  assert.equal((await app.send("prepare", {
    ...session, session: resumed.session, ...account, group_id: group.id, official_id: group.official_id,
    name: "relaygauge-" + "b".repeat(24), secret: "sk-" + "c".repeat(64),
  })).ok, true);
  assert.equal(app.messages.at(-1).message.operation_id, operationID);
  await app.settle();
  assert.deepEqual(app.debugLogs().map(entry => entry.operation_id), Array(4).fill(operationID));
});

test("batch requires existing authorization and never starts the interactive grant flow", async () => {
  const app = browser();
  assert.deepEqual(await app.send("hello"), {
    ok: true, version: 9, extension_version: require("./manifest.json").version, quote_check: true, batch: true, batch_sync_parallel: true, authorization_recovery: true,
    rate_limit_recovery: true, proactive_sync: true, newapi_retry_missing: true, shuai_retry_missing: true,
  });
  for (const grant of [undefined, false]) {
    if (grant !== undefined) app.grant(grant);
    assert.deepEqual(await app.send("batch_open", generic), { ok: false, code: "permission_required" });
  }
  app.denyKnownSite();
  assert.deepEqual(await app.send("batch_open", neko), { ok: false, code: "permission_required" });
  assert.equal(app.openedTabs.length, 0);
  app.grant(true);
  const opened = await app.send("batch_open", generic);
  assert.equal(opened.ok, true);
  assert.equal(opened.origin, generic.origin);
  assert.equal(app.openedTabs[0].active, false);
  assert.equal(app.openedTabs[0].windowId, 7);
  assert.equal(app.openedTabs[0].url, generic.origin + "/keys");
});

test("quote check returns only validated group quote fields and does not read Key lists", async () => {
  const app = browser();
  app.grant(true);
  const opened = await app.send("batch_open", { ...generic, batch_sync_parallel: true });
  assert.equal(opened.ok, true);
  app.openedTabs.at(-1).status = "complete";
  const groups = [{ id: "text", official_id: "text", name: "Text", multiplier: 0.035 }];
  const newAPIAccount = { account_id: "browser:newapi:" + createHash("sha256").update("42").digest("hex"), official_account_id: "42" };
  app.setList({ ok: true, ...newAPIAccount, groups, keys: [], catalog_complete: true,
    present_groups: [{ id: "text", official_id: "text", name: "Text" }] });
  const result = await app.send("quote_check", { ...generic, batch: true,
    batch_sync_parallel: true, session: opened.session });
  assert.deepEqual(result, { ok: true, account_id: newAPIAccount.account_id,
    official_account_id: newAPIAccount.official_account_id,
    groups: [{ id: "text", official_id: "text", name: "Text", multiplier: 0.035 }] });
  assert.equal(app.messages.at(-1).message.quote_only, true);
  assert.equal([...app.sessionStorage.values()].some(value => value.keys?.length), false);
  await app.send("batch_close", { ...generic, batch: true, batch_sync_parallel: true, session: opened.session });
  assert.equal(app.openedTabs.every(tab => !app.tabs.has(tab.id)), true);
});

test("retired access point request cannot inject a reader even on the authenticated tab", async () => {
  const app = browser();
  app.setList(listing(account, group));
  const opened = await app.send("open", neko);
  const official = [...app.tabs.values()].find(tab => tab.id !== 1);
  official.status = "complete";
  const listed = await app.send("list", { ...neko, session: opened.session });
  assert.equal(listed.ok, true);
  official.url = neko.origin + "/dashboard/api";
  const injections = app.injected.length;
  const rejected = await app.send("access_points", { ...neko, session: opened.session });
  assert.equal(rejected.code, "invalid_request");
  assert.equal(app.injected.length, injections);
});

test("Sub2API reports explicit model exclusions only to compatible clients and restricts Key preparation to candidates", async () => {
  for (const batch of [true, false]) {
    const app = browser();
    app.grant(true);
    const site = { ...generic, site_id: "sub2api" };
    const opened = await app.send(batch ? "batch_open" : "open", site);
    app.openedTabs[0].status = "complete";
    const request = { ...site, session: opened.session, batch, model_evidence: batch };
    const candidate = { id: "2", official_id: "2", name: "OpenAI" };
    const blocked = { id: "11", name: "Other", code: "no_gpt_models" };
    const identity = { account_id: "browser:sub2api:" + createHash("sha256").update("42").digest("hex"), official_account_id: "42" };
    app.setList({ ...listing(identity, candidate), blocked_groups: [blocked],
      present_groups: [candidate, { id: "11", official_id: "11", name: blocked.name }] });
    assert.deepEqual((await app.send("list", request)).blocked_groups, [{ ...blocked, code: "group_unavailable" }]);
    const listed = await app.send("list", { ...request, sub2api_model_evidence: true });
    assert.deepEqual(listed.blocked_groups, [blocked]);
    assert.deepEqual(listed.groups, [{ ...candidate, multiplier: 1 }]);
    const prepare = { ...request, ...identity, name: "relaygauge-" + "c".repeat(24) };
    assert.equal((await app.send("prepare", { ...prepare, group_id: "11", official_id: "11" })).code, "invalid_request");
    app.setPrepare(() => ({ ok: true, key: { id: "5", group_id: "2", name: prepare.name, usable: true }, secret: "fixture-group-key" }));
    assert.equal((await app.send("prepare", { ...prepare, group_id: "2", official_id: "2" })).ok, true);
  }
});

test("NexoToken is a fixed official site and its signed-in account is bound by the worker", async () => {
  const app = browser();
  const opened = await app.send("open", nexotoken);
  assert.equal(opened.ok, true);
  const official = app.openedTabs.at(-1);
  assert.equal(official.url, nexotoken.origin + "/");
  official.status = "complete";
  const foreign = { ...nexotoken, origin: "https://attacker.example" };
  assert.deepEqual(await app.send("open", foreign), { ok: false, code: "invalid_request" });

  const verified = { ok: true, account_id: "browser:nexotoken:" + "c".repeat(64), official_account_id: "42",
    groups: [], keys: [], blocked_groups: [], catalog_complete: true, present_groups: [] };
  app.setList(verified);
  const listed = await app.send("list", { ...nexotoken, session: opened.session });
  assert.equal(listed.ok, true);
  assert.equal(listed.official_account_id, "42");
  const session = [...app.sessionStorage.values()].find(value => value.siteID === "nexotoken");
  assert.equal(session.accountID, verified.account_id);

  app.setList({ ...verified, official_account_id: "43", account_id: "browser:nexotoken:" + "d".repeat(64) });
  assert.deepEqual(await app.send("list", { ...nexotoken, session: opened.session }), { ok: false, code: "account_changed" });

  const withGroups = browser();
  const groupOpened = await withGroups.send("open", nexotoken);
  withGroups.openedTabs.at(-1).status = "complete";
  const groupSnapshot = { ...verified,
    groups: [{ id: "gpt-fast", official_id: "gpt-fast", name: "GPT Fast", multiplier: 0.25, models: ["gpt-6.2-astra"] }],
    present_groups: [{ id: "gpt-fast", official_id: "gpt-fast", name: "GPT Fast" }],
    keys: [{ id: "7", name: "relaygauge-fast", group_id: "gpt-fast", usable: true }],
  };
  withGroups.setList(groupSnapshot);
  assert.equal((await withGroups.send("list", { ...nexotoken, session: groupOpened.session })).ok, true);
  const saved = [...withGroups.sessionStorage.values()].find(value => value.siteID === "nexotoken");
  assert.deepEqual(JSON.parse(JSON.stringify(saved.groups)), [{ id: "gpt-fast", official_id: "gpt-fast" }]);
  assert.deepEqual(JSON.parse(JSON.stringify(saved.keys)), [{ id: "7", name: "relaygauge-fast", group_id: "gpt-fast" }]);
});

test("NexoToken shortcut and batch require access and forward only a complete group directory", async () => {
  for (const batch of [false, true]) {
    const app = browser();
    const opened = await app.send(batch ? "batch_open" : "open", nexotoken);
    app.openedTabs[0].status = "complete";
    const request = { ...nexotoken, session: opened.session, batch, model_evidence: true };
    const blocked = { id: "gpt-locked", name: "暂缺模型", code: "models_unverified" };
    const present = { id: blocked.id, official_id: blocked.id, name: blocked.name };
    const snapshot = { ok: true, account_id: "browser:nexotoken:" + "a".repeat(64), official_account_id: "42",
      catalog_complete: true, present_groups: [present], blocked_groups: [blocked], groups: [], keys: [] };
    if (!batch) {
      request.expected_account_id = snapshot.account_id;
      app.setList({ ...snapshot, account_id: "browser:nexotoken:" + "b".repeat(64), official_account_id: "43" });
      assert.deepEqual(await app.send("list", request), { ok: false, code: "account_changed", stage: "account" });
    }
    app.setList(snapshot);
    const listed = await app.send("list", request);
    assert.deepEqual(listed.present_groups, [present]);
    assert.deepEqual(listed.blocked_groups, [blocked]);
    assert.equal(app.messages.at(-1).message.model_evidence, true);
    app.setList({ ...snapshot, catalog_complete: false });
    assert.equal((await app.send("list", request)).ok, false);
    const reads = app.messages.length;
    app.denyKnownSite();
    assert.deepEqual(await app.send("list", request), { ok: false, code: "permission_required" });
    assert.equal(app.messages.length, reads);
  }
});

test("extension recognizes existing legacy dedicated Key names while accepting new RelayGauge names", async () => {
  for (const name of ["relaygauge-" + "a".repeat(24), "model-check-" + "b".repeat(24)]) {
    const app = browser();
    const opened = await app.send("open", nexotoken);
    app.openedTabs.at(-1).status = "complete";
    const siteAccount = { account_id: "browser:nexotoken:" + "c".repeat(64), official_account_id: "42" };
    const siteGroup = { id: "gpt-fast", official_id: "gpt-fast", name: "GPT Fast" };
    app.setList({ ok: true, ...siteAccount, catalog_complete: true, present_groups: [siteGroup],
      groups: [{ ...siteGroup, multiplier: 1, models: ["gpt-5"] }],
      keys: [{ id: "17", name, group_id: siteGroup.id, usable: true }] });
    const listed = await app.send("list", { ...nexotoken, session: opened.session, expected_account_id: siteAccount.account_id });
    assert.equal(listed.ok, true);
    assert.deepEqual(listed.keys, [{ id: "17", name, group_id: siteGroup.id, usable: true }]);
  }
});

test("batch Shuai sends model evidence to supported workspaces and legacy codes to older workspaces", async () => {
  const app = browser();
  const opened = await app.send("batch_open", shuai);
  app.openedTabs[0].status = "complete";
  const batch = { ...shuai, batch: true, session: opened.session };
  const blocked = [
    { id: "Claude", name: "Claude", code: "no_gpt_models" },
    { id: "Unavailable", name: "Unavailable", code: "models_unverified" },
    { id: "Restricted", name: "Restricted", code: "group_prerequisite" },
  ];
  const present = blocked.map(({ id, name }) => ({ id, official_id: id, name }));
  app.setList({
    ok: true, account_id: "browser:shuai:" + "a".repeat(64), official_account_id: "42",
    catalog_complete: true, present_groups: present, groups: [], keys: [], blocked_groups: blocked,
  });

  assert.deepEqual((await app.send("list", { ...batch, model_evidence: true })).blocked_groups, blocked);
  const legacy = await app.send("list", batch);
  assert.deepEqual(legacy.blocked_groups, [
    { ...blocked[0], code: "group_unavailable" },
    { ...blocked[1], code: "group_unavailable" },
    blocked[2],
  ]);
  assert.deepEqual(legacy.present_groups, present);
});

test("batch session, null rate and Key preparation leave the ordinary import session intact", async () => {
  const app = browser();
  const ordinary = await app.send("open", neko);
  const opened = await app.send("batch_open", neko);
  const [ordinaryTab, batchTab] = app.openedTabs;
  const batch = { ...neko, batch: true, session: opened.session };
  assert.notEqual(opened.session, ordinary.session);
  assert.equal(batchTab.active, false);
  assert.deepEqual(await app.send("list", batch), { ok: false, code: "not_ready", stage: "groups" });
  batchTab.status = "complete";
  app.setList({
    ok: true, ...account, catalog_complete: true, present_groups: [group],
    groups: [{ ...group, multiplier: null }], keys: [], secret: "ignore-list-value",
  });
  const listed = await app.send("list", batch);
  assert.equal(listed.ok, true);
  assert.deepEqual(listed.present_groups, [group]);
  assert.deepEqual(listed.blocked_groups, []);
  assert.equal(listed.groups[0].multiplier, null);
  assert.equal(Object.hasOwn(listed, "secret"), false);

  const draft = { ...account, group_id: group.id, official_id: group.official_id,
    name: "relaygauge-" + "a".repeat(24), secret: "sk-" + "b".repeat(64) };
  const prepared = await app.send("prepare", { ...batch, ...draft });
  assert.deepEqual(prepared, {
    ok: true, key: { id: "6", name: draft.name, group_id: group.id, usable: true },
  });
  assert.equal(app.messages.at(-1).id, batchTab.id);
  assert.equal(app.messages.at(-1).message.batch, true);
  assert.deepEqual(await app.send("batch_close", batch), { ok: true });
  assert.equal(app.tabs.has(batchTab.id), false);
  assert.equal(app.tabs.has(ordinaryTab.id), true);
  assert.equal(app.sessionStorage.get("workspace:1").token, ordinary.session);
  assert.deepEqual(await app.send("list", { ...batch, session: ordinary.session }), { ok: false, code: "session_expired" });
});

test("batch distinguishes complete empty catalogues from missing or contradictory evidence", async () => {
  const app = browser();
  const opened = await app.send("batch_open", neko);
  app.openedTabs[0].status = "complete";
  const batch = { ...neko, batch: true, session: opened.session };
  assert.deepEqual((await app.send("list", batch)).present_groups, []);
  for (const candidate of [
    { catalog_complete: false, groups: [], present_groups: [] },
    { catalog_complete: true, groups: [], present_groups: undefined },
    { catalog_complete: true, groups: [{ ...group, multiplier: 1 }], present_groups: [{ ...group, official_id: "14" }] },
  ]) {
    app.setList({ ok: true, ...account, keys: [], ...candidate });
    assert.deepEqual(await app.send("list", batch), { ok: false, code: "site_api_unavailable" });
  }
});

test("batch identifies login and closed official tabs without bringing them forward", async () => {
  const app = browser();
  const opened = await app.send("batch_open", neko);
  const tab = app.openedTabs[0];
  const batch = { ...neko, batch: true, session: opened.session };
  tab.status = "complete";
  tab.url = neko.origin + "/login";
  assert.deepEqual(await app.send("list", batch), { ok: false, code: "login_required", stage: "groups" });
  tab.url = neko.origin + "/sign-in?next=%2Fkeys";
  assert.deepEqual(await app.send("list", batch), { ok: false, code: "login_required", stage: "groups", login_path: "/sign-in" });
  assert.equal(app.injected.length, 0);
  assert.equal(tab.active, false);
  await app.remove(tab);
  assert.deepEqual(await app.send("list", batch), { ok: false, code: "tab_closed" });
  assert.deepEqual(await app.send("batch_close", batch), { ok: true });
});

test("closing or navigating the owning workbench disposes of its temporary tab", async () => {
  for (const cleanup of [app => app.remove({ id: 1 }), app => app.navigateWorkspace()]) {
    const app = browser();
    const ordinary = await app.send("open", neko);
    assert.equal(ordinary.ok, true);
    const opened = await app.send("batch_open", neko);
    assert.equal(opened.ok, true);
    await cleanup(app);
    assert.equal(app.tabs.has(app.openedTabs[1].id), false);
    assert.equal(app.tabs.has(app.openedTabs[0].id), true);
    assert.equal(app.sessionStorage.has("batch-workspace:1"), false);
  }
});

test("batch_close also disposes of a temporary tab during an in-flight list", async () => {
  const app = browser();
  const opened = await app.send("batch_open", neko);
  const tab = app.openedTabs[0];
  tab.status = "complete";
  const batch = { ...neko, batch: true, session: opened.session };
  let reply;
  let started;
  const ready = new Promise(resolve => { started = resolve; });
  app.setList(() => new Promise(resolve => { reply = resolve; started(); }));
  const listing = app.send("list", batch);
  await ready;
  assert.deepEqual(await app.send("batch_close", batch), { ok: true });
  reply({ ok: true, ...account, groups: [], keys: [], catalog_complete: true, present_groups: [] });
  assert.deepEqual(await listing, { ok: false, code: "tab_closed" });
  assert.equal(app.tabs.has(tab.id), false);
  assert.equal(app.sessionStorage.has("batch-workspace:1"), false);
});

test("parallel sites keep separate tabs, locks, accounts, groups and dedicated Keys", async () => {
  const app = browser();
  const parallel = { batch: true, batch_sync_parallel: true };
  const [slow, fast] = await Promise.all([neko, shuai].map(site => app.send("batch_open", { ...parallel, ...site })));
  assert.equal(slow.ok && fast.ok, true);
  assert.notEqual(slow.session, fast.session);
  const [slowTab, fastTab] = [neko, shuai].map(site => app.openedTabs.find(tab => tab.url === site.origin + "/keys"));
  for (const tab of [slowTab, fastTab]) {
    assert.equal(tab.active, false);
    tab.status = "complete";
  }
  const slowBatch = { ...parallel, ...neko, session: slow.session };
  const fastBatch = { ...parallel, ...shuai, session: fast.session };
  let reply;
  let started;
  const ready = new Promise(resolve => { started = resolve; });
  app.setList(id => id === slowTab.id
    ? new Promise(resolve => { reply = resolve; started(); })
    : listing(shuaiAccount, shuaiGroup));
  const slowListing = app.send("list", slowBatch);
  await ready;
  assert.deepEqual(await app.send("list", slowBatch), { ok: false, code: "busy" });
  assert.deepEqual(await app.send("batch_close", { ...fastBatch, session: slow.session }), { ok: false, code: "session_expired" });

  const listed = await app.send("list", fastBatch);
  assert.equal(listed.account_id, shuaiAccount.account_id);
  assert.deepEqual(listed.present_groups, [shuaiGroup]);
  const draft = { ...shuaiAccount, group_id: shuaiGroup.id, official_id: shuaiGroup.official_id,
    name: "relaygauge-" + "d".repeat(24) };
  assert.deepEqual(await app.send("prepare", { ...fastBatch, ...draft, ...account }), { ok: false, code: "invalid_request" });
  assert.deepEqual(await app.send("prepare", { ...fastBatch, ...draft, official_id: group.official_id }),
    { ok: false, code: "invalid_request" });
  app.setPrepare((id, message) => {
    assert.equal(id, fastTab.id);
    assert.equal(message.account_id, shuaiAccount.account_id);
    assert.ok(message.retry_missing && message.recovery_only);
    return { ok: true, key: { id: "5", name: draft.name, group_id: shuaiGroup.id, usable: true }, secret: "sk-example" };
  });
  assert.equal((await app.send("prepare", { ...fastBatch, ...draft, recovery_only: true, retry_missing: true })).secret, "sk-example");
  assert.deepEqual(await app.send("batch_close", fastBatch), { ok: true });
  assert.equal(app.tabs.has(fastTab.id), false);
  assert.equal(app.tabs.has(slowTab.id), true);
  reply({ ok: false, code: "site_timeout" });
  assert.deepEqual(await slowListing, { ok: false, code: "site_timeout", stage: "groups" });
  assert.deepEqual(await app.send("batch_close", slowBatch), { ok: true });
  assert.equal(app.tabs.has(slowTab.id), false);
  await app.settle();
  const slowLogs = app.debugLogs().filter(entry => entry.site === neko.origin);
  const fastLogs = app.debugLogs().filter(entry => entry.site === shuai.origin);
  assert.equal(slowLogs.length, 3);
  assert.equal(fastLogs.length, 4);
  assert.equal(new Set(slowLogs.map(entry => entry.operation_id)).size, 1);
  assert.equal(new Set(fastLogs.map(entry => entry.operation_id)).size, 1);
  assert.notEqual(slowLogs[0].operation_id, fastLogs[0].operation_id);
});

test("parallel cleanup closes every old tab and rejects a prepare reply after reload", async () => {
  const app = browser();
  const parallel = { batch: true, batch_sync_parallel: true };
  for (const action of ["open", "batch_open"]) assert.equal((await app.send(action, neko)).ok, true);
  const first = await app.send("batch_open", { ...parallel, ...shuai });
  const second = await app.send("batch_open", { ...parallel, ...neko });
  assert.equal(first.ok && second.ok, true);
  const firstBatch = { ...parallel, ...shuai, session: first.session };
  const secondBatch = { ...parallel, ...neko, session: second.session };
  const [ordinaryTab, legacyTab, firstTab, secondTab] = app.openedTabs;
  firstTab.status = "complete";
  app.setList(listing(shuaiAccount, shuaiGroup));
  assert.equal((await app.send("list", firstBatch)).ok, true);
  let reply;
  let started;
  const ready = new Promise(resolve => { started = resolve; });
  app.setPrepare(() => new Promise(resolve => { reply = resolve; started(); }));
  const draft = { ...shuaiAccount, group_id: shuaiGroup.id, official_id: shuaiGroup.official_id,
    name: "relaygauge-" + "d".repeat(24) };
  const preparing = app.send("prepare", { ...firstBatch, ...draft });
  await ready;

  await app.navigateWorkspace();
  assert.equal(app.tabs.has(ordinaryTab.id), true);
  for (const tab of [legacyTab, firstTab, secondTab]) assert.equal(app.tabs.has(tab.id), false);
  const newSender = app.workspaceSender();
  const next = await app.send("batch_open", { ...parallel, ...shuai }, newSender);
  assert.equal(next.ok, true);
  const nextTab = app.openedTabs.at(-1);
  assert.deepEqual(await app.send("list", secondBatch, newSender), { ok: false, code: "session_expired" });
  assert.deepEqual(await app.send("batch_close", { ...firstBatch, session: next.session }), { ok: false, code: "session_expired" });
  reply({ ok: true, key: { id: "5", name: draft.name, group_id: shuaiGroup.id, usable: true }, secret: "sk-example" });
  assert.deepEqual(await preparing, { ok: false, code: "session_expired" });
  assert.equal(app.tabs.has(nextTab.id), true);
  await app.remove({ id: 1 });
  assert.equal(app.tabs.has(nextTab.id), false);
  assert.equal(app.sessionStorage.size, 0);
});

test("a parallel tab opened during workspace closure is removed once creation completes", async () => {
  const app = browser();
  let release;
  let started;
  const ready = new Promise(resolve => { started = resolve; });
  app.setCreateWait(() => new Promise(resolve => { release = resolve; started(); }));
  const opening = app.send("batch_open", { ...neko, batch_sync_parallel: true });
  await ready;
  await app.remove({ id: 1 });
  release();
  assert.deepEqual(await opening, { ok: false, code: "session_expired" });
  assert.equal(app.tabs.has(app.openedTabs[0].id), false);
  assert.equal(app.sessionStorage.size, 0);
});

test("two recovery tabs authorize their own sites without touching the import or batch session", async () => {
  const app = browser();
  assert.equal((await app.send("open", shuai)).ok, true);
  assert.equal((await app.send("batch_open", shuai)).ok, true);
  const ordinary = app.sessionStorage.get("workspace:1");
  const batch = app.sessionStorage.get("batch-workspace:1");
  app.denyKnownSite();
  const sites = [neko, generic];
  const opened = await Promise.all(sites.map(site => app.send("open_authorization", site)));
  assert.deepEqual(opened, sites.map(site => ({ ok: true, ...site })));
  const recoveryTabs = app.openedTabs.slice(2);
  for (const [index, tab] of recoveryTabs.entries()) {
    const site = sites[index];
    assert.equal(tab.url, "chrome-extension://test/authorize.html#recovery:1");
    const prompt = await app.authorize("inspect", tab, true);
    assert.equal(prompt.origin, site.origin);
    assert.equal(prompt.permission, site.origin + "/*");
    assert.equal(prompt.authorized, false);
    assert.equal((await app.authorize("allow", tab, true)).code, "permission_required");
  }
  app.allowKnownSite();
  app.allowGenericHost();
  for (const tab of recoveryTabs.reverse()) {
    assert.equal((await app.authorize("allow", tab, true)).ok, true);
    assert.equal(tab.url, "chrome-extension://test/authorize.html#recovery:1");
    assert.equal((await app.authorize("inspect", tab, true)).authorized, true);
    await app.remove(tab);
    assert.equal(app.sessionStorage.has("authorization:" + tab.id), false);
  }
  assert.equal(app.sessionStorage.get("workspace:1"), ordinary);
  assert.equal(app.sessionStorage.get("batch-workspace:1"), batch);
  assert.equal((await app.send("batch_open", generic)).ok, true);
  assert.equal(app.messages.length, 0);
});

test("a recovery prompt becomes invalid when its owning workspace reloads", async () => {
  const app = browser();
  assert.equal((await app.send("open_authorization", generic)).ok, true);
  await app.navigateWorkspace();
  assert.equal((await app.authorize("inspect", app.openedTabs[0], true)).code, "session_expired");
});

test("a downloaded extension only trusts origins listed in its own manifest", async () => {
  const origin = "https://custom.example:9443/";
  const matches = [origin + "*"];
  assert.equal((await browser(origin, matches).send("hello")).ok, true);
  for (const other of [workspace, "https://custom.example/", "http://127.0.0.1:8769/"]) {
    await assert.rejects(browser(other, matches).send("hello"), /message rejected/);
  }
});

test("the loopback workbench accepts only its configured port and active top-level root page", async () => {
  const local = "http://127.0.0.1:8769/";
  const app = browser(local);
  const sender = app.workspaceSender();
  for (const url of ["http://localhost:8769/", "http://127.0.0.1:19080/", local + "different",
    local + "?other", "https://127.0.0.1:8769/"]) {
    await assert.rejects(app.send("hello", {}, { ...sender, url, origin: new URL(url).origin }), /message rejected/);
  }
  await assert.rejects(app.send("hello", {}, { ...sender, frameId: 1 }), /message rejected/);
  await assert.rejects(app.send("hello", {}, { ...sender, documentLifecycle: "cached" }), /message rejected/);
  assert.equal((await app.send("hello")).ok, true);
  const opened = await app.send("batch_open", { ...neko, batch_sync_parallel: true });
  assert.equal(opened.ok, true);
  const permission = await app.send("open_authorization", neko);
  assert.equal(permission.ok, true);
  assert.equal((await app.authorize("inspect", app.openedTabs.at(-1), true)).ok, true);
  app.tabs.get(sender.tab.id).url = "http://127.0.0.1:19080/";
  const lease = { ...neko, batch: true, batch_sync_parallel: true, session: opened.session };
  assert.deepEqual(await app.send("list", lease), { ok: false, code: "session_expired" });
});

test("the local acceptance process accepts only its configured loopback root page", async () => {
  const local = "http://127.0.0.1:29081/";
  const app = browser(local);
  const sender = app.workspaceSender();
  for (const url of ["http://localhost:29081/", "http://127.0.0.1:29082/", local + "different",
    local + "?other", "https://127.0.0.1:29081/"]) {
    await assert.rejects(app.send("hello", {}, { ...sender, url, origin: new URL(url).origin }), /message rejected/);
  }
  assert.equal((await app.send("hello")).ok, true);
});

test("diagnoses injection and message dispatch failures without request logs", async () => {
  for (const failure of ["injection", "dispatch"]) {
    const app = browser();
    const opened = await app.send("open", neko);
    const tab = app.openedTabs[0];
    tab.status = "complete";
    app.failSiteOperation(failure);
    assert.deepEqual(await app.send("list", { ...neko, session: opened.session }), {
      ok: false, code: "site_api_unavailable",
    });
    await app.settle();
    const logs = app.debugLogs();
    assert.equal(logs.some(entry => entry.event === "request"), false);
    assert.equal(logs.some(entry => entry.stage === failure), true);
  }
});

test("a second configured workspace accepts only its HTTPS root page", async () => {
  const root = "https://secondary.workbench.example/";
  const app = browser(root);
  assert.equal((await app.send("hello")).ok, true);
  assert.equal((await app.send("batch_open", { ...neko, batch_sync_parallel: true })).ok, true);
  for (const url of [root + "login", root + "?other", "http://secondary.workbench.example/", "https://secondary2.workbench.example/"]) {
    await assert.rejects(app.send("hello", {}, {
      ...app.workspaceSender(), url, origin: new URL(url).origin
    }), /message rejected/);
  }
});

test("closing an active import discards the late list and prevents resume", async () => {
  const app = browser();
  const opened = await app.send("open", neko);
  const session = { ...neko, session: opened.session };
  app.openedTabs.at(-1).status = "complete";
  let release;
  app.setList(() => new Promise(resolve => { release = resolve; }));
  const pending = app.send("list", session);
  await app.settle();
  assert.equal((await app.send("close", session)).ok, true);
  release(listing(account, group));
  assert.equal((await pending).ok, false);
  assert.equal((await app.send("resume", session)).ok, false);
});

test("same-origin throttle survives worker restart and a new import", async () => {
  const app = browser();
  for (let i = 0; i < 2; i++) {
    const opened = await app.send("open", neko);
    app.openedTabs.at(-1).status = "complete";
    app.setList(i ? listing(account, group) : { ok: false, code: "site_rate_limited", retry_until: Date.now() + 120000 });
    assert.equal((await app.send("list", { ...neko, session: opened.session })).code, "site_rate_limited");
    await app.settle();
    app.restartWorker();
  }
});

test("rate permits persist across worker restarts and honor Retry-After zero with pacing", async () => {
  const app = browser();
  const sender = { id: "test", url: generic.origin + "/keys", frameId: 0 };
  const first = await app.sendInternal({ type: "relaygauge-rate-control", action: "permit",
    site_id: "newapi", origin: generic.origin }, sender);
  assert.equal(first.ok, true);
  const limited = await app.sendInternal({ type: "relaygauge-rate-control", action: "result",
    site_id: "newapi", origin: generic.origin, permit: first.permit, outcome: "site_rate_limited",
    retry_after_valid: true, retry_after_ms: 0 }, sender);
  assert.equal(limited.ok, false);
  assert.ok(limited.retry_until <= Date.now());

  app.restartWorker();
  const next = await app.sendInternal({ type: "relaygauge-rate-control", action: "permit",
    site_id: "newapi", origin: generic.origin }, sender);
  assert.equal(next.ok, true);
  assert.equal(next.rate_level, 1);
  await app.sendInternal({ type: "relaygauge-rate-control", action: "result", site_id: "newapi",
    origin: generic.origin, permit: next.permit, outcome: "success" }, sender);
});

test("rate permits persist explicit quota resets and label sensitive-operation limits", async () => {
  const app = browser();
  const sender = { id: "test", url: generic.origin + "/keys", frameId: 0 };
  const first = await app.sendInternal({ type: "relaygauge-rate-control", action: "permit",
    site_id: "newapi", origin: generic.origin, stage: "create" }, sender);
  const limited = await app.sendInternal({ type: "relaygauge-rate-control", action: "result",
    site_id: "newapi", origin: generic.origin, permit: first.permit, outcome: "quota_exhausted",
    retry_after_valid: true, retry_after_ms: 30000, limited_stage: "create" }, sender);
  assert.equal(limited.limited_stage, "create");
  app.restartWorker();
  const blocked = await app.sendInternal({ type: "relaygauge-rate-control", action: "permit",
    site_id: "newapi", origin: generic.origin, stage: "reveal" }, sender);
  assert.equal(blocked.code, "site_rate_limited");
  assert.equal(blocked.limited_stage, "create");
});

test("NexoToken marketplace skip is scoped and never authorizes Key preparation", async () => {
  const app = browser();
  const opened = await app.send("open", nexotoken);
  app.openedTabs.at(-1).status = "complete";
  const request = { ...nexotoken, session: opened.session, model_evidence: true };
  const account = { account_id: "browser:nexotoken:" + "a".repeat(64), official_account_id: "42" };
  for (const id of ["ordinary", "marketplace"]) {
    const blocked = { id, name: "商家渠道", code: "marketplace_multiplier_unavailable" };
    app.setList({ ok: true, ...account, catalog_complete: true, groups: [], keys: [],
      present_groups: [{ id, official_id: id, name: blocked.name }], blocked_groups: [blocked] });
    const result = await app.send("list", request);
    assert.equal(result.ok, id === "marketplace");
    if (result.ok) assert.deepEqual(result.blocked_groups, [blocked]);
  }
  const prepared = await app.send("prepare", { ...request, ...account, group_id: "marketplace",
    official_id: "marketplace", name: "relaygauge-" + "a".repeat(24) });
  assert.equal(prepared.code, "invalid_request");
});
