package datastore

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/openconfig/gnmi/proto/gnmi"

	"srl-hud/internal/model"
)

// QueryLeafRefTargets resolves live candidate values for any normalized YANG leafref target path.
// It delegates to QueryLeafRefTargetsScoped with no scope bindings.
func (p *GNMIProvider) QueryLeafRefTargets(ctx context.Context, targetPath string) ([]model.LeafRefCandidate, error) {
	return p.QueryLeafRefTargetsScoped(ctx, targetPath, nil)
}

// QueryLeafRefTargetsScoped resolves live candidate values for any normalized YANG leafref
// target path, binding concrete ancestor list keys from scopeKeys (e.g. {"network-instance": "vrf-cust"})
// instead of wildcards where applicable. It dispatches to rich helpers for interfaces, routing
// policies, and prefix-sets, and uses a generic parent-list gNMI Get for all other YANG paths.
func (p *GNMIProvider) QueryLeafRefTargetsScoped(ctx context.Context, targetPath string, scopeKeys map[string]string) ([]model.LeafRefCandidate, error) {
	norm := model.NormalizePath(targetPath)
	if norm == "/" || norm == "" {
		return []model.LeafRefCandidate{}, nil
	}

	cacheKey := leafRefCacheKey(norm, scopeKeys)
	if cached, ok := p.cache.get(cacheKey); ok {
		return cloneCandidates(cached.([]model.LeafRefCandidate)), nil
	}

	var (
		candidates []model.LeafRefCandidate
		err        error
	)

	switch norm {
	case "/interface/subinterface/name":
		candidates, err = p.leafRefSubinterfaces(ctx, scopeKeys, false)
	case "/interface/subinterface/index":
		candidates, err = p.leafRefSubinterfaces(ctx, scopeKeys, true)
	case "/interface/name":
		candidates, err = p.leafRefInterfaces(ctx, scopeKeys)
	case "/routing-policy/policy/name":
		candidates, err = p.leafRefRoutingPolicies(ctx)
	case "/routing-policy/prefix-set/name":
		candidates, err = p.leafRefPrefixSets(ctx)
	default:
		candidates, err = p.leafRefGeneric(ctx, norm, scopeKeys)
	}
	if err != nil {
		return nil, err
	}

	p.cache.set(cacheKey, cloneCandidates(candidates))
	return candidates, nil
}

func leafRefCacheKey(norm string, scopeKeys map[string]string) string {
	if len(scopeKeys) == 0 {
		return "leafref:" + norm
	}
	keys := make([]string, 0, len(scopeKeys))
	for k, v := range scopeKeys {
		if strings.TrimSpace(k) != "" && strings.TrimSpace(v) != "" {
			keys = append(keys, k)
		}
	}
	if len(keys) == 0 {
		return "leafref:" + norm
	}
	sort.Strings(keys)
	var b strings.Builder
	b.WriteString("leafref:")
	b.WriteString(norm)
	for _, k := range keys {
		b.WriteByte('|')
		b.WriteString(k)
		b.WriteByte('=')
		b.WriteString(strings.TrimSpace(scopeKeys[k]))
	}
	return b.String()
}

func (p *GNMIProvider) leafRefSubinterfaces(ctx context.Context, scopeKeys map[string]string, indexOnly bool) ([]model.LeafRefCandidate, error) {
	ifaces, err := p.ListInterfaces(ctx)
	if err != nil {
		return nil, err
	}

	wantIface := strings.TrimSpace(scopeKeys["interface"])
	dsMode := strings.TrimSpace(scopeKeys[model.ScopeKeyDatastore])

	var out []model.LeafRefCandidate
	for _, iface := range ifaces {
		if wantIface != "" && iface.Name != wantIface {
			continue
		}
		for _, sub := range iface.Subinterfaces {
			if indexOnly && dsMode == model.DatastoreRunning && !sub.Configured {
				continue
			}
			var ips []string
			ips = append(ips, sub.IPv4Addrs...)
			ips = append(ips, sub.IPv6Addrs...)

			summaryParts := make([]string, 0, 2)
			if len(ips) > 0 {
				summaryParts = append(summaryParts, strings.Join(ips, ", "))
			}
			desc := sub.Description
			if desc == "" {
				desc = iface.Description
			}
			if desc != "" {
				summaryParts = append(summaryParts, desc)
			}

			tag := "free"
			highlighted := true
			if sub.NetworkInstance != "" {
				tag = "bound: " + sub.NetworkInstance
				highlighted = false
			}

			var detailParts []string
			if sub.OperState != "" {
				detailParts = append(detailParts, "oper="+sub.OperState)
			}
			if sub.AdminState != "" {
				detailParts = append(detailParts, "admin="+sub.AdminState)
			}
			if sub.MTU > 0 {
				detailParts = append(detailParts, fmt.Sprintf("mtu=%d", sub.MTU))
			}
			if len(ips) > 0 {
				detailParts = append(detailParts, "ips="+strings.Join(ips, ","))
			}

			var preview []string
			if sub.Description != "" {
				preview = append(preview, "description "+formatPreviewScalar(sub.Description))
			}
			if sub.Type != "" {
				preview = append(preview, "type "+sub.Type)
			}
			if sub.AdminState != "" {
				preview = append(preview, "admin-state "+sub.AdminState)
			}
			if sub.OperState != "" {
				preview = append(preview, "oper-state "+sub.OperState)
			}
			if sub.MTU > 0 {
				preview = append(preview, fmt.Sprintf("ip-mtu %d", sub.MTU))
			}
			if len(sub.IPv4Addrs) > 0 {
				preview = append(preview, "ipv4")
				for _, addr := range sub.IPv4Addrs {
					preview = append(preview, "  address "+addr)
				}
			}
			if len(sub.IPv6Addrs) > 0 {
				preview = append(preview, "ipv6")
				for _, addr := range sub.IPv6Addrs {
					preview = append(preview, "  address "+addr)
				}
			}
			if sub.NetworkInstance != "" {
				preview = append(preview, "network-instance "+sub.NetworkInstance)
			}

			candVal := sub.Name
			if indexOnly {
				candVal = strconv.FormatUint(uint64(sub.Index), 10)
			}
			out = append(out, model.LeafRefCandidate{
				Value:        candVal,
				Summary:      strings.Join(summaryParts, " — "),
				Detail:       strings.Join(detailParts, " "),
				Tag:          tag,
				Highlighted:  highlighted,
				ConcretePath: fmt.Sprintf("/interface[name=%s]/subinterface[index=%d]", sub.InterfaceName, sub.Index),
				PreviewLines: capPreviewLines(preview),
			})
		}
	}
	return out, nil
}

func (p *GNMIProvider) leafRefInterfaces(ctx context.Context, scopeKeys map[string]string) ([]model.LeafRefCandidate, error) {
	ifaces, err := p.ListInterfaces(ctx)
	if err != nil {
		return nil, err
	}

	dsMode := strings.TrimSpace(scopeKeys[model.ScopeKeyDatastore])

	// In candidate mode, sort already-configured interfaces ahead of unconfigured hardware ports.
	if dsMode == model.DatastoreCandidate {
		sorted := make([]model.InterfaceInfo, len(ifaces))
		copy(sorted, ifaces)
		sort.SliceStable(sorted, func(i, j int) bool {
			if sorted[i].Configured != sorted[j].Configured {
				return sorted[i].Configured
			}
			return naturalLess(sorted[i].Name, sorted[j].Name)
		})
		ifaces = sorted
	}

	out := make([]model.LeafRefCandidate, 0, len(ifaces))
	for _, iface := range ifaces {
		// In running config mode, ONLY already-configured interfaces exist and can be entered!
		if dsMode == model.DatastoreRunning && !iface.Configured {
			continue
		}
		summary := iface.Description
		if summary == "" && iface.Speed != "" {
			summary = iface.Speed
		}
		var details []string
		if iface.AdminState != "" {
			details = append(details, "admin="+iface.AdminState)
		}
		if iface.Speed != "" {
			details = append(details, "speed="+iface.Speed)
		}
		if iface.MTU > 0 {
			details = append(details, fmt.Sprintf("mtu=%d", iface.MTU))
		}
		details = append(details, fmt.Sprintf("subifs=%d", len(iface.Subinterfaces)))

		tag := iface.OperState
		if !iface.Configured && dsMode == model.DatastoreCandidate {
			tag = "unconfigured"
		} else if tag == "" {
			tag = iface.AdminState
		}

		var preview []string
		if iface.Description != "" {
			preview = append(preview, "description "+formatPreviewScalar(iface.Description))
		}
		if iface.AdminState != "" {
			preview = append(preview, "admin-state "+iface.AdminState)
		}
		if iface.OperState != "" {
			preview = append(preview, "oper-state "+iface.OperState)
		}
		if iface.Speed != "" {
			preview = append(preview, "port-speed "+iface.Speed)
		}
		if iface.MTU > 0 {
			preview = append(preview, fmt.Sprintf("mtu %d", iface.MTU))
		}
		for _, sub := range iface.Subinterfaces {
			line := fmt.Sprintf("subinterface %d", sub.Index)
			if sub.NetworkInstance != "" {
				line += " (" + sub.NetworkInstance + ")"
			}
			preview = append(preview, line)
		}

		out = append(out, model.LeafRefCandidate{
			Value:        iface.Name,
			Summary:      summary,
			Detail:       strings.Join(details, " "),
			Tag:          tag,
			Highlighted:  strings.EqualFold(iface.OperState, "up"),
			ConcretePath: fmt.Sprintf("/interface[name=%s]", iface.Name),
			PreviewLines: capPreviewLines(preview),
		})
	}
	return out, nil
}

func (p *GNMIProvider) leafRefRoutingPolicies(ctx context.Context) ([]model.LeafRefCandidate, error) {
	policies, err := p.ListRoutingPolicies(ctx)
	if err != nil {
		return nil, err
	}

	out := make([]model.LeafRefCandidate, 0, len(policies))
	for _, pol := range policies {
		stmtWord := "statements"
		if len(pol.Statements) == 1 {
			stmtWord = "statement"
		}
		summary := fmt.Sprintf("%d %s", len(pol.Statements), stmtWord)
		var previews []string
		var previewLines []string
		if pol.DefaultAction != "" {
			previewLines = append(previewLines, "default-action", "  policy-result "+pol.DefaultAction)
		}
		for _, st := range pol.Statements {
			act := st.Action.PolicyResult
			if act == "" {
				act = "next"
			}
			var matchDesc string
			switch {
			case st.Match.PrefixSet != "":
				matchDesc = "prefix-set " + st.Match.PrefixSet
			case len(st.Match.Family) > 0:
				matchDesc = "family " + strings.Join(st.Match.Family, ",")
			case st.Match.Protocol != "":
				matchDesc = "protocol " + st.Match.Protocol
			default:
				matchDesc = "any"
			}
			previews = append(previews, fmt.Sprintf("%s: %s -> %s", st.Name, matchDesc, act))

			previewLines = append(previewLines, "statement "+st.Name)
			var matchLines []string
			if st.Match.Protocol != "" {
				matchLines = append(matchLines, "    protocol "+st.Match.Protocol)
			}
			if st.Match.PrefixSet != "" {
				matchLines = append(matchLines, "    prefix-set "+st.Match.PrefixSet)
			}
			if len(st.Match.Family) > 0 {
				matchLines = append(matchLines, "    family [ "+strings.Join(st.Match.Family, " ")+" ]")
			}
			if st.Match.CommunitySet != "" {
				matchLines = append(matchLines, "    community-set "+st.Match.CommunitySet)
			}
			if st.Match.BGPASPathSet != "" {
				matchLines = append(matchLines, "    as-path-set "+st.Match.BGPASPathSet)
			}
			if st.Match.BGPASPathLength != "" {
				matchLines = append(matchLines, "    as-path-length "+st.Match.BGPASPathLength)
			}
			if len(st.Match.Extra) > 0 {
				extraKeys := make([]string, 0, len(st.Match.Extra))
				for k := range st.Match.Extra {
					extraKeys = append(extraKeys, k)
				}
				sort.Strings(extraKeys)
				for _, k := range extraKeys {
					matchLines = append(matchLines, fmt.Sprintf("    %s %s", k, st.Match.Extra[k]))
				}
			}
			if len(matchLines) > 0 {
				previewLines = append(previewLines, "  match")
				previewLines = append(previewLines, matchLines...)
			}
			var actLines []string
			if st.Action.PolicyResult != "" {
				actLines = append(actLines, "    policy-result "+st.Action.PolicyResult)
			}
			for _, mod := range st.Action.Modifications {
				actLines = append(actLines, "    "+mod)
			}
			if len(actLines) > 0 {
				previewLines = append(previewLines, "  action")
				previewLines = append(previewLines, actLines...)
			}
		}

		tag := ""
		if pol.DefaultAction != "" {
			tag = "default: " + pol.DefaultAction
		}

		out = append(out, model.LeafRefCandidate{
			Value:        pol.Name,
			Summary:      summary,
			Detail:       strings.Join(previews, "; "),
			Tag:          tag,
			ConcretePath: fmt.Sprintf("/routing-policy/policy[name=%s]", pol.Name),
			PreviewLines: capPreviewLines(previewLines),
		})
	}
	return out, nil
}

func (p *GNMIProvider) leafRefPrefixSets(ctx context.Context) ([]model.LeafRefCandidate, error) {
	path := &gnmi.Path{
		Elem: []*gnmi.PathElem{
			{Name: "routing-policy"},
			{Name: "prefix-set"},
		},
	}
	resp, err := p.gnmiGet(ctx, []*gnmi.Path{path}, gnmi.GetRequest_CONFIG)
	if err != nil {
		if isAuthError(err) {
			return nil, err
		}
		resp, err = p.gnmiGet(ctx, []*gnmi.Path{path}, gnmi.GetRequest_ALL)
		if err != nil {
			return nil, err
		}
	}

	sets := parsePrefixSetsResponse(resp)
	out := make([]model.LeafRefCandidate, 0, len(sets))
	for _, ps := range sets {
		var formatted []string
		var preview []string
		for _, pr := range ps.Prefixes {
			if pr.MaskLengthRange != "" {
				formatted = append(formatted, fmt.Sprintf("%s (%s)", pr.IPPrefix, pr.MaskLengthRange))
				preview = append(preview, fmt.Sprintf("prefix %s", pr.IPPrefix), fmt.Sprintf("  mask-length-range %s", pr.MaskLengthRange))
			} else {
				formatted = append(formatted, pr.IPPrefix)
				preview = append(preview, fmt.Sprintf("prefix %s", pr.IPPrefix))
			}
		}
		summary := strings.Join(formatted, ", ")
		if len(formatted) > 3 {
			summary = strings.Join(formatted[:3], ", ") + fmt.Sprintf(" (+%d more)", len(formatted)-3)
		}
		unit := "prefixes"
		if len(ps.Prefixes) == 1 {
			unit = "prefix"
		}
		out = append(out, model.LeafRefCandidate{
			Value:        ps.Name,
			Summary:      summary,
			Detail:       strings.Join(formatted, ", "),
			Tag:          fmt.Sprintf("%d %s", len(ps.Prefixes), unit),
			ConcretePath: fmt.Sprintf("/routing-policy/prefix-set[name=%s]", ps.Name),
			PreviewLines: capPreviewLines(preview),
		})
	}
	return out, nil
}

func (p *GNMIProvider) leafRefGeneric(ctx context.Context, normTargetPath string, scopeKeys map[string]string) ([]model.LeafRefCandidate, error) {
	parts := strings.Split(strings.Trim(normTargetPath, "/"), "/")
	if len(parts) < 2 {
		return []model.LeafRefCandidate{}, nil
	}

	keyLeaf := parts[len(parts)-1]
	listName := parts[len(parts)-2]
	parentParts := parts[:len(parts)-1]
	parentPathStr := "/" + strings.Join(parentParts, "/")
	gnmiParentPath := buildScopedParentPathWithSchema(parentPathStr, scopeKeys, p.cfg.Schema)
	boundScope := extractBoundAncestors(gnmiParentPath)

	dsMode := strings.TrimSpace(scopeKeys[model.ScopeKeyDatastore])
	usedAll := false
	reqType := gnmi.GetRequest_CONFIG
	if dsMode == model.DatastoreState {
		reqType = gnmi.GetRequest_ALL
		usedAll = true
	}

	resp, err := p.gnmiGet(ctx, []*gnmi.Path{gnmiParentPath}, reqType)
	if err != nil {
		if isAuthError(err) {
			return nil, err
		}
		// In running mode, NEVER fall back to GetRequest_ALL — state-only objects do not exist
		// in running config and cannot be entered there.
		if dsMode == model.DatastoreRunning {
			if isNotFoundLike(err) {
				return []model.LeafRefCandidate{}, nil
			}
			return nil, err
		}
		if !usedAll {
			usedAll = true
			resp, err = p.gnmiGet(ctx, []*gnmi.Path{gnmiParentPath}, gnmi.GetRequest_ALL)
		}
		if err != nil {
			// Return empty slice on NotFound instead of hard error (and never widen a
			// scoped query to wildcard "*" since cross-VRF references are invalid in SR Linux).
			if isNotFoundLike(err) {
				return []model.LeafRefCandidate{}, nil
			}
			return nil, err
		}
	}

	seen := make(map[string]int)
	var out []model.LeafRefCandidate

	addItem := func(item map[string]any, parentContext string, ancestors map[string]string) {
		val := stripYANGIdentityPrefix(jsonString(item, keyLeaf))
		if val == "" {
			return
		}
		// Enforce scope isolation: if an ancestor key was explicitly bound in scopeKeys,
		// reject any item belonging to a different ancestor instance.
		if !matchesBoundScope(ancestors, boundScope) {
			return
		}

		mergedAncestors := mergeStringMaps(boundScope, ancestors)
		if parentContext == "" {
			parentContext = tagFromAncestors(parentParts[:len(parentParts)-1], mergedAncestors)
		}

		summary := jsonString(item, "description")
		if summary == "" {
			if t := jsonString(item, "type"); t != "" {
				summary = "type=" + t
			} else if peerAS := jsonString(item, "peer-as"); peerAS != "" {
				summary = "peer-as " + peerAS
			}
		}

		var detailParts []string
		if peerAS := jsonString(item, "peer-as"); peerAS != "" {
			detailParts = append(detailParts, "peer-as="+peerAS)
		}
		if t := jsonString(item, "type"); t != "" {
			detailParts = append(detailParts, "type="+t)
		}
		if admin := jsonString(item, "admin-state"); admin != "" {
			detailParts = append(detailParts, "admin="+admin)
		}
		if oper := jsonString(item, "oper-state"); oper != "" {
			detailParts = append(detailParts, "oper="+oper)
		}

		tag := parentContext
		if tag == "" {
			if oper := jsonString(item, "oper-state"); oper != "" {
				tag = oper
			} else if admin := jsonString(item, "admin-state"); admin != "" {
				tag = admin
			}
		}

		concretePath := buildConcreteItemPath(parentParts, mergedAncestors, listName, keyLeaf, val, item)
		previewLines := formatObjectPreview(item, keyLeaf)
		if len(previewLines) == 0 {
			previewLines = []string{fmt.Sprintf("%s %s", keyLeaf, formatPreviewScalar(val))}
		}

		cand := model.LeafRefCandidate{
			Value:        val,
			Summary:      summary,
			Detail:       strings.Join(detailParts, " "),
			Tag:          tag,
			ConcretePath: concretePath,
			PreviewLines: previewLines,
		}
		dedupKey := concretePath
		if dedupKey == "" {
			dedupKey = val
		}
		if idx, exists := seen[dedupKey]; exists {
			if out[idx].Summary == "" && cand.Summary != "" {
				out[idx].Summary = cand.Summary
			}
			if out[idx].Detail == "" && cand.Detail != "" {
				out[idx].Detail = cand.Detail
			}
			if len(out[idx].PreviewLines) == 0 && len(cand.PreviewLines) > 0 {
				out[idx].PreviewLines = cand.PreviewLines
			}
			return
		}
		seen[dedupKey] = len(out)
		out = append(out, cand)
	}

	collectResp := func(r *gnmi.GetResponse) {
		if r == nil {
			return
		}
		for _, notif := range r.GetNotification() {
			prefixElems := notif.GetPrefix().GetElem()
			for _, upd := range notif.GetUpdate() {
				fullElems := combineElems(prefixElems, upd.GetPath().GetElem())
				parentTag := ancestorTag(fullElems, listName)
				pathAncestors := ancestorKeysFromElems(fullElems, listName)

				raw := decodeTypedValueJSON(upd.GetVal())
				if raw == nil {
					continue
				}

				taggedItems := extractListObjectsWithContext(raw, listName, keyLeaf, parentTag, pathAncestors)
				if len(taggedItems) == 0 {
					// Update might directly represent one list element keyed in the gNMI path.
					if m, ok := raw.(map[string]any); ok {
						if keyVal := pathKeyForElem(fullElems, listName, keyLeaf); keyVal != "" && jsonString(m, keyLeaf) == "" {
							m = copyMap(m)
							m[keyLeaf] = keyVal
						}
						if jsonString(m, keyLeaf) != "" {
							taggedItems = []taggedMap{{item: m, tag: parentTag, ancestors: pathAncestors}}
						}
					}
				}
				for _, ti := range taggedItems {
					addItem(ti.item, ti.tag, ti.ancestors)
				}
			}
		}
	}

	collectResp(resp)
	// If CONFIG returned 0 candidates in candidate/default mode (e.g. leafref targets a
	// state-only composite leaf such as /tunnel-interface/vxlan-interface/name), fall back
	// to GetRequest_ALL once. Never fall back in running mode so state-only objects don't leak.
	if len(out) == 0 && !usedAll && dsMode != model.DatastoreRunning {
		if allResp, allErr := p.gnmiGet(ctx, []*gnmi.Path{gnmiParentPath}, gnmi.GetRequest_ALL); allErr == nil {
			collectResp(allResp)
		}
	}

	sort.Slice(out, func(i, j int) bool {
		if out[i].Value != out[j].Value {
			return naturalLess(out[i].Value, out[j].Value)
		}
		return naturalLess(out[i].ConcretePath, out[j].ConcretePath)
	})
	return out, nil
}

// stripYANGIdentityPrefix strips a YANG module prefix from identityref scalar values
// (e.g. "srl_nokia-common:ipv4-unicast" -> "ipv4-unicast") while preserving IPv6 addresses,
// MAC addresses, and BGP communities (e.g. "2001:db8::1", "65000:100").
func stripYANGIdentityPrefix(val string) string {
	idx := strings.IndexByte(val, ':')
	if idx <= 0 || idx == len(val)-1 {
		return val
	}
	// Multiple colons -> IPv6 / MAC address, never a YANG identityref prefix.
	if strings.IndexByte(val[idx+1:], ':') >= 0 {
		return val
	}
	prefix := val[:idx]
	// YANG module names always start with a letter (not a digit like "65000:100")
	// and contain only letters, digits, '_', or '-'.
	first := prefix[0]
	if !((first >= 'a' && first <= 'z') || (first >= 'A' && first <= 'Z')) {
		return val
	}
	for i := 1; i < len(prefix); i++ {
		c := prefix[i]
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '-') {
			return val
		}
	}
	return val[idx+1:]
}


func cloneCandidates(in []model.LeafRefCandidate) []model.LeafRefCandidate {
	out := make([]model.LeafRefCandidate, len(in))
	for i, c := range in {
		out[i] = c
		if len(c.PreviewLines) > 0 {
			out[i].PreviewLines = append([]string(nil), c.PreviewLines...)
		}
	}
	return out
}
