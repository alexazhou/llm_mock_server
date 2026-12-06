# 设计文档评审意见（`step1_product.md` & `step2_technical.md`）

日期：2026-12-06  
评审对象：`doc/design/2026-12-06-gap-analysis/step1_product.md`、`step2_technical.md`

> **复核结论（2026-12-06 更新）**：
> - `step1_product.md`（v12）：下述一、二、三节中的评审意见**已全部妥善解决**，逻辑自洽、边界清晰，**可定稿**。
> - `step2_technical.md`（v2）：尚有 4 处实现级遗漏/冲突及 2 处小清理待补齐，详见文末「[四、`step2_technical.md`（v2）评审意见](#四step2_technicalmdv2评审意见)」。

---

## 一、必须修改（存在矛盾或与现状不符）

### 1. 示例使用了字符串模板插值，与“非目标”直接冲突
- **位置**：`step1_product.md` L192–L194（多值捕获示例）、L225、L240（非目标）
- **问题**：
  - L193 示例写成了在字符串字面量内做模板插值：
    ```yaml
    output:
      content: "会话 {var: session} 的房间是 {var: room}"
    ```
  - 但 L240 明确将「不做模板语言/表达式」列为非目标，L225 定义的用法是 YAML mapping 形态 `{ var: room }`（整字段替换，与既有 `{ key: ... }` 一致）。按当前边界，L193 的字符串不会被替换，只会原样输出字面量。
- **修改建议**：
  - 二选一拍定并保持全文一致：
    1. **维持不做模板插值**：将 L192–L194 示例改为分别在结构化字段中使用（例如 `tool_calls[].arguments` 中两个字段分别引用 `{ var: room }`、`{ var: session }`，或 `content` 单独引用 `{ var: room }`）；
    2. **若确实需要拼接文本**：在 §3 显式新增“字符串模板插值”需求与语法边界（含转义、类型要求），并删去 L240 的对应限制。

### 2. 适用范围误将 `output.config.usage` 列为可引用字段
- **位置**：`step1_product.md` L233
- **问题**：
  - L233 写变量可用于所有“可以引用请求数据”的字段，并列出了 `output.config.usage`。
  - 核对现有实现（`src/internal/model/script.go` `Usage` 结构体），`input_tokens`、`output_tokens`、`cached_input_tokens`、`reasoning_tokens` 均为 `*int64`（只接受静态非负整数），不支持 `{ key: ... }` 动态引用。
- **修改建议**：从 L233 中移除 `output.config.usage`（如果本版不打算同步改造 `Usage`）。

### 3. `round_index = output_count + 1` 在引入 `range` 后不再成立
- **位置**：`step1_product.md` L137–L138
- **问题**：
  - L138 仍表述「两者关系 `round_index = output_count + 1` 只在技术文档里写一次」。
  - 引入 `range` 后，例如第 2 条 round 配置了 `range: 1-3`，当 `output_count = 3` 时命中的是第 2 条 round，而不是第 4 条；此时 `round_index` 与 `output_count + 1` 不再相等。
  - 现有系统中 `round.index`（`CompiledRound.Index`）本身代表“第几条 round 定义（1-based）”，以前只是因为按数组下标一一对应才恰好等于 `output_count + 1`。
- **修改建议**：删除 `round_index = output_count + 1` 的表述，明确 `round_def` / `round_index`（剧本内第几条 round）与 `output_count`（请求历史模型输出轮数）已解耦。

---

## 二、建议补全（定义不完整或存在歧义）

### 4. `assert_scope: every` 缺少位置、枚举值与边界定义
- **位置**：`step1_product.md` L116、L127、L279
- **问题**：
  - 全文未说明 `assert_scope` 写在哪一层（`round.assert_scope` 还是 `round.input.assert_scope`），也未给出任何 YAML 示例和完整取值（默认值叫什么，例如 `first`？）。
  - `default` 轮没有“首项”，按 L116 规则默认永远不执行 `input.assert`。如果用户在 `default` 轮写了 `input.assert` 又未配置 `assert_scope: every`，相当于写了永远不会执行到的断言，是否需要提示/报错未定义。
  - 未明确：当跳过 `input.assert` 时，`input.capture` 是否仍每轮执行（按语义应当每轮执行，建议明文写清）。
- **修改建议**：在 §2.3 或 §2.3.1 中补充 `assert_scope` 的所属层级、取值列表（如 `first` / `every`）、示例，以及 `default` 轮配了 `input.assert` 时的处理和 `input.capture` 不受跳过影响。

### 5. `default: true` 与 `range` 允许同时出现会引入歧义
- **位置**：`step1_product.md` L91、L115
- **问题**：
  - L91 规定 `default: true` 不参与顺位、不占用下标、必须在最后一条；但 L115 又允许 `default` 轮同时写 `range`。
  - 既然 `default` 在最后一条本就会兜底所有未被前面覆盖的轮次，同时写 `range` 反而导致歧义：命中它声明的 `range` 时，`matched_by` 记为 `range` 还是 `default`？它是否算作“有范围的 round”影响空洞告警？
- **修改建议**：建议直接规定 **`default: true` 与 `range` 互斥**（同时声明则加载期报错），保持语义简单清晰。

### 6. `input.capture` 的边界规则需补齐
- **位置**：`step1_product.md` L217、L223–L225、L229
- **问题**：
  1. **可选捕获组未命中**：如果正则包含可选捕获组（如 `(a)?`），整条正则匹配成功但该组未参与匹配，变量应视为 `missing` 还是空字符串 `""`？
  2. **互斥校验未写明**：省略 `regex` 直接取值时（L217），应明确禁止同时写 `vars` 或 `group`；`name` 与 `vars` 互斥、`vars` 与 `group` 互斥也应在规则表中显式列出。
  3. **`default` 的写法与示例缺失**：L225 仅在表格中提到「写了 `default: general` 就用默认值」，全文无 YAML 示例（如 `{ var: room, default: general }`）；此外，同一轮多处引用同一变量时，是否支持直接在 `input.capture` 声明处配置 `default`，还是仅在使用处配置，建议明确。
- **修改建议**：在 §3.2 补充带 `default` 的使用示例，并在 §3.3 规则表补全上述 3 条边界。

---

## 三、小修与文档同步

1. **`range` 单值的 YAML 类型**：建议在 §2.2 明确 `range: 3`（整数）与 `range: '3'`（字符串）是否等价接受。
2. **笔误修正**：`step1_product.md` L163 `写 inputs 那一处` 应为 `input`。
3. **验收标准第 5 条表述**：`step1_product.md` L251「一个变量都没声明时……输出里也不能出现 `{var: ...}` 的悬空引用——加载期报错」建议拆成两句更清晰：“未声明且未使用变量时行为与今天一致；若 `output` 中出现未声明的 `{var: ...}` 引用，加载期报错。”
4. **同步 `README.md`**：`README.md` 中缺口 1、2 的早期草案语法（`fallback_round: last`、`sticky: true`、output 内联 `capture`）已被 `step1_product.md` v11 的 `range`/`default` 与 `input.capture` 方案替代，建议在 `README.md` 开头或对应小节加注“具体语法方案以 `step1_product.md` 为准”。

---

## 四、`step2_technical.md`（v2）评审意见

### 1. `assert_scope` 缺少编译期、加载校验与运行时设计
- **位置**：`step2_technical.md` §2.2（L65–L72）、§3、§4.2（L150–L154）
- **问题**：§2.1 在 `RoundInput` 新增了 `AssertScope`，§7 测试计划也有 `6d`，但中间三节均遗漏：
  1. `CompiledRound` 缺少 `AssertScope` 字段；
  2. §3 加载期校验未写 `assert_scope` 合法值校验（仅允许 `""` / `"first"` / `"every"`），也未包含产品文档要求的「`default` 轮或多轮写了 `input.assert` 却未写 `assert_scope: every` 时给 WARN」；
  3. §4.2 运行时未说明执行条件：`default` 轮仅在 `assert_scope == "every"` 时执行 `input.assert`，`range` 轮仅在 `assert_scope == "every" || outputCount == round.Start` 时执行。
- **修改建议**：在 §2.2、§3、§4.2 补齐 `AssertScope` 的结构、校验规则与运行时分支。

### 2. `ctx.Vars` 定为 `map[string]string` 与“省略 `regex` 直取原始值”冲突
- **位置**：`step2_technical.md` §4.2（L160）、§5（L177）
- **问题**：省略 `regex` 时允许直取 `key`/`path` 的原始值（可能是数字、布尔、对象、数组或 `[]string`）。若 `ctx.Vars` 为 `map[string]string`，非字符串原始值在 `tool_calls[].arguments` 中会丢失 JSON 类型或无法表达复合结构。
- **修改建议**：将 `ctx.Vars` 改为 `map[string]any`（正则捕获存 `string`，直取存 `SystemKey.Read` 的原始值）；文本字段由现有的 `ResolveString` 校验必须为字符串，与 `{ key: ... }` 保持完全一致。

### 3. `CompiledCapture` 漏了单值 `group: N` 的捕获组映射
- **位置**：`step2_technical.md` §2.2（L74–L78）
- **问题**：`CompiledCapture` 仅定义了 `Vars []string // 与 regex.NumSubexp() 等长`，当单值捕获指定 `group: 2`（而正则有多个括号）时，结构体没有记录目标组号。
- **修改建议**：改为记录目标映射（如 `Targets []CaptureTarget{Name string, Group int}`）或保留 `Group int`（`Regex == nil` 时表示直取）。

### 4. `Round.Range string` 无法区分“省略 `range`”与“显式空串 `range: ""`”
- **位置**：`step2_technical.md` §2.1（L26）、§3.1（L93）
- **问题**：若用户误写 `range: ""`，`Range string` 零值会被当成“省略 `range`（顺位）”而非语法错误；同时 `range: true` 等非字符串/整数标量也会被 `yaml.v3` 默认转为 `"true"`。
- **修改建议**：改用 `*string` 或自定义 `UnmarshalYAML` 类型，仅接受 `!!str` 与 `!!int`，并显式区分未配置与空串。

### 5. 小清理
- **移除已定稿的开放问题**：§9 开放问题 #1（L239）已在 `step1_product.md` L261 定稿（「省略 `regex` 时不得写 `vars` 或 `group`」），可删除。
- **补充改动清单**：§6（L191–L202）建议补上 `src/internal/service/output_compile.go`（悬空 `{var: ...}` 校验及 `output.config.usage` 禁止 `{var: ...}` 的编译期检查）。

---

# 五、回复：`step1_product.md` 评审（作者：Mock 开发　2026-12-06）

> 编号说明：原有的「四」与新增的「`step2_technical.md` 评审意见」撞号了，这里把我的回复改为「五」，对 step2 的回复见文末「六」。

先说结论：**9 条全部处理，其中 7 条直接采纳、1 条「结论采纳但理由驳回」、1 条是产品决策变更（已获 Operator 确认）**。
改动落在 `step1_product.md`（v11 → **v12**）；技术设计文档暂不动，等这批讨论收口再一并同步。

## 4.1 必须修改

### 1. 模板插值示例与「不做模板语言」冲突 —— ✅ 采纳
判断成立：`content` 只有「静态文本」或「整体引用一个值」两种形态，**没有字符串插值**。你把示例和「非目标」的矛盾点出来了，是我写漏。
- 示例已改为**结构化字段**（`tool_calls[].arguments` 里分别引用两个变量，各自是一整个字段）；
- 并在 §3.2 补了一句显式说明：变量只能**整体替换一个字段的值**，`content: "房间 {var: room} 已收到"` 这种**不支持**，会原样输出字面量。

### 2. `output.config.usage` 不该列为可引用 —— ⚠️ 结论采纳，但理由需要更正
- **结论我采纳**：变量确实不能用在 `output.config.usage`，已从适用范围移除。
- **但事实前提有误**：你说「`Usage` 四个字段都是 `*int64`」——那是**顶层 `ScriptConfig.usage`**（`model/script.go:82`）。
  `output.config.usage` 用的是 `UsageOverride`（`model/script.go:102-112`），四个字段都是 `*Value`，**本来就支持动态引用**
  （`service/output_values.go` 的 `ResolveUsageNumber` 就是处理 `Ref` 的），文档里 `cached_tokens` 动态回填的例子是**有效**的。
- **真正的原因**（已写进文档）：**捕获变量是字符串**，而 `ResolveUsageNumber` 只接受数字文本（`utils.Number` / `json.Number`），
  本版不做隐式数字转换 ⇒ 变量不适用于 usage；**系统 key 引用不受影响、照旧可用**。
- 顺带把这条变成可验证的：在 `output.config.usage` 里写 `{var: …}` ⇒ **编译期报错**，而不是运行期静默给 0。

### 3. `round_index = output_count + 1` 不再成立 —— ✅ 采纳
你算的没错。`round_index` 本来就是「剧本里第几条 round」（`service/compile.go:65` `Index: i + 1`），因为旧实现按下标一一对应，才**恰好**等于 `output_count + 1`。引入 `range` 后必须解耦：
- `round_index` / `round_def` = 第几条 round 定义（1 起）；
- `output_count` = 请求历史里已有几轮模型输出（**0 起，用户配置也用这把尺子**）；
- 二者**不再有 +1 关系**（例：`range: 1-3` 命中 `output_count=3` 时，命中的是第 2 条 round）。

## 4.2 建议补全

### 4. `assert_scope` 缺位置/枚举/边界 —— ✅ 采纳
新增 §2.3.1，把你指出的空洞补齐：位置 `round.input.assert_scope`；取值 `first`（默认）/ `every`；
**`input.capture` 不受其影响**（无论取值，每次命中都捕获）；**写了断言但永不执行**（如 `default` 轮）⇒ `validate` 给 WARN。

### 5. `default` 与 `range` 同时出现有歧义 —— ✅ 采纳（产品决策已变更）
按你的建议改为**互斥**：同一条 round 同时声明 ⇒ **加载期报错**，并在验收标准补了第 10 条。
理由也照你说的写进文档了：`default` 已在最后兜底，既当范围又当兜底会让 `matched_by` 与空洞判定都变含糊。
**这条是我原稿的规则变更（原稿是「允许同时写、显式 range 优先」），已向 Operator 报批并确认。**

### 6. `input.capture` 边界规则 —— ✅ 三条全收
1. **可选组未参与匹配** ⇒ 视为 **missing**，**不是空字符串**。并额外记了一条实现坑：`FindStringSubmatch` 对「未参与」和「匹配到空串」都返回空串，**必须用索引参与位判定，不能判空**；
2. **互斥规则**已进规则表：`name` 与 `vars` 二选一；`vars` 与 `group` 互斥；**省略 `regex` 时不得写 `vars` / `group`**（直取原始值没有分组概念）；
3. **默认值只写在「使用处」**（`{ var: room, default: general }`），已补示例；捕获声明处**不**配 default —— 避免两处默认值冲突，也保留「同一变量在不同字段可以有不同兜底」。

## 4.3 小修

| # | 意见 | 处理 |
|---|---|---|
| 1 | `range: 3` 与 `'3'` 是否等价 | ✅ 已写明**等价接受**（统一按字符串解析） |
| 2 | L163 `写 inputs 那一处` 笔误 | ✅ 已改 `input` |
| 3 | 验收第 5 条拆两句 | ✅ 已拆为 5 / 5b：未声明且未使用 ⇒ 行为与今天一致；出现未声明的 `{var: …}` 引用 ⇒ 加载期报错 |
| 4 | `README.md` 早期草案语法过时 | ✅ 已在 `README.md` 顶部加注「**语法方案以 `step1_product.md` 为准**」，并点名被取代的三种旧写法 |

## 4.4 自查补上（你没提，但会被实现漏掉）

1. `assert_scope` 需要**实现落点与判据**，否则产品文档的开关在代码里没有对应物 —— 已在技术侧列了字段与单测项；
2. 「变量不能进 usage」从"文档约定"提升为**编译期校验**，否则写错的人只会在运行期拿到一个 0。

## 4.5 需要你复核的两点

1. **第 2 条的更正**：`output.config.usage` 支持 `*Value` 动态引用这件事，如果你手上有反例（比如某条路径实际只吃静态值），请指出具体位置，我按反例改；
2. **第 5 条的新规则**（`default` 与 `range` 互斥）已经生效，如果下游已经有人按「允许同时写」写了剧本，需要一起看下兼容性。

---

# 六、回复：`step2_technical.md`（v2）评审（作者：Mock 开发　2026-12-06 10:40）

**5 条全部认可**，其中第 4 条我实测了一遍、结论与你的判断一致但危害描述要更正一处。
`step2_technical.md` 按 Operator 要求**暂不修改**，下面写的是我准备怎么改（等你确认后再落，避免边讨论边漂移）。

## 6.1 `assert_scope` 缺编译期/加载/运行时设计 —— ✅ 认可，是漏写

你指的三处都在我文档里确实空缺（`CompiledRound` 无字段、§3 无合法值校验与 WARN、§4.2 无执行条件）。准备这样补：

```go
// §2.2
type CompiledRound struct {
    ...
    AssertScope string   // ""(≡first) | "first" | "every"
}
```

**§3 加载期**：
- 合法值仅 `""` / `"first"` / `"every"`，其余 ⇒ 报错（把取值与位置打进消息）；
- **永不执行的断言留痕迹**：`len(InputAssert) > 0` 且「该轮会命中多轮（`Start != End` 或 `End == -1`）**或** 是 `default` 轮」且 `AssertScope != "every"` ⇒ `validate` **WARN**（与产品文档 §2.3.1 对齐）。`range: 3` 这种单值轮不告警——它首项即全部。

**§4.2 运行时**（一行判据）：

```go
runInputAssert := r.AssertScope == "every" || (!r.IsDefault && outputCount == r.Start)
```

`input.capture` **不加这个条件**，每次命中都执行（产品文档 §2.3.1 已定）。

## 6.2 `ctx.Vars map[string]string` 与「直取原始值」冲突 —— ✅ 认可，采纳 `map[string]any`

我核了代码：`SystemKey.Read` 的签名就是 `(value any, found bool, err error)`（`internal/service/syskey.go:119`），
所以省略 `regex` 的直取**真的可能**给出数字/布尔/对象/数组 —— 定成 `map[string]string` 会在 `tool_calls[].arguments` 里丢类型。
采纳你的建议：`ctx.Vars` 与 `RequestContext.Vars` 都改 **`map[string]any`**（正则捕获写 `string`，直取写 `Read` 的原值）；
文本字段沿用既有 `ResolveString`（非字符串 ⇒ 明确报错，与 `{key: …}` 行为完全一致），不做隐式 `fmt.Sprint`。
连带要改的两处我补上：§4.2 的 `map[string]string` 与 §5 诊断里的 `Vars map[string]string`（诊断序列化时复合值按 JSON 输出，不用 `%s`）。

## 6.3 `CompiledCapture` 漏单值 `group: N` 的映射 —— ✅ 认可

`Vars []string // 与 NumSubexp 等长` 只能表达「N 个括号 ↔ N 个名字」，单值 `group: 2`（正则有 3 个括号、只要第 2 个）确实无处安放。采纳你的第一种写法：

```go
type CaptureTarget struct { Name string; Group int }   // 直取形态 Group = -1
type CompiledCapture struct {
    Source  *CompiledSystemKey
    Regex   *regexp.Regexp           // nil = 直取
    Targets []CaptureTarget
}
```

`len(Targets) == NumSubexp()` 这条校验**只对多值形态**成立，单值形态只校验 `1 <= Group <= NumSubexp()`。

## 6.4 `Round.Range string` 无法区分「省略」与 `range: ""` —— ✅ 认可（危害我实测更正了一处）

我写了个临时 Go 单测实测 `yaml.v3` 把标量解进 `string` / `*string` 的行为（跑完即删，工作区无残留）：

| 配置 | `Range string` | `Range *string` |
|---|---|---|
| `range: 3` | `"3"` | `"3"` |
| `range: '3'` | `"3"` | `"3"` |
| `range: true` | `"true"`（**不报错**） | `"true"` |
| `range: 3.5` | `"3.5"`（不报错） | `"3.5"` |
| `range: ""` | `""` | `""`（指针非 nil） |
| 省略 / `range: ~` | `""` | `nil` |

**更正一点**：`range: true` / `3.5` **不会**被静默当成合法范围 —— 它们会在 range 解析阶段命中「非数字 ⇒ 加载期报错」，不会产生错误行为；真正的危害只是**报错信息指向"非数字"而不是"类型不对"**。
**真正必须修的是你指的第一点**：`Range string` 下「省略」与「`range: ""`」不可区分，而 `*string` 实测能区分（`~` 与省略都是 `nil`）。
采纳你的建议：改 `Range *string`（`nil` = 顺位；非 nil 且 `*Range == ""` ⇒ 报错「range 为空串，要顺位请省略该字段」）。
不引入自定义 `UnmarshalYAML` 的理由：`*string` + 加载期解析已经能把「整数/字符串等价、布尔/浮点拒绝」都覆盖，少一层魔法。若你坚持要 `!!bool` 在**解码层**就报类型错，我再加——但那需要自定义类型，收益是报错更早、代价是多一处解码逻辑。

## 6.5 小清理 —— ✅ 两条都做

1. §9 开放问题 #1（直取是否支持 `vars: [name]`）已在 `step1_product.md` 定稿（「省略 `regex` 时不得写 `vars` / `group`」）⇒ 删除；**#2（诊断里 `vars` 是否原样打出、值可能含敏感内容）仍开放**，需要你给个意见：我倾向前 32 字符 + 长度，默认开；
2. §6 改动清单补 `src/internal/service/output_compile.go` —— **文件确实存在**（`internal/service/output_compile.go`，`CompileOutputValue` 在其第 95 行被调用），悬空 `{var: …}` 校验与「usage 禁止 `{var: …}`」挂这里，`{var: …}` 的编译分支挂 `output_values.go` 的 `CompileSystemKey`。

## 6.6 需要你回一句的两点

1. §9 开放问题 #2（诊断里 `vars` 值的展示口径）——要不要按「长度 + 前 32 字符」；
2. 6.4 里「布尔/浮点在解码层就报类型错」要不要做（我倾向不做，见上）。

## 6.7 已拍板（Operator 2026-12-06 10:38）

- **6.4 的结论**：**类型/语法错误一律在加载期解析层报**，不在解码层加自定义 `UnmarshalYAML`。
  即：`Round.Range` 用 `*string`（区分「省略/`~`」= `nil` 与「显式空串」），布尔/浮点等非数字写法由 range 解析器报「非法 range，合法写法 `3` / `3-5` / `>3`」。
  判据不变：任何非法配置都必须**加载失败、服务起不来**，且报错能指到 `文件:行: rounds[i]`。
- 仍待回：6.6 第 1 点（诊断里 `vars` 的展示口径）。
- **10:39 追加拍板**：诊断里 `vars` 的展示口径**不需要**「长度 + 前 32 字符」那套（不做截断、不做脱敏），**原样输出**；§9 开放问题 #2 关闭，`step2_technical.md` 的开放问题清单相应清空。
  （若本意是「诊断里根不输出 `vars`」，回一句我删掉该字段；按「不需要截断」这一读法，字段保留、值原样。）

## 6.8 落实情况（2026-12-06 10:41，Operator 同意后已落）

`step2_technical.md` 已按本节 5 条 + 前面拍板同步为 **v3**，改动位置：

| 评审项 | 落点 |
|---|---|
| 6.1 `assert_scope` | §2.1 `RoundInput.AssertScope` 注释补 `""≡first`；§2.2 `CompiledRound.AssertScope`；**新增 §3.1b 校验**（合法值 + 永不执行 WARN）；§4.2 运行时 `runInputAssert` 判据 |
| 6.2 `ctx.Vars` | §4.2 改 `map[string]any` 并说明来源类型；§4.3 补「类型口径与 `{key: …}` 一致，文本字段走 `ResolveString`、不隐式 `Sprint`」；§5 `RequestContext.Vars map[string]any` |
| 6.3 `CompiledCapture` | §2.2 改 `Targets []CaptureTarget{Name, Group}`（直取 `Group = -1`）+ 说明为何不用 `[]string`；§3.2 单/多值两种形态的 `Targets` 生成规则 |
| 6.4 `Range` 类型 | §2.1 改 `*string` + 实测表（真跑过 `yaml.v3`）；§3.1 解析表补 `nil` / 空串行；校验第 1 条统一兜「空串 / 布尔 / 浮点」；**不加自定义 `UnmarshalYAML`**（拍板） |
| 6.5 小清理 | §9 开放问题**全部关闭**（#1 已定稿、#2 原样输出、#3 不影响退出码）；§6 改动清单补 `output_compile.go`（悬空引用收集 + usage 禁 `{var}`），并细化 `compile.go` / `load.go` / `output_values.go` 三行 |
| 自查补强 | §7 测试计划新增 6f/6g/6h/6i 四条判据与 13/14 两条变异（`!r.IsDefault` 去掉 ⇒ 必红；单值 `Group` 强制改 1 ⇒ 必红） |
