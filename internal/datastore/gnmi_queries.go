package datastore

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/openconfig/gnmi/proto/gnmi"

	"srl-hud/internal/model"
)

// ListInterfaces fetches all interfaces (and their subinterfaces) joined with
// /network-instance interface bindings so every subinterface knows its bound VRF/NI or "".
func (p *GNMIProvider) ListInterfaces(ctx context.Context) ([]model.InterfaceInfo, error) {
	const cacheKey = "interfaces"
	if cached, ok := p.cache.get(cacheKey); ok {
		return cloneInterfaces(cached.([]model.InterfaceInfo)), nil
	}

	ifPath := &gnmi.Path{Elem: []*gnmi.PathElem{{Name: "interface"}}}
	niIfPath := &gnmi.Path{
		Elem: []*gnmi.PathElem{
			{Name: "network-instance", Key: map[string]string{"name": "*"}},
			{Name: "interface"},
		},
	}

	// Fetch interfaces (ALL includes both config and state on SR Linux).
	ifResp, err := p.gnmiGet(ctx, []*gnmi.Path{ifPath}, gnmi.GetRequest_ALL)
	if err != nil {
		// Fall back to STATE if ALL is unsupported by a peer/server.
		if isAuthError(err) {
			return nil, err
		}
		ifResp, err = p.gnmiGet(ctx, []*gnmi.Path{ifPath}, gnmi.GetRequest_STATE)
		if err != nil {
			return nil, err
		}
	}

	// Fetch network-instance interface bindings. Prefer targeted wildcard path first
	// so large route tables under /network-instance state are never serialized.
	bindings := make(map[string]string)
	if niResp, niErr := p.gnmiGet(ctx, []*gnmi.Path{niIfPath}, gnmi.GetRequest_CONFIG); niErr == nil {
		extractNIBindings(niResp, bindings)
	}
	if len(bindings) == 0 {
		// Fallback: query /network-instance CONFIG (config excludes large FIB/RIB state).
		niRootPath := &gnmi.Path{Elem: []*gnmi.PathElem{{Name: "network-instance"}}}
		if niResp, niErr := p.gnmiGet(ctx, []*gnmi.Path{niRootPath}, gnmi.GetRequest_CONFIG); niErr == nil {
			extractNIBindings(niResp, bindings)
		}
	}

	ifaces := parseInterfacesResponse(ifResp, bindings)

	// Query CONFIG-only /interface to distinguish actually configured interfaces & subinterfaces
	// from unconfigured hardware ports present only in operational state (e.g. ethernet-1/13).
	cfgResp, cfgErr := p.gnmiGet(ctx, []*gnmi.Path{ifPath}, gnmi.GetRequest_CONFIG)
	if cfgErr == nil && cfgResp != nil {
		cfgIfaces := parseInterfacesResponse(cfgResp, nil)
		cfgIfSet := make(map[string]bool, len(cfgIfaces))
		cfgSubSet := make(map[string]bool)
		for _, ci := range cfgIfaces {
			cfgIfSet[ci.Name] = true
			for _, cs := range ci.Subinterfaces {
				cfgSubSet[cs.Name] = true
			}
		}
		for i := range ifaces {
			ifaces[i].Configured = cfgIfSet[ifaces[i].Name]
			for j := range ifaces[i].Subinterfaces {
				ifaces[i].Subinterfaces[j].Configured = cfgSubSet[ifaces[i].Subinterfaces[j].Name]
			}
		}
	} else if isNotFoundLike(cfgErr) {
		// No interfaces configured at all -> Configured stays false on all state ports.
	} else {
		// Server/mock didn't support GetRequest_CONFIG -> assume returned interfaces are configured.
		for i := range ifaces {
			ifaces[i].Configured = true
			for j := range ifaces[i].Subinterfaces {
				ifaces[i].Subinterfaces[j].Configured = true
			}
		}
	}

	p.cache.set(cacheKey, cloneInterfaces(ifaces))
	return ifaces, nil
}

// ListRoutingPolicies fetches all configured /routing-policy/policy entries.
func (p *GNMIProvider) ListRoutingPolicies(ctx context.Context) ([]model.RoutingPolicyInfo, error) {
	const cacheKey = "routing-policies"
	if cached, ok := p.cache.get(cacheKey); ok {
		return cloneRoutingPolicies(cached.([]model.RoutingPolicyInfo)), nil
	}

	path := &gnmi.Path{
		Elem: []*gnmi.PathElem{
			{Name: "routing-policy"},
			{Name: "policy"},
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

	policies := parseRoutingPoliciesResponse(resp)
	p.cache.set(cacheKey, cloneRoutingPolicies(policies))
	return policies, nil
}

// GetRoutingPolicy fetches a single routing policy by name.
func (p *GNMIProvider) GetRoutingPolicy(ctx context.Context, name string) (*model.RoutingPolicyInfo, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, fmt.Errorf("empty routing policy name")
	}

	// Fast path: check cached full list first.
	if cached, ok := p.cache.get("routing-policies"); ok {
		for _, pol := range cached.([]model.RoutingPolicyInfo) {
			if pol.Name == name {
				cp := cloneRoutingPolicy(pol)
				return &cp, nil
			}
		}
	}

	cacheKey := "routing-policy:" + name
	if cached, ok := p.cache.get(cacheKey); ok {
		cp := cloneRoutingPolicy(cached.(model.RoutingPolicyInfo))
		return &cp, nil
	}

	path := &gnmi.Path{
		Elem: []*gnmi.PathElem{
			{Name: "routing-policy"},
			{Name: "policy", Key: map[string]string{"name": name}},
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

	policies := parseRoutingPoliciesResponse(resp)
	for _, pol := range policies {
		if pol.Name == name || len(policies) == 1 {
			if pol.Name == "" {
				pol.Name = name
			}
			p.cache.set(cacheKey, cloneRoutingPolicy(pol))
			cp := cloneRoutingPolicy(pol)
			return &cp, nil
		}
	}
	return nil, fmt.Errorf("routing policy %q not found", name)
}

// GetPrefixSet fetches a single /routing-policy/prefix-set entry by name.
func (p *GNMIProvider) GetPrefixSet(ctx context.Context, name string) (*model.PrefixSetInfo, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, fmt.Errorf("empty prefix-set name")
	}

	cacheKey := "prefix-set:" + name
	if cached, ok := p.cache.get(cacheKey); ok {
		cp := clonePrefixSet(cached.(model.PrefixSetInfo))
		return &cp, nil
	}

	path := &gnmi.Path{
		Elem: []*gnmi.PathElem{
			{Name: "routing-policy"},
			{Name: "prefix-set", Key: map[string]string{"name": name}},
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
	for _, ps := range sets {
		if ps.Name == name || len(sets) == 1 {
			if ps.Name == "" {
				ps.Name = name
			}
			p.cache.set(cacheKey, clonePrefixSet(ps))
			cp := clonePrefixSet(ps)
			return &cp, nil
		}
	}
	return nil, fmt.Errorf("prefix-set %q not found", name)
}


// GetObjectPreview fetches a concrete SR Linux object via gNMI (trying CONFIG then ALL)
// and formats it as deterministic SR Linux-style indented config lines.
func (p *GNMIProvider) GetObjectPreview(ctx context.Context, concretePath string) ([]string, error) {
	concretePath = strings.TrimSpace(concretePath)
	if concretePath == "" {
		return nil, fmt.Errorf("empty concrete path")
	}

	cacheKey := "preview:" + concretePath
	if cached, ok := p.cache.get(cacheKey); ok {
		return append([]string(nil), cached.([]string)...), nil
	}

	gnmiPath, err := parseGNMIPath(concretePath)
	if err != nil {
		return nil, err
	}

	dataTypes := []gnmi.GetRequest_DataType{
		gnmi.GetRequest_CONFIG,
		gnmi.GetRequest_ALL,
	}

	var lastErr error
	for _, dt := range dataTypes {
		resp, getErr := p.gnmiGet(ctx, []*gnmi.Path{gnmiPath}, dt)
		if getErr != nil {
			if isAuthError(getErr) {
				return nil, getErr
			}
			lastErr = getErr
			continue
		}
		if lines, ok := renderPreviewFromResponse(resp, gnmiPath); ok {
			p.cache.set(cacheKey, append([]string(nil), lines...))
			return lines, nil
		}
	}

	if lastErr != nil {
		return nil, lastErr
	}
	return nil, fmt.Errorf("no object returned for path %q", concretePath)
}

func renderPreviewFromResponse(resp *gnmi.GetResponse, reqPath *gnmi.Path) ([]string, bool) {
	if resp == nil || reqPath == nil || len(reqPath.GetElem()) == 0 {
		return nil, false
	}
	lastElem := reqPath.GetElem()[len(reqPath.GetElem())-1]
	targetName := stripModulePrefix(lastElem.GetName())
	reqKeys := lastElem.GetKey()

	skipKeys := make([]string, 0, len(reqKeys))
	primaryKey := ""
	if pk, ok := model.DefaultListPrimaryKey(targetName); ok {
		primaryKey = pk
	}
	for k := range reqKeys {
		skipKeys = append(skipKeys, k)
		if primaryKey == "" {
			primaryKey = k
		}
	}

	for _, notif := range resp.GetNotification() {
		for _, upd := range notif.GetUpdate() {
			raw := decodeTypedValueJSON(upd.GetVal())
			if raw == nil {
				continue
			}

			// 1. Direct target object or single-key wrapper matching targetName
			//    (avoids recursively descending into child lists like network-instance/interface
			//    when SR Linux omits the parent key leaf from the JSON body).
			if obj, ok := unwrapTargetObject(raw, targetName, reqKeys); ok {
				if lines := formatObjectPreview(obj, skipKeys...); len(lines) > 0 {
					return lines, true
				}
				if lines := formatObjectPreview(obj); len(lines) > 0 {
					return lines, true
				}
			}

			// 2. Fallback: deeply wrapped ancestor list envelope (e.g. parent container wrapping targetName).
			if len(reqKeys) > 0 {
				if objs := extractListObjects(raw, targetName, primaryKey); len(objs) > 0 {
					chosen := objs[0]
					for _, obj := range objs {
						if objectMatchesKeys(obj, reqKeys) {
							chosen = obj
							break
						}
					}
					if lines := formatObjectPreview(chosen, skipKeys...); len(lines) > 0 {
						return lines, true
					}
					if lines := formatObjectPreview(chosen); len(lines) > 0 {
						return lines, true
					}
				}
			}

			// 3. Top-level scalar leaf-list fallback.
			if sl, ok := raw.([]any); ok && len(sl) > 0 {
				if scalars, ok := formatScalarSlice(sl); ok {
					return []string{fmt.Sprintf("%s [ %s ]", targetName, strings.Join(scalars, " "))}, true
				}
				continue
			}

			// 4. Scalar leaf value fallback.
			if s := formatPreviewValue(raw); s != "" {
				return []string{fmt.Sprintf("%s %s", targetName, s)}, true
			}
		}
	}
	return nil, false
}


// GetStateValue converts a concrete path (gNMI bracket syntax, slash-delimited CLI path,
// or space-delimited CLI path) into a gNMI GetRequest and returns a concise human-readable value.
// It tries STATE first, then falls back to CONFIG and ALL.
func (p *GNMIProvider) GetStateValue(ctx context.Context, concretePath string) (string, error) {
	return p.getValueWithOrder(ctx, concretePath, "state", []gnmi.GetRequest_DataType{
		gnmi.GetRequest_STATE,
		gnmi.GetRequest_CONFIG,
		gnmi.GetRequest_ALL,
	})
}

// GetDatastoreValue queries concretePath using the gNMI DataType preference matching the active
// SR Linux CLI datastore mode ("state", "running", or "candidate").
func (p *GNMIProvider) GetDatastoreValue(ctx context.Context, concretePath string, datastoreMode string) (string, error) {
	switch datastoreMode {
	case model.DatastoreState:
		return p.getValueWithOrder(ctx, concretePath, "ds:state", []gnmi.GetRequest_DataType{
			gnmi.GetRequest_STATE,
			gnmi.GetRequest_ALL,
		})
	case model.DatastoreRunning, model.DatastoreCandidate:
		return p.getValueWithOrder(ctx, concretePath, "ds:"+datastoreMode, []gnmi.GetRequest_DataType{
			gnmi.GetRequest_CONFIG,
			gnmi.GetRequest_STATE,
			gnmi.GetRequest_ALL,
		})
	default:
		return p.GetStateValue(ctx, concretePath)
	}
}

func (p *GNMIProvider) getValueWithOrder(ctx context.Context, concretePath, cachePrefix string, dataTypes []gnmi.GetRequest_DataType) (string, error) {
	concretePath = strings.TrimSpace(concretePath)
	if concretePath == "" {
		return "", fmt.Errorf("empty concrete path")
	}

	cacheKey := cachePrefix + ":" + concretePath
	if cached, ok := p.cache.get(cacheKey); ok {
		return cached.(string), nil
	}

	gnmiPath, err := parseGNMIPath(concretePath)
	if err != nil {
		return "", err
	}

	var lastErr error
	for _, dt := range dataTypes {
		resp, getErr := p.gnmiGet(ctx, []*gnmi.Path{gnmiPath}, dt)
		if getErr != nil {
			if isAuthError(getErr) {
				return "", getErr
			}
			lastErr = getErr
			continue
		}
		if formatted, ok := formatGetResponseValue(resp); ok {
			p.cache.set(cacheKey, formatted)
			return formatted, nil
		}
	}

	if lastErr != nil {
		return "", lastErr
	}
	return "", fmt.Errorf("no value returned for path %q", concretePath)
}

// -----------------------------------------------------------------------------
// JSON_IETF response parsers
// -----------------------------------------------------------------------------

func extractNIBindings(resp *gnmi.GetResponse, bindings map[string]string) {
	if resp == nil {
		return
	}
	for _, notif := range resp.GetNotification() {
		prefixElems := notif.GetPrefix().GetElem()
		for _, upd := range notif.GetUpdate() {
			fullElems := combineElems(prefixElems, upd.GetPath().GetElem())
			niFromPath := pathKeyForElem(fullElems, "network-instance", "name")
			raw := decodeTypedValueJSON(upd.GetVal())
			if raw == nil {
				continue
			}

			// Case A: Response is from /network-instance[name=<ni>]/interface (array or object of bound interfaces).
			if niFromPath != "" {
				ifList := extractListObjects(raw, "interface", "name")
				for _, item := range ifList {
					if name := jsonString(item, "name"); name != "" {
						bindings[name] = niFromPath
					}
				}
				// Also check if update path itself had interface[name=<ifname>].
				if ifFromPath := pathKeyForElem(fullElems, "interface", "name"); ifFromPath != "" {
					bindings[ifFromPath] = niFromPath
				}
				continue
			}

			// Case B: Response is full /network-instance list.
			nis := extractListObjects(raw, "network-instance", "name")
			for _, ni := range nis {
				niName := jsonString(ni, "name")
				if niName == "" {
					continue
				}
				for _, ifObj := range jsonSliceOfMaps(ni, "interface") {
					if ifName := jsonString(ifObj, "name"); ifName != "" {
						bindings[ifName] = niName
					}
				}
			}
		}
	}
}

func parseInterfacesResponse(resp *gnmi.GetResponse, bindings map[string]string) []model.InterfaceInfo {
	if resp == nil {
		return []model.InterfaceInfo{}
	}
	byName := make(map[string]*model.InterfaceInfo)

	for _, notif := range resp.GetNotification() {
		prefixElems := notif.GetPrefix().GetElem()
		for _, upd := range notif.GetUpdate() {
			fullElems := combineElems(prefixElems, upd.GetPath().GetElem())
			raw := decodeTypedValueJSON(upd.GetVal())
			if raw == nil {
				continue
			}

			ifObjs := extractListObjects(raw, "interface", "name")
			if len(ifObjs) == 0 {
				if m, ok := raw.(map[string]any); ok {
					if pathName := pathKeyForElem(fullElems, "interface", "name"); pathName != "" && jsonString(m, "name") == "" {
						m = copyMap(m)
						m["name"] = pathName
					}
					if jsonString(m, "name") != "" {
						ifObjs = []map[string]any{m}
					}
				}
			}

			for _, obj := range ifObjs {
				info := parseSingleInterface(obj, bindings)
				if info.Name == "" {
					continue
				}
				if existing, ok := byName[info.Name]; ok {
					mergeInterfaceInfo(existing, info)
				} else {
					cp := info
					byName[info.Name] = &cp
				}
			}
		}
	}

	out := make([]model.InterfaceInfo, 0, len(byName))
	for _, info := range byName {
		sort.Slice(info.Subinterfaces, func(i, j int) bool {
			return info.Subinterfaces[i].Index < info.Subinterfaces[j].Index
		})
		out = append(out, *info)
	}
	sort.Slice(out, func(i, j int) bool {
		return naturalLess(out[i].Name, out[j].Name)
	})
	return out
}

func parseSingleInterface(obj map[string]any, bindings map[string]string) model.InterfaceInfo {
	info := model.InterfaceInfo{
		Name:        jsonString(obj, "name"),
		AdminState:  jsonString(obj, "admin-state"),
		OperState:   jsonString(obj, "oper-state"),
		Description: jsonString(obj, "description"),
		MTU:         jsonInt(obj, "mtu"),
	}

	if eth := jsonMap(obj, "ethernet"); eth != nil {
		info.Speed = jsonString(eth, "port-speed")
	}

	for _, subObj := range jsonSliceOfMaps(obj, "subinterface") {
		idx := uint32(jsonInt(subObj, "index"))
		subName := jsonString(subObj, "name")
		if subName == "" && info.Name != "" {
			subName = fmt.Sprintf("%s.%d", info.Name, idx)
		}

		subMTU := jsonInt(subObj, "ip-mtu")
		if subMTU == 0 {
			subMTU = jsonInt(subObj, "l2-mtu")
		}
		if subMTU == 0 {
			subMTU = jsonInt(subObj, "mtu")
		}

		sub := model.SubinterfaceInfo{
			InterfaceName:   info.Name,
			Index:           idx,
			Name:            subName,
			AdminState:      jsonString(subObj, "admin-state"),
			OperState:       jsonString(subObj, "oper-state"),
			Description:     jsonString(subObj, "description"),
			Type:            stripModulePrefix(jsonString(subObj, "type")),
			IPv4Addrs:       extractIPAddresses(jsonMap(subObj, "ipv4"), false),
			IPv6Addrs:       extractIPAddresses(jsonMap(subObj, "ipv6"), true),
			NetworkInstance: bindings[subName],
			MTU:             subMTU,
		}
		info.Subinterfaces = append(info.Subinterfaces, sub)
	}

	return info
}

func extractIPAddresses(af map[string]any, isIPv6 bool) []string {
	if af == nil {
		return nil
	}
	var addrs []string
	for _, a := range jsonSliceOfMaps(af, "address") {
		prefix := jsonString(a, "ip-prefix")
		if prefix == "" {
			continue
		}
		// Skip auto-generated IPv6 link-local addresses so HUD shows configured/global CIDRs cleanly.
		if isIPv6 {
			addrType := strings.ToLower(jsonString(a, "type"))
			origin := strings.ToLower(jsonString(a, "origin"))
			if addrType == "link-local-unicast" || origin == "link-layer" {
				continue
			}
		}
		addrs = append(addrs, prefix)
	}
	sort.Strings(addrs)
	return addrs
}

func mergeInterfaceInfo(dst *model.InterfaceInfo, src model.InterfaceInfo) {
	if dst.AdminState == "" {
		dst.AdminState = src.AdminState
	}
	if dst.OperState == "" {
		dst.OperState = src.OperState
	}
	if dst.Description == "" {
		dst.Description = src.Description
	}
	if dst.MTU == 0 {
		dst.MTU = src.MTU
	}
	if dst.Speed == "" {
		dst.Speed = src.Speed
	}
	if len(src.Subinterfaces) > 0 {
		subMap := make(map[uint32]int, len(dst.Subinterfaces))
		for i, s := range dst.Subinterfaces {
			subMap[s.Index] = i
		}
		for _, s := range src.Subinterfaces {
			if idx, ok := subMap[s.Index]; ok {
				dst.Subinterfaces[idx] = s
			} else {
				dst.Subinterfaces = append(dst.Subinterfaces, s)
			}
		}
	}
}

func parseRoutingPoliciesResponse(resp *gnmi.GetResponse) []model.RoutingPolicyInfo {
	if resp == nil {
		return []model.RoutingPolicyInfo{}
	}
	seen := make(map[string]int)
	var out []model.RoutingPolicyInfo

	for _, notif := range resp.GetNotification() {
		prefixElems := notif.GetPrefix().GetElem()
		for _, upd := range notif.GetUpdate() {
			fullElems := combineElems(prefixElems, upd.GetPath().GetElem())
			raw := decodeTypedValueJSON(upd.GetVal())
			if raw == nil {
				continue
			}

			polObjs := extractListObjects(raw, "policy", "name")
			if len(polObjs) == 0 {
				if m, ok := raw.(map[string]any); ok {
					if pathName := pathKeyForElem(fullElems, "policy", "name"); pathName != "" && jsonString(m, "name") == "" {
						m = copyMap(m)
						m["name"] = pathName
					}
					if jsonString(m, "name") != "" || jsonMap(m, "default-action") != nil || len(jsonSliceOfMaps(m, "statement")) > 0 {
						polObjs = []map[string]any{m}
					}
				}
			}

			for _, obj := range polObjs {
				pol := parseSingleRoutingPolicy(obj)
				if pol.Name == "" {
					continue
				}
				if idx, ok := seen[pol.Name]; ok {
					out[idx] = pol
				} else {
					seen[pol.Name] = len(out)
					out = append(out, pol)
				}
			}
		}
	}

	sort.Slice(out, func(i, j int) bool {
		return naturalLess(out[i].Name, out[j].Name)
	})
	return out
}

func parseSingleRoutingPolicy(obj map[string]any) model.RoutingPolicyInfo {
	pol := model.RoutingPolicyInfo{
		Name: jsonString(obj, "name"),
	}

	if defAct := jsonMap(obj, "default-action"); defAct != nil {
		pol.DefaultAction = parsePolicyResult(defAct)
	}

	// Preserve statement order as returned by SR Linux (YANG ordered-by user).
	for _, stObj := range jsonSliceOfMaps(obj, "statement") {
		stmt := model.PolicyStatement{
			Name:   jsonString(stObj, "name"),
			Match:  parsePolicyMatch(jsonMap(stObj, "match")),
			Action: parsePolicyAction(jsonMap(stObj, "action")),
		}
		pol.Statements = append(pol.Statements, stmt)
	}

	return pol
}

func parsePolicyResult(actionMap map[string]any) string {
	if actionMap == nil {
		return ""
	}
	if res := jsonString(actionMap, "policy-result"); res != "" {
		return res
	}
	// Handle legacy/alternative SR Linux container forms (accept {}, reject {}).
	if _, ok := findField(actionMap, "accept"); ok {
		return "accept"
	}
	if _, ok := findField(actionMap, "reject"); ok {
		return "reject"
	}
	return ""
}

func parsePolicyMatch(m map[string]any) model.PolicyMatch {
	var pm model.PolicyMatch
	if m == nil {
		return pm
	}

	// Prefix-set: SR Linux 26.x uses match.prefix.prefix-set; also accept direct match.prefix-set.
	if pfx := jsonMap(m, "prefix"); pfx != nil {
		pm.PrefixSet = jsonString(pfx, "prefix-set")
	}
	if pm.PrefixSet == "" {
		pm.PrefixSet = jsonString(m, "prefix-set")
	}

	pm.Protocol = stripModulePrefix(jsonString(m, "protocol"))
	rawFamily := jsonStringSlice(m, "family")
	if len(rawFamily) > 0 {
		pm.Family = make([]string, len(rawFamily))
		for i, f := range rawFamily {
			pm.Family[i] = stripModulePrefix(f)
		}
	}

	// Community-set (top-level or under bgp).
	pm.CommunitySet = jsonString(m, "community-set")

	if bgp := jsonMap(m, "bgp"); bgp != nil {
		if pm.CommunitySet == "" {
			pm.CommunitySet = jsonString(bgp, "community-set")
		}
		if pm.CommunitySet == "" {
			if sc := jsonMap(bgp, "standard-community"); sc != nil {
				pm.CommunitySet = firstNonEmpty(jsonString(sc, "community-set"), jsonString(sc, "set"), jsonString(sc, "reference"))
			}
		}
		if pm.CommunitySet == "" {
			if ec := jsonMap(bgp, "extended-community"); ec != nil {
				pm.CommunitySet = firstNonEmpty(jsonString(ec, "community-set"), jsonString(ec, "set"), jsonString(ec, "reference"))
			}
		}

		pm.BGPASPathSet = jsonString(bgp, "as-path-set")
		if pm.BGPASPathSet == "" {
			if ap := jsonMap(bgp, "as-path"); ap != nil {
				pm.BGPASPathSet = firstNonEmpty(jsonString(ap, "as-path-set"), jsonString(ap, "set"))
			}
		}

		if apl := jsonMap(bgp, "as-path-length"); apl != nil {
			op := jsonString(apl, "operator")
			val := jsonString(apl, "value")
			if val != "" {
				if op != "" {
					pm.BGPASPathLength = op + " " + val
				} else {
					pm.BGPASPathLength = val
				}
			}
		}

		if evpn := jsonMap(bgp, "evpn"); evpn != nil {
			if rt := jsonStringSlice(evpn, "route-type"); len(rt) > 0 {
				setExtra(&pm, "evpn-route-type", strings.Join(rt, ","))
			}
		}
	}

	if tags := jsonMap(m, "internal-tags"); tags != nil {
		if ts := jsonString(tags, "tag-set"); ts != "" {
			setExtra(&pm, "tag-set", ts)
		}
	}
	if isis := jsonMap(m, "isis"); isis != nil {
		if lvl := jsonString(isis, "level"); lvl != "" {
			setExtra(&pm, "isis-level", lvl)
		}
	}
	if ospf := jsonMap(m, "ospf"); ospf != nil {
		if area := jsonString(ospf, "area-id"); area != "" {
			setExtra(&pm, "ospf-area", area)
		}
	}

	return pm
}

func setExtra(pm *model.PolicyMatch, k, v string) {
	if pm.Extra == nil {
		pm.Extra = make(map[string]string)
	}
	pm.Extra[k] = v
}

func parsePolicyAction(a map[string]any) model.PolicyAction {
	var pa model.PolicyAction
	if a == nil {
		return pa
	}

	pa.PolicyResult = parsePolicyResult(a)

	// In SR Linux 26.x, modifications live under action.bgp; also check action.accept.bgp for compatibility.
	bgp := jsonMap(a, "bgp")
	if bgp == nil {
		if acc := jsonMap(a, "accept"); acc != nil {
			bgp = jsonMap(acc, "bgp")
		}
	}
	if bgp == nil {
		return pa
	}

	if lp := jsonMap(bgp, "local-preference"); lp != nil {
		if v := jsonString(lp, "set"); v != "" {
			pa.LocalPreference = v
			pa.Modifications = append(pa.Modifications, "local-pref="+v)
		}
	} else if v := jsonString(bgp, "local-preference"); v != "" {
		pa.LocalPreference = v
		pa.Modifications = append(pa.Modifications, "local-pref="+v)
	}

	if med := jsonMap(bgp, "med"); med != nil {
		if v := jsonString(med, "set"); v != "" {
			pa.MED = v
			pa.Modifications = append(pa.Modifications, "med="+v)
		}
	} else if v := jsonString(bgp, "med"); v != "" {
		pa.MED = v
		pa.Modifications = append(pa.Modifications, "med="+v)
	}

	if ap := jsonMap(bgp, "as-path"); ap != nil {
		if prep := jsonMap(ap, "prepend"); prep != nil {
			asNum := jsonString(prep, "as-number")
			rep := jsonString(prep, "repeat-n")
			if asNum != "" || rep != "" {
				if asNum == "" {
					asNum = "auto"
				}
				if rep != "" {
					pa.ASPathPrepend = fmt.Sprintf("%s x%s", asNum, rep)
				} else {
					pa.ASPathPrepend = asNum
				}
				pa.Modifications = append(pa.Modifications, "as-path-prepend="+pa.ASPathPrepend)
			}
		}
		if len(jsonStringSlice(ap, "replace")) > 0 {
			pa.Modifications = append(pa.Modifications, "as-path-replace="+strings.Join(jsonStringSlice(ap, "replace"), ","))
		}
	}

	if nh := jsonMap(bgp, "next-hop"); nh != nil {
		if v := jsonString(nh, "set"); v != "" {
			pa.NextHop = v
			pa.Modifications = append(pa.Modifications, "next-hop="+v)
		}
	} else if v := jsonString(bgp, "next-hop"); v != "" {
		pa.NextHop = v
		pa.Modifications = append(pa.Modifications, "next-hop="+v)
	}

	// Communities (SR Linux 26.x uses standard-community / extended-community / communities).
	for _, commKey := range []string{"communities", "standard-community", "extended-community", "large-community"} {
		cm := jsonMap(bgp, commKey)
		if cm == nil {
			continue
		}
		for _, op := range []string{"add", "replace", "remove"} {
			if v := jsonString(cm, op); v != "" {
				entry := op + ":" + v
				pa.Communities = append(pa.Communities, entry)
				pa.Modifications = append(pa.Modifications, commKey+"="+entry)
			}
		}
		if op := jsonString(cm, "operation"); op != "" {
			target := firstNonEmpty(jsonString(cm, "reference"), jsonString(cm, "community-set"), strings.Join(jsonStringSlice(cm, "inline"), ","))
			if target != "" {
				entry := op + ":" + target
				pa.Communities = append(pa.Communities, entry)
				pa.Modifications = append(pa.Modifications, commKey+"="+entry)
			}
		}
	}

	return pa
}

func parsePrefixSetsResponse(resp *gnmi.GetResponse) []model.PrefixSetInfo {
	if resp == nil {
		return []model.PrefixSetInfo{}
	}
	seen := make(map[string]int)
	var out []model.PrefixSetInfo

	for _, notif := range resp.GetNotification() {
		prefixElems := notif.GetPrefix().GetElem()
		for _, upd := range notif.GetUpdate() {
			fullElems := combineElems(prefixElems, upd.GetPath().GetElem())
			raw := decodeTypedValueJSON(upd.GetVal())
			if raw == nil {
				continue
			}

			psObjs := extractListObjects(raw, "prefix-set", "name")
			if len(psObjs) == 0 {
				if m, ok := raw.(map[string]any); ok {
					if pathName := pathKeyForElem(fullElems, "prefix-set", "name"); pathName != "" && jsonString(m, "name") == "" {
						m = copyMap(m)
						m["name"] = pathName
					}
					if jsonString(m, "name") != "" || len(jsonSliceOfMaps(m, "prefix")) > 0 {
						psObjs = []map[string]any{m}
					}
				}
			}

			for _, obj := range psObjs {
				ps := model.PrefixSetInfo{
					Name: jsonString(obj, "name"),
				}
				for _, pfxObj := range jsonSliceOfMaps(obj, "prefix") {
					ipPfx := jsonString(pfxObj, "ip-prefix")
					if ipPfx == "" {
						continue
					}
					ps.Prefixes = append(ps.Prefixes, model.PrefixEntry{
						IPPrefix:        ipPfx,
						MaskLengthRange: jsonString(pfxObj, "mask-length-range"),
					})
				}
				if ps.Name == "" {
					continue
				}
				if idx, ok := seen[ps.Name]; ok {
					out[idx] = ps
				} else {
					seen[ps.Name] = len(out)
					out = append(out, ps)
				}
			}
		}
	}

	sort.Slice(out, func(i, j int) bool {
		return naturalLess(out[i].Name, out[j].Name)
	})
	return out
}


func cloneInterfaces(in []model.InterfaceInfo) []model.InterfaceInfo {
	out := make([]model.InterfaceInfo, len(in))
	for i, iface := range in {
		out[i] = iface
		if len(iface.Subinterfaces) > 0 {
			out[i].Subinterfaces = make([]model.SubinterfaceInfo, len(iface.Subinterfaces))
			for j, sub := range iface.Subinterfaces {
				out[i].Subinterfaces[j] = sub
				if len(sub.IPv4Addrs) > 0 {
					out[i].Subinterfaces[j].IPv4Addrs = append([]string(nil), sub.IPv4Addrs...)
				}
				if len(sub.IPv6Addrs) > 0 {
					out[i].Subinterfaces[j].IPv6Addrs = append([]string(nil), sub.IPv6Addrs...)
				}
			}
		}
	}
	return out
}

func cloneRoutingPolicies(in []model.RoutingPolicyInfo) []model.RoutingPolicyInfo {
	out := make([]model.RoutingPolicyInfo, len(in))
	for i, pol := range in {
		out[i] = cloneRoutingPolicy(pol)
	}
	return out
}

func cloneRoutingPolicy(pol model.RoutingPolicyInfo) model.RoutingPolicyInfo {
	out := pol
	if len(pol.Statements) > 0 {
		out.Statements = make([]model.PolicyStatement, len(pol.Statements))
		for i, st := range pol.Statements {
			out.Statements[i] = st
			if len(st.Match.Family) > 0 {
				out.Statements[i].Match.Family = append([]string(nil), st.Match.Family...)
			}
			if len(st.Match.Extra) > 0 {
				extra := make(map[string]string, len(st.Match.Extra))
				for k, v := range st.Match.Extra {
					extra[k] = v
				}
				out.Statements[i].Match.Extra = extra
			}
			if len(st.Action.Communities) > 0 {
				out.Statements[i].Action.Communities = append([]string(nil), st.Action.Communities...)
			}
			if len(st.Action.Modifications) > 0 {
				out.Statements[i].Action.Modifications = append([]string(nil), st.Action.Modifications...)
			}
		}
	}
	return out
}

func clonePrefixSet(ps model.PrefixSetInfo) model.PrefixSetInfo {
	out := ps
	if len(ps.Prefixes) > 0 {
		out.Prefixes = append([]model.PrefixEntry(nil), ps.Prefixes...)
	}
	return out
}

