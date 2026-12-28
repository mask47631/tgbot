package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"
)

const groupAnonymousBotID = 1087968824

const tweetCommandHelp = "👋 发送推文链接即可下载媒体：\n<code>/x 推文链接</code>\n\n" +
	"别名：<code>/tw</code>、<code>/twitter</code>、<code>/tweet</code>\n" +
	"也可以回复一条包含推文链接的消息并发送 <code>/x</code>。\n\n" +
	"支持图片、多图相册、视频和 GIF；仅支持公开推文。"

func defaultBotCommands() []BotCommand {
	return []BotCommand{
		{Command: "x", Description: "下载推文图片/视频：/x 推文链接"},
		{Command: "help", Description: "查看使用说明（私聊）"},
		{Command: "start", Description: "查看使用说明（私聊）"},
	}
}

var tweetCommandAliases = map[string]bool{
	"x":       true,
	"tw":      true,
	"twitter": true,
	"tweet":   true,
}

func parseCommand(text, botUsername string) (cmd, args string, ok bool) {
	text = strings.TrimSpace(text)
	if !strings.HasPrefix(text, "/") || len(text) < 2 {
		return "", "", false
	}
	var head string
	rest := ""
	if idx := strings.IndexAny(text, " \t\r\n"); idx >= 0 {
		head = text[:idx]
		rest = strings.TrimSpace(text[idx+1:])
	} else {
		head = text
	}
	head = strings.TrimPrefix(head, "/")
	if at := strings.Index(head, "@"); at >= 0 {
		target := head[at+1:]
		head = head[:at]
		if botUsername != "" && !strings.EqualFold(target, botUsername) {
			return "", "", false
		}
	}
	if head == "" {
		return "", "", false
	}
	return strings.ToLower(head), rest, true
}

func (b *Bot) hasMediaSlot() bool {
	select {
	case b.mediaSem <- struct{}{}:
		return true
	default:
		return false
	}
}

func (b *Bot) releaseMediaSlot() { <-b.mediaSem }

func (b *Bot) handleCommand(msg *Message) {
	if msg.Chat.ID == 0 {
		return
	}
	if msg.From != nil && msg.From.IsBot && msg.From.ID != groupAnonymousBotID && msg.Chat.Type != "channel" {
		return
	}
	cmd, args, ok := parseCommand(msg.Text, b.me.Username)
	if !ok {
		return
	}
	userID, username := int64(0), ""
	if msg.From != nil {
		userID, username = msg.From.ID, msg.From.Username
	}
	if msg.Chat.Type == "private" {
		if !b.isPrivateUserAllowed(userID) {
			b.log.Info("ignored private command: user not authorized",
				"command", cmd, "user_id", userID, "username", username)
			return
		}
		if cmd == "start" || cmd == "help" {
			b.log.Info("private help command", "command", cmd, "user_id", userID, "username", username)
			b.cleanupCommandMessage(msg, cmd)
			b.replyCommandText(msg, tweetCommandHelp, false)
			return
		}
	} else if !b.isAllowedChat(msg.Chat.ID) {
		b.log.Info("ignored command: chat not in allowed list",
			"command", cmd, "chat_id", msg.Chat.ID, "chat_title", msg.Chat.Title)
		return
	}
	if !tweetCommandAliases[cmd] {
		return
	}
	b.log.Info("tweet command received",
		"command", cmd,
		"chat_id", msg.Chat.ID,
		"chat_title", msg.Chat.Title,
		"chat_type", msg.Chat.Type,
		"user_id", userID,
		"username", username,
		"args", args,
	)
	// Remove the command message first (on both success and failure) so the
	// chat stays clean; the result or media is sent as a fresh message.
	b.cleanupCommandMessage(msg, cmd)
	if !b.hasMediaSlot() {
		b.replyCommandText(msg, "⏳ 当前下载任务较多，请稍后再试。", true)
		return
	}
	source := args
	if msg.ReplyToMessage != nil && msg.ReplyToMessage.Text != "" {
		source = source + "\n" + msg.ReplyToMessage.Text
	}
	if !strings.Contains(strings.ToLower(source), "http") {
		source = msg.Text
	}
	go func() {
		defer b.releaseMediaSlot()
		b.processTweetCommand(msg, source)
	}()
}

func (b *Bot) cleanupCommandMessage(msg *Message, command string) {
	if msg.MessageID <= 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := b.api.DeleteMessage(ctx, msg.Chat.ID, msg.MessageID); err != nil {
		b.log.Warn("delete command message failed; ensure bot has delete-messages permission",
			"command", command, "chat_id", msg.Chat.ID, "message_id", msg.MessageID, "error", err.Error())
		return
	}
	b.log.Debug("command message deleted", "command", command, "chat_id", msg.Chat.ID, "message_id", msg.MessageID)
}

func (b *Bot) replyCommandText(msg *Message, text string, autoDelete bool) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	noticeID, err := b.api.SendMessage(ctx, msg.Chat.ID, text)
	if err != nil {
		b.log.Warn("send command result message failed",
			"chat_id", msg.Chat.ID, "command_msg_id", msg.MessageID, "error", err.Error())
		return
	}
	if autoDelete && noticeID > 0 {
		b.log.Debug("command reply scheduled for auto deletion",
			"chat_id", msg.Chat.ID, "notice_msg_id", noticeID, "ttl", ephemeralReplyTTL.String())
		time.AfterFunc(ephemeralReplyTTL, func() {
			_ = b.deleteMessage(msg.Chat.ID, noticeID, "command_notice_cleanup")
		})
	}
}

func imageFileMeta(contentType string) (filename, mime string) {
	ct := strings.ToLower(strings.TrimSpace(strings.Split(contentType, ";")[0]))
	switch ct {
	case "image/png":
		return "photo.png", "image/png"
	case "image/webp":
		return "photo.webp", "image/webp"
	case "image/jpeg", "image/jpg":
		return "photo.jpg", "image/jpeg"
	default:
		if strings.HasPrefix(ct, "image/") {
			return "photo.jpg", ct
		}
		return "photo.jpg", "image/jpeg"
	}
}

func (b *Bot) processTweetCommand(msg *Message, source string) {
	ctx, cancel := context.WithTimeout(context.Background(), tweetCommandTimeout)
	defer cancel()
	chatID := msg.Chat.ID
	log := b.log.With("chat_id", chatID, "chat_title", msg.Chat.Title, "command_msg_id", msg.MessageID)

	tweetRef, err := b.twitter.ExtractTweet(ctx, source)
	if err != nil {
		log.Info("tweet command: no valid link in message")
		b.replyCommandText(msg, "❌ 未找到有效的 X/Twitter 推文链接。\n用法：<code>/x 推文链接</code>", true)
		return
	}
	if tweetRef.Username == "" {
		log.Info("tweet command: link missing username", "tweet_id", tweetRef.ID)
		b.replyCommandText(msg, "❌ 推文链接缺少作者用户名，请使用完整链接（如 <code>https://x.com/用户名/status/推文ID</code>）。", true)
		return
	}
	tweetID := tweetRef.ID
	log.Info("tweet command: link parsed", "tweet_id", tweetID, "username", tweetRef.Username, "link", tweetRef.Link)
	start := time.Now()

	info, media, err := b.twitter.FetchTweet(ctx, tweetRef.Username, tweetID)
	if err != nil {
		log.Error("tweet command: fetch tweet failed", "tweet_id", tweetID, "error", err.Error())
		b.replyCommandText(msg, "❌ 解析推文失败，请确认链接有效且推文公开。", true)
		return
	}
	if len(media) == 0 {
		log.Info("tweet command: tweet has no media", "tweet_id", tweetID, "author", info.Author)
		b.replyCommandText(msg, "该推文不包含可下载的图片或视频。", true)
		return
	}
	if len(media) > maxTweetMedia {
		media = media[:maxTweetMedia]
	}
	log.Info("tweet command: tweet parsed", "tweet_id", tweetID, "author", info.Author, "media_count", len(media))

	var photos []PhotoData
	failures := 0
	tooLarge := 0

	for _, item := range media {
		if item.Kind == "photo" {
			data, contentType, err := b.twitter.DownloadMedia(ctx, item.PhotoURL, photoMaxBytes)
			if err != nil {
				failures++
				if errors.Is(err, ErrMediaTooLarge) {
					tooLarge++
				}
				log.Error("tweet command: download photo failed", "tweet_id", tweetID, "url", item.PhotoURL, "error", err.Error())
				continue
			}
			filename, mime := imageFileMeta(contentType)
			photos = append(photos, PhotoData{Data: data, Filename: filename, ContentType: mime})
			continue
		}
		if err := b.sendTweetVideo(ctx, log, msg, tweetID, item); err != nil {
			failures++
			if errors.Is(err, ErrMediaTooLarge) {
				tooLarge++
			}
			log.Error("tweet command: send video failed", "tweet_id", tweetID, "kind", item.Kind, "error", err.Error())
		}
	}

	if len(photos) > 0 {
		if err := b.sendTweetPhotos(ctx, log, chatID, tweetID, photos); err != nil {
			failures += len(photos)
			log.Error("tweet command: send photos failed", "tweet_id", tweetID, "count", len(photos), "error", err.Error())
		}
	}

	if failures > 0 {
		log.Warn("tweet command finished with failures",
			"tweet_id", tweetID, "failures", failures, "too_large", tooLarge, "elapsed_ms", time.Since(start).Milliseconds())
		if tooLarge == failures {
			b.replyCommandText(msg, "❌ 媒体文件超过 Telegram 上传大小限制，无法发送。", true)
		} else {
			b.replyCommandText(msg, fmt.Sprintf("⚠️ 有 %d 个媒体发送失败，请稍后重试。", failures), true)
		}
		return
	}
	log.Info("tweet command finished", "tweet_id", tweetID, "media_count", len(media), "elapsed_ms", time.Since(start).Milliseconds())
}

func (b *Bot) sendTweetPhotos(ctx context.Context, log *slog.Logger, chatID int64, tweetID string, photos []PhotoData) error {
	if len(photos) == 1 {
		p := photos[0]
		msgID, err := b.api.SendPhotoFile(ctx, chatID, p.Data, p.Filename, p.ContentType, 0)
		if err != nil {
			return err
		}
		log.Info("tweet command: photo sent", "tweet_id", tweetID, "message_id", msgID, "size_bytes", len(p.Data))
		return nil
	}
	msgIDs, err := b.api.SendPhotos(ctx, chatID, photos, 0)
	if err != nil {
		return err
	}
	log.Info("tweet command: photo album sent", "tweet_id", tweetID, "count", len(photos), "message_ids", msgIDs)
	return nil
}

func (b *Bot) sendTweetVideo(ctx context.Context, log *slog.Logger, msg *Message, tweetID string, item MediaItem) error {
	var lastErr error
	tooLargeHit := false
	for _, cand := range item.VideoCandidates {
		file, err := b.twitter.DownloadMediaToFile(ctx, cand.URL, b.maxVideoBytes)
		if err != nil {
			if errors.Is(err, ErrMediaTooLarge) {
				tooLargeHit = true
				lastErr = err
				log.Info("tweet command: video variant too large, trying lower bitrate",
					"tweet_id", tweetID, "bitrate", cand.Bitrate, "url", cand.URL)
				continue
			}
			lastErr = err
			log.Warn("tweet command: download video variant failed",
				"tweet_id", tweetID, "bitrate", cand.Bitrate, "error", err.Error())
			continue
		}
		ct := strings.ToLower(strings.TrimSpace(strings.Split(file.ContentType, ";")[0]))
		if !strings.HasPrefix(ct, "video/") {
			ct = "video/mp4"
		}
		filename := fmt.Sprintf("tweet_%s_%s.mp4", item.Kind, tweetID)
		var sentID int
		var sendErr error
		if item.Kind == "gif" {
			sentID, sendErr = b.api.SendAnimation(ctx, msg.Chat.ID, file.Path, file.Size, filename, ct, 0)
			if sendErr != nil {
				log.Warn("tweet command: sendAnimation failed, falling back to sendVideo",
					"tweet_id", tweetID, "error", sendErr.Error())
				sentID, sendErr = b.api.SendVideo(ctx, msg.Chat.ID, file.Path, file.Size, filename, ct, 0)
			}
		} else {
			sentID, sendErr = b.api.SendVideo(ctx, msg.Chat.ID, file.Path, file.Size, filename, ct, 0)
		}
		size := file.Size
		file.Remove()
		if sendErr != nil {
			lastErr = sendErr
			log.Warn("tweet command: sending video failed, trying next variant",
				"tweet_id", tweetID, "error", sendErr.Error())
			continue
		}
		log.Info("tweet command: video sent",
			"tweet_id", tweetID, "kind", item.Kind, "message_id", sentID, "size_bytes", size, "bitrate", cand.Bitrate)
		return nil
	}
	if lastErr == nil {
		return errors.New("no downloadable video variant")
	}
	if tooLargeHit && errors.Is(lastErr, ErrMediaTooLarge) {
		return ErrMediaTooLarge
	}
	return lastErr
}
