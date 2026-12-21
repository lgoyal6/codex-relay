// Package service wires storage, policy, credentials and the proxy into one local process.
package service

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log/slog"
	"sort"
	"strconv"
	"sync"
	"time"

	"github.com/lgoyal6/codex-relay/internal/clock"
	"github.com/lgoyal6/codex-relay/internal/policy"
	"github.com/lgoyal6/codex-relay/internal/proxy"
	"github.com/lgoyal6/codex-relay/internal/routing"
	"github.com/lgoyal6/codex-relay/internal/secrets"
	"github.com/lgoyal6/codex-relay/internal/store"
	"github.com/lgoyal6/codex-relay/internal/upstream"
)

// historyLimit bounds the activity table. Retention is bounded by design; unbounded local
// history is a liability, not a feature.
const historyLimit = 2000

type Service struct {
	DB       *store.DB
	Registry *routing.Registry
	Creds    *CredentialManager
	Secrets  secrets.Store
	Clock    clock.Clock
	Log      *slog.Logger

	// UpstreamBase is the ChatGPT backend root used by background polling. Empty disables
	// polling, which is what tests and offline runs want.
	UpstreamBase string

	// audit serializes best-effort history writes off the turn path. A full queue drops
	// rows rather than slowing a stream: history is optional, routing is not.
	proxyCache proxyCache

	// refusals holds workspaces upstream refused for quota; see ObserveQuotaRefusal.
	refusalMu sync.Mutex
	refusals  map[string]quotaRefusal

	audit     chan proxy.Record
	once      sync.Once
	closeOnce sync.Once
	stop      chan struct{}
}

func New(db *store.DB, reg *routing.Registry, creds *CredentialManager, sec secrets.Store, clk clock.Clock, log *slog.Logger) *Service {
	return &Service{
		DB: db, Registry: reg, Creds: creds, Secrets: sec, Clock: clk, Log: log,
		audit: make(chan proxy.Record, 256),
		stop:  make(chan struct{}),
	}
}

// Start launches the background audit writer.
func (s *Service) Start() {
	s.once.Do(func() {
		go func() {
			for {
				select {
				case rec := <-s.audit:
					if err := s.writeDecision(rec); err != nil {
						s.Log.Warn("could not record activity", "error", err)
					}
				case <-s.stop:
					return
				}
			}
		}()
	})
}

// Close stops the audit writer, draining whatever is already queued first.
//
// Without the drain, decisions recorded in the last moments before shutdown were lost: the
// writer selects on the queue and the stop signal, and stop could win. The effect was that
// the final turns of every session were missing from Activity after a restart, which reads
// as history being unreliable rather than as a shutdown race.
//
// Bounded, because shutdown must not hang on a database that has stopped answering.
func (s *Service) Close() {
	s.closeOnce.Do(s.drainAndStop)
}

// drainAndStop runs exactly once, because closing an already-closed channel panics and Close
// is reachable from both a defer and an explicit shutdown path.
func (s *Service) drainAndStop() {
	deadline := time.After(2 * time.Second)
	for {
		select {
		case rec := <-s.audit:
			if err := s.writeDecision(rec); err != nil {
				s.Log.Warn("could not record activity during shutdown", "error", err)
			}
		case <-deadline:
			close(s.stop)
			return
		default:
			close(s.stop)
			return
		}
	}
}

// --- proxy.Selector ---

func (s *Service) Decide(_ context.Context, req policy.Request) policy.Decision {
	return s.Registry.Evaluate(req)
}

func (s *Service) OwnerOf(ctx context.Context, threadID string) (string, bool, error) {
	return s.DB.OwnerOf(ctx, threadID)
}

func (s *Service) Claim(ctx context.Context, threadID, workspaceID string) error {
	_, err := s.DB.ClaimThread(ctx, threadID, workspaceID, s.Clock.Now())
	return err
}

// Reassign re-points a conversation at a different workspace after a handoff decision.
//
// Only the handoff path calls this. Everything else goes through Claim, which still refuses
// to move a conversation, so an accidental re-bind remains impossible.
func (s *Service) Reassign(ctx context.Context, threadID, workspaceID string) error {
	from, err := s.DB.ReassignThread(ctx, threadID, workspaceID, s.Clock.Now())
	if err != nil {
		return err
	}
	s.Log.Info("conversation handed off", "thread", threadID, "from", from, "to", workspaceID)
	return nil
}

// Identity resolves a workspace into a usable credential.
func (s *Service) Identity(ctx context.Context, workspaceID string) (proxy.Identity, error) {
	var ref, chatgptAccountID string
	err := s.DB.SQL().QueryRowContext(ctx,
		`SELECT credential_ref, chatgpt_account_id FROM workspaces WHERE id = ?`, workspaceID).
		Scan(&ref, &chatgptAccountID)
	if err != nil {
		return proxy.Identity{}, fmt.Errorf("workspace %s is not connected", workspaceID)
	}
	cred, err := s.Creds.Access(ctx, ref)
	if err != nil {
		s.markCredential(ctx, workspaceID, false, friendlyCredentialError(err))
		return proxy.Identity{}, err
	}
	s.markCredential(ctx, workspaceID, true, "")
	return proxy.Identity{
		WorkspaceID:      workspaceID,
		ChatGPTAccountID: chatgptAccountID,
		AccessToken:      cred.AccessToken,
	}, nil
}

func friendlyCredentialError(err error) string {
	return "This workspace needs to be reconnected: " + err.Error()
}

// markCredential records whether a workspace's credential is usable.
//
// It is called on every turn, from the path between the upstream response and the first byte
// sent to the client, so it must do nothing when nothing changed. Writing and republishing
// the routing snapshot on every turn was measurable and pointless: the value is the same
// every time until a credential actually breaks.
func (s *Service) markCredential(ctx context.Context, workspaceID string, ok bool, note string) {
	v := 0
	if ok {
		v = 1
	}
	var curOK int
	var curNote string
	if err := s.DB.SQL().QueryRowContext(ctx,
		`SELECT credential_ok, credential_note FROM workspaces WHERE id = ?`, workspaceID).
		Scan(&curOK, &curNote); err == nil && curOK == v && curNote == note {
		return // unchanged; no write, no republish
	}
	if _, err := s.DB.SQL().ExecContext(ctx,
		`UPDATE workspaces SET credential_ok = ?, credential_note = ?, updated_at = ? WHERE id = ?`,
		v, note, s.Clock.Now().Format(time.RFC3339Nano), workspaceID); err != nil {
		s.Log.Warn("could not record credential state", "error", err)
		return
	}
	go func() {
		if err := s.Refresh(context.Background()); err != nil {
			s.Log.Warn("could not refresh routing snapshot", "error", err)
		}
	}()
}

// ObserveQuota records rate-limit evidence from a real response and republishes the snapshot
// so a time or quota change is reflected without waiting for a poll.
func (s *Service) ObserveQuota(ctx context.Context, workspaceID string, snaps []upstream.Snapshot) {
	s.observeQuota(ctx, workspaceID, snaps, "response_headers")
}

// observeQuota is the shared write path. The source is recorded so the dashboard can say
// whether a reading came from a real turn or from a usage poll, which are not equally
// authoritative: a turn reports what the request actually cost, a poll reports a total.
func (s *Service) observeQuota(ctx context.Context, workspaceID string, snaps []upstream.Snapshot, source string) {
	now := s.Clock.Now()
snapshots:
	for _, snap := range snaps {
		if snap.Credits != nil {
			has := snap.Credits.HasCredits || snap.Credits.Unlimited
			if _, err := s.DB.SQL().ExecContext(ctx,
				`UPDATE workspaces SET has_credits = ?, credits_balance = ? WHERE id = ?`,
				boolInt(has), snap.Credits.Balance, workspaceID); err != nil {
				s.Log.Warn("could not store credits reading", "error", err)
			}
		}
		windows := []*upstream.Window{snap.Primary, snap.Secondary}
		var primary, secondary int64
		if snap.Primary != nil {
			primary = snap.Primary.Minutes
		}
		if snap.Secondary != nil {
			secondary = snap.Secondary.Minutes
		}
		if primary <= 0 && secondary <= 0 {
			continue
		}
		tx, err := s.DB.SQL().BeginTx(ctx, nil)
		if err != nil {
			s.Log.Warn("could not begin quota update", "error", err)
			continue
		}
		// A successful usage poll reports the complete current set. Response headers
		// can report only one window, so they must not clear other known limits.
		if source == "usage_endpoint" && snap.LimitID == "codex" {
			if _, err := tx.ExecContext(ctx, `DELETE FROM quota_windows
				WHERE workspace_id = ? AND window_minutes NOT IN (?, ?)`, workspaceID, primary, secondary); err != nil {
				_ = tx.Rollback()
				s.Log.Warn("could not remove obsolete quota windows", "error", err)
				continue
			}
		}
		for _, w := range windows {
			if w == nil || w.Minutes <= 0 {
				continue
			}
			var resets any
			if w.ResetsAt != nil {
				resets = w.ResetsAt.Unix()
			}
			// One row per window, whatever the limit family is called.
			//
			// The family name is plan-specific: a prolite account reports "codex_bengalfox"
			// in its response headers where the usage endpoint says "codex". The DB keys on
			// (workspace, limit_id, minutes) but the evaluator keys on minutes alone, so two
			// names for one real limit became two rows that collapsed unpredictably into one
			// reading. The name is informational; the duration is the identity.
			if _, err := tx.ExecContext(ctx, `
				DELETE FROM quota_windows
				WHERE workspace_id = ? AND window_minutes = ? AND limit_id <> ?`,
				workspaceID, w.Minutes, snap.LimitID); err != nil {
				_ = tx.Rollback()
				s.Log.Warn("could not clear superseded quota rows", "error", err)
				continue snapshots
			}
			_, err := tx.ExecContext(ctx, `
				INSERT INTO quota_windows (workspace_id, limit_id, window_minutes, used_percent, resets_at, observed_at, source)
				VALUES (?, ?, ?, ?, ?, ?, ?)
				ON CONFLICT(workspace_id, limit_id, window_minutes) DO UPDATE SET
					used_percent = excluded.used_percent,
					resets_at = excluded.resets_at,
					observed_at = excluded.observed_at,
					source = excluded.source`,
				workspaceID, snap.LimitID, w.Minutes, w.UsedPercent, resets, now.Format(time.RFC3339Nano), source)
			if err != nil {
				_ = tx.Rollback()
				s.Log.Warn("could not store quota reading", "error", err)
				continue snapshots
			}
		}
		if err := tx.Commit(); err != nil {
			s.Log.Warn("could not commit quota reading", "error", err)
		}
	}
	if err := s.Refresh(ctx); err != nil {
		s.Log.Warn("could not refresh routing snapshot", "error", err)
	}
}

// ObserveModels records the model catalog one workspace reported.
//
// The set is REPLACED, not merged: a model that has disappeared from a workspace's catalog
// has genuinely stopped being eligible there, and keeping a stale entry would let the
// evaluator admit a request the workspace can no longer serve. An empty list is ignored, so
// a failed or unparsable catalog read leaves eligibility unknown rather than empty.
func (s *Service) ObserveModels(ctx context.Context, workspaceID string, slugs []string) {
	if len(slugs) == 0 {
		return
	}
	now := s.Clock.Now().Format(time.RFC3339Nano)
	tx, err := s.DB.SQL().BeginTx(ctx, nil)
	if err != nil {
		s.Log.Warn("could not record model eligibility", "error", err)
		return
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx, `DELETE FROM model_eligibility WHERE workspace_id = ?`, workspaceID); err != nil {
		s.Log.Warn("could not clear model eligibility", "error", err)
		return
	}
	for _, slug := range slugs {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO model_eligibility (workspace_id, model_slug, observed_at) VALUES (?,?,?)`,
			workspaceID, slug, now); err != nil {
			s.Log.Warn("could not record model eligibility", "error", err)
			return
		}
	}
	if err := tx.Commit(); err != nil {
		s.Log.Warn("could not record model eligibility", "error", err)
		return
	}
	if err := s.Refresh(ctx); err != nil {
		s.Log.Warn("could not refresh routing snapshot", "error", err)
	}
}

// RecordDecision enqueues an activity row. It never blocks the turn.
func (s *Service) RecordDecision(rec proxy.Record) {
	rec.QuotaSnapshot = s.quotaSnapshot(rec.Decision.WorkspaceID)
	select {
	case s.audit <- rec:
	default:
		// The queue is full. Dropping an audit row is the correct trade: streamed output
		// must not wait on history.
		s.Log.Warn("activity queue full; dropped one row")
	}
}

func (s *Service) quotaSnapshot(workspaceID string) *proxy.QuotaSnapshot {
	if workspaceID == "" {
		return nil
	}
	now := s.Clock.Now()
	st := s.Registry.Current()
	ws := st.Workspaces[workspaceID]
	if ws == nil {
		return nil
	}
	minutes := make([]int64, 0, len(ws.Windows))
	for m := range ws.Windows {
		minutes = append(minutes, m)
	}
	sort.Slice(minutes, func(i, j int) bool { return minutes[i] < minutes[j] })
	snap := &proxy.QuotaSnapshot{
		CapturedAt: now, WorkspaceID: workspaceID, Windows: []proxy.QuotaWindowSnapshot{},
	}
	for _, m := range minutes {
		window, evidence := st.EvidenceFor(ws, m, now)
		if evidence == policy.EvidenceMissing {
			continue
		}
		snap.Windows = append(snap.Windows, proxy.QuotaWindowSnapshot{
			Minutes: m, Label: policy.HumanWindow(m), RemainingPercent: window.RemainingPercent(),
			ResetsAt: window.ResetsAt, ObservedAt: window.ObservedAt, Evidence: evidence,
		})
	}
	return snap
}

func (s *Service) writeDecision(rec proxy.Record) error {
	detail, err := json.Marshal(struct {
		Notes      []policy.Note      `json:"notes"`
		Candidates []policy.Candidate `json:"candidates"`
		Unknown    bool               `json:"unknown_evidence"`
	}{rec.Decision.Notes, rec.Decision.Candidates, rec.Decision.UnknownEvidence})
	if err != nil {
		return err
	}
	var inTok, cachedTok, outTok, totTok any
	if u := rec.Usage; u != nil {
		inTok, cachedTok, outTok, totTok = u.InputTokens, u.CachedInputTokens, u.OutputTokens, u.TotalTokens
	}
	var quotaJSON any
	if rec.QuotaSnapshot != nil {
		raw, err := json.Marshal(rec.QuotaSnapshot)
		if err != nil {
			return err
		}
		quotaJSON = string(raw)
	}
	_, err = s.DB.SQL().Exec(`
		INSERT INTO decisions (at, thread_id, model, outcome, workspace_id, primary_reason, summary,
			detail_json, state_version, attempt, status_code, first_token_ms, total_ms, error_class,
			input_tokens, cached_input_tokens, output_tokens, total_tokens,
			error_message, failure_phase, upstream_status, transport, upstream_ms, api_key_id,
			quota_snapshot_json, request_kind)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		rec.At.Format(time.RFC3339Nano), nullIfEmpty(rec.ThreadID), nullIfEmpty(rec.Model),
		string(rec.Decision.Outcome), nullIfEmpty(rec.Decision.WorkspaceID),
		string(rec.Decision.Primary), rec.Decision.Summary, string(detail),
		rec.Decision.StateVersion, rec.Attempt, nullIfZero(rec.StatusCode),
		nullIfUnmeasured(rec.FirstTokenMS), nullIfUnmeasured(rec.TotalMS), rec.ErrorClass,
		inTok, cachedTok, outTok, totTok,
		nullIfEmpty(rec.ErrorMessage), nullIfEmpty(rec.FailurePhase),
		nullIfZero(rec.UpstreamStatus), nullIfEmpty(rec.Transport),
		nullIfUnmeasured(rec.UpstreamMS), nullIfEmpty(rec.APIKeyID), quotaJSON, requestKind(rec.RequestKind))
	if err != nil {
		return err
	}
	// Fold into the hourly rollup BEFORE pruning. The raw row below is about to become
	// eligible for deletion, and the aggregate is the only thing that will outlive it.
	delta := store.RollupDelta{
		At:          rec.At,
		WorkspaceID: rec.Decision.WorkspaceID,
		APIKeyID:    rec.APIKeyID,
		Served:      rec.Decision.Outcome == policy.OutcomeSelected,
		Blocked:     rec.Decision.Outcome == policy.OutcomeBlocked,
		Errored:     rec.ErrorClass != "" && rec.ErrorClass != "client_cancelled",
	}
	if u := rec.Usage; u != nil {
		delta.InputTokens, delta.CachedTokens = u.InputTokens, u.CachedInputTokens
		delta.OutputTokens, delta.TotalTokens = u.OutputTokens, u.TotalTokens
	}
	if err := s.DB.AddRollup(context.Background(), delta); err != nil {
		s.Log.Warn("could not fold a turn into the usage rollup", "error", err)
	}

	_, err = s.DB.SQL().Exec(
		`DELETE FROM decisions WHERE id NOT IN (SELECT id FROM decisions ORDER BY id DESC LIMIT ?)`, historyLimit)
	return err
}

func requestKind(kind string) string {
	if kind == "subagent" {
		return kind
	}
	return "parent"
}

// DefaultHandoffBelowPercent is the quota floor at which an owner-bound conversation moves
// to another workspace rather than failing its next turn. Set the setting to 0 to disable.
const DefaultHandoffBelowPercent = 2.0

// Refresh rebuilds the routing snapshot from the database and publishes it atomically.
func (s *Service) Refresh(ctx context.Context) error {
	st := &policy.State{
		Workspaces: map[string]*policy.WorkspaceState{},
		StaleAfter: 10 * time.Minute,
	}

	rows, err := s.DB.SQL().QueryContext(ctx, `
		SELECT w.id, w.display_name, w.account_id, w.paused, w.credential_ok, w.credential_note,
		       w.handoff_floor_percent, w.has_credits, w.credits_balance
		FROM workspaces w ORDER BY w.sort_order, w.id`)
	if err != nil {
		return err
	}
	for rows.Next() {
		var id, name, account, note string
		var paused, credOK int
		var floor sql.NullFloat64
		var hasCredits int
		var balance string
		if err := rows.Scan(&id, &name, &account, &paused, &credOK, &note, &floor, &hasCredits, &balance); err != nil {
			rows.Close()
			return err
		}
		st.Workspaces[id] = &policy.WorkspaceState{
			ID: id, Name: name, AccountID: account,
			Paused: paused == 1, CredentialOK: credOK == 1, CredentialNote: note,
			HasCredits: hasCredits == 1, CreditsBalance: balance,
			Windows: map[int64]policy.Window{},
		}
		if floor.Valid {
			f := floor.Float64
			st.Workspaces[id].HandoffFloorPercent = &f
		}
		st.Order = append(st.Order, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}

	qr, err := s.DB.SQL().QueryContext(ctx,
		`SELECT workspace_id, window_minutes, used_percent, resets_at, observed_at FROM quota_windows WHERE limit_id = 'codex'`)
	if err != nil {
		return err
	}
	for qr.Next() {
		var ws string
		var minutes int64
		var used float64
		var resets sql.NullInt64
		var observed string
		if err := qr.Scan(&ws, &minutes, &used, &resets, &observed); err != nil {
			qr.Close()
			return err
		}
		w := policy.Window{Minutes: minutes, UsedPercent: used}
		w.ObservedAt, _ = time.Parse(time.RFC3339Nano, observed)
		if resets.Valid {
			t := time.Unix(resets.Int64, 0).UTC()
			w.ResetsAt = &t
		}
		if target := st.Workspaces[ws]; target != nil {
			target.Windows[minutes] = w
		}
	}
	qr.Close()

	mr, err := s.DB.SQL().QueryContext(ctx, `SELECT workspace_id, model_slug, observed_at FROM model_eligibility`)
	if err != nil {
		return err
	}
	for mr.Next() {
		var ws, slug, observed string
		if err := mr.Scan(&ws, &slug, &observed); err != nil {
			mr.Close()
			return err
		}
		if target := st.Workspaces[ws]; target != nil {
			if target.EligibleModels == nil {
				target.EligibleModels = map[string]bool{}
			}
			target.EligibleModels[slug] = true
			if t, err := time.Parse(time.RFC3339Nano, observed); err == nil {
				target.ModelsObservedAt = &t
			}
		}
	}
	mr.Close()

	st.Rules, err = s.LoadRules(ctx)
	if err != nil {
		return err
	}
	st.DefaultWorkspaceID, _ = s.GetSetting(ctx, "default_workspace_id")
	st.HandoffBelowPercent = DefaultHandoffBelowPercent
	if v, _ := s.GetSetting(ctx, "handoff_below_percent"); v != "" {
		if f, err := strconv.ParseFloat(v, 64); err == nil && f >= 0 {
			st.HandoffBelowPercent = f
		}
	}
	st.ActiveProfile, err = s.ActiveRoutingProfile(ctx)
	if err != nil {
		return err
	}
	if st.ActiveProfile != nil {
		if st.ActiveProfile.DefaultWorkspaceID != "" {
			st.DefaultWorkspaceID = st.ActiveProfile.DefaultWorkspaceID
		}
		st.HandoffBelowPercent = st.ActiveProfile.HandoffBelowPercent
	}
	s.applyRefusals(st, s.Clock.Now())

	s.Registry.Publish(st)
	return nil
}

func nullIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}
func nullIfZero(i int) any {
	if i == 0 {
		return nil
	}
	return i
}

// nullIfUnmeasured stores NULL only for a value that was never measured, which callers
// signal with a negative number. A measured zero is a real reading and is stored as zero.
func nullIfUnmeasured(i int64) any {
	if i < 0 {
		return nil
	}
	return i
}

var _ proxy.Selector = (*Service)(nil)

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
