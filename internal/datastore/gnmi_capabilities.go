package datastore

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/openconfig/gnmi/proto/gnmi"

	"srl-hud/internal/model"
)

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
	if len(reqElems) > 0 {
		lastElem := reqElems[len(reqElems)-1]
		targetName = stripModulePrefix(lastElem.GetName())
		reqKeys = lastElem.GetKey()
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

			// Unwrap exact target object without recursively descending into child lists
			// (SR Linux omits the requested key leaf from keyed Get JSON bodies, so recursing
			// with extractListObjects would falsely match child lists like network-instance/interface).
			if obj, ok := unwrapTargetObject(raw, targetName, reqKeys); ok {
				addKeysFromMap(obj)
				for k, v := range reqKeys {
					if v != "" && v != "*" {
						if clean := stripModulePrefix(strings.TrimSpace(k)); clean != "" {
							out[clean] = true
						}
					}
				}
			}
		}
	}
	return out
}

