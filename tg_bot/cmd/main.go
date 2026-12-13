package main

import (
	"context"
	"log"
	"os"
	"os/signal"
	"syscall"
	"time"

	tele "gopkg.in/telebot.v3"

	"tg_bot/config"
	"tg_bot/internal/bot"
	"tg_bot/internal/caller"
	"tg_bot/internal/llm"
	"tg_bot/internal/repo/quota"
	"tg_bot/internal/repo/ydb"
	"tg_bot/internal/usecase"
)

func main() {
	cfg, err := config.Load()
	if err != nil {
		log.Fatalf("load config: %v", err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	var model usecase.Model
	if cfg.MemoryEnabled {
		model, err = llm.NewClient(llm.Config{APIKey: cfg.APIKey, FolderID: cfg.FolderID, BaseURL: cfg.BaseURL, ModelURI: cfg.ModelURI, EmbModelURI: cfg.EmbModelURI, Timeout: cfg.LLMTimeout})
		if err != nil {
			log.Fatal("invalid AI client configuration")
		}
	}
	initCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	store, err := ydb.New(initCtx, cfg.YDBDSN, cfg.YDBSAKeyFile)
	cancel()
	if err != nil {
		log.Fatal("unable to connect to YDB or initialize tables")
	}
	defer func() {
		c, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = store.Close(c)
	}()
	if cfg.StateDir != "" {
		ledger, err := quota.New(store.Calls, cfg.StateDir, cfg.CallerAuthToken)
		if err != nil {
			log.Fatal("unable to open protected quota journal")
		}
		store.Calls = ledger
	}
	b, err := tele.NewBot(tele.Settings{URL: cfg.TelegramAPIURL,
		Token: cfg.BotToken, Poller: &tele.LongPoller{Timeout: 3 * time.Second},
		Client:  telegramClient(cfg.TelegramLocalPort, cfg.TelegramProxyURL),
		OnError: func(error, tele.Context) { log.Println("telegram: request failed") },
	})
	if err != nil {
		log.Fatal("unable to initialize Telegram bot")
	}
	h := bot.NewHandler(ctx, cfg, store, caller.NewClient(cfg.CallerServiceURL, cfg.CallerAuthToken), model)
	h.Register(b)
	if path := os.Getenv("BOT_READY_FILE"); path != "" {
		if err := os.WriteFile(path, []byte("ready\n"), 0600); err != nil {
			log.Fatal("cannot set readiness marker")
		}
		defer os.Remove(path)
	}
	log.Println("bot ready")
	go b.Start()
	<-ctx.Done()
	b.Stop()
	h.Wait()
	log.Println("bot stopped")
}
