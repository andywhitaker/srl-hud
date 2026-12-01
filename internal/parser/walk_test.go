package parser

import (
	"testing"

	"srl-hud/internal/model"
)

type walkTestSchema struct {
	nodes map[string]*model.SchemaNode
}

func (s *walkTestSchema) Lookup(path string) (*model.SchemaNode, bool) {
	n, ok := s.nodes[model.NormalizePath(path)]
	return n, ok
}

func (s *walkTestSchema) Children(path string) []*model.SchemaNode {
	norm := model.NormalizePath(path)
	var out []*model.SchemaNode
	for _, n := range s.nodes {
		if norm == "/" {
			if n.Path == "/"+n.Name {
				out = append(out, n)
			}
		} else if n.Path == norm+"/"+n.Name {
			out = append(out, n)
		}
	}
	return out
}

func (s *walkTestSchema) ResolveLeafRef(*model.SchemaNode) (*model.SchemaNode, bool) {
	return nil, false
}
func (s *walkTestSchema) Search(string, int) []*model.SchemaNode { return nil }
func (s *walkTestSchema) Stats() model.SchemaStats               { return model.SchemaStats{} }

func newWalkTestSchema() *walkTestSchema {
	return &walkTestSchema{
		nodes: map[string]*model.SchemaNode{
			"/interface":                           {Path: "/interface", Name: "interface", Kind: model.NodeKindList, Keys: []string{"name"}, Config: true},
			"/interface/name":                      {Path: "/interface/name", Name: "name", Kind: model.NodeKindLeaf, Config: true},
			"/interface/ethernet":                  {Path: "/interface/ethernet", Name: "ethernet", Kind: model.NodeKindContainer, Config: true},
			"/interface/subinterface":              {Path: "/interface/subinterface", Name: "subinterface", Kind: model.NodeKindList, Keys: []string{"index"}, Config: true},
			"/interface/subinterface/index":        {Path: "/interface/subinterface/index", Name: "index", Kind: model.NodeKindLeaf, Config: true},
			"/interface/admin-state":               {Path: "/interface/admin-state", Name: "admin-state", Kind: model.NodeKindLeaf, Enums: []string{"enable", "disable"}, Config: true},
			"/network-instance":                    {Path: "/network-instance", Name: "network-instance", Kind: model.NodeKindList, Keys: []string{"name"}, Config: true},
			"/network-instance/name":               {Path: "/network-instance/name", Name: "name", Kind: model.NodeKindLeaf, Config: true},
			"/network-instance/protocols":          {Path: "/network-instance/protocols", Name: "protocols", Kind: model.NodeKindContainer, Config: true},
			"/network-instance/protocols/bgp":      {Path: "/network-instance/protocols/bgp", Name: "bgp", Kind: model.NodeKindContainer, Config: true},
			"/network-instance/protocols/bgp-evpn": {Path: "/network-instance/protocols/bgp-evpn", Name: "bgp-evpn", Kind: model.NodeKindContainer, Config: true},
		},
	}
}

func TestWalkCLIContextStateMachine(t *testing.T) {
	schema := newWalkTestSchema()

	// 1. Typing "interface ethernet" (mid-word key that matches child container "ethernet") MUST stay ExpectListKey!
	w1 := WalkCLIContext(model.CLIContext{
		ActivePath:    []string{"interface", "ethernet"},
		Tokens:        []string{"interface", "ethernet"},
		CurrentToken:  "ethernet",
		TrailingSpace: false,
	}, schema)
	if w1.Norm.SchemaPath != "/interface" || w1.Expectation != ExpectListKey || w1.PartialToken != "ethernet" {
		t.Fatalf("typing 'interface ethernet': got path=%q expect=%v partial=%q", w1.Norm.SchemaPath, w1.Expectation, w1.PartialToken)
	}

	// 2. Typing "sub" under "/interface ethernet-1/1" stays anchored on /interface with PartialToken="sub".
	w2 := WalkCLIContext(model.CLIContext{
		PromptPath:    []string{"interface", "ethernet-1/1"},
		ActivePath:    []string{"interface", "ethernet-1/1", "sub"},
		Tokens:        []string{"sub"},
		CurrentToken:  "sub",
		TrailingSpace: false,
	}, schema)
	if w2.Norm.SchemaPath != "/interface" || w2.Expectation != ExpectChildKeyword || w2.PartialToken != "sub" || w2.Norm.KeyValues["interface"] != "ethernet-1/1" {
		t.Fatalf("typing 'sub': got %+v", w2)
	}

	// 3. Typing ambiguous sibling prefix "bgp" under "/network-instance default protocols" stays anchored on protocols!
	w3 := WalkCLIContext(model.CLIContext{
		PromptPath:    []string{"network-instance", "default", "protocols"},
		ActivePath:    []string{"network-instance", "default", "protocols", "bgp"},
		Tokens:        []string{"bgp"},
		CurrentToken:  "bgp",
		TrailingSpace: false,
	}, schema)
	if w3.Norm.SchemaPath != "/network-instance/protocols" || w3.Expectation != ExpectChildKeyword || w3.PartialToken != "bgp" {
		t.Fatalf("typing ambiguous 'bgp': got path=%q expect=%v partial=%q", w3.Norm.SchemaPath, w3.Expectation, w3.PartialToken)
	}

	// 4. Typing "bgp " (with trailing space) enters /network-instance/protocols/bgp.
	w4 := WalkCLIContext(model.CLIContext{
		PromptPath:    []string{"network-instance", "default", "protocols"},
		ActivePath:    []string{"network-instance", "default", "protocols", "bgp"},
		Tokens:        []string{"bgp"},
		CurrentToken:  "",
		TrailingSpace: true,
	}, schema)
	if w4.Norm.SchemaPath != "/network-instance/protocols/bgp" || w4.Expectation != ExpectChildKeyword || w4.PartialToken != "" {
		t.Fatalf("typing 'bgp ': got path=%q expect=%v partial=%q", w4.Norm.SchemaPath, w4.Expectation, w4.PartialToken)
	}

	// 5. Typing "admin-state en" under "/interface ethernet-1/1" enters ExpectLeafValue with PartialToken="en".
	w5 := WalkCLIContext(model.CLIContext{
		PromptPath:    []string{"interface", "ethernet-1/1"},
		ActivePath:    []string{"interface", "ethernet-1/1", "admin-state", "en"},
		Tokens:        []string{"admin-state", "en"},
		CurrentToken:  "en",
		TrailingSpace: false,
	}, schema)
	if w5.Norm.SchemaPath != "/interface/admin-state" || w5.Expectation != ExpectLeafValue || w5.PartialToken != "en" {
		t.Fatalf("typing 'admin-state en': got path=%q expect=%v partial=%q", w5.Norm.SchemaPath, w5.Expectation, w5.PartialToken)
	}
}
