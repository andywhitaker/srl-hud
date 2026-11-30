package schema

import (
	"strings"

	"github.com/openconfig/goyang/pkg/yang"

	"srl-hud/internal/model"
)

// extractLeafRefRawPath extracts the YANG leafref XPath expression from a YangType,
// traversing typedef chains and union members if necessary.
func extractLeafRefRawPath(t *yang.YangType) string {
	if t == nil {
		return ""
	}
	return extractLeafRefRawPathVisited(t, make(map[*yang.YangType]bool))
}

func extractLeafRefRawPathVisited(t *yang.YangType, visited map[*yang.YangType]bool) string {
	if t == nil || visited[t] {
		return ""
	}
	visited[t] = true

	if t.Kind == yang.Yleafref && strings.TrimSpace(t.Path) != "" {
		return normalizeWhitespace(t.Path)
	}
	if t.Root != nil && t.Root != t {
		if p := extractLeafRefRawPathVisited(t.Root, visited); p != "" {
			return p
		}
	}
	for _, member := range t.Type {
		if p := extractLeafRefRawPathVisited(member, visited); p != "" {
			return p
		}
	}
	return ""
}

// resolveLeafRefPath resolves an absolute or relative YANG leafref XPath expression
// relative to nodePath (the normalized YANG data path of the leaf declaring the leafref).
//
// It strips XPath predicates ("[...]", including predicates containing nested "/" or quotes),
// removes YANG module prefixes ("prefix:name" -> "name"), resolves "." and ".." segments
// against nodePath per RFC 7950 §9.9.2, and returns a normalized path such as
// "/routing-policy/policy/name" or "/network-instance/protocols/bgp/group/group-name".
func resolveLeafRefPath(nodePath, rawPath string) string {
	raw := normalizeWhitespace(rawPath)
	if raw == "" {
		return ""
	}

	// Strip all [...] predicate blocks BEFORE splitting on "/", because predicates
	// frequently contain nested XPaths such as:
	//   /srl_nokia-if:interface[srl_nokia-if:name=current()/../interface]/srl_nokia-if:subinterface/srl_nokia-if:index
	cleaned := stripXPathPredicates(raw)
	cleaned = strings.TrimSpace(cleaned)
	if cleaned == "" {
		return ""
	}

	// Unwrap leading deref(...) if present (rare YANG XPath extension).
	// For "deref(a/b)/c", strip predicates already ran; if the whole leading segment is deref(...),
	// keep whatever follows if resolvable, otherwise skip the wrapper.
	if strings.HasPrefix(cleaned, "deref(") {
		if idx := strings.IndexByte(cleaned, ')'); idx >= 0 {
			inner := strings.TrimSpace(cleaned[len("deref("):idx])
			rest := strings.TrimSpace(cleaned[idx+1:])
			if inner != "" {
				cleaned = inner + rest
			}
		}
	}

	var segs []string
	if strings.HasPrefix(cleaned, "/") {
		// Absolute path.
		segs = nil
	} else {
		// Relative path: RFC 7950 §9.9.2 evaluates relative paths starting from the leaf node itself.
		normNode := model.NormalizePath(nodePath)
		if normNode != "/" {
			segs = strings.Split(strings.TrimPrefix(normNode, "/"), "/")
		}
	}

	parts := strings.Split(cleaned, "/")
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part == "" || part == "." {
			continue
		}
		if part == ".." {
			if len(segs) > 0 {
				segs = segs[:len(segs)-1]
			}
			continue
		}
		// Strip optional YANG module prefix (e.g. "srl-rpol:routing-policy" -> "routing-policy").
		if idx := strings.LastIndex(part, ":"); idx >= 0 && idx < len(part)-1 {
			part = strings.TrimSpace(part[idx+1:])
		}
		if part == "" || part == "." {
			continue
		}
		segs = append(segs, part)
	}

	if len(segs) == 0 {
		return ""
	}
	return "/" + strings.Join(segs, "/")
}

// stripXPathPredicates removes all bracketed XPath predicates ("[...]") while respecting
// nested brackets and single/double-quoted string literals.
func stripXPathPredicates(expr string) string {
	var b strings.Builder
	b.Grow(len(expr))

	depth := 0
	var quote byte
	for i := 0; i < len(expr); i++ {
		ch := expr[i]
		if quote != 0 {
			if ch == quote {
				quote = 0
			}
			if depth == 0 {
				b.WriteByte(ch)
			}
			continue
		}
		if ch == '\'' || ch == '"' {
			quote = ch
			if depth == 0 {
				b.WriteByte(ch)
			}
			continue
		}
		if ch == '[' {
			depth++
			continue
		}
		if ch == ']' {
			if depth > 0 {
				depth--
			}
			continue
		}
		if depth == 0 {
			b.WriteByte(ch)
		}
	}
	return b.String()
}

// normalizeWhitespace trims leading/trailing whitespace and collapses internal runs
// of whitespace/newlines into single spaces.
func normalizeWhitespace(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	return strings.Join(strings.Fields(s), " ")
}

// srLinuxRefTypedefs maps well-known Nokia SR Linux reference typedef local names
// (which are modeled as string typedefs rather than formal YANG leafrefs in SR Linux 25/26+)
// to their canonical normalized target schema paths.
var srLinuxRefTypedefs = map[string]string{
	"network-instance-subintf-name": "/interface/subinterface/name",
	"subinterface-all":              "/interface/subinterface/name",
	"subinterface-name":             "/interface/subinterface/name",
	"subinterface-no-mgmt":          "/interface/subinterface/name",
	"subinterface-eth-lag":          "/interface/subinterface/name",
	"subinterface-multicast":        "/interface/subinterface/name",
	"interface-all":                 "/interface/name",
	"interface-name":                "/interface/name",
	"network-instance-vxlan-if-ref": "/tunnel-interface/vxlan-interface/name",
}

// inferSemanticLeafRef resolves SR Linux reference typedefs (such as
// srl_nokia-netinst:network-instance-subintf-name on /network-instance/interface/name
// or srl_nokia-comm:subinterface-all on protocol interfaces) to their canonical target path
// when the target exists in nodes and is not a self-reference.
func inferSemanticLeafRef(nodePath, declaredType string, yt *yang.YangType, nodes map[string]*model.SchemaNode) string {
	candidates := collectTypeNames(declaredType, yt)
	for _, name := range candidates {
		local := stripModulePrefix(name)
		target, ok := srLinuxRefTypedefs[local]
		if !ok {
			continue
		}
		if target == nodePath {
			// Avoid self-referential targets (e.g. /interface/name uses interface-all).
			continue
		}
		if _, exists := nodes[target]; exists {
			return target
		}
	}
	return ""
}

// collectTypeNames gathers declared and resolved typedef names (including union members
// and base typedef chains) in priority order.
func collectTypeNames(declaredType string, yt *yang.YangType) []string {
	var out []string
	seen := make(map[string]bool)
	add := func(name string) {
		name = strings.TrimSpace(name)
		if name != "" && !seen[name] {
			seen[name] = true
			out = append(out, name)
		}
	}

	add(declaredType)

	var walk func(t *yang.YangType, visited map[*yang.YangType]bool)
	walk = func(t *yang.YangType, visited map[*yang.YangType]bool) {
		if t == nil || visited[t] {
			return
		}
		visited[t] = true
		add(t.Name)
		if t.Base != nil {
			add(t.Base.Name)
		}
		if t.Root != nil && t.Root != t {
			walk(t.Root, visited)
		}
		for _, m := range t.Type {
			walk(m, visited)
		}
	}
	walk(yt, make(map[*yang.YangType]bool))
	return out
}

func stripModulePrefix(name string) string {
	if idx := strings.LastIndex(name, ":"); idx >= 0 && idx < len(name)-1 {
		return name[idx+1:]
	}
	return name
}
