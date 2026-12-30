package queue

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/db"
)

func openTestQueueDB(t *testing.T) *db.DB {
	t.Helper()
	cfg := core.DefaultConfig(t.TempDir())
	cfg.DBDriver = "sqlite"
	cfg.DBSQLitePath = ":memory:"
	database, err := db.Open(cfg)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	if _, err := database.Migrate(); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })
	return database
}

func TestWaitInFlightWaitsForActiveTickAndStopsNewTicks(t *testing.T) {
	database := openTestQueueDB(t)
	q := New(database, nil)

	started := make(chan struct{})
	release := make(chan struct{})
	var runs atomic.Int32
	q.RegisterPeriodic("slow-hook", func(ctx context.Context) error {
		if runs.Add(1) == 1 {
			close(started)
			<-release
		}
		return nil
	})

	tickCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	q.StartBackgroundTicker(tickCtx, 10*time.Millisecond)

	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for background ticker to start")
	}

	// Cancel ticker and start waiting for in-flight tick.
	cancel()
	waitDone := make(chan error, 1)
	go func() {
		waitCtx, wCancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer wCancel()
		waitDone <- q.WaitInFlight(waitCtx)
	}()

	// Ensure WaitInFlight is actually waiting while hook is blocked.
	select {
	case err := <-waitDone:
		t.Fatalf("WaitInFlight returned early while tick still active: %v", err)
	case <-time.After(50 * time.Millisecond):
	}

	// Piggyback requests after StopNewTicks must not spawn new ticks.
	mw := q.PiggybackMiddleware(1 * time.Second)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	rec := httptest.NewRecorder()
	mw.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))

	close(release)
	select {
	case err := <-waitDone:
		if err != nil {
			t.Fatalf("WaitInFlight returned error: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("WaitInFlight did not return after tick finished")
	}
	if got := runs.Load(); got != 1 {
		t.Fatalf("expected exactly 1 tick run after StopNewTicks, got %d", got)
	}
}

func TestWaitInFlightTimesOutWithoutHanging(t *testing.T) {
	database := openTestQueueDB(t)
	q := New(database, nil)

	started := make(chan struct{})
	release := make(chan struct{})
	defer close(release)
	q.RegisterPeriodic("blocked", func(ctx context.Context) error {
		select {
		case <-started:
		default:
			close(started)
		}
		<-release
		return nil
	})

	tickCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	q.StartBackgroundTicker(tickCtx, 10*time.Millisecond)
	<-started

	shortCtx, sCancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
	defer sCancel()
	start := time.Now()
	err := q.WaitInFlight(shortCtx)
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("expected deadline exceeded error when tick stays blocked")
	}
	if elapsed > 500*time.Millisecond {
		t.Fatalf("WaitInFlight blocked too long after timeout: %v", elapsed)
	}
}

func TestWaitInFlightRaceWithConcurrentPiggybackRegistrations(t *testing.T) {
	database := openTestQueueDB(t)
	q := New(database, nil)
	q.RegisterPeriodic("fast", func(ctx context.Context) error {
		time.Sleep(5 * time.Millisecond)
		return nil
	})

	mw := q.PiggybackMiddleware(1 * time.Second)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				q.lastTickSec.Store(0)
				rec := httptest.NewRecorder()
				mw.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
			}
		}()
	}

	time.Sleep(5 * time.Millisecond)
	waitCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := q.WaitInFlight(waitCtx); err != nil {
		t.Fatalf("WaitInFlight failed under concurrent piggyback load: %v", err)
	}
	wg.Wait()
}
