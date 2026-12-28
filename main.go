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
	Token    string
	OwnerID  int64
	APIBase  string
	Timeout  time.Duration
	DataFile string
	LogFile  string
	Debug    bool
	Notify   bool
}

func envOr(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}

func envInt64Default(keys ...string) int64 {
	for _, key := range keys {
		if v := strings.TrimSpace(os.Getenv(key)); v != "" {
			if n, err := strconv.ParseInt(v, 10, 64); err == nil {
				return n
			}
		}
	}
	return 0
}

func parseConfig() Config {
	var cfg Config
	tokenDefault := envOr("BOT_TOKEN", envOr("TELEGRAM_BOT_TOKEN", ""))
	flag.StringVar(&cfg.Token, "token", tokenDefault, "Telegram bot token (env BOT_TOKEN / TELEGRAM_BOT_TOKEN)")
	flag.Int64Var(&cfg.OwnerID, "owner-id", envInt64Default("BOT_OWNER_ID", "OWNER_ID"), "Telegram user ID of the bot owner; the bot only works in chats where this user is the creator (env OWNER_ID)")
	flag.StringVar(&cfg.APIBase, "api-base", envOr("TELEGRAM_API_BASE", "https://api.telegram.org"), "Telegram Bot API base URL")
	flag.DurationVar(&cfg.Timeout, "timeout", 10*time.Minute, "how long a new member has to complete verification")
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
	if cfg.OwnerID <= 0 {
		fmt.Fprintln(os.Stderr, "ERROR: owner user id is required: set OWNER_ID env var or pass -owner-id (the bot only works in chats where this user is the creator)")
		flag.Usage()
		os.Exit(2)
	}
	if cfg.Timeout <= 0 {
		fmt.Fprintln(os.Stderr, "ERROR: -timeout must be positive")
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
