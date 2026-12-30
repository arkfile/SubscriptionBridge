# Live processor checklist

Local fixture tests do not replace live Stripe or Adyen test-platform cycles. Run this checklist before enabling paid checkout.

Do not log pairing roots, derived keys, provider credentials, payment-method references, shopper references, rqlite passwords, or raw provider payloads.

Before live cycles, confirm `bridge-cli health` succeeds against the dedicated rqlite node and that the schema version matches.

## Stripe test mode

1. Pin the webhook endpoint to the same API version as the adapter (`Stripe-Version`).
2. Create a Checkout Session through `/v1/start` and confirm Stripe accepts `expires_at` at least 30 minutes ahead.
3. Complete a test card payment.
4. Confirm `checkout.session.completed` and `customer.subscription.*` activate exactly once.
5. Confirm a later `invoice.paid` renewal advances the period.
6. Confirm `invoice.payment_failed` enters `past_due` and recovery returns to `active`.
7. Cancel through Stripe Billing Portal and confirm `canceled`, then expiry at period end.
8. Replay a duplicate webhook and confirm `state_version` does not increase.

## Adyen test platform

1. Confirm `/v1/start` redirects to a hosted Adyen URL, not the consumer return URL.
2. Complete a test card payment that stores a payment method.
3. Confirm the `AUTHORISATION` webhook activates exactly once.
4. Let the scheduler charge one renewal with `ContAuth` / `Subscription`.
5. Force a refusal, confirm `past_due`, then recover.
6. Replace the payment method on `/v1/portal`.
7. Cancel at period end and confirm expiry at `current_period_end`.
8. Confirm an uncertain timeout does not create a second charge attempt.

## After live cycles

Record the Stripe and Adyen test references in the operator log. Do not claim production readiness until both processors complete this checklist.
