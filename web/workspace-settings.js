"use strict";

{
  const passwordDialog = byId("workspace-password-dialog");
  const passwordForm = byId("workspace-password-form");
  const passwordMessage = byId("workspace-password-message");
  const detectionTimeoutDialog = byId("detection-timeout-dialog");
  const detectionTimeoutForm = byId("detection-timeout-form");
  const detectionTimeoutMessage = byId("detection-timeout-message");
  const detectionTimeoutOpen = byId("detection-timeout-open");
  const detectionTimeoutSave = byId("detection-timeout-save");
  const relayMessage = byId("codex-relay-message");
  const returnButton = byId("return-to-request");
  const relayRetry = byId("codex-relay-retry");
  const routesPath = "/api/codex/routes";
  const rankingDurationFormat = new Intl.NumberFormat("zh-CN", { minimumFractionDigits: 1, maximumFractionDigits: 1 });
  const accessPanel = byId("route-access");
  const routeDialog = byId("route-dialog");
  const modelSearch = byId("route-model");
  const routeSearch = byId("route-search");
  const routeFeedback = byId("route-feedback");
  const routeDetect = byId("route-detect");
  const routeSave = byId("route-save");
  const routeAddChannel = byId("route-add-channel");
  const routeDraftList = byId("route-draft-list");
  const candidates = byId("route-candidates");
  const modelStatus = byId("codex-relay-model-status");
  const models = byId("codex-relay-models");
  const issue = byId("codex-key-issue");
  const keyToggle = byId("codex-key-toggle");
  const revoke = byId("codex-key-revoke");
  const keyValue = byId("codex-key-value");
  const newKey = byId("codex-new-key");
  const keyState = byId("codex-key-state");
  const configModel = byId("codex-config-model");
  const baseURL = byId("codex-base-url");
  const routeFailureLabels = { connect: "连接失败", timeout: "上游总超时", upstream_timeout: "上游总超时", upstream_idle_timeout: "连续无流超时", format: "响应格式错误", http: "上游 HTTP 错误", stream: "响应流中断" };
  baseURL.value = window.location.origin + "/v1";
  const navigation = new Map(Array.from(document.querySelectorAll("nav [data-page]"), (link) => [link.dataset.page, link]));
  const shell = byId("workspace-shell");
  const sidebar = byId("workspace-sidebar");
  const workspaceContent = byId("workspace-content");
  const desktopToggle = byId("sidebar-toggle");
  const mobileToggle = byId("menu");
  const drawerClose = byId("sidebar-close");
  const adminMenu = byId("sidebar-profile");
  const adminToggle = byId("sidebar-admin-toggle");
  const openPassword = byId("workspace-password-open");
  const logout = byId("logout");
  const mobileLayout = window.matchMedia("(max-width: 760px)");
  const sidebarPreference = "relaygauge.workspace.sidebar-collapsed";
  let drawerOpen = false;
  let lastFocus;
  const overviewSubpages = new Map([["channels", "渠道统计"], ["channel-requests", "渠道请求明细"]]);
  const sections = new Map([...navigation.keys(), ...overviewSubpages.keys()].map((page) => [
    page, byId(`page-${page}`),
  ]));
  const groupsSection = byId("page-groups");
  let currentPage;
  let pageVisit = 0;
  let returnToRequest;
  let targetModel = "";
  let exampleModel = "";
  let settingsError = "";
  let settings;
  const routeRows = new Map();
  let reading = false;
  let writing = false;
  let dialogModel = "";
  let selectedGroup;
  let draftChannels = [];
  let originalChannels = [];
  let routeDetails = new Map();
  let routeQuality = new Map();
  let qualitySettings;
  const qualityPolicy = byId("route-quality-policy");
  const qualitySave = byId("route-quality-save");
  let candidateRead;
  let keyRevoked = false;
  let keyViewVersion = 0;
  let detectionResume;
  let groupViewOrigin;

  openWorkspaceRoute = (model, onReturn) => showWorkspacePage("models", { model, onReturn });
  const overview = createRelayOverview({
    showPage: showWorkspacePage,
    openRoute: openWorkspaceRoute,
    refreshSettings: readRelaySettings,
  });

  const officialPrices = createOfficialPrices();

  function updateOverview() {
    overview.renderSettings(settings, hasLoaded ? stations : null, settingsError);
  }

  function showWorkspacePage(page, {
    model = "", onReturn, step, preserveRoutes = false, refreshRankings = false, subpageParent = "overview",
  } = {}) {
    if (writing) return;
    const previousPage = currentPage;
    if (previousPage === "stations" && page !== "stations") {
      window.relaygaugeCloseRelayImportPanel?.();
      window.relaygaugeDiscardBrowserRelayProgress?.();
    }
    const subpageTitle = overviewSubpages.get(page);
    const section = sections.get(page);
    const groupsView = page === "groups";
    if (currentPage === "models" && page !== "models") showKey();
    for (const workspaceSection of sections.values()) workspaceSection.hidden = workspaceSection !== section;
    for (const [target, link] of navigation) {
      if (target === (subpageTitle ? subpageParent : page)) {
        link.setAttribute("aria-current", "page");
      } else {
        link.removeAttribute("aria-current");
      }
    }
    const pageTitle = subpageTitle || navigation.get(page).textContent.trim();
    document.title = "RelayGauge · " + pageTitle;
    byId("page-crumb").textContent = pageTitle;
    if (groupsView && !detectionResume) byId("detection-back").hidden = true;
    currentPage = page;
    setWorkspaceDataPage(page);
    pageVisit += 1;
    returnToRequest = onReturn;
    returnButton.hidden = !onReturn;
    targetModel = model;
    if (model) exampleModel = model;
    if (page === "models") {
      void readEgress();
      if (!preserveRoutes) accessPanel.open = step === "key";
      if (settings) renderRoutes();
    }
    window.scrollTo(0, 0);
    overview.showPage(page);
    if (page === "overview" || (page === "models" && (!preserveRoutes || qualitySettings))) void readRelaySettings();
    if (page === "official-prices") void officialPrices.open();
    else if (previousPage === "official-prices") officialPrices.leave();
    if (page === "proxies") void proxyUI.open();
    else if (previousPage === "proxies") proxyUI.leave();
    if (groupsView && (refreshRankings || rankingGroups === null)) void loadGroupRankings();
    if (step === "key") byId("codex-key-title").focus();
    else if (step === "route" || model) byId("codex-relay-models-title").focus();
    else if (previousPage) (groupsView ? byId("history-title") : section.querySelector("h1")).focus({ preventScroll: true });
    return true;
  }
  openWorkspaceDetection = (target, trigger, sourceLabel = "分组列表", onResume) => {
    if (currentPage === "groups") return focusGroupDetectionTarget(target);
    const origin = { page: currentPage, model: targetModel, onReturn: returnToRequest, x: window.scrollX, y: window.scrollY };
    groupViewOrigin = captureGroupView();
    detectionResume = () => {
      restoreGroupView(groupViewOrigin);
      groupViewOrigin = undefined;
      if (!showWorkspacePage(origin.page, { model: origin.model, onReturn: origin.onReturn, preserveRoutes: true })) return;
      window.scrollTo(origin.x, origin.y);
      onResume?.();
      if (trigger.isConnected && !trigger.closest("[hidden]") && !trigger.disabled) trigger.focus({ preventScroll: true });
    };
    const model = target.model || "";
    showWorkspacePage("groups");
    byId("detection-back").textContent = `返回${sourceLabel}`;
    byId("detection-back").hidden = false;
    void setGroupDetectionScope({
      model, targets: [target],
      context: `正在查看 ${model} 在此分组的检测作品。`,
    }).then(() => focusGroupDetectionTarget(target));
    return true;
  };

  function captureGroupView() {
    return {
      model: byId("history-ranking-model").value,
      period: byId("history-ranking-period").value,
      excludeFailed: byId("history-passed-only").checked,
      x: window.scrollX, y: window.scrollY,
    };
  }

  function restoreGroupView(view) {
    if (!view) return;
    byId("history-ranking-model").value = view.model;
    byId("history-ranking-period").value = view.period;
    byId("history-passed-only").checked = view.excludeFailed;
    void clearGroupDetectionScope();
  }

  openWorkspaceGroupSelection = (model, trigger, sourceLabel, onResume) => {
    const groups = supportingGroups(model).filter(group => !group.relay_unavailable && !group.legacy);
    if (!groups.length) return goToStations();
    const origin = { page: currentPage, model: targetModel, onReturn: returnToRequest, x: window.scrollX, y: window.scrollY };
    groupViewOrigin = captureGroupView();
    detectionResume = () => {
      restoreGroupView(groupViewOrigin);
      groupViewOrigin = undefined;
      if (!showWorkspacePage(origin.page, { model: origin.model, onReturn: origin.onReturn, preserveRoutes: true })) return;
      window.scrollTo(origin.x, origin.y);
      onResume?.();
      if (trigger?.isConnected && !trigger.closest("[hidden]") && !trigger.disabled) trigger.focus({ preventScroll: true });
    };
    showWorkspacePage("groups");
    byId("detection-back").textContent = `返回${sourceLabel}`;
    byId("detection-back").hidden = false;
    const targets = groups.map(group => ({ station_id: group.station_id, group_id: group.id, model }));
    void setGroupDetectionScope({
      model, targets, period: "all",
      context: `为 ${model} 选择分组。可比较倍率和性能，展开分组后生成检测作品。`,
    });
    return true;
  };

  function returnToGroups(trigger, refreshState = false) {
    const { scrollX, scrollY } = window;
    const triggerTop = trigger.getBoundingClientRect().top;
    return async () => {
      if (!showWorkspacePage("groups")) return;
      const visit = pageVisit;
      window.scrollTo(scrollX, scrollY);
      if (refreshState) await loadState();
      while (visit === pageVisit && rankingRead) await rankingRead;
      if (visit !== pageVisit) return;
      window.scrollTo(scrollX, scrollY);
      if (trigger.isConnected && !trigger.closest("[hidden]") && !trigger.disabled) {
        const offset = trigger.getBoundingClientRect().top - triggerTop;
        if (offset) window.scrollTo(scrollX, window.scrollY + offset);
        trigger.focus({ preventScroll: true });
      } else {
        byId("history-title").focus({ preventScroll: true });
      }
    };
  }

  openWorkspaceGroupRequests = (group, model, period, from, excludeFailed, trigger) => {
    overview.openGroupRequests(group, model, period, from, excludeFailed, returnToGroups(trigger, true));
  };

  function setMessage(node, text = "", error = false) {
    if (node.textContent !== text) node.textContent = text;
    node.classList.toggle("is-error", error);
    node.hidden = !text;
  }

  function showKey(key = "") {
    keyViewVersion += 1;
    keyValue.value = key;
    newKey.hidden = !key;
    keyToggle.textContent = key ? "隐藏 Key" : "查看 Key";
    keyToggle.setAttribute("aria-expanded", String(Boolean(key)));
  }

  function updateRelayControls() {
    qualityPolicy.disabled = reading || writing || !qualitySettings;
    qualitySave.disabled = qualityPolicy.disabled || (!qualitySettings.needs_confirmation && qualitySettings.policy === qualityPolicy.value);
    for (const row of routeRows.values()) {
      for (const button of row.buttons) button.disabled = reading || writing;
    }
    for (const id of ["route-add", "route-add-empty"]) byId(id).disabled = reading || writing || !settings;
    for (const id of ["route-cancel", "route-close", "route-reselect", "route-detect"]) {
      byId(id).disabled = writing;
    }
    routeSave.disabled = reading || writing || (!channelsChanged() && !(draftChannels.length === 0 && selectedGroup));
    routeAddChannel.disabled = writing || !selectedGroup || draftChannels.includes(selectedGroup);
    byId("route-confirm").disabled = reading || writing;
    routeSearch.disabled = writing;
    for (const row of candidates.children) {
      const radio = row.firstElementChild;
      radio.disabled = writing || draftChannels.includes(Number(radio.value));
    }
    byId("route-key-status").hidden = !settings;
    byId("route-key-status").textContent = !settings ? "" : settings.key_id ? "Key 有效" : keyRevoked ? "已撤销" : "未生成";
    byId("route-key-status").classList.toggle("good", Boolean(settings?.key_id));
    byId("codex-config-copy").disabled = !settings;
    revoke.hidden = !settings?.key_id;
    keyToggle.hidden = !settings?.key_id || !settings.key_viewable;
    keyToggle.disabled = reading || writing;
    byId("codex-key-legacy").hidden = !settings?.key_id || settings.key_viewable;
    returnButton.disabled = writing;
    for (const link of navigation.values()) link.disabled = writing;
    issue.disabled = reading || writing || !settings;
    revoke.disabled = reading || writing || !settings?.key_id;
    issue.textContent = settings?.key_id ? "轮换 Key" : "生成 Key";
    keyState.textContent = settings ? (settings.key_id ? `当前标识 ${settings.key_id}` : "尚无有效 Key") : "";
  }

  async function runRelayAction(action, feedback = relayMessage) {
    if (reading || writing || !settings) return;
    writing = true;
    setMessage(feedback);
    updateRelayControls();
    try {
      await action();
    } catch (error) {
      setMessage(feedback, error.message, true);
    } finally {
      writing = false;
      updateRelayControls();
      updateOverview();
    }
  }

  function routeButton(label, model, action) {
    const button = element("button", "button button-text", label);
    button.type = "button";
    button.setAttribute("aria-label", `${label} ${model} 的路由`);
    button.addEventListener("click", () => action(button));
    return button;
  }

  const egressPath = "/api/site-egress";
  const otherSites = byId("egress-others");
  const egressMessage = byId("egress-message");
  const egressRows = [];
  let egressData, expandedRoute, savingEgress = false, egressRead = 0;
  const duration = ns => ns ? `${(ns / 1e6).toLocaleString("zh-CN", {maximumFractionDigits: 1})} ms` : "—";
  const clock = ms => ms ? new Date(ms).toLocaleString("zh-CN", {timeZone: "Asia/Shanghai", hour12: false}) : "待调度";
  function probeStateText(site) {
    const probe = site.probe || {};
    const progress = probe.total ? ` · ${probe.done || 0}/${probe.total}` : "";
    if (site.probing || probe.status === "running") return `${probe.phase || "正在准备候选"}${progress}`;
    if (probe.status === "waiting") return "本轮已完成，等待下一轮";
    if (probe.status === "failed") return `本轮失败 · ${probe.error || probe.reason || "运行错误"}`;
    if (probe.status === "cancelled") return `本轮已取消 · ${probe.reason || "任务被取消"}`;
    return "等待首轮探测";
  }
  const currentName = site => site.current === "direct" ? "直连" :
    egressData.nodes.find(node => node.id === site.current)?.name || "原节点";

  function routeHealth(route) {
    if (route.removed) return "候选已移除";
    if (route.until) return `${route.recovery_failed ? "恢复验证失败 · " : ""}暂停至 ${clock(route.until)}`;
    if (!route.tested) return "尚无样本";
    if (Date.now() - route.tested >= 300000) return "已过期";
    return route.reason || "有效";
  }

  function comparisonText(site, comparison) {
    if (!comparison.tested_at) return "尚无历史比较结果";
    if (!comparison.comparable) return `最近比较：${clock(comparison.tested_at)} · 本轮没有形成可比较结果，当前路线保持不变`;
    const currentScore = comparison.current_score ? duration(comparison.current_score) : "无有效分数";
    const bestScore = comparison.best_score ? duration(comparison.best_score) : "无有效分数";
    const threshold = comparison.best === comparison.current ? "当前路线已是最快" : comparison.threshold_met ? "候选路线更快，已切换" : "本轮未切换路线";
    return `最近比较：${clock(comparison.tested_at)} · 当前 ${routeName(site, comparison.current)} ${currentScore} · 最佳 ${routeName(site, comparison.best)} ${bestScore} · ${threshold}`;
  }

  function egressDetails(site) {
    const detail = element("div", "eg-detail");
    const left = element("div"), right = element("div");
    detail.append(left, right);
    left.append(element("strong", "", site.station_name + " · 所有分组和模型共用"),
      element("p", "field-note", `${egressData.node} · ${site.blocked ? "暂无可用代理路线" : "当前出口：" + currentName(site)}`));
    left.append(element("p", "field-note", site.mode === "auto"
      ? "关闭探测后保留当前实际路线。"
      : site.blocked
        ? "当前路线已失效，请开启线路探测。"
        : "自动探测关闭，当前路线保持不变；开启探测后由系统自动选路。"));
    if (site.mode === "auto") {
      const probe = site.probe || {};
      const comparison = site.comparison || {};
      const next = probe.status === "waiting" ? `下一轮：${clock(site.next)}` : probe.status === "running" ? "下一轮将在本轮完成后安排" : "下一轮将在状态恢复后安排";
      left.append(element("p", "field-note", `${site.probing ? "探测中 · " : ""}${probeStateText(site)} · 北京时间`),
        element("p", "field-note", `本轮开始：${clock(probe.started_at)} · 最近更新：${clock(probe.updated_at)} · ${next}`),
        element("p", "eg-decision", comparisonText(site, comparison)),
        element("p", "eg-decision", comparison.decision || site.decision || "等待首次可比较结果，之后有更快路线就会切换。"),
        element("strong", "", "候选排名 · 共同分组等权平均"));
      const routes = Object.entries(site.routes).sort(([,a],[,b]) => (a.score || Infinity) - (b.score || Infinity));
      for (const [i, [id, route]] of routes.entries()) {
        const rank = element("details", "eg-rank");
        const summary = element("summary");
        const selected = id === site.current && !site.blocked;
        summary.append(element("b", "", `${route.score ? i + 1 + ". " : ""}${route.name}${selected ? " · 当前出口" : ""}`),
          element("strong", "", duration(route.score)),
          element("small", "", `${routeHealth(route)} · 初筛 ${duration(route.header)} · 连续失败 ${route.failures?.length || 0} 次`));
        rank.append(summary);
        for (const g of route.groups || []) rank.append(element("p", "field-note", `${g.name} · ${g.score ? duration(g.score) : "无成绩"} · ${g.successes}/3 成功 · ${g.reason}`));
        if (route.tested) rank.append(element("small", "", "最近探测：" + clock(route.tested)));
        left.append(rank);
      }
    } else {
      left.append(element("p", "field-note", site.blocked ? "当前路线已失效，请开启线路探测。" : "自动探测关闭，当前路线保持不变。开启探测后，直连和本实例可用代理均参加选路。"));
    }
    right.append(element("strong", "", "路线事件 · 北京时间"));
    if (!site.history?.length) right.append(element("p", "field-note", "暂无路线事件"));
    for (const event of site.history || []) {
      const line = element("p", "eg-event", event.message);
      line.append(element("small", "", clock(event.at)));
      right.append(line);
    }
    return detail;
  }

  function routeName(site, id) {
    if (!id) return "—";
    if (id === "direct") return "直连";
    return egressData.nodes.find(node => node.id === id)?.name || site.routes?.[id]?.name || id;
  }

  function renderEgress() {
    if (!egressData || currentPage !== "models") return;
    const sites = new Map(egressData.sites.map(s => [s.station_id, s]));
    const listed = new Set();
    const rendered = new Map();
    for (const row of egressRows) {
      const site = sites.get(row.id);
      if (site) listed.add(row.id);
      row.detail?.remove();
      row.cell.replaceChildren();
      if (!site) { row.cell.textContent = "—"; continue; }
      const first = rendered.get(site.station_id);
      if (first) {
        row.cell.append(element("span", "field-note", `与 ${first.model} 共用 ${currentName(site)}`),
          routeButton("查看共享设置", site.station_name, () => { expandedRoute = first.model; renderEgress(); }));
        continue;
      }
      rendered.set(site.station_id, row);
      renderEgressControls(row, site);
    }
    otherSites.replaceChildren();
    for (const site of sites.values()) {
      if (listed.has(site.station_id)) continue;
      const cell = element("div", "eg-other");
      cell.append(element("b", "", site.station_name));
      otherSites.append(cell);
      renderEgressControls({cell, model: `#${site.station_id}`}, site);
    }
    byId("egress-extra").hidden = !otherSites.children.length;
  }

  function renderEgressControls(row, site) {
    const auto = site.mode === "auto", expanded = expandedRoute === row.model;
    const toggle = element("button", "eg-switch", auto ? "探测开" : "探测关");
    toggle.type = "button";
    toggle.setAttribute("role", "switch");
    toggle.setAttribute("aria-checked", String(auto));
    toggle.setAttribute("aria-label", `${site.station_name} 线路探测，所有分组共用`);
    toggle.disabled = savingEgress;
    toggle.addEventListener("click", () => void saveEgress(site, auto ? "stop" : "auto"));
    const more = routeButton(expanded ? "收起" : "详情", site.station_name, () => {
      expandedRoute = expanded ? null : row.model;
      renderEgress();
    });
    more.setAttribute("aria-expanded", String(expanded));
    const controls = element("div", "eg-controls");
    controls.append(toggle, more);
    row.cell.append(element("span", site.blocked ? "eg-warning" : "", site.blocked ? "不可用" : currentName(site)), controls);
    if (!expanded) return;
    const detail = egressDetails(site);
    if (!row.tr) { otherSites.append(detail); return; }
    row.detail = element("tr", "eg-expanded");
    const td = element("td");
    td.colSpan = 6;
    td.append(detail);
    row.detail.append(td);
    models.insertBefore(row.detail, row.tr.nextElementSibling);
  }

  async function saveEgress(site, mode, proxyID) {
    if (savingEgress) return;
    const candidates = egressData.nodes.filter(n => n.available && (mode === "auto" || n.id === proxyID));
    if (mode === "auto" && !window.confirm(`为「${site.station_name}」所有分组开启探测？开启后立即通过直连和所有可用代理（含以后新增节点）执行首轮筛选，之后每 5 分钟刷新，再用分组凭据读取模型目录。不会生成模型请求。请仅使用可信代理。`)) return;
    if (candidates.length && !proxyUI.confirmRisk(candidates)) return;
    savingEgress = true;
    egressRead++;
    renderEgress();
    try {
      egressData = await request(egressPath, {station_id: site.station_id, mode,
        proxy_node_id: mode === "fixed" ? proxyID : "", config_version: site.config_version});
      setMessage(egressMessage, `${site.station_name} 的共享出口已更新。`);
    } catch (error) {
      setMessage(egressMessage, error.message, true);
    } finally {
      savingEgress = false;
      renderEgress();
    }
  }

  async function readEgress() {
    if (savingEgress || currentPage !== "models") return;
    const version = ++egressRead;
    try {
      const data = await request(egressPath);
      if (version !== egressRead || currentPage !== "models") return;
      if (JSON.stringify(data) !== JSON.stringify(egressData)) {
        egressData = data;
        renderEgress();
      }
    } catch (error) {
      if (version === egressRead) setMessage(egressMessage, `读取出口失败：${error.message}`, true);
    }
  }
  byId("egress-refresh").addEventListener("click", () => void readEgress());
  window.setInterval(() => {
    if (!document.hidden && egressData?.sites.some(s => s.mode === "auto")) void readEgress();
    if (!document.hidden && currentPage === "models" && !routeDialog.open &&
        [...routeDetails.values()].some(channel => Date.parse(channel.override_until) <= Date.now())) {
      void readRelaySettings();
    }
  }, 5000);

  function qualityPreview() {
    const affected = [...routeQuality.values()].filter(route => route.strict_paused).map(route => route.model);
    return affected.length ? `严格模式可能暂停：${affected.join("、")}。` : "当前没有因严格模式暂停的模型。";
  }

  function showQualityPolicy() {
    byId("route-quality").hidden = !qualitySettings;
    if (!qualitySettings) return;
    const hints = {
      strict: "优先过关渠道，其次允许未评审的历史渠道，最后才使用临时放行的不过关渠道；否则暂停转发。",
      prefer_pass: "优先过关渠道；没有可用的过关渠道时按原顺序转发。",
      notify_only: "仅提示评审结果，按原顺序转发。",
    };
    byId("route-quality-hint").textContent = `${hints[qualityPolicy.value]}独立于自动检测，仅影响新请求。`;
    const upgrade = qualitySettings.needs_confirmation;
    const preview = upgrade || (qualityPolicy.value === "strict" && qualitySettings.policy !== "strict");
    setMessage(byId("route-quality-preview"), preview ?
      (upgrade ? "升级后保留仅提醒，请选择并保存策略。" : "") + qualityPreview() : "", true);
  }

  function applyRouteOverview(result) {
    const routes = Array.isArray(result?.routes) ? result.routes : [];
    routeDetails = new Map(routes.flatMap(route =>
      (route.channels || []).map(channel => [`${route.model}:${channel.group_id}`, channel])));
    routeQuality = new Map(routes.map(route => [route.model, route]));
    qualitySettings = result?.quality;
    if (qualitySettings) qualityPolicy.value = qualitySettings.policy;
    showQualityPolicy();
  }

  qualityPolicy.addEventListener("change", () => {
    showQualityPolicy();
    updateRelayControls();
  });
  qualitySave.addEventListener("click", () => {
    const policy = qualityPolicy.value;
    if (policy === "strict" && !window.confirm(`${qualityPreview()}确认对所有新请求启用严格模式？`)) return;
    void runRelayAction(async () => {
      await request("/api/codex/quality", { policy });
      applyRouteOverview(await request(routesPath));
      renderRoutes();
      setMessage(relayMessage, "质量策略已保存，所有入口的新请求已生效。");
    });
  });

  const overrideMinutes = [15, 30, 60, 120];

  function renderQualityOverride(parent, model, channel, buttons) {
    const ending = Boolean(channel.override_until);
    if (!ending && (qualitySettings?.policy !== "strict" || channel.judgment !== "fail" || channel.status !== "available")) return;
    const label = `${channel.station_name} / ${channel.group_name} / ${model}`;
    const controls = element("div", "route-override");
    const duration = element("select");
    if (ending) {
      controls.append(element("small", "", `放行至 ${clock(Date.parse(channel.override_until))}`));
    } else {
      duration.setAttribute("aria-label", `放行时长 ${label}`);
      duration.append(...overrideMinutes.map(minutes => new Option(`${minutes} 分钟`, String(minutes))));
      duration.value = "30";
      controls.append(duration);
      buttons.push(duration);
    }
    const action = routeButton(ending ? "提前结束" : "临时放行", label, () => {
      const target = { station_id: channel.station_id, group_id: channel.group_id, model };
      if (!ending) {
        if (!overrideMinutes.some(minutes => String(minutes) === duration.value)) {
          setMessage(relayMessage, "请选择有效的临时放行时长。", true);
          return;
        }
        target.minutes = Number(duration.value);
        if (!window.confirm(`临时放行「${label}」${target.minutes} 分钟？仅在没有过关或未评审渠道时使用，不改变人工结论、技术限制和恢复计划。`)) return;
      }
      void runRelayAction(async () => {
        await request("/api/codex/quality/override", target, { method: ending ? "DELETE" : "POST" });
        applyRouteOverview(await request(routesPath));
        renderRoutes();
        setMessage(relayMessage, `${label} 已${ending ? "结束临时放行" : "临时放行"}，仅影响新请求。`);
      });
    });
    buttons.push(action);
    controls.append(action);
    parent.append(controls);
  }

  function renderRecovery(parent, model, channel, buttons, multiple) {
    const plan = channel.recovery;
    if (!plan) return;
    const labels = { waiting: "等待复测", running: "恢复检测中", review: "等待人工评审", backoff: "技术退避", exhausted: "恢复额度耗尽" };
    const controls = element("div", "route-override");
    const due = plan.due_ms ? ` · 最早 ${clock(plan.due_ms)}` : "";
    controls.append(element("small", "", `${labels[plan.state]}${due} · 剩余 ${plan.remaining}/3`));
    const target = { station_id: channel.station_id, group_id: channel.group_id, model };
    const label = `${channel.station_name} / ${channel.group_name} / ${model}`;
    if (multiple && channel.group?.models.includes(model)) {
      const manual = routeButton("复测此渠道", label, trigger => openWorkspaceDetection(target, trigger, "模型与接入"));
      buttons.push(manual);
      controls.append(manual);
    }
    if (plan.state === "exhausted") {
      const restart = routeButton("重启恢复计划", label, () => {
        if (!window.confirm(`为「${label}」重启恢复计划？30 分钟后可自动复测，重新获得 3 个任务额度。每个任务可能重试并产生费用。`)) return;
        void runRelayAction(async () => {
          await request("/api/codex/quality/recovery/restart", { ...target, confirm: true });
          applyRouteOverview(await request(routesPath));
          renderRoutes();
          setMessage(relayMessage, `${label} 已重启恢复计划。`);
        });
      });
      buttons.push(restart);
      controls.append(restart);
    }
    parent.append(controls);
  }

  function renderRoutes() {
    const groups = new Map(settings.groups.map(group => [group.id, group]));
    const known = new Map(stations.flatMap(station => stationGroups(station)
      .filter(group => !group.legacy)
      .map(group => [group.id, { ...group, station: station.name, station_id: station.id }])));
    const routeMap = { ...settings.routes, ...(settings.route_channels || {}) };
    const names = Object.keys(routeMap).sort(compareModels);
    const savedModels = [];
    routeRows.clear();
    egressRows.length = 0;
    models.replaceChildren();
    for (const model of names) {
      const ids = Array.isArray(routeMap[model]) ? routeMap[model] : [routeMap[model]];
      const channels = ids.map(id => routeDetails.get(`${model}:${id}`) || { group_id: id })
        .map(channel => ({ ...channel, group: groups.get(channel.group_id), known: known.get(channel.group_id) }));
      const primary = channels[0];
      const group = primary?.group;
      const saved = group || primary?.known;
      const route = routeQuality.get(model);
      const selected = channels.find(channel => channel.group_id === route?.selected_group_id);
      const testChannel = channels.find(channel => channel.group?.models.includes(model) && channel.status === "available") ||
        channels.find(channel => channel.group?.models.includes(model));
      const available = testChannel && route?.quality_status !== "unavailable";
      const judgment = route?.quality_status || (group && detectionConclusions.get(historyRowKey(group.station_id, group.id, model))?.judgment);
      const [label, tone] = judgment === "paused" ? ["无过关渠道", "warn"] :
        judgment === "override" ? ["临时放行中", "warn"] :
        !available ? ["不可用", "warn"] : judgment === "pass" ? ["可用", "good"] :
        judgment === "fail" ? ["复测不过关", "warn"] : ["未评审", "pending"];
      const tr = element("tr");
      if (model === targetModel) {
        tr.setAttribute("aria-current", "true");
        tr.tabIndex = -1;
      }
      const status = element("td");
      status.append(element("span", "route-tag " + tone, label));
      if (judgment === "paused") status.append(element("small", "", "已暂停，请复测、修改路由或临时放行"));
      else if (judgment === "override") status.append(element("small", "", "评审不过关，应急转发中"));
      else if (available && judgment !== "pass") status.append(element("small", "", "仍在转发，请复测"));
      if (selected && selected !== primary) status.append(element("small", "", `当前使用渠道 ${selected.position}`));
      const actions = element("div", "route-actions");
      const edit = routeButton("修改", model, () => editRoute(model));
      const remove = routeButton("删除", model, () => confirmRemoval(model));
      const buttons = [edit];
      let retest;
      if (testChannel) {
        if (available) savedModels.push(model);
        retest = routeButton("复测", model, trigger => {
          const target = { station_id: testChannel.group.station_id, group_id: testChannel.group_id, model };
          openWorkspaceDetection(target, trigger, "模型与接入", () => {
            routeRows.get(model)?.retest?.focus({ preventScroll: true });
          });
        });
        buttons.push(retest);
      }
      buttons.push(remove);
      actions.append(...buttons);
      const cell = element("td");
      const outlet = element("td", "eg-outlet", "—");
      egressRows.push({id: saved?.station_id, model, tr, cell: outlet});
      const routeCell = element("td", "", primary?.group?.name || primary?.known?.name || `分组 #${primary?.group_id || "—"}`);
      const channelDetails = element("div", "route-channel-details");
      channels.forEach((channel, index) => {
        const item = element("div", "route-channel-line");
        const name = channel.group?.name || channel.known?.name || `分组 #${channel.group_id}`;
        const station = channel.group ? stations.find(site => site.id === channel.group.station_id)?.name : channel.known?.station || "—";
        item.append(element("b", "route-channel-position", String(index + 1)), element("span", "", `${station} / ${name}`));
        if (channel.status === "frozen") {
          const until = channel.frozen_until ? `，恢复 ${clock(Date.parse(channel.frozen_until))}` : "";
          item.append(element("small", "route-channel-frozen", `临时冻结${channel.freeze_reason ? ` · ${routeFailureLabels[channel.freeze_reason] || channel.freeze_reason}` : ""}${until}`));
        } else {
          const review = channel.judgment === "pass" ? "过关" : channel.judgment === "fail" ? "不过关" : "未评审";
          const detail = channel.status === "available" ? `可用 · ${review}` :
            channel.status === "egress_unavailable" ? "出口不可用" : channel.status === "unavailable" ? "不可用" : "状态未知";
          item.append(element("small", channel.judgment === "fail" ? "route-channel-frozen" : "route-channel-available", detail));
        }
        renderQualityOverride(channels.length === 1 ? status : item, model, channel, buttons);
        renderRecovery(channels.length === 1 ? status : item, model, channel, buttons, channels.length > 1);
        channelDetails.append(item);
      });
      if (channels.length > 1 || channels.some(channel => channel.status === "frozen")) routeCell.append(channelDetails);
      const routeLabels = ["模型", "中转站", "分组", "状态", "站点出口", "操作"];
      const routeCells = [element("td", "mono", model), element("td", "", saved?.station || "—"),
        routeCell, status, outlet, cell];
      routeCells.forEach((routeCell, index) => routeCell.setAttribute("data-label", routeLabels[index]));
      cell.append(actions);
      tr.append(...routeCells);
      models.append(tr);
      routeRows.set(model, { tr, buttons, retest, channels: ids, label: channels.map(channel => `${channel.group?.station || channel.known?.station || "—"} / ${channel.group?.name || channel.known?.name || `分组 #${channel.group_id}`}`).join("，") });
    }
    renderEgress();
    byId("route-panel").hidden = false;
    byId("route-count").textContent = `${names.length} 条`;
    byId("route-table").hidden = byId("route-add").hidden = !names.length;
    byId("route-blank").hidden = byId("route-add-empty").hidden = Boolean(names.length);
    setMessage(modelStatus, targetModel && !routeRows.has(targetModel) ? `${targetModel} 当前没有配置路由。` : "");
    exampleModel = savedModels.includes(exampleModel) ? exampleModel : savedModels[0] || "";
    configModel.replaceChildren(...savedModels.map(name => new Option(name, name)));
    configModel.value = exampleModel;
    byId("codex-config-choice").hidden = savedModels.length < 2;
    renderConfigExample();
    updateRelayControls();
  }

  function compareModels(a, b) {
    return a.localeCompare(b, "en", { numeric: true });
  }

  function showRouteStep(step, title) {
    candidateRead?.abort();
    selectedGroup = null;
    byId("route-title").textContent = title;
    byId("route-model-step").hidden = step !== "model";
    byId("route-target-step").hidden = routeSave.hidden = step !== "target";
    byId("route-delete").hidden = byId("route-confirm").hidden = step !== "delete";
    byId("route-retry").hidden = true;
    routeSave.disabled = true;
    setMessage(routeFeedback);
    if (!routeDialog.open) routeDialog.showModal();
  }

  function chooseModel() {
    dialogModel = "";
    showRouteStep("model", "添加路由");
    modelSearch.value = "";
    const names = [...new Set(settings.groups.flatMap(group => group.models))]
      .filter(model => !Object.hasOwn(settings.routes, model)).sort(compareModels);
    modelSearch.hidden = !names.length;
    byId("route-stations").hidden = Boolean(names.length);
    byId("route-model-label").hidden = !names.length;
    byId("route-model-results").replaceChildren(...names.map(model => {
      const button = element("button", "button", model);
      button.type = "button";
      button.addEventListener("click", () => editRoute(model));
      return button;
    }));
    filterModels();
    (names.length ? modelSearch : byId("route-stations")).focus();
  }

  function filterModels() {
    const items = byId("route-model-results").children;
    const query = modelSearch.value.trim().toLowerCase();
    let found = false;
    for (const item of items) {
      item.hidden = !item.textContent.toLowerCase().includes(query);
      found ||= !item.hidden;
    }
    byId("route-model-empty").hidden = found;
    byId("route-model-note").textContent = items.length ? "没有符合条件的模型。" :
      settings.groups.some(group => group.models.length) ? "所有可用模型都已配置路由。" : "请先导入中转站及分组。";
  }

  function supportingGroups(model) {
    return settings.groups.filter(group => group.models.includes(model) && !group.relay_unavailable);
  }

  async function editRoute(model, { preserveSearch = false } = {}) {
    dialogModel = model;
    const current = routeRows.get(model);
    draftChannels = [...(current?.channels || (settings.route_channels?.[model] || [settings.routes[model]]).filter(Boolean))];
    originalChannels = [...draftChannels];
    showRouteStep("target", current ? "修改路由" : "添加路由");
    byId("route-target-model").textContent = model;
    byId("route-current").textContent = current ? "当前渠道　" + current.label : "";
    byId("route-reselect").hidden = Boolean(current);
    byId("route-change-note").hidden = !current;
    byId("route-results").hidden = byId("route-no-groups").hidden = true;
    if (!preserveSearch) routeSearch.value = "";
    candidates.replaceChildren();
    renderDraftChannels();
    setMessage(routeFeedback, "正在读取全部历史指标…");
    const controller = new AbortController();
    candidateRead = controller;
    try {
      const query = `period=all&model=${encodeURIComponent(model)}&passed_only=true`;
      const result = await request("/api/group-rankings?" + query, undefined, { signal: controller.signal });
      if (controller.signal.aborted || !routeDialog.open) return;
      // Preserve the server's estimated cost order, with missing estimates last.
      const supported = supportingGroups(model);
      const groups = new Map(supported.map(group => [group.id, group]));
      const choices = result.groups.filter(item => groups.get(item.group_id)?.station_id === item.station_id && !groups.get(item.group_id)?.relay_unavailable);
      for (const item of choices) candidates.append(candidateRow(item, groups.get(item.group_id)));
      setMessage(routeFeedback);
      byId("route-results").hidden = !choices.length;
      const other = choices.some(item => !draftChannels.includes(item.group_id));
      byId("route-no-groups").hidden = other;
      byId("route-empty-title").textContent = choices.length ? "暂无其他过关分组" : "暂无过关分组";
      byId("route-empty-note").textContent = supported.length ? "为这个模型生成检测作品，判定过关后即可选择分组。" :
        "当前没有支持此模型的可用分组，请先导入或更新中转站。";
      routeDetect.hidden = other;
      routeDetect.textContent = supported.length ? "去检测" : "前往中转站";
      filterChoices();
      (choices.length ? routeSearch : routeDetect).focus();
    } catch (error) {
      if (controller.signal.aborted) return;
      setMessage(routeFeedback, `读取分组失败。 ${error.message}`, true);
      byId("route-retry").hidden = false;
    }
  }

  function candidateRow(item, group) {
    const row = element("label", "route-choice");
    const radio = element("input");
    radio.type = "radio";
    radio.name = "route-target";
    radio.value = String(group.id);
    radio.disabled = draftChannels.includes(group.id);
    const label = `${group.station} / ${group.name}`;
    row.dataset.search = label.toLowerCase();
    const name = element("b", "", label);
    if (radio.disabled) name.append(element("small", "", "当前分组"));
    row.append(radio, name);
    const rate = value => Number.isFinite(value) ? rankingNumberFormat.format(value) + "×" : "—";
    const metrics = [
      ["计算倍率 · 80% 基准", rate(item.multiplier) + (item.ranking_cache_rate == null ? "" : ` · 缓存 ${formatRelayPercent(item.ranking_cache_rate)}`)],
      ["标称倍率", rate(item.declared_multiplier)],
      ["首字耗时", Number.isFinite(item.avg_first_byte_ms) ? rankingDurationFormat.format(item.avg_first_byte_ms / 1000) + " 秒" : "—"],
      ["输出速度", Number.isFinite(item.output_tps) ? item.output_tps.toFixed(1) + " Token/秒" : "—"],
      ["有效样本", item.multiplier == null ? rankingLabel(item) : `有效样本 ${item.estimated_count ?? 0} / ${item.total ?? 0} 笔`],
    ];
    for (const [caption, value] of metrics) {
      const span = element("span", "", value);
      span.dataset.caption = caption;
      row.append(span);
    }
    radio.addEventListener("change", () => {
      if (radio.checked && !radio.disabled && !row.hidden) {
        selectedGroup = group.id;
        routeAddChannel.disabled = false;
        routeSave.disabled = !channelsChanged() && !(draftChannels.length <= 1 && selectedGroup);
      }
    });
    return row;
  }

  function routeGroupLabel(groupID) {
    const detail = routeDetails.get(`${dialogModel}:${groupID}`);
    const group = settings.groups.find(item => item.id === groupID);
    if (group) return `${group.station_name || group.station || "站点"} / ${group.name}`;
    return detail ? `${detail.station_name || "站点"} / ${detail.group_name || `分组 #${groupID}`}` : `分组 #${groupID}`;
  }

  function renderDraftChannels() {
    routeDraftList.replaceChildren();
    draftChannels.forEach((groupID, index) => {
      const row = element("div", "route-draft-row");
      row.append(element("b", "route-channel-position", String(index + 1)), element("span", "", routeGroupLabel(groupID)));
      const moveUp = element("button", "button button-quiet button-small", "上移");
      const moveDown = element("button", "button button-quiet button-small", "下移");
      const remove = element("button", "button button-quiet button-small", "删除");
      moveUp.disabled = index === 0;
      moveDown.disabled = index === draftChannels.length - 1;
      moveUp.addEventListener("click", () => { [draftChannels[index - 1], draftChannels[index]] = [draftChannels[index], draftChannels[index - 1]]; renderDraftChannels(); });
      moveDown.addEventListener("click", () => { [draftChannels[index + 1], draftChannels[index]] = [draftChannels[index], draftChannels[index + 1]]; renderDraftChannels(); });
      remove.addEventListener("click", () => { draftChannels.splice(index, 1); renderDraftChannels(); });
      row.append(moveUp, moveDown, remove);
      routeDraftList.append(row);
    });
    routeSave.disabled = writing || (!channelsChanged() && !(draftChannels.length === 0 && selectedGroup));
    routeAddChannel.disabled = writing || !selectedGroup || draftChannels.includes(selectedGroup);
  }

  function filterChoices() {
    const query = routeSearch.value.trim().toLowerCase();
    let found = false;
    for (const row of candidates.children) {
      row.hidden = !row.dataset.search.includes(query);
      found ||= !row.hidden;
      const radio = row.firstElementChild;
      if (row.hidden && radio.checked) {
        radio.checked = false;
        selectedGroup = null;
        routeAddChannel.disabled = true;
        routeSave.disabled = !channelsChanged();
      }
    }
    byId("route-no-match").hidden = found;
  }

  function channelsChanged() {
    return draftChannels.length !== originalChannels.length || draftChannels.some((id, index) => id !== originalChannels[index]);
  }

  function confirmRemoval(model) {
    dialogModel = model;
    byId("route-delete-model").textContent = model;
    byId("route-delete-group").textContent = routeRows.get(model).label;
    showRouteStep("delete", "删除路由");
    byId("route-cancel").focus();
  }

  function changeRoute(removing) {
    const model = dialogModel;
    if (!removing && !draftChannels.length && !selectedGroup) return;
    const saveChannels = !removing && selectedGroup && (draftChannels.length === 0 ||
      draftChannels.length === 1 && selectedGroup !== draftChannels[0]) ? [selectedGroup] : draftChannels;
    void runRelayAction(async () => {
      if (removing) {
        await request(routesPath, { model }, { method: "DELETE" });
        delete settings.routes[model];
        if (settings.route_channels) delete settings.route_channels[model];
        if (targetModel === model) targetModel = "";
        setMessage(relayMessage, `已删除 ${model} 的路由。`);
      } else {
        const payload = saveChannels.length === 1 ? { model, group_id: saveChannels[0] } : { model, channels: saveChannels };
        await request(routesPath, payload);
        settings.routes[model] = saveChannels[0];
        settings.route_channels ||= {};
        settings.route_channels[model] = [...saveChannels];
        targetModel = exampleModel = model;
        if (!settings.key_id && !keyRevoked) accessPanel.open = true;
        setMessage(relayMessage, `已保存 ${model} 的路由。`);
      }
      routeDialog.close();
      if (qualitySettings) applyRouteOverview(await request(routesPath));
      renderRoutes();
      (routeRows.get(model)?.tr || byId("codex-relay-models-title")).focus();
    }, routeFeedback);
  }

  function goToStations() {
    routeDialog.close();
    showWorkspacePage("stations");
  }

  for (const id of ["route-add", "route-add-empty", "route-reselect"]) byId(id).addEventListener("click", chooseModel);
  for (const id of ["route-cancel", "route-close"]) byId(id).addEventListener("click", () => routeDialog.close());
  routeDialog.addEventListener("cancel", event => { if (writing) event.preventDefault(); });
  routeDialog.addEventListener("close", () => { if (!routeDialog.open) candidateRead?.abort(); });
  byId("route-stations").addEventListener("click", goToStations);
  byId("route-retry").addEventListener("click", () => editRoute(dialogModel));
  modelSearch.addEventListener("input", filterModels);
  routeSearch.addEventListener("input", filterChoices);
  routeSave.addEventListener("click", () => changeRoute(false));
  routeAddChannel.addEventListener("click", () => {
    if (!selectedGroup || draftChannels.includes(selectedGroup)) return;
    draftChannels.push(selectedGroup);
    selectedGroup = null;
    for (const row of candidates.children) row.firstElementChild.checked = false;
    renderDraftChannels();
    updateRelayControls();
  });
  byId("route-confirm").addEventListener("click", () => changeRoute(true));
  routeDetect.addEventListener("click", () => {
    const model = dialogModel;
    routeDialog.close();
    openWorkspaceGroupSelection(model, routeDetect, "模型与接入", () => editRoute(model, { preserveSearch: true }));
  });

  function renderConfigExample() {
    byId("codex-config-example").textContent = [
      "model = " + JSON.stringify(exampleModel || "填写已保存路由的模型名"),
      'model_provider = "relaygauge"',
      "",
      "[model_providers.relaygauge]",
      'name = "RelayGauge"',
      "base_url = " + JSON.stringify(baseURL.value),
      "model_catalog_url = " + JSON.stringify(baseURL.value + "/models"),
      'env_key = "RELAYGAUGE_API_KEY"',
      'wire_api = "responses"',
      "supports_websockets = false",
    ].join("\n");
  }

  refreshCodexRelayView = (stationsChanged) => {
    if (settings && (stationsChanged || (currentPage === "models" && qualitySettings)) && !reading && !writing) {
      // The settings endpoint also checks the group's encrypted upstream key.
      void readRelaySettings();
    }
    if (settings && currentPage === "models" && !reading) renderRoutes();
    updateOverview();
  };

  async function readRelaySettings() {
    if (reading || writing) return;
    reading = true;
    settingsError = "";
    updateRelayControls();
    relayRetry.hidden = true;
    setMessage(relayMessage, "正在读取模型分组…");
    try {
      const result = await request("/api/codex/relay-settings");
      if (typeof result?.key_id !== "string" || !Array.isArray(result.groups) ||
          !result.routes || typeof result.routes !== "object" || Array.isArray(result.routes) ||
          Object.values(result.routes).some((id) => !Number.isInteger(id) || id <= 0)) {
        throw new Error("工作台返回的模型路由无法识别。");
      }
      const routeResult = currentPage === "models" && result.route_channels ? await request(routesPath) : null;
      applyRouteOverview(routeResult);
      if (settings?.key_id !== result.key_id || !result.key_viewable) showKey();
      settings = result;
      setMessage(relayMessage);
      if (currentPage === "models") {
        renderRoutes();
        if (routeDialog.open) {
          if (!dialogModel) chooseModel();
          else if (!routeSave.hidden) void editRoute(dialogModel);
          else routeDialog.close();
        }
        const target = routeRows.get(targetModel)?.tr;
        if (target && !routeDialog.open) {
          target.focus({ preventScroll: true });
          target.scrollIntoView({ block: "nearest" });
        }
      }
    } catch (error) {
      if (routeDialog.open) routeDialog.close();
      settings = null;
      showKey();
      settingsError = error.message;
      models.replaceChildren();
      routeRows.clear();
      byId("route-panel").hidden = true;
      modelStatus.textContent = "";
      byId("codex-config-choice").hidden = true;
      byId("codex-config-example").textContent = "";
      relayRetry.hidden = false;
      setMessage(relayMessage, `读取中转配置失败。 ${error.message}`, true);
    } finally {
      reading = false;
      updateRelayControls();
      updateOverview();
    }
  }

  function applyCollapsedSidebar(collapsed) {
    shell.dataset.sidebarCollapsed = String(collapsed);
    desktopToggle.setAttribute("aria-expanded", String(!collapsed));
    desktopToggle.setAttribute("aria-label", collapsed ? "展开侧栏" : "收起侧栏");
  }

  function setDrawer(open) {
    drawerOpen = open;
    workspaceContent.inert = open;
    sidebar.inert = mobileLayout.matches && !open;
    mobileToggle.setAttribute("aria-expanded", String(open));
    if (open) {
      shell.dataset.drawerOpen = "";
      sidebar.setAttribute("role", "dialog");
      sidebar.setAttribute("aria-modal", "true");
      sidebar.setAttribute("aria-label", "工作台菜单");
      drawerClose.focus();
    } else {
      delete shell.dataset.drawerOpen;
      sidebar.removeAttribute("role");
      sidebar.removeAttribute("aria-modal");
      sidebar.removeAttribute("aria-label");
      adminMenu.open = false;
    }
  }

  function dismissDrawer() {
    setDrawer(false);
    mobileToggle.focus();
  }

  let initiallyCollapsed = false;
  try {
    initiallyCollapsed = window.localStorage.getItem(sidebarPreference) === "true";
  } catch {
    // The current view can still be collapsed when browser storage is unavailable.
  }
  applyCollapsedSidebar(initiallyCollapsed);
  desktopToggle.addEventListener("click", () => {
    const collapsed = shell.dataset.sidebarCollapsed !== "true";
    shell.dataset.sidebarTransition = "";
    applyCollapsedSidebar(collapsed);
    try {
      window.localStorage.setItem(sidebarPreference, String(collapsed));
    } catch {
      // The current view already reflects the selected layout.
    }
  });

  setDrawer(false);
  mobileToggle.addEventListener("click", () => {
    if (mobileLayout.matches) setDrawer(true);
  });
  drawerClose.addEventListener("click", dismissDrawer);
  byId("sidebar-backdrop").addEventListener("click", dismissDrawer);
  document.addEventListener("focusin", (event) => { lastFocus = event.target; });
  mobileLayout.addEventListener("change", () => {
    const active = document.activeElement === document.body ? lastFocus : document.activeElement;
    setDrawer(false);
    if (mobileLayout.matches && sidebar.contains(active)) mobileToggle.focus();
    if (!mobileLayout.matches && (active === drawerClose || active === mobileToggle)) desktopToggle.focus();
    if (!mobileLayout.matches && (active === openPassword || active === logout)) adminToggle.focus();
  });

  document.addEventListener("click", (event) => {
    if (adminMenu.open && !adminMenu.contains(event.target)) adminMenu.open = false;
  });
  document.addEventListener("keydown", (event) => {
    if (event.key === "Escape" && drawerOpen) {
      event.preventDefault();
      dismissDrawer();
    } else if (event.key === "Escape" && adminMenu.open && !document.querySelector("dialog[open]")) {
      event.preventDefault();
      adminMenu.open = false;
      adminToggle.focus();
    } else if (event.key === "Tab" && drawerOpen) {
      const navControls = Array.from(navigation.values());
      const lastControl = navControls[navControls.length - 1] || desktopToggle;
      if (event.shiftKey && document.activeElement === drawerClose) {
        event.preventDefault();
        lastControl.focus();
      } else if (!event.shiftKey && document.activeElement === lastControl) {
        event.preventDefault();
        drawerClose.focus();
      }
    }
  });

  openPassword.addEventListener("click", () => {
    if (drawerOpen) dismissDrawer();
    else if (adminMenu.open) {
      adminMenu.open = false;
      adminToggle.focus();
    }
    setMessage(passwordMessage);
    passwordDialog.showModal();
  });
  logout.addEventListener("click", () => { adminMenu.open = false; });
  byId("workspace-password-close").addEventListener("click", () => passwordDialog.close());
  passwordDialog.addEventListener("close", () => passwordForm.reset());
  passwordForm.addEventListener("submit", async (event) => {
    event.preventDefault();
    const submit = passwordForm.querySelector('button[type="submit"]');
    submit.disabled = true;
    setMessage(passwordMessage);
    try {
      await request("/api/workspace/password", {
        current_password: byId("workspace-current-password").value,
        new_password: byId("workspace-new-password").value,
      });
      passwordForm.reset();
      setMessage(passwordMessage, "已更新访问密码。两个入口的新登录使用新密码。");
    } catch (error) {
      setMessage(passwordMessage, error.message, true);
    } finally {
      submit.disabled = false;
    }
  });

  for (const [page, link] of navigation) {
    link.addEventListener("click", () => {
      const wasOpen = drawerOpen;
      if (wasOpen) setDrawer(false);
      if (detectionResume) {
        restoreGroupView(groupViewOrigin);
        groupViewOrigin = undefined;
        detectionResume = undefined;
        byId("detection-back").hidden = true;
      }
      if (!showWorkspacePage(page, { refreshRankings: page === "groups" }) && wasOpen) mobileToggle.focus();
    });
  }
  document.addEventListener("visibilitychange", () => {
    if (document.visibilityState !== "visible") {
      overview.pageVisibilityChanged(false);
      showKey();
      return;
    }
    if (currentPage === "overview") {
      overview.pageVisibilityChanged(true);
      void readRelaySettings();
    } else if (currentPage === "models") {
      void readEgress();
      if (qualitySettings && !routeDialog.open) void readRelaySettings();
    } else if (currentPage === "requests") {
      void overview.refreshRequests();
    }
  });
  returnButton.addEventListener("click", () => returnToRequest?.());
  byId("detection-back").addEventListener("click", () => {
    const resume = detectionResume;
    if (!resume) return;
    detectionResume = undefined;
    byId("detection-back").hidden = true;
    resume();
  });
  byId("browser-relay-models").addEventListener("click", () => {
    window.relaygaugeCloseRelayImportPanel?.();
    showWorkspacePage("models", { step: "route" });
  });
  relayRetry.addEventListener("click", () => void readRelaySettings());
  configModel.addEventListener("change", () => {
    exampleModel = configModel.value;
    renderConfigExample();
  });
  accessPanel.addEventListener("toggle", () => {
    if (!accessPanel.open) showKey();
  });
  window.addEventListener("pagehide", () => showKey());
  function loadClientKey(path) {
    void runRelayAction(async () => {
      showKey();
      const version = keyViewVersion;
      const result = await request(path, {});
      settings.key_id = result.key_id;
      settings.key_viewable = true;
      keyRevoked = false;
      if (version === keyViewVersion && currentPage === "models" && accessPanel.open && !document.hidden) {
        showKey(result.client_key);
      }
    });
  }
  keyToggle.addEventListener("click", () => {
    if (newKey.hidden) loadClientKey("/api/codex/key/reveal");
    else showKey();
  });
  issue.addEventListener("click", () => {
    if (settings.key_id && !window.confirm("轮换后，旧 Key 会立即失效。继续轮换？")) return;
    loadClientKey("/api/codex/key/issue");
  });
  revoke.addEventListener("click", () => {
    if (!window.confirm("撤销后，两个入口都会拒绝使用此 Key 的新请求。继续撤销？")) return;
    void runRelayAction(async () => {
      await request("/api/codex/key/revoke", {});
      showKey();
      settings.key_id = "";
      settings.key_viewable = false;
      keyRevoked = true;
      setMessage(relayMessage, "已撤销客户端 Key。");
    });
  });
  function copyField(button, input, label) {
    byId(button).addEventListener("click", async () => {
      try {
        await navigator.clipboard.writeText(input.value ?? input.textContent);
        setMessage(relayMessage, `已复制${label}。`);
      } catch {
        if (input.select) input.select();
        else window.getSelection().selectAllChildren(input);
        setMessage(relayMessage, `请复制已选中的${label}。`);
      }
    });
  }
  byId("route-endpoints").addEventListener("click", () => {
    byId("route-endpoint-url").value = baseURL.value;
    byId("route-endpoint-dialog").showModal();
  });
  let detectionSettingsOpener;
  const autoEnabled = byId("auto-pelican-enabled");
  const autoMode = byId("auto-pelican-mode");
  const autoInterval = byId("auto-pelican-interval");
  const autoValidity = byId("auto-pelican-validity");
  const autoCooldown = byId("auto-pelican-cooldown");
  const autoPassSlowdown = byId("auto-pelican-pass-slowdown");
  const autoPendingLimit = byId("auto-pelican-pending-limit");
  const autoRecovery = byId("auto-pelican-recovery-enabled");
  const syncCooldownLimit = () => { autoCooldown.max = autoValidity.value; };
  autoValidity.addEventListener("input", syncCooldownLimit);
  const autoCustom = byId("auto-pelican-custom-interval");
  const autoRequestThreshold = byId("auto-pelican-request-threshold");
  const autoRetryCount = byId("auto-pelican-retry-count");
  const autoRequestThresholdField = byId("auto-pelican-request-threshold-field");
  const syncAutoMode = () => {
    const requestMode = autoMode.value === "requests";
    const combined = autoMode.value === "combined";
    byId("auto-pelican-mode-field").hidden = combined;
    byId("auto-pelican-legacy-note").hidden = combined;
    byId("auto-pelican-validity-note").hidden = !combined;
    byId("auto-pelican-validity-field").hidden = !combined;
    autoValidity.disabled = !combined;
    autoValidity.required = combined;
    byId("auto-pelican-cooldown-field").hidden = !combined;
    byId("auto-pelican-review-fields").hidden = !combined;
    autoCooldown.disabled = !combined;
    autoCooldown.required = combined;
    syncCooldownLimit();
    byId("auto-pelican-interval-field").hidden = requestMode || combined;
    autoInterval.disabled = requestMode || combined;
    autoCustom.hidden = autoInterval.disabled || autoInterval.value !== "custom";
    autoCustom.disabled = autoCustom.hidden;
    autoCustom.required = !autoCustom.hidden;
    autoRequestThreshold.disabled = !requestMode && !combined;
    autoRequestThresholdField.hidden = autoRequestThreshold.disabled;
    autoRequestThreshold.required = !autoRequestThreshold.disabled;
  };
  autoInterval.addEventListener("change", syncAutoMode);
  autoMode.addEventListener("change", syncAutoMode);
  // The settings API requires the original rollback snapshot on every save.
  let legacyProxyURL;
  let savedAuto;
  detectionTimeoutOpen.addEventListener("click", (event) => {
    detectionSettingsOpener = event.currentTarget;
    adminMenu.open = false;
    detectionTimeoutDialog.showModal();
    setMessage(detectionTimeoutMessage);
    detectionTimeoutSave.disabled = true;
    void request("/api/workspace-settings", undefined, { method: "GET" }).then((settings) => {
      byId("workspace-node-identity").textContent = `${settings.node_name} · 节点 ID ${settings.node_id_short}`;
      legacyProxyURL = settings.proxy_url;
      byId("detection-total-timeout").value = settings.detection_timeouts.total_timeout_ms / 60000;
      byId("detection-idle-timeout").value = settings.detection_timeouts.idle_timeout_ms / 1000;
      autoEnabled.checked = settings.auto_pelican_enabled ?? false;
      autoMode.value = ["time", "requests", "combined"].includes(settings.auto_pelican_mode) ? settings.auto_pelican_mode : "time";
      autoValidity.value = String(settings.auto_pelican_validity_minutes ?? 120);
      autoCooldown.value = String(settings.auto_pelican_cooldown_minutes ?? 15);
      autoPassSlowdown.checked = settings.auto_pelican_pass_slowdown ?? true;
      autoPendingLimit.checked = settings.auto_pelican_pending_limit ?? true;
      autoRecovery.checked = settings.auto_pelican_recovery_enabled ?? true;
      const intervalValue = Number(settings.auto_pelican_interval_minutes ?? 5);
      autoInterval.value = [5, 10, 15, 30, 60, 120].includes(intervalValue) ? String(intervalValue) : "custom";
      autoCustom.value = autoInterval.value === "custom" ? String(intervalValue) : "";
      autoRequestThreshold.value = String(settings.auto_pelican_request_threshold ?? 200);
      autoRetryCount.value = String(settings.auto_pelican_retry_count ?? 3);
      syncAutoMode();
      savedAuto = {
        enabled: autoEnabled.checked, interval: intervalValue, mode: autoMode.value,
        validity: Number(autoValidity.value),
        cooldown: Number(autoCooldown.value),
        passSlowdown: autoPassSlowdown.checked, pendingLimit: autoPendingLimit.checked,
        recovery: autoRecovery.checked,
        threshold: Number(autoRequestThreshold.value), retryCount: Number(autoRetryCount.value),
      };
      detectionTimeoutSave.disabled = false;
    }).catch((error) => {
      setMessage(detectionTimeoutMessage, error.message, true);
    });
  });
  byId("detection-timeout-close").addEventListener("click", () => detectionTimeoutDialog.close());
  detectionTimeoutDialog.addEventListener("close", () => detectionSettingsOpener?.focus());
  detectionTimeoutForm.addEventListener("submit", (event) => {
    event.preventDefault();
    detectionTimeoutSave.disabled = true;
    detectionTimeoutMessage.hidden = true;
    const auto = {
      enabled: autoEnabled.checked,
      mode: autoMode.value,
      validity: Number(autoValidity.value),
      cooldown: Number(autoCooldown.value),
      passSlowdown: autoPassSlowdown.checked, pendingLimit: autoPendingLimit.checked,
      recovery: autoRecovery.checked,
      interval: autoInterval.disabled ? savedAuto.interval : Number(autoInterval.value === "custom" ? autoCustom.value : autoInterval.value),
      threshold: autoRequestThreshold.disabled ? savedAuto.threshold : Number(autoRequestThreshold.value),
      retryCount: Number(autoRetryCount.value),
    };
    const triggerChanged = ["enabled", "interval", "mode", "threshold"].some((key) => auto[key] !== savedAuto[key]);
    void request("/api/workspace-settings", {
      ...(triggerChanged && {
        auto_pelican_enabled: auto.enabled,
        ...(auto.mode !== "combined" && { auto_pelican_interval_minutes: auto.interval }),
        auto_pelican_mode: auto.mode,
        auto_pelican_request_threshold: auto.threshold,
      }),
      ...(auto.validity !== savedAuto.validity && { auto_pelican_validity_minutes: auto.validity }),
      ...(auto.cooldown !== savedAuto.cooldown && { auto_pelican_cooldown_minutes: auto.cooldown }),
      ...(auto.passSlowdown !== savedAuto.passSlowdown && { auto_pelican_pass_slowdown: auto.passSlowdown }),
      ...(auto.pendingLimit !== savedAuto.pendingLimit && { auto_pelican_pending_limit: auto.pendingLimit }),
      ...(auto.recovery !== savedAuto.recovery && { auto_pelican_recovery_enabled: auto.recovery }),
      ...(auto.retryCount !== savedAuto.retryCount && { auto_pelican_retry_count: auto.retryCount }),
      proxy_url: legacyProxyURL,
      total_timeout_ms: Number(byId("detection-total-timeout").value) * 60000,
      idle_timeout_ms: Number(byId("detection-idle-timeout").value) * 1000,
    }).then(() => {
      savedAuto = auto;
      setMessage(detectionTimeoutMessage, "工作台设置已保存。");
      detectionTimeoutSave.disabled = false;
    }).catch((error) => {
      setMessage(detectionTimeoutMessage, error.message, true);
      detectionTimeoutSave.disabled = false;
    });
  });
  byId("route-endpoint-close").addEventListener("click", () => byId("route-endpoint-dialog").close());
  copyField("codex-config-copy", byId("codex-config-example"), "Codex 配置");
  copyField("codex-key-copy", keyValue, "客户端 Key");
  copyField("codex-base-copy", baseURL, "接入地址");
  showKey();
  byId("workspace-nav").hidden = false;
  showWorkspacePage("overview");
}
