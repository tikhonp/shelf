package nsp

import (
	"bytes"
	"encoding/json"
	"os"
	"strings"
	"testing"
)

func parseOK[B ~[]byte | ~string](t *testing.T, raw B) *Draft {
	d, p := Parse([]byte(raw))
	if p != nil {
		t.Fatal(p)
	}
	return d
}
func parseErr[B ~[]byte | ~string](t *testing.T, raw B, status string) {
	if d, p := Parse([]byte(raw)); p == nil || d != nil || (status != "" && p.Status != status) {
		t.Errorf("%s: d=%v p=%+v want %q", raw, d, p, status)
	}
}
func encErr(t *testing.T, d Draft, status, id, field string) {
	if _, p := Encode(d); p == nil || p.Status != status || p.NodeID != id || p.Field != field {
		t.Fatalf("got %+v, want %s/%s/%s", p, status, id, field)
	}
}
func loadJSON[T any](t *testing.T, path string) (out T) {
	if b, err := os.ReadFile(path); err != nil || json.Unmarshal(b, &out) != nil {
		t.Fatal(path, err)
	}
	return out
}
func TestFixtures(t *testing.T) {
	for i, c := range loadJSON[[]struct{ File json.RawMessage }](t, "testdata/rules.json") {
		d := parseOK(t, c.File)
		d.Root.ID = "ui-id"
		out, p := Encode(*d)
		if second, q := Encode(*parseOK(t, out)); p != nil || q != nil || bytes.Contains(out, []byte("ui-id")) || !bytes.Equal(out, second) {
			t.Fatal(i, p, q)
		}
	}
}
func TestBounds(t *testing.T) {
	rule, group := `{"is":{"genre":"音楽"}}`, func(s string) string { return `{"any":[` + s + `]}` }
	for i := 1; i <= 9; i++ {
		rule = group(rule)
		if _, p := Parse([]byte(rule)); (i <= 8 && p != nil) || (i == 9 && (p == nil || p.Status != "unsupported")) {
			t.Fatal(i, p)
		}
	}
	r200 := group(strings.TrimSuffix(strings.Repeat(`{"is":{"loved":false}},`, 200), ","))
	d200 := parseOK(t, r200)
	d200.Root.Children = append(d200.Root.Children, Node{ID: "extra", Field: "loved", Operator: "is", Value: json.RawMessage("false")})
	parseErr(t, strings.Replace(r200, "]", `,{"is":{"loved":false}}]`, 1), "unsupported")
	encErr(t, *d200, "invalid", "extra", "field")
	s := group(`{"is":{"year":2024}}`)
	b := append([]byte(s), bytes.Repeat([]byte(" "), MaxBytes-len(s))...)
	d := parseOK(t, b)
	d.Comment = new(strings.Repeat("音", MaxBytes/3))
	parseErr(t, append(b, ' '), "oversize")
	encErr(t, *d, "oversize", "", "")
}
func TestDiagnostics(t *testing.T) {
	for _, s := range []string{
		`{}`, `null`, `{`, `[]`, `123`, `{"all":[]}`, `{"all":[null]}`, `{"all":[],"any":[]}`, `{"all":[{"is":{"year":"2"}}]}`, `{"all":[{"is":{"rating":6}}]}`, `{"all":[{"is":{"playCount":-1}}]}`, `{"all":[{"inTheLast":{"lastPlayed":0}}]}`,
		`{"all":[{"is":{"loved":0}}]}`, `{"all":[{"is":{"rating":1.5}}]}`, `{"all":[{"is":{"rating":1},"gt":{"year":2}}]}`, `{"all":[{"is":{"other":true}}]}`, `{"all":[{"is":{"PlayCount":1}}]}`, `{"all":[{"foo":{"year":2}}]}`,
		`{"all":[/*ok*/{"is":{"year":1}}]}`, "\xef\xbb\xbf{}", "\xff", `{"all":[{"is":{"year":1}}]} {}`, `{"all":[{"is":{"year":1e2}}]}`, `{"all":[{"is":{"year":2147483648}}]}`,
	} {
		parseErr(t, s, "")
	}
	for _, opt := range []string{`"Public":false`, `"limitPercent":10`, `"refreshDelay":1`, `"sort":[]`, `"sort":"random","order":"asc"`, `"order":"desc"`, `"comment":null`} {
		parseErr(t, `{"all":[{"is":{"year":2000}}],`+opt+"}", "")
	}
	for _, c := range loadJSON[[]struct{ Status, Raw string }](t, "testdata/readonly.json") {
		parseErr(t, c.Raw, c.Status)
	}
	for _, raw := range []string{`{"all":[{"is":{"genre":"\uD800"}}]}`, `{"public":"yes","public":false}`, `{"all":[{"is":{"year":1,"year":2}}]}`} {
		parseErr(t, raw, "unsupported")
	}
	d := parseOK(t, `{"all":[{"is":{"genre":"R&B"}}]}`)
	if out, p := Encode(*d); p != nil || !bytes.Contains(out, []byte("R&B")) {
		t.Fatal(string(out), p)
	}
	d.Root.Children[0].ID, d.Root.Children[0].Value = "rule", json.RawMessage(`" "`)
	encErr(t, *d, "invalid", "rule", "value")
	d.Root.Children[0].Operator = "custom"
	encErr(t, *d, "unsupported", "rule", "operator")
	a, b := parseOK(t, `{"all":[{"is":{"genre":"\u0041"}}]}`), parseOK(t, `{"all":[{"is":{"genre":"A"}}]}`)
	if a.Root.ID = "ui-1"; !Equivalent(*a, *b) || Equivalent(*a, Draft{}) || Equivalent(Draft{}, *b) || Equivalent(Draft{}, Draft{}) {
		t.Fatal("unexpected Equivalent result")
	}
}
