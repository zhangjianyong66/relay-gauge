"use strict";

const relayPercentFormat = new Intl.NumberFormat("zh-CN", { style: "percent", maximumFractionDigits: 1 });
const relayOutputSpeedFormat = new Intl.NumberFormat("zh-CN", { maximumFractionDigits: 1 });
const relayPageSizes = [10, 20, 50, 100, 200];
const relayCachePeriods = [5, 15, 30, 60];

function readRelayPageSize(key) {
  try {
    const value = Number(localStorage.getItem(`relay-page-size:${key}`));
    return relayPageSizes.includes(value) ? value : 10;
  } catch {
    return 10;
  }
}

function saveRelayPageSize(key, value) {
  try {
    localStorage.setItem(`relay-page-size:${key}`, String(value));
  } catch {
    // Keep pagination usable when browser storage is unavailable.
  }
}

function formatRelayPercent(value) {
  if (!Number.isFinite(value)) return "—";
  if (value > 0 && value < 0.001) return "< 0.1%";
  return relayPercentFormat.format(value);
}

function formatRelayOutputSpeed(value, unit = "Token/秒") {
  if (!Number.isFinite(value)) return "—";
  if (value > 0 && value < 0.1) return `< 0.1 ${unit}`;
  return `${relayOutputSpeedFormat.format(value)} ${unit}`;
}

function formatRelayGranularity(value) {
  if (!value) return "自动";
  const match = /^(\d*)(minute|hour|day|week|month)$/.exec(value);
  if (!match) return value;
  const amount = Number(match[1] || 1);
  const unit = { minute: "分钟", hour: "小时", day: "天", week: "周", month: "个月" }[match[2]];
  return `${amount} ${unit}`;
}

function createRelayOverview({ openRoute, showPage, refreshSettings }) {
  const overview = byId("relay-overview");
  const requests = byId("relay-requests");
  const channels = byId("relay-channels");
  const channelRequests = byId("relay-channel-requests");
  const refreshInterval = 15000;
  const activeRequestRefreshInterval = 1000;
  const activeRequestSpeedWindow = 1000;
  const activeRequestThresholds = [
    { level: "critical", elapsedMs: 60000, silenceMs: 10000 },
    { level: "warning", elapsedMs: 30000, silenceMs: 5000 },
  ];
  const activeCoverage = element("p", "field-note");
  const statusNames = { running: "处理中", success: "成功", error: "失败", disconnected: "客户端断开", interrupted: "服务中断" };
  const requestDateFormat = new Intl.DateTimeFormat("zh-CN", {
    year: "numeric", month: "2-digit", day: "2-digit", hour: "2-digit", minute: "2-digit", second: "2-digit",
    hourCycle: "h23", timeZone: "Asia/Shanghai",
  });
  const minuteTimeFormat = new Intl.DateTimeFormat("zh-CN", {
    hour: "2-digit", minute: "2-digit", hourCycle: "h23", timeZone: "Asia/Shanghai",
  });
  const countFormat = new Intl.NumberFormat("zh-CN");
  const requestDurationFormat = new Intl.NumberFormat("zh-CN", { minimumFractionDigits: 1, maximumFractionDigits: 1 });
  const protocolNames = new Map([["responses", "Responses"], ["chat_completions", "Chat Completions"]]);
  const nodeNames = new Map([["", "全部节点"], ["current", "当前节点"]]);
  const periodNames = new Map(["15", "30", "60"].map((minutes) => [minutes, `最近 ${minutes} 分钟`]));
  let currentPage;
  let settings;
  let currentStations;
  let failuresOnly = false;
  const scope = "current";
  let periodScope = "all";
  let metric = "rpm";
  let overviewData;
  let trendData;
  let trendRead;
  let overviewRead;
  let overviewTimer;
  let overviewCountdown;
  let activeRequestRead;
  let activeRequestStream;
  let activeRequestFallback;
  const activeRequestRateSamples = new Map();
  let activeRequestRevision = 0;
  let activeClockOffset = 0;
  let overviewRefreshAt;
  let focusedMinute;
  let detailOrigin;
  let minuteView;
  let cacheData;
  let cacheInRound;
  let trendInRound = false;
  let cacheRead;
  let cacheMinutes = 15;
  let cacheModel = "";
  let cacheStation = "";
  let cacheGroup = "";
  let cacheProtocol = "";
  let cachePage = 1;
  let cachePageSize = readRelayPageSize("cache-combinations");
  let cacheRequestPageSize = readRelayPageSize("cache-requests");
  let cacheView;
  const cacheMinuteButtons = new Map();
  const cacheCombinationButtons = new Map();

  function button(label, action, style = "outline") {
    const node = element("button", `button button-${style} button-small`, label);
    node.type = "button";
    node.addEventListener("click", action);
    return node;
  }

  function listPager(total, page, pageSize, changePage, changePageSize) {
    const pages = Math.max(1, Math.ceil(total / pageSize));
    const wrap = element("nav", "relay-pagination");
    wrap.setAttribute("aria-label", "列表分页");
    wrap.hidden = total === 0;
    const first = (page - 1) * pageSize + 1;
    const last = Math.min(page * pageSize, total);
    wrap.append(element("span", "field-note", total ? `${countFormat.format(first)}–${countFormat.format(last)} / 共 ${countFormat.format(total)} 条` : "共 0 条"));
    const controls = element("div", "relay-actions");
    controls.className += " relay-pagination-controls";
    const sizeLabel = element("label", "field-note relay-pagination-size", "每页");
    const sizeSelect = element("select", "input-small");
    sizeSelect.setAttribute("aria-label", "每页条数");
    for (const size of relayPageSizes) {
      const option = element("option", "", String(size));
      option.value = String(size);
      sizeSelect.append(option);
    }
    sizeSelect.value = String(pageSize);
    sizeSelect.addEventListener("change", () => {
      const size = Number(sizeSelect.value);
      if (relayPageSizes.includes(size)) changePageSize(size);
    });
    sizeLabel.append(sizeSelect, element("span", "", "条"));
    const previous = button("上一页", () => changePage(page - 1));
    const next = button("下一页", () => changePage(page + 1));
    previous.disabled = page <= 1;
    next.disabled = page >= pages;
    controls.append(sizeLabel);
    if (pages >= 3) {
      const firstPage = button("首页", () => changePage(1));
      firstPage.disabled = page <= 1;
      controls.append(firstPage);
    }
    controls.append(previous, element("span", "field-note", `第 ${countFormat.format(page)} / ${countFormat.format(pages)} 页`), next);
    if (pages >= 3) {
      const lastPage = button("尾页", () => changePage(pages));
      lastPage.disabled = page >= pages;
      controls.append(lastPage);
    }
    const jump = element("div", "relay-pagination-jump");
    const input = element("input", "input-small");
    input.type = "number";
    input.min = "1";
    input.max = String(pages);
    input.inputMode = "numeric";
    input.setAttribute("aria-label", "跳转到页码");
    input.placeholder = "页码";
    const error = element("span", "field-note relay-pagination-error", "请输入有效页码");
    error.hidden = true;
    const go = button("跳转", () => {
      const value = Number(input.value);
      if (!Number.isInteger(value) || value < 1) {
        error.hidden = false;
        input.setAttribute("aria-invalid", "true");
        return;
      }
      error.hidden = true;
      input.setAttribute("aria-invalid", "false");
      changePage(Math.min(value, pages));
    });
    input.addEventListener("keydown", (event) => {
      if (event.key === "Enter") {
        event.preventDefault();
        go.click();
      }
    });
    jump.append(input, go, error);
    controls.append(jump);
    wrap.append(controls);
    return wrap;
  }

  function panel(title, actions) {
    const node = element("section", "relay-overview-panel");
    const heading = element("div", "relay-overview-heading");
    heading.append(element("h2", "", title));
    if (actions) heading.append(actions);
    node.append(heading);
    return node;
  }

  function note(text, isError = false) {
    const node = element("p", isError ? "relay-overview-note is-error" : "relay-overview-note", text);
    node.setAttribute("role", "status");
    return node;
  }

  function table(headers, label) {
    const wrap = element("div", "relay-overview-table");
    wrap.tabIndex = 0;
    wrap.setAttribute("role", "region");
    wrap.setAttribute("aria-label", label);
    const grid = element("table");
    const header = element("tr");
    for (const label of headers) {
      const cell = element("th", "", label);
      cell.scope = "col";
      header.append(cell);
    }
    const thead = element("thead");
    thead.append(header);
    const body = element("tbody");
    grid.append(thead, body);
    wrap.append(grid);
    return { wrap, body };
  }

  const setup = element("section", "relay-overview-panel relay-overview-setup");
  setup.hidden = true;
  const routePanel = panel("模型路由", button("管理模型路由", () => showPage("models", { step: "route" }), "text"));
  const routeContent = element("div");
  routePanel.append(routeContent);

  function historyScope(label, onChange) {
    const select = element("select");
    select.setAttribute("aria-label", label);
    for (const [value, name] of nodeNames) {
      const option = element("option", "", name);
      option.value = value || "all";
      select.append(option);
    }
    select.value = "all";
    select.addEventListener("change", () => onChange(select.value));
    return select;
  }

  function addServiceSelector(actions) {
    const config = document.querySelector?.('meta[name="service-nodes"]')?.content;
    if (!config) return;
    const { current, nodes } = JSON.parse(config);
    if (nodes.length < 2) return;
    const label = element("label", "relay-overview-scope", "服务节点");
    const select = element("select");
    select.setAttribute("aria-label", "服务节点");
    for (const node of nodes) {
      const option = element("option", "", node.name);
      option.value = node.id;
      select.append(option);
    }
    select.value = current;
    select.addEventListener("change", () => {
      const target = nodes.find(node => node.id === select.value);
      if (!target || target.id === current) return;
      currentPage = null;
      stopOverviewRefresh();
      for (const view of [minuteView, periodView, cacheView]) view?.read?.abort();
      latencyDialogRead?.abort();
      overviewData = cacheData = trendData = focusedMinute = undefined;
      renderTrend();
      activeClockOffset = 0;
      overviewRequests.records = undefined;
      overviewRequests.error = null;
      clearPeriodDisplay();
      renderCachePanel();
      renderRequests(overviewRequests);
      renderMetrics();
      select.disabled = true;
      overviewStatus.hidden = false;
      overviewStatus.textContent = "正在切换服务节点，若无法连接请返回或刷新重试。";
      window.addEventListener?.("pageshow", event => { if (event.persisted) window.location.reload(); });
      try {
        window.location.assign(`${target.url}/service-node/${target.id}`);
      } catch {
        overviewStatus.textContent = "无法打开目标服务节点，请刷新后重试。";
      }
    });
    label.append(select);
    actions.append(label);
  }

  const overviewRefresh = button("立即刷新", () => {
    refreshHome(true);
    cancelActiveRequestRead();
    void refreshActiveRequests();
  });
  const metricActions = element("div", "relay-actions");
  addServiceSelector(metricActions);
  metricActions.append(overviewRefresh);
  const metricsPanel = element("section", "relay-overview-live relay-overview-panel");
  const metricsHeading = element("div", "relay-overview-heading");
  metricsHeading.append(element("h2", "", "实时状态"), metricActions);
  const metricCards = element("div", "relay-overview-metrics");
  const metricValues = new Map();
  const metricCardsByKey = new Map();
  const latencyMinutes = element("select", "input-small");
  latencyMinutes.setAttribute("aria-label", "平均指标统计窗口");
  for (const minutes of relayCachePeriods) {
    const option = element("option", "", `${minutes} 分钟`);
    option.value = String(minutes);
    latencyMinutes.append(option);
  }
  let latencyWindow = 5;
  const latencyWindowLabel = element("label", "relay-overview-scope", "耗时窗口");
  latencyWindowLabel.append(latencyMinutes);
  latencyMinutes.addEventListener("change", () => {
    latencyWindow = Number(latencyMinutes.value);
    overviewRead?.abort();
    overviewRead = undefined;
    overviewData = undefined;
    void refreshOverview();
  });
  metricActions.insertBefore(latencyWindowLabel, overviewRefresh);
  for (const [key, label, description] of [
    ["active", "当前并发", "正在处理的中转请求"],
    ["rpm", "RPM", "最近 60 秒内成功结束的请求"],
    ["tpm", "TPM", "最近 60 秒内成功请求的 Token"],
    ["cache", "缓存命中率", "最近 15 分钟 · 查看完整缓存分析"],
    ["output_tps", "平均输出速度", "按有效输出 Token 与完整耗时统计"],
    ["duration", "平均完整耗时", "按成功完成时间统计"],
  ]) {
    const card = button(label, () => {
      if (key === "cache") {
        openLiveAnalysis("cache", metricCardsByKey.get(key));
        void refreshCache();
        return;
      }
      if (key === "output_tps" || key === "duration") void openLatencySamples(key, metricCardsByKey.get(key));
      if (key === "rpm" || key === "tpm") {
        metric = key;
        renderTrend();
        openLiveAnalysis("trend", metricCardsByKey.get(key));
        void refreshTrend();
      }
    }, "quiet");
    card.classList.add("relay-overview-metric");
    card.dataset.metric = key;
    const value = element("strong", "relay-overview-value", "—");
    card.append(element("h3", "relay-overview-metric-label", label), value);
    if (description) card.append(element("span", "field-note", description));
    metricCards.append(card);
    metricValues.set(key, value);
    metricCardsByKey.set(key, card);
  }
  const overviewStatus = note("");
  const overviewUpdated = element("p", "field-note");
  metricsPanel.append(metricsHeading, metricCards, overviewStatus, overviewUpdated);

  const cachePeriods = element("div", "relay-overview-filters relay-cache-periods");
  cachePeriods.setAttribute("role", "group");
  cachePeriods.setAttribute("aria-label", "缓存统计时间范围");
  const cachePeriodButtons = new Map(relayCachePeriods.map((minutes) => {
    const control = button(`${minutes} 分钟`, () => {
      if (cacheMinutes === minutes) return;
      cacheMinutes = minutes;
      cachePage = 1;
      void refreshCache();
    }, "quiet");
    return [minutes, control];
  }));
  cachePeriods.append(...cachePeriodButtons.values());
  const cacheViewAll = button("查看全部组合", () => openCacheCombinations(cacheViewAll), "text");
  const cacheHeadingActions = element("div", "relay-actions");
  cacheHeadingActions.append(cachePeriods);
  const cachePanel = panel("缓存命中率", cacheHeadingActions);
  cachePanel.className += " relay-cache-panel";
  const cacheFilters = element("div", "relay-cache-filters");
  const cacheFilterChoices = {
    model: new Map([["", "全部模型"]]),
    station: new Map([["", "全部站点"]]),
    group: new Map([["", "全部分组"]]),
    protocol: new Map([["", "全部协议"], ...protocolNames]),
  };
  function cacheFilter(key, label) {
    const field = element("label", "", label);
    const select = element("select");
    select.dataset.cacheFilter = key;
    for (const [value, text] of cacheFilterChoices[key]) {
      const option = element("option", "", text);
      option.value = value;
      select.append(option);
    }
    select.addEventListener("change", () => {
      if (key === "model") cacheModel = select.value;
      if (key === "station") {
        cacheStation = select.value;
        cacheGroup = "";
      }
      if (key === "group") cacheGroup = select.value;
      if (key === "protocol") cacheProtocol = select.value;
      cachePage = 1;
      void refreshCache();
    });
    field.append(select);
    cacheFilters.append(field);
    return select;
  }
  const cacheModelSelect = cacheFilter("model", "模型");
  const cacheStationSelect = cacheFilter("station", "站点");
  const cacheGroupSelect = cacheFilter("group", "分组");
  const cacheProtocolSelect = cacheFilter("protocol", "协议");
  const cacheStatus = note("正在读取缓存指标…");
  const cacheSummary = element("div", "relay-cache-summary");
  const cacheTrend = element("div", "relay-cache-trend");
  const cacheVisuals = element("div", "relay-cache-visuals");
  cacheVisuals.append(cacheSummary, cacheTrend);
  const cacheNotices = element("p", "field-note relay-cache-notices");
  const cacheCombinationHeading = element("div", "relay-overview-heading relay-cache-combination-heading");
  cacheCombinationHeading.append(element("h3", "", "模型与渠道表现"), cacheViewAll);
  const cacheCombinations = element("div", "relay-cache-combinations");
  cachePanel.append(cacheFilters, cacheStatus, cacheVisuals, cacheNotices,
    cacheCombinationHeading, cacheCombinations);

  const trendControls = element("div", "relay-overview-filters relay-trend-controls");
  trendControls.setAttribute("role", "group");
  trendControls.setAttribute("aria-label", "趋势指标");
  const trendButtons = new Map(["rpm", "tpm"].map((key) => [key, button(key.toUpperCase(), () => {
    if (metric === key) return;
    metric = key;
    renderTrend();
  }, "quiet")]));
  trendControls.append(...trendButtons.values());
  const trendPanel = panel("请求趋势", trendControls);
  const trendContent = element("div");
  const trendLegend = element("p", "field-note relay-trend-legend");
  const trendGuide = element("p", "field-note", "点选分钟查看请求");
  const trendFooter = element("div", "relay-trend-footer");
  trendLegend.id = "relay-trend-legend";
  trendFooter.append(trendLegend, trendGuide);
  trendPanel.append(trendContent, trendFooter);
  const minuteButtons = new Map();
  let trendScroller;

  function renderSettings(nextSettings, nextStations, error) {
    settings = nextSettings;
    currentStations = nextStations;
    const hasStation = nextStations?.some((station) => station.imported) || Boolean(settings?.groups.length);
    const routes = Object.entries(settings?.routes ?? {}).sort(([left], [right]) =>
      left.localeCompare(right, "en", { numeric: true })
    );
    let nextStep;
    if (!hasStation && nextStations) {
      nextStep = ["接入第一个中转站", "导入上游站点后，可为模型选择分组并生成客户端 Key。", "导入中转站", () => showPage("stations")];
    } else if (hasStation && settings && !settings.groups.some(group => group.models.length)) {
      nextStep = ["暂无可用的模型分组", "请更新已导入站点的分组和模型清单，或导入其他中转站。", "前往中转站", () => showPage("stations")];
    } else if (hasStation && settings && !routes.length) {
      nextStep = ["为模型选择分组", "保存模型路由后，Codex 请求会发往选定的站点和分组。", "配置模型路由", () => showPage("models", { step: "route" })];
    } else if (hasStation && settings && !settings.key_id) {
      nextStep = ["取得 Codex 客户端 Key", "生成 Key 后，使用模型与接入页的地址和配置示例连接 Codex。", "生成客户端 Key", () => showPage("models", { step: "key" })];
    }
    setup.hidden = !nextStep;
    if (nextStep) {
      const [title, text, label, action] = nextStep;
      const description = element("div");
      description.append(element("h2", "", title), element("p", "field-note", text));
      setup.replaceChildren(description, button(label, action, "primary"));
    }

    if (!settings) {
      const message = error ? `读取模型路由失败。 ${error.message || error}` : "正在读取模型路由…";
      routeContent.replaceChildren(note(message, Boolean(error)));
      if (error) routeContent.append(button("重新读取", () => void refreshSettings()));
      return;
    }
    if (!routes.length) {
      routeContent.replaceChildren(note("尚未保存模型路由。"));
      return;
    }

    const availableGroups = new Map(settings.groups.map((group) => [group.id, group]));
    const stationGroupsById = new Map((nextStations ?? []).flatMap((station) => stationGroups(station)
      .filter((group) => !group.legacy)
      .map((group) => [group.id, { station: station.name, name: group.name }])));
    const list = element("ul", "relay-overview-routes");
    list.setAttribute("role", "list");
    list.setAttribute("aria-label", "当前模型路由");
    for (const [model, configured] of routes) {
      const groupIDs = Array.isArray(settings.route_channels?.[model]) ? settings.route_channels[model] : [configured];
      const groupID = groupIDs[0];
      const available = availableGroups.get(groupID);
      const group = available ?? stationGroupsById.get(groupID);
      const row = element("li", "relay-overview-route");
      const identity = element("div", "relay-overview-route-id");
      const details = element("div");
      const location = element("div", "relay-overview-route-location", group?.station || "—");
      location.append(element("span", "", group?.name || `分组 #${groupID}`));
      if (groupIDs.length > 1) location.append(element("small", "", `另有 ${groupIDs.length - 1} 条后备渠道`));
      details.append(element("strong", "relay-overview-model", model), location);
      identity.append(details);
      const canRoute = available?.models.includes(model);
      const actions = element("div", "relay-overview-route-actions");
      const editButton = button("查看路由", () => openRoute(model), "text");
      editButton.classList.add("relay-overview-arrow");
      editButton.setAttribute("aria-label", `查看 ${model} 当前路由`);
      actions.append(statusBadge(canRoute ? "可用" : "不可用", canRoute ? "success" : "error"), editButton);
      row.append(identity, actions);
      list.append(row);
    }
    routeContent.replaceChildren(list);
  }

  function statusBadge(label, status) {
    const node = element("span", "relay-overview-status", label);
    node.dataset.status = status;
    return node;
  }

  function requestStatus(item) {
    return Object.hasOwn(statusNames, item.status) ? statusNames[item.status] : "未知";
  }

  function requestRoute(item) {
    const station = item.station_name || (item.station_id ? `站点 #${item.station_id}` : "");
    const group = item.group_name || (item.group_id ? `分组 #${item.group_id}` : "");
    const capturePending = item.status === "running" && !item.reasoning_effort_recorded;
    if (!item.protocol || (!item.reasoning_effort_recorded && !capturePending)) {
      return { station: station || "历史记录未采集", group: group || "历史记录未采集" };
    }
    if (station || group) return { station: station || "站点未记录", group: group || "分组未记录" };
    const state = item.status === "running" ? "等待匹配" : "未匹配";
    return { station: `${state}站点`, group: `${state}分组` };
  }

  function requestRouteLabel(item) {
    const { station, group } = requestRoute(item);
    return `${station} / ${group}`;
  }

  function requestEgressLabel(item) {
    switch (item.egress_mode) {
      case "direct": return "直连";
      case "proxy": return `代理 · ${item.proxy_name || "节点不可用"}`;
      case "unselected": return "未选择线路";
      case "pending": return "等待路由";
      default: return "历史记录未采集";
    }
  }

  function reasoningEffortLabel(item) {
    if (!item.reasoning_effort_recorded) return item.status === "running" ? "等待请求参数" : "历史记录未采集";
    return item.reasoning_effort ? item.reasoning_effort : "未指定";
  }

  function requestCacheRate(item) {
    if (item.input_tokens_status === "invalid" || item.cached_tokens_status === "invalid") return "—";
    if (!Number.isFinite(item.input_tokens) || item.input_tokens <= 0) return "—";
    const cached = Number.isFinite(item.cached_tokens) ? item.cached_tokens : 0;
    return formatRelayPercent(cached / item.input_tokens);
  }

  function requestCacheState(item) {
    if (item.input_tokens_status === "invalid" || item.cached_tokens_status === "invalid") return "Token 用量异常，未计入缓存统计";
    if (item.input_tokens_status === "missing" || item.input_tokens == null) return "输入 Token 缺报，未计入缓存统计";
    if (item.input_tokens === 0) return "输入 Token 为 0，未计入缓存率";
    if (item.cached_tokens_status === "missing" || item.cached_tokens == null) return "缓存命中 Token 缺报，按 0 计入";
    if (item.cached_tokens > item.input_tokens) return "缓存命中 Token 超过输入 Token";
    return "用量完整";
  }

  function indexRequestList(view) {
    return view.page === "requests";
  }

  function requestTime(value) {
    const timestamp = Date.parse(value);
    if (!Number.isFinite(timestamp)) return element("span", "", "—");
    const fullTime = requestDateFormat.format(timestamp);
    const time = element("time", "", fullTime);
    time.dateTime = value;
    return time;
  }

  function requestDuration(milliseconds) {
    return Number.isFinite(milliseconds) && milliseconds >= 0 ? `${requestDurationFormat.format(milliseconds / 1000)} 秒` : "—";
  }

  function requestDurationCell(milliseconds, warningThreshold) {
    const formatted = requestDuration(milliseconds);
    const cell = element("td", "relay-overview-time", formatted);
    if (Number.isFinite(milliseconds) && milliseconds >= 0) {
      const isLong = milliseconds >= warningThreshold;
      cell.className += ` has-duration-indicator ${isLong ? "is-long" : "is-normal"}`;
      if (isLong) {
        cell.setAttribute("aria-label", `${formatted}，耗时偏长`);
      }
    }
    return cell;
  }

  function activeRequestNow() {
    return Date.now() + activeClockOffset;
  }

  function activeRequestElapsed(item, now = activeRequestNow()) {
    const startedAt = Date.parse(item.started_at);
    return Number.isFinite(startedAt) ? Math.max(0, now - startedAt) : 0;
  }

  function activeRequestStall(elapsed, outputAge) {
    const silence = outputAge ?? elapsed;
    for (const { level, elapsedMs, silenceMs } of activeRequestThresholds) {
      if (elapsed > elapsedMs) return { level, hint: `已用时间超过 ${elapsedMs / 1000} 秒` };
      if (silence > silenceMs) return { level, hint: `已超过 ${silenceMs / 1000} 秒未收到输出` };
    }
    return null;
  }

  function activeRequestByteSize(bytes) {
    const units = ["B", "KB", "MB", "GB", "TB"];
    let value = bytes;
    let unit = 0;
    while (value >= 1000 && unit < units.length - 1) {
      value /= 1000;
      unit += 1;
    }
    const formatted = unit === 0 && Number.isInteger(value)
      ? countFormat.format(value) : requestDurationFormat.format(value);
    return `${formatted} ${units[unit]}`;
  }

  function activeRequestByteRate(bytesPerSecond) {
    const units = ["B/s", "KB/s", "MB/s", "GB/s", "TB/s"];
    let value = bytesPerSecond;
    let unit = 0;
    while (value >= 1000 && unit < units.length - 1) {
      value /= 1000;
      unit += 1;
    }
    return `${requestDurationFormat.format(value)} ${units[unit]}`;
  }

  function activeRequestSpeed(item) {
    const state = activeRequestRateSamples.get(item.id);
    if (!state) return activeRequestByteRate(0);
    const cutoff = Date.now() - activeRequestSpeedWindow;
    while (state.samples.length > 0 && state.samples[0].at <= cutoff) state.samples.shift();
    const bytes = state.samples.reduce((total, sample) => total + sample.bytes, 0);
    return activeRequestByteRate(bytes);
  }

  function resetActiveRequestRateSample(item) {
    activeRequestRateSamples.set(item.id, { receivedBytes: Number(item.received_bytes), samples: [] });
  }

  function recordActiveRequestRate(item, at = Date.now()) {
    const receivedBytes = Number(item.received_bytes);
    let state = activeRequestRateSamples.get(item.id);
    if (!state) {
      resetActiveRequestRateSample(item);
      return;
    }
    if (receivedBytes < state.receivedBytes) {
      resetActiveRequestRateSample(item);
      return;
    }
    const delta = receivedBytes - state.receivedBytes;
    state.receivedBytes = receivedBytes;
    if (delta <= 0) return;
    const cutoff = at - activeRequestSpeedWindow;
    while (state.samples.length > 0 && state.samples[0].at <= cutoff) state.samples.shift();
    const latest = state.samples.at(-1);
    if (latest?.at === at) latest.bytes += delta;
    else state.samples.push({ at, bytes: delta });
  }

  function requestProtocol(protocol) {
    return protocolNames.get(protocol) ?? (protocol || "历史记录未采集");
  }

  function missingRequestUsage(item) {
    if (item.status === "interrupted") return "服务中断，未记录此字段";
    if (!item.protocol) return "历史记录未采集";
    if (item.status === "running") return "等待响应完成";
    if (!item.station_id && !item.station_name && !item.group_id && !item.group_name) return "未转发至上游";
    if (item.status === "disconnected") return "请求已取消，未收到此字段";
    return "上游未返回";
  }

  function appendRequestDetail(cell, trigger, item) {
    cell.append(trigger);
    if (item.status === "running") return;
    const cost = item.estimate?.amount != null ? "估算 " + requestEstimate(item) : "无法估算";
    const summary = element("small", "relay-request-estimate", cost);
    summary.title = requestEstimate(item);
    cell.append(summary);
  }

  function detailButton(item, action) {
    const trigger = button("查看详情", action, "text");
    trigger.dataset.requestId = item.id;
    trigger.setAttribute("aria-label", `查看请求 ${item.id} 详情`);
    trigger.setAttribute("aria-haspopup", "dialog");
    return trigger;
  }

  function requestView(page, limit) {
    const actions = element("div", "relay-actions");
    let all = null;
    let failures = null;
    let nodeScope;
    if (page === "requests") {
      const filters = element("div", "relay-overview-filters");
      filters.setAttribute("role", "group");
      filters.setAttribute("aria-label", "按请求状态筛选");
      all = button("全部", () => filterRequests(false), "quiet");
      failures = button("只看失败", () => filterRequests(true), "quiet");
      filters.append(all, failures);
      nodeScope = historyScope("历史节点范围", () => {
        requestRecords.pageNumber = 1;
        void refreshRequests();
      });
      actions.append(nodeScope, filters);
    }
    const refresh = page === "requests" ? button("刷新", () => {
      requestRecords.pageNumber = 1;
      void refreshRequests({ refresh: true });
    }) : null;
    if (refresh) actions.append(refresh);
    const node = panel(page === "overview" ? "正在请求" : "中转请求", actions);
    const content = element("div");
    const paging = element("div");
    const footer = element("div", "relay-overview-footer");
    footer.append(page === "overview" ? activeCoverage
      : element("p", "field-note", "查看已结束的中转请求，可按状态筛选并打开单笔详情。"));
    if (page === "overview") {
      const links = element("div", "relay-actions");
      links.append(button("查看全部请求", () => showPage("requests"), "text"),
        button("查看渠道统计", () => {
          showPage("channels");
          void readChannelStats(true);
        }, "text"));
      footer.append(links);
    }
    node.append(content, paging, footer);
    return { page, limit, node, content, paging, all, failures, nodeScope, refresh, buttons: new Map(), table: null, pageNumber: 1, total: 0 };
  }

  const overviewRequests = requestView("overview", 0);
  metricsPanel.append(overviewRequests.node);
  const requestRecords = requestView("requests", readRelayPageSize("requests"));
  const requestViews = new Map([["overview", overviewRequests], ["requests", requestRecords]]);
  const periodPanel = panel("时段统计");
  const periodControls = element("div", "relay-period-controls");
  const periodSelect = element("select");
  periodSelect.setAttribute("aria-label", "统计时间范围");
  for (const [value, label] of [["today", "北京时间今天"], ["24h", "最近 24 小时"], ["7d", "最近 7 天"], ["all", "全部历史"], ["custom", "自定义"]]) {
    const option = element("option", "", label);
    option.value = value;
    periodSelect.append(option);
  }
  const customRange = element("div", "relay-period-custom");
  customRange.hidden = true;
  const customFrom = element("input");
  customFrom.type = "datetime-local";
  customFrom.setAttribute("aria-label", "自定义起始时间（北京时间）");
  const customTo = element("input");
  customTo.type = "datetime-local";
  customTo.setAttribute("aria-label", "自定义结束时间（北京时间）");
  const customStatus = note("");
  customStatus.hidden = true;
  const customApply = button("应用范围", () => {
    if (!customFrom.value || !customTo.value || customTo.value <= customFrom.value) {
      customStatus.hidden = false;
      customStatus.className = "relay-overview-note is-error";
      customStatus.textContent = "结束时间必须晚于开始时间。";
      return;
    }
    customStatus.hidden = true;
    clearPeriodDisplay();
    periodRead?.abort();
    periodRead = undefined;
    void refreshPeriod();
  });
  const customFromLabel = element("label", "relay-period-time", "开始（北京时间）");
  customFromLabel.append(customFrom);
  const customToLabel = element("label", "relay-period-time", "结束（北京时间）");
  customToLabel.append(customTo);
  customRange.append(customFromLabel, customToLabel, customApply);
  periodControls.append(historyScope("时段节点范围", value => {
    periodScope = value;
    periodRead?.abort();
    periodRead = undefined;
    clearPeriodDisplay();
    void refreshPeriod();
  }), periodSelect, customRange);
  const periodResults = element("div", "relay-period-results");
  const periodTrend = element("section", "relay-period-trend");
  let periodGranularity = "auto";
  const periodTrendHeading = element("div", "relay-overview-heading");
  const periodTrendTitle = element("h3", "", "请求趋势");
  const periodGranularitySelect = element("select", "input-small");
  periodGranularitySelect.setAttribute("aria-label", "请求趋势粒度");
  for (const [value, label] of [["auto", "自动粒度"], ["1m", "1 分钟"], ["5m", "5 分钟"], ["15m", "15 分钟"], ["1h", "1 小时"], ["1d", "1 天"], ["1w", "1 周"], ["1mo", "1 个月"]]) {
    const option = element("option", "", label);
    option.value = value;
    periodGranularitySelect.append(option);
  }
  periodGranularitySelect.addEventListener("change", () => {
    periodGranularity = periodGranularitySelect.value;
    periodRead?.abort();
    periodRead = undefined;
    void refreshPeriod();
  });
  periodTrendHeading.append(periodTrendTitle, periodGranularitySelect);
  const periodTrendContent = element("div", "relay-period-chart");
  periodTrend.append(periodTrendHeading, periodTrendContent);
  const periodEstimate = element("section", "relay-period-estimates");
  const periodCoverage = element("section", "relay-period-coverage");
  const periodStatus = note("正在读取时段统计…");
  const periodSummary = new Map();
  for (const [key, label] of [["requests", "请求数"], ["input_tokens", "输入 Token"], ["output_tokens", "输出 Token"], ["total_tokens", "总 Token"]]) {
    const card = element("article", "relay-period-card");
    const value = element("strong", "relay-overview-value", "—");
    const detail = element("p", "field-note", "");
    card.append(element("h3", "", label), value, detail);
    periodResults.append(card);
    periodSummary.set(key, { card, value, detail });
  }
  periodPanel.append(periodControls, customStatus, periodStatus, periodResults, periodTrend, periodEstimate, periodCoverage);
  let periodData;
  let periodView;
  let periodRead;
  let period = "today";
  periodSelect.addEventListener("change", () => {
    clearPeriodDisplay();
    periodGranularity = "auto";
    periodGranularitySelect.value = "auto";
    periodRead?.abort();
    periodRead = undefined;
    period = periodSelect.value;
    customRange.hidden = period !== "custom";
    if (period !== "custom") void refreshPeriod();
  });
  const cacheAnchor = element("span");
  const trendAnchor = element("span");
  cachePanel.hidden = true;
  trendPanel.hidden = true;
  periodPanel.append(trendAnchor, trendPanel, cacheAnchor, cachePanel);
  overview.replaceChildren(setup, metricsPanel, periodPanel);
  requests.replaceChildren(requestRecords.node);

  function requestListHeaders(view) {
    if (view.page === "overview") {
      return ["模型", "请求时的线路", "思考强度", "首字耗时", "已接收字节", "已用时间", "最近输出", "实时传输速度", "操作"];
    }
    return indexRequestList(view)
      ? ["开始时间", "模型", "请求时的线路", "出站方式", "首字耗时", "完整耗时", "缓存率", "状态", "输出速度", "操作"]
      : ["开始时间", "模型", "协议", "请求时的站点", "请求时的分组", "首字耗时", "状态", "操作"];
  }

  function appendRequestRows(view, body, rows) {
    const indexList = indexRequestList(view);
    const activeList = view.page === "overview";
    const headers = requestListHeaders(view);
    for (const item of rows) {
      const row = element("tr");
      const { station, group } = requestRoute(item);
      const time = element("td", "relay-overview-time");
      time.append(requestTime(item.started_at));
      const state = element("td");
      state.append(statusBadge(requestStatus(item), item.status));
      const detail = element("td");
      const trigger = detailButton(item, () => openDetails(item, view));
      view.buttons.set(item.id, trigger);
      appendRequestDetail(detail, trigger, item);
      let cells;
      if (activeList) {
        const now = activeRequestNow();
        const elapsed = activeRequestElapsed(item, now);
        const elapsedCell = element("td", "relay-overview-time relay-active-elapsed", requestDuration(elapsed));
        const lastOutputAt = Date.parse(item.last_output_at || "");
        const outputAge = Number.isFinite(lastOutputAt) ? Math.max(0, now - lastOutputAt) : null;
        const stall = activeRequestStall(elapsed, outputAge);
        if (stall) {
          row.setAttribute("data-stall", stall.level);
          elapsedCell.title = stall.hint;
          elapsedCell.setAttribute("aria-label", `已用时间 ${elapsedCell.textContent}，${stall.hint}`);
        }
        const received = Number(item.received_bytes);
        const firstByte = Number.isFinite(item.first_byte_ms)
          ? requestDuration(item.first_byte_ms) : `等待首字 · ${requestDuration(elapsed)}`;
        const model = element("td", "relay-overview-model", item.model || "等待模型");
        const node = `处理节点 · ${item.node || "—"}`;
        model.title = `${model.textContent} · ${node}`;
        model.append(element("small", "relay-request-effort", node));
        const progress = (value) => element("td", "relay-overview-time", value);
        cells = [model,
          element("td", "relay-overview-recent-location", requestRouteLabel(item)),
          element("td", "relay-overview-recent-location", reasoningEffortLabel(item)),
          progress(firstByte),
          progress(activeRequestByteSize(Number.isFinite(received) && received >= 0 ? received : 0)),
          elapsedCell,
          progress(outputAge === null ? "未输出" : `${requestDuration(outputAge)}前`),
          progress(activeRequestSpeed(item))];
      } else if (indexList) {
        const model = element("td", "relay-overview-model", item.model);
        const effort = reasoningEffortLabel(item);
        model.append(element("small", "relay-request-effort", effort));
        model.title = `${item.model} · 思考强度 ${effort}`;
        cells = [
          time, model,
          element("td", "relay-overview-recent-location", requestRouteLabel(item)),
          element("td", "relay-overview-recent-location", requestEgressLabel(item)),
          requestDurationCell(item.first_byte_ms, 5000),
          item.status === "running" ? element("td", "relay-overview-time", "进行中") : requestDurationCell(item.duration_ms, 60000),
          element("td", "relay-overview-time", requestCacheRate(item)), state,
          element("td", "relay-overview-time", formatRelayOutputSpeed(item.output_tps, "t/s")),
        ];
      } else {
        cells = [time, element("td", "relay-overview-model", item.model),
          element("td", "relay-overview-protocol", requestProtocol(item.protocol)),
          element("td", "relay-overview-recent-location", station), element("td", "relay-overview-recent-location", group),
          element("td", "relay-overview-time", requestDuration(item.first_byte_ms)), state];
      }
      cells.push(detail);
      cells.forEach((cell, index) => {
        cell.setAttribute("data-label", headers[index]);
        if (index < headers.length - 1 && !cell.title) cell.setAttribute("title", cell.textContent);
      });
      row.append(...cells);
      body.append(row);
    }
  }

  function requestListTable(view, label = "中转请求列表") {
    const { wrap, body } = table(requestListHeaders(view), label);
    wrap.className += " relay-overview-request-table";
    if (indexRequestList(view)) wrap.className += " relay-overview-index-table";
    if (view.page === "overview") wrap.className += " relay-overview-recent-table relay-overview-active-table";
    view.table = wrap;
    return body;
  }

  function renderRequests(view) {
    if (view.all && view.failures) {
      view.all.setAttribute("aria-pressed", String(!failuresOnly));
      view.failures.setAttribute("aria-pressed", String(failuresOnly));
    }
    if (view.refresh) {
      view.nodeScope.disabled = Boolean(view.reading);
      view.refresh.setAttribute("aria-disabled", String(Boolean(view.reading)));
      view.refresh.textContent = view.reading ? "刷新中…" : "刷新";
    }
    const status = view.error ? `读取中转请求失败。 ${view.error}` :
      view.records ? "" : view.reading ? (view.page === "overview" ? "正在读取在途请求…" : "正在读取中转请求…") : "";
    const rows = view.records;
    if (view.page === "overview") {
      activeCoverage.textContent = "显示当前节点仍在处理的 Responses 和 Chat Completions 请求。";
      if (rows) metricValues.get("active").textContent = countFormat.format(rows.length);
    }
    const active = document.activeElement;
    const focusedId = active?.dataset?.requestId;
    const priorButton = active && view.buttons.get(focusedId) === active;
    const tableFocused = active && active === view.table;
    view.buttons.clear();
    view.table = null;
    const content = status ? [note(status, Boolean(view.error))] : [];
    if (rows?.length) {
      appendRequestRows(view, requestListTable(view, view.page === "overview" ? "正在处理的请求列表" : "中转请求列表"), rows);
      content.push(view.table);
    } else if (rows && !view.error) {
      content.push(note(view.page === "overview" ? "当前没有正在处理的请求。" : failuresOnly ? "最近记录中没有失败请求。" : "暂无中转请求。"));
    }
    view.content.replaceChildren(...content);
    view.paging.replaceChildren();
    if (view.page === "requests" && view.records) {
      if (view.asOf) view.paging.append(element("span", "field-note", "更新于 "), requestTime(view.asOf));
      view.paging.append(listPager(view.total, view.pageNumber, view.limit, (page) => {
        view.pageNumber = page;
        void refreshRequests({ paging: true });
      }, (size) => {
        view.limit = size;
        view.pageNumber = 1;
        saveRelayPageSize("requests", size);
        void refreshRequests({ paging: true });
      }));
    }
    if (view.page === currentPage && !dialog.open) {
      if (priorButton) (view.buttons.get(focusedId) ?? view.failures ?? view.table)?.focus({ preventScroll: true });
      else if (tableFocused) (view.table ?? view.failures)?.focus({ preventScroll: true });
    }
  }

  function filterRequests(onlyFailures) {
    if (failuresOnly === onlyFailures) return;
    failuresOnly = onlyFailures;
    requestRecords.pageNumber = 1;
    if (currentPage === "requests") void refreshRequests();
    renderRequests(requestRecords);
  }

  // Share only the rendered result for this event-loop turn, never a later refresh.
  function rememberHistoryRead(view, read) {
    view.completed = read;
    setTimeout(() => { if (view.completed === read) view.completed = null; }, 0);
  }

  async function refreshRequests({ paging = false, refresh = false } = {}) {
    if (currentPage === "overview") return refreshHome(refresh);
    const view = requestRecords;
    if (currentPage !== "requests") return;
    const params = new URLSearchParams({ page: String(view.pageNumber), page_size: String(view.limit), summary: "1" });
    if (view.nodeScope.value === "current") params.set("scope", "current");
    if (failuresOnly) params.set("status", "error");
    if (paging && view.snapshot) params.set("snapshot", view.snapshot);
    const key = params.toString();
    if (!refresh && view.completed?.key === key) return;
    if (view.read?.key === key && !view.read.signal.aborted && (!refresh || view.read.refresh)) return view.read.done;
    view.completed = null;
    view.read?.abort();
    const read = Object.assign(new AbortController(), { key, paging, refresh });
    view.read = read;
    read.done = readRequestPage(view, read, params);
    return read.done;
  }

  async function readRequestPage(view, read, params) {
    view.reading = true;
    view.error = null;
    view.records = null;
    renderRequests(view);
    try {
      const result = await request(`/api/codex/requests?${params}`, undefined, { signal: read.signal, refresh: read.refresh });
      if (read.signal.aborted) return;
      if (!Array.isArray(result?.requests)) throw new Error("工作台返回的中转请求无法识别。");
      view.records = result.requests;
      view.total = Number(result.total) || 0;
      view.snapshot = result.snapshot;
      view.asOf = result.as_of;
      rememberHistoryRead(view, read);
    } catch (error) {
      if (!read.signal.aborted) view.error = error.message;
    } finally {
      if (view.read === read && !read.signal.aborted) {
        view.read = null;
        view.reading = false;
        renderRequests(view);
      }
    }
  }

  function stopOverviewRefresh() {
    clearTimeout(overviewTimer);
    clearTimeout(overviewCountdown);
    overviewTimer = undefined;
    overviewCountdown = undefined;
    overviewRefreshAt = undefined;
    overviewUpdated.hidden = true;
    overviewRead?.abort();
    overviewRead = undefined;
    cancelActiveRequestStream();
    cacheRead?.abort();
    cacheRead = undefined;
    trendRead?.abort();
    trendRead = undefined;
    cacheView?.read?.abort();
    periodRead?.abort();
    periodRead = undefined;
  }

  function cancelActiveRequestRead() {
    activeRequestRead?.abort();
    activeRequestRead = undefined;
    overviewRequests.reading = false;
  }

  function cancelActiveRequestStream() {
    cancelActiveRequestRead();
    activeRequestStream?.close();
    activeRequestStream = undefined;
    clearInterval(activeRequestFallback);
    activeRequestFallback = undefined;
    activeRequestRateSamples.clear();
  }

  function applyActiveRequestSnapshot(result, fromStream = false) {
    if (!Array.isArray(result?.requests) || result.partial || typeof result.as_of !== "string" || !Number.isFinite(Date.parse(result.as_of))) {
      throw new Error("工作台返回的在途请求无法识别。");
    }
    if (new Set(result.requests.map(item => item?.id)).size !== result.requests.length ||
        result.requests.some((item) => typeof item?.id !== "string" || !item.id || item.status !== "running" ||
        !Number.isFinite(Date.parse(item.started_at)) || !Number.isFinite(item.received_bytes) ||
        Number(item.received_bytes) < 0)) {
      throw new Error("工作台返回的在途请求字段无法识别。");
    }
    activeClockOffset = Date.parse(result.as_of) - Date.now();
    if (fromStream) {
      activeRequestRevision += 1;
      activeRequestRateSamples.clear();
      result.requests.forEach(resetActiveRequestRateSample);
    } else {
      const activeIDs = new Set(result.requests.map((item) => item.id));
      result.requests.forEach((item) => recordActiveRequestRate(item));
      for (const id of activeRequestRateSamples.keys()) {
        if (!activeIDs.has(id)) activeRequestRateSamples.delete(id);
      }
    }
    overviewRequests.records = [...result.requests].sort(compareActiveRequests);
    overviewRequests.error = null;
    renderRequests(overviewRequests);
  }

  function applyActiveRequestEvent(event) {
    let data;
    try {
      data = JSON.parse(event.data);
      if (event.type === "snapshot") {
        applyActiveRequestSnapshot(data, true);
        cancelActiveRequestRead();
        clearInterval(activeRequestFallback);
        activeRequestFallback = undefined;
        return;
      }
      if (event.type === "upsert") {
        if (!data || data.status !== "running" || typeof data.id !== "string" ||
            !Number.isFinite(Date.parse(data.started_at)) || !Number.isFinite(Number(data.received_bytes)) ||
            Number(data.received_bytes) < 0) throw new Error("工作台返回的在途请求字段无法识别。");
        recordActiveRequestRate(data);
        const requests = (overviewRequests.records || []).filter((item) => item.id !== data.id);
        requests.push(data);
        requests.sort(compareActiveRequests);
        overviewRequests.records = requests;
        activeRequestRevision += 1;
      } else if (event.type === "remove") {
        if (typeof data?.id !== "string") throw new Error("工作台返回的在途请求编号无法识别。");
        activeRequestRateSamples.delete(data.id);
        overviewRequests.records = (overviewRequests.records || []).filter((item) => item.id !== data.id);
        activeRequestRevision += 1;
      }
      overviewRequests.error = null;
      renderRequests(overviewRequests);
    } catch (error) {
      overviewRequests.error = error.message || String(error);
      renderRequests(overviewRequests);
    }
  }

  function compareActiveRequests(left, right) {
    const startDifference = left.started_at < right.started_at ? -1 : left.started_at > right.started_at ? 1 : 0;
    if (startDifference !== 0) return startDifference;
    return left.id < right.id ? -1 : left.id > right.id ? 1 : 0;
  }

  function startActiveRequestStream() {
    if (currentPage !== "overview" || document.hidden || activeRequestStream) return;
    if (typeof EventSource !== "function") {
      if (!activeRequestFallback) activeRequestFallback = setInterval(() => void refreshActiveRequests(), activeRequestRefreshInterval);
      void refreshActiveRequests();
      return;
    }
    const stream = new EventSource(`/api/codex/active-requests/events?scope=${scope}`);
    activeRequestStream = stream;
    const isCurrent = () => activeRequestStream === stream && currentPage === "overview" && !document.hidden;
    const onEvent = event => {
      if (isCurrent() && (!activeRequestFallback || event.type === "snapshot")) applyActiveRequestEvent(event);
    };
    stream.addEventListener("snapshot", onEvent);
    stream.addEventListener("upsert", onEvent);
    stream.addEventListener("remove", onEvent);
    stream.onerror = () => {
      if (!isCurrent()) return;
      if (!activeRequestFallback) {
        void refreshActiveRequests();
        activeRequestFallback = setInterval(() => void refreshActiveRequests(), activeRequestRefreshInterval);
      }
    };
  }

  async function refreshActiveRequests() {
    if (currentPage !== "overview" || document.hidden || activeRequestRead) return;
    const view = overviewRequests;
    view.reading = true;
    if (!view.records) renderRequests(view);
    const read = new AbortController();
    activeRequestRead = read;
    const revision = activeRequestRevision;
    try {
      const result = await request(`/api/codex/active-requests?scope=${scope}`, undefined, { signal: read.signal });
      if (activeRequestRead !== read) return;
      if (revision !== activeRequestRevision) return;
      applyActiveRequestSnapshot(result);
    } catch (error) {
      if (activeRequestRead !== read || read.signal.aborted) return;
      if (revision !== activeRequestRevision) return;
      view.error = error.message;
    } finally {
      if (activeRequestRead === read) {
        activeRequestRead = undefined;
        view.reading = false;
        renderRequests(view);
      }
    }
  }

  function updateOverviewCountdown() {
    const remaining = Math.max(0, Math.ceil((overviewRefreshAt - Date.now()) / 1000));
    const label = overviewStatus.className.includes("is-error") ? "自动重试" : "自动刷新";
    const lastUpdated = overviewData ? `最近更新 ${requestDateFormat.format(Date.parse(overviewData.as_of))} · ` : "";
    overviewUpdated.textContent = `${lastUpdated}${label} · ${remaining} 秒`;
  }

  function startOverviewCountdown() {
    clearTimeout(overviewTimer);
    clearTimeout(overviewCountdown);
    overviewRefreshAt = Date.now() + refreshInterval;
    overviewUpdated.hidden = false;
    updateOverviewCountdown();
    overviewTimer = setTimeout(() => {
      overviewTimer = undefined;
      refreshHome();
    }, refreshInterval);
    const tick = () => {
      updateOverviewCountdown();
      if (currentPage === "overview" && !document.hidden) {
        if (activeRequestRead) renderRequests(overviewRequests);
        else if (overviewRequests.records) renderRequests(overviewRequests);
        overviewCountdown = setTimeout(tick, activeRequestRefreshInterval);
      }
    };
    overviewCountdown = setTimeout(tick, 1000);
  }

  // A round lasts until its next timer, not just until the first fetch resolves.
  // Neither SSE updates nor a faster component completing starts another read.
  function refreshHome(refresh = false) {
    if (currentPage !== "overview" || document.hidden) return;
    if (!refresh && (overviewTimer !== undefined || overviewRead)) return;
    if (refresh) {
      overviewRead?.abort();
      periodRead?.abort();
      overviewRead = periodRead = undefined;
    }
    trendInRound = false;
    cacheInRound = undefined;
    const live = refreshOverview(refresh);
    void refreshPeriod(refresh);
    if (dialog.open && liveAnalysis?.panel === trendPanel) void refreshTrend(refresh);
    if (dialog.open && liveAnalysis?.panel === cachePanel) void refreshCache({ refresh });
    return live;
  }

  async function refreshOverview(refresh = false) {
    if (currentPage !== "overview" || document.hidden || overviewRead) return;
    clearTimeout(overviewTimer);
    clearTimeout(overviewCountdown);
    overviewTimer = undefined;
    overviewCountdown = undefined;
    if (overviewData) {
      overviewUpdated.hidden = false;
      overviewUpdated.textContent = "正在更新…";
    }
    const read = new AbortController();
    overviewRead = read;
    overviewRefresh.setAttribute("aria-disabled", "true");
    if (!overviewData) {
      overviewStatus.hidden = false;
      overviewStatus.className = "relay-overview-note";
      overviewStatus.textContent = "正在读取实时指标…";
      overviewUpdated.hidden = true;
      renderMetrics();
    }
    try {
      const data = await request(`/api/codex/overview/live?scope=${scope}&minutes=${latencyWindow}`, undefined, { signal: read.signal, refresh });
      if (overviewRead !== read) return;
      if (!Number.isFinite(Date.parse(data?.as_of)) || !validCount(data.rpm) || !validCount(data.tpm) ||
          !(data.cache_rate === null || validCount(data.cache_rate)) ||
          !validAverage(data.output_tps, "average_tps") || !validAverage(data.duration, "average_ms")) {
        throw new Error("工作台返回的实时指标无法识别。");
      }
      overviewData = data;
      overviewStatus.hidden = true;
      overviewStatus.className = "relay-overview-note";
      overviewUpdated.hidden = false;
      renderMetrics();
      if (cacheView && dialog.open && !detailOrigin?.cache) {
        cacheView.params.set("as_of", data.as_of);
        void readCacheDialog(cacheView, refresh);
      }
    } catch (error) {
      if (overviewRead !== read) return;
      overviewStatus.hidden = false;
      overviewStatus.className = "relay-overview-note is-error";
      overviewStatus.textContent = `更新实时指标失败。 ${error.message || error}`;
    } finally {
      if (overviewRead === read) {
        overviewRead = undefined;
        overviewRefresh.setAttribute("aria-disabled", "false");
        if (!document.hidden && currentPage === "overview") startOverviewCountdown();
      }
    }
  }

  function validAverage(data, field) {
    return validCount(data?.samples) && (data.samples ? validCount(data[field]) : data[field] === null);
  }

  function validCount(value) {
    return Number.isFinite(value) && value >= 0;
  }

  function clearPeriodDisplay() {
    periodData = undefined;
    periodStatus.hidden = true;
    periodStatus.textContent = "";
    for (const item of periodSummary.values()) {
      item.value.textContent = "—";
      item.detail.textContent = "";
    }
    periodEstimate.replaceChildren();
    periodCoverage.replaceChildren();
    periodTrendContent.replaceChildren();
  }

  function formatTokenCount(value) {
    if (value == null) return "—";
    try {
      return new Intl.NumberFormat("zh-CN").format(BigInt(String(value)));
    } catch {
      return countFormat.format(Number(value));
    }
  }

  async function refreshPeriod(refresh = false) {
    if (currentPage !== "overview" || document.hidden || periodRead) return;
    const params = new URLSearchParams({ scope: periodScope, period, granularity: periodGranularity });
    if (period === "custom") {
      if (!customFrom.value || !customTo.value || customTo.value <= customFrom.value) {
        customStatus.hidden = false;
        customStatus.className = "relay-overview-note is-error";
        customStatus.textContent = "结束时间必须晚于开始时间。";
        return;
      }
      params.set("from", `${customFrom.value}:00+08:00`);
      params.set("to", `${customTo.value}:00+08:00`);
    }
    const read = new AbortController();
    periodRead = read;
    periodStatus.hidden = false;
    periodStatus.className = "relay-overview-note";
    periodStatus.textContent = periodData ? "正在更新时段统计…" : "正在读取时段统计…";
    try {
      const data = await request(`/api/codex/overview/period?${params}`, undefined, { signal: read.signal, refresh });
      if (periodRead !== read || read.signal.aborted) return;
      if (!Number.isFinite(Date.parse(data?.as_of)) || data.period !== period || !validCount(data.requests?.total) ||
          !["total", "success", "error", "disconnected", "interrupted", "running"].every(key => validCount(data.requests?.[key])) ||
          !["input_tokens", "output_tokens", "total_tokens"].every(key => data[key] &&
            validCount(data[key].known_count) && validCount(data[key].missing_count))) {
        throw new Error("时段统计数据无法识别。");
      }
      periodData = data;
      periodStatus.hidden = false;
      periodStatus.textContent = `时段更新 ${requestDateFormat.format(Date.parse(data.as_of))}`;
      periodStatus.className = "relay-overview-note";
      const requestCard = periodSummary.get("requests");
      requestCard.value.textContent = countFormat.format(data.requests.total);
      requestCard.detail.textContent = `成功 ${countFormat.format(data.requests.success)} · 失败 ${countFormat.format(data.requests.error)} · 客户端断开 ${countFormat.format(data.requests.disconnected)} · 服务中断 ${countFormat.format(data.requests.interrupted)}`;
      for (const key of ["input_tokens", "output_tokens", "total_tokens"]) {
        const stats = data[key];
        const card = periodSummary.get(key);
        card.value.textContent = stats.known_sum == null ? "—" : formatTokenCount(stats.known_sum);
        card.detail.textContent = `已知 ${countFormat.format(stats.known_count)} 笔 · 缺报 ${countFormat.format(stats.missing_count)} 笔`;
      }
      renderPeriodDashboard(data);
    } catch (error) {
      if (periodRead !== read || read.signal.aborted) return;
      periodStatus.hidden = false;
      periodStatus.className = "relay-overview-note is-error";
      periodStatus.textContent = `读取时段统计失败。 ${error.message || error}`;
    } finally {
      if (periodRead === read) periodRead = undefined;
    }
  }

  function renderPeriodDashboard(data) {
    const estimateHeading = element("div", "relay-overview-heading");
    estimateHeading.append(element("h3", "", "估算费用"));
    const estimateSummary = element("p", "field-note", `可估算 ${countFormat.format(data.estimated_requests)} 笔 · 缺少估算依据 ${countFormat.format(data.unestimated_requests)} 笔`);
    const estimates = element("div", "relay-period-estimate-list");
    if (data.estimates?.length) {
      for (const item of data.estimates) {
        estimates.append(element("p", "relay-period-estimate", `${item.currency || "未标币种"} ${item.amount} · ${countFormat.format(item.requests)} 笔`));
      }
    } else {
      estimates.append(note(data.requests.total ? "此范围没有可估算金额。" : "此范围没有请求。"));
    }
    periodEstimate.replaceChildren(estimateHeading, estimateSummary, estimates);

    const coverageHeading = element("div", "relay-overview-heading");
    coverageHeading.append(element("h3", "", "费用估算覆盖"));
    const coverageRows = element("div", "relay-period-coverage-list");
    const reasonLabels = {
      usage_missing: "用量缺失",
      official_price_missing: "官方价格缺失",
      group_quote_missing: "分组报价缺失",
      cache_usage_invalid: "缓存用量异常",
    };
    for (const item of data.estimate_reasons ?? []) {
      const action = button(`${reasonLabels[item.code] || item.code} · ${countFormat.format(item.requests)} 笔 · ${formatRelayPercent(item.ratio)}`, () => {
        openPeriodRequests(data, item);
      }, "quiet");
      action.classList.add("relay-period-reason");
      action.disabled = item.requests === 0;
      coverageRows.append(action);
    }
    periodCoverage.replaceChildren(coverageHeading, coverageRows);

    const points = data.trend ?? [];
    const maximum = Math.max(1, ...points.map(point => point.requests));
    const graph = element("div", "relay-period-bars");
    graph.setAttribute("role", "group");
    graph.setAttribute("aria-label", `按请求开始时间统计，${formatRelayGranularity(data.granularity) || "无"}粒度`);
    for (const point of points) {
      const buttonNode = element("button", "relay-period-bar");
      buttonNode.type = "button";
      buttonNode.style.setProperty("--bar-height", `${Math.max(2, point.requests / maximum * 100)}%`);
      const start = new Date(point.from);
      const label = requestDateFormat.format(start);
      buttonNode.setAttribute("aria-label", `${label}，${countFormat.format(point.requests)} 笔请求`);
      buttonNode.title = `${label} · ${countFormat.format(point.requests)} 笔`;
      buttonNode.append(element("span", "relay-period-bar-value", countFormat.format(point.requests)));
      buttonNode.addEventListener("click", () => openPeriodRequests(point));
      graph.append(buttonNode);
    }
    const hasTrendData = points.some(point => point.requests > 0);
    periodTrendContent.replaceChildren(hasTrendData ? graph : note("此时间范围没有请求趋势数据。"));
    periodTrendTitle.textContent = `请求趋势 · ${formatRelayGranularity(data.granularity)}`;
    const rangeHours = data.from && data.to ? (Date.parse(data.to) - Date.parse(data.from)) / 3600000 : Infinity;
    for (const option of periodGranularitySelect.options) {
      const maximumHours = { "1m": 24, "5m": 24 * 14, "15m": 24 * 52, "1h": 24 * 200, "1d": 24 * 365 * 13, "1w": 24 * 365 * 96, "1mo": 24 * 365 * 400 }[option.value];
      option.disabled = option.value !== "auto" && rangeHours > maximumHours;
    }
    const guide = element("p", "field-note", `按请求开始时间 · ${formatRelayGranularity(data.granularity)} 粒度 · ${points.length} 桶${hasTrendData ? " · 点选柱体查看请求" : ""}`);
    periodTrendContent.append(guide);
  }

  function openPeriodRequests(range, selection = range) {
    const { from, to } = range;
    const { requests: expected, snapshot, code: reason } = selection;
    periodView?.read?.abort();
    if (!snapshot) {
      periodView = null;
      displayDetails("时段请求明细", [note("缺少时段快照，请刷新页面或升级服务节点。", true)], [], "period-requests");
      return;
    }
    const params = new URLSearchParams({ scope: periodScope, period: "bucket", from, to, snapshot });
    if (reason) params.set("reason", reason);
    periodView = { params, expected, pageNumber: 1, pageSize: 10, buttons: new Map(), trigger: document.activeElement };
    dialog.dataset.view = "period-requests";
    dialogTitle.textContent = reason ? "费用原因请求明细" : "趋势请求明细";
    void readPeriodRequests(periodView);
  }

  function periodChanged() {
    dialogBody.replaceChildren(note("记录已变化，正在刷新时段统计。请关闭后重新选择。", true));
    periodRead?.abort();
    periodRead = undefined;
    clearPeriodDisplay();
    void refreshPeriod(true);
  }

  async function readPeriodRequests(view) {
    view.read?.abort();
    const read = new AbortController();
    view.read = read;
    const current = () => periodView === view && view.read === read && !read.signal.aborted &&
      currentPage === "overview" && dialog.open && dialog.dataset.view === "period-requests";
    const params = new URLSearchParams(view.params);
    params.set("page", String(view.pageNumber));
    params.set("page_size", String(view.pageSize));
    view.records = null;
    view.buttons.clear();
    dialogBody.replaceChildren(note("正在读取请求明细…"));
    if (!dialog.open) dialog.showModal();
    try {
      const data = await request(`/api/codex/overview/period/requests?${params}`, undefined, { signal: read.signal });
      if (!current()) return;
      if (!Array.isArray(data.requests) || !validCount(data.total)) throw new Error("时段请求明细无法识别。");
      if (!data.snapshot || data.snapshot !== params.get("snapshot") || data.total !== view.expected) return periodChanged();
      view.records = data.requests;
      view.total = data.total;
      renderPeriodRequests(view);
    } catch (error) {
      if (!current()) return;
      if (error.status === 409) return periodChanged();
      dialogBody.replaceChildren(note(`读取请求明细失败。 ${error.message || error}`, true), button("重试", () => void readPeriodRequests(view)));
    }
  }

  function renderPeriodRequests(view) {
    dialog.dataset.view = "period-requests";
    const parts = [];
    const labels = ["开始时间", "模型", "请求时线路", "状态", "Token", "操作"];
    if (view.records.length) {
      const { wrap, body } = table(labels, "时段请求明细");
      wrap.className += " relay-overview-request-table";
      for (const item of view.records) {
        const row = element("tr");
        const started = element("td", "relay-overview-time");
        started.append(requestTime(item.started_at));
        const detail = element("td");
        const trigger = detailButton(item, () => {
          detailOrigin = { id: item.id, period: view, dialogScroll: dialogBody.scrollTop };
          renderDetails(item);
        });
        detail.append(trigger);
        row.append(started, element("td", "relay-overview-model", item.model),
          element("td", "", requestRouteLabel(item)), element("td", "", requestStatus(item)),
          element("td", "", item.total_tokens == null ? "用量缺报" : formatTokenCount(item.total_tokens)), detail);
        view.buttons.set(item.id, trigger);
        body.append(row);
      }
      parts.push(wrap, listPager(view.total, view.pageNumber, view.pageSize, page => {
        view.pageNumber = page;
        void readPeriodRequests(view);
      }, size => {
        view.pageSize = size;
        view.pageNumber = 1;
        void readPeriodRequests(view);
      }));
    } else {
      parts.push(note("当前范围内没有匹配请求。"));
    }
    dialogBody.replaceChildren(...parts);
  }

  function returnToPeriod() {
    const { period: view, id, dialogScroll } = detailOrigin;
    detailOrigin = null;
    periodView = view;
    renderPeriodRequests(view);
    dialogBody.scrollTop = dialogScroll;
    (view.buttons.get(id) ?? dialogClose).focus({ preventScroll: true });
  }

  function cacheQuery({ asOf, page = 1, pageSize = 3, minute } = {}) {
    const params = new URLSearchParams({ scope, minutes: String(cacheMinutes), page: String(page), page_size: String(pageSize) });
    if (cacheModel) params.set("model", cacheModel);
    if (cacheStation) params.set("station_id", cacheStation);
    if (cacheGroup) params.set("group_id", cacheGroup);
    if (cacheProtocol) params.set("protocol", cacheProtocol);
    if (asOf) params.set("as_of", asOf);
    if (minute) params.set("minute", minute);
    return params;
  }

  function validCacheMetrics(metrics) {
    return metrics && validCount(metrics.requests) && validCount(metrics.cache_samples) &&
      validCount(metrics.input_tokens) && validCount(metrics.cached_tokens) &&
      ["input_missing", "cache_missing", "cache_assumed_zero", "invalid_usage", "cache_exceeds_input"]
        .every((key) => validCount(metrics[key])) &&
      (metrics.cache_rate === null || Number.isFinite(metrics.cache_rate) && metrics.cache_rate >= 0);
  }

  function updateCacheFilterOptions(data) {
    const models = new Map([["", "全部模型"], ...(data.models ?? []).map((model) => [model, model])]);
    const stations = new Map([["", "全部站点"], ...(data.stations ?? []).map((station) => [String(station.id), station.name || `站点 #${station.id}`])]);
    const selectedStation = cacheStation;
    const groups = new Map([["", "全部分组"], ...(data.groups ?? [])
      .filter((group) => !selectedStation || String(group.station_id) === selectedStation)
      .map((group) => [String(group.id), group.name || `分组 #${group.id}`])]);
    if (cacheModel && !models.has(cacheModel)) models.set(cacheModel, cacheModel);
    if (cacheStation && !stations.has(cacheStation)) stations.set(cacheStation, cacheStationSelect.selectedOptions[0]?.textContent || `站点 #${cacheStation}`);
    if (cacheGroup && !groups.has(cacheGroup)) groups.set(cacheGroup, cacheGroupSelect.selectedOptions[0]?.textContent || `分组 #${cacheGroup}`);
    for (const [select, options, current] of [
      [cacheModelSelect, models, cacheModel], [cacheStationSelect, stations, cacheStation], [cacheGroupSelect, groups, cacheGroup],
      [cacheProtocolSelect, cacheFilterChoices.protocol, cacheProtocol],
    ]) {
      const children = [...options].map(([value, label]) => {
        const option = element("option", "", label);
        option.value = value;
        return option;
      });
      select.replaceChildren(...children);
      select.value = options.has(current) ? current : children[0]?.value ?? "";
    }
    cacheModel = cacheModelSelect.value;
    cacheStation = cacheStationSelect.value;
    cacheGroup = cacheGroupSelect.value;
    cacheProtocol = cacheProtocolSelect.value;
  }

  async function refreshCache({ refresh = false } = {}) {
    if (currentPage !== "overview" || document.hidden) return;
    const params = cacheQuery().toString();
    if (!refresh && cacheData && cacheInRound === params) return;
    cacheRead?.abort();
    const read = new AbortController();
    cacheRead = read;
    if (cacheData && cacheData.params !== params) cacheData = undefined;
    cacheStatus.hidden = false;
    cacheStatus.className = "relay-overview-note";
    cacheStatus.textContent = cacheData ? "正在更新缓存指标…" : "正在读取缓存指标…";
    if (!cacheData) renderCachePanel();
    try {
      const data = await request(`/api/codex/overview/cache?${params}`, undefined, { signal: read.signal, refresh });
      if (cacheRead !== read || read.signal.aborted) return;
      if (typeof data?.as_of !== "string" || !Number.isFinite(Date.parse(data.as_of)) ||
          !validCacheMetrics(data.summary) || !Array.isArray(data.trend) || !Array.isArray(data.combinations) ||
          !data.trend.every((point) => Number.isFinite(Date.parse(point.minute)) && validCacheMetrics(point)) ||
          !data.combinations.every((item) => typeof item.model === "string" && validCacheMetrics(item))) {
        throw new Error("工作台返回的缓存指标无法识别。");
      }
      cacheData = { ...data, params };
      cacheInRound = params;
      cachePage = data.page || 1;
      updateCacheFilterOptions(data);
      cacheStatus.textContent = `最近更新 ${requestDateFormat.format(Date.parse(data.as_of))}`;
      renderCachePanel();
    } catch (error) {
      if (cacheRead !== read || read.signal.aborted) return;
      cacheStatus.hidden = false;
      cacheStatus.className = "relay-overview-note is-error";
      cacheStatus.textContent = `读取缓存指标失败。 ${error.message || error}`;
      if (!cacheData) renderCachePanel();
    } finally {
      if (cacheRead === read) cacheRead = undefined;
    }
  }

  function cacheTooltip(metrics) {
    const lines = [
      `缓存率 ${formatRelayPercent(metrics.cache_rate)}`,
      `输入 Token ${countFormat.format(metrics.input_tokens)}`,
      `缓存命中 Token ${countFormat.format(metrics.cached_tokens)}`,
      `可计算请求 ${countFormat.format(metrics.cache_samples)} / ${countFormat.format(metrics.requests)}`,
      `输入缺报 ${countFormat.format(metrics.input_missing)}`,
      `缓存命中缺报 ${countFormat.format(metrics.cache_missing)}，其中 ${countFormat.format(metrics.cache_assumed_zero)} 笔按 0 计入`,
      `异常用量 ${countFormat.format(metrics.invalid_usage)}`,
      `缓存命中超过输入 ${countFormat.format(metrics.cache_exceeds_input)}`,
    ];
    return lines.join(" · ");
  }

  function renderCacheNotices(metrics) {
    const notices = [
      `输入缺报 ${countFormat.format(metrics.input_missing)} 笔`,
      `缓存命中缺报 ${countFormat.format(metrics.cache_missing)} 笔，其中 ${countFormat.format(metrics.cache_assumed_zero)} 笔按 0 计入`,
      "输入缺报与缓存命中缺报计数可能重叠",
      `异常用量 ${countFormat.format(metrics.invalid_usage)} 笔`,
      `缓存命中超过输入 ${countFormat.format(metrics.cache_exceeds_input)} 笔`,
    ];
    cacheNotices.textContent = notices.join(" · ");
  }

  function renderCachePanel() {
    for (const [minutes, control] of cachePeriodButtons) {
      control.setAttribute("aria-pressed", String(minutes === cacheMinutes));
    }
    const metrics = cacheData?.summary;
    if (!metrics) {
      cacheSummary.replaceChildren();
      cacheTrend.replaceChildren(note(cacheStatus.textContent || "暂无缓存指标。"));
      cacheNotices.textContent = "";
      cacheCombinations.replaceChildren();
      cacheViewAll.hidden = true;
      return;
    }
    cacheViewAll.hidden = !(cacheData.total > cacheData.combinations.length);
    const summaryCard = element("div", "relay-cache-summary-card");
    const summaryRate = element("strong", "relay-cache-rate", formatRelayPercent(metrics.cache_rate));
    const detail = element("div", "relay-cache-summary-details");
    detail.append(
      element("span", "", `输入 ${countFormat.format(metrics.input_tokens)} Token`),
      element("span", "", `命中 ${countFormat.format(metrics.cached_tokens)} Token`),
      element("span", "", `${countFormat.format(metrics.cache_samples)} / ${countFormat.format(metrics.requests)} 笔可计算`),
    );
    summaryCard.append(element("span", "field-note", "总体缓存命中率"), summaryRate, detail);
    cacheSummary.replaceChildren(summaryCard);
    renderCacheTrend(cacheData.trend);
    renderCacheNotices(metrics);
    renderCacheCombinations(cacheData.combinations);
  }

  function renderCacheTrend(series) {
    cacheMinuteButtons.clear();
    if (!series.length) {
      cacheTrend.replaceChildren(note("此时段暂无缓存数据。"));
      return;
    }
    const maximum = Math.max(1, ...series.map((point) => Number.isFinite(point.cache_rate) ? point.cache_rate : 0));
    const ceiling = Math.max(1, Math.ceil(maximum * 10) / 10);
    const chart = element("div", "relay-cache-chart");
    const axis = element("div", "relay-cache-axis");
    axis.setAttribute("aria-hidden", "true");
    for (const value of [ceiling, ceiling / 2, 0]) axis.append(element("span", "", formatRelayPercent(value)));
    const graph = element("div", "relay-cache-graph");
    graph.style.setProperty("--minutes", series.length);
    const plot = element("div", "relay-cache-plot");
    plot.setAttribute("role", "group");
    plot.setAttribute("aria-label", "每分钟缓存命中率趋势。使用左右方向键浏览分钟");
    const drawing = element("div", "relay-cache-drawing");
    const width = 1000 / series.length;
    const segments = [];
    let segment = [];
    for (const [index, point] of series.entries()) {
      if (!Number.isFinite(point.cache_rate)) {
        if (segment.length) segments.push(segment);
        segment = [];
        continue;
      }
      segment.push(`${((index + 0.5) * width).toFixed(2)},${(150 * (1 - point.cache_rate / ceiling)).toFixed(2)}`);
    }
    if (segment.length) segments.push(segment);
    const paths = segments.map((points) => `<polyline class="relay-cache-line" points="${points.join(" ")}"/>`).join("");
    const grid = [0, 75, 150].map((y) => `<path d="M0 ${y}H1000"/>`).join("");
    drawing.innerHTML = `<svg viewBox="0 0 1000 150" preserveAspectRatio="none" aria-hidden="true"><g class="relay-cache-grid">${grid}</g>${paths}</svg>`;
    plot.append(drawing);
    const ticks = element("div", "relay-cache-ticks");
    ticks.setAttribute("aria-hidden", "true");
    const tickPositions = new Set([0, Math.round((series.length - 1) / 2), series.length - 1]);
    for (const [index, point] of series.entries()) {
      const timestamp = Date.parse(point.minute);
      const label = `${requestDateFormat.format(timestamp)} · ${cacheTooltip(point)}`;
      const target = element("button", "relay-cache-minute");
      target.type = "button";
      target.title = label;
      target.setAttribute("aria-label", label);
      target.setAttribute("aria-haspopup", "dialog");
      target.dataset.minute = point.minute;
      target.tabIndex = index === series.length - 1 ? 0 : -1;
      if (Number.isFinite(point.cache_rate)) {
        const marker = element("span", "relay-cache-marker");
        marker.style.bottom = `${point.cache_rate / ceiling * 100}%`;
        target.append(marker);
      }
      target.addEventListener("click", () => openCacheRequests(undefined, target, point.minute));
      target.addEventListener("keydown", (event) => {
        const nextIndex = { ArrowLeft: Math.max(0, index - 1), ArrowRight: Math.min(index + 1, series.length - 1),
          Home: 0, End: series.length - 1 }[event.key];
        if (nextIndex === undefined) return;
        event.preventDefault();
        plot.children[nextIndex + 1]?.focus();
      });
      plot.append(target);
      cacheMinuteButtons.set(point.minute, target);
      if (tickPositions.has(index)) ticks.append(element("span", "", minuteTimeFormat.format(timestamp)));
    }
    graph.append(plot, ticks);
    chart.append(axis, graph);
    cacheTrend.replaceChildren(chart);
  }

  function renderCacheCombinations(combinations) {
    cacheCombinationButtons.clear();
    if (!combinations.length) {
      cacheCombinations.replaceChildren(note("所选范围内暂无成功请求。"));
      return;
    }
    const labels = ["模型", "渠道", "缓存率", "请求数", "缓存命中 / 输入 Token", "覆盖与数据状态"];
    const { wrap, body } = table(labels, "模型与渠道缓存统计");
    wrap.className += " relay-cache-table";
    const rows = [...combinations].sort((left, right) => right.requests - left.requests ||
      left.model.localeCompare(right.model) || left.station_name.localeCompare(right.station_name) || left.group_name.localeCompare(right.group_name));
    for (const item of rows.slice(0, 3)) {
      const row = element("tr");
      const channel = `${item.station_name || "未匹配站点"} / ${item.group_name || "未匹配分组"}`;
      const coverage = `${countFormat.format(item.cache_samples)} / ${countFormat.format(item.requests)} 笔可计算` +
        ` · 缓存命中缺报 ${countFormat.format(item.cache_missing)} 笔，其中 ${countFormat.format(item.cache_assumed_zero)} 笔按 0 计入` +
        ` · 输入缺报 ${countFormat.format(item.input_missing)} 笔` +
        ` · 异常用量 ${countFormat.format(item.invalid_usage)} 笔` +
        ` · 缓存命中超过输入 ${countFormat.format(item.cache_exceeds_input)} 笔`;
      const cells = [element("td", "relay-overview-model", item.model), element("td", "", channel),
        element("td", "relay-channel-metric", formatRelayPercent(item.cache_rate)),
        element("td", "relay-channel-metric", countFormat.format(item.requests)),
        element("td", "relay-channel-metric", `${countFormat.format(item.cached_tokens)} / ${countFormat.format(item.input_tokens)}`),
        element("td", "relay-channel-coverage", coverage)];
      cells.forEach((cell, index) => cell.setAttribute("data-label", labels[index]));
      row.append(...cells);
      row.tabIndex = 0;
      row.setAttribute("role", "button");
      row.setAttribute("aria-label", `${item.model}，${channel}，${formatRelayPercent(item.cache_rate)}，查看缓存明细`);
      row.dataset.cacheCombination = `${item.model}:${item.station_id}:${item.group_id}`;
      row.addEventListener("click", () => openCacheRequests(item, row));
      row.addEventListener("keydown", (event) => {
        if (event.key === "Enter" || event.key === " ") {
          event.preventDefault();
          openCacheRequests(item, row);
        }
      });
      cacheCombinationButtons.set(row.dataset.cacheCombination, row);
      body.append(row);
    }
    cacheCombinations.replaceChildren(wrap);
  }

  function renderMetrics() {
    for (const [key, value] of metricValues) {
      if (key === "active") {
        value.textContent = overviewRequests.records ? countFormat.format(overviewRequests.records.length) : "—";
      } else if (key === "rpm" || key === "tpm") {
        value.textContent = overviewData ? countFormat.format(overviewData[key]) : "—";
      } else if (key === "output_tps") {
        const data = overviewData?.[key];
        value.textContent = data?.average_tps == null ? "—" : formatRelayOutputSpeed(data.average_tps, "t/s");
        const sampleCount = data ? `有效 ${countFormat.format(data.samples)} 笔` : "等待统计";
        metricCardsByKey.get(key)?.querySelector(".field-note")?.replaceChildren(document.createTextNode(sampleCount));
      } else if (key === "duration") {
        const data = overviewData?.[key];
        value.textContent = data?.average_ms == null ? "—" : `${requestDurationFormat.format(data.average_ms / 1000)} 秒`;
        const sampleCount = data ? `有效 ${countFormat.format(data.samples)} 笔` : "等待统计";
        metricCardsByKey.get(key)?.querySelector(".field-note")?.replaceChildren(document.createTextNode(sampleCount));
        const card = metricCardsByKey.get(key);
        const seconds = data?.average_ms == null ? null : data.average_ms / 1000;
        const [warning, critical] = [60, 120];
        card?.toggleAttribute("data-latency-good", seconds != null && seconds < warning);
        card?.toggleAttribute("data-latency-warning", seconds != null && seconds >= warning && seconds < critical);
        card?.toggleAttribute("data-latency-critical", seconds != null && seconds >= critical);
      } else if (key === "cache") {
        const rate = overviewData?.cache_rate;
        value.textContent = Number.isFinite(rate) ? formatRelayPercent(rate) : "—";
      }
    }
  }

  async function refreshTrend(refresh = false) {
    if (currentPage !== "overview" || document.hidden) return;
    if (!refresh && trendInRound) return;
    trendRead?.abort();
    const read = new AbortController();
    trendRead = read;
    try {
      const data = await request(`/api/codex/overview/trend?scope=${scope}`, undefined, { signal: read.signal, refresh });
      if (trendRead !== read || read.signal.aborted) return;
      if (!Number.isFinite(Date.parse(data?.as_of)) || !Array.isArray(data.trend) ||
          data.trend.some(point => !Number.isFinite(Date.parse(point?.minute)) || !validCount(point.rpm) || !validCount(point.tpm))) {
        throw new Error("趋势数据无法识别。");
      }
      trendData = data;
      trendInRound = true;
      renderTrend();
    } catch (error) {
      if (trendRead !== read || read.signal.aborted) return;
      trendContent.replaceChildren(note(`读取趋势失败。 ${error.message || error}`, true));
    } finally {
      if (trendRead === read) trendRead = undefined;
    }
  }

  function setFocusedMinute(minute) {
    const previous = minuteButtons.get(focusedMinute);
    if (previous) previous.tabIndex = -1;
    focusedMinute = minute;
    const next = minuteButtons.get(minute);
    if (next) next.tabIndex = 0;
  }

  function renderTrend() {
    // Keep the displayed minutes and their focus targets while a minute is open.
    if (minuteView) return;
    for (const [key, control] of trendButtons) control.setAttribute("aria-pressed", String(key === metric));
    const series = trendData?.trend;
    const plottedScope = scope;
    const plottedMetric = metric;
    const asOf = trendData?.as_of;
    const description = metric === "rpm" ? "每分钟成功结束的请求数" : "每分钟成功请求的总 Token，缺报按 0 汇总";
    trendLegend.textContent = series?.length ? `最近 ${series.length} 分钟 · ${description} · 更新 ${requestDateFormat.format(Date.parse(asOf))}` : description;
    trendGuide.hidden = !series?.length;
    const restoreFocus = document.activeElement === minuteButtons.get(focusedMinute) && Boolean(focusedMinute);
    const scrollLeft = trendScroller?.scrollLeft;
    minuteButtons.clear();
    if (!series?.length) {
      trendScroller = undefined;
      trendContent.replaceChildren(note(overviewRequests.error ? "暂未取得趋势数据。" :
        series ? "暂无趋势数据。" : "正在读取趋势…"));
      return;
    }
    const maximum = series.reduce((peak, point) => Math.max(peak, point[metric]), 0);
    const step = Math.max(1, Math.ceil(maximum / 3));
    const ceiling = 3 * step;
    const axis = element("div", "relay-trend-axis");
    axis.setAttribute("aria-hidden", "true");
    for (const value of [ceiling, 2 * step, step, 0]) axis.append(element("span", "", countFormat.format(value)));
    const scroller = element("div", "relay-trend-scroll");
    const graph = element("div", "relay-trend-graph");
    graph.style.setProperty("--minutes", series.length);
    const plot = element("div", "relay-trend-plot");
    plot.setAttribute("role", "group");
    plot.setAttribute("aria-label", `${metric.toUpperCase()} 趋势，使用左右方向键选择分钟`);
    plot.setAttribute("aria-describedby", trendLegend.id);
    const drawing = element("div", "relay-trend-drawing");
    const columnWidth = 1000 / series.length;
    const line = series.map((point, index) => {
      const x = (index + 0.5) * columnWidth;
      const y = 150 * (1 - point[metric] / ceiling);
      return `${x.toFixed(2)},${y.toFixed(2)}`;
    }).join(" ");
    const grid = [0, 50, 100, 150].map(y => `<path d="M0 ${y}H1000"/>`).join("");
    drawing.innerHTML = `<svg viewBox="0 0 1000 150" preserveAspectRatio="none" aria-hidden="true">
      <g class="relay-trend-grid">${grid}</g>
      <polygon class="relay-trend-area" points="${columnWidth / 2},150 ${line} ${1000 - columnWidth / 2},150"/>
      <polyline class="relay-trend-line" points="${line}"/>
    </svg>`;
    plot.append(drawing);
    const ticks = element("div", "relay-trend-ticks");
    ticks.setAttribute("aria-hidden", "true");
    const tickPositions = new Set([0, Math.round((series.length - 1) / 3), Math.round(2 * (series.length - 1) / 3), series.length - 1]);
    for (const [index, point] of series.entries()) {
      const timestamp = Date.parse(point.minute);
      const time = requestDateFormat.format(timestamp);
      const unit = metric === "rpm" ? "笔成功请求" : "Token";
      const label = `${time} · ${countFormat.format(point[metric])} ${unit}`;
      const target = element("button", "relay-trend-minute");
      target.type = "button";
      target.title = label;
      target.setAttribute("aria-label", label);
      target.setAttribute("aria-haspopup", "dialog");
      target.dataset.minute = point.minute;
      target.tabIndex = -1;
      const marker = element("span", "relay-trend-marker");
      marker.style.bottom = `${point[metric] / ceiling * 100}%`;
      target.append(marker);
      target.addEventListener("focus", () => setFocusedMinute(point.minute));
      target.addEventListener("click", () => openMinute({ point, asOf, scope: plottedScope, metric: plottedMetric }));
      target.addEventListener("keydown", (event) => {
        const nextIndex = { ArrowLeft: Math.max(0, index - 1), ArrowRight: Math.min(index + 1, series.length - 1),
          Home: 0, End: series.length - 1 }[event.key];
        if (nextIndex === undefined) return;
        event.preventDefault();
        minuteButtons.get(series[nextIndex].minute).focus();
      });
      minuteButtons.set(point.minute, target);
      plot.append(target);
      if (tickPositions.has(index)) ticks.append(element("span", "", minuteTimeFormat.format(timestamp)));
    }
    graph.append(plot, ticks);
    scroller.append(graph);
    trendScroller = scroller;
    const chart = element("div", "relay-trend-chart");
    chart.append(axis, scroller);
    trendContent.replaceChildren(chart);
    const nearestMinute = Date.parse(focusedMinute) < Date.parse(series[0].minute) ? series[0].minute : series.at(-1).minute;
    setFocusedMinute(minuteButtons.has(focusedMinute) ? focusedMinute : nearestMinute);
    scroller.scrollLeft = scrollLeft ?? scroller.scrollWidth;
    if (restoreFocus && !dialog.open) minuteButtons.get(focusedMinute).focus({ preventScroll: true });
  }

  function capturePosition(table) {
    return { x: window.scrollX, y: window.scrollY, top: table?.scrollTop ?? 0 };
  }

  function restorePosition(position, table) {
    if (table) {
      table.scrollTop = position.top;
    }
    window.scrollTo(position.x, position.y);
  }

  const filterBar = element("div", "relay-channel-filters");
  const channelPeriod = element("p", "field-note relay-channel-scope");
  const channelContent = element("div");
  const channelPaging = element("div");
  const statsActions = element("div", "relay-actions");
  const updateStats = button("刷新", () => void readChannelStats(true, false, true));
  statsActions.append(button("返回中转概览", () => showPage("overview"), "quiet"), updateStats);
  const channelStatsPanel = panel("实际站点与分组", statsActions);
  const channelCoverage = element("p", "field-note relay-channel-scope",
    "仅统计已结束的 Responses 和 Chat Completions 请求。");
  channelStatsPanel.append(filterBar, channelPeriod, channelCoverage, channelContent, channelPaging);
  channels.append(channelStatsPanel);
  let channelWindow;
  const channelReads = {};
  let statsError;
  let channelRows = [];
  let channelOptions = [];
  let channelSnapshot;
  let channelTotal = 0;
  let channelPage = 1;
  let channelPageSize = readRelayPageSize("channels");
  let channelTable;
  let activeChannelView;

  function setOptions(select, options) {
    const selected = select.value;
    if (selected && !options.has(selected)) options.set(selected, select.selectedOptions[0]?.textContent ?? selected);
    const nodes = [...options].map(([value, label]) => {
      const option = element("option", "", label);
      option.value = value;
      return option;
    });
    select.replaceChildren(...nodes);
    select.value = options.has(selected) ? selected : nodes[0].value;
  }

  function channelFilter(key, label, options, change) {
    const field = element("label", "", label);
    const select = element("select");
    select.dataset.channelFilter = key;
    select.addEventListener("change", change);
    setOptions(select, options);
    field.append(select);
    filterBar.append(field);
    return select;
  }

  const channelNode = channelFilter("node", "节点", nodeNames, () => void readChannelStats());
  const channelStation = channelFilter("station_id", "站点", new Map([["", "全部站点"]]), () => {
    channelPage = 1;
    if (!channelOptions.some((row) => matchesStation(row) && String(row.group_id) === channelGroup.value)) channelGroup.value = "";
    updateGroupOptions();
    void readChannelStats();
  });
  const channelGroup = channelFilter("group_id", "分组", new Map([["", "全部分组"]]), () => {
    channelPage = 1;
    void readChannelStats();
  });
  const channelModel = channelFilter("model", "模型", new Map([["", "全部模型"]]), () => void readChannelStats());
  const channelProtocol = channelFilter("protocol", "协议", new Map([["", "全部协议"], ...protocolNames]), () => void readChannelStats());
  const channelMinutes = channelFilter("minutes", "时段", periodNames, () => void readChannelStats(true));
  channelMinutes.value = "30";

  function channelQuery(renew = false) {
    const params = new URLSearchParams(renew ? {} : channelWindow ?? {});
    for (const [name, select] of [["node", channelNode], ["model", channelModel], ["protocol", channelProtocol]]) {
      if (select.value) params.set(name, select.value);
    }
    return params;
  }

  function channelStationLabel(row) {
    if (row.station_id) return row.station_name || `站点 #${row.station_id}`;
    return row.group_id ? "站点未记录" : "未匹配站点";
  }

  function channelGroupLabel(row) {
    if (row.group_id) return row.group_name || `分组 #${row.group_id}`;
    return row.station_id ? "分组未记录" : "未匹配分组";
  }

  function matchesStation(row) {
    return !channelStation.value || channelStation.value === String(row.station_id);
  }

  function updateGroupOptions() {
    const options = new Map([["", "全部分组"]]);
    for (const row of channelOptions.filter(matchesStation)) addChannelOption(options, row.group_id, channelGroupLabel(row), "未匹配或未记录分组");
    setOptions(channelGroup, options);
  }

  function addChannelOption(options, id, label, unknownLabel) {
    const key = String(id);
    options.set(key, id === 0 && options.has(key) && options.get(key) !== label ? unknownLabel : label);
  }

  function updateChannelOptions(models) {
    setOptions(channelModel, new Map([["", "全部模型"], ...models.map((name) => [name, name])]));
    const stations = new Map([["", "全部站点"]]);
    for (const row of channelOptions) addChannelOption(stations, row.station_id, channelStationLabel(row), "未匹配或未记录站点");
    setOptions(channelStation, stations);
    updateGroupOptions();
  }

  function renderChannelStats() {
    if (channelReads.pending || statsError) return;
    const rows = channelRows;
    if (!rows.length) {
      channelTable = null;
      channelPaging.replaceChildren();
      channelContent.replaceChildren(note("此范围内暂无渠道请求。"));
      return;
    }
    const labels = ["站点", "分组", "请求数", "成功", "失败", "用户取消", "服务中断", "成功率",
      "成功请求平均耗时", "平均首字耗时", "平均输出速度", "缓存命中率", "操作"];
    const { wrap, body } = table(labels, "渠道统计列表");
    wrap.className += " relay-channel-table";
    for (const item of rows) {
      const station = channelStationLabel(item);
      const group = channelGroupLabel(item);
      const row = element("tr");
      const cells = [element("td", "relay-channel-name", station), element("td", "relay-channel-name", group)];
      const metrics = [item.requests, item.success, item.failed, item.canceled, item.interrupted ?? 0].map((count) => countFormat.format(count));
      metrics.push(formatRelayPercent(item.success_rate), requestDuration(item.avg_duration_ms),
        requestDuration(item.avg_first_byte_ms), formatRelayOutputSpeed(item.output_tps));
      cells.push(...metrics.map((metric) => element("td", "relay-channel-metric", metric)));
      const cache = element("td", "relay-channel-metric", formatRelayPercent(item.cache_rate));
      cache.append(element("span", "relay-channel-coverage", `${countFormat.format(item.cache_samples)} / ${countFormat.format(item.requests)} 笔`));
      cells.push(cache);
      const action = element("td");
      const trigger = button("查看请求", () => openChannelRequests(item, trigger), "text");
      trigger.setAttribute("aria-label", `查看 ${station} ${group} 的请求`);
      action.append(trigger);
      for (const fee of item.estimates ?? []) {
        action.append(element("small", "relay-channel-coverage", `估算 ${fee.amount} ${fee.currency} · ${fee.requests} 笔`));
      }
      if (item.unestimated_requests) action.append(element("small", "relay-channel-coverage", `缺报 ${item.unestimated_requests} 笔`));
      cells.push(action);
      cells.forEach((cell, index) => cell.setAttribute("data-label", labels[index]));
      row.append(...cells);
      body.append(row);
    }
    channelTable = wrap;
    channelContent.replaceChildren(wrap);
    channelPaging.replaceChildren(listPager(channelTotal, channelPage, channelPageSize, (page) => {
      channelPage = page;
      void readChannelStats(false, true);
    }, (size) => {
      channelPageSize = size;
      channelPage = 1;
      saveRelayPageSize("channels", size);
      void readChannelStats(false, true);
    }));
  }

  async function readChannelStats(renew = false, paging = false, refresh = false) {
    if (!paging) channelPage = 1;
    const params = channelQuery(renew);
    if (renew || !channelWindow) params.set("minutes", channelMinutes.value);
    if (channelStation.value) params.set("station_id", channelStation.value);
    if (channelGroup.value) params.set("group_id", channelGroup.value);
    params.set("page", String(channelPage));
    params.set("page_size", String(channelPageSize));
    if (paging) params.set("snapshot", channelSnapshot);
    const key = params.toString();
    if (!refresh && channelReads.completed?.key === key) return;
    if (channelReads.pending?.key === key && !channelReads.pending.signal.aborted && (!refresh || channelReads.pending.refresh)) return;
    channelReads.completed = null;
    if (renew) channelWindow = null;
    channelPaging.replaceChildren();
    channelReads.pending?.abort();
    const read = Object.assign(new AbortController(), { key, renew, paging, refresh });
    channelReads.pending = read;
    statsError = false;
    updateStats.textContent = "刷新中…";
    updateStats.disabled = true;
    channelPeriod.replaceChildren();
    channelContent.replaceChildren(note("正在读取渠道统计…"));
    try {
      const result = await request(`/api/codex/channel-stats?${params}`, undefined, { signal: read.signal, refresh });
      if (read.signal.aborted) return;
      if (!Array.isArray(result?.channels) || !Array.isArray(result?.models) || !result.from || !result.to || !result.snapshot) {
        throw new Error("工作台返回的渠道统计无法识别，请刷新或升级。");
      }
      channelWindow = { from: result.from, to: result.to };
      channelSnapshot = result.snapshot;
      rememberHistoryRead(channelReads, read);
      channelRows = result.channels;
      channelOptions = result.options ?? [];
      channelTotal = result.total;
      updateChannelOptions(result.models);
      channelPeriod.replaceChildren(element("span", "", "按开始时间统计 · "), requestTime(result.from),
        element("span", "", " 至 "), requestTime(result.to), element("span", "", " · 更新于 "), requestTime(result.as_of || result.to));
      updateStats.textContent = "刷新";
    } catch (error) {
      if (read.signal.aborted) return;
      statsError = true;
      updateStats.textContent = error.status === 409 ? "刷新" : "重试";
      channelContent.replaceChildren(note(`读取渠道统计失败。 ${error.message}`, true));
    }
    channelReads.pending = null;
    updateStats.disabled = false;
    renderChannelStats();
  }

  function openChannelRequests(item, trigger) {
    const params = channelQuery();
    const scope = [nodeNames.get(channelNode.value), channelModel.value || "全部模型",
      protocolNames.get(channelProtocol.value) ?? "全部协议", periodNames.get(channelMinutes.value)];
    const scopeLabel = element("p", "field-note relay-channel-scope");
    scopeLabel.append(element("span", "", `${scope.join(" · ")} · `), requestTime(params.get("from")),
      element("span", "", " 至 "), requestTime(params.get("to")));
    const position = capturePosition(channelTable);
    openScopedRequests(item, params, scopeLabel, {
      parent: "overview", endpoint: "/api/codex/channel-requests", returnLabel: "返回渠道统计",
      onReturn() {
        showPage("channels");
        restorePosition(position, channelTable);
        trigger.focus({ preventScroll: true });
      },
    });
  }

  function openGroupRequests(item, model, period, from, excludeFailed, onReturn) {
    const params = new URLSearchParams();
    if (model) params.set("model", model);
    if (from) params.set("from", from);
    if (excludeFailed) params.set("exclude_failed", "true");
    const periodLabel = { "7d": "近 7 天", "30d": "近 30 天", all: "全部历史" }[period];
    const scopeLabel = element("p", "field-note relay-channel-scope",
      `全部节点 · ${model || "全部模型"} · ${periodLabel}${excludeFailed ? " · 已排除不过关分组" : ""}`);
    if (from) scopeLabel.append(element("span", "", " · 开始于 "), requestTime(from));
    openScopedRequests(item, params, scopeLabel, {
      parent: "groups", endpoint: "/api/group-rankings/requests", returnLabel: "返回分组列表", onReturn,
    });
  }

  function openScopedRequests(item, params, scopeLabel, origin) {
    activeChannelView?.read?.abort();
    if (item.snapshot) {
      params.set("snapshot", item.snapshot);
      params.set("summary", "1");
      if (item.to) params.set("to", item.to);
    }
    params.set("station_id", String(item.station_id));
    params.set("group_id", String(item.group_id));
    const view = { page: "channel-requests", params, count: 0, buttons: new Map(), origin };
    activeChannelView = view;
    const title = `${channelStationLabel(item)} / ${channelGroupLabel(item)}`;
    const node = panel(title, button(origin.returnLabel, origin.onReturn));
    view.body = requestListTable(view, "渠道请求列表");
    view.table.hidden = true;
    view.status = note("");
    view.more = button("加载更多请求", () => void readChannelRequests(view));
    const paging = element("div", "relay-overview-footer");
    paging.append(view.status, view.more);
    node.append(scopeLabel, view.table, paging);
    channelRequests.replaceChildren(node);
    showPage(view.page, { subpageParent: origin.parent });
    void readChannelRequests(view);
  }

  async function readChannelRequests(view) {
    if (view.read && !view.read.signal.aborted) return;
    const params = new URLSearchParams(view.params);
    if (view.cursor) {
      params.set("before_time", view.cursor.started_at);
      params.set("before_id", view.cursor.id);
    }
    const pagingFocused = document.activeElement === view.more;
    let focusAfterRead;
    const read = new AbortController();
    view.read = read;
    view.status.textContent = "正在读取渠道请求…";
    view.status.className = "relay-overview-note";
    view.more.disabled = true;
    view.more.hidden = view.count === 0;
    try {
      const result = await request(`${view.origin.endpoint}?${params}`, undefined, { signal: read.signal });
      if (activeChannelView !== view || read.signal.aborted) return;
      const rows = result?.requests;
      if (!Array.isArray(rows)) throw new Error("工作台返回的渠道请求无法识别。");
      const last = rows.at(-1);
      if (result.has_more && (!last?.started_at || !last.id)) throw new Error("工作台返回的渠道请求缺少翻页位置。");
      if (result.snapshot) view.params.set("snapshot", result.snapshot);
      view.cursor = result.has_more ? last : null;
      appendRequestRows(view, view.body, rows);
      view.count += rows.length;
      view.table.hidden = view.count === 0;
      view.status.textContent = view.count ? `已显示 ${countFormat.format(view.count)} 笔请求` : "此范围内暂无渠道请求。";
      view.more.textContent = "加载更多请求";
      view.more.hidden = !result.has_more;
      focusAfterRead = view.buttons.get(rows[0]?.id) ?? (view.count ? view.table : null);
    } catch (error) {
      if (activeChannelView !== view || read.signal.aborted) return;
      if (error.status === 409) {
        view.body.replaceChildren();
        view.buttons.clear();
        view.table.hidden = true;
        view.more.hidden = true;
        view.status.textContent = `${error.message} 请返回刷新。`;
        view.status.className = "relay-overview-note is-error";
        return;
      }
      view.status.textContent = `读取渠道请求失败。 ${error.message}`;
      view.status.className = "relay-overview-note is-error";
      view.more.textContent = "重试";
      view.more.hidden = false;
      focusAfterRead = view.more;
    } finally {
      if (read.signal.aborted) return;
      view.read = null;
      view.more.disabled = false;
      if (activeChannelView === view && currentPage === view.page && pagingFocused &&
          (document.activeElement === document.body || document.activeElement === view.more)) {
        focusAfterRead?.focus();
      }
    }
  }

  const dialog = element("dialog", "modal relay-request-dialog");
  dialog.id = "relay-request-dialog";
  dialog.setAttribute("aria-labelledby", "relay-request-dialog-title");
  const dialogHeader = element("div", "modal-header");
  const dialogTitle = element("h2");
  dialogTitle.id = "relay-request-dialog-title";
  const dialogClose = button("关闭", () => dialog.close(), "quiet");
  dialogHeader.append(dialogTitle, dialogClose);
  const dialogBody = element("div", "relay-request-dialog-body");
  dialog.append(dialogHeader, dialogBody);
  let liveAnalysis;
  let latencyDialogRead;
  let latencyDialogTrigger;
  document.body.append(dialog);

  dialog.addEventListener("click", (event) => {
    if (event.target !== dialog) return;
    const bounds = dialog.getBoundingClientRect();
    if (event.clientX < bounds.left || event.clientX > bounds.right ||
        event.clientY < bounds.top || event.clientY > bounds.bottom) dialog.close();
  });

  function openCacheCombinations(trigger) {
    if (!cacheData) return;
    releaseLiveAnalysis();
    cacheView?.read?.abort();
    cacheView = {
      kind: "combinations", params: cacheQuery({ asOf: cacheData.as_of, pageSize: cachePageSize, page: cachePage }),
      pageNumber: cachePage, pageSize: cachePageSize, total: cacheData.total ?? 0,
      records: undefined, buttons: new Map(), trigger, position: { x: window.scrollX, y: window.scrollY },
    };
    cacheView.params.set("view", "combinations");
    void readCacheDialog(cacheView);
  }

  function openCacheRequests(item, trigger, minute) {
    if (!cacheData) return;
    releaseLiveAnalysis();
    const params = cacheQuery({ asOf: cacheView?.params.get("as_of") ?? cacheData.as_of, pageSize: cacheRequestPageSize });
    if (item) {
      params.set("model", item.model);
      params.set("station_id", String(item.station_id));
      params.set("group_id", String(item.group_id));
    }
    if (minute) params.set("minute", minute);
    const parent = cacheView?.kind === "combinations" ? cacheView : null;
    cacheView?.read?.abort();
    cacheView = {
      kind: "requests", params, pageNumber: 1, pageSize: cacheRequestPageSize,
      total: 0, records: undefined, buttons: new Map(), trigger, parent, minute,
      position: parent?.position ?? { x: window.scrollX, y: window.scrollY },
    };
    void readCacheDialog(cacheView);
  }

  async function readCacheDialog(view, refresh = false) {
    view.read?.abort();
    const read = new AbortController();
    view.read = read;
    view.error = null;
    view.records = undefined;
    if (!detailOrigin?.cache) renderCacheDialog(view);
    const params = new URLSearchParams(view.params);
    params.set("page", String(view.pageNumber));
    params.set("page_size", String(view.pageSize));
    const endpoint = view.kind === "combinations" ? "/api/codex/overview/cache" : "/api/codex/overview/cache/requests";
    try {
      const data = await request(`${endpoint}?${params}`, undefined, { signal: read.signal, refresh });
      if (view.read !== read || read.signal.aborted) return;
      const records = view.kind === "combinations" ? data?.combinations : data?.requests;
      if (!Array.isArray(records)) throw new Error("工作台返回的缓存明细无法识别。");
      view.records = records;
      view.total = Number(data.total) || 0;
      view.pageNumber = Number(data.page) || view.pageNumber;
    } catch (error) {
      if (view.read !== read || read.signal.aborted) return;
      view.error = error.message || String(error);
    } finally {
      if (view.read === read) {
        view.read = undefined;
        if (cacheView === view && dialog.open && !detailOrigin?.cache) renderCacheDialog(view);
      }
    }
  }

  function cacheRequestStatus(item) {
    const states = [];
    if (item.input_tokens_status === "invalid" || item.cached_tokens_status === "invalid") states.push("异常用量");
    else if (item.input_tokens_status === "missing" || item.input_tokens == null) states.push("输入缺报");
    else if (item.input_tokens === 0) states.push("输入为 0");
    if (item.cached_tokens_status !== "invalid") {
      if (item.cached_tokens_status === "missing" || item.cached_tokens == null) states.push("缓存命中缺报，按 0");
      else if (Number.isFinite(item.input_tokens) && item.cached_tokens > item.input_tokens) states.push("命中超过输入");
    }
    return states.length ? states.join(" · ") : "完整";
  }

  function cacheRequestTokenText(item, field) {
    const value = item[field];
    const status = item[`${field}_status`];
    if (status === "invalid") return "—（异常）";
    if (status === "missing" || value == null) return field === "cached_tokens" ? "0（缺报）" : "—（缺报）";
    return countFormat.format(value);
  }

  function renderCacheDialog(view) {
    dialog.dataset.view = view.kind === "combinations" ? "cache-combinations" : "cache-requests";
    const title = view.kind === "combinations" ? "模型与渠道缓存表现" :
      view.minute ? `${requestDateFormat.format(Date.parse(view.minute))} · 缓存请求` : "缓存请求明细";
    dialogTitle.textContent = title;
    const parts = [element("p", "field-note", `统计截止 ${requestDateFormat.format(Date.parse(view.params.get("as_of")))}`)];
    view.table = null;
    view.buttons.clear();
    if (view.kind === "combinations") {
      parts.push(element("p", "field-note", `最近 ${cacheMinutes} 分钟 · ${nodeNames.get(scope)} · ${cacheModel || "全部模型"} · ${cacheStationSelect.selectedOptions[0]?.textContent || "全部站点"} · ${cacheProtocolSelect.selectedOptions[0]?.textContent || "全部协议"}`));
      if (view.records?.length) {
        const labels = ["模型", "站点", "分组", "请求数", "缓存率", "缓存命中 / 输入 Token", "覆盖与用量"];
        const { wrap, body } = table(labels, "全部模型与渠道缓存统计");
        wrap.className += " relay-cache-table relay-cache-modal-table";
        for (const item of view.records) {
          const row = element("tr");
          const channel = `${item.station_name || "未匹配站点"} / ${item.group_name || "未匹配分组"}`;
          const noteText = `${countFormat.format(item.cache_samples)} / ${countFormat.format(item.requests)} 笔 · 缓存命中缺报 ${countFormat.format(item.cache_missing)} 笔，其中 ${countFormat.format(item.cache_assumed_zero)} 笔按 0 计入 · 输入缺报 ${countFormat.format(item.input_missing)} 笔 · 异常用量 ${countFormat.format(item.invalid_usage)} 笔 · 缓存命中超过输入 ${countFormat.format(item.cache_exceeds_input)} 笔`;
          const cells = [element("td", "relay-overview-model", item.model), element("td", "", item.station_name || "未匹配站点"),
            element("td", "", item.group_name || "未匹配分组"), element("td", "relay-channel-metric", countFormat.format(item.requests)),
            element("td", "relay-channel-metric", formatRelayPercent(item.cache_rate)),
            element("td", "relay-channel-metric", `${countFormat.format(item.cached_tokens)} / ${countFormat.format(item.input_tokens)}`),
            element("td", "relay-channel-coverage", noteText)];
          cells.forEach((cell, index) => cell.setAttribute("data-label", labels[index]));
          row.append(...cells);
          row.tabIndex = 0;
          row.setAttribute("role", "button");
          row.addEventListener("click", () => openCacheRequests(item, row));
          row.addEventListener("keydown", (event) => {
            if (event.key === "Enter" || event.key === " ") {
              event.preventDefault();
              openCacheRequests(item, row);
            }
          });
          view.buttons.set(`${item.model}:${item.station_id}:${item.group_id}`, row);
          body.append(row);
        }
        view.table = wrap;
        parts.push(wrap);
      } else if (view.records) {
        parts.push(note("所选范围内没有模型与渠道组合。"));
      }
    } else if (view.records?.length) {
      const labels = ["完成时间", "模型", "站点 / 分组", "输入 Token", "缓存命中 Token", "缓存率", "用量状态", "操作"];
      const { wrap, body } = table(labels, "成功请求缓存明细");
      wrap.className += " relay-overview-request-table relay-cache-request-table";
      for (const item of view.records) {
        const { station, group } = requestRoute(item);
        const trigger = detailButton(item, () => {
          detailOrigin = { id: item.id, cache: view, dialogScroll: dialogBody.scrollTop };
          renderDetails(item);
        });
        view.buttons.set(item.id, trigger);
        const detail = element("td");
        appendRequestDetail(detail, trigger, item);
        const route = element("td", "cache-route");
        for (const name of [station, group]) {
          const line = element("span", "", name);
          line.title = name;
          route.append(line);
        }
        const status = cacheRequestStatus(item);
        const badge = element("span", "cache-status", status);
        badge.dataset.tone = status === "完整" ? "ok" : /异常|超过/.test(status) ? "error" : "warning";
        const state = element("td", "relay-cache-row-state");
        state.append(badge);
        const finished = element("td", "relay-overview-time");
        finished.append(requestTime(item.finished_at));
        const cells = [finished,
          element("td", "relay-overview-model", item.model), route,
          element("td", "relay-channel-metric", cacheRequestTokenText(item, "input_tokens")),
          element("td", "relay-channel-metric", cacheRequestTokenText(item, "cached_tokens")),
          element("td", "relay-channel-metric", requestCacheRate(item)),
          state, detail];
        cells.forEach((cell, index) => cell.setAttribute("data-label", labels[index]));
        const row = element("tr");
        row.append(...cells);
        body.append(row);
      }
      view.table = wrap;
      parts.push(wrap);
    } else if (view.records) {
      parts.push(note("当前范围内没有可显示的成功请求。"));
    }
    if (view.error) parts.push(note(`读取缓存明细失败。 ${view.error}`, true), button("重试", () => void readCacheDialog(view)));
    else if (!view.records) parts.push(note("正在读取缓存明细…"));
    const footer = view.kind === "requests" ? element("div", "cache-footer") : null;
    if (view.records) {
      const pageCount = Math.max(1, Math.ceil(view.total / view.pageSize));
      const pager = listPager(view.total, view.pageNumber, view.pageSize, (page) => {
        view.pageNumber = page;
        if (view.kind === "combinations") cachePage = page;
        void readCacheDialog(view);
      }, (size) => {
        view.pageSize = size;
        view.pageNumber = 1;
        if (view.kind === "combinations") {
          cachePageSize = size;
          cachePage = 1;
          saveRelayPageSize("cache-combinations", size);
        } else {
          cacheRequestPageSize = size;
          saveRelayPageSize("cache-requests", size);
        }
        void readCacheDialog(view);
      });
      if (footer) footer.append(pager);
      else parts.push(pager);
      if (view.pageNumber > pageCount) {
        view.pageNumber = pageCount;
        void readCacheDialog(view);
      }
    }
    if (view.kind === "requests" && view.parent) {
      footer.append(button("返回全部组合", () => {
        cacheView = view.parent;
        renderCacheDialog(cacheView);
      }, "quiet"));
    }
    if (footer?.children.length) parts.push(footer);
    dialogBody.replaceChildren(...parts);
    if (!dialog.open) {
      dialog.showModal();
      dialogClose.focus();
      dialogBody.scrollTop = 0;
    }
  }

  function returnToCache() {
    const { cache, id, dialogScroll } = detailOrigin;
    detailOrigin = null;
    cacheView = cache;
    renderCacheDialog(cache);
    dialogBody.scrollTop = dialogScroll;
    (cache.buttons.get(id) ?? dialogClose).focus({ preventScroll: true });
  }

  function restoreCachePosition(view) {
    window.scrollTo(view.position.x, view.position.y);
    const trigger = view.parent?.trigger ?? view.trigger;
    if (trigger?.dataset?.minute) {
      (cacheMinuteButtons.get(trigger.dataset.minute) ?? cacheViewAll).focus({ preventScroll: true });
      return;
    }
    if (trigger?.dataset?.cacheCombination) {
      (cacheCombinationButtons.get(trigger.dataset.cacheCombination) ?? cacheViewAll).focus({ preventScroll: true });
      return;
    }
    (trigger ?? dialogClose).focus({ preventScroll: true });
  }

  function detailsList(fields) {
    const list = element("dl", "relay-request-fields");
    for (const [label, value] of fields) {
      const detail = element("dd");
      if (typeof value === "object") detail.append(value);
      else detail.textContent = String(value);
      list.append(element("dt", "", label), detail);
    }
    return list;
  }

  function requestSection(title, fields, collapsible = false) {
    const section = element(collapsible ? "details" : "section", "request-section");
    section.append(element(collapsible ? "summary" : "h3", "", title));
    const grid = element("div", "request-grid");
    for (const field of fields) {
      const pair = detailsList([field]);
      if (field[2]) pair.className += " request-wide";
      grid.append(pair);
    }
    section.append(grid);
    return section;
  }

  function displayDetails(title, content, buttons, view = "request") {
    dialog.dataset.view = view;
    dialogTitle.textContent = title;
    const actions = element("div", "modal-actions");
    actions.append(...buttons);
    dialogBody.replaceChildren(...content, actions);
    if (!dialog.open) dialog.showModal();
    dialogClose.focus();
    dialogBody.scrollTop = 0;
  }

  function releaseLiveAnalysis() {
    if (!liveAnalysis) return;
    const { panel, anchor } = liveAnalysis;
    liveAnalysis = null;
    cacheRead?.abort();
    trendRead?.abort();
    panel.hidden = true;
    anchor.after(panel);
  }

  function openLiveAnalysis(kind, trigger) {
    const panel = kind === "cache" ? cachePanel : trendPanel;
    const anchor = kind === "cache" ? cacheAnchor : trendAnchor;
    liveAnalysis = { panel, anchor, trigger };
    panel.hidden = false;
    dialog.dataset.view = kind === "cache" ? "live-cache" : "live-trend";
    dialogTitle.textContent = kind === "cache" ? "缓存命中率分析" : `${metric.toUpperCase()} 最近一小时趋势`;
    dialogBody.replaceChildren(panel);
    if (!dialog.open) dialog.showModal();
    dialogClose.focus();
    dialogBody.scrollTop = 0;
  }

  async function openLatencySamples(kind, trigger) {
    const title = kind === "output_tps" ? "平均输出速度样本" : "平均完整耗时样本";
    latencyDialogRead?.abort();
    const read = new AbortController();
    latencyDialogRead = read;
    latencyDialogTrigger = trigger;
    displayDetails(title, [note(kind === "output_tps" ? "正在读取输出速度样本…" : "正在读取耗时样本…")], [], "latency");
    try {
      const data = await request(`/api/codex/overview/latency?scope=${scope}&kind=${kind}&minutes=${latencyWindow}`, undefined, { signal: read.signal });
      if (latencyDialogRead !== read || read.signal.aborted || !dialog.open) return;
      if (!Number.isFinite(Date.parse(data?.as_of)) || !Array.isArray(data.requests) || !validCount(data.samples)) throw new Error("平均指标样本数据无法识别。");
      const summary = element("p", "field-note", `更新 ${requestDateFormat.format(Date.parse(data.as_of))} · 最近 ${data.minutes} 分钟 · ${countFormat.format(data.samples)} 笔有效样本${data.samples > data.requests.length ? " · 最多展示指标最高的 200 笔" : ""}`);
      if (!data.requests.length) {
        displayDetails(title, [summary, note("此窗口没有有效样本。")], [], "latency");
        return;
      }
      const samples = table(["开始时间", "模型", "请求时线路", kind === "output_tps" ? "输出速度" : "耗时"],
        kind === "output_tps" ? "输出速度样本" : "耗时样本");
      for (const item of data.requests) {
        const row = element("tr");
        const started = element("td", "relay-overview-time");
        started.append(requestTime(item.started_at));
        const route = element("span", "", `${item.station_name || "未记录站点"} / ${item.group_name || "未记录分组"}`);
        const routeCell = element("td");
        routeCell.append(route);
        const metric = kind === "output_tps"
          ? formatRelayOutputSpeed(item.output_tps, "t/s")
          : `${requestDurationFormat.format(item.duration_ms / 1000)} 秒`;
        row.append(started,
          element("td", "relay-overview-model", item.model),
          routeCell,
          element("td", "relay-overview-time", metric));
        samples.body.append(row);
      }
      displayDetails(title, [summary, samples.wrap], [], "latency");
    } catch (error) {
      if (latencyDialogRead !== read || read.signal.aborted || !dialog.open || dialog.dataset.view !== "latency") return;
      displayDetails(title, [note(`读取平均指标样本失败。 ${error.message || error}`, true)], [], "latency");
    } finally {
      if (latencyDialogRead === read) latencyDialogRead = undefined;
    }
    if (dialog.open && dialog.dataset.view === "latency") trigger?.setAttribute("aria-label", `${title}，${latencyWindow} 分钟窗口`);
  }

  function followRoute(item) {
    const origin = detailOrigin;
    abandonDialog();
    openRoute(item.model, () => {
      if (origin.cache) {
        showPage("overview");
        restoreCacheDialog(origin.cache);
        detailOrigin = origin;
        renderDetails(origin.cache.records?.find((record) => record.id === item.id) ?? item);
        return;
      }
      if (origin.minute) {
        minuteView = origin.minute;
        showPage("overview");
        restoreChartPosition(minuteView);
      } else if (origin.period) {
        showPage("overview");
        periodView = origin.period;
        renderPeriodRequests(origin.period);
        dialogBody.scrollTop = origin.dialogScroll;
      } else {
        showPage(origin.view.page, { subpageParent: origin.view.origin?.parent });
        restorePosition(origin.position, origin.view.table);
      }
      detailOrigin = origin;
      renderDetails(origin.period?.records?.find((record) => record.id === item.id) ?? origin.view?.records?.find((record) => !record.summary && record.id === item.id) ?? item);
    });
  }

  function abandonDialog() {
    detailOrigin = null;
    minuteView?.read?.abort();
    minuteView = null;
    cacheView?.read?.abort();
    cacheView = null;
    dialog.close();
  }

  function restoreCacheDialog(view) {
    cacheView = view;
    renderCacheDialog(view);
  }

  function renderDetails(item) {
    const { station, group } = requestRoute(item);
    const missingUsage = missingRequestUsage(item);
    const duration = item.duration_ms ?? (item.finished_at ? Date.parse(item.finished_at) - Date.parse(item.started_at) : null);
    const identity = detailsList([["模型", item.model], ["状态", requestStatus(item)], ["请求 ID", item.id]]);
    identity.className += " request-identity";
    identity.dataset.status = item.status;
    const metrics = detailsList([
      ["首字耗时", requestDuration(item.first_byte_ms)],
      ["完整耗时", item.status === "running" ? "进行中" : requestDuration(duration)],
      ["输出速度", formatRelayOutputSpeed(item.output_tps)], ["缓存率", requestCacheRate(item)],
    ]);
    metrics.className += " request-metrics";
    const content = [identity, metrics];
    if (item.error || item.status === "error") {
      const error = detailsList([[item.status === "error" ? "失败原因" : "状态说明", item.error || "记录中未提供失败原因。"]]);
      error.className += " request-error";
      content.push(error);
    }
    const token = (value) => value == null ? missingUsage : countFormat.format(value);
    content.push(requestSection("基本信息", [
      ["协议", requestProtocol(item.protocol)], ["思考强度", reasoningEffortLabel(item)],
      ["处理节点", item.node || (item.protocol ? "—" : "历史记录未采集")], ["请求时的站点", station],
      ["请求时的分组", group], ["渠道顺序位置", item.route_position == null ? "历史未采集" : `第 ${item.route_position} 条`],
      ["自动切换", item.route_switched == null ? "历史未采集" : item.route_switched ? `是 · ${item.route_reason || "前序渠道不可用"}` : "否"],
      ["出站方式", requestEgressLabel(item), true], ["开始时间", requestTime(item.started_at)],
      ["首字时间", requestTime(item.first_byte_at)], ["结束时间", requestTime(item.finished_at)],
    ]), requestSection("Token 用量", [
      ["输入 Token", token(item.input_tokens)], ["缓存命中 Token", item.cached_tokens_status === "missing" && item.cached_tokens == null
        ? "上游未返回（缓存统计按 0 计入）" : token(item.cached_tokens)],
      ["输出 Token", token(item.output_tokens)], ["总 Token", token(item.total_tokens)],
      ["缓存用量状态", requestCacheState(item), true],
    ]));
    const costs = [["估算费用", requestEstimate(item)]];
    const calc = item.estimate_basis;
    if (calc) {
      if (window.relaygaugeQuoteStatus?.(item.station_id)?.deviation) costs.push(["偏差提示", "报价可能已变化，请核查站点报价。", true]);
      const warnings = {
        cache_usage_missing: "未取得缓存用量，全部输入按普通输入价估算。",
        cache_price_missing: "缺少对应档位缓存价，未计缓存优惠。",
        historical_basis_missing: "历史计价依据不完整，保留原估算。",
      };
      if (warnings[calc.warning]) costs.push(["估算说明", warnings[calc.warning], true]);
      if (calc.quote != null) costs.push(["请求时分组报价", Number(calc.quote) + "×"],
        ["报价更新时间", calc.quote_updated_at ? requestTime(calc.quote_updated_at) : "历史未记录"]);
    }
    if (item.price_backfill) {
      const basis = item.price_backfill;
      costs.push(["价格补算依据", basis.kind === "confirmed" ? "历史补算 · 管理员确认价格" : "历史补算 · 首次收录价格"],
        ["补算价格版本", basis.version], ["补算完成时间", requestTime(basis.at)],
        ["价格核查时间", requestTime(basis.observed_at)],
        ["补算单价", `输入 $${basis.input} / 输出 $${basis.output}，每百万 Token`],
        ["历史价格说明", "采用核查时收录的官方价格，未核实请求当日价格。", true]);
    }
    content.push(requestSection("费用摘要", costs));
    if (item.estimate?.amount != null && calc?.amount != null && calc.version === 2) {
      const unit = item.estimate.currency;
      const part = (tokens, price, subtotal) =>
        (tokens ?? "未知") + " Token × " + price + " " + unit + "/百万 × " + Number(calc.quote) + " = " + subtotal + " " + unit;
      const breakdown = [
        ["计价档位", calc.long ? "长上下文" : "普通上下文"],
        [calc.warning === "cache_usage_missing" ? "全部输入" : "未缓存输入", part(calc.uncached, calc.input_price, calc.input_amount), true],
        ["缓存输入", item.cached_tokens == null ? "未取得" : part(item.cached_tokens, calc.cache_price ?? calc.input_price, calc.cache_amount), true],
        ["输出费用", part(item.output_tokens, calc.output_price, calc.output_amount), true],
        ["排名基准", "计算倍率以 80% 输入缓存率为基准，结合该分组历史缓存率和官方价格；没有计算样本时按标称倍率排序。", true],
      ];
      if (calc.original != null) breakdown.push(["原估算", calc.original + " " + unit], ["重算时间", requestTime(calc.calculated_at)]);
      content.push(requestSection("估算明细", breakdown, true));
    }
    const upstreamFields = [];
    const upstreamRequest = item.upstream_request;
    if (upstreamRequest) {
      const statusLabels = {
        protocol: "协议编号",
        diagnostic: "诊断编号",
        ambiguous: "编号有歧义",
        invalid: "编号无效",
        missing: "未取得编号",
        not_observed: "未观测上游",
      };
      const forwardingLabels = {
        forwarded: "已转发",
        not_forwarded: "未转发",
        unknown: "转发状态未知",
      };
      upstreamFields.push(["上游转发", forwardingLabels[upstreamRequest.forwarding] || upstreamRequest.forwarding || "—"]);
      upstreamFields.push(["上游请求编号", upstreamRequest.id || "—"]);
      upstreamFields.push(["编号来源", upstreamRequest.source || "—"]);
      upstreamFields.push(["编号状态", statusLabels[upstreamRequest.id_status] || upstreamRequest.id_status || "—"]);
      if (upstreamRequest.http_status) upstreamFields.push(["上游 HTTP 状态", String(upstreamRequest.http_status)]);
    } else {
      upstreamFields.push(["上游转发与请求编号", "历史记录未采集"]);
    }
    content.push(requestSection("上游请求信息", upstreamFields, true));
    const buttons = [];
    if (detailOrigin.cache) buttons.push(button("返回缓存明细", returnToCache));
    if (detailOrigin.minute) buttons.push(button("返回分钟明细", returnToMinute));
    if (detailOrigin.period) buttons.push(button("返回时段请求明细", returnToPeriod));
    const view = detailOrigin?.view;
    if (view?.origin) {
      buttons.push(button(view.origin.returnLabel, () => {
        abandonDialog();
        view.origin.onReturn();
      }));
    }
    if (item.station_id && calc && window.relaygaugeSyncQuote) {
      buttons.push(button("核查站点报价", () => {
        abandonDialog();
        window.relaygaugeSyncQuote(item.station_id);
      }));
    }
    if (item.group_name || item.group_id) {
      buttons.push(button("查看请求当时的分组", () => renderHistoricalGroup(item)));
    }
    buttons.push(button("查看模型当前路由", () => followRoute(item), "primary"));
    content.push(element("p", "field-note", "首字以收到上游响应体的第一个字节为准，包括流式创建事件。输出速度按整次请求耗时计算。"));
    displayDetails("请求详情", content, buttons);
  }

  function requestEstimate(item) {
    const value = item.estimate;
    if (value?.amount != null) return `${value.amount} ${value.currency || ""}`.trim();
    if (item.status === "running") return "等待响应完成";
    const reasons = {
      cache_usage_invalid: "缓存用量异常",
      usage_missing: "缺少完整用量",
      official_price_missing: "缺少官方价",
      group_quote_missing: "缺少请求时的分组报价",
    };
    const reason = reasons[value?.reason] || (!value && (item.input_tokens == null || item.output_tokens == null)
      ? missingRequestUsage(item) : "缺少计价依据");
    return "无法估算 · " + reason;
  }

  function renderHistoricalGroup(item) {
    const { station, group } = requestRoute(item);
    const fields = [["请求时的站点", station], ["请求时的分组", group]];
    const actions = [button("返回这笔请求", () => renderDetails(item))];
    let status;
    if (!item.station_id || !item.group_id) {
      status = "缺少请求当时的站点或分组标识，无法核对当前状态。";
    } else if (!currentStations) {
      status = "暂未取得当前站点配置。";
    } else {
      const station = currentStations.find((station) => station.id === item.station_id);
      const group = station && stationGroups(station).find((group) => !group.legacy && group.id === item.group_id);
      const available = group?.codex_routable && !group.relay_unavailable && group.models?.includes(item.model);
      if (!group) status = "当前站点列表中找不到此分组。";
      else if (group.relay_unavailable) status = "分组当前不可用。";
      else if (!available) status = "分组当前无法中转此模型。";
      else status = "分组当前可中转此模型。";
      if (!available) {
        actions.push(button("前往中转站同步", () => {
          abandonDialog();
          showPage("stations");
        }));
      }
    }
    fields.push(["分组当前状态", status]);
    actions.push(button("查看模型当前路由", () => followRoute(item), "primary"));
    displayDetails("请求当时的分组", [detailsList(fields)], actions, "historical-group");
  }

  async function openDetails(item, view) {
    const origin = { id: item.id, view, position: capturePosition(view.table) };
    detailOrigin = origin;
    if (!item.summary) return renderDetails(item);
    const params = new URLSearchParams({ id: item.id });
    if (view.nodeScope?.value === "current" || view.params?.get("node") === "current") params.set("scope", "current");
    const read = new AbortController();
    origin.read = read;
    displayDetails("请求详情", [note("正在读取请求详情…")], []);
    try {
      const detail = await request(`/api/codex/requests?${params}`, undefined, { signal: read.signal });
      if (detailOrigin !== origin || read.signal.aborted || !dialog.open) return;
      if (detail?.id !== item.id) throw new Error("请求详情无法识别，请刷新。");
      if (detail.status !== item.status || detail.estimate?.amount !== item.estimate?.amount ||
          detail.estimate?.currency !== item.estimate?.currency) throw new Error("历史数据已变化，请刷新后重新查看。");
      renderDetails(detail);
    } catch (error) {
      if (detailOrigin === origin && dialog.open && !read.signal.aborted) {
        displayDetails("请求详情", [note(error.message, true)], [button("重试", () => openDetails(item, view))]);
      }
    }
  }

  function openMinute({ point, asOf, scope, metric }) {
    const trigger = liveAnalysis?.trigger ?? trendButtons.get(metric);
    releaseLiveAnalysis();
    setFocusedMinute(point.minute);
    const view = { point, asOf, scope, metric, trigger, x: window.scrollX, y: window.scrollY, chartScroll: trendScroller.scrollLeft,
      pageNumber: 1, pageSize: readRelayPageSize("minute"), total: 0 };
    minuteView = view;
    void readMinute(view);
  }

  async function readMinute(view) {
    view.read?.abort();
    const read = new AbortController();
    view.read = read;
    view.error = null;
    view.records = undefined;
    renderMinute(view);
    try {
      const url = `/api/codex/overview/minute?scope=${view.scope}&minute=${encodeURIComponent(view.point.minute)}&metric=${view.metric}&as_of=${encodeURIComponent(view.asOf)}&page=${view.pageNumber}&page_size=${view.pageSize}`;
      const data = await request(url, undefined, { signal: read.signal });
      if (view.read !== read || read.signal.aborted) return;
      if (!Array.isArray(data?.requests)) throw new Error("工作台返回的分钟请求无法识别。");
      view.records = data.requests;
      view.total = Number(data.total) || 0;
    } catch (error) {
      if (view.read !== read || read.signal.aborted) return;
      view.error = error.message || String(error);
    } finally {
      if (view.read === read) {
        view.read = undefined;
        if (minuteView === view && dialog.open) renderMinute(view);
      }
    }
  }

  function renderMinute(view) {
    dialog.dataset.view = "minute";
    dialogTitle.textContent = `${requestDateFormat.format(Date.parse(view.point.minute))} · ${view.metric.toUpperCase()} 请求明细`;
    const scopeLabel = view.scope === "all" ? "所有节点" : "当前节点";
    const parts = [element("p", "field-note", `统计截止 ${requestDateFormat.format(Date.parse(view.asOf))}`)];
    view.table = null;
    view.buttons = new Map();
    if (view.records) {
      let totalTokens = 0;
      let unknown = 0;
      for (const item of view.records) {
        if (item.total_tokens == null) unknown += 1;
        else totalTokens += item.total_tokens;
      }
      parts.push(element("p", "field-note relay-minute-summary", `${scopeLabel} · 共 ${countFormat.format(view.total)} 笔成功请求 · 本页已知 ${countFormat.format(totalTokens)} Token${unknown ? ` · ${countFormat.format(unknown)} 笔用量未知` : ""}`));
      if (view.point.rpm !== view.total) {
        parts.push(note(`图中为 ${countFormat.format(view.point.rpm)} 笔成功请求，当前明细共 ${countFormat.format(view.total)} 笔。部分记录可能在图表取数后才写入，请以当前明细核对。`));
      }
      if (view.records.length) {
        const labels = ["完成时间", "模型", "协议", "请求时的站点", "请求时的分组", "总 Token", "操作"];
        const { wrap, body } = table(labels, "该分钟成功请求");
        wrap.className += " relay-overview-request-table relay-overview-minute-table";
        for (const item of view.records) {
          const row = element("tr");
          const { station, group } = requestRoute(item);
          const time = element("td", "relay-overview-time");
          time.append(requestTime(item.finished_at));
          const detail = element("td");
          const trigger = detailButton(item, () => {
            detailOrigin = { id: item.id, minute: view, dialogScroll: dialogBody.scrollTop };
            renderDetails(item);
          });
          view.buttons.set(item.id, trigger);
          appendRequestDetail(detail, trigger, item);
          const tokens = item.total_tokens == null ? "未知" : countFormat.format(item.total_tokens);
          const cells = [time, element("td", "relay-overview-model", item.model),
            element("td", "relay-overview-protocol", requestProtocol(item.protocol)),
            element("td", "", station), element("td", "", group), element("td", "", tokens), detail];
          cells.forEach((cell, index) => cell.setAttribute("data-label", labels[index]));
          row.append(...cells);
          body.append(row);
        }
        view.table = wrap;
        parts.push(wrap);
        parts.push(listPager(view.total, view.pageNumber, view.pageSize, (page) => {
          view.pageNumber = page;
          void readMinute(view);
        }, (size) => {
          view.pageSize = size;
          view.pageNumber = 1;
          saveRelayPageSize("minute", size);
          void readMinute(view);
        }));
      } else {
        parts.push(note("这一分钟没有成功完成的请求。"));
      }
    } else if (view.error) {
      parts.push(note(`读取分钟请求失败。 ${view.error}`, true), button("重试", () => {
        dialogClose.focus({ preventScroll: true });
        void readMinute(view);
      }));
    } else {
      parts.push(note("正在读取分钟请求…"));
    }
    dialogBody.replaceChildren(...parts);
    if (!dialog.open) {
      dialog.showModal();
      dialogClose.focus();
      dialogBody.scrollTop = 0;
    }
  }

  function returnToMinute() {
    const { minute, id, dialogScroll } = detailOrigin;
    detailOrigin = null;
    renderMinute(minute);
    dialogBody.scrollTop = dialogScroll;
    (minute.buttons.get(id) ?? dialogClose).focus({ preventScroll: true });
  }

  function restoreChartPosition(view) {
    window.scrollTo(view.x, view.y);
    if (trendScroller) trendScroller.scrollLeft = view.chartScroll;
  }

  dialog.addEventListener("close", () => {
    if (dialog.open) return;
    if (dialog.dataset.view === "period-requests" || detailOrigin?.period) {
      if (dialog.dataset.view === "period-requests") {
        const view = periodView;
        periodView = null;
        view?.read?.abort();
        view?.trigger?.focus({ preventScroll: true });
        return;
      }
    }
    if (dialog.dataset.view === "latency") {
      latencyDialogRead?.abort();
      latencyDialogRead = undefined;
      latencyDialogTrigger?.focus({ preventScroll: true });
      latencyDialogTrigger = undefined;
      return;
    }
    if (liveAnalysis) {
      const { trigger } = liveAnalysis;
      releaseLiveAnalysis();
      trigger?.focus({ preventScroll: true });
      return;
    }
    if (cacheView) {
      const view = cacheView;
      const detail = detailOrigin?.cache === view ? detailOrigin : null;
      cacheView = null;
      detailOrigin = null;
      view.read?.abort();
      if (currentPage === "overview") {
        restoreCachePosition(view);
        if (detail) view.buttons.get(detail.id)?.focus({ preventScroll: true });
      }
      return;
    }
    if (minuteView) {
      const view = minuteView;
      minuteView = null;
      detailOrigin = null;
      view.read?.abort();
      if (currentPage === "overview") {
        restoreChartPosition(view);
        view.trigger?.focus({ preventScroll: true });
      }
      return;
    }
    if (!detailOrigin) return;
    if (detailOrigin.period) {
      const view = detailOrigin.period;
      const id = detailOrigin.id;
      detailOrigin = null;
      periodView = null;
      view.read?.abort();
      view.trigger?.focus({ preventScroll: true });
      return;
    }
    detailOrigin.read?.abort();
    const { id, view, position } = detailOrigin;
    detailOrigin = null;
    if (view.page === currentPage) {
      if (view.origin) restorePosition(position, view.table);
      (view.buttons.get(id) ?? view.failures ?? view.table)?.focus({ preventScroll: true });
    }
  });

  renderSettings(null, null);
  overviewStatus.hidden = true;
  renderTrend();
  for (const view of requestViews.values()) renderRequests(view);
  return {
    renderSettings,
    refreshRequests,
    openGroupRequests,
    showPage(page) {
      if (currentPage === page) return;
      if (currentPage === "overview") stopOverviewRefresh();
      if (currentPage === "requests") {
        requestRecords.read?.abort();
        requestRecords.read = null;
        requestRecords.completed = null;
      }
      if (currentPage === "channel-requests") activeChannelView?.read?.abort();
      if (currentPage === "channels") {
        channelReads.pending?.abort();
        channelReads.pending = null;
        channelReads.completed = null;
      }
      detailOrigin?.read?.abort();
      currentPage = page;
      if (page === "overview" && !document.hidden) {
        refreshHome();
        startActiveRequestStream();
      }
      if (page === "requests") void refreshRequests();
    },
    pageVisibilityChanged(visible) {
      if (!visible) {
        if (currentPage === "overview") stopOverviewRefresh();
        if (currentPage === "channel-requests") activeChannelView?.read?.abort();
        if (currentPage === "channels") channelReads.pending?.abort();
        if (currentPage === "requests") {
          requestRecords.read?.abort();
          requestRecords.completed = null;
        }
        return;
      }
      // Interrupted reads keep their paging flags, window and cursor until resumed.
      if (currentPage === "requests") void refreshRequests(requestRecords.read ?? {});
      if (currentPage === "channels" && channelReads.pending?.signal.aborted) {
        const { renew, paging, refresh } = channelReads.pending;
        void readChannelStats(renew, paging, refresh);
      }
      if (currentPage === "channel-requests" && activeChannelView?.read?.signal.aborted) {
        void readChannelRequests(activeChannelView);
      }
      if (currentPage === "overview") {
        refreshHome();
        startActiveRequestStream();
      }
    },
  };
}
