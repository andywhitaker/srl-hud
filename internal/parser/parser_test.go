package parser

import (
	"reflect"
	"strings"
	"testing"

	"srl-hud/internal/model"
)

// mockSchema implements model.SchemaIndex for unit testing schema-guided resolution.
type mockSchema struct {
	nodes map[string]*model.SchemaNode
}

func newMockSchema() *mockSchema {
	m := &mockSchema{nodes: make(map[string]*model.SchemaNode)}
	add := func(n *model.SchemaNode) {
		n.Path = model.NormalizePath(n.Path)
		m.nodes[n.Path] = n
	}

	add(&model.SchemaNode{Path: "/interface", Name: "interface", Kind: model.NodeKindList, Keys: []string{"name"}, Config: true})
	add(&model.SchemaNode{Path: "/interface/name", Name: "name", Kind: model.NodeKindLeaf, Config: true})
	add(&model.SchemaNode{Path: "/interface/description", Name: "description", Kind: model.NodeKindLeaf, Config: true})
	add(&model.SchemaNode{Path: "/interface/admin-state", Name: "admin-state", Kind: model.NodeKindLeaf, Config: true})
	add(&model.SchemaNode{Path: "/interface/oper-state", Name: "oper-state", Kind: model.NodeKindLeaf, Config: false})
	add(&model.SchemaNode{Path: "/interface/subinterface", Name: "subinterface", Kind: model.NodeKindList, Keys: []string{"index"}, Config: true})
	add(&model.SchemaNode{Path: "/interface/subinterface/index", Name: "index", Kind: model.NodeKindLeaf, Config: true})
	add(&model.SchemaNode{Path: "/interface/subinterface/name", Name: "name", Kind: model.NodeKindLeaf, Config: false})
	add(&model.SchemaNode{Path: "/interface/subinterface/description", Name: "description", Kind: model.NodeKindLeaf, Config: true})
	add(&model.SchemaNode{Path: "/interface/subinterface/ipv4", Name: "ipv4", Kind: model.NodeKindContainer, Config: true})
	add(&model.SchemaNode{Path: "/interface/subinterface/ipv4/admin-state", Name: "admin-state", Kind: model.NodeKindLeaf, Config: true})
	add(&model.SchemaNode{Path: "/interface/subinterface/ipv4/address", Name: "address", Kind: model.NodeKindList, Keys: []string{"ip-prefix"}, Config: true})
	add(&model.SchemaNode{Path: "/interface/subinterface/ipv4/address/ip-prefix", Name: "ip-prefix", Kind: model.NodeKindLeaf, Config: true})

	add(&model.SchemaNode{Path: "/network-instance", Name: "network-instance", Kind: model.NodeKindList, Keys: []string{"name"}, Config: true})
	add(&model.SchemaNode{Path: "/network-instance/type", Name: "type", Kind: model.NodeKindLeaf, Config: true})
	add(&model.SchemaNode{Path: "/network-instance/interface", Name: "interface", Kind: model.NodeKindList, Keys: []string{"name"}, Config: true})
	add(&model.SchemaNode{Path: "/network-instance/interface/name", Name: "name", Kind: model.NodeKindLeaf, Config: true, LeafRefTarget: "/interface/subinterface/name"})
	add(&model.SchemaNode{Path: "/network-instance/protocols", Name: "protocols", Kind: model.NodeKindContainer, Config: true})
	add(&model.SchemaNode{Path: "/network-instance/protocols/bgp", Name: "bgp", Kind: model.NodeKindContainer, Config: true})
	add(&model.SchemaNode{Path: "/network-instance/protocols/bgp/autonomous-system", Name: "autonomous-system", Kind: model.NodeKindLeaf, Config: true})
	add(&model.SchemaNode{Path: "/network-instance/protocols/bgp/router-id", Name: "router-id", Kind: model.NodeKindLeaf, Config: true})
	add(&model.SchemaNode{Path: "/network-instance/protocols/bgp/import-policy", Name: "import-policy", Kind: model.NodeKindLeafList, Config: true, LeafRefTarget: "/routing-policy/policy/name"})
	add(&model.SchemaNode{Path: "/network-instance/protocols/bgp/group", Name: "group", Kind: model.NodeKindList, Keys: []string{"group-name"}, Config: true})
	add(&model.SchemaNode{Path: "/network-instance/protocols/bgp/group/peer-as", Name: "peer-as", Kind: model.NodeKindLeaf, Config: true})
	add(&model.SchemaNode{Path: "/network-instance/protocols/bgp/group/import-policy", Name: "import-policy", Kind: model.NodeKindLeafList, Config: true, LeafRefTarget: "/routing-policy/policy/name"})
	add(&model.SchemaNode{Path: "/network-instance/protocols/bgp/group/export-policy", Name: "export-policy", Kind: model.NodeKindLeafList, Config: true, LeafRefTarget: "/routing-policy/policy/name"})
	add(&model.SchemaNode{Path: "/network-instance/protocols/bgp/neighbor", Name: "neighbor", Kind: model.NodeKindList, Keys: []string{"peer-address"}, Config: true})
	add(&model.SchemaNode{Path: "/network-instance/protocols/bgp/neighbor/peer-group", Name: "peer-group", Kind: model.NodeKindLeaf, Config: true, LeafRefTarget: "/network-instance/protocols/bgp/group/group-name"})

	add(&model.SchemaNode{Path: "/routing-policy", Name: "routing-policy", Kind: model.NodeKindContainer, Config: true})
	add(&model.SchemaNode{Path: "/routing-policy/prefix-set", Name: "prefix-set", Kind: model.NodeKindList, Keys: []string{"name"}, Config: true})
	add(&model.SchemaNode{Path: "/routing-policy/prefix-set/prefix", Name: "prefix", Kind: model.NodeKindList, Keys: []string{"ip-prefix", "mask-length-range"}, Config: true})
	add(&model.SchemaNode{Path: "/routing-policy/policy", Name: "policy", Kind: model.NodeKindList, Keys: []string{"name"}, Config: true})
	add(&model.SchemaNode{Path: "/routing-policy/policy/name", Name: "name", Kind: model.NodeKindLeaf, Config: true})
	add(&model.SchemaNode{Path: "/routing-policy/policy/statement", Name: "statement", Kind: model.NodeKindList, Keys: []string{"name"}, Config: true})
	add(&model.SchemaNode{Path: "/routing-policy/policy/statement/match", Name: "match", Kind: model.NodeKindContainer, Config: true})
	add(&model.SchemaNode{Path: "/routing-policy/policy/statement/match/prefix-set", Name: "prefix-set", Kind: model.NodeKindLeaf, Config: true, LeafRefTarget: "/routing-policy/prefix-set/name"})

	return m
}

func (m *mockSchema) Lookup(path string) (*model.SchemaNode, bool) {
	n, ok := m.nodes[model.NormalizePath(path)]
	return n, ok
}

func (m *mockSchema) Children(path string) []*model.SchemaNode {
	return nil
}

func (m *mockSchema) ResolveLeafRef(node *model.SchemaNode) (*model.SchemaNode, bool) {
	if node == nil || node.LeafRefTarget == "" {
		return nil, false
	}
	return m.Lookup(node.LeafRefTarget)
}

func (m *mockSchema) Search(query string, limit int) []*model.SchemaNode {
	return nil
}

func (m *mockSchema) Stats() model.SchemaStats {
	return model.SchemaStats{TotalNodes: len(m.nodes)}
}

func TestParsePromptAndLine_Variants(t *testing.T) {
	tests := []struct {
		name              string
		lines             []string
		cursorRow         int
		wantMode          model.CLIMode
		wantDatastore     string
		wantCandidateMode string
		wantCandidateName string
		wantDirty         bool
		wantFlags         string
		wantHost          string
		wantUser          string
		wantPromptPath    []string
		wantCommand       string
		wantActivePath    []string
		wantCurrentToken  string
		wantTrailingSpace bool
	}{
		{
			name: "running root classic prompt",
			lines: []string{
				"--{ running }--[ / ]--",
				"A:leaf1# ",
			},
			cursorRow:      1,
			wantMode:       model.CLIModeCLI,
			wantDatastore:  model.DatastoreRunning,
			wantHost:       "leaf1",
			wantPromptPath: []string{},
			wantActivePath: []string{},
		},
		{
			name: "v26.7.2 running root with empty brackets, user@host, and clock toolbar",
			lines: []string{
				"--{ running }--[  ]--",
				"A:root@leaf1# info interface ethernet-1/1",
				"                                                              Mon 22:16",
			},
			cursorRow:        2,
			wantMode:         model.CLIModeCLI,
			wantDatastore:    model.DatastoreRunning,
			wantHost:         "leaf1",
			wantUser:         "root",
			wantPromptPath:   []string{},
			wantCommand:      "info",
			wantActivePath:   []string{"interface", "ethernet-1/1"},
			wantCurrentToken: "ethernet-1/1",
		},
		{
			name: "v26.7.2 candidate shared dirty nested without leading slash",
			lines: []string{
				"--{ * candidate shared default }--[ network-instance default protocols bgp ]--",
				"A:root@leaf1# set group SPINES import-policy ",
				"                                                              Mon 22:16",
			},
			cursorRow:         1,
			wantMode:          model.CLIModeCLI,
			wantDatastore:     model.DatastoreCandidate,
			wantCandidateMode: model.CandidateShared,
			wantCandidateName: "default",
			wantDirty:         true,
			wantFlags:         "*",
			wantHost:          "leaf1",
			wantUser:          "root",
			wantPromptPath:    []string{"network-instance", "default", "protocols", "bgp"},
			wantCommand:       "set",
			wantActivePath:    []string{"network-instance", "default", "protocols", "bgp", "group", "SPINES", "import-policy"},
			wantCurrentToken:  "",
			wantTrailingSpace: true,
		},
		{
			name: "candidate shared dirty nested with leading slash and ANSI colors",
			lines: []string{
				"\x1b[32m--{ * candidate shared default }--[ / network-instance default protocols bgp ]--\x1b[0m",
				"\x1b[1mA:leaf1#\x1b[0m set group SPINE imp",
			},
			cursorRow:         1,
			wantMode:          model.CLIModeCLI,
			wantDatastore:     model.DatastoreCandidate,
			wantCandidateMode: model.CandidateShared,
			wantCandidateName: "default",
			wantDirty:         true,
			wantFlags:         "*",
			wantHost:          "leaf1",
			wantPromptPath:    []string{"network-instance", "default", "protocols", "bgp"},
			wantCommand:       "set",
			wantActivePath:    []string{"network-instance", "default", "protocols", "bgp", "group", "SPINE", "imp"},
			wantCurrentToken:  "imp",
			wantTrailingSpace: false,
		},
		{
			name: "candidate private with + flag",
			lines: []string{
				"--{ + candidate private }--[ / interface ethernet-1/1 ]--",
				"A:leaf1# enter subinterface 0",
			},
			cursorRow:         1,
			wantMode:          model.CLIModeCLI,
			wantDatastore:     model.DatastoreCandidate,
			wantCandidateMode: model.CandidatePrivate,
			wantDirty:         false,
			wantFlags:         "+",
			wantHost:          "leaf1",
			wantPromptPath:    []string{"interface", "ethernet-1/1"},
			wantCommand:       "enter",
			wantActivePath:    []string{"interface", "ethernet-1/1", "subinterface", "0"},
			wantCurrentToken:  "0",
			wantTrailingSpace: false,
		},
		{
			name: "v26.7.2 candidate private named dirty nested",
			lines: []string{
				"--{ * candidate private private-root }--[ network-instance default protocols bgp ]--",
				"A:root@leaf1# delete group QUARANTINE",
			},
			cursorRow:         1,
			wantMode:          model.CLIModeCLI,
			wantDatastore:     model.DatastoreCandidate,
			wantCandidateMode: model.CandidatePrivate,
			wantCandidateName: "private-root",
			wantDirty:         true,
			wantFlags:         "*",
			wantHost:          "leaf1",
			wantUser:          "root",
			wantPromptPath:    []string{"network-instance", "default", "protocols", "bgp"},
			wantCommand:       "delete",
			wantActivePath:    []string{"network-instance", "default", "protocols", "bgp", "group", "QUARANTINE"},
			wantCurrentToken:  "QUARANTINE",
		},
		{
			name: "absolute path override from nested context",
			lines: []string{
				"--{ candidate shared default }--[ / network-instance default protocols bgp ]--",
				"A:leaf1# set / interface ethernet-1/1 description \"Uplink to spine1\"",
			},
			cursorRow:         1,
			wantMode:          model.CLIModeCLI,
			wantDatastore:     model.DatastoreCandidate,
			wantCandidateMode: model.CandidateShared,
			wantCandidateName: "default",
			wantHost:          "leaf1",
			wantPromptPath:    []string{"network-instance", "default", "protocols", "bgp"},
			wantCommand:       "set",
			wantActivePath:    []string{"interface", "ethernet-1/1", "description", "Uplink to spine1"},
			wantCurrentToken:  "Uplink to spine1",
			wantTrailingSpace: false,
		},
		{
			name: "slash-delimited absolute path preserving ethernet-1/1",
			lines: []string{
				"--{ running }--[ / ]--",
				"A:leaf1# info /interface/ethernet-1/1/subinterface",
			},
			cursorRow:        1,
			wantMode:         model.CLIModeCLI,
			wantDatastore:    model.DatastoreRunning,
			wantHost:         "leaf1",
			wantPromptPath:   []string{},
			wantCommand:      "info",
			wantActivePath:   []string{"interface", "ethernet-1/1", "subinterface"},
			wantCurrentToken: "/interface/ethernet-1/1/subinterface",
		},
		{
			name: "parent traversal with .. and ../..",
			lines: []string{
				"--{ running }--[ / network-instance default protocols bgp ]--",
				"A:leaf1# enter ../../interface ",
			},
			cursorRow:         1,
			wantMode:          model.CLIModeCLI,
			wantDatastore:     model.DatastoreRunning,
			wantHost:          "leaf1",
			wantPromptPath:    []string{"network-instance", "default", "protocols", "bgp"},
			wantCommand:       "enter",
			wantActivePath:    []string{"network-instance", "default", "interface"},
			wantCurrentToken:  "",
			wantTrailingSpace: true,
		},
		{
			name: "info from state with pipe modifier",
			lines: []string{
				"--{ running }--[  ]--",
				"A:root@leaf1# info from state interface ethernet-1/1 | as json",
			},
			cursorRow:        1,
			wantMode:         model.CLIModeCLI,
			wantDatastore:    model.DatastoreRunning,
			wantHost:         "leaf1",
			wantUser:         "root",
			wantPromptPath:   []string{},
			wantCommand:      "info",
			wantActivePath:   []string{"interface", "ethernet-1/1"},
			wantCurrentToken: "json",
		},
		{
			name: "enter candidate does not pollute ActivePath",
			lines: []string{
				"--{ running }--[ / interface ethernet-1/1 ]--",
				"A:leaf1# enter candidate private",
			},
			cursorRow:        1,
			wantMode:         model.CLIModeCLI,
			wantDatastore:    model.DatastoreRunning,
			wantHost:         "leaf1",
			wantPromptPath:   []string{"interface", "ethernet-1/1"},
			wantCommand:      "enter",
			wantActivePath:   []string{"interface", "ethernet-1/1"},
			wantCurrentToken: "private",
		},
		{
			name: "pager mode preserves enclosing prompt context",
			lines: []string{
				"--{ running }--[ network-instance default ]--",
				"A:root@leaf1# show interface brief",
				"| ethernet-1/1 | enable | up |",
				"--More-- (42%)",
			},
			cursorRow:      3,
			wantMode:       model.CLIModePager,
			wantDatastore:  model.DatastoreRunning,
			wantHost:       "leaf1",
			wantUser:       "root",
			wantPromptPath: []string{"network-instance", "default"},
		},
		{
			name: "bash prompt fallback",
			lines: []string{
				"admin@leaf1:~$ ls -la ",
			},
			cursorRow:         0,
			wantMode:          model.CLIModeBash,
			wantHost:          "leaf1",
			wantCurrentToken:  "",
			wantTrailingSpace: true,
		},
		{
			name: "unclosed quote does not count trailing space as token separator",
			lines: []string{
				"--{ candidate shared default }--[ / interface ethernet-1/1 ]--",
				`A:leaf1# set description "Uplink to `,
			},
			cursorRow:         1,
			wantMode:          model.CLIModeCLI,
			wantDatastore:     model.DatastoreCandidate,
			wantCandidateMode: model.CandidateShared,
			wantCandidateName: "default",
			wantHost:          "leaf1",
			wantPromptPath:    []string{"interface", "ethernet-1/1"},
			wantCommand:       "set",
			wantActivePath:    []string{"interface", "ethernet-1/1", "description", "Uplink to "},
			wantCurrentToken:  "Uplink to ",
			wantTrailingSpace: false,
		},
		{
			name: "v26.7.2 prompt_toolkit ghost placeholder stripped defensively",
			lines: []string{
				"--{ candidate shared default }--[ network-instance vrf-cust ]--",
				"A:root@leaf1# interface <name>",
			},
			cursorRow:         1,
			wantMode:          model.CLIModeCLI,
			wantDatastore:     model.DatastoreCandidate,
			wantCandidateMode: model.CandidateShared,
			wantCandidateName: "default",
			wantHost:          "leaf1",
			wantUser:          "root",
			wantPromptPath:    []string{"network-instance", "vrf-cust"},
			wantActivePath:    []string{"network-instance", "vrf-cust", "interface"},
			wantCurrentToken:  "",
			wantTrailingSpace: true,
		},
		{
			name: "soft-wrapped 2-line prompt header (wrap before ]--)",
			lines: []string{
				"--{ candidate shared default }--[ network-instance default protocols bgp group SPINES",
				"]--",
				"A:root@leaf1# import-policy [",
			},
			cursorRow:         2,
			wantMode:          model.CLIModeCLI,
			wantDatastore:     model.DatastoreCandidate,
			wantCandidateMode: model.CandidateShared,
			wantCandidateName: "default",
			wantHost:          "leaf1",
			wantUser:          "root",
			wantPromptPath:    []string{"network-instance", "default", "protocols", "bgp", "group", "SPINES"},
			wantActivePath:    []string{"network-instance", "default", "protocols", "bgp", "group", "SPINES", "import-policy"},
			wantCurrentToken:  "[",
			wantTrailingSpace: false,
		},
		{
			name: "soft-wrapped 3-line dirty prompt header (wrap mid-path and before --)",
			lines: []string{
				"--{ * candidate shared default }--[ network-instance default protocols",
				"bgp group SPINES ]",
				"--",
				"A:root@leaf1# export-policy ",
			},
			cursorRow:         3,
			wantMode:          model.CLIModeCLI,
			wantDatastore:     model.DatastoreCandidate,
			wantCandidateMode: model.CandidateShared,
			wantCandidateName: "default",
			wantDirty:         true,
			wantFlags:         "*",
			wantHost:          "leaf1",
			wantUser:          "root",
			wantPromptPath:    []string{"network-instance", "default", "protocols", "bgp", "group", "SPINES"},
			wantActivePath:    []string{"network-instance", "default", "protocols", "bgp", "group", "SPINES", "export-policy"},
			wantCurrentToken:  "",
			wantTrailingSpace: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := ParsePromptAndLine(tc.lines, tc.cursorRow)
			if got.Mode != tc.wantMode {
				t.Errorf("Mode = %q, want %q", got.Mode, tc.wantMode)
			}
			if got.Datastore != tc.wantDatastore {
				t.Errorf("Datastore = %q, want %q", got.Datastore, tc.wantDatastore)
			}
			if got.CandidateMode != tc.wantCandidateMode {
				t.Errorf("CandidateMode = %q, want %q", got.CandidateMode, tc.wantCandidateMode)
			}
			if got.CandidateName != tc.wantCandidateName {
				t.Errorf("CandidateName = %q, want %q", got.CandidateName, tc.wantCandidateName)
			}
			if got.Dirty != tc.wantDirty {
				t.Errorf("Dirty = %v, want %v", got.Dirty, tc.wantDirty)
			}
			if got.PromptFlags != tc.wantFlags {
				t.Errorf("PromptFlags = %q, want %q", got.PromptFlags, tc.wantFlags)
			}
			if got.Hostname != tc.wantHost {
				t.Errorf("Hostname = %q, want %q", got.Hostname, tc.wantHost)
			}
			if got.Username != tc.wantUser {
				t.Errorf("Username = %q, want %q", got.Username, tc.wantUser)
			}
			if tc.wantPromptPath != nil && !reflect.DeepEqual(got.PromptPath, tc.wantPromptPath) {
				t.Errorf("PromptPath = %#v, want %#v", got.PromptPath, tc.wantPromptPath)
			}
			if got.Command != tc.wantCommand {
				t.Errorf("Command = %q, want %q", got.Command, tc.wantCommand)
			}
			if tc.wantActivePath != nil && !reflect.DeepEqual(got.ActivePath, tc.wantActivePath) {
				t.Errorf("ActivePath = %#v, want %#v", got.ActivePath, tc.wantActivePath)
			}
			if got.CurrentToken != tc.wantCurrentToken {
				t.Errorf("CurrentToken = %q, want %q", got.CurrentToken, tc.wantCurrentToken)
			}
			if got.TrailingSpace != tc.wantTrailingSpace {
				t.Errorf("TrailingSpace = %v, want %v", got.TrailingSpace, tc.wantTrailingSpace)
			}
		})
	}
}

func TestResolveClickedLine_InfoFlat(t *testing.T) {
	schema := newMockSchema()

	t.Run("bgp import-policy leaf-list with schema", func(t *testing.T) {
		line := "set / network-instance default protocols bgp group SPINES import-policy [ IMPORT-SPINE EXPORT-LOOPBACKS ]"
		col := strings.Index(line, "IMPORT-SPINE") + 2
		got := ResolveClickedLine([]string{line}, 0, col, model.CLIContext{}, schema)

		if got.Source != model.ClickSourceInfoFlat {
			t.Fatalf("Source = %q, want %q", got.Source, model.ClickSourceInfoFlat)
		}
		if got.ClickedWord != "IMPORT-SPINE" {
			t.Errorf("ClickedWord = %q, want IMPORT-SPINE", got.ClickedWord)
		}
		if got.SchemaPath != "/network-instance/protocols/bgp/group/import-policy" {
			t.Errorf("SchemaPath = %q, want /network-instance/protocols/bgp/group/import-policy", got.SchemaPath)
		}
		if got.ReconstructedPath != "/network-instance default protocols bgp group SPINES import-policy" {
			t.Errorf("ReconstructedPath = %q", got.ReconstructedPath)
		}
		wantKeys := map[string]string{"network-instance": "default", "group": "SPINES"}
		if !reflect.DeepEqual(got.KeyValues, wantKeys) {
			t.Errorf("KeyValues = %#v, want %#v", got.KeyValues, wantKeys)
		}
		if got.ReferencedValue != "IMPORT-SPINE" {
			t.Errorf("ReferencedValue = %q, want IMPORT-SPINE", got.ReferencedValue)
		}
		wantVals := []string{"IMPORT-SPINE", "EXPORT-LOOPBACKS"}
		if !reflect.DeepEqual(got.ReferencedValues, wantVals) {
			t.Errorf("ReferencedValues = %#v, want %#v", got.ReferencedValues, wantVals)
		}

		// Click second policy name -> ReferencedValue should select the clicked one.
		col2 := strings.Index(line, "EXPORT-LOOPBACKS") + 3
		got2 := ResolveClickedLine([]string{line}, 0, col2, model.CLIContext{}, schema)
		if got2.ReferencedValue != "EXPORT-LOOPBACKS" {
			t.Errorf("second click ReferencedValue = %q, want EXPORT-LOOPBACKS", got2.ReferencedValue)
		}
	})

	t.Run("multi-key prefix-set entry with and without schema", func(t *testing.T) {
		line := "set / routing-policy prefix-set LOOPBACKS-V4 prefix 10.255.0.0/16 mask-length-range 32..32"
		col := strings.Index(line, "10.255.0.0/16") + 3

		for _, s := range []model.SchemaIndex{schema, nil} {
			got := ResolveClickedLine([]string{line}, 0, col, model.CLIContext{}, s)
			if got.SchemaPath != "/routing-policy/prefix-set/prefix" {
				t.Errorf("schema=%v: SchemaPath = %q, want /routing-policy/prefix-set/prefix", s != nil, got.SchemaPath)
			}
			wantKeys := map[string]string{
				"prefix-set":        "LOOPBACKS-V4",
				"prefix":            "10.255.0.0/16",
				"mask-length-range": "32..32",
			}
			if !reflect.DeepEqual(got.KeyValues, wantKeys) {
				t.Errorf("schema=%v: KeyValues = %#v, want %#v", s != nil, got.KeyValues, wantKeys)
			}
		}
	})

	t.Run("interface subinterface ipv4 admin-state heuristic without schema", func(t *testing.T) {
		line := "set / interface ethernet-1/1 subinterface 0 ipv4 admin-state enable"
		col := strings.Index(line, "admin-state") + 2
		got := ResolveClickedLine([]string{line}, 0, col, model.CLIContext{}, nil)

		if got.SchemaPath != "/interface/subinterface/ipv4/admin-state" {
			t.Errorf("SchemaPath = %q, want /interface/subinterface/ipv4/admin-state", got.SchemaPath)
		}
		if got.ReferencedValue != "enable" {
			t.Errorf("ReferencedValue = %q, want enable", got.ReferencedValue)
		}
		wantKeys := map[string]string{"interface": "ethernet-1/1", "subinterface": "0"}
		if !reflect.DeepEqual(got.KeyValues, wantKeys) {
			t.Errorf("KeyValues = %#v, want %#v", got.KeyValues, wantKeys)
		}
	})

	t.Run("quoted description value", func(t *testing.T) {
		line := `set / interface ethernet-1/1 description "Uplink to spine1"`
		col := strings.Index(line, "description") + 1
		got := ResolveClickedLine([]string{line}, 0, col, model.CLIContext{}, schema)

		if got.SchemaPath != "/interface/description" {
			t.Errorf("SchemaPath = %q, want /interface/description", got.SchemaPath)
		}
		if got.ReferencedValue != "Uplink to spine1" {
			t.Errorf("ReferencedValue = %q, want %q", got.ReferencedValue, "Uplink to spine1")
		}
	})
}

func TestResolveClickedLine_InfoBlock(t *testing.T) {
	schema := newMockSchema()

	t.Run("root hierarchical braced info block with closed sibling blocks", func(t *testing.T) {
		lines := []string{
			"--{ running }--[  ]--",
			"A:root@leaf1# info",
			"    interface ethernet-1/1 {",
			`        description "Uplink to spine1"`,
			"        admin-state enable",
			"        subinterface 0 {",
			"            ipv4 {",
			"                admin-state enable",
			"                address 10.0.1.1/31 {",
			"                }",
			"            }",
			"        }",
			"    }",
			"    network-instance default {",
			"        type default",
			"        interface ethernet-1/1.0 {",
			"        }",
			"        protocols {",
			"            bgp {",
			"                autonomous-system 65001",
			"                import-policy [",
			"                    IMPORT-SPINE",
			"                    EXPORT-LOOPBACKS",
			"                ]",
			"                group SPINES {",
			"                    peer-as 65000",
			"                    import-policy [ IMPORT-SPINE ]",
			"                }",
			"            }",
			"        }",
			"    }",
		}

		// 1. Click ipv4 admin-state (row 7)
		row := 7
		col := strings.Index(lines[row], "admin-state") + 1
		got := ResolveClickedLine(lines, row, col, model.CLIContext{}, schema)
		if got.Source != model.ClickSourceInfoBlock {
			t.Fatalf("Source = %q, want info-block", got.Source)
		}
		if got.SchemaPath != "/interface/subinterface/ipv4/admin-state" {
			t.Errorf("SchemaPath = %q, want /interface/subinterface/ipv4/admin-state", got.SchemaPath)
		}
		if got.ReconstructedPath != "/interface ethernet-1/1 subinterface 0 ipv4 admin-state" {
			t.Errorf("ReconstructedPath = %q", got.ReconstructedPath)
		}
		if got.ReferencedValue != "enable" {
			t.Errorf("ReferencedValue = %q, want enable", got.ReferencedValue)
		}
		if got.KeyValues["interface"] != "ethernet-1/1" || got.KeyValues["subinterface"] != "0" {
			t.Errorf("KeyValues = %#v", got.KeyValues)
		}

		// 2. Click network-instance interface binding block header (row 15: "interface ethernet-1/1.0 {")
		row = 15
		col = strings.Index(lines[row], "ethernet-1/1.0") + 2
		got = ResolveClickedLine(lines, row, col, model.CLIContext{}, schema)
		if got.SchemaPath != "/network-instance/interface" {
			t.Errorf("SchemaPath = %q, want /network-instance/interface", got.SchemaPath)
		}
		if got.ClickedWord != "ethernet-1/1.0" {
			t.Errorf("ClickedWord = %q, want ethernet-1/1.0", got.ClickedWord)
		}
		if got.ReferencedValue != "ethernet-1/1.0" {
			t.Errorf("ReferencedValue = %q, want ethernet-1/1.0", got.ReferencedValue)
		}
		if got.KeyValues["network-instance"] != "default" || got.KeyValues["interface"] != "ethernet-1/1.0" {
			t.Errorf("KeyValues = %#v", got.KeyValues)
		}

		// 3. Click multi-line leaf-list item (row 21: "IMPORT-SPINE" inside "import-policy [ ... ]")
		row = 21
		col = strings.Index(lines[row], "IMPORT-SPINE") + 2
		got = ResolveClickedLine(lines, row, col, model.CLIContext{}, schema)
		if got.SchemaPath != "/network-instance/protocols/bgp/import-policy" {
			t.Errorf("SchemaPath = %q, want /network-instance/protocols/bgp/import-policy", got.SchemaPath)
		}
		if got.ReferencedValue != "IMPORT-SPINE" {
			t.Errorf("ReferencedValue = %q, want IMPORT-SPINE", got.ReferencedValue)
		}
		wantVals := []string{"IMPORT-SPINE", "EXPORT-LOOPBACKS"}
		if !reflect.DeepEqual(got.ReferencedValues, wantVals) {
			t.Errorf("ReferencedValues = %#v, want %#v", got.ReferencedValues, wantVals)
		}

		// 4. Click inline leaf-list inside group SPINES (row 26: "import-policy [ IMPORT-SPINE ]")
		row = 26
		col = strings.Index(lines[row], "IMPORT-SPINE") + 1
		got = ResolveClickedLine(lines, row, col, model.CLIContext{}, schema)
		if got.SchemaPath != "/network-instance/protocols/bgp/group/import-policy" {
			t.Errorf("SchemaPath = %q, want /network-instance/protocols/bgp/group/import-policy", got.SchemaPath)
		}
		if got.ReconstructedPath != "/network-instance default protocols bgp group SPINES import-policy" {
			t.Errorf("ReconstructedPath = %q", got.ReconstructedPath)
		}
		if got.ReferencedValue != "IMPORT-SPINE" {
			t.Errorf("ReferencedValue = %q, want IMPORT-SPINE", got.ReferencedValue)
		}
		if got.KeyValues["network-instance"] != "default" || got.KeyValues["group"] != "SPINES" {
			t.Errorf("KeyValues = %#v", got.KeyValues)
		}
	})

	t.Run("nested prompt header anchors relative info block", func(t *testing.T) {
		lines := []string{
			"--{ * candidate shared default }--[ network-instance default protocols bgp ]--",
			"A:root@leaf1# info",
			"    autonomous-system 65001",
			"    group SPINES {",
			"        import-policy [ IMPORT-SPINE ]",
			"    }",
		}

		// Test both with schema and without schema (nil).
		for _, s := range []model.SchemaIndex{schema, nil} {
			col := strings.Index(lines[4], "IMPORT-SPINE") + 2
			got := ResolveClickedLine(lines, 4, col, model.CLIContext{}, s)
			if got.SchemaPath != "/network-instance/protocols/bgp/group/import-policy" {
				t.Errorf("schema=%v: SchemaPath = %q, want /network-instance/protocols/bgp/group/import-policy", s != nil, got.SchemaPath)
			}
			if got.ReconstructedPath != "/network-instance default protocols bgp group SPINES import-policy" {
				t.Errorf("schema=%v: ReconstructedPath = %q", s != nil, got.ReconstructedPath)
			}
			if got.ReferencedValue != "IMPORT-SPINE" {
				t.Errorf("schema=%v: ReferencedValue = %q, want IMPORT-SPINE", s != nil, got.ReferencedValue)
			}
		}
	})

	t.Run("info with explicit root path ignores nested prompt anchor", func(t *testing.T) {
		lines := []string{
			"--{ running }--[ network-instance default protocols bgp ]--",
			"A:root@leaf1# info / interface ethernet-1/1",
			"    interface ethernet-1/1 {",
			"        admin-state enable",
			"    }",
		}
		col := strings.Index(lines[3], "admin-state") + 1
		got := ResolveClickedLine(lines, 3, col, model.CLIContext{}, schema)
		if got.SchemaPath != "/interface/admin-state" {
			t.Errorf("SchemaPath = %q, want /interface/admin-state", got.SchemaPath)
		}
		if got.ReconstructedPath != "/interface ethernet-1/1 admin-state" {
			t.Errorf("ReconstructedPath = %q", got.ReconstructedPath)
		}
	})

	t.Run("info with-context does not duplicate prompt path", func(t *testing.T) {
		lines := []string{
			"--{ running }--[ network-instance default ]--",
			"A:root@leaf1# info with-context",
			"    network-instance default {",
			"        type default",
			"    }",
		}
		col := strings.Index(lines[3], "type") + 1
		got := ResolveClickedLine(lines, 3, col, model.CLIContext{}, schema)
		if got.SchemaPath != "/network-instance/type" {
			t.Errorf("SchemaPath = %q, want /network-instance/type", got.SchemaPath)
		}
		if got.ReconstructedPath != "/network-instance default type" {
			t.Errorf("ReconstructedPath = %q", got.ReconstructedPath)
		}
	})

	t.Run("v26.7.2 info <path> outputs interior body without echoing outer block", func(t *testing.T) {
		lines := []string{
			"--{ running }--[  ]--",
			"A:root@leaf1# info interface ethernet-1/1",
			`    description "Uplink to spine1"`,
			"    admin-state enable",
			"    subinterface 0 {",
			`        description "P2P link to spine1"`,
			"        ipv4 {",
			"            admin-state enable",
			"        }",
			"    }",
		}

		// Click subinterface description (row 5)
		col := strings.Index(lines[5], "description") + 2
		got := ResolveClickedLine(lines, 5, col, model.CLIContext{}, schema)
		if got.SchemaPath != "/interface/subinterface/description" {
			t.Errorf("SchemaPath = %q, want /interface/subinterface/description", got.SchemaPath)
		}
		if got.ReconstructedPath != "/interface ethernet-1/1 subinterface 0 description" {
			t.Errorf("ReconstructedPath = %q, want /interface ethernet-1/1 subinterface 0 description", got.ReconstructedPath)
		}
		if got.KeyValues["interface"] != "ethernet-1/1" || got.KeyValues["subinterface"] != "0" {
			t.Errorf("KeyValues = %#v", got.KeyValues)
		}
		if got.ReferencedValue != "P2P link to spine1" {
			t.Errorf("ReferencedValue = %q, want P2P link to spine1", got.ReferencedValue)
		}

		// Click top-level interface description (row 2)
		col2 := strings.Index(lines[2], "description") + 2
		got2 := ResolveClickedLine(lines, 2, col2, model.CLIContext{}, schema)
		if got2.SchemaPath != "/interface/description" {
			t.Errorf("SchemaPath = %q, want /interface/description", got2.SchemaPath)
		}
		if got2.ReconstructedPath != "/interface ethernet-1/1 description" {
			t.Errorf("ReconstructedPath = %q, want /interface ethernet-1/1 description", got2.ReconstructedPath)
		}
	})

	t.Run("v26.7.2 info deep bgp group path interior body leaf-list click", func(t *testing.T) {
		lines := []string{
			"--{ running }--[  ]--",
			"A:root@leaf1# info network-instance default protocols bgp group SPINES",
			"    peer-as 65000",
			"    import-policy [",
			"        IMPORT-SPINE",
			"    ]",
		}

		// Click "import-policy [" line (row 3)
		col := strings.Index(lines[3], "import-policy") + 2
		got := ResolveClickedLine(lines, 3, col, model.CLIContext{}, schema)
		if got.SchemaPath != "/network-instance/protocols/bgp/group/import-policy" {
			t.Errorf("SchemaPath = %q, want /network-instance/protocols/bgp/group/import-policy", got.SchemaPath)
		}
		if got.ReconstructedPath != "/network-instance default protocols bgp group SPINES import-policy" {
			t.Errorf("ReconstructedPath = %q", got.ReconstructedPath)
		}
		if got.ReferencedValue != "IMPORT-SPINE" {
			t.Errorf("ReferencedValue = %q, want IMPORT-SPINE", got.ReferencedValue)
		}
		if got.KeyValues["network-instance"] != "default" || got.KeyValues["group"] != "SPINES" {
			t.Errorf("KeyValues = %#v", got.KeyValues)
		}
	})

	t.Run("info wildcard or list name echoing outer block does not duplicate path", func(t *testing.T) {
		lines := []string{
			"--{ running }--[  ]--",
			"A:root@leaf1# info interface ethernet-1/*",
			"    interface ethernet-1/1 {",
			"        admin-state enable",
			"    }",
		}
		col := strings.Index(lines[3], "admin-state") + 2
		got := ResolveClickedLine(lines, 3, col, model.CLIContext{}, schema)
		if got.SchemaPath != "/interface/admin-state" {
			t.Errorf("SchemaPath = %q, want /interface/admin-state", got.SchemaPath)
		}
		if got.ReconstructedPath != "/interface ethernet-1/1 admin-state" {
			t.Errorf("ReconstructedPath = %q, want /interface ethernet-1/1 admin-state", got.ReconstructedPath)
		}

		// Clicking the block header itself ("interface ethernet-1/1 {") under "info interface"
		lines2 := []string{
			"--{ running }--[  ]--",
			"A:root@leaf1# info interface",
			"    interface ethernet-1/1 {",
			"        admin-state enable",
			"    }",
		}
		col2 := strings.Index(lines2[2], "ethernet-1/1") + 2
		got2 := ResolveClickedLine(lines2, 2, col2, model.CLIContext{}, schema)
		if got2.SchemaPath != "/interface" {
			t.Errorf("SchemaPath = %q, want /interface", got2.SchemaPath)
		}
		if got2.ReconstructedPath != "/interface ethernet-1/1" {
			t.Errorf("ReconstructedPath = %q, want /interface ethernet-1/1", got2.ReconstructedPath)
		}
	})

	t.Run("info block under wrapped multi-line prompt header", func(t *testing.T) {
		lines := []string{
			"--{ candidate shared default }--[ network-instance default protocols bgp group SPINES",
			"]--",
			"A:root@leaf1# info",
			"    peer-as 65000",
			"    import-policy [ IMPORT-SPINE ]",
		}
		col := strings.Index(lines[4], "IMPORT-SPINE") + 2
		got := ResolveClickedLine(lines, 4, col, model.CLIContext{}, schema)
		if got.SchemaPath != "/network-instance/protocols/bgp/group/import-policy" {
			t.Errorf("SchemaPath = %q, want /network-instance/protocols/bgp/group/import-policy", got.SchemaPath)
		}
		if got.ReconstructedPath != "/network-instance default protocols bgp group SPINES import-policy" {
			t.Errorf("ReconstructedPath = %q", got.ReconstructedPath)
		}
		if got.ReferencedValue != "IMPORT-SPINE" {
			t.Errorf("ReferencedValue = %q, want IMPORT-SPINE", got.ReferencedValue)
		}
	})
}

func TestResolveClickedLine_ShowAndPrompt(t *testing.T) {
	schema := newMockSchema()

	t.Run("show interface brief table click", func(t *testing.T) {
		lines := []string{
			"--{ running }--[  ]--",
			"A:root@leaf1# show interface brief",
			"+---------------+-------------+------------+-------+------+------------------+",
			"|     Port      | Admin State | Oper State | Speed | Type |   Description    |",
			"+===============+=============+============+=======+======+==================+",
			"| ethernet-1/1  | enable      | up         | 25G   |      | Uplink to spine1 |",
			"| ethernet-1/3.100 | enable   | up         |       |      | Customer VLAN    |",
			"+---------------+-------------+------------+-------+------+------------------+",
		}

		// Click border -> unknown
		border := ResolveClickedLine(lines, 2, 5, model.CLIContext{}, schema)
		if border.Source != model.ClickSourceUnknown {
			t.Errorf("border Source = %q, want unknown", border.Source)
		}

		// Click ethernet-1/1
		col := strings.Index(lines[5], "ethernet-1/1") + 3
		got := ResolveClickedLine(lines, 5, col, model.CLIContext{}, schema)
		if got.Source != model.ClickSourceShow {
			t.Errorf("Source = %q, want show", got.Source)
		}
		if got.ClickedWord != "ethernet-1/1" {
			t.Errorf("ClickedWord = %q, want ethernet-1/1", got.ClickedWord)
		}
		if got.SchemaPath != "/interface" {
			t.Errorf("SchemaPath = %q, want /interface", got.SchemaPath)
		}
		if got.KeyValues["interface"] != "ethernet-1/1" {
			t.Errorf("KeyValues = %#v", got.KeyValues)
		}

		// Click ethernet-1/3.100
		col2 := strings.Index(lines[6], "ethernet-1/3.100") + 4
		got2 := ResolveClickedLine(lines, 6, col2, model.CLIContext{}, schema)
		if got2.SchemaPath != "/interface/subinterface" {
			t.Errorf("SchemaPath = %q, want /interface/subinterface", got2.SchemaPath)
		}
		if got2.KeyValues["interface"] != "ethernet-1/3" || got2.KeyValues["subinterface"] != "100" {
			t.Errorf("KeyValues = %#v", got2.KeyValues)
		}
	})

	t.Run("prompt header breadcrumb click", func(t *testing.T) {
		line := "--{ * candidate shared default }--[ network-instance default protocols bgp ]--"
		col := strings.Index(line, "protocols") + 2
		got := ResolveClickedLine([]string{line}, 0, col, model.CLIContext{}, schema)
		if got.Source != model.ClickSourcePrompt {
			t.Errorf("Source = %q, want prompt", got.Source)
		}
		if got.SchemaPath != "/network-instance/protocols" {
			t.Errorf("SchemaPath = %q, want /network-instance/protocols", got.SchemaPath)
		}
		if got.KeyValues["network-instance"] != "default" {
			t.Errorf("KeyValues = %#v", got.KeyValues)
		}
	})

	t.Run("clock toolbar line click returns unknown", func(t *testing.T) {
		lines := []string{
			"--{ running }--[  ]--",
			"A:root@leaf1# ",
			"                                                              Mon 22:16",
		}
		got := ResolveClickedLine(lines, 2, 65, model.CLIContext{}, schema)
		if got.Source != model.ClickSourceUnknown {
			t.Errorf("Source = %q, want unknown", got.Source)
		}
	})
}

func TestParsePromptAndLine_SoftWrappedMidToken(t *testing.T) {
	tests := []struct {
		name           string
		lines          []string
		cursorRow      int
		paneWidth      int
		wantPromptPath []string
		wantActivePath []string
		wantRawPrompt  string
	}{
		{
			name: "live 86-col capture mid-IPv4 wrap (paneWidth=0 heuristic)",
			lines: []string{
				"--{ candidate shared default }--[ network-instance vrf-cust protocols bgp neighbor 192",
				".168.100.2 ]--",
				"A:root@leaf1# peer-group ",
			},
			cursorRow:      2,
			paneWidth:      0,
			wantPromptPath: []string{"network-instance", "vrf-cust", "protocols", "bgp", "neighbor", "192.168.100.2"},
			wantActivePath: []string{"network-instance", "vrf-cust", "protocols", "bgp", "neighbor", "192.168.100.2", "peer-group"},
			wantRawPrompt:  "--{ candidate shared default }--[ network-instance vrf-cust protocols bgp neighbor 192.168.100.2 ]--",
		},
		{
			name: "live 86-col capture mid-IPv4 wrap (paneWidth=86 exact)",
			lines: []string{
				"--{ candidate shared default }--[ network-instance vrf-cust protocols bgp neighbor 192",
				".168.100.2 ]--",
				"A:root@leaf1# peer-group ",
			},
			cursorRow:      2,
			paneWidth:      86,
			wantPromptPath: []string{"network-instance", "vrf-cust", "protocols", "bgp", "neighbor", "192.168.100.2"},
			wantActivePath: []string{"network-instance", "vrf-cust", "protocols", "bgp", "neighbor", "192.168.100.2", "peer-group"},
			wantRawPrompt:  "--{ candidate shared default }--[ network-instance vrf-cust protocols bgp neighbor 192.168.100.2 ]--",
		},
		{
			name: "mid-IPv4 wrap with trailing dot on first line",
			lines: []string{
				"--{ candidate shared default }--[ network-instance vrf-cust protocols bgp neighbor 192.",
				"168.100.2 ]--",
				"A:root@leaf1# ",
			},
			cursorRow:      2,
			paneWidth:      0,
			wantPromptPath: []string{"network-instance", "vrf-cust", "protocols", "bgp", "neighbor", "192.168.100.2"},
			wantActivePath: []string{"network-instance", "vrf-cust", "protocols", "bgp", "neighbor", "192.168.100.2"},
		},
		{
			name: "mid-IPv4 wrap inside octet without dot at edge (paneWidth=0)",
			lines: []string{
				"--{ candidate shared default }--[ network-instance vrf-cust protocols bgp neighbor 192.168.1",
				"00.2 ]--",
				"A:root@leaf1# ",
			},
			cursorRow:      2,
			paneWidth:      0,
			wantPromptPath: []string{"network-instance", "vrf-cust", "protocols", "bgp", "neighbor", "192.168.100.2"},
			wantActivePath: []string{"network-instance", "vrf-cust", "protocols", "bgp", "neighbor", "192.168.100.2"},
		},
		{
			name: "mid-IPv6 wrap with trailing colon",
			lines: []string{
				"--{ candidate shared default }--[ network-instance vrf-cust protocols bgp neighbor 2001:db8:",
				"1::1 ]--",
				"A:root@leaf1# ",
			},
			cursorRow:      2,
			paneWidth:      0,
			wantPromptPath: []string{"network-instance", "vrf-cust", "protocols", "bgp", "neighbor", "2001:db8:1::1"},
			wantActivePath: []string{"network-instance", "vrf-cust", "protocols", "bgp", "neighbor", "2001:db8:1::1"},
		},
		{
			name: "mid-IPv6 wrap with leading colon",
			lines: []string{
				"--{ candidate shared default }--[ network-instance vrf-cust protocols bgp neighbor 2001:db8",
				":1::1 ]--",
				"A:root@leaf1# ",
			},
			cursorRow:      2,
			paneWidth:      0,
			wantPromptPath: []string{"network-instance", "vrf-cust", "protocols", "bgp", "neighbor", "2001:db8:1::1"},
			wantActivePath: []string{"network-instance", "vrf-cust", "protocols", "bgp", "neighbor", "2001:db8:1::1"},
		},
		{
			name: "mid-IPv6 wrap after double colon continues address",
			lines: []string{
				"--{ candidate shared default }--[ network-instance vrf-cust protocols bgp neighbor 2001:db8::",
				"1 ]--",
				"A:root@leaf1# ",
			},
			cursorRow:      2,
			paneWidth:      0,
			wantPromptPath: []string{"network-instance", "vrf-cust", "protocols", "bgp", "neighbor", "2001:db8::1"},
			wantActivePath: []string{"network-instance", "vrf-cust", "protocols", "bgp", "neighbor", "2001:db8::1"},
		},
		{
			name: "complete IPv6 address ending in double colon followed by child container preserves space",
			lines: []string{
				"--{ candidate shared default }--[ network-instance vrf-cust protocols bgp neighbor 2001:db8::",
				"transport ]--",
				"A:root@leaf1# ",
			},
			cursorRow:      2,
			paneWidth:      0,
			wantPromptPath: []string{"network-instance", "vrf-cust", "protocols", "bgp", "neighbor", "2001:db8::", "transport"},
			wantActivePath: []string{"network-instance", "vrf-cust", "protocols", "bgp", "neighbor", "2001:db8::", "transport"},
		},
		{
			name: "mid-interface wrap with trailing slash (ethernet-1/ + 1)",
			lines: []string{
				"--{ candidate shared default }--[ interface ethernet-1/",
				"1 ]--",
				"A:root@leaf1# ",
			},
			cursorRow:      2,
			paneWidth:      0,
			wantPromptPath: []string{"interface", "ethernet-1/1"},
			wantActivePath: []string{"interface", "ethernet-1/1"},
		},
		{
			name: "mid-interface wrap with leading slash (ethernet-1 + /1.0)",
			lines: []string{
				"--{ candidate shared default }--[ network-instance vrf-cust interface ethernet-1",
				"/1.0 ]--",
				"A:root@leaf1# ",
			},
			cursorRow:      2,
			paneWidth:      0,
			wantPromptPath: []string{"network-instance", "vrf-cust", "interface", "ethernet-1/1.0"},
			wantActivePath: []string{"network-instance", "vrf-cust", "interface", "ethernet-1/1.0"},
		},
		{
			name: "mid-subinterface wrap with trailing dot (ethernet-1/3. + 100)",
			lines: []string{
				"--{ candidate shared default }--[ network-instance vrf-cust interface ethernet-1/3.",
				"100 ]--",
				"A:root@leaf1# ",
			},
			cursorRow:      2,
			paneWidth:      0,
			wantPromptPath: []string{"network-instance", "vrf-cust", "interface", "ethernet-1/3.100"},
			wantActivePath: []string{"network-instance", "vrf-cust", "interface", "ethernet-1/3.100"},
		},
		{
			name: "standalone root slash wrap preserves space",
			lines: []string{
				"--{ running }--[ /",
				"network-instance default ]--",
				"A:root@leaf1# ",
			},
			cursorRow:      2,
			paneWidth:      0,
			wantPromptPath: []string{"network-instance", "default"},
			wantActivePath: []string{"network-instance", "default"},
			wantRawPrompt:  "--{ running }--[ / network-instance default ]--",
		},
		{
			name: "mid-word hyphen wrap (network-instance vrf- + cust) without paneWidth",
			lines: []string{
				"--{ candidate shared default }--[ network-instance vrf-",
				"cust ]--",
				"A:root@leaf1# ",
			},
			cursorRow:      2,
			paneWidth:      0,
			wantPromptPath: []string{"network-instance", "vrf-cust"},
			wantActivePath: []string{"network-instance", "vrf-cust"},
		},
		{
			name: "mid-word wrap at exact paneWidth (group SPI + NES)",
			lines: []string{
				"--{ candidate shared default }--[ network-instance default protocols bgp group SPI",
				"NES ]--",
				"A:root@leaf1# ",
			},
			cursorRow:      2,
			paneWidth:      len("--{ candidate shared default }--[ network-instance default protocols bgp group SPI"),
			wantPromptPath: []string{"network-instance", "default", "protocols", "bgp", "group", "SPINES"},
			wantActivePath: []string{"network-instance", "default", "protocols", "bgp", "group", "SPINES"},
			wantRawPrompt:  "--{ candidate shared default }--[ network-instance default protocols bgp group SPINES ]--",
		},
		{
			name: "space-boundary wrap before ]-- at exact paneWidth",
			lines: []string{
				"--{ candidate shared default }--[ network-instance default protocols bgp group SPINES",
				"]--",
				"A:root@leaf1# ",
			},
			cursorRow:      2,
			paneWidth:      len("--{ candidate shared default }--[ network-instance default protocols bgp group SPINES"),
			wantPromptPath: []string{"network-instance", "default", "protocols", "bgp", "group", "SPINES"},
			wantActivePath: []string{"network-instance", "default", "protocols", "bgp", "group", "SPINES"},
			wantRawPrompt:  "--{ candidate shared default }--[ network-instance default protocols bgp group SPINES ]--",
		},
		{
			name: "space-boundary wrap where trimmed line is shorter than paneWidth",
			lines: []string{
				"--{ candidate shared default }--[ network-instance default protocols bgp",
				"group SPINES ]--",
				"A:root@leaf1# ",
			},
			cursorRow:      2,
			paneWidth:      len("--{ candidate shared default }--[ network-instance default protocols bgp") + 1,
			wantPromptPath: []string{"network-instance", "default", "protocols", "bgp", "group", "SPINES"},
			wantActivePath: []string{"network-instance", "default", "protocols", "bgp", "group", "SPINES"},
		},
		{
			name: "space-boundary wrap with untrimmed trailing space at paneWidth",
			lines: []string{
				"--{ candidate shared default }--[ network-instance default protocols bgp ",
				"group SPINES ]--                                                         ",
				"A:root@leaf1# ",
			},
			cursorRow:      2,
			paneWidth:      len("--{ candidate shared default }--[ network-instance default protocols bgp "),
			wantPromptPath: []string{"network-instance", "default", "protocols", "bgp", "group", "SPINES"},
			wantActivePath: []string{"network-instance", "default", "protocols", "bgp", "group", "SPINES"},
			wantRawPrompt:  "--{ candidate shared default }--[ network-instance default protocols bgp group SPINES ]--",
		},
		{
			name: "space-boundary wrap when token ended at paneWidth and space wrapped to col 0 of next row",
			lines: []string{
				"--{ candidate shared default }--[ network-instance default protocols bgp",
				" group SPINES ]--",
				"A:root@leaf1# ",
			},
			cursorRow:      2,
			paneWidth:      len("--{ candidate shared default }--[ network-instance default protocols bgp"),
			wantPromptPath: []string{"network-instance", "default", "protocols", "bgp", "group", "SPINES"},
			wantActivePath: []string{"network-instance", "default", "protocols", "bgp", "group", "SPINES"},
			wantRawPrompt:  "--{ candidate shared default }--[ network-instance default protocols bgp group SPINES ]--",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var got model.CLIContext
			if tc.paneWidth > 0 {
				got = ParsePromptAndLineWithWidth(tc.lines, tc.cursorRow, tc.paneWidth)
			} else {
				got = ParsePromptAndLine(tc.lines, tc.cursorRow)
			}
			if got.Mode != model.CLIModeCLI {
				t.Fatalf("Mode = %q, want %q", got.Mode, model.CLIModeCLI)
			}
			if !reflect.DeepEqual(got.PromptPath, tc.wantPromptPath) {
				t.Errorf("PromptPath = %#v, want %#v (RawPromptLine=%q)", got.PromptPath, tc.wantPromptPath, got.RawPromptLine)
			}
			if !reflect.DeepEqual(got.ActivePath, tc.wantActivePath) {
				t.Errorf("ActivePath = %#v, want %#v", got.ActivePath, tc.wantActivePath)
			}
			if tc.wantRawPrompt != "" && got.RawPromptLine != tc.wantRawPrompt {
				t.Errorf("RawPromptLine = %q, want %q", got.RawPromptLine, tc.wantRawPrompt)
			}
		})
	}
}

func TestResolveClickedLine_SoftWrappedMidTokenHeader(t *testing.T) {
	schema := newMockSchema()

	t.Run("click header and info block under mid-IPv4 wrapped header", func(t *testing.T) {
		lines := []string{
			"--{ candidate shared default }--[ network-instance vrf-cust protocols bgp neighbor 192",
			".168.100.2 ]--",
			"A:root@leaf1# info",
			"    peer-group SPINES",
		}

		// Click row 0 of wrapped header.
		gotHdr0 := ResolveClickedLine(lines, 0, strings.Index(lines[0], "neighbor")+2, model.CLIContext{}, schema)
		if gotHdr0.Source != model.ClickSourcePrompt {
			t.Fatalf("row 0 Source = %q, want prompt", gotHdr0.Source)
		}
		if gotHdr0.SchemaPath != "/network-instance/protocols/bgp/neighbor" {
			t.Errorf("row 0 SchemaPath = %q, want /network-instance/protocols/bgp/neighbor", gotHdr0.SchemaPath)
		}
		if gotHdr0.ReconstructedPath != "/network-instance vrf-cust protocols bgp neighbor 192.168.100.2" {
			t.Errorf("row 0 ReconstructedPath = %q", gotHdr0.ReconstructedPath)
		}
		if gotHdr0.KeyValues["neighbor"] != "192.168.100.2" {
			t.Errorf("row 0 KeyValues = %#v", gotHdr0.KeyValues)
		}

		// Click row 1 of wrapped header (".168.100.2 ]--").
		gotHdr1 := ResolveClickedLine(lines, 1, 3, model.CLIContext{}, schema)
		if gotHdr1.SchemaPath != "/network-instance/protocols/bgp/neighbor" {
			t.Errorf("row 1 SchemaPath = %q, want /network-instance/protocols/bgp/neighbor", gotHdr1.SchemaPath)
		}
		if gotHdr1.ReconstructedPath != "/network-instance vrf-cust protocols bgp neighbor 192.168.100.2" {
			t.Errorf("row 1 ReconstructedPath = %q", gotHdr1.ReconstructedPath)
		}

		// Click leaf in info block below wrapped header.
		col := strings.Index(lines[3], "SPINES") + 2
		gotLeaf := ResolveClickedLine(lines, 3, col, model.CLIContext{}, schema)
		if gotLeaf.Source != model.ClickSourceInfoBlock {
			t.Fatalf("leaf Source = %q, want info-block", gotLeaf.Source)
		}
		if gotLeaf.SchemaPath != "/network-instance/protocols/bgp/neighbor/peer-group" {
			t.Errorf("leaf SchemaPath = %q, want /network-instance/protocols/bgp/neighbor/peer-group", gotLeaf.SchemaPath)
		}
		if gotLeaf.ReconstructedPath != "/network-instance vrf-cust protocols bgp neighbor 192.168.100.2 peer-group" {
			t.Errorf("leaf ReconstructedPath = %q", gotLeaf.ReconstructedPath)
		}
		if gotLeaf.KeyValues["network-instance"] != "vrf-cust" || gotLeaf.KeyValues["neighbor"] != "192.168.100.2" {
			t.Errorf("leaf KeyValues = %#v", gotLeaf.KeyValues)
		}
		if gotLeaf.ReferencedValue != "SPINES" {
			t.Errorf("leaf ReferencedValue = %q, want SPINES", gotLeaf.ReferencedValue)
		}
	})

	t.Run("click with paneWidth resolves mid-word wrapped header", func(t *testing.T) {
		line0 := "--{ candidate shared default }--[ network-instance default protocols bgp group SPI"
		lines := []string{
			line0,
			"NES ]--",
			"A:root@leaf1# info",
			"    import-policy [ IMPORT-SPINE ]",
		}
		col := strings.Index(lines[3], "IMPORT-SPINE") + 2
		got := ResolveClickedLineWithWidth(lines, 3, col, len(line0), model.CLIContext{}, schema)
		if got.SchemaPath != "/network-instance/protocols/bgp/group/import-policy" {
			t.Errorf("SchemaPath = %q, want /network-instance/protocols/bgp/group/import-policy", got.SchemaPath)
		}
		if got.ReconstructedPath != "/network-instance default protocols bgp group SPINES import-policy" {
			t.Errorf("ReconstructedPath = %q", got.ReconstructedPath)
		}
		if got.KeyValues["group"] != "SPINES" {
			t.Errorf("KeyValues = %#v", got.KeyValues)
		}
	})
}

func TestExtractWordAtAndStripANSI(t *testing.T) {
	colored := "\x1b[36m  import-policy\x1b[0m [ \x1b[1;33mIMPORT-SPINE\x1b[0m ]"
	stripped := StripANSI(colored)
	if stripped != "  import-policy [ IMPORT-SPINE ]" {
		t.Fatalf("StripANSI = %q", stripped)
	}
	if got := ExtractWordAt(colored, strings.Index(stripped, "IMPORT-SPINE")+4); got != "IMPORT-SPINE" {
		t.Errorf("ExtractWordAt = %q, want IMPORT-SPINE", got)
	}
	if got := ExtractWordAt("address 10.0.1.1/31 {", 12); got != "10.0.1.1/31" {
		t.Errorf("ExtractWordAt CIDR = %q, want 10.0.1.1/31", got)
	}
	if got := ExtractWordAt("address 2001:db8::1/127 {", 12); got != "2001:db8::1/127" {
		t.Errorf("ExtractWordAt IPv6 = %q, want 2001:db8::1/127", got)
	}
}

func TestResolveClickedLine_QuestionMarkHelpOutput(t *testing.T) {
	schema := newMockSchema()
	lines := []string{
		"--{ + candidate shared default }--[ network-instance default protocols bgp ]--",
		"A:root@leaf1#Local commands:",
		"  autonomous-system* The global AS number of the BGP instance",
		"  group             Peer group templates",
		"  import-policy*",
		"                    Apply an import policy to received BGP routes",
		"  back              Return to previous context",
		"Global commands:",
		"  commit            Commit candidate changes",
		"*** Not all commands are listed, press '?' again to see all options ***",
		"--{ + candidate shared default }--[ network-instance default protocols bgp ]--",
		"A:root@leaf1# ",
	}
	ctx := ParsePromptAndLine(lines, 11)

	// 1. Clicking description prose on the right side of "  group   Peer group templates" resolves cleanly to /network-instance/protocols/bgp/group!
	got := ResolveClickedLine(lines, 3, 28, ctx, schema)
	if got.SchemaPath != "/network-instance/protocols/bgp/group" {
		t.Fatalf("clicking description of 'group' -> SchemaPath=%q, want /network-instance/protocols/bgp/group (target=%+v)", got.SchemaPath, got)
	}
	if got.ReferencedValue != "" {
		t.Fatalf("expected empty ReferencedValue on '?' help option, got %q", got.ReferencedValue)
	}

	// 2. Clicking a wrapped continuation line resolves to the owning option ("import-policy*" -> "import-policy")!
	got = ResolveClickedLine(lines, 5, 30, ctx, schema)
	if got.SchemaPath != "/network-instance/protocols/bgp/import-policy" {
		t.Fatalf("clicking wrapped description of 'import-policy*' -> SchemaPath=%q, want /network-instance/protocols/bgp/import-policy", got.SchemaPath)
	}

	// 3. Clicking non-YANG CLI verb ("back"), Global command ("commit"), header ("Local commands:"), or footer ("*** ... ***") returns empty!
	for _, row := range []int{1, 6, 7, 8, 9} {
		g := ResolveClickedLine(lines, row, 4, ctx, schema)
		if g.SchemaPath != "" || g.ReconstructedPath != "" {
			t.Errorf("row %d (%q) should be ignored, got SchemaPath=%q Reconstructed=%q", row, lines[row], g.SchemaPath, g.ReconstructedPath)
		}
	}
}

func TestNormalizeKeyedListConsumesKeyMatchingChildName(t *testing.T) {
	sc := newMockSchema()
	sc.nodes["/interface/ethernet"] = &model.SchemaNode{
		Path: "/interface/ethernet", Name: "ethernet", Kind: model.NodeKindContainer, Config: true,
	}

	// Typing "interface ethernet" on the way to "interface ethernet-1/1" MUST keep SchemaPath="/interface"
	// with KeyValues["interface"]="ethernet" instead of falsely jumping into child container "/interface/ethernet".
	norm := NormalizeSegmentsToSchema([]string{"interface", "ethernet"}, sc)
	if norm.SchemaPath != "/interface" || norm.KeyValues["interface"] != "ethernet" {
		t.Fatalf("NormalizeSegmentsToSchema([interface, ethernet]) = %+v, want SchemaPath=/interface KeyValues[interface]=ethernet", norm)
	}

	// Once the interface key is supplied ("interface ethernet-1/1 ethernet"), "ethernet" resolves to the child container!
	normChild := NormalizeSegmentsToSchema([]string{"interface", "ethernet-1/1", "ethernet"}, sc)
	if normChild.SchemaPath != "/interface/ethernet" || normChild.KeyValues["interface"] != "ethernet-1/1" {
		t.Fatalf("NormalizeSegmentsToSchema([interface, ethernet-1/1, ethernet]) = %+v, want SchemaPath=/interface/ethernet KeyValues[interface]=ethernet-1/1", normChild)
	}

	// Same universal rule for any other keyed YANG list whose key collides with a child node name:
	// e.g. "routing-policy policy statement" or "network-instance interface".
	polNorm := NormalizeSegmentsToSchema([]string{"routing-policy", "policy", "statement"}, sc)
	if polNorm.SchemaPath != "/routing-policy/policy" || polNorm.KeyValues["policy"] != "statement" {
		t.Fatalf("NormalizeSegmentsToSchema([routing-policy, policy, statement]) = %+v, want SchemaPath=/routing-policy/policy KeyValues[policy]=statement", polNorm)
	}
	niNorm := NormalizeSegmentsToSchema([]string{"network-instance", "interface"}, sc)
	if niNorm.SchemaPath != "/network-instance" || niNorm.KeyValues["network-instance"] != "interface" {
		t.Fatalf("NormalizeSegmentsToSchema([network-instance, interface]) = %+v, want SchemaPath=/network-instance KeyValues[network-instance]=interface", niNorm)
	}
}
