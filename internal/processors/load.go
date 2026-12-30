package processors

import (
	"github.com/arkfile/SubscriptionBridge/internal/adapters"
	adyenadapter "github.com/arkfile/SubscriptionBridge/internal/adapters/adyen"
	"github.com/arkfile/SubscriptionBridge/internal/adapters/fake"
	stripeadapter "github.com/arkfile/SubscriptionBridge/internal/adapters/stripe"
	"github.com/arkfile/SubscriptionBridge/internal/config"
	"github.com/arkfile/SubscriptionBridge/internal/protocol"
)

// Load returns the processor adapters selected by trusted configuration.
func Load(cfg config.Config) map[string]adapters.ProcessorAdapter {
	ads := map[string]adapters.ProcessorAdapter{}
	if cfg.FakeProcessors {
		ads[protocol.ProcessorStripe] = fake.New(protocol.ProcessorStripe)
		ads[protocol.ProcessorAdyen] = fake.New(protocol.ProcessorAdyen)
		return ads
	}
	if cfg.StripeSecretKey != "" {
		ads[protocol.ProcessorStripe] = stripeadapter.New(cfg.StripeSecretKey, cfg.StripeWebhookSecret)
	}
	if cfg.AdyenAPIKey != "" {
		ads[protocol.ProcessorAdyen] = adyenadapter.New(cfg.AdyenAPIKey, cfg.AdyenHMACKey, cfg.AdyenEnvironment, cfg.AdyenLivePrefix)
	}
	return ads
}
