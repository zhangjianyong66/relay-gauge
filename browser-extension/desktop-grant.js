"use strict";

const allow = document.getElementById("allow");
const status = document.getElementById("status");
document.getElementById("workspace").textContent = decodeURIComponent(location.hash.slice(1));
document.getElementById("close").addEventListener("click", () => window.close());
allow.addEventListener("click", async () => {
  allow.disabled = true;
  try {
    if (!await chrome.permissions.request({ permissions: ["notifications"] })) {
      status.textContent = "未授予通知权限。可重试或关闭。";
      return;
    }
    const result = await chrome.runtime.sendMessage({ type: "relaygauge-desktop", action: "grant" });
    if (!result?.ok) throw new Error();
    status.textContent = "已授权。请确认工作台已启用并保存浏览器订阅。";
    allow.hidden = true;
  } catch {
    status.textContent = "授权未完成，请检查通知权限和工作台登录后重试。";
  } finally {
    allow.disabled = false;
  }
});
