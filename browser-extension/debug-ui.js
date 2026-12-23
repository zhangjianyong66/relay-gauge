"use strict";

const logStorageKey = "modelcheck-debug-logs";
const logsTable = document.querySelector("#logs");
const statusText = document.querySelector("#status");
let logs = [];

async function loadLogs() {
  const stored = await chrome.storage.local.get(logStorageKey);
  logs = Array.isArray(stored[logStorageKey]) ? stored[logStorageKey] : [];
  logsTable.replaceChildren(...logs.slice().reverse().map(entry => {
    const row = document.createElement("tr");
    const values = [new Date(entry.timestamp).toLocaleString(), entry.operation_id, entry.site,
      [entry.event, entry.stage].filter(Boolean).join(" · "),
      [entry.method, entry.path].filter(Boolean).join(" "),
      entry.request_data === undefined ? "" : JSON.stringify(entry.request_data, null, 2),
      entry.response_data === undefined ? "" : JSON.stringify(entry.response_data, null, 2),
      entry.duration_ms === undefined ? "" : Math.round(entry.duration_ms) + " ms" +
        (entry.network_calls === undefined ? "" : " · 网络 " + entry.network_calls + " 次 · 重试 " + entry.retries +
          " 次 · 排队 " + entry.queue_ms + " ms · 等待 " + entry.wait_ms + " ms" + (entry.cache_hit ? " · 缓存命中" : "")),
      entry.status === undefined ? "" : String(entry.status), entry.result || ""];
    for (const [index, value] of values.entries()) {
      const cell = document.createElement("td");
      cell.textContent = value;
      if (index === 5 || index === 6) cell.className = "payload";
      row.append(cell);
    }
    return row;
  }));
  statusText.textContent = `保留 ${logs.length} 条日志。扩展最多保存最近 500 条。`;
}

document.querySelector("#refresh").addEventListener("click", () => { void loadLogs(); });
document.querySelector("#export").addEventListener("click", () => {
  const blob = new Blob([JSON.stringify(logs, null, 2)], { type: "application/json" });
  const link = document.createElement("a");
  link.href = URL.createObjectURL(blob);
  link.download = `relaygauge-extension-logs-${new Date().toISOString().replaceAll(":", "-")}.json`;
  link.click();
  URL.revokeObjectURL(link.href);
});
document.querySelector("#clear").addEventListener("click", async () => {
  await chrome.storage.local.remove(logStorageKey);
  await loadLogs();
});
void loadLogs();
