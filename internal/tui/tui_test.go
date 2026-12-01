package tui

import (
	"bytes"
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/vt"
	"github.com/muesli/termenv"

	"srl-hud/internal/model"
	"srl-hud/internal/parser"
)

// --- Test doubles ---

type mockSchemaIndex struct {
	nodes map[string]*model.SchemaNode
}

func newMockSchema() *mockSchemaIndex {
	nodes := map[string]*model.SchemaNode{
		"/": {
			Path: "/", Name: "", Kind: model.NodeKindContainer, Config: true,
			Description: "SR Linux root configuration and state tree.",
			Children:    []string{"/interface", "/network-instance", "/routing-policy"},
		},
		"/interface": {
			Path: "/interface", Name: "interface", Module: "srl_nokia-interfaces",
			Kind: model.NodeKindList, Config: true, Keys: []string{"name"},
			Description: "List of physical and logical interfaces on the SR Linux node.",
			Children:    []string{"/interface/name", "/interface/admin-state", "/interface/description", "/interface/oper-state", "/interface/subinterface"},
		},
		"/interface/name": {
			Path: "/interface/name", Name: "name", Module: "srl_nokia-interfaces",
			Kind: model.NodeKindLeaf, Config: true, DataType: "string", Mandatory: true,
			Description: "Interface identifier such as ethernet-1/1 or system0.",
		},
		"/interface/admin-state": {
			Path: "/interface/admin-state", Name: "admin-state", Module: "srl_nokia-interfaces",
			Kind: model.NodeKindLeaf, Config: true, DataType: "enumeration",
			Enums: []string{"enable", "disable"}, Default: "enable",
			Description: "Configurable administrative state of the interface.",
		},
		"/interface/description": {
			Path: "/interface/description", Name: "description", Module: "srl_nokia-interfaces",
			Kind: model.NodeKindLeaf, Config: true, DataType: "string",
			Description: "A user-configured description of the interface.",
		},
		"/interface/oper-state": {
			Path: "/interface/oper-state", Name: "oper-state", Module: "srl_nokia-interfaces",
			Kind: model.NodeKindLeaf, Config: false, DataType: "enumeration",
			Enums: []string{"up", "down"},
			Description: "The operational state of the interface.",
		},
		"/interface/subinterface": {
			Path: "/interface/subinterface", Name: "subinterface", Module: "srl_nokia-interfaces",
			Kind: model.NodeKindList, Config: true, Keys: []string{"index"},
			Description: "Subinterfaces configured under a parent interface.",
			Children:    []string{"/interface/subinterface/name", "/interface/subinterface/ipv4"},
		},
		"/interface/subinterface/name": {
			Path: "/interface/subinterface/name", Name: "name", Module: "srl_nokia-interfaces",
			Kind: model.NodeKindLeaf, Config: false, DataType: "string",
			Description: "Full subinterface name (e.g. ethernet-1/1.0).",
		},
		"/network-instance": {
			Path: "/network-instance", Name: "network-instance", Module: "srl_nokia-network-instance",
			Kind: model.NodeKindList, Config: true, Keys: []string{"name"},
			Description: "Routing and switching network-instances (default, ip-vrf, mac-vrf).",
			Children:    []string{"/network-instance/interface", "/network-instance/protocols"},
		},
		"/network-instance/interface": {
			Path: "/network-instance/interface", Name: "interface", Module: "srl_nokia-network-instance",
			Kind: model.NodeKindList, Config: true, Keys: []string{"name"},
			Description: "List of subinterfaces bound to this network-instance.",
			Children:    []string{"/network-instance/interface/name"},
		},
		"/network-instance/interface/name": {
			Path: "/network-instance/interface/name", Name: "name", Module: "srl_nokia-network-instance",
			Kind: model.NodeKindLeaf, Config: true, DataType: "leafref", Mandatory: true,
			LeafRefTarget: "/interface/subinterface/name",
			Description:   "Reference to an existing subinterface name to bind to this network-instance.",
		},
		"/network-instance/protocols": {
			Path: "/network-instance/protocols", Name: "protocols", Module: "srl_nokia-network-instance",
			Kind: model.NodeKindContainer, Config: true,
			Description: "Routing protocols configured in the network-instance.",
			Children:    []string{"/network-instance/protocols/bgp"},
		},
		"/network-instance/protocols/bgp": {
			Path: "/network-instance/protocols/bgp", Name: "bgp", Module: "srl_nokia-bgp",
			Kind: model.NodeKindContainer, Config: true, Presence: "Enable BGP routing protocol",
			Description: "BGP protocol configuration and operational state.",
			Children:    []string{"/network-instance/protocols/bgp/autonomous-system", "/network-instance/protocols/bgp/group", "/network-instance/protocols/bgp/neighbor"},
		},
		"/network-instance/protocols/bgp/autonomous-system": {
			Path: "/network-instance/protocols/bgp/autonomous-system", Name: "autonomous-system", Module: "srl_nokia-bgp",
			Kind: model.NodeKindLeaf, Config: true, DataType: "uint32", Range: "1..4294967295",
			Description: "Local BGP autonomous system number.",
		},
		"/network-instance/protocols/bgp/group": {
			Path: "/network-instance/protocols/bgp/group", Name: "group", Module: "srl_nokia-bgp",
			Kind: model.NodeKindList, Config: true, Keys: []string{"group-name"},
			Description: "BGP peer groups sharing common policy and transport settings.",
			Children:    []string{"/network-instance/protocols/bgp/group/group-name", "/network-instance/protocols/bgp/group/import-policy", "/network-instance/protocols/bgp/group/export-policy"},
		},
		"/network-instance/protocols/bgp/group/group-name": {
			Path: "/network-instance/protocols/bgp/group/group-name", Name: "group-name", Module: "srl_nokia-bgp",
			Kind: model.NodeKindLeaf, Config: true, DataType: "string",
			Description: "Unique peer group name.",
		},
		"/network-instance/protocols/bgp/group/import-policy": {
			Path: "/network-instance/protocols/bgp/group/import-policy", Name: "import-policy", Module: "srl_nokia-bgp",
			Kind: model.NodeKindLeafList, Config: true, DataType: "leafref",
			LeafRefTarget: "/routing-policy/policy/name",
			Description:   "Ordered list of routing policies applied to routes received from peers in this group.",
		},
		"/network-instance/protocols/bgp/group/export-policy": {
			Path: "/network-instance/protocols/bgp/group/export-policy", Name: "export-policy", Module: "srl_nokia-bgp",
			Kind: model.NodeKindLeafList, Config: true, DataType: "leafref",
			LeafRefTarget: "/routing-policy/policy/name",
			Description:   "Ordered list of routing policies applied to routes advertised to peers in this group.",
		},
		"/network-instance/protocols/bgp/neighbor": {
			Path: "/network-instance/protocols/bgp/neighbor", Name: "neighbor", Module: "srl_nokia-bgp",
			Kind: model.NodeKindList, Config: true, Keys: []string{"peer-address"},
			Description: "BGP neighbor configurations.",
			Children:    []string{"/network-instance/protocols/bgp/neighbor/peer-group"},
		},
		"/network-instance/protocols/bgp/neighbor/peer-group": {
			Path: "/network-instance/protocols/bgp/neighbor/peer-group", Name: "peer-group", Module: "srl_nokia-bgp",
			Kind: model.NodeKindLeaf, Config: true, DataType: "leafref",
			LeafRefTarget:  "/network-instance/protocols/bgp/group/group-name",
			LeafRefRawPath: "../../group/group-name",
			Description:    "Reference to a configured BGP peer-group.",
		},
		"/system": {
			Path: "/system", Name: "system", Module: "srl_nokia-system",
			Kind: model.NodeKindContainer, Config: true,
			Children: []string{"/system/grpc-server", "/system/tls"},
		},
		"/system/grpc-server": {
			Path: "/system/grpc-server", Name: "grpc-server", Module: "srl_nokia-grpc",
			Kind: model.NodeKindList, Config: true, Keys: []string{"name"},
			Children: []string{"/system/grpc-server/tls-profile"},
		},
		"/system/grpc-server/tls-profile": {
			Path: "/system/grpc-server/tls-profile", Name: "tls-profile", Module: "srl_nokia-grpc",
			Kind: model.NodeKindLeaf, Config: true, DataType: "leafref",
			LeafRefTarget:  "/system/tls/profile/name",
			LeafRefRawPath: "/system/tls/profile/name",
			Description:    "TLS server profile bound to this gRPC server.",
		},
		"/system/tls": {
			Path: "/system/tls", Name: "tls", Module: "srl_nokia-tls",
			Kind: model.NodeKindContainer, Config: true,
			Children: []string{"/system/tls/profile"},
		},
		"/system/tls/profile": {
			Path: "/system/tls/profile", Name: "profile", Module: "srl_nokia-tls",
			Kind: model.NodeKindList, Config: true, Keys: []string{"name"},
			Children: []string{"/system/tls/profile/name"},
		},
		"/system/tls/profile/name": {
			Path: "/system/tls/profile/name", Name: "name", Module: "srl_nokia-tls",
			Kind: model.NodeKindLeaf, Config: true, DataType: "string",
		},
		"/routing-policy": {
			Path: "/routing-policy", Name: "routing-policy", Module: "srl_nokia-routing-policy",
			Kind: model.NodeKindContainer, Config: true,
			Description: "Top-level routing policy container.",
			Children:    []string{"/routing-policy/policy", "/routing-policy/prefix-set"},
		},
		"/routing-policy/policy": {
			Path: "/routing-policy/policy", Name: "policy", Module: "srl_nokia-routing-policy",
			Kind: model.NodeKindList, Config: true, Keys: []string{"name"},
			Description: "Named routing policies evaluated sequentially.",
			Children:    []string{"/routing-policy/policy/name"},
		},
		"/routing-policy/policy/name": {
			Path: "/routing-policy/policy/name", Name: "name", Module: "srl_nokia-routing-policy",
			Kind: model.NodeKindLeaf, Config: true, DataType: "string", Mandatory: true,
			Description: "Unique name identifying a routing policy.",
		},
		"/routing-policy/prefix-set": {
			Path: "/routing-policy/prefix-set", Name: "prefix-set", Module: "srl_nokia-routing-policy",
			Kind: model.NodeKindList, Config: true, Keys: []string{"name"},
			Description: "Named IP prefix sets for route matching.",
		},
	}
	return &mockSchemaIndex{nodes: nodes}
}

func (s *mockSchemaIndex) Lookup(path string) (*model.SchemaNode, bool) {
	n, ok := s.nodes[model.NormalizePath(path)]
	return n, ok
}

func (s *mockSchemaIndex) Children(path string) []*model.SchemaNode {
	n, ok := s.nodes[model.NormalizePath(path)]
	if !ok {
		return nil
	}
	var out []*model.SchemaNode
	for _, cp := range n.Children {
		if ch, exists := s.nodes[cp]; exists {
			out = append(out, ch)
		}
	}
	return out
}

func (s *mockSchemaIndex) ResolveLeafRef(node *model.SchemaNode) (*model.SchemaNode, bool) {
	if node == nil || node.LeafRefTarget == "" {
		return nil, false
	}
	return s.Lookup(node.LeafRefTarget)
}

func (s *mockSchemaIndex) Search(query string, limit int) []*model.SchemaNode {
	if limit <= 0 {
		limit = 25
	}
	q := strings.ToLower(strings.TrimSpace(query))
	var out []*model.SchemaNode
	for _, n := range s.nodes {
		if n == nil {
			continue
		}
		if q == "" || strings.Contains(strings.ToLower(n.Path), q) || strings.Contains(strings.ToLower(n.Description), q) {
			out = append(out, n)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	if len(out) > limit {
		out = out[:limit]
	}
	return out
}

func (s *mockSchemaIndex) Stats() model.SchemaStats {
	return model.SchemaStats{TotalNodes: len(s.nodes), Modules: 4, LeafRefs: 4}
}

type mockDataProvider struct {
	mu             sync.Mutex
	connected      bool
	interfaces     []model.InterfaceInfo
	policies       []model.RoutingPolicyInfo
	prefixSets     map[string]*model.PrefixSetInfo
	leafRefs       map[string][]model.LeafRefCandidate
	scopedLeafRefs map[string][]model.LeafRefCandidate
	objectPreviews     map[string][]string
	stateValues        map[string]string
	configuredChildren map[string]map[string]bool
	configuredCalls    []string

	lastLeafRefTarget string
	lastScopeKeys     map[string]string
	lastDatastoreMode string
	previewCalls      []string
	watchFn           func(ctx context.Context, target model.WatchTarget) (<-chan model.LiveUpdate, error)
	closed            bool
}

func newMockDataProvider() *mockDataProvider {
	return &mockDataProvider{
		connected: true,
		interfaces: []model.InterfaceInfo{
			{
				Name: "ethernet-1/1", AdminState: "enable", OperState: "up", Description: "Uplink to spine1",
				Subinterfaces: []model.SubinterfaceInfo{
					{
						InterfaceName: "ethernet-1/1", Index: 0, Name: "ethernet-1/1.0",
						AdminState: "enable", OperState: "up", Description: "Spine1 P2P",
						IPv4Addrs: []string{"10.0.1.1/31"}, NetworkInstance: "default", MTU: 9000,
					},
				},
			},
			{
				Name: "ethernet-1/3", AdminState: "enable", OperState: "up",
				Subinterfaces: []model.SubinterfaceInfo{
					{
						InterfaceName: "ethernet-1/3", Index: 100, Name: "ethernet-1/3.100",
						AdminState: "enable", OperState: "up", Description: "Customer VLAN 100",
						IPv4Addrs: []string{"192.168.100.1/24"}, NetworkInstance: "vrf-cust",
					},
					{
						InterfaceName: "ethernet-1/3", Index: 200, Name: "ethernet-1/3.200",
						AdminState: "enable", OperState: "down", Description: "Staging VLAN 200",
						IPv4Addrs: []string{"192.168.200.1/24"}, NetworkInstance: "",
					},
				},
			},
			{
				Name: "ethernet-1/4", AdminState: "enable", OperState: "up",
				Subinterfaces: []model.SubinterfaceInfo{
					{
						InterfaceName: "ethernet-1/4", Index: 0, Name: "ethernet-1/4.0",
						AdminState: "enable", OperState: "up", Description: "Spare uplink",
						IPv4Addrs: []string{"10.0.4.1/31"}, NetworkInstance: "", MTU: 9000,
					},
				},
			},
		},
		policies: []model.RoutingPolicyInfo{
			{
				Name:          "IMPORT-SPINE",
				DefaultAction: "reject",
				Statements: []model.PolicyStatement{
					{
						Name: "10-accept-loopbacks",
						Match: model.PolicyMatch{
							Protocol:  "bgp",
							Family:    []string{"ipv4-unicast"},
							PrefixSet: "LOOPBACKS-V4",
						},
						Action: model.PolicyAction{
							PolicyResult:    "accept",
							LocalPreference: "200",
						},
					},
				},
			},
			{
				Name:          "EXPORT-LOOPBACKS",
				DefaultAction: "reject",
				Statements: []model.PolicyStatement{
					{
						Name:  "10-export-v4",
						Match: model.PolicyMatch{PrefixSet: "LOOPBACKS-V4"},
						Action: model.PolicyAction{
							PolicyResult: "accept",
						},
					},
				},
			},
			{
				Name:          "DENY-ALL",
				DefaultAction: "reject",
			},
		},
		prefixSets: map[string]*model.PrefixSetInfo{
			"LOOPBACKS-V4": {
				Name: "LOOPBACKS-V4",
				Prefixes: []model.PrefixEntry{
					{IPPrefix: "10.255.0.0/16", MaskLengthRange: "32..32"},
					{IPPrefix: "10.0.0.0/16", MaskLengthRange: "24..32"},
				},
			},
		},
		leafRefs: map[string][]model.LeafRefCandidate{
			"/network-instance/protocols/bgp/group/group-name": {
				{
					Value:        "SPINES",
					Summary:      "eBGP fabric spines (AS 65000)",
					Tag:          "ni: default",
					ConcretePath: "/network-instance[name=default]/protocols/bgp/group[group-name=SPINES]",
					PreviewLines: []string{
						"admin-state enable",
						"description \"eBGP fabric spines\"",
						"export-policy [ EXPORT-LOOPBACKS ]",
						"import-policy [ IMPORT-SPINE ]",
						"peer-as 65000",
					},
				},
				{
					Value:        "QUARANTINE",
					Summary:      "Maintenance isolation group",
					Tag:          "ni: default",
					ConcretePath: "/network-instance[name=default]/protocols/bgp/group[group-name=QUARANTINE]",
					PreviewLines: []string{
						"admin-state disable",
						"description \"Maintenance isolation group\"",
						"export-policy [ DENY-ALL ]",
					},
				},
			},
		},
		scopedLeafRefs: map[string][]model.LeafRefCandidate{
			"/network-instance/protocols/bgp/group/group-name|network-instance=vrf-cust": {
				{
					Value:        "CUST-PEERS",
					Summary:      "Customer A CE peers",
					Tag:          "ni: vrf-cust",
					ConcretePath: "/network-instance[name=vrf-cust]/protocols/bgp/group[group-name=CUST-PEERS]",
					PreviewLines: []string{
						"admin-state enable",
						"afi-safi ipv4-unicast",
						"  admin-state enable",
						"description \"Customer A CE peers\"",
						"export-policy [ EXPORT-LOOPBACKS ]",
						"import-policy [ IMPORT-CUST ]",
						"peer-as 65100",
					},
				},
			},
			"/network-instance/protocols/bgp/group/group-name|network-instance=default": {
				{
					Value:        "SPINES",
					Summary:      "eBGP fabric spines (AS 65000)",
					Tag:          "ni: default",
					ConcretePath: "/network-instance[name=default]/protocols/bgp/group[group-name=SPINES]",
					PreviewLines: []string{
						"admin-state enable",
						"description \"eBGP fabric spines\"",
						"export-policy [ EXPORT-LOOPBACKS ]",
						"import-policy [ IMPORT-SPINE ]",
						"peer-as 65000",
					},
				},
				{
					Value:        "QUARANTINE",
					Summary:      "Maintenance isolation group",
					Tag:          "ni: default",
					ConcretePath: "/network-instance[name=default]/protocols/bgp/group[group-name=QUARANTINE]",
					PreviewLines: []string{
						"admin-state disable",
						"description \"Maintenance isolation group\"",
					},
				},
			},
		},
		objectPreviews: map[string][]string{
			"/network-instance[name=default]/protocols/bgp/group[group-name=SPINES]": {
				"admin-state enable",
				"description \"eBGP fabric spines\"",
				"export-policy [ EXPORT-LOOPBACKS ]",
				"import-policy [ IMPORT-SPINE ]",
				"peer-as 65000",
			},
			"/network-instance[name=vrf-cust]/protocols/bgp/group[group-name=CUST-PEERS]": {
				"admin-state enable",
				"description \"Customer A CE peers\"",
				"peer-as 65100",
			},
			"/system/tls/profile[name=clab-profile]": {
				"authenticate-client false",
				"certificate \"-----BEGIN CERTIFICATE-----...\"",
				"key \"$aes$...\"",
			},
		},
		stateValues: map[string]string{
			"/network-instance default protocols bgp group SPINES import-policy": `["IMPORT-SPINE"]`,
		},
	}
}

func (d *mockDataProvider) BackendName() string {
	return "gnmi:unix:/opt/srlinux/var/run/sr_grpc_server_insecure-mgmt"
}

func (d *mockDataProvider) Connected() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.connected
}

func (d *mockDataProvider) ListInterfaces(ctx context.Context) ([]model.InterfaceInfo, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make([]model.InterfaceInfo, len(d.interfaces))
	copy(out, d.interfaces)
	return out, nil
}

func (d *mockDataProvider) ListRoutingPolicies(ctx context.Context) ([]model.RoutingPolicyInfo, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make([]model.RoutingPolicyInfo, len(d.policies))
	copy(out, d.policies)
	return out, nil
}

func (d *mockDataProvider) GetRoutingPolicy(ctx context.Context, name string) (*model.RoutingPolicyInfo, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, p := range d.policies {
		if p.Name == name {
			cp := p
			return &cp, nil
		}
	}
	return nil, fmt.Errorf("policy %q not found", name)
}

func (d *mockDataProvider) GetPrefixSet(ctx context.Context, name string) (*model.PrefixSetInfo, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if ps, ok := d.prefixSets[name]; ok {
		cp := *ps
		return &cp, nil
	}
	return nil, fmt.Errorf("prefix-set %q not found", name)
}

func (d *mockDataProvider) QueryLeafRefTargets(ctx context.Context, targetPath string) ([]model.LeafRefCandidate, error) {
	return d.QueryLeafRefTargetsScoped(ctx, targetPath, nil)
}

func (d *mockDataProvider) QueryLeafRefTargetsScoped(ctx context.Context, targetPath string, scopeKeys map[string]string) ([]model.LeafRefCandidate, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	norm := model.NormalizePath(targetPath)
	d.lastLeafRefTarget = norm
	d.lastScopeKeys = cloneScopeKeys(scopeKeys)
	scopedKey := makeGenericLeafRefCacheKey(norm, scopeKeys)
	if items, ok := d.scopedLeafRefs[scopedKey]; ok {
		return items, nil
	}
	return d.leafRefs[norm], nil
}

func (d *mockDataProvider) GetObjectPreview(ctx context.Context, concretePath string) ([]string, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.previewCalls = append(d.previewCalls, concretePath)
	if lines, ok := d.objectPreviews[concretePath]; ok {
		return append([]string(nil), lines...), nil
	}
	return nil, fmt.Errorf("no preview at %s", concretePath)
}

func (d *mockDataProvider) GetStateValue(ctx context.Context, concretePath string) (string, error) {
	return d.GetDatastoreValue(ctx, concretePath, "")
}

func (d *mockDataProvider) GetDatastoreValue(ctx context.Context, concretePath string, datastoreMode string) (string, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.lastDatastoreMode = datastoreMode
	if v, ok := d.stateValues[concretePath]; ok {
		return v, nil
	}
	return "", fmt.Errorf("no state at %s", concretePath)
}

func (d *mockDataProvider) Watch(ctx context.Context, target model.WatchTarget) (<-chan model.LiveUpdate, error) {
	d.mu.Lock()
	fn := d.watchFn
	d.mu.Unlock()
	if fn != nil {
		return fn(ctx, target)
	}
	ch := make(chan model.LiveUpdate)
	close(ch)
	return ch, nil
}

func (d *mockDataProvider) GetConfiguredChildren(_ context.Context, concretePath string) (map[string]bool, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.configuredCalls = append(d.configuredCalls, concretePath)
	if d.configuredChildren == nil {
		return map[string]bool{}, nil
	}
	src := d.configuredChildren[concretePath]
	out := make(map[string]bool, len(src))
	for k, v := range src {
		out[k] = v
	}
	return out, nil
}

func (d *mockDataProvider) Close() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.closed = true
	return nil
}

// runCmd executes a tea.Cmd synchronously (unwrapping tea.BatchMsg recursively) and feeds
// resulting messages back into m.Update for deterministic unit tests.
func runCmd(m *Model, cmd tea.Cmd) {
	if cmd == nil {
		return
	}
	msg := cmd()
	if msg == nil {
		return
	}
	if batch, ok := msg.(tea.BatchMsg); ok {
		for _, sub := range batch {
			runCmd(m, sub)
		}
		return
	}
	_, next := m.Update(msg)
	if next != nil {
		// Avoid recursing on timer ticks (debounce) in unit tests.
		switch msg.(type) {
		case contextDebounceMsg:
			return
		}
		runCmd(m, next)
	}
}

// --- Tests ---

func TestLayoutMathAndResize(t *testing.T) {
	// Collapsed HUD takes full width.
	closed := computeLayout(120, 36, false)
	if closed.ShowHUD || closed.LeftW != 120 || closed.RightW != 0 || closed.BodyH != 35 || closed.FooterH != 1 {
		t.Fatalf("unexpected closed layout: %+v", closed)
	}

	// Open HUD at 80x24.
	w80 := computeLayout(80, 24, true)
	if !w80.ShowHUD || w80.LeftW+w80.DividerW+w80.RightW != 80 || w80.BodyH != 23 {
		t.Fatalf("unexpected 80x24 open layout: %+v", w80)
	}

	// Open HUD at 140x40.
	w140 := computeLayout(140, 40, true)
	if !w140.ShowHUD || w140.LeftW+w140.DividerW+w140.RightW != 140 || w140.BodyH != 39 {
		t.Fatalf("unexpected 140x40 open layout: %+v", w140)
	}

	// Narrow terminal (<50 cols) gracefully collapses HUD.
	narrow := computeLayout(40, 12, true)
	if narrow.ShowHUD || narrow.LeftW != 40 {
		t.Fatalf("expected narrow terminal to collapse HUD, got %+v", narrow)
	}

	// Verify WindowSizeMsg + F2 toggle resizes emulator and PTY callback cleanly.
	m, err := NewModel(Config{InitialHUDOpen: false, ColorMode: "256"})
	if err != nil {
		t.Fatalf("NewModel: %v", err)
	}
	var resizes [][2]int
	m.resizePTY = func(cols, rows int) error {
		resizes = append(resizes, [2]int{cols, rows})
		return nil
	}

	m.Update(tea.WindowSizeMsg{Width: 140, Height: 40})
	if m.Layout().LeftW != 140 || m.emu.Width() != 140 || m.emu.Height() != 39 {
		t.Fatalf("expected full-width emulator 140x39, got layout=%+v emu=%dx%d", m.Layout(), m.emu.Width(), m.emu.Height())
	}

	// Press F2 to open HUD -> emulator & PTY shrink to LeftW.
	m.Update(tea.KeyMsg{Type: tea.KeyF2})
	if !m.HUDOpen() || !m.Layout().ShowHUD {
		t.Fatalf("expected HUD open after F2")
	}
	if m.emu.Width() != m.Layout().LeftW || m.Layout().LeftW >= 140 {
		t.Fatalf("expected shrunk left pane after opening HUD, got LeftW=%d emuW=%d", m.Layout().LeftW, m.emu.Width())
	}
	if len(resizes) != 2 || resizes[1][0] != m.Layout().LeftW {
		t.Fatalf("expected PTY resize on HUD toggle, got %v", resizes)
	}
}

func TestColorProfileResolution(t *testing.T) {
	if p, _ := resolveColorProfilesWithEnv("none", "truecolor", "xterm-256color", ""); p != termenv.Ascii {
		t.Fatalf("expected Ascii for none, got %v", p)
	}
	if p, _ := resolveColorProfilesWithEnv("truecolor", "", "vt100", ""); p != termenv.TrueColor {
		t.Fatalf("expected TrueColor for truecolor, got %v", p)
	}
	if p, _ := resolveColorProfilesWithEnv("256", "", "vt100", ""); p != termenv.ANSI256 {
		t.Fatalf("expected ANSI256 for 256, got %v", p)
	}
	// SR Linux SSH sets TERM=vt100 -> sensible default is ANSI256 (not TrueColor, not broken Ascii).
	if p, _ := resolveColorProfilesWithEnv("auto", "", "vt100", ""); p != termenv.ANSI256 {
		t.Fatalf("expected ANSI256 for auto + TERM=vt100, got %v", p)
	}
	if p, _ := resolveColorProfilesWithEnv("auto", "", "dumb", ""); p != termenv.Ascii {
		t.Fatalf("expected Ascii for auto + TERM=dumb, got %v", p)
	}
	if p, _ := resolveColorProfilesWithEnv("auto", "truecolor", "xterm-256color", "1"); p != termenv.Ascii {
		t.Fatalf("expected Ascii when NO_COLOR set, got %v", p)
	}
}

func TestKeybindingInterceptionAndForwarding(t *testing.T) {
	m, err := NewModel(Config{
		Schema:         newMockSchema(),
		Data:           newMockDataProvider(),
		InitialHUDOpen: false,
		ColorMode:      "256",
	})
	if err != nil {
		t.Fatalf("NewModel: %v", err)
	}
	m.Update(tea.WindowSizeMsg{Width: 120, Height: 36})

	var sent bytes.Buffer
	m.SetInputWriter(func(b []byte) error {
		sent.Write(b)
		return nil
	})

	// Ctrl+\ toggles HUD open (NOT forwarded to PTY).
	m.Update(tea.KeyMsg{Type: tea.KeyCtrlBackslash})
	if !m.HUDOpen() {
		t.Fatalf("expected Ctrl+\\ to open HUD")
	}
	if sent.Len() != 0 {
		t.Fatalf("Ctrl+\\ should not be forwarded to PTY, got %q", sent.String())
	}

	// Ctrl+] switches focus to HUD; Esc returns focus to CLI.
	m.Update(tea.KeyMsg{Type: tea.KeyCtrlCloseBracket})
	if m.Focus() != FocusHUD {
		t.Fatalf("expected FocusHUD after Ctrl+]")
	}
	m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'2'}})
	if m.ActiveTab() != HUDTabXRay {
		t.Fatalf("expected '2' in HUD focus to switch to X-Ray tab")
	}
	m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'1'}})
	if m.ActiveTab() != HUDTabContext {
		t.Fatalf("expected '1' in HUD focus to switch to Context tab")
	}
	m.Update(tea.KeyMsg{Type: tea.KeyEsc})
	if m.Focus() != FocusCLI {
		t.Fatalf("expected Esc to return focus to CLI")
	}

	// F7 toggles mouse capture.
	if !m.MouseEnabled() {
		t.Fatalf("expected mouse initially enabled")
	}
	_, cmd := m.Update(tea.KeyMsg{Type: tea.KeyF7})
	if m.MouseEnabled() || cmd == nil {
		t.Fatalf("expected F7 to disable mouse and return DisableMouse cmd")
	}
	_, cmd = m.Update(tea.KeyMsg{Type: tea.KeyF7})
	if !m.MouseEnabled() || cmd == nil {
		t.Fatalf("expected second F7 to re-enable mouse")
	}

	// Normal CLI keys forward cleanly to PTY stdin.
	m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'?'}})
	m.Update(tea.KeyMsg{Type: tea.KeyTab})
	m.Update(tea.KeyMsg{Type: tea.KeyCtrlC})
	m.Update(tea.KeyMsg{Type: tea.KeyCtrlR})
	m.Update(tea.KeyMsg{Type: tea.KeyUp})
	m.Update(tea.KeyMsg{Type: tea.KeyBackspace})
	m.Update(tea.KeyMsg{Type: tea.KeyEnter})

	expected := "?\t\x03\x12\x1b[A\x7f\r"
	if sent.String() != expected {
		t.Fatalf("forwarded bytes = %q, want %q", sent.String(), expected)
	}
}

func TestLeafRefInterfaceBindingAndInsert(t *testing.T) {
	m, err := NewModel(Config{
		Schema:         newMockSchema(),
		Data:           newMockDataProvider(),
		InitialHUDOpen: true,
		ColorMode:      "256",
	})
	if err != nil {
		t.Fatalf("NewModel: %v", err)
	}
	m.Update(tea.WindowSizeMsg{Width: 140, Height: 40})

	var sent bytes.Buffer
	m.SetInputWriter(func(b []byte) error {
		sent.Write(b)
		return nil
	})

	// Feed real SR Linux v26.7.2 candidate prompt typing `interface ` inside `network-instance default`.
	m.FeedVTOutput([]byte(
		"--{ * candidate shared default }--[ network-instance default ]--\r\n" +
			"A:root@leaf1# interface ",
	))

	runCmd(m, m.EvaluateContextNow())

	if m.ActiveView() != HUDViewInterfaceLeafRef {
		t.Fatalf("expected HUDViewInterfaceLeafRef, got %v (schemaPath=%q target=%q)",
			m.ActiveView(), m.resolved.SchemaPath, m.resolved.LeafRefTarget)
	}
	if !m.CLIContext().Dirty || m.CLIContext().Datastore != model.DatastoreCandidate {
		t.Fatalf("expected dirty candidate CLIContext, got %+v", m.CLIContext())
	}

	// Unbound [FREE] interfaces must sort first: ethernet-1/3.200, ethernet-1/4.0, then bound ethernet-1/1.0, ethernet-1/3.100.
	subs := m.visibleSubinterfaces()
	if len(subs) != 4 {
		t.Fatalf("expected 4 subinterfaces, got %d", len(subs))
	}
	if subs[0].NetworkInstance != "" || subs[1].NetworkInstance != "" {
		t.Fatalf("expected [FREE] subinterfaces sorted first, got %+v", subs)
	}

	view := parser.StripANSI(m.View())
	if !strings.Contains(view, "[FREE]") || !strings.Contains(view, "[default]") || !strings.Contains(view, "[vrf-cust]") {
		t.Fatalf("expected [FREE], [default], [vrf-cust] badges in view:\n%s", view)
	}
	if !strings.Contains(view, "●") || !strings.Contains(view, "✕") {
		t.Fatalf("expected oper status dots ● and ✕ in view")
	}

	// Quick insert Alt+2 while CLI is STILL focused -> completes single-key list entry and enters ("ethernet-1/4.0\r").
	m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'2'}, Alt: true})
	if sent.String() != "ethernet-1/4.0\r" {
		t.Fatalf("Alt+2 injected %q, want %q", sent.String(), "ethernet-1/4.0\r")
	}

	// Clicking a subinterface row in the right HUD also enters `<subinterface>\r`!
	sent.Reset()
	lay := m.Layout()
	clickedRow := -1
	for rowIdx, hit := range m.hudHits {
		if hit.kind == hudHitInsertValue && hit.value == "ethernet-1/4.0" {
			clickedRow = rowIdx
			break
		}
	}
	if clickedRow < 0 {
		t.Fatalf("could not find clickable row for ethernet-1/4.0 in hudHits")
	}
	m.Update(tea.MouseMsg{
		X:      lay.LeftW + 4,
		Y:      clickedRow,
		Button: tea.MouseButtonLeft,
		Action: tea.MouseActionPress,
	})
	if sent.String() != "ethernet-1/4.0\r" {
		t.Fatalf("HUD row click injected %q, want %q", sent.String(), "ethernet-1/4.0\r")
	}

	// Partial token filtering (`interface ethernet-1/4`).
	m.FeedVTOutput([]byte("ethernet-1/4"))
	runCmd(m, m.EvaluateContextNow())
	filtered := m.visibleSubinterfaces()
	if len(filtered) != 1 || filtered[0].Name != "ethernet-1/4.0" {
		t.Fatalf("expected filter 'ethernet-1/4' to yield [ethernet-1/4.0], got %+v", filtered)
	}
}

func TestLeafRefRoutingPolicyAndPrefixSetPreview(t *testing.T) {
	m, err := NewModel(Config{
		Schema:         newMockSchema(),
		Data:           newMockDataProvider(),
		InitialHUDOpen: true,
		ColorMode:      "256",
	})
	if err != nil {
		t.Fatalf("NewModel: %v", err)
	}
	m.Update(tea.WindowSizeMsg{Width: 140, Height: 40})

	var sent bytes.Buffer
	m.SetInputWriter(func(b []byte) error {
		sent.Write(b)
		return nil
	})

	// User typing `import-policy IMP` under BGP peer-group SPINES.
	m.FeedVTOutput([]byte(
		"--{ candidate shared default }--[ network-instance default protocols bgp group SPINES ]--\r\n" +
			"A:root@leaf1# import-policy IMP",
	))

	runCmd(m, m.EvaluateContextNow())

	if m.ActiveView() != HUDViewPolicyLeafRef {
		t.Fatalf("expected HUDViewPolicyLeafRef, got %v", m.ActiveView())
	}

	view := parser.StripANSI(m.View())
	if !strings.Contains(view, "IMPORT-SPINE") {
		t.Fatalf("expected IMPORT-SPINE in policy HUD view:\n%s", view)
	}
	if !strings.Contains(view, "10-accept-loopbacks") || !strings.Contains(view, "10.255.0.0/16 (32..32)") {
		t.Fatalf("expected inline policy statement & prefix-set CIDRs in view:\n%s", view)
	}
	if !strings.Contains(view, "local-pref=200") {
		t.Fatalf("expected action modification local-pref=200 in view:\n%s", view)
	}

	// Focus HUD and press Enter -> completes "IMP" cleanly with "ORT-SPINE " (not "IMPIMPORT-SPINE ")!
	m.Update(tea.KeyMsg{Type: tea.KeyCtrlCloseBracket})
	m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if sent.String() != "ORT-SPINE " {
		t.Fatalf("Enter on policy injected %q, want %q", sent.String(), "ORT-SPINE ")
	}
}

func TestGenericLeafRefView(t *testing.T) {
	m, err := NewModel(Config{
		Schema:         newMockSchema(),
		Data:           newMockDataProvider(),
		InitialHUDOpen: true,
		ColorMode:      "256",
	})
	if err != nil {
		t.Fatalf("NewModel: %v", err)
	}
	m.Update(tea.WindowSizeMsg{Width: 140, Height: 40})

	m.FeedVTOutput([]byte(
		"--{ candidate shared default }--[ network-instance default protocols bgp neighbor 10.0.1.0 ]--\r\n" +
			"A:root@leaf1# peer-group ",
	))
	runCmd(m, m.EvaluateContextNow())

	if m.ActiveView() != HUDViewGenericLeafRef {
		t.Fatalf("expected HUDViewGenericLeafRef, got %v", m.ActiveView())
	}
	view := parser.StripANSI(m.View())
	if !strings.Contains(view, "SPINES") || !strings.Contains(view, "QUARANTINE") {
		t.Fatalf("expected SPINES & QUARANTINE candidates in view:\n%s", view)
	}
}

func TestClickToInspectYANGXRay(t *testing.T) {
	m, err := NewModel(Config{
		Schema:         newMockSchema(),
		Data:           newMockDataProvider(),
		InitialHUDOpen: false, // Start collapsed to verify click does NOT auto-open HUD!
		ColorMode:      "256",
	})
	if err != nil {
		t.Fatalf("NewModel: %v", err)
	}
	m.Update(tea.WindowSizeMsg{Width: 140, Height: 40})

	// Populate terminal with realistic SR Linux `info` output.
	m.FeedVTOutput([]byte(
		"--{ running }--[ network-instance default protocols bgp ]--\r\n" +
			"A:root@leaf1# info\r\n" +
			"    group SPINES {\r\n" +
			"        import-policy [ IMPORT-SPINE ]\r\n" +
			"    }\r\n" +
			"--{ running }--[ network-instance default protocols bgp ]--\r\n" +
			"A:root@leaf1# ",
	))
	runCmd(m, m.EvaluateContextNow())

	// While HUD is minimized, clicking on "IMPORT-SPINE" must NOT auto-open the HUD or trigger X-Ray.
	_, cmd := m.Update(tea.MouseMsg{
		X:      26, // on "IMPORT-SPINE"
		Y:      3,
		Button: tea.MouseButtonLeft,
		Action: tea.MouseActionPress,
	})
	runCmd(m, cmd)

	if m.HUDOpen() {
		t.Fatalf("expected left-pane click while HUD is minimized to keep HUD closed")
	}
	if m.XRayTarget() != nil {
		t.Fatalf("expected no X-Ray inspection while HUD is minimized, got %+v", m.XRayTarget())
	}

	// Open HUD explicitly via F2, then click "IMPORT-SPINE" -> should open YANG X-Ray.
	_, f2Cmd := m.Update(tea.KeyMsg{Type: tea.KeyF2})
	runCmd(m, f2Cmd)
	if !m.HUDOpen() {
		t.Fatalf("expected F2 to open HUD")
	}

	_, cmd = m.Update(tea.MouseMsg{
		X:      26, // on "IMPORT-SPINE"
		Y:      3,
		Button: tea.MouseButtonLeft,
		Action: tea.MouseActionPress,
	})
	runCmd(m, cmd)

	if m.ActiveTab() != HUDTabXRay {
		t.Fatalf("expected click while HUD is active to switch HUD to X-Ray tab")
	}
	if m.XRayTarget() == nil || m.XRayTarget().SchemaPath != "/network-instance/protocols/bgp/group/import-policy" {
		t.Fatalf("unexpected XRayTarget: %+v", m.XRayTarget())
	}
	if m.XRayNode() == nil || m.XRayNode().Module != "srl_nokia-bgp" {
		t.Fatalf("unexpected XRayNode: %+v", m.XRayNode())
	}

	view := parser.StripANSI(m.View())
	for _, want := range []string{
		"/network-instance/protocols/bgp/group/import-policy",
		"srl_nokia-bgp",
		"[RW Config]",
		"Ordered list of routing policies",
		"/routing-policy/policy/name",
		`["IMPORT-SPINE"]`,       // live state from GetStateValue
		"POLICY: IMPORT-SPINE",   // auto-fetched referenced policy preview
		"10.255.0.0/16 (32..32)", // auto-fetched prefix-set CIDRs inside referenced policy
	} {
		if !strings.Contains(view, want) {
			t.Errorf("X-Ray view missing %q:\n%s", want, view)
		}
	}
	if strings.Contains(view, "Copy gNMI") {
		t.Fatalf("expected Copy gNMI action to be removed from X-Ray view:\n%s", view)
	}

	// Focus HUD and press Enter in X-Ray -> follows LeafRefTarget to /routing-policy/policy/name!
	m.Update(tea.KeyMsg{Type: tea.KeyCtrlCloseBracket})
	m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if m.XRayNode() == nil || m.XRayNode().Path != "/routing-policy/policy/name" {
		t.Fatalf("expected Enter in X-Ray to follow LeafRefTarget, got %+v", m.XRayNode())
	}
}

func TestRenderNoPanicsAndExactDimensions(t *testing.T) {
	sizes := [][2]int{
		{80, 24},
		{140, 40},
		{50, 15},
		{35, 10},
	}
	modes := []string{"none", "256", "truecolor"}

	for _, mode := range modes {
		for _, sz := range sizes {
			for _, open := range []bool{false, true} {
				m, err := NewModel(Config{
					Schema:         newMockSchema(),
					Data:           newMockDataProvider(),
					InitialHUDOpen: open,
					ColorMode:      mode,
					Version:        "0.1.0",
				})
				if err != nil {
					t.Fatalf("NewModel: %v", err)
				}
				m.Update(tea.WindowSizeMsg{Width: sz[0], Height: sz[1]})
				m.FeedVTOutput([]byte(
					"\x1b[32m--{ running }--[ network-instance default ]--\x1b[0m\r\n" +
						"A:root@leaf1# interface ",
				))
				runCmd(m, m.EvaluateContextNow())

				out := m.View()
				lines := strings.Split(out, "\n")
				if len(lines) != sz[1] {
					t.Fatalf("mode=%s size=%dx%d open=%v: got %d lines, want %d", mode, sz[0], sz[1], open, len(lines), sz[1])
				}
				for i, ln := range lines {
					w := lipgloss.Width(ln)
					if w != sz[0] {
						t.Fatalf("mode=%s size=%dx%d open=%v line %d: visual width=%d, want %d (raw=%q)", mode, sz[0], sz[1], open, i, w, sz[0], parser.StripANSI(ln))
					}
				}
			}
		}
	}
}

func TestGhostPlaceholderAfterCursorIgnored(t *testing.T) {
	m, err := NewModel(Config{
		Schema:         newMockSchema(),
		Data:           newMockDataProvider(),
		InitialHUDOpen: true,
		ColorMode:      "256",
	})
	if err != nil {
		t.Fatalf("NewModel: %v", err)
	}
	m.Update(tea.WindowSizeMsg{Width: 140, Height: 40})

	var sent bytes.Buffer
	m.SetInputWriter(func(b []byte) error {
		sent.Write(b)
		return nil
	})

	// Simulate exact sr_cli prompt_toolkit ghost placeholder `<name>` rendered right at cursor:
	// cursor sits immediately after `interface ` (before `<name>`).
	m.FeedVTOutput([]byte(
		"--{ * candidate shared default }--[ network-instance vrf-cust ]--\r\n" +
			"A:root@leaf1# interface \x1b[90m<name>\x1b[0m\x1b[6D",
	))

	runCmd(m, m.EvaluateContextNow())

	if m.ActiveView() != HUDViewInterfaceLeafRef {
		t.Fatalf("expected HUDViewInterfaceLeafRef, got %v", m.ActiveView())
	}
	if !m.CLIContext().TrailingSpace {
		t.Fatalf("expected TrailingSpace=true before ghost placeholder, got %+v", m.CLIContext())
	}
	if m.CLIContext().CurrentToken != "" {
		t.Fatalf("expected empty CurrentToken (ghost <name> excluded), got %q", m.CLIContext().CurrentToken)
	}
	if m.resolved.FilterToken != "" {
		t.Fatalf("expected empty FilterToken, got %q", m.resolved.FilterToken)
	}

	subs := m.visibleSubinterfaces()
	if len(subs) != 4 {
		t.Fatalf("expected all 4 subinterfaces visible (not filtered by <name>), got %d", len(subs))
	}

	// Alt+1 enters the first free subinterface cleanly; Alt+9 (out-of-range) does NOT leak ESC+9.
	m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'1'}, Alt: true})
	if sent.String() != "ethernet-1/3.200\r" {
		t.Fatalf("Alt+1 injected %q, want %q", sent.String(), "ethernet-1/3.200\r")
	}
	sent.Reset()
	m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'9'}, Alt: true})
	if sent.Len() != 0 {
		t.Fatalf("out-of-range Alt+9 leaked %q to PTY; expected empty", sent.String())
	}
}

func TestStartPTYSmoke(t *testing.T) {
	emu := vt.NewSafeEmulator(80, 24)
	emu.SetScrollbackSize(200)

	gotOut := make(chan struct{}, 16)
	gotExit := make(chan int, 1)

	sess, err := startPTY(
		[]string{"/bin/sh", "-c", "printf 'srl-hud-pty-ok\\r\\n'; exit 0"},
		80, 24, emu,
		func() {
			select {
			case gotOut <- struct{}{}:
			default:
			}
		},
		func(code int, _ error) {
			gotExit <- code
		},
	)
	if err != nil {
		t.Fatalf("startPTY failed: %v", err)
	}
	defer sess.Close()

	select {
	case code := <-gotExit:
		if code != 0 {
			t.Fatalf("expected exit code 0, got %d", code)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for PTY child exit")
	}

	// Give reader goroutine a brief moment to flush final buffer into emu.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		lines, _, _ := extractScreenLines(emu)
		if strings.Contains(strings.Join(lines, "\n"), "srl-hud-pty-ok") {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	lines, _, _ := extractScreenLines(emu)
	t.Fatalf("expected 'srl-hud-pty-ok' in VT emulator screen, got:\n%s", strings.Join(lines, "\n"))
}

func TestLipglossColorProfilesEmitRealANSI(t *testing.T) {
	for _, mode := range []string{"truecolor", "256"} {
		m, err := NewModel(Config{
			Schema:         newMockSchema(),
			Data:           newMockDataProvider(),
			InitialHUDOpen: true,
			ColorMode:      mode,
			Version:        "0.1.0",
		})
		if err != nil {
			t.Fatalf("NewModel(%s): %v", mode, err)
		}
		m.Update(tea.WindowSizeMsg{Width: 120, Height: 36})
		m.FeedVTOutput([]byte(
			"--{ candidate shared default }--[ network-instance default ]--\r\n" +
				"A:root@leaf1# interface ",
		))
		runCmd(m, m.EvaluateContextNow())

		view := m.View()
		if !strings.Contains(view, "\x1b[38;") && !strings.Contains(view, ";38;") {
			t.Fatalf("mode=%s: expected real foreground ANSI SGR escape sequence (38;) in HUD output, got monochrome output", mode)
		}
		// termenv combines fg+bg into a single SGR sequence such as "\x1b[38;5;255;48;5;25;1m".
		if !strings.Contains(view, "\x1b[48;") && !strings.Contains(view, ";48;") {
			t.Fatalf("mode=%s: expected real background ANSI SGR escape sequence (48;) in HUD/footer output, got none", mode)
		}
	}

	// Verify "none" mode emits ZERO ANSI color SGR escape sequences.
	mono, err := NewModel(Config{
		Schema:         newMockSchema(),
		Data:           newMockDataProvider(),
		InitialHUDOpen: true,
		ColorMode:      "none",
		Version:        "0.1.0",
	})
	if err != nil {
		t.Fatalf("NewModel(none): %v", err)
	}
	mono.Update(tea.WindowSizeMsg{Width: 120, Height: 36})
	mono.FeedVTOutput([]byte(
		"--{ candidate shared default }--[ network-instance default ]--\r\n" +
			"A:root@leaf1# interface ",
	))
	runCmd(mono, mono.EvaluateContextNow())

	monoView := mono.View()
	if strings.Contains(monoView, "\x1b[38;") || strings.Contains(monoView, "\x1b[48;") ||
		strings.Contains(monoView, ";38;") || strings.Contains(monoView, ";48;") {
		t.Fatalf("mode=none: expected zero ANSI color SGR sequences, but found color codes")
	}
}

func TestScopedRelativeLeafRefAndObjectPreview(t *testing.T) {
	dp := newMockDataProvider()
	m, err := NewModel(Config{
		Schema:         newMockSchema(),
		Data:           dp,
		InitialHUDOpen: true,
		ColorMode:      "256",
	})
	if err != nil {
		t.Fatalf("NewModel: %v", err)
	}
	m.Update(tea.WindowSizeMsg{Width: 140, Height: 40})

	// 1. Inside network-instance vrf-cust -> scoped relative leafref for peer-group.
	m.FeedVTOutput([]byte(
		"--{ candidate shared default }--[ network-instance vrf-cust protocols bgp neighbor 192.168.100.2 ]--\r\n" +
			"A:root@leaf1# peer-group ",
	))
	runCmd(m, m.EvaluateContextNow())

	if m.ActiveView() != HUDViewGenericLeafRef {
		t.Fatalf("expected HUDViewGenericLeafRef, got %v", m.ActiveView())
	}
	if dp.lastScopeKeys["network-instance"] != "vrf-cust" {
		t.Fatalf("expected scopeKeys[network-instance]=vrf-cust, got %+v", dp.lastScopeKeys)
	}

	view := parser.StripANSI(m.View())
	for _, want := range []string{
		"Scope: network-instance=vrf-cust",
		"CUST-PEERS",
		"OBJECT PREVIEW: CUST-PEERS",
		"/network-instance[name=vrf-cust]/protocols/bgp/",
		"[group-name=CUST-PEERS]",
		"peer-as 65100",
		"import-policy [ IMPORT-CUST ]",
	} {
		if !strings.Contains(view, want) {
			t.Errorf("vrf-cust HUD view missing %q:\n%s", want, view)
		}
	}
	if strings.Contains(view, "SPINES") {
		t.Errorf("vrf-cust HUD view must not leak default VRF candidate SPINES:\n%s", view)
	}

	// 2. Switch to network-instance default -> cache key changes and refreshes immediately!
	m.FeedVTOutput([]byte(
		"\x1b[2J\x1b[H" +
			"--{ candidate shared default }--[ network-instance default protocols bgp neighbor 10.0.1.0 ]--\r\n" +
			"A:root@leaf1# peer-group ",
	))
	runCmd(m, m.EvaluateContextNow())

	if dp.lastScopeKeys["network-instance"] != "default" {
		t.Fatalf("expected scopeKeys[network-instance]=default after switch, got %+v", dp.lastScopeKeys)
	}
	defaultView := parser.StripANSI(m.View())
	for _, want := range []string{
		"Scope: network-instance=default",
		"SPINES",
		"QUARANTINE",
		"OBJECT PREVIEW: SPINES",
		"peer-as 65000",
	} {
		if !strings.Contains(defaultView, want) {
			t.Errorf("default VRF HUD view missing %q:\n%s", want, defaultView)
		}
	}
	if strings.Contains(defaultView, "CUST-PEERS") {
		t.Errorf("default VRF HUD view still contains stale CUST-PEERS:\n%s", defaultView)
	}
}

func TestXRayGenericLeafRefObjectPreview(t *testing.T) {
	dp := newMockDataProvider()
	m, err := NewModel(Config{
		Schema:         newMockSchema(),
		Data:           dp,
		InitialHUDOpen: true,
		ColorMode:      "256",
	})
	if err != nil {
		t.Fatalf("NewModel: %v", err)
	}
	m.Update(tea.WindowSizeMsg{Width: 140, Height: 40})

	// Case 1: Scoped relative leafref click (`peer-group SPINES` inside `network-instance default`).
	m.FeedVTOutput([]byte(
		"--{ running }--[ network-instance default protocols bgp ]--\r\n" +
			"A:root@leaf1# info\r\n" +
			"    neighbor 10.0.1.0 {\r\n" +
			"        peer-group SPINES\r\n" +
			"    }\r\n" +
			"--{ running }--[ network-instance default protocols bgp ]--\r\n" +
			"A:root@leaf1# ",
	))
	runCmd(m, m.EvaluateContextNow())

	// Click on "SPINES" on row 3.
	_, cmd := m.Update(tea.MouseMsg{
		X:      21,
		Y:      3,
		Button: tea.MouseButtonLeft,
		Action: tea.MouseActionPress,
	})
	runCmd(m, cmd)

	wantSpinePath := "/network-instance[name=default]/protocols/bgp/group[group-name=SPINES]"
	if len(dp.previewCalls) == 0 || dp.previewCalls[len(dp.previewCalls)-1] != wantSpinePath {
		t.Fatalf("expected GetObjectPreview(%q), got calls=%v", wantSpinePath, dp.previewCalls)
	}
	view := parser.StripANSI(m.View())
	for _, want := range []string{
		"OBJECT PREVIEW: SPINES",
		"/network-instance[name=default]/protocols/bgp/group",
		"[group-name=SPINES]",
		"peer-as 65000",
		"import-policy [ IMPORT-SPINE ]",
	} {
		if !strings.Contains(view, want) {
			t.Errorf("X-Ray view for peer-group SPINES missing %q:\n%s", want, view)
		}
	}

	// Case 2: Absolute generic leafref click (`tls-profile clab-profile` inside `system grpc-server mgmt`).
	m.FeedVTOutput([]byte(
		"\x1b[2J\x1b[H" +
			"--{ running }--[ system grpc-server mgmt ]--\r\n" +
			"A:root@leaf1# info\r\n" +
			"    admin-state enable\r\n" +
			"    tls-profile clab-profile\r\n" +
			"--{ running }--[ system grpc-server mgmt ]--\r\n" +
			"A:root@leaf1# ",
	))
	runCmd(m, m.EvaluateContextNow())

	// Click on "clab-profile" on row 3.
	_, cmd2 := m.Update(tea.MouseMsg{
		X:      20,
		Y:      3,
		Button: tea.MouseButtonLeft,
		Action: tea.MouseActionPress,
	})
	runCmd(m, cmd2)

	wantTLSPath := "/system/tls/profile[name=clab-profile]"
	if dp.previewCalls[len(dp.previewCalls)-1] != wantTLSPath {
		t.Fatalf("expected GetObjectPreview(%q), got calls=%v", wantTLSPath, dp.previewCalls)
	}
	view2 := parser.StripANSI(m.View())
	for _, want := range []string{
		"OBJECT PREVIEW: clab-profile",
		wantTLSPath,
		"authenticate-client false",
	} {
		if !strings.Contains(view2, want) {
			t.Errorf("X-Ray view for tls-profile clab-profile missing %q:\n%s", want, view2)
		}
	}
}

func TestRealtimeWatchInterfaceAndBGPLifecycle(t *testing.T) {
	type watchCall struct {
		target model.WatchTarget
		ctx    context.Context
		ch     chan model.LiveUpdate
	}

	var mu sync.Mutex
	var calls []*watchCall

	dp := newMockDataProvider()
	dp.watchFn = func(ctx context.Context, target model.WatchTarget) (<-chan model.LiveUpdate, error) {
		ch := make(chan model.LiveUpdate, 4)
		mu.Lock()
		calls = append(calls, &watchCall{target: target, ctx: ctx, ch: ch})
		mu.Unlock()
		return ch, nil
	}

	m, err := NewModel(Config{
		Schema:         newMockSchema(),
		Data:           dp,
		InitialHUDOpen: true,
		ColorMode:      "256",
	})
	if err != nil {
		t.Fatalf("NewModel: %v", err)
	}
	m.Update(tea.WindowSizeMsg{Width: 140, Height: 40})

	// 1. Enter interface context with subinterface suffix -> strips .0 and starts WatchInterface("ethernet-1/1").
	m.FeedVTOutput([]byte(
		"--{ running }--[ interface ethernet-1/1.0 ]--\r\n" +
			"A:admin@leaf1# ",
	))
	watchCmd := m.EvaluateContextNow()
	if watchCmd == nil {
		t.Fatalf("expected watch tea.Cmd to be returned for interface context")
	}

	mu.Lock()
	if len(calls) != 1 {
		mu.Unlock()
		t.Fatalf("expected 1 Watch call, got %d", len(calls))
	}
	ifCall := calls[0]
	mu.Unlock()

	if ifCall.target != (model.WatchTarget{Kind: model.WatchInterface, InterfaceName: "ethernet-1/1"}) {
		t.Fatalf("unexpected WatchTarget: %+v", ifCall.target)
	}

	// Push live interface snapshot and execute one step of watchCmd -> Update.
	ifCall.ch <- model.LiveUpdate{
		Target: ifCall.target,
		Synced: true,
		Interface: &model.LiveInterfaceState{
			Name:        "ethernet-1/1",
			AdminState:  "enable",
			OperState:   "up",
			Description: "Uplink to spine1",
			Speed:       "25G",
			MTU:         9232,
			InBps:       1_200_000,
			OutBps:      840_000,
			InErrors:    2,
			OutErrors:   0,
			InDiscards:  1,
			OutDiscards: 0,
			LLDPNeighbors: []model.LLDPNeighbor{
				{SystemName: "spine1", PortID: "ethernet-1/1", MgmtAddress: "10.255.0.10"},
			},
		},
	}
	stepCmd := func(cmd tea.Cmd) tea.Cmd {
		if cmd == nil {
			return nil
		}
		var chained tea.Cmd
		var dispatch func(msg tea.Msg)
		dispatch = func(msg tea.Msg) {
			if msg == nil {
				return
			}
			if batch, ok := msg.(tea.BatchMsg); ok {
				for _, sub := range batch {
					if sub != nil {
						dispatch(sub())
					}
				}
				return
			}
			_, next := m.Update(msg)
			if next != nil {
				chained = next
			}
		}
		dispatch(cmd())
		return chained
	}

	nextCmd := stepCmd(watchCmd)
	if nextCmd == nil {
		t.Fatalf("expected chained waitForWatchUpdate cmd after live update")
	}

	view := parser.StripANSI(m.View())
	for _, want := range []string{
		"LIVE INTERFACE (ethernet-1/1)",
		"● LIVE",
		"● up",
		"● enable",
		"25G",
		"9232",
		"Uplink to spine1",
		"Rx: 1.2 Mbps",
		"Tx: 840 kbps",
		"Err: 2/0",
		"Disc: 1/0",
		"spine1 : ethernet-1/1 (10.255.0.10)",
	} {
		if !strings.Contains(view, want) {
			t.Errorf("LIVE INTERFACE view missing %q:\n%s", want, view)
		}
	}
	// Verify live card appears in the fixed bottom dock BELOW CHILDREN (so CHILDREN never shifts vertically).
	liveIdx := strings.Index(view, "LIVE INTERFACE (ethernet-1/1)")
	childrenIdx := strings.Index(view, "CHILDREN")
	if childrenIdx >= 0 && liveIdx < childrenIdx {
		t.Errorf("expected LIVE INTERFACE card in bottom dock below CHILDREN (liveIdx=%d, childrenIdx=%d)", liveIdx, childrenIdx)
	}

	// 2. Switch to BGP context -> previous interface watch ctx MUST be canceled immediately, and WatchBGP("default") starts.
	m.FeedVTOutput([]byte(
		"\x1b[2J\x1b[H" +
			"--{ running }--[ network-instance default protocols bgp ]--\r\n" +
			"A:admin@leaf1# ",
	))
	bgpCmd := m.EvaluateContextNow()
	if bgpCmd == nil {
		t.Fatalf("expected watch tea.Cmd for BGP context")
	}

	select {
	case <-ifCall.ctx.Done():
	default:
		t.Fatalf("expected previous interface watch context to be canceled immediately on target switch")
	}

	mu.Lock()
	if len(calls) != 2 {
		mu.Unlock()
		t.Fatalf("expected 2 Watch calls, got %d", len(calls))
	}
	bgpCall := calls[1]
	mu.Unlock()

	if bgpCall.target != (model.WatchTarget{Kind: model.WatchBGP, NetworkInstance: "default"}) {
		t.Fatalf("unexpected BGP WatchTarget: %+v", bgpCall.target)
	}

	bgpCall.ch <- model.LiveUpdate{
		Target: bgpCall.target,
		Synced: true,
		BGP: &model.LiveBGPState{
			NetworkInstance:  "default",
			RouterID:         "10.255.0.1",
			AutonomousSystem: 65001,
			Neighbors: []model.LiveBGPNeighbor{
				{PeerAddress: "10.0.1.0", PeerAS: 65000, SessionState: "established", ReceivedRoutes: 12, SentRoutes: 4},
				{PeerAddress: "10.0.2.0", PeerAS: 65000, SessionState: "active", ReceivedRoutes: 0, SentRoutes: 0},
				{PeerAddress: "10.0.3.0", PeerAS: 65002, SessionState: "idle", ReceivedRoutes: 0, SentRoutes: 0},
			},
		},
	}
	stepCmd(bgpCmd)

	bgpView := parser.StripANSI(m.View())
	for _, want := range []string{
		"LIVE BGP (default)",
		"● LIVE",
		"AS 65001 • Router-ID 10.255.0.1",
		"● 10.0.1.0",
		"AS65000",
		"established",
		"12/4",
		"◯ 10.0.2.0",
		"active",
		"✕ 10.0.3.0",
		"AS65002",
		"idle",
	} {
		if !strings.Contains(bgpView, want) {
			t.Errorf("LIVE BGP view missing %q:\n%s", want, bgpView)
		}
	}

	// 3. Collapse HUD with F2 -> cancels BGP watch immediately!
	m.Update(tea.KeyMsg{Type: tea.KeyF2})
	if m.HUDOpen() {
		t.Fatalf("expected HUD closed after F2")
	}
	select {
	case <-bgpCall.ctx.Done():
	default:
		t.Fatalf("expected active BGP watch to be canceled immediately on F2 HUD collapse")
	}
	if m.LiveBGP() != nil || m.ActiveWatchTarget().Kind != "" {
		t.Fatalf("expected live watch state cleared after F2 collapse")
	}

	// 4. Re-open HUD with F2 -> restarts WatchBGP("default"), then leave context -> cancels again!
	m.Update(tea.KeyMsg{Type: tea.KeyF2})
	mu.Lock()
	if len(calls) != 3 {
		mu.Unlock()
		t.Fatalf("expected WatchBGP to restart after reopening HUD, got %d calls", len(calls))
	}
	restartedCall := calls[2]
	mu.Unlock()

	m.FeedVTOutput([]byte(
		"\x1b[2J\x1b[H" +
			"--{ running }--[ system ]--\r\n" +
			"A:admin@leaf1# ",
	))
	m.EvaluateContextNow()
	select {
	case <-restartedCall.ctx.Done():
	default:
		t.Fatalf("expected active watch to be canceled immediately when leaving BGP context")
	}
}

func TestF4LoginModalAuthFlow(t *testing.T) {
	oldProvider := newMockDataProvider()
	oldProvider.connected = false

	newProvider := newMockDataProvider()
	newProvider.connected = true
	watchStarted := make(chan model.WatchTarget, 2)
	newProvider.watchFn = func(ctx context.Context, target model.WatchTarget) (<-chan model.LiveUpdate, error) {
		watchStarted <- target
		ch := make(chan model.LiveUpdate)
		close(ch)
		return ch, nil
	}

	var attempts [][2]string
	connectFn := func(user, pass string) (model.DataProvider, error) {
		attempts = append(attempts, [2]string{user, pass})
		if user == "admin" && pass == "test-secret-pw" {
			return newProvider, nil
		}
		return nil, fmt.Errorf("authentication failed: Username or password is not valid")
	}

	m, err := NewModel(Config{
		Schema:          newMockSchema(),
		Data:            oldProvider,
		ConnectFunc:     connectFn,
		DefaultUsername: "admin",
		InitialHUDOpen:  true,
		ColorMode:       "256",
	})
	if err != nil {
		t.Fatalf("NewModel: %v", err)
	}
	m.Update(tea.WindowSizeMsg{Width: 140, Height: 40})

	var sent bytes.Buffer
	m.SetInputWriter(func(b []byte) error {
		sent.Write(b)
		return nil
	})

	// Put CLI in interface context so post-login triggers WatchInterface automatically.
	m.FeedVTOutput([]byte(
		"--{ running }--[ interface ethernet-1/1 ]--\r\n" +
			"A:admin@leaf1# ",
	))
	m.EvaluateContextNow()

	// Footer initially shows YANG-only.
	if !strings.Contains(parser.StripANSI(m.View()), "YANG-only") {
		t.Fatalf("expected YANG-only in footer before login")
	}

	// Open modal via F6 -> username pre-filled ("admin"), password empty, activeField is password.
	m.Update(tea.KeyMsg{Type: tea.KeyF6})
	if !m.AuthModalOpen() {
		t.Fatalf("expected F6 to open gNMI login modal")
	}

	// Type wrong password -> verify masked with '•', plaintext NEVER appears in View(), zero leak to PTY.
	for _, r := range "wrongpass" {
		m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{r}})
	}
	if sent.Len() != 0 {
		t.Fatalf("auth modal leaked keystrokes to PTY: %q", sent.String())
	}

	modalView := parser.StripANSI(m.View())
	if strings.Contains(modalView, "wrongpass") {
		t.Fatalf("password must be masked and never rendered in plaintext:\n%s", modalView)
	}
	if !strings.Contains(modalView, "•••••••••") {
		t.Fatalf("expected 9 masked password dots in modal:\n%s", modalView)
	}
	// Verify exact dimensions hold while modal is open.
	for i, ln := range strings.Split(m.View(), "\n") {
		if lipgloss.Width(ln) != 140 {
			t.Fatalf("modal view line %d width=%d, want 140", i, lipgloss.Width(ln))
		}
	}

	// Submit bad credentials -> modal stays open and shows red error.
	_, cmd := m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if cmd == nil {
		t.Fatalf("expected async ConnectFunc cmd on Enter")
	}
	runCmd(m, cmd)

	if !m.AuthModalOpen() {
		t.Fatalf("expected modal to remain open after bad credentials")
	}
	errView := parser.StripANSI(m.View())
	if !strings.Contains(errView, "authentication failed:") {
		t.Fatalf("expected inline auth error in modal:\n%s", errView)
	}

	// Clear password with Ctrl+U, type valid password, submit.
	m.Update(tea.KeyMsg{Type: tea.KeyCtrlU})
	for _, r := range "test-secret-pw" {
		m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{r}})
	}
	_, cmd2 := m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	runCmd(m, cmd2)

	if m.AuthModalOpen() {
		t.Fatalf("expected modal to close on successful auth")
	}
	if !m.dataConnected() {
		t.Fatalf("expected connected DataProvider after successful F4 login")
	}
	oldProvider.mu.Lock()
	wasClosed := oldProvider.closed
	oldProvider.mu.Unlock()
	if !wasClosed {
		t.Fatalf("expected previous DataProvider to be closed cleanly on swap")
	}
	if !strings.Contains(parser.StripANSI(m.View()), "gNMI ✓") {
		t.Fatalf("expected footer to update to 'gNMI ✓' after login")
	}
	select {
	case tgt := <-watchStarted:
		if tgt != (model.WatchTarget{Kind: model.WatchInterface, InterfaceName: "ethernet-1/1"}) {
			t.Fatalf("unexpected post-login watch target: %+v", tgt)
		}
	default:
		t.Fatalf("expected successful F4 login to trigger active Watch immediately")
	}

	// Verify clicking the footer 'gNMI ✓' segment also opens the login modal, and Esc closes it.
	lay := m.Layout()
	_ = m.View()
	m.Update(tea.MouseMsg{
		X:      m.footerAuthStartX + 1,
		Y:      lay.BodyH,
		Button: tea.MouseButtonLeft,
		Action: tea.MouseActionPress,
	})
	if !m.AuthModalOpen() {
		t.Fatalf("expected clicking footer auth status badge to open F4 login modal")
	}
	m.Update(tea.KeyMsg{Type: tea.KeyEsc})
	if m.AuthModalOpen() {
		t.Fatalf("expected Esc to close login modal")
	}
}

func TestHUDDividerResizeKeyboardAndMouseDrag(t *testing.T) {
	m, err := NewModel(Config{
		Schema:         newMockSchema(),
		Data:           newMockDataProvider(),
		InitialHUDOpen: true,
		ColorMode:      "256",
	})
	if err != nil {
		t.Fatalf("NewModel: %v", err)
	}
	var resizes [][2]int
	m.resizePTY = func(cols, rows int) error {
		resizes = append(resizes, [2]int{cols, rows})
		return nil
	}

	m.Update(tea.WindowSizeMsg{Width: 120, Height: 36})
	startRightW := m.Layout().RightW
	startLeftW := m.Layout().LeftW

	// Alt+[ widens HUD by +4 cols (moves divider left).
	m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'['}, Alt: true})
	if m.Layout().RightW != startRightW+4 || m.Layout().LeftW != startLeftW-4 {
		t.Fatalf("Alt+[ expected RightW=%d LeftW=%d, got %+v", startRightW+4, startLeftW-4, m.Layout())
	}
	if m.emu.Width() != m.Layout().LeftW {
		t.Fatalf("expected emu resized to %d, got %d", m.Layout().LeftW, m.emu.Width())
	}

	// Alt+] narrows HUD by -4 cols (moves divider right).
	m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{']'}, Alt: true})
	if m.Layout().RightW != startRightW || m.Layout().LeftW != startLeftW {
		t.Fatalf("Alt+] expected RightW=%d LeftW=%d, got %+v", startRightW, startLeftW, m.Layout())
	}

	// Clamp lower bound: repeated Alt+] must clamp at hudW >= 32.
	for i := 0; i < 20; i++ {
		m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{']'}, Alt: true})
	}
	if m.Layout().RightW != 32 {
		t.Fatalf("expected lower clamp RightW=32, got %d", m.Layout().RightW)
	}

	// Clamp upper bound: repeated Alt+[ must clamp so leftW >= 40 (120 - 1 - 40 = 79).
	for i := 0; i < 30; i++ {
		m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'['}, Alt: true})
	}
	if m.Layout().LeftW != 40 || m.Layout().RightW != 79 {
		t.Fatalf("expected upper clamp LeftW=40 RightW=79, got %+v", m.Layout())
	}

	// Mouse border drag on divider column: press at LeftW, drag to X=65 -> RightW = 120 - 1 - 65 = 54.
	divX := m.Layout().LeftW
	m.Update(tea.MouseMsg{X: divX, Y: 10, Button: tea.MouseButtonLeft, Action: tea.MouseActionPress})
	if !m.draggingDivider {
		t.Fatalf("expected mouse press on divider col %d to start draggingDivider", divX)
	}
	m.Update(tea.MouseMsg{X: 65, Y: 10, Button: tea.MouseButtonLeft, Action: tea.MouseActionMotion})
	if m.Layout().LeftW != 65 || m.Layout().RightW != 54 {
		t.Fatalf("expected drag to X=65 to set LeftW=65 RightW=54, got %+v", m.Layout())
	}
	if m.emu.Width() != 65 {
		t.Fatalf("expected emu width 65 after drag, got %d", m.emu.Width())
	}
	if len(resizes) == 0 || resizes[len(resizes)-1][0] != 65 {
		t.Fatalf("expected pty.Setsize callback with 65 cols, got %v", resizes)
	}

	// Release ends drag; further motion does not change layout.
	m.Update(tea.MouseMsg{X: 65, Y: 10, Button: tea.MouseButtonLeft, Action: tea.MouseActionRelease})
	if m.draggingDivider {
		t.Fatalf("expected MouseActionRelease to end draggingDivider")
	}
	m.Update(tea.MouseMsg{X: 50, Y: 10, Button: tea.MouseButtonLeft, Action: tea.MouseActionMotion})
	if m.Layout().LeftW != 65 {
		t.Fatalf("expected no resize after release, got LeftW=%d", m.Layout().LeftW)
	}
}

func TestXRayBackHistoryNavigation(t *testing.T) {
	m, err := NewModel(Config{
		Schema:         newMockSchema(),
		Data:           newMockDataProvider(),
		InitialHUDOpen: true,
		ColorMode:      "256",
	})
	if err != nil {
		t.Fatalf("NewModel: %v", err)
	}
	m.Update(tea.WindowSizeMsg{Width: 140, Height: 40})

	// 1. Left-pane click inspects /network-instance/protocols/bgp/group/import-policy.
	m.FeedVTOutput([]byte(
		"--{ running }--[ network-instance default protocols bgp ]--\r\n" +
			"A:admin@leaf1# info\r\n" +
			"    group SPINES {\r\n" +
			"        import-policy [ IMPORT-SPINE ]\r\n" +
			"    }\r\n" +
			"--{ running }--[ network-instance default protocols bgp ]--\r\n" +
			"A:admin@leaf1# ",
	))
	runCmd(m, m.EvaluateContextNow())

	_, cmd := m.Update(tea.MouseMsg{X: 26, Y: 3, Button: tea.MouseButtonLeft, Action: tea.MouseActionPress})
	runCmd(m, cmd)

	if m.XRayNode() == nil || m.XRayNode().Path != "/network-instance/protocols/bgp/group/import-policy" {
		t.Fatalf("unexpected initial XRayNode: %+v", m.XRayNode())
	}
	if m.XRayHistoryLen() != 0 {
		t.Fatalf("expected empty history on first X-Ray target, got %d", m.XRayHistoryLen())
	}
	if strings.Contains(parser.StripANSI(m.View()), "[← Back]") {
		t.Fatalf("did not expect [← Back] badge when history is empty")
	}

	// 2. Follow LeafRef -> /routing-policy/policy/name (pushes import-policy onto history!).
	m.Update(tea.KeyMsg{Type: tea.KeyCtrlCloseBracket}) // focus HUD
	m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if m.XRayNode() == nil || m.XRayNode().Path != "/routing-policy/policy/name" {
		t.Fatalf("expected LeafRef follow to /routing-policy/policy/name, got %+v", m.XRayNode())
	}
	if m.XRayHistoryLen() != 1 {
		t.Fatalf("expected history depth 1, got %d", m.XRayHistoryLen())
	}

	// 3. Inspect a 3rd schema node via Context Overview child / inspectSchemaPath (pushes /routing-policy/policy/name).
	m.inspectSchemaPath("/interface/admin-state")
	if m.XRayNode() == nil || m.XRayNode().Path != "/interface/admin-state" {
		t.Fatalf("expected /interface/admin-state, got %+v", m.XRayNode())
	}
	if m.XRayHistoryLen() != 2 {
		t.Fatalf("expected history depth 2, got %d", m.XRayHistoryLen())
	}
	view := parser.StripANSI(m.View())
	if !strings.Contains(view, "[← Back]") {
		t.Fatalf("expected clickable [← Back] badge in X-Ray header:\n%s", view)
	}

	// 4. Press Backspace while HUD focused in X-Ray -> pops back to /routing-policy/policy/name!
	m.Update(tea.KeyMsg{Type: tea.KeyBackspace})
	if m.XRayNode() == nil || m.XRayNode().Path != "/routing-policy/policy/name" {
		t.Fatalf("expected Backspace to pop to /routing-policy/policy/name, got %+v", m.XRayNode())
	}
	if m.XRayHistoryLen() != 1 {
		t.Fatalf("expected history depth 1 after Backspace, got %d", m.XRayHistoryLen())
	}

	// 5. Click the [← Back] header row -> pops back to import-policy with its cached policy preview intact!
	_ = m.View()
	backRow := -1
	for rowIdx, hit := range m.hudHits {
		if hit.kind == hudHitXRayBack {
			backRow = rowIdx
			break
		}
	}
	if backRow < 0 {
		t.Fatalf("could not find hudHitXRayBack row in hudHits")
	}
	lay := m.Layout()
	m.Update(tea.MouseMsg{X: lay.LeftW + lay.RightW - 3, Y: backRow, Button: tea.MouseButtonLeft, Action: tea.MouseActionPress})
	if m.XRayNode() == nil || m.XRayNode().Path != "/network-instance/protocols/bgp/group/import-policy" {
		t.Fatalf("expected click [← Back] to restore import-policy, got %+v", m.XRayNode())
	}
	if m.XRayHistoryLen() != 0 {
		t.Fatalf("expected empty history after popping back to root, got %d", m.XRayHistoryLen())
	}
	if !strings.Contains(parser.StripANSI(m.View()), "POLICY: IMPORT-SPINE") {
		t.Fatalf("expected restored X-Ray entry to preserve referenced policy preview")
	}
}

func TestSoftWrappedMidTokenContextAndFooter(t *testing.T) {
	m, err := NewModel(Config{
		Schema:         newMockSchema(),
		Data:           newMockDataProvider(),
		InitialHUDOpen: true,
		ColorMode:      "256",
	})
	if err != nil {
		t.Fatalf("NewModel: %v", err)
	}
	// Choose terminal size so left pane is 80 cols wide (total 128 -> HUD 48 -> Left 79; let's check exact LeftW!).
	m.Update(tea.WindowSizeMsg{Width: 128, Height: 30})
	leftW := m.Layout().LeftW

	// Craft a real SR Linux candidate header that wraps mid-token right between "192" and ".168.100.2" at column leftW!
	prefix := "--{ candidate shared default }--[ network-instance vrf-cust protocols bgp neighbor 192"
	// Pad spaces before the path or adjust VRF name so "192" lands at the exact right edge of the left pane.
	baseStart := "--{ candidate shared default }--[ network-instance "
	baseEnd := " protocols bgp neighbor 192"
	padLen := leftW - len(baseStart) - len(baseEnd)
	if padLen < 1 {
		t.Fatalf("unexpectedly small leftW=%d", leftW)
	}
	vrfName := strings.Repeat("v", padLen)
	fullHeader := baseStart + vrfName + baseEnd + ".168.100.2 ]--"
	if len(baseStart+vrfName+baseEnd) != leftW {
		t.Fatalf("header split alignment mismatch: prefix len=%d leftW=%d", len(baseStart+vrfName+baseEnd), leftW)
	}
	_ = prefix

	m.FeedVTOutput([]byte(fullHeader + "\r\nA:admin@leaf1# "))
	runCmd(m, m.EvaluateContextNow())

	joinedPath := strings.Join(m.CLIContext().ActivePath, "/")
	if !strings.Contains(joinedPath, "neighbor/192.168.100.2") {
		t.Fatalf("expected intact wrapped IP 192.168.100.2 in ActivePath, got %q (leftW=%d)", joinedPath, leftW)
	}
	if strings.Contains(joinedPath, "192/.168") {
		t.Fatalf("mid-token soft-wrap corrupted IP address into %q", joinedPath)
	}

	// Verify footer omits redundant CLI path breadcrumb while keeping brand, datastore, and backend.
	viewLines := strings.Split(parser.StripANSI(m.View()), "\n")
	footerLine := viewLines[len(viewLines)-1]
	if strings.Contains(footerLine, "192.168.100.2") || strings.Contains(footerLine, "network-instance") {
		t.Fatalf("expected footer not to display redundant path breadcrumb, got: %q", footerLine)
	}
	if !strings.Contains(footerLine, "srl-hud") || !strings.Contains(footerLine, "candidate") {
		t.Fatalf("expected brand and datastore in footer, got: %q", footerLine)
	}

	// Verify Alt+Click on the active wrapped prompt header row resolves intact 192.168.100.2!
	_, cmd := m.Update(tea.MouseMsg{X: 2, Y: 1, Alt: true, Button: tea.MouseButtonLeft, Action: tea.MouseActionPress})
	runCmd(m, cmd)
	if m.XRayTarget() == nil || !strings.Contains(m.XRayTarget().ReconstructedPath, "192.168.100.2") {
		t.Fatalf("expected ResolveClickedLineWithWidth to preserve 192.168.100.2, got %+v", m.XRayTarget())
	}
}

func TestTerminalSafeResizeShortcutsAndDividerGrip(t *testing.T) {
	m, err := NewModel(Config{
		Schema:         newMockSchema(),
		Data:           newMockDataProvider(),
		InitialHUDOpen: true,
		ColorMode:      "256",
	})
	if err != nil {
		t.Fatalf("NewModel: %v", err)
	}
	m.Update(tea.WindowSizeMsg{Width: 140, Height: 40})
	initRight := m.Layout().RightW

	// Alt+= widens right HUD by +4 cols; Alt+- narrows it back by -4 cols.
	m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'='}, Alt: true})
	if m.Layout().RightW != initRight+4 {
		t.Fatalf("Alt+= RightW = %d, want %d", m.Layout().RightW, initRight+4)
	}
	m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'-'}, Alt: true})
	if m.Layout().RightW != initRight {
		t.Fatalf("Alt+- RightW = %d, want %d", m.Layout().RightW, initRight)
	}

	// Alt+, widens right HUD (+4) and Alt+. narrows it (-4).
	m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{','}, Alt: true})
	if m.Layout().RightW != initRight+4 {
		t.Fatalf("Alt+, RightW = %d, want %d", m.Layout().RightW, initRight+4)
	}
	m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'.'}, Alt: true})
	if m.Layout().RightW != initRight {
		t.Fatalf("Alt+. RightW = %d, want %d", m.Layout().RightW, initRight)
	}

	// Verify subtle center drag grip '┃' renders on the divider.
	if !strings.Contains(m.View(), "┃") {
		t.Fatalf("expected draggable divider grip glyph '┃' in rendered view")
	}
}

func TestRefocusSafeLeftPaneClick(t *testing.T) {
	m, err := NewModel(Config{
		Schema:         newMockSchema(),
		Data:           newMockDataProvider(),
		InitialHUDOpen: true,
		ColorMode:      "256",
	})
	if err != nil {
		t.Fatalf("NewModel: %v", err)
	}
	m.Update(tea.WindowSizeMsg{Width: 140, Height: 30})
	m.FeedVTOutput([]byte(
		"--{ running }--[ / ]--\r\n" +
			"A:root@leaf1# info interface ethernet-1/1\r\n" +
			"    description \"Uplink to spine1\"\r\n" +
			"--{ running }--[ / ]--\r\n" +
			"A:root@leaf1# ",
	))
	runCmd(m, m.EvaluateContextNow())

	// 1. Focus HUD, then click back on output text in left pane -> ONLY refocuses CLI, stays on Context tab!
	m.Update(tea.KeyMsg{Type: tea.KeyCtrlCloseBracket})
	if m.Focus() != FocusHUD {
		t.Fatalf("expected FocusHUD")
	}
	_, cmd := m.Update(tea.MouseMsg{X: 8, Y: 2, Button: tea.MouseButtonLeft, Action: tea.MouseActionPress})
	runCmd(m, cmd)
	if m.Focus() != FocusCLI {
		t.Fatalf("expected click back to restore FocusCLI")
	}
	if m.ActiveTab() != HUDTabContext {
		t.Fatalf("refocusing CLI from HUD should NOT switch to X-Ray, got tab=%v", m.ActiveTab())
	}

	// 2. Clicking blank margin to the right of text on row 2 should NOT trigger X-Ray.
	_, cmd = m.Update(tea.MouseMsg{X: 60, Y: 2, Button: tea.MouseButtonLeft, Action: tea.MouseActionPress})
	runCmd(m, cmd)
	if m.ActiveTab() != HUDTabContext {
		t.Fatalf("clicking empty margin past text should NOT switch to X-Ray, got tab=%v", m.ActiveTab())
	}

	// 3. Clicking the active live prompt row (row 4) or its header (row 3) should NOT trigger X-Ray.
	_, cmd = m.Update(tea.MouseMsg{X: 5, Y: 4, Button: tea.MouseButtonLeft, Action: tea.MouseActionPress})
	runCmd(m, cmd)
	if m.ActiveTab() != HUDTabContext {
		t.Fatalf("clicking active prompt row should NOT switch to X-Ray, got tab=%v", m.ActiveTab())
	}

	// 4. Clicking directly on output text ("description") while already in FocusCLI DOES open X-Ray!
	_, cmd = m.Update(tea.MouseMsg{X: 8, Y: 2, Button: tea.MouseButtonLeft, Action: tea.MouseActionPress})
	runCmd(m, cmd)
	if m.ActiveTab() != HUDTabXRay {
		t.Fatalf("expected direct click on output text to open X-Ray, got tab=%v", m.ActiveTab())
	}
}

func TestDatastoreModeAwarenessStateRunningCandidate(t *testing.T) {
	dp := newMockDataProvider()
	dp.stateValues["/interface[name=ethernet-1/1]/description"] = "Uplink to spine1"

	m, err := NewModel(Config{
		Schema:         newMockSchema(),
		Data:           dp,
		InitialHUDOpen: true,
		ColorMode:      "256",
	})
	if err != nil {
		t.Fatalf("NewModel: %v", err)
	}
	m.Update(tea.WindowSizeMsg{Width: 140, Height: 30})

	// State mode: parses DatastoreState, renders [STATE] banner & footer badge, sorts RO children first.
	m.FeedVTOutput([]byte(
		"--{ state }--[ interface ethernet-1/1 ]--\r\n" +
			"A:root@leaf1# info\r\n" +
			"    description \"Uplink to spine1\"\r\n" +
			"--{ state }--[ interface ethernet-1/1 ]--\r\n" +
			"A:root@leaf1# ",
	))
	runCmd(m, m.EvaluateContextNow())

	if m.CLIContext().Datastore != model.DatastoreState {
		t.Fatalf("expected Datastore=%q, got %q", model.DatastoreState, m.CLIContext().Datastore)
	}
	children := m.visibleOverviewChildren()
	if len(children) < 2 || children[0].Config {
		t.Fatalf("expected RO state child sorted first in state mode, got %+v", children)
	}
	view := parser.StripANSI(m.View())
	for _, want := range []string{"[STATE]", "Read-only operational state", "RO first"} {
		if !strings.Contains(view, want) {
			t.Errorf("state mode view missing %q:\n%s", want, view)
		}
	}

	// Clicking output in state mode passes DatastoreState to GetDatastoreValue and labels "State value:".
	_, cmd := m.Update(tea.MouseMsg{X: 8, Y: 2, Button: tea.MouseButtonLeft, Action: tea.MouseActionPress})
	runCmd(m, cmd)
	dp.mu.Lock()
	gotMode := dp.lastDatastoreMode
	dp.mu.Unlock()
	if gotMode != model.DatastoreState {
		t.Fatalf("GetDatastoreValue datastoreMode = %q, want %q", gotMode, model.DatastoreState)
	}
	xrayView := parser.StripANSI(m.View())
	if !strings.Contains(xrayView, "State value:") {
		t.Fatalf("expected X-Ray in state mode to label 'State value:', got:\n%s", xrayView)
	}
}

func TestFuzzyYANGSearchEnumCardPostCommitAndLiveVRF(t *testing.T) {
	dp := newMockDataProvider()
	var invalidateCalls int
	dp.stateValues["/interface[name=ethernet-1/1]"] = "admin-state enable\ndescription \"Uplink to spine1\"\nsubinterface 0\n  admin-state enable"

	niCh := make(chan model.LiveUpdate, 4)
	dp.watchFn = func(ctx context.Context, target model.WatchTarget) (<-chan model.LiveUpdate, error) {
		if target.Kind == model.WatchNetworkInstance {
			niCh <- model.LiveUpdate{
				Target: target,
				Synced: true,
				NetworkInstance: &model.LiveNetworkInstanceState{
					Name:        target.NetworkInstance,
					Type:        "ip-vrf",
					AdminState:  "enable",
					OperState:   "up",
					RouterID:    "10.255.100.1",
					Description: "Customer A L3 VRF",
					Protocols:   []string{"BGP"},
					Interfaces: []model.LiveNIInterface{
						{Name: "ethernet-1/3.100", OperState: "down", IPv4: "192.168.100.1/24"},
						{Name: "lo0.0", OperState: "up", IPv4: "10.255.100.1/32"},
					},
				},
			}
			close(niCh)
			return niCh, nil
		}
		ch := make(chan model.LiveUpdate)
		close(ch)
		return ch, nil
	}

	m, err := NewModel(Config{
		Schema:         newMockSchema(),
		Data:           dp,
		InitialHUDOpen: true,
		ColorMode:      "256",
	})
	if err != nil {
		t.Fatalf("NewModel: %v", err)
	}
	m.Update(tea.WindowSizeMsg{Width: 140, Height: 40})

	var sent bytes.Buffer
	m.SetInputWriter(func(b []byte) error {
		sent.Write(b)
		return nil
	})

	// 1. F4 opens YANG Search; typing filters results; Tab inserts CLI path; Enter opens X-Ray.
	m.Update(tea.KeyMsg{Type: tea.KeyF4})
	if !m.SearchOpen() {
		t.Fatalf("expected F4 to open YANG search")
	}
	for _, r := range "import-policy" {
		m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{r}})
	}
	searchView := parser.StripANSI(m.View())
	if !strings.Contains(searchView, "YANG SCHEMA SEARCH") || !strings.Contains(searchView, "import-policy") {
		t.Fatalf("expected search view to show import-policy result:\n%s", searchView)
	}
	m.Update(tea.KeyMsg{Type: tea.KeyTab})
	if m.SearchOpen() {
		t.Fatalf("expected Tab to close search")
	}
	if !strings.Contains(sent.String(), "/ network-instance protocols bgp group import-policy ") {
		t.Fatalf("Tab inserted %q, want CLI path", sent.String())
	}

	// Open search again and press Enter -> opens in X-Ray.
	m.Update(tea.KeyMsg{Type: tea.KeyF4})
	for _, r := range "admin-state" {
		m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{r}})
	}
	m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if m.SearchOpen() || m.ActiveTab() != HUDTabXRay || m.XRayNode() == nil || m.XRayNode().Name != "admin-state" {
		t.Fatalf("expected Enter in search to open admin-state in X-Ray, got tab=%v node=%+v", m.ActiveTab(), m.XRayNode())
	}

	// 2. Live enum card: typing `admin-state ` shows [1] enable (default) / [2] disable and Alt+1 inserts `enable `.
	m.activeTab = HUDTabContext
	sent.Reset()
	m.FeedVTOutput([]byte("\x1b[2J\x1b[H--{ * candidate shared default }--[ interface ethernet-1/1 ]--\r\nA:root@leaf1# admin-state "))
	runCmd(m, m.EvaluateContextNow())
	if m.ActiveView() != HUDViewEnumOrConstraint {
		t.Fatalf("expected HUDViewEnumOrConstraint for admin-state, got %v", m.ActiveView())
	}
	enumView := parser.StripANSI(m.View())
	for _, want := range []string{"VALID VALUES (enum)", "[1] enable", "(default)", "[2] disable"} {
		if !strings.Contains(enumView, want) {
			t.Errorf("enum card missing %q:\n%s", want, enumView)
		}
	}
	m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'1'}, Alt: true})
	if sent.String() != "enable " {
		t.Fatalf("Alt+1 in enum view injected %q, want %q", sent.String(), "enable ")
	}

	// 3. Instant post-commit refresh (Dirty: true -> false) + Live VRF card inside /network-instance vrf-cust.
	m.ifacesFetchedAt = time.Now()
	m.FeedVTOutput([]byte("\x1b[2J\x1b[H--{ candidate shared default }--[ network-instance vrf-cust ]--\r\nA:root@leaf1# "))
	cmd := m.EvaluateContextNow()
	if !m.ifacesFetchedAt.IsZero() {
		t.Fatalf("expected Dirty true->false transition to invalidate interface cache timestamp")
	}
	_ = invalidateCalls
	// Pump one watch update from niCh manually.
	runCmd(m, cmd)
	if m.ActiveWatchTarget().Kind != model.WatchNetworkInstance || m.ActiveWatchTarget().NetworkInstance != "vrf-cust" {
		t.Fatalf("expected WatchNetworkInstance(vrf-cust), got %+v", m.ActiveWatchTarget())
	}
	if m.LiveNetworkInstance() == nil {
		t.Fatalf("expected LiveNetworkInstance snapshot to be populated")
	}
	vrfView := parser.StripANSI(m.View())
	for _, want := range []string{"LIVE VRF (vrf-cust)", "● LIVE", "ip-vrf", "10.255.100.1", "BGP", "lo0.0"} {
		if !strings.Contains(vrfView, want) {
			t.Errorf("VRF live card missing %q:\n%s", want, vrfView)
		}
	}

	// 4. Multi-line X-Ray structured value renders cleanly as syntax-accented block (no raw JSON).
	m.activeTab = HUDTabXRay
	m.xrayDatastore = model.DatastoreRunning
	m.xrayStateValue = "admin-state enable\ndescription \"Uplink to spine1\"\nsubinterface 0\n  admin-state enable"
	m.xrayStateLoading = false
	structuredView := parser.StripANSI(m.View())
	for _, want := range []string{"RUNNING CFG", "admin-state enable", "subinterface 0"} {
		if !strings.Contains(structuredView, want) {
			t.Errorf("structured X-Ray block missing %q:\n%s", want, structuredView)
		}
	}
}

func TestProtocolCardsOSPFISISVXLANAndROFilterToggle(t *testing.T) {
	dp := newMockDataProvider()
	dp.watchFn = func(ctx context.Context, target model.WatchTarget) (<-chan model.LiveUpdate, error) {
		ch := make(chan model.LiveUpdate, 1)
		switch target.Kind {
		case model.WatchOSPF:
			ch <- model.LiveUpdate{
				Target: target,
				Synced: true,
				OSPF: &model.LiveOSPFState{
					NetworkInstance: target.NetworkInstance,
					InstanceFilter:  target.InstanceName,
					Instances: []model.LiveOSPFInstance{{
						Name: "main", Version: "ospf-v2", AdminState: "enable", RouterID: "10.255.0.1",
						AreaCount: 1, InterfaceCount: 2,
						Neighbors: []model.LiveOSPFNeighbor{{RouterID: "10.255.0.2", AreaID: "0.0.0.0", InterfaceName: "ethernet-1/1.0", AdjacencyState: "full"}},
					}},
				},
			}
		case model.WatchISIS:
			ch <- model.LiveUpdate{
				Target: target,
				Synced: true,
				ISIS: &model.LiveISISState{
					NetworkInstance: target.NetworkInstance,
					InstanceFilter:  target.InstanceName,
					Instances: []model.LiveISISInstance{{
						Name: "underlay", AdminState: "enable", LevelCapability: "L2", NETs: []string{"49.0001.0102.5500.0001.00"},
						InterfaceCount: 2,
						Adjacencies:    []model.LiveISISAdjacency{{SystemID: "0102.5500.0002", Hostname: "spine1", InterfaceName: "ethernet-1/1.0", Level: "L2", State: "up"}},
					}},
				},
			}
		case model.WatchVXLAN:
			ch <- model.LiveUpdate{
				Target: target,
				Synced: true,
				VXLAN: &model.LiveVXLANState{
					TunnelInterface: target.TunnelInterface,
					IndexFilter:     target.VXLANIndex,
					Interfaces: []model.LiveVXLANInterface{{
						Index: "100", Name: "vxlan1.100", Type: "bridged", OperState: "up",
						IngressVNI: 10100, SourceIP: "use-system-ipv4-address", NetworkInstance: "mac-vrf-100",
					}},
				},
			}
		}
		close(ch)
		return ch, nil
	}

	// Extend mock schema with ospf, isis, and tunnel-interface nodes.
	sc := newMockSchema()
	sc.nodes["/network-instance/protocols/ospf"] = &model.SchemaNode{Path: "/network-instance/protocols/ospf", Name: "ospf", Kind: model.NodeKindContainer, Config: true}
	sc.nodes["/network-instance/protocols/ospf/instance"] = &model.SchemaNode{Path: "/network-instance/protocols/ospf/instance", Name: "instance", Kind: model.NodeKindList, Keys: []string{"name"}, Config: true}
	sc.nodes["/network-instance/protocols/isis"] = &model.SchemaNode{Path: "/network-instance/protocols/isis", Name: "isis", Kind: model.NodeKindContainer, Config: true}
	sc.nodes["/network-instance/protocols/isis/instance"] = &model.SchemaNode{Path: "/network-instance/protocols/isis/instance", Name: "instance", Kind: model.NodeKindList, Keys: []string{"name"}, Config: true}
	sc.nodes["/tunnel-interface"] = &model.SchemaNode{Path: "/tunnel-interface", Name: "tunnel-interface", Kind: model.NodeKindList, Keys: []string{"name"}, Config: true}
	sc.nodes["/tunnel-interface/vxlan-interface"] = &model.SchemaNode{Path: "/tunnel-interface/vxlan-interface", Name: "vxlan-interface", Kind: model.NodeKindList, Keys: []string{"index"}, Config: true}

	m, err := NewModel(Config{Schema: sc, Data: dp, InitialHUDOpen: true, ColorMode: "256"})
	if err != nil {
		t.Fatalf("NewModel: %v", err)
	}
	m.Update(tea.WindowSizeMsg{Width: 140, Height: 40})

	// 1. OSPF Live Card
	m.FeedVTOutput([]byte("--{ running }--[ network-instance default protocols ospf instance main ]--\r\nA:root@leaf1# "))
	runCmd(m, m.EvaluateContextNow())
	if m.ActiveWatchTarget().Kind != model.WatchOSPF || m.LiveOSPF() == nil {
		t.Fatalf("expected WatchOSPF(default/main), got target=%+v live=%+v", m.ActiveWatchTarget(), m.LiveOSPF())
	}
	ospfView := parser.StripANSI(m.View())
	for _, want := range []string{"LIVE OSPF (default/main)", "ospf-v2", "10.255.0.2", "full"} {
		if !strings.Contains(ospfView, want) {
			t.Errorf("OSPF card missing %q:\n%s", want, ospfView)
		}
	}

	// 2. IS-IS Live Card
	m.FeedVTOutput([]byte("\x1b[2J\x1b[H--{ running }--[ network-instance default protocols isis instance underlay ]--\r\nA:root@leaf1# "))
	runCmd(m, m.EvaluateContextNow())
	if m.ActiveWatchTarget().Kind != model.WatchISIS || m.LiveISIS() == nil {
		t.Fatalf("expected WatchISIS(default/underlay), got target=%+v live=%+v", m.ActiveWatchTarget(), m.LiveISIS())
	}
	isisView := parser.StripANSI(m.View())
	for _, want := range []string{"LIVE IS-IS (default/underlay)", "49.0001.0102.5500.0001.00", "spine1", "L2"} {
		if !strings.Contains(isisView, want) {
			t.Errorf("IS-IS card missing %q:\n%s", want, isisView)
		}
	}

	// 3. VXLAN Tunnel-Interface Live Card
	m.FeedVTOutput([]byte("\x1b[2J\x1b[H--{ running }--[ tunnel-interface vxlan1 vxlan-interface 100 ]--\r\nA:root@leaf1# "))
	runCmd(m, m.EvaluateContextNow())
	if m.ActiveWatchTarget().Kind != model.WatchVXLAN || m.LiveVXLAN() == nil {
		t.Fatalf("expected WatchVXLAN(vxlan1.100), got target=%+v live=%+v", m.ActiveWatchTarget(), m.LiveVXLAN())
	}
	vxlanView := parser.StripANSI(m.View())
	for _, want := range []string{"LIVE VXLAN (vxlan1.100)", "VNI 10100", "bridged", "[mac-vrf-100]"} {
		if !strings.Contains(vxlanView, want) {
			t.Errorf("VXLAN card missing %q:\n%s", want, vxlanView)
		}
	}

	// 4. Smart RO state-only filtering in running/candidate modes + View All toggle ('a' / Alt+A / click).
	m.FeedVTOutput([]byte("\x1b[2J\x1b[H--{ candidate shared default }--[ interface ethernet-1/1 ]--\r\nA:root@leaf1# "))
	runCmd(m, m.EvaluateContextNow())
	children, hidden := m.visibleOverviewChildrenWithHiddenCount()
	if hidden != 1 {
		t.Fatalf("expected 1 hidden RO child (oper-state) in candidate mode, got hidden=%d children=%d", hidden, len(children))
	}
	for _, ch := range children {
		if !ch.Config {
			t.Fatalf("RO child %q should be hidden by default in candidate mode", ch.Name)
		}
	}
	if !strings.Contains(parser.StripANSI(m.View()), "[+1 RO · a]") {
		t.Fatalf("expected [+1 RO · a] toggle badge in candidate view")
	}

	// Alt+A toggles View All ON -> oper-state now visible and badge switches to [Hide RO · a].
	m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'a'}, Alt: true})
	if !m.ShowAllSchemaNodes() {
		t.Fatalf("expected Alt+A to enable ShowAllSchemaNodes")
	}
	childrenAll, hiddenAll := m.visibleOverviewChildrenWithHiddenCount()
	if hiddenAll != 0 || len(childrenAll) != len(children)+1 {
		t.Fatalf("expected all children visible after Alt+A, got hidden=%d len=%d", hiddenAll, len(childrenAll))
	}
	if !strings.Contains(parser.StripANSI(m.View()), "[Hide RO · a]") {
		t.Fatalf("expected [Hide RO · a] badge when ShowAllSchemaNodes is true")
	}
}

func TestUniversalListKeyInstancesAndIdentityRefChoices(t *testing.T) {
	dp := newMockDataProvider()
	dp.scopedLeafRefs["/network-instance/protocols/ospf/instance/name|network-instance=default"] = []model.LeafRefCandidate{
		{
			Value:        "main",
			Summary:      "ospf-v2",
			Tag:          "ni: default",
			ConcretePath: "/network-instance[name=default]/protocols/ospf/instance[name=main]",
			PreviewLines: []string{"admin-state enable", "router-id 10.255.0.1", "version ospf-v2"},
		},
	}

	sc := newMockSchema()
	sc.nodes["/network-instance/protocols/ospf"] = &model.SchemaNode{Path: "/network-instance/protocols/ospf", Name: "ospf", Kind: model.NodeKindContainer, Config: true}
	sc.nodes["/network-instance/protocols/ospf/instance"] = &model.SchemaNode{Path: "/network-instance/protocols/ospf/instance", Name: "instance", Kind: model.NodeKindList, Keys: []string{"name"}, Config: true}
	sc.nodes["/network-instance/protocols/ospf/instance/name"] = &model.SchemaNode{Path: "/network-instance/protocols/ospf/instance/name", Name: "name", Kind: model.NodeKindLeaf, DataType: "string", Config: true}
	sc.nodes["/network-instance/protocols/ospf/instance/version"] = &model.SchemaNode{
		Path: "/network-instance/protocols/ospf/instance/version", Name: "version", Kind: model.NodeKindLeaf,
		DataType: "identityref (ospf-version)", Enums: []string{"ospf-v2", "ospf-v3"}, Mandatory: true, Config: true,
		Description: "The version that this ospf instance supports.",
	}
	sc.nodes["/network-instance/protocols/bgp/afi-safi"] = &model.SchemaNode{Path: "/network-instance/protocols/bgp/afi-safi", Name: "afi-safi", Kind: model.NodeKindList, Keys: []string{"afi-safi-name"}, Config: true}
	sc.nodes["/network-instance/protocols/bgp/afi-safi/afi-safi-name"] = &model.SchemaNode{
		Path: "/network-instance/protocols/bgp/afi-safi/afi-safi-name", Name: "afi-safi-name", Kind: model.NodeKindLeaf,
		DataType: "identityref (afi-safi-type)", Enums: []string{"evpn", "ipv4-unicast", "ipv6-unicast"}, Config: true,
	}

	m, err := NewModel(Config{Schema: sc, Data: dp, InitialHUDOpen: true, ColorMode: "256"})
	if err != nil {
		t.Fatalf("NewModel: %v", err)
	}
	m.Update(tea.WindowSizeMsg{Width: 140, Height: 40})

	// 1. Typing a non-leafref list key (`instance `) queries existing instances scoped to network-instance=default!
	m.FeedVTOutput([]byte("--{ running }--[ network-instance default protocols ospf ]--\r\nA:root@leaf1# instance "))
	runCmd(m, m.EvaluateContextNow())
	if m.ActiveView() != HUDViewGenericLeafRef || !m.resolved.IsListKeyLookup {
		t.Fatalf("expected IsListKeyLookup HUDViewGenericLeafRef, got view=%v isListKey=%v", m.ActiveView(), m.resolved.IsListKeyLookup)
	}
	instView := parser.StripANSI(m.View())
	for _, want := range []string{"EXISTING INSTANCES (list key)", "Scope: network-instance=default", "[1] main", "version ospf-v2"} {
		if !strings.Contains(instView, want) {
			t.Errorf("existing instances view missing %q:\n%s", want, instView)
		}
	}

	// 2. Typing an identityref leaf (`version `) surfaces VALID VALUES (identityref) with ospf-v2 / ospf-v3!
	m.FeedVTOutput([]byte("\x1b[2J\x1b[H--{ candidate shared default }--[ network-instance default protocols ospf instance main ]--\r\nA:root@leaf1# version "))
	runCmd(m, m.EvaluateContextNow())
	if m.ActiveView() != HUDViewEnumOrConstraint {
		t.Fatalf("expected HUDViewEnumOrConstraint for identityref version, got %v", m.ActiveView())
	}
	verView := parser.StripANSI(m.View())
	for _, want := range []string{"VALID VALUES (identityref)", "[1] ospf-v2", "[2] ospf-v3"} {
		if !strings.Contains(verView, want) {
			t.Errorf("identityref version view missing %q:\n%s", want, verView)
		}
	}

	// 3. Typing an identityref-keyed list (`afi-safi `) surfaces VALID VALUES (identityref) for the key leaf!
	m.FeedVTOutput([]byte("\x1b[2J\x1b[H--{ candidate shared default }--[ network-instance default protocols bgp ]--\r\nA:root@leaf1# afi-safi "))
	runCmd(m, m.EvaluateContextNow())
	if m.ActiveView() != HUDViewEnumOrConstraint {
		t.Fatalf("expected HUDViewEnumOrConstraint for identityref-keyed list afi-safi, got %v", m.ActiveView())
	}
	afiView := parser.StripANSI(m.View())
	for _, want := range []string{"VALID VALUES (identityref)", "[1] evpn", "[2] ipv4-unicast", "[3] ipv6-unicast"} {
		if !strings.Contains(afiView, want) {
			t.Errorf("afi-safi key identityref view missing %q:\n%s", want, afiView)
		}
	}
}

func TestCalmUXTwoZonePinHelpLiveChildXRay(t *testing.T) {
	dp := newMockDataProvider()
	dp.stateValues["/interface[name=ethernet-1/1]/description"] = "Uplink to spine1"

	var watchedTargets []model.WatchTarget
	dp.watchFn = func(ctx context.Context, target model.WatchTarget) (<-chan model.LiveUpdate, error) {
		watchedTargets = append(watchedTargets, target)
		ch := make(chan model.LiveUpdate, 1)
		switch target.Kind {
		case model.WatchBGP:
			ch <- model.LiveUpdate{
				Target: target,
				Synced: true,
				BGP: &model.LiveBGPState{
					NetworkInstance:  target.NetworkInstance,
					AutonomousSystem: 65001,
					RouterID:         "10.0.0.1",
					Neighbors: []model.LiveBGPNeighbor{
						{PeerAddress: "10.0.0.11", PeerAS: 65000, SessionState: "established", ReceivedRoutes: 4, SentRoutes: 4},
					},
				},
			}
		case model.WatchInterface:
			ch <- model.LiveUpdate{
				Target: target,
				Synced: true,
				Interface: &model.LiveInterfaceState{
					Name:       target.InterfaceName,
					AdminState: "enable",
					OperState:  "up",
					Speed:      "100G",
				},
			}
		}
		close(ch)
		return ch, nil
	}

	var injected string
	m, err := NewModel(Config{
		Schema:         newMockSchema(),
		Data:           dp,
		InitialHUDOpen: true,
		ColorMode:      "none",
		Version:        "0.1.0-test",
	})
	if err != nil {
		t.Fatalf("NewModel: %v", err)
	}
	m.writeInput = func(b []byte) error {
		injected += string(b)
		return nil
	}
	m.Update(tea.WindowSizeMsg{Width: 140, Height: 40})

	// 1. Two-Zone Persistent Live Card: inside BGP, typing `import-policy ` keeps LIVE BGP
	//    anchored in the Top Zone while opening ROUTING POLICIES in the Bottom Zone!
	m.FeedVTOutput([]byte("--{ candidate shared default }--[ network-instance default protocols bgp ]--\r\nA:root@leaf1# import-policy "))
	runCmd(m, m.EvaluateContextNow())
	if m.ActiveView() != HUDViewPolicyLeafRef {
		t.Fatalf("expected HUDViewPolicyLeafRef, got %v", m.ActiveView())
	}
	twoZoneView := parser.StripANSI(m.View())
	for _, want := range []string{"LIVE BGP (default)", "10.0.0.11", "ROUTING POLICIES", "IMPORT-SPINE"} {
		if !strings.Contains(twoZoneView, want) {
			t.Errorf("two-zone view missing %q (live card must stay pinned during assist):\n%s", want, twoZoneView)
		}
	}

	// 2. X-Ray Hint Badge: switching to 2:X-Ray while assist hints are active keeps X-Ray open
	//    and shows a highlighted `1:Context •N` count pill in the tab header.
	m.activeTab = HUDTabXRay
	xrayTabView := parser.StripANSI(m.View())
	if !strings.Contains(xrayTabView, "1:Context •3") {
		t.Errorf("expected '1:Context •3' hint badge on tab while on X-Ray, got:\n%s", xrayTabView)
	}
	m.activeTab = HUDTabContext

	// 3. Partial-Key Watch Stability: typing `interface eth` (mid-word, no trailing space)
	//    must NOT start a gNMI watch for partial token "eth".
	watchedTargets = nil
	m.FeedVTOutput([]byte("\x1b[2J\x1b[H--{ running }--[ ]--\r\nA:root@leaf1# interface eth"))
	runCmd(m, m.EvaluateContextNow())
	for _, wt := range watchedTargets {
		if wt.InterfaceName == "eth" {
			t.Fatalf("unexpected Watch triggered for partial mid-word key %+v", wt)
		}
	}

	// Completing the key with a space/prompt cleanly triggers WatchInterface("ethernet-1/1").
	m.FeedVTOutput([]byte("\x1b[2J\x1b[H--{ running }--[ interface ethernet-1/1 ]--\r\nA:root@leaf1# "))
	runCmd(m, m.EvaluateContextNow())
	if m.liveInterface == nil || m.liveInterface.Name != "ethernet-1/1" {
		t.Fatalf("expected liveInterface for ethernet-1/1, got %+v", m.liveInterface)
	}

	// 4. Live Child X-Ray + [i] Insert: clicking/activating child `description` under ethernet-1/1
	//    fetches its concrete live value in X-Ray and supports pressing 'i' to type it into CLI.
	descNode, _ := m.cfg.Schema.Lookup("/interface/description")
	runCmd(m, m.inspectChildSchemaPath(descNode))
	childXRayView := parser.StripANSI(m.View())
	for _, want := range []string{"Running cfg:", "Uplink to spine1", "[i] Type 'description' into CLI"} {
		if !strings.Contains(childXRayView, want) {
			t.Errorf("live child X-Ray view missing %q:\n%s", want, childXRayView)
		}
	}
	m.focus = FocusHUD
	m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'i'}})
	if !strings.Contains(injected, "description ") || m.Focus() != FocusCLI {
		t.Fatalf("expected 'i' in X-Ray to inject 'description ' and return focus to CLI, injected=%q focus=%v", injected, m.Focus())
	}

	// 6. Focus-Tinted Divider (┃) + F1 Quick Help + Esc dismiss.
	m.Update(tea.KeyMsg{Type: tea.KeyCtrlCloseBracket})
	if m.Focus() != FocusHUD {
		t.Fatalf("expected Ctrl+] to focus HUD")
	}
	focusedView := parser.StripANSI(m.View())
	if strings.Contains(focusedView, "\n--{") && !strings.Contains(focusedView, "┃") {
		t.Errorf("expected bold ┃ divider when HUD is focused")
	}
	m.Update(tea.KeyMsg{Type: tea.KeyF1})
	if !m.HelpOpen() {
		t.Fatalf("expected F1 to open Quick Help")
	}
	helpView := parser.StripANSI(m.View())
	for _, want := range []string{"QUICK HELP", "GLOBAL SHORTCUTS", "WHEN HUD IS FOCUSED", "▼"} {
		if !strings.Contains(helpView, want) {
			t.Errorf("F1 Quick Help view missing %q:\n%s", want, helpView)
		}
	}
	// Scrolling down in Quick Help reveals the SESSION INFO, Version & YANG stats rows.
	m.Update(tea.KeyMsg{Type: tea.KeyPgDown})
	helpScrolled := parser.StripANSI(m.View())
	for _, want := range []string{"SESSION INFO", "0.1.0-test"} {
		if !strings.Contains(helpScrolled, want) {
			t.Errorf("scrolled F1 Quick Help view missing %q:\n%s", want, helpScrolled)
		}
	}
	m.Update(tea.KeyMsg{Type: tea.KeyEsc})
	if m.HelpOpen() {
		t.Fatalf("expected Esc to close Quick Help")
	}
	m.Update(tea.KeyMsg{Type: tea.KeyEsc})
	if m.Focus() != FocusCLI {
		t.Fatalf("expected Esc while HUD focused to return focus to CLI")
	}
}

func TestListKeyAndLeafRefClassificationNoCompositeMismatch(t *testing.T) {
	// Subinterface list key lookup (/interface/subinterface/index) -> generic list key lookup ("0"), NOT subinterface binding view ("ethernet-1/1.0").
	if got := classifyLeafRefView("/interface/subinterface/index", true); got != HUDViewGenericLeafRef {
		t.Fatalf("classifyLeafRefView(/interface/subinterface/index, true) = %v, want HUDViewGenericLeafRef", got)
	}
	// Base physical interface leafref (/interface/name) -> generic leafref ("ethernet-1/1"), NOT subinterface binding view ("ethernet-1/1.0").
	if got := classifyLeafRefView("/interface/name", false); got != HUDViewGenericLeafRef {
		t.Fatalf("classifyLeafRefView(/interface/name, false) = %v, want HUDViewGenericLeafRef", got)
	}
	// Nested policy statement list key (/routing-policy/policy/statement/name) -> generic list key lookup, NOT routing policies picker!
	if got := classifyLeafRefView("/routing-policy/policy/statement/name", true); got != HUDViewGenericLeafRef {
		t.Fatalf("classifyLeafRefView(/routing-policy/policy/statement/name, true) = %v, want HUDViewGenericLeafRef", got)
	}
	// True subinterface binding leafref (/interface/subinterface/name) -> HUDViewInterfaceLeafRef.
	if got := classifyLeafRefView("/interface/subinterface/name", false); got != HUDViewInterfaceLeafRef {
		t.Fatalf("classifyLeafRefView(/interface/subinterface/name, false) = %v, want HUDViewInterfaceLeafRef", got)
	}
	// True routing policy leafref (/routing-policy/policy/name) -> HUDViewPolicyLeafRef.
	if got := classifyLeafRefView("/routing-policy/policy/name", false); got != HUDViewPolicyLeafRef {
		t.Fatalf("classifyLeafRefView(/routing-policy/policy/name, false) = %v, want HUDViewPolicyLeafRef", got)
	}

	// End-to-end context resolution: under `interface ethernet-1/1`, typing `subinterface `
	// resolves to target `/interface/subinterface/index` with ScopeKeys={"interface":"ethernet-1/1"}.
	sc := newMockSchema()
	cliCtx := model.CLIContext{
		Datastore:     model.DatastoreCandidate,
		PromptPath:    []string{"interface", "ethernet-1/1"},
		ActivePath:    []string{"interface", "ethernet-1/1", "subinterface"},
		Tokens:        []string{"subinterface"},
		TrailingSpace: true,
	}
	res := resolveActiveContext(cliCtx, sc)
	if res.LeafRefTarget != "/interface/subinterface/index" || !res.IsListKeyLookup {
		t.Fatalf("expected LeafRefTarget=/interface/subinterface/index IsListKeyLookup=true, got %+v", res)
	}
	if res.ScopeKeys["interface"] != "ethernet-1/1" {
		t.Fatalf("expected ScopeKeys[interface]=ethernet-1/1, got %+v", res.ScopeKeys)
	}
	if res.ViewKind != HUDViewGenericLeafRef {
		t.Fatalf("expected ViewKind=HUDViewGenericLeafRef, got %v", res.ViewKind)
	}
}

func TestFixedBottomLiveDockZeroVerticalShiftAndToggle(t *testing.T) {
	dp := newMockDataProvider()
	dp.watchFn = func(ctx context.Context, target model.WatchTarget) (<-chan model.LiveUpdate, error) {
		ch := make(chan model.LiveUpdate, 1)
		switch target.Kind {
		case model.WatchInterface:
			ch <- model.LiveUpdate{
				Target: target,
				Synced: true,
				Interface: &model.LiveInterfaceState{
					Name:       target.InterfaceName,
					AdminState: "enable",
					OperState:  "up",
					Speed:      "100G",
				},
			}
		case model.WatchBGP:
			ch <- model.LiveUpdate{
				Target: target,
				Synced: true,
				BGP: &model.LiveBGPState{
					NetworkInstance:  target.NetworkInstance,
					AutonomousSystem: 65001,
					RouterID:         "10.0.0.1",
					Neighbors: []model.LiveBGPNeighbor{
						{PeerAddress: "10.0.0.11", PeerAS: 65000, SessionState: "established"},
					},
				},
			}
		}
		close(ch)
		return ch, nil
	}

	m, err := NewModel(Config{
		Schema:         newMockSchema(),
		Data:           dp,
		InitialHUDOpen: true,
		ColorMode:      "none",
	})
	if err != nil {
		t.Fatalf("NewModel: %v", err)
	}
	m.Update(tea.WindowSizeMsg{Width: 140, Height: 40})

	findRow := func(view, needle string) int {
		for idx, ln := range strings.Split(view, "\n") {
			if strings.Contains(ln, needle) {
				return idx
			}
		}
		return -1
	}

	// 1. Root '/' (no live card): CHILDREN starts at row 5, Live Dock sits at fixed bottom row.
	m.FeedVTOutput([]byte("--{ running }--[ ]--\r\nA:root@leaf1# "))
	runCmd(m, m.EvaluateContextNow())
	rootView := parser.StripANSI(m.View())
	rootChildrenRow := findRow(rootView, "CHILDREN")
	rootDockY := m.liveDockStartY
	if rootChildrenRow != 5 {
		t.Fatalf("expected CHILDREN at fixed row 5 on root, got row %d:\n%s", rootChildrenRow, rootView)
	}
	if rootDockY <= rootChildrenRow {
		t.Fatalf("expected bottom Live Dock below CHILDREN (dockY=%d, childrenRow=%d)", rootDockY, rootChildrenRow)
	}

	// 2. Interface with LIVE INTERFACE card: CHILDREN STILL starts at row 5 and Live Dock at EXACT same Y!
	m.FeedVTOutput([]byte("\x1b[2J\x1b[H--{ running }--[ interface ethernet-1/1 ]--\r\nA:root@leaf1# "))
	runCmd(m, m.EvaluateContextNow())
	ifView := parser.StripANSI(m.View())
	if got := findRow(ifView, "CHILDREN"); got != rootChildrenRow {
		t.Fatalf("vertical shift detected! CHILDREN moved from row %d to row %d:\n%s", rootChildrenRow, got, ifView)
	}
	if m.liveDockStartY != rootDockY {
		t.Fatalf("Live Dock resized! dockY moved from %d to %d", rootDockY, m.liveDockStartY)
	}

	// 3. BGP with `import-policy ` assist: ROUTING POLICIES starts at EXACT same row 5, Live Dock at EXACT same Y!
	m.FeedVTOutput([]byte("\x1b[2J\x1b[H--{ candidate shared default }--[ network-instance default protocols bgp ]--\r\nA:root@leaf1# import-policy "))
	runCmd(m, m.EvaluateContextNow())
	bgpView := parser.StripANSI(m.View())
	if got := findRow(bgpView, "ROUTING POLICIES"); got != rootChildrenRow {
		t.Fatalf("vertical shift detected! ROUTING POLICIES moved from row %d to row %d:\n%s", rootChildrenRow, got, bgpView)
	}
	if m.liveDockStartY != rootDockY {
		t.Fatalf("Live Dock resized during assist! dockY moved from %d to %d", rootDockY, m.liveDockStartY)
	}
	if !strings.Contains(bgpView, "▼ LIVE BGP (default)") {
		t.Errorf("expected expanded bottom dock header '▼ LIVE BGP (default)', got:\n%s", bgpView)
	}

	// 4. Press F3 -> collapses Live Dock to 1-line summary bar (`▸ LIVE BGP (default) • 1/1 est`).
	m.Update(tea.KeyMsg{Type: tea.KeyF3})
	if m.LiveDockOpen() {
		t.Fatalf("expected F3 to collapse Live Dock")
	}
	collapsedView := parser.StripANSI(m.View())
	if !strings.Contains(collapsedView, "▸ LIVE BGP (default) • 1/1 est") {
		t.Errorf("expected collapsed 1-line summary strip, got:\n%s", collapsedView)
	}
	if m.liveDockStartY <= rootDockY {
		t.Errorf("expected collapsed dock to move down and reclaim vertical space (collapsedY=%d, expandedY=%d)", m.liveDockStartY, rootDockY)
	}

	// 5. Click the collapsed dock bar -> re-expands Live Dock cleanly!
	clickX := m.Layout().LeftW + 4
	clickY := m.liveDockStartY + 1
	m.Update(tea.MouseMsg{X: clickX, Y: clickY, Button: tea.MouseButtonLeft, Action: tea.MouseActionPress})
	if !m.LiveDockOpen() {
		t.Fatalf("expected clicking collapsed Live Dock bar to re-expand it")
	}
}

func TestTypingListKeyMatchingChildContainerStaysInAssist(t *testing.T) {
	sc := newMockSchema()
	sc.nodes["/interface/ethernet"] = &model.SchemaNode{
		Path: "/interface/ethernet", Name: "ethernet", Kind: model.NodeKindContainer, Config: true,
	}

	// 1. Typing "interface ethernet" (no trailing space) while completing "ethernet-1/1"
	//    MUST stay in list-key assist with FilterToken="ethernet" (NOT jump to /interface/ethernet overview!).
	resTyping := resolveActiveContext(model.CLIContext{
		Datastore:     model.DatastoreCandidate,
		ActivePath:    []string{"interface", "ethernet"},
		Tokens:        []string{"interface", "ethernet"},
		CurrentToken:  "ethernet",
		TrailingSpace: false,
	}, sc)
	if resTyping.SchemaPath != "/interface" || resTyping.ViewKind != HUDViewGenericLeafRef || !resTyping.IsListKeyLookup {
		t.Fatalf("typing 'interface ethernet' dropped out of interface list assist: %+v", resTyping)
	}
	if resTyping.LeafRefTarget != "/interface/name" || resTyping.FilterToken != "ethernet" {
		t.Fatalf("expected target=/interface/name filter=ethernet, got target=%q filter=%q", resTyping.LeafRefTarget, resTyping.FilterToken)
	}

	// 2. Typing "interface ethernet-1/1 " (with trailing space) completes the key and shows /interface[name=ethernet-1/1] overview.
	resDone := resolveActiveContext(model.CLIContext{
		Datastore:     model.DatastoreCandidate,
		ActivePath:    []string{"interface", "ethernet-1/1"},
		Tokens:        []string{"interface", "ethernet-1/1"},
		CurrentToken:  "",
		TrailingSpace: true,
	}, sc)
	if resDone.ViewKind != HUDViewOverview || resDone.GNMIPath != "/interface[name=ethernet-1/1]" {
		t.Fatalf("expected completed key to show overview for /interface[name=ethernet-1/1], got %+v", resDone)
	}

	// 3. Same universal fix for other lists: typing "routing-policy policy statement" stays in policy assist!
	resPol := resolveActiveContext(model.CLIContext{
		Datastore:     model.DatastoreCandidate,
		ActivePath:    []string{"routing-policy", "policy", "statement"},
		Tokens:        []string{"routing-policy", "policy", "statement"},
		CurrentToken:  "statement",
		TrailingSpace: false,
	}, sc)
	if resPol.SchemaPath != "/routing-policy/policy" || resPol.ViewKind != HUDViewPolicyLeafRef || resPol.FilterToken != "statement" {
		t.Fatalf("typing 'routing-policy policy statement' dropped out of policy assist: %+v", resPol)
	}
}

func TestCandidateCompletionReplacesOrCompletesPartialToken(t *testing.T) {
	dp := newMockDataProvider()
	dp.leafRefs["/interface/name"] = []model.LeafRefCandidate{
		{Value: "ethernet-1/1", Tag: "up"},
		{Value: "ethernet-1/3", Tag: "up"},
	}

	sc := newMockSchema()
	sc.nodes["/network-instance/protocols/ospf"] = &model.SchemaNode{Path: "/network-instance/protocols/ospf", Name: "ospf", Kind: model.NodeKindContainer, Config: true}
	sc.nodes["/network-instance/protocols/ospf/instance"] = &model.SchemaNode{Path: "/network-instance/protocols/ospf/instance", Name: "instance", Kind: model.NodeKindList, Keys: []string{"name"}, Config: true}
	sc.nodes["/network-instance/protocols/ospf/instance/version"] = &model.SchemaNode{
		Path: "/network-instance/protocols/ospf/instance/version", Name: "version", Kind: model.NodeKindLeaf,
		DataType: "identityref (ospf-version)", Enums: []string{"ospf-v2", "ospf-v3"}, Config: true,
	}

	var sent string
	m, err := NewModel(Config{
		Schema:         sc,
		Data:           dp,
		InitialHUDOpen: true,
		ColorMode:      "none",
	})
	if err != nil {
		t.Fatalf("NewModel: %v", err)
	}
	m.writeInput = func(b []byte) error {
		sent += string(b)
		return nil
	}
	m.Update(tea.WindowSizeMsg{Width: 140, Height: 40})

	// 1. Prefix match: "/ interface ether" + click/insert "ethernet-1/3" -> sends only "net-1/3 "!
	sent = ""
	m.FeedVTOutput([]byte("--{ candidate shared default }--[ ]--\r\nA:root@leaf1# / interface ether"))
	runCmd(m, m.EvaluateContextNow())
	m.injectCandidateCompletion("ethernet-1/3")
	if sent != "net-1/3 " {
		t.Fatalf("prefix completion for '/ interface ether' + 'ethernet-1/3' sent %q, want %q", sent, "net-1/3 ")
	}

	// 2. Substring filter match: "/ interface 1/3" + insert "ethernet-1/3" -> erases "1/3" (3x DEL) then inserts "ethernet-1/3 "!
	sent = ""
	m.FeedVTOutput([]byte("\x1b[2J\x1b[H--{ candidate shared default }--[ ]--\r\nA:root@leaf1# / interface 1/3"))
	runCmd(m, m.EvaluateContextNow())
	m.injectCandidateCompletion("ethernet-1/3")
	if sent != "\x7f\x7f\x7fethernet-1/3 " {
		t.Fatalf("substring completion for '/ interface 1/3' + 'ethernet-1/3' sent %q, want %q", sent, "\x7f\x7f\x7fethernet-1/3 ")
	}

	// 3. Case-insensitive substring match on routing policy: "import-policy spine" -> erases "spine" and inserts "IMPORT-SPINE "!
	sent = ""
	m.FeedVTOutput([]byte("\x1b[2J\x1b[H--{ candidate shared default }--[ network-instance default protocols bgp group SPINES ]--\r\nA:root@leaf1# import-policy spine"))
	runCmd(m, m.EvaluateContextNow())
	m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'1'}, Alt: true})
	if sent != "\x7f\x7f\x7f\x7f\x7fIMPORT-SPINE " {
		t.Fatalf("case-insensitive completion for 'import-policy spine' sent %q, want %q", sent, "\x7f\x7f\x7f\x7f\x7fIMPORT-SPINE ")
	}

	// 4. Trailing space present: "/ interface " -> inserts full "ethernet-1/3 ".
	sent = ""
	m.FeedVTOutput([]byte("\x1b[2J\x1b[H--{ candidate shared default }--[ ]--\r\nA:root@leaf1# / interface "))
	runCmd(m, m.EvaluateContextNow())
	m.injectCandidateCompletion("ethernet-1/3")
	if sent != "ethernet-1/3 " {
		t.Fatalf("trailing-space completion for '/ interface ' sent %q, want %q", sent, "ethernet-1/3 ")
	}

	// 5. Enum/identityref substring filter: "version v2" + Alt+1 -> erases "v2" and inserts "ospf-v2 "!
	sent = ""
	m.FeedVTOutput([]byte("\x1b[2J\x1b[H--{ candidate shared default }--[ network-instance default protocols ospf instance main ]--\r\nA:root@leaf1# version v2"))
	runCmd(m, m.EvaluateContextNow())
	m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'1'}, Alt: true})
	if sent != "\x7f\x7fospf-v2 " {
		t.Fatalf("enum substring completion for 'version v2' sent %q, want %q", sent, "\x7f\x7fospf-v2 ")
	}
}

func TestLiveChildKeywordFilteringWhileTyping(t *testing.T) {
	sc := newMockSchema()
	sc.nodes["/network-instance/protocols/bgp-evpn"] = &model.SchemaNode{
		Path: "/network-instance/protocols/bgp-evpn", Name: "bgp-evpn", Kind: model.NodeKindContainer, Config: true,
	}
	sc.nodes["/network-instance/protocols/bgp-vpn"] = &model.SchemaNode{
		Path: "/network-instance/protocols/bgp-vpn", Name: "bgp-vpn", Kind: model.NodeKindContainer, Config: true,
	}
	sc.nodes["/network-instance/protocols"].Children = append(
		sc.nodes["/network-instance/protocols"].Children,
		"/network-instance/protocols/bgp-evpn",
		"/network-instance/protocols/bgp-vpn",
	)

	var sent string
	m, err := NewModel(Config{
		Schema:         sc,
		Data:           newMockDataProvider(),
		InitialHUDOpen: true,
		ColorMode:      "none",
	})
	if err != nil {
		t.Fatalf("NewModel: %v", err)
	}
	m.writeInput = func(b []byte) error {
		sent += string(b)
		return nil
	}
	m.Update(tea.WindowSizeMsg{Width: 140, Height: 40})

	// 1. Inside `interface ethernet-1/1`, typing partial child "sub" keeps CHILDREN visible
	//    and filters cleanly to "subinterface" (instead of disappearing!).
	m.FeedVTOutput([]byte("--{ candidate shared default }--[ interface ethernet-1/1 ]--\r\nA:root@leaf1# sub"))
	runCmd(m, m.EvaluateContextNow())
	if m.resolved.SchemaPath != "/interface" || m.resolved.FilterToken != "sub" {
		t.Fatalf("expected parent /interface with FilterToken='sub', got path=%q filter=%q", m.resolved.SchemaPath, m.resolved.FilterToken)
	}
	children := m.visibleOverviewChildren()
	if len(children) != 1 || children[0].Name != "subinterface" {
		t.Fatalf("expected CHILDREN filtered to [subinterface], got %+v", children)
	}
	view := parser.StripANSI(m.View())
	if !strings.Contains(view, "subinterface") || !strings.Contains(view, "Filter:sub") {
		t.Fatalf("expected filtered CHILDREN view with subinterface and Filter:sub, got:\n%s", view)
	}

	// Alt+1 completes "sub" -> "interface " cleanly!
	m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'1'}, Alt: true})
	if sent != "interface " {
		t.Fatalf("Alt+1 on filtered child 'sub' -> 'subinterface' sent %q, want %q", sent, "interface ")
	}

	// 2. Ambiguous prefix: under `network-instance default protocols`, typing "bgp" (no trailing space)
	//    keeps parent protocols CHILDREN filtered to [bgp, bgp-evpn, bgp-vpn] until Space/Enter!
	m.FeedVTOutput([]byte("\x1b[2J\x1b[H--{ candidate shared default }--[ network-instance default protocols ]--\r\nA:root@leaf1# bgp"))
	runCmd(m, m.EvaluateContextNow())
	if m.resolved.SchemaPath != "/network-instance/protocols" || m.resolved.FilterToken != "bgp" {
		t.Fatalf("expected ambiguous prefix 'bgp' to filter parent protocols children, got path=%q filter=%q", m.resolved.SchemaPath, m.resolved.FilterToken)
	}
	bgpChildren := m.visibleOverviewChildren()
	if len(bgpChildren) != 3 {
		t.Fatalf("expected [bgp, bgp-evpn, bgp-vpn] matching 'bgp', got %+v", bgpChildren)
	}

	// 3. Pressing Space ("bgp ") enters /network-instance/protocols/bgp cleanly!
	m.FeedVTOutput([]byte("\x1b[2J\x1b[H--{ candidate shared default }--[ network-instance default protocols ]--\r\nA:root@leaf1# bgp "))
	runCmd(m, m.EvaluateContextNow())
	if m.resolved.SchemaPath != "/network-instance/protocols/bgp" || m.resolved.FilterToken != "" {
		t.Fatalf("expected 'bgp ' with trailing space to enter /network-instance/protocols/bgp, got path=%q filter=%q", m.resolved.SchemaPath, m.resolved.FilterToken)
	}

	// 4. Strict prefix matching: under `network-instance default`, typing "p" matches ONLY "protocols"
	//    (must NOT match "description" or "type" which only contain 'p' in the middle!).
	m.FeedVTOutput([]byte("\x1b[2J\x1b[H--{ candidate shared default }--[ network-instance default ]--\r\nA:root@leaf1# p"))
	runCmd(m, m.EvaluateContextNow())
	pChildren := m.visibleOverviewChildren()
	if len(pChildren) != 1 || pChildren[0].Name != "protocols" {
		t.Fatalf("expected 'p' under network-instance to prefix-match ONLY [protocols], got %+v", pChildren)
	}

	// 5. At root '/', typing "net" filters top-level CHILDREN to [network-instance].
	m.FeedVTOutput([]byte("\x1b[2J\x1b[H--{ running }--[ ]--\r\nA:root@leaf1# net"))
	runCmd(m, m.EvaluateContextNow())
	if m.resolved.SchemaPath != "/" || m.resolved.FilterToken != "net" {
		t.Fatalf("expected root '/' with FilterToken='net', got path=%q filter=%q", m.resolved.SchemaPath, m.resolved.FilterToken)
	}
	rootChildren := m.visibleOverviewChildren()
	if len(rootChildren) != 1 || rootChildren[0].Name != "network-instance" {
		t.Fatalf("expected root CHILDREN filtered to [network-instance], got %+v", rootChildren)
	}
}

func TestReadOnlyModeRestrictsListKeysToExistingInstances(t *testing.T) {
	sc := newMockSchema()
	sc.nodes["/network-instance/protocols/bgp/afi-safi"] = &model.SchemaNode{
		Path: "/network-instance/protocols/bgp/afi-safi", Name: "afi-safi", Kind: model.NodeKindList, Keys: []string{"afi-safi-name"}, Config: true,
	}
	sc.nodes["/network-instance/protocols/bgp/afi-safi/afi-safi-name"] = &model.SchemaNode{
		Path: "/network-instance/protocols/bgp/afi-safi/afi-safi-name", Name: "afi-safi-name", Kind: model.NodeKindLeaf,
		DataType: "identityref (afi-safi-type)", Enums: []string{"evpn", "ipv4-unicast", "ipv6-unicast"}, Config: true,
	}

	// 1. Leafref-keyed list (/network-instance/interface):
	//    - running mode -> MUST query existing bound interfaces of THIS network-instance (not all router subinterfaces!).
	resRunIf := resolveActiveContext(model.CLIContext{
		Datastore:     model.DatastoreRunning,
		PromptPath:    []string{"network-instance", "default"},
		ActivePath:    []string{"network-instance", "default", "interface"},
		Tokens:        []string{"interface"},
		TrailingSpace: true,
	}, sc)
	if resRunIf.LeafRefTarget != "/network-instance/interface/name" || !resRunIf.IsListKeyLookup || resRunIf.ViewKind != HUDViewGenericLeafRef {
		t.Fatalf("running mode /network-instance/interface should list existing bound interfaces, got %+v", resRunIf)
	}
	if resRunIf.ScopeKeys["network-instance"] != "default" {
		t.Fatalf("expected ScopeKeys[network-instance]=default, got %+v", resRunIf.ScopeKeys)
	}

	//    - candidate mode -> MUST show all compatible subinterfaces via leafref (/interface/subinterface/name).
	resCandIf := resolveActiveContext(model.CLIContext{
		Datastore:     model.DatastoreCandidate,
		PromptPath:    []string{"network-instance", "default"},
		ActivePath:    []string{"network-instance", "default", "interface"},
		Tokens:        []string{"interface"},
		TrailingSpace: true,
	}, sc)
	if resCandIf.LeafRefTarget != "/interface/subinterface/name" || resCandIf.ViewKind != HUDViewInterfaceLeafRef {
		t.Fatalf("candidate mode /network-instance/interface should show HUDViewInterfaceLeafRef, got %+v", resCandIf)
	}

	// 2. Identityref-keyed list (/network-instance/protocols/bgp/afi-safi):
	//    - running mode -> MUST query ONLY configured afi-safi instances in this VRF.
	resRunAfi := resolveActiveContext(model.CLIContext{
		Datastore:     model.DatastoreRunning,
		PromptPath:    []string{"network-instance", "default", "protocols", "bgp"},
		ActivePath:    []string{"network-instance", "default", "protocols", "bgp", "afi-safi"},
		Tokens:        []string{"afi-safi"},
		TrailingSpace: true,
	}, sc)
	if resRunAfi.LeafRefTarget != "/network-instance/protocols/bgp/afi-safi/afi-safi-name" || !resRunAfi.IsListKeyLookup || resRunAfi.ViewKind != HUDViewGenericLeafRef {
		t.Fatalf("running mode afi-safi should query existing configured afi-safi instances, got %+v", resRunAfi)
	}
	if resRunAfi.ScopeKeys["network-instance"] != "default" {
		t.Fatalf("expected ScopeKeys[network-instance]=default for running afi-safi, got %+v", resRunAfi.ScopeKeys)
	}

	//    - candidate mode -> MUST show all valid identityref choices (evpn, ipv4-unicast, ipv6-unicast).
	resCandAfi := resolveActiveContext(model.CLIContext{
		Datastore:     model.DatastoreCandidate,
		PromptPath:    []string{"network-instance", "default", "protocols", "bgp"},
		ActivePath:    []string{"network-instance", "default", "protocols", "bgp", "afi-safi"},
		Tokens:        []string{"afi-safi"},
		TrailingSpace: true,
	}, sc)
	if resCandAfi.ViewKind != HUDViewEnumOrConstraint || resCandAfi.EnumNode == nil {
		t.Fatalf("candidate mode afi-safi should show valid identityref choices, got %+v", resCandAfi)
	}
}

func TestNoLiveFlagHUDFallbackKeysAndDirtyCandidateCue(t *testing.T) {
	m, err := NewModel(Config{
		Schema:               newMockSchema(),
		Data:                 newMockDataProvider(),
		InitialHUDOpen:       true,
		InitialLiveCollapsed: true,
		ColorMode:            "none",
	})
	if err != nil {
		t.Fatalf("NewModel: %v", err)
	}
	m.Update(tea.WindowSizeMsg{Width: 140, Height: 40})

	// 1. InitialLiveCollapsed (--no-live) starts with the Live Dock collapsed to its 1-line strip.
	if m.LiveDockOpen() {
		t.Fatalf("expected InitialLiveCollapsed=true to start with LiveDockOpen=false")
	}

	// 2. Dirty candidate prompt (* candidate) shows "(committed)" cue in policy/interface assist summaries.
	m.FeedVTOutput([]byte("--{ +* candidate shared default }--[ network-instance default protocols bgp group SPINES ]--\r\nA:root@leaf1# import-policy "))
	runCmd(m, m.EvaluateContextNow())
	dirtyView := parser.StripANSI(m.View())
	if !strings.Contains(dirtyView, "(committed)") {
		t.Fatalf("expected dirty candidate assist summary to include '(committed)', got:\n%s", dirtyView)
	}

	// 3. Terminal-proof HUD-focused fallback keys: 'u' opens Auth modal, 'm' toggles mouse capture.
	m.focus = FocusHUD
	m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'u'}})
	if !m.AuthModalOpen() {
		t.Fatalf("expected 'u' when HUD focused to open Auth modal")
	}
	m.Update(tea.KeyMsg{Type: tea.KeyEsc})
	if m.AuthModalOpen() {
		t.Fatalf("expected Esc to close Auth modal")
	}

	m.focus = FocusHUD
	_, cmd := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'m'}})
	if m.MouseEnabled() || cmd == nil {
		t.Fatalf("expected 'm' when HUD focused to disable mouse capture")
	}
	_, cmd = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'m'}})
	if !m.MouseEnabled() || cmd == nil {
		t.Fatalf("expected second 'm' when HUD focused to re-enable mouse capture")
	}
}

func TestConsistentClickCompleteAndInspectIconXRay(t *testing.T) {
	dp := newMockDataProvider()
	dp.stateValues["/interface[name=ethernet-1/1]/description"] = "Uplink to spine1"

	var sent string
	m, err := NewModel(Config{
		Schema:         newMockSchema(),
		Data:           dp,
		InitialHUDOpen: true,
		ColorMode:      "none",
	})
	if err != nil {
		t.Fatalf("NewModel: %v", err)
	}
	m.writeInput = func(b []byte) error {
		sent += string(b)
		return nil
	}
	m.Update(tea.WindowSizeMsg{Width: 140, Height: 40})

	// 1. Inside `interface ethernet-1/1`, type "sub" -> CHILDREN filters to `subinterface` with right-edge ⓘ icon.
	m.FeedVTOutput([]byte("--{ candidate shared default }--[ interface ethernet-1/1 ]--\r\nA:root@leaf1# sub"))
	runCmd(m, m.EvaluateContextNow())
	view := parser.StripANSI(m.View())
	if !strings.Contains(view, "subinterface") || !strings.Contains(view, "ⓘ") {
		t.Fatalf("expected subinterface row with ⓘ icon, got:\n%s", view)
	}

	// Find the rendered row index for subinterface in m.hudHits.
	subRow := -1
	for y, h := range m.hudHits {
		if h.value == "subinterface" {
			subRow = y
			break
		}
	}
	if subRow < 0 {
		t.Fatalf("could not locate subinterface hit row in m.hudHits")
	}

	// 2. Left-clicking the row's name completes "sub" -> "interface " into sr_cli (does NOT hijack to X-Ray!).
	lay := m.Layout()
	m.Update(tea.MouseMsg{X: lay.LeftW + 4, Y: subRow, Button: tea.MouseButtonLeft, Action: tea.MouseActionPress})
	if sent != "interface " {
		t.Fatalf("left-click on CHILDREN row 'subinterface' sent %q, want %q", sent, "interface ")
	}
	if m.ActiveTab() != HUDTabContext || m.Focus() != FocusCLI {
		t.Fatalf("expected left-click completion to stay on 1:Context and focus CLI, got tab=%v focus=%v", m.ActiveTab(), m.Focus())
	}

	// 3. Left-clicking the right-edge ⓘ icon opens `subinterface` in 2:X-Ray!
	m.Update(tea.MouseMsg{X: lay.TotalW - 2, Y: subRow, Button: tea.MouseButtonLeft, Action: tea.MouseActionPress})
	if m.ActiveTab() != HUDTabXRay || m.XRayNode() == nil || m.XRayNode().Name != "subinterface" {
		t.Fatalf("expected clicking ⓘ icon to open subinterface in 2:X-Ray, got tab=%v node=%+v", m.ActiveTab(), m.XRayNode())
	}

	// 4. Back on 1:Context with idle prompt: Enter completes selected child, 'x' inspects in X-Ray,
	//    and right-click on any row inspects in X-Ray with live datastore value!
	m.activeTab = HUDTabContext
	sent = ""
	m.FeedVTOutput([]byte("\x1b[2J\x1b[H--{ running }--[ interface ethernet-1/1 ]--\r\nA:root@leaf1# "))
	runCmd(m, m.EvaluateContextNow())
	_ = m.View()

	descRow := -1
	for y, h := range m.hudHits {
		if h.value == "description" {
			descRow = y
			break
		}
	}
	if descRow < 0 {
		t.Fatalf("could not locate description hit row")
	}

	// Right-click on `description` -> opens in 2:X-Ray with live value "Uplink to spine1"!
	_, cmd := m.Update(tea.MouseMsg{X: lay.LeftW + 5, Y: descRow, Button: tea.MouseButtonRight, Action: tea.MouseActionPress})
	runCmd(m, cmd)
	if m.ActiveTab() != HUDTabXRay || m.XRayNode() == nil || m.XRayNode().Name != "description" {
		t.Fatalf("expected right-click on description to open X-Ray, got tab=%v node=%+v", m.ActiveTab(), m.XRayNode())
	}
	xrayView := parser.StripANSI(m.View())
	if !strings.Contains(xrayView, "Uplink to spine1") {
		t.Fatalf("expected right-click X-Ray on child to load live value 'Uplink to spine1', got:\n%s", xrayView)
	}

	// Switch back to 1:Context, focus HUD, press Enter -> completes selected child into CLI; press 'x' -> opens X-Ray.
	m.activeTab = HUDTabContext
	m.focus = FocusHUD
	m.selectedIdx = 0
	sent = ""
	m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if sent == "" || m.Focus() != FocusCLI {
		t.Fatalf("expected Enter on CHILDREN when HUD focused to complete child into CLI, sent=%q focus=%v", sent, m.Focus())
	}
	m.focus = FocusHUD
	_, cmd = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'x'}})
	runCmd(m, cmd)
	if m.ActiveTab() != HUDTabXRay {
		t.Fatalf("expected 'x' in HUD to open selected child in 2:X-Ray, got tab=%v", m.ActiveTab())
	}
}

func TestRunningModeConfiguredChildHighlight(t *testing.T) {
	dp := newMockDataProvider()
	dp.configuredChildren = map[string]map[string]bool{
		"/interface[name=ethernet-1/1]": {
			"description":  true,
			"subinterface": true,
		},
	}

	m, err := NewModel(Config{
		Schema:         newMockSchema(),
		Data:           dp,
		InitialHUDOpen: true,
		ColorMode:      "256",
	})
	if err != nil {
		t.Fatalf("NewModel: %v", err)
	}
	m.Update(tea.WindowSizeMsg{Width: 140, Height: 42})

	// 1. In running mode at /interface ethernet-1/1, configured children (description, subinterface)
	// stay crisp white (256-color 255) while unconfigured children (admin-state) step back to soft silver-white (250).
	m.FeedVTOutput([]byte("--{ running }--[ interface ethernet-1/1 ]--\r\nA:leaf1# "))
	runCmd(m, m.EvaluateContextNow())
	rowsRunning := m.buildOverviewRows(50)
	var descRow, adminRow string
	for _, r := range rowsRunning {
		switch r.hit.value {
		case "description":
			descRow = r.text
		case "admin-state":
			adminRow = r.text
		}
	}
	if descRow == "" || adminRow == "" {
		t.Fatalf("expected description and admin-state rows in overview, got desc=%q admin=%q", descRow, adminRow)
	}
	if !strings.Contains(descRow, "38;5;255") || strings.Contains(descRow, "38;5;250") {
		t.Fatalf("expected configured child 'description' in running mode to use crisp white 255, got %q", descRow)
	}
	if !strings.Contains(adminRow, "38;5;250") {
		t.Fatalf("expected unconfigured child 'admin-state' in running mode to use soft silver-white 250, got %q", adminRow)
	}

	// 2. Switching to candidate mode must NOT apply configured/unconfigured fading
	// (avoids ever contradicting uncommitted edits).
	dp.mu.Lock()
	callsBeforeCandidate := len(dp.configuredCalls)
	dp.mu.Unlock()
	m.FeedVTOutput([]byte("\x1b[2J\x1b[H--{ candidate shared default }--[ interface ethernet-1/1 ]--\r\nA:leaf1# "))
	runCmd(m, m.EvaluateContextNow())
	dp.mu.Lock()
	callsAfterCandidate := len(dp.configuredCalls)
	dp.mu.Unlock()
	if callsAfterCandidate != callsBeforeCandidate {
		t.Fatalf("expected no GetConfiguredChildren query in candidate mode, got %d new calls", callsAfterCandidate-callsBeforeCandidate)
	}
	rowsCand := m.buildOverviewRows(50)
	for _, r := range rowsCand {
		if r.hit.value == "description" || r.hit.value == "admin-state" {
			if strings.Contains(r.text, "38;5;250") {
				t.Fatalf("candidate mode should not fade unconfigured children, row=%q", r.text)
			}
		}
	}
}

func TestAutoEnterNavigableLayersAndCommandVerbSafety(t *testing.T) {
	dp := newMockDataProvider()
	dp.leafRefs["/interface/subinterface/index"] = []model.LeafRefCandidate{
		{Value: "0", Summary: "P2P link"},
	}

	m, err := NewModel(Config{
		Schema:         newMockSchema(),
		Data:           dp,
		InitialHUDOpen: true,
		ColorMode:      "none",
	})
	if err != nil {
		t.Fatalf("NewModel: %v", err)
	}
	var sent string
	m.SetInputWriter(func(b []byte) error {
		sent += string(b)
		return nil
	})
	m.Update(tea.WindowSizeMsg{Width: 140, Height: 42})

	clickHUDValue := func(val string) {
		t.Helper()
		_ = m.View()
		lay := m.Layout()
		for y, hit := range m.hudHits {
			if (hit.kind == hudHitInsertValue || hit.kind == hudHitInsertPolicy) && hit.value == val {
				m.Update(tea.MouseMsg{X: lay.LeftW + 4, Y: y, Button: tea.MouseButtonLeft, Action: tea.MouseActionPress})
				return
			}
		}
		t.Fatalf("could not locate clickable HUD row for %q", val)
	}

	// 1. Clicking a container ("protocols") while navigating enters immediately ("\r").
	m.FeedVTOutput([]byte("--{ running }--[ network-instance default ]--\r\nA:leaf1# "))
	runCmd(m, m.EvaluateContextNow())
	sent = ""
	clickHUDValue("protocols")
	if sent != "protocols\r" {
		t.Fatalf("container click sent %q, want %q", sent, "protocols\r")
	}

	// 2. Clicking a keyed list keyword ("subinterface") inserts with space (needs key parameter).
	m.FeedVTOutput([]byte("\x1b[2J\x1b[H--{ running }--[ interface ethernet-1/1 ]--\r\nA:leaf1# "))
	runCmd(m, m.EvaluateContextNow())
	sent = ""
	clickHUDValue("subinterface")
	if sent != "subinterface " {
		t.Fatalf("keyed list click sent %q, want %q", sent, "subinterface ")
	}

	// 3. Clicking the single-key list value ("0") after "subinterface " enters immediately ("0\r").
	m.FeedVTOutput([]byte("subinterface "))
	runCmd(m, m.EvaluateContextNow())
	sent = ""
	clickHUDValue("0")
	if sent != "0\r" {
		t.Fatalf("single-key list value click sent %q, want %q", sent, "0\r")
	}

	// 4. Clicking a leaf keyword ("admin-state") and then its enum value ("enable") NEVER auto-enters!
	m.FeedVTOutput([]byte("\x1b[2J\x1b[H--{ candidate shared default }--[ interface ethernet-1/1 ]--\r\nA:leaf1# "))
	runCmd(m, m.EvaluateContextNow())
	sent = ""
	clickHUDValue("admin-state")
	if sent != "admin-state " {
		t.Fatalf("leaf keyword click sent %q, want %q", sent, "admin-state ")
	}
	m.FeedVTOutput([]byte("admin-state "))
	runCmd(m, m.EvaluateContextNow())
	sent = ""
	clickHUDValue("enable")
	if sent != "enable " {
		t.Fatalf("leaf enum value click sent %q, want %q", sent, "enable ")
	}

	// 5. Safety guard: clicking a container ("protocols") after a command verb ("delete ") NEVER auto-enters!
	m.FeedVTOutput([]byte("\x1b[2J\x1b[H--{ candidate shared default }--[ network-instance default ]--\r\nA:leaf1# delete "))
	runCmd(m, m.EvaluateContextNow())
	sent = ""
	clickHUDValue("protocols")
	if sent != "protocols " {
		t.Fatalf("container click after 'delete ' sent %q, want %q (must never auto-execute verb!)", sent, "protocols ")
	}
}


