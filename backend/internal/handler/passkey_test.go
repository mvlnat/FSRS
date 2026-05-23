package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/go-webauthn/webauthn/protocol"
	webauthnlib "github.com/go-webauthn/webauthn/webauthn"
	"github.com/google/uuid"

	"github.com/ziyangli/fsrs/backend/internal/middleware"
	"github.com/ziyangli/fsrs/backend/internal/model"
	"github.com/ziyangli/fsrs/backend/internal/repository"
)

type fakeAuthPasskeyStore struct {
	getOrCreateFn func(
		ctx context.Context,
		user *model.User,
		rpid string,
	) (*repository.WebAuthnUser, error)
	createSessionFn func(
		ctx context.Context,
		rpid string,
		purpose repository.PasskeySessionPurpose,
		userID *uuid.UUID,
		session webauthnlib.SessionData,
	) (uuid.UUID, time.Time, error)
	consumeSessionFn func(
		ctx context.Context,
		rpid string,
		purpose repository.PasskeySessionPurpose,
		id uuid.UUID,
		userID *uuid.UUID,
		now time.Time,
	) (webauthnlib.SessionData, error)
}

func (f fakeAuthPasskeyStore) GetOrCreateWebAuthnUser(
	ctx context.Context,
	user *model.User,
	rpid string,
) (*repository.WebAuthnUser, error) {
	if f.getOrCreateFn != nil {
		return f.getOrCreateFn(ctx, user, rpid)
	}
	return nil, repository.ErrNotFound
}

func (f fakeAuthPasskeyStore) GetWebAuthnUserByCredential(
	context.Context,
	string,
	[]byte,
	[]byte,
) (*repository.WebAuthnUser, error) {
	return nil, repository.ErrNotFound
}

func (f fakeAuthPasskeyStore) SaveCredential(
	context.Context,
	string,
	uuid.UUID,
	*webauthnlib.Credential,
) error {
	return nil
}

func (f fakeAuthPasskeyStore) UpdateCredential(
	context.Context,
	string,
	uuid.UUID,
	*webauthnlib.Credential,
) error {
	return nil
}

func (f fakeAuthPasskeyStore) ListCredentials(
	context.Context,
	string,
	uuid.UUID,
) ([]repository.PasskeySummary, error) {
	return nil, nil
}

func (f fakeAuthPasskeyStore) DeleteCredential(context.Context, string, uuid.UUID, uuid.UUID) error {
	return nil
}

func (f fakeAuthPasskeyStore) CreateSession(
	ctx context.Context,
	rpid string,
	purpose repository.PasskeySessionPurpose,
	userID *uuid.UUID,
	session webauthnlib.SessionData,
) (uuid.UUID, time.Time, error) {
	if f.createSessionFn != nil {
		return f.createSessionFn(ctx, rpid, purpose, userID, session)
	}

	return uuid.New(), time.Now().Add(5 * time.Minute), nil
}

func (f fakeAuthPasskeyStore) ConsumeSession(
	ctx context.Context,
	rpid string,
	purpose repository.PasskeySessionPurpose,
	id uuid.UUID,
	userID *uuid.UUID,
	now time.Time,
) (webauthnlib.SessionData, error) {
	if f.consumeSessionFn != nil {
		return f.consumeSessionFn(ctx, rpid, purpose, id, userID, now)
	}
	return webauthnlib.SessionData{}, repository.ErrNotFound
}

type countingReadCloser struct {
	reader *bytes.Reader
	read   int64
}

func newCountingReadCloser(size int64) *countingReadCloser {
	return &countingReadCloser{reader: bytes.NewReader(make([]byte, size))}
}

func (r *countingReadCloser) Read(p []byte) (int, error) {
	n, err := r.reader.Read(p)
	r.read += int64(n)
	return n, err
}

func (r *countingReadCloser) Close() error {
	return nil
}

func TestAuthHandler_BeginPasskeyLoginRequiresUserVerification(t *testing.T) {
	webAuthn, err := webauthnlib.New(&webauthnlib.Config{
		RPDisplayName: "FSRS",
		RPID:          "localhost",
		RPOrigins:     []string{"http://localhost:5173"},
	})
	if err != nil {
		t.Fatalf("webauthn.New: %v", err)
	}

	var storedSession webauthnlib.SessionData
	h := &AuthHandler{
		userRepo: fakeAuthUserStore{},
		passkeyRepo: fakeAuthPasskeyStore{
			createSessionFn: func(
				_ context.Context,
				rpid string,
				purpose repository.PasskeySessionPurpose,
				userID *uuid.UUID,
				session webauthnlib.SessionData,
			) (uuid.UUID, time.Time, error) {
				if rpid != "localhost" {
					t.Fatalf("rpid = %q, want localhost", rpid)
				}
				if purpose != repository.PasskeySessionPurposeLogin {
					t.Fatalf("purpose = %q, want %q", purpose, repository.PasskeySessionPurposeLogin)
				}
				if userID != nil {
					t.Fatal("expected discoverable login session to have nil userID")
				}
				storedSession = session
				return uuid.New(), session.Expires, nil
			},
		},
		webAuthn:     webAuthn,
		webAuthnRPID: "localhost",
	}

	req := httptest.NewRequest(http.MethodPost, "/api/auth/passkeys/login/options", nil)
	rec := httptest.NewRecorder()

	h.BeginPasskeyLogin(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d; body=%s", rec.Code, http.StatusOK, rec.Body.String())
	}
	if storedSession.UserVerification != protocol.VerificationRequired {
		t.Fatalf("session user verification = %q, want %q", storedSession.UserVerification, protocol.VerificationRequired)
	}

	var response protocol.PublicKeyCredentialRequestOptions
	if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if response.UserVerification != protocol.VerificationRequired {
		t.Fatalf("response user verification = %q, want %q", response.UserVerification, protocol.VerificationRequired)
	}
}

func TestLimitWebAuthnResponseBody(t *testing.T) {
	body := bytes.NewReader(make([]byte, defaultJSONBodyLimit+1))
	req := httptest.NewRequest(http.MethodPost, "/api/auth/passkeys/login/verify", body)
	rec := httptest.NewRecorder()

	limitWebAuthnResponseBody(rec, req)

	if _, err := io.ReadAll(req.Body); err == nil {
		t.Fatal("expected oversized WebAuthn response body to fail")
	}
}

func TestAuthHandler_FinishPasskeyRegistrationLimitsResponseBody(t *testing.T) {
	webAuthn, err := webauthnlib.New(&webauthnlib.Config{
		RPDisplayName: "FSRS",
		RPID:          "localhost",
		RPOrigins:     []string{"http://localhost:5173"},
	})
	if err != nil {
		t.Fatalf("webauthn.New: %v", err)
	}

	userID := uuid.New()
	verifiedAt := time.Now()
	user := &model.User{
		ID:              userID,
		Email:           "ada@example.com",
		EmailVerifiedAt: &verifiedAt,
	}
	body := newCountingReadCloser(defaultJSONBodyLimit + 64*1024)
	req := httptest.NewRequest(http.MethodPost, "/api/auth/passkeys/register/verify", body)
	req = req.WithContext(context.WithValue(req.Context(), middleware.UserIDKey, userID))
	req.AddCookie(&http.Cookie{Name: passkeySessionCookieName, Value: uuid.NewString()})
	rec := httptest.NewRecorder()

	h := &AuthHandler{
		userRepo: fakeAuthUserStore{user: user},
		passkeyRepo: fakeAuthPasskeyStore{
			getOrCreateFn: func(_ context.Context, gotUser *model.User, rpid string) (*repository.WebAuthnUser, error) {
				if gotUser == nil || gotUser.ID != userID {
					t.Fatalf("got user ID %v, want %v", gotUser, userID)
				}
				if rpid != "localhost" {
					t.Fatalf("rpid = %q, want localhost", rpid)
				}
				return &repository.WebAuthnUser{User: gotUser, Handle: []byte("user-handle")}, nil
			},
			consumeSessionFn: func(
				_ context.Context,
				rpid string,
				purpose repository.PasskeySessionPurpose,
				_ uuid.UUID,
				gotUserID *uuid.UUID,
				_ time.Time,
			) (webauthnlib.SessionData, error) {
				if rpid != "localhost" {
					t.Fatalf("rpid = %q, want localhost", rpid)
				}
				if purpose != repository.PasskeySessionPurposeRegistration {
					t.Fatalf("purpose = %q, want %q", purpose, repository.PasskeySessionPurposeRegistration)
				}
				if gotUserID == nil || *gotUserID != userID {
					t.Fatalf("session user ID = %v, want %v", gotUserID, userID)
				}
				return webauthnlib.SessionData{}, nil
			},
		},
		webAuthn:     webAuthn,
		webAuthnRPID: "localhost",
	}

	h.FinishPasskeyRegistration(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want %d; body=%s", rec.Code, http.StatusBadRequest, rec.Body.String())
	}
	if body.read > defaultJSONBodyLimit+1 {
		t.Fatalf("read %d bytes, want no more than %d", body.read, defaultJSONBodyLimit+1)
	}
}

func TestAuthHandler_SecurePasskeySessionIgnoresLegacyCookie(t *testing.T) {
	h := &AuthHandler{secureCookies: true}
	req := httptest.NewRequest(http.MethodPost, "/api/auth/passkeys/login/verify", nil)
	req.AddCookie(&http.Cookie{Name: passkeySessionCookieName, Value: uuid.NewString()})
	rec := httptest.NewRecorder()

	if _, ok := h.passkeySessionIDFromRequest(rec, req); ok {
		t.Fatal("expected legacy passkey session cookie to be ignored in secure mode")
	}
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want %d; body=%s", rec.Code, http.StatusBadRequest, rec.Body.String())
	}
}

func TestAuthHandler_SecurePasskeySessionReadsSecureCookie(t *testing.T) {
	sessionID := uuid.New()
	h := &AuthHandler{secureCookies: true}
	req := httptest.NewRequest(http.MethodPost, "/api/auth/passkeys/login/verify", nil)
	req.AddCookie(&http.Cookie{Name: securePasskeySessionCookieName, Value: sessionID.String()})
	rec := httptest.NewRecorder()

	got, ok := h.passkeySessionIDFromRequest(rec, req)
	if !ok {
		t.Fatalf("expected secure passkey session cookie to be accepted; body=%s", rec.Body.String())
	}
	if got != sessionID {
		t.Fatalf("session ID = %s, want %s", got, sessionID)
	}
}
