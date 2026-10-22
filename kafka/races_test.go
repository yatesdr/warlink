package kafka

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	kafkago "github.com/segmentio/kafka-go"
	"warlink/namespace"
)

type memoryWriter struct {
	batches      chan []kafkago.Message
	release      <-chan struct{}
	closeEntered chan<- struct{}
	closeRelease <-chan struct{}
}

func (w *memoryWriter) WriteMessages(_ context.Context, messages ...kafkago.Message) error {
	w.batches <- append([]kafkago.Message(nil), messages...)
	if w.release != nil {
		<-w.release
	}
	return nil
}

func (w *memoryWriter) Close() error {
	if w.closeEntered != nil {
		w.closeEntered <- struct{}{}
		<-w.closeRelease
	}
	return nil
}

func connectedProducer(w messageWriter, topics ...string) *Producer {
	p := NewProducer(&Config{Name: "test", PublishChanges: true})
	p.status = StatusConnected
	for _, topic := range topics {
		p.writers[topic] = w
	}
	return p
}

func waitKafka(t *testing.T, done <-chan struct{}) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(7 * time.Second):
		t.Fatal("goroutine did not finish")
	}
}

func kafkaSenders(m *Manager) map[string]func() {
	return map[string]func(){
		"tag":     func() { m.Publish("plc", "tag", "alias", "addr", "INT", 1, true, true) },
		"health":  func() { m.PublishHealth("plc", "driver", true, "online", "") },
		"raw":     func() { m.PublishRawWithKey("raw", "key", []byte("raw")) },
		"tagpack": func() { m.PublishTagPack("pack", []byte("pack")) },
	}
}

func TestSendersFullQueue(t *testing.T) {
	for _, mode := range []string{"initial-stop", "fallback-stop", "fallback-send"} {
		for _, name := range []string{"tag", "health", "raw", "tagpack"} {
			t.Run(name+"/"+mode, func(t *testing.T) {
				t.Parallel()
				m := newTestManager()
				builder := namespace.New("test", "")
				p := connectedProducer(nil)
				m.producers["test"], m.builders["test"] = p, builder
				// A registered run whose worker has already finished leaves a full queue.
				m.started = true
				m.doneChan = make(chan struct{})
				close(m.doneChan)
				oldQueue, oldStop := m.batchChan, m.stopChan
				for i := 0; i < cap(oldQueue); i++ {
					oldQueue <- publishJob{}
				}
				done := make(chan struct{})
				go func() { defer close(done); kafkaSenders(m)[name]() }()
				delay := 20 * time.Millisecond
				if mode != "initial-stop" {
					delay = 5100 * time.Millisecond
				}
				select {
				case <-done:
					t.Fatal("full queue lost backpressure")
				case <-time.After(delay):
				}
				wantSize := cap(oldQueue)
				if mode == "fallback-send" {
					<-oldQueue
					waitKafka(t, done)
					for i := 0; i < cap(oldQueue)-1; i++ {
						<-oldQueue
					}
					job := <-oldQueue
					wantTopic, wantKey := builder.KafkaTagTopic(), "plc.alias"
					switch name {
					case "health":
						wantTopic, wantKey = builder.KafkaHealthTopic(), "plc"
					case "raw":
						wantTopic, wantKey = "raw", "key"
					case "tagpack":
						wantKey = "pack:pack"
					}
					if job.topic != wantTopic || string(job.key) != wantKey || len(job.payload) == 0 {
						t.Fatal("fallback changed the job or used a different queue")
					}
					wantSize = 0
				}
				stopped := make(chan struct{})
				go func() { m.StopAll(); close(stopped) }()
				waitKafka(t, done)
				waitKafka(t, stopped)
				select {
				case <-oldStop:
				default:
					t.Fatal("old run was not stopped")
				}
				if len(oldQueue) != wantSize || len(m.batchChan) != 0 {
					t.Fatal("stopped sender changed a queue")
				}
			})
		}
	}
}

func TestConcurrentPublishRestart(t *testing.T) {
	m := NewManager()
	builder := namespace.New("test", "")
	w := &memoryWriter{batches: make(chan []kafkago.Message, 10000)}
	p := connectedProducer(w, builder.KafkaTagTopic(), builder.KafkaHealthTopic(), "raw")
	m.producers["test"], m.builders["test"] = p, builder
	var wg sync.WaitGroup
	for _, send := range kafkaSenders(m) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 100; i++ {
				send()
			}
		}()
	}
	for i := 0; i < 15; i++ {
		m.mu.RLock()
		done := m.doneChan
		m.mu.RUnlock()
		m.StopAll()
		waitKafka(t, done)
		p.mu.Lock()
		p.status = StatusConnected
		for _, topic := range []string{builder.KafkaTagTopic(), builder.KafkaHealthTopic(), "raw"} {
			p.writers[topic] = w
		}
		p.mu.Unlock()
		m.startBatcher()
	}
	wg.Wait()
	m.StopAll()
}

func TestBatcherCapturesRunBeforeLaunch(t *testing.T) {
	m := newTestManager()
	oldQueue, oldStop := m.batchChan, m.stopChan
	m.batchChan, m.stopChan = make(chan publishJob, 1), make(chan struct{})
	m.batchChan <- publishJob{}
	close(oldStop)
	done := make(chan struct{})
	go m.batchProcessor(oldQueue, oldStop, done)
	waitKafka(t, done)
	if len(m.batchChan) != 1 {
		t.Fatal("old batcher consumed the new queue")
	}
}

func TestBatcherFIFOAndFlushOnStop(t *testing.T) {
	m := NewManager()
	w := &memoryWriter{batches: make(chan []kafkago.Message, 10)}
	p := connectedProducer(w, "raw")
	m.producers["test"] = p
	for i := 0; i < MaxBatchSize+3; i++ {
		m.PublishRawWithKey("raw", fmt.Sprint(i), []byte(fmt.Sprint(i)))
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
	for len(w.batches) > 0 {
		for _, msg := range <-w.batches {
			if string(msg.Key) != fmt.Sprint(count) || string(msg.Value) != fmt.Sprint(count) {
				t.Fatalf("message %d out of order: %s / %s", count, msg.Key, msg.Value)
			}
			count++
		}
	}
	if count != MaxBatchSize+3 {
		t.Fatalf("flushed %d messages", count)
	}
}

func TestBatcherTimeoutSurvivor(t *testing.T) {
	t.Parallel()
	m := NewManager()
	oldRelease := make(chan struct{})
	oldWriter := &memoryWriter{batches: make(chan []kafkago.Message, 2), release: oldRelease}
	p := connectedProducer(oldWriter, "raw")
	m.producers["test"] = p
	m.PublishRaw("raw", []byte("old"))
	select {
	case <-oldWriter.batches:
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
	newRelease := make(chan struct{})
	newWriter := &memoryWriter{batches: make(chan []kafkago.Message, 2), release: newRelease}
	p.mu.Lock()
	p.status = StatusConnected
	p.writers["raw"] = newWriter
	p.mu.Unlock()
	m.PublishRaw("raw", []byte("new"))
	select {
	case <-newWriter.batches:
	case <-time.After(time.Second):
		t.Fatal("restarted batcher did not publish")
	}
	newDone := m.doneChan
	close(oldRelease)
	waitKafka(t, oldDone)
	select {
	case <-newDone:
		t.Fatal("old run completion included the new run")
	default:
	}
	close(newRelease)
	m.StopAll()
	waitKafka(t, newDone)
}

type memoryReader struct {
	messages     chan kafkago.Message
	closed       atomic.Bool
	fetches      atomic.Int32
	commits      atomic.Int32
	closeEntered chan<- struct{}
	closeRelease <-chan struct{}
}

func (r *memoryReader) FetchMessage(ctx context.Context) (kafkago.Message, error) {
	r.fetches.Add(1)
	select {
	case msg := <-r.messages:
		return msg, nil
	case <-ctx.Done():
		return kafkago.Message{}, ctx.Err()
	}
}

func (r *memoryReader) CommitMessages(context.Context, ...kafkago.Message) error {
	r.commits.Add(1)
	return nil
}

func (r *memoryReader) Close() error {
	if r.closeEntered != nil {
		r.closeEntered <- struct{}{}
		<-r.closeRelease
	}
	r.closed.Store(true)
	return nil
}

func startMemoryConsumer(c *Consumer, reader consumerReader) {
	c.lifecycleMu.Lock()
	defer c.lifecycleMu.Unlock()
	c.mu.Lock()
	defer c.mu.Unlock()
	c.startRunLocked(reader)
}

func TestConsumerRestartAndTimeoutSurvivor(t *testing.T) {
	t.Parallel()
	c := NewConsumer(&Config{Name: "test"}, NewProducer(&Config{Name: "test"}), namespace.New("test", ""))
	entered := make(chan string, 2)
	oldRelease, newRelease := make(chan struct{}), make(chan struct{})
	c.SetWriteHandler(func(_, tag string, _ interface{}) error {
		entered <- tag
		if tag == "old" {
			<-oldRelease
		} else {
			<-newRelease
		}
		return nil
	})
	reader := func(tag string) *memoryReader {
		r := &memoryReader{messages: make(chan kafkago.Message, 1)}
		r.messages <- kafkago.Message{Value: []byte(fmt.Sprintf(`{"plc":"plc","tag":%q,"value":1}`, tag)), Time: time.Now()}
		return r
	}
	oldReader := reader("old")
	startMemoryConsumer(c, oldReader)
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("old handler did not start")
	}
	oldDone := c.doneChan
	c.Stop()
	if !oldReader.closed.Load() {
		t.Fatal("old reader was not closed after timeout")
	}
	newReader := reader("new")
	startMemoryConsumer(c, newReader)
	select {
	case tag := <-entered:
		if tag != "new" {
			t.Fatal("wrong restarted request")
		}
	case <-time.After(time.Second):
		t.Fatal("restarted consumer did not process writes")
	}
	newDone := c.doneChan
	oldFetches := oldReader.fetches.Load()
	close(oldRelease)
	waitKafka(t, oldDone)
	if oldReader.fetches.Load() != oldFetches || newReader.closed.Load() {
		t.Fatal("old consumer crossed into restarted reader")
	}
	select {
	case <-newDone:
		t.Fatal("old completion included new handler")
	default:
	}
	close(newRelease)
	c.Stop()
	waitKafka(t, newDone)
	if oldReader.commits.Load() != 1 || newReader.commits.Load() != 1 {
		t.Fatal("requests were not committed on their own readers")
	}
	for i := 0; i < 10; i++ {
		r := &memoryReader{messages: make(chan kafkago.Message)}
		startMemoryConsumer(c, r)
		done := c.doneChan
		c.Stop()
		waitKafka(t, done)
		if !r.closed.Load() {
			t.Fatal("reader not closed")
		}
	}
}

func TestBatcherAbandonsBufferedQueue(t *testing.T) {
	m := newTestManager()
	p := NewProducer(&Config{Name: "test"})
	for i := 0; i < cap(m.batchChan); i++ {
		m.batchChan <- publishJob{producer: p, topic: "raw"}
	}
	close(m.stopChan)
	done := make(chan struct{})
	go m.batchProcessor(m.batchChan, m.stopChan, done)
	waitKafka(t, done)
	if len(m.batchChan) == 0 {
		t.Fatal("stopped batcher drained buffered queue")
	}
}

func TestBatcherRestartWaitsForDisconnect(t *testing.T) {
	m := NewManager()
	entered, release := make(chan struct{}), make(chan struct{})
	w := &memoryWriter{closeEntered: entered, closeRelease: release}
	m.producers["test"] = connectedProducer(w, "raw")
	stopped := make(chan struct{})
	go func() { m.StopAll(); close(stopped) }()
	waitKafka(t, entered)
	restarted := make(chan struct{})
	go func() { m.startBatcher(); close(restarted) }()
	select {
	case <-restarted:
		t.Fatal("batcher restarted before disconnect finished")
	case <-time.After(20 * time.Millisecond):
	}
	if !m.mu.TryLock() {
		t.Fatal("disconnect held the manager data mutex")
	}
	m.mu.Unlock()
	close(release)
	waitKafka(t, stopped)
	waitKafka(t, restarted)
	m.StopAll()
}

func TestConsumerRestartWaitsForReaderClose(t *testing.T) {
	c := NewConsumer(&Config{Name: "test"}, nil, namespace.New("test", ""))
	entered, release := make(chan struct{}), make(chan struct{})
	old := &memoryReader{messages: make(chan kafkago.Message), closeEntered: entered, closeRelease: release}
	startMemoryConsumer(c, old)
	stopped := make(chan struct{})
	go func() { c.Stop(); close(stopped) }()
	waitKafka(t, entered)
	restarted := make(chan struct{})
	go func() {
		startMemoryConsumer(c, &memoryReader{messages: make(chan kafkago.Message)})
		close(restarted)
	}()
	select {
	case <-restarted:
		t.Fatal("consumer restarted before old reader closed")
	case <-time.After(20 * time.Millisecond):
	}
	if !c.mu.TryLock() {
		t.Fatal("reader close held consumer data mutex")
	}
	c.mu.Unlock()
	close(release)
	waitKafka(t, stopped)
	waitKafka(t, restarted)
	c.Stop()
}
