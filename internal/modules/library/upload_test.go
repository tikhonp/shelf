package library

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"io/fs"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/labstack/echo/v5"
	"github.com/tikhonp/shelf/internal/modules/library/tagio"
	"github.com/tikhonp/shelf/internal/platform/config"
	"github.com/tikhonp/shelf/internal/platform/db"
	"github.com/tikhonp/shelf/internal/platform/db/dbtest"
	"github.com/tikhonp/shelf/internal/platform/identity"
	"github.com/tikhonp/shelf/internal/platform/jobs"
	"github.com/tikhonp/shelf/internal/platform/module"
	"github.com/tikhonp/shelf/internal/platform/web"
	"github.com/tikhonp/shelf/internal/source"
	"go.senan.xyz/taglib"
)

type zipEnt struct {
	name string
	data []byte
	mode fs.FileMode
}

func mustOK(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func expectHTTP(t *testing.T, rec *httptest.ResponseRecorder, want int, contains ...string) {
	t.Helper()
	if rec.Code != want {
		t.Fatalf("status=%d want=%d body=%s", rec.Code, want, rec.Body)
	}
	for _, s := range contains {
		if !strings.Contains(rec.Body.String(), s) {
			t.Fatalf("body %q missing %q", rec.Body, s)
		}
	}
}

func makeTaggedFLAC(t *testing.T, tags map[string][]string) []byte {
	t.Helper()
	src, err := os.ReadFile(filepath.Join("tagio", "testdata", "track.flac"))
	mustOK(t, err)
	tmp := filepath.Join(t.TempDir(), "track.flac")
	mustOK(t, os.WriteFile(tmp, src, 0o644))
	if len(tags) > 0 {
		mustOK(t, taglib.WriteTags(tmp, tags, 0))
	}
	b, err := os.ReadFile(tmp)
	mustOK(t, err)
	return b
}

func sampleFLAC(t *testing.T) []byte {
	t.Helper()
	return makeTaggedFLAC(t, map[string][]string{"ALBUM": {"Guard Album"}, "ALBUMARTIST": {"Artist"}, "TITLE": {"One"}, "TRACKNUMBER": {"1"}})
}

func flacReq(folder string, flac []byte) uploadCreateReq {
	return uploadCreateReq{Folder: folder, Files: []uploadInputFile{{Path: "01.flac", Size: int64(len(flac))}}}
}

func makeZip(t *testing.T, entries []zipEnt) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, e := range entries {
		hdr := &zip.FileHeader{Name: e.name, Method: zip.Deflate}
		hdr.SetMode(0o644)
		if e.mode != 0 {
			hdr.SetMode(e.mode)
		}
		w, err := zw.CreateHeader(hdr)
		mustOK(t, err)
		_, err = w.Write(e.data)
		mustOK(t, err)
	}
	mustOK(t, zw.Close())
	return buf.Bytes()
}

func (r *rig) rawCtx(ctx context.Context, who identity.Author, method, target string, body []byte) *httptest.ResponseRecorder {
	r.t.Helper()
	e := echo.New()
	e.HTTPErrorHandler = web.ErrorHandler
	r.m.Routes(e.Group("/api"))
	req := httptest.NewRequest(method, target, bytes.NewReader(body)).WithContext(ctx)
	if who.ID != "" || who.Name != "" {
		req = req.WithContext(identity.With(req.Context(), who))
	}
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	return rec
}
func (r *rig) rawAs(who identity.Author, method, target string, body []byte) *httptest.ResponseRecorder {
	return r.rawCtx(context.Background(), who, method, target, body)
}
func (r *rig) postAs(who identity.Author, target string, payload any) *httptest.ResponseRecorder {
	b, _ := json.Marshal(payload)
	return r.rawAs(who, http.MethodPost, target, b)
}
func (r *rig) createUpload(who identity.Author, req uploadCreateReq) uploadSessionJSON {
	r.t.Helper()
	rec := r.postAs(who, "/api/library/uploads", req)
	expectHTTP(r.t, rec, http.StatusCreated)
	return decode[uploadSessionJSON](r.t, rec)
}
func (r *rig) putChunk(who identity.Author, id string, file int, offset int64, data []byte) *httptest.ResponseRecorder {
	return r.rawAs(who, http.MethodPut, fmt.Sprintf("/api/library/uploads/%s/files/%d?offset=%d", id, file, offset), data)
}
func (r *rig) putChunkOK(who identity.Author, id string, file int, offset int64, data []byte) uploadChunkJSON {
	r.t.Helper()
	rec := r.putChunk(who, id, file, offset, data)
	expectHTTP(r.t, rec, http.StatusOK)
	return decode[uploadChunkJSON](r.t, rec)
}
func (r *rig) getUpload(who identity.Author, id string) *httptest.ResponseRecorder {
	return r.rawAs(who, http.MethodGet, "/api/library/uploads/"+id, nil)
}
func (r *rig) finishUpload(who identity.Author, id string) *httptest.ResponseRecorder {
	return r.rawAs(who, http.MethodPost, "/api/library/uploads/"+id+"/finish", nil)
}
func (r *rig) cancelUpload(who identity.Author, id string) *httptest.ResponseRecorder {
	return r.rawAs(who, http.MethodDelete, "/api/library/uploads/"+id, nil)
}
func (r *rig) stageDir(id string) string {
	return filepath.Join(r.root, "uploads", uploadStagePrefix+id)
}

func (r *rig) uploadFiles(who identity.Author, folder string, files map[string][]byte) (uploadSessionJSON, *httptest.ResponseRecorder) {
	r.t.Helper()
	var inputs []uploadInputFile
	for k, v := range files {
		inputs = append(inputs, uploadInputFile{Path: k, Size: int64(len(v))})
	}
	slices.SortFunc(inputs, func(a, b uploadInputFile) int { return strings.Compare(a.Path, b.Path) })
	sess := r.createUpload(who, uploadCreateReq{Folder: folder, Files: inputs})
	for _, f := range sess.Files {
		r.putChunkOK(who, sess.ID, f.Index, 0, files[f.SourcePath])
	}
	return sess, r.finishUpload(who, sess.ID)
}

func (r *rig) uploadZip(who identity.Author, folder, name string, data []byte) (uploadSessionJSON, *httptest.ResponseRecorder) {
	r.t.Helper()
	sess := r.createUpload(who, uploadCreateReq{Folder: folder, Archive: true, Files: []uploadInputFile{{Path: name, Size: int64(len(data))}}})
	r.putChunkOK(who, sess.ID, 0, 0, data)
	return sess, r.finishUpload(who, sess.ID)
}

type blockingReader struct {
	data    []byte
	pos     int
	started chan struct{}
	release <-chan struct{}
	once    sync.Once
}

func (b *blockingReader) Read(p []byte) (int, error) {
	b.once.Do(func() { close(b.started); <-b.release })
	if b.pos >= len(b.data) {
		return 0, io.EOF
	}
	n := copy(p, b.data[b.pos:])
	b.pos += n
	return n, nil
}

func TestUploadAlbumFolderEndToEnd(t *testing.T) {
	r, scans := newRig(t), 0
	r.m.SetScanner(func(context.Context) error { scans++; return nil })
	t1 := makeTaggedFLAC(t, map[string][]string{"ALBUM": {"Temple of Transparent Balls"}, "ALBUMARTIST": {"The Black Dog"}, "ARTIST": {"The Black Dog"}, "TITLE": {"Cost I"}, "TRACKNUMBER": {"1"}, "DATE": {"2007-10-15"}})
	t2 := makeTaggedFLAC(t, map[string][]string{"ALBUM": {"Temple of Transparent Balls"}, "ALBUMARTIST": {"The Black Dog"}, "ARTIST": {"The Black Dog"}, "TITLE": {"4.7.8."}, "TRACKNUMBER": {"3"}, "DATE": {"2007-10-15"}})
	cover, cueData, logData, lrcData := jpegOf(t, 64, 64), []byte("FILE \"01 Cost I.flac\" WAVE\n"), []byte("EAC log\n"), []byte("[00:01.00]Instrumental\n")
	folder := "The Black Dog - Temple of Transparent Balls (2007)"

	if chk := decode[uploadCheckJSON](t, r.do(http.MethodGet, "/api/library/uploads/check?folder="+url.QueryEscape(folder))); !chk.OK || chk.Folder != "uploads/"+folder {
		t.Fatalf("check=%+v", chk)
	}
	alice, bob := identity.Author{ID: "u-alice", Name: "alice"}, identity.Author{ID: "u-bob", Name: "bob"}
	sess := r.createUpload(alice, uploadCreateReq{
		Folder: folder,
		Files: []uploadInputFile{
			{Path: "01 Cost I.flac", Size: int64(len(t1))}, {Path: "03 4.7.8..flac", Size: int64(len(t2))},
			{Path: "Temple Of Transparent Balls.jpeg", Size: int64(len(cover))},
			{Path: "Temple of Transparent Balls.cue", Size: int64(len(cueData))},
			{Path: "The Black Dog.log", Size: int64(len(logData))}, {Path: "01 Cost I.lrc", Size: int64(len(lrcData))},
			{Path: ".DS_Store", Size: 12}, {Path: "._01 Cost I.flac", Size: 12}, {Path: "Thumbs.db", Size: 12},
			{Path: "desktop.ini", Size: 12}, {Path: "shelf.txt", Size: 12}, {Path: ".ndignore", Size: 12}, {Path: "loop.mp4", Size: 12},
		},
	})
	if sess.AudioFiles != 2 || len(sess.Files) != 6 || len(sess.Skipped) != 7 || sess.CoverPromoted != "Temple Of Transparent Balls.jpeg to cover.jpg" || len(sess.Warnings) != 0 {
		t.Fatalf("manifest=%+v", sess)
	}
	expectHTTP(t, r.finishUpload(alice, sess.ID), http.StatusConflict, "incomplete")
	payloads := map[string][]byte{"01 Cost I.flac": t1, "03 4.7.8..flac": t2, "Temple Of Transparent Balls.jpeg": cover, "Temple of Transparent Balls.cue": cueData, "The Black Dog.log": logData, "01 Cost I.lrc": lrcData}
	for _, f := range sess.Files {
		data := payloads[f.SourcePath]
		if f.Index == 0 {
			half := len(data) / 2
			r.putChunkOK(alice, sess.ID, 0, 0, data[:half])
			expectHTTP(t, r.putChunk(alice, sess.ID, 0, 0, data[:half]), http.StatusConflict, `"reason":"offset"`)
			r.putChunkOK(alice, sess.ID, 0, int64(half), data[half:])
			continue
		}
		r.putChunkOK(alice, sess.ID, f.Index, 0, data)
	}
	expectHTTP(t, r.getUpload(bob, sess.ID), http.StatusNotFound)
	finRec := r.finishUpload(alice, sess.ID)
	expectHTTP(t, finRec, http.StatusOK)
	done := decode[uploadSessionJSON](t, finRec)
	if done.State != uploadStateDone || done.ChangeID == 0 || done.Indexed || scans != 1 {
		t.Fatalf("done=%+v scans=%d", done, scans)
	}
	for _, want := range []string{"01 Cost I.flac", "03 4.7.8..flac", "cover.jpg", "Temple of Transparent Balls.cue", "The Black Dog.log", "01 Cost I.lrc"} {
		if !exists(t, r, "uploads/"+folder+"/"+want) {
			t.Errorf("missing %s", want)
		}
	}
	for _, skip := range []string{"Temple Of Transparent Balls.jpeg", ".DS_Store", "._01 Cost I.flac", "Thumbs.db", "desktop.ini", "shelf.txt", ".ndignore", "loop.mp4", uploadStageMarker} {
		if exists(t, r, "uploads/"+folder+"/"+skip) {
			t.Errorf("unexpected %s", skip)
		}
	}
	r.walk()
	after := decode[uploadSessionJSON](t, r.getUpload(alice, sess.ID))
	if !after.Indexed || len(after.Albums) != 1 || after.Albums[0].Source.ID != UploadSourceID || after.Albums[0].Source.Name != UploadSourceName {
		t.Fatalf("after walk=%+v", after)
	}
	albumID := after.Albums[0].ID
	if flt := decode[filtersJSON](t, r.do(http.MethodGet, "/api/library/filters")); !slices.ContainsFunc(flt.Sources, func(s sourceCountJSON) bool {
		return s.ID == UploadSourceID && s.Name == UploadSourceName && s.Albums == 1
	}) {
		t.Fatalf("sources=%+v", flt.Sources)
	}
	if list := r.albums("?source=upload"); list.Total != 1 || list.Albums[0].ID != albumID {
		t.Fatalf("source=upload: %+v", list)
	}
	for _, u := range []string{"/api/library/history", "/api/library/history?album=" + strconv.FormatInt(albumID, 10)} {
		if h := decode[historyJSON](t, r.do(http.MethodGet, u)); len(h.Changes) != 1 || h.Changes[0].Kind != KindUpload || h.Changes[0].Author != "alice" || h.Changes[0].Uploaded == nil || h.Changes[0].Uploaded.AudioFiles != 2 || h.Changes[0].Uploaded.Skipped != 7 {
			t.Fatalf("%s: %+v", u, h.Changes)
		}
	}
	expectHTTP(t, r.post("/api/library/changes/"+strconv.FormatInt(done.ChangeID, 10)+"/undo", map[string]any{}), http.StatusNotFound)
	if page, err := r.m.Port().SaveHistory(bg, 0, 50); err != nil || len(page.Changes) != 1 || page.Changes[0].Kind != KindUpload || len(page.Changes[0].Files) != 0 || r.m.BodyLimits()["/api/library/uploads/:id/files/:file"] != uploadChunkLimit {
		t.Fatalf("SaveHistory=%+v err=%v", page, err)
	}
	if chk := decode[uploadCheckJSON](t, r.do(http.MethodGet, "/api/library/uploads/check?folder="+url.QueryEscape(folder))); chk.OK || chk.Reason != uploadReasonExists {
		t.Fatalf("recheck=%+v", chk)
	}
	expectHTTP(t, r.do(http.MethodDelete, "/api/library/history"), http.StatusOK, `"deleted":1`)
}

func TestUploadZipArchivesAndSubfolders(t *testing.T) {
	r, none := newRig(t), identity.Author{}
	t1 := makeTaggedFLAC(t, map[string][]string{"ALBUM": {"Double Disc"}, "ALBUMARTIST": {"Artist"}, "TITLE": {"One"}, "TRACKNUMBER": {"1"}, "DISCNUMBER": {"1"}})
	t2 := makeTaggedFLAC(t, map[string][]string{"ALBUM": {"Double Disc"}, "ALBUMARTIST": {"Artist"}, "TITLE": {"Bonus"}, "TRACKNUMBER": {"1"}, "DISCNUMBER": {"2"}})

	sess, fin := r.uploadZip(none, "Artist - Double Disc (2020)", "Artist - Double Disc (2020).zip", makeZip(t, []zipEnt{
		{"Artist - Double Disc (2020)/CD 1/01 One.flac", t1, 0}, {"Artist - Double Disc (2020)/Bonus/01 Bonus.flac", t2, 0},
		{"Artist - Double Disc (2020)/artwork.png", pngOf(t, 40, 40), 0}, {"Artist - Double Disc (2020)/rip.log", []byte("log"), 0},
		{"__MACOSX/Artist - Double Disc (2020)/._01 One.flac", []byte("junk"), 0}, {"Artist - Double Disc (2020)/.DS_Store", []byte("junk"), 0},
	}))
	expectHTTP(t, fin, http.StatusOK)
	if done := decode[uploadSessionJSON](t, fin); done.AudioFiles != 2 || done.CoverPromoted != "artwork.png to cover.png" || exists(t, r, "uploads/Artist - Double Disc (2020)/"+uploadArchiveFileName) {
		t.Fatalf("zip done=%+v", done)
	}
	r.walk()
	after := decode[uploadSessionJSON](t, r.getUpload(none, sess.ID))
	if len(after.Albums) != 2 {
		t.Fatalf("albums=%+v", after.Albums)
	}
	for _, a := range after.Albums {
		if h := decode[historyJSON](t, r.do(http.MethodGet, "/api/library/history?album="+strconv.FormatInt(a.ID, 10))); len(h.Changes) != 1 || h.Changes[0].Kind != KindUpload {
			t.Fatalf("album %d history=%+v", a.ID, h.Changes)
		}
	}

	// Flat ZIP with PNG bytes named .jpeg corrects to cover.png + Unicode folder + subfolder.
	_, flatFin := r.uploadZip(none, "Flat Zip", "Flat Zip.zip", makeZip(t, []zipEnt{{"01 Track.flac", t1, 0}, {"Album Art.jpeg", pngOf(t, 32, 32), 0}}))
	expectHTTP(t, flatFin, http.StatusOK)
	flatDone := decode[uploadSessionJSON](t, flatFin)
	if flatDone.CoverPromoted != "Album Art.jpeg to cover.png" || !exists(t, r, "uploads/Flat Zip/cover.png") {
		t.Fatalf("flatDone=%+v", flatDone)
	}
	if ch := r.change(flatDone.ChangeID); ch.Kind != KindUpload || ch.Uploaded == nil || ch.Uploaded.Archive != "Flat Zip.zip" || ch.Uploaded.CoverPromoted != "Album Art.jpeg to cover.png" {
		t.Fatalf("change=%+v", ch)
	}
	uSess, uFin := r.uploadFiles(none, "Björk - Homogenic", map[string][]byte{"01 Hunter.flac": t1, "Bonus/01 Extra.flac": t2})
	expectHTTP(t, uFin, http.StatusOK)
	r.walk()
	if len(decode[uploadSessionJSON](t, r.getUpload(none, uSess.ID)).Albums) != 2 {
		t.Fatal("unicode expected 2 albums")
	}

	// Python-style forced ZIP64 (ZIP64 EOCD + locator without 32-bit sentinels) extracts cleanly.
	le := binary.LittleEndian
	makeZ64Tail := func(entries, cdSize, cdOff, z64Off uint64, eocd []byte) []byte {
		var z64 [56]byte
		var loc [20]byte
		le.PutUint32(z64[:4], 0x06064b50)
		le.PutUint64(z64[4:12], 44)
		le.PutUint16(z64[12:14], 45)
		le.PutUint16(z64[14:16], 45)
		le.PutUint64(z64[24:32], entries)
		le.PutUint64(z64[32:40], entries)
		le.PutUint64(z64[40:48], cdSize)
		le.PutUint64(z64[48:56], cdOff)
		le.PutUint32(loc[:4], 0x07064b50)
		le.PutUint64(loc[8:16], z64Off)
		le.PutUint32(loc[16:20], 1)
		return append(append(append([]byte{}, z64[:]...), loc[:]...), eocd...)
	}
	baseZip := makeZip(t, []zipEnt{{"01.flac", t1, 0}})
	eocdOff := bytes.LastIndex(baseZip, []byte{0x50, 0x4b, 0x05, 0x06})
	eb := baseZip[eocdOff:]
	forced := append(slices.Clone(baseZip[:eocdOff]), makeZ64Tail(uint64(le.Uint16(eb[10:12])), uint64(le.Uint32(eb[12:16])), uint64(le.Uint32(eb[16:20])), uint64(eocdOff), eb)...)
	_, fzRec := r.uploadZip(none, "ForcedZip64", "ForcedZip64.zip", forced)
	expectHTTP(t, fzRec, http.StatusOK)

	// EOCD and central-directory walk limit checks (including understated EOCD/ZIP64 counts and sizes).
	synthEOCD := func(entries uint16, cdSize, cdOff uint32) []byte {
		var b [22]byte
		le.PutUint32(b[:4], 0x06054b50)
		le.PutUint16(b[8:10], entries)
		le.PutUint16(b[10:12], entries)
		le.PutUint32(b[12:16], cdSize)
		le.PutUint32(b[16:20], cdOff)
		return b[:]
	}
	makeCDRec := func(nameLen int) []byte {
		rec := make([]byte, 46+nameLen)
		le.PutUint32(rec[:4], 0x02014b50)
		le.PutUint16(rec[28:30], uint16(nameLen))
		return rec
	}
	manyCD := bytes.Repeat(makeCDRec(0), uploadMaxRawEntries+5)
	understatedCount := append(slices.Clone(manyCD), synthEOCD(1, 46, 0)...)
	understatedZ64Count := append(slices.Clone(manyCD), makeZ64Tail(1, 46, 0, uint64(len(manyCD)), synthEOCD(0xffff, 0xffffffff, 0xffffffff))...)
	wideCD := bytes.Repeat(makeCDRec(45000), 200) // ~9 MB > uploadMaxZipCDBytes
	understatedCDSize := append(slices.Clone(wideCD), synthEOCD(200, 46, 0)...)
	understatedZ64CDSize := append(slices.Clone(wideCD), makeZ64Tail(200, 46, 0, uint64(len(wideCD)), synthEOCD(0xffff, 0xffffffff, 0xffffffff))...)
	z64Bomb := makeZ64Tail(50000, 4096, 0, 0, synthEOCD(0xffff, 0xffffffff, 0xffffffff))
	for name, tc := range map[string]struct {
		data []byte
		want string
	}{
		"entries":              {synthEOCD(uploadMaxRawEntries+1, 1024, 0), "more than 2000 entries"},
		"cd":                   {synthEOCD(10, uploadMaxZipCDBytes+1, 0), "directory is too large"},
		"zip64":                {z64Bomb, "more than 2000 entries"},
		"understated count":    {understatedCount, "more than 2000 entries"},
		"understated z64count": {understatedZ64Count, "more than 2000 entries"},
		"understated cdsize":   {understatedCDSize, "directory is too large"},
		"understated z64size":  {understatedZ64CDSize, "directory is too large"},
	} {
		if err := checkZipEOCDLimits(bytes.NewReader(tc.data), int64(len(tc.data))); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err=%v want %q", name, err, tc.want)
		}
	}
	var encBuf bytes.Buffer
	zw := zip.NewWriter(&encBuf)
	w, _ := zw.CreateHeader(&zip.FileHeader{Name: "01.flac", Method: zip.Store, Flags: 0x1})
	_, _ = w.Write(t1)
	_ = zw.Close()
	spoofZip := makeZip(t, []zipEnt{{"01.flac", bytes.Repeat([]byte("A"), 4096), 0}})
	cdIdx := bytes.Index(spoofZip, []byte{0x50, 0x4b, 0x01, 0x02})
	if cdIdx < 0 {
		t.Fatal("missing central directory header")
	}
	le.PutUint32(spoofZip[cdIdx+24:cdIdx+28], 16)
	for name, data := range map[string][]byte{
		"encrypted": encBuf.Bytes(), "corrupt": []byte("not a zip"), "zip64bomb": z64Bomb,
		"understated": understatedCount, "spoofsize": spoofZip,
		"symlink":   makeZip(t, []zipEnt{{"01.flac", []byte("/etc/passwd"), fs.ModeSymlink | 0o777}}),
		"traversal": makeZip(t, []zipEnt{{"../escape.flac", t1, 0}}),
	} {
		_, rec := r.uploadZip(none, "BadZip-"+name, "bad.zip", data)
		expectHTTP(t, rec, http.StatusUnprocessableEntity)
	}
	r.m.uploads.maxBytes = 2048
	defer func() { r.m.uploads.maxBytes = uploadMaxTotalBytes }()
	_, overRec := r.uploadZip(none, "OverZip", "over.zip", makeZip(t, []zipEnt{{"01.flac", bytes.Repeat([]byte("A"), 4096), 0}}))
	expectHTTP(t, overRec, http.StatusUnprocessableEntity)
}

func TestUploadValidationAndNdignore(t *testing.T) {
	r, flac, alice := newRig(t), sampleFLAC(t), identity.Author{ID: "u-alice", Name: "alice"}
	for name, req := range map[string]uploadCreateReq{
		"disc":        {Folder: "CD 1", Files: []uploadInputFile{{Path: "01.flac", Size: 10}}},
		"dot":         {Folder: ".hidden", Files: []uploadInputFile{{Path: "01.flac", Size: 10}}},
		"deep":        {Folder: "Album", Files: []uploadInputFile{{Path: "CD 1/Sub/01.flac", Size: 10}}},
		"traversal":   {Folder: "Album", Files: []uploadInputFile{{Path: "../escape.flac", Size: 10}}},
		"no audio":    {Folder: "Album", Files: []uploadInputFile{{Path: "notes.txt", Size: 10}}},
		"case dup":    {Folder: "Album", Files: []uploadInputFile{{Path: "01.flac", Size: 10}, {Path: "01.FLAC", Size: 10}}},
		"file vs dir": {Folder: "Album", Files: []uploadInputFile{{Path: "Bonus", Size: 4}, {Path: "Bonus/01.flac", Size: 10}}},
		"dir vs file": {Folder: "Album", Files: []uploadInputFile{{Path: "Bonus/01.flac", Size: 10}, {Path: "bonus", Size: 4}}},
		"subcase":     {Folder: "Album", Files: []uploadInputFile{{Path: "Disc 1/01.flac", Size: 10}, {Path: "disc 1/cover.gif", Size: 10}}},
		"overflow":    {Folder: "Album", Files: []uploadInputFile{{Path: "01.flac", Size: 100}, {Path: "02.flac", Size: math.MaxInt64}}},
	} {
		if rec := r.postAs(alice, "/api/library/uploads", req); rec.Code != http.StatusUnprocessableEntity {
			t.Errorf("%s: %d %s", name, rec.Code, rec.Body)
		}
	}

	// Ellipsis folder allowed, CUE warning + cancel cleanup, corrupt audio cleanup.
	r.cancelUpload(alice, r.createUpload(alice, flacReq("...And Justice for All", flac)).ID)
	cue := r.createUpload(alice, uploadCreateReq{Folder: "CueAlbum", Files: []uploadInputFile{{Path: "album.flac", Size: int64(len(flac))}, {Path: "album.cue", Size: 10}}})
	if len(cue.Warnings) != 1 || !strings.Contains(cue.Warnings[0], "CUE") {
		t.Fatalf("cue warnings=%v", cue.Warnings)
	}
	expectHTTP(t, r.cancelUpload(alice, cue.ID), http.StatusOK)
	if _, err := os.Stat(r.stageDir(cue.ID)); !os.IsNotExist(err) {
		t.Fatal("cue stage remained")
	}
	badSess, badFin := r.uploadFiles(alice, "BadAudio", map[string][]byte{"01.flac": []byte("not flac")})
	expectHTTP(t, badFin, http.StatusUnprocessableEntity)
	if _, err := os.Stat(r.stageDir(badSess.ID)); !os.IsNotExist(err) {
		t.Fatal("bad audio stage remained")
	}

	// Oversized chunk retry, stage collision, vanished/truncated resume, missing sidecar.
	rs := r.createUpload(alice, uploadCreateReq{Folder: "RetryCol", Files: []uploadInputFile{{Path: "01.flac", Size: int64(len(flac))}, {Path: "02.flac", Size: int64(len(flac))}}})
	expectHTTP(t, r.putChunk(alice, rs.ID, 0, 0, append(slices.Clone(flac), 0)), http.StatusUnprocessableEntity)
	r.putChunkOK(alice, rs.ID, 0, 0, flac)
	_ = os.WriteFile(filepath.Join(r.stageDir(rs.ID), "02.flac"), []byte("x"), 0o644)
	expectHTTP(t, r.putChunk(alice, rs.ID, 1, 0, flac), http.StatusUnprocessableEntity, "Duplicate file name")

	half := len(flac) / 2
	ms := r.createUpload(alice, flacReq("Vanished", flac))
	r.putChunkOK(alice, ms.ID, 0, 0, flac[:half])
	_ = os.Remove(filepath.Join(r.stageDir(ms.ID), "01.flac"))
	expectHTTP(t, r.putChunk(alice, ms.ID, 0, int64(half), flac[half:]), http.StatusConflict)

	ts := r.createUpload(alice, uploadCreateReq{Folder: "Trunc", Files: []uploadInputFile{{Path: "01.flac", Size: int64(len(flac))}, {Path: "rip.log", Size: 8}}})
	r.putChunkOK(alice, ts.ID, 0, 0, flac)
	r.putChunkOK(alice, ts.ID, 1, 0, []byte("abcd"))
	_ = os.Truncate(filepath.Join(r.stageDir(ts.ID), "rip.log"), 0)
	expectHTTP(t, r.putChunk(alice, ts.ID, 1, 4, []byte("efgh")), http.StatusConflict)

	ss := r.createUpload(alice, uploadCreateReq{Folder: "MissingSidecar", Files: []uploadInputFile{{Path: "01.flac", Size: int64(len(flac))}, {Path: "rip.log", Size: 4}}})
	r.putChunkOK(alice, ss.ID, 0, 0, flac)
	r.putChunkOK(alice, ss.ID, 1, 0, []byte("data"))
	_ = os.Remove(filepath.Join(r.stageDir(ss.ID), "rip.log"))
	expectHTTP(t, r.finishUpload(alice, ss.ID), http.StatusUnprocessableEntity)

	// Folder & file .ndignore; GET preserves 422 while PUT/finish/DELETE return 404.
	nd := filepath.Join(r.root, "uploads", ".ndignore")
	r.write("uploads/.ndignore", []byte("Ignored*\n"))
	expectHTTP(t, r.postAs(alice, "/api/library/uploads", flacReq("IgnoredAlbum", flac)), http.StatusUnprocessableEntity)
	_ = os.WriteFile(nd, []byte("*.flac\n"), 0o644)
	igSess, igFin := r.uploadFiles(alice, "FileIgnored", map[string][]byte{"01.flac": flac})
	expectHTTP(t, igFin, http.StatusUnprocessableEntity, ".ndignore")
	expectHTTP(t, r.getUpload(alice, igSess.ID), http.StatusUnprocessableEntity, ".ndignore")
	expectHTTP(t, r.putChunk(alice, igSess.ID, 0, 0, nil), http.StatusNotFound)
	expectHTTP(t, r.finishUpload(alice, igSess.ID), http.StatusNotFound)
	expectHTTP(t, r.cancelUpload(alice, igSess.ID), http.StatusNotFound)
	_ = os.Remove(nd)
	r.cancelUpload(alice, r.createUpload(alice, flacReq("FileIgnored", flac)).ID)

	// Existing destination symlink is rejected as exists without reading its .ndignore,
	// and a FIFO .ndignore does not block destination checks.
	extDir := t.TempDir()
	mustOK(t, os.WriteFile(filepath.Join(extDir, ".ndignore"), nil, 0o644))
	mustOK(t, os.Symlink(extDir, filepath.Join(r.root, "uploads", "SymDest")))
	if chk := decode[uploadCheckJSON](t, r.rawAs(alice, http.MethodGet, "/api/library/uploads/check?folder=SymDest", nil)); chk.OK || chk.Reason != uploadReasonExists {
		t.Fatalf("symlink dest check=%+v", chk)
	}
	expectHTTP(t, r.postAs(alice, "/api/library/uploads", flacReq("SymDest", flac)), http.StatusConflict, `"reason":"exists"`)
	mustOK(t, syscall.Mkfifo(nd, 0o644))
	defer func() { _ = os.Remove(nd) }()
	if chk := decode[uploadCheckJSON](t, r.rawAs(alice, http.MethodGet, "/api/library/uploads/check?folder=AfterFifo", nil)); !chk.OK {
		t.Fatalf("fifo .ndignore check=%+v", chk)
	}
	r.walk()
}

func TestUploadCovers(t *testing.T) {
	for _, tc := range []struct {
		name  string
		files []uploadInputFile
		rules *tagio.Rules
		want  string
	}{
		{"two images", []uploadInputFile{{Path: "01.flac", Size: 10}, {Path: "a.jpg", Size: 10}, {Path: "b.jpg", Size: 10}}, nil, ""},
		{"dotted cover", []uploadInputFile{{Path: "01.flac", Size: 10}, {Path: "front.large.webp", Size: 10}, {Path: "back.jpg", Size: 10}}, nil, ""},
		{"cover-only", []uploadInputFile{{Path: "01.flac", Size: 10}, {Path: "front.large.webp", Size: 10}, {Path: "back.jpg", Size: 10}}, tagio.NewRules(tagio.NavidromeConfig{CoverArtPriority: "cover.*, embedded"}), "back.jpg to cover.jpg"},
		{"folder-only", []uploadInputFile{{Path: "01.flac", Size: 10}, {Path: "art.jpg", Size: 10}}, tagio.NewRules(tagio.NavidromeConfig{CoverArtPriority: "folder.*, embedded"}), "art.jpg to folder.jpg"},
		{"embedded-only", []uploadInputFile{{Path: "01.flac", Size: 10}, {Path: "art.jpg", Size: 10}}, tagio.NewRules(tagio.NavidromeConfig{CoverArtPriority: "embedded"}), ""},
	} {
		if p, err := planUploadFiles(tc.files, uploadMaxTotalBytes, tc.rules); err != nil || p.coverPromoted != tc.want {
			t.Errorf("%s: got %q err=%v, want %q", tc.name, p.coverPromoted, err, tc.want)
		}
	}

	r, flac, alice := newRig(t), sampleFLAC(t), identity.Author{ID: "u-alice", Name: "alice"}
	fullJPG := jpegOf(t, 64, 64)
	truncJPG := fullJPG[:len(fullJPG)-12]
	makeBigPNGHeader := func(w, h uint32) []byte {
		var buf bytes.Buffer
		buf.Write([]byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'})
		var ihdr [17]byte
		copy(ihdr[:4], "IHDR")
		binary.BigEndian.PutUint32(ihdr[4:8], w)
		binary.BigEndian.PutUint32(ihdr[8:12], h)
		ihdr[12], ihdr[13] = 8, 2
		_ = binary.Write(&buf, binary.BigEndian, uint32(13))
		buf.Write(ihdr[:])
		_ = binary.Write(&buf, binary.BigEndian, crc32.ChecksumIEEE(ihdr[:]))
		return buf.Bytes()
	}
	over64MP := makeBigPNGHeader(10000, 10000)
	_, colRec := r.uploadFiles(alice, "CoverDirCollision", map[string][]byte{"cover.png/01.flac": flac, "art.jpg": pngOf(t, 40, 40)})
	expectHTTP(t, colRec, http.StatusOK)
	if !exists(t, r, "uploads/CoverDirCollision/art.jpg") || !exists(t, r, "uploads/CoverDirCollision/cover.png/01.flac") {
		t.Fatal("dir collision lost files")
	}

	for _, tc := range []struct {
		folder   string
		files    map[string][]byte
		want     int
		contains string
	}{
		{"BadArt", map[string][]byte{"01.flac": flac, "art.jpg": []byte("notimage")}, http.StatusUnprocessableEntity, "could not be decoded"},
		{"TruncCover", map[string][]byte{"01.flac": flac, "cover.jpg": truncJPG}, http.StatusUnprocessableEntity, "truncated or damaged"},
		{"SubCoverBad", map[string][]byte{"Bonus/01.flac": flac, "Bonus/cover.jpg": truncJPG}, http.StatusUnprocessableEntity, "truncated or damaged"},
		{"Over64MP", map[string][]byte{"01.flac": flac, "cover.png": over64MP}, http.StatusUnprocessableEntity, "dimensions are too large"},
		{"ScansAllowed", map[string][]byte{"01.flac": flac, "Scans/cover.jpg": truncJPG}, http.StatusOK, ""},
		{"BadGif", map[string][]byte{"Bonus/01.flac": flac, "Bonus/cover.gif": []byte("not a gif image!")}, http.StatusUnprocessableEntity, "could not be decoded"},
		{"ValidWebP", map[string][]byte{"01.flac": flac, "cover.webp": []byte("RIFF\x10\x00\x00\x00WEBPVP8 \x04\x00\x00\x00\x00\x00\x00\x00")}, http.StatusOK, ""},
		{"BadBMP", map[string][]byte{"01.flac": flac, "cover.bmp": []byte("NOTABMP!")}, http.StatusUnprocessableEntity, "not a valid BMP"},
		{"BadAVIF", map[string][]byte{"01.flac": flac, "cover.avif": []byte("not an avif file")}, http.StatusUnprocessableEntity, "not a valid AVIF"},
		{"ValidAVIF", map[string][]byte{"01.flac": flac, "cover.avif": []byte("\x00\x00\x00\x1cftypavif\x00\x00\x00\x00avifmif1")}, http.StatusOK, ""},
	} {
		_, rec := r.uploadFiles(alice, tc.folder, tc.files)
		if tc.contains != "" {
			expectHTTP(t, rec, tc.want, tc.contains)
		} else {
			expectHTTP(t, rec, tc.want)
		}
	}

	r.m.uploads.coverLimitBytes = 64
	defer func() { r.m.uploads.coverLimitBytes = uploadLimit }()
	bigWebP := append([]byte("RIFF\x78\x00\x00\x00WEBP"), bytes.Repeat([]byte{0}, 116)...)
	for _, tc := range []struct {
		folder string
		files  map[string][]byte
	}{
		{"OverWebP", map[string][]byte{"01.flac": flac, "cover.webp": bigWebP}},
		{"OverJPEG", map[string][]byte{"01.flac": flac, "cover.jpg": jpegOf(t, 64, 64)}},
	} {
		_, rec := r.uploadFiles(alice, tc.folder, tc.files)
		expectHTTP(t, rec, http.StatusUnprocessableEntity, "exceeds the 64 bytes limit")
	}

	// Mid-walk CoverArtPriority rules update applies immediately via m.currentRules().
	r2, checked := newRig(t), false
	r2.m.ix.config = func(context.Context) (tagio.NavidromeConfig, error) {
		return tagio.NavidromeConfig{CoverArtPriority: "folder.*, embedded"}, nil
	}
	origPub := r2.m.ix.publish
	r2.m.ix.publish = func(s Status) {
		if !checked && slices.Equal(s.CoverNames, []string{"folder.*"}) {
			checked = true
			ms := r2.createUpload(alice, uploadCreateReq{Folder: "MidWalk", Files: []uploadInputFile{{Path: "01.flac", Size: int64(len(flac))}, {Path: "art.jpg", Size: 100}}})
			if ms.CoverPromoted != "art.jpg to folder.jpg" {
				t.Errorf("mid-walk cover_promoted=%q", ms.CoverPromoted)
			}
			r2.cancelUpload(alice, ms.ID)
		}
		if origPub != nil {
			origPub(s)
		}
	}
	r2.walk()
	r2.m.ix.publish = origPub
	if !checked {
		t.Fatal("mid-walk cover_names publish did not fire")
	}
}

func TestUploadCollisionsConcurrencyAndRetry(t *testing.T) {
	dir := t.TempDir()
	for _, d := range []string{"src", "empty", "full"} {
		_ = os.Mkdir(filepath.Join(dir, d), 0o755)
	}
	_ = os.WriteFile(filepath.Join(dir, "src", "ok.txt"), []byte("ok"), 0o644)
	_ = os.WriteFile(filepath.Join(dir, "full", "keep"), []byte("k"), 0o644)
	_ = os.WriteFile(filepath.Join(dir, "file"), []byte("f"), 0o644)
	for _, dst := range []string{"empty", "full", "file", "../escape"} {
		if renameNoReplaceDir(dir, "src", dst) == nil {
			t.Fatalf("renameNoReplaceDir(%q) should fail", dst)
		}
	}
	mustOK(t, renameNoReplaceDir(dir, "src", "fresh"))
	_, err := os.Stat(filepath.Join(dir, "fresh", "ok.txt"))
	mustOK(t, err)

	r, none := newRig(t), identity.Author{}
	flac := makeTaggedFLAC(t, map[string][]string{"ALBUM": {"Old Title"}, "ALBUMARTIST": {"Artist"}, "TITLE": {"One"}, "TRACKNUMBER": {"1"}})
	flacNew := makeTaggedFLAC(t, map[string][]string{"ALBUM": {"New Title"}, "ALBUMARTIST": {"Artist"}, "TITLE": {"Two"}, "TRACKNUMBER": {"1"}})

	var wg sync.WaitGroup
	codes, ids := make([]int, 2), make([]string, 2)
	for i := range 2 {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			rec := r.post("/api/library/uploads", flacReq("SameFolder", flac))
			codes[i] = rec.Code
			if rec.Code == http.StatusCreated {
				ids[i] = decode[uploadSessionJSON](t, rec).ID
			}
		}(i)
	}
	wg.Wait()
	if (codes[0] == http.StatusCreated) == (codes[1] == http.StatusCreated) || (codes[0] != http.StatusConflict && codes[1] != http.StatusConflict) {
		t.Fatalf("concurrent create codes=%v", codes)
	}
	for _, id := range ids {
		if id != "" {
			r.cancelUpload(none, id)
		}
	}

	// Finish-time rename race -> 409 exists + staging cleaned up.
	rs := r.createUpload(none, flacReq("RaceAlbum", flac))
	r.putChunkOK(none, rs.ID, 0, 0, flac)
	_ = os.MkdirAll(filepath.Join(r.root, "uploads", "RaceAlbum"), 0o755)
	expectHTTP(t, r.finishUpload(none, rs.ID), http.StatusConflict, `"reason":"exists"`)
	if _, err := os.Stat(r.stageDir(rs.ID)); !os.IsNotExist(err) {
		t.Fatal("race stage remained")
	}

	// Busy create + ZIP retry after post-extraction busy preserves extracted files.
	r.m.SetBusy(func(d string) bool { return strings.HasSuffix(d, "BusyCreate") })
	expectHTTP(t, r.post("/api/library/uploads", flacReq("BusyCreate", flac)), http.StatusConflict)
	zipBytes := makeZip(t, []zipEnt{{"01.flac", flac, 0}})
	zs := r.createUpload(none, uploadCreateReq{Folder: "BusyZip", Archive: true, Files: []uploadInputFile{{Path: "a.zip", Size: int64(len(zipBytes))}}})
	r.putChunkOK(none, zs.ID, 0, 0, zipBytes)
	busyChecks, busyAbs := 0, filepath.Join(r.root, "uploads", "BusyZip")
	r.m.SetBusy(func(d string) bool {
		if d != busyAbs {
			return false
		}
		busyChecks++
		return busyChecks == 2
	})
	expectHTTP(t, r.finishUpload(none, zs.ID), http.StatusConflict, `"reason":"busy"`)
	_, err = os.Stat(filepath.Join(r.stageDir(zs.ID), "01.flac"))
	mustOK(t, err)
	r.m.SetBusy(nil)
	expectHTTP(t, r.finishUpload(none, zs.ID), http.StatusOK)

	// Reused folder walk-generation guard + 4 concurrent uploads under -race.
	r.write("uploads/Reused/01.flac", flac)
	r.walk()
	_ = os.RemoveAll(filepath.Join(r.root, "uploads", "Reused"))
	ru, ruFin := r.uploadFiles(none, "Reused", map[string][]byte{"01.flac": flacNew})
	expectHTTP(t, ruFin, http.StatusOK)
	if pre := decode[uploadSessionJSON](t, ruFin); pre.Indexed || len(pre.Albums) != 0 {
		t.Fatalf("pre-walk=%+v", pre)
	}
	r.walk()
	if post := decode[uploadSessionJSON](t, r.getUpload(none, ru.ID)); !post.Indexed || len(post.Albums) != 1 || post.Albums[0].Title != "New Title" {
		t.Fatalf("post-walk=%+v", post)
	}
	for i := range 4 {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			if _, rec := r.uploadFiles(none, "Conc-"+strconv.Itoa(n), map[string][]byte{"01.flac": flac}); rec.Code != http.StatusOK {
				t.Errorf("conc %d: %d %s", n, rec.Code, rec.Body)
			}
		}(i)
	}
	wg.Wait()
}

func TestUploadLimitsDiskSpaceAndTimeouts(t *testing.T) {
	r, flac := newRig(t), sampleFLAC(t)
	alice, bob := identity.Author{ID: "u-alice", Name: "Alice"}, identity.Author{ID: "u-bob", Name: "Bob"}
	var clockMu sync.Mutex
	now := time.Now()
	r.m.uploads.now = func() time.Time { clockMu.Lock(); defer clockMu.Unlock(); return now }
	advance := func(d time.Duration) { clockMu.Lock(); now = now.Add(d); clockMu.Unlock() }

	// 8-session cap + 30m uploading TTL sweep + 15m done TTL sweep.
	var capIDs []string
	for i := range uploadMaxSessions {
		capIDs = append(capIDs, r.createUpload(alice, flacReq("Cap-"+strconv.Itoa(i), flac)).ID)
	}
	expectHTTP(t, r.postAs(alice, "/api/library/uploads", flacReq("Cap-Over", flac)), http.StatusTooManyRequests)
	advance(uploadSessionTTL + time.Minute)
	if r.m.uploads.sweepExpired() < uploadMaxSessions {
		t.Fatal("uploading sessions not swept")
	}
	if _, err := os.Stat(r.stageDir(capIDs[0])); !os.IsNotExist(err) {
		t.Fatal("expired stage dir remained")
	}
	doneSess, doneFin := r.uploadFiles(alice, "DoneTTL", map[string][]byte{"01.flac": flac})
	expectHTTP(t, doneFin, http.StatusOK)
	advance(uploadDoneTTL + time.Minute)
	if r.m.uploads.sweepExpired() != 1 || r.getUpload(alice, doneSess.ID).Code != http.StatusNotFound {
		t.Fatal("done session not swept after uploadDoneTTL")
	}

	// Active chunk protected from TTL sweep & same-author takeover.
	slow := r.createUpload(alice, flacReq("SlowChunk", flac))
	started, release, putDone := make(chan struct{}), make(chan struct{}), make(chan int, 1)
	go func() {
		e := echo.New()
		e.HTTPErrorHandler = web.ErrorHandler
		r.m.Routes(e.Group("/api"))
		req := httptest.NewRequest(http.MethodPut, "/api/library/uploads/"+slow.ID+"/files/0?offset=0", &blockingReader{data: flac, started: started, release: release})
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req.WithContext(identity.With(req.Context(), alice)))
		putDone <- rec.Code
	}()
	<-started
	advance(uploadSessionTTL + 5*time.Minute)
	if r.m.uploads.sweepExpired() != 0 {
		t.Fatal("in-flight session swept")
	}
	expectHTTP(t, r.postAs(alice, "/api/library/uploads", flacReq("SlowChunk", flac)), http.StatusConflict)
	close(release)
	if <-putDone != http.StatusOK {
		t.Fatal("slow PUT failed")
	}
	expectHTTP(t, r.finishUpload(alice, slow.ID), http.StatusOK)

	// 2m same-author takeover vs other user + canceled-context takeover preservation.
	old := r.createUpload(alice, flacReq("Takeover", flac))
	advance(time.Minute)
	expectHTTP(t, r.rawAs(alice, http.MethodGet, "/api/library/uploads/check?folder=Takeover", nil), http.StatusOK, "2 minutes")
	advance(uploadTakeoverGrace)
	expectHTTP(t, r.postAs(bob, "/api/library/uploads", flacReq("Takeover", flac)), http.StatusConflict)
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	b, _ := json.Marshal(flacReq("Takeover", flac))
	_ = r.rawCtx(canceledCtx, alice, http.MethodPost, "/api/library/uploads", b)
	expectHTTP(t, r.getUpload(alice, old.ID), http.StatusOK)
	advance(uploadTakeoverGrace)
	_ = r.createUpload(alice, flacReq("Takeover", flac))
	expectHTTP(t, r.getUpload(alice, old.ID), http.StatusNotFound)
	if _, err := os.Stat(r.stageDir(old.ID)); !os.IsNotExist(err) {
		t.Fatal("old stage dir remained")
	}

	// 507 disk space: folder, 2x ZIP, extraction, concurrent reservation, failed-507 takeover preservation.
	compZip := makeZip(t, []zipEnt{{"01.flac", bytes.Repeat([]byte("A"), 32*1024), 0}})
	r.m.uploads.freeSpace = func(string) (uint64, bool) { return uint64(len(flac)) - 1, true }
	expectHTTP(t, r.postAs(alice, "/api/library/uploads", flacReq("LowF", flac)), http.StatusInsufficientStorage)
	r.m.uploads.freeSpace = func(string) (uint64, bool) { return uint64(len(compZip))*2 - 1, true }
	expectHTTP(t, r.postAs(alice, "/api/library/uploads", uploadCreateReq{Folder: "LowZ", Archive: true, Files: []uploadInputFile{{Path: "a.zip", Size: int64(len(compZip))}}}), http.StatusInsufficientStorage)
	r.m.uploads.freeSpace = func(string) (uint64, bool) { return 16 * 1024, true }
	_, lowEx := r.uploadZip(alice, "LowExtract", "c.zip", compZip)
	expectHTTP(t, lowEx, http.StatusInsufficientStorage)
	r.m.uploads.freeSpace = func(string) (uint64, bool) { return 64 * 1024, true }
	holder := r.createUpload(alice, uploadCreateReq{Folder: "SpaceHolder", Files: []uploadInputFile{{Path: "01.flac", Size: 40 * 1024}}})
	_, concEx := r.uploadZip(alice, "BlockedExtract", "c.zip", compZip)
	expectHTTP(t, concEx, http.StatusInsufficientStorage)
	r.cancelUpload(alice, holder.ID)
	r.m.uploads.freeSpace = availableDiskBytes
	keep := r.createUpload(alice, flacReq("Keep507", flac))
	advance(uploadTakeoverGrace + time.Second)
	r.m.uploads.freeSpace = func(string) (uint64, bool) { return 1, true }
	expectHTTP(t, r.postAs(alice, "/api/library/uploads", flacReq("Keep507", flac)), http.StatusInsufficientStorage)
	expectHTTP(t, r.getUpload(alice, keep.ID), http.StatusOK)
	r.m.uploads.freeSpace = availableDiskBytes

	// Non-blocking GET during finishing.
	nb := r.createUpload(alice, flacReq("NonBlock", flac))
	live, _, _, _ := r.m.uploads.get(nb.ID, alice.ID)
	live.mu.Lock()
	r.m.uploads.mu.Lock()
	live.state = uploadStateFinishing
	r.m.uploads.mu.Unlock()
	gotCh := make(chan *httptest.ResponseRecorder, 1)
	go func() { gotCh <- r.getUpload(alice, nb.ID) }()
	select {
	case rec := <-gotCh:
		expectHTTP(t, rec, http.StatusOK, `"state":"finishing"`)
	case <-time.After(2 * time.Second):
		live.mu.Unlock()
		t.Fatal("GET blocked during finishing")
	}
	r.m.uploads.mu.Lock()
	live.state = uploadStateUploading
	r.m.uploads.mu.Unlock()
	live.mu.Unlock()
	r.cancelUpload(alice, nb.ID)

	// Real TCP PUT per-chunk read deadline + closeAll shutdown interrupt.
	startTCP := func(timeout time.Duration) (*rig, *httptest.Server) {
		rr := newRig(t)
		rr.m.uploads.chunkReadTimeout = timeout
		e := echo.New()
		e.HTTPErrorHandler = web.ErrorHandler
		rr.m.Routes(e.Group("/api"))
		srv := httptest.NewServer(e)
		t.Cleanup(srv.Close)
		return rr, srv
	}
	r3, srv3 := startTCP(120 * time.Millisecond)
	dl := r3.createUpload(identity.Author{}, flacReq("Deadline", flac))
	pr, pw := io.Pipe()
	go func() { _, _ = pw.Write(flac[:16]) }()
	req, _ := http.NewRequest(http.MethodPut, srv3.URL+"/api/library/uploads/"+dl.ID+"/files/0?offset=0", pr)
	if resp, err := srv3.Client().Do(req); err == nil {
		_ = resp.Body.Close()
		if resp.StatusCode == http.StatusOK {
			t.Fatal("stalled PUT succeeded")
		}
	}
	_ = pw.Close()
	retryReq, _ := http.NewRequest(http.MethodPut, srv3.URL+"/api/library/uploads/"+dl.ID+"/files/0?offset=0", bytes.NewReader(flac))
	if resp, err := srv3.Client().Do(retryReq); err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("retry after deadline: resp=%v err=%v", resp, err)
	} else {
		_ = resp.Body.Close()
	}

	r4, srv4 := startTCP(5 * time.Minute)
	sd := r4.createUpload(identity.Author{}, flacReq("Shutdown", flac))
	pr4, pw4 := io.Pipe()
	wrote, sdDone := make(chan struct{}), make(chan struct{})
	go func() { _, _ = pw4.Write(flac[:16]); close(wrote) }()
	go func() {
		defer close(sdDone)
		req4, _ := http.NewRequest(http.MethodPut, srv4.URL+"/api/library/uploads/"+sd.ID+"/files/0?offset=0", pr4)
		if resp, err := srv4.Client().Do(req4); err == nil {
			_ = resp.Body.Close()
		}
	}()
	<-wrote
	for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		r4.m.uploads.mu.Lock()
		n := r4.m.uploads.sessions[sd.ID].inFlight
		r4.m.uploads.mu.Unlock()
		if n > 0 {
			break
		}
	}
	r4.m.uploads.closeAll()
	_ = pw4.Close()
	select {
	case <-sdDone:
	case <-time.After(2 * time.Second):
		t.Fatal("stalled PUT did not exit on closeAll")
	}
}

func TestUploadPendingDeleteGuard(t *testing.T) {
	r, flac, none := newRig(t), sampleFLAC(t), identity.Author{}
	r.write("uploads/Reused/01.flac", flac)
	r.walk()
	r.deleteAlbum(r.albumID("Guard Album"), ConfirmDelete)
	_ = os.Rename(filepath.Join(r.root, "uploads", "Reused"), filepath.Join(t.TempDir(), "ReusedOld"))

	for _, cand := range []string{"Reused", "reused"} {
		if chk := decode[uploadCheckJSON](t, r.do(http.MethodGet, "/api/library/uploads/check?folder="+cand)); chk.OK || chk.Reason != ReasonBusy {
			t.Fatalf("check(%q)=%+v", cand, chk)
		}
		expectHTTP(t, r.post("/api/library/uploads", flacReq(cand, flac)), http.StatusConflict, `"reason":"busy"`)
	}
	finSess := r.createUpload(none, flacReq("PendingFinish", flac))
	r.putChunkOK(none, finSess.ID, 0, 0, flac)
	var delID int64
	mustOK(t, r.m.store.db.W.QueryRow(`INSERT INTO library_changes (kind, album_id, folder, title, artist, state, request, conflicts, created_at)
		VALUES (?, 0, 'uploads/PendingFinish/CD 1', 'Old', 'Artist', ?, '{}', '[]', '2026-01-01T00:00:00Z') RETURNING id`, KindDelete, StateWriting).Scan(&delID))
	expectHTTP(t, r.finishUpload(none, finSess.ID), http.StatusConflict, `"reason":"busy"`)
	_, _ = r.m.store.db.W.Exec(`UPDATE library_changes SET state = ? WHERE id = ?`, StateDone, delID)
	expectHTTP(t, r.finishUpload(none, finSess.ID), http.StatusOK)

	r.startJobs()
	r.drain()
	_, okRec := r.uploadFiles(none, "Reused", map[string][]byte{"01.flac": flac})
	expectHTTP(t, okRec, http.StatusOK)
}

func TestUploadSourceAttributionAndIndexDir(t *testing.T) {
	r := newRig(t)
	recs := func(context.Context) ([]Record, error) {
		return []Record{
			{Source: "qobuz", Kind: string(source.KindAlbum), ItemID: "123", Folder: "qobuz/Same Name", DownloadID: 9, At: time.Now()},
			{Source: "qobuz", Kind: string(source.KindAlbum), ItemID: "456", Folder: "qobuz/Moved Album", DownloadID: 10, At: time.Now()},
		}, nil
	}
	r.m.SetRecords(recs)
	r.m.ix.recs = recs
	r.add("uploads/Same Name/01.flac", "track.flac", map[string][]string{"ALBUM": {"Same Name"}, "ARTIST": {"A"}, "TITLE": {"T"}, "TRACKNUMBER": {"1"}})
	r.add("other/Moved Album/01.flac", "track.flac", map[string][]string{"ALBUM": {"Moved Album"}, "ARTIST": {"B"}, "TITLE": {"T2"}, "TRACKNUMBER": {"1"}})
	r.walk()
	byFolder := map[string]string{}
	for _, a := range r.albums("").Albums {
		byFolder[a.Folder] = a.Source.ID
	}
	if byFolder["other/Moved Album"] != "qobuz" || byFolder["uploads/Same Name"] != UploadSourceID {
		t.Fatalf("sources=%v", byFolder)
	}

	dbPath := filepath.Join(t.TempDir(), "shelf.db")
	dbtest.Seed(t, dbPath, dbtest.Platform, New())
	d, err := db.Open(dbPath)
	mustOK(t, err)
	t.Cleanup(func() { _ = d.Close() })
	m := New()
	mustOK(t, m.Init(module.Deps{Cfg: &config.Config{MusicDir: t.TempDir(), DataDir: t.TempDir(), UploadDir: "incoming"}, Log: dbtest.Discard, DB: d, Jobs: jobs.New(d, time.UTC, dbtest.Discard)}))
	if m.ix.status().UploadDir != "incoming" {
		t.Fatalf("UploadDir=%q", m.ix.status().UploadDir)
	}

	rc := newRig(t)
	_ = os.MkdirAll(filepath.Join(rc.root, "Uploads"), 0o755)
	wantDir := "uploads"
	if s1, e1 := os.Lstat(filepath.Join(rc.root, "Uploads")); e1 == nil {
		if s2, e2 := os.Lstat(filepath.Join(rc.root, "uploads")); e2 == nil && os.SameFile(s1, s2) {
			wantDir = "Uploads"
		}
	}
	if rc.m.resolvedUploadDir() != wantDir || rc.m.ix.load(bg) != nil || rc.m.ix.status().UploadDir != wantDir {
		t.Fatalf("resolved=%q status=%q want=%q", rc.m.resolvedUploadDir(), rc.m.ix.status().UploadDir, wantDir)
	}
	rc.m.ix.set(func(s *Status) { s.Folders = []FolderState{{Name: "Uploads", Writable: true, Locked: 3}}; s.Locked = 4 })
	rc.m.ix.probe()
	if st := rc.m.ix.status(); st.Locked != 4 || len(st.Folders) != 1 || st.Folders[0].Locked != 3 {
		t.Fatalf("probe=%+v", st)
	}
	if idx := decode[Status](t, rc.do(http.MethodGet, "/api/library/index")); idx.UploadDir != wantDir || !slices.Equal(idx.CoverNames, tagio.DefaultRules().CoverNames()) {
		t.Fatalf("GET /index=%+v", idx)
	}
	sess, fin := rc.uploadFiles(identity.Author{}, "CaseResolved", map[string][]byte{"01.flac": sampleFLAC(t)})
	expectHTTP(t, fin, http.StatusOK)
	if sess.Folder != wantDir+"/CaseResolved" {
		t.Fatalf("folder=%q", sess.Folder)
	}
	rc.walk()
	if polled := decode[uploadSessionJSON](t, rc.getUpload(identity.Author{}, sess.ID)); !polled.Indexed || len(polled.Albums) != 1 || polled.Albums[0].Folder != wantDir+"/CaseResolved" || polled.Albums[0].Source.ID != UploadSourceID {
		t.Fatalf("polled=%+v", polled)
	}
}

func TestUploadStartupSweepAndSymlinkBoundaries(t *testing.T) {
	r, flac, alice := newRig(t), sampleFLAC(t), identity.Author{ID: "u-alice", Name: "alice"}
	r.write("uploads/KeepAlbum/01.flac", flac)
	mkStage := func(base string, marker []byte) string {
		p := filepath.Join(r.root, "uploads", base)
		_ = os.MkdirAll(p, 0o755)
		if marker != nil {
			_ = os.WriteFile(filepath.Join(p, uploadStageMarker), marker, 0o600)
		}
		return p
	}
	validID := "0123456789abcdef0123456789abcdef"
	validDir := mkStage(uploadStagePrefix+validID, []byte(validID+"\n"))
	unmarked := mkStage(uploadStagePrefix+"abcdef0123456789abcdef0123456789", nil)
	emptyID := mkStage(uploadStagePrefix, []byte{})
	mismatch := mkStage(uploadStagePrefix+"fedcba9876543210fedcba9876543210", []byte("00000000000000000000000000000000\n"))
	oversized := mkStage(uploadStagePrefix+"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", []byte("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"+strings.Repeat(" ", 120)+"extra"))
	fifoDir := mkStage(uploadStagePrefix+"cccccccccccccccccccccccccccccccc", nil)
	mustOK(t, syscall.Mkfifo(filepath.Join(fifoDir, uploadStageMarker), 0o600))
	if n, err := sweepUploadStaging(r.root, "uploads", os.Getuid()); err != nil || n != 1 {
		t.Fatalf("sweep=%d err=%v", n, err)
	}
	if _, err := os.Stat(validDir); !os.IsNotExist(err) {
		t.Fatal("valid stage dir remained")
	}
	for _, keep := range []string{unmarked, emptyID, mismatch, oversized, fifoDir, filepath.Join(r.root, "uploads", "KeepAlbum", "01.flac")} {
		_, err := os.Stat(keep)
		mustOK(t, err)
	}

	// Symlinked music root (with & without trailing slash) and symlinked uploads dir refused.
	symTarget, symID := t.TempDir(), "fedcba9876543210fedcba9876543210"
	symMarked := filepath.Join(symTarget, "uploads", uploadStagePrefix+symID)
	_ = os.MkdirAll(symMarked, 0o755)
	_ = os.WriteFile(filepath.Join(symMarked, uploadStageMarker), []byte(symID+"\n"), 0o600)
	_ = os.MkdirAll(filepath.Join(symTarget, "Uploads"), 0o755)
	symRoot := filepath.Join(t.TempDir(), "music-link")
	_ = os.Symlink(symTarget, symRoot)
	for _, cand := range []string{symRoot, symRoot + string(filepath.Separator)} {
		if n, err := sweepUploadStaging(cand, "uploads", os.Getuid()); err != nil || n != 0 {
			t.Fatalf("sweep(%q)=(%d,%v)", cand, n, err)
		}
	}
	realRoot := t.TempDir()
	_ = os.Symlink(filepath.Join(symTarget, "uploads"), filepath.Join(realRoot, "uploads"))
	if n, err := sweepUploadStaging(realRoot, "uploads", os.Getuid()); err != nil || n != 0 || resolveUploadDir(symRoot, "uploads") != "uploads" {
		t.Fatalf("symlink boundary failed: n=%d err=%v", n, err)
	}
	_, err := os.Stat(filepath.Join(symMarked, uploadStageMarker))
	mustOK(t, err)

	// Runtime symlink at stage dir on cancel, PUT, and finish + inner symlink cleanup.
	victim := filepath.Join(t.TempDir(), "victim")
	_ = os.MkdirAll(victim, 0o755)
	_ = os.WriteFile(filepath.Join(victim, "keep.txt"), []byte("safe"), 0o644)
	_ = os.WriteFile(filepath.Join(victim, "01.flac"), flac, 0o644)
	swapLink := func(id string) string {
		st := r.stageDir(id)
		_ = os.RemoveAll(st)
		_ = os.Symlink(victim, st)
		return st
	}
	sC := r.createUpload(alice, flacReq("SymCancel", flac))
	lc := swapLink(sC.ID)
	r.cancelUpload(alice, sC.ID)
	_ = os.Remove(lc)

	sP := r.createUpload(alice, flacReq("SymPut", flac))
	lp := swapLink(sP.ID)
	expectHTTP(t, r.putChunk(alice, sP.ID, 0, 0, flac), http.StatusConflict, `"reason":"locked"`)
	_ = os.Remove(lp)

	sF := r.createUpload(alice, flacReq("SymFin", flac))
	r.putChunkOK(alice, sF.ID, 0, 0, flac)
	lf := swapLink(sF.ID)
	expectHTTP(t, r.finishUpload(alice, sF.ID), http.StatusConflict, `"reason":"locked"`)
	_ = os.Remove(lf)

	nestedID := "1234567890abcdef1234567890abcdef"
	nestedDir := mkStage(uploadStagePrefix+nestedID, []byte(nestedID+"\n"))
	_ = os.MkdirAll(filepath.Join(nestedDir, "Disc 1"), 0o755)
	_ = os.WriteFile(filepath.Join(nestedDir, "Disc 1", "01.flac"), flac, 0o644)
	_ = os.Symlink(victim, filepath.Join(nestedDir, "link-to-victim"))
	if !removeVerifiedStageDir(nil, r.root, "uploads", uploadStagePrefix+nestedID, nestedID, os.Getuid(), nil) {
		t.Fatal("removeVerifiedStageDir failed")
	}
	if _, err := os.Stat(nestedDir); !os.IsNotExist(err) {
		t.Fatal("nested stage dir remained")
	}
	_, err = os.Stat(filepath.Join(victim, "keep.txt"))
	mustOK(t, err)

	// Directory replacement during cleanup never removes the replacement directory.
	swapID := "abcdefabcdefabcdefabcdefabcdefab"
	swapDir := mkStage(uploadStagePrefix+swapID, []byte(swapID+"\n"))
	mustOK(t, os.WriteFile(filepath.Join(swapDir, "01.flac"), flac, 0o644))
	movedAside := filepath.Join(t.TempDir(), "moved-stage")
	replacement := filepath.Join(t.TempDir(), "replacement")
	mustOK(t, os.MkdirAll(replacement, 0o755))
	mustOK(t, os.WriteFile(filepath.Join(replacement, "precious.txt"), []byte("keep"), 0o644))
	if removeVerifiedStageDir(nil, r.root, "uploads", uploadStagePrefix+swapID, swapID, os.Getuid(), func(string) {
		mustOK(t, os.Rename(swapDir, movedAside))
		mustOK(t, os.Rename(replacement, swapDir))
	}) {
		t.Fatal("cleanup succeeded after directory replacement")
	}
	gotKeep, err := os.ReadFile(filepath.Join(swapDir, "precious.txt"))
	if err != nil || string(gotKeep) != "keep" {
		t.Fatalf("replacement directory modified: err=%v data=%q", err, gotKeep)
	}
	_ = os.RemoveAll(swapDir)

	// Resumed chunk rejects a same-size substituted file (both unlink+recreate and atomic rename) and a hard-linked file without modifying them.
	half := len(flac) / 2
	subSess := r.createUpload(alice, flacReq("Substituted", flac))
	r.putChunkOK(alice, subSess.ID, 0, 0, flac[:half])
	subPath := filepath.Join(r.stageDir(subSess.ID), "01.flac")
	sentinel := bytes.Repeat([]byte("S"), half)
	mustOK(t, os.Remove(subPath))
	mustOK(t, os.WriteFile(subPath, sentinel, 0o644))
	expectHTTP(t, r.putChunk(alice, subSess.ID, 0, int64(half), flac[half:]), http.StatusConflict, `"reason":"locked"`)

	subSess2 := r.createUpload(alice, flacReq("SubstitutedRename", flac))
	r.putChunkOK(alice, subSess2.ID, 0, 0, flac[:half])
	subTmp := filepath.Join(t.TempDir(), "swap.flac")
	mustOK(t, os.WriteFile(subTmp, sentinel, 0o644))
	mustOK(t, os.Rename(subTmp, filepath.Join(r.stageDir(subSess2.ID), "01.flac")))
	expectHTTP(t, r.putChunk(alice, subSess2.ID, 0, int64(half), flac[half:]), http.StatusConflict, `"reason":"locked"`)

	hlSess := r.createUpload(alice, flacReq("HardLinked", flac))
	r.putChunkOK(alice, hlSess.ID, 0, 0, flac[:half])
	hlOutside := filepath.Join(t.TempDir(), "hardlink.flac")
	mustOK(t, os.Link(filepath.Join(r.stageDir(hlSess.ID), "01.flac"), hlOutside))
	expectHTTP(t, r.putChunk(alice, hlSess.ID, 0, int64(half), flac[half:]), http.StatusConflict, `"reason":"locked"`)
	hlGot, err := os.ReadFile(hlOutside)
	if err != nil || !bytes.Equal(hlGot, flac[:half]) {
		t.Fatalf("hard-linked file modified: len=%d want=%d err=%v", len(hlGot), half, err)
	}

	// Switching away from an incomplete file is refused so its descriptor stays pinned.
	seqSess := r.createUpload(alice, uploadCreateReq{Folder: "SequentialFiles", Files: []uploadInputFile{{Path: "01.flac", Size: int64(len(flac))}, {Path: "02.flac", Size: int64(len(flac))}}})
	r.putChunkOK(alice, seqSess.ID, 0, 0, flac[:half])
	expectHTTP(t, r.putChunk(alice, seqSess.ID, 1, 0, flac), http.StatusConflict, "finish the active file")
	r.putChunkOK(alice, seqSess.ID, 0, int64(half), flac[half:])
	r.putChunkOK(alice, seqSess.ID, 1, 0, flac)
	r.cancelUpload(alice, seqSess.ID)

	// Replacing a staged .archive.zip (both atomic rename and unlink+recreate) before finish refuses extraction,
	// and tampering with .archive.zip during extraction fails finish instead of publishing it.
	zOrig := makeZip(t, []zipEnt{{"01.flac", flac, 0}})
	zSess := r.createUpload(alice, uploadCreateReq{Folder: "SwapArchive", Archive: true, Files: []uploadInputFile{{Path: "a.zip", Size: int64(len(zOrig))}}})
	r.putChunkOK(alice, zSess.ID, 0, 0, zOrig)
	zSwap := filepath.Join(t.TempDir(), "swap.zip")
	mustOK(t, os.WriteFile(zSwap, bytes.Repeat([]byte("Z"), len(zOrig)), 0o644))
	mustOK(t, os.Rename(zSwap, filepath.Join(r.stageDir(zSess.ID), uploadArchiveFileName)))
	expectHTTP(t, r.finishUpload(alice, zSess.ID), http.StatusConflict, `"reason":"locked"`)
	if exists(t, r, "uploads/SwapArchive") {
		t.Fatal("substituted archive was published")
	}

	zSess2 := r.createUpload(alice, uploadCreateReq{Folder: "UnlinkArchive", Archive: true, Files: []uploadInputFile{{Path: "a.zip", Size: int64(len(zOrig))}}})
	r.putChunkOK(alice, zSess2.ID, 0, 0, zOrig)
	zPath2 := filepath.Join(r.stageDir(zSess2.ID), uploadArchiveFileName)
	mustOK(t, os.Remove(zPath2))
	mustOK(t, os.WriteFile(zPath2, bytes.Repeat([]byte("Z"), len(zOrig)), 0o644))
	expectHTTP(t, r.finishUpload(alice, zSess2.ID), http.StatusConflict, `"reason":"locked"`)

	zSess3 := r.createUpload(alice, uploadCreateReq{Folder: "TamperArchiveDuringExtract", Archive: true, Files: []uploadInputFile{{Path: "a.zip", Size: int64(len(zOrig))}}})
	r.putChunkOK(alice, zSess3.ID, 0, 0, zOrig)
	r.m.uploads.beforeArchiveRemove = func(s *uploadSession) {
		if s.id == zSess3.ID {
			p := filepath.Join(r.stageDir(zSess3.ID), uploadArchiveFileName)
			mustOK(t, os.Remove(p))
			mustOK(t, os.WriteFile(p, []byte("stray"), 0o644))
		}
	}
	expectHTTP(t, r.finishUpload(alice, zSess3.ID), http.StatusConflict, `"reason":"locked"`)
	r.m.uploads.beforeArchiveRemove = nil
	if exists(t, r, "uploads/TamperArchiveDuringExtract") {
		t.Fatal("archive tamper during extraction still published folder")
	}

	// Failing openSessionStage on a completed ZIP closes its pinned descriptor,
	// and unlockSession closes activeFH when closeAll runs while sess.mu is held.
	zSess4 := r.createUpload(alice, uploadCreateReq{Folder: "StageGoneZip", Archive: true, Files: []uploadInputFile{{Path: "a.zip", Size: int64(len(zOrig))}}})
	r.putChunkOK(alice, zSess4.ID, 0, 0, zOrig)
	liveZ4, _, _, _ := r.m.uploads.get(zSess4.ID, alice.ID)
	mustOK(t, os.Remove(filepath.Join(r.stageDir(zSess4.ID), uploadStageMarker)))
	expectHTTP(t, r.finishUpload(alice, zSess4.ID), http.StatusConflict, `"reason":"locked"`)
	if liveZ4.activeFH != nil {
		t.Fatal("activeFH remained open after openSessionStage failure")
	}

	rClose := newRig(t)
	sClose := rClose.createUpload(alice, flacReq("CloseHandoff", flac))
	rClose.putChunkOK(alice, sClose.ID, 0, 0, flac[:half])
	liveClose, _, _, _ := rClose.m.uploads.get(sClose.ID, alice.ID)
	liveClose.mu.Lock()
	rClose.m.uploads.closeAll()
	rClose.m.uploads.unlockSession(liveClose)
	if liveClose.activeFH != nil {
		t.Fatal("activeFH remained open after closeAll + unlockSession handoff")
	}

	// Swapping the staging directory after verification refuses publication.
	pubSess := r.createUpload(alice, flacReq("SwapAfterVerify", flac))
	r.putChunkOK(alice, pubSess.ID, 0, 0, flac)
	movedPub := filepath.Join(t.TempDir(), "moved-pub")
	decoyPub := filepath.Join(t.TempDir(), "decoy-pub")
	mustOK(t, os.MkdirAll(decoyPub, 0o755))
	mustOK(t, os.WriteFile(filepath.Join(decoyPub, "decoy.txt"), []byte("decoy"), 0o644))
	r.m.uploads.afterVerify = func(s *uploadSession) {
		if s.id == pubSess.ID {
			mustOK(t, os.Rename(r.stageDir(pubSess.ID), movedPub))
			mustOK(t, os.Rename(decoyPub, r.stageDir(pubSess.ID)))
		}
	}
	expectHTTP(t, r.finishUpload(alice, pubSess.ID), http.StatusConflict, `"reason":"locked"`)
	r.m.uploads.afterVerify = nil
	if exists(t, r, "uploads/SwapAfterVerify") {
		t.Fatal("swapped staging directory was published")
	}
	if _, err := os.Stat(filepath.Join(r.stageDir(pubSess.ID), "decoy.txt")); err != nil {
		t.Fatalf("decoy directory damaged: %v", err)
	}
	_ = os.RemoveAll(r.stageDir(pubSess.ID))

	// Moving SHELF_UPLOAD_DIR after verification refuses publication and records no History row.
	rParent := newRig(t)
	parentSess := rParent.createUpload(alice, flacReq("MovedParent", flac))
	rParent.putChunkOK(alice, parentSess.ID, 0, 0, flac)
	movedUploads := filepath.Join(t.TempDir(), "moved-uploads")
	rParent.m.uploads.afterVerify = func(s *uploadSession) {
		if s.id == parentSess.ID {
			mustOK(t, os.Rename(filepath.Join(rParent.root, "uploads"), movedUploads))
			mustOK(t, os.MkdirAll(filepath.Join(rParent.root, "uploads"), 0o755))
		}
	}
	expectHTTP(t, rParent.finishUpload(alice, parentSess.ID), http.StatusConflict, `"reason":"locked"`)
	rParent.m.uploads.afterVerify = nil
	if exists(t, rParent, "uploads/MovedParent") {
		t.Fatal("album published into moved parent")
	}
	if h := decode[historyJSON](t, rParent.do(http.MethodGet, "/api/library/history")); len(h.Changes) != 0 {
		t.Fatalf("unexpected history after moved parent: %+v", h.Changes)
	}
}

func TestUploadFinishDisconnectAndRetry(t *testing.T) {
	r, flac, alice := newRig(t), sampleFLAC(t), identity.Author{ID: "u-alice", Name: "alice"}

	// Disconnecting the HTTP client on finish still completes publication so GET recovers done.
	sess := r.createUpload(alice, flacReq("DroppedFinish", flac))
	r.putChunkOK(alice, sess.ID, 0, 0, flac)
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	expectHTTP(t, r.rawCtx(canceledCtx, alice, http.MethodPost, "/api/library/uploads/"+sess.ID+"/finish", nil), http.StatusOK)
	if !exists(t, r, "uploads/DroppedFinish/01.flac") {
		t.Fatal("dropped finish did not publish album")
	}
	got := decode[uploadSessionJSON](t, r.getUpload(alice, sess.ID))
	if got.State != uploadStateDone {
		t.Fatalf("recovered state=%q want done", got.State)
	}

	// Transient pending-delete query failure returns 503 and preserves staging for retry.
	r2 := newRig(t)
	s2 := r2.createUpload(alice, flacReq("RetryAfter503", flac))
	r2.putChunkOK(alice, s2.ID, 0, 0, flac)
	origDB := r2.m.store.db
	closedDB := dbtest.Open(t, New())
	mustOK(t, closedDB.Close())
	r2.m.store.db = closedDB
	expectHTTP(t, r2.finishUpload(alice, s2.ID), http.StatusServiceUnavailable)
	if _, err := os.Stat(filepath.Join(r2.stageDir(s2.ID), "01.flac")); err != nil {
		t.Fatalf("staging lost after 503: %v", err)
	}
	r2.m.store.db = origDB
	expectHTTP(t, r2.finishUpload(alice, s2.ID), http.StatusOK)
	if !exists(t, r2, "uploads/RetryAfter503/01.flac") {
		t.Fatal("retry after 503 did not publish album")
	}
}

func TestUploadMigrationKeepsTheHistory(t *testing.T) {
	d := dbtest.Open(t, New())
	dbtest.DownTo(t, d, New(), 13)
	exec := func(q string, args ...any) {
		if _, err := d.W.Exec(q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	cnt := func(q string) int {
		var n int
		if err := d.W.Get(&n, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		return n
	}
	const at = "2026-12-20T10:00:00.000Z"
	ins := `INSERT INTO library_changes (id, kind, target, parent, album_id, folder, title, artist, state, created_at, author_id, author, origin)
		VALUES (?, ?, ?, ?, 1, 'qobuz/A', 'A', 'B', 'done', ?, ?, ?, ?)`
	exec(ins, 1, "save", nil, nil, at, "u1", "Alice", "proposal:1/acceptance:1")
	exec(ins, 2, "undo", 1, nil, at, "u1", "Alice", nil)
	exec(ins, 3, "redo", 1, nil, at, "u1", "Alice", nil)
	exec(ins, 4, "delete", nil, nil, at, "u2", "Bob", nil)
	exec(ins, 5, "save", nil, nil, at, "u1", "Alice", nil)
	exec(ins, 6, "save", nil, 5, at, "u1", "Alice", nil)
	exec(ins, 7, "save", nil, nil, at, nil, "", nil)
	exec(`DELETE FROM library_changes WHERE id = 7`)
	exec(`INSERT INTO library_change_files (change_id, path, before, after) VALUES (1, 'qobuz/A/01.flac', '{}', '{}')`)
	exec(`INSERT INTO library_runs (change_id, fixes) VALUES (5, '[]')`)
	exec(`INSERT INTO library_run_albums (run, position, album_id, change_id, title, artist, state) VALUES (5, 0, 1, 6, 'A', 'B', 'done')`)

	if err := db.MigrateUp(bg, d, dbtest.Discard, New()); err != nil {
		t.Fatal(err)
	}
	if cnt(`SELECT count(*) FROM library_changes`) != 6 || cnt(`SELECT count(*) FROM library_change_files`) != 1 ||
		cnt(`SELECT count(*) FROM library_run_albums`) != 1 || cnt(`SELECT count(*) FROM pragma_foreign_key_check`) != 0 ||
		cnt(`PRAGMA foreign_keys`) != 1 {
		t.Fatal("rebuild lost rows or broke foreign keys")
	}
	var authorID, author, origin string
	if err := d.W.QueryRow(`SELECT author_id, author, origin FROM library_changes WHERE id = 1`).Scan(&authorID, &author, &origin); err != nil || authorID != "u1" || author != "Alice" || origin != "proposal:1/acceptance:1" {
		t.Fatalf("preserved columns author_id=%q author=%q origin=%q err=%v", authorID, author, origin, err)
	}
	if _, err := d.W.Exec(ins, 9, "save", nil, nil, at, "u1", "Alice", "proposal:1/acceptance:1"); err == nil {
		t.Fatal("unique origin index not recreated")
	}
	var nextID int64
	if err := d.W.Get(&nextID, `INSERT INTO library_changes (kind, album_id, folder, title, artist, state, created_at, author)
		VALUES ('upload', 0, 'uploads/U', 'U', 'Artist', 'done', ?, 'Alice') RETURNING id`, at); err != nil || nextID != 8 {
		t.Fatalf("upload id=%d err=%v want 8", nextID, err)
	}

	dbtest.DownTo(t, d, New(), 13)
	if cnt(`SELECT count(*) FROM library_changes`) != 6 || cnt(`SELECT count(*) FROM library_change_files`) != 1 ||
		cnt(`SELECT count(*) FROM library_run_albums`) != 1 || cnt(`SELECT count(*) FROM pragma_foreign_key_check`) != 0 ||
		cnt(`PRAGMA foreign_keys`) != 1 {
		t.Fatal("down migration lost rows or broke foreign keys")
	}
	if err := d.W.QueryRow(`SELECT author_id, author, origin FROM library_changes WHERE id = 1`).Scan(&authorID, &author, &origin); err != nil || authorID != "u1" || author != "Alice" || origin != "proposal:1/acceptance:1" {
		t.Fatalf("down preserved columns author_id=%q author=%q origin=%q err=%v", authorID, author, origin, err)
	}
	var afterDownID int64
	if err := d.W.Get(&afterDownID, `INSERT INTO library_changes (kind, album_id, folder, title, artist, state, created_at, author)
		VALUES ('save', 1, 'qobuz/A', 'A', 'B', 'done', ?, 'Alice') RETURNING id`, at); err != nil || afterDownID != 9 {
		t.Fatalf("post-down id=%d err=%v want 9", afterDownID, err)
	}
}

func TestUploadUnlockSessionCloseAllHandoff(t *testing.T) {
	dir := t.TempDir()
	probe := filepath.Join(dir, "probe.bin")
	mustOK(t, os.WriteFile(probe, []byte("x"), 0o644))

	// Run parallel handoff loops across multiple goroutines so any gap between
	// releasing um.mu and releasing s.mu lets closeAll miss TryLock and leak activeFH.
	workers := min(max(runtime.GOMAXPROCS(0), 4), 8)
	const itersPerWorker = 2000
	errCh := make(chan error, workers)
	var all sync.WaitGroup
	for w := range workers {
		all.Add(1)
		go func() {
			defer all.Done()
			for i := range itersPerWorker {
				um := newUploadManager(dir)
				fh, err := os.Open(probe)
				if err != nil {
					errCh <- err
					return
				}
				sess := &uploadSession{id: "s", activeIdx: 0, activeFH: fh, state: uploadStateUploading}
				um.sessions[sess.id] = sess

				sess.mu.Lock()
				um.mu.Lock()
				unlockReady := make(chan struct{})
				var wg sync.WaitGroup
				wg.Add(2)
				go func() {
					defer wg.Done()
					close(unlockReady)
					um.unlockSession(sess)
				}()
				<-unlockReady
				runtime.Gosched()
				go func() {
					defer wg.Done()
					um.closeAll()
				}()
				<-um.shutdown
				um.mu.Unlock()
				wg.Wait()

				if sess.activeFH != nil {
					_ = fh.Close()
					errCh <- fmt.Errorf("worker %d iter %d: activeFH remained open after concurrent unlockSession and closeAll", w, i)
					return
				}
				if _, err := fh.Stat(); !errors.Is(err, os.ErrClosed) {
					_ = fh.Close()
					errCh <- fmt.Errorf("worker %d iter %d: file descriptor not closed (stat err=%v)", w, i, err)
					return
				}
			}
		}()
	}
	all.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}
}
