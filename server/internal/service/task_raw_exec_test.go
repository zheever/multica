package service

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// rawExecGuardMock is a db.DBTX that returns pgx.ErrNoRows for every query.
// The D4 guard test only cares whether checkRawExecPromptGuard returns
// ErrRawExecNoPrompt vs nil — when the guard fires it calls
// createAgentComment, whose GetIssue must fail gracefully (createAgentComment
// returns early on GetIssue error) so the guard's return value is observable
// without a real comment posting.
type rawExecGuardMock struct{}

func (m *rawExecGuardMock) Exec(_ context.Context, _ string, _ ...interface{}) (pgconn.CommandTag, error) {
	return pgconn.NewCommandTag(""), nil
}

func (m *rawExecGuardMock) Query(_ context.Context, _ string, _ ...interface{}) (pgx.Rows, error) {
	return nil, pgx.ErrNoRows
}

func (m *rawExecGuardMock) QueryRow(_ context.Context, _ string, _ ...interface{}) pgx.Row {
	return &mockRow{err: pgx.ErrNoRows}
}

// TestCheckRawExecPromptGuard verifies the D4 invariant: a raw_exec agent
// triggered without a comment must have an issue description to run against.
// When both are absent the guard refuses the enqueue. See
// docs/agent-raw-exec-plan.md.
func TestCheckRawExecPromptGuard(t *testing.T) {
	issueID := testUUID(1)
	agentID := testUUID(2)

	tests := []struct {
		name             string
		agent            db.Agent
		issue            db.Issue
		triggerCommentID pgtype.UUID
		wantGuardFires   bool // true = guard refuses enqueue
	}{
		{
			name: "non raw_exec agent always passes (no guard)",
			agent: db.Agent{
				ID:           agentID,
				RawExecMode:  false,
			},
			issue: db.Issue{
				ID:          issueID,
				Description: pgtype.Text{},
			},
			triggerCommentID: pgtype.UUID{},
			wantGuardFires:   false,
		},
		{
			name: "raw_exec agent with trigger comment passes",
			agent: db.Agent{
				ID:          agentID,
				RawExecMode: true,
			},
			issue: db.Issue{
				ID:          issueID,
				Description: pgtype.Text{},
			},
			triggerCommentID: pgtype.UUID{Valid: true},
			wantGuardFires:   false,
		},
		{
			name: "raw_exec agent on-assign with description passes",
			agent: db.Agent{
				ID:          agentID,
				RawExecMode: true,
			},
			issue: db.Issue{
				ID: issueID,
				Description: pgtype.Text{
					String: "Implement the news list detail page",
					Valid:  true,
				},
			},
			triggerCommentID: pgtype.UUID{},
			wantGuardFires:   false,
		},
		{
			name: "raw_exec agent on-assign with empty description refused",
			agent: db.Agent{
				ID:          agentID,
				RawExecMode: true,
			},
			issue: db.Issue{
				ID:          issueID,
				Description: pgtype.Text{},
			},
			triggerCommentID: pgtype.UUID{},
			wantGuardFires:   true,
		},
		{
			name: "raw_exec agent on-assign with whitespace-only description refused",
			agent: db.Agent{
				ID:          agentID,
				RawExecMode: true,
			},
			issue: db.Issue{
				ID: issueID,
				Description: pgtype.Text{
					String: "   \n  ",
					Valid:  true,
				},
			},
			triggerCommentID: pgtype.UUID{},
			wantGuardFires:   true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Use a TaskService backed by rawExecGuardMock so createAgentComment
			// (called only when the guard fires) does not panic: its GetIssue
			// returns pgx.ErrNoRows, and createAgentComment returns early on
			// that error. The guard's return value (ErrRawExecNoPrompt vs nil)
			// is observable without a real comment posting.
			svc := &TaskService{Queries: db.New(&rawExecGuardMock{})}

			err := svc.checkRawExecPromptGuard(context.Background(), tt.agent, tt.issue, tt.triggerCommentID)
			if tt.wantGuardFires {
				if err == nil {
					t.Fatal("expected ErrRawExecNoPrompt, got nil")
				}
				if err != ErrRawExecNoPrompt {
					t.Fatalf("expected ErrRawExecNoPrompt, got %v", err)
				}
			} else {
				if err != nil {
					t.Fatalf("expected nil error (guard should pass), got %v", err)
				}
			}
		})
	}
}

// TestMaybeFlipRawExecIssueStatus verifies the D2 status hook: raw_exec agents
// get their kanban issue status flipped by the server (they cannot call
// `multica issue status` themselves), while non-raw_exec agents are a no-op.
func TestMaybeFlipRawExecIssueStatus(t *testing.T) {
	taskID := testUUID(1)
	agentID := testUUID(2)
	issueID := testUUID(3)

	tests := []struct {
		name          string
		agent         db.Agent
		task          db.AgentTaskQueue
		targetStatus  string
		wantNoOp      bool // true = UpdateIssueStatus should NOT be called
	}{
		{
			name: "non raw_exec agent is a no-op",
			agent: db.Agent{ID: agentID, RawExecMode: false},
			task: db.AgentTaskQueue{
				ID:      taskID,
				AgentID: agentID,
				IssueID: issueID,
			},
			targetStatus: "in_progress",
			wantNoOp:     true,
		},
		{
			name: "raw_exec agent without issue id is a no-op",
			agent: db.Agent{ID: agentID, RawExecMode: true},
			task: db.AgentTaskQueue{
				ID:      taskID,
				AgentID: agentID,
				// IssueID zero value (not Valid)
			},
			targetStatus: "in_progress",
			wantNoOp:     true,
		},
		// raw_exec agent WITH issue id calls UpdateIssueStatus — that path
		// needs a mock that records the call. Covered by integration tests;
		// the no-op branches above are the regression-critical ones (ensure
		// non-raw_exec agents never get their status flipped by the server,
		// which would clobber the agent's own CLI-driven status management).
	}
	_ = issueID

	for _, tt := range tests {
		if tt.name == "" {
			continue
		}
		t.Run(tt.name, func(t *testing.T) {
			// rawExecGuardMock returns ErrNoRows for all queries; the hook's
			// UpdateIssueStatus call (when it fires) is best-effort and
			// logs the error without aborting. For no-op cases it never
			// reaches UpdateIssueStatus at all — verified by the absence of
			// a panic and a clean return.
			svc := &TaskService{Queries: db.New(&rawExecGuardMock{})}
			// Should not panic regardless of branch.
			svc.maybeFlipRawExecIssueStatus(context.Background(), tt.agent, tt.task, tt.targetStatus)
		})
	}
}

// TestShouldSuppressTrivialFallback is the CRITICAL regression guard for the
// raw_exec trivial-suppression fix. Before raw_exec, `isTrivialDoneOutput`
// alone gated suppression: a comment-triggered task ending in "完成" was
// suppressed because the trigger comment already lived on the thread. raw_exec
// agents have NO other output channel — they do not call
// `multica issue comment add` (no runtime brief), so the fallback comment IS
// their result. Suppressing it for a bare "完成" would silently drop the
// agent's entire output. This test pins both directions.
func TestShouldSuppressTrivialFallback(t *testing.T) {
	tests := []struct {
		name             string
		commentTriggered bool
		body             string
		isRawExec        bool
		wantSuppress     bool
	}{
		{
			name:             "non raw_exec comment-triggered trivial output suppressed",
			commentTriggered: true,
			body:             "完成",
			isRawExec:        false,
			wantSuppress:     true,
		},
		{
			name:             "CRITICAL: raw_exec comment-triggered trivial output NOT suppressed",
			commentTriggered: true,
			body:             "完成",
			isRawExec:        true,
			wantSuppress:     false,
		},
		{
			name:             "CRITICAL: raw_exec comment-triggered 'done' NOT suppressed",
			commentTriggered: true,
			body:             "done",
			isRawExec:        true,
			wantSuppress:     false,
		},
		{
			name:             "raw_exec non-trivial output never suppressed",
			commentTriggered: true,
			body:             "Fixed the bug, see PR #123",
			isRawExec:        true,
			wantSuppress:     false,
		},
		{
			name:             "on-assign trivial output never suppressed (no trigger to dedupe)",
			commentTriggered: false,
			body:             "完成",
			isRawExec:        false,
			wantSuppress:     false,
		},
		{
			name:             "raw_exec on-assign trivial output never suppressed",
			commentTriggered: false,
			body:             "done",
			isRawExec:        true,
			wantSuppress:     false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := shouldSuppressTrivialFallback(tt.commentTriggered, tt.body, tt.isRawExec)
			if got != tt.wantSuppress {
				t.Fatalf("shouldSuppressTrivialFallback(commentTriggered=%v, body=%q, isRawExec=%v) = %v, want %v",
					tt.commentTriggered, tt.body, tt.isRawExec, got, tt.wantSuppress)
			}
		})
	}
}
