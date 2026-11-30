package datastore

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"

	"github.com/openconfig/gnmi/proto/gnmi"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"srl-hud/internal/model"
)

// GNMIProvider implements model.DataProvider over an SR Linux gNMI gRPC connection
// (local Unix socket or TCP endpoint) with dynamic credential metadata and short-TTL caching.
type GNMIProvider struct {
	conn        *grpc.ClientConn
	client      gnmi.GNMIClient
	cfg         Config
	backendName string
	username    string
	password    string
	connected   atomic.Bool
	cache       *ttlCache
}

var _ model.DataProvider = (*GNMIProvider)(nil)

// BackendName returns a human-readable identifier for the active gNMI transport.
func (p *GNMIProvider) BackendName() string {
	if p == nil {
		return ""
	}
	return p.backendName
}

// Connected reports whether the provider currently has a healthy gNMI connection.
func (p *GNMIProvider) Connected() bool {
	if p == nil {
		return false
	}
	return p.connected.Load()
}

// InvalidateCache clears all cached gNMI query results immediately.
func (p *GNMIProvider) InvalidateCache() {
	if p == nil || p.cache == nil {
		return
	}
	p.cache.invalidateAll()
}

// Close closes the underlying gRPC connection and marks the provider disconnected.
func (p *GNMIProvider) Close() error {
	if p == nil {
		return nil
	}
	p.connected.Store(false)
	p.InvalidateCache()
	if p.conn != nil {
		return p.conn.Close()
	}
	return nil
}

// probe performs a lightweight authenticated gNMI Get to verify transport & credentials.
func (p *GNMIProvider) probe(ctx context.Context) error {
	req := &gnmi.GetRequest{
		Path: []*gnmi.Path{
			{
				Elem: []*gnmi.PathElem{
					{Name: "system"},
					{Name: "information"},
					{Name: "version"},
				},
			},
		},
		Type:     gnmi.GetRequest_STATE,
		Encoding: gnmi.Encoding_JSON_IETF,
	}
	_, err := p.client.Get(p.withAuth(ctx), req)
	if err != nil {
		st, ok := status.FromError(err)
		if ok && st.Code() == codes.NotFound {
			// Server is reachable and accepted authentication; path simply absent.
			return nil
		}
		return formatGNMIError(p.backendName, err)
	}
	return nil
}

func (p *GNMIProvider) withAuth(ctx context.Context) context.Context {
	if p.username == "" && p.password == "" {
		return ctx
	}
	return metadata.AppendToOutgoingContext(ctx,
		"username", p.username,
		"password", p.password,
	)
}

func (p *GNMIProvider) gnmiGet(ctx context.Context, paths []*gnmi.Path, dataType gnmi.GetRequest_DataType) (*gnmi.GetResponse, error) {
	if p == nil || p.client == nil {
		return nil, fmt.Errorf("gNMI client not initialized")
	}
	req := &gnmi.GetRequest{
		Path:     paths,
		Type:     dataType,
		Encoding: gnmi.Encoding_JSON_IETF,
	}
	resp, err := p.client.Get(p.withAuth(ctx), req)
	if err != nil {
		st, ok := status.FromError(err)
		if ok {
			switch st.Code() {
			case codes.NotFound:
				p.connected.Store(true)
			case codes.Unavailable:
				p.connected.Store(false)
			}
		}
		return nil, formatGNMIError(p.backendName, err)
	}
	p.connected.Store(true)
	return resp, nil
}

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

// QueryLeafRefTargets resolves live candidate values for any normalized YANG leafref target path.
// It dispatches to rich helpers for interfaces, routing policies, and prefix-sets, and uses a
// generic parent-list gNMI Get for all other YANG leafref paths.
func (p *GNMIProvider) QueryLeafRefTargets(ctx context.Context, targetPath string) ([]model.LeafRefCandidate, error) {
	norm := model.NormalizePath(targetPath)
	if norm == "/" || norm == "" {
		return []model.LeafRefCandidate{}, nil
	}

	cacheKey := "leafref:" + norm
	if cached, ok := p.cache.get(cacheKey); ok {
		return cloneCandidates(cached.([]model.LeafRefCandidate)), nil
	}

	var (
		candidates []model.LeafRefCandidate
		err        error
	)

	switch norm {
	case "/interface/subinterface/name", "/interface/subinterface/index":
		candidates, err = p.leafRefSubinterfaces(ctx)
	case "/interface/name":
		candidates, err = p.leafRefInterfaces(ctx)
	case "/routing-policy/policy/name":
		candidates, err = p.leafRefRoutingPolicies(ctx)
	case "/routing-policy/prefix-set/name":
		candidates, err = p.leafRefPrefixSets(ctx)
	default:
		candidates, err = p.leafRefGeneric(ctx, norm)
	}
	if err != nil {
		return nil, err
	}

	p.cache.set(cacheKey, cloneCandidates(candidates))
	return candidates, nil
}

func (p *GNMIProvider) leafRefSubinterfaces(ctx context.Context) ([]model.LeafRefCandidate, error) {
	ifaces, err := p.ListInterfaces(ctx)
	if err != nil {
		return nil, err
	}

	var out []model.LeafRefCandidate
	for _, iface := range ifaces {
		for _, sub := range iface.Subinterfaces {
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

			out = append(out, model.LeafRefCandidate{
				Value:       sub.Name,
				Summary:     strings.Join(summaryParts, " — "),
				Detail:      strings.Join(detailParts, " "),
				Tag:         tag,
				Highlighted: highlighted,
			})
		}
	}
	return out, nil
}

func (p *GNMIProvider) leafRefInterfaces(ctx context.Context) ([]model.LeafRefCandidate, error) {
	ifaces, err := p.ListInterfaces(ctx)
	if err != nil {
		return nil, err
	}

	out := make([]model.LeafRefCandidate, 0, len(ifaces))
	for _, iface := range ifaces {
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
		if tag == "" {
			tag = iface.AdminState
		}
		out = append(out, model.LeafRefCandidate{
			Value:       iface.Name,
			Summary:     summary,
			Detail:      strings.Join(details, " "),
			Tag:         tag,
			Highlighted: strings.EqualFold(iface.OperState, "up"),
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
		}

		tag := ""
		if pol.DefaultAction != "" {
			tag = "default: " + pol.DefaultAction
		}

		out = append(out, model.LeafRefCandidate{
			Value:   pol.Name,
			Summary: summary,
			Detail:  strings.Join(previews, "; "),
			Tag:     tag,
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
		for _, pr := range ps.Prefixes {
			if pr.MaskLengthRange != "" {
				formatted = append(formatted, fmt.Sprintf("%s (%s)", pr.IPPrefix, pr.MaskLengthRange))
			} else {
				formatted = append(formatted, pr.IPPrefix)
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
			Value:   ps.Name,
			Summary: summary,
			Detail:  strings.Join(formatted, ", "),
			Tag:     fmt.Sprintf("%d %s", len(ps.Prefixes), unit),
		})
	}
	return out, nil
}

func (p *GNMIProvider) leafRefGeneric(ctx context.Context, normTargetPath string) ([]model.LeafRefCandidate, error) {
	parts := strings.Split(strings.Trim(normTargetPath, "/"), "/")
	if len(parts) < 2 {
		return []model.LeafRefCandidate{}, nil
	}

	keyLeaf := parts[len(parts)-1]
	listName := parts[len(parts)-2]
	parentPathStr := "/" + strings.Join(parts[:len(parts)-1], "/")
	gnmiParentPath := buildWildcardParentPath(parentPathStr)

	resp, err := p.gnmiGet(ctx, []*gnmi.Path{gnmiParentPath}, gnmi.GetRequest_CONFIG)
	if err != nil {
		if isAuthError(err) {
			return nil, err
		}
		resp, err = p.gnmiGet(ctx, []*gnmi.Path{gnmiParentPath}, gnmi.GetRequest_ALL)
		if err != nil {
			// Return empty slice on NotFound instead of hard error when no instances configured yet.
			if isNotFoundLike(err) {
				return []model.LeafRefCandidate{}, nil
			}
			return nil, err
		}
	}

	seen := make(map[string]int)
	var out []model.LeafRefCandidate

	addItem := func(item map[string]any, parentContext string) {
		val := jsonString(item, keyLeaf)
		if val == "" {
			return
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

		cand := model.LeafRefCandidate{
			Value:   val,
			Summary: summary,
			Detail:  strings.Join(detailParts, " "),
			Tag:     tag,
		}
		if idx, exists := seen[val]; exists {
			if out[idx].Summary == "" && cand.Summary != "" {
				out[idx].Summary = cand.Summary
			}
			if out[idx].Detail == "" && cand.Detail != "" {
				out[idx].Detail = cand.Detail
			}
			return
		}
		seen[val] = len(out)
		out = append(out, cand)
	}

	for _, notif := range resp.GetNotification() {
		prefixElems := notif.GetPrefix().GetElem()
		for _, upd := range notif.GetUpdate() {
			fullElems := combineElems(prefixElems, upd.GetPath().GetElem())
			parentTag := ancestorTag(fullElems, listName)

			raw := decodeTypedValueJSON(upd.GetVal())
			if raw == nil {
				continue
			}

			taggedItems := extractListObjectsWithTag(raw, listName, keyLeaf, parentTag)
			if len(taggedItems) == 0 {
				// Update might directly represent one list element keyed in the gNMI path.
				if m, ok := raw.(map[string]any); ok {
					if keyVal := pathKeyForElem(fullElems, listName, keyLeaf); keyVal != "" && jsonString(m, keyLeaf) == "" {
						m = copyMap(m)
						m[keyLeaf] = keyVal
					}
					if jsonString(m, keyLeaf) != "" {
						taggedItems = []taggedMap{{item: m, tag: parentTag}}
					}
				}
			}
			for _, ti := range taggedItems {
				addItem(ti.item, ti.tag)
			}
		}
	}

	sort.Slice(out, func(i, j int) bool {
		return naturalLess(out[i].Value, out[j].Value)
	})
	return out, nil
}

// GetStateValue converts a concrete path (gNMI bracket syntax, slash-delimited CLI path,
// or space-delimited CLI path) into a gNMI GetRequest and returns a concise human-readable value.
// It tries STATE first, then falls back to CONFIG and ALL.
func (p *GNMIProvider) GetStateValue(ctx context.Context, concretePath string) (string, error) {
	concretePath = strings.TrimSpace(concretePath)
	if concretePath == "" {
		return "", fmt.Errorf("empty concrete path")
	}

	cacheKey := "state:" + concretePath
	if cached, ok := p.cache.get(cacheKey); ok {
		return cached.(string), nil
	}

	gnmiPath, err := parseGNMIPath(concretePath)
	if err != nil {
		return "", err
	}

	dataTypes := []gnmi.GetRequest_DataType{
		gnmi.GetRequest_STATE,
		gnmi.GetRequest_CONFIG,
		gnmi.GetRequest_ALL,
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

// -----------------------------------------------------------------------------
// JSON / TypedValue / gNMI response utilities
// -----------------------------------------------------------------------------

func decodeTypedValueJSON(tv *gnmi.TypedValue) any {
	if tv == nil {
		return nil
	}
	switch v := tv.Value.(type) {
	case *gnmi.TypedValue_JsonIetfVal:
		if len(v.JsonIetfVal) == 0 {
			return nil
		}
		var out any
		if err := json.Unmarshal(v.JsonIetfVal, &out); err != nil {
			return string(v.JsonIetfVal)
		}
		return out
	case *gnmi.TypedValue_JsonVal:
		if len(v.JsonVal) == 0 {
			return nil
		}
		var out any
		if err := json.Unmarshal(v.JsonVal, &out); err != nil {
			return string(v.JsonVal)
		}
		return out
	case *gnmi.TypedValue_StringVal:
		return v.StringVal
	case *gnmi.TypedValue_IntVal:
		return v.IntVal
	case *gnmi.TypedValue_UintVal:
		return v.UintVal
	case *gnmi.TypedValue_BoolVal:
		return v.BoolVal
	case *gnmi.TypedValue_DoubleVal:
		return v.DoubleVal
	case *gnmi.TypedValue_FloatVal:
		return v.FloatVal
	case *gnmi.TypedValue_AsciiVal:
		return v.AsciiVal
	default:
		return nil
	}
}

func formatGetResponseValue(resp *gnmi.GetResponse) (string, bool) {
	if resp == nil {
		return "", false
	}
	var vals []string
	for _, notif := range resp.GetNotification() {
		for _, upd := range notif.GetUpdate() {
			raw := decodeTypedValueJSON(upd.GetVal())
			if raw == nil {
				continue
			}
			s := formatAnyConcise(raw)
			if s != "" {
				vals = append(vals, s)
			}
		}
	}
	if len(vals) == 0 {
		return "", false
	}
	if len(vals) == 1 {
		return vals[0], true
	}
	return strings.Join(vals, ", "), true
}

func formatAnyConcise(v any) string {
	switch val := v.(type) {
	case nil:
		return ""
	case string:
		return val
	case bool:
		return strconv.FormatBool(val)
	case float64:
		if val == float64(int64(val)) {
			return strconv.FormatInt(int64(val), 10)
		}
		return strconv.FormatFloat(val, 'f', -1, 64)
	case int64:
		return strconv.FormatInt(val, 10)
	case uint64:
		return strconv.FormatUint(val, 10)
	case float32:
		return strconv.FormatFloat(float64(val), 'f', -1, 32)
	case []any:
		parts := make([]string, 0, len(val))
		for _, item := range val {
			if s := formatAnyConcise(item); s != "" {
				parts = append(parts, s)
			}
		}
		return "[" + strings.Join(parts, ", ") + "]"
	case map[string]any:
		// If a single leaf is wrapped in a single-key map (e.g. {"oper-state": "up"}), unwrap it.
		if len(val) == 1 {
			for _, inner := range val {
				switch inner.(type) {
				case string, bool, float64, int64, uint64, []any:
					return formatAnyConcise(inner)
				}
			}
		}
		b, err := json.Marshal(val)
		if err != nil {
			return fmt.Sprintf("%v", val)
		}
		s := string(b)
		if len(s) > 240 {
			return s[:237] + "..."
		}
		return s
	default:
		return fmt.Sprintf("%v", val)
	}
}

type taggedMap struct {
	item map[string]any
	tag  string
}

// extractListObjects searches decoded JSON_IETF data for list objects matching
// listName (with or without a YANG module prefix like "srl_nokia-interfaces:interface").
// Top-level slices are returned directly; nested slices under unrelated keys (e.g.
// "prefix" inside a single prefix-set object) are only recursed into, never mistaken for listName.
func extractListObjects(raw any, listName, keyLeaf string) []map[string]any {
	tagged := extractListObjectsWithTag(raw, listName, keyLeaf, "")
	if len(tagged) == 0 {
		return nil
	}
	out := make([]map[string]any, len(tagged))
	for i, tm := range tagged {
		out[i] = tm.item
	}
	return out
}

func extractListObjectsWithTag(raw any, listName, keyLeaf, inheritedTag string) []taggedMap {
	switch v := raw.(type) {
	case []any:
		out := make([]taggedMap, 0, len(v))
		for _, item := range v {
			if m, ok := item.(map[string]any); ok {
				out = append(out, taggedMap{item: m, tag: inheritedTag})
			}
		}
		return out
	case map[string]any:
		return extractListObjectsFromMap(v, listName, keyLeaf, inheritedTag)
	default:
		return nil
	}
}

func extractListObjectsFromMap(v map[string]any, listName, keyLeaf, inheritedTag string) []taggedMap {
	// 1. Direct field match (ignoring optional YANG module prefix).
	if field, ok := findField(v, listName); ok {
		switch fv := field.(type) {
		case []any:
			out := make([]taggedMap, 0, len(fv))
			for _, item := range fv {
				if m, ok := item.(map[string]any); ok {
					out = append(out, taggedMap{item: m, tag: inheritedTag})
				}
			}
			return out
		case map[string]any:
			return []taggedMap{{item: fv, tag: inheritedTag}}
		}
	}
	// 2. If this map itself carries keyLeaf, treat it as a single list element.
	if keyLeaf != "" && jsonString(v, keyLeaf) != "" {
		return []taggedMap{{item: v, tag: inheritedTag}}
	}
	// 3. Recurse into nested container maps and ancestor list slices (such as
	//    {"srl_nokia-network-instance:network-instance": [{"name": "default", "protocols": ...}]}),
	//    never treating arbitrary child slices directly as listName.
	var out []taggedMap
	for k, child := range v {
		cleanKey := stripModulePrefix(k)
		switch cv := child.(type) {
		case map[string]any:
			out = append(out, extractListObjectsFromMap(cv, listName, keyLeaf, inheritedTag)...)
		case []any:
			for _, elem := range cv {
				em, ok := elem.(map[string]any)
				if !ok {
					continue
				}
				childTag := inheritedTag
				if childTag == "" {
					if ancName := jsonString(em, "name"); ancName != "" {
						if cleanKey == "network-instance" {
							childTag = "ni: " + ancName
						} else if cleanKey != "" {
							childTag = cleanKey + ": " + ancName
						}
					}
				}
				out = append(out, extractListObjectsFromMap(em, listName, keyLeaf, childTag)...)
			}
		}
	}
	return out
}

func findField(m map[string]any, target string) (any, bool) {
	if m == nil {
		return nil, false
	}
	if v, ok := m[target]; ok {
		return v, true
	}
	for k, v := range m {
		if stripModulePrefix(k) == target {
			return v, true
		}
	}
	return nil, false
}

func jsonMap(m map[string]any, key string) map[string]any {
	v, ok := findField(m, key)
	if !ok {
		return nil
	}
	res, _ := v.(map[string]any)
	return res
}

func jsonSliceOfMaps(m map[string]any, key string) []map[string]any {
	v, ok := findField(m, key)
	if !ok {
		return nil
	}
	switch s := v.(type) {
	case []any:
		out := make([]map[string]any, 0, len(s))
		for _, item := range s {
			if im, ok := item.(map[string]any); ok {
				out = append(out, im)
			}
		}
		return out
	case map[string]any:
		return []map[string]any{s}
	default:
		return nil
	}
}

func jsonString(m map[string]any, key string) string {
	v, ok := findField(m, key)
	if !ok || v == nil {
		return ""
	}
	switch val := v.(type) {
	case string:
		return val
	case float64:
		if val == float64(int64(val)) {
			return strconv.FormatInt(int64(val), 10)
		}
		return strconv.FormatFloat(val, 'f', -1, 64)
	case bool:
		return strconv.FormatBool(val)
	case int:
		return strconv.Itoa(val)
	case int64:
		return strconv.FormatInt(val, 10)
	case uint64:
		return strconv.FormatUint(val, 10)
	default:
		return ""
	}
}

func jsonInt(m map[string]any, key string) int {
	v, ok := findField(m, key)
	if !ok || v == nil {
		return 0
	}
	switch val := v.(type) {
	case float64:
		return int(val)
	case int:
		return val
	case int64:
		return int(val)
	case uint64:
		return int(val)
	case string:
		n, _ := strconv.Atoi(val)
		return n
	default:
		return 0
	}
}

func jsonStringSlice(m map[string]any, key string) []string {
	v, ok := findField(m, key)
	if !ok || v == nil {
		return nil
	}
	switch s := v.(type) {
	case []any:
		out := make([]string, 0, len(s))
		for _, item := range s {
			if str, ok := item.(string); ok && str != "" {
				out = append(out, str)
			}
		}
		return out
	case string:
		if s != "" {
			return []string{s}
		}
		return nil
	default:
		return nil
	}
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

func combineElems(prefix, path []*gnmi.PathElem) []*gnmi.PathElem {
	out := make([]*gnmi.PathElem, 0, len(prefix)+len(path))
	out = append(out, prefix...)
	out = append(out, path...)
	return out
}

func pathKeyForElem(elems []*gnmi.PathElem, elemName, keyName string) string {
	for _, e := range elems {
		if stripModulePrefix(e.GetName()) != elemName {
			continue
		}
		if v := e.GetKey()[keyName]; v != "" && v != "*" {
			return v
		}
		// Fallback to any single non-wildcard key on that element.
		for _, v := range e.GetKey() {
			if v != "" && v != "*" {
				return v
			}
		}
	}
	return ""
}

func ancestorTag(elems []*gnmi.PathElem, terminalList string) string {
	for _, e := range elems {
		name := stripModulePrefix(e.GetName())
		if name == terminalList {
			break
		}
		for _, v := range e.GetKey() {
			if v != "" && v != "*" {
				if name == "network-instance" {
					return "ni: " + v
				}
				return name + ": " + v
			}
		}
	}
	return ""
}

func copyMap(m map[string]any) map[string]any {
	cp := make(map[string]any, len(m))
	for k, v := range m {
		cp[k] = v
	}
	return cp
}

func isNotFoundLike(err error) bool {
	if err == nil {
		return false
	}
	return strings.Contains(err.Error(), "NotFound")
}

// -----------------------------------------------------------------------------
// Defensive deep-clone helpers for cached values
// -----------------------------------------------------------------------------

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

func cloneCandidates(in []model.LeafRefCandidate) []model.LeafRefCandidate {
	out := make([]model.LeafRefCandidate, len(in))
	copy(out, in)
	return out
}
