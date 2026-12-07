# xaihi 计划与待办

## 一、工具/插件体系的决策记录

2026-10-25：不引入插件（体量不值）→ 2026-10-28 推翻：kb/web 四个工具更适合脚本形态。

协议要点（详细实现见 §二、DESIGN.md §4）：

```
清单位置：~/.data/xaihi/tools.d/<name>.json（模板在 scripts/tools.d/，deploy 时 @REPO@ 替换）
一次性：command 直接 exec，参数走 AGENTD_ARG_*；超时 timeoutMs；非 0 退出 → 文本 + [exit N]
常驻：persistent:true → JSON-RPC over stdio（initialize / tools/list / tools/call）
作用域：仍由 profiles.json.tools 决定（不引入第二套开关）
不采用：Go plugin(.so)；在配置里表达分支逻辑
```

## 二、插件体系：已完成 / 待做

已完成（2026-10-28/29）：
- 清单目录 `~/.data/xaihi/tools.d/*.json`，模板入仓 `scripts/tools.d/`，deploy.sh 用 `@REPO@` 替换后同步（变更先备份）
- 一次性插件：直接 exec + `AGENTD_ARG_*` 环境变量 + stdin JSON；必填参数宿主侧校验
- 常驻插件：`persistent:true` → JSON-RPC over stdio（initialize/tools/list/tools/call），一进程多工具，
  自动重启、退出时 ShutdownPlugins()；示例 `scripts/tools/demo_persist.py`
- 前后端管理：`/api/plugins` 保存/删除清单；工具卡表单（名称/说明/命令/超时/常驻/参数/必填）；
  列表内置在前、外置在后，仅内置显示徽标；说明修改对插件写清单、对内置写 tools.json
- 文档：API.md「工具」与「插件的增删」、DESIGN.md §4

待做：
- MCP 客户端：直接复用常驻通道接标准 MCP server（配置里只写 command）
- 插件健康检查：`/api/tools` 返回 last_error / 上次耗时；连续失败给提示
- 插件批量导入：从目录扫描脚本生成清单；参数 schema 可从 `--describe` 推导
- 插件级权限：是否允许网络/写盘（现在没有沙箱）

## 三、交接/唤醒（HANDOFF.md）

M1 进行中：配方 → spawn_task → 子会话 → 执行记录 → outbox → /api/wake → 任务视图。
明确不做：资源探测/租约/排队互斥/命令白名单/外部编排插件；重启即 interrupted，人工收尾。

## 四、主循环的扩展点重构（待做）

**现状**：`SendWithTools` 是一个大循环，拼系统提示、注入记忆、压缩、执行工具、写库
全在同一段代码里（`internal/agent/loop.go`）。加功能 = 继续往里塞内联代码。

最近一次证据：时间感原本拼在系统提示里，导致 14 万 token 的会话每轮 `0 reused`、
prefill 75 秒（conv 1475）。修法是把时间挪到尾部临时消息（`injectClock`）。
这属于"位置错了"，但**没有一个结构来保证以后不再放错**——所以补了一条测试
（`clock_test.go`：系统提示两次拼装必须相同、且不含时间标记）。

**为什么迟早要重构**：

1. 注入点分散。时间、记忆、待办、摘要、压缩阈值各自在循环里找位置，互相影响；
2. 缓存不变量没被表达出来。"系统提示必须稳定"只写在注释里，下一个人加个
   `[当前目录]`/`[本轮次数]` 就全废，而且没有任何东西会报错；
3. 每个新能力都是一次"改主循环"，回归面越来越大。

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

**关键约束（重构时必须保持）**：

- 稳定前缀 = `buildSystem()` 的产出；任何每轮会变的东西只能进 `PreStep` 的尾部消息。
- 注入不落库（时间、提示），除非它本身就是对话内容。
- 注入要限流，带每会话状态（DSH 用 session projection，我们用包级 map 足够）。

**非目标**：不做 session 事件溯源（把消息当事件重建请求）。那是 DSH 为了回放/审计，
我们现在的"DB 里存消息 + 每次重算 surface"已经够用，改成事件模型收益不抵风险。

**第一步（最小）**：在 `SendWithTools` 里定义 `Hooks` 结构体，把
`injectClock` / `maybeSummarize` / `buildSurface` 三处挪进去，行为不变、测试全绿；
之后再考虑让工具或插件在 `PreStep` 里注册。

### 已完成（2026-12-07）：Agent/Turn 拆分

先做了最疼的一半——不是钩子，而是**把每轮状态从 Agent 上摘掉**：

- `Agent` 只剩 `cfg / llm / st / profile / mem / wiki`，不可变；
- 新增 `internal/agent/turn.go`：`Turn` 持有 `Conv / MaxRounds / MsgOrigin / Effort /
  Drain / OnInterject / OnStats / OnToolStart / OnStage / OnSeq / SpawnTask / FailTask`；
- `SendWithTools(ctx, turn, text, images, onDelta, onTool)`，会话从 `turn.Conv` 拿；
- `web` 层不再改写 `s.a`（以前 `ag := s.a; ag.OnStats = ...` 会互相覆盖），
  改为 `s.agentFor(prof)` 按 profile 缓存（`internal/web/agents.go`，带 profile 指纹，
  改设置后自动重建，不用重启）；
- 思考强度覆盖从"改 profile"移到 `Turn.Effort`，避免临时改强度把缓存打散。

**顺带修掉的真实缺陷**：`s.a` 是进程级共享实例，两个并发请求（没带 profile 的那条路）
会互相覆盖回调和 `MaxRounds`；`llm.SessionID` 也是每轮写到共享 client 上。
现在 Agent 不可变，这些问题在结构上不存在了。

**还没做**：钩子化（`PreRequest/PreStep/PostTool`）、把 `buildSurface/maybeSummarize`
挪进去。等真有第三个注入需求时再做，避免提前抽象。


## 四之二、修复清单（2026-12-07）

一轮外部审阅 + 逐条核实后列出的 18 条缺陷（部署链路、插件路径越界、handoff 假成功、
前端跨会话串台、摘要重复调用等），已整理成可执行的任务表：

**`docs/FIXLIST-2026-12-07.md`**

按 F-1 → F-18 顺序做；F-1（deploy.sh）必须最先，否则修复发不出去。

## 五、其他待办
- 工具说明再压缩（`recall` 649 字符 → ~200）以省上下文。
- 归档页「恢复」图标已做；删除会话 UI 尚未提供。
- 设置里显示"上次自动归档时间/数量"。
- 消息重试、会话重命名。

## 六、已完成但仍需沿用（部署脚本）

`scripts/deploy.sh` 已实现并验证（2026-10-26），部署时一律用它，不再手敲命令：

```
scripts/deploy.sh              # 构建后端 + 前端 → 重启 → 健康检查
scripts/deploy.sh --no-front   # 只发后端（前端没改时更快）
```

它的行为（改脚本时保持这四条）：
1. `go build -o /tmp/xaihi.new.$$ ./cmd/xaihi`：先构建到临时文件，构建失败不影响线上。
2. 未加 `--no-front` 时 `cd web && npm run build`（产物进 `web/dist`，18400 直接读它）。
3. `systemctl --user stop xaihi` → `cp` 到 `~/.local/bin/xaihi` → `chmod +x` → `start`。
4. `curl -s --noproxy '*' http://127.0.0.1:18400/api/health` 必须 200，否则打印
   `systemctl --user status --no-pager -n 15` 并 `exit 1`。

下一步打算（未做）：
- `--only-go` / `--only-web` 更细的粒度，避免无谓的整轮重启。
- 部署前自动跑 `go test ./...`，失败即中止。
- 部署成功后把 commit 短 id + 耗时写一行到 `~/.data/xaihi/xaihi.log`（用 `logx` 同款格式）。
