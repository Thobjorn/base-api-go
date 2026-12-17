// Package periodic runs background tasks at a fixed interval, inside the
// application process. It knows nothing about the tasks themselves: it only
// provides the scheduling guarantees every task needs.
//
// Guarantees:
//   - a first run right away, then one run per interval;
//   - runs never overlap: a run longer than the interval skips the missed ticks;
//   - each run is bounded by a timeout;
//   - a failing or panicking run is logged and never stops the task;
//   - with a Locker, a task runs on a single instance at a time;
//   - the task stops when its context is cancelled.
package periodic

import (
	"context"
	"fmt"
	"log/slog"
	"runtime/debug"
	"time"
)

// Task is a unit of periodic work.
type Task struct {
	// Name identifies the task in logs and is the key of its lock.
	Name string
	// Interval is the time between the start of two runs.
	Interval time.Duration
	// Timeout bounds a single run. Zero means Interval.
	Timeout time.Duration
	// Run does the work. It must honour ctx cancellation.
	Run func(ctx context.Context) error
}

// Locker ensures a task runs on a single instance at a time.
type Locker interface {
	// TryLock returns ok=false, without error, when another instance holds
	// the lock. unlock must be called once the run is over.
	TryLock(ctx context.Context, name string) (unlock func(), ok bool, err error)
}

// Runner runs tasks.
type Runner struct {
	logger *slog.Logger
	locker Locker
}

// NewRunner builds a runner. locker may be nil when a single instance runs
// (local development, tests): tasks then run without coordination.
func NewRunner(logger *slog.Logger, locker Locker) *Runner {
	return &Runner{logger: logger, locker: locker}
}

// Run executes the task right away, then every interval, until ctx is
// cancelled. It blocks: start it in its own goroutine (an errgroup member).
func (r *Runner) Run(ctx context.Context, t Task) {
	logger := r.logger.With(slog.String("task", t.Name))
	logger.InfoContext(ctx, "periodic task started", slog.Duration("interval", t.Interval))
	defer logger.Info("periodic task stopped")

	ticker := time.NewTicker(t.Interval)
	defer ticker.Stop()

	for {
		r.runOnce(ctx, t)

		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (r *Runner) runOnce(ctx context.Context, t Task) {
	if ctx.Err() != nil {
		return
	}
	logger := r.logger.With(slog.String("task", t.Name))

	// Registered first, so it runs last: the lock is released and the
	// context cancelled even when the task panics.
	defer func() {
		if rv := recover(); rv != nil {
			logger.ErrorContext(ctx, "periodic task panicked",
				slog.String("panic", fmt.Sprint(rv)),
				slog.String("stack", string(debug.Stack())),
			)
		}
	}()

	timeout := t.Timeout
	if timeout <= 0 {
		timeout = t.Interval
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	if r.locker != nil {
		unlock, ok, err := r.locker.TryLock(runCtx, t.Name)
		if err != nil {
			logger.WarnContext(ctx, "periodic task lock failed", slog.Any("error", err))
			return
		}
		if !ok {
			logger.DebugContext(ctx, "periodic task skipped: running on another instance")
			return
		}
		defer unlock()
	}

	start := time.Now()
	if err := t.Run(runCtx); err != nil {
		logger.ErrorContext(ctx, "periodic task failed",
			slog.Any("error", err),
			slog.Duration("duration", time.Since(start)),
		)
		return
	}
	// Info level: each successful run is visible in production logs, so a
	// task that silently stopped running can be noticed.
	logger.InfoContext(ctx, "periodic task completed", slog.Duration("duration", time.Since(start)))
}
