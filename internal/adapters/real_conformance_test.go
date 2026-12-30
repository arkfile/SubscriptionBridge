package adapters_test

import (
	"context"
	cryptohmac "crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/arkfile/SubscriptionBridge/internal/adapters"
	adyenadapter "github.com/arkfile/SubscriptionBridge/internal/adapters/adyen"
	stripeadapter "github.com/arkfile/SubscriptionBridge/internal/adapters/stripe"
	"github.com/arkfile/SubscriptionBridge/internal/config"
	"github.com/arkfile/SubscriptionBridge/internal/engine"
	"github.com/arkfile/SubscriptionBridge/internal/envelope"
	"github.com/arkfile/SubscriptionBridge/internal/hmac"
	"github.com/arkfile/SubscriptionBridge/internal/protocol"
	"github.com/arkfile/SubscriptionBridge/internal/scheduler"
	"github.com/arkfile/SubscriptionBridge/internal/store"
	"github.com/arkfile/SubscriptionBridge/internal/testdata"
)

const stripeWebhookSecret = "whsec_conformance"
const adyenHMACHex = "00112233445566778899aabbccddeeff00112233445566778899aabbccddeeff"

func assertNoConsumerIdentity(t *testing.T, raw string) {
	t.Helper()
	lower := strings.ToLower(raw)
	for _, forbidden := range []string{"username", "client_reference_id", "customer_email", "alice", "bob"} {
		if strings.Contains(lower, forbidden) {
			t.Fatalf("outbound provider payload leaked forbidden identity token %q: %s", forbidden, raw)
		}
	}
}

// TestConformanceRealStripeAdapter drives the production Stripe adapter through the full SPEC.md lifecycle.
func TestConformanceRealStripeAdapter(t *testing.T) {
	fx := testdata.Load(t)
	keys, err := hmac.DeriveKeys(fx.PairingRoot.ConfiguredHex)
	if err != nil {
		t.Fatal(err)
	}
	clock := time.Unix(1767225605, 0).UTC()
	periodStart := clock
	periodEnd := protocol.AddCalendarMonths(clock, 1)
	stripeStatus := "active"
	cancelAtEnd := false
	cancelCalls := 0
	deleteCalls := 0

	mux := http.NewServeMux()
	mux.HandleFunc("/v1/checkout/sessions", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Stripe-Version") != stripeadapter.APIVersion {
			t.Errorf("missing Stripe-Version")
		}
		raw, _ := io.ReadAll(r.Body)
		bodyStr := string(raw)
		assertNoConsumerIdentity(t, bodyStr)
		if !strings.Contains(bodyStr, "subchk_7f3a9c2e") {
			t.Errorf("checkout session missing opaque checkout_id: %s", bodyStr)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":         "cs_conf_1",
			"url":        "https://checkout.stripe.com/c/pay/cs_conf_1",
			"expires_at": clock.Add(protocol.CheckoutSessionTTL).Unix(),
		})
	})
	mux.HandleFunc("/v1/billing_portal/sessions", func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		assertNoConsumerIdentity(t, string(raw))
		_ = json.NewEncoder(w).Encode(map[string]any{
			"url": "https://billing.stripe.com/p/session/test_conf_1",
		})
	})
	mux.HandleFunc("/v1/subscriptions/", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodPost:
			raw, _ := io.ReadAll(r.Body)
			if strings.Contains(string(raw), "cancel_at_period_end=true") {
				cancelAtEnd = true
				cancelCalls++
			}
		case http.MethodDelete:
			stripeStatus = "canceled"
			cancelAtEnd = false
			deleteCalls++
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":                   "sub_conf_1",
			"customer":             "cus_conf_1",
			"status":               stripeStatus,
			"cancel_at_period_end": cancelAtEnd,
			"metadata":             map[string]any{"checkout_id": "subchk_7f3a9c2e"},
			"items": map[string]any{"data": []any{map[string]any{
				"current_period_start": periodStart.Unix(),
				"current_period_end":   periodEnd.Unix(),
				"price":                map[string]any{"id": "price_x"},
			}}},
		})
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	ad := stripeadapter.New("sk_test", stripeWebhookSecret)
	ad.APIBase = srv.URL
	ad.Client = srv.Client()
	mem := store.NewMemory(func() time.Time { return clock })
	eng := &engine.Engine{
		Store: mem,
		Config: config.Config{
			PublicURL:        "https://billing.example.com",
			DefaultProcessor: protocol.ProcessorStripe,
			Catalog: config.Catalog{DefaultProcessor: protocol.ProcessorStripe, Plans: map[string]config.Plan{
				"plan_500gb": {Processor: protocol.ProcessorStripe, Currency: "USD", AmountMinor: 500, Interval: "month", Stripe: config.StripePlan{PriceID: "price_x"}},
			}},
		},
		Keys:     keys,
		Adapters: map[string]adapters.ProcessorAdapter{protocol.ProcessorStripe: ad},
		Clock:    func() time.Time { return clock },
	}
	ctx := context.Background()

	// 1. Checkout + exact retry idempotency.
	res, err := eng.StartCheckout(ctx, fx.StartToken.Token)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(res.RedirectURL, "checkout.stripe.com") {
		t.Fatalf("redirect %s", res.RedirectURL)
	}
	resRetry, err := eng.StartCheckout(ctx, fx.StartToken.Token)
	if err != nil || !resRetry.Resumed || resRetry.RedirectURL != res.RedirectURL {
		t.Fatalf("checkout retry = (%+v, %v)", resRetry, err)
	}

	// 2. Activation + duplicate webhook idempotency.
	body := []byte(`{"id":"evt_stripe_checkout","type":"checkout.session.completed","created":1767225605,"data":{"object":{"id":"cs_conf_1","customer":"cus_conf_1","subscription":"sub_conf_1","metadata":{"checkout_id":"subchk_7f3a9c2e"}}}}`)
	sig := stripeadapter.SignWebhookForTest(stripeWebhookSecret, body, time.Now().UTC())
	if err := eng.IngestAndProcess(ctx, protocol.ProcessorStripe, http.Header{"Stripe-Signature": []string{sig}}, body); err != nil {
		t.Fatal(err)
	}
	if err := eng.IngestAndProcess(ctx, protocol.ProcessorStripe, http.Header{"Stripe-Signature": []string{sig}}, body); err != nil {
		t.Fatal(err)
	}
	ref := checkoutRef(t, mem)
	snap, err := eng.Snapshot(ctx, ref)
	if err != nil || snap.Status != protocol.StatusActive || snap.StateVersion != 1 {
		t.Fatalf("activate %+v %v", snap, err)
	}

	// 3. Renewal + duplicate delivery idempotency.
	periodStart = periodEnd
	periodEnd = protocol.AddCalendarMonths(periodStart, 1)
	renew := []byte(`{"id":"evt_stripe_renew","type":"invoice.paid","created":1767225605,"data":{"object":{"id":"in_conf_1","parent":{"type":"subscription_details","subscription_details":{"subscription":"sub_conf_1"}}}}}`)
	renewSig := stripeadapter.SignWebhookForTest(stripeWebhookSecret, renew, time.Now().UTC())
	if err := eng.IngestAndProcess(ctx, protocol.ProcessorStripe, http.Header{"Stripe-Signature": []string{renewSig}}, renew); err != nil {
		t.Fatal(err)
	}
	if err := eng.IngestAndProcess(ctx, protocol.ProcessorStripe, http.Header{"Stripe-Signature": []string{renewSig}}, renew); err != nil {
		t.Fatal(err)
	}
	snap, _ = eng.Snapshot(ctx, ref)
	if snap.StateVersion != 2 || snap.Status != protocol.StatusActive {
		t.Fatalf("renew %+v", snap)
	}

	// 4. Past due + recovery.
	stripeStatus = "past_due"
	pastDue := []byte(`{"id":"evt_stripe_pastdue","type":"invoice.payment_failed","created":1767225610,"data":{"object":{"id":"in_conf_2","parent":{"type":"subscription_details","subscription_details":{"subscription":"sub_conf_1"}}}}}`)
	pastDueSig := stripeadapter.SignWebhookForTest(stripeWebhookSecret, pastDue, time.Now().UTC())
	if err := eng.IngestAndProcess(ctx, protocol.ProcessorStripe, http.Header{"Stripe-Signature": []string{pastDueSig}}, pastDue); err != nil {
		t.Fatal(err)
	}
	snap, _ = eng.Snapshot(ctx, ref)
	if snap.Status != protocol.StatusPastDue || snap.StateVersion != 3 {
		t.Fatalf("past_due %+v", snap)
	}

	stripeStatus = "active"
	recoverEv := []byte(`{"id":"evt_stripe_recover","type":"customer.subscription.updated","created":1767225620,"data":{"object":{"id":"sub_conf_1"}}}`)
	recoverSig := stripeadapter.SignWebhookForTest(stripeWebhookSecret, recoverEv, time.Now().UTC())
	if err := eng.IngestAndProcess(ctx, protocol.ProcessorStripe, http.Header{"Stripe-Signature": []string{recoverSig}}, recoverEv); err != nil {
		t.Fatal(err)
	}
	snap, _ = eng.Snapshot(ctx, ref)
	if snap.Status != protocol.StatusActive || snap.StateVersion != 4 {
		t.Fatalf("recover %+v", snap)
	}

	// 5. Portal session + GetSubscription reconciliation.
	portalURL, err := ad.CreatePortalSession(ctx, "cus_conf_1", "https://app.example.com/billing")
	if err != nil || !strings.Contains(portalURL, "billing.stripe.com") {
		t.Fatalf("portal %q %v", portalURL, err)
	}
	reconciled, err := ad.GetSubscription(ctx, adapters.ProcessorSubscription{Family: protocol.ProcessorStripe, ProcessorSubscriptionID: "sub_conf_1"})
	if err != nil || reconciled == nil || reconciled.Status != protocol.StatusActive {
		t.Fatalf("reconcile %+v %v", reconciled, err)
	}

	// 6. Scheduled cancellation + immediate expiry.
	if err := eng.CancelAtPeriodEnd(ctx, ref); err != nil {
		t.Fatal(err)
	}
	snap, _ = eng.Snapshot(ctx, ref)
	if snap.Status != protocol.StatusCanceled || !snap.CancelAtPeriodEnd || cancelCalls != 1 {
		t.Fatalf("cancel %+v calls=%d", snap, cancelCalls)
	}
	if err := eng.ExpireNow(ctx, ref); err != nil {
		t.Fatal(err)
	}
	snap, _ = eng.Snapshot(ctx, ref)
	if snap.Status != protocol.StatusExpired || snap.CancelAtPeriodEnd || deleteCalls != 1 {
		t.Fatalf("expire %+v deletes=%d", snap, deleteCalls)
	}

	rejectBadSignature(t, protocol.ProcessorStripe)
}

// TestConformanceRealAdyenAdapter drives the production Adyen adapter through the full SPEC.md lifecycle.
func TestConformanceRealAdyenAdapter(t *testing.T) {
	fx := testdata.Load(t)
	keys, err := hmac.DeriveKeys(fx.PairingRoot.ConfiguredHex)
	if err != nil {
		t.Fatal(err)
	}
	box, err := envelope.New(fx.PairingRoot.ConfiguredHex)
	if err != nil {
		t.Fatal(err)
	}
	clock := time.Unix(1767225605, 0).UTC()
	paymentResultCode := "Refused"
	paymentRefusalCode := "12"
	paymentPSP := "pay_conf_refused"
	sessionCalls := 0

	mux := http.NewServeMux()
	mux.HandleFunc("/checkout/"+adyenadapter.APIVersion+"/sessions", func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		assertNoConsumerIdentity(t, string(raw))
		var payload map[string]any
		_ = json.Unmarshal(raw, &payload)
		sessionCalls++
		if ref, _ := payload["reference"].(string); strings.HasPrefix(ref, protocol.PaymentUpdatePrefix) {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":          "CS_PM_1",
				"sessionData": "session_data_pm_1",
			})
			return
		}
		if payload["mode"] != "hosted" {
			t.Errorf("hosted mode required for initial checkout")
		}
		if shopper, _ := payload["shopperReference"].(string); !strings.HasPrefix(shopper, protocol.ShopperPrefix) {
			t.Errorf("shopperReference must use bridge-only sbr_ prefix, got %q", shopper)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":        "CS_CONF_1",
			"url":       "https://checkoutshopper-test.adyen.com/checkoutshopper/hosted/CS_CONF_1",
			"expiresAt": clock.Add(protocol.CheckoutSessionTTL).Format(time.RFC3339),
		})
	})
	mux.HandleFunc("/checkout/"+adyenadapter.APIVersion+"/payments", func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		assertNoConsumerIdentity(t, string(raw))
		resp := map[string]any{"resultCode": paymentResultCode, "pspReference": paymentPSP}
		if paymentRefusalCode != "" {
			resp["refusalReasonCode"] = paymentRefusalCode
		}
		_ = json.NewEncoder(w).Encode(resp)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	ad := adyenadapter.New("api", adyenHMACHex, "test", "")
	ad.BaseURL = srv.URL
	ad.Client = srv.Client()
	mem := store.NewMemory(func() time.Time { return clock })
	cfg := config.Config{
		PublicURL:          "https://billing.example.com",
		DefaultProcessor:   protocol.ProcessorAdyen,
		RenewalRetryDelays: []time.Duration{24 * time.Hour, 72 * time.Hour, 120 * time.Hour},
		Catalog: config.Catalog{DefaultProcessor: protocol.ProcessorAdyen, Plans: map[string]config.Plan{
			"plan_500gb": {Processor: protocol.ProcessorAdyen, Currency: "USD", AmountMinor: 500, Interval: "month", Adyen: config.AdyenPlan{MerchantAccount: "ExampleMerchant", CountryCode: "CH"}},
		}},
	}
	eng := &engine.Engine{
		Store:    mem,
		Config:   cfg,
		Keys:     keys,
		Adapters: map[string]adapters.ProcessorAdapter{protocol.ProcessorAdyen: ad},
		Box:      box,
		Clock:    func() time.Time { return clock },
	}
	ctx := context.Background()

	// 1. Checkout + exact retry idempotency.
	res, err := eng.StartCheckout(ctx, fx.StartToken.Token)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(res.RedirectURL, "app.example.com") || res.RedirectURL == "" {
		t.Fatalf("redirect %s", res.RedirectURL)
	}
	resRetry, err := eng.StartCheckout(ctx, fx.StartToken.Token)
	if err != nil || !resRetry.Resumed || resRetry.RedirectURL != res.RedirectURL {
		t.Fatalf("checkout retry = (%+v, %v)", resRetry, err)
	}

	// 2. Initial AUTHORISATION activation + duplicate webhook idempotency.
	item := map[string]any{
		"pspReference":        "psp_conf_1",
		"originalReference":   "",
		"merchantAccountCode": "ExampleMerchant",
		"merchantReference":   "subchk_7f3a9c2e",
		"amount":              map[string]any{"value": 500, "currency": "USD"},
		"eventCode":           "AUTHORISATION",
		"success":             "true",
		"eventDate":           "2026-01-01T00:00:05Z",
	}
	item["additionalData"] = map[string]any{
		"hmacSignature":                      signAdyenConformance(t, item),
		"recurring.recurringDetailReference": "tok_conf_1",
		"metadata.checkout_id":               "subchk_7f3a9c2e",
	}
	note, _ := json.Marshal(map[string]any{"notificationItems": []map[string]any{{"NotificationRequestItem": item}}})
	if err := eng.IngestAndProcess(ctx, protocol.ProcessorAdyen, nil, note); err != nil {
		t.Fatal(err)
	}
	if err := eng.IngestAndProcess(ctx, protocol.ProcessorAdyen, nil, note); err != nil {
		t.Fatal(err)
	}
	ref := checkoutRef(t, mem)
	snap, err := eng.Snapshot(ctx, ref)
	if err != nil || snap.Status != protocol.StatusActive || snap.StateVersion != 1 {
		t.Fatalf("activate %+v %v", snap, err)
	}

	// 3. Scheduled renewal refusal -> past_due, then recovery -> active.
	clock = protocol.AddCalendarMonths(clock, 1)
	sched := &scheduler.Scheduler{Store: mem, Engine: eng, Adyen: ad, Box: box, Config: cfg, Clock: func() time.Time { return clock }}
	eng.Clock = func() time.Time { return clock }
	if err := sched.RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	snap, _ = eng.Snapshot(ctx, ref)
	if snap.Status != protocol.StatusPastDue || snap.StateVersion != 2 {
		t.Fatalf("past_due %+v", snap)
	}

	paymentResultCode = "Authorised"
	paymentRefusalCode = ""
	paymentPSP = "pay_conf_ok"
	clock = clock.Add(24 * time.Hour)
	if err := sched.RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	snap, _ = eng.Snapshot(ctx, ref)
	if snap.Status != protocol.StatusActive || snap.StateVersion != 3 {
		t.Fatalf("recover %+v", snap)
	}

	// 4. Payment-method replacement session uses bridge-only shopper ref and zero value.
	var shopperRef string
	_ = mem.Apply(ctx, func(tx store.Tx) error {
		sub, err := tx.GetSubscription(ref)
		if err != nil {
			return err
		}
		if sub.ProcessorShopperReference != nil {
			shopperRef = *sub.ProcessorShopperReference
		}
		return nil
	})
	pmSession, err := ad.CreatePaymentUpdateSession(ctx, adapters.PaymentUpdateRequest{
		CheckoutID:      "subchk_7f3a9c2e",
		MerchantAccount: "ExampleMerchant",
		CountryCode:     "CH",
		Currency:        "USD",
		AmountMinor:     0,
		ReturnURL:       "https://app.example.com/billing",
		ShopperRef:      shopperRef,
		IdempotencyKey:  protocol.PaymentUpdatePrefix + "conf_1",
	})
	if err != nil || pmSession.ID != "CS_PM_1" || pmSession.SessionData == "" {
		t.Fatalf("payment update session = (%+v, %v)", pmSession, err)
	}

	// 5. Scheduled cancellation + expiry.
	if err := eng.CancelAtPeriodEnd(ctx, ref); err != nil {
		t.Fatal(err)
	}
	snap, _ = eng.Snapshot(ctx, ref)
	if snap.Status != protocol.StatusCanceled || !snap.CancelAtPeriodEnd {
		t.Fatalf("cancel %+v", snap)
	}
	if err := eng.ExpireNow(ctx, ref); err != nil {
		t.Fatal(err)
	}
	snap, _ = eng.Snapshot(ctx, ref)
	if snap.Status != protocol.StatusExpired || snap.CancelAtPeriodEnd {
		t.Fatalf("expire %+v", snap)
	}

	rejectBadSignature(t, protocol.ProcessorAdyen)
}

// checkoutRef returns the activated subscription_ref for the fixture checkout.
func checkoutRef(t *testing.T, mem *store.Memory) string {
	t.Helper()
	var ref string
	_ = mem.Apply(context.Background(), func(tx store.Tx) error {
		c, err := tx.GetCheckout("subchk_7f3a9c2e")
		if err != nil {
			return err
		}
		if c.SubscriptionRef == nil {
			t.Fatal("missing subscription")
		}
		ref = *c.SubscriptionRef
		return nil
	})
	return ref
}

// signAdyenConformance computes the notification HMAC for a fixture item.
func signAdyenConformance(t *testing.T, item map[string]any) string {
	t.Helper()
	key, err := hex.DecodeString(adyenHMACHex)
	if err != nil {
		t.Fatal(err)
	}
	amount, _ := item["amount"].(map[string]any)
	payload := stringifyAny(item["pspReference"]) + ":" + stringifyAny(item["originalReference"]) + ":" +
		stringifyAny(item["merchantAccountCode"]) + ":" + stringifyAny(item["merchantReference"]) + ":" +
		stringifyAny(amount["value"]) + ":" + stringifyAny(amount["currency"]) + ":" +
		stringifyAny(item["eventCode"]) + ":" + stringifyAny(item["success"])
	mac := cryptohmac.New(sha256.New, key)
	mac.Write([]byte(payload))
	return base64.StdEncoding.EncodeToString(mac.Sum(nil))
}

// stringifyAny renders Adyen JSON scalars for HMAC construction.
func stringifyAny(v any) string {
	switch t := v.(type) {
	case string:
		return t
	case int:
		return jsonNumber(t)
	default:
		return ""
	}
}

// jsonNumber formats an int for the Adyen HMAC payload.
func jsonNumber(n int) string {
	b, _ := json.Marshal(n)
	return string(b)
}
