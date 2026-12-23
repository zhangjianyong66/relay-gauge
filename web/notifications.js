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
  let items = [];
  let latest;
  let unread;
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

  async function openItem(item) {
    closePanel();
    bell.focus({ preventScroll: true });
    if (!item.read) void markRead(item.id);
    const run = item.run;
    if (run.status === "success") {
      openPreview(run);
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
    button.dataset.status = run.status;
    button.dataset.unread = String(!item.read);
    const details = [dateLabel(item.created_ms)];
    if (Number.isFinite(item.duration_ms)) details.push("耗时 " + durationLabel(item.duration_ms));
    if (run.error) details.push(run.error);
    button.append(element("strong", "", titles[run.status]),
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
      const path = append ? endpoint + "?before=" + items.at(-1).id : endpoint;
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
      readAll.disabled = !items.length || !unread;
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
      if (summary.latest_id !== latest || summary.unread !== unread) refreshNeeded = true;
      unread = summary.unread;
      count.hidden = !unread;
      count.textContent = unread > 99 ? "99+" : String(unread);
      bell.setAttribute("aria-label", unread ? "站内通知，" + unread + " 条未读" : "站内通知");
      readAll.disabled = !items.length || !unread;
      // The first successful poll establishes a baseline without replaying history.
      if (latest === undefined) latest = summary.latest_id;
      while (latest < summary.latest_id && document.visibilityState !== "hidden") {
        const page = await request(endpoint + "?after=" + latest);
        for (const item of page.items) {
          latest = item.id;
          if (!item.read && panel.hidden) toast(item);
        }
        if (!page.more) break;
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
  readAll.addEventListener("click", () => void markRead(items[0].id, true));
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
  void poll();
}
