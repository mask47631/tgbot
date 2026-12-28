package main

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"html"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"
)

const (
	defaultRSSHubBase    = "http://127.0.0.1:1200"
	twitterUserAgent     = "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/124.0 Safari/537.36"
	maxRSSHubResponse    = 8 << 20
	rsshubRequestTimeout = 50 * time.Second
)

var (
	errNoTweetLink   = errors.New("no valid tweet link found")
	ErrMediaTooLarge = errors.New("media exceeds size limit")
	urlInTextRE      = regexp.MustCompile(`(?i)https?://[^\s]+`)
	mediaTagRE       = regexp.MustCompile(`(?is)<(video|img)\b[^>]*>`)
	srcAttrRE        = regexp.MustCompile(`(?is)\ssrc\s*=\s*(?:"([^"]*)"|'([^']*)')`)
)

type MediaCandidate struct {
	URL     string
	Bitrate int
}

type MediaItem struct {
	Kind            string // photo, video, gif
	PhotoURL        string
	VideoCandidates []MediaCandidate
}

type TweetInfo struct {
	ID     string
	URL    string
	Author string
	Text   string
}

type TweetRef struct {
	ID       string
	Username string
	Link     string
}

// TwitterClient resolves tweet media through a local RSSHub instance.
type TwitterClient struct {
	rsshubBase       string
	httpClient       *http.Client
	log              *slog.Logger
	mediaHostAllowed func(string) bool
}

func NewTwitterClient(rsshubBase string, log *slog.Logger) *TwitterClient {
	rsshubBase = strings.TrimSpace(rsshubBase)
	if rsshubBase == "" {
		rsshubBase = defaultRSSHubBase
	}
	return &TwitterClient{
		rsshubBase:       strings.TrimRight(rsshubBase, "/"),
		httpClient:       &http.Client{},
		log:              log,
		mediaHostAllowed: defaultMediaHostAllowed,
	}
}

func defaultMediaHostAllowed(host string) bool {
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	return strings.HasSuffix(host, ".twimg.com")
}

func normalizeTweetHost(host string) string {
	host = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
	for _, prefix := range []string{"www.", "mobile.", "m."} {
		host = strings.TrimPrefix(host, prefix)
	}
	return host
}

func isTweetHost(host string) bool {
	switch normalizeTweetHost(host) {
	case "x.com", "twitter.com", "fxtwitter.com", "vxtwitter.com", "fixupx.com", "fixvx.com":
		return true
	}
	return false
}

func isDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// parseTweetURL extracts the author username (may be empty for /i/status/
// links) and the status ID from an X/Twitter style URL.
func parseTweetURL(raw string) (username, id string, ok bool) {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return "", "", false
	}
	if !isTweetHost(u.Hostname()) {
		return "", "", false
	}
	segments := strings.Split(strings.Trim(u.Path, "/"), "/")
	for i, seg := range segments {
		lower := strings.ToLower(seg)
		if (lower == "status" || lower == "statuses") && i+1 < len(segments) {
			id = segments[i+1]
			if !isDigits(id) {
				return "", "", false
			}
			if i >= 1 {
				cand := segments[i-1]
				switch strings.ToLower(cand) {
				case "i", "web", "status", "statuses":
				default:
					username = cand
				}
			}
			return username, id, true
		}
	}
	return "", "", false
}

// ExtractTweet finds the first valid X/Twitter status link in text,
// resolving t.co short links when necessary.
func (tc *TwitterClient) ExtractTweet(ctx context.Context, text string) (*TweetRef, error) {
	for _, raw := range urlInTextRE.FindAllString(text, -1) {
		raw = strings.TrimRight(raw, ".,;:!?)]}>'\"。，；：！？）】》」")
		if raw == "" {
			continue
		}
		u, err := url.Parse(raw)
		if err != nil {
			continue
		}
		link := raw
		if normalizeTweetHost(u.Hostname()) == "t.co" {
			resolved, err := tc.resolveShortLink(ctx, raw)
			if err != nil {
				tc.log.Debug("resolve t.co failed", "url", raw, "error", err.Error())
				continue
			}
			link = resolved
		}
		username, id, ok := parseTweetURL(link)
		if ok {
			return &TweetRef{ID: id, Username: username, Link: link}, nil
		}
	}
	return nil, errNoTweetLink
}

func (tc *TwitterClient) resolveShortLink(ctx context.Context, raw string) (string, error) {
	reqCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	client := *tc.httpClient
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= 5 {
			return errors.New("too many redirects")
		}
		host := normalizeTweetHost(req.URL.Hostname())
		if host != "t.co" && !isTweetHost(req.URL.Hostname()) {
			return fmt.Errorf("unexpected redirect host: %s", req.URL.Hostname())
		}
		if req.URL.Scheme != "http" && req.URL.Scheme != "https" {
			return fmt.Errorf("unexpected redirect scheme: %s", req.URL.Scheme)
		}
		return nil
	}
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, raw, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", twitterUserAgent)
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1024))
	if resp.StatusCode >= 400 {
		return "", fmt.Errorf("t.co returned http %d", resp.StatusCode)
	}
	return resp.Request.URL.String(), nil
}

type rssItem struct {
	Title       string `xml:"title"`
	Link        string `xml:"link"`
	Description string `xml:"description"`
}

type rssFeed struct {
	Channel struct {
		Title string    `xml:"title"`
		Items []rssItem `xml:"item"`
	} `xml:"channel"`
}

// FetchTweet loads the RSSHub tweet route and extracts the media of the
// requested status from the item description.
func (tc *TwitterClient) FetchTweet(ctx context.Context, username, tweetID string) (*TweetInfo, []MediaItem, error) {
	reqCtx, cancel := context.WithTimeout(ctx, rsshubRequestTimeout)
	defer cancel()
	endpoint := tc.rsshubBase + "/twitter/tweet/" + url.PathEscape(username) + "/status/" + url.PathEscape(tweetID)
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, nil, err
	}
	req.Header.Set("User-Agent", twitterUserAgent)
	req.Header.Set("Accept", "application/rss+xml, application/xml, text/xml")
	resp, err := tc.httpClient.Do(req)
	if err != nil {
		return nil, nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxRSSHubResponse))
	if err != nil {
		return nil, nil, err
	}
	if resp.StatusCode != http.StatusOK {
		snippet := strings.TrimSpace(string(data))
		if len(snippet) > 200 {
			snippet = snippet[:200]
		}
		return nil, nil, fmt.Errorf("rsshub returned http %d: %s", resp.StatusCode, snippet)
	}
	var feed rssFeed
	if err := xml.Unmarshal(data, &feed); err != nil {
		return nil, nil, fmt.Errorf("decode rsshub response: %w", err)
	}
	var chosen *rssItem
	for i := range feed.Channel.Items {
		if strings.Contains(feed.Channel.Items[i].Link, "/status/"+tweetID) {
			chosen = &feed.Channel.Items[i]
			break
		}
	}
	if chosen == nil {
		return nil, nil, fmt.Errorf("rsshub feed has no item for status %s (%d items)", tweetID, len(feed.Channel.Items))
	}
	info := &TweetInfo{ID: tweetID, URL: chosen.Link, Author: username, Text: chosen.Title}
	return info, extractMediaFromDescription(chosen.Description), nil
}

// extractMediaFromDescription parses the HTML description produced by
// RSSHub and returns photos/videos in the order they appear.
func extractMediaFromDescription(desc string) []MediaItem {
	var media []MediaItem
	seen := map[string]bool{}
	for _, tagMatch := range mediaTagRE.FindAllStringSubmatch(desc, -1) {
		tagName := strings.ToLower(tagMatch[1])
		tag := tagMatch[0]
		srcMatch := srcAttrRE.FindStringSubmatch(tag)
		if len(srcMatch) < 3 {
			continue
		}
		raw := srcMatch[1]
		if raw == "" {
			raw = srcMatch[2]
		}
		src := strings.TrimSpace(html.UnescapeString(raw))
		if src == "" || seen[src] {
			continue
		}
		u, err := url.Parse(src)
		if err != nil || (u.Scheme != "https" && u.Scheme != "http") {
			continue
		}
		if tagName == "video" {
			seen[src] = true
			kind := "video"
			lowerTag := strings.ToLower(tag)
			if strings.Contains(lowerTag, "autoplay") || strings.Contains(lowerTag, "loop") {
				kind = "gif"
			}
			media = append(media, MediaItem{Kind: kind, VideoCandidates: []MediaCandidate{{URL: src}}})
			continue
		}
		// Only keep tweet photo media; skip avatars, banners and emoji.
		if !strings.HasPrefix(u.Path, "/media/") {
			continue
		}
		seen[src] = true
		media = append(media, MediaItem{Kind: "photo", PhotoURL: src})
	}
	return media
}

type MediaFile struct {
	Path        string
	Size        int64
	ContentType string
}

func (f *MediaFile) Remove() {
	if f != nil && f.Path != "" {
		_ = os.Remove(f.Path)
		f.Path = ""
	}
}

func (tc *TwitterClient) validateMediaURL(rawURL string) (*url.URL, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, fmt.Errorf("invalid media url: %w", err)
	}
	scheme := strings.ToLower(u.Scheme)
	host := strings.ToLower(u.Hostname())
	if scheme != "https" && !(scheme == "http" && (host == "127.0.0.1" || host == "localhost" || host == "::1")) {
		return nil, fmt.Errorf("unsupported media url scheme %q", u.Scheme)
	}
	if tc.mediaHostAllowed == nil || !tc.mediaHostAllowed(host) {
		return nil, fmt.Errorf("media host not allowed: %s", host)
	}
	return u, nil
}

// DownloadMedia downloads a media file from an allowed Twitter CDN host.
func (tc *TwitterClient) DownloadMedia(ctx context.Context, rawURL string, maxBytes int64) ([]byte, string, error) {
	u, err := tc.validateMediaURL(rawURL)
	if err != nil {
		return nil, "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, "", err
	}
	req.Header.Set("User-Agent", twitterUserAgent)
	req.Header.Set("Accept", "*/*")
	resp, err := tc.httpClient.Do(req)
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, "", fmt.Errorf("download media failed: http %d", resp.StatusCode)
	}
	if resp.ContentLength > maxBytes {
		return nil, "", fmt.Errorf("%w: content-length %d exceeds limit %d", ErrMediaTooLarge, resp.ContentLength, maxBytes)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
	if err != nil {
		return nil, "", err
	}
	if int64(len(data)) > maxBytes {
		return nil, "", fmt.Errorf("%w: exceeds limit %d", ErrMediaTooLarge, maxBytes)
	}
	if len(data) == 0 {
		return nil, "", errors.New("downloaded media is empty")
	}
	return data, resp.Header.Get("Content-Type"), nil
}

// DownloadMediaToFile streams a media file into a temporary file so large
// videos can be uploaded without holding them in memory.
func (tc *TwitterClient) DownloadMediaToFile(ctx context.Context, rawURL string, maxBytes int64) (*MediaFile, error) {
	u, err := tc.validateMediaURL(rawURL)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", twitterUserAgent)
	req.Header.Set("Accept", "*/*")
	resp, err := tc.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("download media failed: http %d", resp.StatusCode)
	}
	if resp.ContentLength > maxBytes {
		return nil, fmt.Errorf("%w: content-length %d exceeds limit %d", ErrMediaTooLarge, resp.ContentLength, maxBytes)
	}
	f, err := os.CreateTemp("", "tgbot-media-*")
	if err != nil {
		return nil, err
	}
	cleanup := func() {
		name := f.Name()
		_ = f.Close()
		_ = os.Remove(name)
	}
	written, err := io.Copy(f, io.LimitReader(resp.Body, maxBytes+1))
	if err != nil {
		cleanup()
		return nil, err
	}
	if written > maxBytes {
		cleanup()
		return nil, fmt.Errorf("%w: exceeds limit %d", ErrMediaTooLarge, maxBytes)
	}
	if written == 0 {
		cleanup()
		return nil, errors.New("downloaded media is empty")
	}
	name := f.Name()
	if err := f.Close(); err != nil {
		_ = os.Remove(name)
		return nil, err
	}
	return &MediaFile{Path: name, Size: written, ContentType: resp.Header.Get("Content-Type")}, nil
}
