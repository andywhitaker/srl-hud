package schema

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"srl-hud/internal/model"
)

func TestEvalIfFeatureExpressions(t *testing.T) {
	enabled := map[string]bool{
		"trident3": true,
		"evpn":     true,
		"bgp":      true,
	}

	cases := []struct {
		expr string
		want bool
	}{
		{"srl-feat:evpn", true},
		{"srl-feat:submgmt-fpcx", false},
		{"not srl-feat:vsrl", true},
		{"not srl-feat:trident3", false},
		{"srl-feat:evpn and srl-feat:bgp", true},
		{"srl-feat:evpn and srl-feat:mpls", false},
		{"srl-feat:mpls or srl-feat:evpn", true},
		{"srl-feat:mpls or srl-feat:submgmt-fpcx", false},
		// Precedence: and binds tighter than or; not binds tighter than and.
		{"srl-feat:mpls and srl-feat:submgmt-fpcx or srl-feat:evpn", true},
		{"not srl-feat:vsrl and srl-feat:trident3", true},
		{"not (srl-feat:vsrl or srl-feat:mpls)", true},
		{"not (srl-feat:vsrl or srl-feat:evpn)", false},
		// Real SR Linux expression from srl_nokia-platform-tcam.yang:
		{"srl_feat:ixr-dnx or srl_feat:ac5x or (srl_feat:trident3 and (not srl_feat:platform-7220-d1)) or srl_feat:trident4", true},
		{"srl_feat:ixr-dnx or srl_feat:ac5x or (srl_feat:trident3 and srl_feat:platform-7220-d1) or srl_feat:trident4", false},
		// Blank / malformed fails open.
		{"", true},
		{"(unclosed", true},
	}

	for _, tc := range cases {
		got := EvalIfFeature(tc.expr, enabled)
		if got != tc.want {
			t.Errorf("EvalIfFeature(%q) = %v, want %v", tc.expr, got, tc.want)
		}
	}

	if !EvalIfFeature("srl-feat:submgmt-fpcx", nil) {
		t.Fatalf("expected nil enabled map to disable feature filtering")
	}
}

func TestLoadDeviceCapabilitiesFromConfigFile(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.json")
	content := `{
  "_preamble": {
    "header": {
      "enabled-yang-features": [
        "srl_nokia-features:evpn",
        "srl_nokia-features:trident3"
      ]
    },
    "yang-module": [
      {"name": "srl_nokia-interfaces", "revision": "2026-07-31"},
      {"name": "srl_nokia-network-instance", "revision": "2026-07-31"}
    ]
  },
  "srl_nokia-interfaces:interface": []
}`
	if err := os.WriteFile(cfgPath, []byte(content), 0o644); err != nil {
		t.Fatalf("write config.json: %v", err)
	}

	caps, err := LoadDeviceCapabilitiesFromConfigFile(cfgPath)
	if err != nil {
		t.Fatalf("LoadDeviceCapabilitiesFromConfigFile failed: %v", err)
	}
	if !caps.EnabledFeatures["evpn"] || !caps.EnabledFeatures["trident3"] || caps.EnabledFeatures["submgmt-fpcx"] {
		t.Fatalf("unexpected enabled features: %+v", caps.EnabledFeatures)
	}
	if !caps.ActiveModules["srl_nokia-interfaces"] || !caps.ActiveModules["srl_nokia-network-instance"] || caps.ActiveModules["srl_nokia-submgmt"] {
		t.Fatalf("unexpected active modules: %+v", caps.ActiveModules)
	}
	if !caps.AllowUnlistedCustomModules {
		t.Fatalf("expected AllowUnlistedCustomModules=true for config.json fallback")
	}
}

func TestApplyCapabilitiesFiltersModulesIfFeaturesAndEnums(t *testing.T) {
	dir := t.TempDir()
	cachePath := filepath.Join(dir, "schema.gob")

	featuresYANG := `module test-features {
  yang-version 1.1;
  namespace "urn:test:features";
  prefix tf;
  feature evpn;
  feature submgmt-fpcx;
  feature macsec;
  feature speed-400g;
  feature id-vpls;
}
`
	baseYANG := `module test-base {
  yang-version 1.1;
  namespace "urn:test:base";
  prefix tb;
  import test-features { prefix tf; }

  identity ni-type;
  identity ip-vrf {
    base ni-type;
  }
  identity vpls {
    base ni-type;
    if-feature "tf:id-vpls";
  }

  grouping macsec-grp {
    container macsec {
      leaf profile { type string; }
    }
  }

  container interface {
    leaf speed {
      type enumeration {
        enum 10G;
        enum 400G {
          if-feature "tf:speed-400g";
        }
      }
    }
    leaf ni-kind {
      type identityref {
        base ni-type;
      }
    }
    uses macsec-grp {
      if-feature "tf:macsec";
    }
    choice mode-choice {
      case evpn-case {
        if-feature "tf:evpn";
        leaf evpn-leaf { type string; }
      }
      case hidden-case {
        if-feature "tf:submgmt-fpcx";
        leaf hidden-leaf { type string; }
      }
    }
  }
}
`
	submgmtYANG := `module test-submgmt {
  yang-version 1.1;
  namespace "urn:test:submgmt";
  prefix ts;
  import test-features { prefix tf; }
  container subscriber-management {
    if-feature "tf:submgmt-fpcx";
    leaf enable { type boolean; }
  }
}
`
	augYANG := `module test-aug {
  yang-version 1.1;
  namespace "urn:test:aug";
  prefix ta;
  import test-base { prefix tb; }
  import test-features { prefix tf; }

  augment "/tb:interface" {
    if-feature "tf:evpn";
    container evpn-aug {
      leaf esi { type string; }
    }
  }
  augment "/tb:interface" {
    if-feature "tf:submgmt-fpcx";
    container submgmt-aug {
      leaf group { type string; }
    }
  }
}
`
	unloadedYANG := `module test-unloaded {
  yang-version 1.1;
  namespace "urn:test:unloaded";
  prefix tu;
  container lawful-intercept {
    leaf target { type string; }
  }
}
`
	files := map[string]string{
		"test-features.yang": featuresYANG,
		"test-base.yang":     baseYANG,
		"test-submgmt.yang":  submgmtYANG,
		"test-aug.yang":      augYANG,
		"test-unloaded.yang": unloadedYANG,
	}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}

	// Build cold cache, then reload from gob cache to verify IfFeatures/EnumIfFeatures round-trip.
	if _, err := LoadOrBuild(Options{ModelDirs: []string{dir}, CachePath: cachePath}); err != nil {
		t.Fatalf("cold LoadOrBuild: %v", err)
	}
	idx, err := LoadOrBuild(Options{ModelDirs: []string{dir}, CachePath: cachePath})
	if err != nil {
		t.Fatalf("warm LoadOrBuild: %v", err)
	}

	// Unfiltered: subscriber-management and lawful-intercept both exist.
	if _, ok := idx.Lookup("/subscriber-management"); !ok {
		t.Fatalf("expected /subscriber-management before capability filtering")
	}
	if _, ok := idx.Lookup("/lawful-intercept"); !ok {
		t.Fatalf("expected /lawful-intercept before capability filtering")
	}

	// Apply device capabilities: evpn enabled; submgmt-fpcx, macsec, speed-400g, id-vpls disabled; test-unloaded inactive.
	idx.ApplyCapabilities(&model.DeviceCapabilities{
		ActiveModules: map[string]bool{
			"test-features": true,
			"test-base":     true,
			"test-submgmt":  true,
			"test-aug":      true,
		},
		EnabledFeatures: map[string]bool{
			"evpn": true,
		},
		Source: "test-caps",
	})

	// 1. Root children must exclude both if-feature-gated /subscriber-management and unloaded /lawful-intercept.
	rootNames := make([]string, 0)
	for _, ch := range idx.Children("/") {
		rootNames = append(rootNames, ch.Name)
	}
	if !slices.Equal(rootNames, []string{"interface"}) {
		t.Fatalf("unexpected filtered root children: %v, want [interface]", rootNames)
	}
	if _, ok := idx.Lookup("/subscriber-management/enable"); ok {
		t.Fatalf("descendant of filtered container should not be reachable via Lookup")
	}
	if matches := idx.Search("subscriber-management", 10); len(matches) != 0 {
		t.Fatalf("filtered node leaked into Search: %+v", matches)
	}

	// 2. Children under /interface must reflect uses, augment, and choice/case if-feature gates.
	ifNames := make([]string, 0)
	for _, ch := range idx.Children("/interface") {
		ifNames = append(ifNames, ch.Name)
	}
	wantIfNames := []string{"evpn-aug", "evpn-leaf", "ni-kind", "speed"}
	if !slices.Equal(ifNames, wantIfNames) {
		t.Fatalf("filtered /interface children = %v, want %v", ifNames, wantIfNames)
	}
	if _, ok := idx.Lookup("/interface/macsec/profile"); ok {
		t.Fatalf("uses-gated /interface/macsec/profile should be hidden")
	}
	if _, ok := idx.Lookup("/interface/submgmt-aug/group"); ok {
		t.Fatalf("augment-gated /interface/submgmt-aug/group should be hidden")
	}

	// 3. Feature-gated enum and identity values must be filtered.
	speedNode, ok := idx.Lookup("/interface/speed")
	if !ok {
		t.Fatalf("expected /interface/speed")
	}
	if !slices.Equal(speedNode.Enums, []string{"10G"}) {
		t.Fatalf("filtered speed enums = %v, want [10G]", speedNode.Enums)
	}

	niKindNode, ok := idx.Lookup("/interface/ni-kind")
	if !ok {
		t.Fatalf("expected /interface/ni-kind")
	}
	if !slices.Equal(niKindNode.Enums, []string{"ip-vrf"}) {
		t.Fatalf("filtered identityref enums = %v, want [ip-vrf]", niKindNode.Enums)
	}

	// 4. Safety guard: mismatched ActiveModules (e.g. only unrelated modules) must NOT blank out the schema,
	// while EnabledFeatures filtering still applies.
	idx.ApplyCapabilities(&model.DeviceCapabilities{
		ActiveModules: map[string]bool{
			"openconfig-interfaces": true,
		},
		EnabledFeatures: map[string]bool{
			"evpn": true,
		},
		Source: "mismatch-test",
	})
	if _, ok := idx.Lookup("/interface"); !ok {
		t.Fatalf("mismatched ActiveModules must not collapse schema to 0 nodes")
	}
	if _, ok := idx.Lookup("/subscriber-management"); ok {
		t.Fatalf("if-feature filtering should still apply when mismatched ActiveModules is ignored")
	}

	// 5. Clearing capabilities restores all nodes and enums.
	idx.ApplyCapabilities(nil)
	if _, ok := idx.Lookup("/subscriber-management"); !ok {
		t.Fatalf("expected /subscriber-management restored after ApplyCapabilities(nil)")
	}
	speedNode, _ = idx.Lookup("/interface/speed")
	if !slices.Equal(speedNode.Enums, []string{"10G", "400G"}) {
		t.Fatalf("unfiltered speed enums = %v, want [10G 400G]", speedNode.Enums)
	}
}
