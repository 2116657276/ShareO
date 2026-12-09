package router

import (
	"context"
	"html/template"
	"io/fs"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	chimiddleware "github.com/go-chi/chi/v5/middleware"
	"github.com/zhoujianlin/ShareO/internal/handler"
	"github.com/zhoujianlin/ShareO/internal/middleware"
	"github.com/zhoujianlin/ShareO/internal/pkg/queue"
	"github.com/zhoujianlin/ShareO/internal/pkg/response"
	"github.com/zhoujianlin/ShareO/internal/repository"
	"github.com/zhoujianlin/ShareO/internal/service"
	"github.com/zhoujianlin/ShareO/internal/ws"
	"github.com/zhoujianlin/ShareO/web"
)

func SetupRouter(trustedOrigins ...string) chi.Router {
	router, _ := setup(context.Background(), "debug", nil, trustedOrigins)
	return router
}

func SetupRouterWithLifecycle(ctx context.Context, mode string, templates *template.Template, trustedOrigins ...string) (http.Handler, func()) {
	return setup(ctx, mode, templates, trustedOrigins)
}

func shouldLogAccess(mode string) bool {
	if v := strings.TrimSpace(os.Getenv("SHAREO_DISABLE_ACCESS_LOG")); v != "" {
		return !strings.EqualFold(v, "true") && v != "1"
	}
	return mode != "release"
}

func setup(ctx context.Context, mode string, templates *template.Template, trustedOrigins []string) (chi.Router, func()) {
	r := chi.NewRouter()
	if shouldLogAccess(mode) {
		r.Use(chimiddleware.Logger)
	}
	r.Use(chimiddleware.Recoverer)
	r.Use(dynamicResponse)
	r.Use(middleware.RequestBodyLimit(middleware.DefaultRequestBodyLimit, "/api/v1/upload"))
	if templates != nil {
		r.Use(handler.WithTemplates(templates))
	}
	r.NotFound(func(w http.ResponseWriter, req *http.Request) {
		if redirectTrailingSlash(r, w, req) {
			return
		}
		notFound(w, req)
	})
	r.MethodNotAllowed(notFound)
	var static http.HandlerFunc
	if subFS, err := fs.Sub(web.Assets, "static"); err == nil {
		static = embeddedStaticFiles(subFS)
	} else {
		static = staticFiles(http.Dir("web/static"))
	}
	r.Get("/static/*", static)
	r.Head("/static/*", static)
	r.Get("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		response.JSON(w, http.StatusOK, map[string]any{"status": "ok", "service": "ShareO"})
	})

	// WebSocket Hub — shared across chat, auth revocation, and admin actions.
	hub := ws.NewHub()

	authH := handler.NewAuthHandler(mode, hub)
	postH := handler.NewPostHandler()
	feedH := handler.NewFeedHandler()
	socialH := handler.NewSocialHandler()
	adminH := handler.NewAdminHandler(hub)
	userH := handler.NewUserHandler()
	notifH := handler.NewNotificationHandler()
	favoriteH := handler.NewFavoriteHandler()
	postRepo := repository.NewPostRepo()
	uploadH := handler.NewUploadHandler(postRepo, repository.NewUploadArtifactRepo())
	imageSearchH := handler.NewImageSearchHandler(postRepo)

	// Chat
	chatRepo := repository.NewChatRepo(repository.DB)
	presence := repository.NewRedisPresenceStore()
	aiBridge := service.NewAIBridge(queue.New(repository.RDB), chatRepo)
	bridgeCtx, stopBridge := context.WithCancel(ctx)
	var bridgeStopped <-chan struct{}
	if repository.DB != nil {
		bridgeStopped = aiBridge.Start(bridgeCtx)
	}
	chatSvc := service.NewChatService(chatRepo, presence, hub, aiBridge)
	chatH := handler.NewChatHandler(chatSvc, hub, trustedOrigins)
	internalH := handler.NewInternalHandler(postRepo, chatSvc)

	// === 首页：根据登录态分流 ===
	// 未登录 → 登录页(区分admin/user入口)
	// 已登录admin → /admin
	// 已登录user → /home
	r.Get("/", func(w http.ResponseWriter, req *http.Request) {
		claims, _, err := middleware.AuthenticateRequest(req, false)
		if err != nil {
			authH.LoginPage(w, req)
			return
		}
		if claims.Role == "admin" {
			http.Redirect(w, req, "/admin", http.StatusFound)
		} else {
			http.Redirect(w, req, "/home", http.StatusFound)
		}
	})

	// Rate limit auth endpoints: 10 requests per minute per authenticated user or peer IP
	authLimiter := middleware.RateLimit(10, 1*time.Minute)
	searchLimiter := middleware.RateLimit(30, 1*time.Minute)

	// === Public API ===
	{
		r.With(authLimiter).Post("/api/v1/auth/register", authH.Register)
		r.With(authLimiter).Post("/api/v1/auth/login", authH.Login)

		pub := r.With(middleware.OptionalAuth())
		{
			pub.Get("/api/v1/feed", feedH.GetFeed)
			pub.With(searchLimiter).Get("/api/v1/search", feedH.Search)
			pub.With(searchLimiter).Get("/api/v1/search/images", imageSearchH.Search)
			pub.Get("/api/v1/posts/{id}", postH.GetByID)
			pub.Post("/api/v1/posts/{id}/view", postH.RecordView)
			pub.Get("/api/v1/posts/{id}/comments", socialH.GetComments)
			pub.Get("/api/v1/users/{id}/following", socialH.GetFollowing)
			pub.Get("/api/v1/users/{id}/followers", socialH.GetFollowers)
			pub.Get("/api/v1/users/{id}/likes", socialH.GetUserLikes)
		}
	}

	// === Authenticated API ===
	authAPI := r.With(middleware.AuthRequired())
	{
		// Rate limit write operations
		postLimiter := middleware.RateLimit(30, 1*time.Minute)
		uploadLimiter := middleware.RateLimit(20, 1*time.Minute)
		chatMessageLimiter := middleware.RateLimit(30, 1*time.Minute)

		authAPI.Get("/api/v1/auth/me", authH.Me)
		authAPI.Get("/api/v1/feed/following", feedH.GetFollowingFeed)
		authAPI.Post("/api/v1/auth/logout", authH.Logout)
		authAPI.Put("/api/v1/auth/profile", authH.UpdateProfile)
		authAPI.Put("/api/v1/auth/password", authH.ChangePassword)
		authAPI.With(postLimiter).Post("/api/v1/posts", postH.Create)
		authAPI.Put("/api/v1/posts/{id}", postH.Update)
		authAPI.Delete("/api/v1/posts/{id}", postH.Delete)
		authAPI.Post("/api/v1/posts/{id}/like", socialH.ToggleLike)
		authAPI.Put("/api/v1/posts/{id}/favorite", favoriteH.Ensure)
		authAPI.Delete("/api/v1/posts/{id}/favorite", favoriteH.Remove)
		authAPI.Get("/api/v1/favorites", favoriteH.List)
		authAPI.Get("/api/v1/likes", socialH.GetLikes)
		authAPI.Post("/api/v1/posts/{id}/comments", socialH.CreateComment)
		authAPI.Post("/api/v1/comments/{cid}/like", socialH.ToggleCommentLike)
		authAPI.Delete("/api/v1/comments/{cid}", socialH.DeleteComment)
		authAPI.Post("/api/v1/users/{id}/follow", socialH.ToggleFollow)
		authAPI.Get("/api/v1/users/search", chatH.SearchUsers)
		authAPI.With(uploadLimiter).Post("/api/v1/upload", uploadH.UploadImage)

		// Notifications
		authAPI.Get("/api/v1/notifications", notifH.List)
		authAPI.Put("/api/v1/notifications/{id}/read", notifH.MarkRead)
		authAPI.Put("/api/v1/notifications/read-all", notifH.MarkAllRead)
		authAPI.Get("/api/v1/notifications/unread-count", notifH.UnreadCount)

		// Chat
		authAPI.Get("/api/v1/conversations", chatH.ListConversations)
		authAPI.Post("/api/v1/conversations", chatH.CreateConversation)
		authAPI.Get("/api/v1/conversations/{id}/messages", chatH.GetMessages)
		authAPI.With(chatMessageLimiter).Post("/api/v1/conversations/{id}/messages", chatH.SendMessage)
		authAPI.Put("/api/v1/conversations/{id}/read", chatH.MarkRead)
		authAPI.Get("/api/v1/conversations/unread-count", chatH.UnreadCount)
	}

	r.Get("/api/v1/images/*", uploadH.ServeImage)
	r.Head("/api/v1/images/*", uploadH.ServeImage)

	// === Admin API ===
	adminAPI := r.With(middleware.AuthRequired(), middleware.AdminRequired())
	{
		adminAPI.Get("/api/v1/admin/stats", adminH.GetStats)
		adminAPI.Get("/api/v1/admin/pending-posts", adminH.GetPendingPosts)
		adminAPI.Delete("/api/v1/admin/posts/{id}", adminH.DeletePost)
		adminAPI.Post("/api/v1/admin/posts/{id}/approve", adminH.ApprovePost)
		adminAPI.Post("/api/v1/admin/posts/{id}/reject", adminH.RejectPost)
		adminAPI.Get("/api/v1/admin/users", adminH.GetUsers)
		adminAPI.Put("/api/v1/admin/users/{id}/status", adminH.UpdateUserStatus)
		adminAPI.Get("/api/v1/admin/logs", adminH.GetLogs)
	}

	// === WebSocket (authenticated via Cookie/query, validated in handler) ===
	r.Get("/ws", chatH.ServeWS)

	// === Web Pages (Public) ===
	r.With(middleware.RedirectIfAuth()).Get("/login", authH.LoginPage)
	r.With(middleware.RedirectIfAuth()).Get("/register", authH.RegisterPage)
	r.With(authLimiter).Post("/login", authH.WebLogin)
	r.With(authLimiter).Post("/register", authH.WebRegister)

	// === Web Pages (Auth required) ===
	needLogin := r.With(middleware.AuthRequired())
	{
		needLogin.Get("/home", feedH.HomePage)
		needLogin.Get("/search/images", imageSearchH.ImageSearchPage)
		needLogin.Get("/post/{id}", postH.DetailPage)
		needLogin.Get("/post/create", postH.CreatePage)
		needLogin.Get("/post/{id}/edit", postH.EditPage)
		needLogin.Post("/post/create", postH.WebCreate)
		needLogin.Post("/post/{id}/edit", postH.WebUpdate)
		needLogin.Post("/post/{id}/comment", socialH.WebCreateComment)
		needLogin.Get("/user/{id}", userH.ProfilePage)
		needLogin.Get("/following", userH.FollowingPage)
		needLogin.Get("/settings", authH.SettingsPage)
		needLogin.Post("/settings", authH.WebSettings)
		needLogin.Post("/settings/password", authH.WebChangePassword)
		needLogin.Get("/notifications", notifH.NotificationsPage)
		needLogin.Get("/chat", chatH.ChatPage)
		needLogin.Post("/logout", authH.WebLogout)
	}

	// === Internal API (ai-service communication) ===
	internalAPI := r.With(middleware.InternalTokenAuth())
	{
		internalAPI.Get("/internal/health", internalH.HealthCheck)
		internalAPI.Get("/internal/posts/index-payloads", internalH.ListIndexPayloads)
		internalAPI.Get("/internal/posts/{id}/index-payload", internalH.IndexPayload)
		internalAPI.Get("/internal/posts/agent/search", internalH.SearchAgentPosts)
		internalAPI.Post("/internal/posts/agent/read", internalH.ReadAgentPosts)
		internalAPI.Get("/internal/bot/tasks/{message_id}", internalH.BotTask)
		internalAPI.Post("/internal/bot/reply", internalH.BotReply)
	}

	// === Admin Web Pages ===
	adminWeb := r.With(middleware.AuthRequired(), middleware.AdminRequired())
	{
		adminWeb.Get("/admin/", adminH.Dashboard)
		adminWeb.Get("/admin/review", adminH.Review)
		adminWeb.Get("/admin/users", adminH.UsersPage)
		adminWeb.Get("/admin/logs", adminH.LogsPage)
	}

	return r, func() {
		chatSvc.Close()
		hub.Stop()
		stopBridge()
		if bridgeStopped != nil {
			<-bridgeStopped
		}
	}
}
