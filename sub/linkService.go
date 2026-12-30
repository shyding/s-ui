package sub

import (
	"bufio"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
	"github.com/alireza0/s-ui/logger"
	"github.com/alireza0/s-ui/service"
	"github.com/alireza0/s-ui/util"
)

type Link struct {
	Type   string `json:"type"`
	Remark string `json:"remark"`
	Uri    string `json:"uri"`
}

type LinkService struct {
}

// Per-group node caps for subscription generation.
// A group is one (provider, country, region, city) combination.
// - SUI (VPS direct egress): up to MaxNodesPerCityGroupSUI (multi-protocol inbounds on one VPS)
// - Seed: up to MaxNodesPerCityGroupSeed
// - HProxy / Cloudflare / others: up to MaxNodesPerCityGroup (default)
// Total subscription is hard-capped at MaxTotalNodes (1300) regardless of
// per-group caps. Priority when trimming: SUI > Seed > others (by health score).
const (
	MaxNodesPerCityGroup     = 18
	MaxNodesPerCityGroupSUI  = 50
	MaxNodesPerCityGroupSeed = 50
	MaxTotalNodes            = 1300
)

type CandidateNode struct {
	Uri      string
	Protocol string
	Provider string
	Country  string
	Region   string
	City     string
	Priority int
	Speed    float64
	Latency  int64
	NodeKey  string
}

func (c *CandidateNode) GroupKey() string {
	prov := service.NormalizeProvider(c.Provider)
	country, region, city := service.LocalizeEgressLocation(c.Country, c.Region, c.City)
	return fmt.Sprintf("%s-%s-%s-%s", prov, country, region, city)
}

func getProtocolPriority(proto string) int {
	switch strings.ToLower(proto) {
	case "hysteria2", "hy2":
		return 100
	case "tuic":
		return 90
	case "vless":
		return 80
	case "trojan":
		return 70
	case "vmess":
		return 60
	case "ss", "shadowsocks":
		return 50
	default:
		return 40
	}
}

// inboundRealityCache caches port -> reality config (pbk, sid, sni, fp) to avoid per-URI DB queries
var inboundRealityCache = struct {
	sync.RWMutex
	data map[string]map[string]string
}{data: make(map[string]map[string]string)}

func getInboundReality(port string) map[string]string {
	inboundRealityCache.RLock()
	if r, ok := inboundRealityCache.data[port]; ok {
		inboundRealityCache.RUnlock()
		return r
	}
	inboundRealityCache.RUnlock()

	db := database.GetDB()
	if db == nil {
		return nil
	}
	var inbound model.Inbound
	if err := db.Where("tag LIKE ?", "%-"+port).First(&inbound).Error; err != nil {
		return nil
	}
	var opts map[string]interface{}
	if err := json.Unmarshal(inbound.Options, &opts); err != nil {
		return nil
	}
	tlsCfg, _ := opts["tls"].(map[string]interface{})
	if tlsCfg == nil {
		return nil
	}
	realityCfg, _ := tlsCfg["reality"].(map[string]interface{})
	if realityCfg == nil {
		return nil
	}
	enabled, _ := realityCfg["enabled"].(bool)
	if !enabled {
		return nil
	}
	result := make(map[string]string)
	// Derive public key from private key
	if privKey, ok := realityCfg["private_key"].(string); ok && privKey != "" {
		if pubKey := deriveRealityPublicKey(privKey); pubKey != "" {
			result["pbk"] = pubKey
		}
	}
	// Short ID (use first one)
	if sids, ok := realityCfg["short_id"].([]interface{}); ok && len(sids) > 0 {
		if sid, ok := sids[0].(string); ok {
			result["sid"] = sid
		}
	}
	// SNI/server name
	if sni, ok := tlsCfg["server_name"].(string); ok {
		result["sni"] = sni
	}
	// Fingerprint (default chrome if not specified)
	result["fp"] = "chrome"
	if fp, ok := tlsCfg["fingerprint"].(string); ok && fp != "" {
		result["fp"] = fp
	}

	inboundRealityCache.Lock()
	inboundRealityCache.data[port] = result
	inboundRealityCache.Unlock()
	return result
}

// deriveRealityPublicKey derives the X25519 public key from a base64url private key
func deriveRealityPublicKey(privB64 string) string {
	return service.DeriveRealityPublicKey(privB64)
}

// fixSUIReality corrects the URI REALITY params (pbk, sid, sni, fp) based on the
// inbound's actual config in the database. Stored links can be stale after key
// rotation, causing REALITY handshake failures (client -1).
// fixSUIRealityToTLS converts REALITY URIs to standard TLS URIs.
// The server-side has been migrated from REALITY to TLS (see migrateRealityToTLS),
// so the published URI must reflect security=tls instead of security=reality.
func fixSUIRealityToTLS(uri string) string {
	if !strings.Contains(uri, "security=reality") {
		return uri
	}
	u, err := url.Parse(uri)
	if err != nil {
		return uri
	}
	// Only convert the 4 migrated ports
	port := u.Port()
	if port != "54161" && port != "54162" && port != "54163" && port != "54164" {
		return uri
	}
	q := u.Query()
	q.Set("security", "tls")
	q.Set("sni", "dash.icta.top")
	// Remove REALITY-specific params
	q.Del("pbk")
	q.Del("sid")
	q.Del("fp")
	q.Del("spx")
	q.Del("flow")
	u.RawQuery = q.Encode()
	logger.Infof("Converted SUI REALITY URI to TLS for port %s", port)
	return u.String()
}

// fixSUIRealityFlow ensures REALITY URIs do NOT have flow=xtls-rprx-vision.
// Sing-box server may not support XTLS-Vision; the flow param breaks the handshake.
func fixSUIRealityFlow(uri string) string {
	if !strings.Contains(uri, "security=reality") {
		return uri
	}
	u, err := url.Parse(uri)
	if err != nil {
		return uri
	}
	q := u.Query()
	if q.Get("flow") != "" {
		q.Del("flow")
		u.RawQuery = q.Encode()
		logger.Infof("Fixed SUI reality flow for %s: removed flow param (sing-box compat)", u.Port())
		return u.String()
	}
	return uri
}

func fixSUIReality(uri string) string {
	// Fast path: only process vless/trojan with security=reality
	if !strings.Contains(uri, "security=reality") {
		return uri
	}
	// Extract port using string manipulation (more reliable than url.Parse for custom schemes)
	// Format: scheme://user@host:port?query#fragment
	atIdx := strings.Index(uri, "@")
	if atIdx == -1 {
		return uri
	}
	colonIdx := strings.Index(uri[atIdx:], ":")
	if colonIdx == -1 {
		return uri
	}
	colonIdx += atIdx
	// Port ends at ? or # or end
	portEnd := len(uri)
	for i, c := range uri[colonIdx+1:] {
		if c == '?' || c == '#' || c == '/' {
			portEnd = colonIdx + 1 + i
			break
		}
	}
	port := uri[colonIdx+1 : portEnd]
	if port == "" {
		return uri
	}
	reality := getInboundReality(port)
	if reality == nil {
		return uri
	}
	// Update query params using string replacement (preserve original encoding)
	changed := false
	for key, newVal := range reality {
		// Find key= in query string
		// Query starts after ? and ends at #
		qStart := strings.Index(uri, "?")
		if qStart == -1 {
			break
		}
		qEnd := strings.Index(uri[qStart:], "#")
		if qEnd == -1 {
			qEnd = len(uri)
		} else {
			qEnd += qStart
		}
		query := uri[qStart+1 : qEnd]
		// Replace key=oldval with key=newval
		parts := strings.Split(query, "&")
		for i, p := range parts {
			if strings.HasPrefix(p, key+"=") {
				oldVal := p[len(key)+1:]
				if oldVal != newVal {
					parts[i] = key + "=" + newVal
					changed = true
				}
				break
			}
		}
		if changed {
			newQuery := strings.Join(parts, "&")
			uri = uri[:qStart+1] + newQuery + uri[qEnd:]
		}
	}
	if changed {
		logger.Infof("Fixed SUI REALITY params for port %s", port)
	}
	return uri
}

func getInboundTransport(port string) map[string]interface{} {
	db := database.GetDB()
	if db == nil {
		return nil
	}
	var inbound model.Inbound
	if err := db.Where("tag LIKE ?", "%-"+port).First(&inbound).Error; err != nil {
		return nil
	}
	var opts map[string]interface{}
	if err := json.Unmarshal(inbound.Options, &opts); err != nil {
		return nil
	}
	// Return an empty map for a real inbound without transport. This is
	// different from nil (which means the port was not found), and lets the
	// URI fixer correct stale `type=ws/grpc/httpupgrade` values back to tcp.
	transport, _ := opts["transport"].(map[string]interface{})
	if transport == nil {
		transport = map[string]interface{}{}
	}
	return transport
}

// fixSUITransport corrects the URI transport params based on the inbound's
// actual config in the database. Stored links can be stale (e.g., type=tcp
// for a ws inbound), causing client -1.
func fixSUITransport(uri string) string {
	u, err := url.Parse(uri)
	if err != nil {
		return uri
	}
	port := u.Port()
	if port == "" {
		return uri
	}
	transport := getInboundTransport(port)
	if transport == nil {
		return uri
	}
	transportType, _ := transport["type"].(string)
	if transportType == "" {
		transportType = "tcp"
	}
	// Fix the transport type in URI
	q := u.Query()
	currentType := q.Get("type")
	typeChanged := currentType != transportType
	if typeChanged {
		q.Set("type", transportType)
	}
	// Always sync transport-specific params (path/host/serviceName),
	// even if type matches, because stored URIs may have stale values.
	// This fixes client -1 caused by mismatched transport params.
	paramsSynced := false
	// Xray httpupgrade/ws require ALPN http/1.1; grpc requires h2.
	// Stored links carry "h2,http/1.1" for every transport.
	switch transportType {
	case "ws", "httpupgrade":
		if q.Get("alpn") != "http/1.1" {
			q.Set("alpn", "http/1.1")
			paramsSynced = true
		}
	case "grpc":
		if q.Get("alpn") != "h2" {
			q.Set("alpn", "h2")
			paramsSynced = true
		}
	}
	switch transportType {
	case "ws":
		if path, ok := transport["path"].(string); ok && path != "" {
			if q.Get("path") != path {
				q.Set("path", path)
				paramsSynced = true
			}
		}
		host := ""
		if headers, ok := transport["headers"].(map[string]interface{}); ok {
			host, _ = headers["Host"].(string)
		}
		if host == "" {
			// Without a Host header the WS upgrade is rejected by the
			// inbound (client shows latency but cannot open Google).
			host = service.SUIServerName
		}
		if q.Get("host") != host {
			q.Set("host", host)
			paramsSynced = true
		}
	case "grpc":
		if sn, ok := transport["service_name"].(string); ok && sn != "" {
			if q.Get("serviceName") != sn {
				q.Set("serviceName", sn)
				paramsSynced = true
			}
		}
	case "httpupgrade":
		if path, ok := transport["path"].(string); ok && path != "" {
			if q.Get("path") != path {
				q.Set("path", path)
				paramsSynced = true
			}
		}
		host, _ := transport["host"].(string)
		if host == "" {
			host = service.SUIServerName
		}
		if q.Get("host") != host {
			q.Set("host", host)
			paramsSynced = true
		}
	}
	if !typeChanged && !paramsSynced {
		return uri // already correct
	}
	u.RawQuery = q.Encode()
	logger.Infof("Fixed SUI transport for port %s: type %s -> %s, params synced: %v", port, currentType, transportType, paramsSynced)
	return u.String()
}

// fixSUISecurity ensures the URI security parameter matches the inbound's TLS config.
// Plain (non-TLS) inbounds need explicit security=none, otherwise clients may default to TLS.
func fixSUISecurity(uri string) string {
	// Skip protocols that don't use the security query param.
	// Adding ?security=... corrupts the URI and breaks downstream parsing.
	if strings.HasPrefix(uri, "ss://") ||
		strings.HasPrefix(uri, "hysteria2://") ||
		strings.HasPrefix(uri, "socks5://") ||
		strings.HasPrefix(uri, "socks://") {
		return uri
	}
	u, err := url.Parse(uri)
	if err != nil {
		return uri
	}
	port := u.Port()
	if port == "" {
		return uri
	}
	// Get inbound TLS config
	tlsEnabled := getInboundTLSEnabled(port)
	if tlsEnabled == nil {
		return uri // unknown, don't change
	}
	q := u.Query()
	currentSecurity := q.Get("security")
	if *tlsEnabled {
		// TLS enabled: ensure security is tls or reality (don't override reality)
		if currentSecurity == "" || currentSecurity == "none" {
			// Check if it's reality
			if strings.Contains(uri, "pbk=") {
				q.Set("security", "reality")
			} else {
				q.Set("security", "tls")
			}
			u.RawQuery = q.Encode()
			logger.Infof("Fixed SUI security for port %s: -> %s", port, q.Get("security"))
			return u.String()
		}
	} else {
		// TLS disabled (plain): ensure security=none
		if currentSecurity != "none" {
			q.Set("security", "none")
			u.RawQuery = q.Encode()
			logger.Infof("Fixed SUI security for port %s: -> none (plain)", port)
			return u.String()
		}
	}
	return uri
}

// fixSUIHysteria2 ensures the HY2 URI has the correct sni param from the inbound's TLS config.
// Missing sni causes client -1.
func fixSUIHysteria2(uri string) string {
	if !strings.HasPrefix(uri, "hysteria2://") {
		return uri
	}
	u, err := url.Parse(uri)
	if err != nil {
		return uri
	}
	port := u.Port()
	if port == "" {
		return uri
	}
	// Get inbound TLS server_name
	db := database.GetDB()
	if db == nil {
		return uri
	}
	var inbound model.Inbound
	if err := db.Where("tag LIKE ?", "%-"+port).First(&inbound).Error; err != nil {
		return uri
	}
	var opts map[string]interface{}
	if err := json.Unmarshal(inbound.Options, &opts); err != nil {
		return uri
	}
	tlsCfg, _ := opts["tls"].(map[string]interface{})
	if tlsCfg == nil {
		return uri
	}
	serverName, _ := tlsCfg["server_name"].(string)
	if serverName == "" {
		return uri
	}
	q := u.Query()
	changed := false
	if q.Get("sni") != serverName {
		q.Set("sni", serverName)
		changed = true
	}
	// Force insecure=0 to match working 54153 (insecure=1 may cause client issues)
	if q.Get("insecure") == "1" {
		q.Set("insecure", "0")
		changed = true
	}
	if q.Get("alpn") != "h3" {
		q.Set("alpn", "h3")
		changed = true
	}
	if changed {
		u.RawQuery = q.Encode()
		logger.Infof("Fixed SUI hysteria2 for port %s: sni=%s insecure=0", port, serverName)
		return u.String()
	}
	return uri
}

// fixSUITUICALPN ensures TUIC clients offer HTTP/3 ALPN during QUIC TLS.
// Without h3, the server rejects the connection with
// "tls: server did not select an ALPN protocol".
func fixSUITUICALPN(uri string) string {
	if !strings.HasPrefix(strings.ToLower(uri), "tuic://") {
		return uri
	}
	u, err := url.Parse(uri)
	if err != nil {
		return uri
	}
	q := u.Query()
	if q.Get("alpn") == "h3" {
		return uri
	}
	q.Set("alpn", "h3")
	u.RawQuery = q.Encode()
	logger.Infof("Fixed SUI TUIC ALPN for port %s: alpn=h3", u.Port())
	return u.String()
}

// hysteria2PasswordFromClientConfig returns the same per-client password used
// by InboundService.fetchUsers when it builds the running Hysteria2 inbounds.
// Stored links can outlive a client password change, so the subscription must
// not trust their userinfo.
func hysteria2PasswordFromClientConfig(clientConfig *json.RawMessage) string {
	if clientConfig == nil || len(*clientConfig) == 0 {
		return ""
	}
	var config struct {
		Hysteria2 struct {
			Password string `json:"password"`
		} `json:"hysteria2"`
	}
	if err := json.Unmarshal(*clientConfig, &config); err != nil {
		return ""
	}
	return config.Hysteria2.Password
}

// fixSUIHysteria2Auth synchronizes a stale stored URI with the client's
// current Hysteria2 credential. url.User deliberately escapes characters that
// have special meaning in URI userinfo while preserving them after decoding.
func fixSUIHysteria2Auth(uri string, password string) string {
	if password == "" || (!strings.HasPrefix(uri, "hysteria2://") && !strings.HasPrefix(uri, "hy2://")) {
		return uri
	}
	u, err := url.Parse(uri)
	if err != nil {
		return uri
	}
	if u.User != nil && u.User.Username() == password {
		return uri
	}
	u.User = url.User(password)
	logger.Infof("Synchronized SUI Hysteria2 authentication for port %s", u.Port())
	return u.String()
}

// fixSOCKSAuth ensures the SOCKS URI auth matches both the inbound config and
// the current client's mixed/socks credentials.  A stale stored URI can be
// syntactically valid yet fail with -1 when the client password was rotated.
// Users are injected by InboundService from Client.Config at runtime, not Options.
func fixSOCKSAuth(uri string, clientConfig *json.RawMessage) string {
	if !strings.HasPrefix(uri, "socks5://") && !strings.HasPrefix(uri, "socks://") {
		return uri
	}
	u, err := url.Parse(uri)
	if err != nil {
		return uri
	}
	port := u.Port()
	if port == "" {
		return uri
	}
	db := database.GetDB()
	if db == nil {
		return uri
	}
	var inbound model.Inbound
	if err := db.Where("tag LIKE ?", "%-"+port).First(&inbound).Error; err != nil {
		return uri
	}
	if inbound.Type != "socks" && inbound.Type != "mixed" {
		return uri
	}
	// Keep this aligned with the explicit unauthenticated case in addUsers.
	if inbound.Type == "socks" && strings.HasPrefix(inbound.Tag, "coverage-socks-") {
		u.User = nil
		return u.String()
	}
	if clientConfig != nil && len(*clientConfig) > 0 {
		var cfg map[string]map[string]interface{}
		if json.Unmarshal(*clientConfig, &cfg) == nil {
			userCfg := cfg[inbound.Type]
			if inbound.Type == "mixed" && userCfg == nil {
				userCfg = cfg["socks"]
			}
			username, _ := userCfg["username"].(string)
			password, _ := userCfg["password"].(string)
			if username != "" {
				u.User = url.UserPassword(username, password)
				return u.String()
			}
		}
	}
	return uri
}

// getInboundTLSEnabled returns whether TLS is enabled for the inbound on the given port.
// Returns nil if unknown.
func getInboundTLSEnabled(port string) *bool {
	db := database.GetDB()
	if db == nil {
		return nil
	}
	var inbound model.Inbound
	if err := db.Where("tag LIKE ?", "%-"+port).First(&inbound).Error; err != nil {
		return nil
	}
	var opts map[string]interface{}
	if err := json.Unmarshal(inbound.Options, &opts); err != nil {
		return nil
	}
	tlsCfg, _ := opts["tls"].(map[string]interface{})
	if tlsCfg == nil {
		result := false
		return &result
	}
	enabled, _ := tlsCfg["enabled"].(bool)
	return &enabled
}

// fixVLESSFlow removes the flow param from VLESS URIs if the inbound doesn't support it.
// A stale flow=xtls-rprx-vision in the URI causes "flow mismatch" handshake failures.
func fixVLESSFlow(uri string) string {
	if !strings.HasPrefix(uri, "vless://") {
		return uri
	}
	u, err := url.Parse(uri)
	if err != nil {
		return uri
	}
	port := u.Port()
	if port == "" {
		return uri
	}
	q := u.Query()
	flow := q.Get("flow")
	if flow == "" {
		return uri // No flow in URI, nothing to fix
	}
	// Check if inbound supports flow
	if getInboundVLESSFlow(port) == "" {
		// Inbound doesn't support flow, remove it from URI
		q.Del("flow")
		u.RawQuery = q.Encode()
		logger.Info("fixVLESSFlow: port " + port + " removed stale flow=" + flow)
		return u.String()
	}
	return uri
}

// getInboundVLESSFlow returns the flow configured for the VLESS inbound, or "" if none.
func getInboundVLESSFlow(port string) string {
	db := database.GetDB()
	if db == nil {
		return ""
	}
	var inbound model.Inbound
	if err := db.Where("tag LIKE ?", "%-"+port).First(&inbound).Error; err != nil {
		return ""
	}
	var opts map[string]interface{}
	if err := json.Unmarshal(inbound.Options, &opts); err != nil {
		return ""
	}
	// Check top-level flow
	if flow, _ := opts["flow"].(string); flow != "" {
		return flow
	}
	// Check users[0].flow
	if users, ok := opts["users"].([]interface{}); ok && len(users) > 0 {
		if user, ok := users[0].(map[string]interface{}); ok {
			if flow, _ := user["flow"].(string); flow != "" {
				return flow
			}
		}
	}
	return ""
}

// fixVMessPort ensures VMess JSON port is a number, not a string.

// fixSSMethod syncs the SS method and password from the inbound config.
// Some stored SS links advertise "2022-blake3-aes-128-gcm" with a wrong
// password, but the actual inbound uses aes-256-gcm/aes-128-gcm with a
// different password. The client tries the wrong cipher/password and fails.
func fixSSMethod(uri string) string {
	if !strings.HasPrefix(uri, "ss://") {
		return uri
	}
	hashIdx := strings.LastIndex(uri, "#")
	uriNoFrag := uri
	if hashIdx > 0 {
		uriNoFrag = uri[:hashIdx]
	}
	atIdx := strings.LastIndex(uriNoFrag, "@")
	if atIdx < 0 {
		return uri
	}
	hostPort := uriNoFrag[atIdx+1:]
	colonIdx := strings.LastIndex(hostPort, ":")
	if colonIdx < 0 {
		return uri
	}
	port := hostPort[colonIdx+1:]
	if qIdx := strings.Index(port, "?"); qIdx > 0 {
		port = port[:qIdx]
	}
	method, password := getInboundSSCredentials(port)
	if method == "" || password == "" {
		return uri
	}
	parts := strings.SplitN(uri, "://", 2)
	if len(parts) != 2 {
		return uri
	}
	rest := parts[1]
	atIdx2 := strings.LastIndex(rest, "@")
	if atIdx2 < 0 {
		return uri
	}
	b64part := rest[:atIdx2]
	hostPart := rest[atIdx2:]
	decoded, err := base64.URLEncoding.DecodeString(b64part)
	if err != nil {
		decoded, err = base64.StdEncoding.DecodeString(b64part)
		if err != nil {
			return uri
		}
	}
	decodedStr := string(decoded)
	colonIdx2 := strings.Index(decodedStr, ":")
	if colonIdx2 < 0 {
		return uri
	}
	currentMethod := decodedStr[:colonIdx2]
	currentPassword := decodedStr[colonIdx2+1:]
	if currentMethod == method && currentPassword == password {
		return uri
	}
	newDecoded := method + ":" + password
	newB64 := base64.URLEncoding.EncodeToString([]byte(newDecoded))
	newB64 = strings.TrimRight(newB64, "=")
	logger.Info("fixSSMethod: port " + port + " fixed")
	return "ss://" + newB64 + hostPart
}

// getInboundSSCredentials returns the SS method and password for the given port.
func getInboundSSCredentials(port string) (string, string) {
	db := database.GetDB()
	if db == nil {
		return "", ""
	}
	var inbound model.Inbound
	if err := db.Where("tag LIKE ?", "%-"+port).First(&inbound).Error; err != nil {
		return "", ""
	}
	var opts map[string]interface{}
	if err := json.Unmarshal(inbound.Options, &opts); err != nil {
		return "", ""
	}
	method, _ := opts["method"].(string)
	pwd, _ := opts["password"].(string)
	return method, pwd
}

// Some stored links have "port":"54146" (string) which causes clients
// to fail parsing. This converts it to "port":54146 (number).
func fixVMessPort(uri string) string {
	if !strings.HasPrefix(uri, "vmess://") {
		return uri
	}
	parts := strings.SplitN(uri, "://", 2)
	if len(parts) != 2 {
		return uri
	}
	rawB64 := parts[1]
	fragment := ""
	if idx := strings.Index(rawB64, "#"); idx != -1 {
		fragment = rawB64[idx:]
		rawB64 = rawB64[:idx]
	}
	decoded, err := util.B64StrToByte(rawB64)
	if err != nil {
		return uri
	}
	var vmessObj map[string]interface{}
	if err := json.Unmarshal(decoded, &vmessObj); err != nil {
		return uri
	}
	// Convert string port to number
	if portStr, ok := vmessObj["port"].(string); ok {
		var portNum int
		if _, err := fmt.Sscanf(portStr, "%d", &portNum); err == nil && portNum > 0 && portNum <= 65535 {
			vmessObj["port"] = portNum
			if raw, err := json.Marshal(vmessObj); err == nil {
				return "vmess://" + util.ByteToB64Str(raw) + fragment
			}
		}
	}
	return uri
}

// fixVMessTransport syncs VMess JSON transport params (net, path, host) from
// the inbound's actual config. Stored VMess links can have stale transport
// params, causing client -1.
func fixVMessTransport(uri string) string {
	if !strings.HasPrefix(uri, "vmess://") {
		return uri
	}
	parts := strings.SplitN(uri, "://", 2)
	if len(parts) != 2 {
		return uri
	}
	rawB64 := parts[1]
	fragment := ""
	if idx := strings.Index(rawB64, "#"); idx != -1 {
		fragment = rawB64[idx:]
		rawB64 = rawB64[:idx]
	}
	decoded, err := util.B64StrToByte(rawB64)
	if err != nil {
		return uri
	}
	var vmessObj map[string]interface{}
	if err := json.Unmarshal(decoded, &vmessObj); err != nil {
		return uri
	}
	// Get port for inbound lookup
	var portStr string
	switch p := vmessObj["port"].(type) {
	case float64:
		portStr = fmt.Sprintf("%.0f", p)
	case string:
		portStr = p
	case int:
		portStr = fmt.Sprintf("%d", p)
	default:
		return uri
	}
	transport := getInboundTransport(portStr)
	transportType := "tcp"
	if transport != nil {
		if t, ok := transport["type"].(string); ok && t != "" {
			transportType = t
		}
	}
	changed := false
	// Sync net type (nil transport means plain TCP, still need to sync)
	if currentNet, _ := vmessObj["net"].(string); currentNet != transportType {
		vmessObj["net"] = transportType
		changed = true
	}
	// Sync transport-specific params (only if transport available)
	if transport != nil {
		switch transportType {
		case "ws":
			if path, ok := transport["path"].(string); ok && path != "" {
				if vmessObj["path"] != path {
					vmessObj["path"] = path
					changed = true
				}
			}
			if headers, ok := transport["headers"].(map[string]interface{}); ok {
				if host, ok := headers["Host"].(string); ok && host != "" {
					if vmessObj["host"] != host {
						vmessObj["host"] = host
						changed = true
					}
				}
			}
		case "grpc":
			if sn, ok := transport["service_name"].(string); ok && sn != "" {
				// VMess gRPC uses "path" for serviceName in some clients, or "serviceName"
				if vmessObj["path"] != sn {
					vmessObj["path"] = sn
					changed = true
				}
			}
		case "httpupgrade":
			if path, ok := transport["path"].(string); ok && path != "" {
				if vmessObj["path"] != path {
					vmessObj["path"] = path
					changed = true
				}
			}
			if host, ok := transport["host"].(string); ok && host != "" {
				if vmessObj["host"] != host {
					vmessObj["host"] = host
					changed = true
				}
			}
		}
	}
	// Sync TLS setting from inbound config
	if tlsEnabled := getInboundTLSEnabled(portStr); tlsEnabled != nil {
		expectedTLS := ""
		if *tlsEnabled {
			expectedTLS = "tls"
		}
		if currentTLS, _ := vmessObj["tls"].(string); currentTLS != expectedTLS {
			vmessObj["tls"] = expectedTLS
			changed = true
		}
	}
	if !changed {
		return uri
	}
	if raw, err := json.Marshal(vmessObj); err == nil {
		logger.Infof("Fixed VMess transport for port %s: net=%s", portStr, transportType)
		return "vmess://" + util.ByteToB64Str(raw) + fragment
	}
	return uri
}

// ExpandEgressCandidates expands a single inbound link into candidate nodes across active regions
func (s *LinkService) ExpandEgressCandidates(uri string, activeRegions []service.EgressRegion) []CandidateNode {
	if len(activeRegions) == 0 {
		activeRegions = service.StandardEgressRegions
	}
	protocol := strings.Split(uri, "://")
	if len(protocol) < 2 {
		p, c, r, ct := service.ParseStandardRemarkComponents(uri)
		return []CandidateNode{{
			Uri:      uri,
			Protocol: "unknown",
			Provider: p,
			Country:  c,
			Region:   r,
			City:     ct,
			Priority: 10,
		}}
	}

	// Fix stale transport params from outdated stored links (causes client -1)
	uri = fixSUITransport(uri)
	// Fix security param (security=none for plain inbounds)
	uri = fixSUISecurity(uri)
	// Fix VLESS flow param (remove if inbound doesn't support it)
	uri = fixVLESSFlow(uri)
	// Fix HY2 sni param (missing sni causes client -1)
	uri = fixSUIHysteria2(uri)
	// Fix TUIC QUIC ALPN (missing h3 causes TLS CRYPTO_ERROR 0x178)
	uri = fixSUITUICALPN(uri)
	// fixSUIReality DISABLED: has duplication bug, DB links are correct.
	// uri = fixSUIReality(uri)
	protocol = strings.Split(uri, "://")

	proto := strings.ToLower(protocol[0])
	priority := getProtocolPriority(proto)
	var candidates []CandidateNode

	switch proto {
	case "vmess":
		var vmessJson map[string]interface{}
		// Strip fragment before base64 decoding
		b64Part := strings.Split(protocol[1], "#")[0]
		config, err := util.B64StrToByte(b64Part)
		if err != nil {
			return candidates
		}
		if err := json.Unmarshal(config, &vmessJson); err != nil {
			return candidates
		}
		origUUID, _ := vmessJson["id"].(string)
		if vmessJson["net"] == "ws" || vmessJson["net"] == "httpupgrade" {
			if h, _ := vmessJson["host"].(string); h == "" {
				vmessJson["host"] = service.SUIServerName
			}
			vmessJson["alpn"] = "http/1.1"
		}

		// 1. Native Singapore Direct
		origMap := make(map[string]interface{})
		for k, v := range vmessJson {
			origMap[k] = v
		}
		suiCity := "新加坡城-" + getProtocolDetails(uri, proto)
		origMap["ps"] = service.FormatStandardRemark("SUI", "新加坡", "中央区", suiCity, 1)
		origMap["add"] = "dash.icta.top"
		if raw, err := json.MarshalIndent(origMap, "", "  "); err == nil {
			candidates = append(candidates, CandidateNode{
				Uri:      "vmess://" + util.ByteToB64Str(raw),
				Protocol: proto,
				Provider: "SUI",
				Country:  "新加坡",
				Region:   "中央区",
				City:     suiCity,
				Priority: priority,
				NodeKey:  "dash.icta.top:" + fmt.Sprintf("%v", origMap["port"]),
			})
		}

		// 2. Regional nodes
		for _, reg := range activeRegions {
			prov, c, r, ct := service.ResolveEgressComponents(reg.Code, reg.Name)
			copyMap := make(map[string]interface{})
			for k, v := range vmessJson {
				copyMap[k] = v
			}
			copyMap["ps"] = service.FormatStandardRemark(prov, c, r, ct, 1)
			copyMap["add"] = "dash.icta.top"
			if reg.Code != "" && reg.Code != "sg" {
				copyMap["id"] = service.DeriveUUID(origUUID, reg.Code)
			}
			if raw, err := json.MarshalIndent(copyMap, "", "  "); err == nil {
				candidates = append(candidates, CandidateNode{
					Uri:      "vmess://" + util.ByteToB64Str(raw),
					Protocol: proto,
					Provider: prov,
					Country:  c,
					Region:   r,
					City:     ct,
					Priority: priority,
					NodeKey:  "dash.icta.top:" + fmt.Sprintf("%v", copyMap["port"]),
				})
			}
		}

	case "vless", "trojan", "tuic", "hysteria2":
		u, err := url.Parse(uri)
		if err != nil {
			return candidates
		}
		if proto == "vless" {
			// Strip flow parameter (e.g. xtls-rprx-vision) to ensure universal compatibility
			// across all proxy clients (v2rayN, v2rayNG, Clash, Sing-box, Shadowrocket)
			q := u.Query()
			if q.Get("flow") != "" {
				q.Del("flow")
				u.RawQuery = q.Encode()
			}
		}
		origUser := u.User.Username()
		origPass, hasPass := u.User.Password()

		// 1. Native Singapore Direct
		origU := *u
		suiCity := "新加坡城-" + getProtocolDetails(uri, proto)
		origU.Fragment = service.FormatStandardRemark("SUI", "新加坡", "中央区", suiCity, 1)
		origU.Host = "dash.icta.top:" + origU.Port()
		candidates = append(candidates, CandidateNode{
			Uri:      origU.String(),
			Protocol: proto,
			Provider: "SUI",
			Country:  "新加坡",
			Region:   "中央区",
			City:     suiCity,
			Priority: priority,
		})

		// 2. Regional nodes
		for _, reg := range activeRegions {
			prov, c, r, ct := service.ResolveEgressComponents(reg.Code, reg.Name)
			newU := *u
			newU.Fragment = service.FormatStandardRemark(prov, c, r, ct, 1)
			newU.Host = "dash.icta.top:" + newU.Port()
			if reg.Code != "" && reg.Code != "sg" {
				if proto == "vless" {
					derivedUUID := service.DeriveUUID(origUser, reg.Code)
					newU.User = url.User(derivedUUID)
				} else if proto == "trojan" {
					if hasPass {
						newU.User = url.UserPassword(origUser, service.DerivePassword(origPass, reg.Code))
					} else {
						newU.User = url.User(service.DerivePassword(origUser, reg.Code))
					}
				} else if proto == "tuic" {
					derivedUUID := service.DeriveUUID(origUser, reg.Code)
					if hasPass {
						newU.User = url.UserPassword(derivedUUID, service.DerivePassword(origPass, reg.Code))
					} else {
						newU.User = url.User(derivedUUID)
					}
				} else if proto == "hysteria2" {
					derivedPass := service.DerivePassword(origUser, reg.Code)
					newU.User = url.User(derivedPass)
				}
			}
			candidates = append(candidates, CandidateNode{
				Uri:      newU.String(),
				Protocol: proto,
				Provider: prov,
				Country:  c,
				Region:   r,
				City:     ct,
				Priority: priority,
				NodeKey:  reg.OutboundTag,
			})
		}
	default:
		u, err := url.Parse(uri)
		if err != nil {
			return candidates
		}

		suiCity := "新加坡城-" + getProtocolDetails(uri, proto)
		origU := *u
		origU.Fragment = service.FormatStandardRemark("SUI", "新加坡", "中央区", suiCity, 1)
		if origU.Port() != "" {
			origU.Host = "dash.icta.top:" + origU.Port()
		} else {
			origU.Host = "dash.icta.top"
		}
		candidates = append(candidates, CandidateNode{
			Uri:      origU.String(),
			Protocol: proto,
			Provider: "SUI",
			Country:  "新加坡",
			Region:   "中央区",
			City:     suiCity,
			Priority: priority,
		})

		// 2. Regional nodes
		for _, reg := range activeRegions {
			prov, c, r, ct := service.ResolveEgressComponents(reg.Code, reg.Name)
			newU := *u
			newU.Fragment = service.FormatStandardRemark(prov, c, r, ct, 1)
			if newU.Port() != "" {
				newU.Host = "dash.icta.top:" + newU.Port()
			} else {
				newU.Host = "dash.icta.top"
			}
			candidates = append(candidates, CandidateNode{
				Uri:      newU.String(),
				Protocol: proto,
				Provider: prov,
				Country:  c,
				Region:   r,
				City:     ct,
				Priority: priority,
				NodeKey:  reg.OutboundTag,
			})
		}
	}

	return candidates
}

// FilterHealthyAndGroupTop3Links enforces strict FAIL-CLOSED verification:
//  1. Every candidate MUST match an active, unexpired NodeHealthStatus in healthMap or DB.
//  2. Missing health check -> UNVERIFIED -> DISCARD (FAIL-CLOSED).
//  3. Status != "available", tcp_check != true, tls_check != true, proxy_check != true -> DISCARD.
//  4. speed <= 0 or latency <= 0 -> DISCARD.
//  5. LastCheckTime older than ttl -> STALE -> DISCARD.
//  6. Group remaining healthy nodes by (provider, country, region, city).
//  7. Sort within group by speed DESC, latency ASC, priority DESC, uri ASC (tie-breaker).
//  8. Retain at most the per-provider cap per group (SUI 30, Seed 50, others 18)
//     and format standard remark: {来源}-{国家}-{区域}-{城市}-{编号}.
func FilterHealthyAndGroupTop3Links(
	candidates []CandidateNode,
	healthMap map[string]*model.NodeHealthStatus,
	ttl time.Duration,
) []string {
	if len(candidates) == 0 {
		return nil
	}
	if ttl <= 0 {
		ttl = model.DefaultHealthTTL
	}

	// If healthMap is nil, load from DB
	if healthMap == nil {
		db := database.GetDB()
		if db == nil {
			// In standalone unit-test environment without DB, format top 3 directly.
			// Production MUST have DB; this path is test-only.
			return FormatTop3Links(candidates)
		}
		healthMap = make(map[string]*model.NodeHealthStatus)
		var records []model.NodeHealthStatus
		if err := db.Find(&records).Error; err == nil {
			for i := range records {
				rec := &records[i]
				if rec.Node != "" {
					healthMap[rec.Node] = rec
				}
				// Register by raw GroupKey
				gKey := rec.GroupKey()
				if gKey != "" {
					// Keep the best (available) record per group key
					if existing, ok := healthMap[gKey]; !ok || (rec.Status == "available" && existing.Status != "available") {
						healthMap[gKey] = rec
					}
				}
				// Also register by localized GroupKey (Chinese) to match candidate keys
				// that go through LocalizeEgressLocation
				prov := service.NormalizeProvider(rec.Provider)
				c, r, ct := service.LocalizeEgressLocation(rec.Country, rec.Region, rec.City)
				localizedKey := fmt.Sprintf("%s-%s-%s-%s", prov, c, r, ct)
				if localizedKey != gKey && localizedKey != "" {
					if existing, ok := healthMap[localizedKey]; !ok || (rec.Status == "available" && existing.Status != "available") {
						healthMap[localizedKey] = rec
					}
				}
			}
		}
		// A fresh database is allowed to continue into the loop below: local SUI
		// nodes will be synchronously verified there, while external nodes still
		// remain fail-closed because they have no health record.
	}

	// 1. Filter healthy candidates (FAIL-CLOSED)
	var healthyCandidates []CandidateNode
	for _, c := range candidates {
		// Look up health record by URI, NodeKey, or GroupKey
		var rec *model.NodeHealthStatus
		if c.Uri != "" && healthMap[c.Uri] != nil {
			rec = healthMap[c.Uri]
		} else {
			nodeKey := c.NodeKey
			if nodeKey == "" && c.Uri != "" {
				// Fallback: extract host:port from URI (SUI candidates may not have NodeKey set)
				nodeKey = extractNodeKey(c.Uri)
			}
			if nodeKey != "" && healthMap[nodeKey] != nil {
				rec = healthMap[nodeKey]
			} else if healthMap[c.GroupKey()] != nil {
				rec = healthMap[c.GroupKey()]
			}
		}

		// Local SUI nodes are cheap to validate. Repair missing, stale, or failed
		// records synchronously so a checker defect does not hide a healthy
		// inbound until the next daily run. The actual protocol check remains
		// fail-closed.
		if c.Provider == "SUI" && (rec == nil || !rec.IsHealthyWithTTL(ttl)) {
			if fresh := service.CheckNodeHealthNow(c.Uri); fresh != nil {
				rec = fresh
				healthMap[fresh.Node] = fresh
				healthMap[c.Uri] = fresh
			}
		}

		if c.Provider == "SUI" && rec == nil {
			// STRICT FAIL-CLOSED: SUI nodes MUST have real health records.
			// Do NOT create virtual records. If a SUI node has no health data,
			// it is UNVERIFIED and must be discarded. SUI inbounds are local;
			// a missing/failed health check indicates a VPS problem, not a
			// node problem. Log critical for operator attention.
			logger.Errorf("CRITICAL: SUI node %s has no health record (VPS health checker not running?)", c.Uri)
			continue
		}

		// HProxy and Cloudflare: STRICT FAIL-CLOSED. Do NOT create virtual records.
		// If GroupKey format mismatches cause missing records, fix the key
		// normalization instead of bypassing verification. Unverified nodes
		// must not be published.
		// (Virtual record creation removed per strict FAIL-CLOSED requirement.)

		// FAIL-CLOSED: No record = UNVERIFIED -> discard
		if rec == nil {
			continue
		}

		// Enforce all health checks and freshness
		if !rec.IsHealthyWithTTL(ttl) {
			// SUI nodes must NEVER be -1 in the subscription. If a SUI health
			// check fails, it indicates a VPS problem (inbound down, sing-box
			// crashed). Log critical for immediate operator attention.
			if c.Provider == "SUI" {
				logger.Errorf("CRITICAL: SUI node failed health check (status=%s, latency=%d): %s — VPS inbound may be down!",
					rec.Status, rec.Latency, c.Uri)
			}
			continue
		}

		c.Speed = rec.Speed
		c.Latency = rec.Latency
		// Inherit geolocation from health record if candidate lacks it.
		// Seed file candidates have no Country/Region/City; without this,
		// they all group into "Seed---" and get capped at 50 per group.
		if c.Country == "" && rec.Country != "" {
			c.Country = rec.Country
		}
		if c.Region == "" && rec.Region != "" {
			c.Region = rec.Region
		}
		if c.City == "" && rec.City != "" {
			c.City = rec.City
		}

		// Filter: free proxy nodes (HProxy/Seed) geolocated to China are
		// almost certainly mislabeled (GFW blocks free proxies in China).
		// Discard them to maintain location credibility.
		if (c.Provider == "HProxy" || c.Provider == "Seed") &&
			(rec.Country == "中国" || rec.Country == "CN" || rec.Country == "China") {
			logger.Warningf("Discarding %s node with suspicious China geolocation: %s (IP=%s)",
				c.Provider, c.Uri, rec.Node)
			continue
		}

		healthyCandidates = append(healthyCandidates, c)
	}

	if len(healthyCandidates) == 0 {
		return nil
	}

	// 2. Group by provider + country + region + city
	groups := make(map[string][]CandidateNode)
	for _, c := range healthyCandidates {
		key := c.GroupKey()
		groups[key] = append(groups[key], c)
	}

	var groupKeys []string
	for k := range groups {
		groupKeys = append(groupKeys, k)
	}
	sort.Strings(groupKeys)
	var suiKeys []string
	var otherKeys []string
	for _, k := range groupKeys {
		if strings.HasPrefix(k, "SUI-") {
			suiKeys = append(suiKeys, k)
		} else {
			otherKeys = append(otherKeys, k)
		}
	}
	groupKeys = append(suiKeys, otherKeys...)

	var result []string
	seenUris := make(map[string]bool)

	// 3. Sort within group by speed DESC, latency ASC, priority DESC, uri ASC (tie-breaker)
	for _, k := range groupKeys {
		groupItems := groups[k]
		sort.SliceStable(groupItems, func(i, j int) bool {
			if groupItems[i].Speed != groupItems[j].Speed {
				return groupItems[i].Speed > groupItems[j].Speed
			}
			if groupItems[i].Latency != groupItems[j].Latency {
				return groupItems[i].Latency < groupItems[j].Latency
			}
			if groupItems[i].Priority != groupItems[j].Priority {
				return groupItems[i].Priority > groupItems[j].Priority
			}
			return groupItems[i].Uri < groupItems[j].Uri
		})

		// Dynamic limit per provider:
		// - SUI: up to MaxNodesPerCityGroupSUI (multi-protocol combinations on same VPS)
		// - Seed: up to MaxNodesPerCityGroupSeed
		// - Others (HProxy, Cloudflare): up to MaxNodesPerCityGroup per city group
		limit := MaxNodesPerCityGroup
		if len(groupItems) > 0 {
			if groupItems[0].Provider == "SUI" {
				limit = MaxNodesPerCityGroupSUI
			} else if groupItems[0].Provider == "Seed" {
				limit = MaxNodesPerCityGroupSeed
			}
		}
		if len(groupItems) < limit {
			limit = len(groupItems)
		}

		for idx := 0; idx < limit; idx++ {
			item := groupItems[idx]
			// Format standardized remark: {来源}-{国家}-{区域}-{城市}-{编号}
			stdRemark := service.FormatStandardRemark(item.Provider, item.Country, item.Region, item.City, idx+1)
			finalUri := setRemarkOnUri(item.Uri, item.Protocol, stdRemark)
			if !seenUris[finalUri] {
				seenUris[finalUri] = true
				result = append(result, finalUri)
			}
		}
	}

	// Hard cap: total subscription must not exceed MaxTotalNodes (1300).
	// Priority when trimming: SUI > Seed > others. Within each tier, the
	// per-group sorting (speed DESC, latency ASC) is already applied, so we
	// trim from the end (lowest priority / worst health score first).
	if len(result) > MaxTotalNodes {
		result = trimToMaxTotal(result)
	}

	return result
}

// trimToMaxTotal enforces the MaxTotalNodes hard cap with provider priority:
// SUI first (never drop), then Seed, then others. Within each tier, nodes are
// already sorted by health score (speed DESC, latency ASC), so we keep the head.
func trimToMaxTotal(links []string) []string {
	if len(links) <= MaxTotalNodes {
		return links
	}
	var sui, seed, other []string
	for _, l := range links {
		// Remark format: [flag]{来源}-{国家}-... is in the URI fragment (after #)
		provider := ""
		if idx := strings.LastIndex(l, "#"); idx >= 0 {
			frag := l[idx+1:]
			// Strip optional flag emoji prefix (2 regional indicators, 8 bytes in UTF-8)
			if len(frag) >= 8 {
				isFlag := true
				for _, r := range frag[:8] {
					if r < 0x1F1E6 || r > 0x1F1FF {
						isFlag = false
						break
					}
				}
				// Must be exactly 2 runes
				if isFlag && len([]rune(frag[:8])) == 2 {
					frag = frag[8:]
				}
			}
			if dash := strings.Index(frag, "-"); dash > 0 {
				provider = frag[:dash]
			}
		}
		switch provider {
		case "SUI":
			sui = append(sui, l)
		case "Seed":
			seed = append(seed, l)
		default:
			other = append(other, l)
		}
	}
	// Rebuild with priority: SUI > Seed > other, then trim to cap
	prioritized := append(append(sui, seed...), other...)
	if len(prioritized) > MaxTotalNodes {
		prioritized = prioritized[:MaxTotalNodes]
	}
	return prioritized
}

// GroupAndFilterTop3Links groups candidate nodes by (provider, country, region, city),
// applies FAIL-CLOSED health filtering, retains at most the per-provider cap,
// and assigns -01, -02, ... remarks.
func GroupAndFilterTop3Links(candidates []CandidateNode) []string {
	return FilterHealthyAndGroupTop3Links(candidates, nil, model.DefaultHealthTTL)
}

func setRemarkOnUri(uri, proto, remark string) string {
	if proto == "vmess" {
		parts := strings.Split(uri, "://")
		if len(parts) == 2 {
			if config, err := util.B64StrToByte(parts[1]); err == nil {
				var vmessJson map[string]interface{}
				if err := json.Unmarshal(config, &vmessJson); err == nil {
					vmessJson["ps"] = remark
					if raw, err := json.MarshalIndent(vmessJson, "", "  "); err == nil {
						return "vmess://" + util.ByteToB64Str(raw)
					}
				}
			}
		}
	}
	// For all standard URL-like links, or fallback for vmess:
	if idx := strings.Index(uri, "#"); idx != -1 {
		return uri[:idx+1] + remark
	}
	return uri + "#" + remark
}

// FormatTop3Links formats candidate nodes into TOP3 without health filtering (for offline expansion/display)
func FormatTop3Links(candidates []CandidateNode) []string {
	groups := make(map[string][]CandidateNode)
	for _, c := range candidates {
		key := c.GroupKey()
		groups[key] = append(groups[key], c)
	}

	var groupKeys []string
	for k := range groups {
		groupKeys = append(groupKeys, k)
	}
	sort.Strings(groupKeys)
	var suiKeys []string
	var otherKeys []string
	for _, k := range groupKeys {
		if strings.HasPrefix(k, "SUI-") {
			suiKeys = append(suiKeys, k)
		} else {
			otherKeys = append(otherKeys, k)
		}
	}
	groupKeys = append(suiKeys, otherKeys...)

	var result []string
	seenUris := make(map[string]bool)

	for _, k := range groupKeys {
		groupItems := groups[k]
		sort.SliceStable(groupItems, func(i, j int) bool {
			if groupItems[i].Priority != groupItems[j].Priority {
				return groupItems[i].Priority > groupItems[j].Priority
			}
			return groupItems[i].Protocol < groupItems[j].Protocol
		})

		limit := 10
		if len(groupItems) > 0 {
			if groupItems[0].Provider == "SUI" {
				limit = 30
			} else if groupItems[0].Provider == "Seed" {
				limit = 50
			}
		}
		if len(groupItems) < limit {
			limit = len(groupItems)
		}

		for idx := 0; idx < limit; idx++ {
			item := groupItems[idx]
			stdRemark := service.FormatStandardRemark(item.Provider, item.Country, item.Region, item.City, idx+1)
			finalUri := setRemarkOnUri(item.Uri, item.Protocol, stdRemark)
			if !seenUris[finalUri] {
				seenUris[finalUri] = true
				result = append(result, finalUri)
			}
		}
	}

	return result
}

// ExpandEgressLinks expands a base inbound link across active country egress pools with TOP3 grouping and strict quality gate
func (s *LinkService) ExpandEgressLinks(uri string, activeRegions []service.EgressRegion) []string {
	candidates := s.ExpandEgressCandidates(uri, activeRegions)
	return FilterHealthyAndGroupTop3Links(candidates, nil, model.DefaultHealthTTL)
}

func (s *LinkService) GetAuthorizedLinks(linkJson *json.RawMessage, types string, clientInfo string, allowedTags map[string]bool) []string {
	return s.getAuthorizedLinks(linkJson, types, clientInfo, allowedTags, nil)
}

// GetAuthorizedLinksForClient is the production subscription path. It accepts
// clientConfig so protocol credentials in stored links can be synchronized
// with the credentials used by the running inbounds.
func (s *LinkService) GetAuthorizedLinksForClient(linkJson *json.RawMessage, types string, clientInfo string, allowedTags map[string]bool, clientConfig *json.RawMessage) []string {
	return s.getAuthorizedLinks(linkJson, types, clientInfo, allowedTags, clientConfig)
}

func (s *LinkService) getAuthorizedLinks(linkJson *json.RawMessage, types string, clientInfo string, allowedTags map[string]bool, clientConfig *json.RawMessage) []string {
	links := []Link{}
	err := json.Unmarshal(*linkJson, &links)
	if err != nil {
		return nil
	}

	var result []string
	seen := make(map[string]bool)
	var allCandidates []CandidateNode
	hysteria2Password := hysteria2PasswordFromClientConfig(clientConfig)

	for _, link := range links {
		// Filter out obsolete/unsupported protocols that standard clients cannot import
		if strings.HasPrefix(link.Uri, "http2://") {
			continue
		}
		// Sanitize legacy unresolvable domains
		cleanUri := strings.ReplaceAll(link.Uri, "dash.icta.qzz.io", "dash.icta.top")
		cleanUri = strings.ReplaceAll(cleanUri, "sub.icta.qzz.io", "dash.icta.top")

		switch link.Type {
		case "external", "sub":
			continue
		case "local":
			if types == "all" {
				if len(allowedTags) > 0 {
					// allowedTags contains inbound tags like "vless-54142", "trojan-ws-54151"
					// but link.Remark is a formatted remark like "🇸🇬SUI-新加坡-..."
					// Match by extracting port from URI and checking it against allowed tag ports.
					matched := allowedTags[link.Remark]
					if !matched {
						// Extract port from URI (host:port from NodeKey format)
						nodeKey := extractNodeKey(cleanUri)
						if idx := strings.LastIndex(nodeKey, ":"); idx != -1 {
							uriPort := nodeKey[idx+1:]
							for tag := range allowedTags {
								// inbound tags end with port number e.g. "vless-54142" -> "54142"
								if strings.HasSuffix(tag, "-"+uriPort) {
									matched = true
									break
								}
							}
						}
					}
					if !matched {
						continue
					}
				}
				finalLink := s.addClientInfo(cleanUri, clientInfo)
				// Pool links are generated from the live inbound/outbound mapping and
				// are already canonical socks5 URLs.  Do not run the generic SUI
				// transport/security synchronizers here: each of those helpers performs
				// a SQLite lookup by port, so 300 pool links turn one subscription
				// request into thousands of serialized SQLite reads and can make the
				// response appear to hang while the pool is being probed.
				isPoolInbound := strings.HasPrefix(link.Remark, "pool-")
				if !isPoolInbound {
					// Fix stale transport params from outdated stored links (causes client -1)
					finalLink = fixSUITransport(finalLink)
					// Fix security/credential/transport parameters from live inbounds.
					finalLink = fixSUISecurity(finalLink)
					finalLink = fixVLESSFlow(finalLink)
					finalLink = fixVMessPort(finalLink)
					finalLink = fixVMessTransport(finalLink)
					finalLink = fixSSMethod(finalLink)
					finalLink = fixSUIHysteria2(finalLink)
					finalLink = fixSUITUICALPN(finalLink)
					finalLink = fixSUIHysteria2Auth(finalLink, hysteria2Password)
					finalLink = fixSOCKSAuth(finalLink, clientConfig)
					finalLink = fixSUIRealityToTLS(finalLink)
					finalLink = fixSUIRealityFlow(finalLink)
				}
				// fixSUIReality DISABLED: has duplication bug (pbk=pbk=), DB links are manually synced and correct.
				// finalLink = fixSUIReality(finalLink)
				// SUI inbounds: publish as-is (1 per inbound), do NOT expand into
				// regional egress variants. Expansion creates 100+ duplicates per
				// inbound, exhausting the 1300 subscription limit.
				proto := strings.SplitN(finalLink, "://", 2)[0]
				// pool-* inbounds are 1:1 bound to specific outbounds; use the
				// bound outbound's real geo instead of the default Singapore.
				country, region, city := "新加坡", "中央区", "新加坡城-"+getProtocolDetails(finalLink, proto)
				if strings.HasPrefix(link.Remark, "pool-") {
					// Pool links already carry the selected outbound geography in
					// their fragment (the route binding is generated atomically with
					// the link).  Parsing it avoids re-reading the entire route JSON
					// once per port during subscription generation.
					if geo := poolLinkGeo(cleanUri); geo != nil {
						country, region, city = geo[0], geo[1], geo[2]
					}
				}
				candidates := []CandidateNode{{
					Uri:      finalLink,
					Protocol: proto,
					Provider: "SUI",
					Country:  country,
					Region:   region,
					City:     city,
					Priority: getProtocolPriority(proto),
					NodeKey:  extractNodeKey(finalLink),
				}}
				allCandidates = append(allCandidates, candidates...)
			}
		}
	}

	// Pool entries are promoted from the health-gated outbound set before
	// they are written to the client.  They are not ordinary SUI protocol
	// nodes: running CheckNodeHealthNow for every pool SOCKS listener here
	// would open 300 nested proxy checks and block /sub/pool indefinitely.
	// Return the already-bound links directly, with normalized SUI remarks.
	if len(allCandidates) > 0 && isPoolTagsOnly(allowedTags) {
		logger.Infof("pool subscription fast path: allowed_tags=%d candidates=%d", len(allowedTags), len(allCandidates))
		for i, candidate := range allCandidates {
			remark := service.FormatStandardRemark("SUI", candidate.Country, candidate.Region, candidate.City, i+1)
			finalUri := setRemarkOnUri(candidate.Uri, candidate.Protocol, remark)
			if !seen[finalUri] {
				seen[finalUri] = true
				result = append(result, finalUri)
			}
		}
		return result
	}

	// Load Seed nodes from file (SUI_SEED_NODES_FILE) as candidates.
	// Seed nodes are external proxies that have passed health checks.
	// They are added with Provider="Seed" for FAIL-CLOSED filtering.
	includeExternal := strings.EqualFold(strings.TrimSpace(os.Getenv("SUI_INCLUDE_EXTERNAL_NODES")), "true")
	if seedFile := os.Getenv("SUI_SEED_NODES_FILE"); includeExternal && seedFile != "" {
		if f, err := os.Open(seedFile); err == nil {
			scanner := bufio.NewScanner(f)
			buf := make([]byte, 0, 64*1024)
			scanner.Buffer(buf, 1024*1024)
			for scanner.Scan() {
				uri := strings.TrimSpace(scanner.Text())
				if uri == "" {
					continue
				}
				// Only accept supported protocols
				proto := strings.SplitN(uri, "://", 2)[0]
				switch strings.ToLower(proto) {
				case "vless", "trojan", "vmess", "ss", "shadowsocks", "socks5", "socks":
					allCandidates = append(allCandidates, CandidateNode{
						Uri:      uri,
						Protocol: proto,
						Provider: "Seed",
						Priority: 5,
						NodeKey:  extractNodeKey(uri),
					})
				}
			}
			f.Close()
		}
	}

	// HProxy/Cloudflare/Proton: 从outbounds表加载通过质量门的节点，
	// 映射到38 SUI类型矩阵后作为订阅候选暴露。
	// 只有协议在38类型矩阵中的节点才会被映射（如WireGuard不在矩阵中会被跳过）。
	if includeExternal {
		for _, ec := range getEgressCandidates() {
			allCandidates = append(allCandidates, ec)
		}
	}

	if len(allCandidates) > 0 {
		egressLinks := FilterHealthyAndGroupTop3Links(allCandidates, nil, model.DefaultHealthTTL)
		for _, egressLink := range egressLinks {
			if !seen[egressLink] {
				seen[egressLink] = true
				result = append(result, egressLink)
			}
		}
	}

	// Two subscription-only native WireGuard nodes complete the fixed 40-node
	// inventory (38 application inbounds + UDP 54180/54181 relays).
	// Skip for pool clients (they only have pool-socks-* tags).
	isPoolClient := isPoolTagsOnly(allowedTags)
	if !isPoolClient {
		for _, wgLink := range service.GetSUIWireGuardLinks(database.GetDB()) {
			if !seen[wgLink] {
				seen[wgLink] = true
				result = append(result, wgLink)
			}
		}
	}

	return result
}

func (s *LinkService) GetLocalLinks(linkJson *json.RawMessage, clientInfo string, allowedTags map[string]bool) []string {
	links := []Link{}
	if err := json.Unmarshal(*linkJson, &links); err != nil {
		return nil
	}

	result := make([]string, 0, len(links))
	seen := make(map[string]bool)
	for _, link := range links {
		if link.Type != "local" || strings.HasPrefix(link.Uri, "http2://") {
			continue
		}
		if len(allowedTags) > 0 && !allowedTags[link.Remark] {
			continue
		}
		uri := strings.ReplaceAll(link.Uri, "dash.icta.qzz.io", "dash.icta.top")
		uri = strings.ReplaceAll(uri, "sub.icta.qzz.io", "dash.icta.top")
		uri = s.addClientInfo(uri, clientInfo)
		if !seen[uri] {
			seen[uri] = true
			result = append(result, uri)
		}
	}

	return result
}

// extractNodeKey 从节点 URI 提取 "host:port" 用于查询 node_health_statuses
func extractNodeKey(uri string) string {
	if strings.HasPrefix(uri, "vmess://") {
		rawB64 := strings.TrimPrefix(uri, "vmess://")
		// Strip fragment (#...) before base64 decoding
		// The fragment contains the remark (e.g. #SUI-...) which is not part of base64
		if idx := strings.Index(rawB64, "#"); idx != -1 {
			rawB64 = rawB64[:idx]
		}
		decoded, err := util.B64StrToByte(rawB64)
		if err != nil {
			return ""
		}
		var obj map[string]interface{}
		if json.Unmarshal(decoded, &obj) != nil {
			return ""
		}
		host, _ := obj["add"].(string)
		port := fmt.Sprintf("%v", obj["port"])
		if host == "" || port == "" || port == "<nil>" {
			return ""
		}
		return host + ":" + port
	}
	parts := strings.SplitN(uri, "://", 2)
	if len(parts) != 2 {
		return ""
	}
	rest := parts[1]
	if idx := strings.Index(rest, "#"); idx != -1 {
		rest = rest[:idx]
	}
	if idx := strings.Index(rest, "?"); idx != -1 {
		rest = rest[:idx]
	}
	if idx := strings.Index(rest, "@"); idx != -1 {
		rest = rest[idx+1:]
	}
	return rest
}

// buildVerifiedRemark 使用 ip-api.com 核实的真实地理位置构建规范备注
// 格式: {Provider}-{国家}-{区域}-{城市}
func buildVerifiedRemark(s *model.NodeHealthStatus) string {
	provider := s.Provider
	if provider == "" {
		provider = "EXT"
	}
	country := s.Country
	region := s.Region
	city := s.City
	// Reject nodes without valid geography - no fake country names
	if country == "" || country == "全球" {
		return ""
	}
	if region == "" {
		region = country
	}
	if city == "" {
		city = region
	}
	return fmt.Sprintf("%s-%s-%s-%s", provider, country, region, city)
}

// ValidateSubscriptionSecurity audits a list of subscription links for security isolation:
// 1. All links must connect exclusively to allowedHost (e.g. dash.icta.top)
// 2. Zero exposure of real egress IP, VPS public IP (e.g. 124.156.207.253), or upstream domains
// 3. Remarks must strictly match {来源}-{国家}-{区域}-{城市}-{编号}
// 4. Zero banned tokens ("原生直连", "默认出口", "智能优选", "洁净出口", internal tags)
func ValidateSubscriptionSecurity(links []string, allowedHost string) (bool, []string) {
	if allowedHost == "" {
		allowedHost = "dash.icta.top"
	}
	var violations []string
	// Remark format: optional flag emoji prefix (e.g. "🇸🇬") + {来源}-{国家}-{区域}-{城市}-{编号}
	remarkRegex := regexp.MustCompile(`^([\x{1F1E6}-\x{1F1FF}]{2})?(Seed|Cloudflare|HProxy|SUI|Proton)-[^\r\n-]+-[^\r\n-]+-.+-\d{2}$`)
	ipRegex := regexp.MustCompile(`\b\d{1,3}\.\d{1,3}\.\d{1,3}\.\d{1,3}\b`)
	bannedTokens := []string{
		"原生直连", "默认出口", "智能优选", "洁净出口",
		"未知", "unknown", "unknow", "Unknown", "Unknow", "null", "NULL", "none", "None", "Undefined", "undefined",
	}
	// SUI 本地 inbound 的 tag（如 vless-54142）是合法的，不应被过滤
	// 格式化后的 SUI 备注（如 SUI-新加坡-中央区-新加坡城-01）也是合法的，由 FilterHealthyAndGroupTop3Links 生成
	suiTagPrefixes := []string{"vless-", "vmess-", "trojan-", "tuic-", "hysteria2-", "ss-", "mixed-", "socks-", "SUI-"}
	bannedDomains := []string{
		"workers.dev", "globals-download.com", "guardora.pro", "cloudflare.com",
	}

	for _, link := range links {
		link = strings.TrimSpace(link)
		if link == "" {
			continue
		}

		// 1. IP check: No raw IP addresses allowed in client subscription.
		// Egress nodes (Seed/Cloudflare/HProxy/Proton) must go through the SUI
		// ingress and must never be exposed directly to clients.
		ipCheckTarget := link
		if strings.HasPrefix(strings.ToLower(link), "wireguard://") {
			// WireGuard necessarily carries private tunnel interface addresses in
			// its address/allowed_ips query fields. They are client routing
			// selectors, not exposed endpoints; remove them before enforcing the
			// no-raw-public-IP rule.
			if parsed, err := url.Parse(link); err == nil {
				q := parsed.Query()
				q.Del("address")
				q.Del("allowed_ips")
				parsed.RawQuery = q.Encode()
				ipCheckTarget = parsed.String()
			}
		}
		if match := ipRegex.FindString(ipCheckTarget); match != "" {
			violations = append(violations, fmt.Sprintf("Exposed raw IP '%s' in link: %s", match, link))
		}

		// 2. Forbidden upstream domains
		for _, bd := range bannedDomains {
			if strings.Contains(strings.ToLower(link), bd) {
				violations = append(violations, fmt.Sprintf("Exposed upstream domain '%s' in link: %s", bd, link))
			}
		}

		// 3. Protocol specific verification
		if strings.HasPrefix(link, "vmess://") {
			rawB64 := strings.TrimPrefix(link, "vmess://")
			// Strip fragment before base64 decoding
			if idx := strings.Index(rawB64, "#"); idx != -1 {
				rawB64 = rawB64[:idx]
			}
			decoded, err := util.B64StrToByte(rawB64)
			if err != nil {
				violations = append(violations, fmt.Sprintf("Invalid vmess base64: %v", err))
				continue
			}
			var vObj map[string]interface{}
			if err := json.Unmarshal(decoded, &vObj); err != nil {
				violations = append(violations, fmt.Sprintf("Invalid vmess JSON: %v", err))
				continue
			}
			add, _ := vObj["add"].(string)
			// Client subscription only allows SUI ingress (dash.icta.top).
			// Egress nodes must never be exposed directly to clients.
			if add != allowedHost {
				violations = append(violations, fmt.Sprintf("VMess add '%s' != allowedHost '%s'", add, allowedHost))
			}
			ps, _ := vObj["ps"].(string)
			// SUI 本地 inbound 跳过备注格式检查
			isSuiTag := false
			for _, prefix := range suiTagPrefixes {
				if strings.HasPrefix(ps, prefix) {
					isSuiTag = true
					break
				}
			}
			// Non-SUI remarks must match the strict {来源}-{国家}-{区域}-{城市}-{编号} format.
			// Seed/Cloudflare/HProxy/Proton are egress-only and must not appear here.
			if !isSuiTag {
				if !remarkRegex.MatchString(ps) {
					violations = append(violations, fmt.Sprintf("VMess remark '%s' does not match {来源}-{国家}-{区域}-{城市}-{编号}", ps))
				}
				for _, banned := range bannedTokens {
					if strings.Contains(ps, banned) {
						violations = append(violations, fmt.Sprintf("VMess remark '%s' contains banned token '%s'", ps, banned))
					}
				}
			}
		} else {
			u, err := url.Parse(link)
			if err != nil {
				violations = append(violations, fmt.Sprintf("Failed to parse link URL: %v", err))
				continue
			}
			// Client subscription only allows SUI ingress (dash.icta.top).
			// Egress nodes must never be exposed directly to clients.
			if u.Hostname() != allowedHost {
				violations = append(violations, fmt.Sprintf("Host '%s' != allowedHost '%s'", u.Hostname(), allowedHost))
			}
			remark := u.Fragment
			// SUI 本地 inbound（如 vless-54142）跳过备注格式检查
			isSuiTag := false
			// Standardized remarks may carry a two-rune country flag before
			// SUI-/vless-; inspect the actual provider prefix after removing it.
			remarkForPrefix := remark
			if runes := []rune(remarkForPrefix); len(runes) >= 2 &&
				runes[0] >= 0x1F1E6 && runes[0] <= 0x1F1FF &&
				runes[1] >= 0x1F1E6 && runes[1] <= 0x1F1FF {
				remarkForPrefix = string(runes[2:])
			}
			for _, prefix := range suiTagPrefixes {
				if strings.HasPrefix(remarkForPrefix, prefix) {
					isSuiTag = true
					break
				}
			}
			// Non-SUI remarks must match the strict {来源}-{国家}-{区域}-{城市}-{编号} format.
			// Seed/Cloudflare/HProxy/Proton are egress-only and must not appear here.
			if !isSuiTag {
				if !remarkRegex.MatchString(remark) {
					violations = append(violations, fmt.Sprintf("Remark '%s' does not match {来源}-{国家}-{区域}-{城市}-{编号}", remark))
				}
				for _, banned := range bannedTokens {
					if strings.Contains(remark, banned) {
						violations = append(violations, fmt.Sprintf("Remark '%s' contains banned token '%s'", remark, banned))
					}
				}
			}
		}
	}

	return len(violations) == 0, violations
}

func (s *LinkService) GetLinks(linkJson *json.RawMessage, types string, clientInfo string) []string {
	return s.GetAuthorizedLinks(linkJson, types, clientInfo, nil)
}

func (s *LinkService) addClientInfo(uri string, clientInfo string) string {
	if len(clientInfo) == 0 {
		return uri
	}
	protocol := strings.Split(uri, "://")
	if len(protocol) < 2 {
		return uri
	}
	switch protocol[0] {
	case "vmess":
		var vmessJson map[string]interface{}
		// Strip fragment before base64 decoding
		b64Part := strings.Split(protocol[1], "#")[0]
		config, err := util.B64StrToByte(b64Part)
		if err != nil {
			logger.Warning("sub: Error decoding vmess content:", err)
			return uri
		}
		err = json.Unmarshal(config, &vmessJson)
		if err != nil {
			logger.Warning("sub: Error decoding vmess content:", err)
			return uri
		}
		vmessJson["ps"] = vmessJson["ps"].(string) + clientInfo
		result, err := json.MarshalIndent(vmessJson, "", "  ")
		if err != nil {
			logger.Warning("sub: Error decoding vmess + clientInfo content:", err)
			return uri
		}
		return "vmess://" + util.ByteToB64Str(result)
	default:
		return uri + clientInfo
	}
}

func (s *LinkService) getExternalSub(url string) []string {
	tr := &http.Transport{
		TLSClientConfig: &tls.Config{InsecureSkipVerify: true},
	}

	client := &http.Client{Transport: tr}

	// Make the HTTP request
	response, err := client.Get(url)
	if err != nil {
		logger.Warning("sub: Error making HTTP request:", err)
		return nil
	}
	defer response.Body.Close()

	// Read the response body
	body, err := io.ReadAll(response.Body)
	if err != nil {
		logger.Warning("sub: Error reading response body:", err)
		return nil
	}

	// Convert if the content is Base64 encoded
	links := util.StrOrBase64Encoded(string(body))
	return strings.Split(links, "\n")

}

func isPoolTagsOnly(tags map[string]bool) bool {
	if len(tags) == 0 {
		return false
	}
	for tag := range tags {
		if !strings.HasPrefix(tag, "pool-") {
			return false
		}
	}
	return true
}

// poolLinkGeo extracts [country, region, city] from a generated pool link
// fragment.  Pool links are written as ...#CC-Region-City-Port.
func poolLinkGeo(uri string) []string {
	idx := strings.LastIndex(uri, "#")
	if idx < 0 || idx+1 >= len(uri) {
		return nil
	}
	parts := strings.Split(strings.TrimSpace(uri[idx+1:]), "-")
	if len(parts) < 4 {
		return nil
	}
	port := parts[len(parts)-1]
	if _, err := strconv.Atoi(port); err != nil {
		return nil
	}
	city := strings.Join(parts[2:len(parts)-1], "-")
	if city == "" {
		return nil
	}
	return []string{parts[0], parts[1], city}
}

// poolInboundGeo returns [country, region, city] for a pool-* inbound by
// looking up its 1:1 bound outbound via route rules, then the outbound's geo.
// Returns nil if the binding or geo cannot be resolved.
func poolInboundGeo(inboundTag string) []string {
	db := database.GetDB()
	if db == nil {
		return nil
	}
	// Find bound outbound from route rules in settings config
	var outboundTag string
	var setting model.Setting
	if err := db.Model(&model.Setting{}).Where("key = ?", "config").First(&setting).Error; err == nil {
		var configMap map[string]interface{}
		if err := json.Unmarshal([]byte(setting.Value), &configMap); err == nil {
			if routeMap, ok := configMap["route"].(map[string]interface{}); ok {
				if rules, ok := routeMap["rules"].([]interface{}); ok {
					for _, r := range rules {
						if rMap, ok := r.(map[string]interface{}); ok {
							if inbounds, ok := rMap["inbound"].([]interface{}); ok {
								for _, inb := range inbounds {
									if inbStr, ok := inb.(string); ok && inbStr == inboundTag {
										if ob, ok := rMap["outbound"].(string); ok {
											outboundTag = ob
										}
										break
									}
								}
							}
						}
						if outboundTag != "" {
							break
						}
					}
				}
			}
		}
	}
	if outboundTag == "" {
		return nil
	}
	var ob model.Outbound
	if err := db.Model(&model.Outbound{}).Where("tag = ?", outboundTag).First(&ob).Error; err != nil {
		return nil
	}
	country := ob.Country
	if country == "" {
		country = "??"
	}
	region := ob.Region
	if region == "" {
		region = country
	}
	city := ob.City
	if city == "" {
		city = region
	}
	return []string{country, region, city}
}

func getProtocolDetails(uri, proto string) string {
	origProto := strings.ToLower(proto)
	if origProto == "hysteria2" || origProto == "hy2" {
		return "Hysteria2"
	}
	if origProto == "tuic" {
		return "TUIC"
	}
	if origProto == "trojan" {
		u, err := url.Parse(uri)
		if err == nil {
			net := u.Query().Get("type")
			if net == "" || net == "tcp" {
				return "Trojan-TCP"
			}
			return "Trojan-" + strings.ToUpper(net)
		}
		return "Trojan"
	}
	if origProto == "ss" || origProto == "shadowsocks" {
		return "SS"
	}
	if origProto == "mixed" {
		return "Mixed"
	}

	if origProto == "vmess" {
		parts := strings.Split(uri, "://")
		if len(parts) == 2 {
			if config, err := util.B64StrToByte(parts[1]); err == nil {
				var vmessJson map[string]interface{}
				if err := json.Unmarshal(config, &vmessJson); err == nil {
					net, _ := vmessJson["net"].(string)
					if net == "tcp" || net == "" {
						return "VMess-TCP"
					}
					return "VMess-" + strings.ToUpper(net)
				}
			}
		}
		return "VMess"
	}

	if origProto == "vless" {
		u, err := url.Parse(uri)
		if err == nil {
			net := u.Query().Get("type")
			if net == "tcp" || net == "" {
				return "VLESS原版"
			}
			return "VLESS-" + strings.ToUpper(net)
		}
		return "VLESS"
	}

	return strings.ToUpper(proto)
}
