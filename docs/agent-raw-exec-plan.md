# Agent 裸执行模式 (raw_exec) — 实施计划

> Status: Draft (设计阶段，待批准)
> Owner: huangzhe
> Last updated: 2026-07-03

## 目标

让 Multica 作为纯粹的"agent 进程管理器"：启动/调度各 Claude Code 实例，把 issue 当作 agent 进程的**看板**——issue 上加评论 = 往 agent session 输入内容，agent 的输出自动显示在 issue comment 上。

**关键约束**：
- agent **不注入 runtime brief**（CLAUDE.md 不写 workflow / issue metadata / comment formatting 等任何 Multica 业务指令，agent 不知道 `multica` CLI 的存在）
- prompt 就是用户输入的原文，**不做任何包裹**（不加 "You are running as..." 头）
- agent 的最终输出由 **daemon 拦截 stdout** 自动回写到 issue comment（agent 不需要主动调用 CLI）

## 现状分析

### Task kind 判定机制

`agent_task_queue.context` JSONB 已是标准区分机制：
- `quick_create`：`context.type="quick_create"` + `issue_id=NULL`，daemon 在 `BuildPrompt` 里用 `task.QuickCreatePrompt != ""` 分支识别
- `autopilot`：`autopilot_run_id` 非空
- `chat`：`chat_session_id` 非空
- 标准 assignment / comment：`issue_id` 非空，无 context.type

`gcMetaForTask` (daemon.go:3196) 按 ChatSessionID → AutopilotRunID → IssueID → QuickCreatePrompt 顺序判定 kind。

### 结果回写已有 fallback

`service/task.go:1446-1481`：`CompleteTask` 时，若 `task.IssueID.Valid` 且 agent 未主动发过 comment，会用 `result.Output` 合成一条 comment 发到 issue。**raw_exec 完全复用此 fallback**——agent 不发 comment（它不知道 CLI），daemon 把 stdout 作为 `result.Comment` 上报 → server 自动合成 issue comment。

### Comment 触发链路

`handler/comment.go:CreateComment` → `triggerTasksForComment` → `computeCommentAgentTriggers` → `EnqueueTaskForIssue/Mention`。这条链路**原封不动复用**：raw_exec issue 上的评论仍走标准 comment routing，触发 issue assignee。

## 设计（已审查定稿）

### 核心机制：agent flag 透传（D3 决策）

`agent.raw_exec_mode boolean` 是**唯一真相源**。claim 响应透传 `agent.raw_exec_mode` 给 daemon，daemon 据此决定是否跳过 brief、是否用裸 prompt。server 端状态钩子也读 `agent.raw_exec_mode`。

**不使用** `context` JSONB 标记，**不新增** sqlc query，**不新增** `RawExecContext` 类型。净减代码。

### Prompt 优先级（D4 决策）

raw_exec task 的 prompt 来源优先级：
1. **trigger comment content**（评论触发时）—— 评论原文
2. **issue description**（on-assign 触发，无评论时）—— issue 描述
3. **两者都空 → 不触发 task**（comment routing / on-assign 检查到无 prompt 时跳过入队）

claim handler 在 line 1384 已 `GetIssue(task.IssueID)`，issue.Description 可用。新增 `resp.RawExecPrompt` 字段，server 端按上述优先级填好，daemon 直接用。

### Task kind 判定优先级

raw_exec 在 daemon 端 `BuildPrompt` 最高优先级判定：

```
BuildPrompt(task):
  if task.RawExec:                  # 最高优先级
    return task.RawExecPrompt       # server 已填好的 prompt
  if task.ChatSessionID != "": return buildChatPrompt
  if task.TriggerCommentID != "": return buildCommentPrompt
  ...
```

### Comment routing 分流（D1 决策）

抽取共享内部函数 `enqueueIssueTaskRawAware()`，**6 个**公开 Enqueue 方法统一调用它：
- `EnqueueTaskForIssue` / `EnqueueTaskForIssueWithHandoff`
- `EnqueueTaskForMention` / `EnqueueTaskForThreadParent`
- `EnqueueTaskForSquadLeader` / `EnqueueTaskForSquadLeaderWithHandoff`

单点检查 `agent.raw_exec_mode`，若为 true 则走 raw_exec 路径（用 `CreateAgentTask` + 后续 claim 时透传 flag）。WithHandoff 变体在 raw_exec 下 handoff note 不作为 prompt（D4 优先级：comment > issue description），但可保留作为 issue_context 备忘（若仍写 issue_context）或直接忽略。

### Issue 状态钩子（D2 决策）

server 端 `ClaimTaskForRuntime` / `CompleteTask` 钩子读 `agent.raw_exec_mode`：
- claim 时若 raw_exec → `UpdateIssueStatus(in_progress)`
- complete 时若 raw_exec → `UpdateIssueStatus(in_review)`
- 不新增 daemon→server RPC，集中在 server 侧

## 改动清单

### 1. Schema migration — agent.raw_exec_mode

`migrations/129_agent_raw_exec_mode.up.sql`：

```sql
ALTER TABLE agent ADD COLUMN IF NOT EXISTS raw_exec_mode boolean NOT NULL DEFAULT false;
```

`make sqlc` 重新生成 `db.Agent` struct（带 `RawExecMode bool`）。

### 2. Service 层 — 共享分流函数（D1/D3 决策）

`server/internal/service/task.go`：

抽取 `enqueueIssueTaskRawAware`，4 个公开方法（`EnqueueTaskForIssue` / `EnqueueTaskForMention` / `EnqueueTaskForThreadParent` / `EnqueueTaskForSquadLeader`）调用它。`enqueueIssueTaskRawAware` 内部检查 `agent.RawExecMode`：
- **true** → 用 `CreateAgentTask` 入队（标准 task 行，issue_id 非空，无 context 标记），flag 由 claim 透传
- **false** → 现有 `enqueueIssueTask` / `enqueueMentionTask` 路径

**D4 守卫**：on-assign 触发时（无 triggerCommentID），若 raw_exec 且 issue description 为空 → 返回 `ErrRawExecNoPrompt`，不入队。comment routing 已有 `hasPendingTaskForIssueAndAgent` 去重逻辑可参考跳过模式。trigger comment 触发时总有评论内容，不会命中此守卫。

### 3. Claim handler — 透传 flag + 预填 prompt（D3/D4 决策）

`server/internal/handler/daemon.go:ClaimTaskByRuntime`：

- `TaskAgentData` 加 `RawExecMode bool` 字段（line 347），从 agent 行填入
- line 1384 已 `GetIssue(task.IssueID)`，issue.Description 可用
- 新增 `resp.RawExecPrompt string`，按 D4 优先级填充：
  ```
  if agent.RawExecMode:
    if task.TriggerCommentContent != "": resp.RawExecPrompt = trigger comment
    else if issue.Description != "":     resp.RawExecPrompt = issue.Description
    # 两者都空：理论上 D4 守卫已拦下，claim 不会拿到；防御性留空
  ```

### 4. Daemon Task 结构 — 新增字段

`server/internal/daemon/types.go:Task`：

```go
RawExec      bool   `json:"raw_exec,omitempty"`        // true: skip brief, use RawExecPrompt as bare prompt
RawExecPrompt string `json:"raw_exec_prompt,omitempty"` // pre-resolved prompt (comment or issue desc)
```

`AgentData` 加 `RawExecMode bool`。

### 5. Prompt 构建 — 裸 prompt

`server/internal/daemon/prompt.go:BuildPrompt`：

```go
func BuildPrompt(task Task, provider string) string {
    if task.RawExec {
        return task.RawExecPrompt  // server 已填好，daemon 不包裹
    }
    // 现有分支...
}
```

删除原 plan 的 `buildRawExecPrompt` 函数——prompt 解析下沉到 server 端 claim handler（D4 优先级逻辑集中可测）。

### 6. Brief 注入 — 跳过

`server/internal/daemon/daemon.go:runTask` (line 3634)：

```go
var runtimeBrief string
if !task.RawExec {
    runtimeBrief, err = execenv.InjectRuntimeConfig(env.WorkDir, provider, taskCtx)
    ...
}
```

`execenv/context.go:writeContextFiles`：raw_exec 时跳过 `issue_context.md`，**保留** skill 文件（skill 是能力声明，不属于 Multica 业务指令）。

### 7. 结果回写 — 复用现有 fallback + 修 trivial 抑制

`service/task.go:CompleteTask` fallback（line 1461-1481）复用：agent 不发 comment → fallback 用 `result.Output` 合成 issue comment。

**关键修复**：`isTrivialDoneOutput`（line 129）含 `"done"`/`"完成"`/`"完了"`，raw_exec agent 简短输出会被当 trivial 抑制。raw_exec 模式下 comment 是**唯一**输出来源，**必须跳过 trivial 检查**。改 line 1470：

```go
if task.TriggerCommentID.Valid && isTrivialDoneOutput(body) && !isRawExecTask(task) {
    // suppress
}
```

`isRawExecTask` 读 agent.RawExecMode（或 task 透传的标记）。

### 8. Issue 状态钩子（D2 决策）

`service/task.go`：
- `ClaimTaskForRuntime`（line 1112）claim 成功后：若 `agent.RawExecMode` 且 `task.IssueID.Valid` → `UpdateIssueStatus(issue_id, "in_progress")`
- `CompleteTask`（line 1369）完成时：若 raw_exec → `UpdateIssueStatus(issue_id, "in_review")`
- `FailTask` 同理可选 `in_progress`（失败时不应自动 in_review）

### 9. API / CLI 入口

- **API**：`PATCH /api/agents/{id}` 新增 `raw_exec_mode` 字段（agent handler 已有 CRUD，加字段）
- **CLI**：`multica agent update <id> --raw-exec` / `--no-raw-exec`

## 实施顺序

1. **migration 129**：agent 表加 `raw_exec_mode boolean default false`
2. **sqlc 重新生成**：`db.Agent` 带 `RawExecMode`
3. **service/task.go**：抽取 `enqueueIssueTaskRawAware`，4 个 Enqueue 方法调用它；加 D4 守卫（on-assign + raw_exec + 空 description → 不入队）；加状态钩子（ClaimTaskForRuntime → in_progress，CompleteTask → in_review）；修 trivial 抑制（raw_exec 跳过）
4. **handler/daemon.go**：`TaskAgentData` 加 `RawExecMode`；claim 时透传 + 预填 `resp.RawExecPrompt`（comment > issue description）
5. **daemon/types.go**：`Task` 加 `RawExec` + `RawExecPrompt`；`AgentData` 加 `RawExecMode`
6. **daemon/prompt.go**：`BuildPrompt` 最高优先级判定 raw_exec，返回 `task.RawExecPrompt`
7. **daemon/daemon.go:runTask**：raw_exec 跳过 `InjectRuntimeConfig`
8. **daemon/execenv/context.go**：raw_exec 跳 `issue_context.md`，保留 skill 文件
9. **handler/agent.go**：agent CRUD 支持 `raw_exec_mode` 字段
10. **CLI**：`multica agent update <id> --raw-exec / --no-raw-exec`
11. **验证（D5 全覆盖）**：
    - `make test`（Go）
    - **CRITICAL regression**：`trivial_done_test.go` 新增用例——raw_exec + 输出"完成" → **不抑制**，comment 仍发到 issue（现有测试只测"非 raw_exec 抑制"，raw_exec 改动后必须证明修复生效）
    - 单元测试：
      - `enqueueIssueTaskRawAware`：6 个 Enqueue 方法分流；agent.RawExecMode=true/false 双路径
      - D4 守卫：triggerCommentID 空 + raw_exec + 空 desc → 不入队；triggerCommentID 空 + raw_exec + 有 desc → 入队；triggerCommentID 非空 → 总入队
      - 状态钩子：ClaimTaskForRuntime + raw_exec → in_progress；CompleteTask + raw_exec → in_review；非 raw_exec → 不翻 status；claim 失败 → 不翻
      - `BuildPrompt`：task.RawExec=true → 返回 RawExecPrompt 裸值；task.RawExec=false → 走现有分支
      - claim 透传：agent.RawExecMode → resp.Agent.RawExecMode；trigger comment 优先 → resp.RawExecPrompt；无 trigger → issue description → resp.RawExecPrompt
    - 集成测试：
      - raw_exec agent 评论触发 → claim 透传 → daemon 跳 brief → 输出回写 issue comment
      - on-assign + 有 description → 用 description 作 prompt 裸执行
      - on-assign + 空 description → 不入队（D4 守卫）
      - @mention raw_exec agent → 裸执行（D1 分流覆盖 mention 触发源）

## 已确认决策

1. **flag 位置：agent 级**（D1/D3）。`agent.raw_exec_mode` 是唯一真相源，claim 透传给 daemon，不存 context JSONB。
2. **issue 状态钩子：server 端 ClaimTask/CompleteTask**（D2）。不新增 daemon→server RPC。
3. **PR 范围：后端 + CLI**。agent 设置页 UI toggle 后续单独 PR。
4. **comment routing 分流：抽取共享函数**（D1）。6 个 Enqueue 方法（含 WithHandoff 变体）单点检查 agent.raw_exec_mode。
5. **prompt 优先级：comment > issue description > 不触发**（D4）。on-assign 无评论时用 issue description，空则不入队并发系统 comment 提示。

## 待解决问题（实施时确认）

1. **session resume**：raw_exec task 复用 workdir（同 agent+issue pair），PriorSessionID 仍生效——续 session 行为符合"评论 = session 续聊"的需求。✅
2. **gcMetaForTask**：raw_exec 走 GCKindIssue 分支（issue_id 非空），GC 行为正确。✅
3. **quick_create 撞车**：raw_exec 不用 context JSONB，无撞车风险。✅
4. **方案 3B 副作用**：raw_exec agent 不能再接普通 Multica 工作流 issue。若需混用，未来可加 issue 级 override flag。

## NOT in scope

- **agent 设置页 UI toggle**：后续单独 PR（D5 决策 3）。本次仅后端 API + CLI。
- **issue 级 raw_exec override**：当前 raw_exec 是 agent 属性，一个 agent 的所有 issue 都裸执行。issue 级 override flag 留待未来需要混用时再加。
- **raw_exec agent 接入普通 Multica 工作流**：raw_exec agent 不再走标准 brief，不响应 issue metadata / comment formatting 等指令。这是设计意图，不是缺失。
- **daemon→server issue status RPC**：D2 决策用 server 端钩子，不新增跨层 RPC。

## What already exists（复用而非重建）

| 既有能力 | 本 plan 复用方式 |
|---------|----------------|
| `agent_task_queue.context` JSONB | **不使用**（D3 决策改用 agent flag 透传，更 DRY） |
| `CreateAgentTask` sqlc query | 直接复用，raw_exec 用标准 task 行 + agent flag |
| `CompleteTask` comment fallback（task.go:1461-1481） | 复用，agent 不发 comment → fallback 用 stdout 合成 comment |
| comment routing 链路 | 复用，6 个 Enqueue 方法内部分流 |
| workdir 复用 + session resume | 复用，同 agent+issue pair 自动续 session |
| skill 文件注入（`.claude/skills/`） | 保留，raw_exec 仍注入 skill 文件 |
| `UpdateIssueStatus` sqlc query（issue.sql:105） | 复用，状态钩子直接调 |
| `GetIssue` 在 claim handler（line 1384） | 复用，D4 prompt 取 issue.Description |
| `parseQuickCreateContext` 模式 | **不镜像**（D3 不用 context JSONB） |

## Failure modes

| 失败场景 | 测试覆盖 | 错误处理 | 用户可见 |
|---------|---------|---------|---------|
| on-assign + 空 description → 空任务 | D4 守卫测试 | 不入队，发系统 comment 提示 | ✅ 提示 comment（见下） |
| claim 失败时 status 翻转 | 状态钩子测试 | claim 失败不翻 status | issue 误停在 in_progress ⚠️ 需确认 |
| FailTask 时 status | 状态钩子测试 | 失败不翻 in_review | 看板正确显示失败 |
| raw_exec agent 输出 "完成" 被 trivial 抑制 | **CRITICAL regression 测试** | raw_exec 跳过 trivial 检查 | comment 正常发到 issue |
| agent flag 被改但 task 进行中 | N/A（D3 单一真相源，flag 实时读） | flag 改动立即生效 | 一致 |

### on-assign + 空 description 静默提示（已确认）

当 raw_exec agent 被 on-assign 触发但 issue description 为空时，D4 守卫会拒绝入队。为避免用户困惑，在 `enqueueIssueTaskRawAware` 守卫命中时**发一条系统 comment** 到 issue，提示用户：

```
未触发 agent 执行：该 issue 未填写 description，且无评论。raw_exec agent 需要通过 issue description 或评论获取执行 prompt。请补充 description 或在 issue 上添加评论。
```

实现：守卫命中时调 `createAgentComment(ctx, issueID, agentID, 提示文本, "system", pgtype.UUID{}, pgtype.UUID{})`（复用 task.go:2419 的 `createAgentComment`，type="system"）。这条 comment 由 agent 身份发出但标记为 system 类型，UI 可区分于正常 agent 输出。

## Implementation Tasks

- [ ] **T1 (P1, human: ~30min / CC: ~5min)** — migration — 新增 `migrations/129_agent_raw_exec_mode.up.sql` + down
  - Surfaced by: 改动清单 §1
  - Files: `server/migrations/129_agent_raw_exec_mode.up.sql`, `129_agent_raw_exec_mode.down.sql`
  - Verify: `make sqlc` 重新生成 `db.Agent` 带 `RawExecMode bool`
- [ ] **T2 (P1, human: ~2h / CC: ~15min)** — service/task.go — 抽取 `enqueueIssueTaskRawAware`，6 个 Enqueue 方法分流
  - Surfaced by: 架构审查 D1 — 4 条触发源覆盖缺口
  - Files: `server/internal/service/task.go`
  - Verify: 单元测试 6 方法 × raw_exec true/false 双路径
- [ ] **T3 (P1, human: ~1h / CC: ~10min)** — service/task.go — D4 守卫 + 状态钩子
  - Surfaced by: 架构审查 D2/D4
  - Files: `server/internal/service/task.go`
  - Verify: 单元测试 D4 三分支 + 状态钩子 in_progress/in_review
- [ ] **T4 (P1, human: ~30min / CC: ~5min)** — service/task.go — 修 trivial 抑制（CRITICAL regression）
  - Surfaced by: 测试审查 — raw_exec 唯一输出通道不能被抑制
  - Files: `server/internal/service/task.go:1470`, `internal/service/trivial_done_test.go`
  - Verify: regression 测试 raw_exec + "完成" → 不抑制
- [ ] **T5 (P1, human: ~1h / CC: ~10min)** — handler/daemon.go — claim 透传 + 预填 RawExecPrompt
  - Surfaced by: 架构审查 D3/D4
  - Files: `server/internal/handler/daemon.go`, `server/internal/handler/agent.go` (TaskAgentData)
  - Verify: 单元测试 claim 透传 + prompt 优先级
- [ ] **T6 (P1, human: ~45min / CC: ~8min)** — daemon — Task 字段 + BuildPrompt + 跳 brief
  - Surfaced by: 改动清单 §4-8
  - Files: `server/internal/daemon/types.go`, `server/internal/daemon/prompt.go`, `server/internal/daemon/daemon.go`, `server/internal/daemon/execenv/context.go`
  - Verify: 单元测试 BuildPrompt raw_exec 分支
- [ ] **T7 (P2, human: ~30min / CC: ~5min)** — handler/agent.go + CLI — agent CRUD + `--raw-exec` flag
  - Surfaced by: 改动清单 §9-10
  - Files: `server/internal/handler/agent.go`, CLI agent update 命令
  - Verify: API round-trip + CLI 切换
- [ ] **T8 (P1, human: ~2h / CC: ~15min)** — 集成测试 — 端到端 4 场景
  - Surfaced by: 测试审查 D5
  - Files: `server/internal/service/task_raw_exec_test.go`（新建）
  - Verify: `make test` 通过

## Worktree parallelization strategy

| Step | Modules touched | Depends on |
|------|----------------|------------|
| T1 migration | migrations/, sqlc 生成 | — |
| T2 enqueue 分流 | service/ | T1 |
| T3 D4 守卫+状态钩子 | service/ | T1 |
| T4 trivial 修复 | service/ | T1 |
| T5 claim 透传 | handler/ | T1 |
| T6 daemon 改动 | daemon/, daemon/execenv/ | T5 (字段定义) |
| T7 API+CLI | handler/, cmd/ | T1 |
| T8 集成测试 | service/ (test) | T2-T7 |

**Sequential implementation, no parallelization opportunity** — T2/T3/T4 都在 service/task.go 同文件，T5/T7 在 handler 同目录，无法干净拆分到独立 worktree。建议单 worktree 顺序执行 T1→T8。

## GSTACK REVIEW REPORT

| Review | Trigger | Why | Runs | Status | Findings |
|--------|---------|-----|------|--------|----------|
| CEO Review | `/plan-ceo-review` | Scope & strategy | 0 | — | — |
| Codex Review | `/codex review` | Independent 2nd opinion | 0 | — | — |
| Eng Review | `/plan-eng-review` | Architecture & tests (required) | 1 | CLEAR | 5 issues, 0 critical gaps |
| Design Review | `/plan-design-review` | UI/UX gaps | 0 | — | — |
| DX Review | `/plan-devex-review` | Developer experience gaps | 0 | — | — |

- **UNRESOLVED:** 0
- **VERDICT:** ENG CLEARED — ready to implement
