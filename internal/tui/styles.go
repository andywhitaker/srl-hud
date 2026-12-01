package tui

import (
	"fmt"
	"io"
	"strings"

	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
	"github.com/mattn/go-runewidth"
	"github.com/muesli/termenv"
)

// themeStyles holds all Lipgloss styles scoped to a single renderer/color profile
// so tests and multiple color modes never race on global Lipgloss state.
type themeStyles struct {
	renderer *lipgloss.Renderer
	profile  termenv.Profile

	// Structural
	dividerIdle     lipgloss.Style
	dividerFocused  lipgloss.Style
	dividerDragging lipgloss.Style
	hudHeader       lipgloss.Style
	tabActive       lipgloss.Style
	tabInactive     lipgloss.Style
	tabHintBadge    lipgloss.Style
	zoneSeparator   lipgloss.Style
	sectionTitle    lipgloss.Style
	subtleRule      lipgloss.Style

	// Text hierarchy
	title      lipgloss.Style
	pathText   lipgloss.Style
	body       lipgloss.Style
	muted      lipgloss.Style
	keyLabel   lipgloss.Style
	valueText  lipgloss.Style
	accentLink lipgloss.Style
	codeText   lipgloss.Style

	// Badges & states
	badgeFree           lipgloss.Style
	badgeBound          lipgloss.Style
	badgeConfig         lipgloss.Style
	badgeConfigDim      lipgloss.Style
	badgeState          lipgloss.Style
	childConfigured     lipgloss.Style
	childConfiguredIcon lipgloss.Style
	childUnconfigured   lipgloss.Style
	badgeWarn     lipgloss.Style
	badgeAccept   lipgloss.Style
	badgeReject   lipgloss.Style
	badgeNeutral  lipgloss.Style
	statusUp      lipgloss.Style
	statusDown    lipgloss.Style
	statusWarn    lipgloss.Style
	liveBadge     lipgloss.Style
	backBadge     lipgloss.Style
	rowSelected   lipgloss.Style
	quickKeyBadge lipgloss.Style

	// Auth modal overlay
	modalBorder      lipgloss.Style
	modalBg          lipgloss.Style
	modalTitle       lipgloss.Style
	modalInput       lipgloss.Style
	modalInputActive lipgloss.Style
	modalError       lipgloss.Style

	// Patchy easter-egg chat bubble
	patchyBorder lipgloss.Style
	patchyBubble lipgloss.Style

	// Footer bar
	footerBg        lipgloss.Style
	footerBrand     lipgloss.Style
	footerRunning   lipgloss.Style
	footerCandidate lipgloss.Style
	footerState     lipgloss.Style
	footerDirty     lipgloss.Style
	footerPath      lipgloss.Style
	footerOK        lipgloss.Style
	footerWarn      lipgloss.Style
	footerHints     lipgloss.Style
}

func newThemeStyles(profile termenv.Profile) themeStyles {
	var opts []termenv.OutputOption
	if profile != termenv.Ascii {
		// io.Discard is not a TTY; explicitly opt into TTY color emission so termenv
		// honors the requested 256/TrueColor profile instead of downgrading to Ascii.
		opts = append(opts, termenv.WithTTY(true))
	}
	opts = append(opts, termenv.WithProfile(profile))
	r := lipgloss.NewRenderer(io.Discard, opts...)
	r.SetColorProfile(profile)
	s := func() lipgloss.Style { return r.NewStyle() }

	// Clean, high-contrast dark HUD palette (Nokia/SR Linux cobalt + cyan + emerald + amber).
	cBorderIdle := lipgloss.Color("238")
	cBorderFocus := lipgloss.Color("39")
	cAccent := lipgloss.Color("45")
	cBlue := lipgloss.Color("39")
	cGreen := lipgloss.Color("42")
	cAmber := lipgloss.Color("214")
	cRed := lipgloss.Color("203")
	cPurple := lipgloss.Color("141")
	cText := lipgloss.Color("252")
	cBright := lipgloss.Color("255")
	cMuted := lipgloss.Color("244")
	cSubtle := lipgloss.Color("240")
	cBarBg := lipgloss.Color("235")
	cSelectBg := lipgloss.Color("237")
	cTabActiveBg := lipgloss.Color("24")
	cBrandBg := lipgloss.Color("25")

	return themeStyles{
		renderer: r,
		profile:  profile,

		dividerIdle:     s().Foreground(cBorderIdle),
		dividerFocused:  s().Foreground(cBorderFocus).Bold(true),
		dividerDragging: s().Foreground(cAccent).Bold(true),
		hudHeader:       s().Foreground(cBright).Background(cBarBg).Bold(true),
		tabActive:       s().Foreground(cBright).Background(cTabActiveBg).Bold(true),
		tabInactive:     s().Foreground(cMuted).Background(cBarBg),
		tabHintBadge:    s().Foreground(cAmber).Background(cBarBg).Bold(true),
		zoneSeparator:   s().Foreground(cBorderFocus),
		sectionTitle:    s().Foreground(cAccent).Bold(true),
		subtleRule:      s().Foreground(cSubtle),

		title:      s().Foreground(cBright).Bold(true),
		pathText:   s().Foreground(cBlue).Bold(true),
		body:       s().Foreground(cText),
		muted:      s().Foreground(cMuted),
		keyLabel:   s().Foreground(cMuted),
		valueText:  s().Foreground(cBright),
		accentLink: s().Foreground(cAccent).Underline(true),
		codeText:   s().Foreground(lipgloss.Color("117")),

		badgeFree:           s().Foreground(cGreen).Bold(true),
		badgeBound:          s().Foreground(cAmber),
		badgeConfig:         s().Foreground(cGreen).Bold(true),
		badgeConfigDim:      s().Foreground(lipgloss.Color("245")),
		badgeState:          s().Foreground(cBlue).Bold(true),
		childConfigured:     s().Foreground(cBright),
		childConfiguredIcon: s().Foreground(cAccent).Underline(true),
		childUnconfigured:   s().Foreground(lipgloss.Color("250")),
		badgeWarn:     s().Foreground(cAmber).Bold(true),
		badgeAccept:   s().Foreground(cGreen).Bold(true),
		badgeReject:   s().Foreground(cRed).Bold(true),
		badgeNeutral:  s().Foreground(cMuted),
		statusUp:      s().Foreground(cGreen),
		statusDown:    s().Foreground(cRed),
		statusWarn:    s().Foreground(cAmber),
		liveBadge:     s().Foreground(cGreen).Bold(true),
		backBadge:     s().Foreground(cAccent).Bold(true),
		rowSelected:   s().Background(cSelectBg).Foreground(cBright).Bold(true),
		quickKeyBadge: s().Foreground(cAccent),

		modalBorder:      s().Foreground(cBorderFocus).Background(cBarBg).Bold(true),
		modalBg:          s().Foreground(cText).Background(cBarBg),
		modalTitle:       s().Foreground(cBright).Background(cBrandBg).Bold(true),
		modalInput:       s().Foreground(cText).Background(lipgloss.Color("236")),
		modalInputActive: s().Foreground(cBright).Background(cTabActiveBg).Bold(true),
		modalError:       s().Foreground(cRed).Background(cBarBg).Bold(true),

		patchyBorder: s().Foreground(lipgloss.Color("222")),
		patchyBubble: s().Background(lipgloss.Color("235")).Foreground(lipgloss.Color("230")),

		footerBg:        s().Background(cBarBg).Foreground(cText),
		footerBrand:     s().Background(cBrandBg).Foreground(cBright).Bold(true),
		footerRunning:   s().Background(cBarBg).Foreground(cGreen).Bold(true),
		footerCandidate: s().Background(cBarBg).Foreground(cBlue).Bold(true),
		footerState:     s().Background(cBarBg).Foreground(cPurple).Bold(true),
		footerDirty:     s().Background(cBarBg).Foreground(cAmber).Bold(true),
		footerPath:      s().Background(cBarBg).Foreground(cBright),
		footerOK:        s().Background(cBarBg).Foreground(cGreen),
		footerWarn:      s().Background(cBarBg).Foreground(cAmber),
		footerHints:     s().Background(cBarBg).Foreground(cMuted),
	}
}

// padPlainRight pads or truncates a plain (un-styled) string to exact visual column width.
// Always call this BEFORE applying Lipgloss styles so ANSI escape codes never break alignment.
func padPlainRight(s string, width int) string {
	if width <= 0 {
		return ""
	}
	s = strings.ReplaceAll(s, "\r", "")
	s = strings.ReplaceAll(s, "\n", " ")
	w := runewidth.StringWidth(s)
	if w == width {
		return s
	}
	if w > width {
		return truncatePlain(s, width)
	}
	return s + strings.Repeat(" ", width-w)
}

// truncatePlain truncates plain text to fit within maxW display columns, adding '…' if shortened.
func truncatePlain(s string, maxW int) string {
	if maxW <= 0 {
		return ""
	}
	if runewidth.StringWidth(s) <= maxW {
		return s
	}
	if maxW == 1 {
		return "…"
	}
	var sb strings.Builder
	cur := 0
	limit := maxW - 1
	for _, r := range s {
		rw := runewidth.RuneWidth(r)
		if rw == 0 {
			rw = 1
		}
		if cur+rw > limit {
			break
		}
		sb.WriteRune(r)
		cur += rw
	}
	sb.WriteRune('…')
	// Pad if a wide rune stopped 1 col short.
	if rem := maxW - (cur + 1); rem > 0 {
		sb.WriteString(strings.Repeat(" ", rem))
	}
	return sb.String()
}

// wrapText wraps plain text cleanly to maxWidth visual columns, preserving paragraph breaks.
func wrapText(text string, maxWidth int) []string {
	if maxWidth <= 4 {
		if text == "" {
			return nil
		}
		return []string{truncatePlain(text, max(1, maxWidth))}
	}
	text = strings.ReplaceAll(text, "\r\n", "\n")
	text = strings.TrimSpace(text)
	if text == "" {
		return nil
	}

	var out []string
	paragraphs := strings.Split(text, "\n")
	for pIdx, para := range paragraphs {
		words := strings.Fields(para)
		if len(words) == 0 {
			if pIdx > 0 && len(out) > 0 && out[len(out)-1] != "" {
				out = append(out, "")
			}
			continue
		}
		var line strings.Builder
		lineW := 0
		for _, w := range words {
			ww := runewidth.StringWidth(w)
			if lineW == 0 {
				if ww > maxWidth {
					// Hard-break overly long single tokens (e.g. long YANG paths or patterns).
					for len(w) > 0 {
						chunk, rest := splitByWidth(w, maxWidth)
						out = append(out, chunk)
						w = rest
					}
					continue
				}
				line.WriteString(w)
				lineW = ww
				continue
			}
			if lineW+1+ww <= maxWidth {
				line.WriteByte(' ')
				line.WriteString(w)
				lineW += 1 + ww
			} else {
				out = append(out, line.String())
				line.Reset()
				if ww > maxWidth {
					for len(w) > 0 {
						chunk, rest := splitByWidth(w, maxWidth)
						out = append(out, chunk)
						w = rest
					}
					lineW = 0
				} else {
					line.WriteString(w)
					lineW = ww
				}
			}
		}
		if lineW > 0 {
			out = append(out, line.String())
		}
	}
	return out
}

func splitByWidth(s string, maxW int) (head, tail string) {
	if maxW <= 0 {
		return "", s
	}
	cur := 0
	for i, r := range s {
		rw := runewidth.RuneWidth(r)
		if rw == 0 {
			rw = 1
		}
		if cur+rw > maxW {
			if i == 0 {
				// Ensure progress on single wide rune.
				nextIdx := i + len(string(r))
				return s[:nextIdx], s[nextIdx:]
			}
			return s[:i], s[i:]
		}
		cur += rw
	}
	return s, ""
}

// fitStyledLine ensures a styled line occupies exact visual width `width`, padding with spaces
// or clipping safely via Lipgloss MaxWidth so borders never drift.
func fitStyledLine(styled string, width int) string {
	if width <= 0 {
		return ""
	}
	hasANSI := strings.ContainsRune(styled, '\x1b')
	reset := ""
	if hasANSI {
		reset = "\x1b[0m"
	}
	w := lipgloss.Width(styled)
	if w == width {
		return styled + reset
	}
	if w < width {
		return styled + reset + strings.Repeat(" ", width-w)
	}
	// Styled line exceeded width: clip cleanly without touching global Lipgloss state.
	clipped := ansi.Truncate(styled, width, "")
	cw := lipgloss.Width(clipped)
	if cw < width {
		clipped += strings.Repeat(" ", width-cw)
	}
	return clipped + reset
}

// formatBadge renders a bracketed badge with plain padding applied before styling.
func formatBadge(st lipgloss.Style, label string) string {
	return st.Render(fmt.Sprintf("[%s]", label))
}
