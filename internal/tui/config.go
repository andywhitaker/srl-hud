package tui

import (
	"fmt"
	"os"
	"strings"

	"github.com/charmbracelet/colorprofile"
	"github.com/muesli/termenv"

	"srl-hud/internal/model"
)

// DefaultCommand is the default child CLI command spawned in the PTY.
const DefaultCommand = "/usr/local/bin/sr_cli"

// Config configures the srl-hud Bubble Tea TUI application.
type Config struct {
	// Command is the argv of the wrapped CLI process (defaults to ["/usr/local/bin/sr_cli"]).
	Command []string

	// Schema provides compiled SR Linux YANG schema lookups. May be nil (graceful degradation).
	Schema model.SchemaIndex

	// Data provides live SR Linux config/state queries. May be nil (YANG-only mode).
	Data model.DataProvider

	// ConnectFunc establishes an authenticated gNMI DataProvider using in-memory credentials
	// submitted via the F6 login modal. May be nil if interactive auth is unavailable.
	ConnectFunc func(username, password string) (model.DataProvider, error)

	// DefaultUsername optionally pre-fills the username field in the F6 login modal
	// (e.g. from --user, SRL_HUD_USER, or GNMI_USER). Passwords are never pre-filled.
	DefaultUsername string

	// InitialHUDOpen controls whether the right contextual HUD starts expanded.
	InitialHUDOpen bool

	// InitialLiveCollapsed starts the fixed-height bottom Live Telemetry dock
	// collapsed to its 1-line live summary strip (useful on compact terminals).
	InitialLiveCollapsed bool

	// ColorMode controls color output degradation: "auto", "truecolor", "256", or "none".
	ColorMode string

	// PatchyRenderMode optionally overrides how the Patchy easter-egg sprite is rendered.
	// Defaults to PatchyRenderAuto (auto-detects Kitty Graphics Protocol with half-block fallback).
	PatchyRenderMode PatchyRenderMode

	// Version is an optional version string displayed in the HUD header/about metadata.
	Version string
}

// ExitError wraps a non-zero exit status from the wrapped child CLI process.
type ExitError struct {
	Code int
	Err  error
}

func (e *ExitError) Error() string {
	if e.Err != nil {
		return fmt.Sprintf("child process exited with code %d: %v", e.Code, e.Err)
	}
	return fmt.Sprintf("child process exited with code %d", e.Code)
}

func (e *ExitError) Unwrap() error {
	return e.Err
}

// ExitCode returns the numeric exit status of the child process.
func (e *ExitError) ExitCode() int {
	if e == nil {
		return 0
	}
	return e.Code
}

// FocusPane identifies which pane currently receives keyboard input.
type FocusPane int

const (
	FocusCLI FocusPane = iota
	FocusHUD
)

// HUDTab identifies the active tab in the right HUD panel.
type HUDTab int

const (
	HUDTabContext HUDTab = iota
	HUDTabXRay
)

// HUDViewKind identifies the contextual view rendered under the Context tab.
type HUDViewKind int

const (
	HUDViewOverview HUDViewKind = iota
	HUDViewInterfaceLeafRef
	HUDViewPolicyLeafRef
	HUDViewGenericLeafRef
	HUDViewEnumOrConstraint
)

// Layout holds the computed pane dimensions for a given terminal size.
type Layout struct {
	TotalW   int
	TotalH   int
	LeftW    int
	DividerW int
	RightW   int
	BodyH    int
	FooterH  int
	ShowHUD  bool
}

// computeLayout calculates exact pane dimensions for the left PTY, optional divider,
// optional right HUD panel, and 1-line footer bar using the default 38% HUD width.
func computeLayout(totalW, totalH int, hudOpen bool) Layout {
	return computeLayoutWithOverride(totalW, totalH, hudOpen, 0)
}

const (
	minOverrideHUDW  = 32
	minOverrideLeftW = 40
)

// clampHUDWidthOverride clamps a user-requested HUD width override so that
// hudW >= 32 and leftW >= 40 whenever the terminal is wide enough to satisfy both.
func clampHUDWidthOverride(totalW, desired int) int {
	const dividerW = 1
	maxHUD := totalW - dividerW - minOverrideLeftW
	if maxHUD < minOverrideHUDW {
		// Narrow terminal: fall back to safe minimum bounds.
		minLeft := 20
		maxNarrow := totalW - dividerW - minLeft
		if maxNarrow < 28 {
			return max(16, maxNarrow)
		}
		if desired < 28 {
			return 28
		}
		if desired > maxNarrow {
			return maxNarrow
		}
		return desired
	}
	if desired < minOverrideHUDW {
		return minOverrideHUDW
	}
	if desired > maxHUD {
		return maxHUD
	}
	return desired
}

// computeLayoutWithOverride calculates exact pane dimensions, honoring an optional
// user-resized HUD width override (hudWidthOverride > 0) clamped to safe bounds.
func computeLayoutWithOverride(totalW, totalH int, hudOpen bool, hudWidthOverride int) Layout {
	if totalW < 1 {
		totalW = 80
	}
	if totalH < 1 {
		totalH = 24
	}

	footerH := 1
	if totalH < 4 {
		footerH = 0
	}
	bodyH := totalH - footerH
	if bodyH < 1 {
		bodyH = 1
	}

	// Below 50 columns a split HUD would starve the CLI pane; collapse gracefully.
	const minSplitTotalW = 50
	const minLeftW = 20
	const minRightW = 28
	const maxRightW = 58

	if !hudOpen || totalW < minSplitTotalW {
		return Layout{
			TotalW:  totalW,
			TotalH:  totalH,
			LeftW:   totalW,
			BodyH:   bodyH,
			FooterH: footerH,
			ShowHUD: false,
		}
	}

	dividerW := 1
	var rightW int
	if hudWidthOverride > 0 {
		rightW = clampHUDWidthOverride(totalW, hudWidthOverride)
	} else {
		rightW = (totalW * 38) / 100
		if rightW < minRightW {
			rightW = minRightW
		}
		if rightW > maxRightW {
			rightW = maxRightW
		}
	}
	leftW := totalW - dividerW - rightW
	if leftW < minLeftW {
		leftW = minLeftW
		rightW = totalW - dividerW - leftW
	}
	if rightW < 16 {
		return Layout{
			TotalW:  totalW,
			TotalH:  totalH,
			LeftW:   totalW,
			BodyH:   bodyH,
			FooterH: footerH,
			ShowHUD: false,
		}
	}

	return Layout{
		TotalW:   totalW,
		TotalH:   totalH,
		LeftW:    leftW,
		DividerW: dividerW,
		RightW:   rightW,
		BodyH:    bodyH,
		FooterH:  footerH,
		ShowHUD:  true,
	}
}

// resolveColorProfiles translates Config.ColorMode plus terminal environment into
// matching termenv (for Lipgloss) and colorprofile (for ultraviolet VT cell rendering) profiles.
//
// Per SR Linux on-box hygiene: never blindly force TrueColor on "none" or dumb terminals,
// and default sensibly to ANSI256 when SR Linux SSH masks TERM as "vt100".
func resolveColorProfiles(mode string) (termenv.Profile, colorprofile.Profile) {
	return resolveColorProfilesWithEnv(mode, os.Getenv("COLORTERM"), os.Getenv("TERM"), os.Getenv("NO_COLOR"))
}

func resolveColorProfilesWithEnv(mode, colorterm, term, noColor string) (termenv.Profile, colorprofile.Profile) {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "none", "no", "off", "ascii", "mono":
		return termenv.Ascii, colorprofile.Ascii
	case "256", "ansi256":
		return termenv.ANSI256, colorprofile.ANSI256
	case "truecolor", "24bit", "rgb":
		return termenv.TrueColor, colorprofile.TrueColor
	case "ansi", "16":
		return termenv.ANSI, colorprofile.ANSI
	}

	// Auto-detection.
	if noColor != "" {
		return termenv.Ascii, colorprofile.Ascii
	}
	t := strings.ToLower(strings.TrimSpace(term))
	ct := strings.ToLower(strings.TrimSpace(colorterm))

	if t == "dumb" {
		return termenv.Ascii, colorprofile.Ascii
	}
	if strings.Contains(ct, "truecolor") || strings.Contains(ct, "24bit") {
		return termenv.TrueColor, colorprofile.TrueColor
	}
	if strings.Contains(t, "256color") || strings.Contains(t, "kitty") || strings.Contains(t, "alacritty") || strings.Contains(t, "wezterm") || strings.Contains(t, "ghostty") {
		return termenv.ANSI256, colorprofile.ANSI256
	}
	// SR Linux SSH frequently reports TERM=vt100 or empty even when the client supports 256 colors.
	if t == "" || t == "vt100" || t == "vt220" || t == "xterm" || t == "screen" || t == "tmux" {
		return termenv.ANSI256, colorprofile.ANSI256
	}
	return termenv.ANSI, colorprofile.ANSI
}
