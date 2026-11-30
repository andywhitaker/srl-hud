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
	contextDebounceDelay = 100 * time.Millisecond
	dataCacheTTL         = 5 * time.Second
	fetchTimeout         = 3 * time.Second
	maxScrollbackLines   = 2000
	clickContextScroll   = 400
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
		items      []model.LeafRefCandidate
		err        error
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
	SchemaPath    string
	Node          *model.SchemaNode
	LeafRefTarget string
	ViewKind      HUDViewKind
	FilterToken   string
	GNMIPath      string
}

// resolveActiveContext maps a parsed CLIContext against SchemaIndex to determine
// the active YANG node, any active leafref target, filter token, and HUD view kind.
func resolveActiveContext(cliCtx model.CLIContext, schema model.SchemaIndex) resolvedContext {
	res := resolvedContext{
		SchemaPath: "/",
		ViewKind:   HUDViewOverview,
		GNMIPath:   "/",
	}

	norm := parser.NormalizeSegmentsToSchema(cliCtx.ActivePath, schema)
	if norm.SchemaPath != "" {
		res.SchemaPath = norm.SchemaPath
	}
	res.GNMIPath = buildGNMIPath(norm.ConcreteSegments, schema)

	var node *model.SchemaNode
	if schema != nil && res.SchemaPath != "" {
		if n, ok := schema.Lookup(res.SchemaPath); ok {
			node = n
		}
	}
	res.Node = node

	leafRefTarget := ""
	expectingListKey := false

	// 1. Direct leaf/leaf-list with LeafRefTarget.
	if node != nil && node.LeafRefTarget != "" {
		leafRefTarget = model.NormalizePath(node.LeafRefTarget)
	}

	// 2. List whose primary key leaf is a leafref (e.g. /network-instance/interface -> key leaf "name"
	//    with LeafRefTarget "/interface/subinterface/name").
	if leafRefTarget == "" && node != nil && node.IsList() && len(node.Keys) > 0 && schema != nil {
		keyPath := node.Path + "/" + node.Keys[0]
		if keyNode, ok := schema.Lookup(keyPath); ok && keyNode.LeafRefTarget != "" {
			keyVal := ""
			if norm.KeyValues != nil {
				keyVal = norm.KeyValues[node.Name]
			}
			// Activate when no key has been completed yet, OR when user is actively typing the key token.
			if keyVal == "" || (!cliCtx.TrailingSpace && cliCtx.CurrentToken == keyVal) {
				leafRefTarget = model.NormalizePath(keyNode.LeafRefTarget)
				expectingListKey = true
			}
		}
	}

	// 3. Heuristic fallback when schema is nil or omits a leafref annotation.
	if leafRefTarget == "" {
		leafRefTarget, expectingListKey = inferHeuristicLeafRef(res.SchemaPath, norm, cliCtx)
	}

	res.LeafRefTarget = leafRefTarget
	res.ViewKind = classifyLeafRefView(leafRefTarget)

	// Determine live filter token (only when user is typing a value/key, NOT when typing the schema keyword itself).
	if !cliCtx.TrailingSpace && cliCtx.CurrentToken != "" {
		lastSeg := lastPathSegment(res.SchemaPath)
		if len(norm.Values) > 0 && norm.Values[len(norm.Values)-1] == cliCtx.CurrentToken {
			res.FilterToken = cliCtx.CurrentToken
		} else if expectingListKey && norm.KeyValues != nil && node != nil && norm.KeyValues[node.Name] == cliCtx.CurrentToken {
			res.FilterToken = cliCtx.CurrentToken
		} else if expectingListKey && norm.KeyValues != nil && norm.KeyValues[lastSeg] == cliCtx.CurrentToken {
			res.FilterToken = cliCtx.CurrentToken
		} else if leafRefTarget != "" && cliCtx.CurrentToken != lastSeg && cliCtx.CurrentToken != "[" && cliCtx.CurrentToken != "]" {
			// Handles partial tokens after leaf/list keywords when schema didn't classify them yet.
			if len(cliCtx.Tokens) >= 2 {
				res.FilterToken = cliCtx.CurrentToken
			}
		}
	}

	return res
}

func inferHeuristicLeafRef(schemaPath string, norm parser.NormalizedPath, cliCtx model.CLIContext) (string, bool) {
	switch {
	case schemaPath == "/network-instance/interface":
		keyVal := ""
		if norm.KeyValues != nil {
			keyVal = norm.KeyValues["interface"]
		}
		if keyVal == "" || (!cliCtx.TrailingSpace && cliCtx.CurrentToken == keyVal) {
			return "/interface/subinterface/name", true
		}
	case schemaPath == "/network-instance/interface/name":
		return "/interface/subinterface/name", false
	case strings.HasSuffix(schemaPath, "/import-policy"), strings.HasSuffix(schemaPath, "/export-policy"):
		return "/routing-policy/policy/name", false
	case strings.HasSuffix(schemaPath, "/prefix-set"):
		return "/routing-policy/prefix-set/name", false
	case strings.HasSuffix(schemaPath, "/peer-group"):
		return "/network-instance/protocols/bgp/group/group-name", false
	}
	return "", false
}

func classifyLeafRefView(targetPath string) HUDViewKind {
	if targetPath == "" {
		return HUDViewOverview
	}
	norm := model.NormalizePath(targetPath)
	switch {
	case isInterfaceLeafRef(norm):
		return HUDViewInterfaceLeafRef
	case isPolicyLeafRef(norm):
		return HUDViewPolicyLeafRef
	default:
		return HUDViewGenericLeafRef
	}
}

func isInterfaceLeafRef(targetPath string) bool {
	p := model.NormalizePath(targetPath)
	return p == "/interface/subinterface/name" ||
		p == "/interface/name" ||
		(strings.HasPrefix(p, "/interface/") && strings.HasSuffix(p, "/name"))
}

func isPolicyLeafRef(targetPath string) bool {
	p := model.NormalizePath(targetPath)
	return p == "/routing-policy/policy/name" ||
		p == "/routing-policy/policy" ||
		strings.Contains(p, "/routing-policy/policy/")
}

func isPrefixSetLeafRef(targetPath string) bool {
	p := model.NormalizePath(targetPath)
	return p == "/routing-policy/prefix-set/name" ||
		p == "/routing-policy/prefix-set" ||
		strings.Contains(p, "/routing-policy/prefix-set/")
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
	"ipv4-filter":      "name",
	"ipv6-filter":      "name",
	"route":            "prefix",
	"next-hop-group":   "name",
	"grpc-server":      "name",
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
				// Avoid consuming a child schema keyword as a key value.
				nextSeg := concreteSegments[i]
				if _, isChild := schema.Lookup(candidate + "/" + nextSeg); !isChild {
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

func fetchGenericLeafRefCmd(provider model.DataProvider, seq uint64, targetPath string) tea.Cmd {
	if provider == nil || targetPath == "" {
		return nil
	}
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), fetchTimeout)
		defer cancel()
		items, err := provider.QueryLeafRefTargets(ctx, targetPath)
		return genericLeafRefLoadedMsg{seq: seq, targetPath: targetPath, items: items, err: err}
	}
}

func fetchStateValueCmd(provider model.DataProvider, seq uint64, concretePath string) tea.Cmd {
	if provider == nil || concretePath == "" {
		return nil
	}
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), fetchTimeout)
		defer cancel()
		val, err := provider.GetStateValue(ctx, concretePath)
		return stateValueLoadedMsg{seq: seq, path: concretePath, value: val, err: err}
	}
}

func scheduleContextDebounceCmd(seq uint64) tea.Cmd {
	return tea.Tick(contextDebounceDelay, func(time.Time) tea.Msg {
		return contextDebounceMsg{seq: seq}
	})
}

func scheduleClipboardClearCmd(seq uint64) tea.Cmd {
	return tea.Tick(2500*time.Millisecond, func(time.Time) tea.Msg {
		return clipboardClearMsg{seq: seq}
	})
}
