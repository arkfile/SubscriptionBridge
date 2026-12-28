package main

import (
	"context"
	"crypto/tls"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/arkfile/SubscriptionBridge/internal/adapters"
	"github.com/arkfile/SubscriptionBridge/internal/adapters/fake"
	"github.com/arkfile/SubscriptionBridge/internal/config"
	"github.com/arkfile/SubscriptionBridge/internal/engine"
	"github.com/arkfile/SubscriptionBridge/internal/hmac"
	"github.com/arkfile/SubscriptionBridge/internal/httpapi"
	"github.com/arkfile/SubscriptionBridge/internal/notify"
	"github.com/arkfile/SubscriptionBridge/internal/protocol"
	"github.com/arkfile/SubscriptionBridge/internal/store"
)

// main runs an in-memory mock bridge with fake processors for local consumer tests.
func main() {
	root := os.Getenv("BRIDGE_CONSUMER_PAIRING_ROOT")
	if root == "" {
		root = "000102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f"
	}
	keys, err := hmac.DeriveKeys(root)
	if err != nil {
		os.Exit(1)
	}
	mem := store.NewMemory(nil)
	plans := map[string]config.Plan{}
	for _, rawID := range strings.Split(getenv("BRIDGE_MOCK_PLANS", "plan_500gb"), ",") {
		planID := strings.TrimSpace(rawID)
		if planID == "" {
			continue
		}
		plans[planID] = config.Plan{
			Processor:   protocol.ProcessorStripe,
			Currency:    "USD",
			AmountMinor: 500,
			Interval:    "month",
			Stripe:      config.StripePlan{PriceID: "price_fake_" + planID},
			Adyen:       config.AdyenPlan{MerchantAccount: "MockMerchant", CountryCode: "CH"},
		}
	}
	cfg := config.Config{
		PublicURL:          "http://127.0.0.1:8787",
		ConsumerWebhookURL: getenv("CONSUMER_WEBHOOK_URL", "http://127.0.0.1:9/webhook"),
		PairingRoot:        root,
		DefaultProcessor:   protocol.ProcessorStripe,
		Catalog: config.Catalog{
			DefaultProcessor: protocol.ProcessorStripe,
			Plans:            plans,
		},
	}
	eng := &engine.Engine{
		Store:  mem,
		Config: cfg,
		Keys:   keys,
		Adapters: map[string]adapters.ProcessorAdapter{
			protocol.ProcessorStripe: fake.New(protocol.ProcessorStripe),
			protocol.ProcessorAdyen:  fake.New(protocol.ProcessorAdyen),
		},
		Log: slog.New(slog.NewTextHandler(os.Stdout, nil)),
	}
	var webhookClient *http.Client
	if os.Getenv("BRIDGE_MOCK_INSECURE_WEBHOOK_TLS") == "true" {
		webhookClient = &http.Client{
			Timeout: 15 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
			Transport: &http.Transport{
				TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, //nolint:gosec // local self-signed dev consumer only
			},
		}
	}
	n := &notify.Notifier{Store: mem, Keys: keys, WebhookURL: cfg.ConsumerWebhookURL, Client: webhookClient}
	api := &httpapi.Server{
		Engine:      eng,
		Store:       mem,
		Keys:        keys,
		Health:      func() error { return nil },
		EnableMock:  true,
		MockDeliver: n.RunOnce,
		MockReplay:  n.DeliverBytes,
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go n.Loop(ctx, time.Second)
	addr := getenv("BRIDGE_LISTEN", "127.0.0.1:8787")
	srv := &http.Server{Addr: addr, Handler: api.Handler(), ReadHeaderTimeout: 5 * time.Second}
	if err := srv.ListenAndServe(); err != nil {
		os.Exit(1)
	}
}

// getenv returns an environment value or fallback.
func getenv(k, d string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return d
}
