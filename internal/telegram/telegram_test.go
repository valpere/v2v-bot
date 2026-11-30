package telegram

import (
	"strings"
	"testing"

	"github.com/go-telegram/bot/models"
)

func TestToUpdate(t *testing.T) {
	tests := []struct {
		name string
		in   *models.Update
		want Update
		ok   bool
	}{
		{
			name: "text",
			in:   &models.Update{Message: &models.Message{Chat: models.Chat{ID: 5}, Text: "скільки коштує"}},
			want: Update{ChatID: 5, Text: "скільки коштує"},
			ok:   true,
		},
		{
			name: "start command",
			in:   &models.Update{Message: &models.Message{Chat: models.Chat{ID: 5}, Text: "/start"}},
			want: Update{ChatID: 5, Text: "/start", IsStart: true},
			ok:   true,
		},
		{
			name: "voice",
			in:   &models.Update{Message: &models.Message{Chat: models.Chat{ID: 7}, Voice: &models.Voice{FileID: "abc"}}},
			want: Update{ChatID: 7, VoiceFileID: "abc"},
			ok:   true,
		},
		{
			name: "voice carries duration and size",
			in:   &models.Update{Message: &models.Message{Chat: models.Chat{ID: 7}, Voice: &models.Voice{FileID: "abc", Duration: 42, FileSize: 9000}}},
			want: Update{ChatID: 7, VoiceFileID: "abc", VoiceSeconds: 42, VoiceBytes: 9000},
			ok:   true,
		},
		{
			name: "voice wins over text caption",
			in:   &models.Update{Message: &models.Message{Chat: models.Chat{ID: 7}, Voice: &models.Voice{FileID: "abc"}, Text: "x"}},
			want: Update{ChatID: 7, VoiceFileID: "abc"},
			ok:   true,
		},
		{name: "nil message", in: &models.Update{}, ok: false},
		{name: "no chat", in: &models.Update{Message: &models.Message{Text: "hi"}}, ok: false},
		{name: "empty text", in: &models.Update{Message: &models.Message{Chat: models.Chat{ID: 5}, Text: "   "}}, ok: false},
		{name: "photo only", in: &models.Update{Message: &models.Message{Chat: models.Chat{ID: 5}}}, ok: false},
		// 16h — non-text, non-voice attachments are dropped at the boundary
		{name: "document (pdf)", in: &models.Update{Message: &models.Message{Chat: models.Chat{ID: 5}, Document: &models.Document{FileID: "d"}}}, ok: false},
		{name: "sticker", in: &models.Update{Message: &models.Message{Chat: models.Chat{ID: 5}, Sticker: &models.Sticker{FileID: "s"}}}, ok: false},
		{name: "video note", in: &models.Update{Message: &models.Message{Chat: models.Chat{ID: 5}, VideoNote: &models.VideoNote{FileID: "v"}}}, ok: false},
		{name: "audio mp3", in: &models.Update{Message: &models.Message{Chat: models.Chat{ID: 5}, Audio: &models.Audio{FileID: "a"}}}, ok: false},
		{name: "photo with caption (caption is not Text)", in: &models.Update{Message: &models.Message{Chat: models.Chat{ID: 5}, Photo: []models.PhotoSize{{FileID: "p"}}, Caption: "переклад"}}, ok: false},
		{name: "edited message arrives on EditedMessage, not Message", in: &models.Update{EditedMessage: &models.Message{Chat: models.Chat{ID: 5}, Text: "fixed typo"}}, ok: false},
		{
			name: "callback query",
			in: &models.Update{CallbackQuery: &models.CallbackQuery{
				ID:      "cbid1",
				Data:    "topic:translations",
				Message: models.MaybeInaccessibleMessage{Message: &models.Message{Chat: models.Chat{ID: 9}}},
			}},
			want: Update{ChatID: 9, CallbackData: "topic:translations", CallbackID: "cbid1"},
			ok:   true,
		},
		{
			// still routed (and, in the real bot, still acked) even though
			// there's no live *Message to reply into — InaccessibleMessage
			// carries the chat id, and skipping AnswerCallback here would
			// leave the tapped button spinning for ~10s.
			name: "callback query on an inaccessible message",
			in: &models.Update{CallbackQuery: &models.CallbackQuery{
				ID:   "cbid2",
				Data: "topic:translations",
				Message: models.MaybeInaccessibleMessage{
					InaccessibleMessage: &models.InaccessibleMessage{Chat: models.Chat{ID: 9}},
				},
			}},
			want: Update{ChatID: 9, CallbackData: "topic:translations", CallbackID: "cbid2"},
			ok:   true,
		},
		{
			name: "callback query with neither Message nor InaccessibleMessage",
			in: &models.Update{CallbackQuery: &models.CallbackQuery{
				ID:   "cbid3",
				Data: "topic:translations",
			}},
			ok: false,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := toUpdate(tc.in)
			if ok != tc.ok {
				t.Fatalf("ok = %v, want %v", ok, tc.ok)
			}
			if ok && got != tc.want {
				t.Fatalf("got %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestParseStartCommand(t *testing.T) {
	for in, want := range map[string]string{
		"/start":                            "",
		"/start@v2v_demo_bot":               "",
		"  /start  ":                        "",
		"/start shop_test_sneakers":         "shop_test_sneakers",
		"/start@v2v_demo_bot shop_x-1":      "shop_x-1",
		"/start ../etc/passwd":              "", // not a payload: dropped, still a start
		"/start " + strings.Repeat("a", 65): "",
		"/start " + strings.Repeat("a", 64): strings.Repeat("a", 64),
		"/start shop_ok extra":              "shop_ok",
	} {
		isStart, param := parseStartCommand(in)
		if !isStart || param != want {
			t.Errorf("parseStartCommand(%q) = %v %q, want true %q", in, isStart, param, want)
		}
	}
	for _, s := range []string{"start", "/started", "/voice a", "hello /start", ""} {
		if isStart, _ := parseStartCommand(s); isStart {
			t.Errorf("parseStartCommand(%q) = true, want false", s)
		}
	}
}

func TestUpdateCarriesTheSender(t *testing.T) {
	from := &models.User{ID: 7, Username: "owner", FirstName: "Олег"}
	u, ok := toUpdate(&models.Update{Message: &models.Message{Chat: models.Chat{ID: 7}, From: from, Text: "/start shop_x1"}})
	if !ok || !u.IsStart || u.StartParam != "shop_x1" || u.Username != "owner" || u.FirstName != "Олег" {
		t.Fatalf("start: %+v", u)
	}
	u, _ = toUpdate(&models.Update{Message: &models.Message{Chat: models.Chat{ID: 7}, From: from, Voice: &models.Voice{FileID: "f"}}})
	if u.Username != "owner" {
		t.Fatalf("voice: %+v", u)
	}
	u, _ = toUpdate(&models.Update{CallbackQuery: &models.CallbackQuery{ID: "c", From: *from, Data: "topic:a", Message: models.MaybeInaccessibleMessage{Message: &models.Message{Chat: models.Chat{ID: 7}}}}})
	if u.Username != "owner" || u.FirstName != "Олег" {
		t.Fatalf("callback: %+v", u)
	}
	if u, _ = toUpdate(&models.Update{Message: &models.Message{Chat: models.Chat{ID: 7}, Text: "hi"}}); u.Username != "" {
		t.Fatalf("no from: %+v", u)
	}
}

func TestSafeFilePath(t *testing.T) {
	ok := []string{"voice/file_1.oga", "music/file_12.ogg", "documents/x.bin"}
	bad := []string{"", "/etc/passwd", "../secret", "voice/../../x", "a//b", "./x"}
	for _, p := range ok {
		if !safeFilePath(p) {
			t.Errorf("safeFilePath(%q) = false, want true", p)
		}
	}
	for _, p := range bad {
		if safeFilePath(p) {
			t.Errorf("safeFilePath(%q) = true, want false", p)
		}
	}
}

func TestToUpdatePayments(t *testing.T) {
	pre := &models.Update{PreCheckoutQuery: &models.PreCheckoutQuery{
		ID: "q1", From: &models.User{ID: 9}, Currency: "XTR", TotalAmount: 35, InvoicePayload: "ord1",
	}}
	got, ok := toUpdate(pre)
	want := Update{ChatID: 9, PreCheckout: &PreCheckout{ID: "q1", OrderID: "ord1", Currency: "XTR", Stars: 35}}
	if !ok || got.ChatID != want.ChatID || got.PreCheckout == nil || *got.PreCheckout != *want.PreCheckout {
		t.Fatalf("pre_checkout_query: ok=%v got=%+v", ok, got)
	}
	if _, ok := toUpdate(&models.Update{PreCheckoutQuery: &models.PreCheckoutQuery{ID: "q"}}); ok {
		t.Error("a pre_checkout_query without a sender cannot be routed")
	}

	paid := &models.Update{Message: &models.Message{Chat: models.Chat{ID: 5}, SuccessfulPayment: &models.SuccessfulPayment{
		Currency: "XTR", TotalAmount: 35, InvoicePayload: "ord1", TelegramPaymentChargeID: "ch1",
	}}}
	got, ok = toUpdate(paid)
	if !ok || got.ChatID != 5 || got.Payment == nil || *got.Payment != (Payment{OrderID: "ord1", Currency: "XTR", Stars: 35, ChargeID: "ch1"}) {
		t.Fatalf("successful_payment: ok=%v got=%+v", ok, got)
	}
}
