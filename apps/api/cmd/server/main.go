// Command server is the API entrypoint. It wires configuration, logging, the
// database pool, the HTTP router and graceful shutdown, then serves until it
// receives SIGINT/SIGTERM.
package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	// Embed the IANA timezone database: the runtime image is distroless and
	// ships no /usr/share/zoneinfo, so without this TZ=Asia/Jakarta silently
	// falls back to UTC and timestamps log 7 hours off WIB.
	_ "time/tzdata"

	"github.com/labstack/echo/v4"
	"github.com/redis/go-redis/v9"

	"github.com/ahdirmai/jg-smm/apps/api/internal/adapter"
	analyticsprovider "github.com/ahdirmai/jg-smm/apps/api/internal/adapter/analytics"
	apifyadapter "github.com/ahdirmai/jg-smm/apps/api/internal/adapter/apify"
	"github.com/ahdirmai/jg-smm/apps/api/internal/adapter/crypto"
	"github.com/ahdirmai/jg-smm/apps/api/internal/adapter/dockerprovisioner"
	"github.com/ahdirmai/jg-smm/apps/api/internal/adapter/k8s"
	llmadapter "github.com/ahdirmai/jg-smm/apps/api/internal/adapter/llm"
	"github.com/ahdirmai/jg-smm/apps/api/internal/adapter/poolmgr"
	"github.com/ahdirmai/jg-smm/apps/api/internal/adapter/proxyresolver"
	smtpadapter "github.com/ahdirmai/jg-smm/apps/api/internal/adapter/smtp"
	storageadapter "github.com/ahdirmai/jg-smm/apps/api/internal/adapter/storage"
	"github.com/ahdirmai/jg-smm/apps/api/internal/adapter/transport"
	"github.com/ahdirmai/jg-smm/apps/api/internal/adapter/workerrpc"
	"github.com/ahdirmai/jg-smm/apps/api/internal/config"
	"github.com/ahdirmai/jg-smm/apps/api/internal/domain"
	apihttp "github.com/ahdirmai/jg-smm/apps/api/internal/http"
	"github.com/ahdirmai/jg-smm/apps/api/internal/obs"
	"github.com/ahdirmai/jg-smm/apps/api/internal/port"
	"github.com/ahdirmai/jg-smm/apps/api/internal/repository"
	"github.com/ahdirmai/jg-smm/apps/api/internal/service"
)

func main() {
	switch {
	case len(os.Args) > 1 && os.Args[1] == "healthcheck":
		os.Exit(healthcheck())
	case len(os.Args) > 1 && os.Args[1] == "seed":
		os.Exit(seed())
	}

	cfg, err := config.Load()
	if err != nil {
		slog.Error("config load failed", "err", err)
		os.Exit(1)
	}
	logger := obs.NewLogger(cfg.LogLevel)
	slog.SetDefault(logger)
	metrics := obs.NewMetrics()
	// Publish the monthly ceilings once at boot (P5-08): the budget alert
	// divides this instead of a constant in the rule file. A 0 budget publishes
	// no gauge, which disables the alert rather than making it fire on nothing.
	if cfg.ApifyBudgetUSD > 0 {
		metrics.BudgetCeiling.WithLabelValues("apify").Set(cfg.ApifyBudgetUSD)
	}
	if cfg.ProxyBudgetGB > 0 {
		metrics.BudgetCeiling.WithLabelValues("proxy").Set(cfg.ProxyBudgetGB * 1024 * 1024 * 1024)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	checkers := map[string]port.HealthChecker{}
	deps := apihttp.Dependencies{
		Health:             apihttp.NewHealthHandler(service.NewHealthService(checkers)),
		Metrics:            apihttp.NewMetricsHandler(),
		CORSAllowedOrigins: cfg.CORSAllowedOrigins,
	}

	// Database is optional at boot: if DATABASE_URL is unset the API still serves
	// (useful when migrations run separately). Failing to connect is fatal.
	if cfg.DatabaseURL != "" {
		pg, err := adapter.NewPostgres(ctx, cfg.DatabaseURL)
		if err != nil {
			logger.Error("database connect failed", "err", err)
			os.Exit(1)
		}
		defer pg.Close()
		checkers["postgres"] = pg
		logger.Info("database connected")

		// Proves the sqlc query path works end to end at boot: reads the
		// singleton team config (creating the default row on first run).
		teamSvc := service.NewTeamConfigService(repository.NewTeamConfigRepo(pg.Queries()))
		team, err := teamSvc.Get(ctx)
		if err != nil {
			logger.Error("team config bootstrap failed", "err", err)
			os.Exit(1)
		}
		logger.Info("team config loaded", "teamId", team.ID, "teamName", team.Name)

		// Auth: JWT access tokens + DB-backed refresh sessions.
		issuer, err := adapter.NewJWTIssuer(cfg.JWTSecret, cfg.JWTIssuer)
		if err != nil {
			logger.Error("jwt issuer init failed", "err", err)
			os.Exit(1)
		}
		authRepo := repository.NewAuthRepo(pg.Queries())
		authSvc := service.NewAuthService(authRepo, authRepo, issuer, adapter.SystemClock{})
		deps.Auth = apihttp.NewAuthHandler(authSvc, cfg.SecureCookies)

		// Audit trail (P6-10): records who changed what, and serves the
		// dashboard audit page. Mounted as middleware on the /api group so
		// one place covers every mutation, present and future.
		auditSvc := service.NewAuditService(repository.NewAuditRepo(pg.Queries()), service.AuditConfig{
			Clock:  adapter.SystemClock{},
			Logger: logger,
		})
		deps.Audit = apihttp.NewAuditHandler(auditSvc)

		// Team CRUD (P6-11): the single-team MVP roster. OWNER-administered;
		// the handler gates writes with the `admin` permission.
		userSvc := service.NewUserService(authRepo, authRepo, service.UserConfig{
			Clock:  adapter.SystemClock{},
			Logger: logger,
		})
		deps.Users = apihttp.NewUserHandler(userSvc)

		// Credential encryption (P1-07): accounts cannot be stored without it.
		sealer, err := crypto.NewAESGCMFromBase64(cfg.CredentialKeyBase64)
		if err != nil {
			logger.Error("credential key init failed", "err", err)
			os.Exit(1)
		}

		// The hub fans lifecycle events to dashboards over SSE (P1-17). Created
		// before the services that publish through it.
		hub := adapter.NewHub(cfg.SSEBuffer)

		// Worker callbacks (heartbeat / auth outcome / action verdict). The
		// worker container POSTs here; it never touches the DB directly.
		workerRepo := repository.NewWorkerRepo(pg.Queries(), pg.Pool())
		accountRepo := repository.NewAccountRepo(pg.Queries())
		logRepo := repository.NewProvisionLogRepo(pg.Queries())
		actionRepo := repository.NewActionRepo(pg.Queries())
		jobSvc := service.NewJobService(workerRepo, accountRepo, logRepo, actionRepo, adapter.SystemClock{}, hub, metrics, logger)
		deps.Internal = apihttp.NewInternalHandler(jobSvc, cfg.InternalAPISecret)

		// One live-view port allocator for both paths: the manual container API
		// and the packer's AUTO fallback. Sharing it is what keeps a manual
		// create and an auto-spawn from picking the same port.
		novnc := service.NewNovncAllocator(workerRepo, cfg.DockerPublicHost, cfg.NovncPortMin, cfg.NovncPortMax)

		// Bin-packing: accounts land in the first container with a free platform
		// slot; PROVISION_AUTO_CREATE is the fallback that spawns an AUTO
		// container when the fleet is full (P1-05).
		packer := service.NewPacker(workerRepo, accountRepo, service.PackerConfig{
			MaxPerContainer: cfg.MaxAccountsPerContainer,
			AutoCreate:      cfg.ProvisionAutoCreate,
			Clock:           adapter.SystemClock{},
			Logger:          logger,
			Novnc:           novnc,
		})

		// The provisioner driver: k8s in a cluster, docker on a workstation,
		// static for bookkeeping-only. Built here (before the container service
		// and the reconciler) because the delete path needs it directly — the
		// row is the reconciler's only view of desired state, so a delete must
		// tear the container down while the row still says STOPPED.
		// Egress routing (P1-07 `proxy_group`): resolve the pool bound to a
		// worker's accounts so its container reports the residential IP the
		// pool was bought for. Without this a whole fleet shares one datacentre
		// IP, which is what Instagram rate-limits first — logins fail with
		// ERR_HTTP_RESPONSE_CODE_FAILURE while the same request from an
		// ordinary host returns 200.
		proxyGroupRepo := repository.NewProxyGroupRepo(pg.Queries())
		proxyResolver := proxyresolver.New(proxyGroupRepo, sealer).
			WithGroups(repository.NewProxyGroupRepo(pg.Queries()))

		raw, err := provisionDriver(ctx, cfg, workerRepo, logRepo, logger, proxyResolver.ForWorker)
		if err != nil {
			logger.Error("provisioner init failed", "err", err)
			os.Exit(1)
		}
		driver := service.NewLoggingDriver(service.NewCapacityDriver(raw, cfg.ElasticPoolMaxActive), logRepo, adapter.SystemClock{}, logger)
		jobSvc.WithWorkerDriver(driver)

		// Redis is the transport for action queues and worker control
		// channels. It is optional: an unset URL leaves both the action
		// scheduler and the operator login flow off, but the dashboard still
		// serves.
		var publisher port.Publisher
		var redisClient *redis.Client
		if cfg.RedisURL != "" {
			rc, err := adapter.NewRedis(ctx, cfg.RedisURL)
			if err != nil {
				logger.Error("redis init failed", "err", err)
				os.Exit(1)
			}
			defer rc.Close()
			checkers["redis"] = rc
			redisClient = rc.Client()
			publisher = transport.NewPublisher(redisClient)
		}

		// --- stateless worker pool (boxd) ---------------------------------
		// In pool mode actions are PUSHED over HTTPS to a leased microVM. A nil
		// dispatcher keeps every legacy path intact, so a deployment that does
		// not opt in behaves exactly as before.
		var poolDispatch *service.PoolDispatch
		// Shared with the container service so a "clear sessions" sweep drops
		// the same slots the dispatcher leases from.
		var slotCoord *poolmgr.Slots
		if cfg.IsStatelessPool() && redisClient != nil {
			slotCoord = poolmgr.NewSlots(redisClient)
			poolDispatch = service.NewPoolDispatch(service.PoolDispatch{
				Workers:         workerRepo.ListPoolWorkers,
				Slots:           slotCoord,
				Lock:            poolmgr.NewLock(redisClient),
				RPC:             workerrpc.New(cfg.InternalAPISecret),
				Lease:           accountRepo.AcquireLease,
				Unlease:         accountRepo.ReleaseLease,
				Accounts:        accountRepo.GetByID,
				Proxy:           proxyResolver,
				Sealer:          sealer,
				Sessions:        repository.NewSessionRepo(pg.Queries()),
				LoginWorkerName: cfg.LoginWorkerName,
				LockTTL:         time.Duration(cfg.AccountLockTTLSeconds) * time.Second,
				SlotTTL:         time.Duration(cfg.WorkerLeaseTTLSeconds) * time.Second,
				Log:             logger,
			})
			// Seed the fleet and give every account its city/GPS/timezone.
			// Idempotent, so a restart reasserts rather than duplicates.
			bootstrapper := service.NewPoolBootstrapper(accountRepo, workerRepo, logger)
			defs, err := service.ParsePoolEndpoints(cfg.WorkerPoolEndpoints)
			if err != nil {
				logger.Error("worker pool endpoints invalid", "err", err)
				os.Exit(1)
			}
			if len(defs) == 0 {
				defs = service.DefaultPoolEndpoints(cfg.WorkerPoolSize)
			}
			// The login machine is seeded separately, so it exists even when the
			// operator listed only action workers.
			defs = ensureLoginWorker(defs, cfg.LoginWorkerName)
			if err := bootstrapper.EnsurePoolWorkers(ctx, defs); err != nil {
				logger.Error("pool bootstrap: workers", "err", err)
			}
			go func() {
				if _, err := bootstrapper.BackfillAccounts(ctx); err != nil {
					logger.Error("pool bootstrap: backfill", "err", err)
				}
			}()
			logger.Info("stateless worker pool enabled",
				"workers", len(defs), "lockTtl", cfg.AccountLockTTLSeconds, "leaseTtl", cfg.WorkerLeaseTTLSeconds)
		} else if cfg.IsStatelessPool() {
			logger.Warn("WORKER_POOL_MODE=stateless needs Redis for the slot coordinator; falling back to the legacy dispatch path")
		}

		// One waker shared by every trigger that needs a PAUSED container back:
		// a login, an action job, and an operator opening the live view. One
		// instance so the "is it already running?" check cannot diverge.
		waker := service.NewWaker(workerRepo, driver, logger)

		// Container API (P1-19): create/list/delete MANUAL containers. The
		// reconciler provisions the pod from the row this service writes.
		containerSvc := service.NewContainerService(workerRepo, accountRepo, packer, service.ContainerConfig{
			NoVNCSecret:     cfg.InternalAPISecret,
			NoVNCTicketTTL:  time.Duration(cfg.NoVNCTicketTTLSeconds) * time.Second,
			Clock:           adapter.SystemClock{},
			Logger:          logger,
			Stream:          hub,
			Logs:            logRepo,
			Driver:          driver,
			Novnc:           novnc,
			Control:         publisher,
			Waker:           waker,
			RPC:             workerrpc.New(cfg.InternalAPISecret),
			Slots:           slotCoord,
			LoginWorkerName: cfg.LoginWorkerName,
		})
		deps.Containers = apihttp.NewContainerHandler(containerSvc)

		// Per-account comment bodies (region-select flow) live in Redis between
		// enqueue and dispatch. Shared by the enqueue service and the scheduler;
		// nil without Redis (custom comment text is then unavailable and the
		// queue falls back to the template pool).
		var actionTexts port.ActionTextStore
		if redisClient != nil {
			actionTexts = adapter.NewActionTextStore(redisClient, "smm:actiontext")
		}

		// Account API (P1-15 / P1-16): add/list/pause/resume/remove. The
		// sealer is injected so the plaintext password never reaches the store.
		// Control carries the auth-login/auth-input flow (P1-11 / P1-12).
		accountSvc := service.NewAccountService(accountRepo, workerRepo, packer, service.AccountConfig{
			Sealer:  sealer,
			Clock:   adapter.SystemClock{},
			Stream:  hub,
			Control: publisher,
			// Per-account cookie store (migration 000020): a login is captured
			// on export and re-imported by whichever container picks the account
			// up next, so a rotating fleet does not pay for a login per swap.
			Sessions: repository.NewSessionRepo(pg.Queries()),
			Waker:    waker,
			Logger:   logger,
			PoolMode: cfg.WorkerPoolMode,
			Pool:     poolDispatch,
			// Live-view tickets. The signing secret IS the fleet's push secret:
			// one credential the hub and every worker already share, so a ticket
			// verifies on the worker without a second distribution.
			NoVNCSecret:    cfg.InternalAPISecret,
			NoVNCTicketTTL: time.Duration(cfg.NoVNCTicketTTLSeconds) * time.Second,
		})
		deps.Accounts = apihttp.NewAccountHandler(accountSvc)
		// The account service is the sink for worker session-export callbacks:
		// it holds the in-memory waiter that relays the dumped session to the
		// operator's export request.
		if deps.Internal != nil {
			deps.Internal.SetSessionExportSink(accountSvc)
		}
		deps.Stream = apihttp.NewStreamHandler(hub)

		// Proxy groups (P1-14): residential pools, region-matched. The same
		// sealer covers the pool key and the account password.
		proxyGroupSvc := service.NewProxyGroupService(proxyGroupRepo, accountRepo, workerRepo, service.ProxyGroupConfig{
			Sealer: sealer,
			Clock:  adapter.SystemClock{},
			Logger: logger,
		})
		deps.ProxyGroups = apihttp.NewProxyGroupHandler(proxyGroupSvc)

		// P2 — scrape + official-account analytics. The scrape path (Apify) and
		// the analytics path (3rd-party provider) are disjoint: worker accounts
		// scrape/act, official accounts are monitored read-only.
		scrapeRepo := repository.NewScrapeRepo(pg.Queries())
		analyticsRepo := repository.NewAnalyticsRepo(pg.Queries())

		// Raw payload store (MinIO). Present in every environment; the apify
		// adapter writes dataset items here and the ingestor reads them back.
		var rawStorage port.RawStorage
		if cfg.MinioEndpoint != "" {
			storage, err := storageadapter.New(ctx, storageadapter.Config{
				Endpoint:   cfg.MinioEndpoint,
				AccessKey:  cfg.MinioUser,
				SecretKey:  cfg.MinioPassword,
				Bucket:     cfg.MinioBucket,
				UseSSL:     cfg.MinioUseSSL,
				MakeBucket: true,
			})
			if err != nil {
				logger.Error("object storage init failed", "err", err)
				os.Exit(1)
			}
			rawStorage = storage
			checkers["minio"] = storageadapter.NewHealth(storage)
		}

		// Screenshot evidence lives in its own bucket. `minio-init` creates it,
		// and its readers (and the console) look there — not in the raw-scrape
		// bucket, which is why the two are separate stores rather than one.
		var screenshotStore port.RawStorage
		if cfg.MinioEndpoint != "" {
			shots, err := storageadapter.New(ctx, storageadapter.Config{
				Endpoint:   cfg.MinioEndpoint,
				AccessKey:  cfg.MinioUser,
				SecretKey:  cfg.MinioPassword,
				Bucket:     cfg.MinioScreenshotBucket,
				UseSSL:     cfg.MinioUseSSL,
				MakeBucket: true,
			})
			if err != nil {
				logger.Error("screenshot storage init failed", "err", err)
				os.Exit(1)
			}
			screenshotStore = shots
		}

		// Analytics provider. ANALYTICS_PROVIDER picks the adapter: "composio"
		// is the real one (Instagram only); anything else falls back to the
		// deterministic stub so a local stack still renders a dashboard with no
		// credentials. A configured-but-broken real provider is fatal at boot
		// rather than silently serving zeros.
		var analyticsProvider port.AnalyticsProvider
		switch {
		case cfg.AnalyticsProvider == "composio":
			provider, err := analyticsprovider.NewComposio(cfg.ComposioBaseURL, cfg.ComposioAPIKey)
			if err != nil {
				logger.Error("analytics provider init failed", "err", err)
				os.Exit(1)
			}
			analyticsProvider = provider
		case cfg.AnalyticsProviderKey != "":
			stub, err := analyticsprovider.New(cfg.AnalyticsProviderBaseURL, cfg.AnalyticsProviderKey)
			if err != nil {
				logger.Error("analytics provider init failed", "err", err)
				os.Exit(1)
			}
			analyticsProvider = stub
		}

		// Ingestor cron (P2-12): pulls official-account metrics on an interval.
		// Off by default locally; the API's refresh endpoint can trigger a run
		// regardless of the cron.
		analyticsIngestor := service.NewAnalyticsIngestor(analyticsRepo, analyticsProvider, service.AnalyticsIngestorConfig{
			Scope:  "all",
			Clock:  time.Now,
			Logger: logger,
		})
		if cfg.AnalyticsIngestIntervalSeconds > 0 {
			go analyticsIngestor.Run(ctx, time.Duration(cfg.AnalyticsIngestIntervalSeconds)*time.Second)
		}

		// P3-13 — action queue + comment templates. The enqueue path turns pasted
		// permalinks into PENDING jobs; the composer that renders comment text for
		// the scheduler is the same instance this CRUD handler serves, so a
		// template edit is visible to dispatch without a restart.
		templateSvc := service.NewTemplateService(repository.NewTemplateRepo(pg.Queries()), nil, nil, logger)
		var actionBatches port.ActionBatchStore
		if redisClient != nil {
			actionBatches = adapter.NewActionBatchStore(redisClient, "smm:actionbatch")
		}
		actionSvc := service.NewActionService(actionRepo, accountRepo, scrapeRepo, nil, logger, actionTexts, actionBatches, hub)
		deps.Actions = apihttp.NewActionHandler(actionSvc)
		deps.Templates = apihttp.NewTemplateHandler(templateSvc)

		// Scrape scheduler (P2-02): claims due jobs FIFO, runs the Apify actor,
		// records the outcome with jitter + rate-limit backoff. The same runner
		// backs the dashboard's on-demand scrape, so it is built whenever the
		// token exists — not only when the background loop is enabled.
		if cfg.ApifyToken != "" && rawStorage != nil {
			runner, err := apifyadapter.New(apifyadapter.Config{
				BaseURL:  cfg.ApifyBaseURL,
				Token:    cfg.ApifyToken,
				Storage:  rawStorage,
				ActorFor: actorForPlatform(cfg),
				Log:      logger.Info,
			})
			if err != nil {
				logger.Error("apify runner init failed", "err", err)
				os.Exit(1)
			}
			// On-demand scrape (dashboard: paste a URL, get post + comments) and
			// the AI comment generator that drafts from what it read. Both
			// degrade to 503 routes when their config is absent.
			// One LLM client serves both the comment generator and the sentiment
			// labeller: same gateway, same model, same failure mode. Sharing the
			// instance keeps the config in one place — a swap of LLM_MODEL moves
			// both, and a missing key disables both.
			llm := llmadapter.New(cfg.LLMBaseURL, cfg.LLMAPIKey, cfg.LLMModel)
			gen := service.NewCommentGenerator(
				llm,
				nil, // no platform-wide denylist yet; template-level screening stays the enforcement point
				logger,
			)
			// Sentiment is derived data: when the LLM is unconfigured the scrape
			// paths still work and comments simply stay unlabelled.
			sentiment := service.NewSentimentAnalyzer(llm, logger)
			kwSvc := service.NewKeywordScrapeService(scrapeRepo, runner, searchActorForPlatform(cfg), rawStorage, logger)
			kwSvc.SetBatchStore(repository.NewKeywordBatchRepo(pg.Queries()))
			// A batch runs in a detached goroutine, so a redeploy that lands while
			// one is mid-poll kills it and leaves the row RUNNING with a paid Apify
			// run nobody collects. Sweep at boot: each interrupted batch reconnects
			// to its recorded run (or restarts only when nothing was spent) and is
			// driven to a terminal state. Background so boot never waits on Apify.
			go kwSvc.ResumeOrphaned(ctx)
			scrapeSvc := service.NewScrapeService(scrapeRepo, runner, actorForPlatform(cfg), rawStorage, logger)
			scrapeSvc.SetSentimentAnalyzer(sentiment)
			// The two endpoints that spend money share one per-caller ceiling.
			// SCRAPE_RATE_LIMIT=0 leaves them unlimited, which is the self-hosted
			// default; a deployment that wants the guard sets it once.
			if cfg.ScrapeRateLimit > 0 {
				w := time.Duration(cfg.ScrapeRateLimitWindowSeconds) * time.Second
				scrapeSvc.SetSpendLimit(cfg.ScrapeRateLimit, w)
				kwSvc.SetSpendLimit(cfg.ScrapeRateLimit, w)
				logger.Info("scrape spend ceiling enabled", "limit", cfg.ScrapeRateLimit, "window", w)
			}
			deps.Scrapes = apihttp.NewScrapeHandler(
				scrapeSvc,
				kwSvc,
				gen,
			)
			if cfg.ScrapeIntervalSeconds > 0 {
				scheduler := service.NewScrapeScheduler(scrapeRepo, runner, service.ScrapeSchedulerConfig{
					JitterMin:   time.Duration(cfg.ScrapeJitterMinSeconds) * time.Second,
					JitterMax:   time.Duration(cfg.ScrapeJitterMaxSeconds) * time.Second,
					MaxAttempts: cfg.ScrapeMaxAttempts,
					TickBudget:  cfg.ActionBatchParallelism * 10,
					Clock:       time.Now,
					Logger:      logger,
				})
				go scheduler.Run(ctx, time.Duration(cfg.ScrapeIntervalSeconds)*time.Second)
			}
		}

		// Action scheduler (P3-07): claims due action jobs, enforces the
		// cooldown (P3-09) + per-platform rate budget (P3-10), and publishes
		// survivors onto the owning worker's Redis queue. Opt-in via
		// ACTION_INTERVAL_SECONDS, mirroring the scrape scheduler: off by
		// default locally so `make up` never depends on Redis being wired.
		// redisClient is non-nil whenever publisher is (both gate on RedisURL).
		// Pool mode wires the callback path regardless of whether the scheduler
		// runs in this process: the leases it must release are created by the
		// live view and the refresher too, and stopOTPWorker must never pause a
		// shared worker even when scheduling happens elsewhere. Gating this on
		// ACTION_INTERVAL_SECONDS>0 made a local default config behave like the
		// legacy container fleet.
		jobSvc.WithPool(service.PoolJobDeps{
			Mode:     cfg.WorkerPoolMode,
			Sessions: repository.NewSessionRepo(pg.Queries()),
			Sealer:   sealer,
			Blobs:    screenshotStore,
			// Set below by the scheduler, when one starts in this process.
			OnJobDone: nil,
			Pool:      poolDispatch,
		})

		if cfg.ActionIntervalSeconds > 0 && redisClient != nil {
			// The composer is the template engine (P3-02/P3-03): it picks an unused
			// variant for the target, renders it, and denylist-screens the result,
			// so the only text a worker ever receives is already safe to post.
			// Same instance the template handler serves above.
			actionSched := service.NewActionScheduler(
				actionRepo,
				accountRepo,
				scrapeRepo,
				templateSvc,
				adapter.NewCooldownGate(redisClient, "smm:cooldown"),
				adapter.NewRateLimiter(redisClient, "smm:ratelimit"),
				publisher,
				actionTexts,
				// The same pool read the composer uses: composeText needs it to
				// screen an operator-supplied body against the denylists the
				// pool declares, so the operator branch is held to the same
				// rules the pick is.
				repository.NewTemplateRepo(pg.Queries()),
				service.ActionSchedulerConfig{
					TickBudget:  cfg.ActionBatchParallelism,
					MaxInFlight: cfg.ActionBatchParallelism,
					Cooldown:    time.Duration(cfg.ActionCooldownSeconds) * time.Second,
					AccountPace: time.Duration(cfg.ActionAccountPaceSeconds) * time.Second,
					RateWindow:  time.Hour,
					RateLimits:  cfg.ActionRateLimits,
					Clock:       time.Now,
					Waker:       waker,
					Pool:        poolDispatch,
					Logger:      logger,
				},
			)
			// The scheduler owns the pool leases it hands out; the callback path
			// releases them when a verdict is terminal.
			jobSvc.SetJobDoneHook(actionSched.ReleaseJob)
			actionSvc.SetQueueChangedHook(actionSched.Nudge)
			go actionSched.Run(ctx, time.Duration(cfg.ActionIntervalSeconds)*time.Second)
		}

		// Session refresher (P2-06): finds accounts whose platform cookie dies
		// inside SESSION_REFRESH_LEAD_HOURS and dispatches a headful re-login
		// over the control channel — the same instruction the dashboard's login
		// button sends — letting /internal/account-callback record the verdict.
		// Opt-in via SESSION_REFRESH_INTERVAL_SECONDS, gated on Redis for the
		// same reason as the action scheduler above (PublishControl needs it).
		if cfg.SessionRefreshIntervalSeconds > 0 && redisClient != nil {
			refresher := service.NewSessionRefresher(accountRepo, publisher, service.SessionRefreshConfig{
				Lead:   time.Duration(cfg.SessionRefreshLeadHours) * time.Hour,
				Clock:  time.Now,
				Logger: logger,
				Sealer: sealer,
				// A refresh must wake its container: the fleet's steady state
				// is PAUSED, and a control message published to a stopped
				// worker's channel has nobody to deliver it to.
				Waker: waker,
				// Pool mode pushes the re-login to a leased worker instead of
				// publishing on a container channel.
				Pool:    poolDispatch,
				Spacing: time.Duration(cfg.SessionRefreshSpacingSeconds) * time.Second,
				// Bound how many logins this fleet runs at once. TickBudget
				// alone bounds a TICK, not concurrency: with a login taking
				// minutes and ticks repeating every few seconds, the ceiling
				// became "however many the scheduler could start before the
				// first resolved" — which is how 30 workers came to hit
				// Instagram simultaneously from one IP.
				MaxConcurrentLogins: cfg.MaxConcurrentLogins,
				InFlightLogins:      accountRepo.CountInFlightLogins,
			})
			go refresher.Run(ctx, time.Duration(cfg.SessionRefreshIntervalSeconds)*time.Second)
		}

		// Official-accounts API + analytics read models (P2-13 / P2-14).
		analyticsSvc := service.NewAnalyticsService(analyticsRepo, service.AnalyticsConfig{
			Ingestor: analyticsIngestor,
			Clock:    time.Now,
			Logger:   logger,
		})
		deps.Analytics = apihttp.NewAnalyticsHandler(analyticsSvc)

		// Report builder + export (P4-04 / P4-05): read-only pivots over the
		// action queue and the analytics hypertable. The export route carries
		// its own `export` permission gate in the handler.
		reportRepo := repository.NewReportRepo(pg.Queries())
		reportSvc := service.NewReportService(reportRepo, analyticsRepo, logger)
		deps.Reports = apihttp.NewReportHandler(reportSvc)

		// Weekly report digest (P4-06): renders the same report the dashboard
		// shows, attaches the CSV, mails a recipient list. Off by default;
		// enabled with REPORT_EMAIL_INTERVAL_SECONDS (ticket: weekly = 604800).
		if cfg.ReportEmailIntervalSeconds > 0 {
			mailer := smtpadapter.NewMailer(smtpadapter.Config{
				Addr:     cfg.SmtpAddr,
				Host:     cfg.SmtpHost,
				From:     cfg.SmtpFrom,
				Username: cfg.SmtpUsername,
				Password: cfg.SmtpPassword,
			})
			digest := service.NewReportEmailService(reportSvc, mailer, service.ReportEmailConfig{
				Recipients: cfg.ReportEmailRecipients,
				SenderName: "JG Social",
				WindowDays: cfg.ReportEmailWindowDays,
				Kind:       service.ExportActions,
				Clock:      time.Now,
				Logger:     logger,
			})
			go digest.Run(ctx, time.Duration(cfg.ReportEmailIntervalSeconds)*time.Second)
		}

		// Alert engine (P2-07): views-drop and mention-spike rules over scraped
		// metrics. Off by default; enabled with ALERT_INTERVAL_SECONDS.
		if cfg.AlertIntervalSeconds > 0 {
			alerts := service.NewAlertEngine(scrapeRepo, analyticsRepo, service.AlertEngineConfig{
				Clock:  time.Now,
				Logger: logger,
			})
			go alerts.Run(ctx, time.Duration(cfg.AlertIntervalSeconds)*time.Second)
		}

		// Metric aggregator (P2-05): re-samples the top-N posts' latest metrics
		// so the monitoring hypertable stays continuous between scrapes. Off by
		// default; enabled with AGGREGATE_INTERVAL_SECONDS (ticket: 30 min).
		if cfg.AggregateIntervalSeconds > 0 {
			agg := service.NewMetricAggregator(scrapeRepo, service.MetricAggregatorConfig{
				Clock:  time.Now,
				Logger: logger,
			})
			go agg.Run(ctx, time.Duration(cfg.AggregateIntervalSeconds)*time.Second)
		}

		// The desired-state loop is opt-in via RECONCILE_INTERVAL_SECONDS. It is
		// off by default so `make up` locally never depends on it (P1-04).
		if cfg.ReconcileIntervalSeconds > 0 {
			// ELASTIC_POOL_MAX_ACTIVE is also the reconciler's hard ceiling: the
			// pool only steers rows, so it cannot stop a create that no RUNNING
			// row explains. Without the cap that path materialised the whole
			// paused fleet and OOM-killed the host.
			reconciler := service.NewReconciler(workerRepo, driver, logger).
				WithMaxActive(cfg.ElasticPoolMaxActive).
				WithPoolMode(cfg.IsStatelessPool())
			go reconciler.Run(ctx, time.Duration(cfg.ReconcileIntervalSeconds)*time.Second)

			// Orphan sweeper: deletes platform resources whose Worker row is
			// gone, after a 60s grace so a mid-create pod is never reaped
			// (P1-06). Shares the reconcile interval.
			sweeper := service.NewOrphanSweeper(workerRepo, driver, service.SweeperConfig{
				Clock:  adapter.SystemClock{},
				Logger: logger,
			})
			go sweeper.Run(ctx, time.Duration(cfg.ReconcileIntervalSeconds)*time.Second)

			// Elastic pool: caps how many AUTO workers run at once and pauses
			// the idle ones, so a small host is not sized for the whole fleet's
			// worst case. It writes desired_state; the reconciler above does the
			// actual start/stop. The hub carries every flip to the dashboard
			// the tick it happens. Off unless ELASTIC_POOL_MAX_ACTIVE > 0.
			pool := service.NewElasticPoolWithStream(workerRepo, driver, adapter.SystemClock{}, hub,
				cfg.ElasticPoolMaxActive,
				time.Duration(cfg.ElasticPoolIdleSeconds)*time.Second,
				logger,
			).WithLoginWorker(cfg.LoginWorkerName)
			// In stateless mode the pool's workers sleep on boxd idle timers
			// themselves; pausing them here would fight the dispatcher.
			if pool.Enabled() && !cfg.IsStatelessPool() {
				go pool.Run(ctx, time.Duration(cfg.ReconcileIntervalSeconds)*time.Second)
			}
		}
	}

	e := apihttp.NewRouter(deps)

	logger.Info("api listening", "addr", cfg.HTTPAddress, "provisionerMode", cfg.ProvisionerMode)

	// Run the server; on ctx cancellation, drain gracefully.
	if err := run(ctx, e, cfg.HTTPAddress, time.Duration(cfg.ShutdownTimeoutSeconds)*time.Second, logger); err != nil {
		logger.Error("server stopped with error", "err", err)
		os.Exit(1)
	}
	logger.Info("shutdown complete")
}

// run starts the Echo server and blocks until ctx is cancelled or the server
// errors, then performs a graceful shutdown bounded by timeout.
func run(ctx context.Context, e *echo.Echo, addr string, timeout time.Duration, logger *slog.Logger) error {
	errCh := make(chan error, 1)
	go func() {
		if err := e.Start(addr); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
	}()

	select {
	case err := <-errCh:
		return err
	case <-ctx.Done():
		logger.Info("shutdown signal received, draining")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		if err := e.Shutdown(shutdownCtx); err != nil {
			return err
		}
		return nil
	}
}

// provisionDriver picks the container-platform driver for the configured tier:
// k8s inside a cluster, docker on a workstation, static for bookkeeping-only.
// All three implement port.K8sClient, so the reconciler and services are
// tier-agnostic.
func provisionDriver(ctx context.Context, cfg config.Config, workers port.WorkerStore, logs port.ProvisionLogStore, logger *slog.Logger, proxyFor func(context.Context, string) (*dockerprovisioner.WorkerProxy, error)) (port.K8sClient, error) {
	switch cfg.ProvisionerMode {
	case "k8s":
		logger.Info("provisioner: k8s driver", "namespace", cfg.K8sNamespace)
		return k8s.New(ctx, k8s.Config{
			Namespace:        cfg.K8sNamespace,
			Image:            cfg.WorkerImage,
			CreatesPerMinute: 10,
			Logger:           logger,
		})
	case "docker":
		// The local tier's real driver: the API itself launches worker
		// containers through the mounted socket. Local-only and opt-in
		// (REMEDIATION_PLAN §1.5): k8s stays the production path.
		logger.Info("provisioner: docker driver", "socket", cfg.DockerSocket, "network", cfg.DockerNetwork)
		return dockerprovisioner.New(dockerprovisioner.Config{
			SocketPath:     cfg.DockerSocket,
			Network:        cfg.DockerNetwork,
			Image:          cfg.WorkerImage,
			PublicHost:     cfg.DockerPublicHost,
			PortMin:        cfg.NovncPortMin,
			PortMax:        cfg.NovncPortMax,
			Platforms:      cfg.WorkerPlatforms,
			DryRun:         cfg.ActionDryRun,
			InternalSecret: cfg.InternalAPISecret,
			ProxyFor:       proxyFor,
			Logger:         logger,
		})
	default:
		logger.Info("provisioner: static driver (no cluster); scale locally with docker compose")
		return adapter.NewStaticProvisioner(workers, logs, adapter.SystemClock{}, logger), nil
	}
}

// actorForPlatform maps a platform to its configured Apify POST actor id. The
// ids are derived from the actor prefix in config so an actor change ships
// without a rebuild.
//
// This is the ON-DEMAND scrape surface, not the action surface: which platform
// a worker can like/comment on is a separate fleet fact (MVP_PLATFORMS) and is
// deliberately NOT the gate here. A YouTube or X post can be scraped and read
// even though no worker can act on it yet — refusing to store its data because
// the action half is missing would make the dashboard unable to show the very
// posts an operator is evaluating.
//
// Actor picks (verified against the live store AND run, 2026-10):
//   - Instagram: <prefix>/instagram-post-scraper. Takes a post permalink in its
//     `username` field and returns that exact post with comments.
//   - Threads: themineworks/threads-scraper, addressed by its FULL id. The
//     prefix-derived "<prefix>/meta-threads-scraper" this replaced 404'd on
//     every scrape — that actor is a user-posts-only build with no per-post
//     mode.
//   - TikTok: logical_scrapers/tiktok-realtime-post-details-scraper. A
//     permalink can only come from an actor that takes one; the keyword search
//     actor cannot, and the popular thenetaji/tiktok-post-scraper was rejected
//     because its `urls` field declares minItems:4 — a single-post scrape is
//     rejected by the schema before it runs.
//   - YouTube: streamers/youtube-scraper, a dedicated single-video actor. It
//     accepts watch and /shorts/ URLs through `startUrls` objects and returns
//     the one row reliably; the keyword actor's single-URL mode returned ten
//     noResults rows on this network.
//   - X: the SAME actor as its keyword search, which accepts a single tweet URL
//     through `startUrls` (verified by running it with one URL).
func actorForPlatform(cfg config.Config) func(domain.Platform) string {
	return func(p domain.Platform) string {
		switch p {
		case domain.PlatformInstagram:
			return cfg.ApifyActorPrefix + "/instagram-post-scraper"
		case domain.PlatformThreads:
			return cfg.ApifyPostActorThreads
		case domain.PlatformTikTok:
			return cfg.ApifyPostActorTikTok
		case domain.PlatformYouTube:
			if cfg.ApifyPostActorYouTube != "" {
				return cfg.ApifyPostActorYouTube
			}
			return cfg.ApifySearchActorYouTube
		case domain.PlatformX:
			return cfg.ApifySearchActorX
		}
		return ""
	}
}

// searchActorForPlatform maps a platform to its SEARCH actor. Empty → keyword
// scrape is off for that platform (the handler 400s).
//
// These are full actor ids, not prefix-derived: the two search actors live
// under different Apify namespaces (apify/… for Instagram, a third-party
// publisher for Threads), so one prefix cannot express both.
//
// Actor picks (verified against the live input schemas, 2026-09):
//   - Instagram: sasky/instagram-keyword-posts-urls-scraper, which takes
//     `keywords[]` + a STRING `limit` and returns post URLs only; each URL is
//     enriched by the post actor. It replaced crawlerbros/…, whose publisher
//     was removed from the store (every batch 403'd), and before that
//     apify/instagram-search-scraper, which resolved a keyword to a *place or
//     hashtag page* and returned that entity's own top posts (2018-era posts
//     for a live keyword). The runner sends
//     `keywords`/`maxPosts`, not the `searchType` spellings; runner_test.go
//     pins that the old ones are absent.
//   - Threads: futurizerush/meta-threads-scraper in `mode:search`, which takes
//     keywords[] plus start_date/end_date.
//   - TikTok: xmolodtsov/tiktok-search-scraper, `keywords[]` plus `maxItems`
//     as a real result cap. It has no date input at all, so the ingestor's
//     window is the only backstop, not merely the second one — nothing in the
//     payload can be set to ask the actor for a narrower pool.
//   - YouTube: streamers/youtube-scraper in search mode. `searchQueries[]`,
//     `maxResults`, and a coarse server-side `dateFilter`
//     (hour/today/week/month/year); the ingestor narrows to the exact window.
//     The on-demand app uses the same actor via APIFY_POST_ACTOR_YOUTUBE; the
//     two resolver cases stay separate so a future swap cannot leak one into
//     the other.
//   - LinkedIn: harvestapi/linkedin-post-search. `searchQueries[]` plus
//     `postedLimitDate` (absolute) and `postedLimit` (relative) — a real
//     server-side date filter. `maxPosts` is the real per-query cap; measured,
//     and omitting it returns the actor's own default of 100 posts per query
//     billed in full. Rejects the top-priced "rapid-linkedin-scraper", which
//     is a JOB board scraper (jobs_titles/cities/employment_level) and has no
//     post search at all.
//   - X: apidojo/twitter-scraper-lite, `searchTerms[]` plus `sort:Latest`,
//     returning the native Twitter v2 tweet object. No date filter and no
//     result cap, so the ingestor's window is the only backstop here. Also
//     billed per query (~$0.016), on top of $0.0004 a result.
//   - Facebook: danek/facebook-search-ppr, `query` + `search_type:posts` +
//     `max_posts`. NOT apify/facebook-posts-scraper, which is far more proven
//     (115k users) but takes page URLs, not keywords, so it cannot serve a
//     keyword batch at all.
//
// ensureLoginWorker adds the dedicated login machine only when the operator did
// not already list it. Appending unconditionally overwrote an explicit boxd
// endpoint with DefaultLoginEndpoint's http://<name>:8090, which does not
// resolve outside a compose network: the login machine was seeded unreachable
// and every live view/login dispatch failed after deploy.
func ensureLoginWorker(defs []service.PoolWorkerDef, name string) []service.PoolWorkerDef {
	if name == "" {
		return defs
	}
	for _, d := range defs {
		if d.Name == name {
			return defs
		}
	}
	return append(defs, service.DefaultLoginEndpoint(name))
}

func searchActorForPlatform(cfg config.Config) func(domain.Platform) string {
	return func(p domain.Platform) string {
		switch p {
		case domain.PlatformInstagram:
			return cfg.ApifySearchActorInstagram
		case domain.PlatformThreads:
			return cfg.ApifySearchActorThreads
		case domain.PlatformTikTok:
			return cfg.ApifySearchActorTikTok
		case domain.PlatformYouTube:
			return cfg.ApifySearchActorYouTube
		case domain.PlatformLinkedIn:
			return cfg.ApifySearchActorLinkedIn
		case domain.PlatformX:
			return cfg.ApifySearchActorX
		case domain.PlatformFacebook:
			return cfg.ApifySearchActorFacebook
		}
		return ""
	}
}

// healthcheck probes the local server; used by the container HEALTHCHECK.
func healthcheck() int {
	client := &http.Client{Timeout: 2 * time.Second}
	resp, err := client.Get("http://127.0.0.1:8080/healthz")
	if err != nil {
		return 1
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 1
	}
	return 0
}

// seed creates the bootstrap owner user from env (SEED_ADMIN_EMAIL /
// SEED_ADMIN_PASSWORD). It is idempotent: an existing email is left untouched.
// This is a local/ops convenience; production uses the invite flow.
func seed() int {
	cfg, err := config.Load()
	if err != nil {
		slog.Error("config load failed", "err", err)
		return 1
	}
	slog.SetDefault(obs.NewLogger(cfg.LogLevel))

	email := os.Getenv("SEED_ADMIN_EMAIL")
	password := os.Getenv("SEED_ADMIN_PASSWORD")
	if email == "" || password == "" {
		slog.Error("seed requires SEED_ADMIN_EMAIL and SEED_ADMIN_PASSWORD")
		return 1
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	if cfg.DatabaseURL == "" {
		slog.Error("seed requires DATABASE_URL")
		return 1
	}
	pg, err := adapter.NewPostgres(ctx, cfg.DatabaseURL)
	if err != nil {
		slog.Error("database connect failed", "err", err)
		return 1
	}
	defer pg.Close()

	repo := repository.NewAuthRepo(pg.Queries())
	if _, err := repo.GetByEmail(ctx, email); err == nil {
		slog.Info("seed: user already exists", "email", email)
		return 0
	}

	hash, err := service.HashPassword(password)
	if err != nil {
		slog.Error("hash password failed", "err", err)
		return 1
	}
	user, err := repo.Create(ctx, email, "Owner", hash, domain.RoleOwner)
	if err != nil {
		slog.Error("create user failed", "err", err)
		return 1
	}
	slog.Info("seed: owner created", "userId", user.ID, "email", user.Email)
	return 0
}
