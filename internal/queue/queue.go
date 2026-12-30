package queue

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/typedock/typedock/internal/auth"
	"github.com/typedock/typedock/internal/content"
	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/db"
)

// Job represents a persistent background job stored in the `jobs` table.
type Job struct {
	ID         string `json:"id"`
	Queue      string `json:"queue"`
	Handler    string `json:"handler"`
	Payload    string `json:"payload"`
	Status     string `json:"status"`
	BatchID    string `json:"batch_id,omitempty"`
	Attempts   int    `json:"attempts"`
	RunAfter   string `json:"run_after,omitempty"`
	LeaseUntil string `json:"lease_until,omitempty"`
	WorkerID   string `json:"worker_id,omitempty"`
	LastError  string `json:"last_error,omitempty"`
	CreatedAt  string `json:"created_at"`
	UpdatedAt  string `json:"updated_at"`
}

// HandlerFunc processes a single job payload.
type HandlerFunc func(ctx context.Context, payload []byte) error

// TickResult summarizes a single worker tick run.
type TickResult struct {
	Processed             int   `json:"processed"`
	Succeeded             int   `json:"succeeded"`
	Failed                int   `json:"failed"`
	PublishedScheduled    int64 `json:"published_scheduled"`
	ExternalRefreshed     int   `json:"external_refreshed"`
	ExternalRefreshFailed int   `json:"external_refresh_failed"`
}

// Stats reports queue depth by job status.
type Stats struct {
	Pending   int `json:"pending"`
	Running   int `json:"running"`
	Completed int `json:"completed"`
	Failed    int `json:"failed"`
	Total     int `json:"total"`
}

// Queue implements a DB-backed job queue and scheduled publishing runner.
type Queue struct {
	db              *db.DB
	logger          *slog.Logger
	workerID        string
	MaxAttempts     int
	LeaseTime       time.Duration
	BackoffBase     time.Duration
	HTTPClient      *http.Client
	ExternalRefresh func(ctx context.Context) (refreshed int, failed int, err error)

	posts *content.PostService
	auth  *auth.Service

	mu            sync.RWMutex
	handlers      map[string]HandlerFunc
	periodicHooks map[string]func(ctx context.Context) error

	tickMu      sync.Mutex
	lastTickSec atomic.Int64

	lifeMu   sync.Mutex
	stopped  bool
	activeWG sync.WaitGroup
}

func New(database *db.DB, logger *slog.Logger) *Queue {
	if logger == nil {
		logger = slog.Default()
	}
	host, _ := os.Hostname()
	return &Queue{
		db:            database,
		logger:        logger,
		workerID:      fmt.Sprintf("%s-%d", host, os.Getpid()),
		MaxAttempts:   3,
		LeaseTime:     5 * time.Minute,
		BackoffBase:   30 * time.Second,
		HTTPClient:    core.NewSafeHTTPClient(10 * time.Second),
		handlers:      make(map[string]HandlerFunc),
		periodicHooks: make(map[string]func(ctx context.Context) error),
	}
}

func (q *Queue) Register(handlerName string, fn HandlerFunc) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.handlers[handlerName] = fn
}

// RegisterPeriodic registers a named periodic hook executed during Tick (both ticker and CLI queue-work).
func (q *Queue) RegisterPeriodic(name string, fn func(ctx context.Context) error) {
	if q == nil || name == "" || fn == nil {
		return
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.periodicHooks == nil {
		q.periodicHooks = make(map[string]func(ctx context.Context) error)
	}
	q.periodicHooks[name] = fn
}

// UnregisterPeriodic removes a previously registered periodic hook.
func (q *Queue) UnregisterPeriodic(name string) {
	if q == nil || name == "" {
		return
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	delete(q.periodicHooks, name)
}

// RegisterDefaults wires built-in TypeDock background job handlers.
func (q *Queue) RegisterDefaults(posts *content.PostService, authSvc *auth.Service) {
	q.posts = posts
	q.auth = authSvc

	if posts != nil {
		q.Register("scheduled:publish", func(ctx context.Context, payload []byte) error {
			_, err := posts.PublishDueScheduledContext(ctx)
			return err
		})
	}
	if authSvc != nil {
		q.Register("maintenance:prune_sessions", func(ctx context.Context, payload []byte) error {
			return errors.Join(authSvc.PruneExpiredSessions(), authSvc.PruneExpiredPasswordResetTokens())
		})
	}
	q.Register("webhook:dispatch", q.handleWebhookDispatch)
}

type webhookPayload struct {
	URL     string            `json:"url"`
	Headers map[string]string `json:"headers,omitempty"`
	Body    json.RawMessage   `json:"body,omitempty"`
}

func (q *Queue) handleWebhookDispatch(ctx context.Context, payload []byte) error {
	var wp webhookPayload
	if err := json.Unmarshal(payload, &wp); err != nil {
		return fmt.Errorf("invalid webhook payload: %w", err)
	}
	if wp.URL == "" {
		return errors.New("webhook url is required")
	}
	bodyBytes := wp.Body
	if len(bodyBytes) == 0 {
		bodyBytes = []byte("{}")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, wp.URL, bytes.NewReader(bodyBytes))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "TypeDock-Webhook/1.0")
	for k, v := range wp.Headers {
		req.Header.Set(k, v)
	}
	client := q.HTTPClient
	if client == nil {
		client = core.NewSafeHTTPClient(10 * time.Second)
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("webhook returned status %d", resp.StatusCode)
	}
	return nil
}

// Enqueue adds a job to run immediately.
func (q *Queue) Enqueue(queueName, handler string, payload any) (string, error) {
	return q.EnqueueContext(context.Background(), queueName, handler, payload)
}

// EnqueueContext adds a job to run immediately while honoring ctx cancellation/deadlines.
func (q *Queue) EnqueueContext(ctx context.Context, queueName, handler string, payload any) (string, error) {
	return q.EnqueueAtContext(ctx, queueName, handler, payload, time.Time{}, "")
}

// EnqueueAt adds a job scheduled to run at or after runAfter.
func (q *Queue) EnqueueAt(queueName, handler string, payload any, runAfter time.Time, batchID string) (string, error) {
	return q.EnqueueAtContext(context.Background(), queueName, handler, payload, runAfter, batchID)
}

// EnqueueAtContext adds a job scheduled to run at or after runAfter while honoring ctx cancellation/deadlines.
func (q *Queue) EnqueueAtContext(ctx context.Context, queueName, handler string, payload any, runAfter time.Time, batchID string) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if queueName == "" {
		queueName = "default"
	}
	if handler == "" {
		return "", errors.New("job handler is required")
	}

	var payloadStr string
	switch v := payload.(type) {
	case nil:
		payloadStr = "{}"
	case string:
		payloadStr = v
	case []byte:
		payloadStr = string(v)
	default:
		b, err := json.Marshal(v)
		if err != nil {
			return "", err
		}
		payloadStr = string(b)
	}

	var runAfterVal any
	if !runAfter.IsZero() {
		runAfterVal = core.FormatTime(runAfter)
	}
	var batchVal any
	if batchID != "" {
		batchVal = batchID
	}

	id := core.NewID()
	now := core.NowUTC()
	_, err := q.db.ExecContext(ctx, `
		INSERT INTO jobs (id, queue, handler, payload, status, batch_id, attempts, run_after, created_at, updated_at)
		VALUES (?, ?, ?, ?, 'pending', ?, 0, ?, ?, ?)
	`, id, queueName, handler, payloadStr, batchVal, runAfterVal, now, now)
	if err != nil {
		return "", err
	}
	return id, nil
}

// ClaimNext claims the next eligible pending job (recovering any expired leases first).
func (q *Queue) ClaimNext() (*Job, error) {
	nowTime := time.Now().UTC()
	now := core.FormatTime(nowTime)
	leaseUntil := core.FormatTime(nowTime.Add(q.LeaseTime))

	// Recover expired leases from crashed workers
	_, _ = q.db.Exec(`
		UPDATE jobs
		SET status = 'pending', lease_until = NULL, worker_id = NULL, updated_at = ?
		WHERE status = 'running' AND lease_until IS NOT NULL AND lease_until < ?
	`, now, now)

	row := q.db.QueryRow(`
		SELECT id, queue, handler, COALESCE(payload, ''), status, COALESCE(batch_id, ''),
		       attempts, COALESCE(run_after, ''), COALESCE(lease_until, ''), COALESCE(worker_id, ''),
		       COALESCE(last_error, ''), created_at, updated_at
		FROM jobs
		WHERE status = 'pending' AND (run_after IS NULL OR run_after = '' OR run_after <= ?)
		ORDER BY created_at ASC
		LIMIT 1
	`, now)

	job, err := scanJob(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}

	res, err := q.db.Exec(`
		UPDATE jobs
		SET status = 'running', attempts = attempts + 1, lease_until = ?, worker_id = ?, updated_at = ?
		WHERE id = ? AND status = 'pending'
	`, leaseUntil, q.workerID, now, job.ID)
	if err != nil {
		return nil, err
	}
	if aff, _ := res.RowsAffected(); aff == 0 {
		return nil, nil
	}
	job.Status = "running"
	job.Attempts++
	job.LeaseUntil = leaseUntil
	job.WorkerID = q.workerID
	job.UpdatedAt = now
	return job, nil
}

func (q *Queue) Complete(jobID string) error {
	now := core.NowUTC()
	_, err := q.db.Exec(`
		UPDATE jobs
		SET status = 'completed', lease_until = NULL, last_error = NULL, updated_at = ?
		WHERE id = ?
	`, now, jobID)
	return err
}

func (q *Queue) Fail(job *Job, jobErr error) error {
	nowTime := time.Now().UTC()
	now := core.FormatTime(nowTime)
	errMsg := ""
	if jobErr != nil {
		errMsg = jobErr.Error()
		errMsg = core.TruncateUTF8Bytes(errMsg, 2000)
	}

	if job.Attempts < q.MaxAttempts {
		delay := q.BackoffBase * time.Duration(1<<(job.Attempts-1))
		nextRun := core.FormatTime(nowTime.Add(delay))
		_, err := q.db.Exec(`
			UPDATE jobs
			SET status = 'pending', run_after = ?, lease_until = NULL, worker_id = NULL, last_error = ?, updated_at = ?
			WHERE id = ?
		`, nextRun, errMsg, now, job.ID)
		return err
	}

	_, err := q.db.Exec(`
		UPDATE jobs
		SET status = 'failed', lease_until = NULL, last_error = ?, updated_at = ?
		WHERE id = ?
	`, errMsg, now, job.ID)
	return err
}

// RunOnce claims and executes a single due job.
func (q *Queue) RunOnce(ctx context.Context) (processed bool, succeeded bool, err error) {
	job, err := q.ClaimNext()
	if err != nil || job == nil {
		return false, false, err
	}

	q.mu.RLock()
	fn, ok := q.handlers[job.Handler]
	q.mu.RUnlock()

	if !ok {
		handlerErr := fmt.Errorf("no handler registered for %q", job.Handler)
		_ = q.Fail(job, handlerErr)
		return true, false, handlerErr
	}

	runErr := fn(ctx, []byte(job.Payload))
	if runErr != nil {
		_ = q.Fail(job, runErr)
		q.logger.Warn("queue job failed", "job_id", job.ID, "handler", job.Handler, "attempt", job.Attempts, "err", runErr)
		return true, false, runErr
	}

	if err := q.Complete(job.ID); err != nil {
		return true, false, err
	}
	return true, true, nil
}

// Tick publishes due scheduled posts and processes up to maxJobs queued jobs.
func (q *Queue) Tick(ctx context.Context, maxJobs int) (TickResult, error) {
	q.tickMu.Lock()
	defer q.tickMu.Unlock()

	if maxJobs <= 0 {
		maxJobs = 10
	}
	var res TickResult

	if q.posts != nil {
		n, err := q.posts.PublishDueScheduledContext(ctx)
		res.PublishedScheduled = n
		if n > 0 {
			q.logger.Info("published scheduled posts", "count", n)
		}
		if err != nil {
			q.logger.Warn("scheduled publish check failed", "err", err)
		}
	}

	if q.ExternalRefresh != nil && ctx.Err() == nil {
		refreshed, failed, err := q.ExternalRefresh(ctx)
		res.ExternalRefreshed = refreshed
		res.ExternalRefreshFailed = failed
		if err != nil {
			q.logger.Warn("external source refresh check failed", "err", err)
		} else if refreshed > 0 || failed > 0 {
			q.logger.Info("external source scheduled refresh", "refreshed", refreshed, "failed", failed)
		}
	}

	if ctx.Err() == nil {
		q.mu.RLock()
		hooks := make(map[string]func(ctx context.Context) error, len(q.periodicHooks))
		for name, fn := range q.periodicHooks {
			hooks[name] = fn
		}
		q.mu.RUnlock()
		for name, fn := range hooks {
			if ctx.Err() != nil {
				break
			}
			if err := fn(ctx); err != nil {
				q.logger.Warn("periodic hook failed", "hook", name, "err", err)
			}
		}
	}

	for i := 0; i < maxJobs; i++ {
		if ctx.Err() != nil {
			break
		}
		processed, succeeded, _ := q.RunOnce(ctx)
		if !processed {
			break
		}
		res.Processed++
		if succeeded {
			res.Succeeded++
		} else {
			res.Failed++
		}
	}

	q.lastTickSec.Store(time.Now().Unix())
	return res, nil
}

func (q *Queue) tryStartAsync() bool {
	if q == nil {
		return false
	}
	q.lifeMu.Lock()
	defer q.lifeMu.Unlock()
	if q.stopped {
		return false
	}
	q.activeWG.Add(1)
	return true
}

// StopNewTicks prevents any new background ticker or piggyback ticks from starting.
// Already-started ticks continue until completion and can be awaited with WaitInFlight.
func (q *Queue) StopNewTicks() {
	if q == nil {
		return
	}
	q.lifeMu.Lock()
	q.stopped = true
	q.lifeMu.Unlock()
}

// WaitInFlight stops new ticks and waits until all already-started ticker and piggyback ticks
// return, or returns ctx.Err() if ctx expires first.
func (q *Queue) WaitInFlight(ctx context.Context) error {
	if q == nil {
		return nil
	}
	q.StopNewTicks()
	done := make(chan struct{})
	go func() {
		q.activeWG.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// StartBackgroundTicker periodically runs Tick in standalone HTTP mode until ctx is cancelled
// or StopNewTicks is called.
func (q *Queue) StartBackgroundTicker(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = 30 * time.Second
	}
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if ctx.Err() != nil {
					return
				}
				if !q.tryStartAsync() {
					return
				}
				func() {
					defer q.activeWG.Done()
					tickCtx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
					defer cancel()
					if _, err := q.Tick(tickCtx, 20); err != nil {
						q.logger.Warn("background queue tick failed", "err", err)
					}
					if q.auth != nil {
						if err := q.auth.PruneExpiredSessions(); err != nil {
							q.logger.Warn("prune expired sessions failed", "err", err)
						}
						if err := q.auth.PruneExpiredPasswordResetTokens(); err != nil {
							q.logger.Warn("prune expired password reset tokens failed", "err", err)
						}
					}
				}()
			}
		}
	}()
}

// PiggybackMiddleware triggers a lightweight throttled tick at most once per interval.
// Useful in FastCGI / shared hosting environments where cron may not be configured.
func (q *Queue) PiggybackMiddleware(interval time.Duration) func(http.Handler) http.Handler {
	if interval <= 0 {
		interval = 60 * time.Second
	}
	intervalSec := int64(interval.Seconds())
	if intervalSec < 1 {
		intervalSec = 1
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			nowSec := time.Now().Unix()
			last := q.lastTickSec.Load()
			if nowSec-last >= intervalSec && q.lastTickSec.CompareAndSwap(last, nowSec) {
				if q.tryStartAsync() {
					go func() {
						defer q.activeWG.Done()
						ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
						defer cancel()
						if _, err := q.Tick(ctx, 5); err != nil {
							q.logger.Warn("piggyback queue tick failed", "err", err)
						}
					}()
				}
			}
			next.ServeHTTP(w, r)
		})
	}
}

func (q *Queue) ListJobs(limit int) ([]*Job, error) {
	if limit <= 0 {
		limit = 100
	}
	rows, err := q.db.Query(`
		SELECT id, queue, handler, COALESCE(payload, ''), status, COALESCE(batch_id, ''),
		       attempts, COALESCE(run_after, ''), COALESCE(lease_until, ''), COALESCE(worker_id, ''),
		       COALESCE(last_error, ''), created_at, updated_at
		FROM jobs
		ORDER BY created_at DESC
		LIMIT ?
	`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []*Job
	for rows.Next() {
		j, err := scanJob(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, j)
	}
	return out, rows.Err()
}

func (q *Queue) Stats() (Stats, error) {
	rows, err := q.db.Query(`SELECT status, COUNT(*) FROM jobs GROUP BY status`)
	if err != nil {
		return Stats{}, err
	}
	defer rows.Close()

	var st Stats
	for rows.Next() {
		var status string
		var cnt int
		if err := rows.Scan(&status, &cnt); err != nil {
			return Stats{}, err
		}
		switch status {
		case "pending":
			st.Pending = cnt
		case "running":
			st.Running = cnt
		case "completed":
			st.Completed = cnt
		case "failed":
			st.Failed = cnt
		}
		st.Total += cnt
	}
	return st, rows.Err()
}

func (q *Queue) RetryFailed() (int64, error) {
	now := core.NowUTC()
	res, err := q.db.Exec(`
		UPDATE jobs
		SET status = 'pending', attempts = 0, run_after = NULL, lease_until = NULL, last_error = NULL, updated_at = ?
		WHERE status = 'failed'
	`, now)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

func (q *Queue) ClearCompleted() (int64, error) {
	res, err := q.db.Exec(`DELETE FROM jobs WHERE status = 'completed'`)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

func scanJob(scanner interface{ Scan(dest ...any) error }) (*Job, error) {
	var j Job
	if err := scanner.Scan(
		&j.ID, &j.Queue, &j.Handler, &j.Payload, &j.Status, &j.BatchID,
		&j.Attempts, &j.RunAfter, &j.LeaseUntil, &j.WorkerID,
		&j.LastError, &j.CreatedAt, &j.UpdatedAt,
	); err != nil {
		return nil, err
	}
	return &j, nil
}
