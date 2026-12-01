package schema

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"srl-hud/internal/model"
)

// writeTestFixtures populates dir with a self-contained set of SR Linux-like YANG 1.1
// modules covering imports across subdirs, augments, choice/case flattening, enums,
// unions (with enum + leafref), ranges, lengths, patterns, defaults, units, mandatory,
// presence, must, when, config false inheritance, multi-key lists, absolute & relative
// leafrefs, predicate leafrefs with nested "/", semantic SR Linux reference typedefs,
// and a colliding srl_nokia-tools-* module that must be ignored.
func writeTestFixtures(t *testing.T, root string) []string {
	t.Helper()

	files := map[string]string{
		"srl_nokia/models/common/test-common.yang": `module test-common {
  yang-version 1.1;
  namespace "urn:test:common";
  prefix tcomm;

  typedef ip-prefix {
    type string {
      length "3..43";
      pattern '[0-9a-fA-F:\.]+/[0-9]+';
    }
    description "IPv4 or IPv6 CIDR prefix";
  }

  typedef subinterface-all {
    type string {
      length "5..26";
    }
    description "Reference to any subinterface";
  }

  typedef interface-all {
    type string {
      length "3..21";
    }
    description "Base interface name";
  }

  typedef admin-state {
    type enumeration {
      enum enable { value 1; }
      enum disable { value 2; }
    }
    default "enable";
  }

  typedef policy-ref {
    type leafref {
      path "/trpol:routing-policy/trpol:policy/trpol:name";
    }
  }
}
`,
		"srl_nokia/models/interfaces/test-interfaces.yang": `module test-interfaces {
  yang-version 1.1;
  namespace "urn:test:interfaces";
  prefix tif;

  import test-common {
    prefix tcomm;
  }

  list interface {
    key "name";
    description "The list of named interfaces on the device";

    leaf name {
      type tcomm:interface-all;
      description "Interface name";
    }
    leaf description {
      type string {
        length "1..255";
      }
      description "User-configured description of the interface";
    }
    leaf admin-state {
      type tcomm:admin-state;
      description "Configurable state of the interface";
    }
    leaf mtu {
      type uint16 {
        range "1280..9412";
      }
      units "bytes";
      default "9232";
      description "Maximum transmission unit";
    }
    leaf oper-state {
      config false;
      type enumeration {
        enum up;
        enum down;
      }
      description "Operational state of the interface";
    }
    container statistics {
      config false;
      description "Interface packet counters";
      leaf in-octets {
        type uint64;
        units "octets";
        description "Total received octets";
      }
    }

    list subinterface {
      key "index";
      description "Logical subinterfaces";

      leaf index {
        type uint32 {
          range "0..9999";
        }
        description "Subinterface index";
      }
      leaf name {
        config false;
        type string;
        description "System assigned subinterface name";
      }
      container ipv4 {
        presence "Enable IPv4 on this subinterface";
        description "IPv4 configuration";
        list address {
          key "ip-prefix";
          description "IPv4 addresses";
          leaf ip-prefix {
            type tcomm:ip-prefix;
            description "IPv4 address and prefix length in CIDR notation";
            must "not(starts-with(.,'127.'))";
          }
        }
      }
    }
  }
}
`,
		"srl_nokia/models/interfaces/srl_nokia-tools-interfaces.yang": `module srl_nokia-tools-interfaces {
  yang-version 1.1;
  namespace "urn:test:tools-interfaces";
  prefix ttools-if;

  list interface {
    key "name";
    description "TOOLS ONLY - MUST NOT OVERWRITE CONFIG TREE";
    leaf name {
      type string;
    }
    leaf clear-stats {
      type empty;
    }
  }
}
`,
		"srl_nokia/models/routing-policy/test-routing-policy.yang": `module test-routing-policy {
  yang-version 1.1;
  namespace "urn:test:rpol";
  prefix trpol;

  import test-common {
    prefix tcomm;
  }

  container routing-policy {
    description "Top-level routing policy container";

    list prefix-set {
      key "name";
      description "Prefix set definitions";
      leaf name {
        type string;
        description "Prefix set name";
      }
      list prefix {
        key "ip-prefix mask-length-range";
        description "Prefix entries";
        leaf ip-prefix {
          type tcomm:ip-prefix;
        }
        leaf mask-length-range {
          type string;
        }
      }
    }

    list policy {
      key "name";
      description "Routing policies";
      leaf name {
        type string;
        description "Policy name";
      }
      list statement {
        key "name";
        description "Ordered policy statements";
        leaf name {
          type string;
        }
        container match {
          description "Match criteria";
          container prefix {
            description "Prefix match";
            leaf prefix-set {
              type leafref {
                path "/trpol:routing-policy/trpol:prefix-set/trpol:name";
              }
              description "Reference to a prefix-set";
            }
          }
        }
      }
    }
  }
}
`,
		"srl_nokia/models/network-instance/test-network-instance.yang": `module test-network-instance {
  yang-version 1.1;
  namespace "urn:test:ni";
  prefix tni;

  import test-interfaces {
    prefix tif;
  }
  import test-common {
    prefix tcomm;
  }

  typedef network-instance-subintf-name {
    type string {
      length "1..255";
    }
    description "Reference to a subinterface";
  }

  identity ni-type {
    description "Base identity for network-instance type";
  }
  identity default {
    base ni-type;
  }
  identity ip-vrf {
    base ni-type;
  }

  list network-instance {
    key "name";
    description "Network instances";

    leaf name {
      type string;
      description "Network instance name";
    }
    leaf type {
      type identityref {
        base ni-type;
      }
      default "default";
      description "Type of network instance";
    }
    list interface {
      key "name";
      description "Bound subinterfaces";
      leaf name {
        type network-instance-subintf-name;
        description "Name of the subinterface bound to this network-instance";
      }
      container interface-ref {
        description "Explicit interface reference";
        leaf interface {
          type leafref {
            path "/tif:interface/tif:name";
          }
        }
        leaf subinterface {
          type leafref {
            path "/tif:interface[tif:name=current()/../interface]/tif:subinterface/tif:index";
          }
        }
      }
    }
    container protocols {
      description "Routing protocols";
    }
  }
}
`,
		"srl_nokia/models/network-instance/test-bgp.yang": `module test-bgp {
  yang-version 1.1;
  namespace "urn:test:bgp";
  prefix tbgp;

  import test-network-instance {
    prefix tni;
  }
  import test-routing-policy {
    prefix trpol;
  }
  import test-common {
    prefix tcomm;
  }

  augment "/tni:network-instance/tni:protocols" {
    container bgp {
      presence "Enable BGP";
      when "../../tni:type != 'tni:mac-vrf'";
      description "BGP protocol configuration";

      list group {
        key "group-name";
        description "BGP peer groups";
        leaf group-name {
          type string;
          description "Peer group name";
        }
        leaf-list import-policy {
          type leafref {
            path "/trpol:routing-policy/trpol:policy/trpol:name";
          }
          description "Import routing policy";
        }
        leaf-list export-policy {
          type union {
            type leafref {
              path "/trpol:routing-policy/trpol:policy/trpol:name";
            }
            type enumeration {
              enum reject-all;
              enum accept-all;
            }
          }
          description "Export routing policy or built-in action";
        }
      }

      list neighbor {
        key "peer-address";
        description "BGP neighbors";
        leaf peer-address {
          type string;
        }
        leaf peer-group {
          type leafref {
            path "../../group/group-name";
          }
          mandatory true;
          description "Reference to the peer-group template";
        }
        choice session-source {
          case by-subinterface {
            leaf source-subinterface {
              type tcomm:subinterface-all;
              description "Source subinterface";
            }
          }
          case by-address {
            leaf local-address {
              type string;
              description "Local IP address";
            }
          }
        }
      }
    }
  }
}
`,
		"ietf/ietf-system.yang": `module ietf-system {
  yang-version 1.1;
  namespace "urn:ietf:params:xml:ns:yang:ietf-system";
  prefix sys;

  container system {
    description "IETF system - should not collide with primary models";
    leaf hostname {
      type string;
    }
  }
}
`,
	}

	for rel, content := range files {
		full := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", full, err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatalf("write %s: %v", full, err)
		}
	}

	return []string{
		filepath.Join(root, "srl_nokia", "models"),
		filepath.Join(root, "ietf"),
		filepath.Join(root, "does-not-exist"),
	}
}

func TestResolveLeafRefPath(t *testing.T) {
	tests := []struct {
		name     string
		nodePath string
		rawPath  string
		want     string
	}{
		{
			name:     "absolute with module prefixes",
			nodePath: "/network-instance/protocols/bgp/group/import-policy",
			rawPath:  "/srl-rpol:routing-policy/srl-rpol:policy/srl-rpol:name",
			want:     "/routing-policy/policy/name",
		},
		{
			name:     "absolute with predicate containing nested slashes",
			nodePath: "/network-instance/interface/interface-ref/subinterface",
			rawPath:  "/srl_nokia-if:interface[srl_nokia-if:name=current()/../interface]/srl_nokia-if:subinterface/srl_nokia-if:index",
			want:     "/interface/subinterface/index",
		},
		{
			name:     "relative two levels up",
			nodePath: "/network-instance/protocols/bgp/neighbor/peer-group",
			rawPath:  "../../group/group-name",
			want:     "/network-instance/protocols/bgp/group/group-name",
		},
		{
			name:     "relative four levels up",
			nodePath: "/network-instance/protocols/bgp/dynamic-neighbors/accept/match/peer-group",
			rawPath:  "../../../../group/group-name",
			want:     "/network-instance/protocols/bgp/group/group-name",
		},
		{
			name:     "relative with predicate and quotes",
			nodePath: "/network-instance/protocols/isis/instance/interface/name",
			rawPath:  "../../../../../srl_nokia-netinst:interface[name='eth1/1.0']/srl_nokia-netinst:name",
			want:     "/network-instance/interface/name",
		},
		{
			name:     "multiline whitespace in raw path",
			nodePath: "/routing-policy/policy/statement/match/prefix/prefix-set",
			rawPath:  "  /srl_rpol:routing-policy/\n\t  srl_rpol:prefix-set/name  ",
			want:     "/routing-policy/prefix-set/name",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := resolveLeafRefPath(tc.nodePath, tc.rawPath)
			if got != tc.want {
				t.Errorf("resolveLeafRefPath(%q, %q) = %q, want %q", tc.nodePath, tc.rawPath, got, tc.want)
			}
		})
	}
}

func TestLoadOrBuildAndMetadata(t *testing.T) {
	tmp := t.TempDir()
	modelDirs := writeTestFixtures(t, tmp)
	cachePath := filepath.Join(tmp, "cache", "schema.gob")

	idx, err := LoadOrBuild(Options{
		ModelDirs: modelDirs,
		CachePath: cachePath,
	})
	if err != nil {
		t.Fatalf("LoadOrBuild failed: %v", err)
	}

	// Verify cache file was written.
	if _, err := os.Stat(cachePath); err != nil {
		t.Fatalf("expected cache file %s to exist: %v", cachePath, err)
	}

	stats := idx.Stats()
	if stats.TotalNodes == 0 || stats.Modules == 0 || stats.Lists == 0 || stats.Leaves == 0 || stats.LeafRefs == 0 {
		t.Fatalf("unexpected zero stat in %+v", stats)
	}

	// Verify srl_nokia-tools-interfaces was NOT indexed over /interface.
	if _, ok := idx.Lookup("/interface/clear-stats"); ok {
		t.Errorf("srl_nokia-tools-interfaces leaked /interface/clear-stats into primary index")
	}

	// Verify ietf-system did NOT pollute primary index when primary models exist.
	if _, ok := idx.Lookup("/system/hostname"); ok {
		t.Errorf("ietf-system leaked /system/hostname into primary index")
	}

	// Verify root children.
	roots := idx.Children("/")
	var rootPaths []string
	for _, r := range roots {
		rootPaths = append(rootPaths, r.Path)
	}
	for _, want := range []string{"/interface", "/network-instance", "/routing-policy"} {
		if !slices.Contains(rootPaths, want) {
			t.Errorf("Children(\"/\") = %v, missing %s", rootPaths, want)
		}
	}

	// Verify /interface/description & prefixed lookup normalization.
	desc, ok := idx.Lookup("/srl_nokia-interfaces:interface/description")
	if !ok {
		t.Fatalf("Lookup(/interface/description) failed")
	}
	if desc.Kind != model.NodeKindLeaf || !desc.Config || !strings.Contains(desc.Range, "1..255") {
		t.Errorf("unexpected /interface/description: %+v", desc)
	}

	// Verify range, units, default on /interface/mtu.
	mtu, ok := idx.Lookup("/interface/mtu")
	if !ok {
		t.Fatalf("Lookup(/interface/mtu) failed")
	}
	if mtu.Units != "bytes" || mtu.Default != "9232" || mtu.Range != "1280..9412" {
		t.Errorf("unexpected /interface/mtu: units=%q default=%q range=%q", mtu.Units, mtu.Default, mtu.Range)
	}

	// Verify typedef default & enums on /interface/admin-state.
	admin, ok := idx.Lookup("/interface/admin-state")
	if !ok {
		t.Fatalf("Lookup(/interface/admin-state) failed")
	}
	if admin.Default != "enable" || !slices.Equal(admin.Enums, []string{"enable", "disable"}) {
		t.Errorf("unexpected /interface/admin-state: default=%q enums=%v", admin.Default, admin.Enums)
	}

	// Verify config false inheritance under /interface/statistics/in-octets.
	inOctets, ok := idx.Lookup("/interface/statistics/in-octets")
	if !ok {
		t.Fatalf("Lookup(/interface/statistics/in-octets) failed")
	}
	if inOctets.Config {
		t.Errorf("expected /interface/statistics/in-octets Config=false (inherited from container)")
	}
	if inOctets.Units != "octets" {
		t.Errorf("expected units=octets, got %q", inOctets.Units)
	}

	// Verify presence container and must + patterns on /interface/subinterface/ipv4/address/ip-prefix.
	ipv4, ok := idx.Lookup("/interface/subinterface/ipv4")
	if !ok || ipv4.Presence == "" {
		t.Fatalf("expected presence container at /interface/subinterface/ipv4, got %+v (ok=%v)", ipv4, ok)
	}
	ipPrefix, ok := idx.Lookup("/interface/subinterface/ipv4/address/ip-prefix")
	if !ok {
		t.Fatalf("Lookup(/interface/subinterface/ipv4/address/ip-prefix) failed")
	}
	if len(ipPrefix.Patterns) == 0 || len(ipPrefix.Must) == 0 {
		t.Errorf("expected pattern and must on ip-prefix, got patterns=%v must=%v", ipPrefix.Patterns, ipPrefix.Must)
	}

	// Verify multi-key list on /routing-policy/prefix-set/prefix.
	pfxList, ok := idx.Lookup("/routing-policy/prefix-set/prefix")
	if !ok || !slices.Equal(pfxList.Keys, []string{"ip-prefix", "mask-length-range"}) {
		t.Errorf("expected multi-key list [ip-prefix mask-length-range], got %+v", pfxList)
	}

	// Verify augment module attribution, presence, and when on /network-instance/protocols/bgp.
	bgp, ok := idx.Lookup("/network-instance/protocols/bgp")
	if !ok {
		t.Fatalf("Lookup(/network-instance/protocols/bgp) failed")
	}
	if bgp.Module != "test-bgp" || bgp.Presence == "" || len(bgp.When) == 0 {
		t.Errorf("unexpected bgp node: module=%q presence=%q when=%v", bgp.Module, bgp.Presence, bgp.When)
	}

	// Verify choice/case flattening under /network-instance/protocols/bgp/neighbor.
	srcSubif, ok := idx.Lookup("/network-instance/protocols/bgp/neighbor/source-subinterface")
	if !ok {
		t.Fatalf("expected choice/case flattened leaf /network-instance/protocols/bgp/neighbor/source-subinterface")
	}
	if srcSubif.LeafRefTarget != "/interface/subinterface/name" {
		t.Errorf("expected semantic leafref /interface/subinterface/name on source-subinterface, got %q", srcSubif.LeafRefTarget)
	}
	if _, ok := idx.Lookup("/network-instance/protocols/bgp/neighbor/local-address"); !ok {
		t.Errorf("expected choice/case flattened leaf /network-instance/protocols/bgp/neighbor/local-address")
	}

	// Verify leafref resolutions:
	leafRefCases := []struct {
		path   string
		target string
	}{
		{"/network-instance/interface/name", "/interface/subinterface/name"},
		{"/network-instance/interface/interface-ref/interface", "/interface/name"},
		{"/network-instance/interface/interface-ref/subinterface", "/interface/subinterface/index"},
		{"/network-instance/protocols/bgp/group/import-policy", "/routing-policy/policy/name"},
		{"/network-instance/protocols/bgp/group/export-policy", "/routing-policy/policy/name"},
		{"/network-instance/protocols/bgp/neighbor/peer-group", "/network-instance/protocols/bgp/group/group-name"},
		{"/routing-policy/policy/statement/match/prefix/prefix-set", "/routing-policy/prefix-set/name"},
	}
	for _, tc := range leafRefCases {
		node, ok := idx.Lookup(tc.path)
		if !ok {
			t.Fatalf("Lookup(%s) failed", tc.path)
		}
		if node.LeafRefTarget != tc.target {
			t.Errorf("%s: LeafRefTarget = %q, want %q (raw=%q)", tc.path, node.LeafRefTarget, tc.target, node.LeafRefRawPath)
		}
		resolved, ok := idx.ResolveLeafRef(node)
		if !ok || resolved.Path != tc.target {
			t.Errorf("%s: ResolveLeafRef = (%v, %v), want target %s", tc.path, resolved, ok, tc.target)
		}
	}

	// Verify /interface/name does NOT self-reference.
	ifName, ok := idx.Lookup("/interface/name")
	if !ok || ifName.LeafRefTarget != "" {
		t.Errorf("/interface/name should not self-reference, got LeafRefTarget=%q", ifName.LeafRefTarget)
	}

	// Verify union export-policy preserved both leafref AND enum values.
	expPol, _ := idx.Lookup("/network-instance/protocols/bgp/group/export-policy")
	if !slices.Equal(expPol.Enums, []string{"reject-all", "accept-all"}) {
		t.Errorf("expected union enums [reject-all accept-all] on export-policy, got %v", expPol.Enums)
	}

	// Verify mandatory on peer-group.
	pg, _ := idx.Lookup("/network-instance/protocols/bgp/neighbor/peer-group")
	if !pg.Mandatory {
		t.Errorf("expected mandatory=true on peer-group")
	}

	// Verify warm cache load returns identical data and is fast.
	warm, err := LoadOrBuild(Options{
		ModelDirs: modelDirs,
		CachePath: cachePath,
	})
	if err != nil {
		t.Fatalf("warm LoadOrBuild failed: %v", err)
	}
	if warm.Stats().TotalNodes != idx.Stats().TotalNodes {
		t.Errorf("warm TotalNodes=%d != cold TotalNodes=%d", warm.Stats().TotalNodes, idx.Stats().TotalNodes)
	}
	if warmNode, ok := warm.Lookup("/network-instance/protocols/bgp/neighbor/peer-group"); !ok || warmNode.LeafRefTarget != "/network-instance/protocols/bgp/group/group-name" {
		t.Errorf("warm cache lost leafref target: %+v", warmNode)
	}

	// Verify fingerprint invalidation when a YANG file changes.
	targetFile := filepath.Join(tmp, "srl_nokia", "models", "interfaces", "test-interfaces.yang")
	rawBytes, err := os.ReadFile(targetFile)
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}
	updated := strings.Replace(string(rawBytes), "User-configured description of the interface", "Updated description after edit", 1)
	if err := os.WriteFile(targetFile, []byte(updated), 0o644); err != nil {
		t.Fatalf("rewrite fixture: %v", err)
	}
	// Bump mtime explicitly in case filesystem has coarse mtime granularity.
	future := time.Now().Add(2 * time.Second)
	_ = os.Chtimes(targetFile, future, future)

	rebuilt, err := LoadOrBuild(Options{
		ModelDirs: modelDirs,
		CachePath: cachePath,
	})
	if err != nil {
		t.Fatalf("rebuilt LoadOrBuild failed: %v", err)
	}
	descAfter, ok := rebuilt.Lookup("/interface/description")
	if !ok || descAfter.Description != "Updated description after edit" {
		t.Errorf("cache was not invalidated after file change; description=%q", descAfter.Description)
	}

	// Verify ForceRebuild works cleanly.
	forced, err := LoadOrBuild(Options{
		ModelDirs:    modelDirs,
		CachePath:    cachePath,
		ForceRebuild: true,
	})
	if err != nil {
		t.Fatalf("ForceRebuild failed: %v", err)
	}
	if forced.Stats().TotalNodes != rebuilt.Stats().TotalNodes {
		t.Errorf("ForceRebuild TotalNodes=%d != %d", forced.Stats().TotalNodes, rebuilt.Stats().TotalNodes)
	}
}

func TestReadOnlyCacheFallbackAndConcurrency(t *testing.T) {
	tmp := t.TempDir()
	modelDirs := writeTestFixtures(t, tmp)

	// Point CachePath under a file (not a directory) so cache write fails gracefully.
	blocker := filepath.Join(tmp, "not-a-dir")
	if err := os.WriteFile(blocker, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	idx, err := LoadOrBuild(Options{
		ModelDirs: modelDirs,
		CachePath: filepath.Join(blocker, "schema.gob"),
	})
	if err != nil {
		t.Fatalf("LoadOrBuild should succeed when cache path is unwritable: %v", err)
	}

	// Concurrent read stress test for -race.
	var wg sync.WaitGroup
	paths := []string{
		"/interface/description",
		"/network-instance/interface/name",
		"/network-instance/protocols/bgp/group/import-policy",
		"/network-instance/protocols/bgp/neighbor/peer-group",
		"/routing-policy/policy/statement/match/prefix/prefix-set",
	}
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 50 {
				_ = idx.Stats()
				_ = idx.Children("/")
				_ = idx.Children("/network-instance/protocols/bgp")
				for _, p := range paths {
					if n, ok := idx.Lookup(p); ok {
						_, _ = idx.ResolveLeafRef(n)
					}
				}
			}
		}()
	}
	wg.Wait()
}

func TestDefaults(t *testing.T) {
	dirs := DefaultModelDirs()
	want := []string{
		"/opt/srlinux/models/srl_nokia/models",
		"/opt/srlinux/models/ietf",
		"/opt/srlinux/models/iana",
		"/etc/opt/srlinux/models",
	}
	if !slices.Equal(dirs, want) {
		t.Errorf("DefaultModelDirs() = %v, want %v", dirs, want)
	}

	cachePath := DefaultCachePath()
	if !strings.HasSuffix(cachePath, filepath.Join("srl-hud", "schema.gob")) {
		t.Errorf("DefaultCachePath() = %q, expected suffix srl-hud/schema.gob", cachePath)
	}

	// Missing directories only should return a clear error (not panic).
	if _, err := LoadOrBuild(Options{ModelDirs: []string{"/nonexistent/srl-hud-test-dir"}}); err == nil {
		t.Errorf("expected error when no .yang files exist")
	}
}

// TestLiveSRLinuxModels validates the schema indexer against a real SR Linux model
// tree when present on-box (/opt/srlinux/models) or via SRL_MODELS_DIR.
func TestLiveSRLinuxModels(t *testing.T) {
	var dirs []string
	if envDir := os.Getenv("SRL_MODELS_DIR"); envDir != "" {
		dirs = []string{
			filepath.Join(envDir, "srl_nokia", "models"),
			filepath.Join(envDir, "ietf"),
			filepath.Join(envDir, "iana"),
		}
	} else if _, err := os.Stat("/opt/srlinux/models/srl_nokia/models"); err == nil {
		dirs = DefaultModelDirs()
	} else {
		t.Skip("real SR Linux YANG models not present; set SRL_MODELS_DIR to run live verification")
	}

	cachePath := filepath.Join(t.TempDir(), "srl-live-schema.gob")

	coldIdx, err := LoadOrBuild(Options{
		ModelDirs: dirs,
		CachePath: cachePath,
	})
	if err != nil {
		t.Fatalf("cold LoadOrBuild on real SR Linux models failed: %v", err)
	}
	coldStats := coldIdx.Stats()
	t.Logf("COLD build: nodes=%d modules=%d lists=%d leaves=%d leafrefs=%d warnings=%d duration=%v",
		coldStats.TotalNodes, coldStats.Modules, coldStats.Lists, coldStats.Leaves, coldStats.LeafRefs, coldStats.Warnings, coldStats.LoadDuration)

	warmIdx, err := LoadOrBuild(Options{
		ModelDirs: dirs,
		CachePath: cachePath,
	})
	if err != nil {
		t.Fatalf("warm LoadOrBuild on real SR Linux models failed: %v", err)
	}
	warmStats := warmIdx.Stats()
	t.Logf("WARM cache load: nodes=%d duration=%v", warmStats.TotalNodes, warmStats.LoadDuration)

	if warmStats.TotalNodes != coldStats.TotalNodes {
		t.Errorf("warm TotalNodes=%d != cold TotalNodes=%d", warmStats.TotalNodes, coldStats.TotalNodes)
	}

	// Verify required real SR Linux 26.7.2 paths and leafref targets.
	requiredLookups := []string{
		"/interface/description",
		"/interface/subinterface/ipv4/address/ip-prefix",
		"/network-instance/interface/name",
		"/network-instance/protocols/bgp/group/import-policy",
		"/network-instance/protocols/bgp/group/export-policy",
		"/network-instance/protocols/bgp/neighbor/peer-group",
		"/routing-policy/policy/statement/match/prefix/prefix-set",
	}
	for _, p := range requiredLookups {
		n, ok := warmIdx.Lookup(p)
		if !ok {
			t.Errorf("missing required SR Linux path %s", p)
			continue
		}
		t.Logf("LOOKUP %s -> kind=%s module=%s type=%q config=%v mandatory=%v leafref=%q (raw=%q)",
			n.Path, n.Kind, n.Module, n.DataType, n.Config, n.Mandatory, n.LeafRefTarget, n.LeafRefRawPath)
	}

	requiredLeafRefs := map[string]string{
		"/network-instance/interface/name":                         "/interface/subinterface/name",
		"/network-instance/interface/interface-ref/interface":      "/interface/name",
		"/network-instance/interface/interface-ref/subinterface":   "/interface/subinterface/index",
		"/network-instance/protocols/bgp/group/import-policy":      "/routing-policy/policy/name",
		"/network-instance/protocols/bgp/group/export-policy":      "/routing-policy/policy/name",
		"/network-instance/protocols/bgp/neighbor/peer-group":      "/network-instance/protocols/bgp/group/group-name",
		"/routing-policy/policy/statement/match/prefix/prefix-set": "/routing-policy/prefix-set/name",
	}
	for p, wantTarget := range requiredLeafRefs {
		n, ok := warmIdx.Lookup(p)
		if !ok {
			t.Errorf("missing leafref source %s", p)
			continue
		}
		if n.LeafRefTarget != wantTarget {
			t.Errorf("%s: LeafRefTarget = %q, want %q (raw=%q)", p, n.LeafRefTarget, wantTarget, n.LeafRefRawPath)
		}
		targetNode, ok := warmIdx.ResolveLeafRef(n)
		if !ok || targetNode.Path != wantTarget {
			t.Errorf("%s: ResolveLeafRef = (%v, %v), want %s", p, targetNode, ok, wantTarget)
		}
	}
}

func TestIndexSearch(t *testing.T) {
	idx := &Index{
		nodes: map[string]*model.SchemaNode{
			"/interface/admin-state": {
				Path: "/interface/admin-state", Name: "admin-state", Kind: model.NodeKindLeaf, Config: true,
				Description: "Configurable administrative state of the interface",
			},
			"/network-instance/protocols/bgp/graceful-restart": {
				Path: "/network-instance/protocols/bgp/graceful-restart", Name: "graceful-restart", Kind: model.NodeKindContainer, Config: true,
				Description: "BGP graceful restart parameters",
			},
			"/system/lldp/hold-multiplier": {
				Path: "/system/lldp/hold-multiplier", Name: "hold-multiplier", Kind: model.NodeKindLeaf, Config: true,
				Description: "LLDP TTL multiplier",
			},
		},
		rootChildren: []string{"/interface/admin-state"},
	}

	res := idx.Search("graceful", 10)
	if len(res) != 1 || res[0].Path != "/network-instance/protocols/bgp/graceful-restart" {
		t.Fatalf("Search(graceful) = %+v, want graceful-restart", res)
	}
	res = idx.Search("lldp hold", 10)
	if len(res) != 1 || res[0].Path != "/system/lldp/hold-multiplier" {
		t.Fatalf("Search(lldp hold) = %+v, want hold-multiplier", res)
	}
	res = idx.Search("grcfl", 10) // subsequence fuzzy match
	if len(res) == 0 || res[0].Name != "graceful-restart" {
		t.Fatalf("Search(grcfl) fuzzy match = %+v", res)
	}
}

func TestIdentityRefAndBooleanValueExtraction(t *testing.T) {
	dir := t.TempDir()
	typesYANG := `module test-types {
  yang-version 1.1;
  namespace "urn:test:types";
  prefix tt;
  identity proto-version;
  identity v2 { base proto-version; }
  identity v3 { base proto-version; }
}`
	mainYANG := `module test-main {
  yang-version 1.1;
  namespace "urn:test:main";
  prefix tm;
  import test-types { prefix tt; }
  container proto {
    leaf version {
      type identityref { base tt:proto-version; }
    }
    leaf passive {
      type boolean;
      default "false";
    }
  }
}`
	if err := os.WriteFile(filepath.Join(dir, "test-types.yang"), []byte(typesYANG), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "test-main.yang"), []byte(mainYANG), 0o644); err != nil {
		t.Fatal(err)
	}

	idx, err := LoadOrBuild(Options{ModelDirs: []string{dir}})
	if err != nil {
		t.Fatalf("LoadOrBuild: %v", err)
	}
	ver, ok := idx.Lookup("/proto/version")
	if !ok {
		t.Fatalf("missing /proto/version")
	}
	if len(ver.Enums) != 2 || ver.Enums[0] != "v2" || ver.Enums[1] != "v3" {
		t.Fatalf("/proto/version Enums = %v, want [v2 v3]", ver.Enums)
	}
	pas, ok := idx.Lookup("/proto/passive")
	if !ok {
		t.Fatalf("missing /proto/passive")
	}
	if len(pas.Enums) != 2 || pas.Enums[0] != "true" || pas.Enums[1] != "false" {
		t.Fatalf("/proto/passive Enums = %v, want [true false]", pas.Enums)
	}
}
