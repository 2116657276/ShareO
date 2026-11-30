package router

import (
	"context"
	"net/http"
	"os"
	"time"

	"github.com/gin-contrib/gzip"
	"github.com/gin-gonic/gin"
	"github.com/zhoujianlin/ShareO/internal/handler"
	"github.com/zhoujianlin/ShareO/internal/middleware"
	"github.com/zhoujianlin/ShareO/internal/pkg/queue"
	"github.com/zhoujianlin/ShareO/internal/repository"
	"github.com/zhoujianlin/ShareO/internal/service"
	"github.com/zhoujianlin/ShareO/internal/ws"
)

func SetupRouter(trustedOrigins ...string) *gin.Engine {
	r, _ := SetupRouterWithLifecycle(context.Background(), trustedOrigins...)
	return r
}

func SetupRouterWithLifecycle(ctx context.Context, trustedOrigins ...string) (*gin.Engine, func()) {
	r := gin.New()
	if os.Getenv("SHAREO_DISABLE_ACCESS_LOG") != "true" {
		r.Use(gin.Logger())
	}
	r.Use(gin.Recovery())
	// The native runtime has no implicit reverse proxy. Do not trust
	// X-Forwarded-For from direct clients; deployments must opt in explicitly.
	_ = r.SetTrustedProxies(nil)

	r.Static("/static", "web/static") // 在 NoCache 之前挂载，静态资源可被浏览器缓存
	r.Use(middleware.NoCache())
	r.Use(gzip.Gzip(gzip.DefaultCompression)) // gzip压缩，大幅减少HTML/JSON/CSS传输
	r.Use(middleware.RequestBodyLimit(middleware.DefaultRequestBodyLimit, "/api/v1/upload"))

	// WebSocket Hub — shared across chat, auth revocation, and admin actions.
	hub := ws.NewHub()

	authH := handler.NewAuthHandler(hub)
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
	r.GET("/", func(c *gin.Context) {
		claims, _, err := middleware.AuthenticateRequest(c.Request, false)
		if err != nil {
			authH.LoginPage(c)
			return
		}
		if claims.Role == "admin" {
			c.Redirect(http.StatusFound, "/admin")
		} else {
			c.Redirect(http.StatusFound, "/home")
		}
	})

	// Rate limit auth endpoints: 10 requests per minute per authenticated user or peer IP
	authLimiter := middleware.RateLimit(10, 1*time.Minute)
	searchLimiter := middleware.RateLimit(30, 1*time.Minute)

	// === Public API ===
	api := r.Group("/api/v1")
	{
		api.POST("/auth/register", authLimiter, authH.Register)
		api.POST("/auth/login", authLimiter, authH.Login)

		pub := api.Group("")
		pub.Use(middleware.OptionalAuth())
		{
			pub.GET("/feed", feedH.GetFeed)
			pub.GET("/search", searchLimiter, feedH.Search)
			pub.GET("/search/images", searchLimiter, imageSearchH.Search)
			pub.GET("/posts/:id", postH.GetByID)
			pub.POST("/posts/:id/view", postH.RecordView)
			pub.GET("/posts/:id/comments", socialH.GetComments)
			pub.GET("/users/:id/following", socialH.GetFollowing)
			pub.GET("/users/:id/followers", socialH.GetFollowers)
			pub.GET("/users/:id/likes", socialH.GetUserLikes)
		}
	}

	// === Authenticated API ===
	authAPI := api.Group("")
	authAPI.Use(middleware.AuthRequired())
	{
		// Rate limit write operations
		postLimiter := middleware.RateLimit(30, 1*time.Minute)
		uploadLimiter := middleware.RateLimit(20, 1*time.Minute)
		chatMessageLimiter := middleware.RateLimit(30, 1*time.Minute)

		authAPI.GET("/auth/me", authH.Me)
		authAPI.GET("/feed/following", feedH.GetFollowingFeed)
		authAPI.POST("/auth/logout", authH.Logout)
		authAPI.PUT("/auth/profile", authH.UpdateProfile)
		authAPI.PUT("/auth/password", authH.ChangePassword)
		authAPI.POST("/posts", postLimiter, postH.Create)
		authAPI.PUT("/posts/:id", postH.Update)
		authAPI.DELETE("/posts/:id", postH.Delete)
		authAPI.POST("/posts/:id/like", socialH.ToggleLike)
		authAPI.PUT("/posts/:id/favorite", favoriteH.Ensure)
		authAPI.DELETE("/posts/:id/favorite", favoriteH.Remove)
		authAPI.GET("/favorites", favoriteH.List)
		authAPI.GET("/likes", socialH.GetLikes)
		authAPI.POST("/posts/:id/comments", socialH.CreateComment)
		authAPI.POST("/comments/:cid/like", socialH.ToggleCommentLike)
		authAPI.DELETE("/comments/:cid", socialH.DeleteComment)
		authAPI.POST("/users/:id/follow", socialH.ToggleFollow)
		authAPI.GET("/users/search", chatH.SearchUsers)
		authAPI.POST("/upload", uploadLimiter, uploadH.UploadImage)

		// Notifications
		authAPI.GET("/notifications", notifH.List)
		authAPI.PUT("/notifications/:id/read", notifH.MarkRead)
		authAPI.PUT("/notifications/read-all", notifH.MarkAllRead)
		authAPI.GET("/notifications/unread-count", notifH.UnreadCount)

		// Chat
		authAPI.GET("/conversations", chatH.ListConversations)
		authAPI.POST("/conversations", chatH.CreateConversation)
		authAPI.GET("/conversations/:id/messages", chatH.GetMessages)
		authAPI.POST("/conversations/:id/messages", chatMessageLimiter, chatH.SendMessage)
		authAPI.PUT("/conversations/:id/read", chatH.MarkRead)
		authAPI.GET("/conversations/unread-count", chatH.UnreadCount)
	}

	api.GET("/images/*objectName", uploadH.ServeImage)
	api.HEAD("/images/*objectName", uploadH.ServeImage)

	// === Admin API ===
	adminAPI := api.Group("/admin")
	adminAPI.Use(middleware.AuthRequired(), middleware.AdminRequired())
	{
		adminAPI.GET("/stats", adminH.GetStats)
		adminAPI.GET("/pending-posts", adminH.GetPendingPosts)
		adminAPI.DELETE("/posts/:id", adminH.DeletePost)
		adminAPI.POST("/posts/:id/approve", adminH.ApprovePost)
		adminAPI.POST("/posts/:id/reject", adminH.RejectPost)
		adminAPI.GET("/users", adminH.GetUsers)
		adminAPI.PUT("/users/:id/status", adminH.UpdateUserStatus)
		adminAPI.GET("/logs", adminH.GetLogs)
	}

	// === WebSocket (authenticated via Cookie/query, validated in handler) ===
	r.GET("/ws", chatH.ServeWS)

	// === Web Pages (Public) ===
	r.GET("/login", middleware.RedirectIfAuth(), authH.LoginPage)
	r.GET("/register", middleware.RedirectIfAuth(), authH.RegisterPage)
	r.POST("/login", authLimiter, authH.WebLogin)
	r.POST("/register", authLimiter, authH.WebRegister)

	// === Web Pages (Auth required) ===
	needLogin := r.Group("")
	needLogin.Use(middleware.AuthRequired())
	{
		needLogin.GET("/home", feedH.HomePage)
		needLogin.GET("/search/images", imageSearchH.ImageSearchPage)
		needLogin.GET("/post/:id", postH.DetailPage)
		needLogin.GET("/post/create", postH.CreatePage)
		needLogin.GET("/post/:id/edit", postH.EditPage)
		needLogin.POST("/post/create", postH.WebCreate)
		needLogin.POST("/post/:id/edit", postH.WebUpdate)
		needLogin.POST("/post/:id/comment", socialH.WebCreateComment)
		needLogin.GET("/user/:id", userH.ProfilePage)
		needLogin.GET("/following", userH.FollowingPage)
		needLogin.GET("/settings", authH.SettingsPage)
		needLogin.POST("/settings", authH.WebSettings)
		needLogin.POST("/settings/password", authH.WebChangePassword)
		needLogin.GET("/notifications", notifH.NotificationsPage)
		needLogin.GET("/chat", chatH.ChatPage)
		needLogin.POST("/logout", authH.WebLogout)
	}

	// === Internal API (ai-service communication) ===
	internalAPI := r.Group("/internal")
	internalAPI.Use(middleware.InternalTokenAuth())
	{
		internalAPI.GET("/health", internalH.HealthCheck)
		internalAPI.GET("/posts/index-payloads", internalH.ListIndexPayloads)
		internalAPI.GET("/posts/:id/index-payload", internalH.IndexPayload)
		internalAPI.GET("/posts/agent/search", internalH.SearchAgentPosts)
		internalAPI.POST("/posts/agent/read", internalH.ReadAgentPosts)
		internalAPI.GET("/bot/tasks/:message_id", internalH.BotTask)
		internalAPI.POST("/bot/reply", internalH.BotReply)
	}

	// === Admin Web Pages ===
	adminWeb := r.Group("/admin")
	adminWeb.Use(middleware.AuthRequired(), middleware.AdminRequired())
	{
		adminWeb.GET("/", adminH.Dashboard)
		adminWeb.GET("/review", adminH.Review)
		adminWeb.GET("/users", adminH.UsersPage)
		adminWeb.GET("/logs", adminH.LogsPage)
	}

	return r, func() {
		hub.Stop()
		stopBridge()
		if bridgeStopped != nil {
			<-bridgeStopped
		}
	}
}
