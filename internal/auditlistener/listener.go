// Package auditlistener is the composition root of the audit listener: the
// service moving audit events from the message broker to the immutable
// bucket. It knows neither the API nor its database.
package auditlistener

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"api/internal/audit"
	"api/internal/config"
	"api/internal/platform/messaging"
	"api/internal/platform/objectstore"
	"api/internal/platform/periodic"
)

const (
	// checkTimeout bounds the check of the bucket at startup.
	checkTimeout = 15 * time.Second
	// replayInterval is how often the rejected events get another chance.
	// The first replay is at startup: a new version may accept them.
	replayInterval = time.Hour
	replayTimeout  = 5 * time.Minute
)

// Listener groups the long-lived components.
type Listener struct {
	logger    *slog.Logger
	bucket    *objectstore.Bucket
	publisher *messaging.Publisher
	consumer  *messaging.Consumer
	replay    periodic.Task
	strict    bool
}

// New builds the dependency graph. It does not connect yet.
func New(cfg config.AuditListener, logger *slog.Logger) *Listener {
	topology := messaging.Topology{Exchange: cfg.Messaging.Exchange, Queues: audit.ListenerQueues()}
	return &Listener{
		logger: logger,
		bucket: objectstore.NewBucket(objectstore.Config{
			Endpoint:        cfg.Bucket.Endpoint,
			Region:          cfg.Bucket.Region,
			Name:            cfg.Bucket.Name,
			PathStyle:       cfg.Bucket.PathStyle,
			AccessKeyID:     cfg.Bucket.AccessKeyID,
			SecretAccessKey: cfg.Bucket.SecretAccessKey,
		}),
		publisher: messaging.NewPublisher(cfg.Messaging.URL, topology, logger),
		consumer:  messaging.NewConsumer(cfg.Messaging.URL, topology, audit.Queue, logger),
		replay:    replayTask(cfg.Messaging.URL, topology, logger),
		// Governance mode can be lifted: accepted in development only.
		strict: !cfg.IsDevelopment(),
	}
}

// Run archives the events until ctx is canceled. It refuses to start when
// the bucket does not lock its objects: an audit trail that can be altered
// is worth nothing.
func (l *Listener) Run(ctx context.Context) error {
	checkCtx, cancel := context.WithTimeout(ctx, checkTimeout)
	defer cancel()
	if err := l.bucket.CheckImmutable(checkCtx, l.strict); err != nil {
		return fmt.Errorf("audit listener: %w", err)
	}
	l.logger.InfoContext(ctx, "audit listener started")
	defer l.logger.Info("audit listener stopped")

	defer func() { _ = l.publisher.Close() }()
	// Two independent readers: rejected events never slow down the others.
	var wg sync.WaitGroup
	wg.Go(func() { l.consumer.Run(ctx, Archive(l.bucket, l.publisher, l.logger)) })
	// No lock between instances: replaying an event twice is harmless.
	wg.Go(func() { periodic.NewRunner(l.logger, nil).Run(ctx, l.replay) })
	wg.Wait()
	return nil
}

// replayTask sends the events of the dead-letter queue back to the listener.
// Those still rejected return there, with an error in the logs each time.
func replayTask(url string, topology messaging.Topology, logger *slog.Logger) periodic.Task {
	return periodic.Task{
		Name:     "audit-replay",
		Interval: replayInterval,
		Timeout:  replayTimeout,
		Run: func(ctx context.Context) error {
			n, err := messaging.ReplayDead(ctx, url, topology, audit.Queue, logger)
			if n > 0 {
				logger.WarnContext(ctx, "rejected audit events replayed", slog.Int("count", n))
			}
			return err
		},
	}
}
