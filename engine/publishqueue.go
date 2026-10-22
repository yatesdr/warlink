package engine

import (
	"sync/atomic"

	"github.com/yatesdr/plcio/logging"

	"warlink/plcman"
)

// publishQueueSize is the number of value-change batches buffered per service.
// plcman flushes a batch every 100ms, so this holds about a minute of changes
// while a broker is slow or unreachable.
const publishQueueSize = 600

// publishQueue delivers value-change batches to one service from a single
// goroutine, so the service sees changes in the order they were polled. When
// the service falls behind and the queue is full, the oldest batch is dropped:
// memory stays bounded and the newest values win.
type publishQueue struct {
	name    string
	ch      chan []plcman.ValueChange
	publish func([]plcman.ValueChange)
	dropped atomic.Uint64
	logFn   LogFunc
}

func newPublishQueue(name string, publish func([]plcman.ValueChange), logFn LogFunc, stop <-chan struct{}) *publishQueue {
	q := &publishQueue{
		name:    name,
		ch:      make(chan []plcman.ValueChange, publishQueueSize),
		publish: publish,
		logFn:   logFn,
	}
	go q.run(stop)
	return q
}

func (q *publishQueue) run(stop <-chan struct{}) {
	for {
		select {
		case <-stop:
			return
		case batch := <-q.ch:
			q.publish(batch)
		}
	}
}

// enqueue adds a batch without blocking the caller.
func (q *publishQueue) enqueue(batch []plcman.ValueChange) {
	select {
	case q.ch <- batch:
		return
	default:
	}
	// Full: drop the oldest batch to make room for this one.
	select {
	case <-q.ch:
		q.noteDrop()
	default:
	}
	select {
	case q.ch <- batch:
	default:
		q.noteDrop()
	}
}

func (q *publishQueue) noteDrop() {
	n := q.dropped.Add(1)
	logging.DebugLog("engine", "%s publish queue full, dropped oldest batch (%d dropped total)", q.name, n)
	if n == 1 || n%100 == 0 {
		q.logFn("[yellow]%s is not keeping up; dropped %d batches of value changes[-]", q.name, n)
	}
}
