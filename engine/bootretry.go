package engine

import (
	"sort"
	"sync"
	"time"

	"github.com/yatesdr/plcio/logging"

	"warlink/kafka"
)

// bootRetryInterval is how often services that failed to start at boot are retried.
const bootRetryInterval = 15 * time.Second

// bootRetry keeps retrying services that were enabled but failed to start at
// boot, e.g. when the plant powers up before the broker. A service leaves the
// list once it starts, or as soon as an operator starts, stops, edits or
// deletes it, so the loop never overrides a manual decision.
type bootRetry struct {
	mu      sync.Mutex
	pending map[string]func() error // key -> start attempt; nil error means started
}

func newBootRetry() *bootRetry {
	return &bootRetry{pending: make(map[string]func() error)}
}

func (b *bootRetry) add(key string, attempt func() error) {
	b.mu.Lock()
	b.pending[key] = attempt
	b.mu.Unlock()
}

// cancel removes a service from the retry list.
func (b *bootRetry) cancel(key string) {
	b.mu.Lock()
	delete(b.pending, key)
	b.mu.Unlock()
}

// retryOnce makes one attempt for every pending service.
func (b *bootRetry) retryOnce(logFn LogFunc) {
	b.mu.Lock()
	keys := make([]string, 0, len(b.pending))
	for k := range b.pending {
		keys = append(keys, k)
	}
	b.mu.Unlock()
	sort.Strings(keys)

	for _, key := range keys {
		b.mu.Lock()
		attempt, ok := b.pending[key]
		b.mu.Unlock()
		if !ok {
			continue // cancelled meanwhile
		}
		if err := attempt(); err != nil {
			logging.DebugLog("engine", "boot retry %s: %v", key, err)
			continue
		}
		b.mu.Lock()
		delete(b.pending, key)
		b.mu.Unlock()
		logFn("[green]%s started after retry[-]", key)
	}
}

func (b *bootRetry) run(logFn LogFunc, stop <-chan struct{}) {
	ticker := time.NewTicker(bootRetryInterval)
	defer ticker.Stop()
	for {
		select {
		case <-stop:
			return
		case <-ticker.C:
			b.retryOnce(logFn)
		}
	}
}

func mqttRetryKey(name string) string   { return "MQTT/" + name }
func valkeyRetryKey(name string) string { return "Valkey/" + name }
func kafkaRetryKey(name string) string  { return "Kafka/" + name }

// startEnabledServices starts every enabled MQTT, Valkey and Kafka service and
// queues the ones that fail for retry.
func (e *Engine) startEnabledServices() {
	go func() {
		if started := e.mqttMgr.StartAll(); started > 0 {
			e.forcePublishAllValuesToMQTT()
		}
		for _, pub := range e.mqttMgr.List() {
			if !pub.Config().Enabled || pub.IsRunning() {
				continue
			}
			pub := pub
			e.bootRetry.add(mqttRetryKey(pub.Name()), func() error {
				if err := pub.Start(); err != nil {
					return err
				}
				e.forcePublishAllValuesToMQTT()
				return nil
			})
		}
	}()

	go func() {
		if started := e.valkeyMgr.StartAll(); started > 0 {
			e.forcePublishAllValuesToValkey()
		}
		for _, pub := range e.valkeyMgr.List() {
			if !pub.Config().Enabled || pub.IsRunning() {
				continue
			}
			pub := pub
			e.bootRetry.add(valkeyRetryKey(pub.Config().Name), func() error {
				if err := pub.Start(); err != nil {
					return err
				}
				e.forcePublishAllValuesToValkey()
				return nil
			})
		}
	}()

	// Kafka connects asynchronously, so queue every enabled cluster; an
	// attempt on a cluster that has connected meanwhile just clears it.
	go e.kafkaMgr.ConnectEnabled()
	for _, kc := range e.cfg.Kafka {
		if !kc.Enabled {
			continue
		}
		name := kc.Name
		e.bootRetry.add(kafkaRetryKey(name), func() error {
			if status, err := e.kafkaMgr.GetClusterStatus(name); err == nil && status == kafka.StatusConnected {
				return nil
			}
			return e.kafkaMgr.Connect(name)
		})
	}

	go e.bootRetry.run(e.logFn, e.stopChan)
}
