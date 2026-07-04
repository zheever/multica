-- Per-agent raw_exec_mode flag. When true, the agent runs as a plain
-- Claude Code process: no runtime brief (CLAUDE.md) is injected, the
-- triggering comment or issue description is used verbatim as the prompt,
-- and issue status transitions (in_progress on claim, in_review on
-- complete) are driven by server-side hooks because the agent does not
-- know the `multica` CLI. The issue acts as a kanban board for the agent
-- process — comments become session inputs, agent stdout is synthesized
-- back into issue comments via the existing CompleteTask fallback.
-- See docs/agent-raw-exec-plan.md.
ALTER TABLE agent ADD COLUMN IF NOT EXISTS raw_exec_mode boolean NOT NULL DEFAULT false;
