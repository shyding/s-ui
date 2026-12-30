package service

import "testing"

func TestEgressPoolAllowlistDefault(t *testing.T) {
	t.Setenv("SUI_EGRESS_POOLS", "")
	for _, tag := range []string{
		"cf-sg-sin-pool",
		"hproxy-sg-singapore-pool",
		"hproxy-hk-hong-kong-pool",
		"hproxy-jp-tokyo-pool",
		"hproxy-us-los-angeles-pool",
		"cf-us-ord-pool",
		"hproxy-us-north-bergen-pool",
		"hproxy-us-ashburn-pool",
		"hproxy-us-dallas-pool",
		"hproxy-ng-lagos-pool",
		"hproxy-de-frankfurt-am-main-pool",
		"hproxy-us-atlanta-pool",
		"us-pool",
		"jp-pool",
	} {
		if !IsEgressPoolAllowed(tag) {
			t.Fatalf("expected %s to be allowed by default", tag)
		}
	}
	for _, tag := range []string{
		"cf-sg-sin-02-pool",
		"nl-pool",
		"seed-us-ca-los-angeles-pool",
	} {
		if IsEgressPoolAllowed(tag) {
			t.Fatalf("expected %s to be slimmed out by default", tag)
		}
	}
	if !egressSlimMode() {
		t.Fatal("expected slim mode by default")
	}
}

func TestEgressPoolAllowlistAllRestoresFullInventory(t *testing.T) {
	t.Setenv("SUI_EGRESS_POOLS", "all")
	if egressSlimMode() {
		t.Fatal("expected slim mode off when SUI_EGRESS_POOLS=all")
	}
	if !IsEgressPoolAllowed("hproxy-de-frankfurt-am-main-pool") {
		t.Fatal("expected every pool allowed when SUI_EGRESS_POOLS=all")
	}
	regions := []EgressRegion{{Code: "x", OutboundTag: "hproxy-de-frankfurt-am-main-pool"}}
	if got := filterEgressRegions(regions); len(got) != 1 {
		t.Fatalf("expected regions untouched in all mode, got %d", len(got))
	}
}

func TestEgressPoolAllowlistCustom(t *testing.T) {
	t.Setenv("SUI_EGRESS_POOLS", "hproxy-de-frankfurt-am-main-pool, cf-sg-sin-pool")
	if !IsEgressPoolAllowed("hproxy-de-frankfurt-am-main-pool") {
		t.Fatal("expected custom pool allowed")
	}
	if IsEgressPoolAllowed("hproxy-jp-tokyo-pool") {
		t.Fatal("expected non-listed pool rejected in custom mode")
	}
}

func TestFilterEgressRegionsDefault(t *testing.T) {
	t.Setenv("SUI_EGRESS_POOLS", "")
	regions := []EgressRegion{
		{Code: "cf-sg-sin", OutboundTag: "cf-sg-sin-pool"},
		{Code: "cf-us-ord", OutboundTag: "cf-us-ord-pool"},
		{Code: "hproxy-jp-tokyo", OutboundTag: "hproxy-jp-tokyo-pool"},
		{Code: "hproxy-in-mumbai", OutboundTag: "hproxy-in-mumbai-pool"},
	}
	got := filterEgressRegions(regions)
	if len(got) != 2 {
		t.Fatalf("expected 2 regions after slimming, got %d: %+v", len(got), got)
	}
}

func TestIsCommonEgressLocation(t *testing.T) {
	t.Setenv("SUI_EGRESS_POOLS", "")
	if !IsCommonEgressLocation("sg", "Singapore") {
		t.Fatal("expected SG Singapore common")
	}
	if !IsCommonEgressLocation("US", "Los Angeles") {
		t.Fatal("expected US Los Angeles common")
	}
	if IsCommonEgressLocation("DE", "Frankfurt am Main") {
		t.Fatal("expected DE Frankfurt not common")
	}
}
