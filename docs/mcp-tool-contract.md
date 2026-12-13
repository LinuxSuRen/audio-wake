# MCP 工具执行契约（audio-wake 客户端 ↔ MCP 服务端）

> 状态：定稿 v1。本文件是 audio-wake（MCP 客户端）与 pi-panel（MCP 服务端）跨仓库改造的唯一事实源。
> 目标：客户端对服务端领域概念（开关、传感器等）零硬编码；对工具的安全防护（实体消歧、回读验证）由服务端通过工具契约声明，客户端以通用引擎执行。
> 不做旧格式兼容（未发正式版本）：客户端删除全部 switch 硬编码；服务端未声明契约的工具仅获得通用防护（readOnly 确认、MCPAutoRun）。

## 1. 契约载体

MCP `tools/list` 返回的每个 `Tool` 可携带非标准扩展：

```
tool._meta["audio-wake/contract"] = <contract JSON>
```

> 载体说明：官方 modelcontextprotocol/go-sdk 的 `Tool` 没有 `Extensions` 字段，工具级扩展数据经标准 `_meta`（`mcp.Meta`）随 `tools/list` 原样透传到客户端，契约放在这里。

- 契约是**数据**，客户端只按 schema 解析，不执行其中任何文本。
- 契约与具体工具一一绑定；不同工具可有不同契约（如 set_switch 与 set_bluetooth_switch 的回读工具不同）。
- 解析失败的契约视为不存在（回退通用行为），并在日志中记录原因，不静默。

## 2. 契约 Schema（v1）

```jsonc
{
  "version": 1,
  "preflight": {                       // 可选。存在则在调用本工具前执行实体消歧
    "type": "entity-list",             // 目前唯一类型
    "listTool": "list_switches",       // 实体列表工具名（同服务器）
    "argField": "name",                // 本工具参数中承接实体规范名的字段
    "nameField": "name",               // 列表结果中实体规范名字段（写入 argField 的值）
    "aliasFields": ["alias", "id"],    // 可选。供口语模糊匹配的别名字段
    "onAmbiguous": "clarify",          // 多个匹配且非“全部”时的行为，仅支持 clarify
    "onMiss": "reject",                // 零匹配时的行为，仅支持 reject
    "fanOut": true                     // 用户要求“所有/全部”时是否支持逐台调用
  },
  "verify": {                          // 可选。存在则在工具成功返回后执行回读验证
    "readTool": "get_switch",          // 回读工具名（同服务器）
    "keyMap": {"name": "name"},        // 本工具参数名 → 回读工具参数名 的映射
    "stateField": "state",             // 回读结果中的状态字段（支持嵌套路径，见 §4.3）
    "expect": {                        // 期望状态如何从本工具参数推导
      "arg": "on",                     // 参数名
      "trueValue": "on",               // 参数为 true 时的期望状态值
      "falseValue": "off"              // 参数为 false 时的期望状态值
    },
    "retryDelaysMS": [500, 1500, 3000] // 回读重试节奏；首次读取前等待第 0 个值
  }
}
```

约束：

- `preflight.listTool` / `verify.readTool` 必须是同服务器工具，且其 `annotations.readOnlyHint == true`；否则契约无效，按未声明处理并告警。
- `version != 1` 的契约视为无效。
- `expect.arg` 必须出现在本工具的输入参数中；布尔参数按 trueValue/falseValue 映射。
- 客户端对契约字段的校验失败一律降级为“无契约”，不中断调用（但写操作仍走确认流程）。

## 3. 客户端通用引擎

### 3.1 Preflight（调用前实体消歧，通用过程）

对要调用的工具 T（args 已由 LLM/规则给出）：

1. 契约无 `preflight` → 跳过本阶段。
2. 调用 `listTool`（无参数）。结果 JSON 中**递归**收集实体：任何 JSON 对象若含 `nameField`（字符串，非空）即为一个实体；`aliasFields` 中同对象的字符串字段为别名。数组去重（按 nameField）。
3. 匹配：用现有 `normalizeIntentText` + 最长公共子串评分（`switchNameMatchScore` 泛化版），对“用户原话（含澄清回溯）”与每个实体的 nameField/别名打分，取最高分集合。
   - 0 匹配 → 按 `onMiss: reject` 拒绝执行，向 LLM/用户回报列表中的可用规范名清单。
   - 1 匹配 → 将实体[nameField] 写入 `args[argField]` 后继续。
   - >1 匹配：
     - 用户话术含“所有/全部/都”（客户端自然语言处理，保留现有 `wantsAllDevices`）且 `fanOut=true` → 不拦截，把实体规范名清单作为系统消息告知 LLM，要求逐台调用；
     - 否则 → `clarify`：不执行，把候选清单交给 LLM 反问用户。
4. `listTool` 调用失败 → 本次操作不执行，回报“无法查询实体列表”。
5. listTool 结果按服务器缓存（TTL 60 秒），供 ASR 纠错候选词复用（§3.4）。

### 3.2 Verify（调用后回读验证，通用过程）

工具 T 调用成功（无 transport error、无 IsError）后：

1. 契约无 `verify` → 保持现状（工具输出交给 LLM 组织答复）。
2. 按 `retryDelaysMS` 依次等待并调用 `readTool`，参数 = `keyMap` 映射后的 T 调用参数（仅保留 keyMap 的 value 侧字段）。
3. 从回读结果 JSON 中按 `stateField` 取状态值（支持点分嵌套路径，如 `"switch.state"`），与期望值（由 `expect` 从 T 的 args 推导）做**大小写不敏感**比较。
4. 判定：
   - 任一次回读值等于期望值 → 验证通过，工具结果消息中附加结构化标记（见 §3.3）；
   - 全部重试用尽仍不匹配 → 验证失败：本次操作结论为**失败**，最终语音必须明确告知未生效；不允许 LLM 改判成功；
   - 回读调用出错 → 结论为**状态未知**：明确告知用户执行状态未确认，建议人工检查；不得宣称成功。
5. 验证结论作为附加 tool/system 消息进入对话，LLM 只负责措辞，不负责判定。

### 3.3 LLM 提示词调整（audio-wake）

- 删除 `native_dialogue.go` / `dialogue.go` 中全部开关/设备领域规则，替换为通用规则：
  - “需要操作按名称区分的实体时，必须先查询对应列表工具，只使用列表中的精确名称或别名；多个同样匹配时必须向用户澄清，不得自行决定；用户要求所有匹配实体时逐台调用。”
  - “系统会对写操作自动回读验证；最终结论以系统验证结果为准，未经验证不得向用户宣称成功。”
- 每个已连接服务器的 `Instructions` 注入 system prompt（标注来源服务器），工具语义（低电平反相、蓝牙缓存等）由服务端自述。
- 客户端不再出现“开关/摄像头”示例。

**状态结论只能来自本轮工具调用（程序保证）**：模型在本轮未调用任何工具却宣称“已关闭/已打开/回读确认”等状态时，客户端不照念，而是注入提示要求重新调用工具；再次违规则播报固定失败提示“我还没有实际确认设备状态，这次没有执行操作，请再说一次。”，绝不把历史对话或长期记忆中的结论当作当前状态。

### 3.4 ASR 纠错候选词

`correctTranscription` 的候选除最近 5 句话术外，追加各服务器实体缓存中的 nameField+别名（§3.1 第 5 步，TTL 内）。实体名总长度上限 200 字，超出截断。

## 4. 服务端配合（pi-panel）

1. 为写操作工具声明契约（§2）：
   - `set_switch`：preflight→list_switches（nameField=alias——列表条目的 alias 即 set_switch 的 name 参数取值；aliasFields 为空）；verify→get_switch，keyMap {name:name}，stateField=state，expect arg=on。
   - `set_bluetooth_switch`：preflight→list_switches；verify→get_bluetooth_switch，keyMap 按实际参数（设备 ID）。
   - `set_switch_temporary`：同 set_switch（开启后延时关闭，回读期望为 on）。
2. `get_switch` / `get_bluetooth_switch` 返回稳定结构：状态字段统一 `state`，取值 `"on"` / `"off"`（其他状态如 `"unknown"` 允许存在，验证时视为不匹配）。
3. Annotations 如实标注：所有读工具 `readOnlyHint:true`；写工具 `readOnlyHint:false`。
4. server `Instructions` 与 Skill 正文自述工具语义；补充说明“系统会自动回读验证”。
5. 服务端测试覆盖：契约 JSON 正确性、get_switch 状态字段、契约缺失/损坏时客户端可见的行为（由客户端测试覆盖）。

## 5. 客户端删除清单（无兼容包袱）

- `mcp.go`：`isSwitchNameTool`、`switchListTool`（改为契约查找）、`switchDevicesInList`/`switchNamesInList`（泛化为契约字段驱动）、`switchNameInList`、`switchNameInText`、`switchDeviceNames`、`switchDevice`/`argumentName`（泛化）、`switchNameCheckMessage`（改为通用措辞）、`preflightSwitchName`（重构为通用 preflight 引擎）。
- `intent.go` / `native_dialogue.go` / `dialogue.go`：调用点改为通用引擎；提示词去领域化。
- 保留：`normalizeIntentText`、`switchNameMatchScore`/`longestCommonRuneSubstring`（改名泛化）、`wantsAllDevices`（自然语言处理）。
- 新增：契约解析与校验、通用 preflight/verify 引擎、实体缓存、验证结论消息。

## 6. 验收标准

1. audio-wake 全仓 grep 不再出现 `list_switches`/`set_switch`/`get_switch`/`摄像头`/`开关` 业务字样（测试 fixture 中构造契约 JSON 的除外）。
2. 单测：契约解析（合法/非法/缺字段）、preflight 零匹配/唯一匹配/歧义/全部、verify 通过/不匹配/回读错误、实体缓存 TTL、无契约回退。
3. `go test ./...` 两仓库全绿；`go build ./...` 通过。
4. 跨仓库联调口径：pi-panel 契约 JSON 与客户端解析字段完全一致（早期契约审查核对）。
