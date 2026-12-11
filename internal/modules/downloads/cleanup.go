package downloads

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/tikhonp/shelf/internal/platform/jobs"
	"github.com/tikhonp/shelf/internal/source"
)

const (
	// PurgeJobType removes a superseded release folder's missing tracks from
	// Navidrome after a scan marks them missing.
	PurgeJobType = "downloads.purge"

	// DefaultPurgeWait is how long a purge job waits between checks of
	// Navidrome's missing files list.
	DefaultPurgeWait = 30 * time.Second
	purgeTries       = 20
)

var (
	currentUID   = os.Getuid
	discFolderRe = regexp.MustCompile(`(?i)^(cd|disc|disk)\s*\d+$`)
)

type purgePayload struct {
	Folder string `json:"folder"`
	Tries  int    `json:"tries,omitempty"`
}

func (s *Service) purgeDelay() time.Duration {
	wait := cmp.Or(s.PurgeWait, DefaultPurgeWait)
	if s.cfg != nil && s.cfg.Navidrome.ScanDelay > 0 {
		return s.cfg.Navidrome.ScanDelay + wait
	}
	return wait
}

func (s *Service) purgeStep(ctx context.Context, r *jobs.Run) error {
	var p purgePayload
	if err := r.Payload(&p); err != nil {
		return jobs.Permanent(err)
	}
	missing := s.missingPort()
	if missing == nil || s.isProtectedRoot(p.Folder) {
		return nil
	}
	removed, purges, err := missing.RemoveMissing(ctx, p.Folder)
	switch {
	case err == nil && purges:
		r.Log().Info("Navidrome forgets missing files by itself")
		return nil
	case err == nil && removed > 0:
		r.Log().Info("Navidrome forgot %d missing tracks in %s", removed, p.Folder)
		return nil
	case ctx.Err() != nil:
		return ctx.Err()
	case p.Tries+1 >= purgeTries:
		if err != nil {
			r.Log().Warn("Navidrome didn't forget missing tracks in %s: %v", p.Folder, err)
		} else {
			r.Log().Warn("Navidrome's scan marked no track of %s missing", p.Folder)
		}
		return nil
	}
	if err != nil {
		r.Log().Warn("Navidrome didn't answer: %v", err)
	}
	p.Tries++
	if err := r.SavePayload(ctx, p); err != nil {
		return err
	}
	return jobs.Defer(cmp.Or(s.PurgeWait, DefaultPurgeWait), "waiting for Navidrome to mark the tracks missing")
}

// cleanRelFolder returns f as a clean, local, slash-separated path relative to
// the music root, or "" if f is empty, ".", or escapes the root. It preserves
// significant spaces in OS folder and file names.
func cleanRelFolder(f string) string {
	f = filepath.ToSlash(f)
	if f == "" {
		return ""
	}
	f = path.Clean(f)
	if f == "." || f == ".." || strings.HasPrefix(f, "/") || strings.HasPrefix(f, "../") || !filepath.IsLocal(filepath.FromSlash(f)) {
		return ""
	}
	return f
}

// deletableFolder reports whether f is a release folder inside the music root,
// never the music root itself or a top-level folder.
func deletableFolder(f string) bool {
	f = cleanRelFolder(f)
	return f != "" && strings.Contains(f, "/")
}

// isProtectedRoot reports whether f is non-deletable or is a configured source
// root folder (including nested ones such as library/qobuz) or its ancestor.
func (s *Service) isProtectedRoot(f string) bool {
	f = cleanRelFolder(f)
	if !deletableFolder(f) {
		return true
	}
	if s.sources == nil {
		return false
	}
	for _, src := range s.sources.All() {
		fr, ok := src.(source.Folderer)
		if !ok {
			continue
		}
		sf := cleanRelFolder(fr.Folder())
		if sf != "" && (f == sf || strings.HasPrefix(sf, f+"/")) {
			return true
		}
	}
	return false
}

func sameOrNested(a, b string) bool {
	return a == b || strings.HasPrefix(a, b+"/") || strings.HasPrefix(b, a+"/")
}

func pathInFolders(relPath string, folders []string) bool {
	rel := cleanRelFolder(relPath)
	if rel == "" {
		return false
	}
	for _, f := range folders {
		if strings.HasPrefix(rel, f+"/") {
			return true
		}
	}
	return false
}

// noSymlinkPath checks every path component under root down to rel using Lstat.
// Every intermediate component must be a real directory, and the final
// component must not be a symlink.
func noSymlinkPath(root, rel string) (os.FileInfo, error) {
	parts := strings.Split(rel, "/")
	cur := root
	for i, part := range parts {
		if part == "" || part == "." || part == ".." {
			return nil, fmt.Errorf("invalid path component %q", part)
		}
		cur = filepath.Join(cur, part)
		fi, err := os.Lstat(cur)
		if err != nil {
			return nil, err
		}
		if fi.Mode()&fs.ModeSymlink != 0 {
			return nil, errors.New("path contains a symlink")
		}
		if i < len(parts)-1 && !fi.IsDir() {
			return nil, errors.New("ancestor is not a directory")
		}
		if i == len(parts)-1 {
			return fi, nil
		}
	}
	return nil, errors.New("empty relative path")
}

type verifiedNew struct {
	ids          map[string]bool
	positions    map[int]bool
	dirInfos     []os.FileInfo
	trackFileIDs []os.FileInfo
}

// verifyNewFiles checks that every done or skipped track of the finished run
// is a non-empty regular file inside newFolders with no symlink ancestors.
// A Qobuz playlist track skipped through downloaded_items has no file in the
// new folder, so this refuses to remove an earlier folder that still holds it.
func verifyNewFiles(musicDir string, tracks []Track, newFolders []string) (verifiedNew, bool) {
	out := verifiedNew{ids: map[string]bool{}, positions: map[int]bool{}}
	for _, nf := range newFolders {
		fi, err := noSymlinkPath(musicDir, nf)
		if err != nil || !fi.IsDir() {
			return verifiedNew{}, false
		}
		out.dirInfos = append(out.dirInfos, fi)
		// Collect real ancestors of each new folder up to musicDir so SameFile
		// checks catch aliases of ancestors too.
		for cur := path.Dir(nf); cur != "." && cur != "/"; cur = path.Dir(cur) {
			if afi, err := os.Lstat(filepath.Join(musicDir, filepath.FromSlash(cur))); err == nil {
				out.dirInfos = append(out.dirInfos, afi)
			}
		}
	}
	for _, t := range tracks {
		if t.Status != "done" && t.Status != "skipped" {
			continue
		}
		rel := cleanRelFolder(t.Path)
		if rel == "" || !pathInFolders(rel, newFolders) {
			return verifiedNew{}, false
		}
		fi, err := noSymlinkPath(musicDir, rel)
		if err != nil || !fi.Mode().IsRegular() || fi.Size() <= 0 {
			return verifiedNew{}, false
		}
		out.trackFileIDs = append(out.trackFileIDs, fi)
		if t.ItemID != "" {
			out.ids[t.ItemID] = true
		}
		out.positions[t.Position] = true
	}
	return out, len(out.positions) > 0
}

// cleanupSuperseded removes prior release folders for the same item that the
// finished download replaced in a new folder. Removal intent and surveyed audio
// inventory are persisted in p.Removing before unlinking so a crash or shutdown
// before finish commits still validates surviving entries, finishes removal,
// and queues Navidrome missing-track cleanup on resume.
func (s *Service) cleanupSuperseded(ctx context.Context, r *jobs.Run, p *payload, d Download, tracks []Track, rawFolders []string) (removed, missing, purge []string) {
	log := r.Log()
	var newFolders []string
	for _, f := range rawFolders {
		if cf := cleanRelFolder(f); cf != "" && !slices.Contains(newFolders, cf) {
			newFolders = append(newFolders, cf)
		}
	}
	if len(newFolders) == 0 {
		return nil, nil, nil
	}
	resuming := map[string]removingFolder{}
	var resumeOrder []string
	for _, rm := range p.Removing {
		if cf := cleanRelFolder(rm.Folder); cf != "" {
			if _, ok := resuming[cf]; !ok {
				resumeOrder = append(resumeOrder, cf)
			}
			rm.Folder = cf
			resuming[cf] = rm
		}
	}
	candidates, err := s.candidatePriorFolders(ctx, d, newFolders)
	if err != nil {
		log.Warn("Could not look up previous folders: %v", err)
		return nil, nil, nil
	}
	for _, f := range resumeOrder {
		if !slices.Contains(candidates, f) && !s.isProtectedRoot(f) && !nestedInAny(f, newFolders) {
			candidates = append(candidates, f)
		}
	}
	if len(candidates) == 0 {
		return nil, nil, nil
	}
	verified, ok := verifyNewFiles(s.cfg.MusicDir, tracks, newFolders)
	if !ok {
		return nil, nil, nil
	}
	srcName := d.Ref.Source
	if src, ok := s.sources.Get(d.Ref.Source); ok {
		srcName = src.Name()
	}
	trackNoun := ""
	if p.Result != nil {
		trackNoun = p.Result.TrackNoun
	}
	for _, oldFolder := range candidates {
		absOld := filepath.Join(s.cfg.MusicDir, filepath.FromSlash(oldFolder))
		if rm, ok := resuming[oldFolder]; ok {
			unlinkedAny, err := s.resumeRemoval(ctx, d, srcName, trackNoun, rm, absOld, verified)
			if err != nil {
				log.Warn("Could not finish removing superseded folder %s: %v", oldFolder, err)
				if unlinkedAny {
					purge = append(purge, oldFolder)
				}
				continue
			}
			log.Info("Removed superseded folder %s", oldFolder)
			removed = append(removed, oldFolder)
			purge = append(purge, oldFolder)
			continue
		}
		if ctx.Err() != nil {
			break
		}
		if _, err := os.Lstat(absOld); errors.Is(err, fs.ErrNotExist) {
			missing = append(missing, oldFolder)
			continue
		}
		unlinkedAny, err := s.removeSupersededFolder(ctx, r, p, d, srcName, trackNoun, oldFolder, absOld, verified)
		if err != nil {
			log.Warn("Kept previous folder %s: %v", oldFolder, err)
			if unlinkedAny {
				purge = append(purge, oldFolder)
			}
			continue
		}
		log.Info("Removed superseded folder %s", oldFolder)
		removed = append(removed, oldFolder)
		purge = append(purge, oldFolder)
	}
	return removed, missing, purge
}

func nestedInAny(folder string, others []string) bool {
	for _, o := range others {
		if sameOrNested(folder, o) {
			return true
		}
	}
	return false
}

func (s *Service) resumeRemoval(ctx context.Context, d Download, srcName, trackNoun string, rm removingFolder, absOld string, verified verifiedNew) (bool, error) {
	s.work(d.ID, rm.Folder)
	defer s.workDone(d.ID)
	if s.busyOther(d.ID, absOld) {
		return false, errors.New("another download is writing in it")
	}
	fi, err := noSymlinkPath(s.cfg.MusicDir, rm.Folder)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !fi.IsDir() {
		return false, errors.New("not a directory")
	}
	if matchesAnyFileInfo(fi, verified.dirInfos) {
		return false, errors.New("same directory as new release folder")
	}
	shared, err := s.folderSharedInDB(ctx, d.Ref, rm.Folder)
	if err != nil {
		return false, err
	}
	if shared {
		return false, errors.New("folder is shared with another release")
	}
	provPath := filepath.Join(absOld, ProvenanceFile)
	if pst, err := os.Lstat(provPath); err == nil {
		if !pst.Mode().IsRegular() {
			return false, errors.New("shelf.txt is not a regular file")
		}
		provData, err := os.ReadFile(provPath)
		if err != nil {
			return false, fmt.Errorf("read shelf.txt: %w", err)
		}
		blocks, err := parseProvenanceBlocks(provData, trackNoun)
		if err != nil {
			return false, fmt.Errorf("unrecognized shelf.txt: %w", err)
		}
		for _, b := range blocks {
			if !b.matches(d.Ref, srcName) {
				return false, errors.New("shelf.txt lists another release")
			}
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return false, fmt.Errorf("stat shelf.txt: %w", err)
	}
	if err := surveyRemovable(absOld, rm.ExpectedAudio, verified.trackFileIDs); err != nil {
		return false, err
	}
	unlinkedAny, err := removeFolderSafe(absOld)
	if err != nil {
		return unlinkedAny, err
	}
	_ = syncDir(filepath.Dir(absOld))
	return unlinkedAny, nil
}

func (s *Service) candidatePriorFolders(ctx context.Context, d Download, newFolders []string) ([]string, error) {
	var rows []struct {
		DownloadID int64  `db:"download_id"`
		Folder     string `db:"folder"`
		Format     string `db:"format"`
		Status     string `db:"status"`
	}
	if err := s.db.R.SelectContext(ctx, &rows, `
		SELECT df.download_id, df.folder, dl.format, dl.status
		FROM download_folders df
		JOIN downloads dl ON dl.id = df.download_id
		WHERE dl.source = ? AND dl.kind = ? AND dl.item_id = ? AND dl.status != 'skipped'
		ORDER BY df.download_id`,
		d.Ref.Source, string(d.Ref.Kind), d.Ref.ID); err != nil {
		return nil, err
	}
	// A completed download in a different format (for example ALAC vs Dolby Atmos)
	// stays on disk when the user explicitly downloads the other format.
	protected := map[string]bool{}
	for _, r := range rows {
		cf := cleanRelFolder(r.Folder)
		if cf == "" {
			continue
		}
		if r.DownloadID != d.ID && r.Status == string(Done) && r.Format != d.Format {
			protected[cf] = true
		}
	}
	var out []string
	seen := map[string]bool{}
	for _, r := range rows {
		cf := cleanRelFolder(r.Folder)
		if cf == "" || seen[cf] || protected[cf] || s.isProtectedRoot(cf) || nestedInAny(cf, newFolders) {
			continue
		}
		seen[cf] = true
		out = append(out, cf)
	}
	return out, nil
}

func (s *Service) folderSharedInDB(ctx context.Context, ref source.Ref, folder string) (bool, error) {
	prefix := folder + "/"
	for _, q := range []string{
		`SELECT count(*) FROM downloads
		 WHERE (source != ? OR kind != ? OR item_id != ?)
		   AND folder != ''
		   AND (folder = ? OR substr(folder, 1, length(?)) = ? OR substr(?, 1, length(folder) + 1) = folder || '/')`,
		`SELECT count(*) FROM download_folders df
		 JOIN downloads dl ON dl.id = df.download_id
		 WHERE (dl.source != ? OR dl.kind != ? OR dl.item_id != ?)
		   AND (df.folder = ? OR substr(df.folder, 1, length(?)) = ? OR substr(?, 1, length(df.folder) + 1) = df.folder || '/')`,
		`SELECT count(*) FROM downloaded_items
		 WHERE (source != ? OR kind != ? OR item_id != ?)
		   AND path != ''
		   AND (path = ? OR substr(path, 1, length(?)) = ? OR substr(?, 1, length(path) + 1) = path || '/')`,
	} {
		var n int
		if err := s.db.R.GetContext(ctx, &n, q, ref.Source, string(ref.Kind), ref.ID, folder, prefix, prefix, prefix); err != nil {
			return false, err
		}
		if n > 0 {
			return true, nil
		}
	}
	return false, nil
}

func matchesAnyFileInfo(target os.FileInfo, list []os.FileInfo) bool {
	for _, fi := range list {
		if os.SameFile(target, fi) {
			return true
		}
	}
	return false
}

func (s *Service) removeSupersededFolder(ctx context.Context, r *jobs.Run, p *payload, d Download, srcName, trackNoun, oldFolder, absOld string, verified verifiedNew) (bool, error) {
	// Mark oldFolder busy under d.ID while surveying and removing so concurrent
	// library writes or deletes stay out of it.
	s.work(d.ID, oldFolder)
	defer s.workDone(d.ID)
	if s.busyOther(d.ID, absOld) {
		return false, errors.New("another download is writing in it")
	}
	st, err := noSymlinkPath(s.cfg.MusicDir, oldFolder)
	if err != nil {
		return false, err
	}
	if !st.IsDir() {
		return false, errors.New("not a directory")
	}
	if matchesAnyFileInfo(st, verified.dirInfos) {
		return false, errors.New("same directory as new release folder")
	}
	shared, err := s.folderSharedInDB(ctx, d.Ref, oldFolder)
	if err != nil {
		return false, err
	}
	if shared {
		return false, errors.New("folder is shared with another release")
	}
	provPath := filepath.Join(absOld, ProvenanceFile)
	pst, err := os.Lstat(provPath)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return false, errors.New("missing shelf.txt")
		}
		return false, fmt.Errorf("stat shelf.txt: %w", err)
	}
	if !pst.Mode().IsRegular() {
		return false, errors.New("shelf.txt is not a regular file")
	}
	provData, err := os.ReadFile(provPath)
	if err != nil {
		return false, fmt.Errorf("read shelf.txt: %w", err)
	}
	blocks, err := parseProvenanceBlocks(provData, trackNoun)
	if err != nil {
		return false, fmt.Errorf("unrecognized shelf.txt: %w", err)
	}
	if len(blocks) == 0 {
		return false, errors.New("empty shelf.txt")
	}
	type posName struct {
		pos  int
		name string
	}
	seenAudio := map[posName]bool{}
	expectedAudio := map[string]int{}
	for _, b := range blocks {
		if !b.matches(d.Ref, srcName) {
			return false, errors.New("shelf.txt lists another release")
		}
		for _, t := range b.Tracks {
			if t.Status != "done" && t.Status != "skipped" {
				continue
			}
			// Require every previously downloaded track to exist in the new
			// folder even when the retry ends Done, in case the catalog
			// dropped a track since the earlier download.
			if t.ItemID != "" {
				if !verified.ids[t.ItemID] {
					return false, errors.New("new download does not cover every track from the previous folder")
				}
			} else if !verified.positions[t.Position] {
				return false, errors.New("new download does not cover every track from the previous folder")
			}
			if isAudioFile(t.Name) {
				key := posName{pos: t.Position, name: t.Name}
				if !seenAudio[key] {
					seenAudio[key] = true
					expectedAudio[t.Name]++
				}
			}
		}
	}
	if err := surveyRemovable(absOld, expectedAudio, verified.trackFileIDs); err != nil {
		return false, err
	}
	// Persist removal intent and surveyed inventory before unlinking so a crash
	// or shutdown between deletion and finish's final DB commit still validates
	// surviving entries and purges Navidrome on resume. Mutate p.Removing only
	// after SavePayload succeeds.
	if !slices.ContainsFunc(p.Removing, func(rm removingFolder) bool { return rm.Folder == oldFolder }) {
		next := *p
		next.Removing = append(slices.Clone(p.Removing), removingFolder{Folder: oldFolder, ExpectedAudio: expectedAudio})
		if err := r.SavePayload(context.WithoutCancel(ctx), next); err != nil {
			return false, fmt.Errorf("record removal intent: %w", err)
		}
		p.Removing = next.Removing
	}
	unlinkedAny, err := removeFolderSafe(absOld)
	if err != nil {
		return unlinkedAny, err
	}
	_ = syncDir(filepath.Dir(absOld))
	return unlinkedAny, nil
}

// removeFolderSafe removes all entries in abs except shelf.txt first, then
// removes shelf.txt and the directory itself. If an error stops removal
// partway, shelf.txt remains on disk so a later retry can still verify and
// remove the leftover folder.
func removeFolderSafe(abs string) (removedAny bool, err error) {
	entries, err := os.ReadDir(abs)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	hasProv := false
	for _, e := range entries {
		if e.Name() == ProvenanceFile {
			hasProv = true
			continue
		}
		if err := os.RemoveAll(filepath.Join(abs, e.Name())); err != nil {
			if e.IsDir() {
				removedAny = true
			}
			return removedAny, err
		}
		removedAny = true
	}
	if hasProv {
		if err := os.Remove(filepath.Join(abs, ProvenanceFile)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return removedAny, err
		}
		removedAny = true
	}
	if err := os.Remove(abs); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return removedAny, err
	}
	return removedAny, nil
}

func surveyRemovable(abs string, expectedAudio map[string]int, newTrackFiles []os.FileInfo) error {
	st, err := os.Lstat(abs)
	if err != nil {
		return err
	}
	if !st.IsDir() {
		return errors.New("not a directory")
	}
	if !writableDir(filepath.Dir(abs)) {
		return errors.New("parent folder is not writable")
	}
	uid := currentUID()
	foundAudio := map[string]int{}
	return filepath.WalkDir(abs, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.Type()&fs.ModeSymlink != 0 {
			return errors.New("contains a symlink")
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		if !ownedBy(fi, uid) {
			return errors.New("another user owns a file in it")
		}
		if d.IsDir() {
			if !writableDir(p) {
				return errors.New("folder is not writable")
			}
			return nil
		}
		rel, err := filepath.Rel(abs, p)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if rel != ProvenanceFile && d.Name() == ProvenanceFile {
			return errors.New("contains a nested shelf.txt")
		}
		if matchesAnyFileInfo(fi, newTrackFiles) {
			return errors.New("shares a file with the new release folder")
		}
		if isAudioFile(d.Name()) {
			relDir := path.Dir(rel)
			if relDir != "." && (strings.Contains(relDir, "/") || !discFolderRe.MatchString(relDir)) {
				return fmt.Errorf("contains audio file in unexpected subfolder %q", relDir)
			}
			foundAudio[d.Name()]++
			if foundAudio[d.Name()] > expectedAudio[d.Name()] {
				return fmt.Errorf("contains audio file %q not accounted for in shelf.txt", d.Name())
			}
		}
		return nil
	})
}

func syncDir(dir string) error {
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

func isAudioFile(name string) bool {
	switch strings.ToLower(filepath.Ext(name)) {
	case ".flac", ".m4a", ".m4b", ".mp3", ".ogg", ".oga", ".opus", ".wav", ".aiff", ".aif", ".wma", ".aac", ".alac", ".wv", ".ape", ".dsf", ".dff":
		return true
	}
	return false
}

type provBlock struct {
	Source   string
	Kind     string
	SourceID string
	Tracks   []provTrack
}

type provTrack struct {
	Position int
	Name     string
	ItemID   string
	Status   string
}

func (b provBlock) matches(ref source.Ref, srcName string) bool {
	if b.Source == "" || b.Kind == "" || b.SourceID == "" {
		return false
	}
	sourceOK := strings.EqualFold(b.Source, srcName) || strings.EqualFold(b.Source, ref.Source)
	return sourceOK && strings.EqualFold(b.Kind, string(ref.Kind)) && b.SourceID == ref.ID
}

var qualityShortRe = regexp.MustCompile(`^[A-Z0-9-]+(?: \d+/\d+(?:\.\d+)?)?$`)

func parseProvenanceBlocks(data []byte, extraNoun string) ([]provBlock, error) {
	sc := bufio.NewScanner(bytes.NewReader(data))
	sc.Buffer(make([]byte, 0, 64<<10), 1<<20)
	var blocks []provBlock
	var cur []string
	flush := func() error {
		if len(cur) == 0 {
			return nil
		}
		b, err := parseProvenanceBlock(cur, extraNoun)
		cur = cur[:0]
		if err != nil {
			return err
		}
		blocks = append(blocks, b)
		return nil
	}
	for sc.Scan() {
		l := strings.TrimRight(sc.Text(), "\r")
		if l == "" {
			if err := flush(); err != nil {
				return nil, err
			}
			continue
		}
		cur = append(cur, l)
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	if err := flush(); err != nil {
		return nil, err
	}
	return blocks, nil
}

func parseProvenanceBlock(lines []string, extraNoun string) (provBlock, error) {
	if !strings.HasPrefix(lines[0], "Music Shelf download ") {
		return provBlock{}, fmt.Errorf("unexpected header %q", lines[0])
	}
	var b provBlock
	inTracks := false
	for _, l := range lines[1:] {
		if inTracks {
			t, err := parseProvTrack(l, extraNoun)
			if err != nil {
				return provBlock{}, err
			}
			b.Tracks = append(b.Tracks, t)
			continue
		}
		if l == "Tracks:" {
			inTracks = true
			continue
		}
		k, v, ok := strings.Cut(l, ":")
		if !ok {
			return provBlock{}, fmt.Errorf("malformed line %q", l)
		}
		v = strings.TrimSpace(v)
		switch k {
		case "Source":
			b.Source = v
		case "Kind":
			b.Kind = v
		case "Source ID":
			b.SourceID = v
		}
	}
	return b, nil
}

func parseProvTrack(line, extraNoun string) (provTrack, error) {
	rest, ok := strings.CutPrefix(line, "  ")
	if !ok {
		return provTrack{}, fmt.Errorf("malformed track line %q", line)
	}
	posStr, rest, ok := strings.Cut(rest, "  ")
	if !ok {
		return provTrack{}, fmt.Errorf("missing track columns in %q", line)
	}
	pos, err := strconv.Atoi(posStr)
	if err != nil || pos <= 0 {
		return provTrack{}, fmt.Errorf("bad track position %q", posStr)
	}
	// Strip known trailing columns from right to left so filenames containing
	// double spaces stay intact.
	popRight := func(s string) (head, tail string, ok bool) {
		i := strings.LastIndex(s, "  ")
		if i < 0 {
			return "", s, false
		}
		return s[:i], s[i+2:], true
	}
	rest, status, ok := popRight(rest)
	if !ok {
		return provTrack{}, fmt.Errorf("missing track status in %q", line)
	}
	switch status {
	case "done", "skipped", "unavailable", "failed":
	default:
		return provTrack{}, fmt.Errorf("unknown track status %q", status)
	}
	if head, tail, ok := popRight(rest); ok && (status == "done" || status == "skipped") && qualityShortRe.MatchString(tail) {
		rest = head
	}
	if head, tail, ok := popRight(rest); ok {
		if isrc, ok := strings.CutPrefix(tail, "ISRC "); ok && isrc != "" && !strings.Contains(isrc, " ") {
			rest = head
		}
	}
	itemID := ""
	if head, tail, ok := popRight(rest); ok {
		if id, ok := cutTrackID(tail, extraNoun); ok {
			itemID = id
			rest = head
		}
	}
	return provTrack{Position: pos, Name: rest, ItemID: itemID, Status: status}, nil
}

func cutTrackID(col, extraNoun string) (string, bool) {
	noun, id, ok := strings.Cut(col, " ")
	if !ok || id == "" || strings.Contains(id, " ") {
		return "", false
	}
	if noun == "track" || noun == "song" || (extraNoun != "" && noun == extraNoun) {
		return id, true
	}
	return "", false
}
