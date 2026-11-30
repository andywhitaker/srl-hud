package model

import "testing"

func TestNormalizePath(t *testing.T) {
	tests := []struct {
		in   string
		want string
	}{
		{"", "/"},
		{"/", "/"},
		{"  /  ", "/"},
		{"interface/subinterface/name", "/interface/subinterface/name"},
		{"/network-instance//interface///name/", "/network-instance/interface/name"},
		{"/srl_nokia-interfaces:interface/srl_nokia-interfaces:subinterface/name", "/interface/subinterface/name"},
		{"/srl_nokia-network-instance:network-instance/protocols/srl_nokia-bgp:bgp", "/network-instance/protocols/bgp"},
	}

	for _, tc := range tests {
		if got := NormalizePath(tc.in); got != tc.want {
			t.Errorf("NormalizePath(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestSchemaNodeHelpers(t *testing.T) {
	listNode := &SchemaNode{Kind: NodeKindList, Config: true}
	if !listNode.IsList() || listNode.IsContainer() || listNode.IsLeaf() || listNode.IsState() {
		t.Fatalf("unexpected helper results for list node: %+v", listNode)
	}

	leafRef := &SchemaNode{
		Kind:          NodeKindLeafList,
		Config:        true,
		LeafRefTarget: "/routing-policy/policy/name",
	}
	if !leafRef.IsLeaf() || !leafRef.IsLeafRef() || leafRef.IsState() {
		t.Fatalf("unexpected helper results for leafref node: %+v", leafRef)
	}

	stateLeaf := &SchemaNode{Kind: NodeKindLeaf, Config: false}
	if !stateLeaf.IsState() || !stateLeaf.IsLeaf() {
		t.Fatalf("unexpected helper results for state leaf: %+v", stateLeaf)
	}

	var nilNode *SchemaNode
	if nilNode.IsList() || nilNode.IsContainer() || nilNode.IsLeaf() || nilNode.IsLeafRef() || nilNode.IsState() {
		t.Fatal("nil SchemaNode helpers should all return false")
	}
}
