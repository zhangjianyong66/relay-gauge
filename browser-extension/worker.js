"use strict";

importScripts("debug-log.js");

// The download handler supplies exact origin patterns; only their root pages may send messages.
const workspacePages = new Set(chrome.runtime.getManifest().externally_connectable.matches.map(pattern => {
  const url = new URL(pattern);
  if (url.pathname !== "/*" || url.host.includes("*") || !["https:", "http:"].includes(url.protocol)) {
    throw new Error("Invalid workspace origin");
  }
  return url.origin + "/";
}));
const productionWorkspace = workspacePages.values().next().value;
importScripts("desktop.js");
const bridgeVersion = 9;
const sites = new Map([
  ["neko", {
    origin: "https://www.999555999.com",
    script: "site.js",
    path: "/keys",
    accountPattern: /^browser:aff:[a-f0-9]{64}$/,
    returnPaths: ["/", "/dashboard", "/profile"],
  }],
  ["shuai", {
    origin: "https://api.shuaiapi.com",
    script: "shuai.js",
    path: "/keys",
    accountPattern: /^browser:shuai:[a-f0-9]{64}$/,
    returnPaths: ["/", "/wallet", "/console", "/console/token", "/dashboard", "/dashboard/models"],
  }],
  ["nexotoken", {
    origin: "https://www.nexotoken.net",
    script: "nexotoken.js",
    path: "/",
    accountPattern: /^browser:nexotoken:[a-f0-9]{64}$/,
    returnPaths: ["/"],
  }],
]);
const genericSites = new Map([
  ["sub2api", {
    script: "site.js",
    path: "/keys",
    returnPaths: ["/", "/dashboard", "/profile"],
  }],
  ["newapi", {
    script: "newapi.js",
    path: "/keys",
    alternatePath: "/console/token",
    returnPaths: ["/", "/console", "/console/personal", "/console/topup", "/dashboard", "/dashboard/overview", "/profile", "/personal"],
  }],
]);
const authorizationPage = chrome.runtime.getURL("authorize.html");
const channel = "relaygauge-browser-relay";
const expiry = 30 * 60 * 1000;
const workingTabs = new Set();
const siteOperationQueues = new Map();
const batchSessionToken = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/;
const newKeyName = /^(?:relaygauge|model-check)-[a-f0-9]{24}$/;
const newAPIKeyName = /^(?:relaygauge|model-check)-[a-f0-9]{18}$/;
const dedicatedKeyName = /^(?:relaygauge|model-check)-[A-Za-z0-9]{1,98}$/;
const issuedSecret = /^sk-[A-Za-z0-9_-]{1,256}$/;
const debugLogsKey = "relaygauge-debug-logs";
const maxDebugLogs = 500;
const siteRatePermits = new Map();

let debugLogQueue = Promise.resolve();

function validRateStage(stage) {
  return ["create", "reveal", "other", "models", "ordinary"].includes(stage);
}

function saveDebugLog(entry) {
  const write = debugLogQueue.then(async () => {
    const stored = await chrome.storage.local.get(debugLogsKey);
    const logs = Array.isArray(stored[debugLogsKey]) ? stored[debugLogsKey] : [];
    await chrome.storage.local.set({ [debugLogsKey]: [...logs.slice(-(maxDebugLogs - 1)), entry] });
  });
  debugLogQueue = write.catch(() => {});
  return write;
}

function logOperation(operationID, site, stage, result) {
  void saveDebugLog({ timestamp: Date.now(), operation_id: operationID, site: site.origin,
    event: "operation", ...relaygaugeDebug.requestMetadata({ stage, result }) });
}

chrome.runtime.onMessage.addListener((message, sender, respond) => {
  if (message?.type === "relaygauge-rate-control") {
    if (sender.id !== chrome.runtime.id) return false;
    void handleRateControl(message, sender).then(respond, () => respond(problem("site_api_unavailable")));
    return true;
  }
  if (sender.id !== chrome.runtime.id || message?.type !== "relaygauge-debug-log" ||
      typeof message.operation_id !== "string" || !batchSessionToken.test(message.operation_id) ||
      message.event !== "request") return false;
  const url = parseURL(sender.url);
  if (!url || url.protocol !== "https:" || sender.frameId !== 0) return false;
  const requestData = relaygaugeDebug.checkedSummary(message.request_data);
  const responseData = relaygaugeDebug.checkedSummary(message.response_data);
  const safeEntry = {
    timestamp: Date.now(), operation_id: message.operation_id,
    site: url.origin, event: "request",
    ...relaygaugeDebug.requestMetadata(message),
    ...(requestData ? { request_data: requestData } : {}),
    ...(responseData ? { response_data: responseData } : {}),
  };
  void saveDebugLog(safeEntry).then(() => respond({ ok: true }), () => respond({ ok: false }));
  return true;
});

function problem(code, stage) {
  return { ok: false, code, ...(stage ? { stage } : {}) };
}

async function siteRateState(origin) {
  const key = "rate-state:" + origin;
  const stored = await chrome.storage.local.get(key);
  const state = stored[key] || { nextAt: 0, cooldownUntil: 0, delayLevel: 0, rateFailures: 0,
    successes: 0, activePermit: null };
  if (state.activePermit?.expires <= Date.now()) state.activePermit = null;
  return state;
}

const siteRateQueues = new Map();

async function saveSiteRateState(origin, state) {
  await chrome.storage.local.set({ ["rate-state:" + origin]: state });
}

function retryUntil(state, requested, retryAfterValid = false, stage = "other", quotaOnly = false) {
  const validRetryAfter = retryAfterValid || (Number.isFinite(requested) && requested >= Date.now() - 5000);
  const fallback = [30000, 60000, 120000][Math.min(state.rateFailures || 0, 2)];
  if (!quotaOnly) {
    state.delayLevel = Math.min(state.delayLevel + 1, 3);
    state.rateFailures = Math.min((state.rateFailures || 0) + 1, 3);
  }
  state.successes = 0;
  state.limitedStage = stage;
  state.cooldownUntil = Math.max(state.cooldownUntil, validRetryAfter
    ? (retryAfterValid ? Date.now() + Math.max(0, requested) : Math.max(Date.now(), requested)) : Date.now() + fallback);
  return state.cooldownUntil;
}

async function acquireSitePermit(origin, ttl = 40000, stage = "ordinary", siteID = "") {
  const started = Date.now();
  let release;
  const turn = new Promise(resolve => { release = resolve; });
  const previous = siteRateQueues.get(origin) || Promise.resolve();
  siteRateQueues.set(origin, turn);
  await previous.catch(() => {});
  const load = async () => {
    try { return await siteRateState(origin); }
    catch (error) {
      release();
      if (siteRateQueues.get(origin) === turn) siteRateQueues.delete(origin);
      throw error;
    }
  };
  let state = await load();
  let now = Date.now();
  if (state.cooldownUntil > now) {
    const retry_until = state.cooldownUntil;
    release();
    if (siteRateQueues.get(origin) === turn) siteRateQueues.delete(origin);
    return { ok: false, code: "site_rate_limited", retry_until, limited_stage: state.limitedStage || "other" };
  }
  while (state.activePermit && state.activePermit.expires > now) {
    await new Promise(resolve => setTimeout(resolve, Math.min(250, state.activePermit.expires - now)));
    state = await load();
    now = Date.now();
    if (state.cooldownUntil > now) {
      const retry_until = state.cooldownUntil;
      release();
      if (siteRateQueues.get(origin) === turn) siteRateQueues.delete(origin);
      return { ok: false, code: "site_rate_limited", retry_until, limited_stage: state.limitedStage || "other" };
    }
  }
  const newAPI = siteID === "newapi" && origin === "https://www.yyapi.cloud";
  const interval = newAPI
    ? (stage === "models" ? 2000 : 1000) * (2 ** Math.min(state.delayLevel, 3))
    : [500, 1000, 2000, 4000][Math.min(state.delayLevel, 3)];
  const wait = Math.max(0, state.nextAt - now);
  if (wait) await new Promise(resolve => setTimeout(resolve, wait));
  const id = crypto.randomUUID();
  state.nextAt = Date.now() + interval;
  state.activePermit = { id, expires: Date.now() + ttl };
  let released = false;
  const permit = { origin, state, expires: Date.now() + ttl, expiration: undefined, release() {
    if (released) return;
    released = true;
    clearTimeout(permit.expiration);
    release();
    if (siteRateQueues.get(origin) === turn) siteRateQueues.delete(origin);
  } };
  try {
    await saveSiteRateState(origin, state);
    siteRatePermits.set(id, permit);
    permit.expiration = setTimeout(async () => {
      if (state.activePermit?.id !== id) return permit.release();
      state.activePermit = null;
      await saveSiteRateState(origin, state).catch(() => {});
      siteRatePermits.delete(id);
      permit.release();
    }, ttl);
  } catch {
    state.activePermit = null;
    permit.release();
    return problem("site_api_unavailable");
  }
  // The queue is released when the result arrives, so it serializes requests across tabs.
  return { ok: true, permit: id, wait_ms: Date.now() - started, rate_level: state.delayLevel };
}

async function handleRateControl(message, sender) {
  const page = parseURL(sender.url);
  if (!page || page.protocol !== "https:" || sender.frameId !== 0 || message.origin !== page.origin ||
      !siteDescriptor(message.site_id, message.origin)) return problem("invalid_request");
  if (message.action === "permit") return acquireSitePermit(page.origin, 40000,
    validRateStage(message.stage) ? message.stage : "ordinary", message.site_id);
  if (message.action !== "result" || typeof message.permit !== "string") return problem("invalid_request");
  let permit = siteRatePermits.get(message.permit);
  const state = permit?.state || await siteRateState(page.origin);
  if (!permit && state.activePermit?.id === message.permit) {
    permit = { origin: page.origin, state, expires: state.activePermit.expires, release() {} };
  }
  if (!permit || permit.origin !== page.origin || permit.expires <= Date.now() || state.activePermit?.id !== message.permit) {
    if (permit) { permit.release(); siteRatePermits.delete(message.permit); }
    return problem("session_expired");
  }
  siteRatePermits.delete(message.permit);
  if (message.outcome === "site_rate_limited" || message.outcome === "quota_exhausted") {
    const limitedStage = ["create", "reveal"].includes(message.limited_stage) ? message.limited_stage : "other";
    const retry_until = retryUntil(state, message.retry_after_valid ? message.retry_after_ms : message.retry_until,
      message.retry_after_valid === true, limitedStage, message.outcome === "quota_exhausted");
    state.activePermit = null;
    try { await saveSiteRateState(page.origin, state); }
    finally { permit.release(); }
    return { ok: false, code: "site_rate_limited", retry_until, limited_stage: limitedStage };
  }
  if (message.outcome === "success") {
    state.successes++;
    state.rateFailures = 0;
    if (state.successes >= 10) {
      state.successes = 0;
      state.delayLevel = Math.max(0, state.delayLevel - 1);
    }
  } else state.successes = 0;
  state.activePermit = null;
  try { await saveSiteRateState(page.origin, state); }
  finally { permit.release(); }
  return { ok: true };
}

function siteProblem(result, fallback, stage) {
  const reported = result?.stage;
  const error = problem(result?.code || fallback,
    ["account", "groups", "models", "keys", "prepare"].includes(reported) ? reported : stage);
  if (error.code === "login_required" && result.login_path === "/sign-in") error.login_path = "/sign-in";
  if (["site_rate_limited", "site_quota_exhausted"].includes(error.code) && Number.isFinite(result.retry_until)) {
    error.retry_until = result.retry_until;
    if (validRateStage(result.limited_stage)) error.limited_stage = result.limited_stage;
  }
  return error;
}

function validWorkspace(sender) {
  return workspacePages.has(sender.url) && sender.origin === new URL(sender.url).origin &&
    sender.frameId === 0 && sender.documentLifecycle === "active" &&
    Number.isInteger(sender.tab?.id) && Boolean(sender.documentId);
}

function protocolID(value) {
  return typeof value === "string" && /^[1-9]\d{0,19}$/.test(value);
}

function siteText(value, emptyAllowed = false) {
  return typeof value === "string" && (emptyAllowed || value.length > 0) && value.length <= 250 &&
    value.trim() === value && !/[\x00-\x1f\x7f]/.test(value);
}

function publicIPv4(host) {
  const [a, b, c, d] = host.split(".").map(Number);
  return a > 0 && a < 224 && a !== 10 && a !== 127 &&
    !(a === 100 && b >= 64 && b <= 127) && !(a === 169 && b === 254) &&
    !(a === 168 && b === 63 && c === 129 && d === 16) &&
    !(a === 172 && b >= 16 && b <= 31) && !(a === 192 && b === 168) &&
    !(a === 192 && ((b === 0 && (c === 0 || c === 2)) || (b === 88 && c === 99))) &&
    !(a === 198 && (b === 18 || b === 19 || (b === 51 && c === 100))) &&
    !(a === 203 && b === 0 && c === 113);
}

function publicHost(host) {
  if (host.startsWith("[")) {
    const [first, second] = host.slice(1, -1).split(":").map(part => parseInt(part || "0", 16));
    return first >= 0x2000 && first <= 0x3fff &&
      !(first === 0x2001 && (second < 0x200 || second === 0xdb8)) &&
      first !== 0x2002 && !(first === 0x3fff && second < 0x1000);
  }
  if (/^\d+(?:\.\d+){3}$/.test(host)) return publicIPv4(host);
  return host.length <= 253 && host.includes(".") &&
    host.split(".").every(label => /^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$/.test(label)) &&
    !/(?:^|\.)(?:localhost|local|localdomain|internal|home\.arpa|onion)$/.test(host);
}

function siteDescriptor(siteID, origin) {
  const known = sites.get(siteID);
  if (known) {
    if (origin !== undefined && origin !== known.origin) return null;
    return { ...known, id: siteID };
  }
  const generic = genericSites.get(siteID);
  if (!generic || typeof origin !== "string" || origin.length > 270) return null;
  const page = parseURL(origin);
  if (page?.protocol !== "https:" || page.origin !== origin || page.port === "0" || !publicHost(page.hostname) ||
      workspacePages.has(origin + "/") || Array.from(sites.values()).some(site => site.origin === origin)) return null;
  // Chrome matches the scheme and host. Extension consent and navigation also bind the port.
  return { ...generic, id: siteID, origin, permission: "https://" + page.hostname + "/*" };
}

function parseURL(value) {
  try {
    return new URL(value);
  } catch {
    return null;
  }
}

function siteResponse(site) {
  return { site_id: site.id, origin: site.origin };
}

function matchesSite(message, site) {
  return (message.site_id === undefined || message.site_id === site.id) &&
    (message.origin === undefined || message.origin === site.origin);
}

async function hasSitePermission(site, batch = false) {
  if (!site.permission) {
    if (!batch && site.id !== "nexotoken") return true;
    return chrome.permissions.contains({ origins: [site.origin + "/*"] });
  }
  const grant = "site-grant:" + site.origin;
  return (await chrome.storage.local.get(grant))[grant] === site.permission &&
    await chrome.permissions.contains({ origins: [site.permission] });
}

function authorizationURL(workspaceTabID, recovery = false) {
  return authorizationPage + "#" + (recovery ? "recovery:" : "") + workspaceTabID;
}

function shuaiGroup(id) {
  return siteText(id) && id.length <= 200 && !/^auto(?::|$)/i.test(id);
}

function validGroup(site, group, batch = false) {
  if (!group || !siteText(group.name)) return false;
  const { multiplier } = group;
  if (multiplier !== null &&
      (typeof multiplier !== "number" || !Number.isFinite(multiplier) || multiplier < 0)) return false;
  if (site.id === "sub2api") return protocolID(group.id) && group.official_id === group.id;
  if (site.id === "nexotoken") return siteText(group.id) && group.official_id === group.id &&
    Array.isArray(group.models) && group.models.every(model => siteText(model));
  if (site.id === "shuai" || site.id === "newapi") return shuaiGroup(group.id) && group.official_id === group.id;
  return group.id === group.name && protocolID(group.official_id);
}

function validKey(key) {
  return Boolean(key && protocolID(key.id) && siteText(key.name) &&
    siteText(key.group_id, true) && typeof key.usable === "boolean");
}

function modelEvidence(code) {
  return code === "no_gpt_models" || code === "models_unverified";
}

function validBlockedGroup(site, group, batch) {
  if (group?.code === "marketplace_multiplier_unavailable") {
    return site.id === "nexotoken" && group.id === "marketplace" && siteText(group.name);
  }
  if (!group || !siteText(group.name) || (!["group_prerequisite", "group_unavailable"].includes(group.code) &&
      !(site.id === "sub2api" && group.code === "no_gpt_models") &&
      !((site.id === "nexotoken" || (batch && site.id === "shuai")) && modelEvidence(group.code)))) return false;
  if (site.id === "nexotoken") return siteText(group.id);
  if (site.id === "neko") return group.id === group.name;
  return site.id === "sub2api" ? protocolID(group.id) : shuaiGroup(group.id);
}

function completeCatalog(site, present, groups, blocked) {
  if (!Array.isArray(present)) return false;
  const ids = new Map();
  const officialIDs = new Set();
  for (const group of present) {
    if (!group || !siteText(group.id) || !siteText(group.name) || ids.has(group.id) ||
        officialIDs.has(group.official_id)) return false;
    if (site.id === "neko") {
      if (group.id !== group.name || !protocolID(group.official_id)) return false;
    } else if (site.id === "nexotoken") {
      if (group.id !== group.official_id) return false;
    } else if (group.official_id !== group.id || (site.id === "sub2api" && !protocolID(group.id))) {
      return false;
    }
    ids.set(group.id, group);
    officialIDs.add(group.official_id);
  }
  return groups.every(group => ids.get(group.id)?.official_id === group.official_id && ids.get(group.id).name === group.name) &&
    blocked.every(group => ids.get(group.id)?.name === group.name);
}

async function matchesAccount(site, result) {
  if (typeof result.account_id !== "string" || !protocolID(result.official_account_id)) return false;
  if (!site.permission) return site.accountPattern.test(result.account_id);
  const bytes = new TextEncoder().encode(result.official_account_id);
  const digest = new Uint8Array(await crypto.subtle.digest("SHA-256", bytes));
  const hash = Array.from(digest, byte => byte.toString(16).padStart(2, "0")).join("");
  return result.account_id === "browser:" + site.id + ":" + hash;
}

async function getSiteTab(session) {
  try {
    return await chrome.tabs.get(session.siteTabId);
  } catch {
    return null;
  }
}

async function cancelImport(session) {
  if (!session?.operationID) return;
  await chrome.scripting.executeScript({
    target: { tabId: session.siteTabId },
    func: id => globalThis.relaygaugeRequestControl?.clear(id),
    args: [session.operationID],
  }).catch(() => {});
}

async function cleanupBatch(storageKey, session) {
  await chrome.tabs.remove(session.siteTabId).catch(() => {});
  const current = (await chrome.storage.session.get(storageKey))[storageKey];
  if (current?.token === session.token) await chrome.storage.session.remove(storageKey);
}

async function closeBatch(storageKey, message, sender) {
  const session = (await chrome.storage.session.get(storageKey))[storageKey];
  const site = session && siteDescriptor(session.siteID, session.origin);
  if (session?.documentId !== sender.documentId || message.session !== session.token ||
      !site || !matchesSite(message, site)) return problem("session_expired");
  await cleanupBatch(storageKey, session);
  return { ok: true };
}

async function workspaceCurrent(sender) {
  const frame = await chrome.webNavigation.getFrame({ tabId: sender.tab.id, frameId: 0 }).catch(() => null);
  return Boolean(frame && frame.documentId === sender.documentId &&
    frame.documentLifecycle === "active" && workspacePages.has(frame.url) && (!sender.url || frame.url === sender.url));
}

async function batchPageProblem(storageKey, session, sender) {
  const current = await workspaceCurrent(sender);
  if (current && await getSiteTab(session)) return null;
  await cleanupBatch(storageKey, session);
  return problem(current ? "tab_closed" : "session_expired");
}

async function cleanupWorkspaceBatches(tabId, documentId) {
  const prefix = "batch-workspace:" + tabId;
  const stored = await chrome.storage.session.get(null);
  await Promise.all(Object.entries(stored).map(async ([key, session]) => {
    if (key !== prefix && !key.startsWith(prefix + ":")) return;
    if (documentId !== undefined && (session.documentId === documentId ||
        await workspaceCurrent({ tab: { id: tabId }, documentId: session.documentId, url: session.workspaceURL }))) return;
    await cleanupBatch(key, session);
  }));
}

async function openAuthorization(message, sender) {
  const site = siteDescriptor(message.site_id, message.origin);
  if (!site) return problem("invalid_request");
  const workspaceTabID = sender.tab.id;
  const tab = await chrome.tabs.create({ url: "about:blank", windowId: sender.tab.windowId });
  const storageKey = "authorization:" + tab.id;
  const session = {
    siteID: site.id, origin: site.origin, siteTabId: tab.id, workspaceTabID,
    documentId: sender.documentId, workspaceURL: sender.url, expires: Date.now() + expiry,
  };
  try {
    await chrome.storage.session.set({ [storageKey]: session });
    if (!await workspaceCurrent(sender)) {
      await chrome.storage.session.remove(storageKey);
      await chrome.tabs.remove(tab.id).catch(() => {});
      return problem("session_expired");
    }
    await chrome.tabs.update(tab.id, { url: authorizationURL(workspaceTabID, true) });
    return { ok: true, ...siteResponse(site) };
  } catch {
    await chrome.storage.session.remove(storageKey).catch(() => {});
    await chrome.tabs.remove(tab.id).catch(() => {});
    return problem("site_api_unavailable");
  }
}

async function siteOperation(tab, site, message, storageKey, session) {
  const previous = siteOperationQueues.get(site.origin) || Promise.resolve();
  let release;
  const turn = new Promise(resolve => { release = resolve; });
  siteOperationQueues.set(site.origin, turn);
  await previous.catch(() => {});
  try {
    const cooldownKey = "cooldown:" + site.origin;
    const rateState = await siteRateState(site.origin);
    const savedCooldown = (await chrome.storage.session.get(cooldownKey))[cooldownKey] || 0;
    const retry_until = Math.max(rateState.cooldownUntil, savedCooldown);
    if (retry_until > Date.now()) {
      rateState.cooldownUntil = retry_until;
      await saveSiteRateState(site.origin, rateState);
      return { ...problem("site_rate_limited"), retry_until,
        limited_stage: ["create", "reveal"].includes(rateState.limitedStage) ? rateState.limitedStage : "other" };
    }
    if (message.deadline <= Date.now()) return problem("site_timeout");
    const current = async () => (await chrome.storage.session.get(storageKey))[storageKey]?.token === session.token;
    if (!await current()) return problem("session_expired");
    const result = await performSiteOperation(tab, site, message, current);
    if (result?.code === "site_rate_limited") {
      const rateState = await siteRateState(site.origin);
      const until = rateState.cooldownUntil > Date.now() || (result.retry_until && result.retry_until === rateState.cooldownUntil) ? rateState.cooldownUntil :
        retryUntil(rateState, Number(result.retry_until));
      await saveSiteRateState(site.origin, rateState);
      result.retry_until = until;
      result.limited_stage = ["create", "reveal"].includes(result.limited_stage) ? result.limited_stage :
        ["create", "reveal"].includes(rateState.limitedStage) ? rateState.limitedStage : "other";
      await chrome.storage.session.remove(cooldownKey);
    }
    if (!message.batch && !await current()) return problem("session_expired");
    return result;
  } finally {
    release();
    if (siteOperationQueues.get(site.origin) === turn) siteOperationQueues.delete(site.origin);
  }
}

async function performSiteOperation(tab, site, message, current) {
  if (tab.status !== "complete") return problem("not_ready");
  if (tab.url?.startsWith(authorizationPage + "#")) return problem("not_ready");
  const frame = await chrome.webNavigation.getFrame({ tabId: tab.id, frameId: 0 });
  const page = parseURL(frame?.url);
  if (!frame?.documentId || frame.documentLifecycle !== "active" || frame.errorOccurred) return problem("not_ready");
  const pending = tab.pendingUrl && parseURL(tab.pendingUrl);
  if (page?.origin !== site.origin || (pending && pending.origin !== site.origin)) return problem("login_required");
  if (page.pathname === "/sign-in") return { ...problem("login_required"), login_path: "/sign-in" };
  if (["/login", "/register"].includes(page.pathname)) return problem("login_required");
  const isKeyPage = path => path === site.path || path === site.alternatePath;
  if (pending && !isKeyPage(pending.pathname)) return problem("not_ready");
  if (!isKeyPage(page.pathname)) {
    if (!site.returnPaths.includes(page.pathname)) return problem("key_page_required");
    await chrome.tabs.update(tab.id, { url: site.origin + site.path });
    return problem("not_ready");
  }
  let injected;
  try {
    [injected] = await chrome.scripting.executeScript({
      target: { tabId: tab.id, documentIds: [frame.documentId] },
      files: ["debug-log.js", "request-control.js", site.script],
    });
  } catch {
    logOperation(message.operation_id, site, "injection", "site_api_unavailable");
    throw new Error("site_api_unavailable");
  }
  if (injected?.documentId !== frame.documentId) {
    logOperation(message.operation_id, site, "injection", "not_ready");
    return problem("not_ready");
  }
  let result;
  try {
    if (!await current()) return problem("session_expired");
    result = await chrome.tabs.sendMessage(tab.id, { type: "relaygauge-site", ...siteResponse(site), ...message },
      { documentId: frame.documentId });
    if (!result?.ok) logOperation(message.operation_id, site, "dispatch", result?.code || "failed");
  } catch {
    logOperation(message.operation_id, site, "dispatch", "site_api_unavailable");
    throw new Error("site_api_unavailable");
  }
  if (message.action === "list" && result?.code === "legacy_login_required" && site.alternatePath &&
      page.pathname === site.path && !pending) {
    await chrome.tabs.update(tab.id, { url: site.origin + site.alternatePath });
    return problem(message.batch ? "not_ready" : "login_required", "account");
  }
  return result;
}

async function operate(message, sender) {
  if (message.action === "hello") {
    return { ok: true, version: bridgeVersion, extension_version: chrome.runtime.getManifest().version, quote_check: true, batch: true, batch_sync_parallel: true,
      authorization_recovery: true, rate_limit_recovery: true, proactive_sync: true, newapi_retry_missing: true, shuai_retry_missing: true };
  }
  const deadline = Date.now() + 89000;
  const tabId = sender.tab.id;
  const batchOpen = message.action === "batch_open";
  const batch = message.batch === true || batchOpen || message.action === "batch_close";
  if (!batch && message.action === "open_authorization") return openAuthorization(message, sender);
  const parallel = batch && message.batch_sync_parallel === true;
  const token = batchOpen ? crypto.randomUUID() : message.session;
  if (parallel && (typeof token !== "string" || !batchSessionToken.test(token))) return problem("session_expired");
  const baseKey = (batch ? "batch-workspace:" : "workspace:") + tabId;
  const storageKey = parallel ? baseKey + ":" + token : baseKey;
  if (message.action === "batch_close") return closeBatch(storageKey, message, sender);
  if (!batch && message.action === "close") {
    const saved = (await chrome.storage.session.get(storageKey))[storageKey];
    if (!saved || saved.documentId !== sender.documentId || saved.token !== token) return problem("session_expired");
    await chrome.storage.session.remove(storageKey);
    await cancelImport(saved);
    return { ok: true };
  }
  const lockKey = batch ? storageKey : tabId;
  if (workingTabs.has(lockKey)) return problem("busy");
  workingTabs.add(lockKey);
  let session;
  try {
    if (batch && !await workspaceCurrent(sender)) return problem("session_expired");
    session = (await chrome.storage.session.get(storageKey))[storageKey];
    const sameDocument = session?.documentId === sender.documentId;
    const validSession = sameDocument && session.expires > Date.now();
    const savedSite = session && siteDescriptor(session.siteID, session.origin);
    if (batchOpen) {
      const site = siteDescriptor(message.site_id, message.origin);
      if (!site) return problem("invalid_request");
      if (!await hasSitePermission(site, true)) return problem("permission_required");
      if (session) await cleanupBatch(storageKey, session);
      const tab = await chrome.tabs.create({ url: site.origin + site.path, active: false, windowId: sender.tab.windowId });
      const nextSession = {
        siteID: site.id, origin: site.origin, siteTabId: tab.id,
        documentId: sender.documentId, workspaceURL: sender.url, token, operationID: crypto.randomUUID(), expires: Date.now() + expiry,
      };
      try {
        await chrome.storage.session.set({ [storageKey]: nextSession });
      } catch (error) {
        await cleanupBatch(storageKey, nextSession);
        throw error;
      }
      const ended = await batchPageProblem(storageKey, nextSession, sender);
      if (ended) return ended;
      return { ok: true, session: nextSession.token, ...siteResponse(site) };
    }
    const quoteOnly = message.action === "quote_check";
    if (quoteOnly && !batch) return problem("invalid_request");
    if (batch && !["list", "quote_check", "prepare", "model_start", "model_finish"].includes(message.action)) return problem("invalid_request");
    if (message.action === "resume") {
      if (!session || (session.workspaceURL || productionWorkspace) !== sender.url ||
          session.expires <= Date.now() || message.session !== session.token || !savedSite || !matchesSite(message, savedSite)) {
        return problem("session_expired");
      }
      const nextSession = { ...session, documentId: sender.documentId, token: crypto.randomUUID() };
      await chrome.storage.session.set({ [storageKey]: nextSession });
      return { ok: true, session: nextSession.token, ...siteResponse(savedSite) };
    }
    if (message.action === "open") {
      const siteID = message.site_id === undefined ? "neko" : message.site_id;
      const site = siteDescriptor(siteID, message.origin);
      if (!site) return problem("invalid_request");
      const sameSite = sameDocument && savedSite?.id === siteID && savedSite.origin === site.origin;
      const permitted = await hasSitePermission(site);
      const existing = validSession && sameSite ? await getSiteTab(session) : null;
      const promptURL = authorizationURL(tabId);
      const official = permitted ? existing : existing?.url === promptURL ? existing : null;
      const tab = official || await chrome.tabs.create({ url: permitted ? site.origin + site.path : "about:blank" });
      const nextSession = official ? session : {
        siteID,
        origin: site.origin,
        siteTabId: tab.id,
        documentId: sender.documentId,
        workspaceURL: sender.url,
        accountID: sameSite ? session.accountID : undefined,
        officialAccountID: sameSite ? session.officialAccountID : undefined,
        token: crypto.randomUUID(),
        operationID: validSession && sameSite ? session.operationID : crypto.randomUUID(),
        expires: Date.now() + expiry,
      };
      nextSession.operationID ??= crypto.randomUUID();
      await chrome.storage.session.set({ [storageKey]: nextSession });
      if (!official && !permitted) {
        await chrome.tabs.update(tab.id, { url: promptURL });
      } else if (official) {
        const target = permitted && official.url === promptURL ? { url: site.origin + site.path } : {};
        await chrome.tabs.update(tab.id, { active: true, ...target });
      }
      return { ok: true, session: nextSession.token, ...siteResponse(site) };
    }
    const site = savedSite;
    if (!validSession || message.session !== session.token || !site || !matchesSite(message, site)) {
      if (batch && sameDocument && !validSession) await cleanupBatch(storageKey, session);
      return problem("session_expired");
    }
    if (message.action !== "focus" && !await hasSitePermission(site, batch)) return problem("permission_required");
    const official = await getSiteTab(session);
    if (!official) return problem("tab_closed");
    if (message.action === "model_start") return acquireSitePermit(site.origin, 40000, "models", site.id);
      if (message.action === "model_finish") {
      const result = await handleRateControl({ type: "relaygauge-rate-control", action: "result",
        origin: site.origin, site_id: site.id, permit: message.permit, outcome: message.outcome,
        retry_until: message.retry_until }, { url: site.origin + site.path, frameId: 0 });
      return result;
    }
    if (message.action === "focus") {
      await chrome.windows.update(official.windowId, { focused: true });
      await chrome.tabs.update(official.id, { active: true });
      return { ok: true };
    }
    const issuedBySite = site.id !== "neko";
    const operationID = session.operationID ?? crypto.randomUUID();
    if (message.action === "list" || quoteOnly) {
      const verifyCatalog = batch || (site.id === "nexotoken" && message.model_evidence === true);
      logOperation(operationID, site, "start", "list");
      let result;
      try {
        result = await siteOperation(official, site, {
          action: "list", batch, deadline, ...(quoteOnly ? { quote_only: true } : {}), refresh_groups: message.refresh_groups !== false, operation_id: operationID,
          ...(site.id === "nexotoken" ? { model_evidence: verifyCatalog } : {}),
        }, storageKey, session);
      } catch (error) {
        logOperation(operationID, site, "end", "site_api_unavailable");
        throw error;
      }
      logOperation(operationID, site, "end", result?.ok ? "success" : result?.code);
      if (batch) {
        const ended = await batchPageProblem(storageKey, session, sender);
        if (ended) return ended;
      }
      if (!result?.ok) return siteProblem(result, "not_ready", "groups");
      const blockedGroups = result.blocked_groups ?? [];
      const presentGroups = result.present_groups;
      if (!await matchesAccount(site, result) ||
          !Array.isArray(result.groups) || !Array.isArray(result.keys) ||
          !Array.isArray(blockedGroups) || blockedGroups.some(group => !validBlockedGroup(site, group, batch)) ||
          result.groups.some(group => !validGroup(site, group, batch)) ||
          result.keys.some(key => !validKey(key)) ||
          new Set([...result.groups, ...blockedGroups].map(({ id }) => id)).size !== result.groups.length + blockedGroups.length ||
          new Set(result.keys.map(({ id }) => id)).size !== result.keys.length) {
        return problem("site_api_unavailable");
      }
      if (verifyCatalog && (result.catalog_complete !== true || !completeCatalog(site, presentGroups, result.groups, blockedGroups))) {
        return site.id === "nexotoken" ? problem("site_incompatible", "groups") : problem("site_api_unavailable");
      }
      if (site.id === "nexotoken" && message.expected_account_id && message.expected_account_id !== result.account_id) {
        return problem("account_changed", "account");
      }
      if (session.accountID && (session.accountID !== result.account_id ||
          session.officialAccountID !== result.official_account_id)) return problem("account_changed");
      if ((await chrome.storage.session.get(storageKey))[storageKey]?.token !== session.token) return problem("session_expired");
      if (quoteOnly) {
        if (result.keys.length) return problem("site_incompatible", "groups");
        return { ok: true, account_id: result.account_id, official_account_id: result.official_account_id,
          groups: result.groups.map(({ id, official_id, name, multiplier }) => ({ id, official_id, name, multiplier })) };
      }
      await chrome.storage.session.set({
        [storageKey]: {
          ...session,
          operationID,
          accountID: result.account_id,
          officialAccountID: result.official_account_id,
          groups: result.groups.map(({ id, official_id }) => ({ id, official_id })),
          ...(issuedBySite ? { keys: result.keys.filter(key => key.usable && dedicatedKeyName.test(key.name))
            .map(({ id, name, group_id }) => ({ id, name, group_id })) } : {}),
          listedAt: Date.now(),
          expires: Date.now() + expiry,
        },
      });
      if (batch) {
        const ended = await batchPageProblem(storageKey, session, sender);
        if (ended) return ended;
      }
      // Older batch clients request model evidence only for Shuai and NexoToken.
      const showEvidence = site.id === "sub2api" ? message.sub2api_model_evidence : message.model_evidence;
      const blocked = blockedGroups.map(({ id, name, code }) => ({
        id, name, code: showEvidence !== true && modelEvidence(code) ? "group_unavailable" : code,
      }));
      return {
        ok: true,
        ...siteResponse(site),
        account_id: result.account_id,
        official_account_id: result.official_account_id,
        ...(siteText(result.station_name) ? { station_name: result.station_name } : {}),
        groups: result.groups.map(({ id, name, multiplier, official_id, models }) => ({ id, name, multiplier, official_id,
          ...(site.id === "nexotoken" ? { models } : {}) })),
        keys: result.keys.map(({ id, name, group_id, usable }) => ({ id, name, group_id, usable })),
        ...(verifyCatalog ? { catalog_complete: true,
          present_groups: presentGroups.map(({ id, official_id, name }) => ({ id, official_id, name })) } : {}),
        ...(batch || blockedGroups.length ? { blocked_groups: blocked } : {}),
      };
    }
    if (message.action === "prepare") {
      const { account_id, official_account_id, group_id, official_id, name, secret, key_id, recovery_only = false } = message;
      if (!session.accountID || account_id !== session.accountID || !siteText(group_id) ||
          official_account_id !== session.officialAccountID ||
          !session.groups?.some(group => group.id === group_id && group.official_id === official_id) ||
          Date.now() - session.listedAt > 60000 ||
          typeof name !== "string") {
        return problem("invalid_request");
      }
      if (issuedBySite) {
        const requiredName = site.id === "newapi" ? newAPIKeyName : newKeyName;
        if (secret !== undefined || typeof recovery_only !== "boolean" ||
            (key_id === undefined ? !requiredName.test(name) : !protocolID(key_id) ||
              !session.keys?.some(key => key.id === key_id && key.name === name && key.group_id === group_id))) {
          return problem("invalid_request");
        }
      } else if (!newKeyName.test(name) || typeof secret !== "string" || !/^sk-[a-f0-9]{64}$/.test(secret)) {
        return problem("invalid_request");
      }
      await chrome.storage.session.set({ [storageKey]: { ...session, operationID, groups: [], keys: [], listedAt: 0 } });
      if (batch) {
        const ended = await batchPageProblem(storageKey, session, sender);
        if (ended) return ended;
      }
      const credentials = issuedBySite ? { key_id, recovery_only } : { secret };
      if (message.retry_missing === true) {
        if (!["newapi", "shuai"].includes(site.id) || !recovery_only || key_id !== undefined) return problem("invalid_request");
        credentials.retry_missing = true;
      }
      logOperation(operationID, site, "start", "prepare");
      let result;
      try {
        result = await siteOperation(official, site, {
          action: "prepare", batch, deadline, operation_id: operationID, account_id, official_account_id, group_id, official_id, name, ...credentials,
        }, storageKey, session);
      } catch (error) {
        logOperation(operationID, site, "end", "create_uncertain");
        throw error;
      }
      logOperation(operationID, site, "end", result?.ok ? "success" : result?.code);
      if (batch) {
        const ended = await batchPageProblem(storageKey, session, sender);
        if (ended) return ended;
      }
      if (!result?.ok) return siteProblem(result, "create_uncertain", "prepare");
      const { id, group_id: actualGroup, name: actualName, usable } = result.key || {};
      const secretPattern = site.id === "sub2api" ? /^[A-Za-z0-9_-]{16,256}$/ : issuedSecret;
      if (!protocolID(id) || actualGroup !== group_id || actualName !== name || usable !== true ||
          (issuedBySite && ((key_id !== undefined && key_id !== id) ||
            typeof result.secret !== "string" || !secretPattern.test(result.secret)))) {
        return problem("create_uncertain");
      }
      return {
        ok: true,
        key: { id, group_id: actualGroup, name: actualName, usable: true },
        ...(issuedBySite ? { secret: result.secret } : {}),
      };
    }
    return problem("invalid_request");
  } catch {
    if (batch && !batchOpen && session && session.token === message.session && session.documentId === sender.documentId) {
      const ended = await batchPageProblem(storageKey, session, sender);
      if (ended) return ended;
    }
    if (message.action === "prepare") return problem("create_uncertain", "prepare");
    return problem("site_api_unavailable");
  } finally {
    workingTabs.delete(lockKey);
  }
}

async function authorize(message, sender) {
  const workspaceTabID = message.workspace_tab_id;
  const recovery = message.recovery === true;
  if (sender.id !== chrome.runtime.id || !Number.isInteger(workspaceTabID) ||
      sender.url !== authorizationURL(workspaceTabID, recovery) || sender.frameId !== 0 ||
      sender.documentLifecycle !== "active" || !Number.isInteger(sender.tab?.id)) return problem("invalid_request");
  const inspection = message.action === "inspect";
  const storageKey = recovery ? "authorization:" + sender.tab.id : "workspace:" + workspaceTabID;
  const lockKey = recovery ? storageKey : workspaceTabID;
  if (!inspection) {
    if (workingTabs.has(lockKey)) return problem("busy");
    workingTabs.add(lockKey);
  }
  try {
    const session = (await chrome.storage.session.get(storageKey))[storageKey];
    if (!session || session.siteTabId !== sender.tab.id || session.expires <= Date.now() ||
        (recovery && session.workspaceTabID !== workspaceTabID)) {
      return problem("session_expired");
    }
    const site = siteDescriptor(session.siteID, session.origin);
    const workspace = { tab: { id: workspaceTabID }, documentId: session.documentId, url: session.workspaceURL || productionWorkspace };
    if (!site || (!recovery && !site.permission && site.id !== "nexotoken") || !await workspaceCurrent(workspace)) {
      return problem("session_expired");
    }
    const permission = site.permission || site.origin + "/*";
    if (inspection) {
      const authorized = recovery && await hasSitePermission(site, true);
      return { ok: true, origin: site.origin, permission, authorized };
    }
    if (message.action !== "allow") return problem("invalid_request");
    if (!await chrome.permissions.contains({ origins: [permission] })) return problem("permission_required");
    if (site.permission) await chrome.storage.local.set({ ["site-grant:" + site.origin]: permission });
    if (!recovery) await chrome.tabs.update(sender.tab.id, { url: site.origin + site.path });
    return { ok: true };
  } finally {
    if (!inspection) workingTabs.delete(lockKey);
  }
}

chrome.runtime.onMessage.addListener((message, sender, reply) => {
  if (message?.type !== "relaygauge-site-authorization") return false;
  void authorize(message, sender).then(reply, () => reply(problem("not_ready")));
  return true;
});

chrome.runtime.onMessageExternal.addListener((message, sender, reply) => {
  if (!validWorkspace(sender) || message?.type !== channel) return false;
  void operate(message, sender).then(reply, () => reply(problem("not_ready")));
  return true;
});

chrome.tabs.onRemoved.addListener((tabId) => {
  void cleanupWorkspaceBatches(tabId).catch(() => {});
  const key = "workspace:" + tabId;
  void chrome.storage.session.get(key).then(async stored => {
    await chrome.storage.session.remove([key, "authorization:" + tabId]);
    await cancelImport(stored[key]);
  }).catch(() => {});
});

chrome.webNavigation.onCommitted.addListener(({ tabId, frameId, documentId }) => {
  if (frameId !== 0) return;
  const key = "workspace:" + tabId;
  void chrome.storage.session.get(key).then(stored => {
    if (stored[key]?.documentId !== documentId) return cancelImport(stored[key]);
  }).catch(() => {});
  void cleanupWorkspaceBatches(tabId, documentId).catch(() => {});
});

chrome.permissions.onRemoved.addListener(({ origins }) => {
  if (!origins?.length) return;
  void chrome.storage.local.get(null).then(stored => {
    const removed = Object.keys(stored).filter(key => key.startsWith("site-grant:") && origins.includes(stored[key]));
    return chrome.storage.local.remove(removed);
  }).catch(() => {});
});
