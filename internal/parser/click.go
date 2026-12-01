package parser

import (
	"regexp"
	"strings"

	"srl-hud/internal/model"
)

var (
	// Matches subinterface names like "ethernet-1/1.0", "lo0.0", "irb0.10", "lag1.100", "mgmt0.0".
	subifNameRe = regexp.MustCompile(`^([A-Za-z][A-Za-z0-9-]*(?:-\d+/\d+(?:/\d+)?)?)\.(\d+)$`)

	// Matches top-level interface names like "ethernet-1/1", "lo0", "mgmt0", "lag1", "irb0", "system0".
	ifNameRe = regexp.MustCompile(`^(?:ethernet-\d+/\d+(?:/\d+)?|lo\d+|mgmt\d+|lag\d+|irb\d+|system\d+)$`)

	// Matches decorative table borders like "+--------+--------+".
	tableBorderRe = regexp.MustCompile(`^\s*[+=|-]+\s*$`)
)

// ResolveClickedLine resolves a mouse click at (clickedRow, clickedCol) in the terminal
// viewport into a model.ClickedTarget containing the clicked word, reconstructed concrete
// CLI path, normalized YANG schema path, extracted list key values, and referenced value(s).
func ResolveClickedLine(lines []string, clickedRow int, clickedCol int, ctx model.CLIContext, schema model.SchemaIndex) model.ClickedTarget {
	return ResolveClickedLineWithWidth(lines, clickedRow, clickedCol, 0, ctx, schema)
}

// ResolveClickedLineWithWidth is like ResolveClickedLine, but also accepts the terminal
// pane width (in columns) when known for exact soft-wrapped prompt header reconstruction.
func ResolveClickedLineWithWidth(lines []string, clickedRow int, clickedCol int, paneWidth int, ctx model.CLIContext, schema model.SchemaIndex) model.ClickedTarget {
	target := model.ClickedTarget{
		Source: model.ClickSourceUnknown,
	}
	if len(lines) == 0 || clickedRow < 0 || clickedRow >= len(lines) {
		return target
	}

	rawLine := StripANSI(lines[clickedRow])
	target.RawLine = rawLine
	target.ClickedWord = ExtractWordAt(rawLine, clickedCol)

	trimmed := strings.TrimSpace(rawLine)
	if trimmed == "" || tableBorderRe.MatchString(trimmed) || isClockToolbarLine(rawLine) {
		return target
	}

	// 1. Prompt header line: "--{ ... }--[ / ... ]--" (single-line or soft-wrapped).
	if hdr, ok := parseWrappedSRLHeaderSpanning(lines, clickedRow, paneWidth); ok {
		return resolvePromptHeaderClick(rawLine, clickedCol, target.ClickedWord, hdr, schema)
	}

	// 2. Command prompt line: "A:leaf1# ..." or "A:root@leaf1# ..."
	if _, _, _, rawCmd, ok := parseSRLCmdPrompt(rawLine); ok {
		return resolvePromptCommandClick(lines, clickedRow, paneWidth, rawLine, target.ClickedWord, rawCmd, schema)
	}

	// 3. Flat info / set / delete lines: "set / ..." or "delete / ..."
	if isFlatCommandLine(trimmed) {
		return resolveInfoFlatClick(rawLine, target.ClickedWord, schema)
	}

	// 4. Determine enclosing command above clickedRow to distinguish "show" output, "?" help output, and "info" blocks.
	encCmd, encHeader, foundEnc := findEnclosingCommand(lines, clickedRow-1, paneWidth)
	if helpTarget, handled := resolveHelpOutputClick(lines, clickedRow, paneWidth, rawLine, target.ClickedWord, ctx, encHeader, foundEnc, schema); handled {
		return helpTarget
	}
	if foundEnc && strings.HasPrefix(strings.TrimSpace(encCmd), "show") {
		return resolveShowClick(rawLine, target.ClickedWord, encCmd, encHeader, schema)
	}
	if strings.HasPrefix(trimmed, "|") && strings.HasSuffix(trimmed, "|") {
		return resolveShowClick(rawLine, target.ClickedWord, encCmd, encHeader, schema)
	}

	// 5. Hierarchical braced "info" block output.
	if resolved, ok := resolveInfoBlockClick(lines, clickedRow, paneWidth, rawLine, target.ClickedWord, ctx, encCmd, encHeader, foundEnc, schema); ok {
		return resolved
	}

	return target
}

func isFlatCommandLine(trimmed string) bool {
	return strings.HasPrefix(trimmed, "set /") ||
		strings.HasPrefix(trimmed, "delete /") ||
		trimmed == "set /" ||
		trimmed == "delete /"
}

var (
	// Matches SR Linux interactive '?' help section headers, which may appear standalone
	// ("Local commands:") or glued directly onto the prompt line ("A:root@leaf1#Local commands:",
	// "A:root@leaf1# group SPINES Local commands:").
	helpSectionHeaderRe = regexp.MustCompile(`(?i)(?:^|#\s*|\s)(Local commands|Context commands|Global commands|Built-in commands|Output modifiers|Arguments|Possible completions):?\s*$`)
	helpFooterNoteRe    = regexp.MustCompile(`^\*{3}\s+.*\s+\*{3}$`)
)

// resolveHelpOutputClick detects clicks inside SR Linux interactive '?' help output
// ("Local commands:" / "Global commands:" tables). For Local/Context command entries it extracts
// the clean YANG option keyword (stripping trailing '*' and ignoring description prose, even if
// the user clicked the description text or a wrapped continuation line) and resolves it cleanly
// against the enclosing CLI context + schema. For Global commands, headers, or footer notices it
// returns (empty, true) so help prose is never misinterpreted as an info block.
func resolveHelpOutputClick(
	lines []string,
	clickedRow int,
	paneWidth int,
	rawLine string,
	clickedWord string,
	ctx model.CLIContext,
	encHeader srlHeaderInfo,
	foundEnc bool,
	schema model.SchemaIndex,
) (model.ClickedTarget, bool) {
	trimmed := strings.TrimSpace(rawLine)
	if helpFooterNoteRe.MatchString(trimmed) {
		return model.ClickedTarget{RawLine: rawLine, ClickedWord: clickedWord, Source: model.ClickSourceUnknown}, true
	}

	// Scan upward from clickedRow to the nearest prompt/header to see if we are inside a '?' help block.
	sectionKind := ""
	sectionRow := -1
	var cmdPrefixBeforeHelp string
	var helpHeader srlHeaderInfo
	foundHelpHeader := false

	for r := clickedRow; r >= 0; r-- {
		line := StripANSI(lines[r])
		if m := helpSectionHeaderRe.FindStringSubmatchIndex(line); m != nil {
			sectionKind = strings.ToLower(strings.TrimSpace(line[m[2]:m[3]]))
			sectionRow = r
			// Check if the prompt was glued on the same line (e.g. "A:root@leaf1#Local commands:" or
			// "A:root@leaf1# group SPINES Local commands:").
			if hashIdx := strings.IndexByte(line, '#'); hashIdx >= 0 && hashIdx < m[2] {
				cmdPrefixBeforeHelp = strings.TrimSpace(line[hashIdx+1 : m[2]])
				if hdr, ok := findHeaderDirectlyAbove(lines, r-1, paneWidth); ok {
					helpHeader = hdr
					foundHelpHeader = true
				}
			} else if r > 0 {
				if hdr, ok := findHeaderDirectlyAbove(lines, r-1, paneWidth); ok {
					helpHeader = hdr
					foundHelpHeader = true
				}
			}
			break
		}
		if r < clickedRow {
			if _, _, _, _, isCmd := parseSRLCmdPrompt(line); isCmd {
				return model.ClickedTarget{}, false
			}
			if _, _, isHdr := parseWrappedSRLHeaderAt(lines, r, paneWidth); isHdr {
				return model.ClickedTarget{}, false
			}
		}
	}

	if sectionKind == "" {
		return model.ClickedTarget{}, false
	}

	empty := model.ClickedTarget{RawLine: rawLine, ClickedWord: clickedWord, Source: model.ClickSourceUnknown}

	// Clicking the header line itself, or anything under non-YANG global/built-in/modifier sections,
	// should cleanly do nothing instead of producing a bogus path.
	if clickedRow == sectionRow {
		return empty, true
	}
	if sectionKind != "local commands" && sectionKind != "context commands" && sectionKind != "possible completions" {
		return empty, true
	}

	// Find the option line owning clickedRow. In SR Linux '?' output, option names sit at ~2-space
	// indentation ("  admin-state*   Description...") while wrapped descriptions sit at >=10 spaces.
	optionRow := clickedRow
	for optionRow > sectionRow {
		cand := StripANSI(lines[optionRow])
		if strings.TrimSpace(cand) == "" {
			return empty, true
		}
		indent := len(cand) - len(strings.TrimLeft(cand, " "))
		if indent < 10 {
			break
		}
		optionRow--
	}
	if optionRow <= sectionRow {
		return empty, true
	}

	optLine := StripANSI(lines[optionRow])
	optFields := strings.Fields(optLine)
	if len(optFields) == 0 {
		return empty, true
	}
	optName := strings.TrimRight(optFields[0], "*?:,")
	if optName == "" || strings.HasPrefix(optName, "<") || !looksLikeSchemaKeyword(optName) {
		return empty, true
	}

	// Determine the enclosing context path (header above '?' + any typed command prefix before '?').
	var basePath []string
	if foundHelpHeader {
		basePath = append([]string(nil), helpHeader.PromptPath...)
	} else if foundEnc {
		basePath = append([]string(nil), encHeader.PromptPath...)
	} else {
		basePath = append([]string(nil), ctx.PromptPath...)
	}

	if cmdPrefixBeforeHelp != "" {
		toks, _ := Tokenize(cmdPrefixBeforeHelp)
		_, resolved := resolveActivePath(basePath, toks)
		basePath = resolved
	}

	fullSegs := append(basePath, optName)
	norm := NormalizeSegmentsToSchema(fullSegs, schema)

	// Only surface the click if the option actually resolves to a real YANG schema node
	// (preventing CLI-only commands like "back", "exit", "list", "pwc" from polluting X-Ray).
	if schema != nil {
		if _, ok := schema.Lookup(norm.SchemaPath); !ok {
			return empty, true
		}
	}

	target := model.ClickedTarget{
		RawLine:     rawLine,
		ClickedWord: optName,
		Source:      model.ClickSourceInfoBlock,
	}
	applyNormalized(&target, norm, optName)
	// Do not treat English description text as a referenced value.
	target.ReferencedValue = ""
	target.ReferencedValues = nil
	return target, true
}

func resolvePromptHeaderClick(rawLine string, clickedCol int, clickedWord string, hdr srlHeaderInfo, schema model.SchemaIndex) model.ClickedTarget {
	target := model.ClickedTarget{
		RawLine:     rawLine,
		ClickedWord: clickedWord,
		Source:      model.ClickSourcePrompt,
	}

	segments := hdr.PromptPath
	// If user clicked a specific segment inside "[ ... ]", truncate up to that segment
	// (keeping list key if they clicked a list name followed by its key? Actually up to
	// clicked segment gives precise breadcrumb inspection).
	if clickedWord != "" {
		openIdx := strings.IndexByte(rawLine, '[')
		closeIdx := strings.LastIndexByte(rawLine, ']')
		if openIdx >= 0 && closeIdx > openIdx && clickedCol > openIdx && clickedCol < closeIdx {
			prefix := rawLine[openIdx+1 : min(clickedCol+len(clickedWord), closeIdx)]
			// Include full clicked word end.
			runes := []rune(rawLine)
			endCol := clickedCol
			for endCol < len(runes) && isWordRune(runes[endCol]) {
				endCol++
			}
			if endCol <= closeIdx {
				prefix = string(runes[openIdx+1 : endCol])
			}
			partial := parseBracketPath(prefix)
			if len(partial) > 0 {
				segments = partial
			}
		}
	}

	norm := NormalizeSegmentsToSchema(segments, schema)
	applyNormalized(&target, norm, clickedWord)
	return target
}

func resolvePromptCommandClick(lines []string, row int, paneWidth int, rawLine, clickedWord, rawCmd string, schema model.SchemaIndex) model.ClickedTarget {
	target := model.ClickedTarget{
		RawLine:     rawLine,
		ClickedWord: clickedWord,
		Source:      model.ClickSourcePrompt,
	}
	parsed := ParsePromptAndLineWithWidth(lines, row, paneWidth)
	norm := NormalizeSegmentsToSchema(parsed.ActivePath, schema)
	applyNormalized(&target, norm, clickedWord)
	return target
}

func resolveInfoFlatClick(rawLine, clickedWord string, schema model.SchemaIndex) model.ClickedTarget {
	target := model.ClickedTarget{
		RawLine:     rawLine,
		ClickedWord: clickedWord,
		Source:      model.ClickSourceInfoFlat,
	}

	clean := stripInlineComment(rawLine)
	toks, _ := Tokenize(clean)
	// Strip leading "set" / "delete" and "/" tokens.
	start := 0
	if start < len(toks) && !toks[start].Quoted && (toks[start].Text == "set" || toks[start].Text == "delete") {
		start++
	}
	if start < len(toks) && !toks[start].Quoted && toks[start].Text == "/" {
		start++
	}

	var pathToks []Token
	for i := start; i < len(toks); i++ {
		if i == start && !toks[i].Quoted && strings.HasPrefix(toks[i].Text, "/") {
			for _, p := range splitLeadingSlashToken(toks[i].Text) {
				pathToks = append(pathToks, Token{Text: p})
			}
			continue
		}
		pathToks = append(pathToks, toks[i])
	}

	norm := NormalizePathToSchema(pathToks, schema)
	applyNormalized(&target, norm, clickedWord)
	return target
}

// resolveInfoBlockClick resolves a click inside SR Linux hierarchical braced `info` output
// by walking upward through brace/bracket nesting up to the enclosing prompt header.
func resolveInfoBlockClick(
	lines []string,
	clickedRow int,
	paneWidth int,
	rawLine string,
	clickedWord string,
	ctx model.CLIContext,
	encCmd string,
	encHeader srlHeaderInfo,
	foundEnc bool,
	schema model.SchemaIndex,
) (model.ClickedTarget, bool) {
	target := model.ClickedTarget{
		RawLine:     rawLine,
		ClickedWord: clickedWord,
		Source:      model.ClickSourceInfoBlock,
	}

	cleanLine := strings.TrimSpace(stripInlineComment(rawLine))
	if cleanLine == "" {
		return model.ClickedTarget{}, false
	}

	// Walk upward from clickedRow - 1 collecting enclosing block headers and any
	// open multi-line leaf-list header ("import-policy [").
	var ancestorBlocks [][]Token
	var multiLineLeafTokens []Token
	var multiLineValues []string

	closedBraces := 0
	closedBrackets := 0
	insideBracketList := false

	// Check if clicked line itself is a closing '}' or ']'.
	lineIsClosingBrace := cleanLine == "}" || cleanLine == "};"
	lineIsClosingBracket := cleanLine == "]"

	// If clicked line is inside a multi-line `[ ... ]` block (no `{`, `}`, `[`, and not a key-value pair),
	// we will discover the enclosing `leaf [` while walking upward!
	for r := clickedRow - 1; r >= 0; r-- {
		raw := StripANSI(lines[r])
		// Stop at enclosing SR Linux command prompt or header (single-line or soft-wrapped).
		if _, _, _, _, isCmd := parseSRLCmdPrompt(raw); isCmd {
			break
		}
		if _, _, isHdr := parseWrappedSRLHeaderAt(lines, r, paneWidth); isHdr {
			break
		}

		st := strings.TrimSpace(stripInlineComment(raw))
		if st == "" {
			continue
		}

		// Count braces/brackets on this line.
		openB, closeB := countUnquotedDelims(st, '{', '}')
		openSq, closeSq := countUnquotedDelims(st, '[', ']')

		// Handle multi-line leaf-list `[ ... ]` nesting.
		if closeSq > openSq {
			closedBrackets += closeSq - openSq
		} else if openSq > closeSq {
			diff := openSq - closeSq
			if closedBrackets >= diff {
				closedBrackets -= diff
			} else if closedBraces == 0 && !insideBracketList {
				// Found the enclosing multi-line leaf-list header (e.g., "import-policy [")!
				insideBracketList = true
				headerPart := strings.TrimSpace(st[:strings.LastIndexByte(st, '[')])
				multiLineLeafTokens, _ = Tokenize(headerPart)
				multiLineValues = collectMultiLineBracketValues(lines, r)
				continue
			}
		}

		// Handle `{ ... }` block nesting.
		if closeB > openB {
			closedBraces += closeB - openB
		} else if openB > closeB {
			diff := openB - closeB
			if closedBraces >= diff {
				closedBraces -= diff
			} else {
				// This line opens an enclosing ancestor block!
				headerPart := strings.TrimSpace(st[:strings.LastIndexByte(st, '{')])
				if headerPart != "" {
					toks, _ := Tokenize(headerPart)
					if len(toks) > 0 {
						ancestorBlocks = append(ancestorBlocks, toks)
					}
				}
			}
		}
	}

	// Reverse ancestorBlocks so they run from outermost to innermost.
	for l, r := 0, len(ancestorBlocks)-1; l < r; l, r = l+1, r-1 {
		ancestorBlocks[l], ancestorBlocks[r] = ancestorBlocks[r], ancestorBlocks[l]
	}

	// Determine the base prompt path anchor.
	// For `info <path>` commands (e.g. `info interface ethernet-1/1` or
	// `info network-instance default protocols bgp group SPINES`), SR Linux v26.7.2
	// prints only the interior body without echoing the outer `<path>` blocks,
	// so resolve the full info target path via resolveActivePath.
	var anchorPath []string
	if foundEnc {
		toks, _ := Tokenize(encCmd)
		cmd, resolved := resolveActivePath(encHeader.PromptPath, toks)
		if cmd == "info" {
			anchorPath = resolved
		} else if !commandHasRootArg(encCmd) {
			anchorPath = encHeader.PromptPath
		}
	} else {
		// No prompt visible in lines; use ctx.PromptPath unless the outermost block
		// is already a top-level YANG root container/list.
		if len(ancestorBlocks) > 0 && isTopLevelRoot(ancestorBlocks[0][0].Text, schema) {
			anchorPath = nil
		} else if len(ancestorBlocks) == 0 {
			toks, _ := Tokenize(cleanLine)
			if len(toks) > 0 && isTopLevelRoot(toks[0].Text, schema) {
				anchorPath = nil
			} else {
				anchorPath = ctx.PromptPath
			}
		} else {
			anchorPath = ctx.PromptPath
		}
	}

	// Flatten ancestor blocks from outermost to innermost.
	var flatAncestors []Token
	for _, blk := range ancestorBlocks {
		flatAncestors = append(flatAncestors, blk...)
	}

	// Collect block header tokens visible in the output (including the clicked line itself
	// if it opens a block) so we deduplicate any overlap between `anchorPath` and echoed
	// outer blocks (such as `info with-context`, `info interface`, `info interface ethernet-1/*`,
	// or `info protocols bgp` when SR Linux echoes the enclosing blocks).
	overlapProbe := flatAncestors
	if !insideBracketList && !lineIsClosingBrace && !lineIsClosingBracket {
		if openB, _ := countUnquotedDelims(cleanLine, '{', '}'); openB > 0 {
			braceIdx := strings.IndexByte(cleanLine, '{')
			if headerPart := strings.TrimSpace(cleanLine[:braceIdx]); headerPart != "" {
				if lineToks, _ := Tokenize(headerPart); len(lineToks) > 0 {
					overlapProbe = append(append([]Token{}, flatAncestors...), lineToks...)
				}
			}
		}
	}
	anchorPath = trimAnchorOverlap(anchorPath, overlapProbe)

	// Build ancestor tokens slice.
	var ancestorToks []Token
	for _, seg := range anchorPath {
		ancestorToks = append(ancestorToks, Token{Text: seg})
	}
	ancestorToks = append(ancestorToks, flatAncestors...)

	// Now interpret the clicked line itself!
	// Case A: Clicked inside a multi-line `[ ... ]` leaf-list (e.g. on "IMPORT-SPINE").
	if insideBracketList {
		allToks := append(ancestorToks, multiLineLeafTokens...)
		norm := normalizeTokens(allToks, schema, true)
		norm.Values = multiLineValues
		applyNormalized(&target, norm, clickedWord)
		if !lineIsClosingBracket && clickedWord != "" {
			target.ReferencedValue = clickedWord
		}
		return target, true
	}

	// Case B: Clicked on a closing brace '}' line -> resolve enclosing block.
	if lineIsClosingBrace || lineIsClosingBracket {
		if len(ancestorToks) == 0 {
			return model.ClickedTarget{}, false
		}
		norm := normalizeTokens(ancestorToks, schema, true)
		applyNormalized(&target, norm, clickedWord)
		return target, true
	}

	// Case C: Clicked on a block header line ("interface ethernet-1/1 {" or "address 10.0.0.1/31 { }").
	openB, _ := countUnquotedDelims(cleanLine, '{', '}')
	if openB > 0 {
		braceIdx := strings.IndexByte(cleanLine, '{')
		headerPart := strings.TrimSpace(cleanLine[:braceIdx])
		lineToks, _ := Tokenize(headerPart)
		if len(lineToks) == 0 && len(ancestorToks) == 0 {
			return model.ClickedTarget{}, false
		}
		allToks := append(ancestorToks, lineToks...)
		norm := normalizeTokens(allToks, schema, true)
		applyNormalized(&target, norm, clickedWord)
		// If this block header is a list entry (e.g. "interface ethernet-1/1.0 {"),
		// expose its key value as ReferencedValue when none was set.
		if target.ReferencedValue == "" && len(lineToks) >= 2 && norm.KeyValues != nil {
			if kv, ok := norm.KeyValues[lineToks[0].Text]; ok {
				target.ReferencedValue = kv
				target.ReferencedValues = []string{kv}
			}
		}
		return target, true
	}

	// Case D: Clicked on a leaf / leaf-list line (e.g. "admin-state enable", "import-policy [ IMPORT-SPINE ]",
	// or opening of multi-line "import-policy [").
	lineToks, _ := Tokenize(cleanLine)
	if len(lineToks) == 0 {
		return model.ClickedTarget{}, false
	}

	// Reject plain prose/error lines that have no enclosing block, no enclosing info command,
	// and don't look like a valid YANG leaf statement.
	if len(ancestorToks) == 0 && !foundEnc && !looksLikeSchemaKeyword(lineToks[0].Text) {
		return model.ClickedTarget{}, false
	}

	// Check if this line opens a multi-line leaf-list ("import-policy [").
	openSq, closeSq := countUnquotedDelims(cleanLine, '[', ']')
	if openSq > closeSq {
		bracketIdx := strings.IndexByte(cleanLine, '[')
		headerPart := strings.TrimSpace(cleanLine[:bracketIdx])
		leafToks, _ := Tokenize(headerPart)
		allToks := append(ancestorToks, leafToks...)
		norm := normalizeTokens(allToks, schema, true)
		norm.Values = collectMultiLineBracketValues(lines, clickedRow)
		applyNormalized(&target, norm, clickedWord)
		return target, true
	}

	// Standard leaf line inside a block: token 0 is the leaf name, tokens 1..N are value(s)!
	// Normalize ancestors strictly as containers/lists (blockOnly=true), then append leaf + values.
	ancestorNorm := normalizeTokens(ancestorToks, schema, true)

	leafName := lineToks[0].Text
	var leafValues []string
	if len(lineToks) > 1 {
		leafValues = extractRemainingValues(lineToks[1:])
	}

	// Verify against schema if available (handles edge case where a single line contains
	// multiple path segments like "ipv4 admin-state enable" or a single leaf name).
	fullToks := append(ancestorToks, lineToks...)
	if schema != nil {
		// Check if ancestor + leafName is directly a schema node.
		directPath := joinSchemaPath(ancestorNorm.SchemaPath, leafName)
		if _, ok := schema.Lookup(directPath); ok {
			target.SchemaPath = directPath
			target.PathSegments = append(append([]string{}, ancestorNorm.ConcreteSegments...), leafName)
			target.ReconstructedPath = "/" + strings.Join(target.PathSegments, " ")
			target.KeyValues = ancestorNorm.KeyValues
			applyValues(&target, leafValues, clickedWord)
			return target, true
		}
		// Otherwise let full schema normalizer walk all tokens.
		norm := normalizeTokens(fullToks, schema, false)
		applyNormalized(&target, norm, clickedWord)
		return target, true
	}

	// Without schema: treat token 0 of a non-brace info-block line as the leaf name and tokens 1..N as values.
	target.SchemaPath = joinSchemaPath(ancestorNorm.SchemaPath, leafName)
	target.PathSegments = append(append([]string{}, ancestorNorm.ConcreteSegments...), leafName)
	target.ReconstructedPath = "/" + strings.Join(target.PathSegments, " ")
	target.KeyValues = ancestorNorm.KeyValues
	applyValues(&target, leafValues, clickedWord)
	return target, true
}

func resolveShowClick(rawLine, clickedWord, encCmd string, encHeader srlHeaderInfo, schema model.SchemaIndex) model.ClickedTarget {
	target := model.ClickedTarget{
		RawLine:     rawLine,
		ClickedWord: clickedWord,
		Source:      model.ClickSourceShow,
	}

	// 1. If the user clicked directly on a subinterface name (e.g. "ethernet-1/1.0"),
	// resolve to /interface <if> subinterface <idx>.
	if m := subifNameRe.FindStringSubmatch(clickedWord); m != nil {
		segs := []string{"interface", m[1], "subinterface", m[2]}
		norm := NormalizeSegmentsToSchema(segs, schema)
		applyNormalized(&target, norm, clickedWord)
		target.ReferencedValue = clickedWord
		target.ReferencedValues = []string{clickedWord}
		return target
	}

	// 2. If the user clicked directly on an interface name (e.g. "ethernet-1/1", "lo0"),
	// resolve to /interface <if>.
	if ifNameRe.MatchString(clickedWord) {
		segs := []string{"interface", clickedWord}
		norm := NormalizeSegmentsToSchema(segs, schema)
		applyNormalized(&target, norm, clickedWord)
		target.ReferencedValue = clickedWord
		target.ReferencedValues = []string{clickedWord}
		return target
	}

	// 3. Otherwise, derive base path from the enclosing "show ..." command if present.
	if encCmd != "" {
		toks, _ := Tokenize(encCmd)
		_, active := resolveActivePath(encHeader.PromptPath, toks)
		// Strip trailing display modifiers like "brief", "summary", "detail", "all".
		for len(active) > 0 {
			last := active[len(active)-1]
			if last == "brief" || last == "summary" || last == "detail" || last == "all" {
				active = active[:len(active)-1]
				continue
			}
			break
		}
		if len(active) > 0 {
			norm := NormalizeSegmentsToSchema(active, schema)
			applyNormalized(&target, norm, clickedWord)
		}
	}

	if clickedWord != "" && target.ReferencedValue == "" {
		target.ReferencedValue = clickedWord
		target.ReferencedValues = []string{clickedWord}
	}
	return target
}

func applyNormalized(target *model.ClickedTarget, norm NormalizedPath, clickedWord string) {
	target.SchemaPath = norm.SchemaPath
	target.PathSegments = norm.ConcreteSegments
	target.ReconstructedPath = norm.ReconstructedPath
	target.KeyValues = norm.KeyValues
	applyValues(target, norm.Values, clickedWord)
}

func applyValues(target *model.ClickedTarget, values []string, clickedWord string) {
	if len(values) == 0 {
		return
	}
	target.ReferencedValues = values
	// Prefer the specific value the user clicked if it matches one of the extracted values.
	if clickedWord != "" {
		for _, v := range values {
			if v == clickedWord {
				target.ReferencedValue = v
				return
			}
		}
	}
	target.ReferencedValue = values[0]
}

func joinSchemaPath(base, leaf string) string {
	if base == "" || base == "/" {
		return "/" + leaf
	}
	return base + "/" + leaf
}

// findEnclosingCommand scans upward from startRow for the nearest "A:[user@]host# <cmd>" line
// and its accompanying "--{ ... }--[ ... ]--" header (including soft-wrapped headers).
func findEnclosingCommand(lines []string, startRow int, paneWidth int) (cmd string, hdr srlHeaderInfo, ok bool) {
	for r := startRow; r >= 0; r-- {
		raw := StripANSI(lines[r])
		if _, _, _, rawCmd, match := parseSRLCmdPrompt(raw); match {
			h, _ := findHeaderDirectlyAbove(lines, r, paneWidth)
			return rawCmd, h, true
		}
		if h, _, match := parseWrappedSRLHeaderAt(lines, r, paneWidth); match {
			return "", h, true
		}
	}
	return "", srlHeaderInfo{}, false
}

// parseWrappedSRLHeaderSpanning checks whether clickedRow belongs to a single-line or
// soft-wrapped multi-line "--{ ... }--[ ... ]--" header.
func parseWrappedSRLHeaderSpanning(lines []string, clickedRow int, paneWidth int) (srlHeaderInfo, bool) {
	if hdr, _, ok := parseWrappedSRLHeaderAt(lines, clickedRow, paneWidth); ok {
		return hdr, true
	}
	// Check if clickedRow is an earlier line of a header ending within the next 3 rows.
	for endRow := clickedRow + 1; endRow < len(lines) && endRow <= clickedRow+3; endRow++ {
		if hdr, startRow, ok := parseWrappedSRLHeaderAt(lines, endRow, paneWidth); ok && startRow <= clickedRow {
			return hdr, true
		}
	}
	return srlHeaderInfo{}, false
}

// trimAnchorOverlap trims any trailing suffix of anchorPath that overlaps with the leading
// prefix of output block tokens (supporting wildcard matches such as "ethernet-1/*").
func trimAnchorOverlap(anchorPath []string, blockToks []Token) []string {
	if len(anchorPath) == 0 || len(blockToks) == 0 {
		return anchorPath
	}
	maxOverlap := len(anchorPath)
	if len(blockToks) < maxOverlap {
		maxOverlap = len(blockToks)
	}
	for k := maxOverlap; k >= 1; k-- {
		anchorSuffix := anchorPath[len(anchorPath)-k:]
		matched := true
		for i := 0; i < k; i++ {
			if !anchorTokenMatches(anchorSuffix[i], blockToks[i].Text) {
				matched = false
				break
			}
		}
		if matched {
			return anchorPath[:len(anchorPath)-k]
		}
	}
	return anchorPath
}

// anchorTokenMatches compares an anchor path segment (which may include CLI wildcards
// like "*" or "ethernet-1/*") against a concrete output block token.
func anchorTokenMatches(pattern, value string) bool {
	if pattern == value {
		return true
	}
	if !strings.ContainsAny(pattern, "*?") {
		return false
	}
	// Simple glob matching supporting '*' and '?'.
	pi, vi := 0, 0
	starIdx, matchIdx := -1, 0
	for vi < len(value) {
		if pi < len(pattern) && (pattern[pi] == '?' || pattern[pi] == value[vi]) {
			pi++
			vi++
		} else if pi < len(pattern) && pattern[pi] == '*' {
			starIdx = pi
			matchIdx = vi
			pi++
		} else if starIdx != -1 {
			pi = starIdx + 1
			matchIdx++
			vi = matchIdx
		} else {
			return false
		}
	}
	for pi < len(pattern) && pattern[pi] == '*' {
		pi++
	}
	return pi == len(pattern)
}

func commandHasRootArg(rawCmd string) bool {
	toks, _ := Tokenize(rawCmd)
	for i := 1; i < len(toks); i++ {
		if !toks[i].Quoted && toks[i].Text == "|" {
			break
		}
		if !toks[i].Quoted && (toks[i].Text == "/" || strings.HasPrefix(toks[i].Text, "/")) {
			return true
		}
	}
	return false
}

func isTopLevelRoot(seg string, schema model.SchemaIndex) bool {
	if schema != nil {
		if _, ok := schema.Lookup("/" + seg); ok {
			return true
		}
	}
	return knownRootNodes[seg]
}

// collectMultiLineBracketValues scans downward from the line containing "[" until the
// matching "]" and returns all element values inside the leaf-list.
func collectMultiLineBracketValues(lines []string, openRow int) []string {
	var vals []string
	// Include any items on the opening line after '['.
	firstLine := StripANSI(lines[openRow])
	if idx := strings.LastIndexByte(firstLine, '['); idx >= 0 {
		rest := strings.TrimSpace(stripInlineComment(firstLine[idx+1:]))
		if rest != "" {
			toks, _ := Tokenize(rest)
			for _, t := range toks {
				if !t.Quoted && t.Text == "]" {
					return vals
				}
				if !isStructuralDelimiter(t) {
					vals = append(vals, t.Text)
				}
			}
		}
	}
	for r := openRow + 1; r < len(lines); r++ {
		st := strings.TrimSpace(stripInlineComment(StripANSI(lines[r])))
		if st == "" {
			continue
		}
		toks, _ := Tokenize(st)
		for _, t := range toks {
			if !t.Quoted && t.Text == "]" {
				return vals
			}
			if !isStructuralDelimiter(t) {
				vals = append(vals, t.Text)
			}
		}
	}
	return vals
}

// countUnquotedDelims counts occurrences of openCh and closeCh outside quotes.
func countUnquotedDelims(s string, openCh, closeCh byte) (openCount, closeCount int) {
	inSingle := false
	inDouble := false
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if ch == '\\' && inDouble && i+1 < len(s) {
			i++
			continue
		}
		if ch == '"' && !inSingle {
			inDouble = !inDouble
			continue
		}
		if ch == '\'' && !inDouble {
			inSingle = !inSingle
			continue
		}
		if inSingle || inDouble {
			continue
		}
		if ch == openCh {
			openCount++
		} else if ch == closeCh {
			closeCount++
		}
	}
	return openCount, closeCount
}

// stripInlineComment strips trailing "# ..." comments outside quotes (such as SR Linux
// `info detail` default annotations).
func stripInlineComment(s string) string {
	inSingle := false
	inDouble := false
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if ch == '\\' && inDouble && i+1 < len(s) {
			i++
			continue
		}
		if ch == '"' && !inSingle {
			inDouble = !inDouble
			continue
		}
		if ch == '\'' && !inDouble {
			inSingle = !inSingle
			continue
		}
		if !inSingle && !inDouble && ch == '#' {
			// Only treat '#' as an inline comment if preceded by whitespace.
			if i == 0 || s[i-1] == ' ' || s[i-1] == '\t' {
				return strings.TrimRight(s[:i], " \t")
			}
		}
	}
	return s
}
