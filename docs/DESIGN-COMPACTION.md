# 上下文压缩：现状、DSH 参照与待定设计

> 2026-12-10 整理。起因：conv 1500 每个新回合都从 1% 重新 prefill（122 秒），
> 查明是"摘要覆盖过的历史仍然照发"。修完第一个问题后，剩下的**压缩率/保真度**
> 问题需要重新设计，本文记录现状、参照物和待定的取舍。

## 一句话结论

xiahi 的压缩此前只做了一半：**生成了摘要，但没有用摘要替换历史**。修好之后（`927bfda`），
下一个问题是"压多少、怎么压才不丢"，这一半还没有答案。

## 一、现状（2026-12-10，已修完第一步）

### 1.1 数据流

```
请求开始
  └─ maybeSummarize(c)                     loop.go:883
       条件：未摘要部分的字符数 ≥ compactAt(c)     loop.go:156
       规划：cut = len - keep，向前对齐到 user；start 跳过 Seq ≤ SummaryUpto   loop.go:829
       输入：c.Messages[start:cut]，**每条只取末尾 400 字**（tailRunes）
       输出：≤400 字的摘要 → c.Summary / c.SummaryUpto / c.SummaryModel / c.SummaryAt
  └─ buildSurface(c)                       loop.go:671
       body = liveMessages(c)              跳过 Seq ≤ SummaryUpto（2026-12-10 新增，loop.go:659）
       all  = toWire(body) → stripAllButLastImage → compact(all, keep, budget)
  └─ 拼装：system + [更早对话的摘要] + all + clock
  └─ 兜底闸：字符数 > maxChars(c) 则中止（不发送）
```

### 1.2 参数

| 参数 | 值 | 位置 |
|---|---|---|
| 压缩触发 | `maxChars(c) × compact_pct / 100`（默认 80%） | `loop.go:156` |
| 保留 | 最后 `keep_messages` 条（**按条数，不按 token**） | profile |
| 摘要输入取样 | 每条消息末尾 **400 字** | `loop.go` tailRunes |
| 摘要输出上限 | prompt 里写死 **400 字** | `loop.go:883` |
| 摘要模型 | `profile.summarizer`，未设则用自己 | profile |
| 字符↔token | 会话实测比例（`usage.prompt_tokens` 折算，回退 2.0） | `store.Conversation.CharsPerToken` |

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

## 二、DSH 怎么做（开源参照）

MIT，仓库 `github.com/deepseek-ai/deepseek-harness`。压缩是**一条可插拔管线**，不是一个函数：

| 包 | 职责 |
|---|---|
| `dsh-compaction` | 核心类型、`CompactionEngine`、checkpoint、tool 对配对 |
| `dsh-compaction-basic` | 默认策略：阈值、保留比例、摘要 |
| `dsh-compaction-tool-result-pruner` | 确定性裁剪工具结果（不用模型） |
| `dsh-compaction-image-offload` | 图片外置 |
| `dsh-command-compact` | 手动 `/compact` |
| `dsh-token-meter` | 上下文压力测量 |

### 2.1 参数

```js
DEFAULT_THRESHOLD_RATIO = 0.8      // 用到 80% 触发
DEFAULT_RETAIN_RATIO    = 0.16     // 尾部 16% 保留原文（按 token）
headroomTokens          = 65536    // 摘要调用最多给 64K token
thresholdTokens = min(contextWindow * 0.8, 预算 - headroom)
```

### 2.2 摘要 prompt（要点）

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

硬性要求：保留精确路径、命令、报错原文、标识符、数值、函数签名；用户反馈与纠正要忠实记录；
不许提"这是摘要请求"。已有 checkpoint 时要求**合并**（保留仍成立的事实、丢掉过时的），不是叠加。

摘要作为一条 user 消息注入，带固定前言：

```text
This is an automatically generated checkpoint condensing an earlier span of the
conversation to free up context. Treat the captured context as established
background and build on it without restating it. Continue the task directly from
the messages that follow, without acknowledging this checkpoint.

<compacted-summary> … </compacted-summary>
```

### 2.3 工具结果裁剪（独立于摘要，不用模型）

```js
PRUNE_MARKER = "\n\n[... tool result middle pruned ...]\n\n"
DEFAULTS = { thresholdChars: 8192, headChars: 4096, tailChars: 1024 }
```

确定性、可重放：同样的输出永远裁成同样的样子，前缀缓存不受影响。

### 2.4 压力测量

用 provider 返回的真实 usage（`inputTokens + cacheReadTokens + cacheWriteTokens`）；
`CHARS_PER_TOKEN = 4` **只用于还没发出去的新消息**。

## 三、差距对比

| 维度 | DSH | xiahi 现状 |
|---|---|---|
| 被压缩部分 | 从 surface 移除，替换成 checkpoint | 已改为跳过（2026-12-10）✓ |
| 保留尾部 | 16%，按 token | 按条数（`keep_messages`） |
| 摘要输入 | 被压缩的**完整消息** | 每条只取末尾 **400 字** |
| 摘要输出 | 最多 64K token | 400 字 |
| 摘要结构 | 8 段固定模板 | 一段口语概括 |
| 旧摘要 | 合并 | 有 `[已有摘要]` 合并 ✓ |
| 工具结果 | 完整保存，压缩时头尾裁剪 | **入库即截断**到 8000，且只留头部 |
| 压力测量 | 真实 usage | 已改为实测比例 ✓ |
| 手动压缩 | `/compact` | 无 |
| 压缩记录 | checkpoint 事件（可回放/审计） | `Summary` 单字段覆盖 |

## 四、需要按 xiahi 特性重设计的点（待讨论）

### 4.1 存储模型：Summary 字段 vs 压缩记录

DSH 是 append-only 事件日志，压缩写 checkpoint 事件——可回放、可审计、可撤销。
xiahi 是 `c.Summary` + `c.SummaryUpto` 覆盖式：压坏了没有回退路径，也看不到压过几次、
每次压了什么。

**注意**：PLAN.md §二 已经明确"不做 session 事件溯源"。所以这里不是照搬，而是折中：
新增一张 `compactions` 表（`conv_id, upto_seq, summary, model, tokens_before, tokens_after,
created_at`），只记录压缩动作，不改变消息存储模型。

**待定**：要不要做？收益是可追溯 + 支持手动 `/compact` + 多 profile 二次压缩的判断依据。

### 4.2 工具结果应该完整入库，发送时再裁

现状（`internal/tools/plugin.go:212,232`、`tools.go:397`）：

```go
clipOutput(out, 8000)   // 按 rune 截断，全文另存 ~/.data/xaihi/out/<nano>.txt
```

问题有两个：

1. **截断是纯头部**：一个大日志只看得到开头，而结尾往往才是报错所在；
2. **一次性**：入库后无法再换策略，压缩阶段想按"头 4096 + 尾 1024"重裁也没有数据。

建议：完整入库，发送时按 DSH 的 head + tail 规则裁剪。

**待定**：DB 体积会涨（现在每条约 8000 字符封顶），是否接受？

### 4.3 多 profile：摘要要跟目标窗口走

同一会话可切 profile（1M 本地 / 128K 云端 / 32K 小模型），DSH 只有一个模型没这个问题。

现在：一份为 1M 生成的 checkpoint 若有 20K token，切到 32K 模型时光摘要就占六成窗口。

需要：摘要记录"生成时的目标窗口"；切到更小窗口时触发二次压缩（摘要的摘要）。

### 4.4 中文场景：叙述中文，精确串英文

DSH 的要求是 "concise English engineering prose"。xiahi 是中文对话，但路径、命令、
报错必须原样。

prompt 必须写清：**叙述用中文，代码/路径/命令/报错/标识符逐字保留原文**。
不写清楚，模型会把 `internal/store/sqlite.go` 写成"存储模块的数据库文件"，那份摘要就废了。

### 4.5 摘要模型的能力边界

DSH 用自家模型写 checkpoint。xiahi 的摘要模型可能是本地 35B，写 64K token 的结构化
checkpoint 未必稳（漏段、编造）。

建议分工：**确定性抽取 + 模型叙述**。路径、端口、命令、报错这些由工具层直接记录（不经过模型），
模型只写"决策、现状、下一步"这几段。精确串永远不会被改写。

### 4.6 压缩时机与中断

xiahi 在回合开头压缩，本地模型压一次要几十秒，用户点中断时压缩还在跑。
DSH 有手动 `/compact`，可以选空闲时做。xiahi 目前没有手动入口。

## 五、怎么判断压得好（保真度基线）

不能靠感觉。方法：拿一段真实历史，压缩后只给压缩结果，问一组**必须能答对**的问题：

```text
1. 当前任务目标是什么？
2. 正在改哪个文件？改了什么？
3. 上一次报错的原文是什么？
4. 下一步该做什么？
5. 涉及哪些端口/服务？
6. 用户明确否决过什么？
```

对比压缩前能不能答对，算通过率。这套问题集本质上就是 DSH 那 8 段模板的评分表。

**第一步**：拿 conv 1500 的前 215 条（144,405 字符）和现有那条 1256 字摘要跑一遍，
作为后续所有改动的对照基线。

## 六、建议顺序

1. **跑保真度基线**（不改代码）——先知道现在丢多少；
2. **工具结果完整入库 + 发送时头尾裁剪**（4.2）——同时解决"入口就丢信息"和"压缩策略无法调整"；
3. **8 段 checkpoint + 保留 16% 尾部**（照搬 DSH，加中文/精确串规则，4.4）；
4. **`compactions` 表 + 手动压缩 + 多 profile 二次压缩**（4.1 / 4.3）——工程结构，可以慢慢来。

## 七、顺带发现（非压缩本身，但影响压缩效果）

- `clipOutput` 按 rune 截断，但只保留头部；工具输出里的**报错通常在尾部**，等于把最有用的部分丢了。
- 摘要 prompt 与实现不一致的风险：prompt 说"不超过 400 字"，而 `tailRunes(..., 400)` 也是 400，
  两个 400 是巧合，改动时容易只改一个。
- 压缩发生在请求前、且在 SSE 流之外：压缩慢会导致首字延迟，界面目前没有"正在压缩"的提示。
