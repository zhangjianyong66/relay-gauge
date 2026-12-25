"use strict";

const assert = require("node:assert/strict");
const { readFileSync } = require("node:fs");
const { test } = require("node:test");
const { createContext, runInContext } = require("node:vm");
const { webcrypto } = require("node:crypto");

const workspace = "https://workbench.example/";
const channel = "relaygauge-desktop";

function event() {
  const listeners = new Set();
  return {
    addListener(listener) { listeners.add(listener); },
    fire(...args) { return Promise.all([...listeners].map(listener => listener(...args))); },
  };
}

function browser() {
  const storage = new Map();
  const tabs = [];
  const notices = [];
  const alarms = new Map();
  const items = [{ id: 1, event: "first", result: "success", round: 1 }];
  const system = { granted: false, focused: false, items, notices, tabs };
  function start() {
    const chrome = {
      runtime: {
        id: "test", getManifest: () => require("./manifest.json"), getURL: path => "chrome-extension://test/" + path,
        onMessage: event(), onMessageExternal: event(), onStartup: event(), onInstalled: event(),
      },
      permissions: {
        contains: async () => system.granted,
        async remove({ permissions }) {
          if (permissions.includes("notifications")) system.granted = false;
          return true;
        },
        onRemoved: event(),
      },
      notifications: {
        onClicked: event(), getPermissionLevel: async () => system.granted ? "granted" : "denied",
        async create(id, options) {
          if (system.fail) {
            system.fail = false;
            throw new Error("delivery failed");
          }
          notices.push({ id, options });
        },
        async clear() { return true; },
      },
      storage: { local: {
        async get(key) { return { [key]: structuredClone(storage.get(key)) }; },
        async set(values) { for (const [key, value] of Object.entries(values)) storage.set(key, structuredClone(value)); },
        async remove(key) { storage.delete(key); },
      } },
      webNavigation: { onCommitted: event() },
      alarms: {
        onAlarm: event(), create(name, settings) { alarms.set(name, settings); },
        async get(name) { return alarms.get(name); }, async clear(name) { return alarms.delete(name); },
      },
      tabs: { onRemoved: event(), async create(tab) { tabs.push(tab); }, async query() { return [{ url: workspace }]; } },
      windows: { async getLastFocused() { return { focused: system.focused, id: 1 }; } },
    };
    const context = createContext({
      chrome, URL, crypto: webcrypto, AbortSignal,
      async fetch(url, options) {
        assert.equal(options.credentials, "include");
        const target = new URL(url);
        assert.equal(target.origin + target.pathname, workspace + "api/notifications/browser");
        const cursor = items.at(-1).id;
        const after = Number(target.searchParams.get("after") ?? cursor);
        return Response.json({ cursor, more: false, items: items.filter(item => item.id > after) });
      },
      importScripts(...paths) {
        for (const path of paths) runInContext(readFileSync(require.resolve("./" + path), "utf8"), context);
      },
    });
    context.importScripts("worker.js");
    system.click = id => chrome.notifications.onClicked.fire(id);
    system.tick = () => Promise.all([...alarms.keys()].map(name => chrome.alarms.onAlarm.fire({ name })));
    system.request = (action, cursor) => new Promise(resolve => {
      const internal = action === "grant";
      const sender = internal ? { id: "test", url: tabs.at(-1).url } : {
        url: workspace, origin: new URL(workspace).origin, frameId: 0, tab: { id: 1 }, documentId: "doc", documentLifecycle: "active",
      };
      const port = internal ? chrome.runtime.onMessage : chrome.runtime.onMessageExternal;
      port.fire({ type: channel, action, cursor }, sender, resolve).then(results => {
        if (!results.includes(true)) resolve(null);
      });
    });
  }
  start();
  system.restart = start;
  return system;
}

test("desktop covers all subscribed events and uses the shared trigger labels", async () => {
  const { triggers, exceptions } = require("../testdata/pelican-events.json");
  const client = browser();
  client.granted = true;
  await client.request("authorize");
  await client.request("grant");
  for (const event of [...Object.keys(triggers), ...exceptions]) {
    client.items.push({ id: client.items.length + 1, event, result: triggers[event] ? "success" : "error" });
  }
  await client.tick();
  assert.equal(client.notices.length, client.items.length - 1);
  for (const [index, label] of Object.values(triggers).entries()) {
    assert.equal(client.notices[index].options.message.split("，")[0], label);
  }
});

test("foreground summary cannot advance beyond the safe desktop cursor", async () => {
  const client = browser();
  client.granted = true;
  await client.request("authorize");
  await client.request("grant");
  client.focused = true;
  await client.request("seen", 3);
  client.focused = false;
  client.items.push({ id: 2, event: "count", result: "success", round: 1 });
  await client.tick();
  assert.equal(client.notices.length, 1);
});

test("desktop needs a separate grant, starts after history and only shows safe text", async () => {
  const client = browser();
  assert.equal((await client.request("authorize"))?.ok, true);
  assert.equal((await client.request("grant")).ok, false);
  await client.tick();
  assert.equal(client.notices.length, 0);
  client.granted = true;
  assert.equal((await client.request("grant")).ok, true);
  client.items.push({ id: 2, event: "recovery", result: "success", round: 1, name: "private-label" });
  await client.tick();
  assert.equal(client.notices.length, 1);
  assert.match(client.notices[0].options.message, /恢复检测/);
  assert.doesNotMatch(JSON.stringify(client.notices), /private-label|workbench/);
  assert.equal((await client.request("revoke")).ok, true);
  assert.equal(client.granted, false);
  assert.equal((await client.request("status")).granted, false);
});

test("foreground consumes events; overlapping alarms and worker restart never replay; a failed notification does not block the next", async () => {
  const client = browser();
  client.granted = true;
  await client.request("authorize");
  await client.request("grant");
  client.focused = true;
  client.items.push({ id: 2, event: "quality_paused", result: "fail" });
  await client.tick();
  client.focused = false;
  client.fail = true;
  client.items.push({ id: 3, event: "auto_failed", result: "error" }, { id: 4, event: "recovery_exhausted", result: "fail" });
  await Promise.all([client.tick(), client.tick()]);
  client.restart();
  await client.tick();
  assert.equal(client.notices.length, 1);
  assert.match(client.notices[0].options.message, /恢复额度耗尽.*仍不过关/);
  await client.click(client.notices[0].id);
  assert.equal(client.tabs.at(-1).url, workspace + "#notification=4");
  client.granted = false;
  client.items.push({ id: 5, event: "first", result: "success" });
  await client.tick();
  assert.equal(client.notices.length, 1);
});
