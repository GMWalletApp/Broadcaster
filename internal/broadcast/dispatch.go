package broadcast

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"slices"
	"time"
)

type dispatch struct {
	Endpoint
	delivery string
}

func (s *Service) prepare(ctx context.Context, t Task, token string) ([]dispatch, error) {
	var jobs []dispatch
	e := s.Store.atomic(ctx, func(tx *sql.Tx) error {
		var held bool
		if e := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM tasks WHERE id=? AND lease=? AND active=?)", t.ID, token, t.Active).Scan(&held); e != nil {
			return e
		}
		if !held {
			return lostLease
		}
		now := time.Now()
		rows, e := tx.QueryContext(ctx, "SELECT "+endpointCols+` FROM providers
            WHERE network=? AND enabled AND healthy AND checked>=?
              AND (cooldown IS NULL OR cooldown<=?) AND (probe_until IS NULL OR probe_until<=?)
            ORDER BY random()`, t.Network, now.Add(-2*time.Minute).UnixMilli(), now.UnixMilli(), now.UnixMilli())
		if e != nil {
			return e
		}
		var candidates []Endpoint
		for rows.Next() {
			p, e := s.endpoint(rows)
			if e != nil {
				rows.Close()
				return e
			}
			candidates = append(candidates, p)
		}
		if e = rows.Err(); e != nil {
			rows.Close()
			return e
		}
		rows.Close()
		// Keep the random order within each class, then pick distinct providers.
		slices.SortStableFunc(candidates, func(a, b Endpoint) int {
			if a.MEVProtected == b.MEVProtected {
				return 0
			}
			if a.MEVProtected {
				return -1
			}
			return 1
		})
		picked := map[string]bool{}
		for _, p := range candidates {
			if picked[p.Provider] {
				continue
			}
			jobs = append(jobs, dispatch{p, id()})
			picked[p.Provider] = true
			if len(jobs) == 3 {
				break
			}
		}
		round := id()
		for i := range jobs {
			j := &jobs[i]
			if j.Level > 0 {
				j.generation++
				_, e = tx.ExecContext(ctx, "UPDATE providers SET probe_until=?,generation=? WHERE id=?", now.Add(20*time.Second).UnixMilli(), j.generation, j.ID)
				if e != nil {
					return e
				}
			}
			_, e = tx.ExecContext(ctx, "INSERT INTO deliveries(id,task,hash,round,provider,endpoint,state) VALUES (?,?,?,?,?,?,'IN_FLIGHT')", j.delivery, t.ID, t.Active, round, j.Provider, j.ID)
			if e != nil {
				return e
			}
		}
		if len(jobs) > 0 {
			if _, e = tx.ExecContext(ctx, "UPDATE tasks SET state='TRACKING' WHERE id=? AND lease=?", t.ID, token); e != nil {
				return e
			}
			_, e = tx.ExecContext(ctx, "UPDATE versions SET state='BROADCASTING' WHERE task=? AND hash=? AND state<>'PENDING'", t.ID, t.Active)
		}
		return e
	})
	return jobs, e
}

type recordItem struct {
	job     dispatch
	result  sendResult
	elapsed time.Duration
}

func (s *Service) record(ctx context.Context, j dispatch, r sendResult, elapsed time.Duration) error {
	return s.recordBatch(ctx, []recordItem{{job: j, result: r, elapsed: elapsed}})
}

func (s *Service) recordBatch(ctx context.Context, items []recordItem) error {
	// One transaction records all provider deliveries for a fan-out round.
	// This avoids one immediate transaction per provider under the same task.
	if len(items) == 0 {
		return nil
	}
	err := s.Store.atomic(ctx, func(tx *sql.Tx) error {
		for _, item := range items {
			if err := s.recordTx(ctx, tx, item); err != nil {
				return err
			}
		}
		return nil
	})
	if err == nil {
		return nil
	}
	slog.Warn("record batch failed; retrying results individually", "items", len(items), "error", err)
	// A failed batched commit must not discard results from providers that
	// were already acknowledged. Retry each result in its own transaction;
	// the operations are idempotent, so the fallback is safe after a failed
	// commit or a busy timeout.
	var fallback error
	for _, item := range items {
		if e := s.Store.atomic(ctx, func(tx *sql.Tx) error {
			return s.recordTx(ctx, tx, item)
		}); e != nil {
			fallback = errors.Join(fallback, e)
		}
	}
	if fallback != nil {
		return errors.Join(err, fallback)
	}
	return nil
}

func (s *Service) recordTx(ctx context.Context, tx *sql.Tx, item recordItem) error {
	j, r, elapsed := item.job, item.result, item.elapsed
	_, e := tx.ExecContext(ctx, "UPDATE deliveries SET state=?,detail=?,latency=? WHERE id=?", r.state, r.detail, elapsed.Milliseconds(), j.delivery)
	if e != nil {
		return e
	}
	if r.state == "ACCEPTED" || r.state == "ALREADY_KNOWN" {
		if s.cfg.BroadcastNotifications != nil {
			_, err := tx.ExecContext(ctx, `INSERT INTO broadcast_events(id,event,family,network,hash,block_key,tx_hash)
                    SELECT ?, 'broadcast.accepted', t.family,t.network,d.hash,'',''
                    FROM deliveries d JOIN tasks t ON t.id=d.task WHERE d.id=?
                    ON CONFLICT(event,network,hash,block_key) DO NOTHING`, id(), j.delivery)
			if err != nil {
				return err
			}
		}
		// Make the first acknowledgement observable when this batch commits.
		// A late acknowledgement cannot undo inclusion.
		_, e = tx.ExecContext(ctx, `UPDATE versions SET state='PENDING'
               WHERE (task,hash)=(SELECT task,hash FROM deliveries WHERE id=?)
               AND state IN ('READY','QUEUED','BROADCASTING','SUBMISSION_UNKNOWN')
               AND EXISTS (SELECT 1 FROM tasks WHERE id=versions.task AND state<>'CLOSED')`, j.delivery)
		if e != nil {
			return e
		}
	}
	var failures, level int
	var generation int64
	e = tx.QueryRowContext(ctx, "SELECT failures,level,generation FROM providers WHERE id=?", j.ID).Scan(&failures, &level, &generation)
	if e != nil || generation != j.generation {
		return e
	}
	var cooldown any
	if r.endpointFailure {
		failures++
		if failures == 3 {
			level = min(level+1, 10)
			failures = 0
			cooldown = time.Now().Add(closeCircuitDelay(level)).UnixMilli()
			generation++
		}
	} else if r.state == "ACCEPTED" || r.state == "ALREADY_KNOWN" {
		failures = 0
		level = 0
	}
	_, e = tx.ExecContext(ctx, `UPDATE providers
            SET failures=?, level=?, cooldown=?, probe_until=NULL, generation=?,
                last_error=CASE WHEN ? THEN ? WHEN ? THEN '' ELSE last_error END
            WHERE id=?`, failures, level, cooldown, generation, r.endpointFailure, r.detail, r.state == "ACCEPTED" || r.state == "ALREADY_KNOWN", j.ID)
	return e
}

func (s *Service) broadcast(ctx context.Context, t *Task, token string, u update) (update, error) {
	jobs, e := s.prepare(ctx, *t, token)
	if e != nil {
		return u, e
	}
	if len(jobs) == 0 {
		if t.State == "TRACKING" {
			u.state = t.State
			u.reason = "NO_AVAILABLE_PROVIDER"
			return u, nil
		}
		u.reason = "NO_AVAILABLE_PROVIDER"
		if t.Family == Solana {
			u.state = "READY"
		} else {
			u.state = "QUEUED"
		}
		return u, nil
	}
	var active *Version
	for i := range t.Versions {
		if t.Versions[i].Hash == t.Active {
			active = &t.Versions[i]
		}
	}
	if active == nil {
		return u, errors.New("missing active transaction version")
	}
	type completed struct {
		job     dispatch
		result  sendResult
		elapsed time.Duration
	}
	ch := make(chan completed, len(jobs))
	for _, j := range jobs {
		go func(j dispatch) {
			start := time.Now()
			r := s.send(ctx, j.Endpoint, t.Family, *active)
			ch <- completed{job: j, result: r, elapsed: time.Since(start)}
		}(j)
	}
	items := make([]recordItem, 0, len(jobs))
	accepted, unknown := false, false
	rejected := ""
	refusals := make(map[string]string)
	for range jobs {
		c := <-ch
		items = append(items, recordItem{job: c.job, result: c.result, elapsed: c.elapsed})
		slog.Debug("provider delivery", "task", t.ID, "provider", c.job.Provider, "state", c.result.state, "latencyMs", c.elapsed.Milliseconds())
		switch c.result.state {
		case "ACCEPTED", "ALREADY_KNOWN":
			accepted = true
		case "UNKNOWN":
			unknown = true
		case "REJECTED":
			reason := rejectionReason(t.Family, c.result.detail)
			refusals[c.job.Provider] = reason
			if rejected == "" {
				rejected = reason
			} else if rejected != reason {
				rejected = "RPC_REJECTED"
			}
		}
	}
	recordCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	e = s.recordBatch(recordCtx, items)
	cancel()
	if e != nil {
		return u, e
	}
	switch {
	case accepted || active.State == "PENDING":
		active.State = "PENDING"
	case unknown || active.State == "SUBMISSION_UNKNOWN":
		active.State = "SUBMISSION_UNKNOWN"
	default:
		active.State = "QUEUED"
		u.reason = rejected
		u.rejected = true
		u.evidence = bodyJSON(map[string]any{"providerReasons": refusals})
	}
	u.bump = t.Family == EVM && u.rejected && rejected == "FEE_TOO_LOW"
	if u.bump {
		u.reason = "REPLACEMENT_REQUIRED"
	}
	return u, nil
}
