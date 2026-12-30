package store

import (
	"context"
	"errors"
	"time"
)

var (
	ErrNotFound        = errors.New("not found")
	ErrConflict        = errors.New("conflict")
	ErrNotOwned        = errors.New("not owned")
	ErrSchemaMismatch  = errors.New("schema version mismatch")
	ErrCheckoutBinding = errors.New("checkout binding conflict")
	ErrAssertFailed    = errors.New("write assertion failed")
)

const CurrentSchemaVersion = 1

// Store is the production persistence API. Reads are linearizable. Apply submits
// one atomic write request after the callback records asserted mutations.
type Store interface {
	Ping(ctx context.Context) error
	SchemaVersion(ctx context.Context) (int, error)
	Apply(ctx context.Context, fn func(Tx) error) error
	Now() time.Time
}

// Tx is a read handle plus a write batch. Reads execute immediately. Writes are
// applied together when Apply returns successfully.
type Tx interface {
	Now() time.Time

	InsertCheckout(c Checkout) error
	GetCheckout(id string) (Checkout, error)
	UpdateCheckout(c Checkout) error
	ExpireDueCheckouts(now time.Time) (int, error)
	ExpectCheckoutStatus(id, status string) error

	InsertSubscription(s Subscription) error
	GetSubscription(ref string) (Subscription, error)
	GetSubscriptionByCheckout(checkoutID string) (Subscription, error)
	GetSubscriptionByProcessor(family, processorSubID string) (Subscription, error)
	GetSubscriptionByInitialPayment(family, paymentID string) (Subscription, error)
	GetSubscriptionByChargePayment(paymentID string) (Subscription, error)
	UpdateSubscription(s Subscription) error
	ExpectSubscriptionVersion(ref string, version int64) error

	InsertOutbound(e OutboundEvent) error
	GetOutbound(eventID string) (OutboundEvent, error)
	ListOutbound(state string, limit int) ([]OutboundEvent, error)
	ClaimDueOutbound(now time.Time, lease time.Duration) (OutboundEvent, error)
	ExpectOutboundFence(eventID, claimToken string, fence int64) error
	CompleteOutbound(eventID, claimToken string, fence int64, now time.Time) error
	RetryOutbound(eventID, claimToken string, fence int64, next time.Time, errClass string) error
	DeadLetterOutbound(eventID, claimToken string, fence int64, now time.Time, errClass string) error
	AbandonOutbound(eventID, reason, actor string, now time.Time) error
	RequeueOutbound(eventID, reason, actor string, now time.Time) error

	InsertProcessorEvent(e ProcessorEvent) (inserted bool, err error)
	GetProcessorEvent(family, id string) (ProcessorEvent, error)
	ClaimProcessorEvent(family, id string, processingKey string, now time.Time, lease time.Duration) (ProcessorEvent, ProcessingLease, error)
	FinishProcessorEvent(family, id, claimToken string, fence int64, state string, subRef *string, now time.Time) error
	ReleaseProcessorLease(key, claimToken string, fence int64) error
	GetProcessingLease(key string) (ProcessingLease, error)
	ListDueProcessorEvents(now time.Time, limit int) ([]ProcessorEvent, error)
	ExpectProcessorFence(family, id, claimToken string, fence int64) error

	InsertAction(a ScheduledAction) error
	GetAction(id string) (ScheduledAction, error)
	GetActionByKey(key string) (ScheduledAction, error)
	ClaimAction(actionID string, now time.Time, lease time.Duration) (ScheduledAction, error)
	ClaimDueAction(now time.Time, lease time.Duration, status string, kinds ...string) (ScheduledAction, error)
	FinishAction(actionID, claimToken string, fence int64, status string, dueAt *time.Time, errClass *string) error
	ForceFinishAction(actionID, status string, dueAt *time.Time, errClass *string) error
	CancelActionsForSubscription(ref, exceptKey string) error
	ListActions(limit int) ([]ScheduledAction, error)
	ExpectActionFence(actionID, claimToken string, fence int64) error

	InsertAttempt(a ChargeAttempt) error
	GetAttempt(id string) (ChargeAttempt, error)
	GetAttemptByReference(ref string) (ChargeAttempt, error)
	GetAttemptsForAction(actionID string) ([]ChargeAttempt, error)
	ListAttempts(statuses []string, limit int) ([]ChargeAttempt, error)
	UpdateAttempt(a ChargeAttempt) error
	ExpectAttemptFence(attemptID, claimToken string, fence int64) error
	ClaimAttemptWithAction(actionID, attemptID, claimToken string, fence int64, now time.Time, lease time.Duration, resolutionDeadline time.Time) (ScheduledAction, ChargeAttempt, error)

	ListSubscriptions(limit int) ([]Subscription, error)
	LatestOutbound(subscriptionRef string) (OutboundEvent, error)
	InsertAudit(a Audit) error
}

// IsTerminalCheckout reports whether a checkout can no longer be resumed.
func IsTerminalCheckout(status string) bool {
	switch status {
	case "completed", "expired", "canceled":
		return true
	default:
		return false
	}
}
