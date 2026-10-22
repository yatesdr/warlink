package engine

import (
	"sync"
	"testing"
	"time"

	"warlink/plcman"
)

func batch(v int) []plcman.ValueChange {
	return []plcman.ValueChange{{TagName: "T", Value: v}}
}

func TestPublishQueuePreservesOrder(t *testing.T) {
	stop := make(chan struct{})
	defer close(stop)

	var mu sync.Mutex
	var got []int
	done := make(chan struct{})
	q := newPublishQueue("test", func(b []plcman.ValueChange) {
		mu.Lock()
		got = append(got, b[0].Value.(int))
		if len(got) == 200 {
			close(done)
		}
		mu.Unlock()
	}, func(string, ...interface{}) {}, stop)

	for i := 0; i < 200; i++ {
		q.enqueue(batch(i))
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("batches not delivered")
	}
	for i, v := range got {
		if v != i {
			t.Fatalf("batch %d delivered out of order: got %d", i, v)
		}
	}
}

// A stalled service must not block the caller or grow memory; the oldest
// batches are dropped and the newest kept.
func TestPublishQueueDropsOldestWhenStalled(t *testing.T) {
	stop := make(chan struct{})
	release := make(chan struct{})
	var mu sync.Mutex
	var got []int
	q := newPublishQueue("test", func(b []plcman.ValueChange) {
		<-release
		mu.Lock()
		got = append(got, b[0].Value.(int))
		mu.Unlock()
	}, func(string, ...interface{}) {}, stop)

	total := publishQueueSize + 50
	start := time.Now()
	for i := 0; i < total; i++ {
		q.enqueue(batch(i))
	}
	if time.Since(start) > time.Second {
		t.Fatal("enqueue blocked on a stalled service")
	}
	if q.dropped.Load() == 0 {
		t.Fatal("expected drops when the queue overflowed")
	}
	close(release)
	waitUntil(t, func() bool { mu.Lock(); defer mu.Unlock(); return len(got) > 0 && got[len(got)-1] == total-1 })
	close(stop)
}

func waitUntil(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition not reached")
		}
		time.Sleep(time.Millisecond)
	}
}
