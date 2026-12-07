package telegram

import (
	"cmp"
	"context"
	"errors"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf16"

	"github.com/go-telegram/bot/models"
	"github.com/tikhonp/shelf/internal/modules/downloads"
	"github.com/tikhonp/shelf/internal/source"
)

const (
	maxQuery    = 200
	maxButton   = 120
	maxConfirms = 100
	maxClaimed  = 1000
	maxData     = 64

	dataCancel  = "c:"
	dataRetry   = "r:"
	dataMissing = "f:"
	dataQueue   = "q:"
	dataAll     = "a:"
	dataDismiss = "x"
)

var linkPattern = regexp.MustCompile(`https?://[^\s<>"'«»]+`)

func links(msg *models.Message) []string {
	text, entities := msg.Text, msg.Entities
	if text == "" {
		text, entities = msg.Caption, msg.CaptionEntities
	}
	var out []string
	seen := map[string]bool{}
	add := func(s string) {
		if s != "" && !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	units := utf16.Encode([]rune(text))
	for _, e := range entities {
		switch e.Type {
		case models.MessageEntityTypeURL:
			if e.Offset < 0 || e.Length <= 0 || e.Offset+e.Length > len(units) {
				continue
			}
			s := string(utf16.Decode(units[e.Offset : e.Offset+e.Length]))
			if !strings.Contains(s, "://") {
				s = "https://" + s
			}
			add(s)
		case models.MessageEntityTypeTextLink:
			add(e.URL)
		}
	}
	for _, s := range linkPattern.FindAllString(text, -1) {
		add(strings.TrimRight(s, ".,;:!?)]}"))
	}
	return out
}

type origin struct {
	chatID    int64
	user      models.User
	requestID int
}

func (o origin) ref(msgID int, isText bool) downloads.OriginRef {
	return downloads.OriginRef{
		ChatID: o.chatID, RequestMessageID: o.requestID, StatusMessageID: msgID,
		StatusIsText: isText, UserID: o.user.ID, Username: o.user.Username,
	}
}

func (b *bot) handleLinks(ctx context.Context, msg *models.Message, raws []string) {
	o := origin{chatID: msg.Chat.ID, user: *msg.From, requestID: msg.ID}
	seen := map[source.Ref]bool{}
	for _, raw := range raws {
		ref, src, ok := b.sources.ParseLink(raw)
		if !ok {
			if _, refused := b.sources.RefusedLink(raw); refused {
				b.reply(ctx, msg, textUnsupported, nil)
			} else {
				b.reply(ctx, msg, textUnknownLink(b.linkSources()), nil)
			}
			continue
		}
		if seen[ref] {
			continue
		}
		seen[ref] = true
		if !source.IsEnabled(src) {
			b.reply(ctx, msg, textNotSetUp(src.Name()), nil)
			continue
		}
		if ref.Kind.Collection() {
			b.confirm(ctx, o, raw, ref, src)
		} else {
			b.queueItem(ctx, o, itemRequest{ref: ref, src: src, url: raw})
		}
	}
}

func (b *bot) linkSources() []string {
	var names []string
	for _, s := range b.sources.All() {
		if _, ok := s.(source.LinkParser); ok {
			names = append(names, s.Name())
		}
	}
	return names
}

type itemRequest struct {
	ref         source.Ref
	src         source.Source
	url, format string
	force       bool
	reuse       *statusMsg
}

func (b *bot) queueItem(ctx context.Context, o origin, r itemRequest) {
	m := r.reuse
	if m == nil {
		m = &statusMsg{chatID: o.chatID}
		cover := ""
		if it := b.lookup(ctx, r.src, r.ref); it != nil {
			m.title, m.artist, m.quality, cover = it.Title, it.Artist, it.Quality.Badge, it.CoverURL
		}
		v := view{
			det:   downloads.Detail{Download: downloads.Download{Ref: r.ref, URL: r.url, Status: downloads.Queued}},
			title: m.title, artist: m.artist, quality: m.quality, source: r.src.Name(), tz: b.tz,
		}
		var err error
		if m.msgID, m.isText, err = b.sendStatus(ctx, o.chatID, o.requestID, cover, v.text(), nil); err != nil {
			logError(b.log, "send a status message", err, "chat_id", o.chatID)
			return
		}
	}
	d, err := b.dl.Queue(ctx, downloads.QueueRequest{
		Ref: r.ref, URL: r.url, Format: r.format, Force: r.force,
		Origin: downloads.OriginTelegram, OriginRef: o.ref(m.msgID, m.isText),
	})
	if err != nil {
		b.log.Warn("telegram: queue", "ref", r.ref.String(), "error", err)
		b.editTo(ctx, o.chatID, m.msgID, m.isText, textQueueFailed(queueError(err)), keyboard())
		return
	}
	m.id, m.status = d.ID, d.Status
	m = b.ed.track(m)
	logError(b.log, "edit a status message", b.update(ctx, m, d.Status == downloads.Skipped), "download", d.ID)
}

func queueError(err error) string {
	for _, known := range []error{downloads.ErrUnknownLink, downloads.ErrUnknownSource, downloads.ErrUnknownFormat, downloads.ErrBadRequest} {
		if errors.Is(err, known) {
			return strings.TrimPrefix(err.Error(), "downloads: ")
		}
	}
	return textSeeLog
}

func (b *bot) lookup(ctx context.Context, src source.Source, ref source.Ref) *source.Item {
	res, ok := src.(source.Resolver)
	if !ok {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, b.lookupWait)
	defer cancel()
	it, err := res.Item(ctx, ref)
	if err != nil {
		if !errors.Is(err, source.ErrNotFound) {
			b.log.Warn("telegram: look up", "ref", ref.String(), "error", err)
		}
		return nil
	}
	return &it
}

type msgKey struct {
	chatID int64
	msgID  int
}

type confirmation struct{ title, artist string }

func (b *bot) confirm(ctx context.Context, o origin, raw string, ref source.Ref, src source.Source) {
	msg := &models.Message{ID: o.requestID, Chat: models.Chat{ID: o.chatID}}
	res, ok := src.(source.Resolver)
	if !ok {
		b.reply(ctx, msg, textLookupFailed(src.Name()), nil)
		return
	}
	lctx, cancel := context.WithTimeout(ctx, b.lookupWait)
	it, err := res.Item(lctx, ref)
	cancel()
	if errors.Is(err, source.ErrNotFound) {
		b.reply(ctx, msg, textNoSuch(src.Name(), string(ref.Kind)), nil)
		return
	}
	if err != nil {
		b.log.Warn("telegram: look up", "ref", ref.String(), "error", err)
		b.reply(ctx, msg, textLookupFailed(src.Name()), nil)
		return
	}
	n := albumCount(it)
	if n == 0 {
		b.reply(ctx, msg, textNoAlbums(cmp.Or(it.Title, raw)), nil)
		return
	}
	data := dataAll + ref.String()
	if len(data) > maxData {
		b.log.Warn("telegram: an item ID too long for a button", "ref", ref.String())
		b.reply(ctx, msg, answerBroken, nil)
		return
	}
	row := []models.InlineKeyboardButton{callbackButton(buttonAll, data)}
	if b.public != nil {
		row = append(row, models.InlineKeyboardButton{
			Text: buttonOpen,
			URL:  strings.TrimRight(b.public.String(), "/") + "/search?q=" + url.QueryEscape(raw),
		})
	}
	row = append(row, callbackButton(buttonNotNow, dataDismiss))
	text := cut(textConfirm(n, cmp.Or(it.Title, raw), ref.Kind == source.KindLabel), maxCaption)
	msgID, _, err := b.sendStatus(ctx, o.chatID, o.requestID, it.CoverURL, text, keyboard(row))
	if err != nil {
		logError(b.log, "send a confirmation", err, "chat_id", o.chatID)
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.confirms) >= maxConfirms {
		for k := range b.confirms {
			delete(b.confirms, k)
			break
		}
	}
	b.confirms[msgKey{o.chatID, msgID}] = confirmation{title: it.Title, artist: it.Artist}
}

func (b *bot) takeConfirmation(k msgKey) confirmation {
	b.mu.Lock()
	defer b.mu.Unlock()
	c := b.confirms[k]
	delete(b.confirms, k)
	return c
}

func (b *bot) claim(k msgKey) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.claimed[k] {
		return false
	}
	if len(b.claimed) >= maxClaimed {
		clear(b.claimed)
	}
	b.claimed[k] = true
	return true
}

func albumCount(it source.Item) int {
	seen := map[string]bool{}
	for _, sec := range it.Sections {
		for _, x := range sec.Items {
			if !x.Ref.Kind.Collection() {
				seen[x.Ref.ID] = true
			}
		}
	}
	return len(seen)
}

func (b *bot) search(ctx context.Context, msg *models.Message, text string) {
	query := cut(strings.Join(strings.Fields(text), " "), maxQuery)
	var searchers []source.Source
	for _, s := range b.sources.All() {
		if sr, ok := s.(source.Searcher); ok && source.IsEnabled(s) && slices.Contains(sr.SearchKinds(), source.KindAlbum) {
			searchers = append(searchers, s)
		}
	}
	if len(searchers) == 0 {
		b.reply(ctx, msg, textNoSearch, nil)
		return
	}
	sctx, cancel := context.WithTimeout(ctx, b.searchWait)
	defer cancel()
	type result struct {
		i     int
		items []source.Item
		err   error
	}
	results := make(chan result, len(searchers))
	for i, s := range searchers {
		go func() {
			page, err := s.(source.Searcher).Search(sctx, source.Query{Kind: source.KindAlbum, Text: query, Limit: searchLimit})
			results <- result{i, page.Items, err}
		}()
	}
	found := make([][]source.Item, len(searchers))
	answered := 0
collect:
	for range searchers {
		select {
		case r := <-results:
			if r.err != nil {
				b.log.Warn("telegram: search", "source", searchers[r.i].ID(), "error", r.err)
				continue
			}
			answered++
			found[r.i] = r.items[:min(len(r.items), searchLimit)]
		case <-sctx.Done():
			b.log.Warn("telegram: a search took too long", "query_runes", len([]rune(query)))
			break collect
		}
	}
	if answered == 0 {
		b.reply(ctx, msg, textSearchDown, nil)
		return
	}
	var rows [][]models.InlineKeyboardButton
	for i, items := range found {
		for _, it := range items {
			it.Ref.Source = cmp.Or(it.Ref.Source, searchers[i].ID())
			data := dataQueue + it.Ref.String()
			if len(data) > maxData {
				b.log.Warn("telegram: an item ID too long for a button", "ref", it.Ref.String())
				continue
			}
			rows = append(rows, []models.InlineKeyboardButton{callbackButton(albumLabel(it, searchers[i].Name()), data)})
		}
	}
	if len(rows) == 0 {
		b.reply(ctx, msg, textNothingFound(query), nil)
		return
	}
	b.reply(ctx, msg, textSearchHeader(query), keyboard(rows...))
}

func albumLabel(it source.Item, sourceName string) string {
	title := it.Title
	if it.Version != "" {
		title += " (" + it.Version + ")"
	}
	parts := []string{title}
	if it.Artist != "" {
		parts = append(parts, it.Artist)
	}
	if it.Year > 0 {
		parts = append(parts, strconv.Itoa(it.Year))
	}
	parts = append(parts, strings.TrimSpace(sourceName+" "+it.Quality.Badge))
	return cut(strings.Join(parts, ", "), maxButton)
}

func callbackButton(text, data string) models.InlineKeyboardButton {
	return models.InlineKeyboardButton{Text: text, CallbackData: data}
}

func keyboard(rows ...[]models.InlineKeyboardButton) *models.InlineKeyboardMarkup {
	kb := &models.InlineKeyboardMarkup{InlineKeyboard: [][]models.InlineKeyboardButton{}}
	for _, r := range rows {
		if len(r) > 0 {
			kb.InlineKeyboard = append(kb.InlineKeyboard, r)
		}
	}
	return kb
}

func (b *bot) handleCallback(ctx context.Context, q *models.CallbackQuery) {
	if !b.allowed(q.From.ID) {
		b.answer(ctx, q, textPrivate)
		return
	}
	kind, rest, _ := strings.Cut(q.Data, ":")
	switch kind + ":" {
	case dataCancel:
		b.cancel(ctx, q, rest)
	case dataRetry:
		b.retry(ctx, q, rest)
	case dataMissing:
		b.again(ctx, q, rest)
	case dataQueue:
		b.queueFromSearch(ctx, q, rest)
	case dataAll:
		b.queueAll(ctx, q, rest)
	case dataDismiss + ":":
		b.dismiss(ctx, q)
	default:
		b.answer(ctx, q, "")
	}
}

func tapped(q *models.CallbackQuery) (*models.Message, int64) {
	if m := q.Message.Message; m != nil {
		return m, m.Chat.ID
	}
	if m := q.Message.InaccessibleMessage; m != nil {
		return nil, m.Chat.ID
	}
	return nil, q.From.ID
}

func downloadID(s string) (int64, bool) {
	id, err := strconv.ParseInt(s, 10, 64)
	return id, err == nil && id > 0
}

func (b *bot) cancel(ctx context.Context, q *models.CallbackQuery, arg string) {
	id, ok := downloadID(arg)
	if !ok {
		b.answer(ctx, q, answerBroken)
		return
	}
	err := b.dl.Cancel(ctx, id, actor(q.From))
	switch {
	case err == nil:
		b.answer(ctx, q, answerCancel)
	case errors.Is(err, downloads.ErrNotActive):
		b.answer(ctx, q, answerEnded)
	case errors.Is(err, downloads.ErrNotFound):
		b.answer(ctx, q, answerGone)
	default:
		b.log.Error("telegram: cancel", "download", id, "error", err)
		b.answer(ctx, q, answerBroken)
	}
}

func (b *bot) retry(ctx context.Context, q *models.CallbackQuery, arg string) {
	id, ok := downloadID(arg)
	if !ok {
		b.answer(ctx, q, answerBroken)
		return
	}
	d, err := b.dl.Retry(ctx, id, actor(q.From))
	switch {
	case err == nil:
	case errors.Is(err, downloads.ErrNotRetryable):
		b.answer(ctx, q, answerNotRetry)
		return
	case errors.Is(err, downloads.ErrNotFound):
		b.answer(ctx, q, answerGone)
		return
	default:
		b.log.Error("telegram: retry", "download", id, "error", err)
		b.answer(ctx, q, answerBroken)
		return
	}
	b.answer(ctx, q, answerRetry)
	ref := d.OriginRef
	if ref.ChatID == 0 || ref.StatusMessageID == 0 {
		return
	}
	m := b.ed.track(&statusMsg{id: d.ID, chatID: ref.ChatID, msgID: ref.StatusMessageID, isText: ref.StatusIsText})
	logError(b.log, "edit a status message", b.update(ctx, m, false), "download", d.ID)
}

func (b *bot) again(ctx context.Context, q *models.CallbackQuery, arg string) {
	id, ok := downloadID(arg)
	if !ok {
		b.answer(ctx, q, answerBroken)
		return
	}
	det, err := b.dl.Get(ctx, id)
	if errors.Is(err, downloads.ErrNotFound) {
		b.answer(ctx, q, answerGone)
		return
	}
	if err != nil {
		b.log.Error("telegram: read a download", "download", id, "error", err)
		b.answer(ctx, q, answerBroken)
		return
	}
	src, ok := b.enabled(ctx, q, det.Ref.Source)
	if !ok {
		return
	}
	b.answer(ctx, q, answerQueued)
	msg, chatID := tapped(q)
	o := origin{chatID: chatID, user: q.From, requestID: det.OriginRef.RequestMessageID}
	r := itemRequest{ref: det.Ref, src: src, url: det.URL, format: det.Format, force: true}
	if msg != nil {
		if !b.claim(msgKey{chatID, msg.ID}) {
			return
		}
		r.reuse = &statusMsg{chatID: chatID, msgID: msg.ID, isText: len(msg.Photo) == 0, title: det.Title, artist: det.Artist}
	}
	b.queueItem(ctx, o, r)
}

func (b *bot) queueFromSearch(ctx context.Context, q *models.CallbackQuery, arg string) {
	ref, err := source.ParseRef(arg)
	if err != nil {
		b.answer(ctx, q, answerBroken)
		return
	}
	src, ok := b.enabled(ctx, q, ref.Source)
	if !ok {
		return
	}
	b.answer(ctx, q, answerQueued)
	msg, chatID := tapped(q)
	o := origin{chatID: chatID, user: q.From}
	if msg != nil {
		o.requestID = msg.ID
	}
	b.queueItem(ctx, o, itemRequest{ref: ref, src: src})
}

func (b *bot) queueAll(ctx context.Context, q *models.CallbackQuery, arg string) {
	ref, err := source.ParseRef(arg)
	if err != nil || !ref.Kind.Collection() {
		b.answer(ctx, q, answerBroken)
		return
	}
	src, ok := b.enabled(ctx, q, ref.Source)
	if !ok {
		return
	}
	b.answer(ctx, q, answerQueued)
	msg, chatID := tapped(q)
	o := origin{chatID: chatID, user: q.From}
	r := itemRequest{ref: ref, src: src}
	if msg != nil {
		if !b.claim(msgKey{chatID, msg.ID}) {
			return
		}
		c := b.takeConfirmation(msgKey{chatID, msg.ID})
		r.reuse = &statusMsg{chatID: chatID, msgID: msg.ID, isText: len(msg.Photo) == 0, title: c.title, artist: c.artist}
		if msg.ReplyToMessage != nil {
			o.requestID = msg.ReplyToMessage.ID
		}
	}
	b.queueItem(ctx, o, r)
}

func (b *bot) dismiss(ctx context.Context, q *models.CallbackQuery) {
	b.answer(ctx, q, "")
	msg, chatID := tapped(q)
	if msg == nil {
		return
	}
	b.takeConfirmation(msgKey{chatID, msg.ID})
	b.editTo(ctx, chatID, msg.ID, len(msg.Photo) == 0, textDismissed, keyboard())
}

func (b *bot) enabled(ctx context.Context, q *models.CallbackQuery, id string) (source.Source, bool) {
	s, ok := b.sources.Get(id)
	if !ok {
		b.answer(ctx, q, answerBroken)
		return nil, false
	}
	if !source.IsEnabled(s) {
		b.answer(ctx, q, textNotSetUp(s.Name()))
		return nil, false
	}
	return s, true
}
