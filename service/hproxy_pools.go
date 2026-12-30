package service

import (
	"encoding/json"
	"time"
	"fmt"
	"strings"

	"github.com/alireza0/s-ui/database/model"
	"gorm.io/gorm"
)

func hproxyPoolTag(country, city string) string {
	return fmt.Sprintf("hproxy-%s-%s-pool", strings.ToLower(SanitizeTag(country)), strings.ToLower(SanitizeTag(city)))
}

func seedPoolTag(country, region, city string) string {
	return fmt.Sprintf("seed-%s-%s-%s-pool", strings.ToLower(SanitizeTag(country)), strings.ToLower(SanitizeTag(region)), strings.ToLower(SanitizeTag(city)))
}

func EnsureHProxyPoolsInOutbounds(config *SingBoxConfig, db *gorm.DB) {
	if config == nil || db == nil {
		return
	}
	var candidates []model.Outbound
	// HProxy health is based on the real target/TLS probe.  The source feed
	// already supplies geography; landing_ip is optional enrichment and may
	// be empty when third-party geo APIs are blocked.
	// Only members verified in the last 2h: stale "available" rows are
	// mostly dead public proxies and poison the urltest pool.
	if err := db.Where("tag LIKE ? AND available = ? AND last_test_time >= ? AND country <> '' AND region <> '' AND city <> ''", "hproxy-%", true, time.Now().Add(-2*time.Hour).Unix()).Order("last_test_time DESC").Find(&candidates).Error; err != nil {
		return
	}
	groups := make(map[string][]string)
	for _, candidate := range candidates {
		if candidate.Country == "" || candidate.City == "" {
			continue
		}
		poolTag := hproxyPoolTag(candidate.Country, candidate.City)
		if !IsEgressPoolAllowed(poolTag) {
			continue
		}
		if len(groups[poolTag]) < 12 {
			groups[poolTag] = append(groups[poolTag], candidate.Tag)
		}
	}

	filtered := make([]json.RawMessage, 0, len(config.Outbounds))
	for _, raw := range config.Outbounds {
		var item map[string]interface{}
		if json.Unmarshal(raw, &item) == nil {
			if tag, _ := item["tag"].(string); strings.HasPrefix(tag, "hproxy-") && strings.HasSuffix(tag, "-pool") {
				continue
			}
		}
		filtered = append(filtered, raw)
	}
	config.Outbounds = filtered
	for tag, members := range groups {
		if len(members) == 0 {
			continue
		}
		pool, err := BuildUrlTestPoolJsonWithTolerance(tag, members, "1m", 100)
		if err == nil {
			config.Outbounds = append(config.Outbounds, pool)
		}
	}
}

func EnsureSeedPoolInOutbounds(config *SingBoxConfig, db *gorm.DB) {
	if config == nil || db == nil {
		return
	}
	var subscription model.Subscription
	if db.Where("name = ?", "Local v2rayN Seed Nodes").First(&subscription).Error != nil {
		return
	}
	var candidates []model.Outbound
	if err := db.Where("subscription_id = ? AND available = ? AND landing_ip != '' AND country != '' AND region != '' AND city != ''", subscription.Id, true).Find(&candidates).Error; err != nil {
		return
	}
	filtered := make([]json.RawMessage, 0, len(config.Outbounds))
	for _, raw := range config.Outbounds {
		var item map[string]interface{}
		if json.Unmarshal(raw, &item) == nil {
			if tag, _ := item["tag"].(string); strings.HasPrefix(tag, "seed-") && strings.HasSuffix(tag, "-pool") {
				continue
			}
		}
		filtered = append(filtered, raw)
	}
	config.Outbounds = filtered
	groups := make(map[string][]string)
	for _, candidate := range candidates {
		poolTag := seedPoolTag(candidate.Country, candidate.Region, candidate.City)
		if !IsEgressPoolAllowed(poolTag) {
			continue
		}
		if len(groups[poolTag]) < 12 {
			groups[poolTag] = append(groups[poolTag], candidate.Tag)
		}
	}
	for poolTag, members := range groups {
		pool, err := BuildUrlTestPoolJsonWithTolerance(poolTag, members, "1m", 100)
		if err == nil {
			config.Outbounds = append(config.Outbounds, pool)
		}
	}
}
