"use strict";

{
  const endpoint = "/api/notifications/reminder";
  const enabled = byId("review-reminder-enabled");
  const interval = byId("review-reminder-interval");
  const save = byId("review-reminder-save");
  const status = byId("review-reminder-status");
  let savedMinutes;
  let version = 0;

  function busy(value) {
    enabled.disabled = save.disabled = value;
    interval.disabled = value || !enabled.checked;
  }

  async function update(settings) {
    const current = ++version;
    busy(true);
    status.classList.remove("is-error");
    status.textContent = settings ? "正在保存…" : "正在读取补提醒设置…";
    try {
      const result = await request(endpoint, settings);
      if (version !== current) return;
      enabled.checked = result.enabled;
      savedMinutes = result.interval_minutes;
      interval.value = String(savedMinutes);
      status.textContent = settings ? "补提醒设置已保存。" : "";
      busy(false);
    } catch (error) {
      if (version !== current) return;
      status.textContent = error.message;
      status.classList.add("is-error");
      if (settings) busy(false);
    }
  }

  byId("notification-settings").addEventListener("click", () => void update());
  enabled.addEventListener("change", () => {
    interval.disabled = !enabled.checked;
    if (!enabled.checked) interval.value = String(savedMinutes);
  });
  byId("review-reminder-form").addEventListener("submit", event => {
    event.preventDefault();
    if (save.disabled) return;
    const minutes = Number(interval.value);
    if (!Number.isInteger(minutes) || minutes < 1 || minutes > 1440) {
      status.textContent = "请输入 1–1440 分钟的整数间隔。";
      status.classList.add("is-error");
      return;
    }
    void update({ enabled: enabled.checked, interval_minutes: minutes });
  });
}
