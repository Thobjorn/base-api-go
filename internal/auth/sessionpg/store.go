// Package sessionpg is the PostgreSQL adapter of auth.SessionStore.
//
// Sessions are encrypted at rest (AES-256-GCM) and looked up by the SHA-256
// hash of their identifier: a database leak exposes neither usable session
// identifiers nor tokens.
package sessionpg

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"api/internal/audit/auditlog"
	"api/internal/auth"
	"api/internal/platform/postgres"
)

// Store persists sessions in the auth_sessions table.
type Store struct {
	db   postgres.DB
	aead cipher.AEAD
}

var _ auth.SessionStore = (*Store)(nil)

// keySize is the AES-256 key size. aes.NewCipher would also accept 16 and
// 24 bytes (AES-128, AES-192): refused here.
const keySize = 32

// New builds the store. key must be 32 bytes (AES-256).
func New(db postgres.DB, key []byte) (*Store, error) {
	if len(key) != keySize {
		return nil, fmt.Errorf("sessionpg: key must be %d bytes (AES-256), got %d", keySize, len(key))
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, fmt.Errorf("sessionpg: %w", err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("sessionpg: %w", err)
	}
	return &Store{db: db, aead: aead}, nil
}

// WithDB returns the store working in db, typically a transaction.
func (s *Store) WithDB(db postgres.DB) *Store {
	return &Store{db: db, aead: s.aead}
}

// Transaction returns the auth.Transaction of this store: one PostgreSQL
// transaction started on db, with the store and the audit log bound to it.
func (s *Store) Transaction(db postgres.Beginner, log auditlog.Log) auth.Transaction {
	return func(ctx context.Context, fn func(auth.SessionStore, auth.AuditLog) error) error {
		return pgx.BeginFunc(ctx, db, func(tx pgx.Tx) error {
			return fn(s.WithDB(tx), log.WithDB(tx))
		})
	}
}

func (s *Store) Create(ctx context.Context, sess auth.Session) (string, error) {
	id := newID()
	hash := hashID(id)
	data, err := s.seal(sess, hash)
	if err != nil {
		return "", fmt.Errorf("create session: %w", err)
	}
	_, err = s.db.Exec(ctx,
		`INSERT INTO auth_sessions (id_hash, subject, data, expires_at) VALUES ($1, $2, $3, $4)`,
		hash, sess.Actor.ID, data, sess.ExpiresAt)
	if err != nil {
		return "", fmt.Errorf("create session: %w", err)
	}
	return id, nil
}

func (s *Store) Get(ctx context.Context, id string) (auth.Session, bool, error) {
	hash := hashID(id)
	var data []byte
	err := s.db.QueryRow(ctx,
		`SELECT data FROM auth_sessions WHERE id_hash = $1 AND expires_at > now()`,
		hash).Scan(&data)
	if errors.Is(err, pgx.ErrNoRows) {
		return auth.Session{}, false, nil
	}
	if err != nil {
		return auth.Session{}, false, fmt.Errorf("get session: %w", err)
	}
	sess, err := s.open(data, hash)
	if err != nil {
		// Undecryptable data (rotated key, tampering): reported as an error,
		// which the caller treats as "no session".
		return auth.Session{}, false, fmt.Errorf("get session: %w", err)
	}
	return sess, true, nil
}

func (s *Store) Delete(ctx context.Context, id string) error {
	if _, err := s.db.Exec(ctx, `DELETE FROM auth_sessions WHERE id_hash = $1`, hashID(id)); err != nil {
		return fmt.Errorf("delete session: %w", err)
	}
	return nil
}

// DeleteExpired removes the expired sessions and returns how many were removed.
func (s *Store) DeleteExpired(ctx context.Context) (int64, error) {
	tag, err := s.db.Exec(ctx, `DELETE FROM auth_sessions WHERE expires_at <= now()`)
	if err != nil {
		return 0, fmt.Errorf("delete expired sessions: %w", err)
	}
	return tag.RowsAffected(), nil
}

// seal encrypts the session. The identifier hash is used as additional
// authenticated data: a ciphertext cannot be moved to another row.
func (s *Store) seal(sess auth.Session, aad []byte) ([]byte, error) {
	plain, err := json.Marshal(sess) //nolint:gosec // G117: the tokens are encrypted right below, never stored in clear.
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, s.aead.NonceSize())
	_, _ = rand.Read(nonce) // crypto/rand.Read never returns an error since Go 1.24
	return s.aead.Seal(nonce, nonce, plain, aad), nil
}

func (s *Store) open(data, aad []byte) (auth.Session, error) {
	n := s.aead.NonceSize()
	if len(data) < n {
		return auth.Session{}, errors.New("ciphertext too short")
	}
	plain, err := s.aead.Open(nil, data[:n], data[n:], aad)
	if err != nil {
		return auth.Session{}, fmt.Errorf("decrypt: %w", err)
	}
	var sess auth.Session
	if err := json.Unmarshal(plain, &sess); err != nil {
		return auth.Session{}, fmt.Errorf("decode: %w", err)
	}
	return sess, nil
}

func newID() string {
	var b [32]byte
	_, _ = rand.Read(b[:]) // crypto/rand.Read never returns an error since Go 1.24
	return base64.RawURLEncoding.EncodeToString(b[:])
}

func hashID(id string) []byte {
	h := sha256.Sum256([]byte(id))
	return h[:]
}
