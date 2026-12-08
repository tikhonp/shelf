package tagio

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

var (
	ErrConflict = errors.New("the file changed since it was loaded")
	ErrLocked   = errors.New("shelf can't write this file")
	ErrBusy     = errors.New("a download is working in this folder")
	ErrRefused  = errors.New("this file can't take the change")
	ErrVerify   = errors.New("the written copy didn't match")
	ErrPartial  = errors.New("only some files were replaced")
)

const (
	stageCopy     = "copy"
	stageTags     = "tags"
	stageCover    = "cover"
	stageReadBack = "readback"
	stageAudio    = "audio"
	stageSync     = "sync"
	stageRestat   = "restat"
	stageRename   = "rename"
	stageDirSync  = "dirsync"

	flacPictureMax = 1<<24 - 1
	tempPrefix     = ".shelf-tmp-"
	tempHex        = 16
)

type FileError struct {
	Path string
	Err  error
}

func (e *FileError) Error() string { return e.Path + ": " + e.Err.Error() }
func (e *FileError) Unwrap() error { return e.Err }

type EditError struct {
	Field string
	Key   string
	Err   error
}

func (e *EditError) Error() string { return e.Err.Error() }
func (e *EditError) Unwrap() error { return e.Err }

type Edit struct {
	Field  string
	Key    string
	Values []string
}

type Cover struct {
	Data        []byte
	Description string
}

type FileChange struct {
	Path     string
	Revision string
	Edits    []Edit
	Cover    *Cover
}

type Change struct {
	Files []FileChange
}

type FileResult struct {
	Path     string
	Before   map[string][]string
	After    map[string][]string
	Pictures []Picture
	Revision string
	Written  bool
}

type Result struct {
	Files []FileResult
}

type Journal interface {
	Begin(ctx context.Context, r Result) (int64, error)
	End(ctx context.Context, id int64, r Result, err error) error
}

type Writer struct {
	UID     int
	FFmpeg  string
	Busy    func(dir string) bool
	Journal Journal
	Cache   *ReadCache
	fault   func(stage, path string) error
	groups  func(gid int) bool
}

func NewWriter() *Writer { return &Writer{UID: os.Getuid(), FFmpeg: "ffmpeg"} }

type plan struct {
	file     File
	stat     os.FileInfo
	gid      int
	ops      map[string][]string
	want     map[string][]string
	cover    *coverOp
	wantPics []Picture
	picSums  []string
	tmp      string
	after    File
}

type coverOp struct {
	index int
	data  []byte
	desc  string
	mime  string
}

func (w *Writer) Write(ctx context.Context, ch Change) (res Result, err error) {
	plans, err := w.plan(ch)
	if err != nil {
		return Result{}, err
	}
	res = planned(plans)
	if len(plans) == 0 {
		return res, nil
	}
	var id int64
	if w.Journal != nil {
		if id, err = w.Journal.Begin(ctx, Result{Files: slices.Clone(res.Files)}); err != nil {
			return Result{}, fmt.Errorf("journal: %w", err)
		}
		defer func() {
			if jerr := w.Journal.End(context.WithoutCancel(ctx), id, Result{Files: slices.Clone(res.Files)}, err); jerr != nil {
				err = errors.Join(err, fmt.Errorf("journal: %w", jerr))
			}
		}()
	}
	defer func() {
		for _, p := range plans {
			if p.tmp != "" {
				if rerr := os.Remove(p.tmp); rerr != nil && !errors.Is(rerr, fs.ErrNotExist) {
					err = errors.Join(err, rerr)
				}
			}
		}
	}()
	for i := range plans {
		if err := ctx.Err(); err != nil {
			return res, err
		}
		if err := w.stage(ctx, &plans[i]); err != nil {
			return res, &FileError{Path: plans[i].file.Path, Err: err}
		}
	}
	for _, p := range plans {
		if err := w.restat(p); err != nil {
			return res, &FileError{Path: p.file.Path, Err: err}
		}
	}
	// Check cancellation right before the first rename so a cancel during the last
	// track's staging still leaves every original untouched. Once renames start they
	// run back to back ignoring ctx.
	if err := ctx.Err(); err != nil {
		return res, err
	}
	for i := range plans {
		p := &plans[i]
		err := w.at(stageRename, p.file.Path)
		if err == nil {
			err = os.Rename(p.tmp, p.file.Path)
		}
		if err == nil {
			globalFileCache.invalidate(p.file.Path)
		}
		if err != nil {
			fe := &FileError{Path: p.file.Path, Err: err}
			if i == 0 {
				return res, fe
			}
			return res, fmt.Errorf("%w: %d of %d: %w", ErrPartial, i, len(plans), fe)
		}
		p.tmp = ""
		after := p.after
		after.Path = p.file.Path
		res.Files[i].After, res.Files[i].Pictures = after.Tags, after.Pictures
		res.Files[i].Revision, res.Files[i].Written = after.Revision(), true
	}
	var dirs []string
	for _, p := range plans {
		if d := filepath.Dir(p.file.Path); !slices.Contains(dirs, d) {
			dirs = append(dirs, d)
		}
	}
	for _, d := range dirs {
		if err := w.at(stageDirSync, d); err != nil {
			return res, fmt.Errorf("sync folder %s: %w", d, err)
		}
		if err := syncDir(d); err != nil {
			return res, fmt.Errorf("sync folder %s: %w", d, err)
		}
	}
	return res, nil
}

func (w *Writer) Check(ch Change) (Result, error) {
	plans, err := w.plan(ch)
	if err != nil {
		return Result{}, err
	}
	return planned(plans), nil
}

func planned(plans []plan) Result {
	var res Result
	for _, p := range plans {
		res.Files = append(res.Files, FileResult{
			Path: p.file.Path, Before: p.file.Tags, After: p.want, Pictures: p.wantPics, Revision: p.file.Revision(),
		})
	}
	return res
}

func (w *Writer) keepsGroup(gid int) bool {
	if w.groups != nil {
		return w.groups(gid)
	}
	return canKeepGroup(gid)
}

func (w *Writer) at(stage, path string) error {
	if w.fault == nil {
		return nil
	}
	return w.fault(stage, path)
}

func checkOwnership(st os.FileInfo, wantUID int, keepsGroup func(int) bool) (int, error) {
	uid, gid, links, ok := owner(st)
	if !ok {
		return 0, nil
	}
	if uid != wantUID {
		return 0, fmt.Errorf("%w: owned by UID %d", ErrLocked, uid)
	}
	if links > 1 {
		return 0, fmt.Errorf("%w: the file has %d hard links", ErrRefused, links)
	}
	if !keepsGroup(gid) {
		return 0, fmt.Errorf("%w: its group %d isn't one of shelf's", ErrLocked, gid)
	}
	return gid, nil
}

func (w *Writer) plan(ch Change) ([]plan, error) {
	var out []plan
	seen := map[string]bool{}
	for _, fc := range ch.Files {
		p, changed, err := w.planFile(fc)
		if err == nil && seen[fc.Path] {
			err = fmt.Errorf("%w: the file is listed twice", ErrRefused)
		}
		if err != nil {
			return nil, &FileError{Path: fc.Path, Err: err}
		}
		seen[fc.Path] = true
		if changed {
			out = append(out, p)
		}
	}
	return out, nil
}

func (w *Writer) planFile(fc FileChange) (plan, bool, error) {
	var p plan
	if !filepath.IsAbs(fc.Path) {
		return p, false, fmt.Errorf("%w: the path isn't absolute", ErrRefused)
	}
	ft := FormatOf(fc.Path)
	if ft == nil {
		return p, false, fmt.Errorf("%w: %w", ErrRefused, ErrNotAudio)
	}
	st, err := os.Lstat(fc.Path)
	if err != nil {
		return p, false, err
	}
	if !st.Mode().IsRegular() {
		return p, false, fmt.Errorf("%w: not a regular file", ErrRefused)
	}
	var f File
	if w.Cache != nil {
		f, err = w.Cache.readAs(fc.Path, ft, st)
	} else {
		f, err = readAs(fc.Path, ft, st)
	}
	if err != nil {
		return p, false, err
	}
	if fc.Revision == "" || fc.Revision != f.Revision() {
		return p, false, ErrConflict
	}
	p.file, p.stat = f, st
	if p.ops, err = resolve(f, fc.Edits); err != nil {
		return p, false, err
	}
	if p.cover, p.wantPics, err = planCover(f, fc.Cover); err != nil {
		return p, false, err
	}
	if len(p.ops) == 0 && p.cover == nil {
		return p, false, nil
	}
	if p.gid, err = checkOwnership(st, w.UID, w.keepsGroup); err != nil {
		return p, false, err
	}
	dir := filepath.Dir(fc.Path)
	if !writableDir(dir) {
		return p, false, fmt.Errorf("%w: the folder isn't writable", ErrLocked)
	}
	if w.Busy != nil && w.Busy(dir) {
		return p, false, ErrBusy
	}
	p.want = apply(f.Tags, p.ops)
	return p, true, nil
}

func resolve(f File, edits []Edit) (map[string][]string, error) {
	ops := map[string][]string{}
	set := func(k string, vs []string) error {
		if _, dup := ops[k]; dup {
			return fmt.Errorf("%w: two edits change %s", ErrRefused, k)
		}
		if f.Format.ReadOnly(k) {
			return fmt.Errorf("%w: TagLib can't change %s in %s files", ErrRefused, k, f.Format.Label)
		}
		ops[k] = vs
		return nil
	}
	for _, e := range edits {
		if err := resolveEdit(f, e, set); err != nil {
			return nil, &EditError{Field: e.Field, Key: e.Key, Err: err}
		}
	}
	for k, vs := range ops {
		if old, has := f.Tags[k]; slices.Equal(old, vs) || (!has && len(vs) == 0) {
			delete(ops, k)
		}
	}
	return ops, nil
}

func resolveEdit(f File, e Edit, set func(string, []string) error) error {
	for _, v := range e.Values {
		if !validValue(v) {
			return fmt.Errorf("%w: an empty value or one with a control separator", ErrRefused)
		}
	}
	if !f.Format.Multi && len(e.Values) > 1 {
		return fmt.Errorf("%w: %s files keep one value per tag", ErrRefused, f.Format.Label)
	}
	switch {
	case e.Field != "" && e.Key != "":
		return fmt.Errorf("%w: an edit names a field and a key", ErrRefused)
	case e.Field != "":
		fd, ok := FieldByName(e.Field)
		if !ok {
			return fmt.Errorf("%w: no field %q", ErrRefused, e.Field)
		}
		var present []string
		for k := range f.Tags {
			if fd.feeds(f.Format, k) {
				present = append(present, k)
			}
		}
		slices.Sort(present)
		if len(present) == 0 && len(e.Values) > 0 {
			present = []string{fd.Key}
		}
		for _, k := range present {
			if err := set(k, e.Values); err != nil {
				return err
			}
		}
	case e.Key != "":
		if !validKey(e.Key) {
			return fmt.Errorf("%w: key %q", ErrRefused, e.Key)
		}
		if !f.Format.Custom && len(FieldsOf(f.Format, e.Key)) == 0 {
			return fmt.Errorf("%w: %s files drop custom fields", ErrRefused, f.Format.Label)
		}
		return set(existingKey(f.Tags, e.Key), e.Values)
	default:
		return fmt.Errorf("%w: an edit names no field or key", ErrRefused)
	}
	return nil
}

func (f File) Apply(edits []Edit) (File, map[string][]string, error) {
	ops, err := resolve(f, edits)
	if err != nil {
		return f, nil, err
	}
	f.Tags = apply(f.Tags, ops)
	return f, ops, nil
}

func existingKey(tags map[string][]string, key string) string {
	if _, ok := tags[key]; ok {
		return key
	}
	for k := range tags {
		if strings.EqualFold(k, key) {
			return k
		}
	}
	return strings.ToUpper(key)
}

func apply(tags, ops map[string][]string) map[string][]string {
	out := make(map[string][]string, len(tags))
	for k, vs := range tags {
		out[k] = slices.Clone(vs)
	}
	for k, vs := range ops {
		if len(vs) == 0 {
			delete(out, k)
		} else {
			out[k] = slices.Clone(vs)
		}
	}
	return out
}

func (f File) frontIndex() int {
	return slices.IndexFunc(f.Pictures, func(p Picture) bool {
		return p.Type == frontCover || (f.Format.mp4 && p.Type == "")
	})
}

func (f File) HasFrontCover() bool { return f.frontIndex() >= 0 }

func planCover(f File, c *Cover) (*coverOp, []Picture, error) {
	pics := slices.Clone(f.Pictures)
	if c == nil {
		return nil, pics, nil
	}
	front := f.frontIndex()
	if c.Data == nil {
		if front < 0 {
			return nil, pics, nil
		}
		return &coverOp{index: front}, slices.Delete(pics, front, front+1), nil
	}
	mime := http.DetectContentType(c.Data)
	if mime != "image/jpeg" && mime != "image/png" {
		return nil, nil, fmt.Errorf("%w: a cover is JPEG or PNG, not %s", ErrRefused, mime)
	}
	if f.Format.flac && len(c.Data) > flacPictureMax {
		return nil, nil, fmt.Errorf("%w: FLAC holds pictures up to 16 MiB", ErrRefused)
	}
	pic := Picture{Type: frontCover, Description: c.Description, MIME: mime}
	if front >= 0 {
		pic.Description = pics[front].Description
	}
	if f.Format.mp4 {
		pic.Type, pic.Description = "", ""
	}
	op := &coverOp{index: front, data: c.Data, desc: pic.Description, mime: mime}
	if front < 0 {
		op.index = len(pics)
		return op, append(pics, pic), nil
	}
	pics[front] = pic
	return op, pics, nil
}

func (w *Writer) stage(ctx context.Context, p *plan) error {
	src := p.file.Path
	p.picSums = make([]string, 0, len(p.wantPics))
	for i := range p.file.Pictures {
		if p.cover != nil && i == p.cover.index {
			if p.cover.data != nil {
				p.picSums = append(p.picSums, sum(p.cover.data))
			}
			continue
		}
		b, err := readImage(src, i)
		if err != nil {
			return err
		}
		p.picSums = append(p.picSums, sum(b))
	}
	if p.cover != nil && p.cover.data != nil && p.cover.index == len(p.file.Pictures) {
		p.picSums = append(p.picSums, sum(p.cover.data))
	}
	tmp, err := createTemp(filepath.Dir(src))
	if err != nil {
		return err
	}
	p.tmp = tmp.Name()
	audio, err := w.copy(tmp, p)
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	steps := []struct {
		stage string
		when  bool
		run   func() error
	}{
		{stageTags, len(p.ops) > 0, func() error { return writeTags(p.tmp, p.ops) }},
		{stageCover, p.cover != nil, func() error { return writeImage(p.tmp, p.cover.data, p.cover.index, p.cover.desc, p.cover.mime) }},
		{stageReadBack, true, p.readBack},
		{stageAudio, true, func() error { return w.checkAudio(ctx, p, audio) }},
		{stageSync, true, func() error { return syncFile(p.tmp) }},
	}
	for _, st := range steps {
		if !st.when {
			continue
		}
		if err := w.at(st.stage, p.tmp); err != nil {
			return err
		}
		if err := st.run(); err != nil {
			return err
		}
	}
	st, err := os.Stat(p.tmp)
	if err != nil {
		return err
	}
	p.after.Size, p.after.ModTime = st.Size(), st.ModTime()
	return nil
}

func (w *Writer) copy(tmp *os.File, p *plan) (string, error) {
	if err := w.at(stageCopy, tmp.Name()); err != nil {
		return "", err
	}
	src, err := os.Open(p.file.Path)
	if err != nil {
		return "", err
	}
	defer func() { _ = src.Close() }()
	var dst io.Writer = tmp
	var rh *rangeHash
	if p.file.Format.flac {
		start, end, err := flacAudio(src, p.stat.Size())
		if err != nil {
			return "", fmt.Errorf("%w: %w", ErrRefused, err)
		}
		rh = &rangeHash{h: sha256.New(), start: start, end: end}
		dst = io.MultiWriter(tmp, rh)
	}
	n, err := io.Copy(dst, src)
	if err != nil {
		return "", err
	}
	if n != p.stat.Size() {
		return "", fmt.Errorf("%w: copied %d of %d bytes", ErrConflict, n, p.stat.Size())
	}
	if err := tmp.Chmod(p.stat.Mode().Perm()); err != nil {
		return "", err
	}
	if _, _, _, ok := owner(p.stat); ok {
		if err := keepGroup(tmp, p.gid); err != nil {
			return "", fmt.Errorf("%w: can't keep group %d: %w", ErrLocked, p.gid, err)
		}
	}
	if rh != nil {
		return rh.sum(), nil
	}
	return "", nil
}

func (p *plan) readBack() error {
	got, err := readAs(p.tmp, p.file.Format, p.stat)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrVerify, err)
	}
	if k, ok := diffTags(p.want, got.Tags); !ok {
		return fmt.Errorf("%w: %s reads back as %q, not %q", ErrVerify, k, got.Tags[k], p.want[k])
	}
	if len(got.Pictures) != len(p.wantPics) {
		return fmt.Errorf("%w: %d pictures, not %d", ErrVerify, len(got.Pictures), len(p.wantPics))
	}
	for i, want := range p.wantPics {
		g := got.Pictures[i]
		if g.MIME != want.MIME || (!p.file.Format.mp4 && (g.Type != want.Type || g.Description != want.Description)) {
			return fmt.Errorf("%w: picture %d reads back as %+v, not %+v", ErrVerify, i+1, g, want)
		}
		b, err := readImage(p.tmp, i)
		if err != nil {
			return fmt.Errorf("%w: %w", ErrVerify, err)
		}
		if sum(b) != p.picSums[i] {
			return fmt.Errorf("%w: picture %d has other bytes", ErrVerify, i+1)
		}
	}
	p.after = got
	return nil
}

func (w *Writer) checkAudio(ctx context.Context, p *plan, flacSum string) error {
	if p.file.Format.flac {
		got, err := flacHash(p.tmp)
		if err != nil {
			return fmt.Errorf("%w: %w", ErrVerify, err)
		}
		if got != flacSum {
			return fmt.Errorf("%w: the audio frames changed", ErrVerify)
		}
		return nil
	}
	want, err := ffmpegHash(ctx, w.FFmpeg, p.file.Path)
	if err != nil {
		return err
	}
	got, err := ffmpegHash(ctx, w.FFmpeg, p.tmp)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return err
		}
		return fmt.Errorf("%w: %w", ErrVerify, err)
	}
	if got != want {
		return fmt.Errorf("%w: the audio packets changed", ErrVerify)
	}
	return nil
}

func (w *Writer) restat(p plan) error {
	if err := w.at(stageRestat, p.file.Path); err != nil {
		return err
	}
	st, err := os.Lstat(p.file.Path)
	if err != nil {
		return err
	}
	if st.Size() != p.stat.Size() || !st.ModTime().Equal(p.stat.ModTime()) {
		return ErrConflict
	}
	if w.Busy != nil && w.Busy(filepath.Dir(p.file.Path)) {
		return ErrBusy
	}
	return nil
}

func diffTags(want, got map[string][]string) (string, bool) {
	keys := make([]string, 0, len(want)+len(got))
	for k := range want {
		keys = append(keys, k)
	}
	for k := range got {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		if !slices.Equal(want[k], got[k]) {
			return k, false
		}
	}
	return "", true
}

func sum(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

func syncPath(path string, flag int) error {
	f, err := os.OpenFile(path, flag, 0)
	if err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

func syncFile(path string) error { return syncPath(path, os.O_RDWR) }
func syncDir(dir string) error   { return syncPath(dir, os.O_RDONLY) }

func FrontCover(path string) ([]byte, error) {
	b, _, err := FrontPicture(path)
	return b, err
}

func FrontPicture(path string) ([]byte, Picture, error) {
	ft := FormatOf(path)
	if ft == nil {
		return nil, Picture{}, fmt.Errorf("%s: %w", path, ErrNotAudio)
	}
	st, err := os.Stat(path)
	if err != nil {
		return nil, Picture{}, err
	}
	if !st.Mode().IsRegular() {
		return nil, Picture{}, fmt.Errorf("%s: not a regular file", path)
	}
	f, ok := globalFileCache.get(path, st)
	if !ok {
		props, err := readProperties(path)
		if err != nil {
			return nil, Picture{}, err
		}
		f = File{Path: path, Format: ft}
		for _, im := range props.Images {
			f.Pictures = append(f.Pictures, Picture{Type: im.Type, Description: im.Description, MIME: im.MIMEType})
		}
	}
	i := f.frontIndex()
	if i < 0 {
		return nil, Picture{}, nil
	}
	b, err := readImage(path, i)
	return b, f.Pictures[i], err
}

func checkReplace(path string, uid int) (os.FileInfo, error) {
	if !filepath.IsAbs(path) {
		return nil, fmt.Errorf("%w: the path isn't absolute", ErrRefused)
	}
	if !writableDir(filepath.Dir(path)) {
		return nil, fmt.Errorf("%w: the folder isn't writable", ErrLocked)
	}
	st, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !st.Mode().IsRegular() {
		return nil, fmt.Errorf("%w: not a regular file", ErrRefused)
	}
	if _, err := checkOwnership(st, uid, canKeepGroup); err != nil {
		return nil, err
	}
	return st, nil
}

func CheckFile(path string, uid int) error {
	_, err := checkReplace(path, uid)
	return err
}

func ReplaceFile(path string, data []byte, uid int) error {
	st, err := checkReplace(path, uid)
	if err != nil {
		return err
	}
	tmp, err := createTemp(filepath.Dir(path))
	if err != nil {
		return err
	}
	name, done := tmp.Name(), false
	defer func() {
		if !done {
			_ = os.Remove(name)
		}
	}()
	_, err = tmp.Write(data)
	if err == nil {
		err = tmp.Sync()
	}
	if err == nil {
		mode := fs.FileMode(0o644)
		if st != nil {
			mode = st.Mode().Perm()
		}
		err = tmp.Chmod(mode)
	}
	if err == nil && st != nil {
		if _, gid, _, ok := owner(st); ok {
			err = keepGroup(tmp, gid)
		}
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	if err := os.Rename(name, path); err != nil {
		return err
	}
	done = true
	return syncDir(filepath.Dir(path))
}

func RemoveFile(path string, uid int) error {
	st, err := checkReplace(path, uid)
	if err != nil || st == nil {
		return err
	}
	if err := os.Remove(path); err != nil {
		return err
	}
	return syncDir(filepath.Dir(path))
}

func WritableDir(dir string) bool { return writableDir(dir) }

func createTemp(dir string) (*os.File, error) {
	for range 10 {
		var b [tempHex / 2]byte
		_, _ = rand.Read(b[:])
		f, err := os.OpenFile(filepath.Join(dir, tempPrefix+hex.EncodeToString(b[:])), os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
		if errors.Is(err, fs.ErrExist) {
			continue
		}
		return f, err
	}
	return nil, errors.New("no free temp name")
}

func Probe(dir string) error {
	f, err := createTemp(dir)
	if err != nil {
		return err
	}
	_ = f.Close()
	return os.Remove(f.Name())
}

func IsTemp(name string) bool {
	rest, ok := strings.CutPrefix(name, tempPrefix)
	if !ok || len(rest) != tempHex {
		return false
	}
	_, err := hex.DecodeString(rest)
	return err == nil
}

func Sweep(root string, uid int) (removed []string, err error) {
	var errs []error
	walkErr := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			if path == root {
				return err
			}
			errs = append(errs, err)
			if d != nil && d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			if path != root && strings.HasPrefix(d.Name(), ".") {
				return fs.SkipDir
			}
			return nil
		}
		if !d.Type().IsRegular() || !IsTemp(d.Name()) {
			return nil
		}
		fi, err := d.Info()
		if err != nil {
			errs = append(errs, err)
			return nil
		}
		if u, _, _, ok := owner(fi); ok && u != uid {
			return nil
		}
		if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			errs = append(errs, err)
			return nil
		}
		removed = append(removed, path)
		return nil
	})
	return removed, errors.Join(append([]error{walkErr}, errs...)...)
}
