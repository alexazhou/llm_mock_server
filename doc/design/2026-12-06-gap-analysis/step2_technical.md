# 技术设计：轮次范围 `range` / 兜底 `default` / 输入捕获变量

版本：v3（v2 + `step2` 评审 5 条 + Operator 拍板：`Range` 改 `*string`、`AssertScope` 补齐三节、`ctx.Vars` 改 `map[string]any`、`CompiledCapture` 加组映射、开放问题清空）　｜　日期：2026-12-06　｜　对应产品文档：`step1_product.md` v12

---

## 1. 范围

实现产品文档里的两项能力：

1. **`range` + `default`**：每个 round 显式声明覆盖的 `output_count` 区间；最多一条 `default` 兜底（必须最后）。
2. **`input.capture` + `{var: …}`**：在 round 的 input 里按正则捕获变量，output 里按名字引用。

不改：协议适配、output steps、capture 窗口、counters 语义、现有剧本行为。

## 2. 数据结构变更

### 2.1 `model/script.go`

```go
type Round struct {
	Input   *RoundInput   `yaml:"input"`
	Output  *RoundOutput  `yaml:"output"`
	Outputs []RoundOutput `yaml:"outputs"`

	Range   *string `yaml:"range"`  // nil = 顺位；"3" | "3-5" | ">5"（也接受 "6-"）
	Default bool    `yaml:"default"` // 兜底轮：不参与顺位，必须最后一条，最多一条
}

type RoundInput struct {
	Assert      AssertionList `yaml:"assert"`
	AssertScope string        `yaml:"assert_scope"` // ""(等价 first) | "first" | "every"
	Capture     []Capture     `yaml:"capture"`      // 新增
}

// Capture 一条捕获声明：正则 + 变量名（单值用 Name，多值用有序 Vars）。
type Capture struct {
	Name  string   `yaml:"name"`
	Vars  []string `yaml:"vars"`
	Key   string   `yaml:"key"`
	Field string   `yaml:"field"`
	Mode  string   `yaml:"mode"`
	Path  string   `yaml:"path"`
	Regex string   `yaml:"regex"`
	Group *int     `yaml:"group"`
}
```

> **`Range` 为什么是 `*string`**：`string` 零值无法区分「省略 `range`」与「显式写了空串」。实测（`yaml.v3`，临时单测）：
> `range: 3` / `'3'` → `"3"`（整数自动转文本，所以我们不用为"整数要不要接受"单独写分支）；`range: true` → `"true"`、
> `3.5` → `"3.5"`（解码期**不报错**）；`range: ""` → 指针非 nil 指向 `""`；省略与 `range: ~` → `nil`。
> 结论：**类型/语法错误一律在加载期解析层报**（`nil` = 顺位；非 nil 且空串 ⇒ 报错；布尔/浮点 ⇒ 报「非法 range」），
> **不在解码层加自定义 `UnmarshalYAML`**（Operator 拍板 2026-12-06）：两个关卡的最终效果都是"加载失败、服务起不来"，
> 而解析层的报错能给出合法写法示例，比 yaml 库的 `cannot unmarshal !!bool` 更好懂。

变量引用沿用现有「值引用」通道：在 `model.SystemKeyRef` 上加一个互斥字段

```go
type SystemKeyRef struct {
	Key  string `yaml:"key"`  // 系统 key（既有）
	Var  string `yaml:"var"`  // 新增：引用本轮捕获变量；与 Key 互斥
	...
}
```

> 复用 `SystemKeyRef` 而不是新造类型，是因为 output 里每个"可动态取值"的字段已经走
> `asOutputValueRef` → `CompileSystemKey` 这条链；加一个分支比复制一套解析更省、也更难漏字段。

### 2.2 `service/compile.go`

```go
type CompiledRound struct {
	Index       int
	Start, End  int              // End = -1 表示「到结尾」（>N 形态）
	IsDefault   bool
	AssertScope string           // ""(等价 first) | "first" | "every"
	InputAssert []*CompiledAssertion
	Captures    []*CompiledCapture  // 预编译正则 + 变量映射
	Outputs     []CompiledOutput
}

// CaptureTarget 一条「括号序号 → 变量名」映射。直取形态（Regex == nil）Group = -1。
type CaptureTarget struct {
	Name  string
	Group int
}

type CompiledCapture struct {
	Source  *CompiledSystemKey  // key/field/mode/path
	Regex   *regexp.Regexp      // nil = 省略 regex，直取 Source 的原始值
	Targets []CaptureTarget     // 多值形态：len == Regex.NumSubexp()；单值形态：恰好 1 项，Group 为用户指定或默认 1
}
```

> 为什么是 `Targets` 而不是 `Vars []string`：「`len(vars) == NumSubexp()`」只描述**多值形态**；
> 单值形态允许 `group: 2`（正则有 3 个括号、只要第 2 个），`[]string` 无处安放这个组号。用统一的映射表后，
> 两种形态在运行期是同一段代码：`for _, t := range Targets { if 组 t.Group 参与匹配 { vars[t.Name] = m[t.Group] } }`。


## 3. 加载期：解析与校验

### 3.1 `range` 解析

| 输入 | Start | End |
|---|---|---|
| 省略 / `~`（`Range == nil`） | `prev.End + 1`（无 prev ⇒ 0） | `= Start` |
| `""`（显式空串） | — | **报错**（"要顺位请省略该字段"），见校验 1 |
| `"3"` | 3 | 3 |
| `"3-5"` | 3 | 5 |
| `">5"` / `"6-"` | 6 | -1 |
| `3`（YAML 整数） | 3 | 3 |

> 单值同时接受整数与字符串（`range: 3` 与 `range: '3'` 等价）；统一按字符串解析，避免整数/字符串两套分支。
> `yaml.v3` 把任何标量解进 `*string` 都不报错（实测 `true` → `"true"`、`3.5` → `"3.5"`），所以**类型错误在下面第 1 条统一兜住**。

`prev` = **上一条"有显式 range"的 round**；**`default` 轮不参与**（不推进 `prev`、不消耗下标）。

校验（任一失败 ⇒ 加载失败，报 `文件:行: rounds[i]: …`）：

1. 语法非法（负数、`5-3`、`3-3-3`、`>-1`、非数字如 `true` / `3.5`）⇒ 报错，并给出合法示例；**显式空串 `range: ""` ⇒ 同一处报错**（"`range` 为空串；要顺位请省略该字段"）；
2. `Start/End` 与任何已声明区间**重叠** ⇒ 报错并指出两条 round 的下标；
3. `End == -1` 的 round **必须是最后一条**（`default` 轮除外，见 4）⇒ 否则报错；
4. `default: true`：**最多一条**、**必须在最后一条**、**不参与顺位**、**与 `range` 互斥**（同时写 ⇒ 报错）；
5. 相邻区间存在空洞：无 `default` ⇒ **WARN**（写 stderr；不影响加载）；有 `default` ⇒ 不提示。

> 为什么用 WARN 不是 ERROR：故意留洞（"这一轮就该失败"）是合法用法；但漏写一轮是高频事故，必须留痕迹。

### 3.1b `assert_scope` 校验

1. 合法值仅 `""`（等价 `first`）/ `"first"` / `"every"`，其余 ⇒ 报错（消息里带位置 `rounds[i].input.assert_scope`、给出的值与合法取值）；
2. **永不执行的断言必须留痕迹**：`len(InputAssert) > 0` 且 `AssertScope != "every"` 且该轮属于
   「会命中多轮」的形态（`Start != End`，含 `End == -1`）**或** 是 `default` 轮 ⇒ **WARN**
   （"这条 `input.assert` 只会在这条 round 的首项执行一次，`default`/中间轮次不会执行；需要每次都校验请写 `assert_scope: every`"）；
   `range: 3` 这类首项即全部的单值轮不告警。
3. `input.capture` **不受** `assert_scope` 影响（两种取值下每次都执行），因此不参与上述告警判定。

### 3.2 `capture` 校验

1. `key` 必填且必须是已知系统 key（复用 `CompileSystemKey` 的校验，含 `field`/`mode`/`path` 合法性）；
2. `regex` 可省（省则直取 key/path 的原始值）；给了就必须 `regexp.Compile` 成功；
3. `name` 与 `vars` **二选一**，不能都写/都不写；
4. 用 `regex` 时：`regex.NumSubexp() > 0`（无括号 ⇒ 报错"要捕获必须含捕获组"）；
4b. 互斥：`name` 与 `vars` 二选一；`vars` 与 `group` 互斥；**省略 `regex` 时不得写 `vars` / `group`**；
   - 单值形态：`group` 省略 ⇒ 1；`group` 超出 `NumSubexp()` ⇒ 报错；编译结果 `Targets = [{Name, Group}]`（**恰好 1 项**，正则可以有多余括号）；
   - 多值形态：`len(vars)` 必须 == `NumSubexp()`，否则报错（"正则 3 个括号，只给了 2 个名字"）；编译结果 `Targets = [{vars[0],1},{vars[1],2},…]`；
5. 变量名：`^[A-Za-z_][A-Za-z0-9_]*$`；不得与系统 key 前缀（`request.` / `script.` / `round.`）同名；**同一 round 内重名** ⇒ 报错；
6. **悬空引用**：编译 output 时收集所有 `{var: X}` 引用，与本 round 声明的变量集合比对，未声明 ⇒ **编译期报错**（不能等运行期）。

### 3.3 与既有校验的关系

- 顶层 `assert`、`input.assert`、`when` 的校验逻辑**不变**：`capture` 不参与 `when`/断言求值（产品文档 §3.5 已定：断言不引用变量）；
- `strict YAML`（未知字段拒绝）自然覆盖新字段拼写错误。

## 4. 运行时：选择与求值

### 4.1 `LocateRound` 改造（`service/select.go:20`）

```go
func LocateRound(script *CompiledScript, outputCount int) (*CompiledRound, MatchKind, *model.FrameworkError) {
    for i := range script.Rounds {
        r := &script.Rounds[i]
        if r.IsDefault { continue }
        if outputCount >= r.Start && (r.End == -1 || outputCount <= r.End) {
            return r, MatchByRange, nil
        }
    }
    if d := script.DefaultRound; d != nil {
        return d, MatchByDefault, nil
    }
    ferr := NewFrameworkError(CodeRoundNotFound, ...)   // 错误码不变，兼容既有断言与文档
    ferr.WithDetails("output_count", outputCount).
         WithDetails("ranges", script.RangeSummary())   // 新增：把已声明区间打出来，便于定位
    return nil, MatchByNone, ferr
}
```

- 扫描顺序 = YAML 顺序；因加载期已保证**不重叠**，顺序不影响正确性（不引入"先声明者优先"的隐性语义）；
- 未命中且无 default ⇒ 仍 `mock_round_not_found`（**错误码与标题不变**，只加 details，避免破坏既有断言）。

### 4.2 捕获求值时机（`service/request.go:205` 之后）

```
选定 round → 执行顶层 assert → 【条件】执行该 round 的 input.assert → 【新增】执行 input.capture
          → 写 ctx.Vars → 分配 request.count → 匹配 output → prepare/write
```

- **`input.assert` 的执行条件**（`assert_scope`，产品文档 §2.3.1）：

  ```go
  runInputAssert := r.AssertScope == "every" || (!r.IsDefault && outputCount == r.Start)
  ```

  即 `first`（默认）只在「本轮的**首项**」执行；`default` 轮在 `first` 下**不执行**（它没有"首项"概念）；
  `every` 每次命中都执行。`range: 3` 这种单值轮首项即全部，两种取值行为一致。
- `input.capture` **在 assert 之后**（断言失败时不做无用的正则），且**不受 `assert_scope` 影响**：每次命中都执行；
- 捕获失败（整条正则不匹配）**不报错**，该变量不入 `ctx.Vars`（= missing），由使用处决定 default 或报错（产品文档 §3.3）；
- **可选捕获组未参与匹配**（如 `(a)?`）：同样按 missing 处理，**不写入空字符串**（`FindStringSubmatch` 该组返回空串，需用索引/长度判定而不是判空，避免"未参与"与"匹配到空串"混淆）；
- 变量值来源决定类型（见 §4.3）：正则捕获写 `string`；省略 `regex` 的**直取写 `SystemKey.Read` 的原值**（可能是数字/布尔/对象/数组）。
  因此 `ctx.Vars` 是 **`map[string]any`**（不是 `map[string]string`，否则直取会丢 JSON 类型）；
- `ctx.Vars` 是**每请求局部**的，不跨请求、不参与 counters。

### 4.3 变量解析（`service/output_values.go`）

- `CompileSystemKey` 增加 `Var` 分支：编译期只校验"名字合法"，运行期从 `ctx.Vars` 取；
- `CompiledText.Resolve` / `CompiledValue.Resolve` 增加：`Var` 命中 ⇒ 返回值；未命中 ⇒ 走**既有 missing 路径**
  （有 `default` 用 default；无 ⇒ `fmt.Errorf("%s is not present and has no default", …)` ⇒ 上层映射为 `mock_output_prepare_error`）；
- **类型口径与 `{key: …}` 完全一致**：变量值是 `any`，文本类字段（`content` / `reasoning` / `error.message` / `error.param`）
  仍走既有 `ResolveString`（非字符串 ⇒ 明确报错），**不隐式 `fmt.Sprint`**；
  `tool_calls[].arguments` 走 `CompiledValue`，原值直接按 JSON 序列化 ⇒ 直取来的数字仍是数字、对象仍是对象；
- 逻辑错误信息里必须**点名变量名 + 来源 key + 正则**（产品文档 §3.3 的可验证项）；
- **变量不适用于 `output.config.usage`**：`UsageOverride` 的四字段虽是 `*Value`（支持系统 key 引用），但变量值是字符串，`ResolveUsageNumber` 只接受数字文本（`utils.Number` / `json.Number`），本版**不做隐式数字转换** ⇒ 在 usage 里用 `{var: …}` 应于编译期报错（明确提示"usage 只接受数字或系统 key 引用"）。

## 5. 诊断与可观测

`model.RequestContext` 新增：

```go
RoundDef  int            // 实际生效的剧本内 round 序号（第几条）
MatchedBy string         // "range" | "default" | "unmatched"
Vars      map[string]any // 本轮捕获结果（诊断用，不进响应；原样输出，不截断不脱敏——Operator 拍板）
```

> `Vars` 是 `map[string]any`（与运行时一致）：正则捕获是字符串，直取可能是数字/布尔/对象，序列化时按 JSON 原样输出，不用 `%s`。
> 展示口径**原样**、不做「长度 + 前 32 字符」截断（Operator 2026-12-06 拍板）。

`service/diagnostics.go` 输出：

```json
{"output_count":3,"round_def":1,"matched_by":"range","vars":{"room":"turn_status_1a2b3c4d"}}
```

- 既有 `round_index` 字段**保留**（1-based，兼容既有产出）；
- 用户侧文档统一看 `output_count` / `round_def` / `matched_by`。

## 6. 改动清单

| 文件 | 改动 |
|---|---|
| `src/internal/model/script.go` | `Round.Range/Default`、`RoundInput.Capture`、`Capture` 结构、`SystemKeyRef.Var` |
| `src/internal/service/compile.go` | `CompiledRound.Start/End/IsDefault/AssertScope/Captures`、`CompiledCapture.Targets`、`CompiledScript.DefaultRound`、区间索引 |
| `src/internal/service/load.go` | 加载期校验编排（range 解析 + 空串/类型报错、重叠、default 位置、空洞 WARN、`assert_scope` 合法值与不执行 WARN、capture 校验、悬空引用） |
| `src/internal/service/select.go` | `LocateRound` 改为区间匹配 + default + 新 details |
| `src/internal/service/request.go` | capture 求值、写 `ctx.Vars`、记录 `RoundDef/MatchedBy` |
| `src/internal/service/output_values.go` | `CompileSystemKey` 的 `Var` 分支、`CompiledText/CompiledValue` 的变量解析与 missing 路径 |
| `src/internal/service/output_compile.go` | 编译 output 时**收集 `{var: …}` 引用**（悬空引用校验的输入）、禁止 `output.config.usage` 里出现 `{var: …}`（编译期报错） |
| `src/internal/service/diagnostics.go` | 新诊断字段 |
| `src/examples/scripts/*.yaml` | 新增 2 个示例：`range-and-default.yaml`、`capture-var.yaml` |
| `src/internal/service/*_test.go` | 单测（见 §7） |
| `doc/.../configuration_reference.md` | 同步新增字段与规则 |

## 7. 测试计划

**单测**

1. `range` 解析表驱动：省略/`3`/`3-5`/`>5`/`6-`/非法值（各 1 例）；
2. 重叠检测：`0-2` + `2-4` ⇒ 报错且指出两条；`0-2` + `3-4` ⇒ 通过；
3. `default` 位置/数量：不在最后 ⇒ 报错；两条 ⇒ 报错；与 `>N` 共存时的优先级；
4. 顺位：省略时的 `Start` 计算（含 `default` 夹在中间不占位）；
5. `capture`：`vars` 数量不匹配 ⇒ 报错；无捕获组 ⇒ 报错；`group` 越界 ⇒ 报错；悬空引用 ⇒ 编译期报错；
6. `LocateRound`：命中 range / 命中 default / 都未命中 ⇒ `mock_round_not_found`（且 details 含 ranges 摘要）；
6b. `default` 与 `range` 同时声明 ⇒ 加载期报错；`range: 3` 与 `range: '3'` 等价；
6c. 可选捕获组 `(a)?` 未参与匹配 ⇒ 变量为 missing（不是空串），使用处无 default ⇒ 明确报错；
6d. `assert_scope`：`first`（默认）下命中区间中间不执行断言；`every` 下每次都执行；`input.capture` 两种取值下**都**执行；
6e. 在 `output.config.usage` 里用 `{var: …}` ⇒ 编译期报错（提示只接受数字或系统 key 引用）；
6f. `Range` 为 `*string`：省略与 `range: ~` 都走顺位；`range: ""` ⇒ 加载期报错；`range: true` / `3.5` ⇒ 加载期报「非法 range」；
6g. `assert_scope` 加载校验：`"once"` 之类非法值 ⇒ 报错；`default` 轮或多轮 round 写了 `input.assert` 却没 `every` ⇒ WARN（且不影响加载成功）；`range: 3` 单值轮不告警；
6h. 直取形态（省略 `regex`）的类型保真：从请求 JSON 取一个数字/布尔字段写进 `tool_calls[].arguments` ⇒ 序列化后仍是数字/布尔（不是 `"123"` 字符串）；写进 `content`（文本字段）⇒ 明确报错；
6i. 单值 `group: 2`（正则有 3 个括号）⇒ 取第 2 个括号的值（不是第 1 个）。

**集成（真实 HTTP）**

7. 一份 `range: 0` + `1-3` + `>3` 的剧本，`output_count` 0/1/3/4/99 各打一次，全部 200 且内容符合预期；
8. 一份带 `default` 的剧本，空洞与超界都命中 default；去掉 default 后同样请求回到 422；
9. capture 剧本：三种请求体（`A` / `B` / UUID）分别回填正确；不匹配时无 `default` ⇒ 明确报错。

**变异验证（证明判据不是空转）**

10. 把 `LocateRound` 的 default 分支删掉 ⇒ 第 8 项必红；
11. 把 `vars` 的顺序反转 ⇒ 第 9 项必红（两个值互换）；
12. 把悬空引用校验删掉 ⇒ 第 5 项必红；
13. 把 `runInputAssert` 里的 `!r.IsDefault &&` 去掉 ⇒ 第 6d 项中「`default` 轮不执行断言」的判据必红；
14. 把单值形态的 `Group` 强制改成 1（忽略 `group: N`）⇒ 第 6i 项必红。

## 8. 兼容性

- 无 `range` 的剧本：顺位规则使 `rounds[i]` 的 `Start = i`，与今天 `rounds[outputCount]` **逐值等价**；用现有 `src/examples` + 全量单测回归证明；
- 无 `capture` 的剧本：`RoundInput.Capture` 为空，零开销；
- 错误码 `mock_round_not_found` 名称/标题**不变**（只加 details），既有使用者不受影响。

## 9. 开放问题

**已全部关闭（2026-12-06）：**

1. ~~直取形态是否也允许 `vars: [name]`~~ ⇒ 产品文档定稿：**省略 `regex` 时不得写 `vars` / `group`**，直取只支持单值 `name`；
2. ~~诊断里 `vars` 的值要不要截断/脱敏~~ ⇒ Operator 拍板：**原样输出**，不做「长度 + 前 32 字符」；
3. ~~空洞 WARN 是否影响 `validate` 退出码~~ ⇒ 不影响退出码（WARN 只写 stderr），与既有 WARN 口径一致。

**新增待拍（不阻塞实现）：** 无。
