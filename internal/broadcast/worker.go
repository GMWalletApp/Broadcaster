package broadcast

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"sync"
	"time"
)

const leaseDuration = 2 * time.Minute

var lostLease = errors.New("task lease was superseded")

const claimBatchSize = 4

// taskBudget leaves a margin before the 2-minute lease so a task cannot
// outlive the claim while another worker is able to take it.
const taskBudget = leaseDuration - 20*time.Second

// claimBatch reserves up to limit due tasks in one immediate transaction.
// A single lease token is safe because finish fences on both task id and token;
// the batch keeps all rows at the same lease deadline and cuts the number of
// empty/single-row claim transactions under load.
func (s *Service) claimBatch(ctx context.Context, limit int) ([]Task, string, error) {
	if limit <= 0 {
		limit = 1
	}
	if limit > 32 {
		limit = 32
	}
	due, e := s.Store.hasDueTask(ctx)
	if e != nil {
		return nil, "", e
	}
	if !due {
		return nil, "", notFound
	}
	token := id()
	leaseUntil := time.Now().Add(leaseDuration).UnixMilli()
	var tasks []Task
	err := s.Store.atomic(ctx, func(tx *sql.Tx) error {
		now := time.Now().UnixMilli()
		rows, e := tx.QueryContext(ctx, "SELECT "+taskColumns+" FROM tasks WHERE state<>'CLOSED' AND due<=? AND (lease_until IS NULL OR lease_until<=?) ORDER BY due,length(nonce),nonce,created LIMIT ?", now, now, limit)
		if e != nil {
			return e
		}
		for rows.Next() {
			t, e := scanTask(rows)
			if e != nil {
				rows.Close()
				return e
			}
			tasks = append(tasks, t)
		}
		if e = rows.Err(); e != nil {
			rows.Close()
			return e
		}
		rows.Close()
		if len(tasks) == 0 {
			return notFound
		}
		for i := range tasks {
			t := &tasks[i]
			if _, e = tx.ExecContext(ctx, "UPDATE tasks SET lease=?,lease_until=? WHERE id=?", token, leaseUntil, t.ID); e != nil {
				return e
			}
			// Leftover calls are ambiguous after a process dies. Never infer rejection.
			if _, e = tx.ExecContext(ctx, "UPDATE deliveries SET state='UNKNOWN',detail='interrupted broadcast' WHERE task=? AND state='IN_FLIGHT'", t.ID); e != nil {
				return e
			}
			if _, e = tx.ExecContext(ctx, "UPDATE versions SET state='SUBMISSION_UNKNOWN' WHERE task=? AND state='BROADCASTING'", t.ID); e != nil {
				return e
			}
			t.Versions, e = versions(ctx, tx, t.ID)
			if e != nil {
				return e
			}
		}
		return nil
	})
	if err == nil {
		slog.Debug("claimed due tasks", "count", len(tasks), "limit", limit)
	}
	return tasks, token, err
}

func (s *Service) claim(ctx context.Context) (Task, string, error) {
	tasks, token, err := s.claimBatch(ctx, 1)
	if err != nil {
		return Task{}, "", err
	}
	return tasks[0], token, nil
}

// Recovered tasks can predate today's intake checks. Only immutable signed
// bytes can prove a permanent local rejection. RPC refusals are observations.
func validateScheduledEVM(t *Task, next update) update {
	var activeInvalid bool
	allInvalid := true
	for i := range t.Versions {
		v := &t.Versions[i]
		_, _, err := decodeEVM(v.Raw)
		if err == nil {
			allInvalid = false
			continue
		}
		v.State = "REJECTED"
		if v.Hash == t.Active {
			activeInvalid = true
		}
	}
	if allInvalid && len(t.Versions) > 0 {
		return update{state: "CLOSED", outcome: "REJECTED", reason: "INVALID_SIGNED_TRANSACTION"}
	}
	if activeInvalid {
		return update{state: "TRACKING", reason: "REPLACEMENT_REQUIRED", bump: true}
	}
	return next
}

func (s *Service) process(ctx context.Context, t *Task, token string) error {
	ps, e := s.endpoints(ctx, t.Network, true)
	if e != nil {
		return e
	}
	// Keep time for a durable transition even if archival reads time out.
	observation, cancel := context.WithTimeout(ctx, 45*time.Second)
	u := s.observe(observation, t, ps)
	// After observing inclusion, require positive fork evidence before resuming sends or reporting expiry.
	if t.State == "CONFIRMING" && !u.hasChainResult() {
		if t.Family == EVM && (u.send || u.state == "QUEUED") && s.evmInclusionOrphaned(observation, ps, t.Evidence) {
			u = update{state: "TRACKING", reason: "INCLUSION_REORGED"}
		} else if t.Family == Solana {
			u = reconcileSolanaConfirmation(t, u)
		} else {
			u = update{state: t.State, reason: t.Reason, winner: t.Winner, execution: t.Execution, evidence: t.Evidence}
		}
	}
	cancel()
	if t.Family != Solana && u.state != "CONFIRMING" && u.state != "CLOSED" && time.Since(t.Created) > time.Duration(s.cfg.TrackingHours)*time.Hour {
		u = update{state: "CLOSED", outcome: "EXPIRED", reason: "TRACKING_DEADLINE", evidence: bodyJSON(map[string]any{"lastState": u.state, "lastReason": u.reason, "lastEvidence": u.evidence, "previousReason": t.Reason, "previousEvidence": t.Evidence})}
	}
	if u.send {
		// Continuously observe receipts. Throttle resends independently of reads.
		var last int64
		e = s.Store.db.QueryRowContext(ctx, "SELECT coalesce(max(started),0) FROM deliveries WHERE task=? AND hash=?", t.ID, t.Active).Scan(&last)
		if e != nil {
			return e
		}
		if !t.Force && time.Since(time.UnixMilli(last)) < 15*time.Second {
			u.send = false
			if u.reason == "" {
				u.reason, u.evidence = t.Reason, t.Evidence
			}
		} else {
			if t.Family == EVM {
				u = validateScheduledEVM(t, u)
			}
			if u.send {
				u, e = s.broadcast(ctx, t, token, u)
				if e != nil {
					return e
				}
			}
		}
	}
	return s.finish(ctx, *t, token, u)
}

func (s *Service) signal() {
	// Wake one waiter. If all workers are busy the token is dropped and the
	// normal due timer still provides the fallback.
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

func (s *Service) waitForWork(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-s.wake:
		return true
	case <-timer.C:
		return true
	}
}

func wait(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

type claimedTask struct {
	task  Task
	token string
}

func (s *Service) releaseLease(taskID, token string) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_, _ = s.Store.db.ExecContext(ctx, "UPDATE tasks SET lease=NULL,lease_until=NULL WHERE id=? AND lease=? AND state<>'CLOSED'", taskID, token)
}

func (s *Service) Run(ctx context.Context) {
	var wg sync.WaitGroup
	wg.Go(func() { s.admitConfiguredDefaults(ctx) })
	wg.Go(func() {
		for ctx.Err() == nil {
			s.health(ctx)
			if !wait(ctx, 15*time.Second) {
				return
			}
		}
	})
	if s.cfg.BroadcastNotifications != nil {
		wg.Go(func() { s.globalNotifications(ctx) })
	}
	if s.cfg.RetentionHours > 0 {
		wg.Go(func() { s.retention(ctx) })
	} else {
		slog.Info("task retention disabled")
	}
	// Isolate receivers: a slow merchant callback cannot delay another merchant.
	for _, client := range s.cfg.Clients {
		if client.Webhook != "" {
			wg.Go(func() { s.notifications(ctx, client) })
		}
	}
	workers := max(s.cfg.Workers, 1)
	slots := make(chan struct{}, workers)
	for range workers {
		slots <- struct{}{}
	}
	work := make(chan claimedTask, workers)
	for range workers {
		wg.Go(func() {
			for item := range work {
				if ctx.Err() != nil {
					s.releaseLease(item.task.ID, item.token)
					slots <- struct{}{}
					continue
				}
				job, cancel := context.WithTimeout(ctx, taskBudget)
				err := s.process(job, &item.task, item.token)
				cancel()
				if err != nil && !errors.Is(err, lostLease) && ctx.Err() == nil {
					slog.Warn("worker step failed", "task", item.task.ID, "family", item.task.Family, "network", item.task.Network, "state", item.task.State, "error", err)
				}
				slots <- struct{}{}
				if err == nil {
					s.signal()
				}
			}
		})
	}
	wg.Go(func() {
		defer close(work)
		batchCap := min(claimBatchSize, workers)
		for ctx.Err() == nil {
			select {
			case <-ctx.Done():
				return
			case <-slots:
			}
			if ctx.Err() != nil {
				slots <- struct{}{}
				return
			}
			want := 1
			for want < batchCap {
				select {
				case <-slots:
					want++
				default:
					goto claimNow
				}
			}
		claimNow:
			tasks, token, e := s.claimBatch(ctx, want)
			for range want - len(tasks) {
				slots <- struct{}{}
			}
			for i := range tasks {
				work <- claimedTask{task: tasks[i], token: token}
			}
			if e != nil && !errors.Is(e, notFound) && !errors.Is(e, lostLease) && ctx.Err() == nil {
				slog.Warn("worker batch failed", "error", e)
			}
			if (e != nil || len(tasks) < want) && !s.waitForWork(ctx, 300*time.Millisecond) {
				return
			}
		}
	})
	wg.Wait()
}
