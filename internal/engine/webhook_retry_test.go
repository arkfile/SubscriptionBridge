package engine_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/arkfile/SubscriptionBridge/internal/adapters"
	"github.com/arkfile/SubscriptionBridge/internal/adapters/fake"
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
	_ = mem.InTx(context.Background(), func(tx store.Tx) error {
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
	_ = mem.InTx(context.Background(), func(tx store.Tx) error {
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
	_ = mem.InTx(context.Background(), func(tx store.Tx) error {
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
	_ = mem.InTx(context.Background(), func(tx store.Tx) error {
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
