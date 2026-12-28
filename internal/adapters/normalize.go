package adapters

import (
	"fmt"

	"github.com/arkfile/SubscriptionBridge/internal/protocol"
)

// ValidateNormalizedFields fails closed when a stored or parsed event violates the v1 shape.
func ValidateNormalizedFields(kind string, fields map[string]any) error {
	if fields == nil {
		return fmt.Errorf("%w: missing normalized fields", protocol.ErrFailClosed)
	}
	switch kind {
	case KindStripeCheckoutChanged:
		return requireKeys(fields, "checkout_id", "processor_customer_id", "processor_subscription_id", "provider_occurred_at", "authoritative_refresh_required")
	case KindStripeSubscriptionChanged:
		if err := requireKeys(fields, "processor_subscription_id", "provider_occurred_at", "authoritative_refresh_required"); err != nil {
			return err
		}
		return rejectUnknown(fields, "processor_subscription_id", "provider_occurred_at", "authoritative_refresh_required", "provider_price_id")
	case KindAdyenInitialAuthorisation:
		return requireKeys(fields, "checkout_id", "processor_payment_id", "provider_status", "provider_occurred_at", "success")
	case KindAdyenRenewalAuthorisation:
		if err := requireKeys(fields, "attempt_reference", "processor_payment_id", "provider_status", "provider_occurred_at", "success"); err != nil {
			return err
		}
		return nil
	case KindAdyenContractChanged, KindAdyenOperationalAdjustment:
		return requireKeys(fields, "processor_payment_id", "provider_status", "provider_occurred_at")
	default:
		return fmt.Errorf("%w: unknown normalized kind", protocol.ErrFailClosed)
	}
}

// KindFromStored reconstructs the v1 normalized kind from persisted provider labels.
func KindFromStored(family, providerEventType string, fields map[string]any) string {
	switch family {
	case protocol.ProcessorStripe:
		if providerEventType == "checkout.session.completed" || providerEventType == KindStripeCheckoutChanged {
			return KindStripeCheckoutChanged
		}
		return KindStripeSubscriptionChanged
	case protocol.ProcessorAdyen:
		switch providerEventType {
		case "AUTHORISATION", KindAdyenInitialAuthorisation, KindAdyenRenewalAuthorisation:
			if _, ok := fields["attempt_reference"]; ok {
				return KindAdyenRenewalAuthorisation
			}
			return KindAdyenInitialAuthorisation
		case "CANCELLATION", "CANCEL_OR_REFUND", KindAdyenContractChanged:
			return KindAdyenContractChanged
		default:
			return KindAdyenOperationalAdjustment
		}
	default:
		return ""
	}
}

// requireKeys reports missing required normalized keys.
func requireKeys(fields map[string]any, keys ...string) error {
	for _, key := range keys {
		v, ok := fields[key]
		if !ok || v == nil || v == "" {
			return fmt.Errorf("%w: missing %s", protocol.ErrFailClosed, key)
		}
	}
	return nil
}

// rejectUnknown fails closed on keys outside the allowed set.
func rejectUnknown(fields map[string]any, allowed ...string) error {
	allow := map[string]struct{}{}
	for _, key := range allowed {
		allow[key] = struct{}{}
	}
	for key := range fields {
		if _, ok := allow[key]; !ok {
			return fmt.Errorf("%w: unexpected normalized field", protocol.ErrFailClosed)
		}
	}
	return nil
}
