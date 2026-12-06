package agents

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"github.com/tikhonp/shelf/internal/platform/db/dbtest"
	"net/http"
	"net/http/httptest"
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
	def := config.DefaultAgentLimits()
	if _, _, _, e := selectedOps(revisionRow{Ops: mustJSON(ops)}, map[string]opRow{"a": {Decision: "pending"}, "b": {Decision: "pending"}}, []string{"a"}, def.MaxOps, nil, nil, nil); e == nil {
		t.Fatal("missing required op accepted")
	}
	ops[1].Requires = []string{"a"}
	if e := checkRequires(ops, def.MaxRequires); e == nil {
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
	def := config.DefaultAgentLimits()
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
	if err := checkOps(makeOps(def.MaxOps), tracks, def); err != nil {
		t.Fatalf("at MaxOps (%d): %v", def.MaxOps, err)
	}
	if err := checkOps(makeOps(def.MaxOps+1), tracks, def); err == nil {
		t.Fatalf("over MaxOps (%d) should fail", def.MaxOps+1)
	}

	// Build ops totalling exactly MaxEdits (50 ops * 40 tracks = 2000) and MaxEdits+1.
	allTracks := make([]OpTrack, 0, len(tracks))
	for id := int64(1); id <= int64(len(tracks)); id++ {
		allTracks = append(allTracks, OpTrack{TrackID: id, Values: []string{"v"}})
	}
	perOp := len(allTracks)
	ops := make([]Op, def.MaxEdits/perOp)
	for i := range ops {
		ops[i] = Op{ID: fmt.Sprintf("e-%d", i), Type: "tag", TagKey: fmt.Sprintf("E%d", i), Tracks: allTracks}
	}
	if err := checkOps(ops, tracks, def); err != nil {
		t.Fatalf("at MaxEdits (%d): %v", def.MaxEdits, err)
	}
	ops = append(ops, Op{ID: "extra", Type: "tag", TagKey: "EXTRA", Tracks: []OpTrack{{TrackID: 1, Values: []string{"v"}}}})
	if err := checkOps(ops, tracks, def); err == nil {
		t.Fatalf("over MaxEdits (%d) should fail", def.MaxEdits+1)
	}

	val := func(field string, n int) Op {
		return Op{ID: "v", Type: "tag", Field: field, Tracks: []OpTrack{{TrackID: 1, Values: []string{strings.Repeat("a", n)}}}}
	}
	if err := checkOps([]Op{val("comment", def.MaxValueLen)}, tracks, def); err != nil {
		t.Fatalf("at MaxValueLen: %v", err)
	}
	if err := checkOps([]Op{val("comment", def.MaxValueLen+1)}, tracks, def); err == nil {
		t.Fatalf("over MaxValueLen should fail")
	}
	if err := checkOps([]Op{val("lyrics", def.MaxLyricsLen)}, tracks, def); err != nil {
		t.Fatalf("at MaxLyricsLen: %v", err)
	}
	if err := checkOps([]Op{val("lyrics", def.MaxLyricsLen+1)}, tracks, def); err == nil {
		t.Fatalf("over MaxLyricsLen should fail")
	}

	// Custom limits are respected by checkOps.
	custom := config.AgentLimits{
		MaxOps:       2,
		MaxEdits:     3,
		MaxValues:    2,
		MaxValueLen:  5,
		MaxLyricsLen: 8,
		MaxRequires:  1,
	}
	if err := checkOps(makeOps(2), tracks, custom); err != nil {
		t.Fatalf("at custom MaxOps: %v", err)
	}
	if err := checkOps(makeOps(3), tracks, custom); err == nil {
		t.Fatal("over custom MaxOps should fail")
	}
	threeEdits := []Op{{ID: "e1", Type: "tag", TagKey: "K1", Tracks: []OpTrack{{TrackID: 1, Values: []string{"v"}}, {TrackID: 2, Values: []string{"v"}}, {TrackID: 3, Values: []string{"v"}}}}}
	if err := checkOps(threeEdits, tracks, custom); err != nil {
		t.Fatalf("at custom MaxEdits: %v", err)
	}
	fourEdits := []Op{
		{ID: "e1", Type: "tag", TagKey: "K1", Tracks: []OpTrack{{TrackID: 1, Values: []string{"v"}}, {TrackID: 2, Values: []string{"v"}}}},
		{ID: "e2", Type: "tag", TagKey: "K2", Tracks: []OpTrack{{TrackID: 1, Values: []string{"v"}}, {TrackID: 2, Values: []string{"v"}}}},
	}
	if err := checkOps(fourEdits, tracks, custom); err == nil {
		t.Fatal("over custom MaxEdits should fail")
	}
	if err := checkOps([]Op{{ID: "v", Type: "tag", Field: "genre", Tracks: []OpTrack{{TrackID: 1, Values: []string{"a", "b", "c"}}}}}, tracks, custom); err == nil {
		t.Fatal("over custom MaxValues should fail")
	}
	if err := checkOps([]Op{val("comment", 6)}, tracks, custom); err == nil {
		t.Fatal("over custom MaxValueLen should fail")
	}
	if err := checkOps([]Op{val("lyrics", 9)}, tracks, custom); err == nil {
		t.Fatal("over custom MaxLyricsLen should fail")
	}
	reqOps := []Op{
		{ID: "a", Type: "tag", Field: "genre", Tracks: []OpTrack{{TrackID: 1, Values: []string{"x"}}}, Requires: []string{"b", "c"}},
		{ID: "b", Type: "tag", Field: "mood", Tracks: []OpTrack{{TrackID: 1, Values: []string{"y"}}}},
		{ID: "c", Type: "tag", Field: "comment", Tracks: []OpTrack{{TrackID: 1, Values: []string{"z"}}}},
	}
	if err := checkRequires(reqOps, custom.MaxRequires); err == nil {
		t.Fatal("over custom MaxRequires should fail")
	}
}

func TestConfiguredAgentLimits(t *testing.T) {
	limits := config.AgentLimits{
		DailyLookups:         2,
		DailyRuns:            10,
		DailyComments:        1,
		DailyOffers:          1,
		DailyUploads:         1,
		DailyUploadBytes:     1024,
		DailyProposals:       2,
		DailyRevisions:       1,
		DailyMemory:          1,
		PendingPerConnection: 1,
		PendingTotal:         2,
		MaxOps:               2,
		MaxEdits:             3,
		MaxValues:            2,
		MaxValueLen:          10,
		MaxLyricsLen:         20,
		MaxEvidence:          1,
		MaxRequires:          1,
		MaxTitle:             10,
		MaxReason:            15,
		MaxUncertainties:     8,
		MaxBody:              12,
		MaxGroup:             6,
		MaxClient:            8,
		MaxAlbumsPage:        5,
		RateLimit:            100,
		RateBurst:            100,
		ProposalBodyLimit:    1024,
	}
	r := rigWithConfig(t, true, nil, nil, limits)

	// POST /runs reports configured limits and enforces MaxClient.
	res := r.call(t, "POST", "/api/agent/v1/runs", map[string]any{"client": "12345678"}, true)
	want(t, res, 201)
	var runResp struct {
		Limits struct {
			OpsPerProposal       int              `json:"ops_per_proposal"`
			EditsPerProposal     int              `json:"edits_per_proposal"`
			PendingPerConnection int64            `json:"pending_per_connection"`
			Daily                map[string]int64 `json:"daily"`
		} `json:"limits"`
	}
	if err := json.Unmarshal(res.Body.Bytes(), &runResp); err != nil {
		t.Fatal(err)
	}
	if runResp.Limits.OpsPerProposal != 2 || runResp.Limits.EditsPerProposal != 3 || runResp.Limits.PendingPerConnection != 1 {
		t.Fatalf("unexpected run limits: %+v", runResp.Limits)
	}
	if runResp.Limits.Daily["proposal"] != 2 || runResp.Limits.Daily["revision"] != 1 || runResp.Limits.Daily["lookup"] != 2 || runResp.Limits.Daily["upload_bytes"] != 1024 {
		t.Fatalf("unexpected daily limits: %+v", runResp.Limits.Daily)
	}
	want(t, r.call(t, "POST", "/api/agent/v1/runs", map[string]any{"client": "123456789"}, true), 400)

	// GET /api/agent/v1 reflects configured limits in its self-description.
	desc := r.call(t, "GET", "/api/agent/v1", nil, true)
	want(t, desc, 200)
	var descBody struct {
		Endpoints []struct {
			Method string `json:"method"`
			Path   string `json:"path"`
		} `json:"endpoints"`
		Bodies map[string]map[string]string `json:"bodies"`
	}
	if err := json.Unmarshal(desc.Body.Bytes(), &descBody); err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(descBody.Endpoints, func(e struct {
		Method string `json:"method"`
		Path   string `json:"path"`
	}) bool {
		return e.Method == "GET" && e.Path == "/albums?limit=5&offset=0&search=&filter="
	}) {
		t.Errorf("endpoints missing configured albums page limit: %+v", descBody.Endpoints)
	}
	for _, tc := range []struct{ route, field, want string }{
		{"POST /runs", "client", "up to 8 bytes"},
		{"POST /proposals", "title", "up to 10 characters"},
		{"POST /proposals", "reason", "up to 15 characters"},
		{"POST /proposals", "uncertainties", "up to 8 characters"},
		{"POST /proposals", "evidence", "up to 1 proposal evidence items"},
		{"POST /proposals", "ops", "1 to 2 ops"},
		{"POST /proposals", "group", "up to 6 characters"},
		{"POST /proposals/:id/comments", "body", "up to 12 characters"},
	} {
		if got := descBody.Bodies[tc.route][tc.field]; !strings.Contains(got, tc.want) {
			t.Errorf("description %s.%s = %q, want %q", tc.route, tc.field, got, tc.want)
		}
	}

	// GET /albums enforces MaxAlbumsPage.
	want(t, r.call(t, "GET", "/api/agent/v1/albums?limit=5", nil, true), 200)
	want(t, r.call(t, "GET", "/api/agent/v1/albums?limit=6", nil, true), 400)

	// Text field limits, evidence, group, and ProposalBodyLimit.
	base := []BaseTrack{{TrackID: 1, Revision: "r1"}}
	op := []Op{{ID: "g", Type: "tag", Field: "genre", Tracks: []OpTrack{{TrackID: 1, Values: []string{"Art Rock"}}}}}
	want(t, r.call(t, "POST", "/api/agent/v1/proposals", map[string]any{"run_id": r.run, "album_id": 1, "title": "12345678901", "reason": "ok", "base": base, "ops": op}, true), 400)
	want(t, r.call(t, "POST", "/api/agent/v1/proposals", map[string]any{"run_id": r.run, "album_id": 1, "title": "ok", "reason": strings.Repeat("r", 16), "base": base, "ops": op}, true), 400)
	want(t, r.call(t, "POST", "/api/agent/v1/proposals", map[string]any{"run_id": r.run, "album_id": 1, "title": "ok", "reason": "ok", "uncertainties": "123456789", "base": base, "ops": op}, true), 400)
	want(t, r.call(t, "POST", "/api/agent/v1/proposals", map[string]any{"run_id": r.run, "album_id": 1, "title": "ok", "reason": "ok", "group": "1234567", "base": base, "ops": op}, true), 400)
	want(t, r.call(t, "POST", "/api/agent/v1/proposals", map[string]any{"run_id": r.run, "album_id": 1, "title": "ok", "reason": "ok", "evidence": []Evidence{{Kind: "note", Text: "1"}, {Kind: "note", Text: "2"}}, "base": base, "ops": op}, true), 400)
	want(t, r.call(t, "POST", "/api/agent/v1/proposals", map[string]any{"run_id": r.run, "album_id": 1, "title": "ok", "reason": strings.Repeat("x", 1100), "base": base, "ops": op}, true), 413)

	// GET /api/inbox exposes configured max_body for UI forms.
	infoRes := r.call(t, "GET", "/api/inbox", nil, false)
	want(t, infoRes, 200)
	var inboxInfo struct {
		MaxBody int `json:"max_body"`
	}
	if err := json.Unmarshal(infoRes.Body.Bytes(), &inboxInfo); err != nil {
		t.Fatal(err)
	}
	if inboxInfo.MaxBody != 12 {
		t.Fatalf("inbox info max_body = %d, want 12", inboxInfo.MaxBody)
	}

	// BodyLimits reflects ProposalBodyLimit.
	if got := r.m.BodyLimits()["/api/agent/v1/proposals"]; got != 1024 {
		t.Fatalf("BodyLimits[/api/agent/v1/proposals] = %d, want 1024", got)
	}

	// Oversized chunked proposal body also returns 413 too_large (not 400).
	chunkPayload, err := json.Marshal(map[string]any{"run_id": r.run, "album_id": 1, "title": "ok", "reason": strings.Repeat("x", 1100), "base": base, "ops": op})
	if err != nil {
		t.Fatal(err)
	}
	chunkReq := httptest.NewRequest("POST", "/api/agent/v1/proposals", bytes.NewReader(chunkPayload))
	chunkReq.ContentLength = -1
	chunkReq.Header.Set("Content-Type", "application/json")
	chunkReq.Header.Set("Authorization", "Bearer "+r.token)
	chunkRec := httptest.NewRecorder()
	r.handler.ServeHTTP(chunkRec, chunkReq)
	want(t, chunkRec, 413)

	// Create 1 proposal; 2nd is refused by PendingPerConnection=1.
	created := r.call(t, "POST", "/api/agent/v1/proposals", map[string]any{"run_id": r.run, "album_id": 1, "title": "ok", "reason": "ok", "base": base, "ops": op}, true)
	want(t, created, 201)
	var prop struct {
		ID int64 `json:"id"`
	}
	_ = json.Unmarshal(created.Body.Bytes(), &prop)
	op2 := []Op{{ID: "m", Type: "tag", TagKey: "MOOD", Tracks: []OpTrack{{TrackID: 1, Values: []string{"Calm"}}}}}
	want(t, r.call(t, "POST", "/api/agent/v1/proposals", map[string]any{"run_id": r.run, "album_id": 1, "title": "ok2", "reason": "ok2", "base": base, "ops": op2}, true), 429)

	// Comment respects MaxBody=12 and DailyComments=1.
	want(t, r.call(t, "POST", fmt.Sprintf("/api/agent/v1/proposals/%d/comments", prop.ID), map[string]any{"run_id": r.run, "body": "1234567890123"}, true), 400)
	want(t, r.call(t, "POST", fmt.Sprintf("/api/agent/v1/proposals/%d/comments", prop.ID), map[string]any{"run_id": r.run, "body": "123456789012"}, true), 201)
	want(t, r.call(t, "POST", fmt.Sprintf("/api/agent/v1/proposals/%d/comments", prop.ID), map[string]any{"run_id": r.run, "body": "second"}, true), 429)

	// Reviewer comment stores trimmed text, so padded text cannot exceed MaxBody.
	want(t, r.call(t, "POST", fmt.Sprintf("/api/inbox/proposals/%d/comments", prop.ID), map[string]any{"body": "  123456789012  "}, false), 201)
	var storedBody string
	if err := r.app.DB.R.Get(&storedBody, `SELECT body FROM agents_events WHERE proposal_id = ? AND actor_kind = 'user' AND kind = 'comment' ORDER BY id DESC LIMIT 1`, prop.ID); err != nil {
		t.Fatal(err)
	}
	if storedBody != "123456789012" {
		t.Fatalf("stored reviewer comment = %q, want trimmed %q", storedBody, "123456789012")
	}

	// Learning-only memory commit (writes: []) still succeeds even after DailyMemory is spent or lowered below used.
	want(t, r.call(t, "POST", "/api/agent/v1/memory/commit", map[string]any{"run_id": r.run, "writes": []map[string]any{{"op": "put", "key": "k1", "expected_version": 0, "layer": "context", "title": "t", "body": "b"}}}, true), 200)
	want(t, r.call(t, "POST", "/api/agent/v1/memory/commit", map[string]any{"run_id": r.run, "writes": []map[string]any{{"op": "put", "key": "k2", "expected_version": 0, "layer": "context", "title": "t", "body": "b"}}}, true), 429)
	if _, err := r.app.DB.W.Exec(`UPDATE agents_usage SET n = 5 WHERE kind = 'memory'`); err != nil {
		t.Fatal(err)
	}
	want(t, r.call(t, "POST", "/api/agent/v1/memory/commit", map[string]any{"run_id": r.run, "writes": []any{}, "learning": map[string]any{"expected_version": 0, "events_cursor": 0, "history_cursor": 0}}, true), 200)

	// Withdraw frees PendingPerConnection, allowing a 2nd proposal, then DailyProposals=2 blocks the 3rd.
	want(t, r.call(t, "POST", fmt.Sprintf("/api/agent/v1/proposals/%d/withdraw", prop.ID), map[string]any{"run_id": r.run, "revision": 1, "reason": "done"}, true), 200)
	created2 := r.call(t, "POST", "/api/agent/v1/proposals", map[string]any{"run_id": r.run, "album_id": 1, "title": "ok2", "reason": "ok2", "base": base, "ops": op2}, true)
	want(t, created2, 201)
	var prop2 struct {
		ID int64 `json:"id"`
	}
	_ = json.Unmarshal(created2.Body.Bytes(), &prop2)
	want(t, r.call(t, "POST", fmt.Sprintf("/api/agent/v1/proposals/%d/withdraw", prop2.ID), map[string]any{"run_id": r.run, "revision": 1, "reason": "done"}, true), 200)
	want(t, r.call(t, "POST", "/api/agent/v1/proposals", map[string]any{"run_id": r.run, "album_id": 1, "title": "ok3", "reason": "ok3", "base": base, "ops": op}, true), 429)

	// selectedOps still allows selecting all ops of an existing revision even when MaxOps is lowered below len(rows).
	twoOps := []Op{
		{ID: "a", Type: "tag", Field: "genre", Tracks: []OpTrack{{TrackID: 1, Values: []string{"A"}}}},
		{ID: "b", Type: "tag", Field: "mood", Tracks: []OpTrack{{TrackID: 1, Values: []string{"B"}}}},
	}
	rows := map[string]opRow{"a": {Decision: "pending"}, "b": {Decision: "pending"}}
	if _, _, _, err := selectedOps(revisionRow{Ops: mustJSON(twoOps)}, rows, []string{"a", "b"}, 1, nil, nil, nil); err != nil {
		t.Fatalf("selectedOps rejected existing revision after lowering MaxOps: %v", err)
	}
}

func TestConfiguredRateLimit(t *testing.T) {
	limits := config.DefaultAgentLimits()
	limits.RateLimit = 1
	limits.RateBurst = 2
	// rigWithConfig consumes 1 request for POST /runs; use 2 more to exceed burst of 2.
	r := rigWithConfig(t, true, nil, nil, limits)
	want(t, r.call(t, "GET", "/api/agent/v1", nil, true), 200)
	res := r.call(t, "GET", "/api/agent/v1", nil, true)
	want(t, res, 429)
	if !strings.Contains(res.Body.String(), "over 1 requests a second") {
		t.Fatalf("unexpected rate limit message: %s", res.Body.String())
	}
}

func TestConfiguredPendingTotalLimit(t *testing.T) {
	limits := config.DefaultAgentLimits()
	limits.PendingPerConnection = 5
	limits.PendingTotal = 1
	r := rigWithConfig(t, true, nil, nil, limits)

	base := []BaseTrack{{TrackID: 1, Revision: "r1"}}
	op1 := []Op{{ID: "g", Type: "tag", Field: "genre", Tracks: []OpTrack{{TrackID: 1, Values: []string{"Art Rock"}}}}}
	want(t, r.call(t, "POST", "/api/agent/v1/proposals", map[string]any{"run_id": r.run, "album_id": 1, "title": "first", "reason": "first", "base": base, "ops": op1}, true), 201)

	// A second connection hits PendingTotal=1 even though its own pending count is 0.
	_, token2, err := r.m.AddConnection(context.Background(), "Second agent", nil)
	if err != nil {
		t.Fatal(err)
	}
	r.token = token2
	runRes := r.call(t, "POST", "/api/agent/v1/runs", map[string]any{"client": "second"}, true)
	want(t, runRes, 201)
	var run2 struct {
		Run int64 `json:"run_id"`
	}
	_ = json.Unmarshal(runRes.Body.Bytes(), &run2)
	op2 := []Op{{ID: "m", Type: "tag", TagKey: "MOOD", Tracks: []OpTrack{{TrackID: 1, Values: []string{"Calm"}}}}}
	res := r.call(t, "POST", "/api/agent/v1/proposals", map[string]any{"run_id": run2.Run, "album_id": 1, "title": "second", "reason": "second", "base": base, "ops": op2}, true)
	want(t, res, 429)
	if !strings.Contains(res.Body.String(), "the inbox has 1 pending proposals") {
		t.Fatalf("unexpected pending total error: %s", res.Body.String())
	}
}

func TestRaisedTextAndBodyLimitsPersist(t *testing.T) {
	limits := config.DefaultAgentLimits()
	limits.MaxClient = 300
	limits.MaxTitle = 300
	limits.MaxReason = 4500
	limits.MaxUncertainties = 2500
	limits.MaxBody = 4500
	limits.ProposalBodyLimit = 2 << 20
	r := rigWithConfig(t, true, nil, nil, limits)

	// Client above the old 200-char SQLite CHECK.
	longClient := strings.Repeat("c", 250)
	runRes := r.call(t, "POST", "/api/agent/v1/runs", map[string]any{"client": longClient}, true)
	want(t, runRes, 201)
	var runBody struct {
		Run int64 `json:"run_id"`
	}
	_ = json.Unmarshal(runRes.Body.Bytes(), &runBody)

	// Title (>200), reason (>4000), and uncertainties (>2000) persist cleanly.
	longTitle := strings.Repeat("t", 250)
	longReason := strings.Repeat("r", 4200)
	longUnc := strings.Repeat("u", 2200)
	base := []BaseTrack{{TrackID: 1, Revision: "r1"}}
	op := []Op{{ID: "g", Type: "tag", Field: "genre", Tracks: []OpTrack{{TrackID: 1, Values: []string{"Art Rock"}}}}}
	propRes := r.call(t, "POST", "/api/agent/v1/proposals", map[string]any{
		"run_id": runBody.Run, "album_id": 1,
		"title": longTitle, "reason": longReason, "uncertainties": longUnc,
		"base": base, "ops": op,
	}, true)
	want(t, propRes, 201)
	var prop struct {
		ID int64 `json:"id"`
	}
	_ = json.Unmarshal(propRes.Body.Bytes(), &prop)

	// Event body above the old 4000-char SQLite CHECK persists cleanly.
	longComment := strings.Repeat("b", 4200)
	want(t, r.call(t, "POST", fmt.Sprintf("/api/agent/v1/proposals/%d/comments", prop.ID), map[string]any{"run_id": runBody.Run, "body": longComment}, true), 201)

	// Verify stored values round-trip from SQLite.
	var storedClient, storedTitle, storedReason, storedUnc, storedBody string
	if err := r.app.DB.R.Get(&storedClient, `SELECT client FROM agents_runs WHERE id = ?`, runBody.Run); err != nil {
		t.Fatal(err)
	}
	if err := r.app.DB.R.QueryRow(`SELECT title, reason, uncertainties FROM agents_revisions WHERE proposal_id = ? AND revision = 1`, prop.ID).Scan(&storedTitle, &storedReason, &storedUnc); err != nil {
		t.Fatal(err)
	}
	if err := r.app.DB.R.Get(&storedBody, `SELECT body FROM agents_events WHERE proposal_id = ? AND kind = 'comment'`, prop.ID); err != nil {
		t.Fatal(err)
	}
	if storedClient != longClient || storedTitle != longTitle || storedReason != longReason || storedUnc != longUnc || storedBody != longComment {
		t.Fatal("stored values did not match raised text inputs")
	}

	// ProposalBodyLimit raised above httpx.BodyLimit (1 MiB) passes Echo middleware.
	limits.MaxValueLen = 1500 << 10
	r.m.limits = limits
	bigVal := strings.Repeat("l", 1200<<10) // > 1 MiB, < 2 MiB
	opBig := []Op{{ID: "big", Type: "tag", TagKey: "BIGTAG", Tracks: []OpTrack{{TrackID: 1, Values: []string{bigVal}}}}}
	want(t, r.call(t, "POST", "/api/agent/v1/proposals", map[string]any{
		"run_id": runBody.Run, "album_id": 1, "title": "big", "reason": "big", "base": base, "ops": opBig,
	}, true), 201)
}

func TestLoweredLimitsDoNotStrandExistingProposals(t *testing.T) {
	r := rig(t, true, nil)
	base := []BaseTrack{{TrackID: 1, Revision: "r1"}}
	longVal := strings.Repeat("v", 20)
	ops := []Op{
		{ID: "a", Type: "tag", Field: "genre", Tracks: []OpTrack{{TrackID: 1, Values: []string{longVal}}}},
		{ID: "b", Type: "tag", TagKey: "MOOD", Tracks: []OpTrack{{TrackID: 1, Values: []string{"Calm"}}}},
	}
	res := r.call(t, "POST", "/api/agent/v1/proposals", map[string]any{
		"run_id": r.run, "album_id": 1, "title": "two", "reason": "two", "base": base, "ops": ops,
	}, true)
	want(t, res, 201)
	var prop struct {
		ID int64 `json:"id"`
	}
	_ = json.Unmarshal(res.Body.Bytes(), &prop)

	// Decline op "a" so it becomes decided and must stay verbatim in future revisions.
	want(t, r.call(t, "POST", fmt.Sprintf("/api/inbox/proposals/%d/decline", prop.ID), map[string]any{"revision": 1, "ops": []string{"a"}, "reason": "no"}, false), 201)

	// Lower MaxOps, MaxEdits, and MaxValueLen below the existing proposal's counts and decided op length.
	r.m.limits.MaxOps = 1
	r.m.limits.MaxEdits = 1
	r.m.limits.MaxValueLen = 8

	// Agent revision changing pending op "b" within the new MaxValueLen succeeds even though decided op "a" exceeds MaxValueLen.
	revOps := []Op{
		ops[0],
		{ID: "b", Type: "tag", TagKey: "MOOD", Tracks: []OpTrack{{TrackID: 1, Values: []string{"Bright"}}}},
	}
	want(t, r.call(t, "POST", fmt.Sprintf("/api/agent/v1/proposals/%d/revisions", prop.ID), map[string]any{
		"run_id": r.run, "parent_revision": 1, "title": "two", "reason": "updated", "base": base, "ops": revOps,
	}, true), 201)

	// A modified op still obeys the lowered MaxValueLen.
	badRevOps := []Op{
		ops[0],
		{ID: "b", Type: "tag", TagKey: "MOOD", Tracks: []OpTrack{{TrackID: 1, Values: []string{"123456789"}}}},
	}
	want(t, r.call(t, "POST", fmt.Sprintf("/api/agent/v1/proposals/%d/revisions", prop.ID), map[string]any{
		"run_id": r.run, "parent_revision": 2, "title": "two", "reason": "too long", "base": base, "ops": badRevOps,
	}, true), 400)

	// Reviewer edit on pending op "b" also succeeds under lowered MaxOps/MaxEdits/MaxValueLen.
	want(t, r.call(t, "POST", fmt.Sprintf("/api/inbox/proposals/%d/revisions", prop.ID), map[string]any{
		"parent_revision": 2,
		"ops":             []map[string]any{{"id": "b", "tracks": []OpTrack{{TrackID: 1, Values: []string{"Warm"}}}}},
	}, false), 200)

	// Reviewer edit repeating an unchanged pending op verbatim (even when it exceeds lowered MaxValueLen)
	// while changing another pending op still preserves grandfathering.
	r.m.limits.MaxOps = 10
	r.m.limits.MaxEdits = 10
	r.m.limits.MaxValueLen = 50
	res2 := r.call(t, "POST", "/api/agent/v1/proposals", map[string]any{
		"run_id": r.run, "album_id": 1, "title": "two-pending", "reason": "two-pending", "base": base,
		"ops": []Op{
			{ID: "p1", Type: "tag", TagKey: "LONGKEY", Tracks: []OpTrack{{TrackID: 1, Values: []string{strings.Repeat("x", 20)}}}},
			{ID: "p2", Type: "tag", TagKey: "SHORTKEY", Tracks: []OpTrack{{TrackID: 1, Values: []string{"Old"}}}},
		},
	}, true)
	want(t, res2, 201)
	var prop2 struct {
		ID int64 `json:"id"`
	}
	_ = json.Unmarshal(res2.Body.Bytes(), &prop2)
	r.m.limits.MaxValueLen = 8
	want(t, r.call(t, "POST", fmt.Sprintf("/api/inbox/proposals/%d/revisions", prop2.ID), map[string]any{
		"parent_revision": 1,
		"ops": []map[string]any{
			{"id": "p1", "tracks": []OpTrack{{TrackID: 1, Values: []string{strings.Repeat("x", 20)}}}},
			{"id": "p2", "tracks": []OpTrack{{TrackID: 1, Values: []string{"New"}}}},
		},
	}, false), 200)

	// Replacing every pending op with brand-new ops cannot inherit the previous
	// revision's higher MaxOps or MaxEdits once limits are lowered.
	r.m.limits.MaxOps = 1
	r.m.limits.MaxEdits = 2
	r.m.limits.MaxValueLen = 50
	want(t, r.call(t, "POST", fmt.Sprintf("/api/agent/v1/proposals/%d/revisions", prop2.ID), map[string]any{
		"run_id": r.run, "parent_revision": 2, "title": "replaced", "reason": "replaced", "base": base,
		"ops": []Op{
			{ID: "n1", Type: "tag", TagKey: "NEW1", Tracks: []OpTrack{{TrackID: 1, Values: []string{"A"}}}},
			{ID: "n2", Type: "tag", TagKey: "NEW2", Tracks: []OpTrack{{TrackID: 1, Values: []string{"B"}}}},
		},
	}, true), 400)
	// Same when MaxOps allows 2 ops but MaxEdits is lowered to 1 and both ops are replaced.
	r.m.limits.MaxOps = 2
	r.m.limits.MaxEdits = 1
	want(t, r.call(t, "POST", fmt.Sprintf("/api/agent/v1/proposals/%d/revisions", prop2.ID), map[string]any{
		"run_id": r.run, "parent_revision": 2, "title": "replaced", "reason": "replaced", "base": base,
		"ops": []Op{
			{ID: "n1", Type: "tag", TagKey: "NEW1", Tracks: []OpTrack{{TrackID: 1, Values: []string{"A"}}}},
			{ID: "n2", Type: "tag", TagKey: "NEW2", Tracks: []OpTrack{{TrackID: 1, Values: []string{"B"}}}},
		},
	}, true), 400)
}
