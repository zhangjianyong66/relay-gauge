"use strict";

const allow = document.getElementById("allow");
const cancel = document.getElementById("cancel");
const status = document.getElementById("status");
const origin = document.getElementById("origin");
const recovery = location.hash.startsWith("#recovery:");
const workspaceTabID = Number(location.hash.slice(recovery ? "#recovery:".length : 1));
let permission;

if (recovery) allow.textContent = "授权访问";

function send(action) {
  return chrome.runtime.sendMessage({
    type: "modelcheck-site-authorization",
    action,
    workspace_tab_id: workspaceTabID,
    recovery,
  });
}

function failed(response) {
  if (response?.code === "session_expired") {
    status.textContent = recovery ? "授权会话已过期。请回到工作台重新点击「去授权」。" :
      "工作台会话已过期。请回到工作台重新连接。";
    return;
  }
  status.textContent = "授权暂未完成。请重试。";
  allow.disabled = !permission;
}

function showAuthorizationComplete() {
  status.textContent = "已授权访问。请回到工作台点击「立即更新」。";
  allow.hidden = true;
  cancel.textContent = "关闭";
}

send("inspect").then(response => {
  if (!response?.ok) {
    failed(response);
    return;
  }
  permission = response.permission;
  origin.textContent = response.origin;
  origin.hidden = false;
  if (response.authorized) {
    showAuthorizationComplete();
    return;
  }
  status.textContent = recovery ? "允许扩展访问此站点后，请回到工作台点击「立即更新」。" :
    "允许扩展访问此站点后，请在官网完成登录。";
  allow.disabled = false;
}).catch(() => failed());

allow.addEventListener("click", () => {
  if (!permission || allow.disabled) return;
  allow.disabled = true;
  chrome.permissions.request({ origins: [permission] }).then(async granted => {
    if (!granted) {
      status.textContent = "未授予访问权限。你可以重试或取消。";
      allow.disabled = false;
      return;
    }
    const response = await send("allow");
    if (!response?.ok) failed(response);
    else if (recovery) showAuthorizationComplete();
  }).catch(() => failed());
});

cancel.addEventListener("click", async () => {
  const tab = await chrome.tabs.getCurrent();
  if (Number.isInteger(tab?.id)) await chrome.tabs.remove(tab.id);
});
