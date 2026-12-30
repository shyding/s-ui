package service

import (
	"encoding/json"
	"net"
	"strings"
	"testing"

	"github.com/alireza0/s-ui/database/model"
	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
)

func setupCFTestDB(t *testing.T) *gorm.DB {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("Failed to open test in-memory sqlite: %v", err)
	}

	err = db.AutoMigrate(
		&model.CloudflareEndpoint{},
		&model.Endpoint{},
		&model.Outbound{},
	)
	if err != nil {
		t.Fatalf("Failed to auto migrate: %v", err)
	}
	return db
}

func TestParseCloudflareTrace(t *testing.T) {
	sampleTrace := `fl=741f23
h=www.cloudflare.com
ip=104.28.19.45
ts=1790343273.000
visit_scheme=https
uag=curl/8.21.0
colo=LAX
sliver=050-tier1
http=http/1.1
loc=US
tls=TLSv1.3
sni=plaintext
warp=on
gateway=off
rbi=off
kex=X25519
`
	res := ParseCloudflareTrace(sampleTrace)
	if res.Loc != "US" {
		t.Errorf("Expected Loc=US, got %s", res.Loc)
	}
	if res.Colo != "LAX" {
		t.Errorf("Expected Colo=LAX, got %s", res.Colo)
	}
	if res.IP != "104.28.19.45" {
		t.Errorf("Expected IP=104.28.19.45, got %s", res.IP)
	}
	if res.Warp != "on" {
		t.Errorf("Expected Warp=on, got %s", res.Warp)
	}
}

func TestGetCountryFlagAndName_Dynamic(t *testing.T) {
	testCases := []struct {
		loc          string
		expectedFlag string
		expectedName string
	}{
		{"US", "🇺🇸", "美国"},
		{"JP", "🇯🇵", "日本"},
		{"SG", "🇸🇬", "新加坡"},
		{"HK", "🇭🇰", "中国香港"},
		{"GB", "🇬🇧", "英国"},
		{"DE", "🇩🇪", "德国"},
		{"FR", "🇫🇷", "法国"},
		{"NL", "🇳🇱", "荷兰"},
		{"CA", "🇨🇦", "加拿大"},
		{"AU", "🇦🇺", "澳大利亚"},
		{"KR", "🇰🇷", "韩国"},
		{"TW", "🇹🇼", "中国台湾"},
		{"br", "🇧🇷", "巴西"}, // case insensitive
	}

	for _, tc := range testCases {
		flag := GetCountryFlag(tc.loc)
		if flag != tc.expectedFlag {
			t.Errorf("For %s, expected flag %s, got %s", tc.loc, tc.expectedFlag, flag)
		}
		name := GetCountryName(tc.loc)
		if name != tc.expectedName {
			t.Errorf("For %s, expected name %s, got %s", tc.loc, tc.expectedName, name)
		}
	}
}

func TestSeedInitialCloudflareEndpoints_AndDynamicRegions(t *testing.T) {
	t.Setenv("SUI_EGRESS_POOLS", "all")
	db := setupCFTestDB(t)

	err := SeedInitialCloudflareEndpoints(db)
	if err != nil {
		t.Fatalf("SeedInitialCloudflareEndpoints failed: %v", err)
	}

	var count int64
	db.Model(&model.CloudflareEndpoint{}).Count(&count)
	if count < 8 {
		t.Errorf("Expected at least 8 seeded endpoints, got %d", count)
	}

	// Test "有多少区分多少"
	regions := GetActiveCloudflareRegions(db)
	if len(regions) < 6 {
		t.Errorf("Expected at least 6 distinct country regions, got %d", len(regions))
	}

	// Verify each region has proper Code, Name, Flag, and OutboundTag
	seenCodes := make(map[string]bool)
	for _, reg := range regions {
		if !strings.HasPrefix(reg.Code, "cf-") {
			t.Errorf("Region Code must have prefix 'cf-', got %s", reg.Code)
		}
		if !strings.HasPrefix(reg.OutboundTag, "cf-") || !strings.HasSuffix(reg.OutboundTag, "-pool") {
			t.Errorf("OutboundTag must match pattern 'cf-<loc>-pool', got %s", reg.OutboundTag)
		}
		if reg.Flag == "" || reg.Flag == "🌐" {
			t.Errorf("Region %s has invalid flag: %s", reg.Code, reg.Flag)
		}
		if !strings.Contains(reg.Name, "Cloudflare洁净出口") {
			t.Errorf("Region %s name should mention Cloudflare: %s", reg.Code, reg.Name)
		}
		seenCodes[reg.Code] = true
	}

	// Check core countries are present at city level
	for _, expectedPrefix := range []string{"cf-us", "cf-jp", "cf-sg", "cf-gb", "cf-de", "cf-nl"} {
		found := false
		for code := range seenCodes {
			if strings.HasPrefix(code, expectedPrefix) {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("Expected discovered city region with prefix %s to be present", expectedPrefix)
		}
	}
}

func TestEnsureCloudflarePoolsInOutbounds(t *testing.T) {
	t.Setenv("SUI_EGRESS_POOLS", "all")
	db := setupCFTestDB(t)
	_ = SeedInitialCloudflareEndpoints(db)

	singboxConfig := &SingBoxConfig{
		Outbounds: []json.RawMessage{
			json.RawMessage(`{"type":"direct","tag":"direct"}`),
			json.RawMessage(`{"type":"direct","tag":"warp-6eV"}`),
		},
		Endpoints: []json.RawMessage{
			json.RawMessage(`{"type":"warp","tag":"warp-6eV"}`),
		},
	}

	EnsureCloudflarePoolsInOutbounds(singboxConfig, db)

	var poolHealthRecord model.Outbound
	if err := db.Where("tag = ?", "cf-us-lax-pool").First(&poolHealthRecord).Error; err != nil {
		t.Fatalf("expected durable Cloudflare health record: %v", err)
	}
	if poolHealthRecord.Type != "urltest" || poolHealthRecord.Available {
		t.Fatalf("unexpected initial Cloudflare health record: type=%q available=%v", poolHealthRecord.Type, poolHealthRecord.Available)
	}

	// Verify outbounds now contain cf-*-pool
	foundUSPool := false
	foundJPPool := false
	foundGBPool := false

	for _, obRaw := range singboxConfig.Outbounds {
		var obMap map[string]interface{}
		if err := json.Unmarshal(obRaw, &obMap); err == nil {
			tag, _ := obMap["tag"].(string)
			if tag == "cf-us-pool" {
				foundUSPool = true
				if obMap["type"] != "urltest" {
					t.Errorf("cf-us-pool must be type urltest, got %v", obMap["type"])
				}
			}
			if tag == "cf-jp-pool" {
				foundJPPool = true
			}
			if tag == "cf-gb-pool" {
				foundGBPool = true
			}
		}
	}

	if !foundUSPool {
		t.Errorf("Expected cf-us-pool in Outbounds")
	}
	if !foundJPPool {
		t.Errorf("Expected cf-jp-pool in Outbounds")
	}
	if !foundGBPool {
		t.Errorf("Expected cf-gb-pool in Outbounds")
	}

	foundCFEndpoint := false
	for _, epRaw := range singboxConfig.Endpoints {
		var epMap map[string]interface{}
		if err := json.Unmarshal(epRaw, &epMap); err == nil {
			tag, _ := epMap["tag"].(string)
			if strings.HasPrefix(tag, "ep-cf-") {
				foundCFEndpoint = true
				if epMap["type"] != "wireguard" {
					t.Errorf("Cloudflare endpoint %s must have type wireguard, got %v", tag, epMap["type"])
				}
			}
		}
	}
	if !foundCFEndpoint {
		t.Errorf("Expected ep-cf-* WireGuard endpoints in singboxConfig.Endpoints")
	}
}

func TestGetActiveEgressRegions_IntegrationWithCloudflare(t *testing.T) {
	t.Setenv("SUI_EGRESS_POOLS", "all")
	db := setupCFTestDB(t)
	_ = SeedInitialCloudflareEndpoints(db)

	active := GetActiveEgressRegions(db)
	if len(active) < 8 {
		t.Errorf("Expected at least 8 active regions, got %d", len(active))
	}

	// Verify client routing injection
	routes := InjectEgressRouteRulesForClients(nil, []string{"my", "admin"}, active)
	if len(routes) < len(active)*2 {
		t.Errorf("Expected routes for all clients and all regions, got %d rules", len(routes))
	}
}

func TestCloudflareOfficialIPsCompletenessAndFreshness(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping network-dependent test in -short mode")
	}
	// 1. Verify baseline official CIDRs list contains all 15 IPv4 blocks
	if len(CloudflareOfficialIPv4CIDRs) != 15 {
		t.Fatalf("Expected exactly 15 official Cloudflare IPv4 CIDRs, got %d", len(CloudflareOfficialIPv4CIDRs))
	}
	if len(CloudflareOfficialIPv6CIDRs) != 7 {
		t.Fatalf("Expected exactly 7 official Cloudflare IPv6 CIDRs, got %d", len(CloudflareOfficialIPv6CIDRs))
	}

	// 2. Test FetchCloudflareOfficialIPs (multi-source with guarantee)
	cidrs, err := FetchCloudflareOfficialIPs()
	if err != nil {
		t.Fatalf("FetchCloudflareOfficialIPs failed: %v", err)
	}
	if len(cidrs) < 15 {
		t.Errorf("Expected at least 15 CIDRs, got %d", len(cidrs))
	}

	// Verify not a single official CIDR is missed ("一个也不漏")
	cidrMap := make(map[string]bool)
	for _, c := range cidrs {
		cidrMap[c] = true
	}
	for _, expected := range CloudflareOfficialIPv4CIDRs {
		if !cidrMap[expected] {
			t.Errorf("Official Cloudflare CIDR %s is missing from fetched CIDRs", expected)
		}
	}

	// 3. Test GenerateCandidateIPsFromOfficialCIDRs
	candidateIPs := GenerateCandidateIPsFromOfficialCIDRs(cidrs)
	if len(candidateIPs) < 30 {
		t.Errorf("Expected at least 30 candidate physical IPs, got %d", len(candidateIPs))
	}

	// Verify every generated IP is a valid IPv4 address
	for _, ipStr := range candidateIPs {
		parsed := net.ParseIP(ipStr)
		if parsed == nil || parsed.To4() == nil {
			t.Errorf("Invalid candidate IP generated: %s", ipStr)
		}
	}

	// 4. Test BuildCloudflareWireGuardEndpointJson
	baseWarp := map[string]interface{}{
		"private_key": "dGVzdC1wcml2YXRlLWtleS0xMjM0NTY3ODkwMTI=",
		"address":     []interface{}{"172.16.0.2/32"},
		"peers": []interface{}{
			map[string]interface{}{
				"public_key": "bmXOC+F1FxEMF9dyiK2H5/1SUtzH0JuVo51h2wPfgyo=",
				"reserved":   []interface{}{float64(1), float64(2), float64(3)},
			},
		},
	}
	epJson, err := BuildCloudflareWireGuardEndpointJson("ep-cf-ng-los-cf-0", "197.234.240.1", 2408, baseWarp)
	if err != nil {
		t.Fatalf("BuildCloudflareWireGuardEndpointJson failed: %v", err)
	}
	var epMap map[string]interface{}
	if err := json.Unmarshal(epJson, &epMap); err != nil {
		t.Fatalf("Failed to unmarshal generated Cloudflare endpoint JSON: %v", err)
	}
	if epMap["type"] != "wireguard" || epMap["tag"] != "ep-cf-ng-los-cf-0" {
		t.Errorf("Unexpected endpoint properties: %v", epMap)
	}
}
