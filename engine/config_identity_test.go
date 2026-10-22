package engine

import (
	"path/filepath"
	"testing"

	"warlink/config"
	"warlink/mqtt"
	"warlink/plcman"
)

func newTestEngine(t *testing.T, cfg *config.Config) *Engine {
	t.Helper()
	e := New(Config{AppConfig: cfg, ConfigPath: filepath.Join(t.TempDir(), "config.yaml")})
	e.plcMan = plcman.NewManager(0)
	e.plcMan.LoadFromConfig(cfg)
	e.mqttMgr = mqtt.NewManager()
	return e
}

// Adding or deleting a PLC must not detach the running manager from the
// config entries of the remaining PLCs.
func TestTagEditsReachPollerAfterPLCCreateAndDelete(t *testing.T) {
	cfg := &config.Config{PLCs: []*config.PLCConfig{
		{Name: "A", Address: "10.0.0.1", Family: "logix"},
		{Name: "B", Address: "10.0.0.2", Family: "logix"},
	}}
	e := newTestEngine(t, cfg)

	if err := e.CreatePLC(PLCCreateRequest{Name: "C", Address: "10.0.0.3", Family: "logix"}); err != nil {
		t.Fatal(err)
	}
	if err := e.DeletePLC("A"); err != nil {
		t.Fatal(err)
	}

	on := true
	for _, name := range []string{"B", "C"} {
		if err := e.UpdateTag(name, "MyTag", TagUpdateRequest{Enabled: &on}); err != nil {
			t.Fatal(err)
		}
		if got := e.plcMan.GetPLC(name).Config; got != cfg.FindPLC(name) {
			t.Fatalf("%s: manager holds a different config entry than the saved config", name)
		}
		if n := len(e.plcMan.GetPLC(name).Config.Tags); n != 1 {
			t.Fatalf("%s: poller sees %d tags, want 1", name, n)
		}
	}
}
