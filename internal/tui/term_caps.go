package tui

import (
	"bytes"
	"os"
	"strings"
	"time"

	"github.com/charmbracelet/x/term"
	"golang.org/x/sys/unix"
)

// PatchyRenderMode selects how the Patchy easter-egg sprite is rendered.
type PatchyRenderMode int

const (
	PatchyRenderAuto PatchyRenderMode = iota
	PatchyRenderKitty                 // Kitty Graphics Protocol (direct placement a=t / a=p / a=d)
	PatchyRenderHalfBlock             // 24-bit/256-color Unicode half-block (▀/▄) fallback
	PatchyRenderASCII                 // Monochrome ASCII fallback (--color=none)
)

func (m PatchyRenderMode) String() string {
	switch m {
	case PatchyRenderKitty:
		return "kitty"
	case PatchyRenderHalfBlock:
		return "halfblock"
	case PatchyRenderASCII:
		return "ascii"
	default:
		return "auto"
	}
}

const (
	// Combined terminal capability probe sent once before Bubble Tea starts:
	//  1. Kitty Graphics 1x1 query (a=q): replies "\x1b_Gi=31;OK\x1b\\" if supported.
	//  2. Primary DA1 ("\x1b[c"): sentinel reply "\x1b[?...c" so we stop waiting immediately
	//     instead of sleeping for the full timeout on fast links.
	kittyProbeSequence = "\x1b_Gi=31,s=1,v=1,a=q,t=d,f=24;AAAA\x1b\\\x1b[c"
	kittyProbeTimeout  = 450 * time.Millisecond
)

// detectPatchyRenderMode probes the attached TTY (when available) to determine whether
// the terminal supports the Kitty Graphics Protocol (Muxus, Kitty, Ghostty, WezTerm,
// Konsole, etc.), falling back cleanly to TrueColor/256-color half-block rendering
// (or ASCII when color is disabled).
func detectPatchyRenderMode(colorMode string) PatchyRenderMode {
	if override := strings.ToLower(strings.TrimSpace(os.Getenv("SRL_HUD_PATCHY_RENDER"))); override != "" {
		switch override {
		case "kitty":
			return PatchyRenderKitty
		case "halfblock", "block":
			return PatchyRenderHalfBlock
		case "ascii":
			return PatchyRenderASCII
		}
	}

	if strings.EqualFold(strings.TrimSpace(colorMode), "none") {
		return PatchyRenderASCII
	}

	// Multiplexers like tmux/screen typically strip Kitty APC sequences unless
	// passthrough is configured; fall back safely to half-block cells.
	if os.Getenv("TMUX") != "" || strings.HasPrefix(strings.ToLower(os.Getenv("TERM")), "screen") {
		return PatchyRenderHalfBlock
	}

	inFD := os.Stdin.Fd()
	outFD := os.Stdout.Fd()
	if !term.IsTerminal(inFD) || !term.IsTerminal(outFD) {
		return PatchyRenderHalfBlock
	}

	resp := probeTerminalCapabilities(inFD, outFD, kittyProbeTimeout)
	return parseTermGraphicsProbe(resp, os.Getenv)
}

// probeTerminalCapabilities temporarily puts stdin into raw mode, emits the combined
// Kitty + DA1 probe, and reads replies until DA1 completes or timeout expires.
func probeTerminalCapabilities(inFD, outFD uintptr, timeout time.Duration) string {
	oldState, err := term.MakeRaw(inFD)
	if err != nil {
		return ""
	}
	defer func() {
		_ = term.Restore(inFD, oldState)
	}()

	if _, err := unix.Write(int(outFD), []byte(kittyProbeSequence)); err != nil {
		return ""
	}

	var buf bytes.Buffer
	tmp := make([]byte, 256)
	deadline := time.Now().Add(timeout)
	fds := []unix.PollFd{{Fd: int32(inFD), Events: unix.POLLIN}}

	for {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			break
		}
		ms := int(remaining.Milliseconds())
		if ms < 1 {
			ms = 1
		}
		nReady, err := unix.Poll(fds, ms)
		if err != nil {
			if err == unix.EINTR {
				continue
			}
			break
		}
		if nReady <= 0 {
			break
		}
		if fds[0].Revents&unix.POLLIN != 0 {
			n, rerr := unix.Read(int(inFD), tmp)
			if n > 0 {
				buf.Write(tmp[:n])
				if hasDA1Response(buf.Bytes()) {
					break
				}
			}
			if rerr != nil {
				break
			}
		} else {
			break
		}
	}

	return buf.String()
}

// hasDA1Response reports whether b contains a Primary Device Attributes reply ("\x1b[?...c").
func hasDA1Response(b []byte) bool {
	offset := 0
	for offset < len(b) {
		idx := bytes.Index(b[offset:], []byte("\x1b[?"))
		if idx < 0 {
			return false
		}
		pos := offset + idx + 3
		matched := false
		for i := pos; i < len(b); i++ {
			c := b[i]
			if c == 'c' {
				matched = true
				break
			}
			if (c < '0' || c > '9') && c != ';' {
				break
			}
		}
		if matched {
			return true
		}
		offset = pos
	}
	return false
}

// parseTermGraphicsProbe inspects the Kitty Graphics query reply (and optional env hints).
// Because we render via standard Kitty direct placement (a=t / a=p / a=d), ANY terminal
// that confirms Kitty Graphics support (Muxus, Kitty, Ghostty, WezTerm, Konsole, etc.)
// renders the crisp full-resolution PNG sprite.
func parseTermGraphicsProbe(resp string, getenv func(string) string) PatchyRenderMode {
	if getenv == nil {
		getenv = func(string) string { return "" }
	}
	if strings.Contains(resp, "\x1b_G") && strings.Contains(resp, ";OK") {
		return PatchyRenderKitty
	}
	if getenv("KITTY_WINDOW_ID") != "" || getenv("GHOSTTY_RESOURCES_DIR") != "" {
		return PatchyRenderKitty
	}
	return PatchyRenderHalfBlock
}
