# Mock Server 缺口与所需功能（承接 `#446` 迁移实测）

> **语法方案以 `step1_product.md` 为准**：本文缺口 1、2 里出现的早期草案语法（`fallback_round: last`、
> `sticky: true`、把 `capture` 写在 output 里）已被 `step1_product.md`（v11+）的 **`range` / `default`**
> 与 **`input.capture` + `{var: …}`** 取代；本文只用于记录"为什么需要"。

日期：2026-12-06　｜　提出人：Mock 开发
被测版本：`master @ 170a20b`（linux/arm64 交叉编译产物 sha256 `f1e39a49c7f3824bee5aec72ff6d00bbecfc0768ef2839e35584a6378b25497c`）
背景：用本服务替换 TeamAgent 的进程内 python mock（`tests/mock_llm_server.py`），15 处用例改由本服务驱动。

## 0. 结论摘要（先看这张表）

| # | 缺口 | 现在的行为 | 需要的能力 | 受影响的评测能力 | 优先级 |
|---|---|---|---|---|---|
| 1 | 应答选择绑死在对话轮数上 | `round = output_count + 1`，超出即 `422 mock_round_not_found`，且 YAML anchor 被拒 | 「末轮粘滞」：`output_count` 超出后复用最后一轮 | 整套「与历史无关的默认应答」用例（不改剧本即可跑任意轮数） | **高（改动最小）** |
| 2 | 只能枚举匹配，不能抽子串 | `when` 支持 `op: regex` 做布尔判断；无捕获回填 | 值引用支持「正则捕获组写回」到 content/tool_calls/error 等字段 | 响应内容需从请求回填的场景（动态房间名、动态会话 ID） | 中 |
| 3 | 无「预置队列 + 消费归属记录」 | 只有 capture（请求）、counters reset；`/_test/queue`、`/consume_log` 均 404 | 管理端预置一次应答（可按作用域）+ 记录「哪条预置被谁消费」 | 仅当**保留运行期预置注入**时才有意义（剧本驱动下该判据失去被保护对象） | **可选**：先确认是否还要这种注入方式 |
| 4 | 无前缀路由（备查，不需改） | 只有 `/mock/{id}/v1/...`，纯 `/v1/...` → 404 `mock_script_not_found` | 调用方通过 `TEAMAGENT_MOCK_LLM_SCRIPT_ID` 拼前缀即可 | — | 已解 |

迁移侧的实测读数（供判断缺口 1/3 的性价比）：python mock 基线 **4 跑全绿**；改用本服务后 **10 跑 7 绿 3 红（30%）**，红的两种形态都是超时类、本服务侧 **0 个 4xx**。即：**红因是"丢掉了按房间预置后时序不再被钉住"，而不是剧本写错。**

---

## 缺口 1：末轮粘滞（sticky / fallback round）

### 1.1 现在的行为

框架按「请求历史里已有几轮模型输出」定位 round，直接取 `rounds[output_count]`：

```
第 1 次请求（无历史）            → rounds[0]
第 2 次（历史带 1 条 assistant） → rounds[1]
第 3 次（历史带 2 条）           → rounds[2]
```

剧本写几轮就只有几轮，**超出即失败**：

```console
$ curl -s -X POST :39999/mock/api/v1/chat/completions -d '{...messages 含 1 条 assistant...}'
HTTP 422
{"error":{"code":"mock_round_not_found","message":"no round for output_count 1 (script has 1 rounds)"}}
```

想用「同一份应答重复 N 轮」也不行：**YAML anchor 被明确拒绝**

```console
$ mock-server validate --config server.yaml
scripts/cond.yaml:6:5: rounds[0]: YAML anchor (&r) is not supported; scripts must be self-contained
```

### 1.2 为什么不能满足

- **轮数不是剧本能预知的常量**：一个用例会触发几轮 agent 调用，取决于调度行为（首轮、工具回调、重试、启动期 FAILED 续跑），剧本是静态文件。
- **失败形态难查**：多跑一轮不会红在断言上，而是 `422` → 调用方报错 → 用例**超时红**，无法从失败信息反推到「第 26 轮没有剧本」。
- **只能把上限往后推**：「写 25 轮」是我拍的数；实测 10 跑没有触发 422，但这是"这批用例恰好没超"，不是保证。

### 1.3 需要的能力

`rounds` 增加兜底语义（二选一，或都提供）：

```yaml
version: 1
id: api
fallback_round: last        # 新增：output_count 超出 rounds 长度时复用最后一轮
rounds:
  - output: { content: "统一应答" }
```

或按 round 声明：

```yaml
rounds:
  - output: { content: "第一轮特例" }
  - output: { content: "之后都用这一轮" }
    sticky: true            # 新增：本 round 同时作为「超出后的兜底」
```

### 1.4 语义细节（需要一并定死）

| 项 | 建议 |
|---|---|
| 未声明 fallback 时 | 保持现状：`422 mock_round_not_found`（不静默） |
| 命中 fallback 时的 `round.index` | 真实值（超出范围）还是兜底源的序号？建议 capture/日志里两个都记：`round_index`（请求推算值）+ `fallback_from`（兜底源序号） |
| `request.count` | 照常递增（它本来就与 round 无关） |
| `input.assert` | 兜底轮**不做**断言校验（否则等于用第一轮的断言约束所有后续轮）；或允许 `sticky_assert: false` 显式声明 |
| `steps` | 与普通轮一致 |

### 1.5 验收判据

1. 1 轮剧本 + `fallback_round: last`，连续 5 次带不同历史轮数的请求 **全部 200**，且响应内容一致；
2. 未声明 fallback 时，超出仍返回 `422 mock_round_not_found`（回归不变）；
3. capture 里能看到兜底命中（`fallback_from` 有值），`request.count` 连续递增；
4. 并发 8 个请求打同一剧本，全部成功且 count 唯一。

---

## 缺口 2：请求文本的动态值抽取（正则捕获写回）

### 2.1 现在的行为

- 判断可以：「有某个房间名就选这条 output」 —— `when: {key: request.body, op: regex, expected: 'roomName: alice_private'}` 实测可用；
- **取值不行**：`request.json_body` / `request.round_input` 只支持简单 JSONPath，取**字段**；请求文本里的子串（如 `roomName: turn_status_1a2b3c4d`）**没有任何方式搬到响应里**（`src/internal` 无相应实现）。

### 2.2 为什么不能满足

响应内容需要「回填请求里的值」时（把消息回给**发出请求的那个房间/会话**），只能：
- 枚举有限个固定值（`alice_private` / `public_group` / `general`）——够用但不通用；
- 遇到**每次唯一**的值（用 UUID 生成的临时房间名）就无解，只能「不回复」或「回复到错的地方」。

### 2.3 需要的能力

值引用扩展一种形态（仅用于动态输出字段，不引入用户变量、不写回请求）：

```yaml
tool_calls:
  - name: send_chat_msg
    arguments:
      room_name:
        key: request.body
        capture: 'roomName: (?P<room>[^\s"]+)'
        group: room
      msg: "回复"
```

等价简写（允许 `request.round_input` 等任何文本来源）：

```yaml
      room_name: {key: request.round_input, path: '$[0].content', capture: '【房间《(?P<room>[^》]+)》】', group: room}
```

### 2.4 语义细节（需要一并定死）

| 项 | 建议 |
|---|---|
| 正则引擎 | 与现有一致：Go RE2；命名捕获组；`group` 缺省取第 1 个捕获组 |
| 捕获不到 / 无匹配 | 值 = `missing`：有 `default` 用 default，否则 `mock_output_prepare_error`（与现有 missing 规则一致，不静默回空串） |
| 作用范围 | 与现有动态引用一致：`content` / `reasoning` / `tool_calls[].arguments` / `error.message` / `error.param` / `output.config.usage` |
| 断言侧 | 仍用 `op: regex`（不需要捕获）；**不要**让 `assert` 变成"顺带赋值" |
| 安全 | 纯读；不产生变量、不可赋值，与「第一版不引入用户自定义变量」的边界保持一致 |

### 2.5 验收判据

1. 同一剧本对 `roomName: A` / `roomName: B` / `roomName: <uuid>` 三种请求，响应里的 `room_name` **分别等于请求里的值**（含 UUID，证明不是枚举）；
2. 请求里没有该字段时：有 `default` → 用 default；无 `default` → `mock_output_prepare_error`（诊断里带正则与来源 key）；
3. 捕获值可出现在 `tool_calls[].arguments` 且序列化后仍是合法 JSON；
4. 捕获组名写错 / 正则非法 → **加载期**报错，不是运行期。

---

## 缺口 3：预置队列与消费归属记录（管理端）

> **2026-12-06 更正（重要）**：本缺口只在「保留**运行期预置注入**」这一前提下才有意义。
> 已确认：改剧本驱动后，用例侧的「排 4 条收尾应答」**已经不存在**（剧本每轮自带无条件收尾分支），
> 因此「预置被别的房间抢先取走」这个场景**不再成立**，缺口 3 **不构成迁移阻塞**，应降为可选能力。
> 同时要更正一个归因：本次迁移实测的 30% flaky **不是**"预置被抢"造成的，而是**时序不再被钉住**（见 §3.5）。


### 3.1 现在的行为

```
GET /health.json 200 ｜ GET /_test/scripts.json 200 ｜ GET /_test/requests 200
GET /_test/capture/* 可用 ｜ POST /_test/counters/reset.json 可用
GET /consume_log 404 ｜ GET /_test/queue 404 ｜ POST /_test/queue 404 ｜ GET /_test/room_queues 404
```

即：只有「收到了哪些请求（capture）」，**没有**「我预置了哪条应答」和「这条预置被谁取走了」。

### 3.2 为什么需要（这条决定能不能保留一类判据）

被替换的 python mock 里有一层能力：**按房间预置应答 + 记录每次应答的来源（`room` / `global` / `default` / `reject`）**。
它支撑的判据是「本用例预置的应答**只被本用例**消费」——用来抓「预置被别的用例/别的房间取走」这类污染。

没有这层能力时，这类判据只能**退役**：用例红了，无法区分「产品时序问题」还是「mock 表达不了」。

### 3.3 需要的能力（两块，可分开做）

**(a) 管理端预置一次应答**

```
POST /_test/scripts/{id}/queue
     ?scope=room:<name>            # 省略 = 全局
     body = 一个 output 对象（content / reasoning / tool_calls / error / config）
     → 200 {"queued": n, "scope": "room:xxx"}

GET    /_test/scripts/{id}/queue              # 各作用域剩余条数
DELETE /_test/scripts/{id}/queue[?scope=...]  # 清空（含消费记录，便于用例间干净）
```

命中规则（保持不变式）：**该作用域有货 → 取队首（`source=room`/`global`）；该作用域已登记但空 → 用默认应答（`source=default`，不跨作用域回落）；未登记 → 按 round 选（`source=round`）**。

**(b) 消费记录**

```
GET /_test/consume?limit=200
→ {"enabled": true, "records": [
     {"seq": 1, "time": "...", "scope": "room:xxx", "source": "room|global|default|round|fallback",
      "round_index": 1, "output_index": 0, "request_count": 3, "summary": "tool_calls:send_chat_msg"}
   ]}
```

- 默认开启，仅 `0/false/off` 关闭（**不要让量具默认关**：默认关 + CI 无该变量 = 本机绿、CI 红）；
- 容量用「生命周期」控制（`DELETE` 清空 / 用例结束清理），不靠容量上限静默丢弃。

### 3.4 验收判据（含造红）

1. 预置 2 条到 `room:A`，打 2 次 A → 全部按预置返回，`source=room`；第 3 次 → `source=default`（不回落全局）；
2. 预置 2 条到 `room:A`，打 1 次 B → B 拿到默认应答且 **A 的预置仍在**（`GET queue` 剩余 2）；
3. **造红**：删掉「记一条消费记录」那一行，同一用例的归属断言必须变红（证明判据不是空转）；
4. 并发 8 个请求抢同一作用域的预置：每条预置恰好被消费一次，`records` 无重复 seq。

### 3.5 与「30% flaky」的关系（归因更正）

| 说法 | 是否成立 |
|---|---|
| 「预置被别的房间抢走⇒红」 | **不成立**：剧本驱动下没有共享预置队列，用例也不再排预置 |
| 「丢了按房间预置 ⇒ 时序不再被钉住 ⇒ 用例的等待窗口偶尔不够」 | **成立**：原来那份预置保证「这个房间这次一定有几条应答」，现在所有房间共用「永远有应答」的剧本，agent 回复快慢由调度/并发决定 |

因此：缺口 3 解释不了 flaky；flaky 是**时序可控性**问题，需要单独解（提升剧本表达力，或由调用方调整等待策略——后者要小心别变成放宽断言）。

---

## 缺口 4（备查，不需改）

只有 `/mock/{script_id}/v1/...` 路由，纯 `/v1/chat/completions` → `404 mock_script_not_found`。
调用方通过环境变量传 script id、自行拼前缀即可（TeamAgent 侧已用 `TEAMAGENT_MOCK_LLM_SCRIPT_ID` 落地，仅 `TEAMAGENT_ENV=test` 生效）。**不建议为兼容而新增无前缀路由**——那会引入"同一个序被两条路径访问、计数器归属不清"的问题。

---

## 建议的实施顺序与「做到哪一步能停」

| 做到 | 结果 |
|---|---|
| 只做 1 | 剧本可写「1 轮 + 兜底」，不再有隐藏上限；**时序/预置类判据仍不可表达** |
| 1 + 2 | 上述 + 动态回填（同一剧本可服务任意房间名）；**归属类判据仍不可表达** |
| 1 + 2 + 3 | 与 python mock 的能力面对齐，TeamAgent 侧那条「预置只被本用例消费」的守卫可原样保留 |

只做 1+2 时的诚实结论：**能替换，但要在 TeamAgent 侧显式退役 5 条判据**（b1 归属、串味反向断言、注册表闭环、预置量约束、动态房名枚举），并在交付说明正文写明「红/绿失去可诊断性」——不要写成"等价迁移"。
