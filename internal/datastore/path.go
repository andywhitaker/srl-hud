package datastore

import (
	"fmt"
	"net/netip"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/openconfig/gnmi/proto/gnmi"
)

// listPrimaryKey maps common SR Linux YANG list names to their primary key leaf name.
// Used when converting concrete CLI paths (without explicit [key=val] brackets) into gNMI paths.
var listPrimaryKey = map[string]string{
	"interface":         "name",
	"subinterface":      "index",
	"address":           "ip-prefix",
	"network-instance":  "name",
	"instance":          "name",
	"group":             "group-name",
	"neighbor":          "peer-address",
	"afi-safi":          "afi-safi-name",
	"policy":            "name",
	"statement":         "name",
	"prefix-set":        "name",
	"prefix":            "ip-prefix",
	"community-set":     "name",
	"as-path-set":       "name",
	"tag-set":           "name",
	"route":             "prefix",
	"next-hop-group":    "name",
	"next-hop":          "index",
	"acl-filter":        "name",
	"ipv4-filter":       "name",
	"ipv6-filter":       "name",
	"entry":             "sequence-id",
	"grpc-server":       "name",
	"tls-profile":       "name",
	"profile":           "name",
	"server-profile":    "name",
	"client-profile":    "name",
	"user":              "username",
	"role":              "rolename",
	"tunnel-interface":  "name",
	"vxlan-interface":   "index",
	"bgp-vpn-instance":  "id",
	"bgp-evpn-instance": "id",
	"area":              "area-id",
	"vrrp-group":        "virtual-router-id",
	"application":       "name",
	"component":         "name",
	"card":              "slot-id",
	"mda":               "slot-id",
	"port":              "port-id",
	"peer":              "address",
	"server":            "address",
}

// listSecondaryKeys maps multi-key SR Linux lists to their secondary named key leaves.
var listSecondaryKeys = map[string]map[string]bool{
	"prefix": {
		"mask-length-range": true,
	},
	"acl-filter": {
		"type": true,
	},
}

// knownAncestorsWithWildcard defines normalized ancestor list segments that should carry
// wildcard keys when building generic leafref target queries.
var knownListNodes = map[string]string{
	"interface":        "name",
	"subinterface":     "index",
	"network-instance": "name",
	"policy":           "name",
	"prefix-set":       "name",
	"group":            "group-name",
	"neighbor":         "peer-address",
	"acl-filter":       "name",
	"ipv4-filter":      "name",
	"ipv6-filter":      "name",
	"tunnel-interface": "name",
	"vxlan-interface":  "index",
	"instance":         "name",
	"area":             "area-id",
	"statement":        "name",
}

var (
	ethHeadRe    = regexp.MustCompile(`^(?:ethernet|eth)-\d+$`)
	digitOrSubRe = regexp.MustCompile(`^\d+(?:\.\d+)?$`)
)

// parseGNMIPath converts a concrete path string into a *gnmi.Path.
// Supported input formats:
//  1. gNMI bracket format: "/interface[name=ethernet-1/1]/oper-state"
//  2. Space-delimited SR Linux CLI path: "/interface ethernet-1/1 subinterface 0 ipv4 admin-state"
//  3. Slash-delimited concrete CLI path: "/interface/ethernet-1/1/admin-state" or
//     "/network-instance/default/protocols/bgp/autonomous-system"
func parseGNMIPath(raw string) (*gnmi.Path, error) {
	s := strings.TrimSpace(raw)
	if s == "" || s == "/" {
		return nil, fmt.Errorf("empty gNMI path")
	}

	// Format 1: Explicit gNMI bracket key syntax (contains '[' and '=' and ']').
	if strings.Contains(s, "[") && strings.Contains(s, "=") && strings.Contains(s, "]") {
		return parseBracketGNMIPath(s)
	}

	// Format 2: Space-delimited SR Linux CLI path (e.g. from parser.ClickedTarget.ReconstructedPath).
	if strings.ContainsAny(s, " \t") {
		s = strings.TrimPrefix(s, "/")
		tokens := splitCLITokens(s)
		if len(tokens) == 0 {
			return nil, fmt.Errorf("empty CLI path %q", raw)
		}
		return cliTokensToGNMIPath(tokens), nil
	}

	// Format 3: Slash-delimited path (may include list keys like /interface/ethernet-1/1/admin-state).
	rawParts := strings.Split(strings.Trim(s, "/"), "/")
	var parts []string
	for _, p := range rawParts {
		if p != "" {
			parts = append(parts, p)
		}
	}
	if len(parts) == 0 {
		return nil, fmt.Errorf("empty gNMI path %q", raw)
	}
	parts = recombineSlashedKeys(parts)
	return cliTokensToGNMIPath(parts), nil
}

// parseBracketGNMIPath parses paths like "/interface[name=ethernet-1/1]/subinterface[index=0]/oper-state",
// preserving '/' inside "[...]" key predicates.
func parseBracketGNMIPath(s string) (*gnmi.Path, error) {
	segments := splitOutsideBrackets(s, '/')
	elems := make([]*gnmi.PathElem, 0, len(segments))
	for _, seg := range segments {
		seg = strings.TrimSpace(seg)
		if seg == "" {
			continue
		}
		elem, err := parsePathElem(seg)
		if err != nil {
			return nil, err
		}
		elems = append(elems, elem)
	}
	if len(elems) == 0 {
		return nil, fmt.Errorf("invalid gNMI path %q", s)
	}
	return &gnmi.Path{Elem: elems}, nil
}

func parsePathElem(seg string) (*gnmi.PathElem, error) {
	idx := strings.IndexByte(seg, '[')
	if idx < 0 {
		return &gnmi.PathElem{Name: stripModulePrefix(seg)}, nil
	}
	name := stripModulePrefix(strings.TrimSpace(seg[:idx]))
	if name == "" {
		return nil, fmt.Errorf("empty element name in path segment %q", seg)
	}
	keys := make(map[string]string)
	rest := seg[idx:]
	for len(rest) > 0 {
		if rest[0] != '[' {
			return nil, fmt.Errorf("unexpected syntax in path segment %q", seg)
		}
		end := strings.IndexByte(rest, ']')
		if end < 0 {
			return nil, fmt.Errorf("unclosed '[' in path segment %q", seg)
		}
		inner := rest[1:end]
		eq := strings.IndexByte(inner, '=')
		if eq <= 0 {
			return nil, fmt.Errorf("invalid key predicate %q in path segment %q", inner, seg)
		}
		k := strings.TrimSpace(inner[:eq])
		v := strings.TrimSpace(inner[eq+1:])
		v = strings.Trim(v, `"'`)
		keys[k] = v
		rest = rest[end+1:]
	}
	return &gnmi.PathElem{Name: name, Key: keys}, nil
}

func splitOutsideBrackets(s string, sep byte) []string {
	var parts []string
	depth := 0
	start := 0
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '[':
			depth++
		case ']':
			if depth > 0 {
				depth--
			}
		case sep:
			if depth == 0 {
				parts = append(parts, s[start:i])
				start = i + 1
			}
		}
	}
	parts = append(parts, s[start:])
	return parts
}

func splitCLITokens(s string) []string {
	var out []string
	i := 0
	n := len(s)
	for i < n {
		for i < n && (s[i] == ' ' || s[i] == '\t') {
			i++
		}
		if i >= n {
			break
		}
		if s[i] == '"' || s[i] == '\'' {
			q := s[i]
			i++
			start := i
			for i < n && s[i] != q {
				i++
			}
			out = append(out, s[start:i])
			if i < n {
				i++
			}
			continue
		}
		start := i
		for i < n && s[i] != ' ' && s[i] != '\t' {
			i++
		}
		tok := s[start:i]
		if tok != "/" {
			out = append(out, tok)
		}
	}
	return out
}

// recombineSlashedKeys repairs SR Linux keys that contain '/' after splitting a
// slash-delimited CLI path on '/':
//   - "ethernet-1", "1" -> "ethernet-1/1" (and optional breakout "/1" -> "ethernet-1/1/1")
//   - "ethernet-1", "1.0" -> "ethernet-1/1.0"
//   - "10.0.1.1", "31" (after "address" or "prefix" or "route") -> "10.0.1.1/31"
func recombineSlashedKeys(parts []string) []string {
	out := make([]string, 0, len(parts))
	for i := 0; i < len(parts); i++ {
		cur := parts[i]
		prev := ""
		if len(out) > 0 {
			prev = out[len(out)-1]
		}

		// Recombine ethernet-1/1, ethernet-1/1.0, ethernet-1/1/1.
		if ethHeadRe.MatchString(cur) && i+1 < len(parts) && digitOrSubRe.MatchString(parts[i+1]) {
			combined := cur + "/" + parts[i+1]
			i++
			// Optional breakout port (e.g. ethernet-1/1/1 or ethernet-1/1/1.0) when not followed by
			// another known container/leaf keyword.
			if !strings.Contains(combined, ".") && i+1 < len(parts) && digitOrSubRe.MatchString(parts[i+1]) {
				combined += "/" + parts[i+1]
				i++
			}
			out = append(out, combined)
			continue
		}

		// Recombine IP/CIDR prefixes after address/prefix/route list nodes.
		if (prev == "address" || prev == "prefix" || prev == "route") && i+1 < len(parts) && isDigits(parts[i+1]) {
			candidate := cur + "/" + parts[i+1]
			if _, err := netip.ParsePrefix(candidate); err == nil {
				out = append(out, candidate)
				i++
				continue
			}
		}

		out = append(out, cur)
	}
	return out
}

// cliTokensToGNMIPath converts concrete SR Linux CLI tokens (where list keys follow their
// list name positionally) into gNMI PathElems with populated Key maps.
func cliTokensToGNMIPath(tokens []string) *gnmi.Path {
	elems := make([]*gnmi.PathElem, 0, len(tokens))
	for i := 0; i < len(tokens); i++ {
		name := stripModulePrefix(tokens[i])
		elem := &gnmi.PathElem{Name: name}

		if keyName, isList := listPrimaryKey[name]; isList && i+1 < len(tokens) {
			next := tokens[i+1]
			// Only consume next token as a list key if it is not itself a known child
			// keyword that indicates an already-normalized schema path.
			if !isObviousChildContainer(name, next) {
				elem.Key = map[string]string{keyName: next}
				i++

				// Consume named secondary keys for multi-key lists (e.g. "mask-length-range 24..31").
				if sec, hasSec := listSecondaryKeys[name]; hasSec {
					for i+2 < len(tokens) && sec[tokens[i+1]] {
						elem.Key[tokens[i+1]] = tokens[i+2]
						i += 2
					}
				}
			}
		}

		elems = append(elems, elem)
	}
	return &gnmi.Path{Elem: elems}
}

// isObviousChildContainer prevents misinterpreting an unkeyed schema path like
// "/interface/subinterface" or "/routing-policy/policy/statement" as having key="subinterface".
func isObviousChildContainer(listName, next string) bool {
	switch listName {
	case "interface":
		return next == "subinterface" || next == "ethernet" || next == "statistics" ||
			next == "transceiver" || next == "lag" || next == "sflow" || next == "oper-state" || next == "admin-state"
	case "subinterface":
		return next == "ipv4" || next == "ipv6" || next == "vlan" || next == "statistics" || next == "oper-state" || next == "admin-state"
	case "network-instance":
		return next == "protocols" || next == "interface" || next == "static-routes" || next == "route-table" || next == "oper-state"
	case "policy":
		return next == "statement" || next == "default-action"
	case "statement":
		return next == "match" || next == "action"
	case "prefix-set":
		return next == "prefix"
	case "group":
		return next == "afi-safi" || next == "timers" || next == "transport" || next == "import-policy" || next == "export-policy"
	case "neighbor":
		return next == "afi-safi" || next == "timers" || next == "transport" || next == "peer-group"
	case "profile":
		return next == "key" || next == "certificate" || next == "authenticate-client"
	case "acl-filter":
		return next == "entry" || next == "type" || next == "description" || next == "statistics-per-entry"
	}
	return false
}

func isDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// stripModulePrefix removes a YANG module prefix from a JSON_IETF or path key
// or identityref value (e.g. "srl_nokia-interfaces:interface" -> "interface",
// "srl_nokia-common:ipv6-unicast" -> "ipv6-unicast"), while leaving IPv6 addresses
// ("2001:db8::1") and BGP communities ("65000:100") untouched.
func stripModulePrefix(s string) string {
	idx := strings.IndexByte(s, ':')
	if idx <= 0 || idx >= len(s)-1 {
		return s
	}
	// Do not touch strings with multiple colons (IPv6 addresses, MACs, timestamps).
	if strings.IndexByte(s[idx+1:], ':') >= 0 {
		return s
	}
	prefix := s[:idx]
	// YANG module names must start with an ASCII letter or underscore and contain only
	// letters, digits, hyphens, or underscores (excludes numeric ASN communities like "65000:100").
	if !((prefix[0] >= 'a' && prefix[0] <= 'z') || (prefix[0] >= 'A' && prefix[0] <= 'Z') || prefix[0] == '_') {
		return s
	}
	for i := 1; i < len(prefix); i++ {
		c := prefix[i]
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_') {
			return s
		}
	}
	return s[idx+1:]
}

// buildScopedParentPath constructs a gNMI path for a normalized list path
// (e.g. "/network-instance/protocols/bgp/group"), binding concrete ancestor list keys
// from scopeKeys when provided (e.g. scopeKeys["network-instance"] = "vrf-cust" ->
// /network-instance[name=vrf-cust]/protocols/bgp/group) and falling back to wildcard "*"
// for unscoped ancestor list segments. The terminal list segment itself is left unkeyed
// so SR Linux gNMI returns all entries in that list.
func buildScopedParentPath(parentPathStr string, scopeKeys map[string]string) *gnmi.Path {
	trimmed := strings.Trim(parentPathStr, "/")
	if trimmed == "" {
		return &gnmi.Path{}
	}
	parts := strings.Split(trimmed, "/")
	elems := make([]*gnmi.PathElem, 0, len(parts))
	for i, p := range parts {
		p = stripModulePrefix(p)
		elem := &gnmi.PathElem{Name: p}
		// Add concrete scope key or wildcard key on ancestor list nodes only
		// (excluding the terminal list itself).
		if i < len(parts)-1 {
			if scopeVal := strings.TrimSpace(scopeKeys[p]); scopeVal != "" {
				elem.Key = map[string]string{ancestorKeyLeaf(p): scopeVal}
			} else if keyLeaf, ok := knownListNodes[p]; ok {
				elem.Key = map[string]string{keyLeaf: "*"}
			}
		}
		elems = append(elems, elem)
	}
	return &gnmi.Path{Elem: elems}
}

func ancestorKeyLeaf(listName string) string {
	if k, ok := knownListNodes[listName]; ok {
		return k
	}
	if k, ok := listPrimaryKey[listName]; ok {
		return k
	}
	return "name"
}

// buildWildcardParentPath constructs a gNMI path for a normalized list path
// (e.g. "/network-instance/protocols/bgp/group" -> /network-instance[name=*]/protocols/bgp/group)
// so SR Linux gNMI returns entries across all ancestor instances.
func buildWildcardParentPath(normParentPath string) *gnmi.Path {
	return buildScopedParentPath(normParentPath, nil)
}

// formatGNMIPath renders a slice of gNMI PathElems into canonical bracket syntax,
// e.g. "/network-instance[name=vrf-cust]/protocols/bgp/group[group-name=CUST-PEERS]".
func formatGNMIPath(elems []*gnmi.PathElem) string {
	if len(elems) == 0 {
		return ""
	}
	var b strings.Builder
	for _, e := range elems {
		name := stripModulePrefix(e.GetName())
		if name == "" {
			continue
		}
		b.WriteByte('/')
		b.WriteString(name)
		if len(e.GetKey()) > 0 {
			keys := make([]string, 0, len(e.GetKey()))
			for k := range e.GetKey() {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			for _, k := range keys {
				b.WriteByte('[')
				b.WriteString(k)
				b.WriteByte('=')
				b.WriteString(e.GetKey()[k])
				b.WriteByte(']')
			}
		}
	}
	return b.String()
}

// naturalLess compares two strings using natural numeric ordering so that
// "ethernet-1/2" sorts before "ethernet-1/10" and "lo0" before "lo10".
func naturalLess(a, b string) bool {
	ia, ib := 0, 0
	for ia < len(a) && ib < len(b) {
		da := a[ia] >= '0' && a[ia] <= '9'
		db := b[ib] >= '0' && b[ib] <= '9'
		if da && db {
			ja := ia
			for ja < len(a) && a[ja] >= '0' && a[ja] <= '9' {
				ja++
			}
			jb := ib
			for jb < len(b) && b[jb] >= '0' && b[jb] <= '9' {
				jb++
			}
			na, errA := strconv.ParseUint(a[ia:ja], 10, 64)
			nb, errB := strconv.ParseUint(b[ib:jb], 10, 64)
			if errA == nil && errB == nil && na != nb {
				return na < nb
			}
			if a[ia:ja] != b[ib:jb] {
				return a[ia:ja] < b[ib:jb]
			}
			ia, ib = ja, jb
			continue
		}
		if a[ia] != b[ib] {
			return a[ia] < b[ib]
		}
		ia++
		ib++
	}
	return len(a) < len(b)
}
