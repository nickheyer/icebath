package ui

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	m "github.com/lotekrelay/matrix"

	"github.com/lotekrelay/icebath/v2"
	"github.com/lotekrelay/icebath/v2/cmd/icebath/internal/state"
	configv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/config/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/config/v1/configv1connect"
)

const (
	appearanceSectionKey  = "__tui_appearance__"
	pickerFilterThreshold = 8 // Shows the inline filter input above picker lists larger than this count.
	switchLabelIndent     = 3 // Matches uiSwitch track width (2) plus label gap (1).
)

type settingsProps struct {
	app             *state.App
	layout          Layout
	prefs           Prefs
	onPrefsChange   func(Prefs)
	initialSection  string
	initialKey      string
	navSeq          uint64
	onSectionChange func(string)
	openView        func(target string)
	linkRev         uint64
}

type secRow struct {
	Key      string
	Title    string
	Group    string
	Changed  int
	IsHeader bool
	IsSpacer bool
}

type pickerRow struct {
	opt    *configv1.Option
	key    string
	title  string
	detail string
}

type tableEntryRow struct {
	key     string
	summary string
}

type pendingConsentSave struct {
	title  string
	values []*configv1.KeyValue
	msg    string
}

var settingsComp = m.Component(func(c *m.Ctx, p settingsProps) m.Node {
	th := m.UseTheme(c)
	win := m.UseWindowSize(c)
	appHandle := m.UseApp(c)
	L := p.layout
	winH := win.H
	if winH <= 0 {
		winH = 28
	}
	shortH := winH <= 32

	listResp, setListResp := m.UseState(c, (*configv1.ListResponse)(nil))
	listRev, setListRev := m.UseState(c, uint64(0))
	loading, setLoading := m.UseState(c, false)
	loadErr, setLoadErr := m.UseState(c, "")
	secFilter, setSecFilter := m.UseState(c, "")
	secListFocused, setSecListFocused := m.UseState(c, false)
	secListFocusedRef := m.UseRef(c, false)
	settingsListFocusedRef := m.UseRef(c, false)
	selectedSec, setSelectedSec := m.UseState(c, appearanceSectionKey)
	selectedKey, setSelectedKey := m.UseState(c, "")
	narrowPane, setNarrowPane := m.UseState(c, "sections")
	editBuf, setEditBuf := m.UseState(c, "")
	valErr, setValErr := m.UseState(c, "")
	optResp, setOptResp := m.UseState(c, (*configv1.OptionsResponse)(nil))
	optLoading, setOptLoading := m.UseState(c, false)
	optFromServer, setOptFromServer := m.UseState(c, false)
	optFilter, setOptFilter := m.UseState(c, "")
	optFilterFocused, setOptFilterFocused := m.UseState(c, false)
	optListFocused, setOptListFocused := m.UseState(c, false)
	optListFocusedRef := m.UseRef(c, false)
	optSelIdx, setOptSelIdx := m.UseState(c, 0)
	listAddBuf, setListAddBuf := m.UseState(c, "")
	tableEditOpen, setTableEditOpen := m.UseState(c, false)
	pendingConsent, setPendingConsent := m.UseState(c, (*pendingConsentSave)(nil))
	optSeqRef := m.UseRef(c, &atomic.Uint64{})
	listRevRef := m.UseRef(c, &atomic.Uint64{})
	prevOptKeyRef := m.UseRef(c, "")
	pendingFocusKeyRef := m.UseRef(c, "")
	pendingFocusIDRef := m.UseRef(c, "")
	appliedNavSeqRef := m.UseRef(c, uint64(0))
	appliedInitRef := m.UseRef(c, false)
	narrowTwoPane := win.W > 0 && win.W < 112
	narrowSingle := win.W > 0 && win.W < 96

	reload := func() {
		cli := p.app.Client()
		if cli == nil {
			return
		}
		setLoading(true)
		setLoadErr("")
		go func() {
			defer setLoading(false)
			ctx, cancel := context.WithTimeout(p.app.Context(), 15*time.Second)
			defer cancel()
			resp, err := configv1connect.NewConfigServiceClient(cli.Conn()).List(ctx, &configv1.ListRequest{})
			if err != nil {
				setLoadErr(state.ErrorMessage(err))
				return
			}
			setListResp(resp)
			setListRev(listRevRef.Current.Add(1))
		}()
	}

	m.UseEffect(c, func() m.Cleanup {
		reload()
		return nil
	}, p.linkRev)

	hasDeepLinkTarget := p.initialSection != "" || p.initialKey != ""
	pendingDeepLink := hasDeepLinkTarget && ((p.navSeq != 0 && p.navSeq != appliedNavSeqRef.Current) ||
		(p.navSeq == 0 && appliedNavSeqRef.Current == 0 && !appliedInitRef.Current))

	// Deep-link from Setup Wizard or /settings UiAction to an exact section or setting key.
	// Apply each navigation sequence once so later manual section changes never snap back.
	m.UseEffect(c, func() m.Cleanup {
		if listResp == nil {
			return nil
		}
		if p.navSeq != 0 {
			if p.navSeq == appliedNavSeqRef.Current {
				return nil
			}
			appliedNavSeqRef.Current = p.navSeq
			appliedInitRef.Current = true
		} else {
			if appliedNavSeqRef.Current != 0 || appliedInitRef.Current {
				return nil
			}
			appliedInitRef.Current = true
			if p.initialSection == "" && p.initialKey == "" {
				return nil
			}
		}
		targetSec := selectedSec
		matched := false
		matchedKey := false
		if p.initialKey != "" {
			for _, s := range listResp.GetSettings() {
				if s.GetInternal() || s.GetEntryOf() != "" {
					continue
				}
				if s.GetKey() == p.initialKey {
					targetSec = cmp.Or(s.GetPlace(), s.GetSection())
					setSelectedSec(targetSec)
					setSelectedKey(s.GetKey())
					matched = true
					matchedKey = true
					break
				}
			}
		}
		if !matched && p.initialSection != "" {
			secByKey := make(map[string]*configv1.Section, len(listResp.GetSections()))
			for _, sec := range listResp.GetSections() {
				secByKey[sec.GetKey()] = sec
			}
			for _, sec := range listResp.GetSections() {
				if sec.GetKey() == p.initialSection || strings.EqualFold(sec.GetTitle(), p.initialSection) {
					resolved := sec.GetKey()
					seen := map[string]bool{resolved: true}
					for cur := sec; cur != nil && cur.GetInto() != ""; {
						next := cur.GetInto()
						if seen[next] {
							break
						}
						seen[next] = true
						resolved = next
						cur = secByKey[next]
					}
					targetSec = resolved
					setSelectedSec(targetSec)
					setSelectedKey("")
					matched = true
					break
				}
			}
		}
		if matched {
			setSecFilter("")
			if targetSec == appearanceSectionKey {
				setNarrowPane("sections")
			} else if matchedKey || !narrowSingle {
				setNarrowPane("editor")
			} else {
				setNarrowPane("list")
			}
		}
		if p.onSectionChange != nil && targetSec == selectedSec {
			p.onSectionChange(targetSec)
		}
		return nil
	}, listResp != nil, p.navSeq)

	m.UseEffect(c, func() m.Cleanup {
		if p.onSectionChange != nil && !pendingDeepLink {
			p.onSectionChange(selectedSec)
		}
		return nil
	}, selectedSec)

	secRows := m.UseMemo(c, func() []secRow {
		q := strings.ToLower(strings.TrimSpace(secFilter))
		var grouped [][]secRow
		groupIdx := make(map[string]int)
		addItem := func(item secRow) {
			grp := cmp.Or(item.Group, "Other")
			idx, ok := groupIdx[grp]
			if !ok {
				idx = len(grouped)
				groupIdx[grp] = idx
				grouped = append(grouped, []secRow{{
					Key:      "__grp__:" + grp,
					Title:    grp,
					Group:    grp,
					IsHeader: true,
				}})
			}
			item.Group = grp
			grouped[idx] = append(grouped[idx], item)
		}

		if q == "" || strings.Contains("appearance theme palette compact tui local", q) {
			addItem(secRow{Key: appearanceSectionKey, Title: "Appearance", Group: "Local"})
		}
		if listResp != nil {
			groupTitle := make(map[string]string, len(listResp.GetGroups()))
			for _, g := range listResp.GetGroups() {
				groupTitle[g.GetId()] = state.CleanText(g.GetTitle())
			}
			secByKey := make(map[string]*configv1.Section, len(listResp.GetSections()))
			for _, sec := range listResp.GetSections() {
				secByKey[sec.GetKey()] = sec
			}
			resolveGroupID := func(sec *configv1.Section) string {
				seen := map[string]bool{}
				for cur := sec; cur != nil; {
					if g := cur.GetGroup(); g != "" {
						return g
					}
					if seen[cur.GetKey()] {
						break
					}
					seen[cur.GetKey()] = true
					nextKey := cmp.Or(cur.GetAreaOf(), cur.GetParent())
					if nextKey == "" {
						break
					}
					cur = secByKey[nextKey]
				}
				return ""
			}
			changedByPlace := make(map[string]int)
			for _, s := range listResp.GetSettings() {
				if s.GetInternal() || s.GetEntryOf() != "" || s.GetCustom() || s.GetCoveredBy() != "" {
					continue
				}
				if s.GetChanged() {
					changedByPlace[cmp.Or(s.GetPlace(), s.GetSection())]++
				}
			}
			for _, sec := range listResp.GetSections() {
				// Sections with into join their target section via Setting.place.
				if sec.GetInto() != "" {
					continue
				}
				title := state.CleanText(cmp.Or(sec.GetTitle(), sec.GetKey()))
				grpID := resolveGroupID(sec)
				grp := cmp.Or(groupTitle[grpID], state.CleanText(grpID), "General")
				if q != "" && !strings.Contains(strings.ToLower(title+" "+sec.GetKey()+" "+grp), q) {
					continue
				}
				changed := int(sec.GetChanged())
				if changed == 0 && sec.GetTotal() == 0 {
					changed = changedByPlace[sec.GetKey()]
				}
				addItem(secRow{
					Key:     sec.GetKey(),
					Title:   title,
					Group:   grp,
					Changed: changed,
				})
			}
		}

		var rows []secRow
		for i, items := range grouped {
			if i > 0 && len(items) > 0 {
				rows = append(rows, secRow{
					Key:      "__spc__:" + items[0].Group,
					Group:    items[0].Group,
					IsSpacer: true,
				})
			}
			rows = append(rows, items...)
		}
		return rows
	}, listResp, secFilter)

	activeSectionTitle := "Settings"
	if selectedSec == appearanceSectionKey {
		activeSectionTitle = "Appearance"
	} else if listResp != nil {
		for _, sec := range listResp.GetSections() {
			if sec.GetKey() == selectedSec {
				activeSectionTitle = state.CleanText(cmp.Or(sec.GetTitle(), sec.GetKey()))
				break
			}
		}
	}

	secSettings := m.UseMemo(c, func() []*configv1.Setting {
		if listResp == nil || selectedSec == appearanceSectionKey {
			return nil
		}
		var out []*configv1.Setting
		for _, s := range listResp.GetSettings() {
			if s.GetInternal() || s.GetEntryOf() != "" {
				continue
			}
			if cmp.Or(s.GetPlace(), s.GetSection()) == selectedSec {
				out = append(out, s)
			}
		}
		return out
	}, listResp, selectedSec)

	var activeSetting *configv1.Setting
	for _, s := range secSettings {
		if s.GetKey() == selectedKey {
			activeSetting = s
			break
		}
	}
	if activeSetting == nil && len(secSettings) > 0 {
		activeSetting = secSettings[0]
	}

	activeKey, activeVal := "", ""
	if activeSetting != nil {
		activeKey = activeSetting.GetKey()
		activeVal = activeSetting.GetValue()
	}

	var activeOpts []*configv1.Option
	if selectedSec != appearanceSectionKey && activeSetting != nil && !activeSetting.GetCustom() && activeSetting.GetCoveredBy() == "" && activeSetting.GetKind() != configv1.Kind_KIND_TOGGLE {
		if optResp != nil {
			activeOpts = optResp.GetOptions()
		}
		if len(activeOpts) == 0 && !optFromServer {
			if len(activeSetting.GetOptions()) > 0 {
				activeOpts = activeSetting.GetOptions()
			} else if len(activeSetting.GetNames()) > 0 {
				activeOpts = activeSetting.GetNames()
			}
		}
	}

	// Focus the visible option picker filter or the sections filter on '/'.
	m.UseKey(c, func(ev *m.KeyEvent) {
		if pendingConsent != nil || anyUIModalOpen() || ev.DefaultPrevented() || ev.PropagationStopped() {
			return
		}
		if ev.Matches("/") {
			ev.StopPropagation()
			ev.PreventDefault()
			if appHandle.SetFocus == nil {
				return
			}
			if (!narrowTwoPane || narrowPane == "editor") && selectedSec != appearanceSectionKey && activeSetting != nil && len(activeOpts) > pickerFilterThreshold {
				appHandle.SetFocus("cfg-opt-filter-" + activeKey)
				return
			}
			if narrowTwoPane && selectedSec != appearanceSectionKey && ((narrowSingle && narrowPane != "sections") || (!narrowSingle && narrowPane == "editor")) {
				pendingFocusIDRef.Current = "sec-filter"
				setNarrowPane("sections")
				return
			}
			appHandle.SetFocus("sec-filter")
		}
	})

	// Query ConfigService.Options for every non-toggle, non-custom setting on selection or reload.
	m.UseEffect(c, func() m.Cleanup {
		keyChanged := activeKey != prevOptKeyRef.Current
		prevOptKeyRef.Current = activeKey
		seq := optSeqRef.Current.Add(1)

		if keyChanged {
			setValErr("")
			setOptFilter("")
			setOptSelIdx(0)
			setOptListFocused(false)
			optListFocusedRef.Current = false
			setListAddBuf("")
			setTableEditOpen(false)
		}

		if activeSetting == nil {
			setEditBuf("")
			setOptResp(nil)
			setOptLoading(false)
			setOptFromServer(false)
			return nil
		}
		setEditBuf(decodeEditValue(activeSetting))

		if activeSetting.GetKind() == configv1.Kind_KIND_TOGGLE || activeSetting.GetCustom() || activeSetting.GetCoveredBy() != "" {
			setOptResp(nil)
			setOptLoading(false)
			setOptFromServer(false)
			return nil
		}

		seedOpts := activeSetting.GetOptions()
		allowCustomSeed := false
		if len(seedOpts) == 0 && len(activeSetting.GetNames()) > 0 {
			seedOpts = activeSetting.GetNames()
			allowCustomSeed = true
		}
		if activeSetting.GetPicker() != nil {
			allowCustomSeed = activeSetting.GetPicker().GetAllowCustom()
		}
		multiSeed := activeSetting.GetKind() == configv1.Kind_KIND_LIST || activeSetting.GetPicker().GetMulti()

		if keyChanged {
			setOptFromServer(false)
			if len(seedOpts) > 0 {
				setOptResp(&configv1.OptionsResponse{
					Options:     seedOpts,
					AllowCustom: allowCustomSeed,
					Multi:       multiSeed,
					Picks:       activeSetting.GetPicks(),
				})
			} else {
				setOptResp(nil)
			}
		}

		cli := p.app.Client()
		if cli == nil {
			setOptLoading(false)
			return nil
		}
		setOptLoading(true)
		key := activeSetting.GetKey()
		go func() {
			ctx, cancel := context.WithTimeout(p.app.Context(), 10*time.Second)
			defer cancel()
			resp, err := configv1connect.NewConfigServiceClient(cli.Conn()).Options(ctx, &configv1.OptionsRequest{Key: key})
			if optSeqRef.Current.Load() != seq {
				return
			}
			setOptLoading(false)
			if err != nil || resp == nil {
				return
			}
			setOptResp(resp)
			setOptFromServer(true)
			if keyChanged && len(resp.GetOptions()) > 0 {
				initIdx := -1
				for i, o := range resp.GetOptions() {
					if o.GetCurrent() && !o.GetUnavailable() {
						initIdx = i
						break
					}
				}
				if initIdx < 0 {
					for i, o := range resp.GetOptions() {
						if !o.GetUnavailable() {
							initIdx = i
							break
						}
					}
				}
				if initIdx >= 0 {
					setOptSelIdx(initIdx)
				}
			}
		}()
		return nil
	}, activeKey, activeVal, listRev)

	// Resolve deferred right-pane focus once async picker options or narrow editor pane finish mounting.
	m.UseEffect(c, func() m.Cleanup {
		wantKey := pendingFocusKeyRef.Current
		if wantKey == "" || activeSetting == nil || activeKey != wantKey || appHandle.SetFocus == nil {
			return nil
		}
		if narrowTwoPane && selectedSec != appearanceSectionKey && narrowPane != "editor" {
			return nil
		}
		s := activeSetting
		if s.GetPicks() != "" && (optLoading || (!optFromServer && len(activeOpts) == 0)) {
			return nil
		}
		pendingFocusKeyRef.Current = ""
		if s.GetCustom() {
			appHandle.SetFocus("cfg-open-domain-" + wantKey)
			return nil
		}
		if s.GetCoveredBy() != "" {
			appHandle.SetFocus("cfg-jump-owner-" + wantKey)
			return nil
		}
		if len(activeOpts) > pickerFilterThreshold {
			appHandle.SetFocus("cfg-opt-filter-" + wantKey)
			return nil
		}
		if len(activeOpts) > 0 {
			appHandle.SetFocus("cfg-opt-list-" + wantKey)
			return nil
		}
		if s.GetLocked() != "" {
			if s.GetKind() == configv1.Kind_KIND_TABLE {
				appHandle.SetFocus("cfg-table-yaml-" + wantKey)
			}
			return nil
		}
		if s.GetPicks() != "" && optFromServer && (optResp == nil || !optResp.GetAllowCustom()) {
			return nil
		}
		switch s.GetKind() {
		case configv1.Kind_KIND_TOGGLE:
			appHandle.SetFocus("cfg-bool-" + wantKey)
		case configv1.Kind_KIND_LIST:
			appHandle.SetFocus("cfg-list-add-" + wantKey)
		case configv1.Kind_KIND_TABLE:
			appHandle.SetFocus("cfg-table-yaml-" + wantKey)
		default:
			appHandle.SetFocus("cfg-in-" + wantKey)
		}
		return nil
	}, activeKey, optLoading, optFromServer, len(activeOpts), narrowTwoPane, narrowSingle, narrowPane, selectedSec)

	// Resolve deferred pane focus targets after narrow pane or section transitions mount them.
	m.UseEffect(c, func() m.Cleanup {
		target := pendingFocusIDRef.Current
		if target == "" || appHandle.SetFocus == nil {
			return nil
		}
		single := narrowSingle && selectedSec != appearanceSectionKey
		if (target == "sec-filter" || target == "settings-sections") && narrowTwoPane && selectedSec != appearanceSectionKey {
			if (single && narrowPane != "sections") || (!single && narrowPane == "editor") {
				return nil
			}
		}
		if strings.HasPrefix(target, "settings-list-") && single && narrowPane != "list" {
			return nil
		}
		pendingFocusIDRef.Current = ""
		appHandle.SetFocus(target)
		return nil
	}, narrowTwoPane, narrowSingle, narrowPane, selectedSec)

	saveSetting := func(key, value, tag string, consented bool) {
		cli := p.app.Client()
		if cli == nil {
			return
		}
		go func() {
			ctx, cancel := context.WithTimeout(p.app.Context(), 15*time.Second)
			defer cancel()
			resp, err := configv1connect.NewConfigServiceClient(cli.Conn()).Set(ctx, &configv1.SetRequest{
				Key:       key,
				Value:     value,
				Tag:       tag,
				Consented: consented,
			})
			if err != nil {
				if r, ok := icebath.RefusalOf(err); ok && r.Marked(icebath.DetailConfigConsent) {
					setPendingConsent(&pendingConsentSave{
						title:  key,
						values: []*configv1.KeyValue{{Key: key, Value: value, Tag: tag}},
						msg:    r.Message,
					})
					return
				}
				setValErr(state.ErrorMessage(err))
				p.app.Notify("error", key, state.ErrorMessage(err))
				return
			}
			setValErr("")
			note := "Saved."
			if resp != nil && resp.GetNote() != "" {
				note = state.CleanText(resp.GetNote())
			}
			p.app.Notify("success", key, note)
			reload()
		}()
	}

	saveAllSettings := func(title string, values []*configv1.KeyValue, consented bool) {
		cli := p.app.Client()
		if cli == nil || len(values) == 0 {
			return
		}
		go func() {
			ctx, cancel := context.WithTimeout(p.app.Context(), 15*time.Second)
			defer cancel()
			resp, err := configv1connect.NewConfigServiceClient(cli.Conn()).SetAll(ctx, &configv1.SetAllRequest{
				Values:    values,
				Consented: consented,
			})
			if err != nil {
				if r, ok := icebath.RefusalOf(err); ok && r.Marked(icebath.DetailConfigConsent) {
					setPendingConsent(&pendingConsentSave{
						title:  title,
						values: values,
						msg:    r.Message,
					})
					return
				}
				setValErr(state.ErrorMessage(err))
				p.app.Notify("error", title, state.ErrorMessage(err))
				return
			}
			setValErr("")
			note := "Saved."
			if resp != nil && resp.GetNote() != "" {
				note = state.CleanText(resp.GetNote())
			}
			p.app.Notify("success", title, note)
			reload()
		}()
	}

	resetSetting := func(s *configv1.Setting) {
		if s == nil {
			return
		}
		key := s.GetKey()
		beside := s.GetPicker().GetBeside()
		if len(beside) == 0 {
			saveSetting(key, icebath.ResetValue, "", false)
			return
		}
		seen := map[string]bool{strings.ToLower(key): true}
		kvs := []*configv1.KeyValue{{Key: key, Value: icebath.ResetValue}}
		for _, bk := range beside {
			bk = strings.TrimSpace(bk)
			if bk == "" {
				continue
			}
			low := strings.ToLower(bk)
			if seen[low] {
				continue
			}
			seen[low] = true
			kvs = append(kvs, &configv1.KeyValue{Key: bk, Value: icebath.ResetValue})
		}
		saveAllSettings(key, kvs, false)
	}

	// Left column: sections browser.
	showNarrowSwitcher := narrowTwoPane && selectedSec != appearanceSectionKey
	isSinglePane := narrowSingle && selectedSec != appearanceSectionKey
	var singleStageSwitcher m.Node
	if isSinglePane {
		singleStageSwitcher = m.HStack(
			segmentedChip("settings-narrow-sec", "Sections", m.Color{}, narrowPane == "sections" || (narrowPane != "list" && narrowPane != "editor"), func() {
				pendingFocusIDRef.Current = "settings-sections"
				setNarrowPane("sections")
			}),
			segmentedChip("settings-narrow-list", "Settings", m.Color{}, narrowPane == "list", func() {
				pendingFocusIDRef.Current = "settings-list-" + selectedSec
				setNarrowPane("list")
			}),
			segmentedChip("settings-narrow-ed", "Editor", m.Color{}, narrowPane == "editor", func() {
				if activeSetting != nil {
					pendingFocusKeyRef.Current = activeSetting.GetKey()
				}
				setNarrowPane("editor")
			}),
		).Gap(L.GapInline).Style(m.NewStyle().Align(m.AlignCenter).MinW(0).Clip())
	}
	isNonSelectable := func(r secRow) bool { return r.IsHeader || r.IsSpacer }
	secIdx := -1
	firstSelectable := -1
	for i, r := range secRows {
		if isNonSelectable(r) {
			continue
		}
		if firstSelectable < 0 {
			firstSelectable = i
		}
		if r.Key == selectedSec {
			secIdx = i
			break
		}
	}
	if secIdx < 0 && strings.TrimSpace(secFilter) == "" && firstSelectable >= 0 {
		secIdx = firstSelectable
	}
	selectSectionAt := func(idx int) {
		if idx < 0 || idx >= len(secRows) {
			return
		}
		if !isNonSelectable(secRows[idx]) {
			if secRows[idx].Key != selectedSec {
				pendingFocusKeyRef.Current = ""
				pendingFocusIDRef.Current = ""
				setSelectedSec(secRows[idx].Key)
				setSelectedKey("")
			}
			return
		}
		// Skip non-selectable spacer and group header rows in the direction of movement.
		step := 1
		if secIdx >= 0 && idx < secIdx {
			step = -1
		}
		for j := idx + step; j >= 0 && j < len(secRows); j += step {
			if !isNonSelectable(secRows[j]) {
				if secRows[j].Key != selectedSec {
					pendingFocusKeyRef.Current = ""
					pendingFocusIDRef.Current = ""
					setSelectedSec(secRows[j].Key)
					setSelectedKey("")
				}
				return
			}
		}
		for j := idx - step; j >= 0 && j < len(secRows); j -= step {
			if !isNonSelectable(secRows[j]) {
				if secRows[j].Key != selectedSec {
					pendingFocusKeyRef.Current = ""
					pendingFocusIDRef.Current = ""
					setSelectedSec(secRows[j].Key)
					setSelectedKey("")
				}
				return
			}
		}
	}

	dimSelBG := unfocusedSelBG(th)

	filterControls := []m.Node{
		m.Input(m.InputProps{
			ID:          "sec-filter",
			Value:       &secFilter,
			Placeholder: "Filter sections…",
			Rounded:     m.RadiusNone,
			OnChange:    setSecFilter,
			OnSubmit: func(string) {
				if secIdx < 0 && firstSelectable >= 0 {
					selectSectionAt(firstSelectable)
				}
				if len(secRows) > 0 && appHandle.SetFocus != nil {
					appHandle.SetFocus("settings-sections")
				}
			},
			OnKeyDown: func(ev *m.KeyEvent) {
				if ev.Mod != m.ModNone {
					return
				}
				switch ev.Key {
				case m.KeyDown:
					ev.StopPropagation()
					ev.PreventDefault()
					if secIdx < 0 && firstSelectable >= 0 {
						selectSectionAt(firstSelectable)
					}
					if len(secRows) > 0 && appHandle.SetFocus != nil {
						appHandle.SetFocus("settings-sections")
					}
				case m.KeyEscape:
					ev.StopPropagation()
					ev.PreventDefault()
					if secFilter != "" {
						setSecFilter("")
					} else if len(secRows) > 0 && appHandle.SetFocus != nil {
						appHandle.SetFocus("settings-sections")
					}
				}
			},
			Style: formInputStyle(th).Grow(1).MinW(0),
		}),
	}
	if secFilter != "" {
		filterControls = append(filterControls, uiBtn("sec-filter-clear", "Clear", m.ButtonText, m.RoleDefault, false, func() {
			setSecFilter("")
		}))
	}

	secScrolls := len(secRows) > max(1, winH-10)
	secRightPad := max(0, L.PaneX-1)
	if secScrolls {
		secRightPad = L.ScrollGap
	}
	filterRightPad := secRightPad
	if secScrolls {
		filterRightPad = L.ScrollGap + 1
	}

	var leftBody m.Node
	if len(secRows) == 0 {
		leftBody = m.Box(m.Props{
			Style: m.NewStyle().WPct(100).Grow(1).PadTRBL(0, L.PaneX, 1, L.PaneX),
		}, m.Text(fmt.Sprintf("No sections match %q.", strings.TrimSpace(secFilter)),
			m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)))
	} else {
		leftBody = m.Box(m.Props{
			Style: m.NewStyle().WPct(100).Grow(1).MinH(0).PadTRBL(0, 0, 1, 0),
			OnFocusCapture: func(*m.FocusEvent) {
				secListFocusedRef.Current = true
				setSecListFocused(true)
			},
			OnBlurCapture: func(*m.FocusEvent) {
				secListFocusedRef.Current = false
				setSecListFocused(false)
			},
			// Intercept Enter and Right in capture phase before VirtualList stops Enter propagation,
			// while keeping single left-click selection-only on settings-sections.
			OnKeyDownCapture: func(ev *m.KeyEvent) {
				if !secListFocusedRef.Current || ev.Mod != m.ModNone {
					return
				}
				if ev.Key != m.KeyEnter && ev.Key != m.KeyRight {
					return
				}
				targetIdx := secIdx
				if targetIdx < 0 {
					targetIdx = firstSelectable
				}
				if targetIdx < 0 || targetIdx >= len(secRows) || isNonSelectable(secRows[targetIdx]) {
					return
				}
				ev.StopPropagation()
				ev.PreventDefault()
				curSecKey := secRows[targetIdx].Key
				secChanged := curSecKey != selectedSec
				if secChanged {
					selectSectionAt(targetIdx)
				}
				if appHandle.SetFocus == nil {
					return
				}
				if curSecKey == appearanceSectionKey {
					if secChanged {
						pendingFocusIDRef.Current = "pref-mode-auto"
					} else {
						appHandle.SetFocus("pref-mode-auto")
					}
					return
				}
				if listResp != nil {
					for _, s := range listResp.GetSettings() {
						if !s.GetInternal() && s.GetEntryOf() == "" && cmp.Or(s.GetPlace(), s.GetSection()) == curSecKey {
							paneChanged := false
							if narrowSingle {
								paneChanged = narrowPane != "list"
								setNarrowPane("list")
							}
							if secChanged || paneChanged {
								pendingFocusIDRef.Current = "settings-list-" + curSecKey
							} else {
								appHandle.SetFocus("settings-list-" + curSecKey)
							}
							return
						}
					}
				}
			},
		}, m.VirtualList(m.VirtualListProps[secRow]{
			ID:         "settings-sections",
			AutoFocus:  true,
			Items:      secRows,
			Selected:   &secIdx,
			ItemHeight: 1,
			ItemKey:    func(r secRow) string { return r.Key },
			Style:      m.NewStyle().WPct(100).HPct(100),
			OnSelect:   func(i int, _ secRow) { selectSectionAt(i) },
			OnActivate: func(i int, r secRow) {
				if isNonSelectable(r) {
					return
				}
				selectSectionAt(i)
			},
			RenderItem: func(r secRow, _ int, selected, focused bool) m.Node {
				if r.IsSpacer {
					return m.Box(m.Props{Style: m.NewStyle().WPct(100).H(1).Fixed()})
				}
				if r.IsHeader {
					return listGroupHeader(L, th, r.Title)
				}
				rowFocused := focused || secListFocused
				titleSt := m.NewStyle().Grow(1).MinW(0).Truncate()
				if selected && rowFocused {
					titleSt = titleSt.FGColor(th.FGHighlightStrong).BGColor(th.FGHighlightBG).Bold()
				} else if selected {
					titleSt = titleSt.FGColor(th.FG).BGColor(dimSelBG)
				}
				rowItems := []m.Node{m.Text(r.Title, titleSt)}
				if r.Changed > 0 {
					badgeSt := m.NewStyle().Fixed().NoWrapText().FGColor(th.Warning).PadTRBL(0, 0, 0, 1)
					if selected && rowFocused {
						badgeSt = badgeSt.BGColor(th.FGHighlightBG).Bold()
					} else if selected {
						badgeSt = badgeSt.BGColor(dimSelBG)
					}
					rowItems = append(rowItems, m.Text(fmt.Sprintf("(%d)", r.Changed), badgeSt))
				}
				return listRowFocus(L, th, selected, rowFocused, secRightPad,
					m.HStack(rowItems...).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)),
				)
			},
		}))
	}

	leftHeaderLeft := m.Node(m.Text("Sections", m.NewStyle().FGColor(th.FGHighlight).Bold().NoWrapText()))
	if isSinglePane {
		leftHeaderLeft = singleStageSwitcher
	}
	leftColSt := L.listColStyle(th)
	if isSinglePane {
		leftColSt = m.NewStyle().Grow(1).MinW(0).HPct(100).Col()
	} else if selectedSec == appearanceSectionKey {
		if w := appearanceLeftColW(L, win.W); w != L.ListColW {
			leftColSt = leftColSt.W(w)
		}
	}
	leftCol := m.Box(m.Props{Style: leftColSt},
		paneHeader(L, th,
			leftHeaderLeft,
			refreshBtn("sec-reload", "Refresh", reload),
		),
		m.Box(m.Props{Style: m.NewStyle().WPct(100).Fixed().PadTRBL(1, filterRightPad, 1, max(0, L.PaneX-1))},
			m.HStack(filterControls...).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)),
		),
		leftBody,
	)

	// Center and right pane.
	var rightPane m.Node
	var narrowSettingsList *m.Element
	var narrowEditorCol *m.Element
	if selectedSec == appearanceSectionKey {
		appearanceViewH := max(1, winH-6)
		appearanceScrolls := appearanceContentHeight(L, win.W, winH, shortH, p.prefs, th.Mode.String()) > appearanceViewH
		rightPane = m.Box(m.Props{
			Style: m.NewStyle().Grow(1).MinW(0).HPct(100).Col(),
			OnKeyDownCapture: func(ev *m.KeyEvent) {
				if pendingConsent != nil || anyUIModalOpen() || ev.Key != m.KeyEscape || ev.Mod != m.ModNone {
					return
				}
				ev.StopPropagation()
				ev.PreventDefault()
				if appHandle.SetFocus != nil {
					appHandle.SetFocus("settings-sections")
				}
			},
		},
			paneHeader(L, th,
				m.Text("Appearance", m.NewStyle().FGColor(th.FGHighlight).Bold().NoWrapText()),
				m.Text("Local preferences", m.NewStyle().FGColor(th.FGSecondary).NoWrapText().Fixed()),
			),
			m.ScrollView(m.ScrollViewProps{
				ID:        "settings-appearance-scroll",
				Focusable: appearanceScrolls,
				Style:     m.NewStyle().WPct(100).Grow(1),
			}, renderAppearancePane(L, th, winH, shortH, appearanceScrolls, p.prefs, p.onPrefsChange)),
		)
	} else {
		winW := win.W
		if winW <= 0 {
			winW = 180
		}
		listColStyle := m.NewStyle().Grow(2).MinW(32).HPct(100).Col().
			WithBorder(m.BorderSingle, m.BorderRight).WithBorderColor(th.Border)
		editorColStyle := m.NewStyle().Grow(3).MinW(44).HPct(100).Col()
		availW := winW - L.ListColW
		listW := max(32, (availW*2)/5)
		editorW := max(44, availW-listW)
		if isSinglePane {
			listColStyle = m.NewStyle().Grow(1).MinW(0).HPct(100).Col()
			editorColStyle = m.NewStyle().Grow(1).MinW(0).HPct(100).Col()
			editorW = winW
		} else if showNarrowSwitcher {
			if narrowPane == "editor" {
				listColStyle = L.listColStyle(th)
				editorColStyle = m.NewStyle().Grow(1).MinW(0).HPct(100).Col()
				editorW = max(20, winW-L.ListColW)
			} else {
				listColStyle = m.NewStyle().Grow(1).MinW(0).HPct(100).Col()
				editorColStyle = m.NewStyle().Grow(1).MinW(0).HPct(100).Col()
				editorW = max(20, winW-L.ListColW)
			}
		}
		stackSave := win.W > 0 && editorW < 56
		editorContentW := max(20, min(editorW, L.MaxFormW)-L.PaneX*2)
		editorViewH := max(1, winH-6)

		midTitle := activeSectionTitle
		if listResp != nil {
			midTitle = fmt.Sprintf("%s (%d)", activeSectionTitle, len(secSettings))
		}

		sIdx := 0
		for i, s := range secSettings {
			if activeSetting != nil && s.GetKey() == activeSetting.GetKey() {
				sIdx = i
				break
			}
		}

		var midHeader m.Node
		if isSinglePane {
			midHeader = paneHeader(L, th,
				singleStageSwitcher,
				m.Text(midTitle, m.NewStyle().FGColor(th.FGSecondary).NoWrapText().Truncate()),
			)
		} else if showNarrowSwitcher {
			var midSwitchBtn m.Node
			if narrowPane == "editor" {
				midSwitchBtn = segmentedChip("settings-narrow-sec", "Sections", m.Color{}, false, func() {
					pendingFocusIDRef.Current = "settings-sections"
					setNarrowPane("sections")
				})
			} else {
				midSwitchBtn = segmentedChip("settings-narrow-ed", "Editor", m.Color{}, false, func() {
					if activeSetting != nil {
						pendingFocusKeyRef.Current = activeSetting.GetKey()
					}
					setNarrowPane("editor")
				})
			}
			midHeader = paneHeader(L, th,
				m.Text(midTitle, m.NewStyle().FGColor(th.FGHighlight).Bold().Truncate()),
				midSwitchBtn,
			)
		} else {
			midHeader = paneHeader(L, th,
				m.Text(midTitle, m.NewStyle().FGColor(th.FGHighlight).Bold().Truncate()),
				nil,
			)
		}
		midChildren := []m.Node{midHeader}
		if loading && listResp == nil {
			midChildren = append(midChildren, m.Box(m.Props{
				Style: m.NewStyle().WPct(100).Fixed().PadXY(L.PaneX, L.PaneY),
			}, m.Spinner(m.SpinnerProps{Label: "Loading settings…"})))
		} else if loadErr != "" {
			midChildren = append(midChildren, m.Box(m.Props{
				Style: m.NewStyle().WPct(100).Fixed().PadXY(L.PaneX, L.PaneY),
			}, m.Text(loadErr, m.NewStyle().FGColor(th.Error).WrapMode(m.WrapWord))))
		}

		if len(secSettings) == 0 {
			if !(loading && listResp == nil) && loadErr == "" {
				midChildren = append(midChildren, m.Box(m.Props{
					Style: m.NewStyle().WPct(100).Grow(1).PadXY(L.PaneX, L.PaneY),
				}, m.Text("No editable settings in this section.",
					m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord))))
			}
		} else {
			hasChanged := false
			for _, s := range secSettings {
				if s.GetChanged() {
					hasChanged = true
					break
				}
			}
			midScrolls := len(secSettings) > max(1, winH-8)
			focusSettingControl := func(s *configv1.Setting) {
				if s == nil || appHandle.SetFocus == nil {
					return
				}
				key := s.GetKey()
				if showNarrowSwitcher && narrowPane != "editor" {
					pendingFocusKeyRef.Current = key
					setNarrowPane("editor")
					return
				}
				if s.GetCustom() {
					appHandle.SetFocus("cfg-open-domain-" + key)
					return
				}
				if s.GetCoveredBy() != "" {
					appHandle.SetFocus("cfg-jump-owner-" + key)
					return
				}
				optsCount := len(s.GetOptions())
				if optsCount == 0 {
					optsCount = len(s.GetNames())
				}
				if key == activeKey && len(activeOpts) > 0 {
					optsCount = len(activeOpts)
				}
				if s.GetLocked() != "" {
					if s.GetKind() == configv1.Kind_KIND_TABLE {
						appHandle.SetFocus("cfg-table-yaml-" + key)
						return
					}
					if optsCount > pickerFilterThreshold {
						appHandle.SetFocus("cfg-opt-filter-" + key)
						return
					}
					if optsCount > 0 {
						appHandle.SetFocus("cfg-opt-list-" + key)
						return
					}
					if s.GetPicks() != "" && (key != activeKey || optLoading || !optFromServer) {
						pendingFocusKeyRef.Current = key
					}
					return
				}
				if s.GetKind() == configv1.Kind_KIND_TOGGLE {
					appHandle.SetFocus("cfg-bool-" + key)
					return
				}
				if optsCount > pickerFilterThreshold {
					appHandle.SetFocus("cfg-opt-filter-" + key)
					return
				}
				if optsCount > 0 {
					appHandle.SetFocus("cfg-opt-list-" + key)
					return
				}
				if s.GetPicks() != "" {
					if key != activeKey || optLoading || !optFromServer {
						pendingFocusKeyRef.Current = key
						return
					}
					if optResp == nil || !optResp.GetAllowCustom() {
						return
					}
				}
				switch s.GetKind() {
				case configv1.Kind_KIND_LIST:
					appHandle.SetFocus("cfg-list-add-" + key)
				case configv1.Kind_KIND_TABLE:
					appHandle.SetFocus("cfg-table-yaml-" + key)
				default:
					appHandle.SetFocus("cfg-in-" + key)
				}
			}
			midChildren = append(midChildren, m.Box(m.Props{
				Style: m.NewStyle().WPct(100).Grow(1).MinH(0).PadTRBL(1, 0, 1, 0),
				OnFocusCapture: func(*m.FocusEvent) {
					settingsListFocusedRef.Current = true
				},
				OnBlurCapture: func(*m.FocusEvent) {
					settingsListFocusedRef.Current = false
				},
				// Move focus to the right editor pane strictly on Enter or Right, keeping single-click selection-only.
				OnKeyDownCapture: func(ev *m.KeyEvent) {
					if !settingsListFocusedRef.Current || ev.Mod != m.ModNone {
						return
					}
					if ev.Key == m.KeyLeft || ev.Key == m.KeyEscape {
						ev.StopPropagation()
						ev.PreventDefault()
						if showNarrowSwitcher && (isSinglePane || narrowPane == "editor") {
							pendingFocusIDRef.Current = "settings-sections"
							setNarrowPane("sections")
							return
						}
						if appHandle.SetFocus != nil {
							appHandle.SetFocus("settings-sections")
						}
						return
					}
					if ev.Key != m.KeyEnter && ev.Key != m.KeyRight {
						return
					}
					if sIdx < 0 || sIdx >= len(secSettings) {
						return
					}
					ev.StopPropagation()
					ev.PreventDefault()
					s := secSettings[sIdx]
					setSelectedKey(s.GetKey())
					focusSettingControl(s)
				},
			}, m.VirtualList(m.VirtualListProps[*configv1.Setting]{
				ID:         "settings-list-" + selectedSec,
				Items:      secSettings,
				Selected:   &sIdx,
				ItemHeight: 1,
				ItemKey:    func(s *configv1.Setting) string { return s.GetKey() },
				Style:      m.NewStyle().WPct(100).HPct(100),
				OnSelect: func(_ int, s *configv1.Setting) {
					if s.GetKey() != selectedKey {
						pendingFocusKeyRef.Current = ""
					}
					setSelectedKey(s.GetKey())
				},
				OnActivate: func(_ int, s *configv1.Setting) {
					setSelectedKey(s.GetKey())
				},
				RenderItem: func(s *configv1.Setting, _ int, selected, focused bool) m.Node {
					titleSt := m.NewStyle().Grow(1).MinW(0).Truncate()
					valText := decodeDisplayValue(s)
					isEmptyVal := valText == "Default" || valText == "(unset)"
					valSt := m.NewStyle().MaxWPct(45).Fixed().Truncate().FGColor(th.FGSecondary).PadTRBL(0, 0, 0, 1)
					if isEmptyVal {
						valSt = valSt.Italic()
					}
					if selected && focused {
						titleSt = titleSt.FGColor(th.FGHighlightStrong).BGColor(th.FGHighlightBG).Bold()
						if isEmptyVal {
							valSt = valSt.FGColor(m.Mix(th.FGHighlightBG, th.FGHighlight, 0.72)).BGColor(th.FGHighlightBG)
						} else {
							valSt = valSt.FGColor(th.FGHighlight).BGColor(th.FGHighlightBG)
						}
					} else if selected {
						titleSt = titleSt.FGColor(th.FG).BGColor(dimSelBG)
						valSt = valSt.FGColor(th.FGSecondary).BGColor(dimSelBG)
					}
					rowItems := make([]m.Node, 0, 3)
					if hasChanged {
						markText := " "
						markSt := m.NewStyle().W(2).Fixed().NoWrapText()
						if s.GetChanged() {
							markText = "·"
							markSt = markSt.FGColor(th.Warning)
						}
						if selected && focused {
							markSt = markSt.BGColor(th.FGHighlightBG)
						} else if selected {
							markSt = markSt.BGColor(dimSelBG)
						}
						rowItems = append(rowItems, m.Text(markText, markSt))
					}
					rowItems = append(rowItems,
						m.Text(state.CleanText(cmp.Or(s.GetTitle(), s.GetKey())), titleSt),
						m.Text(valText, valSt),
					)
					content := m.HStack(rowItems...).Style(m.NewStyle().WPct(100).Align(m.AlignCenter))
					rightPad := max(0, L.PaneX-1)
					if midScrolls {
						rightPad = L.ScrollGap
					}
					return listRowFocus(L, th, selected, focused, rightPad, content)
				},
			})))
		}

		settingsList := m.Box(m.Props{Style: listColStyle}, midChildren...)

		editorHeaderTitle := "Setting Details"
		var editorHeaderRight m.Node
		var editorNodes []m.Node
		outerPadY := max(1, L.PaneY) * 2
		editorContentH := outerPadY + 1
		if activeSetting != nil {
			s := activeSetting
			key := s.GetKey()
			editorHeaderTitle = cmp.Or(state.CleanText(s.GetTitle()), key)
			coveredBy := strings.TrimSpace(s.GetCoveredBy())
			var ownerSetting *configv1.Setting
			if coveredBy != "" && listResp != nil {
				for _, cand := range listResp.GetSettings() {
					if cand.GetKey() == coveredBy {
						ownerSetting = cand
						break
					}
				}
			}
			disabled := s.GetLocked() != "" || coveredBy != ""
			hasReset := !s.GetCustom() && coveredBy == "" && s.GetChanged() && !disabled
			kindLabel := settingKindLabel(s.GetKind())
			if len(activeOpts) > 0 {
				kindLabel = "Picker"
			}
			editorHeaderRight = statusTag(th, kindLabel, th.FGSecondary)

			unitTag := ""
			if s.GetKind() == configv1.Kind_KIND_NUMBER || s.GetKind() == configv1.Kind_KIND_DURATION {
				unitTag = s.GetInputTag()
			}

			dirty := (s.GetSecret() && editBuf != "") || (!s.GetSecret() && editBuf != decodeEditValue(s))

			submitEdited := func(raw string) {
				if disabled || s.GetCustom() {
					return
				}
				if s.GetSecret() && raw == "" {
					return
				}
				if !s.GetSecret() && raw == decodeEditValue(s) {
					return
				}
				enc, err := encodeEditValue(s, raw)
				if err != nil {
					setValErr(err.Error())
					return
				}
				saveSetting(key, enc, unitTag, false)
			}

			// Compact 1-2 line header metadata so wide-short terminals keep the picker above the fold.
			var topBlock []m.Node
			topBlockH := 0
			if isSinglePane {
				topBlock = append(topBlock, m.Text(editorHeaderTitle, m.NewStyle().FGColor(th.FGHighlight).Bold().WrapMode(m.WrapWord)))
				topBlockH += settingsWrappedLines(editorHeaderTitle, editorContentW)
			}
			if h := state.CleanText(s.GetHelp()); h != "" {
				topBlock = append(topBlock, m.Text(h, m.NewStyle().WrapMode(m.WrapWord)))
				topBlockH += settingsWrappedLines(h, editorContentW)
			} else if d := state.CleanText(s.GetDescription()); d != "" {
				topBlock = append(topBlock, m.Text(d, m.NewStyle().WrapMode(m.WrapWord)))
				topBlockH += settingsWrappedLines(d, editorContentW)
			}

			metaPair := func(widths *[]int, label, value string, labelFG m.Color, valSt m.Style) m.Node {
				if !labelFG.IsSet() {
					labelFG = th.FGSecondary
				}
				*widths = append(*widths, m.StringWidth(label)+1+m.StringWidth(value))
				return m.HStack(
					m.Text(label, m.NewStyle().FGColor(labelFG).NoWrapText().Fixed()),
					m.Text(value, valSt.MinW(0).Truncate()),
				).Gap(1).Style(m.NewStyle().Align(m.AlignCenter).MaxWPct(100).MinW(0).Clip())
			}

			curVal := decodeDisplayValue(s)
			curDefault := curVal == "Default"
			curUnset := curVal == "(unset)"
			defVal := ""
			if !s.GetSecret() {
				defVal = decodeDefaultDisplay(s)
			}
			defEmpty := defVal == "" || defVal == "(empty)"

			metaLine1 := make([]m.Node, 0, 3)
			metaLine1Widths := make([]int, 0, 3)
			if curDefault || curUnset {
				metaLine1 = append(metaLine1, metaPair(&metaLine1Widths, "Current:", curVal, th.FGSecondary, m.NewStyle().FGColor(th.FGSecondary).Italic()))
			} else {
				metaLine1 = append(metaLine1, metaPair(&metaLine1Widths, "Current:", curVal, th.FGSecondary, m.NewStyle().FGColor(th.FG)))
			}
			if !s.GetSecret() && defVal != "" && !(curDefault && defEmpty) && defVal != curVal {
				defSt := m.NewStyle().FGColor(th.FG)
				if defEmpty {
					defSt = m.NewStyle().FGColor(th.FGSecondary).Italic()
				}
				metaLine1 = append(metaLine1, metaPair(&metaLine1Widths, "Default:", defVal, th.FGSecondary, defSt))
			}
			if s.GetSource() == configv1.Source_SOURCE_ENVIRONMENT && s.GetVariable() != "" {
				metaLine1 = append(metaLine1, metaPair(&metaLine1Widths, "Source:", s.GetVariable(), th.FGSecondary, m.NewStyle().FGColor(th.Primary)))
			} else if s.GetSource() == configv1.Source_SOURCE_MANAGED {
				metaLine1 = append(metaLine1, metaPair(&metaLine1Widths, "Source:", "Managed", th.FGSecondary, m.NewStyle().FGColor(th.Warning)))
			}

			metaParts2 := []string{key}
			if env := s.GetEnv(); len(env) > 0 {
				metaParts2 = append(metaParts2, strings.Join(env, ", "))
			}
			if b := state.CleanText(s.GetBounds()); b != "" {
				metaParts2 = append(metaParts2, "Range: "+b)
			}
			if cb := state.CleanText(s.GetCoveredBy()); cb != "" {
				metaParts2 = append(metaParts2, "Set by: "+cb)
			}
			metaLine2Text := strings.Join(metaParts2, " · ")

			topBlock = append(topBlock,
				m.VStack(
					m.HStack(metaLine1...).Gap(0).Style(m.NewStyle().WPct(100).GapXY(L.GapCol, 0).WrapItems().Align(m.AlignCenter)),
					m.Text(metaLine2Text, m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)),
				).Gap(0),
			)
			topBlockH += settingsWrapRowLines(metaLine1Widths, L.GapCol, editorContentW)
			topBlockH += settingsWrappedLines(metaLine2Text, editorContentW)
			if locked := state.CleanText(s.GetLocked()); locked != "" {
				topBlock = append(topBlock, m.HStack(
					m.Text("Locked:", m.NewStyle().FGColor(th.Warning).NoWrapText().Fixed()),
					m.Text(locked, m.NewStyle().FGColor(th.Warning).Grow(1).MinW(0).WrapMode(m.WrapWord)),
				).Gap(1).Style(m.NewStyle().WPct(100).Align(m.AlignStart)))
				topBlockH += settingsWrappedLines(locked, max(1, editorContentW-m.StringWidth("Locked:")-1))
			}
			if valErr != "" {
				topBlock = append(topBlock, m.Text(valErr, m.NewStyle().FGColor(th.Error).WrapMode(m.WrapWord)))
				topBlockH += settingsWrappedLines(valErr, editorContentW)
			}
			if len(activeOpts) == 0 && optResp != nil && !(optFromServer && !optResp.GetAllowCustom() && s.GetPicks() != "") {
				if note := state.CleanText(optResp.GetNote()); note != "" {
					topBlock = append(topBlock, m.Text(note, m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)))
					topBlockH += settingsWrappedLines(note, editorContentW)
				}
			}

			// Build the setting editor control based on custom flag, kind, and server options.
			var control m.Node
			controlH := 1
			switch {
			case s.GetCustom():
				dom := s.GetDomain()
				target := cmp.Or(dom.GetDomain(), s.GetSection())
				domainLabel := cmp.Or(state.CleanText(dom.GetLabel()), state.CleanText(dom.GetDomain()), activeSectionTitle, "Settings")
				customMsg := fmt.Sprintf("Managed through %s. Open the dedicated view to make changes.", domainLabel)
				customRows := []m.Node{
					m.Text(customMsg, m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)),
					m.HStack(
						uiBtn("cfg-open-domain-"+key, "Open in "+domainLabel, m.ButtonSolid, m.RolePrimary, false, func() {
							if p.openView != nil {
								p.openView(target)
							}
						}),
					).Gap(L.GapInline),
				}
				control = m.VStack(customRows...).Gap(L.GapBlock).Style(m.NewStyle().WPct(100))
				controlH = settingsWrappedLines(customMsg, editorContentW) + L.GapBlock + 1

			case coveredBy != "":
				ownerTitle := coveredBy
				if ownerSetting != nil {
					ownerTitle = cmp.Or(state.CleanText(ownerSetting.GetTitle()), coveredBy)
				}
				coveredMsg := fmt.Sprintf("Set automatically by %s. Edit that setting to change this value.", ownerTitle)
				ownerTargetSec := selectedSec
				if ownerSetting != nil {
					ownerTargetSec = cmp.Or(ownerSetting.GetPlace(), ownerSetting.GetSection())
				}
				ownerKey := coveredBy
				control = m.VStack(
					m.Text(coveredMsg, m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)),
					m.HStack(
						uiBtn("cfg-jump-owner-"+key, "Jump to "+ownerTitle, m.ButtonSolid, m.RolePrimary, false, func() {
							setSecFilter("")
							setSelectedSec(ownerTargetSec)
							setSelectedKey(ownerKey)
							if narrowTwoPane {
								setNarrowPane("editor")
							}
							pendingFocusKeyRef.Current = ownerKey
						}),
					).Gap(L.GapInline),
				).Gap(L.GapBlock).Style(m.NewStyle().WPct(100))
				controlH = settingsWrappedLines(coveredMsg, editorContentW) + L.GapBlock + 1

			case s.GetKind() == configv1.Kind_KIND_TOGGLE:
				checked := strings.EqualFold(decodeSettingYAML(s.GetValue()), "true")
				swLabel := "Disabled"
				if checked {
					swLabel = "Enabled"
				}
				control = uiSwitch("cfg-bool-"+key, checked, disabled, swLabel, func(v bool) {
					enc, _ := icebath.EncodeValue(v)
					saveSetting(key, enc, "", false)
				})
				controlH = 1

			case len(activeOpts) > 0:
				isMulti := (optResp != nil && optResp.GetMulti()) || s.GetKind() == configv1.Kind_KIND_LIST || s.GetPicker().GetMulti()
				allowCustom := optResp != nil && optResp.GetAllowCustom()
				optNote := ""
				if optResp != nil {
					optNote = state.CleanText(optResp.GetNote())
				}

				rawListVal := strings.TrimSpace(s.GetValue())
				if rawListVal == "" {
					rawListVal = s.GetDefaultValue()
				}
				curListVals := icebath.ValueList(rawListVal)
				curScalarVal := decodeSettingYAML(s.GetValue())

				isOptionCurrent := func(o *configv1.Option) bool {
					if optFromServer {
						return o.GetCurrent()
					}
					if isMulti {
						return o.GetCurrent() || slices.Contains(curListVals, o.GetValue())
					}
					return o.GetCurrent() || o.GetValue() == curScalarVal
				}

				filteredRows := filterPickerOptions(activeOpts, optFilter)
				curOptIdx := optSelIdx
				if len(filteredRows) == 0 {
					curOptIdx = -1
				} else if curOptIdx < 0 {
					curOptIdx = 0
				} else if curOptIdx >= len(filteredRows) {
					curOptIdx = len(filteredRows) - 1
				}

				activateOption := func(opt *configv1.Option) {
					if opt == nil || disabled || opt.GetUnavailable() {
						return
					}
					if isMulti {
						val := opt.GetValue()
						var next []string
						if slices.Contains(curListVals, val) {
							next = slices.DeleteFunc(slices.Clone(curListVals), func(x string) bool { return x == val })
						} else {
							next = append(slices.Clone(curListVals), val)
						}
						enc, err := icebath.EncodeValue(next)
						if err != nil {
							setValErr(err.Error())
							return
						}
						if len(opt.GetSets()) > 0 {
							kvs := buildOptionSetAll(key, enc, "", opt.GetSets())
							saveAllSettings(key, kvs, false)
							return
						}
						saveSetting(key, enc, "", false)
						return
					}
					enc, err := encodeEditValue(s, opt.GetValue())
					if err != nil {
						setValErr(err.Error())
						return
					}
					if len(opt.GetSets()) > 0 {
						kvs := buildOptionSetAll(key, enc, "", opt.GetSets())
						saveAllSettings(key, kvs, false)
						return
					}
					saveSetting(key, enc, "", false)
				}

				hasFilter := len(activeOpts) > pickerFilterThreshold
				hasCustom := allowCustom && !disabled
				showOptCount := editorContentW >= 34
				stackOptFilter := editorContentW < 34
				filterRowH := 1
				if hasFilter {
					if stackOptFilter {
						filterRowH = 2 + L.GapBlock
					} else {
						filterRowW := 16 + L.GapInline + 9
						if showOptCount {
							filterRowW += m.StringWidth(fmt.Sprintf("%d/%d", len(filteredRows), len(activeOpts))) + L.GapInline
						}
						if optFilter != "" {
							filterRowW += m.StringWidth("Clear") + L.GapInline
						}
						if filterRowW > editorContentW {
							filterRowH = 2
						}
					}
				}
				customRowH := 1
				if stackSave {
					customRowH = 2 + L.GapBlock
				}
				optNoteLines := settingsWrappedLines(optNote, editorContentW)
				// Base 14 accounts for app/pane chrome (6), outer vertical padding (2),
				// divider with gaps (3), and 1-line help plus 2 metadata lines (3).
				pickerOverhead := topBlockH - 3
				if optNote != "" {
					pickerOverhead += optNoteLines + L.GapBlock
				}
				if hasFilter {
					pickerOverhead += filterRowH + L.GapBlock
				}
				if hasCustom {
					pickerOverhead += customRowH + L.GapBlock
				}
				if hasReset {
					pickerOverhead += 1 + L.GapBlock
				}
				pickerMaxH := max(4, min(12, winH-14-pickerOverhead))
				pickerH := min(max(1, len(filteredRows)), pickerMaxH)
				pickerScrolls := len(filteredRows) > pickerH
				optRightPad := 0
				scrollW := 0
				if pickerScrolls {
					optRightPad = L.ScrollGap
					scrollW = 1
				}

				hasCurrentOpt := false
				pickerTitleColW := 0
				for _, r := range filteredRows {
					if isOptionCurrent(r.opt) {
						hasCurrentOpt = true
					}
					if r.detail != "" {
						if w := m.StringWidth(r.title); w > pickerTitleColW {
							pickerTitleColW = w
						}
					}
				}
				showMark := isMulti || hasCurrentOpt
				rowAvailW := max(20, editorW-L.PaneX*2-optRightPad-scrollW-4)
				maxTitleCap := max(12, min(38, rowAvailW*55/100))
				if pickerTitleColW > maxTitleCap {
					pickerTitleColW = maxTitleCap
				}

				var selectedOpt *configv1.Option
				if curOptIdx >= 0 && curOptIdx < len(filteredRows) {
					selectedOpt = filteredRows[curOptIdx].opt
				}

				pickerParts := make([]m.Node, 0, 4)
				if optNote != "" {
					pickerParts = append(pickerParts, m.Text(optNote, m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)))
				}
				if len(activeOpts) > pickerFilterThreshold {
					handleFilterKey := func(ev *m.KeyEvent) {
						switch {
						case ev.Key == m.KeyEscape && ev.Mod == m.ModNone:
							ev.StopPropagation()
							ev.PreventDefault()
							if optFilter != "" {
								setOptFilter("")
								setOptSelIdx(0)
							} else if appHandle.SetFocus != nil {
								appHandle.SetFocus("cfg-opt-list-" + key)
							}
						case ev.Key == m.KeyUp && ev.Mod == m.ModNone:
							ev.StopPropagation()
							ev.PreventDefault()
							if len(filteredRows) > 0 {
								setOptSelIdx(max(0, curOptIdx-1))
							}
						case ev.Key == m.KeyDown && ev.Mod == m.ModNone:
							ev.StopPropagation()
							ev.PreventDefault()
							if len(filteredRows) > 0 {
								setOptSelIdx(min(len(filteredRows)-1, curOptIdx+1))
							}
						case ev.Key == m.KeyPageUp && ev.Mod == m.ModNone:
							ev.StopPropagation()
							ev.PreventDefault()
							if len(filteredRows) > 0 {
								setOptSelIdx(max(0, curOptIdx-pickerH))
							}
						case ev.Key == m.KeyPageDown && ev.Mod == m.ModNone:
							ev.StopPropagation()
							ev.PreventDefault()
							if len(filteredRows) > 0 {
								setOptSelIdx(min(len(filteredRows)-1, curOptIdx+pickerH))
							}
						}
					}
					applyDisabled := disabled || selectedOpt == nil || selectedOpt.GetUnavailable()
					filterInputWrapStyle := m.NewStyle().Grow(1).MinW(16)
					if stackOptFilter {
						filterInputWrapStyle = m.NewStyle().WPct(100)
					}
					filterInputBox := m.Box(m.Props{
						Style:          filterInputWrapStyle,
						OnFocusCapture: func(*m.FocusEvent) { setOptFilterFocused(true) },
						OnBlurCapture:  func(*m.FocusEvent) { setOptFilterFocused(false) },
					}, m.Input(m.InputProps{
						ID:          "cfg-opt-filter-" + key,
						Value:       &optFilter,
						Placeholder: "Filter options…",
						Rounded:     m.RadiusNone,
						OnChange: func(v string) {
							setOptFilter(v)
							setOptSelIdx(0)
						},
						OnSubmit: func(string) {
							if selectedOpt != nil {
								activateOption(selectedOpt)
							}
						},
						OnKeyDown: handleFilterKey,
						Style:     m.NewStyle().PadTRBL(0, 1, 0, 0).WPct(100),
					}))
					var filterTrailing []m.Node
					if showOptCount || stackOptFilter {
						filterTrailing = append(filterTrailing, m.Text(fmt.Sprintf("%d/%d", len(filteredRows), len(activeOpts)),
							m.NewStyle().FGColor(th.FGSecondary).NoWrapText().Fixed()))
					}
					if optFilter != "" {
						filterTrailing = append(filterTrailing, uiBtn("cfg-opt-filter-clear-"+key, "Clear", m.ButtonText, m.RoleDefault, false, func() {
							setOptFilter("")
							setOptSelIdx(0)
						}))
					}
					applyVariant := m.ButtonFlat
					applyRole := m.RoleDefault
					if optFilterFocused || optListFocused {
						applyVariant = m.ButtonSolid
						applyRole = m.RolePrimary
					}
					filterTrailing = append(filterTrailing, uiBtn("cfg-opt-apply-"+key, "Apply", applyVariant, applyRole, applyDisabled, func() {
						activateOption(selectedOpt)
					}))
					if stackOptFilter {
						pickerParts = append(pickerParts, m.VStack(
							filterInputBox,
							m.HStack(filterTrailing...).Gap(0).Style(m.NewStyle().WPct(100).Align(m.AlignCenter).Justify(m.JustifyEnd).GapXY(L.GapInline, 0).WrapItems()),
						).Gap(L.GapBlock).Style(m.NewStyle().WPct(100)))
					} else {
						filterRowParts := append([]m.Node{filterInputBox}, filterTrailing...)
						pickerParts = append(pickerParts, m.HStack(filterRowParts...).Gap(0).Style(
							m.NewStyle().WPct(100).Align(m.AlignCenter).GapXY(L.GapInline, 0).WrapItems(),
						))
					}
				}

				if len(filteredRows) == 0 {
					pickerParts = append(pickerParts, m.Text("No matching options.",
						m.NewStyle().FGColor(th.FGSecondary).Italic()))
				} else {
					optListNode := m.VirtualList(m.VirtualListProps[pickerRow]{
						ID:         "cfg-opt-list-" + key,
						Items:      filteredRows,
						Selected:   &curOptIdx,
						ItemHeight: 1,
						ItemKey:    func(r pickerRow) string { return r.key },
						Style:      m.NewStyle().WPct(100).HPct(100),
						OnSelect:   func(idx int, _ pickerRow) { setOptSelIdx(idx) },
						OnActivate: func(_ int, r pickerRow) { activateOption(r.opt) },
						RenderItem: func(r pickerRow, _ int, selected, focused bool) m.Node {
							pickerFocused := focused || (hasFilter && optFilterFocused)
							o := r.opt
							unavail := o.GetUnavailable()
							isCur := isOptionCurrent(o)
							markText := " "
							markSt := m.NewStyle().W(2).Fixed().NoWrapText()
							if isMulti {
								if isCur {
									markText = "✓"
									markSt = markSt.FGColor(th.Primary).Bold()
								} else {
									markText = "◦"
									markSt = markSt.FGColor(th.FGSecondary)
								}
							} else if isCur {
								markText = "●"
								markSt = markSt.FGColor(th.Primary).Bold()
							}
							badge := state.CleanText(o.GetBadge())
							if unavail && badge == "" {
								badge = "Unavailable"
							}
							titleSt := m.NewStyle().NoWrapText().Truncate()
							detailSt := m.NewStyle().FGColor(th.FGSecondary).Grow(1).MinW(0).Truncate().PadTRBL(0, 0, 0, L.GapCol)
							badgeSt := m.NewStyle().Fixed().NoWrapText().FGColor(th.FGSecondary).PadTRBL(0, 0, 0, L.GapInline)
							if unavail {
								markSt = markSt.FGColor(th.FGDisabled)
								titleSt = titleSt.FGColor(th.FGDisabled)
								detailSt = detailSt.FGColor(th.FGDisabled)
								badgeSt = badgeSt.FGColor(th.FGDisabled)
								if selected && pickerFocused {
									markSt = markSt.BGColor(th.FGHighlightBG)
									titleSt = titleSt.BGColor(th.FGHighlightBG)
									detailSt = detailSt.BGColor(th.FGHighlightBG)
									badgeSt = badgeSt.BGColor(th.FGHighlightBG)
								} else if selected {
									markSt = markSt.BGColor(dimSelBG)
									titleSt = titleSt.BGColor(dimSelBG)
									detailSt = detailSt.BGColor(dimSelBG)
									badgeSt = badgeSt.BGColor(dimSelBG)
								}
							} else if selected && pickerFocused {
								if isCur {
									markSt = markSt.FGColor(th.FGHighlightStrong).BGColor(th.FGHighlightBG).Bold()
								} else {
									markSt = markSt.FGColor(th.FGHighlight).BGColor(th.FGHighlightBG)
								}
								titleSt = titleSt.FGColor(th.FGHighlightStrong).BGColor(th.FGHighlightBG).Bold()
								detailSt = detailSt.FGColor(th.FGHighlight).BGColor(th.FGHighlightBG)
								badgeSt = badgeSt.FGColor(th.FGHighlightStrong).BGColor(th.FGHighlightBG).Bold()
							} else if selected {
								if isCur {
									markSt = markSt.FGColor(th.Primary).BGColor(dimSelBG).Bold()
									badgeSt = badgeSt.FGColor(th.Primary).BGColor(dimSelBG)
								} else {
									markSt = markSt.FGColor(th.FGSecondary).BGColor(dimSelBG)
									badgeSt = badgeSt.FGColor(th.FGSecondary).BGColor(dimSelBG)
								}
								titleSt = titleSt.FGColor(th.FG).BGColor(dimSelBG)
								detailSt = detailSt.FGColor(th.FGSecondary).BGColor(dimSelBG)
							} else if isCur {
								titleSt = titleSt.FGColor(th.FGHighlight).Bold()
								badgeSt = badgeSt.FGColor(th.Primary).Bold()
							}
							parts := make([]m.Node, 0, 4)
							if showMark {
								parts = append(parts, m.Text(markText, markSt))
							}
							if r.detail != "" && pickerTitleColW > 0 {
								parts = append(parts,
									m.Text(r.title, titleSt.W(pickerTitleColW).Fixed()),
									m.Text(r.detail, detailSt),
								)
							} else if r.detail != "" {
								parts = append(parts,
									m.Text(r.title, titleSt.MaxWPct(55).Fixed()),
									m.Text(r.detail, detailSt),
								)
							} else {
								parts = append(parts, m.Text(r.title, titleSt.Grow(1).MinW(0)))
							}
							if badge != "" {
								parts = append(parts, m.Text(badge, badgeSt))
							}
							rowContent := m.HStack(parts...).Gap(0).Style(
								m.NewStyle().WPct(100).MinW(0).Align(m.AlignCenter),
							)
							return listRowFocusPad(L, th, selected, pickerFocused, 0, optRightPad, rowContent)
						},
					})
					optListWrap := m.Box(m.Props{
						Style: m.NewStyle().WPct(100).H(pickerH).Fixed(),
						OnFocusCapture: func(*m.FocusEvent) {
							optListFocusedRef.Current = true
							setOptListFocused(true)
						},
						OnBlurCapture: func(*m.FocusEvent) {
							optListFocusedRef.Current = false
							setOptListFocused(false)
						},
						OnKeyDownCapture: func(ev *m.KeyEvent) {
							if isMulti && optListFocusedRef.Current && ev.Key == m.KeySpace && ev.Mod == m.ModNone && curOptIdx >= 0 && curOptIdx < len(filteredRows) {
								ev.StopPropagation()
								ev.PreventDefault()
								activateOption(filteredRows[curOptIdx].opt)
							}
						},
					}, optListNode)
					pickerParts = append(pickerParts, optListWrap)
				}

				if allowCustom && !disabled {
					if isMulti {
						addCustomMulti := func(raw string) {
							item := strings.TrimSpace(raw)
							if item == "" || disabled {
								return
							}
							next := slices.Clone(curListVals)
							if !slices.Contains(next, item) {
								next = append(next, item)
							}
							enc, err := icebath.EncodeValue(next)
							if err != nil {
								setValErr(err.Error())
								return
							}
							setListAddBuf("")
							saveSetting(key, enc, "", false)
						}
						hasAdd := strings.TrimSpace(listAddBuf) != ""
						addVariant := m.ButtonFlat
						addRole := m.RoleDefault
						if hasAdd {
							addVariant = m.ButtonSolid
							addRole = m.RolePrimary
						}
						customMultiSt := formInputStyle(th).Grow(1).MinW(0)
						if stackSave {
							customMultiSt = formInputStyle(th).WPct(100)
						}
						customMultiIn := m.Input(m.InputProps{
							ID:          "cfg-custom-" + key,
							Value:       &listAddBuf,
							Placeholder: "Add custom value…",
							Disabled:    disabled,
							Rounded:     m.RadiusNone,
							OnChange:    setListAddBuf,
							OnSubmit:    addCustomMulti,
							Style:       customMultiSt,
						})
						customMultiBtn := uiBtn("cfg-custom-add-"+key, "Add", addVariant, addRole, disabled || !hasAdd, func() {
							addCustomMulti(listAddBuf)
						})
						if stackSave {
							pickerParts = append(pickerParts, m.VStack(
								customMultiIn,
								m.HStack(customMultiBtn).Style(m.NewStyle().WPct(100).Justify(m.JustifyEnd)),
							).Gap(L.GapBlock).Style(m.NewStyle().WPct(100)))
						} else {
							pickerParts = append(pickerParts, m.HStack(customMultiIn, customMultiBtn).Gap(L.GapInline).Style(
								m.NewStyle().WPct(100).Align(m.AlignCenter),
							))
						}
					} else {
						saveVariant := m.ButtonFlat
						saveRole := m.RoleDefault
						if dirty {
							saveVariant = m.ButtonSolid
							saveRole = m.RolePrimary
						}
						customInSt := formInputStyle(th).Grow(1).MinW(0)
						if stackSave {
							customInSt = formInputStyle(th).WPct(100)
						}
						customInput := m.Input(m.InputProps{
							ID:          "cfg-custom-" + key,
							Value:       &editBuf,
							Placeholder: "Custom value…",
							Disabled:    disabled,
							Rounded:     m.RadiusNone,
							OnChange:    setEditBuf,
							OnSubmit:    submitEdited,
							Style:       customInSt,
						})
						saveBtn := uiBtn("cfg-save-"+key, "Save", saveVariant, saveRole, disabled || !dirty, func() {
							submitEdited(editBuf)
						})
						if stackSave {
							pickerParts = append(pickerParts, m.VStack(
								customInput,
								m.HStack(saveBtn).Style(m.NewStyle().WPct(100).Justify(m.JustifyEnd)),
							).Gap(L.GapBlock).Style(m.NewStyle().WPct(100)))
						} else {
							pickerParts = append(pickerParts, m.HStack(customInput, saveBtn).Gap(L.GapInline).Style(
								m.NewStyle().WPct(100).Align(m.AlignCenter),
							))
						}
					}
				}

				pickerGap := L.GapBlock
				control = m.VStack(pickerParts...).Gap(pickerGap).Style(m.NewStyle().WPct(100))
				controlH = 1
				if len(filteredRows) > 0 {
					controlH = pickerH
				}
				if optNote != "" {
					controlH += optNoteLines + pickerGap
				}
				if hasFilter {
					controlH += filterRowH + pickerGap
				}
				if hasCustom {
					controlH += customRowH + pickerGap
				}

			case optLoading && s.GetPicks() != "":
				control = m.Spinner(m.SpinnerProps{Label: "Loading options…"})
				controlH = 1

			case optFromServer && optResp != nil && !optResp.GetAllowCustom() && s.GetPicks() != "":
				emptyNote := state.CleanText(optResp.GetNote())
				if emptyNote == "" {
					emptyNote = "No options currently available."
				}
				control = m.Text(emptyNote, m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord))
				controlH = settingsWrappedLines(emptyNote, editorContentW)

			case s.GetKind() == configv1.Kind_KIND_LIST:
				rawList := strings.TrimSpace(s.GetValue())
				if rawList == "" {
					rawList = s.GetDefaultValue()
				}
				items, scalarOnly := decodeListItems(rawList)
				scalarOnly = scalarOnly && s.GetEntry() == nil

				removeAt := func(rmIdx int) {
					if disabled || rmIdx < 0 || rmIdx >= len(items) {
						return
					}
					next := make([]any, 0, len(items)-1)
					for i, item := range items {
						if i != rmIdx {
							next = append(next, item)
						}
					}
					enc, err := icebath.EncodeValue(next)
					if err != nil {
						setValErr(err.Error())
						return
					}
					saveSetting(key, enc, "", false)
				}

				addListItem := func(raw string) {
					trimmed := strings.TrimSpace(raw)
					if disabled || trimmed == "" {
						return
					}
					var nextElem any = trimmed
					if !scalarOnly {
						if parsed, err := icebath.DecodeValue(trimmed); err == nil && parsed != nil {
							nextElem = parsed
						}
					}
					next := append(slices.Clone(items), nextElem)
					enc, err := icebath.EncodeValue(next)
					if err != nil {
						setValErr(err.Error())
						return
					}
					setListAddBuf("")
					saveSetting(key, enc, "", false)
				}

				listParts := make([]m.Node, 0, 3)
				listBodyH := 1
				if len(items) == 0 {
					listParts = append(listParts, m.Text("No items configured.",
						m.NewStyle().FGColor(th.FGSecondary).Italic()))
				} else {
					itemRows := make([]m.Node, 0, len(items))
					for i, elem := range items {
						idx := i
						label := formatListItem(elem)
						itemRows = append(itemRows, m.HStack(
							m.Text("·", m.NewStyle().FGColor(th.FGSecondary).Fixed()),
							m.Text(label, m.NewStyle().FGColor(th.FG).Grow(1).MinW(0).Truncate()),
							uiBtn("cfg-list-rm-"+key+"-"+strconv.Itoa(idx), "Remove", m.ButtonText, m.RoleDanger, disabled, func() {
								removeAt(idx)
							}),
						).Gap(L.GapInline).Style(m.NewStyle().WPct(100).H(1).Fixed().Align(m.AlignCenter)))
					}
					maxListH := max(3, min(8, winH-17))
					listBodyH = min(len(itemRows), maxListH)
					if len(itemRows) > maxListH {
						listParts = append(listParts, m.ScrollView(m.ScrollViewProps{
							ID:        "cfg-list-scroll-" + key,
							Focusable: true,
							Style:     m.NewStyle().WPct(100).H(maxListH).Fixed(),
						}, m.VStack(itemRows...).Gap(0).Style(m.NewStyle().WPct(100).PadTRBL(0, L.ScrollGap, 0, 0))))
					} else {
						listParts = append(listParts, m.VStack(itemRows...).Gap(0).Style(m.NewStyle().WPct(100)))
					}
				}

				hasAdd := strings.TrimSpace(listAddBuf) != ""
				addVariant := m.ButtonFlat
				addRole := m.RoleDefault
				if hasAdd {
					addVariant = m.ButtonSolid
					addRole = m.RolePrimary
				}
				addInSt := formInputStyle(th).Grow(1).MinW(0)
				if stackSave {
					addInSt = formInputStyle(th).WPct(100)
				}
				addInput := m.Input(m.InputProps{
					ID:          "cfg-list-add-" + key,
					Value:       &listAddBuf,
					Placeholder: "Add item…",
					Disabled:    disabled,
					Rounded:     m.RadiusNone,
					OnChange:    setListAddBuf,
					OnSubmit:    addListItem,
					Style:       addInSt,
				})
				addBtn := uiBtn("cfg-list-add-btn-"+key, "Add", addVariant, addRole, disabled || !hasAdd, func() {
					addListItem(listAddBuf)
				})
				if stackSave {
					listParts = append(listParts, m.VStack(
						addInput,
						m.HStack(addBtn).Style(m.NewStyle().WPct(100).Justify(m.JustifyEnd)),
					).Gap(L.GapBlock).Style(m.NewStyle().WPct(100)))
					controlH = listBodyH + L.GapBlock + 2 + L.GapBlock
				} else {
					listParts = append(listParts, m.HStack(addInput, addBtn).Gap(L.GapInline).Style(
						m.NewStyle().WPct(100).Align(m.AlignCenter),
					))
					controlH = listBodyH + L.GapBlock + 1
				}
				control = m.VStack(listParts...).Gap(L.GapBlock).Style(m.NewStyle().WPct(100))

			case s.GetKind() == configv1.Kind_KIND_TABLE:
				rawTable := strings.TrimSpace(s.GetValue())
				if rawTable == "" {
					rawTable = s.GetDefaultValue()
				}
				entries := decodeTableEntries(rawTable)
				countLabel := fmt.Sprintf("%d entries", len(entries))
				if len(entries) == 1 {
					countLabel = "1 entry"
				} else if len(entries) == 0 {
					countLabel = "No entries configured"
				}

				yamlBtnLabel := "Edit raw YAML"
				if disabled {
					yamlBtnLabel = "Inspect raw YAML"
				}
				if tableEditOpen {
					yamlBtnLabel = "Hide raw YAML"
				}
				tableHdrWidths := []int{m.StringWidth(countLabel), m.StringWidth(yamlBtnLabel) + 4}
				tableActions := []m.Node{
					uiBtn("cfg-table-yaml-"+key, yamlBtnLabel, m.ButtonFlat, m.RoleDefault, false, func() {
						setTableEditOpen(!tableEditOpen)
					}),
				}
				if dom := s.GetDomain(); dom != nil {
					domLabel := cmp.Or(state.CleanText(dom.GetLabel()), state.CleanText(dom.GetDomain()), activeSectionTitle, "Settings")
					domTarget := cmp.Or(dom.GetDomain(), s.GetSection())
					domBtnLabel := "Open in " + domLabel
					tableHdrWidths = append(tableHdrWidths, m.StringWidth(domBtnLabel)+4)
					tableActions = append(tableActions, uiBtn("cfg-table-domain-"+key, domBtnLabel, m.ButtonSolid, m.RolePrimary, false, func() {
						if p.openView != nil {
							p.openView(domTarget)
						}
					}))
				}

				tableParts := []m.Node{
					m.HStack(
						m.Text(countLabel, m.NewStyle().FGColor(th.FGHighlight).Bold().NoWrapText().Grow(1).MinW(0)),
						m.HStack(tableActions...).Gap(0).Style(m.NewStyle().Align(m.AlignCenter).GapXY(L.GapInline, 0).WrapItems()),
					).Gap(0).Style(m.NewStyle().WPct(100).Align(m.AlignCenter).GapXY(L.GapInline, 0).WrapItems()),
				}
				controlH = settingsWrapRowLines(tableHdrWidths, L.GapInline, editorContentW)

				if len(entries) > 0 {
					entryRows := make([]m.Node, 0, len(entries))
					for _, e := range entries {
						rowCols := []m.Node{
							m.Text(e.key, m.NewStyle().FGColor(th.FGHighlight).Bold().NoWrapText().MaxWPct(45).Truncate()),
						}
						if e.summary != "" {
							rowCols = append(rowCols, m.Text(e.summary, m.NewStyle().FGColor(th.FGSecondary).Grow(1).MinW(0).Truncate()))
						}
						entryRows = append(entryRows, m.HStack(rowCols...).Gap(L.GapCol).Style(
							m.NewStyle().WPct(100).H(1).Fixed().Align(m.AlignCenter),
						))
					}
					maxEntriesH := max(3, min(7, winH-18))
					if tableEditOpen {
						maxEntriesH = min(4, maxEntriesH)
					}
					controlH += L.GapBlock + min(len(entryRows), maxEntriesH)
					if len(entryRows) > maxEntriesH {
						tableParts = append(tableParts, m.ScrollView(m.ScrollViewProps{
							ID:        "cfg-table-scroll-" + key,
							Focusable: true,
							Style:     m.NewStyle().WPct(100).H(maxEntriesH).Fixed(),
						}, m.VStack(entryRows...).Gap(0).Style(m.NewStyle().WPct(100).PadTRBL(0, L.ScrollGap, 0, 0))))
					} else {
						tableParts = append(tableParts, m.VStack(entryRows...).Gap(0).Style(m.NewStyle().WPct(100)))
					}
				}

				if tableEditOpen {
					saveVariant := m.ButtonFlat
					saveRole := m.RoleDefault
					if dirty {
						saveVariant = m.ButtonSolid
						saveRole = m.RolePrimary
					}
					rawInputStyle := formInputStyle(th).Grow(1).MinW(0)
					if disabled || stackSave {
						rawInputStyle = formInputStyle(th).WPct(100)
					}
					rawInput := m.Input(m.InputProps{
						ID:          "cfg-in-" + key,
						Value:       &editBuf,
						Placeholder: "{key: value}",
						ReadOnly:    disabled,
						Disabled:    false,
						AutoFocus:   true,
						Rounded:     m.RadiusNone,
						OnChange:    setEditBuf,
						OnSubmit:    submitEdited,
						Style:       rawInputStyle,
					})
					if disabled {
						controlH += L.GapBlock + 1
						tableParts = append(tableParts, rawInput)
					} else {
						saveBtn := uiBtn("cfg-save-"+key, "Save", saveVariant, saveRole, disabled || !dirty, func() {
							submitEdited(editBuf)
						})
						if stackSave {
							controlH += L.GapBlock + 2 + L.GapBlock
							tableParts = append(tableParts, m.VStack(
								rawInput,
								m.HStack(saveBtn).Style(m.NewStyle().WPct(100).Justify(m.JustifyEnd)),
							).Gap(L.GapBlock).Style(m.NewStyle().WPct(100)))
						} else {
							controlH += L.GapBlock + 1
							tableParts = append(tableParts, m.HStack(rawInput, saveBtn).Gap(L.GapInline).Style(
								m.NewStyle().WPct(100).Align(m.AlignCenter),
							))
						}
					}
				}
				control = m.VStack(tableParts...).Gap(L.GapBlock).Style(m.NewStyle().WPct(100))

			default:
				placeholder := "Enter value…"
				if s.GetSecret() {
					placeholder = "Enter new secret (leave blank to keep current)…"
				} else if def := decodeDefaultDisplay(s); def != "" && def != "(empty)" {
					placeholder = def
				}
				suffix := ""
				if unitTag != "" {
					suffix = " " + unitTag
				}
				inputSt := formInputStyle(th).Grow(1).MinW(0)
				if stackSave {
					inputSt = formInputStyle(th).WPct(100)
				}
				inputNode := m.Input(m.InputProps{
					ID:          "cfg-in-" + key,
					Value:       &editBuf,
					Password:    s.GetSecret(),
					Placeholder: placeholder,
					Suffix:      suffix,
					Disabled:    disabled,
					Rounded:     m.RadiusNone,
					OnChange:    setEditBuf,
					OnSubmit:    submitEdited,
					Style:       inputSt,
				})
				saveVariant := m.ButtonFlat
				saveRole := m.RoleDefault
				if dirty {
					saveVariant = m.ButtonSolid
					saveRole = m.RolePrimary
				}
				saveBtn := uiBtn("cfg-save-"+key, "Save", saveVariant, saveRole, disabled || !dirty, func() {
					submitEdited(editBuf)
				})
				if stackSave {
					control = m.VStack(
						inputNode,
						m.HStack(saveBtn).Style(m.NewStyle().WPct(100).Justify(m.JustifyEnd)),
					).Gap(L.GapBlock).Style(m.NewStyle().WPct(100))
					controlH = 2 + L.GapBlock
				} else {
					control = m.HStack(inputNode, saveBtn).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter))
					controlH = 1
				}
			}

			editorNodes = append(editorNodes, m.VStack(topBlock...).Gap(0), m.Divider(), control)
			editorContentH = outerPadY + topBlockH + L.GapBlock + 1 + L.GapBlock + controlH
			if hasReset {
				editorNodes = append(editorNodes, m.HStack(
					uiBtn("cfg-reset-"+key, "Reset to default", m.ButtonFlat, m.RoleWarning, false, func() {
						resetSetting(s)
					}),
				).Gap(L.GapInline))
				editorContentH += L.GapBlock + 1
			}
		} else {
			editorNodes = append(editorNodes, m.Text("Select a setting to edit.", m.NewStyle().FGColor(th.FGSecondary)))
		}

		editorScrolls := editorContentH > editorViewH
		editorExtraPadTop, editorExtraPadBottom := detailExtraPadY(L)
		if editorScrolls {
			editorExtraPadBottom = 0
		}
		editorInner := m.VStack(editorNodes...).Gap(L.GapBlock).Style(
			m.NewStyle().WPct(100).PadTRBL(editorExtraPadTop, 0, editorExtraPadBottom, 0),
		)
		editorWrapped := L.detailWrap(editorInner)
		if editorScrolls {
			editorWrapped = L.paneWrap(editorInner)
		}
		editorHeaderLeft := m.Node(m.Text(editorHeaderTitle, m.NewStyle().FGColor(th.FGHighlight).Bold().Truncate()))
		if isSinglePane {
			editorHeaderLeft = singleStageSwitcher
		}
		editorCol := m.Box(m.Props{
			Style: editorColStyle,
			OnKeyDownCapture: func(ev *m.KeyEvent) {
				if pendingConsent != nil || anyUIModalOpen() || ev.Key != m.KeyEscape || ev.Mod != m.ModNone {
					return
				}
				if optFilterFocused && optFilter != "" {
					return
				}
				ev.StopPropagation()
				ev.PreventDefault()
				targetID := "settings-list-" + selectedSec
				if isSinglePane {
					pendingFocusIDRef.Current = targetID
					setNarrowPane("list")
					return
				}
				if appHandle.SetFocus != nil {
					appHandle.SetFocus(targetID)
				}
			},
		},
			paneHeader(L, th,
				editorHeaderLeft,
				editorHeaderRight,
			),
			m.ScrollView(m.ScrollViewProps{
				ID:        "settings-editor-scroll",
				Focusable: editorScrolls,
				Style:     m.NewStyle().WPct(100).Grow(1),
			}, editorWrapped),
		)

		narrowSettingsList = settingsList
		narrowEditorCol = editorCol
		rightPane = m.Box(m.Props{Style: m.NewStyle().Grow(1).MinW(0).HPct(100).Row()},
			settingsList,
			editorCol,
		)
	}

	// Config consent confirmation modal.
	var consentModal m.Node
	if pendingConsent != nil {
		pending := pendingConsent
		footer := m.HStack(
			uiBtn("cfg-consent-cancel", "Cancel", m.ButtonFlat, m.RoleDefault, false, func() {
				setPendingConsent(nil)
			}),
			uiBtn("cfg-consent-agree", "Agree & Save", m.ButtonSolid, m.RoleWarning, false, func() {
				setPendingConsent(nil)
				if len(pending.values) == 1 {
					kv := pending.values[0]
					saveSetting(kv.GetKey(), kv.GetValue(), kv.GetTag(), true)
					return
				}
				saveAllSettings(pending.title, pending.values, true)
			}),
		).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Justify(m.JustifyEnd).BGColor(th.BG))
		consentModal = uiModal(
			true,
			"Confirm setting change",
			pending.title,
			L.DialogFormW,
			win.W,
			win.H,
			footer,
			func() { setPendingConsent(nil) },
			m.Text(pending.msg, m.NewStyle().FGColor(th.FG).BGColor(th.BG).WrapMode(m.WrapWord)),
		)
	}

	var bodyRowChildren []m.Node
	if isSinglePane {
		switch narrowPane {
		case "editor":
			bodyRowChildren = []m.Node{narrowEditorCol.Key("narrow-editor")}
		case "list":
			bodyRowChildren = []m.Node{narrowSettingsList.Key("narrow-list")}
		default:
			bodyRowChildren = []m.Node{leftCol.Key("settings-left-col")}
		}
	} else if showNarrowSwitcher {
		if narrowPane == "editor" {
			bodyRowChildren = []m.Node{
				narrowSettingsList.Key("narrow-list"),
				narrowEditorCol.Key("narrow-editor"),
			}
		} else {
			bodyRowChildren = []m.Node{
				leftCol.Key("settings-left-col"),
				narrowSettingsList.Key("narrow-list"),
			}
		}
	} else {
		bodyRowChildren = []m.Node{
			leftCol.Key("settings-left-col"),
			keyedNode("settings-right-pane", rightPane),
		}
	}

	return m.Box(m.Props{Style: m.NewStyle().WPct(100).HPct(100).Col()},
		m.Box(m.Props{Style: m.NewStyle().WPct(100).Grow(1).MinH(0).Basis(m.Cells(0)).Row()}, bodyRowChildren...).Key("settings-body-row"),
		consentModal,
	)
})

type segmentedChipProps struct {
	id      string
	label   string
	swatch  m.Color
	active  bool
	onClick func()
}

var segmentedChipComp = m.Component(func(c *m.Ctx, p segmentedChipProps) m.Node {
	th := m.UseTheme(c)
	focus := m.UseFocus(c, m.FocusOpts{ID: p.id})
	hovered, setHovered := m.UseState(c, false)
	st := m.NewStyle().Fixed().H(1).Row().Align(m.AlignCenter).Justify(m.JustifyCenter).
		GapAll(1).PadXY(1, 0)
	st.MouseShape = m.MouseShapePointer
	bg := m.Mix(th.BG, th.BGSecondary, 0.50)
	fg := th.FGSecondary
	labelSt := m.NewStyle().NoWrapText()
	if focus.Visible {
		bg = th.Primary
		fg = th.BG
		labelSt = labelSt.Bold()
	} else if p.active {
		bg = m.Mix(th.BGSecondary, th.Primary, 0.18)
		fg = th.FGHighlightStrong
		labelSt = labelSt.Bold()
		if hovered {
			bg = m.Mix(th.BGSecondary, th.Primary, 0.25)
		}
	} else if hovered {
		bg = m.Mix(th.BGSecondary, th.Primary, 0.10)
		fg = th.FGHighlight
	}
	st = st.BGColor(bg).FGColor(fg)
	labelSt = labelSt.FGColor(fg).BGColor(bg)
	trigger := func() {
		if p.onClick != nil {
			p.onClick()
		}
	}
	children := make([]m.Node, 0, 2)
	if p.swatch.IsSet() {
		if p.active {
			markFG := th.Primary
			if focus.Visible {
				markFG = th.BG
			}
			children = append(children, m.Text("✓", m.NewStyle().FGColor(markFG).BGColor(bg).Bold().NoWrapText()))
		} else {
			swatchFG := p.swatch
			if focus.Visible {
				swatchFG = th.BG
			}
			children = append(children, m.Text("●", m.NewStyle().FGColor(swatchFG).BGColor(bg).NoWrapText()))
		}
	}
	children = append(children, m.Text(p.label, labelSt))
	return m.Surface(m.SurfaceProps{
		ID:         focus.ID,
		Focusable:  true,
		Borderless: true,
		Rounded:    m.RadiusNone,
		Hovered:    hovered,
		Focused:    false,
		Style:      st,
		OnClick: func(ev *m.MouseEvent) {
			ev.StopPropagation()
			trigger()
		},
		OnMouseEnter: func(*m.MouseEvent) { setHovered(true) },
		OnMouseLeave: func(*m.MouseEvent) { setHovered(false) },
		OnKeyDown: func(ev *m.KeyEvent) {
			if (ev.Key == m.KeyEnter || ev.Key == m.KeySpace) && ev.Mod == m.ModNone {
				ev.StopPropagation()
				ev.PreventDefault()
				trigger()
			}
		},
	}, children...)
})

func segmentedChip(id, label string, swatch m.Color, active bool, onClick func()) m.Node {
	return segmentedChipComp(segmentedChipProps{
		id:      id,
		label:   label,
		swatch:  swatch,
		active:  active,
		onClick: onClick,
	})
}

func renderAppearancePane(L Layout, th m.Theme, winH int, shortH, scrolls bool, prefs Prefs, onChange func(Prefs)) m.Node {
	_ = shortH
	modeBtn := func(mode, label string) m.Node {
		return segmentedChip(
			"pref-mode-"+mode,
			label,
			m.Color{},
			prefs.Mode == mode,
			func() { next := prefs; next.Mode = mode; onChange(next) },
		)
	}
	palBtn := func(pal, label string, swatch m.Color) m.Node {
		return segmentedChip(
			"pref-pal-"+pal,
			label,
			swatch,
			prefs.Palette == pal,
			func() { next := prefs; next.Palette = pal; onChange(next) },
		)
	}

	modeRowItems := []m.Node{
		modeBtn("auto", "Auto"),
		modeBtn("dark", "Dark"),
		modeBtn("light", "Light"),
	}
	if prefs.Mode == "auto" {
		modeRowItems = append(modeRowItems, m.Text("Using "+th.Mode.String(),
			m.NewStyle().FGColor(th.FGSecondary).NoWrapText().PadTRBL(0, 0, 0, 1)))
	}

	// Keep uniform 1-row rhythm between Appearance sections and preserve switch spacing on 80x24.
	switchGap := L.GapBlock
	chipRowGap := 0
	if winH >= 26 {
		chipRowGap = 1
	}
	extraPadTop, extraPadBottom := detailExtraPadY(L)
	if scrolls {
		extraPadBottom = 0
	}

	defSwatch := m.Hex("#7dd3fc")
	emSwatch := m.Hex("#34d399")
	ambSwatch := m.Hex("#fbbf24")
	vioSwatch := m.Hex("#c084fc")
	monoSwatch := m.Hex("#e4e4e7")
	if th.Mode == m.ModeLight {
		defSwatch = m.Hex("#0369a1")
		emSwatch = m.Hex("#047857")
		ambSwatch = m.Hex("#b45309")
		vioSwatch = m.Hex("#6d28d9")
		monoSwatch = m.Hex("#18181b")
	}

	items := []m.Node{
		m.VStack(
			microLabel(th, "Color Mode"),
			m.HStack(modeRowItems...).Gap(0).Style(m.NewStyle().Align(m.AlignCenter).GapXY(L.GapInline, chipRowGap).WrapItems()),
		).Gap(0),
		m.VStack(
			microLabel(th, "Accent"),
			m.HStack(
				palBtn("default", "Default", defSwatch),
				palBtn("emerald", "Emerald", emSwatch),
				palBtn("amber", "Amber", ambSwatch),
				palBtn("violet", "Violet", vioSwatch),
				palBtn("mono", "Mono", monoSwatch),
			).Gap(0).Style(m.NewStyle().GapXY(L.GapInline, chipRowGap).WrapItems()),
		).Gap(0),
		m.Divider(),
		m.VStack(
			microLabel(th, "Layout"),
			m.VStack(
				m.VStack(
					uiSwitch("pref-compact", prefs.Compact, false, "Compact density", func(v bool) {
						next := prefs
						next.Compact = v
						onChange(next)
					}),
					m.Text("Tighter layout for small terminals", m.NewStyle().FGColor(th.FGSecondary).PadTRBL(0, 0, 0, switchLabelIndent).WrapMode(m.WrapWord)),
				).Gap(0),
				uiSwitch("pref-hideside", prefs.HideSide, false, "Hide sidebar on startup", func(v bool) {
					next := prefs
					next.HideSide = v
					onChange(next)
				}),
				uiSwitch("pref-hideright", prefs.HideRight, false, "Hide inspector on startup", func(v bool) {
					next := prefs
					next.HideRight = v
					onChange(next)
				}),
			).Gap(switchGap),
		).Gap(0),
	}

	inner := m.VStack(items...).Gap(L.GapBlock).Style(
		m.NewStyle().WPct(100).PadTRBL(extraPadTop, 0, extraPadBottom, 0),
	)
	if scrolls {
		return L.paneWrap(inner)
	}
	return L.paneWrapStatic(inner)
}

// appearanceLeftColW clamps the Sections list column on ultra-narrow terminals viewing Appearance
// so all five Accent chips fit cleanly on a single row at 80 columns.
func appearanceLeftColW(L Layout, winW int) int {
	if winW > 0 && winW < 88 {
		return min(L.ListColW, 22)
	}
	return L.ListColW
}

// appearanceContentHeight estimates total rendered height of the Appearance pane in terminal rows.
func appearanceContentHeight(L Layout, winW, winH int, shortH bool, prefs Prefs, modeLabel string) int {
	_ = shortH
	paneW := winW - appearanceLeftColW(L, winW)
	if winW <= 0 {
		paneW = 180 - L.ListColW
	}
	contentW := max(20, paneW-L.PaneX*2)
	switchGap := L.GapBlock
	chipRowGap := 0
	if winH >= 26 {
		chipRowGap = 1
	}

	modeWidths := []int{6, 6, 7}
	if prefs.Mode == "auto" {
		modeWidths = append(modeWidths, 1+m.StringWidth("Using "+modeLabel))
	}
	modeLines := settingsWrapRowLines(modeWidths, L.GapInline, contentW)
	modeH := modeLines + max(0, modeLines-1)*chipRowGap

	palWidths := []int{11, 11, 9, 10, 8}
	palLines := settingsWrapRowLines(palWidths, L.GapInline, contentW)
	palH := palLines + max(0, palLines-1)*chipRowGap

	switchSubW := max(1, contentW-switchLabelIndent)
	sw1 := 1 + settingsWrappedLines("Tighter layout for small terminals", switchSubW)
	switchesH := sw1 + 1 + 1 + 2*switchGap

	itemHeights := []int{
		1 + modeH,
		1 + palH,
		1,
		1 + switchesH,
	}

	total := max(1, L.PaneY) * 2
	for i, h := range itemHeights {
		if i > 0 {
			total += L.GapBlock
		}
		total += h
	}
	return total
}

// settingsWrappedLines estimates how many rows word-wrapped text occupies inside width cells.
func settingsWrappedLines(text string, width int) int {
	if text == "" {
		return 0
	}
	w := max(1, width)
	total := 0
	for _, para := range strings.Split(text, "\n") {
		words := strings.Fields(para)
		if len(words) == 0 {
			total++
			continue
		}
		lines := 1
		col := 0
		for _, word := range words {
			ww := m.StringWidth(word)
			if col == 0 {
				if ww > w {
					lines += (ww - 1) / w
					col = ww % w
					if col == 0 {
						col = w
					}
				} else {
					col = ww
				}
			} else if col+1+ww <= w {
				col += 1 + ww
			} else {
				lines++
				if ww > w {
					lines += (ww - 1) / w
					col = ww % w
					if col == 0 {
						col = w
					}
				} else {
					col = ww
				}
			}
		}
		total += lines
	}
	return max(1, total)
}

// settingsWrapRowLines estimates how many wrapped rows a horizontal flex-wrap strip occupies.
func settingsWrapRowLines(widths []int, gap, availW int) int {
	if len(widths) == 0 {
		return 0
	}
	w := max(1, availW)
	lines := 1
	col := 0
	for _, iw := range widths {
		iw = min(iw, w)
		if col == 0 {
			col = iw
		} else if col+gap+iw <= w {
			col += gap + iw
		} else {
			lines++
			col = iw
		}
	}
	return lines
}

// detailExtraPadY returns top and bottom padding needed inside detailWrap to guarantee 1 row of vertical clearance.
func detailExtraPadY(L Layout) (top, bottom int) {
	detailTop := L.PaneY
	if L.PaneX >= 2 {
		detailTop = max(1, L.PaneY)
	}
	detailBot := max(1, L.PaneY)
	return max(0, 1-detailTop), max(0, 1-detailBot)
}

// filterPickerOptions filters server options by multi-word case-insensitive query across all option text fields.
func filterPickerOptions(opts []*configv1.Option, query string) []pickerRow {
	words := strings.Fields(strings.ToLower(strings.TrimSpace(query)))
	out := make([]pickerRow, 0, len(opts))
	for i, o := range opts {
		rawTitle := state.CleanText(o.GetTitle())
		rawDesc := state.CleanText(o.GetDescription())
		rawVal := state.CleanText(o.GetValue())
		displayTitle := safePickerTitle(rawTitle, rawDesc, rawVal)
		if displayTitle == "" {
			displayTitle = "(default)"
		}
		detail := optionDetailText(o, displayTitle)
		if len(words) > 0 {
			hay := strings.ToLower(strings.Join([]string{
				o.GetTitle(),
				displayTitle,
				o.GetValue(),
				o.GetDescription(),
				detail,
				o.GetGroup(),
				o.GetBadge(),
			}, "\n"))
			matched := true
			for _, w := range words {
				if !strings.Contains(hay, w) {
					matched = false
					break
				}
			}
			if !matched {
				continue
			}
		}
		out = append(out, pickerRow{
			opt:    o,
			key:    strconv.Itoa(i) + ":" + o.GetValue(),
			title:  displayTitle,
			detail: detail,
		})
	}
	return out
}

// optionDetailText builds the muted secondary text shown beside an option title,
// dropping duplicate segments equal to displayTitle and scripts that render as tofu boxes.
func optionDetailText(o *configv1.Option, displayTitle string) string {
	cleanField := func(raw string) string {
		raw = state.CleanText(raw)
		if raw == "" {
			return ""
		}
		if strings.Contains(raw, " · ") {
			parts := strings.Split(raw, " · ")
			kept := make([]string, 0, len(parts))
			for _, part := range parts {
				part = strings.TrimSpace(part)
				if part == "" || hasUnsupportedTerminalScript(part) || strings.EqualFold(part, displayTitle) {
					continue
				}
				kept = append(kept, part)
			}
			return strings.Join(kept, " · ")
		}
		if hasUnsupportedTerminalScript(raw) || strings.EqualFold(raw, displayTitle) {
			return ""
		}
		return raw
	}
	desc := cleanField(o.GetDescription())
	grp := cleanField(o.GetGroup())
	switch {
	case grp != "" && desc != "" && !strings.EqualFold(grp, desc):
		return grp + " · " + desc
	case desc != "":
		return desc
	case grp != "":
		return grp
	}
	val := state.CleanText(o.GetValue())
	if displayTitle != "" && val != "" && !strings.EqualFold(displayTitle, val) && !hasUnsupportedTerminalScript(val) {
		return val
	}
	return ""
}

// buildOptionSetAll builds a deduplicated atomic SetAll payload combining the primary key with Option.Sets.
func buildOptionSetAll(mainKey, mainVal, mainTag string, sets map[string]string) []*configv1.KeyValue {
	keys := make([]string, 0, len(sets))
	for k := range sets {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	seen := map[string]bool{strings.ToLower(mainKey): true}
	kvs := make([]*configv1.KeyValue, 0, 1+len(keys))
	kvs = append(kvs, &configv1.KeyValue{Key: mainKey, Value: mainVal, Tag: mainTag})
	for _, k := range keys {
		low := strings.ToLower(k)
		if seen[low] {
			continue
		}
		seen[low] = true
		kvs = append(kvs, &configv1.KeyValue{Key: k, Value: sets[k]})
	}
	return kvs
}

// decodeListItems parses a YAML list value via icebath.DecodeValue into elements and reports whether all items are scalar.
func decodeListItems(raw string) ([]any, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "null" || trimmed == "~" || trimmed == icebath.ResetValue || trimmed == "[]" {
		return nil, true
	}
	v, err := icebath.DecodeValue(trimmed)
	if err != nil {
		return nil, false
	}
	arr, ok := v.([]any)
	if !ok {
		return nil, false
	}
	scalarOnly := true
	for _, elem := range arr {
		switch elem.(type) {
		case string, bool, int, int64, uint64, float64:
		default:
			scalarOnly = false
		}
	}
	return arr, scalarOnly
}

// formatListItem renders a single decoded list element as clean single-line text.
func formatListItem(elem any) string {
	switch v := elem.(type) {
	case nil:
		return "(empty)"
	case string:
		return state.CleanText(v)
	case bool, int, int64, uint64, float64:
		return fmt.Sprint(v)
	default:
		if enc, err := icebath.EncodeValue(elem); err == nil {
			return state.CleanText(enc)
		}
		return state.CleanText(fmt.Sprint(elem))
	}
}

// decodeTableEntries parses a YAML mapping value via icebath.DecodeValue into sorted entry rows.
func decodeTableEntries(raw string) []tableEntryRow {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "null" || trimmed == "~" || trimmed == icebath.ResetValue || trimmed == "{}" {
		return nil
	}
	v, err := icebath.DecodeValue(trimmed)
	if err != nil {
		return nil
	}
	mp, ok := v.(map[string]any)
	if !ok || len(mp) == 0 {
		return nil
	}
	keys := make([]string, 0, len(mp))
	for k := range mp {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	out := make([]tableEntryRow, 0, len(keys))
	for _, k := range keys {
		out = append(out, tableEntryRow{
			key:     state.CleanText(k),
			summary: formatTableValueSummary(mp[k]),
		})
	}
	return out
}

// formatTableValueSummary produces a concise single-line summary for a decoded table entry value.
func formatTableValueSummary(val any) string {
	switch v := val.(type) {
	case nil:
		return "(empty)"
	case string:
		if v == "" {
			return "(empty)"
		}
		return state.CleanText(v)
	case bool, int, int64, uint64, float64:
		return fmt.Sprint(v)
	case []any:
		if len(v) == 1 {
			return "1 item"
		}
		return fmt.Sprintf("%d items", len(v))
	case map[string]any:
		if len(v) == 0 {
			return "(empty)"
		}
		if len(v) == 1 {
			for k, sub := range v {
				return state.CleanText(k) + ": " + formatListItem(sub)
			}
		}
		return fmt.Sprintf("%d fields", len(v))
	default:
		if enc, err := icebath.EncodeValue(val); err == nil {
			return state.CleanText(enc)
		}
		return state.CleanText(fmt.Sprint(val))
	}
}

func settingKindLabel(k configv1.Kind) string {
	switch k {
	case configv1.Kind_KIND_TEXT:
		return "Text"
	case configv1.Kind_KIND_NUMBER:
		return "Number"
	case configv1.Kind_KIND_TOGGLE:
		return "Toggle"
	case configv1.Kind_KIND_CHOICE:
		return "Choice"
	case configv1.Kind_KIND_LIST:
		return "List"
	case configv1.Kind_KIND_TABLE:
		return "Table"
	case configv1.Kind_KIND_DURATION:
		return "Duration"
	default:
		return "Setting"
	}
}

// decodeSettingYAML unwraps a single-line YAML string scalar into plain text.
// Non-string scalars and collections are returned trimmed as written.
func decodeSettingYAML(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == `""` || raw == "''" || raw == "null" || raw == "~" || raw == icebath.ResetValue {
		return ""
	}
	v, err := icebath.DecodeValue(raw)
	if err != nil {
		return raw
	}
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	default:
		return raw
	}
}

// decodeDisplayValue formats a setting's current value for list rows without leaking YAML quotes.
func decodeDisplayValue(s *configv1.Setting) string {
	if s.GetSecret() {
		if s.GetShown() != "" || s.GetValue() != "" {
			return "········"
		}
		return "(unset)"
	}
	val := state.CleanText(cmp.Or(s.GetShown(), s.GetDefaultShown()))
	if val == "" || hasUnsupportedTerminalScript(val) {
		raw := state.CleanText(decodeSettingYAML(cmp.Or(s.GetValue(), s.GetDefaultValue())))
		if raw != "" && !hasUnsupportedTerminalScript(raw) {
			val = raw
		}
	}
	if val == "" || val == `""` || val == "''" || val == icebath.ResetValue {
		return "Default"
	}
	return val
}

// decodeDefaultDisplay formats a setting's default value for editor metadata without leaking YAML quotes.
func decodeDefaultDisplay(s *configv1.Setting) string {
	if s.GetDefaultShown() != "" {
		d := state.CleanText(s.GetDefaultShown())
		if d != "" && d != `""` && d != "''" && d != icebath.ResetValue {
			return d
		}
	}
	if s.GetDefaultValue() == "" {
		return ""
	}
	d := state.CleanText(decodeSettingYAML(s.GetDefaultValue()))
	if d == "" {
		return "(empty)"
	}
	return d
}

// decodeEditValue converts a setting's stored YAML value into clean editable text.
func decodeEditValue(s *configv1.Setting) string {
	if s == nil || s.GetSecret() {
		return ""
	}
	if (s.GetKind() == configv1.Kind_KIND_NUMBER || s.GetKind() == configv1.Kind_KIND_DURATION) && s.GetInput() != "" {
		return s.GetInput()
	}
	if s.GetKind() == configv1.Kind_KIND_TABLE {
		raw := strings.TrimSpace(s.GetValue())
		if raw == "" || raw == `""` || raw == "''" || raw == "null" || raw == "~" || raw == icebath.ResetValue {
			def := strings.TrimSpace(s.GetDefaultValue())
			if def == "" || def == `""` || def == "''" || def == "null" || def == "~" || def == icebath.ResetValue {
				return ""
			}
			return def
		}
		return s.GetValue()
	}
	raw := s.GetValue()
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == `""` || trimmed == "''" || trimmed == "null" || trimmed == "~" || trimmed == icebath.ResetValue {
		return ""
	}
	if s.GetKind() == configv1.Kind_KIND_TEXT || s.GetKind() == configv1.Kind_KIND_CHOICE {
		return decodeSettingYAML(raw)
	}
	return raw
}

// encodeEditValue encodes user-edited text back into the single-line YAML grammar expected by ConfigService.Set.
func encodeEditValue(s *configv1.Setting, raw string) (string, error) {
	if s == nil {
		return raw, nil
	}
	switch s.GetKind() {
	case configv1.Kind_KIND_TEXT, configv1.Kind_KIND_CHOICE:
		return icebath.EncodeValue(raw)
	case configv1.Kind_KIND_TOGGLE:
		return icebath.EncodeValue(strings.EqualFold(strings.TrimSpace(raw), "true"))
	case configv1.Kind_KIND_NUMBER, configv1.Kind_KIND_DURATION:
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			if s.GetNullable() {
				return icebath.ResetValue, nil
			}
			return icebath.BlankValue, nil
		}
		return trimmed, nil
	case configv1.Kind_KIND_TABLE:
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			if s.GetNullable() {
				return icebath.ResetValue, nil
			}
			return "{}", nil
		}
		return trimmed, nil
	default:
		if strings.TrimSpace(raw) == "" {
			return icebath.BlankValue, nil
		}
		return raw, nil
	}
}
