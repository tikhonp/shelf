// Package db opens shelf's SQLite database in WAL mode with a single writer,
// a read-only pool, fixed-width UTC times, and per-module Goose migrations.
package db

import (
	"context"
	"database/sql/driver"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/url"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/pressly/goose/v3"
	"golang.org/x/text/cases"
	"modernc.org/sqlite"
)

func init() {
	sqlite.MustRegisterDeterministicScalarFunction("shelf_fold", 1, func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
		switch v := args[0].(type) {
		case string:
			return Fold(v), nil
		case []byte:
			return Fold(string(v)), nil
		default:
			return nil, nil
		}
	})
}

var (
	caseFold   = cases.Fold()
	clearASCII = func() func(string) string {
		// Keep this punctuation map in sync with internal/modules/library/tagio/navidrome.go (clearASCII).
		var pairs []string
		for ascii, from := range map[string]string{"'": "‘’‛′", `"`: "＂〃ˮײ᳓″‶˶ʺ“”˝‟", "-": "‐–—−―"} {
			for _, r := range from {
				pairs = append(pairs, string(r), ascii)
			}
		}
		return strings.NewReplacer(pairs...).Replace
	}()
)

// Fold applies Unicode case folding and normalizes typographic quotes and dashes to ASCII.
func Fold(s string) string {
	upper := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 0x80 {
			return clearASCII(caseFold.String(s))
		}
		if c >= 'A' && c <= 'Z' {
			upper = true
		}
	}
	if !upper {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		b.WriteByte(c)
	}
	return b.String()
}

// SearchTerms folds a search query and splits it into at most 20 unique terms.
func SearchTerms(q string) []string {
	terms := strings.Fields(Fold(q))
	if len(terms) > 20 {
		terms = terms[:20]
	}
	out := terms[:0]
	for _, t := range terms {
		if !slices.Contains(out, t) {
			out = append(out, t)
		}
	}
	return out
}

const (
	ReadPoolSize = 4
	TimeLayout   = "2006-01-02T15:04:05.000Z"
	pragmas      = "&_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)&_pragma=synchronous(NORMAL)&_pragma=cache_size(-16000)&_pragma=temp_store(MEMORY)"
)

type DB struct {
	W, R *sqlx.DB
	path string
}

func DSN(path string) string {
	return "file:" + (&url.URL{Path: path}).EscapedPath() + "?_pragma=journal_mode(WAL)" + pragmas + "&_txlock=immediate"
}

func readDSN(path string) string {
	return "file:" + (&url.URL{Path: path}).EscapedPath() + "?_pragma=query_only(1)" + pragmas
}

func Open(path string) (*DB, error) {
	w, err := sqlx.Open("sqlite", DSN(path))
	if err != nil {
		return nil, fmt.Errorf("open sqlite %s: %w", path, err)
	}
	w.SetMaxOpenConns(1)
	w.SetMaxIdleConns(1)
	w.SetConnMaxLifetime(0)
	w.SetConnMaxIdleTime(0)
	if err := w.Ping(); err != nil {
		_ = w.Close()
		return nil, fmt.Errorf("open sqlite %s: %w", path, err)
	}
	r, err := sqlx.Open("sqlite", readDSN(path))
	if err != nil {
		_ = w.Close()
		return nil, fmt.Errorf("open sqlite %s: %w", path, err)
	}
	pool := max(ReadPoolSize, min(16, runtime.NumCPU()))
	r.SetMaxOpenConns(pool)
	r.SetMaxIdleConns(pool)
	r.SetConnMaxLifetime(0)
	r.SetConnMaxIdleTime(0)
	if err := r.Ping(); err != nil {
		_ = w.Close()
		_ = r.Close()
		return nil, fmt.Errorf("open sqlite %s: %w", path, err)
	}
	return &DB{W: w, R: r, path: path}, nil
}

func (d *DB) VacuumInto(ctx context.Context, dest string) error {
	c, err := sqlx.Open("sqlite", "file:"+(&url.URL{Path: d.path}).EscapedPath()+"?mode=ro&_pragma=busy_timeout(5000)")
	if err != nil {
		return err
	}
	defer func() { _ = c.Close() }()
	c.SetMaxOpenConns(1)
	_, err = c.ExecContext(ctx, `VACUUM INTO ?`, dest)
	return err
}

func (d *DB) Close() error { return errors.Join(d.R.Close(), d.W.Close()) }

func (d *DB) Ping(ctx context.Context) error {
	if err := d.W.PingContext(ctx); err != nil {
		return err
	}
	return d.R.PingContext(ctx)
}

func (d *DB) Write(ctx context.Context, fn func(tx *sqlx.Tx) error) (err error) {
	tx, err := d.W.BeginTxx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin: %w", err)
	}
	defer func() {
		if p := recover(); p != nil {
			_ = tx.Rollback()
			panic(p)
		}
		if err != nil {
			_ = tx.Rollback()
		}
	}()
	if err = fn(tx); err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return fmt.Errorf("commit: %w", err)
	}
	return nil
}

type Time struct{ time.Time }

func Now() Time           { return At(time.Now()) }
func At(t time.Time) Time { return Time{t.UTC().Truncate(time.Millisecond)} }

func (t Time) Value() (driver.Value, error) {
	if t.IsZero() {
		return nil, nil
	}
	return t.UTC().Format(TimeLayout), nil
}

func (t *Time) Scan(src any) error {
	switch v := src.(type) {
	case nil:
		t.Time = time.Time{}
		return nil
	case string:
		return t.parse(v)
	case []byte:
		return t.parse(string(v))
	case time.Time:
		t.Time = v.UTC()
		return nil
	}
	return fmt.Errorf("db.Time: cannot scan %T", src)
}

func (t *Time) parse(s string) error {
	p, err := time.Parse(TimeLayout, s)
	if err != nil {
		return fmt.Errorf("db.Time: %w", err)
	}
	t.Time = p
	return nil
}

type MigrationSource interface {
	Name() string
	Migrations() fs.FS
}

func VersionTable(module string) string { return module + "_goose_db_version" }

type MigrationStatus struct {
	Module  string
	Version int64
	Path    string
	Applied bool
}

func provider(d *DB, src MigrationSource) (*goose.Provider, error) {
	fsys := src.Migrations()
	if fsys == nil {
		return nil, nil
	}
	p, err := goose.NewProvider(goose.DialectSQLite3, d.W.DB, fsys,
		goose.WithTableName(VersionTable(src.Name())),
		goose.WithDisableGlobalRegistry(true),
	)
	if errors.Is(err, goose.ErrNoMigrations) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("migrations of %s: %w", src.Name(), err)
	}
	return p, nil
}

func MigrateUp(ctx context.Context, d *DB, log *slog.Logger, sources ...MigrationSource) error {
	for _, src := range sources {
		p, err := provider(d, src)
		if err != nil {
			return err
		}
		if p == nil {
			continue
		}
		results, err := p.Up(ctx)
		for _, r := range results {
			if r.Error == nil {
				log.Info("migration applied", "module", src.Name(), "version", r.Source.Version,
					"path", r.Source.Path, "duration_ms", r.Duration.Milliseconds())
			}
		}
		if err != nil {
			var pe *goose.PartialError
			if errors.As(err, &pe) {
				return fmt.Errorf("migrate %s: %s failed: %w", src.Name(), pe.Failed.Source.Path, pe.Err)
			}
			return fmt.Errorf("migrate %s: %w", src.Name(), err)
		}
	}
	return nil
}

func MigrateDown(ctx context.Context, d *DB, log *slog.Logger, src MigrationSource) error {
	p, err := provider(d, src)
	if err != nil {
		return err
	}
	if p == nil {
		return fmt.Errorf("module %s has no migrations", src.Name())
	}
	r, err := p.Down(ctx)
	if err != nil {
		return fmt.Errorf("migrate down %s: %w", src.Name(), err)
	}
	log.Info("migration rolled back", "module", src.Name(), "version", r.Source.Version, "path", r.Source.Path)
	return nil
}

func Status(ctx context.Context, d *DB, sources ...MigrationSource) ([]MigrationStatus, error) {
	var out []MigrationStatus
	for _, src := range sources {
		p, err := provider(d, src)
		if err != nil {
			return nil, err
		}
		if p == nil {
			continue
		}
		st, err := p.Status(ctx)
		if err != nil {
			return nil, fmt.Errorf("status of %s: %w", src.Name(), err)
		}
		for _, s := range st {
			out = append(out, MigrationStatus{
				Module: src.Name(), Version: s.Source.Version, Path: s.Source.Path, Applied: s.State == goose.StateApplied,
			})
		}
	}
	return out, nil
}
