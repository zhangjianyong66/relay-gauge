"use strict";

{
  const endpoint = "/api/notifications/feishu";
  const form = byId("feishu-robot");
  const webhook = byId("feishu-webhook");
  const secret = byId("feishu-secret");
  const clear = byId("feishu-clear");
  const message = byId("feishu-message");
  const test = byId("feishu-test");
  const remove = byId("feishu-remove");
  const save = byId("feishu-save");
  let settings;
  let busy = false;

  function resetInputs() {
    webhook.value = "";
    secret.value = "";
    clear.checked = false;
  }

  function updateControls() {
    const locked = busy || !settings;
    webhook.disabled = clear.disabled = save.disabled = locked;
    secret.disabled = locked || clear.checked;
    remove.disabled = locked || !settings.configured;
    test.disabled = remove.disabled || Boolean(webhook.value || secret.value || clear.checked);
    test.title = test.disabled ? "请先保存机器人设置" : "向已保存的机器人发送一条测试消息";
  }

  async function load(path, data, success = "") {
    if (busy) return;
    busy = true;
    updateControls();
    message.classList.remove("is-error");
    message.textContent = path.endsWith("/test") ? "正在测试发送…" : "正在处理…";
    try {
      settings = await request(path, data);
      resetInputs();
      webhook.placeholder = settings.configured ? "已设置 · 留空保留原地址" : "粘贴飞书 Webhook 地址";
      webhook.required = !settings.configured;
      secret.placeholder = settings.signed ? "已设置 · 留空保留原密钥" : "开启签名校验时填写";
      byId("feishu-clear-label").hidden = !settings.signed;
      byId("feishu-origin").textContent = settings.origin ? "已保存的工作台入口：" + settings.origin : "尚未配置机器人";
      const result = byId("feishu-result");
      result.textContent = settings.last_ms ? `最近推送：${dateLabel(settings.last_ms)} · ${settings.last_result}` : "暂无推送记录";
      result.classList.toggle("is-error", settings.last_result.includes("失败"));
      message.textContent = success;
    } catch (error) {
      message.textContent = error.message;
      message.classList.add("is-error");
    } finally {
      busy = false;
      updateControls();
    }
  }

  byId("notification-settings").addEventListener("click", () => {
    settings = null;
    resetInputs();
    void load(endpoint);
  });
  byId("notification-settings-dialog").addEventListener("close", resetInputs);
  form.addEventListener("input", updateControls);
  form.addEventListener("submit", event => {
    event.preventDefault();
    const data = {};
    if (webhook.value.trim()) data.webhook = webhook.value.trim();
    if (clear.checked || secret.value.trim()) data.secret = clear.checked ? "" : secret.value.trim();
    void load(endpoint, data, "机器人设置已保存。");
  });
  test.addEventListener("click", () => void load(endpoint + "/test", {}));
  remove.addEventListener("click", () => {
    if (window.confirm("移除飞书机器人地址和签名密钥？订阅偏好将保留。")) {
      void load(endpoint, { webhook: "" }, "已移除机器人。");
    }
  });
}
