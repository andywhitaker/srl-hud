package tui

import (
	"os"

	"github.com/creack/pty"
)

// queryTermSize returns the current stdout terminal dimensions if attached to a TTY.
func queryTermSize() (cols, rows int, ok bool) {
	ws, err := pty.GetsizeFull(os.Stdout)
	if err != nil || ws == nil || ws.Cols == 0 || ws.Rows == 0 {
		return 0, 0, false
	}
	return int(ws.Cols), int(ws.Rows), true
}
