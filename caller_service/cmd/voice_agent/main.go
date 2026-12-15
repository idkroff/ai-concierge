package main

import (
	"context"
	"errors"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"concierge/internal/budget"
	"concierge/internal/handlers"
	"concierge/internal/models"
	"concierge/internal/orgsearch"
	"concierge/internal/parser"
	"concierge/internal/service"
	"concierge/pkg/asterisk"
	"concierge/pkg/yandex"
)

func main() {
	if e := run(); e != nil {
		log.Fatal(e)
	}
}
func run() error {
	cfg, err := models.LoadConfig()
	if err != nil {
		return err
	}
	limits, err := budget.Open(cfg.Limits)
	if err != nil {
		return err
	}
	defer limits.Close()
	pbx, err := asterisk.New()
	if err != nil {
		return err
	}
	defer pbx.Close()
	calls := &service.CallService{Config: cfg, PBX: pbx, RealtimeURL: yandex.URL, SynthesisURL: yandex.SynthesisURL}
	resolver := orgsearch.New(cfg.APIKey, cfg.Folder, orgsearch.SitesFromEnv())
	resolver.Reserve = limits.Search
	p := parser.New(cfg.APIKey, cfg.Folder, resolver)
	ws := &handlers.WSHandler{Service: calls, Budget: limits}
	parse := handlers.NewParseHandler(p, limits)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	mux := http.NewServeMux()
	mux.Handle("/ws", handlers.Authorized(cfg.Token, http.HandlerFunc(ws.ServeWS)))
	mux.Handle("/parse", handlers.Authorized(cfg.Token, http.HandlerFunc(parse.HandleParse)))
	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("OK")) })
	mux.HandleFunc("/ready", func(w http.ResponseWriter, r *http.Request) {
		if !pbx.Ready(r.Context()) {
			http.Error(w, "AMI unavailable", 503)
			return
		}
		w.Write([]byte("OK"))
	})
	srv := &http.Server{Addr: ":" + cfg.HTTPPort, Handler: mux, ReadHeaderTimeout: 4 * time.Second, ReadTimeout: 10 * time.Second, IdleTimeout: 30 * time.Second, MaxHeaderBytes: 16384, BaseContext: func(net.Listener) context.Context { return ctx }}
	result := make(chan error, 1)
	go func() { result <- srv.ListenAndServe() }()
	select {
	case <-ctx.Done():
		shutdown, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		defer cancel()
		return srv.Shutdown(shutdown)
	case e := <-result:
		if errors.Is(e, http.ErrServerClosed) {
			return nil
		}
		return e
	}
}
