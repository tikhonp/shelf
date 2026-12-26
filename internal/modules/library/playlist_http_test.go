package library

import (
	"context"
	"encoding/base64"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/labstack/echo/v5"
	"github.com/labstack/echo/v5/middleware"
	"github.com/tikhonp/shelf/internal/modules/library/nsp"
	"github.com/tikhonp/shelf/internal/platform/httpx"
	"golang.org/x/sys/unix"
)

const playlistURL = "/api/library/playlists"

type playlistPage struct {
	Files  []playlistFile
	Total  int
	Fields []nsp.Field
}

func playlistRig(t *testing.T) *rig {
	r := newRig(t)
	r.root = mustVal(filepath.EvalSymlinks(r.root))(t)
	r.m.playlists.root, r.m.playlists.folder = r.root, "playlists"
	return r
}
func postPL[T any](r *rig, path string, body any, code int, want ...string) T {
	r.t.Helper()
	rec := r.post(playlistURL+path, body)
	expectHTTP(r.t, rec, code, want...)
	mustTrue(r.t, !strings.Contains(rec.Body.String(), "private scan detail"), path, rec.Body.String())
	return decode[T](r.t, rec)
}
func getPL[T any](r *rig, path string) (v T) { r.t.Helper(); r.getJSON(playlistURL+path, &v); return v }

func TestPlaylistHTTP(t *testing.T) {
	r, calls := playlistRig(t), 0
	r.m.SetScanner(func(context.Context) error {
		calls++
		mustTrue(t, r.m.playlists.mu.TryLock(), "scan under file lock")
		r.m.playlists.mu.Unlock()
		return map[int]error{1: errors.New("private scan detail")}[calls]
	})
	page := getPL[playlistPage](r, "")
	mustTrue(t, page.Total == 0 && len(page.Fields) == len(nsp.Fields), page)
	input := base64.StdEncoding.EncodeToString([]byte(samplePlaylist))
	imported := postPL[playlistFile](r, "/preview", playlistRequest{Original: &input}, 200)
	mustTrue(t, imported.Draft != nil && string(*imported.Original) == samplePlaylist && !exists(t, r, "playlists"), imported)
	draft := imported.Draft
	postPL[playlistFile](r, "/preview", playlistRequest{Original: &input, Draft: draft}, 422)
	postPL[playlistFile](r, "/preview", map[string]any{"original_base64": base64.StdEncoding.EncodeToString(make([]byte, nsp.MaxBytes+1))}, 413)
	previewText := postPL[struct{ Text string }](r, "/preview", playlistRequest{Draft: draft}, 200).Text
	r.write(".shelf-tmp-1234567890abcdef", []byte("discard"))
	create := playlistRequest{Filename: "Folk.nsp", Draft: draft}
	f := postPL[playlistFile](r, "", create, 200)
	mustTrue(t, f.Scan == "queue_failed" && calls == 1 && f.Revision != "" && previewText != "" && string(*f.Original) == previewText && !exists(t, r, ".shelf-tmp-1234567890abcdef"), f)
	postPL[playlistFile](r, "", create, 409)
	mustTrue(t, getPL[playlistFile](r, "/"+f.ID).Revision == f.Revision, "revision")
	update, save := "/"+f.ID+"/save", playlistRequest{Revision: f.Revision, Draft: draft}
	draft.Root.ID = "ui"
	mustTrue(t, postPL[playlistFile](r, update, save, 200).Scan == "unchanged" && calls == 1, "unchanged")
	draft.Comment = new(string)
	postPL[playlistFile](r, update, save, 422)
	draft.Comment, draft.Sort = nil, "rating"
	next := postPL[playlistFile](r, update, save, 200)
	mustTrue(t, next.Scan == "queued" && next.Revision != f.Revision && calls == 2, next)
	postPL[playlistFile](r, update, save, 409)
	r.m.SetScanner(nil)
	mustTrue(t, postPL[playlistFile](r, "", playlistRequest{Filename: "Second.nsp", Draft: draft}, 200).Scan == "unconfigured", "unconfigured")
	page = getPL[playlistPage](r, "?limit=1&offset=1")
	mustTrue(t, page.Total == 2 && len(page.Files) == 1 && page.Files[0].Original == nil && page.Files[0].Draft == nil, page)
	mustTrue(t, getPL[playlistPage](r, "?q=fol").Total == 1, "q=fol")
	mustOK(t, os.Remove(filepath.Join(r.root, "playlists", f.Filename)))
	postPL[playlistFile](r, update, save, 409, "missing")
	expectHTTP(t, r.do(http.MethodGet, playlistURL+"/"+f.ID), 404)
	expectHTTP(t, r.do(http.MethodGet, playlistURL+"/invalid"), 404)
}

func TestPlaylistCanceledPreview(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	for _, tc := range []struct {
		ctx        context.Context
		read, want error
	}{
		{t.Context(), context.Canceled, context.Canceled},
		{t.Context(), context.DeadlineExceeded, context.DeadlineExceeded},
		{ctx, io.ErrUnexpectedEOF, context.Canceled},
	} {
		req := httptest.NewRequestWithContext(tc.ctx, http.MethodPost, playlistURL+"/preview", iotest.ErrReader(tc.read))
		rec := httptest.NewRecorder()
		err := playlistPost(previewPlaylist)(echo.New().NewContext(req, rec))
		mustTrue(t, errors.Is(err, tc.want) && rec.Body.Len() == 0, err, rec.Body.String())
	}
}

func TestPlaylistHTTPRefusals(t *testing.T) {
	r := playlistRig(t)
	for name, raw := range map[string]string{
		"comments.nsp": "// Test\n" + samplePlaylist, "encoding.nsp": "\xff", "invalid.nsp": "{", "empty.nsp": "",
		"large.nsp": strings.Repeat("x", nsp.MaxBytes+1), "Test.nsp": `{"all":[{"is":{"year":2000}}],"limitPercent":50}`,
	} {
		r.write("playlists/"+name, []byte(raw))
		p := getPL[playlistFile](r, "/"+playlistID(name))
		mustTrue(t, p.Status != "" && p.Draft == nil && p.Message != "" && (p.Original != nil) == (len(raw) <= nsp.MaxBytes) && (p.Original == nil || string(*p.Original) == raw), name, p)
	}
	for _, tc := range []struct{ path, body, want string }{
		{"/preview", `{"draft":{},"draft":{}}`, ""}, {"/preview", `{"Draft":{}}`, ""}, {"/preview", `{"draft":{"other":true}}`, ""},
		{"/preview", `{"draft":{"root":{"group":"all","children":[]},"extra":1}}`, ""}, {"/preview", `{"original_base64":"***"}`, ""},
		{"", `{"filename":"x.nsp","draft":{"limit":0.5,"public":false}}`, `"field":"limit"`}, {"", `{"filename":"x.nsp","draft":{"public":"yes"}}`, `"field":"public"`},
		{"", `{"filename":"x.nsp","draft":{"root":{"group":"all"}}}`, `"field":"public"`}, {"", `{"filename":"../x.nsp","draft":{"public":false}}`, `"field":"filename"`},
	} {
		expectHTTP(t, r.raw(http.MethodPost, playlistURL+tc.path, []byte(tc.body)), 422, tc.want)
	}
	expectHTTP(t, r.raw(http.MethodPost, playlistURL, make([]byte, httpx.BodyLimit+1)), 413)
	expectHTTP(t, r.raw(http.MethodPost, playlistURL+"/preview", make([]byte, httpx.BodyLimit+1)), 413)
	e := echo.New()
	e.Use(middleware.BodyLimit(httpx.BodyLimit))
	r.m.Routes(e.Group("/api"))
	for _, body := range []string{`{"original_base64":"` + strings.Repeat("A", httpx.BodyLimit) + `"}`, "{" + strings.Repeat("x", httpx.BodyLimit)} {
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, playlistURL+"/preview", io.NopCloser(strings.NewReader(body))))
		expectHTTP(t, rec, 413)
	}
	d, _ := nsp.Parse([]byte(samplePlaylist))
	postPL[playlistFile](r, "", playlistRequest{Filename: "one.nsp", Revision: "unexpected", Draft: d}, 422, "revision")
	postPL[playlistFile](r, "/"+playlistID("Test.nsp")+"/save", playlistRequest{Draft: d, Revision: getPL[playlistFile](r, "/"+playlistID("Test.nsp")).Revision}, 422, "refused")
	r.write("playlists/one.nsp", []byte(samplePlaylist))
	rev := getPL[playlistFile](r, "/"+playlistID("one.nsp")).Revision
	r.write("playlists/.ndignore", []byte("*.nsp"))
	postPL[playlistFile](r, "/"+playlistID("one.nsp")+"/save", playlistRequest{Draft: d, Revision: rev}, 409, "locked")
	d.Comment = new(strings.Repeat("x", nsp.MaxBytes))
	postPL[playlistFile](r, "", playlistRequest{Filename: "Test.nsp", Draft: d}, 413)
	d.Comment, d.Root.Children[0].Value, d.Root.Children[0].ID = nil, nil, "bad"
	postPL[playlistFile](r, "/preview", playlistRequest{Draft: d}, 422, `"node_id":"bad"`)
}

func TestPlaylistHTTPListing(t *testing.T) {
	r := playlistRig(t)
	for rel, raw := range map[string]string{"a.nsp": `{"name":"Sunset","all":[{"is":{"year":2024}}]}`, ".skip.nsp": "", "file.txt": "", "sub.nsp/nested.nsp": "", "locked.nsp": samplePlaylist} {
		r.write("playlists/"+rel, []byte(raw))
	}
	path := func(name string) string { return filepath.Join(r.root, "playlists", name) }
	mustOK(t, os.Symlink(path("a.nsp"), path("link.nsp")))
	mustOK(t, os.Link(path("locked.nsp"), path("other")))
	mustOK(t, unix.Mkfifo(path("pipe.nsp"), 0600))
	page := getPL[playlistPage](r, "")
	mustTrue(t, page.Total == 2 && len(page.Files) == 2 && page.Files[1].Status == "locked", page)
	page = getPL[playlistPage](r, "?q=SUN")
	mustTrue(t, page.Total == 1 && page.Files[0].Name == "Sunset", page)
	if dir := filepath.Join(r.root, "playlists"); os.Geteuid() != 0 {
		mustOK(t, os.Chmod(dir, 0400))
		t.Cleanup(func() { _ = os.Chmod(dir, 0755) })
		expectHTTP(t, r.do(http.MethodGet, playlistURL), 409, "locked")
	}
	r.m.playlists.folder = ""
	expectHTTP(t, r.do(http.MethodGet, playlistURL), 409, "SHELF_PLAYLIST_DIR")
}
