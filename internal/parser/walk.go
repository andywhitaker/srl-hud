package parser

import (
	"strings"

	"srl-hud/internal/model"
)

// CursorExpectation describes the exact grammatical slot the user's cursor currently
// occupies in the SR Linux CLI command line according to the YANG schema.
type CursorExpectation int

const (
	// ExpectChildKeyword means the cursor is positioned under root "/", a container,
	// or a fully keyed list instance, expecting a child YANG keyword (optionally
	// filtered by PartialToken while mid-word).
	ExpectChildKeyword CursorExpectation = iota

	// ExpectListKey means the cursor is positioned immediately after a keyed YANG list
	// keyword (with trailing space, or mid-word typing the list's primary key).
	ExpectListKey

	// ExpectLeafValue means the cursor is positioned after a YANG leaf or leaf-list
	// keyword, expecting a value (enum, identityref, leafref, or constrained scalar).
	ExpectLeafValue
)

// WalkResult is the unified single-pass result of walking CLIContext against a
// compiled YANG SchemaIndex.
type WalkResult struct {
	Norm         NormalizedPath
	Node         *model.SchemaNode
	KeyNode      *model.SchemaNode
	Expectation  CursorExpectation
	PartialToken string
}

// WalkCLIContext performs a single schema-driven state-machine walk over cliCtx.ActivePath
// to determine the exact YANG anchor node, extracted list keys, concrete segments,
// grammatical cursor expectation (child keyword, list key, or leaf value), and any
// mid-word partial token being typed.
//
// When schema is nil (or a subtree is absent from schema), it falls back gracefully
// to NormalizeSegmentsToSchema heuristics so offline/minimal test schemas still work.
func WalkCLIContext(cliCtx model.CLIContext, schema model.SchemaIndex) WalkResult {
	if schema == nil {
		return walkCLIContextHeuristic(cliCtx)
	}

	segs := cliCtx.ActivePath
	res := WalkResult{
		Norm: NormalizedPath{
			SchemaPath:        "/",
			ReconstructedPath: "/",
			KeyValues:         make(map[string]string),
		},
		Expectation: ExpectChildKeyword,
	}
	if len(segs) == 0 {
		return res
	}

	var (
		schemaParts   []string
		concreteParts []string
		curNode       *model.SchemaNode
		curKeyNode    *model.SchemaNode
		expect        = ExpectChildKeyword
	)

	typingLast := !cliCtx.TrailingSpace && cliCtx.CurrentToken != "" && len(cliCtx.Tokens) > 0

	i := 0
	for i < len(segs) {
		seg := segs[i]
		isLastTyped := typingLast && i == len(segs)-1 && seg == cliCtx.CurrentToken

		// Skip structural delimiters unless inside leaf value extraction.
		if expect != ExpectLeafValue && (seg == "{" || seg == "}" || seg == "]" || seg == ";" || seg == "/") {
			i++
			continue
		}

		switch expect {
		case ExpectChildKeyword:
			parentPath := "/"
			if len(schemaParts) > 0 {
				parentPath = "/" + strings.Join(schemaParts, "/")
			}
			candidatePath := "/" + seg
			if len(schemaParts) > 0 {
				candidatePath = parentPath + "/" + seg
			}

			childNode, found := schema.Lookup(candidatePath)
			if !found {
				if isLastTyped {
					// User is mid-word typing a partial child keyword (e.g. "sub", "p") —
					// stay anchored on parent and filter CHILDREN by this prefix.
					res.PartialToken = seg
					i = len(segs)
					break
				}
				// Unrecognized non-final segment (e.g. partial schema in minimal tests):
				// fall back to heuristic normalization for the full path so nothing breaks.
				return walkCLIContextHeuristic(cliCtx)
			}

			if isLastTyped && hasLongerSiblingPrefix(schema, parentPath, seg) {
				// Exact match (e.g. "bgp") that is also a prefix of siblings ("bgp-evpn", "bgp-vpn"):
				// stay anchored on parent until Space/Enter disambiguates.
				res.PartialToken = seg
				i = len(segs)
				break
			}

			schemaParts = append(schemaParts, seg)
			concreteParts = append(concreteParts, seg)
			curNode = childNode
			curKeyNode = nil
			i++

			switch childNode.Kind {
			case model.NodeKindList:
				if len(childNode.Keys) > 0 {
					if kn, ok := schema.Lookup(childNode.Path + "/" + childNode.Keys[0]); ok {
						curKeyNode = kn
					}
					expect = ExpectListKey
				} else {
					expect = ExpectChildKeyword
				}
			case model.NodeKindLeaf, model.NodeKindLeafList:
				expect = ExpectLeafValue
			default:
				expect = ExpectChildKeyword
			}

		case ExpectListKey:
			// In SR Linux CLI grammar, a keyed YANG list always takes its positional
			// primary key immediately after the list name.
			listName := ""
			if curNode != nil {
				listName = curNode.Name
			}
			concreteParts = append(concreteParts, seg)
			if listName != "" {
				res.Norm.KeyValues[listName] = seg
			}
			i++

			if isLastTyped {
				// Still typing the key value (no trailing space yet): keep ExpectListKey
				// active so the HUD filters list-key / leafref candidates live.
				res.PartialToken = seg
				break
			}

			// Consume any multi-key named key pairs ("<keyName> <keyVal>") that follow.
			if curNode != nil && len(curNode.Keys) > 1 {
				secondary := make(map[string]bool, len(curNode.Keys)-1)
				for _, k := range curNode.Keys[1:] {
					secondary[k] = true
				}
				for i+1 < len(segs) && secondary[segs[i]] {
					kName := segs[i]
					kVal := segs[i+1]
					concreteParts = append(concreteParts, kName, kVal)
					res.Norm.KeyValues[kName] = kVal
					i += 2
				}
			}

			// Key is complete -> subsequent tokens select children of this list instance.
			expect = ExpectChildKeyword
			curKeyNode = nil

		case ExpectLeafValue:
			// Remaining tokens are leaf or leaf-list values (skipping bracket delimiters).
			for i < len(segs) {
				v := segs[i]
				if v != "[" && v != "]" && v != "{" && v != "}" && v != ";" {
					res.Norm.Values = append(res.Norm.Values, v)
				}
				i++
			}
			if typingLast && cliCtx.CurrentToken != "[" && cliCtx.CurrentToken != "]" {
				res.PartialToken = cliCtx.CurrentToken
			}
		}
	}

	if len(schemaParts) > 0 {
		res.Norm.SchemaPath = "/" + strings.Join(schemaParts, "/")
	}
	res.Norm.ConcreteSegments = concreteParts
	if len(concreteParts) > 0 {
		res.Norm.ReconstructedPath = "/" + strings.Join(concreteParts, " ")
	}
	res.Node = curNode
	res.KeyNode = curKeyNode
	res.Expectation = expect

	// If we landed on a keyed list via an idle prompt (no active CLI tokens, e.g.
	// rare unkeyed prompt header) or directly after typing the list keyword WITHOUT
	// trailing space (e.g. "network-instance" before space), don't pop list-key assist
	// until either space is pressed OR the list key is a leafref/typing is active.
	if expect == ExpectListKey && len(cliCtx.Tokens) == 0 && res.Norm.KeyValues[curNode.Name] == "" {
		// Idle prompt without key (unusual): remain in ExpectListKey with empty partial.
	}

	return res
}

func hasLongerSiblingPrefix(schema model.SchemaIndex, parentPath, token string) bool {
	if schema == nil || token == "" {
		return false
	}
	tokLow := strings.ToLower(token)
	for _, sib := range schema.Children(parentPath) {
		if sib != nil && len(sib.Name) > len(token) && strings.HasPrefix(strings.ToLower(sib.Name), tokLow) {
			return true
		}
	}
	return false
}

func walkCLIContextHeuristic(cliCtx model.CLIContext) WalkResult {
	norm := NormalizeSegmentsToSchema(cliCtx.ActivePath, nil)
	res := WalkResult{
		Norm:        norm,
		Expectation: ExpectChildKeyword,
	}
	if len(norm.Values) > 0 {
		res.Expectation = ExpectLeafValue
	}
	if !cliCtx.TrailingSpace && cliCtx.CurrentToken != "" {
		lastSeg := ""
		if norm.SchemaPath != "" && norm.SchemaPath != "/" {
			if idx := strings.LastIndexByte(norm.SchemaPath, '/'); idx >= 0 {
				lastSeg = norm.SchemaPath[idx+1:]
			}
		}
		if len(norm.Values) > 0 && norm.Values[len(norm.Values)-1] == cliCtx.CurrentToken {
			res.PartialToken = cliCtx.CurrentToken
		} else if norm.KeyValues[lastSeg] == cliCtx.CurrentToken {
			res.Expectation = ExpectListKey
			res.PartialToken = cliCtx.CurrentToken
		} else if len(cliCtx.Tokens) >= 2 && cliCtx.CurrentToken != lastSeg && cliCtx.CurrentToken != "[" && cliCtx.CurrentToken != "]" {
			res.PartialToken = cliCtx.CurrentToken
		}
	}
	return res
}
