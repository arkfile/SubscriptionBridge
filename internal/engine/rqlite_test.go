package engine_test

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/arkfile/SubscriptionBridge/internal/adapters"
	"github.com/arkfile/SubscriptionBridge/internal/adapters/fake"
	"github.com/arkfile/SubscriptionBridge/internal/config"
	"github.com/arkfile/SubscriptionBridge/internal/engine"
	"github.com/arkfile/SubscriptionBridge/internal/hmac"
	"github.com/arkfile/SubscriptionBridge/internal/protocol"
	"github.com/arkfile/SubscriptionBridge/internal/store"
	"github.com/arkfile/SubscriptionBridge/internal/testdata"
)

// openEngineRQLite opens a migrated rqlite store for engine integration tests.
func openEngineRQLite(t *testing.T) *store.RQLite {
	t.Helper()
	raw := os.Getenv("BRIDGE_TEST_RQLITE_URL")
	if raw == "" {
		if os.Getenv("CI") != "" {
			t.Fatal("BRIDGE_TEST_RQLITE_URL is required in CI")
		}
		t.Skip("BRIDGE_TEST_RQLITE_URL not set")
	}
	db, err := store.OpenRQLite(raw, os.Getenv("BRIDGE_TEST_RQLITE_USERNAME"), os.Getenv("BRIDGE_TEST_RQLITE_PASSWORD"), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(db.Close)
	ctx := context.Background()
	if err := store.ApplyMigrations(ctx, db); err != nil {
		t.Fatal(err)
	}
	if err := store.CheckSchema(ctx, db); err != nil {
		t.Fatal(err)
	}
	return db
}

// TestRQLiteStartAndActivate runs checkout start and mock activation against rqlite.
func TestRQLiteStartAndActivate(t *testing.T) {
	db := openEngineRQLite(t)
	fx := testdata.Load(t)
	keys, err := hmac.DeriveKeys(fx.PairingRoot.ConfiguredHex)
	if err != nil {
		t.Fatal(err)
	}
	eng := &engine.Engine{
		Store: db,
		Config: config.Config{
			PublicURL:          "https://billing.example.com",
			ConsumerWebhookURL: "https://app.example.com/api/webhooks/subscription-bridge",
			PairingRoot:        fx.PairingRoot.ConfiguredHex,
			DefaultProcessor:   protocol.ProcessorStripe,
			Catalog: config.Catalog{
				DefaultProcessor: protocol.ProcessorStripe,
				Plans: map[string]config.Plan{
					"plan_500gb": {Processor: protocol.ProcessorStripe, Currency: "USD", AmountMinor: 500, Interval: "month", Stripe: config.StripePlan{PriceID: "price_x"}},
				},
			},
		},
		Keys: keys,
		Adapters: map[string]adapters.ProcessorAdapter{
			protocol.ProcessorStripe: fake.New(protocol.ProcessorStripe),
		},
		Clock: func() time.Time { return time.Unix(1767225605, 0).UTC() },
	}
	ctx := context.Background()
	tok, err := protocol.RandomClaimToken()
	if err != nil {
		t.Fatal(err)
	}
	checkoutID := "subchk_engine_" + protocol.UUIDString(tok)[:8]
	payload := []byte(`{"checkout_id":"` + checkoutID + `","plan_id":"plan_500gb","return_url":"https://app.example.com/billing/return","iat":1767225600,"exp":1767226500}`)
	startToken, err := hmac.EncodeToken(keys.Token, payload)
	if err != nil {
		t.Fatal(err)
	}
	start, err := eng.StartCheckout(ctx, startToken)
	if err != nil {
		t.Fatal(err)
	}
	if start.RedirectURL == "" {
		t.Fatal("missing redirect")
	}
	if err := eng.ActivateCheckout(ctx, checkoutID); err != nil {
		t.Fatal(err)
	}
	var ref string
	if err := db.Apply(ctx, func(tx store.Tx) error {
		co, err := tx.GetCheckout(checkoutID)
		if err != nil {
			return err
		}
		if co.SubscriptionRef == nil {
			t.Fatal("missing subscription_ref")
		}
		ref = *co.SubscriptionRef
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	snap, err := eng.Snapshot(ctx, ref)
	if err != nil {
		t.Fatal(err)
	}
	if snap.Status != protocol.StatusActive || snap.StateVersion != 1 {
		t.Fatalf("snapshot %+v", snap)
	}
}

// TestRQLiteConcurrentStartCheckout resumes or conflicts instead of failing closed as a bad request.
func TestRQLiteConcurrentStartCheckout(t *testing.T) {
	db := openEngineRQLite(t)
	fx := testdata.Load(t)
	keys, err := hmac.DeriveKeys(fx.PairingRoot.ConfiguredHex)
	if err != nil {
		t.Fatal(err)
	}
	eng := &engine.Engine{
		Store: db,
		Config: config.Config{
			PublicURL:          "https://billing.example.com",
			ConsumerWebhookURL: "https://app.example.com/api/webhooks/subscription-bridge",
			PairingRoot:        fx.PairingRoot.ConfiguredHex,
			DefaultProcessor:   protocol.ProcessorStripe,
			Catalog: config.Catalog{
				DefaultProcessor: protocol.ProcessorStripe,
				Plans: map[string]config.Plan{
					"plan_500gb": {Processor: protocol.ProcessorStripe, Currency: "USD", AmountMinor: 500, Interval: "month", Stripe: config.StripePlan{PriceID: "price_x"}},
				},
			},
		},
		Keys: keys,
		Adapters: map[string]adapters.ProcessorAdapter{
			protocol.ProcessorStripe: fake.New(protocol.ProcessorStripe),
		},
		Clock: func() time.Time { return time.Unix(1767225605, 0).UTC() },
	}
	tok, err := protocol.RandomClaimToken()
	if err != nil {
		t.Fatal(err)
	}
	checkoutID := "subchk_race_" + protocol.UUIDString(tok)[:8]
	payload := []byte(`{"checkout_id":"` + checkoutID + `","plan_id":"plan_500gb","return_url":"https://app.example.com/billing/return","iat":1767225600,"exp":1767226500}`)
	startToken, err := hmac.EncodeToken(keys.Token, payload)
	if err != nil {
		t.Fatal(err)
	}
	errCh := make(chan error, 2)
	for i := 0; i < 2; i++ {
		go func() {
			_, err := eng.StartCheckout(context.Background(), startToken)
			errCh <- err
		}()
	}
	for i := 0; i < 2; i++ {
		if err := <-errCh; err != nil {
			t.Fatalf("concurrent start: %v", err)
		}
	}
}
