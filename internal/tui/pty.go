package tui

import (
	"errors"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/x/vt"
	"github.com/creack/pty"
)

// ptySession manages the lifecycle and I/O goroutines for the wrapped child CLI process.
type ptySession struct {
	cmd  *exec.Cmd
	ptmx *os.File

	writeMu sync.Mutex
	closeMu sync.Mutex
	closed  bool
	doneCh  chan struct{}
}

// startPTY spawns cmdArgs inside a new PTY with clean xterm-256color environment variables,
// streams PTY output into emu, and drains emu responses (DSR/DA queries) back to PTY stdin.
func startPTY(
	cmdArgs []string,
	cols, rows int,
	emu *vt.SafeEmulator,
	onOutput func(),
	onExit func(exitCode int, err error),
) (*ptySession, error) {
	if len(cmdArgs) == 0 {
		cmdArgs = []string{DefaultCommand}
	}
	if cols < 1 {
		cols = 80
	}
	if rows < 1 {
		rows = 24
	}

	cmd := exec.Command(cmdArgs[0], cmdArgs[1:]...)
	cmd.Env = buildChildEnv(os.Environ())

	ptmx, err := pty.StartWithSize(cmd, &pty.Winsize{
		Rows: uint16(rows),
		Cols: uint16(cols),
	})
	if err != nil {
		return nil, err
	}

	s := &ptySession{
		cmd:    cmd,
		ptmx:   ptmx,
		doneCh: make(chan struct{}),
	}

	// Goroutine 1: Stream PTY stdout -> VT SafeEmulator.
	go func() {
		buf := make([]byte, 32*1024)
		for {
			n, rerr := ptmx.Read(buf)
			if n > 0 {
				_, _ = emu.Write(buf[:n])
				if onOutput != nil {
					onOutput()
				}
			}
			if rerr != nil {
				return
			}
		}
	}()

	// Goroutine 2: Drain VT SafeEmulator responses (e.g. DSR/DA terminal queries) -> PTY stdin.
	go func() {
		buf := make([]byte, 4096)
		for {
			n, rerr := emu.Read(buf)
			if n > 0 {
				_ = s.Write(buf[:n])
			}
			if rerr != nil {
				return
			}
			select {
			case <-s.doneCh:
				return
			default:
			}
		}
	}()

	// Goroutine 3: Wait for child exit and report exit code.
	go func() {
		werr := cmd.Wait()
		code := 0
		if werr != nil {
			var exitErr *exec.ExitError
			if errors.As(werr, &exitErr) {
				code = exitErr.ExitCode()
			} else {
				code = 1
			}
		}
		s.closeDone()
		if onExit != nil {
			onExit(code, werr)
		}
	}()

	return s, nil
}

// buildChildEnv preserves the host environment while ensuring the child PTY sees
// TERM=xterm-256color and COLORTERM=truecolor (so sr_cli never falls back to dumb mode).
func buildChildEnv(base []string) []string {
	out := make([]string, 0, len(base)+2)
	hasTerm := false
	hasColorTerm := false
	for _, kv := range base {
		switch {
		case strings.HasPrefix(kv, "TERM="):
			out = append(out, "TERM=xterm-256color")
			hasTerm = true
		case strings.HasPrefix(kv, "COLORTERM="):
			out = append(out, "COLORTERM=truecolor")
			hasColorTerm = true
		default:
			out = append(out, kv)
		}
	}
	if !hasTerm {
		out = append(out, "TERM=xterm-256color")
	}
	if !hasColorTerm {
		out = append(out, "COLORTERM=truecolor")
	}
	return out
}

func (s *ptySession) closeDone() {
	s.closeMu.Lock()
	defer s.closeMu.Unlock()
	if !s.closed {
		s.closed = true
		close(s.doneCh)
	}
}

// Write sends raw input bytes to the child PTY stdin.
func (s *ptySession) Write(p []byte) error {
	if s == nil || len(p) == 0 {
		return nil
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if s.ptmx == nil {
		return io.ErrClosedPipe
	}
	_, err := s.ptmx.Write(p)
	return err
}

// Resize updates the kernel PTY window size (sending SIGWINCH to the child process).
func (s *ptySession) Resize(cols, rows int) error {
	if s == nil || s.ptmx == nil || cols < 1 || rows < 1 {
		return nil
	}
	return pty.Setsize(s.ptmx, &pty.Winsize{
		Rows: uint16(rows),
		Cols: uint16(cols),
	})
}

// Close closes the PTY master fd and terminates the child if still running.
func (s *ptySession) Close() error {
	if s == nil {
		return nil
	}
	s.closeDone()
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if s.ptmx != nil {
		err := s.ptmx.Close()
		s.ptmx = nil
		return err
	}
	return nil
}

// encodeKeyMsg translates a Bubble Tea KeyMsg into the corresponding VT100/xterm byte sequence
// for forwarding to sr_cli PTY stdin.
func encodeKeyMsg(msg tea.KeyMsg) []byte {
	switch msg.Type {
	case tea.KeyRunes:
		if len(msg.Runes) == 0 {
			return nil
		}
		text := string(msg.Runes)
		if msg.Alt {
			return append([]byte{0x1b}, []byte(text)...)
		}
		return []byte(text)

	case tea.KeySpace:
		if msg.Alt {
			return []byte{0x1b, ' '}
		}
		return []byte{' '}

	case tea.KeyEnter:
		if msg.Alt {
			return []byte{0x1b, '\r'}
		}
		return []byte{'\r'}

	case tea.KeyTab:
		return []byte{'\t'}

	case tea.KeyShiftTab:
		return []byte("\x1b[Z")

	case tea.KeyBackspace:
		if msg.Alt {
			return []byte{0x1b, 0x7f}
		}
		return []byte{0x7f}

	case tea.KeyEsc:
		return []byte{0x1b}

	case tea.KeyUp:
		return encodeModifiedArrow('A', msg.Alt, false, false)
	case tea.KeyDown:
		return encodeModifiedArrow('B', msg.Alt, false, false)
	case tea.KeyRight:
		return encodeModifiedArrow('C', msg.Alt, false, false)
	case tea.KeyLeft:
		return encodeModifiedArrow('D', msg.Alt, false, false)

	case tea.KeyCtrlUp:
		return []byte("\x1b[1;5A")
	case tea.KeyCtrlDown:
		return []byte("\x1b[1;5B")
	case tea.KeyCtrlRight:
		return []byte("\x1b[1;5C")
	case tea.KeyCtrlLeft:
		return []byte("\x1b[1;5D")

	case tea.KeyShiftUp:
		return []byte("\x1b[1;2A")
	case tea.KeyShiftDown:
		return []byte("\x1b[1;2B")
	case tea.KeyShiftRight:
		return []byte("\x1b[1;2C")
	case tea.KeyShiftLeft:
		return []byte("\x1b[1;2D")

	case tea.KeyHome:
		return []byte("\x1b[H")
	case tea.KeyEnd:
		return []byte("\x1b[F")
	case tea.KeyPgUp:
		return []byte("\x1b[5~")
	case tea.KeyPgDown:
		return []byte("\x1b[6~")
	case tea.KeyInsert:
		return []byte("\x1b[2~")
	case tea.KeyDelete:
		return []byte("\x1b[3~")

	case tea.KeyF1:
		return []byte("\x1bOP")
	case tea.KeyF2:
		return []byte("\x1bOQ")
	case tea.KeyF3:
		return []byte("\x1bOR")
	case tea.KeyF4:
		return []byte("\x1bOS")
	case tea.KeyF5:
		return []byte("\x1b[15~")
	case tea.KeyF6:
		return []byte("\x1b[17~")
	case tea.KeyF7:
		return []byte("\x1b[18~")
	case tea.KeyF8:
		return []byte("\x1b[19~")
	case tea.KeyF9:
		return []byte("\x1b[20~")
	case tea.KeyF10:
		return []byte("\x1b[21~")
	case tea.KeyF11:
		return []byte("\x1b[23~")
	case tea.KeyF12:
		return []byte("\x1b[24~")
	}

	// Control keys in Bubble Tea map directly to ASCII control bytes 0x00..0x1f and 0x7f.
	if msg.Type >= 0 && msg.Type <= 0x1f {
		b := byte(msg.Type)
		if msg.Alt {
			return []byte{0x1b, b}
		}
		return []byte{b}
	}
	if msg.Type == 0x7f {
		if msg.Alt {
			return []byte{0x1b, 0x7f}
		}
		return []byte{0x7f}
	}

	return nil
}

func encodeModifiedArrow(code byte, alt, ctrl, shift bool) []byte {
	if alt {
		return []byte{'\x1b', '[', '1', ';', '3', code}
	}
	if ctrl {
		return []byte{'\x1b', '[', '1', ';', '5', code}
	}
	if shift {
		return []byte{'\x1b', '[', '1', ';', '2', code}
	}
	return []byte{'\x1b', '[', code}
}
