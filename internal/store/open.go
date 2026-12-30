package store

import (
	"fmt"
	"os"
	"time"
)

// OpenFromEnv opens the production rqlite store from bridge environment variables.
func OpenFromEnv(now func() time.Time) (*RQLite, error) {
	rawURL := os.Getenv("BRIDGE_RQLITE_URL")
	user := os.Getenv("BRIDGE_RQLITE_USERNAME")
	pass := os.Getenv("BRIDGE_RQLITE_PASSWORD")
	if rawURL == "" || user == "" || pass == "" {
		return nil, fmt.Errorf("BRIDGE_RQLITE_URL, BRIDGE_RQLITE_USERNAME, and BRIDGE_RQLITE_PASSWORD are required")
	}
	return OpenRQLite(rawURL, user, pass, now)
}
