"use strict";

(() => {
  const extension = "edeohaoiifolceckohblbpaacjehfjaa";
  let refresh;

  async function send(action, cursor) {
    try {
      return await chrome.runtime.sendMessage(extension, { type: "relaygauge-desktop", action, cursor });
    } catch {
      return null;
    }
  }

  function attach(form) {
    const row = element("div", "modal-actions");
    const note = element("span", "field-note");
    note.setAttribute("role", "status");
    const authorize = element("button", "button button-outline button-small", "授权此浏览器");
    authorize.hidden = true;
    authorize.type = "button";
    row.append(note, authorize);
    form.append(row);
    refresh = async () => {
      const result = await send("status");
      authorize.hidden = !result?.ok;
      if (!result?.ok) {
        const link = element("a", "", "下载浏览器扩展");
        link.href = "/browser-extension.zip";
        note.replaceChildren(link, "，安装或更新至 1.13.0 后重新加载。");
        return;
      }
      note.textContent = result.granted ? "此浏览器已授权，登录有效时后台接收。" : "此浏览器尚未授权。";
      authorize.textContent = result.granted ? "取消此浏览器授权" : "授权此浏览器";
      authorize.onclick = async () => {
        const response = await send(result.granted ? "revoke" : "authorize");
        if (!response?.ok) note.textContent = "操作失败，请检查扩展后重试。";
        else if (result.granted) await refresh();
        else note.textContent = "请在扩展授权页确认。";
      };
    };
    void refresh();
  }

  window.addEventListener("focus", () => {
    if (byId("notification-settings-dialog").open) void refresh?.();
  });
  window.relaygaugeDesktop = {
    attach,
    seen(cursor) {
      if (document.hasFocus()) void send("seen", cursor);
    },
  };
})();
