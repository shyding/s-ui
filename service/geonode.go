package service

import (
	"encoding/json"
	"fmt"
	"net"
	"sort"
	"strconv"
	"strings"

	"github.com/alireza0/s-ui/util"
)

// Additional free-proxy candidate sources (2026-12-30): the three
// original feeds pass only ~7% of the strict health probe, so weak
// cities often have no live member. Geonode and Proxifly both ship
// city geolocation; Geonode also reports uptime and last-checked.

type geonodeRecord struct {
	IP        string   `json:"ip"`
	Port      string   `json:"port"`
	Protocols []string `json:"protocols"`
	Country   string   `json:"country"`
	City      string   `json:"city"`
	UpTime    float64  `json:"upTime"`
	Latency   float64  `json:"latency"`
}

func parseGeonodeCandidates(content, subscriptionName string) (*util.SubscriptionResult, bool, error) {
	var envelope struct {
		Data []geonodeRecord `json:"data"`
	}
	if err := json.Unmarshal([]byte(content), &envelope); err != nil || len(envelope.Data) == 0 {
		return nil, false, nil
	}
	if envelope.Data[0].IP == "" || len(envelope.Data[0].Protocols) == 0 {
		return nil, false, nil
	}
	records := envelope.Data
	sort.SliceStable(records, func(i, j int) bool {
		if records[i].UpTime != records[j].UpTime {
			return records[i].UpTime > records[j].UpTime
		}
		return records[i].Latency < records[j].Latency
	})
	result := &util.SubscriptionResult{Format: "geonode-json"}
	seen := make(map[string]struct{}, len(records))
	for _, record := range records {
		port, err := strconv.Atoi(record.Port)
		if err != nil || net.ParseIP(record.IP) == nil || port < 1 || port > 65535 {
			continue
		}
		typ := ""
		for _, proto := range record.Protocols {
			switch strings.ToLower(proto) {
			case "socks5":
				typ = "socks"
			case "https", "http":
				if typ == "" {
					typ = "http"
				}
			}
		}
		country := strings.ToUpper(strings.TrimSpace(record.Country))
		city := strings.TrimSpace(record.City)
		if typ == "" || len(country) != 2 || city == "" {
			continue
		}
		key := fmt.Sprintf("%s:%d", record.IP, port)
		if _, exists := seen[key]; exists {
			continue
		}
		seen[key] = struct{}{}
		tag := fmt.Sprintf("hproxy-%s-%s-gn-%s-%d", strings.ToLower(country), SanitizeTag(city), strings.ReplaceAll(record.IP, ".", "-"), port)
		result.Outbounds = append(result.Outbounds, map[string]interface{}{
			"type": typ, "tag": tag, "server": record.IP, "server_port": port,
			"country": country, "city": city, "region": city,
		})
	}
	if len(result.Outbounds) == 0 {
		return nil, false, nil
	}
	return result, true, nil
}

type proxiflyRecord struct {
	Protocol    string `json:"protocol"`
	IP          string `json:"ip"`
	Port        int    `json:"port"`
	HTTPS       bool   `json:"https"`
	Score       int    `json:"score"`
	Geolocation struct {
		Country string `json:"country"`
		City    string `json:"city"`
	} `json:"geolocation"`
}

func parseProxiflyCandidates(content, subscriptionName string) (*util.SubscriptionResult, bool, error) {
	var records []proxiflyRecord
	if err := json.Unmarshal([]byte(content), &records); err != nil || len(records) == 0 {
		return nil, false, nil
	}
	if records[0].IP == "" || records[0].Protocol == "" || records[0].Geolocation.Country == "" {
		return nil, false, nil
	}
	sort.SliceStable(records, func(i, j int) bool {
		if records[i].HTTPS != records[j].HTTPS {
			return records[i].HTTPS
		}
		return records[i].Score > records[j].Score
	})
	result := &util.SubscriptionResult{Format: "proxifly-json"}
	seen := make(map[string]struct{}, len(records))
	for _, record := range records {
		if net.ParseIP(record.IP) == nil || record.Port < 1 || record.Port > 65535 {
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
		country := strings.ToUpper(strings.TrimSpace(record.Geolocation.Country))
		city := strings.TrimSpace(record.Geolocation.City)
		if len(country) != 2 || city == "" || strings.EqualFold(city, "Unknown") {
			continue
		}
		key := fmt.Sprintf("%s:%d", record.IP, record.Port)
		if _, exists := seen[key]; exists {
			continue
		}
		seen[key] = struct{}{}
		tag := fmt.Sprintf("hproxy-%s-%s-pf-%s-%d", strings.ToLower(country), SanitizeTag(city), strings.ReplaceAll(record.IP, ".", "-"), record.Port)
		result.Outbounds = append(result.Outbounds, map[string]interface{}{
			"type": typ, "tag": tag, "server": record.IP, "server_port": record.Port,
			"country": country, "city": city, "region": city,
		})
		if len(result.Outbounds) >= hproxyCandidateLimit {
			break
		}
	}
	if len(result.Outbounds) == 0 {
		return nil, false, nil
	}
	return result, true, nil
}
