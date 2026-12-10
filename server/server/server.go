package server

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"smallgo/server/apps"
	"smallgo/server/audit"
	"smallgo/server/config"
	"smallgo/server/database"
	"smallgo/server/holiday"
	"smallgo/server/logger"
	"smallgo/server/middleware"
	"smallgo/server/observability"
	"smallgo/server/response"
	"smallgo/server/scheduler"
	"smallgo/server/security"
	"smallgo/server/stats"
	"smallgo/server/sysconfig"
	"smallgo/server/upload"
	"smallgo/server/user"
	"smallgo/server/version"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

func Start() {
	cfg := config.C

	if cfg.ShowHelp {
		config.PrintHelp()
		os.Exit(0)
	}

	if cfg.ShowVersion {
		version.PrintVersion()
		os.Exit(0)
	}

	if cfg.ResetAdminPassword {
		db, err := database.InitDB(cfg.DBPath)
		if err != nil {
			fmt.Printf("Failed to connect database: %v\n", err)
			os.Exit(1)
		}
		defer database.CloseDB(db)

		if err := user.ResetAdminPassword(db); err != nil {
			fmt.Printf("Failed to reset admin password: %v\n", err)
			os.Exit(1)
		}
		os.Exit(0)
	}

	if cfg.LogMode == "release" {
		gin.SetMode(gin.ReleaseMode)
	}

	if err := logger.Init(cfg.LogDir, cfg.LogRetentionDays, cfg.LogConsole); err != nil {
		fmt.Printf("Failed to init logger: %v\n", err)
		os.Exit(1)
	}
	defer logger.Close()

	// 监听先行：首次安装时建库、迁移、种子数据可能耗时数秒，容器编排或
	// 反代会先于端口可用就判定“已启动”，连接被拒看起来就是“页面打不开”。
	// 先把端口占住，初始化期间到达的请求由 readyGate 挂起等待，就绪后统一
	// 放行，浏览器只感到稍慢而不会收到连接拒绝。
	listener, err := net.Listen("tcp", fmt.Sprintf(":%d", cfg.Port))
	if err != nil {
		fmt.Printf("Failed to listen: %v\n", err)
		os.Exit(1)
	}
	defer listener.Close()

	gate := newReadyGate()
	srv := newHTTPServer(gate)
	go func() {
		if err := srv.Serve(listener); err != nil && err != http.ErrServerClosed {
			fmt.Printf("Server error: %v\n", err)
			os.Exit(1)
		}
	}()

	db, err := database.InitDB(cfg.DBPath)
	if err != nil {
		fmt.Printf("Failed to connect database: %v\n", err)
		os.Exit(1)
	}
	defer database.CloseDB(db)

	if err := database.AutoMigrate(db); err != nil {
		fmt.Printf("Failed to migrate database: %v\n", err)
		os.Exit(1)
	}

	// API Key 历史上是明文存储；升级时统一改存 sha256 摘要。失败不阻断
	// 启动：认证中间件仍接受一次旧明文 Key 并就地迁移。
	if err := user.UpgradeLegacyAPIKeys(db); err != nil {
		logger.Warn("迁移历史 API Key 失败: %v", err)
	}

	if err := database.RunUpgrades(db, version.Version, database.Upgrades); err != nil {
		fmt.Printf("Failed to run upgrades: %v\n", err)
		os.Exit(1)
	}

	if err := apps.MigrateAll(db); err != nil {
		fmt.Printf("Failed to run app migrations: %v\n", err)
		os.Exit(1)
	}

	if err := sysconfig.InitDefaultConfigs(db); err != nil {
		fmt.Printf("Failed to init default configs: %v\n", err)
		os.Exit(1)
	}

	logger.SetRetentionFunc(func() int {
		val, err := sysconfig.GetConfig(db, "log_retention_days", 0)
		if err != nil || val == "" {
			return cfg.LogRetentionDays
		}
		if days, err := strconv.Atoi(val); err == nil {
			return days
		}
		return cfg.LogRetentionDays
	})
	audit.RegisterCleanup(db)

	jwtSecret, err := sysconfig.GetConfig(db, "jwt_secret", 0)
	if err != nil || jwtSecret == "" {
		fmt.Println("Failed to get JWT secret")
		os.Exit(1)
	}

	r := NewRouter(cfg, db, jwtSecret)

	// 匿名使用统计心跳：DisableStats/-disable-stats 是硬关闭；未配置
	// STATS_ENDPOINT 时不会外发。管理员在 Web UI 里开关的 stats_enabled
	// 是运行时软开关，由 report() 每次上报前重新读取，因此即使启动时
	// 处于关闭状态也要先把心跳循环挂起来。
	stats.StartWithOptions(db, version.AppID, version.Version, cfg.DeviceType, cfg.DataDir, cfg.DisableStats)
	defer stats.Stop()

	// Start background jobs registered by the framework or apps.
	sched := scheduler.Start()
	defer sched.Stop()

	logger.Info("========================================")
	logger.Info("  %s %s", version.AppName, version.Version)
	logger.Info("========================================")
	logger.Info("  Data Dir:    %s", cfg.DataDir)
	logger.Info("  Database:    %s", cfg.DBPath)
	logger.Info("  Web Dir:     %s", cfg.WebDir)
	logger.Info("  Upload Dir:  %s", cfg.UploadDir)
	logger.Info("  Access URL:  http://localhost:%d", cfg.Port)
	if cfg.RateLimit > 0 {
		logger.Info("  Rate Limit:  %d req/min per IP", cfg.RateLimit)
	}
	logger.Info("========================================")

	// 路由就绪：绑定最终处理器，并放行初始化期间挂起的请求。
	gate.activate(r)

	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)
	<-quit

	logger.Info("Shutting down server...")

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if err := srv.Shutdown(ctx); err != nil {
		logger.Error("Server forced to shutdown: %v", err)
	}

	apps.ShutdownAll()

	logger.Info("Server exited")
}

// readyGate 让端口先于应用就绪开始接受连接：初始化（建库、迁移、种子数据）
// 完成前请求在 gate 上等待，activate 换入最终处理器后统一放行。这样首次安装
// 期间桌面端立即打开页面也不会被拒绝连接，只会稍等片刻。
//
// 等待有上限：初始化若因故卡住，无限挂起会让浏览器停在白屏且无法自愈。
// 超过 readyWaitTimeout 仍未就绪就回 503 + Retry-After，前端据此显示
// 「正在启动」并可重试，而不是永远转圈。
const readyWaitTimeout = 30 * time.Second

type readyGate struct {
	mu    sync.RWMutex
	final http.Handler
	wait  chan struct{}
}

func newReadyGate() *readyGate {
	return &readyGate{wait: make(chan struct{})}
}

// ServeHTTP 在最终处理器就绪前阻塞请求，就绪后直接转发，不再经过本 gate。
// 客户端断开（如浏览器超时重试）时立即返回，不残留无用 goroutine。
func (g *readyGate) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	g.mu.RLock()
	final := g.final
	g.mu.RUnlock()
	if final != nil {
		final.ServeHTTP(w, r)
		return
	}
	timer := time.NewTimer(readyWaitTimeout)
	defer timer.Stop()
	select {
	case <-g.wait:
	case <-timer.C:
		// 未就绪：明确告知可重试，绝不把请求无限挂起。
		w.Header().Set("Retry-After", "3")
		w.Header().Set("Cache-Control", "no-store")
		http.Error(w, "服务正在启动，请稍候重试", http.StatusServiceUnavailable)
		return
	case <-r.Context().Done():
		return
	}
	g.mu.RLock()
	final = g.final
	g.mu.RUnlock()
	if final != nil {
		final.ServeHTTP(w, r)
	}
}

// activate 绑定最终处理器并放行所有等待中的请求。只在初始化完成时调用一次。
func (g *readyGate) activate(final http.Handler) {
	g.mu.Lock()
	g.final = final
	g.mu.Unlock()
	close(g.wait)
}

func newHTTPServer(handler http.Handler) *http.Server {
	return &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
		// 上传上限 20MiB（upload.MaxUploadSize），15s 的读超时会在慢速上行
		// 时把合法上传掐断；5 分钟足够 20MiB 在 ~0.6Mbps 下传完，同时仍能
		// 回收彻底卡死的连接。体积由 MaxBytesReader 单独限制。
		ReadTimeout: 5 * time.Minute,
		// Reminder's SSE connections must stay open indefinitely.
		WriteTimeout: 0,
		IdleTimeout:  60 * time.Second,
	}
}

// NewRouter builds the full API router (all middleware, routes and registered
// apps) without starting an HTTP listener. Start uses it in production; tests
// use it to exercise the API against an in-memory database.
func NewRouter(cfg config.Config, db *gorm.DB, jwtSecret string) *gin.Engine {
	r := gin.New()
	// 只信任来自回环与内网网段的 X-Forwarded-For。gin 默认信任所有来源，
	// 任何直连客户端伪造 XFF 都能绕过限流（登录爆破防护）并污染审计 IP。
	// 部署在反代之后时，反代来自内网/回环，仍然能取到真实客户端 IP；
	// 公网直连的来源不在名单内，XFF 会被忽略。
	if err := r.SetTrustedProxies([]string{
		"127.0.0.1/32", "::1/128",
		"10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16",
	}); err != nil {
		logger.Warn("set trusted proxies: %v", err)
	}
	r.Use(middleware.SecurityHeaders())
	r.Use(middleware.RequestID())
	r.Use(middleware.Logger())
	r.Use(gin.Recovery())
	r.Use(middleware.CORS(cfg.CORSOrigin))
	// 上传路由自己设了 21MB 上限（见 upload.HandleUpload），这里豁免，
	// 其余请求一律 1MB，与 Content-Type 无关。
	r.Use(middleware.LimitJSONBody(1<<20, "/api/upload"))
	// 静态资源长缓存：构建产物名带内容哈希，可以与 SPA 入口的 no-store 并存。
	r.Use(middleware.StaticCacheHeaders())
	// 文本响应统一 gzip：160KB 的入口包压到约 1/5，弱网首屏差别最明显。
	r.Use(middleware.Compress())

	appGroup := r.Group("")
	api := appGroup.Group("/api")

	// SPA 入口绝不缓存：升级后浏览器拿到旧版前端会按旧协议与新版资源
	// 对话，出现登录后弹回等错位。History-mode 路由（/admin、/login…）
	// 命中 NoRoute；/ 命中注册的根路由，二者都要禁缓存。带扩展名的路径
	// （静态资源）仍返回 404，避免把 index.html 当 JS/CSS 发出去。
	serveSPA := func(c *gin.Context) {
		if path.Ext(c.Request.URL.Path) != "" {
			c.Status(http.StatusNotFound)
			return
		}
		c.Header("Cache-Control", "no-cache, no-store, must-revalidate")
		data, err := os.ReadFile(filepath.Join(cfg.WebDir, "index.html"))
		if err != nil {
			c.Status(http.StatusNotFound)
			return
		}
		// CSP 用每请求 nonce 放行 index.html 的内联启动脚本（首屏主题、
		// 光影效果），不引入 'unsafe-inline'。
		if nonce := middleware.CSPNonce(c); nonce != "" {
			data = []byte(strings.ReplaceAll(string(data), "<script", `<script nonce="`+nonce+`"`))
		}
		c.Data(http.StatusOK, "text/html; charset=utf-8", data)
	}
	if cfg.WebDir != "" {
		r.NoRoute(serveSPA)
		r.GET("/", serveSPA)
	}

	api.GET("/version", func(c *gin.Context) {
		response.Success(c, version.GetVersion())
	})

	// Liveness/readiness probe for Docker, NAS health checks, uptime monitors.
	// The database ping decides ok/degraded; counters and job snapshots are
	// informational so a single slow dependency does not flap the probe.
	//
	// 这是公开接口：只输出状态与耗时，绝不回显数据库/scheduler 的错误文本
	// （可能包含路径、SQL、DSN 等内部信息），排障看服务端日志。
	api.GET("/health", func(c *gin.Context) {
		dbHealth := database.HealthCheck(db)
		status := "ok"
		if !dbHealth.OK {
			status = "degraded"
		}
		schedulerStatus := make([]gin.H, 0)
		for _, job := range scheduler.Snapshot() {
			schedulerStatus = append(schedulerStatus, gin.H{
				"name":          job.Name,
				"runs":          job.Runs,
				"last_run":      job.LastRun,
				"last_duration": job.LastDuration,
			})
		}
		response.Success(c, gin.H{
			"status":   status,
			"version":  version.Version,
			"time":     time.Now().Format(time.RFC3339),
			"uptime_s": observability.UptimeSeconds(),
			"database": gin.H{
				"ok":         dbHealth.OK,
				"latency_ms": dbHealth.LatencyMS,
			},
			"metrics":   observability.Snapshot(),
			"scheduler": schedulerStatus,
		})
	})

	// Rate limiter for public endpoints
	var publicLimiter gin.HandlerFunc
	if cfg.RateLimit > 0 {
		rl := middleware.NewRateLimiter(cfg.RateLimit, 1*time.Minute)
		publicLimiter = middleware.LimitRequests(rl)
	} else {
		publicLimiter = middleware.LimitRequests(nil)
	}

	// Auth route groups shared by all features.
	publicGroup := api.Group("", publicLimiter)
	optionalAuthGroup := api.Group("")
	optionalAuthGroup.Use(middleware.OptionalAuth(jwtSecret, db))
	authGroup := api.Group("")
	authGroup.Use(middleware.RequireAuth(jwtSecret, db))
	authGroup.Use(audit.MutationLogger(db))

	// Registered apps expose their sidebar metadata here so the SPA no longer
	// has to hard-code a list of every module. Authentication is required because
	// the payload describes the signed-in user's available navigation.
	authGroup.GET("/apps", func(c *gin.Context) {
		response.Success(c, apps.Visible())
	})
	adminGroup := api.Group("")
	adminGroup.Use(middleware.RequireAuth(jwtSecret, db))
	adminGroup.Use(middleware.RequireAdmin())
	adminGroup.Use(audit.MutationLogger(db))

	// Runtime configuration report: the values below only take effect at process
	// start (env/flag), so the Web UI cannot edit them. Exposing them read-only
	// lets admins see the effective deployment and keeps the env-vs-UI boundary
	// explicit instead of burying it in documentation.
	adminGroup.GET("/runtime-config", func(c *gin.Context) {
		systemKeys := make([]string, 0)
		for _, def := range sysconfig.ListConfigs(sysconfig.ScopeSystem) {
			// 内部密钥（jwt_secret/data_key 等）绝不能出现在任何报告里，
			// 即使只是键名。
			if def.Internal {
				continue
			}
			systemKeys = append(systemKeys, def.Key)
		}
		userKeys := make([]string, 0)
		for _, def := range sysconfig.ListConfigs(sysconfig.ScopeUser) {
			userKeys = append(userKeys, def.Key)
		}
		response.Success(c, gin.H{
			"env_only": gin.H{
				"port":                cfg.Port,
				"data_dir":            cfg.DataDir,
				"db_path":             cfg.DBPath,
				"log_dir":             cfg.LogDir,
				"upload_dir":          cfg.UploadDir,
				"env":                 cfg.LogMode,
				"rate_limit":          cfg.RateLimit,
				"cors_origin":         cfg.CORSOrigin,
				"log_console":         cfg.LogConsole,
				"device_type":         cfg.DeviceType,
				"stats_hard_disabled": cfg.DisableStats,
			},
			"web_ui_system_keys": systemKeys,
			"web_ui_user_keys":   userKeys,
			"note":               "env_only 项只能通过环境变量/启动参数在重启前修改；web_ui_* 项在设置页即时生效。",
		})
	})

	// Config: public read is rate-limited; user config read & write require
	// auth; system config read & metadata require admin.
	sysconfig.RegisterRoutes(publicGroup, authGroup, adminGroup, db)

	// Security questions: forgot-password flow is public (rate limited); managing
	// one's own questions requires auth.
	security.RegisterRoutes(publicGroup, authGroup, db)

	// File upload requires authentication; uploaded content is still readable by
	// URL so it can be embedded in public pages.
	authGroup.POST("/upload", upload.HandleUpload(cfg.UploadDir))
	appGroup.GET("/uploads/*filepath", upload.ServeUpload(cfg.UploadDir))

	user.RegisterRoutes(publicGroup, optionalAuthGroup, authGroup, adminGroup, db)

	// 赞赏支持计数：需要登录（前端入口仅对管理员显示），
	// 复用匿名统计通道发送一次 donate_support 事件。
	stats.RegisterRoutes(authGroup, db)

	// Admin operation log (browse + CSV export).
	audit.RegisterRoutes(adminGroup, db)

	// 节假日数据随二进制内置；<data-dir>/holidays.json 存在时叠加覆盖。
	// 覆盖文件损坏不应阻断启动——节假日是辅助信息，缺了也不影响提醒本身。
	if err := holiday.Load(filepath.Join(cfg.DataDir, "holidays.json")); err != nil {
		logger.Warn("load holiday data: %v", err)
	}

	// Register apps from the registry. Bundled modules under server/examples/
	// (for example qrcode) are samples and are intentionally not blank-imported
	// by main.go, so they never ship in the production binary.
	apps.SetupAll(publicGroup, db)
	apps.SetupProtectedAll(authGroup, adminGroup, db)

	if cfg.WebDir != "" {
		appGroup.Static("/assets", cfg.WebDir+"/assets")
		appGroup.StaticFile("/favicon.ico", cfg.WebDir+"/favicon.ico")
		appGroup.StaticFile("/favicon.svg", cfg.WebDir+"/favicon.svg")
		appGroup.StaticFile("/favicon-16.png", cfg.WebDir+"/favicon-16.png")
		appGroup.StaticFile("/favicon-32.png", cfg.WebDir+"/favicon-32.png")
		appGroup.StaticFile("/favicon-192.png", cfg.WebDir+"/favicon-192.png")
		appGroup.StaticFile("/favicon-512.png", cfg.WebDir+"/favicon-512.png")
		appGroup.StaticFile("/apple-touch-icon.png", cfg.WebDir+"/apple-touch-icon.png")
		appGroup.GET("/manifest.webmanifest", func(c *gin.Context) {
			c.Header("Content-Type", "application/manifest+json")
			c.File(cfg.WebDir + "/manifest.webmanifest")
		})
	}

	return r
}
