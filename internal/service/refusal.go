package service

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/lgoyal6/codex-relay/internal/policy"
)

// Quota readings only arrive on turns that succeed and on the usage poll. A refused turn
// carries no reading, so once a workspace runs dry its last reading (say 10% left) stands
// until the next poll, up to UsagePollInterval later. A busy pool spends 10% in a minute or
// two, so every turn in that gap was sent back to a workspace that refuses all of them.
//
// The refusal itself is the authoritative signal, and it arrives at exactly the right
// moment. These values govern how it is used.
const (
	// refusalHoldFallback is how long a refused workspace is held spent when the window
	// that refused has no known reset time.
	refusalHoldFallback = 10 * time.Minute
	// defaultRefusalWindowMinutes is the window held when the workspace has no reading at
	// all: without some window the evaluator has no evidence and would not hand off.
	defaultRefusalWindowMinutes = 300
)

// quotaRefusal holds one workspace spent after upstream refused a turn there for quota.
type quotaRefusal struct {
	// minutes is the window held at 100% used: the one closest to empty when refused.
	minutes int64
	// until is when the hold lapses: that window's reset, or the fallback.
	until time.Time
	// anchored is true when until is the window's real reset. Only then does a reading of a
	// later window prove the refusal is over, because the fallback has no reset to compare.
	anchored bool
}

// ObserveQuotaRefusal records that upstream refused a turn on workspaceID for quota.
//
// The workspace is held spent in the routing snapshot until the window that refused resets,
// so the next turn hands off instead of being sent back to a workspace that is refusing.
//
// The hold is kept in memory and laid over the stored readings, not written into them,
// because both the poll and later turn headers overwrite stored readings: a lagging upstream
// figure would otherwise erase the refusal within seconds.
func (s *Service) ObserveQuotaRefusal(ctx context.Context, workspaceID string) {
	now := s.Clock.Now()
	minutes, resets, err := s.refusedWindow(ctx, workspaceID)
	if err != nil {
		s.Log.Warn("could not read quota for a refused workspace", "workspace", workspaceID, "error", err)
	}

	hold := quotaRefusal{minutes: minutes, until: now.Add(refusalHoldFallback)}
	if resets != nil && resets.After(now) {
		hold.until, hold.anchored = *resets, true
	}

	s.refusalMu.Lock()
	if s.refusals == nil {
		s.refusals = map[string]quotaRefusal{}
	}
	_, held := s.refusals[workspaceID]
	s.refusals[workspaceID] = hold
	s.refusalMu.Unlock()

	if !held {
		s.Log.Info("upstream refused a workspace for quota; holding it spent",
			"workspace", workspaceID, "window_minutes", hold.minutes, "until", hold.until)
	}
	if err := s.Refresh(ctx); err != nil {
		s.Log.Warn("could not refresh routing snapshot", "error", err)
	}
}

// refusedWindow picks the stored window closest to empty: the one that refused the turn.
func (s *Service) refusedWindow(ctx context.Context, workspaceID string) (int64, *time.Time, error) {
	var minutes int64
	var resets sql.NullInt64
	err := s.DB.SQL().QueryRowContext(ctx, `
		SELECT window_minutes, resets_at FROM quota_windows
		WHERE workspace_id = ? AND limit_id = 'codex'
		ORDER BY used_percent DESC, window_minutes ASC LIMIT 1`, workspaceID).Scan(&minutes, &resets)
	if errors.Is(err, sql.ErrNoRows) {
		return defaultRefusalWindowMinutes, nil, nil
	}
	if err != nil {
		return defaultRefusalWindowMinutes, nil, err
	}
	if !resets.Valid {
		return minutes, nil, nil
	}
	t := time.Unix(resets.Int64, 0).UTC()
	return minutes, &t, nil
}

// applyRefusals lays every live hold over a snapshot being built, and drops lapsed ones.
//
// A hold ends when its window resets, or as soon as a reading shows that window has
// already rolled over to a later reset, which is upstream saying the quota is back.
func (s *Service) applyRefusals(st *policy.State, now time.Time) {
	s.refusalMu.Lock()
	defer s.refusalMu.Unlock()
	for id, hold := range s.refusals {
		if !now.Before(hold.until) {
			delete(s.refusals, id)
			continue
		}
		ws := st.Workspaces[id]
		if ws == nil {
			continue
		}
		w, known := ws.Windows[hold.minutes]
		if known && hold.anchored && w.ResetsAt != nil && w.ResetsAt.After(hold.until.Add(time.Minute)) {
			delete(s.refusals, id)
			continue
		}
		w.Minutes = hold.minutes
		if w.UsedPercent < 100 {
			w.UsedPercent = 100
		}
		if w.ResetsAt == nil {
			until := hold.until
			w.ResetsAt = &until
		}
		if w.ObservedAt.Before(now) {
			w.ObservedAt = now
		}
		ws.Windows[hold.minutes] = w
	}
}
