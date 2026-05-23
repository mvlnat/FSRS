package handler

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/go-webauthn/webauthn/protocol"
	webauthnlib "github.com/go-webauthn/webauthn/webauthn"
	"github.com/google/uuid"

	"github.com/ziyangli/fsrs/backend/internal/model"
	"github.com/ziyangli/fsrs/backend/internal/repository"
)

const (
	passkeySessionCookieName       = "webauthn_session"
	securePasskeySessionCookieName = "__Host-webauthn-session"
)

type authPasskeyStore interface {
	GetOrCreateWebAuthnUser(ctx context.Context, user *model.User, rpid string) (*repository.WebAuthnUser, error)
	GetWebAuthnUserByCredential(ctx context.Context, rpid string, credentialID []byte, userHandle []byte) (*repository.WebAuthnUser, error)
	SaveCredential(ctx context.Context, rpid string, userID uuid.UUID, credential *webauthnlib.Credential) error
	UpdateCredential(ctx context.Context, rpid string, userID uuid.UUID, credential *webauthnlib.Credential) error
	ListCredentials(ctx context.Context, rpid string, userID uuid.UUID) ([]repository.PasskeySummary, error)
	DeleteCredential(ctx context.Context, rpid string, userID uuid.UUID, id uuid.UUID) error
	CreateSession(ctx context.Context, rpid string, purpose repository.PasskeySessionPurpose, userID *uuid.UUID, session webauthnlib.SessionData) (uuid.UUID, time.Time, error)
	ConsumeSession(ctx context.Context, rpid string, purpose repository.PasskeySessionPurpose, id uuid.UUID, userID *uuid.UUID, now time.Time) (webauthnlib.SessionData, error)
}

func (h *AuthHandler) BeginPasskeyRegistration(w http.ResponseWriter, r *http.Request) {
	if !h.requirePasskeyDependencies(w) {
		return
	}

	userID, ok := requireUserID(w, r)
	if !ok {
		return
	}

	user, err := h.userRepo.GetByID(r.Context(), userID)
	if err == repository.ErrNotFound {
		http.Error(w, "User not found", http.StatusNotFound)
		return
	}
	if err != nil {
		http.Error(w, "Internal server error", http.StatusInternalServerError)
		return
	}
	if user.EmailVerifiedAt == nil {
		http.Error(w, "Email not verified", http.StatusForbidden)
		return
	}

	webAuthnUser, err := h.passkeyRepo.GetOrCreateWebAuthnUser(r.Context(), user, h.webAuthnRPID)
	if err != nil {
		http.Error(w, "Internal server error", http.StatusInternalServerError)
		return
	}

	creation, session, err := h.webAuthn.BeginRegistration(
		webAuthnUser,
		webauthnlib.WithExclusions(webauthnlib.Credentials(webAuthnUser.WebAuthnCredentials()).CredentialDescriptors()),
		webauthnlib.WithExtensions(protocol.AuthenticationExtensions{"credProps": true}),
		webauthnlib.WithAuthenticatorSelection(protocol.AuthenticatorSelection{
			RequireResidentKey: protocol.ResidentKeyRequired(),
			ResidentKey:        protocol.ResidentKeyRequirementRequired,
			UserVerification:   protocol.VerificationRequired,
		}),
	)
	if err != nil {
		http.Error(w, "Internal server error", http.StatusInternalServerError)
		return
	}

	sessionID, expiresAt, err := h.passkeyRepo.CreateSession(
		r.Context(),
		h.webAuthnRPID,
		repository.PasskeySessionPurposeRegistration,
		&userID,
		*session,
	)
	if err != nil {
		http.Error(w, "Internal server error", http.StatusInternalServerError)
		return
	}
	h.setPasskeySessionCookie(w, sessionID, expiresAt)

	writeJSON(w, http.StatusOK, creation.Response)
}

func (h *AuthHandler) FinishPasskeyRegistration(w http.ResponseWriter, r *http.Request) {
	if !h.requirePasskeyDependencies(w) {
		return
	}

	userID, ok := requireUserID(w, r)
	if !ok {
		return
	}

	sessionID, ok := h.passkeySessionIDFromRequest(w, r)
	if !ok {
		return
	}
	session, err := h.passkeyRepo.ConsumeSession(
		r.Context(),
		h.webAuthnRPID,
		repository.PasskeySessionPurposeRegistration,
		sessionID,
		&userID,
		time.Now(),
	)
	h.clearPasskeySessionCookie(w)
	if err == repository.ErrNotFound {
		http.Error(w, "Passkey registration expired", http.StatusBadRequest)
		return
	}
	if err != nil {
		http.Error(w, "Internal server error", http.StatusInternalServerError)
		return
	}

	user, err := h.userRepo.GetByID(r.Context(), userID)
	if err == repository.ErrNotFound {
		http.Error(w, "User not found", http.StatusNotFound)
		return
	}
	if err != nil {
		http.Error(w, "Internal server error", http.StatusInternalServerError)
		return
	}
	if user.EmailVerifiedAt == nil {
		http.Error(w, "Email not verified", http.StatusForbidden)
		return
	}
	limitWebAuthnResponseBody(w, r)

	webAuthnUser, err := h.passkeyRepo.GetOrCreateWebAuthnUser(r.Context(), user, h.webAuthnRPID)
	if err != nil {
		http.Error(w, "Internal server error", http.StatusInternalServerError)
		return
	}

	credential, err := h.webAuthn.FinishRegistration(webAuthnUser, session, r)
	if err != nil {
		http.Error(w, "Passkey registration failed", http.StatusBadRequest)
		return
	}

	if err := h.passkeyRepo.SaveCredential(r.Context(), h.webAuthnRPID, userID, credential); err != nil {
		if errors.Is(err, repository.ErrDuplicate) {
			http.Error(w, "Passkey already registered", http.StatusConflict)
			return
		}
		http.Error(w, "Internal server error", http.StatusInternalServerError)
		return
	}

	writeJSONMessage(w, http.StatusCreated, "Passkey registered.")
}

func (h *AuthHandler) BeginPasskeyLogin(w http.ResponseWriter, r *http.Request) {
	if !h.requirePasskeyDependencies(w) {
		return
	}

	assertion, session, err := h.webAuthn.BeginDiscoverableLogin(
		webauthnlib.WithUserVerification(protocol.VerificationRequired),
	)
	if err != nil {
		http.Error(w, "Internal server error", http.StatusInternalServerError)
		return
	}

	sessionID, expiresAt, err := h.passkeyRepo.CreateSession(
		r.Context(),
		h.webAuthnRPID,
		repository.PasskeySessionPurposeLogin,
		nil,
		*session,
	)
	if err != nil {
		http.Error(w, "Internal server error", http.StatusInternalServerError)
		return
	}
	h.setPasskeySessionCookie(w, sessionID, expiresAt)

	writeJSON(w, http.StatusOK, assertion.Response)
}

func (h *AuthHandler) FinishPasskeyLogin(w http.ResponseWriter, r *http.Request) {
	if !h.requirePasskeyDependencies(w) {
		return
	}

	sessionID, ok := h.passkeySessionIDFromRequest(w, r)
	if !ok {
		return
	}
	session, err := h.passkeyRepo.ConsumeSession(
		r.Context(),
		h.webAuthnRPID,
		repository.PasskeySessionPurposeLogin,
		sessionID,
		nil,
		time.Now(),
	)
	h.clearPasskeySessionCookie(w)
	if err == repository.ErrNotFound {
		http.Error(w, "Passkey login expired", http.StatusUnauthorized)
		return
	}
	if err != nil {
		http.Error(w, "Internal server error", http.StatusInternalServerError)
		return
	}
	limitWebAuthnResponseBody(w, r)

	webAuthnUser, credential, err := h.webAuthn.FinishPasskeyLogin(
		func(rawID, userHandle []byte) (webauthnlib.User, error) {
			return h.passkeyRepo.GetWebAuthnUserByCredential(r.Context(), h.webAuthnRPID, rawID, userHandle)
		},
		session,
		r,
	)
	if err != nil {
		http.Error(w, "Invalid passkey", http.StatusUnauthorized)
		return
	}
	authenticatedUser, ok := webAuthnUser.(*repository.WebAuthnUser)
	if !ok || authenticatedUser == nil || authenticatedUser.User == nil {
		http.Error(w, "Invalid passkey", http.StatusUnauthorized)
		return
	}
	if authenticatedUser.User.EmailVerifiedAt == nil {
		http.Error(w, "Email not verified", http.StatusForbidden)
		return
	}
	if err := h.passkeyRepo.UpdateCredential(r.Context(), h.webAuthnRPID, authenticatedUser.User.ID, credential); err != nil {
		if errors.Is(err, repository.ErrNotFound) {
			http.Error(w, "Invalid passkey", http.StatusUnauthorized)
			return
		}
		http.Error(w, "Internal server error", http.StatusInternalServerError)
		return
	}
	if err := h.setTokenCookie(w, authenticatedUser.User.ID.String(), authenticatedUser.User.TokenVersion); err != nil {
		http.Error(w, "Internal server error", http.StatusInternalServerError)
		return
	}

	writeJSON(w, http.StatusOK, authResponse{
		ID:            authenticatedUser.User.ID.String(),
		Email:         authenticatedUser.User.Email,
		EmailVerified: authenticatedUser.User.EmailVerifiedAt != nil,
	})
}

func (h *AuthHandler) ListPasskeys(w http.ResponseWriter, r *http.Request) {
	if !h.requirePasskeyDependencies(w) {
		return
	}

	userID, ok := requireUserID(w, r)
	if !ok {
		return
	}

	passkeys, err := h.passkeyRepo.ListCredentials(r.Context(), h.webAuthnRPID, userID)
	if err != nil {
		http.Error(w, "Internal server error", http.StatusInternalServerError)
		return
	}

	writeJSON(w, http.StatusOK, passkeys)
}

func (h *AuthHandler) DeletePasskey(w http.ResponseWriter, r *http.Request) {
	if !h.requirePasskeyDependencies(w) {
		return
	}

	userID, ok := requireUserID(w, r)
	if !ok {
		return
	}
	passkeyID, ok := parseUUIDParam(w, r, "id", "passkey")
	if !ok {
		return
	}

	if err := h.passkeyRepo.DeleteCredential(r.Context(), h.webAuthnRPID, userID, passkeyID); err != nil {
		if err == repository.ErrNotFound {
			http.Error(w, "Passkey not found", http.StatusNotFound)
			return
		}
		http.Error(w, "Internal server error", http.StatusInternalServerError)
		return
	}

	w.WriteHeader(http.StatusNoContent)
}

func (h *AuthHandler) requirePasskeyDependencies(w http.ResponseWriter) bool {
	if h.userRepo == nil || h.passkeyRepo == nil || h.webAuthn == nil || h.webAuthnRPID == "" {
		http.Error(w, "Passkeys are not configured", http.StatusInternalServerError)
		return false
	}
	return true
}

func (h *AuthHandler) passkeySessionCookieName() string {
	if h.secureCookies {
		return securePasskeySessionCookieName
	}

	return passkeySessionCookieName
}

func (h *AuthHandler) setPasskeySessionCookie(w http.ResponseWriter, sessionID uuid.UUID, expiresAt time.Time) {
	maxAge := int(time.Until(expiresAt).Seconds())
	if maxAge < 1 {
		maxAge = 1
	}

	http.SetCookie(w, &http.Cookie{
		Name:     h.passkeySessionCookieName(),
		Value:    sessionID.String(),
		Path:     "/",
		HttpOnly: true,
		Secure:   h.secureCookies,
		SameSite: http.SameSiteStrictMode,
		MaxAge:   maxAge,
		Expires:  expiresAt,
	})
}

func (h *AuthHandler) clearPasskeySessionCookie(w http.ResponseWriter) {
	names := []string{h.passkeySessionCookieName()}
	if h.secureCookies {
		names = append(names, passkeySessionCookieName)
	}

	for _, name := range names {
		http.SetCookie(w, &http.Cookie{
			Name:     name,
			Value:    "",
			Path:     "/",
			HttpOnly: true,
			Secure:   h.secureCookies,
			SameSite: http.SameSiteStrictMode,
			MaxAge:   -1,
			Expires:  time.Unix(0, 0),
		})
	}
}

func (h *AuthHandler) passkeySessionIDFromRequest(w http.ResponseWriter, r *http.Request) (uuid.UUID, bool) {
	names := []string{passkeySessionCookieName}
	if h.secureCookies {
		names = []string{securePasskeySessionCookieName}
	}

	for _, name := range names {
		cookie, err := r.Cookie(name)
		if err != nil {
			continue
		}

		sessionID, err := uuid.Parse(cookie.Value)
		if err != nil {
			http.Error(w, "Invalid passkey session", http.StatusBadRequest)
			return uuid.Nil, false
		}

		return sessionID, true
	}

	http.Error(w, "Passkey session not found", http.StatusBadRequest)
	return uuid.Nil, false
}

func limitWebAuthnResponseBody(w http.ResponseWriter, r *http.Request) {
	if r.Body != nil {
		r.Body = http.MaxBytesReader(w, r.Body, defaultJSONBodyLimit)
	}
}
