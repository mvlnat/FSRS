package repository

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"strings"
	"time"

	"github.com/go-webauthn/webauthn/webauthn"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/ziyangli/fsrs/backend/internal/model"
)

var ErrPasskeyCounter = errors.New("passkey signature counter did not advance")

const webAuthnUserHandleBytes = 64

type PasskeySessionPurpose string

const (
	PasskeySessionPurposeRegistration PasskeySessionPurpose = "registration"
	PasskeySessionPurposeLogin        PasskeySessionPurpose = "login"
)

type WebAuthnUser struct {
	User        *model.User
	Handle      []byte
	Credentials []webauthn.Credential
}

func (u *WebAuthnUser) WebAuthnID() []byte {
	return u.Handle
}

func (u *WebAuthnUser) WebAuthnName() string {
	if u.User == nil {
		return ""
	}
	return u.User.Email
}

func (u *WebAuthnUser) WebAuthnDisplayName() string {
	return u.WebAuthnName()
}

func (u *WebAuthnUser) WebAuthnCredentials() []webauthn.Credential {
	return u.Credentials
}

type PasskeySummary struct {
	ID         uuid.UUID  `json:"id"`
	Name       string     `json:"name"`
	CreatedAt  time.Time  `json:"created_at"`
	LastUsedAt *time.Time `json:"last_used_at,omitempty"`
}

type PasskeyRepository struct {
	db *DB
}

func NewPasskeyRepository(db *DB) *PasskeyRepository {
	return &PasskeyRepository{db: db}
}

func (r *PasskeyRepository) GetOrCreateWebAuthnUser(ctx context.Context, user *model.User, rpid string) (*WebAuthnUser, error) {
	rpid = normalizeRPID(rpid)
	if user == nil || user.ID == uuid.Nil || rpid == "" {
		return nil, ErrInvalidInput
	}

	tx, err := r.db.Pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)

	handle := make([]byte, webAuthnUserHandleBytes)
	if _, err := rand.Read(handle); err != nil {
		return nil, err
	}
	err = tx.QueryRow(ctx, `
		INSERT INTO webauthn_users (rpid, user_id, handle)
		VALUES ($1, $2, $3)
		ON CONFLICT (rpid, user_id)
		DO UPDATE SET user_id = EXCLUDED.user_id
		RETURNING handle
	`, rpid, user.ID, handle).Scan(&handle)
	if err != nil {
		return nil, err
	}

	credentials, err := scanCredentials(ctx, tx, rpid, user.ID)
	if err != nil {
		return nil, err
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}

	return &WebAuthnUser{
		User:        user,
		Handle:      handle,
		Credentials: credentials,
	}, nil
}

func (r *PasskeyRepository) GetWebAuthnUserByCredential(
	ctx context.Context,
	rpid string,
	credentialID []byte,
	userHandle []byte,
) (*WebAuthnUser, error) {
	rpid = normalizeRPID(rpid)
	if rpid == "" || len(credentialID) == 0 {
		return nil, ErrInvalidInput
	}

	var user model.User
	var handle []byte
	err := r.db.Pool.QueryRow(ctx, `
		SELECT u.id, u.email, u.password_hash, u.token_version, u.email_verified_at, u.created_at, wu.handle
		FROM webauthn_credentials wc
		JOIN users u ON u.id = wc.user_id
		JOIN webauthn_users wu ON wu.rpid = wc.rpid AND wu.user_id = wc.user_id
		WHERE wc.rpid = $1 AND wc.credential_id = $2
	`, rpid, credentialID).Scan(
		&user.ID,
		&user.Email,
		&user.PasswordHash,
		&user.TokenVersion,
		&user.EmailVerifiedAt,
		&user.CreatedAt,
		&handle,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if len(userHandle) > 0 && !bytes.Equal(handle, userHandle) {
		return nil, ErrNotFound
	}

	credentials, err := r.loadCredentials(ctx, rpid, user.ID)
	if err != nil {
		return nil, err
	}

	return &WebAuthnUser{
		User:        &user,
		Handle:      handle,
		Credentials: credentials,
	}, nil
}

func (r *PasskeyRepository) SaveCredential(
	ctx context.Context,
	rpid string,
	userID uuid.UUID,
	credential *webauthn.Credential,
) error {
	rpid = normalizeRPID(rpid)
	if rpid == "" || userID == uuid.Nil || credential == nil || len(credential.ID) == 0 {
		return ErrInvalidInput
	}

	payload, err := credential.MarshalMsg(nil)
	if err != nil {
		return err
	}

	_, err = r.db.Pool.Exec(ctx, `
		INSERT INTO webauthn_credentials (rpid, user_id, credential_id, credential)
		VALUES ($1, $2, $3, $4)
	`, rpid, userID, credential.ID, payload)
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" {
			return ErrDuplicate
		}
		return err
	}

	return nil
}

func (r *PasskeyRepository) UpdateCredential(
	ctx context.Context,
	rpid string,
	userID uuid.UUID,
	credential *webauthn.Credential,
) error {
	rpid = normalizeRPID(rpid)
	if rpid == "" || userID == uuid.Nil || credential == nil || len(credential.ID) == 0 {
		return ErrInvalidInput
	}

	payload, err := credential.MarshalMsg(nil)
	if err != nil {
		return err
	}

	tx, err := r.db.Pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)

	// Read the existing MessagePack record under the row lock, including for
	// credentials enrolled before atomic counter updates were introduced.
	var stored []byte
	err = tx.QueryRow(ctx, `
		SELECT credential FROM webauthn_credentials
		WHERE rpid = $1 AND user_id = $2 AND credential_id = $3
		FOR UPDATE
	`, rpid, userID, credential.ID).Scan(&stored)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	var previous webauthn.Credential
	if _, err := previous.UnmarshalMsg(stored); err != nil {
		return err
	}
	oldCount, newCount := previous.Authenticator.SignCount, credential.Authenticator.SignCount
	if (oldCount != 0 || newCount != 0) && newCount <= oldCount {
		return ErrPasskeyCounter
	}
	_, err = tx.Exec(ctx, `
		UPDATE webauthn_credentials
		SET credential = $4, last_used_at = NOW()
		WHERE rpid = $1 AND user_id = $2 AND credential_id = $3
	`, rpid, userID, credential.ID, payload)
	if err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func (r *PasskeyRepository) ListCredentials(ctx context.Context, rpid string, userID uuid.UUID) ([]PasskeySummary, error) {
	rpid = normalizeRPID(rpid)
	if rpid == "" || userID == uuid.Nil {
		return nil, ErrInvalidInput
	}

	rows, err := r.db.Pool.Query(ctx, `
		SELECT id, name, created_at, last_used_at
		FROM webauthn_credentials
		WHERE rpid = $1 AND user_id = $2
		ORDER BY created_at DESC
	`, rpid, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	passkeys := []PasskeySummary{}
	for rows.Next() {
		var passkey PasskeySummary
		if err := rows.Scan(&passkey.ID, &passkey.Name, &passkey.CreatedAt, &passkey.LastUsedAt); err != nil {
			return nil, err
		}
		passkeys = append(passkeys, passkey)
	}

	return passkeys, rows.Err()
}

func (r *PasskeyRepository) DeleteCredential(ctx context.Context, rpid string, userID uuid.UUID, id uuid.UUID) error {
	rpid = normalizeRPID(rpid)
	if rpid == "" || userID == uuid.Nil || id == uuid.Nil {
		return ErrInvalidInput
	}

	result, err := r.db.Pool.Exec(ctx, `
		DELETE FROM webauthn_credentials
		WHERE rpid = $1 AND user_id = $2 AND id = $3
	`, rpid, userID, id)
	if err != nil {
		return err
	}
	if result.RowsAffected() == 0 {
		return ErrNotFound
	}

	return nil
}

func (r *PasskeyRepository) CreateSession(
	ctx context.Context,
	rpid string,
	purpose PasskeySessionPurpose,
	userID *uuid.UUID,
	session webauthn.SessionData,
) (uuid.UUID, time.Time, error) {
	rpid = normalizeRPID(rpid)
	if rpid == "" || purpose == "" {
		return uuid.Nil, time.Time{}, ErrInvalidInput
	}
	if userID != nil && *userID == uuid.Nil {
		return uuid.Nil, time.Time{}, ErrInvalidInput
	}

	expiresAt := session.Expires
	if expiresAt.IsZero() {
		expiresAt = time.Now().Add(5 * time.Minute)
		session.Expires = expiresAt
	}

	payload, err := session.MarshalMsg(nil)
	if err != nil {
		return uuid.Nil, time.Time{}, err
	}

	id := uuid.New()

	tx, err := r.db.Pool.Begin(ctx)
	if err != nil {
		return uuid.Nil, time.Time{}, err
	}
	defer tx.Rollback(ctx)

	if _, err := tx.Exec(ctx, `DELETE FROM webauthn_sessions WHERE expires_at <= NOW()`); err != nil {
		return uuid.Nil, time.Time{}, err
	}

	if userID == nil {
		_, err = tx.Exec(ctx, `
			INSERT INTO webauthn_sessions (id, rpid, purpose, session_data, expires_at)
			VALUES ($1, $2, $3, $4, $5)
		`, id, rpid, purpose, payload, expiresAt.UTC())
	} else {
		_, err = tx.Exec(ctx, `
			INSERT INTO webauthn_sessions (id, rpid, purpose, user_id, session_data, expires_at)
			VALUES ($1, $2, $3, $4, $5, $6)
		`, id, rpid, purpose, *userID, payload, expiresAt.UTC())
	}
	if err != nil {
		return uuid.Nil, time.Time{}, err
	}

	if err := tx.Commit(ctx); err != nil {
		return uuid.Nil, time.Time{}, err
	}

	return id, expiresAt.UTC(), nil
}

func (r *PasskeyRepository) ConsumeSession(
	ctx context.Context,
	rpid string,
	purpose PasskeySessionPurpose,
	id uuid.UUID,
	userID *uuid.UUID,
	now time.Time,
) (webauthn.SessionData, error) {
	rpid = normalizeRPID(rpid)
	if rpid == "" || purpose == "" || id == uuid.Nil {
		return webauthn.SessionData{}, ErrInvalidInput
	}
	if userID != nil && *userID == uuid.Nil {
		return webauthn.SessionData{}, ErrInvalidInput
	}

	var payload []byte
	var err error
	if userID == nil {
		err = r.db.Pool.QueryRow(ctx, `
			DELETE FROM webauthn_sessions
			WHERE id = $1
			  AND rpid = $2
			  AND purpose = $3
			  AND user_id IS NULL
			  AND expires_at > $4
			RETURNING session_data
		`, id, rpid, purpose, now.UTC()).Scan(&payload)
	} else {
		err = r.db.Pool.QueryRow(ctx, `
			DELETE FROM webauthn_sessions
			WHERE id = $1
			  AND rpid = $2
			  AND purpose = $3
			  AND user_id = $4
			  AND expires_at > $5
			RETURNING session_data
		`, id, rpid, purpose, *userID, now.UTC()).Scan(&payload)
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return webauthn.SessionData{}, ErrNotFound
	}
	if err != nil {
		return webauthn.SessionData{}, err
	}

	var session webauthn.SessionData
	if remaining, err := session.UnmarshalMsg(payload); err != nil {
		return webauthn.SessionData{}, err
	} else if len(remaining) != 0 {
		return webauthn.SessionData{}, ErrInvalidInput
	}

	return session, nil
}

func (r *PasskeyRepository) loadCredentials(ctx context.Context, rpid string, userID uuid.UUID) ([]webauthn.Credential, error) {
	return scanCredentials(ctx, r.db.Pool, rpid, userID)
}

type credentialQuerier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

func scanCredentials(ctx context.Context, querier credentialQuerier, rpid string, userID uuid.UUID) ([]webauthn.Credential, error) {
	rows, err := querier.Query(ctx, `
		SELECT credential
		FROM webauthn_credentials
		WHERE rpid = $1 AND user_id = $2
		ORDER BY created_at ASC
	`, rpid, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	credentials := []webauthn.Credential{}
	for rows.Next() {
		var payload []byte
		if err := rows.Scan(&payload); err != nil {
			return nil, err
		}

		var credential webauthn.Credential
		if remaining, err := credential.UnmarshalMsg(payload); err != nil {
			return nil, err
		} else if len(remaining) != 0 {
			return nil, ErrInvalidInput
		}
		credentials = append(credentials, credential)
	}

	return credentials, rows.Err()
}

func normalizeRPID(rpid string) string {
	return strings.ToLower(strings.TrimSpace(rpid))
}
