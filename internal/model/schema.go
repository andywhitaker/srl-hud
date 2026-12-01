package model

import (
	"strings"
	"time"
)

// NodeKind classifies the YANG statement kind of a SchemaNode.
type NodeKind string

const (
	NodeKindContainer NodeKind = "container"
	NodeKindList      NodeKind = "list"
	NodeKindLeaf      NodeKind = "leaf"
	NodeKindLeafList  NodeKind = "leaf-list"
	NodeKindChoice    NodeKind = "choice"
	NodeKindCase      NodeKind = "case"
)

// SchemaNode represents a single compiled YANG schema node indexed by its
// normalized path (without list key values, e.g. "/network-instance/interface/name").
type SchemaNode struct {
	// Path is the normalized YANG path without list key values or module prefixes,
	// e.g. "/network-instance/interface/name".
	Path string

	// Name is the local YANG identifier, e.g. "name".
	Name string

	// Module is the defining YANG module name, e.g. "srl_nokia-network-instance".
	Module string

	// Kind is the YANG statement kind (container, list, leaf, leaf-list, choice, case).
	Kind NodeKind

	// Description is the YANG description text.
	Description string

	// DataType is the resolved or declared YANG type name (e.g. "string", "uint16",
	// "enumeration", "leafref", "srl_nokia-comm:ip-prefix").
	DataType string

	// Enums lists allowed enum identifiers when DataType is an enumeration or union thereof.
	Enums []string

	// EnumIfFeatures maps specific enum, bit, or identity values in Enums to their
	// YANG if-feature boolean expressions when those individual values are feature-gated.
	EnumIfFeatures map[string][]string

	// IfFeatures holds YANG if-feature boolean expressions (RFC 7950 §7.20.2) that must
	// evaluate to true for this node to exist on the running device, including expressions
	// inherited from enclosing containers, lists, choices, cases, uses, and augments.
	IfFeatures []string

	// CustomModule is true when this node was loaded from a custom/on-box model directory
	// (e.g. /etc/opt/srlinux/models) rather than /opt/srlinux/models, so fallback config.json
	// module lists never hide newly installed NDK extension schemas before a config save.
	CustomModule bool

	// Range holds any numeric/length range constraint expression (e.g. "1..65535").
	Range string

	// Patterns lists regex pattern constraints declared on the type.
	Patterns []string

	// Default holds the YANG default value, if explicitly declared.
	Default string

	// Units holds the YANG units string (e.g. "seconds", "bytes", "octets").
	Units string

	// Config is true for configuration (read-write) nodes and false for state (read-only) nodes.
	Config bool

	// Mandatory is true when the YANG leaf/choice is declared mandatory true.
	Mandatory bool

	// Presence holds the presence description string for presence containers.
	Presence string

	// Must holds YANG must XPath constraint expressions.
	Must []string

	// When holds YANG when XPath conditional expressions.
	When []string

	// Keys lists key leaf names for list nodes (e.g. ["name"] or ["ip-prefix", "mask-length-range"]).
	Keys []string

	// LeafRefTarget is the normalized target YANG path for leafref nodes
	// (e.g. "/interface/subinterface/name" or "/routing-policy/policy/name").
	LeafRefTarget string

	// LeafRefRawPath holds the original unnormalized XPath from the YANG leafref statement.
	LeafRefRawPath string

	// Children holds normalized YANG paths of direct child nodes.
	Children []string
}

// IsList reports whether the node is a YANG list.
func (n *SchemaNode) IsList() bool {
	return n != nil && n.Kind == NodeKindList
}

// IsContainer reports whether the node is a YANG container.
func (n *SchemaNode) IsContainer() bool {
	return n != nil && n.Kind == NodeKindContainer
}

// IsLeaf reports whether the node is a YANG leaf or leaf-list.
func (n *SchemaNode) IsLeaf() bool {
	return n != nil && (n.Kind == NodeKindLeaf || n.Kind == NodeKindLeafList)
}

// IsLeafRef reports whether the node references another YANG path via leafref.
func (n *SchemaNode) IsLeafRef() bool {
	return n != nil && n.LeafRefTarget != ""
}

// IsState reports whether the node is operational state (config false).
func (n *SchemaNode) IsState() bool {
	return n != nil && !n.Config
}

// SchemaStats summarizes a loaded YANG SchemaIndex.
type SchemaStats struct {
	TotalNodes         int
	FilteredOut        int
	Modules            int
	Lists              int
	Leaves             int
	LeafRefs           int
	SourceDirs         []string
	LoadDuration       time.Duration
	Warnings           int
	CapabilitiesSource string
	EnabledFeatures    int
}

// DeviceCapabilities captures the active YANG modules and enabled YANG features
// reported by a running SR Linux device (from gNMI /system/features + Capabilities/yang-library
// or on-box /etc/opt/srlinux/config.json _preamble).
type DeviceCapabilities struct {
	// ActiveModules is the set of YANG module names loaded on the running device.
	// Nil/empty disables module-level filtering.
	ActiveModules map[string]bool

	// EnabledFeatures is the set of enabled YANG feature names (unprefixed, e.g. "evpn",
	// "trident3", "platform-7220-d2"). Nil disables if-feature filtering.
	EnabledFeatures map[string]bool

	// AllowUnlistedCustomModules keeps nodes marked CustomModule=true visible even when
	// ActiveModules does not list their module (e.g. when capabilities come from an older
	// saved /etc/opt/srlinux/config.json before a newly installed NDK app was saved).
	AllowUnlistedCustomModules bool

	// Source describes where capabilities were discovered (e.g. "gnmi", "/etc/opt/srlinux/config.json").
	Source string
}

// CapabilityFilterable is an optional interface implemented by SchemaIndex implementations
// that support dynamic device-capability filtering (active modules + YANG if-feature).
type CapabilityFilterable interface {
	ApplyCapabilities(caps *DeviceCapabilities)
}

// SchemaIndex provides read-only lookup over compiled SR Linux YANG models.
type SchemaIndex interface {
	// Lookup retrieves the SchemaNode at the given normalized YANG path.
	Lookup(path string) (*SchemaNode, bool)

	// Children returns the direct child SchemaNodes under the given normalized YANG path.
	Children(path string) []*SchemaNode

	// ResolveLeafRef returns the target SchemaNode referenced by node.LeafRefTarget.
	ResolveLeafRef(node *SchemaNode) (*SchemaNode, bool)

	// Search performs fast local fuzzy/substring search across indexed YANG paths and descriptions,
	// returning up to limit best-matching SchemaNodes.
	Search(query string, limit int) []*SchemaNode

	// Stats returns summary metadata about the indexed YANG schema.
	Stats() SchemaStats
}

// NormalizePath canonicalizes a YANG schema path to have a single leading slash,
// no duplicate slashes, and no trailing slash (except for root "/").
func NormalizePath(p string) string {
	p = strings.TrimSpace(p)
	if p == "" || p == "/" {
		return "/"
	}
	parts := strings.Split(p, "/")
	clean := make([]string, 0, len(parts))
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		// Strip optional module prefix (e.g. "srl_nokia-interfaces:interface" -> "interface").
		if idx := strings.LastIndex(part, ":"); idx >= 0 && idx < len(part)-1 {
			part = part[idx+1:]
		}
		clean = append(clean, part)
	}
	if len(clean) == 0 {
		return "/"
	}
	return "/" + strings.Join(clean, "/")
}

// defaultListPrimaryKeys maps standard SR Linux YANG list names to their primary key leaf name
// when a compiled SchemaIndex is unavailable or lacks a given subtree.
var defaultListPrimaryKeys = map[string]string{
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

// DefaultListPrimaryKey returns the standard SR Linux YANG primary key leaf name
// for a known list segment (e.g. "subinterface" -> "index", "group" -> "group-name").
func DefaultListPrimaryKey(listName string) (string, bool) {
	k, ok := defaultListPrimaryKeys[listName]
	return k, ok
}
