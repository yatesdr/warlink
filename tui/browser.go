package tui

import (
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/gdamore/tcell/v2"
	"github.com/rivo/tview"

	"github.com/yatesdr/plcio/ads"
	"warlink/config"
	"github.com/yatesdr/plcio/driver"
	"warlink/engine"
	"github.com/yatesdr/plcio/logix"
	"github.com/yatesdr/plcio/omron"
	"github.com/yatesdr/plcio/pccc"
	"warlink/plcman"
	"github.com/yatesdr/plcio/s7"
)

// BrowserTab handles the tag browser tab.
type BrowserTab struct {
	app       *App
	flex      *tview.Flex
	plcSelect *tview.DropDown
	filter    *tview.InputField
	tree      *tview.TreeView
	treeFrame *tview.Frame
	details   *tview.TextView
	statusBar *tview.TextView
	buttonBar *tview.TextView

	selectedPLC          string
	lastPLCOptions       []string              // Track dropdown options to avoid unnecessary updates
	lastConnectionStatus plcman.ConnectionStatus // Track connection status to reload tags on connect
	updatingDropdown     bool                  // True when programmatically updating dropdown
	treeRoot          *tview.TreeNode
	tagNodes          map[string]*tview.TreeNode // Tag name -> tree node for quick lookup
	enabledTags       map[string]bool            // Tag name -> enabled for current PLC
	writableTags      map[string]bool            // Tag name -> writable for current PLC
	ignoredMembers    map[string]map[string]bool // Parent tag -> member name -> ignored for change detection
	filterText        string                     // Current filter text (lowercase)
	isManual          bool                       // True when PLC is in manual mode (no discovery)
	lastManualTagGen  uint64                     // Track ManualTagGen to reload on type resolution
}

// NewBrowserTab creates a new browser tab.
func NewBrowserTab(app *App) *BrowserTab {
	t := &BrowserTab{
		app:            app,
		tagNodes:       make(map[string]*tview.TreeNode),
		enabledTags:    make(map[string]bool),
		writableTags:   make(map[string]bool),
		ignoredMembers: make(map[string]map[string]bool),
	}
	t.setupUI()
	return t
}

func (t *BrowserTab) setupUI() {
	// Button bar
	t.buttonBar = tview.NewTextView().
		SetDynamicColors(true).
		SetTextAlign(tview.AlignCenter)
	t.updateButtonBar()

	// PLC dropdown
	t.plcSelect = tview.NewDropDown().
		SetLabel("PLC: ").
		SetFieldWidth(20)
	ApplyDropDownTheme(t.plcSelect)
	t.plcSelect.SetSelectedFunc(func(text string, index int) {
		t.selectedPLC = text
		t.loadTags()
		t.updateButtonBar() // Update button bar based on PLC type (manual vs discovery)
		// Only change focus if this was a user selection, not programmatic
		if !t.updatingDropdown {
			t.app.app.SetFocus(t.tree)
		}
	})
	t.plcSelect.SetInputCapture(func(event *tcell.EventKey) *tcell.EventKey {
		if event.Key() == tcell.KeyEscape {
			t.app.app.SetFocus(t.tree)
			return nil
		}
		return event
	})

	// Filter input
	t.filter = tview.NewInputField().
		SetLabel("Filter: ").
		SetFieldWidth(30)
	t.filter.SetChangedFunc(func(text string) {
		t.applyFilter(text)
	})
	t.filter.SetInputCapture(func(event *tcell.EventKey) *tcell.EventKey {
		if event.Key() == tcell.KeyEscape || event.Key() == tcell.KeyEnter {
			t.app.app.SetFocus(t.tree)
			return nil
		}
		return event
	})
	ApplyInputFieldTheme(t.filter)

	// Header row
	header := tview.NewFlex().
		AddItem(t.plcSelect, 30, 0, false).
		AddItem(nil, 2, 0, false).
		AddItem(t.filter, 40, 0, false).
		AddItem(nil, 0, 1, false)

	// Tree view for programs/tags
	t.treeRoot = tview.NewTreeNode("Tags").SetColor(CurrentTheme.Accent).
		SetSelectedTextStyle(tcell.StyleDefault.Foreground(CurrentTheme.SelectedText).Background(CurrentTheme.Accent))
	t.tree = tview.NewTreeView().
		SetRoot(t.treeRoot).
		SetCurrentNode(t.treeRoot)

	t.tree.SetSelectedFunc(t.onNodeSelected)
	t.tree.SetInputCapture(t.handleTreeKeys)

	t.treeFrame = tview.NewFrame(t.tree).SetBorders(0, 0, 0, 0, 0, 0)
	t.treeFrame.SetBorder(true).SetTitle(" Programs/Tags ").SetBorderColor(CurrentTheme.Border).SetTitleColor(CurrentTheme.Accent)

	// Details panel
	t.details = tview.NewTextView().
		SetDynamicColors(true).
		SetScrollable(true).
		SetTextColor(CurrentTheme.Text)
	t.details.SetBorder(true).SetTitle(" Tag Details ").SetBorderColor(CurrentTheme.Border).SetTitleColor(CurrentTheme.Accent)
	t.details.SetInputCapture(func(event *tcell.EventKey) *tcell.EventKey {
		if event.Key() == tcell.KeyEscape || event.Key() == tcell.KeyTab {
			t.app.app.SetFocus(t.tree)
			return nil
		}
		return event
	})

	// Content area
	content := tview.NewFlex().
		AddItem(t.treeFrame, 0, 1, true).
		AddItem(t.details, 40, 0, false)

	// Status bar
	t.statusBar = tview.NewTextView().
		SetDynamicColors(true).
		SetTextColor(CurrentTheme.Text)

	// Main layout - buttonBar at top, outside frames
	t.flex = tview.NewFlex().
		SetDirection(tview.FlexRow).
		AddItem(t.buttonBar, 1, 0, false).
		AddItem(header, 1, 0, false).
		AddItem(content, 0, 1, true).
		AddItem(t.statusBar, 1, 0, false)
}

func (t *BrowserTab) handleTreeKeys(event *tcell.EventKey) *tcell.EventKey {
	switch event.Key() {
	case tcell.KeyEnter:
		node := t.tree.GetCurrentNode()
		if node != nil {
			t.onNodeSelected(node)
		}
		return nil
	case tcell.KeyTab:
		// Tab to details panel for scrolling
		t.app.app.SetFocus(t.details)
		return nil
	case tcell.KeyEscape:
		// Return focus to tree from filter/dropdown
		t.app.app.SetFocus(t.tree)
		return nil
	}

	switch event.Rune() {
	case ' ':
		// Toggle selection
		node := t.tree.GetCurrentNode()
		if node != nil {
			t.toggleNodeSelection(node)
		}
		return nil
	case '/':
		// Focus filter input
		t.app.app.SetFocus(t.filter)
		return nil
	case 'p':
		// Focus and open PLC dropdown
		t.app.app.SetFocus(t.plcSelect)
		// Simulate Enter key to open the dropdown (provide setFocus function)
		t.plcSelect.InputHandler()(tcell.NewEventKey(tcell.KeyEnter, 0, tcell.ModNone), func(p tview.Primitive) {
			t.app.app.SetFocus(p)
		})
		return nil
	case 'c':
		// Clear filter
		t.filter.SetText("")
		t.applyFilter("")
		return nil
	case 'd':
		// Show detailed tag info
		node := t.tree.GetCurrentNode()
		if node != nil {
			t.showDetailedTagInfo(node)
		}
		return nil
	case 'w':
		// Toggle writable
		node := t.tree.GetCurrentNode()
		if node != nil {
			t.toggleNodeWritable(node)
		}
		return nil
	case 'W':
		// Write value to tag (only if writable)
		node := t.tree.GetCurrentNode()
		if node != nil {
			t.showWriteDialog(node)
		}
		return nil
	case 'i':
		// Toggle ignore for change detection (for UDT members)
		node := t.tree.GetCurrentNode()
		if node != nil {
			t.toggleNodeIgnore(node)
		}
		return nil
	case 'a':
		// Add manual tag (only for non-discovery PLCs)
		if t.isManualPLC() {
			t.showAddTagDialog()
		}
		return nil
	case 'e':
		// Edit manual tag (only for non-discovery PLCs)
		if t.isManualPLC() {
			node := t.tree.GetCurrentNode()
			if node != nil {
				t.showEditTagDialog(node)
			}
		}
		return nil
	case 'x':
		// Delete manual tag (only for non-discovery PLCs)
		if t.isManualPLC() {
			node := t.tree.GetCurrentNode()
			if node != nil {
				t.deleteManualTag(node)
			}
		}
		return nil
	case 's':
		// Configure services for tag
		node := t.tree.GetCurrentNode()
		if node != nil {
			t.showServicesDialog(node)
		}
		return nil
	}

	return event
}

// getTypeName returns the appropriate type name for a type code based on the current PLC family.
// Each PLC family uses its native type codes for accurate display.
func (t *BrowserTab) getTypeName(typeCode uint16) string {
	cfg := t.app.config.FindPLC(t.selectedPLC)
	if cfg != nil {
		switch cfg.GetFamily() {
		case config.FamilySLC500, config.FamilyMicroLogix, config.FamilyPLC5:
			return pccc.TypeName(typeCode)
		case config.FamilyS7:
			return s7.TypeName(typeCode)
		case config.FamilyBeckhoff:
			return ads.TypeName(typeCode)
		case config.FamilyOmron:
			return omron.TypeName(typeCode)
		}
	}
	return logix.TypeName(typeCode)
}

// computeShortName returns the display name for a tag in the tree.
// Discovery mode: strips to last dot segment (tree hierarchy provides context).
// Manual mode: full name for top-level tags, last dot segment for UDT children.
func (t *BrowserTab) computeShortName(tagName string) string {
	if cfg := t.app.config.FindPLC(t.selectedPLC); cfg != nil && config.IsPCCC(cfg) {
		return tagName
	}
	if !t.isManual {
		if idx := strings.LastIndex(tagName, "."); idx >= 0 {
			return tagName[idx+1:]
		}
		return tagName
	}
	// Manual mode: strip program prefix first
	if strings.HasPrefix(tagName, "Program:") {
		rest := tagName[8:] // len("Program:") == 8
		if idx := strings.Index(rest, "."); idx >= 0 {
			tagName = rest[idx+1:]
		}
	}
	// Strip to last dot segment for UDT children (e.g., "HMI_Edit_Employee.Card_Number" → "Card_Number").
	// Top-level manual tags have no dots, so they keep their full name.
	if idx := strings.LastIndex(tagName, "."); idx >= 0 {
		return tagName[idx+1:]
	}
	return tagName
}

func (t *BrowserTab) onNodeSelected(node *tview.TreeNode) {
	ref := node.GetReference()
	if ref == nil {
		// It's a program/section node - expand/collapse, but not the root
		if node != t.treeRoot {
			node.SetExpanded(!node.IsExpanded())
		}
		return
	}

	// It's a tag node, show details
	tagInfo, ok := ref.(*driver.TagInfo)
	if !ok {
		return
	}

	// Check if this is a UDT that can be expanded
	if logix.IsStructure(tagInfo.TypeCode) {
		// If not yet expanded (no children), try to expand it
		if len(node.GetChildren()) == 0 {
			t.lazyExpandUDT(node, tagInfo)
			// lazyExpandUDT sets expanded=true, don't toggle
		} else {
			// Already has children, just toggle expand/collapse
			node.SetExpanded(!node.IsExpanded())
		}
	}

	t.showTagDetails(tagInfo)
}

// lazyExpandUDT expands a UDT node by fetching its template and adding member children.
// This is done lazily when the user first selects/expands the node.
func (t *BrowserTab) lazyExpandUDT(node *tview.TreeNode, tagInfo *driver.TagInfo) {
	plc := t.app.manager.GetPLC(t.selectedPLC)
	if plc == nil {
		DebugLog("lazyExpandUDT: no PLC for %s", tagInfo.Name)
		return
	}

	client := plc.GetLogixClient()
	if client == nil {
		DebugLog("lazyExpandUDT: no client for %s", tagInfo.Name)
		return
	}

	// Fetch template
	tmpl, err := client.GetTemplate(tagInfo.TypeCode)
	if err != nil {
		DebugLog("lazyExpandUDT: failed to get template for %s: %v", tagInfo.Name, err)
		return
	}

	// Determine base path - for arrays, we need to add [0] to access first element
	basePath := tagInfo.Name

	// Check multiple ways to detect arrays:
	// 1. Dimensions populated from discovery
	// 2. Array bit in type code (0x2000 or 0x4000 for 1D/2D)
	// 3. Tag name ends with "[]" (some PLCs return this notation)
	// 4. Use TagInfo.IsArray() which combines dimensions and type code check
	hasDims := len(tagInfo.Dimensions) > 0
	isArrayType := logix.IsArrayType(tagInfo.TypeCode)
	isArrayBitSet := logix.IsArray(tagInfo.TypeCode) // Check 0x2000 bit specifically
	nameHasBrackets := strings.HasSuffix(tagInfo.Name, "[]")
	isArray := hasDims || isArrayType || isArrayBitSet || nameHasBrackets

	DebugLog("lazyExpandUDT: %s - hasDims=%v, isArrayType=%v, isArrayBit=%v, nameBrackets=%v, typeCode=0x%04X, dims=%v",
		tagInfo.Name, hasDims, isArrayType, isArrayBitSet, nameHasBrackets, tagInfo.TypeCode, tagInfo.Dimensions)

	if isArray {
		// For array UDTs, show members of first element by default
		// Remove trailing [] if present, then add [0]
		basePath = strings.TrimSuffix(tagInfo.Name, "[]") + "[0]"
		DebugLog("lazyExpandUDT: %s is an array, using base path %s", tagInfo.Name, basePath)
	}

	// Add member nodes
	addedCount := 0
	for _, member := range tmpl.Members {
		if member.Hidden || member.Name == "" {
			continue
		}

		memberPath := basePath + "." + member.Name

		// Create synthetic TagInfo for member, including array dimensions from template
		dims := make([]uint32, len(member.ArrayDims))
		for i, d := range member.ArrayDims {
			dims[i] = uint32(d)
		}
		memberInfo := &driver.TagInfo{
			Name:       memberPath,
			TypeCode:   member.Type,
			Dimensions: dims,
		}

		enabled := t.enabledTags[memberPath]
		writable := t.writableTags[memberPath]
		memberNode := t.createTagNode(memberInfo, enabled, writable)

		node.AddChild(memberNode)
		t.tagNodes[memberPath] = memberNode
		addedCount++
	}

	DebugLog("lazyExpandUDT: expanded %s with %d visible members", tagInfo.Name, addedCount)

	// Force the node to be expanded to show children
	node.SetExpanded(true)
}

func (t *BrowserTab) toggleNodeSelection(node *tview.TreeNode) {
	ref := node.GetReference()
	if ref == nil {
		return
	}

	tagInfo, ok := ref.(*driver.TagInfo)
	if !ok {
		return
	}

	if t.isFileRow(tagInfo.Name) {
		return
	}
	tagName := tagInfo.Name

	// Track previous state to detect enable transition
	wasEnabled := t.enabledTags[tagName]

	// Toggle enabled state
	t.enabledTags[tagName] = !t.enabledTags[tagName]
	enabled := t.enabledTags[tagName]
	writable := t.writableTags[tagName]

	// Update node text
	t.updateNodeText(node, tagInfo, enabled, writable)

	// Update config
	t.updateConfigTag(tagName, enabled, writable)

	// If tag was just enabled and it's a UDT, auto-populate ignore list with volatile members
	if enabled && !wasEnabled && logix.IsStructure(tagInfo.TypeCode) {
		t.autoPopulateIgnoreList(tagName, tagInfo.TypeCode)
	}

	// If tag was just enabled, force publish its current value immediately
	if enabled && !wasEnabled && t.selectedPLC != "" {
		go t.app.engine.ForcePublishTag(t.selectedPLC, tagName)
	}

	// Update status
	t.updateStatus()
}

// autoPopulateIgnoreList automatically adds volatile members to the ignore list
// when a UDT tag is first enabled. Volatile members include timers, timestamps,
// and time-related types that change frequently and would cause unnecessary republishing.
func (t *BrowserTab) autoPopulateIgnoreList(tagName string, typeCode uint16) {
	plc := t.app.manager.GetPLC(t.selectedPLC)
	if plc == nil {
		return
	}

	client := plc.GetLogixClient()
	if client == nil {
		return
	}

	// Fetch the template for this UDT
	tmpl, err := client.GetTemplate(typeCode)
	if err != nil {
		DebugLog("autoPopulateIgnoreList: failed to get template for %s: %v", tagName, err)
		return
	}

	// Find volatile members
	var volatileMembers []string
	for _, member := range tmpl.Members {
		if member.Hidden || member.Name == "" {
			continue
		}

		// Check if member type is volatile (time-related)
		memberTypeName := logix.TypeName(member.Type)
		if logix.IsVolatileTypeName(memberTypeName) {
			volatileMembers = append(volatileMembers, member.Name)
		}

		// Also check if the template name indicates a volatile type (for nested UDTs)
		if member.IsStructure() {
			// Try to get the nested template name
			nestedTmpl, err := client.GetTemplate(member.Type)
			if err == nil && logix.IsVolatileTypeName(nestedTmpl.Name) {
				volatileMembers = append(volatileMembers, member.Name)
			}
		}
	}

	if len(volatileMembers) == 0 {
		return
	}

	// Add volatile members to the ignore list via engine
	if err := t.app.engine.UpdateTag(t.selectedPLC, tagName, engine.TagUpdateRequest{
		AddIgnore: volatileMembers,
	}); err != nil {
		return
	}

	// Update local tracking
	for _, memberName := range volatileMembers {
		if t.ignoredMembers[tagName] == nil {
			t.ignoredMembers[tagName] = make(map[string]bool)
		}
		t.ignoredMembers[tagName][memberName] = true
	}

	// Notify user
	if len(volatileMembers) == 1 {
		t.app.setStatus(fmt.Sprintf("Auto-ignored volatile member: %s", volatileMembers[0]))
	} else {
		t.app.setStatus(fmt.Sprintf("Auto-ignored %d volatile members (timers, timestamps)", len(volatileMembers)))
	}
}

func (t *BrowserTab) toggleNodeWritable(node *tview.TreeNode) {
	ref := node.GetReference()
	if ref == nil {
		return
	}

	tagInfo, ok := ref.(*driver.TagInfo)
	if !ok {
		return
	}

	if t.isFileRow(tagInfo.Name) {
		return
	}
	tagName := tagInfo.Name

	// Toggle writable state
	t.writableTags[tagName] = !t.writableTags[tagName]
	enabled := t.enabledTags[tagName]
	writable := t.writableTags[tagName]

	// Update node text
	t.updateNodeText(node, tagInfo, enabled, writable)

	// Update config
	t.updateConfigTag(tagName, enabled, writable)

	// Update status
	t.updateStatus()
}

// toggleNodeIgnore toggles the ignore status for a UDT member.
// This affects change detection - ignored members won't trigger republishing.
func (t *BrowserTab) toggleNodeIgnore(node *tview.TreeNode) {
	ref := node.GetReference()
	if ref == nil {
		return
	}

	tagInfo, ok := ref.(*driver.TagInfo)
	if !ok {
		return
	}

	tagPath := tagInfo.Name

	// Find the parent tag and member name
	parentTag, memberName := t.findParentTagAndMember(tagPath)
	if parentTag == "" || memberName == "" {
		// Not a UDT member or no parent tag configured
		t.app.setStatus("Cannot toggle ignore: tag is not a UDT member")
		return
	}

	// Check current ignore state from local tracking
	wasIgnored := false
	if t.ignoredMembers[parentTag] != nil {
		wasIgnored = t.ignoredMembers[parentTag][memberName]
	}

	// Toggle via engine
	var req engine.TagUpdateRequest
	if wasIgnored {
		req.RemoveIgnore = []string{memberName}
	} else {
		req.AddIgnore = []string{memberName}
	}
	if err := t.app.engine.UpdateTag(t.selectedPLC, parentTag, req); err != nil {
		t.app.setStatus("Enable the parent tag first to configure ignore list")
		return
	}

	// Update local tracking
	if t.ignoredMembers[parentTag] == nil {
		t.ignoredMembers[parentTag] = make(map[string]bool)
	}
	t.ignoredMembers[parentTag][memberName] = !wasIgnored

	// Update node text
	enabled := t.enabledTags[tagPath]
	writable := t.writableTags[tagPath]
	t.updateNodeText(node, tagInfo, enabled, writable)

	// Status message
	if wasIgnored {
		t.app.setStatus(fmt.Sprintf("Changes to %s will now be published", memberName))
	} else {
		t.app.setStatus(fmt.Sprintf("Changes to %s will be ignored", memberName))
	}
}

// findParentTagAndMember finds the configured parent tag and the relative member path.
// For "Robot1.Position.Timestamp", if "Robot1" is configured, returns ("Robot1", "Position.Timestamp").
// Returns ("", "") if no parent tag is configured or if this is not a member path.
func (t *BrowserTab) findParentTagAndMember(tagPath string) (string, string) {
	// Check if this looks like a UDT member path (contains a dot)
	dotIdx := strings.Index(tagPath, ".")
	if dotIdx < 0 {
		return "", ""
	}

	cfg := t.app.config.FindPLC(t.selectedPLC)
	if cfg == nil {
		return "", ""
	}

	// Try progressively shorter prefixes to find the configured parent tag
	// For "Robot1.Position.Timestamp", try:
	//   1. "Robot1.Position" (member would be "Timestamp")
	//   2. "Robot1" (member would be "Position.Timestamp")
	parts := strings.Split(tagPath, ".")
	for i := len(parts) - 1; i > 0; i-- {
		candidate := strings.Join(parts[:i], ".")
		for _, sel := range cfg.Tags {
			if sel.Name == candidate {
				memberName := strings.Join(parts[i:], ".")
				return candidate, memberName
			}
		}
	}

	return "", ""
}

// isMemberIgnored checks if a member is in the ignore list for change detection.
func (t *BrowserTab) isMemberIgnored(tagPath string) bool {
	parentTag, memberName := t.findParentTagAndMember(tagPath)
	if parentTag == "" || memberName == "" {
		return false
	}

	// Check local cache first
	if ignored, ok := t.ignoredMembers[parentTag][memberName]; ok {
		return ignored
	}

	// Check config
	cfg := t.app.config.FindPLC(t.selectedPLC)
	if cfg == nil {
		return false
	}

	for _, sel := range cfg.Tags {
		if sel.Name == parentTag {
			return sel.ShouldIgnoreMember(memberName)
		}
	}

	return false
}

func (t *BrowserTab) updateNodeText(node *tview.TreeNode, tag *driver.TagInfo, enabled, writable bool) {
	checkbox := GetCheckboxUnchecked()
	if enabled {
		checkbox = GetCheckboxChecked()
	}

	th := CurrentTheme

	// Writable indicator
	writeIndicator := ""
	if writable {
		writeIndicator = th.TagWritable + "W" + th.TagReset + " "
	}

	// Ignore indicator (for UDT members)
	ignoreIndicator := ""
	if t.isMemberIgnored(tag.Name) {
		ignoreIndicator = th.TagError + "I" + th.TagReset + " "
	}

	// UDT expandable indicator
	udtIndicator := ""
	if logix.IsStructure(tag.TypeCode) {
		udtIndicator = th.TagAccent + GetTreeCollapsed() + th.TagReset
	}

	typeName := t.getTypeName(tag.TypeCode)
	if t.isFileRow(tag.Name) {
		checkbox, writeIndicator, udtIndicator = "", "", ""
		if len(tag.Dimensions) > 0 {
			typeName += fmt.Sprintf(" [%d elements]", tag.Dimensions[0])
		}
	}
	shortName := t.computeShortName(tag.Name)

	// For address-based PLCs (S7, Omron FINS), show alias or memloc as name, with (memloc) type
	cfg := t.app.config.FindPLC(t.selectedPLC)
	if cfg != nil {
		family := cfg.GetFamily()
		if family == config.FamilyS7 || (family == config.FamilyOmron && cfg.IsOmronFINS()) {
			// Look up the alias for this tag
			alias := ""
			for _, sel := range cfg.Tags {
				if sel.Name == tag.Name {
					alias = sel.Alias
					break
				}
			}
			// Use alias if set, otherwise use full memloc as name
			if alias != "" {
				shortName = alias
			} else {
				shortName = tag.Name
			}
			// Always show (memloc) type format
			typeName = fmt.Sprintf("(%s) %s", tag.Name, typeName)
		}
	}

	var text string
	if enabled {
		// Bold text for enabled items using [::b] inline formatting
		text = fmt.Sprintf("[::b]%s %s%s%s%s[::-]  %s%s%s", checkbox, udtIndicator, ignoreIndicator, writeIndicator, shortName, th.TagTextDim, typeName, th.TagReset)
		node.SetColor(th.Secondary) // Theme secondary color for publishing items
		// When selected/hovered: SelectedText on success color background
		node.SetSelectedTextStyle(tcell.StyleDefault.Foreground(th.SelectedText).Background(th.Success).Bold(true))
	} else {
		// Don't use inline color tags - let node.SetColor handle it
		// This allows proper color inversion when the node is selected
		text = fmt.Sprintf("%s %s%s%s%s  %s", checkbox, udtIndicator, ignoreIndicator, writeIndicator, shortName, typeName)
		node.SetColor(th.Text) // Theme text color for non-publishing items
		// When selected/hovered: SelectedText on dim background
		node.SetSelectedTextStyle(tcell.StyleDefault.Foreground(th.SelectedText).Background(th.TextDim))
	}
	node.SetText(text)
}

func (t *BrowserTab) updateConfigTag(tagName string, enabled, writable bool) {
	t.app.engine.UpdateTag(t.selectedPLC, tagName, engine.TagUpdateRequest{
		Enabled:  &enabled,
		Writable: &writable,
	})
}

func (t *BrowserTab) showWriteDialog(node *tview.TreeNode) {
	ref := node.GetReference()
	if ref == nil {
		return
	}

	tagInfo, ok := ref.(*driver.TagInfo)
	if !ok {
		return
	}

	if t.isFileRow(tagInfo.Name) {
		return
	}
	tagName := tagInfo.Name

	// Check if tag is writable
	if !t.writableTags[tagName] {
		t.app.showError("Not Writable", "Tag must be marked writable first.\nPress 'w' to toggle writable flag.")
		return
	}

	// Get current value
	var currentValue string
	plc := t.app.manager.GetPLC(t.selectedPLC)
	if plc != nil {
		values := plc.GetValues()
		if val, ok := values[tagName]; ok && val != nil && val.Error == nil {
			currentValue = formatValue(val.GoValue())
		}
	}

	th := CurrentTheme
	pageName := "write-dialog"

	// Create write form
	form := tview.NewForm()
	ApplyFormTheme(form)
	form.SetBorder(true)
	form.SetTitle(fmt.Sprintf(" Write: %s ", tagName))
	form.SetTitleColor(th.Accent)
	form.SetBorderColor(th.Border)

	// Show current value as label, input for new value
	form.AddInputField("Current:", currentValue, 30, nil, nil)
	form.GetFormItemByLabel("Current:").(*tview.InputField).SetDisabled(true)
	form.AddInputField("New Value:", "", 30, nil, nil)

	closeDialog := func() {
		t.app.pages.RemovePage(pageName)
		t.app.app.SetFocus(t.tree)
	}

	form.AddButton("Write", func() {
		newValue := form.GetFormItemByLabel("New Value:").(*tview.InputField).GetText()
		if newValue == "" {
			return
		}

		// Parse value - supports scalars, arrays, and strings
		var writeValue interface{}
		trimmed := strings.TrimSpace(newValue)

		// Arrays must start with [ to avoid confusion with strings containing spaces
		if strings.HasPrefix(trimmed, "[") {
			arrayVal, err := parseArrayValue(trimmed)
			if err != nil {
				t.app.setStatus(fmt.Sprintf("Invalid array: %s", err))
				return
			}
			writeValue = arrayVal
		} else {
			// Try boolean first (true/false)
			lower := strings.ToLower(trimmed)
			if lower == "true" {
				writeValue = true
			} else if lower == "false" {
				writeValue = false
			} else if v, err := strconv.ParseInt(trimmed, 0, 64); err == nil {
				// Try integer (handles hex with 0x prefix)
				// Use int32 for values that fit, since DINT is more common than LINT
				if v >= -2147483648 && v <= 2147483647 {
					writeValue = int32(v)
				} else {
					writeValue = v
				}
			} else if f, err := strconv.ParseFloat(trimmed, 64); err == nil {
				// Try float - use float32 since REAL is more common than LREAL
				if f >= -3.4e38 && f <= 3.4e38 {
					writeValue = float32(f)
				} else {
					writeValue = f
				}
			} else {
				// Treat as string
				writeValue = trimmed
			}
		}

		// Perform write synchronously - goroutines seem to cause issues in PTY mode
		// The write should be quick (just network I/O)
		plcName := t.selectedPLC
		err := t.app.manager.WriteTag(plcName, tagName, writeValue)

		// Close dialog after write completes
		t.app.pages.RemovePage(pageName)
		t.app.app.SetFocus(t.tree)

		if err != nil {
			t.app.setStatus(fmt.Sprintf("Write failed: %v", err))
		} else {
			t.app.setStatus(fmt.Sprintf("Wrote %v to %s", writeValue, tagName))
		}
	})

	form.AddButton("Cancel", closeDialog)
	form.SetCancelFunc(closeDialog)

	// Center the form in a modal
	modal := tview.NewFlex().
		AddItem(nil, 0, 1, false).
		AddItem(tview.NewFlex().SetDirection(tview.FlexRow).
			AddItem(nil, 0, 1, false).
			AddItem(form, 9, 1, true).
			AddItem(nil, 0, 1, false), 45, 1, true).
		AddItem(nil, 0, 1, false)

	t.app.pages.AddPage(pageName, modal, true, true)
	t.app.app.SetFocus(form)
}

func (t *BrowserTab) showTagDetails(tag *driver.TagInfo) {
	th := CurrentTheme
	var sb strings.Builder

	sb.WriteString(th.Label("Name", tag.Name) + "\n")
	sb.WriteString(th.Label("Type", t.getTypeName(tag.TypeCode)) + "\n")
	if t.isFileRow(tag.Name) {
		if len(tag.Dimensions) > 0 {
			sb.WriteString(fmt.Sprintf("Elements: %d\n", tag.Dimensions[0]))
		}
		sb.WriteString("Press a to add an element address.\n")
		t.details.SetText(sb.String())
		return
	}

	// Get current value if available
	plc := t.app.manager.GetPLC(t.selectedPLC)
	if plc != nil {
		values := plc.GetValues()
		if val, ok := values[tag.Name]; ok {
			if val.Error != nil {
				sb.WriteString(th.TagAccent + "Value:" + th.TagError + " " + val.Error.Error() + th.TagReset + "\n")
			} else {
				sb.WriteString(th.Label("Value", formatValue(val.GoValue())) + "\n")
			}
		}
	}

	// Show alias if set
	cfg := t.app.config.FindPLC(t.selectedPLC)
	if cfg != nil {
		for _, sel := range cfg.Tags {
			if sel.Name == tag.Name && sel.Alias != "" {
				sb.WriteString(th.Label("Alias", sel.Alias) + "\n")
				break
			}
		}
	}

	// Dimensions
	if len(tag.Dimensions) > 0 {
		dims := make([]string, len(tag.Dimensions))
		for i, d := range tag.Dimensions {
			dims[i] = fmt.Sprintf("%d", d)
		}
		sb.WriteString(th.Label("Dimensions", "["+strings.Join(dims, ",")+"]") + "\n")
	}

	enabled := t.enabledTags[tag.Name]
	writable := t.writableTags[tag.Name]
	if enabled {
		// Get enabled services for this tag
		services := []string{"REST", "MQTT", "Kafka", "Valkey"} // default all
		if cfg != nil {
			for _, sel := range cfg.Tags {
				if sel.Name == tag.Name {
					services = sel.GetEnabledServices()
					break
				}
			}
		}
		if len(services) == 0 {
			sb.WriteString("\n" + th.Dim(GetCheckboxChecked()+" Publishing disabled (no services)"))
		} else if len(services) == 4 {
			sb.WriteString("\n" + th.SuccessText(GetCheckboxChecked()+" Publishing to all services"))
		} else {
			sb.WriteString("\n" + th.SuccessText(GetCheckboxChecked()+" Publishing to "+strings.Join(services, ", ")))
		}
	} else {
		sb.WriteString("\n" + th.Dim(GetCheckboxUnchecked()+" Not publishing"))
	}

	if writable {
		sb.WriteString("\n" + th.ErrorText("W Writable"))
	} else {
		sb.WriteString("\n" + th.Dim("  Read-only"))
	}

	// Show ignore list for UDT tags
	if enabled && logix.IsStructure(tag.TypeCode) {
		if cfg != nil {
			for _, sel := range cfg.Tags {
				if sel.Name == tag.Name && len(sel.IgnoreChanges) > 0 {
					sb.WriteString("\n\n" + th.ErrorText("I Ignored for changes:"))
					for _, member := range sel.IgnoreChanges {
						sb.WriteString("\n  - " + member)
					}
					break
				}
			}
		}
	}

	// Show if this member is ignored (for UDT member nodes)
	if t.isMemberIgnored(tag.Name) {
		sb.WriteString("\n" + th.ErrorText("I Ignored for change detection"))
	}

	sb.WriteString("\n\n" + th.TagPrimary + "Space" + th.TagText + " toggle  " +
		th.TagPrimary + "w" + th.TagText + " writable  " +
		th.TagPrimary + "i" + th.TagText + " ignore  " +
		th.TagPrimary + "d" + th.TagText + " details" + th.TagReset)

	t.details.SetText(sb.String())
}

func (t *BrowserTab) showDetailedTagInfo(node *tview.TreeNode) {
	ref := node.GetReference()
	if ref == nil {
		return
	}

	tagInfo, ok := ref.(*driver.TagInfo)
	if !ok {
		return
	}

	if t.isFileRow(tagInfo.Name) {
		t.showTagDetails(tagInfo)
		return
	}

	th := CurrentTheme
	// Bold accent tag: insert ::b before the closing ]
	boldAccent := th.TagAccent[:len(th.TagAccent)-1] + "::b]"

	// Show immediate feedback
	var sb strings.Builder
	sb.WriteString(boldAccent + "Tag Information[-::-]\n")
	sb.WriteString("─────────────────────────────\n")
	sb.WriteString(th.Label("Name", tagInfo.Name) + "\n")
	sb.WriteString(fmt.Sprintf("%sType:%s %s (0x%04X)\n", th.TagAccent, th.TagReset, t.getTypeName(tagInfo.TypeCode), tagInfo.TypeCode))
	sb.WriteString(fmt.Sprintf("%sInstance:%s %d\n", th.TagAccent, th.TagReset, tagInfo.Instance))

	// Dimensions
	if len(tagInfo.Dimensions) > 0 {
		dims := make([]string, len(tagInfo.Dimensions))
		for i, d := range tagInfo.Dimensions {
			dims[i] = fmt.Sprintf("%d", d)
		}
		sb.WriteString(fmt.Sprintf("%sDimensions:%s [%s]\n", th.TagAccent, th.TagReset, strings.Join(dims, ", ")))
	} else {
		sb.WriteString(fmt.Sprintf("%sDimensions:%s scalar\n", th.TagAccent, th.TagReset))
	}

	sb.WriteString("\n" + boldAccent + "Live Value[-::-]\n")
	sb.WriteString("─────────────────────────────\n")
	sb.WriteString(th.Dim("Reading from PLC...") + "\n")
	t.details.SetText(sb.String())

	// Read from PLC in background goroutine
	plcName := t.selectedPLC
	tagName := tagInfo.Name
	tagTypeCode := tagInfo.TypeCode
	tagInstance := tagInfo.Instance
	tagDimensions := tagInfo.Dimensions

	// Get PLC family for type-specific handling
	var plcFamily config.PLCFamily
	if cfg := t.app.config.FindPLC(t.selectedPLC); cfg != nil {
		plcFamily = cfg.GetFamily()
	}

	go func() {
		th := CurrentTheme
		boldAccent := th.TagAccent[:len(th.TagAccent)-1] + "::b]"
		plc := t.app.manager.GetPLC(plcName)
		if plc == nil {
			t.app.QueueUpdateDraw(func() {
				t.details.SetText(sb.String() + "\n" + th.ErrorText("PLC not available") + "\n")
			})
			return
		}

		// For array types, show array info (dimensions come from tag list discovery)
		// Use family-specific type functions
		var arrayDebugInfo string
		var isArrayType, isStruct bool
		var baseType uint16
		var baseTypeName string
		var elemSize uint32

		switch plcFamily {
		case config.FamilyOmron:
			isArrayType = omron.IsArray(tagTypeCode)
			isStruct = false // Omron FINS doesn't have structured types like Logix
			baseType = omron.BaseType(tagTypeCode)
			baseTypeName = omron.TypeName(baseType)
			elemSize = uint32(omron.TypeSize(baseType))
		case config.FamilyS7:
			isArrayType = s7.IsArray(tagTypeCode)
			isStruct = false
			baseType = s7.BaseType(tagTypeCode)
			baseTypeName = s7.TypeName(baseType)
			elemSize = uint32(s7.TypeSize(baseType))
		case config.FamilyBeckhoff:
			isArrayType = ads.IsArray(tagTypeCode)
			isStruct = false
			baseType = ads.BaseType(tagTypeCode)
			baseTypeName = ads.TypeName(baseType)
			elemSize = uint32(ads.TypeSize(baseType))
		default:
			isArrayType = logix.IsArrayType(tagTypeCode)
			isStruct = logix.IsStructure(tagTypeCode)
			baseType = logix.BaseType(tagTypeCode)
			baseTypeName = logix.TypeName(baseType)
			if client := plc.GetLogixClient(); client != nil {
				elemSize = client.GetElementSize(tagTypeCode)
			} else {
				elemSize = uint32(logix.TypeSize(baseType))
			}
		}

		if isArrayType || isStruct {
			var debugSb strings.Builder
			if isArrayType {
				debugSb.WriteString("\n" + boldAccent + "Array Info[-::-]\n")
			} else {
				debugSb.WriteString("\n" + boldAccent + "Type Info[-::-]\n")
			}
			debugSb.WriteString("─────────────────────────────\n")
			debugSb.WriteString(fmt.Sprintf("%sBase Type:%s %s\n", th.TagAccent, th.TagReset, baseTypeName))

			// For Logix structures, show template ID
			if isStruct && (plcFamily == config.FamilyLogix || plcFamily == config.FamilyMicro800) {
				templateID := logix.TemplateID(tagTypeCode)
				debugSb.WriteString(fmt.Sprintf("%sTemplate ID:%s %d (0x%04X)\n", th.TagAccent, th.TagReset, templateID, templateID))
			}

			debugSb.WriteString(fmt.Sprintf("%sElement Size:%s %d bytes\n", th.TagAccent, th.TagReset, elemSize))
			arrayDebugInfo = debugSb.String()
		}

		// Calculate element count from dimensions
		var elemCount uint16 = 1
		for _, d := range tagDimensions {
			if d > 0 {
				elemCount *= uint16(d)
			}
		}

		// Try to read the tag directly, using count for arrays
		var val *plcman.TagValue
		var err error
		if elemCount > 1 {
			val, err = t.app.manager.ReadTagWithCount(plcName, tagName, elemCount)
		} else {
			val, err = t.app.manager.ReadTag(plcName, tagName)
		}

		t.app.QueueUpdateDraw(func() {
			var result strings.Builder

			// Rebuild header
			result.WriteString(boldAccent + "Tag Information[-::-]\n")
			result.WriteString("─────────────────────────────\n")
			result.WriteString(th.Label("Name", tagName) + "\n")
			result.WriteString(fmt.Sprintf("%sType:%s %s (0x%04X)\n", th.TagAccent, th.TagReset, t.getTypeName(tagTypeCode), tagTypeCode))
			result.WriteString(fmt.Sprintf("%sInstance:%s %d\n", th.TagAccent, th.TagReset, tagInstance))

			if len(tagDimensions) > 0 {
				dims := make([]string, len(tagDimensions))
				for i, d := range tagDimensions {
					dims[i] = fmt.Sprintf("%d", d)
				}
				result.WriteString(fmt.Sprintf("%sDimensions:%s [%s]\n", th.TagAccent, th.TagReset, strings.Join(dims, ", ")))
			} else {
				result.WriteString(fmt.Sprintf("%sDimensions:%s scalar\n", th.TagAccent, th.TagReset))
			}

			// Add array debug info if available
			if arrayDebugInfo != "" {
				result.WriteString(arrayDebugInfo)
			}

			result.WriteString("\n" + boldAccent + "Live Value[-::-]\n")
			result.WriteString("─────────────────────────────\n")

			if err != nil {
				result.WriteString(fmt.Sprintf("%sRead error:%s %v\n", th.TagError, th.TagReset, err))
				t.details.SetText(result.String())
				return
			}

			if val == nil {
				result.WriteString(th.Dim("No value returned") + "\n")
				t.details.SetText(result.String())
				return
			}

			if val.Error != nil {
				result.WriteString(fmt.Sprintf("%sTag error:%s %v\n", th.TagError, th.TagReset, val.Error))
				t.details.SetText(result.String())
				return
			}

			// Display value
			result.WriteString(th.Label("Value", formatValue(val.GoValue())) + "\n")
			result.WriteString(fmt.Sprintf("%sData Type:%s %s (0x%04X)\n", th.TagAccent, th.TagReset, t.getTypeName(val.DataType), val.DataType))
			result.WriteString(fmt.Sprintf("%sSize:%s %d bytes\n", th.TagAccent, th.TagReset, len(val.Bytes)))

			// Raw bytes hex dump
			result.WriteString("\n" + boldAccent + "Raw Bytes[-::-]\n")
			result.WriteString("─────────────────────────────\n")

			if len(val.Bytes) > 0 {
				// Hex dump with offset
				for i := 0; i < len(val.Bytes); i += 16 {
					// Offset
					result.WriteString(fmt.Sprintf("%s%04X:%s ", th.TagTextDim, i, th.TagReset))

					// Hex bytes
					for j := 0; j < 16; j++ {
						if i+j < len(val.Bytes) {
							result.WriteString(fmt.Sprintf("%02X ", val.Bytes[i+j]))
						} else {
							result.WriteString("   ")
						}
						if j == 7 {
							result.WriteString(" ")
						}
					}

					// ASCII representation
					result.WriteString(" " + th.TagTextDim + "|")
					for j := 0; j < 16 && i+j < len(val.Bytes); j++ {
						b := val.Bytes[i+j]
						if b >= 32 && b < 127 {
							result.WriteString(string(b))
						} else {
							result.WriteString(".")
						}
					}
					result.WriteString("|" + th.TagReset + "\n")

					// Limit display to prevent huge outputs
					if i >= 256 {
						result.WriteString(th.Dim(fmt.Sprintf("... (%d more bytes)", len(val.Bytes)-i-16)) + "\n")
						break
					}
				}
			} else {
				result.WriteString(th.Dim("No data") + "\n")
			}

			t.details.SetText(result.String())
		})
	}()
}

func (t *BrowserTab) updateStatus() {
	th := CurrentTheme
	count := 0
	for _, enabled := range t.enabledTags {
		if enabled {
			count++
		}
	}

	// Check PLC connection status
	statusPrefix := ""
	if t.selectedPLC != "" {
		plc := t.app.manager.GetPLC(t.selectedPLC)
		if plc == nil || plc.GetStatus() != plcman.StatusConnected {
			statusPrefix = th.ErrorText("OFFLINE") + " | "
		}
	}

	t.statusBar.SetText(fmt.Sprintf(" %s%d tags selected for publishing", statusPrefix, count))
}

func (t *BrowserTab) updateButtonBar() {
	th := CurrentTheme
	buttonText := " " + th.TagHotkey + "/" + th.TagActionText + " filter  " +
		th.TagHotkey + "c" + th.TagActionText + "lear  " +
		th.TagHotkey + "p" + th.TagActionText + "lc  " +
		th.TagHotkey + "Space" + th.TagActionText + " toggle  " +
		th.TagHotkey + "s" + th.TagActionText + "ervices  " +
		th.TagHotkey + "w" + th.TagActionText + "ritable  " +
		th.TagHotkey + "i" + th.TagActionText + "gnore  " +
		th.TagHotkey + "d" + th.TagActionText + "etails"

	// Add manual tag keys for non-discovery PLCs
	if t.isManualPLC() {
		buttonText += "  " + th.TagHotkey + "a" + th.TagActionText + "dd  " +
			th.TagHotkey + "e" + th.TagActionText + "dit  " +
			th.TagHotkey + "x" + th.TagActionText + " delete"
	}

	buttonText += "  " + th.TagActionText + "│  " +
		th.TagHotkey + "?" + th.TagActionText + " help " + th.TagReset
	t.buttonBar.SetText(buttonText)
}

// GetPrimitive returns the main primitive for this tab.
func (t *BrowserTab) GetPrimitive() tview.Primitive {
	return t.flex
}

// GetFocusable returns the element that should receive focus.
func (t *BrowserTab) GetFocusable() tview.Primitive {
	return t.tree
}

// RefreshTheme updates theme-dependent UI elements.
func (t *BrowserTab) RefreshTheme() {
	t.updateButtonBar()
	t.updateStatus()
	th := CurrentTheme
	t.treeFrame.SetBorderColor(th.Border).SetTitleColor(th.Accent)
	t.details.SetBorderColor(th.Border).SetTitleColor(th.Accent)
	t.details.SetTextColor(th.Text)
	t.statusBar.SetTextColor(th.Text)
	// Update form field colors
	ApplyDropDownTheme(t.plcSelect)
	ApplyInputFieldTheme(t.filter)
	ApplyTreeViewTheme(t.tree)
	// Update tree root color
	t.treeRoot.SetColor(th.Accent).SetSelectedTextStyle(tcell.StyleDefault.Foreground(th.SelectedText).Background(th.Accent))
	t.loadTagsPreserveState() // Refresh tree nodes with new theme colors
}

// ReloadConfigState reloads the enabled/writable/ignored state from config.
// This is called when config changes from another session (SSH or web UI).
// Updates changed nodes in-place to avoid rebuilding the tree, which would
// reset cursor position and lose expanded UDT state.
func (t *BrowserTab) ReloadConfigState() {
	if t.selectedPLC == "" {
		return
	}

	// Lock config during read to prevent races with HTTP handler writes
	t.app.config.Lock()
	cfg := t.app.config.FindPLC(t.selectedPLC)
	if cfg == nil {
		t.app.config.Unlock()
		return
	}

	// Track which tags changed and whether their ignore lists changed
	type tagChange struct {
		name          string
		ignoreChanged bool
	}
	var changes []tagChange

	for _, sel := range cfg.Tags {
		tagChanged := false
		ignoreChanged := false

		if t.enabledTags[sel.Name] != sel.Enabled {
			t.enabledTags[sel.Name] = sel.Enabled
			tagChanged = true
		}
		if t.writableTags[sel.Name] != sel.Writable {
			t.writableTags[sel.Name] = sel.Writable
			tagChanged = true
		}

		// Sync ignore list (detect both additions and removals)
		desiredIgnored := make(map[string]bool, len(sel.IgnoreChanges))
		for _, member := range sel.IgnoreChanges {
			desiredIgnored[member] = true
		}
		currentIgnored := t.ignoredMembers[sel.Name]
		if len(desiredIgnored) != len(currentIgnored) {
			ignoreChanged = true
		} else {
			for member := range desiredIgnored {
				if !currentIgnored[member] {
					ignoreChanged = true
					break
				}
			}
		}

		if ignoreChanged {
			if len(desiredIgnored) > 0 {
				t.ignoredMembers[sel.Name] = desiredIgnored
			} else {
				delete(t.ignoredMembers, sel.Name)
			}
			tagChanged = true
		}

		if tagChanged {
			changes = append(changes, tagChange{name: sel.Name, ignoreChanged: ignoreChanged})
		}
	}
	t.app.config.Unlock()

	if len(changes) == 0 {
		return
	}

	// Update changed nodes in-place (no tree rebuild, no cursor disruption)
	for _, change := range changes {
		// Update the tag's own node
		if node, ok := t.tagNodes[change.name]; ok {
			if ref := node.GetReference(); ref != nil {
				if tagInfo, ok := ref.(*driver.TagInfo); ok {
					t.updateNodeText(node, tagInfo, t.enabledTags[change.name], t.writableTags[change.name])
				}
			}
		}

		// If ignore list changed, update any expanded member nodes
		if change.ignoreChanged {
			prefix := change.name + "."
			altPrefix := change.name + "["
			for nodeName, node := range t.tagNodes {
				if strings.HasPrefix(nodeName, prefix) || strings.HasPrefix(nodeName, altPrefix) {
					if ref := node.GetReference(); ref != nil {
						if tagInfo, ok := ref.(*driver.TagInfo); ok {
							t.updateNodeText(node, tagInfo, t.enabledTags[nodeName], t.writableTags[nodeName])
						}
					}
				}
			}
		}
	}

	// Update status bar to reflect new enabled count
	t.updateStatus()
}

// Refresh updates the PLC dropdown and reloads tags.
func (t *BrowserTab) Refresh() {
	// Update PLC dropdown
	plcs := t.app.manager.ListPLCs()

	// Sort PLCs by name for consistent ordering
	sort.Slice(plcs, func(i, j int) bool {
		return plcs[i].Config.Name < plcs[j].Config.Name
	})

	options := make([]string, 0)
	selectedIdx := -1
	var selectedPLCStatus plcman.ConnectionStatus

	for _, plc := range plcs {
		// Show all configured PLCs in the dropdown
		if plc.Config.Name == t.selectedPLC {
			selectedIdx = len(options)
			selectedPLCStatus = plc.Status
		}
		options = append(options, plc.Config.Name)
	}

	// Check if the selected PLC's connection status changed to connected
	// This triggers a tag reload when PLC connects
	if t.selectedPLC != "" && selectedIdx >= 0 {
		if selectedPLCStatus == plcman.StatusConnected && t.lastConnectionStatus != plcman.StatusConnected {
			t.lastConnectionStatus = selectedPLCStatus
			t.loadTagsPreserveState()
			return
		}
		t.lastConnectionStatus = selectedPLCStatus

		// In manual mode, reload tags when types are resolved (ManualTagGen changes)
		if t.isManualPLC() {
			if plc := t.app.manager.GetPLC(t.selectedPLC); plc != nil {
				gen := plc.GetManualTagGen()
				if gen != t.lastManualTagGen {
					t.lastManualTagGen = gen
					t.loadTagsPreserveState()
					return
				}
			}
		}
	}

	// Check if options have changed before updating
	optionsChanged := !stringSlicesEqual(t.lastPLCOptions, options)

	if optionsChanged {
		// Options changed, need to update dropdown
		t.lastPLCOptions = options

		// Mark that we're doing a programmatic update to avoid focus changes
		t.updatingDropdown = true

		// Use the callback version of SetOptions to preserve selection behavior
		t.plcSelect.SetOptions(options, func(text string, index int) {
			t.selectedPLC = text
			t.lastConnectionStatus = 0 // Reset so next Refresh detects status
			t.loadTags()
			t.updateButtonBar() // Update button bar based on PLC type
			// Only change focus if this was a user selection, not programmatic
			if !t.updatingDropdown {
				t.app.app.SetFocus(t.tree)
			}
		})

		if selectedIdx >= 0 {
			t.plcSelect.SetCurrentOption(selectedIdx)
		} else if len(options) > 0 && t.selectedPLC == "" {
			// Only auto-select if nothing was selected before
			t.plcSelect.SetCurrentOption(0)
			t.selectedPLC = options[0]
			t.lastConnectionStatus = 0 // Reset so next Refresh detects status
			t.loadTags()
			t.updateButtonBar() // Update button bar based on PLC type
		} else if len(options) == 0 {
			t.selectedPLC = ""
			t.lastConnectionStatus = 0
			t.clearTree()
		}

		t.updatingDropdown = false
	}
	// If options haven't changed, don't touch the dropdown at all
}

// stringSlicesEqual compares two string slices for equality.
func stringSlicesEqual(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func (t *BrowserTab) clearTree() {
	t.treeRoot.ClearChildren()
	t.tagNodes = make(map[string]*tview.TreeNode)
	t.enabledTags = make(map[string]bool)
	t.writableTags = make(map[string]bool)
	t.ignoredMembers = make(map[string]map[string]bool)
	t.details.SetText("")
	t.statusBar.SetText(" No PLC selected")
}

// loadTagsPreserveState rebuilds the tag tree while preserving cursor position
// and section expansion state. Used by Refresh() to avoid UX disruption.
func (t *BrowserTab) loadTagsPreserveState() {
	// Save cursor position
	var cursorTagName string
	if cur := t.tree.GetCurrentNode(); cur != nil {
		if ref := cur.GetReference(); ref != nil {
			if tagInfo, ok := ref.(*driver.TagInfo); ok {
				cursorTagName = tagInfo.Name
			}
		}
	}

	// Save which section nodes are collapsed (they default to expanded)
	collapsedSections := make(map[string]bool)
	for _, section := range t.treeRoot.GetChildren() {
		if !section.IsExpanded() {
			collapsedSections[section.GetText()] = true
		}
	}

	t.loadTags()

	// Restore section collapse state
	for _, section := range t.treeRoot.GetChildren() {
		if collapsedSections[section.GetText()] {
			section.SetExpanded(false)
		}
	}

	// Restore cursor position (fall back to parent if child was filtered out)
	if cursorTagName != "" {
		if node, ok := t.tagNodes[cursorTagName]; ok {
			t.tree.SetCurrentNode(node)
		} else {
			// Try parent tag (e.g., "Access_Card" for "Access_Card.Card_Number")
			for name := cursorTagName; ; {
				dot := strings.LastIndex(name, ".")
				if dot < 0 {
					break
				}
				name = name[:dot]
				if node, ok := t.tagNodes[name]; ok {
					t.tree.SetCurrentNode(node)
					break
				}
			}
		}
	}
}

func (t *BrowserTab) loadTags() {
	// Set current node to root before clearing to prevent tview from
	// having a dangling reference to a destroyed node (which causes cursor jump)
	t.tree.SetCurrentNode(t.treeRoot)
	t.treeRoot.ClearChildren()
	t.tagNodes = make(map[string]*tview.TreeNode)
	t.enabledTags = make(map[string]bool)
	t.writableTags = make(map[string]bool)
	t.ignoredMembers = make(map[string]map[string]bool)

	if t.selectedPLC == "" {
		return
	}

	cfg := t.app.config.FindPLC(t.selectedPLC)
	if cfg == nil {
		return
	}

	plc := t.app.manager.GetPLC(t.selectedPLC)

	isManual := config.ManualTagsAllowed(cfg)
	t.isManual = isManual

	var tags []driver.TagInfo
	var programs []string
	var values map[string]*plcman.TagValue

	if plc != nil {
		tags = plc.GetTags()
		programs = plc.GetPrograms()
		values = plc.GetValues()
	} else {
		values = make(map[string]*plcman.TagValue)
	}

	// For manual PLCs not yet connected, build tags from config using proper family parsing
	if isManual && len(tags) == 0 && len(cfg.Tags) > 0 {
		family := cfg.GetFamily()
		for _, sel := range cfg.Tags {
			var typeCode uint16
			var typeName string
			var dimensions []uint32
			var ok bool

			switch family {
			case config.FamilySLC500, config.FamilyMicroLogix, config.FamilyPLC5:
				typeCode, ok = pccc.TypeCodeFromName(sel.DataType)
				if !ok {
					typeCode = pccc.TypeInteger
				}
				typeName = pccc.TypeName(typeCode)
			case config.FamilyS7:
				typeCode, ok = s7.TypeCodeFromName(sel.DataType)
				if !ok {
					typeCode = s7.TypeDInt
				}
				typeName = s7.TypeName(typeCode)
				if parsed, err := s7.ParseAddress(sel.Name); err == nil && parsed.Count > 1 {
					dimensions = []uint32{uint32(parsed.Count)}
					typeCode = s7.MakeArrayType(typeCode)
				}
			case config.FamilyOmron:
				typeCode, ok = omron.TypeCodeFromName(sel.DataType)
				if !ok {
					typeCode = omron.TypeWord
				}
				typeName = omron.TypeName(typeCode)
				if parsed, err := omron.ParseAddress(sel.Name); err == nil && parsed.Count > 1 {
					dimensions = []uint32{uint32(parsed.Count)}
					typeCode = omron.MakeArrayType(typeCode)
				}
			case config.FamilyBeckhoff:
				typeCode, ok = ads.TypeCodeFromName(sel.DataType)
				if !ok {
					typeCode = ads.TypeInt32
				}
				typeName = ads.TypeName(typeCode)
			default:
				typeCode, ok = logix.TypeCodeFromName(sel.DataType)
				if !ok {
					typeCode = logix.TypeDINT
				}
				typeName = logix.TypeName(typeCode)
			}

			tags = append(tags, driver.TagInfo{
				Name:       sel.Name,
				TypeCode:   typeCode,
				TypeName:   typeName,
				Dimensions: dimensions,
			})
		}
	}

	// Load enabled, writable, and ignore lists from config
	if cfg != nil {
		for _, sel := range cfg.Tags {
			t.enabledTags[sel.Name] = sel.Enabled
			t.writableTags[sel.Name] = sel.Writable
			// Load ignore list for this tag
			if len(sel.IgnoreChanges) > 0 {
				t.ignoredMembers[sel.Name] = make(map[string]bool)
				for _, member := range sel.IgnoreChanges {
					t.ignoredMembers[sel.Name][member] = true
				}
			}
		}
	}

	th := CurrentTheme

	// Show offline notice if PLC is not connected
	isOffline := plc == nil || plc.GetStatus() != plcman.StatusConnected
	if isOffline {
		offlineNode := tview.NewTreeNode(th.ErrorText("PLC OFFLINE") + " - Tags can still be configured").
			SetColor(th.Error).
			SetSelectable(false)
		t.treeRoot.AddChild(offlineNode)
	}

	// For manual PLCs, show a different tree structure
	if isManual {
		// Separate tags into controller-scoped and program-scoped
		manualControllerTags := []driver.TagInfo{}
		manualProgramTags := make(map[string][]driver.TagInfo)

		for _, tag := range tags {
			if strings.HasPrefix(tag.Name, "Program:") {
				rest := strings.TrimPrefix(tag.Name, "Program:")
				if idx := strings.Index(rest, "."); idx > 0 {
					progName := rest[:idx]
					manualProgramTags[progName] = append(manualProgramTags[progName], tag)
					continue
				}
			}
			manualControllerTags = append(manualControllerTags, tag)
		}

		// Add controller/manual tags section
		sectionName := "Manual Tags"
		if len(manualProgramTags) > 0 {
			sectionName = "Controller"
		}

		sort.Slice(manualControllerTags, func(i, j int) bool {
			return manualControllerTags[i].Name < manualControllerTags[j].Name
		})

		sectionNode := tview.NewTreeNode(sectionName).
			SetColor(th.Accent).
			SetExpanded(true).
			SetSelectedTextStyle(tcell.StyleDefault.Foreground(th.SelectedText).Background(th.Accent))

		for i := range manualControllerTags {
			tag := &manualControllerTags[i]
			if !t.matchesFilter(tag.Name) {
				continue
			}
			enabled := t.enabledTags[tag.Name]
			writable := t.writableTags[tag.Name]
			var hasError bool
			if val, ok := values[tag.Name]; ok && val != nil && val.Error != nil {
				hasError = true
			}
			node := t.createTagNodeWithError(tag, enabled, writable, hasError)
			sectionNode.AddChild(node)
			t.tagNodes[tag.Name] = node
		}

		if len(sectionNode.GetChildren()) > 0 {
			t.treeRoot.AddChild(sectionNode)
		}

		// Add program sections for program-scoped manual tags
		sortedProgs := make([]string, 0, len(manualProgramTags))
		for prog := range manualProgramTags {
			sortedProgs = append(sortedProgs, prog)
		}
		sort.Strings(sortedProgs)

		for _, prog := range sortedProgs {
			progTags := manualProgramTags[prog]
			sort.Slice(progTags, func(i, j int) bool {
				return progTags[i].Name < progTags[j].Name
			})

			progNode := tview.NewTreeNode(prog).
				SetColor(th.Accent).
				SetExpanded(true).
				SetSelectedTextStyle(tcell.StyleDefault.Foreground(th.SelectedText).Background(th.Accent))

			for i := range progTags {
				tag := &progTags[i]
				if !t.matchesFilter(tag.Name) {
					continue
				}
				enabled := t.enabledTags[tag.Name]
				writable := t.writableTags[tag.Name]
				var hasError bool
				if val, ok := values[tag.Name]; ok && val != nil && val.Error != nil {
					hasError = true
				}
				node := t.createTagNodeWithError(tag, enabled, writable, hasError)
				progNode.AddChild(node)
				t.tagNodes[tag.Name] = node
			}

			if len(progNode.GetChildren()) > 0 {
				t.treeRoot.AddChild(progNode)
			}
		}

		t.updateStatus()
		return
	}

	// Discovery-based PLCs: organize tags by program
	controllerTags := []driver.TagInfo{}
	programTags := make(map[string][]driver.TagInfo)

	// Build a set of known program prefixes for Beckhoff-style grouping
	programPrefixes := make(map[string]bool)
	for _, prog := range programs {
		programPrefixes[prog+"."] = true
	}

	for _, tag := range tags {
		if strings.HasPrefix(tag.Name, "Program:") {
			// Logix-style: "Program:MainProgram.tagname"
			rest := strings.TrimPrefix(tag.Name, "Program:")
			if idx := strings.Index(rest, "."); idx > 0 {
				progName := rest[:idx]
				programTags[progName] = append(programTags[progName], tag)
			}
		} else {
			// Check for Beckhoff-style: "MAIN.tagname", "GVL.globalvar"
			matched := false
			for prefix := range programPrefixes {
				if strings.HasPrefix(tag.Name, prefix) {
					progName := strings.TrimSuffix(prefix, ".")
					programTags[progName] = append(programTags[progName], tag)
					matched = true
					break
				}
			}
			if !matched {
				controllerTags = append(controllerTags, tag)
			}
		}
	}

	// Sort controller tags
	sort.Slice(controllerTags, func(i, j int) bool {
		return controllerTags[i].Name < controllerTags[j].Name
	})

	// Add controller tags
	if len(controllerTags) > 0 {
		controllerNode := tview.NewTreeNode("Controller").
			SetColor(th.Accent).
			SetExpanded(true).
			SetSelectedTextStyle(tcell.StyleDefault.Foreground(th.SelectedText).Background(th.Accent))

		for i := range controllerTags {
			tag := &controllerTags[i]
			// Skip tags that don't match filter
			if !t.matchesFilter(tag.Name) {
				continue
			}
			enabled := t.enabledTags[tag.Name]
			writable := t.writableTags[tag.Name]
			node := t.createTagNode(tag, enabled, writable)
			controllerNode.AddChild(node)
			t.tagNodes[tag.Name] = node
		}

		// Only add section node if it has matching tags
		if len(controllerNode.GetChildren()) > 0 {
			t.treeRoot.AddChild(controllerNode)
		}
	}

	// Collect all program names (from discovery + extracted from tag names)
	allPrograms := make(map[string]bool)
	for _, prog := range programs {
		allPrograms[prog] = true
	}
	for prog := range programTags {
		allPrograms[prog] = true
	}
	sortedPrograms := make([]string, 0, len(allPrograms))
	for prog := range allPrograms {
		sortedPrograms = append(sortedPrograms, prog)
	}
	sort.Strings(sortedPrograms)

	// Add program tags
	for _, prog := range sortedPrograms {
		tags := programTags[prog]
		if len(tags) == 0 {
			continue
		}

		sort.Slice(tags, func(i, j int) bool {
			return tags[i].Name < tags[j].Name
		})

		progNode := tview.NewTreeNode(prog).
			SetColor(th.Accent).
			SetExpanded(true).
			SetSelectedTextStyle(tcell.StyleDefault.Foreground(th.SelectedText).Background(th.Accent))

		for i := range tags {
			tag := &tags[i]
			// Skip tags that don't match filter
			if !t.matchesFilter(tag.Name) {
				continue
			}
			enabled := t.enabledTags[tag.Name]
			writable := t.writableTags[tag.Name]
			node := t.createTagNode(tag, enabled, writable)
			progNode.AddChild(node)
			t.tagNodes[tag.Name] = node
		}

		// Only add section node if it has matching tags
		if len(progNode.GetChildren()) > 0 {
			t.treeRoot.AddChild(progNode)
		}
	}

	t.updateStatus()
}

func (t *BrowserTab) createTagNode(tag *driver.TagInfo, enabled, writable bool) *tview.TreeNode {
	return t.createTagNodeWithError(tag, enabled, writable, false)
}

func (t *BrowserTab) createTagNodeWithError(tag *driver.TagInfo, enabled, writable, hasError bool) *tview.TreeNode {
	th := CurrentTheme
	checkbox := GetCheckboxUnchecked()
	if enabled {
		checkbox = GetCheckboxChecked()
	}

	// Writable indicator
	writeIndicator := ""
	if writable {
		writeIndicator = th.TagWritable + "W" + th.TagReset + " "
	}

	// Ignore indicator (for UDT members)
	ignoreIndicator := ""
	if t.isMemberIgnored(tag.Name) {
		ignoreIndicator = th.TagError + "I" + th.TagReset + " "
	}

	// Error indicator
	errorIndicator := ""
	if hasError {
		errorIndicator = th.TagError + "!" + th.TagReset + " "
	}

	// UDT expandable indicator
	udtIndicator := ""
	if logix.IsStructure(tag.TypeCode) {
		udtIndicator = th.TagAccent + GetTreeCollapsed() + th.TagReset
	}

	typeName := t.getTypeName(tag.TypeCode)
	if t.isFileRow(tag.Name) {
		checkbox, writeIndicator, udtIndicator = "", "", ""
		if len(tag.Dimensions) > 0 {
			typeName += fmt.Sprintf(" [%d elements]", tag.Dimensions[0])
		}
	}
	shortName := t.computeShortName(tag.Name)

	// For address-based PLCs (S7, Omron FINS), show alias or memloc as name, with (memloc) type
	cfg := t.app.config.FindPLC(t.selectedPLC)
	if cfg != nil {
		family := cfg.GetFamily()
		if family == config.FamilyS7 || (family == config.FamilyOmron && cfg.IsOmronFINS()) {
			// Look up the alias for this tag
			alias := ""
			for _, sel := range cfg.Tags {
				if sel.Name == tag.Name {
					alias = sel.Alias
					break
				}
			}
			// Use alias if set, otherwise use full memloc as name
			if alias != "" {
				shortName = alias
			} else {
				shortName = tag.Name
			}
			// Always show (memloc) type format
			typeName = fmt.Sprintf("(%s) %s", tag.Name, typeName)
		}
	}

	var text string
	if enabled {
		// Bold text for enabled items using [::b] inline formatting
		text = fmt.Sprintf("[::b]%s %s%s%s%s%s[::-]  %s%s%s", checkbox, udtIndicator, ignoreIndicator, errorIndicator, writeIndicator, shortName, th.TagTextDim, typeName, th.TagReset)
	} else {
		// Don't use inline color tags - let node.SetColor handle it
		// This allows proper color inversion when the node is selected
		text = fmt.Sprintf("%s %s%s%s%s%s  %s", checkbox, udtIndicator, ignoreIndicator, errorIndicator, writeIndicator, shortName, typeName)
	}

	node := tview.NewTreeNode(text).
		SetReference(tag).
		SetSelectable(true)

	if enabled {
		node.SetColor(th.Secondary) // Theme secondary color for publishing items
		// When selected/hovered: SelectedText on success color background
		node.SetSelectedTextStyle(tcell.StyleDefault.Foreground(th.SelectedText).Background(th.Success).Bold(true))
	} else {
		node.SetColor(th.Text) // Theme text color for non-publishing items
		// When selected/hovered: SelectedText on dim background
		node.SetSelectedTextStyle(tcell.StyleDefault.Foreground(th.SelectedText).Background(th.TextDim))
	}

	return node
}

func (t *BrowserTab) applyFilter(filterText string) {
	t.filterText = strings.ToLower(filterText)
	t.loadTags() // Rebuild tree with filter applied
}

// matchesFilter returns true if the tag name or alias matches the current filter.
func (t *BrowserTab) matchesFilter(tagName string) bool {
	if t.filterText == "" {
		return true
	}
	// Check tag name
	if strings.Contains(strings.ToLower(tagName), t.filterText) {
		return true
	}
	// Also check alias for manually-configured tags
	cfg := t.app.config.FindPLC(t.selectedPLC)
	if cfg != nil {
		for _, sel := range cfg.Tags {
			if sel.Name == tagName && sel.Alias != "" {
				if strings.Contains(strings.ToLower(sel.Alias), t.filterText) {
					return true
				}
				break
			}
		}
	}
	return false
}

// isManualPLC returns true if the currently selected PLC uses manual tags (discovery disabled).
func (t *BrowserTab) isManualPLC() bool {
	if t.selectedPLC == "" {
		return false
	}
	cfg := t.app.config.FindPLC(t.selectedPLC)
	if cfg == nil {
		return false
	}
	return config.ManualTagsAllowed(cfg)
}

func (t *BrowserTab) isFileRow(name string) bool {
	cfg := t.app.config.FindPLC(t.selectedPLC)
	return cfg != nil && config.IsPCCCFile(cfg, name)
}

func pcccType(family config.PLCFamily) pccc.PLCType {
	switch family {
	case config.FamilyPLC5:
		return pccc.TypePLC5
	case config.FamilyMicroLogix:
		return pccc.TypeMicroLogix
	default:
		return pccc.TypeSLC500
	}
}

// showServicesDialog shows a dialog to configure which services a tag publishes to.
func (t *BrowserTab) showServicesDialog(node *tview.TreeNode) {
	ref := node.GetReference()
	if ref == nil {
		return
	}

	tagInfo, ok := ref.(*driver.TagInfo)
	if !ok {
		return
	}

	tagName := tagInfo.Name

	// Check if tag is enabled for publishing
	if !t.enabledTags[tagName] {
		t.app.setStatus("Enable tag for publishing first (Space)")
		return
	}

	const pageName = "services"

	// Get current settings
	cfg := t.app.config.FindPLC(t.selectedPLC)
	if cfg == nil {
		return
	}

	// Find or initialize tag selection
	var sel *config.TagSelection
	for i := range cfg.Tags {
		if cfg.Tags[i].Name == tagName {
			sel = &cfg.Tags[i]
			break
		}
	}

	// If tag wasn't found in config, it should exist since it's enabled
	if sel == nil {
		t.app.setStatus("Tag configuration not found")
		return
	}

	// Current state (inverted: NoREST means REST is unchecked)
	restEnabled := !sel.NoREST
	mqttEnabled := !sel.NoMQTT
	kafkaEnabled := !sel.NoKafka
	valkeyEnabled := !sel.NoValkey

	form := tview.NewForm()
	ApplyFormTheme(form)

	// Truncate tag name for title if too long
	displayName := tagName
	if len(displayName) > 25 {
		displayName = displayName[:22] + "..."
	}
	form.SetBorder(true).SetTitle(" Services: " + displayName + " ")

	form.AddCheckbox("REST API", restEnabled, func(checked bool) {
		restEnabled = checked
	})
	form.AddCheckbox("MQTT", mqttEnabled, func(checked bool) {
		mqttEnabled = checked
	})
	form.AddCheckbox("Kafka", kafkaEnabled, func(checked bool) {
		kafkaEnabled = checked
	})
	form.AddCheckbox("Valkey", valkeyEnabled, func(checked bool) {
		valkeyEnabled = checked
	})

	form.AddButton("Save", func() {
		// Update config with inverted values via engine
		noREST := !restEnabled
		noMQTT := !mqttEnabled
		noKafka := !kafkaEnabled
		noValkey := !valkeyEnabled
		t.app.engine.UpdateTag(t.selectedPLC, tagName, engine.TagUpdateRequest{
			NoREST:   &noREST,
			NoMQTT:   &noMQTT,
			NoKafka:  &noKafka,
			NoValkey: &noValkey,
		})
		t.app.pages.RemovePage(pageName)
		t.app.app.SetFocus(t.tree)

		// Update details pane
		t.showTagDetails(tagInfo)

		// Build status message
		services := sel.GetEnabledServices()
		if len(services) == 4 {
			t.app.setStatus(fmt.Sprintf("%s: publishing to all services", tagName))
		} else if len(services) == 0 {
			t.app.setStatus(fmt.Sprintf("%s: publishing disabled (no services)", tagName))
		} else {
			t.app.setStatus(fmt.Sprintf("%s: publishing to %s", tagName, strings.Join(services, ", ")))
		}
	})

	form.AddButton("Cancel", func() {
		t.app.pages.RemovePage(pageName)
		t.app.app.SetFocus(t.tree)
	})

	form.SetInputCapture(func(event *tcell.EventKey) *tcell.EventKey {
		if event.Key() == tcell.KeyEscape {
			t.app.pages.RemovePage(pageName)
			t.app.app.SetFocus(t.tree)
			return nil
		}
		return event
	})

	// Center the form
	flex := tview.NewFlex().
		AddItem(nil, 0, 1, false).
		AddItem(tview.NewFlex().SetDirection(tview.FlexRow).
			AddItem(nil, 0, 1, false).
			AddItem(form, 15, 0, true).
			AddItem(nil, 0, 1, false), 45, 0, true).
		AddItem(nil, 0, 1, false)

	t.app.pages.AddPage(pageName, flex, true, true)
	t.app.app.SetFocus(form)
}

// showAddTagDialog shows a dialog to add a manual tag.
func (t *BrowserTab) showAddTagDialog() {
	const pageName = "addtag"

	form := tview.NewForm()
	ApplyFormTheme(form)
	form.SetBorder(true).SetTitle(" Add Manual Tag ")

	// Determine PLC family and use appropriate labels/types
	cfg := t.app.config.FindPLC(t.selectedPLC)
	family := config.FamilyLogix
	if cfg != nil {
		family = cfg.GetFamily()
	}

	// Address-based PLCs (S7, Omron FINS) show Alias first, then Address
	// Tag-based PLCs (Logix, Omron EIP) show Tag Name first, then Alias
	isAddressBased := config.IsPCCC(cfg) || family == config.FamilyS7 || (family == config.FamilyOmron && cfg.IsOmronFINS())

	var typeOptions []string
	var addressLabel string

	switch family {
	case config.FamilySLC500, config.FamilyMicroLogix, config.FamilyPLC5:
		typeOptions = pccc.SupportedTypeNames()
		addressLabel = "Data Table Address:"
	case config.FamilyS7:
		typeOptions = s7.SupportedTypeNames()
		addressLabel = "DB.Offset:"
	case config.FamilyOmron:
		typeOptions = omron.SupportedTypeNames()
		if cfg.IsOmronFINS() {
			addressLabel = "Address:"
		} else {
			addressLabel = "Tag Name:"
		}
	default:
		typeOptions = logix.SupportedTypeNames()
		addressLabel = "Tag Name:"
	}

	defaultType := 3
	initialAddress := ""
	if config.IsPCCC(cfg) {
		defaultType = 0
		if node := t.tree.GetCurrentNode(); node != nil {
			if tag, ok := node.GetReference().(*driver.TagInfo); ok && t.isFileRow(tag.Name) {
				initialAddress = tag.Name + ":"
			}
		}
	}
	if isAddressBased {
		// Address-based: Alias first, then Type, then Offset/Address
		form.AddInputField("Alias:", "", 30, nil, nil)
		form.AddDropDown("Data Type:", typeOptions, defaultType, nil)
		form.AddInputField(addressLabel, initialAddress, 30, nil, nil)
		form.AddCheckbox("Writable:", false, nil)
	} else {
		// Tag-based: Tag Name, Type, Alias
		form.AddInputField(addressLabel, initialAddress, 30, nil, nil)
		form.AddDropDown("Data Type:", typeOptions, defaultType, nil)
		form.AddInputField("Alias:", "", 30, nil, nil)
		form.AddCheckbox("Writable:", false, nil)
	}

	form.AddButton("Add", func() {
		var tagName, alias string
		if isAddressBased {
			alias = form.GetFormItemByLabel("Alias:").(*tview.InputField).GetText()
			tagName = form.GetFormItemByLabel(addressLabel).(*tview.InputField).GetText()
		} else {
			tagName = form.GetFormItemByLabel(addressLabel).(*tview.InputField).GetText()
			alias = form.GetFormItemByLabel("Alias:").(*tview.InputField).GetText()
		}
		typeIdx, _ := form.GetFormItemByLabel("Data Type:").(*tview.DropDown).GetCurrentOption()
		writable := form.GetFormItemByLabel("Writable:").(*tview.Checkbox).IsChecked()

		if tagName == "" {
			t.app.showErrorWithFocus("Error", "Address is required", form)
			return
		}

		// Validate address format based on PLC family
		switch family {
		case config.FamilySLC500, config.FamilyMicroLogix, config.FamilyPLC5:
			if _, err := pccc.ParseAddressFor(tagName, pcccType(family)); err != nil {
				t.app.showErrorWithFocus("Invalid Address", err.Error(), form)
				return
			}
		case config.FamilyS7:
			if err := s7.ValidateAddress(tagName); err != nil {
				t.app.showErrorWithFocus("Invalid Address", err.Error(), form)
				return
			}
		case config.FamilyOmron:
			if cfg.IsOmronFINS() {
				if err := omron.ValidateAddress(tagName); err != nil {
					t.app.showErrorWithFocus("Invalid Address", err.Error()+"\nExpected format: DM100, CIO50, HR10, etc.", form)
					return
				}
			}
		}

		_, err := t.app.engine.CreateOrUpdateTag(t.selectedPLC, tagName, engine.TagCreateOrUpdateRequest{
			DataType: typeOptions[typeIdx],
			Alias:    alias,
			Enabled:  true,
			Writable: writable,
		})
		if err != nil {
			t.app.showErrorWithFocus("Error", err.Error(), form)
			return
		}

		t.app.closeModal(pageName)
		t.loadTags()
		t.app.setStatus(fmt.Sprintf("Added tag: %s", tagName))
	})

	form.AddButton("Cancel", func() {
		t.app.closeModal(pageName)
	})

	t.app.showFormModal(pageName, form, 50, 14, func() {
		t.app.closeModal(pageName)
	})
}

// showEditTagDialog shows a dialog to edit a manual tag.
func (t *BrowserTab) showEditTagDialog(node *tview.TreeNode) {
	const pageName = "edittag"

	ref := node.GetReference()
	if ref == nil {
		return
	}

	tagInfo, ok := ref.(*driver.TagInfo)
	if !ok {
		return
	}

	// Find the tag in config
	cfg := t.app.config.FindPLC(t.selectedPLC)
	if cfg == nil {
		return
	}

	var tagSel *config.TagSelection
	for i := range cfg.Tags {
		if cfg.Tags[i].Name == tagInfo.Name {
			tagSel = &cfg.Tags[i]
			break
		}
	}

	if tagSel == nil {
		return
	}

	form := tview.NewForm()
	ApplyFormTheme(form)
	form.SetBorder(true).SetTitle(" Edit Manual Tag ")

	// Determine PLC family and use appropriate labels/types
	family := cfg.GetFamily()
	isAddressBased := config.IsPCCC(cfg) || family == config.FamilyS7 || (family == config.FamilyOmron && cfg.IsOmronFINS())

	var typeOptions []string
	var addressLabel string

	switch family {
	case config.FamilySLC500, config.FamilyMicroLogix, config.FamilyPLC5:
		typeOptions = pccc.SupportedTypeNames()
		addressLabel = "Data Table Address:"
	case config.FamilyS7:
		typeOptions = s7.SupportedTypeNames()
		addressLabel = "DB.Offset:"
	case config.FamilyOmron:
		typeOptions = omron.SupportedTypeNames()
		if cfg.IsOmronFINS() {
			addressLabel = "Address:"
		} else {
			addressLabel = "Tag Name:"
		}
	default:
		typeOptions = logix.SupportedTypeNames()
		addressLabel = "Tag Name:"
	}

	selectedType := 3 // Default to DINT
	if config.IsPCCC(cfg) {
		selectedType = 0
	}
	for i, opt := range typeOptions {
		if opt == tagSel.DataType {
			selectedType = i
			break
		}
	}

	if isAddressBased {
		// Address-based: Alias first, then Type, then Offset/Address
		form.AddInputField("Alias:", tagSel.Alias, 30, nil, nil)
		form.AddDropDown("Data Type:", typeOptions, selectedType, nil)
		form.AddInputField(addressLabel, tagSel.Name, 30, nil, nil)
		form.AddCheckbox("Writable:", tagSel.Writable, nil)
	} else {
		// Tag-based: Tag Name, Type, Alias
		form.AddInputField(addressLabel, tagSel.Name, 30, nil, nil)
		form.AddDropDown("Data Type:", typeOptions, selectedType, nil)
		form.AddInputField("Alias:", tagSel.Alias, 30, nil, nil)
		form.AddCheckbox("Writable:", tagSel.Writable, nil)
	}

	originalName := tagSel.Name
	originalEnabled := tagSel.Enabled

	form.AddButton("Save", func() {
		var tagName, alias string
		if isAddressBased {
			alias = form.GetFormItemByLabel("Alias:").(*tview.InputField).GetText()
			tagName = form.GetFormItemByLabel(addressLabel).(*tview.InputField).GetText()
		} else {
			tagName = form.GetFormItemByLabel(addressLabel).(*tview.InputField).GetText()
			alias = form.GetFormItemByLabel("Alias:").(*tview.InputField).GetText()
		}
		typeIdx, _ := form.GetFormItemByLabel("Data Type:").(*tview.DropDown).GetCurrentOption()
		writable := form.GetFormItemByLabel("Writable:").(*tview.Checkbox).IsChecked()

		if tagName == "" {
			t.app.showErrorWithFocus("Error", "Address is required", form)
			return
		}

		// Validate address format based on PLC family
		switch family {
		case config.FamilySLC500, config.FamilyMicroLogix, config.FamilyPLC5:
			if _, err := pccc.ParseAddressFor(tagName, pcccType(family)); err != nil {
				t.app.showErrorWithFocus("Invalid Address", err.Error(), form)
				return
			}
		case config.FamilyS7:
			if err := s7.ValidateAddress(tagName); err != nil {
				t.app.showErrorWithFocus("Invalid Address", err.Error(), form)
				return
			}
		case config.FamilyOmron:
			if cfg.IsOmronFINS() {
				if err := omron.ValidateAddress(tagName); err != nil {
					t.app.showErrorWithFocus("Invalid Address", err.Error()+"\nExpected format: DM100, CIO50, HR10, etc.", form)
					return
				}
			}
		}

		// Check for duplicate if name changed
		if tagName != originalName {
			for _, tag := range cfg.Tags {
				if tag.Name == tagName {
					t.app.showErrorWithFocus("Error", "Tag already exists: "+tagName, form)
					return
				}
			}
		}

		// Update the tag via engine
		if _, err := t.app.engine.CreateOrUpdateTag(t.selectedPLC, tagName, engine.TagCreateOrUpdateRequest{
			DataType: typeOptions[typeIdx],
			Alias:    alias,
			Enabled:  originalEnabled,
			Writable: writable,
		}); err != nil {
			t.app.showErrorWithFocus("Error", err.Error(), form)
			return
		}
		if tagName != originalName {
			if err := t.app.engine.DeleteTag(t.selectedPLC, originalName); err != nil {
				t.app.showErrorWithFocus("Error", err.Error(), form)
				return
			}
		}

		t.app.closeModal(pageName)
		t.loadTags()
		t.app.setStatus(fmt.Sprintf("Updated tag: %s", tagName))
	})

	form.AddButton("Cancel", func() {
		t.app.closeModal(pageName)
	})

	t.app.showFormModal(pageName, form, 50, 14, func() {
		t.app.closeModal(pageName)
	})
}

// deleteManualTag deletes a manual tag after confirmation.
func (t *BrowserTab) deleteManualTag(node *tview.TreeNode) {
	ref := node.GetReference()
	if ref == nil {
		return
	}

	tagInfo, ok := ref.(*driver.TagInfo)
	if !ok {
		return
	}

	tagName := tagInfo.Name

	t.app.showConfirm("Delete Tag", fmt.Sprintf("Delete tag %s?", tagName), func() {
		if err := t.app.engine.DeleteTag(t.selectedPLC, tagName); err != nil {
			t.app.showError("Error", err.Error())
			return
		}
		t.loadTags()
		t.app.setStatus(fmt.Sprintf("Deleted tag: %s", tagName))
	})
}

// formatValue formats a value for display, handling maps (UDTs) specially.
func formatValue(v interface{}) string {
	if v == nil {
		return "<nil>"
	}

	switch val := v.(type) {
	case map[string]interface{}:
		return formatMapValue(val, 0)
	case []interface{}:
		if len(val) == 0 {
			return "[]"
		}
		// For arrays, show first few elements
		var sb strings.Builder
		sb.WriteString("[")
		for i, elem := range val {
			if i > 0 {
				sb.WriteString(", ")
			}
			if i >= 5 {
				sb.WriteString(fmt.Sprintf("... (%d more)", len(val)-5))
				break
			}
			sb.WriteString(formatValue(elem))
		}
		sb.WriteString("]")
		return sb.String()
	default:
		return fmt.Sprintf("%v", v)
	}
}

// formatMapValue formats a map value with optional indentation for nested display.
func formatMapValue(m map[string]interface{}, indent int) string {
	if len(m) == 0 {
		return "{}"
	}

	// Sort keys for consistent display
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	var sb strings.Builder
	prefix := strings.Repeat("  ", indent)

	sb.WriteString("{\n")
	for i, k := range keys {
		v := m[k]
		sb.WriteString(prefix)
		sb.WriteString("  ")
		sb.WriteString(k)
		sb.WriteString(": ")

		// Handle nested maps
		if nested, ok := v.(map[string]interface{}); ok {
			sb.WriteString(formatMapValue(nested, indent+1))
		} else {
			sb.WriteString(formatValue(v))
		}

		if i < len(keys)-1 {
			sb.WriteString(",")
		}
		sb.WriteString("\n")
	}
	sb.WriteString(prefix)
	sb.WriteString("}")

	return sb.String()
}

// parseArrayValue parses an array input string like "[1, 2, 3]" or "1 2 3" into a slice.
// Supports formats: [1,2,3], [1 2 3], 1,2,3, 1 2 3
// Quoted strings are preserved: ["one dog" "two dog"] becomes ["one dog", "two dog"]
// Returns []int32 for integers, []float32 for floats, []bool for bools, or []string.
func parseArrayValue(input string) (interface{}, error) {
	// Remove brackets if present
	s := strings.TrimSpace(input)
	if strings.HasPrefix(s, "[") && strings.HasSuffix(s, "]") {
		s = s[1 : len(s)-1]
	}
	s = strings.TrimSpace(s)
	if s == "" {
		return nil, fmt.Errorf("empty array")
	}

	// Split by comma or space (quote-aware when quotes present)
	var parts []string
	if strings.Contains(s, "\"") {
		// Has quotes - parse carefully to preserve quoted strings
		parts = parseQuotedStrings(s)
	} else if strings.Contains(s, ",") {
		parts = strings.Split(s, ",")
	} else {
		parts = strings.Fields(s)
	}

	if len(parts) == 0 {
		return nil, fmt.Errorf("empty array")
	}

	// Try parsing as integers first
	intVals := make([]int64, len(parts))
	allInts := true
	allFitIn32 := true
	for i, p := range parts {
		p = strings.TrimSpace(p)
		v, err := strconv.ParseInt(p, 0, 64)
		if err != nil {
			allInts = false
			break
		}
		intVals[i] = v
		if v < -2147483648 || v > 2147483647 {
			allFitIn32 = false
		}
	}

	if allInts {
		// Use int32 slice if all values fit, since DINT is more common
		if allFitIn32 {
			int32Vals := make([]int32, len(intVals))
			for i, v := range intVals {
				int32Vals[i] = int32(v)
			}
			return int32Vals, nil
		}
		return intVals, nil
	}

	// Try parsing as floats
	floatVals := make([]float64, len(parts))
	allFloats := true
	for i, p := range parts {
		p = strings.TrimSpace(p)
		v, err := strconv.ParseFloat(p, 64)
		if err != nil {
			allFloats = false
			break
		}
		floatVals[i] = v
	}

	if allFloats {
		// Use float32 slice since REAL is more common than LREAL
		float32Vals := make([]float32, len(floatVals))
		for i, v := range floatVals {
			float32Vals[i] = float32(v)
		}
		return float32Vals, nil
	}

	// Try parsing as booleans (true/false, 1/0)
	boolVals := make([]bool, len(parts))
	allBools := true
	for i, p := range parts {
		p = strings.TrimSpace(strings.ToLower(p))
		switch p {
		case "true", "1":
			boolVals[i] = true
		case "false", "0":
			boolVals[i] = false
		default:
			allBools = false
		}
		if !allBools {
			break
		}
	}

	if allBools {
		return boolVals, nil
	}

	// Fall back to string array
	strVals := make([]string, len(parts))
	for i, p := range parts {
		strVals[i] = strings.TrimSpace(p)
	}
	return strVals, nil
}

// parseQuotedStrings parses a string containing quoted elements.
// Example: `"one" "two" "three dogs"` -> ["one", "two", "three dogs"]
func parseQuotedStrings(s string) []string {
	var parts []string
	var current strings.Builder
	inQuote := false

	for i := 0; i < len(s); i++ {
		c := s[i]

		if c == '"' {
			if inQuote {
				// End of quoted string - add to parts
				parts = append(parts, current.String())
				current.Reset()
				inQuote = false
			} else {
				// Start of quoted string
				inQuote = true
			}
			continue
		}

		if inQuote {
			// Inside quotes - add character
			current.WriteByte(c)
		} else if c != ' ' && c != '\t' && c != ',' {
			// Outside quotes, non-whitespace - unquoted token
			current.WriteByte(c)
		} else if current.Len() > 0 {
			// Delimiter after unquoted token
			parts = append(parts, current.String())
			current.Reset()
		}
	}

	// Don't forget the last part
	if current.Len() > 0 {
		parts = append(parts, current.String())
	}

	return parts
}
