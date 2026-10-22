package plcman

import (
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yatesdr/plcio/driver"
	"github.com/yatesdr/plcio/pccc"

	"warlink/config"
)

// lifecycleDriver records Close calls and can block in Connect.
type lifecycleDriver struct {
	stubDriver
	closed       atomic.Int32
	connectGate  chan struct{} // if set, Connect waits for it
	connectErr   error
	keepaliveErr error
}

func (d *lifecycleDriver) Connect() error {
	if d.connectGate != nil {
		<-d.connectGate
	}
	return d.connectErr
}
func (d *lifecycleDriver) Close() error      { d.closed.Add(1); return nil }
func (d *lifecycleDriver) Keepalive() error  { return d.keepaliveErr }
func (d *lifecycleDriver) IsConnected() bool { return d.connected }

func withDrivers(t *testing.T, drivers ...*lifecycleDriver) {
	t.Helper()
	var mu sync.Mutex
	orig := createDriver
	createDriver = func(*config.PLCConfig) (driver.Driver, error) {
		mu.Lock()
		defer mu.Unlock()
		if len(drivers) == 0 {
			return nil, errors.New("no more test drivers")
		}
		d := drivers[0]
		drivers = drivers[1:]
		return d, nil
	}
	t.Cleanup(func() { createDriver = orig })
}

func newTestPLC(enabled bool) *ManagedPLC {
	return &ManagedPLC{
		Config: &config.PLCConfig{Name: "p", Family: "logix", Enabled: enabled},
		Status: StatusDisconnected,
		Values: map[string]*TagValue{},
	}
}

// A connected PLC with no enabled tags only sends keepalives. That must count
// as activity so the staleness watchdog leaves the connection alone.
func TestKeepaliveKeepsTaglessPLCFresh(t *testing.T) {
	m := NewManager(time.Second)
	plc := newTestPLC(true)
	drv := &lifecycleDriver{stubDriver: stubDriver{connected: true}}
	plc.Driver, plc.Status = drv, StatusConnected
	plc.LastPoll = time.Now().Add(-time.Hour)
	m.plcs["p"] = plc

	newPLCWorker(plc, m, time.Second).poll()
	m.checkReconnections()

	if plc.Driver != drv || plc.Status != StatusConnected {
		t.Fatalf("healthy tagless PLC was torn down: status %v", plc.Status)
	}
}

func TestFailedKeepaliveDropsConnection(t *testing.T) {
	m := NewManager(time.Second)
	plc := newTestPLC(true)
	drv := &lifecycleDriver{stubDriver: stubDriver{connected: false}, keepaliveErr: errors.New("not connected")}
	plc.Driver, plc.Status = drv, StatusConnected
	m.plcs["p"] = plc

	newPLCWorker(plc, m, time.Second).poll()

	if plc.Driver != nil || plc.Status != StatusDisconnected || drv.closed.Load() != 1 {
		t.Fatalf("dead connection not dropped: status %v closed %d", plc.Status, drv.closed.Load())
	}
	if !plc.nextReconnect.After(time.Now()) {
		t.Fatal("first reconnect after a connection loss should be delayed")
	}
}

func TestConnectReplacesAndClosesOldDriver(t *testing.T) {
	m := NewManager(time.Second)
	plc := newTestPLC(true)
	old := &lifecycleDriver{stubDriver: stubDriver{connected: true}}
	plc.Driver = old
	fresh := &lifecycleDriver{stubDriver: stubDriver{connected: true}}
	withDrivers(t, fresh)

	if err := m.connectPLC(plc); err != nil {
		t.Fatal(err)
	}
	if plc.Driver != fresh || old.closed.Load() != 1 {
		t.Fatalf("old driver not replaced and closed (closed=%d)", old.closed.Load())
	}
}

func TestOnlyOneConnectAtATime(t *testing.T) {
	m := NewManager(time.Second)
	plc := newTestPLC(true)
	gate := make(chan struct{})
	first := &lifecycleDriver{stubDriver: stubDriver{connected: true}, connectGate: gate}
	withDrivers(t, first)

	done := make(chan error)
	go func() { done <- m.connectPLC(plc) }()
	waitFor(t, func() bool { plc.mu.RLock(); defer plc.mu.RUnlock(); return plc.connecting })

	if err := m.connectPLC(plc); err != errConnectInProgress {
		t.Fatalf("second connect: got %v, want errConnectInProgress", err)
	}
	close(gate)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestDisconnectCancelsInFlightConnect(t *testing.T) {
	m := NewManager(time.Second)
	plc := newTestPLC(true)
	m.plcs["p"] = plc
	gate := make(chan struct{})
	drv := &lifecycleDriver{stubDriver: stubDriver{connected: true}, connectGate: gate}
	withDrivers(t, drv)

	done := make(chan error)
	go func() { done <- m.connectPLC(plc) }()
	waitFor(t, func() bool { plc.mu.RLock(); defer plc.mu.RUnlock(); return plc.connecting })

	m.Disconnect("p")
	close(gate)
	if err := <-done; err != errConnectCancelled {
		t.Fatalf("got %v, want errConnectCancelled", err)
	}
	if plc.Driver != nil || plc.Status != StatusDisconnected || drv.closed.Load() != 1 {
		t.Fatalf("cancelled connect leaked its driver: status %v closed %d", plc.Status, drv.closed.Load())
	}
}

func TestRemoveCancelsInFlightConnect(t *testing.T) {
	m := NewManager(time.Second)
	plc := newTestPLC(true)
	m.plcs["p"] = plc
	gate := make(chan struct{})
	drv := &lifecycleDriver{stubDriver: stubDriver{connected: true}, connectGate: gate}
	withDrivers(t, drv)

	done := make(chan error)
	go func() { done <- m.connectPLC(plc) }()
	waitFor(t, func() bool { plc.mu.RLock(); defer plc.mu.RUnlock(); return plc.connecting })

	m.RemovePLC("p")
	close(gate)
	<-done
	if drv.closed.Load() != 1 {
		t.Fatal("connect finishing after RemovePLC leaked its driver")
	}
}

func TestFailedConnectsBackOff(t *testing.T) {
	m := NewManager(time.Second)
	plc := newTestPLC(true)
	fail := errors.New("dial timeout")
	withDrivers(t,
		&lifecycleDriver{connectErr: fail},
		&lifecycleDriver{connectErr: fail},
		&lifecycleDriver{connectErr: fail},
	)

	var waits []time.Duration
	for i := 0; i < 3; i++ {
		m.connectPLC(plc)
		waits = append(waits, time.Until(plc.nextReconnect).Round(time.Second))
	}
	want := []time.Duration{2 * time.Second, 4 * time.Second, 8 * time.Second}
	for i := range want {
		if waits[i] != want[i] {
			t.Fatalf("backoff after failure %d = %v, want %v", i+1, waits[i], want[i])
		}
	}

	// requestReconnect honours the backoff.
	m.requestReconnect(plc)
	plc.mu.RLock()
	connecting := plc.connecting
	plc.mu.RUnlock()
	if connecting {
		t.Fatal("reconnect started before backoff elapsed")
	}

	if got := reconnectBackoff(100); got != maxReconnectDelay {
		t.Fatalf("backoff cap = %v, want %v", got, maxReconnectDelay)
	}
}

func TestTypeNameCoversPCCC(t *testing.T) {
	for _, family := range []string{"slc500", "plc5", "micrologix"} {
		v := &TagValue{Family: family, DataType: pccc.TypeInteger}
		if got, want := v.TypeName(), pccc.TypeName(pccc.TypeInteger); got != want {
			t.Errorf("%s: TypeName = %q, want %q", family, got, want)
		}
	}
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition not reached")
		}
		time.Sleep(time.Millisecond)
	}
}
