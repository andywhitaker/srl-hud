package tui

import (
	"context"
	"fmt"
	"strings"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"

	"srl-hud/internal/model"
)

// watchUpdateMsg delivers a realtime gNMI Subscribe snapshot (or stream close) into Bubble Tea.
type watchUpdateMsg struct {
	seq    uint64
	ctx    context.Context
	ch     <-chan model.LiveUpdate
	update model.LiveUpdate
	closed bool
}

// detectWatchTarget determines whether the active SR Linux CLI context corresponds to an
// interface or BGP subtree eligible for realtime gNMI Subscribe streaming.
func detectWatchTarget(schemaPath string, keyValues map[string]string) model.WatchTarget {
	if len(keyValues) == 0 {
		return model.WatchTarget{}
	}
	norm := model.NormalizePath(schemaPath)
	switch {
	case norm == "/interface" || strings.HasPrefix(norm, "/interface/"):
		baseIf := stripSubifSuffix(strings.TrimSpace(keyValues["interface"]))
		if baseIf != "" && baseIf != "*" {
			return model.WatchTarget{
				Kind:          model.WatchInterface,
				InterfaceName: baseIf,
			}
		}

	case norm == "/tunnel-interface" || strings.HasPrefix(norm, "/tunnel-interface/"):
		ti := strings.TrimSpace(keyValues["tunnel-interface"])
		if ti != "" && ti != "*" {
			return model.WatchTarget{
				Kind:            model.WatchVXLAN,
				TunnelInterface: ti,
				VXLANIndex:      strings.TrimSpace(keyValues["vxlan-interface"]),
			}
		}

	case norm == "/network-instance/protocols/bgp" || strings.HasPrefix(norm, "/network-instance/protocols/bgp/"):
		ni := strings.TrimSpace(keyValues["network-instance"])
		if ni != "" && ni != "*" {
			return model.WatchTarget{
				Kind:            model.WatchBGP,
				NetworkInstance: ni,
			}
		}

	case norm == "/network-instance/protocols/ospf" || strings.HasPrefix(norm, "/network-instance/protocols/ospf/"):
		ni := strings.TrimSpace(keyValues["network-instance"])
		if ni != "" && ni != "*" {
			return model.WatchTarget{
				Kind:            model.WatchOSPF,
				NetworkInstance: ni,
				InstanceName:    strings.TrimSpace(keyValues["instance"]),
			}
		}

	case norm == "/network-instance/protocols/isis" || strings.HasPrefix(norm, "/network-instance/protocols/isis/"):
		ni := strings.TrimSpace(keyValues["network-instance"])
		if ni != "" && ni != "*" {
			return model.WatchTarget{
				Kind:            model.WatchISIS,
				NetworkInstance: ni,
				InstanceName:    strings.TrimSpace(keyValues["instance"]),
			}
		}

	case norm == "/network-instance" || strings.HasPrefix(norm, "/network-instance/"):
		ni := strings.TrimSpace(keyValues["network-instance"])
		if ni != "" && ni != "*" {
			return model.WatchTarget{
				Kind:            model.WatchNetworkInstance,
				NetworkInstance: ni,
			}
		}
	}
	return model.WatchTarget{}
}

// stripSubifSuffix removes any trailing ".subif" suffix from an interface name
// (e.g. "ethernet-1/1.0" -> "ethernet-1/1").
func stripSubifSuffix(name string) string {
	if dot := strings.IndexByte(name, '.'); dot > 0 {
		return name[:dot]
	}
	return name
}

// waitForWatchUpdateCmd waits for the next realtime LiveUpdate from ch or exits immediately
// when ctx is canceled so Update/View never block and goroutines never leak.
func waitForWatchUpdateCmd(seq uint64, ctx context.Context, ch <-chan model.LiveUpdate) tea.Cmd {
	if ch == nil {
		return nil
	}
	return func() tea.Msg {
		select {
		case <-ctx.Done():
			return watchUpdateMsg{seq: seq, closed: true}
		case upd, ok := <-ch:
			if !ok {
				return watchUpdateMsg{seq: seq, closed: true}
			}
			return watchUpdateMsg{
				seq:    seq,
				ctx:    ctx,
				ch:     ch,
				update: upd,
			}
		}
	}
}

// syncWatchTarget starts, keeps, or cancels the active realtime gNMI Subscribe stream
// based on HUD visibility, datastore connectivity, and the resolved CLI WatchTarget.
// When switching between two live watch targets, it keeps the previous card rendered
// (stale-while-revalidate) until the new snapshot arrives so the layout never jumps.
func (m *Model) syncWatchTarget() tea.Cmd {
	desired := m.resolved.WatchTarget
	if !m.hudOpen || !m.layout.ShowHUD || !m.dataConnected() || desired.Kind == "" {
		m.stopWatch()
		return nil
	}
	if desired == m.activeWatchTarget && m.watchCancel != nil {
		return nil
	}

	hadLiveCard := m.hasLiveCard()
	if hadLiveCard {
		// Stale-while-revalidate: cancel old stream without blanking the displayed card
		// until the new target's snapshot arrives.
		m.cancelWatchStreamOnly()
		m.liveWatchUpdating = true
	} else {
		m.stopWatch()
	}
	m.liveDockScroll = 0

	watchCtx, cancel := context.WithCancel(context.Background())
	m.watchSeq++
	seq := m.watchSeq
	m.activeWatchTarget = desired
	m.watchCancel = cancel

	ch, err := m.cfg.Data.Watch(watchCtx, desired)
	if err != nil {
		cancel()
		m.watchCancel = nil
		m.activeWatchTarget = model.WatchTarget{}
		m.liveWatchErr = err
		m.liveWatchUpdating = false
		return nil
	}
	if ch == nil {
		cancel()
		m.watchCancel = nil
		m.activeWatchTarget = model.WatchTarget{}
		m.liveWatchUpdating = false
		return nil
	}
	return waitForWatchUpdateCmd(seq, watchCtx, ch)
}

// cancelWatchStreamOnly stops the active gNMI Subscribe goroutine while preserving the last
// rendered live card for smooth stale-while-revalidate transitions.
func (m *Model) cancelWatchStreamOnly() {
	if m.watchCancel != nil {
		m.watchCancel()
		m.watchCancel = nil
	}
	m.watchSeq++
	m.activeWatchTarget = model.WatchTarget{}
	m.liveWatchErr = nil
	m.liveWatchSynced = false
}

// stopWatch immediately cancels any active gNMI Subscribe stream and clears cached live state.
func (m *Model) stopWatch() {
	m.cancelWatchStreamOnly()
	m.liveInterface = nil
	m.liveBGP = nil
	m.liveNI = nil
	m.liveOSPF = nil
	m.liveISIS = nil
	m.liveVXLAN = nil
	m.liveWatchUpdating = false
}

// hasLiveCard reports whether any realtime telemetry card currently has data to render.
func (m *Model) hasLiveCard() bool {
	return m.liveInterface != nil ||
		m.liveBGP != nil ||
		m.liveOSPF != nil ||
		m.liveISIS != nil ||
		m.liveVXLAN != nil ||
		m.liveNI != nil
}

// buildActiveLiveCardRows returns the rows for whichever realtime telemetry card is active.
func (m *Model) buildActiveLiveCardRows(w int) []hudRenderedRow {
	switch {
	case m.liveInterface != nil:
		return m.buildLiveInterfaceCardRows(w)
	case m.liveBGP != nil:
		return m.buildLiveBGPCardRows(w)
	case m.liveOSPF != nil:
		return m.buildLiveOSPFCardRows(w)
	case m.liveISIS != nil:
		return m.buildLiveISISCardRows(w)
	case m.liveVXLAN != nil:
		return m.buildLiveVXLANCardRows(w)
	case m.liveNI != nil:
		return m.buildLiveNetworkInstanceCardRows(w)
	default:
		return nil
	}
}

// buildActiveLiveCardBodyRows returns the live telemetry card rows WITHOUT its internal
// header row (since the fixed bottom Live Dock renders the unified collapsible header bar).
func (m *Model) buildActiveLiveCardBodyRows(w int) []hudRenderedRow {
	rows := m.buildActiveLiveCardRows(w)
	if len(rows) > 1 {
		return rows[1:]
	}
	return rows
}

// liveDockTitle returns the concise card title for the bottom Live Telemetry dock header.
func (m *Model) liveDockTitle() string {
	switch {
	case m.liveInterface != nil:
		return fmt.Sprintf("LIVE INTERFACE (%s)", emptyFallback(m.liveInterface.Name, m.activeWatchTarget.InterfaceName))
	case m.liveBGP != nil:
		return fmt.Sprintf("LIVE BGP (%s)", emptyFallback(m.liveBGP.NetworkInstance, m.activeWatchTarget.NetworkInstance))
	case m.liveOSPF != nil:
		ni := emptyFallback(m.liveOSPF.NetworkInstance, m.activeWatchTarget.NetworkInstance)
		if m.liveOSPF.InstanceFilter != "" {
			return fmt.Sprintf("LIVE OSPF (%s/%s)", ni, m.liveOSPF.InstanceFilter)
		}
		return fmt.Sprintf("LIVE OSPF (%s)", ni)
	case m.liveISIS != nil:
		ni := emptyFallback(m.liveISIS.NetworkInstance, m.activeWatchTarget.NetworkInstance)
		if m.liveISIS.InstanceFilter != "" {
			return fmt.Sprintf("LIVE IS-IS (%s/%s)", ni, m.liveISIS.InstanceFilter)
		}
		return fmt.Sprintf("LIVE IS-IS (%s)", ni)
	case m.liveVXLAN != nil:
		ti := emptyFallback(m.liveVXLAN.TunnelInterface, m.activeWatchTarget.TunnelInterface)
		if m.liveVXLAN.IndexFilter != "" {
			return fmt.Sprintf("LIVE VXLAN (%s.%s)", ti, m.liveVXLAN.IndexFilter)
		}
		return fmt.Sprintf("LIVE VXLAN (%s)", ti)
	case m.liveNI != nil:
		return fmt.Sprintf("LIVE VRF (%s)", emptyFallback(m.liveNI.Name, m.activeWatchTarget.NetworkInstance))
	default:
		return "LIVE TELEMETRY"
	}
}

// liveDockCollapsedSummary returns a crisp 1-line status summary for the collapsed bottom dock bar.
func (m *Model) liveDockCollapsedSummary() string {
	switch {
	case m.liveInterface != nil:
		st := m.liveInterface
		oper := emptyFallback(st.OperState, "-")
		parts := []string{fmt.Sprintf("LIVE IF (%s)", emptyFallback(st.Name, m.activeWatchTarget.InterfaceName)), oper}
		if st.Speed != "" {
			parts = append(parts, st.Speed)
		}
		parts = append(parts, fmt.Sprintf("err:%d/%d", st.InErrors, st.OutErrors))
		return strings.Join(parts, " • ")

	case m.liveBGP != nil:
		st := m.liveBGP
		est := 0
		for _, nb := range st.Neighbors {
			if strings.EqualFold(nb.SessionState, "established") {
				est++
			}
		}
		return fmt.Sprintf("LIVE BGP (%s) • %d/%d est", emptyFallback(st.NetworkInstance, m.activeWatchTarget.NetworkInstance), est, len(st.Neighbors))

	case m.liveOSPF != nil:
		st := m.liveOSPF
		full, total := 0, 0
		for _, inst := range st.Instances {
			for _, nb := range inst.Neighbors {
				total++
				if strings.EqualFold(nb.AdjacencyState, "full") {
					full++
				}
			}
		}
		return fmt.Sprintf("LIVE OSPF (%s) • %d inst • %d/%d full", emptyFallback(st.NetworkInstance, m.activeWatchTarget.NetworkInstance), len(st.Instances), full, total)

	case m.liveISIS != nil:
		st := m.liveISIS
		up, total := 0, 0
		for _, inst := range st.Instances {
			for _, adj := range inst.Adjacencies {
				total++
				if strings.EqualFold(adj.State, "up") {
					up++
				}
			}
		}
		return fmt.Sprintf("LIVE IS-IS (%s) • %d inst • %d/%d up", emptyFallback(st.NetworkInstance, m.activeWatchTarget.NetworkInstance), len(st.Instances), up, total)

	case m.liveVXLAN != nil:
		st := m.liveVXLAN
		up := 0
		for _, vi := range st.Interfaces {
			if strings.EqualFold(vi.OperState, "up") {
				up++
			}
		}
		return fmt.Sprintf("LIVE VXLAN (%s) • %d/%d up", emptyFallback(st.TunnelInterface, m.activeWatchTarget.TunnelInterface), up, len(st.Interfaces))

	case m.liveNI != nil:
		st := m.liveNI
		parts := []string{fmt.Sprintf("LIVE VRF (%s)", emptyFallback(st.Name, m.activeWatchTarget.NetworkInstance)), emptyFallback(st.OperState, "-")}
		if len(st.Protocols) > 0 {
			parts = append(parts, strings.Join(st.Protocols, ","))
		}
		return strings.Join(parts, " • ")

	default:
		return "LIVE TELEMETRY (collapsed)"
	}
}

func (m *Model) liveCardBadge() (string, lipgloss.Style) {
	if m.liveWatchUpdating {
		return "↻ SYNC", m.styles.badgeWarn
	}
	return "● LIVE", m.styles.liveBadge
}

// handleWatchUpdateMsg applies an incoming realtime watch snapshot and chains the next wait Cmd.
func (m *Model) handleWatchUpdateMsg(msg watchUpdateMsg) (tea.Model, tea.Cmd) {
	if msg.seq != m.watchSeq {
		return m, nil
	}
	if msg.closed {
		return m, nil
	}
	if msg.update.Err != nil {
		m.liveWatchErr = msg.update.Err
		m.liveWatchUpdating = false
	} else {
		m.liveWatchErr = nil
		if msg.update.Synced {
			m.liveWatchSynced = true
			m.liveWatchUpdating = false
		}
		clearOthers := func() {
			m.liveInterface = nil
			m.liveBGP = nil
			m.liveNI = nil
			m.liveOSPF = nil
			m.liveISIS = nil
			m.liveVXLAN = nil
			m.liveWatchUpdating = false
		}
		if msg.update.Interface != nil {
			cp := *msg.update.Interface
			if len(msg.update.Interface.LLDPNeighbors) > 0 {
				cp.LLDPNeighbors = append([]model.LLDPNeighbor(nil), msg.update.Interface.LLDPNeighbors...)
			}
			clearOthers()
			m.liveInterface = &cp
		}
		if msg.update.BGP != nil {
			cp := *msg.update.BGP
			if len(msg.update.BGP.Neighbors) > 0 {
				cp.Neighbors = append([]model.LiveBGPNeighbor(nil), msg.update.BGP.Neighbors...)
			}
			clearOthers()
			m.liveBGP = &cp
		}
		if msg.update.NetworkInstance != nil {
			cp := *msg.update.NetworkInstance
			if len(msg.update.NetworkInstance.Interfaces) > 0 {
				cp.Interfaces = append([]model.LiveNIInterface(nil), msg.update.NetworkInstance.Interfaces...)
			}
			if len(msg.update.NetworkInstance.Protocols) > 0 {
				cp.Protocols = append([]string(nil), msg.update.NetworkInstance.Protocols...)
			}
			clearOthers()
			m.liveNI = &cp
		}
		if msg.update.OSPF != nil {
			cp := *msg.update.OSPF
			if len(msg.update.OSPF.Instances) > 0 {
				cp.Instances = make([]model.LiveOSPFInstance, len(msg.update.OSPF.Instances))
				for i, inst := range msg.update.OSPF.Instances {
					inst.Neighbors = append([]model.LiveOSPFNeighbor(nil), inst.Neighbors...)
					cp.Instances[i] = inst
				}
			}
			clearOthers()
			m.liveOSPF = &cp
		}
		if msg.update.ISIS != nil {
			cp := *msg.update.ISIS
			if len(msg.update.ISIS.Instances) > 0 {
				cp.Instances = make([]model.LiveISISInstance, len(msg.update.ISIS.Instances))
				for i, inst := range msg.update.ISIS.Instances {
					inst.NETs = append([]string(nil), inst.NETs...)
					inst.Adjacencies = append([]model.LiveISISAdjacency(nil), inst.Adjacencies...)
					cp.Instances[i] = inst
				}
			}
			clearOthers()
			m.liveISIS = &cp
		}
		if msg.update.VXLAN != nil {
			cp := *msg.update.VXLAN
			if len(msg.update.VXLAN.Interfaces) > 0 {
				cp.Interfaces = append([]model.LiveVXLANInterface(nil), msg.update.VXLAN.Interfaces...)
			}
			clearOthers()
			m.liveVXLAN = &cp
		}
	}
	return m, waitForWatchUpdateCmd(msg.seq, msg.ctx, msg.ch)
}

// buildLiveInterfaceCardRows renders the realtime LIVE INTERFACE telemetry card at the top
// of Context Overview (oper/admin state, speed, MTU, description, Rx/Tx bps, errors/discards, LLDP).
func (m *Model) buildLiveInterfaceCardRows(w int) []hudRenderedRow {
	st := m.liveInterface
	if st == nil {
		return nil
	}
	var rows []hudRenderedRow
	add := func(text string) {
		rows = append(rows, hudRenderedRow{text: text})
	}

	// Header row: LIVE INTERFACE (<name>) + right-aligned ● LIVE / ↻ SYNC badge.
	badgePlain, badgeStyle := m.liveCardBadge()
	titlePlain := fmt.Sprintf("LIVE INTERFACE (%s)", emptyFallback(st.Name, m.activeWatchTarget.InterfaceName))
	titleAvail := max(8, w-len(badgePlain)-1)
	left := m.styles.sectionTitle.Render(truncatePlain(titlePlain, titleAvail))
	right := badgeStyle.Render(badgePlain)
	gap := w - lipgloss.Width(left) - lipgloss.Width(right)
	if gap < 1 {
		gap = 1
	}
	add(left + strings.Repeat(" ", gap) + right)

	// Oper & Admin state badges.
	operLow := strings.ToLower(strings.TrimSpace(st.OperState))
	operBadge := m.styles.statusDown.Render("✕ " + emptyFallback(st.OperState, "down"))
	if operLow == "up" {
		operBadge = m.styles.statusUp.Render("● up")
	}

	adminLow := strings.ToLower(strings.TrimSpace(st.AdminState))
	adminBadge := m.styles.statusDown.Render("✕ " + emptyFallback(st.AdminState, "disable"))
	if adminLow == "enable" || adminLow == "up" {
		adminBadge = m.styles.statusUp.Render("● " + emptyFallback(st.AdminState, "enable"))
	}
	add(m.styles.keyLabel.Render("Oper: ") + operBadge + "  " + m.styles.keyLabel.Render("Admin: ") + adminBadge)

	// Speed & MTU row.
	var hwParts []string
	if strings.TrimSpace(st.Speed) != "" {
		hwParts = append(hwParts, m.styles.keyLabel.Render("Speed: ")+m.styles.valueText.Render(st.Speed))
	}
	if st.MTU > 0 {
		hwParts = append(hwParts, m.styles.keyLabel.Render("MTU: ")+m.styles.valueText.Render(fmt.Sprintf("%d", st.MTU)))
	}
	if len(hwParts) > 0 {
		add(strings.Join(hwParts, "  "))
	}

	// Description (if set).
	if desc := strings.TrimSpace(st.Description); desc != "" {
		for idx, wl := range wrapText(desc, max(8, w-6)) {
			lbl := "Desc: "
			if idx > 0 {
				lbl = "      "
			}
			add(m.styles.keyLabel.Render(lbl) + m.styles.body.Render(wl))
		}
	}

	// Live throughput (Rx / Tx bps).
	rxStr := formatBps(st.InBps)
	txStr := formatBps(st.OutBps)
	add(
		m.styles.keyLabel.Render("Rx: ") + m.styles.codeText.Render(rxStr) +
			"  " +
			m.styles.keyLabel.Render("Tx: ") + m.styles.codeText.Render(txStr),
	)

	// Error & discard counters (highlighted red/amber if > 0).
	errVal := fmt.Sprintf("%d/%d", st.InErrors, st.OutErrors)
	discVal := fmt.Sprintf("%d/%d", st.InDiscards, st.OutDiscards)
	errStyle := m.styles.muted
	if st.InErrors+st.OutErrors > 0 {
		errStyle = m.styles.badgeReject
	}
	discStyle := m.styles.muted
	if st.InDiscards+st.OutDiscards > 0 {
		discStyle = m.styles.badgeWarn
	}
	add(
		m.styles.keyLabel.Render("Err: ") + errStyle.Render(errVal) +
			"  " +
			m.styles.keyLabel.Render("Disc: ") + discStyle.Render(discVal),
	)

	// LLDP Neighbors.
	if len(st.LLDPNeighbors) == 0 {
		add(m.styles.keyLabel.Render("LLDP: ") + m.styles.muted.Render("none"))
	} else {
		add(m.styles.keyLabel.Render("LLDP Neighbors:"))
		for _, nb := range st.LLDPNeighbors {
			sys := emptyFallback(nb.SystemName, "unknown")
			port := emptyFallback(nb.PortID, "-")
			entry := fmt.Sprintf("%s : %s", sys, port)
			if strings.TrimSpace(nb.MgmtAddress) != "" {
				entry += " (" + strings.TrimSpace(nb.MgmtAddress) + ")"
			}
			add(m.styles.muted.Render("  • ") + m.styles.valueText.Render(truncatePlain(entry, max(6, w-4))))
		}
	}

	return rows
}

// buildLiveBGPCardRows renders the realtime LIVE BGP summary & color-coded neighbor table
// at the top of Context Overview.
func (m *Model) buildLiveBGPCardRows(w int) []hudRenderedRow {
	bgp := m.liveBGP
	if bgp == nil {
		return nil
	}
	var rows []hudRenderedRow
	add := func(text string) {
		rows = append(rows, hudRenderedRow{text: text})
	}

	// Header row: LIVE BGP (<ni>) + right-aligned ● LIVE / ↻ SYNC badge.
	badgePlain, badgeStyle := m.liveCardBadge()
	niName := emptyFallback(bgp.NetworkInstance, m.activeWatchTarget.NetworkInstance)
	titlePlain := fmt.Sprintf("LIVE BGP (%s)", niName)
	titleAvail := max(8, w-len(badgePlain)-1)
	left := m.styles.sectionTitle.Render(truncatePlain(titlePlain, titleAvail))
	right := badgeStyle.Render(badgePlain)
	gap := w - lipgloss.Width(left) - lipgloss.Width(right)
	if gap < 1 {
		gap = 1
	}
	add(left + strings.Repeat(" ", gap) + right)

	// Global AS & Router-ID line.
	asStr := "-"
	if bgp.AutonomousSystem > 0 {
		asStr = fmt.Sprintf("%d", bgp.AutonomousSystem)
	}
	ridStr := emptyFallback(bgp.RouterID, "-")
	summary := fmt.Sprintf("AS %s • Router-ID %s", asStr, ridStr)
	add(m.styles.valueText.Render(truncatePlain(summary, w)))

	if len(bgp.Neighbors) == 0 {
		add(m.styles.muted.Render("No BGP neighbors configured."))
		return rows
	}

	// Compact color-coded neighbor table.
	for _, nb := range bgp.Neighbors {
		dot, stateStyle := m.bgpStateDotAndStyle(nb.SessionState)
		stateLabel := emptyFallback(strings.ToLower(strings.TrimSpace(nb.SessionState)), "idle")
		asLabel := fmt.Sprintf("AS%d", nb.PeerAS)
		if nb.PeerAS == 0 {
			asLabel = "AS-"
		}
		routesLabel := fmt.Sprintf("%d/%d", nb.ReceivedRoutes, nb.SentRoutes)

		// Single-line layout if everything fits cleanly; otherwise crisp 2-line layout so
		// IPv6 peer addresses, full state names, and rx/tx counts are never lost.
		singleLineLen := 2 + len(nb.PeerAddress) + 1 + len(asLabel) + 1 + len(stateLabel) + 1 + len(routesLabel)
		if singleLineLen <= w {
			peerW := len(nb.PeerAddress)
			extra := w - singleLineLen
			// Distribute up to 4 spaces of breathing room after peer address for visual alignment.
			padPeer := min(extra, max(0, 15-peerW))
			line := stateStyle.Render(dot) + " " +
				m.styles.valueText.Render(padPlainRight(nb.PeerAddress, peerW+padPeer)) + " " +
				m.styles.muted.Render(asLabel) + " " +
				stateStyle.Render(stateLabel) + " " +
				m.styles.codeText.Render(routesLabel)
			add(line)
		} else {
			// Line 1: status dot + peer address + AS
			peerAvail := max(8, w-2-1-len(asLabel))
			add(stateStyle.Render(dot) + " " +
				m.styles.valueText.Render(padPlainRight(nb.PeerAddress, peerAvail)) + " " +
				m.styles.muted.Render(asLabel))
			// Line 2: indented state + rx/tx routes
			add("  " + stateStyle.Render(stateLabel) + "  " +
				m.styles.keyLabel.Render("rx/tx: ") + m.styles.codeText.Render(routesLabel))
		}
	}

	return rows
}

// buildLiveNetworkInstanceCardRows renders the realtime LIVE VRF summary card at the top
// of Context Overview when parked inside /network-instance <name>.
func (m *Model) buildLiveNetworkInstanceCardRows(w int) []hudRenderedRow {
	ni := m.liveNI
	if ni == nil {
		return nil
	}
	var rows []hudRenderedRow
	add := func(text string) {
		rows = append(rows, hudRenderedRow{text: text})
	}

	badgePlain, badgeStyle := m.liveCardBadge()
	niName := emptyFallback(ni.Name, m.activeWatchTarget.NetworkInstance)
	titlePlain := fmt.Sprintf("LIVE VRF (%s)", niName)
	titleAvail := max(8, w-len(badgePlain)-1)
	left := m.styles.sectionTitle.Render(truncatePlain(titlePlain, titleAvail))
	right := badgeStyle.Render(badgePlain)
	gap := w - lipgloss.Width(left) - lipgloss.Width(right)
	if gap < 1 {
		gap = 1
	}
	add(left + strings.Repeat(" ", gap) + right)

	// Type + Oper/Admin state row.
	operLow := strings.ToLower(strings.TrimSpace(ni.OperState))
	operBadge := m.styles.statusDown.Render("✕ " + emptyFallback(ni.OperState, "down"))
	if operLow == "up" {
		operBadge = m.styles.statusUp.Render("● up")
	}
	var topParts []string
	if strings.TrimSpace(ni.Type) != "" {
		topParts = append(topParts, m.styles.keyLabel.Render("Type: ")+m.styles.badgeState.Render(ni.Type))
	}
	topParts = append(topParts, m.styles.keyLabel.Render("Oper: ")+operBadge)
	add(strings.Join(topParts, "  "))

	// Router-ID & active protocols.
	var metaParts []string
	if strings.TrimSpace(ni.RouterID) != "" {
		metaParts = append(metaParts, m.styles.keyLabel.Render("RID: ")+m.styles.valueText.Render(ni.RouterID))
	}
	if len(ni.Protocols) > 0 {
		metaParts = append(metaParts, m.styles.keyLabel.Render("Proto: ")+m.styles.codeText.Render(strings.Join(ni.Protocols, ",")))
	}
	if len(metaParts) > 0 {
		add(strings.Join(metaParts, "  "))
	}

	if desc := strings.TrimSpace(ni.Description); desc != "" {
		add(m.styles.keyLabel.Render("Desc: ") + m.styles.body.Render(truncatePlain(desc, max(8, w-6))))
	}

	// Bound subinterfaces summary.
	if len(ni.Interfaces) == 0 {
		add(m.styles.keyLabel.Render("Interfaces: ") + m.styles.muted.Render("none"))
	} else {
		add(m.styles.keyLabel.Render(fmt.Sprintf("Interfaces (%d):", len(ni.Interfaces))))
		maxShow := min(len(ni.Interfaces), 6)
		for i := 0; i < maxShow; i++ {
			ifc := ni.Interfaces[i]
			dot := "✕"
			dotStyle := m.styles.statusDown
			if strings.EqualFold(ifc.OperState, "up") {
				dot = "●"
				dotStyle = m.styles.statusUp
			} else if ifc.OperState == "" {
				dot = "•"
				dotStyle = m.styles.muted
			}
			line := "  " + dotStyle.Render(dot) + " " + m.styles.valueText.Render(ifc.Name)
			if ifc.IPv4 != "" {
				avail := w - 4 - len(ifc.Name) - 1
				if avail >= 6 {
					line += " " + m.styles.muted.Render(truncatePlain(ifc.IPv4, avail))
				}
			}
			add(line)
		}
		if len(ni.Interfaces) > maxShow {
			add(m.styles.muted.Render(fmt.Sprintf("  ... (+%d more)", len(ni.Interfaces)-maxShow)))
		}
	}

	return rows
}

func (m *Model) bgpStateDotAndStyle(sessionState string) (string, lipgloss.Style) {
	switch strings.ToLower(strings.TrimSpace(sessionState)) {
	case "established":
		return "●", m.styles.statusUp
	case "active", "connect", "opensent", "openconfirm":
		return "◯", m.styles.statusWarn
	default:
		return "✕", m.styles.statusDown
	}
}

func (m *Model) ospfStateDotAndStyle(adjState string) (string, lipgloss.Style) {
	switch strings.ToLower(strings.TrimSpace(adjState)) {
	case "full":
		return "●", m.styles.statusUp
	case "two-way", "2-way", "2way", "exstart", "exchange", "loading", "init", "attempt":
		return "◯", m.styles.statusWarn
	default:
		return "✕", m.styles.statusDown
	}
}

func (m *Model) isisStateDotAndStyle(adjState string) (string, lipgloss.Style) {
	switch strings.ToLower(strings.TrimSpace(adjState)) {
	case "up":
		return "●", m.styles.statusUp
	case "initializing", "init":
		return "◯", m.styles.statusWarn
	default:
		return "✕", m.styles.statusDown
	}
}

// buildLiveOSPFCardRows renders the realtime LIVE OSPF instances & color-coded neighbor card.
func (m *Model) buildLiveOSPFCardRows(w int) []hudRenderedRow {
	st := m.liveOSPF
	if st == nil {
		return nil
	}
	var rows []hudRenderedRow
	add := func(text string) { rows = append(rows, hudRenderedRow{text: text}) }

	badgePlain, badgeStyle := m.liveCardBadge()
	titlePlain := fmt.Sprintf("LIVE OSPF (%s)", emptyFallback(st.NetworkInstance, m.activeWatchTarget.NetworkInstance))
	if st.InstanceFilter != "" {
		titlePlain = fmt.Sprintf("LIVE OSPF (%s/%s)", emptyFallback(st.NetworkInstance, m.activeWatchTarget.NetworkInstance), st.InstanceFilter)
	}
	left := m.styles.sectionTitle.Render(truncatePlain(titlePlain, max(8, w-len(badgePlain)-1)))
	right := badgeStyle.Render(badgePlain)
	gap := max(1, w-lipgloss.Width(left)-lipgloss.Width(right))
	add(left + strings.Repeat(" ", gap) + right)

	if len(st.Instances) == 0 {
		add(m.styles.muted.Render("No OSPF instances configured."))
		return rows
	}

	for idx, inst := range st.Instances {
		if idx > 0 {
			add("")
		}
		ver := emptyFallback(inst.Version, "ospf")
		rid := emptyFallback(inst.RouterID, "-")
		admDot := m.styles.statusUp.Render("●")
		if strings.EqualFold(inst.AdminState, "disable") {
			admDot = m.styles.statusDown.Render("✕")
		}
		hdr := fmt.Sprintf("%s • %s • RID %s", inst.Name, ver, rid)
		add(admDot + " " + m.styles.valueText.Render(truncatePlain(hdr, max(8, w-2))))
		add(m.styles.muted.Render(fmt.Sprintf("  Areas: %d  Interfaces: %d  Neighbors: %d", inst.AreaCount, inst.InterfaceCount, len(inst.Neighbors))))

		for _, nb := range inst.Neighbors {
			dot, stStyle := m.ospfStateDotAndStyle(nb.AdjacencyState)
			stLbl := emptyFallback(strings.ToLower(nb.AdjacencyState), "down")
			info := nb.RouterID
			if nb.InterfaceName != "" {
				info += " " + nb.InterfaceName
			}
			if nb.AreaID != "" {
				info += " a:" + nb.AreaID
			}
			avail := max(8, w-4-len(stLbl)-1)
			add("  " + stStyle.Render(dot) + " " +
				m.styles.valueText.Render(padPlainRight(truncatePlain(info, avail), avail)) + " " +
				stStyle.Render(stLbl))
		}
	}
	return rows
}

// buildLiveISISCardRows renders the realtime LIVE IS-IS instances & color-coded adjacency card.
func (m *Model) buildLiveISISCardRows(w int) []hudRenderedRow {
	st := m.liveISIS
	if st == nil {
		return nil
	}
	var rows []hudRenderedRow
	add := func(text string) { rows = append(rows, hudRenderedRow{text: text}) }

	badgePlain, badgeStyle := m.liveCardBadge()
	titlePlain := fmt.Sprintf("LIVE IS-IS (%s)", emptyFallback(st.NetworkInstance, m.activeWatchTarget.NetworkInstance))
	if st.InstanceFilter != "" {
		titlePlain = fmt.Sprintf("LIVE IS-IS (%s/%s)", emptyFallback(st.NetworkInstance, m.activeWatchTarget.NetworkInstance), st.InstanceFilter)
	}
	left := m.styles.sectionTitle.Render(truncatePlain(titlePlain, max(8, w-len(badgePlain)-1)))
	right := badgeStyle.Render(badgePlain)
	gap := max(1, w-lipgloss.Width(left)-lipgloss.Width(right))
	add(left + strings.Repeat(" ", gap) + right)

	if len(st.Instances) == 0 {
		add(m.styles.muted.Render("No IS-IS instances configured."))
		return rows
	}

	for idx, inst := range st.Instances {
		if idx > 0 {
			add("")
		}
		lvl := emptyFallback(inst.LevelCapability, "L1/L2")
		admDot := m.styles.statusUp.Render("●")
		if strings.EqualFold(inst.AdminState, "disable") {
			admDot = m.styles.statusDown.Render("✕")
		}
		hdr := fmt.Sprintf("%s • %s • Ifs: %d • Adj: %d", inst.Name, lvl, inst.InterfaceCount, len(inst.Adjacencies))
		add(admDot + " " + m.styles.valueText.Render(truncatePlain(hdr, max(8, w-2))))
		if len(inst.NETs) > 0 {
			add("  " + m.styles.keyLabel.Render("NET: ") + m.styles.codeText.Render(truncatePlain(strings.Join(inst.NETs, ", "), max(8, w-7))))
		}

		for _, adj := range inst.Adjacencies {
			dot, stStyle := m.isisStateDotAndStyle(adj.State)
			stLbl := emptyFallback(strings.ToLower(adj.State), "down")
			peer := adj.SystemID
			if adj.Hostname != "" {
				peer = adj.Hostname
			}
			meta := peer
			if adj.InterfaceName != "" {
				meta += " " + adj.InterfaceName
			}
			if adj.Level != "" {
				meta += " " + adj.Level
			}
			avail := max(8, w-4-len(stLbl)-1)
			add("  " + stStyle.Render(dot) + " " +
				m.styles.valueText.Render(padPlainRight(truncatePlain(meta, avail), avail)) + " " +
				stStyle.Render(stLbl))
		}
	}
	return rows
}

// buildLiveVXLANCardRows renders the realtime LIVE VXLAN tunnel-interface card.
func (m *Model) buildLiveVXLANCardRows(w int) []hudRenderedRow {
	st := m.liveVXLAN
	if st == nil {
		return nil
	}
	var rows []hudRenderedRow
	add := func(text string) { rows = append(rows, hudRenderedRow{text: text}) }

	badgePlain, badgeStyle := m.liveCardBadge()
	titlePlain := fmt.Sprintf("LIVE VXLAN (%s)", emptyFallback(st.TunnelInterface, m.activeWatchTarget.TunnelInterface))
	if st.IndexFilter != "" {
		titlePlain = fmt.Sprintf("LIVE VXLAN (%s.%s)", emptyFallback(st.TunnelInterface, m.activeWatchTarget.TunnelInterface), st.IndexFilter)
	}
	left := m.styles.sectionTitle.Render(truncatePlain(titlePlain, max(8, w-len(badgePlain)-1)))
	right := badgeStyle.Render(badgePlain)
	gap := max(1, w-lipgloss.Width(left)-lipgloss.Width(right))
	add(left + strings.Repeat(" ", gap) + right)

	if len(st.Interfaces) == 0 {
		add(m.styles.muted.Render("No vxlan-interfaces configured."))
		return rows
	}

	maxShow := min(len(st.Interfaces), 8)
	for i := 0; i < maxShow; i++ {
		vi := st.Interfaces[i]
		dot := "✕"
		dotStyle := m.styles.statusDown
		if strings.EqualFold(vi.OperState, "up") {
			dot = "●"
			dotStyle = m.styles.statusUp
		}
		badge := "[FREE]"
		badgeStyle := m.styles.badgeFree
		if vi.NetworkInstance != "" {
			badge = "[" + truncatePlain(vi.NetworkInstance, 12) + "]"
			badgeStyle = m.styles.badgeBound
		}
		vniPart := fmt.Sprintf("VNI %-7d", vi.IngressVNI)
		typePart := emptyFallback(vi.Type, "-")
		leftText := fmt.Sprintf("%s %s %s", vi.Name, strings.TrimSpace(vniPart), typePart)
		avail := max(8, w-2-len(badge)-1)
		add(dotStyle.Render(dot) + " " +
			m.styles.valueText.Render(padPlainRight(truncatePlain(leftText, avail), avail)) + " " +
			badgeStyle.Render(badge))
		if vi.SourceIP != "" || vi.OperDownReason != "" {
			var sub []string
			if vi.SourceIP != "" {
				sub = append(sub, "src="+vi.SourceIP)
			}
			if vi.OperDownReason != "" {
				sub = append(sub, "down="+vi.OperDownReason)
			}
			add("  " + m.styles.muted.Render(truncatePlain(strings.Join(sub, " • "), max(6, w-2))))
		}
	}
	if len(st.Interfaces) > maxShow {
		add(m.styles.muted.Render(fmt.Sprintf("  ... (+%d more vxlan-interfaces)", len(st.Interfaces)-maxShow)))
	}
	return rows
}

// formatBps formats a bit-per-second rate cleanly (e.g. "0 bps", "840 kbps", "1.2 Mbps", "10.4 Gbps").
func formatBps(bps float64) string {
	if bps <= 0 {
		return "0 bps"
	}
	switch {
	case bps < 1e3:
		return fmt.Sprintf("%.0f bps", bps)
	case bps < 1e6:
		v := bps / 1e3
		if v >= 100 {
			return fmt.Sprintf("%.0f kbps", v)
		}
		return fmt.Sprintf("%.1f kbps", v)
	case bps < 1e9:
		v := bps / 1e6
		if v >= 100 {
			return fmt.Sprintf("%.0f Mbps", v)
		}
		return fmt.Sprintf("%.1f Mbps", v)
	default:
		v := bps / 1e9
		if v >= 100 {
			return fmt.Sprintf("%.0f Gbps", v)
		}
		return fmt.Sprintf("%.1f Gbps", v)
	}
}
