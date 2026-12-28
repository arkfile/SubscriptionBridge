package adyen_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/arkfile/SubscriptionBridge/internal/adapters"
	"github.com/arkfile/SubscriptionBridge/internal/adapters/adyen"
	"github.com/arkfile/SubscriptionBridge/internal/protocol"
)

// TestCreateCheckoutRequiresHostedURL fails closed when Adyen omits the hosted URL.
func TestCreateCheckoutRequiresHostedURL(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.URL.Path, "/"+adyen.APIVersion+"/") {
			t.Errorf("path %s", r.URL.Path)
		}
		raw, _ := io.ReadAll(r.Body)
		var payload map[string]any
		_ = json.Unmarshal(raw, &payload)
		if payload["mode"] != "hosted" {
			t.Errorf("mode %v", payload["mode"])
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"id": "CS_1"})
	}))
	defer srv.Close()
	ad := adyen.New("api", testHMACKeyHex, "test", "")
	ad.Client = srv.Client()
	ad.BaseURL = srv.URL
	_, err := ad.CreateCheckout(context.Background(), adapters.CheckoutRequest{
		CheckoutID:      "subchk_7f3a9c2e",
		ReturnURL:       "https://app.example.com/billing/return",
		IdempotencyKey:  "sb_checkout_subchk_7f3a9c2e",
		AmountMinor:     500,
		Currency:        "USD",
		MerchantAccount: "ExampleMerchant",
		CountryCode:     "CH",
		ShopperRef:      "sbr_7f3a9c2e",
		ExpiresAt:       time.Now().UTC().Add(protocol.CheckoutSessionTTL),
	})
	if err == nil {
		t.Fatal("expected missing hosted url failure")
	}
}

// TestCreateCheckoutReturnsHostedURL redirects only to the Adyen hosted page.
func TestCreateCheckoutReturnsHostedURL(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":        "CS_1",
			"url":       "https://checkoutshopper-test.adyen.com/checkoutshopper/hosted/CS_1",
			"expiresAt": time.Now().UTC().Add(time.Hour).Format(time.RFC3339),
		})
	}))
	defer srv.Close()
	ad := adyen.New("api", testHMACKeyHex, "test", "")
	ad.Client = srv.Client()
	ad.BaseURL = srv.URL
	res, err := ad.CreateCheckout(context.Background(), adapters.CheckoutRequest{
		CheckoutID:      "subchk_7f3a9c2e",
		ReturnURL:       "https://app.example.com/billing/return",
		IdempotencyKey:  "sb_checkout_subchk_7f3a9c2e",
		AmountMinor:     500,
		Currency:        "USD",
		MerchantAccount: "ExampleMerchant",
		CountryCode:     "CH",
		ShopperRef:      "sbr_7f3a9c2e",
		ExpiresAt:       time.Now().UTC().Add(protocol.CheckoutSessionTTL),
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.RedirectURL == "https://app.example.com/billing/return" || res.RedirectURL == "" {
		t.Fatalf("redirect %q", res.RedirectURL)
	}
}
