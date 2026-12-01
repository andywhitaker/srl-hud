package datastore

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/openconfig/gnmi/proto/gnmi"

	"srl-hud/internal/model"
)

// TestSRLinuxWireContract validates GNMIProvider against authentic sanitized SR Linux 26.7.2
// gNMI wire payloads (URN-prefixed Capabilities, omitted parent list keys in keyed Get bodies,
// parent-container-scoped list responses, empty responses for unconfigured CONFIG paths, and
// state-only unconfigured hardware ports in GetRequest_ALL).
func TestSRLinuxWireContract(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "srl-wire.sock")
	mock, cleanup := startMockGNMIUnixServer(t, sock, false, "admin", "testpass")
	defer cleanup()

	mock.capHandler = func(ctx context.Context, req *gnmi.CapabilityRequest) (*gnmi.CapabilityResponse, error) {
		return &gnmi.CapabilityResponse{
			SupportedModels: []*gnmi.ModelData{
				{Name: "urn:ietf:params:xml:ns:yang:ietf-yang-library:ietf-yang-library", Organization: "IETF", Version: "2019-01-04"},
				{Name: "urn:nokia.com:srlinux:acl:acl:srl_nokia-acl", Organization: "Nokia", Version: "2026-07-31"},
				{Name: "urn:nokia.com:srlinux:interfaces:interfaces:srl_nokia-interfaces", Organization: "Nokia", Version: "2026-07-31"},
				{Name: "urn:nokia.com:srlinux:net-inst:network-instance:srl_nokia-network-instance", Organization: "Nokia", Version: "2026-07-31"},
				{Name: "urn:nokia.com:srlinux:bgp:bgp:srl_nokia-bgp", Organization: "Nokia", Version: "2026-07-31"},
				{Name: "urn:nokia.com:srlinux:routing-policy:routing-policy:srl_nokia-routing-policy", Organization: "Nokia", Version: "2026-07-31"},
				{Name: "openconfig-interfaces", Organization: "OpenConfig", Version: "3.0.0"},
			},
		}, nil
	}

	mock.handler = func(ctx context.Context, req *gnmi.GetRequest) (*gnmi.GetResponse, error) {
		if len(req.GetPath()) == 0 || len(req.GetPath()[0].GetElem()) == 0 {
			// Real SR Linux root CONFIG response includes _annotate and module-prefixed keys.
			return jsonResp(&gnmi.Path{}, `{
				"_annotate": "Example root annotation",
				"srl_nokia-acl:acl": {"acl-filter": []},
				"srl_nokia-interfaces:interface": [{"name": "ethernet-1/1", "admin-state": "enable"}],
				"srl_nokia-network-instance:network-instance": [{"name": "default"}],
				"srl_nokia-routing-policy:routing-policy": {"policy": [{"name": "IMPORT-SPINE"}]},
				"srl_nokia-system:system": {"name": {"host-name": "leaf1"}}
			}`), nil
		}

		elems := req.GetPath()[0].GetElem()
		first := elems[0]

		switch first.GetName() {
		case "system":
			if len(elems) >= 2 && elems[1].GetName() == "features" {
				return jsonResp(
					&gnmi.Path{Elem: []*gnmi.PathElem{{Name: "srl_nokia-system:system"}, {Name: "features"}}},
					`["bfd", "bgp-add-paths", "evpn", "trident3"]`,
				), nil
			}
			return &gnmi.GetResponse{}, nil

		case "interface":
			keyName := first.GetKey()["name"]
			if keyName == "ethernet-1/13" {
				if req.GetType() == gnmi.GetRequest_CONFIG {
					// Real SR Linux returns empty GetResponse (no error) for unconfigured hardware port.
					return &gnmi.GetResponse{}, nil
				}
				return jsonResp(
					&gnmi.Path{Elem: []*gnmi.PathElem{{Name: "srl_nokia-interfaces:interface", Key: map[string]string{"name": "ethernet-1/13"}}}},
					`{"admin-state":"disable","oper-state":"down","oper-down-reason":"port-admin-disabled"}`,
				), nil
			}
			if keyName == "ethernet-1/1" {
				// Real SR Linux keyed Get omits top-level "name".
				return jsonResp(
					&gnmi.Path{Elem: []*gnmi.PathElem{{Name: "srl_nokia-interfaces:interface", Key: map[string]string{"name": "ethernet-1/1"}}}},
					`{
						"description": "P2P link to spine1",
						"admin-state": "enable",
						"subinterface": [{"index": 0, "admin-state": "enable", "ipv4": {"admin-state": "enable", "address": [{"ip-prefix": "10.0.1.1/31"}]}}]
					}`,
				), nil
			}
			// List /interface
			if req.GetType() == gnmi.GetRequest_CONFIG {
				return jsonResp(
					&gnmi.Path{Elem: []*gnmi.PathElem{{Name: "srl_nokia-interfaces:interface"}}},
					`{"interface":[{"name":"ethernet-1/1","admin-state":"enable","description":"P2P link to spine1","subinterface":[{"index":0,"admin-state":"enable"}]}]}`,
				), nil
			}
			return jsonResp(
				&gnmi.Path{Elem: []*gnmi.PathElem{{Name: "srl_nokia-interfaces:interface"}}},
				`{"interface":[
					{"name":"ethernet-1/1","admin-state":"enable","oper-state":"up","description":"P2P link to spine1","subinterface":[{"index":0,"admin-state":"enable","oper-state":"up","ipv4":{"address":[{"ip-prefix":"10.0.1.1/31"}]}}]},
					{"name":"ethernet-1/13","admin-state":"disable","oper-state":"down"}
				]}`,
			), nil

		case "network-instance":
			niKey := first.GetKey()["name"]
			// /network-instance[name=*]/interface binding query
			if len(elems) == 2 && elems[1].GetName() == "interface" {
				return jsonResp(
					&gnmi.Path{Elem: []*gnmi.PathElem{{Name: "srl_nokia-network-instance:network-instance", Key: map[string]string{"name": "default"}}}},
					`{"interface":[{"name":"ethernet-1/1.0"}]}`,
				), nil
			}
			// /network-instance[name=default]/protocols/bgp/group — SR Linux returns parent path + {"group":[...]}.
			if len(elems) == 4 && elems[1].GetName() == "protocols" && elems[2].GetName() == "bgp" && elems[3].GetName() == "group" {
				return jsonResp(
					&gnmi.Path{Elem: []*gnmi.PathElem{
						{Name: "srl_nokia-network-instance:network-instance", Key: map[string]string{"name": "default"}},
						{Name: "protocols"},
						{Name: "srl_nokia-bgp:bgp"},
					}},
					`{"group":[
						{"group-name":"SPINES","description":"Underlay spine eBGP peers","peer-as":65000,"import-policy":["IMPORT-SPINE"]},
						{"group-name":"QUARANTINE","description":"Quarantined peers","peer-as":65099}
					]}`,
				), nil
			}
			// /network-instance[name=default] — real SR Linux omits top-level "name" and embeds child list "interface" with "name".
			if len(elems) == 1 && niKey == "default" {
				return jsonResp(
					&gnmi.Path{Elem: []*gnmi.PathElem{{Name: "srl_nokia-network-instance:network-instance", Key: map[string]string{"name": "default"}}}},
					`{
						"type": "srl_nokia-network-instance:default",
						"description": "Default underlay routing instance",
						"interface": [{"name": "ethernet-1/1.0"}, {"name": "system0.0"}],
						"protocols": {"srl_nokia-bgp:bgp": {"autonomous-system": 65001, "router-id": "10.255.0.1"}}
					}`,
				), nil
			}
			return &gnmi.GetResponse{}, nil

		case "routing-policy":
			// /routing-policy/policy — SR Linux returns parent path [routing-policy] + {"policy":[...]}.
			return jsonResp(
				&gnmi.Path{Elem: []*gnmi.PathElem{{Name: "srl_nokia-routing-policy:routing-policy"}}},
				`{"policy":[
					{"name":"IMPORT-SPINE","default-action":{"policy-result":"reject"},"statement":[{"name":"10","match":{"prefix":{"prefix-set":"LOOPBACKS-V4"}},"action":{"policy-result":"accept"}}]},
					{"name":"DENY-ALL","default-action":{"policy-result":"reject"}}
				]}`,
			), nil
		}
		return &gnmi.GetResponse{}, nil
	}

	p, err := Discover(Config{SocketPath: sock, Username: "admin", Password: "testpass"})
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}
	defer p.Close()
	ctx := context.Background()

	// 1. Capabilities: URN-prefixed Nokia models + bare OpenConfig models + /system/features.
	caps, err := p.GetDeviceCapabilities(ctx)
	if err != nil {
		t.Fatalf("GetDeviceCapabilities: %v", err)
	}
	for _, mod := range []string{"srl_nokia-interfaces", "srl_nokia-network-instance", "srl_nokia-bgp", "openconfig-interfaces"} {
		if !caps.ActiveModules[mod] {
			t.Errorf("expected ActiveModules[%q]=true, got %+v", mod, caps.ActiveModules)
		}
	}
	if !caps.EnabledFeatures["evpn"] || !caps.EnabledFeatures["trident3"] || caps.EnabledFeatures["submgmt-fpcx"] {
		t.Errorf("unexpected EnabledFeatures: %+v", caps.EnabledFeatures)
	}

	// 2. Interfaces & running vs candidate scoping.
	runIfs, err := p.QueryLeafRefTargetsScoped(ctx, "/interface/name", map[string]string{model.ScopeKeyDatastore: model.DatastoreRunning})
	if err != nil {
		t.Fatalf("running /interface/name: %v", err)
	}
	if len(runIfs) != 1 || runIfs[0].Value != "ethernet-1/1" {
		t.Fatalf("running /interface/name must exclude unconfigured port ethernet-1/13, got %+v", runIfs)
	}
	candIfs, err := p.QueryLeafRefTargetsScoped(ctx, "/interface/name", map[string]string{model.ScopeKeyDatastore: model.DatastoreCandidate})
	if err != nil {
		t.Fatalf("candidate /interface/name: %v", err)
	}
	if len(candIfs) != 2 {
		t.Fatalf("candidate /interface/name should include both configured and unconfigured ports, got %+v", candIfs)
	}

	// 3. Composite subinterface name (/interface/subinterface/name -> "ethernet-1/1.0")
	//    and scoped subinterface index (/interface/subinterface/index under interface=ethernet-1/1 -> "0").
	subNames, err := p.QueryLeafRefTargetsScoped(ctx, "/interface/subinterface/name", map[string]string{model.ScopeKeyDatastore: model.DatastoreRunning})
	if err != nil {
		t.Fatalf("running /interface/subinterface/name: %v", err)
	}
	if len(subNames) != 1 || subNames[0].Value != "ethernet-1/1.0" {
		t.Fatalf("expected composite subinterface 'ethernet-1/1.0', got %+v", subNames)
	}
	subIdxs, err := p.QueryLeafRefTargetsScoped(ctx, "/interface/subinterface/index", map[string]string{
		"interface":             "ethernet-1/1",
		model.ScopeKeyDatastore: model.DatastoreRunning,
	})
	if err != nil {
		t.Fatalf("running /interface/subinterface/index: %v", err)
	}
	if len(subIdxs) != 1 || subIdxs[0].Value != "0" {
		t.Fatalf("expected scoped subinterface index '0', got %+v", subIdxs)
	}

	// 4. Scoped BGP peer-group leafref under parent-path wire response.
	groups, err := p.QueryLeafRefTargetsScoped(ctx, "/network-instance/protocols/bgp/group/group-name", map[string]string{
		"network-instance":      "default",
		model.ScopeKeyDatastore: model.DatastoreRunning,
	})
	if err != nil {
		t.Fatalf("BGP group leafref: %v", err)
	}
	if len(groups) != 2 {
		t.Fatalf("expected 2 BGP groups, got %+v", groups)
	}

	// 5. Routing policies under parent-path wire response.
	pols, err := p.ListRoutingPolicies(ctx)
	if err != nil {
		t.Fatalf("ListRoutingPolicies: %v", err)
	}
	if len(pols) != 2 || pols[0].Name != "DENY-ALL" || pols[1].Name != "IMPORT-SPINE" {
		t.Fatalf("unexpected routing policies: %+v", pols)
	}

	// 6. Configured children across /, /interface[name=ethernet-1/1], /network-instance[name=default], and unconfigured port.
	rootCfg, err := p.GetConfiguredChildren(ctx, "/")
	if err != nil {
		t.Fatalf("GetConfiguredChildren(/): %v", err)
	}
	for _, k := range []string{"acl", "interface", "network-instance", "routing-policy", "system"} {
		if !rootCfg[k] {
			t.Errorf("expected root child %q configured, got %+v", k, rootCfg)
		}
	}
	if rootCfg["_annotate"] || rootCfg["bfd"] {
		t.Errorf("unexpected root configured keys: %+v", rootCfg)
	}

	niCfg, err := p.GetConfiguredChildren(ctx, "/network-instance[name=default]")
	if err != nil {
		t.Fatalf("GetConfiguredChildren(/network-instance[name=default]): %v", err)
	}
	for _, k := range []string{"name", "type", "description", "interface", "protocols"} {
		if !niCfg[k] {
			t.Errorf("expected /network-instance[name=default] child %q configured, got %+v", k, niCfg)
		}
	}
	if niCfg["static-routes"] {
		t.Errorf("unexpected static-routes in /network-instance[name=default]: %+v", niCfg)
	}

	uncfgPort, err := p.GetConfiguredChildren(ctx, "/interface[name=ethernet-1/13]")
	if err != nil {
		t.Fatalf("GetConfiguredChildren(unconfigured port): %v", err)
	}
	if len(uncfgPort) != 0 {
		t.Fatalf("expected empty map for unconfigured port, got %+v", uncfgPort)
	}

	// 7. GetObjectPreview on /network-instance[name=default] must preview the NI itself, not child interface[0].
	preview, err := p.GetObjectPreview(ctx, "/network-instance[name=default]")
	if err != nil {
		t.Fatalf("GetObjectPreview(/network-instance[name=default]): %v", err)
	}
	joinedPreview := strings.Join(preview, "\n")
	if !strings.Contains(joinedPreview, "Default underlay routing instance") || !strings.Contains(joinedPreview, "protocols") {
		t.Fatalf("expected network-instance preview to include description and protocols, got:\n%s", joinedPreview)
	}
}

func jsonResp(p *gnmi.Path, body string) *gnmi.GetResponse {
	return &gnmi.GetResponse{
		Notification: []*gnmi.Notification{
			{
				Update: []*gnmi.Update{
					{
						Path: p,
						Val: &gnmi.TypedValue{
							Value: &gnmi.TypedValue_JsonIetfVal{
								JsonIetfVal: []byte(body),
							},
						},
					},
				},
			},
		},
	}
}
