package relay

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// The wall-clock schedule must rotate once the on-chain snapshot is older than
// the interval, even when the monotonic timer that the old schedule armed for a
// full interval has not elapsed. Virtual time advances both clocks together, so
// the freeze itself is modelled by the snapshot already being old when the loop
// starts and by the due time being reported from the wall clock on every check.
func TestPeriodicUpdateLoop_WallClockRotatesWhenSnapshotAgeReachesInterval(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		old := periodicDueCheckInterval
		periodicDueCheckInterval = time.Minute
		defer func() { periodicDueCheckInterval = old }()

		interval := 24 * time.Hour
		// The snapshot was pinned 23h of wall-clock time ago.
		var mu sync.Mutex // dueAt and rotatedAt are shared with the loop goroutine
		dueAt := time.Now().Add(time.Hour)
		firstDue := dueAt
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		var calls atomic.Int32
		var rotatedAt time.Time
		m := NewModule("test", "client-0", &mockSource{}, &mockDest{}, &mockBuilder{},
			WithPeriodicUpdate(interval, interval, func(context.Context) error {
				// Every rotation re-pins the snapshot, so the next one is due an
				// interval later.
				mu.Lock()
				defer mu.Unlock()
				if calls.Add(1) == 1 {
					rotatedAt = time.Now()
				}
				dueAt = time.Now().Add(interval)
				return nil
			}),
			WithPeriodicDueIn(func(context.Context) (time.Duration, error) {
				mu.Lock()
				defer mu.Unlock()
				return max(time.Until(dueAt), 0), nil
			}),
		)
		done := make(chan struct{})
		go func() { m.periodicUpdateLoop(ctx); close(done) }()

		time.Sleep(59 * time.Minute)
		synctest.Wait()
		if n := calls.Load(); n != 0 {
			t.Fatalf("rotated %d times before the snapshot reached the interval", n)
		}
		time.Sleep(2 * time.Minute)
		synctest.Wait()
		if n := calls.Load(); n != 1 {
			t.Fatalf("rotations = %d, want 1 once the snapshot age reached the interval", n)
		}
		mu.Lock()
		late := rotatedAt.Sub(firstDue)
		mu.Unlock()
		if late > periodicDueCheckInterval {
			t.Fatalf("rotation ran %s after it was due", late)
		}
		// Not due again until a full interval after the rotation.
		time.Sleep(interval - 4*time.Minute)
		synctest.Wait()
		if n := calls.Load(); n != 1 {
			t.Fatalf("rotations = %d, want no second rotation before the next interval", n)
		}
		time.Sleep(6 * time.Minute)
		synctest.Wait()
		if n := calls.Load(); n != 2 {
			t.Fatalf("rotations = %d, want the next rotation one interval later", n)
		}
		cancel()
		<-done
	})
}

// A rotation that is already overdue (for instance because the VM was frozen
// past the deadline) runs on the first pass, without waiting for a tick.
func TestPeriodicUpdateLoop_WallClockRotatesOverdueSnapshotImmediately(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		var first time.Time
		var calls atomic.Int32
		m := NewModule("test", "client-0", &mockSource{}, &mockDest{}, &mockBuilder{},
			WithPeriodicUpdate(24*time.Hour, 24*time.Hour, func(context.Context) error {
				if calls.Add(1) == 1 {
					first = time.Now()
				}
				return nil
			}),
			WithPeriodicDueIn(func(context.Context) (time.Duration, error) {
				if calls.Load() == 0 {
					return 0, nil
				}
				return 24 * time.Hour, nil
			}),
		)
		done := make(chan struct{})
		go func() { m.periodicUpdateLoop(ctx); close(done) }()
		synctest.Wait()
		if calls.Load() != 1 || !first.Equal(start) {
			t.Fatalf("calls=%d first=%s after start, want one immediate rotation", calls.Load(), first.Sub(start))
		}
		cancel()
		<-done
	})
}

// A failing rotation keeps its exponential backoff instead of being retried on
// every wall-clock check, and an unreadable freshness is treated as due.
func TestPeriodicUpdateLoop_WallClockFailureBacksOff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		var attempts []time.Time
		m := NewModule("test", "client-0", &mockSource{}, &mockDest{}, &mockBuilder{},
			WithPeriodicUpdate(24*time.Hour, 0, func(context.Context) error {
				attempts = append(attempts, time.Now())
				return errors.New("rotation reverted")
			}),
			WithPeriodicDueIn(func(context.Context) (time.Duration, error) {
				return 0, errors.New("rpc unavailable")
			}),
		)
		done := make(chan struct{})
		go func() { m.periodicUpdateLoop(ctx); close(done) }()
		time.Sleep(8 * time.Minute)
		synctest.Wait()
		cancel()
		<-done
		// 0, +1m, +2m, +4m: four attempts, not one per check tick.
		if len(attempts) != 4 {
			t.Fatalf("attempts=%d (%v), want 4 with 1m/2m/4m backoff", len(attempts), attempts)
		}
		for i, want := range []time.Duration{time.Minute, 2 * time.Minute, 4 * time.Minute} {
			if gap := attempts[i+1].Sub(attempts[i]); gap != want {
				t.Fatalf("retry gap %d = %s, want %s", i, gap, want)
			}
		}
	})
}
