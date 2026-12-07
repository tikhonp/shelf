package musicbrainz

import (
	"slices"
	"strings"
)

type Credit struct {
	Name       string `json:"name"`
	JoinPhrase string `json:"joinphrase"`
	Artist     struct {
		ID       string `json:"id"`
		Name     string `json:"name"`
		SortName string `json:"sort-name"`
	} `json:"artist"`
}

type Credits []Credit

func (cs Credits) join(name func(Credit) string) string {
	var b strings.Builder
	for _, c := range cs {
		b.WriteString(name(c))
		b.WriteString(c.JoinPhrase)
	}
	return b.String()
}

func (cs Credits) String() string { return cs.join(func(c Credit) string { return c.Name }) }
func (cs Credits) Sort() string   { return cs.join(func(c Credit) string { return c.Artist.SortName }) }

func (cs Credits) Names() []string {
	out := make([]string, len(cs))
	for i, c := range cs {
		out[i] = c.Name
	}
	return out
}

func (cs Credits) IDs() []string {
	out := make([]string, len(cs))
	for i, c := range cs {
		out[i] = c.Artist.ID
	}
	return out
}

type Hit struct {
	ID           string  `json:"id"`
	Score        int     `json:"score"`
	Title        string  `json:"title"`
	TrackCount   int     `json:"track-count"`
	Date         string  `json:"date"`
	Country      string  `json:"country"`
	Barcode      string  `json:"barcode"`
	ArtistCredit Credits `json:"artist-credit"`
	ReleaseGroup Group   `json:"release-group"`
}

type Group struct {
	ID               string   `json:"id"`
	PrimaryType      string   `json:"primary-type"`
	SecondaryTypes   []string `json:"secondary-types"`
	FirstReleaseDate string   `json:"first-release-date"`
	Genres           []Genre  `json:"genres"`
}

func (g Group) Types() []string {
	var out []string
	if g.PrimaryType != "" {
		out = append(out, strings.ToLower(g.PrimaryType))
	}
	for _, t := range g.SecondaryTypes {
		out = append(out, strings.ToLower(t))
	}
	return out
}

type Genre struct {
	Name  string `json:"name"`
	Count int    `json:"count"`
}

type Release struct {
	ID       string `json:"id"`
	Title    string `json:"title"`
	Status   string `json:"status"`
	Date     string `json:"date"`
	Country  string `json:"country"`
	Barcode  string `json:"barcode"`
	ASIN     string `json:"asin"`
	TextRepr struct {
		Language string `json:"language"`
		Script   string `json:"script"`
	} `json:"text-representation"`
	ArtistCredit Credits `json:"artist-credit"`
	LabelInfo    []struct {
		CatalogNumber string `json:"catalog-number"`
		Label         *struct {
			Name string `json:"name"`
		} `json:"label"`
	} `json:"label-info"`
	ReleaseGroup Group    `json:"release-group"`
	Genres       []Genre  `json:"genres"`
	Media        []Medium `json:"media"`
}

type Medium struct {
	Position int     `json:"position"`
	Format   string  `json:"format"`
	Title    string  `json:"title"`
	Tracks   []Track `json:"tracks"`
}

type Track struct {
	ID           string    `json:"id"`
	Position     int       `json:"position"`
	Number       string    `json:"number"`
	Title        string    `json:"title"`
	Length       int64     `json:"length"`
	ArtistCredit Credits   `json:"artist-credit"`
	Recording    Recording `json:"recording"`
}

type Recording struct {
	ID        string     `json:"id"`
	Title     string     `json:"title"`
	Length    int64      `json:"length"`
	ISRCs     []string   `json:"isrcs"`
	Relations []Relation `json:"relations"`
}

type Relation struct {
	Type   string `json:"type"`
	Work   *Work  `json:"work"`
	Artist *struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	} `json:"artist"`
}

type Work struct {
	ID        string     `json:"id"`
	Title     string     `json:"title"`
	Relations []Relation `json:"relations"`
}

func (r Recording) Composers() []string {
	var out []string
	for _, rel := range r.Relations {
		if rel.Work == nil {
			continue
		}
		for _, wr := range rel.Work.Relations {
			if wr.Type == "composer" && wr.Artist != nil && !slices.Contains(out, wr.Artist.Name) {
				out = append(out, wr.Artist.Name)
			}
		}
	}
	return out
}

func (r Recording) Works() []string {
	var out []string
	for _, rel := range r.Relations {
		if rel.Work != nil && rel.Work.Title != "" && !slices.Contains(out, rel.Work.Title) {
			out = append(out, rel.Work.Title)
		}
	}
	return out
}

func (r Release) Label() string {
	for _, li := range r.LabelInfo {
		if li.Label != nil && li.Label.Name != "" {
			return li.Label.Name
		}
	}
	return ""
}

func (r Release) CatalogNumber() string {
	for _, li := range r.LabelInfo {
		if li.CatalogNumber != "" && !strings.EqualFold(li.CatalogNumber, "[none]") {
			return li.CatalogNumber
		}
	}
	return ""
}

func (r Release) TrackCount() int {
	n := 0
	for _, m := range r.Media {
		n += len(m.Tracks)
	}
	return n
}

func (r Release) Genre() string {
	for _, gs := range [][]Genre{r.Genres, r.ReleaseGroup.Genres} {
		var best Genre
		for _, g := range gs {
			if g.Count > best.Count {
				best = g
			}
		}
		if best.Name != "" {
			return best.Name
		}
	}
	return ""
}

func (r Release) Formats() []string {
	var out []string
	for _, m := range r.Media {
		if m.Format != "" && !slices.Contains(out, m.Format) {
			out = append(out, m.Format)
		}
	}
	return out
}
