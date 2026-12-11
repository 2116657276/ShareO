package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"html/template"
	"io/fs"
	"log"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"
	_ "time/tzdata"

	"github.com/zhoujianlin/ShareO/internal/config"
	"github.com/zhoujianlin/ShareO/internal/middleware"
	"github.com/zhoujianlin/ShareO/internal/pkg/jwt"
	"github.com/zhoujianlin/ShareO/internal/pkg/queue"
	"github.com/zhoujianlin/ShareO/internal/pkg/upload"
	"github.com/zhoujianlin/ShareO/internal/repository"
	"github.com/zhoujianlin/ShareO/internal/router"
	"github.com/zhoujianlin/ShareO/internal/service"
	"github.com/zhoujianlin/ShareO/web"
)

var (
	mediumToThumbRE = regexp.MustCompile(`/posts/medium/`)
	anyToMediumRE   = regexp.MustCompile(`/posts/(original|thumb)/`)
)

type uploadArtifactCleaner interface {
	EnqueueExpiredUnbound(context.Context, time.Time, int) (int, error)
	ClaimPendingCleanupTasks(context.Context, time.Time, int) ([]repository.UploadCleanupTask, error)
	CompleteCleanupTask(context.Context, int64) error
	FailCleanupTask(context.Context, int64, time.Time, string) error
}

type uploadObjectRemover func(context.Context, string) error

func cleanupExpiredUploadArtifacts(ctx context.Context, cleaner uploadArtifactCleaner, remove uploadObjectRemover) error {
	now := time.Now()
	if _, err := cleaner.EnqueueExpiredUnbound(ctx, now, 200); err != nil {
		return err
	}
	tasks, err := cleaner.ClaimPendingCleanupTasks(ctx, now, 200)
	if err != nil {
		return err
	}
	var firstErr error
	for _, task := range tasks {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err := remove(ctx, task.ObjectKey); err != nil {
			if firstErr == nil {
				firstErr = err
			}
			nextRetry := time.Now().Add(repository.CleanupRetryDelay(task.Attempts))
			if failErr := cleaner.FailCleanupTask(ctx, task.ID, nextRetry, err.Error()); failErr != nil {
				slog.Warn("failed to record upload cleanup retry", "task_id", task.ID, "key", task.ObjectKey, "err", failErr)
			}
			continue
		}
		if err := cleaner.CompleteCleanupTask(ctx, task.ID); err != nil {
			if firstErr == nil {
				firstErr = err
			}
			slog.Warn("failed to complete upload cleanup task", "task_id", task.ID, "key", task.ObjectKey, "err", err)
		}
	}
	return firstErr
}

func runUploadArtifactCleanup(ctx context.Context, cleaner uploadArtifactCleaner) {
	cleanup := func() {
		if err := cleanupExpiredUploadArtifacts(ctx, cleaner, upload.RemoveObject); err != nil {
			slog.Warn("upload artifact cleanup failed", "err", err)
		}
	}
	cleanup()
	ticker := time.NewTicker(10 * time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			cleanup()
		}
	}
}

func runHealthcheck(targetURL string) error {
	if targetURL == "" {
		port := strings.TrimSpace(os.Getenv("SHAREO_APP_PORT"))
		if port == "" {
			port = strings.TrimSpace(os.Getenv("SHAREO_SERVER_PORT"))
		}
		if port == "" {
			port = "8080"
		}
		targetURL = fmt.Sprintf("http://127.0.0.1:%s/healthz", port)
	}
	client := &http.Client{Timeout: 3 * time.Second}
	resp, err := client.Get(targetURL)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("unexpected healthcheck status: %d", resp.StatusCode)
	}
	return nil
}

func loadEmbeddedTemplates(funcs template.FuncMap) (*template.Template, error) {
	var paths []string
	err := fs.WalkDir(web.Assets, "templates", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() && strings.HasSuffix(p, ".html") {
			paths = append(paths, p)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if len(paths) == 0 {
		return nil, errors.New("no embedded templates found in web/templates")
	}
	return template.New("").Funcs(funcs).ParseFS(web.Assets, paths...)
}

func main() {
	healthcheck := flag.Bool("healthcheck", false, "probe local /healthz endpoint and exit")
	healthcheckURL := flag.String("healthcheck-url", "", "optional URL for -healthcheck")
	flag.Parse()
	if *healthcheck {
		if err := runHealthcheck(*healthcheckURL); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		os.Exit(0)
	}

	// Load config
	configPath := os.Getenv("SHAREO_CONFIG")
	if configPath == "" {
		configPath = "config.yaml"
	}
	cfg, err := config.Load(configPath)
	if err != nil {
		log.Fatalf("Failed to load config: %v", err)
	}
	if err := middleware.SetTrustedProxies(cfg.Server.TrustedProxies); err != nil {
		log.Fatalf("Failed to configure trusted proxies: %v", err)
	}

	logLevel := slog.LevelInfo
	switch cfg.Server.LogLevel {
	case "debug", "DEBUG":
		logLevel = slog.LevelDebug
	case "warn", "WARN":
		logLevel = slog.LevelWarn
	case "error", "ERROR":
		logLevel = slog.LevelError
	}
	var slogHandler slog.Handler
	if cfg.Server.Mode == "release" {
		slogHandler = slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: logLevel})
	} else {
		slogHandler = slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: logLevel})
	}
	slog.SetDefault(slog.New(slogHandler))
	if cfg.Server.DisableAccessLog && os.Getenv("SHAREO_DISABLE_ACCESS_LOG") == "" {
		_ = os.Setenv("SHAREO_DISABLE_ACCESS_LOG", "true")
	}

	// The server owns the pool until handlers and workers have stopped.
	if err := initWithRetry("PostgreSQL", func() error {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		pool, err := repository.OpenDB(ctx, cfg.Database)
		if err == nil {
			repository.DB = pool
		}
		return err
	}); err != nil {
		log.Fatalf("Failed to init PostgreSQL: %v", err)
	}
	pool := repository.DB

	// Init Redis
	if err := initWithRetry("Redis", func() error { return repository.InitRedis(cfg.Redis) }); err != nil {
		log.Fatalf("Failed to init Redis: %v", err)
	}

	// Init object storage
	if err := initWithRetry("object storage", func() error { return upload.Init(cfg.MinIO, pool) }); err != nil {
		log.Fatalf("Failed to init object storage: %v", err)
	}
	appCtx, cancelApp := context.WithCancel(context.Background())
	defer cancelApp()
	cleanupStopped := make(chan struct{})
	go func() {
		defer close(cleanupStopped)
		runUploadArtifactCleanup(appCtx, repository.NewUploadArtifactRepo())
	}()
	streamTrimStopped := make(chan struct{})
	go func() {
		defer close(streamTrimStopped)
		runStreamTrimMaintenance(appCtx, queue.New(repository.RDB))
	}()
	authRevokeStopped := repository.StartAuthRevokeSubscriber(appCtx)
	viewFlushStopped := service.StartViewAggregatorLoop(appCtx)

	// Init JWT
	jwt.Init(cfg.JWT.Secret, cfg.JWT.ExpireHours)

	// Init login cache TTL
	repository.InitLoginCache(cfg.JWT.LoginCacheTTLMin)

	// Setup router with custom functions
	templateFuncs := template.FuncMap{
		"sub": func(a, b int) int { return a - b },
		"add": func(a, b int) int { return a + b },
		"iterate": func(n int) []int {
			result := make([]int, n)
			for i := 0; i < n; i++ {
				result[i] = i + 1
			}
			return result
		},
		"or": func(a, b string) string {
			if a != "" {
				return a
			}
			return b
		},
		"thumbURL": func(url string) string {
			return mediumToThumbRE.ReplaceAllString(url, "/posts/thumb/")
		},
		"mediumURL": func(url string) string {
			// Ensure URL uses medium size: /posts/original/ → /posts/medium/, /posts/thumb/ → /posts/medium/
			return anyToMediumRE.ReplaceAllString(url, "/posts/medium/")
		},
	}

	templates, err := loadEmbeddedTemplates(templateFuncs)
	if err != nil {
		log.Fatalf("Failed to load embedded templates: %v", err)
	}
	r, routerShutdown := router.SetupRouterWithLifecycle(appCtx, cfg.Server.Mode, templates, cfg.Server.TrustedOrigins...)
	protectedHandler, err := middleware.CrossOriginProtection(r, cfg.Server.TrustedOrigins)
	if err != nil {
		log.Fatalf("Failed to configure cross-origin protection: %v", err)
	}

	addr := net.JoinHostPort(cfg.Server.Host, strconv.Itoa(cfg.Server.Port))
	slog.Info("ShareO server starting", "addr", addr, "mode", cfg.Server.Mode)
	slog.Info("Object storage bucket configured", "bucket", cfg.MinIO.Bucket)

	// Print helpful startup info
	fmt.Println()
	fmt.Println("========================================")
	fmt.Println("  ShareO - 拍摄与作品管理系统")
	fmt.Println("========================================")
	fmt.Printf("  Web:     http://%s\n", addr)
	fmt.Println("  管理员账号：由本机初始化配置提供")
	fmt.Printf("  用户:    注册后登录\n")
	fmt.Println("========================================")

	// Graceful shutdown with signal handling
	srv := newHTTPServer(addr, protectedHandler)
	pprofSrv, err := startPprof(os.Getenv("SHAREO_PPROF_ADDR"))
	if err != nil {
		log.Fatal(err)
	}

	quit, stopSignals := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stopSignals()
	serveErr := make(chan error, 1)
	go func() { serveErr <- srv.ListenAndServe() }()
	failed := false
	select {
	case <-quit.Done():
	case err := <-serveErr:
		if !errors.Is(err, http.ErrServerClosed) {
			slog.Error("server failed", "err", err)
			failed = true
		}
	}
	started := time.Now()
	slog.Info("shutting down server")

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := srv.Shutdown(ctx); err != nil {
		slog.Error("HTTP shutdown failed", "err", err)
		if closeErr := srv.Close(); closeErr != nil {
			slog.Warn("HTTP close failed", "err", closeErr)
		}
		failed = true
	}
	routerShutdown()
	cancelApp()
	<-cleanupStopped
	<-streamTrimStopped
	<-authRevokeStopped
	<-viewFlushStopped
	if pprofSrv != nil {
		if err := pprofSrv.Shutdown(ctx); err != nil {
			slog.Error("pprof shutdown failed", "err", err)
			if closeErr := pprofSrv.Close(); closeErr != nil {
				slog.Warn("pprof close failed", "err", closeErr)
			}
			failed = true
		}
	}
	pool.Close()
	if err := repository.RDB.Close(); err != nil {
		slog.Error("Redis close failed", "err", err)
		failed = true
	}
	slog.Info("server exited", "elapsed_ms", float64(time.Since(started))/float64(time.Millisecond))
	if failed {
		os.Exit(1)
	}
}

func runStreamTrimMaintenance(ctx context.Context, q *queue.Queue) {
	if q == nil {
		return
	}
	trim := func() {
		trimCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		if err := q.TrimManagedStreams(trimCtx); err != nil && ctx.Err() == nil {
			slog.Warn("redis stream trim failed", "err", err)
		}
	}
	ticker := time.NewTicker(5 * time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			trim()
		}
	}
}

func newHTTPServer(addr string, handler http.Handler) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       2 * time.Minute,
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       2 * time.Minute,
		MaxHeaderBytes:    1 << 20,
	}
}

func initWithRetry(name string, initialize func() error) error {
	deadline := time.Now().Add(45 * time.Second)
	delay := 500 * time.Millisecond
	var lastErr error
	for time.Now().Before(deadline) {
		if err := initialize(); err == nil {
			return nil
		} else {
			lastErr = err
			slog.Warn("dependency not ready; retrying", "dependency", name, "delay", delay, "err", err)
		}
		time.Sleep(delay)
		if delay < 3*time.Second {
			delay *= 2
			if delay > 3*time.Second {
				delay = 3 * time.Second
			}
		}
	}
	return fmt.Errorf("%s did not become ready: %w", name, lastErr)
}
