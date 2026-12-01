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

var (
	_ model.DataProvider               = (*GNMIProvider)(nil)
	_ model.DeviceCapabilitiesProvider = (*GNMIProvider)(nil)
	_ model.ConfiguredChildrenProvider = (*GNMIProvider)(nil)
)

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
	if err := p.probeRaw(ctx); err != nil {
		return formatGNMIError(p.backendName, err)
	}
	return nil
}

// probeRaw performs the authenticated gNMI Get on /system/information/version and
// returns the raw gRPC error (treating NotFound as auth/connectivity success).
func (p *GNMIProvider) probeRaw(ctx context.Context) error {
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
		return err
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

// GetDeviceCapabilities queries the running SR Linux device over gNMI for its exact
// enabled YANG features (/system/features) and loaded YANG modules (gNMI Capabilities RPC
// with fallback to RFC 8525 /yang-library/module-set[name=nokia]/module[name=*]/name).
func (p *GNMIProvider) GetDeviceCapabilities(ctx context.Context) (*model.DeviceCapabilities, error) {
	if p == nil || p.client == nil {
		return nil, fmt.Errorf("gNMI client not initialized")
	}
	const cacheKey = "device-capabilities"
	if cached, ok := p.cache.get(cacheKey); ok {
		return cloneDeviceCapabilities(cached.(*model.DeviceCapabilities)), nil
	}

	caps := &model.DeviceCapabilities{
		Source: "gnmi",
	}

	// 1. Fetch enabled YANG features from /system/features (tiny state leaf-list).
	featPath := &gnmi.Path{
		Elem: []*gnmi.PathElem{
			{Name: "system"},
			{Name: "features"},
		},
	}
	featResp, featErr := p.gnmiGet(ctx, []*gnmi.Path{featPath}, gnmi.GetRequest_STATE)
	if featErr != nil && isAuthError(featErr) {
		return nil, featErr
	}
	if featErr == nil && featResp != nil {
		feats := extractFeatureListFromResponse(featResp)
		if len(feats) > 0 {
			caps.EnabledFeatures = feats
		}
	}

	// 2. Fetch active YANG module names via gNMI Capabilities RPC.
	// SR Linux reports Nokia/IETF models as "<namespace-urn>:<module-name>"
	// (e.g. "urn:nokia.com:srlinux:aaa:aaa:srl_nokia-aaa") and OpenConfig models
	// as bare module names (e.g. "openconfig-interfaces").
	capResp, capErr := p.client.Capabilities(p.withAuth(ctx), &gnmi.CapabilityRequest{})
	if capErr == nil && capResp != nil {
		mods := make(map[string]bool, len(capResp.GetSupportedModels()))
		for _, m := range capResp.GetSupportedModels() {
			if name := normalizeCapabilityModelName(m.GetName()); name != "" {
				mods[name] = true
			}
		}
		if len(mods) > 0 {
			caps.ActiveModules = mods
		}
	}

	// 3. Fallback: if Capabilities() did not report module names, query RFC 8525 yang-library module names.
	if len(caps.ActiveModules) == 0 {
		ylPath := &gnmi.Path{
			Elem: []*gnmi.PathElem{
				{Name: "yang-library"},
				{Name: "module-set", Key: map[string]string{"name": "nokia"}},
				{Name: "module", Key: map[string]string{"name": "*"}},
				{Name: "name"},
			},
		}
		if ylResp, ylErr := p.gnmiGet(ctx, []*gnmi.Path{ylPath}, gnmi.GetRequest_STATE); ylErr == nil && ylResp != nil {
			mods := extractModuleNamesFromResponse(ylResp)
			if len(mods) > 0 {
				caps.ActiveModules = mods
			}
		}
	}

	if len(caps.EnabledFeatures) == 0 && len(caps.ActiveModules) == 0 {
		if featErr != nil {
			return nil, featErr
		}
		return nil, fmt.Errorf("device reported no YANG capabilities")
	}

	p.cache.set(cacheKey, cloneDeviceCapabilities(caps))
	return caps, nil
}

func cloneDeviceCapabilities(c *model.DeviceCapabilities) *model.DeviceCapabilities {
	if c == nil {
		return nil
	}
	out := &model.DeviceCapabilities{
		AllowUnlistedCustomModules: c.AllowUnlistedCustomModules,
		Source:                     c.Source,
	}
	if c.ActiveModules != nil {
		out.ActiveModules = make(map[string]bool, len(c.ActiveModules))
		for k, v := range c.ActiveModules {
			out.ActiveModules[k] = v
		}
	}
	if c.EnabledFeatures != nil {
		out.EnabledFeatures = make(map[string]bool, len(c.EnabledFeatures))
		for k, v := range c.EnabledFeatures {
			out.EnabledFeatures[k] = v
		}
	}
	return out
}

func extractFeatureListFromResponse(resp *gnmi.GetResponse) map[string]bool {
	out := make(map[string]bool)
	addFeat := func(raw string) {
		s := strings.TrimSpace(raw)
		if idx := strings.LastIndexByte(s, ':'); idx >= 0 && idx < len(s)-1 {
			s = s[idx+1:]
		}
		if s != "" {
			out[s] = true
		}
	}
	var walkAny func(v any)
	walkAny = func(v any) {
		switch x := v.(type) {
		case string:
			addFeat(x)
		case []any:
			for _, item := range x {
				walkAny(item)
			}
		case map[string]any:
			for k, val := range x {
				lk := strings.ToLower(k)
				if lk == "features" || strings.HasSuffix(lk, ":features") || lk == "feature" {
					walkAny(val)
				} else if sub, ok := val.(map[string]any); ok {
					walkAny(sub)
				}
			}
		}
	}
	for _, n := range resp.GetNotification() {
		for _, u := range n.GetUpdate() {
			val := u.GetVal()
			if val == nil {
				continue
			}
			if s := val.GetStringVal(); s != "" {
				addFeat(s)
				continue
			}
			if lv := val.GetLeaflistVal(); lv != nil {
				for _, elem := range lv.GetElement() {
					if s := elem.GetStringVal(); s != "" {
						addFeat(s)
					}
				}
				continue
			}
			raw := val.GetJsonIetfVal()
			if len(raw) == 0 {
				raw = val.GetJsonVal()
			}
			if len(raw) > 0 {
				var parsed any
				if err := json.Unmarshal(raw, &parsed); err == nil {
					walkAny(parsed)
				}
			}
		}
	}
	return out
}

func normalizeCapabilityModelName(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	// Strip namespace URN prefix used by SR Linux gNMI Capabilities, e.g.:
	// "urn:nokia.com:srlinux:interfaces:interfaces:srl_nokia-interfaces" -> "srl_nokia-interfaces"
	if idx := strings.LastIndexByte(s, ':'); idx >= 0 && idx < len(s)-1 {
		s = s[idx+1:]
	}
	// Strip optional "@revision" suffix if present.
	if at := strings.IndexByte(s, '@'); at > 0 {
		s = s[:at]
	}
	return strings.TrimSpace(s)
}

func extractModuleNamesFromResponse(resp *gnmi.GetResponse) map[string]bool {
	out := make(map[string]bool)
	addMod := func(raw string) {
		if s := normalizeCapabilityModelName(raw); s != "" {
			out[s] = true
		}
	}
	for _, n := range resp.GetNotification() {
		for _, u := range n.GetUpdate() {
			if p := u.GetPath(); p != nil {
				for _, elem := range p.GetElem() {
					if elem.GetName() == "module" {
						if name := elem.GetKey()["name"]; name != "" && name != "*" {
							addMod(name)
						}
					}
				}
			}
			val := u.GetVal()
			if val == nil {
				continue
			}
			if s := val.GetStringVal(); s != "" {
				addMod(s)
				continue
			}
			raw := val.GetJsonIetfVal()
			if len(raw) == 0 {
				raw = val.GetJsonVal()
			}
			if len(raw) > 0 {
				var parsed any
				if err := json.Unmarshal(raw, &parsed); err == nil {
					switch x := parsed.(type) {
					case string:
						addMod(x)
					case map[string]any:
						if s, ok := x["name"].(string); ok {
							addMod(s)
						}
					}
				}
			}
		}
	}
	return out
}

// GetConfiguredChildren returns the set of direct child YANG element names that
// currently exist in the committed running configuration at concretePath
// (e.g. "/", "/interface[name=ethernet-1/1]", "/network-instance[name=default]/protocols").
func (p *GNMIProvider) GetConfiguredChildren(ctx context.Context, concretePath string) (map[string]bool, error) {
	if p == nil || p.client == nil {
		return nil, fmt.Errorf("gNMI client not initialized")
	}

	normPath := strings.TrimSpace(concretePath)
	if normPath == "" {
		normPath = "/"
	}
	if normPath != "/" {
		normPath = strings.TrimRight(normPath, "/")
	}

	cacheKey := "cfg-children:" + normPath
	if cached, ok := p.cache.get(cacheKey); ok {
		return cloneBoolMap(cached.(map[string]bool)), nil
	}

	var gnmiPath *gnmi.Path
	if normPath == "/" {
		gnmiPath = &gnmi.Path{}
	} else {
		var err error
		gnmiPath, err = parseGNMIPath(normPath)
		if err != nil {
			return nil, err
		}
	}

	resp, err := p.gnmiGet(ctx, []*gnmi.Path{gnmiPath}, gnmi.GetRequest_CONFIG)
	if err != nil {
		if isAuthError(err) {
			return nil, err
		}
		if isNotFoundLike(err) {
			empty := map[string]bool{}
			p.cache.set(cacheKey, cloneBoolMap(empty))
			return empty, nil
		}
		return nil, err
	}

	out := extractConfiguredChildrenFromResponse(resp, gnmiPath)
	p.cache.set(cacheKey, cloneBoolMap(out))
	return out, nil
}

func cloneBoolMap(in map[string]bool) map[string]bool {
	if in == nil {
		return nil
	}
	out := make(map[string]bool, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func extractConfiguredChildrenFromResponse(resp *gnmi.GetResponse, reqPath *gnmi.Path) map[string]bool {
	out := make(map[string]bool)
	if resp == nil {
		return out
	}

	reqElems := reqPath.GetElem()
	targetName := ""
	var reqKeys map[string]string
	primaryKey := ""
	if len(reqElems) > 0 {
		lastElem := reqElems[len(reqElems)-1]
		targetName = stripModulePrefix(lastElem.GetName())
		reqKeys = lastElem.GetKey()
		if pk, ok := model.DefaultListPrimaryKey(targetName); ok {
			primaryKey = pk
		}
		if primaryKey == "" {
			for k := range reqKeys {
				primaryKey = k
				break
			}
		}
	}

	addKeysFromMap := func(m map[string]any) {
		for rawK, val := range m {
			if val == nil {
				continue
			}
			// Empty list [] has no configured instances; an empty map {} (presence container) DOES exist.
			if sl, ok := val.([]any); ok && len(sl) == 0 {
				continue
			}
			clean := stripModulePrefix(strings.TrimSpace(rawK))
			if clean == "" || strings.HasPrefix(clean, "_") {
				continue
			}
			out[clean] = true
		}
	}

	for _, notif := range resp.GetNotification() {
		prefixLen := len(notif.GetPrefix().GetElem())
		for _, upd := range notif.GetUpdate() {
			updElems := upd.GetPath().GetElem()
			totalElems := prefixLen + len(updElems)

			// If server returned individual child path updates under reqPath, record the
			// immediate child segment name directly.
			if totalElems > len(reqElems) {
				idx := len(reqElems) - prefixLen
				if idx >= 0 && idx < len(updElems) {
					if childName := stripModulePrefix(updElems[idx].GetName()); childName != "" && !strings.HasPrefix(childName, "_") {
						out[childName] = true
					}
					continue
				}
			}

			raw := decodeTypedValueJSON(upd.GetVal())
			if raw == nil {
				continue
			}

			// Root path "/" returns a JSON map of top-level containers/lists.
			if len(reqElems) == 0 {
				if m, ok := raw.(map[string]any); ok {
					addKeysFromMap(m)
				}
				continue
			}

			// Keyed list element (e.g. /interface[name=ethernet-1/1] or /network-instance[name=default]).
			if len(reqKeys) > 0 {
				if objs := extractListObjects(raw, targetName, primaryKey); len(objs) > 0 {
					chosen := objs[0]
					for _, obj := range objs {
						if objectMatchesKeys(obj, reqKeys) {
							chosen = obj
							break
						}
					}
					addKeysFromMap(chosen)
					continue
				}
			}

			switch x := raw.(type) {
			case map[string]any:
				// Unwrap single-key wrapper matching targetName (e.g. {"srl_nokia-bgp:bgp": {...}}).
				if len(x) == 1 && targetName != "" {
					if inner, found := findField(x, targetName); found {
						if im, ok := inner.(map[string]any); ok {
							x = im
						}
					}
				}
				addKeysFromMap(x)
			case []any:
				if len(x) > 0 {
					if firstMap, ok := x[0].(map[string]any); ok {
						chosen := firstMap
						for _, item := range x {
							if im, ok := item.(map[string]any); ok && objectMatchesKeys(im, reqKeys) {
								chosen = im
								break
							}
						}
						addKeysFromMap(chosen)
					}
				}
			}
		}
	}
	return out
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
	gnmiParentPath := buildScopedParentPath(parentPathStr, scopeKeys)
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

			// 1. If the requested path targets a keyed list element, unwrap list wrappers
			//    (e.g. {"srl_nokia-bgp:group": [{...}]} or {"srl_nokia-network-instance:network-instance": [...]}).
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

			// 2. Direct JSON object map (common for SR Linux keyed Get responses and containers).
			if m, ok := raw.(map[string]any); ok {
				// Unwrap single-key wrapper matching targetName (e.g. {"srl_nokia-bgp:bgp": {...}}).
				if len(m) == 1 {
					if inner, found := findField(m, targetName); found {
						if im, ok := inner.(map[string]any); ok {
							m = im
						}
					}
				}
				if lines := formatObjectPreview(m, skipKeys...); len(lines) > 0 {
					return lines, true
				}
				if lines := formatObjectPreview(m); len(lines) > 0 {
					return lines, true
				}
				continue
			}

			// 3. Top-level array of maps (take matching or first entry).
			if sl, ok := raw.([]any); ok && len(sl) > 0 {
				if firstMap, ok := sl[0].(map[string]any); ok {
					chosen := firstMap
					for _, item := range sl {
						if im, ok := item.(map[string]any); ok && objectMatchesKeys(im, reqKeys) {
							chosen = im
							break
						}
					}
					if lines := formatObjectPreview(chosen, skipKeys...); len(lines) > 0 {
						return lines, true
					}
				}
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

func objectMatchesKeys(obj map[string]any, keys map[string]string) bool {
	if len(keys) == 0 {
		return true
	}
	for k, want := range keys {
		if want == "" || want == "*" {
			continue
		}
		got := stripModulePrefix(jsonString(obj, k))
		if got != "" && got != want {
			return false
		}
	}
	return true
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
		return stripModulePrefix(val)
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
		if len(val) == 0 {
			return "[]"
		}
		if scalars, ok := formatScalarSlice(val); ok {
			return "[" + strings.Join(scalars, ", ") + "]"
		}
		// Array of structured objects: render cleanly as SR Linux-style indented lines.
		var lines []string
		for _, item := range val {
			if m, ok := item.(map[string]any); ok {
				if sub := formatObjectPreview(m); len(sub) > 0 {
					if len(lines) > 0 {
						lines = append(lines, "---")
					}
					lines = append(lines, sub...)
				}
			} else if s := formatAnyConcise(item); s != "" {
				lines = append(lines, s)
			}
		}
		if len(lines) > 0 {
			return strings.Join(capPreviewLines(lines), "\n")
		}
		return "[]"
	case map[string]any:
		// If a single leaf is wrapped in a single-key map (e.g. {"oper-state": "up"}), unwrap it.
		if len(val) == 1 {
			for _, inner := range val {
				switch inner.(type) {
				case string, bool, float64, int64, uint64:
					return formatAnyConcise(inner)
				case []any:
					if scalars, ok := formatScalarSlice(inner.([]any)); ok {
						return "[" + strings.Join(scalars, ", ") + "]"
					}
				}
			}
		}
		if lines := formatObjectPreview(val); len(lines) > 0 {
			return strings.Join(lines, "\n")
		}
		return "{}"
	default:
		return fmt.Sprintf("%v", val)
	}
}

type taggedMap struct {
	item      map[string]any
	tag       string
	ancestors map[string]string
}

// extractListObjects searches decoded JSON_IETF data for list objects matching
// listName (with or without a YANG module prefix like "srl_nokia-interfaces:interface").
// Top-level slices are returned directly; nested slices under unrelated keys (e.g.
// "prefix" inside a single prefix-set object) are only recursed into, never mistaken for listName.
func extractListObjects(raw any, listName, keyLeaf string) []map[string]any {
	tagged := extractListObjectsWithContext(raw, listName, keyLeaf, "", nil)
	if len(tagged) == 0 {
		return nil
	}
	out := make([]map[string]any, len(tagged))
	for i, tm := range tagged {
		out[i] = tm.item
	}
	return out
}

func extractListObjectsWithContext(raw any, listName, keyLeaf, inheritedTag string, inheritedAncestors map[string]string) []taggedMap {
	switch v := raw.(type) {
	case []any:
		out := make([]taggedMap, 0, len(v))
		for _, item := range v {
			if m, ok := item.(map[string]any); ok {
				out = append(out, taggedMap{item: m, tag: inheritedTag, ancestors: cloneStringMap(inheritedAncestors)})
			}
		}
		return out
	case map[string]any:
		return extractListObjectsFromMap(v, listName, keyLeaf, inheritedTag, inheritedAncestors)
	default:
		return nil
	}
}

func extractListObjectsFromMap(v map[string]any, listName, keyLeaf, inheritedTag string, inheritedAncestors map[string]string) []taggedMap {
	// 1. Direct field match (ignoring optional YANG module prefix).
	if field, ok := findField(v, listName); ok {
		switch fv := field.(type) {
		case []any:
			out := make([]taggedMap, 0, len(fv))
			for _, item := range fv {
				if m, ok := item.(map[string]any); ok {
					out = append(out, taggedMap{item: m, tag: inheritedTag, ancestors: cloneStringMap(inheritedAncestors)})
				}
			}
			return out
		case map[string]any:
			return []taggedMap{{item: fv, tag: inheritedTag, ancestors: cloneStringMap(inheritedAncestors)}}
		}
	}
	// 2. If this map itself carries keyLeaf, treat it as a single list element.
	if keyLeaf != "" && jsonString(v, keyLeaf) != "" {
		return []taggedMap{{item: v, tag: inheritedTag, ancestors: cloneStringMap(inheritedAncestors)}}
	}
	// 3. Recurse into nested container maps and ancestor list slices (such as
	//    {"srl_nokia-network-instance:network-instance": [{"name": "default", "protocols": ...}]}),
	//    never treating arbitrary child slices directly as listName.
	var out []taggedMap
	for k, child := range v {
		cleanKey := stripModulePrefix(k)
		switch cv := child.(type) {
		case map[string]any:
			out = append(out, extractListObjectsFromMap(cv, listName, keyLeaf, inheritedTag, inheritedAncestors)...)
		case []any:
			for _, elem := range cv {
				em, ok := elem.(map[string]any)
				if !ok {
					continue
				}
				childTag := inheritedTag
				childAncestors := cloneStringMap(inheritedAncestors)
				ancVal := firstNonEmpty(jsonString(em, ancestorKeyLeaf(cleanKey)), jsonString(em, "name"))
				if ancVal != "" && cleanKey != "" {
					if childAncestors == nil {
						childAncestors = make(map[string]string)
					}
					childAncestors[cleanKey] = ancVal
					if childTag == "" {
						if cleanKey == "network-instance" {
							childTag = "ni: " + ancVal
						} else {
							childTag = cleanKey + ": " + ancVal
						}
					}
				}
				out = append(out, extractListObjectsFromMap(em, listName, keyLeaf, childTag, childAncestors)...)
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
	case json.Number:
		return val.String()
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
	case json.Number:
		if i, err := val.Int64(); err == nil {
			return int(i)
		}
		if f, err := val.Float64(); err == nil {
			return int(f)
		}
		return 0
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

func extractBoundAncestors(p *gnmi.Path) map[string]string {
	if p == nil || len(p.GetElem()) <= 1 {
		return nil
	}
	out := make(map[string]string)
	elems := p.GetElem()
	for i := 0; i < len(elems)-1; i++ {
		name := stripModulePrefix(elems[i].GetName())
		for _, v := range elems[i].GetKey() {
			if v != "" && v != "*" {
				out[name] = v
				break
			}
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func ancestorKeysFromElems(elems []*gnmi.PathElem, terminalList string) map[string]string {
	if len(elems) == 0 {
		return nil
	}
	var out map[string]string
	for _, e := range elems {
		name := stripModulePrefix(e.GetName())
		if name == terminalList {
			break
		}
		for _, v := range e.GetKey() {
			if v != "" && v != "*" {
				if out == nil {
					out = make(map[string]string)
				}
				out[name] = v
				break
			}
		}
	}
	return out
}

func matchesBoundScope(itemAncestors, boundScope map[string]string) bool {
	if len(boundScope) == 0 {
		return true
	}
	for k, want := range boundScope {
		if got := itemAncestors[k]; got != "" && got != want {
			return false
		}
	}
	return true
}

func cloneStringMap(m map[string]string) map[string]string {
	if len(m) == 0 {
		return nil
	}
	cp := make(map[string]string, len(m))
	for k, v := range m {
		cp[k] = v
	}
	return cp
}

func mergeStringMaps(base, overlay map[string]string) map[string]string {
	if len(base) == 0 && len(overlay) == 0 {
		return nil
	}
	out := make(map[string]string, len(base)+len(overlay))
	for k, v := range base {
		out[k] = v
	}
	for k, v := range overlay {
		if v != "" {
			out[k] = v
		}
	}
	return out
}

func tagFromAncestors(ancestorParts []string, ancestors map[string]string) string {
	for _, seg := range ancestorParts {
		if val := ancestors[seg]; val != "" {
			if seg == "network-instance" {
				return "ni: " + val
			}
			return seg + ": " + val
		}
	}
	return ""
}

func buildConcreteItemPath(parentParts []string, ancestors map[string]string, listName, keyLeaf, keyVal string, item map[string]any) string {
	if len(parentParts) == 0 || keyVal == "" {
		return ""
	}
	elems := make([]*gnmi.PathElem, 0, len(parentParts))
	for i, seg := range parentParts {
		seg = stripModulePrefix(seg)
		elem := &gnmi.PathElem{Name: seg}
		if i < len(parentParts)-1 {
			if ancVal := ancestors[seg]; ancVal != "" {
				elem.Key = map[string]string{ancestorKeyLeaf(seg): ancVal}
			}
		} else {
			keys := map[string]string{keyLeaf: keyVal}
			if secKeys, ok := listSecondaryKeys[listName]; ok && item != nil {
				for sk := range secKeys {
					if sv := stripModulePrefix(jsonString(item, sk)); sv != "" {
						keys[sk] = sv
					}
				}
			}
			elem.Key = keys
		}
		elems = append(elems, elem)
	}
	return formatGNMIPath(elems)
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
	for i, c := range in {
		out[i] = c
		if len(c.PreviewLines) > 0 {
			out[i].PreviewLines = append([]string(nil), c.PreviewLines...)
		}
	}
	return out
}
