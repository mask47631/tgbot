package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"
)

const uploadTimeout = 30 * time.Minute

type API struct {
	baseURL string
	token   string
	client  *http.Client
	log     *slog.Logger
}

func NewAPI(baseURL, token string, log *slog.Logger) *API {
	return &API{
		baseURL: strings.TrimRight(baseURL, "/"),
		token:   token,
		client:  &http.Client{},
		log:     log,
	}
}

type APIError struct {
	Method      string
	Code        int
	Description string
	RetryAfter  int
}

func (e *APIError) Error() string {
	return fmt.Sprintf("telegram %s failed (code=%d): %s", e.Method, e.Code, e.Description)
}

type User struct {
	ID        int64  `json:"id"`
	IsBot     bool   `json:"is_bot"`
	FirstName string `json:"first_name"`
	LastName  string `json:"last_name,omitempty"`
	Username  string `json:"username,omitempty"`
}

func (u *User) Display() string {
	if u.Username != "" {
		return "@" + u.Username
	}
	name := strings.TrimSpace(u.FirstName + " " + u.LastName)
	if name == "" {
		return fmt.Sprintf("用户%d", u.ID)
	}
	return name
}

type Chat struct {
	ID          int64            `json:"id"`
	Type        string           `json:"type"`
	Title       string           `json:"title,omitempty"`
	Username    string           `json:"username,omitempty"`
	Permissions *ChatPermissions `json:"permissions,omitempty"`
}

type ChatPermissions struct {
	CanSendMessages       *bool `json:"can_send_messages,omitempty"`
	CanSendAudios         *bool `json:"can_send_audios,omitempty"`
	CanSendDocuments      *bool `json:"can_send_documents,omitempty"`
	CanSendPhotos         *bool `json:"can_send_photos,omitempty"`
	CanSendVideos         *bool `json:"can_send_videos,omitempty"`
	CanSendVideoNotes     *bool `json:"can_send_video_notes,omitempty"`
	CanSendVoiceNotes     *bool `json:"can_send_voice_notes,omitempty"`
	CanSendPolls          *bool `json:"can_send_polls,omitempty"`
	CanSendOtherMessages  *bool `json:"can_send_other_messages,omitempty"`
	CanAddWebPagePreviews *bool `json:"can_add_web_page_previews,omitempty"`
	CanChangeInfo         *bool `json:"can_change_info,omitempty"`
	CanInviteUsers        *bool `json:"can_invite_users,omitempty"`
	CanPinMessages        *bool `json:"can_pin_messages,omitempty"`
	CanManageTopics       *bool `json:"can_manage_topics,omitempty"`
}

func boolPtr(v bool) *bool { return &v }

func allPermissions(v bool) ChatPermissions {
	return ChatPermissions{
		CanSendMessages:       boolPtr(v),
		CanSendAudios:         boolPtr(v),
		CanSendDocuments:      boolPtr(v),
		CanSendPhotos:         boolPtr(v),
		CanSendVideos:         boolPtr(v),
		CanSendVideoNotes:     boolPtr(v),
		CanSendVoiceNotes:     boolPtr(v),
		CanSendPolls:          boolPtr(v),
		CanSendOtherMessages:  boolPtr(v),
		CanAddWebPagePreviews: boolPtr(v),
		CanChangeInfo:         boolPtr(v),
		CanInviteUsers:        boolPtr(v),
		CanPinMessages:        boolPtr(v),
		CanManageTopics:       boolPtr(v),
	}
}

type Message struct {
	MessageID      int      `json:"message_id"`
	From           *User    `json:"from"`
	Chat           Chat     `json:"chat"`
	Date           int64    `json:"date"`
	NewChatMembers []User   `json:"new_chat_members"`
	LeftChatMember *User    `json:"left_chat_member"`
	Text           string   `json:"text"`
	ReplyToMessage *Message `json:"reply_to_message"`
}

type CallbackQuery struct {
	ID      string   `json:"id"`
	From    User     `json:"from"`
	Message *Message `json:"message"`
	Data    string   `json:"data"`
}

type ChatMember struct {
	Status string `json:"status"`
	User   User   `json:"user"`
}

type ChatMemberUpdated struct {
	Chat          Chat       `json:"chat"`
	From          User       `json:"from"`
	Date          int64      `json:"date"`
	NewChatMember ChatMember `json:"new_chat_member"`
}

type Update struct {
	UpdateID      int64              `json:"update_id"`
	Message       *Message           `json:"message"`
	ChannelPost   *Message           `json:"channel_post"`
	CallbackQuery *CallbackQuery     `json:"callback_query"`
	MyChatMember  *ChatMemberUpdated `json:"my_chat_member"`
}

func (a *API) endpoint(method string) string {
	return a.baseURL + "/bot" + a.token + "/" + method
}

func (a *API) sanitize(s string) string {
	if a.token == "" {
		return s
	}
	return strings.ReplaceAll(s, a.token, "<token>")
}

// sanitizeError strips the bot token from transport error strings, because
// net/http includes the full request URL in its errors.
func (a *API) sanitizeError(err error) error {
	if err == nil {
		return nil
	}
	var ae *APIError
	if errors.As(err, &ae) {
		return err
	}
	// Keep cancellation sentinels intact so callers can distinguish shutdown
	// from real network failures (and don't retry during shutdown).
	if errors.Is(err, context.Canceled) {
		return context.Canceled
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return context.DeadlineExceeded
	}
	return errors.New(a.sanitize(err.Error()))
}

func sleepCtx(ctx context.Context, d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-t.C:
	}
}

func isTransient(err error) bool {
	var ae *APIError
	if errors.As(err, &ae) {
		return ae.Code >= 500 || ae.Code == 429
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	return true
}

func opCtxTimeout(parent context.Context, d time.Duration) (context.Context, context.CancelFunc) {
	if parent == nil {
		parent = context.Background()
	}
	return context.WithTimeout(parent, d)
}

func opCtx(parent context.Context) (context.Context, context.CancelFunc) {
	return opCtxTimeout(parent, 25*time.Second)
}

func (a *API) parseResponse(method string, status int, data []byte) (json.RawMessage, error) {
	var env struct {
		OK          bool            `json:"ok"`
		Result      json.RawMessage `json:"result"`
		ErrorCode   int             `json:"error_code"`
		Description string          `json:"description"`
		Parameters  *struct {
			RetryAfter int `json:"retry_after"`
		} `json:"parameters"`
	}
	if err := json.Unmarshal(data, &env); err != nil {
		desc := a.sanitize(strings.TrimSpace(string(data)))
		if len(desc) > 300 {
			desc = desc[:300]
		}
		return nil, &APIError{Method: method, Code: status, Description: fmt.Sprintf("invalid response (http %d): %s", status, desc)}
	}
	if !env.OK {
		code := env.ErrorCode
		if code == 0 {
			code = status
		}
		ae := &APIError{Method: method, Code: code, Description: a.sanitize(env.Description)}
		if env.Parameters != nil {
			ae.RetryAfter = env.Parameters.RetryAfter
		}
		return nil, ae
	}
	return env.Result, nil
}

func (a *API) doJSON(ctx context.Context, method string, body []byte) (json.RawMessage, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.endpoint(method), bytes.NewReader(body))
	if err != nil {
		return nil, a.sanitizeError(err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := a.client.Do(req)
	if err != nil {
		return nil, a.sanitizeError(err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, a.sanitizeError(err)
	}
	return a.parseResponse(method, resp.StatusCode, data)
}

// call performs a JSON Bot API request. HTTP 429 responses are retried for
// every method; network errors and 5xx responses are retried only for
// idempotent methods to avoid duplicate messages.
func (a *API) call(ctx context.Context, idempotent bool, method string, params map[string]any, out any) error {
	if params == nil {
		params = map[string]any{}
	}
	body, err := json.Marshal(params)
	if err != nil {
		return fmt.Errorf("marshal %s params: %w", method, err)
	}
	var lastErr error
	for attempt := 1; attempt <= 4; attempt++ {
		start := time.Now()
		result, err := a.doJSON(ctx, method, body)
		latency := time.Since(start)
		if err == nil {
			a.log.Debug("telegram api ok", "method", method, "attempt", attempt, "latency_ms", latency.Milliseconds())
			if out != nil && len(result) > 0 && string(result) != "null" {
				if jerr := json.Unmarshal(result, out); jerr != nil {
					return fmt.Errorf("decode %s result: %w", method, jerr)
				}
			}
			return nil
		}
		lastErr = err
		var ae *APIError
		if errors.As(err, &ae) && ae.Code == 429 && attempt < 4 {
			a.log.Warn("telegram rate limited, backing off", "method", method, "attempt", attempt, "retry_after_s", ae.RetryAfter)
			sleepCtx(ctx, time.Duration(ae.RetryAfter+1)*time.Second)
			continue
		}
		if idempotent && attempt < 4 && isTransient(err) {
			wait := time.Duration(1<<(attempt-1)) * time.Second
			a.log.Warn("telegram request failed, retrying", "method", method, "attempt", attempt, "error", err.Error())
			sleepCtx(ctx, wait)
			continue
		}
		a.log.Debug("telegram api error", "method", method, "attempt", attempt, "latency_ms", latency.Milliseconds(), "error", err.Error())
		break
	}
	return lastErr
}

func (a *API) GetMe(ctx context.Context) (*User, error) {
	c, cancel := opCtx(ctx)
	defer cancel()
	var u User
	if err := a.call(c, true, "getMe", nil, &u); err != nil {
		return nil, err
	}
	return &u, nil
}

type BotCommand struct {
	Command     string `json:"command"`
	Description string `json:"description"`
}

func (a *API) SetMyCommands(ctx context.Context, commands []BotCommand) error {
	c, cancel := opCtx(ctx)
	defer cancel()
	return a.call(c, true, "setMyCommands", map[string]any{"commands": commands}, nil)
}

func (a *API) GetUpdates(ctx context.Context, offset int64, timeoutSec int) ([]Update, error) {
	params := map[string]any{
		"offset":          offset,
		"timeout":         timeoutSec,
		"allowed_updates": []string{"message", "channel_post", "callback_query", "my_chat_member"},
	}
	var updates []Update
	if err := a.call(ctx, true, "getUpdates", params, &updates); err != nil {
		return nil, err
	}
	return updates, nil
}

func (a *API) GetChat(ctx context.Context, chatID int64) (*Chat, error) {
	c, cancel := opCtx(ctx)
	defer cancel()
	var chat Chat
	if err := a.call(c, true, "getChat", map[string]any{"chat_id": chatID}, &chat); err != nil {
		return nil, err
	}
	return &chat, nil
}

func (a *API) LeaveChat(ctx context.Context, chatID int64) error {
	c, cancel := opCtx(ctx)
	defer cancel()
	return a.call(c, true, "leaveChat", map[string]any{"chat_id": chatID}, nil)
}

func (a *API) RestrictChatMember(ctx context.Context, chatID, userID int64, perms ChatPermissions, untilDate int64) error {
	c, cancel := opCtx(ctx)
	defer cancel()
	params := map[string]any{
		"chat_id":                          chatID,
		"user_id":                          userID,
		"permissions":                      perms,
		"use_independent_chat_permissions": true,
	}
	if untilDate > 0 {
		params["until_date"] = untilDate
	}
	return a.call(c, true, "restrictChatMember", params, nil)
}

func (a *API) BanChatMember(ctx context.Context, chatID, userID int64) error {
	c, cancel := opCtx(ctx)
	defer cancel()
	params := map[string]any{
		"chat_id": chatID,
		"user_id": userID,
	}
	return a.call(c, true, "banChatMember", params, nil)
}

func (a *API) UnbanChatMember(ctx context.Context, chatID, userID int64) error {
	c, cancel := opCtx(ctx)
	defer cancel()
	params := map[string]any{
		"chat_id":        chatID,
		"user_id":        userID,
		"only_if_banned": true,
	}
	return a.call(c, true, "unbanChatMember", params, nil)
}

func (a *API) DeleteMessage(ctx context.Context, chatID int64, messageID int) error {
	c, cancel := opCtx(ctx)
	defer cancel()
	params := map[string]any{
		"chat_id":    chatID,
		"message_id": messageID,
	}
	return a.call(c, true, "deleteMessage", params, nil)
}

func (a *API) SendMessage(ctx context.Context, chatID int64, text string) (int, error) {
	return a.sendText(ctx, chatID, text, 0)
}

func (a *API) ReplyMessage(ctx context.Context, chatID int64, text string, replyTo int) (int, error) {
	return a.sendText(ctx, chatID, text, replyTo)
}

func (a *API) sendText(ctx context.Context, chatID int64, text string, replyTo int) (int, error) {
	c, cancel := opCtx(ctx)
	defer cancel()
	params := map[string]any{
		"chat_id":              chatID,
		"text":                 text,
		"parse_mode":           "HTML",
		"link_preview_options": map[string]any{"is_disabled": true},
	}
	if replyTo > 0 {
		params["reply_parameters"] = map[string]any{"message_id": replyTo, "allow_sending_without_reply": true}
	}
	var msg Message
	if err := a.call(c, false, "sendMessage", params, &msg); err != nil {
		return 0, err
	}
	return msg.MessageID, nil
}

func (a *API) EditMessageCaption(ctx context.Context, chatID int64, messageID int, caption string) error {
	c, cancel := opCtx(ctx)
	defer cancel()
	params := map[string]any{
		"chat_id":      chatID,
		"message_id":   messageID,
		"caption":      caption,
		"parse_mode":   "HTML",
		"reply_markup": map[string]any{"inline_keyboard": []any{}},
	}
	return a.call(c, true, "editMessageCaption", params, nil)
}

func (a *API) AnswerCallbackQuery(ctx context.Context, callbackID, text string, alert bool) error {
	c, cancel := opCtx(ctx)
	defer cancel()
	params := map[string]any{
		"callback_query_id": callbackID,
		"text":              text,
		"show_alert":        alert,
	}
	return a.call(c, true, "answerCallbackQuery", params, nil)
}

type uploadFile struct {
	Field       string
	Filename    string
	ContentType string
	Data        []byte
}

type PhotoData struct {
	Data        []byte
	Filename    string
	ContentType string
}

func replyParameters(replyTo int) string {
	raw, _ := json.Marshal(map[string]any{"message_id": replyTo, "allow_sending_without_reply": true})
	return string(raw)
}

// callMultipart sends a multipart/form-data Bot API request. HTTP 429
// responses are retried; network errors are not retried to avoid duplicates.
func (a *API) callMultipart(ctx context.Context, method string, fields map[string]string, files []uploadFile, out any) error {
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	for k, v := range fields {
		if err := mw.WriteField(k, v); err != nil {
			return fmt.Errorf("build %s form: %w", method, err)
		}
	}
	for _, f := range files {
		h := make(textproto.MIMEHeader)
		h.Set("Content-Disposition", fmt.Sprintf(`form-data; name=%q; filename=%q`, f.Field, f.Filename))
		if f.ContentType != "" {
			h.Set("Content-Type", f.ContentType)
		}
		part, err := mw.CreatePart(h)
		if err != nil {
			return fmt.Errorf("build %s form: %w", method, err)
		}
		if _, err := part.Write(f.Data); err != nil {
			return fmt.Errorf("build %s form: %w", method, err)
		}
	}
	if err := mw.Close(); err != nil {
		return fmt.Errorf("build %s form: %w", method, err)
	}
	contentType := mw.FormDataContentType()
	body := buf.Bytes()
	var lastErr error
	for attempt := 1; attempt <= 4; attempt++ {
		c, cancel := opCtxTimeout(ctx, uploadTimeout)
		start := time.Now()
		result, err := a.uploadOnce(c, method, contentType, body)
		cancel()
		latency := time.Since(start)
		if err == nil {
			a.log.Debug("telegram api ok", "method", method, "attempt", attempt, "latency_ms", latency.Milliseconds(), "upload_bytes", len(body))
			if out != nil && len(result) > 0 && string(result) != "null" {
				if jerr := json.Unmarshal(result, out); jerr != nil {
					return fmt.Errorf("decode %s result: %w", method, jerr)
				}
			}
			return nil
		}
		lastErr = err
		if ctx.Err() != nil {
			break
		}
		var ae *APIError
		if errors.As(err, &ae) && ae.Code == 429 && attempt < 4 {
			a.log.Warn("telegram rate limited, backing off", "method", method, "attempt", attempt, "retry_after_s", ae.RetryAfter)
			sleepCtx(ctx, time.Duration(ae.RetryAfter+1)*time.Second)
			continue
		}
		a.log.Debug("telegram api error", "method", method, "attempt", attempt, "latency_ms", latency.Milliseconds(), "error", err.Error())
		break
	}
	return lastErr
}

func (a *API) uploadOnce(ctx context.Context, method, contentType string, body []byte) (json.RawMessage, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.endpoint(method), bytes.NewReader(body))
	if err != nil {
		return nil, a.sanitizeError(err)
	}
	req.Header.Set("Content-Type", contentType)
	resp, err := a.client.Do(req)
	if err != nil {
		return nil, a.sanitizeError(err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, a.sanitizeError(err)
	}
	return a.parseResponse(method, resp.StatusCode, data)
}

func (a *API) SendPhoto(ctx context.Context, chatID int64, photo []byte, caption, replyMarkup string, replyTo int) (int, error) {
	fields := map[string]string{
		"chat_id":    strconv.FormatInt(chatID, 10),
		"caption":    caption,
		"parse_mode": "HTML",
	}
	if replyMarkup != "" {
		fields["reply_markup"] = replyMarkup
	}
	if replyTo > 0 {
		fields["reply_parameters"] = replyParameters(replyTo)
	}
	var msg Message
	err := a.callMultipart(ctx, "sendPhoto", fields, []uploadFile{
		{Field: "photo", Filename: "captcha.png", ContentType: "image/png", Data: photo},
	}, &msg)
	if err != nil {
		return 0, err
	}
	return msg.MessageID, nil
}

func (a *API) SendPhotoFile(ctx context.Context, chatID int64, data []byte, filename, contentType string, replyTo int) (int, error) {
	fields := map[string]string{"chat_id": strconv.FormatInt(chatID, 10)}
	if replyTo > 0 {
		fields["reply_parameters"] = replyParameters(replyTo)
	}
	var msg Message
	err := a.callMultipart(ctx, "sendPhoto", fields, []uploadFile{
		{Field: "photo", Filename: filename, ContentType: contentType, Data: data},
	}, &msg)
	if err != nil {
		return 0, err
	}
	return msg.MessageID, nil
}

// SendPhotos sends one photo directly, or an album when given multiple photos.
func (a *API) SendPhotos(ctx context.Context, chatID int64, photos []PhotoData, replyTo int) ([]int, error) {
	if len(photos) == 0 {
		return nil, errors.New("no photos to send")
	}
	if len(photos) == 1 {
		p := photos[0]
		id, err := a.SendPhotoFile(ctx, chatID, p.Data, p.Filename, p.ContentType, replyTo)
		if err != nil {
			return nil, err
		}
		return []int{id}, nil
	}
	type mediaItem struct {
		Type  string `json:"type"`
		Media string `json:"media"`
	}
	var msgIDs []int
	for start := 0; start < len(photos); start += 10 {
		end := start + 10
		if end > len(photos) {
			end = len(photos)
		}
		chunk := photos[start:end]
		fields := map[string]string{"chat_id": strconv.FormatInt(chatID, 10)}
		if replyTo > 0 && start == 0 {
			fields["reply_parameters"] = replyParameters(replyTo)
		}
		items := make([]mediaItem, len(chunk))
		files := make([]uploadFile, len(chunk))
		for i, p := range chunk {
			attach := fmt.Sprintf("photo%d", start+i)
			items[i] = mediaItem{Type: "photo", Media: "attach://" + attach}
			files[i] = uploadFile{Field: attach, Filename: p.Filename, ContentType: p.ContentType, Data: p.Data}
		}
		raw, err := json.Marshal(items)
		if err != nil {
			return msgIDs, err
		}
		fields["media"] = string(raw)
		var msgs []Message
		if err := a.callMultipart(ctx, "sendMediaGroup", fields, files, &msgs); err != nil {
			return msgIDs, err
		}
		for _, m := range msgs {
			msgIDs = append(msgIDs, m.MessageID)
		}
	}
	return msgIDs, nil
}

type uploadFileOnDisk struct {
	Field       string
	Filename    string
	ContentType string
	Path        string
	Size        int64
}

func buildMultipartFileEnvelope(fields map[string]string, file uploadFileOnDisk) ([]byte, []byte, string, error) {
	nonce, err := randomToken(12)
	if err != nil {
		return nil, nil, "", err
	}
	boundary := "----tgbot" + nonce
	keys := make([]string, 0, len(fields))
	for k := range fields {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var buf bytes.Buffer
	for _, k := range keys {
		buf.WriteString("--" + boundary + "\r\n")
		buf.WriteString(fmt.Sprintf("Content-Disposition: form-data; name=%q\r\n\r\n", k))
		buf.WriteString(fields[k])
		buf.WriteString("\r\n")
	}
	buf.WriteString("--" + boundary + "\r\n")
	buf.WriteString(fmt.Sprintf("Content-Disposition: form-data; name=%q; filename=%q\r\n", file.Field, file.Filename))
	buf.WriteString("Content-Type: " + file.ContentType + "\r\n\r\n")
	prefix := append([]byte(nil), buf.Bytes()...)
	suffix := []byte("\r\n--" + boundary + "--\r\n")
	return prefix, suffix, "multipart/form-data; boundary=" + boundary, nil
}

func (a *API) uploadReaderOnce(ctx context.Context, method, contentType string, contentLength int64, body io.Reader) (json.RawMessage, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.endpoint(method), body)
	if err != nil {
		return nil, a.sanitizeError(err)
	}
	req.Header.Set("Content-Type", contentType)
	req.ContentLength = contentLength
	resp, err := a.client.Do(req)
	if err != nil {
		return nil, a.sanitizeError(err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, a.sanitizeError(err)
	}
	return a.parseResponse(method, resp.StatusCode, data)
}

// callMultipartFile streams a single file upload from disk without loading
// the file into memory, so large media can be sent with low RAM usage.
func (a *API) callMultipartFile(ctx context.Context, method string, fields map[string]string, file uploadFileOnDisk, out any) error {
	prefix, suffix, contentType, err := buildMultipartFileEnvelope(fields, file)
	if err != nil {
		return err
	}
	contentLength := int64(len(prefix)) + file.Size + int64(len(suffix))
	var lastErr error
	for attempt := 1; attempt <= 4; attempt++ {
		f, err := os.Open(file.Path)
		if err != nil {
			return fmt.Errorf("open upload file: %w", err)
		}
		body := io.MultiReader(bytes.NewReader(prefix), io.NewSectionReader(f, 0, file.Size), bytes.NewReader(suffix))
		c, cancel := opCtxTimeout(ctx, uploadTimeout)
		start := time.Now()
		result, err := a.uploadReaderOnce(c, method, contentType, contentLength, body)
		cancel()
		_ = f.Close()
		latency := time.Since(start)
		if err == nil {
			a.log.Debug("telegram api ok", "method", method, "attempt", attempt, "latency_ms", latency.Milliseconds(), "upload_bytes", contentLength)
			if out != nil && len(result) > 0 && string(result) != "null" {
				if jerr := json.Unmarshal(result, out); jerr != nil {
					return fmt.Errorf("decode %s result: %w", method, jerr)
				}
			}
			return nil
		}
		lastErr = err
		if ctx.Err() != nil {
			break
		}
		var ae *APIError
		if errors.As(err, &ae) && ae.Code == 429 && attempt < 4 {
			a.log.Warn("telegram rate limited, backing off", "method", method, "attempt", attempt, "retry_after_s", ae.RetryAfter)
			sleepCtx(ctx, time.Duration(ae.RetryAfter+1)*time.Second)
			continue
		}
		a.log.Debug("telegram api error", "method", method, "attempt", attempt, "latency_ms", latency.Milliseconds(), "error", err.Error())
		break
	}
	return lastErr
}

func (a *API) SendVideo(ctx context.Context, chatID int64, filePath string, fileSize int64, filename, contentType string, replyTo int) (int, error) {
	fields := map[string]string{
		"chat_id":            strconv.FormatInt(chatID, 10),
		"supports_streaming": "true",
	}
	if replyTo > 0 {
		fields["reply_parameters"] = replyParameters(replyTo)
	}
	var msg Message
	err := a.callMultipartFile(ctx, "sendVideo", fields, uploadFileOnDisk{
		Field:       "video",
		Filename:    filename,
		ContentType: contentType,
		Path:        filePath,
		Size:        fileSize,
	}, &msg)
	if err != nil {
		return 0, err
	}
	return msg.MessageID, nil
}

func (a *API) SendAnimation(ctx context.Context, chatID int64, filePath string, fileSize int64, filename, contentType string, replyTo int) (int, error) {
	fields := map[string]string{"chat_id": strconv.FormatInt(chatID, 10)}
	if replyTo > 0 {
		fields["reply_parameters"] = replyParameters(replyTo)
	}
	var msg Message
	err := a.callMultipartFile(ctx, "sendAnimation", fields, uploadFileOnDisk{
		Field:       "animation",
		Filename:    filename,
		ContentType: contentType,
		Path:        filePath,
		Size:        fileSize,
	}, &msg)
	if err != nil {
		return 0, err
	}
	return msg.MessageID, nil
}
