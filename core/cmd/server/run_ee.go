//go:build ee

package main

import (
	"context"
	"crypto/tls"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/hibiken/asynq"
	"github.com/joho/godotenv"
	"github.com/redis/go-redis/v9"

	ee_auth "github.com/simonlewi/levelmix-enterprise/auth"
	"github.com/simonlewi/levelmix-enterprise/marketing"
	ee_payment "github.com/simonlewi/levelmix-enterprise/payment"
	payment_handlers "github.com/simonlewi/levelmix-enterprise/payment/handlers"
	ee_storage "github.com/simonlewi/levelmix-enterprise/storage"
	"github.com/simonlewi/levelmix/core/internal/audio"
	"github.com/simonlewi/levelmix/core/internal/credits"
	"github.com/simonlewi/levelmix/core/internal/handlers"
	"github.com/simonlewi/levelmix/core/internal/previews"
	"github.com/simonlewi/levelmix/pkg/email"
	"github.com/simonlewi/levelmix/pkg/storage"
)

func run() {
	_, b, _, _ := runtime.Caller(0)
	projectRoot := filepath.Join(filepath.Dir(b), "../../..")

	// Load environment variables. .env.dev wins when present so local
	// development targets the dev database instead of prod; the Docker image
	// carries neither file and falls through to the system environment.
	envPath := filepath.Join(projectRoot, ".env.dev")
	if _, err := os.Stat(envPath); err != nil {
		envPath = filepath.Join(projectRoot, ".env")
	}
	if _, err := os.Stat(envPath); err == nil {
		if err := godotenv.Load(envPath); err != nil {
			log.Printf("Error loading %s to server: %v", filepath.Base(envPath), err)
		} else {
			log.Printf("%s loaded successfully to server", filepath.Base(envPath))
		}
	} else {
		log.Println("No .env file found, using environment variables from system/Docker")
	}

	// Initialize storage
	factory := ee_storage.NewFactory()

	audioStorage, err := factory.CreateAudioStorage()
	if err != nil {
		log.Fatal("Failed to create audio storage:", err)
	}

	metadataStorage, err := factory.CreateMetadataStorage()
	if err != nil {
		log.Fatal("Failed to create metadata storage:", err)
	}

	var emailService email.EmailService

	// Check if we're in development or production
	if os.Getenv("EMAIL_SERVICE") == "mock" || os.Getenv("RESEND_API_KEY") == "" {
		log.Println("Using mock email service (emails will be logged)")
		emailService = email.NewMockEmailService()
	} else {
		emailService, err = email.NewResendService()
		if err != nil {
			log.Printf("Failed to initialize email service, falling back to mock: %v", err)
			emailService = email.NewMockEmailService()
		} else {
			log.Println("Email service initialized successfully")
		}
	}

	// Credits (CREDITS_ENABLED). nil keeps every credits code path off.
	var creditsService *credits.Service
	var creditStore *ee_storage.TursoStorage
	if os.Getenv("CREDITS_ENABLED") == "true" {
		if ts, ok := metadataStorage.(*ee_storage.TursoStorage); ok {
			creditStore = ts
			creditsService = credits.NewService(ts)
		} else {
			log.Println("Warning: CREDITS_ENABLED but metadataStorage is not *TursoStorage; credits stay off")
		}
	}

	// Initialize payment service
	// Note: metadataStorage is actually a *TursoStorage which implements PaymentStorage
	var paymentHandlers *payment_handlers.PaymentHandlers
	var packPricer handlers.PackPricer

	paymentConfig, err := ee_payment.LoadConfigFromEnv()
	if err != nil {
		log.Printf("Warning: Payment service not configured: %v", err)
		log.Println("Payment endpoints will not be available")
	} else {
		// metadataStorage is *TursoStorage which implements both MetadataStorage and PaymentStorage
		tursoStorage, ok := metadataStorage.(*ee_storage.TursoStorage)
		if !ok {
			log.Printf("Warning: metadataStorage is not *TursoStorage, cannot initialize payment service")
		} else {
			paymentService, err := ee_payment.NewPaymentService(paymentConfig, tursoStorage)
			if err != nil {
				log.Printf("Warning: Failed to initialize payment service: %v", err)
			} else {
				log.Printf("Payment service initialized successfully (Provider: %s)", paymentConfig.Provider)
				// Dedicated Asynq client for the payment/notification system.
				// Separate from the audio QueueManager but connects to the same Redis — standard Asynq pattern.
				notificationQueueClient := asynq.NewClient(asynq.RedisClientOpt{
					Addr:     os.Getenv("REDIS_URL"),
					Password: os.Getenv("REDIS_PASSWORD"),
				})
				defer notificationQueueClient.Close()
				paymentHandlers = payment_handlers.NewPaymentHandlers(paymentService, tursoStorage, emailService, notificationQueueClient)
				if creditsService != nil {
					paymentHandlers.EnableCredits(creditsService, tursoStorage)
					if p, ok := paymentService.(handlers.PackPricer); ok {
						packPricer = p
					}
					log.Println("Credits enabled")
				}
			}
		}
	}

	// Initialize queue
	qm := audio.NewQueueManager(os.Getenv("REDIS_URL"))
	defer qm.Shutdown()

	// Initialize handlers
	uploadHandler := handlers.NewUploadHandler(audioStorage, metadataStorage, qm, os.Getenv("REDIS_URL"))
	downloadHandler := handlers.NewDownloadHandler(audioStorage, metadataStorage)
	aboutHandler := handlers.NewAboutHandler()
	pricingHandler := handlers.NewPricingHandler()
	startHandler := handlers.NewStartHandler()
	howToUseHandler := handlers.NewHowToUseHandler()
	paymentSuccessHandler := handlers.NewPaymentSuccessHandler()
	dashboardHandler := handlers.NewDashboardHandler(metadataStorage)
	accountHandler := handlers.NewAccountHandler(metadataStorage, audioStorage)
	passwordRecoveryHandler := ee_auth.NewPasswordRecoveryHandler(metadataStorage, emailService)
	verificationHandler := ee_auth.NewVerificationHandler(metadataStorage)
	healthHandler := handlers.NewHealthHandler(metadataStorage, os.Getenv("REDIS_URL"))
	cookieHandler := handlers.NewCookieHandler(metadataStorage)
	// Previews (PREVIEW_ENABLED, needs CREDITS_ENABLED): uploads are processed unpaid
	// and charged at unlock.
	var previewManager *previews.Manager
	if os.Getenv("PREVIEW_ENABLED") == "true" {
		if creditsService == nil {
			log.Println("Warning: PREVIEW_ENABLED needs CREDITS_ENABLED; previews stay off")
		} else {
			previewManager = previews.NewManager(audioStorage, metadataStorage, creditStore, previewRedis())
			uploadHandler.EnablePreviews(previewManager)
			log.Println("Previews enabled")
		}
	}
	if creditsService != nil {
		uploadHandler.EnableCredits(creditsService, creditStore)
		dashboardHandler.EnableCredits(creditsService)
		pricingHandler.EnableCredits(creditsService, packPricer, metadataStorage)
		accountHandler.EnableCredits()
	}

	// Initialize auth
	authMiddleware := ee_auth.NewMiddleware(metadataStorage)
	authHandler := ee_auth.NewHandler(metadataStorage, authMiddleware, emailService)
	if previewManager != nil {
		authHandler.OnLogout(previewManager.DeletePending)
	}

	// Resend unsubscribe webhook — only wired when RESEND_WEBHOOK_SECRET is set.
	var resendWebhook *marketing.WebhookHandler
	if wh, err := marketing.NewWebhookHandler(metadataStorage); err != nil {
		log.Printf("Resend webhook disabled: %v", err)
	} else {
		resendWebhook = wh
	}

	// Set up graceful shutdown
	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)

	r := gin.Default()
	r.MaxMultipartMemory = 64 << 20 // 64 MB in-memory buffer

	// Configure trusted proxies based on environment
	configureTrustedProxies(r)

	// Load templates
	baseTemplate := filepath.Join(projectRoot, "core", "templates", "base.html")
	homeTemplate := filepath.Join(projectRoot, "core", "templates", "pages", "home.html")
	uploadTemplate := filepath.Join(projectRoot, "core", "templates", "pages", "upload.html")
	resultsTemplate := filepath.Join(projectRoot, "core", "templates", "pages", "results.html")
	previewTemplate := filepath.Join(projectRoot, "core", "templates", "pages", "preview.html")
	aboutTemplate := filepath.Join(projectRoot, "core", "templates", "pages", "about.html")
	pricingTemplate := filepath.Join(projectRoot, "core", "templates", "pages", "pricing.html")
	paymentSuccessTemplate := filepath.Join(projectRoot, "core", "templates", "pages", "payment-success.html")
	loginTemplate := filepath.Join(projectRoot, "core", "templates", "pages", "login.html")
	registerTemplate := filepath.Join(projectRoot, "core", "templates", "pages", "register.html")
	dashboardTemplate := filepath.Join(projectRoot, "core", "templates", "pages", "dashboard.html")
	deleteAccountTemplate := filepath.Join(projectRoot, "core", "templates", "pages", "delete-account.html")
	forgotPasswordTemplate := filepath.Join(projectRoot, "core", "templates", "pages", "forgot-password.html")
	resetPasswordTemplate := filepath.Join(projectRoot, "core", "templates", "pages", "reset-password.html")
	changeEmailTemplate := filepath.Join(projectRoot, "core", "templates", "pages", "change-email.html")
	changePasswordTemplate := filepath.Join(projectRoot, "core", "templates", "pages", "change-password.html")
	privacyPolicyTemplate := filepath.Join(projectRoot, "core", "templates", "pages", "privacy-policy.html")
	cookiePolicyTemplate := filepath.Join(projectRoot, "core", "templates", "pages", "cookie-policy.html")
	termsOfServiceTemplate := filepath.Join(projectRoot, "core", "templates", "pages", "terms-of-service.html")
	howToUseTemplate := filepath.Join(projectRoot, "core", "templates", "pages", "how-to-use.html")
	startTemplate := filepath.Join(projectRoot, "core", "templates", "pages", "start.html")
	verifyEmailTemplate := filepath.Join(projectRoot, "core", "templates", "pages", "verify-email.html")
	verifyEmailRejectTemplate := filepath.Join(projectRoot, "core", "templates", "pages", "verify-email-reject.html")
	verifyEmailRejectedTemplate := filepath.Join(projectRoot, "core", "templates", "pages", "verify-email-rejected.html")

	r.LoadHTMLFiles(
		baseTemplate,
		homeTemplate,
		uploadTemplate,
		resultsTemplate,
		previewTemplate,
		aboutTemplate,
		pricingTemplate,
		howToUseTemplate,
		paymentSuccessTemplate,
		loginTemplate,
		registerTemplate,
		dashboardTemplate,
		deleteAccountTemplate,
		forgotPasswordTemplate,
		resetPasswordTemplate,
		changeEmailTemplate,
		changePasswordTemplate,
		privacyPolicyTemplate,
		cookiePolicyTemplate,
		termsOfServiceTemplate,
		startTemplate,
		verifyEmailTemplate,
		verifyEmailRejectTemplate,
		verifyEmailRejectedTemplate,
	)

	// Static files
	r.Static("/static", filepath.Join(projectRoot, "core", "static"))

	// LLM SEO — serve llms.txt for AI crawlers (Perplexity, ChatGPT Browse, Claude web).
	// Public, no auth: same exposure as the static files above.
	r.GET("/llms.txt", func(c *gin.Context) {
		c.Header("Content-Type", "text/plain; charset=utf-8")
		c.File(filepath.Join(projectRoot, "core", "static", "llms.txt"))
	})

	// Health check - must be before any middleware for Docker/Traefik
	r.GET("/health", healthHandler.HealthCheck)

	// API endpoints without middleware
	r.POST("/login", authHandler.HandleLogin)
	r.POST("/register", authHandler.HandleRegister)
	r.POST("/forgot-password", passwordRecoveryHandler.HandleForgotPassword)
	r.POST("/reset-password", passwordRecoveryHandler.HandleResetPassword)
	r.POST("/verify-email/reject", verificationHandler.HandleReject)
	r.GET("/status/:id", uploadHandler.GetStatus)
	r.GET("/download/:id", authMiddleware.OptionalAuth(), downloadHandler.HandleDownload)

	// Public routes with template context
	// previewFlag lets templates swap their free-tier copy for preview copy.
	previewFlag := func(c *gin.Context) {
		if previewManager != nil {
			c.Set("PreviewEnabled", true)
		}
		c.Next()
	}

	public := r.Group("/")
	public.Use(handlers.TemplateContext(GitCommit), previewFlag)
	public.Use(authMiddleware.TemplateContext())
	{
		public.GET("/login", authHandler.ShowLogin)
		public.GET("/register", authHandler.ShowRegister)
		public.GET("/logout", authHandler.HandleLogout)
		public.GET("/forgot-password", passwordRecoveryHandler.ShowForgotPassword)
		public.GET("/reset-password", passwordRecoveryHandler.ShowResetPassword)
		public.GET("/verify-email", verificationHandler.ShowVerify)
		public.GET("/verify-email/reject", verificationHandler.ShowRejectConfirm)
		public.GET("/results/:id", downloadHandler.ShowResults)
		public.GET("/privacy", cookieHandler.ShowPrivacyPolicy)
		public.GET("/cookies", cookieHandler.ShowCookiePolicy)
		public.GET("/terms-of-service", cookieHandler.ShowTermsOfService)
		public.POST("/api/cookie-consent", cookieHandler.HandleCookieConsent)
	}

	// Public routes (no authentication required)
	publicOpen := r.Group("/")
	publicOpen.Use(handlers.TemplateContext(GitCommit), previewFlag)
	publicOpen.Use(authMiddleware.TemplateContext())
	{
		publicOpen.GET("/", pricingHandler.ShowHome)

		publicOpen.GET("/about", aboutHandler.ShowAbout)
		publicOpen.GET("/pricing", pricingHandler.ShowPricing)
		publicOpen.GET("/start", startHandler.ShowStart)
		publicOpen.GET("/payment/success", paymentSuccessHandler.ShowPaymentSuccess)
		publicOpen.GET("/how-to-use", howToUseHandler.ShowHowToUse)

	}

	// Protected routes requiring authentication
	protected := r.Group("/")
	protected.Use(handlers.TemplateContext(GitCommit), previewFlag)
	protected.Use(authMiddleware.TemplateContext())
	protected.Use(authMiddleware.RequireAuth())
	{
		// Upload routes - now require authentication
		protected.GET("/upload", func(c *gin.Context) {
			templateData := handlers.GetTemplateData(c, gin.H{
				"CurrentPage": "upload",
				"PageTitle":   "Upload",
			})

			if user, exists := c.Get("user"); exists {
				templateData["user"] = user
				if u, ok := user.(*storage.User); ok {
					uploadHandler.AddUploadPageCreditData(c, u, templateData)
				}
			}
			uploadHandler.AddRerunData(c, templateData)

			c.HTML(http.StatusOK, "upload.html", templateData)
		})
		protected.GET("/api/presigned-upload", uploadHandler.GetPresignedUploadURL)
		protected.POST("/api/confirm-upload", uploadHandler.ConfirmUpload)
		protected.POST("/upload", uploadHandler.HandleUpload)
		protected.POST("/cancel/:id", uploadHandler.CancelJob)
		protected.POST("/retry/:id", uploadHandler.RetryJob)
		if previewManager != nil {
			protected.GET("/preview/:id", uploadHandler.ShowPreview)
			protected.GET("/api/preview/:id/peaks", uploadHandler.PreviewPeaks)
			protected.GET("/api/preview/:id/clip/:which", uploadHandler.PreviewClip)
			protected.POST("/api/preview/:id/rerun", uploadHandler.RerunPreview)
			protected.POST("/api/preview/:id/unlock", uploadHandler.UnlockPreview)
		}

		protected.GET("/dashboard", dashboardHandler.ShowDashboard)
		protected.GET("/account/delete", accountHandler.ShowDeleteConfirmation)
		protected.POST("/account/delete", accountHandler.HandleDeleteAccount)
		protected.GET("/account/change-email", accountHandler.ShowChangeEmail)
		protected.POST("/account/change-email", accountHandler.HandleChangeEmail)
		protected.POST("/account/update-name", accountHandler.UpdateName)
		protected.POST("/account/marketing-consent", accountHandler.HandleMarketingConsent)
		protected.GET("/account/change-password", accountHandler.ShowChangePassword)
		protected.POST("/account/change-password", accountHandler.HandleChangePassword)
		protected.GET("/api/consent/:userID", cookieHandler.GetLatestConsent)
		protected.GET("/api/consent/:userID/history", cookieHandler.GetUserConsentHistory)
		protected.DELETE("/api/consent/:userID", cookieHandler.DeleteUserConsentData)

		// Payment endpoints (require authentication)
		if paymentHandlers != nil {
			protected.POST("/api/v1/payment/checkout", paymentHandlers.GinHandleCreateCheckoutSession)
			protected.GET("/api/v1/payment/subscription", paymentHandlers.GinHandleGetSubscriptionStatus)
			protected.POST("/api/v1/payment/portal", paymentHandlers.GinHandleCreatePortalSession)
			if os.Getenv("CREDITS_ENABLED") == "true" {
				protected.POST("/credits/checkout", paymentHandlers.GinHandleCreditsCheckout)
			}
		}
	}

	// Webhook endpoints (no authentication - verified by webhook signature)
	if resendWebhook != nil {
		r.POST("/webhooks/resend", gin.WrapF(resendWebhook.Handle))
	}
	if paymentHandlers != nil {
		r.POST("/api/v1/payment/webhook", paymentHandlers.GinHandleWebhook)
	} else {
		log.Println("WARNING: Payment handlers are nil - payment endpoints will not be available")
		log.Println("Check the payment service initialization logs above for errors")
	}

	// Start server
	port := os.Getenv("PORT")
	if port == "" {
		port = "8080"
	}

	srv := &http.Server{
		Addr:              ":" + port,
		Handler:           r,
		ReadTimeout:       15 * time.Minute, // Allow large file uploads
		WriteTimeout:      15 * time.Minute, // Allow large file downloads
		ReadHeaderTimeout: 30 * time.Second,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    1 << 20, // 1 MB
	}

	go func() {
		// Service connections
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatalf("listen: %s\n", err)
		}
	}()

	<-quit
	log.Println("Shutting down server...")

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := srv.Shutdown(ctx); err != nil {
		log.Fatal("Server forced to shutdown:", err)
	}

	log.Println("Server exiting")
}

// previewRedis is the Redis client previews use to stop a replaced job in the worker.
func previewRedis() *redis.Client {
	addr := os.Getenv("REDIS_URL")
	if addr == "" {
		return nil
	}
	return redis.NewClient(&redis.Options{Addr: addr, Password: os.Getenv("REDIS_PASSWORD")})
}

// configureTrustedProxies sets up proxy trust configuration based on environment
func configureTrustedProxies(r *gin.Engine) {
	trustedProxies := os.Getenv("TRUSTED_PROXIES")

	if trustedProxies == "" {
		// No proxies configured - direct deployment
		log.Println("No trusted proxies configured - disabling proxy trust")
		r.SetTrustedProxies(nil)
		return
	}

	// Parse comma-separated proxy IPs/CIDRs
	proxies := strings.Split(trustedProxies, ",")
	for i, proxy := range proxies {
		proxies[i] = strings.TrimSpace(proxy)
	}

	log.Printf("Configuring trusted proxies for Traefik: %v", proxies)
	if err := r.SetTrustedProxies(proxies); err != nil {
		log.Printf("Warning: Failed to set trusted proxies: %v", err)
		r.SetTrustedProxies(nil)
		return
	}

	r.ForwardedByClientIP = true

	//Configure additional middleware for Traefik headers
	r.Use(func(c *gin.Context) {
		if proto := c.GetHeader("X-Forwarded-Proto"); proto != "" {
			if proto == "https" {
				c.Request.TLS = &tls.ConnectionState{}
			}
		}

		c.Next()
	})
}
