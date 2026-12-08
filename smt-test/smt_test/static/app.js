"use strict";

const $ = (id) => document.getElementById(id);
const ICONS = { pending: "", running: "", pass: "✓", warn: "!", fail: "✕", skip: "–" };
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

function showStateError(error) {
  for (const id of ["state-error", "flash-state-error"]) {
    $(id).hidden = !error;
    $(id).textContent = error || "";
  }
}

// `preferred` maps each port select to the device to keep selected when it still exists.
function fillAllPorts(ports, preferred, hostSystem = state && state.host_system) {
  const swd = ports.find((p) => p.swd_probe);
  fillPorts($("mcu-port"), ports, preferred["mcu-port"], swd && swd.device);
  const swdNote = $("swd-port-note");
  swdNote.hidden = Boolean(swd);
  if (!swd) {
    const serial = ports.find((p) => /CH340/i.test(p.description || ""));
    const detected = serial ? `当前只识别到 ${serial.description}（${serial.device}）：它可用于 RV1106 调试串口，但不提供 MCU 的 SWD。` : "未检测到 CMSIS-DAP 调试器。普通 USB 转串口只能用于串口控制台，不能替代 MCU 的 SWD。";
    const driver = hostSystem === "Windows" ? "若调试器已连接，请在设备管理器确认其 USB 接口和驱动已正常枚举。" : "若调试器已连接，请确认系统已正常枚举其 USB 接口。";
    swdNote.textContent = `${detected}请另外连接 CMSIS-DAP 调试器；${driver}然后刷新串口列表。`;
  }
  // The debugger's own serial port usually carries the RV1106 debug UART.
  fillPorts($("rv-port"), ports, preferred["rv-port"], swd && swd.device);
  fillPorts($("flash-mcu-port"), ports, preferred["flash-mcu-port"], swd && swd.device);
  fillPorts($("gx-port"), ports, preferred["gx-port"], null);
}

// Refresh only the serial port lists; every other field keeps what the operator set.
async function refreshPorts() {
  const fresh = await api("/api/state");
  showStateError(fresh.error);
  const current = {};
  for (const id of ["mcu-port", "rv-port", "flash-mcu-port", "gx-port"]) current[id] = $(id).value;
  fillAllPorts(fresh.ports, current, fresh.host_system);
}

async function loadState() {
  state = await api("/api/state");
  const settings = state.settings || {};
  const defaults = state.defaults || {};
  showStateError(state.error);
  fillAllPorts(state.ports, {
    "mcu-port": settings.mcu_port, "rv-port": settings.rv_port,
    "flash-mcu-port": settings.flash_mcu_port || settings.mcu_port, "gx-port": settings.gx_port,
  }, state.host_system);
  $("user").value = settings.user || defaults.user || "aico";
  if (!$("password").value) $("password").value = defaults.password || "";
  $("mcu-reference").value = settings.mcu_reference !== undefined ? settings.mcu_reference : (defaults.mcu_reference || "");
  $("boot-timeout").value = settings.boot_timeout || defaults.boot_timeout || 150;
  const chosen = settings.suites || state.suites.map((s) => s.id);
  showBundle(state.bundle || { path: settings.bundle || defaults.bundle || "" });
  if (settings.targets) {
    document.querySelectorAll(".targets input").forEach((i) => { i.checked = settings.targets.includes(i.value); });
  }
  if (settings.rv_image) {
    document.querySelectorAll('input[name="rv-image"]').forEach((i) => { i.checked = i.value === settings.rv_image; });
  }
  $("suites").innerHTML = state.suites.map((s) => `
    <label class="check"><input type="checkbox" value="${s.id}" ${chosen.includes(s.id) ? "checked" : ""}>
      <span><b>${escapeHtml(s.title)}</b><small>${escapeHtml(s.description)}</small></span></label>`).join("");
  return state;
}

function showBundle(bundle) {
  const path = bundle.path || "";
  const box = $("bundle");
  box.dataset.path = path;
  box.title = path;
  box.classList.toggle("empty", !path);
  // The box is right-to-left so a long path is cut at its start; the bidi marks keep the
  // leading "/" where it belongs.
  box.textContent = path ? `\u200e${path}\u200e` : "尚未选择固件目录";
  const status = $("bundle-status");
  const images = (bundle.exists && bundle.images) || {};
  document.querySelectorAll(".file[data-file]").forEach((el) => {
    el.classList.toggle("ok", images[el.dataset.file] === true);
    el.classList.toggle("missing", !!bundle.images && images[el.dataset.file] !== true);
  });
  if (!bundle.images) {
    status.textContent = "目录中应有 mcu/、gx8002/、rv1106/ 三个子目录和 SHA256SUMS";
  } else if (!bundle.exists) {
    status.innerHTML = '<span class="missing">目录不存在，请重新选择</span>';
  } else if (bundle.sums) {
    status.innerHTML = '<span class="ok">✓ SHA256SUMS</span>：烧录前按它校验每个固件';
  } else {
    status.innerHTML = '<span class="missing">✕ 缺少 SHA256SUMS</span>：无法校验固件完整性';
  }
}

// ------------------------------------------------------------ J17 wiring

// Interface FPC V2, J17 pins 1..16 (the net, or the switched signal with MODE high).
const J17 = ["VCHG", "RV1106 TX", "RV1106 RX", "UART1 RX", "UART1 TX", "MCU RX0", "MCU TX0", "MODE",
             "COM1", "COM2", "COM3", "COM4", "COM5", "COM6", "MCU 3V3", "GND"];
const MODE_JUMPER = { 8: ["MODE", "与 15 短接"], 15: ["3.3 V", "与 8 短接"] };
const KEEP_OFF = { 1: ["VCHG", "不要连接：充电系统电源"], 11: ["COM3", "保持悬空：GX8002 core 使能"] };
// One wiring serves both tabs: the check uses the RV1106 debug UART, flashing the GX8002
// UART, and both use SWD with MODE held high. None of these pins overlap.
const WIRING = {
  pins: {
    2: ["RV1106 TX", "接调试器串口 RX"], 3: ["RV1106 RX", "接调试器串口 TX"],
    9: ["GX8002 RX", "接 GX8002 串口 TX"], 10: ["GX8002 TX", "接 GX8002 串口 RX"],
    ...MODE_JUMPER,
    12: ["SWCLK", "接调试器 SWCLK"], 13: ["SWDIO", "接调试器 SWDIO"], 16: ["GND", "调试器和 GX8002 串口共地"],
  },
  notes: ["检测和烧录共用这套接线，切换页面不用改线。",
          "2、3 脚接调试器自带的串口时，RV1106 调试串口与 MCU SWD 选同一个端口；也可以改接单独的串口模块。",
          "9、10 脚同样可以接调试器自带的串口（烧录 GX8002 时改接过去），这时 GX8002 串口与 MCU SWD 选同一个端口。",
          "烧录 RV1106 时还要接板上 USB-C，它不经过 J17。",
          "14 脚不接：休眠检测通过 SWD 驱动唤醒引脚。"],
};

function renderWiring() {
  const wiring = WIRING;
  const pins = $("pins");
  // The MODE jumper is drawn row by row so it stays on its pads when a long note wraps.
  const [from, to] = Object.keys(MODE_JUMPER).map(Number);
  pins.innerHTML = J17.map((net, index) => {
    const number = index + 1;
    const used = wiring.pins[number];
    const off = KEEP_OFF[number];
    const [name, note] = used || off || [net, ""];
    const kind = used ? "used" : off ? "keep-off" : "";
    const bridge = number === from ? "jumper-start" : number === to ? "jumper-end"
      : number > from && number < to ? "jumper-mid" : "";
    return `<li class="pin ${kind} ${bridge}"><span class="pin-num">${number}</span><span class="pad"></span>` +
      `<span class="pin-text"><b>${escapeHtml(name)}</b><small>${escapeHtml(note)}</small></span></li>`;
  }).join("");
  $("wiring-notes").innerHTML = wiring.notes.map((n) => `<li>${escapeHtml(n)}</li>`).join("");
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
  $("setup-view").hidden = view !== "setup";
  $("setup").hidden = mode !== "test";
  $("flash-setup").hidden = mode !== "flash";
  $("tabs").classList.toggle("locked", view !== "setup");
  $("run-view").hidden = view === "setup";
  $("progress-block").hidden = view !== "run";
  $("summary").hidden = view !== "summary";
}

function setStatus(kind, text) {
  $("status").className = `status ${kind}`;
  $("status").textContent = text;
}

function renderPlan(event) {
  setMode((event.settings && event.settings.mode) || "test");
  openPrompt = null;
  $("prompt").hidden = true;
  steps = new Map();
  $("steps").innerHTML = "";
  $("log").textContent = "";
  logLines = 0;
  const label = (event.settings && event.settings.label) || "";
  $("run-label").textContent = label || "未填写";
  $("run-label").classList.toggle("empty", !label);
  $("run-title").textContent = mode === "flash" ? "烧录步骤" : "检测步骤";
  $("stop").textContent = mode === "flash" ? "停止烧录" : "停止检测";
  $("stop").disabled = false;
  for (const step of event.steps) {
    const li = document.createElement("li");
    li.className = "step pending";
    li.innerHTML = `
      <div class="step-head">
        <span class="icon pending">${ICONS.pending}</span>
        <span class="step-group"></span>
        <div><div class="step-title"></div>
          <div class="step-detail"></div><div class="mini" hidden><div></div></div></div>
        <span class="step-counts"></span>
      </div>
      <ul class="items" hidden></ul>`;
    li.querySelector(".step-group").textContent = step.group;
    li.querySelector(".step-title").textContent = step.title;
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
  $("elapsed").textContent = `用时 ${Math.floor(seconds / 60)}:${String(seconds % 60).padStart(2, "0")}`;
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
  li.className = `step ${step.status}`;
  const icon = li.querySelector(".icon");
  icon.className = `icon ${step.status}`;
  icon.textContent = ICONS[step.status] || "?";
  icon.title = STATUS_TEXT[step.status] || step.status;
  li.querySelector(".step-detail").textContent = step.detail || step.description || "";
  const mini = li.querySelector(".mini");
  mini.hidden = step.status !== "running";
  mini.firstElementChild.style.width = `${Math.round(step.progress * 100)}%`;
  const c = step.counts;
  li.querySelector(".step-counts").innerHTML = COUNT_NAMES
    .filter(([key]) => c[key])
    .map(([key, name]) => `<span class="c-${key}" title="${name}">${name} ${c[key]}</span>`).join("");
  if (step.status === "running") {
    $("current").textContent = step.detail ? `${step.title}：${step.detail}` : step.title;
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

const COUNT_NAMES = [["PASS", "通过"], ["WARN", "警告"], ["FAIL", "失败"], ["SKIP", "跳过"]];

let openPrompt = null;

const PROMPT_BUTTONS = { enter: [["", "继续", "primary"]], yesno: [["y", "是", "primary"], ["n", "否", "danger"]] };

function showPrompt(event) {
  const box = $("prompt");
  if (event.kind === "none") {
    openPrompt = null;
    box.hidden = true;
    return;
  }
  const isNew = openPrompt !== event.id;
  openPrompt = event.id;
  box.hidden = false;
  $("prompt-error").textContent = "";
  box.className = `prompt ${event.kind}`;
  $("prompt-label").textContent = event.kind === "info" ? "请按提示操作" : "需要操作员确认";
  $("prompt-text").textContent = event.text;
  const buttons = $("prompt-buttons");
  buttons.innerHTML = "";
  for (const [answer, label, style] of PROMPT_BUTTONS[event.kind] || []) {
    const button = document.createElement("button");
    button.className = style;
    button.textContent = label;
    button.setAttribute("aria-describedby", "prompt-label prompt-text");
    button.addEventListener("click", async () => {
      buttons.querySelectorAll("button").forEach((b) => { b.disabled = true; });
      try {
        await api("/api/answer", { id: event.id, answer });
      } catch (error) {
        // Only the prompt that is still open may be answered again.
        if (openPrompt !== event.id || box.hidden) return;
        $("prompt-error").textContent = `提交失败：${error.message}`;
        buttons.querySelectorAll("button").forEach((b) => { b.disabled = false; });
      }
    });
    buttons.appendChild(button);
  }
  box.scrollIntoView({ block: "nearest" });
  if (isNew && buttons.firstElementChild) buttons.firstElementChild.focus({ preventScroll: true });
}

function renderSummary(event) {
  openPrompt = null;
  $("prompt").hidden = true;
  clearInterval(elapsedTimer);
  setProgress(1);
  const flashing = mode === "flash";
  const verdictText = (flashing
    ? { PASS: "烧录成功", FAIL: "烧录失败", ABORTED: "已中止" }
    : { PASS: "合格", FAIL: "不合格", ABORTED: "已中止" })[event.verdict] || event.verdict;
  $("verdict").className = `verdict ${event.verdict}`;
  const seconds = Math.round(event.duration_s);
  $("elapsed").textContent = `用时 ${Math.floor(seconds / 60)}:${String(seconds % 60).padStart(2, "0")}`;
  $("verdict").innerHTML = `${escapeHtml(verdictText)}<small>用时 ${Math.floor(seconds / 60)} 分 ${seconds % 60} 秒</small>`;
  const c = event.counts;
  $("counts").innerHTML = COUNT_NAMES.map(([key, name]) =>
    `<div class="${c[key] ? `n-${key}` : ""}"><dt>${name}</dt><dd>${c[key]}</dd></div>`).join("");
  const list = (kind, title, entries) => entries.length ? `<div class="${kind}"><h3>${title}</h3><ul>` +
    entries.map((e) => `<li><b>${escapeHtml(e.step)}</b>${escapeHtml(e.message)}</li>`).join("") + "</ul></div>" : "";
  $("failures").innerHTML = list("fails", `失败项 ${event.failures.length}`, event.failures) +
    list("warns", `警告 ${event.warnings.length}`, event.warnings);
  $("report-dir").textContent = event.report_error
    ? `${event.report_dir}（${event.report_error}）` : event.report_dir;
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
// A barcode scanner ends the code with Enter: scanning a board starts its check.
$("label").addEventListener("keydown", (event) => {
  if (event.key === "Enter" && !$("start").disabled) start();
});
$("flash-start").addEventListener("click", startFlash);
$("choose-bundle").addEventListener("click", chooseBundle);
document.querySelectorAll(".refresh").forEach((button) => button.addEventListener("click",
  () => refreshPorts().catch((e) => { $(mode === "flash" ? "flash-start-error" : "start-error").textContent = e.message; })));
document.querySelectorAll(".tab").forEach((tab) => tab.addEventListener("click", () => {
  if ($("tabs").classList.contains("locked")) return;
  setMode(tab.dataset.mode);
  show("setup");
}));
$("stop").addEventListener("click", async () => {
  const run = runStarted;
  $("stop").disabled = true;
  try {
    await api("/api/stop", {});
    // The run may have finished, or another started, while the request was out.
    if (runStarted === run && !$("progress-block").hidden) $("current").textContent = "正在停止…";
  } catch (error) {
    // Offer Stop again only while the same run is still in progress.
    if (runStarted !== run || $("progress-block").hidden) return;
    $("current").textContent = `停止失败：${error.message}`;
    $("stop").disabled = false;
  }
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
  document.body.innerHTML = "<div class='closed'><h2>测试程序已关闭</h2><p>可以关闭此页面。再次使用请重新启动测试程序。</p></div>";
});

renderWiring();
loadState().then(() => {
  setMode((state.settings && state.settings.mode) || "test");
  show("setup");
  connectEvents();
}).catch((error) => {
  $("state-error").hidden = false;
  $("state-error").textContent = `无法连接测试程序：${error.message}`;
});
