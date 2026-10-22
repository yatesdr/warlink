package plcman

import (
	"errors"
	"testing"
	"time"

	"github.com/yatesdr/plcio/driver"
	"warlink/config"
)

type discoveryDriver struct {
	lifecycleDriver
	discoveryErr   error
	discoveryCalls int
}

func (d *discoveryDriver) AllTags() ([]driver.TagInfo, error) {
	d.discoveryCalls++
	return []driver.TagInfo{{Name: "N7", Dimensions: []uint32{100}}}, d.discoveryErr
}

func TestPCCCDiscoveryLifecycle(t *testing.T) {
	for _, family := range []config.PLCFamily{config.FamilySLC500, config.FamilyMicroLogix, config.FamilyPLC5, config.FamilyLogix, config.FamilyMicro800, config.FamilyOmron, config.FamilyBeckhoff} {
		for _, mode := range []string{"transport", "disconnected", "protocol", "success"} {
			t.Run(string(family)+"/"+mode, func(t *testing.T) {
				discover := true
				plc := newTestPLC(false)
				plc.Config.Family, plc.Config.DiscoverTags = family, &discover
				m := NewManager(time.Second)
				m.plcs["p"] = plc
				d := &discoveryDriver{lifecycleDriver: lifecycleDriver{stubDriver: stubDriver{connected: mode != "disconnected"}}}
				switch mode {
				case "transport":
					d.discoveryErr = errors.New("not connected")
				case "protocol", "disconnected":
					d.discoveryErr = errors.New("refused")
				}
				orig := createDriver
				createDriver = func(*config.PLCConfig) (driver.Driver, error) { return d, nil }
				defer func() { createDriver = orig }()
				err := m.connectPLC(plc)
				pccc := config.IsPCCC(plc.Config)
				if pccc && (mode == "transport" || mode == "disconnected") {
					if err == nil || plc.Status != StatusError || plc.reconnectFailures != 1 || !plc.nextReconnect.After(time.Now()) || d.closed.Load() != 1 {
						t.Fatalf("failed connect: %v %+v", err, plc)
					}
					return
				}
				if err != nil || plc.Status != StatusConnected || plc.reconnectFailures != 0 {
					t.Fatalf("connect: %v %+v", err, plc)
				}
				if pccc && mode == "protocol" {
					if !errors.Is(plc.GetDiscoveryError(), d.discoveryErr) || len(plc.Tags) != 0 {
						t.Fatal("protocol error cached or hidden")
					}
					d.discoveryErr = nil
					if err := m.connectPLC(plc); err != nil || d.discoveryCalls != 2 || plc.GetDiscoveryError() != nil {
						t.Fatalf("retry: %v calls=%d", err, d.discoveryCalls)
					}
				} else {
					if len(plc.Tags) != 1 || plc.GetDiscoveryError() != nil {
						t.Fatal("missing cache or unexpected warning")
					}
					if err := m.connectPLC(plc); err != nil || d.discoveryCalls != 1 {
						t.Fatalf("automatic reconnect lost cache: %v", err)
					}
				}
				plc.Programs = []string{"program"}
				if err := m.Disconnect("p"); err != nil {
					t.Fatal(err)
				}
				if pccc && (len(plc.Tags) != 0 || len(plc.Programs) != 0) {
					t.Fatal("user disconnect kept PCCC cache")
				}
				if !pccc && (len(plc.Tags) != 1 || len(plc.Programs) != 1) {
					t.Fatal("non-PCCC cache changed")
				}
			})
		}
	}
}

func TestPCCCManualTagsRefreshAndPoll(t *testing.T) {
	m := NewManager(time.Second)
	plc := newTestPLC(false)
	plc.Config.Family = config.FamilySLC500
	plc.Config.Tags = []config.TagSelection{{Name: "T4:0.ACC", DataType: "INT", Enabled: true}}
	plc.Driver = stubDriver{connected: true, readValues: []*driver.TagValue{{Name: "T4:0.ACC", Value: int16(42), StableValue: int16(42)}}}
	plc.Status = StatusConnected
	m.plcs["p"] = plc
	m.RefreshManualTags("p")
	if !plc.AllowManualTags() || len(plc.GetTags()) != 1 {
		t.Fatal("manual tags unavailable with discovery on")
	}
	newPLCWorker(plc, m, time.Second).poll()
	if value := plc.GetValues()["T4:0.ACC"]; value == nil || value.GoValue() != int16(42) {
		t.Fatalf("poll: %+v", value)
	}
}
