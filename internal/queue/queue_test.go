package queue

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/typedock/typedock/internal/auth"
	"github.com/typedock/typedock/internal/content"
	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/db"
)

func setupQueueTestDB(t *testing.T) (*db.DB, *content.PostService, *auth.Service, string) {
	t.Helper()
	tmp := t.TempDir()
	cfg := &core.Config{
		DBDriver:     "sqlite",
		DBSQLitePath: filepath.Join(tmp, "queue.db"),
	}
	database, err := db.Open(cfg)
	if err != nil {
		t.Fatalf("db open: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })
	if _, err := database.Migrate(); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	adminID, err := database.SeedInitial(db.SeedOptions{
		SiteName:      "Queue Test",
		AdminEmail:    "admin@example.com",
		AdminName:     "Admin",
		AdminPassword: "password123",
	})
	if err != nil {
		t.Fatalf("seed: %v", err)
	}
	return database, content.NewPostService(database), auth.NewService(database, "secret"), adminID
}

func TestQueueEnqueueRunRetryAndScheduledPublish(t *testing.T) {
	database, postSvc, authSvc, adminID := setupQueueTestDB(t)
	q := New(database, nil)
	q.MaxAttempts = 2
	q.BackoffBase = 1 * time.Second
	q.RegisterDefaults(postSvc, authSvc)

	var handled []string
	q.Register("demo:echo", func(ctx context.Context, payload []byte) error {
		var m map[string]string
		_ = json.Unmarshal(payload, &m)
		handled = append(handled, m["msg"])
		return nil
	})

	var failCalls int
	q.Register("demo:flaky", func(ctx context.Context, payload []byte) error {
		failCalls++
		return errors.New("boom")
	})

	// 1. Enqueue an immediate job and a future delayed job
	if _, err := q.Enqueue("default", "demo:echo", map[string]string{"msg": "hello"}); err != nil {
		t.Fatalf("enqueue echo: %v", err)
	}
	if _, err := q.EnqueueAt("default", "demo:echo", map[string]string{"msg": "later"}, time.Now().UTC().Add(1*time.Hour), ""); err != nil {
		t.Fatalf("enqueue delayed: %v", err)
	}
	if _, err := q.Enqueue("default", "demo:flaky", nil); err != nil {
		t.Fatalf("enqueue flaky: %v", err)
	}

	// 2. Create a past-due scheduled post and a future scheduled post
	pastPost, err := postSvc.Create(content.PostInput{
		Title:       "Past Due Post",
		Slug:        "past-due-post",
		PostType:    "post",
		Status:      "scheduled",
		AuthorID:    adminID,
		ScheduledAt: time.Now().UTC().Add(-5 * time.Minute).Format(time.RFC3339),
	})
	if err != nil {
		t.Fatalf("create past scheduled post: %v", err)
	}
	futurePost, err := postSvc.Create(content.PostInput{
		Title:       "Future Post",
		Slug:        "future-post",
		PostType:    "post",
		Status:      "scheduled",
		AuthorID:    adminID,
		ScheduledAt: time.Now().UTC().Add(2 * time.Hour).Format(time.RFC3339),
	})
	if err != nil {
		t.Fatalf("create future scheduled post: %v", err)
	}

	// 3. First tick: publishes pastPost, runs echo + first attempt of flaky
	res, err := q.Tick(context.Background(), 10)
	if err != nil {
		t.Fatalf("tick 1: %v", err)
	}
	if res.PublishedScheduled != 1 {
		t.Fatalf("expected 1 scheduled post published, got %d", res.PublishedScheduled)
	}
	if len(handled) != 1 || handled[0] != "hello" {
		t.Fatalf("unexpected handled msgs: %+v", handled)
	}
	if failCalls != 1 {
		t.Fatalf("expected failCalls=1, got %d", failCalls)
	}

	// Verify post statuses
	p1, _ := postSvc.GetByID(pastPost.ID)
	p2, _ := postSvc.GetByID(futurePost.ID)
	if p1.Status != "published" {
		t.Fatalf("expected pastPost published, got %s", p1.Status)
	}
	if p2.Status != "scheduled" {
		t.Fatalf("expected futurePost still scheduled, got %s", p2.Status)
	}

	// 4. Wait past backoff (10ms) and run second tick -> flaky exhausts MaxAttempts=2 -> failed
	time.Sleep(1100 * time.Millisecond) // RFC3339 second precision
	_, err = q.Tick(context.Background(), 10)
	if err != nil {
		t.Fatalf("tick 2: %v", err)
	}
	if failCalls != 2 {
		t.Fatalf("expected failCalls=2, got %d", failCalls)
	}

	stats, err := q.Stats()
	if err != nil {
		t.Fatalf("stats: %v", err)
	}
	if stats.Completed != 1 || stats.Failed != 1 || stats.Pending != 1 {
		t.Fatalf("unexpected stats: %+v", stats)
	}

	// 5. RetryFailed & ClearCompleted
	retried, err := q.RetryFailed()
	if err != nil || retried != 1 {
		t.Fatalf("retry failed: retried=%d err=%v", retried, err)
	}
	cleared, err := q.ClearCompleted()
	if err != nil || cleared != 1 {
		t.Fatalf("clear completed: cleared=%d err=%v", cleared, err)
	}
}

func TestWebhookDispatchAndPiggybackMiddleware(t *testing.T) {
	database, postSvc, authSvc, _ := setupQueueTestDB(t)
	q := New(database, nil)
	q.RegisterDefaults(postSvc, authSvc)

	var called atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	q.HTTPClient = srv.Client()

	if _, err := q.Enqueue("webhooks", "webhook:dispatch", map[string]any{
		"url":  srv.URL,
		"body": map[string]string{"event": "post.published"},
	}); err != nil {
		t.Fatalf("enqueue webhook: %v", err)
	}

	mw := q.PiggybackMiddleware(10 * time.Second)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	rec := httptest.NewRecorder()
	mw.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))

	// Wait briefly for the async piggyback goroutine to dispatch the webhook
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if called.Load() > 0 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if called.Load() != 1 {
		t.Fatalf("expected webhook called once via piggyback, got %d", called.Load())
	}
}
