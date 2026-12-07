// Package platform builds what every module uses: configuration, the
// database, migrations, the jobs system, the event hub, the source registry
// and the HTTP listener.
package platform

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/labstack/echo/v5"
	"github.com/tikhonp/shelf/internal/platform/auth"
	"github.com/tikhonp/shelf/internal/platform/backup"
	"github.com/tikhonp/shelf/internal/platform/config"
	"github.com/tikhonp/shelf/internal/platform/db"
	"github.com/tikhonp/shelf/internal/platform/httpx"
	"github.com/tikhonp/shelf/internal/platform/hub"
	"github.com/tikhonp/shelf/internal/platform/jobs"
	"github.com/tikhonp/shelf/internal/platform/migrations"
	"github.com/tikhonp/shelf/internal/platform/module"
	"github.com/tikhonp/shelf/internal/platform/obs"
	"github.com/tikhonp/shelf/internal/platform/ui"
	"github.com/tikhonp/shelf/internal/platform/web"
	"github.com/tikhonp/shelf/internal/source"
)

const (
	Name         = "platform"
	AgentsModule = "agents"
)

var eventTopics = []string{"download", "scan", "source", "library", "change", "run", "suggestions", "inbox"}

type App struct {
	Auth           *auth.Service
	Cfg            *config.Config
	Log            *slog.Logger
	DB             *db.DB
	Jobs           *jobs.System
	Hub            *hub.Hub
	Sources        *source.Registry
	Backup         *backup.Service
	UI             fs.FS
	EventKeepAlive time.Duration
	Modules        []module.Module

	closing     chan struct{}
	closeOnce   sync.Once
	routeOwners map[string]string
}

func (a *App) RouteOwners() map[string]string { return maps.Clone(a.routeOwners) }

func Open(cfg *config.Config, log *slog.Logger, modules ...module.Module) (*App, error) {
	all := append([]module.Module{core{}}, modules...)
	if err := module.Validate(all); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(cfg.DataDir, 0o700); err != nil {
		return nil, fmt.Errorf("data directory: %w", err)
	}
	d, err := db.Open(cfg.DatabasePath())
	if err != nil {
		return nil, err
	}
	a := &App{
		Cfg: cfg, Log: log, DB: d, UI: ui.Dist, EventKeepAlive: web.KeepAlive, Modules: all,
		Jobs: jobs.New(d, cfg.TZ, log), Hub: hub.New(), Sources: source.NewRegistry(), closing: make(chan struct{}),
	}
	origin := ""
	if cfg.PublicURL != nil {
		origin = cfg.PublicURL.Scheme + "://" + cfg.PublicURL.Host
	}
	a.Auth, err = auth.New(d, cfg.AuthProvider == "simple", origin)
	if err != nil {
		_ = d.Close()
		return nil, err
	}
	a.Auth.SetupUI = cfg.AuthSetupUI
	a.Backup = backup.New(d, cfg.DataDir, cfg.TZ, log)
	if err := a.register(); err != nil {
		_ = d.Close()
		return nil, err
	}
	return a, nil
}

func (a *App) register() error {
	types, schedules := a.Jobs.PlatformTypes()
	errs := []error{
		a.Jobs.Register(Name, append(types, a.Backup.JobType())...),
		a.Jobs.RegisterSchedules(Name, append(schedules, a.Backup.Schedule())...),
	}
	deps := module.Deps{Cfg: a.Cfg, Log: a.Log, DB: a.DB, Jobs: a.Jobs, Hub: a.Hub, Sources: a.Sources, Accounts: a.Auth, Closing: a.closing}
	for _, m := range a.Modules {
		if in, ok := m.(module.Initializer); ok {
			if err := in.Init(deps); err != nil {
				return fmt.Errorf("init %s: %w", m.Name(), err)
			}
		}
	}
	for _, m := range a.Modules {
		if jd, ok := m.(module.JobDeclarer); ok {
			errs = append(errs, a.Jobs.Register(m.Name(), jd.JobTypes()...), a.Jobs.RegisterSchedules(m.Name(), jd.Schedules()...))
		}
		if sd, ok := m.(module.SourceDeclarer); ok {
			for _, s := range sd.Sources() {
				errs = append(errs, a.Sources.Add(s))
			}
		}
	}
	return errors.Join(errs...)
}

func (a *App) Module(name string) (module.Module, bool) {
	for _, m := range a.Modules {
		if m.Name() == name {
			return m, true
		}
	}
	return nil, false
}

func (a *App) Migrate(ctx context.Context) error {
	if err := db.MigrateUp(ctx, a.DB, a.Log, a.migrationSources()...); err != nil {
		return err
	}
	for _, m := range a.Modules {
		if mg, ok := m.(module.Migrated); ok {
			if err := mg.AfterMigrate(ctx); err != nil {
				return fmt.Errorf("after migrate %s: %w", m.Name(), err)
			}
		}
	}
	return nil
}

func (a *App) migrationSources() []db.MigrationSource {
	out := make([]db.MigrationSource, len(a.Modules))
	for i, m := range a.Modules {
		out[i] = m
	}
	return out
}

func (a *App) MigrationStatus(ctx context.Context) ([]db.MigrationStatus, error) {
	return db.Status(ctx, a.DB, a.migrationSources()...)
}

func (a *App) Health(ctx context.Context) error {
	if err := a.DB.Ping(ctx); err != nil {
		return err
	}
	return a.Jobs.Health()
}

func (a *App) HTTP() *echo.Echo {
	limits := map[string]int64{}
	for _, m := range a.Modules {
		if bl, ok := m.(module.BodyLimiter); ok {
			maps.Copy(limits, bl.BodyLimits())
		}
	}
	e := httpx.New(httpx.Options{Log: a.Log, PublicURL: a.Cfg.PublicURL, IPHeader: a.Cfg.IPHeader, Health: a.Health, BodyLimits: limits})
	e.Use(a.Auth.Middleware)
	api := e.Group("/api")
	a.Auth.Routes(api)
	api.GET("/version", version)
	api.GET("/events", a.events)
	owners := map[string]string{}
	claim := func(owner string) {
		for _, r := range e.Router().Routes() {
			key := r.Method + " " + r.Path
			if _, ok := owners[key]; !ok {
				owners[key] = owner
			}
		}
	}
	claim(Name)
	for _, m := range a.Modules {
		if rd, ok := m.(module.RouteDeclarer); ok {
			rd.Routes(api)
			claim(m.Name())
		}
	}
	for key, owner := range owners {
		_, path, _ := strings.Cut(key, " ")
		if auth.AgentPath(path) && owner != AgentsModule {
			panic(fmt.Sprintf("module %s registers %s, which only the %s module may serve", owner, key, AgentsModule))
		}
	}
	a.routeOwners = owners
	api.Any("/*", func(*echo.Context) error { return echo.ErrNotFound })
	spa := ui.Handler(a.UI)
	e.GET("/*", spa)
	e.HEAD("/*", spa)
	return e
}

type VersionBody struct {
	Version string `json:"version"`
}

func version(c *echo.Context) error {
	return c.JSON(http.StatusOK, VersionBody{Version: obs.AppVersion})
}

func (a *App) events(c *echo.Context) error {
	ch, stop := a.Hub.Subscribe(eventTopics...)
	defer stop()
	st, err := web.OpenStream(c)
	if err != nil {
		return nil
	}
	interval := a.EventKeepAlive
	if interval <= 0 {
		interval = web.KeepAlive
	}
	keep := time.NewTicker(interval)
	defer keep.Stop()
	ctx := c.Request().Context()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-a.closing:
			return nil
		case e, ok := <-ch:
			if !ok || st.Send(e.Topic, "", e.Data) != nil {
				return nil
			}
		case <-keep.C:
			if st.Ping() != nil {
				return nil
			}
		}
	}
}

func (a *App) Serve(ctx context.Context, onListen func(net.Addr)) error {
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	n, err := a.Auth.StartServe(ctx)
	if err != nil {
		return err
	}
	if n > 0 {
		a.Log.Info("disabled authentication cleared sessions", "count", n)
	}
	authDone := make(chan struct{})
	go func() { defer close(authDone); a.Auth.Run(ctx) }()
	jobsDone := make(chan error, 1)
	go func() { jobsDone <- a.Jobs.Start(ctx) }()
	go func() { <-ctx.Done(); a.closeStreams() }()
	runners := a.startRunners(ctx)
	httpErr := httpx.Run(ctx, a.HTTP(), a.Cfg.HTTPAddr, onListen)
	stop()
	err = errors.Join(httpErr, <-jobsDone)
	runners.Wait()
	<-authDone
	return err
}

func (a *App) startRunners(ctx context.Context) *sync.WaitGroup {
	var wg sync.WaitGroup
	for _, m := range a.Modules {
		if r, ok := m.(module.Runner); ok {
			wg.Go(func() {
				if err := r.Run(ctx); err != nil && ctx.Err() == nil {
					a.Log.Error("module stopped", "module", m.Name(), "error", err)
				}
			})
		}
	}
	return &wg
}

func (a *App) closeStreams() { a.closeOnce.Do(func() { close(a.closing) }) }
func (a *App) Close() error  { return a.DB.Close() }

var _ module.Accounts = (*auth.Service)(nil)

type core struct{}

func (core) Name() string      { return Name }
func (core) Migrations() fs.FS { return migrations.FS }
