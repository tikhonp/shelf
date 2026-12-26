//go:build contract

package library

import (
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"maps"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/tikhonp/shelf/internal/modules/library/nsp"
)

type contractPlaylist struct {
	ID, Name, Comment, Owner string
	Public                   bool
	Entry                    []struct{ ID string }
}

func (nd *navidrome) playlists() map[string]string {
	type plList struct{ Playlist []contractPlaylist }
	var out struct{ Playlists plList }
	nd.call("getPlaylists", nil, &out)
	ids := make(map[string]string, len(out.Playlists.Playlist))
	for _, p := range out.Playlists.Playlist {
		mustTrue(nd.t, ids[p.Name] == "", "duplicate import", p.Name)
		ids[p.Name] = p.ID
	}
	return ids
}
func (nd *navidrome) playlist(id string) (contractPlaylist, []string) {
	var out struct{ Playlist contractPlaylist }
	nd.call("getPlaylist", url.Values{"id": {id}}, &out)
	entries := make([]string, len(out.Playlist.Entry))
	for i, e := range out.Playlist.Entry {
		entries[i] = e.ID
	}
	return out.Playlist, entries
}

func (nd *navidrome) disableSync(id string) {
	var token string
	req := func(method, path string, body any) (out map[string]any) {
		var buf bytes.Buffer
		if body != nil {
			mustOK(nd.t, json.NewEncoder(&buf).Encode(body))
		}
		hreq := mustVal(http.NewRequest(method, nd.base+path, &buf))(nd.t)
		hreq.Header.Set("Content-Type", "application/json")
		if token != "" {
			hreq.Header.Set("X-ND-Authorization", "Bearer "+token)
		}
		res := mustVal(http.DefaultClient.Do(hreq))(nd.t)
		defer func() { _ = res.Body.Close() }()
		mustTrue(nd.t, res.StatusCode/100 == 2, method, path, res.StatusCode)
		if method != http.MethodPut {
			mustOK(nd.t, json.NewDecoder(res.Body).Decode(&out))
		}
		return out
	}
	token, _ = req(http.MethodPost, "/auth/login", map[string]string{"username": ndUser, "password": ndPassword})["token"].(string)
	path := "/api/playlist/" + id
	p := req(http.MethodGet, path, nil)
	mustTrue(nd.t, p["sync"] == true, "expected a synced import")
	p["sync"] = false
	req(http.MethodPut, path, p)
	mustTrue(nd.t, req(http.MethodGet, path, nil)["sync"] == false, "could not disable auto-import")
}

func TestPlaylistContract(t *testing.T) {
	enabled := os.Getenv("SHELF_CONTRACT_IMPORT")
	if enabled == "" {
		t.Skip("run through make contract")
	}
	r := newRig(t)
	r.root = os.Getenv("SHELF_CONTRACT_MUSIC")
	mustTrue(t, r.root != "", "missing scratch folder")
	nd := startNavidrome(t, r.root)
	var cases []struct {
		Want []int
		File json.RawMessage
	}
	mustOK(t, json.Unmarshal(mustVal(os.ReadFile("nsp/testdata/rules.json"))(t), &cases))
	ids := map[int]string{}
	for i, tr := range []struct {
		title, artist, genre string
		days                 int
	}{{"Blue 1", "Joni Mitchell", "Folk", 100}, {"Blue 2", "Joni Mitchell", "Folk", 60}, {"Sketches", "Miles Davis", "Jazz", 2}} {
		n := strconv.Itoa(i + 1)
		r.add("albums/"+n+"/01.flac", "track.flac", blue("1", map[string][]string{"ARTIST": {tr.artist}, "ALBUM": {tr.title}, "DATE": {"200" + n}, "RELEASEDATE": {"200" + n}, "GENRE": {tr.genre}}))
		if enabled == "false" {
			continue
		}
		nd.scan()
		a := nd.album(nd.albums()[tr.title].ID)
		mustTrue(t, len(a.Song) == 1, "missing fixture", n)
		ids[i+1] = a.Song[0].ID
		nd.call("setRating", url.Values{"id": {ids[i+1]}, "rating": {strconv.Itoa(5 - i)}}, nil)
		if i == 1 {
			nd.call("star", url.Values{"id": {ids[i+1]}}, nil)
		}
		for j := range i + 1 {
			nd.call("scrobble", url.Values{"id": {ids[i+1]}, "time": {strconv.FormatInt(time.Now().UTC().AddDate(0, 0, -tr.days-i+j).UnixMilli(), 10)}, "submission": {"true"}}, nil)
		}
		if i < 2 {
			time.Sleep(time.Second) // separate dateAdded on servers with second precision
		}
	}
	for i, c := range cases {
		r.write("playlists/list"+strconv.Itoa(i)+".nsp", c.File)
	}
	if nd.scan(); enabled == "false" {
		mustTrue(t, len(nd.albums()) == 3 && len(nd.playlists()) == 0, "unexpected import")
		return
	}
	imports := nd.playlists()
	mustTrue(t, len(imports) == len(cases), "imports", len(imports), len(cases))
	type options struct {
		Name, Sort string
		Limit      int
		Public     *bool
	}
	check := func(id string, want []int, opts options) {
		p, got := nd.playlist(id)
		mustTrue(t, id != "" && p.ID == id, "playlist identity changed")
		mustTrue(t, id != imports["Favorites"] || (p.Name == "Favorites" && p.Owner == ndUser && !p.Public && p.Comment == "original"), "live metadata changed", p)
		mustTrue(t, opts.Public == nil || p.Public == *opts.Public, p.Name, "visibility", p.Public)
		expected := make([]string, len(want))
		for i, n := range want {
			expected[i] = ids[n]
		}
		if opts.Sort == "random" {
			mustTrue(t, len(got) == opts.Limit, "random count", len(got))
			for j, item := range got {
				mustTrue(t, slices.Contains(expected, item) && !slices.Contains(got[:j], item), "random", got)
			}
		} else if !slices.Equal(got, expected) {
			t.Errorf("%s got %v want %v", p.Name, got, expected)
		}
	}
	for i, c := range cases {
		var opts options
		mustOK(t, json.Unmarshal(c.File, &opts))
		id := imports[cmp.Or(opts.Name, "list"+strconv.Itoa(i))]
		mustTrue(t, id != "", "missing", i, imports)
		check(id, c.Want, opts)
	}
	replace := func(file []byte) {
		r.write("playlists/.pending", file)
		mustOK(t, os.Rename(r.root+"/playlists/.pending", r.root+"/playlists/list0.nsp"))
		nd.scan()
		mustTrue(t, maps.Equal(imports, nd.playlists()), "reimport changed playlist IDs or names")
	}
	id := imports["Favorites"]
	replace([]byte(`{"name":"Changed","comment":"replacement","public":true,"any":[{"is":{"year":2003}}]}`))
	check(id, []int{3}, options{})
	nd.scan()
	mustTrue(t, maps.Equal(imports, nd.playlists()), "unchanged scan changed playlist IDs or names")
	check(id, []int{3}, options{})
	nd.disableSync(id)
	time.Sleep(time.Second) // let a synced sibling prove this scan picked up changes
	r.write("playlists/list1.nsp", []byte(`{"all":[{"is":{"year":2001}}]}`))
	replace(cases[0].File)
	check(imports["list1"], []int{1}, options{})
	check(id, []int{3}, options{})
	contractPlaylistEditor(t, r, nd, ids)
}

func contractPlaylistEditor(t *testing.T, r *rig, nd *navidrome, ids map[int]string) {
	r.m = r.module(nil)
	r.m.playlists.folder = "playlists"
	scans := 0
	r.m.SetScanner(func(context.Context) error { scans++; nd.scan(); return nil })
	importDraft := func(raw []byte) *nsp.Draft {
		f := postPL[playlistFile](r, "/preview", playlistRequest{Original: new(base64.StdEncoding.EncodeToString(raw))}, 200)
		mustTrue(t, f.Draft != nil, "import", f)
		return f.Draft
	}
	draft := importDraft([]byte(`{"name":"Editor","public":true,"all":[{"any":[{"is":{"loved":false}}]}],"sort":"year","order":"asc"}`))
	draft.Public = new(bool)
	created := postPL[playlistFile](r, "", playlistRequest{Filename: "Editor.nsp", Draft: draft}, 200)
	mustTrue(t, created.Scan == "queued" && created.Original != nil, "create", created)
	liveID := nd.playlists()["Editor"]
	mustTrue(t, liveID != "", "missing Editor playlist")
	p, got := nd.playlist(liveID)
	mustTrue(t, p.ID == liveID && !p.Public && slices.Equal(got, []string{ids[1], ids[3]}), "editor import", p)
	edited := importDraft(*created.Original)
	edited.Root.Children[0].Children[0].Value = json.RawMessage("true")
	saved := postPL[playlistFile](r, "/"+created.ID+"/save", playlistRequest{Revision: created.Revision, Draft: edited}, 200)
	mustTrue(t, saved.Scan == "queued" && saved.Original != nil, "save", saved)
	p, got = nd.playlist(liveID)
	mustTrue(t, p.ID == liveID && !p.Public && slices.Equal(got, []string{ids[2]}), "editor update", p)
	mustTrue(t, nsp.Equivalent(*edited, *importDraft(*saved.Original)) && scans == 2, "roundtrip/scans", scans)
}
