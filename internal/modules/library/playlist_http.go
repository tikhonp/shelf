package library

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"strconv"

	"github.com/labstack/echo/v5"
	"github.com/tikhonp/shelf/internal/modules/library/nsp"
	"github.com/tikhonp/shelf/internal/platform/httpx"
)

type playlistRequest struct {
	Original *string    `json:"original_base64"`
	Draft    *nsp.Draft `json:"draft"`
	Filename string     `json:"filename"`
	Revision string     `json:"revision"`
}

func (m *Module) playlistRoutes(api *echo.Group) {
	g := api.Group("/library/playlists")
	g.GET("", playlistJSON(func(c *echo.Context) (any, error) {
		limit, _ := strconv.Atoi(c.QueryParam("limit"))
		offset, _ := strconv.Atoi(c.QueryParam("offset"))
		if limit <= 0 || limit > 100 {
			limit = 100
		}
		writable, files, total, err := m.playlists.list(c.Request().Context(), c.QueryParam("q"), offset, limit)
		return map[string]any{"folder": m.playlists.folder, "writable": writable, "scan_available": m.scanner() != nil, "files": files, "total": total, "fields": nsp.Fields, "sorts": nsp.Sorts}, err
	}))
	g.GET("/:id", playlistJSON(func(c *echo.Context) (any, error) {
		if name, ok := playlistName(c.Param("id")); ok {
			return m.playlists.get(name)
		}
		return nil, errPlaylistMissing
	}))
	g.POST("/preview", playlistPost(previewPlaylist))
	g.POST("", playlistPost(m.savePlaylist))
	g.POST("/:id/save", playlistPost(m.savePlaylist))
}

func playlistJSON(fn func(*echo.Context) (any, error)) echo.HandlerFunc {
	return func(c *echo.Context) error {
		if v, err := fn(c); err == nil {
			return c.JSON(http.StatusOK, v)
		} else if r, _ := echo.UnwrapResponse(c.Response()); errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || (r != nil && r.Committed) {
			return err
		} else if p, ok := errors.AsType[*nsp.Problem](err); ok {
			return c.JSON(pick(p.Status == "oversize", http.StatusRequestEntityTooLarge, http.StatusUnprocessableEntity), map[string]any{"error": p.Message, "reason": playlistRefused, "errors": []*nsp.Problem{p}})
		} else if pe, ok := errors.AsType[*playlistError](err); !ok {
			return c.JSON(http.StatusConflict, refusal{Error: "Could not write the playlist. Check available space and folder permissions.", Reason: playlistLocked})
		} else if pe.reason == playlistRefused {
			return c.JSON(http.StatusUnprocessableEntity, refusal{Error: pe.message, Reason: pe.reason})
		} else if pe.reason == playlistMissing && c.Request().Method == http.MethodGet {
			return c.JSON(http.StatusNotFound, refusal{Error: pe.message, Reason: pe.reason})
		} else {
			return c.JSON(http.StatusConflict, refusal{Error: pe.message, Reason: pe.reason})
		}
	}
}

func playlistPost(fn func(*echo.Context, playlistRequest) (any, error)) echo.HandlerFunc {
	return playlistJSON(func(c *echo.Context) (any, error) {
		var in playlistRequest
		var raw []byte
		err := error(echo.ErrStatusRequestEntityTooLarge)
		if c.Request().ContentLength <= httpx.BodyLimit {
			raw, err = io.ReadAll(io.LimitReader(c.Request().Body, httpx.BodyLimit+1))
		}
		// A disconnected client can leave an unexpected EOF on the body.
		if cause := c.Request().Context().Err(); cause != nil {
			return nil, cause
		} else if errors.Is(err, echo.ErrStatusRequestEntityTooLarge) || len(raw) > httpx.BodyLimit {
			return nil, &nsp.Problem{Status: "oversize", Message: "Playlist request is too large."}
		} else if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return nil, err
		} else if err == nil {
			if err = json.Unmarshal(raw, &in, json.RejectUnknownMembers(true)); err == nil {
				return fn(c, in)
			}
		}
		if s, ok := errors.AsType[*json.SemanticError](err); ok && s.JSONPointer == "/draft/limit" {
			return nil, &nsp.Problem{Status: "invalid", Field: "limit", Message: "Enter a positive whole number of tracks."}
		} else if ok && s.JSONPointer == "/draft/public" {
			return nil, &nsp.Problem{Status: "invalid", Field: "public", Message: "Choose Private or Public."}
		}
		return nil, &nsp.Problem{Status: "invalid", Message: "Invalid playlist request."}
	})
}

func previewPlaylist(_ *echo.Context, in playlistRequest) (any, error) {
	if (in.Original == nil) == (in.Draft == nil) || in.Filename != "" || in.Revision != "" {
		return nil, &playlistError{playlistRefused, "Supply one original file or one draft."}
	} else if in.Original == nil {
		if b, p := nsp.Encode(*in.Draft); p != nil {
			return nil, p
		} else {
			return map[string]string{"text": string(b)}, nil
		}
	} else if b, err := base64.StdEncoding.Strict().DecodeString(*in.Original); err != nil {
		return nil, &playlistError{playlistRefused, "Invalid file encoding."}
	} else if len(b) > nsp.MaxBytes {
		return nil, &nsp.Problem{Status: "oversize", Message: "File exceeds 100 KiB."}
	} else {
		return describePlaylist("", b), nil
	}
}

func (m *Module) savePlaylist(c *echo.Context, in playlistRequest) (any, error) {
	id := c.Param("id")
	name, ok := playlistName(id)
	switch {
	case in.Draft == nil || in.Original != nil:
		return nil, &playlistError{playlistRefused, "Supply a reviewed draft."}
	case id != "" && (!ok || in.Revision == "" || in.Filename != ""):
		return nil, &playlistError{playlistRefused, "Supply a valid playlist ID and revision."}
	case id == "" && in.Revision != "":
		return nil, &playlistError{playlistRefused, "Do not supply a revision when creating a playlist."}
	case id == "" && in.Draft.Public == nil:
		return nil, &nsp.Problem{Status: "invalid", Field: "public", Message: "Choose Private or Public."}
	case id == "" && !validPlaylistName(in.Filename):
		return nil, &nsp.Problem{Status: "invalid", Field: "filename", Message: "Choose a valid .nsp filename."}
	}
	ctx := c.Request().Context()
	m.startupCleanup(ctx)
	out, err := m.playlists.save(cmp.Or(name, in.Filename), in.Revision, *in.Draft)
	if err != nil || out.Scan == "unchanged" {
		return out, err
	} else if scan := m.scanner(); scan == nil {
		out.Scan = "unconfigured"
	} else if scan(ctx) != nil {
		out.Scan = "queue_failed"
		if m.log != nil {
			m.log.Warn("library: could not queue a scan after saving a playlist", "playlist", out.ID)
		}
	} else {
		out.Scan = "queued"
	}
	return out, nil
}
