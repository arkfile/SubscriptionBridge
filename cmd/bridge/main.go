package main

import (
	"context"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/arkfile/SubscriptionBridge/internal/adapters"
	adyenadapter "github.com/arkfile/SubscriptionBridge/internal/adapters/adyen"
	stripeadapter "github.com/arkfile/SubscriptionBridge/internal/adapters/stripe"
	"github.com/arkfile/SubscriptionBridge/internal/config"
	"github.com/arkfile/SubscriptionBridge/internal/engine"
	"github.com/arkfile/SubscriptionBridge/internal/envelope"
	"github.com/arkfile/SubscriptionBridge/internal/hmac"
	"github.com/arkfile/SubscriptionBridge/internal/httpapi"
	"github.com/arkfile/SubscriptionBridge/internal/notify"
	"github.com/arkfile/SubscriptionBridge/internal/protocol"
	"github.com/arkfile/SubscriptionBridge/internal/scheduler"
	"github.com/arkfile/SubscriptionBridge/internal/store"
	"github.com/jackc/pgx/v5/pgxpool"
)

// main loads config, checks schema, and runs HTTP, notifier, and scheduler loops.
func main() {
	log := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))
	cfg, err := config.Load()
	if err != nil {
		log.Error("config", "err", err.Error())
		os.Exit(1)
	}
	if err := cfg.LoadCatalog(); err != nil {
		log.Error("plans", "err", err.Error())
		os.Exit(1)
	}
	keys, err := hmac.DeriveKeys(cfg.PairingRoot)
	if err != nil {
		log.Error("pairing_root", "err", "invalid_format")
		os.Exit(1)
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, cfg.DatabaseURL)
	if err != nil {
		log.Error("database", "err", "pool_init_failed")
		os.Exit(1)
	}
	defer pool.Close()
	if err := store.CheckSchema(ctx, pool); err != nil {
		log.Error("schema", "err", err.Error())
		os.Exit(1)
	}
	db := store.NewPostgres(pool, nil)
	ads := map[string]adapters.ProcessorAdapter{}
	if cfg.StripeSecretKey != "" {
		ads[protocol.ProcessorStripe] = stripeadapter.New(cfg.StripeSecretKey, cfg.StripeWebhookSecret)
	}
	if cfg.AdyenAPIKey != "" {
		ads[protocol.ProcessorAdyen] = adyenadapter.New(cfg.AdyenAPIKey, cfg.AdyenHMACKey, cfg.AdyenEnvironment, cfg.AdyenLivePrefix)
	}
	var box *envelope.Box
	if cfg.AdyenDataEncryptionKey != "" {
		box, err = envelope.New(cfg.AdyenDataEncryptionKey)
		if err != nil {
			log.Error("encryption_key", "err", err.Error())
			os.Exit(1)
		}
	}
	eng := &engine.Engine{Store: db, Config: cfg, Keys: keys, Adapters: ads, Box: box, Log: log}
	api := &httpapi.Server{
		Engine: eng,
		Store:  db,
		Keys:   keys,
		Log:    log,
		Health: func() error { return db.Ping(context.Background()) },
	}
	n := &notify.Notifier{Store: db, Keys: keys, WebhookURL: cfg.ConsumerWebhookURL, Log: log}
	sched := &scheduler.Scheduler{Store: db, Engine: eng, Adyen: ads[protocol.ProcessorAdyen], Box: box, Config: cfg, Log: log}

	runCtx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		n.Loop(runCtx, 2*time.Second)
	}()
	if cfg.SchedulerEnabled {
		wg.Add(1)
		go func() {
			defer wg.Done()
			sched.Loop(runCtx, 5*time.Second)
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		t := time.NewTicker(30 * time.Second)
		defer t.Stop()
		for {
			if runCtx.Err() != nil {
				return
			}
			sweepCtx, cancel := context.WithTimeout(context.WithoutCancel(runCtx), 25*time.Second)
			_ = eng.SweepCheckouts(sweepCtx)
			_ = eng.ReclaimProcessorEvents(sweepCtx)
			cancel()
			select {
			case <-runCtx.Done():
				return
			case <-t.C:
			}
		}
	}()

	srv := &http.Server{
		Addr:              cfg.Listen,
		Handler:           api.Handler(),
		ReadTimeout:       15 * time.Second,
		ReadHeaderTimeout: 5 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    1 << 20,
	}
	go func() {
		<-runCtx.Done()
		shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdown)
	}()
	log.Info("listen", "addr", cfg.Listen)
	var serveErr error
	if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		serveErr = err
		log.Error("http", "err", err.Error())
		stop()
	}

	// Wait for background notifier, scheduler, and sweeper ticks to finish committing
	// before defer pool.Close() closes the PostgreSQL pool.
	wg.Wait()
	if serveErr != nil {
		os.Exit(1)
	}
}
