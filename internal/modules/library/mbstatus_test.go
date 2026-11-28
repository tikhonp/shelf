package library

import (
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tikhonp/shelf/internal/modules/library/musicbrainz"
)

func TestMusicBrainzStatus(t *testing.T) {
	r := newRig(t)
	var calls atomic.Int32
	status := http.StatusOK
	busy := 0
	var retryAfter string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		if retryAfter != "" {
			w.Header().Set("Retry-After", retryAfter)
		}
		if busy > 0 {
			busy--
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte(`{}`))
	}))
	t.Cleanup(srv.Close)
	r.m.MB.Base, r.m.MB.Limit, r.m.MB.PingRetry = srv.URL, musicbrainz.NewLimiter(0), []time.Duration{time.Millisecond}
	ask := func() MusicBrainzJSON {
		t.Helper()
		var out MusicBrainzJSON
		r.getJSON("/api/library/musicbrainz", &out)
		return out
	}
	// stale makes the last probe old enough to ask again.
	stale := func() { r.m.mb.last.CheckedAt = time.Now().Add(-mbFresh) }

	// A single 503 recovers on retry and still answers OK.
	busy = 1
	if got := ask(); !got.OK || got.Message != "" || got.CheckedAt.IsZero() {
		t.Fatalf("answers: %+v", got)
	}
	// At 15s (past mbFailedFresh, before mbFresh), a healthy probe is still reused.
	r.m.mb.last.CheckedAt = time.Now().Add(-15 * time.Second)
	ask()
	if calls.Load() != 2 {
		t.Fatalf("healthy probe at 15s made %d calls, want 2", calls.Load())
	}

	status = http.StatusServiceUnavailable
	stale()
	if got := ask(); got.OK || got.Message != textMBBusy {
		t.Fatalf("busy: %+v", got)
	}
	// An immediate repeat of a failed probe is cached without another call.
	failedCalls := calls.Load()
	if got := ask(); got.OK || got.Message != textMBBusy || calls.Load() != failedCalls {
		t.Fatalf("cached failure: %+v, calls %d -> %d", got, failedCalls, calls.Load())
	}
	// At 15s (past mbFailedFresh, before mbFresh), a failed probe refreshes.
	status = http.StatusOK
	r.m.mb.last.CheckedAt = time.Now().Add(-15 * time.Second)
	if got := ask(); !got.OK || got.Message != "" || calls.Load() != failedCalls+1 {
		t.Fatalf("recovered at 15s: %+v, calls %d", got, calls.Load())
	}

	// If the probe times out while waiting to retry a 503, Status still reports busy.
	status = http.StatusServiceUnavailable
	retryAfter = "6"
	r.m.mb.timeout = 40 * time.Millisecond
	r.m.MB.PingRetry = []time.Duration{time.Second, time.Second}
	stale()
	if got := ask(); got.OK || got.Message != textMBBusy {
		t.Fatalf("timeout during retry after 503: %+v", got)
	}
	retryAfter = ""
	r.m.MB.PingRetry = []time.Duration{time.Millisecond}

	// If the probe times out before the first response, Status reports not answering.
	block := make(chan struct{})
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		<-block
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(func() {
		close(block)
		slow.Close()
	})
	origBase := r.m.MB.Base
	r.m.MB.Base = slow.URL
	stale()
	if got := ask(); got.OK || got.Message != textMBDown {
		t.Fatalf("timeout before first response: %+v", got)
	}
	r.m.MB.Base = origBase
	r.m.mb.timeout = 0

	status = http.StatusInternalServerError
	stale()
	if got := ask(); got.OK || got.Message != textMBFailing {
		t.Fatalf("failing: %+v", got)
	}
	srv.Close()
	stale()
	if got := ask(); got.OK || got.Message != textMBDown {
		t.Fatalf("down: %+v", got)
	}
}
