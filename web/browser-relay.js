"use strict";

(() => {
  const extension = "edeohaoiifolceckohblbpaacjehfjaa";
  const bridgeVersion = 8;
  const marketplaceMissing = "marketplace_multiplier_unavailable";
  const marketplaceRecovered = "商家渠道已恢复统一计费倍率，本轮已跳过，下次同步时核验。";
  const skippedBlocks = new Set(["group_prerequisite", marketplaceMissing]);
  const siteIDs = new Set(["neko", "shuai", "nexotoken"]);
  const genericSites = new Set(["newapi", "sub2api"]);
  const panel = byId("browser-relay-panel");
  const gatewayDialog = byId("browser-relay-gateway-dialog");
  const addressForm = byId("browser-relay-address-form");
  const address = byId("browser-relay-address");
  const shortcuts = byId("browser-relay-shortcuts");
  const connect = byId("browser-relay-open");
  const retryPermission = byId("browser-relay-permission");
  const read = byId("browser-relay-read");
  const progress = byId("browser-relay-import");
  const groupList = byId("browser-relay-groups");
  const groupActions = byId("browser-relay-group-actions");
  const resumeKey = "relaygauge-browser-relay-progress";
  const labels = {
    login_required: "请在已打开的官网标签页完成登录，工作台会继续读取。",
    permission_required: "请在浏览器扩展授权页允许访问此官网。授权页已关闭或权限已撤销时，可重新打开授权页。",
    not_ready: "正在等待官网分组页面加载。",
    key_page_required: "请在官网打开「API 密钥」，再重新读取分组。",
    tab_closed: "官网标签页已关闭，请重新打开。",
    session_expired: "浏览器连接已过期，请重新打开官网。",
    account_changed: "官网登录账号已变更。请切回原账号后重试。",
    group_unavailable: "此组暂不可用，请重新读取分组。",
    [marketplaceMissing]: "商家渠道暂未提供统一计费倍率，已跳过并保留原配置。",
    group_prerequisite: "请在官网核对该分组的使用资格、协议或押金要求。",
    create_uncertain: "暂时无法确认官网是否已创建 Key。重新读取分组可检查创建结果。",
    shuai_retry_upgrade: "请更新并重新加载 1.11.2 或更高版本的扩展，再重试帅 API 缺失的专用 Key。",
    key_create_rejected: "官网拒绝创建专用 Key，请核对账号权限、分组限制和 Key 数量上限。",
    retry_upgrade: "请更新并重新加载 1.10.1 或更高版本的扩展，再重试缺失的专用 Key。",
    key_duplicate: "官网存在多条同组同名专用 Key，请核对重复记录。",
    key_list_incomplete: "未能完整读取官网 Key 清单，暂时无法确认创建结果，请稍后重试。",
    retry_uncertain: "已尝试按原名补建，官网尚未确认结果。本轮不会再次创建，请稍后重试。",
    key_unavailable: "官网当前无法准备此组的专用 Key。",
    key_exists: "官网已出现同组专用 Key，请重试此组以重新核对。",
    key_pending: "官网尚未确认已创建的专用 Key。请重新读取分组。",
    key_secret_missing: "官网已有专用 Key，当前连接缺少可复用的原文。",
    key_unusable: "官网的专用 Key 当前不可用。",
    key_verification_required: "官网要求使用安全密码验证此 Key。请在官网打开对应 Key 并完成验证，再回到这里重试。",
    key_verification_setup_required: "请先在官网设置安全密码，再打开对应 Key 完成验证并回到这里重试。",
    key_required: "此组需要官网专用 Key。",
    site_api_unavailable: "暂无法读取官网接口，请稍后重试。",
    site_permission_denied: "官网拒绝了此操作，请核对当前账号的权限。",
    device_verification_required: "官网未通过扩展请求的设备验证，请在官网核实设备验证状态。",
    site_rate_limited: "官网请求过于频繁，请稍后重试。",
    site_timeout: "读取官网接口超时，请重试。",
    site_incompatible: "官网此步骤的接口暂不兼容。",
    invalid_request: "本次读取的分组或 Key 信息已失效，请重新读取。",
    openai_unavailable: "当前官网账号没有可选的 GPT 文本分组。",
    no_gpt_models: "官网模型清单中没有工作台支持的 GPT 文本模型，已跳过。",
    models_unverified: "暂时无法核实官网分组的 GPT 文本模型，已保留原配置。",
    group_blocked: "该分组暂不可用，请在官网查看协议或押金要求。",
    unavailable: "浏览器扩展未连接，请检查安装状态。",
    version_mismatch: "请下载新版扩展，在浏览器扩展管理页重新加载后检测。",
    busy: "上一项浏览器操作尚未结束，请稍候。",
  };
  const stages = {
    account: "核对官网账号",
    groups: "读取分组",
    models: "读取分组模型",
    keys: "读取 Key 清单",
    prepare: "准备专用 Key",
  };
  const discoveryLabels = {
    unsupported: "此官网暂不支持浏览器导入。",
    unknown: "暂时无法识别该站点，请检查地址或稍后重试。",
    gateway_only: "当前地址是模型网关，请输入官网地址继续。",
  };

  let session;
  let snapshot;
  let rows = [];
  let pending;
  let connectionID;
  let stationLease;
  let siteID;
  let officialOrigin;
  let panelVersion;
  let discovery;
  let targetStationID;
  let nexoShortcut = false;
  let expectedAccountID;
  let catalogResults = [];
  let extensionReady = false;
  let manualRecovery;
  let manualOptions = {};
  let loadingShortcut = false;
  const scheduled = new Map();

  function cancelResume(key) {
    const stop = scheduled.get(key);
    if (stop) stop();
  }

  // A deferred station finishes its lease. Only the initiating document owns
  // the timer. A new document can explicitly resume the server checkpoint.
  function scheduleResume(key, run, progress, paced) {
    cancelResume(key);
    let timer;
    const stop = () => {
      window.clearTimeout(timer);
      scheduled.delete(key);
      window.relayGaugeStationCooldown?.(key, null);
    };
    const addressValue = typeof key === "string" ? address.value : "";
    const tick = () => {
      const left = progress.retry_until - Date.now();
      if (left > 0 || busy || loadingShortcut || window.relayGaugeAutoResumeReady?.() === false) {
        timer = window.setTimeout(tick, left > 0 ? Math.min(left, 2147483647) : 2000);
        return;
      }
      stop();
      const options = { resume: run.id || run.resume, attempts: paced ? run.attempts : run.attempts + 1, processed: progress.processed_groups };
      if (addressValue) startAddressImport(addressValue, options);
      else if (!run.batch || !window.relayGaugeResumeBatch?.(key, options)) window.relayGaugeSyncRelayStation(key, Boolean(run.force), options);
    };
    scheduled.set(key, stop);
    window.relayGaugeStationCooldown?.(key, { ...progress, automatic: true, paced }, stop);
    timer = window.setTimeout(tick, Math.max(1, Math.min(2147483647, progress.retry_until - Date.now())));
  }

  function syncFields(run, mode = "work", extra = {}) {
    if (!run?.proactive) return {};
    return { sync_mode: mode, ...(run.id ? { sync_run: run.id } : {}),
      ...(mode === "plan" ? { force_full: Boolean(run.force), resume_run: run.resume || "" } : {}), ...extra };
  }

  function checkBudget(result) {
    if (result.wait_until) throw Object.assign(bridgeError(result.limited ? "site_rate_limited" : "site_paced"),
      { retry_until: result.wait_until, recorded: true });
    return result;
  }

  function usePlan(run, result) {
    checkBudget(result);
    if (!result.sync_run) throw new Error("工作台版本过旧，请更新服务后重试。");
    run.id = result.sync_run;
    run.force = false;
    run.resume = undefined;
    run.done = result.results?.length || 0;
    if (run.done > (run.processed || 0)) run.attempts = 0;
    return result.order || [];
  }
  let stationListRead;
  let pollTimer;
  let busy = false;
  let reconnecting = false;
  let permissionRequired = false;
  let readFailed = false;
  let refreshQueued = false;
  let panelOpen = false;
  let activeImportId;
  let autoStationLease = false;
  let stationLeaseLifecycle;
  let resetWhenIdle = false;

  function reportImport(update) {
    const importId = activeImportId || (targetStationID ? `station-${targetStationID}` : "");
    if (!importId) return;
    window.relayGaugeBrowserRelayProgress?.({ importId, ...(targetStationID ? { station_id: targetStationID } : {}), ...update });
  }

  function rememberSession(remember = true) {
    try {
      if (remember && session && !manualRecovery?.proactive) {
        window.sessionStorage.setItem(resumeKey, JSON.stringify({ session, siteID, targetStationID, officialOrigin, connectionID,
          ...(nexoShortcut ? { nexoShortcut, expectedAccountID } : {}),
        }));
      } else window.sessionStorage.removeItem(resumeKey);
    } catch {
      // The import can continue in this page when tab storage is unavailable.
    }
  }

  function status(message, isError = false) {
    const node = byId("browser-relay-message");
    node.textContent = message;
    node.hidden = !message;
    node.classList.toggle("is-error", isError);
  }

  function stageStatus(stage, message, isError = false) {
    status(`${stage} · ${message}`, isError);
    const group = pending && pending.index < pending.ids.length ? rows.find(item => item.id === pending.ids[pending.index]) : null;
    reportImport({ stage, message, isError, group_name: group?.name, total_groups: pending?.ids.length,
      processed_groups: pending?.index, active: !isError || reconnecting });
  }

  const siteTools = byId("relay-site-tools");
  function useStationRow() {
    panel.hidden = true;
    panel.open = false;
    panelOpen = true;
  }

  window.relayGaugeAttachSiteTools = (id, importId, cell) => {
    if (!panelOpen || !panel.hidden) return;
    if (id !== targetStationID && !(activeImportId && activeImportId === importId)) return;
    cell.append(siteTools);
  };

  function showPanel() {
    panel.hidden = false;
    panel.open = true;
    panelOpen = true;
  }

  const method = byId("relay-import-method");
  const token = byId("relay-access-token");
  const feedback = byId("relay-access-feedback");
  const submitAccess = byId("relay-access-submit");
  const reuseOnly = byId("relay-access-reuse-only");
  const nexoOrigin = "https://www.nexotoken.net";
  let editConnection;
  function updateMethod() {
    const nexo = method.value === "nexotoken";
    const personal = nexo || method.value === "personal";
    if (nexo) address.value = nexoOrigin;
    else if (address.readOnly && address.value === nexoOrigin) address.value = "";
    byId("relay-access-label").textContent = nexo ? "NexoToken 全局访问令牌" : "个人访问令牌";
    token.placeholder = nexo ? "粘贴 NexoToken 全局访问令牌" : "粘贴 New API 个人访问令牌";
    byId("relay-access-help").hidden = nexo;
    byId("relay-nexo-help").hidden = !nexo;
    byId("relay-access-reuse-label").hidden = !nexo;
    reuseOnly.checked = nexo && Boolean(editConnection?.reuse_only);
    byId("relay-access-import").hidden = !personal;
    byId("relay-browser-submit").hidden = personal;
    byId("relay-browser-submit").disabled = personal;
    submitAccess.disabled = !personal;
    address.placeholder = personal ? "https://官网域名" : "官网、站内页面或网关地址";
    address.readOnly = nexo || (personal && Boolean(editConnection));
    token.value = feedback.textContent = "";
    token.required = personal;
  }
  method.addEventListener("change", () => { editConnection = undefined; updateMethod(); });

  window.relayGaugeEditAccess = (view) => {
    resetPanel();
    editConnection = view;
    method.value = view.provider === "nexotoken" ? "nexotoken" : "personal";
    address.value = view.origin;
    updateMethod();
    showPanel();
    token.focus();
  };

  async function importAccess() {
    if (submitAccess.disabled || method.disabled) return;
    const nexo = method.value === "nexotoken";
    const target = editConnection ? { connection_id: editConnection.connection_id } : nexo ? {} : { address: address.value.trim() };
    if (nexo) Object.assign(target, { provider: "nexotoken", reuse_only: reuseOnly.checked });
    submitAccess.disabled = method.disabled = true;
    feedback.textContent = "正在验证账号和读取权限…";
    try {
      const result = await request("/api/relay/access/save", { ...target, access_token: token.value.trim() });
      token.value = "";
      closePanel();
      await readRelaySync();
      if (nexo) window.relayGaugeRefreshQuoteStatus?.();
      if (result?.sync_deferred) showActionMessage("令牌已保存。可在暂停站点行点击「继续同步」，或在顶部点击「继续更新」恢复剩余批次。");
    } catch (error) {
      feedback.textContent = error.message;
    } finally {
      method.disabled = false;
      submitAccess.disabled = method.value === "browser";
    }
  }

  function resetPanel() {
    siteTools.hidden = true;
    editConnection = undefined;
    method.value = "browser";
    updateMethod();
    manualOptions = {};
    window.clearTimeout(pollTimer);
    if (reconnecting) reportImport({ active: false });
    panel.append(siteTools);
    if (session) void send("close").catch(() => {});
    rememberSession(false);
    session = snapshot = pending = connectionID = siteID = targetStationID = stationListRead = undefined;
    officialOrigin = panelVersion = discovery = undefined;
    nexoShortcut = false;
    expectedAccountID = undefined;
    catalogResults = [];
    extensionReady = false;
    reconnecting = false;
    permissionRequired = false;
    readFailed = false;
    rows = [];
    address.value = "";
    shortcuts.replaceChildren();
    byId("browser-relay-title").textContent = "导入中转站";
    activeImportId = undefined;
    autoStationLease = false;
    refreshWorkbench();
    refreshControls();
  }

  function closePanel() {
    panel.hidden = true;
    panel.open = false;
    panelOpen = false;
    if (!busy) resetPanel();
    else resetWhenIdle = true;
  }

  function startAddressImport(value, options = {}) {
    if (busy) return;
    resetPanel();
    manualOptions = options;
    window.relayGaugeDiscardBrowserRelayProgress?.();
    activeImportId = crypto.randomUUID();
    reportImport({ action: "start", address: value, name: "", website: "", stage: "识别站点", message: "正在检查站点信息", active: true });
    useStationRow();
    address.value = value;
    void perform(() => discoverAndStart(value));
  }

  window.relayGaugeCloseRelayImportPanel = closePanel;
  window.relayGaugeOpenRelayImportPanel = () => {
    if (busy) return;
    resetPanel();
    showPanel();
    siteTools.hidden = false;
    byId("browser-relay-install").hidden = false;
  };
  window.relayGaugeRetryRelayImport = (value) => startAddressImport(value);

  function officialURL(value) {
    const text = typeof value === "string" ? value.trim() : "";
    let url;
    try {
      if (!text || /[\s\\]/.test(text)) throw new Error();
      const normalized = /^[\w+.-]+:\/\//.test(text) ? text : `https://${text}`;
      if (!/^https:\/\/[^/?#]/i.test(normalized)) throw new Error();
      url = new URL(normalized);
      if (url.protocol !== "https:" || url.port === "0" || url.username || url.password) throw new Error();
    } catch {
      throw new Error("请输入有效的 HTTPS 站点地址。");
    }
    return url;
  }

  function workerSite() {
    return { site_id: siteID, ...(officialOrigin ? { origin: officialOrigin } : {}) };
  }

  function checkWorkerSite(result) {
    if (result.site_id !== siteID || (genericSites.has(siteID) && result.origin !== officialOrigin)) {
      throw bridgeError("session_expired");
    }
  }

  function bridgeError(code, stage) {
    return Object.assign(new Error(labels[code] || "官网导入暂时不可用。"), { code, stage: Object.hasOwn(stages, stage) ? stages[stage] : undefined });
  }

  let detectingVersion;
  window.relayGaugeDetectExtension = () => {
    if (detectingVersion) return detectingVersion;
    const label = byId("relay-extension-version");
    detectingVersion = send("hello").then(hello => {
      label.textContent = hello.extension_version ? "扩展 v" + hello.extension_version : "扩展已连接 · 版本未知";
      label.title = hello.extension_version ? "当前浏览器连接的扩展版本" : "请下载新版扩展并重新加载";
    }).catch(() => {
      label.textContent = "扩展未连接";
      label.title = "安装或启用扩展后重新检测";
    }).finally(() => { detectingVersion = undefined; });
    return detectingVersion;
  };
  window.addEventListener("focus", () => {
    if (byId("page-stations")?.hidden === false) void window.relayGaugeDetectExtension();
  });

  function send(action, data = {}, onSuccess) {
    return new Promise((resolve, reject) => {
      if (!globalThis.chrome?.runtime?.sendMessage) {
        reject(bridgeError("unavailable"));
        return;
      }
      const timeoutCode = action === "prepare" ? "create_uncertain" : ["list", "quote_check"].includes(action) ? "site_timeout" : "unavailable";
      const timeoutMS = ["prepare", "list", "quote_check", "model_start"].includes(action) ? 90000 : 8000;
      const timeout = window.setTimeout(() => reject(bridgeError(timeoutCode)), timeoutMS);
      try {
        chrome.runtime.sendMessage(extension, { type: "relaygauge-browser-relay", action, session, ...data }, (response) => {
          window.clearTimeout(timeout);
          if (chrome.runtime.lastError || !response) reject(bridgeError("unavailable"));
          else if (!response.ok) {
            const error = bridgeError(response.code, response.stage);
            if (response.code === "site_rate_limited") { error.retry_until = response.retry_until; error.limited_stage = response.limited_stage; }
            if (response.code === "login_required" && response.login_path === "/sign-in") error.loginPath = "/sign-in";
            reject(error);
          }
          else {
            onSuccess?.(response);
            resolve(response);
          }
        });
      } catch {
        window.clearTimeout(timeout);
        reject(bridgeError("unavailable"));
      }
    });
  }

  function refreshControls() {
    addressForm.hidden = Boolean(siteID || session);
    byId("browser-relay-saved").hidden = addressForm.hidden || !shortcuts.childElementCount;
    byId("browser-relay-install").hidden = !siteID || extensionReady;
    byId("browser-relay-connect-actions").hidden = !siteID || !extensionReady;
    progress.hidden = true;
    retryPermission.hidden = !permissionRequired;
    const next = byId("browser-relay-models");
    next.hidden = !rows.some((row) => row.saved);
    next.disabled = busy;
    const retryRows = rows.some((row) => row.error);
    read.hidden = !session || (!nexoShortcut && !readFailed && !reconnecting && !retryRows && !snapshot?.blocked_groups?.length);
    read.textContent = !nexoShortcut && !pending && retryRows ? "重试未保存分组" : "重新读取分组";
    connect.textContent = permissionRequired ? (session ? "前往授权页" : "授权并打开官网") :
      session ? "前往官网标签页" : genericSites.has(siteID) ? "授权并打开官网" : "打开官网登录";
  }

  function panelButtons() {
    return [...byId("browser-relay-controls").querySelectorAll("button"), ...siteTools.querySelectorAll("button")];
  }

  async function perform(action) {
    if (busy) return;
    busy = true;
    byId("browser-relay-models").disabled = true;
    for (const button of panelButtons()) button.disabled = true;
    byId("browser-relay-close").disabled = true;
    try {
      await action();
    } catch (error) {
      stageStatus(error.stage || "同步失败", error.message, true);
      reportImport({ active: false });
    } finally {
      busy = false;
      siteTools.hidden = !siteID && !session;
      if (activeImportId && reconnecting) reportImport({ active: true });
      for (const button of panelButtons()) button.disabled = false;
      byId("browser-relay-close").disabled = false;
      refreshControls();
      if (resetWhenIdle) {
        resetWhenIdle = false;
        resetPanel();
      }
    }
  }

  async function detect() {
    try {
      const hello = await send("hello");
      if (hello.version !== bridgeVersion) {
        throw bridgeError("version_mismatch");
      }
      manualRecovery = { ...retryCapabilities(hello), enabled: hello.rate_limit_recovery === true, proactive: hello.proactive_sync === true,
        attempts: 0, ...manualOptions };
      manualOptions = {};
      if (manualRecovery.force && !manualRecovery.proactive) throw new Error("请更新扩展至 1.10.0 后使用全量同步。");
      extensionReady = true;
    } catch (error) {
      recordStationError(error);
      extensionReady = false;
      stageStatus("连接扩展", error.message, true);
    }
    refreshControls();
    return extensionReady;
  }

  async function supportsParallelBatch() {
    try {
      const hello = await send("hello");
      return hello.version === bridgeVersion && hello.batch === true && hello.batch_sync_parallel === true;
    } catch {
      return false;
    }
  }

  // One retry budget per station run. Waiting here keeps both extension RPCs
  // and backend requests short, while the station's independent lease renews.
  async function recoverLimit(run, key, processed, total, error) {
    const paced = error.code === "site_paced";
    if (!paced && error.code !== "site_rate_limited") throw error;
    if (run.proactive && run.id && !paced && !error.recorded) {
      const recorded = await run.control("limited", { retry_until: error.retry_until || Date.now() + 30000,
        limited_stage: error.limited_stage || "other" });
      error.retry_until = recorded.wait_until;
    }
    if (run.proactive && processed > (run.processed || 0)) run.attempts = 0;
    run.processed = processed;
    const now = Date.now();
    const until = Number.isSafeInteger(error.retry_until) && error.retry_until > 0 &&
      error.retry_until <= 8640000000000000 ? error.retry_until : now + [30000, 60000, 120000][Math.min(run.attempts, 2)];
    const progress = { retry_until: until, processed_groups: processed, total_groups: total, recoveries: run.attempts };
    const finish = message => {
      error.message = message;
      error.stationResult = { kind: "station", status: paced ? "paced" : "rate_limited", code: error.code, message, ...progress };
      throw error;
    };
    if (run.proactive && key && (paced ? until - now > 15000 : until - now > 120000) && (paced || run.attempts < 3)) {
      run.signal?.throwIfAborted();
      scheduleResume(key, run, progress, paced);
      finish(paced ? "正在分批核验专用 Key。" : "官网限流，已保存同步进度。");
    }
    if (!run.enabled) finish("官网限流，请更新至 1.9.0 或更高版本的扩展后重试。");
    if (!paced && (until - now > 120000 || run.attempts >= 3)) finish("官网限流，冷却结束后可重试。");
    run.signal?.throwIfAborted();
    const stopped = await new Promise(resolve => {
      const stop = () => { window.clearTimeout(timer); resolve(true); };
      const timer = window.setTimeout(() => resolve(false), Math.max(0, until - Date.now()));
      run.stop = stop;
      run.signal?.addEventListener("abort", stop, { once: true });
      window.relayGaugeStationCooldown?.(key, { ...progress, automatic: true, paced, recoveries: run.attempts + (paced ? 0 : 1) }, stop);
    }).finally(() => {
      run.signal?.removeEventListener("abort", run.stop);
      run.stop = undefined;
      window.relayGaugeStationCooldown?.(key, null);
    });
    run.signal?.throwIfAborted();
    if (stopped) finish("已停止该站同步，冷却结束后可重试。");
    if (!paced) run.attempts++;
  }

  // The model query runs in Go. Reserve a turn in the same origin queue as
  // the extension's requests, releasing it before any discovery or Key read.
  async function queryModels(run, dispatch, submit) {
    const lease = run.enabled ? await dispatch("model_start") : null;
    let response, limited;
    try {
      response = await submit();
      limited = response.results?.find(item => item.code === "site_rate_limited");
    } finally {
      if (lease) {
        const outcome = limited ? "site_rate_limited" :
          response?.results?.some(item => item.ok || item.status === "skipped") ? "success" : "failed";
        try {
          await dispatch("model_finish", { permit: lease.permit, outcome,
            ...(limited?.retry_until ? { retry_until: limited.retry_until } : {}) });
        } catch (error) {
          // A lost acknowledgement must not replay an already saved group.
          if (limited && error.code === "site_rate_limited") throw error;
        }
      }
    }
    if (limited) throw Object.assign(bridgeError("site_rate_limited", "models"), { retry_until: limited.retry_until });
    return response;
  }

  async function runWithCooldown(run, key, processed, total, execute) {
    let resumed = false;
    for (;;) {
      try { return await execute(resumed); }
      catch (error) {
        await recoverLimit(run, key, processed, total, error);
        resumed = error.code !== "site_paced";
      }
    }
  }

  function retryCapabilities(hello) {
    return { retryMissing: { newapi: hello.newapi_retry_missing === true, shuai: hello.shuai_retry_missing === true } };
  }

  async function prepareRelayKey(site, account, row, draft, run, sendPrepare, readKeys) {
    const retryMissing = (site === "newapi" || site === "shuai") && draft.retry_missing === true && draft.recovery_only && !draft.key_id;
    if (retryMissing && !run.retryMissing?.[site]) {
      throw bridgeError(site === "shuai" ? "shuai_retry_upgrade" : "retry_upgrade", "prepare");
    }
    const result = await sendPrepare({
      account_id: account.account_id,
      official_account_id: account.official_account_id,
      group_id: row.id,
      official_id: row.official_id,
      name: draft.name,
      ...(site === "neko" ? { secret: draft.api_key } : {
        ...(draft.key_id ? { key_id: draft.key_id } : {}),
        recovery_only: Boolean(draft.recovery_only),
        ...(retryMissing ? { retry_missing: true } : {}),
      }),
    });
    const key = result.key;
    if (key?.name !== draft.name || key.group_id !== row.id || !key.usable) throw bridgeError("create_uncertain");
    if (site === "neko") return { key };
    if (!result.secret) throw bridgeError("key_secret_missing");
    const keys = await readKeys();
    if (!keys.some((item) => item.id === key.id && item.group_id === row.id &&
        item.name === draft.name && item.usable)) throw bridgeError("key_pending");
    return { key, preparedKey: { id: key.id, name: key.name, group_id: key.group_id, secret: result.secret } };
  }

  function requireCompleteCatalog(result) {
    if (result.catalog_complete !== true || !Array.isArray(result.present_groups) ||
        !Array.isArray(result.groups) || !Array.isArray(result.keys) ||
        (result.blocked_groups !== undefined && !Array.isArray(result.blocked_groups))) {
      throw new Error("官网分组目录不完整，已保留本地配置。");
    }
  }

  function catalogPayload(result) {
    return { catalog_complete: true, present_groups: result.present_groups, blocked_groups: result.blocked_groups || [] };
  }

  function groupFrom(result, row) {
    const group = result.groups.find((item) => item.id === row.id && item.official_id === row.official_id);
    const blocked = result.blocked_groups?.find(item => item.id === row.id);
    if (!group || blocked) throw bridgeError(skippedBlocks.has(blocked?.code) ? blocked.code : "group_unavailable");
    return group;
  }

  function resultMessage(item) {
    return [...new Set([item.message, item.detail, item.warning].filter(Boolean))].join(" ") || item.error;
  }

  async function runBatchSite(task, { job_id: jobID, owner, signal, parallel }) {
    const run = { signal, attempts: 0, batch: true, ...window.relayGaugeTakeResume?.(owner, task.station_id) };
    let batchSession;
    let closing;
    let ended = false;
    const worker = {
      site_id: task.site_id, origin: task.origin, batch: true,
      ...(parallel ? { batch_sync_parallel: true } : {}),
    };
    const batch = { batch_job_id: jobID, batch_owner: owner };
    const outcomes = [];
    const reportFinalModelEvidence = task.site_id === "shuai" || task.site_id === "nexotoken";
    const changedGroups = new Map();
    let marketplaceReported = false;
    let marketSkipped = false;
    let firstSnapshot;
    let currentSnapshot;

    function checkActive() {
      signal.throwIfAborted();
    }

    function closeBatch() {
      ended = true;
      if (batchSession && !closing) closing = send("batch_close", {
        ...worker, session: batchSession,
      }).catch(() => {});
      return closing;
    }

    async function batchSend(action, data = {}) {
      checkActive();
      let abort;
      const cancelled = new Promise((_, reject) => {
        abort = () => reject(signal.reason);
        signal.addEventListener("abort", abort, { once: true });
      });
      const sent = send(action, { ...worker, session: batchSession, ...data }, action === "batch_open" ? (result) => {
        batchSession = result.session;
        if (ended) void closeBatch();
      } : undefined);
      try {
        return await Promise.race([sent, cancelled]);
      } finally {
        signal.removeEventListener("abort", abort);
      }
    }

    async function readBatchSnapshot(refreshGroups) {
      const result = await batchSend("list", { refresh_groups: refreshGroups, model_evidence: true,
        ...(task.site_id === "sub2api" ? { sub2api_model_evidence: true } : {}),
      });
      if (result.site_id !== task.site_id || result.origin !== task.origin) throw bridgeError("session_expired");
      requireCompleteCatalog(result);
      if (firstSnapshot && (firstSnapshot.account_id !== result.account_id ||
          firstSnapshot.official_account_id !== result.official_account_id)) {
        throw bridgeError("account_changed");
      }
      currentSnapshot = result;
      if (result.blocked_groups?.some(group => group.code === marketplaceMissing)) marketSkipped = true;
      return result;
    }

    async function batchBackend(action, row, preparedKey, mode, extra) {
      checkActive();
      return request("/api/relay/browser/" + action, {
        ...batch, ...(action === "reconcile" ? {} : syncFields(run, mode, extra)), site_id: task.site_id,
        account_id: currentSnapshot.account_id,
        official_account_id: currentSnapshot.official_account_id,
        connection_id: task.connection_id, station_id: task.station_id,
        station_name: currentSnapshot.station_name || task.station_name,
        groups: currentSnapshot.groups, keys: currentSnapshot.keys,
        ...catalogPayload(currentSnapshot),
        ...(row ? { group_ids: [row.id] } : {}),
        ...(preparedKey ? { prepared_key: preparedKey } : {}),
      }, { signal });
    }

    function collectResults(result, row) {
      const entries = (result.results || []).filter((item) => item.kind !== "channel");
      for (const item of entries) {
        const isMarket = task.site_id === "nexotoken" && (item.group_id || row?.id) === "marketplace";
        if (isMarket && marketplaceReported && item.code === marketplaceMissing) continue;
        const outcome = {
          kind: item.kind || "group", group_name: item.name || item.group_name || row?.name,
          status: item.status || (item.ok ? "updated" : "failed"),
          message: resultMessage(item) || (item.ok ? "已更新。" : "更新失败。"),
          old_value: item.old_value, new_value: item.new_value,
        };
        if (isMarket) marketplaceReported = true;
        outcomes.push(outcome);
      }
      if (row && !entries.length) outcomes.push({
        kind: "group", group_name: row.name, status: "failed", message: "官网未返回此分组的更新结果。",
      });
    }

    signal.addEventListener("abort", closeBatch, { once: true });
    try {
      const hello = await batchSend("hello");
      if (hello.version !== bridgeVersion || hello.batch !== true || (parallel && hello.batch_sync_parallel !== true)) {
        throw bridgeError("version_mismatch");
      }
      run.enabled = hello.rate_limit_recovery === true;
      run.proactive = hello.proactive_sync === true;
      Object.assign(run, retryCapabilities(hello));
      run.control = (mode, extra) => batchBackend("prepare", null, null, mode, extra);
      cancelResume(task.station_id);
      const opened = await batchSend("batch_open");
      if (!batchSession || opened.site_id !== task.site_id || opened.origin !== task.origin) {
        throw bridgeError("session_expired");
      }
      for (let attempt = 0; ; attempt += 1) {
        try {
          firstSnapshot = await runWithCooldown(run, task.station_id, 0, 0, () => readBatchSnapshot(true));
          break;
        } catch (error) {
          if (error.code !== "not_ready" || attempt >= 8) throw error;
          await new Promise((resolve) => window.setTimeout(resolve, 1200));
        }
      }
      const blocked = new Set((firstSnapshot.blocked_groups || []).map((group) => group.id));
      let startingGroups = firstSnapshot.groups.filter((group) => !blocked.has(group.id));
      const initiallyUsable = new Set(startingGroups.map(group => group.official_id));
      if (run.proactive) {
        const plan = await runWithCooldown(run, task.station_id, 0, startingGroups.length,
          async () => checkBudget(await run.control("plan")));
        const order = usePlan(run, plan);
        collectResults(plan);
        const byID = new Map(startingGroups.map(group => [group.id, group]));
        startingGroups = order.map(id => byID.get(id)).filter(Boolean);
      }
      const completed = run.done || 0;
      const total = startingGroups.length + completed;
      for (const [index, row] of startingGroups.entries()) {
        window.relayGaugeBatchGroup?.(task.station_id, { group_name: row.name, stage: "核验专用 Key 和模型", processed_groups: completed + index, total_groups: total });
        const syncGroup = async (refresh, rotate = false) => {
          await readBatchSnapshot(refresh);
          const currentGroup = groupFrom(currentSnapshot, row);
          const prepared = checkBudget(await batchBackend("prepare", row, null, rotate ? "refresh" : "work"));
          const draft = prepared.create?.find((item) => item.group_id === row.id);
          let preparedKey;
          if (draft) {
            const result = await prepareRelayKey(task.site_id, currentSnapshot, currentGroup, draft, run,
              (data) => batchSend("prepare", data), async () => {
                const snapshot = await readBatchSnapshot(false);
                if (reportFinalModelEvidence) groupFrom(snapshot, row);
                return snapshot.keys;
              });
            preparedKey = result.preparedKey;
            if (!preparedKey) currentSnapshot.keys = [...currentSnapshot.keys.filter((item) => item.id !== result.key.id), result.key];
          } else if (!prepared.results?.some((item) => item.group_id === row.id && item.ok)) {
            collectResults(prepared, row);
            return;
          }
          const synced = checkBudget(await queryModels(run, batchSend, () => batchBackend("sync", row, preparedKey)));
          if (!rotate && synced.results?.some(item => item.code === "refresh_key")) return syncGroup(true, true);
          collectResults(synced, row);
        };
        try {
          await runWithCooldown(run, task.station_id, index + completed, total, syncGroup);
        } catch (error) {
          checkActive();
          if (error.name === "TypeError" || error.stationResult || error.status || ["permission_required", "login_required", "account_changed", "session_expired", "tab_closed"].includes(error.code)) throw error;
          if (run.id && currentSnapshot.groups.some(g => g.id === row.id)) await batchBackend("prepare", row, null, "failed");
          const failure = { kind: "group", group_name: row.name, status: skippedBlocks.has(error.code) ? "skipped" : "failed", message: error.message };
          if (reportFinalModelEvidence && (error.code === "group_unavailable" || skippedBlocks.has(error.code))) {
            changedGroups.set(row.official_id, failure);
          } else outcomes.push(failure);
        }
      }
      await runWithCooldown(run, task.station_id, total, total, () => readBatchSnapshot(true));
      collectResults(await batchBackend("reconcile"));
      if (run.id) await run.control("finish");
      if (reportFinalModelEvidence) {
        const initiallyPresent = new Set(firstSnapshot.present_groups.map((group) => group.official_id));
        for (const { official_id, name } of currentSnapshot.groups) {
          if (official_id === "marketplace" && marketSkipped && !marketplaceReported) {
            outcomes.push({ kind: "group", group_name: name, status: "skipped", message: marketplaceRecovered });
          } else if (changedGroups.has(official_id) || (initiallyPresent.has(official_id) && !initiallyUsable.has(official_id))) {
            outcomes.push({ kind: "group", group_name: name, status: "failed", message: "官网分组已恢复可同步。请点击「立即更新」重试此分组。" });
          }
        }
      }
      if (!outcomes.length) outcomes.push({ kind: "station", status: "skipped", message: "没有需要更新的 GPT 文本分组。" });
      return outcomes;
    } catch (error) {
      checkActive();
      outcomes.push(...changedGroups.values());
      if (error.stationResult) return [...outcomes, error.stationResult];
      const skipped = {
        unavailable: "浏览器扩展未连接，已跳过。",
        version_mismatch: "浏览器扩展需要更新，已跳过。",
        permission_required: "浏览器扩展尚未获该站点授权，已跳过。",
        login_required: "官网登录已失效，已跳过。",
        tab_closed: "官网标签页已关闭，已跳过。",
      };
      outcomes.push({
        kind: "station", status: skipped[error.code] ? "disconnected" : "failed",
        ...(["login_required", "permission_required"].includes(error.code) ? { code: error.code } : {}),
        ...(error.loginPath ? { login_path: error.loginPath } : {}),
        message: skipped[error.code] || error.message,
      });
      return outcomes;
    } finally {
      window.relayGaugeBatchGroup?.(task.station_id, null);
      signal.removeEventListener("abort", closeBatch);
      await closeBatch();
    }
  }

  window.relayGaugeQuoteCapability = async () => {
    const hello = await send("hello");
    return hello.version === bridgeVersion && hello.quote_check === true && hello.batch_sync_parallel === true;
  };
  window.relayGaugeReadQuotes = async ({ site_id, origin }) => {
    const worker = { site_id, origin, batch: true, batch_sync_parallel: true };
    const opened = await send("batch_open", worker);
    worker.session = opened.session;
    try {
      if (!opened.session || opened.site_id !== site_id || opened.origin !== origin) throw bridgeError("session_expired");
      for (let attempt = 0; ; attempt++) {
        try {
          const { account_id, official_account_id, groups } = await send("quote_check", worker);
          return { account_id, official_account_id, groups };
        } catch (error) {
          if (error.code !== "not_ready" || attempt >= 20) throw error;
          await new Promise(resolve => window.setTimeout(resolve, 1200));
        }
      }
    } finally {
      await send("batch_close", worker).catch(() => {});
    }
  };

  window.relayGaugeSupportsParallelBatch = supportsParallelBatch;
  window.relayGaugeBrowserBatch = runBatchSite;
  window.relayGaugeOpenAuthorization = async ({ site_id, origin }) => {
    const hello = await send("hello");
    if (hello.version !== bridgeVersion || hello.authorization_recovery !== true) {
      throw bridgeError("version_mismatch");
    }
    const opened = await send("open_authorization", { site_id, origin });
    if (opened.site_id !== site_id || opened.origin !== origin) throw bridgeError("session_expired");
  };

  function renderGroups() {
    const open = new Set(Array.from(groupList.querySelectorAll("details[open]"), (item) => item.dataset.groupID));
    const keyGroups = new Map();
    const otherKeys = [];
    for (const row of rows) keyGroups.set(row.id, []);
    for (const key of snapshot?.keys || []) (keyGroups.get(key.group_id) || otherKeys).push(key);

    function keyDetails(id, keys, title) {
      const details = element("details", "browser-relay-key-details");
      details.dataset.groupID = id;
      details.open = open.has(id);
      details.append(element("summary", "", `${title}（${keys.length}）`));
      if (keys.length) {
        const list = element("ul");
        for (const key of keys) {
          const state = key.usable ? "可用" : "不可用";
          const group = id === "" && key.group_id ? ` · ${key.group_id}` : "";
          list.append(element("li", "", `${key.name} · ID ${key.id} · ${state}${group}`));
        }
        details.append(list);
      } else {
        details.append(element("p", "field-note", "此组没有 Key。"));
      }
      return details;
    }

    groupList.replaceChildren(...rows.map((row) => {
      const item = element("div", "relay-group");
      item.append(element("h4", "", row.name));
      item.append(element("p", "field-note", multiplierLabel(row.multiplier)));
      item.append(keyDetails(row.id, keyGroups.get(row.id), "官网 Key"));
      return item;
    }));
    if (otherKeys.length) groupList.append(keyDetails("", otherKeys, "未归属可用 GPT 文本分组的 Key"));

    const actions = [];
    for (const row of rows) {
      if (row.code === "key_verification_required" || row.code === "key_verification_setup_required") {
        const action = element("a", "button button-outline button-small", `${row.name}：去官网核对 Key`);
        action.href = "https://www.nexotoken.net/?view=apikeys";
        action.target = "_blank";
        action.rel = "noopener noreferrer";
        actions.push(action, element("span", "field-note", "官网完成安全密码验证后，回到工作台点击「重新读取分组」。工作台不会收集安全密码。"));
      }
      if (row.conflictID && !pending) {
        const confirm = element("button", "button button-outline button-small", `${row.name}：确认合并同名分组`);
        confirm.type = "button";
        confirm.disabled = busy;
        confirm.addEventListener("click", () => {
          if (!window.confirm(`将「${row.name}」与工作台已有的同名分组合并，并更新该分组的 Key？`)) return;
          row.confirmID = row.conflictID;
          pending = { ids: [row.id], index: 0, saved: 0 };
          void perform(() => withStationLease(async () => {
            if (manualRecovery.proactive && !manualRecovery.id) usePlan(manualRecovery, await manualRecovery.control("plan"));
            await importGroups();
          }));
        });
        actions.push(confirm);
      }
    }
    groupActions.replaceChildren(...actions);
    refreshControls();
  }

  function scheduleRead() {
    window.clearTimeout(pollTimer);
    if (panelOpen && session && reconnecting) {
      pollTimer = window.setTimeout(() => void perform(readGroups), 1300);
    }
  }

  function needsLogin(error) {
    return ["login_required", "permission_required", "not_ready", "busy", "tab_closed", "session_expired", "account_changed"].includes(error.code);
  }

  function waitForSite(error) {
    if (["tab_closed", "session_expired"].includes(error.code)) {
      session = undefined;
      rememberSession(false);
    }
    reconnecting = true;
    if (error.code === "permission_required") {
      permissionRequired = true;
      stageStatus("等待官网授权", error.message, true);
      scheduleRead();
      return;
    }
    permissionRequired = false;
    const waiting = ["login_required", "tab_closed", "session_expired", "account_changed"].includes(error.code);
    const stage = error.code === "account_changed" ? "核对官网账号" :
      waiting ? "等待官网登录" : error.stage || "读取分组";
    stageStatus(stage, error.message, Boolean(!session || error.code === "account_changed"));
    scheduleRead();
  }

  async function readSnapshot(refreshGroups = true, resetRows = false) {
    const result = await send("list", { ...workerSite(), refresh_groups: refreshGroups,
      ...(siteID === "sub2api" ? { sub2api_model_evidence: true } : {}),
      ...(nexoShortcut ? { model_evidence: true, expected_account_id: expectedAccountID } : {}),
    });
    checkWorkerSite(result);
    if (snapshot && (result.account_id !== snapshot.account_id ||
        result.official_account_id !== snapshot.official_account_id)) throw bridgeError("account_changed");
    if (nexoShortcut) {
      if (result.catalog_complete === undefined && result.present_groups === undefined) {
        throw bridgeError("version_mismatch");
      }
      requireCompleteCatalog(result);
    }
    const previous = resetRows ? new Map() : new Map(rows.map((row) => [row.id, row]));
    rows = result.groups.map((group) => Object.assign(previous.get(group.id) || {}, group));
    if (pending && result.blocked_groups?.some(group => group.code === marketplaceMissing)) {
      pending.marketSkipped = true;
      // A final catalogue refresh must not replace an already completed result.
      const market = previous.get("marketplace");
      if (market?.saved || market?.error || market?.syncStatus === "skipped") rows.push(market);
    }
    snapshot = result;
    if (result.station_name) byId("browser-relay-title").textContent =
      `${nexoShortcut ? "同步" : "导入"} ${result.station_name}${panelVersion ? " · " + panelVersion : ""}`;
    renderGroups();
  }

  function recordStationError(error) {
    if (!stationLease) return;
    const recovery = ["login_required", "permission_required"].includes(error.code);
    stationLease.failure = error.stationResult || {
      kind: "station", status: recovery ? "disconnected" : "failed",
      code: recovery ? error.code : undefined, login_path: error.loginPath,
      message: labels[error.code] || error.message,
    };
  }

  function manualStationResults(lease = {}) {
    const results = rows.filter(row => row.saved || row.error || row.syncStatus === "skipped").map(row => ({
      kind: "group", group_name: row.name, status: row.syncStatus === "skipped" ? "skipped" : row.saved ? row.syncStatus || "updated" : "failed",
      message: row.detail || (row.saved ? "分组配置已更新。" : "分组更新失败。"),
      old_value: row.oldValue, new_value: row.newValue,
    }));
    for (const group of snapshot?.blocked_groups || []) {
      if (rows.some(row => row.id === group.id && (row.syncStatus === "skipped" || row.saved || row.error))) continue;
      results.push({ kind: "group", group_name: group.name, message: nexoShortcut && group.code === "group_unavailable"
        ? "官网分组倍率缺失或不一致，已保留原配置。" : labels[group.code] || labels.group_blocked,
        status: group.code === "no_gpt_models" || skippedBlocks.has(group.code) ? "skipped" : group.code === "models_unverified" ? "models_pending" : "failed" });
    }
    for (const item of catalogResults) {
      if (item.kind !== "channel") results.push({ kind: "group", group_name: item.name || item.group_name,
        status: item.status || (item.ok ? "updated" : "failed"), message: resultMessage(item) });
    }
    if (lease.failure) results.push(lease.failure);
    if (!results.length) results.push({ kind: "station", status: "skipped", message: "没有需要更新的 GPT 文本分组。" });
    return results;
  }

  async function beginStationLease() {
    if (stationLease || !connectionID) return;
    const lease = { connection_id: connectionID, owner: crypto.randomUUID() };
    const submit = (action, results) => request("/api/relay/browser/station", { ...lease, action, ...(results ? { results } : {}) });
    const lifecycle = { lease, submit, timer: undefined, heartbeat: undefined, closing: false, lost: false };
    const renew = async () => {
      if (lifecycle.closing || lifecycle.lost) return;
      try {
        lifecycle.lost = !(await submit("heartbeat")).ready;
      } catch {
        lifecycle.lost = true;
      }
      if (lifecycle.lost) {
        manualRecovery?.stop?.();
        void readRelaySync();
      }
      if (!lifecycle.closing && !lifecycle.lost) schedule();
    };
    const schedule = () => {
      lifecycle.timer = window.setTimeout(() => { lifecycle.heartbeat = renew(); }, 8000);
    };
    while (!(await submit("start")).ready) {
      stageStatus("等待站点同步", "另一项更新正在处理此站点，完成后会重新读取官网分组和 Key。");
      await new Promise((resolve) => window.setTimeout(resolve, 1200));
    }
    stationLease = {
      owner: lease.owner,
      assertActive() {
        if (lifecycle.lost) throw new Error("此站点的同步已暂停，请重新读取官网分组和专用 Key。");
      },
    };
    stationLeaseLifecycle = lifecycle;
    schedule();
    if (targetStationID) window.relayGaugeStationSyncProgress?.(targetStationID, true);
  }

  async function finishStationLease() {
    if (!stationLease || !stationLeaseLifecycle) return;
    const leaseState = stationLease;
    const lifecycle = stationLeaseLifecycle;
    const results = targetStationID ? manualStationResults(leaseState) : undefined;
    stationLease = undefined;
    lifecycle.closing = true;
    window.clearTimeout(lifecycle.timer);
    await lifecycle.heartbeat;
    try {
      await lifecycle.submit("finish", results);
      if (results && !reconnecting) {
        reportImport({ action: "finish", active: false, isError: false, results,
          stage: "同步完成", message: "站点同步完成" });
      }
    } catch (error) {
      if (results) throw Object.assign(new Error("保存同步结果失败：" + error.message), { stage: "保存更新结果" });
    } finally {
      stationLeaseLifecycle = undefined;
      if (results) window.relayGaugeStationSyncProgress?.(targetStationID, false);
    }
  }

  async function withStationLease(action) {
    if (!connectionID || !targetStationID || stationLease) return action();
    try {
      await beginStationLease();
      return await action();
    } catch (error) {
      recordStationError(error);
      throw error;
    } finally {
      await finishStationLease();
    }
  }

  async function readGroups(retry = false) {
    if (!reconnecting && !manualRecovery.proactive) manualRecovery.attempts = 0;
    let readError;
    let resultSaveError;
    const leased = Boolean(connectionID && targetStationID);
    let finishedAutoLease = false;
    try {
      await withStationLease(() => readLeasedGroups(retry));
    } catch (error) {
      if (error.stationResult) {
        pending = undefined;
        rememberSession(false);
        refreshWorkbench();
      }
      readError = error;
      recordStationError(error);
      if (needsLogin(error) && error.code !== "account_changed") {
        waitForSite(error);
        return;
      }
      reconnecting = false;
      readFailed = true;
      stageStatus(error.stage || "读取分组", error.message, true);
    } finally {
      if (autoStationLease) {
        autoStationLease = false;
        try { await finishStationLease(); finishedAutoLease = true; }
        catch (error) { resultSaveError = error; stageStatus("保存更新结果", error.message, true); }
      }
      if (reconnecting) reportImport({ active: true });
      else if (!stationLease && (resultSaveError || readError || (!leased && !finishedAutoLease))) {
        const failed = Boolean(readError || resultSaveError || readFailed || rows.some(row => row.error));
        reportImport({ action: "finish", active: false, station_id: targetStationID,
          results: readError?.stationResult ? manualStationResults({ failure: readError.stationResult }) :
            snapshot && !readError && !resultSaveError ? manualStationResults() : undefined,
          name: snapshot?.station_name || undefined, stage: resultSaveError ? "保存更新结果" : readError?.stage || (readFailed ? "读取失败" : "导入完成"),
          message: resultSaveError?.message || readError?.message || (failed ? "部分分组需要处理" : "分组核验完成"), isError: failed });
      }
      if (nexoShortcut) refreshWorkbench();
    }
  }

  async function readLeasedGroups(retry) {
    const firstRead = !snapshot;
    if (nexoShortcut && catalogResults.length) {
      catalogResults = [];
      renderGroups();
    }
    if (!reconnecting) stageStatus("读取分组", "正在读取官网分组…");
    await runWithCooldown(manualRecovery, targetStationID || activeImportId, 0, 0, () => {
      stationLease?.assertActive();
      return readSnapshot(true, nexoShortcut && retry && !pending);
    });
    reconnecting = false;
    permissionRequired = false;
    readFailed = false;
    status("");
    if (!pending && (firstRead || retry)) {
      let ids = rows.filter((row) => !row.saved && row.syncStatus !== "skipped").map((row) => row.id);
      let completed = [];
      if (manualRecovery.proactive && snapshot.groups.length) {
        manualRecovery.control = (mode, extra) => backend("prepare", null, null, mode, extra);
        const plan = await runWithCooldown(manualRecovery, targetStationID || activeImportId, 0, rows.length,
          async () => checkBudget(await manualRecovery.control("plan")));
        ids = usePlan(manualRecovery, plan);
        completed = plan.results || [];
        for (const row of rows) {
          const item = completed.find(entry => entry.group_id === row.id);
          Object.assign(row, { saved: Boolean(item?.ok), syncStatus: item?.status, error: Boolean(item && !item.ok && item.status !== "skipped"),
            conflictID: item?.code === "group_conflict" ? item.local_group_id : undefined, detail: item ? resultMessage(item) : "", oldValue: item?.old_value, newValue: item?.new_value });
        }
        renderGroups();
      }
      pending = { ids: [...completed.map(item => item.group_id), ...ids], index: completed.length,
        marketSkipped: snapshot.blocked_groups?.some(group => group.code === marketplaceMissing),
        saved: completed.filter(item => item.ok).length };
      rememberSession();
    }
    if (pending) await importGroups();
  }

  function payload(row) {
    return {
      site_id: siteID,
      account_id: snapshot.account_id,
      official_account_id: snapshot.official_account_id,
      ...(connectionID ? { connection_id: connectionID } : {}),
      ...(stationLease ? { station_owner: stationLease.owner } : {}),
      ...(targetStationID ? { station_id: targetStationID } : {}),
      ...(snapshot.station_name ? { station_name: snapshot.station_name } : {}),
      groups: snapshot.groups,
      keys: snapshot.keys,
      ...(nexoShortcut ? catalogPayload(snapshot) : {}),
      ...(row ? { group_ids: [row.id] } : {}),
      ...(row?.confirmID ? { confirm_local_group_id: row.confirmID } : {}),
      ...(discovery ? { discovery_proof: discovery.proof, cross_gateway_confirmed: discovery.confirmed } : {}),
    };
  }

  async function backend(action, row, preparedKey, mode, extra) {
    stationLease?.assertActive();
    const execute = () => request("/api/relay/browser/" + action, {
      ...payload(row),
      ...(action === "reconcile" ? {} : syncFields(manualRecovery, mode, extra)),
      ...(preparedKey ? { prepared_key: preparedKey } : {}),
    });
    const submit = () => action === "sync" ? queryModels(manualRecovery,
      (action, data) => send(action, { ...workerSite(), ...data }), () => {
        stationLease?.assertActive();
        return execute();
      }) : execute();
    let result;
    try {
      result = await submit();
    } catch (error) {
      if (!genericSites.has(siteID) || error.code !== "discovery_expired") throw error;
      const previousGateway = discovery.gateway;
      await refreshDiscovery();
      if (action === "sync" && preparedKey && discovery.gateway !== previousGateway) {
        // Re-check the pending Key against the refreshed destination before using its secret.
        throw Object.assign(new Error("站点识别已更新，请重试此组以核对专用 Key。"), { code: "discovery_changed" });
      }
      await readSnapshot(false);
      if (row && !snapshot.groups.some((item) => item.id === row.id)) throw bridgeError("group_unavailable");
      result = await submit();
    }
    if (!nexoShortcut) {
      connectionID = result.connection_id || connectionID;
      if (result.station_id && result.station_id !== targetStationID) {
        targetStationID = result.station_id;
        rememberSession();
      }
      if (result.station_id) reportImport({ station_id: result.station_id, name: snapshot?.station_name || undefined, website: officialOrigin || undefined });
    }
    return result;
  }

  async function importGroup(row, refresh, rotate = false) {
    row.syncStatus = undefined;
    row.code = undefined;
    if (stationLease) window.relayGaugeStationSyncProgress?.(targetStationID, true, row.name);
    if (genericSites.has(siteID) && !discovery) await refreshDiscovery();
    row.stage = "读取分组";
    stageStatus(row.stage, row.name);
    const identity = { id: row.id, official_id: row.official_id };
    await readSnapshot(refresh);
    groupFrom(snapshot, identity);
    row.stage = "准备专用 Key";
    stageStatus(row.stage, row.name);
    const prepared = checkBudget(await backend("prepare", row, null, rotate ? "refresh" : "work"));
    const draft = prepared.create?.find((item) => item.group_id === row.id);
    if (!draft) {
      const outcome = prepared.results?.find((item) => item.group_id === row.id);
      if (!outcome?.ok) {
        row.error = true;
        row.stage = outcome?.stage || row.stage;
        row.conflictID = outcome?.code === "group_conflict" ? outcome.local_group_id : undefined;
        row.detail = outcome?.error || labels[outcome?.code] || "此组暂未准备成功。";
        return false;
      }
    }
    let preparedKey;
    if (draft) {
      const result = await prepareRelayKey(siteID, snapshot, row, draft, manualRecovery, (data) => {
        stationLease?.assertActive();
        return send("prepare", data);
      }, async () => {
        await readSnapshot(false);
        if (nexoShortcut) groupFrom(snapshot, row);
        return snapshot.keys;
      });
      preparedKey = result.preparedKey;
      if (!preparedKey) snapshot.keys = [...snapshot.keys.filter((item) => item.id !== result.key.id), result.key];
    }
    row.stage = "查询模型并保存配置";
    stageStatus(row.stage, row.name);
    const synced = checkBudget(await backend("sync", row, preparedKey));
    const outcome = synced.results?.find((item) => item.group_id === row.id);
    if (!rotate && outcome?.code === "refresh_key") return importGroup(row, true, true);
    row.saved = Boolean(outcome?.ok);
    row.syncStatus = outcome?.status;
    if (activeImportId && targetStationID && connectionID && !stationLease) {
      await beginStationLease();
      autoStationLease = Boolean(stationLease);
    }
    if (outcome?.status === "skipped") {
      row.error = false;
      row.detail = resultMessage(outcome) || "专用 Key 未返回可用的 GPT 文本模型，已跳过。";
      row.stage = "已跳过";
      return false;
    }
    row.oldValue = outcome?.old_value;
    row.newValue = outcome?.new_value;
    row.error = !row.saved;
    row.stage = outcome?.stage || row.stage;
    row.conflictID = outcome?.code === "group_conflict" ? outcome.local_group_id : undefined;
    row.detail = row.saved ? (stationLease ? resultMessage(outcome) : outcome.warning) || "" :
      outcome?.error || labels[outcome?.code] || "此组暂未保存。";
    return row.saved;
  }

  async function importGroups() {
    while (pending.index < pending.ids.length) {
      const row = rows.find((item) => item.id === pending.ids[pending.index]);
      if (row) {
        try {
          const saved = await runWithCooldown(manualRecovery, targetStationID || activeImportId, pending.index,
            pending.ids.length, refresh => {
              stationLease?.assertActive();
              return importGroup(row, refresh);
            });
          if (saved) {
            pending.saved += 1;
            refreshQueued = true;
          }
        } catch (error) {
          if (error.name === "TypeError" || error.stationResult || error.code === "account_changed") throw error;
          if (needsLogin(error)) {
            recordStationError(error);
            waitForSite(error);
            return;
          }
          if (["gateway_confirmation_required", "discovery_changed", "discovery_unavailable"].includes(error.code)) {
            recordStationError(error);
            readFailed = true;
            stageStatus("识别站点", error.message, true);
            return;
          }
          if ((nexoShortcut || manualRecovery.id) && error.status) throw error;
          if (manualRecovery.id && snapshot.groups.some(g => g.id === row.id)) await backend("prepare", row, null, "failed");
          row.error = !skippedBlocks.has(error.code);
          if (!row.error) row.syncStatus = "skipped";
          row.stage = error.stage || row.stage;
          row.code = error.code;
          row.detail = error.message;
        }
      }
      pending.index += 1;
      renderGroups();
    }
    const { saved, ids } = pending;
    if (nexoShortcut) {
      if (stationLease) window.relayGaugeStationSyncProgress?.(targetStationID, true);
      stageStatus("核对分组下架", "正在读取最新官网分组目录…");
      await runWithCooldown(manualRecovery, targetStationID || activeImportId, ids.length, ids.length, () => {
        stationLease?.assertActive();
        return readSnapshot();
      });
      const result = await backend("reconcile");
      catalogResults = (result.results || []).filter((item) => !snapshot.blocked_groups?.some((group) =>
        group.id === item.group_id && group.code === item.code));
      refreshQueued = true;
      for (const row of rows) {
        if (row.id === "marketplace" && pending.marketSkipped && !row.saved && !row.detail) {
          row.syncStatus = "skipped";
          row.detail = marketplaceRecovered;
        } else if (!row.saved && !row.detail) {
          row.error = true;
          row.detail = "官网目录中出现可同步分组，请重新读取分组。";
        }
      }
    }
    if (manualRecovery.id) {
      await manualRecovery.control("finish");
      manualRecovery.id = undefined;
    }
    pending = undefined;
    rememberSession(false);
    renderGroups();
    const marketSkipped = snapshot.blocked_groups?.some(group => group.code === marketplaceMissing) &&
      !rows.some(row => row.id === "marketplace");
    if (ids.length || marketSkipped) {
      const skipped = rows.filter(row => ids.includes(row.id) && row.syncStatus === "skipped").length + (marketSkipped ? 1 : 0);
      const total = ids.length + (marketSkipped && !ids.includes("marketplace") ? 1 : 0);
      const failed = total - saved - skipped;
      const counts = [`已保存 ${saved} 组`];
      if (skipped) counts.push(`已跳过 ${skipped} 组`);
      if (failed) counts.push(`${failed} 组需要处理`);
      status(counts.join("，") + "。", failed > 0);
    } else if (nexoShortcut) {
      status("已根据完整官网目录核对分组状态。");
    }
    refreshWorkbench();
  }

  function refreshWorkbench() {
    if (refreshQueued) {
      refreshQueued = false;
      void loadState({ retryOnError: true });
    }
  }

  async function openSite() {
    stageStatus("等待官网登录", genericSites.has(siteID) ? "正在打开官网授权入口…" : "正在打开官网入口…");
    try {
      const opened = await send("open", workerSite());
      checkWorkerSite(opened);
      session = opened.session;
      rememberSession();
      await readGroups();
    } catch (error) {
      recordStationError(error);
      if (needsLogin(error)) waitForSite(error);
      else stageStatus("等待官网登录", error.message, true);
    }
  }

  async function startSite(id, station, shortcut = false) {
    connectionID = station?.connection_id;
    if (shortcut && id === "nexotoken") {
      if (!Number.isSafeInteger(station.connection_id) || station.connection_id < 1) {
        throw new Error("暂时无法读取 NexoToken 的已保存连接，请重新打开导入窗口。");
      }
      nexoShortcut = true;
      connectionID = station.connection_id;
      expectedAccountID = station.account_id;
    }
    siteID = id;
    targetStationID = station?.station_id;
    if (station?.name) byId("browser-relay-title").textContent =
      `${nexoShortcut ? "同步" : "导入"} ${station.name}${panelVersion ? " · " + panelVersion : ""}`;
    refreshControls();
    if (await detect()) await openSite();
  }

  function confirmGateway(official, gateway) {
    byId("browser-relay-official-host").textContent = official.host;
    byId("browser-relay-gateway-host").textContent = gateway.host;
    return new Promise((resolve) => {
      gatewayDialog.returnValue = "";
      gatewayDialog.addEventListener("close", () => resolve(gatewayDialog.returnValue === "confirm"), { once: true });
      gatewayDialog.showModal();
    });
  }

  async function discover(value, expected) {
    const url = officialURL(value);
    stageStatus("识别站点", "正在检查公开站点信息…");
    const result = await request("/api/relay/browser/discover", { address: url.origin + url.pathname });
    if (!["supported", "verify_login"].includes(result.status)) {
      throw new Error(result.reason || discoveryLabels[result.status] || discoveryLabels.unknown);
    }
    if (expected && (result.site_id !== expected.site_id || (expected.origin && result.origin !== expected.origin) ||
        (expected.station_id && result.station_id && result.station_id !== expected.station_id))) {
      throw new Error("识别结果与要同步的站点不一致，请核对官网地址。");
    }
    if (siteIDs.has(result.site_id)) return result;

    if (!genericSites.has(result.site_id) || !result.origin || !result.gateway || !result.proof) {
      throw new Error(result.reason || discoveryLabels.unknown);
    }
    const official = officialURL(result.origin);
    const gateway = officialURL(result.gateway);
    if (result.origin !== official.origin) throw new Error(discoveryLabels.unknown);
    if (official.origin !== gateway.origin && !result.gateway_confirmed) {
      const alreadyConfirmed = discovery?.confirmed && result.origin === discovery.origin && result.gateway === discovery.gateway;
      if (!alreadyConfirmed && !(await confirmGateway(official, gateway))) {
        throw Object.assign(new Error("请核对并确认模型网关后继续。"), { code: "gateway_confirmation_required" });
      }
      result.confirmed = true;
    } else result.confirmed = false;
    return result;
  }

  async function discoverAndStart(value, station) {
    try {
      const result = await discover(value, station);
      reportImport({ station_id: result.station_id || undefined, name: result.name || "", website: result.origin || "" });
      if (genericSites.has(result.site_id)) {
        officialOrigin = result.origin;
        panelVersion = result.version;
        discovery = result;
      }
      const target = { ...result, station_id: station?.station_id || result.station_id,
        connection_id: station?.connection_id || result.connection_id, account_id: station?.account_id || result.account_id };
      const start = () => startSite(result.site_id, target, Boolean(target.connection_id));
      connectionID = target.connection_id;
      targetStationID = target.station_id;
      if (connectionID && targetStationID) await withStationLease(start);
      else await start();
    } catch (error) {
      recordStationError(error);
      stageStatus("识别站点", error.message, error.code !== "gateway_confirmation_required");
      reportImport({ active: false, isError: true, message: error.message });
      if (!addressForm.hidden) address.focus();
    }
  }

  async function refreshDiscovery() {
    let result;
    try {
      result = await discover(officialOrigin, { ...workerSite(), station_id: targetStationID });
    } catch (error) {
      if (["gateway_confirmation_required", "discovery_changed"].includes(error.code)) throw error;
      throw Object.assign(error, { code: "discovery_unavailable" });
    }
    discovery = result;
    panelVersion = result.version;
    if (!targetStationID && result.station_id) {
      targetStationID = result.station_id;
      rememberSession();
    }
  }

  async function loadShortcuts(syncStationID) {
    const lookup = request("/api/relays/browser/sites");
    stationListRead = lookup;
    let matched = false;
    try {
      const result = await lookup;
      if (stationListRead !== lookup || !panelOpen) return;
      for (const station of result.sites || []) {
        const generic = genericSites.has(station.site_id);
        if ((!siteIDs.has(station.site_id) && (!generic || !station.origin)) || !Number.isSafeInteger(station.station_id) ||
          station.station_id < 1 || !station.name) continue;
        const button = element("button", "button button-outline button-small", `同步 ${station.name}`);
        button.type = "button";
        button.disabled = busy;
        const start = () => void perform(() => {
          useStationRow();
          connectionID = station.connection_id;
          targetStationID = station.station_id;
          reportImport({ active: true, isError: false });
          stageStatus("连接扩展", "正在准备站点同步…");
          return withStationLease(() => generic ?
            discoverAndStart(station.origin, station) : startSite(station.site_id, station, true));
        });
        button.addEventListener("click", () => {
          if (!window.relayGaugeSyncPersonal?.(station.station_id, false)) start();
        });
        shortcuts.append(button);
        if (syncStationID === station.station_id) {
          matched = true;
          start();
        }
      }
      if (syncStationID !== undefined && !matched) {
        stageStatus("选择同步站点", "此站点暂不支持浏览器快捷同步，请使用批量更新。", true);
        reportImport({ active: false, isError: true, message: "此站点暂不支持浏览器快捷同步，请使用批量更新。" });
      }
    } catch (error) {
      if (stationListRead === lookup && panelOpen && !siteID) {
        stageStatus("读取已导入站点", error.message, true);
        if (syncStationID !== undefined) reportImport({ active: false, isError: true, message: error.message });
      }
    }
    refreshControls();
  }

  window.relayGaugeSyncRelayStation = (stationID, force = false, options = {}) => {
    if (busy) return;
    cancelResume(stationID);
    if (window.relayGaugeSyncPersonal?.(stationID, force)) return;
    resetPanel();
    manualOptions = { ...options, force };
    targetStationID = stationID;
    status("");
    useStationRow();
    reportImport({ active: true, isError: false });
    stageStatus("准备同步", "正在读取已导入站点…");
    loadingShortcut = true;
    void loadShortcuts(stationID).finally(() => { loadingShortcut = false; });
  };

  byId("relay-browser-connect").addEventListener("click", () => {
    if (busy) return;
    resetPanel();
    status("");
    showPanel();
    void loadShortcuts();
  });
  addressForm.addEventListener("submit", (event) => {
    event.preventDefault();
    if (method.value === "personal" || method.value === "nexotoken") return importAccess();
    startAddressImport(address.value);
  });
  byId("browser-relay-detect").addEventListener("click", () => void perform(async () => {
    if (await detect()) await openSite();
  }));
  byId("browser-relay-close").addEventListener("click", closePanel);
  connect.addEventListener("click", () => void perform(async () => {
    if (session) {
      try {
        await send("focus");
        return;
      } catch (error) {
        if (!["tab_closed", "session_expired"].includes(error.code)) throw error;
        session = undefined;
      }
    }
    await openSite();
  }));
  retryPermission.addEventListener("click", () => void perform(openSite));
  read.addEventListener("click", () => void perform(() => readGroups(true)));
  window.addEventListener("focus", () => {
    if (panelOpen && session && reconnecting) {
      window.clearTimeout(pollTimer);
      if (busy) scheduleRead();
      else void perform(readGroups);
    }
  });

  try {
    const saved = JSON.parse(window.sessionStorage.getItem(resumeKey));
    if (saved?.session && (siteIDs.has(saved.siteID) || (genericSites.has(saved.siteID) &&
        officialURL(saved.officialOrigin).origin === saved.officialOrigin))) {
      session = saved.session;
      siteID = saved.siteID;
      targetStationID = saved.targetStationID;
      connectionID = saved.connectionID;
      officialOrigin = saved.officialOrigin;
      if (saved.nexoShortcut === true && siteID === "nexotoken" && Number.isSafeInteger(saved.connectionID) &&
          saved.connectionID > 0 && Number.isSafeInteger(targetStationID) && targetStationID > 0) {
        nexoShortcut = true;
        connectionID = saved.connectionID;
        expectedAccountID = saved.expectedAccountID;
      }
    }
  } catch {
    // The extension connection still works when tab storage is unavailable.
  }
  if (session) {
    useStationRow();
    if (!targetStationID) activeImportId = crypto.randomUUID();
    refreshControls();
    void perform(async () => {
      if (!(await detect())) {
        rememberSession(false);
        session = undefined;
        return;
      }
      try {
        const restored = await send("resume", workerSite());
        checkWorkerSite(restored);
        session = restored.session;
        rememberSession();
        await readGroups();
      } catch (error) {
        if (needsLogin(error)) waitForSite(error);
        else throw error;
      }
    });
  }
})();
