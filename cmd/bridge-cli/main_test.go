package main

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/arkfile/SubscriptionBridge/internal/adapters"
	"github.com/arkfile/SubscriptionBridge/internal/adapters/fake"
	"github.com/arkfile/SubscriptionBridge/internal/protocol"
	"github.com/arkfile/SubscriptionBridge/internal/store"
)

type txTrackingStore struct {
	store.Store
	inTx atomic.Bool
}

func (s *txTrackingStore) InTx(ctx context.Context, fn func(store.Tx) error) error {
	s.inTx.Store(true)
	defer s.inTx.Store(false)
	return s.Store.InTx(ctx, fn)
}

type txAssertingAdapter struct {
	*fake.Adapter
	t     *testing.T
	store *txTrackingStore
	calls int
}

func (a *txAssertingAdapter) GetSubscription(ctx context.Context, sub adapters.ProcessorSubscription) (*adapters.SubscriptionState, error) {
	a.calls++
	if a.store.inTx.Load() {
		a.t.Fatal("GetSubscription called while a database transaction is still open")
	}
	return a.Adapter.GetSubscription(ctx, sub)
}

func TestReconcileCallsProviderOutsideTransaction(t *testing.T) {
	now := time.Unix(1767225605, 0).UTC()
	mem := store.NewMemory(func() time.Time { return now })
	subID := "sub_stripe_1"
	if err := mem.InTx(context.Background(), func(tx store.Tx) error {
		if err := tx.InsertCheckout(store.Checkout{
			CheckoutID:             "subchk_reconcile_1",
			PlanID:                 "plan_500gb",
			NormalizedReturnURL:    "https://app.example.com/",
			ProcessorFamily:        protocol.ProcessorStripe,
			RequestFingerprint:     make([]byte, 32),
			ProviderIdempotencyKey: "k_rec",
			Status:                 protocol.CheckoutCompleted,
			ExpiresAt:              now.Add(time.Hour),
		}); err != nil {
			return err
		}
		return tx.InsertSubscription(store.Subscription{
			SubscriptionRef:         "sub_reconcile_1",
			CheckoutID:              "subchk_reconcile_1",
			PlanID:                  "plan_500gb",
			Status:                  protocol.StatusActive,
			StateVersion:            1,
			ProcessorFamily:         protocol.ProcessorStripe,
			ProcessorSubscriptionID: &subID,
			CurrentPeriodStart:      now,
			CurrentPeriodEnd:        now.AddDate(0, 1, 0),
			StateChangedAt:          now,
		})
	}); err != nil {
		t.Fatal(err)
	}

	tracked := &txTrackingStore{Store: mem}
	ad := &txAssertingAdapter{Adapter: fake.New(protocol.ProcessorStripe), t: t, store: tracked}
	rows, err := reconcileSubscriptions(context.Background(), tracked, map[string]adapters.ProcessorAdapter{
		protocol.ProcessorStripe: ad,
	}, 200)
	if err != nil {
		t.Fatal(err)
	}
	if ad.calls != 1 || len(rows) != 1 || rows[0]["provider_status"] != protocol.StatusActive {
		t.Fatalf("unexpected reconcile rows=%+v calls=%d", rows, ad.calls)
	}
}

func TestSanitizeErrorRedactsCredentials(t *testing.T) {
	err := errors.New("connect postgres://bridge_app:SuperSecretPass123@db.internal:5432/bridge?sslmode=require failed")
	got := sanitizeError(err)
	if strings.Contains(got, "SuperSecretPass123") || strings.Contains(got, "bridge_app") {
		t.Fatalf("credentials leaked in sanitized error: %q", got)
	}
	if !strings.Contains(got, "postgres://[redacted]@db.internal:5432/bridge") {
		t.Fatalf("unexpected sanitized format: %q", got)
	}
}
