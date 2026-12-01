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

	case norm == "/network-instance/protocols/bgp" || strings.HasPrefix(norm, "/network-instance/protocols/bgp/"):
		ni := strings.TrimSpace(keyValues["network-instance"])
		if ni != "" && ni != "*" {
			return model.WatchTarget{
				Kind:            model.WatchBGP,
				NetworkInstance: ni,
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
func (m *Model) syncWatchTarget() tea.Cmd {
	desired := m.resolved.WatchTarget
	if !m.hudOpen || !m.layout.ShowHUD || !m.dataConnected() || desired.Kind == "" {
		m.stopWatch()
		return nil
	}
	if desired == m.activeWatchTarget && m.watchCancel != nil {
		return nil
	}

	m.stopWatch()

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
		return nil
	}
	if ch == nil {
		cancel()
		m.watchCancel = nil
		m.activeWatchTarget = model.WatchTarget{}
		return nil
	}
	return waitForWatchUpdateCmd(seq, watchCtx, ch)
}

// stopWatch immediately cancels any active gNMI Subscribe stream and clears cached live state.
func (m *Model) stopWatch() {
	if m.watchCancel != nil {
		m.watchCancel()
		m.watchCancel = nil
	}
	m.watchSeq++
	m.activeWatchTarget = model.WatchTarget{}
	m.liveInterface = nil
	m.liveBGP = nil
	m.liveNI = nil
	m.liveWatchErr = nil
	m.liveWatchSynced = false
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
	} else {
		m.liveWatchErr = nil
		if msg.update.Synced {
			m.liveWatchSynced = true
		}
		if msg.update.Interface != nil {
			cp := *msg.update.Interface
			if len(msg.update.Interface.LLDPNeighbors) > 0 {
				cp.LLDPNeighbors = append([]model.LLDPNeighbor(nil), msg.update.Interface.LLDPNeighbors...)
			}
			m.liveInterface = &cp
			m.liveBGP = nil
			m.liveNI = nil
		}
		if msg.update.BGP != nil {
			cp := *msg.update.BGP
			if len(msg.update.BGP.Neighbors) > 0 {
				cp.Neighbors = append([]model.LiveBGPNeighbor(nil), msg.update.BGP.Neighbors...)
			}
			m.liveBGP = &cp
			m.liveInterface = nil
			m.liveNI = nil
		}
		if msg.update.NetworkInstance != nil {
			cp := *msg.update.NetworkInstance
			if len(msg.update.NetworkInstance.Interfaces) > 0 {
				cp.Interfaces = append([]model.LiveNIInterface(nil), msg.update.NetworkInstance.Interfaces...)
			}
			if len(msg.update.NetworkInstance.Protocols) > 0 {
				cp.Protocols = append([]string(nil), msg.update.NetworkInstance.Protocols...)
			}
			m.liveNI = &cp
			m.liveInterface = nil
			m.liveBGP = nil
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

	// Header row: LIVE INTERFACE (<name>) + right-aligned emerald ● LIVE badge.
	badgePlain := "● LIVE"
	titlePlain := fmt.Sprintf("LIVE INTERFACE (%s)", emptyFallback(st.Name, m.activeWatchTarget.InterfaceName))
	titleAvail := max(8, w-len(badgePlain)-1)
	left := m.styles.sectionTitle.Render(truncatePlain(titlePlain, titleAvail))
	right := m.styles.liveBadge.Render(badgePlain)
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

	// Header row: LIVE BGP (<ni>) + right-aligned emerald ● LIVE badge.
	badgePlain := "● LIVE"
	niName := emptyFallback(bgp.NetworkInstance, m.activeWatchTarget.NetworkInstance)
	titlePlain := fmt.Sprintf("LIVE BGP (%s)", niName)
	titleAvail := max(8, w-len(badgePlain)-1)
	left := m.styles.sectionTitle.Render(truncatePlain(titlePlain, titleAvail))
	right := m.styles.liveBadge.Render(badgePlain)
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

	badgePlain := "● LIVE"
	niName := emptyFallback(ni.Name, m.activeWatchTarget.NetworkInstance)
	titlePlain := fmt.Sprintf("LIVE VRF (%s)", niName)
	titleAvail := max(8, w-len(badgePlain)-1)
	left := m.styles.sectionTitle.Render(truncatePlain(titlePlain, titleAvail))
	right := m.styles.liveBadge.Render(badgePlain)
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
