package engine

import (
	"errors"
	"testing"
)

func TestBootRetryRetriesUntilStarted(t *testing.T) {
	b := newBootRetry()
	attempts := 0
	b.add("MQTT/plant", func() error {
		attempts++
		if attempts < 3 {
			return errors.New("connection refused")
		}
		return nil
	})
	logFn := func(string, ...interface{}) {}

	for i := 0; i < 5; i++ {
		b.retryOnce(logFn)
	}
	if attempts != 3 {
		t.Fatalf("attempts = %d, want 3 (stop retrying once started)", attempts)
	}
	if len(b.pending) != 0 {
		t.Fatal("started service still pending")
	}
}

func TestBootRetryCancelledByManualAction(t *testing.T) {
	b := newBootRetry()
	attempts := 0
	b.add("Valkey/cache", func() error { attempts++; return errors.New("down") })
	b.cancel("Valkey/cache")
	b.retryOnce(func(string, ...interface{}) {})
	if attempts != 0 {
		t.Fatal("cancelled service was retried")
	}
}
