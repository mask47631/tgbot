package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	callbackPrefix = "v:"
	// timeoutNoticeTTL is how long the "removed from group" notice stays
	// in the chat before being deleted automatically.
	timeoutNoticeTTL = 2 * time.Minute
	adminWarnEvery   = 5 * time.Minute

	mediaConcurrency    = 2
	maxTweetMedia       = 10
	photoMaxBytes       = 10 << 20
	defaultMaxVideoMB   = 45
	tweetCommandTimeout = 30 * time.Minute

	tempMediaPrefix     = "tgbot-media-"
	tempMediaMaxAge     = time.Hour
	tempCleanupInterval = 30 * time.Minute
)

// ephemeralReplyTTL is how long command error/notice replies stay in chat
// before being deleted automatically. Variable so tests can shorten it.
var ephemeralReplyTTL = 2 * time.Minute

type pendingKey struct {
	ChatID int64
	UserID int64
}

type Pending struct {
	Token         string    `json:"token"`
	ChatID        int64     `json:"chat_id"`
	ChatTitle     string    `json:"chat_title,omitempty"`
	UserID        int64     `json:"user_id"`
	DisplayName   string    `json:"display_name"`
	CaptchaMsgID  int       `json:"captcha_msg_id"`
	Answer        string    `json:"answer"`
	Options       []string  `json:"options"`
	CreatedAt     time.Time `json:"created_at"`
	ExpiresAt     time.Time `json:"expires_at"`
	WrongAttempts int       `json:"wrong_attempts"`
}

type Bot struct {
	cfg   Config
	api   *API
	store *Store
	log   *slog.Logger
	me    *User

	mu            sync.Mutex
	byToken       map[string]*Pending
	byUser        map[pendingKey]string
	timers        map[string]*time.Timer
	offset        int64
	lastWarn      map[int64]time.Time
	allowed       map[int64]struct{}
	allowedUsers  map[int64]struct{}
	twitter       *TwitterClient
	mediaSem      chan struct{}
	maxVideoBytes int64
}

func NewBot(cfg Config, api *API, store *Store, log *slog.Logger, me *User) (*Bot, error) {
	b := &Bot{
		cfg:          cfg,
		api:          api,
		store:        store,
		log:          log,
		me:           me,
		byToken:      make(map[string]*Pending),
		byUser:       make(map[pendingKey]string),
		timers:       make(map[string]*time.Timer),
		lastWarn:     make(map[int64]time.Time),
		allowed:      make(map[int64]struct{}),
		allowedUsers: make(map[int64]struct{}),
		twitter:      NewTwitterClient(cfg.RSSHubBase, log),
		mediaSem:     make(chan struct{}, mediaConcurrency),
	}
	for _, id := range cfg.AllowedChats {
		b.allowed[id] = struct{}{}
	}
	for _, id := range cfg.AllowedUsers {
		b.allowedUsers[id] = struct{}{}
	}
	maxVideoMB := cfg.MaxVideoMB
	if maxVideoMB <= 0 {
		maxVideoMB = defaultMaxVideoMB
	}
	b.maxVideoBytes = int64(maxVideoMB) << 20
	st, err := store.Load()
	if err != nil {
		return nil, err
	}
	b.offset = st.UpdateOffset
	for _, p := range st.Pending {
		if p == nil || p.Token == "" || len(p.Options) == 0 || p.Answer == "" {
			continue
		}
		if _, dup := b.byToken[p.Token]; dup {
			continue
		}
		if _, dup := b.byUser[pendingKey{p.ChatID, p.UserID}]; dup {
			continue
		}
		b.byToken[p.Token] = p
		b.byUser[pendingKey{p.ChatID, p.UserID}] = p.Token
	}
	if len(b.byToken) > 0 || b.offset > 0 {
		log.Info("loaded state", "path", cfg.DataFile, "pending", len(b.byToken), "update_offset", b.offset)
	}
	return b, nil
}

// RecoverPending resumes verification timers after a restart and immediately
// expires any pending entries that timed out while the bot was offline.
func (b *Bot) RecoverPending() {
	b.mu.Lock()
	now := time.Now()
	var expired []*Pending
	tokens := make([]string, 0, len(b.byToken))
	for tok := range b.byToken {
		tokens = append(tokens, tok)
	}
	sort.Strings(tokens)
	for _, tok := range tokens {
		p := b.byToken[tok]
		if !now.Before(p.ExpiresAt) {
			pCopy := *p
			expired = append(expired, &pCopy)
			b.removeLocked(p)
		} else {
			b.scheduleLocked(p)
		}
	}
	active := len(b.byToken)
	b.mu.Unlock()
	if active > 0 {
		b.log.Info("resumed pending verifications", "count", active)
	}
	for _, p := range expired {
		p := p
		go b.kickExpired(p, "expired_while_offline")
	}
	if len(expired) > 0 {
		b.log.Info("found expired verifications while offline", "count", len(expired))
	}
}

func (b *Bot) persistLocked() {
	st := &persistedState{UpdateOffset: b.offset}
	for _, p := range b.byToken {
		st.Pending = append(st.Pending, p)
	}
	sort.Slice(st.Pending, func(i, j int) bool {
		return st.Pending[i].ExpiresAt.Before(st.Pending[j].ExpiresAt)
	})
	if err := b.store.Save(st); err != nil {
		b.log.Error("save state failed", "path", b.cfg.DataFile, "error", err.Error())
	}
}

func (b *Bot) scheduleLocked(p *Pending) {
	if t, ok := b.timers[p.Token]; ok {
		t.Stop()
		delete(b.timers, p.Token)
	}
	token := p.Token
	d := time.Until(p.ExpiresAt)
	if d < 0 {
		d = 0
	}
	b.timers[token] = time.AfterFunc(d, func() { b.onTimer(token) })
}

func (b *Bot) removeLocked(p *Pending) {
	if t, ok := b.timers[p.Token]; ok {
		t.Stop()
		delete(b.timers, p.Token)
	}
	delete(b.byToken, p.Token)
	key := pendingKey{p.ChatID, p.UserID}
	if tok, ok := b.byUser[key]; ok && tok == p.Token {
		delete(b.byUser, key)
	}
	b.persistLocked()
}

func (b *Bot) onTimer(token string) {
	b.mu.Lock()
	p := b.byToken[token]
	if p == nil {
		b.mu.Unlock()
		return
	}
	if rem := time.Until(p.ExpiresAt); rem > 0 {
		b.scheduleLocked(p)
		b.mu.Unlock()
		return
	}
	pCopy := *p
	b.removeLocked(p)
	b.mu.Unlock()
	b.kickExpired(&pCopy, "timeout")
}

func (b *Bot) Run(ctx context.Context) error {
	b.log.Info("starting bot",
		"bot_id", b.me.ID,
		"bot_username", b.me.Username,
		"allowed_chats", b.cfg.AllowedChats,
		"allowed_users", b.cfg.AllowedUsers,
		"leave_unknown_chats", b.cfg.LeaveUnknownChats,
		"timeout", b.cfg.Timeout.String(),
		"max_video_mb", b.maxVideoBytes>>20,
		"api_base", b.cfg.APIBase,
		"rsshub_base", b.cfg.RSSHubBase,
		"data_file", b.cfg.DataFile,
		"log_file", b.cfg.LogFile,
		"debug", b.cfg.Debug,
		"notify", b.cfg.Notify,
	)
	b.cleanupStaleTempFiles(time.Now().Add(-tempMediaMaxAge))
	go b.tempCleanupLoop(ctx)
	backoff := time.Second
	for {
		if ctx.Err() != nil {
			return nil
		}
		b.mu.Lock()
		offset := b.offset
		b.mu.Unlock()
		pollCtx, cancel := context.WithTimeout(ctx, 40*time.Second)
		updates, err := b.api.GetUpdates(pollCtx, offset, 25)
		cancel()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			var ae *APIError
			if errors.As(err, &ae) {
				if ae.Code == 401 || ae.Code == 404 {
					return fmt.Errorf("getUpdates rejected, check bot token: %w", err)
				}
				if ae.Code == 409 {
					b.log.Error("getUpdates conflict: another bot instance is polling or a webhook is configured; retrying", "error", err.Error())
					sleepCtx(ctx, 10*time.Second)
					continue
				}
			}
			b.log.Warn("getUpdates failed, retrying", "backoff_s", int(backoff.Seconds()), "error", err.Error())
			sleepCtx(ctx, backoff)
			backoff *= 2
			if backoff > 30*time.Second {
				backoff = 30 * time.Second
			}
			continue
		}
		backoff = time.Second
		if len(updates) == 0 {
			sleepCtx(ctx, 150*time.Millisecond)
			continue
		}
		for i := range updates {
			u := &updates[i]
			b.log.Debug("update received", "update_id", u.UpdateID, "type", updateType(u))
			b.handleUpdate(u)
			b.mu.Lock()
			if u.UpdateID+1 > b.offset {
				b.offset = u.UpdateID + 1
			}
			b.persistLocked()
			b.mu.Unlock()
		}
	}
}

func (b *Bot) tempCleanupLoop(ctx context.Context) {
	ticker := time.NewTicker(tempCleanupInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			b.cleanupStaleTempFiles(time.Now().Add(-tempMediaMaxAge))
		}
	}
}

// cleanupStaleTempFiles removes leftover tgbot media temp files older than the
// cutoff to keep disk usage low.
func (b *Bot) cleanupStaleTempFiles(cutoff time.Time) {
	dir := os.TempDir()
	entries, err := os.ReadDir(dir)
	if err != nil {
		b.log.Warn("scan temp dir failed", "dir", dir, "error", err.Error())
		return
	}
	removed := 0
	var freed int64
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasPrefix(entry.Name(), tempMediaPrefix) {
			continue
		}
		info, err := entry.Info()
		if err != nil || info.ModTime().After(cutoff) {
			continue
		}
		path := filepath.Join(dir, entry.Name())
		if err := os.Remove(path); err != nil {
			b.log.Warn("remove stale temp media failed", "path", path, "error", err.Error())
			continue
		}
		removed++
		freed += info.Size()
	}
	if removed > 0 {
		b.log.Info("cleaned stale temp media files", "dir", dir, "removed", removed, "freed_bytes", freed)
	}
}

func updateType(u *Update) string {
	switch {
	case u.Message != nil:
		return "message"
	case u.ChannelPost != nil:
		return "channel_post"
	case u.CallbackQuery != nil:
		return "callback_query"
	case u.MyChatMember != nil:
		return "my_chat_member"
	default:
		return "unknown"
	}
}

func (b *Bot) handleUpdate(u *Update) {
	switch {
	case u.Message != nil:
		b.handleMessage(u.Message)
	case u.ChannelPost != nil:
		b.handleChannelMessage(u.ChannelPost)
	case u.CallbackQuery != nil:
		b.handleCallback(u.CallbackQuery)
	case u.MyChatMember != nil:
		b.handleMyChatMember(u.MyChatMember)
	default:
		b.log.Debug("ignored update", "update_id", u.UpdateID, "type", updateType(u))
	}
}

func (b *Bot) handleMessage(msg *Message) {
	if len(msg.NewChatMembers) > 0 {
		b.handleNewMembers(msg)
	}
	if msg.Text != "" {
		b.handleCommand(msg)
	}
}

func (b *Bot) handleChannelMessage(msg *Message) {
	if msg.Text != "" {
		b.handleCommand(msg)
	}
}

func (b *Bot) handleMyChatMember(ev *ChatMemberUpdated) {
	status := ev.NewChatMember.Status
	attrs := []any{
		"chat_id", ev.Chat.ID,
		"chat_title", ev.Chat.Title,
		"status", status,
		"by_user_id", ev.From.ID,
		"by_username", ev.From.Username,
	}
	if status == "administrator" || status == "creator" {
		b.log.Info("bot membership updated", attrs...)
	} else if status == "left" || status == "kicked" {
		b.log.Warn("bot is no longer in chat", attrs...)
	} else {
		b.log.Info("bot membership updated", attrs...)
	}
	if b.cfg.LeaveUnknownChats && ev.Chat.Type != "private" && status != "left" && status != "kicked" && !b.isAllowedChat(ev.Chat.ID) {
		b.log.Info("leaving non-allowed chat", "chat_id", ev.Chat.ID, "chat_title", ev.Chat.Title, "status", status)
		if err := b.api.LeaveChat(context.Background(), ev.Chat.ID); err != nil {
			b.log.Warn("leaveChat failed for non-allowed chat", "chat_id", ev.Chat.ID, "error", err.Error())
		} else {
			b.log.Info("left non-allowed chat", "chat_id", ev.Chat.ID, "chat_title", ev.Chat.Title)
		}
	}
}

// isAllowedChat reports whether the chat is in the configured allowlist.
// The allowlist is fixed at startup, so no lock is needed.
func (b *Bot) isAllowedChat(chatID int64) bool {
	_, ok := b.allowed[chatID]
	return ok
}

func (b *Bot) isPrivateUserAllowed(userID int64) bool {
	_, ok := b.allowedUsers[userID]
	return ok
}

func (b *Bot) handleNewMembers(msg *Message) {
	if !b.isAllowedChat(msg.Chat.ID) {
		b.log.Info("ignored new member: chat not in allowed list",
			"chat_id", msg.Chat.ID,
			"chat_title", msg.Chat.Title,
		)
		return
	}
	for i := range msg.NewChatMembers {
		u := msg.NewChatMembers[i]
		if u.IsBot || u.ID == b.me.ID {
			continue
		}
		b.log.Info("new member joined",
			"chat_id", msg.Chat.ID,
			"chat_title", msg.Chat.Title,
			"user_id", u.ID,
			"username", u.Username,
			"display_name", u.Display(),
			"join_message_id", msg.MessageID,
		)
		if err := b.startVerification(msg.Chat, u, msg.MessageID); err != nil {
			b.log.Error("start verification failed", "chat_id", msg.Chat.ID, "user_id", u.ID, "error", err.Error())
		}
	}
}

func (b *Bot) deleteOldPending(key pendingKey) {
	b.mu.Lock()
	oldTok, ok := b.byUser[key]
	if !ok {
		b.mu.Unlock()
		return
	}
	old := b.byToken[oldTok]
	if old == nil {
		delete(b.byUser, key)
		b.mu.Unlock()
		return
	}
	oldCopy := *old
	b.removeLocked(old)
	b.mu.Unlock()
	b.log.Info("replacing existing pending verification", "chat_id", key.ChatID, "user_id", key.UserID, "old_captcha_msg_id", oldCopy.CaptchaMsgID)
	_ = b.deleteMessage(oldCopy.ChatID, oldCopy.CaptchaMsgID, "replaced_by_new_verification")
}

func (b *Bot) startVerification(chat Chat, u User, joinMsgID int) error {
	key := pendingKey{ChatID: chat.ID, UserID: u.ID}
	b.deleteOldPending(key)

	answer, options := generateCaptchaChallenge()
	img, err := renderCaptcha(answer)
	if err != nil {
		return fmt.Errorf("render captcha: %w", err)
	}
	token, err := randomToken(8)
	if err != nil {
		return fmt.Errorf("generate verification token: %w", err)
	}

	now := time.Now()
	expires := now.Add(b.cfg.Timeout)
	if err := b.api.RestrictChatMember(context.Background(), chat.ID, u.ID, allPermissions(false), expires.Unix()); err != nil {
		b.log.Error("restrict new member failed",
			"chat_id", chat.ID,
			"chat_title", chat.Title,
			"user_id", u.ID,
			"username", u.Username,
			"error", err.Error(),
		)
		lower := strings.ToLower(err.Error())
		if strings.Contains(lower, "chat_admin_required") || strings.Contains(lower, "not enough rights") {
			b.warnChatThrottled(chat.ID, "⚠️ 机器人权限不足，无法禁言新成员。请将机器人设为管理员，并开启「封禁用户」权限。")
		}
		return fmt.Errorf("restrict new member: %w", err)
	}
	b.log.Debug("new member muted", "chat_id", chat.ID, "user_id", u.ID, "until", expires.Format(time.RFC3339))

	display := u.Display()
	captchaMsgID, err := b.api.SendPhoto(
		context.Background(),
		chat.ID,
		img,
		b.buildCaptchaCaption(display),
		buildKeyboard(token, options),
		joinMsgID,
	)
	if err != nil {
		b.restorePermissions(chat.ID, u.ID, "rollback_send_captcha_failed")
		return fmt.Errorf("send captcha: %w", err)
	}

	p := &Pending{
		Token:        token,
		ChatID:       chat.ID,
		ChatTitle:    chat.Title,
		UserID:       u.ID,
		DisplayName:  display,
		CaptchaMsgID: captchaMsgID,
		Answer:       answer,
		Options:      options,
		CreatedAt:    now,
		ExpiresAt:    expires,
	}
	b.mu.Lock()
	b.byToken[p.Token] = p
	b.byUser[key] = p.Token
	b.scheduleLocked(p)
	b.persistLocked()
	b.mu.Unlock()

	b.log.Info("captcha sent",
		"chat_id", chat.ID,
		"chat_title", chat.Title,
		"user_id", u.ID,
		"username", u.Username,
		"captcha_msg_id", captchaMsgID,
		"expires_at", expires.Format(time.RFC3339),
		"timeout", b.cfg.Timeout.String(),
	)
	b.log.Debug("captcha challenge", "user_id", u.ID, "answer", answer, "options", options)
	return nil
}

func (b *Bot) buildCaptchaCaption(display string) string {
	return fmt.Sprintf(
		"👋 <b>%s</b>，欢迎加入本群！\n请在 <b>%s</b> 内点击下方与图片中验证码一致的选项完成验证，超时将被移出群组。",
		html.EscapeString(display),
		formatDurationCN(b.cfg.Timeout),
	)
}

func formatDurationCN(d time.Duration) string {
	d = d.Round(time.Second)
	if d < time.Minute {
		return fmt.Sprintf("%d 秒", int(d.Seconds()))
	}
	m := int(d / time.Minute)
	s := int((d % time.Minute) / time.Second)
	if s == 0 {
		return fmt.Sprintf("%d 分钟", m)
	}
	return fmt.Sprintf("%d 分 %d 秒", m, s)
}

func buildKeyboard(token string, options []string) string {
	rows := make([][]map[string]string, 0, 2)
	for i := 0; i < len(options); i += 2 {
		row := make([]map[string]string, 0, 2)
		for j := i; j < len(options) && j < i+2; j++ {
			row = append(row, map[string]string{
				"text":          options[j],
				"callback_data": fmt.Sprintf("%s%s:%d", callbackPrefix, token, j),
			})
		}
		rows = append(rows, row)
	}
	raw, _ := json.Marshal(map[string]any{"inline_keyboard": rows})
	return string(raw)
}

func parseCallbackData(data string) (token string, idx int, ok bool) {
	if !strings.HasPrefix(data, callbackPrefix) {
		return "", 0, false
	}
	rest := strings.TrimPrefix(data, callbackPrefix)
	pos := strings.LastIndex(rest, ":")
	if pos <= 0 || pos == len(rest)-1 {
		return "", 0, false
	}
	idx, err := strconv.Atoi(rest[pos+1:])
	if err != nil {
		return "", 0, false
	}
	return rest[:pos], idx, true
}

func (b *Bot) restorePermissions(chatID, userID int64, reason string) error {
	ctx := context.Background()
	var perms ChatPermissions
	chat, err := b.api.GetChat(ctx, chatID)
	if err == nil && chat != nil && chat.Permissions != nil {
		perms = *chat.Permissions
		b.log.Debug("restoring chat default permissions", "chat_id", chatID, "user_id", userID, "reason", reason)
	} else {
		if err != nil {
			b.log.Warn("getChat failed while restoring permissions, fallback to full permissions",
				"chat_id", chatID, "user_id", userID, "reason", reason, "error", err.Error())
		} else {
			b.log.Debug("chat has no default permissions field, fallback to full permissions",
				"chat_id", chatID, "user_id", userID, "reason", reason)
		}
		perms = allPermissions(true)
	}
	if err := b.api.RestrictChatMember(ctx, chatID, userID, perms, 0); err != nil {
		b.log.Error("restore permissions failed",
			"chat_id", chatID, "user_id", userID, "reason", reason, "error", err.Error())
		return err
	}
	b.log.Debug("permissions restored", "chat_id", chatID, "user_id", userID, "reason", reason)
	return nil
}

func (b *Bot) handleCallback(cq *CallbackQuery) {
	ctx := context.Background()
	chatID := int64(0)
	if cq.Message != nil {
		chatID = cq.Message.Chat.ID
	}
	if chatID == 0 || !b.isAllowedChat(chatID) {
		b.log.Info("ignored callback: chat not in allowed list",
			"chat_id", chatID, "user_id", cq.From.ID)
		b.answerCallback(ctx, cq.ID, "本群未启用验证功能", true)
		return
	}
	token, idx, ok := parseCallbackData(cq.Data)
	if !ok {
		b.log.Debug("callback with malformed data", "callback_id", cq.ID, "user_id", cq.From.ID, "data", cq.Data)
		b.answerCallback(ctx, cq.ID, "无效的验证请求", false)
		return
	}

	b.mu.Lock()
	p := b.byToken[token]
	if p == nil {
		b.mu.Unlock()
		b.log.Debug("callback for unknown or finished verification", "callback_id", cq.ID, "user_id", cq.From.ID)
		b.answerCallback(ctx, cq.ID, "验证已失效或已完成", false)
		return
	}
	if cq.From.ID != p.UserID {
		b.mu.Unlock()
		b.log.Info("callback from wrong user rejected",
			"chat_id", p.ChatID, "owner_user_id", p.UserID, "clicker_user_id", cq.From.ID, "clicker_username", cq.From.Username)
		b.answerCallback(ctx, cq.ID, "这不是你的验证码，请由本人操作", true)
		return
	}
	if cq.Message != nil && cq.Message.Chat.ID != p.ChatID {
		b.mu.Unlock()
		b.log.Warn("callback chat mismatch", "expected_chat_id", p.ChatID, "got_chat_id", cq.Message.Chat.ID, "user_id", cq.From.ID)
		b.answerCallback(ctx, cq.ID, "验证已失效或已完成", false)
		return
	}
	if !time.Now().Before(p.ExpiresAt) {
		pCopy := *p
		b.removeLocked(p)
		b.mu.Unlock()
		b.log.Info("callback after expiry", "chat_id", pCopy.ChatID, "user_id", pCopy.UserID)
		b.answerCallback(ctx, cq.ID, "验证已超时，正在移出群组", true)
		go b.kickExpired(&pCopy, "expired_on_click")
		return
	}
	if idx < 0 || idx >= len(p.Options) {
		b.mu.Unlock()
		b.answerCallback(ctx, cq.ID, "无效的验证选项", false)
		return
	}
	if p.Options[idx] != p.Answer {
		p.WrongAttempts++
		attempts := p.WrongAttempts
		selected := p.Options[idx]
		remaining := time.Until(p.ExpiresAt)
		chatID, userID := p.ChatID, p.UserID
		b.persistLocked()
		b.mu.Unlock()
		b.log.Info("wrong captcha option clicked",
			"chat_id", chatID, "user_id", userID, "username", cq.From.Username, "selected", selected, "attempts", attempts)
		b.answerCallback(ctx, cq.ID, fmt.Sprintf("验证码错误（已错误 %d 次），请在剩余 %s 内重新选择", attempts, formatDurationCN(remaining)), true)
		return
	}

	pCopy := *p
	pCopy.Options = append([]string(nil), p.Options...)
	b.removeLocked(p)
	b.mu.Unlock()

	b.log.Info("captcha passed",
		"chat_id", pCopy.ChatID,
		"chat_title", pCopy.ChatTitle,
		"user_id", pCopy.UserID,
		"username", cq.From.Username,
		"elapsed", time.Since(pCopy.CreatedAt).Round(time.Millisecond).String(),
		"wrong_attempts", pCopy.WrongAttempts,
	)
	b.answerCallback(ctx, cq.ID, "验证通过，欢迎加入！", false)
	if err := b.restorePermissions(pCopy.ChatID, pCopy.UserID, "captcha_passed"); err != nil {
		b.warnChatThrottled(pCopy.ChatID, "⚠️ 已验证成员的发言权限恢复失败，请管理员检查机器人权限。")
	}
	b.cleanupCaptchaMessage(&pCopy, true)
}

func (b *Bot) cleanupCaptchaMessage(p *Pending, passed bool) {
	if err := b.deleteMessage(p.ChatID, p.CaptchaMsgID, map[bool]string{true: "captcha_passed", false: "captcha_expired"}[passed]); err != nil {
		if !passed {
			return
		}
		// Fallback when deletion is not possible: update the caption and strip buttons.
		caption := fmt.Sprintf("✅ <b>%s</b> 已通过验证，欢迎加入！", html.EscapeString(p.DisplayName))
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if eerr := b.api.EditMessageCaption(ctx, p.ChatID, p.CaptchaMsgID, caption); eerr != nil {
			b.log.Warn("cleanup captcha message failed",
				"chat_id", p.ChatID, "user_id", p.UserID, "captcha_msg_id", p.CaptchaMsgID, "error", eerr.Error())
		}
	}
}

func (b *Bot) kickExpired(p *Pending, reason string) {
	if !b.isAllowedChat(p.ChatID) {
		b.log.Info("skip kick: chat not in allowed list",
			"chat_id", p.ChatID, "user_id", p.UserID, "reason", reason)
		return
	}
	b.log.Info("verification expired, kicking user",
		"chat_id", p.ChatID,
		"chat_title", p.ChatTitle,
		"user_id", p.UserID,
		"display_name", p.DisplayName,
		"reason", reason,
		"captcha_msg_id", p.CaptchaMsgID,
	)
	ctx := context.Background()
	err := b.api.BanChatMember(ctx, p.ChatID, p.UserID)
	kicked := err == nil
	if err != nil {
		lower := strings.ToLower(err.Error())
		var ae *APIError
		switch {
		case errors.As(err, &ae) && (strings.Contains(lower, "user not found") || strings.Contains(lower, "user_not_participant")):
			b.log.Info("user already left chat, skip kick", "chat_id", p.ChatID, "user_id", p.UserID)
		case errors.As(err, &ae) && (strings.Contains(lower, "chat_admin_required") || strings.Contains(lower, "not enough rights")):
			b.log.Error("kick failed: bot lacks admin permission",
				"chat_id", p.ChatID, "user_id", p.UserID, "error", err.Error())
			b.warnChatThrottled(p.ChatID, "⚠️ 机器人权限不足，无法移出未通过验证的成员。请将机器人设为管理员并开启「封禁用户」权限。")
		default:
			b.log.Error("kick failed", "chat_id", p.ChatID, "user_id", p.UserID, "error", err.Error())
		}
	} else {
		b.log.Info("user kicked", "chat_id", p.ChatID, "user_id", p.UserID, "display_name", p.DisplayName, "reason", reason)
		// Lift the ban right away so the user can rejoin via invite link and retry.
		if uerr := b.api.UnbanChatMember(ctx, p.ChatID, p.UserID); uerr != nil {
			b.log.Error("unban after kick failed: user cannot rejoin until manually unbanned",
				"chat_id", p.ChatID, "user_id", p.UserID, "error", uerr.Error())
			b.warnChatThrottled(p.ChatID, "⚠️ 超时成员已被移出，但自动解封失败，需管理员手动解封后才能重新进群。")
		} else {
			b.log.Debug("user unbanned after kick, can rejoin via invite link", "chat_id", p.ChatID, "user_id", p.UserID)
		}
	}
	b.cleanupCaptchaMessage(p, false)
	if kicked && b.cfg.Notify {
		b.sendTimeoutNotice(p)
	}
}

func (b *Bot) sendTimeoutNotice(p *Pending) {
	text := fmt.Sprintf("⏰ <b>%s</b> 未在规定时间内完成验证，已被移出群组。", html.EscapeString(p.DisplayName))
	msgID, err := b.api.SendMessage(context.Background(), p.ChatID, text)
	if err != nil {
		b.log.Warn("send timeout notice failed", "chat_id", p.ChatID, "user_id", p.UserID, "error", err.Error())
		return
	}
	b.log.Debug("timeout notice sent", "chat_id", p.ChatID, "notice_msg_id", msgID)
	time.AfterFunc(timeoutNoticeTTL, func() {
		_ = b.deleteMessage(p.ChatID, msgID, "timeout_notice_cleanup")
	})
}

func (b *Bot) deleteMessage(chatID int64, messageID int, reason string) error {
	if messageID <= 0 {
		return nil
	}
	ctx := context.Background()
	err := b.api.DeleteMessage(ctx, chatID, messageID)
	if err != nil {
		var ae *APIError
		if errors.As(err, &ae) && ae.Code == 400 {
			b.log.Debug("deleteMessage rejected", "chat_id", chatID, "message_id", messageID, "reason", reason, "error", err.Error())
			return err
		}
		b.log.Warn("deleteMessage failed", "chat_id", chatID, "message_id", messageID, "reason", reason, "error", err.Error())
		return err
	}
	b.log.Debug("message deleted", "chat_id", chatID, "message_id", messageID, "reason", reason)
	return nil
}

func (b *Bot) answerCallback(ctx context.Context, callbackID, text string, alert bool) {
	if err := b.api.AnswerCallbackQuery(ctx, callbackID, text, alert); err != nil {
		b.log.Warn("answerCallbackQuery failed", "callback_id", callbackID, "error", err.Error())
	}
}

func (b *Bot) warnChatThrottled(chatID int64, text string) {
	b.mu.Lock()
	now := time.Now()
	if last, ok := b.lastWarn[chatID]; ok && now.Sub(last) < adminWarnEvery {
		b.mu.Unlock()
		return
	}
	b.lastWarn[chatID] = now
	b.mu.Unlock()
	if _, err := b.api.SendMessage(context.Background(), chatID, text); err != nil {
		b.log.Warn("send admin warning failed", "chat_id", chatID, "error", err.Error())
		return
	}
	b.log.Info("sent admin permission warning to chat", "chat_id", chatID)
}
