// The logged-in workspace drives both transports. Only the database grants work.
(() => {
  const path = "/api/relay/quotes/";
  const failures = {
    token: "请在连接设置中更新访问令牌",
    login_required: "请登录官网后重新核价",
    permission_required: "请授权扩展后重新核价",
    account_changed: "请核对官网账号后重新核价",
    site_permission_denied: "官网拒绝了扩展请求，请核对官网访问权限",
    device_verification_required: "扩展请求未通过官网设备验证，已暂停自动核价，请在官网核实设备验证状态",
    not_ready: "官网页面未能及时加载，请确认官网可打开后重试",
    site_timeout: "读取官网接口超时，请稍后重试",
    missing_quote: "部分报价缺失或分组无法确认，已保留原值，请完整同步",
    site_incompatible: "分组身份无法确认，请完整同步",
    rate_limited: "官网限流，冷却后重试",
    unavailable: "官网暂不可用，冷却后重试",
    extension: "请安装或启用工作台扩展",
    upgrade: "请将扩展升级到 1.11.0 或更高版本",
  };
  function failureMessage(code, result) {
    if (code === "missing_quote" && result?.missing?.length) {
      const names = result.missing.slice(0, 3).join("、");
      const suffix = result.missing.length > 3 ? "等 " + result.missing.length + " 个分组" : "";
      return "已核查 " + result.verified + " 个分组，未核实「" + names + "」" + suffix + "，已保留原报价，请完整同步";
    }
    return failures[code] || failures.unavailable;
  }
  let statuses = new Map();
  let started = false;
  let checking = false;
  let extension = "";
  const busy = new Set();
  const status = id => statuses.get(id);
  window.relaygaugeQuoteStatus = status;

  window.relaygaugeRenderQuote = (station, result, actions, disabled) => {
    const q = status(station.id);
    if (!q) return;
    const running = q.running || busy.has(station.id);
    const problem = q.failure || (!q.personal && extension);
    const line = element("div", "station-quote");
    const last = q.checked_ms ? dateLabel(q.checked_ms) : "尚未核查";
    const parts = ["报价 · " + last];
    if (running) parts.push("核查中…");
    else {
      if (q.deviation) parts.push("报价可能已变化");
      if (q.overdue) parts.push("待核查");
      if (!q.failure && q.reason === "deviation" && !q.changed && q.verified) parts.push("倍率未变，请核对其他计费规则");
    }
    line.textContent = parts.join(" · ");
    if (q.last_change) {
      const c = q.last_change;
      const change = element("span", "station-quote-change", `最近变化 · ${c.name} ${c.previous}× → ${c.multiplier}×`);
      change.title = dateLabel(c.at_ms);
      line.append(change);
    }
    if (!running && problem) line.append(element("span", "station-result-message", failureMessage(problem, q)));
    result.append(line);
    const button = (label, run) => {
      const b = element("button", "button button-quiet button-small", label);
      b.type = "button";
      b.disabled = Boolean(disabled || running);
      b.addEventListener("click", run);
      actions.append(b);
    };
    if (problem === "permission_required") button("去授权", () => window.relaygaugeOpenAuthorization(q).catch(e => showActionMessage(e.message, true)));
    if (["login_required", "account_changed"].includes(problem)) {
      const link = element("a", "button button-quiet button-small", "去登录");
      link.href = q.origin;
      link.target = "_blank";
      link.rel = "noopener noreferrer";
      actions.append(link);
    }
    if (problem === "upgrade" || problem === "extension") button("安装说明", () => window.relaygaugeOpenRelayImportPanel?.());
    if (problem !== "token") button(running ? "核价中…" : "核查报价", () => window.relaygaugeSyncQuote(station.id));
    return { needsAction: problem || q.deviation || q.overdue, changed: q.reason !== "sync" && q.changed };
  };

  async function capability() {
    try { extension = await window.relaygaugeQuoteCapability() ? "" : "upgrade"; }
    catch { extension = "extension"; }
  }

  async function refresh(rows) {
    const previous = statuses;
    for (const q of rows) {
      const prior = previous.get(q.station_id);
      if (q.failure === "missing_quote" && prior?.connection_id === q.connection_id &&
          prior.cooldown_ms === q.cooldown_ms) q.missing = prior.missing;
    }
    statuses = new Map(rows.map(q => [q.station_id, q]));
    const updated = rows.some(q => previous.has(q.station_id) && previous.get(q.station_id).checked_ms !== q.checked_ms);
    renderStationList();
    if (updated) {
      invalidateGroupRankings();
      await loadState();
      if (workspaceDataPage === "groups") await loadGroupRankings();
    } else if (workspaceDataPage === "groups" && rankingGroups) renderHistory();
  }

  // Refresh the transport and any cleared failures without scheduling a new check.
  window.relaygaugeRefreshQuoteStatus = async () => {
    try { await refresh(await request(path + "status")); }
    catch { /* The next regular tick will refresh it. */ }
  };

  async function run(q, manual) {
    if (busy.has(q.station_id)) return;
    if (!q.personal && extension) {
      if (manual) showActionMessage(failures[extension], true);
      return;
    }
    busy.add(q.station_id);
    if (manual) renderStationList();
    try {
      const payload = { connection_id: q.connection_id };
      if (manual) payload.station_id = q.station_id;
      let result = await request(path + (q.personal ? "check" : "browser/claim"), payload);
      if (result.task) {
        const { task } = result;
        let response;
        try {
          response = await window.relaygaugeReadQuotes(task);
        } catch (error) {
          response = { failure: error.code === "site_rate_limited" ? "rate_limited" : error.code || "unavailable",
            retry_until: error.retry_until || 0 };
        }
        result = await request(path + "browser/finish", { connection_id: task.connection_id, task_id: task.task_id, ...response });
      }
      if (result.failure === "missing_quote") {
        // Keep details only for this check. Other workspaces may refresh the same station.
        const current = status(q.station_id);
        if (current && current.connection_id === q.connection_id) {
          current.missing = result.missing;
          current.cooldown_ms = result.cooldown_ms;
        }
      }
      if (result.failure === "token") void readRelaySync();
      if (manual) {
        const message = result.failure ? failureMessage(result.failure, result) : result.verified
          ? `已核查 ${result.verified} 个分组，${result.changed} 个报价变化。` : "站点正在同步或核价任务已满，请稍后重试。";
        showActionMessage(message, Boolean(result.failure || !result.verified));
      }
    } finally {
      busy.delete(q.station_id);
    }
  }

  window.relaygaugeSyncQuote = async id => {
    try {
      const rows = await request(path + "status");
      const q = rows.find(row => row.station_id === id);
      if (!q) return showActionMessage("此站点暂不支持独立核价。", true);
      if (!q.personal) await capability();
      await refresh(rows);
      await run(q, true);
      await refresh(await request(path + "status"));
    } catch (error) { showActionMessage(error.message, true); }
  };

  async function tick() {
    if (!started || checking || navigator.onLine === false) return;
    checking = true;
    try {
      const rows = await request(path + "check", {});
      if (rows.some(q => !q.personal)) await capability();
      await refresh(rows);
      const queue = rows.filter(q => q.ready && (q.personal || !extension));
      if (!queue.length) return;
      const worker = async () => {
        while (queue.length && navigator.onLine !== false) {
          await run(queue.shift(), false).catch(() => {});
        }
      };
      await Promise.all([worker(), worker()]);
      await refresh(await request(path + "status"));
    } catch {
      // A disconnected workspace retries on the next online event or minute.
    } finally { checking = false; }
  }

  window.relaygaugeQuotesStart = () => {
    if (started) return;
    started = true;
    window.setInterval(tick, 60000);
    window.addEventListener("online", tick);
    window.addEventListener("pageshow", tick);
    document.addEventListener("visibilitychange", () => { if (!document.hidden) void tick(); });
    void tick();
  };
  if (hasLoaded) window.relaygaugeQuotesStart();
})();
