package handler

import (
	"context"
	"errors"
	"log"
	"net/http"
	"time"

	"github.com/go-webauthn/webauthn/protocol"
	webauthnlib "github.com/go-webauthn/webauthn/webauthn"
	"github.com/google/uuid"

	"github.com/ziyangli/fsrs/backend/internal/middleware"
	"github.com/ziyangli/fsrs/backend/internal/model"
	"github.com/ziyangli/fsrs/backend/internal/repository"
)

const ceremonyHeader = "X-Passkey-Ceremony"

type passkeyOptions struct {
	CeremonyID uuid.UUID `json:"ceremonyId"`
	Options    any       `json:"options"`
}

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

	userID, ok := requireRecentPasskeyLogin(w, r)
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

	sessionID, _, err := h.passkeyRepo.CreateSession(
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
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, passkeyOptions{sessionID, creation.Response})
}

func (h *AuthHandler) FinishPasskeyRegistration(w http.ResponseWriter, r *http.Request) {
	if !h.requirePasskeyDependencies(w) {
		return
	}

	userID, ok := requireRecentPasskeyLogin(w, r)
	if !ok {
		return
	}

	sessionID, ok := passkeySessionIDFromRequest(w, r)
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

	sessionID, _, err := h.passkeyRepo.CreateSession(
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
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, passkeyOptions{sessionID, assertion.Response})
}

func (h *AuthHandler) FinishPasskeyLogin(w http.ResponseWriter, r *http.Request) {
	if !h.requirePasskeyDependencies(w) {
		return
	}

	sessionID, ok := passkeySessionIDFromRequest(w, r)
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
	h.completePasskeyLogin(w, r, authenticatedUser.User, credential)
}

func (h *AuthHandler) completePasskeyLogin(w http.ResponseWriter, r *http.Request, user *model.User, credential *webauthnlib.Credential) {
	if user.EmailVerifiedAt == nil {
		http.Error(w, "Email not verified", http.StatusForbidden)
		return
	}
	if credential.Authenticator.CloneWarning {
		log.Printf("Rejected passkey login for user %s: authenticator clone warning", user.ID)
		http.Error(w, "Invalid passkey", http.StatusUnauthorized)
		return
	}
	if err := h.passkeyRepo.UpdateCredential(r.Context(), h.webAuthnRPID, user.ID, credential); err != nil {
		if errors.Is(err, repository.ErrPasskeyCounter) {
			log.Printf("Rejected passkey login for user %s: signature counter did not advance", user.ID)
			http.Error(w, "Invalid passkey", http.StatusUnauthorized)
			return
		}
		if errors.Is(err, repository.ErrNotFound) {
			http.Error(w, "Invalid passkey", http.StatusUnauthorized)
			return
		}
		http.Error(w, "Internal server error", http.StatusInternalServerError)
		return
	}
	if err := h.setTokenCookie(w, user.ID.String(), user.TokenVersion); err != nil {
		http.Error(w, "Internal server error", http.StatusInternalServerError)
		return
	}

	writeJSON(w, http.StatusOK, authResponse{
		ID:            user.ID.String(),
		Email:         user.Email,
		EmailVerified: user.EmailVerifiedAt != nil,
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

func requireRecentPasskeyLogin(w http.ResponseWriter, r *http.Request) (uuid.UUID, bool) {
	id, ok := requireUserID(w, r)
	if !ok {
		return uuid.Nil, false
	}
	age := time.Since(middleware.LoginTime(r.Context()))
	if age < 0 || age >= 5*time.Minute {
		http.Error(w, "Sign in again to add a passkey", http.StatusForbidden)
		return uuid.Nil, false
	}
	return id, true
}

func passkeySessionIDFromRequest(w http.ResponseWriter, r *http.Request) (uuid.UUID, bool) {
	id, err := uuid.Parse(r.Header.Get(ceremonyHeader))
	if err != nil || id == uuid.Nil {
		http.Error(w, "Invalid passkey ceremony", http.StatusBadRequest)
		return uuid.Nil, false
	}
	return id, true
}

func limitWebAuthnResponseBody(w http.ResponseWriter, r *http.Request) {
	if r.Body != nil {
		r.Body = http.MaxBytesReader(w, r.Body, defaultJSONBodyLimit)
	}
}
