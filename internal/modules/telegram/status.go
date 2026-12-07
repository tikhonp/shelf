package telegram

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	tgbot "github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"github.com/tikhonp/shelf/internal/modules/downloads"
	"github.com/tikhonp/shelf/internal/platform/hub"
	"github.com/tikhonp/shelf/internal/source"
)

const (
	textPrivate = "This bot is private."
	textHelp    = `Music Shelf downloads music into the library.

Send a link to an album, track, playlist, artist or label. I queue it and keep one message up to date while it downloads.

Send a few words, such as an album title, and I search albums on every source. Tap a result to download it.

/queue lists what is downloading and what waits.`

	textUnsupported = source.RefusedLinkText
	textQueueEmpty  = "Nothing is downloading or waiting."
	textDismissed   = "Nothing was queued."
	textNoSearch    = "No source in Shelf can search right now."
	textSearchDown  = "Search is not working right now. Try again in a minute."
	textSeeLog      = "Shelf's log says why"

	textQueued      = "Queued"
	textDownloading = "Downloading"
	textCanceled    = "Canceled"
	textFailed      = "Failed"
	textAlready     = "Already downloaded"

	buttonCancel   = "Cancel"
	buttonRetry    = "Retry"
	buttonMissing  = "Fetch missing"
	buttonOpen     = "Open in Shelf"
	buttonAll      = "Download all"
	buttonNotNow   = "Cancel"
	commandQueue   = "What is downloading and what waits"
	commandHelp    = "How to use the bot"
	answerCancel   = "Canceling"
	answerRetry    = "Queued again"
	answerQueued   = "Queued"
	answerEnded    = "This download has already ended."
	answerGone     = "This download is no longer in Shelf."
	answerNotRetry = "Only a failed, partial or canceled download can be retried."
	answerBroken   = "That did not work. Try again."

	maxName  = 200
	maxError = 300
)

func textUnknownLink(names []string) string { return "This link is not from " + orList(names) + "." }
func textNotSetUp(src string) string        { return src + " is not set up in Shelf." }
func textQueueFailed(why string) string     { return "Could not queue this download: " + why }
func textLookupFailed(src string) string {
	return "Could not read this link on " + src + ". Try again later."
}
func textNoSuch(src, kind string) string   { return src + " has no such " + kind + "." }
func textNoAlbums(name string) string      { return name + " has no albums to download." }
func textSearchHeader(query string) string { return `Albums for "` + query + `":` }
func textNothingFound(query string) string { return `Nothing found for "` + query + `".` }
func textQueuedAhead(n int) string         { return textQueued + ", " + strconv.Itoa(n) + " ahead" }
func textProgress(done, total int, noun string) string {
	return fmt.Sprintf("%s, %d of %s", textDownloading, done, count(total, noun))
}
func textNothingToDownload() string    { return "Done: nothing to download" }
func textAlreadyOn(date string) string { return textAlready + " on " + date }

func textConfirm(albums int, name string, label bool) string {
	by := "by"
	if label {
		by = "from"
	}
	return fmt.Sprintf("Download %s %s %s?", count(albums, "album"), by, name)
}

func textDone(parts ...string) string {
	var kept []string
	for _, p := range parts {
		if p != "" {
			kept = append(kept, p)
		}
	}
	if len(kept) == 0 {
		return "Done"
	}
	return "Done: " + strings.Join(kept, ", ")
}

func textPartial(done, total int, noun string, failed, unavailable int) string {
	base := fmt.Sprintf("Done with errors: %d of %s", done, count(total, noun))
	if failed > 0 && unavailable > 0 {
		return fmt.Sprintf("%s (%d failed, %d unavailable)", base, failed, unavailable)
	}
	return base
}

func textIncomplete(done, total int, noun string, unavailable int) string {
	base := fmt.Sprintf("Incomplete: %d of %s", done, count(total, noun))
	if unavailable > 0 {
		return fmt.Sprintf("%s (%d unavailable)", base, unavailable)
	}
	return base
}

func textFailedWith(why string) string {
	if why == "" {
		return textFailed
	}
	return textFailed + ": " + why
}

func count(n int, noun string) string {
	if n == 1 {
		return "1 " + noun
	}
	return strconv.Itoa(n) + " " + noun + "s"
}

func orList(names []string) string {
	switch len(names) {
	case 0:
		return "a known source"
	case 1:
		return names[0]
	}
	return strings.Join(names[:len(names)-1], ", ") + " or " + names[len(names)-1]
}

type statusMsg struct {
	id, chatID             int64
	msgID                  int
	isText                 bool
	title, artist, quality string
	status                 downloads.Status
	lastEdit               time.Time
	busy, again, urgent    bool
	timer                  *time.Timer
	sent                   string
}

type editor struct {
	b      *bot
	every  time.Duration
	edits  sync.WaitGroup
	mu     sync.Mutex
	ctx    context.Context
	closed bool
	msgs   map[int64]*statusMsg
	none   map[int64]bool
}

func newEditor(b *bot, every time.Duration) *editor {
	return &editor{b: b, every: every, ctx: context.Background(), msgs: map[int64]*statusMsg{}, none: map[int64]bool{}}
}

func (e *editor) run(ctx context.Context, events <-chan hub.Event) {
	e.mu.Lock()
	e.ctx = ctx
	e.mu.Unlock()
	defer func() {
		e.mu.Lock()
		e.closed = true
		for _, m := range e.msgs {
			if m.timer != nil {
				m.timer.Stop()
				m.timer = nil
			}
		}
		e.mu.Unlock()
		e.edits.Wait()
	}()
	for {
		select {
		case <-ctx.Done():
			return
		case ev, ok := <-events:
			if !ok {
				return
			}
			if d, ok := ev.Data.(downloads.Event); ok {
				e.onEvent(ctx, d)
			}
		}
	}
}

func (e *editor) onEvent(ctx context.Context, ev downloads.Event) {
	m := e.find(ctx, ev.ID)
	if m == nil {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	change := ev.Status != m.status
	m.status = ev.Status
	if !ev.Status.Final() {
		e.schedule(m, change)
	}
}

func (e *editor) find(ctx context.Context, id int64) *statusMsg {
	e.mu.Lock()
	m, ok := e.msgs[id]
	none := e.none[id]
	e.mu.Unlock()
	if ok {
		return m
	}
	if none {
		return nil
	}
	det, err := e.b.dl.Get(ctx, id)
	if err != nil {
		return nil
	}
	d, ref := det.Download, det.OriginRef
	if d.ParentID != 0 || d.Origin != downloads.OriginTelegram || ref.ChatID == 0 || ref.StatusMessageID == 0 {
		e.mu.Lock()
		e.none[id] = true
		e.mu.Unlock()
		return nil
	}
	if d.Status.Final() {
		return nil
	}
	return e.track(&statusMsg{id: id, chatID: ref.ChatID, msgID: ref.StatusMessageID, isText: ref.StatusIsText})
}

func (e *editor) track(m *statusMsg) *statusMsg {
	e.mu.Lock()
	defer e.mu.Unlock()
	if old, ok := e.msgs[m.id]; ok && old.chatID == m.chatID && old.msgID == m.msgID {
		old.title, old.artist, old.quality = cmp.Or(old.title, m.title), cmp.Or(old.artist, m.artist), cmp.Or(old.quality, m.quality)
		return old
	}
	delete(e.none, m.id)
	e.msgs[m.id] = m
	return m
}

func (e *editor) forget(id int64) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if m, ok := e.msgs[id]; ok && m.timer != nil {
		m.timer.Stop()
		m.timer = nil
	}
	delete(e.msgs, id)
}

func (e *editor) schedule(m *statusMsg, urgent bool) {
	if e.closed {
		return
	}
	if m.busy {
		m.again = true
		m.urgent = m.urgent || urgent
		return
	}
	if wait := e.every - time.Since(m.lastEdit); !urgent && wait > 0 {
		if m.timer == nil {
			m.timer = time.AfterFunc(wait, func() {
				e.mu.Lock()
				defer e.mu.Unlock()
				m.timer = nil
				e.schedule(m, true)
			})
		}
		return
	}
	if m.timer != nil {
		m.timer.Stop()
		m.timer = nil
	}
	m.busy = true
	ctx := e.ctx
	e.edits.Go(func() {
		logError(e.b.log, "edit a status message", e.b.update(ctx, m, false), "download", m.id)
		e.mu.Lock()
		defer e.mu.Unlock()
		m.busy = false
		if m.again {
			urgent := m.urgent
			m.again, m.urgent = false, false
			e.schedule(m, urgent)
		}
	})
}

func (e *editor) names(m *statusMsg) (string, string, string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return m.title, m.artist, m.quality
}

func (e *editor) sentAs(m *statusMsg) string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return m.sent
}

func (e *editor) markSent(m *statusMsg, key string) {
	e.mu.Lock()
	m.sent, m.lastEdit = key, time.Now()
	e.mu.Unlock()
}

func (b *bot) update(ctx context.Context, m *statusMsg, final bool) error {
	return b.queue.Do(ctx, m.chatID, func(ctx context.Context) error {
		det, err := b.dl.Get(ctx, m.id)
		if err != nil {
			return err
		}
		if det.Status.Final() && !final {
			return nil
		}
		text, kb := b.render(ctx, m, det)
		key := text + "\x00" + keyOf(kb)
		if b.ed.sentAs(m) == key {
			return nil
		}
		if err := b.edit(ctx, m, text, kb); err != nil && !isNotModified(err) {
			return err
		}
		b.ed.markSent(m, key)
		return nil
	})
}

func (b *bot) notify(ctx context.Context, d downloads.Download) error {
	if b.client() == nil {
		return errNotConnected
	}
	ref := d.OriginRef
	if ref.ChatID == 0 || ref.StatusMessageID == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, notifyWait)
	defer cancel()
	m := b.ed.track(&statusMsg{id: d.ID, chatID: ref.ChatID, msgID: ref.StatusMessageID, isText: ref.StatusIsText})
	if err := b.update(ctx, m, true); err != nil {
		return err
	}
	b.ed.forget(d.ID)
	return nil
}

func (b *bot) edit(ctx context.Context, m *statusMsg, text string, kb *models.InlineKeyboardMarkup) error {
	if m.isText {
		_, err := b.client().EditMessageText(ctx, &tgbot.EditMessageTextParams{
			ChatID: m.chatID, MessageID: m.msgID, Text: text, ReplyMarkup: kb, LinkPreviewOptions: noPreview(),
		})
		return err
	}
	_, err := b.client().EditMessageCaption(ctx, &tgbot.EditMessageCaptionParams{
		ChatID: m.chatID, MessageID: m.msgID, Caption: text, ReplyMarkup: kb,
	})
	return err
}

func (b *bot) editTo(ctx context.Context, chatID int64, msgID int, isText bool, text string, kb *models.InlineKeyboardMarkup) {
	m := &statusMsg{chatID: chatID, msgID: msgID, isText: isText}
	err := b.queue.Do(ctx, chatID, func(ctx context.Context) error {
		if err := b.edit(ctx, m, text, kb); !isNotModified(err) {
			return err
		}
		return nil
	})
	logError(b.log, "edit a message", err, "chat_id", chatID)
}

func (b *bot) sendStatus(ctx context.Context, chatID int64, replyTo int, cover, text string, kb *models.InlineKeyboardMarkup) (msgID int, isText bool, err error) {
	var reply *models.ReplyParameters
	if replyTo != 0 {
		reply = &models.ReplyParameters{MessageID: replyTo, AllowSendingWithoutReply: true}
	}
	err = b.queue.Do(ctx, chatID, func(ctx context.Context) error {
		if cover != "" {
			p := &tgbot.SendPhotoParams{ChatID: chatID, Photo: &models.InputFileString{Data: cover}, Caption: text, ReplyParameters: reply}
			if kb != nil {
				p.ReplyMarkup = kb
			}
			msg, err := b.client().SendPhoto(ctx, p)
			if err == nil {
				msgID, isText = msg.ID, false
				return nil
			}
			if _, limited := retryAfter(err); limited || ctx.Err() != nil {
				return err
			}
			logError(b.log, "send a cover", err, "chat_id", chatID)
			cover = ""
		}
		p := &tgbot.SendMessageParams{ChatID: chatID, Text: text, ReplyParameters: reply, LinkPreviewOptions: noPreview()}
		if kb != nil {
			p.ReplyMarkup = kb
		}
		msg, err := b.client().SendMessage(ctx, p)
		if err != nil {
			return err
		}
		msgID, isText = msg.ID, true
		return nil
	})
	return msgID, isText, err
}

func (b *bot) render(ctx context.Context, m *statusMsg, det downloads.Detail) (string, *models.InlineKeyboardMarkup) {
	v := view{det: det, source: b.sourceName(det.Ref.Source), tz: b.tz, public: b.public}
	v.title, v.artist, v.quality = b.ed.names(m)
	switch det.Status {
	case downloads.Queued:
		v.ahead, _ = b.dl.Ahead(ctx, det.ID)
	case downloads.Skipped:
		v.since, _ = b.dl.DownloadedAt(ctx, det.Ref)
	}
	return v.text(), v.keyboard()
}

type view struct {
	det                    downloads.Detail
	title, artist, quality string
	source                 string
	ahead                  int
	since                  time.Time
	tz                     *time.Location
	public                 *url.URL
}

func (v view) text() string {
	d := v.det
	title := cmp.Or(d.Title, v.title, d.URL, v.source+" "+string(d.Ref.Kind)+" "+d.Ref.ID)
	lines := []string{cut(title, maxName)}
	if artist := cmp.Or(d.Artist, v.artist); artist != "" && artist != title {
		lines = append(lines, cut(artist, maxName))
	}
	src := v.source
	if v.quality != "" && !d.Ref.Kind.Collection() {
		src += ", " + v.quality
	}
	lines = append(lines, src, "", v.state())
	return cut(strings.Join(lines, "\n"), maxCaption)
}

func (v view) state() string {
	d := v.det
	noun, done, total := "track", d.TracksDone, d.TracksTotal
	if d.Ref.Kind.Collection() {
		noun, total, done = "album", len(v.det.Children), 0
		for _, c := range v.det.Children {
			if c.Status == downloads.Done || c.Status == downloads.Skipped {
				done++
			}
		}
	}
	switch d.Status {
	case downloads.Queued:
		if v.ahead > 0 {
			return textQueuedAhead(v.ahead)
		}
		return textQueued
	case downloads.Running:
		return progressLine(done, total, noun)
	case downloads.Done:
		if d.Ref.Kind.Collection() {
			if total == 0 {
				return textNothingToDownload()
			}
			return textDone(count(total, noun), size(d.Bytes))
		}
		return textDone(count(done, noun), delivered(v.det.Tracks).Words(), size(d.Bytes))
	case downloads.Partial:
		if d.Ref.Kind.Collection() {
			if collectionIncompleteOnly(d.Download, v.det.Children) {
				return textIncomplete(done, total, noun, 0)
			}
			return textPartial(done, total, noun, 0, 0)
		}
		if d.Error == "" && d.TracksFailed == 0 && d.TracksUnavailable > 0 {
			return textIncomplete(done, total, noun, d.TracksUnavailable)
		}
		return textPartial(done, total, noun, d.TracksFailed, d.TracksUnavailable)
	case downloads.Failed:
		return textFailedWith(cut(d.Error, maxError))
	case downloads.Canceled:
		return textCanceled
	case downloads.Skipped:
		if v.since.IsZero() {
			return textAlready
		}
		return textAlreadyOn(v.since.In(v.tz).Format("2 Jan 2006"))
	}
	return string(d.Status)
}

func collectionIncompleteOnly(d downloads.Download, children []downloads.Download) bool {
	if d.Error != "" || d.TracksFailed != 0 || d.TracksUnavailable <= 0 || len(children) == 0 {
		return false
	}
	hasIncomplete := false
	for _, c := range children {
		switch c.Status {
		case downloads.Done, downloads.Skipped:
		case downloads.Partial:
			if c.Error != "" || c.TracksFailed != 0 || c.TracksUnavailable <= 0 {
				return false
			}
			hasIncomplete = true
		default:
			return false
		}
	}
	return hasIncomplete
}

func progressLine(done, total int, noun string) string {
	if total == 0 {
		return textDownloading
	}
	return textProgress(done, total, noun)
}

func (v view) keyboard() *models.InlineKeyboardMarkup {
	d := v.det
	var row []models.InlineKeyboardButton
	switch d.Status {
	case downloads.Queued, downloads.Running:
		row = append(row, callbackButton(buttonCancel, dataCancel+itoa(d.ID)))
	case downloads.Partial, downloads.Failed, downloads.Canceled:
		row = append(row, callbackButton(buttonRetry, dataRetry+itoa(d.ID)))
	case downloads.Skipped:
		row = append(row, callbackButton(buttonMissing, dataMissing+itoa(d.ID)))
	}
	if d.Status != downloads.Canceled && v.public != nil {
		row = append(row, models.InlineKeyboardButton{
			Text: buttonOpen,
			URL:  strings.TrimRight(v.public.String(), "/") + "/downloads/" + itoa(d.ID),
		})
	}
	return keyboard(row)
}

func delivered(tracks []downloads.Track) source.Quality {
	var best source.Quality
	for _, t := range tracks {
		q := source.Quality{Codec: t.Codec, BitDepth: t.BitDepth, SampleRate: t.SampleRate}
		if (t.Status == "done" || t.Status == "skipped") && q.Better(best) {
			best = q
		}
	}
	return best
}

func size(n int64) string {
	if n <= 0 {
		return ""
	}
	units := []string{"B", "KB", "MB", "GB", "TB"}
	v, i := float64(n), 0
	for v >= 1000 && i < len(units)-1 {
		v /= 1000
		i++
	}
	prec := 0
	if v < 10 && i > 0 {
		prec = 1
	}
	return strconv.FormatFloat(v, 'f', prec, 64) + " " + units[i]
}

func keyOf(kb *models.InlineKeyboardMarkup) string {
	b, _ := json.Marshal(kb)
	return string(b)
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }
