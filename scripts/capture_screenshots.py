#!/usr/bin/env python3
"""
Live PTY screenshot capture & pixel-accurate VT100 -> PNG renderer for srl-hud.

Drives a real `srl-hud` session inside `clab-srl-hud-leaf1` over a 140x40 PTY with
TERM=xterm-256color and COLORTERM=truecolor, decodes the raw ANSI stream through a
complete VT100/xterm-256color/TrueColor screen buffer emulator, and renders ultra-crisp
2x-retina PNG terminal screenshots via Playwright Chromium.

Usage:
    python3 scripts/capture_screenshots.py --test --out /path/to/test.png
    python3 scripts/capture_screenshots.py --all --out-dir /dir1 --copy-dir /dir2
"""

from __future__ import annotations

import argparse
import dataclasses
import fcntl
import html
import os
import pty
import re
import select
import shutil
import signal
import struct
import subprocess
import sys
import termios
import time
import unicodedata
from pathlib import Path
from typing import Dict, List, Optional, Tuple

from playwright.sync_api import sync_playwright

COLS = 140
ROWS = 40

# Modern high-contrast dark terminal theme (GitHub Dark / SR Linux HUD aesthetic)
DEFAULT_BG = "#0d1117"
DEFAULT_FG = "#e6edf3"
CHROME_BG = "#161b22"
CHROME_BORDER = "#30363d"
OUTER_BG = "#070a0f"

# Standard 16 ANSI colors (tuned for crisp dark-mode contrast)
ANSI_16 = [
    "#1c2128",  # 0  black
    "#f85149",  # 1  red
    "#3fb950",  # 2  green
    "#d29922",  # 3  yellow
    "#58a6ff",  # 4  blue
    "#bc8cff",  # 5  magenta
    "#39c5cf",  # 6  cyan
    "#b1bac4",  # 7  white
    "#6e7681",  # 8  bright black
    "#ff7b72",  # 9  bright red
    "#56d364",  # 10 bright green
    "#e3b341",  # 11 bright yellow
    "#79c0ff",  # 12 bright blue
    "#d2a8ff",  # 13 bright magenta
    "#56d4dd",  # 14 bright cyan
    "#f0f6fc",  # 15 bright white
]


def xterm_256_color(idx: int) -> str:
    """Return hex color string for an xterm-256 color index (0..255)."""
    if idx < 0:
        idx = 0
    if idx < 16:
        return ANSI_16[idx]
    if idx < 232:
        n = idx - 16
        r = n // 36
        g = (n % 36) // 6
        b = n % 6
        levels = [0, 95, 135, 175, 215, 255]
        return f"#{levels[r]:02x}{levels[g]:02x}{levels[b]:02x}"
    gray = 8 + (idx - 232) * 10
    gray = max(0, min(255, gray))
    return f"#{gray:02x}{gray:02x}{gray:02x}"


@dataclasses.dataclass
class CellStyle:
    fg: Optional[str] = None
    bg: Optional[str] = None
    bold: bool = False
    dim: bool = False
    italic: bool = False
    underline: bool = False
    reverse: bool = False
    strike: bool = False

    def copy(self) -> "CellStyle":
        return CellStyle(
            fg=self.fg,
            bg=self.bg,
            bold=self.bold,
            dim=self.dim,
            italic=self.italic,
            underline=self.underline,
            reverse=self.reverse,
            strike=self.strike,
        )


@dataclasses.dataclass
class Cell:
    ch: str = " "
    style: CellStyle = dataclasses.field(default_factory=CellStyle)
    wide_cont: bool = False  # trailing half of a double-width glyph


def char_display_width(ch: str) -> int:
    if not ch:
        return 0
    cp = ord(ch)
    if cp < 32 or (0x7F <= cp < 0xA0):
        return 0
    # Box drawing, block elements, geometric shapes, dingbats used in TUIs are width 1.
    if 0x2500 <= cp <= 0x259F or 0x25A0 <= cp <= 0x25FF or 0x2700 <= cp <= 0x27BF:
        return 1
    cat = unicodedata.category(ch)
    if cat in ("Mn", "Me", "Cf"):
        return 0
    ea = unicodedata.east_asian_width(ch)
    if ea in ("W", "F"):
        return 2
    return 1


class TerminalEmulator:
    """Complete VT100 / xterm-256color / 24-bit TrueColor screen buffer emulator."""

    def __init__(self, cols: int = COLS, rows: int = ROWS, respond_cb=None):
        self.cols = cols
        self.rows = rows
        self.respond_cb = respond_cb
        self.grid = self._make_grid()
        self.alt_grid: Optional[List[List[Cell]]] = None
        self.saved_main_cursor: Tuple[int, int] = (0, 0)
        self.in_alt_screen = False

        self.cx = 0
        self.cy = 0
        self.saved_cx = 0
        self.saved_cy = 0
        self.wrap_pending = False
        self.cursor_visible = True
        self.style = CellStyle()
        self.scroll_top = 0
        self.scroll_bottom = rows - 1

        # Incremental parser state
        self._utf8_buf = bytearray()
        self._state = "NORMAL"  # NORMAL, ESC, CSI, OSC, OSC_ESC, DCS, DCS_ESC, CHARSET
        self._csi_buf = ""
        self._osc_buf = ""

    def _make_grid(self) -> List[List[Cell]]:
        return [[Cell() for _ in range(self.cols)] for _ in range(self.rows)]

    def _blank_cell(self) -> Cell:
        # Preserve background on erase (BCE)
        st = CellStyle(bg=self.style.bg)
        return Cell(" ", st)

    def feed(self, data: bytes) -> None:
        """Feed raw PTY output bytes into the terminal emulator."""
        i = 0
        n = len(data)
        while i < n:
            b = data[i]
            i += 1

            # Handle UTF-8 continuation bytes if in progress
            if self._utf8_buf:
                if (b & 0xC0) == 0x80:
                    self._utf8_buf.append(b)
                    needed = self._utf8_expected_len(self._utf8_buf[0])
                    if len(self._utf8_buf) == needed:
                        try:
                            ch = self._utf8_buf.decode("utf-8", errors="replace")
                        except Exception:
                            ch = "\ufffd"
                        self._utf8_buf.clear()
                        for c in ch:
                            self._put_char(c)
                    continue
                else:
                    # Broken UTF-8 sequence; flush and reprocess current byte
                    self._utf8_buf.clear()

            if self._state == "NORMAL":
                if b == 0x1B:  # ESC
                    self._state = "ESC"
                elif b == 0x0D:  # CR
                    self.cx = 0
                    self.wrap_pending = False
                elif b == 0x0A or b == 0x0B or b == 0x0C:  # LF / VT / FF
                    self._linefeed()
                elif b == 0x08:  # BS
                    self.wrap_pending = False
                    if self.cx > 0:
                        self.cx -= 1
                elif b == 0x09:  # TAB
                    self.wrap_pending = False
                    self.cx = min(self.cols - 1, ((self.cx // 8) + 1) * 8)
                elif b == 0x07 or b == 0x00 or b == 0x0E or b == 0x0F:
                    pass  # BEL / NUL / SO / SI
                elif b >= 0xC0:
                    self._utf8_buf.append(b)
                elif 0x20 <= b <= 0x7E:
                    self._put_char(chr(b))
                # Ignore other C0 controls

            elif self._state == "ESC":
                if b == ord("["):
                    self._state = "CSI"
                    self._csi_buf = ""
                elif b == ord("]"):
                    self._state = "OSC"
                    self._osc_buf = ""
                elif b in (ord("P"), ord("_"), ord("^"), ord("X")):  # DCS / APC / PM / SOS
                    self._state = "DCS"
                elif b in (ord("("), ord(")"), ord("*"), ord("+")):
                    self._state = "CHARSET"
                elif b == ord("7"):  # DECSC
                    self.saved_cx, self.saved_cy = self.cx, self.cy
                    self._state = "NORMAL"
                elif b == ord("8"):  # DECRC
                    self.cx = max(0, min(self.cols - 1, self.saved_cx))
                    self.cy = max(0, min(self.rows - 1, self.saved_cy))
                    self.wrap_pending = False
                    self._state = "NORMAL"
                elif b == ord("M"):  # RI (Reverse Index)
                    self._reverse_index()
                    self._state = "NORMAL"
                elif b == ord("D"):  # IND
                    self._linefeed()
                    self._state = "NORMAL"
                elif b == ord("E"):  # NEL
                    self.cx = 0
                    self._linefeed()
                    self._state = "NORMAL"
                elif b == ord("c"):  # RIS (Full Reset)
                    self._reset()
                    self._state = "NORMAL"
                elif b in (ord("="), ord(">")):  # Keypad mode
                    self._state = "NORMAL"
                else:
                    self._state = "NORMAL"

            elif self._state == "CHARSET":
                self._state = "NORMAL"

            elif self._state == "CSI":
                if 0x40 <= b <= 0x7E:
                    self._handle_csi(self._csi_buf, chr(b))
                    self._state = "NORMAL"
                elif b == 0x1B:
                    self._state = "ESC"
                else:
                    self._csi_buf += chr(b)

            elif self._state == "OSC":
                if b == 0x07:  # BEL terminates OSC
                    self._handle_osc(self._osc_buf)
                    self._state = "NORMAL"
                elif b == 0x1B:
                    self._state = "OSC_ESC"
                else:
                    if len(self._osc_buf) < 4096:
                        self._osc_buf += chr(b)

            elif self._state == "OSC_ESC":
                if b == ord("\\"):  # ST
                    self._handle_osc(self._osc_buf)
                    self._state = "NORMAL"
                else:
                    self._state = "NORMAL"

            elif self._state == "DCS":
                if b == 0x1B:
                    self._state = "DCS_ESC"

            elif self._state == "DCS_ESC":
                if b == ord("\\"):
                    self._state = "NORMAL"
                else:
                    self._state = "DCS"

    @staticmethod
    def _utf8_expected_len(first: int) -> int:
        if (first & 0xE0) == 0xC0:
            return 2
        if (first & 0xF0) == 0xE0:
            return 3
        if (first & 0xF8) == 0xF0:
            return 4
        return 1

    def _reset(self) -> None:
        self.grid = self._make_grid()
        self.cx = 0
        self.cy = 0
        self.wrap_pending = False
        self.style = CellStyle()
        self.scroll_top = 0
        self.scroll_bottom = self.rows - 1
        self.cursor_visible = True

    def _put_char(self, ch: str) -> None:
        w = char_display_width(ch)
        if w == 0:
            return
        if self.wrap_pending:
            self.cx = 0
            self._linefeed()
            self.wrap_pending = False
        if w == 2 and self.cx == self.cols - 1:
            self.grid[self.cy][self.cx] = Cell(" ", self.style.copy())
            self.cx = 0
            self._linefeed()

        self.grid[self.cy][self.cx] = Cell(ch, self.style.copy(), wide_cont=False)
        if w == 2 and self.cx + 1 < self.cols:
            self.grid[self.cy][self.cx + 1] = Cell("", self.style.copy(), wide_cont=True)

        if self.cx + w >= self.cols:
            self.cx = self.cols - 1
            self.wrap_pending = True
        else:
            self.cx += w

    def _linefeed(self) -> None:
        self.wrap_pending = False
        if self.cy == self.scroll_bottom:
            self._scroll_up(1)
        elif self.cy < self.rows - 1:
            self.cy += 1

    def _reverse_index(self) -> None:
        self.wrap_pending = False
        if self.cy == self.scroll_top:
            self._scroll_down(1)
        elif self.cy > 0:
            self.cy -= 1

    def _scroll_up(self, count: int) -> None:
        count = max(1, min(count, self.scroll_bottom - self.scroll_top + 1))
        for _ in range(count):
            del self.grid[self.scroll_top]
            self.grid.insert(
                self.scroll_bottom, [self._blank_cell() for _ in range(self.cols)]
            )

    def _scroll_down(self, count: int) -> None:
        count = max(1, min(count, self.scroll_bottom - self.scroll_top + 1))
        for _ in range(count):
            del self.grid[self.scroll_bottom]
            self.grid.insert(
                self.scroll_top, [self._blank_cell() for _ in range(self.cols)]
            )

    def _handle_osc(self, buf: str) -> None:
        # Respond to OSC 11 (background color query) if lipgloss/termenv asks!
        if self.respond_cb:
            if buf == "11;?" or buf.startswith("11;?"):
                self.respond_cb(b"\x1b]11;rgb:0d0d/1111/1717\x1b\\")
            elif buf == "10;?" or buf.startswith("10;?"):
                self.respond_cb(b"\x1b]10;rgb:e6e6/eded/f3f3\x1b\\")

    def _parse_params(self, raw: str, default: int = 0) -> List[int]:
        if not raw:
            return [default]
        out: List[int] = []
        for part in raw.split(";"):
            part = part.strip()
            if not part:
                out.append(default)
            else:
                # Strip sub-params if any
                digits = part.split(":")[0]
                try:
                    out.append(int(digits))
                except ValueError:
                    out.append(default)
        return out

    def _handle_csi(self, raw: str, cmd: str) -> None:
        private = ""
        if raw and raw[0] in ("?", ">", "!", "<", "="):
            private = raw[0]
            body = raw[1:]
        else:
            body = raw

        if private == "?":
            params = self._parse_params(body, 0)
            if cmd in ("h", "l"):
                enable = cmd == "h"
                for p in params:
                    if p == 25:
                        self.cursor_visible = enable
                    elif p in (1049, 1047, 47):
                        if enable and not self.in_alt_screen:
                            self.alt_grid = self.grid
                            self.saved_main_cursor = (self.cx, self.cy)
                            self.grid = self._make_grid()
                            self.cx, self.cy = 0, 0
                            self.wrap_pending = False
                            self.in_alt_screen = True
                        elif not enable and self.in_alt_screen:
                            if self.alt_grid is not None:
                                self.grid = self.alt_grid
                                self.alt_grid = None
                            self.cx, self.cy = self.saved_main_cursor
                            self.wrap_pending = False
                            self.in_alt_screen = False
            return

        if private:
            return

        if cmd == "m":
            self._handle_sgr(body)
            return

        if cmd in ("H", "f"):  # CUP
            params = self._parse_params(body, 1)
            row = (params[0] if len(params) >= 1 and params[0] > 0 else 1) - 1
            col = (params[1] if len(params) >= 2 and params[1] > 0 else 1) - 1
            self.cy = max(0, min(self.rows - 1, row))
            self.cx = max(0, min(self.cols - 1, col))
            self.wrap_pending = False
        elif cmd == "A":  # CUU
            n = max(1, self._parse_params(body, 1)[0])
            self.cy = max(0, self.cy - n)
            self.wrap_pending = False
        elif cmd == "B":  # CUD
            n = max(1, self._parse_params(body, 1)[0])
            self.cy = min(self.rows - 1, self.cy + n)
            self.wrap_pending = False
        elif cmd == "C":  # CUF
            n = max(1, self._parse_params(body, 1)[0])
            self.cx = min(self.cols - 1, self.cx + n)
            self.wrap_pending = False
        elif cmd == "D":  # CUB
            n = max(1, self._parse_params(body, 1)[0])
            self.cx = max(0, self.cx - n)
            self.wrap_pending = False
        elif cmd == "E":  # CNL
            n = max(1, self._parse_params(body, 1)[0])
            self.cy = min(self.rows - 1, self.cy + n)
            self.cx = 0
            self.wrap_pending = False
        elif cmd == "F":  # CPL
            n = max(1, self._parse_params(body, 1)[0])
            self.cy = max(0, self.cy - n)
            self.cx = 0
            self.wrap_pending = False
        elif cmd == "G":  # CHA
            col = max(1, self._parse_params(body, 1)[0]) - 1
            self.cx = max(0, min(self.cols - 1, col))
            self.wrap_pending = False
        elif cmd == "d":  # VPA
            row = max(1, self._parse_params(body, 1)[0]) - 1
            self.cy = max(0, min(self.rows - 1, row))
            self.wrap_pending = False
        elif cmd == "J":  # ED
            mode = self._parse_params(body, 0)[0]
            if mode == 0:
                for x in range(self.cx, self.cols):
                    self.grid[self.cy][x] = self._blank_cell()
                for y in range(self.cy + 1, self.rows):
                    self.grid[y] = [self._blank_cell() for _ in range(self.cols)]
            elif mode == 1:
                for y in range(0, self.cy):
                    self.grid[y] = [self._blank_cell() for _ in range(self.cols)]
                for x in range(0, self.cx + 1):
                    self.grid[self.cy][x] = self._blank_cell()
            elif mode in (2, 3):
                self.grid = [
                    [self._blank_cell() for _ in range(self.cols)]
                    for _ in range(self.rows)
                ]
        elif cmd == "K":  # EL
            mode = self._parse_params(body, 0)[0]
            if mode == 0:
                for x in range(self.cx, self.cols):
                    self.grid[self.cy][x] = self._blank_cell()
            elif mode == 1:
                for x in range(0, self.cx + 1):
                    self.grid[self.cy][x] = self._blank_cell()
            elif mode == 2:
                self.grid[self.cy] = [self._blank_cell() for _ in range(self.cols)]
        elif cmd == "X":  # ECH
            n = max(1, self._parse_params(body, 1)[0])
            for x in range(self.cx, min(self.cols, self.cx + n)):
                self.grid[self.cy][x] = self._blank_cell()
        elif cmd == "L":  # IL
            n = max(1, self._parse_params(body, 1)[0])
            if self.scroll_top <= self.cy <= self.scroll_bottom:
                for _ in range(min(n, self.scroll_bottom - self.cy + 1)):
                    del self.grid[self.scroll_bottom]
                    self.grid.insert(
                        self.cy, [self._blank_cell() for _ in range(self.cols)]
                    )
        elif cmd == "M":  # DL
            n = max(1, self._parse_params(body, 1)[0])
            if self.scroll_top <= self.cy <= self.scroll_bottom:
                for _ in range(min(n, self.scroll_bottom - self.cy + 1)):
                    del self.grid[self.cy]
                    self.grid.insert(
                        self.scroll_bottom,
                        [self._blank_cell() for _ in range(self.cols)],
                    )
        elif cmd == "P":  # DCH
            n = max(1, self._parse_params(body, 1)[0])
            row = self.grid[self.cy]
            del row[self.cx : self.cx + n]
            while len(row) < self.cols:
                row.append(self._blank_cell())
        elif cmd == "@":  # ICH
            n = max(1, self._parse_params(body, 1)[0])
            row = self.grid[self.cy]
            for _ in range(n):
                row.insert(self.cx, self._blank_cell())
            del row[self.cols :]
        elif cmd == "S":  # SU
            self._scroll_up(max(1, self._parse_params(body, 1)[0]))
        elif cmd == "T":  # SD
            self._scroll_down(max(1, self._parse_params(body, 1)[0]))
        elif cmd == "r":  # DECSTBM
            params = self._parse_params(body, 0)
            top = (params[0] if len(params) >= 1 and params[0] > 0 else 1) - 1
            bot = (
                params[1] if len(params) >= 2 and params[1] > 0 else self.rows
            ) - 1
            if 0 <= top < bot < self.rows:
                self.scroll_top = top
                self.scroll_bottom = bot
            else:
                self.scroll_top = 0
                self.scroll_bottom = self.rows - 1
            self.cx, self.cy = 0, 0
            self.wrap_pending = False
        elif cmd == "s":
            self.saved_cx, self.saved_cy = self.cx, self.cy
        elif cmd == "u":
            self.cx = max(0, min(self.cols - 1, self.saved_cx))
            self.cy = max(0, min(self.rows - 1, self.saved_cy))
            self.wrap_pending = False
        elif cmd == "n":  # DSR
            if self.respond_cb and body == "6":
                resp = f"\x1b[{self.cy + 1};{self.cx + 1}R".encode("ascii")
                self.respond_cb(resp)

    def _handle_sgr(self, body: str) -> None:
        if not body:
            self.style = CellStyle()
            return
        tokens = body.split(";")
        i = 0
        while i < len(tokens):
            tok = tokens[i]
            if ":" in tok:
                sub = tok.split(":")
                try:
                    code = int(sub[0] or "0")
                except ValueError:
                    i += 1
                    continue
                if code in (38, 48):
                    color = self._parse_colon_color(sub[1:])
                    if color is not None:
                        if code == 38:
                            self.style.fg = color
                        else:
                            self.style.bg = color
                    i += 1
                    continue
                tok = sub[0]

            try:
                p = int(tok) if tok else 0
            except ValueError:
                i += 1
                continue

            if p == 0:
                self.style = CellStyle()
            elif p == 1:
                self.style.bold = True
            elif p == 2:
                self.style.dim = True
            elif p == 3:
                self.style.italic = True
            elif p == 4:
                self.style.underline = True
            elif p == 7:
                self.style.reverse = True
            elif p == 9:
                self.style.strike = True
            elif p == 22:
                self.style.bold = False
                self.style.dim = False
            elif p == 23:
                self.style.italic = False
            elif p == 24:
                self.style.underline = False
            elif p == 27:
                self.style.reverse = False
            elif p == 29:
                self.style.strike = False
            elif 30 <= p <= 37:
                self.style.fg = ANSI_16[p - 30]
            elif p == 39:
                self.style.fg = None
            elif 40 <= p <= 47:
                self.style.bg = ANSI_16[p - 40]
            elif p == 49:
                self.style.bg = None
            elif 90 <= p <= 97:
                self.style.fg = ANSI_16[8 + (p - 90)]
            elif 100 <= p <= 107:
                self.style.bg = ANSI_16[8 + (p - 100)]
            elif p in (38, 48):
                if i + 1 < len(tokens):
                    mode = tokens[i + 1]
                    if mode == "5" and i + 2 < len(tokens):
                        try:
                            cidx = int(tokens[i + 2])
                            col = xterm_256_color(cidx)
                            if p == 38:
                                self.style.fg = col
                            else:
                                self.style.bg = col
                        except ValueError:
                            pass
                        i += 2
                    elif mode == "2" and i + 4 < len(tokens):
                        try:
                            r = max(0, min(255, int(tokens[i + 2])))
                            g = max(0, min(255, int(tokens[i + 3])))
                            b = max(0, min(255, int(tokens[i + 4])))
                            col = f"#{r:02x}{g:02x}{b:02x}"
                            if p == 38:
                                self.style.fg = col
                            else:
                                self.style.bg = col
                        except ValueError:
                            pass
                        i += 4
            i += 1

    @staticmethod
    def _parse_colon_color(parts: List[str]) -> Optional[str]:
        if not parts:
            return None
        if parts[0] == "5" and len(parts) >= 2:
            try:
                return xterm_256_color(int(parts[1]))
            except ValueError:
                return None
        if parts[0] == "2":
            # 38:2:cs:r:g:b or 38:2:r:g:b
            nums = parts[1:]
            if len(nums) >= 4:
                nums = nums[1:4]
            if len(nums) >= 3:
                try:
                    r = max(0, min(255, int(nums[0] or "0")))
                    g = max(0, min(255, int(nums[1] or "0")))
                    b = max(0, min(255, int(nums[2] or "0")))
                    return f"#{r:02x}{g:02x}{b:02x}"
                except ValueError:
                    return None
        return None

    def plain_lines(self) -> List[str]:
        return [
            "".join(cell.ch for cell in row if not cell.wide_cont)
            for row in self.grid
        ]

    def find_text(
        self, needle: str, max_col: Optional[int] = None
    ) -> Optional[Tuple[int, int]]:
        """Return (row, col) 0-indexed of the LAST matching occurrence of needle on screen."""
        found: Optional[Tuple[int, int]] = None
        for r, line in enumerate(self.plain_lines()):
            search_line = line[:max_col] if max_col is not None else line
            idx = search_line.find(needle)
            if idx != -1:
                found = (r, idx)
        return found


# Crisp vector SVG definitions for box-drawing characters (100% seamless cell join!)
# ViewBox is 0 0 10 20 (matching ~1:2 monospace cell aspect ratio).
BOX_DRAWING_SVGS: Dict[str, str] = {
    "─": '<line x1="0" y1="10" x2="10" y2="10"/>',
    "━": '<line x1="0" y1="10" x2="10" y2="10" stroke-width="2.2"/>',
    "│": '<line x1="5" y1="0" x2="5" y2="20"/>',
    "┃": '<line x1="5" y1="0" x2="5" y2="20" stroke-width="2.2"/>',
    "┌": '<path d="M 5 20 L 5 10 L 10 10" fill="none"/>',
    "┐": '<path d="M 0 10 L 5 10 L 5 20" fill="none"/>',
    "└": '<path d="M 5 0 L 5 10 L 10 10" fill="none"/>',
    "┘": '<path d="M 0 10 L 5 10 L 5 0" fill="none"/>',
    "├": '<line x1="5" y1="0" x2="5" y2="20"/><line x1="5" y1="10" x2="10" y2="10"/>',
    "┤": '<line x1="5" y1="0" x2="5" y2="20"/><line x1="0" y1="10" x2="5" y2="10"/>',
    "┬": '<line x1="0" y1="10" x2="10" y2="10"/><line x1="5" y1="10" x2="5" y2="20"/>',
    "┴": '<line x1="0" y1="10" x2="10" y2="10"/><line x1="5" y1="0" x2="5" y2="10"/>',
    "┼": '<line x1="0" y1="10" x2="10" y2="10"/><line x1="5" y1="0" x2="5" y2="20"/>',
    "╭": '<path d="M 5 20 L 5 13 Q 5 10 8 10 L 10 10" fill="none"/>',
    "╮": '<path d="M 0 10 L 2 10 Q 5 10 5 13 L 5 20" fill="none"/>',
    "╰": '<path d="M 5 0 L 5 7 Q 5 10 8 10 L 10 10" fill="none"/>',
    "╯": '<path d="M 0 10 L 2 10 Q 5 10 5 7 L 5 0" fill="none"/>',
}


def render_emulator_to_html(emu: TerminalEmulator, title: str) -> str:
    """Convert the 140x40 VT100 screen grid into pixel-exact HTML with seamless SVG box lines."""
    cell_w = 8.4  # px at 14px DejaVu Sans Mono
    cell_h = 18.0  # px line height

    rows_html: List[str] = []
    for r, row in enumerate(emu.grid):
        parts: List[str] = []
        c = 0
        while c < emu.cols:
            cell = row[c]
            if cell.wide_cont:
                c += 1
                continue

            is_cursor = emu.cursor_visible and r == emu.cy and c == emu.cx
            st = cell.style
            fg = st.fg or DEFAULT_FG
            bg = st.bg
            if st.reverse or is_cursor:
                fg, bg = (bg or DEFAULT_BG), fg

            css_bits: List[str] = []
            if fg != DEFAULT_FG:
                css_bits.append(f"color:{fg}")
            if bg is not None:
                css_bits.append(f"background:{bg}")
            if st.bold:
                css_bits.append("font-weight:700")
            if st.dim:
                css_bits.append("opacity:0.62")
            if st.italic:
                css_bits.append("font-style:italic")
            deco: List[str] = []
            if st.underline:
                deco.append("underline")
            if st.strike:
                deco.append("line-through")
            if deco:
                css_bits.append(f"text-decoration:{' '.join(deco)}")

            if cell.ch in BOX_DRAWING_SVGS:
                svg_inner = BOX_DRAWING_SVGS[cell.ch]
                stroke_w = "1.65" if st.bold else "1.2"
                bg_style = f"background:{bg};" if bg is not None else ""
                op_style = "opacity:0.62;" if st.dim else ""
                parts.append(
                    f'<span class="box" style="{bg_style}{op_style}">'
                    f'<svg viewBox="0 0 10 20" preserveAspectRatio="none" '
                    f'stroke="{fg}" stroke-width="{stroke_w}" stroke-linecap="square">'
                    f"{svg_inner}</svg></span>"
                )
                c += 1
                continue

            # Coalesce adjacent plain text cells sharing exact same style (and not cursor/box)
            run_chars = [cell.ch]
            next_c = c + 1
            while next_c < emu.cols:
                nc = row[next_c]
                if nc.wide_cont:
                    next_c += 1
                    continue
                if emu.cursor_visible and r == emu.cy and next_c == emu.cx:
                    break
                if nc.ch in BOX_DRAWING_SVGS:
                    break
                if nc.style != st or is_cursor:
                    break
                run_chars.append(nc.ch)
                next_c += 1

            text = html.escape("".join(run_chars))
            if css_bits:
                parts.append(f'<span style="{";".join(css_bits)}">{text}</span>')
            else:
                parts.append(text)
            c = next_c

        rows_html.append(f'<div class="row">{"".join(parts)}</div>')

    grid_w = round(emu.cols * cell_w, 2)
    grid_h = round(emu.rows * cell_h, 2)
    escaped_title = html.escape(title)

    return f"""<!DOCTYPE html>
<html>
<head>
<meta charset="utf-8">
<style>
  * {{ box-sizing: border-box; margin: 0; padding: 0; }}
  html, body {{
    background: {OUTER_BG};
    display: inline-block;
    padding: 14px;
    font-family: "DejaVu Sans Mono", "Noto Sans Mono", monospace;
    -webkit-font-smoothing: antialiased;
    text-rendering: geometricPrecision;
  }}
  .window {{
    background: {DEFAULT_BG};
    border: 1px solid {CHROME_BORDER};
    border-radius: 10px;
    overflow: hidden;
    box-shadow: 0 14px 36px rgba(0, 0, 0, 0.55);
    display: inline-block;
  }}
  .titlebar {{
    height: 30px;
    background: {CHROME_BG};
    border-bottom: 1px solid {CHROME_BORDER};
    display: flex;
    align-items: center;
    padding: 0 12px;
    position: relative;
    user-select: none;
  }}
  .dots {{
    display: flex;
    gap: 7px;
  }}
  .dot {{
    width: 11px;
    height: 11px;
    border-radius: 50%;
  }}
  .dot.red {{ background: #ff5f56; }}
  .dot.yellow {{ background: #ffbd2e; }}
  .dot.green {{ background: #27c93f; }}
  .title {{
    position: absolute;
    left: 50%;
    transform: translateX(-50%);
    color: #8b949e;
    font-size: 12px;
    font-weight: 600;
    letter-spacing: 0.2px;
    white-space: nowrap;
  }}
  .screen {{
    width: {grid_w}px;
    height: {grid_h}px;
    margin: 10px 12px 12px 12px;
    background: {DEFAULT_BG};
    color: {DEFAULT_FG};
    font-family: "DejaVu Sans Mono", "Noto Sans Mono", monospace;
    font-size: 13.9px;
    line-height: {cell_h}px;
    font-variant-ligatures: none;
    overflow: hidden;
  }}
  .row {{
    height: {cell_h}px;
    line-height: {cell_h}px;
    display: block;
    white-space: pre;
    overflow: hidden;
  }}
  .box {{
    display: inline-block;
    width: {cell_w}px;
    height: {cell_h}px;
    vertical-align: top;
    line-height: 0;
  }}
  .box svg {{
    width: 100%;
    height: 100%;
    display: block;
  }}
</style>
</head>
<body>
  <div class="window">
    <div class="titlebar">
      <div class="dots">
        <div class="dot red"></div>
        <div class="dot yellow"></div>
        <div class="dot green"></div>
      </div>
      <div class="title">{escaped_title}</div>
    </div>
    <div class="screen">{"".join(rows_html)}</div>
  </div>
</body>
</html>
"""


class LiveSrlHudSession:
    """Drives a real srl-hud PTY inside clab-srl-hud-leaf1 at 140x40."""

    def __init__(
        self,
        container: str = "clab-srl-hud-leaf1",
        with_creds: bool = True,
    ):
        self.container = container
        self.with_creds = with_creds
        self.master_fd: Optional[int] = None
        self.proc: Optional[subprocess.Popen] = None
        self.emu = TerminalEmulator(COLS, ROWS, respond_cb=self._write_raw)

    def _write_raw(self, data: bytes) -> None:
        if self.master_fd is not None:
            try:
                os.write(self.master_fd, data)
            except OSError:
                pass

    def start(self) -> None:
        master_fd, slave_fd = pty.openpty()
        winsize = struct.pack("HHHH", ROWS, COLS, 0, 0)
        fcntl.ioctl(slave_fd, termios.TIOCSWINSZ, winsize)
        fcntl.ioctl(master_fd, termios.TIOCSWINSZ, winsize)

        cmd = [
            "docker",
            "exec",
            "-it",
            "-e",
            "TERM=xterm-256color",
            "-e",
            "COLORTERM=truecolor",
            "-e",
            f"COLUMNS={COLS}",
            "-e",
            f"LINES={ROWS}",
        ]
        if self.with_creds:
            user = os.environ.get("SRL_HUD_USER", "admin")
            password = os.environ.get("SRL_HUD_PASS", "")
            if not password:
                raise RuntimeError("SRL_HUD_PASS environment variable must be set when with_creds=True")
            cmd += [
                "-e",
                f"SRL_HUD_USER={user}",
                "-e",
                f"SRL_HUD_PASS={password}",
            ]
        cmd += [
            self.container,
            "/usr/local/bin/srl-hud",
        ]
        self.proc = subprocess.Popen(
            cmd,
            stdin=slave_fd,
            stdout=slave_fd,
            stderr=slave_fd,
            close_fds=True,
            preexec_fn=os.setsid,
        )
        os.close(slave_fd)
        self.master_fd = master_fd
        os.set_blocking(master_fd, False)

    def drain(self, duration: float = 0.5, quiet_gap: float = 0.25) -> None:
        """Read PTY output until `duration` elapses OR output goes quiet for `quiet_gap`."""
        assert self.master_fd is not None
        deadline = time.monotonic() + duration
        last_rx = time.monotonic()
        got_any = False
        while True:
            now = time.monotonic()
            if now >= deadline:
                break
            if got_any and (now - last_rx) >= quiet_gap:
                break
            wait = min(0.05, max(0.01, deadline - now))
            r, _, _ = select.select([self.master_fd], [], [], wait)
            if r:
                try:
                    chunk = os.read(self.master_fd, 65536)
                    if not chunk:
                        break
                    self.emu.feed(chunk)
                    last_rx = time.monotonic()
                    got_any = True
                except BlockingIOError:
                    pass
                except OSError:
                    break

    def wait_for(
        self,
        needle: str,
        timeout: float = 12.0,
        settle: float = 0.55,
        exclude: Optional[str] = None,
    ) -> bool:
        """Pump PTY output until `needle` appears on screen (and `exclude` is absent)."""
        assert self.master_fd is not None
        deadline = time.monotonic() + timeout
        while time.monotonic() < deadline:
            r, _, _ = select.select([self.master_fd], [], [], 0.05)
            if r:
                try:
                    chunk = os.read(self.master_fd, 65536)
                    if not chunk:
                        break
                    self.emu.feed(chunk)
                except BlockingIOError:
                    pass
                except OSError:
                    break
            text = "\n".join(self.emu.plain_lines())
            if needle in text and (exclude is None or exclude not in text):
                self.drain(duration=settle, quiet_gap=0.25)
                return True
        return False

    def send(self, text: str, delay_after: float = 0.25) -> None:
        self._write_raw(text.encode("utf-8"))
        if delay_after > 0:
            self.drain(duration=delay_after, quiet_gap=0.15)

    def send_slow(self, text: str, char_delay: float = 0.025) -> None:
        """Type character-by-character like a real human operator."""
        for ch in text:
            self._write_raw(ch.encode("utf-8"))
            self.drain(duration=char_delay, quiet_gap=char_delay)

    def send_click(self, col_0: int, row_0: int, delay_after: float = 0.8) -> None:
        """Send SGR 1006 left mouse click at 0-indexed (col, row)."""
        c1 = col_0 + 1
        r1 = row_0 + 1
        seq = f"\x1b[<0;{c1};{r1}M\x1b[<0;{c1};{r1}m"
        self.send(seq, delay_after=delay_after)

    def close(self) -> None:
        if self.master_fd is not None:
            try:
                os.write(self.master_fd, b"\x03\x04")
            except OSError:
                pass
            time.sleep(0.1)
            try:
                os.close(self.master_fd)
            except OSError:
                pass
            self.master_fd = None
        if self.proc is not None:
            try:
                os.killpg(os.getpgid(self.proc.pid), signal.SIGTERM)
            except Exception:
                pass
            try:
                self.proc.wait(timeout=2)
            except Exception:
                try:
                    os.killpg(os.getpgid(self.proc.pid), signal.SIGKILL)
                except Exception:
                    pass
            self.proc = None


class BrowserRenderer:
    """Reuses a single headless Chromium instance to render HTML screens to 2x PNGs."""

    def __init__(self):
        self._pw = None
        self._browser = None
        self._page = None

    def __enter__(self) -> "BrowserRenderer":
        self._pw = sync_playwright().start()
        clean_env = {k: v for k, v in os.environ.items() if k != "DISPLAY"}
        self._browser = self._pw.chromium.launch(env=clean_env)
        ctx = self._browser.new_context(
            viewport={"width": 1600, "height": 1100},
            device_scale_factor=2,
        )
        self._page = ctx.new_page()
        return self

    def __exit__(self, exc_type, exc, tb) -> None:
        if self._browser:
            self._browser.close()
        if self._pw:
            self._pw.stop()

    def render_png(self, emu: TerminalEmulator, out_path: Path, title: str) -> None:
        assert self._page is not None
        out_path.parent.mkdir(parents=True, exist_ok=True)
        html_doc = render_emulator_to_html(emu, title=title)
        self._page.set_content(html_doc, wait_until="load")
        # Screenshot the body wrapper with exact clip geometry (avoids scroll-stability hangs)
        box = self._page.locator("body").bounding_box()
        if box:
            self._page.screenshot(path=str(out_path), clip=box, animations="disabled")
        else:
            self._page.screenshot(path=str(out_path), animations="disabled")


def dump_screen_debug(emu: TerminalEmulator, label: str) -> None:
    print(f"\n=== SCREEN [{label}] ===", file=sys.stderr)
    for i, line in enumerate(emu.plain_lines()):
        print(f"{i:02d}: {line}", file=sys.stderr)


def capture_test_screenshot(out_path: Path) -> None:
    """Phase 1 smoke test: start live srl-hud, wait for prompt + HUD, render 1 PNG."""
    sess = LiveSrlHudSession()
    try:
        sess.start()
        ok = sess.wait_for("leaf1#", timeout=15.0, settle=0.8)
        if not ok:
            dump_screen_debug(sess.emu, "startup-timeout")
            raise RuntimeError("Timed out waiting for sr_cli prompt")
        # Wait for schema / HUD to be fully rendered
        sess.drain(duration=1.0, quiet_gap=0.4)
        with BrowserRenderer() as br:
            br.render_png(sess.emu, out_path, "srl-hud — admin@leaf1 (140×40)")
        print(f"[ok] Saved test screenshot -> {out_path}")
    finally:
        sess.close()


def capture_all_screenshots(
    out_dir: Path,
    copy_dir: Optional[Path] = None,
    shots: Optional[set[str]] = None,
) -> List[Path]:
    """Capture crisp 140x40 showcase screenshots from live leaf1 (shots 01..09)."""
    selected = shots if shots else {"01", "02", "03", "04", "05", "06", "07", "08", "09"}
    saved: List[Path] = []
    out_dir.mkdir(parents=True, exist_ok=True)
    if copy_dir is not None:
        copy_dir.mkdir(parents=True, exist_ok=True)

    def save_shot(br: BrowserRenderer, emu: TerminalEmulator, filename: str, title: str) -> None:
        dest = out_dir / filename
        br.render_png(emu, dest, title)
        if copy_dir is not None:
            shutil.copy2(dest, copy_dir / filename)
        saved.append(dest)
        print(f"[ok] Captured {filename} -> {dest}")

    with BrowserRenderer() as br:
        need_auth_session = bool(selected & {"01", "02", "03", "04", "05", "06", "07", "08"})
        if need_auth_session:
            sess = LiveSrlHudSession(with_creds=True)
            try:
                sess.start()
                assert sess.wait_for("leaf1#", timeout=15.0, settle=0.9)

                # --------------------------------------------------------------
                # Shot 1: 01-cli-overview.png
                # --------------------------------------------------------------
                if "01" in selected:
                    sess.send("info from state system information version\r", delay_after=1.0)
                    sess.wait_for("v26.", timeout=6.0, settle=0.6)
                    sess.send("enter candidate\r", delay_after=0.9)
                    sess.wait_for("candidate", timeout=6.0, settle=0.8)
                    save_shot(
                        br,
                        sess.emu,
                        "01-cli-overview.png",
                        "srl-hud — admin@leaf1 — Context Overview HUD",
                    )
                elif selected & {"02", "03", "04"}:
                    sess.send("enter candidate\r", delay_after=0.9)
                    sess.wait_for("candidate", timeout=6.0, settle=0.6)

                # --------------------------------------------------------------
                # Shot 2: 02-interfaces-hud.png
                # --------------------------------------------------------------
                if "02" in selected:
                    sess.send("network-instance vrf-cust\r", delay_after=0.8)
                    sess.wait_for("vrf-cust", timeout=6.0, settle=0.5)
                    sess.send_slow("interface ")
                    sess.wait_for("[FREE]", timeout=8.0, settle=0.8, exclude="Loading")
                    save_shot(
                        br,
                        sess.emu,
                        "02-interfaces-hud.png",
                        "srl-hud — admin@leaf1 — Contextual Interfaces HUD",
                    )
                    sess.send("\x15", delay_after=0.3)
                    sess.send("/\r", delay_after=0.6)

                # --------------------------------------------------------------
                # Shot 3: 03-routing-policy-peek.png
                # --------------------------------------------------------------
                if "03" in selected:
                    sess.send(
                        "network-instance default protocols bgp group SPINES\r",
                        delay_after=0.8,
                    )
                    sess.wait_for("group SPINES", timeout=6.0, settle=0.5)
                    sess.send_slow("import-policy ")
                    sess.wait_for("IMPORT-SPINE", timeout=8.0, settle=0.6, exclude="Loading")
                    sess.send("\x1d", delay_after=0.25)  # Ctrl+]
                    for _ in range(3):
                        sess.send("\x1b[B", delay_after=0.25)  # Down arrow
                    sess.wait_for("FABRIC-UNDERLAY", timeout=8.0, settle=0.8, exclude="Loading")
                    sess.send("\x1b", delay_after=0.35)  # Esc back to CLI focus
                    save_shot(
                        br,
                        sess.emu,
                        "03-routing-policy-peek.png",
                        "srl-hud — admin@leaf1 — Routing Policy & Prefix-Set Peek",
                    )
                    sess.send("\x15", delay_after=0.3)
                    sess.send("/\r", delay_after=0.6)

                # --------------------------------------------------------------
                # Shot 4: 04-scoped-leafref-object-preview.png
                # network-instance vrf-cust protocols bgp neighbor 192.168.100.2 -> typing `peer-group `
                # --------------------------------------------------------------
                if "04" in selected:
                    sess.send(
                        "network-instance vrf-cust protocols bgp neighbor 192.168.100.2\r",
                        delay_after=0.8,
                    )
                    sess.wait_for("192.168.100.2", timeout=6.0, settle=0.5)
                    sess.send_slow("peer-group ")
                    sess.wait_for("CUST-PEERS", timeout=8.0, settle=1.0, exclude="Loading")
                    save_shot(
                        br,
                        sess.emu,
                        "04-scoped-leafref-object-preview.png",
                        "srl-hud — admin@leaf1 — Scoped Leafref & Live Object Preview",
                    )
                    sess.send("\x15", delay_after=0.3)

                if selected & {"01", "02", "03", "04"} and selected & {"05", "06", "07", "08"}:
                    sess.send("discard now\r", delay_after=0.5)
                    sess.send("exit all\r", delay_after=0.6)
                    sess.send("\x0c", delay_after=0.4)  # Ctrl+L clean screen

                # --------------------------------------------------------------
                # Shot 5: 05-yang-xray-click.png
                # --------------------------------------------------------------
                if "05" in selected:
                    sess.send("info interface ethernet-1/1\r", delay_after=1.0)
                    sess.wait_for("Uplink to spine1", timeout=6.0, settle=0.7)
                    pos = sess.emu.find_text('description "Uplink to spine1"', max_col=82)
                    if pos is None:
                        pos = sess.emu.find_text("address 10.0.1.1/31", max_col=82)
                    if pos is None:
                        dump_screen_debug(sess.emu, "shot5-target-not-found")
                        raise RuntimeError("Could not locate clickable line for Shot 5")
                    row_0, col_0 = pos
                    sess.send_click(col_0 + 2, row_0, delay_after=1.2)
                    sess.wait_for("gNMI", timeout=8.0, settle=0.8, exclude="Loading")
                    save_shot(
                        br,
                        sess.emu,
                        "05-yang-xray-click.png",
                        "srl-hud — admin@leaf1 — Click-to-Inspect YANG X-Ray",
                    )

                # --------------------------------------------------------------
                # Shot 7: 07-live-interface-subscribe.png
                # Realtime gNMI Subscribe Live Interface + LLDP + stats card
                # --------------------------------------------------------------
                if "07" in selected:
                    # Ensure HUD is on Context tab and screen is tidy
                    sess.send("exit all\r", delay_after=0.5)
                    sess.send("\x0c", delay_after=0.4)
                    sess.send("interface ethernet-1/1\r", delay_after=0.8)
                    assert sess.wait_for("LIVE INTERFACE", timeout=8.0, settle=1.0)
                    sess.send("info\r", delay_after=0.9)
                    sess.wait_for("Uplink to spine1", timeout=6.0, settle=0.9)
                    # Wait for live subscribe badge to be settled
                    sess.wait_for("● LIVE", timeout=6.0, settle=0.6)
                    save_shot(
                        br,
                        sess.emu,
                        "07-live-interface-subscribe.png",
                        "srl-hud — admin@leaf1 — Realtime gNMI Subscribe Live Interface",
                    )

                # --------------------------------------------------------------
                # Shot 8: 08-live-bgp-subscribe.png
                # Realtime gNMI Subscribe Live BGP Neighbor Table card
                # --------------------------------------------------------------
                if "08" in selected:
                    sess.send("/\r", delay_after=0.5)
                    sess.send("\x0c", delay_after=0.4)
                    sess.send("network-instance default protocols bgp\r", delay_after=0.8)
                    assert sess.wait_for("LIVE BGP", timeout=8.0, settle=1.0)
                    sess.send("info group SPINES\r", delay_after=0.9)
                    sess.wait_for("IMPORT-SPINE", timeout=6.0, settle=0.9)
                    sess.wait_for("● LIVE", timeout=6.0, settle=0.6)
                    save_shot(
                        br,
                        sess.emu,
                        "08-live-bgp-subscribe.png",
                        "srl-hud — admin@leaf1 — Realtime gNMI Subscribe Live BGP Neighbors",
                    )

                # --------------------------------------------------------------
                # Shot 6: 06-hud-collapsed.png
                # (Run after 07/08 so HUD stays open for them!)
                # --------------------------------------------------------------
                if "06" in selected:
                    sess.send("exit all\r", delay_after=0.5)
                    sess.send("\x1bOQ", delay_after=0.7)  # F2
                    sess.send("\x0c", delay_after=0.4)
                    sess.send("show network-instance summary\r", delay_after=1.0)
                    sess.wait_for("vrf-cust", timeout=6.0, settle=0.7)
                    save_shot(
                        br,
                        sess.emu,
                        "06-hud-collapsed.png",
                        "srl-hud — admin@leaf1 — Collapsed HUD (Full-Width sr_cli)",
                    )
            finally:
                sess.close()

        # ------------------------------------------------------------------
        # Shot 9: 09-f4-auth-modal.png
        # One-key F4 In-TUI masked gNMI login modal launched from YANG-only mode
        # ------------------------------------------------------------------
        if "09" in selected:
            sess_unauth = LiveSrlHudSession(with_creds=False)
            try:
                sess_unauth.start()
                assert sess_unauth.wait_for("leaf1#", timeout=15.0, settle=0.9)
                assert sess_unauth.wait_for("YANG-only", timeout=8.0, settle=0.5)
                sess_unauth.send("\x1b[17~", delay_after=0.6)  # F6
                assert sess_unauth.wait_for("gNMI Login", timeout=6.0, settle=0.4)
                # Populate Username ("admin") if blank, then Tab to Password and enter masked demo secret
                if "Username: admin" not in "\n".join(sess_unauth.emu.plain_lines()):
                    sess_unauth.send_slow("admin")
                sess_unauth.send("\t", delay_after=0.25)
                sess_unauth.send_slow("**********")
                sess_unauth.wait_for("••••••••••", timeout=5.0, settle=0.6)
                save_shot(
                    br,
                    sess_unauth.emu,
                    "09-f4-auth-modal.png",
                    "srl-hud — admin@leaf1 — F4 In-TUI gNMI Login Modal",
                )
            finally:
                sess_unauth.close()

    return saved


def main() -> int:
    ap = argparse.ArgumentParser(description="Capture pixel-accurate srl-hud screenshots")
    ap.add_argument("--test", action="store_true", help="Capture 1 smoke-test screenshot")
    ap.add_argument("--all", action="store_true", help="Capture showcase screenshots")
    ap.add_argument(
        "--shots",
        type=str,
        default="",
        help="Comma-separated shot IDs to capture with --all (e.g. 04,07,08,09)",
    )
    ap.add_argument("--out", type=Path, help="Output PNG path for --test")
    ap.add_argument("--out-dir", type=Path, help="Primary output directory for --all")
    ap.add_argument("--copy-dir", type=Path, help="Secondary copy directory for --all")
    args = ap.parse_args()

    if args.test:
        out = args.out or Path("test-srl-hud.png")
        capture_test_screenshot(out)
        return 0
    if args.all:
        if not args.out_dir:
            ap.error("--out-dir is required with --all")
        shots = (
            {s.strip().zfill(2) for s in args.shots.split(",") if s.strip()}
            if args.shots
            else None
        )
        capture_all_screenshots(args.out_dir, args.copy_dir, shots=shots)
        return 0

    ap.print_help()
    return 1


if __name__ == "__main__":
    sys.exit(main())
