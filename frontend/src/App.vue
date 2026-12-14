<script setup>
import { computed, nextTick, onBeforeUnmount, onMounted, reactive, ref, watch } from "vue";

const state = ref(null);
const config = reactive({});
const page = ref("front");
const theme = ref(localStorage.getItem("xiao-pai-theme") || "dark");
const tab = ref("wake");
const selectedLLMProvider = ref("");
const toast = ref("");
const toastError = ref(false);
const closed = ref(false);
const keywordRaw = ref("");
const wakeWord = ref("");
const rules = ref("[]");
const serversRaw = ref("[]");
const servers = ref([]);
const serversError = ref("");
const recommendations = ref([]);
const recommendationsError = ref("");
const models = ref([]);
const manualModel = ref(false);
const modelsStatus = ref("选择服务商并填写 API Key 后可获取模型列表；自定义服务需填写地址，也可手动输入模型名称。");
const memory = ref(null);
const memoryError = ref("");
const memoryDraft = ref("");
const memoryFacts = ref([]);
const memoryDirty = ref(false);
const speakers = ref([]);
const selectedSpeaker = ref("legacy");
const profileNames = reactive({});
const history = ref([]);
const historyMore = ref(false);
const skillsInfo = ref(null);
const skillsError = ref("");
const selectedSkill = ref(null);
const skillDialog = ref(null);
const logsElement = ref(null);
const wakeDirty = ref(false);
const rawDirty = ref(false);
const rulesDirty = ref(false);
const serversDirty = ref(false);
const busyAction = ref(false);
let modelKeyEditedFor = null;
let modelRequest = 0;
let modelTimer;
let memoryRequest = 0;
let toastTimer;
let events;
let observer;

const llmProviders = [
  { id: "qwen", label: "千问（阿里云百炼）", url: "https://maas.qianwenaiapi.com/compatible-mode/v1" },
  { id: "deepseek", label: "DeepSeek", url: "https://api.deepseek.com" },
  { id: "zhipu", label: "智谱 AI", url: "https://open.bigmodel.cn/api/paas/v4" },
  { id: "moonshot", label: "月之暗面（Kimi）", url: "https://api.moonshot.cn/v1" },
  { id: "siliconflow", label: "硅基流动", url: "https://api.siliconflow.cn/v1" },
  { id: "volcengine", label: "火山引擎（火山方舟）", url: "https://ark.cn-beijing.volces.com/api/v3" },
  { id: "openai", label: "OpenAI", url: "https://api.openai.com/v1" },
];
const defaultLLMURL = "http://127.0.0.1:8080";
const tabs = [
  { id: "wake", label: "唤醒与识别" },
  { id: "semantic", label: "语义与模型" },
  { id: "mcp", label: "MCP 工具" },
  { id: "skills", label: "Skills" },
  { id: "files", label: "语音与文件" },
  { id: "speakers", label: "声纹与身份" },
  { id: "memory", label: "个人记忆" },
  { id: "logs", label: "运行日志" },
];
const statusMeta = {
  idle: ["未启动", "准备就绪"], loading: ["加载模型", "正在加载模型…"],
  listening: ["监听唤醒词", "正在等待唤醒词"], prompt: ["播放提示音", "已唤醒"],
  speaking: ["语音播报", "正在播报…"], waiting: ["等待说话", "请说…"],
  hearing: ["正在聆听", "我在听"], recognizing: ["识别中", "正在识别…"],
  stopping: ["正在停止", "正在停止…"], error: ["出错", "出了点问题"],
};
const logMeta = {
  wake: ["✦", "唤醒"], speech: ["“", "用户"], assistant: ["·", "小派"], intent: ["?", "理解"],
  tool: ["→", "工具"], info: ["·", "状态"], error: ["!", "错误"],
};
const status = computed(() => statusMeta[state.value?.status] || statusMeta.idle);
const locked = computed(() => !state.value || state.value.running || state.value.testing);
const mcpLocked = computed(() => !state.value || state.value.testing);
const modelSelection = computed({
  get() {
    return !manualModel.value && models.value.includes(config.llmModel) ? config.llmModel : "__manual__";
  },
  set(value) {
    if (value === "__manual__") {
      manualModel.value = true;
      return;
    }
    config.llmModel = value;
    manualModel.value = false;
  },
});
const logs = computed(() => (state.value?.logs || []).slice().reverse());
const conversation = computed(() => (state.value?.conversation || []).slice().reverse());
const tools = computed(() => state.value?.intent?.tools || []);

function notify(message, error = false) {
  clearTimeout(toastTimer);
  toast.value = message;
  toastError.value = error;
  toastTimer = setTimeout(() => { toast.value = ""; }, 3200);
}

async function api(path, body) {
  const res = await fetch(path, body === undefined ? undefined : {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(body),
  });
  const data = await res.json();
  if (!res.ok) throw new Error(data.error || `请求失败 (${res.status})`);
  return data;
}

function fillConfig(c) {
  Object.assign(config, c, {
    waitSec: c.waitMs / 1000, silenceSec: c.silenceMs / 1000,
    maxSpeechSec: c.maxSpeechMs / 1000, llmTimeoutSec: c.llmTimeoutMs / 1000,
  });
  const llmURL = (c.llmUrl || "").trim().replace(/\/+$/, "");
  selectedLLMProvider.value = llmProviders.find((provider) => provider.url.replace(/\/+$/, "") === llmURL)?.id ||
    (llmURL && llmURL !== defaultLLMURL ? "custom" : "");
  manualModel.value = models.value.length > 0 && !models.value.includes(c.llmModel);
  if (!wakeDirty.value) wakeWord.value = c.wakeWord || "";
  rules.value = JSON.stringify(c.intentRules || [], null, 2);
  serversRaw.value = JSON.stringify(c.mcpServers || [], null, 2);
  modelKeyEditedFor = null;
  parseServers();
}

function applyState(next) {
  const first = !state.value;
  state.value = next;
  document.body.classList.toggle("running", Boolean(next.running));
  if (first) fillConfig(next.config);
  if (!wakeDirty.value) wakeWord.value = next.config.wakeWord || "";
  if (!rawDirty.value) keywordRaw.value = next.keywordRaw || "";
  if (!rulesDirty.value) rules.value = JSON.stringify(next.config.intentRules || [], null, 2);
  if (!serversDirty.value) {
    serversRaw.value = JSON.stringify(next.config.mcpServers || [], null, 2);
    parseServers();
  }
}

function parseServers() {
  try {
    let value = JSON.parse(serversRaw.value || "[]");
    if (value && !Array.isArray(value) && typeof value === "object" && "mcpServers" in value) value = value.mcpServers;
    if (value && !Array.isArray(value) && typeof value === "object") {
      value = Object.entries(value).map(([name, server]) => {
        if (!server || typeof server !== "object" || Array.isArray(server)) throw new Error(`服务器 ${name} 需要是对象`);
        return { ...server, name: server.name || name };
      });
    }
    if (!Array.isArray(value) || value.some((s) => !s || typeof s !== "object" || Array.isArray(s) ||
      (s.args !== undefined && (!Array.isArray(s.args) || s.args.some((arg) => typeof arg !== "string"))))) {
      throw new Error("服务器需要是对象数组，参数需要是字符串数组");
    }
    servers.value = value;
    serversError.value = "";
    return value;
  } catch (err) {
    serversError.value = `MCP 服务器 JSON 错误：${err.message}`;
    servers.value = [];
    return null;
  }
}

function syncServers() {
  serversRaw.value = JSON.stringify(servers.value, null, 2);
  serversDirty.value = true;
}

function changeRawServers() {
  serversDirty.value = true;
  parseServers();
}

function addServer() {
  if (!parseServers()) return notify(serversError.value, true);
  servers.value.push({ name: "", command: "" });
  syncServers();
}

async function saveMCPConfig() {
  const mcpServers = parseServers();
  if (!mcpServers) return notify(serversError.value, true);
  const data = await action("/api/mcp/config", (result) =>
    state.value?.running
      ? "MCP 配置已保存，不会自动重连；说“重新加载 MCP 工具”使服务器和自动执行设置生效。"
      : "MCP 配置已保存。",
  { mcpServers, mcpAutoRun: config.mcpAutoRun });
  if (data) {
    serversDirty.value = false;
    config.mcpServers = data.mcpServers;
    config.mcpAutoRun = data.mcpAutoRun;
    serversRaw.value = JSON.stringify(data.mcpServers || [], null, 2);
    parseServers();
  }
}

async function loadRecommendations() {
  try {
    const data = await api("/api/mcp/recommendations");
    recommendations.value = data.recommendations || [];
    recommendationsError.value = "";
  } catch (err) {
    recommendationsError.value = err.message;
  }
}

async function loadSkills() {
  try {
    skillsInfo.value = await api("/api/skills");
    skillsError.value = "";
  } catch (err) {
    skillsError.value = err.message;
  }
}

async function refreshSkills() {
  const data = await action("/api/skills/refresh", (result) => result.message);
  if (data) skillsInfo.value = data;
}

function showSkillDetails(skill) {
  selectedSkill.value = skill;
  nextTick(() => skillDialog.value?.showModal());
}

function closeSkillDetails() {
  skillDialog.value?.close();
}

function clearSelectedSkill() {
  selectedSkill.value = null;
}

function recommendationAdded(item) {
  return servers.value.some((server) => (server.args || []).includes(item.package));
}

function addRecommendedServer(item) {
  if (!parseServers()) return notify(serversError.value, true);
  if (recommendationAdded(item)) return notify("此服务已在列表中，可检查是否启用。");
  const server = JSON.parse(JSON.stringify(item.config));
  const base = server.name;
  let suffix = 2;
  while (servers.value.some((existing) => existing.name === server.name)) server.name = `${base}${suffix++}`;
  servers.value.push(server);
  syncServers();
  notify("已添加到设置草稿，保存 MCP 配置后生效。");
}

function changeArgs(server, value) {
  server.args = value === "" ? [] : value.split("\n");
  syncServers();
}

async function action(path, success, body = {}) {
  busyAction.value = true;
  try {
    const data = await api(path, body);
    notify(typeof success === "function" ? success(data) : success);
    return data;
  } catch (err) {
    notify(err.message, true);
    return null;
  } finally {
    busyAction.value = false;
  }
}

async function save() {
  try {
    if (!state.value) throw new Error("界面还没准备好");
    const intentRules = JSON.parse(rules.value || "[]");
    if (!Array.isArray(intentRules)) throw new Error("意图规则需要是 JSON 数组");
    const mcpServers = parseServers();
    if (!mcpServers) throw new Error(serversError.value);
    const cfg = {
      ...state.value.config, ...config, intentRules, mcpServers,
      waitMs: Math.round(Number(config.waitSec) * 1000),
      silenceMs: Math.round(Number(config.silenceSec) * 1000),
      maxSpeechMs: Math.round(Number(config.maxSpeechSec) * 1000),
      llmTimeoutMs: Math.round(Number(config.llmTimeoutSec) * 1000),
      voiceThreshold: Number(config.voiceThreshold), keywordsThreshold: Number(config.keywordsThreshold),
      llmMaxTools: Number(config.llmMaxTools),
    };
    const data = await action("/api/settings", "设置已保存", cfg);
    if (data) {
      rulesDirty.value = false;
      serversDirty.value = false;
      fillConfig(data.config);
      if (tab.value === "skills") loadSkills();
    }
  } catch (err) {
    notify(err.message, true);
  }
}

async function saveKeyword() {
  if (!wakeWord.value.trim()) return notify("请先输入唤醒词", true);
  const data = await action("/api/keywords", (d) => `已生成关键词：${d.line}`, { word: wakeWord.value.trim() });
  if (data) {
    wakeDirty.value = false;
    rawDirty.value = false;
  }
}

async function saveRawKeyword() {
  if (!keywordRaw.value.trim()) return notify("关键词内容不能为空", true);
  const data = await action("/api/keywords/raw", (d) => `关键词已保存：${d.line}`, { content: keywordRaw.value.trim() });
  if (data) {
    wakeDirty.value = false;
    rawDirty.value = false;
  }
}

function selectLLMProvider(id) {
  const currentURL = (config.llmUrl || "").trim().replace(/\/+$/, "");
  const provider = llmProviders.find((item) => item.id === id);
  let nextURL = currentURL;
  if (provider) {
    nextURL = provider.url;
    config.llmUrl = provider.url;
  } else if (id === "custom") {
    if (llmProviders.some((item) => item.url.replace(/\/+$/, "") === currentURL)) {
      nextURL = "";
      config.llmUrl = "";
    }
  } else {
    selectedLLMProvider.value = "";
    return;
  }
  selectedLLMProvider.value = id;
  if (nextURL === currentURL) return;
  config.llmModel = "";
  config.llmApiKey = "";
  modelInput("url");
  modelsStatus.value = id === "custom"
    ? "请填写自定义模型服务地址和对应的 API Key。"
    : "服务商已切换，请填写对应的 API Key 后获取模型列表。";
}

function modelInput(key) {
  if (key === "key") modelKeyEditedFor = (config.llmUrl || "").trim();
  modelRequest++;
  clearTimeout(modelTimer);
  models.value = [];
  modelsStatus.value = "地址或密钥已修改，填写完成后将尝试获取模型列表。";
}

function modelChanged(key) {
  clearTimeout(modelTimer);
  if (key === "url" && (config.llmApiKey || "").trim() && modelKeyEditedFor !== (config.llmUrl || "").trim()) {
    modelsStatus.value = "地址已修改；请确认密钥后点击「获取模型列表」，或重新输入密钥。";
    return;
  }
  modelTimer = setTimeout(loadModels, 400);
}

async function loadModels() {
  clearTimeout(modelTimer);
  const request = ++modelRequest;
  if (!config.llmUrl?.trim() || locked.value) return;
  modelsStatus.value = "正在获取模型列表…";
  try {
    const data = await api("/api/llm/models", {
      llmUrl: config.llmUrl.trim(), llmApiKey: (config.llmApiKey || "").trim(),
      llmTimeoutMs: Math.round(Number(config.llmTimeoutSec) * 1000),
    });
    if (request !== modelRequest) return;
    models.value = data.models;
    manualModel.value = !models.value.includes(config.llmModel);
    modelsStatus.value = data.models.length ? `已获取 ${data.models.length} 个模型，可选择或手动输入。` : "服务未返回模型，可手动输入模型名称。";
  } catch (err) {
    if (request !== modelRequest) return;
    models.value = [];
    modelsStatus.value = `获取模型列表失败：${err.message}。可手动输入模型名称。`;
  }
}

async function testModel() {
  await action("/api/llm/test", (d) => d.message, {
    llmUrl: (config.llmUrl || "").trim(), llmModel: (config.llmModel || "").trim(),
    llmApiKey: (config.llmApiKey || "").trim(), llmTimeoutMs: Math.round(Number(config.llmTimeoutSec) * 1000),
  });
}

async function loadMemory() {
  if (memoryDirty.value) return;
  const speakerId = selectedSpeaker.value;
  const request = ++memoryRequest;
  try {
    const current = await api(`/api/memory?speakerId=${encodeURIComponent(speakerId)}`);
    const page = await api(`/api/memory/history?speakerId=${encodeURIComponent(speakerId)}`);
    if (request !== memoryRequest || selectedSpeaker.value !== speakerId) return;
    memory.value = current;
    memoryDraft.value = current.memory;
    memoryFacts.value = current.facts || [];
    history.value = page.items || [];
    historyMore.value = page.more;
    memoryError.value = "";
  } catch (err) {
    if (request === memoryRequest) memoryError.value = err.message;
  }
}

async function loadMoreHistory() {
  const speakerId = selectedSpeaker.value;
  const request = memoryRequest;
  try {
    const before = history.value[history.value.length - 1]?.id;
    if (!before) return;
    const page = await api(`/api/memory/history?speakerId=${encodeURIComponent(speakerId)}&before=${before}`);
    if (request !== memoryRequest || speakerId !== selectedSpeaker.value) return;
    history.value.push(...(page.items || []));
    historyMore.value = page.more;
  } catch (err) {
    if (request === memoryRequest) memoryError.value = err.message;
  }
}

async function editMemory(deleteId = 0) {
  if (!memory.value) return;
  if (deleteId && !confirm("删除这条历史？相关信息可能仍在其他历史或长期记忆中。")) return;
  const body = { version: memory.value.version, speakerId: selectedSpeaker.value };
  if (deleteId) body.deleteId = deleteId;
  else body.memory = memoryDraft.value;
  const data = await action("/api/memory/edit", deleteId ? "历史记录已删除，请检查其他相关内容" : "长期记忆已保存", body);
  if (data) {
    memoryDirty.value = false;
    await loadMemory();
  }
}

async function clearMemory(clearMemoryFile, clearHistory) {
  const subject = clearMemoryFile && clearHistory ? "长期记忆和全部历史" : clearMemoryFile ? "长期记忆" : "全部历史";
  if (!confirm(`确定要清除${subject}吗？此操作无法撤销。`)) return;
  const result = await action("/api/memory/clear", `${subject}已清除`, { speakerId: selectedSpeaker.value, memory: clearMemoryFile, history: clearHistory });
  if (result) {
    memoryDirty.value = false;
    await loadMemory();
  }
}

function selectTab(id) {
  tab.value = id;
  if (id === "speakers" || id === "memory") loadSpeakers();
  if (id === "mcp") loadRecommendations();
  if (id === "skills") loadSkills();
  if (id === "memory") loadMemory();
}

async function loadSpeakers() {
  try {
    const result = await api("/api/speakers");
    speakers.value = result.speakers || [];
    for (const speaker of speakers.value) profileNames[speaker.id] = speaker.name;
  } catch (err) {
    notify(err.message, true);
  }
}

async function editSpeaker(speaker, remove = false) {
  if (remove && !confirm(`删除 ${speaker.name} 的声纹、长期记忆和全部历史？此操作无法撤销。`)) return;
  const result = await action("/api/speakers/edit", remove ? "声纹及个人数据已删除" : "姓名已更新", {
    id: speaker.id, name: profileNames[speaker.id], delete: remove,
  });
  if (result) {
    if (remove && selectedSpeaker.value === speaker.id) {
      selectedSpeaker.value = "legacy";
      memoryDirty.value = false;
      memory.value = null;
      history.value = [];
    }
    await loadSpeakers();
  }
}

async function selectMemorySpeaker(event) {
  if (memoryDirty.value && !confirm("切换档案将放弃未保存的记忆修改，是否继续？")) {
    event.target.value = selectedSpeaker.value;
    return;
  }
  selectedSpeaker.value = event.target.value;
  memoryDirty.value = false;
  memory.value = null;
  history.value = [];
  await loadMemory();
}

function showPage(next) {
  page.value = next;
  nextTick(() => document.getElementById(next === "front" ? "settings-button" : "back-button")?.focus());
  window.scrollTo(0, 0);
}

function tabKey(event, index) {
  let next;
  if (event.key === "ArrowRight") next = (index + 1) % tabs.length;
  else if (event.key === "ArrowLeft") next = (index - 1 + tabs.length) % tabs.length;
  else if (event.key === "Home") next = 0;
  else if (event.key === "End") next = tabs.length - 1;
  else return;
  event.preventDefault();
  selectTab(tabs[next].id);
  nextTick(() => document.getElementById(`tab-${tabs[next].id}`)?.focus());
}

function resizeLogs() {
  const element = logsElement.value;
  if (!element || page.value !== "front") return;
  // 最新记录在最上面：高度按最新的 10 条计算，滚动条停在顶部。
  const items = Array.from(element.querySelectorAll(".log-item")).slice(0, 10);
  element.style.maxHeight = items.length ? `${items.reduce((sum, item) => sum + item.getBoundingClientRect().height, 0)}px` : "";
  element.scrollTop = 0;
}

watch(theme, value => {
  document.documentElement.dataset.theme = value;
  localStorage.setItem("xiao-pai-theme", value);
}, { immediate: true });

watch(conversation, () => nextTick(resizeLogs));
watch(page, () => nextTick(resizeLogs));

onMounted(async () => {
  try {
    applyState(await api("/api/state"));
  } catch (err) {
    notify(`无法连接后端：${err.message}`, true);
  }
  events = new EventSource("/api/events");
  events.onmessage = (event) => {
    try {
      const msg = JSON.parse(event.data);
      if (msg.type === "state" && msg.state) applyState(msg.state);
    } catch (err) {
      notify(`状态更新格式错误：${err.message}`, true);
    }
  };
  if (logsElement.value) {
    observer = new ResizeObserver(resizeLogs);
    observer.observe(logsElement.value);
  }
});
onBeforeUnmount(() => {
  events?.close();
  observer?.disconnect();
  clearTimeout(toastTimer);
  clearTimeout(modelTimer);
});
</script>

<template>
  <div v-if="closed" class="closed-message">小派已退出，可以关闭这个页面了。</div>
  <div v-else class="app">
    <header class="topbar">
      <div class="brand"><img class="logo" src="/logo.svg" alt="小派 logo" width="46" height="46"><div><h1>小派</h1><p>离线语音助手</p></div></div>
      <div class="top-actions">
        <div :class="['status', state?.status || 'idle']"><span class="dot"></span><span>{{ state?.testing && state?.status === 'idle' ? '试听中' : status[0] }}</span></div>
        <button class="primary" :class="{ stop: state?.running }" :disabled="!state || busyAction || state?.testing || state?.status === 'stopping'" @click="action(state?.running ? '/api/stop' : '/api/start', state?.running ? '已停止监听' : '正在启动…')">{{ state?.running ? '停止监听' : state?.status === 'error' ? '重新开始' : '开始监听' }}</button>
        <button class="ghost icon-btn" :aria-label="theme === 'dark' ? '切换到亮色主题' : '切换到暗色主题'" :title="theme === 'dark' ? '切换到亮色主题' : '切换到暗色主题'" @click="theme = theme === 'dark' ? 'light' : 'dark'">{{ theme === 'dark' ? '☀' : '🌙' }}</button>
        <button v-if="page === 'front'" id="settings-button" class="ghost icon-btn" aria-label="打开设置" title="打开设置" @click="showPage('settings')">⚙</button>
      </div>
    </header>

    <main v-show="page === 'front'">
      <section class="hero card">
        <div class="pulse" :class="{ active: ['listening','prompt','speaking','waiting','hearing','recognizing'].includes(state?.status), hot: ['waiting','hearing'].includes(state?.status) }">
          <span class="wave w1"></span><span class="wave w2"></span><span class="wave w3"></span>
          <div class="mic"><svg viewBox="0 0 24 24" aria-hidden="true"><rect x="9" y="3" width="6" height="11" rx="3"></rect><path d="M5 11a7 7 0 0 0 14 0M12 18v3M8.5 21h7"></path></svg></div>
        </div>
        <div class="hero-copy"><div class="eyebrow">唤醒词</div><h2>{{ status[1] }}</h2><p>{{ state?.statusTip || '点击「开始监听」，说唤醒词。' }}</p></div>
        <div class="hero-actions"><button class="ghost" :disabled="locked || busyAction" @click="action('/api/prompt', '提示音已播放')">试听提示音</button><button class="ghost" @click="action('/api/conversation/clear', '显示记录已清空')">清空记录</button></div>
      </section>
      <section class="card logs-card">
        <div class="card-head"><div><h2>对话记录</h2><p class="sub">最新在前，显示最近 10 条；向下滚动查看历史。清空仅影响显示。</p></div><span class="badge">{{ conversation.length }}</span></div>
        <div ref="logsElement" class="logs">
          <div v-if="!conversation.length" class="empty"><div class="empty-icon">···</div><p>还没有记录</p><span>开始监听并说「小派」试试</span></div>
          <div v-for="log in conversation" :key="log.id" class="log-item" :class="log.kind">
            <div class="log-icon">{{ (logMeta[log.kind] || logMeta.info)[0] }}</div>
            <div class="log-body"><div class="log-meta"><span class="log-kind">{{ (logMeta[log.kind] || logMeta.info)[1] }}</span><span v-if="log.speakerName">{{ log.speakerName }}<template v-if="log.speakerId"> · {{ log.speakerId.slice(0, 8) }}</template></span><span>{{ log.time }}</span></div><div class="log-text">{{ log.text }}</div></div>
          </div>
        </div>
      </section>
    </main>

    <main v-show="page === 'settings'">
      <div class="settings-header"><div><button id="back-button" class="ghost" @click="showPage('front')">← 返回前台</button><h2>设置</h2><p class="sub">普通设置需停止监听后保存；MCP 配置可随时保存，监听中不会自动重连。</p></div><button class="secondary" :disabled="locked || busyAction" @click="save">保存全部设置</button></div>
      <div class="settings-nav" role="tablist" aria-label="设置分类">
        <button v-for="(item, index) in tabs" :id="`tab-${item.id}`" :key="item.id" role="tab" :aria-selected="tab === item.id" :aria-controls="`panel-${item.id}`" :tabindex="tab === item.id ? 0 : -1" @click="selectTab(item.id)" @keydown="tabKey($event, index)">{{ item.label }}</button>
      </div>
      <div class="settings-layout">
        <div v-show="tab === 'wake'" id="panel-wake" class="side" role="tabpanel" aria-labelledby="tab-wake" tabindex="0">
          <section class="card"><div class="card-head"><div><h2>唤醒词</h2><p class="sub">中文，2～4 个字效果最好</p></div></div>
            <div class="inline-field"><input v-model="wakeWord" :disabled="locked" maxlength="12" placeholder="小派" @input="wakeDirty = true"><button class="secondary" :disabled="locked || busyAction" @click="saveKeyword">生成并保存</button></div>
            <div class="keyword-line"><span>关键词</span><code>{{ state?.keywords || '—' }}</code></div><p class="hint">修改后需要重新开始监听才会生效。</p>
          </section>
          <section class="card"><div class="card-head"><div><h2>识别设置</h2><p class="sub">调整等待、录音和灵敏度</p></div></div>
            <fieldset class="settings-grid" :disabled="locked">
              <label>等待开口<span class="input-unit"><input v-model.number="config.waitSec" type="number" step="0.5" min="1" max="60"><em>秒</em></span></label>
              <label>静音结束<span class="input-unit"><input v-model.number="config.silenceSec" type="number" step="0.1" min="0.2" max="10"><em>秒</em></span></label>
              <label>最长说话<span class="input-unit"><input v-model.number="config.maxSpeechSec" type="number" step="1" min="1" max="120"><em>秒</em></span></label>
              <label>人声阈值<input v-model.number="config.voiceThreshold" type="number" step="0.001" min="0.001" max="1"></label>
              <label>唤醒阈值<input v-model.number="config.keywordsThreshold" type="number" step="0.01" min="0.01" max="1"></label>
            </fieldset>
            <p class="hint">数值越大越不容易被环境声触发。</p><label class="switch-row"><input v-model="config.readyPrompt" :disabled="locked" type="checkbox">监听就绪时播放语音提示</label>
          </section>
        </div>

        <div v-show="tab === 'semantic'" id="panel-semantic" class="side" role="tabpanel" aria-labelledby="tab-semantic" tabindex="0">
          <section class="card"><div class="card-head"><div><h2>语义理解与大模型</h2><p class="sub">选择意图解析方式并配置模型服务</p></div></div>
            <fieldset class="semantic-grid" :disabled="locked">
              <label class="wide">意图解析方式<select v-model="config.intentMode"><option value="hybrid">规则优先，大模型兜底</option><option value="rules">仅规则（快速、离线）</option><option value="llm">仅大模型</option><option value="off">关闭</option></select></label>
              <label>模型服务商<select v-model="selectedLLMProvider" @change="selectLLMProvider($event.target.value)"><option value="" disabled>请选择服务商</option><option v-for="provider in llmProviders" :key="provider.id" :value="provider.id">{{ provider.label }}</option><option value="custom">自定义服务</option></select></label>
              <label v-if="selectedLLMProvider === 'custom'">模型服务地址<input v-model="config.llmUrl" type="url" spellcheck="false" placeholder="https://example.com/v1" @input="modelInput('url')" @change="modelChanged('url')"></label>
              <label>模型名称<select v-if="models.length" v-model="modelSelection"><option v-for="model in models" :key="model" :value="model">{{ model }}</option><option value="__manual__">手动输入模型名称</option></select><input v-if="!models.length || modelSelection === '__manual__'" v-model="config.llmModel" autocomplete="off" name="llm-model" spellcheck="false" placeholder="选择或输入模型名称"></label>
              <label>API Key（在线服务）<input v-model="config.llmApiKey" type="password" autocomplete="off" placeholder="本地服务留空" @input="modelInput('key')" @change="modelChanged('key')"></label>
              <label>超时<span class="input-unit"><input v-model.number="config.llmTimeoutSec" type="number" min="1" max="120"><em>秒</em></span></label>
              <label>单次搜索返回数<input v-model.number="config.llmMaxTools" type="number" min="1" max="64"></label>
              <label>单次对话步骤上限<input v-model.number="config.llmMaxSteps" type="number" min="1" max="600"></label>
              <label>模型上下文窗口（tokens）<input v-model.number="config.llmContextTokens" type="number" min="2048" max="1048576"></label>
            </fieldset>
            <p class="hint">工具目录不受此数值限制；模型按需搜索，结果只包含名称和简述，检查后才会提供单个工具的完整 schema。默认最多 60 步，不是最多聊 60 轮。按配置窗口保守估算输入并压缩，包含工具定义和输出预留；不是精确 tokenizer 计数，请按实际模型窗口设置。</p>
            <div class="semantic-actions"><button class="ghost" :disabled="locked" @click="loadModels">获取模型列表</button><button class="ghost" :disabled="locked || busyAction" @click="testModel">测试连接</button></div><p class="hint" role="status">{{ modelsStatus }}</p>
            <div class="raw-keywords"><div class="raw-head">意图规则（JSON）</div><textarea v-model="rules" :disabled="locked" rows="8" spellcheck="false" @input="rulesDirty = true"></textarea><p class="hint">规则按顺序匹配关键词；args 支持 {text}、{rest}、{keyword}。本地命令只能由规则触发。</p></div>
          </section>
        </div>

        <div v-show="tab === 'mcp'" id="panel-mcp" class="side" role="tabpanel" aria-labelledby="tab-mcp" tabindex="0">
          <section class="card"><div class="card-head"><div><h2>MCP 工具</h2><p class="sub">配置服务器并查看发现的工具</p></div><span class="badge">{{ tools.length }} 工具</span></div>
            <div class="raw-keywords"><div class="raw-head">推荐服务</div>
              <p v-if="recommendationsError" class="hint">{{ recommendationsError }} <button class="ghost" @click="loadRecommendations">重试</button></p>
              <div v-for="item in recommendations" :key="item.id" class="tool-item"><strong>{{ item.title }}</strong><code>{{ item.package }}</code><span>{{ item.description }}</span><button class="secondary small" :disabled="mcpLocked || busyAction || recommendationAdded(item)" @click="addRecommendedServer(item)">{{ recommendationAdded(item) ? "已添加" : "添加此服务" }}</button></div>
              <p class="hint">点击只添加配置草稿，不会立即安装或启动。保存后，监听中说“重新加载 MCP 工具”才会连接；停止监听时可测试连接。所有工具会进入本地目录，模型每次只搜索、检查和调用当前任务需要的工具。</p>
            </div>
            <label class="switch-row"><input v-model="config.mcpAutoRun" :disabled="mcpLocked" type="checkbox" @change="serversDirty = true">识别后自动执行工具/命令</label>
            <div class="raw-keywords"><div class="raw-head"><span>服务器</span><button class="secondary small" :disabled="locked || busyAction" @click="action('/api/mcp/refresh', d => d.message)">测试连接</button></div>
              <fieldset :disabled="mcpLocked">
                <p v-if="serversError" class="hint">{{ serversError }}</p>
                <div v-for="(server, index) in servers" :key="index" class="mcp-server"><div class="semantic-grid">
                  <label>名称<input v-model="server.name" placeholder="例如 files" @input="syncServers"></label>
                  <label>HTTP 地址<input v-model="server.url" placeholder="https://..." @input="syncServers"></label>
                  <label>stdio 命令<input v-model="server.command" placeholder="例如 npx" @input="syncServers"></label>
                  <label>stdio 参数（每行一个）<textarea :value="(server.args || []).join('\n')" rows="2" @input="changeArgs(server, $event.target.value)"></textarea></label>
                </div><div class="mcp-server-actions"><label class="switch-row"><input :checked="!server.disabled" type="checkbox" @change="server.disabled = !$event.target.checked; syncServers()">启用</label><button class="ghost" @click="servers.splice(index, 1); syncServers()">移除</button></div></div>
                <button class="ghost" @click="addServer">＋ 添加服务器</button>
              </fieldset>
              <p class="hint">stdio 填命令和参数，HTTP 填地址；高级选项可在 JSON 中编辑。测试连接不替换监听中的工具。</p>
              <details class="mcp-raw"><summary>高级：编辑服务器 JSON <span class="chev">›</span></summary><textarea v-model="serversRaw" :disabled="mcpLocked" rows="6" spellcheck="false" @change="changeRawServers" @input="serversDirty = true"></textarea><p class="hint">可使用 env、dir 和 headers 等选项。</p></details>
              <div class="semantic-actions"><button class="secondary" :disabled="mcpLocked || busyAction || !serversDirty" @click="saveMCPConfig">保存 MCP 配置</button><span v-if="state?.running" class="hint">保存后说“重新加载 MCP 工具”应用新配置。</span></div>
            </div>
            <div class="intent-status"><div class="intent-head"><span>{{ state?.intent?.lastError ? '上次出错' : state?.intent?.busy ? '正在处理…' : '待命' }}</span><span>{{ state?.intent?.lastAt }}</span></div><div class="intent-detail">{{ state?.intent?.lastError || [state?.intent?.lastTool, state?.intent?.lastArgs, state?.intent?.lastResult].filter(Boolean).join(' ') || '工具状态将在此显示。' }}</div></div>
            <div class="intent-tools"><div v-for="tool in tools" :key="tool.name" class="tool-item"><code>{{ tool.name }}</code><span>{{ tool.description }}</span></div></div>
          </section>
        </div>

        <div v-show="tab === 'skills'" id="panel-skills" class="side" role="tabpanel" aria-labelledby="tab-skills" tabindex="0">
          <section class="card"><div class="card-head"><div><h2>Skills</h2><p class="sub">按需加载本地任务指引，避免把所有专业说明固定写入系统提示词</p></div><span class="badge">{{ skillsInfo?.skills?.length || 0 }} 个</span></div>
            <label class="switch-row"><input v-model="config.skillsEnabled" :disabled="locked" type="checkbox">启用按需加载 Skills</label>
            <fieldset class="semantic-grid" :disabled="locked">
              <label class="wide">Skills 目录<input v-model="config.skillsDir" spellcheck="false" placeholder="skills"></label>
              <label>单轮最多加载<input v-model.number="config.skillsMaxActive" type="number" min="1" max="3"></label>
            </fieldset>
            <p class="hint">每个 Skill 一个目录，目录内放 SKILL.md。frontmatter 需要 name 和 description；name 只能使用小写字母、数字和连字符，且不能与已加载的 Skill 重名。正文最多 8 KiB。只加载 Markdown 指引，不执行附带脚本。启用后需要使用大模型语义理解。</p>
            <p class="hint">常驻上下文只包含名称和简短描述。任务匹配后，模型调用内部工具加载正文；正文只进入当前这一轮，不写入个人记忆，也不跨说话人共享。加载会增加一次模型调用，正文是否划算取决于任务。</p>
            <p class="hint">Skill 只是指引，不能覆盖系统安全策略、工具检查、参数校验、声纹归属和用户确认流程。</p>
            <div class="semantic-actions"><button class="ghost" :disabled="busyAction" @click="refreshSkills">重新扫描</button><span class="hint">读取已保存的目录；修改目录或启用状态请保存后重新开始监听。</span></div>
            <p v-if="skillsError" class="hint">{{ skillsError }}</p>
            <p v-if="skillsInfo && !skillsInfo.skills.length" class="hint">目录中没有可用 Skill。</p>
            <div v-for="skill in skillsInfo?.skills || []" :key="skill.name" class="tool-item skill-item"><code>{{ skill.name }}</code><span class="skill-description">{{ skill.description }}</span><span class="skill-bytes">{{ skill.bytes }} 字节</span><button class="skill-detail-button" type="button" @click="showSkillDetails(skill)">详情</button></div>
            <div v-for="item in skillsInfo?.errors || []" :key="item.path + item.error" class="tool-item"><code>{{ item.path }}</code><span>{{ item.error }}</span></div>
            <p v-if="skillsInfo?.errors?.length" class="hint">无效 Skill 不会被静默加载；修正后点击「重新扫描」。监听中的后续请求会自动使用新清单。</p>
          </section>
        </div>

        <div v-show="tab === 'files'" id="panel-files" class="side" role="tabpanel" aria-labelledby="tab-files" tabindex="0">
          <section class="card"><div class="card-head"><div><h2>语音与文件</h2></div></div>
            <fieldset class="advanced-grid" :disabled="locked">
              <label>语音合成方式<select v-model="config.ttsEngine"><option value="auto">自动（在线 → 离线 → eSpeak NG）</option><option value="online">在线语音（失败时用 eSpeak NG）</option><option value="sherpa">离线模型（自然）</option><option value="espeak-ng">eSpeak NG（快速，需安装）</option></select></label>
              <label>在线语音地址<input v-model="config.ttsOnlineUrl" type="url" spellcheck="false"></label><label>在线语音模型<input v-model="config.ttsOnlineModel" spellcheck="false"></label><label>在线语音音色<input v-model="config.ttsOnlineVoice" spellcheck="false"></label><label>在线语音 API Key<input v-model="config.ttsOnlineApiKey" type="password" autocomplete="off"></label>
              <label>模型下载代理<input v-model="config.modelMirror" spellcheck="false" placeholder="https://files.m.daocloud.io/"></label><label>统一模型目录<input v-model="config.modelsDir" spellcheck="false" placeholder="~/.audio-wake/models"></label><label>关键词文件<input v-model="config.keywordsFile" spellcheck="false"></label><label>提示音文件<input v-model="config.promptFile" spellcheck="false"></label>
              <label>唤醒模型目录（覆盖）<input v-model="config.kwsDir" spellcheck="false" placeholder="留空使用统一目录"></label><label>识别模型目录（覆盖）<input v-model="config.asrDir" spellcheck="false" placeholder="留空使用统一目录"></label><label>语音合成模型目录（覆盖）<input v-model="config.ttsDir" spellcheck="false" placeholder="留空使用统一目录"></label><label>声纹模型文件（覆盖）<input v-model="config.speakerModel" spellcheck="false" placeholder="留空使用统一目录"></label>
            </fieldset>
            <p class="hint">模型文件缺失时会在加载前静默下载到统一模型目录，并校验 SHA256；可用内存或磁盘不足时不会下载。模型下载默认走 DaoCloud 代理，留空则直连官方地址；代理内容同样校验 SHA256。自定义路径只校验、不自动下载。修改目录或启用状态后需重新开始监听。</p>
            <p class="hint">在线语音会把播报文本发送到所配置的服务，可能产生费用。</p>
            <label class="switch-row"><input v-model="config.ttsCacheEnabled" :disabled="locked" type="checkbox">缓存高频重复语音，减少重复合成</label>
            <fieldset class="settings-grid" :disabled="locked || !config.ttsCacheEnabled">
              <label>触发次数<input v-model.number="config.ttsCacheMinHits" type="number" min="1" max="20"></label>
              <label>统计窗口<span class="input-unit"><input v-model.number="config.ttsCacheWindowMin" type="number" min="1" max="1440"><em>分钟</em></span></label>
              <label>基础有效期<span class="input-unit"><input v-model.number="config.ttsCacheTTLHours" type="number" min="1" max="8760"><em>小时</em></span></label>
              <label>每次命中延长<span class="input-unit"><input v-model.number="config.ttsCacheHitExtendHours" type="number" min="0" max="8760"><em>小时</em></span></label>
              <label>最长有效期<span class="input-unit"><input v-model.number="config.ttsCacheMaxTTLHours" type="number" min="1" max="8760"><em>小时</em></span></label>
            </fieldset>
            <p class="hint">仅当同一文本和音色在统计窗口内成功合成达到触发次数后才缓存；每次命中延长有效期，到期自动删除。缓存只保存在本机，关闭后不再新增。</p>
            <div class="raw-keywords"><div class="raw-head"><span>直接编辑关键词文件</span><button class="secondary small" :disabled="locked || busyAction" @click="saveRawKeyword">保存关键词</button></div><textarea v-model="keywordRaw" :disabled="locked" rows="2" spellcheck="false" @input="rawDirty = true"></textarea><p class="hint">每行末尾保留 @唤醒词。</p></div>
          </section>
        </div>

        <div v-show="tab === 'speakers'" id="panel-speakers" class="side" role="tabpanel" aria-labelledby="tab-speakers" tabindex="0">
          <section class="card"><div class="card-head"><div><h2>声纹与身份</h2><p class="sub">默认启用，正常聊天自动建立本地声纹档案。</p></div></div>
            <label class="switch-row"><input v-model="config.speakerEnabled" :disabled="locked" type="checkbox">按声音区分说话人与对话上下文</label>
            <fieldset class="settings-grid" :disabled="locked">
              <label>声纹模型路径<input v-model="config.speakerModel" spellcheck="false"></label>
              <label>匹配阈值<input v-model.number="config.speakerMatchThreshold" type="number" min="0.01" max="0.99" step="0.01"></label>
              <label>新说话人阈值<input v-model.number="config.speakerNewThreshold" type="number" min="0.01" max="0.99" step="0.01"></label>
              <label>候选最小分差<input v-model.number="config.speakerMargin" type="number" min="0.01" max="0.99" step="0.01"></label>
              <label>最短有效人声（毫秒）<input v-model.number="config.speakerMinSpeechMs" type="number" min="1000" max="10000" step="100"></label>
            </fieldset>
            <p class="hint">后台自动匹配和记录，无需确认身份。仅清晰且明显属于新人的语音会建立“陌生人”档案；可说“我叫张三”更新名字。阈值是需按麦克风和环境校准的起点。过短或不确定时仍正常理解本次话语，不读写个人记忆，不继承他人的操作。</p>
            <p class="hint">声纹属于敏感生物识别数据：向量仅保存在本机，不保存原始录音，不上传向量。关闭不会删除已有数据，关闭后恢复原共享模式。重放或合成声音可能冒用身份，不可代替强身份认证；共享界面和扬声器不提供隐私访问控制。</p>
            <button class="ghost" @click="loadSpeakers">刷新档案</button>
            <div v-for="speaker in speakers" :key="speaker.id" class="raw-keywords">
              <div class="raw-head">{{ speaker.name }} · {{ speaker.id.slice(0, 8) }}</div>
              <div class="inline-field"><input v-model="profileNames[speaker.id]" :disabled="locked || busyAction" maxlength="32"><button class="secondary small" :disabled="locked || busyAction" @click="editSpeaker(speaker)">改名</button><button class="ghost" :disabled="locked || busyAction" @click="editSpeaker(speaker, true)">删除声纹及个人数据</button></div>
            </div>
            <p v-if="!speakers.length" class="hint">尚无声纹档案。模型缺失时请运行模型下载脚本，或关闭声纹并保存设置。</p>
          </section>
        </div>

        <div v-show="tab === 'memory'" id="panel-memory" class="side" role="tabpanel" aria-labelledby="tab-memory" tabindex="0">
          <section class="card"><div class="card-head"><div><h2>个人记忆</h2><p class="sub">默认关闭；只在大模型模式下使用。</p></div></div>
            <label class="switch-row"><input v-model="config.memoryEnabled" :disabled="locked" type="checkbox">启用长期记忆和历史检索</label>
            <label>查看档案<select :value="selectedSpeaker" :disabled="busyAction" @change="selectMemorySpeaker"><option value="legacy">旧共享记忆（不自动分配给说话人）</option><option v-for="speaker in speakers" :key="speaker.id" :value="speaker.id">{{ speaker.name }} · {{ speaker.id.slice(0, 8) }}</option></select></label>
            <p class="hint">启用后对话会保存在本机；使用在线模型时，相关记忆和历史会发送到该服务。关闭不会删除已有数据。任务仅记录，不会主动定时提醒。</p>
            <p v-if="memoryError" class="hint">{{ memoryError }}</p>
            <template v-if="memory">
              <div class="raw-keywords"><div class="raw-head"><span>长期记忆（第 {{ memory.turn }} 轮）</span><button class="ghost" @click="memoryDirty = false; loadMemory()">放弃草稿并刷新</button></div><textarea v-model="memoryDraft" :disabled="locked" rows="10" spellcheck="false" @input="memoryDirty = true"></textarea><p class="hint">保留[摘要][偏好][任务]三节及各项限制；单独删除一条历史不会自动删除相关记忆。</p><button class="secondary small" :disabled="locked || busyAction || !memoryDirty" @click="editMemory()">保存记忆</button></div>
              <div class="raw-keywords"><div class="raw-head"><span>原子事实（{{ memoryFacts.length }} 条，自动维护）</span></div><div v-for="fact in memoryFacts" :key="fact.id" class="memory-turn">- {{ fact.text }}<br><span class="sub">第 {{ fact.turn || "—" }} 轮记录</span></div><p v-if="!memoryFacts.length" class="hint">暂无原子事实；对话中出现值得长期记住的信息时自动追加。</p><p class="hint">事实由对话自动追加，最多保留 200 条，超出按最旧淘汰；清空长期记忆会一并删除。</p></div>
              <div class="raw-keywords"><div class="raw-head">历史对话</div><div v-for="turn in history" :key="turn.id" class="memory-turn"><b>你：</b>{{ turn.user }}<br><b>小派：</b>{{ turn.assistant }}<br><button class="ghost" :disabled="locked || busyAction || memoryDirty" @click="editMemory(turn.id)">删除此条</button></div><p v-if="!history.length" class="hint">暂无历史</p><button v-if="historyMore" class="ghost" @click="loadMoreHistory">加载更早的记录</button></div>
            </template>
            <div class="semantic-actions"><button class="ghost" :disabled="locked || busyAction" @click="clearMemory(true, false)">清空长期记忆</button><button class="ghost" :disabled="locked || busyAction" @click="clearMemory(false, true)">清空历史</button><button class="ghost" :disabled="locked || busyAction" @click="clearMemory(true, true)">全部清空</button></div>
            <p class="hint">前台“清空记录”只清空显示；这里的清除不影响外部备份和已发送给服务商的数据。</p>
          </section>
        </div>
        <div v-show="tab === 'logs'" id="panel-logs" class="side" role="tabpanel" aria-labelledby="tab-logs" tabindex="0">
          <section class="card">
            <div class="card-head"><div><h2>运行日志</h2><p class="sub">运行状态和故障详情，仅保留本次运行的最近 200 条。</p></div><button class="ghost" @click="action('/api/logs/clear', '运行日志已清空')">清空日志</button></div>
            <div class="logs" style="max-height: 32rem">
              <p v-if="!logs.length" class="hint">暂无运行日志。</p>
              <div v-for="log in logs" :key="log.id" class="log-item" :class="log.kind">
                <div class="log-icon">{{ (logMeta[log.kind] || logMeta.info)[0] }}</div>
                <div class="log-body"><div class="log-meta"><span class="log-kind">{{ (logMeta[log.kind] || logMeta.info)[1] }}</span><span>{{ log.time }}</span></div><div class="log-text">{{ log.text }}</div></div>
              </div>
            </div>
          </section>
        </div>
      </div>
    </main>
    <footer><span>本地优先 · sherpa-onnx + PortAudio + MCP</span><button class="text-btn" :disabled="state?.status === 'stopping'" @click="async () => { if (confirm('确定要退出小派吗？正在监听也会停止。')) { if (await action('/api/quit', '已退出')) closed = true; } }">退出应用</button></footer>
  </div>
  <dialog ref="skillDialog" class="skill-dialog" @close="clearSelectedSkill">
    <template v-if="selectedSkill">
      <div class="skill-dialog-head">
        <h2>{{ selectedSkill.name }}</h2>
        <button class="ghost" type="button" autofocus @click="closeSkillDetails">关闭</button>
      </div>
      <p class="skill-dialog-description">{{ selectedSkill.description }}</p>
    </template>
  </dialog>
  <div :class="['toast', { show: toast, error: toastError }]">{{ toast }}</div>
</template>
