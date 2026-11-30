package tui

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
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
			Children:    []string{"/interface/name", "/interface/admin-state", "/interface/subinterface"},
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
	objectPreviews map[string][]string
	stateValues    map[string]string

	lastLeafRefTarget string
	lastScopeKeys     map[string]string
	previewCalls      []string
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
	d.mu.Lock()
	defer d.mu.Unlock()
	if v, ok := d.stateValues[concretePath]; ok {
		return v, nil
	}
	return "", fmt.Errorf("no state at %s", concretePath)
}

func (d *mockDataProvider) Close() error { return nil }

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
		// Avoid recursing on timer ticks (debounce / clipboard clear) in unit tests.
		switch msg.(type) {
		case contextDebounceMsg, clipboardStatusMsg:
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

	// F3 toggles mouse capture.
	if !m.MouseEnabled() {
		t.Fatalf("expected mouse initially enabled")
	}
	_, cmd := m.Update(tea.KeyMsg{Type: tea.KeyF3})
	if m.MouseEnabled() || cmd == nil {
		t.Fatalf("expected F3 to disable mouse and return DisableMouse cmd")
	}
	_, cmd = m.Update(tea.KeyMsg{Type: tea.KeyF3})
	if !m.MouseEnabled() || cmd == nil {
		t.Fatalf("expected second F3 to re-enable mouse")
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

	// Quick insert Alt+2 while CLI is STILL focused -> inserts second candidate ("ethernet-1/4.0 ").
	m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'2'}, Alt: true})
	if sent.String() != "ethernet-1/4.0 " {
		t.Fatalf("Alt+2 injected %q, want %q", sent.String(), "ethernet-1/4.0 ")
	}

	// Clicking a subinterface row in the right HUD also injects `<subinterface> `!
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
	if sent.String() != "ethernet-1/4.0 " {
		t.Fatalf("HUD row click injected %q, want %q", sent.String(), "ethernet-1/4.0 ")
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

	// Focus HUD and press Enter -> injects selected policy name into PTY.
	m.Update(tea.KeyMsg{Type: tea.KeyCtrlCloseBracket})
	m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if sent.String() != "IMPORT-SPINE " {
		t.Fatalf("Enter on policy injected %q, want %q", sent.String(), "IMPORT-SPINE ")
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

func TestClickToInspectYANGXRayAndOSC52(t *testing.T) {
	m, err := NewModel(Config{
		Schema:         newMockSchema(),
		Data:           newMockDataProvider(),
		InitialHUDOpen: false, // Start collapsed to verify click auto-opens HUD!
		ColorMode:      "256",
	})
	if err != nil {
		t.Fatalf("NewModel: %v", err)
	}
	m.Update(tea.WindowSizeMsg{Width: 140, Height: 40})

	var clipboardSeq string
	m.SetClipboardWriter(func(seq string) error {
		clipboardSeq = seq
		return nil
	})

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

	// Click directly on "IMPORT-SPINE" on row 3 (0-based: row 0 header, 1 cmd, 2 group, 3 import-policy).
	_, cmd := m.Update(tea.MouseMsg{
		X:      26, // on "IMPORT-SPINE"
		Y:      3,
		Button: tea.MouseButtonLeft,
		Action: tea.MouseActionPress,
	})
	runCmd(m, cmd)

	if !m.HUDOpen() {
		t.Fatalf("expected left-pane click to auto-open collapsed HUD")
	}
	if m.ActiveTab() != HUDTabXRay {
		t.Fatalf("expected click to switch HUD to X-Ray tab")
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

	// Focus HUD and press 'c' to copy gNMI path via OSC 52.
	m.Update(tea.KeyMsg{Type: tea.KeyCtrlCloseBracket})
	_, copyCmd := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'c'}})
	runCmd(m, copyCmd)

	wantGNMI := "/network-instance[name=default]/protocols/bgp/group[group-name=SPINES]/import-policy"
	wantOSC52 := "\x1b]52;c;" + base64.StdEncoding.EncodeToString([]byte(wantGNMI)) + "\x07"
	if clipboardSeq != wantOSC52 {
		t.Fatalf("OSC52 = %q, want %q", clipboardSeq, wantOSC52)
	}

	// Press Enter in X-Ray -> follows LeafRefTarget to /routing-policy/policy/name!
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

	// Alt+1 inserts the first free subinterface cleanly; Alt+9 (out-of-range) does NOT leak ESC+9.
	m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'1'}, Alt: true})
	if sent.String() != "ethernet-1/3.200 " {
		t.Fatalf("Alt+1 injected %q, want %q", sent.String(), "ethernet-1/3.200 ")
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
		InitialHUDOpen: false,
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
