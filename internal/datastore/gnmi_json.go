package datastore

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"github.com/openconfig/gnmi/proto/gnmi"
)

// unwrapTargetObject extracts the JSON object representing targetName (and optional reqKeys)
// from a gNMI Get update payload without recursively descending into unrelated child lists.
func unwrapTargetObject(raw any, targetName string, reqKeys map[string]string) (map[string]any, bool) {
	pickFromSlice := func(sl []any) (map[string]any, bool) {
		var first map[string]any
		for _, item := range sl {
			im, ok := item.(map[string]any)
			if !ok {
				continue
			}
			if first == nil {
				first = im
			}
			if len(reqKeys) > 0 && objectMatchesKeys(im, reqKeys) {
				return im, true
			}
		}
		if first != nil {
			return first, true
		}
		return nil, false
	}

	switch x := raw.(type) {
	case map[string]any:
		// Unwrap single-key envelope matching targetName:
		// e.g. {"srl_nokia-bgp:bgp": {...}} or {"srl_nokia-interfaces:interface": [{...}]}.
		if len(x) == 1 && targetName != "" {
			if inner, found := findField(x, targetName); found {
				switch iv := inner.(type) {
				case map[string]any:
					return iv, true
				case []any:
					return pickFromSlice(iv)
				}
			}
		}
		return x, true
	case []any:
		return pickFromSlice(x)
	default:
		return nil, false
	}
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

