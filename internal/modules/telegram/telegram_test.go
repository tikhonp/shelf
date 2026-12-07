package telegram

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	tgbot "github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"github.com/labstack/echo/v5"
	"github.com/tikhonp/shelf/internal/modules/downloads"
	"github.com/tikhonp/shelf/internal/modules/fakesource"
	"github.com/tikhonp/shelf/internal/platform/config"
	"github.com/tikhonp/shelf/internal/platform/db/dbtest"
	"github.com/tikhonp/shelf/internal/platform/hub"
	"github.com/tikhonp/shelf/internal/platform/jobs"
	"github.com/tikhonp/shelf/internal/platform/jobs/jobstest"
	"github.com/tikhonp/shelf/internal/platform/module"
	"github.com/tikhonp/shelf/internal/platform/testwait"
	"github.com/tikhonp/shelf/internal/platform/web"
	"github.com/tikhonp/shelf/internal/source"
	"golang.org/x/time/rate"
)

var bg = context.Background()

const (
	owner    int64 = 42
	stranger int64 = 7
)

func unlimited() Limits {
	return Limits{PerChat: rate.Inf, PerChatBurst: 1, Global: rate.Inf, GlobalBurst: 1, MaxAttempts: 5}
}

type call struct {
	method, text, photo string
	chatID              int64
	msgID, replyTo      int
	kb                  *models.InlineKeyboardMarkup
	at                  time.Time
}

func (c call) buttons() []string {
	if c.kb == nil {
		return nil
	}
	var out []string
	for _, row := range c.kb.InlineKeyboard {
		for _, b := range row {
			if b.URL != "" {
				out = append(out, b.Text+">"+b.URL)
			} else {
				out = append(out, b.Text+"="+b.CallbackData)
			}
		}
	}
	return out
}

type fakeTG struct {
	mu     sync.Mutex
	calls  []call
	nextID int
	fail   func(context.Context, call) error
}

func newFakeTG() *fakeTG { return &fakeTG{nextID: 999} }

func (f *fakeTG) record(ctx context.Context, c call) (int, error) {
	f.mu.Lock()
	fail := f.fail
	f.mu.Unlock()
	if fail != nil {
		if err := fail(ctx, c); err != nil {
			return 0, err
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if c.method == "sendMessage" || c.method == "sendPhoto" {
		f.nextID++
		c.msgID = f.nextID
	}
	c.at = time.Now()
	f.calls = append(f.calls, c)
	return c.msgID, nil
}

func (f *fakeTG) setFail(fn func(context.Context, call) error) {
	f.mu.Lock()
	f.fail = fn
	f.mu.Unlock()
}

func (f *fakeTG) of(methods ...string) []call {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []call
	for _, c := range f.calls {
		if len(methods) == 0 || slices.Contains(methods, c.method) {
			out = append(out, c)
		}
	}
	return out
}

func (f *fakeTG) editsOf(msgID int) []call {
	var out []call
	for _, c := range f.of("editMessageText", "editMessageCaption") {
		if c.msgID == msgID {
			out = append(out, c)
		}
	}
	return out
}

func markup(m models.ReplyMarkup) *models.InlineKeyboardMarkup {
	kb, _ := m.(*models.InlineKeyboardMarkup)
	return kb
}

func replyID(p *models.ReplyParameters) int {
	if p == nil {
		return 0
	}
	return p.MessageID
}

func (f *fakeTG) SendMessage(ctx context.Context, p *tgbot.SendMessageParams) (*models.Message, error) {
	chat := p.ChatID.(int64)
	id, err := f.record(ctx, call{method: "sendMessage", chatID: chat, text: p.Text, kb: markup(p.ReplyMarkup), replyTo: replyID(p.ReplyParameters)})
	if err != nil {
		return nil, err
	}
	return &models.Message{ID: id, Chat: models.Chat{ID: chat}, Text: p.Text}, nil
}

func (f *fakeTG) SendPhoto(ctx context.Context, p *tgbot.SendPhotoParams) (*models.Message, error) {
	chat := p.ChatID.(int64)
	photo := p.Photo.(*models.InputFileString).Data
	id, err := f.record(ctx, call{method: "sendPhoto", chatID: chat, photo: photo, text: p.Caption, kb: markup(p.ReplyMarkup), replyTo: replyID(p.ReplyParameters)})
	if err != nil {
		return nil, err
	}
	return &models.Message{ID: id, Chat: models.Chat{ID: chat}, Caption: p.Caption, Photo: []models.PhotoSize{{FileID: "f"}}}, nil
}

func (f *fakeTG) EditMessageText(ctx context.Context, p *tgbot.EditMessageTextParams) (*models.Message, error) {
	_, err := f.record(ctx, call{method: "editMessageText", chatID: p.ChatID.(int64), msgID: p.MessageID, text: p.Text, kb: markup(p.ReplyMarkup)})
	return &models.Message{}, err
}

func (f *fakeTG) EditMessageCaption(ctx context.Context, p *tgbot.EditMessageCaptionParams) (*models.Message, error) {
	_, err := f.record(ctx, call{method: "editMessageCaption", chatID: p.ChatID.(int64), msgID: p.MessageID, text: p.Caption, kb: markup(p.ReplyMarkup)})
	return &models.Message{}, err
}

func (f *fakeTG) AnswerCallbackQuery(ctx context.Context, p *tgbot.AnswerCallbackQueryParams) (bool, error) {
	_, err := f.record(ctx, call{method: "answer", text: p.Text})
	return err == nil, err
}

func (f *fakeTG) SetMyCommands(ctx context.Context, _ *tgbot.SetMyCommandsParams) (bool, error) {
	_, err := f.record(ctx, call{method: "setMyCommands"})
	return err == nil, err
}

type rig struct {
	t          *testing.T
	h          *jobstest.Harness
	dl         *downloads.Module
	m          *Module
	tg         *fakeTG
	src, other *fakesource.Source
	reg        *source.Registry
	hub        *hub.Hub
	cfg        *config.Config
	stop, jobs func()
	msgID      int
}

func newRig(t *testing.T, extra ...source.Source) *rig {
	t.Helper()
	moscow, err := time.LoadLocation("Europe/Moscow")
	if err != nil {
		t.Fatal(err)
	}
	public, _ := url.Parse("https://shelf.test")
	r := &rig{t: t, h: jobstest.New(t, downloads.New()), tg: newFakeTG(), reg: source.NewRegistry(), hub: hub.New(),
		src: fakesource.NewSource("fake", "Fake"), other: fakesource.NewSource("other", "Other"),
		cfg: &config.Config{MusicDir: t.TempDir(), TZ: moscow, PublicURL: public, DownloadsEnabled: true,
			Telegram: config.Telegram{Token: "123:abc", Users: []int64{owner}}}}
	for _, s := range append([]source.Source{r.src, r.other}, extra...) {
		if err := r.reg.Add(s); err != nil {
			t.Fatal(err)
		}
	}
	r.build(r.h.Sys)
	r.jobs = r.h.Start(r.h.Sys)
	return r
}

func (r *rig) build(sys *jobs.System) {
	r.t.Helper()
	r.dl = downloads.New()
	r.m = New(r.dl.Service())
	r.m.Limits = unlimited()
	r.m.EditEvery = 0
	r.m.SearchWait = 2 * time.Second
	r.dl.Service().SetNotifier(r.m)
	d := module.Deps{Cfg: r.cfg, Log: dbtest.Discard, DB: r.h.DB, Jobs: sys, Hub: r.hub, Sources: r.reg, Closing: make(chan struct{})}
	for _, m := range []module.Initializer{r.dl, r.m} {
		if err := m.Init(d); err != nil {
			r.t.Fatal(err)
		}
	}
	r.dl.Service().Now = r.h.Clock.Now
	if err := sys.Register(downloads.Name, r.dl.JobTypes()...); err != nil {
		r.t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(bg)
	wait := r.m.serve(ctx, r.tg, &models.BotFullInfo{ID: 1, Username: "my_shelf_bot", IsBot: true})
	var once sync.Once
	r.stop = func() { once.Do(func() { cancel(); wait() }) }
	r.t.Cleanup(r.stop)
}

func (r *rig) restart() {
	r.t.Helper()
	r.stop()
	r.jobs()
	sys := r.h.NewSystem()
	r.h.Sys = sys
	r.build(sys)
	r.jobs = r.h.Start(sys)
}

func (r *rig) say(text string) *models.Message { return r.sayAs(owner, text) }

func (r *rig) sayAs(from int64, text string) *models.Message {
	r.msgID++
	msg := &models.Message{ID: r.msgID, Chat: models.Chat{ID: from}, From: &models.User{ID: from, Username: "user" + itoa(from)}, Text: text}
	r.m.b.handle(bg, &models.Update{Message: msg})
	return msg
}

func (r *rig) tap(from int64, on call, data string) {
	msg := &models.Message{ID: on.msgID, Chat: models.Chat{ID: on.chatID}}
	if on.photo != "" {
		msg.Photo = []models.PhotoSize{{FileID: "f"}}
	}
	if on.replyTo != 0 {
		msg.ReplyToMessage = &models.Message{ID: on.replyTo}
	}
	r.m.b.handle(bg, &models.Update{CallbackQuery: &models.CallbackQuery{
		ID: "q", From: models.User{ID: from}, Data: data, Message: models.MaybeInaccessibleMessage{Message: msg},
	}})
}

func (r *rig) downloads() []downloads.Download {
	r.t.Helper()
	list, err := r.dl.Service().List(bg, downloads.Filter{Limit: 200})
	if err != nil {
		r.t.Fatal(err)
	}
	return list
}

func (r *rig) get(id int64) downloads.Detail {
	r.t.Helper()
	d, err := r.dl.Service().Get(bg, id)
	if err != nil {
		r.t.Fatal(err)
	}
	return d
}

func (r *rig) waitStatus(id int64, want downloads.Status) {
	r.t.Helper()
	r.h.WaitFor("download "+string(want), func() bool { return r.get(id).Status == want })
}

func (r *rig) waitEdit(msgID int, want string) call {
	r.t.Helper()
	var got call
	r.h.WaitFor("an edit with "+want, func() bool {
		for _, c := range r.tg.editsOf(msgID) {
			if strings.Contains(c.text, want) {
				got = c
				return true
			}
		}
		return false
	})
	return got
}

func (r *rig) lastCall(method string) call {
	r.t.Helper()
	got := r.tg.of(method)
	if len(got) == 0 {
		r.t.Fatalf("no %s call", method)
	}
	return got[len(got)-1]
}

type gate struct{ reached, release chan struct{} }

func newGate() *gate { return &gate{reached: make(chan struct{}, 16), release: make(chan struct{})} }

func (g *gate) hook(ctx context.Context, _ source.Ref, _ int) error {
	g.reached <- struct{}{}
	select {
	case <-g.release:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (g *gate) waitReached(t *testing.T) {
	t.Helper()
	select {
	case <-g.reached:
	case <-time.After(30 * time.Second):
		t.Fatal("download never reached gate")
	}
}

func TestAccessAndCommands(t *testing.T) {
	t.Run("unknown user", func(t *testing.T) {
		r := newRig(t)
		msg := r.sayAs(stranger, "https://fake.test/album/album-1")
		sent := r.tg.of()
		if len(sent) != 1 || sent[0].method != "sendMessage" || sent[0].text != textPrivate || sent[0].chatID != stranger || sent[0].replyTo != msg.ID {
			t.Fatalf("calls %+v", sent)
		}
		r.sayAs(stranger, "low tide")
		r.sayAs(stranger, "/queue")
		if len(r.tg.of()) != 3 || len(r.downloads()) != 0 {
			t.Fatalf("calls=%d downloads=%d", len(r.tg.of()), len(r.downloads()))
		}
	})
	t.Run("help and non-text", func(t *testing.T) {
		r := newRig(t)
		for _, text := range []string{"/start", "/help", "/unknown"} {
			r.say(text)
		}
		r.m.b.handle(bg, &models.Update{Message: &models.Message{ID: 99, Chat: models.Chat{ID: owner}, From: &models.User{ID: owner}, Sticker: &models.Sticker{FileID: "s"}}})
		sent := r.tg.of("sendMessage")
		if len(sent) != 4 {
			t.Fatalf("%d answers", len(sent))
		}
		for _, c := range sent {
			if c.text != textHelp {
				t.Fatalf("answered %q", c.text)
			}
		}
	})
	t.Run("not connected", func(t *testing.T) {
		r := newRig(t)
		r.m.b.setClient(nil, nil)
		r.say("https://fake.test/album/album-1")
		if len(r.downloads()) != 0 {
			t.Fatal("queued without a connection")
		}
		if err := r.m.Notify(bg, downloads.Download{ID: 1}); !errors.Is(err, errNotConnected) {
			t.Fatalf("Notify: %v", err)
		}
	})
	t.Run("downloads disabled", func(t *testing.T) {
		m := New(nil)
		cfg := &config.Config{TZ: time.UTC, DownloadsEnabled: false, Telegram: config.Telegram{Token: "123:abc", Users: []int64{owner}}}
		if err := m.Init(module.Deps{Cfg: cfg, Log: dbtest.Discard, Sources: source.NewRegistry()}); err != nil {
			t.Fatal(err)
		}
		if m.Enabled() {
			t.Fatal("Enabled() = true")
		}
		if err := m.Run(bg); err != nil {
			t.Fatalf("Run: %v", err)
		}
		e := echo.New()
		e.HTTPErrorHandler = web.ErrorHandler
		m.Routes(e.Group("/api"))
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/telegram", nil))
		if rec.Code != http.StatusNotFound {
			t.Fatalf("status = %d, want 404", rec.Code)
		}
	})
}

func TestLinksAndQueue(t *testing.T) {
	t.Run("extract links", func(t *testing.T) {
		text := "Слушай: music.apple.com/ru/album/1 и https://fake.test/album/a-2). Also https://fake.test/album/a-2"
		msg := &models.Message{Text: text, Entities: []models.MessageEntity{
			{Type: models.MessageEntityTypeURL, Offset: len([]rune("Слушай: ")), Length: len("music.apple.com/ru/album/1")},
			{Type: models.MessageEntityTypeTextLink, Offset: 0, Length: 6, URL: "https://fake.test/album/a-3"},
		}}
		want := []string{"https://music.apple.com/ru/album/1", "https://fake.test/album/a-3", "https://fake.test/album/a-2"}
		if got := links(msg); !slices.Equal(got, want) {
			t.Fatalf("links %q", got)
		}
		if got := links(&models.Message{Caption: "https://fake.test/album/a-4"}); !slices.Equal(got, []string{"https://fake.test/album/a-4"}) {
			t.Fatalf("caption links %q", got)
		}
	})
	t.Run("queue and notify", func(t *testing.T) {
		r := newRig(t)
		msg := r.say("two albums: https://fake.test/album/album-1 and https://fake.test/album/album-2, and the first again https://fake.test/album/album-1.")
		photos := r.tg.of("sendPhoto")
		list := r.downloads()
		if len(photos) != 2 || len(list) != 2 {
			t.Fatalf("photos=%d downloads=%d", len(photos), len(list))
		}
		for i, p := range photos {
			d := list[len(list)-1-i]
			want := downloads.OriginRef{ChatID: owner, RequestMessageID: msg.ID, StatusMessageID: p.msgID, UserID: owner, Username: "user42"}
			if d.Origin != downloads.OriginTelegram || d.OriginRef != want || d.URL == "" {
				t.Fatalf("download %+v", d)
			}
			if p.replyTo != msg.ID || !strings.HasPrefix(p.photo, "data:image/svg+xml,") || !strings.Contains(p.photo, d.Ref.ID) || !strings.Contains(p.text, "Fake, Hi-Res 24/96") {
				t.Fatalf("status message %+v", p)
			}
		}
		if !strings.HasPrefix(photos[0].text, "Low Tide Hymns\nNorthern Static\nFake, Hi-Res 24/96\n\nQueued") {
			t.Fatalf("caption %q", photos[0].text)
		}
		r.h.Drain()
		for i, p := range photos {
			d := list[len(list)-1-i]
			final := r.waitEdit(p.msgID, "Done: 3 tracks, FLAC 24-bit 96 kHz, 3.1 KB")
			if final.method != "editMessageCaption" || !slices.Equal(final.buttons(), []string{"Open in Shelf>https://shelf.test/downloads/" + itoa(d.ID)}) {
				t.Fatalf("final edit %+v", final)
			}
			if !r.get(d.ID).Notified {
				t.Fatalf("download %d not notified", d.ID)
			}
		}
	})
	t.Run("refusals", func(t *testing.T) {
		r := newRig(t)
		r.other.Off = true
		for text, want := range map[string]string{
			"https://example.com/album/1":       "This link is not from Fake or Other.",
			"https://other.test/album/album-1":  "Other is not set up in Shelf.",
			"https://fake.test/video/v-1":       textUnsupported,
			"see https://fake.test/station/s-1": textUnsupported,
		} {
			msg := r.say(text)
			if last := r.lastCall("sendMessage"); last.text != want || last.replyTo != msg.ID {
				t.Fatalf("%s: answered %q", text, last.text)
			}
		}
		if len(r.downloads()) != 0 || len(r.tg.of("sendPhoto")) != 0 {
			t.Fatalf("queued %+v", r.downloads())
		}
	})
	t.Run("cover fallback", func(t *testing.T) {
		r := newRig(t)
		r.tg.setFail(func(_ context.Context, c call) error {
			if c.method == "sendPhoto" {
				return errors.New("bad request, Bad Request: wrong file identifier/HTTP URL specified")
			}
			return nil
		})
		r.say("https://fake.test/album/album-1")
		texts := r.tg.of("sendMessage")
		if len(texts) != 1 || !strings.HasPrefix(texts[0].text, "Low Tide Hymns") {
			t.Fatalf("status message %+v", texts)
		}
		if d := r.downloads()[0]; !d.OriginRef.StatusIsText || d.OriginRef.StatusMessageID != texts[0].msgID {
			t.Fatalf("origin %+v", d.OriginRef)
		}
		r.h.Drain()
		if final := r.waitEdit(texts[0].msgID, "Done: 3 tracks"); final.method != "editMessageText" {
			t.Fatalf("final edit %+v", final)
		}
	})
	t.Run("queue command", func(t *testing.T) {
		r := newRig(t)
		r.say("/queue")
		if got := r.lastCall("sendMessage").text; got != textQueueEmpty {
			t.Fatalf("answered %q", got)
		}
		g := newGate()
		r.src.Hook = g.hook
		r.say("https://fake.test/album/album-1")
		g.waitReached(t)
		r.say("https://fake.test/album/album-2")
		r.say("/queue@my_shelf_bot")
		want := "Low Tide Hymns, Northern Static: Downloading, 0 of 3 tracks\nhttps://fake.test/album/album-2: Queued"
		if got := r.lastCall("sendMessage").text; got != want {
			t.Fatalf("answered %q", got)
		}
		close(g.release)
		r.h.Drain()
	})
	t.Run("status route", func(t *testing.T) {
		r := newRig(t)
		e := echo.New()
		e.HTTPErrorHandler = web.ErrorHandler
		r.m.Routes(e.Group("/api"))
		get := func() (StatusJSON, string) {
			rec := httptest.NewRecorder()
			e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/telegram", nil))
			var got StatusJSON
			if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
				t.Fatal(err)
			}
			return got, rec.Body.String()
		}
		got, body := get()
		if want := (StatusJSON{Enabled: true, Connected: true, Username: "my_shelf_bot", Users: 1}); got != want || strings.Contains(body, "123:abc") {
			t.Fatalf("got %+v body=%q", got, body)
		}
		r.m.onPollError(errors.New("conflict"))
		if got, _ = get(); got.Connected {
			t.Fatalf("%+v after a failed poll", got)
		}
	})
}

func TestButtonsAndConfirmations(t *testing.T) {
	t.Run("cancel retry fetch missing", func(t *testing.T) {
		r := newRig(t)
		g := newGate()
		r.src.Hook = g.hook
		r.say("https://fake.test/album/album-1")
		status := r.tg.of("sendPhoto")[0]
		d := r.downloads()[0]
		g.waitReached(t)
		if running := r.waitEdit(status.msgID, "Downloading"); !slices.Contains(running.buttons(), "Cancel=c:"+itoa(d.ID)) {
			t.Fatalf("buttons %q", running.buttons())
		}

		r.tap(owner, status, dataCancel+itoa(d.ID))
		if a := r.lastCall("answer").text; a != answerCancel {
			t.Fatalf("answered %q", a)
		}
		r.waitStatus(d.ID, downloads.Canceled)
		r.h.Drain()
		if canceled := r.waitEdit(status.msgID, "\n\nCanceled"); !slices.Equal(canceled.buttons(), []string{"Retry=r:" + itoa(d.ID)}) {
			t.Fatalf("buttons %q", canceled.buttons())
		}
		r.tap(owner, status, dataCancel+itoa(d.ID))
		if a := r.lastCall("answer").text; a != answerEnded {
			t.Fatalf("second cancel %q", a)
		}

		close(g.release)
		r.tap(owner, status, dataRetry+itoa(d.ID))
		if a := r.lastCall("answer").text; a != answerRetry {
			t.Fatalf("answered %q", a)
		}
		r.h.Drain()
		r.waitEdit(status.msgID, "Done: 3 tracks")
		r.tap(owner, status, dataRetry+itoa(d.ID))
		if a := r.lastCall("answer").text; a != answerNotRetry {
			t.Fatalf("retry done %q", a)
		}

		r.say("https://fake.test/album/album-1")
		again := r.lastCall("sendPhoto")
		skipped := r.downloads()[0]
		if skipped.Status != downloads.Skipped {
			t.Fatalf("download %+v", skipped)
		}
		sk := r.waitEdit(again.msgID, "Already downloaded on 10 Mar 2026")
		if !slices.Equal(sk.buttons(), []string{"Fetch missing=f:" + itoa(skipped.ID), "Open in Shelf>https://shelf.test/downloads/" + itoa(skipped.ID)}) {
			t.Fatalf("buttons %q", sk.buttons())
		}
		r.tap(owner, again, dataMissing+itoa(skipped.ID))
		if a := r.lastCall("answer").text; a != answerQueued {
			t.Fatalf("answered %q", a)
		}
		r.tap(owner, again, dataMissing+itoa(skipped.ID)) // double tap
		if len(r.downloads()) != 3 {
			t.Fatalf("%d downloads after double tap", len(r.downloads()))
		}
		forced := r.downloads()[0]
		if forced.ID == skipped.ID || !forced.Force || forced.OriginRef.StatusMessageID != again.msgID || forced.Ref != skipped.Ref {
			t.Fatalf("fetch missing %+v", forced)
		}
		r.h.Drain()
		if done := r.waitEdit(again.msgID, "Done: 3 tracks"); !strings.Contains(done.buttons()[0], "/downloads/"+itoa(forced.ID)) {
			t.Fatalf("buttons %q", done.buttons())
		}
		if len(r.tg.of("sendPhoto")) != 2 {
			t.Fatalf("%d status messages", len(r.tg.of("sendPhoto")))
		}
	})
	t.Run("unknown user button", func(t *testing.T) {
		r := newRig(t)
		g := newGate()
		r.src.Hook = g.hook
		r.say("https://fake.test/album/album-1")
		status := r.tg.of("sendPhoto")[0]
		d := r.downloads()[0]
		g.waitReached(t)
		for _, data := range []string{dataCancel + itoa(d.ID), dataRetry + itoa(d.ID), dataMissing + itoa(d.ID),
			dataQueue + "fake:album:album-2", dataAll + "fake:artist:artist-1", dataDismiss} {
			r.tap(stranger, status, data)
			if a := r.lastCall("answer").text; a != textPrivate {
				t.Fatalf("%s answered %q", data, a)
			}
		}
		if list := r.downloads(); len(list) != 1 || list[0].Status != downloads.Running {
			t.Fatalf("downloads %+v", list)
		}
		close(g.release)
		r.h.Drain()
	})
	t.Run("artist confirmation", func(t *testing.T) {
		r := newRig(t)
		msg := r.say("https://fake.test/artist/artist-1")
		conf := r.lastCall("sendMessage")
		wantButtons := []string{"Download all=a:fake:artist:artist-1",
			"Open in Shelf>https://shelf.test/search?q=https%3A%2F%2Ffake.test%2Fartist%2Fartist-1", "Cancel=x"}
		if conf.text != "Download 2 albums by Northern Static?" || conf.replyTo != msg.ID || !slices.Equal(conf.buttons(), wantButtons) || len(r.downloads()) != 0 {
			t.Fatalf("confirmation %+v %q", conf, conf.buttons())
		}
		r.tap(owner, conf, dataAll+"fake:artist:artist-1")
		r.tap(owner, conf, dataAll+"fake:artist:artist-1") // double tap
		list := r.downloads()
		if len(list) != 1 {
			t.Fatalf("downloads %+v", list)
		}
		want := downloads.OriginRef{ChatID: owner, RequestMessageID: msg.ID, StatusMessageID: conf.msgID, StatusIsText: true, UserID: owner}
		if list[0].Ref != (source.Ref{Source: "fake", Kind: source.KindArtist, ID: "artist-1"}) || list[0].OriginRef != want {
			t.Fatalf("download %+v", list[0])
		}
		r.h.Drain()
		if final := r.waitEdit(conf.msgID, "Done: 2 albums"); final.method != "editMessageText" || final.text != "Northern Static\nFake\n\nDone: 2 albums, 6.1 KB" {
			t.Fatalf("summary %+v", final)
		}

		r.say("https://fake.test/label/label-9")
		label := r.lastCall("sendMessage")
		if label.text != "Download 2 albums from Collection label-9?" {
			t.Fatalf("confirmation %q", label.text)
		}
		r.tap(owner, label, dataDismiss)
		if e := r.waitEdit(label.msgID, textDismissed); len(e.buttons()) != 0 || len(r.downloads()) != 1 {
			t.Fatalf("dismiss %+v downloads=%d", e.buttons(), len(r.downloads()))
		}
		for link, want := range map[string]string{
			"https://fake.test/artist/artist-3-empty": "Nobody Yet has no albums to download.",
			"https://fake.test/artist/missing-1":      "Fake has no such artist.",
		} {
			r.say(link)
			if got := r.lastCall("sendMessage").text; got != want {
				t.Fatalf("%s: answered %q", link, got)
			}
		}
	})
}

type searchOnly struct {
	id   string
	wait <-chan struct{}
}

func (s searchOnly) ID() string                           { return s.id }
func (s searchOnly) Name() string                         { return strings.ToUpper(s.id[:1]) + s.id[1:] }
func (s searchOnly) Health(context.Context) source.Health { return source.Health{OK: true} }
func (s searchOnly) SearchKinds() []source.Kind           { return []source.Kind{source.KindAlbum} }

func (s searchOnly) Search(context.Context, source.Query) (source.Page, error) {
	if s.wait == nil {
		return source.Page{}, errors.New("source down")
	}
	<-s.wait
	return source.Page{Items: []source.Item{{Ref: source.Ref{Source: s.id, Kind: source.KindAlbum, ID: "late"}, Title: "Late Album"}}}, nil
}

func TestSearch(t *testing.T) {
	t.Run("text search and button queue", func(t *testing.T) {
		r := newRig(t)
		msg := r.say("  low   tide ")
		ans := r.lastCall("sendMessage")
		want := []string{
			"Low Tide Hymns, Northern Static, 2019, Fake Hi-Res 24/96=q:fake:album:album-1",
			"Low Tide Hymns, Northern Static, 2019, Other Hi-Res 24/96=q:other:album:album-1",
		}
		if ans.text != `Albums for "low tide":` || ans.replyTo != msg.ID || !slices.Equal(ans.buttons(), want) {
			t.Fatalf("answer %q %q", ans.text, ans.buttons())
		}
		r.say("zzz")
		if got := r.lastCall("sendMessage"); got.text != `Nothing found for "zzz".` || len(got.buttons()) != 0 {
			t.Fatalf("answer %+v", got)
		}
		r.other.Off = true
		r.say("e")
		if got := r.lastCall("sendMessage").buttons(); len(got) != searchLimit || !strings.HasSuffix(got[0], "=q:fake:album:album-1") || len(r.downloads()) != 0 {
			t.Fatalf("buttons %q downloads=%d", got, len(r.downloads()))
		}
		r.other.Off = false

		r.say("glass")
		results := r.lastCall("sendMessage")
		r.tap(owner, results, dataQueue+"fake:album:album-2")
		if a := r.lastCall("answer").text; a != answerQueued {
			t.Fatalf("answered %q", a)
		}
		photo := r.lastCall("sendPhoto")
		if !strings.HasPrefix(photo.text, "Glass Weather\nNorthern Static\nFake, Hi-Res 24/96") || photo.replyTo != results.msgID {
			t.Fatalf("status message %+v", photo)
		}
		if d := r.downloads()[0]; d.Ref != (source.Ref{Source: "fake", Kind: source.KindAlbum, ID: "album-2"}) || d.Origin != downloads.OriginTelegram || d.OriginRef.StatusMessageID != photo.msgID {
			t.Fatalf("download %+v", d)
		}
		r.h.Drain()
		r.waitEdit(photo.msgID, "Done: 3 tracks")

		r.other.Off = true
		r.tap(owner, results, dataQueue+"other:album:album-2")
		if a := r.lastCall("answer").text; a != "Other is not set up in Shelf." {
			t.Fatalf("answered %q", a)
		}
	})
	t.Run("failing and slow sources", func(t *testing.T) {
		release := make(chan struct{})
		t.Cleanup(func() { close(release) })
		r := newRig(t, searchOnly{id: "broken"}, searchOnly{id: "slow", wait: release})
		r.m.b.searchWait = testwait.For(500 * time.Millisecond)
		r.say("low tide")
		if got := r.lastCall("sendMessage").buttons(); len(got) != 2 || !strings.HasSuffix(got[0], "=q:fake:album:album-1") || !strings.HasSuffix(got[1], "=q:other:album:album-1") {
			t.Fatalf("buttons %q", got)
		}
		r.src.Off, r.other.Off = true, true
		r.m.b.searchWait = testwait.For(50 * time.Millisecond)
		r.say("low tide")
		if got := r.lastCall("sendMessage").text; got != textSearchDown {
			t.Fatalf("answered %q", got)
		}
	})
}

func TestRateAndSendLimits(t *testing.T) {
	t.Run("retry after 429", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			m, tg := newPortBot(t, &fakePort{})
			calls := 0
			tg.setFail(func(context.Context, call) error {
				if calls++; calls == 1 {
					return &tgbot.TooManyRequestsError{Message: "too many requests", RetryAfter: 7}
				}
				return nil
			})
			start := time.Now()
			m.b.handle(bg, &models.Update{Message: &models.Message{ID: 1, Chat: models.Chat{ID: owner}, From: &models.User{ID: owner}, Text: "/help"}})
			if sent := tg.of("sendMessage"); len(sent) != 1 || sent[0].at.Sub(start) != 7*time.Second {
				t.Fatalf("sent %+v", sent)
			}
		})
	})
	t.Run("default send limits", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			m, tg := newPortBot(t, &fakePort{})
			m.b.queue = NewQueue(DefaultLimits(), m.log)
			start := time.Now()
			var wg sync.WaitGroup
			for i := range 5 {
				wg.Go(func() {
					m.b.handle(bg, &models.Update{Message: &models.Message{ID: i, Chat: models.Chat{ID: owner}, From: &models.User{ID: owner}, Text: "/help"}})
				})
				synctest.Wait()
			}
			wg.Wait()
			var at []time.Duration
			for _, c := range tg.of("sendMessage") {
				at = append(at, c.at.Sub(start))
			}
			want := []time.Duration{0, 0, 0, 3 * time.Second, 6 * time.Second}
			if !slices.Equal(at, want) {
				t.Fatalf("sent at %v, want %v", at, want)
			}
		})
	})
}

func TestProxyOptIn(t *testing.T) {
	newAPI := func() (*httptest.Server, func() []string) {
		var mu sync.Mutex
		var hosts []string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			hosts = append(hosts, r.Host)
			mu.Unlock()
			if !strings.HasSuffix(r.URL.Path, "/getMe") {
				http.NotFound(w, r)
				return
			}
			_, _ = w.Write([]byte(`{"ok":true,"result":{"id":1,"is_bot":true,"first_name":"Shelf","username":"my_shelf_bot"}}`))
		}))
		t.Cleanup(srv.Close)
		return srv, func() []string { mu.Lock(); defer mu.Unlock(); return append([]string(nil), hosts...) }
	}
	proxy, proxyHosts := newAPI()
	api, apiHosts := newAPI()
	proxyURL, _ := url.Parse(proxy.URL)
	nop := func(context.Context, *tgbot.Bot, *models.Update) {}

	cfg := &config.Config{Proxy: proxyURL, Telegram: config.Telegram{Token: "123:abc", UseProxy: true}}
	client, err := newClient(cfg, nop, func(error) {}, tgbot.WithServerURL("http://telegram.invalid"))
	if err != nil {
		t.Fatal(err)
	}
	if me, err := client.GetMe(bg); err != nil || me.Username != "my_shelf_bot" {
		t.Fatalf("getMe through proxy: %v %+v", err, me)
	}
	if got := proxyHosts(); !slices.Equal(got, []string{"telegram.invalid"}) {
		t.Fatalf("proxy saw %q", got)
	}

	t.Setenv("HTTP_PROXY", proxy.URL)
	cfg.Telegram.UseProxy = false
	client, err = newClient(cfg, nop, func(error) {}, tgbot.WithServerURL(api.URL))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.GetMe(bg); err != nil {
		t.Fatal(err)
	}
	if len(apiHosts()) != 1 || len(proxyHosts()) != 1 {
		t.Fatalf("api saw %q, proxy saw %q", apiHosts(), proxyHosts())
	}
}
