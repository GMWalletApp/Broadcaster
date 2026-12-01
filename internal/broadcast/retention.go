package broadcast

import (
	"context"
	"database/sql"
	"log/slog"
	"time"
)

const (
	retentionBatchSize     = 500
	retentionBatchesPerRun = 20
)

// retention removes closed task history only after the configured age. A task
// with any undelivered outbox event is retained so a callback cannot be lost
// to local history cleanup.
func (s *Service) retention(ctx context.Context) {
	if s.cfg.RetentionHours <= 0 {
		return
	}
	s.prune(ctx)
	ticker := time.NewTicker(time.Hour)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.prune(ctx)
		}
	}
}

func (s *Service) prune(ctx context.Context) {
	cutoff := time.Now().Add(-time.Duration(s.cfg.RetentionHours) * time.Hour).UnixMilli()
	total := 0
	for i := 0; i < retentionBatchesPerRun; i++ {
		n, err := s.Store.prune(ctx, cutoff, retentionBatchSize)
		if err != nil {
			if ctx.Err() == nil {
				slog.Warn("retention failed", "error", err)
			}
			return
		}
		if n == 0 {
			break
		}
		total += n
	}
	if total > 0 {
		slog.Info("retention pruned closed tasks", "tasks", total, "retentionHours", s.cfg.RetentionHours, "cutoff", cutoff)
	}
}

// prune removes one bounded batch in a single transaction. Deliveries and
// versions are deleted before their parent task; global notification history
// is cleaned independently because it does not reference tasks.
func (s *Store) prune(ctx context.Context, cutoff int64, limit int) (int, error) {
	if limit <= 0 {
		limit = 1
	}
	if limit > 5000 {
		limit = 5000
	}
	const stale = `state='CLOSED' AND created<? AND NOT EXISTS
		(SELECT 1 FROM outbox o WHERE o.task=tasks.id AND o.sent IS NULL)`
	var deleted int
	err := s.atomic(ctx, func(tx *sql.Tx) error {
		if _, e := tx.ExecContext(ctx, "DELETE FROM outbox WHERE sent IS NOT NULL AND sent<?", cutoff); e != nil {
			return e
		}
		if _, e := tx.ExecContext(ctx, "DELETE FROM broadcast_events WHERE sent IS NOT NULL AND sent<?", cutoff); e != nil {
			return e
		}
		for _, statement := range []string{
			"DELETE FROM deliveries WHERE task IN (SELECT id FROM tasks WHERE " + stale + " LIMIT ?)",
			"DELETE FROM versions WHERE task IN (SELECT id FROM tasks WHERE " + stale + " LIMIT ?)",
			"DELETE FROM solana_origins WHERE task IN (SELECT id FROM tasks WHERE " + stale + " LIMIT ?)",
			"DELETE FROM force_audit WHERE task IN (SELECT id FROM tasks WHERE " + stale + " LIMIT ?)",
			"DELETE FROM outbox WHERE task IN (SELECT id FROM tasks WHERE " + stale + " LIMIT ?)",
		} {
			if _, e := tx.ExecContext(ctx, statement, cutoff, limit); e != nil {
				return e
			}
		}
		result, e := tx.ExecContext(ctx, "DELETE FROM tasks WHERE id IN (SELECT id FROM tasks WHERE "+stale+" LIMIT ?)", cutoff, limit)
		if e != nil {
			return e
		}
		deleted = int(affected(result))
		return nil
	})
	return deleted, err
}
