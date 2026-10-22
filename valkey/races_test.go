package valkey

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
	"warlink/config"
)

type memorySet struct {
	key   string
	value interface{}
}

type memoryClient struct {
	batches      chan []memorySet
	responses    chan string
	requests     chan string
	release      <-chan struct{}
	closed       atomic.Bool
	pops         atomic.Int32
	closeEntered chan<- struct{}
	closeRelease <-chan struct{}
}

func newMemoryClient() *memoryClient {
	return &memoryClient{
		batches: make(chan []memorySet, 1000), responses: make(chan string, 1000), requests: make(chan string, 10),
	}
}

func (c *memoryClient) Set(_ context.Context, key string, value interface{}, _ time.Duration) *redis.StatusCmd {
	c.batches <- []memorySet{{key, value}}
	return redis.NewStatusResult("OK", nil)
}

func (c *memoryClient) Publish(_ context.Context, _ string, value interface{}) *redis.IntCmd {
	c.responses <- string(value.([]byte))
	return redis.NewIntResult(1, nil)
}

func (c *memoryClient) BLPop(ctx context.Context, _ time.Duration, keys ...string) *redis.StringSliceCmd {
	c.pops.Add(1)
	select {
	case value := <-c.requests:
		return redis.NewStringSliceResult([]string{keys[0], value}, nil)
	case <-ctx.Done():
		return redis.NewStringSliceResult(nil, redis.Nil)
	case <-time.After(5 * time.Millisecond):
		return redis.NewStringSliceResult(nil, redis.Nil)
	}
}

func (c *memoryClient) Close() error {
	if c.closeEntered != nil {
		c.closeEntered <- struct{}{}
		<-c.closeRelease
	}
	c.closed.Store(true)
	return nil
}
func (c *memoryClient) Pipeline() redis.Pipeliner { return &memoryPipeline{client: c} }

type memoryPipeline struct {
	redis.Pipeliner
	client *memoryClient
	sets   []memorySet
}

func (p *memoryPipeline) Set(_ context.Context, key string, value interface{}, _ time.Duration) *redis.StatusCmd {
	p.sets = append(p.sets, memorySet{key, value})
	return redis.NewStatusResult("OK", nil)
}

func (p *memoryPipeline) Publish(context.Context, string, interface{}) *redis.IntCmd {
	return redis.NewIntResult(1, nil)
}

func (p *memoryPipeline) Exec(context.Context) ([]redis.Cmder, error) {
	p.client.batches <- p.sets
	if p.client.release != nil {
		<-p.client.release
	}
	return nil, nil
}

func startMemoryPublisher(p *Publisher, client valkeyClient) {
	p.lifecycleMu.Lock()
	defer p.lifecycleMu.Unlock()
	p.mu.Lock()
	defer p.mu.Unlock()
	p.startRunLocked(client)
}

func waitValkey(t *testing.T, done <-chan struct{}) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(7 * time.Second):
		t.Fatal("goroutine did not finish")
	}
}

func TestSenderFullQueue(t *testing.T) {
	for _, mode := range []string{"initial-stop", "fallback-stop", "fallback-send"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			m := &Manager{batchChan: make(chan valkeyJob, ValkeyBatchQueueSize), stopChan: make(chan struct{}), doneChan: make(chan struct{}), started: true}
			close(m.doneChan)
			queue := m.batchChan
			for i := 0; i < cap(queue); i++ {
				queue <- valkeyJob{}
			}
			done := make(chan struct{})
			go func() { m.Publish("plc", "tag", "alias", "addr", "INT", 42, true); close(done) }()
			delay := 20 * time.Millisecond
			if mode != "initial-stop" {
				delay = 5100 * time.Millisecond
			}
			select {
			case <-done:
				t.Fatal("full queue lost backpressure")
			case <-time.After(delay):
			}
			if mode == "fallback-send" {
				<-queue
				waitValkey(t, done)
				for i := 0; i < cap(queue)-1; i++ {
					<-queue
				}
				if item := (<-queue).item; item.TagName != "tag" || item.Value != 42 {
					t.Fatal("fallback did not send to the captured queue")
				}
			}
			stopped := make(chan struct{})
			go func() { m.StopAll(); close(stopped) }()
			waitValkey(t, done)
			waitValkey(t, stopped)
			if len(m.batchChan) != 0 {
				t.Fatal("old sender used the replacement queue")
			}
		})
	}
}

func TestConcurrentPublishRestart(t *testing.T) {
	m := NewManager()
	p := NewPublisher(&config.ValkeyConfig{Name: "test"}, "test")
	client := newMemoryClient()
	startMemoryPublisher(p, client)
	m.publishers = append(m.publishers, p)
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 200; i++ {
				m.Publish("plc", "tag", "", "", "INT", i, true)
			}
		}()
	}
	for i := 0; i < 15; i++ {
		m.mu.RLock()
		done := m.doneChan
		m.mu.RUnlock()
		m.StopAll()
		waitValkey(t, done)
		startMemoryPublisher(p, client)
		m.startBatcher()
	}
	wg.Wait()
	m.StopAll()
}

func TestBatcherCapturesRunAndAbandonsQueue(t *testing.T) {
	m := &Manager{batchChan: make(chan valkeyJob, 1), stopChan: make(chan struct{})}
	m.batchChan <- valkeyJob{}
	oldQueue, oldStop := make(chan valkeyJob, ValkeyBatchQueueSize), make(chan struct{})
	for i := 0; i < cap(oldQueue); i++ {
		oldQueue <- valkeyJob{}
	}
	close(oldStop)
	done := make(chan struct{})
	go m.batchProcessor(oldQueue, oldStop, done)
	waitValkey(t, done)
	if len(m.batchChan) != 1 || len(oldQueue) == 0 {
		t.Fatal("old batcher consumed the new queue or drained the old one")
	}
}

func TestBatcherFIFOAndFlushOnStop(t *testing.T) {
	m := NewManager()
	p := NewPublisher(&config.ValkeyConfig{Name: "test", PublishChanges: true}, "test")
	client := newMemoryClient()
	startMemoryPublisher(p, client)
	m.publishers = append(m.publishers, p)
	for i := 0; i < ValkeyBatchSize+3; i++ {
		m.Publish("plc", fmt.Sprint(i), "", "addr", "INT", i, true)
	}
	deadline := time.After(time.Second)
	for len(m.batchChan) != 0 {
		select {
		case <-deadline:
			t.Fatal("batcher did not accumulate jobs")
		default:
			time.Sleep(time.Millisecond)
		}
	}
	m.StopAll()
	count := 0
	for len(client.batches) > 0 {
		for _, set := range <-client.batches {
			var msg TagMessage
			if err := json.Unmarshal(set.value.([]byte), &msg); err != nil {
				t.Fatal(err)
			}
			if msg.Tag != fmt.Sprint(count) || msg.Value != float64(count) || set.key != p.builder.ValkeyTagKey("plc", msg.Tag) {
				t.Fatalf("message %d out of order or incorrect key: %+v", count, set)
			}
			count++
		}
	}
	if count != ValkeyBatchSize+3 {
		t.Fatalf("flushed %d messages", count)
	}
}

func TestBatcherTimeoutSurvivor(t *testing.T) {
	t.Parallel()
	m := NewManager()
	p := NewPublisher(&config.ValkeyConfig{Name: "test"}, "test")
	oldClient, oldRelease := newMemoryClient(), make(chan struct{})
	oldClient.release = oldRelease
	startMemoryPublisher(p, oldClient)
	m.publishers = append(m.publishers, p)
	m.Publish("plc", "old", "", "", "INT", 1, true)
	select {
	case <-oldClient.batches:
	case <-time.After(time.Second):
		t.Fatal("old flush did not start")
	}
	oldDone := m.doneChan
	m.StopAll()
	select {
	case <-oldDone:
		t.Fatal("blocked old run completed before release")
	default:
	}
	newClient, newRelease := newMemoryClient(), make(chan struct{})
	newClient.release = newRelease
	startMemoryPublisher(p, newClient)
	m.Publish("plc", "new", "", "", "INT", 2, true)
	select {
	case <-newClient.batches:
	case <-time.After(time.Second):
		t.Fatal("restarted batcher did not publish")
	}
	newDone := m.doneChan
	close(oldRelease)
	waitValkey(t, oldDone)
	select {
	case <-newDone:
		t.Fatal("old completion included the new run")
	default:
	}
	close(newRelease)
	m.StopAll()
	waitValkey(t, newDone)
}

func TestWritebackRestartAndTimeoutSurvivor(t *testing.T) {
	t.Parallel()
	p := NewPublisher(&config.ValkeyConfig{Name: "test", EnableWriteback: true}, "test")
	entered := make(chan string, 2)
	oldRelease, newRelease := make(chan struct{}), make(chan struct{})
	p.SetWriteHandler(func(_, tag string, _ interface{}) error {
		entered <- tag
		if tag == "old" {
			<-oldRelease
		} else {
			<-newRelease
		}
		return nil
	})
	oldClient := newMemoryClient()
	oldClient.requests <- `{"plc":"plc","tag":"old","value":1}`
	startMemoryPublisher(p, oldClient)
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("old handler did not start")
	}
	oldDone := p.doneChan
	if err := p.Stop(); err != nil {
		t.Fatal(err)
	}
	if !oldClient.closed.Load() {
		t.Fatal("old client was not closed after timeout")
	}
	newClient := newMemoryClient()
	newClient.requests <- `{"plc":"plc","tag":"new","value":2}`
	startMemoryPublisher(p, newClient)
	select {
	case tag := <-entered:
		if tag != "new" {
			t.Fatal("wrong restarted request")
		}
	case <-time.After(time.Second):
		t.Fatal("restarted listener did not process writes")
	}
	newDone := p.doneChan
	oldPops := oldClient.pops.Load()
	close(oldRelease)
	waitValkey(t, oldDone)
	if oldClient.pops.Load() != oldPops || newClient.closed.Load() {
		t.Fatal("old listener crossed into the restarted client")
	}
	select {
	case response := <-oldClient.responses:
		var msg WriteResponse
		if err := json.Unmarshal([]byte(response), &msg); err != nil || msg.Tag != "old" || !msg.Success {
			t.Fatal("old response did not use its run's client")
		}
	default:
		t.Fatal("old response missing")
	}
	select {
	case <-newDone:
		t.Fatal("old completion included the new handler")
	default:
	}
	close(newRelease)
	if err := p.Stop(); err != nil {
		t.Fatal(err)
	}
	waitValkey(t, newDone)
	for i := 0; i < 10; i++ {
		client := newMemoryClient()
		startMemoryPublisher(p, client)
		done := p.doneChan
		if err := p.Stop(); err != nil {
			t.Fatal(err)
		}
		waitValkey(t, done)
	}
}

func TestRestartWaitsForClientClose(t *testing.T) {
	m := NewManager()
	p := NewPublisher(&config.ValkeyConfig{Name: "test"}, "test")
	entered, release := make(chan struct{}), make(chan struct{})
	client := newMemoryClient()
	client.closeEntered, client.closeRelease = entered, release
	startMemoryPublisher(p, client)
	m.publishers = append(m.publishers, p)
	stopped := make(chan struct{})
	go func() { m.StopAll(); close(stopped) }()
	waitValkey(t, entered)
	batchStarted, pubStarted := make(chan struct{}), make(chan struct{})
	go func() { m.startBatcher(); close(batchStarted) }()
	go func() { startMemoryPublisher(p, newMemoryClient()); close(pubStarted) }()
	select {
	case <-batchStarted:
		t.Fatal("batcher restarted before disconnect finished")
	case <-pubStarted:
		t.Fatal("publisher restarted before old client closed")
	case <-time.After(20 * time.Millisecond):
	}
	if !m.mu.TryLock() {
		t.Fatal("disconnect held manager data mutex")
	}
	m.mu.Unlock()
	if !p.mu.TryLock() {
		t.Fatal("disconnect held publisher data mutex")
	}
	p.mu.Unlock()
	close(release)
	waitValkey(t, stopped)
	waitValkey(t, batchStarted)
	waitValkey(t, pubStarted)
	m.StopAll()
}

func TestCallbackCompletionBelongsToRun(t *testing.T) {
	t.Parallel()
	p := NewPublisher(&config.ValkeyConfig{Name: "test"}, "test")
	oldEntered, oldRelease := make(chan struct{}), make(chan struct{})
	p.SetOnConnectCallback(func() { close(oldEntered); <-oldRelease })
	startMemoryPublisher(p, newMemoryClient())
	waitValkey(t, oldEntered)
	oldDone := p.doneChan
	if err := p.Stop(); err != nil {
		t.Fatal(err)
	}
	newEntered, newRelease := make(chan struct{}), make(chan struct{})
	p.SetOnConnectCallback(func() { close(newEntered); <-newRelease })
	startMemoryPublisher(p, newMemoryClient())
	waitValkey(t, newEntered)
	newDone := p.doneChan
	close(oldRelease)
	waitValkey(t, oldDone)
	select {
	case <-newDone:
		t.Fatal("old completion included restarted callback")
	default:
	}
	close(newRelease)
	if err := p.Stop(); err != nil {
		t.Fatal(err)
	}
	waitValkey(t, newDone)
}
