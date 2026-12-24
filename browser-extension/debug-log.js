"use strict";

(() => {
  if (globalThis.relayGaugeDebugLogInstalled) return;
  globalThis.relayGaugeDebugLogInstalled = true;

  const stages = new Set(["start", "end", "request", "account", "groups", "models", "keys", "prepare",
    "injection", "dispatch"]);
  const methods = new Set(["GET", "POST", "PUT", "DELETE"]);
  const results = new Set([
    "list", "prepare", "started", "success", "failed", "request_failed", "network_error", "http_error", "timeout",
    "key_create_rejected", "retry_missing", "retry_found", "retry_confirmed", "retry_uncertain", "key_duplicate", "key_list_incomplete",
    "account_changed", "device_verification_required", "busy", "create_uncertain", "group_unavailable", "invalid_request", "key_exists",
    "key_unusable", "key_verification_required", "key_verification_setup_required", "legacy_login_required",
    "login_required", "models_unverified", "not_ready", "openai_unavailable", "site_api_unavailable",
    "site_incompatible", "site_permission_denied", "site_rate_limited", "site_timeout",
  ]);
  const pathStages = new Map(Object.entries({
    "/api/auth/verify": "account",
    "/api/models/config": "models",
    "/api/pricing": "models",
    "/api/status": "account",
    "/api/token": "keys",
    "/api/token/:id": "prepare",
    "/api/token/:id/key": "prepare",
    "/api/token/model-mapping/options": "models",
    "/api/token/search": "keys",
    "/api/user/apikeys": "keys",
    "/api/user/apikeys/:id/reveal": "prepare",
    "/api/user/auth/refresh": "account",
    "/api/user/channel-groups": "groups",
    "/api/user/models": "models",
    "/api/user/self": "account",
    "/api/user/self/coding": "groups",
    "/api/user/self/groups": "groups",
    "/api/v1/auth/me": "account",
    "/api/v1/channels/available": "models",
    "/api/v1/groups/available": "groups",
    "/api/v1/groups/rates": "groups",
    "/api/v1/keys": "keys",
    "/api/v1/keys/:id": "prepare",
    "/api/v1/model-square/catalog": "models",
    "/api/v1/settings/public": "account",
    "/api/v1/user/aff": "account",
  }));
  const keyCollectionPaths = new Set(["/api/token", "/api/user/apikeys", "/api/v1/keys"]);
  const collections = ["channels", "data", "groups", "items", "models"];

  function requestMetadata(entry) {
    const path = typeof entry.path === "string" ? entry.path.split(/[?#]/, 1)[0]
      .replace(/\/\d+(?=\/|$)/g, "/:id").replace(/\/$/, "") : "";
    const pathStage = pathStages.get(path);
    const stage = entry.stage === "request" && pathStage
      ? (entry.method === "POST" && keyCollectionPaths.has(path) ? "prepare" : pathStage)
      : entry.stage;
    return {
      ...Object.fromEntries(["network_calls", "retries", "queue_ms", "wait_ms", "rate_level"].filter(name =>
        Number.isSafeInteger(entry[name]) && entry[name] >= 0 && entry[name] <= 90000).map(name => [name, entry[name]])),
      ...(Number.isSafeInteger(entry.retry_until) && entry.retry_until > 0 ? { retry_until: entry.retry_until } : {}),
      ...(typeof entry.cache_hit === "boolean" ? { cache_hit: entry.cache_hit } : {}),
      ...(stages.has(stage) ? { stage } : {}),
      ...(methods.has(entry.method) ? { method: entry.method } : {}),
      ...(pathStage ? { path } : {}),
      ...(Number.isFinite(entry.duration_ms) ? { duration_ms: Math.max(0, Math.min(600000, entry.duration_ms)) } : {}),
      ...(Number.isInteger(entry.status) && entry.status >= 0 && entry.status <= 599 ? { status: entry.status } : {}),
      result: results.has(entry.result) ? entry.result : "failed",
    };
  }

  function summarize(value) {
    if (value === undefined) return;
    if (value === null) return { type: "null" };
    if (Array.isArray(value)) return { type: "array", items: value.length };
    if (typeof value !== "object") return { type: typeof value };
    const summary = { type: "object", fields: Object.keys(value).length };
    for (const name of collections) {
      if (Array.isArray(value[name])) summary[name] = value[name].length;
    }
    return summary;
  }

  function checkedSummary(summary) {
    const type = summary?.type;
    if (["null", "string", "number", "boolean"].includes(type)) return { type };
    if (type !== "array" && type !== "object") return;
    const output = { type };
    const names = type === "array" ? ["items"] : ["fields", ...collections];
    for (const name of names) {
      const count = summary[name];
      if (Number.isSafeInteger(count) && count >= 0 && count <= 0xffffffff) output[name] = count;
    }
    return output;
  }

  globalThis.relayGaugeDebug = { requestMetadata, checkedSummary };
  globalThis.relayGaugeDebugLog = entry => {
    try {
      const requestData = summarize(entry.request_data);
      const responseData = summarize(entry.response_data);
      chrome.runtime.sendMessage({
        type: "relaygauge-debug-log", operation_id: entry.operation_id, event: entry.event,
        ...requestMetadata(entry),
        ...(requestData ? { request_data: requestData } : {}),
        ...(responseData ? { response_data: responseData } : {}),
      }, () => {
        void chrome.runtime.lastError;
      });
    } catch {}
  };
})();
