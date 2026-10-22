package mqtt

import (
	"encoding/json"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	pahomqtt "github.com/eclipse/paho.mqtt.golang"
	"warlink/config"
)

type memoryResponse struct {
	topic   string
	payload []byte
}

type memoryClient struct {
	pahomqtt.Client
	responses    chan memoryResponse
	closed       atomic.Bool
	closeEntered chan<- struct{}
	closeRelease <-chan struct{}
}

func newMemoryClient() *memoryClient {
	return &memoryClient{responses: make(chan memoryResponse, 10000)}
}

type memoryToken struct{ pahomqtt.Token }

func (*memoryToken) WaitTimeout(time.Duration) bool { return true }

func (c *memoryClient) Publish(topic string, _ byte, _ bool, payload interface{}) pahomqtt.Token {
	c.responses <- memoryResponse{topic, append([]byte(nil), payload.([]byte)...)}
	return &memoryToken{}
}

func (c *memoryClient) Disconnect(uint) {
	if c.closeEntered != nil {
		c.closeEntered <- struct{}{}
		<-c.closeRelease
	}
	c.closed.Store(true)
}

type memoryMessage struct {
	pahomqtt.Message
	payload []byte
}

func (m memoryMessage) Topic() string   { return "writes" }
func (m memoryMessage) Payload() []byte { return m.payload }

func writeMessage(p *Publisher, tag string) memoryMessage {
	data, _ := json.Marshal(WriteRequest{Topic: p.builder.MQTTBase(), PLC: "plc", Tag: tag, Value: 1})
	return memoryMessage{payload: data}
}

func startMemoryPublisher(p *Publisher, client pahomqtt.Client) {
	p.lifecycleMu.Lock()
	defer p.lifecycleMu.Unlock()
	p.mu.Lock()
	defer p.mu.Unlock()
	p.client = client
	p.startWriteWorkers()
	p.running = true
}

func waitMQTT(t *testing.T, done <-chan struct{}) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(7 * time.Second):
		t.Fatal("goroutine did not finish")
	}
}

func TestConcurrentWriteRestart(t *testing.T) {
	p := NewPublisher(&config.MQTTConfig{Name: "test"}, "test")
	p.SetWriteHandler(func(string, string, interface{}) error { return nil })
	startMemoryPublisher(p, newMemoryClient())
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 200; i++ {
				p.mu.RLock()
				client := p.client
				p.mu.RUnlock()
				p.handleWriteMessage(client, writeMessage(p, "tag"))
				p.queueErrorResponse(client, p.builder, "plc", "tag", 1, fmt.Errorf("test"))
			}
		}()
	}
	for i := 0; i < 15; i++ {
		p.mu.RLock()
		done := p.doneChan
		p.mu.RUnlock()
		p.Stop()
		waitMQTT(t, done)
		startMemoryPublisher(p, newMemoryClient())
	}
	wg.Wait()
	p.Stop()
}

func TestWriteQueueOverflowAndTimeoutSurvivor(t *testing.T) {
	t.Parallel()
	p := NewPublisher(&config.MQTTConfig{Name: "test"}, "test")
	entered := make(chan string, MaxWriteWorkers+1)
	oldRelease, newRelease := make(chan struct{}), make(chan struct{})
	p.SetWriteHandler(func(_, tag string, _ interface{}) error {
		if tag != "queued" {
			entered <- tag
		}
		if tag == "new" {
			<-newRelease
		} else {
			<-oldRelease
		}
		return nil
	})
	oldClient := newMemoryClient()
	startMemoryPublisher(p, oldClient)
	for i := 0; i < MaxWriteWorkers; i++ {
		p.handleWriteMessage(oldClient, writeMessage(p, "old"))
	}
	for i := 0; i < MaxWriteWorkers; i++ {
		select {
		case <-entered:
		case <-time.After(time.Second):
			t.Fatal("write workers did not block in handlers")
		}
	}
	oldQueue, oldDone := p.writeQueue, p.doneChan
	for i := 0; i < MaxWriteQueueSize; i++ {
		p.handleWriteMessage(oldClient, writeMessage(p, "queued"))
	}
	p.queueErrorResponse(oldClient, p.builder, "plc", "error", 1, fmt.Errorf("drop"))
	if len(oldQueue) != MaxWriteQueueSize || len(oldClient.responses) != 0 {
		t.Fatal("error response overflow did not drop")
	}
	p.handleWriteMessage(oldClient, writeMessage(p, "overflow"))
	select {
	case response := <-oldClient.responses:
		var msg WriteResponse
		if err := json.Unmarshal(response.payload, &msg); err != nil || msg.Error != "write queue full, try again later" || msg.Tag != "overflow" || response.topic != p.builder.MQTTWriteResponseTopic("plc") {
			t.Fatal("write overflow response changed")
		}
	case <-time.After(time.Second):
		t.Fatal("write overflow did not respond")
	}
	p.Stop()
	if !oldClient.closed.Load() {
		t.Fatal("old client not disconnected after timeout")
	}
	select {
	case <-oldDone:
		t.Fatal("blocked old workers finished before release")
	default:
	}
	newClient := newMemoryClient()
	startMemoryPublisher(p, newClient)
	p.handleWriteMessage(newClient, writeMessage(p, "new"))
	select {
	case tag := <-entered:
		if tag != "new" {
			t.Fatal("wrong restarted request")
		}
	case <-time.After(time.Second):
		t.Fatal("restarted worker did not process writes")
	}
	newDone := p.doneChan
	close(oldRelease)
	waitMQTT(t, oldDone)
	if len(oldQueue) == 0 || len(newClient.responses) != 0 {
		t.Fatal("old workers drained buffered work or touched the new client")
	}
	select {
	case <-newDone:
		t.Fatal("old completion included the new handler")
	default:
	}
	close(newRelease)
	p.Stop()
	waitMQTT(t, newDone)
}

func TestWriteSendersCaptureQueueBeforeValidation(t *testing.T) {
	for _, valid := range []bool{false, true} {
		t.Run(fmt.Sprint(valid), func(t *testing.T) {
			p := NewPublisher(&config.MQTTConfig{Name: "test"}, "test")
			oldClient := newMemoryClient()
			p.client, p.running = oldClient, true
			p.doneChan = make(chan struct{})
			close(p.doneChan)
			for i := 0; i < cap(p.writeQueue); i++ {
				p.writeQueue <- writeJob{}
			}
			entered, release := make(chan struct{}), make(chan struct{})
			p.SetWriteValidator(func(string, string) bool { close(entered); <-release; return valid })
			done := make(chan struct{})
			go func() { p.handleWriteMessage(oldClient, writeMessage(p, "tag")); close(done) }()
			waitMQTT(t, entered)
			p.Stop()
			newClient := newMemoryClient()
			startMemoryPublisher(p, newClient)
			close(release)
			waitMQTT(t, done)
			if len(p.writeQueue) != 0 || len(newClient.responses) != 0 {
				t.Fatal("old callback used the replacement run")
			}
			p.queueErrorResponse(oldClient, p.builder, "plc", "tag", 1, fmt.Errorf("stale"))
			if len(p.writeQueue) != 0 {
				t.Fatal("old error sender used replacement queue")
			}
			p.Stop()
		})
	}
}

func TestWorkerCapturesRunBeforeLaunch(t *testing.T) {
	p := NewPublisher(&config.MQTTConfig{}, "test")
	oldQueue, oldStop := p.writeQueue, p.stopChan
	p.writeQueue, p.stopChan = make(chan writeJob, 1), make(chan struct{})
	p.writeQueue <- writeJob{}
	close(oldStop)
	done := make(chan struct{})
	go func() { p.writeWorker(oldQueue, oldStop); close(done) }()
	waitMQTT(t, done)
	if len(p.writeQueue) != 1 {
		t.Fatal("old worker consumed replacement queue")
	}
}

func TestWorkerFIFO(t *testing.T) {
	p := NewPublisher(&config.MQTTConfig{}, "test")
	client := newMemoryClient()
	queue := make(chan writeJob, 20)
	for i := 0; i < cap(queue); i++ {
		queue <- writeJob{client: client, builder: p.builder, tagName: fmt.Sprint(i)}
	}
	close(queue)
	done := make(chan struct{})
	go func() { p.writeWorker(queue, make(chan struct{})); close(done) }()
	waitMQTT(t, done)
	for i := 0; i < cap(queue); i++ {
		var msg WriteResponse
		if err := json.Unmarshal((<-client.responses).payload, &msg); err != nil || msg.Tag != fmt.Sprint(i) {
			t.Fatal("worker changed queue order")
		}
	}
}

func TestRestartWaitsForDisconnect(t *testing.T) {
	p := NewPublisher(&config.MQTTConfig{Name: "test"}, "test")
	entered, release := make(chan struct{}), make(chan struct{})
	client := newMemoryClient()
	client.closeEntered, client.closeRelease = entered, release
	startMemoryPublisher(p, client)
	stopped := make(chan struct{})
	go func() { p.Stop(); close(stopped) }()
	waitMQTT(t, entered)
	restarted := make(chan struct{})
	go func() { startMemoryPublisher(p, newMemoryClient()); close(restarted) }()
	select {
	case <-restarted:
		t.Fatal("publisher restarted before disconnect finished")
	case <-time.After(20 * time.Millisecond):
	}
	if !p.mu.TryLock() {
		t.Fatal("disconnect held publisher data mutex")
	}
	p.mu.Unlock()
	close(release)
	waitMQTT(t, stopped)
	waitMQTT(t, restarted)
	p.Stop()
}
