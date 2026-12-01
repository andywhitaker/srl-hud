package schema

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"

	"srl-hud/internal/model"
)

// DefaultSRLinuxConfigPath is the standard on-box SR Linux startup configuration file
// whose _preamble records the running chassis's enabled YANG features and loaded modules.
const DefaultSRLinuxConfigPath = "/etc/opt/srlinux/config.json"

// EvalAllIfFeatures evaluates a conjunction of RFC 7950 §7.20.2 if-feature expressions.
// When enabled is nil, feature filtering is disabled and all expressions pass.
func EvalAllIfFeatures(exprs []string, enabled map[string]bool) bool {
	if enabled == nil || len(exprs) == 0 {
		return true
	}
	for _, expr := range exprs {
		if !EvalIfFeature(expr, enabled) {
			return false
		}
	}
	return true
}

// EvalIfFeature parses and evaluates a single RFC 7950 §7.20.2 YANG if-feature expression:
//
//	if-feature-expr   = if-feature-term [sep "or" sep if-feature-expr]
//	if-feature-term   = if-feature-factor [sep "and" sep if-feature-term]
//	if-feature-factor = "not" sep if-feature-factor / "(" if-feature-expr ")" / identifier-ref
//
// Precedence: parentheses > not > and > or.
// If enabled is nil or expr is blank/malformed, EvalIfFeature fails open (returns true).
func EvalIfFeature(expr string, enabled map[string]bool) bool {
	if enabled == nil {
		return true
	}
	tokens := tokenizeIfFeature(expr)
	if len(tokens) == 0 {
		return true
	}
	p := &ifFeatureParser{
		tokens:  tokens,
		enabled: enabled,
	}
	val, ok := p.parseOr()
	if !ok || p.pos != len(p.tokens) {
		// Fail open on unexpected syntax rather than hiding valid schema nodes.
		return true
	}
	return val
}

type ifFeatureParser struct {
	tokens  []string
	pos     int
	enabled map[string]bool
}

func (p *ifFeatureParser) peek() string {
	if p.pos >= len(p.tokens) {
		return ""
	}
	return p.tokens[p.pos]
}

func (p *ifFeatureParser) next() string {
	if p.pos >= len(p.tokens) {
		return ""
	}
	tok := p.tokens[p.pos]
	p.pos++
	return tok
}

func (p *ifFeatureParser) parseOr() (bool, bool) {
	left, ok := p.parseAnd()
	if !ok {
		return false, false
	}
	for p.peek() == "or" {
		p.next()
		right, ok := p.parseAnd()
		if !ok {
			return false, false
		}
		left = left || right
	}
	return left, true
}

func (p *ifFeatureParser) parseAnd() (bool, bool) {
	left, ok := p.parseFactor()
	if !ok {
		return false, false
	}
	for p.peek() == "and" {
		p.next()
		right, ok := p.parseFactor()
		if !ok {
			return false, false
		}
		left = left && right
	}
	return left, true
}

func (p *ifFeatureParser) parseFactor() (bool, bool) {
	tok := p.peek()
	if tok == "" {
		return false, false
	}
	if tok == "not" {
		p.next()
		val, ok := p.parseFactor()
		if !ok {
			return false, false
		}
		return !val, true
	}
	if tok == "(" {
		p.next()
		val, ok := p.parseOr()
		if !ok {
			return false, false
		}
		if p.peek() != ")" {
			return false, false
		}
		p.next()
		return val, true
	}
	if tok == ")" || tok == "and" || tok == "or" {
		return false, false
	}
	p.next()
	return featureEnabled(tok, p.enabled), true
}

func featureEnabled(ident string, enabled map[string]bool) bool {
	if enabled == nil {
		return true
	}
	if enabled[ident] {
		return true
	}
	if idx := strings.LastIndexByte(ident, ':'); idx >= 0 && idx < len(ident)-1 {
		return enabled[ident[idx+1:]]
	}
	return false
}

func tokenizeIfFeature(expr string) []string {
	var tokens []string
	var cur strings.Builder
	flush := func() {
		if cur.Len() > 0 {
			tokens = append(tokens, cur.String())
			cur.Reset()
		}
	}
	for i := 0; i < len(expr); i++ {
		ch := expr[i]
		switch ch {
		case ' ', '\t', '\r', '\n':
			flush()
		case '(', ')':
			flush()
			tokens = append(tokens, string(ch))
		default:
			cur.WriteByte(ch)
		}
	}
	flush()
	return tokens
}

// NormalizeFeatureName strips an optional module prefix (e.g. "srl_nokia-features:evpn" -> "evpn").
func NormalizeFeatureName(raw string) string {
	s := strings.TrimSpace(raw)
	if idx := strings.LastIndexByte(s, ':'); idx >= 0 && idx < len(s)-1 {
		s = s[idx+1:]
	}
	return s
}

// LoadDeviceCapabilitiesFromConfigFile parses the _preamble section of an SR Linux
// /etc/opt/srlinux/config.json file to extract the active YANG modules and enabled
// YANG features without requiring gNMI credentials or spawning sr_cli.
func LoadDeviceCapabilitiesFromConfigFile(path string) (*model.DeviceCapabilities, error) {
	if strings.TrimSpace(path) == "" {
		path = DefaultSRLinuxConfigPath
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	var doc struct {
		Preamble struct {
			Header struct {
				EnabledYANGFeatures []string `json:"enabled-yang-features"`
			} `json:"header"`
			YANGModule []struct {
				Name string `json:"name"`
			} `json:"yang-module"`
		} `json:"_preamble"`
	}
	if err := json.NewDecoder(f).Decode(&doc); err != nil {
		return nil, fmt.Errorf("decode %s: %w", path, err)
	}

	if len(doc.Preamble.Header.EnabledYANGFeatures) == 0 && len(doc.Preamble.YANGModule) == 0 {
		return nil, fmt.Errorf("no _preamble YANG capabilities found in %s", path)
	}

	caps := &model.DeviceCapabilities{
		AllowUnlistedCustomModules: true,
		Source:                     path,
	}
	if len(doc.Preamble.Header.EnabledYANGFeatures) > 0 {
		caps.EnabledFeatures = make(map[string]bool, len(doc.Preamble.Header.EnabledYANGFeatures))
		for _, raw := range doc.Preamble.Header.EnabledYANGFeatures {
			if name := NormalizeFeatureName(raw); name != "" {
				caps.EnabledFeatures[name] = true
			}
		}
	}
	if len(doc.Preamble.YANGModule) > 0 {
		caps.ActiveModules = make(map[string]bool, len(doc.Preamble.YANGModule))
		for _, m := range doc.Preamble.YANGModule {
			if name := strings.TrimSpace(m.Name); name != "" {
				caps.ActiveModules[name] = true
			}
		}
	}
	return caps, nil
}
