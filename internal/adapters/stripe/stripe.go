package stripe

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/arkfile/SubscriptionBridge/internal/adapters"
	"github.com/arkfile/SubscriptionBridge/internal/protocol"
)

// APIVersion is the pinned Stripe API version for every adapter request.
const APIVersion = "2026-12-16.endive"

type Adapter struct {
	SecretKey     string
	WebhookSecret string
	APIBase       string
	Client        *http.Client
}

// New constructs a Stripe adapter that refuses unexpected redirects.
func New(secret, webhookSecret string) *Adapter {
	return &Adapter{
		SecretKey:     secret,
		WebhookSecret: webhookSecret,
		APIBase:       "https://api.stripe.com",
		Client:        &http.Client{Timeout: 30 * time.Second, CheckRedirect: noRedirect},
	}
}

// noRedirect stops the HTTP client from following redirects.
func noRedirect(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

// Family returns stripe.
func (a *Adapter) Family() string { return protocol.ProcessorStripe }

// CreateCheckout creates a Stripe Checkout Session with a stable idempotency key.
func (a *Adapter) CreateCheckout(ctx context.Context, request adapters.CheckoutRequest) (adapters.CheckoutResult, error) {
	if request.ExpiresAt.IsZero() {
		return adapters.CheckoutResult{}, fmt.Errorf("stripe checkout expiry required")
	}
	form := url.Values{}
	form.Set("mode", "subscription")
	form.Set("success_url", request.ReturnURL)
	form.Set("cancel_url", request.ReturnURL)
	form.Set("line_items[0][price]", request.StripePriceID)
	form.Set("line_items[0][quantity]", "1")
	form.Set("metadata[checkout_id]", request.CheckoutID)
	form.Set("subscription_data[metadata][checkout_id]", request.CheckoutID)
	form.Set("expires_at", strconv.FormatInt(request.ExpiresAt.Unix(), 10))
	var out struct {
		ID        string `json:"id"`
		URL       string `json:"url"`
		ExpiresAt int64  `json:"expires_at"`
	}
	if err := a.postForm(ctx, "/v1/checkout/sessions", request.IdempotencyKey, form, &out); err != nil {
		return adapters.CheckoutResult{Uncertain: adapters.IsTimeout(err)}, err
	}
	if out.URL == "" || out.ID == "" {
		return adapters.CheckoutResult{}, fmt.Errorf("stripe checkout session incomplete")
	}
	expires := request.ExpiresAt
	if out.ExpiresAt > 0 {
		expires = time.Unix(out.ExpiresAt, 0).UTC().Truncate(time.Second)
	}
	return adapters.CheckoutResult{RedirectURL: out.URL, ProcessorCheckoutID: out.ID, ExpiresAt: expires}, nil
}

// CreatePortalSession creates a Stripe Billing Portal session.
func (a *Adapter) CreatePortalSession(ctx context.Context, processorCustomerID, returnURL string) (string, error) {
	var out struct {
		URL string `json:"url"`
	}
	form := url.Values{}
	form.Set("customer", processorCustomerID)
	form.Set("return_url", returnURL)
	err := a.postForm(ctx, "/v1/billing_portal/sessions", "", form, &out)
	if err != nil {
		return "", err
	}
	if out.URL == "" {
		return "", fmt.Errorf("stripe portal session incomplete")
	}
	return out.URL, nil
}

// CreatePaymentUpdateSession is Stripe Billing Portal's responsibility; Drop-in is Adyen-only.
func (a *Adapter) CreatePaymentUpdateSession(context.Context, adapters.PaymentUpdateRequest) (adapters.PaymentUpdateSession, error) {
	return adapters.PaymentUpdateSession{}, adapters.ErrProviderManaged
}

// ParseWebhook verifies the Stripe signature and normalizes event kinds.
func (a *Adapter) ParseWebhook(_ context.Context, headers http.Header, body []byte) ([]adapters.NormalizedEvent, error) {
	if strings.TrimSpace(a.WebhookSecret) == "" {
		return nil, protocol.ErrInvalidSignature
	}
	if err := verifyStripeSignature(headers.Get("Stripe-Signature"), body, a.WebhookSecret, time.Now()); err != nil {
		return nil, err
	}
	var evt struct {
		ID      string          `json:"id"`
		Type    string          `json:"type"`
		Created int64           `json:"created"`
		Data    json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(body, &evt); err != nil {
		return nil, protocol.ErrInvalidJSON
	}
	sum := sha256.Sum256(body)
	occurred := time.Now().UTC().Truncate(time.Second)
	if evt.Created > 0 {
		occurred = time.Unix(evt.Created, 0).UTC().Truncate(time.Second)
	}
	fields := map[string]any{
		"authoritative_refresh_required": true,
		"provider_occurred_at":           occurred.Format(time.RFC3339),
	}
	kind := adapters.KindStripeSubscriptionChanged
	var data struct {
		Object map[string]any `json:"object"`
	}
	_ = json.Unmarshal(evt.Data, &data)
	obj := data.Object
	if obj == nil {
		obj = map[string]any{}
	}
	switch evt.Type {
	case "checkout.session.completed":
		kind = adapters.KindStripeCheckoutChanged
		if v, _ := obj["client_reference_id"].(string); v != "" {
			return nil, protocol.ErrIdentityField
		}
		if id := metadataCheckoutID(obj); id != "" {
			fields["checkout_id"] = id
		}
		if v := stringID(obj["customer"]); v != "" {
			fields["processor_customer_id"] = v
		}
		if v := stringID(obj["subscription"]); v != "" {
			fields["processor_subscription_id"] = v
		}
	case "customer.subscription.created", "customer.subscription.updated", "customer.subscription.deleted":
		if v, _ := obj["id"].(string); v != "" && strings.HasPrefix(v, "sub_") {
			fields["processor_subscription_id"] = v
		}
		if price := subscriptionPriceID(obj); price != "" {
			fields["provider_price_id"] = price
		}
	case "invoice.paid", "invoice.payment_failed":
		if v := invoiceSubscriptionID(obj); v != "" {
			fields["processor_subscription_id"] = v
		}
	default:
		return nil, nil
	}
	if err := adapters.ValidateNormalizedFields(kind, fields); err != nil {
		return nil, err
	}
	return []adapters.NormalizedEvent{{
		ProcessorFamily:   protocol.ProcessorStripe,
		ProcessorEventID:  evt.ID,
		ProviderEventType: evt.Type,
		NormalizedKind:    kind,
		PayloadHash:       sum,
		OccurredAt:        occurred,
		Fields:            fields,
	}}, nil
}

// nested walks a JSON object along keys.
func nested(obj map[string]any, keys ...string) (any, bool) {
	cur := any(obj)
	for _, k := range keys {
		m, ok := cur.(map[string]any)
		if !ok {
			return nil, false
		}
		cur, ok = m[k]
		if !ok {
			return nil, false
		}
	}
	return cur, true
}

// metadataCheckoutID reads the opaque checkout_id from object metadata.
func metadataCheckoutID(obj map[string]any) string {
	md, ok := obj["metadata"].(map[string]any)
	if !ok {
		return ""
	}
	id, _ := md["checkout_id"].(string)
	if protocol.ValidateCheckoutID(id) != nil {
		return ""
	}
	return id
}

// stringID accepts a Stripe expandable ID as a string or nested object.
func stringID(v any) string {
	switch t := v.(type) {
	case string:
		return t
	case map[string]any:
		id, _ := t["id"].(string)
		return id
	default:
		return ""
	}
}

// invoiceSubscriptionID reads Basil parent.subscription_details.subscription or legacy invoice.subscription.
func invoiceSubscriptionID(obj map[string]any) string {
	if v := stringID(obj["subscription"]); v != "" {
		return v
	}
	if parent, ok := obj["parent"].(map[string]any); ok {
		if details, ok := parent["subscription_details"].(map[string]any); ok {
			return stringID(details["subscription"])
		}
	}
	return ""
}

// subscriptionPriceID reads the first subscription item price ID.
func subscriptionPriceID(obj map[string]any) string {
	items, ok := nested(obj, "items", "data")
	if !ok {
		return ""
	}
	arr, ok := items.([]any)
	if !ok || len(arr) == 0 {
		return ""
	}
	m, ok := arr[0].(map[string]any)
	if !ok {
		return ""
	}
	if price, ok := m["price"].(map[string]any); ok {
		id, _ := price["id"].(string)
		return id
	}
	return ""
}

// GetSubscription retrieves authoritative Stripe subscription state.
func (a *Adapter) GetSubscription(ctx context.Context, subscription adapters.ProcessorSubscription) (*adapters.SubscriptionState, error) {
	var raw map[string]any
	if err := a.get(ctx, "/v1/subscriptions/"+url.PathEscape(subscription.ProcessorSubscriptionID), &raw); err != nil {
		return nil, err
	}
	return mapStripeSub(raw)
}

// mapStripeSub maps a Stripe subscription object onto adapter state.
func mapStripeSub(raw map[string]any) (*adapters.SubscriptionState, error) {
	st := &adapters.SubscriptionState{}
	st.ProcessorSubID, _ = raw["id"].(string)
	st.ProcessorCustomerID = stringID(raw["customer"])
	st.CheckoutID = metadataCheckoutID(raw)
	status, _ := raw["status"].(string)
	switch status {
	case "trialing":
		st.Status = protocol.StatusTrialing
	case "active":
		st.Status = protocol.StatusActive
	case "past_due", "unpaid", "paused":
		st.Status = protocol.StatusPastDue
	case "canceled", "incomplete_expired":
		st.Status = protocol.StatusExpired
		st.Deleted = true
	case "incomplete":
		return st, nil
	default:
		st.Status = protocol.StatusPastDue
	}
	if v, ok := raw["cancel_at_period_end"].(bool); ok && v && (st.Status == protocol.StatusActive || st.Status == protocol.StatusTrialing) {
		st.Status = protocol.StatusCanceled
		st.CancelAtPeriodEnd = true
	}
	start, end, ok := stripePeriod(raw)
	if ok {
		st.CurrentPeriodStart = start
		st.CurrentPeriodEnd = end
	}
	st.PlanPriceID = subscriptionPriceID(raw)
	if (st.Status == protocol.StatusActive || st.Status == protocol.StatusTrialing || st.Status == protocol.StatusCanceled || st.Status == protocol.StatusPastDue) &&
		(st.CurrentPeriodStart.IsZero() || st.CurrentPeriodEnd.IsZero() || !st.CurrentPeriodEnd.After(st.CurrentPeriodStart)) {
		return nil, fmt.Errorf("stripe subscription period missing")
	}
	return st, nil
}

// stripePeriod reads Basil item periods, falling back to legacy subscription-level fields.
func stripePeriod(raw map[string]any) (time.Time, time.Time, bool) {
	if items, ok := nested(raw, "items", "data"); ok {
		if arr, ok := items.([]any); ok && len(arr) > 0 {
			if m, ok := arr[0].(map[string]any); ok {
				start, startOK := asInt64(m["current_period_start"])
				end, endOK := asInt64(m["current_period_end"])
				if startOK && endOK {
					return time.Unix(start, 0).UTC().Truncate(time.Second), time.Unix(end, 0).UTC().Truncate(time.Second), true
				}
			}
		}
	}
	start, startOK := asInt64(raw["current_period_start"])
	end, endOK := asInt64(raw["current_period_end"])
	if startOK && endOK {
		return time.Unix(start, 0).UTC().Truncate(time.Second), time.Unix(end, 0).UTC().Truncate(time.Second), true
	}
	return time.Time{}, time.Time{}, false
}

// asInt64 converts JSON numbers to int64.
func asInt64(v any) (int64, bool) {
	switch t := v.(type) {
	case float64:
		return int64(t), true
	case json.Number:
		n, err := t.Int64()
		return n, err == nil
	case int64:
		return t, true
	case int:
		return int64(t), true
	default:
		return 0, false
	}
}

// CancelSubscription cancels a Stripe subscription, optionally at period end.
func (a *Adapter) CancelSubscription(ctx context.Context, subscription adapters.ProcessorSubscription, atPeriodEnd bool) error {
	path := "/v1/subscriptions/" + url.PathEscape(subscription.ProcessorSubscriptionID)
	if atPeriodEnd {
		form := url.Values{}
		form.Set("cancel_at_period_end", "true")
		return a.postForm(ctx, path, "", form, nil)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, a.APIBase+path, nil)
	if err != nil {
		return err
	}
	a.auth(req)
	return a.doJSON(req, nil)
}

// ChargeRenewal is unused for Stripe; Stripe owns the recurring schedule.
func (a *Adapter) ChargeRenewal(context.Context, adapters.RenewalRequest) (adapters.RenewalResult, error) {
	return adapters.RenewalResult{}, adapters.ErrProviderManaged
}

// ResolveRenewalAttempt is unused for Stripe; Stripe owns the recurring schedule.
func (a *Adapter) ResolveRenewalAttempt(context.Context, adapters.RenewalAttempt) (adapters.RenewalResolution, error) {
	return adapters.RenewalResolution{}, adapters.ErrProviderManaged
}

// auth sets Stripe secret-key basic auth and the pinned API version.
func (a *Adapter) auth(req *http.Request) {
	req.SetBasicAuth(a.SecretKey, "")
	req.Header.Set("Stripe-Version", APIVersion)
}

// postForm POSTs application/x-www-form-urlencoded to Stripe.
func (a *Adapter) postForm(ctx context.Context, path, idemp string, fields url.Values, dest any) error {
	body := strings.NewReader(fields.Encode())
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.APIBase+path, body)
	if err != nil {
		return err
	}
	a.auth(req)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if idemp != "" {
		req.Header.Set("Idempotency-Key", idemp)
	}
	return a.doJSON(req, dest)
}

// get GETs a Stripe resource as JSON.
func (a *Adapter) get(ctx context.Context, path string, dest any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, a.APIBase+path, nil)
	if err != nil {
		return err
	}
	a.auth(req)
	return a.doJSON(req, dest)
}

// doJSON executes a Stripe request and decodes a bounded JSON body.
func (a *Adapter) doJSON(req *http.Request, dest any) error {
	resp, err := a.Client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, protocol.MaxProviderResponseBytes+1))
	if err != nil {
		return err
	}
	if int64(len(raw)) > protocol.MaxProviderResponseBytes {
		return fmt.Errorf("stripe response too large")
	}
	if resp.StatusCode >= 300 {
		return fmt.Errorf("stripe http %d", resp.StatusCode)
	}
	if dest == nil {
		return nil
	}
	return json.Unmarshal(raw, dest)
}

// verifyStripeSignature checks Stripe-Signature t and v1 against the webhook secret.
func verifyStripeSignature(header string, body []byte, secret string, now time.Time) error {
	if header == "" || secret == "" {
		return protocol.ErrInvalidSignature
	}
	var ts string
	var v1 []string
	for _, part := range strings.Split(header, ",") {
		kv := strings.SplitN(strings.TrimSpace(part), "=", 2)
		if len(kv) != 2 {
			continue
		}
		switch kv[0] {
		case "t":
			ts = kv[1]
		case "v1":
			v1 = append(v1, kv[1])
		}
	}
	if ts == "" || len(v1) == 0 {
		return protocol.ErrInvalidSignature
	}
	unix, err := strconv.ParseInt(ts, 10, 64)
	if err != nil {
		return protocol.ErrInvalidSignature
	}
	if err := protocol.ValidateReplayWindow(unix, now); err != nil {
		return err
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(ts))
	mac.Write([]byte("."))
	mac.Write(body)
	expected := hex.EncodeToString(mac.Sum(nil))
	ok := false
	for _, got := range v1 {
		if hmac.Equal([]byte(strings.ToLower(got)), []byte(expected)) {
			ok = true
			break
		}
	}
	if !ok {
		return protocol.ErrInvalidSignature
	}
	return nil
}

// SignWebhookForTest builds a Stripe-Signature header for fixture tests.
func SignWebhookForTest(secret string, body []byte, now time.Time) string {
	ts := strconv.FormatInt(now.Unix(), 10)
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(ts))
	mac.Write([]byte("."))
	mac.Write(body)
	return "t=" + ts + ",v1=" + hex.EncodeToString(mac.Sum(nil))
}
