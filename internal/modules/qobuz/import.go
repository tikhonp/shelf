package qobuz

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"net/url"
	"path"
	"path/filepath"
	"strconv"
	"strings"

	qobuzdl "github.com/tikhonp/qobuz-dl-go"
	"github.com/tikhonp/shelf/internal/modules/downloads"
	"github.com/tikhonp/shelf/internal/platform/config"
	"github.com/tikhonp/shelf/internal/source"
)

const oldRoot = "/downloads"

// History is shelf's record of what it has downloaded.
type History interface {
	IsDownloaded(ctx context.Context, ref source.Ref) (bool, error)
	RecordDownloaded(ctx context.Context, d downloads.Downloaded) error
}

type downloadsDB struct {
	history History
	root    string
}

func (d downloadsDB) Has(ctx context.Context, mediaType, id string, _ int) (bool, error) {
	return d.history.IsDownloaded(ctx, ref(source.Kind(mediaType), id))
}

func (d downloadsDB) Add(ctx context.Context, rec qobuzdl.DownloadRecord) error {
	p, err := filepath.Rel(d.root, rec.SavedPath)
	if err != nil || !filepath.IsLocal(p) {
		p = rec.SavedPath
	}
	return d.history.RecordDownloaded(ctx, downloads.Downloaded{
		Ref:     ref(source.Kind(rec.MediaType), rec.ID),
		Quality: qualityText(rec.FileFormat, rec.BitDepth, rec.SamplingRate),
		Path:    p,
	})
}

func qualityText(format string, bits, khz *string) string {
	q := source.Quality{Codec: strings.ToLower(format)}
	switch q.Codec {
	case "mp3":
		return q.Short()
	case "flac":
	default:
		return ""
	}
	if bits != nil && khz != nil {
		b, berr := strconv.ParseFloat(*bits, 64)
		k, kerr := strconv.ParseFloat(*khz, 64)
		if berr == nil && kerr == nil {
			q.BitDepth, q.SampleRate = int(b), hz(k)
		}
	}
	return q.Short()
}

type Importer interface {
	ImportDownloaded(ctx context.Context, rows []downloads.Downloaded) (int, error)
}

type ImportResult struct {
	Rows, Added, Kept, OtherKinds, Outside int
}

// Import reads the old bot's qobuz_dl.db into the history.
func Import(ctx context.Context, file string, cfg *config.Config, to Importer, log *slog.Logger) (ImportResult, error) {
	var res ImportResult
	abs, err := filepath.Abs(file)
	if err != nil {
		return res, err
	}
	dsn := url.URL{Scheme: "file", Path: abs, RawQuery: "mode=ro"}
	conn, err := sql.Open("sqlite", dsn.String())
	if err != nil {
		return res, err
	}
	defer func() { _ = conn.Close() }()
	var nameCols int
	if err := conn.QueryRowContext(ctx, `SELECT count(*) FROM pragma_table_info('downloads') WHERE name IN ('artist', 'album')`).Scan(&nameCols); err != nil {
		return res, fmt.Errorf("read %s: %w", file, err)
	}
	names := `'', ''`
	if nameCols >= 2 {
		names = `artist, album`
	}
	rows, err := conn.QueryContext(ctx, `
		SELECT id, media_type, file_format, bit_depth, sampling_rate, saved_path, `+names+`
		FROM downloads ORDER BY quality DESC, rowid`)
	if err != nil {
		return res, fmt.Errorf("read %s: %w", file, err)
	}
	defer func() { _ = rows.Close() }()

	music, err := filepath.Abs(cfg.MusicDir)
	if err != nil {
		return res, err
	}
	var items []downloads.Downloaded
	for rows.Next() {
		var id, kind, format, saved, artist, album string
		var bits, khz sql.NullString
		if err := rows.Scan(&id, &kind, &format, &bits, &khz, &saved, &artist, &album); err != nil {
			return res, fmt.Errorf("read %s: %w", file, err)
		}
		res.Rows++
		if kind != string(source.KindAlbum) && kind != string(source.KindTrack) {
			res.OtherKinds++
			continue
		}
		p, inside := importPath(saved, music, cfg.Qobuz.Dir)
		if !inside {
			res.Outside++
			log.Warn("qobuz: import: a path outside the music folder stays as it is", "id", id, "path", saved)
		}
		it := downloads.Downloaded{
			Ref: ref(source.Kind(kind), id), Quality: qualityText(format, nullable(bits), nullable(khz)), Path: p, Artist: artist,
		}
		if kind == string(source.KindAlbum) {
			it.Title = album
		}
		items = append(items, it)
	}
	if err := rows.Err(); err != nil {
		return res, fmt.Errorf("read %s: %w", file, err)
	}
	res.Added, err = to.ImportDownloaded(ctx, items)
	if err != nil {
		return res, err
	}
	res.Kept = len(items) - res.Added
	return res, nil
}

func nullable(s sql.NullString) *string {
	if !s.Valid {
		return nil
	}
	return &s.String
}

func importPath(saved, music, dir string) (string, bool) {
	if saved == "" {
		return "", true
	}
	if rest, ok := under(saved, oldRoot); ok {
		return path.Join(dir, rest), true
	}
	if rest, ok := under(saved, music); ok {
		return rest, true
	}
	return saved, false
}

func under(p, root string) (string, bool) {
	p = path.Clean(p)
	if p == root {
		return "", true
	}
	return strings.CutPrefix(p, root+"/")
}
