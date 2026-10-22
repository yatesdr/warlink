package tui

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gdamore/tcell/v2"
	"github.com/rivo/tview"
	"github.com/yatesdr/plcio/driver"
	"github.com/yatesdr/plcio/pccc"
	"warlink/config"
	"warlink/engine"
	"warlink/plcman"
)

func TestManualPLCPolicy(t *testing.T) {
	for _, family := range []config.PLCFamily{config.FamilyLogix, config.FamilyMicro800, config.FamilyS7, config.FamilyOmron, config.FamilyBeckhoff, config.FamilySLC500, config.FamilyMicroLogix, config.FamilyPLC5} {
		for _, discover := range []bool{false, true} {
			cfg := &config.PLCConfig{Name: "p", Family: family, DiscoverTags: &discover}
			tab := &BrowserTab{selectedPLC: "p", app: &App{config: &config.Config{PLCs: []*config.PLCConfig{cfg}}}}
			if tab.isManualPLC() != config.ManualTagsAllowed(cfg) {
				t.Fatalf("%s/%v", family, discover)
			}
			if config.IsPCCC(cfg) && (tab.computeShortName("T4:0.ACC") != "T4:0.ACC" || tab.getTypeName(pccc.TypeInteger) != "INT") {
				t.Fatal("PCCC display")
			}
		}
	}
}

func modalForm(t *testing.T, app *App) *tview.Form {
	t.Helper()
	_, modal := app.pages.GetFrontPage()
	return modal.(*tview.Flex).GetItem(1).(*tview.Flex).GetItem(1).(*tview.Form)
}
func clickButton(form *tview.Form, index int) {
	form.GetButton(index).InputHandler()(tcell.NewEventKey(tcell.KeyEnter, 0, tcell.ModNone), func(tview.Primitive) {})
}

func TestPCCCDialogRoundtrip(t *testing.T) {
	for _, family := range []config.PLCFamily{config.FamilySLC500, config.FamilyMicroLogix, config.FamilyPLC5} {
		t.Run(string(family), func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.yaml")
			cfg := &config.Config{PollRate: time.Hour, PLCs: []*config.PLCConfig{{Name: "p", Family: family}}}
			eng := engine.New(engine.Config{AppConfig: cfg, ConfigPath: path})
			eng.Start()
			// Broker batchers remain idle until test-process exit: their baseline
			// StopAll replaces channels while the batch goroutine reads them.
			defer eng.GetRuleMgr().Stop()
			defer eng.GetPackMgr().Stop()
			eng.GetPLCMan().Stop()
			app := &App{app: tview.NewApplication(), pages: tview.NewPages(), config: cfg, engine: eng, manager: eng.GetPLCMan(), statusBar: tview.NewTextView(), currentTab: 1}
			tab := NewBrowserTab(app)
			app.browserTab = tab
			tab.selectedPLC = "p"
			file := &driver.TagInfo{Name: "N7", TypeCode: pccc.TypeInteger, Dimensions: []uint32{50}}
			node := tab.createTagNode(file, false, false)
			tab.treeRoot.AddChild(node)
			tab.tree.SetCurrentNode(node)
			if tab.tree.GetCurrentNode() != node || !strings.Contains(node.GetText(), "50 elements") {
				t.Fatal(node.GetText())
			}
			tab.toggleNodeSelection(node)
			tab.toggleNodeWritable(node)
			tab.showWriteDialog(node)
			if len(cfg.PLCs[0].Tags) != 0 {
				t.Fatal("file row enabled")
			}
			tab.showDetailedTagInfo(node)
			if !strings.Contains(tab.details.GetText(false), "Elements: 50") {
				t.Fatal(tab.details.GetText(false))
			}
			tab.showAddTagDialog()
			form := modalForm(t, app)
			field := form.GetFormItemByLabel("Data Table Address:").(*tview.InputField)
			if field.GetText() != "N7:" {
				t.Fatal(field.GetText())
			}
			idx, name := form.GetFormItemByLabel("Data Type:").(*tview.DropDown).GetCurrentOption()
			if idx != 0 || name != "INT" {
				t.Fatalf("default %d %s", idx, name)
			}
			field.SetText("N7")
			clickButton(form, 0)
			if len(cfg.PLCs[0].Tags) != 0 {
				t.Fatal("invalid address accepted")
			}
			app.pages.RemovePage("error")
			field.SetText("T4:0.ACC")
			clickButton(form, 0)
			if len(cfg.PLCs[0].Tags) != 1 || len(eng.GetPLCMan().GetPLC("p").GetTags()) != 1 {
				t.Fatal("tag not added/refreshed")
			}
			tab.showEditTagDialog(tab.tagNodes["T4:0.ACC"])
			form = modalForm(t, app)
			if form.GetFormItemByLabel("Data Table Address:") == nil {
				t.Fatal("missing PCCC label")
			}
			form.GetFormItemByLabel("Alias:").(*tview.InputField).SetText("Timer")
			clickButton(form, 0)
			loaded, err := config.Load(path)
			if err != nil {
				t.Fatal(err)
			}
			if loaded.PLCs[0].Tags[0].Alias != "Timer" {
				t.Fatal("edit lost")
			}
			m := plcman.NewManager(time.Hour)
			m.LoadFromConfig(loaded)
			plc := m.GetPLC("p")
			plc.Driver = dialogDriver{}
			plc.Status = plcman.StatusConnected
			value, err := m.ReadTag("p", "T4:0.ACC")
			if err != nil || value.GoValue() != int16(42) {
				t.Fatalf("%+v %v", value, err)
			}
		})
	}
}

type dialogDriver struct{ driver.Driver }

func (dialogDriver) IsConnected() bool { return true }
func (dialogDriver) Read(req []driver.TagRequest) ([]*driver.TagValue, error) {
	return []*driver.TagValue{{Name: req[0].Name, DataType: pccc.TypeInteger, Value: int16(42)}}, nil
}
