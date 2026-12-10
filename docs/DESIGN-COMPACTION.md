# 上下文压缩：预算口径、实施契约与待定设计

> 2026-12-10 整理，2026-12-10 修订（补实施契约）。
> 起因：conv 1500 每个新回合都从 1% 重新 prefill（122 秒），查明是"摘要覆盖过的历史仍然照发"。
> 修完第一步后，剩下的**压缩率/保真度**问题拆成三件事：先统一预算口径，再定实施契约，最后才是摘要怎么写。

## 一句话结论

压缩不是"到阈值写段摘要"，而是**用同一个可计算的预算函数决定：什么时候压、压到多少、压完还剩多少**。
口径不统一时，后面所有策略都是猜的——现在的三套计数器就是例子。

---

## 实施状态

| 契约 | 状态 | 说明 |
|---|---|---|
| §4.1 唯一预算与压力公式 | **已实现**（`ee4d516`） | `internal/agent/budget.go`：`budgetOf` / `pressureOfWire` / `pressureOfConv`；四处使用点已统一 |
| §4.1 安全余量自适应 | 部分 | 现为 `S = max(2048, (W−O)×2%)`；"按实测误差放大"要等偏差数据攒够（已加 `>5%` 的 Warn 日志） |
| §4.2 工具组不拆 | **已实现** | `compact` 找不到 user 边界时改为**不压缩**（原来退回原切点，会拆对）；测试 `TestCompactNeverSplitsToolPair` |
| §4.3 checkpoint 提交原子性 | **已实现** | 新增 `store.SaveSummary`（定点 UPDATE）；先落库成功再改内存。测试 `TestSummarizeCommitBeforeApply` |
| §7 8 段 checkpoint | **已实现** | 见下节 A/B；中文 + 精确串原样 |
| §4.4 三层投影 + recall | **已实现**（用户 2026-12-10 决定"库大点没关系"） | 工具输出完整入库（>2Mi 字符才硬截断并落文件）；发送时投影为头 4096 + 尾 1024；`recall around=<seq>` 返回全文、匹配改头尾采样 |
| §4.5 多 profile | **已定：单一版本** | 不做多版本选择；切到小窗口时按预算裁剪，丢掉的部分让模型自己 `recall` 找回（DB 有全文） |
| §4.6 compactions 表 | 未做 | |
| §4.7 缓存键补版本 | **部分** | 已补 `checkpoint`（摘要正文）进键；`retainPolicy` / `prunePolicyVersion` 要等策略落地后再加 |

### 实测校验（2026-12-10）

新会话首轮：估算 `3,424 token` vs 上游 `usage.prompt_tokens = 3,455`，**差 0.9%**。

| 会话 | pressure | 占预算 |
|---|---|---|
| 1500 | 22,853 | 2.2% |
| 1475 | 598,827 | 58.7% |

预算参数（窗口 1,048,576 / 输出 8,192）：`S = 20,807`、`B = 1,019,577`、`T = 815,661`。

### 工具结果的三层（2026-12-10 实施）

```text
L1 捕获     capToolOutput：只防失控（> 2Mi 字符才截断 + 落文件）
L2 保存     正常输出**原样入库**（不再在入口按 8000 截断）
L3 投影     toWire 里 projectToolResult：头 4096 + 尾 1024 + 一句怎么取回
```

投影规则（`internal/agent/loop.go`）：

```text
[... 工具输出中间已裁剪（原文 N 字符）；完整内容在会话记录里，用 recall around=<seq> 查看 ...]
```

**硬约束：投影只依赖消息自身内容与 seq，与它离现在多远无关。**
按位置裁剪（例如"只裁最近 6 条以外的"）会让同一条消息在不同回合投影出不同结果，
前缀一变，提示词缓存整段作废——这正是 12-09 那次事故的机制。测试
`TestProjectionIgnoresPosition` 锁住这条。

配套的 recall 改动：

- `around=<seq>` 对**中心那条给全文**（上限 32K 字符），邻近仍是 400 字摘要；
  否则被裁掉的中间段就没有任何取回路径；
- 匹配从"工具消息只看前 400 字"改成**头尾各 128K 采样**：报错通常在尾部，
  只看头部等于搜不到（`tools.go`）。

遗留：本次改动之前入库的工具消息已经是截断过的（当时按 8000 截），
无法恢复；新消息才是全文。已摘要的老会话不受影响。

### 摘要 prompt 升级（2026-12-10）与 A/B

改动（`internal/agent/loop.go`）：

- **结构**：换成 DSH 同款 8 段检查点（原始需求/技术概念/文件与代码/错误与修复/待办/当前工作/下一步/关键上下文），
  空节写 `(none)`，不许删节；中文化，并明确"叙述用中文，路径/命令/报错/标识符逐字保留原文"。
- **输入**：每条不再只取末尾 400 字，改成按角色分配额度并头尾取样
  （user 4000 / assistant 1500 / tool 1200 字符），总量上限 120K 字符，超出从最早的丢。
- **输出**：`max_tokens = 3000`（目标约 6000 字符），不再要求"不超过 400 字"。
- **合并**：已有检查点时用 merge prompt（保留仍成立的、丢掉过时的），不是叠加。

A/B（同一批 203 条历史，克隆成独立会话，旧 prompt vs 新 prompt）：

| | 旧（400 字） | 新（8 段） |
|---|---|---|
| 摘要长度 | 1,256 字符 | 4,485 字符 |
| 压缩比 | 114.8 : 1 | 27.4 : 1 |
| 路径留存 | 9.5% | 27.8% |
| 报错留存 | 2.8% | 5.6% |
| 合计留存 | 5.0% | **10.3%** |
| 编造 | 0 条 | 0 条 |

数字只翻了一倍，但**质量差别比数字大**：旧摘要没有 cookie 字段名、没有
MDM CLI 的参数坑、没有"412 → 仅带 `__puus` → 206"这条诊断链；新摘要都有，
而且能直接照着继续操作。这个体感没法被机械指标完全反映——脚本只统计
可机械抽取的精确事实，叙述性内容（决策理由、诊断过程）它不计分。

### 保真度基线（conv 1500，2026-12-10 实测）

用 `scripts/summary-fidelity.py` 机械统计：从被压缩区间抽出四类"必须活下来"的精确事实，
再看有多少还留在摘要里。

```text
被压缩 seq 1..215：215 条 / 144,162 字符
摘要：1,256 字符（压缩比 114.8 : 1）

路径            2 / 21   留存  9.5%
端口            1 /  5   留存 20.0%
报错            2 / 72   留存  2.8%
决策/用户原话     0 /  3   留存  0.0%
合计            5 / 101  留存  5.0%
摘要中路径 2 条，原文里找不到的 0 条（没有编造）
```

**口径说明（很重要，别拿这个数当绝对质量分）**：

- 只统计**可机械抽取**的事实（带扩展名的路径、端口数字、含 error/失败 的行、含
  不要/必须 的句子），叙述性内容（任务目标、决策理由）不在统计范围内——而摘要把
  这部分写出来了；
- 匹配分严格（整串）与宽松（basename）两档，宽松档已计入；
- 所以 5% 是**留存率的下界**，用途是"改动前后对照"，不是绝对评分；
- 反向检查（摘要写的路径能不能在原文找到）为 0 条编造，说明它没瞎写，是**丢得太多**。

对照 DSH 的目标形态：保留 16% 尾部原文 + 8 段 checkpoint，压缩比大约 3~10 : 1，
而这里是 114 : 1——差了一个数量级。

### 实现上的两处偏差（与 §4.1 原文不同，均已写进代码注释）

1. **`max_prompt_tokens` 显式配置时 `S = 0`**：显式值本身就是预算，不再另扣余量，
   与旧 `maxTokens()` 语义保持一致（否则老 profile 的有效上限会突然缩小 2%）。
2. **`budgetOf` 只读 profile 字段，不调 `ContextWindow()`**：后者会发 HTTP 请求，
   而 `budgetOf` 每轮被调用多次。第一版踩了这个坑——测试里把 mock 的响应吃掉了，
   摘要被误触发 5 次。

---

## 一、现状（2026-12-10）

### 1.1 数据流

```
请求开始
  └─ maybeSummarize(c)                     loop.go:883
       条件：Σ wireLen(Content) ≥ compactAt(c)     loop.go:863-870, 156
       规划：cut = len - keep，向前对齐到 user；start 跳过 Seq ≤ SummaryUpto   loop.go:829
       输入：c.Messages[start:cut]，**每条只取末尾 400 字**（tailRunes）
       输出：≤400 字的摘要 → c.Summary / c.SummaryUpto / c.SummaryModel / c.SummaryAt
  └─ buildSurface(c)                       loop.go:671
       body = liveMessages(c)              跳过 Seq ≤ SummaryUpto（2026-12-10 新增，loop.go:659）
       all  = toWire(body) → stripAllButLastImage → compact(all, keep, budget)
  └─ 拼装：system + [更早对话的摘要] + all + clock
  └─ 兜底闸：字符数 > maxChars(c) 则中止（不发送）
```

### 1.2 三套互不相同的计量（问题根源）

| 位置 | 计什么 | 代码 |
|---|---|---|
| 摘要触发 | `utf8.RuneCountInString(Content)`，**不含** tool_calls 参数 | `loop.go:863-870` |
| 轻量裁剪 | `msgLen`：Content 走 rune，**arguments/name 走 `len()` 字节** | `loop.go:1161-1167` |
| 最终闸 | `wireLen(Content) + len(tc.Function.Arguments)`，同样混用单位 | `loop.go:298-303` |

后果举例：`write` 工具写一个 100KB 文件时，`tool_calls.arguments` 约 100KB，
**摘要触发完全看不到这部分**，而裁剪和最终闸看得见——工具密集型会话会漏触发。
另外 `len()` 对中文按字节算，会高估约 3 倍。

### 1.3 已修：摘要覆盖的历史不再发送

| | surface 字符 | token |
|---|---|---|
| 修复前（conv 1500） | 229,127 | 206,769 |
| 修复后 | 14,643 | 13,214 |

- `liveMessages(c)` 跳过 `Seq <= SummaryUpto` 的前缀；
- `buildSurface` 和 `ContextSize` 共用这一份视图（否则界面/日志仍报含旧历史的体积）；
- `maybeSummarize` 的触发计量也只算未摘要部分，否则压过一次后条件永远成立；
- 回归测试：`TestSurfaceSkipsSummarizedHistory`（`internal/agent/summary_test.go`）。

代价：已摘要的会话会重新 prefill 一次（前缀变了），之后稳定。

### 1.4 工具输出的当前形态（不是"只留头部"）

`clipOutput`（`internal/tools/tools.go:396-415`）已经是**头 60% + 尾 40%**：

```go
head := limit * 6 / 10
tailN := limit - head
return string(r[:head]) + "…（中间省略 N 字符）… 完整输出已存 <path>…" + string(r[len(r)-tailN:])
```

超长时全文写入 `~/.data/xaihi/out/<nano>.txt`，消息里带路径。所以：

- **不需要**再讨论"只留头部丢报错"——已经有了；
- 真正的问题是**恢复模型不统一**：DB 里是截断后的文本，全文在文件里，`recall` 又只拿前 400 字匹配
  （`tools.go:501`，默认 `level="summary"`），三处对"完整内容"的定义不一致。

---

## 二、DSH 怎么做（开源参照）

MIT，仓库 `github.com/deepseek-ai/deepseek-harness`。压缩是**一条可插拔管线**：

| 包 | 职责 |
|---|---|
| `dsh-compaction` | 核心类型、`CompactionEngine`、checkpoint、tool 对配对 |
| `dsh-compaction-basic` | 默认策略：阈值、保留比例、摘要 |
| `dsh-compaction-tool-result-pruner` | 确定性裁剪工具结果（不用模型） |
| `dsh-compaction-image-offload` | 图片外置 |
| `dsh-command-compact` | 手动 `/compact` |
| `dsh-token-meter` | 上下文压力测量 |

### 2.1 预算公式（源码 `resolveCompactSpec`）

```js
messageBudgetTokens  = contextWindow - reservedCompletionTokens
pressureBudgetTokens = messageBudgetTokens - headroomTokens
thresholdTokens      = floor(min(contextWindow × 0.8, pressureBudgetTokens))
retainTokens         = floor(messageBudgetTokens × 0.16)     // 可被 retainTokens 覆盖
约束：retainTokens < thresholdTokens，否则启动报配置错
```

以 1M 窗口、输出预留 64K 为例：

```text
messageBudget  = 1,000,000 − 65,536 = 934,464
pressureBudget = 934,464 − 65,536   = 868,928
threshold      = min(800,000, 868,928) = 800,000     ← 80% 触发
retain         = 934,464 × 0.16 ≈ 149,514            ← 尾部保留原文
```

### 2.2 `maxTokens` 是**输出**上限，不是输入余量

```js
const headroomTokens = config.headroomTokens ?? 65536;
const maxTokens      = config.maxTokens ?? headroomTokens;     // 默认 65,536
...
maxTokens: config.maxTokens,        // 直接传给 summarization 的 LLM 调用
```

OpenAI 兼容语义里 `max_tokens` 就是**这次生成的上限**。所以：

```text
摘要输入 = 被压缩区间的完整消息（不截断，大小可到几十万 token）
摘要输出 ≤ 65,536 token（与 headroomTokens 同值，只是默认值复用，不是同一个概念）
```

`headroomTokens` 在这套配置里承担两个角色：给"请求 → 窗口"留的安全余量，
以及摘要输出的默认上限。两者数值恰好相同，但语义独立。

### 2.3 摘要 prompt 要点

固定 8 段 Markdown，空段写 `(none)`，一段都不许省：

```text
## Primary Request and Intent      原始目标与演变
## Key Technical Concepts          技术栈与约定
## Files and Code                  精确路径 + 为什么重要 + 改了什么
## Errors and Fixes                报错原文 + 怎么解决
## Pending Jobs                    明确要求但还没做的
## Current Work                    此刻在做什么
## Next Step                       下一个动作
## Critical Context                决策与理由、约束、用户偏好、待定问题
```

硬性要求：保留精确路径、命令、报错原文、标识符、数值、函数签名；用户反馈与纠正要忠实记录。
已有 checkpoint 时**合并**（保留仍成立的事实、丢掉过时的），不是叠加。

### 2.4 工具结果裁剪（独立、不用模型）

```js
PRUNE_MARKER = "\n\n[... tool result middle pruned ...]\n\n"
DEFAULTS = { thresholdChars: 8192, headChars: 4096, tailChars: 1024 }
```

确定性、可重放：同样的输出永远裁成同样的样子，前缀缓存不受影响。

### 2.5 压力测量

用 provider 返回的真实 usage（`inputTokens + cacheReadTokens + cacheWriteTokens`）；
`CHARS_PER_TOKEN = 4` **只用于还没发出去的新消息**。

---

## 三、差距对比

| 维度 | DSH | xiahi 现状 |
|---|---|---|
| 被压缩部分 | 从 surface 移除，替换成 checkpoint | 已改为跳过（2026-12-10）✓ |
| 保留尾部 | 16%，按 token | 按条数（`keep_messages`） |
| 摘要输入 | 被压缩的**完整消息** | 每条只取末尾 **400 字** |
| 摘要输出 | 最多 64K token | 400 字 |
| 摘要结构 | 8 段固定模板 | 一段口语概括 |
| 旧摘要 | 合并（prompt 明确要求） | **已合并**：`[已有摘要]` + `[新增对话]` 一起喂（`loop.go:895-909`），不是差距 |
| 工具结果 | 完整保存，压缩时头尾裁剪 | 入库即头 60% + 尾 40%（8000 字符上限）+ 全文文件 |
| 压力测量 | 真实 usage + wire 估算 | 已改为实测比例 ✓，但**三套计数器不统一** ✗ |
| 手动压缩 | `/compact` | 无 |
| 压缩记录 | checkpoint 事件（可回放/审计） | `Summary` 单字段覆盖 |
| 压缩中提示 | 有 | **已有**：`stage("compacting")`（`loop.go:251`）→ 前端"压缩中…"（`App.jsx:1434`） |

---

## 四、实施契约（动代码之前必须先定）

### 4.1 唯一的预算与压力公式

**这是本文档最重要的一节。** 所有阈值、裁剪、界面百分比、兜底闸都用同一个函数算，
不允许任何地方再自己数一遍。

#### 符号

| 符号 | 含义 | 来源 |
|---|---|---|
| `W` | 上下文窗口（token） | `profile.context_window`，未设则上游 `/v1/models` 的 `n_ctx` |
| `O` | 本次回复预留（token） | `profile.max_tokens_out`，默认 8192 |
| `S` | 安全余量（token） | 见 §4.1.4，不是常数 |
| `B` | **可输入预算** = `W − O − S` | |
| `T` | 压缩触发点 = `floor(B × compact_pct / 100)` | `compact_pct` 默认 80 |
| `R` | 尾部保留目标 = `floor(B × retain_pct / 100)` | `retain_pct` 默认 16，**目标值不是硬指标** |
| `r` | 字符/token 比 | `Conversation.CharsPerToken`（上游 usage 折算），回退 2.0 |

#### 压力函数

```text
pressure(wire) = cost(system) + cost(checkpoint) + cost(tools) + cost(clock) + Σ cost(msg)

cost(msg) =
      ceil(runes(Content) / r)                          // 正文；tool 结果也在 Content 里
    + Σ_tc [ ceil(runes(tc.Arguments) / r) + ceil(runes(tc.Name) / r) ]
    + ceil(runes(Reasoning) / r)      if reasoning 回传
    + imageCount(msg) × 1000                          // 按张固定档位，不按 base64 长度
    + MSG_OVERHEAD                                    // 角色/分隔符，经验值 4

cost(system)     = ceil(runes(buildSystem(c)) / r)
cost(checkpoint) = ceil(runes(c.Summary) / r)         // 摘要作为一条 user 消息发送
cost(tools)      = ceil(runes(json(SchemaJSON(reg))) / r)
cost(clock)      = ceil(runes(clockText) / r)         // 有注入时才有
```

**单位统一用 rune，不用 byte。** 现在 `msgLen` 里 `len(tc.Function.Arguments)` 是字节，
中文参数会被高估约 3 倍，属于要修的口径 bug。

实测参考值（`llm-local` 当前 8 个工具）：`cost(tools)` 的 schema 是 5,516 字符 ≈ 2.4K token。

#### 四个使用点

| 用途 | 判定 |
|---|---|
| 摘要触发 | `pressure(当前 wire) ≥ T` |
| 轻量裁剪 | 目标降到 `≤ T × 0.5`，但不得低于 `R`（工具组完整性优先，见 §4.2） |
| 界面 / 日志 | 报 `pressure` 与分项，分母是 `B` |
| 最终闸 | `pressure(wire) > B` 才中止；中止前必须先尝试裁剪、再尝试剥图 |

#### 安全余量 S

估算永远有误差（tokenizer 差异、工具 schema 变化、下一条消息）。S 由三取大：

```text
S = max( 2048,
         ceil(B × 0.02),
         ceil(1.2 × 最近 N 次估算误差的最大值) )
```

其中"估算误差" = `usage.prompt_tokens − pressure(发送前)`，每轮记录。这样估算偏小时自动放大余量。

#### 不变量

- **I1 单调**：往 wire 里加一条消息，`pressure` 不会变小；
- **I2 一致**：`pressure` 算的就是**即将发出去的那份 wire**，不是 `c.Messages` 全量；
- **I3 可复算**：同样的输入必得同样的结果（除 clock 外无时间依赖），便于测试与排查；
- **I4 单位唯一**：全链路 rune + `r`，不再出现 byte。

### 4.2 工具调用与结果是不可拆的原子组

必须保证：

- 保留 assistant 的 `tool_calls`，就必须保留它对应的**全部** tool 结果；
- 保留任一 tool 结果，就必须保留对应 assistant；
- 一个 assistant 的多个并行 `tool_calls` 不能只保留其中一部分；
- 工具截图等"附加 user 消息"的归属要明确。

现状有真实缺口（`loop.go:770-775`）：

```go
origCut := cut
for cut > 0 && body[cut].Role != "user" { cut-- }
if cut == 0 && origCut > 0 { cut = origCut }   // 连续工具轮里退回去 = 拆对
```

新规则：**找不到 user 边界时，宁可超预算也不拆对**。若因此超过 `B`，
中止并明确报"单组工具链过大（N token）"，而不是静默拆开或静默丢结果。

### 4.3 checkpoint 必须提交成功后才生效

现状（`loop.go:935-940`）：先改内存里的 `Summary/SummaryUpto`，最后才 `Save`；
调用方 `logx.Check("摘要压缩", …)` 只记日志、继续本轮。若 Save 失败：

- 内存里有新摘要 → `liveMessages` 立刻隐藏旧历史；
- DB 里没有 → 下次启动历史全回来（多一次冷启动，不是丢数据，但状态不一致）。

新规则：

1. 先算好摘要与覆盖范围，**原子提交**（摘要正文、起止 seq、模型、时间、策略版本）；
2. 提交成功后才更新内存中的当前指针；
3. 上游失败、空输出、取消、DB 写失败 → 内存与 DB 都保持旧状态；
4. 失败可重试，且不会重复推进覆盖范围（幂等：同一区间重复压缩结果一致）。

### 4.4 "完整入库"要分三层，不能简单取消限制

| 层 | 职责 | 现状 | 目标 |
|---|---|---|---|
| L1 进程捕获 | 防命令无限输出打爆内存 | `clipOutput(8000)` 头尾保留 + 全文文件 | 保留，但上限可按工具类型配置 |
| L2 原始保存 | DB 全文 或 稳定文件引用 | DB 存截断文本 + 文件路径 | **要么** DB 全文，**要么** 引用 + 大小 + 索引；二者选一，别双份 |
| L3 发送投影 | 按 head/tail 与预算确定性裁剪 | 无（入库时已截断） | 发送时投影，可随预算变化 |

配套必须一起改，否则"完整入库"没有意义：

- `recall` 默认 `level="summary"` 会把工具消息截前 400 字再匹配（`tools.go:501`），
  **尾部报错即使入库也搜不到** → 需要 `level=full` / 按 seq 读 / 从全文文件回读；
- 文件生命周期：清理策略、权限、删除会话时是否连带删除；
- 避免 `Content` 与 `ToolResult` 双份保存全文导致体积翻倍。

### 4.5 多 profile：不只是"记录目标窗口"

同一会话可切 profile（1M 本地 / 128K 云端 / 32K 小模型）。必须回答：

**决定（2026-12-10）：单一版本，不做多版本选择。**

- 摘要只有一个，永远是"最新那一版"；切窗口不重写摘要、也不恢复历史版本；
- 小窗口下按预算裁剪消息（`compact`），被裁掉的内容不再进上下文，但**仍在库里**，
  模型需要时用 `recall` 自己找回来（`around=<seq>` 能取全文）；
- 理由：多版本要维护"当前生效指针 + 按 profile 选择 + 切回时恢复"，复杂度和
  前缀稳定性风险都高；而带全文入库之后，recall 已经能兜住"想不起来就去查"。

由此简化的判断：
1. 二次压缩是否触发 → 不需要专门逻辑，`pressure ≥ T` 自然会触发（摘要本身很小，
   真正超预算的是消息，交给 `compact`）；
2. 摘要与最新工具链冲突 → **工具链优先**（`compact` 从最早的砍）；
3. 避免反复"摘要的摘要" → 单一版本天然不会发生。

### 4.6 压缩记录与版本选择

`compactions` 表（不是通用事件溯源——PLAN.md §二已明确不做）：

```sql
conv_id, upto_seq, from_seq, summary, model, target_window,
tokens_before, tokens_after, policy_version, parent_id, created_at
```

- 每次压缩插一条，**不覆盖**；
- 会话上存"当前生效的 checkpoint id"；
- 切 profile 时按 `target_window` 选最合适的版本；切回大窗口可恢复更早的高保真版本，
  而不是反复对同一份摘要做有损压缩。

### 4.7 缓存键

surface 缓存键（`loop.go:688-689`）现在只有 `profile / budget / reasoningField / summaryUpto`。
需要补：

- `checkpointID`（同 `SummaryUpto` 换摘要内容时必须重建）；
- `retainPolicy`（保留比例）；
- `prunePolicyVersion`（工具结果裁剪策略版本）。

否则改策略后仍在复用旧 surface。

---

## 五、测试（比"六问"更硬的部分）

| 类别 | 测什么 |
|---|---|
| **结构** | 各种预算切点下，`tool_call` 与 `tool` 永远配对；并行 `tool_calls` 不被拆半 |
| **口径** | 同一 wire 上 `pressure` 与最终闸、界面、日志四个数字一致；加消息后单调不减 |
| **增量** | 第二次压缩只使用旧摘要 + 新增区间；旧决策不被覆盖 |
| **任务** | 只带压缩结果继续跑一个真实多工具任务（不只看六道题） |
| **失败矩阵** | 摘要失败 / 空摘要 / 取消 / DB 写失败后，下一请求仍包含**完整未提交历史** |
| **保真度** | 六问：任务目标、正在改的文件、上次报错原文、下一步、端口/服务、用户否决过什么 |

---

## 六、实施顺序

1. **补统一 pressure/budget 计算 + 结构不变量测试**，先冻结现有可接受行为；
2. 修 **checkpoint 提交原子性** 与**工具组边界**（失败不丢历史、任何裁剪不拆工具对）；
3. 建立**工具原始结果与发送投影的分离**，同时处理 recall、UI、文件生命周期；
4. 引入 **8 段 checkpoint** 与按 token 的尾部目标，跑六问 + 多轮任务保真度基线；
5. 加入 **compactions 记录** 与多 profile 选择/二次压缩；
6. 最后做**手动 `/compact`**、界面展示与 prompt 优化。

顺序原则：**先保证"任何情况下合法、不丢未提交历史、能找回原文"，再追求摘要写得漂亮。**

---

## 七、对具体方案的取舍

- **8 段 checkpoint**：可以采用，但输出上限别写死。建议
  `摘要输出上限 = min(32K, max(4K, 被压缩区间 token × 10%))`，与目标窗口无关地自适应。
- **中文场景硬要求**：叙述用中文，代码/路径/命令/报错/标识符**逐字保留原文**。
  不写清楚，模型会把 `internal/store/sqlite.go` 写成"存储模块的数据库文件"。
- **确定性抽取 + 模型叙述**：路径、端口、命令、报错由工具层直接记录（不经过模型改写），
  模型只写"决策、现状、下一步"。抽取结果必须带 `seq` 或文件引用，否则找不回完整上下文。
- **工具结果裁剪**：已经是头 60% + 尾 40%，与新方案兼容；剩下的问题是恢复路径不统一（§4.4）。

## 八、顺带记录（不属于压缩，但会影响它）

- `msgLen` 里 `arguments` 用 `len()`（字节），与全链路 rune 口径不一致（§4.1 要修）。
- 摘要 prompt 的"400 字"与 `tailRunes(..., 400)` 两个 400 是巧合，改动时容易只改一个。
- 压缩发生在请求前、SSE 之外，但**已有** `stage("compacting")` 提示；
  本地模型压缩一次几十秒，用户能看到"压缩中…"，这部分不需要再改。
