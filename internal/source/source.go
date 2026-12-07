// Package source holds what every source shares: catalog types, the
// interfaces a source implements, and the registry other modules use to
// reach sources.
package source

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Kind is the kind of an item.
type Kind string

const (
	KindTrack    Kind = "track"
	KindAlbum    Kind = "album"
	KindPlaylist Kind = "playlist"
	KindArtist   Kind = "artist"
	KindLabel    Kind = "label"
)

// Kinds lists every kind.
var Kinds = []Kind{KindTrack, KindAlbum, KindPlaylist, KindArtist, KindLabel}

func (k Kind) Valid() bool      { return slices.Contains(Kinds, k) }
func (k Kind) Collection() bool { return k == KindArtist || k == KindLabel }

// Ref names an item in a source's catalog.
type Ref struct {
	Source string `json:"source"`
	Kind   Kind   `json:"kind"`
	ID     string `json:"id"`
}

func (r Ref) String() string { return r.Source + ":" + string(r.Kind) + ":" + r.ID }
func (r Ref) Valid() bool    { return r.Source != "" && r.ID != "" && r.Kind.Valid() }

// ParseRef reads "source:kind:id". The ID may contain colons.
func ParseRef(s string) (Ref, error) {
	parts := strings.SplitN(s, ":", 3)
	if len(parts) != 3 {
		return Ref{}, fmt.Errorf("source: %q is not source:kind:id", s)
	}
	r := Ref{Source: parts[0], Kind: Kind(parts[1]), ID: parts[2]}
	if !r.Valid() {
		return Ref{}, fmt.Errorf("source: %q is not source:kind:id", s)
	}
	return r, nil
}

var (
	ErrNotFound    = errors.New("source: no such item")
	ErrRateLimited = errors.New("source: too many requests")
)

// Unavailable is a source that can't answer now, with a user-safe reason.
type Unavailable struct{ Reason string }

func (e *Unavailable) Error() string { return e.Reason }

type waitForStartKey struct{}

func WaitForStart(ctx context.Context) context.Context {
	return context.WithValue(ctx, waitForStartKey{}, true)
}

func WaitsForStart(ctx context.Context) bool {
	v, _ := ctx.Value(waitForStartKey{}).(bool)
	return v
}

// Source is a music service shelf searches and downloads from.
type Source interface {
	ID() string
	Name() string
	Health(ctx context.Context) Health
}

type Switch interface{ Enabled() bool }
type LinkParser interface{ ParseLink(raw string) (Ref, bool) }
type LinkRefuser interface{ RefuseLink(raw string) bool }
type Folderer interface{ Folder() string }

const RefusedLinkText = "Music videos and stations are not supported yet."

type Searcher interface {
	Search(ctx context.Context, q Query) (Page, error)
	SearchKinds() []Kind
}

type Resolver interface {
	Item(ctx context.Context, ref Ref) (Item, error)
}

type Downloader interface {
	Formats() []Format
	Download(ctx context.Context, req DownloadRequest, rep Reporter) (DownloadResult, error)
}

type Library interface {
	StartScan(ctx context.Context) error
	ScanStatus(ctx context.Context) (ScanStatus, error)
}

type ScanStatus struct {
	Scanning bool      `json:"scanning"`
	Count    int       `json:"count"`
	LastScan time.Time `json:"last_scan"`
}

type Health struct {
	OK      bool   `json:"ok"`
	Message string `json:"message,omitempty"`
	Detail  any    `json:"detail,omitempty"`
}

type Query struct {
	Kind          Kind
	Text          string
	Limit, Offset int
}

type Page struct {
	Items  []Item `json:"items"`
	Total  int    `json:"total"`
	Limit  int    `json:"limit"`
	Offset int    `json:"offset"`
}

type Item struct {
	Ref         Ref       `json:"ref"`
	Title       string    `json:"title"`
	Version     string    `json:"version,omitempty"`
	Artist      string    `json:"artist,omitempty"`
	Album       string    `json:"album,omitempty"`
	Year        int       `json:"year,omitempty"`
	ReleaseDate string    `json:"release_date,omitempty"`
	Label       string    `json:"label,omitempty"`
	UPC         string    `json:"upc,omitempty"`
	ISRC        string    `json:"isrc,omitempty"`
	Genre       string    `json:"genre,omitempty"`
	Explicit    bool      `json:"explicit,omitempty"`
	TrackCount  int       `json:"track_count,omitempty"`
	Duration    int       `json:"duration,omitempty"`
	CoverURL    string    `json:"cover_url,omitempty"`
	URL         string    `json:"url,omitempty"`
	Quality     Quality   `json:"quality"`
	Tracks      []Track   `json:"tracks,omitempty"`
	Sections    []Section `json:"sections,omitempty"`
	Status      *Status   `json:"status,omitempty"`
}

type Track struct {
	ID          string  `json:"id"`
	Position    int     `json:"position"`
	Disc        int     `json:"disc,omitempty"`
	Title       string  `json:"title"`
	Version     string  `json:"version,omitempty"`
	Artist      string  `json:"artist,omitempty"`
	ISRC        string  `json:"isrc,omitempty"`
	Explicit    bool    `json:"explicit,omitempty"`
	Duration    int     `json:"duration,omitempty"`
	Quality     Quality `json:"quality"`
	Unavailable bool    `json:"unavailable,omitempty"`
	Status      *Status `json:"status,omitempty"`
}

type Section struct {
	ID    string `json:"id"`
	Title string `json:"title"`
	Items []Item `json:"items"`
}

type Status struct {
	State             string `json:"state"`
	DownloadID        int64  `json:"download_id,omitempty"`
	TracksDone        int    `json:"tracks_done,omitempty"`
	TracksTotal       int    `json:"tracks_total,omitempty"`
	TracksFailed      int    `json:"tracks_failed,omitempty"`
	TracksUnavailable int    `json:"tracks_unavailable,omitempty"`
	Error             string `json:"error,omitempty"`
}

type Format struct {
	ID          string `json:"id"`
	Label       string `json:"label"`
	Description string `json:"description"`
	Default     bool   `json:"default,omitempty"`
	BitDepth    int    `json:"bit_depth,omitempty"`
	SampleRate  int    `json:"sample_rate,omitempty"`
}

func DefaultFormat(formats []Format) (Format, bool) {
	for _, f := range formats {
		if f.Default {
			return f, true
		}
	}
	if len(formats) > 0 {
		return formats[0], true
	}
	return Format{}, false
}

func FindFormat(formats []Format, id string) (Format, bool) {
	for _, f := range formats {
		if f.ID == id {
			return f, true
		}
	}
	return Format{}, false
}

type DownloadRequest struct {
	DownloadID int64
	Ref        Ref
	Format     string
	Force      bool
	MusicDir   string
}

type Reporter interface {
	Plan(tracks []Track)
	Start(position int)
	Progress(position int, written int64)
	Done(position int, r TrackResult)
	Log() Logger
	Working(folder string)
}

type Logger interface {
	Debug(format string, args ...any)
	Info(format string, args ...any)
	Warn(format string, args ...any)
	Error(format string, args ...any)
}

type TrackResult struct {
	Path        string
	Quality     Quality
	Size        int64
	Skipped     bool
	Unavailable bool
	Err         error
}

type DownloadResult struct {
	Folders   []string
	Files     []string
	Tool      string
	TrackNoun string
}

// Quality is what an item offers or a file has.
type Quality struct {
	Codec      string `json:"codec,omitempty"`
	BitDepth   int    `json:"bit_depth,omitempty"`
	SampleRate int    `json:"sample_rate,omitempty"`
	HiRes      bool   `json:"hires,omitempty"`
	Atmos      bool   `json:"atmos,omitempty"`
	Badge      string `json:"badge,omitempty"`
}

func (q Quality) IsZero() bool   { return q.Codec == "" && q.BitDepth == 0 && q.SampleRate == 0 }
func (q Quality) lossless() bool { return q.BitDepth > 0 && q.SampleRate > 0 }
func KHz(hz int) string          { return strconv.FormatFloat(float64(hz)/1000, 'f', -1, 64) }

func (q Quality) Words() string {
	codec := strings.ToUpper(q.Codec)
	if !q.lossless() {
		return codec
	}
	return codec + " " + strconv.Itoa(q.BitDepth) + "-bit " + KHz(q.SampleRate) + " kHz"
}

func (q Quality) Short() string {
	codec := strings.ToUpper(q.Codec)
	if !q.lossless() {
		return codec
	}
	return codec + " " + strconv.Itoa(q.BitDepth) + "/" + KHz(q.SampleRate)
}

func (q Quality) Better(o Quality) bool {
	if q.lossless() != o.lossless() {
		return q.lossless()
	}
	if q.BitDepth != o.BitDepth {
		return q.BitDepth > o.BitDepth
	}
	if q.SampleRate != o.SampleRate {
		return q.SampleRate > o.SampleRate
	}
	return q.Codec != "" && o.Codec == ""
}

// Registry holds every registered source, switched on or not.
type Registry struct {
	mu   sync.RWMutex
	list []Source
}

func NewRegistry() *Registry { return &Registry{} }

func (r *Registry) Add(s Source) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, o := range r.list {
		if o.ID() == s.ID() {
			return fmt.Errorf("source %q is registered twice", s.ID())
		}
	}
	r.list = append(r.list, s)
	return nil
}

func (r *Registry) All() []Source {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return append([]Source(nil), r.list...)
}

func (r *Registry) Get(id string) (Source, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	for _, s := range r.list {
		if s.ID() == id {
			return s, true
		}
	}
	return nil, false
}

func (r *Registry) Enabled(id string) (Source, bool) {
	s, ok := r.Get(id)
	if !ok || !IsEnabled(s) {
		return nil, false
	}
	return s, true
}

func IsEnabled(s Source) bool {
	sw, ok := s.(Switch)
	return !ok || sw.Enabled()
}

func (r *Registry) ParseLink(raw string) (Ref, Source, bool) {
	for _, s := range r.All() {
		if lp, ok := s.(LinkParser); ok {
			if ref, ok := lp.ParseLink(raw); ok {
				ref.Source = s.ID()
				return ref, s, true
			}
		}
	}
	return Ref{}, nil, false
}

func (r *Registry) RefusedLink(raw string) (Source, bool) {
	for _, s := range r.All() {
		if lr, ok := s.(LinkRefuser); ok && lr.RefuseLink(raw) {
			return s, true
		}
	}
	return nil, false
}
