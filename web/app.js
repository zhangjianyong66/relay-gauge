"use strict";

const byId = (id) => document.getElementById(id);
const historyList = byId("history");
const rankingPeriod = byId("history-ranking-period");
const rankingModel = byId("history-ranking-model");
const rankingRetry = byId("history-ranking-retry");
const rankingExcludeFailed = byId("history-passed-only");
const stationDialog = byId("station-dialog");
const previewDialog = byId("preview-dialog");
const singlePreview = byId("single-preview");
const dateFormat = new Intl.DateTimeFormat("zh-CN", {
  year: "numeric",
  month: "2-digit",
  day: "2-digit",
  hour: "2-digit",
  minute: "2-digit",
  second: "2-digit",
  hourCycle: "h23",
  timeZone: "Asia/Shanghai",
});
const statusNames = { submitting: "正在提交…", accepted: "已受理", queued: "排队中", running: "生成中", success: "已完成", error: "失败", timeout: "超时" };
const judgmentNames = { pass: "过关", fail: "不过关" };
function rankingLabel(item) {
  if (item.multiplier != null) return "计算倍率";
  return item.declared_multiplier == null ? "缺少报价" : "暂无有效样本";
}
const rankingNumberFormat = new Intl.NumberFormat("zh-CN", { maximumSignificantDigits: 8 });
const durationFormat = new Intl.NumberFormat("zh-CN", { minimumFractionDigits: 1, maximumFractionDigits: 1 });
const activeRunStatuses = new Set(["queued", "running"]);
const historyPageSize = 4;
const rankingPageSizes = [10, 20, 50, 100, 200];
function readRankingPageSize() {
  try {
    const value = Number(localStorage.getItem("relay-page-size:rankings"));
    return rankingPageSizes.includes(value) ? value : 10;
  } catch {
    return 10;
  }
}
let rankingPageSize = readRankingPageSize();
const historyGroups = new Map();
const pendingGenerations = new Map();

let runs = [];
let pelicanDemands = [];
let activeGenerationGroups = new Set();
let stations = [];
let detectionConclusions = new Map();
let detectionView;
let openWorkspaceDetection;
let openWorkspaceRoute;
let openWorkspaceGroupSelection;
let openWorkspaceGroupRequests;
let hasLoaded = false;
let historyRowNumber = 0;
let rankingQuery;
let rankingController, rankingRound;
let rankingRead;
let rankingTimer;
let rankingGroups = null;
let rankingModels = [];
let rankingFrom;
let rankingPage = 1;
let rankingTotal;
let rankingSnapshot;
let rankingCompleted;
let serverRankings = true;
let rankingVisibleCount = 0;
const historyGroupPage = new Map();
let shownRankingModels = [];
let groupDetectionModel = "";
let groupDetectionFilter = null;
let pollTimer;
let workspaceDataPage = "overview";
let stateReadPromise;
let statePage, stateController, workbenchEvents, eventTimer;
let configVersion, workVersions, historyVersion = 0;
let summaryKey, summaryRequest, detailRequest;
let resumeGroups = false;
let groupConclusions = new Map();
let workFilter = { failed: [], models: [], archived: [] };
let stateRequestNumber = 0;
let refreshCodexRelayView;
let relaySyncTimer;
let relaySyncState = null;
const relaySyncUpdates = typeof BroadcastChannel === "function" ? new BroadcastChannel("relay-sync-progress") : null;
let relaySyncReadNumber = 0;
let relaySyncStart = null;
let relayBrowserRun = null;
let stationDialogReturnFocus = null;
let activeStation = null;

function element(tagName, className, content) {
  const node = document.createElement(tagName);
  if (className) node.className = className;
  if (content !== undefined) node.textContent = content;
  return node;
}

async function request(path, data, { signal, method = "POST", refresh = false } = {}) {
  const options = data === undefined ? {} : {
    method,
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(data),
  };
  if (signal) options.signal = signal;
  if (refresh) options.headers = { ...options.headers, "Cache-Control": "no-cache" };
  const response = await fetch(path, options);
  if (response.status === 401) {
    const target = window.location.hash;
    window.location.replace(/^#notification=[1-9]\d*$/.test(target) ? "/login" + target : "/login");
    throw new Error("会话已过期，请重新登录。");
  }
  if (!response.ok) {
    const body = await response.json().catch(() => null);
    const error = new Error(body?.error || `请求失败（HTTP ${response.status}）`);
    error.status = response.status;
    error.code = body?.code;
    throw error;
  }
  if (response.status === 204) return null;
  return response.json();
}

function dateLabel(value) {
  return value ? dateFormat.format(new Date(value)) : "";
}

function previewPath(id) {
  return `/api/runs/${id}/preview`;
}

function stationGroups(station) {
  if (Array.isArray(station.groups)) return station.groups;
  return [{ id: station.id, name: "默认分组", model: station.model || "", multiplier: 1, legacy: true }];
}

function runGroupName(run) {
  if (run.group_id == null) return "历史未分组";
  return run.group_name || "默认分组";
}

function runTitle(run) {
  return `${run.station_name} · ${runGroupName(run)}`;
}

const pelicanTriggers = { first: "首次使用", expired: "检测过期", count: "请求量达标", recovery: "恢复检测" };
const pelicanReasons = { ...pelicanTriggers, manual: "手动检测", time: "固定时间", requests: "请求次数" };

function pelicanReasonLabel(reasons) {
  return (reasons ?? []).map(reason => pelicanReasons[reason] ?? reason).join("、");
}

function parseMultiplier(value) {
  if (value === null || value === undefined || value === "") return null;
  const multiplier = Number(value);
  return Number.isFinite(multiplier) && multiplier >= 0 ? multiplier : null;
}

function multiplierLabel(value) {
  const multiplier = parseMultiplier(value);
  return multiplier === null ? "" : `倍率 ×${multiplier}`;
}

function gptModelName(model) {
  return typeof model === "string" ? model.trim().toLowerCase().replace(/^openai[ /:._-]+/, "") : "";
}

function isGPTModel(model) {
  const name = gptModelName(model);
  return /^(?:chat)?gpt[ ._-]?[0-9]/.test(name) &&
    !/[-_.](?:realtime|transcribe|tts|image|embedding)(?:[-_.:]|$)/.test(name);
}

function gptCandidates(models) {
  return Array.isArray(models) ? [...new Set(models.filter(isGPTModel))] : [];
}

function showActionMessage(message, isError = false) {
  const node = byId("action-message");
  node.textContent = message;
  node.classList.toggle("is-error", isError);
  node.hidden = !message;
}

const relayResultStyles = {
  paced: ["低频核验", "attention", 2],
  rate_limited: ["限流待重试", "attention", 2],
  failed: ["更新失败", "error", 0],
  unavailable: ["不可用", "error", 1],
  login_required: ["未登录", "attention", 2],
  permission_required: ["待授权", "attention", 2],
  disconnected: ["未连接", "attention", 2],
  models_pending: ["模型待确认", "attention", 3],
  unsupported: ["暂不支持", "muted", 4],
  added: ["新增", "change", 5],
  multiplier_changed: ["倍率变化", "change", 5],
  skipped: ["已跳过", "muted", 6],
  updated: ["已更新", "muted", 7],
};

function relayResultStyle(item) {
  if (item.kind === "station" && ["disconnected", "failed"].includes(item.status) &&
      ["login_required", "permission_required"].includes(item.code)) return relayResultStyles[item.code];
  return Object.hasOwn(relayResultStyles, item.status) ? relayResultStyles[item.status] : ["已处理", "muted", 7];
}

function relaySyncHasActiveWork(state) {
  return state?.status === "running" || (state?.status === "paused" && state.active_stations?.length > 0);
}

window.relaygaugeAutoResumeReady = () => !relaySyncHasActiveWork(relaySyncState) && !relaySyncStart;

function showStationSyncError(message) {
  const error = byId("station-sync-error");
  error.textContent = message;
  error.hidden = !message;
}

function renderRelaySyncButton() {
  const button = byId("relay-sync-start");
  const running = relaySyncState?.status === "running";
  button.disabled = running || Boolean(relaySyncStart) || (button.dataset.hasStations !== "true" && relaySyncState?.status !== "paused");
  button.textContent = running ? "更新中…" : relaySyncState?.status === "paused" ? "继续更新" : "立即更新";
}

function activeRelayStations(state) {
  if (Array.isArray(state?.active_stations)) return state.active_stations;
  return state?.current_station ? [{ station_name: state.current_station, group_name: state.current_group }] : [];
}

function relayAccessViews(state = relaySyncState) {
  return [...(state?.newapi_access || []), ...(state?.nexotoken_access || [])];
}

function applyRelaySyncState(state) {
  const previous = relaySyncState;
  // Start responses carry only the batch. Keep saved rows until the next status read.
  if (!state.browser_stations && previous?.browser_stations) state = { ...state, browser_stations: previous.browser_stations };
  if (!state.station_statuses && previous?.station_statuses) state = { ...state, station_statuses: previous.station_statuses };
  if (!state.newapi_access && previous?.newapi_access) state = { ...state, newapi_access: previous.newapi_access };
  if (!state.nexotoken_access && previous?.nexotoken_access) state = { ...state, nexotoken_access: previous.nexotoken_access };
  if (state.status === "running" && previous?.status !== "running") stationSyncErrors.clear();
  relaySyncState = state;
  const accessChanged = JSON.stringify(relayAccessViews(previous)) !== JSON.stringify(relayAccessViews(state));
  if (accessChanged && typeof activeStation !== "undefined" && activeStation && stationDialog.open) renderAccessEditor(activeStation);
  if (relayBrowserRun && (state?.job_id !== relayBrowserRun.job_id || state?.status !== "running")) {
    relayBrowserRun.controller.abort();
  }
  renderRelaySyncButton();
  showStationSyncError(state.status === "error" ? `更新失败：${state.error || "请稍后重试。"}` : "");
  if (typeof workspaceDataPage !== "undefined" && workspaceDataPage === "stations" && !stationDialog.open &&
      (accessChanged || previous?.job_id !== state?.job_id || previous?.processed !== state?.processed || previous?.status !== state?.status ||
        JSON.stringify(previous?.browser_stations) !== JSON.stringify(state?.browser_stations) ||
        JSON.stringify(previous?.paused_stations) !== JSON.stringify(state?.paused_stations) ||
        JSON.stringify(previous?.station_statuses) !== JSON.stringify(state?.station_statuses) ||
        JSON.stringify(activeRelayStations(previous)) !== JSON.stringify(activeRelayStations(state)) ||
        JSON.stringify(previous?.results) !== JSON.stringify(state?.results))) renderStationList();
  const previousProcessed = previous?.job_id === state?.job_id ? previous?.processed || 0 : 0;
  const page = typeof workspaceDataPage === "undefined" ? "stations" : workspaceDataPage;
  if ((!relaySyncHasActiveWork(state) && state.status !== "idle" &&
      (state.status !== previous?.status || state.job_id !== previous?.job_id)) ||
      (page === "stations" && state.processed > previousProcessed)) {
    return loadState();
  }
}

async function runRelayBrowserStation(task, owner, run, parallel) {
  const controller = parallel ? new AbortController() : run.controller;
  const signal = controller.signal;
  const runSignal = run.controller.signal;
  const abort = () => controller.abort(runSignal.reason);
  if (parallel) runSignal.addEventListener("abort", abort, { once: true });
  let heartbeatTimer;
  let heartbeatRead;
  let taskFinished = false;
  const scheduleHeartbeat = () => {
    heartbeatTimer = window.setTimeout(() => { heartbeatRead = heartbeat(); }, 8000);
  };
  const heartbeat = async () => {
    if (taskFinished || signal.aborted) return;
    try {
      const waiting = parallel && stationCooldowns.get(String(task.station_id));
      const cooldown = waiting && !waiting.paced && waiting.retry_until > Date.now() ? {
        retry_until: waiting.retry_until, processed_groups: waiting.processed_groups,
        total_groups: waiting.total_groups, recoveries: waiting.recoveries,
      } : undefined;
      const next = await request("/api/relay/sync/browser/claim", {
        ...owner, ...(cooldown ? { cooldown } : {}), ...(parallel ? { browser_parallel: true, connection_id: task.connection_id } : {}),
      }, { signal });
      if (next.task?.connection_id !== task.connection_id) controller.abort();
      else if (!taskFinished && !signal.aborted) scheduleHeartbeat();
    } catch {
      controller.abort();
    }
  };
  const stopHeartbeat = () => {
    taskFinished = true;
    window.clearTimeout(heartbeatTimer);
  };
  scheduleHeartbeat();
  try {
    let results;
    try {
      results = typeof window.relaygaugeBrowserBatch === "function"
        ? await window.relaygaugeBrowserBatch(task, { ...owner, signal, parallel })
        : [{ kind: "station", status: "disconnected", message: "浏览器同步组件未就绪，已跳过。" }];
    } catch (error) {
      signal.throwIfAborted();
      results = [{ kind: "station", status: "failed", message: error.message }];
    }
    stopHeartbeat();
    await heartbeatRead;
    signal.throwIfAborted();
    const finish = () => request("/api/relay/sync/browser/finish", {
      ...owner, connection_id: task.connection_id, results,
    }, { signal });
    try {
      await finish();
    } catch (error) {
      if (signal.aborted || (error.status && error.status < 500)) throw error;
      await finish();
    }
    await readRelaySync();
  } catch (error) {
    if (!signal.aborted) showActionMessage(`浏览器更新中断：${task.station_name} · ${error.message}`, true);
    if (!parallel) controller.abort();
  } finally {
    stopHeartbeat();
    runSignal.removeEventListener("abort", abort);
  }
}

async function runRelayBrowserSync(state, pageOwner, startSignal) {
  if (state?.status !== "running" || !state.job_id) return;
  if (relayBrowserRun?.controller.signal.aborted) await relayBrowserRun.finished;
  if (startSignal?.aborted || relayBrowserRun || relaySyncState?.job_id !== state.job_id || relaySyncState.status !== "running") return;
  let finishRun;
  const finished = new Promise((resolve) => { finishRun = resolve; });
  const run = { job_id: state.job_id, controller: new AbortController(), finished };
  relayBrowserRun = run;
  const signal = run.controller.signal;
  const parallel = state.browser_parallel === true;
  const owner = { job_id: run.job_id, owner: pageOwner };
  const claim = () => request("/api/relay/sync/browser/claim", {
    ...owner, ...(parallel ? { browser_parallel: true } : {}),
  }, { signal });
  const stations = new Map();
  try {
    while (!signal.aborted && relaySyncState?.job_id === run.job_id && relaySyncState.status === "running") {
      if (stations.size >= (parallel ? 3 : 1)) {
        await Promise.race(stations.values());
        continue;
      }
      const task = relaySyncState.browser_pending === false ? null : (await claim()).task;
      signal.throwIfAborted();
      if (task && !stations.has(task.connection_id)) {
        const work = runRelayBrowserStation(task, owner, run, parallel);
        stations.set(task.connection_id, work.finally(() => stations.delete(task.connection_id)));
        continue;
      }
      let retryTimer;
      try {
        await Promise.race([...stations.values(), new Promise((resolve) => {
          retryTimer = window.setTimeout(resolve, 1200);
        })]);
      } finally {
        window.clearTimeout(retryTimer);
      }
    }
  } catch (error) {
    if (!signal.aborted) showActionMessage(`浏览器更新中断：${error.message}`, true);
  } finally {
    run.controller.abort();
    await Promise.allSettled(stations.values());
    if (relayBrowserRun === run) relayBrowserRun = null;
    finishRun();
    await readRelaySync();
  }
}

function scheduleRelaySyncRead(state) {
  const page = typeof workspaceDataPage === "undefined" ? "stations" : workspaceDataPage;
  const delay = relaySyncHasActiveWork(state) || Object.values(state?.browser_stations || {}).some(item => item.running) ? 1200 : page === "stations" ? 30000 : 0;
  window.clearTimeout(relaySyncTimer);
  if (!delay || (typeof document !== "undefined" && document.visibilityState === "hidden")) return;
  relaySyncTimer = window.setTimeout(() => void readRelaySync(), delay);
}

function setWorkspaceDataPage(page) {
  const leftGroups = workspaceDataPage === "groups" && page !== "groups";
  if (leftGroups) {
    linkedGroupKey = undefined;
    pauseWorkbench();
  }
  workspaceDataPage = page;
  if (leftGroups) window.relaygaugeBellUpdate?.();
  if (page === "stations") {
    renderStationList();
    void window.relaygaugeDetectExtension?.();
  }
  window.clearTimeout(pollTimer);
  if (page === "overview" || page === "stations" || page === "groups") {
    if (document.visibilityState !== "hidden") void loadState();
  }
  if (page === "stations" || relaySyncHasActiveWork(relaySyncState)) {
    if (document.visibilityState !== "hidden") void readRelaySync();
  } else {
    window.clearTimeout(relaySyncTimer);
  }
}

async function readRelaySync() {
  const readNumber = ++relaySyncReadNumber;
  window.clearTimeout(relaySyncTimer);
  try {
    const state = await request("/api/relay/sync/status");
    if (readNumber !== relaySyncReadNumber) return;
    const refresh = applyRelaySyncState(state);
    scheduleRelaySyncRead(state);
    await refresh;
  } catch (error) {
    if (readNumber !== relaySyncReadNumber) return;
    showStationSyncError(`读取更新状态失败：${error.message}`);
    if (error.status !== 401) scheduleRelaySyncRead(relaySyncState);
  }
}

const batchResumes = new Map();
window.relaygaugeTakeResume = (owner, id) => {
  const entry = batchResumes.get(id);
  if (entry?.owner !== owner) return;
  batchResumes.delete(id);
  return entry.options;
};
window.relaygaugeResumeBatch = (id, options) => {
  if (relaySyncState?.status !== "completed" || !relaySyncState.results?.some(item =>
      item.station_id === id && ["paced", "rate_limited"].includes(item.status))) return false;
  void startRelaySync(id, options);
  return true;
};

const stationSyncErrors = new Map();
const startingAccessSyncs = new Set();

async function startRelaySync(stationId = 0, resumeOptions, sourceRow = stationId, resumeStation = false, forceFull = false) {
  if (relaySyncStart) return;
  stationSyncErrors.delete(sourceRow);
  relaySyncStart = new AbortController();
  const signal = relaySyncStart.signal;
  const button = byId("relay-sync-start");
  button.disabled = true;
  relaySyncReadNumber += 1;
  window.clearTimeout(relaySyncTimer);
  try {
    const owner = crypto.randomUUID();
    const parallel = await window.relaygaugeSupportsParallelBatch?.();
    signal.throwIfAborted();
    const retryBatch=relaySyncState;
    const state = await request("/api/relay/sync/start", { owner, ...(parallel ? { browser_parallel: true } : {}),
      ...(stationId ? { station_id: stationId, job_id: retryBatch.job_id } : {}),
      ...(resumeStation ? { resume_station: true, force_full: forceFull } : forceFull ? { force_full: true } : {}) }, { signal });
    signal.throwIfAborted();
    if (resumeOptions) batchResumes.set(stationId, { owner, options: resumeOptions });
    void applyRelaySyncState(state);
    relaySyncUpdates?.postMessage("started");
    if (state.browser_owned !== false) void runRelayBrowserSync(state, owner, signal);
    await readRelaySync();
  } catch (error) {
    if (signal.aborted) return;
    if (sourceRow) stationSyncErrors.set(sourceRow, error.message);
    else showStationSyncError(error.message);
    scheduleRelaySyncRead(relaySyncState);
  } finally {
    relaySyncStart = null;
    renderRelaySyncButton();
    if (typeof workspaceDataPage !== "undefined" && workspaceDataPage === "stations") renderStationList();
  }
}

function stopRelayBrowserSync() {
  relaySyncStart?.abort();
  relayBrowserRun?.controller.abort();
}

function createThumbnail(title) {
  const frame = element("iframe");
  frame.title = title;
  frame.tabIndex = -1;
  frame.loading = "lazy";
  frame.referrerPolicy = "no-referrer";
  frame.setAttribute("sandbox", "allow-scripts");
  frame.setAttribute("scrolling", "no");
  frame.setAttribute("aria-hidden", "true");
  frame.setAttribute("inert", "");
  return frame;
}

function createHistoryCard(run, row) {
  const node = element("li", "history-card");
  node.tabIndex = -1;
  const preview = element("div", "history-preview");
  const meta = element("div", "history-card-meta");
  const details = element("div", "run-meta");
  const model = element("span", "run-model");
  const time = element("time");
  const multiplier = element("span", "run-multiplier");
  details.append(model, time, multiplier);
  const metrics = element("dl", "run-metrics");
  const metricFields = [
    ["首字耗时", "首字耗时"],
    ["已用时间", "总耗时"],
    ["已接收字符", "正文字数"],
    ["最近输出", "输出 Token"],
  ].map(([runningLabel, finishedLabel]) => {
    const field = element("div");
    const label = element("dt");
    const value = element("dd");
    field.append(label, value);
    metrics.append(field);
    return { label, value, runningLabel, finishedLabel };
  });
  const footer = element("div", "history-card-footer");
  const status = element("span", "run-status");
  const judgment = element("span", "run-judgment");
  const detail = element("button", "button button-outline button-small", "请求详情");
  detail.type = "button";
  const open = element("button", "button button-outline button-small", "放大");
  open.type = "button";
  const retry = element("button", "button button-outline button-small history-detection-retry", "重试");
  retry.type = "button";
  retry.addEventListener("click", () => submitGeneration(row, card.run.model));
  footer.append(status, detail, open, retry);
  meta.append(details, footer, metrics, judgment);
  node.append(preview, meta);

  const card = { node, preview, model, time, multiplier, metrics, metricFields, status, judgment, detail, open, retry };
  open.addEventListener("click", () => openPreview(card.run));
  detail.addEventListener("click", () => void showRunDetails(card.run));
  preview.addEventListener("click", () => {
    if (card.run.status !== "success") return;
    open.focus({ preventScroll: true });
    openPreview(card.run);
  });
  updateHistoryCard(card, run);
  return card;
}

function durationLabel(milliseconds) {
  if (!Number.isFinite(milliseconds)) return "—";
  return `${durationFormat.format(milliseconds / 1000)} 秒`;
}

function renderHistoryCardMetrics(card, now = Date.now()) {
  const { metrics, status } = card.run;
  const running = status === "running";
  card.metrics.hidden = !metrics || !(running || status === "success" || status === "error" || status === "timeout");
  if (card.metrics.hidden) return;

  const elapsed = Number.isFinite(metrics.started_at_ms) ? Math.max(0, now - metrics.started_at_ms) : null;
  const lastOutput = Number.isFinite(metrics.last_output_at_ms) ? Math.max(0, now - metrics.last_output_at_ms) : null;
  const values = [
    durationLabel(metrics.first_text_ms),
    durationLabel(running ? elapsed : metrics.duration_ms),
    metrics.characters?.toLocaleString("zh-CN") ?? "—",
    running ? (lastOutput === null ? "—" : `${durationLabel(lastOutput)}前`) : metrics.output_tokens?.toLocaleString("zh-CN") ?? "—",
  ];
  for (const [index, { label, value, runningLabel, finishedLabel }] of card.metricFields.entries()) {
    const name = running ? runningLabel : finishedLabel;
    if (label.textContent !== name) label.textContent = name;
    if (value.textContent !== values[index]) value.textContent = values[index];
  }
}

function updateHistoryCard(card, run) {
  const previous = card.run;
  if (previous === run) return;
  card.run = run;
  card.node.dataset.status = run.status;
  card.model.textContent = run.model;
  const date = dateLabel(run.created_at);
  card.time.textContent = date;
  card.time.dateTime = run.created_at;
  const multiplier = multiplierLabel(run.group_multiplier);
  card.multiplier.textContent = multiplier;
  card.multiplier.hidden = !multiplier;
  const reviewable = run.status === "success" && run.group_id != null;
  card.status.textContent = run.status === "running" && run.metrics
    ? (Number.isFinite(run.metrics.first_text_ms) ? "正在生成" : "等待模型输出")
    : statusNames[run.status];
  card.status.dataset.status = run.status;
  card.judgment.textContent = reviewable ? judgmentNames[run.judgment] || "待判断" : "";
  card.judgment.dataset.judgment = run.judgment || "";
  card.judgment.hidden = !reviewable;
  renderHistoryCardMetrics(card);

  const title = `${runTitle(run)} · ${run.model} · ${date} · #${run.id}`;
  card.retry.setAttribute("aria-label", `重试 ${title}`);
  card.open.hidden = run.status !== "success";
  card.open.setAttribute("aria-label", `放大 ${title}`);

  if (run.status === "success") {
    if (previous?.status === "success") return;
    const frame = createThumbnail(title);
    frame.src = previewPath(run.id);
    card.preview.replaceChildren(frame);
  } else {
    if (previous?.status === run.status && previous?.error === run.error) return;
    if (run.status === "error" || run.status === "timeout") {
      const message = element("p", "run-error", run.error || "未生成作品。");
      message.tabIndex = 0;
      card.preview.replaceChildren(message);
    } else if (!previous) {
      const placeholder = element("span", "run-placeholder");
      placeholder.setAttribute("aria-hidden", "true");
      card.preview.replaceChildren(placeholder);
    }
  }
}

function generationCandidates(models) {
  // Dated snapshots (gpt-5-2026-01-01) share their base version.
  return gptCandidates(models).map(model => {
    const [, major, minor, suffix] = /^(?:chat)?gpt[ ._-]?(\d+)(?:[ ._-](?!\d{4}-)(\d+))?(.*)$/.exec(gptModelName(model));
    return { model, major: Number(major), minor: Number(minor || 0), astra: /^[ ._-]*astra\b/.test(suffix) };
  }).sort((a, b) => b.major - a.major || b.minor - a.minor || b.astra - a.astra)
    .map(item => item.model);
}

function enableGenerationPicker(row) {
  const { model, options } = row;
  let active;
  let query = "";

  function highlight(option) {
    active?.classList.remove("is-active");
    active = option;
    if (active) {
      active.classList.add("is-active");
      model.setAttribute("aria-activedescendant", active.id);
      active.scrollIntoView({ block: "nearest" });
    } else {
      model.removeAttribute("aria-activedescendant");
    }
  }

  function close() {
    highlight();
    options.hidden = true;
    model.setAttribute("aria-expanded", "false");
  }

  function show(filter = "") {
    if (model.disabled) return;
    highlight();
    query = filter.trim().toLowerCase();
    let found = false;
    for (const option of options.children) {
      option.hidden = !option.textContent.toLowerCase().includes(query);
      option.setAttribute("aria-selected", String(option.textContent === model.value));
      found ||= !option.hidden;
    }
    options.hidden = !found;
    options.scrollTop = 0;
    model.setAttribute("aria-expanded", String(found));
  }

  function select(value) {
    row.selection = value;
    showGenerationFeedback(row, "");
    renderGenerationControls(row);
  }

  row.closeOptions = close;
  row.updateOptions = candidates => {
    if (candidates.length === row.candidates.length && candidates.every((id, i) => id === row.candidates[i])) return;
    row.candidates = candidates;
    options.replaceChildren(...candidates.map((value, index) => {
      const option = element("div", "history-model-option", value);
      option.id = options.id + "-" + index;
      option.setAttribute("role", "option");
      option.addEventListener("click", () => {
        if (model.disabled) return;
        select(value);
        close();
      });
      return option;
    }));
    if (!options.hidden) show(query);
  };

  options.addEventListener("mousedown", event => event.preventDefault());
  model.addEventListener("focus", () => show());
  model.addEventListener("click", () => show());
  model.addEventListener("blur", close);
  model.addEventListener("input", () => {
    select(model.value);
    show(model.value);
  });
  model.addEventListener("keydown", event => {
    if (event.isComposing) return;
    if (event.key === "ArrowDown" || event.key === "ArrowUp") {
      event.preventDefault();
      if (options.hidden) show();
      const visible = [...options.children].filter(option => !option.hidden);
      if (!visible.length) return;
      const next = event.key === "ArrowDown" ? 1 : -1;
      const start = active ? visible.indexOf(active) : next > 0 ? -1 : 0;
      highlight(visible[(start + next + visible.length) % visible.length]);
    } else if (event.key === "Enter" && active) {
      event.preventDefault();
      active.click();
    } else if (event.key === "Escape" && !options.hidden) {
      event.preventDefault();
      close();
    }
  });
}

function createHistoryRow() {
  const node = element("li", "history-row");
  const label = element("div", "history-row-label");
  const picker = element("div", "history-model-picker");
  const caption = element("label", "", "生成模型");
  const model = element("input", "history-model");
  model.type = "search";
  model.placeholder = "选择或输入 GPT 模型";
  model.autocomplete = "off";
  model.spellcheck = false;
  const options = element("div", "history-model-options");
  options.id = `history-options-${++historyRowNumber}`;
  options.hidden = true;
  options.setAttribute("role", "listbox");
  options.setAttribute("aria-label", "可用生成模型");
  model.id = options.id + "-input";
  caption.htmlFor = model.id;
  model.setAttribute("role", "combobox");
  model.setAttribute("aria-controls", options.id);
  model.setAttribute("aria-expanded", "false");
  model.setAttribute("aria-autocomplete", "list");
  picker.append(caption, model, options);
  const defaultNote = element("p", "history-default-note");
  const saveDefault = element("button", "button button-text button-small", "设为默认");
  saveDefault.type = "button";
  const generate = element("button", "button button-primary button-small history-generate", "生成");
  generate.type = "button";
  const conclusion = element("p", "detection-conclusion");
  const workEmpty = element("p", "field-note", "该模型暂无作品");
  const buttons = element("div", "history-model-actions");
  buttons.append(generate);
  const feedback = element("p", "history-row-feedback");
  feedback.setAttribute("role", "status");
  feedback.hidden = true;
  label.append(picker, defaultNote, saveDefault, conclusion, workEmpty, buttons, feedback);

  const content = element("div", "history-row-content");
  const empty = element("p", "history-empty", "暂无作品");
  const track = element("ul", "history-track");
  track.id = `history-works-${++historyRowNumber}`;
  track.tabIndex = 0;
  const actions = element("div", "history-row-actions");
  const more = element("button", "button button-outline button-small");
  const collapse = element("button", "button button-text", "收起较早记录");
  for (const button of [more, collapse]) {
    button.type = "button";
    button.setAttribute("aria-controls", track.id);
  }
  actions.append(more, collapse);
  content.append(empty, track, actions);
  node.append(label, content);

  const row = {
    node, picker, model, options, candidates: [], defaultNote, saveDefault, generate, conclusion, workEmpty, feedback,
    empty, track, actions, more, collapse, cards: new Map(), limit: historyPageSize, target: null,
  };
  enableGenerationPicker(row);
  saveDefault.addEventListener("click", () => saveGenerationDefault(row));
  generate.addEventListener("click", () => submitGeneration(row));
  enableHistoryPaging(row);
  return row;
}

function enableHistoryPaging(row) {
  row.more.addEventListener("click", async () => {
    const index = row.limit;
    if (row.runs.length <= index && row.cursor) await readHistory(row, { more: true });
    if (!row.expanded || !watchingGroups() || row.runs.length <= index) return;
    row.limit = index + historyPageSize;
    renderHistoryCards(row);
    const card = row.cards.get(row.runs[index].id).node;
    card.focus({ preventScroll: true });
    card.scrollIntoView({ block: "nearest", inline: "start" });
  });
  row.collapse.addEventListener("click", () => {
    row.limit = historyPageSize;
    if (row.anchor) {
      row.cards.clear();
      row.track.replaceChildren();
      row.anchor = undefined;
      void readHistory(row);
    } else renderHistoryCards(row);
    row.track.scrollLeft = 0;
    row.more.focus({ preventScroll: true });
  });
}

function cancelHistory(row) {
  if (!row?.read) return;
  row.read.controller.abort();
  row.read = undefined;
  row.more.disabled = false;
}

function readHistory(row, { more = false, retry = true, refresh = false } = {}) {
  const key = `${historyVersion}:${row.anchor || ""}`;
  if (row.read?.key === key) return row.read.promise;
  cancelHistory(row);
  if (!more && row.loaded === key) return;
  const read = { key, controller: new AbortController() };
  row.read = read;
  row.more.disabled = true;
  const group = row.details.group_id;
  const path = `/api/workbench/history?group_id=${group}`;
  const { signal } = read.controller;
  read.promise = (async () => {
    try {
      let cursor = more ? row.cursor : "";
      const items = more ? [...row.history] : [];
      // Refresh only the portion already displayed; never splice two revisions.
      const count = more ? items.length + 1 : row.limit;
      do {
        const suffix = cursor ? `&cursor=${encodeURIComponent(cursor)}` : row.anchor ? `&anchor=${row.anchor}` : "";
        const page = await request(path + suffix, undefined, { signal, refresh });
        if (signal?.aborted || row.read !== read) return;
        items.push(...page.runs);
        cursor = page.cursor;
      } while (cursor && items.length < count);
      row.history = items;
      row.cursor = cursor;
      row.loaded = key;
      renderHistoryRow(row, row.details, row.configured);
      if (row.expanded) renderHistoryCards(row);
    } catch (error) {
      if (signal.aborted || row.read !== read) return;
      if (error.status === 409 && retry) {
        showGenerationFeedback(row, "作品历史已变化，正在重新加载。请重新选择更早记录。");
        row.loaded = row.read = undefined;
        return readHistory(row, { retry: false });
      }
      showGenerationFeedback(row, `读取作品失败。${error.message} 请刷新分组。`, true);
    } finally {
      if (row.read === read) {
        row.read = undefined;
        row.more.disabled = false;
      }
    }
  })();
  return read.promise;
}

function renderHistoryCards(row) {
  const visible = row.runs.slice(0, row.limit);
  const visibleIds = new Set(visible.map((run) => run.id));
  for (const [id, card] of row.cards) {
    if (visibleIds.has(id)) continue;
    card.node.remove();
    row.cards.delete(id);
  }

  let cursor = row.track.firstElementChild;
  for (const run of visible) {
    let card = row.cards.get(run.id);
    if (!card) {
      card = createHistoryCard(run, row);
      row.cards.set(run.id, card);
    } else {
      updateHistoryCard(card, run);
    }
    const retryable = run.status === "error" || run.status === "timeout";
    card.retry.hidden = !retryable || !row.configured || Boolean(row.configured.legacy);
    card.retry.disabled = card.retry.hidden || row.busy || row.relayUnavailable;
    // Inserting a new card before existing cards keeps their iframes playing.
    if (card.node === cursor) cursor = cursor.nextElementSibling;
    else row.track.insertBefore(card.node, cursor);
  }
  const remaining = row.runs.length - visible.length;
  row.more.textContent = "显示更早记录";
  row.more.hidden = !row.cursor && remaining === 0;
  row.collapse.hidden = !row.anchor && visible.length <= historyPageSize;
  row.collapse.textContent = row.anchor ? "返回最近作品" : "收起较早记录";
  row.actions.hidden = row.more.hidden && row.collapse.hidden;
  row.track.hidden = visible.length === 0;
  row.empty.hidden = visible.length > 0;
}

function generationDefault(group) {
  return group?.default_generation_model || group?.model || "";
}

function generationDefaultWarning(group) {
  const model = group?.default_generation_model;
  if (!model || group.models?.includes(model)) return "";
  return group.models?.length ? "当前列表未找到该默认模型。" : "暂无模型列表，无法确认默认模型是否可用。";
}

function renderGenerationControls(row) {
  const { station_id, group_id } = row.details;
  const configured = row.configured;
  const editable = configured && !configured.legacy;
  const current = generationDefault(configured);
  const value = row.selection ?? (groupDetectionModel && row.candidates.includes(groupDetectionModel) ? groupDetectionModel : current);
  if (row.model.value !== value) row.model.value = value;
  const model = row.candidates?.includes(value) ? value : value.trim();
  row.target = { station_id, group_id, model };
  const title = `${runTitle(row.details)} · ${model || "请选择模型"}`;
  const pending = pendingGenerations.get(group_id);
  row.busy = Boolean(pending) || activeGenerationGroups.has(group_id);
  const locked = !editable || row.busy || row.relayUnavailable || row.saving;
  const valid = isGPTModel(model);
  row.picker.hidden = !editable;
  row.model.disabled = Boolean(locked);
  if (locked) row.closeOptions();
  row.model.setAttribute("aria-label", `${runTitle(row.details)} 的生成模型`);
  const note = current ? (model === current ? "当前默认模型" : `默认模型：${current}`) : "尚未设置默认模型";
  const warning = generationDefaultWarning(configured);
  row.defaultNote.textContent = [note, warning, model && !valid ? "请输入 GPT 文本模型 ID。" : ""].filter(Boolean).join(" ");
  row.defaultNote.hidden = !editable;
  row.defaultNote.classList.toggle("is-error", Boolean(warning || (model && !valid)));
  row.saveDefault.hidden = !editable || !model || model === current;
  row.saveDefault.disabled = Boolean(locked || !valid || row.saveDefault.hidden);
  row.saveDefault.textContent = row.saving ? "正在保存…" : "设为默认";
  row.generate.hidden = !editable;
  row.generate.disabled = Boolean(locked || !valid);
  row.generate.textContent = row.busy ? (pending?.run?.status === "submitting" ? "正在提交…" : "任务进行中…") : "生成";
  row.generate.setAttribute("aria-label", `生成动画 · ${title}`);
  const hasWork = detectionConclusions.has(historyRowKey(station_id, group_id, model)) || row.runs.some((run) => run.model === model && run.status === "success");
  row.workEmpty.hidden = !editable || !valid || hasWork || !row.runs.length;
  const conclusion = detectionConclusions.get(historyRowKey(station_id, group_id, model));
  row.conclusion.textContent = conclusion ? detectionConclusionLabel(conclusion) : "";
  row.conclusion.dataset.judgment = conclusion?.judgment || "";
  row.conclusion.hidden = !conclusion;
}

async function saveGenerationDefault(row) {
  if (row.saveDefault.disabled) return;
  row.saving = true;
  showGenerationFeedback(row, "");
  renderGenerationControls(row);
  try {
    const saved = await request("/api/detection/default-model", row.target);
    row.configured.default_generation_model = saved.default_generation_model;
    row.selection = undefined;
    showGenerationFeedback(row, "已保存分组默认模型。");
    if (watchingGroups()) await loadState({ changed: true });
  } catch (error) {
    showGenerationFeedback(row, error.message, true);
  } finally {
    row.saving = false;
    renderGenerationControls(row);
  }
}

function showGenerationFeedback(row, message, isError = false) {
  row.feedback.textContent = message;
  row.feedback.classList.toggle("is-error", isError);
  row.feedback.hidden = !message;
}

async function submitGeneration(row, model = row.target.model) {
  if (row.busy || row.relayUnavailable || !row.configured || row.configured.legacy || !isGPTModel(model)) return;
  const target = { ...row.target, model };
  const groupId = target.group_id;
  const { station_name, group_name } = row.details;
  const run = {
    id: null, status: "submitting", created_at: new Date().toISOString(),
    station_id: target.station_id, station_name,
    group_id: groupId, group_name, group_multiplier: row.configured.multiplier,
    model,
  };
  const pending = { run, previousRuns: row.runs, refreshFrom: Infinity };
  pendingGenerations.set(groupId, pending);
  showActionMessage("");
  showGenerationFeedback(row, "");
  const previousLimit = row.limit;
  renderHistory();
  const addedSlots = row.limit - previousLimit;
  row.track.scrollLeft = 0;
  let result;
  try {
    result = await request("/api/detection/runs", target);
  } catch (error) {
    pending.run = null;
    pending.refreshFrom = stateRequestNumber + 1;
    row.limit = Math.max(historyPageSize, row.limit - addedSlots);
    if (error.code !== "group_run_active") pendingGenerations.delete(groupId);
    renderHistory();
    if (row.node.isConnected && row.target) showGenerationFeedback(row, error.message, true);
    else showActionMessage(error.message, true);
    if (watchingGroups()) await loadState({ changed: true });
    if (!row.node.isConnected || !row.target || row.relayUnavailable) showActionMessage(error.message, true);
    return;
  }
  const [id] = result.ids;
  const confirmed = runs.find((item) => item.id === id);
  const card = row.cards.get(run.id);
  if (card) {
    row.cards.delete(run.id);
    row.cards.set(id, card);
  }
  pending.run = confirmed ?? { ...run, id, status: "accepted" };
  pending.refreshFrom = stateRequestNumber + 1;
  renderHistory();
  if (row.node.isConnected && row.target) showGenerationFeedback(row, "已提交生成任务。");
  if (watchingGroups()) await loadState({ changed: true });
}

function compareHistoryGroups(left, right) {
  const leftMultiplier = parseMultiplier(left.multiplier) ?? parseMultiplier(left.declared_multiplier) ?? Infinity;
  const rightMultiplier = parseMultiplier(right.multiplier) ?? parseMultiplier(right.declared_multiplier) ?? Infinity;
  if (leftMultiplier !== rightMultiplier) return leftMultiplier - rightMultiplier;
  if (left.station_id !== right.station_id) return left.station_id - right.station_id;
  const leftGroup = left.group_id ?? Infinity;
  const rightGroup = right.group_id ?? Infinity;
  return leftGroup === rightGroup ? 0 : leftGroup - rightGroup;
}

function stationWebsite(value) {
  if (!value) return "";
  try {
    const url = new URL(value);
    if ((url.protocol === "https:" || url.protocol === "http:") && !url.username && !url.password) return url.href;
  } catch {
    return "";
  }
  return "";
}

function renderStationName(group, name, website) {
  if (group.station.textContent === name && group.website === website) return;
  group.website = website;
  if (!website) {
    group.station.textContent = name;
    return;
  }
  const link = element("a", "history-station-link", name);
  link.href = website;
  link.target = "_blank";
  link.rel = "noopener noreferrer";
  link.setAttribute("aria-label", `${name}（在新标签页打开官网）`);
  group.station.replaceChildren(link);
}

function historyGroupKey({ station_id, group_id }) {
  return JSON.stringify([station_id, group_id ?? null]);
}

function createHistoryGroup() {
  const node = element("li", "history-group-entry");
  const header = element("div", "history-group-header");
  const title = element("h3", "history-group-line");
  const station = element("span", "history-station");
  const name = element("span", "history-group-name");
  const unavailable = element("span", "relay-unavailable-badge", "不可用");
  const multiplier = element("strong", "history-ranking-value");
  const source = element("span", "history-ranking-source");
  const samples = element("span", "history-ranking-samples");
  const ranking = element("p", "history-ranking");
  const requests = element("button", "button button-text button-small", "查看请求");
  requests.type = "button";
  const identity = element("div", "history-identity");
  const toggle = element("button", "history-toggle");
  const actions = element("div", "history-group-actions");
  const detect = element("button", "button button-outline button-small history-group-detect", "检测");
  toggle.type = detect.type = "button";
  const metrics = element("dl", "history-group-metrics");
  const metricValues = new Map();
  const cacheCoverage = element("small", "history-cache-coverage");
  for (const [key, label] of [
    ["success_rate", "成功率"], ["avg_first_byte_ms", "平均首字耗时"], ["avg_duration_ms", "平均完整耗时"],
    ["output_tps", "平均输出速度"], ["cache_rate", "缓存命中率"],
  ]) {
    const item = element("div", "history-group-metric");
    const description = element("dd");
    const value = element("span");
    description.append(value);
    if (key === "cache_rate") description.append(cacheCoverage);
    if (key === "avg_duration_ms") description.title = "仅统计成功请求";
    item.append(element("dt", "", label), description);
    metrics.append(item);
    metricValues.set(key, value);
  }
  const latest = element("div", "history-latest");
  const latestWork = element("div", "history-latest-work");
  const latestButton = element("button", "history-latest-open");
  latestButton.type = "button";
  const latestFrame = createThumbnail("作品缩略图");
  const latestModel = element("span");
  const latestTime = element("time");
  const latestMeta = element("span", "history-latest-meta");
  latestMeta.append(latestModel, latestTime);
  latestButton.append(latestMeta);
  latestWork.append(latestFrame, latestButton);
  const judgment = element("span", "history-judgment");
  const passed = element("span", "history-passed-count");
  const result = element("div", "history-result");
  result.append(judgment, passed);
  latest.append(result, latestWork);
  const models = element("ul", "history-group-models");
  models.id = `history-models-${++historyRowNumber}`;
  models.hidden = true;
  toggle.setAttribute("aria-controls", models.id);
  toggle.setAttribute("aria-expanded", "false");
  title.append(station, name, unavailable);
  identity.append(toggle, title);
  const quote = element("button", "button button-text button-small");
  quote.type = "button";
  quote.addEventListener("click", () => window.relaygaugeSyncQuote?.(group.requestGroup.station_id));
  ranking.append(multiplier, source, samples, quote);
  actions.append(requests, detect);
  header.append(identity, ranking, metrics, latest, actions);
  node.append(header, models);
  const group = {
    node, station, name, unavailable, ranking, multiplier, source, samples, quote, models, toggle, detect,
    metrics, metricValues, cacheCoverage, requests, judgment, passed, latestButton, latestFrame, latestModel, latestTime, latestWork,
  };
  detect.addEventListener("click", () => openWorkspaceDetection?.(group.row.target, detect));
  requests.addEventListener("click", () => openWorkspaceGroupRequests?.(
    group.requestGroup, rankingModel.value, rankingPeriod.value || "7d", rankingFrom, rankingExcludeFailed.checked, requests,
  ));
  latestButton.addEventListener("click", () => openPreview(group.recentWork));
  toggle.addEventListener("click", () => {
    models.hidden = !models.hidden;
    const row = group.row;
    if (!models.hidden && groupDetectionModel && row.candidates.includes(groupDetectionModel)) {
      row.selection = groupDetectionModel;
      renderGenerationControls(row);
    }
    if (models.hidden) {
      row.limit = historyPageSize;
      if (row.anchor) {
        row.anchor = row.loaded = row.cursor = undefined;
        row.history = [];
        renderHistoryRow(row, row.details, row.configured);
      }
    }
    renderGroupExpansion(group);
  });
  return group;
}

function renderGroupExpansion(group, refresh = false) {
  const expanded = !group.models.hidden;
  group.toggle.setAttribute("aria-expanded", String(expanded));
  group.toggle.title = expanded ? "收起历史" : "展开历史";
  group.toggle.setAttribute("aria-label", `${group.toggle.title} · ${group.station.textContent} · ${group.name.textContent}`);
  const row = group.row;
  if (!row) return;
  row.expanded = expanded;
  if (!expanded || group.node.hidden) {
    cancelHistory(row);
    row.closeOptions();
    // Unmount sandboxed previews while the group is collapsed.
    if (row.cards.size) {
      row.track.replaceChildren();
      row.cards.clear();
    }
    return;
  }
  if (watchingGroups()) void readHistory(row, { refresh });
  renderHistoryCards(row);
}

function renderRankingModelOptions(configuredGroups) {
  const selected = rankingModel.value || "";
  const modelNames = new Set([selected, ...rankingModels, ...workFilter.models]);
  for (const { model, models } of configuredGroups.values()) {
    modelNames.add(model);
    for (const candidate of gptCandidates(models)) modelNames.add(candidate);
  }
  for (const run of runs) modelNames.add(run.model);
  const options = [...modelNames].filter(Boolean).sort();
  if (options.length === shownRankingModels.length && options.every((model, index) => model === shownRankingModels[index])) return;
  shownRankingModels = options;
  rankingModel.replaceChildren(new Option("全部模型", ""), ...options.map((model) => new Option(model, model)));
  rankingModel.value = selected;
}

function showRankingStatus(message, failed = false) {
  const status = byId("history-ranking-status");
  status.textContent = message;
  status.hidden = !message;
  status.classList.toggle("is-error", failed);
  rankingRetry.hidden = !failed;
}

function cancelPageWorks() {
  detailRequest?.abort();
  for (const { row } of historyGroups.values()) cancelHistory(row);
  summaryRequest?.abort();
  summaryRequest = undefined;
}

function invalidateGroupRankings() {
  window.clearTimeout(rankingTimer);
  showRankingStatus("");
  rankingController?.abort();
  rankingController = undefined;
  rankingCompleted = undefined;
  rankingRead = undefined;
  rankingGroups = null;
  rankingModels = [];
  rankingFrom = undefined;
  rankingTotal = undefined;
  rankingSnapshot = undefined;
}

function loadGroupRankings({ page, locate, refresh = false, size = rankingPageSize } = {}) {
  if (!watchingGroups()) return Promise.resolve(false);
  const period = encodeURIComponent(rankingPeriod.value || "7d");
  const model = rankingModel.value ? `&model=${encodeURIComponent(rankingModel.value)}` : "";
  const excludeFailed = rankingExcludeFailed.checked ? "&exclude_failed=true" : "";
  const selection = groupDetectionFilter ? `&group_ids=${[...groupDetectionFilter].map(key => JSON.parse(key)[1]).join(",")}` : "";
  const query = `period=${period}${model}${excludeFailed}${selection}`;
  const filtersChanged = rankingQuery !== query;
  const requestedPage = filtersChanged ? 1 : page ?? rankingPage;
  let path = `${query}&page=${requestedPage}&page_size=${size}`;
  if (page && rankingSnapshot && !filtersChanged && !refresh) path += `&snapshot=${encodeURIComponent(rankingSnapshot)}`;
  if (locate) path += `&locate_group=${encodeURIComponent(locate)}`;
  if (!refresh && rankingCompleted?.path === path) return Promise.resolve(true);
  rankingCompleted = undefined;
  if (rankingController?.path === path && (!refresh || rankingController.refresh)) return rankingRead;
  rankingController?.abort();
  const changingPage = serverRankings && (resumeGroups || filtersChanged || page !== undefined || locate !== undefined || rankingGroups === null);
  if (changingPage) cancelPageWorks();
  const controller = Object.assign(new AbortController(), { path, refresh, size, changingPage });
  rankingController = controller;
  rankingRound = stateRequestNumber;
  if (filtersChanged) {
    rankingPage = 1;
    // Never fall back to a locally assembled page while replacing a server page.
    if (rankingTotal !== undefined) rankingTotal = 0;
    rankingSnapshot = undefined;
    rankingGroups = null;
    for (const group of historyGroups.values()) group.models.hidden = true;
  }
  rankingQuery = query;
  window.clearTimeout(rankingTimer);
  showRankingStatus("");
  if (rankingGroups === null) {
    rankingTimer = window.setTimeout(() => {
      if (rankingController === controller) showRankingStatus("正在读取分组倍率排名…");
    }, 150);
  }
  if (filtersChanged && hasLoaded) renderHistory();
  rankingRead = readGroupRankings(path, controller, requestedPage);
  return rankingRead;
}

let originalGroupSelections, linkedGroupKey;

function selectRankingModel(model) {
  // Assigning a value not yet in a native select silently clears it.
  if (model && !shownRankingModels.includes(model)) {
    rankingModel.append(new Option(model, model));
    shownRankingModels.push(model);
  }
  rankingModel.value = model;
}

function setGroupDetectionScope({ model = "", targets, context = "", period } = {}) {
  if (!originalGroupSelections) {
    originalGroupSelections = new Map([...historyGroups].map(([key, group]) => [key, group.row?.selection]));
  }
  groupDetectionModel = model;
  groupDetectionFilter = targets ? new Set(targets.map(historyGroupKey)) : null;
  selectRankingModel(model);
  rankingExcludeFailed.checked = false;
  if (period) rankingPeriod.value = period;
  const note = byId("groups-detection-context");
  note.textContent = context;
  note.hidden = !context;
  return loadGroupRankings();
}

function clearGroupDetectionScope() {
  groupDetectionModel = "";
  groupDetectionFilter = null;
  const note = byId("groups-detection-context");
  note.textContent = "";
  note.hidden = true;
  if (originalGroupSelections) {
    for (const [key, group] of historyGroups) {
      if (group.row) group.row.selection = originalGroupSelections.get(key);
    }
    originalGroupSelections = undefined;
  }
  invalidateGroupRankings();
}

async function focusGroupDetectionTarget(target, focusModel = true) {
  if (stateReadPromise) await stateReadPromise;
  if (rankingRead && !await rankingRead) return false;
  if (!watchingGroups()) return false;
  const key = historyGroupKey(target);
  if (!historyGroupPage.has(key) && target.group_id) {
    if (target.run_id && groupDetectionFilter && !groupDetectionFilter.has(key)) {
      if (!await setGroupDetectionScope({ model: target.model, targets: [target], context: "正在定位通知中的作品。" })) return false;
    } else {
      // A filtered-out target has no page in the old snapshot. Locate it in
      // the new scope directly, without mounting or reading page one first.
      const hidden = target.run_id && rankingExcludeFailed.checked && workFilter.failed.includes(target.group_id);
      if (hidden) rankingExcludeFailed.checked = false;
      if (target.run_id) linkedGroupKey = key;
      if ((rankingSnapshot || target.run_id) && !await loadGroupRankings({ locate: target.group_id })) return false;
      if (target.run_id && rankingSnapshot && !historyGroupPage.has(key) && rankingExcludeFailed.checked) {
        rankingExcludeFailed.checked = false;
        if (!await loadGroupRankings({ locate: target.group_id })) return false;
      }
    }
  }
  if (!watchingGroups()) return false;
  const targetPage = historyGroupPage.get(key);
  if (targetPage && targetPage !== rankingPage) {
    rankingPage = targetPage;
    renderHistory();
  }
  const group = historyGroups.get(key);
  if (!targetPage || !group || !group.row) {
    if (target.run_id) showActionMessage("该通知对应的分组已不可用，请刷新分组。", true);
    const note = byId("groups-detection-context");
    if (group && !group.row) {
      note.textContent = "此分组暂时无法生成检测作品。";
      note.hidden = false;
    }
    return false;
  }
  group.row.selection = target.model || group.row.selection;
  renderGenerationControls(group.row);
  group.models.hidden = false;
  group.toggle.setAttribute("aria-expanded", "true");
  if (target.run_id) {
    const index = group.row.runs.findIndex(run => run.id === target.run_id);
    if (index < 0) group.row.anchor = target.run_id;
    group.row.limit = Math.max(historyPageSize, index + 1);
  }
  renderGroupExpansion(group);
  await group.row.read?.promise;
  if (!watchingGroups() || !group.row.expanded || historyGroups.get(key) !== group) return false;
  if (target.run_id && !group.row.cards.has(target.run_id)) {
    showActionMessage("暂时无法定位该测试，请刷新分组后重试。", true);
    return false;
  }
  group.node.scrollIntoView?.({ block: "center" });
  if (group.row.relayUnavailable) {
    const note = byId("groups-detection-context");
    note.textContent = "此分组暂不可用，仍可查看历史作品。";
    note.hidden = false;
  }
  requestAnimationFrame(() => {
    if (!watchingGroups() || group.models.hidden || historyGroups.get(key) !== group) return;
    const card = group.row.cards.get(target.run_id);
    if (card) {
      card.node.scrollIntoView?.({ block: "nearest", inline: "center" });
      (card.retry.disabled ? card.preview.firstElementChild : card.retry)?.focus({ preventScroll: true });
      return;
    }
    const targetControl = focusModel && !group.row.model.disabled ? group.row.model : group.toggle;
    targetControl.focus({ preventScroll: true });
  });
  return true;
}

async function readGroupRankings(query, controller, requestedPage) {
  try {
    const result = await request(`/api/group-rankings?${query}`, undefined, { signal: controller.signal, refresh: controller.refresh });
    if (controller.signal.aborted) return;
    controller.changingPage = false;
    rankingSnapshot = result.snapshot;
    serverRankings = Boolean(rankingSnapshot);
    rankingTotal = rankingSnapshot ? result.total : undefined;
    rankingPage = result.page ?? requestedPage;
    rankingGroups = result.groups ?? [];
    rankingModels = result.models ?? [];
    rankingFrom = result.from;
    showRankingStatus(result.as_of ? `更新于 ${dateLabel(result.as_of)}` : "");
    if (rankingSnapshot) {
      rankingCompleted = controller;
      window.setTimeout(() => { if (rankingCompleted === controller) rankingCompleted = undefined; }, 0);
      if (controller.size !== rankingPageSize) saveRankingSize(controller.size);
      rankingRetry.textContent = "刷新排名";
      rankingRetry.hidden = false;
    }
    renderHistory(controller.refresh);
    return true;
  } catch (error) {
    if (!controller.signal.aborted) {
      byId("history-page-size").value = String(rankingPageSize);
      if (error.status === 409) {
        controller.changingPage = false;
        rankingGroups = [];
        rankingPage = 1;
        rankingSnapshot = undefined;
        rankingTotal = 0;
        renderHistory();
      }
      const previous = rankingGroups === null || error.status === 409 ? "" : "当前显示上次结果。";
      showRankingStatus(`读取分组倍率排名失败。${previous}${error.message}`, true);
    }
  } finally {
    if (rankingController === controller) {
      window.clearTimeout(rankingTimer);
      rankingController = undefined;
      rankingRead = undefined;
      if ((rankingGroups === null || controller.changingPage) && watchingGroups()) renderHistory();
    }
  }
}

function loadPageSummary(ids, refresh) {
  if (!watchingGroups() || !workVersions || !ids.length || rankingController && rankingGroups === null) {
    summaryRequest?.abort();
    summaryRequest = undefined;
    return;
  }
  const model = rankingModel.value ? `&model=${encodeURIComponent(rankingModel.value)}` : "";
  const path = `/api/workbench/summary?groups=${ids.join(",")}${model}`;
  const key = `${historyVersion}:${path}`;
  if (summaryRequest?.key === key) return;
  summaryRequest?.abort();
  summaryRequest = undefined;
  if (summaryKey === key) return;
  const controller = new AbortController();
  controller.key = key;
  summaryRequest = controller;
  request(path, undefined, { signal: controller.signal, refresh }).then(data => {
    if (controller.signal.aborted) return;
    summaryKey = key;
    runs = [...workVersions.runs, ...data.runs].sort(compareRunsNewestFirst);
    groupConclusions = new Map((data.groups || []).map(item => [item.group_id, item]));
    detectionConclusions = new Map((data.detection_conclusions || []).map(item => [historyRowKey(item.station_id, item.group_id, item.model), item]));
    renderHistory();
    byId("history-updated").textContent = `更新于 ${dateLabel(Date.now())}`;
  }).catch(error => {
    if (!controller.signal.aborted) showActionMessage(`读取作品摘要失败。${error.message} 请刷新分组。`, true);
  }).finally(() => {
    if (summaryRequest === controller) summaryRequest = undefined;
  });
}

function renderHistory(refresh = false) {
  // Never synthesize a replacement page from configuration while the server
  // is resolving membership. Keep mounted rows for scroll/focus restoration.
  if (rankingController?.changingPage && rankingGroups !== null) return;
  if (serverRankings && rankingQuery && rankingGroups === null) {
    historyGroupPage.clear();
    byId("history-count").textContent = "";
    byId("history-placeholder").hidden = true;
    historyList.hidden = byId("history-pagination").hidden = true;
    return;
  }
  if (resumeGroups && watchingGroups()) return;
  const paged = rankingTotal !== undefined;
  const configuredGroups = new Map();
  const websites = new Map();
  const directory = new Map((rankingGroups ?? []).map((group) => [historyGroupKey(group), { ...group, runs: [] }]));
  // Configuration and work updates may enrich, but never repopulate, a server page.
  function groupFor(item) {
    const key = historyGroupKey(item);
    if (!paged && !directory.has(key)) {
      directory.set(key, { ...item, multiplier: null, source: rankingGroups ? "unknown" : undefined, runs: [] });
    }
    return directory.get(key);
  }
  const model = rankingModel.value;
  for (const station of stations) {
    websites.set(station.id, stationWebsite(station.official_url));
    for (const group of stationGroups(station)) {
      const details = {
        station_id: station.id, group_id: group.id, station_name: station.name, group_name: group.name,
      };
      groupFor(details);
      configuredGroups.set(historyGroupKey(details), group);
    }
  }
  for (const archived of workFilter.archived) {
    const group = groupFor(archived);
    if (group) group.archived = true;
  }
  for (const run of runs) directory.get(historyGroupKey(run))?.runs.push(run);
  for (const { run, previousRuns } of pendingGenerations.values()) {
    if (!run) continue;
    const group = groupFor(run);
    if (!group) continue;
    if (run.status === "submitting") {
      // A poll may see the new run before the POST returns its ID.
      group.runs = [run, ...previousRuns];
    } else if (!group.runs.some((item) => item.id === run.id)) {
      group.runs.unshift(run);
    }
  }
  for (const [key, group] of historyGroups) {
    if (directory.has(key)) continue;
    cancelHistory(group.row);
    group.node.remove();
    setGroupPreview(group.latestFrame, null);
    historyGroups.delete(key);
  }

  // Keep the picker and visible works mounted across polls.
  const groups = paged ? directory :
    [...directory].filter(([key]) => key === linkedGroupKey || groupDetectionFilter?.has(key) || !configuredGroups.get(key)?.relay_unavailable)
    .sort(([, left], [, right]) => compareHistoryGroups(left, right));
  historyGroupPage.clear();
  for (const [key, group] of historyGroups) {
    group.node.hidden = true;
    if (configuredGroups.get(key)?.relay_unavailable && key !== linkedGroupKey && !groupDetectionFilter?.has(key)) cancelHistory(group.row);
  }
  let cursor = historyList.firstElementChild;
  const visibleGroups = [];
  const failed = new Set(workFilter.failed);
  let visibleCount = 0;
  const firstVisible = (rankingPage - 1) * rankingPageSize;
  if (paged) visibleCount = firstVisible;
  const lastVisible = rankingPage * rankingPageSize;
  for (const [key, details] of groups) {
    const configured = configuredGroups.get(key);
    const inScope = configured || details.archived || details.total !== undefined || (!model && !rankingExcludeFailed.checked);
    const hideFailed = rankingExcludeFailed.checked && failed.has(details.group_id);
    const eligible = paged || (inScope && !hideFailed && (!groupDetectionFilter || groupDetectionFilter.has(key)));
    if (eligible) historyGroupPage.set(key, Math.floor(visibleCount / rankingPageSize) + 1);
    const visible = eligible && visibleCount >= firstVisible && visibleCount < lastVisible;
    if (eligible) visibleCount++;
    if (visible && details.group_id) visibleGroups.push(details.group_id);
    if (!visible && !historyGroups.has(key)) continue;
    const group = historyGroups.get(key) ?? createHistoryGroup();
    historyGroups.set(key, group);
    group.node.hidden = !visible;
    if (!visible && group.models.hidden && eligible) continue;
    renderHistoryGroup(group, details, configured, model, websites.get(details.station_id) || "", refresh);
    if (group.node === cursor) cursor = cursor.nextElementSibling;
    else historyList.insertBefore(group.node, cursor);
  }
  renderRankingModelOptions(configuredGroups);
  if (paged) visibleCount = rankingTotal;
  historyList.hidden = visibleCount === 0;
  const count = byId("history-count");
  if (count.textContent !== String(visibleCount)) count.textContent = String(visibleCount);
  const placeholder = byId("history-placeholder");
  placeholder.textContent = rankingExcludeFailed.checked ? "此范围内没有未判定或判定过关的分组。" :
    model ? "暂无对应分组。" : "导入中转站的 GPT 分组后，即可在对应行生成动画。";
  placeholder.hidden = visibleCount > 0;

  rankingVisibleCount = visibleCount;
  const pageCount = Math.max(1, Math.ceil(visibleCount / rankingPageSize));
  if (rankingPage > pageCount) {
    if (paged) return void loadGroupRankings({ page: pageCount });
    rankingPage = pageCount;
    return renderHistory();
  }
  loadPageSummary(visibleGroups, refresh);
  const pagination = byId("history-pagination");
  pagination.hidden = visibleCount === 0;
  byId("history-pagination-count").textContent = visibleCount ? `${(rankingPage - 1) * rankingPageSize + 1}–${Math.min(rankingPage * rankingPageSize, visibleCount)} / 共 ${visibleCount} 条` : "共 0 条";
  byId("history-pagination-page").textContent = `第 ${rankingPage} / ${pageCount} 页`;
  const pageSize = byId("history-page-size");
  pageSize.value = String(rankingPageSize);
  const firstPage = byId("history-page-first");
  const lastPage = byId("history-page-last");
  firstPage.hidden = pageCount < 3;
  lastPage.hidden = pageCount < 3;
  firstPage.disabled = rankingPage <= 1;
  lastPage.disabled = rankingPage >= pageCount;
  byId("history-page-previous").disabled = rankingPage <= 1;
  byId("history-page-next").disabled = rankingPage >= pageCount;
  byId("history-page-input").max = String(pageCount);

  const progress = byId("history-progress");
  const active = new Map(runs.filter((run) => activeRunStatuses.has(run.status)).map((run) => [run.group_id, run]));
  for (const { run } of pendingGenerations.values()) {
    if (run && !active.has(run.group_id) && ["accepted", "submitting"].includes(run.status)) active.set(run.group_id, run);
  }
  const summary = byId("history-progress-summary");
  const progressLabels = [...active.values()].map((run) => `${runTitle(run)} · ${run.model} · ${statusNames[run.status] || run.status}`);
  for (const demand of pelicanDemands) {
    const group = directory.get(historyGroupKey(demand));
    const title = group ? runTitle(group) : `分组 #${demand.group_id}`;
    progressLabels.push([title, demand.model, "待测", pelicanReasonLabel(demand.reasons)].filter(Boolean).join(" · "));
  }
  const queued = [...active.values()].filter((run) => ["accepted", "submitting", "queued"].includes(run.status)).length;
  const running = [...active.values()].filter((run) => run.status === "running").length;
  summary.textContent = [pelicanDemands.length && `${pelicanDemands.length} 个组合待测`, queued && `${queued} 个任务排队中`, running && `${running} 个任务生成中`].filter(Boolean).join(" · ");
  byId("detection-job-list").replaceChildren(...progressLabels.map((label) => element("li", "", label)));
  progress.hidden = progressLabels.length === 0;
  detectionView?.render();
}

function renderHistoryGroup(group, details, configured, model, website, refresh) {
  renderStationName(group, details.station_name, website);
  if (details.directory_only) details.total = undefined;
  group.name.textContent = runGroupName(details);
  group.unavailable.hidden = !configured?.relay_unavailable;
  group.unavailable.title = configured?.relay_unavailable ? "远端分组已下架或撤销访问权限，立即更新后可恢复" : "";
  const rankedMultiplier = parseMultiplier(details.multiplier);
  group.multiplier.textContent = rankedMultiplier === null ? "—" : `×${rankingNumberFormat.format(rankedMultiplier)}`;
  group.multiplier.title = rankedMultiplier === null ? "暂无有效样本" : `计算倍率 ${rankedMultiplier}×${details.ranking_cache_rate == null ? "" : ` · 缓存率 ${(details.ranking_cache_rate * 100).toFixed(1)}%`}`;
  group.ranking.hidden = Boolean(details.directory_only) || (!details.source && details.declared_multiplier == null);
  group.source.textContent = rankedMultiplier === null && details.declared_multiplier != null ? "标称倍率 · 暂无有效样本" : rankedMultiplier === null ? "缺少报价" : `计算倍率 · 80% 基准${details.ranking_cache_rate == null ? "" : ` · 样本缓存率 ${formatRelayPercent(details.ranking_cache_rate)}`}`;
  if (group.declared) group.declared.remove();
  group.declared = element("span", "history-ranking-declared", details.declared_multiplier == null ? "标称倍率 —" : `标称倍率 ×${rankingNumberFormat.format(details.declared_multiplier)}`);
  group.ranking.insertBefore(group.declared, group.samples);
  group.samples.textContent = details.total === undefined ? "" : `有效样本 ${details.estimated_count ?? 0} / ${details.total} 笔`;
  group.samples.hidden = details.total === undefined;
  group.requests.hidden = details.total === undefined;
  group.requests.setAttribute("aria-label", `查看 ${details.station_name} ${runGroupName(details)} 的请求`);
  group.requestGroup = details;
  group.quote.hidden = !details.station_id || details.total === undefined;
  const quoteTime = details.quote_updated_at ? new Date(details.quote_updated_at).toLocaleString("zh-CN") : "更新时间未知";
  const quoteValue = details.declared_multiplier == null ? "未知" : details.declared_multiplier + "×";
  const quoteState = window.relaygaugeQuoteStatus?.(details.station_id);
  group.quote.textContent = (quoteState?.deviation ? "报价可能已变化 · 核查" : quoteState?.overdue ? "待核查报价" : "核查报价");
  group.quote.disabled = Boolean(quoteState?.running);
  group.quote.title = "核查站点报价，上次更新 " + quoteTime;
  group.quote.setAttribute("aria-label", group.quote.title);
  if (!group.quote.hidden && details.quote_updated_at) group.quote.textContent += " · " + stationTimeLabel(Date.parse(details.quote_updated_at));
  group.metrics.hidden = details.total === undefined;
  for (const [key, value] of group.metricValues) {
    const amount = details[key];
    let text = "—";
    if (Number.isFinite(amount)) {
      if (key === "success_rate" || key === "cache_rate") {
        text = formatRelayPercent(amount);
      } else if (key === "output_tps") {
        text = formatRelayOutputSpeed(amount);
      } else {
        text = durationLabel(amount);
      }
    }
    if (value.textContent !== text) value.textContent = text;
  }
  group.cacheCoverage.textContent = details.total === undefined ? "" : `${details.cache_samples ?? 0} / ${details.total} 笔`;
  if (!group.row && (configured || details.archived || details.runs.length)) {
    group.row = createHistoryRow();
    group.models.append(group.row.node);
  }
  if (group.row) renderHistoryRow(group.row, details, configured);

  // The ranking scope affects the header, never the contents of the history track.
  const passed = [...detectionConclusions.values()].filter(item => item.group_id === details.group_id && item.judgment === "pass");
  const latestConclusion = groupConclusions.get(details.group_id);
  const candidates = details.runs.filter(run => !model || model === run.model);
  const latestAttempt = candidates[0];
  const latestWork = candidates.find(run => run.status === "success");
  const visible = Boolean(latestAttempt || configured || details.archived);
  group.toggle.disabled = !visible;
  if (!visible) group.models.hidden = true;
  group.detect.hidden = !configured || configured.legacy;
  group.detect.disabled = Boolean(configured?.relay_unavailable);
  group.detect.setAttribute("aria-label", `检测 · ${details.station_name} · ${runGroupName(details)}`);
  group.passed.hidden = Boolean(model) || !latestWork;
  group.passed.textContent = `${passed.length} 个模型过关`;
  group.judgment.textContent = latestConclusion || latestWork ? detectionConclusionLabel(latestConclusion) : statusNames[latestAttempt?.status] || "未检测";
  group.judgment.dataset.judgment = latestConclusion || latestWork ? (latestConclusion?.pending ? "pending" : latestConclusion?.judgment || "pending") : "";
  renderLatestGroupWork(group, latestWork);
  renderGroupExpansion(group, refresh);
}

// Leave browser connections available for ranking refreshes and live events.
// Only visible thumbnails compete for the two preview slots.
const waitingPreviews = new Set();
const loadingPreviews = new Map();
const previewObserver = typeof IntersectionObserver === "undefined" ? null : new IntersectionObserver(entries => {
  for (const { target, isIntersecting } of entries) {
    if (isIntersecting && target.dataset.preview) waitingPreviews.add(target);
    else waitingPreviews.delete(target);
  }
  pumpPreviews();
});

function pumpPreviews() {
  for (const frame of waitingPreviews) {
    if (loadingPreviews.size >= 2) return;
    waitingPreviews.delete(frame);
    if (!frame.isConnected || !frame.dataset.preview) continue;
    previewObserver.unobserve(frame);
    const finish = () => {
      frame.removeEventListener("load", finish);
      window.clearTimeout(timer);
      loadingPreviews.delete(frame);
      pumpPreviews();
    };
    const timer = window.setTimeout(finish, 15000);
    loadingPreviews.set(frame, finish);
    frame.addEventListener("load", finish);
    frame.src = frame.dataset.preview;
    delete frame.dataset.preview;
  }
}

function setGroupPreview(frame, work) {
  previewObserver?.unobserve(frame);
  waitingPreviews.delete(frame);
  loadingPreviews.get(frame)?.();
  delete frame.dataset.preview;
  frame.removeAttribute("src");
  if (!work) return;
  if (!previewObserver) {
    frame.src = previewPath(work.id);
    return;
  }
  frame.dataset.preview = previewPath(work.id);
  previewObserver.observe(frame);
}

function renderLatestGroupWork(group, work) {
  group.latestWork.hidden = !work;
  if (work && group.recentWork?.id !== work.id) {
    const time = dateLabel(work.created_at);
    group.latestModel.textContent = work.model;
    group.latestTime.textContent = time;
    group.latestTime.dateTime = work.created_at;
    group.latestButton.setAttribute("aria-label", `放大 ${runTitle(work)} · ${work.model} · ${time}`);
    setGroupPreview(group.latestFrame, work);
  } else if (!work && group.recentWork) {
    setGroupPreview(group.latestFrame, null);
  }
  group.recentWork = work;
}

function renderHistoryRow(row, details, configured) {
  row.details = details;
  row.track.setAttribute("aria-label", `${runTitle(details)} 的历史作品`);
  if (row.configured !== configured) {
    row.configured = configured;
    row.updateOptions(generationCandidates(configured?.models));
  }
  if (configured?.relay_unavailable) {
    showGenerationFeedback(row, "中转站分组已不可用，仍可查看历史作品。", true);
  } else if (row.relayUnavailable) {
    showGenerationFeedback(row, "");
  }
  row.relayUnavailable = Boolean(configured?.relay_unavailable);
  // Keep the cards already shown when newer entries arrive.
  const pending = pendingGenerations.get(details.group_id);
  const current = details.runs.filter(run => activeRunStatuses.has(run.status) || run === pending?.run);
  const history = (row.history || []).filter(run => !current.some(item => item.id === run.id));
  row.runs = pending?.run?.status === "submitting" ? [pending.run, ...pending.previousRuns] : [...current, ...history];
  const lastVisible = row.runs.findLastIndex(run => row.cards.has(run.id));
  row.limit = Math.max(row.limit, lastVisible + 1);
  renderGenerationControls(row);
}

function historyRowKey(stationId, groupId, model) {
  return JSON.stringify([stationId, groupId ?? null, model]);
}

function detectionConclusionLabel(conclusion) {
  const judgment = judgmentNames[conclusion?.judgment];
  if (!judgment) return "待判断";
  return conclusion.pending ? `上次${judgment} · 新作品待判断` : judgment;
}

async function showRunDetails(run) {
  const dialog = byId("run-detail-dialog");
  const content = byId("run-detail-content");
  detailRequest?.abort();
  const controller = new AbortController();
  detailRequest = controller;
  try {
    run = await request(`/api/runs/${run.id}/details`, undefined, { signal: controller.signal });
    if (controller.signal.aborted) return;
  } catch (error) {
    if (!controller.signal.aborted) showActionMessage(`读取详情失败。${error.message}`, true);
    return;
  } finally {
    if (detailRequest === controller) detailRequest = undefined;
  }
  const detailMetrics = run.metrics || {};
  const fields = [
    ["模型", run.model], ["站点", run.station_name], ["分组", runGroupName(run)],
    ["上游请求 ID", run.upstream_request_id || "未采集"],
    ["时间", dateLabel(run.created_at)], ["状态", statusNames[run.status] || run.status],
    ["触发方式", run.automatic === true ? "自动鹈鹕测试" : run.automatic === false ? "手动检测" : "未采集"],
    ...(run.pelican_reasons?.length ? [["触发原因", pelicanReasonLabel(run.pelican_reasons)]] : []),
    ["分组标称倍率", run.group_multiplier == null ? "未采集" : `${run.group_multiplier}×`],
    ["处理节点", run.node_name || "未采集"], ["出站方式", run.egress_mode === "proxy" ? `代理 · ${run.proxy_name || "节点"}` : run.egress_mode === "direct" ? "直连" : "未采集"],
    ["首字耗时", durationLabel(detailMetrics.first_text_ms)], ["总耗时", durationLabel(detailMetrics.duration_ms)],
    ["正文字符", detailMetrics.characters == null ? "—" : detailMetrics.characters.toLocaleString("zh-CN")],
    ["输入 Token", detailMetrics.input_tokens ?? "未采集"], ["缓存 Token", detailMetrics.cached_tokens ?? "未采集"],
    ["总 Token", detailMetrics.total_tokens ?? "未采集"], ["输出 Token", detailMetrics.output_tokens ?? "未采集"],
    ["输入费用", run.input_amount ? `${run.input_amount} ${run.currency || "USD"}` : "未采集"],
    ["缓存费用", run.cache_amount ? `${run.cache_amount} ${run.currency || "USD"}` : "未采集"],
    ["输出费用", run.output_amount ? `${run.output_amount} ${run.currency || "USD"}` : "未采集"],
    ["估算费用", run.estimate_amount ? `${run.estimate_amount} ${run.currency || "USD"}` : run.estimate_note || "未采集"],
    ["错误", run.error || detailMetrics.failure_kind || "—"], ["评审", run.judgment ? judgmentNames[run.judgment] : "未判断"],
  ];
  content.replaceChildren(...fields.flatMap(([label, value]) => [element("dt", "", label), element("dd", "", String(value))]));
  dialog.showModal();
}

function openPreview(run, nextReview) {
  byId("preview-title").textContent = run.model;
  byId("preview-title").classList.add("preview-model-title");
  const multiplier = multiplierLabel(run.group_multiplier);
  byId("preview-detail").textContent = `${runTitle(run)}${multiplier ? ` · ${multiplier}` : ""} · ${dateLabel(run.created_at)}`;
  singlePreview.src = previewPath(run.id);
  detectionView?.showReview(run, nextReview);
  previewDialog.showModal();
}

function compareRunsNewestFirst(left, right) {
  return Date.parse(right.created_at) - Date.parse(left.created_at) || right.id - left.id;
}

let stationResultFilter="all";
const expandedStationResults=new Set();
const manualStationSyncs = new Map();
const batchGroups = new Map();
window.relaygaugeBatchGroup = (id, group) => {
  if (group) batchGroups.set(id, group);
  else batchGroups.delete(id);
  renderStationList();
};
const relayImportProgress = new Map();
const stationCooldowns = new Map();
let stationCooldownRenderTimer;

function formatStationCooldown(retryUntil, now = Date.now(), automatic = false) {
  const action = automatic ? "自动继续" : "可重试";
  const seconds = Math.max(0, Math.ceil((retryUntil - now) / 1000));
  if (seconds >= 60) return `${Math.floor(seconds / 60)} 分 ${seconds % 60} 秒后${action}`;
  return `${seconds} 秒后${action}`;
}

window.relaygaugeStationCooldown = (key, cooldown, stop) => {
  const id = String(key);
  if (!cooldown) {
    stationCooldowns.delete(id);
    renderStationList();
    return;
  }
  stationCooldowns.set(id, { ...cooldown, stop: typeof stop === "function" ? stop : undefined });
  renderStationList();
  scheduleStationCooldownRefresh(cooldown.retry_until || cooldown.retryUntil || 0);
};

function refreshStationCooldownLabels() {
  stationCooldownRenderTimer = undefined;
  const now = Date.now();
  let expired = false;
  let latest = 0;
  for (const item of document.querySelectorAll("[data-station-cooldown]")) {
    latest = Math.max(latest, Number(item.dataset.stationCooldown));
    item.textContent = formatStationCooldown(Number(item.dataset.stationCooldown), now, item.dataset.automatic === "true");
    if (Number(item.dataset.stationCooldown) <= now) expired = true;
  }
  if (expired) renderStationList();
  scheduleStationCooldownRefresh(latest);
}

function scheduleStationCooldownRefresh(retryUntil) {
  if (retryUntil > Date.now() && !stationCooldownRenderTimer) {
    stationCooldownRenderTimer = window.setTimeout(refreshStationCooldownLabels, 1000);
  }
}

window.relaygaugeBrowserRelayProgress = (update = {}) => {
  if (typeof workspaceDataPage !== "undefined" && workspaceDataPage !== "stations") return;
  const importId = update.importId || "current";
  const previous = relayImportProgress.get(importId) || {};
  const next = { ...previous, ...update, updated_at: new Date().toISOString() };
  if (update.active) {
    next.complete = false;
    next.results = undefined;
    next.previousUpdate = relaySyncState?.station_statuses?.[next.station_id]?.updated_at;
  }
  if (update.station_id == null && previous.station_id) next.station_id = previous.station_id;
  if (update.action === "finish" || update.active === false) next.active = false;
  if (update.action === "finish") next.complete = true;
  relayImportProgress.set(importId, next);
  renderStationList();
};
window.relaygaugeDiscardBrowserRelayProgress = () => {
  relayImportProgress.clear();
  renderStationList();
};
window.relaygaugeStationSyncProgress = (id, running, groupName) => {
  if (running) manualStationSyncs.set(id, groupName);
  else {
    manualStationSyncs.delete(id);
    relaySyncUpdates?.postMessage("finished");
    void readRelaySync().finally(renderStationList);
  }
  renderStationList();
};

function needsStationAction(item) {
  return ["failed", "unavailable", "disconnected", "login_required", "permission_required", "models_pending", "rate_limited", "paced"].includes(item.status);
}

function stationTimeLabel(timestamp, lastSuccess, now = Date.now()) {
  const beijingDay = ms => Math.floor((ms + 8 * 3600000) / 86400000);
  const days = beijingDay(now) - beijingDay(timestamp);
  const minutes = Math.floor((now - timestamp) / 60000);
  let age = "刚刚";
  if (days > 1) age = days + "天前";
  else if (days === 1) age = "昨天";
  else if (minutes >= 60) age = Math.floor(minutes / 60) + "小时前";
  else if (minutes >= 1) age = minutes + "分钟前";
  return lastSuccess ? "上次成功 · " + age : age + "更新";
}

function stationTime(value, source, lastSuccess = false) {
  const timestamp = Date.parse(value);
  if (!Number.isFinite(timestamp)) return "";
  const time = element("time", "station-sync-time", stationTimeLabel(timestamp, lastSuccess));
  time.dateTime = value;
  time.dataset.kind = lastSuccess ? "success" : "update";
  time.title = (source ? source + " · " : "") + dateLabel(value);
  return time;
}

function refreshStationTimes() {
  if (workspaceDataPage !== "stations" || document.visibilityState === "hidden") return;
  const now = Date.now();
  for (const time of document.querySelectorAll("#station-rows time.station-sync-time")) {
    const label = stationTimeLabel(Date.parse(time.dateTime), time.dataset.kind === "success", now);
    if (time.textContent !== label) time.textContent = label;
  }
}

function renderStationList() {
  for (const [importId, progress] of relayImportProgress) {
    const saved = relaySyncState?.station_statuses?.[progress.station_id];
    if (progress.complete && !progress.isError && saved && saved.updated_at !== progress.previousUpdate &&
        stations.some(station => station.id === progress.station_id)) relayImportProgress.delete(importId);
  }
  const activeStations = activeRelayStations(relaySyncState);
  const jobResults=(relaySyncState?.results||[]).filter(item=>item.kind!=="channel"&&item.status!=="channel_pending");
  const temporary = [...relayImportProgress.values()].filter(item => !item.station_id ||
    !stations.some(station => String(station.id) === String(item.station_id))).map((item, index) => {
    let host = "";
    try { host = new URL(item.website || item.address).host; } catch {}
    return { id: -100000 - index, name: item.name || host || "正在识别的中转站", official_url: item.website || item.address, _temporary: true, _progress: item };
  });
  for (const view of relayAccessViews()) {
    if (view.station_id) continue;
    const current = activeStations.find(item => item.connection_id === view.connection_id);
    const results = jobResults.filter(item => item.connection_id === view.connection_id);
    const active = Boolean(current || (!results.length && relaySyncState.status === "running"));
    temporary.push({ id: -200000 - view.connection_id, name: new URL(view.origin).host,
      official_url: view.origin, _temporary: true, _access: view,
      _progress: { active, results, isError: !active, cooldown: current?.cooldown,
        message: active ? "正在同步专用 Key 和模型…" : relaySyncState.status === "paused" ? "尚未导入分组" : "尚未导入分组，请重试。" } });
  }
  const visibleStations = [...stations, ...temporary];
  const rows = visibleStations.map((station) => {
    const row = element("tr");
    const groups = stationGroups(station).filter((group) => !group.legacy);
    const name = element("th", "station-name-cell");
    name.scope = "row";
    name.setAttribute("data-label", "站点");
    const website = stationWebsite(station.official_url || station.base_url);
    const title = website ? element("a", "station-name", station.name) : element("strong", "station-name", station.name);
    if (website) { title.href = website; title.target = "_blank"; title.rel = "noopener noreferrer"; }
    const host = element("span", "station-host", website ? new URL(website).host : "");
    name.append(title, host);
    const unavailable = groups.filter((group) => group.relay_unavailable).length;
    const groupCount = element("td", "", `${groups.length - unavailable} / ${groups.length}`);
    groupCount.setAttribute("data-label", "可用分组");
    if (unavailable) groupCount.title = `${unavailable} 个分组不可用`;
    const egressMode = station.egress_mode || "direct";
    const egressLabel = egressMode === "auto" ? `探测 · ${station.egress_node || "待选择"}` :
      egressMode === "fixed" ? `固定 · ${station.egress_node || "节点不可用"}` : "直连";
    const egress = element("td", egressMode === "fixed" && !station.egress_node ? "eg-warning" : "", egressLabel);
    egress.setAttribute("data-label", "出站方式");
    egress.dataset.egress = egressMode;
    const result = element("td", "station-batch-result");
    result.setAttribute("data-label", "最近更新");
    const saved = relaySyncState?.station_statuses?.[station.id];
    const progressState = station._progress || [...relayImportProgress.values()].find(item => String(item.station_id) === String(station.id));
    const matchesStation = item => item.station_id ? item.station_id === station.id :
      item.station_name === station.name && stations.filter(s => s.name === station.name).length === 1;
    const batchEntries = jobResults.filter(matchesStation);
    const stationEntries = (progressState?.results || saved?.results || (relaySyncState?.station_statuses ? [] : batchEntries))
      .map(item => item.status === "prerequisite_pending" ? { ...item, status: "skipped" } : item);
    const entry = stationEntries.sort((a,b) => relayResultStyle(a)[2] - relayResultStyle(b)[2])[0];
    const retrying = relaySyncState?.status === "running" && relaySyncState.retry_station_id === station.id;
    const current = activeStations.find(matchesStation);
    const browserState = relaySyncState?.browser_stations?.[station.id];
    const inPausedBatch = relaySyncState?.status === "paused" && relaySyncState.paused_stations?.includes(station.id);
    const resumePending = browserState?.pending || inPausedBatch;
    const groupProgress = progressState?.active && progressState.total_groups ? progressState : batchGroups.get(station.id) || browserState;
    const limited = stationEntries.find(item => ["rate_limited", "paced"].includes(item.status));
    const waiting = stationCooldowns.get(String(station.id)) || stationCooldowns.get(String(progressState?.importId)) ||
      progressState?.cooldown || current?.cooldown ||
      (browserState?.retry_until > Date.now() ? browserState : null);
    const cooldown = waiting || limited;
    const retryUntil = Number(cooldown?.retry_until || cooldown?.retryUntil || 0);
    const cooling = retryUntil > Date.now();
    const paced = Boolean(waiting?.paced || limited?.status === "paced");
    const access = station._access || relayAccessViews().find(item => item.station_id === station.id);
    const starting = startingAccessSyncs.has(access?.connection_id);
    const active = browserState?.running || starting || manualStationSyncs.has(station.id) || retrying || Boolean(current) || Boolean(progressState?.active);
    row.dataset.importing = String(Boolean(station._temporary || progressState?.active));
    const recoveryEntry = stationEntries.find(item => item.kind === "station" && ["login_required", "permission_required"].includes(item.code));
    const issues = stationEntries.filter(needsStationAction).length;
    const changes = stationEntries.filter(item => ["added", "multiplier_changed"].includes(item.status)).length;
    const skipped = stationEntries.filter(item => item.status === "skipped").length;
    const successfulCount = stationEntries.filter(item => ["updated", "added", "multiplier_changed"].includes(item.status)).length;
    const failedCount = stationEntries.filter(item => ["failed", "unavailable", "unsupported"].includes(item.status)).length;
    const countsText = cooldown?.total_groups ? `已处理 ${cooldown.processed_groups || 0} / ${cooldown.total_groups} 组，剩余 ${cooldown.total_groups - (cooldown.processed_groups || 0)} 组` : "";
    const total = groupProgress?.total_groups || 0;
    const done = Math.min(total, groupProgress?.processed_groups || 0);
    const showGroups = total > 0 && (active || resumePending);
    if (showGroups) {
      const label = active ? "同步中" : "同步已中断";
      const bar = element("progress", "station-sync-progress");
      bar.max = total;
      bar.value = done;
      bar.setAttribute("aria-label", "已处理分组");
      result.append(element("span", "station-result-badge " + (active ? "is-live" : "is-error"),
        `${label} ${Math.min(done + 1, total)}/${total}`), bar,
        element("span", "station-sync-group", [groupProgress.stage, groupProgress.group_name].filter(Boolean).join(" · ")));
      if (!active) result.append(element("span", "station-result-message", `已完成 ${done} 组，剩余 ${total - done} 组`));
    } else if (!active && inPausedBatch) {
      result.append(element("span", "station-result-badge is-error", "同步已暂停"));
    }
    if (active) {
      const group = manualStationSyncs.get(station.id) || current?.group_name;
      const progress = retrying ? "重试中…" : "更新中…";
      const liveText = starting ? "正在发起同步…" : cooling && waiting ? [paced ? "低频核验等待中" : `官网限流，第 ${waiting.recoveries} / 3 次恢复`, countsText].filter(Boolean).join(" · ") :
        progressState?.message ? `${progressState.stage ? `${progressState.stage} · ` : ""}${progressState.message}` : progressState?.stage ? `${progressState.stage}…` : group ? `${progress} · ${group}` : progress;
      if (!showGroups || cooling || progressState?.isError) result.append(element("span", `station-result-badge is-live${progressState?.isError ? " is-error" : ""}`, liveText));
      if (cooling && waiting) {
        scheduleStationCooldownRefresh(retryUntil);
        const countdown = element("span", "station-cooldown-countdown", formatStationCooldown(retryUntil, Date.now(), true));
        countdown.dataset.automatic = "true";
        countdown.dataset.stationCooldown = String(retryUntil);
        result.append(countdown);
      }
    } else if (progressState && (!entry || (progressState.isError && !progressState.results))) {
      const progressText = `${progressState.stage ? `${progressState.stage} · ` : ""}${progressState.message || "更新完成"}`;
      result.append(element("span", `station-result-badge${progressState.isError ? " is-error" : " is-live"}`, progressText));
    } else if (station._temporary && !entry) {
      const text = progressState?.message ? `${progressState.stage ? `${progressState.stage} · ` : ""}${progressState.message}` : progressState?.stage ? `${progressState.stage}…` : "等待导入";
      result.append(element("span", `station-result-badge${progressState?.isError ? " is-error" : " is-live"}`, text));
    }
    if (entry) {
      const [label,tone] = relayResultStyle(entry);
      const successful = stationEntries.every(item => ["updated","added","multiplier_changed"].includes(item.status));
      const counts = [];
      if (successfulCount) counts.push(`已更新 · ${successfulCount} 项`);
      if (skipped) counts.push(`已跳过 · ${skipped} 项`);
      if (failedCount) counts.push(`更新失败 · ${failedCount} 项`);
      const rateLimitedCount = stationEntries.filter(item => item.status === "rate_limited").length;
      const pacedCount = stationEntries.filter(item => item.status === "paced").length;
      const pendingCount = stationEntries.filter(item => needsStationAction(item) && !["failed", "unavailable", "rate_limited", "paced"].includes(item.status)).length;
      if (rateLimitedCount) counts.push(`限流待重试 · ${rateLimitedCount} 项`);
      if (pacedCount) counts.push(`低频核验 · ${pacedCount} 项`);
      if (pendingCount) counts.push(`待处理 · ${pendingCount} 项`);
      let summary = counts.length > 1 || skipped ? counts.join(" · ") :
        issues ? (issues > 1 ? `待处理 · ${issues} 项` : label) :
        !successful ? label : changes ? `有变化 · ${changes} 项` : "更新成功";
      if (paced && countsText) summary += ` · ${countsText}`;
      const badge = element("button", "station-result-badge is-" + (successful ? "change" : tone),
        (active ? "上次 · " : "") + summary);
      badge.type="button";badge.setAttribute("aria-expanded","false");
      const detail=element("div","station-result-detail");detail.hidden=!expandedStationResults.has(station.id);badge.setAttribute("aria-expanded",String(!detail.hidden));
      const keyed=new Map();
      for(const item of stationEntries){const message=item.message||item.detail||item.error||relayResultStyle(item)[0];const key=[item.status,message,item.old_value === item.new_value ? "" : item.old_value || "",item.old_value === item.new_value ? "" : item.new_value || ""].join("|");if(!keyed.has(key))keyed.set(key,{item,count:0,groups:[]});const group=keyed.get(key);group.count++;if(item.group_name&&!group.groups.includes(item.group_name))group.groups.push(item.group_name);}
      for(const {item,count,groups} of keyed.values()){
        const [itemLabel,itemTone]=relayResultStyle(item);const line=element("div",`station-result-line is-${itemTone}`);
        line.append(element("span","",`${itemLabel} · ${count} 项`),element("span","",item.message||item.detail||item.error||""));
        if(groups.length)line.append(element("span","station-result-groups",groups.join("、")));
        if(item.old_value&&item.new_value&&item.old_value!==item.new_value)line.lastChild.textContent+=`（${item.old_value} → ${item.new_value}）`;
        if(item.kind==="station"&&item.code==="login_required"){const link=element("a","relay-result-action","去登录");try{const url=new URL(item.origin);if(url.protocol==="https:"&&url.origin===item.origin){link.href=new URL(item.login_path==="/sign-in"?"/sign-in":"/login",url).href;link.target="_blank";line.append(link);}}catch{}}
        if(item.kind==="station"&&item.code==="permission_required"){const auth=element("button","relay-result-action","去授权");auth.type="button";auth.addEventListener("click",async()=>{try{await window.relaygaugeOpenAuthorization(item);}catch(error){showActionMessage(error.message,true);}});line.append(auth);}
        detail.append(line);
      }
      badge.addEventListener("click",()=>{detail.hidden=!detail.hidden;if(detail.hidden)expandedStationResults.delete(station.id);else expandedStationResults.add(station.id);badge.setAttribute("aria-expanded",String(!detail.hidden));});
      result.append(badge,detail);
      if (!active && limited?.message) {
        const text = [limited.message, countsText, paced ? "" : `已恢复 ${limited.recoveries || 0} / 3 次`].filter(Boolean).join(" · ");
        const message = element("span", "station-result-message", text);
        message.title = text;
        result.append(message);
      }
      if (saved?.updated_at) {
        const source = { manual: "单站同步", batch: "批量更新", retry: "单站重试", legacy: "批次时间" }[saved.source];
        result.append(stationTime(saved.updated_at, source));
        if (!successful && saved.last_success_at) {
          result.append(stationTime(saved.last_success_at, "上次成功", true));
        }
      }
    } else if (!active && !progressState && !station._temporary && !resumePending) result.textContent = "暂无更新记录";
    if (!active && cooling && (limited || waiting)) {
      scheduleStationCooldownRefresh(retryUntil);
      const countdown = element("span", "station-cooldown-countdown",
        formatStationCooldown(retryUntil, Date.now(), Boolean(waiting?.automatic)));
      if (waiting?.automatic) countdown.dataset.automatic = "true";
      countdown.dataset.stationCooldown = String(retryUntil);
      result.append(countdown);
    } else if (!active && waiting && (waiting.retry_until || waiting.retryUntil) <= Date.now()) {
      result.append(element("span", "station-result-message", "等待结束，可以继续同步。"));
    }
    const paused = relaySyncState?.status === "paused" && !inPausedBatch && !access?.issue &&
      Boolean(station._access || access?.verified_ms);
    if (paused && !active) {
      const note = element("div", "station-result-message", "批量更新已暂停，批次结束后可单站同步。");
      const resume = element("button", "relay-result-action", relaySyncStart ? "正在继续…" : "继续更新");
      resume.type = "button";
      resume.disabled = Boolean(relaySyncStart);
      resume.setAttribute("aria-label", "继续更新整个批次");
      resume.addEventListener("click", () => {
        resume.disabled = true;
        resume.textContent = "正在继续…";
        void startRelaySync(0, undefined, station.id);
      });
      note.append(resume);
      result.append(note);
    }
    if (stationSyncErrors.has(station.id) && !active) {
      const error = element("div", "station-result-message", stationSyncErrors.get(station.id));
      error.setAttribute("role", "alert");
      result.append(error);
    }
    if (access?.issue) result.append(element("span", "station-result-badge is-error", "请更新令牌 · " + access.issue));
    window.relaygaugeAttachSiteTools?.(station.id, progressState?.importId, result);
    const action = element("td");
    action.setAttribute("data-label", "操作");
    action.className = "station-row-actions";
    if (cooling && waiting?.stop) {
      const stop = element("button", "button button-quiet button-small", "停止同步");
      stop.type = "button";
      stop.addEventListener("click", () => waiting?.stop?.());
      action.append(stop);
    }
    if (station._temporary) {
      const retry = element("button", "button button-outline button-small", "重试"); retry.type = "button";
      retry.disabled = paused || active || cooling;
      if (cooling) retry.textContent = "等待重试";
      if (access?.issue) retry.textContent = "更新令牌";
      retry.addEventListener("click", () => {
        if (!access) return window.relaygaugeRetryRelayImport?.(progressState?.address || "");
        if (access.issue) return window.relaygaugeEditAccess(access);
        void syncPersonalAccess(access, station.id, false);
      });
      const remove = element("button", "button button-quiet button-small", "移除"); remove.type = "button";
      remove.disabled = active;
      remove.addEventListener("click", () => {
        if (access) {
          if (window.confirm("移除此站点的访问令牌？官网 Key 将保留。")) void changePersonalAccess("remove", access).catch(error => showStationSyncError(error.message));
          return;
        }
        relayImportProgress.delete(progressState?.importId);
        renderStationList();
      });
      action.append(retry, remove);
      row.append(name, groupCount, egress, result, action);
      row.dataset.actionable = String(Boolean(progressState?.isError || cooling));
      row.dataset.changed = "false";
      row.dataset.stationName = station.name.toLocaleLowerCase();
      row.dataset.stationHost = host.textContent.toLocaleLowerCase();
      row.dataset.egress = egress.dataset.egress;
      return row;
    }
    const sync = element("button", "button button-outline button-small", active ? "同步中" : resumePending ? "继续同步" : "同步");
    sync.type = "button";
    sync.disabled = paused || active || cooling || Boolean(relaySyncStart) || relaySyncHasActiveWork(relaySyncState);
    sync.setAttribute("aria-label", `${sync.textContent} ${station.name}`);
    if (issues && !active && !resumePending) {
      if(recoveryEntry?.code==="login_required"){try{const url=new URL(recoveryEntry.origin);if(url.protocol==="https:"&&url.origin===recoveryEntry.origin){const login=element("a","button button-outline button-small","去登录");login.href=new URL(recoveryEntry.login_path==="/sign-in"?"/sign-in":"/login",url).href;login.target="_blank";login.rel="noopener noreferrer";action.append(login);}}catch{}}
      if(recoveryEntry?.code==="permission_required"){const authorize=element("button","button button-outline button-small","去授权");authorize.type="button";authorize.addEventListener("click",()=>window.relaygaugeOpenAuthorization(recoveryEntry).catch(error=>showActionMessage(error.message,true)));action.append(authorize);}
      sync.textContent = "重试";
      sync.setAttribute("aria-label", "重试 " + station.name);
    }
    const retryBatch = (!resumePending || browserState?.management) && issues && saved?.source !== "manual" && batchEntries.length && relaySyncState?.status === "completed";
    const runStation = force => {
      if (inPausedBatch) return startRelaySync(station.id, undefined, station.id, true, force);
      if (retryBatch) return startRelaySync(station.id, undefined, station.id, false, force);
      return window.relaygaugeSyncRelayStation?.(station.id, force);
    };
    sync.addEventListener("click", () => void runStation(false));
    const open = element("button", "button button-outline button-small", "设置");
    open.type = "button";
    open.setAttribute("aria-haspopup", "dialog");
    open.setAttribute("aria-label", "设置 · " + station.name);
    open.addEventListener("click", () => openStationForm(station, open));
    if (typeof activeStation !== "undefined" && activeStation?.id === station.id) stationDialogReturnFocus = open;
    if (access?.issue) {
      open.textContent = "更新令牌";
    } else if (!retrying) action.append(sync);
    if (browserState && !access?.issue) {
      const fullSync = element("button", "button button-quiet button-small", "强制全量同步");
      fullSync.type = "button";
      fullSync.disabled = sync.disabled;
      fullSync.addEventListener("click", () => void runStation(true));
      action.append(fullSync);
    }
    const quote = window.relaygaugeRenderQuote?.(station, result, action, active || cooling);
    action.append(open);
    row.append(name, groupCount, egress, result, action);
    row.dataset.actionable = String(issues > 0 || resumePending || cooling || Boolean(access?.issue) || Boolean(quote?.needsAction));
    row.dataset.changed = String(changes > 0 || Boolean(quote?.changed));
    row.dataset.stationName = station.name.toLocaleLowerCase();
    row.dataset.stationHost = host.textContent.toLocaleLowerCase();
    row.dataset.egress = egress.dataset.egress;
    return row;
  });
  const actionableCount = rows.filter(row => row.dataset.actionable === "true").length;
  const changedCount = rows.filter(row => row.dataset.changed === "true").length;
  const filterNode=byId("station-result-filters");
  filterNode.replaceChildren(...[["all","全部",stations.length],["actionable","待处理",actionableCount],["changes","有变化",changedCount]].map(([key,label,count])=>{const button=element("button","station-filter",`${label} ${count}`);button.type="button";button.setAttribute("aria-pressed",String(stationResultFilter===key));button.addEventListener("click",()=>{stationResultFilter=key;renderStationList();});return button;}));
  byId("station-rows").replaceChildren(...rows);
  byId("station-table").hidden = rows.length === 0;
  byId("station-list-empty").hidden = rows.length > 0;
  byId("station-count").textContent = stations.length ? `· ${stations.length}` : "";
  byId("relay-sync-start").dataset.hasStations = String(stations.length > 0);
  renderRelaySyncButton();
  byId("station-list-empty").textContent = stations.length ? "没有匹配的站点。请调整搜索或筛选条件。" : "还没有上游站点。导入中转站后即可管理分组。";
  applyStationFilters();
}

function applyStationFilters() {
  const query = String(byId("station-search").value || "").trim().toLocaleLowerCase();
  const egress = String(byId("station-egress-filter").value || "");
  let visible = 0;
  for (const row of byId("station-rows").children) {
    const match = (!query || `${row.dataset.stationName} ${row.dataset.stationHost}`.includes(query)) &&
      (!egress || row.dataset.egress === egress || egress === "proxy" && ["fixed","auto"].includes(row.dataset.egress));
    const resultOK=stationResultFilter==="all" || (stationResultFilter==="actionable"?row.dataset.actionable==="true":row.dataset.changed==="true");
    row.hidden = row.dataset.importing !== "true" && (!match || !resultOK);
    if (!row.hidden) visible++;
  }
  byId("station-table").hidden = visible === 0;
  byId("station-list-empty").hidden = visible > 0;
}

function renderState(data) {
  const initial = !hasLoaded;
  const changed = initial || JSON.stringify(stations) !== JSON.stringify(data.stations);
  hasLoaded = true;
  configVersion = data.config;
  if (changed) {
    stations = data.stations;
    renderStationList();
    refreshCodexRelayView?.(!initial);
  }
  byId("prompt-text").textContent = data.prompt;
  byId("detection-prompt").disabled = !data.prompt;
  byId("relay-browser-connect").disabled = false;
  byId("default-model-open").disabled = false;
  window.relaygaugeQuotesStart?.();
}

function watchingGroups() {
  return workspaceDataPage === "groups" && document.visibilityState !== "hidden";
}

function pauseWorkbench() {
  resumeGroups = true;
  rankingCompleted = undefined;
  cancelPageWorks();
  window.clearTimeout(pollTimer);
  window.clearTimeout(eventTimer);
  workbenchEvents?.close();
  workbenchEvents = undefined;
  stateController?.abort();
  stateReadPromise = undefined;
  if (rankingRead) invalidateGroupRankings();
}

function watchWorkbench() {
  if (workbenchEvents || typeof EventSource === "undefined") return;
  const stream = new EventSource("/api/workbench/events");
  workbenchEvents = stream;
  function changed(event) {
    if (stream !== workbenchEvents || !watchingGroups()) return;
    window.clearTimeout(eventTimer);
    eventTimer = window.setTimeout(async () => {
      await stateReadPromise;
      if (stream === workbenchEvents && watchingGroups() && (!workVersions || workVersions.revision < Number(event.data))) void loadState();
    }, 100);
  }
  stream.addEventListener("change", changed);
  stream.addEventListener("ready", changed);
}

function loadState({ changed = false, force = false } = {}) {
  if (stateReadPromise && statePage === workspaceDataPage && !force && !changed) return stateReadPromise;
  if (stateReadPromise) stateController.abort();
  statePage = workspaceDataPage;
  if (!stateController || stateController.signal.aborted) stateController = new AbortController();
  const read = loadStateOnce(stateController.signal, force);
  stateReadPromise = read;
  return read.finally(() => {
    if (stateReadPromise === read) stateReadPromise = undefined;
  });
}

async function loadStateOnce(signal, force) {
  window.clearTimeout(pollTimer);
  const requestNumber = ++stateRequestNumber;
  try {
    if (!watchingGroups()) {
      const data = await request("/api/workbench/config", undefined, { signal, refresh: force });
      if (signal.aborted) return;
      renderState(data);
    } else {
      watchWorkbench();
      const data = await request("/api/workbench/changes", undefined, { signal, refresh: force });
      if (signal.aborted || !watchingGroups()) return;
      if (data.notifications) window.relaygaugeBellUpdate?.(data.notifications);
      const previous = workVersions;
      const configChanged = force || data.config !== previous?.config;
      const reviewChanged = force || data.reviews !== previous?.reviews;
      const worksChanged = force || data.works !== previous?.works;
      const refresh = configChanged || reviewChanged || worksChanged;
      const [config, filter] = await Promise.all([
        force || !hasLoaded || configVersion !== data.config ? request("/api/workbench/config", undefined, { signal, refresh: force }) : null,
        refresh ? request("/api/workbench/filter", undefined, { signal, refresh: force }) : null,
      ]);
      if (signal.aborted || !watchingGroups()) return;
      if (config) renderState(config);
      if (filter) workFilter = {failed: filter.failed, models: filter.models || [], archived: filter.archived || []};
      workVersions = data;
      if (refresh) historyVersion++;
      if (rankingQuery && (force || rankingRound !== requestNumber && previous && (configChanged || reviewChanged && rankingExcludeFailed.checked))) {
        invalidateGroupRankings();
        void loadGroupRankings({ refresh: force });
      }
      let submitted = false;
      for (const [groupId, { refreshFrom }] of pendingGenerations) {
        if (requestNumber < refreshFrom) continue;
        pendingGenerations.delete(groupId);
        submitted = true;
      }
      runs = [...data.runs, ...runs.filter(run => !activeRunStatuses.has(run.status))].sort(compareRunsNewestFirst);
      activeGenerationGroups = new Set(data.runs.map(run => run.group_id));
      pelicanDemands = data.pelican_demands ?? [];
      if (resumeGroups || refresh || submitted || JSON.stringify(previous) !== JSON.stringify(data)) {
        resumeGroups = false;
        renderHistory(force);
      }
      else if (activeGenerationGroups.size) {
        for (const { row } of historyGroups.values()) {
          for (const card of row?.cards.values() ?? []) {
            if (card.run.status === "running") renderHistoryCardMetrics(card, Date.now());
          }
        }
      }
      if (previous && (reviewChanged || worksChanged)) detectionView?.refresh();
    }
    byId("loading-status").textContent = "";
    byId("load-notice").hidden = true;
  } catch (error) {
    if (signal.aborted) return;
    byId("load-error").textContent = `读取工作台失败。 ${error.message}`;
    byId("load-notice").hidden = false;
    byId("loading-status").textContent = "";
    if (!hasLoaded) byId("history-placeholder").textContent = "暂时无法读取模型和生成历史。";
  } finally {
    if (!signal.aborted && requestNumber === stateRequestNumber && watchingGroups()) {
      pollTimer = window.setTimeout(loadState, activeGenerationGroups.size ? 2000 : 30000);
    }
  }
}

async function changePersonalAccess(action, view, fields = {}) {
  const result = await request("/api/relay/access/" + action, { connection_id: view.connection_id, ...fields });
  await readRelaySync();
  if (view.provider === "nexotoken" && action !== "sync") window.relaygaugeRefreshQuoteStatus?.();
  return result;
}

async function syncPersonalAccess(view, rowID, force) {
  if (startingAccessSyncs.has(view.connection_id)) return;
  startingAccessSyncs.add(view.connection_id);
  stationSyncErrors.delete(rowID);
  const refresh = () => {
    if (typeof workspaceDataPage !== "undefined" && workspaceDataPage === "stations") renderStationList();
  };
  try {
    refresh();
    await changePersonalAccess("sync", view, { force_full: force });
  } catch (error) {
    stationSyncErrors.set(rowID, error.message);
    void readRelaySync();
  } finally {
    startingAccessSyncs.delete(view.connection_id);
    refresh();
  }
}

window.relaygaugeSyncPersonal = (stationID, force) => {
  const view = relayAccessViews().find(item => item.station_id === stationID);
  if (!view?.verified_ms) return false;
  void syncPersonalAccess(view, stationID, force);
  return true;
};

function renderAccessEditor(station) {
  const editor = byId("station-access-editor");
  const view = relayAccessViews().find(item => item.station_id === station.id);
  editor.hidden = !view;
  if (!view) return editor.replaceChildren();
  const configured = Boolean(view.verified_ms);
  const nexo = view.provider === "nexotoken";
  const title = nexo ? "NexoToken 全局访问令牌" : "New API 访问令牌";
  const verified = configured ? "上次验证 " + new Date(view.verified_ms).toLocaleString() : "";
  let summary = "当前通过浏览器扩展同步。配置令牌后将保留原绑定。";
  if (configured) {
    if (nexo) {
      summary = (view.issue ? "全局令牌验证失败，已暂停同步和核价。请更新令牌。" : "全局令牌已验证 · 服务端同步") +
        (view.reuse_only ? " · 仅复用本地 Key" : "") + " · " + verified;
    } else {
      summary = view.issue ? "同步已暂停，请更新令牌并检查「" + view.issue + "」。" : verified + " · 服务端同步";
    }
  }
  if (editor.firstChild && editor.dataset.connection === String(view.connection_id) && editor.dataset.configured === String(configured) && editor.dataset.reuseOnly === String(Boolean(view.reuse_only))) {
    byId("station-access-summary").textContent = summary;
    return;
  }
  editor.dataset.connection = String(view.connection_id);
  editor.dataset.configured = String(configured);
  editor.dataset.reuseOnly = String(Boolean(view.reuse_only));
  const status = element("p", "field-note", summary);
  status.id = "station-access-summary";
  const input = element("input");
  input.type = "password";
  input.autocomplete = "new-password";
  input.spellcheck = false;
  input.placeholder = configured ? "输入新令牌以更换" : nexo ? "输入全局访问令牌" : "输入个人访问令牌";
  input.setAttribute("aria-label", nexo ? title : "New API 个人访问令牌");
  const reuse = element("input");
  reuse.type = "checkbox";
  reuse.checked = Boolean(view.reuse_only);
  const option = element("label", "relay-reuse-option");
  option.append(reuse, "仅复用本地专用 Key，不读取官网 Key 明文或创建 Key");
  const row = element("div", "relay-address-row");
  const feedback = element("p", "field-note");
  feedback.setAttribute("role", "status");
  row.append(input);
  for (const [action,label] of [["verify","验证"],["save",configured ? "更换并同步" : "保存并同步"],["remove","移除令牌"]]) {
    if (!configured && action === "remove") continue;
    const button = element("button", "button button-small " + (action === "save" ? "button-primary" : "button-outline"), label);
    button.type = "button";
    button.addEventListener("click", async () => {
      if (action === "remove" && !window.confirm("移除访问令牌并恢复扩展同步？已导入分组、官网 Key 和历史费用将保留。")) return;
      if (nexo && action === "save" && !input.value.trim()) {
        feedback.textContent = "请先输入全局访问令牌。修改复用选项时也需重新输入。";
        return;
      }
      reuse.disabled = true;
      for (const b of row.children) b.disabled = true;
      feedback.textContent = "处理中…";
      try {
        const fields = action === "remove" ? {} : { access_token: input.value.trim() };
        if (nexo && action === "save") fields.reuse_only = reuse.checked;
        const result = await changePersonalAccess(action, view, fields);
        if (action !== "verify") input.value = "";
        const currentFeedback = editor.dataset.connection === String(view.connection_id) && editor.querySelector('[role="status"]');
        if (currentFeedback) {
          if (result?.sync_deferred) currentFeedback.textContent = "令牌已保存。可在暂停站点行点击「继续同步」，或在顶部点击「继续更新」恢复剩余批次。";
          else if (action === "remove") currentFeedback.textContent = "已移除令牌，已恢复扩展同步。";
          else if (action === "verify") currentFeedback.textContent = nexo ? "账号和分组验证通过。专用 Key 权限将在同步时按需检查。" : "账号和读取权限验证通过。创建和查看完整密钥权限将在同步时检查。";
          else currentFeedback.textContent = "已保存，正在同步。";
        }
      } catch (error) {
        feedback.textContent = error.message;
      } finally {
        reuse.disabled = false;
        for (const b of row.children) b.disabled = false;
      }
    });
    row.append(button);
  }
  const help = element("p", "field-note", byId(nexo ? "relay-nexo-help" : "relay-access-help").textContent);
  editor.replaceChildren(element("h4", "", title), status, row, ...(nexo ? [option] : []), help, feedback);
}

function openStationForm(station, trigger = stationDialogReturnFocus) {
  activeStation = station;
  stationDialogReturnFocus = trigger || stationDialogReturnFocus;
  byId("station-dialog-title").textContent = `${station.name} · 站点设置`;
  const website = stationWebsite(station.official_url || station.base_url);
  const subtitle = byId("station-dialog-subtitle");
  subtitle.textContent = website ? new URL(website).host : station.base_url;
  subtitle.href = website || "#";
  subtitle.hidden = !website;
  renderAccessEditor(station);
  stationDialog.showModal();
  byId("station-panel-connection").scrollTop = 0;
}

function stationDialogHasChanges() {
  return false;
}

function closeStationDialog() {
  if (stationDialogHasChanges() && !window.confirm("有尚未保存的修改。仍要关闭站点设置吗？")) return;
  stationDialog.close();
}

stationDialog.addEventListener("close", () => {
  byId("station-access-editor").replaceChildren();
  if (workspaceDataPage === "stations") renderStationList();
  if (stationDialogReturnFocus?.isConnected) stationDialogReturnFocus.focus({ preventScroll: true });
  stationDialogReturnFocus = null;
  activeStation = null;
});
stationDialog.addEventListener("cancel", (event) => {
  if (stationDialogHasChanges() && !window.confirm("有尚未保存的修改。仍要关闭站点设置吗？")) event.preventDefault();
});
byId("station-search").addEventListener("input", applyStationFilters);
byId("station-egress-filter").addEventListener("change", applyStationFilters);

const defaultModelDialog = byId("default-model-dialog");
const defaultModelForm = byId("default-model-form");
const defaultModelInput = byId("default-model");
const defaultModelStatus = byId("default-model-status");
const saveDefaultModel = defaultModelForm.querySelector("button[type=submit]");

async function showDefaultModel() {
  defaultModelStatus.hidden = true;
  defaultModelInput.value = "";
  defaultModelInput.disabled = saveDefaultModel.disabled = true;
  const models = gptCandidates(stations.flatMap((station) => stationGroups(station).flatMap((group) => group.models || [])));
  byId("default-model-options").replaceChildren(...models.map((model) => new Option(model)));
  defaultModelDialog.showModal();
  try {
    const result = await request("/api/model-settings");
    defaultModelInput.value = result.default_model;
    defaultModelInput.disabled = saveDefaultModel.disabled = false;
    if (defaultModelDialog.open) defaultModelInput.focus();
  } catch (error) {
    defaultModelStatus.textContent = error.message;
    defaultModelStatus.hidden = false;
  }
}

byId("default-model-open").addEventListener("click", () => void showDefaultModel());
defaultModelForm.addEventListener("submit", async (event) => {
  event.preventDefault();
  saveDefaultModel.disabled = true;
  defaultModelStatus.hidden = true;
  try {
    const result = await request("/api/model-settings", { default_model: defaultModelInput.value });
    defaultModelDialog.close();
    showActionMessage(`全局默认模型已设为 ${result.default_model}。`);
  } catch (error) {
    defaultModelStatus.textContent = error.message;
    defaultModelStatus.hidden = false;
  } finally {
    saveDefaultModel.disabled = false;
  }
});

byId("relay-sync-start").addEventListener("click", () => void startRelaySync());
relaySyncUpdates?.addEventListener("message", () => void readRelaySync());
window.addEventListener("pagehide", stopRelayBrowserSync);
byId("logout").addEventListener("click", async (event) => {
  const button = event.currentTarget;
  button.disabled = true;
  try {
    await request("/api/logout", {});
    window.location.replace("/login");
  } catch (error) {
    showActionMessage(error.message, true);
    button.disabled = false;
  }
});

previewDialog.addEventListener("close", () => {
  if (previewDialog.open) return;
  singlePreview.removeAttribute("src");
  detectionView?.closeReview();
});
for (const button of document.querySelectorAll("[data-close]")) {
  button.addEventListener("click", () => {
    const dialog = button.closest("dialog");
    if (dialog === stationDialog) closeStationDialog();
    else dialog.close();
  });
}

rankingPeriod.addEventListener("change", () => void loadGroupRankings());
rankingModel.addEventListener("change", () => void loadGroupRankings());
rankingExcludeFailed.addEventListener("change", () => void loadGroupRankings());
function goToRankingPage(page) {
  if (rankingSnapshot) return void loadGroupRankings({ page });
  rankingPage = page;
  renderHistory();
}
byId("history-page-previous").addEventListener("click", () => goToRankingPage(Math.max(1, rankingPage - 1)));
byId("history-page-next").addEventListener("click", () => goToRankingPage(Math.min(rankingPage + 1, Math.ceil(rankingVisibleCount / rankingPageSize))));
byId("history-page-first").addEventListener("click", () => goToRankingPage(1));
byId("history-page-last").addEventListener("click", () => goToRankingPage(Math.max(1, Math.ceil(rankingVisibleCount / rankingPageSize))));
byId("history-page-size").addEventListener("change", (event) => {
  const size = Number(event.currentTarget.value);
  if (!rankingPageSizes.includes(size)) return;
  if (rankingSnapshot) return void loadGroupRankings({ page: 1, size });
  saveRankingSize(size);
  goToRankingPage(1);
});
function saveRankingSize(size) {
  rankingPageSize = size;
  try { localStorage.setItem("relay-page-size:rankings", String(size)); } catch {}
}
byId("history-page-go").addEventListener("click", () => {
  const input = byId("history-page-input");
  const value = Number(input.value);
  const count = Math.max(1, Math.ceil(rankingVisibleCount / rankingPageSize));
  const error = byId("history-page-error");
  if (!Number.isInteger(value) || value < 1) {
    error.hidden = false;
    input.setAttribute("aria-invalid", "true");
    return;
  }
  error.hidden = true;
  input.setAttribute("aria-invalid", "false");
  goToRankingPage(Math.min(value, count));
});
byId("history-page-input").addEventListener("keydown", (event) => {
  if (event.key === "Enter") {
    event.preventDefault();
    byId("history-page-go").click();
  }
});
rankingRetry.addEventListener("click", () => {
  void loadGroupRankings({ refresh: true });
});
for (const id of ["retry", "history-refresh"]) {
  byId(id).addEventListener("click", () => void loadState({ force: true }));
}
window.setInterval(refreshStationTimes, 15000);
window.addEventListener("pagehide", pauseWorkbench);
document.addEventListener("visibilitychange", () => {
  refreshStationTimes();
  if (document.visibilityState === "visible") {
    if (workspaceDataPage === "overview" || workspaceDataPage === "stations" || workspaceDataPage === "groups") void loadState();
    if (workspaceDataPage === "stations" || relaySyncHasActiveWork(relaySyncState)) void readRelaySync();
    if (rankingQuery && rankingGroups === null && watchingGroups()) void loadGroupRankings();
  } else {
    pauseWorkbench();
    window.clearTimeout(relaySyncTimer);
  }
});
loadState();
