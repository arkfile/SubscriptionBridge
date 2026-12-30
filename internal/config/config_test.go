package config_test

import (
	"os"
	"testing"

	"github.com/arkfile/SubscriptionBridge/internal/config"
	"github.com/arkfile/SubscriptionBridge/internal/protocol"
	"github.com/arkfile/SubscriptionBridge/internal/testdata"
)

// TestParseExamplePlans checks that config/plans.example.yaml parses.
func TestParseExamplePlans(t *testing.T) {
	raw, err := os.ReadFile(testdata.ModuleRoot(t) + "/config/plans.example.yaml")
	if err != nil {
		t.Fatal(err)
	}
	cat, err := config.ParseCatalog(raw)
	if err != nil {
		t.Fatal(err)
	}
	if cat.DefaultProcessor != protocol.ProcessorStripe {
		t.Fatalf("default %s", cat.DefaultProcessor)
	}
	plan, ok := cat.Plans["plan_500gb"]
	if !ok {
		t.Fatal("missing plan_500gb")
	}
	if plan.AmountMinor != 500 || plan.Currency != "USD" || plan.Interval != "month" || plan.Stripe.PriceID == "" {
		t.Fatalf("plan fields not parsed: %+v", plan)
	}
}

// TestValidateCoreRequiresRqlite checks fail-closed rqlite configuration.
func TestValidateCoreRequiresRqlite(t *testing.T) {
	cfg := config.Config{
		PublicURL:          "https://billing.example.com",
		ConsumerWebhookURL: "https://app.example.com/api/webhooks/subscription-bridge",
		PairingRoot:        "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
		Listen:             "127.0.0.1:8787",
		RqliteURL:          "http://127.0.0.1:14001",
		RqliteUsername:     "bridge-db",
		RqlitePassword:     "secret",
		RqliteConsistency:  "linearizable",
	}
	if err := cfg.ValidateCore(); err != nil {
		t.Fatal(err)
	}
	cfg.RqliteURL = "http://127.0.0.1:4001"
	if err := cfg.ValidateCore(); err == nil {
		t.Fatal("expected Arkfile default port rejection")
	}
	cfg.RqliteURL = "http://db.example.com:14001"
	if err := cfg.ValidateCore(); err == nil {
		t.Fatal("expected non-loopback rejection")
	}
	cfg.RqliteURL = "http://127.0.0.1:14001"
	cfg.RqliteConsistency = "weak"
	if err := cfg.ValidateCore(); err == nil {
		t.Fatal("expected weak consistency rejection")
	}
}

// TestFakeProcessorsRequireLoopback rejects fake processors off loopback.
func TestFakeProcessorsRequireLoopback(t *testing.T) {
	cfg := config.Config{
		PublicURL:          "http://127.0.0.1:18787",
		ConsumerWebhookURL: "http://127.0.0.1:18788/webhook",
		PairingRoot:        "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
		Listen:             "127.0.0.1:18787",
		RqliteURL:          "http://127.0.0.1:14101",
		RqliteUsername:     "bridge-e2e",
		RqlitePassword:     "secret",
		RqliteConsistency:  "linearizable",
		FakeProcessors:     true,
	}
	if err := cfg.ValidateCore(); err != nil {
		t.Fatal(err)
	}
	cfg.Listen = "0.0.0.0:18787"
	if err := cfg.ValidateCore(); err == nil {
		t.Fatal("expected non-loopback fake processor rejection")
	}
}
