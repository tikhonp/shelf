package library

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"image"
	_ "image/jpeg"
	_ "image/png"
	"io"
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

func (m *Module) publishStagedUpload(ctx context.Context, sess *uploadSession, ur, sr *os.Root, uf *os.File, uploadsAbs string) (string, string, uploadErr) {
	if ue := m.checkUploadDestination(ctx, sess.relFolder, sess.id, sess.authorID); ue.status != 0 {
		return "", "", ue
	}
	if sess.archive && !sess.extracted {
		if err := m.extractUploadZip(sess, sr); err != nil {
			if errors.Is(err, errUploadZipNoSpace) {
				return "", "", errUploadZipNoSpace
			}
			if errors.Is(err, errUploadStageChanged) {
				return "", "", errUploadStageChanged
			}
			return "", "", refusedErr(capFirst(err.Error()))
		}
	} else if !sess.archive {
		for i := range sess.files {
			if f := &sess.files[i]; f.Size == 0 && !f.created {
				fh, st, err := openStageFile(sr, f.DestPath, os.O_RDWR|os.O_CREATE|os.O_EXCL)
				if err != nil {
					if isStageCollision(err) {
						return "", "", refusedErr(fmt.Sprintf("Duplicate file name: %s", f.SourcePath))
					}
					return "", "", lockedErr("Shelf can't write staged files")
				}
				_ = fh.Close()
				f.statInfo = st
				f.created = true
			}
		}
	}
	title, artist, err := m.verifyStagedUpload(sess, ur, sr, uploadsAbs)
	if err != nil {
		if errors.Is(err, errUploadStageChanged) {
			return "", "", errUploadStageChanged
		}
		return "", "", refusedErr(capFirst(err.Error()))
	}
	if m.uploads.afterVerify != nil {
		m.uploads.afterVerify(sess)
	}
	if ue := m.checkUploadDestination(ctx, sess.relFolder, sess.id, sess.authorID); ue.status != 0 {
		return "", "", ue
	}
	ic, ignored := uploadIgnoreChecker(m.root, sess.uploadDir)
	if ignored || ic == nil || ic.ignored(sess.relFolder) {
		return "", "", refusedErr("Destination folder is ignored by .ndignore")
	}
	synced := map[string]bool{}
	for _, f := range sess.files {
		sub, _, inSub := strings.Cut(f.DestPath, "/")
		if f.Audio {
			if inSub && ic.ignored(path.Join(sess.relFolder, sub)) {
				return "", "", refusedErr(fmt.Sprintf("Audio subfolder %s is ignored by .ndignore", sub))
			}
			if ic.ignored(path.Join(sess.relFolder, f.DestPath)) {
				return "", "", refusedErr(fmt.Sprintf("Audio file %s is ignored by .ndignore", f.SourcePath))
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
		return "", "", errUploadStageChanged
	}
	if err := renameNoReplaceDirAt(uf, sess.stageBase, sess.folderName); err != nil {
		if errors.Is(err, syscall.EEXIST) || errors.Is(err, syscall.ENOTEMPTY) || errors.Is(err, fs.ErrExist) {
			return "", "", uploadErr{http.StatusConflict, uploadReasonExists, "Folder already exists"}
		}
		m.log.Error("library: publish upload folder", "folder", sess.relFolder, "error", err)
		return "", "", lockedErr("Shelf couldn't publish the album folder")
	}
	// sr remains pinned to the published directory inode across the rename.
	_ = sr.Remove(uploadStageMarker)
	_ = syncRootDir(sr, ".")
	return title, artist, uploadErr{}
}
