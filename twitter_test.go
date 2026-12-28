package main

import (
	"context"
	"errors"
	"fmt"
	"html"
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

func rssXML(title, link, descHTML string) string {
	return `<?xml version="1.0" encoding="UTF-8"?><rss version="2.0"><channel><title>RSSHub</title>` +
		`<item><title>` + html.EscapeString(title) + `</title><link>` + html.EscapeString(link) + `</link><description>` + html.EscapeString(descHTML) + `</description></item>` +
		`</channel></rss>`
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

func TestExtractTweet(t *testing.T) {
	tc := NewTwitterClient("http://example.invalid", discardLogger())
	cases := []struct {
		text         string
		wantID       string
		wantUsername string
	}{
		{"/x https://x.com/alice/status/1234567890?s=20", "1234567890", "alice"},
		{"/tw https://twitter.com/alice/status/1234567890/video/1", "1234567890", "alice"},
		{"/twitter https://mobile.twitter.com/i/web/status/42", "42", ""},
		{"看看 https://x.com/alice/status/77。", "77", "alice"},
		{"https://fxtwitter.com/alice/status/88", "88", "alice"},
		{"https://www.fixupx.com/alice/status/99/photo/1", "99", "alice"},
	}
	for _, c := range cases {
		ref, err := tc.ExtractTweet(context.Background(), c.text)
		if err != nil {
			t.Errorf("ExtractTweet(%q) error: %v", c.text, err)
			continue
		}
		if ref.ID != c.wantID || ref.Username != c.wantUsername {
			t.Errorf("ExtractTweet(%q) = id %q user %q, want id %q user %q (link %q)",
				c.text, ref.ID, ref.Username, c.wantID, c.wantUsername, ref.Link)
		}
	}
	for _, text := range []string{
		"",
		"/x",
		"/x hello world",
		"https://youtube.com/watch?v=1",
		"https://x.com/alice",
		"https://example.com/alice/status/123",
		"https://x.com/alice/status/abc",
	} {
		if ref, err := tc.ExtractTweet(context.Background(), text); err == nil {
			t.Errorf("ExtractTweet(%q) = %+v, want error", text, ref)
		}
	}
}

func TestFetchTweetFromRSSHub(t *testing.T) {
	var srvURL string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/twitter/tweet/alice/status/123":
			w.Header().Set("Content-Type", "application/rss+xml")
			reply := strings.Replace(
				rssXML("reply", "https://x.com/bob/status/999", `<img src="https://pbs.twimg.com/media/reply.jpg">`),
				"<channel><title>RSSHub</title>", "<channel><title>RSSHub</title><item><title>other</title><link>https://x.com/bob/status/999</link><description>reply</description></item>", 1)
			desc := `hello<br>` +
				`<img src="` + srvURL + `/profile_images/avatar.jpg">` +
				`<img width="100" src="https://pbs.twimg.com/media/p1?format=jpg&amp;name=orig">` +
				`<video src="https://video.twimg.com/v.mp4" controls="controls"></video>` +
				`<video src="https://video.twimg.com/g.mp4" autoplay="" loop="" muted=""></video>`
			focal := rssXML("hello", "https://x.com/alice/status/123", desc)
			// Insert the focal item after the unrelated items in the channel.
			focal = strings.Replace(focal, "</channel>", strings.TrimSuffix(strings.TrimPrefix(reply, `<?xml version="1.0" encoding="UTF-8"?><rss version="2.0">`), "</rss>")+`</channel>`, 1)
			_, _ = io.WriteString(w, focal)
		case "/twitter/tweet/alice/status/404":
			http.Error(w, "not found", http.StatusNotFound)
		case "/twitter/tweet/alice/status/555":
			w.Header().Set("Content-Type", "application/rss+xml")
			_, _ = io.WriteString(w, `<rss version="2.0"><channel><title>RSSHub</title><item><title>x</title><link>https://x.com/other/status/1</link><description>no</description></item></channel></rss>`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	srvURL = srv.URL

	tc := NewTwitterClient(srv.URL, discardLogger())
	info, media, err := tc.FetchTweet(context.Background(), "alice", "123")
	if err != nil {
		t.Fatalf("FetchTweet: %v", err)
	}
	if info.ID != "123" || info.Author != "alice" || info.URL != "https://x.com/alice/status/123" {
		t.Fatalf("unexpected info: %+v", info)
	}
	if len(media) != 3 {
		t.Fatalf("media count = %d, want 3: %+v", len(media), media)
	}
	if media[0].Kind != "photo" || media[0].PhotoURL != "https://pbs.twimg.com/media/p1?format=jpg&name=orig" {
		t.Fatalf("unexpected photo media: %+v", media[0])
	}
	if media[1].Kind != "video" || len(media[1].VideoCandidates) != 1 || media[1].VideoCandidates[0].URL != "https://video.twimg.com/v.mp4" {
		t.Fatalf("unexpected video media: %+v", media[1])
	}
	if media[2].Kind != "gif" || len(media[2].VideoCandidates) != 1 || media[2].VideoCandidates[0].URL != "https://video.twimg.com/g.mp4" {
		t.Fatalf("unexpected gif media: %+v", media[2])
	}

	if _, _, err := tc.FetchTweet(context.Background(), "alice", "404"); err == nil {
		t.Fatal("FetchTweet(404) expected error")
	}
	if _, _, err := tc.FetchTweet(context.Background(), "alice", "555"); err == nil {
		t.Fatal("FetchTweet with no matching status item expected error")
	}
}

func TestExtractMediaFromDescription(t *testing.T) {
	desc := `<img src="https://pbs.twimg.com/profile_images/1/a.jpg">` +
		`<img src="https://pbs.twimg.com/media/a.jpg?format=jpg&amp;name=orig">` +
		`<video src='https://video.twimg.com/v.mp4' controls></video>` +
		`<img src="https://pbs.twimg.com/media/b.png?name=orig">` +
		`<img src="https://pbs.twimg.com/media/a.jpg?format=jpg&name=orig">`
	media := extractMediaFromDescription(desc)
	if len(media) != 3 {
		t.Fatalf("media count = %d, want 3: %+v", len(media), media)
	}
	if media[0].Kind != "photo" || media[0].PhotoURL != "https://pbs.twimg.com/media/a.jpg?format=jpg&name=orig" {
		t.Fatalf("media[0] = %+v", media[0])
	}
	if media[1].Kind != "video" || media[1].VideoCandidates[0].URL != "https://video.twimg.com/v.mp4" {
		t.Fatalf("media[1] = %+v", media[1])
	}
	if media[2].Kind != "photo" || media[2].PhotoURL != "https://pbs.twimg.com/media/b.png?name=orig" {
		t.Fatalf("media[2] = %+v", media[2])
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
		case "/twitter/tweet/alice/status/123":
			w.Header().Set("Content-Type", "application/rss+xml")
			desc := fmt.Sprintf(`hi<br><img src="%s/media/p1.jpg"><img src="%s/media/p2.jpg">`, twURL, twURL)
			_, _ = io.WriteString(w, rssXML("hi", "https://x.com/alice/status/123", desc))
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
		case "/twitter/tweet/alice/status/777":
			w.Header().Set("Content-Type", "application/rss+xml")
			desc := fmt.Sprintf(`vid<br><video src="%s/media/high.mp4" controls="controls"></video>`, twURL)
			_, _ = io.WriteString(w, rssXML("vid", "https://x.com/alice/status/777", desc))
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
		t.Fatalf("sent video = %q", call.Files["video"])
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
		switch r.URL.Path {
		case "/twitter/tweet/a/status/555":
			w.Header().Set("Content-Type", "application/rss+xml")
			_, _ = io.WriteString(w, rssXML("no media", "https://x.com/a/status/555", "just text no media"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer twSrv.Close()
	bot.twitter = NewTwitterClient(twSrv.URL, discardLogger())
	bot.twitter.mediaHostAllowed = func(host string) bool { return true }

	alice := User{ID: 1001, FirstName: "Alice", Username: "alice"}

	// Non-allowed chat: completely ignored, no RSSHub call.
	bot.handleUpdate(&Update{
		UpdateID: 1,
		Message: &Message{
			MessageID: 10, From: &alice,
			Chat: Chat{ID: -100999, Type: "supergroup", Title: "别人的群"},
			Text: "/x https://x.com/a/status/555",
		},
	})
	if twHits.Load() != 0 {
		t.Fatalf("RSSHub hit for non-allowed chat: %d", twHits.Load())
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
		t.Fatalf("RSSHub hits = %d, want 1", twHits.Load())
	}

	// Link without author username cannot be resolved through RSSHub.
	bot.handleUpdate(&Update{
		UpdateID: 4,
		Message: &Message{
			MessageID: 13, From: &alice,
			Chat: Chat{ID: -100123, Type: "supergroup", Title: "测试群"},
			Text: "/x https://x.com/i/web/status/42",
		},
	})
	waitUntil(t, 2*time.Second, func() bool { return len(f.callsOf("sendMessage")) == 3 }, "missing username reply")
	msg = f.callsOf("sendMessage")[2]
	if text, _ := msg.JSON["text"].(string); !strings.Contains(text, "缺少作者用户名") {
		t.Fatalf("unexpected missing username reply: %q", text)
	}
	if twHits.Load() != 1 {
		t.Fatalf("RSSHub hits = %d, want still 1", twHits.Load())
	}

	dels := f.callsOf("deleteMessage")
	if len(dels) != 3 {
		t.Fatalf("deleteMessage calls = %d, want 3 (all handled commands)", len(dels))
	}
	deleted := map[int64]bool{}
	for _, d := range dels {
		deleted[int64(d.JSON["message_id"].(float64))] = true
	}
	if !deleted[11] || !deleted[12] || !deleted[13] || deleted[10] {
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
		case "/twitter/tweet/a/status/900":
			w.Header().Set("Content-Type", "application/rss+xml")
			desc := fmt.Sprintf(`p<br><img src="%s/media/p.jpg">`, twURL)
			_, _ = io.WriteString(w, rssXML("p", "https://x.com/a/status/900", desc))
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

	// Unauthorized private user: ignored, no reply and no RSSHub call.
	bot.handleUpdate(&Update{
		UpdateID: 1,
		Message: &Message{
			MessageID: 1, From: &otherUser,
			Chat: Chat{ID: otherUser.ID, Type: "private"},
			Text: "/tw https://x.com/a/status/900",
		},
	})
	if hits.Load() != 0 {
		t.Fatalf("RSSHub hit for unauthorized private user: %d", hits.Load())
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

func TestCommandNoticeAutoDelete(t *testing.T) {
	oldTTL := ephemeralReplyTTL
	ephemeralReplyTTL = 60 * time.Millisecond
	defer func() { ephemeralReplyTTL = oldTTL }()

	f := newFakeTelegram(t)
	bot, _ := newTestBot(t, f, 10*time.Minute, true)
	alice := User{ID: 1001, FirstName: "Alice", Username: "alice"}

	// Invalid link in an allowed chat: notice is sent and then auto-deleted.
	bot.handleUpdate(&Update{
		UpdateID: 1,
		Message: &Message{
			MessageID: 11, From: &alice,
			Chat: Chat{ID: -100123, Type: "supergroup", Title: "测试群"},
			Text: "/x hello",
		},
	})
	waitUntil(t, 2*time.Second, func() bool { return len(f.callsOf("sendMessage")) == 1 }, "invalid link notice")
	var noticeID int64
	for _, d := range f.callsOf("deleteMessage") {
		if id := int64(d.JSON["message_id"].(float64)); id != 11 {
			noticeID = id
		}
	}
	if noticeID == 0 {
		noticeID = 1001
	}
	waitUntil(t, 2*time.Second, func() bool {
		for _, d := range f.callsOf("deleteMessage") {
			if int64(d.JSON["message_id"].(float64)) == noticeID {
				return true
			}
		}
		return false
	}, "auto deletion of invalid link notice")

	// Private /start help must stay visible (not auto-deleted).
	bot.handleUpdate(&Update{
		UpdateID: 2,
		Message: &Message{
			MessageID: 12, From: &alice,
			Chat: Chat{ID: alice.ID, Type: "private"},
			Text: "/start",
		},
	})
	waitUntil(t, 2*time.Second, func() bool { return len(f.callsOf("sendMessage")) == 2 }, "help message")
	time.Sleep(200 * time.Millisecond)
	for _, d := range f.callsOf("deleteMessage") {
		if int64(d.JSON["message_id"].(float64)) == 1002 {
			t.Fatal("help message must not be auto-deleted")
		}
	}
}

func TestTweetCommandReplyToLinkMessage(t *testing.T) {
	f := newFakeTelegram(t)
	bot, _ := newTestBot(t, f, 10*time.Minute, true)
	var twURL string
	twSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/twitter/tweet/a/status/321":
			w.Header().Set("Content-Type", "application/rss+xml")
			desc := fmt.Sprintf(`p<br><img src="%s/media/only.jpg">`, twURL)
			_, _ = io.WriteString(w, rssXML("p", "https://x.com/a/status/321", desc))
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
