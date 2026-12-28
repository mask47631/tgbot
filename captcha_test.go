package main

import (
	"bytes"
	"image/png"
	"os"
	"strings"
	"testing"
	"time"
)

func TestGenerateCaptchaChallenge(t *testing.T) {
	for i := 0; i < 200; i++ {
		answer, options := generateCaptchaChallenge()
		if len(answer) != captchaLength {
			t.Fatalf("answer %q length = %d, want %d", answer, len(answer), captchaLength)
		}
		for _, r := range answer {
			if !strings.ContainsRune(captchaAlphabet, r) {
				t.Fatalf("answer %q contains invalid rune %q", answer, r)
			}
		}
		if len(options) != 4 {
			t.Fatalf("options length = %d, want 4", len(options))
		}
		seen := map[string]bool{}
		answerCount := 0
		for _, opt := range options {
			if len(opt) != captchaLength {
				t.Fatalf("option %q length = %d, want %d", opt, len(opt), captchaLength)
			}
			if seen[opt] {
				t.Fatalf("duplicate option %q in %v", opt, options)
			}
			seen[opt] = true
			if opt == answer {
				answerCount++
			}
		}
		if answerCount != 1 {
			t.Fatalf("answer %q appears %d times in options %v", answer, answerCount, options)
		}
	}
}

func TestRenderCaptcha(t *testing.T) {
	answer, _ := generateCaptchaChallenge()
	data, err := renderCaptcha(answer)
	if err != nil {
		t.Fatalf("renderCaptcha: %v", err)
	}
	img, err := png.Decode(bytes.NewReader(data))
	if err != nil {
		t.Fatalf("decode captcha png: %v", err)
	}
	if img.Bounds().Dx() != captchaWidth || img.Bounds().Dy() != captchaHeight {
		t.Fatalf("captcha size = %dx%d, want %dx%d", img.Bounds().Dx(), img.Bounds().Dy(), captchaWidth, captchaHeight)
	}
	if out := os.Getenv("CAPTCHA_SAMPLE_OUT"); out != "" {
		if err := os.WriteFile(out, data, 0o644); err != nil {
			t.Fatalf("write sample: %v", err)
		}
		t.Logf("sample captcha %s written to %s", answer, out)
	}
}

func TestParseCallbackData(t *testing.T) {
	cases := []struct {
		in    string
		token string
		idx   int
		ok    bool
	}{
		{"v:abcdef0123456789:0", "abcdef0123456789", 0, true},
		{"v:abcdef0123456789:3", "abcdef0123456789", 3, true},
		{"v:token:2", "token", 2, true},
		{"x:token:2", "", 0, false},
		{"v:token", "", 0, false},
		{"v::2", "", 0, false},
		{"v:token:", "", 0, false},
		{"v:token:abc", "", 0, false},
		{"", "", 0, false},
	}
	for _, tc := range cases {
		token, idx, ok := parseCallbackData(tc.in)
		if ok != tc.ok || token != tc.token || idx != tc.idx {
			t.Errorf("parseCallbackData(%q) = (%q, %d, %v), want (%q, %d, %v)", tc.in, token, idx, ok, tc.token, tc.idx, tc.ok)
		}
	}
}

func TestRandomToken(t *testing.T) {
	seen := map[string]bool{}
	for i := 0; i < 50; i++ {
		tok, err := randomToken(8)
		if err != nil {
			t.Fatalf("randomToken: %v", err)
		}
		if len(tok) != 16 {
			t.Fatalf("token length = %d, want 16", len(tok))
		}
		if seen[tok] {
			t.Fatalf("duplicate token %q", tok)
		}
		seen[tok] = true
	}
}

func TestFormatDurationCN(t *testing.T) {
	cases := map[time.Duration]string{
		10 * time.Minute: "10 分钟",
		90 * time.Second: "1 分 30 秒",
		2 * time.Second:  "2 秒",
		0:                "0 秒",
	}
	for d, want := range cases {
		if got := formatDurationCN(d); got != want {
			t.Errorf("formatDurationCN(%v) = %q, want %q", d, got, want)
		}
	}
}
