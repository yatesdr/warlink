package www

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/yatesdr/plcio/driver"
	"warlink/api"
	"warlink/config"
	"warlink/engine"
	"warlink/plcman"
)

func tagRequest(method, name, body string) *http.Request {
	r := httptest.NewRequest(method, "/", strings.NewReader(body))
	ctx := chi.NewRouteContext()
	ctx.URLParams.Add("plc", "p")
	ctx.URLParams.Add("tag", url.PathEscape(name))
	return r.WithContext(context.WithValue(r.Context(), chi.RouteCtxKey, ctx))
}

func TestPCCCSessionTags(t *testing.T) {
	for _, family := range []config.PLCFamily{config.FamilySLC500, config.FamilyMicroLogix, config.FamilyPLC5, config.FamilyLogix, config.FamilyMicro800, config.FamilyS7, config.FamilyOmron, config.FamilyBeckhoff} {
		t.Run(string(family), func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.yaml")
			cfg := &config.Config{PollRate: time.Hour, PLCs: []*config.PLCConfig{{Name: "p", Family: family}}}
			eng := engine.New(engine.Config{AppConfig: cfg, ConfigPath: path})
			eng.Start()
			// Broker batchers remain idle until test-process exit: their baseline
			// StopAll replaces channels while the batch goroutine reads them.
			defer eng.GetRuleMgr().Stop()
			defer eng.GetPackMgr().Stop()
			eng.GetPLCMan().Stop() // No background polling or connection attempts in UI tests.
			h := newHandlers(&cfg.Web.UI, eng, eng, nil)
			defer h.eventHub.Stop()
			plc := eng.GetPLCMan().GetPLC("p")
			for _, name := range []string{"N7", "N7:30", "B3:0/5", "F245:5", "T4:0.ACC"} {
				w := httptest.NewRecorder()
				h.handleTagPut(w, tagRequest("PUT", name, `{"enabled":true,"data_type":"INT"}`))
				want := http.StatusOK
				if config.IsPCCC(plc.Config) && name == "N7" {
					want = http.StatusBadRequest
				}
				if w.Code != want {
					t.Fatalf("%s: %d %s", name, w.Code, w.Body)
				}
			}
			w := httptest.NewRecorder()
			h.handleTagPut(w, tagRequest("PUT", "T4:0.ACC", `{"enabled":true,"data_type":"INT","alias":"Timer"}`))
			if w.Code != 200 {
				t.Fatal(w.Body)
			}
			loaded, err := config.Load(path)
			if err != nil {
				t.Fatal(err)
			}
			found := false
			for _, tag := range loaded.PLCs[0].Tags {
				if tag.Name == "T4:0.ACC" && tag.Alias == "Timer" {
					found = true
				}
			}
			if !found {
				t.Fatal("edit did not survive reload")
			}
			m := plcman.NewManager(time.Hour)
			m.LoadFromConfig(loaded)
			reloaded := m.GetPLC("p")
			reloaded.Driver = sessionValueDriver{}
			reloaded.Status = plcman.StatusConnected
			value, err := m.ReadTag("p", "T4:0.ACC")
			if err != nil || value.GoValue() != int16(42) {
				t.Fatalf("poll after reload: %+v %v", value, err)
			}

			if config.IsPCCC(plc.Config) {
				if len(plc.GetTags()) != 4 {
					t.Fatalf("manual refresh: %+v", plc.GetTags())
				}
				for _, handler := range []http.HandlerFunc{h.handleTagRead, h.handleTagUpdate, h.handleTagWrite} {
					w := httptest.NewRecorder()
					handler(w, tagRequest("PATCH", "N7", `{"enabled":true,"writable":true}`))
					if w.Code != 400 {
						t.Fatalf("file action returned %d", w.Code)
					}
				}
			}
			// The open API retains its permissive mutation behavior.
			router, cleanup := api.NewRouter(eng)
			defer cleanup()
			w = httptest.NewRecorder()
			router.ServeHTTP(w, httptest.NewRequest("PATCH", "/p/tags/N7", strings.NewReader(`{"enabled":true,"writable":true}`)))
			if w.Code != http.StatusOK {
				t.Fatalf("open API rejected N7: %d %s", w.Code, w.Body)
			}

		})
	}
}

func TestPCCCFileRowsAndWarning(t *testing.T) {
	cfg := &config.Config{PollRate: time.Hour, PLCs: []*config.PLCConfig{{Name: "p", Family: config.FamilySLC500}}}
	eng := engine.New(engine.Config{AppConfig: cfg, ConfigPath: filepath.Join(t.TempDir(), "config.yaml")})
	eng.Start()
	// Broker batchers remain idle until test-process exit: their baseline
	// StopAll replaces channels while the batch goroutine reads them.
	defer eng.GetRuleMgr().Stop()
	defer eng.GetPackMgr().Stop()
	eng.GetPLCMan().Stop()
	plc := eng.GetPLCMan().GetPLC("p")
	plc.Tags = []driver.TagInfo{{Name: "N7", TypeName: "Integer", Dimensions: []uint32{50}}, {Name: "T4:0.ACC", TypeName: "INT"}}
	plc.DiscoveryError = fmt.Errorf("synthetic directory warning")
	h := newHandlers(&cfg.Web.UI, eng, eng, nil)
	defer h.eventHub.Stop()
	data := h.getRepublisherData()
	if len(data) != 1 || data[0].DiscoveryError != "synthetic directory warning" || !data[0].AllowManualTags {
		t.Fatalf("%+v", data)
	}
	tags := data[0].Sections[0].Tags
	if !tags[0].IsFile || tags[0].Enabled || tags[0].Writable || !strings.Contains(tags[0].TreeDisplay, "50 elements") || tags[1].IsFile || !strings.Contains(tags[1].TreeDisplay, "T4:0.ACC") {
		t.Fatalf("%+v", tags)
	}
	w := httptest.NewRecorder()
	if err := h.tmpl.ExecuteTemplate(w, "republisher_tree.html", map[string]interface{}{"PLCs": data}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(w.Body.String(), "synthetic directory warning") || !strings.Contains(w.Body.String(), "disabled") {
		t.Fatal(w.Body)
	}
}

// The UI round trip uses an in-memory driver; it never opens a connection.
type sessionValueDriver struct{ driver.Driver }

func (sessionValueDriver) IsConnected() bool { return true }
func (sessionValueDriver) Read(req []driver.TagRequest) ([]*driver.TagValue, error) {
	return []*driver.TagValue{{Name: req[0].Name, DataType: 0x89, Value: int16(42)}}, nil
}
