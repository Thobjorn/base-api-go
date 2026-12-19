// Package jobs holds the application's periodic tasks. Each task declares
// the small interface it needs and contains no scheduling logic: the
// periodic runner decides when it runs.
package jobs

import (
	"context"
	"log/slog"
	"time"

	"api/internal/platform/periodic"
)

// ExpiredSessionDeleter is implemented by *sessionpg.Store.
type ExpiredSessionDeleter interface {
	DeleteExpired(ctx context.Context) (int64, error)
}

// SessionCleanup deletes expired sessions every interval.
func SessionCleanup(sessions ExpiredSessionDeleter, interval time.Duration, logger *slog.Logger) periodic.Task {
	return periodic.Task{
		Name:     "session-cleanup",
		Interval: interval,
		Run: func(ctx context.Context) error {
			n, err := sessions.DeleteExpired(ctx)
			if err != nil {
				return err
			}
			logger.InfoContext(ctx, "expired sessions deleted", slog.Int64("count", n))
			return nil
		},
	}
}
