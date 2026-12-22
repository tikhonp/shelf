package library

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/labstack/echo/v5"
	"github.com/tikhonp/shelf/internal/platform/db"
	"github.com/tikhonp/shelf/internal/platform/identity"
)

func (m *Module) openSessionStage(c *echo.Context, sess *uploadSession) (*os.Root, *os.Root, error) {
	if ur, _, err := openUploadParentRoot(m.root, sess.uploadDir, false); err == nil {
		if sr, sErr := openVerifiedStageRoot(ur, sess.stageBase, sess.id, os.Getuid()); sErr == nil {
			return ur, sr, nil
		}
		_ = ur.Close()
	}
	sess.closeActive()
	m.uploads.recordFailure(sess, errUploadStageChanged)
	return nil, nil, errUploadStageChanged.reply(c)
}

func (m *Module) failUpload(c *echo.Context, sess *uploadSession, ur *os.Root, ue uploadErr) error {
	sess.closeActive()
	removeVerifiedStageDir(ur, m.root, sess.uploadDir, sess.stageBase, sess.id, os.Getuid(), m.uploads.beforeStageRemove)
	m.uploads.recordFailure(sess, ue)
	return ue.reply(c)
}

func (m *Module) checkUpload(c *echo.Context) error {
	name, errMsg := cleanReleaseFolderName(c.QueryParam("folder"))
	if errMsg != "" {
		return c.JSON(http.StatusOK, uploadCheckJSON{OK: false, Reason: ReasonRefused, Error: errMsg})
	}
	ctx := c.Request().Context()
	relFolder := m.resolvedUploadDir() + "/" + name
	if ue := m.checkUploadDestination(ctx, relFolder, "", identity.From(ctx).ID); ue.status != 0 {
		return c.JSON(http.StatusOK, uploadCheckJSON{OK: false, Folder: relFolder, Reason: ue.reason, Error: ue.msg})
	}
	return c.JSON(http.StatusOK, uploadCheckJSON{OK: true, Folder: relFolder})
}

func (m *Module) createUpload(c *echo.Context) error {
	// Wait for the startup sweep so a newly created staging dir isn't deleted by Run.
	ctx := c.Request().Context()
	m.startupCleanup(ctx)
	var req uploadCreateReq
	if err := json.NewDecoder(c.Request().Body).Decode(&req); err != nil {
		return echo.NewHTTPError(http.StatusBadRequest, "the body is not JSON")
	}
	folderName, errMsg := cleanReleaseFolderName(req.Folder)
	if errMsg != "" {
		return refusedErr(errMsg).reply(c)
	}
	maxBytes := cmp.Or(m.uploads.maxBytes, uploadMaxTotalBytes)
	var plan uploadPlan
	var archiveName string
	var err error
	if req.Archive {
		if len(req.Files) != 1 {
			err = errors.New("select one ZIP archive")
		} else if base := path.Base(strings.ReplaceAll(req.Files[0].Path, `\`, "/")); base == "" || !strings.EqualFold(path.Ext(base), ".zip") {
			err = errors.New("only .zip archives are supported")
		} else if req.Files[0].Size <= 0 || req.Files[0].Size > maxBytes {
			err = fmt.Errorf("ZIP archive must be between 1 byte and %s", sizeText(maxBytes))
		} else {
			archiveName, plan = base, uploadPlan{files: []uploadFileJSON{{Index: 0, SourcePath: base, DestPath: uploadArchiveFileName, Size: req.Files[0].Size}}, totalBytes: req.Files[0].Size}
		}
	} else {
		plan, err = planUploadFiles(req.Files, maxBytes, m.currentRules())
	}
	if err != nil {
		return refusedErr(capFirst(err.Error())).reply(c)
	}
	who, uploadDir := identity.From(ctx), m.resolvedUploadDir()
	relFolder, uploadsAbs := uploadDir+"/"+folderName, filepath.Join(m.root, uploadDir)
	if ue := m.checkUploadDestination(ctx, relFolder, "", who.ID); ue.status != 0 {
		return ue.reply(c)
	}
	spaceDir, needed := uploadsAbs, uint64(plan.totalBytes)
	if _, err := os.Lstat(uploadsAbs); errors.Is(err, fs.ErrNotExist) {
		spaceDir = m.root
	}
	if req.Archive {
		needed *= 2
	}
	if ue := m.uploads.reserve(nil, relFolder, who.ID, needed, spaceDir); ue.status != 0 {
		return ue.reply(c)
	}
	var rb [16]byte
	_, _ = rand.Read(rb[:])
	id := hex.EncodeToString(rb[:])
	stageBase := uploadStagePrefix + id
	ur, createdUploadDir, err := openUploadParentRoot(m.root, uploadDir, true)
	if err != nil {
		return lockedErr("Shelf can't create the upload folder").reply(c)
	}
	defer func() { _ = ur.Close() }()
	if createdUploadDir && m.ix != nil {
		m.ix.probe()
	}
	if err := ur.Mkdir(stageBase, 0o755); err != nil {
		return lockedErr("Shelf can't create a staging folder").reply(c)
	}
	rmEmptyStage := func() {
		if uf, err := ur.Open("."); err == nil {
			_ = removeEmptyDirAt(uf, stageBase)
			_ = uf.Close()
		}
	}
	sr, err := ur.OpenRoot(stageBase)
	if err != nil {
		rmEmptyStage()
		return lockedErr("Shelf can't create a staging folder").reply(c)
	}
	if err := sr.WriteFile(uploadStageMarker, []byte(id+"\n"), 0o600); err != nil {
		_ = sr.Remove(uploadStageMarker)
		_ = sr.Close()
		rmEmptyStage()
		return err
	}
	_ = sr.Close()
	if err := ctx.Err(); err != nil {
		removeVerifiedStageDir(ur, "", "", stageBase, id, os.Getuid(), m.uploads.beforeStageRemove)
		return err
	}
	sess := &uploadSession{
		id: id, authorID: who.ID, author: cmp.Or(who.Name, "Web"), uploadDir: uploadDir,
		folderName: folderName, relFolder: relFolder, stageBase: stageBase, stageDir: filepath.Join(uploadsAbs, stageBase),
		archive: req.Archive, archiveName: archiveName, activeIdx: -1, uploadPlan: plan, reservedBytes: needed, state: uploadStateUploading,
	}
	if ue := m.uploads.reserve(sess, relFolder, who.ID, needed, uploadsAbs); ue.status != 0 {
		removeVerifiedStageDir(ur, "", "", stageBase, id, os.Getuid(), m.uploads.beforeStageRemove)
		return ue.reply(c)
	}
	return c.JSON(http.StatusCreated, sess.snapshot(uploadStateUploading, false, false, nil))
}

func (m *Module) putUploadChunk(c *echo.Context) error {
	sess, _, _, ok := m.uploads.get(c.Param("id"), identity.From(c.Request().Context()).ID)
	idx, idxErr := strconv.Atoi(c.Param("file"))
	offset, offErr := strconv.ParseInt(c.QueryParam("offset"), 10, 64)
	switch {
	case !ok:
		return errNoUpload()
	case idxErr != nil || idx < 0:
		return echo.NewHTTPError(http.StatusBadRequest, "invalid file index")
	case offErr != nil || offset < 0:
		return echo.NewHTTPError(http.StatusBadRequest, "offset must be 0 or more")
	}
	sess.mu.Lock()
	defer m.uploads.unlockSession(sess)
	m.uploads.mu.Lock()
	state, live := sess.state, m.uploads.liveLocked(sess)
	if live && state == uploadStateUploading {
		sess.inFlight++
		sess.updatedAt = m.uploads.now()
	}
	m.uploads.mu.Unlock()
	switch {
	case !live:
		sess.closeActive()
		return errNoUpload()
	case state != uploadStateUploading:
		return echo.NewHTTPError(http.StatusConflict, "upload is no longer accepting chunks")
	}
	defer func() {
		m.uploads.mu.Lock()
		sess.inFlight, sess.writtenBytes, sess.updatedAt = max(0, sess.inFlight-1), max(sess.writtenBytes, uint64(sess.receivedBytes())), m.uploads.now()
		live := m.uploads.liveLocked(sess)
		m.uploads.mu.Unlock()
		if !live {
			sess.closeActive()
		}
	}()
	if idx >= len(sess.files) {
		return echo.NewHTTPError(http.StatusNotFound, "no such file in upload")
	}
	f := &sess.files[idx]
	if offset != f.Received {
		return c.JSON(http.StatusConflict, map[string]any{"error": "chunk offset mismatch", "reason": uploadReasonOffset, "received": f.Received})
	}
	ur, sr, respErr := m.openSessionStage(c, sess)
	if sr == nil {
		return respErr
	}
	defer func() { _ = sr.Close(); _ = ur.Close() }()
	if remaining := f.Size - f.Received; remaining > 0 || !f.created {
		uid := os.Getuid()
		if sess.activeFH != nil && sess.activeIdx != idx {
			return echo.NewHTTPError(http.StatusConflict, "finish the active file before uploading another")
		}
		var fh *os.File
		if f.created {
			// Keep the in-progress file descriptor pinned across chunks so unlinking
			// and recreating the path cannot reuse its inode.
			if sess.activeFH == nil || sess.activeIdx != idx {
				return m.failUpload(c, sess, ur, lockedErr("Staged upload file is missing or incomplete"))
			}
			pathSt, pathErr := sr.Lstat(f.DestPath)
			fdSt, fdErr := sess.activeFH.Stat()
			if pathErr != nil || fdErr != nil || !pathSt.Mode().IsRegular() || !fdSt.Mode().IsRegular() ||
				!os.SameFile(fdSt, pathSt) || !ownedByUID(fdSt, uid) || !singleLink(fdSt) || fdSt.Size() != f.Received {
				return m.failUpload(c, sess, ur, lockedErr("Staged upload file is missing or incomplete"))
			}
			fh = sess.activeFH
		} else {
			var st fs.FileInfo
			var err error
			fh, st, err = openStageFile(sr, f.DestPath, os.O_RDWR|os.O_CREATE|os.O_EXCL)
			switch {
			case err != nil && isStageCollision(err):
				return m.failUpload(c, sess, ur, refusedErr(fmt.Sprintf("Duplicate file name: %s", f.SourcePath)))
			case err != nil && (errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ELOOP) || errors.Is(err, syscall.EISDIR) || errors.Is(err, syscall.ENOTDIR) || errors.Is(err, fs.ErrInvalid)):
				return m.failUpload(c, sess, ur, lockedErr("Staged upload file is missing or incomplete"))
			case err != nil:
				return err
			}
			if !ownedByUID(st, uid) || !singleLink(st) {
				_ = fh.Close()
				return m.failUpload(c, sess, ur, lockedErr("Staged upload file is missing or incomplete"))
			}
			f.statInfo = st
			f.created = true
			sess.activeIdx = idx
			sess.activeFH = fh
		}
		if remaining > 0 {
			reqCtx := c.Request().Context()
			if _, err := fh.Seek(offset, io.SeekStart); err != nil {
				return err
			}
			if err := reqCtx.Err(); err != nil {
				return err
			}
			rc := http.NewResponseController(c.Response())
			_ = rc.SetReadDeadline(time.Now().Add(cmp.Or(m.uploads.chunkReadTimeout, uploadChunkReadTimeout)))
			defer func() { _ = rc.SetReadDeadline(time.Time{}) }()
			done, watched := make(chan struct{}), make(chan struct{})
			go func() {
				defer close(watched)
				select {
				case <-done:
					return
				case <-reqCtx.Done():
				case <-m.uploads.shutdown:
				}
				_ = rc.SetReadDeadline(time.Now())
			}()
			written, copyErr := io.Copy(fh, io.LimitReader(c.Request().Body, remaining+1))
			close(done)
			<-watched
			switch {
			case copyErr != nil:
				_ = fh.Truncate(f.Received)
				return copyErr
			case written > remaining:
				_ = fh.Truncate(f.Received)
				return echo.NewHTTPError(http.StatusUnprocessableEntity, "chunk exceeds declared file size")
			case written == 0:
				return echo.NewHTTPError(http.StatusBadRequest, "empty chunk")
			case f.Received+written == f.Size:
				if err := fh.Sync(); err != nil {
					_ = fh.Truncate(f.Received)
					return err
				}
			}
			f.Received += written
			if st2, err := fh.Stat(); err == nil {
				f.statInfo = st2
			}
		}
		// Keep a ZIP archive's descriptor pinned until extractUploadZip runs so its
		// inode cannot be reused between the final chunk and extraction.
		if f.Received == f.Size && !sess.archive {
			sess.closeActive()
		}
	}
	return c.JSON(http.StatusOK, uploadChunkJSON{idx, f.Received, f.Size, f.Received == f.Size, sess.receivedBytes(), sess.totalBytes})
}

func (m *Module) finishUpload(c *echo.Context) error {
	ctx := c.Request().Context()
	sess, _, _, ok := m.uploads.get(c.Param("id"), identity.From(ctx).ID)
	if !ok {
		return errNoUpload()
	}
	sess.mu.Lock()
	defer m.uploads.unlockSession(sess)
	incIdx := slices.IndexFunc(sess.files, func(f uploadFileJSON) bool { return f.Received != f.Size })
	m.uploads.mu.Lock()
	state, live := sess.state, m.uploads.liveLocked(sess)
	if live && state == uploadStateUploading && incIdx < 0 {
		sess.state, sess.updatedAt = uploadStateFinishing, m.uploads.now()
	}
	m.uploads.mu.Unlock()
	switch {
	case !live:
		sess.closeActive()
		return errNoUpload()
	case state == uploadStateDone:
		return c.JSON(http.StatusOK, m.uploadResponse(ctx, sess, uploadStateDone))
	case state != uploadStateUploading:
		return echo.NewHTTPError(http.StatusConflict, "upload is already finishing")
	case incIdx >= 0:
		f := sess.files[incIdx]
		return echo.NewHTTPError(http.StatusConflict, fmt.Sprintf("file %s is incomplete (%d of %d bytes)", f.SourcePath, f.Received, f.Size))
	}
	defer func() {
		m.uploads.mu.Lock()
		closed := m.uploads.closed
		cleanup := m.uploads.sessions[sess.id] == sess && sess.state == uploadStateFinishing
		if cleanup {
			delete(m.uploads.sessions, sess.id)
		}
		m.uploads.mu.Unlock()
		if cleanup || closed {
			sess.closeActive()
		}
		if cleanup {
			removeVerifiedStageDir(nil, m.root, sess.uploadDir, sess.stageBase, sess.id, os.Getuid(), m.uploads.beforeStageRemove)
		}
	}()
	// Detach from the HTTP request context once finish starts so a proxy timeout
	// or dropped connection does not abort pending-delete checks and destroy staging.
	if !sess.archive || sess.extracted {
		sess.closeActive()
	}
	bg := context.WithoutCancel(ctx)
	ur, sr, respErr := m.openSessionStage(c, sess)
	if sr == nil {
		return respErr
	}
	defer func() { _ = sr.Close(); _ = ur.Close() }()
	uf, err := ur.Open(".")
	if err != nil {
		return m.failUpload(c, sess, ur, errUploadStageChanged)
	}
	defer func() { _ = uf.Close() }()
	uploadsAbs := filepath.Join(m.root, sess.uploadDir)
	title, artist, ue := m.publishStagedUpload(bg, sess, ur, sr, uf, uploadsAbs)
	if ue.status != 0 {
		if ue.reason == ReasonBusy || ue.status == http.StatusServiceUnavailable {
			m.uploads.mu.Lock()
			sess.state, sess.updatedAt = uploadStateUploading, m.uploads.now()
			m.uploads.mu.Unlock()
			return ue.reply(c)
		}
		return m.failUpload(c, sess, ur, ue)
	}

	if cr, err := m.recordUploadChange(bg, sess, cmp.Or(title, sess.folderName), artist); err != nil {
		m.log.Error("library: record upload history", "folder", sess.relFolder, "error", err)
		sess.warnings = append(sess.warnings, "Album uploaded, but Shelf couldn't write its History entry.")
	} else {
		sess.changeID = cr.ID
		m.publishChange(bg, cr)
	}
	if m.ix != nil {
		sess.publishGen, _ = m.ix.walkGenerations()
	}
	m.uploads.mu.Lock()
	now := m.uploads.now()
	sess.state, sess.updatedAt, sess.finishedAt = uploadStateDone, now, now
	m.uploads.mu.Unlock()
	m.triggerScan(bg)
	return c.JSON(http.StatusOK, m.uploadResponse(bg, sess, uploadStateDone))
}

func (m *Module) getUpload(c *echo.Context) error {
	ctx := c.Request().Context()
	// Answer without blocking on sess.mu while finish extracts or verifies files.
	sess, st, fail, ok := m.uploads.get(c.Param("id"), identity.From(ctx).ID)
	switch {
	case !ok:
		return errNoUpload()
	case st == uploadStateFailed:
		return fail.reply(c)
	case st == uploadStateFinishing:
		return c.JSON(http.StatusOK, uploadSessionJSON{
			ID: sess.id, State: uploadStateFinishing, Folder: sess.relFolder, FolderName: sess.folderName,
			Archive: sess.archive, ChunkBytes: uploadChunkBytes,
			Files: []uploadFileJSON{}, Skipped: []uploadSkipped{}, Warnings: []string{},
		})
	}
	sess.mu.Lock()
	defer m.uploads.unlockSession(sess)
	m.uploads.mu.Lock()
	exists, st, fail := m.uploads.sessions[sess.id] == sess, sess.state, sess.fail
	m.uploads.mu.Unlock()
	if !exists {
		sess.closeActive()
	}
	switch {
	case !exists:
		return errNoUpload()
	case st == uploadStateFailed:
		return fail.reply(c)
	}
	return c.JSON(http.StatusOK, m.uploadResponse(ctx, sess, st))
}

func (m *Module) cancelUpload(c *echo.Context) error {
	sess, _, _, ok := m.uploads.get(c.Param("id"), identity.From(c.Request().Context()).ID)
	if !ok {
		return errNoUpload()
	}
	sess.mu.Lock()
	defer m.uploads.unlockSession(sess)
	m.uploads.mu.Lock()
	state, exists := sess.state, m.uploads.sessions[sess.id] == sess && sess.state != uploadStateFailed
	if exists && state != uploadStateDone {
		delete(m.uploads.sessions, sess.id)
	}
	m.uploads.mu.Unlock()
	switch {
	case !exists:
		sess.closeActive()
		return errNoUpload()
	case state == uploadStateDone:
		return echo.NewHTTPError(http.StatusConflict, "upload already finished")
	}
	sess.closeActive()
	removeVerifiedStageDir(nil, m.root, sess.uploadDir, sess.stageBase, sess.id, os.Getuid(), m.uploads.beforeStageRemove)
	return c.JSON(http.StatusOK, map[string]bool{"canceled": true})
}

func (m *Module) uploadResponse(ctx context.Context, sess *uploadSession, st string) uploadSessionJSON {
	if st != uploadStateDone {
		return sess.snapshot(st, false, false, nil)
	}
	var indexed, indexing bool
	if m.ix != nil {
		_, done := m.ix.walkGenerations()
		indexed, indexing = done > sess.publishGen, m.ix.status().Indexing
	}
	var albums []albumJSON
	if indexed {
		if rows, err := m.store.albumsUnder(ctx, sess.relFolder); err == nil {
			albums = make([]albumJSON, len(rows))
			for i, r := range rows {
				albums[i] = toJSON(r)
			}
		}
	}
	return sess.snapshot(st, indexed, indexing, albums)
}

func (m *Module) recordUploadChange(ctx context.Context, sess *uploadSession, title, artist string) (changeRow, error) {
	req, err := json.Marshal(storedUpload{len(sess.files), sess.audioFiles, sess.totalBytes, len(sess.skipped), sess.archiveName, sess.coverPromoted})
	if err != nil {
		return changeRow{}, err
	}
	now := db.At(m.uploads.now())
	var authorID *string
	if sess.authorID != "" {
		authorID = &sess.authorID
	}
	cr := changeRow{AuthorID: authorID, Author: cmp.Or(sess.author, "Web"), Kind: KindUpload, Folder: sess.relFolder,
		Title: title, Artist: artist, State: StateDone, Request: string(req), Conflicts: "[]", CreatedAt: now, FinishedAt: now}
	err = m.store.db.Write(ctx, func(tx *sqlx.Tx) error {
		return tx.GetContext(ctx, &cr.ID, `INSERT INTO library_changes
			(kind, album_id, folder, title, artist, state, request, conflicts, created_at, finished_at, author_id, author)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?) RETURNING id`,
			cr.Kind, cr.AlbumID, cr.Folder, cr.Title, cr.Artist, cr.State, cr.Request, cr.Conflicts,
			cr.CreatedAt, cr.FinishedAt, cr.AuthorID, cr.Author)
	})
	return cr, err
}
