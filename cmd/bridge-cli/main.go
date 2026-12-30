package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"strings"

	"github.com/arkfile/SubscriptionBridge/internal/adapters"
	"github.com/arkfile/SubscriptionBridge/internal/config"
	"github.com/arkfile/SubscriptionBridge/internal/engine"
	"github.com/arkfile/SubscriptionBridge/internal/envelope"
	"github.com/arkfile/SubscriptionBridge/internal/processors"
	"github.com/arkfile/SubscriptionBridge/internal/store"
)

var urlCredentialPattern = regexp.MustCompile(`([a-zA-Z][a-zA-Z0-9+.-]*://)[^/\s@]+@`)

// main is the operator CLI for schema, inspection, delivery, and attempt resolution.
func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	ctx := context.Background()
	switch os.Args[1] {
	case "check-config":
		if err := checkConfig(); err != nil {
			fail(err)
		}
		fmt.Println("ok")
	case "migrate":
		db := mustStore()
		defer db.Close()
		if err := store.ApplyMigrations(ctx, db); err != nil {
			fail(err)
		}
		fmt.Println("ok")
	case "health":
		db := mustStore()
		defer db.Close()
		if err := db.Ping(ctx); err != nil {
			fail(err)
		}
		if err := store.CheckSchema(ctx, db); err != nil {
			fail(err)
		}
		fmt.Println("ok")
	case "show-checkout":
		requireArgs(3)
		withTx(ctx, func(tx store.Tx) error {
			c, err := tx.GetCheckout(os.Args[2])
			if err != nil {
				return err
			}
			return printJSON(map[string]any{
				"checkout_id":      c.CheckoutID,
				"status":           c.Status,
				"plan_id":          c.PlanID,
				"subscription_ref": c.SubscriptionRef,
			})
		})
	case "show-subscription":
		requireArgs(3)
		withTx(ctx, func(tx store.Tx) error {
			s, err := tx.GetSubscription(os.Args[2])
			if err != nil {
				return err
			}
			return printJSON(map[string]any{
				"subscription_ref":             s.SubscriptionRef,
				"status":                       s.Status,
				"state_version":                s.StateVersion,
				"plan_id":                      s.PlanID,
				"processor_family":             s.ProcessorFamily,
				"processor_customer_id":        s.ProcessorCustomerID,
				"processor_subscription_id":    s.ProcessorSubscriptionID,
				"processor_initial_payment_id": s.ProcessorInitialPaymentID,
				"automatic_charging_blocked":   s.AutomaticChargingBlocked,
			})
		})
	case "list-events":
		state := ""
		if len(os.Args) > 2 && os.Args[2] != "--reason" {
			state = os.Args[2]
		}
		withTx(ctx, func(tx store.Tx) error {
			ev, err := tx.ListOutbound(state, 100)
			if err != nil {
				return err
			}
			ids := make([]string, 0, len(ev))
			for _, e := range ev {
				ids = append(ids, e.EventID+":"+e.DeliveryState)
			}
			return printJSON(ids)
		})
	case "requeue-event":
		requireArgs(3)
		reason := flagValue("--reason", "operator")
		withTx(ctx, func(tx store.Tx) error {
			return tx.RequeueOutbound(os.Args[2], reason, "cli", tx.Now())
		})
	case "abandon-event":
		requireArgs(3)
		reason := flagValue("--reason", "operator")
		withTx(ctx, func(tx store.Tx) error {
			return tx.AbandonOutbound(os.Args[2], reason, "cli", tx.Now())
		})
	case "scheduler-status":
		withTx(ctx, func(tx store.Tx) error {
			actions, err := tx.ListActions(200)
			if err != nil {
				return err
			}
			attempts, err := tx.ListAttempts([]string{"uncertain", "manual_review", "running", "prepared"}, 200)
			if err != nil {
				return err
			}
			return printJSON(map[string]any{
				"actions":  summarizeActions(actions),
				"attempts": summarizeAttempts(attempts),
			})
		})
	case "reconcile":
		eng, cleanup := mustEngine(ctx)
		defer cleanup()
		rows, err := reconcileSubscriptions(ctx, eng.Store, eng.Adapters, 200)
		if err != nil {
			fail(err)
		}
		if err := printJSON(rows); err != nil {
			fail(err)
		}
	case "resolve-attempt":
		requireArgs(3)
		eng, cleanup := mustEngine(ctx)
		defer cleanup()
		if err := eng.ResolveAttempt(ctx, os.Args[2], flagValue("--outcome", ""), flagValue("--reason", "operator"), "cli", flagValue("--payment-id", "")); err != nil {
			fail(err)
		}
		fmt.Println("ok")
	default:
		usage()
		os.Exit(2)
	}
}

// reconcileSubscriptions loads local subscriptions in a short DB transaction and
// queries providers strictly outside any open database transaction.
func reconcileSubscriptions(
	ctx context.Context,
	st store.Store,
	ads map[string]adapters.ProcessorAdapter,
	limit int,
) ([]map[string]any, error) {
	var subs []store.Subscription
	if err := st.Apply(ctx, func(tx store.Tx) error {
		var err error
		subs, err = tx.ListSubscriptions(limit)
		return err
	}); err != nil {
		return nil, err
	}
	rows := make([]map[string]any, 0, len(subs))
	for _, sub := range subs {
		row := map[string]any{
			"subscription_ref": sub.SubscriptionRef,
			"local_status":     sub.Status,
			"state_version":    sub.StateVersion,
		}
		if ad, ok := ads[sub.ProcessorFamily]; ok && ad != nil && sub.ProcessorSubscriptionID != nil {
			st, err := ad.GetSubscription(ctx, adapters.ProcessorSubscription{
				Family:                  sub.ProcessorFamily,
				ProcessorSubscriptionID: *sub.ProcessorSubscriptionID,
			})
			if err != nil {
				row["provider_error"] = sanitizeError(err)
			} else if st != nil {
				row["provider_status"] = st.Status
			}
		}
		rows = append(rows, row)
	}
	return rows, nil
}

// usage prints supported CLI commands.
func usage() {
	fmt.Fprintln(os.Stderr, `bridge-cli check-config|migrate|health|show-checkout|show-subscription|list-events|requeue-event|abandon-event|scheduler-status|reconcile|resolve-attempt`)
}

// checkConfig loads and validates environment plus the plan catalog.
func checkConfig() error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	return cfg.LoadCatalog()
}

// mustStore opens the production rqlite store from the environment.
func mustStore() *store.RQLite {
	db, err := store.OpenFromEnv(nil)
	if err != nil {
		fail(err)
	}
	return db
}

// mustEngine loads config and adapters for operator commands that need provider access.
func mustEngine(ctx context.Context) (*engine.Engine, func()) {
	cfg, err := config.Load()
	if err != nil {
		fail(err)
	}
	if err := cfg.LoadCatalog(); err != nil {
		fail(err)
	}
	db := mustStore()
	ads := processors.Load(cfg)
	var box *envelope.Box
	if cfg.AdyenDataEncryptionKey != "" {
		box, err = envelope.New(cfg.AdyenDataEncryptionKey)
		if err != nil {
			db.Close()
			fail(err)
		}
	}
	return &engine.Engine{Store: db, Config: cfg, Adapters: ads, Box: box}, func() { db.Close() }
}

// withTx runs fn in one rqlite write request and exits on error.
func withTx(ctx context.Context, fn func(store.Tx) error) {
	db := mustStore()
	defer db.Close()
	if err := db.Apply(ctx, fn); err != nil {
		fail(err)
	}
}

// printJSON writes indented JSON to stdout.
func printJSON(v any) error {
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

// requireArgs exits if the CLI was invoked with too few arguments.
func requireArgs(n int) {
	if len(os.Args) < n {
		usage()
		os.Exit(2)
	}
}

// flagValue returns the value following name, or fallback.
func flagValue(name, fallback string) string {
	for i, a := range os.Args {
		if a == name && i+1 < len(os.Args) {
			return os.Args[i+1]
		}
	}
	return fallback
}

// summarizeActions returns bounded operator fields for scheduled actions.
func summarizeActions(in []store.ScheduledAction) []map[string]any {
	out := make([]map[string]any, 0, len(in))
	for _, a := range in {
		out = append(out, map[string]any{
			"action_id":        a.ActionID,
			"subscription_ref": a.SubscriptionRef,
			"action_type":      a.ActionType,
			"status":           a.Status,
			"due_at":           a.DueAt,
			"fencing_token":    a.FencingToken,
		})
	}
	return out
}

// summarizeAttempts returns bounded operator fields for charge attempts.
func summarizeAttempts(in []store.ChargeAttempt) []map[string]any {
	out := make([]map[string]any, 0, len(in))
	for _, a := range in {
		out = append(out, map[string]any{
			"attempt_id":       a.AttemptID,
			"subscription_ref": a.SubscriptionRef,
			"status":           a.Status,
			"attempt_number":   a.AttemptNumber,
		})
	}
	return out
}

// sanitizeError returns a concise single-line message with URL credentials redacted.
func sanitizeError(err error) string {
	if err == nil {
		return "unknown error"
	}
	msg := strings.TrimSpace(urlCredentialPattern.ReplaceAllString(err.Error(), "${1}[redacted]@"))
	msg = strings.ReplaceAll(msg, "\r", " ")
	msg = strings.ReplaceAll(msg, "\n", " ")
	if len(msg) > 240 {
		msg = msg[:240] + "..."
	}
	if msg == "" {
		return "unknown error"
	}
	return msg
}

// fail prints a sanitized non-secret error message and exits 1.
func fail(err error) {
	fmt.Fprintf(os.Stderr, "error: %s\n", sanitizeError(err))
	os.Exit(1)
}
