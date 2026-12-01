package model

import (
	"context"
	"time"
)

// InterfaceInfo summarizes a top-level SR Linux interface and its subinterfaces.
type InterfaceInfo struct {
	Name          string
	AdminState    string
	OperState     string
	Description   string
	MTU           int
	Speed         string
	Subinterfaces []SubinterfaceInfo
}

// SubinterfaceInfo summarizes an SR Linux subinterface (e.g. ethernet-1/1.0).
type SubinterfaceInfo struct {
	// InterfaceName is the parent interface name (e.g. "ethernet-1/1").
	InterfaceName string

	// Index is the numeric subinterface index (e.g. 0).
	Index uint32

	// Name is the full SR Linux subinterface identifier (e.g. "ethernet-1/1.0").
	Name string

	AdminState  string
	OperState   string
	Description string
	Type        string
	IPv4Addrs   []string
	IPv6Addrs   []string

	// NetworkInstance is the name of the network-instance binding this subinterface,
	// or "" if the subinterface is currently unbound.
	NetworkInstance string

	MTU int
}

// RoutingPolicyInfo summarizes an SR Linux /routing-policy/policy entry.
type RoutingPolicyInfo struct {
	Name          string
	DefaultAction string
	Statements    []PolicyStatement
}

// PolicyStatement represents one ordered statement within a routing policy.
type PolicyStatement struct {
	Name   string
	Match  PolicyMatch
	Action PolicyAction
}

// PolicyMatch describes the match criteria of a routing policy statement.
type PolicyMatch struct {
	PrefixSet       string
	CommunitySet    string
	Protocol        string
	Family          []string
	BGPASPathSet    string
	BGPASPathLength string
	Extra           map[string]string
}

// PolicyAction describes the action and attribute modifications of a policy statement.
type PolicyAction struct {
	PolicyResult    string // e.g. "accept", "reject", "next-statement", "next-policy"
	LocalPreference string
	MED             string
	ASPathPrepend   string
	Communities     []string
	NextHop         string
	Modifications   []string
}

// PrefixSetInfo represents an SR Linux /routing-policy/prefix-set entry.
type PrefixSetInfo struct {
	Name     string
	Prefixes []PrefixEntry
}

// PrefixEntry represents a single prefix + mask-length-range entry in a prefix-set.
type PrefixEntry struct {
	IPPrefix        string
	MaskLengthRange string
}

// LeafRefCandidate represents a selectable target value for a YANG leafref field,
// enriched with live state/config metadata for display in the HUD.
type LeafRefCandidate struct {
	Value        string
	Summary      string
	Detail       string
	Tag          string // e.g. "bound: default", "free", "up", "down"
	Highlighted  bool
	ConcretePath string   // exact gNMI path with concrete keys, e.g. "/network-instance[name=vrf-cust]/protocols/bgp/group[group-name=CUST-PEERS]"
	PreviewLines []string // SR Linux-style indented config preview lines for the candidate object
}

// WatchKind identifies the type of live gNMI Subscribe stream target.
type WatchKind string

const (
	WatchInterface       WatchKind = "interface"
	WatchBGP             WatchKind = "bgp"
	WatchNetworkInstance WatchKind = "network-instance"
)

// WatchTarget identifies an SR Linux object or subtree to watch in realtime via gNMI Subscribe.
type WatchTarget struct {
	Kind            WatchKind
	InterfaceName   string // e.g. "ethernet-1/1" (base interface name without .subif)
	NetworkInstance string // e.g. "default", "vrf-cust"
}

// LLDPNeighbor summarizes one live LLDP neighbor learned on an interface.
type LLDPNeighbor struct {
	SystemName      string
	PortID          string
	PortDescription string
	MgmtAddress     string
}

// LiveInterfaceState holds realtime operational state, statistics, computed traffic rates,
// and LLDP neighbors for a watched SR Linux interface.
type LiveInterfaceState struct {
	Name          string
	AdminState    string
	OperState     string
	Description   string
	Speed         string
	MTU           int
	InOctets      uint64
	OutOctets     uint64
	InBps         float64 // computed rate from counter deltas
	OutBps        float64
	InErrors      uint64
	OutErrors     uint64
	InDiscards    uint64
	OutDiscards   uint64
	LLDPNeighbors []LLDPNeighbor
	UpdatedAt     time.Time
}

// LiveBGPNeighbor summarizes one live BGP neighbor under a network-instance.
type LiveBGPNeighbor struct {
	PeerAddress     string
	PeerAS          uint32
	PeerGroup       string
	SessionState    string
	LastEstablished string
	ReceivedRoutes  uint64
	ActiveRoutes    uint64
	SentRoutes      uint64
	Description     string
}

// LiveBGPState holds realtime BGP global attributes and neighbor table for a network-instance.
type LiveBGPState struct {
	NetworkInstance  string
	RouterID         string
	AutonomousSystem uint32
	Neighbors        []LiveBGPNeighbor
	UpdatedAt        time.Time
}

// LiveNIInterface summarizes a subinterface bound to a network-instance.
type LiveNIInterface struct {
	Name      string
	OperState string
	IPv4      string
}

// LiveNetworkInstanceState holds realtime VRF / network-instance operational summary state.
type LiveNetworkInstanceState struct {
	Name        string
	Type        string
	AdminState  string
	OperState   string
	Description string
	RouterID    string
	Interfaces  []LiveNIInterface
	Protocols   []string
	UpdatedAt   time.Time
}

// LiveUpdate carries a snapshot update (or stream error) pushed by DataProvider.Watch.
type LiveUpdate struct {
	Target          WatchTarget
	Interface       *LiveInterfaceState
	BGP             *LiveBGPState
	NetworkInstance *LiveNetworkInstanceState
	Synced          bool
	Err             error
}

// DataProvider abstracts live SR Linux config/state queries (e.g. gNMI Unix socket,
// mgmt_server fallback, or mock/test providers).
type DataProvider interface {
	// BackendName returns a human-readable identifier for the active transport
	// (e.g. "gnmi:unix:/opt/srlinux/var/run/sr_grpc_server_insecure-mgmt").
	BackendName() string

	// Connected reports whether the provider currently has a healthy connection.
	Connected() bool

	// ListInterfaces returns interfaces with subinterfaces and network-instance bindings.
	ListInterfaces(ctx context.Context) ([]InterfaceInfo, error)

	// ListRoutingPolicies returns all configured routing policies.
	ListRoutingPolicies(ctx context.Context) ([]RoutingPolicyInfo, error)

	// GetRoutingPolicy fetches a single routing policy by name.
	GetRoutingPolicy(ctx context.Context, name string) (*RoutingPolicyInfo, error)

	// GetPrefixSet fetches a single routing-policy prefix-set by name.
	GetPrefixSet(ctx context.Context, name string) (*PrefixSetInfo, error)

	// QueryLeafRefTargets returns live candidate values for a normalized YANG leafref target path.
	QueryLeafRefTargets(ctx context.Context, targetPath string) ([]LeafRefCandidate, error)

	// QueryLeafRefTargetsScoped returns live candidate values for a normalized YANG leafref
	// target path, binding concrete ancestor list keys from scopeKeys (e.g. {"network-instance": "vrf-cust"})
	// instead of wildcards where applicable.
	QueryLeafRefTargetsScoped(ctx context.Context, targetPath string, scopeKeys map[string]string) ([]LeafRefCandidate, error)

	// GetObjectPreview fetches a concrete SR Linux object at concretePath and formats it as
	// deterministic SR Linux-style indented config lines.
	GetObjectPreview(ctx context.Context, concretePath string) ([]string, error)

	// GetStateValue queries a single concrete path (e.g. "/interface[name=ethernet-1/1]/oper-state"
	// or CLI concrete path) and returns its formatted value.
	GetStateValue(ctx context.Context, concretePath string) (string, error)

	// GetDatastoreValue queries a concrete path prioritizing the gNMI DataType appropriate
	// for the active SR Linux CLI datastore mode ("state", "running", or "candidate").
	GetDatastoreValue(ctx context.Context, concretePath string, datastoreMode string) (string, error)

	// Watch starts a realtime gNMI Subscribe stream for the requested target and returns a
	// channel of latest state snapshots. Canceling ctx closes the channel cleanly.
	Watch(ctx context.Context, target WatchTarget) (<-chan LiveUpdate, error)

	// Close releases underlying connections and resources.
	Close() error
}
