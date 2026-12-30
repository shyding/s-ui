package app

import (
	"log"
	"os"
	"time"

	"github.com/alireza0/s-ui/config"
	"github.com/alireza0/s-ui/core"
	"github.com/alireza0/s-ui/cronjob"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/logger"
	"github.com/alireza0/s-ui/service"
	"github.com/alireza0/s-ui/sub"
	"github.com/alireza0/s-ui/web"

	"github.com/op/go-logging"
)

type APP struct {
	service.SettingService
	configService *service.ConfigService
	webServer     *web.Server
	subServer     *sub.Server
	cronJob       *cronjob.CronJob
	logger        *logging.Logger
	core          *core.Core
}

func NewApp() *APP {
	return &APP{}
}

func (a *APP) Init() error {
	log.Printf("%v %v", config.GetName(), config.GetVersion())

	a.initLog()

	err := database.InitDB(config.GetDBPath())
	if err != nil {
		return err
	}

	// Seed Cloudflare endpoints if needed
	_ = service.SeedInitialCloudflareEndpoints(database.GetDB())
	if err := service.EnsureHProxySubscription(); err != nil {
		logger.Warning("failed to ensure HProxy subscription:", err)
	}
	if err := service.EnsureMonosansSubscription(); err != nil {
		logger.Warning("failed to ensure monosans subscription:", err)
	}
	if err := service.EnsureProxyScrapeSubscription(); err != nil {
		logger.Warning("failed to ensure ProxyScrape subscription:", err)
	}
	if err := service.EnsureGeonodeSubscription(); err != nil {
		logger.Warning("failed to ensure Geonode subscription:", err)
	}
	if err := service.EnsureProxiflySubscription(); err != nil {
		logger.Warning("failed to ensure Proxifly subscription:", err)
	}
	if err := service.EnsureUserProvidedSubscription(); err != nil {
		logger.Warning("failed to ensure user-provided subscription:", err)
	}
	if err := service.EnsureSeededClientNodesSubscription(); err != nil {
		logger.Warning("failed to ensure seeded client nodes subscription:", err)
	}
	if count, err := service.EnsureCachedProtonFreeNodes(database.GetDB()); err != nil {
		logger.Warning("failed to expand cached Proton free nodes:", err)
	} else if count > 0 {
		logger.Infof("expanded %d cached Proton free nodes", count)
	}
	if err := service.NormalizeStoredOutboundCountries(database.GetDB()); err != nil {
		logger.Warning("failed to normalize outbound countries:", err)
	}

	// 自动初始化38个 SUI 节点（幂等：已存在的不覆盖，重装后自动重建）
	if created, err := service.EnsureSUINodes(database.GetDB()); err != nil {
		logger.Warning("failed to ensure SUI nodes:", err)
	} else if created > 0 {
		logger.Infof("initialized %d SUI nodes (ports 54142-54179)", created)
	}
	if created, err := service.EnsureSUIClients(database.GetDB()); err != nil {
		logger.Warning("failed to ensure SUI subscription clients:", err)
	} else if created > 0 {
		logger.Infof("initialized %d SUI subscription clients (my/pool)", created)
	}
	// Bootstrap helpers mutate existing profiles/identities. Never run them
	// implicitly during a normal upgrade of an already configured server.
	if os.Getenv("SUI_BOOTSTRAP_COVERAGE") == "1" {
		if created, err := service.EnsureSUIInboundTypeCoverage(database.GetDB()); err != nil {
			logger.Warning("failed to ensure inbound type coverage:", err)
		} else if created > 0 {
			logger.Infof("initialized %d inbound type coverage entries", created)
		}
	}
	if os.Getenv("SUI_BOOTSTRAP_WIREGUARD") == "1" {
		if created, err := service.EnsureSUIWireGuardNodes(database.GetDB()); err != nil {
			logger.Warning("failed to ensure native WireGuard nodes:", err)
		} else if created > 0 {
			logger.Infof("initialized %d native WireGuard nodes (UDP 54181-54182)", created)
		}
		if err := service.ConfigureSUIWireGuardForwarding(database.GetDB()); err != nil {
			logger.Warning("failed to configure WireGuard UDP forwarding:", err)
		}
	}

	// Init Setting
	a.SettingService.GetAllSetting()

	a.core = core.NewCore()

	a.cronJob = cronjob.NewCronJob()
	a.webServer = web.NewServer()
	a.subServer = sub.NewServer()

	a.configService = service.NewConfigService(a.core)

	return nil
}

func (a *APP) Start() error {
	loc, err := a.SettingService.GetTimeLocation()
	if err != nil {
		return err
	}

	trafficAge, err := a.SettingService.GetTrafficAge()
	if err != nil {
		return err
	}

	err = a.cronJob.Start(loc, trafficAge)
	if err != nil {
		return err
	}

	err = a.webServer.Start()
	if err != nil {
		return err
	}

	err = a.subServer.Start()
	if err != nil {
		return err
	}

	err = a.configService.StartCore("")
	if err != nil {
		logger.Error(err)
	}

	// Start Cloudflare dynamic multi-region updater
	service.StartCloudflareDynamicUpdater(database.GetDB(), 15*time.Minute)

	// 出口健康检查 Worker：启动5分钟后跑第一次，之后每天凌晨04:30运行
	// 低并发(5)，确保不会导致 CPU 过高。手动触发请使用 /api/egressHealthCheck
	service.StartEgressHealthWorker(a.configService.RestartCore)
	service.StartNodeHealthWorker()
	(&service.SubscriptionService{}).StartAutoUpdate(a.configService.RestartCore)

	return nil
}

func (a *APP) Stop() {
	a.cronJob.Stop()
	err := a.subServer.Stop()
	if err != nil {
		logger.Warning("stop Sub Server err:", err)
	}
	err = a.webServer.Stop()
	if err != nil {
		logger.Warning("stop Web Server err:", err)
	}
	err = a.configService.StopCore()
	if err != nil {
		logger.Warning("stop Core err:", err)
	}
}

func (a *APP) initLog() {
	switch config.GetLogLevel() {
	case config.Debug:
		logger.InitLogger(logging.DEBUG)
	case config.Info:
		logger.InitLogger(logging.INFO)
	case config.Warn:
		logger.InitLogger(logging.WARNING)
	case config.Error:
		logger.InitLogger(logging.ERROR)
	default:
		log.Fatal("unknown log level:", config.GetLogLevel())
	}
}

func (a *APP) RestartApp() {
	a.Stop()
	a.Start()
}

func (a *APP) GetCore() *core.Core {
	return a.core
}
