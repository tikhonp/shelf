// Package navidrome is the library module. It asks Navidrome to scan after
// downloads end, follows the scan, and serves /api/library/scan.
package navidrome

import (
	"context"
	"errors"
	"io/fs"
	"log/slog"
	"net/http"
	"time"

	"github.com/labstack/echo/v5"
	"github.com/tikhonp/shelf/internal/platform/config"
	"github.com/tikhonp/shelf/internal/platform/hub"
	"github.com/tikhonp/shelf/internal/platform/jobs"
	"github.com/tikhonp/shelf/internal/platform/module"
	"github.com/tikhonp/shelf/internal/source"
)

const (
	Name            = "navidrome"
	Topic           = "scan"
	JobType         = "navidrome.scan"
	scanKey         = "scan"
	DeferFor        = 30 * time.Second
	PollEvery       = 10 * time.Second
	RetryAfter      = time.Minute
	requestTimeout  = 10 * time.Second
	statusTimeout   = 5 * time.Second
	maxPollFailures = 30
	maxFailures     = 10

	textOff       = "Navidrome is not set up in Shelf"
	textNoAnswer  = "Navidrome does not answer"
	textRefusedAs = "Navidrome refused: "
)

var ErrOff = errors.New("navidrome: not set up")

type Module struct {
	PollEvery  time.Duration
	DeferFor   time.Duration
	RetryAfter time.Duration

	cfg    config.Navidrome
	lib    source.Library
	client *Client
	jobs   *jobs.System
	hub    *hub.Hub
	log    *slog.Logger
	wake   chan struct{}
}

func New() *Module {
	return &Module{PollEvery: PollEvery, DeferFor: DeferFor, RetryAfter: RetryAfter, wake: make(chan struct{}, 1)}
}

func (*Module) Name() string               { return Name }
func (*Module) Migrations() fs.FS          { return nil }
func (*Module) Schedules() []jobs.Schedule { return nil }
func (m *Module) Enabled() bool            { return m.lib != nil }

func (m *Module) Init(d module.Deps) error {
	m.cfg, m.jobs, m.hub, m.log = d.Cfg.Navidrome, d.Jobs, d.Hub, d.Log
	if m.cfg.Enabled() {
		m.client = NewClient(m.cfg.URL, m.cfg.User, m.cfg.Password, &http.Client{Timeout: requestTimeout})
		m.lib = m.client
	}
	return nil
}

func (m *Module) Routes(api *echo.Group) {
	api.GET("/library/scan", m.getScan)
	api.POST("/library/scan", m.postScan)
}

func (m *Module) JobTypes() []jobs.Type {
	return []jobs.Type{{
		Name: JobType, Queue: jobs.QueueLibrary, MaxAttempts: 1,
		Steps: []jobs.Step{{Name: "scan", Run: m.scan}},
	}}
}

type Event struct {
	Scanning bool       `json:"scanning"`
	Count    int        `json:"count"`
	LastScan *time.Time `json:"last_scan"`
}

func event(st source.ScanStatus) Event {
	e := Event{Scanning: st.Scanning, Count: st.Count}
	if !st.LastScan.IsZero() {
		t := st.LastScan
		e.LastScan = &t
	}
	return e
}

func (m *Module) publish(st source.ScanStatus) { m.hub.Publish(Topic, event(st)) }

type ScanJSON struct {
	Event
	Enabled   bool   `json:"enabled"`
	OK        bool   `json:"ok"`
	Message   string `json:"message"`
	Address   string `json:"address"`
	LatencyMS int64  `json:"latency_ms"`
}

type ScanQueuedJSON struct {
	JobID int64 `json:"job_id"`
}

func (m *Module) getScan(c *echo.Context) error {
	if !m.Enabled() {
		return c.JSON(http.StatusOK, ScanJSON{Message: textOff})
	}
	ctx, cancel := context.WithTimeout(c.Request().Context(), statusTimeout)
	defer cancel()
	start := time.Now()
	st, err := m.lib.ScanStatus(ctx)
	out := ScanJSON{Enabled: true, Address: m.cfg.URL.Host, LatencyMS: time.Since(start).Milliseconds()}
	if err != nil {
		if c.Request().Context().Err() != nil {
			return nil
		}
		m.log.Warn("navidrome: scan status", "error", err)
		out.Message = textNoAnswer
		var se *SubsonicError
		if errors.As(err, &se) {
			out.Message = textRefusedAs + se.Message
		}
		return c.JSON(http.StatusOK, out)
	}
	if st.Scanning {
		m.follow()
	}
	out.Event, out.OK = event(st), true
	return c.JSON(http.StatusOK, out)
}

func (m *Module) postScan(c *echo.Context) error {
	if !m.Enabled() {
		return echo.NewHTTPError(http.StatusUnprocessableEntity, textOff)
	}
	id, err := m.ScanNow(c.Request().Context(), "web")
	if err != nil {
		return err
	}
	return c.JSON(http.StatusAccepted, ScanQueuedJSON{JobID: id})
}

func (m *Module) Config(ctx context.Context) (Config, error) {
	if m.client == nil {
		return Config{}, ErrOff
	}
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	return m.client.Config(ctx)
}

func (m *Module) RemoveMissing(ctx context.Context, folder string) (Missing, error) {
	if m.client == nil {
		return Missing{}, ErrOff
	}
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	return m.client.RemoveMissing(ctx, folder)
}

func (m *Module) RequestScan(ctx context.Context) error { return m.RequestScanFor(ctx, "downloads") }

func (m *Module) RequestScanFor(ctx context.Context, by string) error {
	if !m.Enabled() {
		return nil
	}
	_, err := m.jobs.EnqueueNow(ctx, jobs.Request{
		Type: JobType, CoalescingKey: scanKey, Delay: m.cfg.ScanDelay, CreatedBy: by,
	})
	return err
}

func (m *Module) ScanNow(ctx context.Context, by string) (int64, error) {
	e, err := m.jobs.EnqueueNow(ctx, jobs.Request{Type: JobType, CoalescingKey: scanKey, CreatedBy: by})
	if err != nil {
		return 0, err
	}
	if e.Merged {
		if err := m.jobs.RunNow(ctx, e.ID); err != nil && !errors.Is(err, jobs.ErrNotActive) {
			return 0, err
		}
		m.jobs.Kick()
	}
	return e.ID, nil
}

type scanPayload struct {
	Failures int `json:"failures,omitempty"`
}

func (m *Module) scan(ctx context.Context, r *jobs.Run) error {
	if !m.Enabled() {
		r.Log().Info("%s", textOff)
		return nil
	}
	st, err := m.lib.ScanStatus(ctx)
	if err != nil {
		return m.failed(ctx, r, err)
	}
	if st.Scanning {
		m.follow()
		r.Log().Info("Navidrome is already scanning; trying again in %s", m.DeferFor)
		return jobs.Defer(m.DeferFor, "Navidrome is already scanning")
	}
	if err := m.lib.StartScan(ctx); err != nil {
		return m.failed(ctx, r, err)
	}
	r.Log().Info("Navidrome started a scan")
	st.Scanning = true
	m.publish(st)
	m.follow()
	return nil
}

func (m *Module) failed(ctx context.Context, r *jobs.Run, err error) error {
	if ctx.Err() != nil {
		return err
	}
	var se *SubsonicError
	if errors.As(err, &se) {
		return jobs.Permanent(err)
	}
	var p scanPayload
	if perr := r.Payload(&p); perr != nil {
		return jobs.Permanent(perr)
	}
	if p.Failures++; p.Failures >= maxFailures {
		return jobs.Permanent(err)
	}
	if serr := r.SavePayload(ctx, p); serr != nil {
		return serr
	}
	r.Log().Warn("Navidrome did not answer, trying again in %s: %v", m.RetryAfter, err)
	return jobs.Defer(m.RetryAfter, "Navidrome did not answer")
}

func (m *Module) follow() {
	select {
	case m.wake <- struct{}{}:
	default:
	}
}

func (m *Module) Run(ctx context.Context) error {
	if !m.Enabled() {
		return nil
	}
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-m.wake:
		}
		m.poll(ctx)
	}
}

func (m *Module) poll(ctx context.Context) {
	t := time.NewTicker(m.PollEvery)
	defer t.Stop()
	failures := 0
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		st, err := m.lib.ScanStatus(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			if failures++; failures >= maxPollFailures {
				m.log.Warn("navidrome: stopped following the scan", "error", err)
				return
			}
			continue
		}
		failures = 0
		if st.Scanning {
			continue
		}
		select {
		case <-m.wake:
		default:
		}
		m.publish(st)
		return
	}
}
