package service

import (
	"encoding/json"
	"fmt"
	"net"
	"strings"

	"github.com/alireza0/s-ui/util"
)

// monosans/proxy-list: hourly re-checked free proxies with GeoLite2
// city geolocation. A third candidate source so weak cities are not
// limited to the HProxy/ProxyScrape inventories.
type monosansRecord struct {
	Protocol string `json:"protocol"`
	Host     string `json:"host"`
	Port     int    `json:"port"`
	Geo      struct {
		Country struct {
			ISOCode string `json:"iso_code"`
		} `json:"country"`
		City struct {
			Names struct {
				EN string `json:"en"`
			} `json:"names"`
		} `json:"city"`
	} `json:"geolocation"`
}

func parseMonosansCandidates(content, subscriptionName string) (*util.SubscriptionResult, bool, error) {
	var records []monosansRecord
	if err := json.Unmarshal([]byte(content), &records); err != nil {
		return nil, false, nil
	}
	if len(records) == 0 || records[0].Host == "" || records[0].Protocol == "" {
		return nil, false, nil
	}
	result := &util.SubscriptionResult{Format: "monosans-json"}
	seen := make(map[string]struct{}, len(records))
	for _, record := range records {
		if net.ParseIP(record.Host) == nil || record.Port < 1 || record.Port > 65535 {
			continue
		}
		var typ string
		switch strings.ToLower(record.Protocol) {
		case "socks5":
			typ = "socks"
		case "http", "https":
			typ = "http"
		default:
			continue
		}
		country := strings.ToUpper(strings.TrimSpace(record.Geo.Country.ISOCode))
		city := strings.TrimSpace(record.Geo.City.Names.EN)
		if len(country) != 2 || city == "" {
			continue
		}
		key := fmt.Sprintf("%s:%d", record.Host, record.Port)
		if _, exists := seen[key]; exists {
			continue
		}
		seen[key] = struct{}{}
		tag := fmt.Sprintf("hproxy-%s-%s-ms-%s-%d", strings.ToLower(country), SanitizeTag(city), strings.ReplaceAll(record.Host, ".", "-"), record.Port)
		result.Outbounds = append(result.Outbounds, map[string]interface{}{
			"type":        typ,
			"tag":         tag,
			"server":      record.Host,
			"server_port": record.Port,
			"country":     country,
			"city":        city,
			"region":      city,
		})
	}
	if len(result.Outbounds) == 0 {
		return nil, false, nil
	}
	return result, true, nil
}
