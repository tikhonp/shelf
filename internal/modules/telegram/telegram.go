// Package telegram is the bot: links queue downloads with live-edited status
// messages, plain text searches albums, and /queue lists active items.
package telegram

import (
	"cmp"
	"context"
	"errors"
	"io/fs"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	tgbot "github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"github.com/labstack/echo/v5"
	"github.com/tikhonp/shelf/internal/modules/downloads"
	"github.com/tikhonp/shelf/internal/platform/config"
	"github.com/tikhonp/shelf/internal/platform/hub"
	"github.com/tikhonp/shelf/internal/platform/module"
	"github.com/tikhonp/shelf/internal/source"
	"golang.org/x/time/rate"
)

const (
	Name           = "telegram"
	EditEvery      = 5 * time.Second
	lookupWait     = 10 * time.Second
	SearchWait     = 10 * time.Second
	notifyWait     = time.Minute
	searchLimit    = 5
	connectWait    = 5 * time.Second
	connectWaitMax = 5 * time.Minute
	pollTimeout    = time.Minute
	pollGrace      = 2 * time.Minute
	maxText        = 4096
	maxCaption     = 1024
)

var (
	allowedUpdates  = tgbot.AllowedUpdates{models.AllowedUpdateMessage, models.AllowedUpdateCallbackQuery}
	errNotConnected = errors.New("telegram: the bot is not connected")
)

type Downloads interface {
	Queue(ctx context.Context, r downloads.QueueRequest) (downloads.Download, error)
	Get(ctx context.Context, id int64) (downloads.Detail, error)
	List(ctx context.Context, f downloads.Filter) ([]downloads.Download, error)
	Cancel(ctx context.Context, id int64, by string) error
	Retry(ctx context.Context, id int64, by string) (downloads.Download, error)
	Ahead(ctx context.Context, id int64) (int, error)
	DownloadedAt(ctx context.Context, ref source.Ref) (time.Time, error)
}

var _ Downloads = (*downloads.Service)(nil)

type TG interface {
	SendMessage(ctx context.Context, params *tgbot.SendMessageParams) (*models.Message, error)
	SendPhoto(ctx context.Context, params *tgbot.SendPhotoParams) (*models.Message, error)
	EditMessageText(ctx context.Context, params *tgbot.EditMessageTextParams) (*models.Message, error)
	EditMessageCaption(ctx context.Context, params *tgbot.EditMessageCaptionParams) (*models.Message, error)
	AnswerCallbackQuery(ctx context.Context, params *tgbot.AnswerCallbackQueryParams) (bool, error)
	SetMyCommands(ctx context.Context, params *tgbot.SetMyCommandsParams) (bool, error)
}

var _ TG = (*tgbot.Bot)(nil)

type Module struct {
	Limits     Limits
	EditEvery  time.Duration
	SearchWait time.Duration

	dl         Downloads
	cfg        *config.Config
	hub        *hub.Hub
	log        *slog.Logger
	b          *bot
	handlers   sync.WaitGroup
	pollFailed atomic.Int64
}

func New(dl Downloads) *Module {
	return &Module{Limits: DefaultLimits(), EditEvery: EditEvery, SearchWait: SearchWait, dl: dl}
}

func (*Module) Name() string      { return Name }
func (*Module) Migrations() fs.FS { return nil }

func (m *Module) Init(d module.Deps) error {
	m.cfg, m.hub, m.log = d.Cfg, d.Hub, d.Log
	users := make(map[int64]bool, len(d.Cfg.Telegram.Users))
	for _, id := range d.Cfg.Telegram.Users {
		users[id] = true
	}
	m.b = &bot{
		dl: m.dl, sources: d.Sources, queue: NewQueue(m.Limits, d.Log), users: users,
		public: d.Cfg.PublicURL, tz: cmp.Or(d.Cfg.TZ, time.UTC), log: d.Log,
		lookupWait: lookupWait, searchWait: m.SearchWait,
		confirms: map[msgKey]confirmation{}, claimed: map[msgKey]bool{},
	}
	m.b.ed = newEditor(m.b, m.EditEvery)
	return nil
}

func (m *Module) Enabled() bool { return m.cfg.DownloadsEnabled && m.cfg.Telegram.Enabled() }

func (m *Module) Run(ctx context.Context) error {
	if !m.Enabled() {
		return nil
	}
	client, me, err := m.connect(ctx)
	if err != nil {
		return err
	}
	m.log.Info("telegram: connected", "bot", me.Username, "users", len(m.cfg.Telegram.Users))
	_, err = client.SetMyCommands(ctx, &tgbot.SetMyCommandsParams{Commands: []models.BotCommand{
		{Command: "queue", Description: commandQueue},
		{Command: "help", Description: commandHelp},
	}})
	logError(m.log, "set commands", err)
	wait := m.serve(ctx, client, me)
	client.Start(ctx)
	wait()
	return nil
}

func (m *Module) connect(ctx context.Context) (*tgbot.Bot, *models.BotFullInfo, error) {
	pause := connectWait
	for {
		client, err := newClient(m.cfg, m.dispatch, m.onPollError)
		if err != nil {
			return nil, nil, err
		}
		me, err := client.GetMe(ctx)
		if err == nil {
			return client, me, nil
		}
		if errors.Is(err, tgbot.ErrorUnauthorized) || errors.Is(err, tgbot.ErrorNotFound) {
			return nil, nil, errors.New("telegram: Telegram refuses SHELF_TELEGRAM_TOKEN; the bot is off")
		}
		logError(m.log, "can't reach Telegram", err, "retry_in", pause.String())
		select {
		case <-ctx.Done():
			return nil, nil, ctx.Err()
		case <-time.After(pause):
		}
		pause = min(2*pause, connectWaitMax)
	}
}

func (m *Module) onPollError(err error) {
	m.pollFailed.Store(time.Now().UnixNano())
	logError(m.log, "polling", err)
}

func (m *Module) serve(ctx context.Context, tg TG, me *models.BotFullInfo) func() {
	m.b.setClient(tg, me)
	events, stop := m.hub.Subscribe(downloads.Topic)
	done := make(chan struct{})
	go func() {
		defer close(done)
		m.b.ed.run(ctx, events)
	}()
	return func() {
		<-ctx.Done()
		stop()
		<-done
		m.handlers.Wait()
	}
}

func (m *Module) dispatch(ctx context.Context, _ *tgbot.Bot, u *models.Update) {
	m.handlers.Go(func() { m.b.handle(ctx, u) })
}

func (m *Module) Notify(ctx context.Context, d downloads.Download) error { return m.b.notify(ctx, d) }

func (m *Module) Routes(api *echo.Group) {
	if m.cfg.DownloadsEnabled {
		api.GET("/telegram", m.status)
	}
}

type StatusJSON struct {
	Enabled   bool   `json:"enabled"`
	Connected bool   `json:"connected"`
	Username  string `json:"username"`
	Users     int    `json:"users"`
}

func (m *Module) status(c *echo.Context) error {
	out := StatusJSON{Enabled: m.Enabled(), Users: len(m.cfg.Telegram.Users)}
	if me := m.b.identity(); me != nil {
		out.Username = me.Username
		failed := m.pollFailed.Load()
		out.Connected = failed == 0 || time.Since(time.Unix(0, failed)) > pollGrace
	}
	return c.JSON(http.StatusOK, out)
}

func httpClient(cfg *config.Config) *http.Client {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.Proxy = nil
	if cfg.Telegram.UseProxy && cfg.Proxy != nil {
		t.Proxy = http.ProxyURL(cfg.Proxy)
	}
	return &http.Client{Timeout: pollTimeout, Transport: t}
}

func newClient(cfg *config.Config, handle tgbot.HandlerFunc, onPollError func(error), opts ...tgbot.Option) (*tgbot.Bot, error) {
	return tgbot.New(cfg.Telegram.Token.Reveal(), append([]tgbot.Option{
		tgbot.WithSkipGetMe(),
		tgbot.WithDefaultHandler(handle),
		tgbot.WithErrorsHandler(onPollError),
		tgbot.WithAllowedUpdates(allowedUpdates),
		tgbot.WithWorkers(1),
		tgbot.WithNotAsyncHandlers(),
		tgbot.WithHTTPClient(pollTimeout, httpClient(cfg)),
	}, opts...)...)
}

func retryAfter(err error) (time.Duration, bool) {
	var tooMany *tgbot.TooManyRequestsError
	if !errors.As(err, &tooMany) {
		return 0, false
	}
	return time.Duration(max(tooMany.RetryAfter, 1)) * time.Second, true
}

func isNotModified(err error) bool {
	return errors.Is(err, tgbot.ErrorBadRequest) && strings.Contains(err.Error(), "message is not modified")
}

func logError(log *slog.Logger, what string, err error, args ...any) {
	if err == nil || errors.Is(err, context.Canceled) {
		return
	}
	log.Warn("telegram: "+what, append(args, "error", err)...)
}

// Limits configures the send queue's token buckets.
type Limits struct {
	PerChat      rate.Limit
	PerChatBurst int
	Global       rate.Limit
	GlobalBurst  int
	MaxAttempts  int
}

func DefaultLimits() Limits {
	return Limits{PerChat: rate.Every(3 * time.Second), PerChatBurst: 3, Global: 30, GlobalBurst: 30, MaxAttempts: 5}
}

// Queue serializes Bot API calls per chat under per-chat and global token buckets with 429 retry.
type Queue struct {
	limits Limits
	global *rate.Limiter
	log    *slog.Logger
	mu     sync.Mutex
	chats  map[int64]*chatQueue
}

type chatQueue struct {
	limiter *rate.Limiter
	jobs    []*job
	running bool
}

type job struct {
	ctx  context.Context
	fn   func(ctx context.Context) error
	done chan error
}

func NewQueue(limits Limits, log *slog.Logger) *Queue {
	return &Queue{limits: limits, global: rate.NewLimiter(limits.Global, limits.GlobalBurst), log: log, chats: map[int64]*chatQueue{}}
}

func (q *Queue) Do(ctx context.Context, chatID int64, fn func(ctx context.Context) error) error {
	j := &job{ctx: ctx, fn: fn, done: make(chan error, 1)}
	q.mu.Lock()
	cq := q.chats[chatID]
	if cq == nil {
		cq = &chatQueue{limiter: rate.NewLimiter(q.limits.PerChat, q.limits.PerChatBurst)}
		q.chats[chatID] = cq
	}
	cq.jobs = append(cq.jobs, j)
	if !cq.running {
		cq.running = true
		go q.work(chatID, cq)
	}
	q.mu.Unlock()

	select {
	case err := <-j.done:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (q *Queue) work(chatID int64, cq *chatQueue) {
	for {
		q.mu.Lock()
		if len(cq.jobs) == 0 {
			cq.running = false
			q.mu.Unlock()
			return
		}
		j := cq.jobs[0]
		cq.jobs[0] = nil
		cq.jobs = cq.jobs[1:]
		q.mu.Unlock()
		j.done <- q.run(chatID, cq, j)
	}
}

func (q *Queue) run(chatID int64, cq *chatQueue, j *job) error {
	for attempt := 1; ; attempt++ {
		if err := cq.limiter.Wait(j.ctx); err != nil {
			return err
		}
		if err := q.global.Wait(j.ctx); err != nil {
			return err
		}
		err := j.fn(j.ctx)
		wait, limited := retryAfter(err)
		if !limited || attempt >= q.limits.MaxAttempts {
			return err
		}
		q.log.Warn("telegram rate limited", "chat_id", chatID, "retry_after", wait.String(), "attempt", attempt)
		select {
		case <-time.After(wait):
		case <-j.ctx.Done():
			return j.ctx.Err()
		}
	}
}

type bot struct {
	dl                     Downloads
	sources                *source.Registry
	queue                  *Queue
	ed                     *editor
	users                  map[int64]bool
	public                 *url.URL
	tz                     *time.Location
	log                    *slog.Logger
	lookupWait, searchWait time.Duration

	mu       sync.Mutex
	tg       TG
	me       *models.BotFullInfo
	confirms map[msgKey]confirmation
	claimed  map[msgKey]bool
}

func (b *bot) setClient(tg TG, me *models.BotFullInfo) {
	b.mu.Lock()
	b.tg, b.me = tg, me
	b.mu.Unlock()
}

func (b *bot) client() TG {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.tg
}

func (b *bot) identity() *models.BotFullInfo {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.me
}

func (b *bot) allowed(userID int64) bool { return b.users[userID] }
func actor(u models.User) string         { return downloads.OriginTelegram + ":" + itoa(u.ID) }

func (b *bot) handle(ctx context.Context, u *models.Update) {
	if b.client() == nil {
		return
	}
	switch {
	case u.Message != nil:
		b.handleMessage(ctx, u.Message)
	case u.CallbackQuery != nil:
		b.handleCallback(ctx, u.CallbackQuery)
	}
}

func (b *bot) handleMessage(ctx context.Context, msg *models.Message) {
	if msg.From == nil {
		return
	}
	if !b.allowed(msg.From.ID) {
		b.reply(ctx, msg, textPrivate, nil)
		return
	}
	text := cmp.Or(strings.TrimSpace(msg.Text), strings.TrimSpace(msg.Caption))
	if cmd, ok := command(text); ok {
		if cmd == "queue" {
			b.listQueue(ctx, msg)
		} else {
			b.reply(ctx, msg, textHelp, nil)
		}
		return
	}
	if ls := links(msg); len(ls) > 0 {
		b.handleLinks(ctx, msg, ls)
		return
	}
	if text == "" {
		b.reply(ctx, msg, textHelp, nil)
		return
	}
	b.search(ctx, msg, text)
}

func command(text string) (string, bool) {
	if !strings.HasPrefix(text, "/") {
		return "", false
	}
	name, _, _ := strings.Cut(strings.Fields(text)[0][1:], "@")
	return strings.ToLower(name), true
}

func (b *bot) send(ctx context.Context, chatID int64, replyTo int, text string, kb *models.InlineKeyboardMarkup) (*models.Message, error) {
	p := &tgbot.SendMessageParams{ChatID: chatID, Text: cut(text, maxText), LinkPreviewOptions: noPreview()}
	if kb != nil {
		p.ReplyMarkup = kb
	}
	if replyTo != 0 {
		p.ReplyParameters = &models.ReplyParameters{MessageID: replyTo, AllowSendingWithoutReply: true}
	}
	var sent *models.Message
	err := b.queue.Do(ctx, chatID, func(ctx context.Context) (err error) {
		sent, err = b.client().SendMessage(ctx, p)
		return err
	})
	return sent, err
}

func (b *bot) reply(ctx context.Context, msg *models.Message, text string, kb *models.InlineKeyboardMarkup) {
	_, err := b.send(ctx, msg.Chat.ID, msg.ID, text, kb)
	logError(b.log, "reply", err, "chat_id", msg.Chat.ID)
}

func (b *bot) answer(ctx context.Context, q *models.CallbackQuery, text string) {
	_, err := b.client().AnswerCallbackQuery(ctx, &tgbot.AnswerCallbackQueryParams{CallbackQueryID: q.ID, Text: text})
	logError(b.log, "answer a button", err)
}

func (b *bot) listQueue(ctx context.Context, msg *models.Message) {
	list, err := b.dl.List(ctx, downloads.Filter{Statuses: []downloads.Status{downloads.Running, downloads.Queued}, Limit: 50})
	if err != nil {
		b.log.Error("telegram: list the queue", "error", err)
		b.reply(ctx, msg, answerBroken, nil)
		return
	}
	if len(list) == 0 {
		b.reply(ctx, msg, textQueueEmpty, nil)
		return
	}
	var running, queued []string
	for i := len(list) - 1; i >= 0; i-- {
		d := list[i]
		if d.Status == downloads.Running {
			running = append(running, b.name(d)+": "+progressLine(d.TracksDone, d.TracksTotal, "track"))
		} else {
			queued = append(queued, b.name(d)+": "+textQueued)
		}
	}
	b.reply(ctx, msg, strings.Join(append(running, queued...), "\n"), nil)
}

func (b *bot) name(d downloads.Download) string {
	switch {
	case d.Title != "" && d.Artist != "" && d.Artist != d.Title:
		return d.Title + ", " + d.Artist
	case d.Title != "":
		return d.Title
	case d.URL != "":
		return d.URL
	}
	return b.sourceName(d.Ref.Source) + " " + string(d.Ref.Kind) + " " + d.Ref.ID
}

func (b *bot) sourceName(id string) string {
	if s, ok := b.sources.Get(id); ok {
		return s.Name()
	}
	return id
}

func cut(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n-1]) + "…"
}

func noPreview() *models.LinkPreviewOptions {
	off := true
	return &models.LinkPreviewOptions{IsDisabled: &off}
}
