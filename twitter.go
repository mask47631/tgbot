package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"sort"
	"strings"
	"time"
)

const (
	defaultTwitterAPIBase = "https://api.fxtwitter.com"
	twitterUserAgent      = "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/124.0 Safari/537.36"
	maxTweetAPIResponse   = 4 << 20
)

var (
	errNoTweetLink   = errors.New("no valid tweet link found")
	ErrMediaTooLarge = errors.New("media exceeds size limit")
	urlInTextRE      = regexp.MustCompile(`(?i)https?://[^\s]+`)
	statusPathRE     = regexp.MustCompile(`(?i)/status(?:es)?/(\d+)`)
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

type TwitterClient struct {
	apiBase          string
	httpClient       *http.Client
	log              *slog.Logger
	mediaHostAllowed func(string) bool
}

func NewTwitterClient(apiBase string, log *slog.Logger) *TwitterClient {
	apiBase = strings.TrimSpace(apiBase)
	if apiBase == "" {
		apiBase = defaultTwitterAPIBase
	}
	return &TwitterClient{
		apiBase:          strings.TrimRight(apiBase, "/"),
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

func parseTweetURL(raw string) (string, bool) {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return "", false
	}
	if !isTweetHost(u.Hostname()) {
		return "", false
	}
	m := statusPathRE.FindStringSubmatch(u.Path)
	if len(m) < 2 {
		return "", false
	}
	return m[1], true
}

// ExtractTweetID finds the first valid X/Twitter status link in text,
// resolving t.co short links when necessary. It returns the tweet ID and the
// resolved link.
func (tc *TwitterClient) ExtractTweetID(ctx context.Context, text string) (string, string, error) {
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
		if id, ok := parseTweetURL(link); ok {
			return id, link, nil
		}
	}
	return "", "", errNoTweetLink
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

type fxVariant struct {
	URL         string `json:"url"`
	Bitrate     int    `json:"bitrate"`
	Container   string `json:"container"`
	ContentType string `json:"content_type"`
}

type fxMediaItem struct {
	Type     string      `json:"type"`
	URL      string      `json:"url"`
	Formats  []fxVariant `json:"formats"`
	Variants []fxVariant `json:"variants"`
}

func looksLikeMP4(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	return strings.HasSuffix(strings.ToLower(u.Path), ".mp4")
}

func collectVideoCandidates(itemURL string, groups ...[]fxVariant) []MediaCandidate {
	best := map[string]int{}
	add := func(rawURL string, bitrate int) {
		rawURL = strings.TrimSpace(rawURL)
		if rawURL == "" || !looksLikeMP4(rawURL) {
			return
		}
		if existing, ok := best[rawURL]; !ok || bitrate > existing {
			best[rawURL] = bitrate
		}
	}
	if looksLikeMP4(itemURL) {
		add(itemURL, 0)
	}
	for _, group := range groups {
		for _, v := range group {
			if v.ContentType != "" && !strings.Contains(strings.ToLower(v.ContentType), "mp4") {
				continue
			}
			if strings.EqualFold(v.Container, "m3u8") {
				continue
			}
			if v.Container != "" && !strings.EqualFold(v.Container, "mp4") {
				continue
			}
			add(v.URL, v.Bitrate)
		}
	}
	candidates := make([]MediaCandidate, 0, len(best))
	for u, bitrate := range best {
		candidates = append(candidates, MediaCandidate{URL: u, Bitrate: bitrate})
	}
	sort.Slice(candidates, func(i, j int) bool {
		if candidates[i].Bitrate != candidates[j].Bitrate {
			return candidates[i].Bitrate > candidates[j].Bitrate
		}
		return candidates[i].URL < candidates[j].URL
	})
	return candidates
}

func (tc *TwitterClient) FetchTweet(ctx context.Context, tweetID string) (*TweetInfo, []MediaItem, error) {
	reqCtx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	endpoint := tc.apiBase + "/status/" + url.PathEscape(tweetID)
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, nil, err
	}
	req.Header.Set("User-Agent", twitterUserAgent)
	req.Header.Set("Accept", "application/json")
	resp, err := tc.httpClient.Do(req)
	if err != nil {
		return nil, nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxTweetAPIResponse))
	if err != nil {
		return nil, nil, err
	}
	var fx struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
		Tweet   *struct {
			ID     string `json:"id"`
			URL    string `json:"url"`
			Text   string `json:"text"`
			Author struct {
				ScreenName string `json:"screen_name"`
				Name       string `json:"name"`
			} `json:"author"`
			Media *struct {
				All []fxMediaItem `json:"all"`
			} `json:"media"`
		} `json:"tweet"`
	}
	if err := json.Unmarshal(data, &fx); err != nil {
		return nil, nil, fmt.Errorf("decode tweet API response (http %d): %w", resp.StatusCode, err)
	}
	if resp.StatusCode != http.StatusOK || fx.Code != 200 || fx.Tweet == nil {
		message := fx.Message
		if message == "" {
			message = resp.Status
		}
		return nil, nil, fmt.Errorf("tweet API rejected %s (http %d, code %d): %s", tweetID, resp.StatusCode, fx.Code, message)
	}
	t := fx.Tweet
	info := &TweetInfo{ID: t.ID, URL: t.URL, Author: t.Author.ScreenName, Text: t.Text}
	if info.ID == "" {
		info.ID = tweetID
	}
	var media []MediaItem
	if t.Media != nil {
		for _, m := range t.Media.All {
			switch strings.ToLower(m.Type) {
			case "photo":
				if strings.TrimSpace(m.URL) != "" {
					media = append(media, MediaItem{Kind: "photo", PhotoURL: m.URL})
				}
			case "video", "gif":
				candidates := collectVideoCandidates(m.URL, m.Formats, m.Variants)
				if len(candidates) > 0 {
					media = append(media, MediaItem{Kind: strings.ToLower(m.Type), VideoCandidates: candidates})
				}
			default:
				tc.log.Debug("ignore unsupported tweet media type", "type", m.Type)
			}
		}
	}
	return info, media, nil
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
