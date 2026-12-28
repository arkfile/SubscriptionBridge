package stripe_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/arkfile/SubscriptionBridge/internal/adapters"
	"github.com/arkfile/SubscriptionBridge/internal/adapters/stripe"
	"github.com/arkfile/SubscriptionBridge/internal/protocol"
)

// TestStripeWebhookMapping rejects invalid Stripe signatures before mapping events.
func TestStripeWebhookMapping(t *testing.T) {
	ad := stripe.New("sk_test", "whsec_test")
	body := []byte(`{"id":"evt_1","type":"customer.subscription.updated","data":{"object":{"id":"sub_1","customer":"cus_1","status":"active"}}}`)
	if _, err := ad.ParseWebhook(context.Background(), http.Header{"Stripe-Signature": []string{"t=1,v1=00"}}, body); err == nil {
		t.Fatal("expected signature failure")
	}
}

// TestStripeBasilAndLegacyInvoiceIDs maps both invoice subscription ID shapes.
func TestStripeBasilAndLegacyInvoiceIDs(t *testing.T) {
	ad := stripe.New("sk_test", "whsec_test")
	now := time.Now().UTC()
	legacy := []byte(`{"id":"evt_inv_legacy","type":"invoice.paid","created":1767225600,"data":{"object":{"id":"in_1","subscription":"sub_legacy"}}}`)
	basil := []byte(`{"id":"evt_inv_basil","type":"invoice.paid","created":1767225600,"data":{"object":{"id":"in_2","parent":{"type":"subscription_details","subscription_details":{"subscription":"sub_basil"}}}}}`)
	for _, body := range [][]byte{legacy, basil} {
		sig := stripe.SignWebhookForTest("whsec_test", body, now)
		events, err := ad.ParseWebhook(context.Background(), http.Header{"Stripe-Signature": []string{sig}}, body)
		if err != nil {
			t.Fatal(err)
		}
		if len(events) != 1 || events[0].Fields["processor_subscription_id"] == "" {
			t.Fatalf("missing subscription id: %+v", events)
		}
		if events[0].Fields["provider_occurred_at"] != "2026-01-01T00:00:00Z" && events[0].OccurredAt.IsZero() {
			t.Fatal("provider_occurred_at missing")
		}
	}
}

// TestStripeCheckoutRequiresMinimumExpiry sends expires_at at least 30 minutes ahead.
func TestStripeCheckoutRequiresMinimumExpiry(t *testing.T) {
	var gotExpiry int64
	var gotVersion string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotVersion = r.Header.Get("Stripe-Version")
		raw, _ := io.ReadAll(r.Body)
		vals, _ := url.ParseQuery(string(raw))
		gotExpiry, _ = json.Number(vals.Get("expires_at")).Int64()
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":         "cs_test_1",
			"url":        "https://checkout.stripe.com/c/pay/cs_test_1",
			"expires_at": gotExpiry,
		})
	}))
	defer srv.Close()
	ad := stripe.New("sk_test", "whsec_test")
	ad.APIBase = srv.URL
	ad.Client = srv.Client()
	expires := time.Now().UTC().Add(protocol.CheckoutSessionTTL).Truncate(time.Second)
	res, err := ad.CreateCheckout(context.Background(), adapters.CheckoutRequest{
		CheckoutID:     "subchk_7f3a9c2e",
		ReturnURL:      "https://app.example.com/billing/return",
		IdempotencyKey: "sb_checkout_subchk_7f3a9c2e",
		StripePriceID:  "price_x",
		ExpiresAt:      expires,
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.RedirectURL == "" {
		t.Fatal("missing checkout url")
	}
	if gotVersion != stripe.APIVersion {
		t.Fatalf("stripe version %q", gotVersion)
	}
	if time.Unix(gotExpiry, 0).Before(time.Now().Add(protocol.MinCheckoutSessionTTL - time.Minute)) {
		t.Fatalf("expires_at too soon: %d", gotExpiry)
	}
}

// TestStripeGetSubscriptionBasilPeriod reads item-level periods and checkout metadata.
func TestStripeGetSubscriptionBasilPeriod(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Stripe-Version") != stripe.APIVersion {
			t.Errorf("missing Stripe-Version")
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":       "sub_1",
			"customer": "cus_1",
			"status":   "active",
			"metadata": map[string]any{"checkout_id": "subchk_7f3a9c2e"},
			"items": map[string]any{"data": []any{map[string]any{
				"current_period_start": 1767225600,
				"current_period_end":   1769904000,
				"price":                map[string]any{"id": "price_x"},
			}}},
		})
	}))
	defer srv.Close()
	ad := stripe.New("sk_test", "whsec_test")
	ad.APIBase = srv.URL
	ad.Client = srv.Client()
	st, err := ad.GetSubscription(context.Background(), adapters.ProcessorSubscription{ProcessorSubscriptionID: "sub_1"})
	if err != nil {
		t.Fatal(err)
	}
	if st.CheckoutID != "subchk_7f3a9c2e" || st.CurrentPeriodStart.IsZero() || st.PlanPriceID != "price_x" {
		t.Fatalf("mapped %+v", st)
	}
}

// TestStripeGetSubscriptionLegacyPeriod still reads top-level period fields.
func TestStripeGetSubscriptionLegacyPeriod(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":                   "sub_1",
			"customer":             "cus_1",
			"status":               "active",
			"current_period_start": 1767225600,
			"current_period_end":   1769904000,
			"items":                map[string]any{"data": []any{map[string]any{"price": map[string]any{"id": "price_x"}}}},
		})
	}))
	defer srv.Close()
	ad := stripe.New("sk_test", "whsec_test")
	ad.APIBase = srv.URL
	ad.Client = srv.Client()
	st, err := ad.GetSubscription(context.Background(), adapters.ProcessorSubscription{ProcessorSubscriptionID: "sub_1"})
	if err != nil {
		t.Fatal(err)
	}
	if st.CurrentPeriodEnd.IsZero() {
		t.Fatal("legacy period missing")
	}
}

// TestStripeMissingPeriodFailsClosed rejects an active subscription without a usable period.
func TestStripeMissingPeriodFailsClosed(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"id":"sub_1","customer":"cus_1","status":"active"}`))
	}))
	defer srv.Close()
	ad := stripe.New("sk_test", "whsec_test")
	ad.APIBase = srv.URL
	ad.Client = srv.Client()
	if _, err := ad.GetSubscription(context.Background(), adapters.ProcessorSubscription{ProcessorSubscriptionID: "sub_1"}); err == nil {
		t.Fatal("expected missing period failure")
	}
}

// TestStripeFormEncodingEscapesReturnURL uses standard form encoding.
func TestStripeFormEncodingEscapesReturnURL(t *testing.T) {
	var body string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		body = string(raw)
		_, _ = w.Write([]byte(`{"id":"cs_1","url":"https://checkout.stripe.com/pay/cs_1","expires_at":1767229200}`))
	}))
	defer srv.Close()
	ad := stripe.New("sk_test", "whsec_test")
	ad.APIBase = srv.URL
	ad.Client = srv.Client()
	_, err := ad.CreateCheckout(context.Background(), adapters.CheckoutRequest{
		CheckoutID:     "subchk_7f3a9c2e",
		ReturnURL:      "https://app.example.com/billing/return?ok=1",
		IdempotencyKey: "k",
		StripePriceID:  "price_x",
		ExpiresAt:      time.Unix(1767229200, 0).UTC(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(body, "success_url=") || strings.Contains(body, "https://app.example.com/billing/return?ok=1") {
		t.Fatalf("return url was not form-encoded: %s", body)
	}
}
