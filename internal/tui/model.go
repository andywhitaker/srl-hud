package tui

import (
	"context"
	"fmt"
	"os"
	"sort"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/charmbracelet/colorprofile"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/x/vt"
	"github.com/muesli/termenv"

	"srl-hud/internal/model"
	"srl-hud/internal/parser"
)

const maxXRayHistory = 20

// xraySnapshot stores a prior YANG X-Ray view for Back history navigation.
type xraySnapshot struct {
	target        *model.ClickedTarget
	node          *model.SchemaNode
	datastore     string
	stateValue    string
	stateErr      error
	policy        *model.RoutingPolicyInfo
	prefixSet     *model.PrefixSetInfo
	objectPath    string
	objectPreview []string
	objectErr     error
	scroll        int
}

// Model implements tea.Model for the srl-hud split-pane sr_cli wrapper and contextual HUD.
type Model struct {
	cfg Config

	// Terminal & color profiles.
	termProfile  termenv.Profile
	colorProfile colorprofile.Profile
	styles       themeStyles

	// Layout & focus state.
	width            int
	height           int
	hudOpen          bool
	hudWidthOverride int
	draggingDivider  bool
	focus            FocusPane
	activeTab        HUDTab
	mouseEnabled     bool
	layout           Layout

	// VT100 emulator & PTY hooks.
	emu              *vt.SafeEmulator
	leftScrollOffset int
	pty              *ptySession
	writeInput       func([]byte) error
	resizePTY        func(cols, rows int) error
	writeClipboard   func(osc52Seq string) error

	// Live Context Engine state.
	cliCtx      model.CLIContext
	resolved    resolvedContext
	debounceSeq uint64
	fetchSeq    uint64

	// Cached live datastore data.
	interfaces        []model.InterfaceInfo
	ifacesFetchedAt   time.Time
	ifacesLoading     bool
	ifacesErr         error
	policies          []model.RoutingPolicyInfo
	policiesFetchedAt time.Time
	policiesLoading   bool
	policiesErr       error
	prefixSets        map[string]*model.PrefixSetInfo
	prefixSetsLoading map[string]bool
	genericTarget     string
	genericCacheKey   string
	genericItems      []model.LeafRefCandidate
	genericFetchedAt  time.Time
	genericLoading    bool
	genericErr        error

	// Cached committed-config child presence for running-mode subtle highlight.
	configuredChildrenPath      string
	configuredChildren          map[string]bool
	configuredChildrenLoaded    bool
	configuredChildrenLoading   bool
	configuredChildrenFetchedAt time.Time

	// Realtime gNMI Subscribe watch state.
	activeWatchTarget model.WatchTarget
	watchSeq          uint64
	watchCancel       context.CancelFunc
	liveInterface     *model.LiveInterfaceState
	liveBGP           *model.LiveBGPState
	liveNI            *model.LiveNetworkInstanceState
	liveOSPF          *model.LiveOSPFState
	liveISIS          *model.LiveISISState
	liveVXLAN         *model.LiveVXLANState
	liveWatchErr      error
	liveWatchSynced   bool
	liveWatchUpdating bool

	// Interactive F6 gNMI authentication modal state.
	authModal authModalState

	// Instant fuzzy YANG schema search state (F4 or '/' in HUD).
	search searchState

	// showAllSchemaNodes toggles whether RO (state-only) children are visible
	// in Context Overview while in running or candidate mode (default false = Config only).
	showAllSchemaNodes bool

	// liveDockOpen controls whether the fixed-height bottom Live Telemetry dock is expanded
	// (true) or collapsed to a 1-line live summary strip (false). Toggle with F3 / 'l' / click.
	liveDockOpen   bool
	liveDockScroll int
	liveDockStartY int

	// helpOpen toggles the in-HUD F1 quick-reference shortcut overlay.
	helpOpen   bool
	helpScroll int

	// HUD navigation & scroll state.
	selectedIdx       int
	contextScroll     int
	xrayScroll        int
	hudHits           []hudHit
	hudTab1EndX       int
	hudTab2EndX       int
	hudHelpStartX     int
	hudHelpEndX       int
	hudCloseStartX    int
	footerAuthStartX  int
	footerAuthEndX    int
	footerHintsStartX int

	// YANG X-Ray state.
	xrayTarget        *model.ClickedTarget
	xrayNode          *model.SchemaNode
	xrayDatastore     string
	xrayStateValue    string
	xrayStateLoading  bool
	xrayStateErr      error
	xrayPolicy        *model.RoutingPolicyInfo
	xrayPolicyLoading bool
	xrayPrefixSet     *model.PrefixSetInfo
	xrayObjectPath    string
	xrayObjectPreview []string
	xrayObjectLoading bool
	xrayObjectErr     error
	xrayFetchSeq      uint64
	xrayHistory       []xraySnapshot

	// Transient clipboard feedback.
	clipboardMsg string
	clipboardSeq uint64

	// Child exit tracking.
	exited   bool
	exitCode int
	exitErr  error
}

// NewModel constructs a testable Bubble Tea Model without requiring a live TTY or PTY.
func NewModel(cfg Config) (*Model, error) {
	if len(cfg.Command) == 0 {
		cfg.Command = []string{DefaultCommand}
	}

	termProf, colProf := resolveColorProfiles(cfg.ColorMode)
	initW, initH := 120, 36
	lay := computeLayout(initW, initH, cfg.InitialHUDOpen)

	emu := vt.NewSafeEmulator(lay.LeftW, lay.BodyH)
	emu.SetScrollbackSize(maxScrollbackLines)

	m := &Model{
		cfg:               cfg,
		termProfile:       termProf,
		colorProfile:      colProf,
		styles:            newThemeStyles(termProf),
		width:             initW,
		height:            initH,
		hudOpen:           cfg.InitialHUDOpen,
		liveDockOpen:      !cfg.InitialLiveCollapsed,
		focus:             FocusCLI,
		activeTab:         HUDTabContext,
		mouseEnabled:      true,
		layout:            lay,
		emu:               emu,
		prefixSets:        make(map[string]*model.PrefixSetInfo),
		prefixSetsLoading: make(map[string]bool),
		writeClipboard: func(seq string) error {
			_, err := os.Stdout.WriteString(seq)
			return err
		},
	}

	return m, nil
}

// Run launches the interactive srl-hud TUI wrapping cfg.Command (default /usr/local/bin/sr_cli)
// in a real PTY and blocks until the wrapped CLI exits.
func Run(cfg Config) error {
	initialData := cfg.Data
	m, err := NewModel(cfg)
	if err != nil {
		return err
	}
	defer func() {
		m.stopWatch()
		if m.cfg.Data != nil && m.cfg.Data != initialData {
			_ = m.cfg.Data.Close()
		}
	}()

	// Best-effort initial terminal size so child PTY starts at accurate dimensions.
	initW, initH := m.width, m.height
	if cols, rows, ok := queryTermSize(); ok && cols > 0 && rows > 0 {
		initW, initH = cols, rows
		m.width = initW
		m.height = initH
		m.layout = computeLayoutWithOverride(initW, initH, m.hudOpen, m.hudWidthOverride)
		m.emu.Resize(m.layout.LeftW, m.layout.BodyH)
	}

	var p *tea.Program
	var outputPending atomic.Bool

	onOutput := func() {
		if p != nil && outputPending.CompareAndSwap(false, true) {
			p.Send(ptyOutputMsg{})
		}
	}
	onExit := func(code int, werr error) {
		if p != nil {
			p.Send(ptyExitMsg{code: code, err: werr})
		}
	}

	sess, err := startPTY(m.cfg.Command, m.layout.LeftW, m.layout.BodyH, m.emu, onOutput, onExit)
	if err != nil {
		return fmt.Errorf("failed to start %s: %w", m.cfg.Command[0], err)
	}
	defer func() {
		_ = sess.Close()
	}()

	m.pty = sess
	m.writeInput = sess.Write
	m.resizePTY = sess.Resize

	// Wrap output coalescing flag reset cleanly inside Update via a small wrapper hook.
	p = tea.NewProgram(
		&programModel{Model: m, outputPending: &outputPending},
		tea.WithAltScreen(),
		tea.WithMouseCellMotion(),
	)

	if _, err := p.Run(); err != nil {
		return err
	}

	if m.exited && m.exitCode != 0 {
		return &ExitError{Code: m.exitCode, Err: m.exitErr}
	}
	return nil
}

type programModel struct {
	*Model
	outputPending *atomic.Bool
}

func (pm *programModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	if _, ok := msg.(ptyOutputMsg); ok && pm.outputPending != nil {
		pm.outputPending.Store(false)
	}
	next, cmd := pm.Model.Update(msg)
	if nm, ok := next.(*Model); ok {
		pm.Model = nm
	}
	return pm, cmd
}

// Init implements tea.Model.
func (m *Model) Init() tea.Cmd {
	m.debounceSeq++
	return scheduleContextDebounceCmd(m.debounceSeq)
}

// Update implements tea.Model.
func (m *Model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width = msg.Width
		m.height = msg.Height
		m.applyLayoutResize()
		return m, nil

	case ptyOutputMsg:
		m.debounceSeq++
		return m, scheduleContextDebounceCmdWithDelay(m.debounceSeq, m.chooseDebounceDelay())

	case ptyExitMsg:
		m.stopWatch()
		m.exited = true
		m.exitCode = msg.code
		m.exitErr = msg.err
		return m, tea.Quit

	case watchUpdateMsg:
		return m.handleWatchUpdateMsg(msg)

	case authResultMsg:
		return m.handleAuthResultMsg(msg)

	case deviceCapsLoadedMsg:
		if msg.caps != nil {
			if filterable, ok := m.cfg.Schema.(model.CapabilityFilterable); ok {
				filterable.ApplyCapabilities(msg.caps)
				if cmd := m.EvaluateContextNow(); cmd != nil {
					return m, cmd
				}
			}
		}
		return m, nil

	case contextDebounceMsg:
		if msg.seq != m.debounceSeq {
			return m, nil
		}
		return m, m.EvaluateContextNow()

	case tea.KeyMsg:
		return m.handleKeyMsg(msg)

	case tea.MouseMsg:
		return m.handleMouseMsg(msg)

	case interfacesLoadedMsg:
		m.ifacesLoading = false
		if msg.err != nil {
			m.ifacesErr = msg.err
			return m, nil
		}
		m.ifacesErr = nil
		m.interfaces = msg.items
		m.ifacesFetchedAt = time.Now()
		return m, nil

	case configuredChildrenLoadedMsg:
		if msg.concretePath == m.configuredChildrenPath {
			m.configuredChildrenLoading = false
		}
		if msg.err != nil {
			return m, nil
		}
		if msg.concretePath == m.currentConcreteOverviewPath() {
			m.configuredChildrenPath = msg.concretePath
			m.configuredChildren = msg.configured
			m.configuredChildrenLoaded = true
			m.configuredChildrenFetchedAt = time.Now()
		}
		return m, nil

	case policiesLoadedMsg:
		m.policiesLoading = false
		if msg.err != nil {
			m.policiesErr = msg.err
			return m, nil
		}
		m.policiesErr = nil
		m.policies = msg.items
		m.policiesFetchedAt = time.Now()
		return m, m.fetchPrefixSetsForSelectedPolicy()

	case policyDetailLoadedMsg:
		if msg.seq != m.xrayFetchSeq {
			return m, nil
		}
		m.xrayPolicyLoading = false
		if msg.err == nil && msg.policy != nil {
			m.xrayPolicy = msg.policy
			return m, m.fetchPrefixSetsForPolicy(msg.policy)
		}
		return m, nil

	case prefixSetLoadedMsg:
		delete(m.prefixSetsLoading, msg.name)
		if msg.err == nil && msg.info != nil {
			m.prefixSets[msg.name] = msg.info
			if m.xrayTarget != nil && m.xrayTarget.ReferencedValue == msg.name &&
				m.xrayNode != nil && isPrefixSetLeafRef(m.xrayNode.LeafRefTarget) {
				m.xrayPrefixSet = msg.info
			}
		}
		return m, nil

	case genericLeafRefLoadedMsg:
		if msg.seq != m.fetchSeq {
			return m, nil
		}
		m.genericLoading = false
		if msg.err != nil {
			m.genericErr = msg.err
			return m, nil
		}
		m.genericErr = nil
		m.genericTarget = msg.targetPath
		m.genericCacheKey = msg.cacheKey
		m.genericItems = msg.items
		m.genericFetchedAt = time.Now()
		return m, nil

	case objectPreviewLoadedMsg:
		if msg.seq != m.xrayFetchSeq {
			return m, nil
		}
		m.xrayObjectLoading = false
		if msg.err != nil {
			m.xrayObjectErr = msg.err
			m.xrayObjectPreview = nil
		} else {
			m.xrayObjectErr = nil
			m.xrayObjectPreview = msg.lines
		}
		return m, nil

	case stateValueLoadedMsg:
		if msg.seq != m.xrayFetchSeq {
			return m, nil
		}
		m.xrayStateLoading = false
		if msg.err != nil {
			m.xrayStateErr = msg.err
			m.xrayStateValue = ""
		} else {
			m.xrayStateErr = nil
			m.xrayStateValue = msg.value
		}
		return m, nil

	case clipboardStatusMsg:
		if msg.err == nil {
			m.clipboardMsg = msg.text
			m.clipboardSeq++
			return m, scheduleClipboardClearCmd(m.clipboardSeq)
		}
		return m, nil

	case clipboardClearMsg:
		if msg.seq == m.clipboardSeq {
			m.clipboardMsg = ""
		}
		return m, nil
	}

	return m, nil
}

// View implements tea.Model.
func (m *Model) View() string {
	lay := m.layout
	if lay.TotalW <= 0 || lay.TotalH <= 0 {
		lay = computeLayoutWithOverride(m.width, m.height, m.hudOpen, m.hudWidthOverride)
		m.layout = lay
	}

	showCursor := !m.authModal.open && (m.focus == FocusCLI || !lay.ShowHUD)
	leftLines := renderVTLines(m.emu, lay.LeftW, lay.BodyH, showCursor, m.leftScrollOffset, m.colorProfile)

	var bodyLines []string
	if lay.ShowHUD {
		rightLines := m.renderHUD(lay.RightW, lay.BodyH)
		divStyle := m.styles.dividerIdle
		divGlyph := "│"
		if m.draggingDivider {
			divStyle = m.styles.dividerDragging
			divGlyph = "┃"
		} else if m.focus == FocusHUD {
			divStyle = m.styles.dividerFocused
			divGlyph = "┃"
		}
		divChar := divStyle.Render(divGlyph)
		gripChar := m.styles.dividerFocused.Render("┃")
		gripStart := lay.BodyH/2 - 1
		gripEnd := lay.BodyH/2 + 1

		bodyLines = make([]string, 0, lay.BodyH)
		for y := 0; y < lay.BodyH; y++ {
			sep := divChar
			if !m.draggingDivider && m.focus != FocusHUD && lay.BodyH >= 8 && y >= gripStart && y <= gripEnd {
				sep = gripChar
			}
			bodyLines = append(bodyLines, leftLines[y]+sep+rightLines[y])
		}
	} else {
		bodyLines = make([]string, 0, lay.BodyH)
		bodyLines = append(bodyLines, leftLines...)
	}

	if m.authModal.open {
		bodyLines = m.renderAuthModalOverlay(bodyLines, lay.TotalW, lay.BodyH)
	}

	outLines := make([]string, 0, lay.TotalH)
	outLines = append(outLines, bodyLines...)
	if lay.FooterH > 0 {
		outLines = append(outLines, m.renderFooter(lay.TotalW))
	}

	return strings.Join(outLines, "\n")
}

// handleKeyMsg intercepts srl-hud global hotkeys, routes HUD keys when focused,
// and forwards everything else cleanly to the child PTY.
func (m *Model) handleKeyMsg(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	// 0. When the interactive F4 gNMI login modal is open, capture all keys cleanly.
	if m.authModal.open {
		return m.handleAuthModalKeyMsg(msg)
	}

	// 0b. When instant YANG schema search (F6 / '/') is open, capture typing/navigation cleanly.
	if m.search.open {
		return m.handleSearchKeyMsg(msg)
	}

	// 0c. When the in-HUD F1 Quick Help overlay is open, Esc/F1/?/q dismisses cleanly.
	if m.helpOpen {
		switch msg.Type {
		case tea.KeyEsc, tea.KeyF1:
			m.helpOpen = false
			return m, nil
		case tea.KeyUp:
			if m.helpScroll > 0 {
				m.helpScroll--
			}
			return m, nil
		case tea.KeyDown:
			m.helpScroll++
			return m, nil
		case tea.KeyPgUp:
			m.helpScroll = max(0, m.helpScroll-8)
			return m, nil
		case tea.KeyPgDown:
			m.helpScroll += 8
			return m, nil
		case tea.KeyRunes:
			if len(msg.Runes) == 1 {
				switch msg.Runes[0] {
				case '?', 'q', 'Q':
					m.helpOpen = false
					return m, nil
				case 'k':
					if m.helpScroll > 0 {
						m.helpScroll--
					}
					return m, nil
				case 'j':
					m.helpScroll++
					return m, nil
				}
			}
		}
		// Any other key closes help and continues normally.
		m.helpOpen = false
	}

	// 1. Always-intercepted global hotkeys (non-conflicting with sr_cli).
	switch msg.Type {
	case tea.KeyF1:
		m.toggleHelp()
		return m, nil

	case tea.KeyF2, tea.KeyCtrlBackslash:
		m.helpOpen = false
		m.toggleHUD()
		return m, m.EvaluateContextNow()

	case tea.KeyCtrlCloseBracket:
		if !m.hudOpen {
			m.hudOpen = true
			m.applyLayoutResize()
			m.focus = FocusHUD
			return m, m.EvaluateContextNow()
		}
		if m.focus == FocusCLI {
			m.focus = FocusHUD
		} else {
			m.focus = FocusCLI
		}
		return m, nil

	case tea.KeyF3:
		m.toggleLiveDock()
		return m, nil

	case tea.KeyF4:
		m.helpOpen = false
		m.openSearch()
		return m, nil

	case tea.KeyF5:
		return m, m.forceRefreshCmd()

	case tea.KeyF6:
		m.helpOpen = false
		m.openAuthModal()
		return m, nil

	case tea.KeyF7:
		m.mouseEnabled = !m.mouseEnabled
		if m.mouseEnabled {
			return m, tea.EnableMouseCellMotion
		}
		return m, tea.DisableMouse
	}

	// Terminal-safe HUD width resize hotkeys:
	//   Alt+= / Alt++ / Alt+, (and Alt+[) widen the right HUD by +4 cols
	//   Alt+- / Alt+. (and Alt+]) narrow the right HUD by -4 cols
	// Note: Alt+[ sends ESC+[ (ANSI CSI) in many terminals, so Alt+-/= and Alt+,/. are the primary bindings.
	// Alt+1 .. Alt+9 quick insert candidates directly into PTY stdin even while CLI is focused!
	if msg.Alt && msg.Type == tea.KeyRunes && len(msg.Runes) == 1 {
		r := msg.Runes[0]
		if (r == 'l' || r == 'L') && m.hudOpen && m.layout.ShowHUD {
			m.toggleLiveDock()
			return m, nil
		}
		if (r == 'a' || r == 'A') && m.hudOpen && m.layout.ShowHUD {
			m.showAllSchemaNodes = !m.showAllSchemaNodes
			m.selectedIdx = 0
			return m, nil
		}
		if (r == '=' || r == '+' || r == ',' || r == '[' || r == '-' || r == '.' || r == ']') && m.hudOpen && m.layout.ShowHUD {
			baseW := m.layout.RightW
			if m.hudWidthOverride > 0 {
				baseW = m.hudWidthOverride
			}
			delta := 4
			if r == '-' || r == '.' || r == ']' {
				delta = -4
			}
			m.hudWidthOverride = clampHUDWidthOverride(m.width, baseW+delta)
			m.applyLayoutResize()
			return m, nil
		}
		if r >= '1' && r <= '9' && m.hudOpen && m.activeTab == HUDTabContext &&
			(m.resolved.ViewKind != HUDViewOverview || m.resolved.FilterToken != "") {
			idx := int(r - '1')
			if val, ok := m.candidateValueAt(idx); ok {
				m.injectCandidateCompletion(val)
			}
			// Always consume Alt+1..9 while a candidate/filtered-children view is active so ESC+<digit>
			// (readline numeric prefix arg) is never leaked into sr_cli.
			return m, nil
		}
	}

	// 2. Right HUD focused navigation.
	if m.focus == FocusHUD && m.hudOpen && m.layout.ShowHUD {
		return m.handleHUDKeyMsg(msg)
	}

	// 3. Left CLI focused -> snap scrollback to bottom and forward keystroke to PTY stdin.
	m.leftScrollOffset = 0
	if raw := encodeKeyMsg(msg); len(raw) > 0 {
		m.injectIntoPTY(string(raw))
	}
	return m, nil
}

func (m *Model) handleHUDKeyMsg(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch msg.Type {
	case tea.KeyEsc:
		m.focus = FocusCLI
		return m, nil

	case tea.KeyUp:
		return m, m.moveHUDSelection(-1)

	case tea.KeyDown:
		return m, m.moveHUDSelection(1)

	case tea.KeyPgUp:
		m.scrollHUD(-8)
		return m, nil

	case tea.KeyPgDown:
		m.scrollHUD(8)
		return m, nil

	case tea.KeyEnter:
		return m.activateSelectedHUDItem()

	case tea.KeyBackspace:
		if m.activeTab == HUDTabXRay {
			m.popXRayHistory()
		}
		return m, nil

	case tea.KeyRunes:
		if len(msg.Runes) == 1 {
			switch msg.Runes[0] {
			case '1':
				m.activeTab = HUDTabContext
				return m, nil
			case '2':
				m.activeTab = HUDTabXRay
				return m, nil
			case 'k':
				return m, m.moveHUDSelection(-1)
			case 'j':
				return m, m.moveHUDSelection(1)
			case 'r':
				return m, m.forceRefreshCmd()
			case 'c':
				return m, m.copyCurrentGNMIPathCmd()
			case 'a':
				m.showAllSchemaNodes = !m.showAllSchemaNodes
				m.selectedIdx = 0
				return m, nil
			case 'l':
				m.toggleLiveDock()
				return m, nil
			case 'u':
				m.helpOpen = false
				m.openAuthModal()
				return m, nil
			case 'm':
				m.mouseEnabled = !m.mouseEnabled
				if m.mouseEnabled {
					return m, tea.EnableMouseCellMotion
				}
				return m, tea.DisableMouse
			case 'i':
				if m.activeTab == HUDTabXRay && m.xrayNode != nil && m.xrayNode.Name != "" {
					m.injectCandidateCompletion(m.xrayNode.Name)
					m.focus = FocusCLI
					return m, nil
				}
			case 'x':
				if m.activeTab == HUDTabContext {
					return m, m.inspectSelectedInXRay()
				}
			case '?':
				m.toggleHelp()
				return m, nil
			case '/':
				m.openSearch()
				return m, nil
			}
		}
	}
	return m, nil
}

func (m *Model) moveHUDSelection(delta int) tea.Cmd {
	if m.activeTab == HUDTabXRay {
		m.scrollHUD(delta)
		return nil
	}
	count := m.currentListCount()
	if count == 0 {
		m.scrollHUD(delta)
		return nil
	}
	m.selectedIdx = clampIndex(m.selectedIdx+delta, count)
	if m.resolved.ViewKind == HUDViewPolicyLeafRef {
		return m.fetchPrefixSetsForSelectedPolicy()
	}
	return nil
}

func (m *Model) scrollHUD(delta int) {
	cur := m.currentScrollOffset() + delta
	if cur < 0 {
		cur = 0
	}
	m.setCurrentScrollOffset(cur)
}

func (m *Model) activateSelectedHUDItem() (tea.Model, tea.Cmd) {
	if m.activeTab == HUDTabXRay {
		if m.xrayNode != nil && m.xrayNode.LeafRefTarget != "" {
			return m, m.inspectSchemaPath(model.NormalizePath(m.xrayNode.LeafRefTarget))
		}
		return m, nil
	}

	switch m.resolved.ViewKind {
	case HUDViewInterfaceLeafRef, HUDViewPolicyLeafRef, HUDViewGenericLeafRef, HUDViewEnumOrConstraint:
		if val, ok := m.candidateValueAt(m.selectedIdx); ok {
			m.injectCandidateCompletion(val)
			m.focus = FocusCLI
		}
		return m, nil

	case HUDViewOverview:
		children := m.visibleOverviewChildren()
		if len(children) > 0 {
			idx := clampIndex(m.selectedIdx, len(children))
			m.injectCandidateCompletion(children[idx].Name)
			m.focus = FocusCLI
		}
		return m, nil
	}
	return m, nil
}

// inspectSelectedInXRay opens the currently selected 1:Context item in 2:X-Ray (triggered by 'x' in HUD).
func (m *Model) inspectSelectedInXRay() tea.Cmd {
	switch m.resolved.ViewKind {
	case HUDViewOverview:
		children := m.visibleOverviewChildren()
		if len(children) > 0 {
			idx := clampIndex(m.selectedIdx, len(children))
			return m.inspectChildSchemaPath(children[idx])
		}
	case HUDViewPolicyLeafRef:
		pols := m.visiblePolicies()
		if len(pols) > 0 {
			idx := clampIndex(m.selectedIdx, len(pols))
			return m.inspectPolicyInXRay(pols[idx].Name)
		}
	case HUDViewGenericLeafRef:
		items := m.visibleGenericCandidates()
		if len(items) > 0 {
			idx := clampIndex(m.selectedIdx, len(items))
			return m.inspectCandidateInXRay(items[idx])
		}
	case HUDViewInterfaceLeafRef:
		subs := m.visibleSubinterfaces()
		if len(subs) > 0 {
			idx := clampIndex(m.selectedIdx, len(subs))
			return m.inspectSubinterfaceInXRay(subs[idx])
		}
	case HUDViewEnumOrConstraint:
		if m.resolved.EnumNode != nil {
			return m.inspectChildSchemaPath(m.resolved.EnumNode)
		}
		if m.resolved.Node != nil {
			return m.inspectChildSchemaPath(m.resolved.Node)
		}
	}
	if m.resolved.Node != nil {
		return m.inspectSchemaPath(m.resolved.Node.Path)
	}
	return nil
}

// inspectHitInXRay opens a clicked/right-clicked 1:Context HUD row in 2:X-Ray.
func (m *Model) inspectHitInXRay(hit hudHit) tea.Cmd {
	m.search.open = false
	m.helpOpen = false
	if hit.schemaPath != "" {
		if childNode := m.lookupSchemaWithFallback(hit.schemaPath); childNode != nil {
			return m.inspectChildSchemaPath(childNode)
		}
		return m.inspectSchemaPath(hit.schemaPath)
	}
	switch hit.kind {
	case hudHitInsertPolicy:
		if hit.value != "" {
			return m.inspectPolicyInXRay(hit.value)
		}
	case hudHitInsertValue:
		switch m.resolved.ViewKind {
		case HUDViewGenericLeafRef:
			items := m.visibleGenericCandidates()
			if hit.index >= 0 && hit.index < len(items) {
				return m.inspectCandidateInXRay(items[hit.index])
			}
		case HUDViewInterfaceLeafRef:
			subs := m.visibleSubinterfaces()
			if hit.index >= 0 && hit.index < len(subs) {
				return m.inspectSubinterfaceInXRay(subs[hit.index])
			}
		case HUDViewEnumOrConstraint:
			if m.resolved.EnumNode != nil {
				return m.inspectChildSchemaPath(m.resolved.EnumNode)
			}
		}
	}
	if m.resolved.Node != nil {
		return m.inspectSchemaPath(m.resolved.Node.Path)
	}
	return nil
}

func (m *Model) inspectPolicyInXRay(policyName string) tea.Cmd {
	concrete := fmt.Sprintf("/routing-policy/policy[name=%s]", policyName)
	schemaPath := "/routing-policy/policy"
	m.pushXRayHistory(schemaPath, concrete, policyName)
	m.activeTab = HUDTabXRay
	m.xrayScroll = 0
	m.xrayDatastore = m.cliCtx.Datastore
	m.xrayNode = m.lookupSchemaWithFallback(schemaPath)
	m.xrayTarget = &model.ClickedTarget{
		SchemaPath:        schemaPath,
		ReconstructedPath: concrete,
		ReferencedValue:   policyName,
		Source:            model.ClickSourceUnknown,
	}
	m.xrayStateValue = ""
	m.xrayStateErr = nil
	m.xrayStateLoading = false
	m.xrayPolicy = nil
	m.xrayPolicyLoading = false
	m.xrayPrefixSet = nil
	m.xrayObjectPath = ""
	m.xrayObjectPreview = nil
	m.xrayObjectLoading = false
	m.xrayObjectErr = nil
	if m.dataConnected() {
		m.xrayFetchSeq++
		seq := m.xrayFetchSeq
		m.xrayPolicyLoading = true
		return fetchPolicyDetailCmd(m.cfg.Data, seq, policyName)
	}
	return nil
}

func (m *Model) inspectCandidateInXRay(cand model.LeafRefCandidate) tea.Cmd {
	schemaPath := m.resolved.SchemaPath
	if m.resolved.LeafRefTarget != "" {
		if idx := strings.LastIndexByte(m.resolved.LeafRefTarget, '/'); idx > 0 {
			schemaPath = m.resolved.LeafRefTarget[:idx]
		}
	}
	concrete := cand.ConcretePath
	if concrete == "" {
		concrete = schemaPath
	}
	m.pushXRayHistory(schemaPath, concrete, cand.Value)
	m.activeTab = HUDTabXRay
	m.xrayScroll = 0
	m.xrayDatastore = m.cliCtx.Datastore
	m.xrayNode = m.lookupSchemaWithFallback(schemaPath)
	m.xrayTarget = &model.ClickedTarget{
		SchemaPath:        schemaPath,
		ReconstructedPath: concrete,
		ReferencedValue:   cand.Value,
		Source:            model.ClickSourceUnknown,
	}
	m.xrayStateValue = ""
	m.xrayStateErr = nil
	m.xrayStateLoading = false
	m.xrayPolicy = nil
	m.xrayPolicyLoading = false
	m.xrayPrefixSet = nil
	m.xrayObjectPath = concrete
	m.xrayObjectPreview = append([]string(nil), cand.PreviewLines...)
	m.xrayObjectLoading = false
	m.xrayObjectErr = nil
	if m.dataConnected() && concrete != "" && concrete != "/" && len(m.xrayObjectPreview) == 0 {
		m.xrayFetchSeq++
		seq := m.xrayFetchSeq
		m.xrayStateLoading = true
		return fetchDatastoreValueCmd(m.cfg.Data, seq, concrete, m.cliCtx.Datastore)
	}
	return nil
}

func (m *Model) inspectSubinterfaceInXRay(sub model.SubinterfaceInfo) tea.Cmd {
	schemaPath := "/interface/subinterface"
	concrete := fmt.Sprintf("/interface[name=%s]/subinterface[index=%d]", sub.InterfaceName, sub.Index)
	m.pushXRayHistory(schemaPath, concrete, sub.Name)
	m.activeTab = HUDTabXRay
	m.xrayScroll = 0
	m.xrayDatastore = m.cliCtx.Datastore
	m.xrayNode = m.lookupSchemaWithFallback(schemaPath)
	m.xrayTarget = &model.ClickedTarget{
		SchemaPath:        schemaPath,
		ReconstructedPath: concrete,
		ReferencedValue:   sub.Name,
		Source:            model.ClickSourceUnknown,
	}
	m.xrayStateValue = ""
	m.xrayStateErr = nil
	m.xrayStateLoading = false
	m.xrayPolicy = nil
	m.xrayPolicyLoading = false
	m.xrayPrefixSet = nil
	m.xrayObjectPath = ""
	m.xrayObjectPreview = nil
	m.xrayObjectLoading = false
	m.xrayObjectErr = nil
	if m.dataConnected() {
		m.xrayFetchSeq++
		seq := m.xrayFetchSeq
		m.xrayStateLoading = true
		return fetchDatastoreValueCmd(m.cfg.Data, seq, concrete, m.cliCtx.Datastore)
	}
	return nil
}

// handleMouseMsg processes left-pane Click-to-Inspect YANG X-Ray, right-pane HUD clicks,
// divider drag resizing, footer clicks, and scroll wheel events on both panes.
func (m *Model) handleMouseMsg(msg tea.MouseMsg) (tea.Model, tea.Cmd) {
	if m.authModal.open {
		return m, nil
	}

	lay := m.layout

	// Active divider drag tracking.
	if m.draggingDivider {
		switch msg.Action {
		case tea.MouseActionRelease:
			m.draggingDivider = false
			return m, nil
		case tea.MouseActionMotion:
			if lay.ShowHUD {
				desired := clampHUDWidthOverride(lay.TotalW, lay.TotalW-1-msg.X)
				if desired != m.layout.RightW {
					m.hudWidthOverride = desired
					m.applyLayoutResize()
				}
			}
			return m, nil
		}
	}

	// Wheel scrolling.
	if msg.Button == tea.MouseButtonWheelUp || msg.Button == tea.MouseButtonWheelDown {
		delta := -3
		if msg.Button == tea.MouseButtonWheelDown {
			delta = 3
		}
		if lay.ShowHUD && msg.X > lay.LeftW && msg.Y < lay.BodyH {
			if m.activeTab == HUDTabContext && !m.search.open && !m.helpOpen &&
				m.liveDockOpen && m.liveDockStartY > 0 && msg.Y >= m.liveDockStartY {
				m.liveDockScroll += delta
				if m.liveDockScroll < 0 {
					m.liveDockScroll = 0
				}
				return m, nil
			}
			m.scrollHUD(delta)
			return m, nil
		}
		if msg.X < lay.LeftW && msg.Y < lay.BodyH {
			// WheelUp increases scrollback offset (up into history); WheelDown decreases toward live screen.
			sbLen := 0
			if m.emu != nil {
				sbLen = m.emu.ScrollbackLen()
			}
			m.leftScrollOffset -= delta
			if m.leftScrollOffset < 0 {
				m.leftScrollOffset = 0
			}
			if m.leftScrollOffset > sbLen {
				m.leftScrollOffset = sbLen
			}
			return m, nil
		}
		return m, nil
	}

	// Right-click on any right-HUD suggestion row opens it in 2:X-Ray.
	if msg.Action == tea.MouseActionPress && msg.Button == tea.MouseButtonRight {
		if lay.ShowHUD && msg.X > lay.LeftW && msg.Y > 0 && msg.Y < lay.BodyH {
			if len(m.hudHits) != lay.BodyH {
				_ = m.renderHUD(lay.RightW, lay.BodyH)
			}
			if msg.Y < len(m.hudHits) && m.hudHits[msg.Y].kind != hudHitNone {
				return m, m.inspectHitInXRay(m.hudHits[msg.Y])
			}
		}
		return m, nil
	}

	// Only act on left mouse press below.
	if msg.Action != tea.MouseActionPress || msg.Button != tea.MouseButtonLeft {
		return m, nil
	}

	// Divider drag initiation: press on vertical divider column (leftW on row 0; leftW-1..leftW+1 on body rows).
	if lay.ShowHUD && msg.Y >= 0 && msg.Y < lay.BodyH &&
		(msg.X == lay.LeftW || (msg.Y > 0 && msg.X >= lay.LeftW-1 && msg.X <= lay.LeftW+1)) {
		m.draggingDivider = true
		return m, nil
	}

	// Footer clicks: click gNMI/YANG-only status to open F4 auth modal, or hints to toggle HUD.
	if lay.FooterH > 0 && msg.Y == lay.BodyH {
		if m.footerAuthEndX == 0 {
			_ = m.renderFooter(lay.TotalW)
		}
		if msg.X >= m.footerAuthStartX && msg.X < m.footerAuthEndX {
			m.openAuthModal()
			return m, nil
		}
		if m.footerHintsStartX > 0 && msg.X >= m.footerHintsStartX {
			m.toggleHUD()
			return m, m.EvaluateContextNow()
		}
		return m, nil
	}

	// Right HUD clicks.
	if lay.ShowHUD && msg.X > lay.LeftW && msg.Y >= 0 && msg.Y < lay.BodyH {
		relX := msg.X - (lay.LeftW + lay.DividerW)
		if msg.Y == 0 {
			// Ensure header hit zones are populated even if View() hasn't run yet.
			if m.hudCloseStartX == 0 && lay.RightW > 0 {
				_ = m.renderHUDHeader(lay.RightW)
			}
			// Tab bar clicks: [1:Context] [2:X-Ray] ... [?] [×]
			if m.hudCloseStartX > 0 && relX >= m.hudCloseStartX {
				m.helpOpen = false
				m.toggleHUD()
				return m, nil
			}
			if m.hudHelpEndX > m.hudHelpStartX && relX >= m.hudHelpStartX && relX < m.hudHelpEndX {
				m.toggleHelp()
				return m, nil
			}
			tab1End := m.hudTab1EndX
			if tab1End <= 0 {
				tab1End = 11
			}
			tab2End := m.hudTab2EndX
			if tab2End <= tab1End {
				tab2End = tab1End + 10
			}
			if relX < tab1End {
				m.search.open = false
				m.helpOpen = false
				m.activeTab = HUDTabContext
				return m, nil
			}
			if relX < tab2End {
				m.search.open = false
				m.helpOpen = false
				m.activeTab = HUDTabXRay
				return m, nil
			}
			m.focus = FocusHUD
			return m, nil
		}

		// Ensure HUD hit map is up to date even if View() hasn't run since last state change.
		if len(m.hudHits) != lay.BodyH {
			_ = m.renderHUD(lay.RightW, lay.BodyH)
		}
		if msg.Y < len(m.hudHits) {
			hit := m.hudHits[msg.Y]
			// Clicking the right-edge ⓘ icon on any row opens it in 2:X-Ray.
			if hit.kind != hudHitNone && hit.inspectStartX > 0 && relX >= hit.inspectStartX {
				return m, m.inspectHitInXRay(hit)
			}
			switch hit.kind {
			case hudHitInsertValue:
				m.selectedIdx = hit.index
				m.injectCandidateCompletion(hit.value)
				m.focus = FocusCLI
				return m, nil

			case hudHitInsertPolicy:
				m.selectedIdx = hit.index
				m.injectCandidateCompletion(hit.value)
				m.focus = FocusCLI
				return m, m.fetchPrefixSetsForSelectedPolicy()

			case hudHitInspectSchema:
				m.search.open = false
				m.helpOpen = false
				if m.activeTab == HUDTabContext && hit.value != "" {
					if childNode := m.lookupSchemaWithFallback(hit.schemaPath); childNode != nil {
						return m, m.inspectChildSchemaPath(childNode)
					}
				}
				return m, m.inspectSchemaPath(hit.schemaPath)

			case hudHitCopyGNMI:
				return m, m.copyGNMIPathCmd(hit.value)

			case hudHitXRayBack:
				m.popXRayHistory()
				return m, nil

			case hudHitToggleShowAll:
				m.showAllSchemaNodes = !m.showAllSchemaNodes
				m.selectedIdx = 0
				return m, nil

			case hudHitToggleLiveDock:
				m.toggleLiveDock()
				return m, nil
			}
		}
		m.focus = FocusHUD
		return m, nil
	}

	// Left PTY Pane click -> Focus CLI, or Click-to-Inspect YANG X-Ray when clicking directly on output text.
	if msg.X >= 0 && msg.X < lay.LeftW && msg.Y >= 0 && msg.Y < lay.BodyH {
		wasHUDFocused := m.focus == FocusHUD
		m.focus = FocusCLI
		if wasHUDFocused && !msg.Alt && !msg.Ctrl {
			// Clicking back into the main CLI window from the HUD restores keyboard focus
			// without accidentally hijacking the right panel into YANG X-Ray.
			return m, nil
		}
		return m, m.handleLeftPaneClick(msg.X, msg.Y, msg.Alt || msg.Ctrl)
	}

	return m, nil
}

// handleLeftPaneClick maps a viewport coordinate in the left sr_cli pane to the scrollback+screen
// buffer, resolves the clicked line via parser.ResolveClickedLineWithWidth, opens the HUD in YANG X-Ray
// mode, and kicks off async live state / referenced object fetches.
func (m *Model) handleLeftPaneClick(col, row int, allowPromptRow bool) tea.Cmd {
	allLines, sbCount, cursorRow, _ := extractBufferLines(m.emu, clickContextScroll)
	if len(allLines) == 0 {
		return nil
	}

	absRow := sbCount - m.leftScrollOffset + row
	if absRow < 0 || absRow >= len(allLines) {
		return nil
	}

	// Ignore clicks on blank lines or empty whitespace margin to the left/right of text,
	// so clicking empty space to refocus the terminal never switches to X-Ray.
	clickedLine := allLines[absRow]
	trimmedRight := strings.TrimRight(clickedLine, " \t")
	trimmed := strings.TrimSpace(clickedLine)
	if trimmed == "" {
		return nil
	}
	leftPad := len(clickedLine) - len(strings.TrimLeft(clickedLine, " \t"))
	if !allowPromptRow && (col < leftPad || col >= len(trimmedRight)) {
		return nil
	}

	// On normal single clicks (without Alt/Ctrl), clicking the active live prompt line
	// (or the --{ ... }-- header immediately above it) just focuses the CLI rather than
	// flipping the right panel away from Context into X-Ray.
	if !allowPromptRow && m.leftScrollOffset == 0 {
		if row == cursorRow {
			return nil
		}
		if m.cliCtx.PromptRow >= 0 && (row == m.cliCtx.PromptRow || row == m.cliCtx.PromptRow-1) {
			return nil
		}
	}

	paneW := 0
	if m.emu != nil {
		paneW = m.emu.Width()
	}
	target := parser.ResolveClickedLineWithWidth(allLines, absRow, col, paneW, m.cliCtx, m.cfg.Schema)
	if target.SchemaPath == "" && target.ReconstructedPath == "" {
		return nil
	}
	// Ignore clicks on empty/header prompt lines unless explicitly Alt/Ctrl-clicked.
	if !allowPromptRow && target.Source == model.ClickSourcePrompt &&
		(strings.HasPrefix(trimmed, "--{") || strings.HasSuffix(trimmed, "#")) {
		return nil
	}

	// Automatically open HUD if collapsed and switch to YANG X-Ray tab.
	if !m.hudOpen {
		m.hudOpen = true
		m.applyLayoutResize()
	}
	m.pushXRayHistory(target.SchemaPath, target.ReconstructedPath, target.ReferencedValue)
	m.activeTab = HUDTabXRay
	m.xrayScroll = 0

	tCopy := target
	m.xrayTarget = &tCopy
	m.xrayNode = m.lookupSchemaWithFallback(target.SchemaPath)
	m.xrayDatastore = m.cliCtx.Datastore
	m.xrayStateValue = ""
	m.xrayStateErr = nil
	m.xrayPolicy = nil
	m.xrayPolicyLoading = false
	m.xrayPrefixSet = nil
	m.xrayObjectPath = ""
	m.xrayObjectPreview = nil
	m.xrayObjectLoading = false
	m.xrayObjectErr = nil
	m.xrayFetchSeq++
	seq := m.xrayFetchSeq

	var cmds []tea.Cmd

	// Async live operational/running state lookup respecting active datastore mode.
	if m.dataConnected() && target.ReconstructedPath != "" && target.ReconstructedPath != "/" {
		m.xrayStateLoading = true
		cmds = append(cmds, fetchDatastoreValueCmd(m.cfg.Data, seq, target.ReconstructedPath, m.cliCtx.Datastore))
	} else {
		m.xrayStateLoading = false
	}

	// Auto-fetch referenced object when clicking a leafref value
	// (e.g. `import-policy [ IMPORT-SPINE ]`, `peer-group SPINES`, `tls-profile clab-profile`,
	// `ipv4-filter PROTECT-EDGE`, `community-set COMM-CUST-GOLD`).
	if m.dataConnected() {
		lrTarget := ""
		lrRawPath := ""
		refVal := target.ReferencedValue
		clickKeys := target.KeyValues
		if len(clickKeys) == 0 && len(target.PathSegments) > 0 {
			clickKeys = parser.NormalizeSegmentsToSchema(target.PathSegments, m.cfg.Schema).KeyValues
		}

		if m.xrayNode != nil && m.xrayNode.LeafRefTarget != "" {
			lrTarget = model.NormalizePath(m.xrayNode.LeafRefTarget)
			lrRawPath = m.xrayNode.LeafRefRawPath
		} else if m.xrayNode != nil && m.xrayNode.IsList() && len(m.xrayNode.Keys) > 0 && m.cfg.Schema != nil {
			keyPath := m.xrayNode.Path + "/" + m.xrayNode.Keys[0]
			if keyNode, ok := m.cfg.Schema.Lookup(keyPath); ok && keyNode.LeafRefTarget != "" {
				lrTarget = model.NormalizePath(keyNode.LeafRefTarget)
				lrRawPath = keyNode.LeafRefRawPath
				if refVal == "" && clickKeys != nil {
					refVal = clickKeys[m.xrayNode.Name]
				}
			}
		} else {
			lrTarget, _, _ = inferHeuristicLeafRef(target.SchemaPath, parser.NormalizedPath{KeyValues: clickKeys}, m.cliCtx, false)
		}

		if refVal != "" && lrTarget != "" {
			switch {
			case isPolicyLeafRef(lrTarget):
				m.xrayPolicyLoading = true
				cmds = append(cmds, fetchPolicyDetailCmd(m.cfg.Data, seq, refVal))

			case isPrefixSetLeafRef(lrTarget):
				if ps, ok := m.prefixSets[refVal]; ok {
					m.xrayPrefixSet = ps
				} else if !m.prefixSetsLoading[refVal] {
					m.prefixSetsLoading[refVal] = true
					cmds = append(cmds, fetchPrefixSetCmd(m.cfg.Data, refVal))
				}

			case isInterfaceLeafRef(lrTarget):
				if len(m.interfaces) == 0 && !m.ifacesLoading {
					m.ifacesLoading = true
					m.fetchSeq++
					cmds = append(cmds, fetchInterfacesCmd(m.cfg.Data, m.fetchSeq))
				}

			default:
				concreteObjPath := resolveLeafRefObjectPath(target.SchemaPath, lrTarget, lrRawPath, refVal, clickKeys, m.cfg.Schema)
				if concreteObjPath != "" {
					m.xrayObjectPath = concreteObjPath
					m.xrayObjectLoading = true
					cmds = append(cmds, fetchObjectPreviewCmd(m.cfg.Data, seq, concreteObjPath))
				}
			}
		}
	}

	return tea.Batch(cmds...)
}

// inspectSchemaPath switches YANG X-Ray to inspect an arbitrary normalized YANG schema path
// (e.g. following a LeafRef link or selecting a child node in Context Overview).
func (m *Model) inspectSchemaPath(schemaPath string) tea.Cmd {
	norm := model.NormalizePath(schemaPath)
	if !m.hudOpen {
		m.hudOpen = true
		m.applyLayoutResize()
	}
	m.pushXRayHistory(norm, norm, "")
	m.activeTab = HUDTabXRay
	m.xrayScroll = 0
	m.xrayTarget = &model.ClickedTarget{
		SchemaPath:        norm,
		ReconstructedPath: norm,
		Source:            model.ClickSourceUnknown,
	}
	m.xrayNode = m.lookupSchemaWithFallback(norm)
	m.xrayStateValue = ""
	m.xrayStateErr = nil
	m.xrayStateLoading = false
	m.xrayPolicy = nil
	m.xrayPolicyLoading = false
	m.xrayPrefixSet = nil
	m.xrayObjectPath = ""
	m.xrayObjectPreview = nil
	m.xrayObjectLoading = false
	m.xrayObjectErr = nil
	return nil
}

// pushXRayHistory saves the current non-empty X-Ray view onto the bounded Back history stack
// before navigating to a different X-Ray target.
func (m *Model) pushXRayHistory(nextSchemaPath, nextReconstructedPath, nextRefVal string) {
	if m.xrayTarget == nil && m.xrayNode == nil {
		return
	}
	curSchema := ""
	curRecon := ""
	curRef := ""
	if m.xrayTarget != nil {
		curSchema = m.xrayTarget.SchemaPath
		curRecon = m.xrayTarget.ReconstructedPath
		curRef = m.xrayTarget.ReferencedValue
	} else if m.xrayNode != nil {
		curSchema = m.xrayNode.Path
		curRecon = m.xrayNode.Path
	}
	if model.NormalizePath(curSchema) == model.NormalizePath(nextSchemaPath) &&
		curRecon == nextReconstructedPath && curRef == nextRefVal {
		return
	}

	snap := xraySnapshot{
		node:       m.xrayNode,
		datastore:  m.xrayDatastore,
		stateValue: m.xrayStateValue,
		stateErr:   m.xrayStateErr,
		policy:     m.xrayPolicy,
		prefixSet:  m.xrayPrefixSet,
		objectPath: m.xrayObjectPath,
		objectErr:  m.xrayObjectErr,
		scroll:     m.xrayScroll,
	}
	if m.xrayTarget != nil {
		cp := *m.xrayTarget
		snap.target = &cp
	}
	if len(m.xrayObjectPreview) > 0 {
		snap.objectPreview = append([]string(nil), m.xrayObjectPreview...)
	}

	m.xrayHistory = append(m.xrayHistory, snap)
	if len(m.xrayHistory) > maxXRayHistory {
		m.xrayHistory = m.xrayHistory[len(m.xrayHistory)-maxXRayHistory:]
	}
}

// popXRayHistory pops and restores the most recent X-Ray view from xrayHistory.
func (m *Model) popXRayHistory() bool {
	if len(m.xrayHistory) == 0 {
		return false
	}
	snap := m.xrayHistory[len(m.xrayHistory)-1]
	m.xrayHistory = m.xrayHistory[:len(m.xrayHistory)-1]

	m.xrayFetchSeq++
	m.activeTab = HUDTabXRay
	m.xrayTarget = snap.target
	m.xrayNode = snap.node
	m.xrayDatastore = snap.datastore
	m.xrayStateValue = snap.stateValue
	m.xrayStateErr = snap.stateErr
	m.xrayStateLoading = false
	m.xrayPolicy = snap.policy
	m.xrayPolicyLoading = false
	m.xrayPrefixSet = snap.prefixSet
	m.xrayObjectPath = snap.objectPath
	m.xrayObjectPreview = snap.objectPreview
	m.xrayObjectLoading = false
	m.xrayObjectErr = snap.objectErr
	m.xrayScroll = snap.scroll
	return true
}

func (m *Model) lookupSchemaWithFallback(schemaPath string) *model.SchemaNode {
	if m.cfg.Schema == nil || schemaPath == "" {
		return nil
	}
	p := model.NormalizePath(schemaPath)
	if n, ok := m.cfg.Schema.Lookup(p); ok {
		return n
	}
	// Walk upward one parent if exact leaf isn't indexed.
	if idx := strings.LastIndexByte(p, '/'); idx > 0 {
		if n, ok := m.cfg.Schema.Lookup(p[:idx]); ok {
			return n
		}
	}
	return nil
}

// inspectChildSchemaPath opens YANG X-Ray for a child node clicked in 1:Context CHILDREN
// and automatically fetches its live datastore value under the active concrete gNMI path.
func (m *Model) inspectChildSchemaPath(child *model.SchemaNode) tea.Cmd {
	if child == nil {
		return nil
	}
	norm := model.NormalizePath(child.Path)
	concretePath := norm

	// Build concrete gNMI path if the child belongs to our current concrete context.
	parentConcrete := strings.TrimSuffix(m.resolved.GNMIPath, "/")
	parentSchema := model.NormalizePath(m.resolved.SchemaPath)
	if parentConcrete != "" && parentConcrete != "/" && strings.HasPrefix(norm, parentSchema+"/") {
		rel := strings.TrimPrefix(norm, parentSchema)
		concretePath = parentConcrete + rel
	} else if parentConcrete == "" || parentConcrete == "/" {
		concretePath = norm
	}

	if !m.hudOpen {
		m.hudOpen = true
		m.applyLayoutResize()
	}
	m.pushXRayHistory(norm, concretePath, "")
	m.activeTab = HUDTabXRay
	m.xrayScroll = 0
	m.xrayDatastore = m.cliCtx.Datastore
	m.xrayTarget = &model.ClickedTarget{
		SchemaPath:        norm,
		ReconstructedPath: concretePath,
		Source:            model.ClickSourceUnknown,
	}
	m.xrayNode = child
	m.xrayStateValue = ""
	m.xrayStateErr = nil
	m.xrayStateLoading = false
	m.xrayPolicy = nil
	m.xrayPolicyLoading = false
	m.xrayPrefixSet = nil
	m.xrayObjectPath = ""
	m.xrayObjectPreview = nil
	m.xrayObjectLoading = false
	m.xrayObjectErr = nil

	if m.dataConnected() && concretePath != "" && concretePath != "/" {
		m.xrayFetchSeq++
		seq := m.xrayFetchSeq
		m.xrayStateLoading = true
		return fetchDatastoreValueCmd(m.cfg.Data, seq, concretePath, m.cliCtx.Datastore)
	}
	return nil
}

// toggleHelp opens or closes the in-HUD F1 Quick Help cheat sheet.
func (m *Model) toggleHelp() {
	if !m.helpOpen {
		if !m.hudOpen {
			m.hudOpen = true
			m.applyLayoutResize()
		}
		m.search.open = false
		m.helpOpen = true
		m.helpScroll = 0
	} else {
		m.helpOpen = false
	}
}

// toggleLiveDock expands or collapses the fixed-height bottom Live Telemetry dock.
func (m *Model) toggleLiveDock() {
	if !m.hudOpen {
		m.hudOpen = true
		m.applyLayoutResize()
	}
	m.liveDockOpen = !m.liveDockOpen
	m.liveDockScroll = 0
}

// chooseDebounceDelay selects a snappy delay when a prompt change or completed keyword
// (trailing space / empty line) occurs, and a calmer delay while actively typing mid-word
// so cruising through multi-segment CLI commands doesn't flash transient HUD layouts.
func (m *Model) chooseDebounceDelay() time.Duration {
	if m.emu == nil {
		return promptChangeDebounceDelay
	}
	lines, cursorRow, _ := extractContextScreenLines(m.emu)
	if cursorRow < 0 || cursorRow >= len(lines) {
		return promptChangeDebounceDelay
	}
	cur := lines[cursorRow]
	if cur == "" {
		return promptChangeDebounceDelay
	}
	// If cursor line has a prompt marker '#' check what comes after it.
	if idx := strings.LastIndexByte(cur, '#'); idx >= 0 {
		after := cur[idx+1:]
		if strings.TrimSpace(after) == "" {
			// Idle at prompt (e.g. just hit Enter or changed context) -> snappy update!
			return promptChangeDebounceDelay
		}
		if strings.HasSuffix(after, " ") {
			// Finished a keyword with a trailing space -> snappy assist!
			return promptChangeDebounceDelay
		}
		// Actively typing mid-word -> calmer debounce to prevent mid-command flashing.
		return typingDebounceDelay
	}
	return promptChangeDebounceDelay
}

// EvaluateContextNow synchronously parses the current VT screen buffer and returns any
// async DataProvider commands (leafref fetches + realtime gNMI Subscribe watch) needed for
// the resolved contextual HUD view.
func (m *Model) EvaluateContextNow() tea.Cmd {
	lines, cursorRow, _ := extractContextScreenLines(m.emu)
	prevView := m.resolved.ViewKind
	prevTarget := m.resolved.LeafRefTarget
	prevSchemaPath := m.resolved.SchemaPath
	prevScopeKey := formatScopeKey(m.resolved.ScopeKeys)
	prevFilter := m.resolved.FilterToken
	prevDirty := m.cliCtx.Dirty

	paneW := 0
	if m.emu != nil {
		paneW = m.emu.Width()
	}
	m.cliCtx = parser.ParsePromptAndLineWithWidth(lines, cursorRow, paneW)

	// Instant post-commit refresh: when the '*' dirty flag clears (Dirty: true -> false),
	// immediately invalidate datastore caches.
	committed := prevDirty && !m.cliCtx.Dirty
	if committed {
		m.invalidateDatastoreCaches()
	}

	m.resolved = resolveActiveContext(m.cliCtx, m.cfg.Schema)

	// Reset selection index when switching to a different contextual view, container, scope, or filter.
	if m.resolved.ViewKind != prevView ||
		m.resolved.LeafRefTarget != prevTarget ||
		m.resolved.SchemaPath != prevSchemaPath ||
		formatScopeKey(m.resolved.ScopeKeys) != prevScopeKey ||
		m.resolved.FilterToken != prevFilter {
		m.selectedIdx = 0
		m.contextScroll = 0
	}

	var cmds []tea.Cmd
	if cmd := m.fetchContextDataCmd(committed); cmd != nil {
		cmds = append(cmds, cmd)
	}
	if cmd := m.syncWatchTarget(); cmd != nil {
		cmds = append(cmds, cmd)
	}
	if len(cmds) == 0 {
		return nil
	}
	if len(cmds) == 1 {
		return cmds[0]
	}
	return tea.Batch(cmds...)
}

func (m *Model) invalidateDatastoreCaches() {
	m.ifacesFetchedAt = time.Time{}
	m.policiesFetchedAt = time.Time{}
	m.genericFetchedAt = time.Time{}
	m.configuredChildrenFetchedAt = time.Time{}
	m.configuredChildrenLoaded = false
	m.configuredChildrenLoading = false
	m.prefixSets = make(map[string]*model.PrefixSetInfo)
	m.prefixSetsLoading = make(map[string]bool)
	if invalidator, ok := m.cfg.Data.(interface{ InvalidateCache() }); ok {
		invalidator.InvalidateCache()
	}
}

func (m *Model) forceRefreshCmd() tea.Cmd {
	m.invalidateDatastoreCaches()
	m.stopWatch()

	var cmds []tea.Cmd
	if cmd := m.EvaluateContextNow(); cmd != nil {
		cmds = append(cmds, cmd)
	}
	if cmd := m.fetchContextDataCmd(true); cmd != nil {
		cmds = append(cmds, cmd)
	}
	// Also refresh active X-Ray live state if viewing X-Ray.
	if m.activeTab == HUDTabXRay && m.xrayTarget != nil && m.dataConnected() {
		m.xrayFetchSeq++
		seq := m.xrayFetchSeq
		if m.xrayTarget.ReconstructedPath != "" && m.xrayTarget.ReconstructedPath != "/" {
			m.xrayStateLoading = true
			cmds = append(cmds, fetchStateValueCmd(m.cfg.Data, seq, m.xrayTarget.ReconstructedPath))
		}
		if m.xrayPolicy != nil {
			m.xrayPolicyLoading = true
			cmds = append(cmds, fetchPolicyDetailCmd(m.cfg.Data, seq, m.xrayPolicy.Name))
		}
		if m.xrayObjectPath != "" {
			m.xrayObjectLoading = true
			cmds = append(cmds, fetchObjectPreviewCmd(m.cfg.Data, seq, m.xrayObjectPath))
		}
	}
	return tea.Batch(cmds...)
}

func (m *Model) fetchContextDataCmd(force bool) tea.Cmd {
	if !m.dataConnected() {
		return nil
	}
	now := time.Now()
	var cmds []tea.Cmd

	switch m.resolved.ViewKind {
	case HUDViewOverview:
		if m.cliCtx.Datastore == model.DatastoreRunning {
			if concrete := m.currentConcreteOverviewPath(); concrete != "" {
				pathChanged := m.configuredChildrenPath != concrete
				stale := !m.configuredChildrenLoaded || now.Sub(m.configuredChildrenFetchedAt) > dataCacheTTL
				if force || pathChanged || (!m.configuredChildrenLoading && stale) {
					if pathChanged {
						m.configuredChildren = nil
						m.configuredChildrenLoaded = false
					}
					m.configuredChildrenPath = concrete
					m.configuredChildrenLoading = true
					m.fetchSeq++
					if cmd := fetchConfiguredChildrenCmd(m.cfg.Data, m.fetchSeq, concrete); cmd != nil {
						cmds = append(cmds, cmd)
					} else {
						m.configuredChildrenLoading = false
					}
				}
			}
		}

	case HUDViewInterfaceLeafRef:
		if force || (!m.ifacesLoading && (len(m.interfaces) == 0 || now.Sub(m.ifacesFetchedAt) > dataCacheTTL)) {
			m.ifacesLoading = true
			m.fetchSeq++
			cmds = append(cmds, fetchInterfacesCmd(m.cfg.Data, m.fetchSeq))
		}

	case HUDViewPolicyLeafRef:
		if force || (!m.policiesLoading && (len(m.policies) == 0 || now.Sub(m.policiesFetchedAt) > dataCacheTTL)) {
			m.policiesLoading = true
			m.fetchSeq++
			cmds = append(cmds, fetchPoliciesCmd(m.cfg.Data, m.fetchSeq))
		} else if cmd := m.fetchPrefixSetsForSelectedPolicy(); cmd != nil {
			cmds = append(cmds, cmd)
		}

	case HUDViewGenericLeafRef:
		target := m.resolved.LeafRefTarget
		scopeKeys := cloneScopeKeys(m.resolved.ScopeKeys)
		if m.cliCtx.Datastore != "" {
			if scopeKeys == nil {
				scopeKeys = make(map[string]string, 1)
			}
			scopeKeys[model.ScopeKeyDatastore] = m.cliCtx.Datastore
		}
		cacheKey := makeGenericLeafRefCacheKey(target, scopeKeys)
		if m.cliCtx.Datastore != "" {
			cacheKey += "|ds=" + m.cliCtx.Datastore
		}
		if target != "" {
			keyChanged := m.genericCacheKey != cacheKey
			stale := now.Sub(m.genericFetchedAt) > dataCacheTTL
			if force || keyChanged || (!m.genericLoading && stale) {
				if keyChanged {
					m.genericItems = nil
					m.genericErr = nil
				}
				m.genericLoading = true
				m.genericTarget = target
				m.genericCacheKey = cacheKey
				m.fetchSeq++
				cmds = append(cmds, fetchGenericLeafRefCmd(m.cfg.Data, m.fetchSeq, target, scopeKeys, cacheKey))
			}
		}
	}

	return tea.Batch(cmds...)
}

// currentConcreteOverviewPath returns the concrete gNMI path suitable for querying
// direct configured children in running mode (e.g. "/", "/interface[name=ethernet-1/1]",
// "/network-instance[name=default]/protocols"), or "" if the current overview node is
// a leaf or an unkeyed list.
func (m *Model) currentConcreteOverviewPath() string {
	if m.resolved.Node != nil && m.resolved.Node.IsLeaf() {
		return ""
	}
	concrete := strings.TrimSpace(m.resolved.GNMIPath)
	if concrete == "" {
		concrete = "/"
	}
	if concrete != "/" {
		concrete = strings.TrimRight(concrete, "/")
	}
	if m.resolved.Node != nil && m.resolved.Node.IsList() && !strings.HasSuffix(concrete, "]") {
		return ""
	}
	return concrete
}

func (m *Model) fetchPrefixSetsForSelectedPolicy() tea.Cmd {
	pols := m.visiblePolicies()
	if len(pols) == 0 {
		return nil
	}
	idx := clampIndex(m.selectedIdx, len(pols))
	return m.fetchPrefixSetsForPolicy(&pols[idx])
}

func (m *Model) fetchPrefixSetsForPolicy(pol *model.RoutingPolicyInfo) tea.Cmd {
	if pol == nil || !m.dataConnected() {
		return nil
	}
	var cmds []tea.Cmd
	for _, st := range pol.Statements {
		psName := st.Match.PrefixSet
		if psName == "" {
			continue
		}
		if _, cached := m.prefixSets[psName]; cached {
			continue
		}
		if m.prefixSetsLoading[psName] {
			continue
		}
		m.prefixSetsLoading[psName] = true
		cmds = append(cmds, fetchPrefixSetCmd(m.cfg.Data, psName))
	}
	return tea.Batch(cmds...)
}

func (m *Model) copyCurrentGNMIPathCmd() tea.Cmd {
	var path string
	if m.activeTab == HUDTabXRay && (m.xrayTarget != nil || m.xrayNode != nil) {
		path = buildGNMIPathForTarget(m.xrayTarget, m.xrayNode, m.cfg.Schema)
	} else {
		path = m.resolved.GNMIPath
	}
	return m.copyGNMIPathCmd(path)
}

func (m *Model) copyGNMIPathCmd(path string) tea.Cmd {
	if path == "" {
		return nil
	}
	seq := formatOSC52(path)
	writer := m.writeClipboard
	return func() tea.Msg {
		var err error
		if writer != nil {
			err = writer(seq)
		}
		return clipboardStatusMsg{text: "Copied gNMI", err: err}
	}
}

func (m *Model) toggleHUD() {
	m.hudOpen = !m.hudOpen
	if !m.hudOpen {
		m.focus = FocusCLI
		m.draggingDivider = false
		m.stopWatch()
	}
	m.applyLayoutResize()
}

func (m *Model) applyLayoutResize() {
	m.layout = computeLayoutWithOverride(m.width, m.height, m.hudOpen, m.hudWidthOverride)
	if !m.layout.ShowHUD {
		m.focus = FocusCLI
		m.draggingDivider = false
		m.stopWatch()
	}
	if m.emu != nil {
		m.emu.Resize(m.layout.LeftW, m.layout.BodyH)
	}
	if m.resizePTY != nil {
		_ = m.resizePTY(m.layout.LeftW, m.layout.BodyH)
	}
}

func (m *Model) injectIntoPTY(s string) {
	if s == "" || m.writeInput == nil {
		return
	}
	_ = m.writeInput([]byte(s))
}

// injectCandidateCompletion completes a HUD-selected candidate (via click, Alt+1..9, or Enter)
// cleanly against whatever partial token is currently at the CLI cursor:
//   - If a trailing space is present (or line is empty): inserts "val ".
//   - If the user already typed a case-sensitive prefix of val (e.g. "/ interface ether" -> "ethernet-1/3"):
//     inserts only the remaining suffix ("net-1/3 ").
//   - If the user typed a case-insensitive or substring filter (e.g. "import-policy sp" -> "IMPORT-SPINE"
//     or "/ interface 1/3" -> "ethernet-1/3"): erases the partial token with DEL (\x7f) and inserts "val ".
//   - If the cursor sits immediately after a schema keyword without a trailing space: prepends a space.
func (m *Model) injectCandidateCompletion(val string) {
	if val == "" {
		return
	}
	ctx := m.cliCtx
	res := m.resolved
	if m.emu != nil {
		lines, cursorRow, _ := extractContextScreenLines(m.emu)
		liveCtx := parser.ParsePromptAndLineWithWidth(lines, cursorRow, m.emu.Width())
		if liveCtx.Datastore != "" || len(liveCtx.Tokens) > 0 || liveCtx.CurrentToken != "" {
			ctx = liveCtx
			res = resolveActiveContext(liveCtx, m.cfg.Schema)
		}
	}

	if !ctx.TrailingSpace && ctx.CurrentToken != "" {
		partial := res.FilterToken
		if partial == "" && m.activeTab == HUDTabXRay &&
			strings.HasPrefix(strings.ToLower(val), strings.ToLower(ctx.CurrentToken)) {
			partial = ctx.CurrentToken
		}
		if partial != "" {
			if strings.HasPrefix(val, partial) {
				m.injectIntoPTY(val[len(partial):] + " ")
				return
			}
			delCount := utf8.RuneCountInString(partial)
			m.injectIntoPTY(strings.Repeat("\x7f", delCount) + val + " ")
			return
		}
		m.injectIntoPTY(" " + val + " ")
		return
	}

	m.injectIntoPTY(val + " ")
}

func (m *Model) dataConnected() bool {
	return m.cfg.Data != nil && m.cfg.Data.Connected()
}

func (m *Model) visibleSubinterfaces() []model.SubinterfaceInfo {
	return flattenSubinterfaces(m.interfaces, m.resolved.FilterToken)
}

func (m *Model) visiblePolicies() []model.RoutingPolicyInfo {
	return filterPolicies(m.policies, m.resolved.FilterToken)
}

func (m *Model) visibleGenericCandidates() []model.LeafRefCandidate {
	return filterGenericCandidates(m.genericItems, m.resolved.FilterToken)
}

func (m *Model) visibleEnumOptions() []string {
	n := m.resolved.EnumNode
	if n == nil {
		n = m.resolved.Node
	}
	if n == nil {
		return nil
	}
	filter := strings.ToLower(strings.TrimSpace(m.resolved.FilterToken))
	if len(n.Enums) > 0 {
		out := make([]string, 0, len(n.Enums))
		for _, e := range n.Enums {
			if filter == "" || strings.Contains(strings.ToLower(e), filter) {
				out = append(out, e)
			}
		}
		return out
	}
	if n.Default != "" {
		if filter == "" || strings.Contains(strings.ToLower(n.Default), filter) {
			return []string{n.Default}
		}
	}
	return nil
}

func (m *Model) visibleOverviewChildren() []*model.SchemaNode {
	out, _ := m.visibleOverviewChildrenWithHiddenCount()
	return out
}

// visibleOverviewChildrenWithHiddenCount returns the children to display in Context Overview
// plus the count of hidden RO (state-only) children when filtering in running/candidate modes.
func (m *Model) visibleOverviewChildrenWithHiddenCount() ([]*model.SchemaNode, int) {
	if m.cfg.Schema == nil {
		return nil, 0
	}
	path := m.resolved.SchemaPath
	if path == "" {
		path = "/"
	}
	children := m.cfg.Schema.Children(path)
	if len(children) == 0 {
		return nil, 0
	}

	stateMode := m.cliCtx.Datastore == model.DatastoreState
	filterRO := !stateMode && !m.showAllSchemaNodes &&
		(m.cliCtx.Datastore == model.DatastoreRunning || m.cliCtx.Datastore == model.DatastoreCandidate)

	childFilter := ""
	if m.resolved.ViewKind == HUDViewOverview {
		childFilter = strings.ToLower(strings.TrimSpace(m.resolved.FilterToken))
	}

	out := make([]*model.SchemaNode, 0, len(children))
	hiddenRO := 0
	for _, ch := range children {
		if ch == nil {
			continue
		}
		if childFilter != "" && !strings.HasPrefix(strings.ToLower(ch.Name), childFilter) {
			continue
		}
		if filterRO && !ch.Config {
			hiddenRO++
			continue
		}
		out = append(out, ch)
	}
	sort.Slice(out, func(i, j int) bool {
		if stateMode && out[i].Config != out[j].Config {
			// In state mode, surface RO operational state leaves first.
			return !out[i].Config
		}
		return out[i].Name < out[j].Name
	})
	return out, hiddenRO
}

func (m *Model) findSubinterfaceByName(name string) *model.SubinterfaceInfo {
	for i := range m.interfaces {
		for j := range m.interfaces[i].Subinterfaces {
			if m.interfaces[i].Subinterfaces[j].Name == name {
				s := m.interfaces[i].Subinterfaces[j]
				return &s
			}
		}
	}
	return nil
}

func (m *Model) candidateValueAt(idx int) (string, bool) {
	if idx < 0 {
		return "", false
	}
	switch m.resolved.ViewKind {
	case HUDViewInterfaceLeafRef:
		subs := m.visibleSubinterfaces()
		if idx < len(subs) {
			return subs[idx].Name, true
		}
	case HUDViewPolicyLeafRef:
		pols := m.visiblePolicies()
		if idx < len(pols) {
			return pols[idx].Name, true
		}
	case HUDViewGenericLeafRef:
		items := m.visibleGenericCandidates()
		if idx < len(items) {
			return items[idx].Value, true
		}
	case HUDViewEnumOrConstraint:
		opts := m.visibleEnumOptions()
		if idx < len(opts) {
			return opts[idx], true
		}
	case HUDViewOverview:
		if m.resolved.FilterToken != "" {
			children := m.visibleOverviewChildren()
			if idx < len(children) {
				return children[idx].Name, true
			}
		}
	}
	return "", false
}

func (m *Model) currentListCount() int {
	switch m.resolved.ViewKind {
	case HUDViewInterfaceLeafRef:
		return len(m.visibleSubinterfaces())
	case HUDViewPolicyLeafRef:
		return len(m.visiblePolicies())
	case HUDViewGenericLeafRef:
		return len(m.visibleGenericCandidates())
	case HUDViewEnumOrConstraint:
		return len(m.visibleEnumOptions())
	default:
		return len(m.visibleOverviewChildren())
	}
}

func (m *Model) activeAssistHintCount() int {
	switch m.resolved.ViewKind {
	case HUDViewInterfaceLeafRef:
		return len(m.visibleSubinterfaces())
	case HUDViewPolicyLeafRef:
		return len(m.visiblePolicies())
	case HUDViewGenericLeafRef:
		return len(m.visibleGenericCandidates())
	case HUDViewEnumOrConstraint:
		return len(m.visibleEnumOptions())
	default:
		return 0
	}
}

func (m *Model) currentScrollOffset() int {
	if m.helpOpen {
		return m.helpScroll
	}
	if m.activeTab == HUDTabXRay {
		return m.xrayScroll
	}
	return m.contextScroll
}

func (m *Model) setCurrentScrollOffset(v int) {
	if m.helpOpen {
		m.helpScroll = v
		return
	}
	if m.activeTab == HUDTabXRay {
		m.xrayScroll = v
	} else {
		m.contextScroll = v
	}
}

// Exported accessors and test helpers.

// Layout returns the currently computed terminal pane layout.
func (m *Model) Layout() Layout { return m.layout }

// HUDOpen reports whether the right HUD panel is currently expanded.
func (m *Model) HUDOpen() bool { return m.hudOpen }

// LiveDockOpen reports whether the bottom Live Telemetry dock is expanded.
func (m *Model) LiveDockOpen() bool { return m.liveDockOpen }

// HelpOpen reports whether the F1 quick help overlay is currently open.
func (m *Model) HelpOpen() bool { return m.helpOpen }

// Focus returns which pane currently holds keyboard focus.
func (m *Model) Focus() FocusPane { return m.focus }

// ActiveTab returns the currently selected right HUD tab.
func (m *Model) ActiveTab() HUDTab { return m.activeTab }

// ActiveView returns the currently active contextual view kind.
func (m *Model) ActiveView() HUDViewKind { return m.resolved.ViewKind }

// MouseEnabled reports whether terminal mouse capture is currently enabled.
func (m *Model) MouseEnabled() bool { return m.mouseEnabled }

// CLIContext returns the latest parsed SR Linux CLIContext.
func (m *Model) CLIContext() model.CLIContext { return m.cliCtx }

// XRayTarget returns the most recently inspected ClickedTarget, if any.
func (m *Model) XRayTarget() *model.ClickedTarget { return m.xrayTarget }

// XRayNode returns the SchemaNode currently displayed in YANG X-Ray, if any.
func (m *Model) XRayNode() *model.SchemaNode { return m.xrayNode }

// XRayHistoryLen returns the current depth of the YANG X-Ray Back history stack.
func (m *Model) XRayHistoryLen() int { return len(m.xrayHistory) }

// AuthModalOpen reports whether the F4 gNMI authentication modal is currently open.
func (m *Model) AuthModalOpen() bool { return m.authModal.open }

// ActiveWatchTarget returns the currently active realtime gNMI Subscribe WatchTarget.
func (m *Model) ActiveWatchTarget() model.WatchTarget { return m.activeWatchTarget }

// LiveInterface returns the latest realtime LiveInterfaceState snapshot, if any.
func (m *Model) LiveInterface() *model.LiveInterfaceState { return m.liveInterface }

// LiveBGP returns the latest realtime LiveBGPState snapshot, if any.
func (m *Model) LiveBGP() *model.LiveBGPState { return m.liveBGP }

// LiveNetworkInstance returns the latest realtime LiveNetworkInstanceState snapshot, if any.
func (m *Model) LiveNetworkInstance() *model.LiveNetworkInstanceState { return m.liveNI }

// LiveOSPF returns the latest realtime LiveOSPFState snapshot, if any.
func (m *Model) LiveOSPF() *model.LiveOSPFState { return m.liveOSPF }

// LiveISIS returns the latest realtime LiveISISState snapshot, if any.
func (m *Model) LiveISIS() *model.LiveISISState { return m.liveISIS }

// LiveVXLAN returns the latest realtime LiveVXLANState snapshot, if any.
func (m *Model) LiveVXLAN() *model.LiveVXLANState { return m.liveVXLAN }

// ShowAllSchemaNodes reports whether RO state-only children are shown in running/candidate modes.
func (m *Model) ShowAllSchemaNodes() bool { return m.showAllSchemaNodes }

// SearchOpen reports whether the instant YANG schema search view is currently open.
func (m *Model) SearchOpen() bool { return m.search.open }

// HUDWidthOverride returns the active user-resized HUD width override (0 = auto 38%).
func (m *Model) HUDWidthOverride() int { return m.hudWidthOverride }

// FeedVTOutput writes terminal output directly into the VT100 emulator (useful for tests).
func (m *Model) FeedVTOutput(data []byte) {
	if m.emu != nil && len(data) > 0 {
		_, _ = m.emu.Write(data)
	}
}

// SetInputWriter installs a custom writer for bytes forwarded/injected into the child PTY.
func (m *Model) SetInputWriter(fn func([]byte) error) {
	m.writeInput = fn
}

// SetClipboardWriter installs a custom writer for OSC 52 clipboard escape sequences.
func (m *Model) SetClipboardWriter(fn func(string) error) {
	m.writeClipboard = fn
}
