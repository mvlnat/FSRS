//go:build integration
// +build integration

package handler_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-webauthn/webauthn/webauthn"
	"github.com/google/uuid"

	"github.com/ziyangli/fsrs/backend/internal/bootstrap"
	"github.com/ziyangli/fsrs/backend/internal/handler"
	"github.com/ziyangli/fsrs/backend/internal/middleware"
	"github.com/ziyangli/fsrs/backend/internal/repository"
	"github.com/ziyangli/fsrs/backend/internal/service"
)

// Integration tests require a running PostgreSQL database
// Run with: go test -tags=integration ./internal/handler/...

var (
	testDB              *repository.DB
	testRouter          *chi.Mux
	testAuthEmailSender *fakeIntegrationAuthEmailSender
	testJWTSecret       = "test-jwt-secret-for-integration"
)

type fakeIntegrationAuthEmailSender struct {
	verificationURLs map[string]string
	resetURLs        map[string]string
}

func newFakeIntegrationAuthEmailSender() *fakeIntegrationAuthEmailSender {
	return &fakeIntegrationAuthEmailSender{
		verificationURLs: make(map[string]string),
		resetURLs:        make(map[string]string),
	}
}

func (s *fakeIntegrationAuthEmailSender) SendVerificationEmail(_ context.Context, email, verificationURL string) error {
	s.verificationURLs[email] = verificationURL
	return nil
}

func (s *fakeIntegrationAuthEmailSender) SendPasswordResetEmail(_ context.Context, email, resetURL string) error {
	s.resetURLs[email] = resetURL
	return nil
}

func (s *fakeIntegrationAuthEmailSender) CheckConfig() error {
	return nil
}

func (s *fakeIntegrationAuthEmailSender) mustVerificationToken(t *testing.T, email string) string {
	t.Helper()
	return mustExtractTokenFromURL(t, s.verificationURLs[email])
}

func (s *fakeIntegrationAuthEmailSender) mustResetToken(t *testing.T, email string) string {
	t.Helper()
	return mustExtractTokenFromURL(t, s.resetURLs[email])
}

func mustExtractTokenFromURL(t *testing.T, rawURL string) string {
	t.Helper()
	if rawURL == "" {
		t.Fatal("expected email URL to be recorded")
	}

	parsed, err := url.Parse(rawURL)
	if err != nil {
		t.Fatalf("parse URL: %v", err)
	}

	token := parsed.Query().Get("token")
	if token == "" {
		t.Fatalf("expected token in URL %q", rawURL)
	}

	return token
}

func TestMain(m *testing.M) {
	ctx := context.Background()

	// Get database URL from environment or use default test DB
	dbURL := os.Getenv("TEST_DATABASE_URL")
	if dbURL == "" {
		dbURL = "postgres://fsrs:fsrs@localhost:5432/fsrs_test?sslmode=disable"
	}

	var err error
	testDB, err = repository.NewDB(ctx, dbURL)
	if err != nil {
		panic("failed to connect to test database: " + err.Error())
	}
	defer testDB.Close()

	// Setup schema
	if err := setupTestSchema(ctx); err != nil {
		panic("failed to setup test schema: " + err.Error())
	}

	// Setup router
	testAuthEmailSender = newFakeIntegrationAuthEmailSender()
	testRouter = setupTestRouter()

	// Run tests
	code := m.Run()

	// Cleanup
	cleanupTestDB(ctx)

	os.Exit(code)
}

func setupTestSchema(ctx context.Context) error {
	if _, err := testDB.Pool.Exec(ctx, `
		DROP TABLE IF EXISTS webauthn_sessions;
		DROP TABLE IF EXISTS webauthn_credentials;
		DROP TABLE IF EXISTS webauthn_users;
		DROP TABLE IF EXISTS auth_throttles CASCADE;
		DROP TABLE IF EXISTS auth_email_tokens CASCADE;
		DROP TABLE IF EXISTS reviews CASCADE;
		DROP TABLE IF EXISTS card_states CASCADE;
		DROP TABLE IF EXISTS card_tags CASCADE;
		DROP TABLE IF EXISTS tags CASCADE;
		DROP TABLE IF EXISTS cards CASCADE;
		DROP TABLE IF EXISTS decks CASCADE;
		DROP TABLE IF EXISTS users CASCADE;
		DROP TABLE IF EXISTS schema_migrations CASCADE;
	`); err != nil {
		return err
	}

	return bootstrap.RunMigrations(ctx, testDB)
}

func cleanupTestDB(ctx context.Context) {
	testDB.Pool.Exec(ctx, `
		DROP TABLE IF EXISTS webauthn_sessions;
		DROP TABLE IF EXISTS webauthn_credentials;
		DROP TABLE IF EXISTS webauthn_users;
		DROP TABLE IF EXISTS auth_throttles CASCADE;
		DROP TABLE IF EXISTS auth_email_tokens CASCADE;
		DROP TABLE IF EXISTS reviews CASCADE;
		DROP TABLE IF EXISTS card_states CASCADE;
		DROP TABLE IF EXISTS card_tags CASCADE;
		DROP TABLE IF EXISTS tags CASCADE;
		DROP TABLE IF EXISTS cards CASCADE;
		DROP TABLE IF EXISTS decks CASCADE;
		DROP TABLE IF EXISTS users CASCADE;
		DROP TABLE IF EXISTS schema_migrations CASCADE;
	`)
}

func setupTestRouter() *chi.Mux {
	userRepo := repository.NewUserRepository(testDB)
	authEmailTokenRepo := repository.NewAuthEmailTokenRepository(testDB)
	authThrottleRepo := repository.NewAuthThrottleRepository(testDB)
	deckRepo := repository.NewDeckRepository(testDB)
	cardRepo := repository.NewCardRepository(testDB)
	tagRepo := repository.NewTagRepository(testDB)
	fsrsService := service.NewFSRSService()

	authHandler := handler.NewAuthHandler(
		userRepo,
		authEmailTokenRepo,
		testAuthEmailSender,
		testJWTSecret,
		false,
		"http://localhost:5173",
	)
	authHandler.SetAuthThrottle(authThrottleRepo)
	deckHandler := handler.NewDeckHandler(deckRepo, cardRepo)
	cardHandler := handler.NewCardHandler(cardRepo, deckRepo, tagRepo)
	studyHandler := handler.NewStudyHandler(cardRepo, deckRepo, fsrsService)
	tagHandler := handler.NewTagHandler(tagRepo, deckRepo, cardRepo)

	authMiddleware := middleware.NewAuthMiddleware(testJWTSecret, userRepo)
	authRateLimiter := middleware.NewAuthRateLimitMiddleware(
		authThrottleRepo,
		"auth_ip_integration_test",
		1000,
		time.Minute,
		time.Minute,
	)

	r := chi.NewRouter()

	// Public routes
	r.Group(func(r chi.Router) {
		r.Use(authRateLimiter.Handler)
		r.Post("/api/auth/register", authHandler.Register)
		r.Post("/api/auth/login", authHandler.Login)
		r.Post("/api/auth/verify-email/resend", authHandler.ResendVerificationEmail)
		r.Post("/api/auth/verify-email/confirm", authHandler.ConfirmEmailVerification)
		r.Post("/api/auth/password-reset/request", authHandler.RequestPasswordReset)
		r.Post("/api/auth/password-reset/confirm", authHandler.ConfirmPasswordReset)
	})

	// Protected routes
	r.Group(func(r chi.Router) {
		r.Use(authMiddleware.Handler)

		r.Post("/api/auth/logout", authHandler.Logout)
		r.Get("/api/auth/me", authHandler.Me)

		r.Get("/api/decks", deckHandler.List)
		r.Post("/api/decks", deckHandler.Create)
		r.Post("/api/decks/import", deckHandler.Import)
		r.Get("/api/decks/{id}", deckHandler.Get)
		r.Put("/api/decks/{id}", deckHandler.Update)
		r.Delete("/api/decks/{id}", deckHandler.Delete)
		r.Get("/api/decks/{id}/export", deckHandler.Export)

		r.Get("/api/decks/{id}/cards", cardHandler.ListByDeck)
		r.Post("/api/decks/{id}/cards", cardHandler.Create)
		r.Get("/api/cards/{id}", cardHandler.Get)
		r.Put("/api/cards/{id}", cardHandler.Update)
		r.Delete("/api/cards/{id}", cardHandler.Delete)

		r.Get("/api/decks/{deckId}/tags", tagHandler.ListByDeck)
		r.Post("/api/decks/{deckId}/tags", tagHandler.Create)
		r.Delete("/api/tags/{tagId}", tagHandler.Delete)
		r.Put("/api/cards/{cardId}/tags", tagHandler.SetCardTags)

		r.Get("/api/study/stats", studyHandler.GetStats)
		r.Get("/api/study/schedule", studyHandler.GetSchedule)
		r.Get("/api/study/{deckId}/session", studyHandler.GetSession)
		r.Get("/api/study/{deckId}", studyHandler.GetDueCards)
		r.Post("/api/study/{cardId}/review", studyHandler.Review)
	})

	return r
}

func findCookie(cookies []*http.Cookie, name string) *http.Cookie {
	for _, cookie := range cookies {
		if cookie.Name == name {
			return cookie
		}
	}

	return nil
}

func registerTestUser(t *testing.T, email, password string) {
	t.Helper()

	body := `{"email":"` + email + `","password":"` + password + `"}`
	req := httptest.NewRequest(http.MethodPost, "/api/auth/register", bytes.NewReader([]byte(body)))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()

	testRouter.ServeHTTP(rec, req)

	if rec.Code != http.StatusAccepted {
		t.Fatalf("register: got status %d, want %d, body: %s", rec.Code, http.StatusAccepted, rec.Body.String())
	}
}

func loginTestUser(t *testing.T, email, password string) *http.Cookie {
	t.Helper()

	body := `{"email":"` + email + `","password":"` + password + `"}`
	req := httptest.NewRequest(http.MethodPost, "/api/auth/login", bytes.NewReader([]byte(body)))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()

	testRouter.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("login: got status %d, want %d, body: %s", rec.Code, http.StatusOK, rec.Body.String())
	}

	authCookie := findCookie(rec.Result().Cookies(), middleware.LegacyTokenCookieName)
	if authCookie == nil {
		t.Fatal("expected auth cookie after login")
	}

	return authCookie
}

func verifyTestUser(t *testing.T, email string) {
	t.Helper()

	token := testAuthEmailSender.mustVerificationToken(t, email)
	body := `{"token":"` + token + `"}`
	req := httptest.NewRequest(http.MethodPost, "/api/auth/verify-email/confirm", bytes.NewReader([]byte(body)))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()

	testRouter.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("verify email: got status %d, want %d, body: %s", rec.Code, http.StatusOK, rec.Body.String())
	}
}

func requestPasswordReset(t *testing.T, email string) {
	t.Helper()

	body := `{"email":"` + email + `"}`
	req := httptest.NewRequest(http.MethodPost, "/api/auth/password-reset/request", bytes.NewReader([]byte(body)))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()

	testRouter.ServeHTTP(rec, req)

	if rec.Code != http.StatusAccepted {
		t.Fatalf("password reset request: got status %d, want %d, body: %s", rec.Code, http.StatusAccepted, rec.Body.String())
	}
}

func confirmPasswordReset(t *testing.T, email, password string) {
	t.Helper()

	token := testAuthEmailSender.mustResetToken(t, email)
	body := `{"token":"` + token + `","password":"` + password + `"}`
	req := httptest.NewRequest(http.MethodPost, "/api/auth/password-reset/confirm", bytes.NewReader([]byte(body)))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()

	testRouter.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("password reset confirm: got status %d, want %d, body: %s", rec.Code, http.StatusOK, rec.Body.String())
	}
}

func registerAndLoginTestUser(t *testing.T, email, password string) *http.Cookie {
	t.Helper()

	registerTestUser(t, email, password)
	verifyTestUser(t, email)
	return loginTestUser(t, email, password)
}

func TestIntegration_AuthFlow(t *testing.T) {
	// Register
	body := `{"email":"test@example.com","password":"password123"}`
	req := httptest.NewRequest(http.MethodPost, "/api/auth/register", bytes.NewReader([]byte(body)))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()

	testRouter.ServeHTTP(rec, req)

	if rec.Code != http.StatusAccepted {
		t.Fatalf("register: got status %d, want %d, body: %s", rec.Code, http.StatusAccepted, rec.Body.String())
	}

	if findCookie(rec.Result().Cookies(), middleware.LegacyTokenCookieName) != nil {
		t.Fatal("did not expect auth cookie after register")
	}

	req = httptest.NewRequest(http.MethodPost, "/api/auth/login", bytes.NewReader([]byte(body)))
	req.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()

	testRouter.ServeHTTP(rec, req)

	if rec.Code != http.StatusForbidden {
		t.Fatalf("login before verification: got status %d, want %d, body: %s", rec.Code, http.StatusForbidden, rec.Body.String())
	}

	verifyTestUser(t, "test@example.com")
	authCookie := loginTestUser(t, "test@example.com", "password123")

	// Get current user
	req = httptest.NewRequest(http.MethodGet, "/api/auth/me", nil)
	req.AddCookie(authCookie)
	rec = httptest.NewRecorder()

	testRouter.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("me: got status %d, want %d", rec.Code, http.StatusOK)
	}

	var user struct {
		Email string `json:"email"`
	}
	if err := json.NewDecoder(rec.Body).Decode(&user); err != nil {
		t.Fatalf("failed to decode user: %v", err)
	}
	if user.Email != "test@example.com" {
		t.Errorf("email = %s, want test@example.com", user.Email)
	}

	// Logout
	req = httptest.NewRequest(http.MethodPost, "/api/auth/logout", nil)
	req.AddCookie(authCookie)
	rec = httptest.NewRecorder()

	testRouter.ServeHTTP(rec, req)

	if rec.Code != http.StatusNoContent {
		t.Fatalf("logout: got status %d, want %d", rec.Code, http.StatusNoContent)
	}
}

func TestIntegration_LogoutRevokesExistingToken(t *testing.T) {
	authCookie := registerAndLoginTestUser(t, "revoke@example.com", "password123")

	req := httptest.NewRequest(http.MethodPost, "/api/auth/logout", nil)
	req.AddCookie(authCookie)
	rec := httptest.NewRecorder()

	testRouter.ServeHTTP(rec, req)

	if rec.Code != http.StatusNoContent {
		t.Fatalf("logout: got status %d, want %d", rec.Code, http.StatusNoContent)
	}

	req = httptest.NewRequest(http.MethodGet, "/api/auth/me", nil)
	req.AddCookie(authCookie)
	rec = httptest.NewRecorder()

	testRouter.ServeHTTP(rec, req)

	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("me after logout: got status %d, want %d", rec.Code, http.StatusUnauthorized)
	}
}

func TestIntegration_AuthEmailNormalization(t *testing.T) {
	body := `{"email":"Mixed.Case@example.com","password":"password123"}`
	req := httptest.NewRequest(http.MethodPost, "/api/auth/register", bytes.NewReader([]byte(body)))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()

	testRouter.ServeHTTP(rec, req)

	if rec.Code != http.StatusAccepted {
		t.Fatalf("register: got status %d, want %d, body: %s", rec.Code, http.StatusAccepted, rec.Body.String())
	}

	verifyTestUser(t, "mixed.case@example.com")
	_ = loginTestUser(t, "mixed.case@EXAMPLE.com", "password123")

	body = `{"email":"MIXED.CASE@example.com","password":"password123"}`
	req = httptest.NewRequest(http.MethodPost, "/api/auth/register", bytes.NewReader([]byte(body)))
	req.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()

	testRouter.ServeHTTP(rec, req)

	if rec.Code != http.StatusAccepted {
		t.Fatalf("duplicate register: got status %d, want %d, body: %s", rec.Code, http.StatusAccepted, rec.Body.String())
	}
}

func TestIntegration_PasswordResetInvalidatesSessions(t *testing.T) {
	authCookie := registerAndLoginTestUser(t, "reset@example.com", "password123")

	requestPasswordReset(t, "reset@example.com")
	confirmPasswordReset(t, "reset@example.com", "newpassword123")

	req := httptest.NewRequest(http.MethodGet, "/api/auth/me", nil)
	req.AddCookie(authCookie)
	rec := httptest.NewRecorder()

	testRouter.ServeHTTP(rec, req)

	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("old session after reset: got status %d, want %d", rec.Code, http.StatusUnauthorized)
	}

	req = httptest.NewRequest(
		http.MethodPost,
		"/api/auth/login",
		bytes.NewReader([]byte(`{"email":"reset@example.com","password":"password123"}`)),
	)
	req.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()

	testRouter.ServeHTTP(rec, req)

	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("login with old password: got status %d, want %d, body: %s", rec.Code, http.StatusUnauthorized, rec.Body.String())
	}

	_ = loginTestUser(t, "reset@example.com", "newpassword123")
}

func TestIntegration_DeckCRUD(t *testing.T) {
	authCookie := registerAndLoginTestUser(t, "deck@example.com", "password123")

	// Create deck
	body := `{"name":"Test Deck","description":"A test deck"}`
	req := httptest.NewRequest(http.MethodPost, "/api/decks", bytes.NewReader([]byte(body)))
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(authCookie)
	rec := httptest.NewRecorder()
	testRouter.ServeHTTP(rec, req)

	if rec.Code != http.StatusCreated {
		t.Fatalf("create deck: got status %d, want %d", rec.Code, http.StatusCreated)
	}

	var deck struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	}
	if err := json.NewDecoder(rec.Body).Decode(&deck); err != nil {
		t.Fatalf("failed to decode deck: %v", err)
	}
	if deck.Name != "Test Deck" {
		t.Errorf("deck name = %s, want Test Deck", deck.Name)
	}

	// List decks
	req = httptest.NewRequest(http.MethodGet, "/api/decks", nil)
	req.AddCookie(authCookie)
	rec = httptest.NewRecorder()
	testRouter.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("list decks: got status %d, want %d", rec.Code, http.StatusOK)
	}

	var decks []struct {
		ID    string `json:"id"`
		Stats struct {
			Total    int `json:"total"`
			New      int `json:"new"`
			Due      int `json:"due"`
			Learning int `json:"learning"`
		} `json:"stats"`
	}
	if err := json.NewDecoder(rec.Body).Decode(&decks); err != nil {
		t.Fatalf("failed to decode decks: %v", err)
	}
	if len(decks) != 1 {
		t.Fatalf("expected 1 deck, got %d", len(decks))
	}
	if decks[0].ID != deck.ID {
		t.Fatalf("listed deck ID = %s, want %s", decks[0].ID, deck.ID)
	}
	if decks[0].Stats.Total != 0 || decks[0].Stats.New != 0 || decks[0].Stats.Due != 0 || decks[0].Stats.Learning != 0 {
		t.Fatalf("empty deck stats = %+v, want all zero", decks[0].Stats)
	}

	// Add card to deck
	body = `{"front":"What is 2+2?","back":"4"}`
	req = httptest.NewRequest(http.MethodPost, "/api/decks/"+deck.ID+"/cards", bytes.NewReader([]byte(body)))
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(authCookie)
	rec = httptest.NewRecorder()
	testRouter.ServeHTTP(rec, req)

	if rec.Code != http.StatusCreated {
		t.Fatalf("create card: got status %d, want %d, body: %s", rec.Code, http.StatusCreated, rec.Body.String())
	}

	// Export deck
	req = httptest.NewRequest(http.MethodGet, "/api/decks/"+deck.ID+"/export", nil)
	req.AddCookie(authCookie)
	rec = httptest.NewRecorder()
	testRouter.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("export deck: got status %d, want %d", rec.Code, http.StatusOK)
	}

	var export struct {
		Name  string `json:"name"`
		Cards []struct {
			Front string `json:"front"`
		} `json:"cards"`
	}
	if err := json.NewDecoder(rec.Body).Decode(&export); err != nil {
		t.Fatalf("failed to decode export: %v", err)
	}
	if len(export.Cards) != 1 {
		t.Errorf("expected 1 card in export, got %d", len(export.Cards))
	}

	// Delete deck
	req = httptest.NewRequest(http.MethodDelete, "/api/decks/"+deck.ID, nil)
	req.AddCookie(authCookie)
	rec = httptest.NewRecorder()
	testRouter.ServeHTTP(rec, req)

	if rec.Code != http.StatusNoContent {
		t.Fatalf("delete deck: got status %d, want %d", rec.Code, http.StatusNoContent)
	}
}

func TestIntegration_StudyFlow(t *testing.T) {
	authCookie := registerAndLoginTestUser(t, "study@example.com", "password123")

	// Create deck
	body := `{"name":"Study Deck","description":""}`
	req := httptest.NewRequest(http.MethodPost, "/api/decks", bytes.NewReader([]byte(body)))
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(authCookie)
	rec := httptest.NewRecorder()
	testRouter.ServeHTTP(rec, req)

	var deck struct {
		ID string `json:"id"`
	}
	json.NewDecoder(rec.Body).Decode(&deck)

	// Create card
	body = `{"front":"Capital of France?","back":"Paris"}`
	req = httptest.NewRequest(http.MethodPost, "/api/decks/"+deck.ID+"/cards", bytes.NewReader([]byte(body)))
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(authCookie)
	rec = httptest.NewRecorder()
	testRouter.ServeHTTP(rec, req)

	var card struct {
		ID string `json:"id"`
	}
	json.NewDecoder(rec.Body).Decode(&card)

	// Get due cards
	req = httptest.NewRequest(http.MethodGet, "/api/study/"+deck.ID, nil)
	req.AddCookie(authCookie)
	rec = httptest.NewRecorder()
	testRouter.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("get due cards: got status %d, want %d", rec.Code, http.StatusOK)
	}

	var dueCards []struct {
		ID string `json:"id"`
	}
	json.NewDecoder(rec.Body).Decode(&dueCards)
	if len(dueCards) != 1 {
		t.Fatalf("expected 1 due card, got %d", len(dueCards))
	}

	// Review card (rating 3 = Good)
	body = `{"rating":3}`
	req = httptest.NewRequest(http.MethodPost, "/api/study/"+card.ID+"/review", bytes.NewReader([]byte(body)))
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(authCookie)
	rec = httptest.NewRecorder()
	testRouter.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("review card: got status %d, want %d, body: %s", rec.Code, http.StatusOK, rec.Body.String())
	}

	// Get study stats
	req = httptest.NewRequest(http.MethodGet, "/api/study/stats", nil)
	req.AddCookie(authCookie)
	rec = httptest.NewRecorder()
	testRouter.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("get stats: got status %d, want %d", rec.Code, http.StatusOK)
	}

	var stats struct {
		TotalReviews int `json:"totalReviews"`
	}
	json.NewDecoder(rec.Body).Decode(&stats)
	if stats.TotalReviews != 1 {
		t.Errorf("expected 1 total review, got %d", stats.TotalReviews)
	}
}

func TestIntegration_StudySessionIncludesPendingLearningCards(t *testing.T) {
	authCookie := registerAndLoginTestUser(t, "study-session@example.com", "password123")

	body := `{"name":"Study Session Deck","description":""}`
	req := httptest.NewRequest(http.MethodPost, "/api/decks", bytes.NewReader([]byte(body)))
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(authCookie)
	rec := httptest.NewRecorder()
	testRouter.ServeHTTP(rec, req)

	var deck struct {
		ID string `json:"id"`
	}
	json.NewDecoder(rec.Body).Decode(&deck)

	body = `{"front":"Pending question","back":"Pending answer"}`
	req = httptest.NewRequest(http.MethodPost, "/api/decks/"+deck.ID+"/cards", bytes.NewReader([]byte(body)))
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(authCookie)
	rec = httptest.NewRecorder()
	testRouter.ServeHTTP(rec, req)

	var card struct {
		ID string `json:"id"`
	}
	json.NewDecoder(rec.Body).Decode(&card)

	body = `{"rating":2}`
	req = httptest.NewRequest(http.MethodPost, "/api/study/"+card.ID+"/review", bytes.NewReader([]byte(body)))
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(authCookie)
	rec = httptest.NewRecorder()
	testRouter.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("review card: got status %d, want %d, body: %s", rec.Code, http.StatusOK, rec.Body.String())
	}

	req = httptest.NewRequest(http.MethodGet, "/api/study/"+deck.ID+"/session", nil)
	req.AddCookie(authCookie)
	rec = httptest.NewRecorder()
	testRouter.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("get study session: got status %d, want %d, body: %s", rec.Code, http.StatusOK, rec.Body.String())
	}

	var session struct {
		DueCards []struct {
			ID string `json:"id"`
		} `json:"due_cards"`
		PendingLearningCards []struct {
			ID string `json:"id"`
		} `json:"pending_learning_cards"`
	}
	if err := json.NewDecoder(rec.Body).Decode(&session); err != nil {
		t.Fatalf("decode study session: %v", err)
	}

	if len(session.DueCards) != 0 {
		t.Fatalf("expected no due cards immediately after scheduling a short learning step, got %d", len(session.DueCards))
	}
	if len(session.PendingLearningCards) != 1 || session.PendingLearningCards[0].ID != card.ID {
		t.Fatalf("expected pending learning card to be returned, got %#v", session.PendingLearningCards)
	}
}

func TestIntegration_EditCardResetsStudyProgress(t *testing.T) {
	authCookie := registerAndLoginTestUser(t, "edit-card@example.com", "password123")

	// Create deck
	body := `{"name":"Editable Deck","description":""}`
	req := httptest.NewRequest(http.MethodPost, "/api/decks", bytes.NewReader([]byte(body)))
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(authCookie)
	rec := httptest.NewRecorder()
	testRouter.ServeHTTP(rec, req)

	var deck struct {
		ID string `json:"id"`
	}
	json.NewDecoder(rec.Body).Decode(&deck)

	// Create card
	body = `{"front":"Original front","back":"Original back"}`
	req = httptest.NewRequest(http.MethodPost, "/api/decks/"+deck.ID+"/cards", bytes.NewReader([]byte(body)))
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(authCookie)
	rec = httptest.NewRecorder()
	testRouter.ServeHTTP(rec, req)

	var card struct {
		ID string `json:"id"`
	}
	json.NewDecoder(rec.Body).Decode(&card)

	// Review once to create state and review history
	body = `{"rating":3}`
	req = httptest.NewRequest(http.MethodPost, "/api/study/"+card.ID+"/review", bytes.NewReader([]byte(body)))
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(authCookie)
	rec = httptest.NewRecorder()
	testRouter.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("review card: got status %d, want %d", rec.Code, http.StatusOK)
	}

	// Edit the card, which should reset scheduling and review history
	body = `{"front":"Updated front","back":"Updated back","link":"https://example.com"}`
	req = httptest.NewRequest(http.MethodPut, "/api/cards/"+card.ID, bytes.NewReader([]byte(body)))
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(authCookie)
	rec = httptest.NewRecorder()
	testRouter.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("update card: got status %d, want %d, body: %s", rec.Code, http.StatusOK, rec.Body.String())
	}

	// Stats should be reset because prior reviews are no longer relevant
	req = httptest.NewRequest(http.MethodGet, "/api/study/stats", nil)
	req.AddCookie(authCookie)
	rec = httptest.NewRecorder()
	testRouter.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("get stats after edit: got status %d, want %d", rec.Code, http.StatusOK)
	}

	var stats struct {
		TotalReviews int `json:"totalReviews"`
	}
	json.NewDecoder(rec.Body).Decode(&stats)
	if stats.TotalReviews != 0 {
		t.Fatalf("expected reviews to reset after edit, got %d", stats.TotalReviews)
	}

	// The edited card should behave like a new card and be due immediately again
	req = httptest.NewRequest(http.MethodGet, "/api/study/"+deck.ID, nil)
	req.AddCookie(authCookie)
	rec = httptest.NewRecorder()
	testRouter.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("get due cards after edit: got status %d, want %d", rec.Code, http.StatusOK)
	}

	var dueCards []struct {
		ID string `json:"id"`
	}
	json.NewDecoder(rec.Body).Decode(&dueCards)
	if len(dueCards) != 1 || dueCards[0].ID != card.ID {
		t.Fatalf("expected edited card to be due again immediately, got %#v", dueCards)
	}
}

func TestIntegration_ReviewRejectsCardThatIsNotDue(t *testing.T) {
	authCookie := registerAndLoginTestUser(t, "repeat-review@example.com", "password123")

	body := `{"name":"Review Guard Deck","description":""}`
	req := httptest.NewRequest(http.MethodPost, "/api/decks", bytes.NewReader([]byte(body)))
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(authCookie)
	rec := httptest.NewRecorder()
	testRouter.ServeHTTP(rec, req)

	var deck struct {
		ID string `json:"id"`
	}
	json.NewDecoder(rec.Body).Decode(&deck)

	body = `{"front":"Guard question","back":"Guard answer"}`
	req = httptest.NewRequest(http.MethodPost, "/api/decks/"+deck.ID+"/cards", bytes.NewReader([]byte(body)))
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(authCookie)
	rec = httptest.NewRecorder()
	testRouter.ServeHTTP(rec, req)

	var card struct {
		ID string `json:"id"`
	}
	json.NewDecoder(rec.Body).Decode(&card)

	body = `{"rating":4}`
	req = httptest.NewRequest(http.MethodPost, "/api/study/"+card.ID+"/review", bytes.NewReader([]byte(body)))
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(authCookie)
	rec = httptest.NewRecorder()
	testRouter.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("first review: got status %d, want %d", rec.Code, http.StatusOK)
	}

	req = httptest.NewRequest(http.MethodPost, "/api/study/"+card.ID+"/review", bytes.NewReader([]byte(body)))
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(authCookie)
	rec = httptest.NewRecorder()
	testRouter.ServeHTTP(rec, req)

	if rec.Code != http.StatusConflict {
		t.Fatalf("second review: got status %d, want %d, body: %s", rec.Code, http.StatusConflict, rec.Body.String())
	}
}

func TestIntegration_SetCardTagsRejectsTagsFromAnotherDeck(t *testing.T) {
	authCookie := registerAndLoginTestUser(t, "tag-scope@example.com", "password123")

	body := `{"name":"Deck One","description":""}`
	req := httptest.NewRequest(http.MethodPost, "/api/decks", bytes.NewReader([]byte(body)))
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(authCookie)
	rec := httptest.NewRecorder()
	testRouter.ServeHTTP(rec, req)

	var deckOne struct {
		ID string `json:"id"`
	}
	json.NewDecoder(rec.Body).Decode(&deckOne)

	body = `{"name":"Deck Two","description":""}`
	req = httptest.NewRequest(http.MethodPost, "/api/decks", bytes.NewReader([]byte(body)))
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(authCookie)
	rec = httptest.NewRecorder()
	testRouter.ServeHTTP(rec, req)

	var deckTwo struct {
		ID string `json:"id"`
	}
	json.NewDecoder(rec.Body).Decode(&deckTwo)

	body = `{"front":"Tagged question","back":"Tagged answer"}`
	req = httptest.NewRequest(http.MethodPost, "/api/decks/"+deckOne.ID+"/cards", bytes.NewReader([]byte(body)))
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(authCookie)
	rec = httptest.NewRecorder()
	testRouter.ServeHTTP(rec, req)

	var card struct {
		ID string `json:"id"`
	}
	json.NewDecoder(rec.Body).Decode(&card)

	body = `{"name":"Wrong Deck Tag"}`
	req = httptest.NewRequest(http.MethodPost, "/api/decks/"+deckTwo.ID+"/tags", bytes.NewReader([]byte(body)))
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(authCookie)
	rec = httptest.NewRecorder()
	testRouter.ServeHTTP(rec, req)

	var tag struct {
		ID string `json:"id"`
	}
	json.NewDecoder(rec.Body).Decode(&tag)

	body = `{"tag_ids":["` + tag.ID + `"]}`
	req = httptest.NewRequest(http.MethodPut, "/api/cards/"+card.ID+"/tags", bytes.NewReader([]byte(body)))
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(authCookie)
	rec = httptest.NewRecorder()
	testRouter.ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("set card tags: got status %d, want %d, body: %s", rec.Code, http.StatusBadRequest, rec.Body.String())
	}
}

func TestIntegration_SetCardTagsRejectsMissingTagIDsWithoutClearingExistingTags(t *testing.T) {
	authCookie := registerAndLoginTestUser(t, "missing-tag-ids@example.com", "password123")

	body := `{"name":"Tagged Deck","description":""}`
	req := httptest.NewRequest(http.MethodPost, "/api/decks", bytes.NewReader([]byte(body)))
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(authCookie)
	rec := httptest.NewRecorder()
	testRouter.ServeHTTP(rec, req)

	var deck struct {
		ID string `json:"id"`
	}
	if err := json.NewDecoder(rec.Body).Decode(&deck); err != nil {
		t.Fatalf("decode deck: %v", err)
	}

	body = `{"front":"Tagged question","back":"Tagged answer"}`
	req = httptest.NewRequest(http.MethodPost, "/api/decks/"+deck.ID+"/cards", bytes.NewReader([]byte(body)))
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(authCookie)
	rec = httptest.NewRecorder()
	testRouter.ServeHTTP(rec, req)

	var card struct {
		ID string `json:"id"`
	}
	if err := json.NewDecoder(rec.Body).Decode(&card); err != nil {
		t.Fatalf("decode card: %v", err)
	}

	body = `{"name":"Biology"}`
	req = httptest.NewRequest(http.MethodPost, "/api/decks/"+deck.ID+"/tags", bytes.NewReader([]byte(body)))
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(authCookie)
	rec = httptest.NewRecorder()
	testRouter.ServeHTTP(rec, req)

	var tag struct {
		ID string `json:"id"`
	}
	if err := json.NewDecoder(rec.Body).Decode(&tag); err != nil {
		t.Fatalf("decode tag: %v", err)
	}

	body = `{"tag_ids":["` + tag.ID + `"]}`
	req = httptest.NewRequest(http.MethodPut, "/api/cards/"+card.ID+"/tags", bytes.NewReader([]byte(body)))
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(authCookie)
	rec = httptest.NewRecorder()
	testRouter.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("set initial card tags: got status %d, want %d, body: %s", rec.Code, http.StatusOK, rec.Body.String())
	}

	req = httptest.NewRequest(http.MethodPut, "/api/cards/"+card.ID+"/tags", bytes.NewReader([]byte(`{}`)))
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(authCookie)
	rec = httptest.NewRecorder()
	testRouter.ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("set card tags with missing tag_ids: got status %d, want %d, body: %s", rec.Code, http.StatusBadRequest, rec.Body.String())
	}

	req = httptest.NewRequest(http.MethodGet, "/api/decks/"+deck.ID+"/cards", nil)
	req.AddCookie(authCookie)
	rec = httptest.NewRecorder()
	testRouter.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("list cards after invalid set tags: got status %d, want %d, body: %s", rec.Code, http.StatusOK, rec.Body.String())
	}

	var cards []struct {
		ID   string `json:"id"`
		Tags []struct {
			ID string `json:"id"`
		} `json:"tags"`
	}
	if err := json.NewDecoder(rec.Body).Decode(&cards); err != nil {
		t.Fatalf("decode cards: %v", err)
	}
	if len(cards) != 1 {
		t.Fatalf("got %d cards, want 1", len(cards))
	}
	if len(cards[0].Tags) != 1 || cards[0].Tags[0].ID != tag.ID {
		t.Fatalf("expected existing tag assignment to be preserved, got %#v", cards[0].Tags)
	}
}

func TestIntegration_UpdateCardRejectsBlankContent(t *testing.T) {
	authCookie := registerAndLoginTestUser(t, "blank-card@example.com", "password123")

	body := `{"name":"Validation Deck","description":""}`
	req := httptest.NewRequest(http.MethodPost, "/api/decks", bytes.NewReader([]byte(body)))
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(authCookie)
	rec := httptest.NewRecorder()
	testRouter.ServeHTTP(rec, req)

	var deck struct {
		ID string `json:"id"`
	}
	json.NewDecoder(rec.Body).Decode(&deck)

	body = `{"front":"Original","back":"Answer"}`
	req = httptest.NewRequest(http.MethodPost, "/api/decks/"+deck.ID+"/cards", bytes.NewReader([]byte(body)))
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(authCookie)
	rec = httptest.NewRecorder()
	testRouter.ServeHTTP(rec, req)

	var card struct {
		ID string `json:"id"`
	}
	json.NewDecoder(rec.Body).Decode(&card)

	body = `{"front":"   ","back":"Still there","link":""}`
	req = httptest.NewRequest(http.MethodPut, "/api/cards/"+card.ID, bytes.NewReader([]byte(body)))
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(authCookie)
	rec = httptest.NewRecorder()
	testRouter.ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("update card: got status %d, want %d, body: %s", rec.Code, http.StatusBadRequest, rec.Body.String())
	}
}

func TestIntegration_CreateCardRejectsOversizedContent(t *testing.T) {
	authCookie := registerAndLoginTestUser(t, "oversized-create@example.com", "password123")

	body := `{"name":"Large Deck","description":""}`
	req := httptest.NewRequest(http.MethodPost, "/api/decks", bytes.NewReader([]byte(body)))
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(authCookie)
	rec := httptest.NewRecorder()
	testRouter.ServeHTTP(rec, req)

	var deck struct {
		ID string `json:"id"`
	}
	if err := json.NewDecoder(rec.Body).Decode(&deck); err != nil {
		t.Fatalf("decode deck: %v", err)
	}

	payload, err := json.Marshal(map[string]string{
		"front": strings.Repeat("Q", 100001),
		"back":  "Answer",
		"link":  "",
	})
	if err != nil {
		t.Fatalf("marshal request: %v", err)
	}

	req = httptest.NewRequest(http.MethodPost, "/api/decks/"+deck.ID+"/cards", bytes.NewReader(payload))
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(authCookie)
	rec = httptest.NewRecorder()
	testRouter.ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("create oversized card: got status %d, want %d, body: %s", rec.Code, http.StatusBadRequest, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "front must be 100000 characters or fewer") {
		t.Fatalf("unexpected response body: %s", rec.Body.String())
	}
}

func TestIntegration_UpdateCardRejectsOversizedLink(t *testing.T) {
	authCookie := registerAndLoginTestUser(t, "oversized-update@example.com", "password123")

	body := `{"name":"Update Deck","description":""}`
	req := httptest.NewRequest(http.MethodPost, "/api/decks", bytes.NewReader([]byte(body)))
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(authCookie)
	rec := httptest.NewRecorder()
	testRouter.ServeHTTP(rec, req)

	var deck struct {
		ID string `json:"id"`
	}
	if err := json.NewDecoder(rec.Body).Decode(&deck); err != nil {
		t.Fatalf("decode deck: %v", err)
	}

	body = `{"front":"Prompt","back":"Answer","link":""}`
	req = httptest.NewRequest(http.MethodPost, "/api/decks/"+deck.ID+"/cards", bytes.NewReader([]byte(body)))
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(authCookie)
	rec = httptest.NewRecorder()
	testRouter.ServeHTTP(rec, req)

	var card struct {
		ID string `json:"id"`
	}
	if err := json.NewDecoder(rec.Body).Decode(&card); err != nil {
		t.Fatalf("decode card: %v", err)
	}

	payload, err := json.Marshal(map[string]string{
		"front": "Prompt",
		"back":  "Answer",
		"link":  "https://example.com/" + strings.Repeat("a", 8173),
	})
	if err != nil {
		t.Fatalf("marshal request: %v", err)
	}

	req = httptest.NewRequest(http.MethodPut, "/api/cards/"+card.ID, bytes.NewReader(payload))
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(authCookie)
	rec = httptest.NewRecorder()
	testRouter.ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("update oversized card link: got status %d, want %d, body: %s", rec.Code, http.StatusBadRequest, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "link must be 8192 characters or fewer") {
		t.Fatalf("unexpected response body: %s", rec.Body.String())
	}
}

func TestIntegration_DeckValidationRejectsBlankTrimmedNames(t *testing.T) {
	authCookie := registerAndLoginTestUser(t, "blank-deck@example.com", "password123")

	body := `{"name":"   ","description":"ignored"}`
	req := httptest.NewRequest(http.MethodPost, "/api/decks", bytes.NewReader([]byte(body)))
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(authCookie)
	rec := httptest.NewRecorder()
	testRouter.ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("create blank deck: got status %d, want %d, body: %s", rec.Code, http.StatusBadRequest, rec.Body.String())
	}

	body = `{"name":"Valid Deck","description":""}`
	req = httptest.NewRequest(http.MethodPost, "/api/decks", bytes.NewReader([]byte(body)))
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(authCookie)
	rec = httptest.NewRecorder()
	testRouter.ServeHTTP(rec, req)

	var deck struct {
		ID string `json:"id"`
	}
	if err := json.NewDecoder(rec.Body).Decode(&deck); err != nil {
		t.Fatalf("decode deck: %v", err)
	}

	body = `{"name":"   ","description":"still invalid"}`
	req = httptest.NewRequest(http.MethodPut, "/api/decks/"+deck.ID, bytes.NewReader([]byte(body)))
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(authCookie)
	rec = httptest.NewRecorder()
	testRouter.ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("update blank deck: got status %d, want %d, body: %s", rec.Code, http.StatusBadRequest, rec.Body.String())
	}
}

func TestIntegration_DeckUpdateRejectsUnknownFields(t *testing.T) {
	authCookie := registerAndLoginTestUser(t, "deck-unknown@example.com", "password123")

	body := `{"name":"Known Deck","description":""}`
	req := httptest.NewRequest(http.MethodPost, "/api/decks", bytes.NewReader([]byte(body)))
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(authCookie)
	rec := httptest.NewRecorder()
	testRouter.ServeHTTP(rec, req)

	var deck struct {
		ID string `json:"id"`
	}
	if err := json.NewDecoder(rec.Body).Decode(&deck); err != nil {
		t.Fatalf("decode deck: %v", err)
	}

	body = `{"name":"Updated Deck","description":"","extra":"value"}`
	req = httptest.NewRequest(http.MethodPut, "/api/decks/"+deck.ID, bytes.NewReader([]byte(body)))
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(authCookie)
	rec = httptest.NewRecorder()
	testRouter.ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("update deck with unknown field: got status %d, want %d, body: %s", rec.Code, http.StatusBadRequest, rec.Body.String())
	}
}

func TestIntegration_TagValidationAndDuplicates(t *testing.T) {
	authCookie := registerAndLoginTestUser(t, "blank-tag@example.com", "password123")

	body := `{"name":"Tag Deck","description":""}`
	req := httptest.NewRequest(http.MethodPost, "/api/decks", bytes.NewReader([]byte(body)))
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(authCookie)
	rec := httptest.NewRecorder()
	testRouter.ServeHTTP(rec, req)

	var deck struct {
		ID string `json:"id"`
	}
	if err := json.NewDecoder(rec.Body).Decode(&deck); err != nil {
		t.Fatalf("decode deck: %v", err)
	}

	body = `{"name":"   "}`
	req = httptest.NewRequest(http.MethodPost, "/api/decks/"+deck.ID+"/tags", bytes.NewReader([]byte(body)))
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(authCookie)
	rec = httptest.NewRecorder()
	testRouter.ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("create blank tag: got status %d, want %d, body: %s", rec.Code, http.StatusBadRequest, rec.Body.String())
	}

	body = `{"name":"Biology"}`
	req = httptest.NewRequest(http.MethodPost, "/api/decks/"+deck.ID+"/tags", bytes.NewReader([]byte(body)))
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(authCookie)
	rec = httptest.NewRecorder()
	testRouter.ServeHTTP(rec, req)

	if rec.Code != http.StatusCreated {
		t.Fatalf("create tag: got status %d, want %d, body: %s", rec.Code, http.StatusCreated, rec.Body.String())
	}

	req = httptest.NewRequest(http.MethodPost, "/api/decks/"+deck.ID+"/tags", bytes.NewReader([]byte(body)))
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(authCookie)
	rec = httptest.NewRecorder()
	testRouter.ServeHTTP(rec, req)

	if rec.Code != http.StatusConflict {
		t.Fatalf("duplicate tag: got status %d, want %d, body: %s", rec.Code, http.StatusConflict, rec.Body.String())
	}
}

func TestIntegration_CardHandlersRejectUnknownFields(t *testing.T) {
	authCookie := registerAndLoginTestUser(t, "card-unknown@example.com", "password123")

	body := `{"name":"Card Unknown Deck","description":""}`
	req := httptest.NewRequest(http.MethodPost, "/api/decks", bytes.NewReader([]byte(body)))
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(authCookie)
	rec := httptest.NewRecorder()
	testRouter.ServeHTTP(rec, req)

	var deck struct {
		ID string `json:"id"`
	}
	if err := json.NewDecoder(rec.Body).Decode(&deck); err != nil {
		t.Fatalf("decode deck: %v", err)
	}

	body = `{"front":"Question","back":"Answer","extra":"value"}`
	req = httptest.NewRequest(http.MethodPost, "/api/decks/"+deck.ID+"/cards", bytes.NewReader([]byte(body)))
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(authCookie)
	rec = httptest.NewRecorder()
	testRouter.ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("create card with unknown field: got status %d, want %d, body: %s", rec.Code, http.StatusBadRequest, rec.Body.String())
	}

	body = `{"front":"Question","back":"Answer"}`
	req = httptest.NewRequest(http.MethodPost, "/api/decks/"+deck.ID+"/cards", bytes.NewReader([]byte(body)))
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(authCookie)
	rec = httptest.NewRecorder()
	testRouter.ServeHTTP(rec, req)

	var card struct {
		ID string `json:"id"`
	}
	if err := json.NewDecoder(rec.Body).Decode(&card); err != nil {
		t.Fatalf("decode card: %v", err)
	}

	body = `{"front":"Updated","back":"Answer","link":"","extra":"value"}`
	req = httptest.NewRequest(http.MethodPut, "/api/cards/"+card.ID, bytes.NewReader([]byte(body)))
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(authCookie)
	rec = httptest.NewRecorder()
	testRouter.ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("update card with unknown field: got status %d, want %d, body: %s", rec.Code, http.StatusBadRequest, rec.Body.String())
	}
}

func TestIntegration_TagHandlersRejectUnknownFields(t *testing.T) {
	authCookie := registerAndLoginTestUser(t, "tag-unknown@example.com", "password123")

	body := `{"name":"Tag Unknown Deck","description":""}`
	req := httptest.NewRequest(http.MethodPost, "/api/decks", bytes.NewReader([]byte(body)))
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(authCookie)
	rec := httptest.NewRecorder()
	testRouter.ServeHTTP(rec, req)

	var deck struct {
		ID string `json:"id"`
	}
	if err := json.NewDecoder(rec.Body).Decode(&deck); err != nil {
		t.Fatalf("decode deck: %v", err)
	}

	body = `{"front":"Question","back":"Answer"}`
	req = httptest.NewRequest(http.MethodPost, "/api/decks/"+deck.ID+"/cards", bytes.NewReader([]byte(body)))
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(authCookie)
	rec = httptest.NewRecorder()
	testRouter.ServeHTTP(rec, req)

	var card struct {
		ID string `json:"id"`
	}
	if err := json.NewDecoder(rec.Body).Decode(&card); err != nil {
		t.Fatalf("decode card: %v", err)
	}

	body = `{"name":"Biology","extra":"value"}`
	req = httptest.NewRequest(http.MethodPost, "/api/decks/"+deck.ID+"/tags", bytes.NewReader([]byte(body)))
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(authCookie)
	rec = httptest.NewRecorder()
	testRouter.ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("create tag with unknown field: got status %d, want %d, body: %s", rec.Code, http.StatusBadRequest, rec.Body.String())
	}

	body = `{"name":"Biology"}`
	req = httptest.NewRequest(http.MethodPost, "/api/decks/"+deck.ID+"/tags", bytes.NewReader([]byte(body)))
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(authCookie)
	rec = httptest.NewRecorder()
	testRouter.ServeHTTP(rec, req)

	var tag struct {
		ID string `json:"id"`
	}
	if err := json.NewDecoder(rec.Body).Decode(&tag); err != nil {
		t.Fatalf("decode tag: %v", err)
	}

	body = `{"tag_ids":["` + tag.ID + `"],"extra":"value"}`
	req = httptest.NewRequest(http.MethodPut, "/api/cards/"+card.ID+"/tags", bytes.NewReader([]byte(body)))
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(authCookie)
	rec = httptest.NewRecorder()
	testRouter.ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("set card tags with unknown field: got status %d, want %d, body: %s", rec.Code, http.StatusBadRequest, rec.Body.String())
	}
}

func TestIntegration_StudyStatsUseRollingWindows(t *testing.T) {
	authCookie := registerAndLoginTestUser(t, "rolling-stats@example.com", "password123")

	body := `{"name":"Stats Deck","description":""}`
	req := httptest.NewRequest(http.MethodPost, "/api/decks", bytes.NewReader([]byte(body)))
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(authCookie)
	rec := httptest.NewRecorder()
	testRouter.ServeHTTP(rec, req)

	var deck struct {
		ID string `json:"id"`
	}
	json.NewDecoder(rec.Body).Decode(&deck)

	body = `{"front":"Stats question","back":"Stats answer"}`
	req = httptest.NewRequest(http.MethodPost, "/api/decks/"+deck.ID+"/cards", bytes.NewReader([]byte(body)))
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(authCookie)
	rec = httptest.NewRecorder()
	testRouter.ServeHTTP(rec, req)

	var card struct {
		ID string `json:"id"`
	}
	json.NewDecoder(rec.Body).Decode(&card)

	if _, err := testDB.Pool.Exec(context.Background(), `
		INSERT INTO reviews (card_id, rating, reviewed_at) VALUES
			($1, 4, NOW() - INTERVAL '23 hours'),
			($1, 3, NOW() - INTERVAL '6 days 23 hours'),
			($1, 2, NOW() - INTERVAL '8 days')
	`, card.ID); err != nil {
		t.Fatalf("seed reviews: %v", err)
	}

	req = httptest.NewRequest(http.MethodGet, "/api/study/stats", nil)
	req.AddCookie(authCookie)
	rec = httptest.NewRecorder()
	testRouter.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("get rolling stats: got status %d, want %d", rec.Code, http.StatusOK)
	}

	var stats struct {
		TotalReviews       int `json:"totalReviews"`
		ReviewsLast24Hours int `json:"reviewsLast24Hours"`
		ReviewsLast7Days   int `json:"reviewsLast7Days"`
	}
	if err := json.NewDecoder(rec.Body).Decode(&stats); err != nil {
		t.Fatalf("decode stats: %v", err)
	}

	if stats.TotalReviews != 3 {
		t.Fatalf("total reviews = %d, want 3", stats.TotalReviews)
	}
	if stats.ReviewsLast24Hours != 1 {
		t.Fatalf("reviewsLast24Hours = %d, want 1", stats.ReviewsLast24Hours)
	}
	if stats.ReviewsLast7Days != 2 {
		t.Fatalf("reviewsLast7Days = %d, want 2", stats.ReviewsLast7Days)
	}
}

func TestIntegration_Authorization(t *testing.T) {
	cookie1 := registerAndLoginTestUser(t, "user1@example.com", "password123")
	cookie2 := registerAndLoginTestUser(t, "user2@example.com", "password123")

	// User 1 creates a deck
	body := `{"name":"User1 Deck","description":""}`
	req := httptest.NewRequest(http.MethodPost, "/api/decks", bytes.NewReader([]byte(body)))
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(cookie1)
	rec := httptest.NewRecorder()
	testRouter.ServeHTTP(rec, req)

	var deck struct {
		ID string `json:"id"`
	}
	json.NewDecoder(rec.Body).Decode(&deck)

	// User 2 tries to access User 1's deck
	req = httptest.NewRequest(http.MethodGet, "/api/decks/"+deck.ID, nil)
	req.AddCookie(cookie2)
	rec = httptest.NewRecorder()
	testRouter.ServeHTTP(rec, req)

	if rec.Code != http.StatusForbidden {
		t.Errorf("expected 403 Forbidden when accessing another user's deck, got %d", rec.Code)
	}

	// User 2 tries to delete User 1's deck
	req = httptest.NewRequest(http.MethodDelete, "/api/decks/"+deck.ID, nil)
	req.AddCookie(cookie2)
	rec = httptest.NewRecorder()
	testRouter.ServeHTTP(rec, req)

	if rec.Code != http.StatusForbidden {
		t.Errorf("expected 403 Forbidden when deleting another user's deck, got %d", rec.Code)
	}
}

func TestPasskeyStorageAfterSchemaReset(t *testing.T) {
	ctx := context.Background()
	for _, table := range []string{"webauthn_users", "webauthn_sessions", "webauthn_credentials"} {
		var fk bool
		err := testDB.Pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM pg_constraint
			WHERE conrelid = $1::regclass AND confrelid = 'users'::regclass AND contype = 'f')`, table).Scan(&fk)
		if err != nil || !fk {
			t.Fatalf("%s user foreign key: %v, %v", table, fk, err)
		}
	}
	repo := repository.NewPasskeyRepository(testDB)
	user, err := repository.NewUserRepository(testDB).Create(ctx, "passkey-storage@example.com", "unused")
	if err != nil {
		t.Fatal(err)
	}
	cred := webauthn.Credential{ID: []byte("test-key")}
	if err := repo.SaveCredential(ctx, "localhost", user.ID, &cred); err != nil {
		t.Fatal(err)
	}
	for _, step := range []struct {
		count uint32
		want  error
	}{
		{0, nil}, {0, nil}, {10, nil}, {12, nil}, {11, repository.ErrPasskeyCounter},
		{12, repository.ErrPasskeyCounter}, {0, repository.ErrPasskeyCounter}, {13, nil},
	} {
		cred.Authenticator.SignCount = step.count
		err := repo.UpdateCredential(ctx, "localhost", user.ID, &cred)
		if !errors.Is(err, step.want) {
			t.Fatalf("count %d: got %v, want %v", step.count, err, step.want)
		}
	}

	// Two independent assertions observed the same prior count. Exactly one
	// transaction can accept the next value for this credential.
	cred.Authenticator.SignCount = 14
	start := make(chan struct{})
	results := make(chan error, 2)
	for range 2 {
		go func(assertion webauthn.Credential) {
			<-start
			results <- repo.UpdateCredential(ctx, "localhost", user.ID, &assertion)
		}(cred)
	}
	close(start)
	firstErr, secondErr := <-results, <-results
	if !(firstErr == nil && errors.Is(secondErr, repository.ErrPasskeyCounter) ||
		secondErr == nil && errors.Is(firstErr, repository.ErrPasskeyCounter)) {
		t.Fatalf("concurrent assertions: %v, %v", firstErr, secondErr)
	}
}

func TestIndependentPasskeyCeremonies(t *testing.T) {
	ctx := context.Background()
	repo := repository.NewPasskeyRepository(testDB)
	now := time.Now()
	const purpose = repository.PasskeySessionPurposeLogin
	begin := func(challenge string) uuid.UUID {
		id, _, err := repo.CreateSession(ctx, "localhost", purpose, nil, webauthn.SessionData{Challenge: challenge, Expires: now.Add(time.Minute)})
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	first, second := begin("first"), begin("second")
	for _, tab := range []struct {
		id        uuid.UUID
		challenge string
	}{{first, "first"}, {second, "second"}} {
		session, err := repo.ConsumeSession(ctx, "localhost", purpose, tab.id, nil, now)
		if err != nil || session.Challenge != tab.challenge {
			t.Fatalf("ceremony: %v, %v", session, err)
		}
		if _, err := repo.ConsumeSession(ctx, "localhost", purpose, tab.id, nil, now); !errors.Is(err, repository.ErrNotFound) {
			t.Fatalf("replay: %v", err)
		}
	}
	if _, err := repo.ConsumeSession(ctx, "localhost", purpose, begin("expired"), nil, now.Add(2*time.Minute)); !errors.Is(err, repository.ErrNotFound) {
		t.Fatalf("expired ceremony: %v", err)
	}
}
