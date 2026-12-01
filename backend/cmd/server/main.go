package main

import (
	"context"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	chimiddleware "github.com/go-chi/chi/v5/middleware"
	"github.com/go-chi/cors"
	"github.com/go-webauthn/webauthn/protocol"
	webauthnlib "github.com/go-webauthn/webauthn/webauthn"
	"golang.org/x/net/publicsuffix"

	"github.com/ziyangli/fsrs/backend/internal/bootstrap"
	"github.com/ziyangli/fsrs/backend/internal/handler"
	"github.com/ziyangli/fsrs/backend/internal/middleware"
	"github.com/ziyangli/fsrs/backend/internal/repository"
	"github.com/ziyangli/fsrs/backend/internal/service"
)

const (
	defaultDevelopmentJWTSecret = "dev-secret-change-in-production"
	minJWTSecretBytes           = 32
	authIPScope                 = "auth_ip"
	authIPLimit                 = 20
	authIPWindow                = 5 * time.Minute
	authIPBlockDuration         = 15 * time.Minute
	readHeaderTimeout           = 5 * time.Second
	readTimeout                 = 15 * time.Second
	writeTimeout                = 30 * time.Second
	idleTimeout                 = 60 * time.Second
)

func main() {
	ctx := context.Background()
	environment := getEnv("ENV", "development")

	// Load config from environment
	databaseURL := getEnv("DATABASE_URL", "postgres://fsrs:fsrs@localhost:5432/fsrs?sslmode=disable")
	jwtSecret := os.Getenv("JWT_SECRET")
	if jwtSecret == "" {
		// Only allow empty JWT_SECRET in development
		if environment == "production" {
			log.Fatal("JWT_SECRET environment variable is required in production")
		}
		jwtSecret = defaultDevelopmentJWTSecret
		log.Println("WARNING: Using default JWT secret. Set JWT_SECRET in production!")
	}
	if err := validateJWTSecret(environment, jwtSecret); err != nil {
		log.Fatalf("Invalid JWT_SECRET: %v", err)
	}
	port := getEnv("PORT", "8080")
	secureCookies := os.Getenv("SECURE_COOKIES") == "true"
	if environment == "production" && !secureCookies {
		log.Fatal("SECURE_COOKIES must be true in production; enable HTTPS at the proxy before starting the server")
	}
	allowedOrigins, err := getAllowedOrigins(environment)
	if err != nil {
		log.Fatalf("Invalid CORS_ORIGINS: %v", err)
	}

	// Connect to database
	db, err := repository.NewDB(ctx, databaseURL)
	if err != nil {
		log.Fatalf("Failed to connect to database: %v", err)
	}
	defer db.Close()

	// Run migrations
	if err := bootstrap.RunMigrations(ctx, db); err != nil {
		log.Fatalf("Failed to run migrations: %v", err)
	}

	// Initialize repositories
	userRepo := repository.NewUserRepository(db)
	authEmailTokenRepo := repository.NewAuthEmailTokenRepository(db)
	authThrottleRepo := repository.NewAuthThrottleRepository(db)
	passkeyRepo := repository.NewPasskeyRepository(db)
	deckRepo := repository.NewDeckRepository(db)
	cardRepo := repository.NewCardRepository(db)
	tagRepo := repository.NewTagRepository(db)

	// Initialize services
	fsrsService := service.NewFSRSService()

	// Initialize handlers
	appBaseURL, err := getAppBaseURL(environment)
	if err != nil {
		log.Fatalf("Invalid APP_BASE_URL: %v", err)
	}
	webAuthnRPID, err := getWebAuthnRPID(appBaseURL)
	if err != nil {
		log.Fatalf("Invalid WEBAUTHN_RP_ID: %v", err)
	}
	webAuthn, err := webauthnlib.New(&webauthnlib.Config{
		RPDisplayName: "FSRS",
		RPID:          webAuthnRPID,
		RPOrigins:     []string{appBaseURL},
	})
	if err != nil {
		log.Fatalf("Invalid WebAuthn configuration: %v", err)
	}
	authEmailSender, err := newAuthEmailSender(environment)
	if err != nil {
		log.Fatalf("Invalid email sender configuration: %v", err)
	}

	authHandler := handler.NewAuthHandler(userRepo, authEmailTokenRepo, authEmailSender, jwtSecret, secureCookies, appBaseURL)
	authHandler.SetAuthThrottle(authThrottleRepo)
	authHandler.SetPasskeys(passkeyRepo, webAuthn, webAuthnRPID)
	deckHandler := handler.NewDeckHandler(deckRepo, cardRepo)
	cardHandler := handler.NewCardHandler(cardRepo, deckRepo, tagRepo)
	studyHandler := handler.NewStudyHandler(cardRepo, deckRepo, fsrsService)
	tagHandler := handler.NewTagHandler(tagRepo, deckRepo, cardRepo)

	// Initialize middleware
	authMiddleware := middleware.NewAuthMiddleware(jwtSecret, userRepo)
	authMiddleware.SetAcceptLegacyCookie(!secureCookies)
	browserTrustMiddleware := middleware.NewBrowserTrustMiddleware(allowedOrigins)
	authRateLimiter := middleware.NewAuthRateLimitMiddleware(
		authThrottleRepo,
		authIPScope,
		authIPLimit,
		authIPWindow,
		authIPBlockDuration,
	)
	authRateLimiter.SetTrustProxy(os.Getenv("TRUST_PROXY_HEADERS") == "true")

	// Setup router
	r := chi.NewRouter()

	// Global middleware
	r.Use(chimiddleware.Logger)
	r.Use(chimiddleware.Recoverer)
	r.Use(cors.Handler(cors.Options{
		AllowedOrigins:   allowedOrigins,
		AllowedMethods:   []string{"GET", "POST", "PUT", "DELETE", "OPTIONS"},
		AllowedHeaders:   []string{"Accept", "Authorization", "Content-Type", "X-Passkey-Ceremony"},
		AllowCredentials: true,
		MaxAge:           300,
	}))
	r.Use(browserTrustMiddleware.Handler)

	// Public routes with rate limiting
	r.Group(func(r chi.Router) {
		r.Use(authRateLimiter.Handler)
		r.Post("/api/auth/register", authHandler.Register)
		r.Post("/api/auth/login", authHandler.Login)
		r.Post("/api/auth/passkeys/login/options", authHandler.BeginPasskeyLogin)
		r.Post("/api/auth/passkeys/login/verify", authHandler.FinishPasskeyLogin)
		r.Post("/api/auth/verify-email/resend", authHandler.ResendVerificationEmail)
		r.Post("/api/auth/verify-email/confirm", authHandler.ConfirmEmailVerification)
		r.Post("/api/auth/password-reset/request", authHandler.RequestPasswordReset)
		r.Post("/api/auth/password-reset/confirm", authHandler.ConfirmPasswordReset)
	})

	// Protected routes
	r.Group(func(r chi.Router) {
		r.Use(authMiddleware.Handler)

		// Auth
		r.Post("/api/auth/logout", authHandler.Logout)
		r.Get("/api/auth/me", authHandler.Me)
		r.Get("/api/auth/passkeys", authHandler.ListPasskeys)
		r.Post("/api/auth/passkeys/register/options", authHandler.BeginPasskeyRegistration)
		r.Post("/api/auth/passkeys/register/verify", authHandler.FinishPasskeyRegistration)
		r.Delete("/api/auth/passkeys/{id}", authHandler.DeletePasskey)

		// Decks
		r.Get("/api/decks", deckHandler.List)
		r.Post("/api/decks", deckHandler.Create)
		r.Post("/api/decks/import", deckHandler.Import)
		r.Get("/api/decks/{id}", deckHandler.Get)
		r.Put("/api/decks/{id}", deckHandler.Update)
		r.Delete("/api/decks/{id}", deckHandler.Delete)
		r.Get("/api/decks/{id}/stats", deckHandler.Stats)
		r.Get("/api/decks/{id}/export", deckHandler.Export)

		// Cards
		r.Get("/api/decks/{id}/cards", cardHandler.ListByDeck)
		r.Post("/api/decks/{id}/cards", cardHandler.Create)
		r.Get("/api/cards/{id}", cardHandler.Get)
		r.Put("/api/cards/{id}", cardHandler.Update)
		r.Delete("/api/cards/{id}", cardHandler.Delete)

		// Tags
		r.Get("/api/decks/{deckId}/tags", tagHandler.ListByDeck)
		r.Post("/api/decks/{deckId}/tags", tagHandler.Create)
		r.Delete("/api/tags/{tagId}", tagHandler.Delete)
		r.Put("/api/cards/{cardId}/tags", tagHandler.SetCardTags)

		// Study
		r.Get("/api/study/stats", studyHandler.GetStats)
		r.Get("/api/study/schedule", studyHandler.GetSchedule)
		r.Get("/api/study/{deckId}/session", studyHandler.GetSession)
		r.Get("/api/study/{deckId}", studyHandler.GetDueCards)
		r.Post("/api/study/{cardId}/review", studyHandler.Review)
	})

	server := newHTTPServer(":"+port, r)

	log.Printf("Server starting on port %s", port)
	if err := server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		log.Fatalf("Server failed: %v", err)
	}
}

func getEnv(key, fallback string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return fallback
}

func getAllowedOrigins(environment string) ([]string, error) {
	origins := os.Getenv("CORS_ORIGINS")
	if origins == "" {
		if environment == "production" {
			origins = "https://fsrs.ziyang.li"
		} else {
			origins = "http://localhost:5173,http://localhost:3000"
		}
	}

	return parseAllowedOrigins(origins)
}

func getAppBaseURL(environment string) (string, error) {
	appBaseURL := os.Getenv("APP_BASE_URL")
	if appBaseURL == "" {
		if environment == "production" {
			appBaseURL = "https://fsrs.ziyang.li"
		} else {
			appBaseURL = "http://localhost:5173"
		}
	}

	normalized, err := normalizeOrigin(appBaseURL)
	if err != nil {
		return "", err
	}

	return normalized, nil
}

func getWebAuthnRPID(appBaseURL string) (string, error) {
	parsed, err := url.Parse(appBaseURL)
	if err != nil || parsed.Hostname() == "" {
		return "", fmt.Errorf("could not derive RP ID from APP_BASE_URL %q", appBaseURL)
	}

	originHost, err := normalizeWebAuthnRPID(parsed.Hostname())
	if err != nil {
		return "", fmt.Errorf("could not derive RP ID from APP_BASE_URL %q: %w", appBaseURL, err)
	}

	if value := strings.TrimSpace(os.Getenv("WEBAUTHN_RP_ID")); value != "" {
		rpid, err := normalizeWebAuthnRPID(value)
		if err != nil {
			return "", err
		}
		if !isWebAuthnRPIDAllowedForHost(rpid, originHost) {
			return "", fmt.Errorf("RP ID %q must be %q or a parent domain of APP_BASE_URL host %q", rpid, originHost, originHost)
		}
		return rpid, nil
	}

	return originHost, nil
}

func normalizeWebAuthnRPID(value string) (string, error) {
	rpid := strings.ToLower(strings.TrimSpace(value))
	if rpid == "" {
		return "", fmt.Errorf("RP ID is required")
	}
	if net.ParseIP(rpid) != nil {
		if err := protocol.ValidateRPID(rpid); err != nil {
			return "", fmt.Errorf("RP ID %q must be a valid WebAuthn relying party ID: %w", value, err)
		}
		return rpid, nil
	}
	if strings.Contains(rpid, "://") || strings.ContainsAny(rpid, "/?#@\\") {
		return "", fmt.Errorf("RP ID %q must be a hostname, not a URL", value)
	}
	if strings.Contains(rpid, ":") {
		return "", fmt.Errorf("RP ID %q must not include a port", value)
	}
	if strings.Contains(rpid, "*") {
		return "", fmt.Errorf("RP ID %q must not include wildcards", value)
	}
	if len(rpid) > 253 || strings.HasPrefix(rpid, ".") || strings.HasSuffix(rpid, ".") || strings.Contains(rpid, "..") {
		return "", fmt.Errorf("RP ID %q must be a valid hostname", value)
	}
	for _, label := range strings.Split(rpid, ".") {
		if len(label) == 0 || len(label) > 63 || strings.HasPrefix(label, "-") || strings.HasSuffix(label, "-") {
			return "", fmt.Errorf("RP ID %q must be a valid hostname", value)
		}
		for _, ch := range label {
			if (ch >= 'a' && ch <= 'z') || (ch >= '0' && ch <= '9') || ch == '-' {
				continue
			}
			return "", fmt.Errorf("RP ID %q must contain only DNS hostname characters", value)
		}
	}
	if err := protocol.ValidateRPID(rpid); err != nil {
		return "", fmt.Errorf("RP ID %q must be a valid WebAuthn relying party ID: %w", value, err)
	}
	if err := validateWebAuthnRegistrableRPID(rpid); err != nil {
		return "", err
	}

	return rpid, nil
}

func isWebAuthnRPIDAllowedForHost(rpid, host string) bool {
	if net.ParseIP(host) != nil || net.ParseIP(rpid) != nil {
		return host == rpid
	}

	return host == rpid || strings.HasSuffix(host, "."+rpid)
}

func validateWebAuthnRegistrableRPID(rpid string) error {
	if rpid == "localhost" || net.ParseIP(rpid) != nil {
		return nil
	}

	if _, err := publicsuffix.EffectiveTLDPlusOne(rpid); err != nil {
		return fmt.Errorf("RP ID %q must not be a public suffix", rpid)
	}

	return nil
}

func newAuthEmailSender(environment string) (interface {
	SendVerificationEmail(ctx context.Context, email, verificationURL string) error
	SendPasswordResetEmail(ctx context.Context, email, resetURL string) error
	CheckConfig() error
}, error) {
	smtpHost := strings.TrimSpace(os.Getenv("SMTP_HOST"))
	if smtpHost == "" {
		if environment == "production" {
			log.Println("WARNING: SMTP is not configured in production. Email verification and password reset endpoints will return 503 until SMTP_* secrets are added.")
			return handler.NewUnavailableAuthEmailSender(handler.ErrEmailSenderNotConfigured), nil
		}

		log.Println("WARNING: SMTP is not configured. Auth email links will be logged locally.")
		return handler.NewLogAuthEmailSender(log.Default()), nil
	}

	smtpPort := 587
	if value := strings.TrimSpace(os.Getenv("SMTP_PORT")); value != "" {
		parsed, err := strconv.Atoi(value)
		if err != nil {
			return nil, fmt.Errorf("invalid SMTP_PORT %q", value)
		}
		smtpPort = parsed
	}

	sender, err := handler.NewSMTPAuthEmailSender(
		smtpHost,
		smtpPort,
		os.Getenv("SMTP_USERNAME"),
		os.Getenv("SMTP_PASSWORD"),
		os.Getenv("SMTP_FROM"),
	)
	if err != nil {
		return nil, err
	}

	return sender, nil
}

func parseAllowedOrigins(value string) ([]string, error) {
	parts := strings.Split(value, ",")
	result := make([]string, 0, len(parts))
	seen := make(map[string]struct{}, len(parts))

	for _, part := range parts {
		trimmed := strings.TrimSpace(part)
		if trimmed == "" {
			continue
		}
		if strings.Contains(trimmed, "*") {
			return nil, fmt.Errorf("wildcard origins are not allowed when credentials are enabled")
		}

		normalized, err := normalizeOrigin(trimmed)
		if err != nil {
			return nil, err
		}

		if _, ok := seen[normalized]; ok {
			continue
		}
		seen[normalized] = struct{}{}
		result = append(result, normalized)
	}

	if len(result) == 0 {
		return nil, fmt.Errorf("at least one allowed origin is required")
	}

	return result, nil
}

func normalizeOrigin(origin string) (string, error) {
	parsed, err := url.Parse(strings.TrimSpace(origin))
	if err != nil || !parsed.IsAbs() || parsed.Host == "" || parsed.User != nil {
		return "", fmt.Errorf("origin %q must be an absolute http or https URL", origin)
	}
	if parsed.Path != "" && parsed.Path != "/" {
		return "", fmt.Errorf("origin %q must not include a path", origin)
	}
	if parsed.RawQuery != "" || parsed.Fragment != "" {
		return "", fmt.Errorf("origin %q must not include a query string or fragment", origin)
	}

	scheme := strings.ToLower(parsed.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", fmt.Errorf("origin %q must use http or https", origin)
	}

	rawHost := parsed.Host
	host := strings.ToLower(parsed.Hostname())
	if host == "" {
		return "", fmt.Errorf("origin %q must include a host", origin)
	}
	port := parsed.Port()
	if port == "" && rawHost != parsed.Hostname() && !(strings.HasPrefix(rawHost, "[") && strings.HasSuffix(rawHost, "]")) {
		return "", fmt.Errorf("origin %q must include a valid port", origin)
	}
	if (scheme == "http" && port == "80") || (scheme == "https" && port == "443") {
		port = ""
	}
	if port != "" {
		host = net.JoinHostPort(host, port)
	} else if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}

	return scheme + "://" + host, nil
}

func validateJWTSecret(environment, jwtSecret string) error {
	if environment != "production" {
		return nil
	}
	jwtSecret = strings.TrimSpace(jwtSecret)
	if jwtSecret == defaultDevelopmentJWTSecret {
		return fmt.Errorf("development default value is not allowed in production")
	}
	lowerSecret := strings.ToLower(jwtSecret)
	for _, marker := range []string{"change-this", "change_this", "replace-with", "placeholder", "example"} {
		if strings.Contains(lowerSecret, marker) {
			return fmt.Errorf("placeholder value is not allowed in production")
		}
	}
	if len(jwtSecret) < minJWTSecretBytes {
		return fmt.Errorf("must be at least %d bytes in production", minJWTSecretBytes)
	}
	return nil
}

func newHTTPServer(addr string, handler http.Handler) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           handler,
		ReadHeaderTimeout: readHeaderTimeout,
		ReadTimeout:       readTimeout,
		WriteTimeout:      writeTimeout,
		IdleTimeout:       idleTimeout,
	}
}
