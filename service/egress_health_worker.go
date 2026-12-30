package service

import (
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
	"github.com/alireza0/s-ui/logger"
)

var egressHealthWorkerOnce sync.Once
var egressReloadMu sync.Mutex
var lastEgressReload time.Time

// isEgressCheckRunning 防止并发：同一时刻只允许一个 check 实例运行
var isEgressCheckRunning atomic.Bool

// 进度追踪：已完成数 / 总数
var egressProgressDone atomic.Int32
var egressProgressTotal atomic.Int32
var nodeProgressDone atomic.Int32
var nodeProgressTotal atomic.Int32

// egressReloadFns 存储 reload 回调，供手动触发时使用
var egressReloadFns []func() error

const minimumEgressReloadInterval = 15 * time.Minute

func canReloadEgress(now time.Time) bool {
	egressReloadMu.Lock()
	defer egressReloadMu.Unlock()
	if !lastEgressReload.IsZero() && now.Sub(lastEgressReload) < minimumEgressReloadInterval {
		return false
	}
	lastEgressReload = now
	return true
}

// nextDailyAt 计算距今最近的下一个 hour:minute（本地时间）
func nextDailyAt(hour, minute int) time.Duration {
	now := time.Now()
	next := time.Date(now.Year(), now.Month(), now.Day(), hour, minute, 0, 0, now.Location())
	if !next.After(now) {
		next = next.Add(24 * time.Hour)
	}
	return time.Until(next)
}

// nextScheduledRun 从数据库读取 healthCheckTime 设置（格式 HH:MM），
// 计算距下一次运行的时长。解析失败时默认使用 03:30。
func nextScheduledRun() (time.Duration, string) {
	timeStr := GetHealthCheckTime() // e.g. "03:30"
	parts := strings.SplitN(timeStr, ":", 2)
	hour, minute := 3, 30
	if len(parts) == 2 {
		if h, err := strconv.Atoi(parts[0]); err == nil && h >= 0 && h <= 23 {
			hour = h
		}
		if m, err := strconv.Atoi(parts[1]); err == nil && m >= 0 && m <= 59 {
			minute = m
		}
	}
	return nextDailyAt(hour, minute), timeStr
}

// StartEgressHealthWorker 启动出口健康检查 Worker：
//   - 按 healthCheckTime 的次日偏移30分钟运行，避开节点健康检查
//   - 每天仅运行一次
//   - 用户可通过前端手动触发
func StartEgressHealthWorker(reload ...func() error) {
	egressReloadFns = reload
	egressHealthWorkerOnce.Do(func() {
		go func() {
			// If a common egress pool is starved (public proxies churn
			// fast), heal it shortly after startup instead of waiting
			// for the daily round.
			time.Sleep(90 * time.Second)
			if egressSlimMode() {
				logger.Info("EgressHealthWorker: slim mode startup health check for common pools")
				safeRunEgressHealthCheck()
				return
			}
			if db := database.GetDB(); db != nil {
				for _, pair := range commonEgressLocationPairs() {
					var count int64
					db.Model(&model.Outbound{}).
						Where("tag LIKE ? AND available = ? AND country = ? AND city = ?", "hproxy-%", true, pair[0], pair[1]).
						Count(&count)
					if count < 2 {
						logger.Infof("EgressHealthWorker: common pool %s/%s starved (%d available), running health check", pair[0], pair[1], count)
						safeRunEgressHealthCheck()
						break
					}
				}
			}
		}()
		go func() {
			if egressSlimMode() {
				ticker := time.NewTicker(time.Hour)
				defer ticker.Stop()
				for range ticker.C {
					safeRunEgressHealthCheck()
				}
			}
		}()
		go func() {
			for {
				d, configured := nextScheduledRun()
				d += 30 * time.Minute
				logger.Infof("EgressHealthWorker: next daily run in %v (%s +30m)", d.Round(time.Minute), configured)
				time.Sleep(d)
				safeRunEgressHealthCheck()
			}
		}()
	})
}

// TriggerEgressHealthCheck 供 UI 手动触发；若已在运行则返回 false
func TriggerEgressHealthCheck() bool {
	if !isEgressCheckRunning.CompareAndSwap(false, true) {
		return false // 已有实例在跑，拒绝
	}
	go func() {
		defer isEgressCheckRunning.Store(false)
		runEgressHealthCheck(egressReloadFns...)
	}()
	return true
}

// IsEgressCheckRunning 查询当前是否正在检测（供 UI 显示状态）
func IsEgressCheckRunning() bool {
	return isEgressCheckRunning.Load()
}

// GetEgressProgress 返回出口检测进度 (done, total)
func GetEgressProgress() (int32, int32) {
	return egressProgressDone.Load(), egressProgressTotal.Load()
}

// GetNodeProgress 返回节点检测进度 (done, total)
func GetNodeProgress() (int32, int32) {
	return nodeProgressDone.Load(), nodeProgressTotal.Load()
}

// ResetEgressProgress 重置进度计数器
func ResetEgressProgress(total int32) {
	egressProgressDone.Store(0)
	egressProgressTotal.Store(total)
}

// ResetNodeProgress 重置节点检测进度计数器
func ResetNodeProgress(total int32) {
	nodeProgressDone.Store(0)
	nodeProgressTotal.Store(total)
}

func safeRunEgressHealthCheck() {
	if !isEgressCheckRunning.CompareAndSwap(false, true) {
		logger.Info("EgressHealthWorker: 上次检测仍在运行，跳过本次")
		return
	}
	defer isEgressCheckRunning.Store(false)
	runEgressHealthCheck(egressReloadFns...)
}

func refreshStaleCandidateSubscriptions() {
	db := database.GetDB()
	if db == nil {
		return
	}
	var subs []model.Subscription
	if err := db.Where("name IN ?", []string{"HProxy Live Candidates", "ProxyScrape Live Candidates", "Monosans Live Candidates", "Geonode Live Candidates", "Proxifly Live Candidates"}).Find(&subs).Error; err != nil {
		return
	}
	for _, sub := range subs {
		if time.Now().Unix()-sub.LastUpdate < 15*60 {
			continue
		}
		if result, err := (&SubscriptionService{}).Refresh(sub.Id); err != nil {
			logger.Warningf("EgressHealthWorker: candidate refresh %s failed: %v", sub.Name, err)
		} else {
			logger.Infof("EgressHealthWorker: candidate refresh %s imported %d", sub.Name, result.Success)
		}
	}
}

func runEgressHealthCheck(reload ...func() error) {
	db := database.GetDB()
	if db == nil {
		return
	}
	refreshStaleCandidateSubscriptions()
	endpointTags := syncEndpointCandidates(db)

	tags := []string{"warp-6eV"}
	// 1. Regional pools (Cloudflare and Proton) are high-priority: test them FIRST
	for _, region := range GetProtonEgressRegions(db) {
		if region.OutboundTag != "" {
			tags = append(tags, region.OutboundTag)
		}
	}
	for _, region := range GetActiveCloudflareRegions(db) {
		if region.OutboundTag != "" {
			tags = append(tags, region.OutboundTag)
		}
	}

	var protonTags []string
	protonCutoff := time.Now().Add(-25 * time.Hour).Unix()
	// 2. Proton child nodes: daily check
	db.Model(&model.Outbound{}).
		Where("tag LIKE ? AND (last_test_time < ? OR available = ?)", "out-proton-%", protonCutoff, false).
		Order("last_test_time ASC").Limit(150).Pluck("tag", &protonTags)

	// 3. Seed nodes: background check
	var seedTags []string
	var seedSubscription model.Subscription
	if egressSlimMode() {
		logger.Info("EgressHealthWorker: slim mode, seed inventory not probed")
	} else if db.Where("name = ?", "Local v2rayN Seed Nodes").First(&seedSubscription).Error == nil {
		db.Model(&model.Outbound{}).
			Where("subscription_id = ? AND (last_test_time < ? OR available = ?)", seedSubscription.Id, protonCutoff, false).
			// The imported report is not ordered by quality; testing only the first
			// 1500 repeatedly biases the pool toward a dead prefix. Sample the full
			// inventory so healthy endpoints from later countries can be promoted.
			Order("RANDOM()").Limit(8000).Pluck("tag", &seedTags)
	}

	// Capture the beginning of this round. Pool promotion must only use rows
	// written by this health pass, never stale availability from a subscription
	// refresh or an earlier run.
	roundStart := time.Now().Unix()
	// 设置总进度（包含 HProxy）
	var hproxyTags []string
	hproxyQuery := db.Model(&model.Outbound{}).
		// Subscription refreshes update last_test_time even before a real
		// target probe. Do not use that timestamp as a health gate: every
		// round must explicitly screen the HProxy inventory.
		Where("tag LIKE ?", "hproxy-%")
	if egressSlimMode() {
		// Slim mode only keeps the common pools alive; probing the
		// full inventory daily is the cost this mode exists to cut.
		pairs := commonEgressLocationPairs()
		conds := make([]string, 0, len(pairs))
		args := make([]interface{}, 0, len(pairs)*2)
		for _, pair := range pairs {
			conds = append(conds, "(country = ? AND city = ?)")
			args = append(args, pair[0], pair[1])
		}
		hproxyQuery = hproxyQuery.Where(strings.Join(conds, " OR "), args...)
	}
	hproxyQuery.Order("last_test_time ASC").Limit(2500).Pluck("tag", &hproxyTags)

	total := int32(len(tags) + len(protonTags) + len(endpointTags) + len(seedTags) + len(hproxyTags))
	ResetEgressProgress(total)
	logger.Infof("EgressHealthWorker: 开始检测 %d 个出口节点", total)

	results, err := (&NodeTestService{}).TestSelectedAndSave(tags, min(len(tags), 12))
	egressProgressDone.Add(int32(len(tags)))
	if err != nil {
		logger.Warning("egress health check failed:", err)
	} else {
		for _, result := range results {
			if !result.Available {
				logger.Warningf("egress pool %s unavailable: %s", result.Tag, result.Error)
			}
		}
	}

	// HProxy backs the public 300-port pool. Test it before the slower
	// seed/WireGuard background round so pool promotion is not delayed by
	// unrelated UDP endpoints.
	hproxyPassed := 0
	endpointPassed := 0
	poolRebuilt := 0
	if len(hproxyTags) > 0 {
		proxyResults, proxyErr := (&NodeTestService{}).TestSelectedAndSave(hproxyTags, 50)
		egressProgressDone.Add(int32(len(hproxyTags)))
		if proxyErr != nil {
			logger.Warning("public-proxy candidate health check failed:", proxyErr)
		} else {
			for _, result := range proxyResults {
				if result.Available && strings.HasPrefix(result.Tag, "hproxy-") {
					hproxyPassed++
				}
			}
			logger.Infof("public-proxy candidate health check finished: tested=%d passed=%d", len(proxyResults), hproxyPassed)
		}
	}

	// 2. Proton child nodes: daily check (tags already collected above)
	if len(protonTags) > 0 {
		protonResults, err := (&NodeTestService{}).TestSelectedAndSave(protonTags, 10)
		egressProgressDone.Add(int32(len(protonTags)))
		if err != nil {
			logger.Warning("Proton child health check failed:", err)
		} else {
			passed := 0
			for _, result := range protonResults {
				if result.Available {
					passed++
				}
			}
			logger.Infof("Proton child health check finished: tested=%d passed=%d", len(protonResults), passed)
		}
	}
	if len(endpointTags) > 0 {
		// Test the complete endpoint inventory.  These are the only candidates
		// that can provide additional regions beyond the public-proxy pool; a
		// 20-worker cap avoids exhausting the VPS while preserving coverage.
		endpointResults, endpointErr := (&NodeTestService{}).TestSelectedAndSave(endpointTags, 20)
		egressProgressDone.Add(int32(len(endpointTags)))
		if endpointErr != nil {
			logger.Warning("EgressHealthWorker: endpoint health check failed:", endpointErr)
		}
		for _, result := range endpointResults {
			if result != nil && result.Available {
				endpointPassed++
			}
		}
	}

	// 3. Seed nodes: background check (tags already collected above)
	seedPassed := 0
	if len(seedTags) > 0 {
		seedResults, err := (&NodeTestService{}).TestSelectedAndSave(seedTags, 40)
		egressProgressDone.Add(int32(len(seedTags)))
		if err != nil {
			logger.Warning("seed client node health check failed:", err)
		} else {
			failures := make(map[string]int)
			for _, result := range seedResults {
				if result.Available {
					seedPassed++
				} else {
					failures[seedFailureClass(result.Error)]++
				}
			}
			logger.Infof("seed client node health check finished: tested=%d passed=%d failures=%v", len(seedResults), seedPassed, failures)
		}
	}

	// Promote only after both HProxy and the optional local seed source have
	// completed. This lets the user-provided v2rayN report contribute healthy
	// exits instead of rebuilding prematurely from the 75 HProxy survivors.
	if hproxyPassed > 0 || seedPassed > 0 || endpointPassed > 0 {
		var poolErr error
		poolRebuilt, poolErr = rebuildPublicPool(roundStart)
		if poolErr != nil {
			logger.Warning("public pool rebuild skipped:", poolErr)
		} else {
			logger.Infof("public pool rebuilt from %d fresh healthy exits", poolRebuilt)
		}
	}

	if poolRebuilt > 0 || hproxyPassed > 0 || seedPassed > 0 || endpointPassed > 0 {
		// Subscription links embed one node per active region; regenerate
		// them so newly verified regions appear without a service restart.
		if _, err := EnsureSUIClients(db); err != nil {
			logger.Warning("subscription link refresh after egress promotion failed:", err)
		}
	}
	if (poolRebuilt > 0 || hproxyPassed > 0 || seedPassed > 0 || endpointPassed > 0) && len(reload) > 0 && reload[0] != nil && canReloadEgress(time.Now()) {
		if err := reload[0](); err != nil {
			logger.Warning("sing-box reload after egress promotion failed:", err)
		} else {
			logger.Infof("sing-box reloaded after promoting %d public-proxy, %d seed, and %d endpoint exits", hproxyPassed, seedPassed, endpointPassed)
		}
	}
}

func seedFailureClass(err string) string {
	err = strings.ToLower(strings.TrimSpace(err))
	switch {
	case err == "":
		return "unknown"
	case strings.Contains(err, "not found in sing-box"):
		return "not_loaded"
	case strings.Contains(err, "deadline") || strings.Contains(err, "timeout"):
		return "timeout"
	case strings.Contains(err, "network is unreachable"):
		return "unreachable"
	case strings.Contains(err, "tls"):
		return "tls"
	case strings.Contains(err, "dns") || strings.Contains(err, "lookup"):
		return "dns"
	default:
		return "other"
	}
}
