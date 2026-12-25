"use strict";

{
  const root = byId("notifications");
  const bell = byId("notification-bell");
  const count = byId("notification-count");
  const panel = byId("notification-panel");
  const list = byId("notification-list");
  const status = byId("notification-status");
  const more = byId("notification-more");
  const readAll = byId("notification-read-all");
  const toasts = byId("notification-toasts");
  const endpoint = "/api/notifications";
  const titles = { success: "鹈鹕测试完成", error: "鹈鹕测试失败", timeout: "鹈鹕测试超时" };
  const reasons = { first: "首次使用", expired: "检测过期", count: "请求量达标", recovery: "恢复检测", manual: "手动检测" };
  const views = ["pending", "exceptions", "all"];
  let view = "pending";
  let items = [];
  let latest;
  let unread;
  let judged;
  let timer;
  let polling = false;
  let pending = false;
  let listVersion = 0;
  let refreshNeeded = true;

  function setStatus(message) {
    status.textContent = message;
    status.hidden = !message;
  }

  function closePanel() {
    panel.hidden = true;
    bell.setAttribute("aria-expanded", "false");
  }

  async function markRead(id, all = false) {
    try {
      if (all) await request(endpoint + "/read-all", { through_id: id });
      else await request(endpoint + "/" + id + "/read", {});
      refreshNeeded = true;
      void poll();
    } catch (error) {
      if (panel.hidden) showActionMessage("通知未能标为已读。" + error.message, true);
      else setStatus("通知未能标为已读。" + error.message);
    }
  }

  async function nextReview() {
    void poll();
    const page = await request(endpoint + "?view=pending");
    return page.items.length ? () => void openItem(page.items[0]) : null;
  }

  async function openLinkedNotification() {
    const match = /^#notification=([1-9]\d*)$/.exec(window.location.hash);
    if (!match) return;
    try {
      const page = await request(endpoint + "?id=" + match[1]);
      if (window.location.hash !== match[0]) return;
      if (!page.items.length) throw new Error("该通知不存在。");
      await openItem(page.items[0]);
      if (window.location.hash === match[0]) window.history.replaceState(null, "", "/");
    } catch (error) {
      showActionMessage("打开通知失败。" + error.message, true);
    }
  }

  async function openItem(item) {
    closePanel();
    bell.focus({ preventScroll: true });
    if (!item.read) void markRead(item.id);
    const run = item.run;
    if (item.event === "quality_paused" || item.event === "recovery_exhausted") {
      openWorkspaceRoute(run.model);
      return;
    }
    if (run.status === "success" && item.result !== "fail") {
      openPreview(run, nextReview);
      return;
    }
    await loadState();
    if (!runs.some(entry => entry.id === run.id)) {
      showActionMessage("暂时无法定位该测试，请刷新工作台后重试。", true);
      return;
    }
    openWorkspaceDetection({ ...run, run_id: run.id }, bell, "原页面");
  }

  function itemButton(item) {
    const run = item.run;
    const button = element("button", "notification-item");
    button.type = "button";
    button.dataset.status = item.result === "fail" ? "error" : run.status;
    button.dataset.unread = String(!item.read);
    const details = [dateLabel(item.created_ms)];
    if (reasons[item.event]) details.push(reasons[item.event]);
    if (item.round === 2) details.push("再次提醒");
    if (Number.isFinite(item.duration_ms)) details.push("耗时 " + durationLabel(item.duration_ms));
    if (run.error) details.push(run.error);
    let title = titles[run.status];
    if (item.event === "quality_paused") title = "因质量暂停转发 · 无过关渠道";
    else if (item.event === "recovery_exhausted") {
      title = "恢复额度耗尽 · " + (item.result === "fail" ? "仍不过关" : titles[run.status]);
      details.push("前往模型与接入处理计划");
    } else if (run.status === "success") {
      title = run.judgment ? (run.judgment === "pass" ? "已过关" : "不过关") : item.pending ? "待评审" : "历史作品 · 未评审";
    }
    button.append(element("strong", "", title),
      element("span", "", runTitle(run) + " · " + run.model),
      element("small", "", details.join(" · ")));
    button.addEventListener("click", () => void openItem(item));
    return button;
  }

  function toast(item) {
    const node = element("div", "notification-toast");
    const button = itemButton(item);
    const close = element("button", "notification-close", "✕");
    close.type = "button";
    close.setAttribute("aria-label", "关闭提醒");
    node.append(button, close);
    node.addEventListener("click", () => node.remove());
    toasts.prepend(node);
    if (toasts.childElementCount > 3) toasts.lastElementChild.remove();
    window.setTimeout(() => node.remove(), 5000);
  }

  async function loadPage(append = false) {
    const version = ++listVersion;
    more.disabled = true;
    if (!items.length) setStatus("正在读取通知…");
    try {
      const path = endpoint + "?view=" + view + (append ? "&before=" + items.at(-1).id : "");
      const page = await request(path);
      if (version !== listVersion) return;
      if (!append) {
        list.replaceChildren();
        items = [];
        refreshNeeded = false;
        panel.scrollTop = 0;
      }
      items.push(...page.items);
      list.append(...page.items.map(itemButton));
      more.hidden = !page.more;
      setStatus(items.length ? "" : "暂无通知");
      readAll.disabled = !unread;
    } catch (error) {
      if (version === listVersion) setStatus("读取通知失败。" + error.message);
    } finally {
      if (version === listVersion) more.disabled = false;
    }
  }

  async function poll() {
    window.clearTimeout(timer);
    if (document.visibilityState === "hidden") return;
    if (polling) {
      pending = true;
      return;
    }
    polling = true;
    try {
      const summary = await request(endpoint + "/summary");
      if (summary.latest_id !== latest) window.relaygaugeDesktop?.seen(summary.latest_id);
      if (summary.latest_id !== latest || summary.unread !== unread || summary.judged !== judged) refreshNeeded = true;
      judged = summary.judged;
      unread = summary.unread;
      count.hidden = !unread;
      count.textContent = unread > 99 ? "99+" : String(unread);
      bell.setAttribute("aria-label", unread ? "站内通知，" + unread + " 条未读" : "站内通知");
      readAll.disabled = !unread;
      // The first successful poll establishes a baseline without replaying history.
      if (latest === undefined) latest = summary.latest_id;
      while (latest < summary.latest_id && document.visibilityState !== "hidden") {
        const page = await request(endpoint + "?after=" + latest + "&view=all");
        for (const item of page.items) {
          latest = item.id;
          if (!item.read && panel.hidden && (item.result !== "success" || item.pending)) toast(item);
        }
        if (!page.more || !page.items.length) {
          latest = Math.max(latest, summary.latest_id);
          break;
        }
      }
      if (!panel.hidden && refreshNeeded) await loadPage();
    } catch {
      // Keep the last known count and list. Retry on the next visible tick.
    } finally {
      polling = false;
      if (document.visibilityState !== "hidden") timer = window.setTimeout(poll, pending ? 0 : 5000);
      pending = false;
    }
  }

  bell.addEventListener("click", () => {
    if (!panel.hidden) return closePanel();
    toasts.replaceChildren();
    panel.hidden = false;
    bell.setAttribute("aria-expanded", "true");
    void loadPage();
  });
  for (const name of views) {
    byId("notification-" + name).addEventListener("click", () => {
      view = name;
      for (const tab of views) byId("notification-" + tab).setAttribute("aria-pressed", String(tab === view));
      items = [];
      list.replaceChildren();
      more.hidden = true;
      void loadPage();
    });
  }
  readAll.addEventListener("click", () => void markRead(latest, true));
  more.addEventListener("click", () => void loadPage(true));
  document.addEventListener("click", event => {
    if (!root.contains(event.target)) closePanel();
  });
  document.addEventListener("keydown", event => {
    if (event.key === "Escape" && !panel.hidden) {
      closePanel();
      bell.focus();
    }
  });
  document.addEventListener("visibilitychange", poll);
  window.addEventListener("hashchange", openLinkedNotification);
  void openLinkedNotification();
  void poll();
}

{
  const endpoint = "/api/notifications/subscriptions";
  const dialog = byId("notification-settings-dialog");
  const message = byId("notification-settings-message");
  const channels = { browser: "浏览器桌面通知", feishu: "飞书通知" };
  const events = {
    first: "首次使用", expired: "检测过期", count: "请求量达标", recovery: "恢复检测",
    auto_failed: "自动任务最终失败或超时", quality_paused: "因质量暂停转发", recovery_exhausted: "恢复额度耗尽",
    manual: "手动检测成功", manual_failed: "手动检测失败或超时",
  };

  function checkbox(name, title, checked) {
    const label = element("label");
    const input = element("input");
    input.type = "checkbox";
    input.value = name;
    input.checked = checked;
    label.append(input, element("span", "", title));
    return label;
  }

  for (const [channel, title] of Object.entries(channels)) {
    const form = byId("notification-" + channel);
    form.addEventListener("submit", async event => {
      event.preventDefault();
      const [enabled, ...choices] = form.querySelectorAll("input");
      const selected = choices.filter(input => input.checked).map(input => input.value);
      const save = form.querySelector("button");
      const status = form.querySelector(".action-message");
      save.disabled = true;
      status.textContent = "正在保存…";
      status.classList.remove("is-error");
      try {
        await request(endpoint, { channel, enabled: enabled.checked, events: selected });
        status.textContent = title + "订阅已保存。";
      } catch (error) {
        status.textContent = error.message;
        status.classList.add("is-error");
      } finally {
        save.disabled = false;
      }
    });
  }

  byId("notification-settings").addEventListener("click", async () => {
    message.hidden = false;
    message.textContent = "正在读取通知设置…";
    for (const channel of Object.keys(channels)) byId("notification-" + channel).replaceChildren();
    dialog.showModal();
    try {
      const settings = await request(endpoint);
      for (const [channel, title] of Object.entries(channels)) {
        const sub = settings[channel];
        const choices = element("div", "notification-events");
        for (const [name, label] of Object.entries(events)) choices.append(checkbox(name, label, sub.events.includes(name)));
        const save = element("button", "button button-outline button-small", "保存" + title);
        save.type = "submit";
        const status = element("span", "action-message");
        status.setAttribute("role", "status");
        const actions = element("div", "modal-actions");
        actions.append(status, save);
        byId("notification-" + channel).replaceChildren(checkbox(channel, "启用" + title, sub.enabled), choices, actions);
        if (channel === "browser") window.relaygaugeDesktop?.attach(byId("notification-browser"));
      }
      message.hidden = true;
    } catch (error) {
      message.textContent = error.message;
    }
  });
}
