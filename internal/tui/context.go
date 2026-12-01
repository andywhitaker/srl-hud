package tui

import (
	"context"
	"encoding/base64"
	"sort"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"srl-hud/internal/model"
	"srl-hud/internal/parser"
)

const (
	contextDebounceDelay      = 100 * time.Millisecond
	promptChangeDebounceDelay = 60 * time.Millisecond
	typingDebounceDelay       = 240 * time.Millisecond
	dataCacheTTL              = 5 * time.Second
	fetchTimeout              = 3 * time.Second
	maxScrollbackLines        = 2000
	clickContextScroll        = 400
)

// Async Bubble Tea messages.
type (
	ptyOutputMsg struct{}

	ptyExitMsg struct {
		code int
		err  error
	}

	contextDebounceMsg struct {
		seq uint64
	}

	interfacesLoadedMsg struct {
		seq   uint64
		items []model.InterfaceInfo
		err   error
	}

	policiesLoadedMsg struct {
		seq   uint64
		items []model.RoutingPolicyInfo
		err   error
	}

	policyDetailLoadedMsg struct {
		seq    uint64
		name   string
		policy *model.RoutingPolicyInfo
		err    error
	}

	prefixSetLoadedMsg struct {
		name string
		info *model.PrefixSetInfo
		err  error
	}

	genericLeafRefLoadedMsg struct {
		seq        uint64
		targetPath string
		cacheKey   string
		scopeKeys  map[string]string
		items      []model.LeafRefCandidate
		err        error
	}

	objectPreviewLoadedMsg struct {
		seq          uint64
		concretePath string
		lines        []string
		err          error
	}

	stateValueLoadedMsg struct {
		seq   uint64
		path  string
		value string
		err   error
	}

	clipboardStatusMsg struct {
		text string
		err  error
	}

	clipboardClearMsg struct {
		seq uint64
	}
)

// resolvedContext captures the schema and contextual HUD interpretation of a CLIContext.
type resolvedContext struct {
	SchemaPath       string
	Node             *model.SchemaNode
	PromptSchemaPath string
	PromptNode       *model.SchemaNode
	PromptGNMIPath   string
	PromptKeyValues  map[string]string
	EnumNode         *model.SchemaNode // leaf (or list key leaf) providing enum/identityref/constraint options
	LeafRefTarget    string
	IsListKeyLookup  bool // true when showing existing instances for a non-leafref YANG list key
	ScopeKeys        map[string]string
	ViewKind         HUDViewKind
	FilterToken      string
	GNMIPath         string
	WatchTarget      model.WatchTarget
}

// resolveActiveContext maps a parsed CLIContext against SchemaIndex to determine
// the active YANG node, committed prompt anchor, any active leafref/enum assist,
// ancestor scope keys, filter token, and stable WatchTarget.
func resolveActiveContext(cliCtx model.CLIContext, schema model.SchemaIndex) resolvedContext {
	res := resolvedContext{
		SchemaPath:       "/",
		PromptSchemaPath: "/",
		ViewKind:         HUDViewOverview,
		GNMIPath:         "/",
		PromptGNMIPath:   "/",
	}

	norm := parser.NormalizeSegmentsToSchema(cliCtx.ActivePath, schema)
	if norm.SchemaPath != "" {
		res.SchemaPath = norm.SchemaPath
	}
	res.GNMIPath = buildGNMIPath(norm.ConcreteSegments, schema)

	promptNorm := parser.NormalizeSegmentsToSchema(cliCtx.PromptPath, schema)
	if promptNorm.SchemaPath != "" {
		res.PromptSchemaPath = promptNorm.SchemaPath
	}
	res.PromptGNMIPath = buildGNMIPath(promptNorm.ConcreteSegments, schema)
	res.PromptKeyValues = cloneScopeKeys(promptNorm.KeyValues)

	var node *model.SchemaNode
	if schema != nil && res.SchemaPath != "" {
		if n, ok := schema.Lookup(res.SchemaPath); ok {
			node = n
		}
	}
	res.Node = node

	// Universal live child-keyword filtering: when the user is mid-word typing a child
	// keyword under a container/list (e.g. "sub" under "/interface ethernet-1/1", "net" at "/",
	// or an ambiguous prefix like "bgp" when siblings "bgp-evpn"/"bgp-vpn" also exist),
	// keep the HUD anchored on the parent node and filter CHILDREN by the typed token!
	childFilter := ""
	if schema != nil && !cliCtx.TrailingSpace &&
		cliCtx.CurrentToken != "" && len(cliCtx.Tokens) > 0 && len(cliCtx.ActivePath) > 0 &&
		cliCtx.ActivePath[len(cliCtx.ActivePath)-1] == cliCtx.CurrentToken {
		parentSegs := cliCtx.ActivePath[:len(cliCtx.ActivePath)-1]
		parentNorm := parser.NormalizeSegmentsToSchema(parentSegs, schema)
		parentPath := parentNorm.SchemaPath
		if parentPath == "" {
			parentPath = "/"
		}
		var parentNode *model.SchemaNode
		if parentPath != "/" {
			parentNode, _ = schema.Lookup(parentPath)
		}
		if parentPath == "/" || parentNode != nil {
			shouldFilterParent := false
			if node == nil {
				// Partial token does not match any YANG node yet -> filter parent's CHILDREN.
				shouldFilterParent = true
			} else if parentPath != res.SchemaPath {
				// Exact match (e.g. "bgp"), check if parent has another child starting with the same prefix
				// (e.g. "bgp-evpn", "bgp-vpn") so we don't jump away mid-word before Space/Enter.
				tokLow := strings.ToLower(cliCtx.CurrentToken)
				for _, sib := range schema.Children(parentPath) {
					if sib != nil && len(sib.Name) > len(cliCtx.CurrentToken) &&
						strings.HasPrefix(strings.ToLower(sib.Name), tokLow) {
						shouldFilterParent = true
						break
					}
				}
			}
			if shouldFilterParent {
				norm = parentNorm
				res.SchemaPath = parentPath
				res.GNMIPath = buildGNMIPath(parentNorm.ConcreteSegments, schema)
				node = parentNode
				res.Node = parentNode
				childFilter = cliCtx.CurrentToken
			}
		}
	}

	if schema != nil && res.PromptSchemaPath != "" {
		if pn, ok := schema.Lookup(res.PromptSchemaPath); ok {
			res.PromptNode = pn
		}
	}

	leafRefTarget := ""
	leafRefRawPath := ""
	expectingListKey := false

	// 1. Direct leaf/leaf-list with LeafRefTarget.
	if node != nil && node.LeafRefTarget != "" {
		leafRefTarget = model.NormalizePath(node.LeafRefTarget)
		leafRefRawPath = node.LeafRefRawPath
	}

	// 2. List primary key assist:
	//    - In read-only modes (running / state), you CANNOT create or bind new entries — SR Linux
	//      only lets you enter instances that ALREADY exist in this list! So for EVERY keyed list
	//      (even if its key is a leafref like /network-instance/interface or an identityref like
	//      /network-instance/protocols/bgp/afi-safi), query existing instances of THIS list scoped
	//      to enclosing concrete ancestor keys.
	//    - In candidate (editable) mode, follow keyNode.LeafRefTarget (all compatible targets you
	//      can bind) or keyNode.Enums (all valid enum/identityref choices you can create), or fall
	//      back to existing instances of this list for free-form string/integer keys.
	isReadOnlyMode := cliCtx.Datastore == model.DatastoreRunning || cliCtx.Datastore == model.DatastoreState
	var listKeyEnumNode *model.SchemaNode
	if leafRefTarget == "" && node != nil && node.IsList() && len(node.Keys) > 0 {
		keyVal := ""
		if norm.KeyValues != nil {
			keyVal = norm.KeyValues[node.Name]
		}
		var keyNode *model.SchemaNode
		if schema != nil {
			keyNode, _ = schema.Lookup(node.Path + "/" + node.Keys[0])
		}

		expectingTypedKey := len(cliCtx.Tokens) > 0 &&
			((keyVal == "" && cliCtx.TrailingSpace) || (keyVal != "" && !cliCtx.TrailingSpace && cliCtx.CurrentToken == keyVal))

		if isReadOnlyMode {
			if expectingTypedKey {
				leafRefTarget = model.NormalizePath(node.Path + "/" + node.Keys[0])
				expectingListKey = true
				res.IsListKeyLookup = true
			}
		} else if keyNode != nil && keyNode.LeafRefTarget != "" {
			// Candidate/editable mode: activate leafref picker when no key yet or actively typing the key.
			if keyVal == "" || (!cliCtx.TrailingSpace && cliCtx.CurrentToken == keyVal) {
				leafRefTarget = model.NormalizePath(keyNode.LeafRefTarget)
				leafRefRawPath = keyNode.LeafRefRawPath
				expectingListKey = true
			}
		} else if expectingTypedKey {
			if keyNode != nil && len(keyNode.Enums) > 0 {
				// List key is a fixed enum/identityref (e.g. bgp afi-safi -> ipv4-unicast, ipv6-unicast, evpn).
				listKeyEnumNode = keyNode
				expectingListKey = true
			} else {
				// General YANG list key (e.g. ospf/instance/name, bgp/group/group-name, network-instance/name):
				// query already-created instances scoped to enclosing ancestor keys!
				leafRefTarget = model.NormalizePath(node.Path + "/" + node.Keys[0])
				expectingListKey = true
				res.IsListKeyLookup = true
			}
		}
	}

	// 3. Heuristic fallback when schema is nil or omits a leafref annotation.
	if leafRefTarget == "" && listKeyEnumNode == nil {
		var heuristicIsListKey bool
		leafRefTarget, expectingListKey, heuristicIsListKey = inferHeuristicLeafRef(res.SchemaPath, norm, cliCtx, isReadOnlyMode)
		if heuristicIsListKey {
			res.IsListKeyLookup = true
		}
	}

	res.LeafRefTarget = leafRefTarget
	res.ScopeKeys = computeLeafRefScopeKeys(res.SchemaPath, leafRefTarget, leafRefRawPath, norm.KeyValues)
	res.ViewKind = classifyLeafRefView(leafRefTarget, res.IsListKeyLookup)
	res.WatchTarget = resolveStableWatchTarget(cliCtx, norm, promptNorm)

	// Activate live enum/identityref/constraints card when typing a list key with enum/identityref
	// choices OR a non-leafref leaf that has enums/identityrefs, range/pattern, default, or units.
	if res.ViewKind == HUDViewOverview && listKeyEnumNode != nil {
		res.EnumNode = listKeyEnumNode
		res.ViewKind = HUDViewEnumOrConstraint
	} else if res.ViewKind == HUDViewOverview && node != nil && node.IsLeaf() &&
		(len(node.Enums) > 0 || node.Range != "" || node.Default != "" || node.Units != "" || len(node.Patterns) > 0) &&
		(cliCtx.TrailingSpace || len(norm.Values) > 0 || (len(cliCtx.Tokens) > 0 && cliCtx.CurrentToken != node.Name)) {
		res.EnumNode = node
		res.ViewKind = HUDViewEnumOrConstraint
	}

	// Determine live filter token (only when user is typing a value/key or partial child keyword).
	if childFilter != "" {
		res.FilterToken = childFilter
	} else if !cliCtx.TrailingSpace && cliCtx.CurrentToken != "" {
		lastSeg := lastPathSegment(res.SchemaPath)
		if len(norm.Values) > 0 && norm.Values[len(norm.Values)-1] == cliCtx.CurrentToken {
			res.FilterToken = cliCtx.CurrentToken
		} else if expectingListKey && norm.KeyValues != nil && node != nil && norm.KeyValues[node.Name] == cliCtx.CurrentToken {
			res.FilterToken = cliCtx.CurrentToken
		} else if expectingListKey && norm.KeyValues != nil && norm.KeyValues[lastSeg] == cliCtx.CurrentToken {
			res.FilterToken = cliCtx.CurrentToken
		} else if (leafRefTarget != "" || res.ViewKind == HUDViewEnumOrConstraint) && cliCtx.CurrentToken != lastSeg && cliCtx.CurrentToken != "[" && cliCtx.CurrentToken != "]" {
			// Handles partial tokens after leaf/list keywords when schema didn't classify them yet.
			if len(cliCtx.Tokens) >= 2 {
				res.FilterToken = cliCtx.CurrentToken
			}
		}
	}

	return res
}

func inferHeuristicLeafRef(schemaPath string, norm parser.NormalizedPath, cliCtx model.CLIContext, isReadOnlyMode bool) (string, bool, bool) {
	switch {
	case schemaPath == "/network-instance/interface":
		keyVal := ""
		if norm.KeyValues != nil {
			keyVal = norm.KeyValues["interface"]
		}
		if keyVal == "" || (!cliCtx.TrailingSpace && cliCtx.CurrentToken == keyVal) {
			if isReadOnlyMode {
				return "/network-instance/interface/name", true, true
			}
			return "/interface/subinterface/name", true, false
		}
	case schemaPath == "/network-instance/interface/name":
		if isReadOnlyMode {
			return "/network-instance/interface/name", false, true
		}
		return "/interface/subinterface/name", false, false
	case strings.HasSuffix(schemaPath, "/import-policy"), strings.HasSuffix(schemaPath, "/export-policy"):
		return "/routing-policy/policy/name", false, false
	case strings.HasSuffix(schemaPath, "/prefix-set"):
		return "/routing-policy/prefix-set/name", false, false
	case strings.HasSuffix(schemaPath, "/community-set"):
		return "/routing-policy/community-set/name", false, false
	case strings.HasSuffix(schemaPath, "/as-path-set"):
		return "/routing-policy/as-path-set/name", false, false
	case strings.HasSuffix(schemaPath, "/peer-group"):
		return "/network-instance/protocols/bgp/group/group-name", false, false
	case strings.HasSuffix(schemaPath, "/tls-profile"):
		return "/system/tls/profile/name", false, false
	case strings.HasSuffix(schemaPath, "/ipv4-filter"):
		return "/acl/ipv4-filter/name", false, false
	case strings.HasSuffix(schemaPath, "/ipv6-filter"):
		return "/acl/ipv6-filter/name", false, false
	case strings.HasSuffix(schemaPath, "/acl-filter"):
		return "/acl/acl-filter/name", false, false
	}
	return "", false, false
}

func splitNormalizedPath(p string) []string {
	norm := strings.Trim(model.NormalizePath(p), "/")
	if norm == "" {
		return nil
	}
	return strings.Split(norm, "/")
}

// computeLeafRefScopeKeys extracts enclosing ancestor list keys from keyValues whenever
// a leafref is relative (LeafRefRawPath does not start with "/") or its normalized target
// shares leading ancestor segments with schemaPath (e.g. /network-instance/protocols/bgp/neighbor/peer-group
// targeting /network-instance/protocols/bgp/group/group-name shares "network-instance").
func computeLeafRefScopeKeys(schemaPath, leafRefTarget, leafRefRawPath string, keyValues map[string]string) map[string]string {
	if leafRefTarget == "" || len(keyValues) == 0 {
		return nil
	}
	targetParts := splitNormalizedPath(leafRefTarget)
	if len(targetParts) < 3 {
		// Target has no ancestor segments before its terminal list (e.g. "/network-instance/name").
		return nil
	}
	targetAncestors := targetParts[:len(targetParts)-2]
	srcParts := splitNormalizedPath(schemaPath)

	commonLen := 0
	for commonLen < len(srcParts) && commonLen < len(targetAncestors) && srcParts[commonLen] == targetAncestors[commonLen] {
		commonLen++
	}

	rawTrim := strings.TrimSpace(leafRefRawPath)
	isRelative := rawTrim != "" && !strings.HasPrefix(rawTrim, "/")

	scope := make(map[string]string)
	for i := 0; i < commonLen; i++ {
		seg := targetAncestors[i]
		if v := strings.TrimSpace(keyValues[seg]); v != "" {
			scope[seg] = v
		}
	}
	if isRelative {
		for i := commonLen; i < len(targetAncestors); i++ {
			seg := targetAncestors[i]
			if v := strings.TrimSpace(keyValues[seg]); v != "" {
				scope[seg] = v
			}
		}
	}
	if len(scope) == 0 {
		return nil
	}
	return scope
}

func cloneScopeKeys(in map[string]string) map[string]string {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

// formatScopeKey renders user-visible YANG ancestor scopeKeys deterministically as "k1=v1,k2=v2"
// for UI display, skipping internal '@'-prefixed metadata keys such as "@datastore".
func formatScopeKey(scopeKeys map[string]string) string {
	if len(scopeKeys) == 0 {
		return ""
	}
	keys := make([]string, 0, len(scopeKeys))
	for k, v := range scopeKeys {
		k = strings.TrimSpace(k)
		if k != "" && !strings.HasPrefix(k, "@") && strings.TrimSpace(v) != "" {
			keys = append(keys, k)
		}
	}
	if len(keys) == 0 {
		return ""
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, k+"="+strings.TrimSpace(scopeKeys[k]))
	}
	return strings.Join(parts, ",")
}

func makeGenericLeafRefCacheKey(targetPath string, scopeKeys map[string]string) string {
	norm := model.NormalizePath(targetPath)
	sk := formatScopeKey(scopeKeys)
	if sk == "" {
		return norm
	}
	return norm + "|" + sk
}

// resolveLeafRefObjectPath constructs the concrete gNMI object path for a referenced leafref
// value (e.g. peer-group "SPINES" inside network-instance "default" ->
// "/network-instance[name=default]/protocols/bgp/group[group-name=SPINES]").
func resolveLeafRefObjectPath(
	schemaPath, leafRefTarget, leafRefRawPath, refValue string,
	keyValues map[string]string,
	schema model.SchemaIndex,
) string {
	refValue = strings.TrimSpace(refValue)
	if leafRefTarget == "" || refValue == "" {
		return ""
	}
	parts := splitNormalizedPath(leafRefTarget)
	if len(parts) < 2 {
		return ""
	}

	keyLeaf := parts[len(parts)-1]
	listParts := parts[:len(parts)-1]
	scopeKeys := computeLeafRefScopeKeys(schemaPath, leafRefTarget, leafRefRawPath, keyValues)

	out := make([]string, 0, len(listParts))
	for i, seg := range listParts {
		curSchema := "/" + strings.Join(listParts[:i+1], "/")
		var segNode *model.SchemaNode
		if schema != nil {
			if n, ok := schema.Lookup(curSchema); ok {
				segNode = n
			}
		}

		// Terminal list node: bind the referenced value to keyLeaf (plus any secondary keys).
		if i == len(listParts)-1 {
			preds := []string{keyLeaf + "=" + refValue}
			if segNode != nil && segNode.IsList() && len(segNode.Keys) > 1 {
				for _, sk := range segNode.Keys {
					if sk == keyLeaf {
						continue
					}
					sv := ""
					if keyValues != nil {
						sv = strings.TrimSpace(keyValues[sk])
					}
					if sv == "" && sk == "type" {
						low := strings.ToLower(schemaPath)
						switch {
						case strings.Contains(low, "ipv4"):
							sv = "ipv4"
						case strings.Contains(low, "ipv6"):
							sv = "ipv6"
						case strings.Contains(low, "mac"):
							sv = "mac"
						}
					}
					if sv == "" {
						sv = "*"
					}
					preds = append(preds, sk+"="+sv)
				}
			}
			out = append(out, seg+"["+strings.Join(preds, "][")+"]")
			continue
		}

		// Ancestor segment: bind concrete key from scopeKeys if present, or "*" if it is a list.
		if scopeVal := strings.TrimSpace(scopeKeys[seg]); scopeVal != "" {
			ancKey := primaryKeyLeafForSegment(seg, segNode)
			out = append(out, seg+"["+ancKey+"="+scopeVal+"]")
			continue
		}
		if (segNode != nil && segNode.IsList()) || knownDefaultKeyName[seg] != "" {
			ancKey := primaryKeyLeafForSegment(seg, segNode)
			out = append(out, seg+"["+ancKey+"=*]")
			continue
		}
		out = append(out, seg)
	}

	return "/" + strings.Join(out, "/")
}

func primaryKeyLeafForSegment(seg string, node *model.SchemaNode) string {
	if node != nil && len(node.Keys) > 0 && node.Keys[0] != "" {
		return node.Keys[0]
	}
	if k, ok := knownDefaultKeyName[seg]; ok && k != "" {
		return k
	}
	return "name"
}

func classifyLeafRefView(targetPath string, isListKeyLookup bool) HUDViewKind {
	if targetPath == "" {
		return HUDViewOverview
	}
	norm := model.NormalizePath(targetPath)
	switch {
	case norm == "/interface/subinterface/name" && !isListKeyLookup:
		return HUDViewInterfaceLeafRef
	case isPolicyLeafRef(norm):
		return HUDViewPolicyLeafRef
	default:
		return HUDViewGenericLeafRef
	}
}

func isInterfaceLeafRef(targetPath string) bool {
	p := model.NormalizePath(targetPath)
	return p == "/interface/subinterface/name"
}

func isPolicyLeafRef(targetPath string) bool {
	p := model.NormalizePath(targetPath)
	return p == "/routing-policy/policy/name" ||
		p == "/routing-policy/policy"
}

func isPrefixSetLeafRef(targetPath string) bool {
	p := model.NormalizePath(targetPath)
	return p == "/routing-policy/prefix-set/name" ||
		p == "/routing-policy/prefix-set"
}

func lastPathSegment(schemaPath string) string {
	p := strings.Trim(schemaPath, "/")
	if p == "" {
		return ""
	}
	if idx := strings.LastIndexByte(p, '/'); idx >= 0 {
		return p[idx+1:]
	}
	return p
}

// knownDefaultKeyName provides standard SR Linux YANG key leaf names when SchemaIndex
// is nil or lacks a given list node, used for formatting copyable gNMI paths.
var knownDefaultKeyName = map[string]string{
	"interface":        "name",
	"subinterface":     "index",
	"address":          "ip-prefix",
	"network-instance": "name",
	"group":            "group-name",
	"neighbor":         "peer-address",
	"policy":           "name",
	"statement":        "name",
	"prefix-set":       "name",
	"prefix":           "ip-prefix",
	"community-set":    "name",
	"as-path-set":      "name",
	"entry":            "sequence-id",
	"acl-filter":       "name",
	"ipv4-filter":      "name",
	"ipv6-filter":      "name",
	"route":            "prefix",
	"next-hop-group":   "name",
	"grpc-server":      "name",
	"instance":         "name",
	"area":             "area-id",
	"tunnel-interface": "name",
	"vxlan-interface":  "index",
	"profile":          "name",
	"server-profile":   "name",
	"client-profile":   "name",
	"tls-profile":      "name",
}

// buildGNMIPath converts concrete SR Linux CLI path segments into a standard gNMI path
// with list key predicates (e.g. "/network-instance[name=default]/protocols/bgp/group[group-name=SPINES]/import-policy").
func buildGNMIPath(concreteSegments []string, schema model.SchemaIndex) string {
	if len(concreteSegments) == 0 {
		return "/"
	}

	var out []string
	var schemaParts []string

	i := 0
	for i < len(concreteSegments) {
		seg := concreteSegments[i]
		candidate := "/" + strings.Join(append(append([]string{}, schemaParts...), seg), "/")

		var node *model.SchemaNode
		if schema != nil {
			if n, ok := schema.Lookup(candidate); ok {
				node = n
			}
		}

		schemaParts = append(schemaParts, seg)
		i++

		if node != nil && node.IsList() && len(node.Keys) > 0 {
			if i < len(concreteSegments) {
				// Keyed YANG lists in concrete SR Linux CLI paths always carry their positional
				// primary key immediately after the list name (even if the partial or full key
				// matches a child container name such as "ethernet" or "lag").
				nextSeg := concreteSegments[i]
				var preds []string
				preds = append(preds, node.Keys[0]+"="+nextSeg)
				i++
				if len(node.Keys) > 1 {
					secKeys := make(map[string]bool, len(node.Keys)-1)
					for _, k := range node.Keys[1:] {
						secKeys[k] = true
					}
					for i+1 < len(concreteSegments) && secKeys[concreteSegments[i]] {
						preds = append(preds, concreteSegments[i]+"="+concreteSegments[i+1])
						i += 2
					}
				}
				out = append(out, seg+"["+strings.Join(preds, "][")+"]")
				continue
			}
			out = append(out, seg)
			continue
		}

		if node == nil {
			if keyName, isKnownList := knownDefaultKeyName[seg]; isKnownList && i < len(concreteSegments) {
				val := concreteSegments[i]
				i++
				out = append(out, seg+"["+keyName+"="+val+"]")
				continue
			}
		}

		out = append(out, seg)
	}

	return "/" + strings.Join(out, "/")
}

// buildGNMIPathForTarget builds the best gNMI path for an inspected ClickedTarget or SchemaNode.
func buildGNMIPathForTarget(target *model.ClickedTarget, node *model.SchemaNode, schema model.SchemaIndex) string {
	if target != nil && len(target.PathSegments) > 0 {
		return buildGNMIPath(target.PathSegments, schema)
	}
	if node != nil && node.Path != "" {
		return node.Path
	}
	if target != nil && target.SchemaPath != "" {
		return target.SchemaPath
	}
	return "/"
}

// flattenSubinterfaces collects all subinterfaces across all interfaces, filters them by
// the user's partial token, and orders unbound ([FREE]) subinterfaces first for fast binding.
func flattenSubinterfaces(ifaces []model.InterfaceInfo, filter string) []model.SubinterfaceInfo {
	f := strings.ToLower(strings.TrimSpace(filter))
	var out []model.SubinterfaceInfo
	for _, ifc := range ifaces {
		for _, sub := range ifc.Subinterfaces {
			if f != "" && !subinterfaceMatches(sub, f) {
				continue
			}
			out = append(out, sub)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		iFree := out[i].NetworkInstance == ""
		jFree := out[j].NetworkInstance == ""
		if iFree != jFree {
			return iFree // Unbound [FREE] interfaces first.
		}
		return out[i].Name < out[j].Name
	})
	return out
}

func subinterfaceMatches(sub model.SubinterfaceInfo, lowerFilter string) bool {
	if strings.Contains(strings.ToLower(sub.Name), lowerFilter) {
		return true
	}
	if strings.Contains(strings.ToLower(sub.Description), lowerFilter) {
		return true
	}
	if strings.Contains(strings.ToLower(sub.NetworkInstance), lowerFilter) {
		return true
	}
	for _, ip := range sub.IPv4Addrs {
		if strings.Contains(strings.ToLower(ip), lowerFilter) {
			return true
		}
	}
	for _, ip := range sub.IPv6Addrs {
		if strings.Contains(strings.ToLower(ip), lowerFilter) {
			return true
		}
	}
	return false
}

// filterPolicies filters routing policies by case-insensitive substring match,
// ranking prefix matches ahead of general substring matches.
func filterPolicies(policies []model.RoutingPolicyInfo, filter string) []model.RoutingPolicyInfo {
	f := strings.ToLower(strings.TrimSpace(filter))
	out := make([]model.RoutingPolicyInfo, 0, len(policies))
	for _, p := range policies {
		if f == "" || strings.Contains(strings.ToLower(p.Name), f) {
			out = append(out, p)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if f != "" {
			ip := strings.HasPrefix(strings.ToLower(out[i].Name), f)
			jp := strings.HasPrefix(strings.ToLower(out[j].Name), f)
			if ip != jp {
				return ip
			}
		}
		return out[i].Name < out[j].Name
	})
	return out
}

// filterGenericCandidates filters generic leafref candidates by partial token.
func filterGenericCandidates(items []model.LeafRefCandidate, filter string) []model.LeafRefCandidate {
	f := strings.ToLower(strings.TrimSpace(filter))
	out := make([]model.LeafRefCandidate, 0, len(items))
	for _, c := range items {
		if f == "" ||
			strings.Contains(strings.ToLower(c.Value), f) ||
			strings.Contains(strings.ToLower(c.Summary), f) ||
			strings.Contains(strings.ToLower(c.Tag), f) {
			out = append(out, c)
		}
	}
	return out
}

// formatOSC52 encodes text into an xterm OSC 52 clipboard escape sequence.
func formatOSC52(text string) string {
	encoded := base64.StdEncoding.EncodeToString([]byte(text))
	return "\x1b]52;c;" + encoded + "\x07"
}

// Async DataProvider fetch commands (never block Bubble Tea Update/View).

func fetchInterfacesCmd(provider model.DataProvider, seq uint64) tea.Cmd {
	if provider == nil {
		return nil
	}
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), fetchTimeout)
		defer cancel()
		items, err := provider.ListInterfaces(ctx)
		return interfacesLoadedMsg{seq: seq, items: items, err: err}
	}
}

func fetchPoliciesCmd(provider model.DataProvider, seq uint64) tea.Cmd {
	if provider == nil {
		return nil
	}
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), fetchTimeout)
		defer cancel()
		items, err := provider.ListRoutingPolicies(ctx)
		return policiesLoadedMsg{seq: seq, items: items, err: err}
	}
}

func fetchPolicyDetailCmd(provider model.DataProvider, seq uint64, name string) tea.Cmd {
	if provider == nil || name == "" {
		return nil
	}
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), fetchTimeout)
		defer cancel()
		pol, err := provider.GetRoutingPolicy(ctx, name)
		return policyDetailLoadedMsg{seq: seq, name: name, policy: pol, err: err}
	}
}

func fetchPrefixSetCmd(provider model.DataProvider, name string) tea.Cmd {
	if provider == nil || name == "" {
		return nil
	}
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), fetchTimeout)
		defer cancel()
		ps, err := provider.GetPrefixSet(ctx, name)
		return prefixSetLoadedMsg{name: name, info: ps, err: err}
	}
}

func fetchGenericLeafRefCmd(provider model.DataProvider, seq uint64, targetPath string, scopeKeys map[string]string, cacheKey string) tea.Cmd {
	if provider == nil || targetPath == "" {
		return nil
	}
	clonedScope := cloneScopeKeys(scopeKeys)
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), fetchTimeout)
		defer cancel()
		items, err := provider.QueryLeafRefTargetsScoped(ctx, targetPath, clonedScope)
		return genericLeafRefLoadedMsg{
			seq:        seq,
			targetPath: targetPath,
			cacheKey:   cacheKey,
			scopeKeys:  clonedScope,
			items:      items,
			err:        err,
		}
	}
}

func fetchObjectPreviewCmd(provider model.DataProvider, seq uint64, concretePath string) tea.Cmd {
	if provider == nil || concretePath == "" {
		return nil
	}
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), fetchTimeout)
		defer cancel()
		lines, err := provider.GetObjectPreview(ctx, concretePath)
		return objectPreviewLoadedMsg{
			seq:          seq,
			concretePath: concretePath,
			lines:        lines,
			err:          err,
		}
	}
}

func fetchStateValueCmd(provider model.DataProvider, seq uint64, concretePath string) tea.Cmd {
	return fetchDatastoreValueCmd(provider, seq, concretePath, "")
}

func fetchDatastoreValueCmd(provider model.DataProvider, seq uint64, concretePath string, datastoreMode string) tea.Cmd {
	if provider == nil || concretePath == "" {
		return nil
	}
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), fetchTimeout)
		defer cancel()
		val, err := provider.GetDatastoreValue(ctx, concretePath, datastoreMode)
		return stateValueLoadedMsg{seq: seq, path: concretePath, value: val, err: err}
	}
}

func scheduleContextDebounceCmd(seq uint64) tea.Cmd {
	return scheduleContextDebounceCmdWithDelay(seq, contextDebounceDelay)
}

func scheduleContextDebounceCmdWithDelay(seq uint64, delay time.Duration) tea.Cmd {
	return tea.Tick(delay, func(time.Time) tea.Msg {
		return contextDebounceMsg{seq: seq}
	})
}

// resolveStableWatchTarget picks the realtime gNMI Subscribe target without thrashing on
// in-progress partial key tokens (e.g. typing "interface eth" or "ospf instance ma").
// While a key token is still being typed without a trailing space, it stays anchored to
// the committed prompt's watch target until the user finishes the token or commits the context.
func resolveStableWatchTarget(cliCtx model.CLIContext, norm, promptNorm parser.NormalizedPath) model.WatchTarget {
	promptTarget := detectWatchTarget(promptNorm.SchemaPath, promptNorm.KeyValues)
	activeTarget := detectWatchTarget(norm.SchemaPath, norm.KeyValues)

	if activeTarget.Kind == "" {
		return promptTarget
	}

	// If the user is mid-token (no trailing space) and typing the exact key that drives
	// activeTarget, keep the committed promptTarget (or drop only the partial sub-key) so
	// we don't cancel & restart gNMI Subscribe on every single letter typed.
	if !cliCtx.TrailingSpace && cliCtx.CurrentToken != "" && len(cliCtx.Tokens) > 0 {
		tok := strings.TrimSpace(cliCtx.CurrentToken)
		if watchTargetDependsOnPartialToken(activeTarget, promptTarget, tok) {
			return promptTarget
		}
	}

	return activeTarget
}

func watchTargetDependsOnPartialToken(active, prompt model.WatchTarget, tok string) bool {
	if tok == "" {
		return false
	}
	switch active.Kind {
	case model.WatchInterface:
		return active.InterfaceName != prompt.InterfaceName &&
			(strings.EqualFold(active.InterfaceName, tok) || strings.EqualFold(active.InterfaceName, stripSubifSuffix(tok)))
	case model.WatchNetworkInstance:
		return active.NetworkInstance != prompt.NetworkInstance &&
			strings.EqualFold(active.NetworkInstance, tok)
	case model.WatchBGP:
		return active.NetworkInstance != prompt.NetworkInstance &&
			strings.EqualFold(active.NetworkInstance, tok)
	case model.WatchOSPF:
		if active.InstanceName != "" && active.InstanceName != prompt.InstanceName && strings.EqualFold(active.InstanceName, tok) {
			return true
		}
		return active.NetworkInstance != prompt.NetworkInstance && strings.EqualFold(active.NetworkInstance, tok)
	case model.WatchISIS:
		if active.InstanceName != "" && active.InstanceName != prompt.InstanceName && strings.EqualFold(active.InstanceName, tok) {
			return true
		}
		return active.NetworkInstance != prompt.NetworkInstance && strings.EqualFold(active.NetworkInstance, tok)
	case model.WatchVXLAN:
		if active.VXLANIndex != "" && active.VXLANIndex != prompt.VXLANIndex && strings.EqualFold(active.VXLANIndex, tok) {
			return true
		}
		return active.TunnelInterface != prompt.TunnelInterface && strings.EqualFold(active.TunnelInterface, tok)
	}
	return false
}

func scheduleClipboardClearCmd(seq uint64) tea.Cmd {
	return tea.Tick(2500*time.Millisecond, func(time.Time) tea.Msg {
		return clipboardClearMsg{seq: seq}
	})
}
