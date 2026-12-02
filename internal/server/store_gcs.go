package server

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/tvaroska/deskdrop/internal/contract"
)

const (
	maxGCSStateBytes             = 16 * 1024 * 1024
	defaultGCSMaxRetries         = 8
	defaultGCSRetryBaseDelay     = 15 * time.Millisecond
	defaultGCSRateLimitBaseDelay = 500 * time.Millisecond
	defaultGCSTransientBaseDelay = 100 * time.Millisecond
	maxGCSRetryAfter             = 5 * time.Second
	defaultWorkerHeartbeatTTLMax = 30 * time.Second
)

var errGCSPreconditionFailed = errors.New("gcs state generation conflict")

type gcsHTTPError struct {
	Op         string
	StatusCode int
	RetryAfter time.Duration
	Body       string
}

func (e *gcsHTTPError) Error() string {
	return fmt.Sprintf("gcs state %s HTTP %d: %s", e.Op, e.StatusCode, e.Body)
}

func (e *gcsHTTPError) isRetryable() bool {
	switch e.StatusCode {
	case http.StatusTooManyRequests,
		http.StatusRequestTimeout,
		http.StatusInternalServerError,
		http.StatusBadGateway,
		http.StatusServiceUnavailable,
		http.StatusGatewayTimeout:
		return true
	default:
		return false
	}
}

func parseRetryAfter(raw string) time.Duration {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0
	}
	if secs, err := strconv.Atoi(raw); err == nil {
		if secs <= 0 {
			return 0
		}
		d := time.Duration(secs) * time.Second
		if d > maxGCSRetryAfter {
			return maxGCSRetryAfter
		}
		return d
	}
	if t, err := http.ParseTime(raw); err == nil {
		d := time.Until(t)
		if d <= 0 {
			return 0
		}
		if d > maxGCSRetryAfter {
			return maxGCSRetryAfter
		}
		return d
	}
	return 0
}

func isRetryableGCSErr(err error) bool {
	if errors.Is(err, errGCSPreconditionFailed) {
		return true
	}
	var httpErr *gcsHTTPError
	return errors.As(err, &httpErr) && httpErr.isRetryable()
}

func sleepWithContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// GCSStore persists control-plane state in a single Google Cloud Storage JSON
// object using ETag conditional reads (If-None-Match) and ifGenerationMatch
// optimistic concurrency so stateless multi-replica pods run zero-downtime HA.
type GCSStore struct {
	Bucket                  string
	Object                  string
	BaseURL                 string
	TokenURL                string
	CredentialsFile         string
	AccessToken             string
	HTTPClient              *http.Client
	MaxRetries              int
	RetryBaseDelay          time.Duration
	RateLimitRetryBaseDelay time.Duration
	TransientRetryBaseDelay time.Duration
	WorkerHeartbeatRefresh  time.Duration

	tokenOnce sync.Once
	tokens    GCPTokenSource

	ioMu       sync.Mutex
	cachedSnap storeSnapshot
	cachedGen  string
	cachedETag string
	hasCached  bool
}

var _ Store = (*GCSStore)(nil)

// NewGCSStore builds an uninitialized GCSStore targeting gs://<bucket>/<object>.
func NewGCSStore(bucket, object string) *GCSStore {
	return &GCSStore{
		Bucket:                  strings.TrimSpace(bucket),
		Object:                  strings.TrimLeft(strings.TrimSpace(object), "/"),
		HTTPClient:              &http.Client{Timeout: 20 * time.Second},
		MaxRetries:              defaultGCSMaxRetries,
		RetryBaseDelay:          defaultGCSRetryBaseDelay,
		RateLimitRetryBaseDelay: defaultGCSRateLimitBaseDelay,
		TransientRetryBaseDelay: defaultGCSTransientBaseDelay,
		WorkerHeartbeatRefresh:  defaultWorkerHeartbeatTTLMax,
	}
}

// OpenGCSStore validates bucket/object configuration and performs an initial
// strongly consistent load from Cloud Storage (treating 404 as empty state).
func OpenGCSStore(ctx context.Context, bucket, object string) (*GCSStore, error) {
	gs := NewGCSStore(bucket, object)
	if gs.Bucket == "" || gs.Object == "" {
		return nil, errors.New("gcs bucket and state object are required")
	}
	if err := gs.Ping(ctx); err != nil {
		return nil, err
	}
	return gs, nil
}

func (g *GCSStore) baseURL() string {
	if s := strings.TrimRight(strings.TrimSpace(g.BaseURL), "/"); s != "" {
		return s
	}
	return "https://storage.googleapis.com"
}

func (g *GCSStore) client() *http.Client {
	if g.HTTPClient != nil {
		return g.HTTPClient
	}
	return http.DefaultClient
}

func (g *GCSStore) maxRetries() int {
	if g.MaxRetries > 0 {
		return g.MaxRetries
	}
	return defaultGCSMaxRetries
}

func (g *GCSStore) retryBaseDelay() time.Duration {
	if g.RetryBaseDelay > 0 {
		return g.RetryBaseDelay
	}
	return defaultGCSRetryBaseDelay
}

func (g *GCSStore) rateLimitRetryBaseDelay() time.Duration {
	if g.RateLimitRetryBaseDelay > 0 {
		return g.RateLimitRetryBaseDelay
	}
	return defaultGCSRateLimitBaseDelay
}

func (g *GCSStore) transientRetryBaseDelay() time.Duration {
	if g.TransientRetryBaseDelay > 0 {
		return g.TransientRetryBaseDelay
	}
	return defaultGCSTransientBaseDelay
}

func (g *GCSStore) backoffDelay(err error, attempt int) time.Duration {
	if errors.Is(err, errGCSPreconditionFailed) {
		base := g.retryBaseDelay()
		delay := base * (1 << min(attempt, 4))
		capDelay := max(250*time.Millisecond, base)
		if delay > capDelay {
			delay = capDelay
		}
		return delay + gcsRetryJitter(base)
	}
	var httpErr *gcsHTTPError
	if errors.As(err, &httpErr) {
		var base, capDelay time.Duration
		if httpErr.StatusCode == http.StatusTooManyRequests {
			base = g.rateLimitRetryBaseDelay()
			capDelay = max(3*time.Second, base)
		} else {
			base = g.transientRetryBaseDelay()
			capDelay = max(time.Second, base)
		}
		delay := base * (1 << min(attempt, 3))
		if delay > capDelay {
			delay = capDelay
		}
		delay += gcsRetryJitter(base)
		if httpErr.RetryAfter > delay {
			delay = httpErr.RetryAfter
		}
		return delay
	}
	return g.retryBaseDelay()
}

func (g *GCSStore) workerHeartbeatRefresh() time.Duration {
	if g.WorkerHeartbeatRefresh > 0 {
		return g.WorkerHeartbeatRefresh
	}
	return defaultWorkerHeartbeatTTLMax
}

func (g *GCSStore) token(ctx context.Context) (string, error) {
	g.tokenOnce.Do(func() {
		g.tokens = GCPTokenSource{
			AccessToken:     g.AccessToken,
			CredentialsFile: g.CredentialsFile,
			TokenURL:        g.TokenURL,
			HTTPClient:      g.client(),
		}
	})
	if tok := strings.TrimSpace(g.AccessToken); tok != "" {
		return tok, nil
	}
	return g.tokens.Token(ctx)
}

func gcsRetryJitter(base time.Duration) time.Duration {
	if base <= 0 {
		return 0
	}
	var raw [1]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return 0
	}
	return time.Duration(int64(raw[0]) * int64(base) / 512)
}

func (g *GCSStore) loadFreshLocked(ctx context.Context, forceUnconditional bool) (storeSnapshot, string, error) {
	if g.Bucket == "" || g.Object == "" {
		return storeSnapshot{}, "", errors.New("gcs bucket and state object are required")
	}
	tok, err := g.token(ctx)
	if err != nil {
		return storeSnapshot{}, "", err
	}
	u := fmt.Sprintf(
		"%s/storage/v1/b/%s/o/%s?alt=media",
		g.baseURL(),
		url.PathEscape(g.Bucket),
		url.PathEscape(g.Object),
	)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return storeSnapshot{}, "", err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	if !forceUnconditional && g.hasCached && g.cachedETag != "" {
		req.Header.Set("If-None-Match", g.cachedETag)
	}

	resp, err := g.client().Do(req)
	if err != nil {
		return storeSnapshot{}, "", err
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotModified && g.hasCached {
		return g.cachedSnap, g.cachedGen, nil
	}
	if resp.StatusCode == http.StatusNotFound {
		g.cachedSnap = storeSnapshot{}
		g.cachedGen = "0"
		g.cachedETag = ""
		g.hasCached = true
		return storeSnapshot{}, "0", nil
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxGCSStateBytes+1))
	if err != nil {
		return storeSnapshot{}, "", err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return storeSnapshot{}, "", &gcsHTTPError{
			Op:         "get",
			StatusCode: resp.StatusCode,
			RetryAfter: parseRetryAfter(resp.Header.Get("Retry-After")),
			Body:       strings.TrimSpace(string(raw)),
		}
	}
	if len(raw) > maxGCSStateBytes {
		return storeSnapshot{}, "", fmt.Errorf("gcs state object exceeds %d bytes", maxGCSStateBytes)
	}

	var snap storeSnapshot
	if len(bytes.TrimSpace(raw)) > 0 {
		if err := json.Unmarshal(raw, &snap); err != nil {
			return storeSnapshot{}, "", fmt.Errorf("decode gcs state %s: %w", g.Object, err)
		}
	}
	gen := strings.TrimSpace(resp.Header.Get("X-Goog-Generation"))
	etag := strings.TrimSpace(resp.Header.Get("ETag"))
	g.cachedSnap = snap
	g.cachedGen = gen
	g.cachedETag = etag
	g.hasCached = true
	return snap, gen, nil
}

func (g *GCSStore) saveSnapshotLocked(ctx context.Context, snap storeSnapshot, expectedGen string) error {
	data, err := json.MarshalIndent(snap, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	if len(data) > maxGCSStateBytes {
		return fmt.Errorf("encoded gcs state (%d bytes) exceeds %d bytes", len(data), maxGCSStateBytes)
	}
	tok, err := g.token(ctx)
	if err != nil {
		return err
	}
	u := fmt.Sprintf(
		"%s/upload/storage/v1/b/%s/o?uploadType=media&name=%s",
		g.baseURL(),
		url.PathEscape(g.Bucket),
		url.QueryEscape(g.Object),
	)
	if strings.TrimSpace(expectedGen) != "" {
		u += "&ifGenerationMatch=" + url.QueryEscape(expectedGen)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(data))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Content-Type", "application/json")

	resp, err := g.client().Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 8192))
	if resp.StatusCode == http.StatusPreconditionFailed {
		g.hasCached = false
		g.cachedETag = ""
		g.cachedGen = ""
		return fmt.Errorf("%w: %s", errGCSPreconditionFailed, strings.TrimSpace(string(respBody)))
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return &gcsHTTPError{
			Op:         "put",
			StatusCode: resp.StatusCode,
			RetryAfter: parseRetryAfter(resp.Header.Get("Retry-After")),
			Body:       strings.TrimSpace(string(respBody)),
		}
	}

	newGen := strings.TrimSpace(resp.Header.Get("X-Goog-Generation"))
	newETag := strings.TrimSpace(resp.Header.Get("ETag"))
	if newGen == "" || newETag == "" {
		var meta struct {
			Generation string `json:"generation"`
			ETag       string `json:"etag"`
		}
		if json.Unmarshal(respBody, &meta) == nil {
			if newGen == "" {
				newGen = strings.TrimSpace(meta.Generation)
			}
			if newETag == "" {
				newETag = strings.TrimSpace(meta.ETag)
			}
		}
	}
	g.cachedSnap = snap
	g.cachedGen = newGen
	g.cachedETag = newETag
	g.hasCached = true
	return nil
}

func (g *GCSStore) loadWithRetry(ctx context.Context, maxAttempts int) (storeSnapshot, string, error) {
	if maxAttempts < 1 {
		maxAttempts = 1
	}
	var lastErr error
	for attempt := 0; attempt < maxAttempts; attempt++ {
		g.ioMu.Lock()
		snap, gen, err := g.loadFreshLocked(ctx, false)
		g.ioMu.Unlock()
		if err == nil {
			return snap, gen, nil
		}
		lastErr = err
		if !isRetryableGCSErr(err) || attempt == maxAttempts-1 {
			return storeSnapshot{}, "", err
		}
		if serr := sleepWithContext(ctx, g.backoffDelay(err, attempt)); serr != nil {
			return storeSnapshot{}, "", serr
		}
	}
	return storeSnapshot{}, "", lastErr
}

func (g *GCSStore) readMem(ctx context.Context) (*MemoryStore, error) {
	snap, _, err := g.loadWithRetry(ctx, min(g.maxRetries(), 3))
	if err != nil {
		return nil, err
	}
	mem := NewMemoryStore()
	mem.importSnapshot(snap)
	return mem, nil
}

func (g *GCSStore) mutate(ctx context.Context, fn func(mem *MemoryStore) (bool, error)) error {
	maxAttempts := g.maxRetries()
	var lastErr error

	for attempt := 0; attempt < maxAttempts; attempt++ {
		g.ioMu.Lock()
		snap, gen, err := g.loadFreshLocked(ctx, attempt > 0)
		if err != nil {
			g.ioMu.Unlock()
			lastErr = err
			if !isRetryableGCSErr(err) || attempt == maxAttempts-1 {
				return err
			}
			if serr := sleepWithContext(ctx, g.backoffDelay(err, attempt)); serr != nil {
				return serr
			}
			continue
		}
		mem := NewMemoryStore()
		mem.importSnapshot(snap)
		changed, merr := fn(mem)
		if merr != nil || !changed {
			g.ioMu.Unlock()
			return merr
		}
		nextSnap := mem.exportSnapshot()
		saveErr := g.saveSnapshotLocked(ctx, nextSnap, gen)
		g.ioMu.Unlock()
		if saveErr == nil {
			return nil
		}
		lastErr = saveErr
		if !isRetryableGCSErr(saveErr) || attempt == maxAttempts-1 {
			return saveErr
		}
		if serr := sleepWithContext(ctx, g.backoffDelay(saveErr, attempt)); serr != nil {
			return serr
		}
	}
	if lastErr != nil {
		return lastErr
	}
	return errGCSPreconditionFailed
}

func (g *GCSStore) Ping(ctx context.Context) error {
	_, _, err := g.loadWithRetry(ctx, 2)
	return err
}

func (g *GCSStore) Close() error { return nil }

func (g *GCSStore) CountStatus(ctx context.Context) (StatusCounts, error) {
	mem, err := g.readMem(ctx)
	if err != nil {
		return StatusCounts{}, err
	}
	return mem.CountStatus(ctx)
}

func (g *GCSStore) PostMessage(ctx context.Context, req contract.PostMessageRequest, idempotencyKey string) (contract.BusMessage, bool, error) {
	var (
		msg     contract.BusMessage
		created bool
	)
	err := g.mutate(ctx, func(mem *MemoryStore) (bool, error) {
		var perr error
		msg, created, perr = mem.PostMessage(ctx, req, idempotencyKey)
		return created && perr == nil, perr
	})
	if err != nil {
		return contract.BusMessage{}, false, err
	}
	return msg, created, nil
}

func (g *GCSStore) ListMessages(ctx context.Context, target string, statusFilter string, limit int) ([]contract.BusMessage, error) {
	mem, err := g.readMem(ctx)
	if err != nil {
		return nil, err
	}
	return mem.ListMessages(ctx, target, statusFilter, limit)
}

func (g *GCSStore) AckMessage(ctx context.Context, idOrShortID string, req contract.AckMessageRequest) (contract.BusMessage, error) {
	var msg contract.BusMessage
	err := g.mutate(ctx, func(mem *MemoryStore) (bool, error) {
		var aerr error
		msg, aerr = mem.AckMessage(ctx, idOrShortID, req)
		return aerr == nil, aerr
	})
	if err != nil {
		return contract.BusMessage{}, err
	}
	return msg, nil
}

func (g *GCSStore) SaveDrop(ctx context.Context, req contract.SubmitDropRequest, idempotencyKey string) (contract.DropRecord, bool, error) {
	var (
		rec     contract.DropRecord
		created bool
	)
	err := g.mutate(ctx, func(mem *MemoryStore) (bool, error) {
		var serr error
		rec, created, serr = mem.SaveDrop(ctx, req, idempotencyKey)
		return created && serr == nil, serr
	})
	if err != nil {
		return contract.DropRecord{}, false, err
	}
	return rec, created, nil
}

func (g *GCSStore) GetDrop(ctx context.Context, idOrShortID string) (contract.DropRecord, error) {
	mem, err := g.readMem(ctx)
	if err != nil {
		return contract.DropRecord{}, err
	}
	return mem.GetDrop(ctx, idOrShortID)
}

func (g *GCSStore) GetPriorDrop(ctx context.Context, dropIDOrShortID string, recipe string, topic string) (*contract.DropRecord, error) {
	mem, err := g.readMem(ctx)
	if err != nil {
		return nil, err
	}
	return mem.GetPriorDrop(ctx, dropIDOrShortID, recipe, topic)
}

func (g *GCSStore) ListDrops(ctx context.Context, topic string, recipe string, limit int) ([]contract.DropRecord, error) {
	mem, err := g.readMem(ctx)
	if err != nil {
		return nil, err
	}
	return mem.ListDrops(ctx, topic, recipe, limit)
}

func (g *GCSStore) SaveDiagnostic(ctx context.Context, diag contract.DiagnosticRecord) error {
	return g.mutate(ctx, func(mem *MemoryStore) (bool, error) {
		err := mem.SaveDiagnostic(ctx, diag)
		return err == nil, err
	})
}

func (g *GCSStore) GetDiagnostic(ctx context.Context, id string) (contract.DiagnosticRecord, error) {
	mem, err := g.readMem(ctx)
	if err != nil {
		return contract.DiagnosticRecord{}, err
	}
	return mem.GetDiagnostic(ctx, id)
}

func (g *GCSStore) ListDiagnostics(ctx context.Context, limit int) ([]contract.DiagnosticRecord, error) {
	mem, err := g.readMem(ctx)
	if err != nil {
		return nil, err
	}
	return mem.ListDiagnostics(ctx, limit)
}

func (g *GCSStore) TripDomainAuthBreaker(ctx context.Context, domain string, reason string) (contract.DomainBreaker, bool, error) {
	var (
		brk   contract.DomainBreaker
		newly bool
	)
	err := g.mutate(ctx, func(mem *MemoryStore) (bool, error) {
		var berr error
		brk, newly, berr = mem.TripDomainAuthBreaker(ctx, domain, reason)
		return berr == nil, berr
	})
	if err != nil {
		return contract.DomainBreaker{}, false, err
	}
	return brk, newly, nil
}

func (g *GCSStore) ClearDomainBreaker(ctx context.Context, domain string) error {
	return g.mutate(ctx, func(mem *MemoryStore) (bool, error) {
		err := mem.ClearDomainBreaker(ctx, domain)
		return err == nil, err
	})
}

func (g *GCSStore) ListDomainBreakers(ctx context.Context) ([]contract.DomainBreaker, error) {
	mem, err := g.readMem(ctx)
	if err != nil {
		return nil, err
	}
	return mem.ListDomainBreakers(ctx)
}

func (g *GCSStore) EnqueueTask(ctx context.Context, req contract.EnqueueTaskRequest) (contract.Task, bool, error) {
	var (
		task    contract.Task
		deduped bool
	)
	err := g.mutate(ctx, func(mem *MemoryStore) (bool, error) {
		var eerr error
		task, deduped, eerr = mem.EnqueueTask(ctx, req)
		return !deduped && eerr == nil, eerr
	})
	if err != nil {
		return contract.Task{}, false, err
	}
	return task, deduped, nil
}

func (g *GCSStore) ClaimNextTask(ctx context.Context, host string, lease time.Duration, allow func(contract.Task) bool) (*contract.Task, error) {
	var task *contract.Task
	err := g.mutate(ctx, func(mem *MemoryStore) (bool, error) {
		var cerr error
		task, cerr = mem.ClaimNextTask(ctx, host, lease, allow)
		return task != nil && cerr == nil, cerr
	})
	if err != nil {
		return nil, err
	}
	return task, nil
}

func (g *GCSStore) HeartbeatTask(ctx context.Context, taskID string, host string, lease time.Duration) (contract.Task, error) {
	var task contract.Task
	err := g.mutate(ctx, func(mem *MemoryStore) (bool, error) {
		var herr error
		task, herr = mem.HeartbeatTask(ctx, taskID, host, lease)
		return herr == nil, herr
	})
	if err != nil {
		return contract.Task{}, err
	}
	return task, nil
}

func (g *GCSStore) CompleteTask(ctx context.Context, taskID string, dropID string) (contract.Task, error) {
	var task contract.Task
	err := g.mutate(ctx, func(mem *MemoryStore) (bool, error) {
		var cerr error
		task, cerr = mem.CompleteTask(ctx, taskID, dropID)
		return cerr == nil, cerr
	})
	if err != nil {
		return contract.Task{}, err
	}
	return task, nil
}

func (g *GCSStore) FailTask(ctx context.Context, taskID string, host string, triage contract.ErrorTriage, errMsg string, diagID string) (contract.Task, contract.DomainBreaker, bool, error) {
	var (
		task  contract.Task
		brk   contract.DomainBreaker
		newly bool
	)
	err := g.mutate(ctx, func(mem *MemoryStore) (bool, error) {
		var ferr error
		task, brk, newly, ferr = mem.FailTask(ctx, taskID, host, triage, errMsg, diagID)
		return ferr == nil, ferr
	})
	if err != nil {
		return contract.Task{}, contract.DomainBreaker{}, false, err
	}
	return task, brk, newly, nil
}

func (g *GCSStore) UpdateFailedTaskNote(ctx context.Context, taskID string, errMsg string) error {
	return g.mutate(ctx, func(mem *MemoryStore) (bool, error) {
		err := mem.UpdateFailedTaskNote(ctx, taskID, errMsg)
		return err == nil, err
	})
}

func (g *GCSStore) SetTaskProposal(ctx context.Context, taskID string, proposalID string) error {
	return g.mutate(ctx, func(mem *MemoryStore) (bool, error) {
		err := mem.SetTaskProposal(ctx, taskID, proposalID)
		return err == nil, err
	})
}

func (g *GCSStore) GetTask(ctx context.Context, taskID string) (contract.Task, error) {
	mem, err := g.readMem(ctx)
	if err != nil {
		return contract.Task{}, err
	}
	return mem.GetTask(ctx, taskID)
}

func (g *GCSStore) ListTasks(ctx context.Context, statusFilter string, limit int) ([]contract.Task, error) {
	mem, err := g.readMem(ctx)
	if err != nil {
		return nil, err
	}
	return mem.ListTasks(ctx, statusFilter, limit)
}

func (g *GCSStore) UpsertWorkerStatus(ctx context.Context, status contract.WorkerStatus) (contract.WorkerStatus, error) {
	var ws contract.WorkerStatus
	refresh := g.workerHeartbeatRefresh()
	err := g.mutate(ctx, func(mem *MemoryStore) (bool, error) {
		host := strings.ToLower(strings.TrimSpace(status.Host))
		if host == "" {
			host = "desktop-worker"
		}
		stale := true
		if prev, ok := mem.workers[host]; ok {
			if ts, perr := time.Parse("2006-01-02T15:04:05.000000Z", prev.LastSeenUTC); perr == nil {
				stale = time.Since(ts) >= refresh
			}
		}
		var changed bool
		ws, changed = mem.upsertWorkerStatusWithChange(status)
		return changed || stale, nil
	})
	if err != nil {
		return contract.WorkerStatus{}, err
	}
	return ws, nil
}

func (g *GCSStore) ListWorkerStatuses(ctx context.Context) ([]contract.WorkerStatus, error) {
	mem, err := g.readMem(ctx)
	if err != nil {
		return nil, err
	}
	return mem.ListWorkerStatuses(ctx)
}

func (g *GCSStore) SaveProposal(ctx context.Context, p contract.RecipePatchProposal) (contract.RecipePatchProposal, error) {
	var saved contract.RecipePatchProposal
	err := g.mutate(ctx, func(mem *MemoryStore) (bool, error) {
		var serr error
		saved, serr = mem.SaveProposal(ctx, p)
		return serr == nil, serr
	})
	if err != nil {
		return contract.RecipePatchProposal{}, err
	}
	return saved, nil
}

func (g *GCSStore) GetProposal(ctx context.Context, id string) (contract.RecipePatchProposal, error) {
	mem, err := g.readMem(ctx)
	if err != nil {
		return contract.RecipePatchProposal{}, err
	}
	return mem.GetProposal(ctx, id)
}

func (g *GCSStore) ListProposals(ctx context.Context, statusFilter string, limit int) ([]contract.RecipePatchProposal, error) {
	mem, err := g.readMem(ctx)
	if err != nil {
		return nil, err
	}
	return mem.ListProposals(ctx, statusFilter, limit)
}

func (g *GCSStore) ReviewProposal(ctx context.Context, id string, status contract.ProposalStatus, reviewedBy string, note string) (contract.RecipePatchProposal, error) {
	var rev contract.RecipePatchProposal
	err := g.mutate(ctx, func(mem *MemoryStore) (bool, error) {
		var rerr error
		rev, rerr = mem.ReviewProposal(ctx, id, status, reviewedBy, note)
		return rerr == nil, rerr
	})
	if err != nil {
		return contract.RecipePatchProposal{}, err
	}
	return rev, nil
}

func (g *GCSStore) RevertProposalToPending(ctx context.Context, id string) error {
	return g.mutate(ctx, func(mem *MemoryStore) (bool, error) {
		err := mem.RevertProposalToPending(ctx, id)
		return err == nil, err
	})
}
