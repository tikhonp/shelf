package library

import (
	"archive/zip"
	"bufio"
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"io/fs"
	"math"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/jmoiron/sqlx"
	"github.com/labstack/echo/v5"
	"github.com/tikhonp/shelf/internal/modules/library/tagio"
	"github.com/tikhonp/shelf/internal/platform/db"
	"github.com/tikhonp/shelf/internal/platform/identity"
)

const (
	UploadSourceID         = "upload"
	UploadSourceName       = "Upload"
	uploadChunkBytes       = 8 << 20
	uploadChunkLimit       = 16 << 20
	uploadChunkReadTimeout = 5 * time.Minute
	uploadMaxFiles         = 500
	uploadMaxRawEntries    = 2000
	uploadMaxZipCDBytes    = 8 << 20
	uploadMaxTotalBytes    = 10 << 30
	uploadMaxSessions      = 8
	uploadSessionTTL       = 30 * time.Minute
	uploadDoneTTL          = 15 * time.Minute
	uploadTakeoverGrace    = 2 * time.Minute
	uploadStagePrefix      = ".shelf-upload-"
	uploadStageMarker      = ".shelf-upload-marker"
	uploadArchiveFileName  = ".archive.zip"
	uploadStateUploading   = "uploading"
	uploadStateFinishing   = "finishing"
	uploadStateDone        = "done"
	uploadStateFailed      = "failed"
	uploadReasonExists     = "exists"
	uploadReasonOffset     = "offset"
)

type uploadErr struct {
	status      int
	reason, msg string
}

func (e uploadErr) Error() string { return e.msg }
func (e uploadErr) reply(c *echo.Context) error {
	if e.reason == "" {
		return echo.NewHTTPError(e.status, e.msg)
	}
	return c.JSON(e.status, refusal{Error: e.msg, Reason: e.reason})
}

func errNoUpload() error { return echo.NewHTTPError(http.StatusNotFound, "no such upload") }
func refusedErr(msg string) uploadErr {
	return uploadErr{http.StatusUnprocessableEntity, ReasonRefused, msg}
}
func lockedErr(msg string) uploadErr { return uploadErr{http.StatusConflict, ReasonLocked, msg} }

var (
	errUploadStageChanged = lockedErr("Staged upload folder changed or is unreadable")
	errUploadZipNoSpace   = uploadErr{http.StatusInsufficientStorage, ReasonLocked, "Not enough free disk space to extract this archive"}
	errUploadShuttingDown = uploadErr{http.StatusServiceUnavailable, "", "Server is shutting down"}
	errBadZip             = errors.New("the ZIP archive could not be opened")
)

// storedUpload is persisted in library_changes.request for kind='upload'.
type storedUpload struct {
	Files         int    `json:"files"`
	AudioFiles    int    `json:"audio_files"`
	Bytes         int64  `json:"bytes"`
	Skipped       int    `json:"skipped"`
	Archive       string `json:"archive,omitempty"`
	CoverPromoted string `json:"cover_promoted,omitempty"`
}

type uploadInputFile struct {
	Path string `json:"path"`
	Size int64  `json:"size"`
}

type uploadCreateReq struct {
	Folder  string            `json:"folder"`
	Archive bool              `json:"archive,omitempty"`
	Files   []uploadInputFile `json:"files"`
}

type uploadSkipped struct {
	Path   string `json:"path"`
	Reason string `json:"reason"`
}

type uploadFileJSON struct {
	Index         int    `json:"index"`
	SourcePath    string `json:"source_path"`
	DestPath      string `json:"dest_path"`
	Size          int64  `json:"size"`
	Received      int64  `json:"received"`
	Audio         bool   `json:"audio"`
	CoverPromoted bool   `json:"cover_promoted,omitempty"`
	created       bool
	statInfo      fs.FileInfo
}

type uploadSessionJSON struct {
	ID            string           `json:"id"`
	State         string           `json:"state"`
	Folder        string           `json:"folder"`
	FolderName    string           `json:"folder_name"`
	Archive       bool             `json:"archive"`
	ChunkBytes    int64            `json:"chunk_bytes"`
	Files         []uploadFileJSON `json:"files"`
	Skipped       []uploadSkipped  `json:"skipped"`
	Warnings      []string         `json:"warnings"`
	AudioFiles    int              `json:"audio_files"`
	TotalBytes    int64            `json:"total_bytes"`
	ReceivedBytes int64            `json:"received_bytes"`
	CoverPromoted string           `json:"cover_promoted,omitempty"`
	ChangeID      int64            `json:"change_id,omitempty"`
	Indexed       bool             `json:"indexed,omitempty"`
	Indexing      bool             `json:"indexing,omitempty"`
	Albums        []albumJSON      `json:"albums,omitempty"`
}

type uploadChunkJSON struct {
	Index         int   `json:"index"`
	Received      int64 `json:"received"`
	Size          int64 `json:"size"`
	Complete      bool  `json:"complete"`
	ReceivedBytes int64 `json:"received_bytes"`
	TotalBytes    int64 `json:"total_bytes"`
}

type uploadCheckJSON struct {
	OK     bool   `json:"ok"`
	Folder string `json:"folder,omitempty"`
	Reason string `json:"reason,omitempty"`
	Error  string `json:"error,omitempty"`
}

type uploadPlan struct {
	files         []uploadFileJSON
	skipped       []uploadSkipped
	warnings      []string
	audioFiles    int
	totalBytes    int64
	coverPromoted string
}

// uploadSession holds one album upload. Always lock sess.mu before uploadManager.mu.
// uploadManager.mu guards state, timestamps, failure details, and map membership;
// sess.mu guards staging I/O and manifest fields.
type uploadSession struct {
	mu                                                     sync.Mutex
	id, authorID, author, uploadDir, folderName, relFolder string
	stageBase, stageDir, archiveName                       string
	archive, extracted                                     bool
	changeID                                               int64
	publishGen                                             uint64
	activeIdx                                              int
	activeFH                                               *os.File
	uploadPlan
	// Guarded by uploadManager.mu.
	state                       string
	inFlight                    int
	reservedBytes, writtenBytes uint64
	updatedAt, finishedAt       time.Time
	fail                        uploadErr
}

func (s *uploadSession) closeActive() {
	if s.activeFH != nil {
		_ = s.activeFH.Close()
		s.activeFH = nil
	}
	s.activeIdx = -1
}

func (s *uploadSession) receivedBytes() (total int64) {
	for _, f := range s.files {
		total += f.Received
	}
	return total
}

func (s *uploadSession) snapshot(state string, indexed, indexing bool, albums []albumJSON) uploadSessionJSON {
	return uploadSessionJSON{
		ID: s.id, State: state, Folder: s.relFolder, FolderName: s.folderName,
		Archive: s.archive && !s.extracted, ChunkBytes: uploadChunkBytes,
		Files: append([]uploadFileJSON{}, s.files...), Skipped: append([]uploadSkipped{}, s.skipped...),
		Warnings: append([]string{}, s.warnings...), AudioFiles: s.audioFiles, TotalBytes: s.totalBytes,
		ReceivedBytes: s.receivedBytes(), CoverPromoted: s.coverPromoted, ChangeID: s.changeID,
		Indexed: indexed, Indexing: indexing, Albums: albums,
	}
}

type stageTarget struct {
	uploadDir, stageBase, id string
	sess                     *uploadSession
}

type uploadManager struct {
	root                      string
	mu                        sync.Mutex
	sessions                  map[string]*uploadSession
	closed                    bool
	shutdown                  chan struct{}
	shutdownOnce              sync.Once
	now                       func() time.Time
	freeSpace                 func(string) (uint64, bool)
	beforeStageRemove         func(stageBase string)
	afterVerify               func(sess *uploadSession)
	beforeArchiveRemove       func(sess *uploadSession)
	chunkReadTimeout          time.Duration
	maxBytes, coverLimitBytes int64
}

func newUploadManager(root string) *uploadManager {
	return &uploadManager{
		root: root, sessions: map[string]*uploadSession{}, shutdown: make(chan struct{}),
		now: time.Now, freeSpace: availableDiskBytes,
		chunkReadTimeout: uploadChunkReadTimeout, maxBytes: uploadMaxTotalBytes, coverLimitBytes: uploadLimit,
	}
}

func (um *uploadManager) liveLocked(s *uploadSession) bool {
	return !um.closed && um.sessions[s.id] == s && s.state != uploadStateFailed
}

func (um *uploadManager) collectExpiredLocked() (removed int, targets []stageTarget) {
	now := um.now()
	for id, s := range um.sessions {
		if (s.state == uploadStateDone || s.state == uploadStateFailed) && now.Sub(s.finishedAt) > uploadDoneTTL {
			delete(um.sessions, id)
			removed++
		} else if s.state == uploadStateUploading && s.inFlight == 0 && now.Sub(s.updatedAt) > uploadSessionTTL {
			delete(um.sessions, id)
			removed++
			targets = append(targets, stageTarget{s.uploadDir, s.stageBase, s.id, s})
		}
	}
	return removed, targets
}

func (um *uploadManager) removeTargets(targets []stageTarget) {
	for _, t := range targets {
		if t.sess != nil {
			t.sess.mu.Lock()
			t.sess.closeActive()
			t.sess.mu.Unlock()
		}
		removeVerifiedStageDir(nil, um.root, t.uploadDir, t.stageBase, t.id, os.Getuid(), um.beforeStageRemove)
	}
}

func (um *uploadManager) sweepExpired() int {
	um.mu.Lock()
	removed, targets := um.collectExpiredLocked()
	um.mu.Unlock()
	um.removeTargets(targets)
	return removed
}

func (um *uploadManager) activeLocked(relFolder, skipID, authorID string, now time.Time) (takeover []*uploadSession, active int, reserved uint64, conflict uploadErr) {
	for id, s := range um.sessions {
		if id == skipID || s.state == uploadStateDone || s.state == uploadStateFailed {
			continue
		}
		if relFolder != "" && strings.EqualFold(s.relFolder, relFolder) {
			if s.state == uploadStateUploading && s.authorID == authorID {
				if s.inFlight == 0 && now.Sub(s.updatedAt) >= uploadTakeoverGrace {
					takeover = append(takeover, s)
					continue
				}
				return nil, 0, 0, uploadErr{http.StatusConflict, uploadReasonExists, "An upload to this folder is already in progress. If you closed that tab, try again in 2 minutes"}
			}
			return nil, 0, 0, uploadErr{http.StatusConflict, uploadReasonExists, "An upload to this folder is already in progress"}
		}
		active++
		reserved += max(s.reservedBytes, s.writtenBytes) - s.writtenBytes
	}
	return takeover, active, reserved, uploadErr{}
}

func (um *uploadManager) hasSpaceLocked(dir string, reserved, needed uint64) bool {
	if um.freeSpace == nil {
		return true
	}
	avail, ok := um.freeSpace(dir)
	return !ok || (avail >= reserved && avail-reserved >= needed)
}

// reserve checks admission (when sess == nil) or atomically registers sess and
// evicts any expired or taken-over sessions outside the lock.
func (um *uploadManager) reserve(sess *uploadSession, relFolder, authorID string, needed uint64, spaceDir string) (ue uploadErr) {
	um.mu.Lock()
	_, evicted := um.collectExpiredLocked()
	now := um.now()
	if um.closed {
		ue = errUploadShuttingDown
	} else if takeover, active, reserved, conflict := um.activeLocked(relFolder, "", authorID, now); conflict.status != 0 {
		ue = conflict
	} else if active >= uploadMaxSessions {
		ue = uploadErr{http.StatusTooManyRequests, "", "Too many uploads are running at once"}
	} else if spaceDir != "" && !um.hasSpaceLocked(spaceDir, reserved, needed) {
		ue = uploadErr{http.StatusInsufficientStorage, ReasonLocked, "Not enough free disk space for this upload"}
	} else if sess != nil {
		for _, other := range takeover {
			delete(um.sessions, other.id)
			evicted = append(evicted, stageTarget{other.uploadDir, other.stageBase, other.id, other})
		}
		sess.updatedAt = now
		um.sessions[sess.id] = sess
	}
	um.mu.Unlock()
	um.removeTargets(evicted)
	return ue
}

func (um *uploadManager) recordFailure(sess *uploadSession, ue uploadErr) {
	um.mu.Lock()
	for id, s := range um.sessions {
		if s.state == uploadStateFailed && id != sess.id && len(um.sessions) >= 64+uploadMaxSessions {
			delete(um.sessions, id)
		}
	}
	sess.state, sess.fail, sess.finishedAt = uploadStateFailed, ue, um.now()
	um.sessions[sess.id] = sess
	um.mu.Unlock()
}

func (um *uploadManager) get(id, authorID string) (s *uploadSession, st string, fail uploadErr, ok bool) {
	um.mu.Lock()
	_, expired := um.collectExpiredLocked()
	if cur := um.sessions[id]; cur != nil && (cur.authorID == "" || cur.authorID == authorID) {
		s, st, fail, ok = cur, cur.state, cur.fail, true
		if st == uploadStateUploading {
			s.updatedAt = um.now()
		}
	}
	um.mu.Unlock()
	um.removeTargets(expired)
	return
}

func (um *uploadManager) unlockSession(s *uploadSession) {
	um.mu.Lock()
	if um.closed {
		um.mu.Unlock()
		s.closeActive()
		s.mu.Unlock()
		return
	}
	// Release s.mu before um.mu so closeAll cannot observe s.mu locked after
	// setting um.closed without this unlock observing um.closed.
	s.mu.Unlock()
	um.mu.Unlock()
}

func (um *uploadManager) closeAll() {
	// Interrupt blocked chunk reads first so graceful shutdown never stalls on a slow client.
	um.shutdownOnce.Do(func() { close(um.shutdown) })
	um.mu.Lock()
	um.closed = true
	sessions := make([]*uploadSession, 0, len(um.sessions))
	for _, s := range um.sessions {
		sessions = append(sessions, s)
	}
	um.mu.Unlock()
	for _, s := range sessions {
		if s.mu.TryLock() {
			s.closeActive()
			s.mu.Unlock()
		}
	}
}

func isSingleSegment(s string) bool {
	return s != "" && s != "." && s != ".." && !strings.ContainsAny(s, `/\`)
}
func hasControl(s string) bool {
	return strings.ContainsFunc(s, func(r rune) bool { return r < 0x20 || r == 0x7f })
}
func isStageCollision(err error) bool {
	return errors.Is(err, fs.ErrExist) || errors.Is(err, syscall.ENOTDIR)
}
func isUploadSessionID(id string) bool {
	return len(id) == 32 && !strings.ContainsFunc(id, func(r rune) bool { return (r < '0' || r > '9') && (r < 'a' || r > 'f') })
}
func validUploadPath(raw string) ([]string, bool) {
	segs := strings.Split(raw, "/")
	return segs, raw != "" && !strings.HasPrefix(raw, "/") && !strings.HasSuffix(raw, "/") && !strings.Contains(raw, `\`) &&
		!slices.ContainsFunc(segs, func(s string) bool { return s == "" || s == "." || s == ".." || hasControl(s) })
}

func dirOnlyErr(st fs.FileInfo, err error) error {
	switch {
	case err != nil:
		return err
	case st.Mode()&fs.ModeSymlink != 0:
		return syscall.ELOOP
	case !st.IsDir():
		return syscall.ENOTDIR
	}
	return nil
}

// openUploadParentRoot opens uploadDir beneath musicRoot as an os.Root while
// refusing symlinks at musicRoot (with or without a trailing slash) or uploadDir.
func openUploadParentRoot(musicRoot, uploadDir string, create bool) (*os.Root, bool, error) {
	cleanRoot := filepath.Clean(musicRoot)
	if musicRoot == "" || !isSingleSegment(uploadDir) {
		return nil, false, fs.ErrInvalid
	}
	if err := dirOnlyErr(os.Lstat(cleanRoot)); err != nil {
		return nil, false, err
	}
	mr, err := os.OpenRoot(cleanRoot)
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = mr.Close() }()
	created, err := false, dirOnlyErr(mr.Lstat(uploadDir))
	if errors.Is(err, fs.ErrNotExist) && create {
		created = mr.Mkdir(uploadDir, 0o755) == nil
		err = dirOnlyErr(mr.Lstat(uploadDir))
	}
	if err != nil {
		return nil, false, err
	}
	ur, err := mr.OpenRoot(uploadDir)
	return ur, created, err
}

func verifyStageMarker(sr *os.Root, expectedID string, uid int) bool {
	mst, err := sr.Lstat(uploadStageMarker)
	if err != nil || !mst.Mode().IsRegular() || !ownedByUID(mst, uid) || !singleLink(mst) || mst.Size() > 128 {
		return false
	}
	f, err := sr.OpenFile(uploadStageMarker, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return false
	}
	defer func() { _ = f.Close() }()
	fst, err := f.Stat()
	if err != nil || !fst.Mode().IsRegular() || !os.SameFile(mst, fst) || !ownedByUID(fst, uid) || !singleLink(fst) || fst.Size() > 128 {
		return false
	}
	data, err := io.ReadAll(io.LimitReader(f, 129))
	return err == nil && len(data) <= 128 && strings.TrimSpace(string(data)) == expectedID
}

// openVerifiedStageRoot opens stageBase beneath ur only when it is a real,
// uid-owned staging directory carrying a regular marker matching its session ID.
func openVerifiedStageRoot(ur *os.Root, stageBase, expectedID string, uid int) (*os.Root, error) {
	wantID := cmp.Or(expectedID, strings.TrimPrefix(stageBase, uploadStagePrefix))
	if ur == nil || !isUploadSessionID(wantID) || stageBase != uploadStagePrefix+wantID {
		return nil, fs.ErrInvalid
	}
	st, err := ur.Lstat(stageBase)
	if err != nil || !st.IsDir() || !ownedByUID(st, uid) {
		return nil, cmp.Or(err, error(errUploadStageChanged))
	}
	sr, err := ur.OpenRoot(stageBase)
	if err != nil {
		return nil, err
	}
	srInfo, err := sr.Lstat(".")
	if err == nil && os.SameFile(st, srInfo) && verifyStageMarker(sr, wantID, uid) {
		return sr, nil
	}
	_ = sr.Close()
	return nil, errUploadStageChanged
}

func syncRootDir(r *os.Root, rel string) error {
	d, err := r.Open(rel)
	if err != nil {
		return err
	}
	err = d.Sync()
	_ = d.Close()
	return err
}

func removeVerifiedStageDir(ur *os.Root, musicRoot, uploadDir, stageBase, expectedID string, uid int, beforeRemove func(string)) bool {
	if ur == nil {
		var err error
		if ur, _, err = openUploadParentRoot(musicRoot, uploadDir, false); err != nil {
			return false
		}
		defer func() { _ = ur.Close() }()
	}
	sr, err := openVerifiedStageRoot(ur, stageBase, expectedID, uid)
	if err != nil {
		return false
	}
	var paths []string
	err = fs.WalkDir(sr.FS(), ".", func(p string, _ fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		info, statErr := sr.Lstat(p)
		if statErr != nil || !ownedByUID(info, uid) {
			return cmp.Or(statErr, fs.ErrPermission)
		}
		if p != "." && p != uploadStageMarker {
			paths = append(paths, p)
		}
		return nil
	})
	if err != nil {
		_ = sr.Close()
		return false
	}
	if beforeRemove != nil {
		beforeRemove(stageBase)
	}
	// Remove children bottom-up through the pinned staging root so a directory
	// swap at stageBase can never redirect recursive deletion.
	for i := len(paths) - 1; i >= 0; i-- {
		if err := sr.Remove(paths[i]); err != nil && !errors.Is(err, fs.ErrNotExist) {
			_ = sr.Close()
			return false
		}
	}
	srInfo, srErr := sr.Lstat(".")
	curInfo, curErr := ur.Lstat(stageBase)
	if srErr != nil || curErr != nil || !os.SameFile(srInfo, curInfo) {
		_ = sr.Close()
		return false
	}
	if err := sr.Remove(uploadStageMarker); err != nil && !errors.Is(err, fs.ErrNotExist) {
		_ = sr.Close()
		return false
	}
	_ = sr.Close()
	uf, err := ur.Open(".")
	if err != nil {
		return false
	}
	defer func() { _ = uf.Close() }()
	return removeEmptyDirAt(uf, stageBase) == nil
}

// openStageFile opens or creates a 1- or 2-segment regular file inside sr.
func openStageFile(sr *os.Root, rel string, flag int) (*os.File, fs.FileInfo, error) {
	sub, leaf, hasSub := strings.Cut(rel, "/")
	if !isSingleSegment(sub) || (hasSub && !isSingleSegment(leaf)) {
		return nil, nil, fs.ErrInvalid
	}
	if hasSub {
		if flag&os.O_CREATE != 0 {
			if err := sr.Mkdir(sub, 0o755); err != nil && !errors.Is(err, fs.ErrExist) {
				return nil, nil, err
			}
		}
		if err := dirOnlyErr(sr.Lstat(sub)); err != nil {
			return nil, nil, err
		}
	}
	openFlag := flag
	if flag&os.O_CREATE == 0 {
		if st, err := sr.Lstat(rel); err != nil || !st.Mode().IsRegular() {
			return nil, nil, cmp.Or(err, fs.ErrInvalid)
		}
		openFlag |= syscall.O_NONBLOCK
	}
	fh, err := sr.OpenFile(rel, openFlag, 0o644)
	if err != nil {
		return nil, nil, err
	}
	st, err := fh.Stat()
	if err != nil || !st.Mode().IsRegular() {
		_ = fh.Close()
		return nil, nil, cmp.Or(err, fs.ErrInvalid)
	}
	return fh, st, nil
}

// resolveUploadDir returns the on-disk spelling of uploadDir beneath root when
// an existing entry resolves to it (e.g. "Uploads" for "uploads" on APFS).
func resolveUploadDir(root, uploadDir string) string {
	cleanRoot := filepath.Clean(root)
	if root == "" || !isSingleSegment(uploadDir) || dirOnlyErr(os.Lstat(cleanRoot)) != nil {
		return uploadDir
	}
	mr, err := os.OpenRoot(cleanRoot)
	if err != nil {
		return uploadDir
	}
	defer func() { _ = mr.Close() }()
	if target, err := mr.Lstat(uploadDir); err == nil {
		if entries, err := fs.ReadDir(mr.FS(), "."); err == nil && !slices.ContainsFunc(entries, func(e fs.DirEntry) bool { return e.Name() == uploadDir }) {
			for _, e := range entries {
				if info, err := mr.Lstat(e.Name()); err == nil && os.SameFile(info, target) {
					return e.Name()
				}
			}
		}
	}
	return uploadDir
}

func (m *Module) resolvedUploadDir() string { return resolveUploadDir(m.root, m.uploadDir) }

// sweepUploadStaging removes abandoned .shelf-upload-* staging folders owned by
// uid and carrying a valid marker, refusing symlinks at root or uploadDir.
func sweepUploadStaging(root, uploadDir string, uid int) (int, error) {
	ur, _, err := openUploadParentRoot(root, resolveUploadDir(root, uploadDir), false)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, fs.ErrInvalid) || errors.Is(err, syscall.ELOOP) || errors.Is(err, syscall.ENOTDIR) {
			return 0, nil
		}
		return 0, err
	}
	defer func() { _ = ur.Close() }()
	entries, err := fs.ReadDir(ur.FS(), ".")
	removed := 0
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), uploadStagePrefix) && removeVerifiedStageDir(ur, "", "", e.Name(), "", uid, nil) {
			removed++
		}
	}
	return removed, err
}

func capFirst(s string) string {
	if s == "" {
		return ""
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

func cleanReleaseFolderName(raw string) (string, string) {
	switch name := strings.TrimSpace(raw); {
	case name == "":
		return "", "Folder name is required"
	case len(name) > 240:
		return "", "Folder name is too long"
	case name == "." || name == ".." || dotEntry(name):
		return "", "Folder name can't start with a single dot"
	case strings.ContainsAny(name, `/\`):
		return "", "Folder name can't include slashes"
	case hasControl(name):
		return "", "Folder name contains invalid control characters"
	case slices.ContainsFunc(systemDirs, func(s string) bool { return strings.EqualFold(s, name) }):
		return "", "Folder name is reserved"
	case discFolder.MatchString(name):
		return "", "Folder name can't be a disc folder like CD 1"
	default:
		return name, ""
	}
}

func isSkippedSystemFile(segments []string) (string, bool) {
	base := segments[len(segments)-1]
	switch lower := strings.ToLower(base); {
	case strings.EqualFold(segments[0], "__macosx") || slices.ContainsFunc(segments, func(s string) bool { return strings.HasPrefix(s, "._") }):
		return "macOS metadata", true
	case lower == ".ds_store" || lower == "thumbs.db" || lower == "desktop.ini":
		return "System file", true
	case lower == "shelf.txt":
		return "Reserved by Shelf", true
	case lower == ".ndignore":
		return "Reserved by Navidrome", true
	case slices.ContainsFunc(segments, dotEntry):
		return "Hidden file", true
	case strings.EqualFold(path.Ext(base), ".mp4"):
		return "MP4 is not audio in Shelf", true
	}
	return "", false
}

func planUploadFiles(inputs []uploadInputFile, maxBytes int64, rules *tagio.Rules) (uploadPlan, error) {
	var plan uploadPlan
	switch {
	case len(inputs) == 0:
		return plan, errors.New("select at least one audio file")
	case len(inputs) > uploadMaxRawEntries:
		return plan, fmt.Errorf("an album upload can inspect at most %d entries", uploadMaxRawEntries)
	}
	seenDest, seenDirs, hasCue := map[string]bool{}, map[string]string{}, false
	for _, in := range inputs {
		segs, ok := validUploadPath(in.Path)
		if !ok {
			return plan, fmt.Errorf("invalid file path: %s", in.Path)
		}
		if reason, skip := isSkippedSystemFile(segs); skip {
			plan.skipped = append(plan.skipped, uploadSkipped{Path: in.Path, Reason: reason})
			continue
		}
		key, dirKey := strings.ToLower(in.Path), strings.ToLower(segs[0])
		switch {
		case len(segs) > 2:
			return plan, fmt.Errorf("nested subfolders deeper than one level are not supported: %s", in.Path)
		case len(segs) == 2 && slices.ContainsFunc(systemDirs, func(s string) bool { return strings.EqualFold(s, segs[0]) }):
			return plan, fmt.Errorf("subfolder name is reserved: %s", segs[0])
		case in.Size < 0:
			return plan, fmt.Errorf("invalid file size for %s", in.Path)
		case len(plan.files) >= uploadMaxFiles:
			return plan, fmt.Errorf("an album upload can hold at most %d files", uploadMaxFiles)
		case in.Size > maxBytes-plan.totalBytes:
			return plan, fmt.Errorf("album exceeds the %s upload limit", sizeText(maxBytes))
		case seenDest[key] || (len(segs) == 1 && seenDirs[key] != "") || (len(segs) == 2 && seenDest[dirKey]):
			return plan, fmt.Errorf("duplicate file name: %s", in.Path)
		case len(segs) == 2 && seenDirs[dirKey] != "" && seenDirs[dirKey] != segs[0]:
			return plan, fmt.Errorf("inconsistent subfolder name: %s", segs[0])
		}
		if len(segs) == 2 {
			seenDirs[dirKey] = segs[0]
		}
		seenDest[key] = true
		isAudio := tagio.FormatOf(in.Path) != nil
		if isAudio {
			plan.audioFiles++
		}
		hasCue = hasCue || strings.EqualFold(path.Ext(in.Path), ".cue")
		plan.totalBytes += in.Size
		plan.files = append(plan.files, uploadFileJSON{Index: len(plan.files), SourcePath: in.Path, DestPath: in.Path, Size: in.Size, Audio: isAudio})
	}
	if plan.audioFiles == 0 {
		return plan, errors.New("no supported audio files found")
	}
	if hasCue && plan.audioFiles == 1 {
		plan.warnings = append(plan.warnings, "CUE sheets are not split. Shelf will upload 1 audio track.")
	}
	// Auto-promote a single root JPEG/PNG when no standard Navidrome cover file exists.
	hasStd, promoIdx, promoCount := false, 0, 0
	for i, f := range plan.files {
		if strings.Contains(f.DestPath, "/") {
			continue
		}
		if isRecognizedCover(rules, f.DestPath) {
			hasStd = true
			break
		}
		if ext := strings.ToLower(path.Ext(f.DestPath)); ext == ".jpg" || ext == ".jpeg" || ext == ".png" {
			promoIdx, promoCount = i, promoCount+1
		}
	}
	if !hasStd && promoCount == 1 {
		f := &plan.files[promoIdx]
		ext := strings.Replace(strings.ToLower(path.Ext(f.DestPath)), ".jpeg", ".jpg", 1)
		if target := promotedCoverTarget(rules, ext); target != "" && !seenDest[target] && seenDirs[target] == "" {
			f.DestPath, f.CoverPromoted, plan.coverPromoted = target, true, f.SourcePath+" to "+target
		}
	}
	return plan, nil
}

func foldersOverlap(a, b string) bool {
	a, b = strings.ToLower(strings.Trim(path.Clean(strings.TrimSpace(a)), "/")), strings.ToLower(strings.Trim(path.Clean(strings.TrimSpace(b)), "/"))
	return a != "" && a != "." && b != "" && b != "." && (a == b || strings.HasPrefix(a, b+"/") || strings.HasPrefix(b, a+"/"))
}

func loadIgnorePatternsFromRoot(r *os.Root) (patterns []string, skipAll bool) {
	st, err := r.Lstat(".ndignore")
	if err != nil || !st.Mode().IsRegular() {
		return nil, false
	}
	f, err := r.OpenFile(".ndignore", os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, false
	}
	defer func() { _ = f.Close() }()
	fst, err := f.Stat()
	if err != nil || !fst.Mode().IsRegular() {
		return nil, false
	}
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		if line := strings.TrimSpace(sc.Text()); line != "" && !strings.HasPrefix(line, "#") {
			patterns = append(patterns, line)
		}
	}
	if sc.Err() != nil {
		return patterns, false
	}
	return patterns, len(patterns) == 0
}

// uploadIgnoreChecker reads inherited .ndignore rules from verified root and
// uploadDir directories only, refusing symlinks and FIFOs and never descending
// into a candidate destination folder.
func uploadIgnoreChecker(musicRoot, uploadDir string) (*ignoreChecker, bool) {
	cleanRoot := filepath.Clean(musicRoot)
	if musicRoot == "" || dirOnlyErr(os.Lstat(cleanRoot)) != nil {
		return nil, true
	}
	mr, err := os.OpenRoot(cleanRoot)
	if err != nil {
		return nil, true
	}
	defer func() { _ = mr.Close() }()
	var c ignoreChecker
	patterns, skipAll := loadIgnorePatternsFromRoot(mr)
	if skipAll {
		return nil, true
	}
	c.pushPatterns(patterns)
	if uploadDir == "" {
		return &c, false
	}
	if !isSingleSegment(uploadDir) || c.ignored(uploadDir) {
		return nil, true
	}
	switch err := dirOnlyErr(mr.Lstat(uploadDir)); {
	case errors.Is(err, fs.ErrNotExist):
		return &c, false
	case err != nil:
		return nil, true
	}
	ur, err := mr.OpenRoot(uploadDir)
	if err != nil {
		return nil, true
	}
	defer func() { _ = ur.Close() }()
	patterns, skipAll = loadIgnorePatternsFromRoot(ur)
	if skipAll {
		return nil, true
	}
	c.pushPatterns(patterns)
	return &c, false
}

func (m *Module) checkUploadDestination(ctx context.Context, relFolder, skipSessionID, authorID string) uploadErr {
	if m.root == "" || dirOnlyErr(os.Lstat(filepath.Clean(m.root))) != nil {
		return lockedErr("The music folder is not available")
	}
	uploadDir, _, _ := strings.Cut(relFolder, "/")
	uploadDir = cmp.Or(uploadDir, m.resolvedUploadDir())
	uploadsAbs := filepath.Join(m.root, uploadDir)
	switch err := dirOnlyErr(os.Lstat(uploadsAbs)); {
	case errors.Is(err, fs.ErrNotExist) && !tagio.WritableDir(m.root):
		return lockedErr("Shelf can't create the upload folder in the music folder")
	case errors.Is(err, syscall.ELOOP), errors.Is(err, syscall.ENOTDIR):
		return lockedErr("The upload folder is not a regular directory")
	case err != nil && !errors.Is(err, fs.ErrNotExist):
		return lockedErr("Shelf can't inspect the upload folder")
	case err == nil && !tagio.WritableDir(uploadsAbs):
		return lockedErr("Shelf can't write in the upload folder")
	}
	m.uploads.mu.Lock()
	_, expired := m.uploads.collectExpiredLocked()
	_, _, _, conflict := m.uploads.activeLocked(relFolder, skipSessionID, authorID, m.uploads.now())
	m.uploads.mu.Unlock()
	m.uploads.removeTargets(expired)
	switch _, err := os.Lstat(m.abs(relFolder)); {
	case conflict.status != 0:
		return conflict
	case err == nil:
		return uploadErr{http.StatusConflict, uploadReasonExists, "Folder already exists"}
	case !errors.Is(err, fs.ErrNotExist):
		return lockedErr("Shelf can't check the destination folder")
	}
	if ic, ignored := uploadIgnoreChecker(m.root, uploadDir); ignored || ic == nil || ic.ignored(relFolder) {
		return refusedErr("Destination folder is ignored by .ndignore")
	}
	if busy := m.writer(nil).Busy; busy != nil && (busy(uploadsAbs) || busy(m.abs(relFolder))) {
		return uploadErr{http.StatusConflict, ReasonBusy, "A download is writing in this folder"}
	}
	if m.store.db != nil {
		var folders []string
		if err := m.store.db.R.SelectContext(ctx, &folders, `SELECT folder FROM library_changes WHERE kind = ? AND state IN (?, ?)`, KindDelete, StateQueued, StateWriting); err != nil {
			return uploadErr{http.StatusServiceUnavailable, "", "Shelf can't check pending deletes right now"}
		}
		if slices.ContainsFunc(folders, func(f string) bool { return foldersOverlap(f, relFolder) }) {
			return uploadErr{http.StatusConflict, ReasonBusy, capFirst(errDeleting.Error())}
		}
	}
	return uploadErr{}
}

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
	var title, artist string
	if ue := func() uploadErr {
		if ue := m.checkUploadDestination(bg, sess.relFolder, sess.id, sess.authorID); ue.status != 0 {
			return ue
		}
		if sess.archive && !sess.extracted {
			if err := m.extractUploadZip(sess, sr); err != nil {
				if errors.Is(err, errUploadZipNoSpace) {
					return errUploadZipNoSpace
				}
				if errors.Is(err, errUploadStageChanged) {
					return errUploadStageChanged
				}
				return refusedErr(capFirst(err.Error()))
			}
		} else if !sess.archive {
			for i := range sess.files {
				if f := &sess.files[i]; f.Size == 0 && !f.created {
					fh, st, err := openStageFile(sr, f.DestPath, os.O_RDWR|os.O_CREATE|os.O_EXCL)
					if err != nil {
						if isStageCollision(err) {
							return refusedErr(fmt.Sprintf("Duplicate file name: %s", f.SourcePath))
						}
						return lockedErr("Shelf can't write staged files")
					}
					_ = fh.Close()
					f.statInfo = st
					f.created = true
				}
			}
		}
		var err error
		if title, artist, err = m.verifyStagedUpload(sess, ur, sr, uploadsAbs); err != nil {
			if errors.Is(err, errUploadStageChanged) {
				return errUploadStageChanged
			}
			return refusedErr(capFirst(err.Error()))
		}
		if m.uploads.afterVerify != nil {
			m.uploads.afterVerify(sess)
		}
		if ue := m.checkUploadDestination(bg, sess.relFolder, sess.id, sess.authorID); ue.status != 0 {
			return ue
		}
		ic, ignored := uploadIgnoreChecker(m.root, sess.uploadDir)
		if ignored || ic == nil || ic.ignored(sess.relFolder) {
			return refusedErr("Destination folder is ignored by .ndignore")
		}
		synced := map[string]bool{}
		for _, f := range sess.files {
			sub, _, inSub := strings.Cut(f.DestPath, "/")
			if f.Audio {
				if inSub && ic.ignored(path.Join(sess.relFolder, sub)) {
					return refusedErr(fmt.Sprintf("Audio subfolder %s is ignored by .ndignore", sub))
				}
				if ic.ignored(path.Join(sess.relFolder, f.DestPath)) {
					return refusedErr(fmt.Sprintf("Audio file %s is ignored by .ndignore", f.SourcePath))
				}
			}
			if inSub {
				synced[sub] = true
			}
		}
		for sub := range synced {
			_ = syncRootDir(sr, sub)
		}
		_ = syncRootDir(sr, ".")
		urInfo, urErr := ur.Lstat(".")
		upInfo, upErr := os.Lstat(uploadsAbs)
		srInfo, srErr := sr.Lstat(".")
		curInfo, curErr := ur.Lstat(sess.stageBase)
		if dirOnlyErr(os.Lstat(filepath.Clean(m.root))) != nil || urErr != nil || upErr != nil || !os.SameFile(urInfo, upInfo) ||
			srErr != nil || curErr != nil || !os.SameFile(srInfo, curInfo) || !verifyStageMarker(sr, sess.id, os.Getuid()) {
			return errUploadStageChanged
		}
		if err := renameNoReplaceDirAt(uf, sess.stageBase, sess.folderName); err != nil {
			if errors.Is(err, syscall.EEXIST) || errors.Is(err, syscall.ENOTEMPTY) || errors.Is(err, fs.ErrExist) {
				return uploadErr{http.StatusConflict, uploadReasonExists, "Folder already exists"}
			}
			m.log.Error("library: publish upload folder", "folder", sess.relFolder, "error", err)
			return lockedErr("Shelf couldn't publish the album folder")
		}
		return uploadErr{}
	}(); ue.status != 0 {
		if ue.reason == ReasonBusy || ue.status == http.StatusServiceUnavailable {
			m.uploads.mu.Lock()
			sess.state, sess.updatedAt = uploadStateUploading, m.uploads.now()
			m.uploads.mu.Unlock()
			return ue.reply(c)
		}
		return m.failUpload(c, sess, ur, ue)
	}
	// sr remains pinned to the published directory inode across the rename.
	_ = sr.Remove(uploadStageMarker)
	_ = syncRootDir(sr, ".")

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

func isRecognizedCover(rules *tagio.Rules, base string) bool {
	lower := strings.ToLower(base)
	return imageExts[path.Ext(lower)] && slices.ContainsFunc(cmp.Or(rules, tagio.DefaultRules()).CoverNames(), func(p string) bool {
		ok, _ := path.Match(strings.ToLower(p), lower)
		return ok
	})
}

// promotedCoverTarget chooses a root cover filename accepted by rules for ext
// (".jpg" or ".png"), preferring "cover"+ext when CoverNames accepts it.
func promotedCoverTarget(rules *tagio.Rules, ext string) string {
	patterns := cmp.Or(rules, tagio.DefaultRules()).CoverNames()
	if slices.ContainsFunc(patterns, func(p string) bool { ok, _ := path.Match(strings.ToLower(p), "cover"+ext); return ok }) {
		return "cover" + ext
	}
	for _, p := range patterns {
		lower := strings.ToLower(strings.TrimSpace(p))
		if lower == "" || strings.ContainsAny(lower, `/\`) {
			continue
		}
		var cand string
		if stem, ok := strings.CutSuffix(lower, ".*"); ok && isSingleSegment(stem) && !strings.ContainsAny(stem, "*?[]") && !dotEntry(stem) {
			cand = stem + ext
		} else if !strings.ContainsAny(lower, "*?[]") && path.Ext(lower) == ext && !dotEntry(lower) {
			cand = lower
		}
		if cand != "" && cand != "shelf.txt" && cand != ".ndignore" {
			if ok, _ := path.Match(lower, cand); ok {
				return cand
			}
		}
	}
	return ""
}

func stageNameCollides(sr *os.Root, sess *uploadSession, skipIdx int, name string) bool {
	_, err := sr.Lstat(name)
	return err == nil || slices.ContainsFunc(sess.files, func(o uploadFileJSON) bool {
		sub, _, ok := strings.Cut(o.DestPath, "/")
		return o.Index != skipIdx && (strings.EqualFold(o.DestPath, name) || (ok && strings.EqualFold(sub, name)))
	})
}

func (m *Module) verifyStagedUpload(sess *uploadSession, ur, sr *os.Root, uploadsAbs string) (title, artist string, err error) {
	rules, coverMaxBytes, uid := m.currentRules(), cmp.Or(m.uploads.coverLimitBytes, uploadLimit), os.Getuid()
	audioSubs := map[string]bool{}
	for _, f := range sess.files {
		if sub, _, ok := strings.Cut(f.DestPath, "/"); f.Audio && ok {
			audioSubs[strings.ToLower(sub)] = true
		}
	}
	urInfo, urErr := ur.Lstat(".")
	srInfo, srErr := sr.Lstat(".")
	if urErr != nil || srErr != nil {
		return "", "", errUploadStageChanged
	}
	for i := range sess.files {
		f := &sess.files[i]
		st, err := sr.Lstat(f.DestPath)
		if err != nil || !st.Mode().IsRegular() || !ownedByUID(st, uid) || !singleLink(st) || st.Size() != f.Size || (f.statInfo != nil && !os.SameFile(f.statInfo, st)) {
			return "", "", fmt.Errorf("staged file %s is missing or incomplete", f.SourcePath)
		}
		if f.Audio {
			abs := filepath.Join(sess.stageDir, filepath.FromSlash(f.DestPath))
			// tagio.Read opens a path in WASI; verify path components resolve to the
			// pinned staging directory and file inode before and after reading.
			if dirOnlyErr(os.Lstat(filepath.Clean(m.root))) != nil {
				return "", "", errUploadStageChanged
			}
			upSt, upErr := os.Lstat(uploadsAbs)
			curSt, curErr := ur.Lstat(sess.stageBase)
			absSt, absErr := os.Lstat(abs)
			if upErr != nil || curErr != nil || absErr != nil || !os.SameFile(urInfo, upSt) || !os.SameFile(srInfo, curSt) || !os.SameFile(st, absSt) {
				return "", "", errUploadStageChanged
			}
			tf, readErr := tagio.Read(abs)
			if readErr != nil {
				msg := strings.ReplaceAll(strings.ReplaceAll(readErr.Error(), abs+": ", ""), sess.stageDir+string(filepath.Separator), "")
				return "", "", fmt.Errorf("unreadable audio file %s: %s", f.SourcePath, msg)
			}
			st2, err2 := sr.Lstat(f.DestPath)
			absSt2, err3 := os.Lstat(abs)
			if err2 != nil || err3 != nil || !os.SameFile(st, st2) || !os.SameFile(st, absSt2) || !st2.Mode().IsRegular() || !ownedByUID(st2, uid) || !singleLink(st2) || st2.Size() != f.Size || !st2.ModTime().Equal(st.ModTime()) {
				return "", "", errUploadStageChanged
			}
			if title == "" {
				v := rules.View(tf, sess.relFolder+"/"+f.DestPath)
				title, artist = v.Album(), cmp.Or(v.AlbumArtist(), v.Artist())
			}
			continue
		}
		sub, _, inSub := strings.Cut(f.DestPath, "/")
		base := path.Base(f.DestPath)
		ext := strings.ToLower(path.Ext(base))
		if (inSub && !audioSubs[strings.ToLower(sub)]) || (!f.CoverPromoted && !isRecognizedCover(rules, base)) {
			continue
		}
		fh, fst, openErr := openStageFile(sr, f.DestPath, os.O_RDONLY)
		if openErr != nil {
			return "", "", fmt.Errorf("staged file %s is missing or incomplete", f.SourcePath)
		}
		if !os.SameFile(st, fst) || !ownedByUID(fst, uid) || !singleLink(fst) || fst.Size() != f.Size {
			_ = fh.Close()
			return "", "", errUploadStageChanged
		}
		format, imgErr := m.validateCover(fh, fst.Size(), ext, coverMaxBytes, f.CoverPromoted || ext == ".jpg" || ext == ".jpeg" || ext == ".png")
		_ = fh.Close()
		if imgErr != nil {
			return "", "", fmt.Errorf("invalid cover image %s: %v", f.SourcePath, imgErr)
		}
		if f.CoverPromoted && !inSub {
			want := promotedCoverTarget(rules, map[string]string{"jpeg": ".jpg", "png": ".png"}[format])
			if want == "" || (f.DestPath != want && stageNameCollides(sr, sess, i, want)) {
				if _, err := sr.Lstat(f.SourcePath); !errors.Is(err, fs.ErrNotExist) || sr.Rename(f.DestPath, f.SourcePath) != nil {
					return "", "", fmt.Errorf("could not preserve artwork %s", f.SourcePath)
				}
				f.DestPath, f.CoverPromoted, sess.coverPromoted = f.SourcePath, false, ""
			} else if f.DestPath != want {
				if err := sr.Rename(f.DestPath, want); err != nil {
					return "", "", fmt.Errorf("could not rename promoted cover %s to %s", f.SourcePath, want)
				}
				f.DestPath, sess.coverPromoted = want, f.SourcePath+" to "+want
			}
		}
	}
	return title, artist, nil
}

func (m *Module) validateCover(fh *os.File, size int64, ext string, maxBytes int64, decodeJPEGOrPNG bool) (string, error) {
	switch {
	case size <= 0:
		return "", errors.New("cover image is empty")
	case size > maxBytes:
		return "", fmt.Errorf("cover exceeds the %s limit", sizeText(maxBytes))
	case decodeJPEGOrPNG || ext == ".gif":
		cfg, format, err := image.DecodeConfig(fh)
		switch {
		case err != nil || (!decodeJPEGOrPNG && format != "gif"):
			return "", errors.New("image could not be decoded")
		case decodeJPEGOrPNG && format != "jpeg" && format != "png":
			return "", errors.New("cover must be a JPEG or PNG")
		case cfg.Width <= 0 || cfg.Height <= 0 || uint64(cfg.Width) > thumbMaxPixels/uint64(cfg.Height):
			return "", errors.New("cover dimensions are too large")
		case !decodeJPEGOrPNG:
			return format, nil
		}
		if _, err := fh.Seek(0, io.SeekStart); err != nil {
			return "", errors.New("could not read cover image")
		}
		m.coverInputMu.Lock()
		_, _, err = image.Decode(fh)
		m.coverInputMu.Unlock()
		if err != nil {
			return "", errors.New("image is truncated or damaged")
		}
		return format, nil
	}
	var head [64]byte
	n, err := io.ReadFull(fh, head[:])
	switch {
	case err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF):
		return "", errors.New("could not read cover image")
	case ext == ".webp" && (n < 12 || string(head[:4]) != "RIFF" || string(head[8:12]) != "WEBP"):
		return "", errors.New("cover is not a valid WebP image")
	case ext == ".bmp" && (n < 2 || head[0] != 'B' || head[1] != 'M'):
		return "", errors.New("cover is not a valid BMP image")
	case ext == ".avif" && !isAVIF(head[:n]) && (n < 12 || string(head[4:8]) != "ftyp" || !bytes.Contains(head[8:n], []byte("mif1"))):
		return "", errors.New("cover is not a valid AVIF image")
	case ext != ".webp" && ext != ".bmp" && ext != ".avif":
		return "", errors.New("unsupported cover format")
	}
	return ext[1:], nil
}

// checkZipEOCDLimits inspects the ZIP EOCD (and ZIP64 EOCD when sentinels are
// set) and walks the real central-directory headers within bounded entry and
// byte limits before zip.NewReader allocates slices for them.
func checkZipEOCDLimits(r io.ReaderAt, size int64) error {
	if size < 22 {
		return errBadZip
	}
	buf := make([]byte, min(size, int64(65535+22)))
	if _, err := r.ReadAt(buf, size-int64(len(buf))); err != nil && !errors.Is(err, io.EOF) {
		return errBadZip
	}
	le, eocdPos := binary.LittleEndian, -1
	for i := len(buf) - 22; i >= 0; i-- {
		if le.Uint32(buf[i:i+4]) == 0x06054b50 && int(le.Uint16(buf[i+20:i+22]))+22+i <= len(buf) {
			eocdPos = i
			break
		}
	}
	if eocdPos < 0 {
		return errBadZip
	}
	dirEndOff := size - int64(len(buf)) + int64(eocdPos)
	entries := uint64(le.Uint16(buf[eocdPos+10 : eocdPos+12]))
	cdSize := uint64(le.Uint32(buf[eocdPos+12 : eocdPos+16]))
	cdOff := uint64(le.Uint32(buf[eocdPos+16 : eocdPos+20]))
	if entries == 0xffff || cdSize == 0xffffffff || cdOff == 0xffffffff {
		readExact := func(p []byte, off int64) bool { _, err := r.ReadAt(p, off); return err == nil }
		var loc [20]byte
		var z64 [56]byte
		if dirEndOff < 20 || !readExact(loc[:], dirEndOff-20) || le.Uint32(loc[:4]) != 0x07064b50 || le.Uint32(loc[4:8]) != 0 || le.Uint32(loc[16:20]) != 1 {
			return errBadZip
		}
		z64Off := le.Uint64(loc[8:16])
		if z64Off > uint64(size) || uint64(size)-z64Off < 56 || !readExact(z64[:], int64(z64Off)) || le.Uint32(z64[:4]) != 0x06064b50 {
			return errBadZip
		}
		dirEndOff = int64(z64Off)
		entries, cdSize, cdOff = le.Uint64(z64[32:40]), le.Uint64(z64[40:48]), le.Uint64(z64[48:56])
	}
	switch {
	case entries > uploadMaxRawEntries:
		return fmt.Errorf("ZIP archive contains more than %d entries", uploadMaxRawEntries)
	case cdSize > uploadMaxZipCDBytes:
		return errors.New("ZIP archive directory is too large")
	case cdOff > math.MaxInt64:
		return errBadZip
	}
	startOff := dirEndOff - int64(cdSize)
	if startOff < 0 || startOff >= size {
		return errBadZip
	}
	readCDHdr := func(off int64) (int64, bool) {
		if off < 0 || size-off < 46 {
			return 0, false
		}
		var hdr [46]byte
		if _, err := r.ReadAt(hdr[:], off); err != nil || le.Uint32(hdr[:4]) != 0x02014b50 {
			return 0, false
		}
		recLen := int64(46) + int64(le.Uint16(hdr[28:30])) + int64(le.Uint16(hdr[30:32])) + int64(le.Uint16(hdr[32:34]))
		if recLen > size-off {
			return 0, false
		}
		return recLen, true
	}
	walkCD := func(off int64) (uint64, error) {
		var count, span uint64
		for pos := off; ; {
			recLen, ok := readCDHdr(pos)
			if !ok {
				return count, nil
			}
			count++
			span += uint64(recLen)
			switch {
			case count > uploadMaxRawEntries:
				return 0, fmt.Errorf("ZIP archive contains more than %d entries", uploadMaxRawEntries)
			case span > uploadMaxZipCDBytes:
				return 0, errors.New("ZIP archive directory is too large")
			}
			pos += recLen
		}
	}
	// Check both offsets archive/zip may read when baseOffset > 0 so an archive
	// cannot exceed limits along either branch.
	countStart, err := walkCD(startOff)
	if err != nil {
		return err
	}
	matched := countStart == entries
	if cdOff < uint64(startOff) {
		countZero, err := walkCD(int64(cdOff))
		if err != nil {
			return err
		}
		if _, hasZeroHdr := readCDHdr(int64(cdOff)); hasZeroHdr {
			matched = matched || countZero == entries
		}
	}
	if !matched {
		return errBadZip
	}
	return nil
}

func (m *Module) extractUploadZip(sess *uploadSession, sr *os.Root) error {
	maxBytes, uid := cmp.Or(m.uploads.maxBytes, uploadMaxTotalBytes), os.Getuid()
	defer sess.closeActive()
	if len(sess.files) != 1 || sess.activeFH == nil || sess.activeIdx != 0 {
		return errUploadStageChanged
	}
	af := sess.activeFH
	pathSt, pathErr := sr.Lstat(uploadArchiveFileName)
	st, fdErr := af.Stat()
	if pathErr != nil || fdErr != nil || !pathSt.Mode().IsRegular() || !st.Mode().IsRegular() ||
		!os.SameFile(st, pathSt) || !ownedByUID(st, uid) || !singleLink(st) || st.Size() != sess.files[0].Size {
		return errUploadStageChanged
	}
	if err := checkZipEOCDLimits(af, st.Size()); err != nil {
		return err
	}
	zr, err := zip.NewReader(af, st.Size())
	switch {
	case err != nil:
		return errBadZip
	case len(zr.File) > uploadMaxRawEntries:
		return fmt.Errorf("ZIP archive contains more than %d entries", uploadMaxRawEntries)
	}
	var inputs []uploadInputFile
	var zfiles []*zip.File
	commonRoot, canUnwrap := "", true
	for _, zf := range zr.File {
		switch {
		case zf.Flags&0x1 != 0:
			return errors.New("encrypted ZIP archives are not supported")
		case zf.Mode()&fs.ModeSymlink != 0:
			return errors.New("ZIP archive contains a symbolic link")
		case zf.FileInfo().IsDir() || strings.HasSuffix(zf.Name, "/") || strings.HasSuffix(zf.Name, `\`):
			continue
		}
		norm := strings.ReplaceAll(zf.Name, `\`, "/")
		segs, ok := validUploadPath(norm)
		switch {
		case !utf8.ValidString(norm):
			return errors.New("ZIP archive contains a non-UTF-8 file name")
		case !ok:
			return fmt.Errorf("invalid path in ZIP archive: %s", zf.Name)
		case zf.UncompressedSize64 > uint64(maxBytes):
			return fmt.Errorf("ZIP archive exceeds the %s upload limit", sizeText(maxBytes))
		}
		if _, skip := isSkippedSystemFile(segs); !skip {
			if len(segs) < 2 || (commonRoot != "" && segs[0] != commonRoot) {
				canUnwrap = false
			} else {
				commonRoot = segs[0]
			}
		}
		inputs, zfiles = append(inputs, uploadInputFile{Path: norm, Size: int64(zf.UncompressedSize64)}), append(zfiles, zf)
	}
	bySource := make(map[string]*zip.File, len(inputs))
	for i := range inputs {
		if canUnwrap && commonRoot != "" {
			inputs[i].Path = strings.TrimPrefix(inputs[i].Path, commonRoot+"/")
		}
		if _, exists := bySource[inputs[i].Path]; !exists {
			bySource[inputs[i].Path] = zfiles[i]
		}
	}
	plan, err := planUploadFiles(inputs, maxBytes, m.currentRules())
	if err != nil {
		return err
	}
	m.uploads.mu.Lock()
	_, _, reserved, _ := m.uploads.activeLocked("", sess.id, "", time.Time{})
	hasSpace := m.uploads.hasSpaceLocked(sess.stageDir, reserved, uint64(plan.totalBytes))
	if hasSpace {
		sess.reservedBytes = sess.writtenBytes + uint64(plan.totalBytes)
	}
	m.uploads.mu.Unlock()
	if !hasSpace {
		return errUploadZipNoSpace
	}
	var total int64
	for i := range plan.files {
		f := &plan.files[i]
		rc, err := bySource[f.SourcePath].Open()
		if err != nil {
			return fmt.Errorf("could not read %s from ZIP archive", f.SourcePath)
		}
		fh, st, openErr := openStageFile(sr, f.DestPath, os.O_RDWR|os.O_CREATE|os.O_EXCL)
		if openErr != nil {
			_ = rc.Close()
			if isStageCollision(openErr) {
				return fmt.Errorf("duplicate file name: %s", f.SourcePath)
			}
			return fmt.Errorf("could not extract %s", f.SourcePath)
		}
		rem := maxBytes - total
		limit := min(rem, f.Size)
		n, copyErr := io.Copy(fh, io.LimitReader(rc, limit+1))
		cErr, sErr, fErr := rc.Close(), fh.Sync(), fh.Close()
		switch {
		case copyErr != nil || cErr != nil || sErr != nil || fErr != nil:
			return fmt.Errorf("could not extract %s from ZIP archive", f.SourcePath)
		case n > rem:
			return fmt.Errorf("ZIP archive exceeds the %s upload limit", sizeText(maxBytes))
		case n != f.Size:
			return fmt.Errorf("ZIP entry %s size does not match archive header", f.SourcePath)
		}
		m.uploads.mu.Lock()
		sess.writtenBytes += uint64(n)
		m.uploads.mu.Unlock()
		total += n
		f.Size, f.Received, f.created, f.statInfo = n, n, true, st
	}
	if m.uploads.beforeArchiveRemove != nil {
		m.uploads.beforeArchiveRemove(sess)
	}
	cur, curErr := sr.Lstat(uploadArchiveFileName)
	if curErr != nil || !os.SameFile(st, cur) || !ownedByUID(cur, uid) || !singleLink(cur) {
		return errUploadStageChanged
	}
	if err := sr.Remove(uploadArchiveFileName); err != nil {
		return errUploadStageChanged
	}
	plan.totalBytes = total
	m.uploads.mu.Lock()
	sess.reservedBytes, sess.writtenBytes = uint64(total), uint64(total)
	m.uploads.mu.Unlock()
	sess.extracted, sess.uploadPlan = true, plan
	return nil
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
