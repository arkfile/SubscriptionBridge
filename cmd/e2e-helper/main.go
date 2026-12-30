package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"sync"
	"time"

	"github.com/arkfile/SubscriptionBridge/internal/hmac"
	"github.com/arkfile/SubscriptionBridge/internal/protocol"
)

// main is a local e2e helper for tokens, reconciliation, and a mock consumer.
func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: e2e-helper start-token|portal-token|reconcile-get|consumer")
		os.Exit(2)
	}
	switch os.Args[1] {
	case "start-token":
		mustPrint(startToken())
	case "portal-token":
		mustPrint(portalToken())
	case "reconcile-get":
		if err := reconcileGet(); err != nil {
			fmt.Fprintln(os.Stderr, err.Error())
			os.Exit(1)
		}
	case "consumer":
		if err := runConsumer(); err != nil {
			fmt.Fprintln(os.Stderr, err.Error())
			os.Exit(1)
		}
	default:
		fmt.Fprintln(os.Stderr, "unknown command")
		os.Exit(2)
	}
}

// mustPrint writes a helper result or exits.
func mustPrint(v string, err error) {
	if err != nil {
		fmt.Fprintln(os.Stderr, err.Error())
		os.Exit(1)
	}
	fmt.Println(v)
}

// keysFromEnv derives protocol keys from the configured pairing root.
func keysFromEnv() (hmac.Keys, error) {
	return hmac.DeriveKeys(os.Getenv("BRIDGE_CONSUMER_PAIRING_ROOT"))
}

// startToken mints a start token from environment claims.
func startToken() (string, error) {
	keys, err := keysFromEnv()
	if err != nil {
		return "", err
	}
	now := time.Now().UTC().Unix()
	payload := fmt.Sprintf(`{"checkout_id":%q,"plan_id":%q,"return_url":%q,"iat":%d,"exp":%d}`,
		os.Getenv("E2E_CHECKOUT_ID"),
		getenv("E2E_PLAN_ID", "plan_e2e_stripe"),
		getenv("E2E_RETURN_URL", "http://127.0.0.1/return"),
		now,
		now+600,
	)
	return hmac.SignStartPayload(keys.Token, []byte(payload))
}

// portalToken mints a portal token from environment claims.
func portalToken() (string, error) {
	keys, err := keysFromEnv()
	if err != nil {
		return "", err
	}
	now := time.Now().UTC().Unix()
	payload := fmt.Sprintf(`{"subscription_ref":%q,"return_url":%q,"iat":%d,"exp":%d}`,
		os.Getenv("E2E_SUBSCRIPTION_REF"),
		getenv("E2E_RETURN_URL", "http://127.0.0.1/return"),
		now,
		now+600,
	)
	return hmac.EncodeToken(keys.Token, []byte(payload))
}

// reconcileGet performs a signed snapshot GET and prints the response body.
func reconcileGet() error {
	keys, err := keysFromEnv()
	if err != nil {
		return err
	}
	base := os.Getenv("E2E_BRIDGE_URL")
	ref := os.Getenv("E2E_SUBSCRIPTION_REF")
	path := "/v1/subscriptions/" + ref
	header, err := hmac.ReconcileHeader(keys.Reconcile, time.Now().UTC().Unix(), path)
	if err != nil {
		return err
	}
	req, err := http.NewRequest(http.MethodGet, base+path, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", header)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("snapshot status %d", resp.StatusCode)
	}
	fmt.Print(string(body))
	return nil
}

type consumerState struct {
	mu        sync.Mutex
	failLeft  int
	callbacks []recordedCallback
}

type recordedCallback struct {
	Header string `json:"header"`
	Body   string `json:"body"`
	Valid  bool   `json:"valid"`
	Status int    `json:"status"`
}

// runConsumer serves a loopback mock consumer webhook.
func runConsumer() error {
	keys, err := keysFromEnv()
	if err != nil {
		return err
	}
	state := &consumerState{}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("ok"))
	})
	mux.HandleFunc("POST /fail-next", func(w http.ResponseWriter, r *http.Request) {
		n, _ := strconv.Atoi(r.URL.Query().Get("n"))
		state.mu.Lock()
		state.failLeft = n
		state.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("GET /callbacks", func(w http.ResponseWriter, _ *http.Request) {
		state.mu.Lock()
		defer state.mu.Unlock()
		_ = json.NewEncoder(w).Encode(state.callbacks)
	})
	mux.HandleFunc("POST /webhook", func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		if err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		header := r.Header.Get(protocol.HMACHeaderName)
		valid := hmac.VerifyCallbackHeader(keys.Callback, header, body, time.Now().UTC()) == nil
		status := http.StatusOK
		if !valid {
			status = http.StatusUnauthorized
		}
		state.mu.Lock()
		fail := valid && state.failLeft > 0
		if fail {
			state.failLeft--
			status = http.StatusInternalServerError
		}
		state.callbacks = append(state.callbacks, recordedCallback{Header: header, Body: string(body), Valid: valid, Status: status})
		state.mu.Unlock()
		if status != http.StatusOK {
			http.Error(w, http.StatusText(status), status)
			return
		}
		w.WriteHeader(http.StatusOK)
	})
	addr := getenv("E2E_CONSUMER_LISTEN", "127.0.0.1:18788")
	return http.ListenAndServe(addr, mux)
}

// getenv returns an environment value or fallback.
func getenv(k, d string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return d
}
