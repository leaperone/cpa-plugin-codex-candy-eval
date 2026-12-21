"use strict";

const SCHEDULE_EFFORTS = ["none", "low", "medium", "high", "xhigh", "max", "ultra"];
const SCHEDULE_TIERS = {
  healthy: ["ok", "circle-check", "健康"],
  unknown: ["warn", "circle-help", "未判定"],
  degraded: ["bad", "circle-x", "降智"],
};
const SCHEDULE_TRIGGERS = { schedule: "定时", manual: "手动" };
const SCHEDULE_STATUSES = { running: "进行中", cancelled: "已取消", missed: "错过（CPA 未运行）" };
const SCHEDULE_CHECKS = { ok: "正常", bad: "异常", unknown: "无法判定" };

let scheduleData = null;
let scheduleLoadError = "";
let scheduleFormDirty = false;
let scheduleSaving = false;
let scheduleLockBusy = false;
const scheduleExpanded = new Set();
const scheduleRoundDetails = new Map();
const scheduleRoundLoading = new Set();
const scheduleRoundErrors = new Map();

function resetScheduleState() {
  scheduleData = null;
  scheduleLoadError = "";
  scheduleFormDirty = false;
  scheduleSaving = false;
  scheduleLockBusy = false;
  scheduleExpanded.clear();
  scheduleRoundDetails.clear();
  scheduleRoundLoading.clear();
  scheduleRoundErrors.clear();
}

function scheduleTierBadge(tier) {
  const [tone, symbol, label] = SCHEDULE_TIERS[tier] || SCHEDULE_TIERS.unknown;
  return `<span class="verdict ${tone}">${icon(symbol)}${esc(label)}</span>`;
}

function scheduleTierLabel(tier) {
  return (SCHEDULE_TIERS[tier] || SCHEDULE_TIERS.unknown)[2];
}

function scheduleTriggerLabel(trigger) {
  return SCHEDULE_TRIGGERS[trigger] || trigger || "";
}

function scheduleStatusLabel(status) {
  return SCHEDULE_STATUSES[status] || status || "";
}

function scheduleCheckLabel(verdict) {
  return SCHEDULE_CHECKS[verdict] || verdict || "";
}

function scheduleFormatTimes(times) {
  return Array.isArray(times) ? times.join(", ") : "";
}

function scheduleParseTimes(text) {
  return String(text || "").split(/[,，]/).map((s) => s.trim()).filter(Boolean);
}

function applyScheduleForm(settings) {
  if (!settings) return;
  $("schedule-enabled").checked = !!settings.enabled;
  $("schedule-times").value = scheduleFormatTimes(settings.times);
  $("schedule-model").value = settings.model || "";
  fillSelect("schedule-effort", SCHEDULE_EFFORTS, settings.effort || "low", "low");
  const tests = new Set(Array.isArray(settings.tests) ? settings.tests : []);
  for (const name of ["candy", "fingerprint", "pelican"]) {
    $("schedule-test-" + name).checked = tests.has(name);
  }
  fillSelect("schedule-pelican-variant", PELICAN_VARIANTS.map((v) => [v.id, v.label]), settings.pelican_variant || "original", "original");
  $("schedule-auto-priority").checked = !!settings.auto_priority;
  $("schedule-prio-healthy").value = settings.priorities?.healthy ?? 30;
  $("schedule-prio-unknown").value = settings.priorities?.unknown ?? 20;
  $("schedule-prio-degraded").value = settings.priorities?.degraded ?? 1;
}

function collectScheduleForm() {
  const tests = ["candy", "fingerprint", "pelican"].filter((name) => $("schedule-test-" + name).checked);
  return {
    enabled: $("schedule-enabled").checked,
    times: scheduleParseTimes($("schedule-times").value),
    model: $("schedule-model").value.trim(),
    effort: $("schedule-effort").value,
    tests,
    pelican_variant: $("schedule-pelican-variant").value,
    auto_priority: $("schedule-auto-priority").checked,
    priorities: {
      healthy: parseInt($("schedule-prio-healthy").value, 10),
      unknown: parseInt($("schedule-prio-unknown").value, 10),
      degraded: parseInt($("schedule-prio-degraded").value, 10),
    },
    locked: Array.isArray(scheduleData?.settings?.locked) ? [...scheduleData.settings.locked] : [],
  };
}

function applySchedulePayload(data, { forceForm = false } = {}) {
  scheduleData = data;
  scheduleLoadError = "";
  if (forceForm || !scheduleFormDirty) {
    applyScheduleForm(data.settings);
    scheduleFormDirty = false;
  }
  if (data.running_round?.id) {
    scheduleRoundDetails.delete(data.running_round.id);
  }
  const toRefetch = [];
  for (const r of data.rounds || []) {
    if (r.status === "missed") continue;
    const cached = scheduleRoundDetails.get(r.id);
    if (cached && (cached.status === "running" || cached.status !== r.status)) {
      scheduleRoundDetails.delete(r.id);
      if (scheduleExpanded.has(r.id)) toRefetch.push(r.id);
    } else if (!cached && scheduleExpanded.has(r.id) && !scheduleRoundLoading.has(r.id) && !scheduleRoundErrors.has(r.id) && data.running_round?.id !== r.id) {
      toRefetch.push(r.id);
    }
  }
  renderSchedule();
  for (const id of toRefetch) fetchScheduleRound(id);
}

async function loadSchedule({ signal, forceForm = false } = {}) {
  try {
    const data = await api(BASE + "/schedule", { signal });
    if (signal?.aborted) return;
    applySchedulePayload(data, { forceForm });
  } catch (err) {
    if (signal?.aborted) return;
    if (err instanceof AuthError) return showLogin(err.message);
    scheduleLoadError = "读取定时巡检失败：" + err.message;
    renderSchedule();
  }
}

function scheduleLatestInspection(credentialID) {
  const cred = credentials.find((a) => a.id === credentialID);
  if (!cred) return `<span class="none">—</span>`;
  const parts = [];
  const lastCandy = cred.candies?.at(-1);
  if (lastCandy) {
    const mark = lastCandy.status === "correct" ? ["ok", "✓"] : lastCandy.status === "wrong" ? ["bad", "✗"] : ["muted", "—"];
    parts.push(`<span class="schedule-check-pill ${mark[0]}">糖果 ${mark[1]}</span>`);
  }
  const lastFP = cred.fingerprints?.at(-1);
  if (lastFP) {
    const mark = lastFP.model_match === true ? ["ok", "✓"] : lastFP.model_match === false ? ["bad", "✗"] : ["muted", "?"];
    parts.push(`<span class="schedule-check-pill ${mark[0]}">指纹 ${mark[1]}</span>`);
  }
  const lastPelican = cred.pelicans?.at(-1);
  if (lastPelican) {
    parts.push(`<span class="schedule-pelican-thumb">${pelicanPreview(credentialID, lastPelican)}</span>`);
  }
  return parts.length ? `<div class="schedule-latest">${parts.join("")}</div>` : `<span class="none">—</span>`;
}

function renderScheduleTiers(tiers) {
  const container = $("schedule-tiers");
  if (!scheduleData) {
    container.innerHTML = `<div class="empty">${esc(scheduleLoadError || "正在加载…")}</div>`;
    return;
  }
  if (!Array.isArray(tiers) || !tiers.length) {
    container.innerHTML = `<div class="empty">暂无 Codex 凭证。</div>`;
    return;
  }
  const rows = tiers.map((t) => {
    const display = t.email || t.name || t.id;
    const locked = !!t.locked;
    const disabled = pending || scheduleSaving || scheduleLockBusy;
    return `<tr>
      <td><div class="schedule-cred-name name">${esc(display)}</div>${t.email && t.name && t.email !== t.name ? `<div class="meta mono">${esc(t.name)}</div>` : ""}</td>
      <td>${scheduleTierBadge(t.tier)}</td>
      <td class="mono">${esc(t.priority ?? 0)}</td>
      <td><label class="switch"><input type="checkbox" role="switch" data-schedule-lock="${esc(t.id)}" aria-label="${esc("锁定 " + display)}" ${locked ? "checked" : ""} ${disabled ? "disabled" : ""}></label></td>
      <td>${scheduleLatestInspection(t.id)}</td>
      <td class="mono meta">${t.since ? esc(fmtTime(t.since, false)) : "—"}</td>
    </tr>`;
  }).join("");
  container.innerHTML = `<div class="schedule-table-wrap"><table class="schedule-table">
    <thead><tr><th>凭证</th><th>状态</th><th>当前优先级</th><th>锁定</th><th>最近一次巡检</th><th>状态变化时间</th></tr></thead>
    <tbody>${rows}</tbody>
  </table></div>`;
}

function scheduleRoundTime(r) {
  if (r.slot) return r.slot.length >= 16 ? r.slot.slice(5, 16) : r.slot;
  return fmtTime(r.started, false);
}

function scheduleRoundSummaryCounts(r, detail) {
  if (r.counts && typeof r.counts === "object") {
    return {
      credentials: r.counts.credentials ?? 0,
      healthy: r.counts.healthy ?? 0,
      unknown: r.counts.unknown ?? 0,
      degraded: r.counts.degraded ?? 0,
      adjusted: r.counts.adjusted ?? 0,
    };
  }
  const creds = Array.isArray(r.credentials)
    ? r.credentials
    : (detail && Array.isArray(detail.credentials) ? detail.credentials : null);
  if (!creds) return null;
  let healthy = 0, unknown = 0, degraded = 0, adjusted = 0;
  for (const c of creds) {
    if (!c.skipped) {
      if (c.tier_after === "healthy") healthy++;
      else if (c.tier_after === "degraded") degraded++;
      else unknown++;
    }
    if (c.applied) adjusted++;
  }
  return { credentials: creds.length, healthy, unknown, degraded, adjusted };
}

function renderScheduleRoundCredential(c) {
  const name = esc(c.name || c.id);
  const parts = [`<span class="schedule-round-cred-name name">${name}</span>`];
  if (c.skipped) {
    parts.push(`<span class="meta">跳过：${esc(c.skipped)}</span>`);
    return `<div class="schedule-round-cred">${parts.join(" · ")}</div>`;
  }
  const checks = Array.isArray(c.checks) && c.checks.length
    ? c.checks.map((v) => esc(scheduleCheckLabel(v))).join("/")
    : "—";
  parts.push(`<span>检查 ${checks} → ${scheduleTierBadge(c.tier_after)}</span>`);
  const prioChanged = c.priority_before !== c.priority_after || c.applied || c.error;
  if (prioChanged) {
    const statusText = c.applied ? "已调整" : c.error ? `失败：${esc(c.error)}` : "未调整";
    parts.push(`<span class="mono">优先级 ${esc(c.priority_before)} → ${esc(c.priority_after)}（${statusText}）</span>`);
  } else {
    parts.push(`<span class="mono meta">优先级 ${esc(c.priority_before)}（未变化）</span>`);
  }
  return `<div class="schedule-round-cred">${parts.join(" · ")}</div>`;
}

function renderScheduleRoundItem(r) {
  const timeText = scheduleRoundTime(r);
  if (r.status === "missed") {
    return `<article class="schedule-round-item missed">
      <div class="schedule-round-head"><span class="mono">${esc(timeText)}</span> · <span class="meta">${esc(scheduleStatusLabel("missed"))}</span></div>
    </article>`;
  }
  const open = scheduleExpanded.has(r.id);
  const isLiveRunning = r.status === "running" && Array.isArray(r.credentials);
  const detail = isLiveRunning ? r : scheduleRoundDetails.get(r.id);
  const summaryParts = [`<span class="mono">${esc(timeText)}</span>`, esc(scheduleTriggerLabel(r.trigger))];
  if (r.status === "running" || r.status === "cancelled") {
    summaryParts.push(esc(scheduleStatusLabel(r.status)));
  }
  const counts = scheduleRoundSummaryCounts(r, detail);
  if (counts) {
    summaryParts.push(`${counts.credentials} 个凭证`, `健康 ${counts.healthy}`, `未判定 ${counts.unknown}`, `降智 ${counts.degraded}`, `调整 ${counts.adjusted} 个`);
  }
  let bodyHTML = "";
  if (open) {
    const fetchErr = scheduleRoundErrors.get(r.id);
    if (isLiveRunning || detail) {
      const creds = Array.isArray(detail.credentials) ? detail.credentials : [];
      const noteHTML = detail.note ? `<div class="schedule-round-note">${esc(detail.note)}</div>` : "";
      const listHTML = creds.length ? creds.map(renderScheduleRoundCredential).join("") : `<div class="meta">本轮无凭证记录</div>`;
      bodyHTML = `<div class="schedule-round-body">${noteHTML}${listHTML}</div>`;
    } else if (fetchErr) {
      bodyHTML = `<div class="schedule-round-body"><div class="detail-warning">${esc("读取详情失败：" + fetchErr.message)}</div></div>`;
    } else {
      bodyHTML = `<div class="schedule-round-body"><div class="meta">正在加载详情…</div></div>`;
    }
  }
  const headNote = !open && r.note ? `<div class="schedule-round-note">${esc(r.note)}</div>` : "";
  return `<article class="schedule-round-item ${open ? "open" : ""}">
    <div class="schedule-round-head">
      <div class="schedule-round-summary">${summaryParts.join(" · ")}</div>
      <button class="btn ghost" type="button" data-schedule-round="${esc(r.id)}" aria-expanded="${open}">${open ? "收起" : "展开"}</button>
    </div>
    ${headNote}${bodyHTML}
  </article>`;
}

function renderScheduleRounds(data) {
  const container = $("schedule-rounds");
  if (!data) {
    container.innerHTML = `<div class="empty">${esc(scheduleLoadError || "正在加载…")}</div>`;
    return;
  }
  const rounds = [];
  const seen = new Set();
  if (data.running_round?.id) {
    rounds.push(data.running_round);
    seen.add(data.running_round.id);
  }
  for (const r of data.rounds || []) {
    if (!seen.has(r.id)) {
      rounds.push(r);
      seen.add(r.id);
    }
  }
  if (!rounds.length) {
    container.innerHTML = `<div class="empty">暂无巡检记录。</div>`;
    return;
  }
  container.innerHTML = `<div class="schedule-rounds-list">${rounds.map(renderScheduleRoundItem).join("")}</div>`;
}

function renderSchedule() {
  const running = !!scheduleData?.running_round;
  const runBtn = $("schedule-run-now");
  runBtn.disabled = pending || scheduleSaving || running || !scheduleData;
  runBtn.textContent = running ? "巡检进行中…" : "立即巡检";
  $("schedule-save").disabled = pending || scheduleSaving || !scheduleData;

  const nextRun = scheduleData?.next_run;
  $("schedule-next-run").textContent = `下次巡检：${nextRun ? fmtTime(nextRun, false) : "—"}`;

  const missingKey = $("schedule-missing-key");
  missingKey.hidden = !scheduleData || !!scheduleData.management_key_set;

  const cfgErr = $("schedule-config-error");
  const errText = scheduleData?.config_error || "";
  cfgErr.hidden = !errText;
  cfgErr.textContent = errText ? `插件配置解析失败：${errText}` : "";

  renderScheduleTiers(scheduleData?.tiers);
  renderScheduleRounds(scheduleData);
}

async function saveScheduleSettings(settings, { forceForm = true } = {}) {
  if (scheduleSaving) return;
  scheduleSaving = true;
  renderSchedule();
  try {
    const data = await api(BASE + "/schedule", { method: "PUT", body: settings });
    applySchedulePayload(data, { forceForm });
    setNotice("flash", "已保存", "info");
  } catch (err) {
    if (err instanceof AuthError) return showLogin(err.message);
    setNotice("flash", err.message, "error");
    renderSchedule();
  } finally {
    scheduleSaving = false;
    renderSchedule();
  }
}

async function toggleScheduleLock(credentialID, locked) {
  if (!scheduleData?.settings || scheduleLockBusy || scheduleSaving) return;
  scheduleLockBusy = true;
  renderSchedule();
  const latest = scheduleData.settings;
  const nextLocked = new Set(Array.isArray(latest.locked) ? latest.locked : []);
  locked ? nextLocked.add(credentialID) : nextLocked.delete(credentialID);
  const nextSettings = { ...latest, locked: [...nextLocked] };
  try {
    const data = await api(BASE + "/schedule", { method: "PUT", body: nextSettings });
    applySchedulePayload(data, { forceForm: false });
    setNotice("flash", "已保存", "info");
  } catch (err) {
    if (err instanceof AuthError) return showLogin(err.message);
    setNotice("flash", err.message, "error");
  } finally {
    scheduleLockBusy = false;
    renderSchedule();
  }
}

async function triggerScheduleRun() {
  if (scheduleSaving || scheduleData?.running_round) return;
  scheduleSaving = true;
  renderSchedule();
  try {
    await api(BASE + "/schedule/run", { method: "POST", body: {} });
    await loadSchedule();
  } catch (err) {
    if (err instanceof AuthError) return showLogin(err.message);
    setNotice("flash", err.message, "error");
  } finally {
    scheduleSaving = false;
    renderSchedule();
  }
}

async function fetchScheduleRound(roundID) {
  if (scheduleRoundLoading.has(roundID)) return;
  scheduleRoundLoading.add(roundID);
  scheduleRoundErrors.delete(roundID);
  renderSchedule();
  try {
    const detail = await api(`${BASE}/schedule/round?${new URLSearchParams({ id: roundID })}`);
    scheduleRoundLoading.delete(roundID);
    if (detail && detail.status !== "running") {
      scheduleRoundDetails.set(roundID, detail);
    } else {
      scheduleRoundDetails.delete(roundID);
    }
  } catch (err) {
    scheduleRoundLoading.delete(roundID);
    if (err instanceof AuthError) return showLogin(err.message);
    scheduleRoundDetails.delete(roundID);
    scheduleRoundErrors.set(roundID, err);
  }
  renderSchedule();
}

async function toggleScheduleRound(roundID) {
  if (scheduleExpanded.has(roundID)) {
    scheduleExpanded.delete(roundID);
    scheduleRoundErrors.delete(roundID);
    renderSchedule();
    return;
  }
  scheduleExpanded.add(roundID);
  scheduleRoundErrors.delete(roundID);
  if (scheduleData?.running_round?.id === roundID) {
    renderSchedule();
    return;
  }
  if (!scheduleRoundDetails.has(roundID)) {
    await fetchScheduleRound(roundID);
    return;
  }
  renderSchedule();
}

function initializeSchedule() {
  fillSelect("schedule-effort", SCHEDULE_EFFORTS, "low", "low");
  fillSelect("schedule-pelican-variant", PELICAN_VARIANTS.map((v) => [v.id, v.label]), "original", "original");

  $("schedule-form").addEventListener("input", () => { scheduleFormDirty = true; });
  $("schedule-form").addEventListener("change", () => { scheduleFormDirty = true; });
  $("schedule-form").addEventListener("submit", (e) => {
    e.preventDefault();
    if (!$("schedule-form").reportValidity()) return;
    saveScheduleSettings(collectScheduleForm());
  });
  $("schedule-run-now").addEventListener("click", () => { triggerScheduleRun(); });

  $("schedule-tiers").addEventListener("change", (e) => {
    const id = e.target.dataset?.scheduleLock;
    if (!id) return;
    toggleScheduleLock(id, e.target.checked);
  });
  $("schedule-tiers").addEventListener("click", (e) => {
    const target = e.target.closest("[data-pelican-detail]");
    if (!target) return;
    const recordID = target.getAttribute("data-pelican-detail");
    const credentialID = target.getAttribute("data-pelican-credential");
    if (recordID && credentialID) openResultDetail("pelican", credentialID, recordID, showPelicanDetail);
  });
  $("schedule-rounds").addEventListener("click", (e) => {
    const btn = e.target.closest("[data-schedule-round]");
    if (!btn) return;
    toggleScheduleRound(btn.getAttribute("data-schedule-round"));
  });
}
