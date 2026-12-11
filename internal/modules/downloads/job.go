package downloads

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/tikhonp/shelf/internal/platform/db"
	"github.com/tikhonp/shelf/internal/platform/jobs"
	"github.com/tikhonp/shelf/internal/platform/obs"
	"github.com/tikhonp/shelf/internal/source"
)

// Job types.
const (
	JobType       = "downloads.download"
	NotifyJobType = "downloads.notify"
)

// ProgressEvery is how often a running download's progress reaches SQLite.
const ProgressEvery = time.Second

// ProvenanceFile is the provenance file's name in a release folder.
const ProvenanceFile = "shelf.txt"

type payload struct {
	DownloadID int64            `json:"download_id"`
	Item       *itemFacts       `json:"item,omitempty"`
	Result     *resultInfo      `json:"result,omitempty"`
	Removing   []removingFolder `json:"removing,omitempty"`
}

type removingFolder struct {
	Folder        string         `json:"folder"`
	ExpectedAudio map[string]int `json:"expected_audio,omitempty"`
}

type itemFacts struct {
	URL         string `json:"url,omitempty"`
	Label       string `json:"label,omitempty"`
	ReleaseDate string `json:"release_date,omitempty"`
	UPC         string `json:"upc,omitempty"`
	ISRC        string `json:"isrc,omitempty"`
}

type resultInfo struct {
	Folders   []string `json:"folders,omitempty"`
	Tool      string   `json:"tool,omitempty"`
	TrackNoun string   `json:"track_noun,omitempty"`
}

func (s *Service) jobTypes() []jobs.Type {
	return []jobs.Type{
		{
			Name: JobType, Queue: jobs.QueueSystem, MaxAttempts: 1,
			Steps: []jobs.Step{
				{Name: "resolve", Run: s.resolve},
				{Name: "fetch", Run: s.fetch},
				{Name: "finish", Run: s.finish},
				{Name: "notify", Run: s.notifyStep},
			},
			OnFailed: func(ctx context.Context, tx *sqlx.Tx, j jobs.Info, err error) error {
				return s.endEarly(ctx, tx, j, Failed, err.Error())
			},
			OnCancelled: func(ctx context.Context, tx *sqlx.Tx, j jobs.Info, _ string) error {
				return s.endEarly(ctx, tx, j, Canceled, "")
			},
		},
		{
			Name: NotifyJobType, Queue: jobs.QueueSystem, MaxAttempts: 1,
			Steps: []jobs.Step{{Name: "notify", Run: s.notifyStep}},
		},
		{
			Name: PurgeJobType, Queue: jobs.QueueSystem, MaxAttempts: 1, Quiet: true,
			Steps: []jobs.Step{{Name: "purge", Run: s.purgeStep}},
		},
	}
}

func (s *Service) runDownload(r *jobs.Run) (payload, Download, error) {
	var p payload
	if err := r.Payload(&p); err != nil {
		return p, Download{}, jobs.Permanent(err)
	}
	d, err := s.load(context.Background(), p.DownloadID)
	return p, d, err
}

func (s *Service) fail(ctx context.Context, r *jobs.Run, d *Download, msg string) error {
	r.Log().Error("%s", msg)
	d.Error = cut(msg, 4000)
	err := s.db.Write(ctx, func(tx *sqlx.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE downloads SET error = ? WHERE id = ?`, d.Error, d.ID)
		return err
	})
	if err == nil {
		s.publish(*d, "")
	}
	return err
}

func (s *Service) resolve(ctx context.Context, r *jobs.Run) error {
	p, d, err := s.runDownload(r)
	if err != nil || d.Status.Final() {
		return err
	}
	if err := s.db.Write(ctx, func(tx *sqlx.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE downloads SET status = 'running', started_at = COALESCE(started_at, ?) WHERE id = ?`, s.now(), d.ID)
		return err
	}); err != nil {
		return err
	}
	d.Status = Running
	s.publish(d, "")

	if !s.enabled {
		return s.fail(ctx, r, &d, "Downloads are not enabled in Shelf")
	}
	src, ok := s.sources.Enabled(d.Ref.Source)
	if !ok {
		return s.fail(ctx, r, &d, fmt.Sprintf("The source %q is not set up in Shelf", d.Ref.Source))
	}
	res, ok := src.(source.Resolver)
	if !ok {
		if d.Ref.Kind.Collection() {
			return s.fail(ctx, r, &d, src.Name()+" can't list an artist's or label's albums")
		}
		return nil
	}
	r.Log().Info("Looking up %s in %s", d.Ref, src.Name())
	item, err := res.Item(source.WaitForStart(ctx), d.Ref)
	if err != nil {
		if ctx.Err() != nil {
			return err
		}
		if errors.Is(err, source.ErrNotFound) {
			return s.fail(ctx, r, &d, src.Name()+" has no such item")
		}
		return s.fail(ctx, r, &d, "Lookup failed: "+err.Error())
	}
	p.Item = &itemFacts{URL: item.URL, Label: item.Label, ReleaseDate: item.ReleaseDate, UPC: item.UPC, ISRC: item.ISRC}
	if err := r.SavePayload(ctx, p); err != nil {
		return err
	}
	if d.Ref.Kind.Collection() {
		return s.expand(ctx, r, d, item)
	}
	tracks := item.Tracks
	if d.Ref.Kind == source.KindTrack {
		tracks = []source.Track{{ID: item.Ref.ID, Position: 1, Disc: 1, Title: item.Title, Artist: item.Artist, ISRC: item.ISRC}}
	}
	r.Log().Info("%s by %s, %d tracks", item.Title, item.Artist, len(tracks))
	var parent Download
	if err := s.db.Write(ctx, func(tx *sqlx.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE downloads SET title = ?, artist = ?, cover_url = ?, tracks_total = ? WHERE id = ?`,
			item.Title, item.Artist, item.CoverURL, len(tracks), d.ID); err != nil {
			return err
		}
		if err := replaceTracks(ctx, tx, d.ID, tracks); err != nil {
			return err
		}
		if d.ParentID != 0 {
			parent, err = s.refreshParent(ctx, tx, d.ParentID, false)
		}
		return err
	}); err != nil {
		return err
	}
	d.Title, d.Artist, d.CoverURL, d.TracksTotal = item.Title, item.Artist, item.CoverURL, len(tracks)
	s.publish(d, "")
	if parent.ID != 0 {
		s.publish(parent, "")
	}
	return nil
}

func replaceTracks(ctx context.Context, tx *sqlx.Tx, id int64, tracks []source.Track) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM download_tracks WHERE download_id = ?`, id); err != nil {
		return err
	}
	for i, t := range tracks {
		pos := t.Position
		if pos <= 0 {
			pos = i + 1
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO download_tracks (download_id, position, disc, item_id, title, artist, isrc, status)
			VALUES (?, ?, ?, ?, ?, ?, ?, 'pending')
			ON CONFLICT (download_id, position) DO NOTHING`,
			id, pos, max(t.Disc, 1), t.ID, t.Title, t.Artist, t.ISRC); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) expand(ctx context.Context, r *jobs.Run, d Download, item source.Item) error {
	seen := map[string]bool{}
	var albums []source.Item
	for _, sec := range item.Sections {
		for _, it := range sec.Items {
			if it.Ref.Kind.Collection() || seen[it.Ref.ID] {
				continue
			}
			seen[it.Ref.ID] = true
			it.Ref.Source = cmp.Or(it.Ref.Source, d.Ref.Source)
			albums = append(albums, it)
		}
	}
	r.Log().Info("%s: %d albums", item.Title, len(albums))
	var updated []Download
	if err := s.db.Write(ctx, func(tx *sqlx.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE downloads SET title = ?, artist = ?, cover_url = ? WHERE id = ?`,
			item.Title, item.Artist, item.CoverURL, d.ID); err != nil {
			return err
		}
		var n int
		if err := tx.GetContext(ctx, &n, `SELECT count(*) FROM downloads WHERE parent_id = ?`, d.ID); err != nil {
			return err
		}
		var created []int64
		if n == 0 {
			for _, a := range albums {
				id, err := s.create(ctx, tx, newDownload{
					ref: a.Ref, format: d.Format, force: d.Force, origin: d.Origin, parentID: d.ID,
					createdBy: r.Info().Actor(), title: a.Title, artist: a.Artist, cover: a.CoverURL,
				})
				if err != nil {
					return err
				}
				created = append(created, id)
			}
			if _, err := s.refreshParent(ctx, tx, d.ID, true); err != nil {
				return err
			}
		}
		updated = make([]Download, 0, len(created)+1)
		for _, id := range append(created, d.ID) {
			c, err := loadWith(ctx, tx, id)
			if err != nil {
				return err
			}
			updated = append(updated, c)
		}
		return nil
	}); err != nil {
		return err
	}
	for _, c := range updated {
		s.publish(c, "")
	}
	s.jobs.Kick()
	return nil
}

func (s *Service) fetch(ctx context.Context, r *jobs.Run) error {
	p, d, err := s.runDownload(r)
	if err != nil || d.Status.Final() || d.Error != "" || d.Ref.Kind.Collection() {
		return err
	}
	if !s.enabled {
		return s.fail(ctx, r, &d, "Downloads are not enabled in Shelf")
	}
	src, ok := s.sources.Enabled(d.Ref.Source)
	if !ok {
		return s.fail(ctx, r, &d, fmt.Sprintf("The source %q is not set up in Shelf", d.Ref.Source))
	}
	dl, ok := src.(source.Downloader)
	if !ok {
		return s.fail(ctx, r, &d, src.Name()+" can't download")
	}
	tracks, err := s.tracks(ctx, s.db.R, d.ID)
	if err != nil {
		return err
	}
	pr := newProgress(ctx, s, d, tracks, r.Log())
	stop := pr.run(ctx, nil)
	res, derr := dl.Download(source.WaitForStart(ctx), source.DownloadRequest{
		DownloadID: d.ID, Ref: d.Ref, Format: d.Format, Force: d.Force, MusicDir: s.cfg.MusicDir,
	}, pr)
	s.workDone(d.ID)
	if ctx.Err() != nil {
		pr.cutOff()
	}
	if err := stop(); err != nil {
		return err
	}
	if derr != nil && ctx.Err() != nil {
		return derr
	}
	p.Result = &resultInfo{Folders: res.Folders, Tool: res.Tool, TrackNoun: res.TrackNoun}
	if err := r.SavePayload(ctx, p); err != nil {
		return err
	}
	var cleanFolders []string
	for _, f := range res.Folders {
		if cf := cleanRelFolder(f); cf != "" && !slices.Contains(cleanFolders, cf) {
			cleanFolders = append(cleanFolders, cf)
		}
	}
	folder := ""
	if len(cleanFolders) > 0 {
		folder = cleanFolders[0]
	}
	if err := s.db.Write(ctx, func(tx *sqlx.Tx) error {
		if prev := cleanRelFolder(d.Folder); prev != "" {
			if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO download_folders (download_id, folder) VALUES (?, ?)`, d.ID, prev); err != nil {
				return err
			}
		}
		for _, cf := range cleanFolders {
			if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO download_folders (download_id, folder) VALUES (?, ?)`, d.ID, cf); err != nil {
				return err
			}
		}
		if folder != "" {
			if _, err := tx.ExecContext(ctx, `UPDATE downloads SET folder = ? WHERE id = ?`, folder, d.ID); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return err
	}
	if derr != nil {
		return s.fail(ctx, r, &d, "Download failed: "+derr.Error())
	}
	return nil
}

func (s *Service) finish(ctx context.Context, r *jobs.Run) error {
	p, d, err := s.runDownload(r)
	if err != nil || d.Status.Final() {
		return err
	}
	if d.Ref.Kind.Collection() {
		var parent Download
		if err := s.db.Write(ctx, func(tx *sqlx.Tx) (err error) {
			parent, err = s.refreshParent(ctx, tx, d.ID, true)
			return err
		}); err != nil {
			return err
		}
		s.publish(parent, "")
		return nil
	}
	tracks, err := s.tracks(ctx, s.db.R, d.ID)
	if err != nil {
		return err
	}
	done, failed, unavailable := 0, 0, 0
	for i := range tracks {
		switch tracks[i].Status {
		case "done", "skipped":
			done++
		case "unavailable":
			unavailable++
		case "pending", "running":
			tracks[i].Status, tracks[i].Error = "failed", "not downloaded"
			failed++
		default:
			failed++
		}
	}
	status := Done
	if d.Error != "" || failed > 0 || unavailable > 0 {
		status = Failed
		if done > 0 {
			status = Partial
		}
	}
	finished := s.now()
	d.Status, d.TracksDone, d.TracksFailed, d.TracksUnavailable, d.FinishedAt = status, done, failed, unavailable, finished.Time

	if (status == Done || status == Partial) && p.Result != nil && len(p.Result.Folders) > 0 {
		block := s.provenance(d, p, tracks)
		for _, f := range p.Result.Folders {
			if err := AppendProvenance(filepath.Join(s.cfg.MusicDir, f), d.ID, block); err != nil {
				r.Log().Error("Could not write %s in %s: %v", ProvenanceFile, f, err)
			} else {
				r.Log().Info("Wrote %s in %s", ProvenanceFile, f)
			}
		}
	}

	var removedFolders, missingFolders, purgeFolders []string
	if (status == Done || (status == Partial && failed == 0 && d.Error == "")) && p.Result != nil && len(p.Result.Folders) > 0 {
		removedFolders, missingFolders, purgeFolders = s.cleanupSuperseded(ctx, r, &p, d, tracks, p.Result.Folders)
	}

	writeCtx := ctx
	if len(removedFolders) > 0 || len(missingFolders) > 0 || len(purgeFolders) > 0 {
		writeCtx = context.WithoutCancel(ctx)
	}
	missing := s.missingPort()
	queuedPurge := false
	var parent Download
	if err := s.db.Write(writeCtx, func(tx *sqlx.Tx) error {
		if _, err := tx.ExecContext(writeCtx, `
			UPDATE download_tracks SET status = 'failed', error = 'not downloaded'
			WHERE download_id = ? AND status IN ('pending', 'running')`, d.ID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(writeCtx, `
			UPDATE downloads SET status = ?, tracks_done = ?, tracks_failed = ?, tracks_unavailable = ?, finished_at = ? WHERE id = ?`,
			status, done, failed, unavailable, finished, d.ID); err != nil {
			return err
		}
		if status == Done && !d.Ref.Kind.Collection() {
			if _, err := tx.ExecContext(writeCtx, `
				INSERT INTO downloaded_items (source, kind, item_id, download_id, quality, path, imported, at)
				VALUES (?, ?, ?, ?, ?, ?, 0, ?)
				ON CONFLICT (source, kind, item_id) DO UPDATE SET download_id = excluded.download_id,
					quality = excluded.quality, path = excluded.path, imported = 0, at = excluded.at`,
				d.Ref.Source, d.Ref.Kind, d.Ref.ID, d.ID, delivered(tracks).Short(), d.Folder, finished); err != nil {
				return err
			}
		}
		goneFolders := append(slices.Clone(removedFolders), missingFolders...)
		for _, f := range goneFolders {
			if _, err := tx.ExecContext(writeCtx, `
				DELETE FROM download_folders
				WHERE folder = ? AND download_id IN (SELECT id FROM downloads WHERE source = ? AND kind = ? AND item_id = ?)`,
				f, d.Ref.Source, string(d.Ref.Kind), d.Ref.ID); err != nil {
				return err
			}
		}
		if status == Partial && len(goneFolders) > 0 {
			for _, f := range goneFolders {
				if _, err := tx.ExecContext(writeCtx, `
					DELETE FROM downloaded_items WHERE source = ? AND kind = ? AND item_id = ? AND path = ?`,
					d.Ref.Source, string(d.Ref.Kind), d.Ref.ID, f); err != nil {
					return err
				}
			}
		}
		if missing != nil && len(purgeFolders) > 0 {
			delay := s.purgeDelay()
			for _, f := range purgeFolders {
				if _, err := s.jobs.Enqueue(writeCtx, tx, jobs.Request{
					Type: PurgeJobType, Payload: purgePayload{Folder: f},
					CoalescingKey: "purge:" + f, Delay: delay, CreatedBy: r.Info().Actor(),
				}); err != nil {
					return err
				}
				queuedPurge = true
			}
		}
		if d.ParentID != 0 {
			var err error
			parent, err = s.refreshParent(writeCtx, tx, d.ParentID, false)
			return err
		}
		return nil
	}); err != nil {
		return err
	}
	if queuedPurge {
		s.jobs.Kick()
	}
	if unavailable > 0 {
		r.Log().Info("Finished: %s, %d of %d tracks (%d unavailable)", status, done, len(tracks), unavailable)
	} else {
		r.Log().Info("Finished: %s, %d of %d tracks", status, done, len(tracks))
	}
	s.publish(d, "")
	if parent.ID != 0 {
		s.publish(parent, "")
	}
	if status == Done || status == Partial {
		if _, sc := s.ports(); sc != nil {
			if err := sc.RequestScan(writeCtx); err != nil {
				r.Log().Warn("Could not ask for a library scan: %v", err)
			}
		}
	}
	return nil
}

func delivered(tracks []Track) source.Quality {
	var best source.Quality
	for _, t := range tracks {
		if (t.Status == "done" || t.Status == "skipped") && t.quality().Better(best) {
			best = t.quality()
		}
	}
	return best
}

func (s *Service) notifyStep(ctx context.Context, r *jobs.Run) error {
	if !s.enabled {
		return nil
	}
	_, d, err := s.runDownload(r)
	if err != nil {
		return err
	}
	n, _ := s.ports()
	if n == nil || d.ParentID != 0 || d.Origin != OriginTelegram || d.Notified || !d.Status.Final() {
		return nil
	}
	if err := n.Notify(ctx, d); err != nil {
		if ctx.Err() != nil {
			return err
		}
		r.Log().Warn("Could not update the Telegram message: %v", err)
		return nil
	}
	return s.db.Write(ctx, func(tx *sqlx.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE downloads SET notified = 1 WHERE id = ?`, d.ID)
		return err
	})
}

func (s *Service) endEarly(ctx context.Context, tx *sqlx.Tx, j jobs.Info, status Status, msg string) error {
	var id int64
	if err := tx.GetContext(ctx, &id, `SELECT id FROM downloads WHERE job_id = ?`, j.ID); err != nil {
		return nil
	}
	d, err := loadWith(ctx, tx, id)
	if err != nil || d.Status.Final() {
		return err
	}
	msg = cut(cmp.Or(msg, d.Error), 4000)
	if _, err := tx.ExecContext(ctx, `UPDATE downloads SET status = ?, error = ?, finished_at = ? WHERE id = ?`,
		status, msg, s.now(), id); err != nil {
		return err
	}
	d.Status, d.Error = status, msg
	if err := s.queueNotify(ctx, tx, d, j.Actor()); err != nil {
		return err
	}
	var parent Download
	if d.ParentID != 0 {
		if parent, err = s.refreshParent(ctx, tx, d.ParentID, false); err != nil {
			return err
		}
	}
	s.publish(d, "")
	if parent.ID != 0 {
		s.publish(parent, "")
	}
	return nil
}

func (s *Service) queueNotify(ctx context.Context, tx *sqlx.Tx, d Download, by string) error {
	if d.ParentID != 0 || d.Origin != OriginTelegram || d.Notified {
		return nil
	}
	_, err := s.jobs.Enqueue(ctx, tx, jobs.Request{Type: NotifyJobType, Payload: payload{DownloadID: d.ID}, CreatedBy: by})
	return err
}

func (s *Service) refreshParent(ctx context.Context, tx *sqlx.Tx, id int64, ownJob bool) (Download, error) {
	p, err := loadWith(ctx, tx, id)
	if err != nil {
		return p, err
	}
	var kids []struct {
		Status            string `db:"status"`
		Error             string `db:"error"`
		TracksTotal       int    `db:"tracks_total"`
		TracksDone        int    `db:"tracks_done"`
		TracksFailed      int    `db:"tracks_failed"`
		TracksUnavailable int    `db:"tracks_unavailable"`
		Bytes             int64  `db:"bytes"`
	}
	if err := tx.SelectContext(ctx, &kids, `
		SELECT status, error, tracks_total, tracks_done, tracks_failed, tracks_unavailable, bytes FROM downloads WHERE parent_id = ?`, id); err != nil {
		return p, err
	}
	total, done, failed, unavailable, bytes := 0, 0, 0, 0, int64(0)
	childProblem := false
	count := map[Status]int{}
	for _, k := range kids {
		total, done, failed, unavailable, bytes = total+k.TracksTotal, done+k.TracksDone, failed+k.TracksFailed, unavailable+k.TracksUnavailable, bytes+k.Bytes
		ks := Status(k.Status)
		count[ks]++
		if ks == Failed || ks == Canceled || k.Error != "" || k.TracksFailed > 0 || (ks == Partial && k.TracksUnavailable == 0) {
			childProblem = true
		}
	}
	n := len(kids)
	status, msg := Partial, p.Error
	switch {
	case n == 0:
		if p.Error != "" {
			status = Failed
		} else {
			status, msg = Done, "nothing to download"
		}
	case count[Queued]+count[Running] > 0:
		status = Running
	case count[Done]+count[Skipped] == n:
		status = Done
	case count[Failed] == n:
		status = Failed
	case count[Canceled] == n:
		status = Canceled
	}
	if p.Status.Final() && status == Running {
		status = p.Status
	}
	if n > 0 && status == Partial && failed == 0 && unavailable > 0 && childProblem && msg == "" {
		switch {
		case count[Failed] == 1:
			msg = "1 album failed"
		case count[Failed] > 1:
			msg = fmt.Sprintf("%d albums failed", count[Failed])
		case count[Canceled] == 1:
			msg = "1 album canceled"
		case count[Canceled] > 1:
			msg = fmt.Sprintf("%d albums canceled", count[Canceled])
		default:
			msg = "some albums ended with errors"
		}
	}
	was := p.Status
	p.Status, p.Error, p.TracksTotal, p.TracksDone, p.TracksFailed, p.TracksUnavailable, p.Bytes = status, msg, total, done, failed, unavailable, bytes
	var finished any
	if status.Final() {
		if !was.Final() || p.FinishedAt.IsZero() {
			p.FinishedAt = s.now().Time
		}
		finished = db.At(p.FinishedAt)
	} else {
		p.FinishedAt = time.Time{}
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE downloads SET status = ?, error = ?, tracks_total = ?, tracks_done = ?, tracks_failed = ?, tracks_unavailable = ?, bytes = ?,
			finished_at = ?
		WHERE id = ?`, status, msg, total, done, failed, unavailable, bytes, finished, id); err != nil {
		return p, err
	}
	if status.Final() && !was.Final() && !ownJob {
		if err := s.queueNotify(ctx, tx, p, jobs.ActorSystem); err != nil {
			return p, err
		}
	}
	return p, nil
}

// progress is the Reporter a download's fetch step hands the source.
type progress struct {
	s     *Service
	d     Download
	ctx   context.Context
	log   source.Logger
	write func(ctx context.Context, snap snapshot) error

	mu        sync.Mutex
	tracks    map[int]*Track
	replanned bool
	dirty     map[int]bool
	changed   bool
	current   string
}

type snapshot struct {
	d         Download
	tracks    []Track
	replanned bool
}

func newProgress(ctx context.Context, s *Service, d Download, tracks []Track, log source.Logger) *progress {
	p := &progress{s: s, d: d, ctx: ctx, log: log, tracks: make(map[int]*Track, len(tracks)), dirty: map[int]bool{}}
	for i := range tracks {
		t := tracks[i]
		p.tracks[t.Position] = &t
	}
	p.write = p.store
	return p
}

func (p *progress) run(ctx context.Context, tick <-chan time.Time) (stop func() error) {
	bg := context.WithoutCancel(ctx)
	var ticker *time.Ticker
	if tick == nil {
		ticker = time.NewTicker(ProgressEvery)
		tick = ticker.C
	}
	quit, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-quit:
				return
			case <-tick:
				if err := p.flush(bg); err != nil {
					p.s.log.Error("downloads: progress", "download", p.d.ID, "error", err)
				}
			}
		}
	}()
	return func() error {
		close(quit)
		<-done
		if ticker != nil {
			ticker.Stop()
		}
		return p.flush(bg)
	}
}

func (p *progress) flush(ctx context.Context) error {
	p.mu.Lock()
	if !p.changed {
		p.mu.Unlock()
		return nil
	}
	snap := snapshot{d: p.d, replanned: p.replanned}
	for pos, t := range p.tracks {
		if p.replanned || p.dirty[pos] {
			snap.tracks = append(snap.tracks, *t)
		}
	}
	p.changed, p.replanned, p.dirty = false, false, map[int]bool{}
	p.mu.Unlock()
	slices.SortFunc(snap.tracks, func(a, b Track) int { return a.Position - b.Position })
	if err := p.write(ctx, snap); err != nil {
		p.mu.Lock()
		p.changed = true
		p.replanned = p.replanned || snap.replanned
		for _, t := range snap.tracks {
			p.dirty[t.Position] = true
		}
		p.mu.Unlock()
		return err
	}
	return nil
}

func (p *progress) store(ctx context.Context, snap snapshot) error {
	var parent Download
	err := p.s.db.Write(ctx, func(tx *sqlx.Tx) error {
		if snap.replanned {
			if _, err := tx.ExecContext(ctx, `DELETE FROM download_tracks WHERE download_id = ?`, snap.d.ID); err != nil {
				return err
			}
		}
		for _, t := range snap.tracks {
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO download_tracks (download_id, position, disc, item_id, title, artist, isrc, status, path,
					codec, bit_depth, sample_rate, size, error)
				VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
				ON CONFLICT (download_id, position) DO UPDATE SET status = excluded.status, path = excluded.path,
					codec = excluded.codec, bit_depth = excluded.bit_depth, sample_rate = excluded.sample_rate,
					size = excluded.size, error = excluded.error`,
				snap.d.ID, t.Position, max(t.Disc, 1), t.ItemID, t.Title, t.Artist, t.ISRC, t.Status, t.Path, t.Codec,
				nullable(t.BitDepth), nullable(t.SampleRate), nullable(t.Size), cut(t.Error, 4000)); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE downloads SET tracks_total = ?, tracks_done = ?, tracks_failed = ?, tracks_unavailable = ?, bytes = ? WHERE id = ?`,
			snap.d.TracksTotal, snap.d.TracksDone, snap.d.TracksFailed, snap.d.TracksUnavailable, snap.d.Bytes, snap.d.ID); err != nil {
			return err
		}
		if snap.d.ParentID != 0 {
			var err error
			parent, err = p.s.refreshParent(ctx, tx, snap.d.ParentID, false)
			return err
		}
		return nil
	})
	if err == nil && parent.ID != 0 {
		p.s.publish(parent, "")
	}
	return err
}

func (p *progress) changedLocked() {
	p.changed = true
	done, failed, unavailable, totalBytes := 0, 0, 0, int64(0)
	for _, t := range p.tracks {
		switch t.Status {
		case "done", "skipped":
			done++
		case "unavailable":
			unavailable++
		case "failed":
			failed++
		}
		totalBytes += t.Size
	}
	p.d.TracksTotal, p.d.TracksDone, p.d.TracksFailed, p.d.TracksUnavailable, p.d.Bytes = len(p.tracks), done, failed, unavailable, totalBytes
	p.s.publish(p.d, p.current)
}

func (p *progress) track(pos int) *Track {
	t, ok := p.tracks[pos]
	if !ok {
		t = &Track{Position: pos, Disc: 1, Status: "pending"}
		p.tracks[pos] = t
	}
	p.dirty[pos] = true
	return t
}

func (p *progress) Plan(tracks []source.Track) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.tracks = make(map[int]*Track, len(tracks))
	for i, t := range tracks {
		pos := t.Position
		if pos <= 0 {
			pos = i + 1
		}
		p.tracks[pos] = &Track{
			Position: pos, Disc: max(t.Disc, 1), ItemID: t.ID, Title: t.Title,
			Artist: t.Artist, ISRC: t.ISRC, Status: "pending",
		}
	}
	p.replanned = true
	p.changedLocked()
}

func (p *progress) Start(pos int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	t := p.track(pos)
	t.Status, t.Error, p.current = "running", "", t.Title
	p.changedLocked()
}

func (p *progress) Progress(pos int, written int64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.track(pos).Size = written
	p.changedLocked()
}

func (p *progress) Done(pos int, r source.TrackResult) {
	p.mu.Lock()
	defer p.mu.Unlock()
	t := p.track(pos)
	switch {
	case r.Err != nil && p.ctx.Err() != nil && t.Status != "failed":
		t.Status, t.Error = "pending", ""
	case r.Err != nil:
		t.Status, t.Error = "failed", r.Err.Error()
		p.log.Warn("Track %d, %s: %v", pos, t.Title, r.Err)
	case r.Unavailable:
		t.Status, t.Error = "unavailable", ""
	case r.Skipped:
		t.Status, t.Error = "skipped", ""
	default:
		t.Status, t.Error = "done", ""
	}
	if r.Path != "" {
		t.Path = r.Path
	}
	if !r.Quality.IsZero() {
		t.Codec, t.BitDepth, t.SampleRate = r.Quality.Codec, r.Quality.BitDepth, r.Quality.SampleRate
	}
	if r.Size > 0 {
		t.Size = r.Size
	}
	if p.current == t.Title {
		p.current = ""
	}
	p.changedLocked()
}

func (p *progress) cutOff() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for pos, t := range p.tracks {
		if t.Status == "running" {
			t.Status, t.Error = "pending", ""
			p.dirty[pos] = true
		}
	}
	p.current = ""
	p.changedLocked()
}

func (p *progress) Log() source.Logger    { return p.log }
func (p *progress) Working(folder string) { p.s.work(p.d.ID, folder) }

func header(id int64) string { return "Music Shelf download " + strconv.FormatInt(id, 10) }

func (s *Service) provenance(d Download, p payload, tracks []Track) string {
	var b strings.Builder
	line := func(key, value string) {
		if value != "" {
			fmt.Fprintf(&b, "%s: %s\n", key, strings.Join(strings.Fields(value), " "))
		}
	}
	b.WriteString(header(d.ID) + "\n")
	if u := s.cfg.PublicURL; u != nil {
		line("Shelf link", downloadLink(u, d.ID))
	}
	srcName, formatWords := d.Ref.Source, d.Format
	if src, ok := s.sources.Get(d.Ref.Source); ok {
		srcName = src.Name()
		if dl, ok := src.(source.Downloader); ok {
			if f, ok := source.FindFormat(dl.Formats(), d.Format); ok {
				formatWords = f.Description
			}
		}
	}
	facts := itemFacts{}
	if p.Item != nil {
		facts = *p.Item
	}
	line("Source", srcName)
	line("Kind", string(d.Ref.Kind))
	line("Source ID", d.Ref.ID)
	line("Source link", facts.URL)
	line("Title", d.Title)
	line("Artist", d.Artist)
	line("Label", facts.Label)
	line("Release date", facts.ReleaseDate)
	if d.Ref.Kind == source.KindAlbum {
		line("UPC", facts.UPC)
	}
	if d.Ref.Kind == source.KindTrack {
		line("ISRC", facts.ISRC)
	}
	line("Requested format", formatWords)
	if q := delivered(tracks); !q.IsZero() {
		line("Delivered", q.Words())
	}
	line("Requested by", requestedBy(d))
	loc := cmp.Or(s.cfg.TZ, time.UTC)
	if !d.StartedAt.IsZero() {
		line("Started", d.StartedAt.In(loc).Format(time.RFC3339))
	}
	line("Finished", d.FinishedAt.In(loc).Format(time.RFC3339))
	tools, noun := "shelf "+obs.AppVersion, "track"
	if p.Result != nil {
		if p.Result.Tool != "" {
			tools += ", " + p.Result.Tool
		}
		noun = cmp.Or(p.Result.TrackNoun, noun)
	}
	line("Tools", tools)
	b.WriteString("Tracks:\n")
	for _, t := range tracks {
		cols := []string{strconv.Itoa(t.Position)}
		if t.Path != "" {
			cols = append(cols, path.Base(filepath.ToSlash(t.Path)))
		} else {
			cols = append(cols, strings.Join(strings.Fields(t.Title), " "))
		}
		if t.ItemID != "" {
			cols = append(cols, noun+" "+t.ItemID)
		}
		if t.ISRC != "" {
			cols = append(cols, "ISRC "+t.ISRC)
		}
		if q := t.quality(); !q.IsZero() && t.Status != "failed" && t.Status != "unavailable" {
			cols = append(cols, q.Short())
		}
		cols = append(cols, t.Status)
		b.WriteString("  " + strings.Join(cols, "  ") + "\n")
	}
	return b.String()
}

func downloadLink(base *url.URL, id int64) string {
	return strings.TrimRight(base.String(), "/") + "/downloads/" + strconv.FormatInt(id, 10)
}

func requestedBy(d Download) string {
	switch d.Origin {
	case OriginWeb:
		return "Web"
	case OriginCLI:
		return "CLI"
	case OriginTelegram:
		who := "Telegram"
		if d.OriginRef.Username != "" {
			who += " @" + d.OriginRef.Username
		}
		if d.OriginRef.UserID != 0 {
			who += ", user " + strconv.FormatInt(d.OriginRef.UserID, 10)
		}
		return who
	}
	return d.Origin
}

// AppendProvenance appends block to <folder>/shelf.txt unless a matching
// block for the same download run is already present.
func AppendProvenance(folder string, id int64, block string) error {
	file := filepath.Join(folder, ProvenanceFile)
	old, err := os.ReadFile(file)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if hasBlock(old, id, block) {
		return nil
	}
	var out bytes.Buffer
	if len(old) > 0 {
		if !bytes.HasSuffix(old, []byte("\n")) {
			out.WriteByte('\n')
		}
		out.WriteByte('\n')
	}
	out.WriteString(block)
	f, err := os.OpenFile(file, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o644)
	if err != nil {
		return err
	}
	if _, err := f.Write(out.Bytes()); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

func blockFingerprint(block string) string {
	var b strings.Builder
	for line := range strings.SplitSeq(block, "\n") {
		line = strings.TrimRight(line, "\r")
		if line == "" || strings.HasPrefix(line, "Finished: ") {
			continue
		}
		b.WriteString(line)
		b.WriteByte('\n')
	}
	return b.String()
}

func hasBlock(data []byte, id int64, block string) bool {
	wantHeader, wantFP := header(id), blockFingerprint(block)
	sc := bufio.NewScanner(bytes.NewReader(data))
	sc.Buffer(make([]byte, 0, 64<<10), 1<<20)
	var cur []string
	flush := func() bool {
		if len(cur) == 0 {
			return false
		}
		match := cur[0] == wantHeader && blockFingerprint(strings.Join(cur, "\n")) == wantFP
		cur = cur[:0]
		return match
	}
	for sc.Scan() {
		l := strings.TrimRight(sc.Text(), "\r")
		if l == "" {
			if flush() {
				return true
			}
			continue
		}
		cur = append(cur, l)
	}
	return flush()
}
