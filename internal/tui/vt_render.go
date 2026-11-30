package tui

import (
	"strings"

	"github.com/charmbracelet/colorprofile"
	uv "github.com/charmbracelet/ultraviolet"
	"github.com/charmbracelet/x/ansi"
	"github.com/charmbracelet/x/vt"
)

// extractScreenLines extracts plain-text lines from the visible VT screen and returns
// the cursor row and column (0-based within the visible screen).
func extractScreenLines(emu *vt.SafeEmulator) (lines []string, cursorRow, cursorCol int) {
	if emu == nil {
		return nil, 0, 0
	}
	w := emu.Width()
	h := emu.Height()
	pos := emu.CursorPosition()
	lines = make([]string, h)
	for y := 0; y < h; y++ {
		lines[y] = extractRowText(w, func(x int) *uv.Cell {
			return emu.CellAt(x, y)
		})
	}
	return lines, pos.Y, pos.X
}

// extractContextScreenLines extracts plain-text lines from the visible VT screen for
// live prompt/context parsing. On the active cursor row (when cursorCol > 0), text is
// sliced strictly to [0, cursorCol) preserving trailing spaces so sr_cli prompt_toolkit
// ghost placeholders rendered at/after the cursor (e.g. "<name>") are discarded.
func extractContextScreenLines(emu *vt.SafeEmulator) (lines []string, cursorRow, cursorCol int) {
	if emu == nil {
		return nil, 0, 0
	}
	w := emu.Width()
	h := emu.Height()
	pos := emu.CursorPosition()
	lines = make([]string, h)
	for y := 0; y < h; y++ {
		if y == pos.Y && pos.X > 0 {
			lines[y] = extractRowTextExactUpTo(w, pos.X, func(x int) *uv.Cell {
				return emu.CellAt(x, y)
			})
			continue
		}
		lines[y] = extractRowText(w, func(x int) *uv.Cell {
			return emu.CellAt(x, y)
		})
	}
	return lines, pos.Y, pos.X
}

// extractRowTextExactUpTo extracts cells in columns [0, min(width, limitCol)) preserving
// trailing spaces (used on the active CLI prompt line so trailing spaces are retained
// and ghost completion text after the cursor is excluded).
func extractRowTextExactUpTo(width, limitCol int, cellAt func(x int) *uv.Cell) string {
	if width <= 0 || limitCol <= 0 {
		return ""
	}
	if limitCol > width {
		limitCol = width
	}
	var sb strings.Builder
	sb.Grow(limitCol)
	for x := 0; x < limitCol; {
		c := cellAt(x)
		if c == nil || c.Content == "" {
			sb.WriteByte(' ')
			x++
			continue
		}
		step := c.Width
		if step < 1 {
			step = 1
		}
		if x+step > limitCol {
			break
		}
		sb.WriteString(c.Content)
		x += step
	}
	return sb.String()
}

// extractBufferLines extracts up to maxScrollback scrollback lines followed by all
// visible screen lines from emu. scrollbackCount is the index in the returned slice
// where visible screen row 0 begins.
func extractBufferLines(emu *vt.SafeEmulator, maxScrollback int) (lines []string, scrollbackCount, cursorRow, cursorCol int) {
	if emu == nil {
		return nil, 0, 0, 0
	}
	w := emu.Width()
	h := emu.Height()
	sbLen := emu.ScrollbackLen()

	sbStart := 0
	if maxScrollback > 0 && sbLen > maxScrollback {
		sbStart = sbLen - maxScrollback
	}
	sbTake := sbLen - sbStart

	lines = make([]string, 0, sbTake+h)
	for y := sbStart; y < sbLen; y++ {
		lines = append(lines, extractRowText(w, func(x int) *uv.Cell {
			return emu.ScrollbackCellAt(x, y)
		}))
	}
	for y := 0; y < h; y++ {
		lines = append(lines, extractRowText(w, func(x int) *uv.Cell {
			return emu.CellAt(x, y)
		}))
	}

	pos := emu.CursorPosition()
	return lines, sbTake, sbTake + pos.Y, pos.X
}

func extractRowText(width int, cellAt func(x int) *uv.Cell) string {
	if width <= 0 {
		return ""
	}
	var sb strings.Builder
	sb.Grow(width)
	for x := 0; x < width; {
		c := cellAt(x)
		if c == nil || c.Content == "" {
			sb.WriteByte(' ')
			x++
			continue
		}
		sb.WriteString(c.Content)
		step := c.Width
		if step < 1 {
			step = 1
		}
		x += step
	}
	return strings.TrimRight(sb.String(), " ")
}

// renderVTLines renders the visible left PTY pane of exact dimensions (width x height)
// from emu, optionally offset upward into scrollback by scrollOffset rows.
//
// Each returned string is strictly `width` display columns wide and ends with an ANSI reset,
// preventing any color bleed or alignment glitch across the vertical HUD divider.
func renderVTLines(
	emu *vt.SafeEmulator,
	width, height int,
	showCursor bool,
	scrollOffset int,
	profile colorprofile.Profile,
) []string {
	lines := make([]string, height)
	if width <= 0 || height <= 0 {
		return lines
	}
	if emu == nil {
		blank := strings.Repeat(" ", width)
		for y := 0; y < height; y++ {
			lines[y] = blank
		}
		return lines
	}

	emuW := emu.Width()
	emuH := emu.Height()
	sbLen := emu.ScrollbackLen()

	if scrollOffset < 0 {
		scrollOffset = 0
	}
	if scrollOffset > sbLen {
		scrollOffset = sbLen
	}

	cursorPos := emu.CursorPosition()
	drawCursor := showCursor && scrollOffset == 0 && !emu.CursorHidden()

	var sb strings.Builder
	for viewY := 0; viewY < height; viewY++ {
		sb.Reset()

		// Determine whether this viewport row comes from scrollback or the live screen.
		absIdx := sbLen - scrollOffset + viewY
		var curStyle uv.Style
		col := 0

		for col < width {
			var cell *uv.Cell
			isCursorCell := false

			if col < emuW {
				if absIdx >= 0 && absIdx < sbLen {
					cell = emu.ScrollbackCellAt(col, absIdx)
				} else {
					screenY := absIdx - sbLen
					if screenY >= 0 && screenY < emuH {
						cell = emu.CellAt(col, screenY)
						if drawCursor && screenY == cursorPos.Y && col == cursorPos.X {
							isCursorCell = true
						}
					}
				}
			}

			content := " "
			cellWidth := 1
			var targetStyle uv.Style
			if cell != nil {
				if cell.Content != "" {
					content = cell.Content
				}
				if cell.Width > 0 {
					cellWidth = cell.Width
				}
				targetStyle = cell.Style
			}

			// Avoid overflowing exact pane width on a wide glyph at the final column.
			if col+cellWidth > width {
				content = " "
				cellWidth = 1
			}

			if profile == colorprofile.Ascii || profile == colorprofile.NoTTY {
				// Preserve only reverse/bold for cursor legibility in monochrome mode.
				targetStyle = uv.Style{}
				if isCursorCell {
					targetStyle.Attrs = uv.AttrReverse
				}
			} else {
				targetStyle = uv.ConvertStyle(targetStyle, profile)
				if isCursorCell {
					targetStyle.Attrs ^= uv.AttrReverse
				}
			}

			if !targetStyle.Equal(&curStyle) {
				sb.WriteString(targetStyle.Diff(&curStyle))
				curStyle = targetStyle
			}
			sb.WriteString(content)
			col += cellWidth
		}

		if !curStyle.IsZero() {
			sb.WriteString(ansi.ResetStyle)
		}
		lines[viewY] = sb.String()
	}

	return lines
}
