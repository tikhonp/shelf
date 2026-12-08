package jobs

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"runtime/debug"
	"sync"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/tikhonp/shelf/internal/platform/db"
	"github.com/tikhonp/shelf/internal/platform/identity"
)

const (
	leaseFor      = 60 * time.Second
	leaseRenew    = 20 * time.Second
	reapEvery     = 10 * time.Second
	stallAfter    = 30 * time.Second
	maxErrorChars = 4000
)

var errLost = errors.New("jobs: job no longer owned by this runner")

func (s *System) Start(ctx context.Context) error {
	s.mu.Lock()
	s.started = true
	s.mu.Unlock()
	bg := context.WithoutCancel(ctx)
	if err := s.interruptByBoot(bg, false); err != nil {
		return fmt.Errorf("jobs: interrupt orphans: %w", err)
	}
	jobCtx, cancelJobs := context.WithCancel(bg)
	defer cancelJobs()
	var loops, work sync.WaitGroup
	for q, n := range Concurrency {
		loops.Go(func() { s.poolLoop(ctx, jobCtx, &work, q, n) })
	}
	loops.Go(func() { s.schedulerLoop(ctx) })
	loops.Go(func() { s.reaperLoop(ctx) })

	<-ctx.Done()
	loops.Wait()

	done := make(chan struct{})
	go func() { work.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(s.Grace):
	}
	cancelJobs()
	work.Wait()
	return s.interruptByBoot(bg, true)
}

func (s *System) tick(name string) {
	s.mu.Lock()
	s.ticks[name] = s.Now()
	s.mu.Unlock()
}

func (s *System) poolLoop(ctx, jobCtx context.Context, work *sync.WaitGroup, q Queue, n int) {
	sem := make(chan struct{}, n)
	t := time.NewTicker(s.Poll)
	defer t.Stop()
	for {
		s.tick("queue:" + string(q))
		for len(sem) < n {
			id, ok, err := s.claim(ctx, q)
			if err != nil {
				if ctx.Err() == nil {
					s.log.Error("jobs: claim", "queue", q, "error", err)
				}
				break
			}
			if !ok {
				break
			}
			sem <- struct{}{}
			work.Go(func() {
				defer s.Kick()
				defer func() { <-sem }()
				s.runJob(jobCtx, id)
			})
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-s.kickc[q]:
		}
	}
}

func kickChans() map[Queue]chan struct{} {
	m := make(map[Queue]chan struct{}, len(Concurrency))
	for q := range Concurrency {
		m[q] = make(chan struct{}, 1)
	}
	return m
}

func (s *System) Kick() {
	for _, c := range s.kickc {
		select {
		case c <- struct{}{}:
		default:
		}
	}
}

func (s *System) claim(ctx context.Context, q Queue) (id int64, ok bool, err error) {
	now := s.now()
	err = s.d.Write(ctx, func(tx *sqlx.Tx) error {
		e := tx.GetContext(ctx, &id, `
			UPDATE jobs SET state = 'running', attempt = attempt + (state = 'queued'), boot_id = ?, lease_until = ?,
				started_at = COALESCE(started_at, ?)
			WHERE id = (
				SELECT j.id FROM jobs j
				WHERE j.queue = ? AND j.state IN ('queued', 'interrupted') AND j.run_after <= ?
				  AND (j.resource_key = '' OR NOT EXISTS (
					SELECT 1 FROM jobs r WHERE r.resource_key = j.resource_key AND r.state = 'running'))
				-- Let fresh queued jobs go before deferred jobs due on the same tick while keeping interrupted/retried order.
				ORDER BY j.run_after, (j.state = 'queued' AND j.started_at IS NOT NULL AND j.attempt = 0), j.id LIMIT 1)
			RETURNING id`, s.bootID, db.At(s.Now().Add(leaseFor)), now, string(q), now)
		if errors.Is(e, sql.ErrNoRows) {
			return nil
		}
		ok = e == nil
		return e
	})
	return id, ok, err
}

func (s *System) runJob(jobCtx context.Context, id int64) {
	bg := context.WithoutCancel(jobCtx)
	row, err := getRow(bg, s.d.R, id)
	if err != nil {
		s.log.Error("jobs: load claimed job", "id", id, "error", err)
		return
	}
	stepCtx, stopSteps := context.WithCancel(jobCtx)
	defer stopSteps()
	run := &Run{s: s, info: row.info(), payload: []byte(row.Payload), cancel: make(chan struct{}), stop: stopSteps}
	run.log = newLogger(s, id)
	if !row.CancelRequestedAt.IsZero() {
		run.requestCancel(row.CancelRequestedBy.String)
	}
	s.mu.Lock()
	s.running[id] = run
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		if s.running[id] == run {
			delete(s.running, id)
		}
		s.mu.Unlock()
	}()
	defer s.flusher(bg, run)()

	t, ok := s.typeOf(row.Type)
	if !ok {
		s.finishFailed(bg, run, nil, "", Permanent(fmt.Errorf("%w: %q", ErrUnknownType, row.Type)))
		return
	}
	states, err := s.ensureSteps(bg, id, t)
	if err != nil {
		s.log.Error("jobs: steps", "id", id, "error", err)
		return
	}
	for _, st := range t.Steps {
		if states[st.Name] == "succeeded" {
			continue
		}
		if by, cancelled, err := s.cancelRequested(bg, id); err == nil && cancelled {
			s.finishCancelled(bg, run, &t, by)
			return
		}
		if err := s.owned(bg, run, func(tx *sqlx.Tx) error {
			_, err := tx.ExecContext(bg, `UPDATE job_steps SET state = 'running', attempt = ?, started_at = ?, finished_at = NULL, error = '' WHERE job_id = ? AND name = ?`,
				run.info.Attempt, s.now(), id, st.Name)
			return err
		}); err != nil {
			s.logIfOwned("start step", id, err)
			return
		}
		run.log.setStep(st.Name, run.info.Attempt)
		run.log.add("step", st.Name)
		err := s.safeStep(stepCtx, st, run)
		_ = run.log.Flush(bg)
		if jobCtx.Err() != nil && err != nil {
			return // shutdown interrupted the step; interruptByBoot handles it
		}
		if err == nil {
			if err := s.endStep(bg, run, st.Name, "succeeded", ""); err != nil {
				s.logIfOwned("end step", id, err)
				return
			}
			continue
		}
		s.stepFailed(bg, run, &t, st.Name, err)
		return
	}
	s.finishSucceeded(bg, run)
}

func (s *System) logIfOwned(op string, id int64, err error) {
	if err != nil && !errors.Is(err, errLost) {
		s.log.Error("jobs: "+op, "id", id, "error", err)
	}
}

func (s *System) safeStep(ctx context.Context, st Step, run *Run) (err error) {
	defer func() {
		if p := recover(); p != nil {
			s.log.Error("jobs: step panicked", "job", run.info.ID, "step", st.Name, "panic", p, "stack", string(debug.Stack()))
			err = fmt.Errorf("panic: %v", p)
		}
	}()
	return st.Run(ctx, run)
}

func (s *System) ensureSteps(ctx context.Context, id int64, t Type) (map[string]string, error) {
	var rows []struct {
		Name  string `db:"name"`
		State string `db:"state"`
	}
	if err := s.d.R.SelectContext(ctx, &rows, `SELECT name, state FROM job_steps WHERE job_id = ?`, id); err != nil {
		return nil, err
	}
	have := make(map[string]string, len(rows))
	for _, r := range rows {
		have[r.Name] = r.State
	}
	var missing []string
	for _, st := range t.Steps {
		if _, ok := have[st.Name]; !ok {
			missing = append(missing, st.Name)
		}
	}
	if len(missing) > 0 {
		if err := s.d.Write(ctx, func(tx *sqlx.Tx) error {
			for _, name := range missing {
				if _, err := tx.ExecContext(ctx, `INSERT INTO job_steps (job_id, idx, name, state) SELECT ?, COALESCE(MAX(idx), -1) + 1, ?, 'pending' FROM job_steps WHERE job_id = ?`, id, name, id); err != nil {
					return err
				}
				have[name] = "pending"
			}
			return nil
		}); err != nil {
			return nil, err
		}
	}
	return have, nil
}

func (s *System) cancelRequested(ctx context.Context, id int64) (string, bool, error) {
	var r struct {
		At sql.NullString `db:"cancel_requested_at"`
		By sql.NullString `db:"cancel_requested_by"`
	}
	if err := s.d.R.GetContext(ctx, &r, `SELECT cancel_requested_at, cancel_requested_by FROM jobs WHERE id = ?`, id); err != nil {
		return "", false, err
	}
	return r.By.String, r.At.Valid, nil
}

func (s *System) owned(ctx context.Context, run *Run, fn func(tx *sqlx.Tx) error) error {
	return s.d.Write(ctx, func(tx *sqlx.Tx) error {
		s.mu.Lock()
		cur := s.running[run.info.ID]
		s.mu.Unlock()
		var n int
		if err := tx.GetContext(ctx, &n, `SELECT count(*) FROM jobs WHERE id = ? AND state = 'running' AND boot_id = ?`, run.info.ID, s.bootID); err != nil {
			return err
		}
		if n == 0 || cur != run {
			return errLost
		}
		return fn(tx)
	})
}

func (s *System) endStep(ctx context.Context, run *Run, name, state, msg string) error {
	err := s.owned(ctx, run, func(tx *sqlx.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE job_steps SET state = ?, finished_at = ?, error = ? WHERE job_id = ? AND name = ?`,
			state, s.now(), cut(msg, maxErrorChars), run.info.ID, name)
		return err
	})
	s.hub.notify(run.info.ID)
	return err
}

func (s *System) stepFailed(ctx context.Context, run *Run, t *Type, step string, err error) {
	err = run.log.redactErr(err)
	var def deferral
	var perm permanent
	switch {
	case errors.Is(err, ErrCancelled) || run.cancelled():
		by, _, _ := s.cancelRequested(ctx, run.info.ID)
		_ = s.endStep(ctx, run, step, "cancelled", "")
		s.finishCancelled(ctx, run, t, by)
	case errors.As(err, &def):
		run.log.Warn("Deferred for %s: %s", def.d.Round(time.Millisecond), def.reason)
		_ = run.log.Flush(ctx)
		s.requeue(ctx, run, step, err, def.d, true)
	case errors.As(err, &perm) || run.info.Attempt >= run.info.MaxAttempts:
		s.finishFailed(ctx, run, t, step, err)
	default:
		var wait time.Duration
		if t != nil && len(t.Backoff) > 0 && run.info.Attempt >= 1 {
			wait = t.Backoff[min(run.info.Attempt-1, len(t.Backoff)-1)]
		}
		run.log.Warn("Attempt %d of %d failed: %v. Next attempt in %s.", run.info.Attempt, run.info.MaxAttempts, err, wait)
		_ = run.log.Flush(ctx)
		s.requeue(ctx, run, step, err, wait, false)
	}
}

func (s *System) requeue(ctx context.Context, run *Run, step string, cause error, wait time.Duration, uncounted bool) {
	err := s.owned(ctx, run, func(tx *sqlx.Tx) error {
		state := "failed"
		if uncounted {
			state = "pending"
		}
		if _, err := tx.ExecContext(ctx, `UPDATE job_steps SET state = ?, finished_at = ?, error = ? WHERE job_id = ? AND name = ?`,
			state, s.now(), cut(cause.Error(), maxErrorChars), run.info.ID, step); err != nil {
			return err
		}
		if uncounted {
			if err := s.absorb(ctx, tx, run); err != nil {
				return err
			}
		}
		_, err := tx.ExecContext(ctx, `UPDATE jobs SET state = 'queued', run_after = ?, lease_until = NULL, boot_id = '', attempt = attempt - ?, error = ?, error_step = ? WHERE id = ?`,
			db.At(s.Now().Add(wait)), uncounted, cut(cause.Error(), maxErrorChars), step, run.info.ID)
		return err
	})
	s.hub.notify(run.info.ID)
	s.logIfOwned("requeue", run.info.ID, err)
}

func (s *System) absorb(ctx context.Context, tx *sqlx.Tx, run *Run) error {
	var twin struct {
		ID      int64  `db:"id"`
		Payload string `db:"payload"`
	}
	err := tx.GetContext(ctx, &twin, `
		SELECT t.id, t.payload FROM jobs t JOIN jobs j ON j.id = ?
		WHERE t.type = j.type AND t.coalescing_key = j.coalescing_key AND j.coalescing_key != ''
		  AND t.state = 'queued' AND t.attempt = 0 AND t.id != j.id`, run.info.ID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	t, _ := s.typeOf(run.info.Type)
	merge := t.Merge
	if merge == nil {
		merge = mergeObjects
	}
	var own string
	if err := tx.GetContext(ctx, &own, `SELECT payload FROM jobs WHERE id = ?`, run.info.ID); err != nil {
		return err
	}
	merged, err := merge(json.RawMessage(own), json.RawMessage(twin.Payload))
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE jobs SET payload = ?, merged = merged + 1 WHERE id = ?`, string(merged), run.info.ID); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `DELETE FROM jobs WHERE id = ?`, twin.ID)
	return err
}

func (s *System) finishSucceeded(ctx context.Context, run *Run) {
	_ = run.log.Flush(ctx)
	err := s.owned(ctx, run, func(tx *sqlx.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE jobs SET state = 'succeeded', finished_at = ?, lease_until = NULL, error = '', error_step = '' WHERE id = ?`, s.now(), run.info.ID)
		return err
	})
	s.hub.notify(run.info.ID)
	s.logIfOwned("finish", run.info.ID, err)
}

func (s *System) finishFailed(ctx context.Context, run *Run, t *Type, step string, cause error) {
	_ = run.log.Flush(ctx)
	run.log.Error("Failed: %v", cause)
	_ = run.log.Flush(ctx)
	err := s.owned(ctx, run, func(tx *sqlx.Tx) error {
		if step != "" {
			if _, err := tx.ExecContext(ctx, `UPDATE job_steps SET state = 'failed', finished_at = ?, error = ? WHERE job_id = ? AND name = ?`,
				s.now(), cut(cause.Error(), maxErrorChars), run.info.ID, step); err != nil {
				return err
			}
		}
		return s.failTx(ctx, tx, run.info, t, step, cause)
	})
	s.hub.notify(run.info.ID)
	s.logIfOwned("fail", run.info.ID, err)
}

func (s *System) failTx(ctx context.Context, tx *sqlx.Tx, j Info, t *Type, step string, cause error) error {
	if _, err := tx.ExecContext(ctx, `UPDATE jobs SET state = 'failed', finished_at = ?, lease_until = NULL, error = ?, error_step = ? WHERE id = ?`,
		s.now(), cut(cause.Error(), maxErrorChars), step, j.ID); err != nil {
		return err
	}
	s.log.Warn("job failed", "id", j.ID, "type", j.Type, "step", step, "error", cut(cause.Error(), 500))
	if t != nil && t.OnFailed != nil {
		return t.OnFailed(ctx, tx, j, cause)
	}
	return nil
}

func (s *System) finishCancelled(ctx context.Context, run *Run, t *Type, by string) {
	if by == "" {
		by = ActorSystem
	}
	_ = run.log.Flush(ctx)
	err := s.owned(ctx, run, func(tx *sqlx.Tx) error { return s.cancelTx(ctx, tx, run.info, t, by, "Cancelled by "+by) })
	s.hub.notify(run.info.ID)
	s.logIfOwned("cancel", run.info.ID, err)
	if err == nil && t != nil && t.AfterCancelled != nil {
		t.AfterCancelled(ctx, run.info, by)
	}
}

func (s *System) cancelTx(ctx context.Context, tx *sqlx.Tx, j Info, t *Type, by, line string) error {
	now := s.now()
	if _, err := tx.ExecContext(ctx, `UPDATE jobs SET state = 'cancelled', finished_at = ?, lease_until = NULL,
		cancel_requested_at = COALESCE(cancel_requested_at, ?), cancel_requested_by = COALESCE(cancel_requested_by, ?) WHERE id = ?`,
		now, now, by, j.ID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE job_steps SET state = 'cancelled' WHERE job_id = ? AND state IN ('pending', 'running')`, j.ID); err != nil {
		return err
	}
	if t != nil && t.OnCancelled != nil {
		if err := t.OnCancelled(ctx, tx, j, by); err != nil {
			return err
		}
	}
	return s.logSystem(ctx, tx, j.ID, "warn", "", j.Attempt, line)
}

func (s *System) Cancel(ctx context.Context, id int64, by string) error {
	if by == "web" {
		by = identity.Job(ctx, by)
	}
	var cancelledInfo Info
	var cancelledType *Type
	err := s.d.Write(ctx, func(tx *sqlx.Tx) error {
		r, err := getRow(ctx, tx, id)
		if err != nil {
			return err
		}
		switch State(r.State) {
		case Queued, Interrupted:
			var tp *Type
			if t, ok := s.typeOf(r.Type); ok {
				tp = &t
			}
			cancelledInfo, cancelledType = r.info(), tp
			return s.cancelTx(ctx, tx, cancelledInfo, tp, by, "Cancelled by "+by)
		case Running:
			if _, err := tx.ExecContext(ctx, `UPDATE jobs SET cancel_requested_at = COALESCE(cancel_requested_at, ?), cancel_requested_by = COALESCE(cancel_requested_by, ?) WHERE id = ?`, s.now(), by, id); err != nil {
				return err
			}
			return s.logSystem(ctx, tx, id, "warn", "", r.Attempt, "Cancel requested by "+by)
		}
		return ErrNotActive
	})
	if err != nil {
		return err
	}
	if cancelledType != nil && cancelledType.AfterCancelled != nil {
		cancelledType.AfterCancelled(ctx, cancelledInfo, by)
	}
	s.mu.Lock()
	run := s.running[id]
	s.mu.Unlock()
	if run != nil {
		run.requestCancel(by)
	}
	s.hub.notify(id)
	return nil
}

type RetryOptions struct {
	Payload map[string]any
}

func (s *System) Retry(ctx context.Context, id int64, by string) (newID int64, err error) {
	err = s.d.Write(ctx, func(tx *sqlx.Tx) error { newID, err = s.RetryWithTx(ctx, tx, id, by, RetryOptions{}); return err })
	if err == nil {
		s.Kick()
	}
	return newID, err
}

func (s *System) RetryWithTx(ctx context.Context, tx *sqlx.Tx, id int64, by string, opts RetryOptions) (newID int64, err error) {
	r, err := getRow(ctx, tx, id)
	if err != nil {
		return 0, err
	}
	if st := State(r.State); st != Failed && st != Cancelled {
		return 0, ErrNotRetryable
	}
	t, ok := s.typeOf(r.Type)
	if !ok {
		return 0, fmt.Errorf("%w: %q", ErrUnknownType, r.Type)
	}
	payload := json.RawMessage(r.Payload)
	if len(opts.Payload) > 0 {
		patch, err := marshalObject(opts.Payload)
		if err != nil {
			return 0, err
		}
		if payload, err = mergeObjects(payload, patch); err != nil {
			return 0, err
		}
		if len(payload) > MaxPayload {
			return 0, ErrPayloadTooLarge
		}
	}
	now := s.now()
	res, err := tx.ExecContext(ctx, `
		INSERT INTO jobs (queue, type, resource_key, coalescing_key, state, payload, quiet, max_attempts, run_after, created_by, retry_of, created_at)
		SELECT queue, type, resource_key, coalescing_key, 'queued', ?, quiet, ?, ?, ?, id, ? FROM jobs WHERE id = ?`,
		string(payload), t.MaxAttempts, now, by, now, id)
	if err != nil {
		return 0, fmt.Errorf("jobs: retry: %w", err)
	}
	if newID, err = res.LastInsertId(); err != nil {
		return 0, err
	}
	var done []string
	if err := tx.SelectContext(ctx, &done, `SELECT name FROM job_steps WHERE job_id = ? AND state = 'succeeded'`, id); err != nil {
		return 0, err
	}
	carried := make(map[string]bool, len(done))
	for _, n := range done {
		carried[n] = true
	}
	for i, st := range t.Steps {
		if carried[st.Name] {
			_, err = tx.ExecContext(ctx, `INSERT INTO job_steps (job_id, idx, name, state, carried_from) VALUES (?, ?, ?, 'succeeded', ?)`, newID, i, st.Name, id)
		} else {
			_, err = tx.ExecContext(ctx, `INSERT INTO job_steps (job_id, idx, name, state) VALUES (?, ?, ?, 'pending')`, newID, i, st.Name)
		}
		if err != nil {
			return 0, err
		}
	}
	return newID, s.logSystem(ctx, tx, newID, "info", "", 0, fmt.Sprintf("Retry of job #%d, started by %s", id, by))
}

func (s *System) flusher(ctx context.Context, run *Run) func() {
	quit, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		t := time.NewTicker(flushEvery * time.Millisecond)
		defer t.Stop()
		last := time.Now()
		for {
			select {
			case <-quit:
				return
			case <-t.C:
			case <-run.log.kick:
			}
			if err := run.log.Flush(ctx); err != nil {
				s.log.Error("jobs: flush log", "id", run.info.ID, "error", err)
			}
			if time.Since(last) >= leaseRenew {
				last = time.Now()
				if err := s.d.Write(ctx, func(tx *sqlx.Tx) error {
					_, err := tx.ExecContext(ctx, `UPDATE jobs SET lease_until = ? WHERE id = ? AND state = 'running' AND boot_id = ?`,
						db.At(s.Now().Add(leaseFor)), run.info.ID, s.bootID)
					return err
				}); err != nil {
					s.log.Error("jobs: renew lease", "id", run.info.ID, "error", err)
				}
			}
		}
	}()
	return func() { close(quit); <-done; _ = run.log.Flush(ctx) }
}

func (s *System) interruptByBoot(ctx context.Context, own bool) error {
	op := "!="
	if own {
		op = "="
	}
	var ids []int64
	if err := s.d.R.SelectContext(ctx, &ids, `SELECT id FROM jobs WHERE state = 'running' AND boot_id `+op+` ?`, s.bootID); err != nil {
		return err
	}
	return s.interrupt(ctx, ids, "Interrupted by restart")
}

func (s *System) interrupt(ctx context.Context, ids []int64, line string) error {
	var errs []error
	for _, id := range ids {
		s.mu.Lock()
		delete(s.running, id)
		s.mu.Unlock()
		errs = append(errs, s.d.Write(ctx, func(tx *sqlx.Tx) error {
			r, err := getRow(ctx, tx, id)
			if err != nil || State(r.State) != Running {
				return err
			}
			if t, ok := s.typeOf(r.Type); ok && t.NoResume {
				if err := s.logSystem(ctx, tx, id, "error", "", r.Attempt, line+": this job cannot resume"); err != nil {
					return err
				}
				return s.failTx(ctx, tx, r.info(), &t, "", errors.New("interrupted by restart"))
			}
			if _, err := tx.ExecContext(ctx, `UPDATE jobs SET state = 'interrupted', run_after = ?, lease_until = NULL WHERE id = ?`, s.now(), id); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE job_steps SET state = 'pending' WHERE job_id = ? AND state = 'running'`, id); err != nil {
				return err
			}
			return s.logSystem(ctx, tx, id, "warn", "", r.Attempt, line)
		}))
		s.hub.notify(id)
	}
	return errors.Join(errs...)
}

func (s *System) reaperLoop(ctx context.Context) {
	t := time.NewTicker(reapEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if err := s.Reap(ctx); err != nil && ctx.Err() == nil {
				s.log.Error("jobs: reap", "error", err)
			}
		}
	}
}

func (s *System) Reap(ctx context.Context) error {
	var ids []int64
	if err := s.d.R.SelectContext(ctx, &ids, `SELECT id FROM jobs WHERE state = 'running' AND boot_id = ? AND lease_until < ?`, s.bootID, s.now()); err != nil {
		return err
	}
	return s.interrupt(ctx, ids, "Interrupted: the runner stopped responding")
}

func (s *System) Health() error {
	s.mu.Lock()
	started := s.started
	var stalled []string
	for name, at := range s.ticks {
		if s.Now().Sub(at) > stallAfter {
			stalled = append(stalled, name)
		}
	}
	s.mu.Unlock()
	if !started {
		return nil
	}
	if len(stalled) > 0 {
		return fmt.Errorf("jobs: stalled: %v", stalled)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	var n int
	if err := s.d.R.GetContext(ctx, &n, `SELECT count(*) FROM jobs WHERE state = 'running' AND boot_id = ? AND lease_until < ?`, s.bootID, s.now()); err != nil {
		return err
	}
	if n > 0 {
		return fmt.Errorf("jobs: %d running job(s) with an expired lease", n)
	}
	return nil
}
