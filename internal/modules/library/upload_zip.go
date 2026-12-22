package library

import (
	"archive/zip"
	"cmp"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"strings"
	"time"
	"unicode/utf8"
)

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
