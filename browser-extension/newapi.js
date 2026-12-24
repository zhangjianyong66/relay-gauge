"use strict";

(() => {
  const origin = location.origin;
  if (window.top !== window || !origin.startsWith("https://") || globalThis.relaygaugeNewAPIInstalled) return;
  globalThis.relaygaugeNewAPIInstalled = true;

  const managementPaths = ["/keys", "/console/token"];
  const yyAPI = origin === "https://www.yyapi.cloud";
  const linkAGI = origin === "https://api.linktoagi.com";
  const tokenPath = "/api/token/";
  const refreshPath = "/api/user/auth/refresh";
  const dedicatedName = /^(?:relaygauge|model-check)-[A-Za-z0-9]{1,98}$/;
  const operationName = /^(?:relaygauge|model-check)-(?:[a-f0-9]{18}|[a-f0-9]{24})$/;
  const pageSize = 100;
  const groupCacheTTL = 60000;
  const authChannel = new BroadcastChannel("new-api:auth-session");
  const authErrors = new Map([
    ["AUTH_SESSION_MISMATCH", "account_changed"],
    ["AUTH_UNAUTHORIZED", "login_required"],
    ["AUTH_SESSION_REVOKED", "login_required"],
    ["AUTH_TOKEN_EXPIRED", "login_required"],
    ["AUTH_SESSION_REQUIRED", "site_permission_denied"],
    ["AUTH_SESSION_ISSUANCE_LIMIT", "site_rate_limited"],
  ]);
  let revision = 0;
  let accessSession;
  let taskSession;
  let keyCache;
  let groupCache;
  let running = false;
  let operationID;

  authChannel.addEventListener("message", event => {
    const { kind, sid } = event.data || {};
    if ((kind === "authenticated" || kind === "signed_out") && typeof sid === "string") revision += 1;
  });

  class SiteError extends Error {
    constructor(code, stage) {
      super(code);
      this.stage = stage;
    }
  }

  function fail(code, stage) {
    throw new SiteError(code, stage);
  }

  function siteFetch(input, options) {
    return globalThis.relaygaugeRequestControl ? globalThis.relaygaugeRequestControl.fetch(input, options) : fetch(input, options);
  }

  function numericID(value) {
    return Number.isSafeInteger(value) && value > 0;
  }

  function canonicalID(value) {
    return typeof value === "string" && numericID(Number(value)) && value === String(Number(value));
  }

  function siteText(value, limit = 250) {
    return typeof value === "string" && value.length > 0 && value.length <= limit &&
      value.trim() === value && !/[\x00-\x1f\x7f]/.test(value);
  }

  function fixedGroup(group) {
    return siteText(group, 200) && !/^auto(?::|$)/i.test(group);
  }

  function isGPT(model) {
    const id = model.trim().toLowerCase().replace(/^openai[/.: _-]+/, "");
    return /^(chat)?gpt[ ._-]?[0-9]/.test(id) && !/[-_.](realtime|transcribe|tts|image|embedding)([-_.:]|$)/.test(id);
  }

  function legacyUserID() {
    try {
      if (linkAGI) {
        const uid = localStorage.getItem("uid");
        if (uid !== null) return canonicalID(uid) ? uid : "";
      }
      const id = JSON.parse(localStorage.getItem("user"))?.id;
      return numericID(id) ? String(id) : "";
    } catch {
      return "";
    }
  }

  function assertCurrent(session, stage) {
    if (session.revision !== revision || session.page !== location.pathname ||
        (session.cookie && legacyUserID() !== session.id)) {
      fail("account_changed", stage);
    }
  }

  function responseFailure(response, result, session) {
    const auth = authErrors.get(result?.code);
    if (auth) return auth;
    if (session?.cookie && /New-Api-User 与登录用户不匹配/.test(result?.message)) return "account_changed";
    if (session?.cookie && /用户已被封禁|权限不足/.test(result?.message)) return "site_permission_denied";
    if (response.status === 401) return "login_required";
    if (response.status === 403 || response.headers?.get("cf-mitigated") === "challenge") return "site_permission_denied";
    if (response.status === 429) return "site_rate_limited";
    if ([408, 504].includes(response.status)) return "site_timeout";
    if ([404, 405, 501].includes(response.status)) return "site_incompatible";
    if (!response.ok || result?.success === false) return "site_api_unavailable";
    if (result?.success !== true) return "site_incompatible";
    return "";
  }

  function requestFailure(error) {
    if (error?.code === "site_rate_limited") return "site_rate_limited";
    return ["TimeoutError", "AbortError"].includes(error?.name) ? "site_timeout" : "site_api_unavailable";
  }

  async function request(path, session, stage, { method = "GET", body, sid } = {}) {
    if (session) assertCurrent(session, stage);
    const refresh = path === refreshPath;
    const headers = { Accept: "application/json" };
    if (session?.token) headers.Authorization = "Bearer " + session.token;
    if (session?.cookie) headers["New-Api-User"] = session.id;
    if (sid) headers["X-Auth-Session"] = sid;
    if (body) headers["Content-Type"] = "application/json";
    let response;
    let result;
    let outcome = "success";
    const started = Date.now();
    const stats = {};
    try {
      try {
        response = await siteFetch(origin + path, {
          method, headers, body: body ? JSON.stringify(body) : undefined,
          credentials: refresh || session?.cookie ? "same-origin" : "omit",
          redirect: "error", cache: "no-store", stats, requestTimeoutMs: 10000,
          cacheIf: async cached => {
            let body;
            try { body = await cached.json(); } catch { return false; }
            return cached.ok && body?.data != null && !responseFailure(cached, body, session);
          },
        });
      } catch (error) {
        if (session) assertCurrent(session, stage);
        fail(requestFailure(error), stage);
      }
      try {
        result = await response.json();
      } catch (error) {
        if (session) assertCurrent(session, stage);
        if (response.ok && error?.name !== "SyntaxError") fail(requestFailure(error), stage);
      }
      if (session) assertCurrent(session, stage);
      const failure = responseFailure(response, result, session);
      if (failure) fail(failure, stage);
      return result.data;
    } catch (error) {
      outcome = error?.message || "request_failed";
      throw error;
    } finally {
      globalThis.relaygaugeDebugLog?.({ event: "request", ...stats, operation_id: operationID, stage,
        method, path, request_data: body, response_data: result?.data ?? result,
        duration_ms: Date.now() - started, status: response?.status, result: outcome });
    }
  }

  async function refreshSession(previous, page) {
    const started = revision;
    let data;
    try {
      data = await navigator.locks.request("new-api:auth-refresh", { signal: AbortSignal.timeout(10000) }, () => {
        assertCurrent({ revision: started, page }, "account");
        return request(refreshPath, null, "account", { method: "POST", sid: previous?.sid });
      });
    } catch (error) {
      assertCurrent({ revision: started, page }, "account");
      if (error instanceof SiteError) throw error;
      fail(requestFailure(error), "account");
    }
    assertCurrent({ revision: started, page }, "account");
    const { user, session, access_token: token, access_expires_at: expires } = data || {};
    const id = String(user?.id);
    if (previous && ((numericID(user?.id) && id !== previous.id) ||
        (siteText(session?.sid) && session.sid !== previous.sid))) fail("account_changed", "account");
    if (!numericID(user?.id) || !siteText(session?.sid) || !siteText(token, 4096) || !Number.isFinite(expires)) {
      fail("site_incompatible", "account");
    }
    if (expires <= Date.now() / 1000) fail("login_required", "account");
    return { id, token, sid: session.sid, page, revision: started, expires };
  }

  async function verifyAccount(session, stage = "account") {
    const user = await request("/api/user/self", session, stage);
    if (!numericID(user?.id)) fail("site_incompatible", stage);
    if (String(user.id) !== session.id) fail("account_changed", stage);
  }

  async function currentSession(page, recheck) {
    const sameTask = typeof operationID === "string" && taskSession?.operationID === operationID &&
      taskSession.page === page && taskSession.revision === revision;
    if (sameTask && (taskSession.cookie || taskSession.expires > Date.now() / 1000 + 60)) {
      assertCurrent(taskSession, "account");
      if (recheck || Date.now() - taskSession.verifiedAt >= 60000) {
        await verifyAccount(taskSession);
        taskSession.verifiedAt = Date.now();
      }
      return taskSession;
    }
    const previous = accessSession?.revision === revision && !accessSession.cookie ? accessSession : undefined;
    let session;
    try {
      session = await refreshSession(previous, page);
      accessSession = session;
    } catch (error) {
      if (error.message !== "site_incompatible" || previous) throw error;
      session = { cookie: true, id: legacyUserID(), page, revision };
      if (!session.id) fail(page === "/keys" ? "legacy_login_required" : "login_required", "account");
    }
    try {
      await verifyAccount(session);
    } catch (error) {
      if (session.cookie && page === "/keys" && error.message === "login_required") {
        fail("legacy_login_required", "account");
      }
      throw error;
    }
    if (typeof operationID === "string") session.operationID = operationID;
    session.verifiedAt = Date.now();
    if (typeof operationID === "string") taskSession = session;
    return session;
  }

  async function accountIdentity(id) {
    const hash = await crypto.subtle.digest("SHA-256", new TextEncoder().encode(id));
    const digest = Array.from(new Uint8Array(hash), byte => byte.toString(16).padStart(2, "0")).join("");
    return { account_id: "browser:newapi:" + digest, official_account_id: id };
  }

  async function discoverGroups(session, selected, batch = false) {
    const source = await request("/api/user/self/groups", session, "groups");
    if (!source || typeof source !== "object" || Array.isArray(source) || Object.keys(source).length > 200) {
      fail("site_incompatible", "groups");
    }
    const present = batch ? Object.entries(source).map(([id, group]) => {
      if (!siteText(id, 200) || !group || typeof group !== "object" || Array.isArray(group)) {
        fail("site_incompatible", "groups");
      }
      const label = typeof group?.desc === "string" ? group.desc.trim() : "";
      return { id, official_id: id, name: siteText(label) ? label : id };
    }) : [];
    const entries = Object.entries(source).filter(([id, group]) => (!selected || id === selected) &&
      fixedGroup(id));
    const groups = [];
    const blocked = [];
    for (const [id, group] of entries) {
      const label = typeof group?.desc === "string" ? group.desc.trim() : "";
      const name = siteText(label) ? label : id;
      const multiplier = Number.isFinite(group.ratio) && group.ratio >= 0 ? group.ratio : null;
      groups.push({ id, official_id: id, name, multiplier });
    }
    return { groups, blocked, present };
  }

  function keyMetadata(record, session, stage) {
    const { id, user_id, group, name, status, expired_time, remain_quota, unlimited_quota } = record || {};
    if (user_id != null && String(user_id) !== session.id) fail("account_changed", stage);
    if (!numericID(id) || typeof name !== "string" || typeof group !== "string") fail("site_incompatible", stage);
    const unexpired = Number.isSafeInteger(expired_time) && (expired_time === -1 || expired_time > Date.now() / 1000);
    const hasQuota = unlimited_quota === true || (Number.isFinite(remain_quota) && remain_quota > 0);
    const hasModels = record.model_limits_enabled === false ||
      (typeof record.model_limits === "string" && record.model_limits.split(",").some(isGPT));
    const fixed = fixedGroup(group) && !record.cross_group_retry && !record.allow_group_switch;
    return { id: String(id), name, group_id: group, usable: status === 1 && unexpired && hasQuota && hasModels && fixed };
  }

  function sameKeyCacheSession(cache, session) {
    return typeof operationID === "string" && cache && cache.id === session.id && cache.sid === session.sid && cache.page === session.page &&
      cache.revision === session.revision && cache.operationID === operationID && cache.expires > Date.now();
  }

  function rememberVerifiedKey(session, key) {
    if (!sameKeyCacheSession(keyCache, session)) return;
    keyCache.keys = [...keyCache.keys.filter(item => item.id !== key.id), key];
  }

  async function readKeys(session) {
    if (sameKeyCacheSession(keyCache, session)) return keyCache.keys.map(key => ({ ...key }));
    const seen = new Set();
    const records = [];
    let total;
    for (let page = 1; page <= 51; page += 1) {
      const query = new URLSearchParams({ p: page, [yyAPI || linkAGI ? "size" : "page_size"]: pageSize });
      const data = await request(tokenPath + "?" + query, session, "keys");
      if (data?.page !== page || data.page_size !== pageSize || !Number.isSafeInteger(data.total) ||
          data.total < 0 || data.total > 5000 || !Array.isArray(data.items) || data.items.length > pageSize) {
        fail("site_incompatible", "keys");
      }
      if (total !== undefined && data.total !== total) fail("site_api_unavailable", "keys");
      total = data.total;
      for (const item of data.items) {
        const key = keyMetadata(item, session, "keys");
        if (seen.has(key.id) || seen.size >= 5000) fail("site_api_unavailable", "keys");
        seen.add(key.id);
        records.push(key);
      }
      if (seen.size === total) {
        keyCache = { id: session.id, sid: session.sid, page: session.page, revision: session.revision,
          operationID, expires: Date.now() + 60000, keys: records.map(key => ({ ...key })) };
        return records;
      }
      if (seen.size > total || data.items.length < pageSize) fail("site_api_unavailable", "keys");
    }
    fail("site_api_unavailable", "keys");
  }

  function exactMatch(keys, message) {
    const { group_id: group, name } = message;
    const matches = keys.filter(key => key.group_id === group && key.name === name);
    if (matches.length > 1) fail(message.retry_missing ? "key_duplicate" : "create_uncertain", "prepare");
    return matches[0];
  }

  async function recoverKey(session, message) {
    const keys = await readKeys(session);
    const key = exactMatch(keys, message);
    if (!key) fail("create_uncertain", "prepare");
    return key.id;
  }

  function keySecret(raw) {
    if (typeof raw !== "string" || !raw) return "";
    const secret = raw.startsWith("sk-") ? raw : "sk-" + raw;
    return /^sk-[A-Za-z0-9_-]{1,256}$/.test(secret) ? secret : "";
  }

  async function revealKey(session, id, message) {
    const path = tokenPath + id;
    const record = await request(path, session, "prepare");
    const key = keyMetadata(record, session, "prepare");
    if (key.id !== id || key.name !== message.name || key.group_id !== message.group_id || !key.usable) {
      fail("key_unusable", "prepare");
    }
    rememberVerifiedKey(session, key);
    let secret = session.cookie ? keySecret(record.key) : "";
    if (!secret) {
      const data = await request(path + "/key", session, "prepare", { method: "POST" });
      secret = keySecret(data?.key);
    }
    if (!secret) fail("key_unusable", "prepare");
    return { ok: true, key, secret };
  }

  function logRecovery(result) {
    globalThis.relaygaugeDebugLog?.({ event: "request", operation_id: operationID, stage: "prepare", result });
  }

  async function recoveryKeys(session) {
    keyCache = undefined;
    try {
      return await readKeys(session);
    } catch (error) {
      if (["site_api_unavailable", "site_timeout", "site_incompatible"].includes(error.message)) {
        fail("key_list_incomplete", "keys");
      }
      throw error;
    }
  }

  async function prepare(session, message) {
    const { groups, blocked } = await discoverGroups(session, message.group_id, message.batch === true);
    if (!groups.length) fail("group_unavailable", blocked.length ? "models" : "groups");
    const keys = message.retry_missing ? await recoveryKeys(session) : await readKeys(session);
    if (message.key_id) {
      const key = keys.find(key => key.id === message.key_id);
      if (!key || key.name !== message.name || key.group_id !== message.group_id || !key.usable) {
        fail("key_unusable", "prepare");
      }
      return revealKey(session, key.id, message);
    }
    const existing = exactMatch(keys, message);
    if (existing) {
      if (!existing.usable) fail("key_unusable", "prepare");
      if (message.retry_missing) logRecovery("retry_found");
      return revealKey(session, existing.id, message);
    }
    if (message.recovery_only && !message.retry_missing) fail("create_uncertain", "prepare");
    if (keys.some(key => key.group_id === message.group_id && key.usable && dedicatedName.test(key.name))) {
      fail("key_exists", "prepare");
    }
    if (session.cookie && message.name.length > 30) fail("key_unusable", "prepare");
    const previousKeyCache = sameKeyCacheSession(keyCache, session) ? keyCache : undefined;
    keyCache = undefined;
    let data;
    if (message.retry_missing) logRecovery("retry_missing");
    try {
      data = await request(tokenPath, session, "prepare", {
        method: "POST",
        body: {
          name: message.name, group: message.group_id, expired_time: -1, unlimited_quota: true, remain_quota: 0,
          allow_user_quota_query: false, model_limits_enabled: false, cross_group_retry: false,
          ...(yyAPI ? { model_limits: "", allow_ips: "", auto_groups: [] } : {}),
        },
      });
    } catch (error) {
      if (!["site_api_unavailable", "site_timeout", "site_incompatible"].includes(error.message)) throw error;
    }
    const id = typeof data === "number" ? data : data?.id;
    if (message.retry_missing) {
      const found = exactMatch(await recoveryKeys(session), message);
      if (!found || (numericID(id) && String(id) !== found.id)) fail("retry_uncertain", "prepare");
      if (!found.usable) fail("key_unusable", "prepare");
      logRecovery("retry_confirmed");
      return revealKey(session, found.id, message);
    }
    const keyID = numericID(id) ? String(id) : await recoverKey(session, message);
    const verified = await revealKey(session, keyID, message);
    if (previousKeyCache && numericID(id)) {
      keyCache = { ...previousKeyCache, expires: Date.now() + 60000,
        keys: [...previousKeyCache.keys.filter(key => key.id !== verified.key.id), verified.key] };
    }
    return verified;
  }

  async function operate(message) {
    operationID = message.operation_id;
    globalThis.relaygaugeSiteID = "newapi";
    globalThis.relaygaugeRequestControl?.begin(operationID,
      message.retry_missing === true || (message.action === "list" && message.refresh_groups !== false), { deadline: message.deadline });
    const page = location.pathname;
    if (!managementPaths.includes(page)) fail("login_required", "account");
    const preparing = message.action === "prepare";
    const session = await currentSession(page, message.retry_missing === true || (!preparing && message.refresh_groups !== false));
    globalThis.relaygaugeRequestControl?.bindAccount(session.id);
    const account = await accountIdentity(session.id);
    if (preparing) {
      if (account.account_id !== message.account_id || account.official_account_id !== message.official_account_id) {
        fail("account_changed", "account");
      }
      return prepare(session, message);
    }
    const cached = message.batch && message.refresh_groups === false && groupCache?.id === session.id && groupCache.operationID === operationID &&
      groupCache.page === session.page && groupCache.sid === session.sid &&
      groupCache.revision === session.revision && groupCache.expires > Date.now();
    let discovery = groupCache?.discovery;
    if (!cached) {
      const groups = await discoverGroups(session, undefined, message.batch === true);
      const settings = message.quote_only ? null : await request("/api/status", null, "account").catch(() => null);
      const name = typeof settings?.system_name === "string" ? settings.system_name.trim() : "";
      discovery = { ...groups, name };
      if (message.batch) {
        groupCache = { operationID, discovery, id: session.id, sid: session.sid, page: session.page,
          revision: session.revision, expires: Date.now() + groupCacheTTL };
      }
    }
    const { groups, blocked, present, name } = discovery;
    const allowed = new Set(groups.map(group => group.id));
    const keys = !message.quote_only && groups.length ? (await readKeys(session))
      .filter(key => allowed.has(key.group_id) && siteText(key.name)) : [];
    assertCurrent(session, "account");
    return { ok: true, ...account, station_name: siteText(name) ? name : "New API", groups, keys, blocked_groups: blocked,
      ...(message.batch ? { catalog_complete: true, present_groups: present } : {}) };
  }

  chrome.runtime.onMessage.addListener((message, sender, reply) => {
    const respond = result => reply(globalThis.relaygaugeRequestControl?.finish(result) ?? result);
    if (sender.id !== chrome.runtime.id || message?.type !== "relaygauge-site" || message.site_id !== "newapi") return false;
    if (message.retry_missing !== undefined && (message.retry_missing !== true || message.action !== "prepare" ||
        message.recovery_only !== true || message.key_id !== undefined)) {
      respond({ ok: false, code: "invalid_request" });
      return false;
    }
    if (message.origin !== origin || !["list", "prepare"].includes(message.action) ||
        (message.action === "prepare" && (!/^browser:newapi:[a-f0-9]{64}$/.test(message.account_id) ||
          !canonicalID(message.official_account_id) || !fixedGroup(message.group_id) || message.official_id !== message.group_id ||
          typeof message.recovery_only !== "boolean" || typeof message.name !== "string" ||
          (message.key_id == null ? !operationName.test(message.name) : !canonicalID(message.key_id) || !dedicatedName.test(message.name))))) {
      respond({ ok: false, code: "invalid_request" });
      return false;
    }
    if (running) {
      respond({ ok: false, code: "busy" });
      return false;
    }
    running = true;
    void operate(message).finally(() => { running = false; }).then(respond, error => {
      if (["account_changed", "login_required", "legacy_login_required"].includes(error.message)) taskSession = undefined;
      if (error instanceof SiteError) respond({ ok: false, code: error.message, stage: error.stage });
      else respond({ ok: false, code: "site_api_unavailable", stage: message.action === "prepare" ? "prepare" : "account" });
    });
    return true;
  });
})();
