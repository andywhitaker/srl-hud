package tui

import (
	"fmt"
	"strings"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"

	"srl-hud/internal/model"
)

const maxSearchResults = 24

type searchState struct {
	open     bool
	query    string
	results  []*model.SchemaNode
	selected int
	scroll   int
}

func (m *Model) openSearch() {
	if !m.hudOpen {
		m.hudOpen = true
		m.applyLayoutResize()
	}
	m.focus = FocusHUD
	m.search.open = true
	m.search.query = ""
	m.search.selected = 0
	m.search.scroll = 0
	m.updateSearchResults()
}

func (m *Model) closeSearch(returnToCLI bool) {
	m.search.open = false
	if returnToCLI {
		m.focus = FocusCLI
	}
}

func (m *Model) updateSearchResults() {
	if m.cfg.Schema == nil {
		m.search.results = nil
		m.search.selected = 0
		m.search.scroll = 0
		return
	}
	m.search.results = m.cfg.Schema.Search(m.search.query, maxSearchResults)
	m.search.selected = clampIndex(m.search.selected, len(m.search.results))
	if len(m.search.results) == 0 {
		m.search.scroll = 0
	}
}

func (m *Model) handleSearchKeyMsg(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch msg.Type {
	case tea.KeyEsc, tea.KeyF6:
		m.closeSearch(true)
		return m, nil

	case tea.KeyUp, tea.KeyCtrlP:
		if len(m.search.results) > 0 {
			m.search.selected = clampIndex(m.search.selected-1, len(m.search.results))
		}
		return m, nil

	case tea.KeyDown, tea.KeyCtrlN:
		if len(m.search.results) > 0 {
			m.search.selected = clampIndex(m.search.selected+1, len(m.search.results))
		}
		return m, nil

	case tea.KeyPgUp:
		if len(m.search.results) > 0 {
			m.search.selected = clampIndex(m.search.selected-6, len(m.search.results))
		}
		return m, nil

	case tea.KeyPgDown:
		if len(m.search.results) > 0 {
			m.search.selected = clampIndex(m.search.selected+6, len(m.search.results))
		}
		return m, nil

	case tea.KeyTab:
		if len(m.search.results) > 0 {
			idx := clampIndex(m.search.selected, len(m.search.results))
			node := m.search.results[idx]
			if node != nil && node.Path != "" {
				m.injectIntoPTY(formatCLIPathForInsert(node.Path))
			}
			m.closeSearch(true)
		}
		return m, nil

	case tea.KeyEnter:
		if len(m.search.results) > 0 {
			idx := clampIndex(m.search.selected, len(m.search.results))
			node := m.search.results[idx]
			if node != nil && node.Path != "" {
				if msg.Alt {
					m.injectIntoPTY(formatCLIPathForInsert(node.Path))
					m.closeSearch(true)
					return m, nil
				}
				m.closeSearch(false)
				return m, m.inspectSchemaPath(node.Path)
			}
		}
		return m, nil

	case tea.KeyBackspace:
		if len(m.search.query) > 0 {
			runes := []rune(m.search.query)
			m.search.query = string(runes[:len(runes)-1])
			m.search.selected = 0
			m.search.scroll = 0
			m.updateSearchResults()
		}
		return m, nil

	case tea.KeyCtrlU:
		m.search.query = ""
		m.search.selected = 0
		m.search.scroll = 0
		m.updateSearchResults()
		return m, nil

	case tea.KeySpace:
		m.search.query += " "
		m.search.selected = 0
		m.search.scroll = 0
		m.updateSearchResults()
		return m, nil

	case tea.KeyRunes:
		if !msg.Alt && len(msg.Runes) > 0 {
			m.search.query += string(msg.Runes)
			m.search.selected = 0
			m.search.scroll = 0
			m.updateSearchResults()
		}
		return m, nil
	}
	return m, nil
}

// formatCLIPathForInsert turns a normalized YANG path like "/network-instance/protocols/bgp/graceful-restart"
// into an SR Linux CLI path ready to paste/type: "/ network-instance protocols bgp graceful-restart ".
func formatCLIPathForInsert(schemaPath string) string {
	norm := strings.Trim(model.NormalizePath(schemaPath), "/")
	if norm == "" {
		return "/ "
	}
	return "/ " + strings.ReplaceAll(norm, "/", " ") + " "
}

func (m *Model) buildSearchRows(w int) []hudRenderedRow {
	var rows []hudRenderedRow
	add := func(text string, hit hudHit) {
		rows = append(rows, hudRenderedRow{text: text, hit: hit})
	}

	title := "YANG SCHEMA SEARCH"
	countStr := fmt.Sprintf("(%d)", len(m.search.results))
	if m.cfg.Schema != nil && m.search.query == "" {
		countStr = fmt.Sprintf("(%d nodes)", m.cfg.Schema.Stats().TotalNodes)
	}
	left := m.styles.sectionTitle.Render(truncatePlain(title, max(8, w-len(countStr)-1)))
	right := m.styles.muted.Render(countStr)
	gap := w - lipgloss.Width(left) - lipgloss.Width(right)
	if gap < 1 {
		gap = 1
	}
	add(left+strings.Repeat(" ", gap)+right, hudHit{})

	// Interactive input bar.
	inputPlain := " / " + m.search.query + "█"
	add(m.styles.modalInputActive.Render(padPlainRight(truncatePathLeft(inputPlain, w), w)), hudHit{})
	add(m.styles.muted.Render(truncatePlain("Enter: X-Ray • Tab: Insert CLI path • Esc: Close", w)), hudHit{})
	add(m.styles.subtleRule.Render(strings.Repeat("─", w)), hudHit{})

	if m.cfg.Schema == nil {
		add(m.styles.badgeWarn.Render("YANG schema not loaded."), hudHit{})
		return rows
	}
	if len(m.search.results) == 0 {
		add(m.styles.muted.Render("No matching YANG paths."), hudHit{})
		return rows
	}

	sel := clampIndex(m.search.selected, len(m.search.results))
	for i, node := range m.search.results {
		if node == nil {
			continue
		}
		icon := kindIcon(node.Kind)
		badge := "RW"
		badgeStyle := m.styles.badgeConfig
		if !node.Config {
			badge = "RO"
			badgeStyle = m.styles.badgeState
		}
		hit := hudHit{
			kind:       hudHitInspectSchema,
			schemaPath: node.Path,
			index:      i,
		}
		pathMax := max(8, w-6)
		dispPath := truncatePathLeft(node.Path, pathMax)

		if i == sel {
			plain := icon + " " + badge + " " + dispPath
			add(m.styles.rowSelected.Render(padPlainRight(plain, w)), hit)
			if node.Description != "" {
				for _, wl := range wrapText(firstSentence(node.Description), max(8, w-3)) {
					add("   "+m.styles.body.Render(wl), hit)
				}
			}
			var meta []string
			if node.DataType != "" {
				meta = append(meta, node.DataType)
			}
			if node.Default != "" {
				meta = append(meta, "default="+node.Default)
			}
			if node.LeafRefTarget != "" {
				meta = append(meta, "→ "+node.LeafRefTarget)
			}
			if len(meta) > 0 {
				add("   "+m.styles.codeText.Render(truncatePlain(strings.Join(meta, " • "), max(8, w-3))), hit)
			}
		} else {
			line := m.styles.accentLink.Render(icon) + " " +
				badgeStyle.Render(badge) + " " +
				m.styles.valueText.Render(dispPath)
			add(line, hit)
		}
	}

	return rows
}
