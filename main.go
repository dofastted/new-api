package main

import (
	"bytes"
	"context"
	"embed"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/controller"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/oauth"
	perfmetrics "github.com/QuantumNous/new-api/pkg/perf_metrics"
	"github.com/QuantumNous/new-api/relay"
	"github.com/QuantumNous/new-api/router"
	"github.com/QuantumNous/new-api/service"
	_ "github.com/QuantumNous/new-api/setting/performance_setting"
	"github.com/QuantumNous/new-api/setting/ratio_setting"

	"github.com/bytedance/gopkg/util/gopool"
	"github.com/gin-contrib/sessions"
	"github.com/gin-contrib/sessions/cookie"
	"github.com/gin-gonic/gin"
	"github.com/joho/godotenv"

	_ "net/http/pprof"
)

//go:embed web/default/dist
var buildFS embed.FS

//go:embed web/default/dist/index.html
var indexPage []byte

//go:embed web/classic/dist
var classicBuildFS embed.FS

//go:embed web/classic/dist/index.html
var classicIndexPage []byte

type requestTracker struct {
	mu                     sync.Mutex
	cond                   *sync.Cond
	active                 int
	draining               bool
	ready                  bool
	statusFile             string
	statusPublisherOnce    sync.Once
	statusPublisherStop    chan struct{}
	statusPublisherStopped chan struct{}
}

func newRequestTracker() *requestTracker {
	tracker := &requestTracker{
		statusPublisherStop:    make(chan struct{}),
		statusPublisherStopped: make(chan struct{}),
	}
	tracker.cond = sync.NewCond(&tracker.mu)
	return tracker
}

func (tracker *requestTracker) enter() bool {
	tracker.mu.Lock()
	defer tracker.mu.Unlock()
	if tracker.draining {
		return false
	}
	tracker.active++
	return true
}

func (tracker *requestTracker) leave() {
	tracker.mu.Lock()
	tracker.active--
	if tracker.active == 0 {
		tracker.cond.Broadcast()
	}
	tracker.mu.Unlock()
}

func (tracker *requestTracker) beginDrain() {
	tracker.mu.Lock()
	tracker.draining = true
	tracker.mu.Unlock()
	tracker.refreshStatus()
}

func (tracker *requestTracker) setStatusFile(path string) {
	path = strings.TrimSpace(path)
	tracker.mu.Lock()
	tracker.statusFile = path
	tracker.ready = false
	tracker.mu.Unlock()
	tracker.refreshStatus()
	if path == "" {
		return
	}
	tracker.statusPublisherOnce.Do(func() {
		go tracker.runStatusPublisher()
	})
}

func (tracker *requestTracker) markReady() {
	tracker.mu.Lock()
	tracker.ready = true
	tracker.mu.Unlock()
	tracker.refreshStatus()
}

func (tracker *requestTracker) statusSnapshot() (string, []byte) {
	tracker.mu.Lock()
	defer tracker.mu.Unlock()
	if tracker.statusFile == "" {
		return "", nil
	}
	content := fmt.Sprintf("ready=%t\nactive=%d\ndraining=%t\nupdated_unix_seconds=%d\nupdated_unix_nano=%d\n",
		tracker.ready, tracker.active, tracker.draining, time.Now().Unix(), time.Now().UnixNano())
	return tracker.statusFile, []byte(content)
}

func (tracker *requestTracker) refreshStatus() {
	path, content := tracker.statusSnapshot()
	if path == "" {
		return
	}
	if err := publishDrainStatus(path, content); err != nil {
		common.SysError("failed to publish drain status: " + err.Error())
	}
}

func (tracker *requestTracker) runStatusPublisher() {
	defer close(tracker.statusPublisherStopped)
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			tracker.refreshStatus()
		case <-tracker.statusPublisherStop:
			return
		}
	}
}

func (tracker *requestTracker) stopStatusPublisher() {
	tracker.mu.Lock()
	started := tracker.statusFile != ""
	tracker.mu.Unlock()
	if !started {
		return
	}
	select {
	case <-tracker.statusPublisherStopped:
		return
	default:
	}
	close(tracker.statusPublisherStop)
	<-tracker.statusPublisherStopped
}

func publishDrainStatus(path string, content []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		_ = os.Remove(path)
		return fmt.Errorf("create status directory: %w", err)
	}
	temporary, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".tmp-*")
	if err != nil {
		_ = os.Remove(path)
		return fmt.Errorf("create temporary status file: %w", err)
	}
	temporaryPath := temporary.Name()
	defer os.Remove(temporaryPath)
	if err := temporary.Chmod(0o644); err != nil {
		_ = temporary.Close()
		_ = os.Remove(path)
		return fmt.Errorf("set temporary status file permissions: %w", err)
	}
	if _, err := temporary.Write(content); err != nil {
		_ = temporary.Close()
		_ = os.Remove(path)
		return fmt.Errorf("write temporary status file: %w", err)
	}
	if err := temporary.Close(); err != nil {
		_ = os.Remove(path)
		return fmt.Errorf("close temporary status file: %w", err)
	}
	if err := os.Rename(temporaryPath, path); err != nil {
		_ = os.Remove(path)
		return fmt.Errorf("rename temporary status file: %w", err)
	}
	return nil
}

func (tracker *requestTracker) wait() {
	tracker.mu.Lock()
	for tracker.active > 0 {
		tracker.cond.Wait()
	}
	tracker.mu.Unlock()
}

func (tracker *requestTracker) waitContext(ctx context.Context) error {
	for {
		tracker.mu.Lock()
		active := tracker.active
		tracker.mu.Unlock()
		if active == 0 {
			return nil
		}

		timer := time.NewTimer(10 * time.Millisecond)
		select {
		case <-ctx.Done():
			if !timer.Stop() {
				<-timer.C
			}
			return fmt.Errorf("shutdown deadline reached with %d active HTTP requests", active)
		case <-timer.C:
		}
	}
}

func (tracker *requestTracker) beginDrainAndWait() {
	tracker.beginDrain()
	tracker.wait()
}

var activeHTTPRequests = newRequestTracker()

const (
	defaultShutdownCancelAfter  = 4 * time.Second
	defaultShutdownTimeout      = 9 * time.Second
	defaultShutdownFlushReserve = 2 * time.Second
)

func main() {
	if os.Getenv("NEW_API_SCHEMA_CHECK") == "true" {
		if err := runSchemaCheck(); err != nil {
			log.Printf("schema compatibility check failed: %v", err)
			os.Exit(1)
		}
		log.Println("schema compatibility check passed")
		return
	}

	startTime := time.Now()

	err := InitResources()
	if err != nil {
		common.FatalLog("failed to initialize resources: " + err.Error())
		return
	}

	common.SysLog("New API " + common.Version + " started")
	if os.Getenv("GIN_MODE") != "debug" {
		gin.SetMode(gin.ReleaseMode)
	}
	if common.DebugEnabled {
		common.SysLog("running in debug mode")
	}

	if common.RedisEnabled {
		// for compatibility with old versions
		common.MemoryCacheEnabled = true
	}
	if common.MemoryCacheEnabled {
		common.SysLog("memory cache enabled")
		common.SysLog(fmt.Sprintf("sync frequency: %d seconds", common.SyncFrequency))

		// Add panic recovery and retry for InitChannelCache
		func() {
			defer func() {
				if r := recover(); r != nil {
					common.SysLog(fmt.Sprintf("InitChannelCache panic: %v, retrying once", r))
					// Retry once
					_, _, fixErr := model.FixAbility()
					if fixErr != nil {
						common.FatalLog(fmt.Sprintf("InitChannelCache failed: %s", fixErr.Error()))
					}
				}
			}()
			model.InitChannelCache()
		}()

		go model.SyncChannelCache(common.SyncFrequency)
	}

	// 热更新配置
	go model.SyncOptions(common.SyncFrequency)

	// 数据看板
	go model.UpdateQuotaData()

	if (common.IsMasterNode || common.NodeLeadershipEnabled()) && os.Getenv("CHANNEL_UPDATE_FREQUENCY") != "" {
		frequency, err := strconv.Atoi(os.Getenv("CHANNEL_UPDATE_FREQUENCY"))
		if err != nil {
			common.FatalLog("failed to parse CHANNEL_UPDATE_FREQUENCY: " + err.Error())
		}
		go controller.AutomaticallyUpdateChannels(frequency)
	}

	// Codex credential auto-refresh check every 10 minutes, refresh when expires within 1 day
	service.StartCodexCredentialAutoRefreshTask()

	// Subscription quota reset task (daily/weekly/monthly/custom)
	service.StartSubscriptionQuotaResetTask()

	// Report this process as a system instance so the System Info page can show
	// all currently alive nodes in multi-instance deployments.
	service.StartSystemInstanceReporter()

	// Wire task polling adaptor factory (breaks service -> relay import cycle).
	// Must run before the system task runner starts: the async_task_poll handler
	// calls service.RunTaskPollingOnce, which needs this factory set.
	service.GetTaskAdaptorFunc = func(platform constant.TaskPlatform) service.TaskPollingAdaptor {
		a := relay.GetTaskAdaptor(platform)
		if a == nil {
			return nil
		}
		return a
	}

	// Register the periodic channel test, upstream model update, and async task
	// polling (Midjourney / Suno / video) jobs as scheduled system tasks
	// (DB-lease dedup across masters + run history), then start the runner that
	// schedules and executes them. Master-only execution and the UpdateTask
	// switch are enforced inside the runner and each handler's Enabled().
	controller.RegisterScheduledSystemTasks()
	service.StartSystemTaskRunner()
	if common.IsLeaderNode() {
		if err := service.DrainLegacyOfficialPricingSyncTasks(); err != nil {
			common.SysError("failed to drain legacy official pricing sync tasks: " + err.Error())
		}
		if common.GetEnvOrDefaultBool("OFFICIAL_PRICING_SYNC_TASK_ENABLED", true) {
			if _, err := service.EnqueueCatalogSync(service.CatalogSyncRequest{
				Mode:        service.CatalogSyncModeFull,
				Trigger:     "startup",
				RequestedBy: "system",
			}); err != nil {
				common.SysError("failed to enqueue startup catalog sync: " + err.Error())
			}
		}
	}

	if os.Getenv("BATCH_UPDATE_ENABLED") == "true" {
		common.BatchUpdateEnabled = true
		common.SysLog("batch update enabled with interval " + strconv.Itoa(common.BatchUpdateInterval) + "s")
		model.InitBatchUpdater()
	}

	if os.Getenv("ENABLE_PPROF") == "true" {
		gopool.Go(func() {
			log.Println(http.ListenAndServe("0.0.0.0:8005", nil))
		})
		go common.Monitor()
		common.SysLog("pprof enabled")
	}

	err = common.StartPyroScope()
	if err != nil {
		common.SysError(fmt.Sprintf("start pyroscope error : %v", err))
	}

	// Initialize HTTP server
	server := newAPIGinEngine()
	server.Use(gin.CustomRecovery(func(c *gin.Context, err any) {
		common.SysLog(fmt.Sprintf("panic detected: %v", err))
		if c.GetBool("native_response_committed") {
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{
			"error": gin.H{
				"message": fmt.Sprintf("Panic detected, error: %v. Please submit a issue here: https://github.com/Calcium-Ion/new-api", err),
				"type":    "new_api_panic",
			},
		})
	}))
	// This will cause SSE not to work!!!
	//server.Use(gzip.Gzip(gzip.DefaultCompression))
	server.Use(middleware.RequestId())
	server.Use(middleware.PoweredBy())
	server.Use(middleware.I18n())
	server.Use(nodeIdentityMiddleware())
	server.Use(gracefulDrainMiddleware())
	middleware.SetUpLogger(server)
	// Initialize session store
	store := cookie.NewStore([]byte(common.SessionSecret))
	store.Options(sessions.Options{
		Path:     "/",
		MaxAge:   2592000, // 30 days
		HttpOnly: true,
		Secure:   false,
		SameSite: http.SameSiteStrictMode,
	})
	server.Use(sessions.Sessions("session", store))

	InjectUmamiAnalytics()
	InjectGoogleAnalytics()

	// 设置路由
	router.SetRouter(server, router.ThemeAssets{
		DefaultBuildFS:   buildFS,
		DefaultIndexPage: indexPage,
		ClassicBuildFS:   classicBuildFS,
		ClassicIndexPage: classicIndexPage,
	})
	var port = os.Getenv("PORT")
	if port == "" {
		port = strconv.Itoa(*common.Port)
	}

	// Log startup success message
	activeHTTPRequests.markReady()
	common.LogStartupSuccess(startTime, port)

	requestContext, cancelRequests := context.WithCancel(context.Background())
	defer cancelRequests()
	httpServer := &http.Server{
		Addr:    ":" + port,
		Handler: server,
		BaseContext: func(net.Listener) context.Context {
			return requestContext
		},
	}
	serverErr := make(chan error, 1)
	go func() {
		if serveErr := httpServer.ListenAndServe(); serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
			serverErr <- serveErr
		}
	}()

	signalChannel := make(chan os.Signal, 1)
	signal.Notify(signalChannel, syscall.SIGINT, syscall.SIGTERM)
	select {
	case serveErr := <-serverErr:
		common.FatalLog("failed to start HTTP server: " + serveErr.Error())
	case signalValue := <-signalChannel:
		common.SysLog("graceful shutdown requested by signal: " + signalValue.String())
		gracefulShutdown(httpServer, cancelRequests)
	}
	signal.Stop(signalChannel)
}

func gracefulDrainMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		if !activeHTTPRequests.enter() {
			c.AbortWithStatusJSON(http.StatusServiceUnavailable, gin.H{"error": gin.H{"message": "server is draining"}})
			return
		}
		defer activeHTTPRequests.leave()
		c.Next()
	}
}

func newAPIGinEngine() *gin.Engine {
	server := gin.New()
	server.ContextWithFallback = true
	return server
}

func nodeIdentityMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Header("X-New-API-Node", common.NodeName)
		c.Header("X-New-API-Leader", strconv.FormatBool(common.IsLeaderNode()))
		c.Next()
	}
}

func shutdownDurations() (time.Duration, time.Duration) {
	totalSeconds := common.GetEnvOrDefault("SHUTDOWN_TIMEOUT_SECONDS", int(defaultShutdownTimeout/time.Second))
	if totalSeconds <= 0 {
		totalSeconds = int(defaultShutdownTimeout / time.Second)
	}
	total := time.Duration(totalSeconds) * time.Second
	cancelSeconds := common.GetEnvOrDefault("SHUTDOWN_CANCEL_AFTER_SECONDS", int(defaultShutdownCancelAfter/time.Second))
	if cancelSeconds < 0 {
		cancelSeconds = 0
	}
	cancelAfter := time.Duration(cancelSeconds) * time.Second
	if cancelAfter >= total {
		cancelAfter = total / 2
	}
	return cancelAfter, total
}

func shutdownFlushReserve(total time.Duration) time.Duration {
	reserveSeconds := common.GetEnvOrDefault("SHUTDOWN_FLUSH_RESERVE_SECONDS", int(defaultShutdownFlushReserve/time.Second))
	if reserveSeconds <= 0 {
		reserveSeconds = int(defaultShutdownFlushReserve / time.Second)
	}
	reserve := time.Duration(reserveSeconds) * time.Second
	if reserve >= total {
		reserve = total / 2
	}
	return reserve
}

func flushUntilDeadline(ctx context.Context, flush func() error) error {
	var lastErr error
	for {
		result := make(chan error, 1)
		go func() { result <- flush() }()
		select {
		case err := <-result:
			if err == nil {
				return nil
			}
			lastErr = err
		case <-ctx.Done():
			if lastErr != nil {
				return fmt.Errorf("shutdown flush deadline reached after error: %w", lastErr)
			}
			return fmt.Errorf("shutdown flush deadline reached: %w", ctx.Err())
		}

		timer := time.NewTimer(time.Second)
		select {
		case <-ctx.Done():
			if !timer.Stop() {
				<-timer.C
			}
			return fmt.Errorf("shutdown flush deadline reached after error: %w", lastErr)
		case <-timer.C:
		}
	}
}

func waitBackgroundUntilDeadline(ctx context.Context, wait func(context.Context) error) error {
	result := make(chan error, 1)
	go func() { result <- wait(ctx) }()
	select {
	case err := <-result:
		return err
	case <-ctx.Done():
		return fmt.Errorf("background shutdown wait deadline reached: %w", ctx.Err())
	}
}

func serveUntilStopped(httpServer *http.Server, cancelRequests context.CancelFunc, tracker *requestTracker, cancelAfter time.Duration, total time.Duration, flush func() error) error {
	return serveUntilStoppedWithBackground(httpServer, cancelRequests, tracker, cancelAfter, total, nil, flush)
}

func serveUntilStoppedWithBackground(httpServer *http.Server, cancelRequests context.CancelFunc, tracker *requestTracker, cancelAfter time.Duration, total time.Duration, waitBackground func(context.Context) error, flush func() error) error {
	if cancelRequests == nil {
		return errors.New("shutdown request cancel function is required")
	}
	if tracker == nil {
		return errors.New("shutdown request tracker is required")
	}
	if flush == nil {
		return errors.New("shutdown flush function is required")
	}
	if total <= 0 {
		return errors.New("shutdown timeout must be positive")
	}
	if cancelAfter < 0 || cancelAfter >= total {
		return errors.New("shutdown cancel timeout must be less than total timeout")
	}

	flushReserve := shutdownFlushReserve(total)
	drainTimeout := total - flushReserve
	if drainTimeout <= 0 {
		return errors.New("shutdown drain timeout must leave time for flush")
	}
	drainContext, cancelDrain := context.WithTimeout(context.Background(), drainTimeout)
	defer cancelDrain()
	cancelTimer := time.AfterFunc(cancelAfter, cancelRequests)
	defer cancelTimer.Stop()

	shutdownErr := httpServer.Shutdown(drainContext)
	trackerErr := tracker.waitContext(drainContext)
	var backgroundErr error
	if waitBackground != nil {
		backgroundErr = waitBackgroundUntilDeadline(drainContext, waitBackground)
	}
	flushContext, cancelFlush := context.WithTimeout(context.Background(), flushReserve)
	defer cancelFlush()
	flushErr := flushUntilDeadline(flushContext, flush)
	return errors.Join(shutdownErr, trackerErr, backgroundErr, flushErr)
}

func gracefulShutdown(httpServer *http.Server, cancelRequests context.CancelFunc) {
	cancelAfter, total := shutdownDurations()
	activeHTTPRequests.beginDrain()
	common.BeginShutdown()
	err := gracefulShutdownWithLeadership(httpServer, cancelRequests, activeHTTPRequests, cancelAfter, total, service.WaitForSystemTasks, service.ReleaseNodeLeadershipWithContext, func() error {
		batchErr := model.FlushBatchUpdates()
		quotaDataErr := model.FlushQuotaDataCache()
		if batchErr != nil {
			common.SysError("batch accounting flush failed during shutdown: " + batchErr.Error())
		}
		if quotaDataErr != nil {
			common.SysError("dashboard quota cache flush failed during shutdown: " + quotaDataErr.Error())
		}
		return errors.Join(batchErr, quotaDataErr)
	})
	if err != nil {
		common.SysError("graceful shutdown did not finish before deadline: " + err.Error())
		return
	}
	if err := model.CloseDB(); err != nil {
		common.SysError("failed to close database after graceful shutdown: " + err.Error())
	}
}

func gracefulShutdownWithLeadership(httpServer *http.Server, cancelRequests context.CancelFunc, tracker *requestTracker, cancelAfter time.Duration, total time.Duration, waitBackground func(context.Context) error, releaseLeadership func(context.Context) error, flush func() error) error {
	shutdownDeadline := time.Now().Add(total)
	leadershipContext, cancelLeadership := context.WithDeadline(context.Background(), shutdownDeadline)
	defer cancelLeadership()
	leadershipDone := make(chan error, 1)
	go func() { leadershipDone <- releaseLeadership(leadershipContext) }()

	shutdownErr := serveUntilStoppedWithBackground(httpServer, cancelRequests, tracker, cancelAfter, total, waitBackground, flush)
	var leadershipErr error
	select {
	case leadershipErr = <-leadershipDone:
	case <-leadershipContext.Done():
		leadershipErr = fmt.Errorf("node leadership release did not finish before deadline: %w", leadershipContext.Err())
	}
	return errors.Join(shutdownErr, leadershipErr)
}

func InjectUmamiAnalytics() {
	analyticsInjectBuilder := &strings.Builder{}
	if os.Getenv("UMAMI_WEBSITE_ID") != "" {
		umamiSiteID := os.Getenv("UMAMI_WEBSITE_ID")
		umamiScriptURL := os.Getenv("UMAMI_SCRIPT_URL")
		if umamiScriptURL == "" {
			umamiScriptURL = "https://analytics.umami.is/script.js"
		}
		analyticsInjectBuilder.WriteString("<script defer src=\"")
		analyticsInjectBuilder.WriteString(umamiScriptURL)
		analyticsInjectBuilder.WriteString("\" data-website-id=\"")
		analyticsInjectBuilder.WriteString(umamiSiteID)
		analyticsInjectBuilder.WriteString("\"></script>")
	}
	analyticsInjectBuilder.WriteString("<!--Umami QuantumNous-->\n")
	analyticsInject := []byte(analyticsInjectBuilder.String())
	placeholder := []byte("<!--umami-->\n")
	indexPage = bytes.ReplaceAll(indexPage, placeholder, analyticsInject)
	classicIndexPage = bytes.ReplaceAll(classicIndexPage, placeholder, analyticsInject)
}

func InjectGoogleAnalytics() {
	analyticsInjectBuilder := &strings.Builder{}
	if os.Getenv("GOOGLE_ANALYTICS_ID") != "" {
		gaID := os.Getenv("GOOGLE_ANALYTICS_ID")
		// Google Analytics 4 (gtag.js)
		analyticsInjectBuilder.WriteString("<script async src=\"https://www.googletagmanager.com/gtag/js?id=")
		analyticsInjectBuilder.WriteString(gaID)
		analyticsInjectBuilder.WriteString("\"></script>")
		analyticsInjectBuilder.WriteString("<script>")
		analyticsInjectBuilder.WriteString("window.dataLayer = window.dataLayer || [];")
		analyticsInjectBuilder.WriteString("function gtag(){dataLayer.push(arguments);}")
		analyticsInjectBuilder.WriteString("gtag('js', new Date());")
		analyticsInjectBuilder.WriteString("gtag('config', '")
		analyticsInjectBuilder.WriteString(gaID)
		analyticsInjectBuilder.WriteString("');")
		analyticsInjectBuilder.WriteString("</script>")
	}
	analyticsInjectBuilder.WriteString("<!--Google Analytics QuantumNous-->\n")
	analyticsInject := []byte(analyticsInjectBuilder.String())
	placeholder := []byte("<!--Google Analytics-->\n")
	indexPage = bytes.ReplaceAll(indexPage, placeholder, analyticsInject)
	classicIndexPage = bytes.ReplaceAll(classicIndexPage, placeholder, analyticsInject)
}

func InitResources() error {
	// Initialize resources here if needed
	// This is a placeholder function for future resource initialization
	err := godotenv.Load(".env")
	if err != nil {
		if common.DebugEnabled {
			common.SysLog("No .env file found, using default environment variables. If needed, please create a .env file and set the relevant variables.")
		}
	}

	// 加载环境变量
	common.InitEnv()
	activeHTTPRequests.setStatusFile(os.Getenv("NEW_API_DRAIN_STATUS_FILE"))
	if !common.IsMasterNode && strings.TrimSpace(os.Getenv("SESSION_SECRET")) == "" {
		return fmt.Errorf("SESSION_SECRET must be explicitly configured on slave nodes so sessions remain valid across colors")
	}
	if !common.IsMasterNode && strings.TrimSpace(os.Getenv("REDIS_CONN_STRING")) == "" {
		return fmt.Errorf("REDIS_CONN_STRING must be configured on slave nodes so rate limits and shared caches remain consistent across colors")
	}

	logger.SetupLogger()

	// Initialize model settings
	ratio_setting.InitRatioSettings()

	service.InitHttpClient()

	service.InitTokenEncoders()

	// Initialize SQL Database
	err = model.InitDB()
	if err != nil {
		common.FatalLog("failed to initialize database: " + err.Error())
		return err
	}

	model.CheckSetup()

	// Initialize options, should after model.InitDB()
	model.InitOptionMap()
	if err := model.LoadActiveOfficialPricingIntoRuntime(); err != nil {
		common.SysError("failed to load official pricing: " + err.Error())
	}
	// Legacy pricing reconciliation is an explicit manifest/dry-run/Apply
	// maintenance operation. Startup must never migrate or rewrite pricing.
	if err := model.RefreshPricingRuntime(); err != nil {
		common.SysError("failed to refresh pricing runtime: " + err.Error())
	}
	// Publish-only recovery for generations committed before process crash.
	if common.IsMasterNode {
		if n, err := service.RecoverCommittedCatalogPublications(context.Background()); err != nil {
			common.SysError("catalog publish recovery: " + err.Error())
		} else if n > 0 {
			common.SysLog(fmt.Sprintf("recovered %d committed catalog generation(s)", n))
		}
	}

	// 清理旧的磁盘缓存文件
	common.CleanupOldCacheFiles()

	// 初始化模型
	model.GetPricing()

	// Initialize SQL Database
	err = model.InitLogDB()
	if err != nil {
		return err
	}

	// Initialize Redis
	err = common.InitRedisClient()
	if err != nil {
		return err
	}
	if err := service.InitializeNodeLeadership(); err != nil {
		return err
	}

	perfmetrics.Init()

	// 启动系统监控
	common.StartSystemMonitor()

	// Initialize i18n
	err = i18n.Init()
	if err != nil {
		common.SysError("failed to initialize i18n: " + err.Error())
		// Don't return error, i18n is not critical
	} else {
		common.SysLog("i18n initialized with languages: " + strings.Join(i18n.SupportedLanguages(), ", "))
	}
	// Register user language loader for lazy loading
	i18n.SetUserLangLoader(model.GetUserLanguage)

	// Load custom OAuth providers from database
	err = oauth.LoadCustomProviders()
	if err != nil {
		common.SysError("failed to load custom OAuth providers: " + err.Error())
		// Don't return error, custom OAuth is not critical
	}

	return nil
}

func runSchemaCheck() error {
	if err := godotenv.Load(".env"); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("load environment: %w", err)
	}
	common.InitEnv()
	if err := model.InitDBReadOnly(); err != nil {
		return fmt.Errorf("open primary database read-only: %w", err)
	}
	model.LOG_DB = model.DB
	if err := model.InitLogDBReadOnly(); err != nil {
		_ = model.CloseDB()
		return fmt.Errorf("open log database read-only: %w", err)
	}
	defer func() {
		if err := model.CloseDB(); err != nil {
			log.Printf("failed to close schema-check database: %v", err)
		}
	}()
	return model.CheckSchemaCompatibility()
}
