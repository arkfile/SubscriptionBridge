package engine_test

import (
	"context"
	"errors"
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

// TestWebhookRetryCompletesAfterObserveFailure finishes activation on the provider retry.
func TestWebhookRetryCompletesAfterObserveFailure(t *testing.T) {
	eng, _, mem := testEngine(t)
	fx := testdata.Load(t)
	if _, err := eng.StartCheckout(context.Background(), fx.StartToken.Token); err != nil {
		t.Fatal(err)
	}
	ad := eng.Adapters[protocol.ProcessorStripe].(*fake.Adapter)
	now := time.Unix(1767225605, 0).UTC()
	ad.SetSub("sub_retry_1", adapters.SubscriptionState{
		Status:              protocol.StatusActive,
		CurrentPeriodStart:  now,
		CurrentPeriodEnd:    protocol.AddCalendarMonths(now, 1),
		ProcessorSubID:      "sub_retry_1",
		ProcessorCustomerID: "cus_retry_1",
		CheckoutID:          "subchk_7f3a9c2e",
	})
	ad.FailGet = errors.New("stripe unavailable")
	body := []byte(`{"kind":"stripe.checkout_changed","event_id":"evt_retry_1","checkout_id":"subchk_7f3a9c2e","processor_subscription_id":"sub_retry_1","processor_customer_id":"cus_retry_1","success":true}`)
	if err := eng.IngestAndProcess(context.Background(), protocol.ProcessorStripe, nil, body); err == nil {
		t.Fatal("expected first observe failure")
	}
	if err := eng.IngestAndProcess(context.Background(), protocol.ProcessorStripe, nil, body); err != nil {
		t.Fatal(err)
	}
	_ = mem.Apply(context.Background(), func(tx store.Tx) error {
		c, err := tx.GetCheckout("subchk_7f3a9c2e")
		if err != nil {
			return err
		}
		if c.SubscriptionRef == nil {
			t.Fatal("retry must activate")
		}
		sub, err := tx.GetSubscription(*c.SubscriptionRef)
		if err != nil {
			return err
		}
		if sub.Status != protocol.StatusActive {
			t.Fatalf("status %s", sub.Status)
		}
		ev, err := tx.GetProcessorEvent(protocol.ProcessorStripe, "evt_retry_1")
		if err != nil {
			return err
		}
		if ev.ProcessingState != "processed" {
			t.Fatalf("state %s", ev.ProcessingState)
		}
		return nil
	})
	if err := eng.IngestAndProcess(context.Background(), protocol.ProcessorStripe, nil, body); err != nil {
		t.Fatal(err)
	}
}

// TestCheckoutExpirySweeper expires a pending checkout at the session deadline.
func TestCheckoutExpirySweeper(t *testing.T) {
	eng, _, mem := testEngine(t)
	fx := testdata.Load(t)
	if _, err := eng.StartCheckout(context.Background(), fx.StartToken.Token); err != nil {
		t.Fatal(err)
	}
	_ = mem.Apply(context.Background(), func(tx store.Tx) error {
		c, err := tx.GetCheckout("subchk_7f3a9c2e")
		if err != nil {
			return err
		}
		min := time.Unix(1767225605, 0).UTC().Add(protocol.MinCheckoutSessionTTL)
		if c.ExpiresAt.Before(min) {
			t.Fatalf("session expiry too soon: %s", c.ExpiresAt)
		}
		c.ExpiresAt = time.Unix(1767225605, 0).UTC()
		return tx.UpdateCheckout(c)
	})
	if err := eng.SweepCheckouts(context.Background()); err != nil {
		t.Fatal(err)
	}
	_ = mem.Apply(context.Background(), func(tx store.Tx) error {
		c, err := tx.GetCheckout("subchk_7f3a9c2e")
		if err != nil {
			return err
		}
		if c.Status != protocol.CheckoutExpired {
			t.Fatalf("status %s", c.Status)
		}
		return nil
	})
}

// TestStripeActivationFromSubscriptionMetadata recovers checkout_id after a missed checkout event.
func TestStripeActivationFromSubscriptionMetadata(t *testing.T) {
	eng, _, mem := testEngine(t)
	fx := testdata.Load(t)
	if _, err := eng.StartCheckout(context.Background(), fx.StartToken.Token); err != nil {
		t.Fatal(err)
	}
	ad := eng.Adapters[protocol.ProcessorStripe].(*fake.Adapter)
	now := time.Unix(1767225605, 0).UTC()
	ad.SetSub("sub_meta_1", adapters.SubscriptionState{
		Status:              protocol.StatusActive,
		CurrentPeriodStart:  now,
		CurrentPeriodEnd:    protocol.AddCalendarMonths(now, 1),
		ProcessorSubID:      "sub_meta_1",
		ProcessorCustomerID: "cus_meta_1",
		CheckoutID:          "subchk_7f3a9c2e",
	})
	body := []byte(`{"kind":"stripe.subscription_changed","event_id":"evt_meta_1","processor_subscription_id":"sub_meta_1","success":true}`)
	if err := eng.IngestAndProcess(context.Background(), protocol.ProcessorStripe, nil, body); err != nil {
		t.Fatal(err)
	}
	_ = mem.Apply(context.Background(), func(tx store.Tx) error {
		c, err := tx.GetCheckout("subchk_7f3a9c2e")
		if err != nil {
			return err
		}
		if c.SubscriptionRef == nil {
			t.Fatal("subscription metadata must activate checkout")
		}
		return nil
	})
}

// TestDelayedAdyenWebhookActivatesPaidCheckout accepts a payment that occurred before expiry even if the webhook arrives later.
func TestDelayedAdyenWebhookActivatesPaidCheckout(t *testing.T) {
	fx := testdata.Load(t)
	keys, err := hmac.DeriveKeys(fx.PairingRoot.ConfiguredHex)
	if err != nil {
		t.Fatal(err)
	}
	clock := time.Unix(1767225605, 0).UTC()
	mem := store.NewMemory(func() time.Time { return clock })
	eng := &engine.Engine{
		Store: mem,
		Config: config.Config{
			PublicURL:        "https://billing.example.com",
			DefaultProcessor: protocol.ProcessorAdyen,
			Catalog: config.Catalog{DefaultProcessor: protocol.ProcessorAdyen, Plans: map[string]config.Plan{
				"plan_500gb": {Processor: protocol.ProcessorAdyen, Currency: "USD", AmountMinor: 500, Interval: "month", Adyen: config.AdyenPlan{MerchantAccount: "ExampleMerchant", CountryCode: "CH"}},
			}},
		},
		Keys:     keys,
		Adapters: map[string]adapters.ProcessorAdapter{protocol.ProcessorAdyen: fake.New(protocol.ProcessorAdyen)},
		Clock:    func() time.Time { return clock },
	}
	if _, err := eng.StartCheckout(context.Background(), fx.StartToken.Token); err != nil {
		t.Fatal(err)
	}
	var expires time.Time
	_ = mem.Apply(context.Background(), func(tx store.Tx) error {
		c, err := tx.GetCheckout("subchk_7f3a9c2e")
		if err != nil {
			return err
		}
		expires = c.ExpiresAt
		return nil
	})
	paidAt := expires.Add(-time.Minute)
	clock = expires.Add(time.Minute)
	if err := eng.SweepCheckouts(context.Background()); err != nil {
		t.Fatal(err)
	}
	body := []byte(`{"kind":"adyen.initial_authorisation","event_id":"psp_late:AUTHORISATION:true:","checkout_id":"subchk_7f3a9c2e","processor_payment_id":"psp_late","success":true,"provider_occurred_at":"` + protocol.FormatUTC(paidAt) + `"}`)
	if err := eng.IngestAndProcess(context.Background(), protocol.ProcessorAdyen, nil, body); err != nil {
		t.Fatal(err)
	}
	_ = mem.Apply(context.Background(), func(tx store.Tx) error {
		c, err := tx.GetCheckout("subchk_7f3a9c2e")
		if err != nil {
			return err
		}
		if c.SubscriptionRef == nil {
			t.Fatal("delayed Adyen webhook must activate a payment accepted before expiry")
		}
		return nil
	})
}

// TestLateAdyenPaymentAfterExpiryDoesNotActivate refuses a payment the provider reports after checkout expiry.
func TestLateAdyenPaymentAfterExpiryDoesNotActivate(t *testing.T) {
	fx := testdata.Load(t)
	keys, err := hmac.DeriveKeys(fx.PairingRoot.ConfiguredHex)
	if err != nil {
		t.Fatal(err)
	}
	clock := time.Unix(1767225605, 0).UTC()
	mem := store.NewMemory(func() time.Time { return clock })
	eng := &engine.Engine{
		Store: mem,
		Config: config.Config{
			PublicURL:        "https://billing.example.com",
			DefaultProcessor: protocol.ProcessorAdyen,
			Catalog: config.Catalog{DefaultProcessor: protocol.ProcessorAdyen, Plans: map[string]config.Plan{
				"plan_500gb": {Processor: protocol.ProcessorAdyen, Currency: "USD", AmountMinor: 500, Interval: "month", Adyen: config.AdyenPlan{MerchantAccount: "ExampleMerchant", CountryCode: "CH"}},
			}},
		},
		Keys:     keys,
		Adapters: map[string]adapters.ProcessorAdapter{protocol.ProcessorAdyen: fake.New(protocol.ProcessorAdyen)},
		Clock:    func() time.Time { return clock },
	}
	if _, err := eng.StartCheckout(context.Background(), fx.StartToken.Token); err != nil {
		t.Fatal(err)
	}
	var expires time.Time
	_ = mem.Apply(context.Background(), func(tx store.Tx) error {
		c, err := tx.GetCheckout("subchk_7f3a9c2e")
		if err != nil {
			return err
		}
		expires = c.ExpiresAt
		return nil
	})
	clock = expires.Add(2 * time.Minute)
	if err := eng.SweepCheckouts(context.Background()); err != nil {
		t.Fatal(err)
	}
	paidAt := expires.Add(time.Minute)
	body := []byte(`{"kind":"adyen.initial_authorisation","event_id":"psp_after:AUTHORISATION:true:","checkout_id":"subchk_7f3a9c2e","processor_payment_id":"psp_after","success":true,"provider_occurred_at":"` + protocol.FormatUTC(paidAt) + `"}`)
	if err := eng.IngestAndProcess(context.Background(), protocol.ProcessorAdyen, nil, body); err != nil {
		t.Fatal(err)
	}
	_ = mem.Apply(context.Background(), func(tx store.Tx) error {
		c, err := tx.GetCheckout("subchk_7f3a9c2e")
		if err != nil {
			return err
		}
		if c.SubscriptionRef != nil {
			t.Fatal("payment after checkout expiry must not activate")
		}
		ev, err := tx.GetProcessorEvent(protocol.ProcessorAdyen, "psp_after:AUTHORISATION:true:")
		if err != nil {
			return err
		}
		if ev.ProcessingState != "manual_review" {
			t.Fatalf("late Adyen payment must be manual_review, got %s", ev.ProcessingState)
		}
		return nil
	})
}

// TestDelayedStripeWebhookActivatesPaidCheckout accepts a Stripe period that started before expiry after the webhook is delayed.
func TestDelayedStripeWebhookActivatesPaidCheckout(t *testing.T) {
	eng, _, mem := testEngine(t)
	fx := testdata.Load(t)
	if _, err := eng.StartCheckout(context.Background(), fx.StartToken.Token); err != nil {
		t.Fatal(err)
	}
	var expires time.Time
	_ = mem.Apply(context.Background(), func(tx store.Tx) error {
		c, err := tx.GetCheckout("subchk_7f3a9c2e")
		if err != nil {
			return err
		}
		expires = c.ExpiresAt
		c.Status = protocol.CheckoutExpired
		return tx.UpdateCheckout(c)
	})
	paidAt := expires.Add(-time.Minute)
	ad := eng.Adapters[protocol.ProcessorStripe].(*fake.Adapter)
	ad.SetSub("sub_delay_1", adapters.SubscriptionState{
		Status:              protocol.StatusActive,
		CurrentPeriodStart:  paidAt,
		CurrentPeriodEnd:    protocol.AddCalendarMonths(paidAt, 1),
		ProcessorSubID:      "sub_delay_1",
		ProcessorCustomerID: "cus_delay_1",
		CheckoutID:          "subchk_7f3a9c2e",
	})
	body := []byte(`{"kind":"stripe.checkout_changed","event_id":"evt_delay_1","checkout_id":"subchk_7f3a9c2e","processor_subscription_id":"sub_delay_1","processor_customer_id":"cus_delay_1","success":true}`)
	if err := eng.IngestAndProcess(context.Background(), protocol.ProcessorStripe, nil, body); err != nil {
		t.Fatal(err)
	}
	_ = mem.Apply(context.Background(), func(tx store.Tx) error {
		c, err := tx.GetCheckout("subchk_7f3a9c2e")
		if err != nil {
			return err
		}
		if c.SubscriptionRef == nil {
			t.Fatal("delayed Stripe webhook must activate a period that started before expiry")
		}
		return nil
	})
}

// TestStripeCheckoutCompletionRefusedAfterExpiryDoesNotMarkProcessed keeps a late Stripe payment visible to operators.
func TestStripeCheckoutCompletionRefusedAfterExpiryDoesNotMarkProcessed(t *testing.T) {
	eng, _, mem := testEngine(t)
	fx := testdata.Load(t)
	if _, err := eng.StartCheckout(context.Background(), fx.StartToken.Token); err != nil {
		t.Fatal(err)
	}
	var expires time.Time
	_ = mem.Apply(context.Background(), func(tx store.Tx) error {
		c, err := tx.GetCheckout("subchk_7f3a9c2e")
		if err != nil {
			return err
		}
		expires = c.ExpiresAt
		c.Status = protocol.CheckoutExpired
		return tx.UpdateCheckout(c)
	})
	paidAt := expires.Add(time.Minute)
	ad := eng.Adapters[protocol.ProcessorStripe].(*fake.Adapter)
	ad.SetSub("sub_late_1", adapters.SubscriptionState{
		Status:              protocol.StatusActive,
		CurrentPeriodStart:  paidAt,
		CurrentPeriodEnd:    protocol.AddCalendarMonths(paidAt, 1),
		ProcessorSubID:      "sub_late_1",
		ProcessorCustomerID: "cus_late_1",
		CheckoutID:          "subchk_7f3a9c2e",
	})
	body := []byte(`{"kind":"stripe.checkout_changed","event_id":"evt_late_1","checkout_id":"subchk_7f3a9c2e","processor_subscription_id":"sub_late_1","processor_customer_id":"cus_late_1","success":true}`)
	if err := eng.IngestAndProcess(context.Background(), protocol.ProcessorStripe, nil, body); err != nil {
		t.Fatal(err)
	}
	_ = mem.Apply(context.Background(), func(tx store.Tx) error {
		c, err := tx.GetCheckout("subchk_7f3a9c2e")
		if err != nil {
			return err
		}
		if c.SubscriptionRef != nil {
			t.Fatal("Stripe completion after expiry must not activate")
		}
		ev, err := tx.GetProcessorEvent(protocol.ProcessorStripe, "evt_late_1")
		if err != nil {
			return err
		}
		if ev.ProcessingState == "processed" {
			t.Fatal("refused Stripe checkout completion must not be marked processed")
		}
		if ev.ProcessingState != "manual_review" {
			t.Fatalf("state %s", ev.ProcessingState)
		}
		return nil
	})
}
