package store

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strconv"
	"time"

	"github.com/arkfile/SubscriptionBridge/internal/protocol"
)

// blobArg encodes a BLOB parameter as rqlite's JSON byte array.
func blobArg(b []byte) any {
	if b == nil {
		return nil
	}
	out := make([]int, len(b))
	for i, v := range b {
		out[i] = int(v)
	}
	return out
}

// scanString converts a gorqlite cell to string.
func scanString(v any) (string, error) {
	switch t := v.(type) {
	case nil:
		return "", nil
	case string:
		return t, nil
	case []byte:
		return string(t), nil
	default:
		return fmt.Sprintf("%v", t), nil
	}
}

// scanNullString converts a nullable gorqlite cell to *string.
func scanNullString(v any) (*string, error) {
	if v == nil {
		return nil, nil
	}
	s, err := scanString(v)
	if err != nil {
		return nil, err
	}
	return &s, nil
}

// scanInt64 converts a gorqlite numeric cell to int64 without float rounding.
func scanInt64(v any) (int64, error) {
	switch t := v.(type) {
	case nil:
		return 0, nil
	case int64:
		return t, nil
	case int:
		return int64(t), nil
	case json.Number:
		return t.Int64()
	case float64:
		const maxSafe = 1 << 53
		if t != float64(int64(t)) || t > maxSafe || t < -maxSafe {
			return 0, fmt.Errorf("non-integer or unsafe numeric value")
		}
		return int64(t), nil
	case string:
		return strconv.ParseInt(t, 10, 64)
	default:
		return 0, fmt.Errorf("unsupported integer type %T", v)
	}
}

// scanBool converts a SQLite integer boolean to bool.
func scanBool(v any) (bool, error) {
	n, err := scanInt64(v)
	if err != nil {
		return false, err
	}
	return n != 0, nil
}

// scanBytes converts a gorqlite BLOB cell to bytes.
func scanBytes(v any) ([]byte, error) {
	switch t := v.(type) {
	case nil:
		return nil, nil
	case []byte:
		out := make([]byte, len(t))
		copy(out, t)
		return out, nil
	case string:
		if decoded, err := base64.StdEncoding.DecodeString(t); err == nil {
			return decoded, nil
		}
		return []byte(t), nil
	case []any:
		out := make([]byte, len(t))
		for i, item := range t {
			n, err := scanInt64(item)
			if err != nil {
				return nil, err
			}
			out[i] = byte(n)
		}
		return out, nil
	default:
		return nil, fmt.Errorf("unsupported blob type %T", v)
	}
}

// scanTime parses a stored UTC timestamp.
func scanTime(v any) (time.Time, error) {
	s, err := scanString(v)
	if err != nil {
		return time.Time{}, err
	}
	if s == "" {
		return time.Time{}, nil
	}
	if t, err := protocol.ParseUTC(s); err == nil {
		return t, nil
	}
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return time.Time{}, err
	}
	return t.UTC(), nil
}

// scanNullTime parses a nullable stored timestamp.
func scanNullTime(v any) (*time.Time, error) {
	if v == nil {
		return nil, nil
	}
	s, err := scanString(v)
	if err != nil {
		return nil, err
	}
	if s == "" {
		return nil, nil
	}
	t, err := scanTime(v)
	if err != nil {
		return nil, err
	}
	return &t, nil
}

// formatTime stores a timestamp as UTC RFC3339 with Z.
func formatTime(t time.Time) string {
	return protocol.FormatUTC(t)
}

// formatNullTime stores a nullable timestamp.
func formatNullTime(t *time.Time) any {
	if t == nil {
		return nil
	}
	return formatTime(*t)
}

// boolInt stores a bool as a SQLite integer.
func boolInt(v bool) int {
	if v {
		return 1
	}
	return 0
}
