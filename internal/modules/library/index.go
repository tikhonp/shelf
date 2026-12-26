package library

import (
	"bufio"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	ignore "github.com/sabhiram/go-gitignore"
	"github.com/tikhonp/shelf/internal/modules/library/tagio"
	"github.com/tikhonp/shelf/internal/source"
)

const (
	IndexEvery    = 15 * time.Minute
	saveEvery     = 200
	configTimeout = 10 * time.Second
	Topic         = "library"

	byDownload = "download"
	byImport   = "import"
	byFile     = "file"
	byFolder   = "folder"
)

// Status is the index's state, for the Status page and the event stream.
type Status struct {
	Indexing        bool          `json:"indexing"`
	Ready           bool          `json:"ready"`
	Albums          int           `json:"albums"`
	Tracks          int           `json:"tracks"`
	NavidromeAlbums int           `json:"navidrome_albums"`
	Unreadable      int           `json:"unreadable"`
	Read            int           `json:"read"`
	LastIndex       *time.Time    `json:"last_index"`
	Rules           string        `json:"rules"`
	Error           string        `json:"error"`
	Locked          int           `json:"locked"`
	Folders         []FolderState `json:"folders"`
	UploadDir       string        `json:"upload_dir,omitempty"`
	CoverNames      []string      `json:"cover_names"`
}

// FolderState is one top folder, with whether the probe at start could write in it.
type FolderState struct {
	Name     string `json:"name"`
	Writable bool   `json:"writable"`
	Error    string `json:"error,omitempty"`
	Locked   int    `json:"locked"`
}

// ConfigReader reads Navidrome's tag settings.
type ConfigReader func(ctx context.Context) (tagio.NavidromeConfig, error)

// Record is the downloads module's record of an item and the release folder it went to.
type Record struct {
	Source, Kind, ItemID string
	Folder               string
	DownloadID           int64
	Quality              string
	Imported             bool
	At                   time.Time
}

// RecordsReader lists download records.
type RecordsReader func(ctx context.Context) ([]Record, error)

// AlbumSource is where an album came from.
type AlbumSource struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	By         string `json:"by,omitempty"`
	Kind       string `json:"kind,omitempty"`
	ItemID     string `json:"item_id,omitempty"`
	DownloadID int64  `json:"download_id,omitempty"`
	Quality    string `json:"quality,omitempty"`
	At         string `json:"at,omitempty"`
	Link       string `json:"link,omitempty"`
	Recorded   string `json:"recorded,omitempty"`
}

type sourceInfo struct{ id, name, folder string }

func sourcesOf(reg *source.Registry) []sourceInfo {
	if reg == nil {
		return nil
	}
	var out []sourceInfo
	for _, s := range reg.All() {
		si := sourceInfo{id: s.ID(), name: s.Name()}
		if f, ok := s.(source.Folderer); ok {
			si.folder = strings.Trim(f.Folder(), "/")
		}
		out = append(out, si)
	}
	return out
}

// index walks the music folder into the store.
type index struct {
	root      string
	uploadDir string
	uid       int
	store     store
	config    ConfigReader
	recs      RecordsReader
	sources   *source.Registry
	lastRecs  []Record
	publish   func(Status)
	log       interface {
		Info(string, ...any)
		Warn(string, ...any)
	}

	mu          sync.Mutex
	state       Status
	genresReady bool
	walkSeq     uint64
	walkDone    uint64
	cur         *tagio.Rules
	files       map[string]*file
	saved       [32]byte
}

func (ix *index) walkGenerations() (started, done uint64) {
	ix.mu.Lock()
	defer ix.mu.Unlock()
	return ix.walkSeq, ix.walkDone
}

func (ix *index) genresAreReady() bool {
	ix.mu.Lock()
	defer ix.mu.Unlock()
	return ix.genresReady
}

func (ix *index) current() *tagio.Rules {
	ix.mu.Lock()
	defer ix.mu.Unlock()
	if ix.cur == nil {
		return tagio.DefaultRules()
	}
	return ix.cur
}

func (ix *index) status() Status {
	ix.mu.Lock()
	defer ix.mu.Unlock()
	st := ix.state
	st.Folders = append([]FolderState{}, st.Folders...)
	if st.CoverNames != nil {
		st.CoverNames = append([]string{}, st.CoverNames...)
	}
	return st
}

func (ix *index) set(fn func(*Status)) {
	ix.mu.Lock()
	fn(&ix.state)
	ix.mu.Unlock()
	ix.publish(ix.status())
}

func (ix *index) load(ctx context.Context) error {
	files, err := ix.store.files(ctx)
	if err != nil {
		return err
	}
	ix.files = make(map[string]*file, len(files))
	for _, f := range files {
		ix.files[f.Path] = f
	}
	albums, err := ix.store.counts(ctx)
	if err != nil {
		return err
	}
	nd, err := ix.store.navidromeAlbums(ctx)
	if err != nil {
		return err
	}
	genresReady := len(files) > 0
	for _, f := range files {
		if f.Version < genresFactsVersion {
			genresReady = false
		}
	}
	resolvedUpload := resolveUploadDir(ix.root, ix.uploadDir)
	ix.set(func(s *Status) {
		s.Ready = len(files) > 0
		s.UploadDir = resolvedUpload
		ix.genresReady = genresReady
		s.Albums, s.NavidromeAlbums, s.Tracks = albums.Albums, nd, 0
		for _, f := range files {
			if f.Error == "" {
				s.Tracks++
			} else {
				s.Unreadable++
			}
		}
	})
	return nil
}

func (ix *index) rules(ctx context.Context) (*tagio.Rules, string) {
	if ix.config != nil {
		cctx, cancel := context.WithTimeout(ctx, configTimeout)
		c, err := ix.config(cctx)
		cancel()
		if err == nil {
			if err := ix.store.cacheConfig(ctx, c); err != nil {
				ix.log.Warn("library: keep the Navidrome settings", "error", err)
			}
			return tagio.NewRules(c), "navidrome"
		}
		if ctx.Err() != nil {
			return tagio.DefaultRules(), "default"
		}
		ix.log.Warn("library: read the Navidrome settings", "error", err)
	}
	if c, ok, err := ix.store.cachedConfig(ctx); err == nil && ok {
		return tagio.NewRules(c), "cached"
	}
	return tagio.DefaultRules(), "default"
}

func (ix *index) records(ctx context.Context) []Record {
	if ix.recs == nil {
		return nil
	}
	recs, err := ix.recs(ctx)
	if err != nil {
		if ctx.Err() == nil {
			ix.log.Warn("library: read the downloads' records", "error", err)
		}
		return ix.lastRecs
	}
	ix.lastRecs = recs
	return recs
}

type entry struct {
	rel  string
	info fs.FileInfo
}

func (ix *index) walk(ctx context.Context) error {
	resolvedUpload := resolveUploadDir(ix.root, ix.uploadDir)
	ix.set(func(s *Status) { s.Indexing, s.Read, s.Error, s.UploadDir = true, 0, "", resolvedUpload })
	err := ix.run(ctx, resolvedUpload)
	now := time.Now().UTC()
	ix.set(func(s *Status) {
		s.Indexing = false
		if err != nil && ctx.Err() == nil {
			s.Error = err.Error()
		} else if err == nil {
			if s.LastIndex != nil && !now.After(*s.LastIndex) {
				now = s.LastIndex.Add(time.Nanosecond)
			}
			s.Ready, ix.genresReady, s.LastIndex = true, true, &now
		}
	})
	return err
}

func (ix *index) run(ctx context.Context, resolvedUpload string) error {
	ix.mu.Lock()
	ix.walkSeq++
	gen := ix.walkSeq
	ix.mu.Unlock()

	rules, from := ix.rules(ctx)
	ix.mu.Lock()
	ix.cur = rules
	ix.mu.Unlock()
	ix.set(func(s *Status) {
		s.Rules = from
		s.CoverNames = nonNil(rules.CoverNames())
	})
	entries, images, imageMeta, notes, err := scanDetailed(ix.root, ix.log)
	if err != nil {
		return err
	}
	locked := map[string]int{}
	for _, e := range entries {
		if tagio.Locked(e.info, ix.uid) {
			top, _, _ := strings.Cut(e.rel, "/")
			locked[top]++
		}
	}
	seen := make(map[string]bool, len(entries))
	var batch []*file
	read := 0
	for _, e := range entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		seen[e.rel] = true
		old := ix.files[e.rel]
		if old != nil && old.Size == e.info.Size() && old.ModNS == e.info.ModTime().UnixNano() &&
			old.Rules == rules.ID() && old.Version == factsVersion {
			continue
		}
		f := readFile(rules, filepath.Join(ix.root, filepath.FromSlash(e.rel)), e.rel, e.info)
		if old != nil {
			f.ID, f.FirstSeen = old.ID, old.FirstSeen
		}
		ix.files[e.rel] = f
		batch = append(batch, f)
		read++
		if len(batch) >= saveEvery {
			if err := ix.store.saveFiles(ctx, batch, nil); err != nil {
				return err
			}
			batch = batch[:0]
			ix.set(func(s *Status) { s.Read = read })
		}
	}
	var gone []int64
	for p, f := range ix.files {
		if !seen[p] {
			if f.ID != 0 {
				gone = append(gone, f.ID)
			}
			delete(ix.files, p)
		}
	}
	if err := ix.store.saveFiles(ctx, batch, gone); err != nil {
		return err
	}
	all := make([]*file, 0, len(ix.files))
	unreadable := 0
	for _, f := range ix.files {
		all = append(all, f)
		if f.Error != "" {
			unreadable++
		}
	}
	albums := group(all, images, rules)
	setCoverVersions(albums, imageMeta, rules)
	tellSources(albums, ix.records(ctx), readBlocks(ix.root, notes), sourcesOf(ix.sources), resolvedUpload)
	if sum := albumsSum(albums); sum != ix.saved {
		if err := ix.store.saveAlbums(ctx, albums); err != nil {
			return err
		}
		ix.saved = sum
	}
	nd := map[string]bool{}
	for _, a := range albums {
		nd[a.AlbumID] = true
	}
	if read > 0 || len(gone) > 0 {
		ix.log.Info("library: indexed", "read", read, "gone", len(gone), "albums", len(albums), "unreadable", unreadable)
	}
	ix.set(func(s *Status) {
		ix.walkDone = gen
		s.UploadDir = resolvedUpload
		s.Read, s.Albums, s.NavidromeAlbums = read, len(albums), len(nd)
		s.Tracks, s.Unreadable, s.Locked = len(all)-unreadable, unreadable, 0
		for i := range s.Folders {
			s.Folders[i].Locked = locked[s.Folders[i].Name]
		}
		for _, n := range locked {
			s.Locked += n
		}
	})
	return nil
}

func (ix *index) probe() {
	entries, err := os.ReadDir(ix.root)
	if err != nil {
		ix.log.Warn("library: list the music folder", "error", err)
		return
	}
	out := []FolderState{}
	for _, e := range entries {
		name := e.Name()
		if !e.IsDir() || dotEntry(name) || slices.ContainsFunc(systemDirs, func(s string) bool { return strings.EqualFold(s, name) }) {
			continue
		}
		fs := FolderState{Name: name, Writable: true}
		if err := tagio.Probe(filepath.Join(ix.root, name)); err != nil {
			fs.Writable, fs.Error = false, strings.ReplaceAll(err.Error(), ix.root+string(filepath.Separator), "")
			ix.log.Warn("library: shelf can't write in a folder", "folder", name, "error", err)
		}
		out = append(out, fs)
	}
	resolvedUpload := resolveUploadDir(ix.root, ix.uploadDir)
	ix.set(func(s *Status) {
		prevLocked := make(map[string]int, len(s.Folders))
		prevFolderLocked := 0
		for _, f := range s.Folders {
			prevLocked[f.Name] = f.Locked
			prevFolderLocked += f.Locked
		}
		rootLocked := max(0, s.Locked-prevFolderLocked)
		folderLocked := 0
		for i := range out {
			out[i].Locked = prevLocked[out[i].Name]
			folderLocked += out[i].Locked
		}
		s.Folders = out
		s.Locked = rootLocked + folderLocked
		s.UploadDir = resolvedUpload
	})
}

func albumsSum(albums []*album) [32]byte {
	h := sha256.New()
	enc := json.NewEncoder(h)
	for _, a := range albums {
		ids := make([]int64, len(a.Files))
		for i, f := range a.Files {
			ids[i] = f.ID
		}
		_ = enc.Encode([]any{a.Folder, a.AlbumID, a.Title, a.Artist, a.Year, a.Quality, a.LengthMS, a.Size,
			a.Added, a.HasMBID, a.Issues, ids, a.Source, a.Types, a.Genres, a.CoverV})
	}
	var out [32]byte
	h.Sum(out[:0])
	return out
}

func readFile(rules *tagio.Rules, abs, rel string, info fs.FileInfo) *file {
	f := &file{Path: rel, Size: info.Size(), ModNS: info.ModTime().UnixNano(), Rules: rules.ID(),
		Version: factsVersion, FirstSeen: info.ModTime().UTC()}
	tf, err := tagio.Read(abs)
	if err != nil {
		f.Error = strings.ReplaceAll(err.Error(), abs+": ", "")
		return f
	}
	f.Size, f.ModNS, f.Revision = tf.Size, tf.ModTime.UnixNano(), tf.Revision()
	f.Facts = read(rules, tf, rel)
	return f
}

var imageExts = map[string]bool{".jpg": true, ".jpeg": true, ".png": true, ".gif": true, ".webp": true, ".bmp": true, ".avif": true}

type imageEntry struct {
	name     string
	lower    string
	identity string
}

func setCoverVersions(albums []*album, imageMeta map[string][]imageEntry, r *tagio.Rules) {
	for _, a := range albums {
		a.CoverV = computeAlbumCoverV(a, imageMeta, r)
	}
}

func computeAlbumCoverV(a *album, imageMeta map[string][]imageEntry, r *tagio.Rules) string {
	dirs := a.folders()
	for _, p := range r.CoverNames() {
		for _, dir := range dirs {
			for _, img := range imageMeta[dir] {
				if ok, _ := path.Match(p, img.lower); ok {
					return coverVersion("file", path.Join(dir, img.name), img.identity)
				}
			}
		}
	}
	return ""
}

func scan(root string, log interface{ Warn(string, ...any) }) ([]entry, map[string][]string, map[string]bool, error) {
	entries, images, _, notes, err := scanDetailed(root, log)
	return entries, images, notes, err
}

func scanDetailed(root string, log interface{ Warn(string, ...any) }) ([]entry, map[string][]string, map[string][]imageEntry, map[string]bool, error) {
	if _, err := os.Stat(root); err != nil {
		return nil, nil, nil, nil, err
	}
	info, err := os.Lstat(root)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	images, imageMeta, notes := map[string][]string{}, map[string][]imageEntry{}, map[string]bool{}
	if info.Mode()&fs.ModeSymlink != 0 {
		return nil, images, imageMeta, notes, nil
	}
	var entries []entry
	var checker ignoreChecker

	var walk func(absDir, relDir string) error
	walk = func(absDir, relDir string) error {
		dirEntries, err := os.ReadDir(absDir)
		if err != nil {
			if relDir == "" {
				return err
			}
			log.Warn("library: skip an unreadable folder", "path", absDir, "error", err)
			return nil
		}
		if slices.ContainsFunc(dirEntries, func(d fs.DirEntry) bool { return strings.EqualFold(d.Name(), ".ndignore") }) {
			pushed, skipAll := checker.push(absDir, log)
			if skipAll {
				return nil
			}
			defer checker.pop(pushed)
		}
		for _, d := range dirEntries {
			name := d.Name()
			if dotEntry(name) {
				continue
			}
			isDir := d.IsDir()
			if isDir && slices.ContainsFunc(systemDirs, func(s string) bool { return strings.EqualFold(s, name) }) {
				continue
			}
			rel := path.Join(relDir, name)
			// shelf.txt is shelf's own provenance file, so *.txt in .ndignore doesn't hide it.
			if !isDir && name == "shelf.txt" {
				if d.Type().IsRegular() {
					notes[path.Dir(rel)] = true
				}
				continue
			}
			if checker.ignored(rel) {
				continue
			}
			if isDir {
				if err := walk(filepath.Join(absDir, name), rel); err != nil {
					return err
				}
				continue
			}
			if !d.Type().IsRegular() {
				continue
			}
			if imageExts[strings.ToLower(path.Ext(name))] {
				dir, lower := path.Dir(rel), strings.ToLower(name)
				images[dir] = append(images[dir], lower)
				if info, err := d.Info(); err == nil {
					imageMeta[dir] = append(imageMeta[dir], imageEntry{name: name, lower: lower, identity: tagio.FileIdentity(info)})
				}
				continue
			}
			if tagio.FormatOf(name) == nil {
				continue
			}
			info, err := d.Info()
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			if err != nil {
				return err
			}
			entries = append(entries, entry{rel: rel, info: info})
		}
		return nil
	}
	if err := walk(root, ""); err != nil {
		return nil, nil, nil, nil, err
	}
	for dir := range imageMeta {
		slices.SortFunc(imageMeta[dir], func(a, b imageEntry) int { return strings.Compare(a.name, b.name) })
	}
	return entries, images, imageMeta, notes, nil
}

var systemDirs = []string{"$RECYCLE.BIN", "#snapshot", "@Recycle", "@eaDir", "@Recently-Snapshot", ".git", ".streams", "lost+found"}

// dotEntry is a name with exactly one leading dot. Ellipsis-prefixed folders are scanned.
func dotEntry(name string) bool {
	return strings.HasPrefix(name, ".") && !strings.HasPrefix(name, "..")
}

// ignoreChecker applies .ndignore files the way Navidrome's scanner does.
type ignoreChecker struct {
	frames []ignoreFrame
}

type ignoreFrame struct {
	patterns []string
	matcher  *ignore.GitIgnore
}

func (c *ignoreChecker) pushPatterns(patterns []string) {
	if len(patterns) == 0 {
		return
	}
	var prev []string
	if n := len(c.frames); n > 0 {
		prev = c.frames[n-1].patterns
	}
	all := append(slices.Clone(prev), patterns...)
	c.frames = append(c.frames, ignoreFrame{patterns: all, matcher: ignore.CompileIgnoreLines(all...)})
}

func (c *ignoreChecker) push(dir string, log interface{ Warn(string, ...any) }) (pushed, skipAll bool) {
	patterns, skipAll := loadIgnorePatterns(dir, log)
	if skipAll || len(patterns) == 0 {
		return false, skipAll
	}
	c.pushPatterns(patterns)
	return true, false
}

func (c *ignoreChecker) pop(pushed bool) {
	if pushed && len(c.frames) > 0 {
		c.frames = c.frames[:len(c.frames)-1]
	}
}

func (c *ignoreChecker) ignored(rel string) bool {
	if rel == "" || rel == "." || len(c.frames) == 0 {
		return false
	}
	return c.frames[len(c.frames)-1].matcher.MatchesPath(rel)
}

func ignoreForDir(root, relDir string) (*ignoreChecker, bool) {
	relDir = path.Clean(relDir)
	if relDir == ".." || strings.HasPrefix(relDir, "../") || path.IsAbs(relDir) {
		return nil, true
	}
	var c ignoreChecker
	if _, skipAll := c.push(root, nil); skipAll {
		return nil, true
	}
	if relDir == "." || relDir == "" {
		return &c, false
	}
	cur := ""
	for part := range strings.SplitSeq(relDir, "/") {
		if part == "" || part == "." {
			continue
		}
		cur = path.Join(cur, part)
		if c.ignored(cur) {
			return nil, true
		}
		if _, skipAll := c.push(filepath.Join(root, filepath.FromSlash(cur)), nil); skipAll {
			return nil, true
		}
	}
	return &c, false
}

func scanIgnoreLines(r io.Reader) ([]string, error) {
	var patterns []string
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		if line := strings.TrimSpace(sc.Text()); line != "" && !strings.HasPrefix(line, "#") {
			patterns = append(patterns, line)
		}
	}
	return patterns, sc.Err()
}

func loadIgnorePatterns(dir string, log interface{ Warn(string, ...any) }) (patterns []string, skipAll bool) {
	p := filepath.Join(dir, ".ndignore")
	st, err := os.Lstat(p)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, false
	}
	if err != nil || !st.Mode().IsRegular() {
		if log != nil {
			log.Warn("library: skip an unreadable .ndignore", "path", p, "error", cmp.Or(err, fs.ErrInvalid))
		}
		return nil, false
	}
	f, err := os.OpenFile(p, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		if log != nil {
			log.Warn("library: skip an unreadable .ndignore", "path", p, "error", err)
		}
		return nil, false
	}
	defer func() { _ = f.Close() }()
	if fst, err := f.Stat(); err != nil || !fst.Mode().IsRegular() {
		if log != nil {
			log.Warn("library: skip an unreadable .ndignore", "path", p, "error", cmp.Or(err, fs.ErrInvalid))
		}
		return nil, false
	}

	patterns, err = scanIgnoreLines(f)
	if err != nil {
		if log != nil {
			log.Warn("library: skip an unreadable .ndignore", "path", p, "error", err)
		}
		return patterns, false
	}
	return patterns, len(patterns) == 0
}

// tellSources sets each album's source from download records, shelf.txt, source folder, or upload folder.
func tellSources(albums []*album, recs []Record, blocks map[string][]provenance, sources []sourceInfo, uploadDir string) {
	names, ids := map[string]sourceInfo{}, map[string]sourceInfo{}
	for _, s := range sources {
		names[strings.ToLower(s.name)], ids[s.id] = s, s
	}
	inFolder := map[string][]Record{}
	for _, r := range recs {
		inFolder[r.Folder] = append(inFolder[r.Folder], r)
	}
	albumNames, held := map[string]int{}, map[string]bool{}
	for _, a := range albums {
		albumNames[path.Base(a.Folder)]++
		held[a.Folder] = true
	}
	byName := map[string][]string{}
	for f := range inFolder {
		if !held[f] {
			byName[path.Base(f)] = append(byName[path.Base(f)], f)
		}
	}
	uploadPrefix := ""
	if uploadDir != "" && uploadDir != "." {
		uploadPrefix = strings.Trim(uploadDir, "/") + "/"
	}
	for _, a := range albums {
		a.Source = AlbumSource{}
		inUpload := uploadPrefix != "" && strings.HasPrefix(a.Folder, uploadPrefix)
		if !inUpload {
			if rs := inFolder[a.Folder]; rs != nil {
				a.Source = fromRecord(pickRecord(rs), ids)
			} else if fs := byName[path.Base(a.Folder)]; len(fs) == 1 && albumNames[path.Base(a.Folder)] == 1 {
				a.Source = fromRecord(pickRecord(inFolder[fs[0]]), ids)
				a.Source.Recorded = fs[0]
			}
		}
		if b := pickProvenance(blocks[a.Folder]); b != nil {
			if s, ok := names[strings.ToLower(b.Source)]; ok {
				switch {
				case a.Source.ID == "":
					a.Source = fromBlock(b, s)
				case a.Source.ID == s.id && a.Source.ItemID == b.SourceID:
					a.Source.Link = b.Link
				}
			}
		}
		if a.Source.ID == "" {
			for _, s := range sources {
				if s.folder != "" && s.folder != "." && strings.HasPrefix(a.Folder, s.folder+"/") {
					a.Source = AlbumSource{ID: s.id, Name: s.name, By: byFolder}
					break
				}
			}
		}
		if a.Source.ID == "" && inUpload {
			a.Source = AlbumSource{ID: UploadSourceID, Name: UploadSourceName, By: byFolder}
		}
	}
}

func pickRecord(rs []Record) Record {
	return slices.MaxFunc(rs, func(a, b Record) int {
		whole := func(r Record) int {
			if r.Kind == string(source.KindTrack) {
				return 0
			}
			return 1
		}
		return cmp.Or(cmp.Compare(whole(a), whole(b)), a.At.Compare(b.At), cmp.Compare(a.DownloadID, b.DownloadID))
	})
}

func fromRecord(r Record, ids map[string]sourceInfo) AlbumSource {
	out := AlbumSource{ID: r.Source, Name: r.Source, By: byDownload, Kind: r.Kind, ItemID: r.ItemID,
		DownloadID: r.DownloadID, Quality: r.Quality}
	if s, ok := ids[r.Source]; ok {
		out.Name = s.name
	}
	if r.Imported {
		out.By = byImport
	} else if !r.At.IsZero() {
		out.At = r.At.UTC().Format(time.RFC3339)
	}
	return out
}

func fromBlock(b *provenance, s sourceInfo) AlbumSource {
	out := AlbumSource{ID: s.id, Name: s.name, By: byFile, Kind: b.Kind, ItemID: b.SourceID,
		DownloadID: b.DownloadID, Quality: b.Delivered, Link: b.Link}
	if t, err := time.Parse(time.RFC3339, b.Finished); err == nil {
		out.At = t.UTC().Format(time.RFC3339)
	}
	return out
}

func readBlocks(root string, folders map[string]bool) map[string][]provenance {
	out := map[string][]provenance{}
	for f := range folders {
		if b, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(f), "shelf.txt")); err == nil {
			out[f] = parseProvenance(b)
		}
	}
	return out
}
