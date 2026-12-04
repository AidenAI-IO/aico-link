"use strict";

const $ = (id) => document.getElementById(id);
const ICONS = { pending: "·", running: "…", pass: "✓", warn: "!", fail: "✕", skip: "–" };
const STATUS_TEXT = { pending: "等待", running: "进行中", pass: "通过", warn: "警告", fail: "失败", skip: "跳过" };
const MAX_LOG_LINES = 800;

let state = null;
let steps = new Map();
let runStarted = null;
let elapsedTimer = null;
let logLines = 0;
let mode = "test";

function escapeHtml(text) {
  return String(text).replace(/[&<>"]/g, (c) => ({ "&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;" }[c]));
}

async function api(path, body) {
  const options = body === undefined ? {} : {
    method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify(body),
  };
  const response = await fetch(path, options);
  const data = await response.json().catch(() => ({}));
  if (!response.ok || data.ok === false) throw new Error(data.error || `HTTP ${response.status}`);
  return data;
}

// ------------------------------------------------------------ setup form

function portLabel(port) {
  const parts = [port.device];
  if (port.swd_probe) parts.push("CMSIS-DAP 调试器");
  else if (port.description) parts.push(port.description);
  return parts.join("  —  ");
}

function fillPorts(select, ports, preferred, fallback) {
  select.innerHTML = '<option value="">请选择…</option>' +
    ports.map((p) => `<option value="${escapeHtml(p.device)}">${escapeHtml(portLabel(p))}</option>`).join("");
  const devices = ports.map((p) => p.device);
  if (preferred && devices.includes(preferred)) select.value = preferred;
  else if (fallback) select.value = fallback;
}

async function loadState() {
  state = await api("/api/state");
  const settings = state.settings || {};
  const defaults = state.defaults || {};
  $("state-error").hidden = !state.error;
  $("state-error").textContent = state.error || "";
  const swd = state.ports.find((p) => p.swd_probe);
  fillPorts($("mcu-port"), state.ports, settings.mcu_port, swd && swd.device);
  fillPorts($("rv-port"), state.ports, settings.rv_port, null);
  $("user").value = settings.user || defaults.user || "aico";
  if (!$("password").value) $("password").value = defaults.password || "";
  $("mcu-reference").value = settings.mcu_reference !== undefined ? settings.mcu_reference : (defaults.mcu_reference || "");
  $("boot-timeout").value = settings.boot_timeout || defaults.boot_timeout || 150;
  const chosen = settings.suites || state.suites.map((s) => s.id);
  fillPorts($("flash-mcu-port"), state.ports, settings.flash_mcu_port || settings.mcu_port, swd && swd.device);
  fillPorts($("gx-port"), state.ports, settings.gx_port, null);
  showBundle(state.bundle || { path: settings.bundle || defaults.bundle || "" });
  if (settings.targets) {
    document.querySelectorAll(".targets input").forEach((i) => { i.checked = settings.targets.includes(i.value); });
  }
  if (settings.rv_image) {
    document.querySelectorAll('input[name="rv-image"]').forEach((i) => { i.checked = i.value === settings.rv_image; });
  }
  $("flash-state-error").hidden = !state.error;
  $("flash-state-error").textContent = state.error || "";
  $("suites").innerHTML = state.suites.map((s) => `
    <label class="suite"><input type="checkbox" value="${s.id}" ${chosen.includes(s.id) ? "checked" : ""}>
      <span><b>${escapeHtml(s.title)}</b><small class="muted">${escapeHtml(s.description)}</small></span></label>`).join("");
  return state;
}

const TARGET_NAMES = { mcu: "MCU", gx8002: "GX8002", rv1106: "RV1106 正式", rv1106_factory: "RV1106 工厂测试" };

function showBundle(bundle) {
  const path = bundle.path || "";
  const box = $("bundle");
  box.dataset.path = path;
  box.title = path;
  box.classList.toggle("empty", !path);
  // The box is right-to-left so a long path is cut at its start; the bidi marks keep the
  // leading "/" where it belongs.
  box.textContent = path ? `\u200e${path}\u200e` : "未选择";
  const status = $("bundle-status");
  if (!bundle.images) return;
  if (!bundle.exists) {
    status.innerHTML = '<span class="missing">目录不存在，请重新选择</span>';
    return;
  }
  const parts = Object.entries(bundle.images).map(([target, found]) =>
    `<span class="${found ? "ok" : "missing"}">${found ? "✓" : "✕"} ${TARGET_NAMES[target] || target}</span>`);
  parts.push(`<span class="${bundle.sums ? "ok" : "missing"}">${bundle.sums ? "✓" : "✕"} SHA256SUMS</span>`);
  status.innerHTML = parts.join("　");
}

async function chooseBundle() {
  const button = $("choose-bundle");
  $("flash-start-error").textContent = "";
  button.disabled = true;
  button.textContent = "请在弹出的窗口中选择…";
  try {
    const result = await api("/api/choose-folder", { start: $("bundle").dataset.path || "" });
    if (result.bundle) showBundle(result.bundle);
  } catch (error) {
    $("flash-start-error").textContent = error.message;
  } finally {
    button.disabled = false;
    button.textContent = "选择文件夹…";
  }
}

async function start() {
  $("start-error").textContent = "";
  const body = {
    mcu_port: $("mcu-port").value,
    rv_port: $("rv-port").value,
    label: $("label").value,
    user: $("user").value,
    password: $("password").value,
    mcu_reference: $("mcu-reference").value,
    boot_timeout: Number($("boot-timeout").value),
    suites: [...document.querySelectorAll("#suites input:checked")].map((i) => i.value),
    interactive: $("interactive").checked,
  };
  if (!body.mcu_port || !body.rv_port) {
    $("start-error").textContent = "请选择 MCU SWD 串口和 RV1106 调试串口";
    return;
  }
  if (body.mcu_port === body.rv_port) {
    $("start-error").textContent = "两个串口不能相同";
    return;
  }
  $("start").disabled = true;
  try {
    await api("/api/run", body);
  } catch (error) {
    $("start-error").textContent = error.message;
    $("start").disabled = false;
  }
}

async function startFlash() {
  $("flash-start-error").textContent = "";
  const targets = [...document.querySelectorAll(".targets input:checked")].map((i) => i.value);
  const body = {
    mode: "flash",
    mcu_port: $("flash-mcu-port").value,
    gx_port: $("gx-port").value,
    label: $("flash-label").value,
    bundle: $("bundle").dataset.path || "",
    targets,
    rv_image: (document.querySelector('input[name="rv-image"]:checked') || {}).value || "production",
    confirm_erase: $("confirm-erase").checked,
  };
  const error = (text) => { $("flash-start-error").textContent = text; };
  if (!targets.length) return error("请至少选择一个要烧录的固件");
  if ((targets.includes("mcu") || targets.includes("gx8002")) && !body.mcu_port) return error("请选择 MCU SWD 串口");
  if (targets.includes("gx8002") && !body.gx_port) return error("请选择 GX8002 串口");
  if (body.gx_port && body.gx_port === body.mcu_port) return error("两个串口不能相同");
  if (targets.includes("rv1106") && !body.confirm_erase) return error("请先勾选确认：RV1106 全量烧录会清空数据");
  $("flash-start").disabled = true;
  try {
    await api("/api/run", body);
  } catch (e) {
    error(e.message);
    $("flash-start").disabled = false;
  }
}

function setMode(next) {
  mode = next;
  document.querySelectorAll(".tab").forEach((tab) => tab.classList.toggle("active", tab.dataset.mode === mode));
}

// ------------------------------------------------------------ run view

function show(view) {
  $("setup").hidden = view !== "setup" || mode !== "test";
  $("flash-setup").hidden = view !== "setup" || mode !== "flash";
  $("tabs").classList.toggle("locked", view !== "setup");
  $("run").hidden = view === "setup";
  $("summary").hidden = view !== "summary";
  $("stop").hidden = view !== "run";
}

function setStatus(kind, text) {
  $("status").className = `pill ${kind}`;
  $("status").textContent = text;
}

function renderPlan(event) {
  setMode((event.settings && event.settings.mode) || "test");
  $("prompt").hidden = true;
  steps = new Map();
  $("steps").innerHTML = "";
  $("log").textContent = "";
  logLines = 0;
  for (const step of event.steps) {
    const li = document.createElement("li");
    li.className = "step";
    li.innerHTML = `
      <div class="step-head">
        <span class="icon pending">${ICONS.pending}</span>
        <div><div class="step-title"><span class="step-group"></span><span class="name"></span></div>
          <div class="step-detail"></div><div class="mini" hidden><div></div></div></div>
        <span class="step-counts"></span>
      </div>
      <ul class="items" hidden></ul>`;
    li.querySelector(".step-group").textContent = step.group;
    li.querySelector(".name").textContent = step.title;
    li.querySelector(".step-detail").textContent = step.description || "";
    li.querySelector(".step-head").addEventListener("click", () => {
      const items = li.querySelector(".items");
      items.hidden = !items.hidden;
    });
    $("steps").appendChild(li);
    steps.set(step.id, { data: step, el: li });
  }
  runStarted = event.started * 1000;
  clearInterval(elapsedTimer);
  elapsedTimer = setInterval(updateElapsed, 1000);
  updateElapsed();
  $("current").textContent = "准备中…";
  setProgress(0);
  setStatus("running", mode === "flash" ? "烧录中" : "检测中");
  show("run");
}

function updateElapsed() {
  if (!runStarted) return;
  const seconds = Math.max(0, Math.round((Date.now() - runStarted) / 1000));
  $("elapsed").textContent = `已用时 ${Math.floor(seconds / 60)} 分 ${seconds % 60} 秒`;
}

function setProgress(value) {
  const percent = Math.round(value * 100);
  $("percent").textContent = `${percent}%`;
  $("bar-fill").style.width = `${percent}%`;
}

function updateStep(event) {
  const entry = steps.get(event.step.id);
  if (!entry) return;
  const step = event.step;
  entry.data = step;
  const li = entry.el;
  const icon = li.querySelector(".icon");
  icon.className = `icon ${step.status}`;
  icon.textContent = ICONS[step.status] || "?";
  icon.title = STATUS_TEXT[step.status] || step.status;
  li.querySelector(".step-detail").textContent = step.detail || step.description || "";
  const mini = li.querySelector(".mini");
  mini.hidden = step.status !== "running";
  mini.firstElementChild.style.width = `${Math.round(step.progress * 100)}%`;
  const c = step.counts;
  const parts = [];
  if (c.PASS) parts.push(`通过 ${c.PASS}`);
  if (c.WARN) parts.push(`警告 ${c.WARN}`);
  if (c.FAIL) parts.push(`失败 ${c.FAIL}`);
  if (c.SKIP) parts.push(`跳过 ${c.SKIP}`);
  li.querySelector(".step-counts").textContent = parts.join("  ");
  if (step.status === "running") {
    $("current").textContent = step.detail ? `${step.title} — ${step.detail}` : step.title;
  }
  if (step.status === "fail") li.querySelector(".items").hidden = false;
  setProgress(event.progress);
}

function addItem(event) {
  const entry = steps.get(event.step);
  if (!entry) return;
  const li = document.createElement("li");
  li.innerHTML = `<span class="tag ${event.result}">${event.result}</span>`;
  li.appendChild(document.createTextNode(event.message));
  entry.el.querySelector(".items").appendChild(li);
}

function addLog(event) {
  const log = $("log");
  const atBottom = log.scrollTop + log.clientHeight >= log.scrollHeight - 30;
  const span = document.createElement("span");
  span.className = event.stream;
  span.textContent = event.line + "\n";
  log.appendChild(span);
  logLines += 1;
  while (logLines > MAX_LOG_LINES && log.firstChild) {
    log.removeChild(log.firstChild);
    logLines -= 1;
  }
  if (atBottom) log.scrollTop = log.scrollHeight;
}

const PROMPT_BUTTONS = { enter: [["", "继续", "primary"]], yesno: [["y", "是", "primary"], ["n", "否", "danger"]] };

function showPrompt(event) {
  const box = $("prompt");
  if (event.kind === "none") {
    box.hidden = true;
    return;
  }
  box.hidden = false;
  box.className = `prompt ${event.kind}`;
  $("prompt-label").textContent = event.kind === "info" ? "请按提示操作" : "需要操作员确认";
  $("prompt-text").textContent = event.text;
  const buttons = $("prompt-buttons");
  buttons.innerHTML = "";
  for (const [answer, label, style] of PROMPT_BUTTONS[event.kind] || []) {
    const button = document.createElement("button");
    button.className = style;
    button.textContent = label;
    button.addEventListener("click", async () => {
      buttons.querySelectorAll("button").forEach((b) => { b.disabled = true; });
      await api("/api/answer", { id: event.id, answer }).catch(() => {});
    });
    buttons.appendChild(button);
  }
  box.scrollIntoView({ block: "nearest" });
}

function renderSummary(event) {
  $("prompt").hidden = true;
  clearInterval(elapsedTimer);
  setProgress(1);
  const flashing = mode === "flash";
  const verdictText = (flashing
    ? { PASS: "烧录成功", FAIL: "烧录失败", ABORTED: "已中止" }
    : { PASS: "合格 PASS", FAIL: "不合格 FAIL", ABORTED: "已中止" })[event.verdict] || event.verdict;
  $("verdict").className = `verdict ${event.verdict}`;
  $("verdict").textContent = verdictText;
  const c = event.counts;
  $("counts").innerHTML = `<span>通过 <b>${c.PASS}</b></span><span>警告 <b>${c.WARN}</b></span>` +
    `<span>失败 <b>${c.FAIL}</b></span><span>跳过 <b>${c.SKIP}</b></span>` +
    `<span>用时 <b>${Math.round(event.duration_s)}</b> 秒</span>`;
  const list = (title, entries) => entries.length ? `<div class="problems"><h3>${title}</h3><ul>` +
    entries.map((e) => `<li><b>${escapeHtml(e.step)}</b>：${escapeHtml(e.message)}</li>`).join("") + "</ul></div>" : "";
  $("failures").innerHTML = list(`失败项（${event.failures.length}）`, event.failures) +
    list(`警告（${event.warnings.length}）`, event.warnings);
  $("report-dir").textContent = event.report_dir;
  $("current").textContent = flashing ? "烧录结束" : "检测完成";
  const pass = flashing ? "成功" : "合格";
  const fail = flashing ? "失败" : "不合格";
  setStatus(event.verdict === "PASS" ? "pass" : event.verdict === "FAIL" ? "fail" : "idle",
            event.verdict === "PASS" ? pass : event.verdict === "FAIL" ? fail : "已中止");
  show("summary");
  window.scrollTo(0, 0);
  $("start").disabled = false;
  $("flash-start").disabled = false;
}

function connectEvents() {
  const source = new EventSource("/api/events");
  source.addEventListener("reset", () => { steps = new Map(); });
  source.onmessage = (message) => {
    const event = JSON.parse(message.data);
    if (event.type === "plan") renderPlan(event);
    else if (event.type === "step") updateStep(event);
    else if (event.type === "item") addItem(event);
    else if (event.type === "log") addLog(event);
    else if (event.type === "prompt") showPrompt(event);
    else if (event.type === "done") renderSummary(event);
  };
}

// ------------------------------------------------------------ wiring

$("start").addEventListener("click", start);
$("flash-start").addEventListener("click", startFlash);
$("choose-bundle").addEventListener("click", chooseBundle);
document.querySelectorAll(".refresh").forEach((button) => button.addEventListener("click",
  () => loadState().catch((e) => { $("start-error").textContent = e.message; })));
document.querySelectorAll(".tab").forEach((tab) => tab.addEventListener("click", () => {
  if ($("tabs").classList.contains("locked")) return;
  setMode(tab.dataset.mode);
  show("setup");
}));
$("stop").addEventListener("click", async () => {
  $("stop").disabled = true;
  await api("/api/stop", {}).catch(() => {});
  $("current").textContent = "正在停止…";
});
$("again").addEventListener("click", async () => {
  $("label").value = "";
  $("flash-label").value = "";
  $("confirm-erase").checked = false;
  $("stop").disabled = false;
  setStatus("idle", "空闲");
  show("setup");
  await loadState().catch(() => {});
  (mode === "flash" ? $("flash-label") : $("label")).focus();
});
$("quit").addEventListener("click", async () => {
  if (!confirm("关闭测试程序？")) return;
  await api("/api/shutdown", {}).catch(() => {});
  document.body.innerHTML = "<main><div class='card'><h2>测试程序已关闭，可以关闭此页面。</h2></div></main>";
});

loadState().then(() => {
  setMode((state.settings && state.settings.mode) || "test");
  show("setup");
  connectEvents();
}).catch((error) => {
  $("state-error").hidden = false;
  $("state-error").textContent = `无法连接测试程序：${error.message}`;
});
