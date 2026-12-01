package datastore

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/openconfig/gnmi/proto/gnmi"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"srl-hud/internal/model"
)

// mockGNMIServer implements a realistic in-process SR Linux 26.7.2 gNMI server
// over a temporary Unix domain socket (plaintext or TLS) with metadata auth checks.
type mockGNMIServer struct {
	gnmi.UnimplementedGNMIServer

	expectedUser string
	expectedPass string

	getCalls   atomic.Int32
	mu         sync.Mutex
	handler    func(ctx context.Context, req *gnmi.GetRequest) (*gnmi.GetResponse, error)
	capHandler func(ctx context.Context, req *gnmi.CapabilityRequest) (*gnmi.CapabilityResponse, error)
}

func (s *mockGNMIServer) Capabilities(ctx context.Context, req *gnmi.CapabilityRequest) (*gnmi.CapabilityResponse, error) {
	if s.expectedUser != "" || s.expectedPass != "" {
		md, ok := metadata.FromIncomingContext(ctx)
		if !ok {
			return nil, status.Error(codes.Unauthenticated, "Missing username")
		}
		users := md.Get("username")
		passes := md.Get("password")
		if len(users) == 0 || users[0] == "" {
			return nil, status.Error(codes.Unauthenticated, "Missing username")
		}
		if users[0] != s.expectedUser || len(passes) == 0 || passes[0] != s.expectedPass {
			return nil, status.Error(codes.Unauthenticated, "Invalid credentials")
		}
	}
	s.mu.Lock()
	h := s.capHandler
	s.mu.Unlock()
	if h != nil {
		return h(ctx, req)
	}
	return &gnmi.CapabilityResponse{}, nil
}

func (s *mockGNMIServer) Get(ctx context.Context, req *gnmi.GetRequest) (*gnmi.GetResponse, error) {
	s.getCalls.Add(1)

	if s.expectedUser != "" || s.expectedPass != "" {
		md, ok := metadata.FromIncomingContext(ctx)
		if !ok {
			return nil, status.Error(codes.Unauthenticated, "Missing username")
		}
		users := md.Get("username")
		passes := md.Get("password")
		if len(users) == 0 || users[0] == "" {
			return nil, status.Error(codes.Unauthenticated, "Missing username")
		}
		if users[0] != s.expectedUser || len(passes) == 0 || passes[0] != s.expectedPass {
			return nil, status.Error(codes.Unauthenticated, "Invalid credentials")
		}
	}

	s.mu.Lock()
	h := s.handler
	s.mu.Unlock()
	if h != nil {
		return h(ctx, req)
	}
	return defaultMockSRLinuxHandler(ctx, req)
}

func startMockGNMIUnixServer(t *testing.T, sockPath string, useTLS bool, user, pass string) (*mockGNMIServer, func()) {
	t.Helper()

	lis, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("listen unix %s: %v", sockPath, err)
	}

	var opts []grpc.ServerOption
	if useTLS {
		cert := generateSelfSignedCert(t)
		opts = append(opts, grpc.Creds(credentials.NewTLS(&tls.Config{
			Certificates: []tls.Certificate{cert},
			MinVersion:   tls.VersionTLS12,
		})))
	}

	srv := grpc.NewServer(opts...)
	mock := &mockGNMIServer{
		expectedUser: user,
		expectedPass: pass,
	}
	gnmi.RegisterGNMIServer(srv, mock)

	go func() {
		_ = srv.Serve(lis)
	}()

	cleanup := func() {
		srv.Stop()
		_ = lis.Close()
		_ = os.Remove(sockPath)
	}
	return mock, cleanup
}

func generateSelfSignedCert(t *testing.T) tls.Certificate {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "leaf1.lab"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageKeyEncipherment | x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:     []string{"leaf1.lab"},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatalf("create cert: %v", err)
	}
	return tls.Certificate{
		Certificate: [][]byte{der},
		PrivateKey:  priv,
	}
}

func jsonIETFVal(t *testing.T, v any) *gnmi.TypedValue {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal json: %v", err)
	}
	return &gnmi.TypedValue{Value: &gnmi.TypedValue_JsonIetfVal{JsonIetfVal: b}}
}

func mustJSON(v any) *gnmi.TypedValue {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return &gnmi.TypedValue{Value: &gnmi.TypedValue_JsonIetfVal{JsonIetfVal: b}}
}

func pathKeyString(p *gnmi.Path) string {
	var parts []string
	for _, e := range p.GetElem() {
		parts = append(parts, e.GetName())
	}
	return "/" + strings.Join(parts, "/")
}

func defaultMockSRLinuxHandler(_ context.Context, req *gnmi.GetRequest) (*gnmi.GetResponse, error) {
	if len(req.GetPath()) == 0 {
		return nil, status.Error(codes.InvalidArgument, "missing path")
	}
	p := req.GetPath()[0]
	norm := pathKeyString(p)

	switch norm {
	case "/system/information/version":
		return &gnmi.GetResponse{
			Notification: []*gnmi.Notification{{
				Update: []*gnmi.Update{{
					Path: p,
					Val:  mustJSON("v26.7.2-519-g94fbd638fa8"),
				}},
			}},
		}, nil

	case "/interface":
		payload := map[string]any{
			"srl_nokia-interfaces:interface": []any{
				map[string]any{
					"name":        "ethernet-1/10",
					"description": "High-index uplink",
					"admin-state": "enable",
					"oper-state":  "up",
					"mtu":         9232,
					"ethernet":    map[string]any{"port-speed": "100G"},
					"subinterface": []any{
						map[string]any{
							"index":       0,
							"name":        "ethernet-1/10.0",
							"type":        "routed",
							"admin-state": "enable",
							"oper-state":  "up",
							"ip-mtu":      1500,
						},
					},
				},
				map[string]any{
					"name":        "ethernet-1/2",
					"description": "Uplink to spine2",
					"admin-state": "enable",
					"oper-state":  "up",
					"mtu":         9232,
					"ethernet":    map[string]any{"port-speed": "25G"},
					"subinterface": []any{
						map[string]any{
							"index":       0,
							"name":        "ethernet-1/2.0",
							"type":        "routed",
							"description": "P2P link to spine2",
							"admin-state": "enable",
							"oper-state":  "up",
							"ip-mtu":      1500,
							"ipv4": map[string]any{
								"address": []any{
									map[string]any{"ip-prefix": "10.0.2.1/31", "origin": "static"},
								},
							},
						},
					},
				},
				map[string]any{
					"name":        "ethernet-1/1",
					"description": "Uplink to spine1",
					"admin-state": "enable",
					"oper-state":  "down",
					"mtu":         9232,
					"ethernet":    map[string]any{"port-speed": "25G"},
					"subinterface": []any{
						map[string]any{
							"index":       0,
							"name":        "ethernet-1/1.0",
							"type":        "routed",
							"description": "P2P link to spine1",
							"admin-state": "enable",
							"oper-state":  "down",
							"ip-mtu":      1500,
							"ipv4": map[string]any{
								"address": []any{
									map[string]any{"ip-prefix": "10.0.1.1/31", "origin": "static"},
								},
							},
							"ipv6": map[string]any{
								"address": []any{
									map[string]any{"ip-prefix": "2001:db8:1::1/127", "type": "global-unicast", "origin": "static"},
									map[string]any{"ip-prefix": "fe80::18ce:ff:feff:1/64", "type": "link-local-unicast", "origin": "link-layer"},
								},
							},
						},
					},
				},
				map[string]any{
					"name":        "ethernet-1/3",
					"description": "Customer A trunk",
					"admin-state": "enable",
					"oper-state":  "up",
					"mtu":         9232,
					"subinterface": []any{
						map[string]any{
							"index":       200,
							"name":        "ethernet-1/3.200",
							"type":        "routed",
							"description": "Spare VLAN 200",
							"admin-state": "enable",
							"oper-state":  "up",
							"ip-mtu":      1500,
							"ipv4": map[string]any{
								"address": []any{map[string]any{"ip-prefix": "192.168.200.1/24"}},
							},
						},
						map[string]any{
							"index":       100,
							"name":        "ethernet-1/3.100",
							"type":        "routed",
							"description": "Customer A VLAN 100",
							"admin-state": "enable",
							"oper-state":  "up",
							"ip-mtu":      1500,
							"ipv4": map[string]any{
								"address": []any{map[string]any{"ip-prefix": "192.168.100.1/24"}},
							},
						},
					},
				},
				map[string]any{
					"name":        "system0",
					"admin-state": "enable",
					"oper-state":  "up",
					"subinterface": []any{
						map[string]any{
							"index":       0,
							"name":        "system0.0",
							"admin-state": "enable",
							"oper-state":  "up",
							"ipv4": map[string]any{
								"address": []any{map[string]any{"ip-prefix": "10.255.0.1/32"}},
							},
						},
					},
				},
				map[string]any{
					"name":        "lo0",
					"description": "Customer VRF loopback",
					"admin-state": "enable",
					"oper-state":  "up",
					"subinterface": []any{
						map[string]any{
							"index":       0,
							"name":        "lo0.0",
							"admin-state": "enable",
							"oper-state":  "up",
							"ipv4": map[string]any{
								"address": []any{map[string]any{"ip-prefix": "10.255.100.1/32"}},
							},
						},
					},
				},
			},
		}
		return &gnmi.GetResponse{
			Notification: []*gnmi.Notification{{
				Update: []*gnmi.Update{{Path: p, Val: mustJSON(payload)}},
			}},
		}, nil

	case "/network-instance/interface":
		return &gnmi.GetResponse{
			Notification: []*gnmi.Notification{
				{
					Update: []*gnmi.Update{
						{
							Path: &gnmi.Path{Elem: []*gnmi.PathElem{
								{Name: "network-instance", Key: map[string]string{"name": "default"}},
								{Name: "interface"},
							}},
							Val: mustJSON([]any{
								map[string]any{"name": "ethernet-1/1.0"},
								map[string]any{"name": "ethernet-1/2.0"},
								map[string]any{"name": "system0.0"},
							}),
						},
						{
							Path: &gnmi.Path{Elem: []*gnmi.PathElem{
								{Name: "network-instance", Key: map[string]string{"name": "vrf-cust"}},
								{Name: "interface"},
							}},
							Val: mustJSON([]any{
								map[string]any{"name": "ethernet-1/3.100"},
								map[string]any{"name": "lo0.0"},
							}),
						},
					},
				},
			},
		}, nil

	case "/routing-policy/policy":
		allPolicies := []any{
			map[string]any{
				"name": "IMPORT-SPINE",
				"default-action": map[string]any{
					"policy-result": "reject",
				},
				"statement": []any{
					map[string]any{
						"name": "10",
						"match": map[string]any{
							"protocol": "bgp",
							"prefix": map[string]any{
								"prefix-set":        "FABRIC-UNDERLAY",
								"match-set-options": "any",
							},
							"bgp": map[string]any{
								"as-path": map[string]any{
									"as-path-set": "SPINE-AS",
								},
								"as-path-length": map[string]any{
									"operator": "le",
									"value":    3,
								},
								"standard-community": map[string]any{
									"community-set": "FABRIC-COMM",
								},
							},
						},
						"action": map[string]any{
							"policy-result": "accept",
							"bgp": map[string]any{
								"local-preference": map[string]any{"set": 200},
								"med":              map[string]any{"set": 50},
								"as-path": map[string]any{
									"prepend": map[string]any{"as-number": 65001, "repeat-n": 2},
								},
								"next-hop": map[string]any{"set": "self"},
								"communities": map[string]any{
									"add": "SPINE-TAG",
								},
							},
						},
					},
					map[string]any{
						"name": "20",
						"match": map[string]any{
							"family": []any{"srl_nokia-common:ipv6-unicast"},
						},
						"action": map[string]any{
							"policy-result": "accept",
						},
					},
				},
			},
			map[string]any{
				"name": "DENY-ALL",
				"default-action": map[string]any{
					"policy-result": "reject",
				},
			},
		}
		if wantName := p.GetElem()[1].GetKey()["name"]; wantName != "" {
			for _, rawPol := range allPolicies {
				m := rawPol.(map[string]any)
				if m["name"] == wantName {
					return &gnmi.GetResponse{
						Notification: []*gnmi.Notification{{
							Update: []*gnmi.Update{{Path: p, Val: mustJSON(m)}},
						}},
					}, nil
				}
			}
			return nil, status.Error(codes.NotFound, "policy not found")
		}
		return &gnmi.GetResponse{
			Notification: []*gnmi.Notification{{
				Update: []*gnmi.Update{{
					Path: p,
					Val:  mustJSON(map[string]any{"srl_nokia-routing-policy:policy": allPolicies}),
				}},
			}},
		}, nil

	case "/routing-policy/prefix-set":
		allSets := []any{
			map[string]any{
				"name": "FABRIC-UNDERLAY",
				"prefix": []any{
					map[string]any{"ip-prefix": "10.0.0.0/16", "mask-length-range": "24..31"},
					map[string]any{"ip-prefix": "10.255.0.0/16", "mask-length-range": "32..32"},
				},
			},
			map[string]any{
				"name": "LOOPBACKS-V4",
				"prefix": []any{
					map[string]any{"ip-prefix": "10.255.0.0/16", "mask-length-range": "32..32"},
				},
			},
		}
		if wantName := p.GetElem()[1].GetKey()["name"]; wantName != "" {
			for _, rawSet := range allSets {
				m := rawSet.(map[string]any)
				if m["name"] == wantName {
					// Match real SR Linux 26.7.2 keyed Get behavior where key "name" is in the
					// gNMI Update path and omitted from the JSON_IETF body.
					bodyWithoutKey := map[string]any{"prefix": m["prefix"]}
					return &gnmi.GetResponse{
						Notification: []*gnmi.Notification{{
							Update: []*gnmi.Update{{Path: p, Val: mustJSON(bodyWithoutKey)}},
						}},
					}, nil
				}
			}
			return nil, status.Error(codes.NotFound, "prefix-set not found")
		}
		return &gnmi.GetResponse{
			Notification: []*gnmi.Notification{{
				Update: []*gnmi.Update{{
					Path: p,
					Val:  mustJSON(map[string]any{"srl_nokia-routing-policy:prefix-set": allSets}),
				}},
			}},
		}, nil

	case "/network-instance/protocols/bgp/group":
		niKey := p.GetElem()[0].GetKey()["name"]
		groupKey := p.GetElem()[3].GetKey()["group-name"]

		defaultGroups := []any{
			map[string]any{
				"group-name":    "SPINES",
				"description":   "Underlay spine eBGP peers",
				"peer-as":       65000,
				"import-policy": []any{"IMPORT-SPINE"},
				"export-policy": []any{"EXPORT-LOOPBACKS"},
				"afi-safi": []any{
					map[string]any{"afi-safi-name": "srl_nokia-common:ipv4-unicast", "admin-state": "enable"},
					map[string]any{"afi-safi-name": "srl_nokia-common:ipv6-unicast", "admin-state": "enable"},
				},
			},
			map[string]any{
				"group-name":    "QUARANTINE",
				"description":   "Quarantined peers",
				"peer-as":       65099,
				"import-policy": []any{"DENY-ALL"},
				"export-policy": []any{"DENY-ALL"},
				"afi-safi": []any{
					map[string]any{"afi-safi-name": "srl_nokia-common:ipv4-unicast", "admin-state": "enable"},
				},
			},
		}
		custGroups := []any{
			map[string]any{
				"group-name":    "CUST-PEERS",
				"description":   "Customer A CE peers",
				"peer-as":       65100,
				"import-policy": []any{"IMPORT-CUST"},
				"export-policy": []any{"EXPORT-LOOPBACKS"},
				"afi-safi": []any{
					map[string]any{"afi-safi-name": "srl_nokia-common:ipv4-unicast", "admin-state": "enable"},
				},
			},
		}

		// Keyed single-group Get (used by GetObjectPreview).
		if groupKey != "" && groupKey != "*" {
			var pool []any
			switch niKey {
			case "default":
				pool = defaultGroups
			case "vrf-cust":
				pool = custGroups
			default:
				return nil, status.Error(codes.NotFound, "network-instance not found")
			}
			for _, rawGrp := range pool {
				gm := rawGrp.(map[string]any)
				if gm["group-name"] == groupKey {
					return &gnmi.GetResponse{
						Notification: []*gnmi.Notification{{
							Update: []*gnmi.Update{{Path: p, Val: mustJSON(gm)}},
						}},
					}, nil
				}
			}
			return nil, status.Error(codes.NotFound, "bgp group not found")
		}

		// Scoped list Get for a specific network-instance.
		if niKey != "" && niKey != "*" {
			var groups []any
			switch niKey {
			case "default":
				groups = defaultGroups
			case "vrf-cust":
				groups = custGroups
			default:
				return nil, status.Error(codes.NotFound, "no bgp groups in network-instance")
			}
			return &gnmi.GetResponse{
				Notification: []*gnmi.Notification{{
					Update: []*gnmi.Update{{
						Path: p,
						Val:  mustJSON(map[string]any{"srl_nokia-bgp:group": groups}),
					}},
				}},
			}, nil
		}

		// Match real SR Linux 26.7.2 wildcard JSON_IETF response structure.
		return &gnmi.GetResponse{
			Notification: []*gnmi.Notification{{
				Update: []*gnmi.Update{
					{
						Path: &gnmi.Path{},
						Val: mustJSON(map[string]any{
							"srl_nokia-network-instance:network-instance": []any{
								map[string]any{
									"name": "default",
									"protocols": map[string]any{
										"srl_nokia-bgp:bgp": map[string]any{
											"group": defaultGroups,
										},
									},
								},
								map[string]any{
									"name": "vrf-cust",
									"protocols": map[string]any{
										"srl_nokia-bgp:bgp": map[string]any{
											"group": custGroups,
										},
									},
								},
							},
						}),
					},
				},
			}},
		}, nil

	case "/acl/ipv4-filter":
		filters := []any{
			map[string]any{
				"name":        "EDGE-IN",
				"description": "Edge ingress filter",
				"entry": []any{
					map[string]any{
						"sequence-id": 10,
						"description": "Allow BGP",
						"match": map[string]any{
							"protocol": "tcp",
							"destination-port": map[string]any{
								"value": 179,
							},
						},
						"action": map[string]any{
							"accept": map[string]any{},
						},
					},
				},
			},
		}
		if wantName := p.GetElem()[1].GetKey()["name"]; wantName != "" && wantName != "*" {
			for _, rawF := range filters {
				fm := rawF.(map[string]any)
				if fm["name"] == wantName {
					return &gnmi.GetResponse{
						Notification: []*gnmi.Notification{{
							Update: []*gnmi.Update{{Path: p, Val: mustJSON(fm)}},
						}},
					}, nil
				}
			}
			return nil, status.Error(codes.NotFound, "acl filter not found")
		}
		return &gnmi.GetResponse{
			Notification: []*gnmi.Notification{{
				Update: []*gnmi.Update{{
					Path: p,
					Val:  mustJSON(map[string]any{"srl_nokia-acl:ipv4-filter": filters}),
				}},
			}},
		}, nil

	case "/system/tls/profile":
		profiles := []any{
			map[string]any{
				"name":                "clab-profile",
				"authenticate-client": false,
				"key":                 "$aes1$ATBtS1chB4VxBm8=$28XJProG3Kw6IcSUcFcltP6hZ1g13ll4jBw9dHOzEArF8O8SgjAM5u5WJ3GuOP7LbektqnTGILbYKvXIa65mbDpwf",
				"certificate":         "-----BEGIN CERTIFICATE-----\nMIID2DCCAsCgAwIBAgICBnowDQYJKoZIhvcNAQELBQAw\n-----END CERTIFICATE-----\n",
			},
		}
		if wantName := p.GetElem()[2].GetKey()["name"]; wantName != "" && wantName != "*" {
			for _, rawProf := range profiles {
				pm := rawProf.(map[string]any)
				if pm["name"] == wantName {
					return &gnmi.GetResponse{
						Notification: []*gnmi.Notification{{
							Update: []*gnmi.Update{{Path: p, Val: mustJSON(pm)}},
						}},
					}, nil
				}
			}
			return nil, status.Error(codes.NotFound, "tls profile not found")
		}
		return &gnmi.GetResponse{
			Notification: []*gnmi.Notification{{
				Update: []*gnmi.Update{{
					Path: p,
					Val:  mustJSON(map[string]any{"srl_nokia-tls:profile": profiles}),
				}},
			}},
		}, nil

	case "/interface/oper-state":
		if p.GetElem()[0].GetKey()["name"] == "ethernet-1/1" && req.GetType() == gnmi.GetRequest_STATE {
			return &gnmi.GetResponse{
				Notification: []*gnmi.Notification{{
					Update: []*gnmi.Update{{Path: p, Val: mustJSON("down")}},
				}},
			}, nil
		}
		return nil, status.Error(codes.NotFound, "not found")

	case "/interface/admin-state":
		// Simulate CONFIG-only leaf to verify STATE -> CONFIG fallback.
		if p.GetElem()[0].GetKey()["name"] == "ethernet-1/1" {
			if req.GetType() == gnmi.GetRequest_STATE {
				return nil, status.Error(codes.NotFound, "not in state")
			}
			return &gnmi.GetResponse{
				Notification: []*gnmi.Notification{{
					Update: []*gnmi.Update{{Path: p, Val: mustJSON("enable")}},
				}},
			}, nil
		}
		return nil, status.Error(codes.NotFound, "not found")

	case "/interface/subinterface/ipv4/admin-state":
		if p.GetElem()[0].GetKey()["name"] == "ethernet-1/1" && p.GetElem()[1].GetKey()["index"] == "0" {
			return &gnmi.GetResponse{
				Notification: []*gnmi.Notification{{
					Update: []*gnmi.Update{{Path: p, Val: mustJSON("enable")}},
				}},
			}, nil
		}
		return nil, status.Error(codes.NotFound, "not found")

	case "/network-instance/protocols/bgp/autonomous-system":
		if p.GetElem()[0].GetKey()["name"] == "default" {
			return &gnmi.GetResponse{
				Notification: []*gnmi.Notification{{
					Update: []*gnmi.Update{{Path: p, Val: mustJSON(65001)}},
				}},
			}, nil
		}
		return nil, status.Error(codes.NotFound, "not found")
	}

	return nil, status.Errorf(codes.NotFound, "unhandled path %s", norm)
}

func TestDiscoverUnixPlaintextAndTLS(t *testing.T) {
	tmpDir := t.TempDir()
	insecureSock := filepath.Join(tmpDir, "sr_grpc_server_insecure-mgmt")
	tlsSock := filepath.Join(tmpDir, "sr_grpc_server_mgmt")

	_, cleanupPlain := startMockGNMIUnixServer(t, insecureSock, false, "testuser", "testpass")
	defer cleanupPlain()
	_, cleanupTLS := startMockGNMIUnixServer(t, tlsSock, true, "testuser", "testpass")
	defer cleanupTLS()

	origGlob := defaultSocketGlob
	defaultSocketGlob = filepath.Join(tmpDir, "sr_grpc_server_*")
	t.Cleanup(func() { defaultSocketGlob = origGlob })

	// 1. Auto-discovery prefers *insecure* plaintext socket when both exist.
	p, err := Discover(Config{Username: "testuser", Password: "testpass"})
	if err != nil {
		t.Fatalf("Discover auto (insecure preferred) failed: %v", err)
	}
	defer p.Close()
	if !p.Connected() {
		t.Fatal("expected Connected() == true")
	}
	if !strings.HasSuffix(p.BackendName(), "sr_grpc_server_insecure-mgmt") {
		t.Fatalf("expected insecure socket to be preferred, got %q", p.BackendName())
	}
	if p.cfg.UseTLS {
		t.Fatal("expected UseTLS == false for insecure socket")
	}

	// 2. When insecure socket is removed, auto-discovery falls back to TLS socket.
	cleanupPlain()
	pTLS, err := Discover(Config{Username: "testuser", Password: "testpass"})
	if err != nil {
		t.Fatalf("Discover auto (TLS fallback) failed: %v", err)
	}
	defer pTLS.Close()
	if !pTLS.Connected() {
		t.Fatal("expected Connected() == true for TLS socket")
	}
	if !strings.HasSuffix(pTLS.BackendName(), "sr_grpc_server_mgmt") {
		t.Fatalf("expected mgmt TLS socket, got %q", pTLS.BackendName())
	}
	if !pTLS.cfg.UseTLS {
		t.Fatal("expected UseTLS == true for TLS socket")
	}

	// 3. Explicit unix:// prefix in SocketPath works cleanly.
	pExplicit, err := Discover(Config{
		SocketPath: "unix://" + tlsSock,
		UseTLS:     true,
		Username:   "testuser",
		Password:   "testpass",
	})
	if err != nil {
		t.Fatalf("Discover explicit unix:// failed: %v", err)
	}
	_ = pExplicit.Close()
	if pExplicit.Connected() {
		t.Fatal("expected Connected() == false after Close()")
	}
}

func TestAuthenticationErrorMessage(t *testing.T) {
	tmpDir := t.TempDir()
	sock := filepath.Join(tmpDir, "sr_grpc_server_insecure-mgmt")
	_, cleanup := startMockGNMIUnixServer(t, sock, false, "alice", "secret")
	defer cleanup()

	// Clear env vars and netrc so no accidental creds are picked up.
	t.Setenv("SRL_HUD_USER", "")
	t.Setenv("SRL_HUD_PASS", "")
	t.Setenv("GNMI_USER", "")
	t.Setenv("GNMI_PASS", "")
	t.Setenv("NETRC", filepath.Join(tmpDir, "nonexistent.netrc"))

	_, err := Discover(Config{SocketPath: sock})
	if err == nil {
		t.Fatal("expected authentication error when credentials are missing")
	}
	if !strings.Contains(err.Error(), "authentication required") || !strings.Contains(err.Error(), "SRL_HUD_USER") {
		t.Fatalf("expected user-friendly auth guidance in error, got: %v", err)
	}
}

func TestCredentialResolutionPriority(t *testing.T) {
	tmpDir := t.TempDir()
	netrcFile := filepath.Join(tmpDir, ".netrc")
	netrcContent := `
# Comment line
machine localhost
  login localuser
  password localpass

machine srl-hud login huduser password "hud pass!"

default login defuser password defpass
`
	if err := os.WriteFile(netrcFile, []byte(netrcContent), 0o600); err != nil {
		t.Fatalf("write netrc: %v", err)
	}

	t.Setenv("NETRC", netrcFile)
	t.Setenv("SRL_HUD_USER", "")
	t.Setenv("SRL_HUD_PASS", "")
	t.Setenv("GNMI_USER", "")
	t.Setenv("GNMI_PASS", "")

	// 1. netrc picks machine srl-hud over localhost/default.
	u, p := resolveCredentials("", "")
	if u != "huduser" || p != "hud pass!" {
		t.Fatalf("netrc resolution got (%q, %q), want (huduser, hud pass!)", u, p)
	}

	// 2. GNMI_USER/GNMI_PASS overrides netrc.
	t.Setenv("GNMI_USER", "gnmiuser")
	t.Setenv("GNMI_PASS", "gnmipass")
	u, p = resolveCredentials("", "")
	if u != "gnmiuser" || p != "gnmipass" {
		t.Fatalf("GNMI env resolution got (%q, %q), want (gnmiuser, gnmipass)", u, p)
	}

	// 3. SRL_HUD_USER/SRL_HUD_PASS overrides GNMI env.
	t.Setenv("SRL_HUD_USER", "srluser")
	t.Setenv("SRL_HUD_PASS", "srlpass")
	u, p = resolveCredentials("", "")
	if u != "srluser" || p != "srlpass" {
		t.Fatalf("SRL_HUD env resolution got (%q, %q), want (srluser, srlpass)", u, p)
	}

	// 4. Explicit config overrides everything.
	u, p = resolveCredentials("cfguser", "cfgpass")
	if u != "cfguser" || p != "cfgpass" {
		t.Fatalf("explicit cfg resolution got (%q, %q), want (cfguser, cfgpass)", u, p)
	}
}

func TestRichDomainQueriesAndCaching(t *testing.T) {
	tmpDir := t.TempDir()
	sock := filepath.Join(tmpDir, "sr_grpc_server_insecure-mgmt")
	mock, cleanup := startMockGNMIUnixServer(t, sock, false, "admin", "pw")
	defer cleanup()

	p, err := Discover(Config{
		SocketPath: sock,
		Username:   "admin",
		Password:   "pw",
		CacheTTL:   5 * time.Second,
	})
	if err != nil {
		t.Fatalf("Discover failed: %v", err)
	}
	defer p.Close()

	ctx := context.Background()

	// 1. ListInterfaces: natural sorting, IP parsing (filtering link-local v6), NI binding join.
	ifaces, err := p.ListInterfaces(ctx)
	if err != nil {
		t.Fatalf("ListInterfaces failed: %v", err)
	}
	wantOrder := []string{"ethernet-1/1", "ethernet-1/2", "ethernet-1/3", "ethernet-1/10", "lo0", "system0"}
	if len(ifaces) != len(wantOrder) {
		t.Fatalf("got %d interfaces, want %d", len(ifaces), len(wantOrder))
	}
	for i, want := range wantOrder {
		if ifaces[i].Name != want {
			t.Errorf("ifaces[%d].Name = %q, want %q", i, ifaces[i].Name, want)
		}
	}

	eth1 := ifaces[0]
	if eth1.Speed != "25G" || eth1.MTU != 9232 || eth1.OperState != "down" || eth1.AdminState != "enable" {
		t.Errorf("unexpected ethernet-1/1 fields: %+v", eth1)
	}
	if len(eth1.Subinterfaces) != 1 {
		t.Fatalf("expected 1 subinterface on ethernet-1/1, got %d", len(eth1.Subinterfaces))
	}
	sub0 := eth1.Subinterfaces[0]
	if sub0.Name != "ethernet-1/1.0" || sub0.NetworkInstance != "default" || sub0.MTU != 1500 {
		t.Errorf("unexpected subinterface 0: %+v", sub0)
	}
	if len(sub0.IPv4Addrs) != 1 || sub0.IPv4Addrs[0] != "10.0.1.1/31" {
		t.Errorf("unexpected IPv4Addrs: %v", sub0.IPv4Addrs)
	}
	if len(sub0.IPv6Addrs) != 1 || sub0.IPv6Addrs[0] != "2001:db8:1::1/127" {
		t.Errorf("expected link-local filtered out, got IPv6Addrs: %v", sub0.IPv6Addrs)
	}

	// ethernet-1/3 has subif 100 (bound to vrf-cust) and subif 200 (unbound ""), sorted by index.
	eth3 := ifaces[2]
	if len(eth3.Subinterfaces) != 2 || eth3.Subinterfaces[0].Index != 100 || eth3.Subinterfaces[1].Index != 200 {
		t.Fatalf("expected ethernet-1/3 subifs sorted [100, 200], got %+v", eth3.Subinterfaces)
	}
	if eth3.Subinterfaces[0].NetworkInstance != "vrf-cust" {
		t.Errorf("expected ethernet-1/3.100 bound to vrf-cust, got %q", eth3.Subinterfaces[0].NetworkInstance)
	}
	if eth3.Subinterfaces[1].NetworkInstance != "" {
		t.Errorf("expected ethernet-1/3.200 unbound, got %q", eth3.Subinterfaces[1].NetworkInstance)
	}

	// Verify cache hit on second ListInterfaces call + InvalidateCache forces refresh.
	callsBefore := mock.getCalls.Load()
	ifaces2, err := p.ListInterfaces(ctx)
	if err != nil {
		t.Fatalf("cached ListInterfaces failed: %v", err)
	}
	if mock.getCalls.Load() != callsBefore {
		t.Fatalf("expected cache hit with 0 new RPCs, got %d new RPCs", mock.getCalls.Load()-callsBefore)
	}
	// Mutating returned slice must not mutate cache.
	ifaces2[0].Name = "MUTATED"
	ifaces3, _ := p.ListInterfaces(ctx)
	if ifaces3[0].Name != "ethernet-1/1" {
		t.Fatalf("cache was mutated by caller: got %q", ifaces3[0].Name)
	}
	p.InvalidateCache()
	_, _ = p.ListInterfaces(ctx)
	if mock.getCalls.Load() == callsBefore {
		t.Fatal("expected InvalidateCache to force fresh gNMI Get")
	}

	// 2. ListRoutingPolicies & GetRoutingPolicy.
	policies, err := p.ListRoutingPolicies(ctx)
	if err != nil {
		t.Fatalf("ListRoutingPolicies failed: %v", err)
	}
	if len(policies) != 2 {
		t.Fatalf("got %d policies, want 2", len(policies))
	}
	pol, err := p.GetRoutingPolicy(ctx, "IMPORT-SPINE")
	if err != nil {
		t.Fatalf("GetRoutingPolicy failed: %v", err)
	}
	if pol.DefaultAction != "reject" || len(pol.Statements) != 2 {
		t.Fatalf("unexpected IMPORT-SPINE policy: %+v", pol)
	}
	st10 := pol.Statements[0]
	if st10.Name != "10" || st10.Match.PrefixSet != "FABRIC-UNDERLAY" ||
		st10.Match.Protocol != "bgp" || st10.Match.BGPASPathSet != "SPINE-AS" ||
		st10.Match.BGPASPathLength != "le 3" || st10.Match.CommunitySet != "FABRIC-COMM" {
		t.Errorf("unexpected statement 10 match: %+v", st10.Match)
	}
	if st10.Action.PolicyResult != "accept" || st10.Action.LocalPreference != "200" ||
		st10.Action.MED != "50" || st10.Action.ASPathPrepend != "65001 x2" ||
		st10.Action.NextHop != "self" || len(st10.Action.Communities) == 0 {
		t.Errorf("unexpected statement 10 action: %+v", st10.Action)
	}
	st20 := pol.Statements[1]
	if st20.Name != "20" || len(st20.Match.Family) != 1 || st20.Match.Family[0] != "ipv6-unicast" {
		t.Errorf("unexpected statement 20 match: %+v", st20.Match)
	}

	// 3. GetPrefixSet.
	ps, err := p.GetPrefixSet(ctx, "FABRIC-UNDERLAY")
	if err != nil {
		t.Fatalf("GetPrefixSet failed: %v", err)
	}
	if ps.Name != "FABRIC-UNDERLAY" || len(ps.Prefixes) != 2 {
		t.Fatalf("unexpected prefix-set: %+v", ps)
	}
	if ps.Prefixes[0].IPPrefix != "10.0.0.0/16" || ps.Prefixes[0].MaskLengthRange != "24..31" {
		t.Errorf("unexpected prefix[0]: %+v", ps.Prefixes[0])
	}

	// 4. QueryLeafRefTargets (rich & generic).
	subCands, err := p.QueryLeafRefTargets(ctx, "/interface/subinterface/name")
	if err != nil {
		t.Fatalf("QueryLeafRefTargets subinterface failed: %v", err)
	}
	foundFree := false
	foundBound := false
	for _, c := range subCands {
		if c.Value == "ethernet-1/3.200" && c.Tag == "free" && c.Highlighted {
			foundFree = true
		}
		if c.Value == "ethernet-1/1.0" && c.Tag == "bound: default" && !c.Highlighted {
			foundBound = true
		}
	}
	if !foundFree || !foundBound {
		t.Errorf("expected both free (ethernet-1/3.200) and bound (ethernet-1/1.0) candidates, got %+v", subCands)
	}

	polCands, err := p.QueryLeafRefTargets(ctx, "/routing-policy/policy/name")
	if err != nil || len(polCands) != 2 {
		t.Fatalf("QueryLeafRefTargets policy failed: len=%d err=%v", len(polCands), err)
	}

	psCands, err := p.QueryLeafRefTargets(ctx, "/routing-policy/prefix-set/name")
	if err != nil || len(psCands) != 2 {
		t.Fatalf("QueryLeafRefTargets prefix-set failed: len=%d err=%v", len(psCands), err)
	}

	bgpGroupCands, err := p.QueryLeafRefTargets(ctx, "/network-instance/protocols/bgp/group/group-name")
	if err != nil {
		t.Fatalf("QueryLeafRefTargets generic bgp group failed: %v", err)
	}
	if len(bgpGroupCands) != 3 {
		t.Fatalf("expected 3 BGP group candidates, got %d: %+v", len(bgpGroupCands), bgpGroupCands)
	}
	if bgpGroupCands[0].Value != "CUST-PEERS" || bgpGroupCands[0].Tag != "ni: vrf-cust" {
		t.Errorf("unexpected first BGP group candidate: %+v", bgpGroupCands[0])
	}

	// 5. GetStateValue in all 3 path formats + STATE->CONFIG fallback.
	val1, err := p.GetStateValue(ctx, "/interface[name=ethernet-1/1]/oper-state")
	if err != nil || val1 != "down" {
		t.Errorf("GetStateValue bracket format = (%q, %v), want (down, nil)", val1, err)
	}
	val2, err := p.GetStateValue(ctx, "/interface/ethernet-1/1/admin-state")
	if err != nil || val2 != "enable" {
		t.Errorf("GetStateValue slash CLI format (CONFIG fallback) = (%q, %v), want (enable, nil)", val2, err)
	}
	val3, err := p.GetStateValue(ctx, "/interface ethernet-1/1 subinterface 0 ipv4 admin-state")
	if err != nil || val3 != "enable" {
		t.Errorf("GetStateValue space CLI format = (%q, %v), want (enable, nil)", val3, err)
	}
	val4, err := p.GetStateValue(ctx, "/network-instance/default/protocols/bgp/autonomous-system")
	if err != nil || val4 != "65001" {
		t.Errorf("GetStateValue bgp AS = (%q, %v), want (65001, nil)", val4, err)
	}
}

func TestConcurrentAccessRace(t *testing.T) {
	tmpDir := t.TempDir()
	sock := filepath.Join(tmpDir, "sr_grpc_server_insecure-mgmt")
	_, cleanup := startMockGNMIUnixServer(t, sock, false, "admin", "pw")
	defer cleanup()

	p, err := Discover(Config{
		SocketPath: sock,
		Username:   "admin",
		Password:   "pw",
		CacheTTL:   50 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("Discover failed: %v", err)
	}
	defer p.Close()

	ctx := context.Background()
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for j := 0; j < 10; j++ {
				if j%3 == 0 {
					p.InvalidateCache()
				}
				if _, err := p.ListInterfaces(ctx); err != nil {
					t.Errorf("goroutine %d ListInterfaces: %v", id, err)
				}
				if _, err := p.ListRoutingPolicies(ctx); err != nil {
					t.Errorf("goroutine %d ListRoutingPolicies: %v", id, err)
				}
				if _, err := p.QueryLeafRefTargets(ctx, "/interface/subinterface/name"); err != nil {
					t.Errorf("goroutine %d QueryLeafRefTargets: %v", id, err)
				}
				if _, err := p.GetStateValue(ctx, "/interface[name=ethernet-1/1]/oper-state"); err != nil {
					t.Errorf("goroutine %d GetStateValue: %v", id, err)
				}
			}
		}(i)
	}
	wg.Wait()
}

func TestNoopProvider(t *testing.T) {
	np := NewNoopProvider("no gNMI socket found")
	if np.Connected() {
		t.Fatal("NoopProvider must report Connected() == false")
	}
	if !strings.Contains(np.BackendName(), "no gNMI socket found") {
		t.Fatalf("unexpected BackendName: %q", np.BackendName())
	}

	ctx := context.Background()
	ifaces, err := np.ListInterfaces(ctx)
	if err != nil || len(ifaces) != 0 {
		t.Errorf("ListInterfaces = (%v, %v), want empty slice and nil err", ifaces, err)
	}
	pols, err := np.ListRoutingPolicies(ctx)
	if err != nil || len(pols) != 0 {
		t.Errorf("ListRoutingPolicies = (%v, %v), want empty slice and nil err", pols, err)
	}
	cands, err := np.QueryLeafRefTargets(ctx, "/interface/subinterface/name")
	if err != nil || len(cands) != 0 {
		t.Errorf("QueryLeafRefTargets = (%v, %v), want empty slice and nil err", cands, err)
	}
	scopedCands, err := np.QueryLeafRefTargetsScoped(ctx, "/network-instance/protocols/bgp/group/group-name", map[string]string{"network-instance": "vrf-cust"})
	if err != nil || len(scopedCands) != 0 {
		t.Errorf("QueryLeafRefTargetsScoped = (%v, %v), want empty slice and nil err", scopedCands, err)
	}
	if _, err := np.GetObjectPreview(ctx, "/network-instance[name=vrf-cust]/protocols/bgp/group[group-name=CUST-PEERS]"); err == nil {
		t.Error("expected descriptive error from GetObjectPreview")
	}
	if _, err := np.GetRoutingPolicy(ctx, "IMPORT-SPINE"); err == nil {
		t.Error("expected descriptive error from GetRoutingPolicy")
	}
	if _, err := np.GetPrefixSet(ctx, "LOOPBACKS-V4"); err == nil {
		t.Error("expected descriptive error from GetPrefixSet")
	}
	if _, err := np.GetStateValue(ctx, "/interface[name=ethernet-1/1]/oper-state"); err == nil {
		t.Error("expected descriptive error from GetStateValue")
	}
	if err := np.Close(); err != nil {
		t.Errorf("Close returned error: %v", err)
	}
}

func TestParseGNMIPathFormats(t *testing.T) {
	tests := []struct {
		input string
		want  []string // "name" or "name[k=v]"
	}{
		{
			input: "/interface[name=ethernet-1/1]/oper-state",
			want:  []string{"interface[name=ethernet-1/1]", "oper-state"},
		},
		{
			input: "/interface/ethernet-1/1/admin-state",
			want:  []string{"interface[name=ethernet-1/1]", "admin-state"},
		},
		{
			input: "/interface/ethernet-1/1/subinterface/0/oper-state",
			want:  []string{"interface[name=ethernet-1/1]", "subinterface[index=0]", "oper-state"},
		},
		{
			input: "/interface ethernet-1/1 subinterface 0 ipv4 admin-state",
			want:  []string{"interface[name=ethernet-1/1]", "subinterface[index=0]", "ipv4", "admin-state"},
		},
		{
			input: "/network-instance/default/protocols/bgp/autonomous-system",
			want:  []string{"network-instance[name=default]", "protocols", "bgp", "autonomous-system"},
		},
		{
			input: "/routing-policy/prefix-set[name=FABRIC-UNDERLAY]/prefix[ip-prefix=10.0.0.0/16][mask-length-range=24..31]",
			want:  []string{"routing-policy", "prefix-set[name=FABRIC-UNDERLAY]", "prefix[ip-prefix=10.0.0.0/16,mask-length-range=24..31]"},
		},
	}

	for _, tc := range tests {
		got, err := parseGNMIPath(tc.input)
		if err != nil {
			t.Errorf("parseGNMIPath(%q) unexpected error: %v", tc.input, err)
			continue
		}
		if len(got.Elem) != len(tc.want) {
			t.Errorf("parseGNMIPath(%q) got %d elems (%v), want %d (%v)", tc.input, len(got.Elem), got.Elem, len(tc.want), tc.want)
			continue
		}
		for i, e := range got.Elem {
			var rendered string
			if len(e.Key) == 0 {
				rendered = e.Name
			} else {
				var kvs []string
				// Deterministic ordering for multi-key assertion.
				for _, k := range []string{"name", "index", "ip-prefix", "mask-length-range", "group-name", "peer-address"} {
					if v, ok := e.Key[k]; ok {
						kvs = append(kvs, k+"="+v)
					}
				}
				rendered = e.Name + "[" + strings.Join(kvs, ",") + "]"
			}
			if rendered != tc.want[i] {
				t.Errorf("parseGNMIPath(%q) elem[%d] = %q, want %q", tc.input, i, rendered, tc.want[i])
			}
		}
	}
}

func TestBuildScopedParentPath(t *testing.T) {
	pScoped := buildScopedParentPath("/network-instance/protocols/bgp/group", map[string]string{
		"network-instance": "vrf-cust",
		"neighbor":         "192.168.100.2", // not an ancestor of bgp/group, must be ignored
	})
	if got := formatGNMIPath(pScoped.GetElem()); got != "/network-instance[name=vrf-cust]/protocols/bgp/group" {
		t.Fatalf("scoped path = %q, want /network-instance[name=vrf-cust]/protocols/bgp/group", got)
	}

	pWildcard := buildScopedParentPath("/network-instance/protocols/bgp/group", nil)
	if got := formatGNMIPath(pWildcard.GetElem()); got != "/network-instance[name=*]/protocols/bgp/group" {
		t.Fatalf("wildcard path = %q, want /network-instance[name=*]/protocols/bgp/group", got)
	}

	pGlobal := buildScopedParentPath("/system/tls/profile", map[string]string{
		"network-instance": "vrf-cust",
	})
	if got := formatGNMIPath(pGlobal.GetElem()); got != "/system/tls/profile" {
		t.Fatalf("global path = %q, want /system/tls/profile", got)
	}
}

func TestScopedLeafRefQueriesAndCacheIsolation(t *testing.T) {
	tmpDir := t.TempDir()
	sock := filepath.Join(tmpDir, "sr_grpc_server_insecure-mgmt")
	mock, cleanup := startMockGNMIUnixServer(t, sock, false, "admin", "pw")
	defer cleanup()

	p, err := Discover(Config{
		SocketPath: sock,
		Username:   "admin",
		Password:   "pw",
		CacheTTL:   5 * time.Second,
	})
	if err != nil {
		t.Fatalf("Discover failed: %v", err)
	}
	defer p.Close()

	ctx := context.Background()
	target := "/network-instance/protocols/bgp/group/group-name"

	// 1. Scoped to vrf-cust: ONLY CUST-PEERS returned, with ConcretePath and PreviewLines.
	custCands, err := p.QueryLeafRefTargetsScoped(ctx, target, map[string]string{
		"network-instance": "vrf-cust",
		"neighbor":         "192.168.100.2",
	})
	if err != nil {
		t.Fatalf("QueryLeafRefTargetsScoped(vrf-cust) failed: %v", err)
	}
	if len(custCands) != 1 || custCands[0].Value != "CUST-PEERS" {
		t.Fatalf("vrf-cust candidates = %+v, want only CUST-PEERS", custCands)
	}
	wantCustPath := "/network-instance[name=vrf-cust]/protocols/bgp/group[group-name=CUST-PEERS]"
	if custCands[0].ConcretePath != wantCustPath {
		t.Errorf("CUST-PEERS ConcretePath = %q, want %q", custCands[0].ConcretePath, wantCustPath)
	}
	if custCands[0].Tag != "ni: vrf-cust" {
		t.Errorf("CUST-PEERS Tag = %q, want %q", custCands[0].Tag, "ni: vrf-cust")
	}
	custPreview := strings.Join(custCands[0].PreviewLines, "\n")
	for _, wantSub := range []string{
		"afi-safi ipv4-unicast",
		"  admin-state enable",
		`description "Customer A CE peers"`,
		"export-policy [ EXPORT-LOOPBACKS ]",
		"import-policy [ IMPORT-CUST ]",
		"peer-as 65100",
	} {
		if !strings.Contains(custPreview, wantSub) {
			t.Errorf("CUST-PEERS preview missing %q:\n%s", wantSub, custPreview)
		}
	}

	// 2. Scoped to default: ONLY QUARANTINE and SPINES (cache key isolated from vrf-cust!).
	defCands, err := p.QueryLeafRefTargetsScoped(ctx, target, map[string]string{"network-instance": "default"})
	if err != nil {
		t.Fatalf("QueryLeafRefTargetsScoped(default) failed: %v", err)
	}
	if len(defCands) != 2 || defCands[0].Value != "QUARANTINE" || defCands[1].Value != "SPINES" {
		t.Fatalf("default candidates = %+v, want [QUARANTINE, SPINES]", defCands)
	}
	if defCands[1].ConcretePath != "/network-instance[name=default]/protocols/bgp/group[group-name=SPINES]" {
		t.Errorf("SPINES ConcretePath = %q", defCands[1].ConcretePath)
	}
	if !strings.Contains(strings.Join(defCands[1].PreviewLines, "\n"), "import-policy [ IMPORT-SPINE ]") {
		t.Errorf("SPINES preview missing import-policy:\n%v", defCands[1].PreviewLines)
	}

	// 3. Cache hit + defensive deep-copy of PreviewLines.
	callsBefore := mock.getCalls.Load()
	custAgain, err := p.QueryLeafRefTargetsScoped(ctx, target, map[string]string{
		"network-instance": "vrf-cust",
		"neighbor":         "192.168.100.2",
	})
	if err != nil {
		t.Fatalf("cached QueryLeafRefTargetsScoped failed: %v", err)
	}
	if mock.getCalls.Load() != callsBefore {
		t.Fatalf("expected cache hit (0 new RPCs), got %d", mock.getCalls.Load()-callsBefore)
	}
	custAgain[0].PreviewLines[0] = "MUTATED"
	custThird, _ := p.QueryLeafRefTargetsScoped(ctx, target, map[string]string{
		"network-instance": "vrf-cust",
		"neighbor":         "192.168.100.2",
	})
	if custThird[0].PreviewLines[0] == "MUTATED" {
		t.Fatal("PreviewLines cache slice was mutated by caller")
	}

	// 4. Scoped to empty/nonexistent VRF: must return empty slice, NEVER leak other VRFs.
	emptyCands, err := p.QueryLeafRefTargetsScoped(ctx, target, map[string]string{"network-instance": "vrf-empty"})
	if err != nil {
		t.Fatalf("QueryLeafRefTargetsScoped(vrf-empty) unexpected error: %v", err)
	}
	if len(emptyCands) != 0 {
		t.Fatalf("expected 0 candidates for vrf-empty (no cross-VRF leak), got %+v", emptyCands)
	}

	// 5. Unscoped query returns all 3 groups from both VRFs (isolated cache key from scoped).
	allCands, err := p.QueryLeafRefTargets(ctx, target)
	if err != nil {
		t.Fatalf("unscoped QueryLeafRefTargets failed: %v", err)
	}
	if len(allCands) != 3 {
		t.Fatalf("expected 3 unscoped BGP groups, got %d: %+v", len(allCands), allCands)
	}

	// 6. Verify ConcretePath & PreviewLines on specialized helpers (interfaces, subinterfaces, policies, prefix-sets).
	for _, tc := range []struct {
		path           string
		wantValue      string
		wantPath       string
		wantPreviewSub string
	}{
		{
			path:           "/interface/name",
			wantValue:      "ethernet-1/1",
			wantPath:       "/interface[name=ethernet-1/1]",
			wantPreviewSub: "port-speed 25G",
		},
		{
			path:           "/interface/subinterface/name",
			wantValue:      "ethernet-1/1.0",
			wantPath:       "/interface[name=ethernet-1/1]/subinterface[index=0]",
			wantPreviewSub: "10.0.1.1/31",
		},
		{
			path:           "/routing-policy/policy/name",
			wantValue:      "IMPORT-SPINE",
			wantPath:       "/routing-policy/policy[name=IMPORT-SPINE]",
			wantPreviewSub: "prefix-set FABRIC-UNDERLAY",
		},
		{
			path:           "/routing-policy/prefix-set/name",
			wantValue:      "FABRIC-UNDERLAY",
			wantPath:       "/routing-policy/prefix-set[name=FABRIC-UNDERLAY]",
			wantPreviewSub: "mask-length-range 24..31",
		},
		{
			path:           "/acl/ipv4-filter/name",
			wantValue:      "EDGE-IN",
			wantPath:       "/acl/ipv4-filter[name=EDGE-IN]",
			wantPreviewSub: "entry 10",
		},
		{
			path:           "/system/tls/profile/name",
			wantValue:      "clab-profile",
			wantPath:       "/system/tls/profile[name=clab-profile]",
			wantPreviewSub: "authenticate-client false",
		},
	} {
		cands, err := p.QueryLeafRefTargets(ctx, tc.path)
		if err != nil {
			t.Fatalf("QueryLeafRefTargets(%s) failed: %v", tc.path, err)
		}
		var found *model.LeafRefCandidate
		for i := range cands {
			if cands[i].Value == tc.wantValue {
				found = &cands[i]
				break
			}
		}
		if found == nil {
			t.Fatalf("QueryLeafRefTargets(%s) missing candidate %q", tc.path, tc.wantValue)
		}
		if found.ConcretePath != tc.wantPath {
			t.Errorf("%s (%s) ConcretePath = %q, want %q", tc.path, tc.wantValue, found.ConcretePath, tc.wantPath)
		}
		joined := strings.Join(found.PreviewLines, "\n")
		if !strings.Contains(joined, tc.wantPreviewSub) {
			t.Errorf("%s (%s) PreviewLines missing %q:\n%s", tc.path, tc.wantValue, tc.wantPreviewSub, joined)
		}
	}
}

func TestFormatObjectPreview(t *testing.T) {
	// 1. BGP group with YANG module prefixes, leaf-lists, and nested list.
	bgpObj := map[string]any{
		"group-name":                  "SPINES",
		"description":                 "Underlay spine eBGP peers",
		"peer-as":                     float64(65000),
		"srl_nokia-bgp:import-policy": []any{"IMPORT-SPINE"},
		"srl_nokia-bgp:export-policy": []any{"EXPORT-LOOPBACKS"},
		"afi-safi": []any{
			map[string]any{
				"afi-safi-name": "srl_nokia-common:ipv4-unicast",
				"admin-state":   "enable",
			},
		},
	}
	gotBGP := strings.Join(formatObjectPreview(bgpObj, "group-name"), "\n")
	wantBGP := strings.Join([]string{
		"afi-safi ipv4-unicast",
		"  admin-state enable",
		`description "Underlay spine eBGP peers"`,
		"export-policy [ EXPORT-LOOPBACKS ]",
		"import-policy [ IMPORT-SPINE ]",
		"peer-as 65000",
	}, "\n")
	if gotBGP != wantBGP {
		t.Errorf("BGP preview mismatch:\ngot:\n%s\nwant:\n%s", gotBGP, wantBGP)
	}

	// 2. ACL filter with nested entry list and empty presence container ("accept": {}).
	aclObj := map[string]any{
		"name":        "EDGE-IN",
		"description": "Edge ingress",
		"entry": []any{
			map[string]any{
				"sequence-id": float64(10),
				"match": map[string]any{
					"protocol": "tcp",
				},
				"action": map[string]any{
					"accept": map[string]any{},
				},
			},
		},
	}
	gotACL := strings.Join(formatObjectPreview(aclObj, "name"), "\n")
	wantACL := strings.Join([]string{
		`description "Edge ingress"`,
		"entry 10",
		"  action",
		"    accept",
		"  match",
		"    protocol tcp",
	}, "\n")
	if gotACL != wantACL {
		t.Errorf("ACL preview mismatch:\ngot:\n%s\nwant:\n%s", gotACL, wantACL)
	}

	// 3. Prefix-set object.
	psObj := map[string]any{
		"name": "FABRIC-UNDERLAY",
		"prefix": []any{
			map[string]any{"ip-prefix": "10.0.0.0/16", "mask-length-range": "24..31"},
		},
	}
	gotPS := strings.Join(formatObjectPreview(psObj, "name"), "\n")
	wantPS := "prefix 10.0.0.0/16\n  mask-length-range 24..31"
	if gotPS != wantPS {
		t.Errorf("Prefix-set preview mismatch:\ngot:\n%s\nwant:\n%s", gotPS, wantPS)
	}

	// 4. TLS profile with multi-line PEM certificate and very long encrypted key.
	tlsObj := map[string]any{
		"name":                "clab-profile",
		"authenticate-client": false,
		"certificate":         "-----BEGIN CERTIFICATE-----\nLINE2\n-----END CERTIFICATE-----\n",
		"key":                 "$aes1$" + strings.Repeat("A", 120),
	}
	tlsLines := formatObjectPreview(tlsObj, "name")
	if len(tlsLines) != 3 {
		t.Fatalf("expected 3 concise lines for TLS profile, got %d: %v", len(tlsLines), tlsLines)
	}
	if !strings.Contains(tlsLines[1], "-----BEGIN CERTIFICATE-----...") {
		t.Errorf("expected single-line truncated cert, got %q", tlsLines[1])
	}
	if !strings.HasSuffix(tlsLines[2], "...") || len(tlsLines[2]) > maxPreviewScalarLen+10 {
		t.Errorf("expected truncated key line, got %q", tlsLines[2])
	}

	// 5. Truncation cap at maxPreviewLines (~28 lines) with "... (+N more lines)".
	hugeObj := make(map[string]any, 40)
	for i := 0; i < 40; i++ {
		hugeObj[strings.Repeat("k", 1)+string(rune('a'+(i/26)))+string(rune('a'+(i%26)))] = i
	}
	hugeLines := formatObjectPreview(hugeObj)
	if len(hugeLines) != maxPreviewLines {
		t.Fatalf("expected capped length %d, got %d", maxPreviewLines, len(hugeLines))
	}
	wantTrailer := "... (+13 more lines)"
	if hugeLines[maxPreviewLines-1] != wantTrailer {
		t.Errorf("trailer = %q, want %q", hugeLines[maxPreviewLines-1], wantTrailer)
	}
}

func TestGetObjectPreview(t *testing.T) {
	tmpDir := t.TempDir()
	sock := filepath.Join(tmpDir, "sr_grpc_server_insecure-mgmt")
	mock, cleanup := startMockGNMIUnixServer(t, sock, false, "admin", "pw")
	defer cleanup()

	p, err := Discover(Config{
		SocketPath: sock,
		Username:   "admin",
		Password:   "pw",
		CacheTTL:   5 * time.Second,
	})
	if err != nil {
		t.Fatalf("Discover failed: %v", err)
	}
	defer p.Close()

	ctx := context.Background()

	// 1. Concrete bracket gNMI path for BGP group.
	bgpPath := "/network-instance[name=vrf-cust]/protocols/bgp/group[group-name=CUST-PEERS]"
	lines, err := p.GetObjectPreview(ctx, bgpPath)
	if err != nil {
		t.Fatalf("GetObjectPreview(BGP group) failed: %v", err)
	}
	joined := strings.Join(lines, "\n")
	for _, want := range []string{"peer-as 65100", "import-policy [ IMPORT-CUST ]", "afi-safi ipv4-unicast"} {
		if !strings.Contains(joined, want) {
			t.Errorf("GetObjectPreview(BGP group) missing %q:\n%s", want, joined)
		}
	}

	// Verify cache hit + defensive slice copy.
	callsBefore := mock.getCalls.Load()
	lines2, err := p.GetObjectPreview(ctx, bgpPath)
	if err != nil {
		t.Fatalf("cached GetObjectPreview failed: %v", err)
	}
	if mock.getCalls.Load() != callsBefore {
		t.Fatalf("expected cache hit (0 new RPCs), got %d", mock.getCalls.Load()-callsBefore)
	}
	lines2[0] = "MUTATED"
	lines3, _ := p.GetObjectPreview(ctx, bgpPath)
	if lines3[0] == "MUTATED" {
		t.Fatal("GetObjectPreview cached slice was mutated by caller")
	}

	// 2. Space-delimited CLI concrete path.
	cliLines, err := p.GetObjectPreview(ctx, "/network-instance default protocols bgp group SPINES")
	if err != nil {
		t.Fatalf("GetObjectPreview(CLI path) failed: %v", err)
	}
	if !strings.Contains(strings.Join(cliLines, "\n"), "peer-as 65000") {
		t.Errorf("unexpected CLI path preview:\n%v", cliLines)
	}

	// 3. TLS profile.
	tlsLines, err := p.GetObjectPreview(ctx, "/system/tls/profile[name=clab-profile]")
	if err != nil {
		t.Fatalf("GetObjectPreview(TLS profile) failed: %v", err)
	}
	if !strings.Contains(strings.Join(tlsLines, "\n"), "authenticate-client false") {
		t.Errorf("unexpected TLS profile preview:\n%v", tlsLines)
	}

	// 4. ACL filter.
	aclLines, err := p.GetObjectPreview(ctx, "/acl/ipv4-filter[name=EDGE-IN]")
	if err != nil {
		t.Fatalf("GetObjectPreview(ACL filter) failed: %v", err)
	}
	if !strings.Contains(strings.Join(aclLines, "\n"), "entry 10") {
		t.Errorf("unexpected ACL preview:\n%v", aclLines)
	}

	// 5. Missing path returns error.
	if _, err := p.GetObjectPreview(ctx, "/network-instance[name=vrf-cust]/protocols/bgp/group[group-name=NOPE]"); err == nil {
		t.Fatal("expected error for nonexistent BGP group")
	}
}

// TestLiveSRLinux runs end-to-end verification against a live SR Linux node when
// SRL_HUD_LIVE_TEST=1 is set in the environment (skipped during normal offline `go test ./...`).
func TestLiveSRLinux(t *testing.T) {
	if os.Getenv("SRL_HUD_LIVE_TEST") != "1" {
		t.Skip("set SRL_HUD_LIVE_TEST=1 on an SR Linux node to run live gNMI verification")
	}

	p, err := Discover(Config{})
	if err != nil {
		t.Fatalf("live Discover() failed: %v", err)
	}
	defer p.Close()
	t.Logf("Connected via %s", p.BackendName())

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	// 1. ListInterfaces
	ifaces, err := p.ListInterfaces(ctx)
	if err != nil {
		t.Fatalf("live ListInterfaces failed: %v", err)
	}
	t.Logf("ListInterfaces returned %d interfaces", len(ifaces))
	subByName := make(map[string]model.SubinterfaceInfo)
	for _, iface := range ifaces {
		for _, sub := range iface.Subinterfaces {
			subByName[sub.Name] = sub
		}
	}
	for name, wantNI := range map[string]string{
		"ethernet-1/1.0":   "default",
		"ethernet-1/2.0":   "default",
		"system0.0":        "default",
		"ethernet-1/3.100": "vrf-cust",
		"lo0.0":            "vrf-cust",
		"ethernet-1/3.200": "",
		"ethernet-1/4.0":   "",
	} {
		sub, ok := subByName[name]
		if !ok {
			t.Errorf("expected subinterface %s not found in live ListInterfaces", name)
			continue
		}
		if sub.NetworkInstance != wantNI {
			t.Errorf("subinterface %s NetworkInstance = %q, want %q", name, sub.NetworkInstance, wantNI)
		}
		t.Logf("  %s: oper=%s admin=%s mtu=%d v4=%v v6=%v ni=%q", sub.Name, sub.OperState, sub.AdminState, sub.MTU, sub.IPv4Addrs, sub.IPv6Addrs, sub.NetworkInstance)
	}

	// 2. ListRoutingPolicies & GetRoutingPolicy
	pols, err := p.ListRoutingPolicies(ctx)
	if err != nil {
		t.Fatalf("live ListRoutingPolicies failed: %v", err)
	}
	t.Logf("ListRoutingPolicies returned %d policies", len(pols))
	pol, err := p.GetRoutingPolicy(ctx, "IMPORT-SPINE")
	if err != nil {
		t.Fatalf("live GetRoutingPolicy(IMPORT-SPINE) failed: %v", err)
	}
	if pol.DefaultAction != "reject" || len(pol.Statements) != 2 {
		t.Errorf("unexpected live IMPORT-SPINE: %+v", pol)
	}
	t.Logf("  IMPORT-SPINE: default=%s statements=%+v", pol.DefaultAction, pol.Statements)

	// 3. GetPrefixSet
	ps, err := p.GetPrefixSet(ctx, "FABRIC-UNDERLAY")
	if err != nil {
		t.Fatalf("live GetPrefixSet(FABRIC-UNDERLAY) failed: %v", err)
	}
	if len(ps.Prefixes) != 2 {
		t.Errorf("expected 2 prefixes in FABRIC-UNDERLAY, got %+v", ps.Prefixes)
	}
	t.Logf("  FABRIC-UNDERLAY: %+v", ps.Prefixes)

	// 4. QueryLeafRefTargets
	subCands, err := p.QueryLeafRefTargets(ctx, "/interface/subinterface/name")
	if err != nil || len(subCands) == 0 {
		t.Fatalf("live QueryLeafRefTargets(/interface/subinterface/name) failed: len=%d err=%v", len(subCands), err)
	}
	t.Logf("  LeafRef /interface/subinterface/name: %d candidates", len(subCands))

	bgpCands, err := p.QueryLeafRefTargets(ctx, "/network-instance/protocols/bgp/group/group-name")
	if err != nil || len(bgpCands) < 3 {
		t.Fatalf("live QueryLeafRefTargets(bgp group) failed: len=%d cands=%+v err=%v", len(bgpCands), bgpCands, err)
	}
	t.Logf("  LeafRef unscoped /network-instance/protocols/bgp/group/group-name: %d candidates", len(bgpCands))

	// 4b. Scoped QueryLeafRefTargetsScoped: vrf-cust -> ONLY CUST-PEERS, default -> ONLY QUARANTINE & SPINES.
	vrfCustGroups, err := p.QueryLeafRefTargetsScoped(ctx, "/network-instance/protocols/bgp/group/group-name", map[string]string{
		"network-instance": "vrf-cust",
	})
	if err != nil {
		t.Fatalf("live QueryLeafRefTargetsScoped(vrf-cust) failed: %v", err)
	}
	if len(vrfCustGroups) != 1 || vrfCustGroups[0].Value != "CUST-PEERS" {
		t.Fatalf("live vrf-cust scoped groups = %+v, want ONLY [CUST-PEERS]", vrfCustGroups)
	}
	if len(vrfCustGroups[0].PreviewLines) == 0 || vrfCustGroups[0].ConcretePath == "" {
		t.Errorf("live CUST-PEERS missing PreviewLines or ConcretePath: %+v", vrfCustGroups[0])
	}
	t.Logf("  Scoped vrf-cust BGP groups: value=%s path=%s tag=%q\n    %s",
		vrfCustGroups[0].Value, vrfCustGroups[0].ConcretePath, vrfCustGroups[0].Tag,
		strings.Join(vrfCustGroups[0].PreviewLines, "\n    "))

	defGroups, err := p.QueryLeafRefTargetsScoped(ctx, "/network-instance/protocols/bgp/group/group-name", map[string]string{
		"network-instance": "default",
	})
	if err != nil {
		t.Fatalf("live QueryLeafRefTargetsScoped(default) failed: %v", err)
	}
	if len(defGroups) != 2 || defGroups[0].Value != "QUARANTINE" || defGroups[1].Value != "SPINES" {
		t.Fatalf("live default scoped groups = %+v, want ONLY [QUARANTINE, SPINES]", defGroups)
	}
	t.Logf("  Scoped default BGP groups: [%s, %s] (SPINES path=%s, %d preview lines)",
		defGroups[0].Value, defGroups[1].Value, defGroups[1].ConcretePath, len(defGroups[1].PreviewLines))

	// 4c. GetObjectPreview on concrete BGP group and TLS profile.
	bgpPreview, err := p.GetObjectPreview(ctx, "/network-instance[name=vrf-cust]/protocols/bgp/group[group-name=CUST-PEERS]")
	if err != nil || len(bgpPreview) == 0 {
		t.Fatalf("live GetObjectPreview(CUST-PEERS) failed: lines=%v err=%v", bgpPreview, err)
	}
	t.Logf("  GetObjectPreview(CUST-PEERS):\n    %s", strings.Join(bgpPreview, "\n    "))

	tlsPreview, err := p.GetObjectPreview(ctx, "/system/tls/server-profile[name=clab-profile]")
	if err != nil {
		// SR Linux 26.x uses /system/tls/profile[name=clab-profile]; fall back if server-profile is absent.
		tlsPreview, err = p.GetObjectPreview(ctx, "/system/tls/profile[name=clab-profile]")
	}
	if err != nil || len(tlsPreview) == 0 {
		t.Fatalf("live GetObjectPreview(clab-profile) failed: lines=%v err=%v", tlsPreview, err)
	}
	t.Logf("  GetObjectPreview(clab-profile):\n    %s", strings.Join(tlsPreview, "\n    "))

	// 5. GetStateValue
	for _, path := range []string{
		"/interface[name=ethernet-1/1]/oper-state",
		"/interface/ethernet-1/1/admin-state",
		"/interface ethernet-1/1 subinterface 0 ipv4 admin-state",
		"/network-instance/default/protocols/bgp/autonomous-system",
	} {
		val, err := p.GetStateValue(ctx, path)
		if err != nil || val == "" {
			t.Errorf("live GetStateValue(%q) failed: val=%q err=%v", path, val, err)
		} else {
			t.Logf("  GetStateValue(%q) = %q", path, val)
		}
	}

	// 6. Verify TLS Unix socket directly too.
	pTLS, err := Discover(Config{
		SocketPath: "/opt/srlinux/var/run/sr_grpc_server_mgmt",
		UseTLS:     true,
	})
	if err != nil {
		t.Fatalf("live TLS Discover(/opt/srlinux/var/run/sr_grpc_server_mgmt) failed: %v", err)
	}
	defer pTLS.Close()
	ver, err := pTLS.GetStateValue(ctx, "/system/information/version")
	if err != nil || ver == "" {
		t.Fatalf("live TLS GetStateValue(/system/information/version) failed: val=%q err=%v", ver, err)
	}
	t.Logf("  TLS Unix socket verified: /system/information/version = %q", ver)
}

func TestSubinterfaceIndexVsNameLeafRefTargets(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "gnmi.sock")
	mock, cleanup := startMockGNMIUnixServer(t, sock, false, "", "")
	defer cleanup()

	mock.handler = func(ctx context.Context, req *gnmi.GetRequest) (*gnmi.GetResponse, error) {
		if len(req.GetPath()) == 0 || len(req.GetPath()[0].GetElem()) == 0 {
			return &gnmi.GetResponse{}, nil
		}
		first := req.GetPath()[0].GetElem()[0].GetName()
		switch first {
		case "interface":
			return &gnmi.GetResponse{
				Notification: []*gnmi.Notification{
					{
						Update: []*gnmi.Update{
							{
								Path: &gnmi.Path{Elem: []*gnmi.PathElem{{Name: "interface"}}},
								Val: &gnmi.TypedValue{
									Value: &gnmi.TypedValue_JsonIetfVal{
										JsonIetfVal: []byte(`{"interface":[
											{"name":"ethernet-1/1","oper-state":"up","subinterface":[{"index":0,"admin-state":"enable"},{"index":100,"admin-state":"enable"}]},
											{"name":"ethernet-1/2","oper-state":"up","subinterface":[{"index":0,"admin-state":"enable"}]}
										]}`),
									},
								},
							},
						},
					},
				},
			}, nil
		case "tunnel-interface":
			// Simulate state-only leaf "name" missing from CONFIG and present in ALL.
			if req.GetType() == gnmi.GetRequest_CONFIG {
				return &gnmi.GetResponse{
					Notification: []*gnmi.Notification{
						{
							Update: []*gnmi.Update{
								{
									Path: &gnmi.Path{Elem: []*gnmi.PathElem{{Name: "tunnel-interface", Key: map[string]string{"name": "vxlan0"}}, {Name: "vxlan-interface"}}},
									Val: &gnmi.TypedValue{
										Value: &gnmi.TypedValue_JsonIetfVal{
											JsonIetfVal: []byte(`{"vxlan-interface":[{"index":0,"type":"bridged"}]}`),
										},
									},
								},
							},
						},
					},
				}, nil
			}
			return &gnmi.GetResponse{
				Notification: []*gnmi.Notification{
					{
						Update: []*gnmi.Update{
							{
								Path: &gnmi.Path{Elem: []*gnmi.PathElem{{Name: "tunnel-interface", Key: map[string]string{"name": "vxlan0"}}, {Name: "vxlan-interface"}}},
								Val: &gnmi.TypedValue{
									Value: &gnmi.TypedValue_JsonIetfVal{
										JsonIetfVal: []byte(`{"vxlan-interface":[{"index":0,"name":"vxlan0.0","type":"bridged"}]}`),
									},
								},
							},
						},
					},
				},
			}, nil
		default:
			return &gnmi.GetResponse{}, nil
		}
	}

	p, err := Discover(Config{SocketPath: sock})
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}
	defer p.Close()
	ctx := context.Background()

	// 1. /interface/subinterface/index scoped to ethernet-1/1 -> MUST return bare indices "0", "100" (NOT "ethernet-1/1.0").
	idxCands, err := p.QueryLeafRefTargetsScoped(ctx, "/interface/subinterface/index", map[string]string{"interface": "ethernet-1/1"})
	if err != nil {
		t.Fatalf("QueryLeafRefTargetsScoped(/interface/subinterface/index) err: %v", err)
	}
	if len(idxCands) != 2 || idxCands[0].Value != "0" || idxCands[1].Value != "100" {
		t.Fatalf("expected bare subinterface indices [0, 100], got %+v", idxCands)
	}

	// 2. /interface/subinterface/name -> MUST return composite subinterface names ("ethernet-1/1.0", ...).
	nameCands, err := p.QueryLeafRefTargetsScoped(ctx, "/interface/subinterface/name", nil)
	if err != nil {
		t.Fatalf("QueryLeafRefTargetsScoped(/interface/subinterface/name) err: %v", err)
	}
	if len(nameCands) != 3 || nameCands[0].Value != "ethernet-1/1.0" {
		t.Fatalf("expected composite subinterface names starting with ethernet-1/1.0, got %+v", nameCands)
	}

	// 3. /tunnel-interface/vxlan-interface/name -> falls back to ALL when CONFIG omits state-only leaf "name".
	vxlanNameCands, err := p.QueryLeafRefTargetsScoped(ctx, "/tunnel-interface/vxlan-interface/name", nil)
	if err != nil {
		t.Fatalf("QueryLeafRefTargetsScoped(/tunnel-interface/vxlan-interface/name) err: %v", err)
	}
	if len(vxlanNameCands) != 1 || vxlanNameCands[0].Value != "vxlan0.0" {
		t.Fatalf("expected vxlan-interface state name [vxlan0.0], got %+v", vxlanNameCands)
	}

	// 4. stripYANGIdentityPrefix strips module prefixes from identityref keys without mangling IPv6/communities.
	for in, want := range map[string]string{
		"srl_nokia-common:ipv4-unicast": "ipv4-unicast",
		"srl_nokia-ospf-types:ospf-v2":  "ospf-v2",
		"2001:db8::1":                   "2001:db8::1",
		"65000:100":                     "65000:100",
		"ethernet-1/1.0":                "ethernet-1/1.0",
	} {
		if got := stripYANGIdentityPrefix(in); got != want {
			t.Errorf("stripYANGIdentityPrefix(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestRunningModeFiltersUnconfiguredStateInterfacesAndObjects(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "gnmi.sock")
	mock, cleanup := startMockGNMIUnixServer(t, sock, false, "", "")
	defer cleanup()

	mock.handler = func(ctx context.Context, req *gnmi.GetRequest) (*gnmi.GetResponse, error) {
		if len(req.GetPath()) == 0 || len(req.GetPath()[0].GetElem()) == 0 {
			return &gnmi.GetResponse{}, nil
		}
		first := req.GetPath()[0].GetElem()[0].GetName()
		switch first {
		case "interface":
			if req.GetType() == gnmi.GetRequest_CONFIG {
				// Only ethernet-1/1 is actually configured in running config!
				return &gnmi.GetResponse{
					Notification: []*gnmi.Notification{
						{
							Update: []*gnmi.Update{
								{
									Path: &gnmi.Path{Elem: []*gnmi.PathElem{{Name: "interface"}}},
									Val: &gnmi.TypedValue{
										Value: &gnmi.TypedValue_JsonIetfVal{
											JsonIetfVal: []byte(`{"interface":[
												{"name":"ethernet-1/1","admin-state":"enable","subinterface":[{"index":0,"admin-state":"enable"}]}
											]}`),
										},
									},
								},
							},
						},
					},
				}, nil
			}
			// Operational state (ALL) includes unconfigured hardware port ethernet-1/13 too!
			return &gnmi.GetResponse{
				Notification: []*gnmi.Notification{
					{
						Update: []*gnmi.Update{
							{
								Path: &gnmi.Path{Elem: []*gnmi.PathElem{{Name: "interface"}}},
								Val: &gnmi.TypedValue{
									Value: &gnmi.TypedValue_JsonIetfVal{
										JsonIetfVal: []byte(`{"interface":[
											{"name":"ethernet-1/1","oper-state":"up","subinterface":[{"index":0,"oper-state":"up"}]},
											{"name":"ethernet-1/13","oper-state":"down"}
										]}`),
									},
								},
							},
						},
					},
				},
			}, nil
		case "system":
			if req.GetType() == gnmi.GetRequest_CONFIG {
				return &gnmi.GetResponse{}, nil
			}
			return &gnmi.GetResponse{
				Notification: []*gnmi.Notification{
					{
						Update: []*gnmi.Update{
							{
								Path: &gnmi.Path{Elem: []*gnmi.PathElem{{Name: "system"}, {Name: "lldp"}, {Name: "interface"}}},
								Val: &gnmi.TypedValue{
									Value: &gnmi.TypedValue_JsonIetfVal{
										JsonIetfVal: []byte(`{"interface":[{"name":"ethernet-1/13"}]}`),
									},
								},
							},
						},
					},
				},
			}, nil
		default:
			return &gnmi.GetResponse{}, nil
		}
	}

	p, err := Discover(Config{SocketPath: sock})
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}
	defer p.Close()
	ctx := context.Background()

	// 1. running mode on /interface/name -> ONLY configured ethernet-1/1 (NO ethernet-1/13!).
	runCands, err := p.QueryLeafRefTargetsScoped(ctx, "/interface/name", map[string]string{
		model.ScopeKeyDatastore: model.DatastoreRunning,
	})
	if err != nil {
		t.Fatalf("running /interface/name err: %v", err)
	}
	if len(runCands) != 1 || runCands[0].Value != "ethernet-1/1" {
		t.Fatalf("expected running /interface/name to return ONLY [ethernet-1/1], got %+v", runCands)
	}

	// 2. candidate mode on /interface/name -> configured ethernet-1/1 first, then ethernet-1/13 tagged "unconfigured".
	candCands, err := p.QueryLeafRefTargetsScoped(ctx, "/interface/name", map[string]string{
		model.ScopeKeyDatastore: model.DatastoreCandidate,
	})
	if err != nil {
		t.Fatalf("candidate /interface/name err: %v", err)
	}
	if len(candCands) != 2 || candCands[0].Value != "ethernet-1/1" || candCands[1].Value != "ethernet-1/13" || candCands[1].Tag != "unconfigured" {
		t.Fatalf("expected candidate /interface/name [ethernet-1/1, ethernet-1/13(unconfigured)], got %+v", candCands)
	}

	// 3. state mode on /interface/name -> includes all operational ports.
	stateCands, err := p.QueryLeafRefTargetsScoped(ctx, "/interface/name", map[string]string{
		model.ScopeKeyDatastore: model.DatastoreState,
	})
	if err != nil {
		t.Fatalf("state /interface/name err: %v", err)
	}
	if len(stateCands) != 2 {
		t.Fatalf("expected state /interface/name to return 2 operational ports, got %+v", stateCands)
	}

	// 4. Generic YANG list in running mode NEVER falls back to GetRequest_ALL when CONFIG is empty.
	runLLDP, err := p.QueryLeafRefTargetsScoped(ctx, "/system/lldp/interface/name", map[string]string{
		model.ScopeKeyDatastore: model.DatastoreRunning,
	})
	if err != nil {
		t.Fatalf("running /system/lldp/interface/name err: %v", err)
	}
	if len(runLLDP) != 0 {
		t.Fatalf("expected running mode generic query not to leak state-only items, got %+v", runLLDP)
	}

	// 5. Same generic list in state mode DOES return state items.
	stateLLDP, err := p.QueryLeafRefTargetsScoped(ctx, "/system/lldp/interface/name", map[string]string{
		model.ScopeKeyDatastore: model.DatastoreState,
	})
	if err != nil {
		t.Fatalf("state /system/lldp/interface/name err: %v", err)
	}
	if len(stateLLDP) != 1 || stateLLDP[0].Value != "ethernet-1/13" {
		t.Fatalf("expected state mode generic query to return [ethernet-1/13], got %+v", stateLLDP)
	}
}

func TestNormalizeCapabilityModelName(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"urn:nokia.com:srlinux:interfaces:interfaces:srl_nokia-interfaces", "srl_nokia-interfaces"},
		{"urn:nokia.com:srlinux:aaa:aaa:srl_nokia-aaa", "srl_nokia-aaa"},
		{"urn:ietf:params:xml:ns:yang:ietf-yang-library:ietf-yang-library", "ietf-yang-library"},
		{"openconfig-interfaces", "openconfig-interfaces"},
		{"srl_nokia-bgp@2026-07-31", "srl_nokia-bgp"},
		{"", ""},
	}
	for _, tc := range cases {
		if got := normalizeCapabilityModelName(tc.in); got != tc.want {
			t.Errorf("normalizeCapabilityModelName(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestGetConfiguredChildren(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "gnmi.sock")
	mock, cleanup := startMockGNMIUnixServer(t, sock, false, "", "")
	defer cleanup()

	mock.handler = func(ctx context.Context, req *gnmi.GetRequest) (*gnmi.GetResponse, error) {
		if len(req.GetPath()) == 0 || len(req.GetPath()[0].GetElem()) == 0 {
			return &gnmi.GetResponse{
				Notification: []*gnmi.Notification{
					{
						Update: []*gnmi.Update{
							{
								Path: &gnmi.Path{},
								Val: &gnmi.TypedValue{
									Value: &gnmi.TypedValue_JsonIetfVal{
										JsonIetfVal: []byte(`{
											"_preamble": {"header": {}},
											"srl_nokia-interfaces:interface": [{"name": "ethernet-1/1"}],
											"srl_nokia-network-instance:network-instance": [{"name": "default"}],
											"srl_nokia-bfd:bfd": {},
											"srl_nokia-qos:qos": []
										}`),
									},
								},
							},
						},
					},
				},
			}, nil
		}
		first := req.GetPath()[0].GetElem()[0]
		switch first.GetName() {
		case "interface":
			return &gnmi.GetResponse{
				Notification: []*gnmi.Notification{
					{
						Update: []*gnmi.Update{
							{
								Path: req.GetPath()[0],
								Val: &gnmi.TypedValue{
									Value: &gnmi.TypedValue_JsonIetfVal{
										JsonIetfVal: []byte(`{
											"srl_nokia-interfaces:interface": [{
												"name": "ethernet-1/1",
												"admin-state": "enable",
												"description": "Uplink",
												"subinterface": [{"index": 0}],
												"sflow": {}
											}]
										}`),
									},
								},
							},
						},
					},
				},
			}, nil
		case "network-instance":
			// Real SR Linux keyed gNMI Get omits top-level "name" and embeds child list "interface" whose items only have "name".
			return &gnmi.GetResponse{
				Notification: []*gnmi.Notification{
					{
						Update: []*gnmi.Update{
							{
								Path: req.GetPath()[0],
								Val: &gnmi.TypedValue{
									Value: &gnmi.TypedValue_JsonIetfVal{
										JsonIetfVal: []byte(`{
											"type": "srl_nokia-network-instance:default",
											"description": "Default underlay routing instance",
											"interface": [{"name": "ethernet-1/1.0"}, {"name": "system0.0"}],
											"protocols": {"srl_nokia-bgp:bgp": {"autonomous-system": 65001}}
										}`),
									},
								},
							},
						},
					},
				},
			}, nil
		default:
			return nil, status.Error(codes.NotFound, "not found")
		}
	}

	p, err := Discover(Config{SocketPath: sock})
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}
	defer p.Close()

	ctx := context.Background()

	rootSet, err := p.GetConfiguredChildren(ctx, "/")
	if err != nil {
		t.Fatalf("GetConfiguredChildren(/) err: %v", err)
	}
	if !rootSet["interface"] || !rootSet["network-instance"] || !rootSet["bfd"] {
		t.Fatalf("expected interface, network-instance, and presence container bfd to be configured, got %+v", rootSet)
	}
	if rootSet["qos"] || rootSet["_preamble"] || rootSet["acl"] {
		t.Fatalf("expected empty list qos, _preamble, and absent acl not to be marked configured, got %+v", rootSet)
	}

	ifSet, err := p.GetConfiguredChildren(ctx, "/interface[name=ethernet-1/1]")
	if err != nil {
		t.Fatalf("GetConfiguredChildren(/interface[name=ethernet-1/1]) err: %v", err)
	}
	if !ifSet["admin-state"] || !ifSet["description"] || !ifSet["subinterface"] || !ifSet["sflow"] {
		t.Fatalf("expected configured interface children, got %+v", ifSet)
	}
	if ifSet["mtu"] || ifSet["lag"] {
		t.Fatalf("expected unconfigured mtu/lag not to be set, got %+v", ifSet)
	}

	// Real SR Linux /network-instance[name=default] omits top-level "name" and contains child list "interface" with "name".
	niSet, err := p.GetConfiguredChildren(ctx, "/network-instance[name=default]")
	if err != nil {
		t.Fatalf("GetConfiguredChildren(/network-instance[name=default]) err: %v", err)
	}
	for _, want := range []string{"name", "type", "description", "interface", "protocols"} {
		if !niSet[want] {
			t.Fatalf("expected %q to be marked configured on /network-instance[name=default], got %+v", want, niSet)
		}
	}
	if niSet["static-routes"] || niSet["bridge-table"] {
		t.Fatalf("expected unconfigured static-routes/bridge-table not to be set, got %+v", niSet)
	}

	// Missing container returns empty set with nil error.
	emptySet, err := p.GetConfiguredChildren(ctx, "/tunnel-interface[name=vxlan99]")
	if err != nil {
		t.Fatalf("expected NotFound to return empty map without error, got %v", err)
	}
	if len(emptySet) != 0 {
		t.Fatalf("expected empty map for absent path, got %+v", emptySet)
	}
}


