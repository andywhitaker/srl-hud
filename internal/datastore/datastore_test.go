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

	getCalls atomic.Int32
	mu       sync.Mutex
	handler  func(ctx context.Context, req *gnmi.GetRequest) (*gnmi.GetResponse, error)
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
											"group": []any{
												map[string]any{"group-name": "SPINES", "description": "Underlay spine eBGP peers", "peer-as": 65000},
												map[string]any{"group-name": "QUARANTINE", "description": "Quarantined peers", "peer-as": 65099},
											},
										},
									},
								},
								map[string]any{
									"name": "vrf-cust",
									"protocols": map[string]any{
										"srl_nokia-bgp:bgp": map[string]any{
											"group": []any{
												map[string]any{"group-name": "CUST-PEERS", "description": "Customer A CE peers", "peer-as": 65100},
											},
										},
									},
								},
							},
						}),
					},
				},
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
	t.Logf("  LeafRef /network-instance/protocols/bgp/group/group-name: %+v", bgpCands)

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
