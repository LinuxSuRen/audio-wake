const $ = (id) => document.getElementById(id);

const els = {
  status: $("status"),
  statusText: $("statusText"),
  toggleBtn: $("toggleBtn"),
  pulse: $("pulse"),
  heroTitle: $("heroTitle"),
  heroText: $("heroText"),
  promptBtn: $("promptBtn"),
  clearBtn: $("clearBtn"),
  logs: $("logs"),
  logCount: $("logCount"),
  wakeWord: $("wakeWord"),
  keywordBtn: $("keywordBtn"),
  keywordLine: $("keywordLine"),
  saveBtn: $("saveBtn"),
  semanticSaveBtn: $("semanticSaveBtn"),
  settingsFieldset: $("settingsFieldset"),
  waitSec: $("waitSec"),
  silenceSec: $("silenceSec"),
  maxSpeechSec: $("maxSpeechSec"),
  voiceThreshold: $("voiceThreshold"),
  keywordsThreshold: $("keywordsThreshold"),
  readyPrompt: $("readyPrompt"),
  kwsDir: $("kwsDir"),
  asrDir: $("asrDir"),
  ttsDir: $("ttsDir"),
  ttsEngine: $("ttsEngine"),
  ttsOnlineUrl: $("ttsOnlineUrl"),
  ttsOnlineModel: $("ttsOnlineModel"),
  ttsOnlineVoice: $("ttsOnlineVoice"),
  ttsOnlineApiKey: $("ttsOnlineApiKey"),
  keywordsFile: $("keywordsFile"),
  promptFile: $("promptFile"),
  keywordRaw: $("keywordRaw"),
  keywordRawBtn: $("keywordRawBtn"),
  intentMode: $("intentMode"),
  llmUrl: $("llmUrl"),
  llmModel: $("llmModel"),
  llmApiKey: $("llmApiKey"),
  llmTimeoutSec: $("llmTimeoutSec"),
  llmMaxTools: $("llmMaxTools"),
  intentRules: $("intentRules"),
  mcpAutoRun: $("mcpAutoRun"),
  mcpServers: $("mcpServers"),
  mcpRefreshBtn: $("mcpRefreshBtn"),
  llmTestBtn: $("llmTestBtn"),
  toolCount: $("toolCount"),
  intentPhase: $("intentPhase"),
  intentTime: $("intentTime"),
  intentDetail: $("intentDetail"),
  intentTools: $("intentTools"),
  quitBtn: $("quitBtn"),
  toast: $("toast"),
};

const STATUS_META = {
  idle: { label: "未启动", title: "准备就绪" },
  loading: { label: "加载模型", title: "正在加载模型…" },
  listening: { label: "监听唤醒词", title: "正在等待「小派」" },
  prompt: { label: "播放提示音", title: "已唤醒" },
  speaking: { label: "语音播报", title: "正在播报…" },
  waiting: { label: "等待说话", title: "请说…" },
  hearing: { label: "正在聆听", title: "我在听" },
  recognizing: { label: "识别中", title: "正在识别…" },
  stopping: { label: "正在停止", title: "正在停止…" },
  error: { label: "出错", title: "出了点问题" },
};

const LOG_META = {
  wake: { icon: "✦", label: "唤醒" },
  speech: { icon: "“", label: "识别" },
  intent: { icon: "?", label: "理解" },
  tool: { icon: "→", label: "工具" },
  info: { icon: "·", label: "状态" },
  error: { icon: "!", label: "错误" },
};

const VISIBLE_LOG_COUNT = 10;

let state = null;
let configInitialized = false;
let renderedLogId = 0;
let toastTimer = null;
let keywordRawDirty = false;
let serversDirty = false;
let rulesDirty = false;

function applyState(next) {
  state = next;
  renderStatus(next);
  renderControls(next);
  renderLogs(next.logs || []);

  renderIntent(next);

  if (!configInitialized) {
    fillConfig(next.config);
    configInitialized = true;
  }

  if (document.activeElement !== els.wakeWord) {
    els.wakeWord.value = next.config.wakeWord || "";
  }
  els.keywordLine.textContent = next.keywords || "—";
  if (!keywordRawDirty && document.activeElement !== els.keywordRaw) {
    els.keywordRaw.value = next.keywordRaw || "";
  }
  if (!serversDirty && document.activeElement !== els.mcpServers) {
    els.mcpServers.value = JSON.stringify(next.config.mcpServers || [], null, 2);
  }
  if (!rulesDirty && document.activeElement !== els.intentRules) {
    els.intentRules.value = JSON.stringify(next.config.intentRules || [], null, 2);
  }
}

function renderIntent(s) {
  const it = s.intent || {};
  const tools = it.tools || [];
  els.toolCount.textContent = `${tools.length} 工具`;

  const mode = (s.config && s.config.intentMode) || "off";
  let phase = "未启用";
  if (mode !== "off") {
    const phases = { calling: "正在执行…", analyzing: "正在整理回答…" };
    phase = it.busy ? (phases[it.phase] || "正在理解…") : "待命";
  }
  if (it.lastError) phase = "上次出错";
  els.intentPhase.textContent = phase;
  els.intentTime.textContent = it.lastAt || "";

  const source =
    it.source === "rule" ? (it.rule ? `规则·${it.rule}` : "规则") : it.source === "llm" ? "模型" : "";
  let detail = intentDetailForMode(mode);
  if (it.lastError) {
    detail = it.lastError;
  } else if (it.lastTool) {
    detail = `${source ? `[${source}] ` : ""}${it.lastTool} ${it.lastArgs || ""}`;
    if (it.lastResult) detail += ` → ${it.lastResult}`;
  } else if (it.lastText) {
    detail = `“${it.lastText}” → ${it.lastResult || "没有匹配的意图"}`;
  }
  els.intentDetail.textContent = detail;

  els.intentTools.innerHTML = tools
    .map(
      (t) => `<div class="tool-item" title="${escapeHtml(t.args || "")}">
        <code>${escapeHtml(t.name)}</code>
        <span>${escapeHtml(t.description || "")}</span>
      </div>`
    )
    .join("");
}

function intentDetailForMode(mode) {
  switch (mode) {
    case "rules":
      return "只按「意图规则」匹配 MCP 工具或本地命令，不调用大模型。";
    case "llm":
      return "全部交给大模型选择工具，需要模型服务可用；大模型不会执行本地命令。";
    case "hybrid":
      return "先匹配「意图规则」，未命中再交给大模型；本地命令只能由规则触发。";
    default:
      return "语义理解已关闭，只做唤醒和语音识别。";
  }
}

function renderStatus(s) {
  const meta = STATUS_META[s.status] || STATUS_META.idle;
  els.status.className = `status ${s.status}`;
  els.statusText.textContent = s.status === "idle" && s.testing ? "试听中" : meta.label;
  els.heroTitle.textContent = meta.title;
  els.heroText.textContent = s.statusTip || "";

  const active = ["listening", "prompt", "speaking", "waiting", "hearing", "recognizing"].includes(s.status);
  const hot = ["waiting", "hearing"].includes(s.status);
  els.pulse.classList.toggle("active", active);
  els.pulse.classList.toggle("hot", hot);
  document.body.classList.toggle("running", Boolean(s.running));
}

function renderControls(s) {
  const busy = s.testing || s.status === "loading" || s.status === "stopping";
  if (s.running) {
    els.toggleBtn.textContent = s.status === "stopping" ? "正在停止…" : "停止监听";
    els.toggleBtn.classList.add("stop");
    els.toggleBtn.disabled = s.status === "stopping";
  } else {
    els.toggleBtn.textContent = s.status === "error" ? "重新开始" : "开始监听";
    els.toggleBtn.classList.remove("stop");
    els.toggleBtn.disabled = Boolean(s.testing || s.status === "stopping");
  }

  const lockSettings = s.running || s.testing;
  els.settingsFieldset.disabled = lockSettings;
  els.readyPrompt.disabled = lockSettings;
  els.saveBtn.disabled = lockSettings;
  els.semanticSaveBtn.disabled = lockSettings;
  els.keywordBtn.disabled = lockSettings;
  els.wakeWord.disabled = lockSettings;
  els.keywordRaw.disabled = lockSettings;
  els.keywordRawBtn.disabled = lockSettings;
  els.ttsDir.disabled = lockSettings;
  els.ttsEngine.disabled = lockSettings;
  els.ttsOnlineUrl.disabled = lockSettings;
  els.ttsOnlineModel.disabled = lockSettings;
  els.ttsOnlineVoice.disabled = lockSettings;
  els.ttsOnlineApiKey.disabled = lockSettings;
  els.promptBtn.disabled = lockSettings;
  els.intentMode.disabled = lockSettings;
  els.llmUrl.disabled = lockSettings;
  els.llmModel.disabled = lockSettings;
  els.llmApiKey.disabled = lockSettings;
  els.llmTimeoutSec.disabled = lockSettings;
  els.llmMaxTools.disabled = lockSettings;
  els.intentRules.disabled = lockSettings;
  els.mcpAutoRun.disabled = lockSettings;
  els.mcpServers.disabled = lockSettings;
  els.mcpRefreshBtn.disabled = lockSettings;
  els.llmTestBtn.disabled = lockSettings;
  els.quitBtn.disabled = s.status === "stopping";
  els.toggleBtn.title = busy ? "请稍候" : "";
}

function fillConfig(c) {
  if (!c) return;
  els.wakeWord.value = c.wakeWord || "";
  els.waitSec.value = msToSec(c.waitMs);
  els.silenceSec.value = msToSec(c.silenceMs);
  els.maxSpeechSec.value = msToSec(c.maxSpeechMs);
  els.voiceThreshold.value = c.voiceThreshold;
  els.keywordsThreshold.value = c.keywordsThreshold;
  els.readyPrompt.checked = c.readyPrompt !== false;
  els.kwsDir.value = c.kwsDir || "";
  els.asrDir.value = c.asrDir || "";
  els.ttsDir.value = c.ttsDir || "";
  els.ttsEngine.value = c.ttsEngine || "sherpa";
  els.ttsOnlineUrl.value = c.ttsOnlineUrl || "";
  els.ttsOnlineModel.value = c.ttsOnlineModel || "";
  els.ttsOnlineVoice.value = c.ttsOnlineVoice || "";
  els.ttsOnlineApiKey.value = c.ttsOnlineApiKey || "";
  els.keywordsFile.value = c.keywordsFile || "";
  els.promptFile.value = c.promptFile || "";
  els.intentMode.value = c.intentMode || "off";
  els.llmUrl.value = c.llmUrl || "";
  els.llmModel.value = c.llmModel || "";
  els.llmApiKey.value = c.llmApiKey || "";
  els.llmTimeoutSec.value = msToSec(c.llmTimeoutMs);
  els.llmMaxTools.value = c.llmMaxTools || 12;
  els.intentRules.value = JSON.stringify(c.intentRules || [], null, 2);
  els.mcpAutoRun.checked = c.mcpAutoRun !== false;
  els.mcpServers.value = JSON.stringify(c.mcpServers || [], null, 2);
}

function msToSec(ms) {
  const n = Number(ms || 0) / 1000;
  return String(Number(n.toFixed(2)));
}

function secToMs(value) {
  return Math.round(Number(value || 0) * 1000);
}

function renderLogs(logs) {
  const latest = logs.length ? logs[logs.length - 1].id : 0;
  els.logCount.textContent = String(logs.length);
  if (latest === renderedLogId && !(logs.length === 0 && els.logs.querySelector(".log-item"))) {
    return;
  }
  renderedLogId = latest;

  if (!logs.length) {
    els.logs.innerHTML = `
      <div class="empty">
        <div class="empty-icon">···</div>
        <p>还没有记录</p>
        <span>开始监听并说「小派」试试</span>
      </div>`;
    resizeLogViewport();
    return;
  }

  els.logs.innerHTML = logs
    .map((log) => {
      const meta = LOG_META[log.kind] || LOG_META.info;
      return `
        <div class="log-item ${escapeAttr(log.kind)}">
          <div class="log-icon">${escapeHtml(meta.icon)}</div>
          <div class="log-body">
            <div class="log-meta">
              <span class="log-kind">${escapeHtml(meta.label)}</span>
              <span>${escapeHtml(log.time || "")}</span>
            </div>
            <div class="log-text">${escapeHtml(log.text || "")}</div>
          </div>
        </div>`;
    })
    .join("");
  resizeLogViewport();
}

function resizeLogViewport() {
  const items = Array.from(els.logs.querySelectorAll(".log-item")).slice(-VISIBLE_LOG_COUNT);
  if (!items.length) {
    els.logs.style.removeProperty("max-height");
    return;
  }
  const height = items.reduce((sum, item) => sum + item.getBoundingClientRect().height, 0);
  els.logs.style.maxHeight = `${height}px`;
  els.logs.scrollTop = els.logs.scrollHeight;
}

new ResizeObserver(resizeLogViewport).observe(els.logs);

async function api(path, body) {
  const res = await fetch(path, {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(body || {}),
  });
  let data = {};
  try {
    data = await res.json();
  } catch (_) {
    // ignore empty body
  }
  if (!res.ok) {
    throw new Error(data.error || `请求失败 (${res.status})`);
  }
  return data;
}

function collectConfig() {
  if (!state) throw new Error("界面还没准备好，请稍后再试");
  return {
    ...state.config,
    waitMs: secToMs(els.waitSec.value),
    silenceMs: secToMs(els.silenceSec.value),
    maxSpeechMs: secToMs(els.maxSpeechSec.value),
    voiceThreshold: Number(els.voiceThreshold.value),
    keywordsThreshold: Number(els.keywordsThreshold.value),
    readyPrompt: els.readyPrompt.checked,
    kwsDir: els.kwsDir.value.trim(),
    asrDir: els.asrDir.value.trim(),
    ttsDir: els.ttsDir.value.trim(),
    ttsEngine: els.ttsEngine.value,
    ttsOnlineUrl: els.ttsOnlineUrl.value.trim(),
    ttsOnlineModel: els.ttsOnlineModel.value.trim(),
    ttsOnlineVoice: els.ttsOnlineVoice.value.trim(),
    ttsOnlineApiKey: els.ttsOnlineApiKey.value.trim(),
    keywordsFile: els.keywordsFile.value.trim(),
    promptFile: els.promptFile.value.trim(),
    intentMode: els.intentMode.value,
    intentRules: parseIntentRules(),
    llmUrl: els.llmUrl.value.trim(),
    llmModel: els.llmModel.value.trim(),
    llmApiKey: els.llmApiKey.value.trim(),
    llmTimeoutMs: secToMs(els.llmTimeoutSec.value),
    llmMaxTools: Number(els.llmMaxTools.value),
    mcpAutoRun: els.mcpAutoRun.checked,
    mcpServers: parseMCPServers(),
  };
}

function parseMCPServers() {
  const raw = els.mcpServers.value.trim();
  if (!raw) return [];
  let value;
  try {
    value = JSON.parse(raw);
  } catch (err) {
    throw new Error(`MCP 服务器 JSON 格式错误: ${err.message}`);
  }
  if (value && !Array.isArray(value) && typeof value === "object" && "mcpServers" in value) {
    value = value.mcpServers;
  }
  if (Array.isArray(value)) return value;
  if (!value || typeof value !== "object") {
    throw new Error("MCP 服务器需要是数组或以服务器名为键的对象");
  }
  return Object.entries(value).map(([name, server]) => {
    if (!server || typeof server !== "object" || Array.isArray(server)) {
      throw new Error(`MCP 服务器 ${name} 配置需要是一个对象`);
    }
    return { ...server, name: server.name || name };
  });
}

function parseIntentRules() {
  const raw = els.intentRules.value.trim();
  if (!raw) return [];
  let list;
  try {
    list = JSON.parse(raw);
  } catch (err) {
    throw new Error(`意图规则 JSON 格式错误: ${err.message}`);
  }
  if (!Array.isArray(list)) {
    throw new Error("意图规则需要是一个 JSON 数组");
  }
  return list;
}

function showToast(message, isError) {
  clearTimeout(toastTimer);
  els.toast.textContent = message;
  els.toast.className = `toast show${isError ? " error" : ""}`;
  toastTimer = setTimeout(() => {
    els.toast.className = "toast";
  }, 3200);
}

async function toggleListening() {
  els.toggleBtn.disabled = true;
  try {
    if (state && state.running) {
      await api("/api/stop");
      showToast("已停止监听");
    } else {
      await api("/api/start");
      showToast("正在启动…");
    }
  } catch (err) {
    showToast(err.message, true);
  } finally {
    if (state) renderControls(state);
  }
}

els.toggleBtn.addEventListener("click", toggleListening);

els.promptBtn.addEventListener("click", async () => {
  els.promptBtn.disabled = true;
  try {
    await api("/api/prompt");
    showToast("提示音已播放");
  } catch (err) {
    showToast(err.message, true);
  } finally {
    if (state) renderControls(state);
  }
});

els.clearBtn.addEventListener("click", async () => {
  try {
    await api("/api/logs/clear");
    renderedLogId = -1;
    showToast("记录已清空");
  } catch (err) {
    showToast(err.message, true);
  }
});

els.keywordBtn.addEventListener("click", async () => {
  const word = els.wakeWord.value.trim();
  if (!word) {
    showToast("请先输入唤醒词", true);
    els.wakeWord.focus();
    return;
  }
  els.keywordBtn.disabled = true;
  try {
    const data = await api("/api/keywords", { word });
    keywordRawDirty = false;
    showToast(`已生成关键词：${data.line}`);
  } catch (err) {
    showToast(err.message, true);
  } finally {
    if (state) renderControls(state);
  }
});

els.keywordRaw.addEventListener("input", () => {
  keywordRawDirty = true;
});

els.mcpServers.addEventListener("input", () => {
  serversDirty = true;
});

els.intentRules.addEventListener("input", () => {
  rulesDirty = true;
});

els.mcpRefreshBtn.addEventListener("click", async () => {
  els.mcpRefreshBtn.disabled = true;
  try {
    const data = await api("/api/mcp/refresh");
    showToast(data.message);
  } catch (err) {
    showToast(err.message, true);
  } finally {
    if (state) renderControls(state);
  }
});

els.llmTestBtn.addEventListener("click", async () => {
  els.llmTestBtn.disabled = true;
  try {
    const data = await api("/api/llm/test", {
      llmUrl: els.llmUrl.value.trim(),
      llmModel: els.llmModel.value.trim(),
      llmApiKey: els.llmApiKey.value.trim(),
      llmTimeoutMs: secToMs(els.llmTimeoutSec.value),
    });
    showToast(data.message);
  } catch (err) {
    showToast(err.message, true);
  } finally {
    if (state) renderControls(state);
  }
});

els.keywordRawBtn.addEventListener("click", async () => {
  const content = els.keywordRaw.value.trim();
  if (!content) {
    showToast("关键词内容不能为空", true);
    return;
  }
  els.keywordRawBtn.disabled = true;
  try {
    const data = await api("/api/keywords/raw", { content });
    keywordRawDirty = false;
    showToast(`关键词已保存：${data.line}`);
  } catch (err) {
    showToast(err.message, true);
  } finally {
    if (state) renderControls(state);
  }
});

async function saveSettings() {
  let cfg;
  try {
    cfg = collectConfig();
  } catch (err) {
    showToast(err.message, true);
    return;
  }
  els.saveBtn.disabled = true;
  els.semanticSaveBtn.disabled = true;
  try {
    const data = await api("/api/settings", cfg);
    fillConfig(data.config || cfg);
    keywordRawDirty = false;
    serversDirty = false;
    rulesDirty = false;
    showToast("设置已保存");
  } catch (err) {
    showToast(err.message, true);
  } finally {
    if (state) renderControls(state);
  }
}

els.saveBtn.addEventListener("click", saveSettings);
els.semanticSaveBtn.addEventListener("click", saveSettings);

els.quitBtn.addEventListener("click", async () => {
  if (!confirm("确定要退出小派吗？正在监听也会停止。")) return;
  try {
    await api("/api/quit");
    document.body.innerHTML = `
      <div style="height:100vh;display:grid;place-items:center;color:#8c9aad;font-family:-apple-system,sans-serif">
        <div style="text-align:center">
          <div style="font-size:26px;color:#e9eef6;margin-bottom:8px">小派已退出</div>
          <div>可以关闭这个页面了</div>
        </div>
      </div>`;
  } catch (err) {
    showToast(err.message, true);
  }
});

function escapeHtml(value) {
  return String(value)
    .replaceAll("&", "&amp;")
    .replaceAll("<", "&lt;")
    .replaceAll(">", "&gt;")
    .replaceAll('"', "&quot;")
    .replaceAll("'", "&#39;");
}

function escapeAttr(value) {
  return String(value).replace(/[^a-z0-9_-]/gi, "");
}

fetch("/api/state")
  .then((res) => res.json())
  .then(applyState)
  .catch(() => showToast("无法连接后端", true));

const events = new EventSource("/api/events");
events.onmessage = (event) => {
  try {
    const msg = JSON.parse(event.data);
    if (msg.type === "state" && msg.state) applyState(msg.state);
  } catch (_) {
    // ignore malformed events
  }
};
