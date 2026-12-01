package tui

import (
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/x/ansi"

	"srl-hud/internal/model"
)

func TestParseTermGraphicsProbe(t *testing.T) {
	noEnv := func(string) string { return "" }

	tests := []struct {
		name string
		resp string
		env  map[string]string
		want PatchyRenderMode
	}{
		{
			name: "kitty over ssh via XTVERSION",
			resp: "\x1b_Gi=31;OK\x1b\\\x1bP>|kitty(0.36.4)\x1b\\\x1b[?62;c",
			want: PatchyRenderKitty,
		},
		{
			name: "ghostty over ssh via XTVERSION",
			resp: "\x1b_Gi=31;OK\x1b\\\x1bP>|ghostty 1.1.2\x1b\\\x1b[?62;22c",
			want: PatchyRenderKitty,
		},
		{
			name: "kitty via env hint without XTVERSION",
			resp: "\x1b_Gi=31;OK\x1b\\\x1b[?62;c",
			env:  map[string]string{"KITTY_WINDOW_ID": "1"},
			want: PatchyRenderKitty,
		},
		{
			name: "muxus or any terminal answering kitty OK -> kitty graphics",
			resp: "\x1b_Gi=31;OK\x1b\\\x1b[?62;22c",
			want: PatchyRenderKitty,
		},
		{
			name: "wezterm answering kitty OK -> kitty graphics",
			resp: "\x1b_Gi=31;OK\x1b\\\x1bP>|WezTerm 20240203\x1b\\\x1b[?65;4;6c",
			want: PatchyRenderKitty,
		},
		{
			name: "iterm2 without kitty graphics -> halfblock fallback",
			resp: "\x1bP>|iTerm2 3.5.0\x1b\\\x1b[?1;2c",
			want: PatchyRenderHalfBlock,
		},
		{
			name: "empty probe response -> halfblock fallback",
			resp: "",
			want: PatchyRenderHalfBlock,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			envFn := noEnv
			if tc.env != nil {
				envFn = func(k string) string { return tc.env[k] }
			}
			got := parseTermGraphicsProbe(tc.resp, envFn)
			if got != tc.want {
				t.Fatalf("parseTermGraphicsProbe() = %v, want %v", got, tc.want)
			}
		})
	}

	if !hasDA1Response([]byte("\x1b_Gi=31;OK\x1b\\\x1b[?62;22c")) {
		t.Fatalf("expected hasDA1Response to detect DA1 reply")
	}
	if hasDA1Response([]byte("\x1b_Gi=31;OK\x1b\\")) {
		t.Fatalf("did not expect hasDA1Response without DA1 reply")
	}
}

func TestPatchyContextMessages(t *testing.T) {
	cases := []struct {
		name       string
		datastore  string
		pwc        string
		schema     string
		wantPrefix string
		wantSub    string
	}{
		{
			name:       "bgp candidate",
			datastore:  model.DatastoreCandidate,
			pwc:        "network-instance default protocols bgp",
			schema:     "/network-instance/protocols/bgp",
			wantPrefix: "It looks like you're trying to configure ",
			wantSub:    "BGP peering",
		},
		{
			name:       "bgp state",
			datastore:  model.DatastoreState,
			pwc:        "network-instance default protocols bgp",
			schema:     "/network-instance/protocols/bgp",
			wantPrefix: "Looks like you're working on ",
			wantSub:    "BGP peering",
		},
		{
			name:       "specific interface running",
			datastore:  model.DatastoreRunning,
			pwc:        "interface ethernet-1/1",
			schema:     "/interface",
			wantPrefix: "Looks like you're working on ",
			wantSub:    "interface ethernet-1/1",
		},
		{
			name:       "subinterface ipv4 candidate",
			datastore:  model.DatastoreCandidate,
			pwc:        "interface ethernet-1/1 subinterface 0 ipv4",
			schema:     "/interface/subinterface/ipv4",
			wantPrefix: "It looks like you're trying to configure ",
			wantSub:    "IPv4 on a subinterface",
		},
		{
			name:       "ospf running",
			datastore:  model.DatastoreRunning,
			pwc:        "network-instance default protocols ospf",
			schema:     "/network-instance/protocols/ospf",
			wantPrefix: "Looks like you're working on ",
			wantSub:    "OSPF routing",
		},
		{
			name:       "routing policy candidate",
			datastore:  model.DatastoreCandidate,
			pwc:        "routing-policy policy IMPORT-SPINE",
			schema:     "/routing-policy/policy",
			wantPrefix: "It looks like you're trying to configure ",
			wantSub:    "a routing policy",
		},
		{
			name:       "root candidate",
			datastore:  model.DatastoreCandidate,
			pwc:        "",
			schema:     "/",
			wantPrefix: "It looks like you're trying to configure ",
			wantSub:    "SR Linux",
		},
		{
			name:       "root state",
			datastore:  model.DatastoreState,
			pwc:        "",
			schema:     "/",
			wantPrefix: "Looks like you're working on ",
			wantSub:    "operational state",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			segs := strings.Fields(tc.pwc)
			msg := buildPatchyMessage(
				model.CLIContext{Datastore: tc.datastore, PromptPath: segs, ActivePath: segs},
				resolvedContext{SchemaPath: tc.schema},
			)
			if !strings.HasPrefix(msg, tc.wantPrefix) || !strings.HasSuffix(msg, ". Would you like some help?") {
				t.Fatalf("unexpected Patchy phrasing: %q (want prefix %q)", msg, tc.wantPrefix)
			}
			if !strings.Contains(msg, tc.wantSub) {
				t.Fatalf("expected %q to contain %q", msg, tc.wantSub)
			}
		})
	}
}

func TestPatchyDoubleSpaceTriggerJumpAnimationsAndDismiss(t *testing.T) {
	m, err := NewModel(Config{
		Schema:           newMockSchema(),
		InitialHUDOpen:   true,
		ColorMode:        "truecolor",
		PatchyRenderMode: PatchyRenderHalfBlock,
	})
	if err != nil {
		t.Fatalf("NewModel: %v", err)
	}
	m.SetInputWriter(func([]byte) error { return nil })
	m.FeedVTOutput([]byte("--{ + candidate shared default }--[ network-instance default protocols bgp ]--\r\nA:leaf1# "))
	m.EvaluateContextNow()

	// Single space must NOT trigger Patchy.
	_, cmd := m.Update(tea.KeyMsg{Type: tea.KeySpace})
	if m.PatchyVisible() || cmd != nil {
		t.Fatalf("single space should not trigger Patchy")
	}

	// Second consecutive space triggers Patchy jump-up animation!
	_, cmd = m.Update(tea.KeyMsg{Type: tea.KeySpace})
	if !m.PatchyVisible() || m.patchy.phase != patchyPhaseEntering || cmd == nil {
		t.Fatalf("double space should start Patchy enter animation (visible=%v phase=%v cmd=%v)",
			m.PatchyVisible(), m.patchy.phase, cmd != nil)
	}
	if !strings.HasPrefix(m.PatchyMessage(), patchyIntroText+"\n\n") {
		t.Fatalf("expected first Patchy pop-up to include intro, got %q", m.PatchyMessage())
	}
	if !strings.Contains(m.PatchyMessage(), "configure BGP peering") {
		t.Fatalf("expected BGP context message, got %q", m.PatchyMessage())
	}

	// Step through jump-up animation and verify overshoot hop (dy < 0) before landing at dy = 0.
	sawPositive := false
	sawOvershoot := false
	for i := 0; i < 20 && m.patchy.phase == patchyPhaseEntering; i++ {
		dy := m.patchy.currentOffsetY()
		if dy > 0 {
			sawPositive = true
		}
		if dy < 0 {
			sawOvershoot = true
		}
		_, _ = m.Update(patchyTickMsg{seq: m.patchy.animSeq})
	}
	if !sawPositive || !sawOvershoot {
		t.Fatalf("expected jump-up to rise from bottom (dy>0) and overshoot hop (dy<0); sawPos=%v sawOver=%v", sawPositive, sawOvershoot)
	}
	if m.patchy.phase != patchyPhaseVisible || m.patchy.currentOffsetY() != 0 || !m.patchy.showBubble() {
		t.Fatalf("expected Patchy landed and showing bubble (phase=%v dy=%d bubble=%v)",
			m.patchy.phase, m.patchy.currentOffsetY(), m.patchy.showBubble())
	}

	// Typing extra characters after double-space: backspacing them does NOT dismiss Patchy
	// until the second space itself is erased.
	_, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'a'}})
	_, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'b'}})
	_, _ = m.Update(tea.KeyMsg{Type: tea.KeyBackspace})
	_, _ = m.Update(tea.KeyMsg{Type: tea.KeyBackspace})
	if m.patchy.phase != patchyPhaseVisible {
		t.Fatalf("Patchy should remain visible until the second space is erased (phase=%v)", m.patchy.phase)
	}

	// Next backspace erases the second space -> starts jump-down exit animation!
	_, cmd = m.Update(tea.KeyMsg{Type: tea.KeyBackspace})
	if m.patchy.phase != patchyPhaseExiting || cmd == nil || m.patchy.showBubble() {
		t.Fatalf("erasing second space should start exit animation and hide bubble (phase=%v bubble=%v)",
			m.patchy.phase, m.patchy.showBubble())
	}

	// Re-pressing space immediately (since first space is still on line!) reverses mid-exit back into entering,
	// and subsequent pop-ups in the same session omit the first-time introduction.
	_, cmd = m.Update(tea.KeyMsg{Type: tea.KeySpace})
	if m.patchy.phase != patchyPhaseEntering || cmd == nil {
		t.Fatalf("re-typing second space mid-exit should smoothly re-enter Patchy (phase=%v)", m.patchy.phase)
	}
	if strings.Contains(m.PatchyMessage(), patchyIntroText) {
		t.Fatalf("expected subsequent Patchy pop-up to omit intro, got %q", m.PatchyMessage())
	}
	for i := 0; i < 20 && m.patchy.phase == patchyPhaseEntering; i++ {
		_, _ = m.Update(patchyTickMsg{seq: m.patchy.animSeq})
	}

	// Pressing Enter immediately triggers cartoon hop-and-dive exit through the bottom.
	_, cmd = m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if m.patchy.phase != patchyPhaseExiting || cmd == nil {
		t.Fatalf("pressing Enter should start exit animation (phase=%v)", m.patchy.phase)
	}
	sawExitHop := false
	sawExitDive := false
	for i := 0; i < 20 && m.patchy.phase == patchyPhaseExiting; i++ {
		dy := m.patchy.currentOffsetY()
		if dy < 0 {
			sawExitHop = true
		}
		if dy > 0 {
			sawExitDive = true
		}
		_, _ = m.Update(patchyTickMsg{seq: m.patchy.animSeq})
	}
	if !sawExitHop || !sawExitDive {
		t.Fatalf("expected jump-down exit to hop up (dy<0) then dive below bottom (dy>0); hop=%v dive=%v", sawExitHop, sawExitDive)
	}
	if m.PatchyVisible() || m.patchy.phase != patchyPhaseHidden {
		t.Fatalf("expected Patchy completely hidden after exit animation (phase=%v)", m.patchy.phase)
	}
}

func TestPatchyOverlayRenderingModesAndLayoutIntegrity(t *testing.T) {
	modes := []struct {
		name      string
		colorMode string
		render    PatchyRenderMode
		wantToken string
	}{
		{
			name:      "halfblock truecolor",
			colorMode: "truecolor",
			render:    PatchyRenderHalfBlock,
			wantToken: "▀",
		},
		{
			name:      "kitty transmit+display",
			colorMode: "truecolor",
			render:    PatchyRenderKitty,
			wantToken: "\x1b_Ga=T,f=100,t=d,i=",
		},
		{
			name:      "ascii no-color fallback",
			colorMode: "none",
			render:    PatchyRenderASCII,
			wantToken: "(o)(o)",
		},
	}

	// Verify Kitty slice & delete sequences are well-formed.
	txFull := getKittyPatchySliceSequence(patchyKittyImageID1, patchySpriteRows)
	if !strings.HasPrefix(txFull, "\x1b_Ga=T,f=100,t=d,i=42,c=17,r=12,C=1,q=2") || !strings.HasSuffix(txFull, "\x1b\\") {
		t.Fatalf("unexpected kitty full slice sequence prefix/suffix")
	}
	txHalf := getKittyPatchySliceSequence(patchyKittyImageID2, 6)
	if !strings.HasPrefix(txHalf, "\x1b_Ga=T,f=100,t=d,i=43,c=17,r=6,C=1,q=2") || !strings.HasSuffix(txHalf, "\x1b\\") {
		t.Fatalf("unexpected kitty half slice sequence prefix/suffix")
	}
	if delData := kittyDeletePatchyDataSequence(); delData != "\x1b_Ga=d,d=I,i=42,q=2\x1b\\\x1b_Ga=d,d=I,i=43,q=2\x1b\\" {
		t.Fatalf("unexpected kitty delete data sequence: %q", delData)
	}

	for _, tc := range modes {
		t.Run(tc.name, func(t *testing.T) {
			m, err := NewModel(Config{
				Schema:           newMockSchema(),
				InitialHUDOpen:   true,
				ColorMode:        tc.colorMode,
				PatchyRenderMode: tc.render,
			})
			if err != nil {
				t.Fatalf("NewModel: %v", err)
			}
			m.SetInputWriter(func([]byte) error { return nil })
			m.FeedVTOutput([]byte("--{ running }--[ interface ethernet-1/1 ]--\r\nA:leaf1# "))
			m.EvaluateContextNow()

			// Double space and settle animation to full visibility.
			_, _ = m.Update(tea.KeyMsg{Type: tea.KeySpace})
			_, _ = m.Update(tea.KeyMsg{Type: tea.KeySpace})
			for i := 0; i < 20 && m.patchy.phase == patchyPhaseEntering; i++ {
				_, _ = m.Update(patchyTickMsg{seq: m.patchy.animSeq})
			}

			view := m.View()
			if !strings.Contains(view, tc.wantToken) {
				t.Fatalf("expected rendered view in %s mode to contain %q", tc.name, tc.wantToken)
			}
			plain := ansi.Strip(view)
			if !strings.Contains(plain, "Hi, I'm Patchy") ||
				!strings.Contains(plain, "Looks like you're working on") ||
				!strings.Contains(plain, "Would") ||
				!strings.Contains(plain, "some help?") {
				t.Fatalf("expected speech bubble intro + context text in view, got:\n%s", plain)
			}
			if !strings.Contains(plain, "A:leaf1#") {
				t.Fatalf("expected underlying CLI prompt to remain visible alongside Patchy")
			}

			// Verify every single body line preserves exact terminal width (never shifts HUD divider).
			lines := strings.Split(view, "\n")
			if len(lines) != m.Layout().TotalH {
				t.Fatalf("expected %d rows, got %d", m.Layout().TotalH, len(lines))
			}
			for y := 0; y < m.Layout().TotalH; y++ {
				w := ansi.StringWidth(lines[y])
				if w != m.Layout().TotalW {
					t.Fatalf("row %d width = %d, want %d (line=%q)", y, w, m.Layout().TotalW, ansi.Strip(lines[y]))
				}
			}

			// For Kitty mode, verify:
			//  1. On landing, Patchy stays visible with full r=12 slice and no trailing tick.
			//  2. On exit hop (dy=-2), vacated bottom row forces repaint while new image ID is drawn first.
			//  3. After exit completes, entire Patchy band forces repaint and both IDs (42 & 43) are deleted.
			if tc.render == PatchyRenderKitty {
				if !strings.Contains(view, ",c=17,r=12,C=1,q=2") {
					t.Fatalf("expected full 17x12 Kitty image on landed frame")
				}
				beforeRow := lines[m.Layout().BodyH-1]
				_, _ = m.Update(tea.KeyMsg{Type: tea.KeyEnter})
				exitFrameView := m.View()
				exitFrameLines := strings.Split(exitFrameView, "\n")
				if exitFrameLines[m.Layout().BodyH-1] == beforeRow {
					t.Fatalf("expected vacated bottom row to force repaint on exit hop in Kitty mode")
				}
				// Verify new image a=T is emitted BEFORE deleting previous image ID.
				txIdx := strings.Index(exitFrameView, "\x1b_Ga=T,f=100")
				delIdx := strings.Index(exitFrameView, "\x1b_Ga=d,d=I,i=")
				if txIdx < 0 || delIdx < 0 || txIdx > delIdx {
					t.Fatalf("expected new a=T before old a=d on double-buffered animation frame (tx=%d del=%d)", txIdx, delIdx)
				}
				for i := 0; i < 20 && m.patchy.phase == patchyPhaseExiting; i++ {
					_, _ = m.Update(patchyTickMsg{seq: m.patchy.animSeq})
				}
				afterHide := m.View()
				if !strings.Contains(afterHide, kittyDeletePatchyDataSequence()) {
					t.Fatalf("expected Kitty delete sequence for both double-buffered IDs after Patchy exits")
				}
				if strings.Contains(afterHide, "\x1b_Ga=T,f=100") {
					t.Fatalf("did not expect Kitty transmit+display sequence once Patchy is hidden")
				}
			}
		})
	}
}

func TestPatchyRequiresActiveHUD(t *testing.T) {
	m, err := NewModel(Config{
		Schema:           newMockSchema(),
		InitialHUDOpen:   false,
		ColorMode:        "truecolor",
		PatchyRenderMode: PatchyRenderKitty,
	})
	if err != nil {
		t.Fatalf("NewModel: %v", err)
	}
	m.SetInputWriter(func([]byte) error { return nil })

	// With HUD closed, double-Space must NOT trigger Patchy.
	_, _ = m.Update(tea.KeyMsg{Type: tea.KeySpace})
	_, _ = m.Update(tea.KeyMsg{Type: tea.KeySpace})
	if m.PatchyVisible() {
		t.Fatalf("Patchy should not appear when HUD is closed")
	}

	// Open HUD via F2 -> double-Space triggers Patchy.
	_, _ = m.Update(tea.KeyMsg{Type: tea.KeyF2})
	_, _ = m.Update(tea.KeyMsg{Type: tea.KeySpace})
	_, _ = m.Update(tea.KeyMsg{Type: tea.KeySpace})
	if !m.PatchyVisible() {
		t.Fatalf("Patchy should appear when HUD is open")
	}

	// Closing HUD via F2 immediately dismisses Patchy and schedules Kitty cleanup.
	_, _ = m.Update(tea.KeyMsg{Type: tea.KeyF2})
	if m.PatchyVisible() {
		t.Fatalf("closing HUD via F2 should immediately hide Patchy")
	}
	if !strings.Contains(m.View(), kittyDeletePatchyDataSequence()) {
		t.Fatalf("closing HUD should emit Kitty delete sequence to clear Patchy")
	}
}

func TestPatchyKittyRefreshesOnLiveTelemetryUpdate(t *testing.T) {
	m, err := NewModel(Config{
		Schema:           newMockSchema(),
		InitialHUDOpen:   true,
		ColorMode:        "truecolor",
		PatchyRenderMode: PatchyRenderKitty,
	})
	if err != nil {
		t.Fatalf("NewModel: %v", err)
	}
	m.SetInputWriter(func([]byte) error { return nil })

	// Trigger Patchy and land him on screen.
	_, _ = m.Update(tea.KeyMsg{Type: tea.KeySpace})
	_, _ = m.Update(tea.KeyMsg{Type: tea.KeySpace})
	for i := 0; i < 20 && m.patchy.phase == patchyPhaseEntering; i++ {
		_, _ = m.Update(patchyTickMsg{seq: m.patchy.animSeq})
	}
	if m.patchy.phase != patchyPhaseVisible {
		t.Fatalf("expected Patchy landed in visible phase, got %v", m.patchy.phase)
	}

	viewBefore := m.View()
	linesBefore := strings.Split(viewBefore, "\n")
	footerBefore := linesBefore[len(linesBefore)-1]
	idBefore := m.patchy.kittyCurID

	// Simulate a realtime gNMI Live Telemetry update (e.g. RX/TX counters refreshing on the right pane).
	_, _ = m.Update(watchUpdateMsg{
		seq: m.watchSeq,
		update: model.LiveUpdate{
			Target: model.WatchTarget{Kind: model.WatchInterface, InterfaceName: "ethernet-1/1"},
			Interface: &model.LiveInterfaceState{
				Name:      "ethernet-1/1",
				OperState: "up",
				InOctets:  123456,
				OutOctets: 654321,
			},
		},
	})

	if m.patchy.kittyCurID == idBefore {
		t.Fatalf("expected watchUpdateMsg while landed to swap double-buffer Kitty image ID (stayed %d)", idBefore)
	}
	viewAfter := m.View()
	linesAfter := strings.Split(viewAfter, "\n")
	footerAfter := linesAfter[len(linesAfter)-1]
	if footerAfter == footerBefore {
		t.Fatalf("expected footer line with Kitty a=T sequence to change on watchUpdateMsg so Bubble Tea repaints Patchy after RX/TX row update")
	}
}
