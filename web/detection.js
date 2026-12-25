"use strict";

{
  const reviewPanel = byId("preview-review");
  const reviewLabel = byId("preview-judgment");
  const reviewMessage = byId("preview-review-message");
  const reviewButtons = { pass: byId("preview-pass"), fail: byId("preview-fail") };
  const navigationButtons = { previous: byId("preview-previous"), next: byId("preview-next") };
  const fingerprintPanel = byId("preview-fingerprint");
  const fingerprintDetails = byId("preview-fingerprint-details");
  const fingerprintStatus = byId("preview-fingerprint-status");
  const fingerprintGroup = byId("preview-fingerprint-group");
  const fingerprintModel = byId("preview-fingerprint-model");
  const fingerprintRoute = byId("preview-fingerprint-route");
  const fingerprintPackage = byId("preview-fingerprint-package");
  const fingerprintStart = byId("preview-fingerprint-start");
  const fingerprintCancel = byId("preview-fingerprint-cancel");
  const fingerprintMessage = byId("preview-fingerprint-message");
  const fingerprintHistory = byId("preview-fingerprint-history");
  const fingerprintResult = byId("preview-fingerprint-result");
  const savingReviews = new Set();
  const fingerprintRuns = new Map();
  let fingerprintReadNumber = 0;
  let fingerprintTimer;
  let fingerprintSubmission;
  let currentReview;

  function setMessage(label = "", error = false) {
    reviewMessage.textContent = label;
    reviewMessage.hidden = !label;
    reviewMessage.classList.toggle("is-error", error);
  }

  function setFingerprintMessage(label = "", error = false) {
    fingerprintMessage.textContent = label;
    fingerprintMessage.hidden = !label;
    fingerprintMessage.classList.toggle("is-error", error);
  }

  function submissionID() {
    if (globalThis.crypto?.randomUUID) return globalThis.crypto.randomUUID();
    const seed = `${Date.now().toString(16)}-${Math.random().toString(16).slice(2)}`.replace(/[^a-f0-9]/g, "");
    return `${seed.slice(0, 8).padEnd(8, "0")}-${seed.slice(8, 12).padEnd(4, "0")}-4${seed.slice(12, 15).padEnd(3, "0")}-8${seed.slice(15, 18).padEnd(3, "0")}-${seed.slice(18, 30).padEnd(12, "0")}`;
  }

  function fingerprintStatusLabel(run) {
    if (!run) return "未运行";
    if (run.status === "queued") return "排队中";
    if (run.status === "running") return run.cancel_requested ? "正在取消" : "采样中";
    if (run.status === "success") return "已完成";
    return "未得到排名";
  }

  function fingerprintElapsed(run) {
    const started = Date.parse(run.started_at || run.created_at);
    const finished = Date.parse(run.finished_at || new Date().toISOString());
    if (!Number.isFinite(started) || !Number.isFinite(finished)) return "—";
    return `${Math.max(0, ((finished - started) / 1000)).toFixed(1)} 秒`;
  }

  function fingerprintRouteLabel(run) {
    if (!run?.sampling_route) return "提交时冻结";
    const route = typeof run.sampling_route === "string" ? (() => {
      try { return JSON.parse(run.sampling_route); } catch { return {}; }
    })() : run.sampling_route;
    if (route.mode === "direct") return "直连（本轮冻结）";
    if (route.name) return `${route.name}（本轮冻结）`;
    return "代理路线（本轮冻结）";
  }

  function fingerprintResultData(run) {
    if (!run?.result) return null;
    try { return typeof run.result === "string" ? JSON.parse(run.result || "null") : run.result; }
    catch { return null; }
  }

  function renderFingerprintResult(run) {
    fingerprintResult.replaceChildren();
    fingerprintResult.hidden = !run;
    if (!run) return;
    const result = fingerprintResultData(run);
    const questions = Array.isArray(result?.questions) ? result.questions : [];
    if (run.status === "queued") {
      fingerprintResult.append(element("p", "", "正在等待旁证执行槽…"));
      return;
    }
    if (run.status === "running") {
      const currentQuestion = Math.min(questions.length + 1, 3);
      fingerprintResult.append(element("p", "", `正在采样第 ${currentQuestion}/3 题 · 已完成 ${questions.length}/3 · 用时 ${fingerprintElapsed(run)}`));
      if (questions.length) {
        fingerprintResult.append(element("p", "field-note", fingerprintQuestionFacts(questions)));
      }
      return;
    }
    if (run.status !== "success") {
      fingerprintResult.append(element("p", "", run.error || "本轮未得到排名。"));
      if (questions.length) {
        fingerprintResult.append(element("p", "field-note", `已记录 ${questions.filter((question) => question.completed).length}/3 题 · 用时 ${fingerprintElapsed(run)}`));
        fingerprintResult.append(element("p", "field-note", fingerprintQuestionFacts(questions)));
      }
      return;
    }
    if (!result?.ranking?.length) {
      fingerprintResult.append(element("p", "", "本轮未得到排名。"));
      return;
    }
    const candidateCount = Number(result.candidate_count);
    const candidateLabel = Number.isFinite(candidateCount) && candidateCount > 0 ? ` · 参考库 ${candidateCount} 个候选` : "";
    const headline = element("p", "", `有效回答 ${questions.filter((question) => question.completed).length || 0}/3 · 用时 ${fingerprintElapsed(run)}${candidateLabel}`);
    const match = result.requested_match === "exact"
      ? `请求模型在本轮排名第 ${result.requested_rank}`
      : "请求模型未收录于参考库，无法映射名次";
    const explanation = element("p", "field-note", `${match}。排名只比较库内候选，不能证明模型身份；分数不是百分比。`);
    const ranking = element("ol", "preview-fingerprint-ranking");
    for (const candidate of result.ranking.slice(0, 3)) {
      const item = element("li");
      const label = candidate.display_name && candidate.display_name !== candidate.id
        ? `${candidate.display_name}（${candidate.id}）`
        : candidate.id;
      item.append(element("span", "", `第 ${candidate.rank || ranking.children.length + 1} 名 · ${label}`), element("strong", "", Number(candidate.score).toPrecision(6)));
      ranking.append(item);
    }
    fingerprintResult.append(headline, explanation, ranking);
    const facts = element("p", "field-note", fingerprintQuestionFacts(questions));
    if (questions.length) fingerprintResult.append(facts);
    if (result.calibration === "calibrated") {
      fingerprintResult.append(element("p", "field-note", "参考库内概率仅在已校准版本中展示；分数不是概率。"));
    }
  }

  function fingerprintQuestionFacts(questions) {
    return questions.map((question, index) => {
      const responseModel = question.returned_model || "未返回响应模型";
      const cost = question.estimate_usd ? ` · ${question.estimate_usd} USD` : "";
      return `第 ${index + 1} 题：${question.parsed ?? 0} 个有效整数 · ${question.duration_ms ?? 0} ms · ${responseModel}${cost}`;
    }).join("；");
  }

  function renderFingerprint(run) {
    const current = currentReview?.run;
    fingerprintPanel.hidden = !current || current.status !== "success" || current.group_id == null;
    if (fingerprintPanel.hidden) return;
    fingerprintGroup.textContent = runGroupName(current);
    fingerprintModel.textContent = current.model || "未采集";
    fingerprintRoute.textContent = fingerprintRouteLabel(run);
    fingerprintPackage.textContent = run?.package_version || "提交时冻结";
    fingerprintStatus.textContent = fingerprintStatusLabel(run);
    fingerprintStart.textContent = run?.status === "error" ? "再次发起旁证" : "发起旁证";
    fingerprintStart.disabled = run?.status === "queued" || run?.status === "running";
    const active = run?.status === "queued" || run?.status === "running";
    fingerprintCancel.hidden = !active;
    fingerprintCancel.disabled = Boolean(run?.cancel_requested);
    fingerprintHistory.replaceChildren();
    for (const item of fingerprintRuns.get(current.id) || []) {
      const button = element("button", "button button-quiet button-small", `第 ${item.id} 次 · ${fingerprintStatusLabel(item)}`);
      button.type = "button";
      button.setAttribute("aria-current", String(item === run));
      button.addEventListener("click", () => renderFingerprint(item));
      fingerprintHistory.append(button);
    }
    renderFingerprintResult(run);
  }

  async function loadFingerprintRuns() {
    const workID = currentReview?.run?.id;
    if (!workID) return;
    const readNumber = ++fingerprintReadNumber;
    try {
      const history = await request(`/api/model-fingerprint/runs?work_id=${encodeURIComponent(workID)}`, undefined, { method: "GET" });
      if (readNumber !== fingerprintReadNumber || currentReview?.run?.id !== workID) return;
      const runsForWork = Array.isArray(history) ? history : [];
      fingerprintRuns.set(workID, runsForWork);
      if (runsForWork.at(-1)?.status === "success" || runsForWork.at(-1)?.status === "error") fingerprintSubmission = undefined;
      renderFingerprint(runsForWork[runsForWork.length - 1]);
      const active = runsForWork.at(-1)?.status === "queued" || runsForWork.at(-1)?.status === "running";
      if (active && document.visibilityState !== "hidden") {
        window.clearTimeout(fingerprintTimer);
        fingerprintTimer = window.setTimeout(loadFingerprintRuns, 2000);
      }
    } catch (error) {
      if (currentReview?.run?.id === workID) setFingerprintMessage(error.message, true);
    }
  }

  async function startFingerprint() {
    const workID = currentReview?.run?.id;
    if (!workID || fingerprintStart.disabled) return;
    if (!fingerprintSubmission) fingerprintSubmission = submissionID();
    fingerprintStart.disabled = true;
    setFingerprintMessage("正在提交旁证…");
    try {
      await request("/api/model-fingerprint/runs", { work_id: workID, submission_id: fingerprintSubmission });
      setFingerprintMessage("已受理，正在排队…");
      await loadFingerprintRuns();
    } catch (error) {
      fingerprintStart.disabled = false;
      setFingerprintMessage(error.message, true);
    }
  }

  async function cancelFingerprint() {
    const workID = currentReview?.run?.id;
    const latest = fingerprintRuns.get(workID)?.at(-1);
    if (!workID || !latest || (latest.status !== "queued" && latest.status !== "running") || fingerprintCancel.disabled) return;
    fingerprintCancel.disabled = true;
    setFingerprintMessage("正在请求取消…");
    try {
      await request(`/api/model-fingerprint/runs/${latest.id}/cancel`, { work_id: workID });
      await loadFingerprintRuns();
    } catch (error) {
      setFingerprintMessage(error.message, true);
      fingerprintCancel.disabled = false;
    }
  }

  function reviewSequence(run) {
    return runs.filter((item) => item.station_id === run.station_id && item.group_id === run.group_id && item.status === "success");
  }

  function renderNavigation(run) {
    const sequence = reviewSequence(run);
    const index = sequence.findIndex((item) => item.id === run.id);
    const saving = savingReviews.has(run.id);
    navigationButtons.previous.disabled = saving || index <= 0;
    navigationButtons.next.disabled = saving || index < 0 || index >= sequence.length - 1;
    navigationButtons.previous.hidden = index < 0;
    navigationButtons.next.hidden = index < 0;
  }

  function renderReview() {
    if (!currentReview) return;
    const run = runs.find((item) => item.id === currentReview.run.id) || currentReview.run;
    currentReview.run = run;
    const judgment = run.judgment;
    reviewLabel.textContent = `本作品的判断 · ${judgmentNames[judgment] || "待判断"}`;
    for (const [value, button] of Object.entries(reviewButtons)) {
      button.disabled = savingReviews.has(run.id) || judgment === value;
      button.setAttribute("aria-pressed", String(judgment === value));
    }
    renderNavigation(run);
  }

  function showReview(run) {
    reviewPanel.hidden = run.status !== "success" || run.group_id == null;
    currentReview = reviewPanel.hidden ? null : { run };
    fingerprintRuns.clear();
    fingerprintSubmission = undefined;
    window.clearTimeout(fingerprintTimer);
    fingerprintDetails.open = false;
    setFingerprintMessage();
    setMessage();
    if (currentReview) {
      renderReview();
      renderFingerprint();
      void loadFingerprintRuns();
    }
    else {
      navigationButtons.previous.hidden = true;
      navigationButtons.next.hidden = true;
    }
  }

  function navigateReview(direction) {
    if (!currentReview) return;
    const sequence = reviewSequence(currentReview.run);
    const index = sequence.findIndex((item) => item.id === currentReview.run.id);
    const target = sequence[index + direction];
    if (target) openPreview(target);
  }

  function nextUnjudgedReview(runID) {
    const currentIndex = runs.findIndex((item) => item.id === runID);
    if (currentIndex < 0) return null;
    const current = runs[currentIndex];
    return runs.slice(currentIndex + 1).find((item) =>
      item.station_id === current.station_id && item.group_id === current.group_id &&
      item.status === "success" && !item.judgment) || null;
  }

  async function saveReview(judgment) {
    const review = currentReview;
    if (!review || reviewButtons[judgment].disabled) return;
    const runId = review.run.id;
    savingReviews.add(runId);
    setMessage("正在保存判断…");
    renderReview();
    try {
      const result = await request(`/api/runs/${runId}/judgment`, { judgment });
      runs = runs.map((run) => run.id === runId ? { ...run, judgment: result.judgment } : run);
      renderHistory();
      const shouldAdvance = currentReview?.run.id === runId && previewDialog.open;
      const next = shouldAdvance ? nextUnjudgedReview(runId) : null;
      if (next) openPreview(next);
      else if (shouldAdvance) setMessage("已保存判断，当前历史中没有更多待判断作品。");
      await loadState();
    } catch (error) {
      if (currentReview?.run.id === runId) setMessage(error.message, true);
    } finally {
      savingReviews.delete(runId);
      renderReview();
    }
  }

  for (const [value, button] of Object.entries(reviewButtons)) {
    button.addEventListener("click", () => void saveReview(value));
  }
  navigationButtons.previous.addEventListener("click", () => navigateReview(-1));
  navigationButtons.next.addEventListener("click", () => navigateReview(1));
  fingerprintStart.addEventListener("click", () => void startFingerprint());
  fingerprintCancel.addEventListener("click", () => void cancelFingerprint());
  byId("detection-prompt").addEventListener("click", () => byId("prompt-dialog").showModal());
  detectionView = {
    render: renderReview,
    showReview,
    refresh() { if (currentReview) void loadFingerprintRuns(); },
    closeReview() { currentReview = null; window.clearTimeout(fingerprintTimer); },
  };
}
