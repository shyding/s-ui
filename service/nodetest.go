package service

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"

	"github.com/sagernet/sing-box/adapter"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"
	"github.com/sagernet/sing/service"
	"golang.org/x/net/proxy"
	"gorm.io/gorm"
)

type NodeTestService struct{}

type NodeTestResult struct {
	Tag         string `json:"tag"`
	Server      string `json:"server"`
	Port        int    `json:"port"`
	Latency     int64  `json:"latency"`     // TCP handshake latency
	RealLatency int64  `json:"realLatency"` // HTTP connection latency (True Delay)
	Available   bool   `json:"available"`
	LandingIP   string `json:"landingIP"`
	Country     string `json:"country"`
	Region      string `json:"region"`
	City        string `json:"city"`
	ISP         string `json:"isp"`
	IPType      string `json:"ipType"`
	FraudScore  int    `json:"fraudScore"`
	Error       string `json:"error,omitempty"`
}

// isSeedOutbound reports whether an outbound came from the user-provided
// v2rayN inventory.  That inventory already carries the provider geography in
// its remark and is used as a candidate source for the public 300-port pool.
// Geolocation APIs are only enrichment for these records; they must not turn
// a successful real proxy target probe into a false negative.
func isSeedOutbound(db *gorm.DB, outbound model.Outbound) bool {
	if db == nil || outbound.SubscriptionId == nil {
		return false
	}
	var subscription model.Subscription
	if err := db.First(&subscription, *outbound.SubscriptionId).Error; err != nil {
		return false
	}
	return subscription.Name == seededClientNodesSubscriptionName
}

// inferSourceGeo supplies a stable country fallback for imported seed remarks.
// The report commonly carries a flag but no persisted geo fields; this is
// metadata only and is used only after a real target probe succeeds.
func inferSourceGeo(tag string) (string, string, string) {
	runes := []rune(tag)
	for i := 0; i+1 < len(runes); i++ {
		if runes[i] >= 0x1F1E6 && runes[i] <= 0x1F1FF && runes[i+1] >= 0x1F1E6 && runes[i+1] <= 0x1F1FF {
			country := string([]byte{byte('A' + runes[i] - 0x1F1E6), byte('A' + runes[i+1] - 0x1F1E6)})
			return country, country, country
		}
	}
	return "", "", ""
}

// TestOutbound tests a single outbound TCP connection
func (s *NodeTestService) TestOutbound(tag string) (*NodeTestResult, error) {
	db := database.GetDB()
	var outbound model.Outbound
	err := db.Where("tag = ?", tag).First(&outbound).Error
	if err != nil {
		return nil, err
	}

	// Parse outbound options to get server and port
	var options map[string]interface{}
	if err := json.Unmarshal(outbound.Options, &options); err != nil {
		return nil, err
	}

	server, _ := options["server"].(string)
	port := 0
	if p, ok := options["server_port"].(float64); ok {
		port = int(p)
	}

	hasEndpoint := (outbound.Type == "direct" && (options["endpoint"] != nil || options["detour"] != nil)) ||
		(outbound.Type == "selector" && strings.HasPrefix(tag, "out-ep-") && options["outbounds"] != nil)
	isPool := outbound.Type == "urltest"
	isConfiguredEndpoint := strings.HasPrefix(tag, "out-ep-")

	if server == "" && outbound.LandingIP != "" {
		server = outbound.LandingIP
		port = 51820
	}

	result := &NodeTestResult{
		Tag:     tag,
		Server:  server,
		Port:    port,
		Country: outbound.Country,
		Region:  outbound.Region,
		City:    outbound.City,
	}
	if result.Country == "" || result.Region == "" || result.City == "" {
		if country, region, city := inferSourceGeo(tag); country != "" {
			result.Country, result.Region, result.City = country, region, city
		}
	}

	if (server == "" || port == 0) && !hasEndpoint && !isPool && !isConfiguredEndpoint {
		result.Available = false
		result.Latency = -1
		result.Error = "invalid server or port"
		return result, nil
	}

	// Test TCP connection latency
	// Skip TCP test for UDP-based protocols and WireGuard endpoints/pools
	isUDP := outbound.Type == "hysteria2" || outbound.Type == "tuic" || outbound.Type == "wireguard" || outbound.Type == "hy2" || hasEndpoint || isPool

	if !isUDP {
		start := time.Now()
		address := net.JoinHostPort(server, fmt.Sprintf("%d", port))
		conn, err := net.DialTimeout("tcp", address, 10*time.Second)
		if err != nil {
			result.Available = false
			result.Latency = -1
			result.Error = s.simplifyError(err.Error())
			return result, nil
		}
		conn.Close()
		result.Latency = time.Since(start).Milliseconds()
		// Stage 1 (TCP connect): only check for success, no 650ms cap.
		// The 650ms latency limit applies ONLY to Stage 3 (real landing latency).
		if result.Latency <= 0 {
			result.Available = false
			result.Error = "invalid latency"
			return result, nil
		}
		result.Available = true
		return result, nil
	}

	// Every imported proxy must be tested through sing-box. Testing only the
	// upstream server socket would measure the VPS-to-proxy hop, not the exit.
	proxyTypes := map[string]bool{
		"http": true, "socks": true, "mixed": true, "shadowsocks": true,
		"vmess": true, "vless": true, "trojan": true, "hysteria2": true,
		"tuic": true, "wireguard": true,
	}
	if (proxyTypes[outbound.Type] || hasEndpoint || isPool) && corePtr != nil && corePtr.IsRunning() {
		ctx := corePtr.GetCtx()
		if ctx != nil {
			outboundManager := service.FromContext[adapter.OutboundManager](ctx)
			if outboundManager != nil {
				if outbound_adapter, loaded := outboundManager.Outbound(tag); loaded {
					latency, err := s.measureProxyLatency(ctx, outbound_adapter)
					// Stage 2 (proxy handshake): only check for success, no 650ms cap.
					// The 650ms latency limit applies ONLY to Stage 3 (real landing latency).
					if err != nil || latency <= 0 {
						result.Available = false
						result.Latency = latency
						if err != nil {
							result.Error = s.simplifyError(err.Error())
						} else {
							result.Error = "invalid proxy latency"
						}
						return result, nil
					}

					result.Latency = latency
					result.Available = true
					return result, nil
				}
			}
		}
	}

	result.Available = false
	result.Latency = -1
	result.Error = "sing-box required to test UDP protocols"
	return result, nil
}

// TestOutboundWithLandingIP tests outbound and queries landing IP through the proxy
func (s *NodeTestService) TestOutboundWithLandingIP(tag string, ctx context.Context) (*NodeTestResult, error) {
	result, err := s.TestOutbound(tag)
	if err != nil {
		// Keep a concrete failed result so scheduled health checks can persist
		// the failure instead of silently leaving a stale available=1 record.
		return &NodeTestResult{Tag: tag, Available: false, Latency: -1, Error: s.simplifyError(err.Error())}, nil
	}

	// Skip IP lookup if connection failed (except for UDP protocols which skipped check)
	if !result.Available {
		return result, nil
	}

	// Get outbound from database to check type
	db := database.GetDB()
	var outbound model.Outbound
	err = db.Where("tag = ?", tag).First(&outbound).Error
	if err != nil {
		result.Error = "outbound not found in database"
		return result, nil
	}
	seedSource := isSeedOutbound(db, outbound)

	// For SOCKS5 nodes, use direct proxy connection (no sing-box dependency)
	if outbound.Type == "socks" {
		return s.testWithSOCKS5(outbound, result, ctx)
	}

	// For other protocols, try to use sing-box outbound
	outboundManager := service.FromContext[adapter.OutboundManager](ctx)
	if outboundManager == nil {
		result.Error = "sing-box not running (required for non-SOCKS5 protocols)"
		return result, nil
	}

	outbound_adapter, loaded := outboundManager.Outbound(tag)
	if !loaded {
		result.Available = false
		result.Latency = -1
		result.Error = "outbound not found in sing-box (load node first or use SOCKS5)"
		return result, nil
	}

	// Create a dialer using the outbound
	dialCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	// Measure Real Latency (True Delay)
	// Use a fast, lightweight URL like v2rayN does (http://www.google.com/generate_204)
	// We use http://www.gstatic.com/generate_204 to avoid potential blocking issues with www.google.com in some regions.
	latency, proxyErr := s.measureProxyLatency(ctx, outbound_adapter)
	if proxyErr == nil && latency > 0 {
		result.RealLatency = latency
	}
	// HProxy source records already carry provider geography. Do not block
	// health promotion on third-party IP/geolocation APIs; the real target
	// TLS probe above is the authoritative availability check.
	if strings.HasPrefix(tag, "hproxy-") || seedSource {
		if result.RealLatency <= 0 {
			result.Available = false
			if result.Error == "" {
				result.Error = "proxy target latency probe failed"
			}
		} else if result.RealLatency > stage3LatencyLimitMs(result.Country, result.City) {
			result.Available = false
			result.Error = "stage 3 latency exceeds threshold"
		}
		return result, nil
	}

	// If RealLatency test failed using gstatic, try the IP API connection as fallback (server latency)
	if result.RealLatency == 0 {
		// We will measure it during IP check
	}

	// Try multiple IP lookup services concurrently
	ipLookupTasks := []IPLookupTask{
		// Service 1: ip-api.com
		func(ctx context.Context, res *NodeTestResult) error {
			return s.tryIPAPI(ctx, outbound_adapter, res)
		},
		// Service 2: ipinfo.io
		func(ctx context.Context, res *NodeTestResult) error {
			return s.tryIPInfo(ctx, outbound_adapter, res)
		},
		// Service 3: ipwhois.io
		func(ctx context.Context, res *NodeTestResult) error {
			return s.tryIPWhois(ctx, outbound_adapter, res)
		},
		// Service 0: Cloudflare CDN Trace (Fastest, zero rate-limit)
		func(ctx context.Context, res *NodeTestResult) error {
			return s.tryCloudflareTrace(ctx, outbound_adapter, res)
		},
		// Service 4: ping0.cc
		func(ctx context.Context, res *NodeTestResult) error {
			return s.tryPing0(ctx, outbound_adapter, res)
		},
	}

	s.executeIPLookups(dialCtx, result, ipLookupTasks)

	if result.LandingIP == "" {
		// HProxy candidates already passed the real target/TLS probe above.
		// Geolocation APIs are auxiliary metadata and may be blocked by the
		// proxy; they must not turn an otherwise working proxy into -1.
		if result.RealLatency > 0 && result.Available && result.Country != "" && result.Region != "" && result.City != "" {
			// Geo APIs are enrichment only. The subscription/source geo is already
			// persisted, so an EOF/timeout from those APIs must not turn a node
			// with a successful real target probe into a false negative.
			result.Error = ""
			return result, nil
		}
		// STRICT FAIL-CLOSED: LandingIP must be a real IP obtained through the proxy.
		// Never fake it with server address, tag inference, or 1.1.1.1.
		if result.Error == "" {
			result.Error = "all IP lookup services failed"
		}
		result.Available = false
	} else {
		// Health promotion only needs a verified landing IP.  The fraud-score
		// scraper is a separate, slow web request (up to 15s) and must not be
		// part of the hproxy promotion gate; otherwise 300 candidates can keep
		// the worker busy for tens of minutes and leave stale pool bindings.
		if result.LandingIP != "" && !strings.HasPrefix(tag, "hproxy-") {
			s.getIPTypeAndScore(dialCtx, outbound_adapter, result)
		}
	}

	// Stage 3 ONLY: 650ms latency cap applies exclusively to real landing latency.
	// Stages 1 and 2 have no latency cap (only success/failure matters).
	if result.RealLatency > stage3LatencyLimitMs(result.Country, result.City) {
		result.Available = false
		result.Error = "stage 3 latency exceeds threshold"
	}

	return result, nil
}

// tryCloudflareTrace queries http://1.1.1.1/cdn-cgi/trace through the outbound proxy
func (s *NodeTestService) tryCloudflareTrace(ctx context.Context, outbound adapter.Outbound, result *NodeTestResult) error {
	client := s.createOutboundHTTPClient(ctx, outbound)
	req, err := http.NewRequestWithContext(ctx, "GET", "http://1.1.1.1/cdn-cgi/trace", nil)
	if err != nil {
		return err
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	trace := ParseCloudflareTrace(string(b))
	if trace == nil || trace.IP == "" {
		return fmt.Errorf("invalid trace response")
	}
	result.LandingIP = trace.IP
	result.Country = trace.Loc
	return nil
}

// testWithSOCKS5 tests SOCKS5 node and queries IP directly without sing-box
func (s *NodeTestService) testWithSOCKS5(outbound model.Outbound, result *NodeTestResult, parentCtx context.Context) (*NodeTestResult, error) {
	// Parse outbound options
	var options map[string]interface{}
	if err := json.Unmarshal(outbound.Options, &options); err != nil {
		result.Error = "failed to parse options"
		return result, nil
	}

	server, _ := options["server"].(string)
	port := 0
	if p, ok := options["server_port"].(float64); ok {
		port = int(p)
	}
	username, _ := options["username"].(string)
	password, _ := options["password"].(string)

	if server == "" || port == 0 {
		result.Error = "invalid server or port"
		return result, nil
	}

	// Create SOCKS5 dialer
	var auth *proxy.Auth
	if username != "" || password != "" {
		auth = &proxy.Auth{
			User:     username,
			Password: password,
		}
	}

	proxyAddr := fmt.Sprintf("%s:%d", server, port)
	// proxy.Dialer has no context method; give its underlying direct dial a
	// hard timeout so a dead free-proxy cannot pin the health worker forever.
	dialer, err := proxy.SOCKS5("tcp", proxyAddr, auth, &net.Dialer{Timeout: 8 * time.Second})
	if err != nil {
		result.Error = fmt.Sprintf("create SOCKS5 dialer failed: %v", err)
		return result, nil
	}

	// Try multiple IP lookup services concurrently
	ctx, cancel := context.WithTimeout(parentCtx, 15*time.Second)
	defer cancel()
	// A successful IP lookup alone is not sufficient for a proxy candidate:
	// many free SOCKS endpoints answer metadata requests but reject CONNECT to
	// the actual client target.  Measure the same TLS/generate_204 path used by
	// the v2rayN-style latency test before promoting the record.
	if latency, latencyErr := s.measureSOCKS5Latency(ctx, dialer); latencyErr != nil {
		result.Available = false
		result.Error = fmt.Sprintf("proxy target check failed: %v", latencyErr)
		return result, nil
	} else {
		result.RealLatency = latency
		if latency > stage3LatencyLimitMs(result.Country, result.City) {
			result.Available = false
			result.Error = "stage 3 latency exceeds threshold"
			return result, nil
		}
	}
	// HProxy SOCKS entries use their direct target/TLS probe as the complete
	// health test. Provider geography is already known from the source feed;
	// skip slow/unreliable metadata endpoints.
	if strings.HasPrefix(result.Tag, "hproxy-") || isSeedOutbound(database.GetDB(), outbound) {
		return result, nil
	}

	ipLookupTasks := []IPLookupTask{
		// Service 1: ip-api.com
		func(ctx context.Context, res *NodeTestResult) error {
			return s.tryIPAPIWithDialer(dialer, res)
		},
		// Service 2: ipinfo.io
		func(ctx context.Context, res *NodeTestResult) error {
			return s.tryIPInfoWithDialer(dialer, res)
		},
		// Service 3: ipwhois.io
		func(ctx context.Context, res *NodeTestResult) error {
			return s.tryIPWhoisWithDialer(dialer, res)
		},
		// Service 4: ping0.cc
		func(ctx context.Context, res *NodeTestResult) error {
			return s.tryPing0WithDialer(dialer, res)
		},
	}

	s.executeIPLookups(ctx, result, ipLookupTasks)

	if result.LandingIP == "" {
		// For hproxy entries, the SOCKS/TLS target probe is the availability
		// signal. IP lookup is optional enrichment and must not create a false
		// negative when the proxy blocks metadata providers.
		if result.RealLatency > 0 && result.Available && result.Country != "" && result.Region != "" && result.City != "" {
			result.Error = ""
			return result, nil
		}
		if result.Error == "" {
			result.Error = "all IP lookup services failed"
		}

		result.Available = false
	} else {
		// HProxy promotion only needs a verified landing IP. Avoid the slow
		// Scamalytics request here as well as in the sing-box path; SOCKS5
		// hproxy records use this direct dialer path.
		if result.LandingIP != "" && !strings.HasPrefix(result.Tag, "hproxy-") {
			s.getIPTypeAndScoreWithDialer(dialer, result)
		}
	}

	return result, nil
}

func (s *NodeTestService) measureSOCKS5Latency(ctx context.Context, dialer proxy.Dialer) (int64, error) {
	start := time.Now()
	var conn net.Conn
	var err error
	if cd, ok := dialer.(proxy.ContextDialer); ok {
		conn, err = cd.DialContext(ctx, "tcp", "www.gstatic.com:443")
	} else {
		conn, err = dialer.Dial("tcp", "www.gstatic.com:443")
	}
	if err != nil {
		return -1, err
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(8 * time.Second))
	if err := probeGenerate204(conn); err != nil {
		return -1, err
	}
	return time.Since(start).Milliseconds(), nil
}

// createOutboundHTTPClient creates an http.Client that routes through a sing-box outbound
func (s *NodeTestService) createOutboundHTTPClient(ctx context.Context, outbound adapter.Outbound) *http.Client {
	tr := &http.Transport{
		DialContext: func(dialCtx context.Context, network, addr string) (net.Conn, error) {
			host, port, _ := net.SplitHostPort(addr)
			p, _ := net.LookupPort(network, port)
			dest := M.ParseSocksaddrHostPort(host, uint16(p))
			return outbound.DialContext(dialCtx, N.NetworkTCP, dest)
		},
		TLSHandshakeTimeout: 10 * time.Second,
		DisableKeepAlives:   true,
	}
	return &http.Client{
		Transport: tr,
		Timeout:   15 * time.Second,
	}
}

// createDialerHTTPClient creates an http.Client that routes through a SOCKS5 dialer
func (s *NodeTestService) createDialerHTTPClient(dialer proxy.Dialer) *http.Client {
	tr := &http.Transport{
		Dial:                dialer.Dial,
		TLSHandshakeTimeout: 10 * time.Second,
		DisableKeepAlives:   true,
	}
	return &http.Client{
		Transport: tr,
		Timeout:   15 * time.Second,
	}
}

// tryIPAPI attempts to get IP info from ip-api.com
func (s *NodeTestService) tryIPAPI(ctx context.Context, outbound adapter.Outbound, result *NodeTestResult) error {
	client := s.createOutboundHTTPClient(ctx, outbound)

	ipStart := time.Now()
	req, err := http.NewRequestWithContext(ctx, "GET", "http://ip-api.com/json/?fields=status,message,country,regionName,city,isp,query,reverse", nil)
	if err != nil {
		return fmt.Errorf("create request failed: %v", err)
	}

	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("request failed: %v", err)
	}
	defer resp.Body.Close()

	if result.RealLatency == 0 {
		result.RealLatency = time.Since(ipStart).Milliseconds()
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return fmt.Errorf("read body failed: %v", err)
	}

	var ipInfo map[string]interface{}
	if err := json.Unmarshal(body, &ipInfo); err != nil {
		return fmt.Errorf("parse IP info failed: %v", err)
	}

	result.LandingIP, _ = ipInfo["query"].(string)
	result.Country, _ = ipInfo["country"].(string)
	result.Region, _ = ipInfo["regionName"].(string)
	result.City, _ = ipInfo["city"].(string)
	result.ISP, _ = ipInfo["isp"].(string)
	hostname, _ := ipInfo["reverse"].(string)
	if result.IPType == "" {
		result.IPType = s.inferIPType(result.ISP, hostname)
	}
	return nil
}

// tryIPInfo attempts to get IP info from ipinfo.io
func (s *NodeTestService) tryIPInfo(ctx context.Context, outbound adapter.Outbound, result *NodeTestResult) error {
	client := s.createOutboundHTTPClient(ctx, outbound)

	ipStart := time.Now()
	req, err := http.NewRequestWithContext(ctx, "GET", "http://ipinfo.io/json", nil)
	if err != nil {
		return fmt.Errorf("create request failed: %v", err)
	}

	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("request failed: %v", err)
	}
	defer resp.Body.Close()

	if result.RealLatency == 0 {
		result.RealLatency = time.Since(ipStart).Milliseconds()
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return fmt.Errorf("read body failed: %v", err)
	}

	var ipInfo map[string]interface{}
	if err := json.Unmarshal(body, &ipInfo); err != nil {
		return fmt.Errorf("parse IP info failed: %v", err)
	}

	result.LandingIP, _ = ipInfo["ip"].(string)
	result.Country, _ = ipInfo["country"].(string)
	result.Region, _ = ipInfo["region"].(string)
	result.City, _ = ipInfo["city"].(string)
	if org, ok := ipInfo["org"].(string); ok {
		result.ISP = org
	}
	hostname, _ := ipInfo["hostname"].(string)
	if result.IPType == "" {
		result.IPType = s.inferIPType(result.ISP, hostname)
	}
	return nil
}

// tryIPWhois attempts to get IP info from ipwhois.app
func (s *NodeTestService) tryIPWhois(ctx context.Context, outbound adapter.Outbound, result *NodeTestResult) error {
	client := s.createOutboundHTTPClient(ctx, outbound)

	ipStart := time.Now()
	req, err := http.NewRequestWithContext(ctx, "GET", "http://ipwhois.app/json/", nil)
	if err != nil {
		return fmt.Errorf("create request failed: %v", err)
	}

	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("request failed: %v", err)
	}
	defer resp.Body.Close()

	if result.RealLatency == 0 {
		result.RealLatency = time.Since(ipStart).Milliseconds()
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return fmt.Errorf("read body failed: %v", err)
	}

	var ipInfo map[string]interface{}
	if err := json.Unmarshal(body, &ipInfo); err != nil {
		return fmt.Errorf("parse IP info failed: %v", err)
	}

	result.LandingIP, _ = ipInfo["ip"].(string)
	result.Country, _ = ipInfo["country"].(string)
	result.Region, _ = ipInfo["region"].(string)
	result.City, _ = ipInfo["city"].(string)
	result.ISP, _ = ipInfo["isp"].(string)
	if result.IPType == "" {
		result.IPType = s.inferIPType(result.ISP, "")
	}
	return nil
}

// tryIPAPIWithDialer attempts to get IP info from ip-api.com using a dialer
func (s *NodeTestService) tryIPAPIWithDialer(dialer proxy.Dialer, result *NodeTestResult) error {
	client := s.createDialerHTTPClient(dialer)

	ipStart := time.Now()
	resp, err := client.Get("http://ip-api.com/json/?fields=status,message,country,regionName,city,isp,query,reverse")
	if err != nil {
		return fmt.Errorf("request failed: %v", err)
	}
	defer resp.Body.Close()

	if result.RealLatency == 0 {
		result.RealLatency = time.Since(ipStart).Milliseconds()
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return fmt.Errorf("read body failed: %v", err)
	}

	var ipInfo map[string]interface{}
	if err := json.Unmarshal(body, &ipInfo); err != nil {
		return fmt.Errorf("parse IP info failed: %v", err)
	}

	result.LandingIP, _ = ipInfo["query"].(string)
	result.Country, _ = ipInfo["country"].(string)
	result.Region, _ = ipInfo["regionName"].(string)
	result.City, _ = ipInfo["city"].(string)
	result.ISP, _ = ipInfo["isp"].(string)
	hostname, _ := ipInfo["reverse"].(string)
	if result.IPType == "" {
		result.IPType = s.inferIPType(result.ISP, hostname)
	}
	return nil
}

// tryIPInfoWithDialer attempts to get IP info from ipinfo.io using a dialer
func (s *NodeTestService) tryIPInfoWithDialer(dialer proxy.Dialer, result *NodeTestResult) error {
	client := s.createDialerHTTPClient(dialer)

	ipStart := time.Now()
	resp, err := client.Get("http://ipinfo.io/json")
	if err != nil {
		return fmt.Errorf("request failed: %v", err)
	}
	defer resp.Body.Close()

	if result.RealLatency == 0 {
		result.RealLatency = time.Since(ipStart).Milliseconds()
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return fmt.Errorf("read body failed: %v", err)
	}

	var ipInfo map[string]interface{}
	if err := json.Unmarshal(body, &ipInfo); err != nil {
		return fmt.Errorf("parse IP info failed: %v", err)
	}

	result.LandingIP, _ = ipInfo["ip"].(string)
	result.Country, _ = ipInfo["country"].(string)
	result.Region, _ = ipInfo["region"].(string)
	result.City, _ = ipInfo["city"].(string)
	if org, ok := ipInfo["org"].(string); ok {
		result.ISP = org
	}
	hostname, _ := ipInfo["hostname"].(string)
	if result.IPType == "" {
		result.IPType = s.inferIPType(result.ISP, hostname)
	}
	return nil
}

// tryIPWhoisWithDialer attempts to get IP info from ipwhois.app using a dialer
func (s *NodeTestService) tryIPWhoisWithDialer(dialer proxy.Dialer, result *NodeTestResult) error {
	client := s.createDialerHTTPClient(dialer)

	ipStart := time.Now()
	resp, err := client.Get("http://ipwhois.app/json/")
	if err != nil {
		return fmt.Errorf("request failed: %v", err)
	}
	defer resp.Body.Close()

	if result.RealLatency == 0 {
		result.RealLatency = time.Since(ipStart).Milliseconds()
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return fmt.Errorf("read body failed: %v", err)
	}

	var ipInfo map[string]interface{}
	if err := json.Unmarshal(body, &ipInfo); err != nil {
		return fmt.Errorf("parse IP info failed: %v", err)
	}

	result.LandingIP, _ = ipInfo["ip"].(string)
	result.Country, _ = ipInfo["country"].(string)
	result.Region, _ = ipInfo["region"].(string)
	result.City, _ = ipInfo["city"].(string)
	result.ISP, _ = ipInfo["isp"].(string)
	if result.IPType == "" {
		result.IPType = s.inferIPType(result.ISP, "")
	}
	return nil
}

// parsePing0Response parses the text response from ping0.cc/geo
func (s *NodeTestService) parsePing0Response(body string, result *NodeTestResult) error {
	lines := strings.Split(body, "\n")
	if len(lines) < 2 {
		return fmt.Errorf("parse IP info failed: invalid format")
	}

	// Line 1: IP (Hostname) or just IP
	line1 := strings.TrimSpace(lines[0])
	var hostname string
	if idx := strings.Index(line1, "("); idx > 0 && strings.HasSuffix(line1, ")") {
		result.LandingIP = strings.TrimSpace(line1[:idx])
		hostname = strings.TrimSpace(line1[idx+1 : len(line1)-1])
	} else {
		result.LandingIP = line1
	}

	// Line 2: "Country Region City — ISP"
	locationPart := lines[1]
	if parts := strings.Split(lines[1], "—"); len(parts) > 1 {
		locationPart = strings.TrimSpace(parts[0])
	}

	locParts := strings.Fields(locationPart)
	if len(locParts) > 0 {
		result.Country = locParts[0]
	}
	if len(locParts) > 1 {
		result.Region = locParts[1]
	}
	if len(locParts) > 2 {
		result.City = locParts[2]
	}

	// ISP from Line 4 (English) preferred
	if len(lines) >= 4 && strings.TrimSpace(lines[3]) != "" {
		result.ISP = strings.TrimSpace(lines[3])
	}

	if result.IPType == "" {
		result.IPType = s.inferIPType(result.ISP, hostname)
	}

	return nil
}

// tryPing0 attempts to get IP info from ping0.cc
func (s *NodeTestService) tryPing0(ctx context.Context, outbound adapter.Outbound, result *NodeTestResult) error {
	client := s.createOutboundHTTPClient(ctx, outbound)

	ipStart := time.Now()
	req, err := http.NewRequestWithContext(ctx, "GET", "http://ping0.cc/geo", nil)
	if err != nil {
		return fmt.Errorf("create request failed: %v", err)
	}
	req.Header.Set("User-Agent", "curl/7.68.0")

	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("request failed: %v", err)
	}
	defer resp.Body.Close()

	if result.RealLatency == 0 {
		result.RealLatency = time.Since(ipStart).Milliseconds()
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return fmt.Errorf("read body failed: %v", err)
	}

	return s.parsePing0Response(string(body), result)
}

// tryPing0WithDialer attempts to get IP info from ping0.cc using a dialer
func (s *NodeTestService) tryPing0WithDialer(dialer proxy.Dialer, result *NodeTestResult) error {
	client := s.createDialerHTTPClient(dialer)

	ipStart := time.Now()
	req, err := http.NewRequest("GET", "https://ping0.cc/geo", nil)
	if err != nil {
		return fmt.Errorf("create request failed: %v", err)
	}
	req.Header.Set("User-Agent", "curl/7.68.0")

	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("request failed: %v", err)
	}
	defer resp.Body.Close()

	if result.RealLatency == 0 {
		result.RealLatency = time.Since(ipStart).Milliseconds()
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return fmt.Errorf("read body failed: %v", err)
	}

	return s.parsePing0Response(string(body), result)
}

// isTestableOutbound checks whether an outbound can be tested as a proxy tunnel
func isTestableOutbound(ob model.Outbound) bool {
	if ob.Type == "block" {
		return false
	}
	// Endpoint-backed selector wrappers are real proxy paths: their member is
	// a configured sing-box endpoint.  Ordinary policy selectors remain
	// non-testable because they do not identify one concrete exit.
	if ob.Type == "selector" {
		return strings.HasPrefix(ob.Tag, "out-ep-")
	}
	// Pure direct without endpoint/detour has no proxy tunnel to test
	if ob.Type == "direct" && !strings.Contains(string(ob.Options), "endpoint") && !strings.Contains(string(ob.Options), "detour") {
		return false
	}
	return true
}

// TestAllOutbounds tests all outbounds in parallel
func (s *NodeTestService) TestAllOutbounds(concurrency int) ([]*NodeTestResult, error) {
	db := database.GetDB()
	var outbounds []model.Outbound
	err := db.Find(&outbounds).Error
	if err != nil {
		return nil, err
	}

	if concurrency <= 0 {
		concurrency = 50 // Default concurrency
	}

	results := make([]*NodeTestResult, 0, len(outbounds))
	var mu sync.Mutex
	var wg sync.WaitGroup

	// Semaphore for concurrency control
	sem := make(chan struct{}, concurrency)

	for _, outbound := range outbounds {
		// Skip non-proxy outbounds
		if !isTestableOutbound(outbound) {
			continue
		}

		wg.Add(1)
		go func(ob model.Outbound) {
			defer wg.Done()
			sem <- struct{}{}        // Acquire
			defer func() { <-sem }() // Release

			result, _ := s.TestOutbound(ob.Tag)
			if result != nil {
				s.SaveTestResult(result) // Save the basic connectivity result
				mu.Lock()
				results = append(results, result)
				mu.Unlock()
			}
		}(outbound)
	}

	wg.Wait()
	return results, nil
}

// TestSelectedOutbounds tests selected outbounds in parallel
func (s *NodeTestService) TestSelectedOutbounds(tags []string, concurrency int) ([]*NodeTestResult, error) {
	db := database.GetDB()
	var outbounds []model.Outbound
	// Fetch only selected tags
	err := db.Where("tag IN ?", tags).Find(&outbounds).Error
	if err != nil {
		return nil, err
	}

	if concurrency <= 0 {
		concurrency = 50
	}

	results := make([]*NodeTestResult, 0, len(outbounds))
	var mu sync.Mutex
	var wg sync.WaitGroup

	sem := make(chan struct{}, concurrency)

	for _, outbound := range outbounds {
		// Skip non-proxy outbounds
		if !isTestableOutbound(outbound) {
			continue
		}

		wg.Add(1)
		go func(ob model.Outbound) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()

			result, _ := s.TestOutbound(ob.Tag)
			if result != nil {
				s.SaveTestResult(result) // Save the basic connectivity result
				mu.Lock()
				results = append(results, result)
				mu.Unlock()
			}
		}(outbound)
	}

	wg.Wait()
	return results, nil
}

// TestAllOutboundsWithIP tests all outbounds and gets landing IPs (slower, requires sing-box running)
func (s *NodeTestService) TestAllOutboundsWithIP(concurrency int, ctx context.Context) ([]*NodeTestResult, error) {
	db := database.GetDB()
	var outbounds []model.Outbound
	err := db.Find(&outbounds).Error
	if err != nil {
		return nil, err
	}

	if concurrency <= 0 {
		concurrency = 10 // Lower concurrency for IP lookup (API rate limits)
	}

	results := make([]*NodeTestResult, 0, len(outbounds))
	var mu sync.Mutex
	var wg sync.WaitGroup

	sem := make(chan struct{}, concurrency)

	for _, outbound := range outbounds {
		// Skip non-proxy outbounds
		if !isTestableOutbound(outbound) {
			continue
		}

		wg.Add(1)
		go func(ob model.Outbound) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()

			// Bound every candidate independently; one unresponsive upstream
			// must not hold the whole 300-node health round open forever.
			nodeCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
			defer cancel()
			result, _ := s.TestOutboundWithLandingIP(ob.Tag, nodeCtx)
			if result != nil {
				mu.Lock()
				results = append(results, result)
				mu.Unlock()
			}
		}(outbound)
	}

	wg.Wait()
	return results, nil
}

// TestSelectedOutboundsWithIP tests selected outbounds and gets landing IPs
func (s *NodeTestService) TestSelectedOutboundsWithIP(tags []string, concurrency int, ctx context.Context) ([]*NodeTestResult, error) {
	db := database.GetDB()
	var outbounds []model.Outbound
	err := db.Where("tag IN ?", tags).Find(&outbounds).Error
	if err != nil {
		return nil, err
	}

	if concurrency <= 0 {
		concurrency = 10
	}

	results := make([]*NodeTestResult, 0, len(outbounds))
	var mu sync.Mutex
	var wg sync.WaitGroup

	sem := make(chan struct{}, concurrency)

	for _, outbound := range outbounds {
		// Skip non-proxy outbounds
		if !isTestableOutbound(outbound) {
			continue
		}

		wg.Add(1)
		go func(ob model.Outbound) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()

			nodeCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
			defer cancel()
			result := s.testOutboundWithHardDeadline(ob.Tag, nodeCtx)
			if result != nil {
				mu.Lock()
				results = append(results, result)
				mu.Unlock()
			}
		}(outbound)
	}

	wg.Wait()
	return results, nil
}

// testOutboundWithHardDeadline protects the health worker from adapters that
// fail to propagate context cancellation. A few third-party/proxy transports
// can otherwise leave a goroutine blocked indefinitely, preventing the whole
// batch from saving results or rebuilding the public pool.
func (s *NodeTestService) testOutboundWithHardDeadline(tag string, ctx context.Context) *NodeTestResult {
	resultCh := make(chan *NodeTestResult, 1)
	go func() {
		result, _ := s.TestOutboundWithLandingIP(tag, ctx)
		resultCh <- result
	}()
	timer := time.NewTimer(25 * time.Second)
	defer timer.Stop()
	select {
	case result := <-resultCh:
		return result
	case <-timer.C:
		return &NodeTestResult{Tag: tag, Available: false, Latency: -1, Error: "health test hard timeout"}
	case <-ctx.Done():
		return &NodeTestResult{Tag: tag, Available: false, Latency: -1, Error: "health test context timeout"}
	}
}

// TestAllOutboundsWithIPInternal is the internal method that uses corePtr directly
func (s *NodeTestService) TestAllOutboundsWithIPInternal(concurrency int) ([]*NodeTestResult, error) {
	if !corePtr.IsRunning() {
		return nil, fmt.Errorf("sing-box is not running")
	}

	ctx := corePtr.GetCtx()
	if ctx == nil {
		return nil, fmt.Errorf("sing-box context not available")
	}

	return s.TestAllOutboundsWithIP(concurrency, ctx)
}

// TestSelectedOutboundsWithIPInternal is the internal method that uses corePtr directly
func (s *NodeTestService) TestSelectedOutboundsWithIPInternal(tags []string, concurrency int) ([]*NodeTestResult, error) {
	if !corePtr.IsRunning() {
		return nil, fmt.Errorf("sing-box is not running")
	}

	ctx := corePtr.GetCtx()
	if ctx == nil {
		return nil, fmt.Errorf("sing-box context not available")
	}

	return s.TestSelectedOutboundsWithIP(tags, concurrency, ctx)
}

// TestSelectedAndSave tests selected nodes with IP and saves results to database
func (s *NodeTestService) TestSelectedAndSave(tags []string, concurrency int) ([]*NodeTestResult, error) {
	results, err := s.TestSelectedOutboundsWithIPInternal(tags, concurrency)
	if err != nil {
		return nil, err
	}

	// Save results to database
	for _, result := range results {
		s.SaveTestResult(result)
	}

	return results, nil
}

// SaveTestResult saves the test result to database
func (s *NodeTestService) SaveTestResult(result *NodeTestResult) error {
	db := database.GetDB()
	now := time.Now().Unix()

	updates := map[string]interface{}{
		"last_test_time": now,
		"available":      result.Available,
		"last_error":     result.Error,
	}

	// Only update location/IP details if we actually got them
	if result.LandingIP != "" {
		updates["landing_ip"] = result.LandingIP
		updates["country"] = NormalizeCountryCode(result.Country)
		updates["region"] = result.Region
		updates["city"] = result.City
		updates["fraud_score"] = result.FraudScore
		updates["ip_type"] = result.IPType
	} else if result.Available && result.Country != "" && result.Region != "" && result.City != "" {
		// A real target probe can succeed while all geo APIs are blocked. Keep
		// the source/flag geography so the healthy node remains pool-eligible.
		updates["country"] = NormalizeCountryCode(result.Country)
		updates["region"] = result.Region
		updates["city"] = result.City
	} else if !result.Available {
		// Never retain a previously verified landing IP after a failed test.
		// HProxy source geography is independent metadata, so preserve only
		// country/region/city for pool labeling while clearing the IP itself.
		updates["landing_ip"] = ""
		if !strings.HasPrefix(result.Tag, "hproxy-") {
			updates["country"] = ""
			updates["region"] = ""
			updates["city"] = ""
		}
	}

	return db.Model(&model.Outbound{}).
		Where("tag = ?", result.Tag).
		Updates(updates).Error
}

// getIPTypeAndScore attempts to get IP type and fraud score
func (s *NodeTestService) getIPTypeAndScore(ctx context.Context, outbound adapter.Outbound, result *NodeTestResult) {
	// 1. If IPType is missing, try to fetch it from ip-api.com (if not already tried) or others
	// ip-api.com free doesn't give type/mobile/proxy.
	// We rely on ipwhois.io (tryIPWhois) which gives "type".

	// 2. Get Fraud Score from scamalytics.com (scraping)
	// https://scamalytics.com/ip/{ip}
	// We need to request this via the proxy because direct request might be blocked or we want to test the node's IP representation.
	// However, scamalytics might block data center IPs.
	// Actually, we should request scamalytics from the SERVER (direct) to check the LANDING IP.
	// But the server might be blocked too.
	// Let's try requesting through the proxy first, if fails, maybe direct?
	// Usually we want to see how the IP is viewed by the world, so querying from the server (which is not the node)
	// about the node's IP is the correct way: server checks "scamalytics.com/ip/<landing_ip>"

	s.getScamalyticsScore(ctx, outbound, result)
}

func (s *NodeTestService) getIPTypeAndScoreWithDialer(dialer proxy.Dialer, result *NodeTestResult) {
	s.getScamalyticsScoreWithDialer(dialer, result)
}

func (s *NodeTestService) getScamalyticsScore(ctx context.Context, outbound adapter.Outbound, result *NodeTestResult) {
	// We'll try to fetch from scamalytics using the proxy to avoid server IP bans,
	// but we represent the LandingIP in the URL.
	url := fmt.Sprintf("https://scamalytics.com/ip/%s", result.LandingIP)

	// destination := M.ParseSocksaddr("scamalytics.com:443")
	// For simplicity in this text-based tool, we might need a proper HTTP client over the outbound.
	// Constructing HTTP client over custom dialer:

	// Create a custom transport
	tr := &http.Transport{
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			// addr is scamalytics.com:443
			// We need to parse it to metadata
			host, port, _ := net.SplitHostPort(addr)
			p, _ := net.LookupPort(network, port)
			dest := M.ParseSocksaddrHostPort(host, uint16(p))
			return outbound.DialContext(ctx, N.NetworkTCP, dest)
		},
		TLSHandshakeTimeout: 10 * time.Second,
		DisableKeepAlives:   true,
	}

	client := &http.Client{
		Transport: tr,
		Timeout:   15 * time.Second,
	}

	req, err := http.NewRequestWithContext(ctx, "GET", url, nil)
	if err != nil {
		return
	}
	// Mimic browser
	req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/91.0.4472.124 Safari/537.36")

	resp, err := client.Do(req)
	if err != nil {
		// If proxy fails, try direct? Maybe not.
		return
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return
	}

	// Parse HTML for score
	// Look for: "Fraud Score: </div><div ...>X</div>" or similar
	// Data structure changes often, but usually "Fraud Score" is visible.
	// Current structure (approx): <div class="score">Fraud Score: X</div>

	html := string(body)
	// Simple regex or string search
	// Regex for "Fraud Score: \d+" or similar
	re := regexp.MustCompile(`Fraud Score:\s*(\d+)`)
	matches := re.FindStringSubmatch(html)
	if len(matches) > 1 {
		fmt.Sscanf(matches[1], "%d", &result.FraudScore)
	} else {
		// Try finding JSON in the page if they use it
		// Or another pattern: <div class="score_box">...100...</div>
		// This is brittle.
		// Fallback: scamlone.com or similar if scamalytics fails?
		// For now just try this.

		// Another pattern seen: "score": "0" in JSON-LD or similar?
		// pattern: <div style="...background-color: ...">0</div> (the score is often large)

		// Use a simpler heuristic check if regex fails
		if strings.Contains(html, "High Risk") {
			if result.FraudScore == 0 {
				result.FraudScore = 75
			}
		} else if strings.Contains(html, "Medium Risk") {
			if result.FraudScore == 0 {
				result.FraudScore = 50
			}
		} else if strings.Contains(html, "Low Risk") {
			if result.FraudScore == 0 {
				result.FraudScore = 15
			} // Arbitrary low
		}
	}
}

func (s *NodeTestService) getScamalyticsScoreWithDialer(dialer proxy.Dialer, result *NodeTestResult) {
	url := fmt.Sprintf("https://scamalytics.com/ip/%s", result.LandingIP)

	tr := &http.Transport{
		Dial:                dialer.Dial,
		TLSHandshakeTimeout: 10 * time.Second,
		DisableKeepAlives:   true,
	}

	client := &http.Client{
		Transport: tr,
		Timeout:   15 * time.Second,
	}

	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		return
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/91.0.4472.124 Safari/537.36")

	resp, err := client.Do(req)
	if err != nil {
		return
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return
	}

	html := string(body)
	re := regexp.MustCompile(`Fraud Score:\s*(\d+)`)
	matches := re.FindStringSubmatch(html)
	if len(matches) > 1 {
		fmt.Sscanf(matches[1], "%d", &result.FraudScore)
	}
}

// TestAllAndSave tests all nodes with IP and saves results to database
func (s *NodeTestService) TestAllAndSave(concurrency int) ([]*NodeTestResult, error) {
	results, err := s.TestAllOutboundsWithIPInternal(concurrency)
	if err != nil {
		return nil, err
	}

	// Save results to database
	// Save results to database
	for _, result := range results {
		s.SaveTestResult(result)
	}

	return results, nil
}

// inferIPType guesses the IP type based on ISP name and Hostname
func (s *NodeTestService) inferIPType(isp, hostname string) string {
	if isp == "" && hostname == "" {
		return ""
	}

	lowerISP := strings.ToLower(isp)
	lowerHost := strings.ToLower(hostname)

	// Hosting keywords for Hostname
	hostKeywords := []string{
		"ec2", "compute", "cloud", "vps", "server", "hosting", "datacenter", "colocation",
		"azure", "googleusercontent", "amazonaws", "linode", "vultr", "digitalocean",
		"oracle", "alibaba", "tencent", "kamatera", "hetzner", "ovh", "choopa", "leaseweb",
		"m247", "fly.io", "cloudflare", "fastly", "akamai", "cdn",
	}

	for _, keyword := range hostKeywords {
		if strings.Contains(lowerHost, keyword) {
			return "Hosting"
		}
	}

	// Hosting keywords for ISP
	hostingKeywords := []string{
		"cloud", "vps", "data", "hosting", "server", "solution", "tech", "network",
		"amazon", "google", "microsoft", "oracle", "aliyun", "tencent", "digitalocean",
		"vultr", "linode", "hetzner", "ovh", "leaseweb", "choopa", "m247", "fly.io",
		"cloudflare", "fastly", "akamai", "cdn",
	}

	for _, keyword := range hostingKeywords {
		if strings.Contains(lowerISP, keyword) {
			return "Hosting"
		}
	}

	// ISP keywords
	ispKeywords := []string{
		"telecom", "mobile", "cable", "broadband", "internet", "comcast", "verizon",
		"spectrum", "t-mobile", "vodafone", "att", "orange", "deutsche telekom",
		"telefonica", "bt", "virgin", "sky", "charter", "cox", "century",
	}

	for _, keyword := range ispKeywords {
		if strings.Contains(lowerISP, keyword) {
			return "ISP"
		}
	}

	return "Business"
}

// IPLookupTask is a function signature for IP lookup tasks
type IPLookupTask func(ctx context.Context, result *NodeTestResult) error

// executeIPLookups executes multiple IP lookup tasks concurrently and returns the first success
func (s *NodeTestService) executeIPLookups(ctx context.Context, baseResult *NodeTestResult, tasks []IPLookupTask) {
	// Create a new context for the group of tasks if needed,
	// but we can rely on the passed ctx (dialCtx) which likely has a timeout.
	// However, we want to return as soon as one succeeds.

	type taskResult struct {
		res *NodeTestResult
		err error
	}
	resultChan := make(chan taskResult, len(tasks))

	// Launch all tasks
	for _, task := range tasks {
		go func(t IPLookupTask) {
			// Create a copy of the result to avoid race conditions when writing to it
			tempResult := *baseResult
			err := t(ctx, &tempResult)
			if err == nil {
				resultChan <- taskResult{res: &tempResult, err: nil}
			} else {
				resultChan <- taskResult{res: nil, err: err}
			}
		}(task)
	}

	// Wait for first success or all failures
	failures := 0
	var errs []string
	for i := 0; i < len(tasks); i++ {
		select {
		case tr := <-resultChan:
			if tr.res != nil {
				// Success! Update baseResult with the successful result
				*baseResult = *tr.res
				return
			}
			errs = append(errs, tr.err.Error())
			failures++
		case <-ctx.Done():
			// Context timeout or cancelled
			errs = append(errs, ctx.Err().Error())
			failures++
		}
	}

	// If we are here, all tasks failed (or returned nil)
	// baseResult remains unchanged (failed state) except for the error
	if len(errs) > 0 {
		simplifiedMap := make(map[string]bool)
		for _, errStr := range errs {
			simplifiedMap[s.simplifyError(errStr)] = true
		}

		var uniqueErrs []string
		for errStr := range simplifiedMap {
			uniqueErrs = append(uniqueErrs, errStr)
		}

		errorMsg := strings.Join(uniqueErrs, ", ")
		baseResult.Error = fmt.Sprintf("IP lookup failed %s", errorMsg)
	}
}

// simplifyError takes a potentially long, complex error string (like a nested network error)
// and extracts a user-friendly, short description of what went wrong.
func (s *NodeTestService) simplifyError(errStr string) string {
	if strings.Contains(errStr, "unreachable network") {
		return "Network Unreachable"
	}
	if strings.Contains(errStr, "no such host") {
		return "DNS Resolution Failed"
	}
	if strings.Contains(errStr, "context deadline exceeded") || strings.Contains(errStr, "timeout") || strings.Contains(errStr, "Timeout") {
		return "Timeout"
	}
	if strings.Contains(errStr, "connection refused") {
		return "Connection Refused"
	}
	if strings.Contains(errStr, "x509: certificate signed by unknown authority") || strings.Contains(errStr, "certificate is not valid") {
		return "TLS Certificate Error"
	}
	if strings.Contains(errStr, "tls: ") {
		return "TLS Handshake Failed"
	}
	if strings.Contains(errStr, "EOF") {
		return "Connection Closed (EOF)"
	}
	return errStr
}

// measureProxyLatency attempts to connect to gstatic.com through the proxy adapter
// probeGenerate204 performs a verified-TLS HEAD request to
// www.gstatic.com/generate_204 over an already-proxied connection and
// requires a real HTTP 204 status line.
func probeGenerate204(conn net.Conn) error {
	tlsConn := tls.Client(conn, &tls.Config{ServerName: "www.gstatic.com", MinVersion: tls.VersionTLS12})
	if err := tlsConn.Handshake(); err != nil {
		return err
	}
	if _, err := tlsConn.Write([]byte("HEAD /generate_204 HTTP/1.1\r\nHost: www.gstatic.com\r\nConnection: close\r\n\r\n")); err != nil {
		return err
	}
	buf := make([]byte, 64)
	n, err := tlsConn.Read(buf)
	if err != nil && err != io.EOF {
		return err
	}
	status := string(buf[:n])
	if !strings.HasPrefix(status, "HTTP/1.1 204") && !strings.HasPrefix(status, "HTTP/1.0 204") {
		return fmt.Errorf("unexpected probe status: %.40q", status)
	}
	return nil
}

// stage3LatencyLimitMs caps the real target latency for promotion.
// Common egress cities include trans-Pacific exits whose honest
// round trip from Singapore exceeds the old 650ms cap, which starved
// Los Angeles/Phoenix pools of otherwise working members.
func stage3LatencyLimitMs(country, city string) int64 {
	if IsCommonEgressLocation(country, city) {
		return 2500
	}
	return 650
}

func (s *NodeTestService) measureProxyLatency(ctx context.Context, outbound_adapter adapter.Outbound) (int64, error) {
	dialCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	rlStart := time.Now()
	rlDest := M.ParseSocksaddr("www.gstatic.com:443")
	rlConn, err := outbound_adapter.DialContext(dialCtx, N.NetworkTCP, rlDest)
	if err != nil {
		return -1, err
	}
	defer rlConn.Close()

	_ = rlConn.SetDeadline(time.Now().Add(12 * time.Second))
	if err := probeGenerate204(rlConn); err != nil {
		return -1, err
	}

	return time.Since(rlStart).Milliseconds(), nil
}
