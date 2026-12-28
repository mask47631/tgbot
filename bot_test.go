package main

import (
	"bytes"
	"context"
	"encoding/json"
	"image/png"
	"io"
	"log/slog"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

type recordedCall struct {
	Method string
	JSON   map[string]any
	Form   map[string]string
	Files  map[string][]byte
	Photo  []byte
}

type fakeTelegram struct {
	mu             sync.Mutex
	calls          []recordedCall
	nextMessageID  int
	defaultPerms   *ChatPermissions
	banError       string
	unbanError     string
	sendPhotoError string
	updates        []Update
	server         *httptest.Server
}

func newFakeTelegram(t *testing.T) *fakeTelegram {
	t.Helper()
	f := &fakeTelegram{
		nextMessageID: 1000,
		defaultPerms: &ChatPermissions{
			CanSendMessages: boolPtr(true),
			CanSendAudios:   boolPtr(true),
		},
	}
	f.server = httptest.NewServer(http.HandlerFunc(f.handle))
	t.Cleanup(f.server.Close)
	return f
}

func writeOK(w http.ResponseWriter, result any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "result": result})
}

func writeErr(w http.ResponseWriter, code int, description string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusBadRequest)
	_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "error_code": code, "description": description})
}

func (f *fakeTelegram) handle(w http.ResponseWriter, r *http.Request) {
	parts := strings.SplitN(strings.TrimPrefix(r.URL.Path, "/"), "/", 2)
	if len(parts) != 2 {
		http.NotFound(w, r)
		return
	}
	method := parts[1]
	call := recordedCall{Method: method}
	ct := r.Header.Get("Content-Type")
	if strings.HasPrefix(ct, "multipart/form-data") {
		_, params, err := mime.ParseMediaType(ct)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		mr := multipart.NewReader(r.Body, params["boundary"])
		call.Form = map[string]string{}
		for {
			part, err := mr.NextPart()
			if err == io.EOF {
				break
			}
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			data, err := io.ReadAll(part)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			if part.FileName() != "" {
				if call.Files == nil {
					call.Files = map[string][]byte{}
				}
				call.Files[part.FormName()] = data
				if part.FormName() == "photo" {
					call.Photo = data
				}
			} else {
				call.Form[part.FormName()] = string(data)
			}
		}
	} else {
		body, _ := io.ReadAll(r.Body)
		if len(bytes.TrimSpace(body)) > 0 {
			if err := json.Unmarshal(body, &call.JSON); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
		}
	}

	f.mu.Lock()
	f.calls = append(f.calls, call)
	banError := f.banError
	unbanError := f.unbanError
	sendPhotoError := f.sendPhotoError
	defaultPerms := f.defaultPerms
	f.mu.Unlock()

	switch method {
	case "getMe":
		writeOK(w, map[string]any{"id": 999, "is_bot": true, "first_name": "Test", "username": "test_bot"})
	case "getUpdates":
		var offset int64
		if v, ok := call.JSON["offset"].(float64); ok {
			offset = int64(v)
		}
		f.mu.Lock()
		var batch []Update
		for _, u := range f.updates {
			if u.UpdateID >= offset {
				batch = append(batch, u)
				if len(batch) >= 100 {
					break
				}
			}
		}
		f.mu.Unlock()
		if len(batch) == 0 {
			select {
			case <-r.Context().Done():
			case <-time.After(25 * time.Millisecond):
			}
			writeOK(w, []Update{})
			return
		}
		writeOK(w, batch)
	case "sendPhoto":
		if sendPhotoError != "" {
			writeErr(w, 400, sendPhotoError)
			return
		}
		writeOK(w, map[string]any{"message_id": f.newMessageID()})
	case "sendVideo", "sendAnimation":
		writeOK(w, map[string]any{"message_id": f.newMessageID()})
	case "sendMediaGroup":
		count := 0
		for name := range call.Files {
			if strings.HasPrefix(name, "photo") {
				count++
			}
		}
		if count == 0 {
			count = 1
		}
		msgs := make([]map[string]any, 0, count)
		for i := 0; i < count; i++ {
			msgs = append(msgs, map[string]any{"message_id": f.newMessageID()})
		}
		writeOK(w, msgs)
	case "sendMessage":
		writeOK(w, map[string]any{"message_id": f.newMessageID()})
	case "getChat":
		var chatID int64
		if v, ok := call.JSON["chat_id"].(float64); ok {
			chatID = int64(v)
		}
		writeOK(w, map[string]any{"id": chatID, "type": "supergroup", "title": "测试群", "permissions": defaultPerms})
	case "banChatMember":
		if banError != "" {
			writeErr(w, 400, banError)
			return
		}
		writeOK(w, true)
	case "unbanChatMember":
		if unbanError != "" {
			writeErr(w, 400, unbanError)
			return
		}
		writeOK(w, true)
	default:
		writeOK(w, true)
	}
}

func (f *fakeTelegram) newMessageID() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.nextMessageID++
	return f.nextMessageID
}

func (f *fakeTelegram) callsOf(method string) []recordedCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []recordedCall
	for _, c := range f.calls {
		if c.Method == method {
			out = append(out, c)
		}
	}
	return out
}

func (f *fakeTelegram) methodOrder() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]string, 0, len(f.calls))
	for _, c := range f.calls {
		out = append(out, c.Method)
	}
	return out
}

func newTestBot(t *testing.T, f *fakeTelegram, timeout time.Duration, notify bool) (*Bot, Config) {
	t.Helper()
	cfg := Config{
		Token:             "123456:TESTTOKEN",
		AllowedChats:      []int64{-100123},
		AllowedUsers:      []int64{1001},
		LeaveUnknownChats: true,
		APIBase:           f.server.URL,
		Timeout:           timeout,
		DataFile:          filepath.Join(t.TempDir(), "state.json"),
		Notify:            notify,
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelDebug}))
	api := NewAPI(cfg.APIBase, cfg.Token, logger)
	store, err := NewStore(cfg.DataFile, logger)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	me := &User{ID: 999, IsBot: true, Username: "test_bot"}
	bot, err := NewBot(cfg, api, store, logger, me)
	if err != nil {
		t.Fatalf("NewBot: %v", err)
	}
	return bot, cfg
}

func joinUpdate(updateID int64, chatID int64, u User) *Update {
	return &Update{
		UpdateID: updateID,
		Message: &Message{
			MessageID:      42,
			Chat:           Chat{ID: chatID, Type: "supergroup", Title: "测试群"},
			Date:           time.Now().Unix(),
			NewChatMembers: []User{u},
		},
	}
}

type kbButton struct {
	Text         string `json:"text"`
	CallbackData string `json:"callback_data"`
}

func parseKeyboard(t *testing.T, raw string) []kbButton {
	t.Helper()
	var markup struct {
		InlineKeyboard [][]kbButton `json:"inline_keyboard"`
	}
	if err := json.Unmarshal([]byte(raw), &markup); err != nil {
		t.Fatalf("parse reply_markup %q: %v", raw, err)
	}
	var buttons []kbButton
	for _, row := range markup.InlineKeyboard {
		buttons = append(buttons, row...)
	}
	return buttons
}

func (b *Bot) snapshotPending(t *testing.T) map[string]*Pending {
	t.Helper()
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make(map[string]*Pending, len(b.byToken))
	for k, v := range b.byToken {
		out[k] = v
	}
	return out
}

func TestJoinCaptchaAndPass(t *testing.T) {
	f := newFakeTelegram(t)
	bot, _ := newTestBot(t, f, 10*time.Minute, true)
	alice := User{ID: 1001, FirstName: "Alice", Username: "alice"}
	chatID := int64(-100123)

	bot.handleUpdate(joinUpdate(1, chatID, alice))

	restricts := f.callsOf("restrictChatMember")
	if len(restricts) != 1 {
		t.Fatalf("restrictChatMember calls = %d, want 1", len(restricts))
	}
	r := restricts[0].JSON
	if got, _ := r["chat_id"].(float64); int64(got) != chatID {
		t.Fatalf("restrict chat_id = %v, want %d", r["chat_id"], chatID)
	}
	if r["use_independent_chat_permissions"] != true {
		t.Fatalf("use_independent_chat_permissions = %v, want true", r["use_independent_chat_permissions"])
	}
	perms, ok := r["permissions"].(map[string]any)
	if !ok || perms["can_send_messages"] != false || perms["can_send_media_messages"] != nil {
		t.Fatalf("unexpected mute permissions: %#v", r["permissions"])
	}
	untilFloat, ok := r["until_date"].(float64)
	if !ok {
		t.Fatalf("until_date missing: %#v", r)
	}
	if remain := time.Until(time.Unix(int64(untilFloat), 0)); remain < 9*time.Minute || remain > 11*time.Minute {
		t.Fatalf("until_date remaining = %v, want about 10m", remain)
	}

	photos := f.callsOf("sendPhoto")
	if len(photos) != 1 {
		t.Fatalf("sendPhoto calls = %d, want 1", len(photos))
	}
	photo := photos[0]
	if len(photo.Photo) == 0 {
		t.Fatal("sendPhoto received empty photo")
	}
	img, err := png.Decode(bytes.NewReader(photo.Photo))
	if err != nil {
		t.Fatalf("captcha is not a valid png: %v", err)
	}
	if img.Bounds().Dx() != captchaWidth || img.Bounds().Dy() != captchaHeight {
		t.Fatalf("captcha bounds = %v", img.Bounds())
	}
	if caption := photo.Form["caption"]; !strings.Contains(caption, "@alice") || !strings.Contains(caption, "10 分钟") {
		t.Fatalf("unexpected caption: %q", caption)
	}
	if photo.Form["parse_mode"] != "HTML" {
		t.Fatalf("parse_mode = %q", photo.Form["parse_mode"])
	}
	buttons := parseKeyboard(t, photo.Form["reply_markup"])
	if len(buttons) != 4 {
		t.Fatalf("keyboard buttons = %d, want 4", len(buttons))
	}
	if !strings.Contains(photo.Form["reply_parameters"], `"message_id":42`) {
		t.Fatalf("reply_parameters = %q, want join message id 42", photo.Form["reply_parameters"])
	}

	pending := bot.snapshotPending(t)
	if len(pending) != 1 {
		t.Fatalf("pending count = %d, want 1", len(pending))
	}
	var p *Pending
	for _, v := range pending {
		p = v
	}
	correctIdx := -1
	for i, btn := range buttons {
		if btn.Text == p.Answer {
			correctIdx = i
		}
		if !strings.HasPrefix(btn.CallbackData, "v:"+p.Token+":") {
			t.Fatalf("unexpected button callback_data %q", btn.CallbackData)
		}
	}
	if correctIdx < 0 {
		t.Fatalf("answer %q not found in buttons %+v", p.Answer, buttons)
	}
	if p.CaptchaMsgID <= 0 {
		t.Fatal("pending missing captcha message id")
	}

	// Wrong user cannot pass someone else's captcha.
	bot.handleUpdate(&Update{
		UpdateID: 2,
		CallbackQuery: &CallbackQuery{
			ID:      "cb-wrong-user",
			From:    User{ID: 2002, Username: "mallory"},
			Message: &Message{MessageID: p.CaptchaMsgID, Chat: Chat{ID: chatID}},
			Data:    buttons[correctIdx].CallbackData,
		},
	})
	answers := f.callsOf("answerCallbackQuery")
	lastAnswer := answers[len(answers)-1]
	if lastAnswer.JSON["show_alert"] != true || !strings.Contains(lastAnswer.JSON["text"].(string), "不是你的") {
		t.Fatalf("wrong user answer = %#v", lastAnswer.JSON)
	}
	if len(f.callsOf("banChatMember")) != 0 {
		t.Fatal("wrong user callback must not kick anyone")
	}
	if len(bot.snapshotPending(t)) != 1 {
		t.Fatal("pending should still exist after wrong user click")
	}

	// Wrong option by the owner gives feedback and keeps verification alive.
	wrongIdx := (correctIdx + 1) % 4
	bot.handleUpdate(&Update{
		UpdateID: 3,
		CallbackQuery: &CallbackQuery{
			ID:      "cb-wrong-option",
			From:    alice,
			Message: &Message{MessageID: p.CaptchaMsgID, Chat: Chat{ID: chatID}},
			Data:    buttons[wrongIdx].CallbackData,
		},
	})
	answers = f.callsOf("answerCallbackQuery")
	lastAnswer = answers[len(answers)-1]
	if lastAnswer.JSON["show_alert"] != true || !strings.Contains(lastAnswer.JSON["text"].(string), "验证码错误") {
		t.Fatalf("wrong option answer = %#v", lastAnswer.JSON)
	}
	if len(f.callsOf("banChatMember")) != 0 {
		t.Fatal("wrong option must not kick immediately")
	}
	if len(bot.snapshotPending(t)) != 1 {
		t.Fatal("pending should still exist after wrong option")
	}

	// Correct option restores permissions, removes captcha and clears pending.
	bot.handleUpdate(&Update{
		UpdateID: 4,
		CallbackQuery: &CallbackQuery{
			ID:      "cb-correct",
			From:    alice,
			Message: &Message{MessageID: p.CaptchaMsgID, Chat: Chat{ID: chatID}},
			Data:    buttons[correctIdx].CallbackData,
		},
	})
	answers = f.callsOf("answerCallbackQuery")
	lastAnswer = answers[len(answers)-1]
	if lastAnswer.JSON["show_alert"] != false || !strings.Contains(lastAnswer.JSON["text"].(string), "验证通过") {
		t.Fatalf("correct answer = %#v", lastAnswer.JSON)
	}
	restricts = f.callsOf("restrictChatMember")
	if len(restricts) != 2 {
		t.Fatalf("restrictChatMember calls = %d, want 2 (mute + restore)", len(restricts))
	}
	restored, _ := restricts[1].JSON["permissions"].(map[string]any)
	if restored["can_send_messages"] != true || restored["can_send_audios"] != true {
		t.Fatalf("restored permissions = %#v", restricts[1].JSON["permissions"])
	}
	if _, has := restricts[1].JSON["until_date"]; has {
		t.Fatalf("restore call must not set until_date: %#v", restricts[1].JSON)
	}
	dels := f.callsOf("deleteMessage")
	foundDelete := false
	for _, d := range dels {
		if int64(d.JSON["message_id"].(float64)) == int64(p.CaptchaMsgID) {
			foundDelete = true
		}
	}
	if !foundDelete {
		t.Fatalf("captcha message %d was not deleted: %#v", p.CaptchaMsgID, dels)
	}
	if len(bot.snapshotPending(t)) != 0 {
		t.Fatal("pending should be cleared after pass")
	}
	if len(f.callsOf("banChatMember")) != 0 {
		t.Fatal("passed user must not be banned")
	}
}

func TestTimeoutKicksUser(t *testing.T) {
	f := newFakeTelegram(t)
	bot, _ := newTestBot(t, f, time.Second, true)
	alice := User{ID: 1001, FirstName: "Alice", Username: "alice"}
	chatID := int64(-100123)
	bot.handleUpdate(joinUpdate(1, chatID, alice))

	// The 1s timer should kick the user shortly after expiry.
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		if len(f.callsOf("banChatMember")) > 0 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	bans := f.callsOf("banChatMember")
	if len(bans) != 1 {
		t.Fatalf("banChatMember calls = %d, want 1", len(bans))
	}
	if got := int64(bans[0].JSON["chat_id"].(float64)); got != chatID {
		t.Fatalf("ban chat_id = %d, want %d", got, chatID)
	}
	if got := int64(bans[0].JSON["user_id"].(float64)); got != 1001 {
		t.Fatalf("ban user_id = %d, want 1001", got)
	}
	// User must be unbanned right after the ban so they can rejoin and retry.
	unbans := f.callsOf("unbanChatMember")
	if len(unbans) != 1 {
		t.Fatalf("unbanChatMember calls = %d, want 1", len(unbans))
	}
	if got := int64(unbans[0].JSON["chat_id"].(float64)); got != chatID {
		t.Fatalf("unban chat_id = %d, want %d", got, chatID)
	}
	if got := int64(unbans[0].JSON["user_id"].(float64)); got != 1001 {
		t.Fatalf("unban user_id = %d, want 1001", got)
	}
	if unbans[0].JSON["only_if_banned"] != true {
		t.Fatalf("unban only_if_banned = %v, want true", unbans[0].JSON["only_if_banned"])
	}
	order := f.methodOrder()
	banPos, unbanPos := -1, -1
	for i, m := range order {
		if m == "banChatMember" {
			banPos = i
		}
		if m == "unbanChatMember" {
			unbanPos = i
		}
	}
	if banPos < 0 || unbanPos < 0 || unbanPos < banPos {
		t.Fatalf("expected banChatMember before unbanChatMember, order = %v", order)
	}
	dels := f.callsOf("deleteMessage")
	if len(dels) == 0 {
		t.Fatal("captcha message should be deleted on timeout")
	}
	msgs := f.callsOf("sendMessage")
	if len(msgs) != 1 || !strings.Contains(msgs[0].JSON["text"].(string), "已被移出群组") || !strings.Contains(msgs[0].JSON["text"].(string), "alice") {
		t.Fatalf("timeout notice = %#v", msgs)
	}
	if len(bot.snapshotPending(t)) != 0 {
		t.Fatal("pending should be removed after kick")
	}
}

func TestClickAfterExpiryKicksUser(t *testing.T) {
	f := newFakeTelegram(t)
	bot, _ := newTestBot(t, f, 10*time.Minute, false)
	alice := User{ID: 1001, FirstName: "Alice", Username: "alice"}
	chatID := int64(-100123)
	bot.handleUpdate(joinUpdate(1, chatID, alice))
	pending := bot.snapshotPending(t)
	var p *Pending
	for _, v := range pending {
		p = v
	}
	buttons := parseKeyboard(t, f.callsOf("sendPhoto")[0].Form["reply_markup"])
	correctIdx := -1
	for i, btn := range buttons {
		if btn.Text == p.Answer {
			correctIdx = i
		}
	}
	bot.mu.Lock()
	p.ExpiresAt = time.Now().Add(-time.Second)
	bot.mu.Unlock()

	bot.handleUpdate(&Update{
		UpdateID: 2,
		CallbackQuery: &CallbackQuery{
			ID:      "cb-late",
			From:    alice,
			Message: &Message{MessageID: p.CaptchaMsgID, Chat: Chat{ID: chatID}},
			Data:    buttons[correctIdx].CallbackData,
		},
	})
	// kickExpired runs in a goroutine; wait for the ban call.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && len(f.callsOf("banChatMember")) == 0 {
		time.Sleep(10 * time.Millisecond)
	}
	if len(f.callsOf("banChatMember")) != 1 {
		t.Fatalf("banChatMember calls = %d, want 1", len(f.callsOf("banChatMember")))
	}
	answers := f.callsOf("answerCallbackQuery")
	last := answers[len(answers)-1]
	if !strings.Contains(last.JSON["text"].(string), "超时") {
		t.Fatalf("late click answer = %#v", last.JSON)
	}
	// notify=false means no timeout notice message.
	if len(f.callsOf("sendMessage")) != 0 {
		t.Fatalf("unexpected sendMessage calls: %#v", f.callsOf("sendMessage"))
	}
	if len(f.callsOf("restrictChatMember")) != 1 {
		t.Fatalf("restrictChatMember calls = %d, want only the initial mute", len(f.callsOf("restrictChatMember")))
	}
}

func TestRecoverPendingAfterRestart(t *testing.T) {
	f := newFakeTelegram(t)
	bot1, cfg := newTestBot(t, f, 300*time.Millisecond, false)
	alice := User{ID: 1001, FirstName: "Alice", Username: "alice"}
	chatID := int64(-100123)
	bot1.handleUpdate(joinUpdate(1, chatID, alice))

	// Simulate process exit: stop in-memory timers without touching state.
	bot1.mu.Lock()
	for _, tm := range bot1.timers {
		tm.Stop()
	}
	bot1.timers = map[string]*time.Timer{}
	bot1.mu.Unlock()

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	api := NewAPI(cfg.APIBase, cfg.Token, logger)
	store, err := NewStore(cfg.DataFile, logger)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	bot2, err := NewBot(cfg, api, store, logger, &User{ID: 999, IsBot: true, Username: "test_bot"})
	if err != nil {
		t.Fatalf("NewBot restart: %v", err)
	}
	if got := len(bot2.snapshotPending(t)); got != 1 {
		t.Fatalf("reloaded pending count = %d, want 1", got)
	}
	bot2.RecoverPending()

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if len(f.callsOf("banChatMember")) > 0 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if len(f.callsOf("banChatMember")) != 1 {
		t.Fatalf("banChatMember calls after restart = %d, want 1", len(f.callsOf("banChatMember")))
	}
	if len(bot2.snapshotPending(t)) != 0 {
		t.Fatal("pending should be cleared after resumed timeout")
	}
}

func TestRecoverExpiredOffline(t *testing.T) {
	f := newFakeTelegram(t)
	bot1, cfg := newTestBot(t, f, 80*time.Millisecond, false)
	alice := User{ID: 1001, FirstName: "Alice", Username: "alice"}
	chatID := int64(-100123)
	bot1.handleUpdate(joinUpdate(1, chatID, alice))
	bot1.mu.Lock()
	for _, tm := range bot1.timers {
		tm.Stop()
	}
	bot1.timers = map[string]*time.Timer{}
	bot1.mu.Unlock()
	time.Sleep(120 * time.Millisecond)

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	api := NewAPI(cfg.APIBase, cfg.Token, logger)
	store, _ := NewStore(cfg.DataFile, logger)
	bot2, err := NewBot(cfg, api, store, logger, &User{ID: 999, IsBot: true, Username: "test_bot"})
	if err != nil {
		t.Fatalf("NewBot: %v", err)
	}
	bot2.RecoverPending()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && len(f.callsOf("banChatMember")) == 0 {
		time.Sleep(10 * time.Millisecond)
	}
	if len(f.callsOf("banChatMember")) != 1 {
		t.Fatalf("banChatMember calls = %d, want 1 for expired offline pending", len(f.callsOf("banChatMember")))
	}
}

func TestSendCaptchaFailureRestoresPermissions(t *testing.T) {
	f := newFakeTelegram(t)
	f.mu.Lock()
	f.sendPhotoError = "Bad Request: chat not found"
	f.mu.Unlock()
	bot, _ := newTestBot(t, f, 10*time.Minute, true)
	bot.handleUpdate(joinUpdate(1, -100123, User{ID: 1001, FirstName: "Alice", Username: "alice"}))

	restricts := f.callsOf("restrictChatMember")
	if len(restricts) != 2 {
		t.Fatalf("restrictChatMember calls = %d, want 2 (mute + rollback)", len(restricts))
	}
	restored, _ := restricts[1].JSON["permissions"].(map[string]any)
	if restored["can_send_messages"] != true {
		t.Fatalf("rollback permissions = %#v, want send message allowed", restricts[1].JSON["permissions"])
	}
	if len(bot.snapshotPending(t)) != 0 {
		t.Fatal("no pending entry should exist when captcha sending fails")
	}
}

func TestKickFailureSkipsNotice(t *testing.T) {
	f := newFakeTelegram(t)
	f.mu.Lock()
	f.banError = "Bad Request: CHAT_ADMIN_REQUIRED"
	f.mu.Unlock()
	bot, _ := newTestBot(t, f, time.Second, true)
	bot.handleUpdate(joinUpdate(1, -100123, User{ID: 1001, FirstName: "Alice", Username: "alice"}))
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		// Warning message is sent via sendMessage; wait for ban attempt and captcha cleanup.
		if len(f.callsOf("banChatMember")) > 0 && len(f.callsOf("deleteMessage")) > 0 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if len(f.callsOf("banChatMember")) != 1 {
		t.Fatalf("banChatMember calls = %d, want 1", len(f.callsOf("banChatMember")))
	}
	if len(f.callsOf("unbanChatMember")) != 0 {
		t.Fatalf("unbanChatMember must not be called when ban failed")
	}
	msgs := f.callsOf("sendMessage")
	for _, m := range msgs {
		text, _ := m.JSON["text"].(string)
		if strings.Contains(text, "已被移出群组") {
			t.Fatalf("timeout notice must not be sent when ban failed: %q", text)
		}
	}
	if len(bot.snapshotPending(t)) != 0 {
		t.Fatal("pending should be cleared even when ban fails")
	}
}

func TestUnbanFailureWarnsAdmin(t *testing.T) {
	f := newFakeTelegram(t)
	f.mu.Lock()
	f.unbanError = "Bad Request: not enough rights"
	f.mu.Unlock()
	bot, _ := newTestBot(t, f, time.Second, false)
	bot.handleUpdate(joinUpdate(1, -100123, User{ID: 1001, FirstName: "Alice", Username: "alice"}))
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		if len(f.callsOf("unbanChatMember")) > 0 && len(f.callsOf("sendMessage")) > 0 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if len(f.callsOf("unbanChatMember")) != 1 {
		t.Fatalf("unbanChatMember calls = %d, want 1", len(f.callsOf("unbanChatMember")))
	}
	msgs := f.callsOf("sendMessage")
	foundWarn := false
	for _, m := range msgs {
		if text, _ := m.JSON["text"].(string); strings.Contains(text, "自动解封失败") {
			foundWarn = true
		}
	}
	if !foundWarn {
		t.Fatalf("expected admin warning about failed unban, got %#v", msgs)
	}
	if len(f.callsOf("deleteMessage")) == 0 {
		t.Fatal("captcha message should still be deleted when unban fails")
	}
	if len(bot.snapshotPending(t)) != 0 {
		t.Fatal("pending should be cleared")
	}
}

func TestOnlyAllowedChats(t *testing.T) {
	f := newFakeTelegram(t)
	bot, _ := newTestBot(t, f, 10*time.Minute, true)
	chatID := int64(-100123)

	// Chat not in the allowlist: completely ignored, no API calls at all.
	bot.handleUpdate(joinUpdate(1, -100999, User{ID: 1001, FirstName: "Alice", Username: "alice"}))
	if len(f.callsOf("restrictChatMember")) != 0 || len(f.callsOf("sendPhoto")) != 0 {
		t.Fatalf("bot acted in a chat not in the allowlist: restrict=%d photo=%d",
			len(f.callsOf("restrictChatMember")), len(f.callsOf("sendPhoto")))
	}
	if len(f.callsOf("getChatMember")) != 0 {
		t.Fatal("bot must not call any API for joins in non-allowed chats")
	}
	if len(bot.snapshotPending(t)) != 0 {
		t.Fatal("no pending should be created for non-allowed chat")
	}

	// Callback in a non-allowed chat is rejected.
	bot.handleUpdate(&Update{
		UpdateID: 2,
		CallbackQuery: &CallbackQuery{
			ID:      "cb-foreign",
			From:    User{ID: 1001, Username: "alice"},
			Message: &Message{MessageID: 1, Chat: Chat{ID: -100999}},
			Data:    "v:deadbeefdeadbeef:0",
		},
	})
	answers := f.callsOf("answerCallbackQuery")
	if len(answers) != 1 {
		t.Fatalf("answerCallbackQuery calls = %d, want 1", len(answers))
	}
	if !strings.Contains(answers[0].JSON["text"].(string), "未启用") {
		t.Fatalf("unexpected answer for non-allowed chat: %#v", answers[0].JSON)
	}

	// Allowed chat works normally.
	bot.handleUpdate(joinUpdate(3, chatID, User{ID: 1002, FirstName: "Bob", Username: "bob"}))
	if len(f.callsOf("restrictChatMember")) != 1 || len(f.callsOf("sendPhoto")) != 1 {
		t.Fatalf("allowed chat join not handled: restrict=%d photo=%d",
			len(f.callsOf("restrictChatMember")), len(f.callsOf("sendPhoto")))
	}
	if len(bot.snapshotPending(t)) != 1 {
		t.Fatal("expected one pending verification in allowed chat")
	}
}

func TestAutoLeavesNonAllowedChats(t *testing.T) {
	f := newFakeTelegram(t)
	bot, _ := newTestBot(t, f, 10*time.Minute, true)

	// Bot added to a chat that is not allowed -> leave automatically.
	bot.handleUpdate(&Update{
		UpdateID: 1,
		MyChatMember: &ChatMemberUpdated{
			Chat:          Chat{ID: -100999, Type: "supergroup", Title: "别人的群"},
			From:          User{ID: 888, Username: "stranger"},
			NewChatMember: ChatMember{Status: "member", User: User{ID: 999, IsBot: true, Username: "test_bot"}},
		},
	})
	leaves := f.callsOf("leaveChat")
	if len(leaves) != 1 {
		t.Fatalf("leaveChat calls = %d, want 1", len(leaves))
	}
	if got := int64(leaves[0].JSON["chat_id"].(float64)); got != -100999 {
		t.Fatalf("leaveChat chat_id = %d, want -100999", got)
	}

	// Allowed chat promotion does not trigger leave.
	bot.handleUpdate(&Update{
		UpdateID: 2,
		MyChatMember: &ChatMemberUpdated{
			Chat:          Chat{ID: -100123, Type: "supergroup", Title: "我的群"},
			From:          User{ID: 777, Username: "owner"},
			NewChatMember: ChatMember{Status: "administrator", User: User{ID: 999, IsBot: true, Username: "test_bot"}},
		},
	})
	if len(f.callsOf("leaveChat")) != 1 {
		t.Fatalf("leaveChat should not be called for allowed chat, calls = %d", len(f.callsOf("leaveChat")))
	}

	// Removed from chat -> no leave call.
	bot.handleUpdate(&Update{
		UpdateID: 3,
		MyChatMember: &ChatMemberUpdated{
			Chat:          Chat{ID: -100999, Type: "supergroup", Title: "别人的群"},
			From:          User{ID: 888, Username: "stranger"},
			NewChatMember: ChatMember{Status: "left", User: User{ID: 999, IsBot: true, Username: "test_bot"}},
		},
	})
	if len(f.callsOf("leaveChat")) != 1 {
		t.Fatalf("leaveChat should not be called when already left, calls = %d", len(f.callsOf("leaveChat")))
	}

	// Private chat membership updates must never trigger leaveChat.
	bot.handleUpdate(&Update{
		UpdateID: 4,
		MyChatMember: &ChatMemberUpdated{
			Chat:          Chat{ID: 8042449702, Type: "private"},
			From:          User{ID: 8042449702, Username: "owner"},
			NewChatMember: ChatMember{Status: "member", User: User{ID: 999, IsBot: true, Username: "test_bot"}},
		},
	})
	if len(f.callsOf("leaveChat")) != 1 {
		t.Fatalf("leaveChat must not be called for private chats, calls = %d", len(f.callsOf("leaveChat")))
	}
}

func TestRemovedFromAllowlistSkipsCallbackAndKick(t *testing.T) {
	f := newFakeTelegram(t)
	bot, _ := newTestBot(t, f, 10*time.Minute, false)
	alice := User{ID: 1001, FirstName: "Alice", Username: "alice"}
	chatID := int64(-100123)
	bot.handleUpdate(joinUpdate(1, chatID, alice))

	pending := bot.snapshotPending(t)
	var p *Pending
	for _, v := range pending {
		p = v
	}
	buttons := parseKeyboard(t, f.callsOf("sendPhoto")[0].Form["reply_markup"])
	correctIdx := -1
	for i, btn := range buttons {
		if btn.Text == p.Answer {
			correctIdx = i
		}
	}

	// Simulate the chat being removed from the allowlist at runtime.
	bot.mu.Lock()
	bot.allowed = map[int64]struct{}{}
	p.ExpiresAt = time.Now().Add(-time.Second)
	bot.mu.Unlock()

	// Callback is ignored.
	bot.handleUpdate(&Update{
		UpdateID: 2,
		CallbackQuery: &CallbackQuery{
			ID:      "cb-after-removal",
			From:    alice,
			Message: &Message{MessageID: p.CaptchaMsgID, Chat: Chat{ID: chatID}},
			Data:    buttons[correctIdx].CallbackData,
		},
	})
	answers := f.callsOf("answerCallbackQuery")
	last := answers[len(answers)-1]
	if !strings.Contains(last.JSON["text"].(string), "未启用") {
		t.Fatalf("unexpected answer after allowlist removal: %#v", last.JSON)
	}
	if len(f.callsOf("restrictChatMember")) != 1 {
		t.Fatalf("restrictChatMember calls = %d, want only initial mute", len(f.callsOf("restrictChatMember")))
	}

	// Expiry timer skips kick/cleanup for the no-longer-allowed chat.
	bot.onTimer(p.Token)
	if len(f.callsOf("banChatMember")) != 0 {
		t.Fatal("must not ban in chat removed from allowlist")
	}
	if len(f.callsOf("deleteMessage")) != 0 {
		t.Fatal("must not delete messages in chat removed from allowlist")
	}
	if len(bot.snapshotPending(t)) != 0 {
		t.Fatal("pending should be dropped after expiry")
	}
}

func TestCleanupStaleTempFiles(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("TMPDIR", dir)
	f := newFakeTelegram(t)
	bot, _ := newTestBot(t, f, 10*time.Minute, true)

	writeFile := func(name string, mod time.Time) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte("data"), 0o600); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
		if !mod.IsZero() {
			if err := os.Chtimes(path, mod, mod); err != nil {
				t.Fatalf("chtimes %s: %v", name, err)
			}
		}
		return path
	}
	oldTime := time.Now().Add(-2 * time.Hour)
	oldMedia := writeFile("tgbot-media-old", oldTime)
	freshMedia := writeFile("tgbot-media-fresh", time.Time{})
	otherFile := writeFile("other-file", oldTime)

	bot.cleanupStaleTempFiles(time.Now().Add(-time.Hour))

	if _, err := os.Stat(oldMedia); !os.IsNotExist(err) {
		t.Fatalf("stale temp media should be removed, stat err = %v", err)
	}
	if _, err := os.Stat(freshMedia); err != nil {
		t.Fatalf("fresh temp media should be kept: %v", err)
	}
	if _, err := os.Stat(otherFile); err != nil {
		t.Fatalf("unrelated file should be kept: %v", err)
	}
}

func TestBotRunPollingAndGracefulStop(t *testing.T) {
	f := newFakeTelegram(t)
	f.mu.Lock()
	f.updates = []Update{*joinUpdate(10, -100123, User{ID: 1001, FirstName: "Alice", Username: "alice"})}
	f.mu.Unlock()

	bot, cfg := newTestBot(t, f, 10*time.Minute, true)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- bot.Run(ctx) }()

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) && len(f.callsOf("sendPhoto")) == 0 {
		time.Sleep(10 * time.Millisecond)
	}
	if len(f.callsOf("sendPhoto")) != 1 {
		t.Fatalf("sendPhoto calls = %d, want 1", len(f.callsOf("sendPhoto")))
	}

	// Let the poll loop confirm the update and persist the new offset.
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		calls := f.callsOf("getUpdates")
		if len(calls) >= 2 {
			if off, ok := calls[len(calls)-1].JSON["offset"].(float64); ok && int64(off) == 11 {
				break
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	ups := f.callsOf("getUpdates")
	if len(ups) == 0 {
		t.Fatal("getUpdates was never called")
	}
	allowed, _ := ups[0].JSON["allowed_updates"].([]any)
	joined := false
	for _, a := range allowed {
		if a == "message" || a == "callback_query" {
			joined = true
		}
	}
	if !joined {
		t.Fatalf("allowed_updates = %#v", ups[0].JSON["allowed_updates"])
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run returned error: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Run did not stop after context cancel")
	}

	data, err := os.ReadFile(cfg.DataFile)
	if err != nil {
		t.Fatalf("read state file: %v", err)
	}
	var st persistedState
	if err := json.Unmarshal(data, &st); err != nil {
		t.Fatalf("parse state file: %v", err)
	}
	if st.UpdateOffset < 11 {
		t.Fatalf("update_offset = %d, want >= 11", st.UpdateOffset)
	}
	if len(st.Pending) != 1 {
		t.Fatalf("pending in state = %d, want 1", len(st.Pending))
	}
}
