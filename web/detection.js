"use strict";

{
  const reviewPanel = byId("preview-review");
  const reviewLabel = byId("preview-judgment");
  const reviewMessage = byId("preview-review-message");
  const reviewButtons = { pass: byId("preview-pass"), fail: byId("preview-fail") };
  const navigationButtons = { previous: byId("preview-previous"), next: byId("preview-next") };
  const savingReviews = new Set();
  let currentReview;

  function setMessage(label = "", error = false) {
    reviewMessage.textContent = label;
    reviewMessage.hidden = !label;
    reviewMessage.classList.toggle("is-error", error);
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
    setMessage();
    if (currentReview) renderReview();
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
  byId("detection-prompt").addEventListener("click", () => byId("prompt-dialog").showModal());
  detectionView = {
    render: renderReview,
    showReview,
    closeReview() { currentReview = null; },
  };
}
