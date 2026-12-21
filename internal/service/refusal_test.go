package service

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/lgoyal6/codex-relay/internal/policy"
	"github.com/lgoyal6/codex-relay/internal/secrets"
	"github.com/lgoyal6/codex-relay/internal/upstream"
)

// The defect this guards: the last reading before a workspace ran dry said 10% left, every
// turn after it was refused for quota, and refusals carry no reading, so the relay kept
// sending turns to that workspace until the next poll. A refusal must hand the next turn off,
// survive a reading that still reports the old figure, and lapse once the window rolls over.
func TestQuotaRefusalHandsOffUntilTheWindowResets(t *testing.T) {
	now := time.Now().UTC()
	reset := now.Add(2 * time.Hour).Unix()

	sec := secrets.NewMemory()
	svc := connectService(t, sec)
	ctx := context.Background()

	for _, ref := range []string{"ref-1", "ref-2"} {
		if err := sec.Set(ref, secrets.Credential{AccessToken: "tok-" + ref}); err != nil {
			t.Fatal(err)
		}
	}
	mustExec(t, svc, `INSERT INTO accounts (id, chatgpt_user_id, email, plan_type, created_at)
		VALUES ('acct1','user-1','a@example.com','plus','2026-09-12T00:00:00Z'),
		       ('acct2','user-2','b@example.com','plus','2026-09-12T00:00:00Z')`)
	mustExec(t, svc, `INSERT INTO workspaces (id, account_id, chatgpt_account_id, display_name, paused, credential_ref, credential_ok, sort_order, created_at, updated_at)
		VALUES ('ws1','acct1','cg-1','Hers',0,'ref-1',1,0,'2026-09-12T00:00:00Z','2026-09-12T00:00:00Z'),
		       ('ws2','acct2','cg-2','Mine',0,'ref-2',1,1,'2026-09-12T00:00:00Z','2026-09-12T00:00:00Z')`)
	observed := now.Format(time.RFC3339Nano)
	mustExec(t, svc, fmt.Sprintf(`INSERT INTO quota_windows (workspace_id, limit_id, window_minutes, used_percent, resets_at, observed_at, source)
		VALUES ('ws1','codex',300,90,%d,'%s','response_headers'),
		       ('ws1','codex',10080,32,%d,'%s','response_headers'),
		       ('ws2','codex',10080,1,%d,'%s','usage_endpoint')`,
		reset, observed, now.Add(6*24*time.Hour).Unix(), observed, now.Add(6*24*time.Hour).Unix(), observed))
	if err := svc.Refresh(ctx); err != nil {
		t.Fatal(err)
	}

	turn := policy.Request{OwnerWorkspaceID: "ws1", ThreadID: "thread-1"}
	if d := svc.Decide(ctx, turn); d.Outcome != policy.OutcomeSelected || d.WorkspaceID != "ws1" {
		t.Fatalf("before any refusal the conversation stays on ws1 (10%% left): %+v", d)
	}

	// A burst, as when parallel turns are refused together.
	for i := 0; i < 5; i++ {
		svc.ObserveQuotaRefusal(ctx, "ws1")
	}
	d := svc.Decide(ctx, turn)
	if d.Outcome != policy.OutcomeSelected || d.WorkspaceID != "ws2" {
		t.Fatalf("after a quota refusal the next turn must leave ws1: %+v", d)
	}

	// A turn on another conversation still reports the old figure for the same window.
	// The hold must outlive it.
	lagging := time.Unix(reset, 0).UTC()
	svc.ObserveQuota(ctx, "ws1", []upstream.Snapshot{{
		LimitID: "codex",
		Primary: &upstream.Window{Minutes: 300, UsedPercent: 90, ResetsAt: &lagging},
	}})
	if d := svc.Decide(ctx, turn); d.WorkspaceID != "ws2" {
		t.Fatalf("a lagging reading must not send turns back to the refusing workspace: %+v", d)
	}

	// The window rolls over: upstream reports the next 5-hour window. ws1 is usable again.
	next := now.Add(5 * time.Hour)
	svc.ObserveQuota(ctx, "ws1", []upstream.Snapshot{{
		LimitID: "codex",
		Primary: &upstream.Window{Minutes: 300, UsedPercent: 3, ResetsAt: &next},
	}})
	if d := svc.Decide(ctx, turn); d.WorkspaceID != "ws1" {
		t.Fatalf("once the window resets the hold must lapse: %+v", d)
	}
}

// With no reading at all the evaluator has no evidence to hand off on. The refusal itself
// must still count.
func TestQuotaRefusalWithNoReadingStillHandsOff(t *testing.T) {
	svc := connectService(t, secrets.NewMemory())
	ctx := context.Background()
	mustExec(t, svc, `INSERT INTO accounts (id, chatgpt_user_id, email, plan_type, created_at)
		VALUES ('acct1','user-1','a@example.com','plus','2026-09-12T00:00:00Z'),
		       ('acct2','user-2','b@example.com','plus','2026-09-12T00:00:00Z')`)
	mustExec(t, svc, `INSERT INTO workspaces (id, account_id, chatgpt_account_id, display_name, paused, credential_ref, credential_ok, sort_order, created_at, updated_at)
		VALUES ('ws1','acct1','cg-1','Hers',0,'ref-1',1,0,'2026-09-12T00:00:00Z','2026-09-12T00:00:00Z'),
		       ('ws2','acct2','cg-2','Mine',0,'ref-2',1,1,'2026-09-12T00:00:00Z','2026-09-12T00:00:00Z')`)
	if err := svc.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	turn := policy.Request{OwnerWorkspaceID: "ws1", ThreadID: "thread-1"}
	if d := svc.Decide(ctx, turn); d.WorkspaceID != "ws1" {
		t.Fatalf("control: an owner with no reading keeps its conversation: %+v", d)
	}
	svc.ObserveQuotaRefusal(ctx, "ws1")
	if d := svc.Decide(ctx, turn); d.Outcome != policy.OutcomeSelected || d.WorkspaceID != "ws2" {
		t.Fatalf("a refusal with no stored reading must still hand off: %+v", d)
	}
}
