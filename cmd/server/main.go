package main

import (
	"context"
	"errors"
	"fmt"
	"html/template"
	"log"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"strconv"
	"syscall"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/zhoujianlin/ShareO/internal/config"
	"github.com/zhoujianlin/ShareO/internal/middleware"
	"github.com/zhoujianlin/ShareO/internal/pkg/jwt"
	"github.com/zhoujianlin/ShareO/internal/pkg/upload"
	"github.com/zhoujianlin/ShareO/internal/repository"
	"github.com/zhoujianlin/ShareO/internal/router"
)

var (
	mediumToThumbRE = regexp.MustCompile(`/posts/medium/`)
	anyToMediumRE   = regexp.MustCompile(`/posts/(original|thumb)/`)
)

type uploadArtifactCleaner interface {
	DeleteExpiredUnbound(context.Context, time.Time, int) ([]string, error)
}

type uploadObjectRemover func(context.Context, []string) error

func cleanupExpiredUploadArtifacts(ctx context.Context, cleaner uploadArtifactCleaner, remove uploadObjectRemover) error {
	keys, err := cleaner.DeleteExpiredUnbound(ctx, time.Now(), 200)
	if err != nil {
		return err
	}
	if len(keys) == 0 {
		return nil
	}
	return remove(ctx, keys)
}

func runUploadArtifactCleanup(ctx context.Context, cleaner uploadArtifactCleaner) {
	cleanup := func() {
		if err := cleanupExpiredUploadArtifacts(ctx, cleaner, upload.RemoveObjects); err != nil {
			slog.Warn("upload artifact cleanup failed", "err", err)
		}
	}
	cleanup()
	ticker := time.NewTicker(30 * time.Minute)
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

func main() {
	// Load config
	configPath := os.Getenv("SHAREO_CONFIG")
	if configPath == "" {
		configPath = "config.yaml"
	}
	cfg, err := config.Load(configPath)
	if err != nil {
		log.Fatalf("Failed to load config: %v", err)
	}

	// Set Gin mode
	gin.SetMode(cfg.Server.Mode)

	// Init structured logger
	var slogHandler slog.Handler
	if cfg.Server.Mode == "release" {
		slogHandler = slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo})
	} else {
		slogHandler = slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelDebug})
	}
	slog.SetDefault(slog.New(slogHandler))

	// Init PostgreSQL
	if err := initWithRetry("PostgreSQL", func() error { return repository.InitDB(cfg.Database, cfg.Server.Mode) }); err != nil {
		log.Fatalf("Failed to init PostgreSQL: %v", err)
	}

	// Init Redis
	if err := initWithRetry("Redis", func() error { return repository.InitRedis(cfg.Redis) }); err != nil {
		log.Fatalf("Failed to init Redis: %v", err)
	}

	// Init MinIO
	if err := initWithRetry("MinIO", func() error { return upload.Init(cfg.MinIO) }); err != nil {
		log.Fatalf("Failed to init MinIO: %v", err)
	}
	appCtx, cancelApp := context.WithCancel(context.Background())
	defer cancelApp()
	cleanupStopped := make(chan struct{})
	go func() {
		defer close(cleanupStopped)
		runUploadArtifactCleanup(appCtx, repository.NewUploadArtifactRepo())
	}()

	// Init JWT
	jwt.Init(cfg.JWT.Secret, cfg.JWT.ExpireHours)

	// Init login cache TTL
	repository.InitLoginCache(cfg.JWT.LoginCacheTTLMin)

	// Setup router with custom functions
	r, routerShutdown := router.SetupRouterWithLifecycle(appCtx, cfg.Server.TrustedOrigins...)
	r.SetFuncMap(template.FuncMap{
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
	})

	// Collect all HTML templates (Go filepath.Glob does not support **).
	rootFiles, _ := filepath.Glob("web/templates/*.html")
	subFiles, _ := filepath.Glob("web/templates/*/*.html")
	allTemplates := append(rootFiles, subFiles...)
	if len(allTemplates) == 0 {
		log.Fatal("no templates found in web/templates/ — check working directory")
	}

	// Reload templates after setting func map
	r.LoadHTMLFiles(allTemplates...)
	protectedHandler, err := middleware.CrossOriginProtection(r, cfg.Server.TrustedOrigins)
	if err != nil {
		log.Fatalf("Failed to configure cross-origin protection: %v", err)
	}

	// Health check
	r.GET("/healthz", func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{"status": "ok", "service": "ShareO"})
	})

	addr := net.JoinHostPort(cfg.Server.Host, strconv.Itoa(cfg.Server.Port))
	slog.Info("ShareO server starting", "addr", addr, "mode", cfg.Server.Mode)
	slog.Info("MinIO bucket configured", "bucket", cfg.MinIO.Bucket)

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
	if pprofSrv != nil {
		if err := pprofSrv.Shutdown(ctx); err != nil {
			slog.Error("pprof shutdown failed", "err", err)
			if closeErr := pprofSrv.Close(); closeErr != nil {
				slog.Warn("pprof close failed", "err", closeErr)
			}
			failed = true
		}
	}
	sqlDB, err := repository.DB.DB()
	if err == nil {
		err = sqlDB.Close()
	}
	if err != nil {
		slog.Error("PostgreSQL close failed", "err", err)
		failed = true
	}
	if err := repository.RDB.Close(); err != nil {
		slog.Error("Redis close failed", "err", err)
		failed = true
	}
	slog.Info("server exited", "elapsed_ms", float64(time.Since(started))/float64(time.Millisecond))
	if failed {
		os.Exit(1)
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
