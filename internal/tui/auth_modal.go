package tui

import (
	"context"
	"strings"
	"time"
	"unicode/utf8"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"

	"srl-hud/internal/model"
)

type authField int

const (
	authFieldUsername authField = iota
	authFieldPassword
)

type authModalState struct {
	open        bool
	activeField authField
	username    string
	password    string
	connecting  bool
	errMsg      string
	seq         uint64
}

type authResultMsg struct {
	seq      uint64
	provider model.DataProvider
	username string
	err      error
}

type deviceCapsLoadedMsg struct {
	caps *model.DeviceCapabilities
}

func fetchDeviceCapabilitiesCmd(data model.DataProvider, idx model.SchemaIndex) tea.Cmd {
	capProvider, ok := data.(model.DeviceCapabilitiesProvider)
	if !ok || data == nil {
		return nil
	}
	if _, ok := idx.(model.CapabilityFilterable); !ok {
		return nil
	}
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		caps, err := capProvider.GetDeviceCapabilities(ctx)
		if err != nil || caps == nil {
			return deviceCapsLoadedMsg{}
		}
		return deviceCapsLoadedMsg{caps: caps}
	}
}

// openAuthModal opens the interactive F4 gNMI login modal, pre-filling only the username
// (never any password) and focusing the password field when a username is already present.
func (m *Model) openAuthModal() {
	if m.authModal.open {
		return
	}
	prefillUser := strings.TrimSpace(m.authModal.username)
	if prefillUser == "" {
		prefillUser = strings.TrimSpace(m.cfg.DefaultUsername)
	}
	if prefillUser == "" {
		if u := strings.TrimSpace(m.cliCtx.Username); u != "" && u != "root" {
			prefillUser = u
		}
	}

	active := authFieldUsername
	if prefillUser != "" {
		active = authFieldPassword
	}

	m.authModal = authModalState{
		open:        true,
		activeField: active,
		username:    prefillUser,
		password:    "", // NEVER pre-fill any password.
		connecting:  false,
		errMsg:      "",
		seq:         m.authModal.seq + 1,
	}
}

// closeAuthModal closes the login modal, clears in-memory password state, and returns focus to CLI.
func (m *Model) closeAuthModal() {
	m.authModal.open = false
	m.authModal.password = ""
	m.authModal.connecting = false
	m.authModal.errMsg = ""
	m.authModal.seq++
	m.focus = FocusCLI
}

// handleAuthModalKeyMsg processes all keyboard input while the F4 gNMI login modal is open,
// ensuring zero keystrokes ever leak into the child sr_cli PTY.
func (m *Model) handleAuthModalKeyMsg(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch msg.Type {
	case tea.KeyEsc, tea.KeyF6:
		m.closeAuthModal()
		return m, nil
	}

	// While a login attempt is in flight, ignore edits/submits (Esc above still cancels cleanly).
	if m.authModal.connecting {
		return m, nil
	}

	switch msg.Type {
	case tea.KeyTab, tea.KeyShiftTab, tea.KeyUp, tea.KeyDown:
		if m.authModal.activeField == authFieldUsername {
			m.authModal.activeField = authFieldPassword
		} else {
			m.authModal.activeField = authFieldUsername
		}
		return m, nil

	case tea.KeyBackspace, tea.KeyCtrlH:
		m.authModal.errMsg = ""
		if m.authModal.activeField == authFieldUsername {
			m.authModal.username = trimLastRune(m.authModal.username)
		} else {
			m.authModal.password = trimLastRune(m.authModal.password)
		}
		return m, nil

	case tea.KeyCtrlU:
		m.authModal.errMsg = ""
		if m.authModal.activeField == authFieldUsername {
			m.authModal.username = ""
		} else {
			m.authModal.password = ""
		}
		return m, nil

	case tea.KeyEnter:
		if m.authModal.activeField == authFieldUsername && m.authModal.password == "" {
			m.authModal.activeField = authFieldPassword
			return m, nil
		}
		user := strings.TrimSpace(m.authModal.username)
		if user == "" {
			m.authModal.errMsg = "username is required"
			m.authModal.activeField = authFieldUsername
			return m, nil
		}
		if m.cfg.ConnectFunc == nil {
			m.authModal.errMsg = "interactive gNMI login is not configured"
			return m, nil
		}
		m.authModal.connecting = true
		m.authModal.errMsg = ""
		m.authModal.seq++
		seq := m.authModal.seq
		pass := m.authModal.password
		connectFn := m.cfg.ConnectFunc
		return m, func() tea.Msg {
			prov, err := connectFn(user, pass)
			return authResultMsg{
				seq:      seq,
				provider: prov,
				username: user,
				err:      err,
			}
		}

	case tea.KeySpace:
		if !msg.Alt {
			m.authModal.errMsg = ""
			if m.authModal.activeField == authFieldUsername {
				m.authModal.username += " "
			} else {
				m.authModal.password += " "
			}
		}
		return m, nil

	case tea.KeyRunes:
		if !msg.Alt && len(msg.Runes) > 0 {
			m.authModal.errMsg = ""
			txt := string(msg.Runes)
			if m.authModal.activeField == authFieldUsername {
				m.authModal.username += txt
			} else {
				m.authModal.password += txt
			}
		}
		return m, nil
	}

	return m, nil
}

// handleAuthResultMsg applies the outcome of an async ConnectFunc call from the F4 login modal.
func (m *Model) handleAuthResultMsg(msg authResultMsg) (tea.Model, tea.Cmd) {
	if !m.authModal.open || msg.seq != m.authModal.seq {
		// Stale or canceled login attempt: avoid leaking the newly opened connection.
		if msg.provider != nil {
			_ = msg.provider.Close()
		}
		return m, nil
	}

	m.authModal.connecting = false
	if msg.err != nil {
		m.authModal.errMsg = msg.err.Error()
		m.authModal.activeField = authFieldPassword
		return m, nil
	}
	if msg.provider == nil {
		m.authModal.errMsg = "gNMI login returned nil provider"
		return m, nil
	}

	// Auth succeeded: stop active watch, close old DataProvider cleanly, swap provider, reset caches.
	m.stopWatch()
	if m.cfg.Data != nil && m.cfg.Data != msg.provider {
		_ = m.cfg.Data.Close()
	}
	m.cfg.Data = msg.provider
	m.cfg.DefaultUsername = msg.username

	// Wipe password from memory and close modal cleanly.
	m.authModal.open = false
	m.authModal.password = ""
	m.authModal.errMsg = ""
	m.focus = FocusCLI

	// Reset all datastore caches so fresh live queries and Subscribe streams fire immediately.
	m.interfaces = nil
	m.ifacesFetchedAt = time.Time{}
	m.ifacesLoading = false
	m.ifacesErr = nil
	m.policies = nil
	m.policiesFetchedAt = time.Time{}
	m.policiesLoading = false
	m.policiesErr = nil
	m.prefixSets = make(map[string]*model.PrefixSetInfo)
	m.prefixSetsLoading = make(map[string]bool)
	m.genericTarget = ""
	m.genericCacheKey = ""
	m.genericItems = nil
	m.genericFetchedAt = time.Time{}
	m.genericLoading = false
	m.genericErr = nil
	m.configuredChildrenPath = ""
	m.configuredChildren = nil
	m.configuredChildrenLoaded = false
	m.configuredChildrenLoading = false
	m.configuredChildrenFetchedAt = time.Time{}

	var cmds []tea.Cmd
	if cmd := fetchDeviceCapabilitiesCmd(m.cfg.Data, m.cfg.Schema); cmd != nil {
		cmds = append(cmds, cmd)
	}
	if cmd := m.EvaluateContextNow(); cmd != nil {
		cmds = append(cmds, cmd)
	}
	// Refresh active X-Ray state if X-Ray is currently open.
	if m.activeTab == HUDTabXRay && m.xrayTarget != nil && m.dataConnected() {
		m.xrayFetchSeq++
		seq := m.xrayFetchSeq
		if m.xrayTarget.ReconstructedPath != "" && m.xrayTarget.ReconstructedPath != "/" {
			m.xrayStateLoading = true
			cmds = append(cmds, fetchStateValueCmd(m.cfg.Data, seq, m.xrayTarget.ReconstructedPath))
		}
		if m.xrayObjectPath != "" {
			m.xrayObjectLoading = true
			cmds = append(cmds, fetchObjectPreviewCmd(m.cfg.Data, seq, m.xrayObjectPath))
		}
	}
	return m, tea.Batch(cmds...)
}

// renderAuthModalOverlay composites a crisp centered gNMI Login Modal over the body lines
// while preserving exact visual width `totalW` on every row.
func (m *Model) renderAuthModalOverlay(baseLines []string, totalW, bodyH int) []string {
	if totalW < 24 || bodyH < 7 || len(baseLines) == 0 {
		return baseLines
	}

	boxW := min(54, max(32, totalW-6))
	if boxW > totalW {
		boxW = totalW
	}
	innerW := max(12, boxW-4) // border + 1 space padding on each side

	var content []string
	// Title line
	title := padPlainRight(" gNMI Login (F6)", innerW)
	content = append(content, m.styles.modalTitle.Render(title))

	// Subtitle / current connection status
	sub := "Authenticate to SR Linux gNMI (in-memory only)"
	if m.dataConnected() {
		sub = "Connected: " + m.cfg.Data.BackendName()
	}
	content = append(content, m.styles.modalBg.Render(padPlainRight(truncatePlain(sub, innerW), innerW)))
	content = append(content, m.styles.modalBg.Render(strings.Repeat(" ", innerW)))

	// Username input field
	content = append(content, m.renderAuthInputRow("Username", m.authModal.username, false, m.authModal.activeField == authFieldUsername, innerW))
	// Password input field (masked with '•')
	content = append(content, m.renderAuthInputRow("Password", m.authModal.password, true, m.authModal.activeField == authFieldPassword, innerW))

	// Status or error feedback
	content = append(content, m.styles.modalBg.Render(strings.Repeat(" ", innerW)))
	if m.authModal.connecting {
		content = append(content, m.styles.footerWarn.Render(padPlainRight("● Connecting...", innerW)))
	} else if m.authModal.errMsg != "" {
		for _, wl := range wrapText(m.authModal.errMsg, innerW) {
			content = append(content, m.styles.modalError.Render(padPlainRight(wl, innerW)))
		}
	} else {
		hint := "Tab Switch • Enter Connect • Esc Cancel"
		content = append(content, m.styles.footerHints.Render(padPlainRight(truncatePlain(hint, innerW), innerW)))
	}

	// Wrap content rows with box-drawing border of exact width boxW.
	topBorder := m.styles.modalBorder.Render("╭" + strings.Repeat("─", boxW-2) + "╮")
	botBorder := m.styles.modalBorder.Render("╰" + strings.Repeat("─", boxW-2) + "╯")
	sideL := m.styles.modalBorder.Render("│") + m.styles.modalBg.Render(" ")
	sideR := m.styles.modalBg.Render(" ") + m.styles.modalBorder.Render("│")

	boxLines := make([]string, 0, len(content)+2)
	boxLines = append(boxLines, topBorder)
	for _, row := range content {
		boxLines = append(boxLines, sideL+fitStyledLine(row, innerW)+sideR)
	}
	boxLines = append(boxLines, botBorder)

	// Cap box height to available bodyH.
	if len(boxLines) > bodyH {
		boxLines = boxLines[:bodyH]
	}

	startY := (bodyH - len(boxLines)) / 2
	if startY < 0 {
		startY = 0
	}
	startX := (totalW - boxW) / 2
	if startX < 0 {
		startX = 0
	}
	rightPadW := max(0, totalW-startX-boxW)

	out := make([]string, len(baseLines))
	copy(out, baseLines)
	leftPad := strings.Repeat(" ", startX)
	rightPad := strings.Repeat(" ", rightPadW)
	for i, bl := range boxLines {
		rowY := startY + i
		if rowY >= 0 && rowY < len(out) {
			out[rowY] = fitStyledLine(leftPad+fitStyledLine(bl, boxW)+rightPad, totalW)
		}
	}
	return out
}

func (m *Model) renderAuthInputRow(label, value string, masked, active bool, innerW int) string {
	lblW := 10
	fieldW := max(6, innerW-lblW-2) // 2 cols for active marker ("▸ " or "  ")
	marker := "  "
	lblStyle := m.styles.modalBg
	fieldStyle := m.styles.modalInput
	if active {
		marker = "▸ "
		lblStyle = m.styles.footerPath
		fieldStyle = m.styles.modalInputActive
	}

	displayVal := value
	if masked {
		displayVal = strings.Repeat("•", utf8.RuneCountInString(value))
	}
	if active && !m.authModal.connecting {
		displayVal += "█"
	}
	// If value exceeds fieldW, show trailing characters so user sees what they are typing.
	if lipgloss.Width(displayVal) > fieldW {
		runes := []rune(displayVal)
		if len(runes) > fieldW {
			displayVal = string(runes[len(runes)-fieldW:])
		}
	}

	left := lblStyle.Render(marker + padPlainRight(label+":", lblW))
	input := fieldStyle.Render(padPlainRight(displayVal, fieldW))
	return left + input
}

func trimLastRune(s string) string {
	if s == "" {
		return ""
	}
	_, size := utf8.DecodeLastRuneInString(s)
	return s[:len(s)-size]
}
