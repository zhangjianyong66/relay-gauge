"use strict";

(() => {
  const origin = "https://www.nexotoken.net";
  const dedicatedKeyName = /^(?:relaygauge|model-check)-[A-Za-z0-9]{1,98}$/;
  const generatedKeyName = /^(?:relaygauge|model-check)-[a-f0-9]{24}$/;
  if (location.origin !== origin || window.top !== window || globalThis.relaygaugeNexoTokenInstalled) return;
  globalThis.relaygaugeNexoTokenInstalled = true;
  let operationID;

  // 官网使用保存在 IndexedDB 中的设备私钥为每个请求签发短期证明。
  const deviceDatabase = "nexo-remembered-device-v1";
  const deviceStore = "keys";
  const deviceChallengePath = "/api/auth/devices/challenge";
  const deviceChallengeMarginMs = 5000;
  let deviceChallenge;
  let deviceChallengeFlight;

  function siteFetch(input, options) {
    if (globalThis.relaygaugeRequestControl) return globalThis.relaygaugeRequestControl.fetch(input, options);
    const { prepareHeaders, ...rest } = options;
    if (!prepareHeaders) return fetch(input, rest);
    return prepareHeaders().then(headers => fetch(input, { ...rest, headers }));
  }

  function base64URL(value) {
    const bytes = value instanceof Uint8Array ? value : new TextEncoder().encode(value);
    let binary = "";
    for (const byte of bytes) binary += String.fromCharCode(byte);
    return btoa(binary).replace(/\+/g, "-").replace(/\//g, "_").replace(/=+$/, "");
  }

  function jsonBase64URL(value) {
    return base64URL(JSON.stringify(value));
  }

  async function sha256Hex(value) {
    const digest = new Uint8Array(await crypto.subtle.digest("SHA-256", new TextEncoder().encode(value)));
    return Array.from(digest, byte => byte.toString(16).padStart(2, "0")).join("");
  }

  function deviceSession(token) {
    if (typeof token !== "string") return null;
    try {
      const parts = token.split(".");
      if (parts.length !== 3) return null;
      const encoded = parts[1].replace(/-/g, "+").replace(/_/g, "/");
      const binary = atob(encoded + "=".repeat((4 - encoded.length % 4) % 4));
      const claims = JSON.parse(new TextDecoder().decode(Uint8Array.from(binary, char => char.charCodeAt(0))));
      if (claims?.sessionType !== "remembered-device" || !Number.isSafeInteger(claims.userId) || claims.userId < 1 ||
          typeof claims.deviceId !== "string" || !/^[A-Za-z0-9_-]{1,128}$/.test(claims.deviceId) ||
          !Number.isFinite(claims.exp) || !Number.isFinite(claims.sessionStartedAt)) return null;
      return { account: String(claims.userId), deviceId: claims.deviceId };
    } catch {
      return null;
    }
  }

  function deviceKey(account, deviceId) {
    return new Promise((resolve, reject) => {
      const storage = globalThis.indexedDB;
      if (!storage) { reject(new Error("INDEXEDDB_UNAVAILABLE")); return; }
      let open;
      try {
        open = storage.open(deviceDatabase, 1);
      } catch (error) {
        reject(error);
        return;
      }
      open.onupgradeneeded = () => {
        try { open.transaction?.abort(); } catch { /* database is aborted */ }
      };
      open.onblocked = () => reject(new Error("DEVICE_STORAGE_BLOCKED"));
      open.onerror = () => reject(open.error || new Error("DEVICE_STORAGE_FAILED"));
      open.onsuccess = () => {
        const database = open.result;
        let record;
        try {
          if (!database.objectStoreNames.contains(deviceStore)) throw new Error("DEVICE_KEY_MISSING");
          const transaction = database.transaction(deviceStore, "readonly");
          const lookup = transaction.objectStore(deviceStore).get(`device:${origin}:${account}:${deviceId}`);
          lookup.onsuccess = () => { record = lookup.result; };
          transaction.oncomplete = () => {
            database.close();
            const key = record?.privateKey;
            if (!key || key.extractable !== false) reject(new Error("DEVICE_KEY_MISSING"));
            else resolve(key);
          };
          transaction.onerror = transaction.onabort = () => {
            database.close();
            reject(transaction.error || new Error("DEVICE_STORAGE_FAILED"));
          };
        } catch (error) {
          database.close();
          reject(error);
        }
      };
    });
  }

  function challengeRemainingMs(challenge, now = Date.now()) {
    return challenge.expiresAt - (challenge.serverTime + Math.max(0, now - challenge.receivedAt));
  }

  function deviceChallengeFor(deviceId, stage, signal) {
    if (deviceChallenge?.deviceId === deviceId && challengeRemainingMs(deviceChallenge) > deviceChallengeMarginMs) {
      return Promise.resolve(deviceChallenge);
    }
    if (deviceChallengeFlight?.deviceId === deviceId) return deviceChallengeFlight.promise;
    const controller = new AbortController();
    const timer = setTimeout(() => controller.abort(new DOMException("设备挑战超时", "TimeoutError")), 10000);
    const cancel = () => controller.abort(signal.reason);
    if (signal?.aborted) cancel();
    else signal?.addEventListener("abort", cancel, { once: true });
    const promise = (async () => {
      try {
        let response;
        try {
          response = await fetch(origin + deviceChallengePath, {
            method: "POST",
            headers: { Accept: "application/json", "Content-Type": "application/json" },
            body: JSON.stringify({ purpose: "request", deviceId }),
            credentials: "same-origin", redirect: "error", cache: "no-store", signal: controller.signal,
          });
        } catch (error) {
          if (signal?.aborted) throw signal.reason;
          if (controller.signal.aborted && controller.signal.reason?.name === "TimeoutError") {
            throw failure("site_timeout", stage);
          }
          throw failure("site_api_unavailable", stage);
        }
        let result;
        try { result = await response.json(); } catch { /* handled below */ }
        const code = result?.error?.code || result?.code;
        if (response.status === 429) throw failure("site_rate_limited", stage);
        if (typeof code === "string" && code.startsWith("DEVICE_")) {
          throw failure("device_verification_required", stage);
        }
        if (response.status === 401) throw failure("login_required", "account");
        if (response.status === 403) throw failure("device_verification_required", stage);
        if (!response.ok || result?.success !== true) throw failure("site_api_unavailable", stage);
        const data = result.data;
        if (data?.purpose !== "request" || typeof data.nonce !== "string" ||
            !/^[A-Za-z0-9_-]{16,128}$/.test(data.nonce) || !Number.isFinite(data.serverTime) ||
            !Number.isFinite(data.expiresAt) || data.expiresAt <= data.serverTime ||
            data.expiresAt - data.serverTime > 60000) {
          throw failure("device_verification_required", stage);
        }
        const challenge = { deviceId, nonce: data.nonce, purpose: data.purpose, serverTime: data.serverTime,
          expiresAt: data.expiresAt, receivedAt: Date.now() };
        deviceChallenge = challenge;
        return challenge;
      } finally {
        clearTimeout(timer);
        signal?.removeEventListener("abort", cancel);
      }
    })().finally(() => {
      if (deviceChallengeFlight?.promise === promise) deviceChallengeFlight = undefined;
    });
    deviceChallengeFlight = { deviceId, promise };
    return promise;
  }

  async function deviceHeaders(token, method, target, body, stage, signal) {
    const session = deviceSession(token);
    if (!session) return {};
    let privateKey;
    try {
      privateKey = await deviceKey(session.account, session.deviceId);
    } catch {
      throw failure("device_verification_required", stage);
    }
    const verb = method.toUpperCase();
    const challenge = await deviceChallengeFor(session.deviceId, stage, signal);
    const now = challenge.serverTime + Math.max(0, Date.now() - challenge.receivedAt);
    if (!Number.isFinite(now) || challenge.expiresAt - now < 1000) {
      throw failure("device_verification_required", stage);
    }
    const issuedAt = Math.floor(now / 1000);
    const bodyHash = verb === "GET" || verb === "HEAD" ? undefined : await sha256Hex(body ?? "");
    const payload = {
      nonce: challenge.nonce,
      purpose: challenge.purpose,
      origin,
      method: verb,
      target,
      ...(bodyHash === undefined ? {} : { bodyHash }),
      ath: await sha256Hex(token),
      jti: base64URL(crypto.getRandomValues(new Uint8Array(24))),
      iat: issuedAt,
      exp: Math.min(issuedAt + 55, Math.floor(challenge.expiresAt / 1000)),
    };
    const signingInput = jsonBase64URL({ alg: "ES256", typ: "nexo-device-proof+jwt" }) + "." + jsonBase64URL(payload);
    let signature;
    try {
      signature = new Uint8Array(await crypto.subtle.sign({ name: "ECDSA", hash: "SHA-256" }, privateKey,
        new TextEncoder().encode(signingInput)));
    } catch {
      throw failure("device_verification_required", stage);
    }
    if (signature.length !== 64) throw failure("device_verification_required", stage);
    return {
      "X-Nexo-Device-Origin": origin,
      "X-Nexo-Device-Proof": signingInput + "." + base64URL(signature),
    };
  }

  function accountID(id) {
    return crypto.subtle.digest("SHA-256", new TextEncoder().encode(String(id))).then(digest => {
      const hash = Array.from(new Uint8Array(digest), byte => byte.toString(16).padStart(2, "0")).join("");
      return { account_id: "browser:nexotoken:" + hash, official_account_id: String(id) };
    });
  }

  function failure(code, stage) {
    return Object.assign(new Error(code), { code, stage });
  }

  async function request(path, token, stage, { method = "GET", body } = {}) {
    const creatingKey = method === "POST" && path === "/user/apikeys";
    const unavailable = creatingKey ? "create_uncertain" : "site_api_unavailable";
    const endpoint = "/api" + path;
    const bodyText = body === undefined ? undefined : JSON.stringify(body);
    let response;
    let result;
    let outcome = "success";
    const started = Date.now();
    const stats = {};
    const headers = { Accept: "application/json", Authorization: "Bearer " + token,
      ...(method === "POST" ? { "Content-Type": "application/json" } : {}) };
    try {
      try {
        response = await siteFetch(origin + endpoint, {
          method,
          headers,
          prepareHeaders: async signal => ({ ...headers,
            ...(await deviceHeaders(token, method, endpoint, bodyText, stage, signal)) }),
          ...(bodyText === undefined ? {} : { body: bodyText }),
          credentials: "same-origin", redirect: "error", cache: "no-store", stats, requestTimeoutMs: 12000,
          cacheIf: async cached => {
            const data = await cached.json();
            if (data?.success !== true || data.error) return false;
            if (path === "/user/channel-groups") return completeList(data, data.channels, 500);
            if (path === "/models/config") return completeList(data, data.models, 20000);
            return completeList(data, data.data, 5000);
          },
        });
      } catch (error) {
        if (error?.code === "site_rate_limited") throw failure("site_rate_limited", stage);
        if (typeof error?.code === "string") throw error.stage ? error : failure(error.code, stage);
        throw failure(!creatingKey && error?.name === "TimeoutError" ? "site_timeout" : unavailable, stage);
      }
      try {
        result = await response.json();
      } catch (error) {
        if (!creatingKey && error?.name === "TimeoutError") throw failure("site_timeout", stage);
      }
      const responseCode = result?.error?.code || result?.code;
      if (responseCode === "KEY_VERIFICATION_REQUIRED") throw failure("key_verification_required", "prepare");
      if (responseCode === "KEY_VERIFICATION_SETUP_REQUIRED") throw failure("key_verification_setup_required", "prepare");
      const deviceFailure = typeof responseCode === "string" && responseCode.startsWith("DEVICE_");
      if (response.status === 401 && deviceFailure) throw failure("device_verification_required", stage);
      if (response.status === 401) throw failure("login_required", "account");
      if (response.status === 403 && deviceFailure) throw failure("device_verification_required", stage);
      if (response.status === 403) throw failure("site_permission_denied", stage);
      if (!creatingKey && response.status === 429) throw failure("site_rate_limited", stage);
      if (!creatingKey && [408, 504].includes(response.status)) throw failure("site_timeout", stage);
      if (!creatingKey && response.ok && result === undefined) throw failure("site_incompatible", stage);
      if (!response.ok || result?.success !== true) throw failure(unavailable, stage);
      return result;
    } catch (error) {
      outcome = error?.code || "request_failed";
      throw error;
    } finally {
      globalThis.relaygaugeDebugLog?.({ event: "request", ...stats, operation_id: operationID, stage, method,
        path: endpoint, request_data: body, response_data: result?.data ?? result,
        duration_ms: Date.now() - started, status: response?.status, result: outcome });
    }
  }

  async function verifyAccount(token) {
    const result = await request("/auth/verify", token, "account");
    if (!Number.isSafeInteger(result.data?.id) || result.data.id < 1) {
      throw failure("site_api_unavailable", "account");
    }
    if (localStorage.getItem("token") !== token) throw failure("account_changed", "account");
    return result.data.id;
  }

  function activeSingleOpenAIKey(key, groupKey) {
    return key?.channel === groupKey && key.protocol === "openai" && key.isActive === true &&
      dedicatedKeyName.test(key.name) && (key.accessPolicy == null || key.accessPolicy.mode === "single") &&
      (key.expiresAt == null || (Number.isFinite(key.expiresAt) && key.expiresAt > Date.now() / 1000));
  }

  function belongsToAccount(key, account) {
    return key?.userId == null || String(key.userId) === String(account);
  }

  function completeList(result, items, limit) {
    return Array.isArray(items) && items.length <= limit && result.catalog_complete !== false &&
      result.has_more !== true && (result.total == null || result.total === items.length);
  }

  async function readListing(token, account, updating, quoteOnly = false) {
    const channelResult = await request("/user/channel-groups", token, "groups");
    if (!completeList(channelResult, channelResult.channels, 500)) throw failure("site_incompatible", "groups");
    let models = [];
    try {
      const catalog = await request("/models/config", token, "models");
      if (completeList(catalog, catalog.models, 20000)) models = catalog.models;
    } catch (error) {
      if (!["site_api_unavailable", "site_incompatible"].includes(error.code)) throw error;
    }
    const keyResult = quoteOnly ? { data: [] } : await request("/user/apikeys", token, "keys");
    const channels = channelResult.channels;
    const keys = keyResult.data;
    if (!completeList(keyResult, keys, 5000)) throw failure("site_incompatible", "keys");

    const channelByKey = new Map();
    const presentGroups = [];
    for (const channel of channels) {
      const groupKey = channel?.group_key;
      const name = channel?.display_name;
      if (typeof groupKey !== "string" || !/^[a-z0-9][a-z0-9.-]{0,127}$/.test(groupKey) ||
          typeof name !== "string" || !name.trim() || name.length > 200 || channelByKey.has(groupKey)) {
        throw failure("site_incompatible", "groups");
      }
      channelByKey.set(groupKey, channel);
      presentGroups.push({ id: groupKey, official_id: groupKey, name: name.trim() });
    }

    const modelsByGroup = new Map();
    for (const model of models) {
      if (typeof model?.group_key !== "string") continue;
      if (!channelByKey.has(model.group_key)) continue;
      const entries = modelsByGroup.get(model.group_key) || [];
      entries.push(model);
      modelsByGroup.set(model.group_key, entries);
    }

    const groups = [];
    const blockedGroups = [];
    for (const [groupKey, channel] of channelByKey) {
      const descriptor = { id: groupKey, name: channel.display_name.trim() };
      if (channel.selectable === false) {
        if (updating) blockedGroups.push({ ...descriptor, code: "group_prerequisite" });
        continue;
      }
      const groupModels = modelsByGroup.get(groupKey) || [];
      const multipliers = [...new Set(groupModels.map(model => model.platform_group_multiplier))];
      const multiplier = multipliers.length === 1 ? multipliers[0] : null;
      const valid = Number.isFinite(multiplier) && multiplier >= 0;
      // Marketplace routing requires one fixed quote representable by the workbench.
      if (groupKey === "marketplace" && (!valid || multiplier >= 1e10 || Number(multiplier.toFixed(8)) !== multiplier)) {
        blockedGroups.push({ ...descriptor, code: "marketplace_multiplier_unavailable" });
        continue;
      }
      groups.push({ ...descriptor, official_id: groupKey, multiplier: valid ? multiplier : null, models: [] });
    }

    const keyMetadata = [];
    for (const key of keys) {
      if (!belongsToAccount(key, account)) throw failure("account_changed", "keys");
      const groupKey = key?.channel;
      if (typeof key?.id !== "number" || !Number.isSafeInteger(key.id) || key.id < 1 ||
          typeof key.name !== "string" || key.name.length > 200 || typeof groupKey !== "string") {
        throw failure("site_incompatible", "keys");
      }
      keyMetadata.push({ id: String(key.id), name: key.name, group_id: groupKey,
        usable: activeSingleOpenAIKey(key, groupKey) && groups.some(group => group.id === groupKey) });
    }
    return { groups, keys: keyMetadata, presentGroups, blockedGroups };
  }

  async function list(message) {
    const token = localStorage.getItem("token");
    if (typeof token !== "string" || !token) throw failure("login_required", "account");
    const officialAccountID = await verifyAccount(token);
    globalThis.relaygaugeRequestControl?.bindAccount(String(officialAccountID));
    const listing = await readListing(token, officialAccountID, message.batch === true || message.model_evidence === true, message.quote_only);
    if (localStorage.getItem("token") !== token) throw failure("account_changed", "account");
    return {
      ok: true, ...(await accountID(officialAccountID)), station_name: "NexoToken",
      groups: listing.groups,
      keys: listing.keys, blocked_groups: listing.blockedGroups, catalog_complete: true,
      present_groups: listing.presentGroups,
    };
  }

  async function prepare(message) {
    const token = localStorage.getItem("token");
    if (typeof token !== "string" || !token) throw failure("login_required", "account");
    const officialAccountID = await verifyAccount(token);
    globalThis.relaygaugeRequestControl?.bindAccount(String(officialAccountID));
    if (String(officialAccountID) !== message.official_account_id ||
        (await accountID(officialAccountID)).account_id !== message.account_id) {
      throw failure("account_changed", "account");
    }
    if (message.key_id !== undefined && (typeof message.key_id !== "string" || !/^\d+$/.test(message.key_id))) {
      throw failure("invalid_request", "prepare");
    }
    const [channelResult, keyResult] = await Promise.all([
      request("/user/channel-groups", token, "groups"), request("/user/apikeys", token, "keys"),
    ]);
    if (!completeList(channelResult, channelResult.channels, 500)) throw failure("site_incompatible", "groups");
    if (!completeList(keyResult, keyResult.data, 5000)) throw failure("site_incompatible", "keys");
    if (localStorage.getItem("token") !== token) throw failure("account_changed", "account");
    const channel = channelResult.channels.find(item => item?.group_key === message.group_id);
    if (!channel || channel.selectable === false) {
      throw failure("key_unusable", "keys");
    }
    let key;
    if (message.key_id) {
      key = keyResult.data.find(item => String(item?.id) === message.key_id);
      if (!key) throw failure("key_unusable", "keys");
      if (!belongsToAccount(key, officialAccountID)) throw failure("account_changed", "keys");
      if (key.channel !== message.group_id || key.name !== message.name ||
          !activeSingleOpenAIKey(key, message.group_id)) throw failure("key_unusable", "keys");
    } else {
      if (!generatedKeyName.test(message.name)) throw failure("invalid_request", "prepare");
      const matches = keyResult.data.filter(item => item?.name === message.name && item?.channel === message.group_id);
      if (matches.some(item => !belongsToAccount(item, officialAccountID))) throw failure("account_changed", "keys");
      if (matches.length > 1) throw failure("create_uncertain", "prepare");
      if (matches.length === 1) {
        key = matches[0];
        if (!activeSingleOpenAIKey(key, message.group_id)) throw failure("key_unusable", "keys");
      } else {
        if (message.recovery_only) throw failure("create_uncertain", "prepare");
        const created = await request("/user/apikeys", token, "prepare", {
          method: "POST", body: { name: message.name, protocol: "openai", channel: message.group_id },
        });
        const createdID = created.data?.id;
        if (!Number.isSafeInteger(createdID) || createdID < 1) throw failure("create_uncertain", "prepare");
        const refreshed = await request("/user/apikeys", token, "keys");
        if (!completeList(refreshed, refreshed.data, 5000)) throw failure("create_uncertain", "prepare");
        const createdMatches = refreshed.data.filter(item => String(item?.id) === String(createdID) &&
          item?.name === message.name && item?.channel === message.group_id);
        if (createdMatches.length !== 1 || !belongsToAccount(createdMatches[0], officialAccountID) ||
            !activeSingleOpenAIKey(createdMatches[0], message.group_id)) {
          throw failure("create_uncertain", "prepare");
        }
        key = createdMatches[0];
      }
    }
    const keyID = String(key.id);
    const revealed = await request("/user/apikeys/" + encodeURIComponent(keyID) + "/reveal", token, "prepare", { method: "POST" });
    const secret = revealed.data?.key;
    if (typeof secret !== "string" || !/^sk-[A-Za-z0-9_-]{1,256}$/.test(secret)) {
      throw failure("key_unusable", "prepare");
    }
    if (localStorage.getItem("token") !== token || await verifyAccount(token) !== officialAccountID) {
      throw failure("account_changed", "account");
    }
    return { ok: true, key: { id: keyID, group_id: message.group_id, name: key.name, usable: true }, secret };
  }

  chrome.runtime.onMessage.addListener((message, sender, reply) => {
    const respond = result => reply(globalThis.relaygaugeRequestControl?.finish(result) ?? result);
    if (sender.id !== chrome.runtime.id || message?.type !== "relaygauge-site" ||
        message.site_id !== "nexotoken" || message.origin !== origin || !["list", "prepare"].includes(message.action)) return false;
    globalThis.relaygaugeSiteID = "nexotoken";
    const validPrepare = message.action !== "prepare" || (typeof message.account_id === "string" &&
      /^browser:nexotoken:[a-f0-9]{64}$/.test(message.account_id) && typeof message.official_account_id === "string" &&
      /^[1-9][0-9]{0,15}$/.test(message.official_account_id) && typeof message.group_id === "string" &&
      typeof message.name === "string" && dedicatedKeyName.test(message.name) &&
      (message.key_id === undefined || (typeof message.key_id === "string" && /^\d+$/.test(message.key_id))) &&
      typeof message.recovery_only === "boolean");
    if (!validPrepare) {
      respond({ ok: false, code: "invalid_request" });
      return false;
    }
    const operation = message.action === "list" ? list : prepare;
    operationID = message.operation_id;
    globalThis.relaygaugeRequestControl?.begin(operationID,
      message.action === "list" && message.refresh_groups !== false, { deadline: message.deadline });
    void operation(message).then(respond, error => respond({ ok: false,
      code: typeof error?.code === "string" ? error.code : "site_api_unavailable",
      ...(typeof error?.stage === "string" ? { stage: error.stage } : {}),
    }));
    return true;
  });
})();
