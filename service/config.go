package service

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/alireza0/s-ui/core"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
	"github.com/alireza0/s-ui/logger"
	"github.com/alireza0/s-ui/util/common"
)

var (
	LastUpdate int64
	corePtr    *core.Core
	// coreMutex serializes StartCore/StopCore/RestartCore to prevent concurrent
	// restarts (e.g., from multiple subscription auto-updates) from racing and
	// leaving sing-box in a half-started state with "address already in use".
	coreMutex sync.Mutex
	// lastAppliedInboundHash tracks the hash of inbounds from the last successful
	// core start. RestartCore skips the disruptive stop/start if inbounds are
	// unchanged (e.g., outbound-only egress promotions), preventing brief SUI
	// outages during client speed tests.
	lastAppliedInboundHash string
	lastAppliedRouteHash   string
	inboundHashMu          sync.Mutex
)

type ConfigService struct {
	ClientService
	TlsService
	SettingService
	InboundService
	OutboundService
	ServicesService
	EndpointService
}

type SingBoxConfig struct {
	Log          json.RawMessage   `json:"log"`
	Dns          json.RawMessage   `json:"dns"`
	Ntp          json.RawMessage   `json:"ntp"`
	Inbounds     []json.RawMessage `json:"inbounds"`
	Outbounds    []json.RawMessage `json:"outbounds"`
	Services     []json.RawMessage `json:"services"`
	Endpoints    []json.RawMessage `json:"endpoints"`
	Route        json.RawMessage   `json:"route"`
	Experimental json.RawMessage   `json:"experimental"`
}

func NewConfigService(core *core.Core) *ConfigService {
	corePtr = core
	// Initialize and start periodic auto-updater for multi-country cache
	GetCountryCache().StartAutoUpdater(12 * time.Hour)
	return &ConfigService{}
}

func (s *ConfigService) GetConfig(data string) (*SingBoxConfig, error) {
	var err error
	if len(data) == 0 {
		data, err = s.SettingService.GetConfig()
		if err != nil {
			return nil, err
		}
	}
	singboxConfig := SingBoxConfig{}
	err = json.Unmarshal([]byte(data), &singboxConfig)
	if err != nil {
		return nil, err
	}

	if s.sanitizeConfig(&singboxConfig) {
		cleanData := map[string]json.RawMessage{
			"log":          singboxConfig.Log,
			"dns":          singboxConfig.Dns,
			"ntp":          singboxConfig.Ntp,
			"route":        singboxConfig.Route,
			"experimental": singboxConfig.Experimental,
		}
		if raw, err := json.Marshal(cleanData); err == nil {
			_ = s.SettingService.SaveConfig(database.GetDB(), raw)
		}
	}

	singboxConfig.Inbounds, err = s.InboundService.GetAllConfig(database.GetDB())
	if err != nil {
		return nil, err
	}
	singboxConfig.Outbounds, err = s.OutboundService.GetAllConfig(database.GetDB())
	if err != nil {
		return nil, err
	}
	singboxConfig.Services, err = s.ServicesService.GetAllConfig(database.GetDB())
	if err != nil {
		return nil, err
	}
	singboxConfig.Endpoints, err = s.EndpointService.GetAllConfig(database.GetDB())
	if err != nil {
		return nil, err
	}
	EnsureCloudflarePoolsInOutbounds(&singboxConfig, database.GetDB())
	EnsureProtonPoolsInOutbounds(&singboxConfig, database.GetDB())
	EnsureHProxyPoolsInOutbounds(&singboxConfig, database.GetDB())
	EnsureSeedPoolInOutbounds(&singboxConfig, database.GetDB())
	s.SanitizeOutboundDependencies(&singboxConfig)
	return &singboxConfig, nil
}

func (s *ConfigService) StartCore(defaultConfig string) error {
	coreMutex.Lock()
	defer coreMutex.Unlock()
	return s.startCoreLocked(defaultConfig)
}

func (s *ConfigService) startCoreLocked(defaultConfig string) error {
	if corePtr.IsRunning() {
		return nil
	}
	singboxConfig, err := s.GetConfig(defaultConfig)
	if err != nil {
		return err
	}

	for attempt := 0; attempt < 5; attempt++ {
		s.SanitizeOutboundDependencies(singboxConfig)
		rawConfig, err := json.MarshalIndent(singboxConfig, "", "  ")
		if err != nil {
			return err
		}
		err = corePtr.Start(rawConfig)
		if err == nil {
			logger.Info("sing-box started")
			// Record inbound hash after successful start
			if h, herr := s.computeInboundHash(); herr == nil {
				inboundHashMu.Lock()
				lastAppliedInboundHash = h
				inboundHashMu.Unlock()
			}
			if h, herr := s.computeRouteHash(); herr == nil {
				inboundHashMu.Lock()
				lastAppliedRouteHash = h
				inboundHashMu.Unlock()
			}
			return nil
		}

		errMsg := err.Error()
		logger.Error("start sing-box err:", errMsg)

		// Self-healing: if an inbound failed initialization or port bind, isolate it and retry.
		if strings.Contains(errMsg, "inbound") {
			if strings.Contains(errMsg, "address already in use") {
				// Ports not yet released (e.g., old core still shutting down).
				// WAIT and retry instead of stripping inbounds - removing all inbounds
				// leaves the service running with zero listeners (P0 outage).
				if attempt < 4 {
					logger.Warningf("Inbound ports still in use, waiting 3s before retry (attempt %d/5)", attempt+1)
					time.Sleep(3 * time.Second)
					continue
				}
				return fmt.Errorf("inbound ports still in use after 5 attempts: %s", errMsg)
			}
			removed := false
			for i, inRaw := range singboxConfig.Inbounds {
				var inMap map[string]interface{}
				if json.Unmarshal(inRaw, &inMap) == nil {
					if tag, ok := inMap["tag"].(string); ok && tag != "" {
						if strings.Contains(errMsg, tag) {
							logger.Warningf("Self-healing: isolating problematic inbound '%s' and retrying startup", tag)
							singboxConfig.Inbounds = append(singboxConfig.Inbounds[:i], singboxConfig.Inbounds[i+1:]...)
							removed = true
							break
						}
					}
				}
			}
			if removed {
				continue
			}
		}

		// Self-healing: if an outbound or dependency failed, isolate or sanitize it and retry
		if strings.Contains(errMsg, "dependency") || strings.Contains(errMsg, "outbound") {
			removed := false
			for i, obRaw := range singboxConfig.Outbounds {
				var obMap map[string]interface{}
				if json.Unmarshal(obRaw, &obMap) == nil {
					tag, _ := obMap["tag"].(string)
					if tag != "" && strings.Contains(errMsg, tag) {
						logger.Warningf("Self-healing: isolating problematic outbound '%s' and retrying startup", tag)
						singboxConfig.Outbounds = append(singboxConfig.Outbounds[:i], singboxConfig.Outbounds[i+1:]...)
						removed = true
						break
					}
				}
			}
			if removed {
				continue
			}
		}

		return err
	}
	return nil
}

func (s *ConfigService) SanitizeOutboundDependencies(singboxConfig *SingBoxConfig) {
	if singboxConfig == nil {
		return
	}
	validTags := make(map[string]bool)
	validTags["direct"] = true
	validTags["block"] = true

	for _, epRaw := range singboxConfig.Endpoints {
		var epMap map[string]interface{}
		if json.Unmarshal(epRaw, &epMap) == nil {
			if tag, ok := epMap["tag"].(string); ok && tag != "" {
				validTags[tag] = true
			}
		}
	}
	for _, obRaw := range singboxConfig.Outbounds {
		var obMap map[string]interface{}
		if json.Unmarshal(obRaw, &obMap) == nil {
			if tag, ok := obMap["tag"].(string); ok && tag != "" {
				validTags[tag] = true
			}
		}
	}

	cleanOutbounds := make([]json.RawMessage, 0, len(singboxConfig.Outbounds))
	for _, obRaw := range singboxConfig.Outbounds {
		var obMap map[string]interface{}
		if err := json.Unmarshal(obRaw, &obMap); err != nil {
			continue
		}
		obType, _ := obMap["type"].(string)
		tag, _ := obMap["tag"].(string)

		if obType == "urltest" || obType == "selector" {
			if members, ok := obMap["outbounds"].([]interface{}); ok {
				var validMembers []string
				for _, m := range members {
					if mStr, ok := m.(string); ok && validTags[mStr] {
						validMembers = append(validMembers, mStr)
					}
				}
				if len(validMembers) > 0 {
					obMap["outbounds"] = validMembers
					if updated, err := json.Marshal(obMap); err == nil {
						cleanOutbounds = append(cleanOutbounds, updated)
						continue
					}
				} else {
					logger.Warningf("Sanitizer: pool %s had no valid members, falling back to direct", tag)
					obMap["type"] = "direct"
					delete(obMap, "outbounds")
					delete(obMap, "url")
					delete(obMap, "interval")
					if updated, err := json.Marshal(obMap); err == nil {
						cleanOutbounds = append(cleanOutbounds, updated)
						continue
					}
				}
			}
		}
		cleanOutbounds = append(cleanOutbounds, obRaw)
	}
	singboxConfig.Outbounds = cleanOutbounds
}

func (s *ConfigService) RestartCore() error {
	coreMutex.Lock()
	defer coreMutex.Unlock()
	return s.restartCoreLocked()
}

func (s *ConfigService) restartCoreLocked() error {
	// Fundamental fix: skip disruptive restart if inbounds are unchanged.
	// Egress promotions and subscription updates often change only outbounds;
	// restarting for those causes brief SUI outages (client -1 during tests).
	// Only stop/start when the inbound listeners actually changed.
	if newHash, err := s.computeInboundHash(); err == nil {
		newRouteHash, routeErr := s.computeRouteHash()
		inboundHashMu.Lock()
		oldHash := lastAppliedInboundHash
		oldRouteHash := lastAppliedRouteHash
		inboundHashMu.Unlock()
		if oldHash != "" && oldHash == newHash && routeErr == nil && oldRouteHash == newRouteHash {
			logger.Info("Skip sing-box restart: inbounds unchanged (outbound-only update)")
			return nil
		}
	}
	err := s.stopCoreLocked()
	if err != nil {
		return err
	}
	// Wait for old core to fully release ports before starting new one.
	// Without this, StartCore hits "address already in use" and its self-healing
	// logic strips ALL inbounds, leaving the service running with zero listeners
	// (all 541xx ports dead, subscription serving dead nodes).
	for i := 0; i < 30; i++ {
		if !corePtr.IsRunning() {
			break
		}
		time.Sleep(500 * time.Millisecond)
	}
	// Extra grace period for OS to release TCP ports
	time.Sleep(2 * time.Second)
	return s.startCoreLocked("")
}

// computeRouteHash tracks persisted routing rules separately from inbound
// listeners. Pool promotion changes only route bindings; treating it as an
// outbound-only change would leave the running sing-box process using stale
// pool-socks routes and produce "router outbound not found" errors.
func (s *ConfigService) computeRouteHash() (string, error) {
	db := database.GetDB()
	if db == nil {
		return "", fmt.Errorf("database is not initialized")
	}
	var setting model.Setting
	if err := db.Where("key = ?", "config").First(&setting).Error; err != nil {
		return "", err
	}
	var config map[string]json.RawMessage
	if err := json.Unmarshal([]byte(setting.Value), &config); err != nil {
		return "", err
	}
	route := config["route"]
	// Egress promotions change derived inbound users, auth_user route
	// rules and pool membership without touching persisted inbounds.
	// Hash them too, otherwise RestartCore skips the restart and newly
	// verified regions stay unknown-UUID until the next service start.
	var egressState []byte
	for _, region := range GetActiveEgressRegions(db) {
		egressState = append(egressState, region.Code...)
		egressState = append(egressState, 0)
	}
	var memberTags []string
	_ = db.Model(&model.Outbound{}).
		Where("tag LIKE ? AND available = ?", "hproxy-%", true).
		Order("tag ASC").Pluck("tag", &memberTags).Error
	for _, tag := range memberTags {
		egressState = append(egressState, tag...)
		egressState = append(egressState, 0)
	}
	h := sha256.Sum256(append(route, egressState...))
	return hex.EncodeToString(h[:]), nil
}

// computeInboundHash returns a stable SHA256 hash of the persisted listener and
// authentication configuration.  Do not hash GetConfig().Inbounds here: those
// generated inbounds contain health-derived regional users, so an outbound
// health promotion used to look like an inbound edit and caused a full core
// restart (and a short outage on every SUI port).
func (s *ConfigService) computeInboundHash() (string, error) {
	db := database.GetDB()
	if db == nil {
		return "", fmt.Errorf("database is not initialized")
	}

	type inboundFingerprint struct {
		ID      uint            `json:"id"`
		Type    string          `json:"type"`
		Tag     string          `json:"tag"`
		TLSID   uint            `json:"tls_id"`
		Options json.RawMessage `json:"options"`
		Server  json.RawMessage `json:"tls_server,omitempty"`
	}
	type clientFingerprint struct {
		ID       uint            `json:"id"`
		Enable   bool            `json:"enable"`
		Name     string          `json:"name"`
		Config   json.RawMessage `json:"config"`
		Inbounds json.RawMessage `json:"inbounds"`
	}

	var inbounds []model.Inbound
	if err := db.Preload("Tls").Order("id ASC").Find(&inbounds).Error; err != nil {
		return "", err
	}
	stableInbounds := make([]inboundFingerprint, 0, len(inbounds))
	for _, inbound := range inbounds {
		fp := inboundFingerprint{
			ID: inbound.Id, Type: inbound.Type, Tag: inbound.Tag,
			TLSID: inbound.TlsId, Options: inbound.Options,
		}
		if inbound.Tls != nil {
			fp.Server = inbound.Tls.Server
		}
		stableInbounds = append(stableInbounds, fp)
	}

	var clients []model.Client
	if err := db.Order("id ASC").Find(&clients).Error; err != nil {
		return "", err
	}
	stableClients := make([]clientFingerprint, 0, len(clients))
	for _, client := range clients {
		stableClients = append(stableClients, clientFingerprint{
			ID: client.Id, Enable: client.Enable, Name: client.Name,
			Config: client.Config, Inbounds: client.Inbounds,
		})
	}

	inboundBytes, err := json.Marshal(struct {
		Inbounds []inboundFingerprint `json:"inbounds"`
		Clients  []clientFingerprint  `json:"clients"`
	}{stableInbounds, stableClients})
	if err != nil {
		return "", err
	}
	h := sha256.Sum256(inboundBytes)
	return hex.EncodeToString(h[:]), nil
}

func (s *ConfigService) restartCoreWithConfig(config json.RawMessage) error {
	err := s.StopCore()
	if err != nil {
		return err
	}
	return s.StartCore(string(config))
}

func (s *ConfigService) StopCore() error {
	coreMutex.Lock()
	defer coreMutex.Unlock()
	return s.stopCoreLocked()
}

func (s *ConfigService) stopCoreLocked() error {
	err := corePtr.Stop()
	if err != nil {
		return err
	}
	logger.Info("sing-box stopped")
	return nil
}

func (s *ConfigService) Save(obj string, act string, data json.RawMessage, initUsers string, loginUser string, hostname string) ([]string, error) {
	var err error
	var objs []string = []string{obj}

	db := database.GetDB()
	tx := db.Begin()
	defer func() {
		if err == nil {
			tx.Commit()
			// Try to start core if it is not running
			if !corePtr.IsRunning() {
				s.StartCore("")
			}
		} else {
			tx.Rollback()
		}
	}()

	switch obj {
	case "clients":
		var inboundIds []uint
		inboundIds, err = s.ClientService.Save(tx, act, data, hostname)
		if err == nil && len(inboundIds) > 0 {
			objs = append(objs, "inbounds")
			err = s.InboundService.RestartInbounds(tx, inboundIds)
			if err != nil {
				return nil, common.NewErrorf("failed to update users for inbounds: %v", err)
			}
		}
	case "tls":
		err = s.TlsService.Save(tx, act, data, hostname)
		objs = append(objs, "clients", "inbounds")
	case "inbounds":
		err = s.InboundService.Save(tx, act, data, initUsers, hostname)
		objs = append(objs, "clients")
	case "outbounds":
		err = s.OutboundService.Save(tx, act, data)
	case "services":
		err = s.ServicesService.Save(tx, act, data)
	case "endpoints":
		err = s.EndpointService.Save(tx, act, data)
	case "config":
		err = s.SettingService.SaveConfig(tx, data)
		if err != nil {
			return nil, err
		}
		err = s.restartCoreWithConfig(data)
	case "settings":
		err = s.SettingService.Save(tx, data)
	default:
		return nil, common.NewError("unknown object: ", obj)
	}
	if err != nil {
		return nil, err
	}

	dt := time.Now().Unix()
	err = tx.Create(&model.Changes{
		DateTime: dt,
		Actor:    loginUser,
		Key:      obj,
		Action:   act,
		Obj:      data,
	}).Error
	if err != nil {
		return nil, err
	}

	LastUpdate = time.Now().Unix()

	return objs, nil
}

func (s *ConfigService) CheckChanges(lu string) (bool, error) {
	if lu == "" {
		return true, nil
	}
	if LastUpdate == 0 {
		db := database.GetDB()
		var count int64
		err := db.Model(model.Changes{}).Where("date_time > " + lu).Count(&count).Error
		if err == nil {
			LastUpdate = time.Now().Unix()
		}
		return count > 0, err
	} else {
		intLu, err := strconv.ParseInt(lu, 10, 64)
		return LastUpdate > intLu, err
	}
}

func (s *ConfigService) GetChanges(actor string, chngKey string, count string) []model.Changes {
	c, _ := strconv.Atoi(count)
	whereString := "`id`>0"
	if len(actor) > 0 {
		whereString += " and `actor`='" + actor + "'"
	}
	if len(chngKey) > 0 {
		whereString += " and `key`='" + chngKey + "'"
	}
	db := database.GetDB()
	var chngs []model.Changes
	err := db.Model(model.Changes{}).Where(whereString).Order("`id` desc").Limit(c).Scan(&chngs).Error
	if err != nil {
		logger.Warning(err)
	}
	return chngs
}

func (s *ConfigService) sanitizeConfig(singboxConfig *SingBoxConfig) bool {
	modified := false
	if len(singboxConfig.Route) > 0 {
		var routeMap map[string]interface{}
		if err := json.Unmarshal(singboxConfig.Route, &routeMap); err == nil {
			if rules, ok := routeMap["rules"].([]interface{}); ok {
				newRules := make([]interface{}, 0, len(rules))
				hasSniff := false
				for _, r := range rules {
					if rMap, ok := r.(map[string]interface{}); ok {
						action, _ := rMap["action"].(string)
						if action == "hijack-dns" {
							modified = true
							continue
						}
						// Strip legacy broken outbound targets
						if ob, _ := rMap["outbound"].(string); ob == "warp-6eV" || strings.HasPrefix(ob, "out-ep-") || strings.HasPrefix(ob, "out-proton-") {
							modified = true
							continue
						}
						// Strip old auth_user rules for clean regeneration
						if _, hasAuth := rMap["auth_user"]; hasAuth {
							modified = true
							continue
						}
						if action == "sniff" {
							hasSniff = true
						}
						newRules = append(newRules, r)
					}
				}
				if !hasSniff {
					newRules = append([]interface{}{map[string]interface{}{"action": "sniff"}}, newRules...)
					modified = true
				}
				activeRegions := GetActiveEgressRegions(database.GetDB())
				var clientNames []string
				_ = database.GetDB().Model(&model.Client{}).Pluck("name", &clientNames)
				if len(clientNames) == 0 {
					clientNames = []string{"admin", "my"}
				} else {
					hasAdmin := false
					for _, cn := range clientNames {
						if cn == "admin" {
							hasAdmin = true
							break
						}
					}
					if !hasAdmin {
						clientNames = append(clientNames, "admin")
					}
				}
				newRules = InjectEgressRouteRulesForClients(newRules, clientNames, activeRegions)
				modified = true
				if modified {
					routeMap["rules"] = newRules
					if newRoute, err := json.Marshal(routeMap); err == nil {
						singboxConfig.Route = newRoute
					}
				}
			}
		}
	}
	if len(singboxConfig.Dns) > 0 {
		var dnsMap map[string]interface{}
		if err := json.Unmarshal(singboxConfig.Dns, &dnsMap); err == nil {
			servers, _ := dnsMap["servers"].([]interface{})
			if len(servers) == 0 {
				dnsMap["servers"] = []map[string]string{
					{"tag": "remote", "address": "udp://8.8.8.8"},
					{"tag": "cf", "address": "udp://1.1.1.1"},
					{"tag": "local", "address": "local"},
				}
				if newDns, err := json.Marshal(dnsMap); err == nil {
					singboxConfig.Dns = newDns
					modified = true
				}
			}
		}
	}
	return modified
}
