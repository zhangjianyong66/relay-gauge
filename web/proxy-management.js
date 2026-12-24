"use strict";
const proxyUI = (() => {
  function formatProxyTimestamp(value) {
    if (!value) return "—";
    const parts = Object.fromEntries(
      new Intl.DateTimeFormat("en-GB", {
        timeZone: "Asia/Shanghai",
        year: "numeric",
        month: "2-digit",
        day: "2-digit",
        hour: "2-digit",
        minute: "2-digit",
        second: "2-digit",
        hourCycle: "h23",
      })
        .formatToParts(new Date(value))
        .map((part) => [part.type, part.value]),
    );
    return `${parts.year}/${parts.month}/${parts.day} ${parts.hour}:${parts.minute}:${parts.second}`;
  }

  const el = element;
  const state = { nodes: [], subscriptions: [], bindings: [] };
  const selected = new Set();
  let tab = "nodes",
    page = 1,
    size = 20,
    sort = "latency",
    direction = 1,
    job,
    busy = false,
    expiry,
    active = false;
  const resetFilters = () => ({ search: "", source: "", protocol: "", status: "" });
  let filters = resetFilters();
  const sizes = [10, 20, 50, 100, 200];
  try {
    const value = Number(localStorage.getItem("relay-page-size:proxies"));
    if (sizes.includes(value)) size = value;
  } catch {}
  function button(label, action, style = "button button-outline button-small", disabled = false) {
    const b = el("button", style, label);
    b.type = "button";
    b.disabled = disabled;
    b.onclick = action;
    return b;
  }
  const primary = "button button-primary button-small",
    link = "px-link";
  function row(...items) {
    const r = el("div", "px-row");
    r.append(...items);
    return r;
  }
  function choice(label, options, value, onChange) {
    const s = el("select", "input");
    s.setAttribute("aria-label", label);
    for (const [key, text] of options) s.append(new Option(text, key));
    s.value = String(value);
    s.onchange = () => onChange(s.value);
    return s;
  }
  function field(label, control) {
    const l = el("label", "px-field", label);
    l.append(control);
    return l;
  }
  function input(label, value = "", type = "text") {
    const i = el("input", "input");
    i.type = type;
    i.placeholder = label;
    i.setAttribute("aria-label", label);
    i.autocomplete = "off";
    i.value = value;
    return i;
  }
  function dialog(title, drawer = false) {
    const d = el("dialog", "modal px-dialog" + (drawer ? " px-detail" : ""));
    d.setAttribute("aria-label", title);
    const close = button("关闭", () => d.close());
    d.append(row(el("h2", "", title), close));
    d.addEventListener("close", () => d.remove(), { once: true });
    document.body.append(d);
    d.showModal();
    return d;
  }
  function message(text = "", error = false) {
    const m = byId("proxy-management-message");
    m.textContent = text;
    m.hidden = !text;
    m.classList.toggle("is-error", error);
  }
  function protocol(n) {
    if (n.source === "external") return "外部 HTTP";
    if (n.type !== "vless") return n.type.toUpperCase() + (n.tls ? " TLS" : "");
    return n.unencrypted ? "VLESS · TCP" : n.security === "reality" ? "VLESS · REALITY" : "VLESS · WS+TLS";
  }
  function source(n) {
    const sub = state.subscriptions.find((s) => s.id === n.subscription_id);
    return sub ? sub.name + " #" + sub.id : "外部端点";
  }
  const name = (n) => n.name || n.server;
  const address = (n) => n.server + ":" + n.port;
  const riskKey = (n) => "relaygauge:vless-tcp-confirmed:" + n.id;
  function confirmRisk(nodes) {
    const risks = nodes.filter((n) => {
      if (!n.unencrypted) return false;
      try {
        return localStorage.getItem(riskKey(n)) !== "yes";
      } catch {
        return true;
      }
    });
    if (!risks.length) return true;
    if (
      !window.confirm(
        `以下 ${risks.length} 个节点使用未加密的 VLESS TCP，代理链路可能暴露身份信息和目标地址。确认使用？\n${risks.map((n) => name(n) + " · " + address(n)).join("\n")}`,
      )
    )
      return false;
    for (const n of risks)
      try {
        localStorage.setItem(riskKey(n), "yes");
      } catch {}
    return true;
  }
  const expired = (r) => Boolean(r && (r.expired || Date.now() - Date.parse(r.tested_at) >= 300000));
  const valid = (r) => r?.successes > 0 && !expired(r);
  function scheduleExpiry(results, refresh) {
    const times = results
      .filter(Boolean)
      .map((r) => Date.parse(r.tested_at) + 300000 - Date.now())
      .filter((t) => t > 0);
    if (times.length) return setTimeout(refresh, Math.min(...times) + 10);
  }
  function metric(r, kind) {
    if (!r) return "未测试";
    let value = r.error || "失败";
    if (r.successes)
      value = kind === "download" ? (r.bytes_per_second / 1e6).toFixed(2) + " MB/s" : r.median_ms + " ms";
    return value + (expired(r) ? " · 已过期" : "");
  }
  function filtered() {
    const q = filters.search.toLowerCase().trim();
    return state.nodes.filter((n) => {
      if (q && ![name(n), address(n)].join(" ").toLowerCase().includes(q)) return false;
      if (filters.source && filters.source !== String(n.subscription_id ?? "external")) return false;
      if (filters.protocol && filters.protocol !== protocol(n)) return false;
      switch (filters.status) {
        case "ok":
          return valid(n.latency);
        case "failed":
          return [n.latency, n.download].some((r) => r && !r.successes && !expired(r));
        case "untested":
          return !n.latency && !n.download;
        case "expired":
          return expired(n.latency) || expired(n.download);
        case "risk":
          return n.unencrypted;
        case "unavailable":
          return !n.available;
        default:
          return true;
      }
    });
  }
  function compare(a, b, key, dir) {
    const compareName = (left, right, direction = 1) =>
      direction * name(left).localeCompare(name(right), "zh-CN", { numeric: true });
    if (key === "name") return compareName(a, b, dir);
    const score = (n) => {
      const r = key === "download" ? n.download : n.latency;
      if (!r || !n.available) return null;
      if (key === "ratio") return r.successes / r.samples;
      if (!r.successes) return null;
      return key === "download" ? r.bytes_per_second : r.median_ms;
    };
    const x = score(a),
      y = score(b);
    if (x == null || y == null) {
      if (x == null && y == null) return compareName(a, b);
      return x == null ? 1 : -1;
    }
    return dir * (x - y) || compareName(a, b);
  }
  function setData(data) {
    Object.assign(state, data);
    for (const id of selected) if (!state.nodes.some((n) => n.id === id && n.available)) selected.delete(id);
    if (
      filters.source &&
      filters.source !== "external" &&
      !state.subscriptions.some((s) => String(s.id) === filters.source)
    )
      filters.source = "";
    if (filters.protocol && !state.nodes.some((n) => protocol(n) === filters.protocol)) filters.protocol = "";
  }
  async function open() {
    active = true;
    if (job || busy) return;
    busy = true;
    message("正在读取代理列表…");
    try {
      setData(await request("/api/proxy-management"));
      message();
    } catch (e) {
      message(e.message, true);
    } finally {
      busy = false;
      render();
    }
  }
  function leave() {
    active = false;
    clearTimeout(expiry);
    job?.controller.abort();
  }
  function stats() {
    const available = state.nodes.filter((n) => n.available);
    const reached = available.filter((n) => valid(n.latency));
    const downloaded = available.filter((n) => valid(n.download));
    const cards = [
      ["全部节点", state.nodes.length, "M5 5h4v4H5z M15 5h4v4h-4z M5 15h4v4H5z M15 15h4v4h-4z"],
      ["测试可达", reached.length, "M2 12h5l3-8 4 16 3-8h5"],
      [
        "最低延迟",
        reached.length ? Math.min(...reached.map((n) => n.latency.median_ms)) + " ms" : "—",
        "M9 2h6 M12 6a8 8 0 1 0 .01 0 M12 14l3-4",
      ],
      [
        "最高下载",
        downloaded.length
          ? (Math.max(...downloaded.map((n) => n.download.bytes_per_second)) / 1e6).toFixed(2) + " MB/s"
          : "—",
        "M12 3v12m-5-5 5 5 5-5M4 15v5h16v-5",
      ],
    ];
    byId("proxy-stats").replaceChildren(
      ...cards.map(([title, value, path]) => {
        const card = el("div", "px-stat");
        const icon = el("span", "px-icon");
        icon.innerHTML = `<svg aria-hidden="true" viewBox="0 0 24 24"><path d="${path}"/></svg>`;
        card.append(icon, el("span", "", title), el("strong", "", value));
        return card;
      }),
    );
  }
  function render() {
    if (!active) return;
    stats();
    const panel = byId("proxy-panel");
    byId("proxy-add").disabled = byId("proxy-management-refresh").disabled = Boolean(job || busy);
    const errors = state.subscriptions.filter((s) => s.status === "error").length;
    const tabs = row(
      ...[
        ["nodes", "代理节点  " + state.nodes.length],
        ["subs", "订阅管理  " + state.subscriptions.length],
      ].map(([key, label]) => {
        const b = button(
          label,
          () => {
            tab = key;
            message();
            render();
          },
          "px-tab",
          !!job || busy,
        );
        b.setAttribute("aria-pressed", tab === key);
        if (key === "subs" && errors) b.append(el("span", "px-bad", errors + " 异常"));
        return b;
      }),
    );
    tabs.classList.add("px-tabs");
    panel.replaceChildren(tabs);
    if (tab === "subs") {
      subscriptions(panel);
      return;
    }
    const search = input("搜索节点名称或地址", filters.search, "search");
    search.oninput = () => {
      filters.search = search.value;
      page = 1;
      list();
    };
    const filter = (key, title, options) =>
      choice(title, [["", title], ...options], filters[key], (value) => {
        filters[key] = value;
        page = 1;
        list();
      });
    const tools = row(
      search,
      filter("source", "全部来源", [
        ["external", "外部端点"],
        ...state.subscriptions.map((s) => [s.id, s.name + " #" + s.id]),
      ]),
      filter(
        "protocol",
        "全部协议",
        [...new Set(state.nodes.map(protocol))].map((p) => [p, p]),
      ),
      filter("status", "全部状态", [
        ["ok", "延迟可达"],
        ["failed", "测试失败"],
        ["untested", "未测试"],
        ["expired", "已过期"],
        ["risk", "未加密"],
        ["unavailable", "不可用"],
      ]),
      button(
        "重置",
        () => {
          filters = resetFilters();
          page = 1;
          render();
        },
        link,
      ),
    );
    tools.classList.add("px-tools");
    for (const child of tools.children) child.disabled = Boolean(job || busy);
    const batch = el("div", "px-batch"),
      content = el("div");
    batch.id = "proxy-batch";
    content.id = "proxy-nodes";
    panel.append(tools, batch, content);
    list();
  }
  function toggle(nodes, checked) {
    for (const n of nodes)
      if (n.available) {
        if (checked) selected.add(n.id);
        else selected.delete(n.id);
      }
  }
  function checkbox(label, items, change) {
    const c = input(label, "", "checkbox");
    const eligible = items.filter((n) => n.available);
    const count = eligible.filter((n) => selected.has(n.id)).length;
    c.className = "px-check";
    c.disabled = !eligible.length || !!job || busy;
    c.checked = count > 0 && count === eligible.length;
    c.indeterminate = count > 0 && !c.checked;
    c.onchange = () => {
      toggle(eligible, c.checked);
      change();
    };
    return c;
  }
  function list() {
    const nodes = job ? job.order : filtered().sort((a, b) => compare(a, b, sort, direction));
    const pages = Math.max(1, Math.ceil(nodes.length / size));
    page = Math.min(page, pages);
    const slice = nodes.slice((page - 1) * size, page * size);
    const content = byId("proxy-nodes");
    const locked = Boolean(job || busy);
    const table = el("table", "px-table");
    const head = table.createTHead().insertRow();
    const all = checkbox("选择当前页", slice, list);
    const selectCol = el("th");
    selectCol.append(all);
    head.append(selectCol);
    for (const [label, key] of [
      ["节点名称", "name"],
      ["协议"],
      ["延迟", "latency"],
      ["连通率", "ratio"],
      ["下载速度", "download"],
      ["操作"],
    ]) {
      const th = el("th");
      if (key) {
        th.setAttribute("aria-sort", sort === key ? (direction === 1 ? "ascending" : "descending") : "none");
        th.append(
          button(
            label + (sort === key ? (direction === 1 ? " ↑" : " ↓") : " ↕"),
            () => {
              direction = sort === key ? -direction : ["download", "ratio"].includes(key) ? -1 : 1;
              sort = key;
              page = 1;
              list();
            },
            link,
            locked,
          ),
        );
      } else th.textContent = label;
      head.append(th);
    }
    const body = table.createTBody();
    for (const n of slice) {
      const tr = body.insertRow();
      tr.dataset.node = n.id;
      const cell = (label, ...children) => {
        const td = tr.insertCell();
        td.dataset.label = label;
        td.append(...children);
        return td;
      };
      const check = checkbox("选择 " + name(n), [n], () => {
        list();
        content.querySelectorAll(".px-check")[slice.indexOf(n) + 1].focus({ preventScroll: true });
      });
      cell("", check);
      cell(
        "",
        button(name(n), () => detail(n), link),
        el("small", "", source(n) + " · " + address(n)),
      );
      const type = cell("协议", protocol(n));
      if (n.security === "reality") type.append(el("small", "", "Vision"));
      if (n.unencrypted) type.append(el("small", "px-warn", "未加密"));
      if (!n.available) type.append(el("small", "px-bad", "不可用"));
      cell("延迟");
      cell("连通率");
      cell("下载速度");
      cell(
        "",
        row(
          button("延迟", () => start("latency", [n]), link, locked || !n.available),
          button("下载", () => start("download", [n]), link, locked || !n.available),
        ),
      );
      updateRow(tr, n);
    }
    content.replaceChildren(table);
    if (!slice.length)
      content.append(
        el(
          "p",
          "px-empty",
          state.nodes.length ? "没有匹配的节点，请调整筛选条件。" : "暂无节点，添加订阅或外部 HTTP 代理即可开始。",
        ),
      );
    else content.append(pager(nodes.length, pages));
    batch(nodes);
    clearTimeout(expiry);
    if (!job)
      expiry = scheduleExpiry(
        state.nodes.flatMap((n) => [n.latency, n.download]),
        () => {
          stats();
          list();
        },
      );
  }
  function updateRow(tr, n) {
    tr.classList.toggle("px-picked", selected.has(n.id));
    for (const [k, index] of [
      ["latency", 3],
      ["download", 5],
    ]) {
      const r = n[k],
        td = tr.cells[index];
      td.textContent = job?.kind === k && job.pending.has(n.id) ? job.pending.get(n.id) : metric(r, k);
      td.className =
        !r || expired(r)
          ? "px-muted"
          : !r.successes
            ? "px-bad"
            : k === "latency" && r.median_ms > 800
              ? "px-warn"
              : "px-good";
    }
    tr.cells[4].textContent = n.latency ? n.latency.successes + "/" + n.latency.samples : "—";
  }
  function pager(total, pages) {
    const go = (value) => {
      page = Math.min(pages, Math.max(1, value));
      list();
      byId("proxy-panel").scrollIntoView({ block: "start" });
    };
    const jump = input("跳转页码", "", "number");
    jump.min = 1;
    jump.onkeydown = (e) => {
      if (e.key === "Enter" && jump.reportValidity() && jump.value) go(Number(jump.value));
    };
    const controls = row(
      el("span", "", "共 " + total + " 个节点"),
      choice(
        "每页条数",
        sizes.map((s) => [s, "每页 " + s + " 条"]),
        size,
        (v) => {
          size = Number(v);
          try {
            localStorage.setItem("relay-page-size:proxies", v);
          } catch {}
          go(1);
        },
      ),
    );
    if (pages >= 3) controls.append(button("首页", () => go(1), link, page === 1));
    controls.append(
      button("上一页", () => go(page - 1), link, page === 1),
      el("span", "", page + " / " + pages),
      button("下一页", () => go(page + 1), link, page === pages),
    );
    if (pages >= 3)
      controls.append(
        button("尾页", () => go(pages), link, page === pages),
        jump,
      );
    controls.classList.add("px-pager");
    return controls;
  }
  function batch(nodes) {
    const bar = byId("proxy-batch");
    if (job) {
      const progress = el("progress");
      progress.max = job.total;
      progress.value = job.done;
      const label = job.kind === "download" ? "下载" : "延迟";
      const pending = [...job.pending.values()].filter((v) => v === "排队中").length;
      const status = el(
        "span",
        "",
        `${label}测试 · 已完成 ${job.done}/${job.total} · 失败 ${job.failed} · 测试中 ${job.pending.size - pending} · 排队中 ${pending}`,
      );
      status.setAttribute("role", "status");
      bar.replaceChildren(
        row(
          status,
          progress,
          button("停止测试", () => job.controller.abort()),
        ),
      );
      return;
    }
    const targets = () => state.nodes.filter((n) => selected.has(n.id));
    const count = nodes.filter((n) => n.available).length;
    bar.replaceChildren(
      row(
        el("strong", "", "已选 " + selected.size + " 项"),
        button(
          "选择全部筛选结果 (" + count + ")",
          () => {
            toggle(nodes, true);
            list();
          },
          link,
          !count || busy,
        ),
        button(
          "清空选择",
          () => {
            selected.clear();
            list();
          },
          link,
          !selected.size || busy,
        ),
      ),
      row(
        button("延迟测试", () => start("latency", targets()), primary, !selected.size || busy),
        button("下载测试", () => start("download", targets()), undefined, !selected.size || busy),
      ),
    );
  }
  async function queue(items, concurrency, signal, work) {
    let next = 0;
    async function worker() {
      while (!signal.aborted && next < items.length) await work(items[next++]);
    }
    await Promise.all(Array.from({ length: Math.min(concurrency, items.length) }, worker));
  }
  async function start(kind, items) {
    if (job || busy || !items.length) return;
    const download = kind === "download";
    if (
      download &&
      !window.confirm(
        `确认下载测试？已选择 ${items.length} 个节点，每个最多 5 MiB，预计最多下载 ${items.length * 5} MiB。\n将消耗订阅流量，实际计费可能包含协议开销。`,
      )
    )
      return;
    if (!confirmRisk(items)) return;
    message();
    const controller = new AbortController();
    job = {
      kind,
      order: filtered().sort((a, b) => compare(a, b, sort, direction)),
      controller,
      total: items.length,
      done: 0,
      failed: 0,
      pending: new Map(items.map((n) => [n.id, "排队中"])),
    };
    render();
    const update = (n) => {
      if (!active) return;
      const tr = byId("proxy-nodes").querySelector('tr[data-node="' + n.id + '"]');
      if (tr) updateRow(tr, n);
      batch();
      stats();
    };
    try {
      await queue(items, download ? 1 : 200, controller.signal, async (n) => {
        job.pending.set(n.id, "测试中");
        update(n);
        try {
          n[kind] = await request(
            "/api/proxy/probe/" + kind,
            { proxy_node_id: n.id },
            { signal: controller.signal },
          );
          if (!n[kind].successes) job.failed++;
        } catch (e) {
          if (controller.signal.aborted) return;
          job.failed++;
          job.error = e.message;
        }
        job.done++;
        job.pending.delete(n.id);
        update(n);
      });
      message(
        `${controller.signal.aborted ? "已停止" : "测试完成"} · 完成 ${job.done}/${items.length}，失败 ${job.failed} 项。${job.error || ""}`,
        !!job.failed,
      );
    } finally {
      job = null;
      render();
    }
  }
  function detail(n) {
    const d = dialog("节点详情", true);
    const info = el("div", "px-stack");
    d.append(el("h3", "", name(n)), info);
    let timer;
    function refresh() {
      const bound = state.bindings.filter((b) => b.proxy_node_id === n.id);
      info.replaceChildren();
      for (const [label, text] of [
        ["服务器", address(n)],
        ["协议", protocol(n) + (n.security === "reality" ? " · Vision" : "") + (n.unencrypted ? " · 未加密" : "")],
        ["来源", source(n)],
        ["当前使用站点", bound.map((b) => b.station_name).join("、") || "无"],
        [
          "HTTPS 延迟",
          metric(n.latency, "latency") +
            (n.latency ? ` · ${n.latency.successes}/3 · ${formatProxyTimestamp(n.latency.tested_at)}` : ""),
        ],
        [
          "下载速度",
          metric(n.download, "download") +
            (n.download
              ? `${n.download.successes ? " · " + ((n.download.bytes_per_second * 8) / 1e6).toFixed(2) + " Mbps" : ""} · ${formatProxyTimestamp(n.download.tested_at)}`
              : ""),
        ],
      ]) {
        info.append(el("small", "field-note", label), el("p", "", text));
      }
      timer = scheduleExpiry([n.latency, n.download], refresh);
    }
    refresh();
    d.addEventListener("close", () => clearTimeout(timer));
    d.append(
      el(
        "p",
        "field-note",
        "Cloudflare · 延迟为 3 次独立 HTTPS 请求中成功样本的中位数，下载仅计算响应体传输速度。",
      ),
    );
    if (!job && n.available)
      d.append(
        row(
          ...["latency", "download"].map((k) =>
            button(k === "latency" ? "延迟测试" : "下载测试", () => {
              d.close();
              start(k, [n]);
            }),
          ),
        ),
      );
  }
  function subscriptions(panel) {
    if (!state.subscriptions.length) panel.append(el("p", "px-empty", "暂无订阅，点击「添加代理」导入。"));
    for (const s of state.subscriptions) {
      const item = el("article", "px-sub");
      const text = el("div", "px-stack");
      const failed = s.status === "error";
      const view = () => {
        filters = resetFilters();
        filters.source = String(s.id);
        tab = "nodes";
        page = 1;
        render();
      };
      text.append(
        row(
          el("strong", "", s.name + " #" + s.id),
          el(
            "span",
            failed ? "px-bad" : "px-good",
            failed ? "刷新失败" : s.status === "ready" ? "正常" : "待刷新",
          ),
          button(s.node_count + " 个节点", view, link, busy),
        ),
        el(
          "small",
          "field-note",
          s.url +
            " · " +
            (s.auto_refresh_hours ? "每 " + s.auto_refresh_hours + " 小时刷新" : "自动刷新已关闭") +
            " · 最近刷新 " +
            formatProxyTimestamp(s.last_refresh_at),
        ),
      );
      if (failed) {
        const why = el("details");
        why.append(
          el("summary", "px-bad", s.node_count ? "查看原因 · 已保留上次节点" : "查看失败原因"),
          el("p", "", s.last_error || "请检查订阅地址"),
        );
        text.append(why);
      }
      const change = async (op) => {
        if (busy) return;
        if (op === "delete") {
          const ids = new Set(state.nodes.filter((n) => n.subscription_id === s.id).map((n) => n.id));
          const used = state.bindings.filter((b) => ids.has(b.proxy_node_id));
          if (used.length) {
            message("请先在「模型与接入」改选以下站点的出口：" + used.map((b) => b.station_name).join("、"), true);
            return;
          }
          if (!window.confirm(`确认删除订阅「${s.name} #${s.id}」及其 ${s.node_count} 个节点？此操作无法撤销。`))
            return;
        }
        busy = true;
        render();
        message(op === "delete" ? "正在删除…" : "正在刷新 " + s.name + "…");
        try {
          setData(await request("/api/proxy/subscriptions/" + op, { id: s.id }));
          message(op === "delete" ? "订阅已删除。" : "订阅已刷新。");
        } catch (e) {
          try {
            setData(await request("/api/proxy-management"));
          } catch {}
          message(e.message, true);
        } finally {
          busy = false;
          render();
        }
      };
      item.append(
        text,
        row(
          button(failed ? "重试刷新" : "立即刷新", () => change("refresh"), undefined, busy),
          button("编辑", () => edit(s), link, busy),
          button("删除", () => change("delete"), "px-link px-bad", busy),
        ),
      );
      panel.append(item);
    }
  }
  function edit(sub) {
    const d = dialog(sub ? "编辑订阅" : "添加代理");
    const form = el("form", "px-stack");
    const type = choice(
      "代理来源",
      [
        ["sub", "HTTPS 订阅"],
        ["external", "外部 HTTP 代理"],
      ],
      "sub",
      () => {
        url.value = "";
        layout();
      },
    );
    const title = input("显示名称", sub?.name);
    title.maxLength = 256;
    title.required = true;
    const url = input("地址", "", "url");
    url.required = !sub;
    url.spellcheck = false;
    const period = choice(
      "自动刷新",
      [0, 6, 12, 24, 48, 168].map((h) => [h, h ? "每 " + h + " 小时" : "关闭"]),
      sub?.auto_refresh_hours || 0,
    );
    const error = el("p", "px-bad");
    error.setAttribute("role", "alert");
    const submit = button("", null, primary);
    submit.type = "submit";
    function layout() {
      const external = type.value === "external";
      form.replaceChildren();
      if (!sub) form.append(field("来源", type));
      url.placeholder = external ? "http://127.0.0.1:7890" : sub ? "留空保留已保存的地址" : "https://";
      form.append(
        field("名称", title),
        field(external ? "HTTP 代理地址" : sub ? "替换 HTTPS 订阅地址" : "HTTPS 订阅地址", url),
      );
      form.append(
        el(
          "small",
          "field-note",
          external
            ? "支持无认证的 MM / Mihomo HTTP 代理端口。"
            : "支持 Mihomo YAML（HTTP、SOCKS5）、逐行 URI 和 Base64 列表（含 VLESS）。整份校验通过后更新。",
        ),
      );
      if (!external) form.append(field("自动刷新", period));
      error.textContent = "";
      submit.textContent = external ? "添加端点" : sub ? "保存修改" : "保存并立即刷新";
      form.append(error, submit);
    }
    layout();
    d.append(form);
    title.focus();
    form.onsubmit = async (e) => {
      e.preventDefault();
      if (busy) return;
      const external = type.value === "external";
      const data = { name: title.value.trim(), url: url.value.trim() };
      if (!external) data.auto_refresh_hours = Number(period.value);
      if (sub) data.id = sub.id;
      const ids = new Set(state.subscriptions.map((s) => s.id));
      busy = true;
      d.inert = true;
      submit.textContent = "正在保存…";
      d.oncancel = (e) => e.preventDefault();
      try {
        const path = external ? "endpoints" : sub ? "subscriptions/update" : "subscriptions";
        let view;
        try {
          view = await request("/api/proxy/" + path, data);
        } catch (err) {
          if (external || sub || err.status === 400) throw err;
          const fresh = await request("/api/proxy-management");
          if (
            !fresh.subscriptions.some(
              (s) => !ids.has(s.id) && s.name === data.name && s.url === new URL(data.url).origin + "/•••",
            )
          )
            throw err;
          view = fresh;
        }
        setData(view);
        const saved = external
          ? null
          : state.subscriptions.find((s) => (sub ? s.id === sub.id : !ids.has(s.id) && s.name === data.name));
        if (external) {
          filters = resetFilters();
          filters.source = "external";
          page = 1;
        }
        tab = external ? "nodes" : "subs";
        const failed = saved?.status === "error";
        message(
          failed ? "订阅已保存，刷新失败。请查看失败原因并重试，无需重复添加。" : "代理配置已保存。",
          failed,
        );
        d.close();
        render();
      } catch (err) {
        layout();
        error.textContent = err.message;
      } finally {
        busy = false;
        d.inert = false;
        d.oncancel = null;
        render();
      }
    };
  }
  byId("proxy-add").addEventListener("click", () => edit());
  byId("proxy-management-refresh").addEventListener("click", () => void open());

  return { open, leave, confirmRisk, protocol, metric, compare };
})();
