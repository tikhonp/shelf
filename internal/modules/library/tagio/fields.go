// Package tagio reads and writes audio file tags, maps them the way Navidrome
// does, and replaces files only through verified temp copies.
package tagio

import (
	_ "embed"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"go.yaml.in/yaml/v3"
)

type Format struct {
	Name     string
	Label    string
	Exts     []string
	Custom   bool
	Multi    bool
	flac     bool
	mp4      bool
	atoms    map[string]string
	readOnly []string
}

var id3Atoms = map[string]string{"INITIALKEY": "tkey"}

var formats = []*Format{
	{Name: "flac", Label: "FLAC", Exts: []string{".flac"}, Custom: true, Multi: true, flac: true},
	{
		Name: "m4a", Label: "M4A", Exts: []string{".m4a", ".m4b"}, Custom: true, Multi: true, mp4: true,
		atoms:    map[string]string{"DATE": "©day", "INITIALKEY": "----:com.apple.itunes:initialkey"},
		readOnly: []string{"----:com.apple.itunes:originaldate", "----:com.apple.itunes:originalyear"},
	},
	{Name: "mp3", Label: "MP3", Exts: []string{".mp3"}, Custom: true, Multi: true, atoms: id3Atoms},
	{Name: "ogg", Label: "Ogg Vorbis", Exts: []string{".ogg", ".oga"}, Custom: true, Multi: true},
	{Name: "opus", Label: "Opus", Exts: []string{".opus"}, Custom: true, Multi: true},
	{Name: "wav", Label: "WAV", Exts: []string{".wav"}, Custom: true, Multi: true, atoms: id3Atoms},
	{Name: "aiff", Label: "AIFF", Exts: []string{".aiff", ".aif"}, Custom: true, Multi: true, atoms: id3Atoms},
	{Name: "wma", Label: "WMA", Exts: []string{".wma"}, atoms: map[string]string{"DATE": "wm/year", "INITIALKEY": "wm/initialkey"}},
}

func FormatOf(path string) *Format {
	ext := strings.ToLower(filepath.Ext(path))
	for _, f := range formats {
		if slices.Contains(f.Exts, ext) {
			return f
		}
	}
	return nil
}

func (f *Format) ReadOnly(key string) bool { return slices.Contains(f.readOnly, strings.ToLower(key)) }

type Field struct {
	Name      string
	Key       string
	Aliases   []string
	Main      bool
	Album     bool
	Type      string
	Split     []string
	MaxLength int
}

var roles = []string{"arranger", "composer", "conductor", "director", "djmixer", "engineer", "lyricist", "mixer", "performer", "producer", "remixer"}

func (f Field) Multi() bool {
	return len(f.Split) > 0 || f.Name == "artists" || f.Name == "albumartists" || slices.Contains(roles, f.Name)
}

//go:embed mappings.yaml
var mappingsYAML []byte

var keys = map[string]string{
	"track":                   "TRACKNUMBER",
	"disc":                    "DISCNUMBER",
	"recordingdate":           "DATE",
	"recordlabel":             "LABEL",
	"explicitstatus":          "ITUNESADVISORY",
	"musicbrainz_recordingid": "MUSICBRAINZ_TRACKID",
	"musicbrainz_trackid":     "MUSICBRAINZ_RELEASETRACKID",
}

var fields, fieldByName, artistSplit = mustLoadFields(mappingsYAML)

func Fields() []Field                       { return slices.Clone(fields) }
func FieldByName(name string) (Field, bool) { f, ok := fieldByName[name]; return f, ok }

type mapping struct {
	Aliases   []string `yaml:"aliases"`
	Album     bool     `yaml:"album"`
	Type      string   `yaml:"type"`
	Split     []string `yaml:"split"`
	MaxLength int      `yaml:"maxLength"`
}

func mustLoadFields(b []byte) ([]Field, map[string]Field, []string) {
	fs, artists, err := loadFields(b)
	if err != nil {
		panic(err)
	}
	by := make(map[string]Field, len(fs))
	for _, f := range fs {
		by[f.Name] = f
	}
	return fs, by, artists
}

func loadFields(b []byte) ([]Field, []string, error) {
	var doc struct {
		Artists    mapping   `yaml:"artists"`
		Main       yaml.Node `yaml:"main"`
		Additional yaml.Node `yaml:"additional"`
	}
	if err := yaml.Unmarshal(b, &doc); err != nil {
		return nil, nil, fmt.Errorf("mappings.yaml: %w", err)
	}
	var out []Field
	for _, part := range []struct {
		node *yaml.Node
		main bool
	}{{&doc.Main, true}, {&doc.Additional, false}} {
		n := part.node.Content
		if len(n)%2 != 0 {
			return nil, nil, fmt.Errorf("mappings.yaml: odd mapping")
		}
		for i := 0; i < len(n); i += 2 {
			var m mapping
			if err := n[i+1].Decode(&m); err != nil {
				return nil, nil, fmt.Errorf("mappings.yaml: %s: %w", n[i].Value, err)
			}
			name := n[i].Value
			key, ok := keys[name]
			if !ok {
				key = strings.ToUpper(name)
			}
			out = append(out, Field{
				Name: name, Key: key, Aliases: lower(m.Aliases), Main: part.main,
				Album: m.Album, Type: m.Type, Split: m.Split, MaxLength: m.MaxLength,
			})
		}
	}
	if len(out) == 0 {
		return nil, nil, fmt.Errorf("mappings.yaml: no fields")
	}
	return out, doc.Artists.Split, nil
}

func lower(ss []string) []string {
	out := make([]string, 0, len(ss))
	for _, s := range ss {
		if s = strings.ToLower(s); !slices.Contains(out, s) {
			out = append(out, s)
		}
	}
	return out
}

func (f Field) feeds(ft *Format, key string) bool {
	k := strings.ToLower(key)
	if slices.Contains(f.Aliases, k) {
		return true
	}
	if f.Type == "pair" {
		if head, _, ok := strings.Cut(k, ":"); ok && slices.Contains(f.Aliases, head) {
			return true
		}
	}
	if ft != nil {
		if atom, ok := ft.atoms[strings.ToUpper(key)]; ok && slices.Contains(f.Aliases, atom) {
			return true
		}
	}
	return false
}

func FieldsOf(ft *Format, key string) []Field {
	var out []Field
	for _, f := range fields {
		if f.feeds(ft, key) {
			out = append(out, f)
		}
	}
	return out
}
