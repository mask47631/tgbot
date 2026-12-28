package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelDebug}))
}

func waitUntil(t *testing.T, timeout time.Duration, cond func() bool, what string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timeout waiting for %s", what)
}

func TestSetMyCommands(t *testing.T) {
	f := newFakeTelegram(t)
	api := NewAPI(f.server.URL, "123456:TESTTOKEN", discardLogger())
	commands := defaultBotCommands()
	if err := api.SetMyCommands(context.Background(), commands); err != nil {
		t.Fatalf("SetMyCommands: %v", err)
	}
	calls := f.callsOf("setMyCommands")
	if len(calls) != 1 {
		t.Fatalf("setMyCommands calls = %d, want 1", len(calls))
	}
	list, ok := calls[0].JSON["commands"].([]any)
	if !ok || len(list) != len(commands) {
		t.Fatalf("commands payload = %#v, want %d entries", calls[0].JSON["commands"], len(commands))
	}
	first, _ := list[0].(map[string]any)
	if first["command"] != "x" {
		t.Fatalf("first command = %#v, want x", first)
	}
	if desc, _ := first["description"].(string); !strings.Contains(desc, "推文") {
		t.Fatalf("unexpected description: %q", desc)
	}
	names := map[string]bool{}
	for _, item := range list {
		if m, ok := item.(map[string]any); ok {
			if name, ok := m["command"].(string); ok {
				names[name] = true
			}
		}
	}
	for _, hidden := range []string{"tw", "twitter", "tweet"} {
		if names[hidden] {
			t.Fatalf("alias %q should not be listed in the command menu: %v", hidden, names)
		}
	}
	if !names["x"] || !names["help"] || !names["start"] {
		t.Fatalf("command menu missing expected commands: %v", names)
	}
}

func TestParseCommand(t *testing.T) {
	cases := []struct {
		text     string
		botUser  string
		wantCmd  string
		wantArgs string
		wantOK   bool
	}{
		{"/x https://x.com/a/status/1", "test_bot", "x", "https://x.com/a/status/1", true},
		{"/x@test_bot https://x.com/a/status/1?s=20", "test_bot", "x", "https://x.com/a/status/1?s=20", true},
		{"/x@TEST_BOT", "test_bot", "x", "", true},
		{"/TW https://twitter.com/a/status/2", "test_bot", "tw", "https://twitter.com/a/status/2", true},
		{"/x@other_bot https://x.com/a/status/1", "test_bot", "", "", false},
		{"hello /x https://x.com/a/status/1", "test_bot", "", "", false},
		{"/", "test_bot", "", "", false},
		{"/x\nhttps://x.com/a/status/1", "test_bot", "x", "https://x.com/a/status/1", true},
	}
	for _, tc := range cases {
		cmd, args, ok := parseCommand(tc.text, tc.botUser)
		if ok != tc.wantOK || cmd != tc.wantCmd || args != tc.wantArgs {
			t.Errorf("parseCommand(%q) = (%q, %q, %v), want (%q, %q, %v)",
				tc.text, cmd, args, ok, tc.wantCmd, tc.wantArgs, tc.wantOK)
		}
	}
}

func TestExtractTweetID(t *testing.T) {
	tc := NewTwitterClient("http://example.invalid", discardLogger())
	cases := []struct {
		text string
		want string
	}{
		{"/x https://x.com/alice/status/1234567890?s=20", "1234567890"},
		{"/tw https://twitter.com/alice/status/1234567890/video/1", "1234567890"},
		{"/twitter https://mobile.twitter.com/i/web/status/42", "42"},
		{"看看 https://x.com/alice/status/77。", "77"},
		{"https://fxtwitter.com/alice/status/88", "88"},
		{"https://www.fixupx.com/alice/status/99/photo/1", "99"},
	}
	for _, c := range cases {
		id, link, err := tc.ExtractTweetID(context.Background(), c.text)
		if err != nil {
			t.Errorf("ExtractTweetID(%q) error: %v", c.text, err)
			continue
		}
		if id != c.want {
			t.Errorf("ExtractTweetID(%q) id = %q, want %q (link %q)", c.text, id, c.want, link)
		}
	}
	for _, text := range []string{
		"",
		"/x",
		"/x hello world",
		"https://youtube.com/watch?v=1",
		"https://x.com/alice",
		"https://example.com/alice/status/123",
	} {
		if id, _, err := tc.ExtractTweetID(context.Background(), text); err == nil {
			t.Errorf("ExtractTweetID(%q) = %q, want error", text, id)
		}
	}
}

func TestFetchTweetMedia(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/status/123":
			_, _ = io.WriteString(w, `{
				"code": 200, "message": "OK",
				"tweet": {
					"id": "123", "url": "https://x.com/a/status/123", "text": "hello",
					"author": {"screen_name": "alice", "name": "Alice"},
					"media": {"all": [
						{"type": "photo", "url": "https://pbs.twimg.com/media/p1.jpg?name=orig"},
						{"type": "video", "url": "https://video.twimg.com/v.mp4",
						 "formats": [
							{"url": "https://video.twimg.com/low.mp4", "bitrate": 100, "container": "mp4"},
							{"url": "https://video.twimg.com/high.mp4", "bitrate": 2000, "container": "mp4"}
						 ],
						 "variants": [
							{"url": "https://video.twimg.com/playlist.m3u8", "content_type": "application/x-mpegURL"},
							{"url": "https://video.twimg.com/high.mp4", "bitrate": 2000, "content_type": "video/mp4"}
						 ]},
						{"type": "gif",
						 "variants": [
							{"url": "https://video.twimg.com/g.gif", "container": "mp4"},
							{"url": "https://video.twimg.com/g.mp4", "content_type": "video/mp4", "bitrate": 500}
						 ]}
					]}
				}
			}`)
		case "/status/404":
			_, _ = io.WriteString(w, `{"code": 404, "message": "NOT_FOUND"}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	tc := NewTwitterClient(srv.URL, discardLogger())
	info, media, err := tc.FetchTweet(context.Background(), "123")
	if err != nil {
		t.Fatalf("FetchTweet: %v", err)
	}
	if info.ID != "123" || info.Author != "alice" {
		t.Fatalf("unexpected info: %+v", info)
	}
	if len(media) != 3 {
		t.Fatalf("media count = %d, want 3: %+v", len(media), media)
	}
	if media[0].Kind != "photo" || media[0].PhotoURL != "https://pbs.twimg.com/media/p1.jpg?name=orig" {
		t.Fatalf("unexpected photo media: %+v", media[0])
	}
	if media[1].Kind != "video" || len(media[1].VideoCandidates) != 3 {
		t.Fatalf("unexpected video media: %+v", media[1])
	}
	if media[1].VideoCandidates[0].URL != "https://video.twimg.com/high.mp4" || media[1].VideoCandidates[0].Bitrate != 2000 {
		t.Fatalf("video candidates not sorted/filtered: %+v", media[1].VideoCandidates)
	}
	if media[1].VideoCandidates[1].URL != "https://video.twimg.com/low.mp4" {
		t.Fatalf("unexpected second video candidate: %+v", media[1].VideoCandidates)
	}
	if media[1].VideoCandidates[2].URL != "https://video.twimg.com/v.mp4" {
		t.Fatalf("unexpected fallback video candidate: %+v", media[1].VideoCandidates)
	}
	if media[2].Kind != "gif" || len(media[2].VideoCandidates) != 1 || media[2].VideoCandidates[0].URL != "https://video.twimg.com/g.mp4" {
		t.Fatalf("unexpected gif media: %+v", media[2])
	}

	if _, _, err := tc.FetchTweet(context.Background(), "404"); err == nil {
		t.Fatal("FetchTweet(404) expected error")
	}
}

func TestDownloadMediaValidationAndSizeLimit(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/small.jpg":
			w.Header().Set("Content-Type", "image/jpeg")
			_, _ = w.Write([]byte("small-image"))
		case "/big.bin":
			w.Header().Set("Content-Type", "video/mp4")
			_, _ = w.Write([]byte(strings.Repeat("x", 200)))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	tc := NewTwitterClient("http://example.invalid", discardLogger())
	tc.mediaHostAllowed = func(host string) bool { return host == "127.0.0.1" }
	data, ct, err := tc.DownloadMedia(context.Background(), srv.URL+"/small.jpg", 100)
	if err != nil {
		t.Fatalf("DownloadMedia small: %v", err)
	}
	if string(data) != "small-image" || !strings.HasPrefix(ct, "image/jpeg") {
		t.Fatalf("unexpected download result: data=%q ct=%q", data, ct)
	}
	if _, _, err := tc.DownloadMedia(context.Background(), srv.URL+"/big.bin", 50); !errors.Is(err, ErrMediaTooLarge) {
		t.Fatalf("DownloadMedia big error = %v, want ErrMediaTooLarge", err)
	}

	// Streaming download to a temp file for large media uploads.
	mf, err := tc.DownloadMediaToFile(context.Background(), srv.URL+"/small.jpg", 100)
	if err != nil {
		t.Fatalf("DownloadMediaToFile: %v", err)
	}
	if mf.Size != int64(len("small-image")) {
		t.Fatalf("file size = %d, want %d", mf.Size, len("small-image"))
	}
	body, err := os.ReadFile(mf.Path)
	if err != nil || string(body) != "small-image" {
		t.Fatalf("temp file content = %q, err = %v", body, err)
	}
	mf.Remove()
	if _, err := os.Stat(mf.Path); !os.IsNotExist(err) {
		t.Fatalf("temp file should be removed, stat err = %v", err)
	}
	if _, err := tc.DownloadMediaToFile(context.Background(), srv.URL+"/big.bin", 50); !errors.Is(err, ErrMediaTooLarge) {
		t.Fatalf("DownloadMediaToFile big error = %v, want ErrMediaTooLarge", err)
	}

	// Host not in the allowlist must be rejected before any request.
	strict := NewTwitterClient("http://example.invalid", discardLogger())
	if _, _, err := strict.DownloadMedia(context.Background(), "https://evil.example/file.jpg", 100); err == nil {
		t.Fatal("expected host rejection")
	}
}

func TestTweetCommandPhotoAlbum(t *testing.T) {
	f := newFakeTelegram(t)
	bot, _ := newTestBot(t, f, 10*time.Minute, true)
	var twURL string
	twSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/status/123":
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"code":200,"message":"OK","tweet":{"id":"123","url":"https://x.com/alice/status/123","text":"hi","author":{"screen_name":"alice","name":"Alice"},"media":{"all":[{"type":"photo","url":"%s/media/p1.jpg"},{"type":"photo","url":"%s/media/p2.jpg"}]}}}`, twURL, twURL)
		case "/media/p1.jpg":
			w.Header().Set("Content-Type", "image/jpeg")
			_, _ = w.Write([]byte("photo-one"))
		case "/media/p2.jpg":
			w.Header().Set("Content-Type", "image/jpeg")
			_, _ = w.Write([]byte("photo-two"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer twSrv.Close()
	twURL = twSrv.URL
	bot.twitter = NewTwitterClient(twURL, discardLogger())
	bot.twitter.mediaHostAllowed = func(host string) bool { return true }

	alice := User{ID: 1001, FirstName: "Alice", Username: "alice"}
	bot.handleUpdate(&Update{
		UpdateID: 1,
		Message: &Message{
			MessageID: 50,
			From:      &alice,
			Chat:      Chat{ID: -100123, Type: "supergroup", Title: "测试群"},
			Text:      "/x@test_bot https://x.com/alice/status/123?s=20",
		},
	})
	waitUntil(t, 3*time.Second, func() bool { return len(f.callsOf("sendMediaGroup")) == 1 }, "sendMediaGroup")

	call := f.callsOf("sendMediaGroup")[0]
	if call.Form["chat_id"] != "-100123" {
		t.Fatalf("chat_id = %q, want -100123", call.Form["chat_id"])
	}
	if call.Form["reply_parameters"] != "" {
		t.Fatalf("reply_parameters = %q, want none after command deletion", call.Form["reply_parameters"])
	}
	dels := f.callsOf("deleteMessage")
	if len(dels) != 1 || int64(dels[0].JSON["message_id"].(float64)) != 50 || int64(dels[0].JSON["chat_id"].(float64)) != -100123 {
		t.Fatalf("command message was not deleted: %#v", dels)
	}
	order := f.methodOrder()
	delPos, sendPos := -1, -1
	for i, m := range order {
		if m == "deleteMessage" && delPos < 0 {
			delPos = i
		}
		if m == "sendMediaGroup" {
			sendPos = i
		}
	}
	if delPos < 0 || sendPos < 0 || delPos > sendPos {
		t.Fatalf("expected command deletion before media send, order = %v", order)
	}
	if !strings.Contains(call.Form["media"], "attach://photo0") || !strings.Contains(call.Form["media"], "attach://photo1") {
		t.Fatalf("media field = %q", call.Form["media"])
	}
	if len(call.Files) != 2 {
		t.Fatalf("uploaded files = %d, want 2", len(call.Files))
	}
	if string(call.Files["photo0"]) != "photo-one" || string(call.Files["photo1"]) != "photo-two" {
		t.Fatalf("unexpected photo data: photo0=%q photo1=%q", call.Files["photo0"], call.Files["photo1"])
	}
	if len(f.callsOf("sendMessage")) != 0 {
		t.Fatalf("unexpected error reply: %#v", f.callsOf("sendMessage"))
	}
}

func TestTweetCommandVideoInChannel(t *testing.T) {
	f := newFakeTelegram(t)
	bot, _ := newTestBot(t, f, 10*time.Minute, true)
	var twURL string
	twSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/status/777":
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"code":200,"message":"OK","tweet":{"id":"777","url":"https://x.com/alice/status/777","text":"vid","author":{"screen_name":"alice","name":"Alice"},"media":{"all":[{"type":"video","url":"%s/media/low.mp4","variants":[{"url":"%s/media/playlist.m3u8","content_type":"application/x-mpegURL"},{"url":"%s/media/low.mp4","content_type":"video/mp4","bitrate":100},{"url":"%s/media/high.mp4","content_type":"video/mp4","bitrate":500}]}]}}}`, twURL, twURL, twURL, twURL)
		case "/media/low.mp4":
			w.Header().Set("Content-Type", "video/mp4")
			_, _ = w.Write([]byte("lowvideo"))
		case "/media/high.mp4":
			w.Header().Set("Content-Type", "video/mp4")
			_, _ = w.Write([]byte("highvideo"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer twSrv.Close()
	twURL = twSrv.URL
	bot.twitter = NewTwitterClient(twURL, discardLogger())
	bot.twitter.mediaHostAllowed = func(host string) bool { return true }

	bot.handleUpdate(&Update{
		UpdateID: 1,
		ChannelPost: &Message{
			MessageID: 70,
			Chat:      Chat{ID: -100123, Type: "channel", Title: "测试频道"},
			Text:      "/tw https://twitter.com/alice/status/777",
		},
	})
	waitUntil(t, 3*time.Second, func() bool { return len(f.callsOf("sendVideo")) == 1 }, "sendVideo")

	call := f.callsOf("sendVideo")[0]
	if call.Form["chat_id"] != "-100123" {
		t.Fatalf("chat_id = %q, want -100123", call.Form["chat_id"])
	}
	if call.Form["reply_parameters"] != "" {
		t.Fatalf("channel send should not set reply_parameters: %q", call.Form["reply_parameters"])
	}
	if string(call.Files["video"]) != "highvideo" {
		t.Fatalf("sent video = %q, want highest bitrate variant highvideo", call.Files["video"])
	}
	dels := f.callsOf("deleteMessage")
	if len(dels) != 1 || int64(dels[0].JSON["message_id"].(float64)) != 70 {
		t.Fatalf("command message 70 was not deleted: %#v", dels)
	}
	if len(f.callsOf("sendAnimation")) != 0 {
		t.Fatal("video tweet should not be sent as animation")
	}
	if len(f.callsOf("sendMessage")) != 0 {
		t.Fatalf("unexpected error reply: %#v", f.callsOf("sendMessage"))
	}
}

func TestTweetCommandNoMediaAndInvalidLinkAndNotAllowed(t *testing.T) {
	f := newFakeTelegram(t)
	bot, _ := newTestBot(t, f, 10*time.Minute, true)
	var twHits atomic.Int32
	twSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		twHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/status/555":
			_, _ = io.WriteString(w, `{"code":200,"message":"OK","tweet":{"id":"555","url":"https://x.com/a/status/555","text":"no media","author":{"screen_name":"a","name":"A"}}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer twSrv.Close()
	bot.twitter = NewTwitterClient(twSrv.URL, discardLogger())
	bot.twitter.mediaHostAllowed = func(host string) bool { return true }

	alice := User{ID: 1001, FirstName: "Alice", Username: "alice"}

	// Non-allowed chat: completely ignored, no tweet API call.
	bot.handleUpdate(&Update{
		UpdateID: 1,
		Message: &Message{
			MessageID: 10, From: &alice,
			Chat: Chat{ID: -100999, Type: "supergroup", Title: "别人的群"},
			Text: "/x https://x.com/a/status/555",
		},
	})
	if twHits.Load() != 0 {
		t.Fatalf("tweet API hit for non-allowed chat: %d", twHits.Load())
	}
	if len(f.callsOf("sendMessage")) != 0 {
		t.Fatal("must not reply in non-allowed chat")
	}

	// Invalid link in allowed chat.
	bot.handleUpdate(&Update{
		UpdateID: 2,
		Message: &Message{
			MessageID: 11, From: &alice,
			Chat: Chat{ID: -100123, Type: "supergroup", Title: "测试群"},
			Text: "/x hello world",
		},
	})
	waitUntil(t, 2*time.Second, func() bool { return len(f.callsOf("sendMessage")) == 1 }, "invalid link reply")
	msg := f.callsOf("sendMessage")[0]
	if text, _ := msg.JSON["text"].(string); !strings.Contains(text, "未找到有效") {
		t.Fatalf("unexpected invalid link reply: %q", text)
	}

	// Tweet without media.
	bot.handleUpdate(&Update{
		UpdateID: 3,
		Message: &Message{
			MessageID: 12, From: &alice,
			Chat: Chat{ID: -100123, Type: "supergroup", Title: "测试群"},
			Text: "/twitter https://x.com/a/status/555",
		},
	})
	waitUntil(t, 2*time.Second, func() bool { return len(f.callsOf("sendMessage")) == 2 }, "no media reply")
	msg = f.callsOf("sendMessage")[1]
	if text, _ := msg.JSON["text"].(string); !strings.Contains(text, "不包含可下载") {
		t.Fatalf("unexpected no-media reply: %q", text)
	}
	if twHits.Load() != 1 {
		t.Fatalf("tweet API hits = %d, want 1", twHits.Load())
	}
	dels := f.callsOf("deleteMessage")
	if len(dels) != 2 {
		t.Fatalf("deleteMessage calls = %d, want 2 (invalid link + no media)", len(dels))
	}
	deleted := map[int64]bool{}
	for _, d := range dels {
		deleted[int64(d.JSON["message_id"].(float64))] = true
	}
	if !deleted[11] || !deleted[12] || deleted[10] {
		t.Fatalf("unexpected deleted messages: %v", deleted)
	}
}

func TestPrivateChatCommandAndAuthorization(t *testing.T) {
	f := newFakeTelegram(t)
	bot, _ := newTestBot(t, f, 10*time.Minute, true)
	var twURL string
	var hits atomic.Int32
	twSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		switch r.URL.Path {
		case "/status/900":
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"code":200,"message":"OK","tweet":{"id":"900","url":"https://x.com/a/status/900","text":"p","author":{"screen_name":"a","name":"A"},"media":{"all":[{"type":"photo","url":"%s/media/p.jpg"}]}}}`, twURL)
		case "/media/p.jpg":
			w.Header().Set("Content-Type", "image/jpeg")
			_, _ = w.Write([]byte("private-photo"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer twSrv.Close()
	twURL = twSrv.URL
	bot.twitter = NewTwitterClient(twURL, discardLogger())
	bot.twitter.mediaHostAllowed = func(host string) bool { return true }

	allowedUser := User{ID: 1001, FirstName: "Alice", Username: "alice"}
	otherUser := User{ID: 2002, FirstName: "Mallory", Username: "mallory"}

	// Unauthorized private user: ignored, no reply and no tweet API call.
	bot.handleUpdate(&Update{
		UpdateID: 1,
		Message: &Message{
			MessageID: 1, From: &otherUser,
			Chat: Chat{ID: otherUser.ID, Type: "private"},
			Text: "/tw https://x.com/a/status/900",
		},
	})
	if hits.Load() != 0 {
		t.Fatalf("tweet API hit for unauthorized private user: %d", hits.Load())
	}
	if len(f.callsOf("sendMessage")) != 0 || len(f.callsOf("sendPhoto")) != 0 {
		t.Fatal("must not respond to unauthorized private user")
	}

	// Authorized private user gets help on /start.
	bot.handleUpdate(&Update{
		UpdateID: 2,
		Message: &Message{
			MessageID: 2, From: &allowedUser,
			Chat: Chat{ID: allowedUser.ID, Type: "private"},
			Text: "/start",
		},
	})
	waitUntil(t, 2*time.Second, func() bool { return len(f.callsOf("sendMessage")) == 1 }, "/start reply")
	help := f.callsOf("sendMessage")[0]
	if text, _ := help.JSON["text"].(string); !strings.Contains(text, "/x") || !strings.Contains(text, "/tw") {
		t.Fatalf("unexpected help text: %q", text)
	}
	if got := int64(help.JSON["chat_id"].(float64)); got != allowedUser.ID {
		t.Fatalf("help chat_id = %d, want %d", got, allowedUser.ID)
	}
	if _, has := help.JSON["reply_parameters"]; has {
		t.Fatalf("help reply should not reference deleted command message: %#v", help.JSON)
	}
	dels := f.callsOf("deleteMessage")
	if len(dels) != 1 || int64(dels[0].JSON["message_id"].(float64)) != 2 {
		t.Fatalf("help command message 2 not deleted: %#v", dels)
	}

	// Authorized private user can download media; chat_id is the private user id.
	bot.handleUpdate(&Update{
		UpdateID: 3,
		Message: &Message{
			MessageID: 3, From: &allowedUser,
			Chat: Chat{ID: allowedUser.ID, Type: "private"},
			Text: "/tw https://x.com/a/status/900",
		},
	})
	waitUntil(t, 3*time.Second, func() bool { return len(f.callsOf("sendPhoto")) == 1 }, "private sendPhoto")
	call := f.callsOf("sendPhoto")[0]
	if call.Form["chat_id"] != fmt.Sprintf("%d", allowedUser.ID) {
		t.Fatalf("photo chat_id = %q, want %d", call.Form["chat_id"], allowedUser.ID)
	}
	if string(call.Files["photo"]) != "private-photo" {
		t.Fatalf("photo data = %q", call.Files["photo"])
	}
	if call.Form["reply_parameters"] != "" {
		t.Fatalf("reply_parameters = %q, want none after command deletion", call.Form["reply_parameters"])
	}
	dels = f.callsOf("deleteMessage")
	if len(dels) != 2 || int64(dels[1].JSON["message_id"].(float64)) != 3 {
		t.Fatalf("command message 3 not deleted: %#v", dels)
	}
	if len(f.callsOf("leaveChat")) != 0 {
		t.Fatal("must not call leaveChat in private chat")
	}
}

func TestTweetCommandReplyToLinkMessage(t *testing.T) {
	f := newFakeTelegram(t)
	bot, _ := newTestBot(t, f, 10*time.Minute, true)
	var twURL string
	twSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/status/321":
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"code":200,"message":"OK","tweet":{"id":"321","url":"https://x.com/a/status/321","text":"p","author":{"screen_name":"a","name":"A"},"media":{"all":[{"type":"photo","url":"%s/media/only.jpg"}]}}}`, twURL)
		case "/media/only.jpg":
			w.Header().Set("Content-Type", "image/jpeg")
			_, _ = w.Write([]byte("single-photo"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer twSrv.Close()
	twURL = twSrv.URL
	bot.twitter = NewTwitterClient(twURL, discardLogger())
	bot.twitter.mediaHostAllowed = func(host string) bool { return true }

	alice := User{ID: 1001, FirstName: "Alice", Username: "alice"}
	bot.handleUpdate(&Update{
		UpdateID: 1,
		Message: &Message{
			MessageID: 20, From: &alice,
			Chat: Chat{ID: -100123, Type: "supergroup", Title: "测试群"},
			Text: "/x",
			ReplyToMessage: &Message{
				MessageID: 19,
				Text:      "看看这个 https://x.com/a/status/321?s=20",
			},
		},
	})
	waitUntil(t, 3*time.Second, func() bool { return len(f.callsOf("sendPhoto")) == 1 }, "sendPhoto")

	call := f.callsOf("sendPhoto")[0]
	if call.Form["chat_id"] != "-100123" {
		t.Fatalf("chat_id = %q", call.Form["chat_id"])
	}
	if string(call.Files["photo"]) != "single-photo" {
		t.Fatalf("photo data = %q", call.Files["photo"])
	}
	if call.Form["reply_parameters"] != "" {
		t.Fatalf("reply_parameters = %q, want none after command deletion", call.Form["reply_parameters"])
	}
	dels := f.callsOf("deleteMessage")
	if len(dels) != 1 || int64(dels[0].JSON["message_id"].(float64)) != 20 {
		t.Fatalf("command message 20 not deleted: %#v", dels)
	}
}
