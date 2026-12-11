<p align="center"><img src="docs/logo.svg" width="120" alt="audio-wake logo"></p>

# 小派 · 离线语音助手

默认全程本地运行；意图解析可选接在线大模型。带浏览器 UI，功能包括：

- 实时唤醒词监听（sherpa-onnx KWS，开放词表，无需训练）
- 离线声纹自动匹配和建档，按说话人隔离上下文、工具确认与可选长期记忆
- 唤醒后播放提示音，并把随后说的话转成文字（sherpa-onnx Paraformer）
- 澄清及执行确认时用离线语音播报问题，并直接等待语音回答
- 可视化状态：加载模型、监听、播放提示音、等待说话、录音、识别
- 界面支持暗色（默认）与亮色主题切换，顶栏 ☀/🌙 按钮切换并记住选择
- 对话记录默认显示最近 10 条，向上滚动可查看更早记录；支持试听提示音、清空记录
- 界面修改唤醒词并自动生成 ppinyin 关键词
- 界面调整等待时间、静音时长、最长录音、灵敏度
- 可选：规则解析或本地/在线大模型理解说话意图，并调用 MCP 工具
- 规则还可触发受控的本地命令（大模型不能执行命令），输出直接回到对话记录
- 设置持久化到 `settings.json`

音频采集/播放使用 PortAudio。模型的许可信息请参阅各自目录中的许可文件。语义理解可以只用关键词规则，
也可以接任意 OpenAI 兼容的本地或在线服务（llama.cpp、Ollama、OpenAI、DeepSeek 等）。

## 下载运行（Linux）

在 [GitHub Releases](https://github.com/LinuxSuRen/audio-wake/releases) 下载适合设备的发布包：

- `audio-wake-linux-arm64.tar.gz`：64 位树莓派 OS / Debian。
- `audio-wake-linux-amd64.tar.gz`：x86-64 Linux。

解压后进入目录，下载语音模型，再运行程序：

```bash
tar xzf audio-wake-linux-arm64.tar.gz
cd audio-wake-linux-arm64
./scripts/download-models.sh
./audio-wake
```

如同时下载了 `SHA256SUMS`，解压前可用 `sha256sum --ignore-missing -c SHA256SUMS` 校验压缩包。

发布包包含 PortAudio、Sherpa-ONNX、ONNX Runtime 及链接到的非 glibc 运行库，
不需要安装 Go、C 编译器或 `portaudio19-dev`。请保持程序旁的 `lib/` 目录完整。
构建环境为 Debian 12（glibc 2.36）；目标系统需要兼容的 glibc 2.36 或更新版本，
不支持 Alpine/musl 或 32 位树莓派 OS。音频驱动、设备访问权限及可选的音频系统插件仍由系统提供。
模型不包含在压缩包内；下载模型需要 Bash、curl 和支持 bzip2 的 tar。
无桌面环境时使用 `./audio-wake -no-open`，无需打开浏览器即可监听和进行语音对话。
需要查看信息或调整设置时，再访问终端打印的 UI 地址。

## 从源码运行

```bash
git clone https://github.com/LinuxSuRen/audio-wake.git
cd audio-wake
./scripts/download-models.sh
npm ci --prefix frontend
npm run build --prefix frontend
go run .
```

`download-models.sh` 会从 sherpa-onnx 官方 release 下载唤醒、识别、中文语音合成和声纹模型，
放到 `models/`；已经存在时会跳过。模型文件较大，不随仓库提交。
从源码构建需要 Node.js 22 和 npm；修改前端后重新执行 `npm run build --prefix frontend`。
前端资源嵌入二进制，运行发布包不需要 Node.js 或联网加载 UI。

### 前端开发模式

频繁改前端时不必每次重新构建，可用 Vite 开发服务器热更新：

```bash
go run .            # 启动后端（默认 127.0.0.1:8765）
npm run dev --prefix frontend
```

开发服务器把 `/api` 代理到后端。后端端口被占漂移到其他端口时，
用环境变量注入实际地址再启动：`VITE_API_PORT=xxxxx npm run dev --prefix frontend`，
或 `VITE_API_TARGET=http://127.0.0.1:xxxxx`（也可写入 `frontend/.env.development`）。

### 品牌资源

logo 的唯一源文件是 `docs/logo.svg`；`docs/logo.png`（512，og:image）和 `docs/logo-180.png`
（apple-touch-icon）由它导出。构建前 `frontend/sync-logo.mjs` 会把这三份文件同步进前端静态目录，
不要直接编辑 `docs/*.png`。修改 logo 后重新导出位图并提交：

```bash
"/Applications/Google Chrome.app/Contents/MacOS/Google Chrome" \
  --headless --screenshot=docs/logo.png --window-size=512,512 --hide-scrollbars \
  "file://$PWD/frontend/logo-render.html"
```

启动后会自动开始监听，并打开浏览器（默认 <http://127.0.0.1:8765>）。
说「小派」，听到提示音后说一句话，停顿约 1 秒即可看到识别结果。
音频采集、识别、语音播报及多轮对话均由后端完成；不打开或关闭浏览器都不影响监听。
模型或音频设备加载失败时，终端和 UI 均会显示错误，可修正设置后在 UI 重试。
如果启动时暂未检测到默认麦克风（`no default input device`），会每隔 1 秒重新加载音频设备，
最多尝试 5 次；等待期间可停止监听，仍失败时请检查系统默认输入设备和麦克风权限。
仅需查看或配置 UI、不启动监听时，可使用 `-auto-start=false`。
麦克风和模型就绪后默认播放一条就绪语音；可在「识别设置」关闭，
关闭或修改后需保存并重新开始监听。唤醒后也会播放语音提示，再等待说话。
启用大模型的意图模式时，这两种提示由大模型根据当前事件和最近的对话生成；
未启用或模型请求失败时使用固定文本，由所选离线 TTS 合成。生成提示最多等待 3 秒，
语音合成失败时回退到配置的提示音文件。播放失败会显示错误；就绪提示失败不阻止继续监听。

也可以先构建再运行：

```bash
go build -o audio-wake .
./audio-wake
```

如果 8765 端口被占用，会自动换一个空闲端口，终端里会打印实际地址。

### 自动构建与发布

GitHub Actions 会在 `master` 的推送、PR 和手动触发时分别构建 Linux amd64 / arm64 包，
运行测试，并在未安装音频运行库的 Debian 容器内验证程序启动和 UI 接口。
构建包可在对应 Actions 运行的 Artifacts 下载。

维护者推送版本标签（例如 `v0.1.0`）后，检查通过才会创建 GitHub Release，
上传两个压缩包和 `SHA256SUMS`。这不会自动为普通分支推送创建版本。
发布包的 `licenses/` 目录包含依赖许可、Debian 包版本和 Go 构建信息。

本地复现打包需要原生 Debian 12 amd64 / arm64 环境、Go、Node.js 22 和以下工具：

```bash
sudo apt install -y build-essential pkg-config portaudio19-dev patchelf curl ca-certificates unzip
npm ci --prefix frontend
bash scripts/package-linux.sh
```

产物位于 `dist/`；打包脚本不会覆盖已有的同架构构建目录。

### 命令行参数

| 参数 | 默认值 | 说明 |
| --- | --- | --- |
| `-addr` | `127.0.0.1:8765` | UI 监听地址 |
| `-no-open` | `false` | 启动后不自动打开浏览器 |
| `-auto-start` | `true` | 启动后自动监听；设为 `false` 可改为手动启动 |
| `-config` | `settings.json` | 设置文件路径 |

## 界面说明

前台显示监听状态、开始/停止按钮和对话记录；点击右上角齿轮进入设置，
点击「返回前台」返回。设置按唤醒与识别、语义与模型、MCP 工具、语音与文件、个人记忆选项卡分组。
设置页里的「保存全部设置」会一起保存所有配置；唤醒词和关键词文件各自单独保存。
声纹默认开启，首次使用或从旧版本升级需要重新执行模型下载脚本；
模型缺失时会明确报错，不会偷偷使用共享上下文。也可在「声纹与身份」关闭并保存后重新监听。

### 唤醒词

输入 2～4 个中文字，点击「生成并保存」，会把唤醒词转换成 sherpa-onnx
的 ppinyin 关键词写入 `keywords.txt`，并更新设置。重新开始监听后生效。

两字词容易误触/漏检时，建议用「你好小派」这类三到四字词。

多音字生成不准时，可以打开「语音与文件」选项卡，直接在「直接编辑关键词文件」里
修改拼音并保存，每行末尾保留 `@唤醒词`。

### 识别设置

| 设置 | 默认值 | 说明 |
| --- | --- | --- |
| 等待开口 | `8s` | 唤醒后等待你开始说话的最长时间 |
| 静音结束 | `1s` | 说完后停顿多久算一句话结束 |
| 最长说话 | `10s` | 单次录音上限 |
| 人声阈值 | `0.008` | 判断是否开始说话的 RMS 能量阈值 |
| 唤醒阈值 | `0.25` | KWS 触发阈值 |

设置只在未监听时可修改；保存后立即写入 `settings.json`，下次启动自动加载。
删除 `settings.json` 可恢复默认值。仓库里的 `settings.example.json` 是一份示例配置，
包含一条本地命令规则，可以复制为 `settings.json` 后修改；真实的 `settings.json`
可能包含 API Key 和本机路径，已被 `.gitignore` 排除。

### 语义理解与 MCP

MCP 管理页的「推荐服务」可一键将 `@modelcontextprotocol/server-memory` 加入设置草稿，
不会立即安装或执行；保存 MCP 配置后，重新开始监听或刷新运行中的工具才会启动。
该服务使用 `npx -y @modelcontextprotocol/server-memory`，当前版本需要 Node.js 24+；
首次运行可能联网下载包。推荐配置将知识图谱保存在设置文件旁的 `.audio-wake-mcp-memory.jsonl`，
可在高级 JSON 的 `env` 中修改 `MEMORY_FILE_PATH`。
它是所有说话人共享的外部 MCP 知识图谱，**不是**下文按声纹隔离的本地个人记忆，不会自动同步或隔离外部工具的数据。

支持同时加载多个 MCP 服务；工具用 `服务器__工具` 区分，同名工具不会覆盖。
所有发现的工具都保存在本地目录中，不会一次性发送给模型。模型先用 `search_tools` 搜索名称和简述，
再用 `inspect_tool` 获取单个候选的完整输入/输出 schema 和说明，之后才能调用该工具。
「单次搜索返回数」默认 12，可设 1～64；搜索结果可分页。

意图解析有四种模式，在界面里用「意图解析方式」选择：

| 模式 | 行为 |
| --- | --- |
| 规则优先，大模型兜底 | 先匹配「意图规则」，未命中再请求大模型 |
| 仅规则 | 只做关键词匹配，不需要模型服务，最快 |
| 仅大模型 | 全部交给本地或在线大模型选择工具 |
| 关闭 | 只做唤醒和语音识别，不调用工具（默认） |

启用意图解析时，启动监听会自动连接已启用的 MCP 服务器并加载工具。
监听期间也可在「MCP 工具」选项卡编辑并单独保存服务器及自动执行配置；保存不会立即重连或中断当前工具。
启用意图解析后，说「重新加载 MCP 工具」「刷新 MCP」或「加载最新 MCP」即可应用最新配置。
如果有等待确认的工具操作，需先确认或取消；意图解析关闭时，可停止监听后重新开始来加载配置。
若配置了 MCP 服务器但启动时没有工具，会语音提示；后续收到指令且没有可用工具时，
会语音提示并重新连接，再处理该指令。没有可用工具时仍可进行普通大模型对话。
本地命令规则不依赖 MCP，不会因此等待重连。工具调用通信失败时不会自动重试该操作
（执行状态可能未知）；下次请求会在没有可用工具时重新连接。

完整流程：

```text
唤醒 → ASR 文字 → 规则匹配（可选） → 大模型多轮理解（可选） → MCP 调用 → 结果写入对话记录
```

大模型可以根据上下文主动询问缺失信息，检查工具参数，并根据工具返回继续调用或回答。
大模型生成的最终回答始终语音播报（包括工具结果的回答），无需查看浏览器；模型结合上下文
决定播报哪些内容，而不是是否播报。回答播报后继续等待唤醒词，中间工具调用不逐条朗读。
工具返回后会进入「整理回答」阶段，结合用户原问题提取相关事实，改写成简短易懂的中文，
而不是朗读原始 JSON、接口字段或无关信息。无法整理出有效回答时显示错误，不回退到朗读原文。
规则优先模式中，规则调用 MCP 后也会将结果交给大模型处理；仅规则模式不会调用大模型。
澄清问题和工具执行确认会使用离线中文 TTS 播报，随后直接等待回答，不需要再次说唤醒词；
等待时间使用界面的「等待开口」设置。超时后恢复唤醒词监听，仍可再次唤醒回答。
语音合成失败时错误会显示在记录中，可查看文字提示并再次唤醒回答。
默认对话上下文仅保存在当前监听会话的内存中，停止监听或空闲 5 分钟后清除。
模型输出格式或工具参数无效时会尝试纠正；工具执行失败或执行状态未知时不会自动重试。
这是运行时的澄清与纠错，不会训练或更新模型。

单次对话处理默认最多 **60 步**，可在「语义与模型」修改（1～600）。
这是一次请求中的决策预算，不是最多聊 60 轮；工具调用和格式纠正会消耗步骤，
格式兼容性重试不等于新的用户请求。达到上限后会停止，不会通过压缩重置计数或重新执行已调用工具。
模型上下文窗口默认按 8192 tokens 配置，原生回答最多预留 4096 tokens；
压缩后仍放不下完整回答额度时，会按剩余空间缩短回答上限，至少保留 512 tokens，
不会仅因无法预留满 4096 tokens 就拒绝请求。
请求包含系统提示、工具定义及所有消息，按 UTF-8 序列化字节保守估算，**不是精确 tokenizer 计数**，
请按实际模型修改窗口。超预算时将较早对话和过长工具结果变为明确标记的不完整有界摘录，
保留当前问题、最近完整轮次和工具调用/结果配对；必要内容仍无法容纳时会明确报错。
摘录不会自动覆盖长期记忆，也不能当成完整工具数据使用。
错误语音仅使用通俗提示，不朗读内部报错、地址或预算数字；详细诊断仍保留在界面和日志中。

### 声纹与按人对话

声纹默认开启，复用 Sherpa-ONNX 在本机提取特征，不需要 Python 或云声纹服务。
默认模型为 `3dspeaker_speech_campplus_sv_zh-cn_16k-common.onnx`（约 28 MB），下载脚本校验 SHA256。
来源：[Sherpa-ONNX 官方模型](https://github.com/k2-fsa/sherpa-onnx/releases/tag/speaker-recongition-models)；
[上游模型卡](https://www.modelscope.cn/models/iic/speech_campplus_sv_zh-cn_16k-common)标注 Apache License 2.0，
模型下载和再分发请遵守该许可。

正常聊天中，声音清晰、有效人声默认至少 2 秒，且明显不匹配已有档案时，
会建立“陌生人1、陌生人2”等档案。说“我叫张三”“我的名字是张三”或“把我的名字改成张三”
可更新当前可靠识别档案的显示名；请清晰、完整地说出自我介绍，过短时不强行绑定身份。
姓名不是身份主键，同名不会合并，重启后仍使用稳定 ID 匹配。
初始匹配阈值 0.70、新人阈值 0.40、候选分差 0.10 只是需要按模型、麦克风和环境校准的起点，
不能据此保证识别准确率。低质量、过短或候选相近时不创建/更新档案，
只处理本次对话，不读取或保存个人记忆；识别为新人的合格声音才会自动建档。

### 声纹训练

说“声纹训练”（或“训练一下声纹”“录入声纹”）进入主动训练模式，通过朗读多段文字补充模板，
提升匹配命中率。流程：

- 当前声纹可靠识别时直接训练该档案；否则语音询问要训练的档案名（说“新建档案”可用新名字建档）；
- 跟读 6 句引导文本（长句、短句、数字、日常指令混合），每句过质量门后提取嵌入，
  太短或太吵会提示重读一次，训练中随时说“取消”退出；
- 完成后追加为该档案的声纹模板（每个档案滚动保留最多 12 个），
日志会给出同批模板的相似度范围，可作为匹配阈值校准参考（阈值应略低于该下限）。

建议用实际使用的麦克风、正常距离和语调训练；换设备后收益会打折扣。

张三和李四的提问、回答、短期上下文、工具确认以及可选长期记忆分别保存。
另一人说“确认”不会执行或取消原发起人的操作。声纹匹配在后台隐式进行，
不要求用户确认身份，也不会播报身份匹配失败或要求为识别声音补说一句。
无法匹配时照常理解当前话语，但不猜测其身份或继承他人的待执行操作；
工具本身需要的执行确认仍然保留，不把声纹识别当作必须通过的身份验证。
身份尚未识别时的唤醒提示不引用任何人的最近对话。
本功能以每句单一说话人为前提，不提供多人混说分离或专用重放/合成检测，不能替代强身份认证。

声纹是敏感生物识别数据。开启后自动保存有限声纹向量、稳定 ID 和名字到设置文件旁的
`.audio-wake-speakers/`，不保存原始录音、不上传向量；使用在线大模型时，
当前说话人的文本和相关记忆仍会发送给配置的服务。设置页可查看、改名或删除某人的声纹及其个人数据。
关闭声纹不会删除档案，并恢复原共享上下文模式；不要共享或提交声纹目录、记忆目录及外部知识图谱文件。
现有 UI 没有用户登录，共享界面和扬声器仍可能被他人看到/听到，不构成隐私访问控制。

树莓派建议使用 4/5 的 64 位系统，每句完成后只计算一次声纹，默认 CPU 单线程。
本项目未在目标树莓派测量延迟、峰值内存或温度，不能承诺与 ASR/TTS 同时运行时的实时性能。

在「语音与文件」可选择离线模型、在线语音、eSpeak NG 或自动模式，保存后重新开始监听生效。
已有配置默认保持原来的离线模型选择。自动模式优先使用配置的在线语音；失败时尝试离线模型，
离线不可用或生成超过 5 秒时使用 eSpeak NG。离线模型首次加载和单次推理不能保证立即中断，
所以首次回退可能超过 5 秒；本次监听期间判定过慢后不再尝试离线模型。在线失败后 30 秒内
不重复请求，随后自动恢复尝试。单选在线模式失败时直接回退 eSpeak NG；单选离线模型失败时
也回退 eSpeak NG。音频播放失败不会重复播报。

在线语音与文本大模型分开配置，需要填写兼容 `/v1/audio/speech` 的服务地址、语音模型、
音色和可选 API Key。例如 SiliconFlow 地址 `https://api.siliconflow.cn/v1`，模型
`FunAudioLLM/CosyVoice2-0.5B`，音色 `FunAudioLLM/CosyVoice2-0.5B:anna`。
服务须支持返回单声道 16 位 PCM WAV；在线请求最长等待 8 秒。播报文本会发送到在线服务，
可能产生费用，请注意隐私。密钥保存在本机设置中，请勿提交或分享。
界面用 `********` 表示已保存的在线语音密钥；保持不变即可保留，清空后保存可删除。
eSpeak NG 需要先安装（Debian：`sudo apt install espeak-ng`），使用中文普通话播报，
音色较机械。在线或离线语音及备用语音均不可用时会记录错误；就绪和唤醒提示还会尝试播放
原来的提示音文件。

为了避免意外控制设备，MCP 工具没有声明只读时，执行前会显示工具及完整参数，要求说“确认执行”或“取消”；待确认操作 5 分钟后过期，同一发起者的其他回复会取消原操作并作为新的请求处理。其他说话人或身份不确定时说出的确认不会执行或清除原操作，系统会保留待确认状态并提示发起者确认。
如果用户在指令中明确说“不用确认”“不需要确认”或“无需确认”，当前请求的下一项有副作用的 MCP 调用会跳过二次确认；该授权不会沿用到后续独立操作。
控制有名称的开关时，系统会先查询同一 MCP 服务器的只读开关列表；`list_switches` 返回项的 `alias` 对应 `set_switch` 的 `name` 参数。系统只使用列表中的确切名称，名称不匹配时不会执行，并会根据用户原话匹配列表别名或向用户澄清。用户说“所有”“全部”（例如“打开所有摄像头”）时不会要求二选一，而是对每个匹配设备分别调用一次工具。
这也适用于规则匹配的 MCP 工具。只读声明来自 MCP 服务器，应只连接可信服务器；新版本
pi-panel 会声明其查询工具为只读，开关操作仍需确认。关闭自动执行时只显示计划，不会实际调用。
语音仅播报“这项操作需要您的确认，请说确认执行，或取消”，不朗读服务器名、工具名、
JSON 或参数字段；完整调用详情保留在界面和日志中，执行前可在界面核对。
开启多轮后，对话内容和工具结果会发送给配置的大模型服务；使用在线服务时请注意隐私。

### 个人记忆

在「个人记忆」选项卡中启用并保存，默认关闭；仅大模型或规则优先模式中的大模型对话使用。
启用后，每次成功完成的大模型对话会保存到设置文件同目录的 `.audio-wake-memory/`，
使用仅当前用户可访问的文件；历史不自动过期。模型参考最近 10 轮、最多 3 条关键词检索片段、
按相关度排序的最多 8 条原子事实和三节长期记忆（[摘要][偏好][任务]）。
文件可能包含私人信息，不要提交或分享；使用在线模型时，
相关记忆和历史会发送到服务商。关闭功能不会删除文件。
历史越多，每轮保存和检索所需的时间与磁盘空间也会增加。

长期记忆分两层：

- **原子事实**（`facts.jsonl`）：值得长期记住的单一信息（例如“住在杭州”“喜欢绿茶”），
  由模型在对话中通过 `memory_add` 追加，只增不覆盖、自动去重，每个说话人最多保留 200 条、
  超出按最旧淘汰；每条记录时间和来源轮次，检索时对时间类问题（“最近”“上次”）偏向较新条目。
- **三节正文**（`memory.txt`）：摘要、偏好、任务，由模型按需整体更新，每 10 轮强制整理一次。

旧版本四节格式（含 `[事实]`）的存量记忆会在下一次保存时自动迁移为原子事实。

可在设置中查看和编辑长期记忆、查看原子事实列表、逐条查看或删除历史，也可以清空长期记忆
（连同原子事实）和全部历史。
开启声纹时，在个人记忆页选择具体档案；每人的轮次、摘要、检索片段、编辑版本与清除操作均独立，
语音清空也只作用于当前可靠识别到的人。旧共享记忆仍保留为独立的「旧共享记忆」，
不会自动分配给任何新档案；关闭声纹后可继续原共享模式。关闭长期记忆不会关闭按人的短期上下文。
逐条删除不会自动清除其他历史或记忆中的相关信息；说出忘记请求时，助手会要求确认是否清空
全部记忆和历史，而不会假装已定位所有相关内容。前台“清空记录”只清空显示。
应用无法删除外部备份或已经发送给服务商的数据。任务只记录，不提供主动定时提醒。

#### 意图规则

规则是一个 JSON 数组，按顺序匹配；任意 `keywords` 出现在识别文本里就算命中。
`tool` 填 MCP 工具名，`服务器__工具` 或 `服务器.工具` 都可以。

```json
[
  {
    "name": "开客厅灯",
    "keywords": ["打开客厅灯", "开客厅灯", "开灯"],
    "tool": "home__turn_on",
    "args": {"entity_id": "light.living_room"}
  },
  {
    "name": "搜索",
    "keywords": ["搜索", "查一下"],
    "tool": "web__search",
    "args": {"query": "{rest}"}
  }
]
```

`args` 里的字符串支持占位符：

| 占位符 | 含义 |
| --- | --- |
| `{text}` | 完整识别文本 |
| `{rest}` | 去掉命中的关键词后的剩余文本，适合搜索词 |
| `{keyword}` | 实际命中的关键词 |

加 `"disabled": true` 可以临时停用一条规则。匹配会忽略空格和常见标点，
所以「打开客厅灯。」也能命中「打开客厅灯」。工具不存在或规则停用时自动跳过。

#### 本地命令

规则还可以直接执行本地命令，把输出写回对话记录。**只有关键词规则能触发命令，
大模型解析路径完全不会执行命令**：

```json
[
  {
    "name": "查磁盘",
    "keywords": ["查磁盘", "磁盘空间"],
    "command": "df",
    "commandArgs": ["-h"],
    "timeoutMs": 5000
  },
  {
    "name": "查天气",
    "keywords": ["查天气"],
    "command": "curl",
    "commandArgs": ["-s", "https://wttr.in/{rest}?format=3"],
    "timeoutMs": 15000
  }
]
```

| 字段 | 说明 |
| --- | --- |
| `command` | 要执行的程序，可以是绝对路径或 `PATH` 里的命令 |
| `commandArgs` | 参数数组，支持 `{text}`、`{rest}`、`{keyword}` 占位符 |
| `dir` | 可选的工作目录 |
| `timeoutMs` | 超时，默认 `10000`，最大 `120000` |

命令直接通过 `exec.Command` 启动，不经过 shell，所以 `|`、`>`、`*` 等不会被展开；
需要管道时请写一个小脚本，把脚本路径填到 `command`。单次输出最多保留 64 KB，
界面显示前 4000 个字符。规则里写了什么命令就会执行什么命令，请只添加自己确认过的
命令，并尽量使用固定参数。

`tool` 和 `command` 只能填一个；工具规则用 `args`，命令规则用 `commandArgs`。

#### 大模型

模型服务需要支持 OpenAI 兼容的原生工具调用。最终回答使用 XML 分离朗读内容与记忆更新；
格式无效时会尝试纠正，仍失败时显示错误，不会朗读记忆块。

支持提供原生工具调用的 OpenAI 兼容接口：

- 本地：llama.cpp 的 `llama-server`、Ollama、LM Studio 等。
- 在线：OpenAI、DeepSeek、通义、Kimi 等兼容 `/v1/chat/completions` 的服务。

在线服务通常需要 API Key，填在界面的「API Key」里，会以
`Authorization: Bearer <key>` 发送；本地服务留空即可。使用在线服务时，识别出的
文字会发送到对应服务商；介意隐私请用本地模型或只用规则模式。

#### Skills（按需加载）

Skills 是从本地受信任目录加载的 Markdown 任务指引。它适合放「怎么完成一类任务」的流程，
例如查天气前先搜索哪个工具、整理某类设备读数时要遵守什么规则。Skills 只提供指引，
不替代 MCP 工具、本地命令或程序内的权限校验。

每个 Skill 一个目录，目录内必须有 `SKILL.md`：

```text
skills/
└── weather/
    └── SKILL.md
```

```markdown
---
name: weather
description: 查询天气时的工具搜索与结果整理流程
---

1. 先调用 search_tools 搜索 weather。
2. 用 inspect_tool 检查参数后再调用。
3. 只朗读温度、天气和地点，不要朗读原始 JSON。
```

`name` 只能使用小写字母、数字和连字符，最长 64 个字符；`description` 最长 1024 个字符。
正文最多 8 KiB。只加载 Markdown 指引，不执行 Skill 附带的脚本。

在「设置 → Skills」中启用并填写目录，默认是 `skills`。启用后需要选择使用大模型的意图
解析方式（「仅大模型」或「规则优先，大模型兜底」）。加载流程：

1. 启动监听或点击「重新扫描」时扫描目录，校验 frontmatter、名称、重复项、大小和路径边界。
2. 常驻系统提示词只包含每个 Skill 的名称和简短描述。
3. 当前请求确实匹配时，模型调用内部工具 `audio_wake_load_skill` 加载正文；每轮最多加载
   「单轮最多加载」个（1～3），默认 1 个。
4. 正文只注入当前这一轮，不写入个人长期记忆，也不跨说话人复用；下一轮需要时重新加载。

加载会多一次模型调用，正文也会占用上下文预算；如果预算不足，程序会明确报错，不会静默截断。
每次加载都会写入「理解」记录，包含 Skill 名称、正文字节数和保守 token 估算。无效 Skill 会在日志和设置页
显示具体路径与原因，不会被静默跳过。

Skill 内容不能覆盖系统安全策略、MCP 工具检查与参数校验、声纹归属和用户确认要求。
即使 Skill 正文写了「不需要确认」，非只读工具仍会走原有确认流程。修改文件后点「重新扫描」
即可让监听中的后续请求使用新清单；修改目录或启用状态需要保存设置并重新开始监听。

#### 推荐模型

| 模型 | 体积（Q4_K_M） | 适用设备 | 说明 |
| --- | --- | --- | --- |
| Qwen2.5-0.5B-Instruct | 约 0.4 GB | Pi 4 / Pi 5 | 最省资源，短指令够用 |
| Qwen3-0.6B | 约 0.5 GB | Pi 5 / Pi 4 8GB | 理解稍好，程序会关闭 thinking |
| Qwen3-1.7B | 约 1.1 GB | Pi 5 8GB | 更准，但明显更慢 |

树莓派 4GB 内存建议 0.5B，并把「最多工具」降到 6～8 个。实际速度取决于
SD 卡、CPU 频率和工具数量；第一次请求要处理完整提示词，之后 llama.cpp 会
复用提示词缓存，通常会快很多。

#### 在树莓派上运行 llama.cpp

```bash
sudo apt install -y build-essential cmake git libcurl4-openssl-dev
git clone https://github.com/ggml-org/llama.cpp
cmake -S llama.cpp -B llama.cpp/build -DGGML_NATIVE=ON -DLLAMA_CURL=OFF
cmake --build llama.cpp/build -j4 --target llama-server

mkdir -p models/llm
# 二选一；具体文件名以仓库为准
# Qwen2.5-0.5B-Instruct GGUF
hf download Qwen/Qwen2.5-0.5B-Instruct-GGUF --include "*q4_k_m.gguf" --local-dir models/llm
# 或 Qwen3-0.6B GGUF
hf download Qwen/Qwen3-0.6B-GGUF --include "*Q4_K_M.gguf" --local-dir models/llm
```

启动服务（以 Qwen3-0.6B 为例）：

```bash
./llama.cpp/build/bin/llama-server \
  -m models/llm/Qwen3-0.6B-Q4_K_M.gguf \
  --host 127.0.0.1 --port 8080 \
  -c 2048 -t 4 --no-warmup \
  --reasoning-budget 0
```

旧版 llama.cpp 没有 `--reasoning-budget` 时可以去掉；程序也会发送
`chat_template_kwargs.enable_thinking=false`。

#### 在界面里配置

1. 选择「意图解析方式」。想用本地模型就先跑 `llama-server`，选「仅大模型」或「规则优先，大模型兜底」。
2. 模型地址填 `http://127.0.0.1:8080`，模型名称可以随便填（llama-server 单模型时忽略）。
   用在线服务时填完整地址，例如 `https://api.openai.com/v1`，再填 API Key。
   修改地址或密钥后会尝试从兼容的 `/v1/models` 接口获取模型列表，也可点击「获取模型列表」；
   修改地址时若已有密钥，需重新输入密钥或手动点击获取，避免自动向新地址发送旧密钥。
   服务不支持或获取失败时仍可手动输入模型名称。请求会将填写的 API Key 发送到配置的服务。
3. 点「测试连接」验证当前填写的地址、模型和 API Key；成功表示服务接受工具定义并返回有效 XML，但不能保证所有工具调用都可用，无需先保存设置。
4. 需要规则解析时，在「意图规则（JSON）」里填规则。
5. 在「MCP 工具」中添加服务器，或在高级 JSON 中编辑 `env`、`headers` 等选项。
6. 保存设置后点「测试连接」，确认服务可用再开始监听。监听中改动配置后，可保存并说「重新加载 MCP 工具」应用新配置。

MCP 服务器格式：

```json
{
  "mcpServers": {
    "pi-panel": {
      "type": "http",
      "url": "http://127.0.0.1:8090/mcp",
      "headers": {
        "Authorization": "Bearer <token>"
      }
    },
    "files": {
      "command": "npx",
      "args": ["-y", "@modelcontextprotocol/server-filesystem", "/home/pi/Documents"]
    }
  }
}
```

- `mcpServers` 可以是以服务器名为键的对象（如上），也兼容旧版数组格式；数组中的服务器需要显式填写 `name`。
- `type: "http"` / `url`：Streamable HTTP 服务器；`headers` 中的请求头会发送给该服务器，可用于 Bearer Token 认证。
- `command` / `args`：stdio 服务器，程序会把它作为子进程启动。
- `env`：可选，写成 `["KEY=VALUE"]`。
- `dir`：可选的工作目录。
- 默认启用；加 `"disabled": true` 可暂时停用。
- 工具会以 `服务器名__工具名` 的形式提供给模型，例如 `files__read_file`。

工具描述应简短明确，以提高目录搜索相关性。工具总量不再决定模型上下文大小；
每轮只向模型提供搜索/检查元工具以及已检查工具的 schema，搜索返回数可在界面调整。

「识别后自动执行工具/命令」关闭时，程序只会在记录里显示准备调用什么，不会真的执行，
适合先调提示词和工具描述。MCP 服务器和本地命令都会以当前用户权限运行，请只添加可信的
服务器和命令。

### 模型与文件

在「语音与文件」可以修改路径：

```text
models/sherpa-onnx-kws-zipformer-zh-en-3M-2025-12-20   # 唤醒模型
models/paraformer-zh-small                            # 识别模型
keywords.txt                                          # 关键词文件
assets/received.s16                                   # 提示音（16k 单声道 s16le）
```

## 目录结构

```text
main.go                    程序入口、本地 HTTP 服务和浏览器启动
app.go                     界面状态、REST API、SSE 实时推送、开始/停止控制
engine.go                  KWS + ASR + PortAudio 音频状态机
config.go                  设置读写、参数校验、中文唤醒词生成
rules.go                   关键词规则意图解析（支持参数占位符）
command.go                 规则触发的本地命令执行（无 shell、超时、输出截断）
llm.go、native_llm.go      OpenAI 兼容模型通信与原生工具调用
memory.go、memory_store.go XML 校验与本地记忆/历史存储
mcp.go                     MCP 客户端、工具发现与调用
skills.go                  Skills 清单扫描、frontmatter 校验、按需加载与上下文注入
intent.go                  语义理解 worker、规则/模型调度、工具调用状态
frontend/、ui/             Vue 前端源码与内嵌资源
scripts/download-models.sh 下载官方唤醒和识别模型
models/                    唤醒模型和识别模型（不提交到 Git）
assets/                    提示音
keywords.txt               当前关键词
settings.example.json      示例设置
```

## 依赖

macOS：

```bash
brew install portaudio
go mod download
```

树莓派 / Debian：

```bash
sudo apt install -y portaudio19-dev
go build -o audio-wake .
```

需要 Go 1.27（与 `go.mod` 一致）。ASR 模型目录中需要 `model.int8.onnx` 和
`tokens.txt`；唤醒模型目录中需要 encoder/decoder/joiner 和 `tokens.txt`。
`sherpa-onnx-go-linux` 已包含 aarch64 的预编译库，可以直接在 64 位树莓派上构建。

模型也可以手动下载：

```text
唤醒模型（中文 + 英文）：
https://github.com/k2-fsa/sherpa-onnx/releases/download/kws-models/sherpa-onnx-kws-zipformer-zh-en-3M-2025-12-20.tar.bz2

识别模型（中文 + 英文）：
https://github.com/k2-fsa/sherpa-onnx/releases/download/asr-models/sherpa-onnx-paraformer-zh-small-2024-03-09.tar.bz2
```

解压后分别放到 `models/sherpa-onnx-kws-zipformer-zh-en-3M-2025-12-20` 和
`models/paraformer-zh-small`。

语义理解是可选功能：需要另行运行 `llama-server`；使用 npx 类 MCP 服务器时还需要
Node.js。主程序本身不嵌入 llama.cpp，这样树莓派上不用编译大型 C++ 项目，也方便
随时更换模型。

## 说明

- 模型来自 sherpa-onnx 官方发布包（Apache-2.0），此前通过 ModelScope 镜像下载。
- 程序不包含任何 Python 代码，也不再依赖 `pyaudio`、`pypinyin` 或
  `sherpa-onnx` 的 Python 包。
- 关闭浏览器页面不会停止后端；请用界面右下角的「退出应用」或终端 `Ctrl+C`。

## 许可证

本项目使用 [Apache License 2.0](LICENSE)。模型和第三方依赖分别遵循其原始许可证。
