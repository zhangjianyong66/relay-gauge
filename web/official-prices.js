"use strict";

function createOfficialPrices() {
  const root = byId("official-prices");
  const message = byId("official-prices-message");
  const syncButton = byId("official-prices-sync");
  const proxyButton = byId("official-prices-proxy");
  const dialog = byId("official-price-dialog");
  const dialogContent = byId("official-price-dialog-content");
  const dialogTitle = byId("official-price-dialog-title");
  const sourceURL = "https://developers.openai.com/api/docs/pricing";
  const labels = { active: "已启用", pending: "待确认", missing: "缺少价格", absent: "本次未查到", rejected: "已保留原价" };
  const events = { seed: "导入原有价格", enabled: "首次自动收录", pending: "发现价格变更", confirmed: "确认启用", rejected: "保留原价", superseded: "报价已更新" };
  let data;
  let active = false;
  let timer;
  let reading = false;
  let writing = false;
  let search = "";
  let status = "";
  let dialogRead = 0;
  let updateProxyActions;

  function button(text, action, primary = false) {
    const node = element("button", primary ? "button button-primary button-small" : "button button-outline button-small", text);
    node.type = "button";
    node.addEventListener("click", action);
    return node;
  }

  function timestamp(value) {
    const date = new Date(value);
    return value && Number.isFinite(date.getTime()) ? dateFormat.format(date) : "—";
  }

  function money(value) {
    return value === "" || value == null ? "—" : `$${value}`;
  }

  function showMessage(text, isError = false) {
    message.textContent = text;
    message.hidden = !text;
    message.className = `action-message${isError ? " is-error" : ""}`;
  }

  function fields(entries) {
    const list = element("dl", "official-price-fields");
    for (const [name, value] of entries) list.append(element("dt", "", name), element("dd", "", value));
    return list;
  }

  function sourceLink() {
    const link = element("a", "official-price-link", "OpenAI 官方定价");
    link.href = sourceURL;
    link.target = "_blank";
    link.rel = "noopener noreferrer";
    return link;
  }

  function rates(price) {
    if (!price) return element("p", "muted", "尚未收录价格");
    const entries = [["输入", money(price.input)], ["输出", money(price.output)], ["缓存输入", money(price.cached)]];
    if (price.threshold) entries.push(["长上下文阈值", `${Number(price.threshold).toLocaleString("zh-CN")} 输入 Token`],
      ["长上下文输入", money(price.long_input)], ["长上下文输出", money(price.long_output)], ["长上下文缓存输入", money(price.long_cached)]);
    return fields(entries);
  }

  function change(oldValue, newValue) {
    if (oldValue === newValue) return "持平";
    const before = Number(oldValue);
    const after = Number(newValue);
    if (!Number.isFinite(before) || !Number.isFinite(after) || before === 0 || oldValue == null || oldValue === "" || newValue == null || newValue === "") return "—";
    const percent = (after - before) / before * 100;
    return `${percent > 0 ? "+" : ""}${percent.toLocaleString("zh-CN", { maximumFractionDigits: 2 })}%`;
  }

  function comparison(previous, candidate) {
    const table = element("table", "official-price-table");
    const head = element("thead");
    const heading = element("tr");
    for (const text of ["项目", "原价", "新价", "变化"]) {
      const cell = element("th", "", text);
      cell.scope = "col";
      heading.append(cell);
    }
    head.append(heading);
    const body = element("tbody");
    for (const [key, label] of [["input", "输入"], ["output", "输出"], ["cached", "缓存输入"], ["long_input", "长上下文输入"], ["long_output", "长上下文输出"], ["long_cached", "长上下文缓存输入"]]) {
      const row = element("tr");
      for (const text of [label, money(previous?.[key]), money(candidate?.[key]), change(previous?.[key], candidate?.[key])]) row.append(element("td", "", text));
      body.append(row);
    }
    const threshold = element("tr");
    for (const text of ["长上下文阈值", previous?.threshold || "—", candidate?.threshold || "—", previous?.threshold === candidate?.threshold ? "持平" : "规则变更"]) threshold.append(element("td", "", text));
    body.append(threshold);
    table.append(head, body);
    const wrap = element("div", "official-price-scroll");
    wrap.append(table);
    return wrap;
  }

  function beginDialog(title) {
    dialogRead += 1;
    dialogTitle.textContent = title;
    dialogContent.replaceChildren();
    if (!dialog.open) dialog.showModal();
    return dialogRead;
  }

  async function decide(item, approve, feedback, actions) {
    if (writing) return;
    writing = true;
    for (const node of actions.children) node.disabled = true;
    feedback.textContent = "正在保存…";
    try {
      await request(`/api/official-prices/${approve ? "confirm" : "reject"}`, { model: item.model, candidate_id: item.candidate_id });
      dialog.close();
      showMessage(approve ? `${item.model} 新价已启用，正在补算仍缺价的请求。` : `${item.model} 继续使用原价。`);
      await refresh();
    } catch (error) {
      feedback.textContent = error.message;
      if (error.status === 409) await refresh();
    } finally {
      writing = false;
      for (const node of actions.children) node.disabled = false;
    }
  }

  function review(item) {
    beginDialog(`${item.model} · 确认价格变更`);
    const note = element("p", "field-note", "单位为美元 / 百万 Token。确认后新请求采用新价，并补算仍然缺价的请求。");
    const feedback = element("p", "action-message");
    feedback.setAttribute("role", "status");
    const actions = element("div", "official-price-actions");
    actions.append(button("保留原价", () => void decide(item, false, feedback, actions)),
      button("确认启用新价", () => void decide(item, true, feedback, actions), true));
    dialogContent.append(note, comparison(item.active, item.candidate), sourceLink(), feedback, actions);
  }

  async function history(item) {
    const visit = beginDialog(`${item.model} · 价格详情与历史`);
    const info = fields([["首次收录", timestamp(item.first_at)], ["最近核查", timestamp(item.checked_at)],
      ["当前生效", timestamp(item.enabled_at)], ["价格版本", item.version || "—"], ["已补算请求", String(item.backfilled || 0)]]);
    dialogContent.append(element("p", "field-note", "美元 / 百万 Token"), rates(item.active), info, sourceLink(), element("h3", "official-price-history-title", "变更历史"));
    const list = element("div", "official-price-history", "正在读取…");
    dialogContent.append(list);
    try {
      const result = await request(`/api/official-prices/history?${new URLSearchParams({ model: item.model })}`);
      if (visit !== dialogRead || !dialog.open) return;
      list.replaceChildren();
      if (!result.history?.length) list.append(element("p", "muted", "暂无变更记录"));
      for (const entry of result.history || []) {
        const row = element("section", "official-price-history-entry");
        row.append(element("h4", "", events[entry.event] || entry.event), element("p", "field-note", `${timestamp(entry.at)} · ${entry.version || "—"} · 补算 ${entry.backfilled || 0} 笔`));
        row.append(entry.previous ? comparison(entry.previous, entry.price) : rates(entry.price));
        list.append(row);
      }
    } catch (error) {
      if (visit === dialogRead && dialog.open) list.textContent = error.message;
    }
  }

  const summary = element("div", "official-price-summary");
  const timing = element("div", "official-price-timing");
  const toolbar = element("div", "official-price-toolbar");
  const searchInput = element("input", "input");
  searchInput.type = "search";
  searchInput.placeholder = "搜索模型";
  searchInput.setAttribute("aria-label", "搜索模型");
  const statusSelect = element("select", "input");
  statusSelect.setAttribute("aria-label", "价格状态");
  for (const [value, text] of [["", "全部状态"], ...Object.entries(labels)]) {
    const option = element("option", "", text);
    option.value = value;
    statusSelect.append(option);
  }
  const refreshButton = button("刷新列表", () => void refresh());
  toolbar.append(searchInput, statusSelect, refreshButton);
  const list = element("div", "official-price-list");
  root.replaceChildren(summary, timing, toolbar, list);

  // The pricing feed has no release dates. Compare GPT generations numerically.
  function newestModelFirst(a, b) {
    const version = /^gpt-(\d+)(?:\.(\d+))?/i;
    const x = version.exec(a.model);
    const y = version.exec(b.model);
    if (Boolean(x) !== Boolean(y)) return x ? -1 : 1;
    if (x && y) {
      const order = Number(y[1]) - Number(x[1]) || Number(y[2] || 0) - Number(x[2] || 0);
      if (order) return order;
    }
    return (Date.parse(b.first_at) || 0) - (Date.parse(a.first_at) || 0)
      || a.model.localeCompare(b.model, "en", { numeric: true });
  }

  function renderList() {
    list.replaceChildren();
    const items = (data?.prices || []).filter(item => item.model.toLowerCase().includes(search.toLowerCase()) && (!status || item.status === status));
    if (!items.length) {
      list.append(element("p", "official-price-empty muted", data?.prices?.length ? "没有符合条件的模型" : "尚未收录官方价格，可立即核查。"));
      return;
    }
    const table = element("table", "official-price-table");
    const head = element("thead");
    const heading = element("tr");
    for (const text of ["模型", "输入", "输出", "缓存输入", "长上下文输入 / 输出", "状态", "操作"]) {
      const cell = element("th", "", text);
      cell.scope = "col";
      heading.append(cell);
    }
    head.append(heading);
    const body = element("tbody");
    for (const item of items) {
      const row = element("tr");
      const name = element("td");
      name.append(element("strong", "official-price-model", item.model));
      if (item.missing) name.append(element("small", "muted", `${item.missing} 笔请求缺价`));
      row.append(name);
      for (const key of ["input", "output", "cached"]) row.append(element("td", "official-price-number", money(item.active?.[key])));
      const long = element("td", "official-price-number", item.active?.threshold ? `${money(item.active.long_input)} / ${money(item.active.long_output)}` : "—");
      if (item.active?.threshold) long.append(element("small", "muted", `输入 > ${Number(item.active.threshold).toLocaleString("zh-CN")} Token`));
      row.append(long);
      const state = element("td");
      const badge = element("span", "official-price-status", labels[item.status] || item.status);
      badge.dataset.status = item.status;
      state.append(badge);
      row.append(state);
      const actions = element("td");
      const controls = element("div", "official-price-actions");
      if (item.status === "pending" && item.candidate) controls.append(button("核对变更", () => review(item), true));
      controls.append(button("详情与历史", () => void history(item)));
      actions.append(controls);
      row.append(actions);
      body.append(row);
    }
    table.append(head, body);
    list.append(table);
  }

  function manageProxies() {
    dialog.close();
    document.querySelector('[data-page="proxies"]').click();
  }

  async function editProxy() {
    const visit = beginDialog("官方价格 · 代理配置");
    const current = data.proxy;
    const feedback = element("p", "field-note", "正在加载代理节点…");
    feedback.setAttribute("role", "status");
    const actions = element("div", "official-price-actions");
    const options = element("div", "official-price-options");
    const input = element("input", "input");
    input.type = "search";
    input.placeholder = "搜索节点、地址或协议";
    input.setAttribute("aria-label", input.placeholder);
    const selected = element("strong");
    dialogContent.append(element("p", "field-note", `仅用于 ${current.node}（${current.node_id_short}）核查官方价格。代理失败时不会直连。`),
      input, options, selected, feedback, actions);
    let chosen;
    async function save(id, sync) {
      if (writing || (id && !proxyUI.confirmRisk([chosen]))) return;
      writing = true;
      actions.inert = true;
      options.inert = true;
      try {
        await request("/api/official-prices/proxy", { proxy_node_id: id, sync });
        if (visit === dialogRead) dialog.close();
        showMessage(sync ? "代理已保存，已发起核查。" : id ? "核查代理已保存。" : "已解除绑定，当前服务暂停核查。");
        await refresh();
      } catch (error) {
        feedback.className = "official-price-error";
        feedback.textContent = error.message;
      } finally {
        writing = false;
        actions.inert = false;
        options.inert = false;
      }
    }
    actions.append(button("前往代理管理", manageProxies));
    if (current.proxy_node_id) actions.append(button("解除绑定", () => save("", false)));
    try {
      const { nodes } = await request("/api/proxy-management");
      nodes.sort((a, b) => proxyUI.compare(a, b, "latency", 1));
      if (visit !== dialogRead) return;
      chosen = nodes.find(n => n.id === current.proxy_node_id && n.available);
      const apply = button("保存配置", () => save(chosen.id, false));
      const check = button("保存并立即核查", () => save(chosen.id, true), true);
      actions.append(apply, check);
      feedback.textContent = "";
      function draw() {
        options.replaceChildren();
        const query = input.value.trim().toLowerCase();
        for (const n of nodes) {
          const title = [n.name, proxyUI.protocol(n), n.server + ":" + n.port].join(" · ");
          if (!title.toLowerCase().includes(query)) continue;
          const label = element("label");
          const radio = element("input");
          radio.type = "radio";
          radio.name = "price-proxy";
          radio.checked = chosen === n;
          radio.disabled = !n.available;
          radio.addEventListener("change", () => { chosen = n; update(); });
          label.append(radio, element("span", "", title + (n.unencrypted ? " · 未加密" : "")),
            element("small", "muted", n.available ? proxyUI.metric(n.latency, "latency") : "不可用"));
          options.append(label);
        }
        if (!options.children.length) options.append(element("p", "muted", nodes.length ? "没有匹配的节点" : "请先前往代理管理添加节点。"));
      }
      function update() {
        selected.textContent = chosen ? `已选 · ${chosen.name || chosen.server}` : "请选择可用代理";
        apply.disabled = !chosen;
        check.disabled = !chosen || data.running;
      }
      input.addEventListener("input", draw);
      draw();
      updateProxyActions = update;
      update();
    } catch (error) {
      feedback.textContent = error.message;
    }
  }
  proxyButton.addEventListener("click", editProxy);

  function render() {
    const prices = data.prices;
    summary.replaceChildren();
    for (const [label, value] of [["已收录模型", prices.filter(item => item.active).length], ["待确认变更", prices.filter(item => item.status === "pending").length], ["缺价模型", prices.filter(item => item.status === "missing").length]]) {
      const card = element("div", "official-price-stat");
      card.append(element("span", "muted", label), element("strong", "", String(value)));
      summary.append(card);
    }
    timing.replaceChildren(element("span", "", `最近成功核查 ${timestamp(data.last_success)}`), element("span", "", `下次核查 ${timestamp(data.next_at)}`), sourceLink());
    const proxy = data.proxy;
    proxyButton.disabled = !proxy;
    updateProxyActions?.();
    if (proxy) {
      const status = proxy.proxy_node_id ? (proxy.name || "已绑定代理") + (proxy.available ? "" : " · 不可用，请更换") : "未配置代理";
      timing.append(element("p", "", `当前服务 ${proxy.node}（${proxy.node_id_short}） · ${status}`));
      if (!proxy.available) timing.append(element("span", "official-price-error", "当前服务已暂停核查，请配置可用代理。"), button("前往代理管理", manageProxies));
    }
    timing.append(element("span", "field-note", "每日 03:00（北京时间） · 美元 / 百万 Token"));
    if (data.error) timing.append(element("p", "official-price-error", `最近核查失败 · ${data.error}`));
    if (data.backfilling) timing.append(element("p", "field-note", "正在补算历史缺价请求…"));
    syncButton.disabled = Boolean(data.running) || !data.proxy?.available;
    syncButton.textContent = data.running ? "正在核查…" : "立即核查";
    renderList();
  }

  function schedule() {
    clearTimeout(timer);
    if (active) timer = setTimeout(() => void refresh(), data?.running || data?.backfilling ? 2000 : 30000);
  }

  async function refresh() {
    if (reading) return;
    reading = true;
    refreshButton.disabled = true;
    try {
      const result = await request("/api/official-prices");
      if (!Array.isArray(result?.prices)) throw new Error("官方价目表返回的数据无法识别。");
      result.prices.sort(newestModelFirst);
      data = result;
      render();
    } catch (error) {
      showMessage(error.message, true);
    } finally {
      reading = false;
      refreshButton.disabled = false;
      schedule();
    }
  }

  syncButton.addEventListener("click", async () => {
    syncButton.disabled = true;
    try {
      await request("/api/official-prices/sync", {});
      showMessage("已发起官方价格核查。");
      await refresh();
    } catch (error) {
      showMessage(error.message, true);
    } finally {
      syncButton.disabled = Boolean(data?.running) || !data?.proxy?.available;
    }
  });
  searchInput.addEventListener("input", () => { search = searchInput.value.trim(); renderList(); });
  statusSelect.addEventListener("change", () => { status = statusSelect.value; renderList(); });
  byId("official-price-dialog-close").addEventListener("click", () => dialog.close());
  dialog.addEventListener("close", () => { dialogRead += 1; updateProxyActions = undefined; });

  return {
    open() { active = true; return refresh(); },
    leave() { active = false; clearTimeout(timer); dialog.close(); },
  };
}
