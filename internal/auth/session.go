package auth

import (
	"context"
	"sync"
	"time"

	"api/internal/actor"
)

// Session is the authentication state kept server-side. The browser only
// receives its identifier, in an HttpOnly cookie.
type Session struct {
	Actor        actor.Actor
	IDToken      string
	AccessToken  string
	RefreshToken string
	ExpiresAt    time.Time
}

// SessionStore persists sessions server-side.
type SessionStore interface {
	Create(ctx context.Context, s Session) (id string, err error)
	Get(ctx context.Context, id string) (Session, bool, error)
	Delete(ctx context.Context, id string) error
}

// MemoryStore is suitable for development and single-instance deployments.
// In production, use a shared store (Postgres, Redis) with tokens encrypted
// at rest.
type MemoryStore struct {
	mu       sync.Mutex
	sessions map[string]Session
}

func NewMemoryStore() *MemoryStore {
	return &MemoryStore{sessions: make(map[string]Session)}
}

func (m *MemoryStore) Create(_ context.Context, s Session) (string, error) {
	id := randomToken()
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sessions[id] = s
	return id, nil
}

func (m *MemoryStore) Get(_ context.Context, id string) (Session, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.sessions[id]
	if !ok {
		return Session{}, false, nil
	}
	if time.Now().After(s.ExpiresAt) {
		delete(m.sessions, id)
		return Session{}, false, nil
	}
	return s, true, nil
}

func (m *MemoryStore) Delete(_ context.Context, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.sessions, id)
	return nil
}
