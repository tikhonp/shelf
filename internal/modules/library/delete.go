package library

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/labstack/echo/v5"
	"github.com/tikhonp/shelf/internal/modules/library/tagio"
	"github.com/tikhonp/shelf/internal/platform/db"
	"github.com/tikhonp/shelf/internal/platform/jobs"
)

const (
	DeleteJob = "library.delete"

	ConfirmDelete       = "delete"
	ConfirmSharedFolder = "shared_folder"

	NavidromeWaiting = "waiting"
	NavidromeRemoved = "removed"
	NavidromePurges  = "purges"
	NavidromeNone    = "none"
	NavidromeFailed  = "failed"
	NavidromeOff     = "off"

	DeleteWait  = 30 * time.Second
	deleteTries = 10
)

var errDeleting = errors.New("a delete of this folder hasn't finished")

type Navidrome struct {
	ScanNow       func(ctx context.Context) error
	RemoveMissing func(ctx context.Context, folder string) (removed int, purges bool, err error)
}

type storedDelete struct {
	Files           int            `json:"files"`
	Bytes           int64          `json:"bytes"`
	Albums          []deletedAlbum `json:"albums"`
	Forgot          int64          `json:"forgot"`
	Navidrome       string         `json:"navidrome"`
	NavidromeTracks int            `json:"navidrome_tracks"`
}

type deletedAlbum struct {
	Title  string `json:"title"`
	Artist string `json:"artist"`
}

type deletePayload struct {
	Change int64 `json:"change"`
	Tries  int   `json:"tries,omitempty"`
}

func deletable(folder string) string {
	if folder == "." || folder == "" || !strings.Contains(folder, "/") {
		return "shelf deletes a release folder, never a top folder of the music folder"
	}
	return ""
}

type folderSurvey struct {
	files int
	bytes int64
}

func (m *Module) survey(rel string) (folderSurvey, error) {
	var sv folderSurvey
	abs := m.abs(rel)
	st, err := os.Lstat(abs)
	if err != nil {
		return sv, &tagio.FileError{Path: abs, Err: err}
	}
	if !st.IsDir() {
		return sv, &tagio.FileError{Path: abs, Err: fmt.Errorf("%w: not a folder", tagio.ErrRefused)}
	}
	if !tagio.WritableDir(filepath.Dir(abs)) {
		return sv, &tagio.FileError{Path: filepath.Dir(abs), Err: fmt.Errorf("%w: the folder isn't writable", tagio.ErrLocked)}
	}
	busy, uid := m.writer(nil).Busy, os.Getuid()
	err = filepath.WalkDir(abs, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return &tagio.FileError{Path: p, Err: err}
		}
		fi, err := d.Info()
		if err != nil {
			return &tagio.FileError{Path: p, Err: err}
		}
		if tagio.Locked(fi, uid) {
			return &tagio.FileError{Path: p, Err: fmt.Errorf("%w: another user owns it", tagio.ErrLocked)}
		}
		if d.IsDir() {
			if busy != nil && busy(p) {
				return &tagio.FileError{Path: p, Err: tagio.ErrBusy}
			}
			if !tagio.WritableDir(p) {
				return &tagio.FileError{Path: p, Err: fmt.Errorf("%w: the folder isn't writable", tagio.ErrLocked)}
			}
			return nil
		}
		sv.files++
		sv.bytes += fi.Size()
		return nil
	})
	return sv, err
}

func (m *Module) deleteAlbum(c *echo.Context) error {
	id, err := idParam(c, "album")
	if err != nil {
		return err
	}
	confirm, err := decodeConfirm(c)
	if err != nil {
		return err
	}
	ctx := c.Request().Context()
	row, err := m.store.album(ctx, id)
	if err != nil {
		return httpNotFound(err, "album")
	}
	if msg := deletable(row.Folder); msg != "" {
		return c.JSON(http.StatusUnprocessableEntity, refusal{Error: msg, Reason: ReasonRefused})
	}
	sv, err := m.survey(row.Folder)
	if err != nil {
		return m.refuse(c, err, nil)
	}
	inside, err := m.store.albumsUnder(ctx, row.Folder)
	if err != nil {
		return err
	}
	var others []deletedAlbum
	for _, a := range inside {
		if a.ID != row.ID {
			others = append(others, deletedAlbum{Title: a.Title, Artist: a.Artist})
		}
	}
	if ok, err := confirmed(c, deleteWarnings(sv, others), confirm); !ok {
		return err
	}
	sd := storedDelete{Files: sv.files, Bytes: sv.bytes, Albums: others, Navidrome: NavidromeOff}
	if m.navidrome() != nil {
		sd.Navidrome = NavidromeWaiting
	}
	req, err := json.Marshal(sd)
	if err != nil {
		return err
	}
	cr := changeRow{Kind: KindDelete, AlbumID: row.ID, Folder: row.Folder, Title: row.Title, Artist: row.Artist,
		State: StateQueued, Request: string(req), CreatedAt: db.At(time.Now())}
	if err := m.queueJob(ctx, &cr, "web", DeleteJob); errors.Is(err, errDeleting) {
		return echo.NewHTTPError(http.StatusConflict, err.Error())
	} else if err != nil {
		return err
	}
	return c.JSON(http.StatusAccepted, m.changeJSON(ctx, cr))
}

func deleteWarnings(sv folderSurvey, others []deletedAlbum) []warning {
	out := []warning{{Kind: ConfirmDelete, Message: fmt.Sprintf(
		"This deletes %s, %s, from the disk, and nothing brings them back. Navidrome forgets the album, with its star, rating, plays and place in playlists.",
		plural(sv.files, "file"), sizeText(sv.bytes))}}
	if len(others) == 0 {
		return out
	}
	names := make([]string, 0, 3)
	for _, a := range others[:min(3, len(others))] {
		names = append(names, a.Title+" by "+a.Artist)
	}
	list := strings.Join(names, "; ")
	if len(others) > 3 {
		list += fmt.Sprintf("; and %d more", len(others)-3)
	}
	msg := "Another album is in this folder and goes too: " + list + "."
	if len(others) > 1 {
		msg = fmt.Sprintf("%d other albums are in this folder and go too: %s.", len(others), list)
	}
	return append(out, warning{Kind: ConfirmSharedFolder, Message: msg})
}

func plural(n int, word string) string {
	if n == 1 {
		return "1 " + word
	}
	return fmt.Sprintf("%d %ss", n, word)
}

func sizeText(b int64) string {
	switch {
	case b >= 1e9:
		return fmt.Sprintf("%.1f GB", float64(b)/1e9)
	case b >= 1e6:
		return fmt.Sprintf("%.0f MB", float64(b)/1e6)
	case b >= 1e3:
		return fmt.Sprintf("%.0f KB", float64(b)/1e3)
	}
	return fmt.Sprintf("%d bytes", b)
}

func (s store) albumsUnder(ctx context.Context, folder string) ([]albumRow, error) {
	var rows []albumRow
	err := s.db.R.SelectContext(ctx, &rows, `SELECT `+albumCols+` FROM library_albums
		WHERE folder = ? OR substr(folder, 1, length(?) + 1) = ? || '/' ORDER BY id`, folder, folder, folder)
	return rows, err
}

func (m *Module) deleteStep(ctx context.Context, r *jobs.Run) error {
	m.startupCleanup(ctx)
	var p deletePayload
	if err := r.Payload(&p); err != nil {
		return jobs.Permanent(err)
	}
	c, err := m.store.change(ctx, m.store.db.R, p.Change)
	if err != nil {
		return jobs.Permanent(err)
	}
	var sd storedDelete
	if err := json.Unmarshal([]byte(c.Request), &sd); err != nil {
		return jobs.Permanent(err)
	}
	bg := context.WithoutCancel(ctx)
	switch c.State {
	case StateQueued:
		sv, err := m.survey(c.Folder)
		if err != nil {
			r.Log().Warn("Not deleted: %s", m.message(err))
			return m.endDelete(bg, c, StateFailed, err)
		}
		sd.Files, sd.Bytes = sv.files, sv.bytes
		if err := m.store.startDelete(bg, c.ID, sd); err != nil {
			return err
		}
	case StateWriting:
		r.Log().Warn("The delete was cut off; deleting what is left")
	default:
		return nil
	}
	abs := m.abs(c.Folder)
	rerr := os.RemoveAll(abs)
	if rerr == nil {
		rerr = syncFolder(filepath.Dir(abs))
	}
	state := StateDone
	if rerr != nil {
		state = StatePartial
		if countFiles(abs) >= sd.Files {
			state = StateFailed
		}
		r.Log().Warn("The delete stopped: %s", m.message(rerr))
	} else {
		r.Log().Info("Deleted %s, %s, in %s", plural(sd.Files, "file"), sizeText(sd.Bytes), c.Folder)
	}
	return m.endDelete(bg, c, state, rerr)
}

func (m *Module) endDelete(ctx context.Context, c changeRow, state string, werr error) error {
	reason, msg := "", ""
	if werr != nil {
		reason, msg = reasonOf(werr), m.message(werr)
	}
	if err := m.store.db.Write(ctx, func(tx *sqlx.Tx) error {
		var out changeRow
		return m.store.finish(ctx, tx, c.ID, state, reason, msg, time.Now(), &out)
	}); err != nil {
		return err
	}
	if state != StateFailed {
		m.Kick()
		m.mu.Lock()
		forget := m.forget
		m.mu.Unlock()
		if forget != nil {
			if n, err := forget(ctx, c.Folder); err != nil {
				m.log.Error("library: forget a deleted folder's downloads", "folder", c.Folder, "error", err)
			} else if err := m.store.updateDelete(ctx, c.ID, func(sd *storedDelete) { sd.Forgot = n }); err != nil {
				return err
			}
		}
	} else if err := m.store.updateDelete(ctx, c.ID, func(sd *storedDelete) { sd.Navidrome = "" }); err != nil {
		return err
	}
	m.publishDelete(ctx, c.ID)
	return nil
}

func (m *Module) navidromeStep(ctx context.Context, r *jobs.Run) error {
	var p deletePayload
	if err := r.Payload(&p); err != nil {
		return jobs.Permanent(err)
	}
	c, err := m.store.change(ctx, m.store.db.R, p.Change)
	if err != nil {
		return jobs.Permanent(err)
	}
	nav := m.navidrome()
	if c.State == StateFailed || nav == nil {
		return nil
	}
	if p.Tries == 0 {
		if err := nav.ScanNow(ctx); err != nil {
			r.Log().Warn("Navidrome didn't take the scan: %v", err)
		}
		p.Tries = 1
		if err := r.SavePayload(ctx, p); err != nil {
			return err
		}
		return jobs.Defer(m.DeleteWait, "waiting for Navidrome's scan")
	}
	removed, purges, err := nav.RemoveMissing(ctx, c.Folder)
	set := func(f func(sd *storedDelete)) error {
		if err := m.store.updateDelete(context.WithoutCancel(ctx), c.ID, f); err != nil {
			return err
		}
		m.publishDelete(ctx, c.ID)
		return nil
	}
	switch {
	case err == nil && purges:
		r.Log().Info("Navidrome forgets missing files by itself")
		return set(func(sd *storedDelete) { sd.Navidrome = NavidromePurges })
	case err == nil && removed > 0:
		r.Log().Info("Navidrome forgot %s", plural(removed, "track"))
		return set(func(sd *storedDelete) { sd.Navidrome, sd.NavidromeTracks = NavidromeRemoved, removed })
	case ctx.Err() != nil:
		return ctx.Err()
	case p.Tries >= deleteTries:
		if err != nil {
			r.Log().Warn("Navidrome didn't forget the tracks: %v", err)
			return set(func(sd *storedDelete) { sd.Navidrome = NavidromeFailed })
		}
		r.Log().Warn("Navidrome's scan marked no track of %s missing", c.Folder)
		return set(func(sd *storedDelete) { sd.Navidrome = NavidromeNone })
	}
	if err != nil {
		r.Log().Warn("Navidrome didn't answer: %v", err)
	}
	p.Tries++
	if err := r.SavePayload(ctx, p); err != nil {
		return err
	}
	return jobs.Defer(m.DeleteWait, "waiting for Navidrome to mark the tracks missing")
}

func (s store) startDelete(ctx context.Context, id int64, sd storedDelete) error {
	req, err := json.Marshal(sd)
	if err != nil {
		return err
	}
	return s.db.Write(ctx, func(tx *sqlx.Tx) error {
		res, err := tx.ExecContext(ctx, `UPDATE library_changes SET state = ?, request = ? WHERE id = ? AND state = ?`,
			StateWriting, string(req), id, StateQueued)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return errors.New("the delete isn't queued")
		}
		return nil
	})
}

func (s store) updateDelete(ctx context.Context, id int64, f func(sd *storedDelete)) error {
	return s.db.Write(ctx, func(tx *sqlx.Tx) error {
		c, err := s.change(ctx, tx, id)
		if err != nil {
			return err
		}
		var sd storedDelete
		if err := json.Unmarshal([]byte(c.Request), &sd); err != nil {
			return err
		}
		f(&sd)
		req, err := json.Marshal(sd)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE library_changes SET request = ? WHERE id = ?`, string(req), id)
		return err
	})
}

func (m *Module) publishDelete(ctx context.Context, id int64) {
	if c, err := m.store.change(ctx, m.store.db.R, id); err != nil {
		m.log.Error("library: read a change", "change", id, "error", err)
	} else {
		m.publishChange(ctx, c)
	}
}

func (m *Module) message(err error) string { return (&journal{root: m.root}).message(err) }

func countFiles(dir string) int {
	n := 0
	_ = filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			n++
		}
		return nil
	})
	return n
}

func syncFolder(dir string) error {
	f, err := os.Open(dir)
	if err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}
