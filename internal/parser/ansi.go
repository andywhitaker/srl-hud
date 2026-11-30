package parser

import (
	"regexp"
	"strings"
	"unicode"
)

// ansiEscapeRe matches CSI, OSC, and simple 2-byte ANSI/VT100 escape sequences.
var ansiEscapeRe = regexp.MustCompile(`\x1b\[[0-9;?]*[ -/]*[@-~]|\x1b\][^\x07\x1b]*(?:\x07|\x1b\\)|\x1b[@-Z\\-_]`)

// StripANSI removes ANSI/VT100 escape sequences and trailing carriage returns from s.
func StripANSI(s string) string {
	s = strings.ReplaceAll(s, "\r", "")
	if !strings.ContainsRune(s, '\x1b') {
		return s
	}
	return ansiEscapeRe.ReplaceAllString(s, "")
}

// Token represents a single lexed CLI token with metadata about quoting and position.
type Token struct {
	Text   string
	Quoted bool
	Start  int // byte offset in input
	End    int // exclusive byte offset in input
}

// Tokenize splits an SR Linux CLI line into tokens, respecting single and double quotes,
// backslash escapes, and isolating structural delimiters ('{', '}', '[', ']', '|').
// It also returns whether the line ended inside an unclosed quote.
func Tokenize(input string) (tokens []Token, unclosedQuote bool) {
	n := len(input)
	i := 0
	for i < n {
		// Skip whitespace.
		for i < n && (input[i] == ' ' || input[i] == '\t') {
			i++
		}
		if i >= n {
			break
		}

		// Standalone structural punctuation tokens.
		switch input[i] {
		case '{', '}', '[', ']', '|', ';':
			tokens = append(tokens, Token{
				Text:  input[i : i+1],
				Start: i,
				End:   i + 1,
			})
			i++
			continue
		}

		// Quoted string token.
		if input[i] == '"' || input[i] == '\'' {
			quote := input[i]
			start := i
			i++
			var sb strings.Builder
			closed := false
			for i < n {
				ch := input[i]
				if ch == '\\' && quote == '"' && i+1 < n {
					i++
					sb.WriteByte(input[i])
					i++
					continue
				}
				if ch == quote {
					closed = true
					i++
					break
				}
				sb.WriteByte(ch)
				i++
			}
			tokens = append(tokens, Token{
				Text:   sb.String(),
				Quoted: true,
				Start:  start,
				End:    i,
			})
			if !closed {
				unclosedQuote = true
			}
			continue
		}

		// Unquoted token.
		start := i
		for i < n {
			ch := input[i]
			if ch == ' ' || ch == '\t' || ch == '{' || ch == '}' || ch == '[' || ch == ']' || ch == '|' || ch == ';' || ch == '"' || ch == '\'' {
				break
			}
			i++
		}
		tokens = append(tokens, Token{
			Text:  input[start:i],
			Start: start,
			End:   i,
		})
	}
	return tokens, unclosedQuote
}

// tokenTexts extracts plain strings from a slice of Tokens.
func tokenTexts(tokens []Token) []string {
	if len(tokens) == 0 {
		return nil
	}
	out := make([]string, len(tokens))
	for i, t := range tokens {
		out[i] = t.Text
	}
	return out
}

// isWordRune reports whether r is part of an SR Linux CLI word/identifier/value
// (including interface names like ethernet-1/1.0, IPs like 10.0.0.1/31, IPv6 2001:db8::1/127,
// ranges like 24..32, policy names, and YANG identifiers).
func isWordRune(r rune) bool {
	if unicode.IsLetter(r) || unicode.IsDigit(r) {
		return true
	}
	switch r {
	case '-', '_', '.', '/', ':', '*', '+':
		return true
	}
	return false
}

// ExtractWordAt returns the SR Linux token/word spanning visual column col (0-based)
// in an ANSI-stripped line. Returns "" if col is out of bounds or not on a word character.
func ExtractWordAt(line string, col int) string {
	line = StripANSI(line)
	runes := []rune(line)
	if col < 0 || col >= len(runes) {
		return ""
	}
	if !isWordRune(runes[col]) {
		return ""
	}
	start := col
	for start > 0 && isWordRune(runes[start-1]) {
		start--
	}
	end := col + 1
	for end < len(runes) && isWordRune(runes[end]) {
		end++
	}
	return string(runes[start:end])
}
