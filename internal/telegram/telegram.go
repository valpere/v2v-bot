// Package telegram is the transport layer: a long-poll getUpdates loop that
// yields normalised Update values, plus file download and the three send
// calls the bot needs. It holds no command, session, or dialogue logic
// (that lives in the engine).
package telegram

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
)

// Update is one inbound message, reduced to what the bot acts on. For a
// regular message, exactly one of Text / VoiceFileID is set and CallbackID
// is empty. For an inline-keyboard tap, CallbackID is set (CallbackData may
// itself be empty — Telegram allows a button with no payload) and Text /
// VoiceFileID are empty.
type Update struct {
	ChatID       int64
	Text         string // empty for a voice-only message
	VoiceFileID  string // empty for a text message
	VoiceSeconds int    // voice note duration as reported by Telegram; 0 = unknown
	VoiceBytes   int64  // voice note size as reported by Telegram; 0 = unknown
	IsStart      bool   // the message is the /start command
	StartParam   string // the /start payload (a deep link), when well-formed; empty otherwise

	Username  string // the sender (message.from / callback_query.from); empty when unknown
	FirstName string

	CallbackData string // an inline-keyboard tap's payload; empty for anything else
	CallbackID   string // that tap's callback query id — AnswerCallback needs it

	PreCheckout *PreCheckout // a pre_checkout_query: the payer is about to pay; answer within 10 s
	Payment     *Payment     // a successful_payment service message
}

// PreCheckout is Telegram's last-chance question before it takes the money.
type PreCheckout struct {
	ID       string // AnswerPreCheckout needs it
	OrderID  string // the invoice payload
	Currency string
	Stars    int // total_amount; for XTR one unit is one Star
}

// Payment is a completed payment.
type Payment struct {
	OrderID  string
	Currency string
	Stars    int
	ChargeID string // telegram_payment_charge_id — what a refund needs
}

// Button is one inline-keyboard button: Label is what the user sees, Data is
// the payload echoed back on Update.CallbackData when tapped.
type Button struct {
	Label string
	Data  string
}

// Client is the transport contract the adapter depends on.
type Client interface {
	// Updates starts long-polling and returns a channel of normalised
	// updates. The channel closes when ctx is cancelled.
	Updates(ctx context.Context) (<-chan Update, error)
	// DownloadVoice fetches a voice file to a temp .ogg path; the caller
	// deletes it after use.
	DownloadVoice(ctx context.Context, fileID string) (oggPath string, err error)
	// SendVoice sends an OGG/Opus voice message — never with a caption.
	SendVoice(ctx context.Context, chatID int64, ogg []byte) error
	// SendText sends a plain text message.
	SendText(ctx context.Context, chatID int64, text string) error
	// SendTextKeyboard sends a plain text message with a reply keyboard: one
	// button per row, a tap sends its label as an ordinary message.
	SendTextKeyboard(ctx context.Context, chatID int64, text string, replies []string) error
	// SendRecordingAction shows the "recording voice" chat action
	// (server-side it lasts ~5s, so the adapter re-sends it on a ticker).
	SendRecordingAction(ctx context.Context, chatID int64) error
	// SendButtons sends text with an inline keyboard, one button per row
	// (a handful of topics never needs a denser layout).
	SendButtons(ctx context.Context, chatID int64, text string, buttons []Button) error
	// AnswerPreCheckout answers a pre_checkout_query; errMsg is shown to the payer when ok is false.
	AnswerPreCheckout(ctx context.Context, id string, ok bool, errMsg string) error
	// AnswerCallback acks an inline-keyboard tap — Telegram requires this or
	// the tapped button shows a spinner until it times out client-side.
	AnswerCallback(ctx context.Context, callbackID string) error
}

type client struct {
	b       *bot.Bot
	httpc   *http.Client
	updates chan Update
}

var _ Client = (*client)(nil)

// New constructs a Client. It calls getMe to validate the token, so it needs
// network and a live token.
func New(token string) (Client, error) {
	c := &client{httpc: &http.Client{Timeout: 90 * time.Second}}

	b, err := bot.New(token,
		bot.WithDefaultHandler(c.dispatch),
		bot.WithAllowedUpdates(bot.AllowedUpdates{"message", "callback_query", "pre_checkout_query"}),
		// One synchronous worker with a cap-1 buffer: the getUpdates loop
		// stalls on our blocking dispatch until cmd/bot pulls the update,
		// so at most ~2 updates are acked-but-undelivered on a crash
		// (REQ-BOT-04 — a repeat is acceptable, no persistence is added).
		bot.WithWorkers(1),
		bot.WithNotAsyncHandlers(),
		bot.WithUpdatesChannelCap(1),
	)
	if err != nil {
		return nil, fmt.Errorf("telegram: %w", err)
	}
	c.b = b
	return c, nil
}

func (c *client) Updates(ctx context.Context) (<-chan Update, error) {
	c.updates = make(chan Update)
	go func() {
		c.b.Start(ctx) // blocks until ctx is cancelled
		close(c.updates)
	}()
	return c.updates, nil
}

// dispatch is the go-telegram default handler: normalise and hand off, or drop.
func (c *client) dispatch(ctx context.Context, _ *bot.Bot, u *models.Update) {
	up, ok := toUpdate(u)
	if !ok {
		return
	}
	select {
	case c.updates <- up:
	case <-ctx.Done():
	}
}

func toUpdate(u *models.Update) (Update, bool) {
	if pq := u.PreCheckoutQuery; pq != nil {
		if pq.From == nil || pq.From.ID == 0 {
			return Update{}, false
		}
		// the payer's user id is their private chat id
		return Update{ChatID: pq.From.ID, PreCheckout: &PreCheckout{ID: pq.ID, OrderID: pq.InvoicePayload, Currency: pq.Currency, Stars: pq.TotalAmount}}, true
	}
	if cq := u.CallbackQuery; cq != nil {
		// An inaccessible message (too old, or the chat became inaccessible)
		// carries no *Message, but InaccessibleMessage still has the chat —
		// use that so the tap still gets routed and, critically, acked
		// (AnswerCallback is what clears the tapped button's spinner;
		// skipping it leaves the user staring at one for ~10s).
		chatID := int64(0)
		switch {
		case cq.Message.Message != nil:
			chatID = cq.Message.Message.Chat.ID
		case cq.Message.InaccessibleMessage != nil:
			chatID = cq.Message.InaccessibleMessage.Chat.ID
		}
		if chatID == 0 {
			return Update{}, false
		}
		return Update{ChatID: chatID, CallbackData: cq.Data, CallbackID: cq.ID, Username: cq.From.Username, FirstName: cq.From.FirstName}, true
	}

	m := u.Message
	if m == nil || m.Chat.ID == 0 {
		return Update{}, false
	}
	if sp := m.SuccessfulPayment; sp != nil {
		return Update{ChatID: m.Chat.ID, Payment: &Payment{OrderID: sp.InvoicePayload, Currency: sp.Currency, Stars: sp.TotalAmount, ChargeID: sp.TelegramPaymentChargeID}}, true
	}
	var up Update
	switch {
	case m.Voice != nil && m.Voice.FileID != "":
		up = Update{ChatID: m.Chat.ID, VoiceFileID: m.Voice.FileID, VoiceSeconds: m.Voice.Duration, VoiceBytes: m.Voice.FileSize}
	case strings.TrimSpace(m.Text) != "":
		up = Update{ChatID: m.Chat.ID, Text: m.Text}
		up.IsStart, up.StartParam = parseStartCommand(m.Text)
	default:
		return Update{}, false // photos, stickers, etc. — not part of the demo
	}
	if m.From != nil {
		up.Username, up.FirstName = m.From.Username, m.From.FirstName
	}
	return up, true
}

// startParamRe is what Telegram allows in a deep-link payload (t.me/<bot>?start=<payload>).
var startParamRe = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

// parseStartCommand recognises "/start" and "/start@bot", with the deep-link
// payload as param; a malformed payload is dropped (still a start).
func parseStartCommand(text string) (isStart bool, param string) {
	fields := strings.Fields(text)
	if len(fields) == 0 {
		return false, ""
	}
	cmd := fields[0]
	if i := strings.IndexByte(cmd, '@'); i >= 0 { // "/start@my_bot"
		cmd = cmd[:i]
	}
	if cmd != "/start" {
		return false, ""
	}
	if len(fields) > 1 && startParamRe.MatchString(fields[1]) {
		param = fields[1]
	}
	return true, param
}

// MaxVoiceDownloadBytes is the hard ceiling on a downloaded voice file,
// whatever Telegram claimed in the update — the bot's own (lower) limit is
// VOICE_MAX_BYTES, checked before any download.
const MaxVoiceDownloadBytes = 10 << 20

func (c *client) DownloadVoice(ctx context.Context, fileID string) (string, error) {
	f, err := c.b.GetFile(ctx, &bot.GetFileParams{FileID: fileID})
	if err != nil {
		return "", fmt.Errorf("telegram: getFile: %w", err)
	}
	if !safeFilePath(f.FilePath) {
		return "", fmt.Errorf("telegram: rejected file_path %q", f.FilePath)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.b.FileDownloadLink(f), nil)
	if err != nil {
		return "", fmt.Errorf("telegram: download: %w", withoutURL(err))
	}
	resp, err := c.httpc.Do(req)
	if err != nil {
		return "", fmt.Errorf("telegram: download: %w", withoutURL(err))
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("telegram: download: %s", resp.Status)
	}

	tmp, err := os.CreateTemp("", "v2v-voice-*.ogg")
	if err != nil {
		return "", err
	}
	n, err := io.Copy(tmp, io.LimitReader(resp.Body, MaxVoiceDownloadBytes+1))
	if err == nil && n > MaxVoiceDownloadBytes {
		err = errors.New("file too large")
	}
	if err != nil {
		tmp.Close()
		os.Remove(tmp.Name())
		return "", fmt.Errorf("telegram: save: %w", err)
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmp.Name())
		return "", err
	}
	return tmp.Name(), nil
}

// safeFilePath guards the Telegram-supplied relative path before it is used to
// build a download URL: relative, cleaned, no "..".
// withoutURL strips the request URL from a net/http transport error. The file
// download URL embeds the bot token (…/file/bot<TOKEN>/…) and *url.Error prints
// it verbatim, so the error must be sanitised before it is wrapped or logged.
func withoutURL(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		return ue.Err
	}
	return err
}

func safeFilePath(p string) bool {
	if p == "" || strings.HasPrefix(p, "/") || strings.Contains(p, "..") {
		return false
	}
	return path.Clean(p) == p
}

// maxMessageRunes keeps a message under Telegram's 4096-character limit with
// a margin (the limit counts UTF-16 units after entity parsing).
const maxMessageRunes = 4000

// sleepFn waits d or until ctx ends; a var so tests need not really sleep.
var sleepFn = func(ctx context.Context, d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-t.C:
	}
}

// withRetry runs send and, on a rate limit (HTTP 429, honouring retry_after,
// capped at 10 s) or a transient transport error, once more. A cancelled ctx
// is never retried.
func withRetry(ctx context.Context, send func() error) error {
	err := send()
	if err == nil || ctx.Err() != nil {
		return err
	}
	wait := time.Second
	var tm *bot.TooManyRequestsError
	switch {
	case errors.As(err, &tm):
		wait = time.Duration(tm.RetryAfter) * time.Second
		if wait <= 0 || wait > 10*time.Second {
			wait = 10 * time.Second
		}
	case errors.Is(err, bot.ErrorBadRequest), errors.Is(err, bot.ErrorForbidden),
		errors.Is(err, bot.ErrorUnauthorized), errors.Is(err, bot.ErrorNotFound):
		return err // retrying cannot help
	}
	sleepFn(ctx, wait)
	if ctx.Err() != nil {
		return err
	}
	return send()
}

// splitText cuts text into parts of at most max runes, preferring paragraph,
// then line, then word boundaries; with no boundary it cuts hard.
func splitText(text string, max int) []string {
	r := []rune(text)
	if len(r) <= max {
		return []string{text}
	}
	var parts []string
	for len(r) > max {
		cut := max
		window := string(r[:max])
		for _, sep := range []string{"\n\n", "\n", " "} {
			if i := strings.LastIndex(window, sep); i > 0 {
				cut = utf8.RuneCountInString(window[:i])
				break
			}
		}
		parts = append(parts, strings.TrimSpace(string(r[:cut])))
		r = []rune(strings.TrimLeft(string(r[cut:]), " \n"))
	}
	if len(r) > 0 {
		parts = append(parts, string(r))
	}
	return parts
}

func (c *client) SendText(ctx context.Context, chatID int64, text string) error {
	for _, part := range splitText(text, maxMessageRunes) {
		err := withRetry(ctx, func() error {
			_, err := c.b.SendMessage(ctx, &bot.SendMessageParams{ChatID: chatID, Text: part})
			return err
		})
		if err != nil {
			return fmt.Errorf("telegram: sendMessage: %w", err)
		}
	}
	return nil
}

// replyPlaceholder is the input hint while a reply keyboard is shown.
const replyPlaceholder = "Напишіть питання…"

func (c *client) SendTextKeyboard(ctx context.Context, chatID int64, text string, replies []string) error {
	rows := make([][]models.KeyboardButton, len(replies))
	for i, r := range replies {
		rows[i] = []models.KeyboardButton{{Text: r}}
	}
	parts := splitText(text, maxMessageRunes)
	for i, part := range parts {
		p := &bot.SendMessageParams{ChatID: chatID, Text: part}
		if i == len(parts)-1 { // the keyboard belongs under the last part
			p.ReplyMarkup = &models.ReplyKeyboardMarkup{Keyboard: rows, ResizeKeyboard: true, InputFieldPlaceholder: replyPlaceholder}
		}
		if err := withRetry(ctx, func() error {
			_, err := c.b.SendMessage(ctx, p)
			return err
		}); err != nil {
			return fmt.Errorf("telegram: sendMessage (keyboard): %w", err)
		}
	}
	return nil
}

func (c *client) SendVoice(ctx context.Context, chatID int64, ogg []byte) error {
	err := withRetry(ctx, func() error {
		_, err := c.b.SendVoice(ctx, &bot.SendVoiceParams{
			ChatID: chatID,
			Voice:  &models.InputFileUpload{Filename: "reply.ogg", Data: bytes.NewReader(ogg)},
		})
		return err
	})
	if err != nil {
		return fmt.Errorf("telegram: sendVoice: %w", err)
	}
	return nil
}

func (c *client) SendRecordingAction(ctx context.Context, chatID int64) error {
	_, err := c.b.SendChatAction(ctx, &bot.SendChatActionParams{
		ChatID: chatID,
		Action: models.ChatActionRecordVoice,
	})
	if err != nil {
		return fmt.Errorf("telegram: sendChatAction: %w", err)
	}
	return nil
}

// SendButtons is used only for the topic picker. Its text carries HTML links
// (the picker intro), so it goes out with ParseMode HTML and link previews
// suppressed — otherwise Telegram would stack a preview card above the
// keyboard.
func (c *client) SendButtons(ctx context.Context, chatID int64, text string, buttons []Button) error {
	rows := make([][]models.InlineKeyboardButton, len(buttons))
	for i, b := range buttons {
		rows[i] = []models.InlineKeyboardButton{{Text: b.Label, CallbackData: b.Data}}
	}
	err := withRetry(ctx, func() error {
		_, err := c.b.SendMessage(ctx, &bot.SendMessageParams{
			ChatID:             chatID,
			Text:               text,
			ParseMode:          models.ParseModeHTML,
			LinkPreviewOptions: &models.LinkPreviewOptions{IsDisabled: bot.True()},
			ReplyMarkup:        models.InlineKeyboardMarkup{InlineKeyboard: rows},
		})
		return err
	})
	if err != nil {
		return fmt.Errorf("telegram: sendMessage (buttons): %w", err)
	}
	return nil
}

func (c *client) AnswerCallback(ctx context.Context, callbackID string) error {
	if _, err := c.b.AnswerCallbackQuery(ctx, &bot.AnswerCallbackQueryParams{CallbackQueryID: callbackID}); err != nil {
		return fmt.Errorf("telegram: answerCallbackQuery: %w", err)
	}
	return nil
}

func (c *client) AnswerPreCheckout(ctx context.Context, id string, ok bool, errMsg string) error {
	p := &bot.AnswerPreCheckoutQueryParams{PreCheckoutQueryID: id, OK: ok}
	if !ok {
		p.ErrorMessage = errMsg
	}
	if _, err := c.b.AnswerPreCheckoutQuery(ctx, p); err != nil {
		return fmt.Errorf("telegram: answerPreCheckoutQuery: %w", err)
	}
	return nil
}
