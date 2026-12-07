package jobs_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/jmoiron/sqlx"
	"github.com/tikhonp/shelf/internal/platform/db"
	"github.com/tikhonp/shelf/internal/platform/jobs"
	"github.com/tikhonp/shelf/internal/platform/jobs/jobstest"
)

var bg = context.Background()

func newH(t *testing.T) *jobstest.Harness  { t.Helper(); return jobstest.New(t) }
func nop(context.Context, *jobs.Run) error { return nil }

func reg(t *testing.T, s *jobs.System, types ...jobs.Type) {
	t.Helper()
	if err := s.Register("test", types...); err != nil {
		t.Fatal(err)
	}
}

func simple(name string, run func(context.Context, *jobs.Run) error) jobs.Type {
	return jobs.Type{Name: name, Queue: jobs.QueueLibrary, MaxAttempts: 1, Steps: []jobs.Step{{Name: "run", Run: run}}}
}

func enq(t *testing.T, h *jobstest.Harness, r jobs.Request) jobs.Enqueued {
	t.Helper()
	if r.CreatedBy == "" {
		r.CreatedBy = "admin"
	}
	e, err := h.Sys.EnqueueNow(bg, r)
	if err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	return e
}

func count(t *testing.T, h *jobstest.Harness, query string, args ...any) int {
	t.Helper()
	var n int
	if err := h.DB.R.Get(&n, query, args...); err != nil {
		t.Fatal(err)
	}
	return n
}

func logs(t *testing.T, h *jobstest.Harness, id int64) []string {
	t.Helper()
	var out []string
	if err := h.DB.R.Select(&out, `SELECT text FROM job_log_lines WHERE job_id = ? ORDER BY id`, id); err != nil {
		t.Fatal(err)
	}
	return out
}

type gate struct {
	reached atomic.Int32
	ch      chan struct{}
}

func newGate() *gate     { return &gate{ch: make(chan struct{})} }
func (g *gate) release() { close(g.ch) }

func (g *gate) wait(ctx context.Context) error {
	g.reached.Add(1)
	select {
	case <-g.ch:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func waitInt(t *testing.T, h *jobstest.Harness, what string, f func() int32, want int32) {
	t.Helper()
	h.WaitFor(what, func() bool { return f() >= want })
}

func TestEnqueueAndCoalescing(t *testing.T) {
	t.Run("merge queued and later run_after", func(t *testing.T) {
		h := newH(t)
		reg(t, h.Sys, simple("test.sync", nop), simple("test.b", nop))
		a := enq(t, h, jobs.Request{Type: "test.sync", Payload: map[string]any{"a": 1}, CoalescingKey: "3", Delay: 10 * time.Second})
		b := enq(t, h, jobs.Request{Type: "test.sync", Payload: map[string]any{"b": 2}, CoalescingKey: "3", Delay: 60 * time.Second})
		c := enq(t, h, jobs.Request{Type: "test.sync", CoalescingKey: "3", Delay: 5 * time.Second})
		if a.Merged || !b.Merged || !c.Merged || a.ID != b.ID || a.ID != c.ID {
			t.Fatalf("a=%+v b=%+v c=%+v", a, b, c)
		}
		j, err := h.Sys.Job(bg, a.ID)
		if err != nil {
			t.Fatal(err)
		}
		var p map[string]int
		_ = json.Unmarshal(j.Payload, &p)
		if p["a"] != 1 || p["b"] != 2 || j.Merged != 2 || !j.RunAfter.Equal(h.Clock.Now().Add(60*time.Second)) {
			t.Fatalf("payload=%s merged=%d runAfter=%v", j.Payload, j.Merged, j.RunAfter)
		}
		// Coalescing key is per type.
		other := enq(t, h, jobs.Request{Type: "test.b", CoalescingKey: "3", Delay: time.Minute})
		if other.ID == a.ID || other.Merged || count(t, h, `SELECT count(*) FROM jobs`) != 2 {
			t.Fatalf("merged across types: %+v", other)
		}
	})
	t.Run("follow-up while running", func(t *testing.T) {
		h := newH(t)
		g := newGate()
		reg(t, h.Sys, simple("test.sync", func(ctx context.Context, _ *jobs.Run) error { return g.wait(ctx) }))
		h.Start(h.Sys)
		first := enq(t, h, jobs.Request{Type: "test.sync", CoalescingKey: "3", ResourceKey: "router:3"})
		waitInt(t, h, "first running", g.reached.Load, 1)
		second := enq(t, h, jobs.Request{Type: "test.sync", CoalescingKey: "3", ResourceKey: "router:3"})
		third := enq(t, h, jobs.Request{Type: "test.sync", CoalescingKey: "3", ResourceKey: "router:3"})
		if second.ID == first.ID || second.Merged || third.ID != second.ID || !third.Merged {
			t.Fatalf("second=%+v third=%+v", second, third)
		}
		g.release()
		h.Drain()
		if n := count(t, h, `SELECT count(*) FROM jobs`); n != 2 {
			t.Fatalf("%d jobs", n)
		}
	})
	t.Run("defer absorbs coalesced follow-up", func(t *testing.T) {
		h := newH(t)
		g := newGate()
		var runs atomic.Int32
		reg(t, h.Sys, simple("test.slice", func(ctx context.Context, _ *jobs.Run) error {
			if runs.Add(1) == 1 {
				if err := g.wait(ctx); err != nil {
					return err
				}
				return jobs.Defer(0, "next slice")
			}
			return nil
		}))
		h.Start(h.Sys)
		first := enq(t, h, jobs.Request{Type: "test.slice", Payload: map[string]any{"a": 1}, CoalescingKey: "k", ResourceKey: "r"})
		waitInt(t, h, "first slice", g.reached.Load, 1)
		enq(t, h, jobs.Request{Type: "test.slice", Payload: map[string]any{"b": 2}, CoalescingKey: "k", ResourceKey: "r"})
		g.release()
		h.Drain()
		j, err := h.Sys.Job(bg, first.ID)
		if err != nil || j.State != jobs.Succeeded || count(t, h, `SELECT count(*) FROM jobs`) != 1 {
			t.Fatalf("%+v %v", j, err)
		}
		var p map[string]int
		_ = json.Unmarshal(j.Payload, &p)
		if p["a"] != 1 || p["b"] != 2 || j.Merged != 1 {
			t.Fatalf("payload=%s merged=%d", j.Payload, j.Merged)
		}
	})
	t.Run("skips started jobs and busy resources", func(t *testing.T) {
		h := newH(t)
		reg(t, h.Sys,
			jobs.Type{Name: "test.sync", Queue: jobs.QueueLibrary, MaxAttempts: 2, Backoff: []time.Duration{time.Hour},
				Steps: []jobs.Step{{Name: "run", Run: func(context.Context, *jobs.Run) error { return errors.New("boom") }}}},
			simple("test.check", nop))
		h.Start(h.Sys)
		a := enq(t, h, jobs.Request{Type: "test.sync", CoalescingKey: "k", ResourceKey: "server:12"})
		h.Drain()
		if h.State(a.ID) != jobs.Queued {
			t.Fatalf("state %s", h.State(a.ID))
		}
		if b := enq(t, h, jobs.Request{Type: "test.sync", CoalescingKey: "k"}); b.Merged || b.ID == a.ID {
			t.Fatalf("merged into started job: %+v", b)
		}
		if _, err := h.Sys.EnqueueNow(bg, jobs.Request{Type: "test.check", ResourceKey: "server:12", SkipIfBusy: true, CreatedBy: "system"}); !errors.Is(err, jobs.ErrSkipped) {
			t.Fatalf("SkipIfBusy err = %v", err)
		}
		if _, err := h.Sys.EnqueueNow(bg, jobs.Request{Type: "test.check", ResourceKey: "server:13", SkipIfBusy: true, CreatedBy: "system"}); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("tx rollback, limits, validation, queue choice", func(t *testing.T) {
		h := newH(t)
		reg(t, h.Sys, simple("test.sync", nop))
		boom := errors.New("caller failed")
		if err := h.DB.Write(bg, func(tx *sqlx.Tx) error {
			if _, err := h.Sys.Enqueue(bg, tx, jobs.Request{Type: "test.sync", CreatedBy: "admin"}); err != nil {
				return err
			}
			return boom
		}); !errors.Is(err, boom) || count(t, h, `SELECT count(*) FROM jobs`) != 0 {
			t.Fatalf("rollback failed")
		}
		if err := h.DB.Write(bg, func(tx *sqlx.Tx) error {
			_, err := h.Sys.Enqueue(bg, tx, jobs.Request{Type: "test.sync", CreatedBy: "admin"})
			return err
		}); err != nil || count(t, h, `SELECT count(*) FROM jobs`) != 1 {
			t.Fatalf("commit failed: %v", err)
		}
		if _, err := h.Sys.EnqueueNow(bg, jobs.Request{Type: "test.nope", CreatedBy: "admin"}); !errors.Is(err, jobs.ErrUnknownType) {
			t.Fatalf("unknown type: %v", err)
		}
		if _, err := h.Sys.EnqueueNow(bg, jobs.Request{Type: "test.sync"}); err == nil {
			t.Fatal("missing CreatedBy accepted")
		}
		if _, err := h.Sys.EnqueueNow(bg, jobs.Request{Type: "test.sync", Queue: "nope", CreatedBy: "cli"}); !errors.Is(err, jobs.ErrUnknownQueue) {
			t.Fatalf("unknown queue: %v", err)
		}
		big := strings.Repeat("x", 70<<10)
		if _, err := h.Sys.EnqueueNow(bg, jobs.Request{Type: "test.sync", Payload: map[string]string{"v": big}, CreatedBy: "admin"}); !errors.Is(err, jobs.ErrPayloadTooLarge) {
			t.Fatalf("oversize: %v", err)
		}
		half := strings.Repeat("y", 40<<10)
		m := enq(t, h, jobs.Request{Type: "test.sync", Payload: map[string]string{"a": half}, CoalescingKey: "big", Delay: time.Minute})
		if _, err := h.Sys.EnqueueNow(bg, jobs.Request{Type: "test.sync", Payload: map[string]string{"b": half}, CoalescingKey: "big", Delay: time.Minute, CreatedBy: "admin"}); !errors.Is(err, jobs.ErrPayloadTooLarge) {
			t.Fatalf("merge oversize: %v", err)
		}
		if j, _ := h.Sys.Job(bg, m.ID); j.Merged != 0 || strings.Contains(string(j.Payload), `"b"`) {
			t.Fatal("queued job mutated on failed merge")
		}

		q := enq(t, h, jobs.Request{Type: "test.sync", Queue: jobs.QueueQobuz})
		d := enq(t, h, jobs.Request{Type: "test.sync"})
		if ja, _ := h.Sys.Job(bg, q.ID); ja.Queue != jobs.QueueQobuz {
			t.Fatalf("queue %s", ja.Queue)
		}
		if jb, _ := h.Sys.Job(bg, d.ID); jb.Queue != jobs.QueueLibrary {
			t.Fatalf("default queue %s", jb.Queue)
		}
		if err := h.Sys.Cancel(bg, q.ID, "cli"); err != nil {
			t.Fatal(err)
		}
		id, err := h.Sys.Retry(bg, q.ID, "cli")
		if err != nil {
			t.Fatal(err)
		}
		if jr, _ := h.Sys.Job(bg, id); jr.Queue != jobs.QueueQobuz {
			t.Fatalf("retry queue %s", jr.Queue)
		}
	})
}

func TestLogger(t *testing.T) {
	runLogJob := func(t *testing.T, step func(*jobs.Run), secrets map[string]string) (int64, []string) {
		t.Helper()
		h := newH(t)
		reg(t, h.Sys, simple("test.log", func(_ context.Context, r *jobs.Run) error {
			for _, v := range secrets {
				r.Log().Redact(v)
			}
			step(r)
			return nil
		}))
		h.Start(h.Sys)
		e := enq(t, h, jobs.Request{Type: "test.log"})
		h.Drain()
		if st := h.State(e.ID); st != jobs.Succeeded {
			t.Fatalf("state %s", st)
		}
		return e.ID, logs(t, h, e.ID)
	}

	t.Run("redacts raw, escaped, across truncation, and splits writer", func(t *testing.T) {
		uuid := "3f6c1c0e-8c1d-4c57-9a0e-52d1f0b6a111"
		escSecret := "a b&c=d"
		cutSecret := "SECRETSECRETSECRETSECRET"
		_, lines := runLogJob(t, func(r *jobs.Run) {
			r.Log().Redact(uuid)
			r.Log().Info("logging in with %s", "hunter2-root-password")
			r.Log().Info("client id %s", uuid)
			r.Log().Info("link /s/%s ok", "tok_ABCDEF123")
			r.Log().Info("GET /x?p=%s", url.QueryEscape(escSecret))
			r.Log().Info("raw %s", escSecret)
			r.Log().Info("%s", strings.Repeat("x", 5000))
			r.Log().Info("%s%s%s", strings.Repeat("a", 3990), cutSecret, strings.Repeat("b", 100))
			w := r.Log().Writer("info")
			_, _ = fmt.Fprint(w, "one\ntw")
			_, _ = fmt.Fprint(w, "o\r\nthree")
			_ = w.Close()
		}, map[string]string{"root_password": "hunter2-root-password", "token": "tok_ABCDEF123", "esc": escSecret, "cut": cutSecret})

		all := strings.Join(lines, "\n")
		for _, s := range []string{"hunter2", uuid, "tok_ABCDEF", "SECRET"} {
			if strings.Contains(all, s) {
				t.Fatalf("%q leaked: %s", s, all)
			}
		}
		for _, want := range []string{"logging in with •••", "link /s/••• ok", "GET /x?p=•••", "raw •••"} {
			if !slices.Contains(lines, want) {
				t.Fatalf("missing %q in %q", want, lines)
			}
		}
		n := len(lines)
		if lines[n-3] != "one" || lines[n-2] != "two" || lines[n-1] != "three" {
			t.Fatalf("writer lines: %q", lines[n-3:])
		}
		long := lines[n-5]
		if utf8.RuneCountInString(long) != 4000+len([]rune("… (truncated)")) || !strings.HasSuffix(long, "… (truncated)") {
			t.Fatalf("truncated len=%d", utf8.RuneCountInString(long))
		}
		if !strings.Contains(lines[n-4], "•••") {
			t.Fatalf("cut secret not redacted")
		}
	})
	t.Run("head tail marker and no marker under limit", func(t *testing.T) {
		h := newH(t)
		reg(t, h.Sys,
			simple("test.big", func(_ context.Context, r *jobs.Run) error {
				for i := 1; i <= 14999; i++ {
					r.Log().Info("line %d", i)
				}
				return nil
			}),
			simple("test.med", func(_ context.Context, r *jobs.Run) error {
				for i := 1; i <= 6000; i++ {
					r.Log().Info("line %d", i)
				}
				return nil
			}))
		h.Start(h.Sys)
		e := enq(t, h, jobs.Request{Type: "test.big"})
		m := enq(t, h, jobs.Request{Type: "test.med"})
		h.Drain()
		if j, _ := h.Sys.Job(bg, e.ID); j.LogDropped != 5000 {
			t.Fatalf("dropped %d", j.LogDropped)
		}
		var kept []struct {
			ID    int64  `db:"id"`
			Level string `db:"level"`
			Text  string `db:"text"`
		}
		if err := h.DB.R.Select(&kept, `SELECT id, level, text FROM job_log_lines WHERE job_id = ? ORDER BY id`, e.ID); err != nil {
			t.Fatal(err)
		}
		if len(kept) != 10001 || kept[0].Level != "step" || kept[1].Text != "line 1" || kept[4999].Text != "line 4999" ||
			kept[5000].Level != "marker" || kept[5000].Text != "… 5000 lines dropped …" ||
			kept[5001].Text != "line 10000" || kept[10000].Text != "line 14999" {
			t.Fatalf("unexpected head/tail/marker: len=%d", len(kept))
		}
		for i := 1; i < len(kept); i++ {
			if kept[i].ID <= kept[i-1].ID {
				t.Fatal("non-monotonic line ids")
			}
		}
		if tail, err := h.Sys.LogTail(bg, e.ID, 3); err != nil || len(tail) != 3 || tail[2].Text != "line 14999" {
			t.Fatalf("%+v %v", tail, err)
		}
		medLines, err := h.Sys.LogAfter(bg, m.ID, 0, 20000)
		if err != nil {
			t.Fatal(err)
		}
		for _, l := range medLines {
			if l.Level == "marker" {
				t.Fatal("marker without drop")
			}
		}
	})
}

func TestBusyAndHolding(t *testing.T) {
	h := newH(t)
	g := newGate()
	reg(t, h.Sys, simple("test.hold", func(ctx context.Context, _ *jobs.Run) error { return g.wait(ctx) }))
	h.Start(h.Sys)
	busy := func() bool {
		t.Helper()
		b, err := h.Sys.Busy(bg, "server:7")
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	if busy() {
		t.Fatal("busy with no job")
	}
	enq(t, h, jobs.Request{Type: "test.hold", ResourceKey: "server:7", Delay: time.Hour})
	if busy() {
		t.Fatal("queued job marked busy")
	}
	enq(t, h, jobs.Request{Type: "test.hold", ResourceKey: "server:7"})
	enq(t, h, jobs.Request{Type: "test.hold", ResourceKey: "server:8"})
	waitInt(t, h, "job running", g.reached.Load, 1)
	if !busy() {
		t.Fatal("running job not busy")
	}
	if b, _ := h.Sys.Busy(bg, "server:8"); b {
		t.Fatal("other key busy")
	}
	held, err := h.Sys.Holding(bg, "server:7")
	if err != nil || len(held) != 2 || held[0].State != jobs.Queued || held[1].State != jobs.Running || held[0].Type != "test.hold" {
		t.Fatalf("held: %+v %v", held, err)
	}
	if none, _ := h.Sys.Holding(bg, "server:9"); len(none) != 0 {
		t.Fatalf("other key: %+v", none)
	}
	g.release()
	h.WaitFor("key free", func() bool { return !busy() })
}

func TestRetention(t *testing.T) {
	const day = 24 * time.Hour
	finished := func(t *testing.T, h *jobstest.Harness, typ, state string, d time.Duration, attempt int) int64 {
		t.Helper()
		e := enq(t, h, jobs.Request{Type: typ})
		if _, err := h.DB.W.Exec(`UPDATE jobs SET state = ?, finished_at = ?, attempt = ? WHERE id = ?`, state, db.At(h.Clock.Now().Add(-d)), attempt, e.ID); err != nil {
			t.Fatal(err)
		}
		return e.ID
	}
	exists := func(t *testing.T, h *jobstest.Harness, id int64) bool {
		return count(t, h, `SELECT count(*) FROM jobs WHERE id = ?`, id) == 1
	}

	t.Run("failed kept longer and quiet pruned after a day", func(t *testing.T) {
		h := newH(t)
		q := simple("test.check", nop)
		q.Quiet = true
		reg(t, h.Sys, q, simple("test.sync", nop))

		failed31 := finished(t, h, "test.sync", "failed", 31*day, 1)
		ok31 := finished(t, h, "test.sync", "succeeded", 31*day, 1)
		failed91 := finished(t, h, "test.sync", "failed", 91*day, 1)
		ok29 := finished(t, h, "test.sync", "succeeded", 29*day, 1)
		clean := finished(t, h, "test.check", "succeeded", 25*time.Hour, 1)
		fresh := finished(t, h, "test.check", "succeeded", 23*time.Hour, 1)
		failedQ := finished(t, h, "test.check", "failed", 25*time.Hour, 1)
		retriedQ := finished(t, h, "test.check", "succeeded", 25*time.Hour, 2)
		cancelledQ := finished(t, h, "test.check", "cancelled", 25*time.Hour, 0)
		loud := finished(t, h, "test.sync", "succeeded", 25*time.Hour, 1)
		if _, err := h.DB.W.Exec(`INSERT INTO job_log_lines (job_id, seq, time, level, attempt, text) VALUES (?, 1, ?, 'info', 1, 'x')`, ok31, db.At(h.Clock.Now().Add(-31*day))); err != nil {
			t.Fatal(err)
		}

		n, err := h.Sys.PruneJobs(bg)
		if err != nil || n != 3 {
			t.Fatalf("removed %d, %v", n, err)
		}
		for _, gone := range []int64{ok31, failed91, clean} {
			if exists(t, h, gone) {
				t.Fatalf("job %d should be pruned", gone)
			}
		}
		for _, kept := range []int64{failed31, ok29, fresh, failedQ, retriedQ, cancelledQ, loud} {
			if !exists(t, h, kept) {
				t.Fatalf("job %d should be kept", kept)
			}
		}
		if count(t, h, `SELECT count(*) FROM job_log_lines WHERE job_id = ?`, ok31) != 0 ||
			count(t, h, `SELECT count(*) FROM job_steps WHERE job_id = ?`, ok31) != 0 {
			t.Fatal("children outlived pruned job")
		}
	})
	t.Run("platform retention job runs", func(t *testing.T) {
		h := newH(t)
		types, schedules := h.Sys.PlatformTypes()
		if err := h.Sys.Register("platform", types...); err != nil {
			t.Fatal(err)
		}
		if err := h.Sys.RegisterSchedules("platform", schedules...); err != nil {
			t.Fatal(err)
		}
		h.Start(h.Sys)
		e := enq(t, h, jobs.Request{Type: "platform.retention"})
		h.Drain()
		if h.State(e.ID) != jobs.Succeeded {
			t.Fatalf("state %s", h.State(e.ID))
		}
	})
}

func TestSchedules(t *testing.T) {
	scheduled := func(t *testing.T, h *jobstest.Harness, c jobs.Schedule) {
		t.Helper()
		reg(t, h.Sys, simple("test.round", nop))
		if c.Name == "" {
			c.Name = "test.round"
		}
		c.Request = func(context.Context) (jobs.Request, error) { return jobs.Request{Type: "test.round"}, nil }
		if err := h.Sys.RegisterSchedules("test", c); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("no overlap and missed runs once", func(t *testing.T) {
		h := newH(t)
		scheduled(t, h, jobs.Schedule{Every: time.Hour})
		run := func() {
			t.Helper()
			if err := h.Sys.RunSchedules(bg); err != nil {
				t.Fatal(err)
			}
		}
		run()
		h.Clock.Advance(time.Hour + time.Minute)
		run()
		if count(t, h, `SELECT count(*) FROM jobs`) != 1 {
			t.Fatal("not enqueued")
		}
		h.Clock.Advance(time.Hour)
		run()
		if count(t, h, `SELECT count(*) FROM jobs`) != 1 {
			t.Fatal("schedule overlapped")
		}
		var s struct {
			Skipped int     `db:"skipped"`
			At      *string `db:"last_skipped_at"`
		}
		if err := h.DB.R.Get(&s, `SELECT skipped, last_skipped_at FROM schedules WHERE name = 'test.round'`); err != nil || s.Skipped != 1 || s.At == nil {
			t.Fatalf("%+v %v", s, err)
		}

		h2 := newH(t)
		scheduled(t, h2, jobs.Schedule{Every: time.Hour})
		_ = h2.Sys.RunSchedules(bg)
		h2.Clock.Advance(10 * time.Hour)
		_ = h2.Sys.RunSchedules(bg)
		_ = h2.Sys.RunSchedules(bg)
		if count(t, h2, `SELECT count(*) FROM jobs`) != 1 {
			t.Fatal("missed schedule ran more than once")
		}
		var next string
		_ = h2.DB.R.Get(&next, `SELECT next_run_at FROM schedules WHERE name = 'test.round'`)
		if want := h2.Clock.Now().Add(time.Hour).UTC().Format("2006-01-02T15:04:05.000Z"); next != want {
			t.Fatalf("next %s, want %s", next, want)
		}
	})
	t.Run("next run arithmetic and DST", func(t *testing.T) {
		h := newH(t)
		set := func(tz string) {
			loc, err := time.LoadLocation(tz)
			if err != nil {
				t.Fatal(err)
			}
			h.Sys.Location = loc
		}
		h.Sys.SetJitter(func(m time.Duration) time.Duration { return m / 2 })
		now := time.Date(2026, 3, 10, 12, 0, 0, 0, time.UTC)
		if got := h.Sys.NextRun(jobs.Schedule{Every: 5 * time.Minute}, now); !got.Equal(now.Add(5 * time.Minute)) {
			t.Fatalf("interval: %v", got)
		}
		if got := h.Sys.NextRun(jobs.Schedule{Every: 5 * time.Minute, Jitter: 20 * time.Second}, now); !got.Equal(now.Add(5*time.Minute + 10*time.Second)) {
			t.Fatalf("jitter: %v", got)
		}
		set("Europe/Moscow")
		if got := h.Sys.NextRun(jobs.Schedule{At: "03:30"}, now); !got.Equal(time.Date(2026, 3, 11, 0, 30, 0, 0, time.UTC)) {
			t.Fatalf("Moscow: %v", got)
		}
		early := time.Date(2026, 3, 10, 20, 0, 0, 0, time.UTC)
		if got := h.Sys.NextRun(jobs.Schedule{At: "23:30"}, early); !got.Equal(time.Date(2026, 3, 10, 20, 30, 0, 0, time.UTC)) {
			t.Fatalf("later today: %v", got)
		}
		set("Europe/Berlin")
		before := time.Date(2026, 3, 28, 12, 0, 0, 0, time.UTC)
		if got := h.Sys.NextRun(jobs.Schedule{At: "03:30"}, before); !got.Equal(time.Date(2026, 3, 29, 1, 30, 0, 0, time.UTC)) {
			t.Fatalf("Berlin DST: %v", got)
		}
	})
	t.Run("scheduler loop", func(t *testing.T) {
		h := newH(t)
		scheduled(t, h, jobs.Schedule{Every: time.Hour})
		h.Start(h.Sys)
		h.WaitFor("schedule row", func() bool { return count(t, h, `SELECT count(*) FROM schedules`) == 1 })
		h.Clock.Advance(2 * time.Hour)
		h.WaitFor("scheduled job", func() bool {
			return count(t, h, `SELECT count(*) FROM jobs WHERE state = 'succeeded' AND created_by = 'schedule:test.round'`) == 1
		})
	})
}
