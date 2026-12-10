# xaihi 计划与待办

> 2026-12-07 整理（F-18）：本文分「当前待办」与「历史决策记录」两部分。
> 当前待办每条带 **优先级 / 验收 / 依赖**；已实现、已放弃、已后置的东西沉到
> 历史记录里，不再混在“待做”里 —— 之前 PLAN 说 handoff “进行中”、Hooks “待做”、
> 部署脚本“已实现并验证”，前两条早就变了，第三条在 F-1 修好之前是假的。

## 一、当前待办

| 优先级 | 事项 | 验收 | 依赖 |
|---|---|---|---|
| P1 | 修 [FIXLIST-2026-12-09](FIXLIST-2026-12-09.md) 的 F-1～F-3：中断按钮不可见 / 标尺错位 / 粘贴图片无落盘路径（三条均已定位到根因） | F-1 生成中能看到中断按钮；F-2 生成中 `cur` 唯一且尾格不错判；F-3 附件落盘、能被 bash 处理 | 无 |
| P1 | **上下文压缩的保真度**：2026-12-10 已修完"摘要覆盖过的历史仍然照发"（surface 206,769 → 13,214 token），剩下"压多少、怎么压才不丢"未解决。参照 DSH 的 8 段 checkpoint + 16% 尾部原文，详见 [DESIGN-COMPACTION](DESIGN-COMPACTION.md) | 已完成：预算口径统一（`ee4d516`）、工具组不拆（`1f8e8fc`）、checkpoint 原子提交（`3c5f3a6`）、工具结果三层投影 + recall 取回（`9b79582`）、8 段 checkpoint 摘要（`39cd4bb`）。剩余：compactions 表（§4.6）、按 token 保留尾部（DSH 的 16%）、手动 /compact | 见 [DESIGN-COMPACTION](DESIGN-COMPACTION.md)「实施状态」 | 无 |
| P2 | **后台任务面板（给人看，不是给 agent 看）**：前端一屏看清"后台在跑什么"。数据直接来自 systemd，不做进程内登记：`systemctl --user list-units 'xaihi-*' --output=json` 取列表，逐单元 `show` 取 `ActiveState/SubState/Result/ExecMainPID/ActiveEnterTimestamp`，`journalctl --user -u <unit> -n 20 -o cat` 取尾行输出。面板显示名称、运行中/失败/已结束、已跑多久、最后一行输出；可点开完整日志，可 `systemctl --user stop` | 起 `systemd-run --user --unit=xaihi-probe bash -c '…每秒打一行…'` 后：面板 3 秒内出现该任务，显示"运行中 + 已跑 N 秒 + 最后一行输出"，2–5 秒刷新一次；任务结束显示 Result 与耗时；点"停止"单元变 inactive；xaihi 自己重启后列表仍在（数据源是 systemd，不是进程内存） | 先统一命名约定：hook 工具说明与 system prompt 里的 `systemd-run --unit=<任务名>` 改成 `--unit=xaihi-<名字>`，否则面板认不出哪些单元是自己的 |
| P2 | **hook 每日配额 10 次不够用，需要重新规划**（用户 2026-12-09 提出，**方案未定，先别动手**） | 方案定稿后再写：至少满足"每小时唤醒看一次进度"（24 次/天）这类真实用法，同时保留防失控能力 | 见 §二「hook 配额」一节的事实与候选方向 |
| P2 | **vision 现在全走 CPU，应尽可能改走 A770**（用户 2026-12-09 提出） | 看一张 1920×558 的图，`strata-vision` 进程出现在 Intel GPU 上（SYCL 版），xaihi 侧 TTFT 不劣化；CPU 占用从 28 线程降下来 | 需要 oneAPI（icx/icpx）——**本机未安装**；见 [报告](REPORT-2026-12-09-llm-local.md) |
| P2 | 插件健康检查：`/api/tools` 返回 `last_error` / 上次耗时；连续失败在工具卡上提示 | 调用失败后接口能看到错误与耗时，前端有提示 | 无 |
| P3 | 插件批量导入：从目录扫描脚本生成清单；参数 schema 可从 `--describe` 推导 | 一条命令导入多个脚本，清单可编辑 | 无 |
| P3 | MCP 客户端评估：先评估协议适配工作量（初始化握手、分页、取消通知、图片 mimeType、同名冲突），再决定是否立项 | 一份评估结论 + 立项/不立项的决定 | F-13（插件进程生命周期）已完成 |
| P3 | 删除会话 UI：后端已有归档；删除要同时清掉绑定它的钩子 `conv_id` | 删一个会话后钩子 `conv_id` 变成 0 | 无 |

## 二、候选设计 / 后置项（不是当前待办）

- **主循环 Hooks（PreRequest / PreStep / PostTool）**：候选设计，见 §3.3。
  等真有第三个注入需求再做，避免提前抽象。
- **插件级权限隔离**：两个布尔值构不成安全边界，需要 OS 沙箱，单独立项。
- **后台任务面板的实现取舍**（做 §一 P2 那条时先定）：
  - **数据源用 systemd，不做进程内登记**：`systemd-run` 起的瞬态单元本来就有
    状态、开始时间、Result 和 journald 日志，进程内再存一份只会和真相不一致，
    而且 xaihi 一重启就全丢；
  - **只做人看的视图**：用户要的是"我自己能看到后台在跑什么"，所以不加
    `job` 这类给模型用的工具 —— 模型要看，用 bash 跑 `systemctl --user status` 就行；
  - 本机已验证（systemd 262）：`list-units 'xaihi-*' --output=json`、`show -p
    ActiveState,SubState,Result,ExecMainPID,ActiveEnterTimestamp`、`journalctl
    --user -u <unit> -n 20 -o cat`、`systemctl --user stop` 都可用；
  - 命名约定是这套方案的前提：单元名必须以 `xaihi-` 开头，否则分不清哪些是
    自己的。现有 `xaihi-weekly-report.timer` 已经是这个风格；
  - 与 hook 分工：面板是"随时看现在到哪了"，hook 是"跑完回来叫一次"，
    两者不互相替代（跑完仍值得 trigger 一次，避免一直盯屏幕）；
  - 不做：跨机器、跨进程重启的持久化、日志落盘轮转（要落盘让脚本自己重定向）。

- **hook 配额（接口被硬编码卡在 10 次/天）** —— 问题已确认，**方案未定**：
  - 现状：`hook.DefaultQuota = 10`（`internal/hook/hook.go:41`），配额参数已从工具里移除
    （2026-12-09），新钩子一律 10 次/天；超了返回「今天 X 已经触发满 10 次了（防失控，明天恢复）」。
    计数在库里的 `fired_day` / `fired_day_count`，跨天清零，重启不清。
  - 为什么不够：真实用法是「每小时唤醒看一次下载进度」，那是 24 次/天，
    中午前就打满，之后当天彻底不响应 —— 而这正是 hook 最典型的场景。
  - 为什么当初要 10：这是**唯一**的防失控闸。脚本写错导致循环触发时，
    每次触发都会跑一轮模型，没有上限就是烧钱。
  - 已知可用的老数据：`quota` 列还在，库里还有 20 / 3 这类手设值，
    但工具不再暴露，新钩子写不进去。
  - 候选方向（**仅供参考，等用户定方案**，别照着直接实现）：
    1. 配额跟着 `uses` / `ttl_h` 一起作为工具参数，由模型按场景设（回到 8 参数前的形态）；
    2. 配额留在底层，但默认值提高（例如 24 或 50），失控风险靠 `cooldown` + 单次成本兜；
    3. 换成速率限制（每分钟 N 次）+ 宽松日上限，而不是硬日配额；
    4. 按用途分级：standing（外部脚本长期引用）给高配额，transient（自己排的唤醒）给低配额。
  - **动手前必须先定：失控时的代价由什么兜住**（配额、冷却、还是用户认账）。
- **上下文压缩的保真度设计**（做 §一 P1 那条时先定，详见 [DESIGN-COMPACTION](DESIGN-COMPACTION.md)）：
  - **已完成**：摘要覆盖的历史不再发送（`927bfda`，`liveMessages` 跳过 `Seq <= SummaryUpto`）。
    conv 1500 的 surface 从 229,127 字符 / 206,769 token 降到 14,643 / 13,214。
  - **下一步第一件事：统一预算公式**（文档 §4.1）。现在有三套计数器：
    摘要触发只算 `Content`（`loop.go:863-870`）、轻量裁剪用 `msgLen` 且 `arguments` 按**字节**算
    （`loop.go:1161-1167`）、最终闸又自己算一遍（`loop.go:298-303`）。要合成一个
    `pressure(wire)`：system + checkpoint + 消息正文 + tool_calls 参数 + tool 结果 + reasoning
    + 图片（1000 token/张）+ 工具 schema（实测 8 个工具 5,516 字符）。
    预算 `B = W − O − S`，`T = 80% × B`，`R = 16% × B`（目标值），全链路 rune + 实测字符/token 比。
  - **其它必须先定的契约**：工具调用/结果为不可拆原子组（现在 `loop.go:770-775` 找不到 user
    边界会退回原切点，真的会拆对）；checkpoint 先落库成功再改内存；工具结果分
    "捕获限流 / 原始保存 / 发送投影"三层，且 `recall` 默认只匹配前 400 字（`tools.go:501`）
    必须同步改；多 profile 的二次压缩选择；surface 缓存键补 checkpoint id 与策略版本。
  - **中文场景的硬要求**：叙述用中文，代码/路径/命令/报错逐字保留原文；否则模型会把
    `internal/store/sqlite.go` 改写成"存储模块的数据库文件"。
  - **顺序**：先统一口径 + 结构不变量测试（冻结现有可接受行为）→ 原子性与工具组边界 →
    投影分离 → 8 段 checkpoint + 保真度基线 → compactions 表与多 profile → 手动 `/compact`。
- **后置**（用户要求）：消息重试、会话重命名、工具说明压缩、surface/clock 缓存淘汰（LRU/TTL）。
- **明确不做**：session 事件溯源（把消息当事件重建请求）。单用户单进程，
  DB 存消息够用，改成事件模型收益不抵风险。

## 三、历史决策记录

### 3.1 插件 / 工具体系

2026-10-25：不引入插件（体量不值）→ 2026-10-28 推翻：kb/web 四个工具更适合脚本形态。

协议要点（详细实现见 DESIGN.md §4）：

```
清单位置：~/.data/xaihi/tools.d/<name>.json（模板在 scripts/tools.d/，deploy 时 @REPO@ 替换）
一次性：command 直接 exec，参数走 XAIHI_ARG_*；超时 timeoutMs；非 0 退出 → 文本 + [exit N]
常驻：persistent:true → JSON-RPC over stdio（initialize / tools/list / tools/call）
作用域：仍由 profiles.json.tools 决定（不引入第二套开关）
不采用：Go plugin(.so)；在配置里表达分支逻辑
```

已完成（2026-10-28/29）：

- 清单目录 `~/.data/xaihi/tools.d/*.json`，模板入仓 `scripts/tools.d/`，deploy.sh 用 `@REPO@` 替换后同步（变更先备份）
- 一次性插件：直接 exec + `XAIHI_ARG_*` 环境变量 + stdin JSON；必填参数宿主侧校验
- 常驻插件：`persistent:true` → JSON-RPC over stdio（initialize/tools/list/tools/call），一进程多工具，
  自动重启、退出时 `ShutdownPlugins()`；示例 `scripts/tools/demo_persist.py`
- 前后端管理：`/api/plugins` 保存/删除清单；工具卡表单（名称/说明/命令/超时/常驻/参数/必填）；
  列表内置在前、外置在后，仅内置显示徽标；说明修改对插件写清单、对内置写 tools.json
- 文档：API.md「工具」与「插件的增删」、DESIGN.md §4

### 3.2 交接 / 唤醒（HANDOFF.md）

**已实现、已验证**（M1，详见 `docs/HANDOFF.md` §10）：配方 → `spawn_task` → 子会话 →
执行记录 → outbox → `/api/wake` → 任务视图；跨本地/云端互调都跑过，
`go test ./...` 与 smoke 配方 E2E 通过。

明确不做：资源探测/租约/排队互斥/命令白名单/外部编排插件；重启即 interrupted，人工收尾。

### 3.3 主循环扩展点（候选设计）

**现状**：`SendWithTools` 是一个大循环，拼系统提示、注入记忆、压缩、执行工具、写库
全在同一段代码里（`internal/agent/loop.go`）。加功能 = 继续往里塞内联代码。

最近一次证据：时间感原本拼在系统提示里，导致 14 万 token 的会话每轮 `0 reused`、
prefill 75 秒（conv 1475）。修法是把时间挪到尾部临时消息（`injectClock`）。
这属于“位置错了”，但**没有一个结构来保证以后不再放错**——所以补了一条测试
（`clock_test.go`：系统提示两次拼装必须相同、且不含时间标记）。

**为什么迟早要重构**：

1. 注入点分散。时间、记忆、待办、摘要、压缩阈值各自在循环里找位置，互相影响；
2. 缓存不变量没被表达出来。“系统提示必须稳定”只写在注释里，下一个人加个
   `[当前目录]`/`[本轮次数]` 就全废，而且没有任何东西会报错；
3. 每个新能力都是一次“改主循环”，回归面越来越大。

**目标形态（对齐 DSH 的 `agent/pre-step`，但不照搬事件溯源）**：

```go
type Hooks struct {
    PreRequest func(*ctx, *store.Conversation) error   // 组装前：压缩、摘要、预算检查
    PreStep    func(*ctx, *store.Conversation, *[]llm.Message) error
                                                       // 每次模型调用前：注入时间/提醒/工具说明
    PostTool   func(*ctx, *store.Conversation, ToolResult) error
                                                       // 工具执行后：结果裁剪、错误分类
}
```

三个位置分别对应现在散落在 `loop.go` 里的三段逻辑；`injectClock` 是 `PreStep` 的
第一个住户。DSH 的对应实现可参考：

```
@deepseek-ai/dsh-time-context  → agent/pre-step 里 return {...decision,
  messages: [...decision.messages, createUserMessage({content:[{type:'text',text}]})]}
@deepseek-ai/dsh-compaction    → surface 替换（我们已有 surfaceCache）
@deepseek-ai/dsh-token-meter   → 计价口径（我们已对齐）
```

**关键约束（真要重构时必须保持）**：

- 稳定前缀 = `buildSystem()` 的产出；任何每轮会变的东西只能进 `PreStep` 的尾部消息。
- 注入不落库（时间、提示），除非它本身就是对话内容。
- 注入要限流，带每会话状态（DSH 用 session projection，我们用包级 map 足够）。

**非目标**：不做 session 事件溯源（把消息当事件重建请求）。那是 DSH 为了回放/审计，
我们现在的“DB 里存消息 + 每次重算 surface”已经够用，改成事件模型收益不抵风险。

**如果将来要做，第一步（最小）**：在 `SendWithTools` 里定义 `Hooks` 结构体，把
`injectClock` / `maybeSummarize` / `buildSurface` 三处挪进去，行为不变、测试全绿；
之后再考虑让工具或插件在 `PreStep` 里注册。

#### 已完成（2026-12-07）：Agent/Turn 拆分

先做了最疼的一半——不是钩子，而是**把每轮状态从 Agent 上摘掉**：

- `Agent` 只剩 `cfg / llm / st / profile / mem / wiki`，不可变；
- 新增 `internal/agent/turn.go`：`Turn` 持有 `Conv / MaxRounds / MsgOrigin / Effort /
  Drain / OnInterject / OnStats / OnToolStart / OnStage / OnSeq / SpawnTask / FailTask`；
- `SendWithTools(ctx, turn, text, images, onDelta, onTool)`，会话从 `turn.Conv` 拿；
- `web` 层不再改写 `s.a`（以前 `ag := s.a; ag.OnStats = ...` 会互相覆盖），
  改为 `s.agentFor(prof)` 按 profile 缓存（`internal/web/agents.go`，带 profile 指纹，
  改设置后自动重建，不用重启）；
- 思考强度覆盖从“改 profile”移到 `Turn.Effort`，避免临时改强度把缓存打散。

**顺带修掉的真实缺陷**：`s.a` 是进程级共享实例，两个并发请求（没带 profile 的那条路）
会互相覆盖回调和 `MaxRounds`；`llm.SessionID` 也是每轮写到共享 client 上。
现在 Agent 不可变，这些问题在结构上不存在了。

**还没做**：钩子化（`PreRequest/PreStep/PostTool`）、把 `buildSurface/maybeSummarize`
挪进去。等真有第三个注入需求时再做，避免提前抽象。

### 3.3b 钩子：注册收口到会话内工具（2026-12-09）

**决定**：移除 `xaihi hook add`，注册只保留对话内的 `hook_add` 工具；
`hook list` / `hook rm` / `trigger` 仍留在 CLI。

**理由**：钩子的定义是"触发时叫醒**这个**会话"，而"这个"只有会话里有。
CLI 注册没有会话可绑，只能写 `conv_id=0`（=收件箱）—— 用户和模型都不会察觉，
这正是"以为绑上了、实际落进收件箱"那类问题的来源。

**证据**：移除前全仓检索，**没有任何部署脚本或 systemd 单元调用 `xaihi hook add`**
（`xaihi-test-ping.service` / `xaihi-weekly-report.service` 只调 `xaihi trigger`）。
它只存在于自己的帮助文本和文档里。

**分层从此明确**：

| 谁 | 做什么 | 在哪 |
|---|---|---|
| 调度 | 定时/事件 | systemd timer、cron、inotify —— **不在 xaihi 里** |
| 注册 | "叫醒哪个会话、说什么" | 对话内 `hook_add` |
| 触发 | 按名字叫醒 | `xaihi trigger` / `POST /api/trigger` |

**配套**：`hook_add` 在 `env.ConvID <= 0` 时直接拒绝并说明原因（以前静默写 0）。

### 3.4 部署脚本（F-1 已重写并验证）

`scripts/deploy.sh` 在 F-1 里重写过：之前的版本还指向已删除的 `cmd/agentd`，
部署链路其实早就断了，最近的部署都是手工 `go build` + `systemctl restart`。

现在的行为（改脚本时保持）：

1. `go build -o /tmp/xaihi.new.$$ -ldflags "-X main.version=<commit>" ./cmd/xaihi`：
   先构建到临时文件，失败不影响线上；commit 短 id 嵌进二进制，部署后 `xaihi version` 可查。
2. 前端**原子构建**：`npm run build -- --outDir dist.new --emptyOutDir`，成功后才
   `mv dist.new dist`；构建失败时线上 `web/dist` 原样不动（不会白屏）。
3. 覆盖二进制前备份 `~/.local/bin/xaihi.prev`；健康检查失败或启动失败时自动回滚并 `exit 1`。
4. 健康检查 `curl -s --noproxy '*' http://127.0.0.1:18400/api/health` 必须 200，
   否则回滚 + `systemctl --user status --no-pager -n 15` + `exit 1`。
5. 参数：`--no-front`（只发后端）、`--no-plugins`、`--only-web`（只构建前端、不重启）。
6. 先构建成功再停服务，把停机时间压到最小。

还没做（后置）：部署前自动跑 `go test ./...`；部署成功后把 commit 短 id + 耗时写一行到
`~/.data/xaihi/xaihi.log`。

### 3.5 修复清单（2026-12-07）

`docs/FIXLIST-2026-12-07.md` 的 F-1 → F-18 已按顺序落地（每条一个提交，提交信息带 F-编号），
逐条验收见清单本身、全局验收见清单末尾。**已全部结案**：验收中新发现的
F-19～F-22 也已修复，清单转为历史记录，不再追加。新缺陷记到 [AUDIT.md](AUDIT.md)。
