package store

import "testing"

// TestScanInt64RejectsUnsafeFloat rejects non-integer and unsafe float64 values.
func TestScanInt64RejectsUnsafeFloat(t *testing.T) {
	if _, err := scanInt64(float64(1.5)); err == nil {
		t.Fatal("expected non-integer rejection")
	}
	if _, err := scanInt64(float64(1<<53) + 2); err == nil {
		t.Fatal("expected unsafe integer rejection")
	}
	n, err := scanInt64(float64(42))
	if err != nil || n != 42 {
		t.Fatalf("safe integer: %d %v", n, err)
	}
}
