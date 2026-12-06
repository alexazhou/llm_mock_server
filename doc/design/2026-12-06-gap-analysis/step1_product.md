# 产品文档：剧本的两项表达力补强（轮次范围 `range` / 请求文本取值）

版本：v12 定稿（v11 + 评审 9 条回执 + Operator 确认 `default` 与 `range` **互斥**）　｜　日期：2026-12-06　｜　状态：已定稿
承接：`#446` 迁移实测（详见同目录 `README.md` 的缺口 1、缺口 2）

---

## 1. 要解决的问题（用户视角）

本服务的用户是**写测试的人**：他们用声明式剧本模拟 LLM，去驱动一个真实的被测系统。

一个 mock 要能让测试成立，必须做到两件事：

> **① 想要多少次，就有多少次。**
> **② 给谁的东西，就得像谁的东西。**

现在的剧本在这两条上各缺一块，于是"能表达的场景"被限制住了。

### 问题 1：应答次数有隐藏上限

剧本按「这次请求的对话历史里有几轮模型输出」来选应答（第 1 次用第 1 轮、第 2 次用第 2 轮……）。
剧本写了几轮就只有几轮，**之后再来请求直接失败**（`mock_round_not_found`）。

而"一次测试会触发几次调用"**不是剧本能预知的**：它由被测系统的调度决定（首轮、工具回调、重试、启动期续跑）。
结果是：写剧本的人必须**猜一个"够用的轮数"**，猜小了就失败，而且失败形态是"调用方报错"而不是"断言失败"——很难查。

**用户想要的**：一份剧本可以表达「**第一轮特殊，之后都用这一轮**」，不必写死总轮数。

### 问题 2：取不出请求文本里的值

剧本现在可以「判断请求里有没有某个词」，但**不能把请求文本里的一段内容取出来放进响应**。

典型场景：被测系统把房间名写在一大段提示词里（`roomName: turn_status_1a2b3c4d`），mock 要回一条"发消息到该房间"的工具调用，`room_name` 必须**等于请求里那个值**。
- 能判断：`请求里有没有 alice_private`（是/否）；
- 不能取值：`把 roomName: 后面那个值取出来`。

于是只能给固定的几个值各写一条分支；**每次运行都不同的值（UUID）永远表达不了**，只能退化成"不回复"或"回复到别处"。

**用户想要的**：在剧本里声明「**按正则从请求文本里取出这一段**」，并把它用在响应字段上（回复内容、工具调用参数、错误信息等）。

---

## 2. 功能一：每个 round 声明自己的轮次范围（`range`）

### 2.1 一句话定义

**每个 round 用 `range` 显式声明它负责"第几轮到第几轮"**：可以是一轮、一段闭区间，或"从某一轮起一直到结束"。

```yaml
version: 1
id: api
rounds:
  - range: 0                       # 第 1 次调用（output_count = 0）
    output: { content: "第一次调用的应答" }

  - range: 1-3                     # 第 2~4 次调用共用这一份（output_count = 1,2,3）
    output:
      tool_calls:
        - name: send_chat_msg
          arguments: { room_name: general, msg: "第 2~4 次调用都这样" }

  - range: '>3'                    # 第 5 次调用起，之后每次都用这一份（必须是最后一条）
    output:
      tool_calls:
        - name: finish_action
          arguments: { confirm_no_need_talk: true }
```

### 2.2 `range` 的取值词汇

| 写法 | 含义 |
|---|---|
| `range: 3` | 只覆盖 `output_count = 3` 的那次调用 |
| `range: 3-5` | 覆盖 `output_count` = 3、4、5 的三次调用（闭区间） |
| `range: '>5'` | 覆盖 `output_count > 5` 的**所有**调用（等价 `range: '6-'`；因 YAML 语法需加引号） |
| 省略 `range` | **顺位**：起点 = 上一条"有范围"的 round 的**结束下标 + 1**，终点 = 起点（即只占一轮）。第一条的起点是 `0` |
| 单值类型 | `range: 3`（整数）与 `range: '3'`（字符串）**等价接受**；其余形态一律按字符串解析 |
| `default: true` | 把这条声明为**兜底**：当请求的 `output_count` 没有被任何显式 `range` 覆盖时使用它 |

**下标从 0 开始，与框架里的 `output_count` 同一个数字**（`output_count` = 请求历史里已有的模型输出轮数）。
这样配置里写的数字，可以**直接对着请求记录里的 `output_count` 核对**，不需要做 ±1 换算——少一类 off-by-one 事故。

**顺位规则写清楚（这是原来隐含的逻辑）**：

```
第 1 条省略 range   → 覆盖 output_count = 0            （起点 0，单轮）
第 2 条 range: 1-3  → 覆盖 output_count = 1,2,3        （显式）
第 3 条省略 range   → 覆盖 output_count = 4            （上一条结束下标 3 + 1）
第 4 条 range: '>5' → 覆盖 output_count >= 6
```

注意：**`default: true` 的 round 不参与顺位计算**（它不占用任何下标），并且**只能写在最后一条**（见 2.3）。

### 2.3 兜底（`default`）与优先级

```yaml
rounds:
  - range: 0
    output: { content: "第一次调用的应答" }

  - range: 1-3
    output: { content: "第 2~4 次调用都这样" }

  - default: true                # 没有被上面任何 range 覆盖时（空洞、或超界）都用这条
    output: { content: "兜底应答" }
```

优先级与冲突规则：

| 情形 | 行为 |
|---|---|
| 请求落在某条显式 `range` 内 | 用该 round（**显式 range 永远优先于 default**） |
| 请求落在**没有任何 range 覆盖**的位置（空洞或超界） | 若有 `default` ⇒ 用 default 的 round（`matched_by=default`）；若没有 ⇒ `mock_round_not_found`（不静默） |
| 声明了**多个** `default: true` | **加载期报错**（最多一条） |
| `default: true` **不是最后一条** | **加载期报错**（兜底必须收尾，避免"兜底之后又冒出显式范围"这种读者要回头算的配置） |
| `default: true` 的 round **同时写了 `range`** | **加载期报错**（两者互斥）——`default` 已在最后兜底所有未覆盖轮次，"既是范围又是兜底"会让 `matched_by` 语义与空洞判定都变含糊 |
| `default` 的 round 命中 | 输入断言默认**不执行**（与"命中 range 非首项"同一规则）；需要校验时显式 `assert_scope: every` |
| 有 `default` 时相邻 range 之间有空洞 | 不再视为问题（空洞由 default 填），`validate` 不出提示 |
| 无 `default` 且存在空洞 | `validate` 给**提示**（不是错误），避免"以为写全了其实漏一轮" |

### 2.3.1 `assert_scope`（输入断言在覆盖多轮时怎么执行）

- **位置**：`round.input.assert_scope`
- **取值**：`first`（默认）/ `every`
- **语义**：
  - `first`：只有当请求命中该 round 的**首项**（`output_count == Start`）时才执行 `input.assert`；命中区间中间或走 `default` 时跳过；
  - `every`：每次命中该 round 都执行 `input.assert`。
- **`input.capture` 不受此开关影响**：无论 `assert_scope` 取什么值，**每次命中都执行捕获**（否则变量会莫名其妙缺失）。
- **写了但永不执行**的情况要留痕：`default` 轮（或覆盖多轮的轮）写了 `input.assert` 却没写 `assert_scope: every` ⇒ `validate` 给 **WARN**（"这条断言永远不会执行"）。

```yaml
  - range: 1-3
    input:
      assert_scope: every          # 默认 first；这里要求每次命中都校验
      assert:
        - key: request.method
          op: eq
          expected: POST
    output: { content: "第 2~4 次调用" }
```

### 2.3.2 其余行为定义

| 情形 | 行为 |
|---|---|
| 两个 round 的 range **重叠** | **加载期报错**，明确指出冲突的两条（不搞"先声明者优先"） |
| `range: '>N'` 不是最后一条 | **加载期报错** |
| `range` 写法非法（负数、`5-3`、`3-3-3`、`>-1`） | **加载期报错** |
| 命中一个 range 的**非首项**（如 `range: 1-3` 命中 `output_count=2`） | 该 round 的输入断言**默认不执行**；需要每轮都校验时显式 `assert_scope: every` |

### 2.4 可观测

请求记录（capture / 诊断）里同时给出两个值，避免"命中了哪一条"讲不清：

- `output_count`：按请求历史推算出的下标（与 `range` 同一把尺子，用户直接对着看）；
- `round_def`：实际生效的**剧本内第几条**（覆盖多轮时与 `output_count` 各不相同）；
- `matched_by`：`range` / `default` / `unmatched`——一眼看出这条应答是"按范围命中"还是"兜底填的"。

> 说明：引入 `range` 后，**"第几条 round 定义"与"请求历史第几轮"彻底解耦**——
> `round_index` / `round_def` 是"剧本里的第几条 round（1 起）"，`output_count` 是"请求历史里已有几轮模型输出（0 起）"；
> 二者**不再有** `+1` 关系（例如 `range: 1-3` 命中 `output_count=3` 时，命中的是第 2 条 round）。
> 用户配置一律用 0 起的 `output_count`。

### 2.5 非目标（明确不做）

- 不做"多个不连续区间"（如 `range: 2,5,9`）——需要时拆成多条 round 即可；
- 不做"按时间/次数自动切换"；
- 不改动轮次的**推算**规则（仍由请求历史里的模型输出轮数决定），只改"哪条 round 负责它"。

### 2.6 验收标准（用户可自行验证）

1. `range: 1-3` 的 round：`output_count` = 1、2、3 三次调用命中它（响应一致），第 4 次（=4）命中下一条；
2. `range: '>3'` 在最末：`output_count` ≥ 4 的任意次数（至少 10 次）全部 200；
3. 两条 range 重叠 ⇒ `validate` 失败，报错里能看出是哪两条；
4. 完全省略 `range` ⇒ 行为与今天一致（含"超出后 `mock_round_not_found`"）；
5. 请求记录里的 `output_count` 与配置里的 range 数字**可直接对照**，`round_def` 可看出命中的是第几条配置；
6. 声明 `default: true` 后：**空洞处**（如只写了 `0` 与 `5-7`，请求 `output_count=2`）与**超界处**（`output_count=99`）都返回 default 的应答、200，且记录里 `matched_by=default`；
7. 去掉 `default` 后，同样的空洞/超界请求回到 `mock_round_not_found`（回归不变）；
8. 声明两个 `default: true` ⇒ `validate` 直接失败；
9. `default: true` 不是最后一条 ⇒ `validate` 直接失败（报错指出"兜底必须放在最后"）；
10. 同一条 round **同时写 `range` 与 `default: true`** ⇒ `validate` 直接失败（报错指出"两者互斥，兜底不参与顺位也不当范围用"）。

## 3. 功能二：在 `input` 里声明捕获变量，在 `output` 里直接引用

### 3.1 一句话定义

**在 round 的 `input` 节里声明"要从请求里取出哪些值"（给它们起名字），然后在 `output` 里按名字使用。**
output 里不再出现正则——正则只写一次、写 `input` 那一处。

### 3.2 用户看到的样子

**最小用法（一条正则取一个值）**：

```yaml
rounds:
  - input:
      capture:
        - name: room                       # 变量名
          key: request.body                # 数据来源（系统内置 key，见 3.3）
          regex: 'roomName: (\S+)'         # 第 1 个括号即取值
    output:
      tool_calls:
        - name: send_chat_msg
          arguments:
            room_name: { var: room }       # 直接用，不再写正则
            msg: "回复"
```

**一条正则取多个值**：`vars` 写成**列表**，按顺序对应正则里的第 1、2、3… 个括号，不用写序号：

```yaml
    input:
      capture:
        - key: request.body
          regex: 'roomName: (\S+)[\s\S]*?sessionId: (\S+)'
          vars: [room, session]            # 第 1 个括号→room，第 2 个→session
    output:
      tool_calls:
        - name: send_chat_msg
          arguments:
            session: { var: session }      # 变量是"整字段替换"，可多处使用
            room: { var: room }
```

**变量取不到时的兜底**：默认值写在**使用处**，同一个变量在不同字段可以有不同兜底：

```yaml
    output:
      tool_calls:
        - name: send_chat_msg
          arguments:
            room_name: { var: room, default: general }   # 取不到就用 general
            msg: "回复"
```

**多条正则各取一个值**：`capture` 是列表，并列写即可：

```yaml
    input:
      capture:
        - name: room
          key: request.body
          regex: 'roomName: (\S+)'
        - name: tenant
          key: request.header              # 也可以从 header/query 取
          field: X-Tenant
          regex: 'tenant-(\d+)'
```

### 3.3 行为定义

| 项 | 规则 |
|---|---|
| `key` 是什么 | **数据来源**，即框架既有的"系统内置 key"（`request.body` / `request.round_input` / `request.header` / `request.query` 等）——与断言里的 `key`、与输出里 `{key: ...}` 引用是**同一个概念、同一个词**，学一次即可 |
| 声明位置 | round 的 `input.capture`（与 `input.assert` 并列）；变量只在本轮 `output` 内可见 |
| `capture` 结构 | 列表；每项一条正则（或一条直取） |
| 取一个值 | `name` + `regex`（省略 `group` 时取第 1 个括号）；`regex` 也省略时直接取该 key/`path` 的原始值 |
| 取多个值 | 一项里写 `vars: [名1, 名2, …]`，**按顺序对应第 1、2…个括号**，不写序号 |
| `vars` 个数与括号数不一致 | **加载期报错**（如"正则有 3 个括号，`vars` 只给了 2 个名字"）——不允许"多出的括号没人接" |
| 取第几个括号 | 只有单值写法才可能需要 `group: 2`；用 `vars` 时顺序即对应关系 |
| `name` / `vars` / `group` 互斥关系 | `name` 与 `vars` 二选一（不能都写/都不写）；`vars` 与 `group` **互斥**；**省略 `regex` 时不得写 `vars` 或 `group`**（直取原始值没有分组概念） |
| 可选捕获组未参与匹配 | 视为**取不到（missing）**，不是空字符串（如 `(a)?` 未匹配时） |
| 变量名 | 字母/数字/下划线；不能与系统 key（`request.*` / `script.*` / `round.*`）冲突；**跨条目重名** ⇒ 加载期报错 |
| 正则里没有括号 | **加载期报错**（提示"要捕获就必须有括号，否则你可能想要的是断言"） |
| 正则语法非法 / `group` 指向不存在的组 / `vars` 个数与括号数不符 | **加载期报错** |
| 捕获失败（正则不匹配） | 该变量 = **"取不到"**（missing），不静默变空串、也不在这里报错 |
| 使用处（output） | `{ var: room }`；变量 missing 且没写 `default` ⇒ **明确报错**（诊断点名哪个变量、来源 key、正则）；写了默认值就用默认值：`room_name: { var: room, default: general }` |
| 默认值写在哪 | **只写在"使用处"**（`{ var: X, default: … }`），捕获声明处不再单独配 default —— 避免两处默认值冲突、也保持"同一个变量在不同字段可以有不同兜底" |
| 执行时机 | round 选中 → `input.assert` 通过 → 执行 `input.capture` → 准备 output |
| 只读 | 只从请求里读，不修改请求、不可赋值、不产生跨轮次状态 |

补充：
- **捕获写一次、用在多处**——同一轮里可以多处 `{var: room}`；
- **变量只能整体替换一个字段的值，不能拼进一段文本**（如 `content: "房间 {var: room} 已收到"` 这种字符串模板**不支持**，`content` 只会原样输出字面量）。需要多个值就放在结构化字段里（工具调用参数、多个字段）。

### 3.4 适用范围

变量可用于：`content`、`reasoning`、`tool_calls[].arguments`、`error.message`、`error.param`。

**不含 `output.config.usage`**：它的四个数字字段本来就是 `*Value`、**支持系统 key 动态引用**（`model/script.go` 的 `UsageOverride`），但**捕获变量的值是字符串**，写进 usage 需要数字转换；本版不做隐式转换 ⇒ 变量不适用于 usage（系统 key 引用照旧可用）。

> 边界说明（避免误解）：**结构化字段本来就能取**（如 JSON 的 `{"room": "x"}` 用 `path` 即可）。
> 本功能补的是"**藏在文本内部的子串**"（提示词、消息正文）。

### 3.5 非目标（明确不做）

- 不做模板语言/表达式/条件赋值（变量只是"取到的值的别名"）；
- 不做"捕获回写请求"、不做跨轮次变量（每轮自己声明）；
- 不让 `assert` 的期望值引用变量（断言仍只做判断，`regex` 操作符已覆盖判断需求）。

### 3.6 验收标准（用户可自行验证）

1. 同一份剧本，分别收到 `roomName: A`、`roomName: B`、`roomName: turn_status_1a2b3c4d` 三种请求，响应里的 `room_name` **分别等于请求里的那个值**（含 UUID ⇒ 证明不是枚举）；
2. 同一轮里多处引用同一变量（`content` 与 `tool_calls[].arguments`）取值一致；
3. 正则不匹配、且使用处没写 `default` ⇒ **明确报错**，报错里能看出是哪个变量、来源 key、正则；写了 `default` ⇒ 用默认值；
3b. `vars: [room, session]` 与正则的括号顺序一一对应；括号数写成 3 个而 `vars` 只给 2 个 ⇒ 加载期报错；
4. 变量名与系统 key 冲突 / 同轮重名 / 正则无括号 / `group` 不存在 ⇒ **加载期报错**；
5. 一个变量都没声明、也没使用变量时，行为与今天完全一致；
5b. 若 `output` 里出现**本轮未声明**的 `{var: ...}` 引用 ⇒ **加载期报错**（悬空引用）。

## 4. 兼容性与默认行为

- **两项都是纯增量**：不声明则行为与今天完全一致，现有剧本（含 `src/examples` 与既有用例）无需改动；
- 两项都不改变"第几轮"的既有定位规则，也不改变计数器语义；
- 两项都不引入用户变量、不引入表达式求值，保持"结构化只读引用"的既有边界。

## 5. 范围界定

| 项 | 本版是否包含 |
|---|---|
| 轮次范围 `range: N` / `N-M` / `>N` | ✅ 包含 |
| 请求文本正则捕获取值 | ✅ 包含 |
| 运行期"预置应答队列" + 消费归属记录 | ❌ **不包含**（剧本驱动下无共享队列，该能力暂不需要；见 `README.md` 缺口 3 的更正） |
| 无前缀路由 `/v1/...` | ❌ 不包含（调用方拼剧本 id 前缀即可） |

## 6. 交付顺序建议

1. 先做**轮次范围（`range`）**：改动面最小，直接消掉"轮数上限"这一类难查失败；
2. 再做**正则捕获取值**：让同一份剧本可服务任意房间名/会话 ID；
3. 两项都落地后，再回到 `#446` 的迁移：届时"每用例一份剧本 + 回填"即可表达原先靠"运行期预置"表达的绝大多数场景。

## 7. 待评审确认点

1. `range` 取值词汇确认：`3` / `3-5` / `'>5'`（等价 `'6-'`）是否够用？`>5` 因 YAML 语法**必须加引号**，可接受吗？（备选：写成 `range: {from: 6}` 免引号，但语法更重）
2. 顺位规则（起点 = 上一条有范围 round 的结束下标 + 1）、"`default` 不占顺位且必须是最后一条"确认。
3. 无 `default` 时空洞/超界仍返回 `mock_round_not_found`（允许故意留洞），有 `default` 时自动填充，确认。
4. 覆盖多轮时**输入断言默认跳过**（只在 range 首轮执行），需要每轮校验时显式 `assert_scope: every`，确认。
5. 捕获失败的默认策略：**有默认值用默认值，否则明确报错**（不接受静默空串），确认。
