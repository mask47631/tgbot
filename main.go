package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"
)

type Config struct {
	Token             string
	AllowedChats      []int64
	AllowedUsers      []int64
	LeaveUnknownChats bool
	APIBase           string
	TwitterAPIBase    string
	Timeout           time.Duration
	MaxVideoMB        int
	DataFile          string
	LogFile           string
	Debug             bool
	Notify            bool
}

func envOr(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}

func envIntDefault(key string, fallback int) int {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return fallback
}

func parseIDList(raw string) ([]int64, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	seen := map[int64]bool{}
	var ids []int64
	for _, part := range strings.FieldsFunc(raw, func(r rune) bool {
		return r == ',' || r == ';' || r == ' ' || r == '\n' || r == '\t'
	}) {
		n, err := strconv.ParseInt(part, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("invalid id %q", part)
		}
		if !seen[n] {
			seen[n] = true
			ids = append(ids, n)
		}
	}
	return ids, nil
}

func parseConfig() Config {
	var cfg Config
	tokenDefault := envOr("BOT_TOKEN", envOr("TELEGRAM_BOT_TOKEN", ""))
	flag.StringVar(&cfg.Token, "token", tokenDefault, "Telegram bot token (env BOT_TOKEN / TELEGRAM_BOT_TOKEN)")
	allowedChatsRaw := flag.String("allowed-chats", envOr("ALLOWED_CHATS", ""), "comma-separated chat IDs where the bot may work (env ALLOWED_CHATS)")
	allowedUsersRaw := flag.String("allowed-users", envOr("ALLOWED_USERS", ""), "comma-separated Telegram user IDs allowed to use the bot in private chat (env ALLOWED_USERS)")
	flag.BoolVar(&cfg.LeaveUnknownChats, "leave-unknown-chats", true, "automatically leave chats that are not in the allowed list")
	flag.StringVar(&cfg.APIBase, "api-base", envOr("TELEGRAM_API_BASE", "https://api.telegram.org"), "Telegram Bot API base URL")
	flag.StringVar(&cfg.TwitterAPIBase, "fx-api-base", envOr("FXTWITTER_API_BASE", defaultTwitterAPIBase), "tweet info API base URL (fxtwitter-compatible)")
	flag.DurationVar(&cfg.Timeout, "timeout", 10*time.Minute, "how long a new member has to complete verification")
	flag.IntVar(&cfg.MaxVideoMB, "max-video-mb", envIntDefault("MAX_VIDEO_MB", defaultMaxVideoMB), "maximum video size in MB to download and send")
	flag.StringVar(&cfg.DataFile, "data", "tgbot-state.json", "path to the persistent state file")
	flag.StringVar(&cfg.LogFile, "log-file", envOr("LOG_FILE", ""), "log file path (logs always go to stdout too; empty = stdout only)")
	flag.BoolVar(&cfg.Debug, "debug", false, "enable debug logging (includes captcha answers and API traces)")
	flag.BoolVar(&cfg.Notify, "notify", true, "send a short notice to the group when a user is kicked for timeout")
	flag.Parse()

	cfg.Token = strings.TrimSpace(cfg.Token)
	cfg.APIBase = strings.TrimRight(strings.TrimSpace(cfg.APIBase), "/")
	if cfg.Token == "" {
		fmt.Fprintln(os.Stderr, "ERROR: bot token is required: set BOT_TOKEN env var or pass -token")
		flag.Usage()
		os.Exit(2)
	}
	allowedChats, err := parseIDList(*allowedChatsRaw)
	if err != nil {
		fmt.Fprintf(os.Stderr, "ERROR: invalid -allowed-chats: %v\n", err)
		os.Exit(2)
	}
	if len(allowedChats) == 0 {
		fmt.Fprintln(os.Stderr, "ERROR: at least one allowed chat id is required: set ALLOWED_CHATS env or pass -allowed-chats (e.g. -1001234567890,-1009876543210)")
		flag.Usage()
		os.Exit(2)
	}
	allowedUsers, err := parseIDList(*allowedUsersRaw)
	if err != nil {
		fmt.Fprintf(os.Stderr, "ERROR: invalid -allowed-users: %v\n", err)
		os.Exit(2)
	}
	cfg.AllowedChats = allowedChats
	cfg.AllowedUsers = allowedUsers
	if cfg.Timeout <= 0 {
		fmt.Fprintln(os.Stderr, "ERROR: -timeout must be positive")
		os.Exit(2)
	}
	if cfg.MaxVideoMB <= 0 {
		fmt.Fprintln(os.Stderr, "ERROR: -max-video-mb must be positive")
		os.Exit(2)
	}
	return cfg
}

func main() {
	cfg := parseConfig()
	logger, closeLog, err := newLogger(cfg.LogFile, cfg.Debug)
	if err != nil {
		fmt.Fprintf(os.Stderr, "ERROR: init logger failed: %v\n", err)
		os.Exit(1)
	}
	defer closeLog()

	if err := run(cfg, logger); err != nil {
		logger.Error("bot exited with error", "error", err.Error())
		closeLog()
		os.Exit(1)
	}
	logger.Info("bot stopped")
}

func run(cfg Config, logger *slog.Logger) error {
	api := NewAPI(cfg.APIBase, cfg.Token, logger)
	me, err := api.GetMe(context.Background())
	if err != nil {
		return fmt.Errorf("getMe failed (check bot token and network): %w", err)
	}
	logger.Info("bot authenticated", "bot_id", me.ID, "bot_username", me.Username, "bot_name", me.Display())

	commands := defaultBotCommands()
	if err := api.SetMyCommands(context.Background(), commands); err != nil {
		logger.Warn("setMyCommands failed; command menu not updated", "error", err.Error())
	} else {
		logger.Info("bot command menu updated", "commands", len(commands))
	}

	store, err := NewStore(cfg.DataFile, logger)
	if err != nil {
		return fmt.Errorf("init state store: %w", err)
	}
	bot, err := NewBot(cfg, api, store, logger, me)
	if err != nil {
		return fmt.Errorf("load state: %w", err)
	}
	bot.RecoverPending()

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	return bot.Run(ctx)
}
