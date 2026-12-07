package agents

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/tikhonp/shelf/internal/libraryport"
	"github.com/tikhonp/shelf/internal/modules/library"
	"github.com/tikhonp/shelf/internal/platform"
	"github.com/tikhonp/shelf/internal/platform/config"
	"github.com/tikhonp/shelf/internal/platform/db"
	"github.com/tikhonp/shelf/internal/platform/db/dbtest"
	"github.com/tikhonp/shelf/internal/platform/identity"
	"github.com/tikhonp/shelf/internal/platform/module"
)

type testLibrary struct {
	libraryport.Port
	mu          sync.Mutex
	album       libraryport.Album
	values      map[int64]map[string][]string
	states      map[int64]libraryport.ChangeStatus
	warnings    []libraryport.Warning
	history     []libraryport.HistoryChange
	albumsOfErr error
	onPlan      func()
}

func newTestLibrary() *testLibrary {
	return &testLibrary{album: libraryport.Album{AlbumSummary: libraryport.AlbumSummary{ID: 1, Folder: "music/album", Title: "Album", Artist: "Artist"}, Tracks: []libraryport.Track{{ID: 1, Path: "music/album/1.flac", Revision: "r1"}}}, values: map[int64]map[string][]string{1: {"genre": {"Rock"}, "mood": {"Calm"}}}, states: map[int64]libraryport.ChangeStatus{}}
}
func (l *testLibrary) Album(context.Context, int64) (libraryport.Album, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	a := l.album
	a.Tracks = slices.Clone(l.album.Tracks)
	return a, nil
}
func (l *testLibrary) Albums(context.Context, libraryport.AlbumQuery) (libraryport.AlbumPage, error) {
	return libraryport.AlbumPage{Albums: []libraryport.AlbumSummary{l.album.AlbumSummary}, Total: 1}, nil
}
func (*testLibrary) Fields() []libraryport.Field {
	return []libraryport.Field{{Name: "genre", Key: "GENRE"}, {Name: "albumartists", Key: "ALBUMARTISTS", Album: true}}
}
func (l *testLibrary) AlbumsOf(_ context.Context, ps []string) (map[string]int64, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.albumsOfErr != nil {
		return nil, l.albumsOfErr
	}
	out := map[string]int64{}
	for _, p := range ps {
		out[p] = 1
	}
	return out, nil
}
func (l *testLibrary) AlbumTrackPaths(_ context.Context, _ int64) (map[int64]string, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make(map[int64]string, len(l.album.Tracks))
	for _, tr := range l.album.Tracks {
		out[tr.ID] = tr.Path
	}
	return out, nil
}
func (l *testLibrary) AlbumCovers(_ context.Context, ids []int64) (map[int64]string, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := map[int64]string{}
	if l.album.CoverV != "" {
		for _, id := range ids {
			if id == l.album.ID {
				out[id] = l.album.CoverV
			}
		}
	}
	return out, nil
}
func (l *testLibrary) PlanBatch(ctx context.Context, rs []libraryport.PlanRequest) ([]libraryport.Plan, error) {
	out := make([]libraryport.Plan, len(rs))
	for i, r := range rs {
		p, err := l.Plan(ctx, r)
		if err != nil {
			return nil, err
		}
		out[i] = p
	}
	return out, nil
}
func (l *testLibrary) Matches(_ context.Context, rs []libraryport.PlanRequest) ([]bool, error) {
	out := make([]bool, len(rs))
	for i, r := range rs {
		p := l.planNoHook(r)
		out[i] = p.Refusal != nil && p.Refusal.Reason == libraryport.ReasonUnchanged
	}
	return out, nil
}
func (l *testLibrary) Plan(_ context.Context, r libraryport.PlanRequest) (libraryport.Plan, error) {
	p := l.planNoHook(r)
	l.mu.Lock()
	onPlan := l.onPlan
	l.mu.Unlock()
	if onPlan != nil {
		onPlan()
	}
	return p, nil
}
func (l *testLibrary) planNoHook(r libraryport.PlanRequest) libraryport.Plan {
	l.mu.Lock()
	defer l.mu.Unlock()
	p := libraryport.Plan{AlbumID: 1, Preview: emptyPreview()}
	p.Preview.Album = libraryport.PreviewAlbum{ID: 1, Title: "Album", Artist: "Artist", Folder: "music/album"}
	p.Preview.Warnings = slices.Clone(l.warnings)
	if p.Preview.Warnings == nil {
		p.Preview.Warnings = []libraryport.Warning{}
	}
	for _, f := range r.Files {
		pf := libraryport.PreviewFile{TrackID: f.TrackID, Path: fmt.Sprintf("music/album/%d.flac", f.TrackID), Keys: []libraryport.KeyChange{}}
		for _, e := range f.Edits {
			key := e.Field
			if key == "" {
				key = e.Key
			}
			before := l.values[f.TrackID][key]
			if !slices.Equal(before, e.Values) {
				pf.Keys = append(pf.Keys, libraryport.KeyChange{Key: key, Before: before, After: e.Values})
			}
		}
		p.Preview.Files = append(p.Preview.Files, pf)
	}
	// The library refuses a plan the files already hold, and so does this one.
	if r.Cover == nil && !slices.ContainsFunc(p.Preview.Files, func(f libraryport.PreviewFile) bool { return len(f.Keys) > 0 }) {
		return libraryport.Plan{AlbumID: 1, Refusal: &libraryport.Refusal{Error: "nothing to change", Reason: libraryport.ReasonUnchanged}}
	}
	raw := mustJSON(p.Preview)
	h := sha256.Sum256([]byte(raw))
	p.Preview.Digest = hex.EncodeToString(h[:])
	p.Stored = json.RawMessage(mustJSON(r))
	for _, w := range l.warnings {
		if !slices.Contains(r.Confirm, w.Kind) {
			p.Missing = append(p.Missing, w.Kind)
		}
	}
	return p
}
func (l *testLibrary) Enqueue(ctx context.Context, tx *sqlx.Tx, p libraryport.Plan, origin string) (int64, func(), error) {
	a := identity.From(ctx)
	r, e := tx.ExecContext(ctx, `INSERT INTO test_changes(origin,author,payload) VALUES(?,?,?)`, origin, a.Name, string(p.Stored))
	if e != nil {
		return 0, nil, e
	}
	id, e := r.LastInsertId()
	return id, func() {
		l.mu.Lock()
		defer l.mu.Unlock()
		l.states[id] = libraryport.ChangeStatus{ID: id, State: "queued"}
	}, e
}
func (l *testLibrary) ChangesTx(ctx context.Context, _ *sqlx.Tx, ids []int64) (map[int64]libraryport.ChangeStatus, error) {
	return l.Changes(ctx, ids)
}
func (l *testLibrary) Changes(_ context.Context, ids []int64) (map[int64]libraryport.ChangeStatus, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := map[int64]libraryport.ChangeStatus{}
	for _, id := range ids {
		if s, ok := l.states[id]; ok {
			out[id] = s
		}
	}
	return out, nil
}
func (*testLibrary) Pin(context.Context, *sqlx.Tx, string, []string) error { return nil }
func (*testLibrary) Unpin(context.Context, *sqlx.Tx, string) error         { return nil }
func (*testLibrary) History(_ context.Context, after int64, _ int) (libraryport.HistoryPage, error) {
	return libraryport.HistoryPage{Next: after, Changes: []libraryport.HistoryChange{}}, nil
}
func (*testLibrary) Suggestions(context.Context, int64, bool) (json.RawMessage, error) {
	return json.RawMessage(`{"album":{},"tracks":{},"covers":[]}`), nil
}
func (*testLibrary) MaterializeOffer(_ context.Context, _ string) (libraryport.Image, error) {
	return libraryport.Image{ID: strings.Repeat("a", 64), MIME: "image/jpeg", Width: 500, Height: 500, Size: 1234}, nil
}
func (*testLibrary) PutCover(_ context.Context, b []byte) (libraryport.Image, error) {
	return libraryport.Image{ID: strings.Repeat("b", 64), MIME: "image/png", Width: 500, Height: 500, Size: len(b)}, nil
}

type testRig struct {
	handler http.Handler
	m       *Module
	app     *platform.App
	lib     *testLibrary
	token   string
	run     int64
}

func rig(t *testing.T, on bool, ops []string) *testRig {
	return rigWithLibrary(t, on, ops, nil)
}

func rigWithLibrary(t *testing.T, on bool, ops []string, real *library.Module) *testRig {
	return rigWithConfig(t, on, ops, real, config.DefaultAgentLimits())
}

func rigWithConfig(t *testing.T, on bool, ops []string, real *library.Module, limits config.AgentLimits) *testRig {
	t.Helper()
	cfg := &config.Config{DataDir: t.TempDir(), MusicDir: t.TempDir(), AuthProvider: "none", AgentEnabled: on, AgentLimits: limits, TZ: time.UTC}
	m := New()
	lib := newTestLibrary()
	m.SetLibrary(lib)
	ms := []module.Module{m}
	if real != nil {
		if on {
			real.SetHistoryReader(m)
		}
		ms = []module.Module{real, m}
	}
	app, e := platform.Open(cfg, dbtest.Discard, ms...)
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() { _ = app.Close() })
	if e = app.Migrate(context.Background()); e != nil {
		t.Fatal(e)
	}
	if _, e = app.DB.W.Exec(`CREATE TABLE test_changes(id INTEGER PRIMARY KEY,origin TEXT UNIQUE,author TEXT,payload TEXT) STRICT`); e != nil {
		t.Fatal(e)
	}
	_, token, e := m.AddConnection(context.Background(), "Test agent", ops)
	if e != nil {
		t.Fatal(e)
	}
	r := &testRig{m: m, app: app, lib: lib, token: token, handler: app.HTTP()}
	if on {
		res := r.call(t, "POST", "/api/agent/v1/runs", map[string]any{"client": "test"}, true)
		if res.Code != 201 {
			t.Fatal(res.Body.String())
		}
		var b struct {
			Run int64 `json:"run_id"`
		}
		_ = json.Unmarshal(res.Body.Bytes(), &b)
		r.run = b.Run
	}
	return r
}
func (r *testRig) call(t *testing.T, method, path string, body any, agent bool) *httptest.ResponseRecorder {
	t.Helper()
	b := []byte{}
	if body != nil {
		var e error
		b, e = json.Marshal(body)
		if e != nil {
			t.Fatal(e)
		}
	}
	req := httptest.NewRequest(method, path, bytes.NewReader(b))
	req.Header.Set("Content-Type", "application/json")
	if agent {
		req.Header.Set("Authorization", "Bearer "+r.token)
	}
	rec := httptest.NewRecorder()
	r.handler.ServeHTTP(rec, req)
	return rec
}
func want(t *testing.T, r *httptest.ResponseRecorder, code int) {
	t.Helper()
	if r.Code != code {
		t.Fatalf("got %d, want %d: %s", r.Code, code, r.Body.String())
	}
}
func create(t *testing.T, r *testRig) int64 {
	t.Helper()
	res := r.call(t, "POST", "/api/agent/v1/proposals", map[string]any{"run_id": r.run, "album_id": 1, "title": "Specific genre", "reason": "Match the user preference", "base": []BaseTrack{{TrackID: 1, Revision: "r1"}}, "ops": []Op{{ID: "genre", Type: "tag", Field: "genre", Tracks: []OpTrack{{TrackID: 1, Values: []string{"Art Rock"}}}}, {ID: "mood", Type: "tag", Field: "mood", Tracks: []OpTrack{{TrackID: 1, Values: []string{"Happy"}}}}}}, true)
	want(t, res, 201)
	var p struct {
		ID int64 `json:"id"`
	}
	_ = json.Unmarshal(res.Body.Bytes(), &p)
	return p.ID
}
func preview(t *testing.T, r *testRig, id int64, ops []string) libraryport.Preview {
	t.Helper()
	res := r.call(t, "POST", fmt.Sprintf("/api/inbox/proposals/%d/preview", id), map[string]any{"revision": 1, "ops": ops}, false)
	want(t, res, 200)
	var b struct {
		Preview libraryport.Preview `json:"preview"`
	}
	_ = json.Unmarshal(res.Body.Bytes(), &b)
	return b.Preview
}
func count(t *testing.T, r *testRig, table string) int {
	t.Helper()
	var n int
	if e := r.app.DB.R.Get(&n, `SELECT count(*) FROM `+table); e != nil {
		t.Fatal(e)
	}
	return n
}
func TestFeatureOffAndScopedTokens(t *testing.T) {
	r := rig(t, false, nil)
	want(t, r.call(t, "GET", "/api/inbox", nil, false), 404)
	want(t, r.call(t, "POST", "/api/agent/v1/runs", nil, true), 404)
	if e := r.m.RevokeConnection(context.Background(), 1); e != nil {
		t.Fatal(e)
	}
	r.m.enabled = true
	r.handler = r.app.HTTP()
	want(t, r.call(t, "POST", "/api/agent/v1/runs", nil, true), 401)
	s := rig(t, true, nil)
	want(t, s.call(t, "GET", "/api/inbox", nil, true), 401)
	want(t, s.call(t, "POST", "/api/library/albums/1/save", nil, true), 401)
	want(t, s.call(t, "POST", "/api/agent/v1/runs", nil, false), 401)
	want(t, s.call(t, "GET", "/api/agent/v1/../../inbox", nil, false), 400)
	want(t, s.call(t, "POST", "/api/inbox/connections", map[string]any{"name": "No account"}, false), 403)
}
func TestProposalDoesNotWriteAndAcceptanceIsIdempotent(t *testing.T) {
	r := rig(t, true, nil)
	id := create(t, r)
	if count(t, r, "test_changes") != 0 {
		t.Fatal("proposal wrote library")
	}
	p := preview(t, r, id, []string{"genre"})
	b := map[string]any{"revision": 1, "ops": []string{"genre"}, "digest": p.Digest, "confirm": []string{}, "request_id": "request-1"}
	path := fmt.Sprintf("/api/inbox/proposals/%d/accept", id)
	want(t, r.call(t, "POST", path, b, false), 202)
	want(t, r.call(t, "POST", path, b, false), 200)
	if count(t, r, "test_changes") != 1 {
		t.Fatal("repeated acceptance wrote twice")
	}
	b["ops"] = []string{"mood"}
	want(t, r.call(t, "POST", path, b, false), 409)
	var pending int
	_ = r.app.DB.R.Get(&pending, `SELECT pending FROM agents_proposals WHERE id=?`, id)
	if pending != 1 {
		t.Fatal("unselected field was decided")
	}
	want(t, r.call(t, "POST", fmt.Sprintf("/api/inbox/proposals/%d/decline", id), map[string]any{"revision": 1, "remaining": true, "reason": "Keep calm mood"}, false), 201)
	if count(t, r, "test_changes") != 1 {
		t.Fatal("decline wrote library")
	}
}
func TestUnknownAgentPathIsNotFound(t *testing.T) {
	r := rig(t, true, nil)
	res := r.call(t, "GET", "/api/agent/v1/library/albums", nil, true)
	want(t, res, 404)
	var b struct {
		Code string `json:"code"`
	}
	_ = json.Unmarshal(res.Body.Bytes(), &b)
	if b.Code != "not_found" {
		t.Fatalf("code %q: %s", b.Code, res.Body.String())
	}
}
func TestListNamesFieldsWithoutValues(t *testing.T) {
	r := rig(t, true, nil)
	create(t, r)
	res := r.call(t, "GET", "/api/inbox/proposals?state=pending", nil, false)
	want(t, res, 200)
	var b struct {
		Proposals []struct {
			Fields     []map[string]any `json:"fields"`
			Confidence *int             `json:"confidence"`
		} `json:"proposals"`
	}
	_ = json.Unmarshal(res.Body.Bytes(), &b)
	if len(b.Proposals) != 1 || len(b.Proposals[0].Fields) != 2 {
		t.Fatalf("fields: %s", res.Body.String())
	}
	f := b.Proposals[0].Fields[0]
	if f["id"] != "genre" || f["field"] != "genre" || f["tracks"] != nil {
		t.Fatalf("field entry %v", f)
	}
}
func TestChangedPreviewAndConfirm(t *testing.T) {
	r := rig(t, true, nil)
	id := create(t, r)
	p := preview(t, r, id, []string{"genre"})
	r.lib.values[1]["genre"] = []string{"Pop"}
	path := fmt.Sprintf("/api/inbox/proposals/%d/accept", id)
	b := map[string]any{"revision": 1, "ops": []string{"genre"}, "digest": p.Digest, "request_id": "changed"}
	want(t, r.call(t, "POST", path, b, false), 409)
	if count(t, r, "test_changes") != 0 {
		t.Fatal("changed diff was applied")
	}
	r.lib.warnings = []libraryport.Warning{{Kind: "split", Message: "Splits the album"}}
	p = preview(t, r, id, []string{"genre"})
	b["digest"] = p.Digest
	want(t, r.call(t, "POST", path, b, false), 409)
	b["confirm"] = []string{"split"}
	want(t, r.call(t, "POST", path, b, false), 202)
}
func TestMemoryCommitAtomicVersionsAndCorrections(t *testing.T) {
	r := rig(t, true, nil)
	base := map[string]any{"run_id": r.run, "writes": []map[string]any{{"key": "genres", "expected_version": 0, "layer": "preference", "title": "Specific genres", "body": "Prefer art rock"}}, "learning": map[string]any{"expected_version": 0, "events_cursor": 0, "history_cursor": 0, "checkpoint": map[string]any{}}}
	want(t, r.call(t, "POST", "/api/agent/v1/memory/commit", base, true), 200)
	base["writes"] = []map[string]any{{"key": "context", "expected_version": 0, "layer": "context", "title": "Work", "body": "One album left"}}
	want(t, r.call(t, "POST", "/api/agent/v1/memory/commit", base, true), 409)
	if count(t, r, "agents_memory") != 1 {
		t.Fatal("stale learning committed memory")
	}
	want(t, r.call(t, "PUT", "/api/inbox/memory/1", map[string]any{"expected_version": 1, "body": "Preserve existing genres"}, false), 200)
	want(t, r.call(t, "DELETE", "/api/inbox/memory/1?expected_version=1", nil, false), 409)
	want(t, r.call(t, "DELETE", "/api/inbox/memory/1?expected_version=2", nil, false), 200)
	base["learning"] = nil
	base["writes"] = []map[string]any{{"key": "genres", "expected_version": 3, "layer": "preference", "title": "Restore", "body": "Old preference"}}
	want(t, r.call(t, "POST", "/api/agent/v1/memory/commit", base, true), 409)
	want(t, r.call(t, "GET", "/api/inbox/memory/export", nil, false), 200)
}
func TestUserRulesAndOperationScope(t *testing.T) {
	r := rig(t, true, []string{OpMemoryWrite})
	want(t, r.call(t, "GET", "/api/agent/v1/albums", nil, true), 403)
	want(t, r.call(t, "POST", "/api/inbox/memory", map[string]any{"key": "dates", "layer": "rule", "title": "Dates", "body": "Keep original dates"}, false), 200)
	b := map[string]any{"run_id": r.run, "writes": []map[string]any{{"key": "dates", "expected_version": 1, "layer": "rule", "title": "Dates", "body": "Replace dates"}}}
	want(t, r.call(t, "POST", "/api/agent/v1/memory/commit", b, true), 409)
}
func TestOutcomeFeedbackSurvivesRestartAndTracksUndo(t *testing.T) {
	r := rig(t, true, nil)
	id := create(t, r)
	p := preview(t, r, id, []string{"genre"})
	want(t, r.call(t, "POST", fmt.Sprintf("/api/inbox/proposals/%d/accept", id), map[string]any{"revision": 1, "ops": []string{"genre"}, "digest": p.Digest, "request_id": "outcome"}, false), 202)
	r.lib.states[1] = libraryport.ChangeStatus{ID: 1, State: "done", Files: 1, Written: 1}
	if e := r.m.reconcile(context.Background()); e != nil {
		t.Fatal(e)
	}
	n := count(t, r, "agents_events")
	if e := r.m.reconcile(context.Background()); e != nil {
		t.Fatal(e)
	}
	if count(t, r, "agents_events") != n {
		t.Fatal("duplicate outcome events")
	}
	r.lib.states[1] = libraryport.ChangeStatus{ID: 1, State: "done", Files: 1, Written: 1, Undone: true}
	if e := r.m.reconcile(context.Background()); e != nil {
		t.Fatal(e)
	}
	if count(t, r, "agents_events") != n+1 {
		t.Fatal("undo outcome missing")
	}
	want(t, r.call(t, "GET", "/api/agent/v1/events?after=0", nil, true), 200)
}
func TestConcurrentAcceptAndTransactionRollback(t *testing.T) {
	r := rig(t, true, nil)
	id := create(t, r)
	p := preview(t, r, id, []string{"genre"})
	path := fmt.Sprintf("/api/inbox/proposals/%d/accept", id)
	var wg sync.WaitGroup
	codes := make(chan int, 2)
	for _, request := range []string{"reviewer-1", "reviewer-2"} {
		wg.Go(func() {
			res := r.call(t, "POST", path, map[string]any{"revision": 1, "ops": []string{"genre"}, "digest": p.Digest, "request_id": request}, false)
			codes <- res.Code
		})
	}
	wg.Wait()
	close(codes)
	seen := map[int]int{}
	for c := range codes {
		seen[c]++
	}
	if seen[202] != 1 || seen[409] != 1 || count(t, r, "test_changes") != 1 {
		t.Fatalf("concurrent results %v", seen)
	}
	// A library insert failure must roll back the decision and acceptance.
	id2 := createDifferent(t, r)
	p2 := preview(t, r, id2, []string{"other"})
	if _, e := r.app.DB.W.Exec(`CREATE TRIGGER fail_writes BEFORE INSERT ON test_changes BEGIN SELECT RAISE(ABORT,'disk error'); END`); e != nil {
		t.Fatal(e)
	}
	want(t, r.call(t, "POST", fmt.Sprintf("/api/inbox/proposals/%d/accept", id2), map[string]any{"revision": 1, "ops": []string{"other"}, "digest": p2.Digest, "request_id": "rollback"}, false), 500)
	var decision string
	_ = r.app.DB.R.Get(&decision, `SELECT decision FROM agents_ops WHERE proposal_id=?`, id2)
	if decision != "pending" || count(t, r, "agents_acceptances") != 1 {
		t.Fatal("failed transaction left an accepted operation")
	}
}
func createDifferent(t *testing.T, r *testRig) int64 {
	t.Helper()
	res := r.call(t, "POST", "/api/agent/v1/proposals", map[string]any{"run_id": r.run, "album_id": 1, "title": "Other", "reason": "Test", "base": []BaseTrack{{TrackID: 1, Revision: "r1"}}, "ops": []Op{{ID: "other", Type: "tag", Field: "genre", Tracks: []OpTrack{{TrackID: 1, Values: []string{"Jazz"}}}}}}, true)
	want(t, res, 201)
	var p struct {
		ID int64 `json:"id"`
	}
	_ = json.Unmarshal(res.Body.Bytes(), &p)
	return p.ID
}

type missingAccounts struct{}

func (missingAccounts) AuthenticationEnabled() bool                 { return true }
func (missingAccounts) Exists(context.Context, int64) (bool, error) { return false, nil }
func TestDeletedCreatorAndBudgets(t *testing.T) {
	r := rig(t, true, nil)
	ctx := identity.With(context.Background(), identity.Account(99, "Deleted"))
	_, token, e := r.m.AddConnection(ctx, "Deleted creator", nil)
	if e != nil {
		t.Fatal(e)
	}
	r.m.accounts = missingAccounts{}
	r.token = token
	want(t, r.call(t, "POST", "/api/agent/v1/runs", nil, true), 401)
	var reason string
	_ = r.app.DB.R.Get(&reason, `SELECT revoke_reason FROM agents_connections WHERE name='Deleted creator'`)
	if reason != "account_deleted" {
		t.Fatal("connection not revoked after account deletion")
	}
	if e = r.app.DB.Write(ctx, func(tx *sqlx.Tx) error {
		return r.m.spend(ctx, tx, 1, "proposal", r.m.dailyBudgets()["proposal"])
	}); e != nil {
		t.Fatal(e)
	}
	if e = r.m.spendNow(ctx, 1, "proposal", 1); e == nil {
		t.Fatal("daily proposal budget not enforced")
	}
}
func TestRevisionRaceAndDependencies(t *testing.T) {
	r := rig(t, true, nil)
	id := create(t, r)
	path := fmt.Sprintf("/api/inbox/proposals/%d/revisions", id)
	body := map[string]any{"parent_revision": 1, "ops": []map[string]any{{"id": "genre", "tracks": []OpTrack{{TrackID: 1, Values: []string{"Jazz"}}}}}}
	want(t, r.call(t, "POST", path, body, false), 200)
	want(t, r.call(t, "POST", path, body, false), 409)
	ops := []Op{{ID: "a", Type: "tag", Field: "genre", Tracks: []OpTrack{{TrackID: 1, Values: []string{"A"}}}, Requires: []string{"b"}}, {ID: "b", Type: "tag", Field: "mood", Tracks: []OpTrack{{TrackID: 1, Values: []string{"B"}}}}}
	if _, _, _, e := selectedOps(revisionRow{Ops: mustJSON(ops)}, map[string]opRow{"a": {Decision: "pending"}, "b": {Decision: "pending"}}, []string{"a"}, nil, nil, nil); e == nil {
		t.Fatal("missing required op accepted")
	}
	ops[1].Requires = []string{"a"}
	if e := checkRequires(ops); e == nil {
		t.Fatal("cyclic dependencies accepted")
	}
}
func TestStaleBaseDuplicateAndStableTarget(t *testing.T) {
	r := rig(t, true, nil)
	id := create(t, r)
	want(t, r.call(t, "POST", "/api/agent/v1/proposals", map[string]any{"run_id": r.run, "album_id": 1, "title": "Duplicate", "reason": "Repeat", "base": []BaseTrack{{TrackID: 1, Revision: "r1"}}, "ops": []Op{{ID: "genre", Type: "tag", Field: "genre", Tracks: []OpTrack{{TrackID: 1, Values: []string{"Art Rock"}}}}}}, true), 409)
	r.lib.album.Tracks[0].Path = "music/other/1.flac"
	want(t, r.call(t, "POST", fmt.Sprintf("/api/inbox/proposals/%d/preview", id), map[string]any{"revision": 1, "ops": []string{"genre"}}, false), 409)
}

func TestContextDeletionAndRetentionRespectOutstandingFeedback(t *testing.T) {
	r := rig(t, true, nil)
	want(t, r.call(t, "POST", "/api/agent/v1/memory/commit", map[string]any{"run_id": r.run, "writes": []map[string]any{{"op": "put", "key": "work", "expected_version": 0, "layer": "context", "title": "Working notes", "body": "Finish this album"}}}, true), 200)
	want(t, r.call(t, "DELETE", "/api/inbox/memory/1?expected_version=1", nil, false), 200)
	if count(t, r, "agents_memory") != 0 {
		t.Fatal("deleted context stayed in memory")
	}
	id := create(t, r)
	if _, e := r.app.DB.W.Exec(`UPDATE agents_proposals SET updated_at='2000-01-01T00:00:00.000Z' WHERE id=?`, id); e != nil {
		t.Fatal(e)
	}
	if e := r.m.retain(context.Background()); e != nil {
		t.Fatal(e)
	}
	if count(t, r, "agents_proposals") != 1 {
		t.Fatal("pending proposal was trimmed")
	}
	want(t, r.call(t, "POST", fmt.Sprintf("/api/inbox/proposals/%d/decline", id), map[string]any{"revision": 1, "remaining": true}, false), 201)
	if _, e := r.app.DB.W.Exec(`UPDATE agents_proposals SET updated_at='2000-01-01T00:00:00.000Z' WHERE id=?`, id); e != nil {
		t.Fatal(e)
	}
	if e := r.m.retain(context.Background()); e != nil {
		t.Fatal(e)
	}
	if count(t, r, "agents_proposals") != 1 {
		t.Fatal("unlearned feedback was trimmed")
	}
	if _, e := r.app.DB.W.Exec(`UPDATE agents_learning SET events_cursor=(SELECT max(id) FROM agents_events)`); e != nil {
		t.Fatal(e)
	}
	if e := r.m.retain(context.Background()); e != nil {
		t.Fatal(e)
	}
	if count(t, r, "agents_proposals") != 0 {
		t.Fatal("old reviewed and processed proposal was not trimmed")
	}
}

func (l *testLibrary) SaveHistory(_ context.Context, after int64, _ int) (libraryport.HistoryPage, error) {
	page := libraryport.HistoryPage{Next: after}
	for _, c := range l.history {
		if c.ID > after {
			page.Changes = append(page.Changes, c)
			page.Next = c.ID
		}
	}
	return page, nil
}

type signedIn struct{}

func (signedIn) AuthenticationEnabled() bool                 { return true }
func (signedIn) Exists(context.Context, int64) (bool, error) { return true, nil }

// A connection whose agent lost its token gets a new one and keeps its
// proposals; the old token stops working.
func TestNewSecretReplacesTheToken(t *testing.T) {
	r := rig(t, true, nil)
	id := create(t, r)
	path := "/api/inbox/connections/1/secret"
	want(t, r.call(t, "POST", path, nil, false), 403)
	r.m.accounts = signedIn{}
	old := r.token
	res := r.call(t, "POST", path, nil, false)
	want(t, res, 200)
	var b struct {
		Connection Connection `json:"connection"`
		Token      string     `json:"token"`
		Prompt     string     `json:"prompt"`
	}
	if e := json.Unmarshal(res.Body.Bytes(), &b); e != nil {
		t.Fatal(e)
	}
	if b.Token == old || !tokenPattern.MatchString(b.Token) || !strings.Contains(b.Prompt, b.Token) || b.Connection.ID != 1 {
		t.Fatalf("new secret: %+v", b)
	}
	want(t, r.call(t, "POST", "/api/agent/v1/runs", nil, true), 401)
	r.token = b.Token
	want(t, r.call(t, "POST", "/api/agent/v1/runs", map[string]any{"client": "test"}, true), 201)
	want(t, r.call(t, "GET", fmt.Sprintf("/api/agent/v1/proposals/%d", id), nil, true), 200)
	want(t, r.call(t, "POST", "/api/inbox/connections/99/secret", nil, false), 404)
	if e := r.m.RevokeConnection(context.Background(), 1); e != nil {
		t.Fatal(e)
	}
	want(t, r.call(t, "POST", path, nil, false), 409)
}

func TestConnectionListFacts(t *testing.T) {
	r := rig(t, true, nil)
	ctx := context.Background()
	other, _, err := r.m.AddConnection(ctx, "Other", nil)
	if err != nil {
		t.Fatal(err)
	}
	list := func() []Connection {
		t.Helper()
		res := r.call(t, "GET", "/api/inbox/connections", nil, false)
		want(t, res, 200)
		var rows []Connection
		if err := json.Unmarshal(res.Body.Bytes(), &rows); err != nil {
			t.Fatal(err)
		}
		return rows
	}
	rows := list()
	if rows[1].LastRunAt != nil || rows[1].RevokedBy != "" || rows[1].Proposals != 0 || rows[1].Rules != 0 {
		t.Fatalf("empty connection: %+v", rows[1])
	}
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := r.app.DB.W.Exec(query, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO agents_runs(connection_id,started_at,last_seen_at) VALUES(?,?,?),(?,?,?)`, other.ID, "2026-01-01T00:00:00.000Z", "2026-01-01T00:00:00.000Z", other.ID, "2026-02-01T00:00:00.123Z", "2026-02-01T00:00:00.123Z")
	for i, pending := range []int{2, 1, 0, 3} {
		var withdrawn any
		if i == 3 {
			withdrawn = "2026-01-01T00:00:00.000Z"
		}
		exec(`INSERT INTO agents_proposals(connection_id,run_id,album_id,folder,title,artist,head,pending,withdrawn_at,created_at,updated_at) VALUES(?, ?, 1, '', '', '', 1, ?, ?, '', '')`, other.ID, r.run, pending, withdrawn)
	}
	for i, state := range []struct {
		layer, status string
		conn          any
	}{
		{"rule", "active", other.ID}, {"rule", "active", other.ID}, {"rule", "proposed", other.ID}, {"rule", "deleted", other.ID}, {"context", "active", other.ID}, {"preference", "active", other.ID}, {"rule", "active", int64(1)}, {"rule", "active", nil},
	} {
		exec(`INSERT INTO agents_memory(key,layer,status,title,body,version,author_kind,author_id,author,connection_id,created_at,updated_at) VALUES(?,?,?,'','',1,'user','','',?,'','')`, fmt.Sprintf("rule-%d", i), state.layer, state.status, state.conn)
	}
	user := identity.With(ctx, identity.Account(42, "Alice"))
	if err := r.m.RevokeConnection(user, other.ID); err != nil {
		t.Fatal(err)
	}
	if err := r.m.RevokeConnection(ctx, 1); err != nil {
		t.Fatal(err)
	}
	rows = list()
	c := rows[1]
	if c.LastRunAt == nil || *c.LastRunAt != "2026-02-01T00:00:00.123Z" || c.Proposals != 2 || c.Rules != 2 || c.RevokedBy != "Alice" {
		t.Fatalf("connection facts: %+v", c)
	}
	if rows[0].RevokedBy != "CLI" || rows[0].Proposals != 0 || rows[0].Rules != 1 {
		t.Fatalf("CLI connection: %+v", rows[0])
	}
	var authorID string
	if err := r.app.DB.R.Get(&authorID, `SELECT revoked_by FROM agents_connections WHERE id=?`, other.ID); err != nil {
		t.Fatal(err)
	}
	if authorID != "user:42" {
		t.Fatalf("revoked_by ID = %q", authorID)
	}
}

// An agent whose one call fails has to learn from the 401 what was wrong
// with that call's header, and the answer must not echo the token.
func TestAgentAuthSaysWhatIsWrongWithTheHeader(t *testing.T) {
	r := rig(t, true, nil)
	short := "shelf_agent_" + strings.Repeat("a", 42)
	for _, c := range []struct{ header, want string }{
		{"", "no Authorization header"},
		{"Basic " + r.token, "Bearer scheme"},
		{"Bearer", "no token after Bearer"},
		{"Bearer " + r.token + " " + r.token, "more than one value"},
		{"Bearer " + short, "55 characters in all, shelf_agent_ included, and this one has 54"},
		{"Bearer " + r.token[:53], "and this one has 53"},
		{"Bearer " + r.token[len("shelf_agent_"):], "does not start with shelf_agent_"},
		{"Bearer " + short + "!", "a character other than"},
	} {
		req := httptest.NewRequest("POST", "/api/agent/v1/memory/commit", strings.NewReader(`{}`))
		req.Header.Set("Content-Type", "application/json")
		if c.header != "" {
			req.Header.Set("Authorization", c.header)
		}
		rec := httptest.NewRecorder()
		r.handler.ServeHTTP(rec, req)
		want(t, rec, 401)
		if body := rec.Body.String(); !strings.Contains(body, c.want) || strings.Contains(body, "shelf_agent_a") || strings.Contains(body, r.token) {
			t.Errorf("%q: %s", c.header, body)
		}
	}
	for _, h := range []string{"bearer " + r.token, "  Bearer   " + r.token + "\t"} {
		req := httptest.NewRequest("GET", "/api/agent/v1/memory", nil)
		req.Header.Set("Authorization", h)
		rec := httptest.NewRecorder()
		r.handler.ServeHTTP(rec, req)
		want(t, rec, 200)
	}
}

// An op whose values the files already hold changes nothing. Shelf refuses
// it from an agent, and the Inbox marks it unchanged, not stale.
func TestOpsTheFilesAlreadyHold(t *testing.T) {
	r := rig(t, true, nil)
	base := []BaseTrack{{TrackID: 1, Revision: "r1"}}
	genre := func(v string) Op {
		return Op{ID: "genre", Type: "tag", Field: "genre", Tracks: []OpTrack{{TrackID: 1, Values: []string{v}}}}
	}
	mood := Op{ID: "mood", Type: "tag", Field: "mood", Tracks: []OpTrack{{TrackID: 1, Values: []string{"Happy"}}}}
	body := func(ops ...Op) map[string]any {
		return map[string]any{"run_id": r.run, "album_id": 1, "title": "Genre", "reason": "Because", "base": base, "ops": ops}
	}
	code := func(res *httptest.ResponseRecorder) (string, []string) {
		var b struct {
			Code string   `json:"code"`
			Ops  []string `json:"ops"`
		}
		_ = json.Unmarshal(res.Body.Bytes(), &b)
		return b.Code, b.Ops
	}
	for name, ops := range map[string][]Op{"one of two": {genre("Rock"), mood}, "all": {genre("Rock")}} {
		res := r.call(t, "POST", "/api/agent/v1/proposals", body(ops...), true)
		want(t, res, 422)
		if c, ids := code(res); c != "unchanged" || !slices.Equal(ids, []string{"genre"}) {
			t.Fatalf("%s: %s", name, res.Body.String())
		}
	}

	res := r.call(t, "POST", "/api/agent/v1/proposals", body(genre("Jazz"), mood), true)
	want(t, res, 201)
	var p struct {
		ID int64 `json:"id"`
	}
	_ = json.Unmarshal(res.Body.Bytes(), &p)
	revise := func(ops ...Op) *httptest.ResponseRecorder {
		return r.call(t, "POST", fmt.Sprintf("/api/agent/v1/proposals/%d/revisions", p.ID), map[string]any{"run_id": r.run, "parent_revision": 1, "title": "Genre", "reason": "Because", "base": base, "ops": ops}, true)
	}
	res = revise(genre("Rock"), mood)
	want(t, res, 422)
	if c, ids := code(res); c != "unchanged" || !slices.Equal(ids, []string{"genre"}) {
		t.Fatal(res.Body.String())
	}

	// Someone writes Jazz after the proposal, so the files hold genre and not mood.
	r.lib.mu.Lock()
	r.lib.values[1]["genre"] = []string{"Jazz"}
	r.lib.mu.Unlock()
	res = r.call(t, "GET", fmt.Sprintf("/api/inbox/proposals/%d", p.ID), nil, false)
	want(t, res, 200)
	var d struct {
		Live struct {
			Stale     map[string]bool `json:"op_stale"`
			Unchanged map[string]bool `json:"op_unchanged"`
		} `json:"live"`
	}
	_ = json.Unmarshal(res.Body.Bytes(), &d)
	if !d.Live.Unchanged["genre"] || d.Live.Stale["genre"] || d.Live.Unchanged["mood"] || d.Live.Stale["mood"] {
		t.Fatalf("live %+v", d.Live)
	}
	// The Inbox keeps a held op on, so Accept decides it with the ops that write.
	pv := preview(t, r, p.ID, []string{"genre", "mood"})
	accept := map[string]any{"revision": 1, "ops": []string{"genre", "mood"}, "digest": pv.Digest, "confirm": []string{}, "request_id": "held-1"}
	want(t, r.call(t, "POST", fmt.Sprintf("/api/inbox/proposals/%d/accept", p.ID), accept, false), 202)
	var pending int
	_ = r.app.DB.R.Get(&pending, `SELECT pending FROM agents_proposals WHERE id=?`, p.ID)
	if pending != 0 {
		t.Fatalf("%d fields still pending", pending)
	}
}

// An agent may keep an op the files came to hold since it proposed it.
func TestRevisionKeepsAnOpTheFilesCameToHold(t *testing.T) {
	r := rig(t, true, nil)
	id := create(t, r)
	r.lib.mu.Lock()
	r.lib.values[1]["genre"] = []string{"Art Rock"}
	r.lib.mu.Unlock()
	ops := []Op{{ID: "genre", Type: "tag", Field: "genre", Tracks: []OpTrack{{TrackID: 1, Values: []string{"Art Rock"}}}}, {ID: "mood", Type: "tag", Field: "mood", Tracks: []OpTrack{{TrackID: 1, Values: []string{"Sad"}}}}}
	res := r.call(t, "POST", fmt.Sprintf("/api/agent/v1/proposals/%d/revisions", id), map[string]any{"run_id": r.run, "parent_revision": 1, "title": "Specific genre", "reason": "Match the user preference", "base": []BaseTrack{{TrackID: 1, Revision: "r1"}}, "ops": ops}, true)
	if res.Code != 200 && res.Code != 201 {
		t.Fatal(res.Body.String())
	}
}

func TestCheckOpsLimits(t *testing.T) {
	tracks := map[int64]libraryport.Track{}
	for id := int64(1); id <= 40; id++ {
		tracks[id] = libraryport.Track{ID: id, Path: fmt.Sprintf("a/%02d.flac", id), Revision: "r1"}
	}
	makeOps := func(n int) []Op {
		ops := make([]Op, n)
		for i := range n {
			ops[i] = Op{ID: fmt.Sprintf("op-%d", i), Type: "tag", TagKey: fmt.Sprintf("K%d", i), Tracks: []OpTrack{{TrackID: 1, Values: []string{"v"}}}}
		}
		return ops
	}
	if err := checkOps(makeOps(maxOps), tracks); err != nil {
		t.Fatalf("at maxOps (%d): %v", maxOps, err)
	}
	if err := checkOps(makeOps(maxOps+1), tracks); err == nil {
		t.Fatalf("over maxOps (%d) should fail", maxOps+1)
	}

	// Build ops totalling exactly maxEdits (50 ops * 40 tracks = 2000) and maxEdits+1.
	allTracks := make([]OpTrack, 0, len(tracks))
	for id := int64(1); id <= int64(len(tracks)); id++ {
		allTracks = append(allTracks, OpTrack{TrackID: id, Values: []string{"v"}})
	}
	perOp := len(allTracks)
	ops := make([]Op, maxEdits/perOp)
	for i := range ops {
		ops[i] = Op{ID: fmt.Sprintf("e-%d", i), Type: "tag", TagKey: fmt.Sprintf("E%d", i), Tracks: allTracks}
	}
	if err := checkOps(ops, tracks); err != nil {
		t.Fatalf("at maxEdits (%d): %v", maxEdits, err)
	}
	ops = append(ops, Op{ID: "extra", Type: "tag", TagKey: "EXTRA", Tracks: []OpTrack{{TrackID: 1, Values: []string{"v"}}}})
	if err := checkOps(ops, tracks); err == nil {
		t.Fatalf("over maxEdits (%d) should fail", maxEdits+1)
	}

	val := func(field string, n int) Op {
		return Op{ID: "v", Type: "tag", Field: field, Tracks: []OpTrack{{TrackID: 1, Values: []string{strings.Repeat("a", n)}}}}
	}
	if err := checkOps([]Op{val("comment", maxValueLen)}, tracks); err != nil {
		t.Fatalf("at maxValueLen: %v", err)
	}
	if err := checkOps([]Op{val("comment", maxValueLen+1)}, tracks); err == nil {
		t.Fatalf("over maxValueLen should fail")
	}
	if err := checkOps([]Op{val("lyrics", maxLyricsLen)}, tracks); err != nil {
		t.Fatalf("at maxLyricsLen: %v", err)
	}
	if err := checkOps([]Op{val("lyrics", maxLyricsLen+1)}, tracks); err == nil {
		t.Fatalf("over maxLyricsLen should fail")
	}
}

func TestConfiguredAgentLimits(t *testing.T) {
	limits := config.AgentLimits{
		DailyProposals: 2,
		DailyLookups:   2,
		MaxPending:     1,
		RateLimit:      100,
	}
	r := rigWithConfig(t, true, nil, nil, limits)
	fixed := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	r.m.Now = func() time.Time { return fixed }

	// Legacy usage rows from removed budget kinds are ignored in POST /runs usage.
	if _, err := r.app.DB.W.Exec(`INSERT INTO agents_usage (connection_id, day, kind, n) VALUES (1, ?, 'comment', 3), (1, ?, 'revision', 4)`, day(fixed), day(fixed)); err != nil {
		t.Fatal(err)
	}

	// POST /runs reports fixed per-proposal limits and the 4 active daily budgets.
	res := r.call(t, "POST", "/api/agent/v1/runs", map[string]any{"client": "tester"}, true)
	want(t, res, 201)
	var runResp struct {
		Limits struct {
			OpsPerProposal   int              `json:"ops_per_proposal"`
			EditsPerProposal int              `json:"edits_per_proposal"`
			PendingProposals int64            `json:"pending_proposals"`
			Daily            map[string]int64 `json:"daily"`
		} `json:"limits"`
		Usage map[string]int64 `json:"usage"`
	}
	if err := json.Unmarshal(res.Body.Bytes(), &runResp); err != nil {
		t.Fatal(err)
	}
	if runResp.Limits.OpsPerProposal != maxOps || runResp.Limits.EditsPerProposal != maxEdits || runResp.Limits.PendingProposals != 1 {
		t.Fatalf("unexpected run limits: %+v", runResp.Limits)
	}
	if len(runResp.Limits.Daily) != 4 || runResp.Limits.Daily["proposal"] != 2 || runResp.Limits.Daily["lookup"] != 2 || runResp.Limits.Daily["upload_bytes"] != dailyUploadBytes || runResp.Limits.Daily["run"] != dailyRuns {
		t.Fatalf("unexpected daily limits: %+v", runResp.Limits.Daily)
	}
	if len(runResp.Usage) != 4 || runResp.Usage["proposal"] != 0 || runResp.Usage["lookup"] != 0 || runResp.Usage["upload_bytes"] != 0 || runResp.Usage["run"] != 1 {
		t.Fatalf("unexpected usage: %+v", runResp.Usage)
	}

	// DailyLookups=2 covers external suggestions and cover offer fetches; local suggestions do not spend it.
	want(t, r.call(t, "GET", "/api/agent/v1/albums/1/suggestions?external=false", nil, true), 200)
	want(t, r.call(t, "GET", "/api/agent/v1/albums/1/suggestions?external=true", nil, true), 200)
	want(t, r.call(t, "POST", "/api/agent/v1/covers/offers/offer-1", nil, true), 201)
	lookupOver := r.call(t, "GET", "/api/agent/v1/albums/1/suggestions?external=true", nil, true)
	want(t, lookupOver, 429)
	if !strings.Contains(lookupOver.Body.String(), "daily lookup budget of 2") {
		t.Fatalf("unexpected lookup budget error: %s", lookupOver.Body.String())
	}
	want(t, r.call(t, "POST", "/api/agent/v1/covers/offers/offer-2", nil, true), 429)
	want(t, r.call(t, "GET", "/api/agent/v1/albums/1/suggestions?external=false", nil, true), 200)

	// Memory commits are bounded by shared memory storage, not a daily budget counter.
	want(t, r.call(t, "POST", "/api/agent/v1/memory/commit", map[string]any{"run_id": r.run, "writes": []map[string]any{{"op": "put", "key": "k1", "expected_version": 0, "layer": "context", "title": "t", "body": "b"}}}, true), 200)
	want(t, r.call(t, "POST", "/api/agent/v1/memory/commit", map[string]any{"run_id": r.run, "writes": []map[string]any{{"op": "put", "key": "k2", "expected_version": 0, "layer": "context", "title": "t", "body": "b"}}}, true), 200)

	// Cover uploads enforce the fixed 500 MiB daily upload_bytes safety cap.
	if _, err := r.app.DB.W.Exec(`INSERT INTO agents_usage (connection_id, day, kind, n) VALUES (1, ?, 'upload_bytes', ?)`, day(r.m.Now()), dailyUploadBytes-10); err != nil {
		t.Fatal(err)
	}
	want(t, r.call(t, "POST", "/api/agent/v1/covers", "12345678", true), 201) // JSON `"12345678"` is 10 bytes.
	uploadOver := r.call(t, "POST", "/api/agent/v1/covers", "x", true)
	want(t, uploadOver, 429)
	if !strings.Contains(uploadOver.Body.String(), "daily upload_bytes budget") {
		t.Fatalf("unexpected upload_bytes error: %s", uploadOver.Body.String())
	}

	// Create 1 proposal; 2nd is refused by MaxPending=1 (for both same and second connection).
	base := []BaseTrack{{TrackID: 1, Revision: "r1"}}
	op := []Op{{ID: "g", Type: "tag", Field: "genre", Tracks: []OpTrack{{TrackID: 1, Values: []string{"Art Rock"}}}}}
	op2 := []Op{{ID: "m", Type: "tag", TagKey: "MOOD", Tracks: []OpTrack{{TrackID: 1, Values: []string{"Calm"}}}}}
	created := r.call(t, "POST", "/api/agent/v1/proposals", map[string]any{"run_id": r.run, "album_id": 1, "title": "ok", "reason": "ok", "base": base, "ops": op}, true)
	want(t, created, 201)
	var prop struct {
		ID int64 `json:"id"`
	}
	_ = json.Unmarshal(created.Body.Bytes(), &prop)
	sameConnOver := r.call(t, "POST", "/api/agent/v1/proposals", map[string]any{"run_id": r.run, "album_id": 1, "title": "ok2", "reason": "ok2", "base": base, "ops": op2}, true)
	want(t, sameConnOver, 429)
	if !strings.Contains(sameConnOver.Body.String(), "the inbox has 1 pending proposals") {
		t.Fatalf("unexpected pending error: %s", sameConnOver.Body.String())
	}

	_, token2, err := r.m.AddConnection(context.Background(), "Second agent", nil)
	if err != nil {
		t.Fatal(err)
	}
	firstToken := r.token
	r.token = token2
	run2Res := r.call(t, "POST", "/api/agent/v1/runs", map[string]any{"client": "second"}, true)
	want(t, run2Res, 201)
	var run2 struct {
		Run int64 `json:"run_id"`
	}
	_ = json.Unmarshal(run2Res.Body.Bytes(), &run2)
	want(t, r.call(t, "POST", "/api/agent/v1/proposals", map[string]any{"run_id": run2.Run, "album_id": 1, "title": "second", "reason": "second", "base": base, "ops": op2}, true), 429)
	r.token = firstToken

	// Agent revisions and comments enforce per-proposal fixed caps without counting or blocking reviewers.
	for rev := 2; rev < maxAgentRevisions; rev++ {
		if _, err := r.app.DB.W.Exec(`INSERT INTO agents_revisions (proposal_id, revision, author_kind, connection_id, run_id, author_id, author, title, reason, base, ops, preview, op_digests, created_at)
			SELECT proposal_id, ?, author_kind, connection_id, run_id, author_id, author, title, reason, base, ops, preview, op_digests, created_at FROM agents_revisions WHERE proposal_id = ? AND revision = 1`, rev, prop.ID); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := r.app.DB.W.Exec(`UPDATE agents_proposals SET head = ? WHERE id = ?`, maxAgentRevisions-1, prop.ID); err != nil {
		t.Fatal(err)
	}
	// A reviewer edit before the 50th agent revision does not consume the agent's revision allowance.
	want(t, r.call(t, "POST", fmt.Sprintf("/api/inbox/proposals/%d/revisions", prop.ID), map[string]any{
		"parent_revision": maxAgentRevisions - 1, "ops": []map[string]any{{"id": "g", "tracks": []OpTrack{{TrackID: 1, Values: []string{"Blues"}}}}},
	}, false), 200)
	want(t, r.call(t, "POST", fmt.Sprintf("/api/agent/v1/proposals/%d/revisions", prop.ID), map[string]any{
		"run_id": r.run, "parent_revision": maxAgentRevisions, "title": "rev50", "reason": "rev50", "base": base, "ops": op,
	}, true), 201)
	revOver := r.call(t, "POST", fmt.Sprintf("/api/agent/v1/proposals/%d/revisions", prop.ID), map[string]any{
		"run_id": r.run, "parent_revision": maxAgentRevisions + 1, "title": "rev51", "reason": "rev51", "base": base, "ops": op,
	}, true)
	want(t, revOver, 429)
	if !strings.Contains(revOver.Body.String(), "limit of 50 agent revisions") {
		t.Fatalf("unexpected revision cap error: %s", revOver.Body.String())
	}
	// Reviewer edits still succeed after the agent revision cap is reached.
	want(t, r.call(t, "POST", fmt.Sprintf("/api/inbox/proposals/%d/revisions", prop.ID), map[string]any{
		"parent_revision": maxAgentRevisions + 1, "ops": []map[string]any{{"id": "g", "tracks": []OpTrack{{TrackID: 1, Values: []string{"Jazz"}}}}},
	}, false), 200)

	for i := 0; i < maxAgentComments-1; i++ {
		if _, err := r.app.DB.W.Exec(`INSERT INTO agents_events (at, kind, proposal_id, revision, actor_kind, actor_id, actor, connection_id, run_id, body, data)
			VALUES (?, 'comment', ?, ?, 'agent', 'agent:1', 'Test agent', 1, ?, 'c', '{}')`, r.m.now(), prop.ID, maxAgentRevisions+2, r.run); err != nil {
			t.Fatal(err)
		}
	}
	// A reviewer comment before the 100th agent comment does not consume the agent's comment allowance.
	want(t, r.call(t, "POST", fmt.Sprintf("/api/inbox/proposals/%d/comments", prop.ID), map[string]any{"body": "reviewer note"}, false), 201)
	want(t, r.call(t, "POST", fmt.Sprintf("/api/agent/v1/proposals/%d/comments", prop.ID), map[string]any{"run_id": r.run, "body": "hundredth"}, true), 201)
	commentOver := r.call(t, "POST", fmt.Sprintf("/api/agent/v1/proposals/%d/comments", prop.ID), map[string]any{"run_id": r.run, "body": "over"}, true)
	want(t, commentOver, 429)
	if !strings.Contains(commentOver.Body.String(), "limit of 100 agent comments") {
		t.Fatalf("unexpected comment cap error: %s", commentOver.Body.String())
	}

	// Reviewer comment still succeeds and trims surrounding whitespace before storing.
	want(t, r.call(t, "POST", fmt.Sprintf("/api/inbox/proposals/%d/comments", prop.ID), map[string]any{"body": "  hello  "}, false), 201)
	var storedBody string
	if err := r.app.DB.R.Get(&storedBody, `SELECT body FROM agents_events WHERE proposal_id = ? AND actor_kind = 'user' AND kind = 'comment' ORDER BY id DESC LIMIT 1`, prop.ID); err != nil {
		t.Fatal(err)
	}
	if storedBody != "hello" {
		t.Fatalf("stored reviewer comment = %q, want %q", storedBody, "hello")
	}

	// Withdraw frees MaxPending, allowing a 2nd proposal, then DailyProposals=2 blocks the 3rd.
	want(t, r.call(t, "POST", fmt.Sprintf("/api/agent/v1/proposals/%d/withdraw", prop.ID), map[string]any{"run_id": r.run, "revision": maxAgentRevisions + 2, "reason": "done"}, true), 200)
	created2 := r.call(t, "POST", "/api/agent/v1/proposals", map[string]any{"run_id": r.run, "album_id": 1, "title": "ok2", "reason": "ok2", "base": base, "ops": op2}, true)
	want(t, created2, 201)
	var prop2 struct {
		ID int64 `json:"id"`
	}
	_ = json.Unmarshal(created2.Body.Bytes(), &prop2)
	want(t, r.call(t, "POST", fmt.Sprintf("/api/agent/v1/proposals/%d/withdraw", prop2.ID), map[string]any{"run_id": r.run, "revision": 1, "reason": "done"}, true), 200)
	propOver := r.call(t, "POST", "/api/agent/v1/proposals", map[string]any{"run_id": r.run, "album_id": 1, "title": "ok3", "reason": "ok3", "base": base, "ops": op}, true)
	want(t, propOver, 429)
	if !strings.Contains(propOver.Body.String(), "daily proposal budget of 2") {
		t.Fatalf("unexpected proposal budget error: %s", propOver.Body.String())
	}

	// Daily runs enforce the fixed 2000-run daily safety cap.
	if _, err := r.app.DB.W.Exec(`UPDATE agents_usage SET n = ? WHERE connection_id = 1 AND day = ? AND kind = 'run'`, dailyRuns, day(r.m.Now())); err != nil {
		t.Fatal(err)
	}
	runOver := r.call(t, "POST", "/api/agent/v1/runs", map[string]any{"client": "over"}, true)
	want(t, runOver, 429)
	if !strings.Contains(runOver.Body.String(), "daily run budget of 2000") {
		t.Fatalf("unexpected daily run error: %s", runOver.Body.String())
	}

	// Oversized chunked body returns 413 too_large (not 400).
	chunkPayload := bytes.Repeat([]byte(" "), int(proposalBodyLimit)+100)
	chunkReq := httptest.NewRequest("POST", "/api/agent/v1/proposals", bytes.NewReader(chunkPayload))
	chunkReq.ContentLength = -1
	chunkReq.Header.Set("Content-Type", "application/json")
	chunkReq.Header.Set("Authorization", "Bearer "+r.token)
	chunkRec := httptest.NewRecorder()
	r.handler.ServeHTTP(chunkRec, chunkReq)
	want(t, chunkRec, 413)
}

func TestConfiguredRateLimit(t *testing.T) {
	if got := rateBurst(math.MaxInt); got != math.MaxInt {
		t.Fatalf("rateBurst(MaxInt) = %d, want MaxInt", got)
	}
	limits := config.DefaultAgentLimits()
	limits.RateLimit = 1
	r := rigWithConfig(t, true, nil, nil, limits)
	// Pin the clock and reset the limiter so the burst test never flakes on slow CI.
	fixed := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	r.m.Now = func() time.Time { return fixed }
	r.m.limiter = newLimiter(limits.RateLimit)

	// Burst is 3 * RateLimit = 3; first 3 calls pass and the 4th hits 429.
	want(t, r.call(t, "GET", "/api/agent/v1", nil, true), 200)
	want(t, r.call(t, "GET", "/api/agent/v1", nil, true), 200)
	want(t, r.call(t, "GET", "/api/agent/v1", nil, true), 200)
	res := r.call(t, "GET", "/api/agent/v1", nil, true)
	want(t, res, 429)
	if !strings.Contains(res.Body.String(), "over 1 requests a second") {
		t.Fatalf("unexpected rate limit message: %s", res.Body.String())
	}
}

func TestInboxPendingCountsProposals(t *testing.T) {
	r := rig(t, true, nil)
	base := []BaseTrack{{TrackID: 1, Revision: "r1"}}
	checkPending := func(wantPending int) {
		t.Helper()
		res := r.call(t, "GET", "/api/inbox", nil, false)
		want(t, res, 200)
		var info struct {
			Pending int `json:"pending"`
		}
		if err := json.Unmarshal(res.Body.Bytes(), &info); err != nil {
			t.Fatal(err)
		}
		if info.Pending != wantPending {
			t.Fatalf("GET /api/inbox pending = %d, want %d", info.Pending, wantPending)
		}
	}

	// One proposal with two pending operations counts as 1 pending proposal, not 2.
	p1Res := r.call(t, "POST", "/api/agent/v1/proposals", map[string]any{
		"run_id": r.run, "album_id": 1, "title": "Two ops", "reason": "Test", "base": base,
		"ops": []Op{
			{ID: "genre", Type: "tag", Field: "genre", Tracks: []OpTrack{{TrackID: 1, Values: []string{"Jazz"}}}},
			{ID: "mood", Type: "tag", TagKey: "MOOD", Tracks: []OpTrack{{TrackID: 1, Values: []string{"Warm"}}}},
		},
	}, true)
	want(t, p1Res, 201)
	var p1 struct {
		ID int64 `json:"id"`
	}
	_ = json.Unmarshal(p1Res.Body.Bytes(), &p1)
	checkPending(1)

	// A second proposal raises the count to 2; withdrawing it drops back to 1.
	p2Res := r.call(t, "POST", "/api/agent/v1/proposals", map[string]any{
		"run_id": r.run, "album_id": 1, "title": "One op", "reason": "Test", "base": base,
		"ops": []Op{
			{ID: "label", Type: "tag", TagKey: "LABEL", Tracks: []OpTrack{{TrackID: 1, Values: []string{"Blue Note"}}}},
		},
	}, true)
	want(t, p2Res, 201)
	var p2 struct {
		ID int64 `json:"id"`
	}
	_ = json.Unmarshal(p2Res.Body.Bytes(), &p2)
	checkPending(2)

	want(t, r.call(t, "POST", fmt.Sprintf("/api/agent/v1/proposals/%d/withdraw", p2.ID), map[string]any{"run_id": r.run, "revision": 1, "reason": "done"}, true), 200)
	checkPending(1)

	// Declining all pending ops on the first proposal drops the count to 0.
	want(t, r.call(t, "POST", fmt.Sprintf("/api/inbox/proposals/%d/decline", p1.ID), map[string]any{"revision": 1, "remaining": true}, false), 201)
	checkPending(0)
}

func jsonFields(t reflect.Type) []string {
	var out []string
	for i := range t.NumField() {
		f := t.Field(i)
		if f.Anonymous {
			out = append(out, jsonFields(f.Type)...)
			continue
		}
		if name, _, _ := strings.Cut(f.Tag.Get("json"), ","); name != "" && name != "-" {
			out = append(out, name)
		}
	}
	return out
}

func TestPromptsAPIRootAndRunOutstanding(t *testing.T) {
	r := rig(t, true, nil)

	// Setup prompt fills addresses and holds no token.
	res := r.call(t, "GET", "/api/inbox/setup", nil, false)
	want(t, res, 200)
	var setup struct{ Prompt string }
	_ = json.Unmarshal(res.Body.Bytes(), &setup)
	for _, s := range []string{"http://example.com/api/agent/v1", "http://example.com/inbox/<id>", "$SHELF_AGENT_TOKEN",
		"https://www.navidrome.org/docs/usage/library/tagging/", "https://www.navidrome.org/docs/usage/customtags/",
		`"artists" lists the track's individual artists`, "GET /history", "Memory and rules",
		"Keep working until the user's task is finished or the user stops you", "every 10 minutes", "reset_at"} {
		if !strings.Contains(setup.Prompt, s) {
			t.Errorf("prompt lacks %q", s)
		}
	}
	for _, s := range []string{"{base}", "{review}", r.token, "RateYourMusic", "Confirm a genre", "even for a single artist"} {
		if strings.Contains(setup.Prompt, s) {
			t.Errorf("prompt holds %q", s)
		}
	}

	// New connection prompt holds its token and requires PublicURL.
	p := prompt("https://shelf.test/api/agent/v1", "https://shelf.test/inbox/", "tok123")
	if !strings.Contains(p, `Bearer tok123"`) || strings.Contains(p, "$SHELF_AGENT_TOKEN") || strings.Contains(p, "{auth}") {
		t.Fatalf("prompt:\n%s", p)
	}
	m := New()
	if _, ok := m.Prompt("tok123"); ok {
		t.Fatal("prompt without PublicURL")
	}
	m.public, _ = url.Parse("https://shelf.test/")
	if p, ok := m.Prompt("tok123"); !ok || !strings.Contains(p, "https://shelf.test/api/agent/v1.") || !strings.Contains(p, "https://shelf.test/inbox/<id>") || !strings.Contains(p, "tok123") {
		t.Fatalf("prompt:\n%s", p)
	}

	// API root documents fields and every JSON request body.
	res = r.call(t, "GET", "/api/agent/v1", nil, true)
	want(t, res, 200)
	var root struct {
		Fields []libraryport.Field          `json:"fields"`
		Bodies map[string]map[string]string `json:"bodies"`
	}
	_ = json.Unmarshal(res.Body.Bytes(), &root)
	if len(root.Fields) != 2 || root.Fields[1].Name != "albumartists" || !root.Fields[1].Album {
		t.Fatalf("fields %+v", root.Fields)
	}
	for name, v := range map[string]any{
		"op": Op{}, "proposal evidence": Evidence{}, "memory evidence": memEvidence{}, "memory write": memoryWrite{}, "learning write": learningWrite{},
		"POST /proposals": createBody{}, "POST /proposals/:id/revisions": reviseBody{}, "POST /proposals/:id/comments": commentBody{}, "POST /proposals/:id/withdraw": withdrawBody{},
	} {
		doc, ok := root.Bodies[name]
		if !ok {
			t.Errorf("no body %q", name)
			continue
		}
		for _, f := range jsonFields(reflect.TypeOf(v)) {
			if _, ok := doc[f]; !ok {
				t.Errorf("body %q lacks %q", name, f)
			}
		}
	}

	// Run start lists own outstanding work and hides it from other connections.
	id := create(t, r)
	want(t, r.call(t, "POST", fmt.Sprintf("/api/inbox/proposals/%d/request-changes", id), map[string]any{"revision": 1, "comment": "Use Art Pop"}, false), 201)
	want(t, r.call(t, "POST", fmt.Sprintf("/api/inbox/proposals/%d/comments", id), map[string]any{"body": "Why this genre?"}, false), 201)
	ctx := context.Background()
	if err := r.app.DB.Write(ctx, func(tx *sqlx.Tx) error {
		_, err := r.m.insertEvent(ctx, tx, event{Kind: "outcome", Proposal: id, ActorKind: "system", ActorID: "system", Actor: "Shelf", Data: map[string]any{"state": "done", "undone": true}})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	startRun := func(token string) map[string]any {
		req := httptest.NewRequest("POST", "/api/agent/v1/runs", strings.NewReader(`{"client":"test"}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		r.handler.ServeHTTP(rec, req)
		want(t, rec, 201)
		var b map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &b)
		return b
	}
	b := startRun(r.token)
	out, _ := json.Marshal(b["outstanding"])
	var o struct {
		Proposals []int64 `json:"proposals"`
		Pending   int     `json:"pending"`
		Changes   []struct {
			Proposal int64  `json:"proposal"`
			URL      string `json:"url"`
			Event    int64  `json:"comment_event"`
		} `json:"changes_requested"`
		Comments []struct{ Proposal int64 } `json:"unanswered_comments"`
		Outcomes []struct {
			Proposal int64  `json:"proposal"`
			State    string `json:"state"`
			Undone   bool   `json:"undone"`
		} `json:"outcomes"`
	}
	_ = json.Unmarshal(out, &o)
	if !slices.Equal(o.Proposals, []int64{id}) || o.Pending != 1 || len(o.Changes) != 1 || o.Changes[0].Event == 0 ||
		!strings.HasSuffix(o.Changes[0].URL, fmt.Sprintf("/inbox/%d", id)) || len(o.Comments) != 1 || len(o.Outcomes) != 1 || !o.Outcomes[0].Undone {
		t.Fatalf("outstanding %+v", o)
	}
	if n, _ := b["learning"].(map[string]any)["unprocessed_events"].(float64); n < 3 {
		t.Fatalf("unprocessed events %v", n)
	}
	want(t, r.call(t, "POST", fmt.Sprintf("/api/agent/v1/proposals/%d/comments", id), map[string]any{"run_id": r.run, "body": "MusicBrainz lists Art Rock"}, true), 201)
	if c := startRun(r.token)["outstanding"].(map[string]any)["unanswered_comments"].([]any); len(c) != 0 {
		t.Fatalf("still unanswered: %v", c)
	}
	_, other, err := r.m.AddConnection(ctx, "Other agent", nil)
	if err != nil {
		t.Fatal(err)
	}
	o2 := startRun(other)["outstanding"].(map[string]any)
	if len(o2["proposals"].([]any)) != 0 || len(o2["changes_requested"].([]any)) != 0 || len(o2["outcomes"].([]any)) != 0 {
		t.Fatalf("other connection sees %v", o2)
	}
}

func TestConfigurableLimitsMigrationPreservesDataAndSequences(t *testing.T) {
	d := dbtest.Open(t, New())
	dbtest.DownTo(t, d, New(), 5)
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
	const at = "2026-12-06T10:00:00.000Z"
	exec(`INSERT INTO agents_connections (id, name, token_hash, operations, created_by_id, created_by, created_at) VALUES (1, 'Agent', 'h', '[]', 'cli', 'cli', ?)`, at)
	exec(`INSERT INTO agents_runs (id, connection_id, client, started_at, last_seen_at) VALUES (1, 1, 'v1', ?, ?), (2, 1, 'v2', ?, ?)`, at, at, at, at)
	exec(`DELETE FROM agents_runs WHERE id = 2`)
	exec(`INSERT INTO agents_proposals (id, connection_id, run_id, album_id, folder, title, artist, head, pending, created_at, updated_at) VALUES (1, 1, 1, 1, 'a', 'Album', 'Artist', 1, 1, ?, ?)`, at, at)
	exec(`INSERT INTO agents_revisions (proposal_id, revision, author_kind, connection_id, run_id, author_id, author, title, reason, uncertainties, base, ops, preview, op_digests, created_at) VALUES (1, 1, 'agent', 1, 1, 'agent:1', 'Agent', 'Title', 'Reason', 'Uncertain', '[]', '[]', '{}', '{}', ?)`, at)
	exec(`INSERT INTO agents_events (id, at, kind, proposal_id, revision, actor_kind, actor_id, actor, connection_id, run_id, body) VALUES (1, ?, 'comment', 1, 1, 'agent', 'agent:1', 'Agent', 1, 1, 'hello'), (2, ?, 'comment', 1, 1, 'agent', 'agent:1', 'Agent', 1, 1, 'temp')`, at, at)
	exec(`DELETE FROM agents_events WHERE id = 2`)

	if err := db.MigrateUp(context.Background(), d, dbtest.Discard, New()); err != nil {
		t.Fatal(err)
	}
	if cnt(`SELECT count(*) FROM agents_runs`) != 1 || cnt(`SELECT count(*) FROM agents_revisions`) != 1 || cnt(`SELECT count(*) FROM agents_events`) != 1 ||
		cnt(`SELECT count(*) FROM pragma_foreign_key_check`) != 0 || cnt(`PRAGMA foreign_keys`) != 1 {
		t.Fatal("rebuild lost rows or broke foreign keys")
	}
	var runID, eventID int64
	if err := d.W.Get(&runID, `INSERT INTO agents_runs (connection_id, client, started_at, last_seen_at) VALUES (1, ?, ?, ?) RETURNING id`, strings.Repeat("c", 250), at, at); err != nil || runID != 3 {
		t.Fatalf("runID=%d err=%v", runID, err)
	}
	exec(`INSERT INTO agents_revisions (proposal_id, revision, author_kind, connection_id, run_id, author_id, author, title, reason, uncertainties, base, ops, preview, op_digests, created_at) VALUES (1, 2, 'agent', 1, ?, 'agent:1', 'Agent', ?, ?, ?, '[]', '[]', '{}', '{}', ?)`,
		runID, strings.Repeat("t", 250), strings.Repeat("r", 4200), strings.Repeat("u", 2200), at)
	if err := d.W.Get(&eventID, `INSERT INTO agents_events (at, kind, proposal_id, revision, actor_kind, actor_id, actor, connection_id, run_id, body) VALUES (?, 'comment', 1, 2, 'agent', 'agent:1', 'Agent', 1, ?, ?) RETURNING id`, at, runID, strings.Repeat("b", 4200)); err != nil || eventID != 3 {
		t.Fatalf("eventID=%d err=%v", eventID, err)
	}
	exec(`INSERT INTO agents_events (at, kind, proposal_id, revision, actor_kind, actor_id, actor, connection_id, run_id, body) VALUES (?, 'comment', 1, 1, 'agent', 'agent:1', 'Agent', 1, 1, ?)`, at, "a\x00b")

	if err := db.MigrateDown(context.Background(), d, dbtest.Discard, New()); err == nil {
		t.Fatal("down migration accepted above-limit rows")
	}
	var keptBody string
	if _ = d.W.Get(&keptBody, `SELECT body FROM agents_events WHERE id = ?`, eventID); len(keptBody) != 4200 || cnt(`PRAGMA foreign_keys`) != 1 || cnt(`SELECT count(*) FROM pragma_foreign_key_check`) != 0 {
		t.Fatalf("refused down migration corrupted state: len=%d", len(keptBody))
	}
	exec(`DELETE FROM agents_events WHERE id = ?`, eventID)
	exec(`DELETE FROM agents_revisions WHERE proposal_id = 1 AND revision = 2`)
	exec(`DELETE FROM agents_runs WHERE id = ?`, runID)
	dbtest.DownTo(t, d, New(), 5)
	var nulBody string
	if _ = d.W.Get(&nulBody, `SELECT body FROM agents_events WHERE id = ?`, eventID+1); nulBody != "a\x00b" || cnt(`SELECT count(*) FROM agents_revisions`) != 1 || cnt(`PRAGMA foreign_keys`) != 1 || cnt(`SELECT count(*) FROM pragma_foreign_key_check`) != 0 {
		t.Fatalf("down migration corrupted data: nul=%q", nulBody)
	}
}
