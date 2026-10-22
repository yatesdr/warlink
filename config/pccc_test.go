package config

import "testing"

func TestManualTagsAllowed(t *testing.T) {
	for _, family := range []PLCFamily{FamilyLogix, FamilyMicro800, FamilyS7, FamilyOmron, FamilyBeckhoff, FamilySLC500, FamilyMicroLogix, FamilyPLC5} {
		for _, discover := range []*bool{nil, boolPtr(false), boolPtr(true)} {
			for _, protocol := range []string{"", "eip", "fins"} {
				cfg := &PLCConfig{Family: family, DiscoverTags: discover, Protocol: protocol}
				pccc := family == FamilySLC500 || family == FamilyMicroLogix || family == FamilyPLC5
				want := !cfg.SupportsDiscovery() || pccc
				if ManualTagsAllowed(cfg) != want {
					t.Errorf("%s/%s/%v", family, protocol, discover)
				}
				if IsPCCCFile(cfg, "N7") != pccc || IsPCCCFile(cfg, "N7:0") {
					t.Errorf("file policy: %s", family)
				}
			}
		}
	}
}
