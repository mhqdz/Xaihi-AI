# xaihi 文档索引

分三类看：**当前有效**（跟着代码走，改代码要同步改）、**记录**（历史，不再更新）、**专题**。

## 当前有效

| 内容 | 位置 |
|---|---|
| 接口：路由 / SSE 事件 / 工具与插件 / 钩子 / 上下文统计 | [API.md](API.md) |
| 设计理念：为什么这样做（插件两层、上下文口径、生成保险、设置分层） | [DESIGN.md](DESIGN.md) |
| 前端视觉约定：色阶 / 字体 / 卡片 / 消息三态 / 右栏 / 按钮 / 坑 | [UI.md](UI.md) |
| **计划与待办**：当前待办（带验收与依赖）+ 历史决策记录 | [PLAN.md](PLAN.md) |
| **全局 system prompt**：内置模板在 `internal/config/default-system-prompt.md`，运行时副本在 `~/.data/xaihi/system-prompt.md` | 代码 / 本机文件 |
| **缺陷登记**：P0/P1/P2 历史审计 + 待修（U-1/U-2）+ 已修（U-3/U-4） | [AUDIT.md](AUDIT.md) |
| **本机推理探查（2026-12-09）**：vision 为何走 CPU / 长会话首字慢的实测与调参建议 | [REPORT-2026-12-09-llm-local.md](REPORT-2026-12-09-llm-local.md) |
| **待修清单（2026-12-09）**：中断按钮不可见 / 标尺错位 / 粘贴图片无落盘路径（均已定位，F-1～F-3） | [FIXLIST-2026-12-09.md](FIXLIST-2026-12-09.md) |
| 交接与唤醒功能：配方 / 子会话 / outbox / 失败矩阵 | [HANDOFF.md](HANDOFF.md) |
| 踩坑记录：现象 → 原因 → 修法 | [REPAIR.md](REPAIR.md) |

**开工顺序**：先读 [PLAN.md](PLAN.md) 的「当前待办」，再按需查 API/DESIGN。

**前端行为验证**：`scripts/ui-test/check_conv_isolation.py`（geckodriver + headless Firefox，
覆盖跨会话不串台、生成中新建会话、只贴图能发）。

## 记录（历史，不再更新）

| 内容 | 位置 | 说明 |
|---|---|---|
| 2026-12-07 那轮修复清单（F-1～F-22） | [FIXLIST-2026-12-07.md](FIXLIST-2026-12-07.md) | ✅ 全部完成，含验收记录 |
| 2026-11-10 会话交接快照 | [SESSION-HANDOFF.md](SESSION-HANDOFF.md) | ⚠️ 已过时（改名/钩子入库/重构都发生在其后） |
| 2026-11-03 交接功能自主审计 | [HANDOFF-AUDIT.md](HANDOFF-AUDIT.md) | 历史审计 |
| 前端重构计划（架构 A） | [REFACTOR-UI.md](REFACTOR-UI.md) | 当时的设计，已落地 |
| 前端全面优化交接包 | [UI-OPTIMIZATION.md](UI-OPTIMIZATION.md) | 当时的现状快照 |

## 专题

| 内容 | 位置 |
|---|---|
| 记忆系统：现状、边界与缺口 | [MEMORY-STATUS.md](MEMORY-STATUS.md) |
| 记忆/wiki/人格：开发路线图 | [MEMORY-ROADMAP.md](MEMORY-ROADMAP.md) |
| Dreaming：手动、单人格、wiki-only 的闭环 | [DREAMING.md](DREAMING.md) |
| StS2 文本桥（给 agent 的施工说明，另一个项目） | [STS2-BRIDGE.md](STS2-BRIDGE.md) |

## 约定

- 改代码时同步改对应文档；**状态类信息**（做完没做完）只写在 PLAN / AUDIT 里，其他文档不要重复。
- 新缺陷记到 [AUDIT.md](AUDIT.md)，带编号（U-n）与状态（待修 / 已修 + 提交号）。
- 知识库里只保留一条运行事实：`kb get 010600`（端口 / 目录 / 配置 / 常用命令）。
  改运行事实走 `kb update 010600 <草稿.md>`，不要写进本目录。
