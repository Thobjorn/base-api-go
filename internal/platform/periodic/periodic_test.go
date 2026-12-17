package periodic_test

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"api/internal/platform/periodic"
)

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

// runFor runs the task until the given number of runs is reached, or fails
// the test after a deadline.
func runFor(t *testing.T, r *periodic.Runner, task periodic.Task, runs *atomic.Int32, want int32) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		r.Run(ctx, task)
		close(done)
	}()

	deadline := time.After(2 * time.Second)
	for runs.Load() < want {
		select {
		case <-deadline:
			cancel()
			t.Fatalf("got %d runs, want at least %d", runs.Load(), want)
		case <-time.After(5 * time.Millisecond):
		}
	}
	cancel()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Run did not return after cancellation")
	}
}

func TestRunsImmediatelyThenPeriodically(t *testing.T) {
	t.Parallel()
	var runs atomic.Int32
	task := periodic.Task{
		Name:     "count",
		Interval: 20 * time.Millisecond,
		Run: func(context.Context) error {
			runs.Add(1)
			return nil
		},
	}
	runFor(t, periodic.NewRunner(discardLogger(), nil), task, &runs, 3)
}

func TestFailuresAndPanicsDoNotStopTheTask(t *testing.T) {
	t.Parallel()
	var runs atomic.Int32
	task := periodic.Task{
		Name:     "flaky",
		Interval: 10 * time.Millisecond,
		Run: func(context.Context) error {
			switch runs.Add(1) {
			case 1:
				panic("boom")
			case 2:
				return errors.New("failure")
			}
			return nil
		},
	}
	runFor(t, periodic.NewRunner(discardLogger(), nil), task, &runs, 3)
}

func TestRunIsBoundedByTimeout(t *testing.T) {
	t.Parallel()
	var runs atomic.Int32
	task := periodic.Task{
		Name:     "slow",
		Interval: time.Hour,
		Timeout:  20 * time.Millisecond,
		Run: func(ctx context.Context) error {
			<-ctx.Done() // would block for an hour without the timeout
			runs.Add(1)
			return ctx.Err()
		},
	}
	runFor(t, periodic.NewRunner(discardLogger(), nil), task, &runs, 1)
}

// fakeLocker grants the lock only when free, and records unlocks.
type fakeLocker struct {
	mu       sync.Mutex
	held     bool
	unlocked int
}

func (l *fakeLocker) TryLock(context.Context, string) (func(), bool, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.held {
		return nil, false, nil
	}
	l.held = true
	return func() {
		l.mu.Lock()
		defer l.mu.Unlock()
		l.held = false
		l.unlocked++
	}, true, nil
}

func TestSkipsWhenLockIsHeldElsewhere(t *testing.T) {
	t.Parallel()
	locker := &fakeLocker{held: true} // another instance holds it
	var runs atomic.Int32
	task := periodic.Task{
		Name:     "locked",
		Interval: 5 * time.Millisecond,
		Run: func(context.Context) error {
			runs.Add(1)
			return nil
		},
	}

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	periodic.NewRunner(discardLogger(), locker).Run(ctx, task)

	if got := runs.Load(); got != 0 {
		t.Fatalf("task ran %d times while the lock was held elsewhere", got)
	}
}

func TestLockIsReleasedEvenOnPanic(t *testing.T) {
	t.Parallel()
	locker := &fakeLocker{}
	var runs atomic.Int32
	task := periodic.Task{
		Name:     "panics",
		Interval: 10 * time.Millisecond,
		Run: func(context.Context) error {
			runs.Add(1)
			panic("boom")
		},
	}
	runFor(t, periodic.NewRunner(discardLogger(), locker), task, &runs, 2)

	locker.mu.Lock()
	defer locker.mu.Unlock()
	if locker.held || locker.unlocked < 2 {
		t.Fatalf("lock held=%v, unlocked %d times: want released after each run", locker.held, locker.unlocked)
	}
}
