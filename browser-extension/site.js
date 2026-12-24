"use strict";

(() => {
  const nekoOrigin = "https://www.999555999.com";
  const origin = location.origin;
  if (!origin.startsWith("https://") || globalThis.relaygaugeSiteInstalled) return;
  globalThis.relaygaugeSiteInstalled = true;

  const accountPattern = /^browser:aff:[a-f0-9]{64}$/;
  const sub2APIAccountPattern = /^browser:sub2api:[a-f0-9]{64}$/;
  const totkn = origin === "https://totkn.com";
  const personalScope = totkn ? "?scope=personal" : "";
  const sub2APIResponseErrors = new Map([
    [401, "login_required"], [403, "site_permission_denied"], [429, "site_rate_limited"],
    [408, "site_timeout"], [504, "site_timeout"],
    [404, "site_incompatible"], [405, "site_incompatible"], [410, "site_incompatible"],
  ]);
  const keyName = /^(?:relaygauge|model-check)-[A-Za-z0-9]+$/;
  const pageSize = 100;
  let running = false;
  let operationID;

  function fail(code, stage) {
    throw Object.assign(new Error(code), { stage });
  }

  function siteFetch(input, options) {
    return globalThis.relaygaugeRequestControl ? globalThis.relaygaugeRequestControl.fetch(input, options) : fetch(input, options);
  }

  function browserToken() {
    return localStorage.getItem("auth_token");
  }

  async function request(path, token, body) {
    const headers = { Accept: "application/json" };
    if (token) headers.Authorization = "Bearer " + token;
    if (body) {
      headers["Content-Type"] = "application/json";
      headers["Idempotency-Key"] = body.name;
    }
    const stats = {};
    const options = {
      method: body ? "POST" : "GET", headers, body: body ? JSON.stringify(body) : undefined,
      credentials: "same-origin", redirect: "error", cache: "no-store", stats, requestTimeoutMs: 12000,
      cacheIf: async cached => {
        const result = await cached.json();
        return result?.code === 0 && result.data != null;
      },
    };
    const started = Date.now();
    const trace = {};
    let outcome = "success";
    try {
      if (origin !== nekoOrigin) return await requestSub2API(path, token, options, trace);
      const response = await siteFetch(origin + path, options);
      trace.response = response;
      if (response.status === 401) fail("login_required");
      if (response.status === 429 && !body) fail("site_rate_limited");
      if (response.status === 403 && !body) fail("site_api_unavailable");
      const result = await response.json();
      trace.result = result;
      if (result?.code === 401) fail("login_required");
      if (!response.ok || result?.code !== 0 || result.data == null) fail(body ? "create_uncertain" : "site_api_unavailable");
      return result.data;
    } catch (error) {
      if (error?.name === "TimeoutError") { outcome = "timeout"; fail(body ? "create_uncertain" : "site_timeout"); }
      else if (error?.name === "SyntaxError") outcome = "site_incompatible";
      else outcome = error?.message || "request_failed";
      throw error;
    } finally {
      globalThis.relaygaugeDebugLog?.({ event: "request", ...stats, operation_id: operationID, stage: "request",
        method: options.method, path, request_data: body, response_data: trace.result?.data ?? trace.result,
        duration_ms: Date.now() - started, status: trace.response?.status, result: outcome });
    }
  }

  async function requestSub2API(path, token, options, trace) {
    if (token) assertSub2APISession(token);
    let response;
    try {
      response = await siteFetch(origin + path, options);
      trace.response = response;
    } catch (error) {
      if (token) assertSub2APISession(token);
      fail(error?.code === "site_rate_limited" ? "site_rate_limited" : error?.name === "TimeoutError" ? "site_timeout" : "site_api_unavailable");
    }
    // A 401 can make the panel clear its session or redirect before fetch resolves.
    if (response.status === 401) fail("login_required");
    if (token) assertSub2APISession(token);
    if (response.headers?.get("cf-mitigated") === "challenge") fail("site_permission_denied");
    const httpError = sub2APIResponseErrors.get(response.status);
    if (httpError) fail(httpError);
    if (!response.ok) fail("site_api_unavailable");

    let result;
    try {
      result = await response.json();
      trace.result = result;
    } catch (error) {
      if (token) assertSub2APISession(token);
      if (error?.name === "TimeoutError") fail("site_timeout");
      fail(error?.name === "SyntaxError" ? "site_incompatible" : "site_api_unavailable");
    }
    if (token) assertSub2APISession(token);
    const resultError = sub2APIResponseErrors.get(result?.code);
    if (resultError) fail(resultError);
    if (Number.isInteger(result?.code) && result.code >= 400) fail("site_api_unavailable");
    if (result?.code !== 0 || result.data == null) fail("site_incompatible");
    return result.data;
  }

  async function accountID(token) {
    const { aff_code: code, user_id: userID } = await request("/api/v1/user/aff", token);
    if (typeof code !== "string" || !/^[a-zA-Z0-9_-]{1,128}$/.test(code) || !officialID(userID)) fail("site_api_unavailable");
    return accountIdentity("aff", code, userID);
  }

  async function accountIdentity(kind, identity, userID) {
    const digest = await crypto.subtle.digest("SHA-256", new TextEncoder().encode(identity));
    const hash = Array.from(new Uint8Array(digest), byte => byte.toString(16).padStart(2, "0")).join("");
    return { account_id: "browser:" + kind + ":" + hash, official_account_id: String(userID) };
  }

  function officialID(id) {
    return Number.isSafeInteger(id) && id > 0;
  }

  function identifyGroups(source, rates = {}, batch = false) {
    if (!Array.isArray(source) || !rates || typeof rates !== "object" || Array.isArray(rates)) fail("site_api_unavailable");
    const groups = new Map();
    const names = new Set();
    const seen = new Set();
    const present = [];
    for (const group of source) {
      const { id, name, rate_multiplier: defaultRate } = group || {};
      if (!siteText(name, 200) || names.has(name) || !officialID(id) || seen.has(id)) fail("group_unavailable");
      seen.add(id);
      names.add(name);
      present.push({ id: name, official_id: String(id), name });
      if (group.platform && group.platform !== "openai") continue;
      const multiplier = rates[id] ?? defaultRate;

      groups.set(id, { id: name, official_id: String(id), name,
        multiplier: Number.isFinite(multiplier) && multiplier >= 0 ? multiplier : null });
    }
    if (!batch && !groups.size) fail("openai_unavailable");
    return { groups, present };
  }

  function keyMetadata(key, groups, formatError = "site_api_unavailable") {
    const group = groups.get(key.group_id);
    if (!group) return null;
    if (typeof key.name !== "string" || !key.name || typeof key.status !== "string") fail(formatError);
    const expires = key.expires_at == null ? Infinity : Date.parse(key.expires_at);
    const hasQuota = !(key.quota > 0 && key.quota_used >= key.quota);
    return {
      id: String(key.id),
      name: key.name,
      group_id: group.id,
      usable: key.status === "active" && expires > Date.now() && hasQuota &&
        (!totkn || (key.scope === "personal" && key.is_composite === false)),
    };
  }

  async function readKeys(token, groups, groupID, userID) {
    const formatError = userID === undefined ? "site_api_unavailable" : "site_incompatible";
    const seen = new Set();
    const keys = [];
    let total;
    for (let page = 1; ; page += 1) {
      const query = new URLSearchParams({ page, page_size: pageSize });
      if (totkn) query.set("scope", "personal");
      if (groupID) query.set("group_id", String(groupID));
      const data = await request("/api/v1/keys?" + query, token);
      total ??= data.total;
      const pages = Math.max(1, Math.ceil(total / pageSize));
      if (!Number.isSafeInteger(total) || total < 0 || total > 5000 || data.total !== total ||
          data.page !== page || data.page_size !== pageSize || data.pages !== pages ||
          !Array.isArray(data.items) || data.items.length !== Math.min(pageSize, total - seen.size)) fail(formatError);
      for (const key of data.items) {
        if (!officialID(key?.id) || seen.has(key.id) || (groupID && key.group_id !== groupID)) fail(formatError);
        if (userID !== undefined && key.user_id !== userID) fail("account_changed");
        if (totkn && key.scope !== "personal") fail(formatError);
        seen.add(key.id);
        const metadata = keyMetadata(key, groups, formatError);
        if (metadata) keys.push(metadata);
      }
      if (page === pages) return keys;
    }
  }

  function siteText(value, max) {
    return typeof value === "string" && value.length > 0 && value.length <= max &&
      value.trim() === value && !/[\u0000-\u001f\u007f]/.test(value);
  }

  function canonicalID(id) {
    return typeof id === "string" && officialID(Number(id)) && String(Number(id)) === id;
  }

  function sub2APIGroups(source, rates) {
    const groups = new Map();
    const blocked = [];
    const seen = new Set();
    const present = [];
    for (const group of source) {
      const id = group?.id;
      const rawName = totkn && siteText(group?.display_name, 200) ? group.display_name : group?.name;
      const name = typeof rawName === "string" ? rawName.trim() : "";
      if (!officialID(id) || !siteText(name, 200) || seen.has(id)) fail("group_unavailable");
      seen.add(id);
      present.push({ id: String(id), official_id: String(id), name });
      if (group.platform && group.platform !== "openai") continue;
      const multiplier = rates[id] ?? group.rate_multiplier;
      groups.set(id, { id: String(id), official_id: String(id), name,
        multiplier: Number.isFinite(multiplier) && multiplier >= 0 ? multiplier : null });
    }
    return { groups, blocked, present };
  }

  function assertSub2APISession(token) {
    if (token !== browserToken() || location.pathname !== "/keys") fail("account_changed");
  }

  async function revealSub2APIKey(token, groups, userID, id, message) {
    assertSub2APISession(token);
    const record = await request("/api/v1/keys/" + id, token);
    if (record.user_id !== userID) fail("account_changed");
    if (!officialID(record.id)) fail("key_unusable");
    const key = keyMetadata(record, groups, "site_incompatible");
    if (key?.id !== id || key.group_id !== message.group_id || key.name !== message.name || !key.usable) {
      fail("key_unusable");
    }
    const secret = record.key;
    if (typeof secret !== "string" || !/^[A-Za-z0-9_-]{16,256}$/.test(secret)) fail("site_incompatible");
    assertSub2APISession(token);
    return { ok: true, key, secret };
  }

  async function prepareSub2APIKey(token, groups, userID, message) {
    const groupID = Number(message.group_id);
    if (!groups.has(groupID)) fail("group_unavailable");
    assertSub2APISession(token);
    if (message.key_id) return revealSub2APIKey(token, groups, userID, message.key_id, message);

    const keys = await readKeys(token, groups, groupID, userID).catch(error => {
      error.stage = "keys";
      throw error;
    });
    const sameName = keys.filter(key => key.name === message.name);
    if (sameName.length === 1) return revealSub2APIKey(token, groups, userID, sameName[0].id, message);
    if (sameName.length > 1 || message.recovery_only) fail("create_uncertain");
    if (keys.some(key => key.usable && keyName.test(key.name))) fail("key_exists");
    assertSub2APISession(token);

    try {
      const created = await request("/api/v1/keys", token, {
        name: message.name, group_id: groupID,
        ...(totkn ? { scope: "personal", is_composite: false, billing_mode: "auto" } : {}),
      });
      if (officialID(created.user_id) && created.user_id !== userID) fail("account_changed");
      if (created.user_id === userID && officialID(created.id) && created.name === message.name && created.group_id === groupID) {
        return await revealSub2APIKey(token, groups, userID, String(created.id), message);
      }
    } catch (error) {
      if (["account_changed", "login_required", "key_unusable", "site_permission_denied", "site_rate_limited"].includes(error.message)) throw error;
    }
    // A failed response can follow a committed write. Recheck the complete group list without creating again.
    assertSub2APISession(token);
    const after = await readKeys(token, groups, groupID, userID).catch(error => {
      if (["account_changed", "login_required"].includes(error.message)) throw error;
      fail("create_uncertain");
    });
    const recovered = after.filter(key => key.name === message.name);
    if (recovered.length !== 1) fail("create_uncertain");
    return revealSub2APIKey(token, groups, userID, recovered[0].id, message);
  }

  async function operateSub2API(message) {
    operationID = message.operation_id;
    globalThis.relaygaugeRequestControl?.begin(operationID,
      message.action === "list" && message.refresh_groups !== false, { deadline: message.deadline });
    let stage = "account";
    try {
      const token = browserToken();
      if (location.pathname !== "/keys" || typeof token !== "string" || !token) fail("login_required");
      const user = await request("/api/v1/auth/me", token);
      if (!officialID(user.id)) fail("site_incompatible");
      const account = await accountIdentity("sub2api", String(user.id), user.id);
      globalThis.relaygaugeRequestControl?.bindAccount(String(user.id));
      const listing = message.action === "list" || message.quote_only;
      if (!listing && (account.account_id !== message.account_id || account.official_account_id !== message.official_account_id)) {
        fail("account_changed");
      }
      assertSub2APISession(token);
      stage = "groups";
      const source = await request("/api/v1/groups/available" + personalScope, token);
      const rates = await request("/api/v1/groups/rates" + personalScope, token);
      if (!Array.isArray(source) || !rates || typeof rates !== "object" || Array.isArray(rates)) fail("site_incompatible");
      const { groups, blocked, present } = sub2APIGroups(source, rates);
      if (!listing) {
        stage = "prepare";
        return await prepareSub2APIKey(token, groups, user.id, message);
      }
      stage = "keys";
      const keys = message.quote_only ? [] : await readKeys(token, groups, undefined, user.id);
      const settings = message.quote_only ? null : await request("/api/v1/settings/public").catch(() => null);
      assertSub2APISession(token);
      const stationName = typeof settings?.site_name === "string" ? settings.site_name.trim() : "";
      return { ok: true, ...account, station_name: stationName, groups: [...groups.values()], keys, blocked_groups: blocked,
        ...(message.batch ? { catalog_complete: true, present_groups: present } : {}) };
    } catch (error) {
      fail(error?.message, error?.stage || stage);
    }
  }

  async function operate(message) {
    operationID = message.operation_id;
    globalThis.relaygaugeRequestControl?.begin(operationID,
      message.action === "list" && message.refresh_groups !== false, { deadline: message.deadline });
    const token = browserToken();
    if (location.pathname !== "/keys" || !token) fail("login_required");
    const listing = message.action === "list" || message.quote_only;
    const account = await accountID(token);
    globalThis.relaygaugeRequestControl?.bindAccount(account.official_account_id);
    if (!listing && (account.account_id !== message.account_id || account.official_account_id !== message.official_account_id)) fail("account_changed");
    const source = await request("/api/v1/groups/available", token);
    const rates = listing ? await request("/api/v1/groups/rates", token) : {};
    const settings = listing && !message.quote_only ? await request("/api/v1/settings/public", token).catch(() => null) : null;
    const { groups, present } = identifyGroups(source, rates, message.batch === true);
    if (listing) {
      const keys = message.quote_only ? [] : await readKeys(token, groups);
      if (token !== browserToken()) fail("account_changed");
      const stationName = typeof settings?.site_name === "string" ? settings.site_name.trim() : "";
      return { ok: true, ...account, station_name: stationName, groups: [...groups.values()], keys,
        ...(message.batch ? { catalog_complete: true, present_groups: present } : {}) };
    }

    const match = [...groups].find(([, group]) => group.id === message.group_id);
    if (!match || match[1].official_id !== message.official_id) fail("group_unavailable");
    const [groupID] = match;
    const keys = await readKeys(token, groups, groupID);
    const existing = keys.filter(key => key.name === message.name);
    if (existing.length === 1 && existing[0].usable && token === browserToken()) return { ok: true, key: existing[0] };
    if (keys.some(key => keyName.test(key.name))) fail("key_exists");
    if (token !== browserToken()) fail("account_changed");

    try {
      const created = await request("/api/v1/keys", token, {
        name: message.name, group_id: groupID, custom_key: message.secret,
      });
      const key = keyMetadata(created, groups);
      if (officialID(created.id) && key?.group_id === message.group_id && key.name === message.name && key.usable &&
          (created.key == null || created.key === message.secret) && token === browserToken()) {
        return { ok: true, key };
      }
    } catch (error) {
      if (error.message === "login_required") throw error;
    }
    if (token === browserToken()) {
      const after = (await readKeys(token, groups, groupID)).filter(key => key.name === message.name);
      if (after.length === 1 && after[0].usable && token === browserToken()) return { ok: true, key: after[0] };
    }
    fail("create_uncertain");
  }

  chrome.runtime.onMessage.addListener((message, sender, reply) => {
    const respond = result => reply(globalThis.relaygaugeRequestControl?.finish(result) ?? result);
    if (sender.id !== chrome.runtime.id || message?.type !== "relaygauge-site") return false;
    if (running) {
      respond({ ok: false, code: "busy" });
      return false;
    }
    const generic = message.site_id === "sub2api";
    const validSite = generic
      ? origin !== nekoOrigin && window.top === window
      : origin === nekoOrigin && (message.site_id === undefined || message.site_id === "neko");
    const validPrepare = () => generic
      ? sub2APIAccountPattern.test(message.account_id) && canonicalID(message.official_account_id) &&
        canonicalID(message.group_id) && message.official_id === message.group_id &&
        (message.key_id === undefined || canonicalID(message.key_id)) &&
        (message.recovery_only === undefined || typeof message.recovery_only === "boolean") && message.secret === undefined
      : accountPattern.test(message.account_id) && typeof message.group_id === "string" && message.group_id &&
        message.group_id.length <= 200 && typeof message.secret === "string" && /^sk-[0-9a-f]{64}$/.test(message.secret);
    if (message.origin !== origin || !validSite || !["list", "prepare"].includes(message.action) ||
        (message.action === "prepare" && (typeof message.account_id !== "string" || !validPrepare() ||
          typeof message.name !== "string" || message.name.length > 110 || !keyName.test(message.name)))) {
      respond({ ok: false, code: "invalid_request" });
      return false;
    }
    globalThis.relaygaugeSiteID = message.site_id || "neko";
    running = true;
    const operation = generic ? operateSub2API : operate;
    void operation(message).then(respond, error => {
      const known = ["login_required", "account_changed", "group_unavailable", "create_uncertain",
        "key_exists", "key_unusable", "openai_unavailable", "site_api_unavailable", "site_incompatible",
        "site_permission_denied", "site_rate_limited", "site_timeout"];
      respond({ ok: false, code: known.includes(error?.message) ? error.message : "site_api_unavailable",
        ...(generic && error?.stage ? { stage: error.stage } : {}) });
    }).finally(() => { running = false; });
    return true;
  });
})();
