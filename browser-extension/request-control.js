"use strict";

(() => {
  if (globalThis.relayGaugeRequestControl) return;

  const DEFAULT_TASK_TIMEOUT_MS = 90000;
  let task;
  let requestQueue = Promise.resolve();
  let cooldownUntil = 0;

  const keyListPath = pathname =>
    pathname === "/api/token/" || pathname === "/api/v1/keys" || pathname === "/api/user/apikeys";

  const cacheable = new Set([
    "/api/v1/groups/available",
    "/api/v1/groups/rates",
    "/api/v1/channels/available",
    "/api/v1/model-square/catalog",
    "/api/v1/settings/public",
    "/api/user/self/groups",
    "/api/user/self/coding",
    "/api/pricing",
    "/api/user/models",
    "/api/token/model-mapping/options",
    "/api/status",
    "/api/token/",
    "/api/v1/keys",
    "/api/user/channel-groups",
    "/api/models/config",
    "/api/user/apikeys",
  ]);

  function stop(current, reason = new DOMException("任务已取消", "AbortError")) {
    current.cache.clear();
    current.controller.abort(reason);
  }

  function begin(id, refresh = false, { deadline = Date.now() + DEFAULT_TASK_TIMEOUT_MS } = {}) {
    if (!task || task.id !== id || refresh || (task.controller.signal.aborted && Date.now() >= cooldownUntil)) {
      if (task) stop(task);
      task = { id, cache: new Map(), controller: new AbortController(), rateFailures: 0 };
    }
    task.deadline = deadline;
  }

  function clear(id) {
    if (task && (id === undefined || task.id === id)) {
      const current = task;
      stop(current);
    }
  }

  function bindAccount(id) {
    if (!task) return;
    if (task.account !== id) task.cache.clear();
    task.account = id;
  }

  function retryDelay(response) {
    const value = response?.headers?.get("Retry-After")?.trim();
    if (!value) return 1000;
    const delay = /^\d+$/.test(value) ? Number(value) * 1000 :
      value.endsWith("GMT") ? Date.parse(value) - Date.now() : NaN;

    return Number.isSafeInteger(delay) && delay >= 0 ? delay : 1000;
  }

  function retryAfter(response) {
    const value = response?.headers?.get("Retry-After")?.trim();
    if (!value) return { valid: false, delay: 0 };
    const delay = /^\d+$/.test(value) ? Number(value) * 1000 : Date.parse(value) - Date.now();
    return Number.isSafeInteger(delay) && delay >= 0 ? { valid: true, delay } : { valid: false, delay: 0 };
  }

  function quotaReset(response) {
    const headers = response?.headers;
    const remaining = headers?.get("x-ratelimit-remaining") ?? headers?.get("ratelimit-remaining") ??
      headers?.get("x-rate-limit-remaining");
    if (remaining == null || !/^0+$/.test(remaining.trim())) return { valid: false, delay: 0 };
    const raw = headers.get("x-ratelimit-reset") ?? headers.get("ratelimit-reset") ??
      headers.get("x-rate-limit-reset");
    if (!raw) return { valid: false, delay: 0 };
    const value = raw.trim();
    const numeric = Number(value);
    const resetAt = Number.isFinite(numeric)
      ? (numeric > 1e12 ? numeric : numeric > 1e9 ? numeric * 1000 : Date.now() + numeric * 1000)
      : Date.parse(value);
    const delay = resetAt - Date.now();
    return Number.isSafeInteger(Math.ceil(delay)) && delay > 0 && delay <= 24 * 60 * 60 * 1000
      ? { valid: true, delay: Math.ceil(delay) } : { valid: false, delay: 0 };
  }

  function requestClass(url, method) {
    if (url.pathname === "/api/token/" && method === "POST") return "create";
    if (/^\/api\/token\/\d+\/key$/.test(url.pathname) && method === "POST") return "reveal";
    if (url.pathname === "/v1/models") return "models";
    return "ordinary";
  }

  function limitedStage(stage) {
    return stage === "create" || stage === "reveal" ? stage : "other";
  }

  function extensionMessage(message) {
    if (!globalThis.chrome?.runtime?.sendMessage) return Promise.resolve(undefined);
    return new Promise(resolve => {
      try {
        chrome.runtime.sendMessage({ type: "relaygauge-rate-control", ...message }, response => {
          void chrome.runtime.lastError;
          resolve(response);
        });
      } catch { resolve(undefined); }
    });
  }

  function pause(ms, signal) {
    signal.throwIfAborted();
    return new Promise((resolve, reject) => {
      const abort = () => {
        clearTimeout(timer);
        reject(signal.reason);
      };
      const timer = setTimeout(() => {
        signal.removeEventListener("abort", abort);
        resolve();
      }, ms);
      signal.addEventListener("abort", abort, { once: true });
    });
  }

  function limited() {
    return Object.assign(new Error("site_rate_limited"), { code: "site_rate_limited" });
  }

  async function fetch(input, init = {}) {
    const { requestTimeoutMs = 12000, cacheIf, prepareHeaders, stats = {}, signal, ...options } = init;
    const method = (options.method || "GET").toUpperCase();
    const url = new URL(input, location.href);
    const stage = requestClass(url, method);
    const key = method === "GET" && cacheIf && cacheable.has(url.pathname) ? url.href : null;
    if (!task) begin();
    const current = task;
    const started = Date.now();
    Object.assign(stats, { network_calls: 0, retries: 0, wait_ms: 0, cache_hit: false });
    const previous = requestQueue;
    let release;
    requestQueue = new Promise(resolve => { release = resolve; });
    const controller = new AbortController();
    const cancel = event => controller.abort(event.target.reason);
    const sources = [current.controller.signal, signal].filter(Boolean);
    for (const source of sources) {
      if (source.aborted) controller.abort(source.reason);
      else source.addEventListener("abort", cancel, { once: true });
    }
    const active = controller.signal;
    const check = () => {
      active.throwIfAborted();
      if (Date.now() >= current.deadline) throw new DOMException("任务超时", "TimeoutError");
    };
    try {
      await previous;
      stats.queue_ms = Date.now() - started;
      check();
      if (cooldownUntil > Date.now()) throw limited();
      if (key && current.cache.has(key)) {
        stats.cache_hit = true;
        return current.cache.get(key).clone();
      }
      if (method !== "GET" && keyListPath(url.pathname)) {
        for (const path of current.cache.keys()) {
          if (keyListPath(new URL(path).pathname)) current.cache.delete(path);
        }
      }
      for (let attempt = 0; attempt < 2; attempt++) {
        check();
        const network = new AbortController();
        const interrupt = () => network.abort(active.reason);
        active.addEventListener("abort", interrupt, { once: true });
        let timer;
        let response;
        let permit;
        try {
          permit = await extensionMessage({ action: "permit", site_id: globalThis.relayGaugeSiteID,
            origin: location.origin, stage });
          if (globalThis.chrome?.runtime?.sendMessage && !permit?.permit && permit?.code !== "site_rate_limited") {
            throw new DOMException("请求调度不可用", "AbortError");
          }
          stats.wait_ms += Math.max(0, permit?.wait_ms || 0);
          if (Number.isInteger(permit?.rate_level)) stats.rate_level = permit.rate_level;
          if (permit?.code === "site_rate_limited") {
            cooldownUntil = permit.retry_until || 0;
            current.retryUntil = cooldownUntil;
            if (permit.limited_stage === "create" || permit.limited_stage === "reveal") {
              current.limitedStage = permit.limited_stage;
            }
            stop(current, limited());
            return new Response(null, { status: 429, headers: cooldownUntil > Date.now()
              ? { "Retry-After": String(Math.ceil((cooldownUntil - Date.now()) / 1000)) } : {} });
          }
          check();
          let prepared = {};
          if (prepareHeaders) {
            prepared = { headers: await prepareHeaders(active) };
            check();
          }
          timer = setTimeout(() => network.abort(new DOMException("请求超时", "TimeoutError")),
            Math.min(requestTimeoutMs, current.deadline - Date.now()));
          stats.network_calls++;
          stats.retries = attempt;
          response = await globalThis.fetch(input, { ...options, ...prepared, signal: network.signal });
          // Keep the queue and timeout until the body has arrived, including slow JSON responses.
          if (response.status === 429) {
            void response.body?.cancel().catch(() => {});
            response = new Response(null, { status: 429, headers: response.headers });
          } else if (response.body) {
            response = new Response(await response.arrayBuffer(), {
              status: response.status, statusText: response.statusText, headers: response.headers,
            });
          }
        } catch (error) {
          if (permit?.permit) {
            await extensionMessage({ action: "result", site_id: globalThis.relayGaugeSiteID,
              origin: location.origin, permit: permit.permit, outcome: "failed" });
          }
          permit = undefined;
          check();
          if (method !== "GET" || attempt || error.name === "AbortError" || typeof error?.code === "string") throw error;
          response = null;
        } finally {
          if (timer) clearTimeout(timer);
          active.removeEventListener("abort", interrupt);
        }
        let businessRateLimited = false;
        if (response && response.status !== 429 && response.headers.get("content-type")?.includes("json")) {
          try {
            const body = await response.clone().json();
            businessRateLimited = [body?.code, body?.error?.code, body?.error_code, body?.reason].some(code =>
              code === 429 || code === "429" || code === "AUTH_SESSION_ISSUANCE_LIMIT" ||
              (typeof code === "string" && /RATE.?LIMIT|TOO.?MANY|REQUEST.?LIMIT/i.test(code)));
          } catch { /* not a JSON API response */ }
        }
        const rateLimited = response?.status === 429 || businessRateLimited;
        const transient = !response || rateLimited || response.status === 408 || response.status >= 500;
        const delay = retryDelay(response);
        const quota = response && response.status < 400 ? quotaReset(response) : { valid: false, delay: 0 };
        if (quota.valid && permit?.permit) {
          const limitedResult = await extensionMessage({ action: "result", site_id: globalThis.relayGaugeSiteID,
            origin: location.origin, permit: permit?.permit, outcome: "quota_exhausted",
            retry_after_valid: true, retry_after_ms: quota.delay, limited_stage: stage });
          permit = undefined;
          if (limitedResult?.retry_until) {
            cooldownUntil = limitedResult.retry_until;
            current.retryUntil = cooldownUntil;
            current.limitedStage = limitedStage(stage);
          }
        }
        if (rateLimited) {
          const retry = retryAfter(response);
          const limitedResult = await extensionMessage({ action: "result", site_id: globalThis.relayGaugeSiteID,
            origin: location.origin, permit: permit?.permit, outcome: "site_rate_limited",
            retry_after_valid: retry.valid, retry_after_ms: retry.delay, limited_stage: limitedStage(stage) });
          const fallbackRetryUntil = Date.now() + [30000, 60000, 120000][Math.min(current.rateFailures || 0, 2)];
          current.retryUntil = limitedResult?.retry_until || (retry.valid ? Date.now() + retry.delay : fallbackRetryUntil);
          stats.retry_until = current.retryUntil;
          current.rateFailures = (current.rateFailures || 0) + 1;
          cooldownUntil = current.retryUntil;
          current.limitedStage = limitedStage(stage);
          stop(current, limited());
          return response;
        }
        if (permit?.permit) {
          const report = await extensionMessage({ action: "result", site_id: globalThis.relayGaugeSiteID,
            origin: location.origin, permit: permit.permit, outcome: response?.ok ? "success" : "failed" });
          if (report?.code === "site_rate_limited") {
            current.retryUntil = report.retry_until;
            cooldownUntil = report.retry_until;
          }
        }
        check();
        if (transient && method === "GET" && !attempt) {
          if (Date.now() + delay >= current.deadline) throw new DOMException("任务超时", "TimeoutError");
          if (response?.body) void response.body.cancel().catch(() => {});
          await pause(delay, active);
          stats.wait_ms += delay;
          continue;
        }
        if (key && response.ok && !response.headers.get("cf-mitigated")) {
          let valid = false;
          try { valid = await cacheIf(response.clone()); } catch { /* malformed response */ }
          check();
          if (valid && current === task) current.cache.set(key, response.clone());
        }
        return response;
      }
    } finally {
      for (const source of sources) source.removeEventListener?.("abort", cancel);
      release();
    }
  }

  globalThis.relayGaugeRequestControl = { begin, clear, bindAccount, fetch, retryDelay, quotaReset,
    finish(result) {
      if (task?.controller.signal.aborted) {
        const reason = task.controller.signal.reason;
        return { ok: false, code: reason.code === "site_rate_limited" ? "site_rate_limited" : "session_expired",
          retry_until: task.retryUntil || cooldownUntil, stage: result.stage,
          ...(task.limitedStage ? { limited_stage: task.limitedStage } : {}) };
      }
      if (result?.code === "site_rate_limited") {
        return { ...result, ...(task?.retryUntil || cooldownUntil ? { retry_until: task?.retryUntil || cooldownUntil } : {}) };
      }
      if (!result.ok) task?.cache.clear();
      return result;
    } };
})();
