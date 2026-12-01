package tui

import (
	"fmt"
	"sort"
	"strings"

	"github.com/charmbracelet/lipgloss"

	"srl-hud/internal/model"
)

// hudHitKind classifies clickable actions inside the right HUD panel.
type hudHitKind int

const (
	hudHitNone hudHitKind = iota
	hudHitInsertValue
	hudHitInsertPolicy
	hudHitInspectSchema
	hudHitCopyGNMI
	hudHitXRayBack
	hudHitToggleShowAll
	hudHitToggleLiveDock
)

// hudHit records a clickable row in the rendered right HUD content.
type hudHit struct {
	kind          hudHitKind
	value         string
	schemaPath    string
	index         int
	inspectStartX int // relative X column in HUD where clicking triggers X-Ray inspect (ⓘ icon)
}

type hudRenderedRow struct {
	text string
	hit  hudHit
}

// renderHUD renders the right HUD panel (width x height) and updates the hit map
// for mouse clicks inside the HUD.
func (m *Model) renderHUD(width, height int) []string {
	lines := make([]string, height)
	m.hudHits = make([]hudHit, height)
	if width <= 0 || height <= 0 {
		return lines
	}

	// Row 0: Tab header bar.
	lines[0] = m.renderHUDHeader(width)
	if height == 1 {
		return lines
	}

	// Row 1: Subtle divider rule.
	lines[1] = m.styles.subtleRule.Render(strings.Repeat("─", width))
	if height == 2 {
		return lines
	}

	contentH := height - 2
	innerW := max(10, width-2)

	// Single-canvas overlays: F1 Help, F6 Search, and 2:X-Ray Inspector.
	if m.helpOpen || m.search.open || m.activeTab == HUDTabXRay {
		m.liveDockStartY = 0
		var contentRows []hudRenderedRow
		switch {
		case m.helpOpen:
			contentRows = m.buildHelpRows(innerW)
		case m.search.open:
			contentRows = m.buildSearchRows(innerW)
		default:
			contentRows = m.buildXRayRows(innerW)
		}

		scroll := m.currentScrollOffset()
		if m.search.open {
			scroll = m.search.scroll
			for rowIdx, r := range contentRows {
				if r.hit.kind != hudHitNone && r.hit.index == m.search.selected {
					if rowIdx < scroll {
						scroll = rowIdx
					} else if rowIdx >= scroll+contentH {
						scroll = rowIdx - contentH + 1
					}
					m.search.scroll = scroll
					break
				}
			}
		}
		scroll = clampScrollOffset(scroll, len(contentRows), contentH)
		if m.search.open {
			m.search.scroll = scroll
		} else {
			m.setCurrentScrollOffset(scroll)
		}

		m.blitScrollableRows(lines, 2, contentH, width, innerW, contentRows, scroll, true)
		return lines
	}

	// 1:Context — Zero-Shift Fixed-Geometry Layout:
	//   Rows 2..3:               Fixed 2-row Context Header (single-line path + mode badge)
	//   Row  4:                  Separator rule (accent ━ during Input Assist, subtle ─ when idle)
	//   Rows 5..dockSepRow-1:    Main Scrollable Area (CHILDREN or INPUT ASSIST — ALWAYS starts at row 5!)
	//   Rows dockSepRow..H-1:    Fixed-Height Collapsible Bottom Live Telemetry Dock (F8 / 'l' / click)
	headerRows := m.buildContextHeaderRows(innerW)
	mainRows := m.buildContextBottomZoneRows(innerW)

	// Render fixed 2-row Context Header at rows 2..3.
	hdrH := min(len(headerRows), max(0, contentH))
	for i := 0; i < hdrH && 2+i < height; i++ {
		lines[2+i] = fitStyledLine(" "+headerRows[i].text, width)
		m.hudHits[2+i] = headerRows[i].hit
	}

	mainSepRow := 2 + hdrH
	if mainSepRow >= height {
		m.liveDockStartY = 0
		return lines
	}
	if m.resolved.ViewKind != HUDViewOverview {
		lines[mainSepRow] = m.styles.zoneSeparator.Render(strings.Repeat("━", width))
	} else {
		lines[mainSepRow] = m.styles.subtleRule.Render(strings.Repeat("─", width))
	}

	mainStart := mainSepRow + 1
	availBelowHeader := height - mainStart
	if availBelowHeader <= 0 {
		m.liveDockStartY = 0
		return lines
	}

	// Compute fixed bottom Live Telemetry Dock height (NEVER varies based on which card is active!).
	dockTotalH := 0
	if availBelowHeader >= 6 {
		if m.liveDockOpen {
			// Fixed expanded height (~32% of content area, clamped to 7..11 rows) so CHILDREN/ASSIST never shift.
			dockTotalH = min(11, max(7, contentH*32/100))
			if availBelowHeader-dockTotalH < 4 {
				dockTotalH = max(2, availBelowHeader-4)
			}
		} else {
			// Collapsed: 1 separator + 1 single-line live summary bar.
			dockTotalH = 2
		}
	}

	mainH := availBelowHeader - dockTotalH
	if mainH > 0 {
		scroll := m.contextScroll
		if m.focus == FocusHUD {
			for rowIdx, r := range mainRows {
				if r.hit.kind != hudHitNone && r.hit.index == m.selectedIdx {
					if rowIdx < scroll {
						scroll = rowIdx
					} else if rowIdx >= scroll+mainH {
						scroll = rowIdx - mainH + 1
					}
					break
				}
			}
		}
		scroll = clampScrollOffset(scroll, len(mainRows), mainH)
		m.contextScroll = scroll
		m.blitScrollableRows(lines, mainStart, mainH, width, innerW, mainRows, scroll, true)
	}

	// Render Bottom Fixed-Height Live Telemetry Dock.
	if dockTotalH >= 2 {
		dockSepRow := mainStart + mainH
		m.liveDockStartY = dockSepRow
		m.renderLiveDock(lines, dockSepRow, dockTotalH, width, innerW)
	} else {
		m.liveDockStartY = 0
	}

	return lines
}

// renderLiveDock draws the fixed-height, collapsible Live Telemetry Dock at the bottom of 1:Context.
// When expanded it always occupies the exact same vertical height (zero layout shift);
// when collapsed it condenses into a single 1-line live health summary bar.
func (m *Model) renderLiveDock(lines []string, startRow, totalH, width, innerW int) {
	if startRow >= len(lines) || totalH < 2 {
		return
	}

	// Row 0 of dock: separator rule.
	if m.hasLiveCard() {
		lines[startRow] = m.styles.zoneSeparator.Render(strings.Repeat("━", width))
	} else {
		lines[startRow] = m.styles.subtleRule.Render(strings.Repeat("─", width))
	}

	hdrRow := startRow + 1
	if hdrRow >= len(lines) {
		return
	}
	toggleHit := hudHit{kind: hudHitToggleLiveDock}

	if !m.liveDockOpen || totalH == 2 {
		// Collapsed 1-line live summary bar.
		summary := "▸ " + m.liveDockCollapsedSummary()
		var rightPlain string
		var rightStyled string
		if m.hasLiveCard() {
			badgePlain, badgeStyle := m.liveCardBadge()
			rightPlain = badgePlain + " [F3]"
			rightStyled = badgeStyle.Render(badgePlain) + " " + m.styles.muted.Render("[F3]")
		} else {
			rightPlain = "[l/F3]"
			rightStyled = m.styles.muted.Render(rightPlain)
		}
		leftAvail := max(8, innerW-len(rightPlain)-1)
		leftStyle := m.styles.muted
		if m.hasLiveCard() {
			leftStyle = m.styles.sectionTitle
		}
		left := leftStyle.Render(truncatePlain(summary, leftAvail))
		gap := max(1, innerW-lipgloss.Width(left)-lipgloss.Width(rightStyled))
		lines[hdrRow] = fitStyledLine(" "+left+strings.Repeat(" ", gap)+rightStyled, width)
		m.hudHits[hdrRow] = toggleHit
		return
	}

	// Expanded dock header bar: ▼ LIVE <CARD> ... ● LIVE [F3]
	titlePlain := "▼ " + m.liveDockTitle()
	var rightPlain string
	var rightStyled string
	if m.hasLiveCard() {
		badgePlain, badgeStyle := m.liveCardBadge()
		rightPlain = badgePlain + " [F3]"
		rightStyled = badgeStyle.Render(badgePlain) + " " + m.styles.muted.Render("[F3]")
	} else {
		rightPlain = "[l/F3]"
		rightStyled = m.styles.muted.Render(rightPlain)
	}
	leftAvail := max(8, innerW-len(rightPlain)-1)
	leftStyle := m.styles.muted
	if m.hasLiveCard() {
		leftStyle = m.styles.sectionTitle
	}
	left := leftStyle.Render(truncatePlain(titlePlain, leftAvail))
	gap := max(1, innerW-lipgloss.Width(left)-lipgloss.Width(rightStyled))
	lines[hdrRow] = fitStyledLine(" "+left+strings.Repeat(" ", gap)+rightStyled, width)
	m.hudHits[hdrRow] = toggleHit

	bodyStart := hdrRow + 1
	bodyH := totalH - 2
	if bodyH <= 0 || bodyStart >= len(lines) {
		return
	}

	var dockRows []hudRenderedRow
	if m.hasLiveCard() {
		dockRows = m.buildActiveLiveCardBodyRows(innerW)
	} else if !m.dataConnected() {
		dockRows = []hudRenderedRow{
			{text: m.styles.muted.Render(truncatePlain("Connect gNMI (F6) for realtime telemetry.", innerW))},
		}
	} else {
		dockRows = []hudRenderedRow{
			{text: m.styles.muted.Render(truncatePlain("No live telemetry card for this path.", innerW))},
			{text: m.styles.muted.Render(truncatePlain("Enter interface, VRF, BGP, OSPF, IS-IS, or VXLAN.", innerW))},
		}
	}

	scroll := clampScrollOffset(m.liveDockScroll, len(dockRows), bodyH)
	m.liveDockScroll = scroll
	m.blitScrollableRows(lines, bodyStart, bodyH, width, innerW, dockRows, scroll, true)
}

func clampScrollOffset(scroll, total, viewport int) int {
	maxScroll := max(0, total-viewport)
	if scroll > maxScroll {
		scroll = maxScroll
	}
	if scroll < 0 {
		scroll = 0
	}
	return scroll
}

// blitScrollableRows renders a scrollable slice of rows into lines[startRow : startRow+viewH],
// optionally displaying a subtle bottom-right scroll indicator when content overflows.
func (m *Model) blitScrollableRows(
	lines []string,
	startRow, viewH, width, innerW int,
	rows []hudRenderedRow,
	scroll int,
	showScrollCue bool,
) {
	for i := 0; i < viewH; i++ {
		viewRow := startRow + i
		if viewRow >= len(lines) {
			break
		}
		srcIdx := scroll + i
		if srcIdx < len(rows) {
			lines[viewRow] = fitStyledLine(" "+rows[srcIdx].text, width)
			m.hudHits[viewRow] = rows[srcIdx].hit
		} else {
			lines[viewRow] = strings.Repeat(" ", width)
		}
	}

	// Subtle scroll range indicator on the last row when content overflows vertically.
	if showScrollCue && len(rows) > viewH && viewH >= 4 {
		lastRow := startRow + viewH - 1
		if lastRow < len(lines) {
			upArrow := " "
			if scroll > 0 {
				upArrow = "▲"
			}
			downArrow := " "
			if scroll+viewH < len(rows) {
				downArrow = "▼"
			}
			cue := fmt.Sprintf("%s %d-%d/%d %s", upArrow, scroll+1, min(len(rows), scroll+viewH), len(rows), downArrow)
			// Only overlay when the last row isn't an interactive click target, OR render cleanly at right edge.
			if m.hudHits[lastRow].kind == hudHitNone {
				right := m.styles.muted.Render(cue)
				pad := max(1, width-lipgloss.Width(right)-1)
				lines[lastRow] = fitStyledLine(strings.Repeat(" ", pad)+right, width)
			}
		}
	}
}

func (m *Model) renderHUDHeader(width int) string {
	ctxLabel := " 1:Context "
	hintCount := 0
	showHintBadge := m.activeTab == HUDTabXRay && m.resolved.ViewKind != HUDViewOverview
	if showHintBadge {
		hintCount = m.activeAssistHintCount()
		if hintCount > 0 {
			ctxLabel = fmt.Sprintf(" 1:Context •%d ", hintCount)
		} else {
			ctxLabel = " 1:Context • "
		}
	}
	xrayLabel := " 2:X-Ray "

	var tab1, tab2 string
	if m.activeTab == HUDTabContext && !m.helpOpen {
		tab1 = m.styles.tabActive.Render(ctxLabel)
		tab2 = m.styles.tabInactive.Render(xrayLabel)
	} else if m.activeTab == HUDTabXRay && !m.helpOpen {
		if showHintBadge {
			tab1 = m.styles.tabHintBadge.Render(ctxLabel)
		} else {
			tab1 = m.styles.tabInactive.Render(ctxLabel)
		}
		tab2 = m.styles.tabActive.Render(xrayLabel)
	} else {
		tab1 = m.styles.tabInactive.Render(ctxLabel)
		tab2 = m.styles.tabInactive.Render(xrayLabel)
	}

	left := tab1 + tab2
	tab1W := lipgloss.Width(tab1)
	tab2W := lipgloss.Width(tab2)
	m.hudTab1EndX = tab1W
	m.hudTab2EndX = tab1W + tab2W

	// Right-aligned controls: [?] [×].
	closeTag := m.styles.muted.Render("[×]")
	helpTag := m.styles.muted.Render("[?]")
	if m.helpOpen {
		helpTag = m.styles.backBadge.Render("[?]")
	}

	var rightParts []string
	showHelp := width >= tab1W+tab2W+8
	if showHelp {
		rightParts = append(rightParts, helpTag)
	}
	rightParts = append(rightParts, closeTag)
	right := strings.Join(rightParts, " ")

	leftW := lipgloss.Width(left)
	rightW := lipgloss.Width(right)
	gap := width - leftW - rightW

	// Reset dynamic header click boundaries and compute exact column spans.
	m.hudHelpStartX, m.hudHelpEndX = 0, 0
	m.hudCloseStartX = max(0, width-lipgloss.Width(closeTag))

	if gap < 1 {
		m.hudCloseStartX = max(0, width-4)
		return fitStyledLine(left+" "+closeTag, width)
	}

	curX := leftW + gap
	if showHelp {
		hw := lipgloss.Width(helpTag)
		m.hudHelpStartX = curX
		m.hudHelpEndX = curX + hw
		curX += hw + 1
	}
	m.hudCloseStartX = curX

	fill := m.styles.hudHeader.Render(strings.Repeat(" ", gap))
	return fitStyledLine(left+fill+right, width)
}

// buildContextHeaderRows renders the fixed 2-row top Context Header for 1:Context:
//   Row 0: Single-line left-truncated path (NEVER wraps, keeping Row 5 locked in place!)
//   Row 1: Datastore mode badge
func (m *Model) buildContextHeaderRows(w int) []hudRenderedRow {
	anchorPath := m.resolved.GNMIPath
	if m.resolved.ViewKind != HUDViewOverview && m.resolved.PromptGNMIPath != "" && m.resolved.PromptGNMIPath != "/" {
		anchorPath = m.resolved.PromptGNMIPath
	}
	if anchorPath == "" || anchorPath == "/" {
		anchorPath = m.resolved.SchemaPath
	}
	if anchorPath == "" {
		anchorPath = "/"
	}
	row0 := m.styles.pathText.Render(truncatePathLeft(anchorPath, w))

	modeLine := m.formatDatastoreModeBanner(w)
	if modeLine == "" {
		modeLine = m.styles.muted.Render(truncatePlain("Navigate CLI or click output to X-Ray.", w))
	}

	return []hudRenderedRow{
		{text: row0},
		{text: modeLine},
	}
}

// buildContextBottomZoneRows renders the adaptive Bottom Zone drawer for 1:Context:
//   - CHILDREN list when idle at prompt
//   - Unified INPUT ASSIST (Interfaces, Policies, Existing Instances/LeafRef, or Enums/Constraints)
//     when actively completing a command argument.
func (m *Model) buildContextBottomZoneRows(w int) []hudRenderedRow {
	switch m.resolved.ViewKind {
	case HUDViewInterfaceLeafRef:
		return m.buildInterfaceLeafRefRows(w)
	case HUDViewPolicyLeafRef:
		return m.buildPolicyLeafRefRows(w)
	case HUDViewGenericLeafRef:
		return m.buildGenericLeafRefRows(w)
	case HUDViewEnumOrConstraint:
		return m.buildEnumConstraintRows(w)
	default:
		return m.buildOverviewRows(w)
	}
}

// buildInterfaceLeafRefRows renders the contextual subinterface table with
// status dots, IP summaries, descriptions, and [FREE] vs [vrf] binding badges.
func (m *Model) buildInterfaceLeafRefRows(w int) []hudRenderedRow {
	var rows []hudRenderedRow
	add := func(text string, hit hudHit) {
		rows = append(rows, hudRenderedRow{text: text, hit: hit})
	}

	add(m.formatAssistHeader("INTERFACE BINDING", m.resolved.FilterToken, w), hudHit{})

	if !m.dataConnected() {
		add(m.styles.badgeWarn.Render("YANG-only mode (no live gNMI)"), hudHit{})
		add(m.styles.muted.Render("Connect gNMI (F6) to list free/bound ports."), hudHit{})
		return rows
	}
	if m.ifacesLoading && len(m.interfaces) == 0 {
		add(m.styles.muted.Render("Loading interfaces from datastore..."), hudHit{})
		return rows
	}
	if m.ifacesErr != nil && len(m.interfaces) == 0 {
		add(m.styles.badgeReject.Render("Fetch error: "+truncatePlain(m.ifacesErr.Error(), max(6, w-13))), hudHit{})
		return rows
	}

	subs := m.visibleSubinterfaces()
	if len(subs) == 0 {
		add(m.styles.muted.Render("No matching subinterfaces."), hudHit{})
		return rows
	}

	freeCount := 0
	for _, s := range subs {
		if s.NetworkInstance == "" {
			freeCount++
		}
	}
	summary := fmt.Sprintf("%d subinterfaces (%d free) • Alt+1..9 / Click", len(subs), freeCount)
	if m.cliCtx.Datastore == model.DatastoreCandidate && m.cliCtx.Dirty {
		summary = fmt.Sprintf("%d subinterfaces (%d free · committed)", len(subs), freeCount)
	}
	add(m.styles.muted.Render(truncatePlain(summary, w)), hudHit{})

	sel := clampIndex(m.selectedIdx, len(subs))
	for i, sub := range subs {
		rows = append(rows, m.formatSubinterfaceRow(i, sub, w, i == sel, i == sel && m.focus == FocusHUD))
	}

	// Selected interface detail card at bottom.
	if sel >= 0 && sel < len(subs) {
		sub := subs[sel]
		add("", hudHit{})
		add(m.styles.subtleRule.Render(strings.Repeat("─", w)), hudHit{})
		add(m.styles.sectionTitle.Render("SELECTED: "+truncatePlain(sub.Name, max(6, w-10))), hudHit{})
		if sub.Description != "" {
			for _, wl := range wrapText("Desc: "+sub.Description, w) {
				add(m.styles.body.Render(wl), hudHit{})
			}
		}
		if len(sub.IPv4Addrs) > 0 {
			add(m.styles.keyLabel.Render("IPv4: ")+m.styles.codeText.Render(truncatePlain(strings.Join(sub.IPv4Addrs, ", "), max(4, w-6))), hudHit{})
		}
		if len(sub.IPv6Addrs) > 0 {
			add(m.styles.keyLabel.Render("IPv6: ")+m.styles.codeText.Render(truncatePlain(strings.Join(sub.IPv6Addrs, ", "), max(4, w-6))), hudHit{})
		}
		stateStr := fmt.Sprintf("Admin: %s  Oper: %s", emptyFallback(sub.AdminState, "-"), emptyFallback(sub.OperState, "-"))
		if sub.MTU > 0 {
			stateStr += fmt.Sprintf("  MTU: %d", sub.MTU)
		}
		add(m.styles.muted.Render(truncatePlain(stateStr, w)), hudHit{})
	}

	return rows
}

func (m *Model) formatAssistHeader(title, filter string, w int) string {
	if strings.TrimSpace(filter) == "" {
		return m.styles.sectionTitle.Render(truncatePlain(title, w))
	}
	filterPlain := "Filter:" + filter
	leftAvail := max(8, w-len(filterPlain)-2)
	left := m.styles.sectionTitle.Render(truncatePlain(title, leftAvail))
	right := m.styles.keyLabel.Render("Filter:") + m.styles.valueText.Render(truncatePlain(filter, max(4, w-lipgloss.Width(left)-8)))
	gap := max(1, w-lipgloss.Width(left)-lipgloss.Width(right))
	return left + strings.Repeat(" ", gap) + right
}

func (m *Model) formatSubinterfaceRow(idx int, sub model.SubinterfaceInfo, w int, isPreviewed, isFocusedSel bool) hudRenderedRow {
	hit := hudHit{
		kind:  hudHitInsertValue,
		value: sub.Name,
		index: idx,
	}

	// Caret + quick-key prefix: "▸[1] " or " [1] " or "     "
	caret := " "
	if isPreviewed {
		caret = "▸"
	}
	keyPrefix := "    "
	if idx < 9 {
		keyPrefix = fmt.Sprintf("[%d] ", idx+1)
	}

	// Status dot.
	isUp := strings.EqualFold(sub.OperState, "up")
	dot := "✕"
	dotStyle := m.styles.statusDown
	if isUp {
		dot = "●"
		dotStyle = m.styles.statusUp
	}

	// Badge: [FREE] vs [vrf-name].
	badgeText := "[FREE]"
	badgeStyle := m.styles.badgeFree
	if sub.NetworkInstance != "" {
		badgeText = "[" + truncatePlain(sub.NetworkInstance, 10) + "]"
		badgeStyle = m.styles.badgeBound
	}

	// Compute dynamic column widths safely (pad plain strings BEFORE styling!).
	badgeW := len(badgeText)
	prefixW := 1 + 4 + 2 // caret(1) + keyPrefix(4) + dot + space(2)
	remain := w - prefixW - badgeW - 1
	if remain < 8 {
		remain = 8
	}

	nameW := min(16, remain)
	ipOrDesc := ""
	if len(sub.IPv4Addrs) > 0 {
		ipOrDesc = sub.IPv4Addrs[0]
	} else if len(sub.IPv6Addrs) > 0 {
		ipOrDesc = sub.IPv6Addrs[0]
	} else if sub.Description != "" {
		ipOrDesc = sub.Description
	}

	extraW := remain - nameW - 1
	if isFocusedSel {
		var plain strings.Builder
		plain.WriteString(caret)
		plain.WriteString(keyPrefix)
		plain.WriteString(dot)
		plain.WriteByte(' ')
		plain.WriteString(padPlainRight(sub.Name, nameW))
		if extraW >= 6 {
			plain.WriteByte(' ')
			plain.WriteString(padPlainRight(ipOrDesc, extraW))
		}
		plain.WriteByte(' ')
		plain.WriteString(badgeText)
		return hudRenderedRow{
			text: m.styles.rowSelected.Render(padPlainRight(plain.String(), w)),
			hit:  hit,
		}
	}

	nameStyle := m.styles.valueText
	if isPreviewed {
		nameStyle = m.styles.pathText
	}
	var sb strings.Builder
	if isPreviewed {
		sb.WriteString(m.styles.quickKeyBadge.Render(caret))
	} else {
		sb.WriteString(" ")
	}
	sb.WriteString(m.styles.quickKeyBadge.Render(keyPrefix))
	sb.WriteString(dotStyle.Render(dot))
	sb.WriteByte(' ')
	sb.WriteString(nameStyle.Render(padPlainRight(sub.Name, nameW)))
	if extraW >= 6 {
		sb.WriteByte(' ')
		sb.WriteString(m.styles.muted.Render(padPlainRight(ipOrDesc, extraW)))
	}
	sb.WriteByte(' ')
	sb.WriteString(badgeStyle.Render(badgeText))

	return hudRenderedRow{text: sb.String(), hit: hit}
}

// buildPolicyLeafRefRows renders the routing policy selector and full inline statement +
// prefix-set CIDR preview for the currently selected or matched policy.
func (m *Model) buildPolicyLeafRefRows(w int) []hudRenderedRow {
	var rows []hudRenderedRow
	add := func(text string, hit hudHit) {
		rows = append(rows, hudRenderedRow{text: text, hit: hit})
	}

	add(m.formatAssistHeader("ROUTING POLICIES", m.resolved.FilterToken, w), hudHit{})

	if !m.dataConnected() {
		add(m.styles.badgeWarn.Render("YANG-only mode (no live gNMI)"), hudHit{})
		add(m.styles.muted.Render("Connect gNMI (F6) to inspect live policies."), hudHit{})
		return rows
	}
	if m.policiesLoading && len(m.policies) == 0 {
		add(m.styles.muted.Render("Loading routing policies..."), hudHit{})
		return rows
	}
	if m.policiesErr != nil && len(m.policies) == 0 {
		add(m.styles.badgeReject.Render("Fetch error: "+truncatePlain(m.policiesErr.Error(), max(6, w-13))), hudHit{})
		return rows
	}

	pols := m.visiblePolicies()
	if len(pols) == 0 {
		add(m.styles.muted.Render("No matching routing policies."), hudHit{})
		return rows
	}

	polSummary := fmt.Sprintf("%d policies • Alt+1..9 / Click to insert", len(pols))
	if m.cliCtx.Datastore == model.DatastoreCandidate && m.cliCtx.Dirty {
		polSummary = fmt.Sprintf("%d policies (committed) • Alt+1..9 / Click", len(pols))
	}
	add(m.styles.muted.Render(truncatePlain(polSummary, w)), hudHit{})

	sel := clampIndex(m.selectedIdx, len(pols))
	for i, p := range pols {
		isSel := i == sel
		caret := " "
		if isSel {
			caret = "▸"
		}
		keyPrefix := "    "
		if i < 9 {
			keyPrefix = fmt.Sprintf("[%d] ", i+1)
		}
		meta := fmt.Sprintf("(%d stmts)", len(p.Statements))
		nameW := max(8, w-1-4-len(meta)-1)
		hit := hudHit{
			kind:  hudHitInsertPolicy,
			value: p.Name,
			index: i,
		}
		if isSel && m.focus == FocusHUD {
			plain := caret + keyPrefix + padPlainRight(p.Name, nameW) + " " + meta
			add(m.styles.rowSelected.Render(padPlainRight(plain, w)), hit)
		} else if isSel {
			line := m.styles.quickKeyBadge.Render(caret+keyPrefix) +
				m.styles.pathText.Render(padPlainRight(p.Name, nameW)) + " " +
				m.styles.muted.Render(meta)
			add(line, hit)
		} else {
			line := " " + m.styles.quickKeyBadge.Render(keyPrefix) +
				m.styles.valueText.Render(padPlainRight(p.Name, nameW)) + " " +
				m.styles.muted.Render(meta)
			add(line, hit)
		}
	}

	// Render full statement + inline prefix-set preview for the selected policy!
	if sel >= 0 && sel < len(pols) {
		add("", hudHit{})
		add(m.styles.subtleRule.Render(strings.Repeat("─", w)), hudHit{})
		rows = append(rows, m.buildPolicyPreviewRows(&pols[sel], w)...)
	}

	return rows
}

// buildPolicyPreviewRows renders a routing policy's statements, match conditions
// (including inline prefix-set CIDRs!), actions, and default-action.
func (m *Model) buildPolicyPreviewRows(pol *model.RoutingPolicyInfo, w int) []hudRenderedRow {
	var rows []hudRenderedRow
	add := func(text string) {
		rows = append(rows, hudRenderedRow{text: text})
	}
	if pol == nil {
		return rows
	}

	add(m.styles.sectionTitle.Render("POLICY: " + truncatePlain(pol.Name, max(6, w-8))))

	if len(pol.Statements) == 0 {
		add(m.styles.muted.Render("  (no statements)"))
	}
	for _, st := range pol.Statements {
		add(m.styles.title.Render("▸ statement " + truncatePlain(st.Name, max(6, w-12))))

		// Match criteria.
		var matches []string
		if st.Match.Protocol != "" {
			matches = append(matches, "protocol="+st.Match.Protocol)
		}
		if len(st.Match.Family) > 0 {
			matches = append(matches, "family="+strings.Join(st.Match.Family, ","))
		}
		if st.Match.PrefixSet != "" {
			matches = append(matches, "prefix-set="+st.Match.PrefixSet)
		}
		if st.Match.CommunitySet != "" {
			matches = append(matches, "community="+st.Match.CommunitySet)
		}
		if st.Match.BGPASPathSet != "" {
			matches = append(matches, "as-path="+st.Match.BGPASPathSet)
		}
		if st.Match.BGPASPathLength != "" {
			matches = append(matches, "as-path-len="+st.Match.BGPASPathLength)
		}
		if len(st.Match.Extra) > 0 {
			keys := make([]string, 0, len(st.Match.Extra))
			for k := range st.Match.Extra {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			for _, k := range keys {
				matches = append(matches, k+"="+st.Match.Extra[k])
			}
		}

		if len(matches) > 0 {
			for idx, wl := range wrapText(strings.Join(matches, ", "), max(8, w-9)) {
				prefix := "  match: "
				if idx > 0 {
					prefix = "         "
				}
				add(m.styles.keyLabel.Render(prefix) + m.styles.body.Render(wl))
			}
		}

		// Inline resolved prefix-set CIDRs!
		if st.Match.PrefixSet != "" {
			if ps, ok := m.prefixSets[st.Match.PrefixSet]; ok && ps != nil {
				for _, entry := range ps.Prefixes {
					cidr := entry.IPPrefix
					if entry.MaskLengthRange != "" {
						cidr += " (" + entry.MaskLengthRange + ")"
					}
					add(m.styles.muted.Render("    • ") + m.styles.codeText.Render(truncatePlain(cidr, max(6, w-6))))
				}
			} else if m.prefixSetsLoading[st.Match.PrefixSet] {
				add(m.styles.muted.Render("    • loading prefix-set..."))
			}
		}

		// Action + attribute modifications.
		res := emptyFallback(st.Action.PolicyResult, "next-statement")
		actStyle := m.styles.badgeNeutral
		switch strings.ToLower(res) {
		case "accept":
			actStyle = m.styles.badgeAccept
		case "reject":
			actStyle = m.styles.badgeReject
		}
		actLine := m.styles.keyLabel.Render("  action: ") + actStyle.Render(res)
		add(actLine)

		var mods []string
		if st.Action.LocalPreference != "" {
			mods = append(mods, "local-pref="+st.Action.LocalPreference)
		}
		if st.Action.MED != "" {
			mods = append(mods, "med="+st.Action.MED)
		}
		if st.Action.ASPathPrepend != "" {
			mods = append(mods, "as-prepend="+st.Action.ASPathPrepend)
		}
		if len(st.Action.Communities) > 0 {
			mods = append(mods, "comm=["+strings.Join(st.Action.Communities, ",")+"]")
		}
		if st.Action.NextHop != "" {
			mods = append(mods, "next-hop="+st.Action.NextHop)
		}
		mods = append(mods, st.Action.Modifications...)
		if len(mods) > 0 {
			for _, wl := range wrapText("set: "+strings.Join(mods, ", "), max(8, w-4)) {
				add("    " + m.styles.codeText.Render(wl))
			}
		}
	}

	if pol.DefaultAction != "" {
		defStyle := m.styles.badgeNeutral
		if strings.EqualFold(pol.DefaultAction, "accept") {
			defStyle = m.styles.badgeAccept
		} else if strings.EqualFold(pol.DefaultAction, "reject") {
			defStyle = m.styles.badgeReject
		}
		add(m.styles.keyLabel.Render("default-action: ") + defStyle.Render(pol.DefaultAction))
	}

	return rows
}

// buildGenericLeafRefRows renders filterable clickable candidates for any other YANG leafref,
// plus a live Object Preview tree for the currently selected (or top matching) candidate.
func (m *Model) buildGenericLeafRefRows(w int) []hudRenderedRow {
	var rows []hudRenderedRow
	add := func(text string, hit hudHit) {
		rows = append(rows, hudRenderedRow{text: text, hit: hit})
	}

	headerTitle := "CANDIDATES (leafref)"
	if m.resolved.IsListKeyLookup {
		headerTitle = "EXISTING INSTANCES (list key)"
	}
	add(m.formatAssistHeader(headerTitle, m.resolved.FilterToken, w), hudHit{})
	if scopeSummary := formatScopeKey(m.resolved.ScopeKeys); scopeSummary != "" {
		add(m.styles.keyLabel.Render("Scope: ")+m.styles.badgeBound.Render(truncatePlain(scopeSummary, max(6, w-7))), hudHit{})
	}

	if !m.dataConnected() {
		add(m.styles.badgeWarn.Render("YANG-only mode (no live gNMI)"), hudHit{})
		add(m.styles.muted.Render("Connect gNMI (F6) to populate existing instances."), hudHit{})
		return rows
	}
	if m.genericLoading && len(m.genericItems) == 0 {
		add(m.styles.muted.Render("Querying existing targets..."), hudHit{})
		return rows
	}
	if m.genericErr != nil && len(m.genericItems) == 0 {
		add(m.styles.badgeReject.Render("Fetch error: "+truncatePlain(m.genericErr.Error(), max(6, w-13))), hudHit{})
		return rows
	}

	items := m.visibleGenericCandidates()
	if len(items) == 0 {
		if m.resolved.IsListKeyLookup {
			if m.cliCtx.Datastore == model.DatastoreRunning {
				add(m.styles.muted.Render("No matching configured instances in running config."), hudHit{})
			} else if m.cliCtx.Datastore == model.DatastoreState {
				add(m.styles.muted.Render("No matching instances in state."), hudHit{})
			} else if m.resolved.FilterToken != "" {
				add(m.styles.muted.Render(truncatePlain("No existing match — press Enter to create '"+m.resolved.FilterToken+"'.", w)), hudHit{})
			} else {
				add(m.styles.muted.Render("No existing instances yet — type a new name."), hudHit{})
			}
		} else {
			add(m.styles.muted.Render("No matching targets found."), hudHit{})
		}
		return rows
	}

	genSummary := fmt.Sprintf("%d targets • Alt+1..9 / Click to insert", len(items))
	if m.cliCtx.Datastore == model.DatastoreCandidate && m.cliCtx.Dirty {
		genSummary = fmt.Sprintf("%d targets (committed) • Alt+1..9 / Click", len(items))
	}
	add(m.styles.muted.Render(truncatePlain(genSummary, w)), hudHit{})

	sel := clampIndex(m.selectedIdx, len(items))
	for i, c := range items {
		isSel := i == sel
		caret := " "
		if isSel {
			caret = "▸"
		}
		keyPrefix := "    "
		if i < 9 {
			keyPrefix = fmt.Sprintf("[%d] ", i+1)
		}
		tagStr := ""
		if c.Tag != "" {
			tagStr = "[" + truncatePlain(c.Tag, 14) + "]"
		}
		valW := max(8, w-1-4-len(tagStr)-1)
		hit := hudHit{
			kind:  hudHitInsertValue,
			value: c.Value,
			index: i,
		}
		if isSel && m.focus == FocusHUD {
			plain := caret + keyPrefix + padPlainRight(c.Value, valW)
			if tagStr != "" {
				plain += " " + tagStr
			}
			add(m.styles.rowSelected.Render(padPlainRight(plain, w)), hit)
		} else {
			valStyle := m.styles.valueText
			caretStyled := " "
			if isSel {
				valStyle = m.styles.pathText
				caretStyled = m.styles.quickKeyBadge.Render(caret)
			}
			line := caretStyled + m.styles.quickKeyBadge.Render(keyPrefix) + valStyle.Render(padPlainRight(c.Value, valW))
			if tagStr != "" {
				ts := m.styles.badgeNeutral
				lowTag := strings.ToLower(c.Tag)
				if lowTag == "free" || lowTag == "up" || lowTag == "enable" {
					ts = m.styles.badgeFree
				} else if lowTag == "down" || lowTag == "disable" {
					ts = m.styles.statusDown
				} else if strings.HasPrefix(lowTag, "bound") || strings.HasPrefix(lowTag, "ni:") {
					ts = m.styles.badgeBound
				}
				line += " " + ts.Render(tagStr)
			}
			add(line, hit)
		}
		if c.Summary != "" {
			add("     "+m.styles.muted.Render(truncatePlain(c.Summary, max(6, w-5))), hit)
		}
	}

	// Render live Object Preview for the currently highlighted/selected (or top matching) candidate.
	if sel >= 0 && sel < len(items) {
		cand := items[sel]
		if len(cand.PreviewLines) > 0 || cand.ConcretePath != "" {
			add("", hudHit{})
			add(m.styles.subtleRule.Render(strings.Repeat("─", w)), hudHit{})
			add(m.styles.sectionTitle.Render("OBJECT PREVIEW: "+truncatePlain(cand.Value, max(6, w-16))), hudHit{})
			if cand.ConcretePath != "" {
				for _, wl := range wrapText(cand.ConcretePath, w) {
					add(m.styles.muted.Render(wl), hudHit{})
				}
			}
			rows = append(rows, m.buildObjectPreviewLinesRows(cand.PreviewLines, w)...)
		}
	}

	return rows
}

// buildObjectPreviewLinesRows renders SR Linux-style indented object preview lines
// with syntax-accented keys, container headers, and semantic scalar values.
func (m *Model) buildObjectPreviewLinesRows(lines []string, w int) []hudRenderedRow {
	if len(lines) == 0 {
		return nil
	}
	rows := make([]hudRenderedRow, 0, len(lines))
	for _, line := range lines {
		rows = append(rows, hudRenderedRow{text: m.formatObjectPreviewLine(line, w)})
	}
	return rows
}

func (m *Model) formatObjectPreviewLine(line string, w int) string {
	trimmed := strings.TrimSpace(line)
	if trimmed == "" {
		return ""
	}
	if strings.HasPrefix(trimmed, "... (+") {
		return m.styles.muted.Render(truncatePlain(line, w))
	}

	indentLen := len(line) - len(strings.TrimLeft(line, " "))
	if indentLen > w/2 {
		indentLen = w / 2
	}
	indent := line[:indentLen]
	rest := strings.TrimLeft(line, " ")
	avail := max(4, w-indentLen)

	sp := strings.IndexByte(rest, ' ')
	if sp < 0 {
		// Nested container header (e.g. "ipv4", "match", "action", "timers").
		return indent + m.styles.pathText.Render(truncatePlain(rest, avail))
	}

	key := rest[:sp]
	val := strings.TrimSpace(rest[sp+1:])
	if val == "" {
		return indent + m.styles.codeText.Render(truncatePlain(key, avail))
	}

	keyW := len(key)
	if keyW+1 >= avail {
		return indent + m.styles.codeText.Render(truncatePlain(rest, avail))
	}
	valAvail := max(2, avail-keyW-1)
	valText := truncatePlain(val, valAvail)

	valStyle := m.styles.valueText
	switch strings.ToLower(val) {
	case "enable", "accept", "up", "true":
		valStyle = m.styles.statusUp
	case "disable", "reject", "drop", "down", "false":
		valStyle = m.styles.statusDown
	}

	return indent + m.styles.codeText.Render(key) + " " + valStyle.Render(valText)
}

// buildOverviewRows renders the calm Bottom Zone CHILDREN drawer for Context Overview.
// (Path, mode badge, live telemetry card, and compact description live in the anchored Top Zone.)
func (m *Model) buildOverviewRows(w int) []hudRenderedRow {
	var rows []hudRenderedRow
	add := func(text string, hit hudHit) {
		rows = append(rows, hudRenderedRow{text: text, hit: hit})
	}

	// Child YANG nodes (hides RO state-only nodes by default in running/candidate modes with clickable toggle).
	children, hiddenRO := m.visibleOverviewChildrenWithHiddenCount()
	totalROInNode := hiddenRO
	if m.showAllSchemaNodes && (m.cliCtx.Datastore == model.DatastoreRunning || m.cliCtx.Datastore == model.DatastoreCandidate) {
		for _, ch := range children {
			if !ch.Config {
				totalROInNode++
			}
		}
	}
	filterTok := strings.TrimSpace(m.resolved.FilterToken)
	if len(children) == 0 && hiddenRO == 0 {
		if filterTok != "" {
			add(m.formatAssistHeader("CHILDREN (0)", filterTok, w), hudHit{})
			add(m.styles.muted.Render(truncatePlain(fmt.Sprintf("No children matching %q.", filterTok), w)), hudHit{})
			return rows
		}
		if m.resolved.Node != nil && m.resolved.Node.IsLeaf() {
			add(m.styles.muted.Render("Leaf node • press F4 to search or click CLI to X-Ray."), hudHit{})
		}
		return rows
	}

	isConfigMode := m.cliCtx.Datastore == model.DatastoreRunning || m.cliCtx.Datastore == model.DatastoreCandidate
	if isConfigMode && totalROInNode > 0 {
		var togglePlain string
		var leftTitle string
		if m.showAllSchemaNodes {
			leftTitle = fmt.Sprintf("CHILDREN (%d • All)", len(children))
			togglePlain = "[Hide RO · a]"
		} else {
			leftTitle = fmt.Sprintf("CHILDREN (%d)", len(children))
			togglePlain = fmt.Sprintf("[+%d RO · a]", hiddenRO)
		}
		if filterTok != "" {
			leftTitle = fmt.Sprintf("CHILDREN (%d · %s)", len(children), filterTok)
		}
		left := m.styles.sectionTitle.Render(truncatePlain(leftTitle, max(8, w-len(togglePlain)-1)))
		right := m.styles.backBadge.Render(togglePlain)
		gap := max(1, w-lipgloss.Width(left)-lipgloss.Width(right))
		add(left+strings.Repeat(" ", gap)+right, hudHit{kind: hudHitToggleShowAll})
	} else if filterTok != "" {
		add(m.formatAssistHeader(fmt.Sprintf("CHILDREN (%d)", len(children)), filterTok, w), hudHit{})
	} else {
		childHdr := fmt.Sprintf("CHILDREN (%d) • Click insert · ⓘ X-Ray", len(children))
		if m.cliCtx.Datastore == model.DatastoreState {
			childHdr = fmt.Sprintf("CHILDREN (%d • RO first) • ⓘ X-Ray", len(children))
		}
		add(m.styles.sectionTitle.Render(truncatePlain(childHdr, w)), hudHit{})
	}

	if len(children) == 0 && hiddenRO > 0 {
		add(m.styles.muted.Render(truncatePlain(fmt.Sprintf("%d RO state items hidden — click header or press 'a'", hiddenRO), w)), hudHit{kind: hudHitToggleShowAll})
		return rows
	}

	configuredSet, hasConfiguredInfo := m.activeRunningConfiguredChildren()

	sel := clampIndex(m.selectedIdx, len(children))
	inspectCol := max(1, w-1) // right-edge " ⓘ" icon click target (relX >= innerW-1 covers 3 cols)
	for i, ch := range children {
		icon := kindIcon(ch.Kind)
		badge := "RW"
		iconStyle := m.styles.accentLink
		nameStyle := m.styles.valueText
		badgeStyle := m.styles.badgeConfig
		if !ch.Config {
			badge = "RO"
			badgeStyle = m.styles.badgeState
		} else if hasConfiguredInfo {
			if configuredSet[ch.Name] {
				iconStyle = m.styles.childConfiguredIcon
				nameStyle = m.styles.childConfigured
				badgeStyle = m.styles.badgeConfig
			} else {
				iconStyle = m.styles.badgeConfigDim
				nameStyle = m.styles.childUnconfigured
				badgeStyle = m.styles.badgeConfigDim
			}
		}
		// Reserve 2 columns at right edge for " ⓘ" so icons align cleanly in a vertical column.
		bodyW := max(8, w-2)
		nameW := min(20, max(8, bodyW-6))
		descW := bodyW - 2 - nameW - 4
		hit := hudHit{
			kind:          hudHitInsertValue,
			value:         ch.Name,
			schemaPath:    ch.Path,
			index:         i,
			inspectStartX: inspectCol,
		}
		if i == sel && m.focus == FocusHUD {
			plain := icon + " " + padPlainRight(ch.Name, nameW) + " " + badge
			if descW >= 6 && ch.Description != "" {
				plain += " " + truncatePlain(firstSentence(ch.Description), descW)
			}
			rowPlain := padPlainRight(plain, bodyW) + " ⓘ"
			add(m.styles.rowSelected.Render(padPlainRight(rowPlain, w)), hit)
		} else {
			descText := ""
			if descW >= 6 && ch.Description != "" {
				descText = truncatePlain(firstSentence(ch.Description), descW)
			}
			line := iconStyle.Render(icon) + " " +
				nameStyle.Render(padPlainRight(ch.Name, nameW)) + " " +
				badgeStyle.Render(badge)
			if descText != "" {
				line += " " + m.styles.muted.Render(descText)
			}
			pad := max(0, bodyW-lipgloss.Width(line))
			line += strings.Repeat(" ", pad) + " " + m.styles.muted.Render("ⓘ")
			add(line, hit)
		}
	}

	return rows
}

// activeRunningConfiguredChildren returns the committed-config child set for the
// current overview context strictly when in running datastore mode with a live gNMI
// connection and a matching concrete path (never in candidate or state mode).
func (m *Model) activeRunningConfiguredChildren() (map[string]bool, bool) {
	if m.cliCtx.Datastore != model.DatastoreRunning || !m.dataConnected() || !m.configuredChildrenLoaded {
		return nil, false
	}
	cur := m.currentConcreteOverviewPath()
	if cur == "" || m.configuredChildrenPath != cur {
		return nil, false
	}
	return m.configuredChildren, true
}

// buildEnumConstraintRows renders a zero-latency live card for non-leafref YANG leaves
// displaying valid enum choices (clickable / Alt+1..9 insertable) and/or numeric/pattern constraints.
func (m *Model) buildEnumConstraintRows(w int) []hudRenderedRow {
	var rows []hudRenderedRow
	add := func(text string, hit hudHit) {
		rows = append(rows, hudRenderedRow{text: text, hit: hit})
	}

	node := m.resolved.EnumNode
	if node == nil {
		node = m.resolved.Node
	}
	if node == nil {
		return m.buildOverviewRows(w)
	}

	title := "LEAF CONSTRAINTS"
	if len(node.Enums) > 0 {
		switch {
		case strings.HasPrefix(node.DataType, "identityref"):
			title = "VALID VALUES (identityref)"
		case node.DataType == "boolean":
			title = "VALID VALUES (boolean)"
		default:
			title = "VALID VALUES (enum)"
		}
	}
	add(m.formatAssistHeader(title, m.resolved.FilterToken, w), hudHit{})
	if node.Name != "" {
		subLine := m.styles.pathText.Render(truncatePlain(node.Name, max(6, w-12)))
		if badges := m.formatNodeBadges(node); badges != "" {
			subLine += " " + badges
		}
		add(subLine, hudHit{})
	}

	opts := m.visibleEnumOptions()
	if len(node.Enums) > 0 {
		add(m.styles.muted.Render(truncatePlain(fmt.Sprintf("%d choices • Alt+1..9 / Click to insert", len(opts)), w)), hudHit{})
		if len(opts) == 0 {
			add(m.styles.muted.Render("No matching enum values."), hudHit{})
		} else {
			sel := clampIndex(m.selectedIdx, len(opts))
			for i, val := range opts {
				isSel := i == sel
				caret := " "
				if isSel {
					caret = "▸"
				}
				keyPrefix := "    "
				if i < 9 {
					keyPrefix = fmt.Sprintf("[%d] ", i+1)
				}
				isDef := node.Default != "" && val == node.Default
				defTag := ""
				if isDef {
					defTag = " (default)"
				}
				hit := hudHit{kind: hudHitInsertValue, value: val, index: i}
				if isSel && m.focus == FocusHUD {
					add(m.styles.rowSelected.Render(padPlainRight(caret+keyPrefix+val+defTag, w)), hit)
				} else {
					valStyle := m.styles.valueText
					caretStyled := " "
					if isSel {
						valStyle = m.styles.pathText
						caretStyled = m.styles.quickKeyBadge.Render(caret)
					}
					line := caretStyled + m.styles.quickKeyBadge.Render(keyPrefix) + valStyle.Render(val)
					if isDef {
						line += " " + m.styles.badgeFree.Render("(default)")
					}
					add(line, hit)
				}
			}
		}
		add("", hudHit{})
	} else if node.Default != "" {
		hit := hudHit{kind: hudHitInsertValue, value: node.Default, index: 0}
		add(m.styles.quickKeyBadge.Render("▸[1] ")+m.styles.pathText.Render(node.Default)+" "+m.styles.badgeFree.Render("(default • Click/Alt+1)"), hit)
		add("", hudHit{})
	}

	// Constraints & metadata.
	addKV := func(k, v string) {
		if v == "" {
			return
		}
		for idx, wl := range wrapText(v, max(6, w-10)) {
			lbl := padPlainRight(k+":", 10)
			if idx > 0 {
				lbl = strings.Repeat(" ", 10)
			}
			add(m.styles.keyLabel.Render(lbl)+m.styles.codeText.Render(wl), hudHit{})
		}
	}
	addKV("Type", node.DataType)
	addKV("Range", node.Range)
	addKV("Units", node.Units)
	if len(node.Patterns) > 0 {
		addKV("Pattern", strings.Join(node.Patterns, "; "))
	}
	if len(node.Must) > 0 {
		addKV("Must", strings.Join(node.Must, "; "))
	}
	if len(node.When) > 0 {
		addKV("When", strings.Join(node.When, "; "))
	}

	if node.Description != "" {
		add("", hudHit{})
		add(m.styles.subtleRule.Render(strings.Repeat("─", w)), hudHit{})
		add(m.styles.sectionTitle.Render("DESCRIPTION"), hudHit{})
		for _, wl := range wrapText(node.Description, w) {
			add(m.styles.body.Render(wl), hudHit{})
		}
	}

	return rows
}

func (m *Model) formatDatastoreModeBanner(w int) string {
	switch m.cliCtx.Datastore {
	case model.DatastoreState:
		return formatBadge(m.styles.badgeState, "STATE") + " " +
			m.styles.muted.Render(truncatePlain("Read-only operational state", max(6, w-8)))
	case model.DatastoreCandidate:
		if m.cliCtx.Dirty {
			return formatBadge(m.styles.badgeWarn, "* CANDIDATE") + " " +
				m.styles.muted.Render(truncatePlain("Editable • uncommitted edits", max(6, w-14)))
		}
		return formatBadge(m.styles.badgeState, "CANDIDATE") + " " +
			m.styles.muted.Render(truncatePlain("Editable config", max(6, w-12)))
	case model.DatastoreRunning:
		return formatBadge(m.styles.badgeConfig, "RUNNING") + " " +
			m.styles.muted.Render(truncatePlain("Read-only committed config", max(6, w-10)))
	default:
		return ""
	}
}

// buildXRayRows renders the YANG X-Ray inspector for a clicked CLI line or schema node.
func (m *Model) buildXRayRows(w int) []hudRenderedRow {
	var rows []hudRenderedRow
	add := func(text string, hit hudHit) {
		rows = append(rows, hudRenderedRow{text: text, hit: hit})
	}

	if len(m.xrayHistory) > 0 {
		backPlain := "[← Back]"
		titlePlain := "YANG X-RAY INSPECTOR"
		if lipgloss.Width(titlePlain)+1+lipgloss.Width(backPlain) > w {
			titlePlain = "YANG X-RAY"
		}
		left := m.styles.sectionTitle.Render(truncatePlain(titlePlain, max(6, w-lipgloss.Width(backPlain)-1)))
		right := m.styles.backBadge.Render(backPlain)
		gap := w - lipgloss.Width(left) - lipgloss.Width(right)
		if gap < 1 {
			gap = 1
		}
		add(left+strings.Repeat(" ", gap)+right, hudHit{kind: hudHitXRayBack})
	} else {
		add(m.styles.sectionTitle.Render("YANG X-RAY INSPECTOR"), hudHit{})
	}

	if m.xrayTarget == nil && m.xrayNode == nil {
		add(m.styles.subtleRule.Render(strings.Repeat("─", w)), hudHit{})
		add(m.styles.muted.Render("Click any line in the sr_cli pane"), hudHit{})
		add(m.styles.muted.Render("(info, info flat, show, or prompt)"), hudHit{})
		add(m.styles.muted.Render("to inspect its YANG schema & live state."), hudHit{})
		return rows
	}

	schemaPath := "/"
	if m.xrayNode != nil && m.xrayNode.Path != "" {
		schemaPath = m.xrayNode.Path
	} else if m.xrayTarget != nil && m.xrayTarget.SchemaPath != "" {
		schemaPath = m.xrayTarget.SchemaPath
	}
	for _, wl := range wrapText(schemaPath, w) {
		add(m.styles.pathText.Render(wl), hudHit{})
	}

	// Module + Config/State + Mandatory + Presence badges.
	if m.xrayNode != nil {
		if m.xrayNode.Module != "" {
			add(m.styles.keyLabel.Render("Module: ")+m.styles.muted.Render(truncatePlain(m.xrayNode.Module, max(6, w-8))), hudHit{})
		}
		if badges := m.formatNodeBadges(m.xrayNode); badges != "" {
			add(badges, hudHit{})
		}
	} else if m.xrayTarget != nil && m.xrayTarget.Source != "" {
		add(formatBadge(m.styles.badgeNeutral, string(m.xrayTarget.Source)), hudHit{})
	}

	// Copyable gNMI path + quick Type-into-CLI action rows.
	gnmiPath := buildGNMIPathForTarget(m.xrayTarget, m.xrayNode, m.cfg.Schema)
	add("", hudHit{})
	copyLabel := "[c] Copy gNMI path"
	if m.clipboardMsg != "" {
		copyLabel = "✓ " + m.clipboardMsg
	}
	copyHit := hudHit{kind: hudHitCopyGNMI, value: gnmiPath}
	add(m.styles.accentLink.Render(copyLabel), copyHit)
	for _, wl := range wrapText(gnmiPath, w) {
		add(m.styles.codeText.Render(wl), copyHit)
	}
	if m.xrayNode != nil && m.xrayNode.Name != "" {
		insertLabel := fmt.Sprintf("[i] Type '%s' into CLI", truncatePlain(m.xrayNode.Name, max(6, w-20)))
		add(m.styles.accentLink.Render(insertLabel), hudHit{kind: hudHitInsertValue, value: m.xrayNode.Name})
	}

	// Clicked value & live operational/running state value (labeled per active datastore mode).
	valLabel := "Live state:    "
	switch m.xrayDatastore {
	case model.DatastoreState:
		valLabel = "State value:   "
	case model.DatastoreRunning:
		valLabel = "Running cfg:   "
	case model.DatastoreCandidate:
		valLabel = "Committed cfg: "
	}
	if m.xrayTarget != nil && m.xrayTarget.ReferencedValue != "" {
		add(m.styles.keyLabel.Render("Clicked value: ")+m.styles.valueText.Render(truncatePlain(m.xrayTarget.ReferencedValue, max(6, w-15))), hudHit{})
	}
	if m.xrayStateLoading {
		add(m.styles.keyLabel.Render(valLabel)+m.styles.muted.Render("fetching..."), hudHit{})
	} else if m.xrayStateValue != "" {
		if strings.Contains(m.xrayStateValue, "\n") {
			// Structured container/list config or state: render as a clean syntax-accented SR Linux block
			// instead of cramming raw JSON onto a single line.
			add("", hudHit{})
			add(m.styles.subtleRule.Render(strings.Repeat("─", w)), hudHit{})
			add(m.styles.sectionTitle.Render(strings.ToUpper(strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(valLabel), ":")))), hudHit{})
			rows = append(rows, m.buildObjectPreviewLinesRows(strings.Split(m.xrayStateValue, "\n"), w)...)
		} else {
			for idx, wl := range wrapText(m.xrayStateValue, max(6, w-15)) {
				lbl := valLabel
				if idx > 0 {
					lbl = "               "
				}
				add(m.styles.keyLabel.Render(lbl)+m.styles.badgeConfig.Render(wl), hudHit{})
			}
		}
	} else if m.xrayStateErr != nil && m.dataConnected() {
		add(m.styles.keyLabel.Render(valLabel)+m.styles.muted.Render(truncatePlain("n/a ("+m.xrayStateErr.Error()+")", max(6, w-15))), hudHit{})
	} else if !m.dataConnected() {
		add(m.styles.keyLabel.Render(valLabel)+m.styles.badgeWarn.Render("YANG-only"), hudHit{})
	}

	// YANG Description.
	if m.xrayNode != nil && m.xrayNode.Description != "" {
		add("", hudHit{})
		add(m.styles.subtleRule.Render(strings.Repeat("─", w)), hudHit{})
		add(m.styles.sectionTitle.Render("DESCRIPTION"), hudHit{})
		for _, wl := range wrapText(m.xrayNode.Description, w) {
			add(m.styles.body.Render(wl), hudHit{})
		}
	}

	// Schema Type & Constraints block.
	if m.xrayNode != nil {
		n := m.xrayNode
		add("", hudHit{})
		add(m.styles.subtleRule.Render(strings.Repeat("─", w)), hudHit{})
		add(m.styles.sectionTitle.Render("SCHEMA METADATA"), hudHit{})
		addKV := func(k, v string) {
			if v == "" {
				return
			}
			for idx, wl := range wrapText(v, max(6, w-10)) {
				lbl := padPlainRight(k+":", 10)
				if idx > 0 {
					lbl = strings.Repeat(" ", 10)
				}
				add(m.styles.keyLabel.Render(lbl)+m.styles.valueText.Render(wl), hudHit{})
			}
		}
		addKV("Kind", string(n.Kind))
		addKV("Type", n.DataType)
		if len(n.Enums) > 0 {
			addKV("Enums", strings.Join(n.Enums, " | "))
		}
		addKV("Range", n.Range)
		if len(n.Patterns) > 0 {
			addKV("Pattern", strings.Join(n.Patterns, "; "))
		}
		addKV("Default", n.Default)
		addKV("Units", n.Units)
		if len(n.Keys) > 0 {
			addKV("Keys", strings.Join(n.Keys, ", "))
		}
		if len(n.Must) > 0 {
			addKV("Must", strings.Join(n.Must, "; "))
		}
		if len(n.When) > 0 {
			addKV("When", strings.Join(n.When, "; "))
		}

		// Clickable LeafRef link.
		if n.LeafRefTarget != "" {
			add("", hudHit{})
			lrTarget := model.NormalizePath(n.LeafRefTarget)
			lrHit := hudHit{kind: hudHitInspectSchema, schemaPath: lrTarget}
			add(m.styles.keyLabel.Render("LeafRef → ")+m.styles.accentLink.Render(truncatePlain(lrTarget, max(6, w-10))), lrHit)
		}
	}

	// Referenced object live preview (e.g. clicked `import-policy [ IMPORT-SPINE ]`).
	if m.xrayPolicyLoading {
		add("", hudHit{})
		add(m.styles.subtleRule.Render(strings.Repeat("─", w)), hudHit{})
		add(m.styles.muted.Render("Loading referenced routing policy..."), hudHit{})
	} else if m.xrayPolicy != nil {
		add("", hudHit{})
		add(m.styles.subtleRule.Render(strings.Repeat("─", w)), hudHit{})
		rows = append(rows, m.buildPolicyPreviewRows(m.xrayPolicy, w)...)
	} else if m.xrayPrefixSet != nil {
		add("", hudHit{})
		add(m.styles.subtleRule.Render(strings.Repeat("─", w)), hudHit{})
		add(m.styles.sectionTitle.Render("PREFIX-SET: "+truncatePlain(m.xrayPrefixSet.Name, max(6, w-12))), hudHit{})
		for _, entry := range m.xrayPrefixSet.Prefixes {
			cidr := entry.IPPrefix
			if entry.MaskLengthRange != "" {
				cidr += " (" + entry.MaskLengthRange + ")"
			}
			add(m.styles.muted.Render("  • ")+m.styles.codeText.Render(truncatePlain(cidr, max(6, w-4))), hudHit{})
		}
	} else if m.xrayTarget != nil && m.xrayTarget.ReferencedValue != "" && m.xrayNode != nil && isInterfaceLeafRef(m.xrayNode.LeafRefTarget) {
		if sub := m.findSubinterfaceByName(m.xrayTarget.ReferencedValue); sub != nil {
			add("", hudHit{})
			add(m.styles.subtleRule.Render(strings.Repeat("─", w)), hudHit{})
			add(m.styles.sectionTitle.Render("REFERENCED INTERFACE"), hudHit{})
			add(m.styles.valueText.Render(sub.Name)+" "+m.styles.muted.Render(fmt.Sprintf("(%s/%s)", sub.AdminState, sub.OperState)), hudHit{})
			if sub.Description != "" {
				add(m.styles.body.Render(truncatePlain(sub.Description, w)), hudHit{})
			}
			if len(sub.IPv4Addrs) > 0 {
				add(m.styles.keyLabel.Render("IPv4: ")+m.styles.codeText.Render(strings.Join(sub.IPv4Addrs, ", ")), hudHit{})
			}
			if len(sub.IPv6Addrs) > 0 {
				add(m.styles.keyLabel.Render("IPv6: ")+m.styles.codeText.Render(strings.Join(sub.IPv6Addrs, ", ")), hudHit{})
			}
		}
	} else if m.xrayObjectLoading {
		add("", hudHit{})
		add(m.styles.subtleRule.Render(strings.Repeat("─", w)), hudHit{})
		add(m.styles.muted.Render("Loading referenced object preview..."), hudHit{})
	} else if len(m.xrayObjectPreview) > 0 {
		add("", hudHit{})
		add(m.styles.subtleRule.Render(strings.Repeat("─", w)), hudHit{})
		objTitle := "OBJECT PREVIEW"
		if m.xrayTarget != nil && m.xrayTarget.ReferencedValue != "" {
			objTitle = "OBJECT PREVIEW: " + truncatePlain(m.xrayTarget.ReferencedValue, max(6, w-16))
		}
		add(m.styles.sectionTitle.Render(objTitle), hudHit{})
		if m.xrayObjectPath != "" {
			for _, wl := range wrapText(m.xrayObjectPath, w) {
				add(m.styles.muted.Render(wl), hudHit{})
			}
		}
		rows = append(rows, m.buildObjectPreviewLinesRows(m.xrayObjectPreview, w)...)
	} else if m.xrayObjectErr != nil && m.xrayObjectPath != "" && m.dataConnected() {
		add("", hudHit{})
		add(m.styles.subtleRule.Render(strings.Repeat("─", w)), hudHit{})
		add(m.styles.sectionTitle.Render("OBJECT PREVIEW"), hudHit{})
		add(m.styles.muted.Render(truncatePlain("n/a ("+m.xrayObjectErr.Error()+")", w)), hudHit{})
	}

	return rows
}

// buildHelpRows renders the on-demand F1 Quick Help shortcut cheat sheet & session info.
func (m *Model) buildHelpRows(w int) []hudRenderedRow {
	var rows []hudRenderedRow
	add := func(text string) {
		rows = append(rows, hudRenderedRow{text: text})
	}

	left := m.styles.sectionTitle.Render("QUICK HELP")
	right := m.styles.muted.Render("Esc/F1 close")
	gap := max(1, w-lipgloss.Width(left)-lipgloss.Width(right))
	add(left + strings.Repeat(" ", gap) + right)
	add(m.styles.subtleRule.Render(strings.Repeat("─", w)))

	addRow := func(key, desc string) {
		keyW := min(13, max(8, w/3))
		descW := max(6, w-keyW-1)
		add(m.styles.quickKeyBadge.Render(padPlainRight(key, keyW)) + " " + m.styles.body.Render(truncatePlain(desc, descW)))
	}

	add(m.styles.sectionTitle.Render("GLOBAL SHORTCUTS"))
	addRow("F1 / ?", "Toggle this help sheet")
	addRow("F2 / Ctrl+\\", "Toggle right HUD panel")
	addRow("F3 / Alt+l", "Toggle Live Telemetry dock")
	addRow("F4", "Fuzzy YANG schema search")
	addRow("F5", "Force refresh live data")
	addRow("F6", "gNMI live auth modal")
	addRow("F7", "Toggle mouse mode (for copy)")
	addRow("Ctrl+]", "Switch focus CLI ↔ HUD")
	addRow("Alt+1..9", "Quick-insert assist choice")
	addRow("Alt+- / =", "Narrow / widen HUD pane")
	addRow("Alt+a", "Toggle RO state children")

	add("")
	add(m.styles.sectionTitle.Render("WHEN HUD IS FOCUSED"))
	addRow("Esc", "Return keyboard focus to CLI")
	addRow("1 / 2", "Switch Context / X-Ray tab")
	addRow("↑/↓ or j/k", "Move selection / scroll")
	addRow("Enter", "Complete selected item into CLI")
	addRow("x", "Inspect selected item in X-Ray")
	addRow("i", "Type X-Ray node into CLI")
	addRow("c", "Copy gNMI path (OSC 52)")
	addRow("l", "Expand / collapse Live dock")
	addRow("u", "Open gNMI auth modal (F6)")
	addRow("m", "Toggle mouse mode (F7)")
	addRow("a", "Show / hide RO children")
	addRow("Backspace", "X-Ray back history")
	addRow("/", "Open YANG schema search")

	add("")
	add(m.styles.sectionTitle.Render("MOUSE"))
	addRow("Click HUD", "Complete item (ⓘ / R-Click X-Ray)")
	addRow("Click CLI", "X-Ray any output/config line")
	addRow("Drag ┃", "Resize HUD pane width")
	addRow("Wheel", "Scroll active pane or HUD")

	add("")
	add(m.styles.subtleRule.Render(strings.Repeat("─", w)))
	add(m.styles.sectionTitle.Render("SESSION INFO"))

	ds := emptyFallback(m.cliCtx.Datastore, "detecting")
	if m.cliCtx.Datastore == model.DatastoreCandidate && m.cliCtx.Dirty {
		ds = "* candidate (uncommitted)"
	}
	addRow("Datastore", ds)
	if m.cliCtx.Hostname != "" {
		addRow("Node", m.cliCtx.Hostname)
	}
	backendStr := "YANG-only (offline)"
	if m.dataConnected() {
		backendStr = m.cfg.Data.BackendName()
	} else if m.cfg.Data != nil && m.cfg.Data.BackendName() != "" {
		backendStr = m.cfg.Data.BackendName()
	}
	addRow("Backend", backendStr)
	if m.cfg.Version != "" {
		addRow("Version", m.cfg.Version)
	}
	if m.cfg.Schema != nil {
		st := m.cfg.Schema.Stats()
		yangVal := fmt.Sprintf("%d nodes (%d leafrefs)", st.TotalNodes, st.LeafRefs)
		if st.EnabledFeatures > 0 {
			yangVal = fmt.Sprintf("%d nodes (%d features)", st.TotalNodes, st.EnabledFeatures)
		}
		addRow("YANG", yangVal)
	}

	return rows
}

func (m *Model) formatNodeBadges(n *model.SchemaNode) string {
	if n == nil {
		return ""
	}
	var parts []string
	if n.Config {
		parts = append(parts, formatBadge(m.styles.badgeConfig, "RW Config"))
	} else {
		parts = append(parts, formatBadge(m.styles.badgeState, "RO State"))
	}
	if n.Kind != "" {
		parts = append(parts, formatBadge(m.styles.badgeNeutral, string(n.Kind)))
	}
	if n.Mandatory {
		parts = append(parts, formatBadge(m.styles.badgeWarn, "Mandatory"))
	}
	if n.Presence != "" {
		parts = append(parts, formatBadge(m.styles.badgeNeutral, "Presence"))
	}
	if n.LeafRefTarget != "" {
		parts = append(parts, formatBadge(m.styles.badgeFree, "LeafRef"))
	}
	return strings.Join(parts, " ")
}

// renderFooter renders the compact 1-line status bar across the full terminal width.
func (m *Model) renderFooter(width int) string {
	if width <= 0 {
		return ""
	}

	brand := m.styles.footerBrand.Render(" srl-hud ")

	// Datastore / dirty badge.
	dsPlain := "running"
	dsStyle := m.styles.footerRunning
	switch m.cliCtx.Datastore {
	case model.DatastoreCandidate:
		if m.cliCtx.Dirty {
			dsPlain = "* candidate"
			dsStyle = m.styles.footerDirty
		} else {
			dsPlain = "candidate"
			dsStyle = m.styles.footerCandidate
		}
	case model.DatastoreRunning:
		dsPlain = "running"
		dsStyle = m.styles.footerRunning
	case model.DatastoreState:
		dsPlain = "state"
		dsStyle = m.styles.footerState
	default:
		if m.cliCtx.Mode == model.CLIModeBash {
			dsPlain = "bash"
			dsStyle = m.styles.footerHints
		} else if m.cliCtx.Mode == model.CLIModePager {
			dsPlain = "pager"
			dsStyle = m.styles.footerWarn
		}
	}
	dsPart := dsStyle.Render(" " + dsPlain + " ")

	// Backend status.
	var backendPart string
	if m.dataConnected() {
		backendPart = m.styles.footerOK.Render(" gNMI ✓ ")
	} else {
		backendPart = m.styles.footerWarn.Render(" YANG-only ")
	}

	// Transient clipboard, scrollback, or mouse-off status.
	statusExtra := ""
	if m.clipboardMsg != "" {
		statusExtra = m.styles.footerOK.Render(" ✓ " + m.clipboardMsg + " ")
	} else if m.leftScrollOffset > 0 {
		statusExtra = m.styles.footerWarn.Render(fmt.Sprintf(" ↑%d ", m.leftScrollOffset))
	} else if !m.mouseEnabled {
		statusExtra = m.styles.footerWarn.Render(" Mouse:OFF ")
	}

	// Right-side hints (adaptively shortened for narrow terminals).
	hintsPlain := " F1 Help • F2 HUD • F3 Live • F4 Search • F6 Auth "
	if width < 126 {
		hintsPlain = " F1 Help • F2 HUD • F3 Live • F4 Search "
	}
	if width < 96 {
		hintsPlain = " F1 Help • F2 HUD • F3 Live "
	}
	if width < 72 {
		hintsPlain = " F1 Help • F2 HUD "
	}
	hintsPart := m.styles.footerHints.Render(hintsPlain)

	sep := m.styles.footerHints.Render("│")

	fixedW := lipgloss.Width(brand) + lipgloss.Width(sep) + lipgloss.Width(dsPart) +
		lipgloss.Width(sep) + lipgloss.Width(backendPart) + lipgloss.Width(statusExtra) +
		lipgloss.Width(hintsPart) + 2

	// Breadcrumb path takes remaining space in the center.
	crumb := "/"
	if len(m.cliCtx.ActivePath) > 0 {
		crumb = "/" + strings.Join(m.cliCtx.ActivePath, "/")
	} else if len(m.cliCtx.PromptPath) > 0 {
		crumb = "/" + strings.Join(m.cliCtx.PromptPath, "/")
	}

	availCrumb := width - fixedW
	var crumbPart string
	if availCrumb >= 6 {
		crumbStr := truncatePathLeft(crumb, availCrumb-2)
		crumbPart = sep + m.styles.footerPath.Render(" "+crumbStr+" ")
	}

	leftSide := brand + sep + dsPart + crumbPart
	rightSide := statusExtra + backendPart + sep + hintsPart

	leftW := lipgloss.Width(leftSide)
	rightW := lipgloss.Width(rightSide)
	gap := width - leftW - rightW

	// Record exact interactive click boundaries for the gNMI/YANG-only status badge and right hints.
	rightStart := leftW
	if gap > 0 {
		rightStart = leftW + gap
	}
	m.footerAuthStartX = rightStart + lipgloss.Width(statusExtra)
	m.footerAuthEndX = m.footerAuthStartX + lipgloss.Width(backendPart)
	m.footerHintsStartX = m.footerAuthEndX + lipgloss.Width(sep)

	if gap < 0 {
		return fitStyledLine(leftSide+rightSide, width)
	}
	fill := m.styles.footerBg.Render(strings.Repeat(" ", gap))
	return fitStyledLine(leftSide+fill+rightSide, width)
}

func truncatePathLeft(path string, maxW int) string {
	if maxW <= 0 {
		return ""
	}
	if len(path) <= maxW {
		return path
	}
	if maxW <= 2 {
		return truncatePlain(path, maxW)
	}
	return "…" + path[len(path)-(maxW-1):]
}

func kindIcon(k model.NodeKind) string {
	switch k {
	case model.NodeKindContainer:
		return "▸"
	case model.NodeKindList:
		return "≡"
	case model.NodeKindLeaf, model.NodeKindLeafList:
		return "•"
	default:
		return "·"
	}
}

func firstSentence(s string) string {
	s = strings.TrimSpace(strings.ReplaceAll(s, "\n", " "))
	if idx := strings.Index(s, ". "); idx > 0 {
		return s[:idx+1]
	}
	return s
}

func emptyFallback(s, fallback string) string {
	if strings.TrimSpace(s) == "" {
		return fallback
	}
	return s
}

func clampIndex(idx, n int) int {
	if n <= 0 {
		return 0
	}
	if idx < 0 {
		return 0
	}
	if idx >= n {
		return n - 1
	}
	return idx
}
