package parser

import (
	"strings"

	"srl-hud/internal/model"
)

// NormalizedPath is the result of normalizing concrete SR Linux CLI path segments
// into a YANG schema path, concrete path segments, extracted list keys, and leaf values.
type NormalizedPath struct {
	// SchemaPath is the normalized YANG path without list key values (e.g. "/interface/subinterface/ipv4/admin-state").
	SchemaPath string

	// ConcreteSegments holds the path segments up to and including the target container/list/leaf
	// (excluding trailing leaf values).
	ConcreteSegments []string

	// ReconstructedPath is the space-delimited concrete CLI path prefixed with "/".
	ReconstructedPath string

	// KeyValues maps list names (and secondary key names for multi-key lists) to their values.
	KeyValues map[string]string

	// Values holds extracted leaf or leaf-list values found after the leaf node.
	Values []string
}

// knownSingleKeyLists is the heuristic set of standard SR Linux YANG list names
// used when SchemaIndex is nil or lacks a given subtree.
var knownSingleKeyLists = map[string]bool{
	"interface":         true,
	"subinterface":      true,
	"address":           true,
	"network-instance":  true,
	"instance":          true,
	"group":             true,
	"neighbor":          true,
	"policy":            true,
	"statement":         true,
	"prefix-set":        true,
	"community-set":     true,
	"as-path-set":       true,
	"tag-set":           true,
	"route":             true,
	"next-hop-group":    true,
	"next-hop":          true,
	"ipv4-filter":       true,
	"ipv6-filter":       true,
	"entry":             true,
	"grpc-server":       true,
	"tls-profile":       true,
	"user":              true,
	"role":              true,
	"tunnel-interface":  true,
	"vxlan-interface":   true,
	"bgp-vpn-instance":  true,
	"bgp-evpn-instance": true,
	"peer":              true,
	"area":              true,
	"vrrp-group":        true,
	"server":            true,
	"application":       true,
	"component":         true,
	"card":              true,
	"mda":               true,
	"port":              true,
	"fan-tray":          true,
	"power-supply":      true,
	"cpm":               true,
	"fabric":            true,
}

// knownMultiKeyLists maps multi-key SR Linux list names to their secondary named key leaves.
// In SR Linux CLI, key 0 follows the list name positionally and keys 1..N appear as "<key> <val>".
var knownMultiKeyLists = map[string]map[string]bool{
	"prefix": {
		"mask-length-range": true,
	},
}

// knownRootNodes lists standard SR Linux top-level YANG containers/lists, used to detect
// whether an output block without a visible prompt header is rooted at "/".
var knownRootNodes = map[string]bool{
	"interface":        true,
	"network-instance": true,
	"routing-policy":   true,
	"system":           true,
	"acl":              true,
	"platform":         true,
	"tunnel":           true,
	"tunnel-interface": true,
	"qos":              true,
	"bfd":              true,
	"oam":              true,
}

// NormalizePathToSchema normalizes concrete SR Linux CLI tokens (such as from an info flat line,
// an info block ancestry + leaf line, or CLIContext.ActivePath) into a YANG SchemaPath,
// concrete path, list KeyValues, and optional trailing leaf Values.
//
// When schema is non-nil, SchemaIndex.Lookup guides exact list-key stripping and leaf value
// separation. When schema is nil (or a segment is missing from the schema), SR Linux heuristics
// are used as a fallback.
func NormalizePathToSchema(tokens []Token, schema model.SchemaIndex) NormalizedPath {
	return normalizeTokens(tokens, schema, false)
}

// NormalizeSegmentsToSchema is a convenience wrapper around NormalizePathToSchema for plain strings.
func NormalizeSegmentsToSchema(segments []string, schema model.SchemaIndex) NormalizedPath {
	toks := make([]Token, len(segments))
	for i, s := range segments {
		toks[i] = Token{Text: s}
	}
	return normalizeTokens(toks, schema, false)
}

// normalizeTokens performs schema-assisted + heuristic normalization.
// When blockOnly is true, all tokens belong to container/list path headers (never trailing leaf values).
func normalizeTokens(tokens []Token, schema model.SchemaIndex, blockOnly bool) NormalizedPath {
	res := NormalizedPath{
		KeyValues: make(map[string]string),
	}
	if len(tokens) == 0 {
		res.SchemaPath = "/"
		res.ReconstructedPath = "/"
		return res
	}

	var schemaParts []string
	var concreteParts []string

	i := 0
	for i < len(tokens) {
		tok := tokens[i]
		seg := tok.Text

		// Handle bracketed leaf-list values directly if encountered.
		if !tok.Quoted && seg == "[" {
			vals, next := consumeBracketValues(tokens, i)
			res.Values = append(res.Values, vals...)
			i = next
			break
		}
		if !tok.Quoted && (seg == "{" || seg == "}" || seg == "]" || seg == ";" || seg == "/") {
			i++
			continue
		}

		candidatePath := "/" + strings.Join(append(append([]string{}, schemaParts...), seg), "/")

		// 1. Schema-guided resolution when SchemaIndex is available.
		if schema != nil {
			if node, ok := schema.Lookup(candidatePath); ok {
				schemaParts = append(schemaParts, seg)
				concreteParts = append(concreteParts, seg)
				i++

				switch node.Kind {
				case model.NodeKindList:
					// Consume positional primary key (if present and not structural).
					if i < len(tokens) && !isStructuralDelimiter(tokens[i]) {
						// Check if next token is actually a child schema node rather than a key value
						// (handles already-normalized paths like "/interface/subinterface").
						nextSeg := tokens[i].Text
						childPath := candidatePath + "/" + nextSeg
						if _, isChild := schema.Lookup(childPath); !isChild || !looksLikeSchemaKeyword(nextSeg) {
							keyVal := nextSeg
							concreteParts = append(concreteParts, keyVal)
							res.KeyValues[seg] = keyVal
							i++

							// For multi-key lists, consume subsequent named keys ("<keyName> <keyVal>").
							if len(node.Keys) > 1 {
								secondaryKeys := make(map[string]bool, len(node.Keys)-1)
								for _, k := range node.Keys[1:] {
									secondaryKeys[k] = true
								}
								for i+1 < len(tokens) && !tokens[i].Quoted && secondaryKeys[tokens[i].Text] {
									kName := tokens[i].Text
									kVal := tokens[i+1].Text
									concreteParts = append(concreteParts, kName, kVal)
									res.KeyValues[kName] = kVal
									i += 2
								}
							}
						}
					}

				case model.NodeKindLeaf, model.NodeKindLeafList:
					if !blockOnly && i < len(tokens) {
						res.Values = append(res.Values, extractRemainingValues(tokens[i:])...)
					}
					i = len(tokens)
				}
				continue
			}
		}

		// 2. Heuristic fallback (schema == nil or path not found in schema).
		if !blockOnly && len(schemaParts) > 0 && isLikelyLeafValue(tok, tokens[i:], schemaParts) {
			res.Values = append(res.Values, extractRemainingValues(tokens[i:])...)
			break
		}

		schemaParts = append(schemaParts, seg)
		concreteParts = append(concreteParts, seg)
		i++

		if secondary, isMulti := knownMultiKeyLists[seg]; isMulti {
			if i < len(tokens) && !isStructuralDelimiter(tokens[i]) {
				keyVal := tokens[i].Text
				concreteParts = append(concreteParts, keyVal)
				res.KeyValues[seg] = keyVal
				i++
				for i+1 < len(tokens) && !tokens[i].Quoted && secondary[tokens[i].Text] {
					kName := tokens[i].Text
					kVal := tokens[i+1].Text
					concreteParts = append(concreteParts, kName, kVal)
					res.KeyValues[kName] = kVal
					i += 2
				}
			}
			continue
		}

		if knownSingleKeyLists[seg] {
			if i < len(tokens) && !isStructuralDelimiter(tokens[i]) {
				keyVal := tokens[i].Text
				concreteParts = append(concreteParts, keyVal)
				res.KeyValues[seg] = keyVal
				i++
			}
			continue
		}

		// Heuristic leaf-value detection for flat lines without schema:
		// If the next token is '[', a quoted string, or the final single value token after a known leaf-like name.
		if !blockOnly && i < len(tokens) {
			if !tokens[i].Quoted && tokens[i].Text == "[" {
				vals, _ := consumeBracketValues(tokens, i)
				res.Values = append(res.Values, vals...)
				break
			}
			if tokens[i].Quoted && i == len(tokens)-1 {
				res.Values = append(res.Values, tokens[i].Text)
				break
			}
			if i == len(tokens)-1 && looksLikeLeafValueToken(tokens[i].Text, seg) {
				res.Values = append(res.Values, tokens[i].Text)
				break
			}
		}
	}

	if len(schemaParts) == 0 {
		res.SchemaPath = "/"
	} else {
		res.SchemaPath = "/" + strings.Join(schemaParts, "/")
	}
	res.ConcreteSegments = concreteParts
	if len(concreteParts) == 0 {
		res.ReconstructedPath = "/"
	} else {
		res.ReconstructedPath = "/" + strings.Join(concreteParts, " ")
	}
	if len(res.KeyValues) == 0 {
		res.KeyValues = nil
	}
	return res
}

func isStructuralDelimiter(tok Token) bool {
	if tok.Quoted {
		return false
	}
	switch tok.Text {
	case "{", "}", "[", "]", "|", ";":
		return true
	}
	return false
}

func consumeBracketValues(tokens []Token, start int) (vals []string, next int) {
	i := start + 1 // skip '['
	for i < len(tokens) {
		if !tokens[i].Quoted && tokens[i].Text == "]" {
			return vals, i + 1
		}
		if !isStructuralDelimiter(tokens[i]) {
			vals = append(vals, tokens[i].Text)
		}
		i++
	}
	return vals, i
}

func extractRemainingValues(rest []Token) []string {
	var vals []string
	for i := 0; i < len(rest); i++ {
		if !rest[i].Quoted && rest[i].Text == "[" {
			bvals, next := consumeBracketValues(rest, i)
			vals = append(vals, bvals...)
			i = next - 1
			continue
		}
		if isStructuralDelimiter(rest[i]) {
			continue
		}
		vals = append(vals, rest[i].Text)
	}
	return vals
}

// looksLikeSchemaKeyword reports whether s looks like a lowercase YANG identifier (letters, digits, hyphens).
func looksLikeSchemaKeyword(s string) bool {
	if s == "" {
		return false
	}
	if s[0] < 'a' || s[0] > 'z' {
		return false
	}
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			continue
		}
		return false
	}
	return true
}

func isLikelyLeafValue(tok Token, remaining []Token, schemaParts []string) bool {
	if tok.Quoted {
		return true
	}
	if len(remaining) == 1 && len(schemaParts) > 0 {
		return looksLikeLeafValueToken(tok.Text, schemaParts[len(schemaParts)-1])
	}
	return false
}

// looksLikeLeafValueToken heuristically recognizes scalar leaf values on flat lines
// when no SchemaIndex is available.
func looksLikeLeafValueToken(val, prevSeg string) bool {
	if val == "" {
		return false
	}
	// Known SR Linux leaf keywords that always take a scalar value.
	switch prevSeg {
	case "admin-state", "oper-state", "description", "type", "mtu",
		"autonomous-system", "router-id", "peer-as", "peer-group",
		"import-policy", "export-policy", "policy-result", "prefix-set",
		"community-set", "as-path-set", "protocol", "local-preference",
		"med", "next-hop", "mask-length-range", "default-action",
		"ip-prefix", "ipv4-address", "ipv6-address", "vlan-id",
		"lag-type", "min-links", "hold-time", "keepalive-interval":
		return true
	}
	// Pure boolean/enum scalar values.
	switch val {
	case "enable", "disable", "true", "false", "accept", "reject", "routed", "bridged":
		return true
	}
	// Numeric, IP/CIDR, or ALL-CAPS object name (e.g. "IMPORT-SPINE", "65001", "10.0.0.1").
	if startsWithDigit(val) {
		return true
	}
	if strings.Contains(val, ":") || strings.Contains(val, "/") {
		return true
	}
	hasUpper := false
	for _, r := range val {
		if r >= 'A' && r <= 'Z' {
			hasUpper = true
			break
		}
	}
	return hasUpper
}
