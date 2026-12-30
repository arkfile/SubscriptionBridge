package store

import (
	"context"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/arkfile/SubscriptionBridge/internal/protocol"
)

// uniqueSuffix returns a short unique ID suffix for isolated rqlite rows.
func uniqueSuffix(t *testing.T) string {
	t.Helper()
	tok, err := protocol.RandomClaimToken()
	if err != nil {
		t.Fatal(err)
	}
	return protocol.UUIDString(tok)[:8]
}

// openTestRQLite connects to the CI/local rqlite instance or skips locally.
func openTestRQLite(t *testing.T) *RQLite {
	t.Helper()
	raw := os.Getenv("BRIDGE_TEST_RQLITE_URL")
	if raw == "" {
		if os.Getenv("CI") != "" {
			t.Fatal("BRIDGE_TEST_RQLITE_URL is required in CI")
		}
		t.Skip("BRIDGE_TEST_RQLITE_URL not set")
	}
	user := os.Getenv("BRIDGE_TEST_RQLITE_USERNAME")
	pass := os.Getenv("BRIDGE_TEST_RQLITE_PASSWORD")
	db, err := OpenRQLite(raw, user, pass, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(db.Close)
	ctx := context.Background()
	if err := ApplyMigrations(ctx, db); err != nil {
		t.Fatal(err)
	}
	if err := CheckSchema(ctx, db); err != nil {
		t.Fatal(err)
	}
	return db
}

// TestRQLiteMigrationsAndForeignKeys applies schema and rejects orphan rows.
func TestRQLiteMigrationsAndForeignKeys(t *testing.T) {
	db := openTestRQLite(t)
	ctx := context.Background()
	err := db.Apply(ctx, func(tx Tx) error {
		return tx.InsertSubscription(Subscription{
			SubscriptionRef:    "sub_orphan_1",
			CheckoutID:         "subchk_missing",
			PlanID:             "plan_500gb",
			Status:             protocol.StatusActive,
			StateVersion:       1,
			ProcessorFamily:    protocol.ProcessorStripe,
			CurrentPeriodStart: time.Unix(1767225600, 0).UTC(),
			CurrentPeriodEnd:   time.Unix(1769904000, 0).UTC(),
			StateChangedAt:     time.Unix(1767225600, 0).UTC(),
		})
	})
	if err == nil {
		t.Fatal("expected foreign key failure")
	}
}

// TestRQLiteCheckoutAndStateCommit stores a checkout, subscription, and outbound event together.
func TestRQLiteCheckoutAndStateCommit(t *testing.T) {
	db := openTestRQLite(t)
	ctx := context.Background()
	now := time.Unix(1767225600, 0).UTC()
	suf := uniqueSuffix(t)
	checkoutID := "subchk_rqlite_" + suf
	subRef := "sub_rqlite_" + suf
	eventID := "evt_rqlite_" + suf
	err := db.Apply(ctx, func(tx Tx) error {
		if err := tx.InsertCheckout(Checkout{
			CheckoutID:             checkoutID,
			PlanID:                 "plan_500gb",
			NormalizedReturnURL:    "https://app.example.com/",
			ProcessorFamily:        protocol.ProcessorStripe,
			RequestFingerprint:     make([]byte, 32),
			ProviderIdempotencyKey: "k_rqlite_" + suf,
			Status:                 protocol.CheckoutCompleted,
			ExpiresAt:              now.Add(time.Hour),
		}); err != nil {
			return err
		}
		if err := tx.InsertSubscription(Subscription{
			SubscriptionRef:    subRef,
			CheckoutID:         checkoutID,
			PlanID:             "plan_500gb",
			Status:             protocol.StatusActive,
			StateVersion:       1,
			ProcessorFamily:    protocol.ProcessorStripe,
			CurrentPeriodStart: now,
			CurrentPeriodEnd:   now.AddDate(0, 1, 0),
			StateChangedAt:     now,
		}); err != nil {
			return err
		}
		return tx.InsertOutbound(OutboundEvent{
			EventID:         eventID,
			EventType:       protocol.EventActivated,
			SubscriptionRef: subRef,
			CheckoutID:      checkoutID,
			StateVersion:    1,
			PayloadBody:     []byte(`{"ok":true}`),
			NextAttemptAt:   TimePtr(now),
		})
	})
	if err != nil {
		t.Fatal(err)
	}
	err = db.Apply(ctx, func(tx Tx) error {
		ev, err := tx.GetOutbound(eventID)
		if err != nil {
			return err
		}
		if string(ev.PayloadBody) != `{"ok":true}` {
			t.Fatalf("payload %q", ev.PayloadBody)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// TestRQLiteFailedAssertionRollsBack leaves no subscription update when the version check fails.
func TestRQLiteFailedAssertionRollsBack(t *testing.T) {
	db := openTestRQLite(t)
	ctx := context.Background()
	now := time.Unix(1767225600, 0).UTC()
	suf := uniqueSuffix(t)
	checkoutID := "subchk_assert_" + suf
	subRef := "sub_assert_" + suf
	_ = db.Apply(ctx, func(tx Tx) error {
		_ = tx.InsertCheckout(Checkout{
			CheckoutID:             checkoutID,
			PlanID:                 "plan_500gb",
			NormalizedReturnURL:    "https://app.example.com/",
			ProcessorFamily:        protocol.ProcessorStripe,
			RequestFingerprint:     make([]byte, 32),
			ProviderIdempotencyKey: "k_assert_" + suf,
			Status:                 protocol.CheckoutCompleted,
			ExpiresAt:              now.Add(time.Hour),
		})
		return tx.InsertSubscription(Subscription{
			SubscriptionRef:    subRef,
			CheckoutID:         checkoutID,
			PlanID:             "plan_500gb",
			Status:             protocol.StatusActive,
			StateVersion:       1,
			ProcessorFamily:    protocol.ProcessorStripe,
			CurrentPeriodStart: now,
			CurrentPeriodEnd:   now.AddDate(0, 1, 0),
			StateChangedAt:     now,
		})
	})
	err := db.Apply(ctx, func(tx Tx) error {
		if err := tx.ExpectSubscriptionVersion(subRef, 99); err != nil {
			return err
		}
		sub, err := tx.GetSubscription(subRef)
		if err != nil {
			return err
		}
		sub.StateVersion = 2
		return tx.UpdateSubscription(sub)
	})
	if err == nil {
		t.Fatal("expected assertion failure")
	}
	_ = db.Apply(ctx, func(tx Tx) error {
		sub, err := tx.GetSubscription(subRef)
		if err != nil {
			return err
		}
		if sub.StateVersion != 1 {
			t.Fatalf("version %d", sub.StateVersion)
		}
		return nil
	})
}

// TestRQLiteTwoWorkersClaimOneAction proves only one worker claims a due action.
func TestRQLiteTwoWorkersClaimOneAction(t *testing.T) {
	db := openTestRQLite(t)
	ctx := context.Background()
	now := time.Unix(1767225600, 0).UTC()
	suf := uniqueSuffix(t)
	checkoutID := "subchk_claim_" + suf
	subRef := "sub_claim_" + suf
	shopper := "shopper_claim_" + suf
	err := db.Apply(ctx, func(tx Tx) error {
		if err := tx.InsertCheckout(Checkout{
			CheckoutID:                checkoutID,
			PlanID:                    "plan_500gb",
			NormalizedReturnURL:       "https://app.example.com/",
			ProcessorFamily:           protocol.ProcessorAdyen,
			RequestFingerprint:        make([]byte, 32),
			ProviderIdempotencyKey:    "k_claim_" + suf,
			ProcessorShopperReference: StrPtr(shopper),
			Status:                    protocol.CheckoutCompleted,
			ExpiresAt:                 now.Add(time.Hour),
		}); err != nil {
			return err
		}
		if err := tx.InsertSubscription(Subscription{
			SubscriptionRef:           subRef,
			CheckoutID:                checkoutID,
			PlanID:                    "plan_500gb",
			Status:                    protocol.StatusActive,
			StateVersion:              1,
			ProcessorFamily:           protocol.ProcessorAdyen,
			ProcessorShopperReference: StrPtr(shopper),
			CurrentPeriodStart:        now,
			CurrentPeriodEnd:          now.AddDate(0, 1, 0),
			StateChangedAt:            now,
		}); err != nil {
			return err
		}
		return tx.InsertAction(ScheduledAction{
			ActionID:        "act_claim_" + suf,
			ActionKey:       subRef + ":renew:x",
			SubscriptionRef: subRef,
			ActionType:      protocol.ActionRenew,
			TargetAt:        now,
			DueAt:           now,
			Status:          "pending",
		})
	})
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	results := make(chan error, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results <- db.Apply(ctx, func(tx Tx) error {
				_, err := tx.ClaimDueAction(now.Add(time.Second), time.Minute, "pending", protocol.ActionRenew)
				return err
			})
		}()
	}
	wg.Wait()
	close(results)
	var wins, misses int
	for err := range results {
		if err == nil {
			wins++
		} else {
			misses++
		}
	}
	if wins != 1 || misses != 1 {
		t.Fatalf("wins=%d misses=%d", wins, misses)
	}
}
