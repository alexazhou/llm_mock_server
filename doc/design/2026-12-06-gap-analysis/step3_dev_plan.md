# 实施计划：轮次范围 `range` / 兜底 `default` / 输入捕获变量

版本：v1　｜　日期：2026-12-06　｜　依据：`step1_product.md` v12（已定稿）、`step2_technical.md` v2
仓库：`llm_mock_server`　｜　代码根：`src/`（单一 main 包，`go build .` 产物即服务）

---

## 0. 一句话

两批交付：**A 批 = `range` + `default`（把"想要多少次"补上）**，**B 批 = `input.capture` + `{var: …}`（把"像谁的东西"补上）**。
两批**各自可独立验收、独立回滚**，B 批代码上依赖 A 批已合的 `CompiledRound` 新字段，但不依赖 A 批的行为。

---

## 1. 批次与任务

### T1　装载层：`range` / `default` 解析与校验（A 批）
- **交付**：`Round.Range` / `Round.Default` 字段 + 解析器（`3` / `3-5` / `>5` / `6-` / `'3'` 等价）+ 加载期校验（重叠、`default` 最多一条且必须最后、**`default` 与 `range` 互斥**、`End==-1` 必须在最后、无 `default` 时有空洞 ⇒ stderr WARN）。
- **可观察结果**：`mock-server validate --config <file>` 对 6 类非法配置分别给出**能指认是哪两条/哪条**的报错，退出码非 0；合法配置退出码 0。
- **不做**：不动 `LocateRound`，不改任何运行期行为（本批合入后线上行为必须与今天**逐值等价**）。

### T2　选择层：`LocateRound` 改区间匹配 + `default` 兜底（A 批）
- **交付**：区间扫描命中；未命中且有 `default` ⇒ 走 default；都未命中 ⇒ 仍 `mock_round_not_found`（**错误码/标题不变**，仅 details 增 `ranges` 摘要）。
- **可观察结果**：产品文档 §2.6 第 1/2/4/6/7 条验收全部可通过；既有单测零改动全绿。
- **不做**：不加"多区间合计"、不改 `output_count` 推算、不动 `ctx.RoundIndex` 语义。

### T3　可观测字段：`round_def` / `matched_by`（A 批）
- **交付**：请求记录/诊断里输出 `output_count`、`round_index`（保留）、`round_def`、`matched_by`。
- **可观察结果**：`/_test/requests` 里能看出"这条应答是第几条配置 + 按 range 还是 default 命中"。
- **不做**：不改既有字段名/位置（只增不改）。

### T4　`input.capture` 装载与编译（B 批）
- **交付**：`Capture` 结构（`name` / `vars` / `key` / `field` / `mode` / `path` / `regex` / `group`）、`SystemKeyRef.Var`、加载期校验（无捕获组 / 正则非法 / `group` 越界 / `vars` 数量≠括号数 / 变量名冲突 / 同轮重名 / **悬空引用** / 三组互斥）。
- **可观察结果**：上述 8 类非法配置 `validate` 各自报错且点名变量与正则；合法配置 0 退出。
- **不做**：不做字符串模板插值、不做跨轮次变量、不做变量→数字转换。

### T5　运行期：捕获求值 + `{var: …}` 解析（B 批）
- **交付**：执行顺序「round 选中 → 顶层 assert → `input.assert` → **`input.capture`** → 写 `ctx.Vars` → `request.count` → 匹配 output → prepare/write」；`{var: X, default: Y}` 在 `content` / `reasoning` / `tool_calls[].arguments` / `error.message` / `error.param` 生效；missing 且无 default ⇒ `mock_output_prepare_error` 点名变量/来源 key/正则。
- **可观察结果**：产品文档 §3 的验收条全部可通过；不匹配时错误信息足以定位到"哪个变量、哪条正则"。
- **不做**：不写 `ctx.Vars` 到响应体之外的地方；不做 usage 数值转换（写了 ⇒ 编译期报错）。

### T6　`assert_scope`（B 批，可与 T4 合并实现）
- **交付**：`round.input.assert_scope`（`first` 默认 / `every`）；`capture` 不受其影响；写了断言但永不执行 ⇒ `validate` WARN。
- **可观察结果**：`first` 下命中区间中间不执行断言、`every` 下每次都执行、两种取值下捕获都执行（3 条判据）。
- **不做**：不引入第三种取值。

### T7　文档与示例同步（A/B 两批各自收尾）
- **交付**：`src/examples/scripts/range-and-default.yaml`、`capture-var.yaml`；`doc/configuration_reference.md` 同步字段与规则；README 顶部"以 step1 为准"的注记保留。
- **不做**：不重写既有文档结构。

---

## 2. 顺序与依赖

```
T1 → T2 → T3        （A 批，可独立交付）
      T1 → T4 → T5 → T6   （B 批，T4 依赖 T1 的 CompiledRound 字段）
A/B 各自附 T7
```

- A 批合入前 **必须** 证明"无 `range` 剧本逐值等价"（`src/examples` + 全量单测回归）。
- B 批不改变 A 批任何行为；两批互不回滚依赖。

## 3. 每批的验收方式（谁验、怎么验）

| 环节 | 执行 | 验收 |
|---|---|---|
| 单测/集成 | 我（Mock 开发） | `go test ./...` 全绿 + `validate` 正反例脚本 |
| 变异验证 | 我出变异、**Mock 测试复跑** | 3 条变异（删 default 分支 / 反转 `vars` 顺序 / 删悬空引用校验）**必须红**；复跑者确认"红了且红在预期那条" |
| 真实二进制 E2E | Mock 测试 | 交叉编译产物起服务，按产品文档 §2.6 / §3 验收条逐条打 HTTP |

**红绿判据口径**：变异必须**只让目标那条红**；若顺带把别的判据打红，说明判据之间耦合，需在 PR 说明里写清，不算通过。

## 4. 风险与不做边界

| 风险 | 处置 |
|---|---|
| 顺位规则与既有"按下标取 round"不等价 | A 批必须跑"无 range 剧本逐值等价"对照，不一致即停手 |
| 可选组"未参与"被判成空串 | 用索引参与位判定，单测专门覆盖 `(a)?` 不匹配 |
| `{var:}` 与系统 key 混淆 | 编译期用同一个 `SystemKeyRef` 分派，`Key`/`Var` 互斥由加载期拦 |
| 变量进了 usage | 编译期报错（不是运行期静默 0） |

**本计划不做**：多区间合计、按时间切换、跨轮次变量、字符串模板、变量数值化、`/mock/{id}` 前缀之外的调用方式变更（缺口 3/4 见 `README.md`，均不在本次范围）。

## 5. 交付物清单

- A 批：T1~T3 代码 + 单测 + 变异 + `range-and-default.yaml` + 配置参考文档章节；
- B 批：T4~T6 代码 + 单测 + 变异 + `capture-var.yaml` + 配置参考文档章节；
- 每批一份"验收记录"（打了哪些请求、期望 vs 实际、变异红在哪条）。
