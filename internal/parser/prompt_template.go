package parser

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"

	"srl-hud/internal/model"
)

// DefaultSRLinuxRCPath is the system-wide SR Linux CLI environment TOML file generated
// from /system/cli/environment.
const DefaultSRLinuxRCPath = "/etc/opt/srlinux/srlinux.rc"

// PromptTemplate is a compiled matcher derived from an SR Linux [prompt] TOML template
// (from /etc/opt/srlinux/srlinux.rc and/or ~/.srlinuxrc).
type PromptTemplate struct {
	Raw          string
	headerRes    []*regexp.Regexp
	inputRe      *regexp.Regexp
	hasPWC       bool
	isXPathPWC   bool
	hasMode      bool
	hasDirty     bool
	isStockStyle bool
}

var activeCustomPrompt atomic.Pointer[PromptTemplate]

// SetCustomPromptTemplate installs (or clears when nil) a compiled custom SR Linux prompt
// template used by ParsePromptAndLineWithWidth before falling back to the built-in default parser.
func SetCustomPromptTemplate(tmpl *PromptTemplate) {
	activeCustomPrompt.Store(tmpl)
}

// CustomPromptTemplate returns the currently active custom PromptTemplate, if any.
func CustomPromptTemplate() *PromptTemplate {
	return activeCustomPrompt.Load()
}

// LoadDefaultSRLinuxPromptTemplate loads and compiles the active SR Linux [prompt] template
// from /etc/opt/srlinux/srlinux.rc and ~/.srlinuxrc (later file overrides earlier).
// If no custom prompt is found or the prompt uses the stock SR Linux "--{ ... }--[ ... ]--"
// format, it leaves the built-in default parser active and returns (nil, nil).
func LoadDefaultSRLinuxPromptTemplate() (*PromptTemplate, error) {
	paths := []string{DefaultSRLinuxRCPath}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		paths = append(paths, filepath.Join(home, ".srlinuxrc"))
	}
	tmpl, err := LoadPromptTemplateFromRCFiles(paths...)
	if err != nil || tmpl == nil {
		return nil, err
	}
	if tmpl.isStockStyle {
		return nil, nil
	}
	SetCustomPromptTemplate(tmpl)
	return tmpl, nil
}

// LoadPromptTemplateFromRCFiles reads one or more SR Linux TOML rc files in order
// (later files override earlier ones) and compiles the effective [prompt] value.
func LoadPromptTemplateFromRCFiles(paths ...string) (*PromptTemplate, error) {
	var rawPrompt string
	found := false
	for _, p := range paths {
		data, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		if val, ok := extractPromptValueFromTOML(string(data)); ok && strings.TrimSpace(val) != "" {
			rawPrompt = val
			found = true
		}
	}
	if !found {
		return nil, nil
	}
	return CompilePromptTemplate(rawPrompt)
}

// extractPromptValueFromTOML extracts the `value = ...` string under the `[prompt]`
// section of an SR Linux TOML rc file without requiring external TOML dependencies.
func extractPromptValueFromTOML(content string) (string, bool) {
	section := ""
	lines := strings.Split(strings.ReplaceAll(content, "\r\n", "\n"), "\n")
	for _, rawLine := range lines {
		line := strings.TrimSpace(rawLine)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			section = strings.TrimSpace(line[1 : len(line)-1])
			continue
		}
		if section != "prompt" {
			continue
		}
		eq := strings.IndexByte(line, '=')
		if eq < 0 {
			continue
		}
		key := strings.TrimSpace(line[:eq])
		if key != "value" {
			continue
		}
		valRaw := strings.TrimSpace(line[eq+1:])
		if val, ok := parseTOMLString(valRaw); ok {
			return val, true
		}
	}
	return "", false
}

func parseTOMLString(raw string) (string, bool) {
	if len(raw) < 2 {
		return "", false
	}
	// Single-quoted TOML literal string: '...'
	if raw[0] == '\'' {
		end := strings.IndexByte(raw[1:], '\'')
		if end >= 0 {
			return raw[1 : 1+end], true
		}
		return "", false
	}
	// Double-quoted TOML basic string: "..." (strip trailing inline # comment outside quotes).
	if raw[0] == '"' {
		escaped := false
		for i := 1; i < len(raw); i++ {
			if escaped {
				escaped = false
				continue
			}
			if raw[i] == '\\' {
				escaped = true
				continue
			}
			if raw[i] == '"' {
				quoted := raw[:i+1]
				unquoted, err := strconv.Unquote(quoted)
				if err != nil {
					return "", false
				}
				return unquoted, true
			}
		}
	}
	return "", false
}

// CompilePromptTemplate compiles an SR Linux [prompt] template string (e.g. from
// /etc/opt/srlinux/srlinux.rc or ~/.srlinuxrc) into regular expressions that extract
// datastore mode, dirty flag, working context path (pwc), hostname, and active CLI input.
func CompilePromptTemplate(raw string) (*PromptTemplate, error) {
	normalized := strings.ReplaceAll(raw, "\r\n", "\n")
	rawLines := strings.Split(normalized, "\n")
	var lines []string
	for _, l := range rawLines {
		if strings.TrimSpace(l) != "" {
			lines = append(lines, l)
		}
	}
	if len(lines) == 0 {
		return nil, fmt.Errorf("empty prompt template")
	}

	tmpl := &PromptTemplate{
		Raw: raw,
	}

	// Detect the stock SR Linux default header pattern so stock setups continue using the
	// built-in soft-wrap-aware header parser directly.
	if len(lines) >= 2 && strings.Contains(lines[0], "--{{") && strings.Contains(lines[0], "}}--[") && strings.Contains(lines[0], "{pwc}") {
		tmpl.isStockStyle = true
	}

	for i, line := range lines {
		isLast := i == len(lines)-1
		pattern, meta := compilePromptTemplateLine(line, isLast)
		re, err := regexp.Compile(pattern)
		if err != nil {
			return nil, fmt.Errorf("compile prompt line %d (%q): %w", i, line, err)
		}
		if meta.hasPWC {
			tmpl.hasPWC = true
		}
		if meta.isXPathPWC {
			tmpl.isXPathPWC = true
		}
		if meta.hasMode {
			tmpl.hasMode = true
		}
		if meta.hasDirty {
			tmpl.hasDirty = true
		}
		if isLast {
			tmpl.inputRe = re
		} else {
			tmpl.headerRes = append(tmpl.headerRes, re)
		}
	}

	// Require at least {pwc} and a mode placeholder so incomplete custom prompts don't
	// hijack parsing with broken/empty context.
	if !tmpl.hasPWC || !tmpl.hasMode {
		return nil, fmt.Errorf("custom prompt template must include {pwc} and a mode placeholder ({mode_and_session} or {mode})")
	}

	return tmpl, nil
}

type lineCompileMeta struct {
	hasPWC     bool
	isXPathPWC bool
	hasMode    bool
	hasDirty   bool
}

func compilePromptTemplateLine(line string, isInputLine bool) (string, lineCompileMeta) {
	var (
		b    strings.Builder
		meta lineCompileMeta
	)
	if isInputLine {
		b.WriteString(`^`)
	} else {
		b.WriteString(`^\s*`)
	}

	trailingSpace := false
	work := line
	if isInputLine && strings.HasSuffix(work, " ") {
		trailingSpace = true
		work = strings.TrimRight(work, " ")
	} else if !isInputLine {
		work = strings.TrimSpace(work)
	}

	usedGroup := make(map[string]bool)
	named := func(name, expr string) string {
		if usedGroup[name] {
			return "(?:" + expr + ")"
		}
		usedGroup[name] = true
		return "(?P<" + name + ">" + expr + ")"
	}

	for i := 0; i < len(work); {
		ch := work[i]
		// Escaped literal braces: "{{" -> "{", "}}" -> "}"
		if ch == '{' && i+1 < len(work) && work[i+1] == '{' {
			b.WriteString(regexp.QuoteMeta("{"))
			i += 2
			continue
		}
		if ch == '}' && i+1 < len(work) && work[i+1] == '}' {
			b.WriteString(regexp.QuoteMeta("}"))
			i += 2
			continue
		}
		if ch == '{' {
			end := strings.IndexByte(work[i+1:], '}')
			if end >= 0 {
				token := strings.TrimSpace(work[i+1 : i+1+end])
				// Strip optional SR Linux style/color spec (e.g. "{pwc:cyan}" -> "pwc").
				if colon := strings.IndexByte(token, ':'); colon >= 0 {
					token = strings.TrimSpace(token[:colon])
				}
				switch token {
				case "pwc":
					meta.hasPWC = true
					b.WriteString(named("pwc", `.*?`))
				case "xpath_pwc":
					meta.hasPWC = true
					meta.isXPathPWC = true
					b.WriteString(named("pwc", `.*?`))
				case "mode_and_session", "mode_and_session_type":
					meta.hasMode = true
					b.WriteString(named("mode", `(?:running|state|show|candidate(?:\s+[^\s\]\}\)]+)*)`))
				case "mode":
					meta.hasMode = true
					b.WriteString(named("mode", `(?:running|state|show|candidate)`))
				case "modified_flags", "modified", "modified_with_change_count":
					meta.hasDirty = true
					b.WriteString(named("dirty", `(?:[*+!]+(?:\(\d+\))?\s*)?`))
				case "short_yang_models":
					b.WriteString(`(?:(?:oc|srl)\s+)?`)
				case "host", "fqdn":
					b.WriteString(named("host", `[A-Za-z0-9._-]+`))
				case "aaa_user", "user":
					b.WriteString(named("user", `[A-Za-z0-9._-]+`))
				case "hw_slot":
					b.WriteString(named("slot", `[A-Za-z0-9]+`))
				case "short_redundancy":
					b.WriteString(`(?:[a-zA-Z])?`)
				default:
					b.WriteString(`.*?`)
				}
				i = i + 1 + end + 1
				continue
			}
		}
		// Literal character.
		if ch == ' ' {
			b.WriteString(`\s+`)
		} else {
			b.WriteString(regexp.QuoteMeta(string(ch)))
		}
		i++
	}

	if isInputLine {
		if trailingSpace {
			b.WriteString(`(?: (?P<cmd>.*))?$`)
		} else {
			b.WriteString(`(?P<cmd>.*)$`)
		}
	} else {
		b.WriteString(`\s*$`)
	}
	return b.String(), meta
}

// MatchScreen attempts to match this custom PromptTemplate at targetRow in lines.
func (t *PromptTemplate) MatchScreen(lines []string, targetRow int, paneWidth int) (model.CLIContext, bool) {
	if t == nil || t.inputRe == nil || targetRow < 0 || targetRow >= len(lines) {
		return model.CLIContext{}, false
	}

	line := StripANSI(lines[targetRow])
	inMatch := t.inputRe.FindStringSubmatch(line)
	if inMatch == nil {
		return model.CLIContext{}, false
	}

	ctx := model.CLIContext{
		Mode:      model.CLIModeCLI,
		PromptRow: targetRow,
	}

	rawCmd := ""
	gotPWC := false
	gotMode := false

	applyGroups := func(re *regexp.Regexp, sub []string) {
		for idx, name := range re.SubexpNames() {
			if idx == 0 || name == "" || idx >= len(sub) {
				continue
			}
			val := sub[idx]
			switch name {
			case "cmd":
				rawCmd = val
			case "pwc":
				gotPWC = true
				ctx.PromptPath = parseTemplatePWC(val, t.isXPathPWC)
			case "mode":
				gotMode = true
				applyTemplateMode(&ctx, val)
			case "dirty":
				if strings.TrimSpace(val) != "" {
					ctx.PromptFlags = strings.TrimSpace(val)
					ctx.Dirty = strings.Contains(val, "*")
				}
			case "host":
				ctx.Hostname = strings.TrimSpace(val)
			case "user":
				ctx.Username = strings.TrimSpace(val)
			case "slot":
				ctx.SlotPrefix = strings.TrimSpace(val)
			}
		}
	}

	applyGroups(t.inputRe, inMatch)

	// Match multi-line header line(s) immediately above targetRow.
	if len(t.headerRes) > 0 {
		rowIdx := targetRow - 1
		for hi := len(t.headerRes) - 1; hi >= 0; hi-- {
			// Skip at most one blank separator line above input if present.
			for rowIdx >= 0 && strings.TrimSpace(StripANSI(lines[rowIdx])) == "" {
				rowIdx--
			}
			if rowIdx < 0 {
				return model.CLIContext{}, false
			}
			hdrRe := t.headerRes[hi]
			matched := false
			// Try single line first, then join up to 3 contiguous rows for soft-wrapped custom headers.
			for span := 1; span <= 3 && rowIdx-span+1 >= 0; span++ {
				startRow := rowIdx - span + 1
				var candidate string
				if span == 1 {
					candidate = StripANSI(lines[rowIdx])
				} else {
					parts := make([]string, 0, span)
					for r := startRow; r <= rowIdx; r++ {
						parts = append(parts, StripANSI(lines[r]))
					}
					candidate = joinWrappedHeaderLinesWithWidth(parts, paneWidth)
				}
				if hm := hdrRe.FindStringSubmatch(candidate); hm != nil {
					applyGroups(hdrRe, hm)
					ctx.RawPromptLine = strings.TrimSpace(candidate)
					rowIdx = startRow - 1
					matched = true
					break
				}
			}
			if !matched {
				return model.CLIContext{}, false
			}
		}
	} else {
		ctx.RawPromptLine = strings.TrimSpace(line)
	}

	if !gotPWC || !gotMode {
		return model.CLIContext{}, false
	}

	populateCommandContext(&ctx, rawCmd)
	return ctx, true
}

func parseTemplatePWC(raw string, isXPath bool) []string {
	s := strings.TrimSpace(raw)
	if s == "" || s == "/" {
		return nil
	}
	if isXPath {
		return parseXPathPWC(s)
	}
	return parseBracketPath(s)
}

// parseXPathPWC converts SR Linux {xpath_pwc} strings such as
// "/interface[name=ethernet-1/1]/subinterface[index=0]" or "/interface/ethernet-1/1"
// into flat SR Linux CLI path segments ["interface", "ethernet-1/1", "subinterface", "0"].
func parseXPathPWC(s string) []string {
	// Split on '/' outside [...] predicates so values like ethernet-1/1 inside [name=ethernet-1/1] stay intact.
	var segs []string
	depth := 0
	start := 0
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '[':
			depth++
		case ']':
			if depth > 0 {
				depth--
			}
		case '/':
			if depth == 0 {
				if part := strings.TrimSpace(s[start:i]); part != "" {
					segs = append(segs, part)
				}
				start = i + 1
			}
		}
	}
	if part := strings.TrimSpace(s[start:]); part != "" {
		segs = append(segs, part)
	}

	var out []string
	for i := 0; i < len(segs); i++ {
		seg := segs[i]
		// Handle bracketed list keys: e.g. "interface[name=ethernet-1/1]" -> "interface", "ethernet-1/1".
		if br := strings.IndexByte(seg, '['); br > 0 && strings.HasSuffix(seg, "]") {
			name := strings.TrimSpace(seg[:br])
			if idx := strings.LastIndexByte(name, ':'); idx >= 0 && idx < len(name)-1 {
				name = name[idx+1:]
			}
			if name != "" {
				out = append(out, name)
			}
			rest := seg[br:]
			for len(rest) > 0 {
				if rest[0] != '[' {
					break
				}
				end := strings.IndexByte(rest, ']')
				if end < 0 {
					break
				}
				kv := rest[1:end]
				if eq := strings.IndexByte(kv, '='); eq >= 0 {
					val := strings.Trim(strings.TrimSpace(kv[eq+1:]), `"'`)
					if val != "" {
						out = append(out, val)
					}
				}
				rest = rest[end+1:]
			}
			continue
		}
		// Recombine unbracketed interface names split on '/': "ethernet-1" + "1" -> "ethernet-1/1".
		if i+1 < len(segs) && isSplitInterfacePrefix(seg) && isDigitsOrSub(segs[i+1]) {
			out = append(out, seg+"/"+segs[i+1])
			i++
			continue
		}
		out = append(out, seg)
	}
	return out
}

func isSplitInterfacePrefix(s string) bool {
	return strings.HasPrefix(s, "ethernet-") || strings.HasPrefix(s, "eth-")
}

func isDigitsOrSub(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if (s[i] < '0' || s[i] > '9') && s[i] != '.' {
			return false
		}
	}
	return true
}

func applyTemplateMode(ctx *model.CLIContext, rawMode string) {
	fields := strings.Fields(strings.TrimSpace(rawMode))
	if len(fields) == 0 {
		return
	}
	switch fields[0] {
	case model.DatastoreRunning:
		ctx.Datastore = model.DatastoreRunning
	case model.DatastoreState:
		ctx.Datastore = model.DatastoreState
	case model.DatastoreCandidate:
		ctx.Datastore = model.DatastoreCandidate
		if len(fields) >= 2 {
			ctx.CandidateMode = fields[1]
		}
		if len(fields) >= 3 {
			ctx.CandidateName = fields[2]
		}
	default:
		ctx.Datastore = fields[0]
	}
}
