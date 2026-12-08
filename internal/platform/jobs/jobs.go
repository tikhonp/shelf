// Package jobs is the platform's persistent job system: queued work runs in
// per-queue worker pools, step by step, with a live log, resume across
// restarts, cancel/retry, and resource-key mutual exclusion.
package jobs

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	mrand "math/rand/v2"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/tikhonp/shelf/internal/platform/db"
	"github.com/tikhonp/shelf/internal/platform/identity"
)

type Queue string
type State string

const (
	QueueQobuz      Queue = "qobuz"
	QueueAppleMusic Queue = "applemusic"
	QueueLibrary    Queue = "library"
	QueueSystem     Queue = "system"
	QueueTags       Queue = "tags"
	QueueAnalysis   Queue = "analysis"

	Queued      State = "queued"
	Running     State = "running"
	Succeeded   State = "succeeded"
	Failed      State = "failed"
	Cancelled   State = "cancelled"
	Interrupted State = "interrupted"

	QuietRetention     = 24 * time.Hour
	JobRetention       = 30 * 24 * time.Hour
	FailedJobRetention = 90 * 24 * time.Hour
	RetentionType      = "platform.retention"
	MaxPayload         = 64 << 10
	ActorSystem        = "system"
)

var Concurrency = map[Queue]int{
	QueueQobuz: 1, QueueAppleMusic: 1, QueueLibrary: 1,
	QueueSystem: 1, QueueTags: 1, QueueAnalysis: 1,
}

var (
	ErrSkipped         = errors.New("jobs: skipped, the resource is busy")
	ErrCancelled       = errors.New("jobs: cancelled")
	ErrUnknownType     = errors.New("jobs: unknown job type")
	ErrUnknownQueue    = errors.New("jobs: unknown queue")
	ErrPayloadTooLarge = errors.New("jobs: payload over 64 KiB")
	ErrNotRetryable    = errors.New("jobs: only failed or cancelled jobs can be retried")
	ErrNotActive       = errors.New("jobs: the job has already finished")
	ErrNotFound        = errors.New("jobs: no such job")
)

type Type struct {
	Name           string
	Queue          Queue
	MaxAttempts    int
	Backoff        []time.Duration
	Steps          []Step
	Merge          func(queued, incoming json.RawMessage) (json.RawMessage, error)
	OnFailed       func(ctx context.Context, tx *sqlx.Tx, j Info, err error) error
	OnCancelled    func(ctx context.Context, tx *sqlx.Tx, j Info, by string) error
	AfterCancelled func(ctx context.Context, j Info, by string)
	NoResume       bool
	Quiet          bool
}

type Step struct {
	Name string
	Run  func(ctx context.Context, r *Run) error
}

type Info struct {
	ID          int64
	Type        string
	Queue       Queue
	Attempt     int
	MaxAttempts int
	ResourceKey string
	CreatedBy   string
	RetryOf     int64
}

func (i Info) Actor() string { return fmt.Sprintf("job:%d", i.ID) }

type Request struct {
	Type          string
	Queue         Queue
	Payload       any
	ResourceKey   string
	CoalescingKey string
	Delay         time.Duration
	CreatedBy     string
	SkipIfBusy    bool
}

type Enqueued struct {
	ID     int64
	Merged bool
}

type permanent struct{ err error }

func (p permanent) Error() string { return p.err.Error() }
func (p permanent) Unwrap() error { return p.err }

func Permanent(err error) error {
	if err == nil {
		return nil
	}
	return permanent{err}
}

func IsPermanent(err error) bool {
	var p permanent
	return errors.As(err, &p)
}

type deferral struct {
	d      time.Duration
	reason string
}

func (d deferral) Error() string            { return fmt.Sprintf("deferred for %s: %s", d.d, d.reason) }
func Defer(d time.Duration, r string) error { return deferral{d, r} }
func ScheduleActor(name string) string      { return "schedule:" + name }

func cut(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n])
	}
	return s
}

type Schedule struct {
	Name    string
	Every   time.Duration
	At      string
	Jitter  time.Duration
	Request func(ctx context.Context) (Request, error)
}

type System struct {
	Now           func() time.Time
	Grace         time.Duration
	Poll          time.Duration
	SchedulerPoll time.Duration
	Location      *time.Location

	d      *db.DB
	log    *slog.Logger
	bootID string
	hub    *hub
	kickc  map[Queue]chan struct{}

	mu        sync.Mutex
	types     map[string]Type
	schedules map[string]Schedule
	schedList []string
	running   map[int64]*Run
	ticks     map[string]time.Time
	started   bool
	jitter    func(max time.Duration) time.Duration
}

func New(d *db.DB, loc *time.Location, log *slog.Logger) *System {
	var b [8]byte
	_, _ = rand.Read(b[:])
	if loc == nil {
		loc = time.UTC
	}
	return &System{
		Now: time.Now, Grace: 8 * time.Second, Poll: 500 * time.Millisecond, SchedulerPoll: 5 * time.Second,
		Location: loc, d: d, log: log, bootID: hex.EncodeToString(b[:]), hub: newHub(), kickc: kickChans(),
		types: map[string]Type{}, schedules: map[string]Schedule{}, running: map[int64]*Run{}, ticks: map[string]time.Time{},
		jitter: func(limit time.Duration) time.Duration {
			if limit <= 0 {
				return 0
			}
			return time.Duration(mrand.Int64N(int64(limit)))
		},
	}
}

func (s *System) now() db.Time { return db.At(s.Now()) }

func (s *System) Register(module string, types ...Type) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	var errs []error
	for _, t := range types {
		switch {
		case !strings.HasPrefix(t.Name, module+"."):
			errs = append(errs, fmt.Errorf("job type %q must start with %q", t.Name, module+"."))
		case s.types[t.Name].Name != "":
			errs = append(errs, fmt.Errorf("job type %q registered twice", t.Name))
		case Concurrency[t.Queue] == 0:
			errs = append(errs, fmt.Errorf("job type %q: unknown queue %q", t.Name, t.Queue))
		case t.MaxAttempts < 1:
			errs = append(errs, fmt.Errorf("job type %q: MaxAttempts must be at least 1", t.Name))
		case len(t.Steps) == 0:
			errs = append(errs, fmt.Errorf("job type %q has no steps", t.Name))
		default:
			names, ok := map[string]bool{}, true
			for _, st := range t.Steps {
				if st.Name == "" || st.Run == nil || names[st.Name] {
					errs = append(errs, fmt.Errorf("job type %q: step %q is empty or repeated", t.Name, st.Name))
					ok = false
					break
				}
				names[st.Name] = true
			}
			if ok {
				s.types[t.Name] = t
			}
		}
	}
	return errors.Join(errs...)
}

func (s *System) typeOf(name string) (Type, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	t, ok := s.types[name]
	return t, ok
}

func (s *System) Types() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]string, 0, len(s.types))
	for n := range s.types {
		out = append(out, n)
	}
	slices.Sort(out)
	return out
}

func (s *System) TypeInfo(name string) (Type, bool) { return s.typeOf(name) }

// Enqueue inserts a job inside tx, coalescing into an unstarted matching queued job.
func (s *System) Enqueue(ctx context.Context, tx *sqlx.Tx, r Request) (Enqueued, error) {
	if r.CreatedBy == "web" {
		r.CreatedBy = identity.Job(ctx, r.CreatedBy)
	}
	t, ok := s.typeOf(r.Type)
	if !ok {
		return Enqueued{}, fmt.Errorf("%w: %q", ErrUnknownType, r.Type)
	}
	if r.CreatedBy == "" {
		return Enqueued{}, errors.New("jobs: request without CreatedBy")
	}
	queue := t.Queue
	if r.Queue != "" {
		if Concurrency[r.Queue] == 0 {
			return Enqueued{}, fmt.Errorf("%w: %q", ErrUnknownQueue, r.Queue)
		}
		queue = r.Queue
	}
	payload, err := marshalObject(r.Payload)
	if err != nil {
		return Enqueued{}, err
	}
	if len(payload) > MaxPayload {
		return Enqueued{}, ErrPayloadTooLarge
	}
	if r.SkipIfBusy && r.ResourceKey != "" {
		var n int
		if err := tx.GetContext(ctx, &n, `SELECT count(*) FROM jobs WHERE resource_key = ? AND state IN ('running', 'queued', 'interrupted')`, r.ResourceKey); err != nil {
			return Enqueued{}, err
		}
		if n > 0 {
			return Enqueued{}, ErrSkipped
		}
	}
	runAfter := db.At(s.Now().Add(r.Delay))
	if r.CoalescingKey != "" {
		var q struct {
			ID       int64   `db:"id"`
			Payload  string  `db:"payload"`
			RunAfter db.Time `db:"run_after"`
		}
		err := tx.GetContext(ctx, &q, `SELECT id, payload, run_after FROM jobs WHERE type = ? AND coalescing_key = ? AND state = 'queued' AND attempt = 0`, r.Type, r.CoalescingKey)
		if err == nil {
			merge := t.Merge
			if merge == nil {
				merge = mergeObjects
			}
			merged, err := merge(json.RawMessage(q.Payload), payload)
			if err != nil {
				return Enqueued{}, fmt.Errorf("jobs: merge into job %d: %w", q.ID, err)
			}
			if len(merged) > MaxPayload {
				return Enqueued{}, ErrPayloadTooLarge
			}
			if q.RunAfter.After(runAfter.Time) {
				runAfter = q.RunAfter
			}
			if _, err := tx.ExecContext(ctx, `UPDATE jobs SET payload = ?, run_after = ?, merged = merged + 1 WHERE id = ?`, string(merged), runAfter, q.ID); err != nil {
				return Enqueued{}, err
			}
			return Enqueued{ID: q.ID, Merged: true}, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return Enqueued{}, err
		}
	}
	res, err := tx.ExecContext(ctx, `
		INSERT INTO jobs (queue, type, resource_key, coalescing_key, state, payload, quiet, max_attempts, run_after, created_by, created_at)
		VALUES (?, ?, ?, ?, 'queued', ?, ?, ?, ?, ?, ?)`,
		queue, t.Name, r.ResourceKey, r.CoalescingKey, string(payload), t.Quiet, t.MaxAttempts, runAfter, r.CreatedBy, s.now())
	if err != nil {
		return Enqueued{}, fmt.Errorf("jobs: enqueue %s: %w", r.Type, err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return Enqueued{}, err
	}
	for i, st := range t.Steps {
		if _, err := tx.ExecContext(ctx, `INSERT INTO job_steps (job_id, idx, name, state) VALUES (?, ?, ?, 'pending')`, id, i, st.Name); err != nil {
			return Enqueued{}, err
		}
	}
	return Enqueued{ID: id}, nil
}

func (s *System) EnqueueNow(ctx context.Context, r Request) (e Enqueued, err error) {
	err = s.d.Write(ctx, func(tx *sqlx.Tx) error { e, err = s.Enqueue(ctx, tx, r); return err })
	if err == nil {
		s.Kick()
	}
	return e, err
}

func (s *System) RunNow(ctx context.Context, id int64) error {
	return s.d.Write(ctx, func(tx *sqlx.Tx) error {
		res, err := tx.ExecContext(ctx, `UPDATE jobs SET run_after = ? WHERE id = ? AND state = 'queued'`, s.now(), id)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return ErrNotActive
		}
		return nil
	})
}

func marshalObject(v any) (json.RawMessage, error) {
	if v == nil {
		return json.RawMessage("{}"), nil
	}
	b, err := json.Marshal(v)
	if err != nil {
		return nil, fmt.Errorf("jobs: payload: %w", err)
	}
	if b = bytes.TrimSpace(b); len(b) == 0 || b[0] != '{' {
		if string(b) == "null" {
			return json.RawMessage("{}"), nil
		}
		return nil, errors.New("jobs: payload must be a JSON object")
	}
	return b, nil
}

func mergeObjects(a, b json.RawMessage) (json.RawMessage, error) {
	var ma, mb map[string]json.RawMessage
	if err := json.Unmarshal(a, &ma); err != nil {
		return nil, err
	}
	if err := json.Unmarshal(b, &mb); err != nil {
		return nil, err
	}
	if ma == nil {
		ma = map[string]json.RawMessage{}
	}
	maps.Copy(ma, mb)
	return json.Marshal(ma)
}

// Run is what a step receives: identity, payload, logger, and cancellation signal.
type Run struct {
	s        *System
	info     Info
	log      *Logger
	mu       sync.Mutex
	payload  json.RawMessage
	cancel   chan struct{}
	stop     context.CancelFunc
	cancelBy string
	canceled bool
}

func (r *Run) Info() Info                  { return r.info }
func (r *Run) Log() *Logger                { return r.log }
func (r *Run) Cancelling() <-chan struct{} { return r.cancel }

func (r *Run) Payload(v any) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return json.Unmarshal(r.payload, v)
}

func (r *Run) SavePayload(ctx context.Context, v any) error {
	b, err := marshalObject(v)
	if err != nil {
		return err
	}
	if len(b) > MaxPayload {
		return ErrPayloadTooLarge
	}
	if err := r.s.d.Write(ctx, func(tx *sqlx.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE jobs SET payload = ? WHERE id = ?`, string(b), r.info.ID)
		return err
	}); err != nil {
		return err
	}
	r.mu.Lock()
	r.payload = b
	r.mu.Unlock()
	return nil
}

func (r *Run) requestCancel(by string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.canceled {
		r.canceled, r.cancelBy = true, by
		close(r.cancel)
		if r.stop != nil {
			r.stop()
		}
	}
}

func (r *Run) cancelled() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.canceled
}

// Queries.
type Job struct {
	Info
	State                State
	Payload              json.RawMessage
	Merged               int
	RunAfter             db.Time
	CreatedAt, StartedAt db.Time
	FinishedAt           db.Time
	Error, ErrorStep     string
	CancelRequestedBy    string
	CancelRequestedAt    db.Time
	LogLines, LogDropped int
	Quiet                bool
}

type jobRow struct {
	ID                int64          `db:"id"`
	Queue             string         `db:"queue"`
	Type              string         `db:"type"`
	ResourceKey       string         `db:"resource_key"`
	State             string         `db:"state"`
	Payload           string         `db:"payload"`
	Quiet             bool           `db:"quiet"`
	Merged            int            `db:"merged"`
	Attempt           int            `db:"attempt"`
	MaxAttempts       int            `db:"max_attempts"`
	RunAfter          db.Time        `db:"run_after"`
	BootID            string         `db:"boot_id"`
	CancelRequestedAt db.Time        `db:"cancel_requested_at"`
	CancelRequestedBy sql.NullString `db:"cancel_requested_by"`
	CreatedBy         string         `db:"created_by"`
	RetryOf           sql.NullInt64  `db:"retry_of"`
	CreatedAt         db.Time        `db:"created_at"`
	StartedAt         db.Time        `db:"started_at"`
	FinishedAt        db.Time        `db:"finished_at"`
	Error             string         `db:"error"`
	ErrorStep         string         `db:"error_step"`
	LogLines          int            `db:"log_lines"`
	LogDropped        int            `db:"log_dropped"`
}

const jobColumns = `id, queue, type, resource_key, state, payload, quiet, merged,
	attempt, max_attempts, run_after, boot_id, cancel_requested_at, cancel_requested_by, created_by, retry_of,
	created_at, started_at, finished_at, error, error_step, log_lines, log_dropped`

func (r jobRow) info() Info {
	return Info{r.ID, r.Type, Queue(r.Queue), r.Attempt, r.MaxAttempts, r.ResourceKey, r.CreatedBy, r.RetryOf.Int64}
}

func (r jobRow) job() Job {
	return Job{
		r.info(), State(r.State), json.RawMessage(r.Payload), r.Merged, r.RunAfter,
		r.CreatedAt, r.StartedAt, r.FinishedAt, r.Error, r.ErrorStep,
		r.CancelRequestedBy.String, r.CancelRequestedAt, r.LogLines, r.LogDropped, r.Quiet,
	}
}

func getRow(ctx context.Context, q sqlx.QueryerContext, id int64) (jobRow, error) {
	var r jobRow
	err := sqlx.GetContext(ctx, q, &r, `SELECT `+jobColumns+` FROM jobs WHERE id = ?`, id)
	if errors.Is(err, sql.ErrNoRows) {
		return r, ErrNotFound
	}
	return r, err
}

func (s *System) Job(ctx context.Context, id int64) (Job, error) {
	r, err := getRow(ctx, s.d.R, id)
	if err != nil {
		return Job{}, err
	}
	return r.job(), nil
}

type Filter struct {
	States []State
	Type   string
	Before int64
	Limit  int
}

func (s *System) List(ctx context.Context, f Filter) ([]Job, error) {
	var where []string
	var args []any
	if len(f.States) > 0 {
		in := make([]string, len(f.States))
		for i, st := range f.States {
			in[i] = "?"
			args = append(args, string(st))
		}
		where = append(where, "state IN ("+strings.Join(in, ",")+")")
	}
	if f.Type != "" {
		where, args = append(where, "type = ?"), append(args, f.Type)
	}
	if f.Before > 0 {
		where, args = append(where, "id < ?"), append(args, f.Before)
	}
	limit := f.Limit
	if limit <= 0 {
		limit = 50
	}
	q := `SELECT ` + jobColumns + ` FROM jobs`
	if len(where) > 0 {
		q += " WHERE " + strings.Join(where, " AND ")
	}
	q += " ORDER BY id DESC LIMIT ?"
	var rows []jobRow
	if err := s.d.R.SelectContext(ctx, &rows, q, append(args, limit)...); err != nil {
		return nil, fmt.Errorf("jobs: list: %w", err)
	}
	out := make([]Job, len(rows))
	for i, r := range rows {
		out[i] = r.job()
	}
	return out, nil
}

type StepState struct {
	Name        string  `db:"name"`
	State       string  `db:"state"`
	Error       string  `db:"error"`
	Attempt     int     `db:"attempt"`
	StartedAt   db.Time `db:"started_at"`
	FinishedAt  db.Time `db:"finished_at"`
	CarriedFrom int64   `db:"carried_from"`
}

func (s *System) Steps(ctx context.Context, id int64) ([]StepState, error) {
	var out []StepState
	err := s.d.R.SelectContext(ctx, &out, `
		SELECT name, state, error, attempt, started_at, finished_at, COALESCE(carried_from, 0) AS carried_from
		FROM job_steps WHERE job_id = ? ORDER BY idx`, id)
	return out, err
}

type LogLine struct {
	ID      int64   `db:"id"`
	Seq     int     `db:"seq"`
	Time    db.Time `db:"time"`
	Level   string  `db:"level"`
	Step    string  `db:"step"`
	Attempt int     `db:"attempt"`
	Text    string  `db:"text"`
}

func (s *System) LogAfter(ctx context.Context, id, afterLineID int64, limit int) ([]LogLine, error) {
	var out []LogLine
	err := s.d.R.SelectContext(ctx, &out, `
		SELECT l.id, l.seq, l.time, l.level, l.step, l.attempt, l.text
		FROM job_log_lines l JOIN jobs j ON j.id = l.job_id
		WHERE l.job_id = ? AND l.id > ? AND (l.level != 'marker' OR j.log_dropped > 0)
		ORDER BY l.id LIMIT ?`, id, afterLineID, limit)
	return out, err
}

func (s *System) LogTail(ctx context.Context, id int64, limit int) ([]LogLine, error) {
	var out []LogLine
	err := s.d.R.SelectContext(ctx, &out, `
		SELECT * FROM (
			SELECT l.id, l.seq, l.time, l.level, l.step, l.attempt, l.text
			FROM job_log_lines l JOIN jobs j ON j.id = l.job_id
			WHERE l.job_id = ? AND (l.level != 'marker' OR j.log_dropped > 0)
			ORDER BY l.id DESC LIMIT ?) ORDER BY id`, id, limit)
	return out, err
}

func (s *System) Busy(ctx context.Context, key string) (bool, error) {
	var n int
	err := s.d.R.GetContext(ctx, &n, `SELECT count(*) FROM jobs WHERE resource_key = ? AND state = 'running'`, key)
	return n > 0, err
}

type Held struct {
	ID    int64  `db:"id"`
	Type  string `db:"type"`
	State State  `db:"state"`
}

func (s *System) Holding(ctx context.Context, key string) ([]Held, error) {
	var out []Held
	err := s.d.R.SelectContext(ctx, &out, `
		SELECT id, type, state FROM jobs WHERE resource_key = ? AND state IN ('queued', 'running', 'interrupted') ORDER BY id`, key)
	return out, err
}

// Watch hub wakes live log views after flushes or state changes.
type hub struct {
	mu   sync.Mutex
	subs map[int64]map[chan struct{}]struct{}
}

func newHub() *hub { return &hub{subs: map[int64]map[chan struct{}]struct{}{}} }

func (h *hub) notify(id int64) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for c := range h.subs[id] {
		select {
		case c <- struct{}{}:
		default:
		}
	}
}

func (s *System) Watch(id int64) (<-chan struct{}, func()) {
	c := make(chan struct{}, 1)
	s.hub.mu.Lock()
	if s.hub.subs[id] == nil {
		s.hub.subs[id] = map[chan struct{}]struct{}{}
	}
	s.hub.subs[id][c] = struct{}{}
	s.hub.mu.Unlock()
	return c, func() {
		s.hub.mu.Lock()
		defer s.hub.mu.Unlock()
		delete(s.hub.subs[id], c)
		if len(s.hub.subs[id]) == 0 {
			delete(s.hub.subs, id)
		}
	}
}

// Retention.
func (s *System) PlatformTypes() ([]Type, []Schedule) {
	return []Type{{
		Name: RetentionType, Queue: QueueSystem, MaxAttempts: 1,
		Steps: []Step{{Name: "jobs", Run: func(ctx context.Context, r *Run) error {
			n, err := s.PruneJobs(ctx)
			r.Log().Info("Removed %d finished jobs", n)
			return err
		}}},
	}}, []Schedule{{
		Name: RetentionType, At: "05:00",
		Request: func(context.Context) (Request, error) { return Request{Type: RetentionType}, nil },
	}}
}

func (s *System) PruneJobs(ctx context.Context) (n int64, err error) {
	now := s.Now()
	err = s.d.Write(ctx, func(tx *sqlx.Tx) error {
		res, err := tx.ExecContext(ctx, `
			DELETE FROM jobs WHERE
			  (state = 'failed' AND finished_at < ?)
			  OR (state IN ('succeeded', 'cancelled') AND finished_at < ?)
			  OR (quiet = 1 AND state = 'succeeded' AND attempt <= 1 AND finished_at < ?)`,
			db.At(now.Add(-FailedJobRetention)), db.At(now.Add(-JobRetention)), db.At(now.Add(-QuietRetention)))
		if err != nil {
			return err
		}
		n, _ = res.RowsAffected()
		return nil
	})
	return n, err
}

// Schedules.
func (s *System) RegisterSchedules(module string, sch ...Schedule) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	var errs []error
	for _, c := range sch {
		switch {
		case !strings.HasPrefix(c.Name, module+"."):
			errs = append(errs, fmt.Errorf("schedule %q must start with %q", c.Name, module+"."))
		case s.schedules[c.Name].Name != "":
			errs = append(errs, fmt.Errorf("schedule %q registered twice", c.Name))
		case (c.Every > 0) == (c.At != ""):
			errs = append(errs, fmt.Errorf("schedule %q needs exactly one of Every and At", c.Name))
		case c.At != "" && !validClock(c.At):
			errs = append(errs, fmt.Errorf("schedule %q: At %q is not HH:MM", c.Name, c.At))
		case c.Request == nil:
			errs = append(errs, fmt.Errorf("schedule %q has no Request", c.Name))
		default:
			s.schedules[c.Name] = c
			s.schedList = append(s.schedList, c.Name)
		}
	}
	return errors.Join(errs...)
}

func validClock(v string) bool { _, err := time.Parse("15:04", v); return err == nil && len(v) == 5 }

func (s *System) next(c Schedule, now time.Time) time.Time {
	var t time.Time
	if c.Every > 0 {
		t = now.Add(c.Every)
	} else {
		tt, _ := time.Parse("15:04", c.At)
		local := now.In(s.Location)
		t = time.Date(local.Year(), local.Month(), local.Day(), tt.Hour(), tt.Minute(), 0, 0, s.Location)
		if !t.After(now) {
			t = time.Date(local.Year(), local.Month(), local.Day()+1, tt.Hour(), tt.Minute(), 0, 0, s.Location)
		}
	}
	return t.Add(s.jitter(c.Jitter))
}

func (s *System) schedulerLoop(ctx context.Context) {
	t := time.NewTicker(s.SchedulerPoll)
	defer t.Stop()
	for {
		s.tick("scheduler")
		if err := s.RunSchedules(ctx); err != nil && ctx.Err() == nil {
			s.log.Error("jobs: scheduler", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func (s *System) RunSchedules(ctx context.Context) error {
	s.mu.Lock()
	names := slices.Clone(s.schedList)
	s.mu.Unlock()
	var errs []error
	for _, name := range names {
		errs = append(errs, s.runSchedule(ctx, name))
	}
	return errors.Join(errs...)
}

func (s *System) skipSchedule(ctx context.Context, tx *sqlx.Tx, name string, next db.Time) error {
	_, err := tx.ExecContext(ctx, `UPDATE schedules SET skipped = skipped + 1, last_skipped_at = ?, next_run_at = ? WHERE name = ?`, s.now(), next, name)
	return err
}

func (s *System) runSchedule(ctx context.Context, name string) error {
	s.mu.Lock()
	c := s.schedules[name]
	s.mu.Unlock()
	now := s.Now()
	var row struct {
		Enabled     bool          `db:"enabled"`
		NextRunAt   db.Time       `db:"next_run_at"`
		LastJobID   sql.NullInt64 `db:"last_job_id"`
		LastJobLive bool          `db:"live"`
	}
	err := s.d.R.GetContext(ctx, &row, `
		SELECT enabled, next_run_at, last_job_id,
			EXISTS (SELECT 1 FROM jobs j WHERE j.id = schedules.last_job_id AND j.state IN ('queued', 'running', 'interrupted')) AS live
		FROM schedules WHERE name = ?`, name)
	if errors.Is(err, sql.ErrNoRows) {
		return s.d.Write(ctx, func(tx *sqlx.Tx) error {
			_, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO schedules (name, next_run_at) VALUES (?, ?)`, name, db.At(s.next(c, now)))
			return err
		})
	}
	if err != nil || !row.Enabled || row.NextRunAt.After(now) {
		return err
	}
	next := db.At(s.next(c, now))
	if row.LastJobLive {
		s.log.Info("jobs: schedule skipped, its last job is still active", "schedule", name, "job", row.LastJobID.Int64)
		return s.d.Write(ctx, func(tx *sqlx.Tx) error { return s.skipSchedule(ctx, tx, name, next) })
	}
	req, err := c.Request(ctx)
	if err != nil {
		return fmt.Errorf("schedule %s: %w", name, err)
	}
	req.CreatedBy = ScheduleActor(name)
	err = s.d.Write(ctx, func(tx *sqlx.Tx) error {
		e, err := s.Enqueue(ctx, tx, req)
		if errors.Is(err, ErrSkipped) {
			return s.skipSchedule(ctx, tx, name, next)
		}
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE schedules SET last_run_at = ?, last_job_id = ?, next_run_at = ? WHERE name = ?`, s.now(), e.ID, next, name)
		return err
	})
	if err == nil {
		s.Kick()
	}
	return err
}
