package library

import (
	"bufio"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/tikhonp/shelf/internal/modules/library/tagio"
)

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
