package library

import (
	"errors"
	"io/fs"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/labstack/echo/v5"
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

func capFirst(s string) string {
	if s == "" {
		return ""
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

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
