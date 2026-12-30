package notify_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/arkfile/SubscriptionBridge/internal/hmac"
	"github.com/arkfile/SubscriptionBridge/internal/notify"
	"github.com/arkfile/SubscriptionBridge/internal/protocol"
	"github.com/arkfile/SubscriptionBridge/internal/store"
	"github.com/arkfile/SubscriptionBridge/internal/testdata"
)

// TestDeadLetterOnOther4xx dead-letters outbound events after a non-retryable 4xx.
func TestDeadLetterOnOther4xx(t *testing.T) {
	fx := testdata.Load(t)
	keys, _ := hmac.DeriveKeys(fx.PairingRoot.ConfiguredHex)
	now := time.Unix(1767225605, 0).UTC()
	mem := store.NewMemory(func() time.Time { return now })
	_ = mem.Apply(context.Background(), func(tx store.Tx) error {
		shopper := "sbr_test"
		_ = tx.InsertCheckout(store.Checkout{
			CheckoutID: "subchk_7f3a9c2e", PlanID: "plan_500gb", NormalizedReturnURL: "https://app.example.com/",
			ProcessorFamily: protocol.ProcessorAdyen, RequestFingerprint: bytes32(), ProviderIdempotencyKey: "k",
			ProcessorShopperReference: &shopper, Status: protocol.CheckoutCompleted, ExpiresAt: now.Add(time.Hour),
		})
		_ = tx.InsertSubscription(store.Subscription{
			SubscriptionRef: "sub_a8f3c1d2", CheckoutID: "subchk_7f3a9c2e", PlanID: "plan_500gb",
			Status: protocol.StatusActive, StateVersion: 1, ProcessorFamily: protocol.ProcessorAdyen,
			ProcessorShopperReference: &shopper,
			CurrentPeriodStart: now, CurrentPeriodEnd: now.AddDate(0, 1, 0), StateChangedAt: now,
		})
		return tx.InsertOutbound(store.OutboundEvent{
			EventID: "evt_550e8400-e29b-41d4-a716-446655440000", EventType: protocol.EventActivated,
			SubscriptionRef: "sub_a8f3c1d2", CheckoutID: "subchk_7f3a9c2e", StateVersion: 1,
			PayloadBody: []byte(fx.Callback.BodyJSONUTF8), DeliveryState: protocol.DeliveryPending, NextAttemptAt: &now,
		})
	})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer srv.Close()
	n := &notify.Notifier{Store: mem, Keys: keys, WebhookURL: srv.URL, Clock: func() time.Time { return now }}
	if err := n.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	_ = mem.Apply(context.Background(), func(tx store.Tx) error {
		ev, err := tx.GetOutbound("evt_550e8400-e29b-41d4-a716-446655440000")
		if err != nil {
			t.Fatal(err)
		}
		if ev.DeliveryState != protocol.DeliveryDeadLettered {
			t.Fatalf("state %s", ev.DeliveryState)
		}
		return nil
	})
}

// bytes32 returns a 32-byte test key.
func bytes32() []byte {
	b := make([]byte, 32)
	for i := range b {
		b[i] = byte(i)
	}
	return b
}

// TestStuckDeliveryAlertsAt1hAnd24h verifies SPEC.md delay alerting without duplicates.
func TestStuckDeliveryAlertsAt1hAnd24h(t *testing.T) {
	fx := testdata.Load(t)
	keys, _ := hmac.DeriveKeys(fx.PairingRoot.ConfiguredHex)
	created := time.Unix(1767225605, 0).UTC()
	now := created
	mem := store.NewMemory(func() time.Time { return now })
	_ = mem.Apply(context.Background(), func(tx store.Tx) error {
		shopper := "sbr_alert"
		_ = tx.InsertCheckout(store.Checkout{
			CheckoutID: "subchk_7f3a9c2e", PlanID: "plan_500gb", NormalizedReturnURL: "https://app.example.com/",
			ProcessorFamily: protocol.ProcessorAdyen, RequestFingerprint: bytes32(), ProviderIdempotencyKey: "k_alert",
			ProcessorShopperReference: &shopper, Status: protocol.CheckoutCompleted, ExpiresAt: created.Add(time.Hour),
		})
		_ = tx.InsertSubscription(store.Subscription{
			SubscriptionRef: "sub_a8f3c1d2", CheckoutID: "subchk_7f3a9c2e", PlanID: "plan_500gb",
			Status: protocol.StatusActive, StateVersion: 1, ProcessorFamily: protocol.ProcessorAdyen,
			ProcessorShopperReference: &shopper,
			CurrentPeriodStart: created, CurrentPeriodEnd: created.AddDate(0, 1, 0), StateChangedAt: created,
		})
		return tx.InsertOutbound(store.OutboundEvent{
			EventID: "evt_550e8400-e29b-41d4-a716-446655440000", EventType: protocol.EventActivated,
			SubscriptionRef: "sub_a8f3c1d2", CheckoutID: "subchk_7f3a9c2e", StateVersion: 1,
			PayloadBody: []byte(fx.Callback.BodyJSONUTF8), DeliveryState: protocol.DeliveryPending,
			NextAttemptAt: &created, CreatedAt: created,
		})
	})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	var alerts []string
	n := &notify.Notifier{
		Store:      mem,
		Keys:       keys,
		WebhookURL: srv.URL,
		Clock:      func() time.Time { return now },
		RetryAt:    func(_ int, ts time.Time) time.Time { return ts },
		OnAlert: func(threshold string, _ store.OutboundEvent, errClass string) {
			alerts = append(alerts, threshold+":"+errClass)
		},
	}

	// Under 1h: no alert.
	now = created.Add(30 * time.Minute)
	if err := n.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(alerts) != 0 {
		t.Fatalf("unexpected early alert: %v", alerts)
	}

	// Past 1h: fires once, not repeated on another retry at 2h.
	now = created.Add(65 * time.Minute)
	if err := n.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	now = created.Add(2 * time.Hour)
	if err := n.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(alerts) != 1 || alerts[0] != "1h:http_5xx" {
		t.Fatalf("alerts at 2h = %v, want [1h:http_5xx]", alerts)
	}

	// Past 24h: fires 24h alert once.
	now = created.Add(25 * time.Hour)
	if err := n.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	now = created.Add(26 * time.Hour)
	if err := n.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(alerts) != 2 || alerts[1] != "24h:http_5xx" {
		t.Fatalf("alerts at 26h = %v, want [1h:http_5xx 24h:http_5xx]", alerts)
	}
}
