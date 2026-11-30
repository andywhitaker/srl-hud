package parser

import (
	"regexp"
	"strings"

	"srl-hud/internal/model"
)

var (
	// Matches SR Linux prompt header lines, e.g.:
	//   --{ running }--[ / ]--
	//   --{ * candidate shared default }--[ / network-instance default protocols bgp ]--
	//   --{ + candidate private }--[ / interface ethernet-1/1 ]--
	//   --{ +* candidate private my-cand }--[ / ]--
	srlHeaderRe = regexp.MustCompile(`^\s*-+\{\s*(.*?)\s*\}-+\[\s*(.*?)\s*\]-+\s*$`)

	// Matches SR Linux command prompt lines (both v26+ "A:user@host#" and classic "A:host#"), e.g.:
	//   A:root@leaf1# set interface ethernet-1/1
	//   A:leaf1#
	//   B:admin@srl-leaf-01.lab# info flat
	srlCmdPromptRe = regexp.MustCompile(`^([A-Za-z0-9]+):(?:([A-Za-z0-9._-]+)@)?([A-Za-z0-9._-]+)#(?: (.*))?$`)

	// Matches SR Linux right-aligned bottom clock toolbar line (e.g. "      Mon 22:16").
	srlClockToolbarRe = regexp.MustCompile(`^\s*(?:(?:Mon|Tue|Wed|Thu|Fri|Sat|Sun)\s+\d{1,2}:\d{2}(?::\d{2})?|\d{4}-\d{2}-\d{2}\s+\d{1,2}:\d{2}(?::\d{2})?)\s*$`)

	// Matches pager prompts such as --More--, --More-- (42%), (END), lines 1-24.
	pagerRe = regexp.MustCompile(`(?i)^\s*(?:--\s*More\s*--(?:\s*\(\d+%\))?|\(END\)|lines\s+\d+-\d+.*)\s*$`)

	// Matches common Linux bash/sh prompts on SR Linux nodes:
	//   admin@leaf1:~$ cmd
	//   root@leaf1:/opt/srlinux# cmd
	//   [admin@leaf1 ~]$ cmd
	//   bash-5.1# cmd
	bashPromptAtRe      = regexp.MustCompile(`^\[?([A-Za-z0-9._-]+)@([A-Za-z0-9._-]+)(?::[^\s\]$#]*|\s+[^\]]*)\]?[\$#](?: (.*))?$`)
	bashPromptGenericRe = regexp.MustCompile(`^(?:bash|sh)-[0-9.]+[\$#](?: (.*))?$`)

	// Matches sr_cli prompt_toolkit ghost placeholder tokens like "<name>", "<ip-prefix>".
	ghostPlaceholderRe = regexp.MustCompile(`^<[A-Za-z0-9._-]+>$`)
)

// srlHeaderInfo holds the parsed fields of a "--{ ... }--[ ... ]--" prompt header.
type srlHeaderInfo struct {
	Datastore     string
	CandidateMode string
	CandidateName string
	Dirty         bool
	PromptFlags   string
	PromptPath    []string
	RawLine       string
}

// parseSRLHeader parses a "--{ ... }--[ ... ]--" header line.
func parseSRLHeader(line string) (srlHeaderInfo, bool) {
	clean := StripANSI(line)
	m := srlHeaderRe.FindStringSubmatch(clean)
	if m == nil {
		return srlHeaderInfo{}, false
	}

	info := srlHeaderInfo{
		RawLine: strings.TrimSpace(clean),
	}

	// Parse datastore section inside { ... }.
	statusFields := strings.Fields(m[1])
	idx := 0
	if idx < len(statusFields) && isPromptFlagToken(statusFields[idx]) {
		info.PromptFlags = statusFields[idx]
		info.Dirty = strings.Contains(info.PromptFlags, "*")
		idx++
	}
	if idx < len(statusFields) {
		switch statusFields[idx] {
		case model.DatastoreRunning:
			info.Datastore = model.DatastoreRunning
			idx++
		case model.DatastoreCandidate:
			info.Datastore = model.DatastoreCandidate
			idx++
			if idx < len(statusFields) {
				switch statusFields[idx] {
				case model.CandidateShared, model.CandidatePrivate:
					info.CandidateMode = statusFields[idx]
					idx++
				default:
					// Some candidate modes or names (e.g. "exclusive" or custom name).
					info.CandidateMode = statusFields[idx]
					idx++
				}
			}
			if idx < len(statusFields) {
				info.CandidateName = statusFields[idx]
			}
		default:
			// Fallback if flags were fused or unrecognized datastore label.
			info.Datastore = statusFields[idx]
		}
	}

	// Parse path section inside [ ... ].
	info.PromptPath = parseBracketPath(m[2])
	return info, true
}

func isPromptFlagToken(tok string) bool {
	if tok == "" {
		return false
	}
	for _, r := range tok {
		switch r {
		case '*', '+', '!', '-':
			continue
		default:
			return false
		}
	}
	return true
}

// parseBracketPath converts the inside of "[ / network-instance default protocols bgp ]"
// into normalized path segments. Root "/" yields an empty slice.
func parseBracketPath(raw string) []string {
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == "/" {
		return []string{}
	}
	toks, _ := Tokenize(raw)
	out := make([]string, 0, len(toks))
	for _, tok := range toks {
		if tok.Text == "/" {
			continue
		}
		if !tok.Quoted && strings.HasPrefix(tok.Text, "/") {
			parts := splitLeadingSlashToken(tok.Text)
			out = append(out, parts...)
			continue
		}
		out = append(out, tok.Text)
	}
	return out
}

// parseSRLCmdPrompt parses an SR Linux "A:leaf1# <cmd>" or "A:root@leaf1# <cmd>" prompt line.
func parseSRLCmdPrompt(line string) (slot, user, host, rawCmd string, ok bool) {
	clean := StripANSI(line)
	m := srlCmdPromptRe.FindStringSubmatch(clean)
	if m == nil {
		return "", "", "", "", false
	}
	return m[1], m[2], m[3], m[4], true
}

// isClockToolbarLine reports whether line is the SR Linux prompt_toolkit bottom clock toolbar
// (e.g. right-aligned "Mon 22:16").
func isClockToolbarLine(line string) bool {
	clean := StripANSI(line)
	return srlClockToolbarRe.MatchString(clean)
}

// isPagerLine reports whether line looks like an SR Linux or less pager prompt.
func isPagerLine(line string) bool {
	clean := StripANSI(line)
	return pagerRe.MatchString(clean)
}

// parseBashPrompt parses common bash/sh prompt lines.
func parseBashPrompt(line string) (host, rawCmd string, ok bool) {
	clean := StripANSI(line)
	if m := bashPromptAtRe.FindStringSubmatch(clean); m != nil {
		return m[2], m[3], true
	}
	if m := bashPromptGenericRe.FindStringSubmatch(clean); m != nil {
		return "", m[1], true
	}
	return "", "", false
}

// ParsePromptAndLine inspects terminal screen lines around cursorRow and returns
// the parsed SR Linux CLIContext (datastore, mode, dirty flag, prompt path, active command,
// resolved ActivePath, current token, and trailing space status).
func ParsePromptAndLine(lines []string, cursorRow int) model.CLIContext {
	ctx := model.CLIContext{
		Mode:      model.CLIModeUnknown,
		PromptRow: -1,
	}
	if len(lines) == 0 {
		return ctx
	}

	if cursorRow < 0 || cursorRow >= len(lines) {
		cursorRow = len(lines) - 1
	}

	// If cursorRow points at a blank line or SR Linux bottom clock toolbar (common in
	// full-height VT screen dumps), walk upward to the nearest non-empty content line.
	targetRow := cursorRow
	for targetRow > 0 {
		trimmed := strings.TrimSpace(StripANSI(lines[targetRow]))
		if trimmed == "" || isClockToolbarLine(lines[targetRow]) {
			targetRow--
			continue
		}
		break
	}

	line := StripANSI(lines[targetRow])

	// 1. Detect pager mode (--More--, (END), etc.).
	if isPagerLine(line) {
		ctx.Mode = model.CLIModePager
		ctx.PromptRow = targetRow
		// Enrich with the nearest enclosing SR Linux prompt header above.
		if hdr, slot, user, host, ok := findEnclosingPrompt(lines, targetRow-1); ok {
			applyHeader(&ctx, hdr)
			ctx.SlotPrefix = slot
			ctx.Username = user
			ctx.Hostname = host
		}
		return ctx
	}

	// 2. Detect SR Linux command prompt line: "A:leaf1# <cmd>" or "A:root@leaf1# <cmd>"
	if slot, user, host, rawCmd, ok := parseSRLCmdPrompt(line); ok {
		ctx.Mode = model.CLIModeCLI
		ctx.SlotPrefix = slot
		ctx.Username = user
		ctx.Hostname = host
		ctx.PromptRow = targetRow
		if hdr, ok := findHeaderDirectlyAbove(lines, targetRow); ok {
			applyHeader(&ctx, hdr)
		}
		populateCommandContext(&ctx, rawCmd)
		return ctx
	}

	// 3. Detect if cursor is sitting directly on a "--{ ... }--[ ... ]--" header line
	// (single-line or soft-wrapped across multiple terminal rows).
	if hdr, _, ok := parseWrappedSRLHeaderAt(lines, targetRow); ok {
		ctx.Mode = model.CLIModeCLI
		ctx.PromptRow = targetRow
		applyHeader(&ctx, hdr)
		ctx.ActivePath = append([]string{}, hdr.PromptPath...)
		return ctx
	}

	// 4. Detect bash prompt fallback.
	if host, rawCmd, ok := parseBashPrompt(line); ok {
		ctx.Mode = model.CLIModeBash
		ctx.Hostname = host
		ctx.PromptRow = targetRow
		populateBashCommand(&ctx, rawCmd)
		return ctx
	}

	// 5. Unknown line: still attach enclosing prompt metadata if visible above,
	// without falsely claiming Mode == cli.
	if hdr, slot, user, host, ok := findEnclosingPrompt(lines, targetRow-1); ok {
		applyHeader(&ctx, hdr)
		ctx.SlotPrefix = slot
		ctx.Username = user
		ctx.Hostname = host
	}
	return ctx
}

func applyHeader(ctx *model.CLIContext, hdr srlHeaderInfo) {
	ctx.Datastore = hdr.Datastore
	ctx.CandidateMode = hdr.CandidateMode
	ctx.CandidateName = hdr.CandidateName
	ctx.Dirty = hdr.Dirty
	ctx.PromptFlags = hdr.PromptFlags
	ctx.PromptPath = append([]string{}, hdr.PromptPath...)
	ctx.RawPromptLine = hdr.RawLine
}

// joinWrappedHeaderLines joins contiguous lines of a soft-wrapped "--{ ... }--[ ... ]--" header.
func joinWrappedHeaderLines(parts []string) string {
	var sb strings.Builder
	for i, part := range parts {
		if i == 0 {
			sb.WriteString(strings.TrimLeft(part, " \t"))
			continue
		}
		prev := sb.String()
		trimmedNext := strings.TrimLeft(part, " \t")
		if trimmedNext == "" {
			continue
		}
		// Keep direct adjacency when the wrap split punctuation like "]--" or "--{",
		// otherwise insert a space if not already separated by whitespace.
		needsSpace := len(prev) > 0 &&
			prev[len(prev)-1] != ' ' &&
			prev[len(prev)-1] != '\t' &&
			prev[len(prev)-1] != '-' &&
			prev[len(prev)-1] != ']' &&
			trimmedNext[0] != '-'
		if needsSpace {
			sb.WriteByte(' ')
		}
		sb.WriteString(trimmedNext)
	}
	return sb.String()
}

// parseWrappedSRLHeaderAt checks whether row endRow is a complete "--{ ... }--[ ... ]--"
// header line or the final line of a soft-wrapped multi-line SR Linux header (up to 4 lines).
func parseWrappedSRLHeaderAt(lines []string, endRow int) (hdr srlHeaderInfo, startRow int, ok bool) {
	if endRow < 0 || endRow >= len(lines) {
		return srlHeaderInfo{}, -1, false
	}
	last := StripANSI(lines[endRow])
	if h, match := parseSRLHeader(last); match {
		return h, endRow, true
	}

	trimmedLast := strings.TrimSpace(last)
	if trimmedLast == "" {
		return srlHeaderInfo{}, -1, false
	}
	// Only attempt upward multi-line join when endRow plausibly terminates a header (e.g. "]--", "--", "-").
	if !strings.HasSuffix(trimmedLast, "-") && !strings.Contains(trimmedLast, "]--") {
		return srlHeaderInfo{}, -1, false
	}

	const maxWrapLines = 4
	parts := []string{last}
	for r := endRow - 1; r >= 0 && len(parts) < maxWrapLines; r-- {
		raw := StripANSI(lines[r])
		if strings.TrimSpace(raw) == "" {
			break
		}
		if _, _, _, _, isCmd := parseSRLCmdPrompt(raw); isCmd {
			break
		}
		parts = append([]string{raw}, parts...)
		joined := joinWrappedHeaderLines(parts)
		if h, match := parseSRLHeader(joined); match {
			return h, r, true
		}
	}
	return srlHeaderInfo{}, -1, false
}

// findHeaderDirectlyAbove scans up to 3 lines above cmdRow for a "--{ ... }--[ ... ]--" header
// (including soft-wrapped multi-line headers), stopping if another command prompt is encountered.
func findHeaderDirectlyAbove(lines []string, cmdRow int) (srlHeaderInfo, bool) {
	for r := cmdRow - 1; r >= 0 && r >= cmdRow-3; r-- {
		raw := StripANSI(lines[r])
		if strings.TrimSpace(raw) == "" {
			continue
		}
		if hdr, _, ok := parseWrappedSRLHeaderAt(lines, r); ok {
			return hdr, true
		}
		if _, _, _, _, ok := parseSRLCmdPrompt(raw); ok {
			return srlHeaderInfo{}, false
		}
	}
	return srlHeaderInfo{}, false
}

// findEnclosingPrompt scans upward from startRow to locate the nearest SR Linux
// prompt header (including soft-wrapped headers) and optional "A:[user@]host#" line.
func findEnclosingPrompt(lines []string, startRow int) (hdr srlHeaderInfo, slot, user, host string, ok bool) {
	if startRow >= len(lines) {
		startRow = len(lines) - 1
	}
	foundHost := false
	for r := startRow; r >= 0; r-- {
		raw := StripANSI(lines[r])
		if !foundHost {
			if s, u, h, _, match := parseSRLCmdPrompt(raw); match {
				slot = s
				user = u
				host = h
				foundHost = true
				if hInfo, hOk := findHeaderDirectlyAbove(lines, r); hOk {
					return hInfo, slot, user, host, true
				}
				continue
			}
		}
		if hInfo, _, hOk := parseWrappedSRLHeaderAt(lines, r); hOk {
			return hInfo, slot, user, host, true
		}
	}
	return srlHeaderInfo{}, slot, user, host, false
}

func populateBashCommand(ctx *model.CLIContext, rawCmd string) {
	ctx.RawCommandLine = rawCmd
	toks, unclosed := Tokenize(rawCmd)
	ctx.Tokens = tokenTexts(toks)
	ctx.TrailingSpace = len(toks) > 0 && !unclosed && hasTrailingSpace(rawCmd)
	if len(ctx.Tokens) > 0 && !ctx.TrailingSpace {
		ctx.CurrentToken = ctx.Tokens[len(ctx.Tokens)-1]
	}
}

func populateCommandContext(ctx *model.CLIContext, rawCmd string) {
	ctx.RawCommandLine = rawCmd
	toks, unclosed := Tokenize(rawCmd)

	// Defensively strip trailing sr_cli prompt_toolkit ghost placeholders (e.g. "<name>")
	// if they were not already trimmed at the cursor column by the terminal caller.
	strippedPlaceholder := false
	for len(toks) > 0 && !toks[len(toks)-1].Quoted && ghostPlaceholderRe.MatchString(toks[len(toks)-1].Text) {
		toks = toks[:len(toks)-1]
		strippedPlaceholder = true
	}

	ctx.Tokens = tokenTexts(toks)
	ctx.TrailingSpace = len(toks) > 0 && !unclosed && (strippedPlaceholder || hasTrailingSpace(rawCmd))
	if len(ctx.Tokens) > 0 && !ctx.TrailingSpace {
		ctx.CurrentToken = ctx.Tokens[len(ctx.Tokens)-1]
	}

	cmd, active := resolveActivePath(ctx.PromptPath, toks)
	ctx.Command = cmd
	ctx.ActivePath = active
}

func hasTrailingSpace(s string) bool {
	if s == "" {
		return false
	}
	last := s[len(s)-1]
	return last == ' ' || last == '\t'
}

// resolveActivePath combines the current PromptPath with typed CLI command tokens,
// handling SR Linux verbs, modifiers, pipes, absolute '/', '..', and 'top'.
func resolveActivePath(promptPath []string, toks []Token) (command string, active []string) {
	base := make([]string, len(promptPath))
	copy(base, promptPath)

	if len(toks) == 0 {
		return "", base
	}

	// Stop before pipe modifier '|'.
	end := len(toks)
	for i, t := range toks {
		if !t.Quoted && t.Text == "|" {
			end = i
			break
		}
	}
	toks = toks[:end]
	if len(toks) == 0 {
		return "", base
	}

	first := toks[0].Text
	pathStart := 0

	switch first {
	case "set", "delete", "annotate", "tree", "compare", "diff":
		command = first
		pathStart = 1

	case "enter":
		command = first
		pathStart = 1
		// "enter candidate [shared|private] [name]" and "enter running" switch datastores, not YANG paths.
		if len(toks) >= 2 && (toks[1].Text == "candidate" || toks[1].Text == "running") {
			return command, base
		}

	case "info":
		command = first
		pathStart = 1
		// Skip SR Linux info modifiers: flat, detail, with-context, from <running|state|candidate|startup>.
		for pathStart < len(toks) {
			t := toks[pathStart].Text
			if t == "flat" || t == "detail" || t == "with-context" || t == "json" {
				pathStart++
				continue
			}
			if t == "from" && pathStart+1 < len(toks) {
				pathStart += 2
				continue
			}
			break
		}

	case "show":
		command = first
		pathStart = 1

	case "top":
		command = first
		base = []string{}
		pathStart = 1

	case "exit", "back", "up":
		command = first
		if len(toks) >= 2 && toks[1].Text == "all" {
			return command, []string{}
		}
		if len(base) > 0 {
			return command, base[:len(base)-1]
		}
		return command, []string{}

	case "commit", "discard", "save", "quit", "help", "environment", "pwc", "tools", "bash":
		command = first
		return command, base
	}

	for i := pathStart; i < len(toks); i++ {
		tok := toks[i]
		if !tok.Quoted && (tok.Text == "[" || tok.Text == "]" || tok.Text == "{" || tok.Text == "}" || tok.Text == ";") {
			continue
		}
		if !tok.Quoted && tok.Text == "/" {
			base = base[:0]
			continue
		}
		if !tok.Quoted && strings.HasPrefix(tok.Text, "/") {
			base = base[:0]
			base = append(base, splitLeadingSlashToken(tok.Text)...)
			continue
		}
		if !tok.Quoted && (tok.Text == ".." || strings.HasPrefix(tok.Text, "../")) {
			parts := strings.Split(tok.Text, "/")
			for _, p := range parts {
				switch p {
				case "", ".":
					continue
				case "..":
					if len(base) > 0 {
						base = base[:len(base)-1]
					}
				default:
					base = append(base, p)
				}
			}
			continue
		}
		base = append(base, tok.Text)
	}

	return command, base
}

// splitLeadingSlashToken splits a token starting with '/' (e.g. "/interface/subinterface"
// or "/interface") while preserving embedded slashes inside interface names such as
// "ethernet-1/1" or "ethernet-1/1.0".
func splitLeadingSlashToken(tok string) []string {
	trimmed := strings.TrimPrefix(tok, "/")
	if trimmed == "" {
		return nil
	}
	if !strings.Contains(trimmed, "/") {
		return []string{trimmed}
	}
	rawParts := strings.Split(trimmed, "/")
	out := make([]string, 0, len(rawParts))
	for i := 0; i < len(rawParts); i++ {
		part := rawParts[i]
		if part == "" {
			continue
		}
		// Preserve SR Linux interface names like "ethernet-1/1" or "ethernet-1/1.0"
		// where the previous segment ends with "-<digits>" and the next starts with a digit.
		if i+1 < len(rawParts) && looksLikeInterfacePrefix(part) && startsWithDigit(rawParts[i+1]) {
			out = append(out, part+"/"+rawParts[i+1])
			i++
			continue
		}
		out = append(out, part)
	}
	return out
}

func looksLikeInterfacePrefix(s string) bool {
	dash := strings.LastIndexByte(s, '-')
	if dash <= 0 || dash >= len(s)-1 {
		return false
	}
	prefix := s[:dash]
	suffix := s[dash+1:]
	if prefix != "ethernet" && prefix != "e" {
		return false
	}
	for _, r := range suffix {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

func startsWithDigit(s string) bool {
	return len(s) > 0 && s[0] >= '0' && s[0] <= '9'
}
