package service

import (
	"bufio"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
	"github.com/gofrs/uuid/v5"
	"gorm.io/gorm"
)

// EgressRegion defines a dynamic landing region (country egress)
type EgressRegion struct {
	Code        string `json:"code"`        // e.g. "us", "jp", "nl", "sg"
	Name        string `json:"name"`        // e.g. "美国", "日本", "荷兰", "新加坡"
	Flag        string `json:"flag"`        // e.g. "🇺🇸", "🇯🇵", "🇳🇱", "🇸🇬"
	OutboundTag string `json:"outboundTag"` // e.g. "us-pool", "jp-pool", "nl-pool", "warp-6eV"
}

// StandardEgressRegions provides the predefined zero-cost country egress definitions
var StandardEgressRegions = []EgressRegion{
	{Code: "sg", Name: "新加坡-WARP", Flag: "🇸🇬", OutboundTag: "warp-6eV"},
	{Code: "us", Name: "美国-ProtonVPN-智能优选", Flag: "🇺🇸", OutboundTag: "us-pool"},
	{Code: "jp", Name: "日本-ProtonVPN-智能优选", Flag: "🇯🇵", OutboundTag: "jp-pool"},
	{Code: "nl", Name: "荷兰-ProtonVPN-智能优选", Flag: "🇳🇱", OutboundTag: "nl-pool"},
}

func protonPoolTag(countryCode string) string {
	code := strings.ToLower(strings.TrimSpace(countryCode))
	if code == "us" || code == "jp" || code == "nl" {
		return code + "-pool"
	}
	return "proton-" + code + "-pool"
}

func protonRegionForCountry(countryCode string) EgressRegion {
	code := strings.ToLower(strings.TrimSpace(countryCode))
	for _, region := range StandardEgressRegions {
		if region.Code == code {
			return region
		}
	}
	upperCode := strings.ToUpper(code)
	return EgressRegion{
		Code:        "proton-" + code,
		Name:        fmt.Sprintf("%s-ProtonVPN-智能优选", GetCountryName(upperCode)),
		Flag:        GetCountryFlag(upperCode),
		OutboundTag: protonPoolTag(code),
	}
}

func protonCountryCode(region EgressRegion) string {
	return strings.TrimPrefix(region.Code, "proton-")
}

func GetProtonEgressRegions(db *gorm.DB) []EgressRegion {
	if db == nil {
		db = database.GetDB()
	}
	if db == nil {
		return nil
	}

	var countries []string
	if err := db.Model(&model.Outbound{}).
		Where("tag LIKE ? AND country != ''", "out-proton-%").
		Distinct().Pluck("country", &countries).Error; err != nil {
		return nil
	}

	seen := make(map[string]bool)
	regions := make([]EgressRegion, 0, len(countries))
	for _, country := range countries {
		code := strings.ToLower(strings.TrimSpace(country))
		if len(code) != 2 || seen[code] {
			continue
		}
		seen[code] = true
		regions = append(regions, protonRegionForCountry(code))
	}
	sort.Slice(regions, func(left, right int) bool { return regions[left].Code < regions[right].Code })
	return filterEgressRegions(regions)
}

func protonCountryFromEndpointTag(tag string) (string, bool) {
	for _, prefix := range []string{"ep-proton-", "ep-dyn-"} {
		if !strings.HasPrefix(tag, prefix) {
			continue
		}
		countryCode := strings.Split(strings.TrimPrefix(tag, prefix), "-")[0]
		if len(countryCode) == 2 {
			return countryCode, true
		}
	}
	return "", false
}

// DeriveUUID generates a deterministic, standard RFC 4122 UUIDv5 for a given user UUID and region code.
func DeriveUUID(baseUUIDStr string, regionCode string) string {
	baseUUID, err := uuid.FromString(strings.TrimSpace(baseUUIDStr))
	if err != nil {
		// Fallback to SHA256 deterministic UUID format
		h := sha256.Sum256([]byte(baseUUIDStr + ":" + regionCode))
		return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x",
			h[0:4], h[4:6], h[6:8], h[8:10], h[10:16])
	}
	return uuid.NewV5(baseUUID, regionCode).String()
}

// DerivePassword derives a deterministic credential password for Trojan/Shadowsocks
func DerivePassword(basePass string, regionCode string) string {
	if regionCode == "" || regionCode == "sg" {
		return basePass
	}
	return fmt.Sprintf("%s-%s", basePass, regionCode)
}

// WireGuardConf holds parsed data from a standard WireGuard .conf file
type WireGuardConf struct {
	Name       string   `json:"name,omitempty"`
	Country    string   `json:"country,omitempty"`
	Load       int      `json:"load,omitempty"`
	PrivateKey string   `json:"private_key"`
	Address    []string `json:"address"`
	DNS        []string `json:"dns,omitempty"`
	PublicKey  string   `json:"public_key"`
	AllowedIPs []string `json:"allowed_ips,omitempty"`
	Endpoint   string   `json:"endpoint"`
	ServerIP   string   `json:"server_ip"`
	ServerPort uint16   `json:"server_port"`
	Keepalive  int      `json:"keepalive,omitempty"`
}

// ParseWireGuardConf parses a standard WireGuard .conf (INI format)
func ParseWireGuardConf(content string) (*WireGuardConf, error) {
	conf := &WireGuardConf{}
	scanner := bufio.NewScanner(strings.NewReader(content))
	var section string

	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			section = strings.ToLower(line[1 : len(line)-1])
			continue
		}
		parts := strings.SplitN(line, "=", 2)
		if len(parts) != 2 {
			continue
		}
		key := strings.ToLower(strings.TrimSpace(parts[0]))
		val := strings.TrimSpace(parts[1])

		switch section {
		case "interface":
			switch key {
			case "privatekey":
				conf.PrivateKey = val
			case "address":
				addrs := strings.Split(val, ",")
				for _, a := range addrs {
					if trimmed := strings.TrimSpace(a); trimmed != "" {
						conf.Address = append(conf.Address, trimmed)
					}
				}
			case "dns":
				dnsList := strings.Split(val, ",")
				for _, d := range dnsList {
					if trimmed := strings.TrimSpace(d); trimmed != "" {
						conf.DNS = append(conf.DNS, trimmed)
					}
				}
			}
		case "peer":
			switch key {
			case "publickey":
				conf.PublicKey = val
			case "endpoint":
				conf.Endpoint = val
				if host, portStr, err := splitHostPort(val); err == nil {
					conf.ServerIP = host
					if p, err := strconv.Atoi(portStr); err == nil {
						conf.ServerPort = uint16(p)
					}
				}
			case "allowedips":
				ips := strings.Split(val, ",")
				for _, ip := range ips {
					if trimmed := strings.TrimSpace(ip); trimmed != "" {
						conf.AllowedIPs = append(conf.AllowedIPs, trimmed)
					}
				}
			case "persistentkeepalive":
				if ka, err := strconv.Atoi(val); err == nil {
					conf.Keepalive = ka
				}
			}
		}
	}

	if conf.PrivateKey == "" || conf.PublicKey == "" || conf.ServerIP == "" || conf.ServerPort == 0 {
		return nil, fmt.Errorf("invalid wireguard conf: missing required fields")
	}

	return conf, nil
}

func splitHostPort(endpoint string) (string, string, error) {
	idx := strings.LastIndex(endpoint, ":")
	if idx == -1 {
		return "", "", fmt.Errorf("no port in endpoint: %s", endpoint)
	}
	return endpoint[:idx], endpoint[idx+1:], nil
}

// BuildWireGuardEndpointJson formats the parsed WireGuard config into Sing-Box endpoint JSON
func BuildWireGuardEndpointJson(tag string, conf *WireGuardConf) (json.RawMessage, error) {
	keepalive := conf.Keepalive
	if keepalive == 0 {
		keepalive = 25
	}
	peers := []map[string]interface{}{
		{
			"address":                       conf.ServerIP,
			"port":                          conf.ServerPort,
			"public_key":                    conf.PublicKey,
			"allowed_ips":                   []string{"0.0.0.0/0", "::/0"},
			"persistent_keepalive_interval": keepalive,
		},
	}
	epMap := map[string]interface{}{
		"type":        "wireguard",
		"tag":         tag,
		"system":      false, // Pure user-space gVisor mode
		"address":     conf.Address,
		"private_key": conf.PrivateKey,
		"listen_port": 0,
		"peers":       peers,
	}
	return json.Marshal(epMap)
}

// BuildDirectOutboundJson creates a direct outbound tied to a specific endpoint
func BuildDirectOutboundJson(tag string, endpointTag string) (json.RawMessage, error) {
	outMap := map[string]interface{}{
		"type":      "selector",
		"tag":       tag,
		"outbounds": []string{endpointTag},
	}
	return json.Marshal(outMap)
}

// BuildUrlTestPoolJson creates an urltest auto-failover/load-balancing outbound with default tolerance
func BuildUrlTestPoolJson(tag string, outbounds []string, interval string) (json.RawMessage, error) {
	return BuildUrlTestPoolJsonWithTolerance(tag, outbounds, interval, 50)
}

// BuildUrlTestPoolJsonWithTolerance creates an urltest auto-failover/load-balancing outbound with specified tolerance
func BuildUrlTestPoolJsonWithTolerance(tag string, outbounds []string, interval string, tolerance uint16) (json.RawMessage, error) {
	if interval == "" {
		interval = "3m"
	}
	if tolerance == 0 {
		tolerance = 50
	}
	poolMap := map[string]interface{}{
		"type":      "urltest",
		"tag":       tag,
		"outbounds": outbounds,
		"url":       "https://www.gstatic.com/generate_204",
		"interval":  interval,
		"tolerance": tolerance,
	}
	return json.Marshal(poolMap)
}

// ExpandUsersForMultiplexing expands base user identities into country-specific credentials
func ExpandUsersForMultiplexing(baseUsers []json.RawMessage, inboundType string, activeRegions []EgressRegion) []json.RawMessage {
	if len(activeRegions) == 0 {
		activeRegions = StandardEgressRegions
	}

	var expanded []json.RawMessage
	for _, userRaw := range baseUsers {
		expanded = append(expanded, userRaw) // Keep root user

		var userMap map[string]interface{}
		if err := json.Unmarshal(userRaw, &userMap); err != nil {
			continue
		}

		baseName, _ := userMap["name"].(string)
		if baseName == "" {
			continue
		}

		for _, reg := range activeRegions {
			if reg.Code == "" || reg.Code == "sg" {
				// Base user already defaults to SG / WARP
				continue
			}

			derivedUser := make(map[string]interface{})
			for k, v := range userMap {
				derivedUser[k] = v
			}
			derivedUser["name"] = fmt.Sprintf("%s-%s", baseName, reg.Code)

			switch inboundType {
			case "vmess", "vless", "tuic":
				if baseUUID, ok := userMap["uuid"].(string); ok && baseUUID != "" {
					derivedUser["uuid"] = DeriveUUID(baseUUID, reg.Code)
				}
				if basePass, ok := userMap["password"].(string); ok && basePass != "" {
					derivedUser["password"] = DerivePassword(basePass, reg.Code)
				}
			case "trojan", "shadowsocks", "anytls", "hysteria2":
				if basePass, ok := userMap["password"].(string); ok && basePass != "" {
					derivedUser["password"] = DerivePassword(basePass, reg.Code)
				}
			}

			if derivedRaw, err := json.Marshal(derivedUser); err == nil {
				expanded = append(expanded, derivedRaw)
			}
		}
	}
	return expanded
}

// InjectEgressRouteRulesForClients ensures that auth_user rules for all provided clients and active egress regions are present in route rules
func InjectEgressRouteRulesForClients(rules []interface{}, rootUsernames []string, activeRegions []EgressRegion) []interface{} {
	if len(rootUsernames) == 0 {
		rootUsernames = []string{"admin", "my"}
	}
	if len(activeRegions) == 0 {
		activeRegions = StandardEgressRegions
	}

	existingUserRules := make(map[string]bool)
	for _, r := range rules {
		if rMap, ok := r.(map[string]interface{}); ok {
			if authUsers, ok := rMap["auth_user"].([]interface{}); ok {
				for _, u := range authUsers {
					if uStr, ok := u.(string); ok {
						existingUserRules[uStr] = true
					}
				}
			}
		}
	}

	var newRules []interface{}
	// Insert sniff action if not first
	hasSniff := false
	for _, r := range rules {
		if rMap, ok := r.(map[string]interface{}); ok {
			if act, ok := rMap["action"].(string); ok && act == "sniff" {
				hasSniff = true
				break
			}
		}
	}
	if !hasSniff {
		newRules = append(newRules, map[string]interface{}{"action": "sniff"})
	}
	// DNS must not follow regional egress: Cloudflare Worker exits are
	// TCP-only and public HTTP proxies drop UDP, so phone clients got
	// DNS_PROBE_FINISHED_NO_INTERNET while TCP sites worked. Answer DNS
	// from the VPS direct egress for every derived regional user.
	newRules = append(newRules, map[string]interface{}{
		"protocol": []string{"dns"},
		"outbound": "direct",
	})
	newRules = append(newRules, map[string]interface{}{
		"port":     []int{53},
		"outbound": "direct",
	})

	// Add region-specific auth_user rules for each client username
	for _, username := range rootUsernames {
		if strings.TrimSpace(username) == "" {
			continue
		}
		for _, reg := range activeRegions {
			if reg.Code == "" || reg.Code == "sg" {
				// Root user represents native direct egress; do not bind to regional pools
				continue
			}
			userName := fmt.Sprintf("%s-%s", username, reg.Code)
			if !existingUserRules[userName] {
				rule := map[string]interface{}{
					"auth_user": []string{userName},
					"outbound":  reg.OutboundTag,
				}
				newRules = append(newRules, rule)
				existingUserRules[userName] = true
			}
		}
	}

	// Append existing rules
	for _, r := range rules {
		newRules = append(newRules, r)
	}

	return newRules
}

// EnsureProtonPoolsInOutbounds dynamically injects urltest outbounds for ProtonVPN regions (us-pool, jp-pool, nl-pool)
func EnsureProtonPoolsInOutbounds(singboxConfig *SingBoxConfig, db *gorm.DB) {
	if db == nil || singboxConfig == nil {
		return
	}

	// Filter out stale proton pool definitions so clean ones with active endpoints are rebuilt
	cleanOutbounds := make([]json.RawMessage, 0, len(singboxConfig.Outbounds))
	for _, obRaw := range singboxConfig.Outbounds {
		var obMap map[string]interface{}
		if err := json.Unmarshal(obRaw, &obMap); err == nil {
			tag, _ := obMap["tag"].(string)
			if tag == "us-pool" || tag == "jp-pool" || tag == "nl-pool" || (strings.HasPrefix(tag, "proton-") && strings.HasSuffix(tag, "-pool")) {
				continue
			}
		}
		cleanOutbounds = append(cleanOutbounds, obRaw)
	}
	singboxConfig.Outbounds = cleanOutbounds

	// Map each country code to its matching Proton endpoint tags.
	regionEndpoints := make(map[string][]string)
	for _, epRaw := range singboxConfig.Endpoints {
		var epMap map[string]interface{}
		if err := json.Unmarshal(epRaw, &epMap); err == nil {
			tag, _ := epMap["tag"].(string)
			if tag == "" {
				continue
			}
			lowerTag := strings.ToLower(tag)
			// Strictly segregate Proton endpoints from Cloudflare endpoints
			if strings.HasPrefix(lowerTag, "ep-cf-") || strings.Contains(lowerTag, "-cf-") {
				continue
			}
			if countryCode, ok := protonCountryFromEndpointTag(lowerTag); ok {
				regionEndpoints[countryCode] = append(regionEndpoints[countryCode], tag)
			}
		}
	}

	// Robustly extract active registered WireGuard client private key and address
	protonClientPrivKey, protonClientAddrs := FindWorkingWireGuardPrivateKey(singboxConfig, db)

	existingEpTags := make(map[string]bool)
	for _, epRaw := range singboxConfig.Endpoints {
		var epMap map[string]interface{}
		if err := json.Unmarshal(epRaw, &epMap); err == nil {
			if tag, ok := epMap["tag"].(string); ok && tag != "" {
				existingEpTags[tag] = true
			}
		}
	}

	countryCache := GetCountryCache()
	for _, reg := range GetProtonEgressRegions(db) {
		countryCode := protonCountryCode(reg)
		poolTag := reg.OutboundTag
		eps := regionEndpoints[countryCode]

		// Supplement with dynamic physical servers from country cache for guaranteed connectivity
		cServers := countryCache.GetCountryServers(strings.ToUpper(countryCode))
		if len(cServers) > 0 {
			var dynTags []string
			seenEntryIPs := make(map[string]bool)
			for _, s := range cServers {
				if s.Tier != 0 || s.EntryIP == "" || seenEntryIPs[s.EntryIP] {
					continue
				}
				seenEntryIPs[s.EntryIP] = true
				sIdx := len(dynTags)
				epTag := fmt.Sprintf("ep-dyn-%s-%d", countryCode, sIdx)
				if !existingEpTags[epTag] {
					epJson, err := BuildWireGuardEndpointJsonForServer(epTag, s, protonClientPrivKey, protonClientAddrs)
					if err == nil {
						singboxConfig.Endpoints = append(singboxConfig.Endpoints, epJson)
						existingEpTags[epTag] = true
					}
				}
				if existingEpTags[epTag] {
					dynTags = append(dynTags, epTag)
				}
				if len(dynTags) >= 2 {
					break
				}
			}
			// For US and JP, place dynamic servers first so healthy resolved servers are prioritized
			// For NL, ep-proton-nl from DB works 100% (185.184.195.85) -> place DB first, then dynTags
			if countryCode == "us" || countryCode == "jp" {
				if len(dynTags) > 0 {
					eps = append(dynTags, eps...)
				}
			} else {
				if len(dynTags) > 0 {
					eps = append(eps, dynTags...)
				}
			}
		}

		// Strictly forbid Singapore fallback for Proton pools to prevent Singapore location leakage

		// Deduplicate eps while preserving order
		var uniqueEps []string
		seenEp := make(map[string]bool)
		for _, e := range eps {
			if !seenEp[e] {
				seenEp[e] = true
				uniqueEps = append(uniqueEps, e)
			}
		}
		eps = uniqueEps

		if len(eps) > 0 {
			poolOb, err := BuildUrlTestPoolJsonWithTolerance(poolTag, eps, "3m", 800)
			if err == nil {
				singboxConfig.Outbounds = append(singboxConfig.Outbounds, poolOb)
			}
		} else {
			// Fallback block outbound to prevent Singapore leakage
			fallbackOb, _ := json.Marshal(map[string]interface{}{"type": "block", "tag": poolTag})
			singboxConfig.Outbounds = append(singboxConfig.Outbounds, fallbackOb)
		}
	}
}

// InjectEgressRouteRules ensures that auth_user rules for active egress regions are present in route rules
func InjectEgressRouteRules(rules []interface{}, rootUsername string, activeRegions []EgressRegion) []interface{} {
	if rootUsername == "" {
		rootUsername = "admin"
	}
	return InjectEgressRouteRulesForClients(rules, []string{rootUsername}, activeRegions)
}

// InjectEgressRouteRulesBytes takes raw Route JSON and injects egress routing rules
func InjectEgressRouteRulesBytes(routeRaw json.RawMessage, rootUsername string, activeRegions []EgressRegion) json.RawMessage {
	if len(routeRaw) == 0 {
		return routeRaw
	}
	var routeMap map[string]interface{}
	if err := json.Unmarshal(routeRaw, &routeMap); err != nil {
		return routeRaw
	}
	rules, ok := routeMap["rules"].([]interface{})
	if !ok {
		rules = []interface{}{}
	}
	newRules := InjectEgressRouteRules(rules, rootUsername, activeRegions)
	routeMap["rules"] = newRules
	if newRaw, err := json.Marshal(routeMap); err == nil {
		return newRaw
	}
	return routeRaw
}

// GetActiveEgressRegions returns the list of active egress regions based on outbounds/endpoints and dynamic Cloudflare regions in the database
func GetActiveEgressRegions(db *gorm.DB) []EgressRegion {
	if db == nil {
		db = database.GetDB()
	}

	var active []EgressRegion
	seenCodes := make(map[string]bool)

	// 1. Dynamic Cloudflare Regions directly from Cloudflare ("有多少区分多少")
	cfRegions := GetActiveCloudflareRegions(db)
	for _, cfReg := range cfRegions {
		if !seenCodes[cfReg.Code] {
			active = append(active, cfReg)
			seenCodes[cfReg.Code] = true
		}
	}

	// 2. Dedicated ProtonVPN Regions from existing database endpoints/outbounds (strict segregation from Cloudflare)
	if db != nil {
		var tags []string
		_ = db.Model(&model.Outbound{}).Pluck("tag", &tags)
		tagMap := make(map[string]bool)
		for _, t := range tags {
			tagMap[t] = true
		}

		var epTags []string
		_ = db.Model(&model.Endpoint{}).Pluck("tag", &epTags)
		for _, ep := range epTags {
			tagMap[ep] = true
		}

		for _, reg := range GetProtonEgressRegions(db) {
			if !seenCodes[reg.Code] {
				hasEp := false
				for _, epTag := range epTags {
					if countryCode, ok := protonCountryFromEndpointTag(strings.ToLower(epTag)); ok && countryCode == protonCountryCode(reg) {
						hasEp = true
						break
					}
				}
				// Include if its specific outbound/endpoint exists in DB
				if tagMap[reg.OutboundTag] || hasEp {
					active = append(active, reg)
					seenCodes[reg.Code] = true
				}
			}
		}

		var hproxyCandidates []model.Outbound
		if err := db.Where("tag LIKE ? AND available = ? AND country != '' AND city != ''", "hproxy-%", true).Find(&hproxyCandidates).Error; err == nil {
			seenPools := make(map[string]bool)
			for _, candidate := range hproxyCandidates {
				if !hasLocalizedEgressLocation(candidate.Country, candidate.City, candidate.City) {
					continue
				}
				poolTag := hproxyPoolTag(candidate.Country, candidate.City)
				if seenPools[poolTag] {
					continue
				}
				seenPools[poolTag] = true
				country, _, city := LocalizeEgressLocation(candidate.Country, candidate.City, candidate.City)
				code := strings.TrimSuffix(poolTag, "-pool")
				if seenCodes[code] {
					continue
				}
				active = append(active, EgressRegion{
					Code: code, Name: fmt.Sprintf("%s-%s-HProxy", country, city),
					Flag: GetCountryFlag(candidate.Country), OutboundTag: poolTag,
				})
				seenCodes[code] = true
			}
		}
		// Operator-deployed Cloudflare Worker nodes (tag cfnode-<region>).
		var cfNodes []model.Outbound
		if err := db.Where("tag LIKE ? AND available = ?", "cfnode-%", true).Find(&cfNodes).Error; err == nil {
			for _, node := range cfNodes {
				code := node.Tag
				if seenCodes[code] {
					continue
				}
				name := node.City
				if name == "" {
					name = code
				}
				active = append(active, EgressRegion{
					Code: code, Name: name + "-CFWorker",
					Flag: GetCountryFlag(node.Country), OutboundTag: node.Tag,
				})
				seenCodes[code] = true
			}
		}
		var seedSubscription model.Subscription
		if db.Where("name = ?", "Local v2rayN Seed Nodes").First(&seedSubscription).Error == nil {
			var seedCandidates []model.Outbound
			if db.Where("subscription_id = ? AND available = ? AND landing_ip != '' AND country != '' AND region != '' AND city != ''", seedSubscription.Id, true).Find(&seedCandidates).Error == nil {
				seedIndex := 1
				seedCityCounts := make(map[string]int)
				for _, candidate := range seedCandidates {
					if !hasLocalizedEgressLocation(candidate.Country, candidate.Region, candidate.City) {
						continue
					}
					country, region, city := LocalizeEgressLocation(candidate.Country, candidate.Region, candidate.City)
					cCode := strings.ToLower(NormalizeCountryCode(candidate.Country))
					cityKey := fmt.Sprintf("%s-%s", cCode, city)
					if seedCityCounts[cityKey] >= 50 {
						continue
					}
					seedCityCounts[cityKey]++
					regCode := fmt.Sprintf("seed-%s-%02d", cCode, seedIndex)
					active = append(active, EgressRegion{
						Code:        regCode,
						Name:        fmt.Sprintf("Seed-%s-%s-%s", country, region, city),
						Flag:        GetCountryFlag(cCode),
						OutboundTag: candidate.Tag,
					})
					seedIndex++
					if seedIndex > 500 {
						break
					}
				}
			}
		}
	}

	if len(active) == 0 {
		return filterEgressRegions(StandardEgressRegions)
	}
	return filterEgressRegions(active)
}

func GetVerifiedEgressRegions(db *gorm.DB, ttl time.Duration) []EgressRegion {
	if db == nil {
		db = database.GetDB()
	}
	if db == nil {
		return nil
	}
	cutoff := time.Now().Add(-ttl).Unix()
	var verified []EgressRegion
	var verifiedHProxyCandidates []model.Outbound
	if err := db.Where("tag LIKE ? AND available = ? AND last_test_time >= ? AND country != '' AND city != ''", "hproxy-%", true, cutoff).Find(&verifiedHProxyCandidates).Error; err != nil {
		verifiedHProxyCandidates = nil
	}
	verifiedHProxyCities := make(map[string]model.Outbound, len(verifiedHProxyCandidates))
	verifiedHProxyCounts := make(map[string]int, len(verifiedHProxyCandidates))
	for _, candidate := range verifiedHProxyCandidates {
		key := strings.ToUpper(strings.TrimSpace(candidate.Country)) + "|" + SanitizeTag(candidate.City)
		verifiedHProxyCities[key] = candidate
		verifiedHProxyCounts[key]++
	}
	for _, region := range GetActiveEgressRegions(db) {
		if strings.HasPrefix(region.Code, "cfnode-") {
			verified = append(verified, region)
			continue
		}
		if strings.HasPrefix(region.Code, "cf-") {
			var outbound model.Outbound
			if err := db.Where("tag = ? AND available = ? AND last_test_time >= ?", region.OutboundTag, true, cutoff).First(&outbound).Error; err != nil {
				continue
			}
			if measured, ok := measuredEgressRegion("Cloudflare", region, outbound); ok {
				verified = append(verified, measured)
			} else {
				verified = append(verified, region)
			}
			continue
		}
		if strings.HasPrefix(region.Code, "seed-") {
			var seedSubscription model.Subscription
			var candidates []model.Outbound
			if db.Where("name = ?", "Local v2rayN Seed Nodes").First(&seedSubscription).Error == nil {
				_ = db.Where("subscription_id = ? AND available = ? AND last_test_time >= ? AND landing_ip != '' AND country != '' AND region != '' AND city != ''", seedSubscription.Id, true, cutoff).Find(&candidates).Error
			}
			for _, candidate := range candidates {
				if candidate.Tag == region.OutboundTag {
					verified = append(verified, region)
					break
				}
			}
			continue
		}
		if strings.HasPrefix(region.Code, "hproxy-") {
			parts := strings.Split(strings.TrimPrefix(region.Code, "hproxy-"), "-")
			if len(parts) < 2 {
				continue
			}
			countryCode := strings.ToUpper(parts[0])
			cityCode := strings.TrimPrefix(strings.TrimSuffix(region.Code, "-pool"), "hproxy-"+strings.ToLower(countryCode)+"-")
			// A single-member pool dies silently and the client then
			// sees a stale/wrong landing; require at least two fresh
			// verified members before advertising the region.
			if candidate, ok := verifiedHProxyCities[countryCode+"|"+cityCode]; ok && verifiedHProxyCounts[countryCode+"|"+cityCode] >= 2 && hasLocalizedEgressLocation(candidate.Country, candidate.City, candidate.City) {
				verified = append(verified, region)
			}
			continue
		}
		var outbound model.Outbound
		if err := db.Where("tag = ? AND available = ? AND last_test_time >= ?", region.OutboundTag, true, cutoff).First(&outbound).Error; err == nil && outboundCountryMatchesRegion(outbound, region) {
			if strings.HasPrefix(region.Code, "proton-") || region.Code == "us" || region.Code == "jp" || region.Code == "nl" {
				measured, ok := measuredEgressRegion("Proton", region, outbound)
				if !ok {
					continue
				}
				verified = append(verified, measured)
				continue
			}
			verified = append(verified, region)
		}
	}
	return verified
}

func measuredEgressRegion(provider string, region EgressRegion, outbound model.Outbound) (EgressRegion, bool) {
	countryCode := NormalizeCountryCode(outbound.Country)
	if outbound.LandingIP == "" || len(countryCode) != 2 || !hasLocalizedEgressLocation(countryCode, outbound.Region, outbound.City) {
		return EgressRegion{}, false
	}
	country, province, city := LocalizeEgressLocation(countryCode, outbound.Region, outbound.City)
	region.Name = fmt.Sprintf("%s-%s-%s-%s", provider, country, province, city)
	return region, true
}

func outboundCountryMatchesRegion(outbound model.Outbound, region EgressRegion) bool {
	if region.Code == "sg" {
		return true
	}
	expected := strings.ToUpper(protonCountryCode(region))
	actual := NormalizeCountryCode(outbound.Country)
	return len(expected) == 2 && expected == actual
}

// FindWorkingWireGuardPrivateKey finds an active, valid WireGuard client private key from existing non-WARP endpoints
func FindWorkingWireGuardPrivateKey(singboxConfig *SingBoxConfig, db *gorm.DB) (string, []string) {
	dummyKey := "yBVl8qcgy/OTwV7fZ4bQzeQv5OAR3AJ2C583nN5u218="
	if singboxConfig != nil {
		for _, epRaw := range singboxConfig.Endpoints {
			var epMap map[string]interface{}
			if err := json.Unmarshal(epRaw, &epMap); err == nil {
				if isCloudflareWarpEndpoint(epMap) {
					continue
				}
				pk, _ := epMap["private_key"].(string)
				if pk != "" && pk != dummyKey {
					var addrs []string
					rawAddr := epMap["address"]
					if rawAddr == nil {
						rawAddr = epMap["local_address"]
					}
					if aList, ok := rawAddr.([]interface{}); ok {
						for _, a := range aList {
							if aStr, ok := a.(string); ok {
								addrs = append(addrs, aStr)
							}
						}
					}
					return pk, addrs
				}
			}
		}
	}
	if db != nil {
		var endpoints []model.Endpoint
		_ = db.Where("type = ? OR type = ?", "wireguard", "").Find(&endpoints).Error
		for _, ep := range endpoints {
			if strings.HasPrefix(ep.Tag, "warp") || strings.HasPrefix(ep.Tag, "cf-") {
				continue
			}
			var optMap map[string]interface{}
			if err := json.Unmarshal(ep.Options, &optMap); err == nil {
				pk, _ := optMap["private_key"].(string)
				if pk != "" && pk != dummyKey {
					var addrs []string
					rawAddr := optMap["address"]
					if rawAddr == nil {
						rawAddr = optMap["local_address"]
					}
					if aList, ok := rawAddr.([]interface{}); ok {
						for _, a := range aList {
							if aStr, ok := a.(string); ok {
								addrs = append(addrs, aStr)
							}
						}
					}
					return pk, addrs
				}
			}
		}
	}
	return "", nil
}

func sliceContains(s []string, item string) bool {
	for _, v := range s {
		if v == item {
			return true
		}
	}
	return false
}
