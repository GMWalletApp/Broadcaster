package broadcast

import (
	"context"
	"database/sql"
	"log/slog"
	"strings"
	"time"
)

const (
	retentionBatchSize     = 500
	retentionBatchesPerRun = 20
)

// retention removes closed task history only after the configured age. A task
// with any undelivered outbox event for a webhook-configured client is retained
// so a callback cannot be lost to local history cleanup.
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
	var webhookOwners []string
	for _, c := range s.cfg.Clients {
		if c.Webhook != "" {
			webhookOwners = append(webhookOwners, c.Name)
		}
	}
	total := 0
	for i := 0; i < retentionBatchesPerRun; i++ {
		n, err := s.Store.prune(ctx, cutoff, retentionBatchSize, webhookOwners...)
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
func (s *Store) prune(ctx context.Context, cutoff int64, limit int, webhookOwners ...string) (int, error) {
	if limit <= 0 {
		limit = 1
	}
	if limit > 5000 {
		limit = 5000
	}
	query := "SELECT id FROM tasks WHERE state='CLOSED' AND coalesce(closed_at,created)<?"
	args := make([]any, 0, len(webhookOwners)+2)
	args = append(args, cutoff)
	if len(webhookOwners) > 0 {
		query += " AND NOT (owner_id IN (" + placeholders(len(webhookOwners)) + ") AND EXISTS (SELECT 1 FROM outbox o WHERE o.task=tasks.id AND o.sent IS NULL))"
		for _, owner := range webhookOwners {
			args = append(args, owner)
		}
	}
	query += " ORDER BY coalesce(closed_at,created), id LIMIT ?"
	args = append(args, limit)

	var deleted int
	err := s.atomic(ctx, func(tx *sql.Tx) error {
		if _, e := tx.ExecContext(ctx, "DELETE FROM outbox WHERE sent IS NOT NULL AND sent<?", cutoff); e != nil {
			return e
		}
		if _, e := tx.ExecContext(ctx, "DELETE FROM broadcast_events WHERE sent IS NOT NULL AND sent<?", cutoff); e != nil {
			return e
		}
		rows, e := tx.QueryContext(ctx, query, args...)
		if e != nil {
			return e
		}
		ids := make([]any, 0, limit)
		for rows.Next() {
			var taskID string
			if e = rows.Scan(&taskID); e != nil {
				rows.Close()
				return e
			}
			ids = append(ids, taskID)
		}
		if e = rows.Err(); e != nil {
			rows.Close()
			return e
		}
		rows.Close()
		if len(ids) == 0 {
			return nil
		}
		inClause := placeholders(len(ids))
		for _, statement := range []string{
			"DELETE FROM deliveries WHERE task IN (" + inClause + ")",
			"DELETE FROM versions WHERE task IN (" + inClause + ")",
			"DELETE FROM solana_origins WHERE task IN (" + inClause + ")",
			"DELETE FROM force_audit WHERE task IN (" + inClause + ")",
			"DELETE FROM outbox WHERE task IN (" + inClause + ")",
		} {
			if _, e := tx.ExecContext(ctx, statement, ids...); e != nil {
				return e
			}
		}
		result, e := tx.ExecContext(ctx, "DELETE FROM tasks WHERE id IN ("+inClause+")", ids...)
		if e != nil {
			return e
		}
		deleted = int(affected(result))
		return nil
	})
	return deleted, err
}

func placeholders(n int) string {
	if n <= 0 {
		return ""
	}
	return strings.TrimSuffix(strings.Repeat("?,", n), ",")
}
