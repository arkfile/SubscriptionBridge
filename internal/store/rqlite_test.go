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

// TestRQLiteConcurrentApplyMigrations lets two clients migrate the same node safely.
func TestRQLiteConcurrentApplyMigrations(t *testing.T) {
	raw := os.Getenv("BRIDGE_TEST_RQLITE_URL")
	if raw == "" {
		if os.Getenv("CI") != "" {
			t.Fatal("BRIDGE_TEST_RQLITE_URL is required in CI")
		}
		t.Skip("BRIDGE_TEST_RQLITE_URL not set")
	}
	user := os.Getenv("BRIDGE_TEST_RQLITE_USERNAME")
	pass := os.Getenv("BRIDGE_TEST_RQLITE_PASSWORD")
	errCh := make(chan error, 2)
	for i := 0; i < 2; i++ {
		go func() {
			db, err := OpenRQLite(raw, user, pass, nil)
			if err != nil {
				errCh <- err
				return
			}
			defer db.Close()
			errCh <- ApplyMigrations(context.Background(), db)
		}()
	}
	for i := 0; i < 2; i++ {
		if err := <-errCh; err != nil {
			t.Fatal(err)
		}
	}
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
				_, err := tx.ClaimAction("act_claim_"+suf, now.Add(time.Second), time.Minute)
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

// TestRQLiteStaleWorkerCannotFinishAction rejects a fenced action completion after reclaim.
func TestRQLiteStaleWorkerCannotFinishAction(t *testing.T) {
	db := openTestRQLite(t)
	ctx := context.Background()
	now := time.Unix(1767225600, 0).UTC()
	suf := uniqueSuffix(t)
	checkoutID := "subchk_fence_" + suf
	subRef := "sub_fence_" + suf
	shopper := "shopper_fence_" + suf
	actionID := "act_fence_" + suf
	err := db.Apply(ctx, func(tx Tx) error {
		if err := tx.InsertCheckout(Checkout{
			CheckoutID:                checkoutID,
			PlanID:                    "plan_500gb",
			NormalizedReturnURL:       "https://app.example.com/",
			ProcessorFamily:           protocol.ProcessorAdyen,
			RequestFingerprint:        make([]byte, 32),
			ProviderIdempotencyKey:    "k_fence_" + suf,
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
			ActionID:        actionID,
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
	var first ScheduledAction
	if err := db.Apply(ctx, func(tx Tx) error {
		var err error
		first, err = tx.ClaimAction(actionID, now.Add(time.Second), time.Minute)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	var second ScheduledAction
	if err := db.Apply(ctx, func(tx Tx) error {
		var err error
		second, err = tx.ClaimAction(actionID, now.Add(2*time.Minute), time.Minute)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if second.FencingToken <= first.FencingToken {
		t.Fatalf("fence %d %d", first.FencingToken, second.FencingToken)
	}
	err = db.Apply(ctx, func(tx Tx) error {
		return tx.FinishAction(first.ActionID, *first.ClaimToken, first.FencingToken, "completed", nil, nil)
	})
	if err != ErrNotOwned {
		t.Fatalf("stale worker must not finish: %v", err)
	}
}

// TestRQLiteStaleNotifierCannotCompleteOutbound rejects a stolen outbound fence.
func TestRQLiteStaleNotifierCannotCompleteOutbound(t *testing.T) {
	db := openTestRQLite(t)
	ctx := context.Background()
	now := time.Unix(1767225600, 0).UTC()
	suf := uniqueSuffix(t)
	checkoutID := "subchk_out_" + suf
	subRef := "sub_out_" + suf
	eventID := "evt_out_" + suf
	err := db.Apply(ctx, func(tx Tx) error {
		if err := tx.InsertCheckout(Checkout{
			CheckoutID:             checkoutID,
			PlanID:                 "plan_500gb",
			NormalizedReturnURL:    "https://app.example.com/",
			ProcessorFamily:        protocol.ProcessorStripe,
			RequestFingerprint:     make([]byte, 32),
			ProviderIdempotencyKey: "k_out_" + suf,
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
	claimOurs := func(at time.Time) OutboundEvent {
		t.Helper()
		for i := 0; i < 16; i++ {
			var ev OutboundEvent
			err := db.Apply(ctx, func(tx Tx) error {
				var err error
				ev, err = tx.ClaimDueOutbound(at, time.Minute)
				return err
			})
			if err != nil {
				t.Fatal(err)
			}
			if ev.EventID == eventID {
				return ev
			}
		}
		t.Fatal("did not claim target outbound event")
		return OutboundEvent{}
	}
	first := claimOurs(now.Add(time.Second))
	second := claimOurs(now.Add(2 * time.Minute))
	if second.EventID != first.EventID || second.FencingToken <= first.FencingToken {
		t.Fatalf("reclaim %+v %+v", first, second)
	}
	err = db.Apply(ctx, func(tx Tx) error {
		return tx.CompleteOutbound(first.EventID, *first.ClaimToken, first.FencingToken, now.Add(2*time.Minute))
	})
	if err != ErrNotOwned {
		t.Fatalf("stale notifier must not complete: %v", err)
	}
}

// TestRQLiteDuplicateActionKeyDoesNotAbortBatch keeps state changes durable when the action already exists.
func TestRQLiteDuplicateActionKeyDoesNotAbortBatch(t *testing.T) {
	db := openTestRQLite(t)
	ctx := context.Background()
	now := time.Unix(1767225600, 0).UTC()
	suf := uniqueSuffix(t)
	checkoutID := "subchk_act_" + suf
	subRef := "sub_act_" + suf
	shopper := "shopper_act_" + suf
	key := subRef + ":renew:dup"
	err := db.Apply(ctx, func(tx Tx) error {
		if err := tx.InsertCheckout(Checkout{
			CheckoutID:                checkoutID,
			PlanID:                    "plan_500gb",
			NormalizedReturnURL:       "https://app.example.com/",
			ProcessorFamily:           protocol.ProcessorAdyen,
			RequestFingerprint:        make([]byte, 32),
			ProviderIdempotencyKey:    "k_act_" + suf,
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
			ActionID:        "act_first_" + suf,
			ActionKey:       key,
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
	err = db.Apply(ctx, func(tx Tx) error {
		if err := tx.ExpectSubscriptionVersion(subRef, 1); err != nil {
			return err
		}
		sub, err := tx.GetSubscription(subRef)
		if err != nil {
			return err
		}
		sub.StateVersion = 2
		if err := tx.UpdateSubscription(sub); err != nil {
			return err
		}
		return tx.InsertAction(ScheduledAction{
			ActionID:        "act_second_" + suf,
			ActionKey:       key,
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
	if err := db.Apply(ctx, func(tx Tx) error {
		sub, err := tx.GetSubscription(subRef)
		if err != nil {
			return err
		}
		if sub.StateVersion != 2 {
			t.Fatalf("version %d", sub.StateVersion)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// TestRQLiteListAttemptsFiltersBeforeLimit returns matching statuses even when newer rows differ.
func TestRQLiteListAttemptsFiltersBeforeLimit(t *testing.T) {
	db := openTestRQLite(t)
	ctx := context.Background()
	now := time.Unix(1767225600, 0).UTC()
	suf := uniqueSuffix(t)
	checkoutID := "subchk_list_" + suf
	subRef := "sub_list_" + suf
	shopper := "shopper_list_" + suf
	err := db.Apply(ctx, func(tx Tx) error {
		if err := tx.InsertCheckout(Checkout{
			CheckoutID:                checkoutID,
			PlanID:                    "plan_500gb",
			NormalizedReturnURL:       "https://app.example.com/",
			ProcessorFamily:           protocol.ProcessorAdyen,
			RequestFingerprint:        make([]byte, 32),
			ProviderIdempotencyKey:    "k_list_" + suf,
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
			Status:                    protocol.StatusPastDue,
			StateVersion:              1,
			ProcessorFamily:           protocol.ProcessorAdyen,
			ProcessorShopperReference: StrPtr(shopper),
			CurrentPeriodStart:        now,
			CurrentPeriodEnd:          now.AddDate(0, 1, 0),
			StateChangedAt:            now,
		}); err != nil {
			return err
		}
		if err := tx.InsertAction(ScheduledAction{
			ActionID:        "act_list_" + suf,
			ActionKey:       subRef + ":renew:list",
			SubscriptionRef: subRef,
			ActionType:      protocol.ActionRenew,
			TargetAt:        now,
			DueAt:           now,
			Status:          "pending",
		}); err != nil {
			return err
		}
		if err := tx.InsertAttempt(ChargeAttempt{
			AttemptID:          "att_old_" + suf,
			ActionID:           "act_list_" + suf,
			SubscriptionRef:    subRef,
			PeriodStart:        now,
			PeriodEnd:          now.AddDate(0, 1, 0),
			AttemptNumber:      1,
			ProviderEndpoint:   "https://example.invalid",
			ProviderAPIVersion: "v71",
			MerchantAccount:    "E2E",
			AmountMinor:        500,
			Currency:           "USD",
			AttemptReference:   "ref_old_" + suf,
			ShopperReference:   shopper,
			IdempotencyKey:     "idemp_old_" + suf,
			RequestFingerprint: make([]byte, 32),
			RequestCiphertext:  []byte("ct"),
			RequestNonce:       []byte("nonce-old-12"),
			RequestKeyVersion:  "v1",
			Status:             "prepared",
		}); err != nil {
			return err
		}
		return tx.InsertAttempt(ChargeAttempt{
			AttemptID:          "att_new_" + suf,
			ActionID:           "act_list_" + suf,
			SubscriptionRef:    subRef,
			PeriodStart:        now,
			PeriodEnd:          now.AddDate(0, 1, 0),
			AttemptNumber:      2,
			ProviderEndpoint:   "https://example.invalid",
			ProviderAPIVersion: "v71",
			MerchantAccount:    "E2E",
			AmountMinor:        500,
			Currency:           "USD",
			AttemptReference:   "ref_new_" + suf,
			ShopperReference:   shopper,
			IdempotencyKey:     "idemp_new_" + suf,
			RequestFingerprint: make([]byte, 32),
			RequestCiphertext:  []byte("ct"),
			RequestNonce:       []byte("nonce-new-12"),
			RequestKeyVersion:  "v1",
			Status:             "prepared",
		})
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Apply(ctx, func(tx Tx) error {
		old, err := tx.GetAttempt("att_old_" + suf)
		if err != nil {
			return err
		}
		old.Status = "uncertain"
		old.FirstSubmittedAt = TimePtr(now)
		old.ResolutionDeadline = TimePtr(now.Add(24 * time.Hour))
		if err := tx.UpdateAttempt(old); err != nil {
			return err
		}
		newer, err := tx.GetAttempt("att_new_" + suf)
		if err != nil {
			return err
		}
		newer.Status = "refused"
		newer.FirstSubmittedAt = TimePtr(now.Add(time.Second))
		newer.ResolutionDeadline = TimePtr(now.Add(24 * time.Hour))
		newer.CompletedAt = TimePtr(now.Add(time.Second))
		return tx.UpdateAttempt(newer)
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.Apply(ctx, func(tx Tx) error {
		rows, err := tx.ListAttempts([]string{"uncertain"}, 1)
		if err != nil {
			return err
		}
		if len(rows) != 1 || rows[0].Status != "uncertain" {
			t.Fatalf("attempts %+v", rows)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
