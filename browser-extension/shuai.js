"use strict";

(() => {
  const origin = "https://api.shuaiapi.com";
  if (location.origin !== origin || globalThis.relaygaugeShuaiInstalled) return;
  globalThis.relaygaugeShuaiInstalled = true;

  const accountPattern = /^browser:shuai:[a-f0-9]{64}$/;
  const keyName = /^(?:relaygauge|model-check)-[A-Za-z0-9]+$/;
  const pageSize = 100;
  const groupCacheTTL = 60000;
  const authChannel = new BroadcastChannel("hlool-auth-session");
  let authRevision = 0;
  let running = false;
  let operationID;
  let groupCache;

  authChannel.addEventListener("message", event => {
    if (event.data?.type === "login" || event.data?.type === "logout") authRevision += 1;
  });

  function fail(code) {
    throw new Error(code);
  }

  function siteFetch(input, options) {
    return globalThis.relaygaugeRequestControl ? globalThis.relaygaugeRequestControl.fetch(input, options) : fetch(input, options);
  }

  function numericID(id) {
    return Number.isSafeInteger(id) && id > 0;
  }

  function canonicalID(id) {
    return typeof id === "string" && numericID(Number(id)) && String(Number(id)) === id;
  }

  function fixedGroup(id) {
    return siteText(id, 200) && !/^auto(?::|$)/i.test(id);
  }

  function siteText(value, length) {
    return typeof value === "string" && value.length > 0 && value.length <= length &&
      value.trim() === value && !/[\u0000-\u001f\u007f]/.test(value);
  }

  function isGPTModel(model) {
    const id = model.trim().toLowerCase().replace(/^openai[/.: _-]+/, "");
    return /^(chat)?gpt[ ._-]?[0-9]/.test(id) && !/[-_.](realtime|transcribe|tts|image|embedding)([-_.:]|$)/.test(id);
  }

  function assertCurrent(session) {
    if (session.revision !== authRevision || localStorage.getItem("uid") !== session.browserID) fail("account_changed");
  }

  async function request(path, session, { method = "GET", body, failure = "site_api_unavailable" } = {}) {
    if (session) assertCurrent(session);
    const headers = { Accept: "application/json" };
    if (session?.token) headers.Authorization = "Bearer " + session.token;
    else if (session?.browserID) headers["New-Api-User"] = session.browserID;
    if (body) headers["Content-Type"] = "application/json";
    let response;
    let result;
    let outcome = "success";
    const started = Date.now();
    const stats = {};
    try {
      try {
        response = await siteFetch(origin + path, {
          method, headers,
          body: body ? JSON.stringify(body) : undefined,
          credentials: "same-origin",
          redirect: "error",
          cache: "no-store",
          stats, requestTimeoutMs: 10000,
          cacheIf: async cached => {
            let body;
            try { body = await cached.json(); } catch { return false; }
            return cached.ok && body?.success === true && body.data != null;
          },
        });
      } catch (error) {
        fail(error?.code === "site_rate_limited" ? "site_rate_limited" :
          error?.name === "TimeoutError" ? "site_timeout" : failure);
      }
      if (session) assertCurrent(session);
      if (response.status === 401 || (path === "/api/user/auth/refresh" && response.status === 403)) fail("login_required");
      if (response.status === 429) fail("site_rate_limited");
      const creating = method === "POST" && path === "/api/token/";
      if (creating && response.status === 403) fail("site_permission_denied");
      if (creating && [400, 409, 422].includes(response.status)) fail("key_create_rejected");
      if (!response.ok) fail(failure);
      result = await response.json().catch(() => fail(failure));
      if (session) assertCurrent(session);
      if (creating && result?.success === false) fail("key_create_rejected");
      if (result?.success !== true) fail(failure);
      return result.data;
    } catch (error) {
      outcome = response ? error?.message : "network_error";
      throw error;
    } finally {
      globalThis.relaygaugeDebugLog?.({ event: "request", ...stats, operation_id: operationID, stage: "request", method,
        path, request_data: body, response_data: result?.data ?? result, duration_ms: Date.now() - started,
        status: response?.status, result: outcome });
    }
  }

  async function currentSession() {
    const session = { browserID: localStorage.getItem("uid"), revision: authRevision };
    if (session.browserID != null && !canonicalID(session.browserID)) fail("login_required");
    const refresh = () => request("/api/user/auth/refresh", null, { method: "POST" });
    // Share the site's lock so its page and extension serialize refresh-cookie rotation.
    const refreshData = await navigator.locks.request(
      "hlool-auth-refresh", { signal: AbortSignal.timeout(10000) }, refresh,
    ).catch(error => {
      if (error.message !== "login_required" || !session.browserID) throw error;
      return null;
    });
    if (refreshData !== null) {
      if (typeof refreshData?.access_token !== "string" || !refreshData.access_token ||
          !numericID(refreshData.user?.id)) fail("site_api_unavailable");
      session.token = refreshData.access_token;
      session.id = String(refreshData.user.id);
    } else {
      session.id = session.browserID;
    }
    await verifyAccount(session);
    return session;
  }

  async function verifyAccount(session) {
    const data = await request("/api/user/self", session);
    if (!numericID(data?.id)) fail("site_api_unavailable");
    if (String(data.id) !== session.id || (session.browserID && session.browserID !== session.id)) fail("account_changed");
  }

  async function accountIdentity(id) {
    const hash = await crypto.subtle.digest("SHA-256", new TextEncoder().encode(id));
    const digest = Array.from(new Uint8Array(hash), byte => byte.toString(16).padStart(2, "0")).join("");
    return { account_id: "browser:shuai:" + digest, official_account_id: id };
  }

  async function groupPolicies(session) {
    let data;
    try {
      data = await request("/api/user/self/coding", session);
    } catch (error) {
      if (error.message !== "site_api_unavailable") throw error;
      return null;
    }
    if (!numericID(data?.user_id) || typeof data.global_enabled !== "boolean" || !Array.isArray(data.groups)) return null;
    if (String(data.user_id) !== session.id) fail("account_changed");
    const policies = new Map();
    for (const policy of data.groups) {
      if (typeof policy?.group_name !== "string" || policies.has(policy.group_name)) return null;
      policies.set(policy.group_name, policy);
    }
    return { enabled: data.global_enabled, deposit: data.deposit?.status, policies };
  }

  function groupEligible(group, status) {
    const policy = status?.policies.get(group.id);
    const needsPolicy = group.require_agreement === true || group.require_deposit === true;
    if (!policy) return !needsPolicy && (status !== null || group.coding === false);
    return status.enabled && policy.restricted === false && policy.eligibility_met === true &&
      (!(group.require_agreement || policy.agreement_required) || policy.agreement_accepted === true) &&
      (!(group.require_deposit || policy.deposit_required) || status.deposit === "held");
  }

  async function discoverGroups(session, groupID, batch = false) {
    const [source, policies] = await Promise.all([
      request("/api/user/self/groups", session),
      groupPolicies(session),
    ]);
    if (!source || typeof source !== "object" || Array.isArray(source)) fail("site_api_unavailable");
    const present = batch ? Object.entries(source).map(([id, group]) => {
      if (!siteText(id, 200) || !group || typeof group !== "object" || Array.isArray(group)) fail("site_api_unavailable");
      const label = typeof group?.name === "string" ? group.name.trim() : "";
      return { id, official_id: id, name: siteText(label, 200) ? label : id };
    }) : [];
    if (present.length > 200) fail("site_api_unavailable");
    const entries = Object.entries(source).filter(([id, group]) => (!groupID || id === groupID) &&
      fixedGroup(id));
    if (entries.length > 200) fail("site_api_unavailable");

    const groups = [];
    const blocked = [];
    for (const [id, group] of entries) {
      const label = typeof group?.name === "string" ? group.name.trim() : "";
      const name = siteText(label, 200) ? label : id;
      if (!groupEligible({ ...group, id }, policies)) {
        blocked.push({ id, name, code: "group_prerequisite" });
        continue;
      }
      const multiplier = Number.isFinite(group.ratio) && group.ratio >= 0 ? group.ratio : null;
      groups.push({ id, official_id: id, name, multiplier });
    }
    return { groups, blocked, present };
  }

  function keyMetadata(record) {
    const { id, group, name, status, expired_time, remain_quota, unlimited_quota } = record;
    const unexpired = Number.isSafeInteger(expired_time) && (expired_time === -1 || expired_time > Date.now() / 1000);
    const hasQuota = unlimited_quota === true || (Number.isFinite(remain_quota) && remain_quota > 0);
    const hasModels = !record.model_limits_enabled ||
      (typeof record.model_limits === "string" && record.model_limits.split(",").some(isGPTModel));
    const fixed = !record.cross_group_retry && !record.allow_group_switch && !record.switch_group_on_429;
    const usable = status === 1 && unexpired && hasQuota && hasModels && fixed &&
      !record.risk_lock_reason && !(record.risk_locked_at > 0);
    return { id: String(id), name, group_id: group, usable };
  }

  async function readKeys(session, searchName) {
    const seen = new Set();
    const records = [];
    let total;
    for (let page = 1; ; page += 1) {
      const query = new URLSearchParams({ p: page, size: pageSize });
      const path = searchName ? "/api/token/search?" : "/api/token/?";
      const data = await request(path + query, session, searchName ?
        { method: "POST", body: { keyword: searchName, token: "" } } : undefined);
      total ??= data?.total;
      const items = data?.items ?? (data?.items === null && total === 0 ? [] : undefined);
      if (!Number.isSafeInteger(total) || total < 0 || total > 5000 || data?.total !== total ||
          data.page !== page || data.page_size !== pageSize || !Array.isArray(items) ||
          items.length !== Math.min(pageSize, total - seen.size)) fail("site_api_unavailable");
      for (const item of items) {
        if (!numericID(item?.id) || seen.has(item.id) || typeof item.name !== "string") fail("site_api_unavailable");
        seen.add(item.id);
        records.push(keyMetadata(item));
      }
      if (seen.size === total) return records;
    }
  }

  function hasUsableDedicatedKey(keys, group) {
    return keys.some(key => key.group_id === group && key.usable && keyName.test(key.name));
  }

  function exactMatch(keys, { group_id: group, name }, code) {
    const matches = keys.filter(key => key.group_id === group && key.name === name);
    if (matches.length > 1) fail(code);
    return matches[0];
  }

  async function recoverKey(session, message) {
    try {
      const key = exactMatch(await readKeys(session, message.name), message, "create_uncertain");
      if (key) return key.id;
    } catch (error) {
      if (error.message !== "site_api_unavailable") throw error;
    }
    // Full pagination also covers the official list if search is briefly unavailable or stale.
    const keys = await readKeys(session).catch(error => {
      if (error.message === "site_api_unavailable") fail("create_uncertain");
      throw error;
    });
    const key = exactMatch(keys, message, "create_uncertain");
    if (!key && hasUsableDedicatedKey(keys, message.group_id)) fail("key_exists");
    if (!key) fail("create_uncertain");
    return key.id;
  }

  async function revealKey(session, id, message) {
    const path = "/api/token/" + id;
    const record = await request(path, session);
    if (!record || !numericID(record.id) || String(record.id) !== id ||
        record.name !== message.name || record.group !== message.group_id) fail("key_unusable");
    const key = keyMetadata(record);
    if (!key.usable) fail("key_unusable");
    await verifyAccount(session);
    const data = await request(path + "/key", session, { method: "POST" });
    if (typeof data?.key !== "string") fail("site_api_unavailable");
    const secret = data.key.startsWith("sk-") ? data.key : "sk-" + data.key;
    if (!/^sk-[A-Za-z0-9_-]{1,256}$/.test(secret)) fail("site_api_unavailable");
    return { ok: true, key, secret };
  }

  async function recoveryKeys(session) {
    try {
      const keys = await readKeys(session);
      if (keys.some(key => typeof key.group_id !== "string")) fail("key_list_incomplete");
      return keys;
    } catch (error) {
      if (["site_api_unavailable", "site_timeout"].includes(error.message)) fail("key_list_incomplete");
      throw error;
    }
  }

  function logRecovery(result) {
    globalThis.relaygaugeDebugLog?.({ event: "request", operation_id: operationID, stage: "prepare", result });
  }

  async function prepare(session, message) {
    const { groups, blocked } = await discoverGroups(session, message.group_id, message.batch === true);
    if (!groups.length) fail(blocked[0]?.code === "group_prerequisite" ? "group_prerequisite" : "group_unavailable");

    if (message.key_id) return revealKey(session, message.key_id, message);
    if (message.recovery_only && !message.retry_missing) return revealKey(session, await recoverKey(session, message), message);

    const keys = message.retry_missing ? await recoveryKeys(session) : await readKeys(session);
    const existing = exactMatch(keys, message, "key_duplicate");
    if (existing) {
      if (!existing.usable) fail("key_unusable");
      if (message.retry_missing) logRecovery("retry_found");
      return revealKey(session, existing.id, message);
    }
    if (hasUsableDedicatedKey(keys, message.group_id)) fail("key_exists");
    await verifyAccount(session);

    let data;
    if (message.retry_missing) logRecovery("retry_missing");
    try {
      data = await request("/api/token/", session, {
        method: "POST", failure: "create_uncertain",
        body: {
          name: message.name, group: message.group_id, expired_time: -1, unlimited_quota: true, remain_quota: 0,
          allow_user_quota_query: false, allow_group_api: false, allow_group_switch: false,
          model_limits_enabled: false, cross_group_retry: false, switch_group_on_429: false,
        },
      });
    } catch (error) {
      if (!["create_uncertain", "site_timeout"].includes(error.message)) throw error;
    }
    const id = typeof data === "number" ? data : data?.id;
    if (message.retry_missing) {
      const found = exactMatch(await recoveryKeys(session), message, "key_duplicate");
      if (!found || (numericID(id) && String(id) !== found.id)) fail("retry_uncertain");
      if (!found.usable) fail("key_unusable");
      logRecovery("retry_confirmed");
      return revealKey(session, found.id, message);
    }
    return revealKey(session, numericID(id) ? String(id) : await recoverKey(session, message), message);
  }

  async function operate(message) {
    operationID = message.operation_id;
    globalThis.relaygaugeRequestControl?.begin(operationID,
      message.retry_missing === true || (message.action === "list" && message.refresh_groups !== false), { deadline: message.deadline });
    if (location.pathname !== "/keys") fail("login_required");
    const session = await currentSession();
    globalThis.relaygaugeRequestControl?.bindAccount(session.id);
    const account = await accountIdentity(session.id);
    if (message.action === "prepare") {
      if (account.account_id !== message.account_id || account.official_account_id !== message.official_account_id) fail("account_changed");
      return prepare(session, message);
    }
    if (!groupCache || groupCache.operationID !== operationID || message.refresh_groups !== false || groupCache?.batch !== (message.batch === true) || groupCache?.accountID !== session.id ||
        groupCache.authRevision !== authRevision || Date.now() >= groupCache.expires) {
      const [discovery, settings] = await Promise.all([
        discoverGroups(session, undefined, message.batch === true),
        message.quote_only ? null : request("/api/status", null).catch(() => null),
      ]);
      assertCurrent(session);
      const name = typeof settings?.system_name === "string" ? settings.system_name.trim() : "";
      groupCache = { operationID, ...discovery, name, batch: message.batch === true, accountID: session.id, authRevision: session.revision, expires: Date.now() + groupCacheTTL };
    }
    const { groups, blocked, name, present } = groupCache;
    const allowed = new Set(groups.map(group => group.id));
    const keys = !message.quote_only && groups.length ? (await readKeys(session))
      .filter(key => allowed.has(key.group_id) && siteText(key.name, 250)) : [];
    assertCurrent(session);
    return { ok: true, ...account, station_name: name, groups, keys, blocked_groups: blocked,
      ...(message.batch ? { catalog_complete: true, present_groups: present } : {}) };
  }

  chrome.runtime.onMessage.addListener((message, sender, reply) => {
    const respond = result => reply(globalThis.relaygaugeRequestControl?.finish(result) ?? result);
    if (sender.id !== chrome.runtime.id || message?.type !== "relaygauge-site") return false;
    if ((message.retry_missing !== undefined && (message.retry_missing !== true || message.action !== "prepare" ||
          message.recovery_only !== true || message.key_id !== undefined)) ||
        message.origin !== origin || !["list", "prepare"].includes(message.action) ||
        (message.action === "prepare" && (typeof message.account_id !== "string" || !accountPattern.test(message.account_id) ||
          !canonicalID(message.official_account_id) || !fixedGroup(message.group_id) || message.official_id !== message.group_id ||
          typeof message.name !== "string" || message.name.length > 110 || !keyName.test(message.name) ||
          (message.key_id != null && !canonicalID(message.key_id)) || typeof message.recovery_only !== "boolean"))) {
      respond({ ok: false, code: "invalid_request" });
      return false;
    }
    globalThis.relaygaugeSiteID = "shuai";
    if (running) {
      respond({ ok: false, code: "busy" });
      return false;
    }
    running = true;
    void operate(message).finally(() => { running = false; }).then(respond, error => {
      const known = ["login_required", "account_changed", "group_unavailable", "group_prerequisite", "create_uncertain",
        "key_duplicate", "key_list_incomplete", "retry_uncertain", "site_permission_denied", "key_create_rejected",
        "key_exists", "key_unusable", "site_api_unavailable", "site_rate_limited", "site_timeout"];
      respond({ ok: false, code: known.includes(error?.message) ? error.message : "site_api_unavailable" });
    });
    return true;
  });
})();
