// Package app is the composition root: the only place that knows the
// concrete implementations and wires them together.
package app

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/sync/errgroup"

	"api/internal/audit"
	"api/internal/audit/auditlog"
	"api/internal/auth"
	"api/internal/auth/sessionpg"
	"api/internal/config"
	"api/internal/httpapi"
	"api/internal/jobs"
	"api/internal/platform/httpserver"
	"api/internal/platform/messaging"
	"api/internal/platform/outbox"
	"api/internal/platform/periodic"
	"api/internal/platform/postgres"
)

// sessionCleanupInterval is how often expired sessions are deleted.
const sessionCleanupInterval = 15 * time.Minute

// Outbox relay pace: a message reaches the broker within a few seconds; a
// message taken by a run that failed is retried after redispatchAfter.
var outboxRelay = jobs.OutboxRelayConfig{
	Interval:        5 * time.Second,
	BatchSize:       500,
	RedispatchAfter: 5 * time.Minute,
}

// App groups the long-lived components.
type App struct {
	logger    *slog.Logger
	db        *pgxpool.Pool
	publisher *messaging.Publisher // nil without broker
	server    *httpserver.Server
	runner    *periodic.Runner
	tasks     []periodic.Task
}

// New builds the dependency graph:
//
//	config → Postgres pool → session store → auth → HTTP router → server
//	                                       ↘ periodic tasks
func New(ctx context.Context, cfg config.Config, logger *slog.Logger) (*App, error) {
	// Infrastructure
	db, err := postgres.NewPool(ctx, postgres.Config{
		URL:             cfg.Database.URL,
		MaxConns:        cfg.Database.MaxConns,
		MinConns:        cfg.Database.MinConns,
		MaxConnLifetime: cfg.Database.MaxConnLifetime,
		MaxConnIdleTime: cfg.Database.MaxConnIdleTime,
		ConnectTimeout:  cfg.Database.ConnectTimeout,
	})
	if err != nil {
		return nil, fmt.Errorf("init database: %w", err)
	}

	// Outbound adapters (persistence)
	sessionKey, err := cfg.Auth.SessionKey()
	if err != nil {
		db.Close()
		return nil, fmt.Errorf("init sessions: %w", err)
	}
	sessions, err := sessionpg.New(db, sessionKey)
	if err != nil {
		db.Close()
		return nil, fmt.Errorf("init sessions: %w", err)
	}

	// Audit trail: events go to the outbox in the transaction of the action
	// they trace, or nowhere when the audit is disabled.
	auditLog := auditlog.Discard
	if cfg.Audit.Enabled {
		auditLog = auditlog.NewOutbox(outbox.New(db), cfg.ServiceName)
	}

	// Inbound adapters (authentication, HTTP)
	authenticator, err := newAuthenticator(ctx, cfg.Auth, sessions, sessions.Transaction(db, auditLog), logger)
	if err != nil {
		db.Close()
		return nil, fmt.Errorf("init auth: %w", err)
	}

	router := httpapi.NewRouter(httpapi.Deps{
		Logger:             logger,
		DB:                 db,
		Auth:               authenticator,
		MaxBodyBytes:       cfg.HTTP.MaxBodyBytes,
		CORSAllowedOrigins: cfg.HTTP.CORSAllowedOrigins,
		TrustedProxies:     cfg.HTTP.TrustedProxies(),
	})

	server := httpserver.New(httpserver.Config{
		Addr:              cfg.HTTP.Addr,
		ReadHeaderTimeout: cfg.HTTP.ReadHeaderTimeout,
		ReadTimeout:       cfg.HTTP.ReadTimeout,
		WriteTimeout:      cfg.HTTP.WriteTimeout,
		IdleTimeout:       cfg.HTTP.IdleTimeout,
		ShutdownTimeout:   cfg.HTTP.ShutdownTimeout,
	}, router, logger)

	// Periodic tasks: the advisory lock makes each one run on a single
	// instance at a time.
	runner := periodic.NewRunner(logger, postgres.NewAdvisoryLocker(db))
	tasks := []periodic.Task{
		jobs.SessionCleanup(sessions, sessionCleanupInterval, logger),
	}

	// Message broker: the relay publishes the outbox. The publisher connects
	// on first use, so the API starts even when the broker is down.
	var publisher *messaging.Publisher
	if cfg.Messaging.Enabled() {
		publisher = messaging.NewPublisher(cfg.Messaging.URL, topology(cfg), logger)
		tasks = append(tasks, jobs.OutboxRelay(outbox.New(db), publisher, outboxRelay, logger))
	}

	return &App{logger: logger, db: db, publisher: publisher, server: server, runner: runner, tasks: tasks}, nil
}

// topology declares the queues of the enabled services, so that no message
// is lost while their consumer is not running yet.
func topology(cfg config.Config) messaging.Topology {
	t := messaging.Topology{Exchange: cfg.Messaging.Exchange}
	if cfg.Audit.Enabled {
		t.Queues = append(t.Queues, audit.ServiceQueues(cfg.ServiceName)...)
	}
	return t
}

// newAuthenticator builds the OIDC adapter on top of the given session store.
func newAuthenticator(ctx context.Context, cfg config.Auth, sessions auth.SessionStore, tx auth.Transaction, logger *slog.Logger) (*auth.Authenticator, error) {
	hashKey, encryptKey, err := cfg.CookieKeys()
	if err != nil {
		return nil, err
	}
	return auth.New(ctx, auth.Config{
		Issuer:           cfg.Issuer,
		ClientID:         cfg.ClientID,
		ClientSecret:     cfg.ClientSecret,
		RedirectURL:      cfg.RedirectURL,
		Scopes:           cfg.Scopes,
		CookieHashKey:    hashKey,
		CookieEncryptKey: encryptKey,
		SecureCookies:    cfg.SecureCookies,
		SessionTTL:       cfg.SessionTTL,
		PostLoginURL:     cfg.PostLoginURL,
		PostLogoutURL:    cfg.PostLogoutURL,
	}, sessions, tx, logger)
}

// Run starts the HTTP server and the periodic tasks, and blocks until ctx is
// canceled or the server fails. Either way, every component is stopped and
// awaited before the database pool is closed.
func (a *App) Run(ctx context.Context) error {
	defer a.db.Close()
	if a.publisher != nil {
		defer func() { _ = a.publisher.Close() }()
	}

	// The group cancels gctx as soon as one member returns an error, so a
	// server that cannot start also stops the periodic tasks.
	g, gctx := errgroup.WithContext(ctx)

	g.Go(func() error {
		return a.server.Run(gctx)
	})

	for _, task := range a.tasks {
		g.Go(func() error {
			a.runner.Run(gctx, task)
			return nil
		})
	}

	if err := g.Wait(); err != nil {
		return err
	}
	a.logger.Info("shutdown complete")
	return nil
}
