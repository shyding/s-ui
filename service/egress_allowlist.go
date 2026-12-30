package service

import (
	"os"
	"strings"
)

// Egress pool slimming (user decision 2026-12-30).
//
// The panel used to expand every client into 217 egress pools
// (1303 auth_user route rules), while real traffic in the preceding
// 30 days went 100% through the direct Singapore egress.  Keeping
// hundreds of rarely used country/city pools only bloats the
// sing-box config, the health-check round and the client node list,
// and makes it easy to pick a high-latency exit by accident.
//
// By default only the common pools below are generated.  The full
// inventory stays in the database and can be restored without a
// code change by setting SUI_EGRESS_POOLS=all, or a custom
// comma-separated list of pool tags can be supplied instead.
var defaultEgressPoolAllowlist = []string{
	// cf-sg-sin/cf-us-ord pools removed 2026-12-30: they timed out in
	// every health round and cfnode-* regions cover Cloudflare egress.
	"hproxy-sg-singapore-pool",
	"hproxy-hk-hong-kong-pool",
	"hproxy-jp-tokyo-pool",
	"hproxy-tw-taipei-pool",
	"hproxy-kr-seoul-pool",
	"hproxy-us-los-angeles-pool",
	"hproxy-us-san-jose-pool",
	"hproxy-us-phoenix-pool",
	// Expanded geography (user request 2026-12-30): do not depend on a
	// handful of weak public-proxy cities. North Bergen is New Jersey,
	// Ashburn is the Washington DC metro, Dallas/Houston are Texas,
	// Lagos is Nigeria; the rest are candidate-rich cities worldwide.
	"hproxy-us-north-bergen-pool",
	"hproxy-us-ashburn-pool",
	"hproxy-us-dallas-pool",
	"hproxy-us-houston-pool",
	"hproxy-us-atlanta-pool",
	"hproxy-us-santa-clara-pool",
	"hproxy-us-chicago-pool",
	"hproxy-ng-lagos-pool",
	"hproxy-de-frankfurt-am-main-pool",
	"hproxy-nl-amsterdam-pool",
	"hproxy-gb-london-pool",
	"hproxy-fr-paris-pool",
	"hproxy-ca-toronto-pool",
	"hproxy-br-sao-paulo-pool",
	"hproxy-id-jakarta-pool",
	"hproxy-ke-nairobi-pool",
	"hproxy-au-sydney-pool",
	"hproxy-in-mumbai-pool",
	"hproxy-za-johannesburg-pool",
	"us-pool",
	"jp-pool",
	"nl-pool",
	"proton-ca-pool",
	"proton-sg-pool",
	"proton-ch-pool",
	"proton-mx-pool",
	"proton-ro-pool",
	"proton-no-pool",
	"proton-pl-pool",
}

// commonEgressLocations are the country/city pairs backing the
// default pool allowlist.  They gate candidate loading and the
// daily health-check round so unused inventory is not probed.
var commonEgressLocations = map[string]bool{
	"SG|Singapore":         true,
	"HK|Hong Kong":         true,
	"JP|Tokyo":             true,
	"TW|Taipei":            true,
	"KR|Seoul":             true,
	"US|Los Angeles":       true,
	"US|San Jose":          true,
	"US|Phoenix":           true,
	"US|North Bergen":      true,
	"US|Ashburn":           true,
	"US|Dallas":            true,
	"US|Houston":           true,
	"US|Atlanta":           true,
	"US|Santa Clara":       true,
	"US|Chicago":           true,
	"NG|Lagos":             true,
	"DE|Frankfurt am Main": true,
	"NL|Amsterdam":         true,
	"GB|London":            true,
	"FR|Paris":             true,
	"CA|Toronto":           true,
	"BR|Sao Paulo":         true,
	"ID|Jakarta":           true,
	"KE|Nairobi":           true,
	"AU|Sydney":            true,
	"IN|Mumbai":            true,
	"ZA|Johannesburg":      true,
}

// egressPoolsAll reports whether the operator opted back into the
// full pool inventory via SUI_EGRESS_POOLS=all.
func egressPoolsAll() bool {
	return strings.EqualFold(strings.TrimSpace(os.Getenv("SUI_EGRESS_POOLS")), "all")
}

// egressSlimMode reports whether pool generation is restricted to
// the allowlist (the default).
func egressSlimMode() bool {
	return !egressPoolsAll()
}

func egressPoolAllowlist() map[string]bool {
	raw := strings.TrimSpace(os.Getenv("SUI_EGRESS_POOLS"))
	tags := defaultEgressPoolAllowlist
	if raw != "" && !strings.EqualFold(raw, "all") {
		tags = strings.Split(raw, ",")
	}
	allow := make(map[string]bool, len(tags))
	for _, tag := range tags {
		tag = strings.TrimSpace(tag)
		if tag != "" {
			allow[tag] = true
		}
	}
	return allow
}

// IsEgressPoolAllowed reports whether a pool tag may be generated
// as a route target / urltest outbound.
func IsEgressPoolAllowed(tag string) bool {
	if egressPoolsAll() {
		return true
	}
	if strings.HasPrefix(strings.TrimSpace(tag), "cfnode-") {
		return true
	}
	return egressPoolAllowlist()[strings.TrimSpace(tag)]
}

// filterEgressRegions drops regions whose pool is not allowlisted.
func filterEgressRegions(regions []EgressRegion) []EgressRegion {
	if egressPoolsAll() {
		return regions
	}
	allow := egressPoolAllowlist()
	filtered := make([]EgressRegion, 0, len(regions))
	for _, region := range regions {
		if allow[region.OutboundTag] || strings.HasPrefix(region.OutboundTag, "cfnode-") {
			filtered = append(filtered, region)
		}
	}
	return filtered
}

// IsCommonEgressLocation reports whether a candidate exit sits in
// one of the common locations backing the default allowlist.
func IsCommonEgressLocation(country, city string) bool {
	if egressPoolsAll() {
		return true
	}
	key := strings.ToUpper(strings.TrimSpace(country)) + "|" + strings.TrimSpace(city)
	return commonEgressLocations[key]
}

// commonEgressLocationPairs returns the allowlisted country/city
// pairs for building SQL filters.
func commonEgressLocationPairs() [][2]string {
	pairs := make([][2]string, 0, len(commonEgressLocations))
	for key := range commonEgressLocations {
		parts := strings.SplitN(key, "|", 2)
		pairs = append(pairs, [2]string{parts[0], parts[1]})
	}
	return pairs
}
