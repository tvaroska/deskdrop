package server

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tvaroska/deskdrop/internal/contract"
)

type fakeGCSStateServer struct {
	srv         *httptest.Server
	mu          sync.Mutex
	objects     map[string][]byte
	generations map[string]int64
	etags       map[string]string
	getCount    atomic.Int64
	notModCount atomic.Int64
	putCount    atomic.Int64
	conflicts   atomic.Int64
	tokenHits   atomic.Int64
	stsHits     atomic.Int64
	iamHits     atomic.Int64
	forceStatus atomic.Int64
}

func newFakeGCSStateServer(t *testing.T, expectedBearer string) *fakeGCSStateServer {
	t.Helper()
	fx := &fakeGCSStateServer{
		objects:     make(map[string][]byte),
		generations: make(map[string]int64),
		etags:       make(map[string]string),
	}
	fx.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/token":
			if r.Header.Get("Metadata-Flavor") != "Google" {
				http.Error(w, "missing Metadata-Flavor", http.StatusForbidden)
				return
			}
			fx.tokenHits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"access_token":"wi-meta-tok","expires_in":3600}`))
			return
		case "/sts":
			fx.stsHits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"access_token":"sts-tok","expires_in":3600}`))
			return
		case "/impersonate":
			if r.Header.Get("Authorization") != "Bearer sts-tok" {
				http.Error(w, "unauthorized sts", http.StatusUnauthorized)
				return
			}
			fx.iamHits.Add(1)
			exp := time.Now().UTC().Add(time.Hour).Format(time.RFC3339)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"accessToken":"wif-sa-tok","expireTime":"` + exp + `"}`))
			return
		}

		if r.Header.Get("Authorization") != "Bearer "+expectedBearer {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		if forced := int(fx.forceStatus.Load()); forced != 0 {
			http.Error(w, "forced failure", forced)
			return
		}

		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/upload/storage/v1/b/example-bucket/o":
			name := r.URL.Query().Get("name")
			ifMatch := r.URL.Query().Get("ifGenerationMatch")
			body, _ := io.ReadAll(r.Body)

			fx.mu.Lock()
			curGen := fx.generations[name]
			if ifMatch != "" && ifMatch != strconv.FormatInt(curGen, 10) {
				fx.mu.Unlock()
				fx.conflicts.Add(1)
				http.Error(w, "generation mismatch", http.StatusPreconditionFailed)
				return
			}
			nextGen := curGen + 1
			etag := fmt.Sprintf(`"gen-%d"`, nextGen)
			fx.objects[name] = append([]byte(nil), body...)
			fx.generations[name] = nextGen
			fx.etags[name] = etag
			fx.mu.Unlock()

			fx.putCount.Add(1)
			genStr := strconv.FormatInt(nextGen, 10)
			w.Header().Set("X-Goog-Generation", genStr)
			w.Header().Set("ETag", etag)
			w.WriteHeader(http.StatusOK)
			_, _ = fmt.Fprintf(w, `{"name":%q,"generation":%q,"etag":%q}`, name, genStr, etag)

		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/storage/v1/b/example-bucket/o/"):
			fx.getCount.Add(1)
			rawEsc := strings.TrimPrefix(r.URL.EscapedPath(), "/storage/v1/b/example-bucket/o/")
			name, err := url.PathUnescape(rawEsc)
			if err != nil {
				http.Error(w, "bad path", http.StatusBadRequest)
				return
			}
			fx.mu.Lock()
			data, ok := fx.objects[name]
			gen := fx.generations[name]
			etag := fx.etags[name]
			fx.mu.Unlock()
			if !ok {
				http.NotFound(w, r)
				return
			}
			if inm := strings.TrimSpace(r.Header.Get("If-None-Match")); inm != "" && inm == etag {
				fx.notModCount.Add(1)
				w.Header().Set("ETag", etag)
				w.WriteHeader(http.StatusNotModified)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("X-Goog-Generation", strconv.FormatInt(gen, 10))
			w.Header().Set("ETag", etag)
			_, _ = w.Write(data)

		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(fx.srv.Close)
	return fx
}

func TestGCSStoreParityETagCacheAndWIF(t *testing.T) {
	ctx := context.Background()

	t.Run("metadata_token_roundtrip_and_etag_304", func(t *testing.T) {
		fx := newFakeGCSStateServer(t, "wi-meta-tok")
		gs := NewGCSStore("example-bucket", "desktop/state.json")
		gs.BaseURL = fx.srv.URL
		gs.TokenURL = fx.srv.URL + "/token"

		if err := gs.Ping(ctx); err != nil {
			t.Fatalf("initial Ping on 404 object: %v", err)
		}
		msg, created, err := gs.PostMessage(ctx, contract.PostMessageRequest{
			From:  "agent-a",
			To:    []string{"agent-b"},
			Topic: "ops",
			Body:  "hello gcs ha store",
		}, "idemp-gcs-1")
		if err != nil || !created {
			t.Fatalf("PostMessage failed: created=%v err=%v", created, err)
		}
		// Duplicate idempotency key must skip GCS write.
		putsBefore := fx.putCount.Load()
		dup, created2, err := gs.PostMessage(ctx, contract.PostMessageRequest{
			From: "agent-a",
			Body: "hello gcs ha store",
		}, "idemp-gcs-1")
		if err != nil || created2 || dup.ID != msg.ID || fx.putCount.Load() != putsBefore {
			t.Fatalf("expected deduplicated no-write: id=%s created=%v puts=%d->%d err=%v", dup.ID, created2, putsBefore, fx.putCount.Load(), err)
		}

		// Conditional GET must return 304 Not Modified without re-downloading payload.
		msgs, err := gs.ListMessages(ctx, "agent-b", "open", 10)
		if err != nil || len(msgs) != 1 || msgs[0].ID != msg.ID {
			t.Fatalf("ListMessages mismatch: %+v err=%v", msgs, err)
		}
		if fx.notModCount.Load() == 0 {
			t.Fatal("expected conditional GET to hit 304 Not Modified")
		}
		if fx.tokenHits.Load() != 1 {
			t.Fatalf("expected cached metadata token (1 hit), got %d", fx.tokenHits.Load())
		}
	})

	t.Run("external_account_wif_parity", func(t *testing.T) {
		fx := newFakeGCSStateServer(t, "wif-sa-tok")
		dir := t.TempDir()
		jwtPath := filepath.Join(dir, "k8s-jwt")
		if err := os.WriteFile(jwtPath, []byte("projected-jwt-123\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		credPath := filepath.Join(dir, "wif.json")
		credJSON := `{
  "type": "external_account",
  "audience": "//iam.googleapis.com/projects/1/locations/global/workloadIdentityPools/k3s/providers/k3s",
  "token_url": "` + fx.srv.URL + `/sts",
  "credential_source": {"file": "` + jwtPath + `", "format": {"type": "text"}},
  "service_account_impersonation_url": "` + fx.srv.URL + `/impersonate"
}`
		if err := os.WriteFile(credPath, []byte(credJSON), 0o600); err != nil {
			t.Fatal(err)
		}

		gs := NewGCSStore("example-bucket", "desktop/state.json")
		gs.BaseURL = fx.srv.URL
		gs.CredentialsFile = credPath

		if _, _, err := gs.EnqueueTask(ctx, contract.EnqueueTaskRequest{
			Recipe: "status-board",
			Domain: "status.example.com",
		}); err != nil {
			t.Fatalf("EnqueueTask via WIF: %v", err)
		}
		if fx.stsHits.Load() != 1 || fx.iamHits.Load() != 1 {
			t.Fatalf("expected 1 cached WIF exchange, got sts=%d iam=%d", fx.stsHits.Load(), fx.iamHits.Load())
		}
	})
}

func TestGCSStoreTwoReplicaConcurrencyAndExclusiveTaskClaim(t *testing.T) {
	ctx := context.Background()
	fx := newFakeGCSStateServer(t, "ha-tok")

	newReplica := func() *GCSStore {
		gs := NewGCSStore("example-bucket", "desktop/state.json")
		gs.BaseURL = fx.srv.URL
		gs.AccessToken = "ha-tok"
		gs.RetryBaseDelay = time.Millisecond
		gs.MaxRetries = 16
		return gs
	}
	podA := newReplica()
	podB := newReplica()

	// 1. Concurrent message posts across 2 replicas must lose zero messages under ifGenerationMatch.
	var wg sync.WaitGroup
	errCh := make(chan error, 12)
	for i := 0; i < 10; i++ {
		idx := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			st := podA
			if idx%2 == 1 {
				st = podB
			}
			_, created, err := st.PostMessage(ctx, contract.PostMessageRequest{
				From:  fmt.Sprintf("agent-%d", idx),
				To:    []string{"all"},
				Topic: "ha-race",
				Body:  fmt.Sprintf("msg-%d", idx),
			}, fmt.Sprintf("key-%d", idx))
			if err != nil || !created {
				errCh <- fmt.Errorf("post %d: created=%v err=%v", idx, created, err)
			}
		}()
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}
	msgs, err := podB.ListMessages(ctx, "all", "open", 50)
	if err != nil || len(msgs) != 10 {
		t.Fatalf("expected all 10 concurrent messages persisted across replicas, got %d (conflicts=%d err=%v)", len(msgs), fx.conflicts.Load(), err)
	}

	// 2. Two replicas racing ClaimNextTask for 1 pending task: exactly ONE replica claims it.
	task, _, err := podA.EnqueueTask(ctx, contract.EnqueueTaskRequest{
		Recipe: "status-board",
		Domain: "status.example.com",
	})
	if err != nil {
		t.Fatal(err)
	}

	var claimedCount atomic.Int64
	var wgClaim sync.WaitGroup
	for i, st := range []*GCSStore{podA, podB} {
		host := fmt.Sprintf("worker-%d", i)
		replica := st
		wgClaim.Add(1)
		go func() {
			defer wgClaim.Done()
			c, cerr := replica.ClaimNextTask(ctx, host, 60*time.Second, nil)
			if cerr != nil {
				t.Errorf("ClaimNextTask(%s) err: %v", host, cerr)
				return
			}
			if c != nil && c.ID == task.ID {
				claimedCount.Add(1)
			}
		}()
	}
	wgClaim.Wait()
	if got := claimedCount.Load(); got != 1 {
		t.Fatalf("expected exactly 1 replica to claim task %s, got %d", task.ID, got)
	}
}

func TestGCSStoreWorkerHeartbeatRefreshAndErrorPaths(t *testing.T) {
	ctx := context.Background()
	fx := newFakeGCSStateServer(t, "hb-tok")

	podA := NewGCSStore("example-bucket", "desktop/state.json")
	podA.BaseURL = fx.srv.URL
	podA.AccessToken = "hb-tok"
	podA.WorkerHeartbeatRefresh = 50 * time.Millisecond

	podB := NewGCSStore("example-bucket", "desktop/state.json")
	podB.BaseURL = fx.srv.URL
	podB.AccessToken = "hb-tok"

	ws := contract.WorkerStatus{
		Host:             "win-workstation",
		Version:          "v1.6.0",
		BrowserConnected: true,
		ReadyToAccept:    true,
	}
	if _, err := podA.UpsertWorkerStatus(ctx, ws); err != nil {
		t.Fatalf("first UpsertWorkerStatus: %v", err)
	}
	putsAfterFirst := fx.putCount.Load()

	// Immediate identical heartbeat within WorkerHeartbeatRefresh skips GCS write.
	if _, err := podA.UpsertWorkerStatus(ctx, ws); err != nil {
		t.Fatalf("second UpsertWorkerStatus: %v", err)
	}
	if fx.putCount.Load() != putsAfterFirst {
		t.Fatalf("expected identical heartbeat inside refresh window to skip write (puts %d -> %d)", putsAfterFirst, fx.putCount.Load())
	}

	// After WorkerHeartbeatRefresh elapses, LastSeenUTC refreshes in GCS so podB sees connected=true.
	time.Sleep(60 * time.Millisecond)
	if _, err := podA.UpsertWorkerStatus(ctx, ws); err != nil {
		t.Fatalf("third UpsertWorkerStatus: %v", err)
	}
	if fx.putCount.Load() != putsAfterFirst+1 {
		t.Fatalf("expected heartbeat after refresh window to persist LastSeenUTC to GCS")
	}
	workers, err := podB.ListWorkerStatuses(ctx)
	if err != nil || len(workers) != 1 || !workers[0].Connected {
		t.Fatalf("expected podB to see connected worker, got %+v err=%v", workers, err)
	}

	// Upstream 500 fails closed cleanly on Ping and writes.
	fx.forceStatus.Store(http.StatusInternalServerError)
	if err := podA.Ping(ctx); err == nil || !strings.Contains(err.Error(), "HTTP 500") {
		t.Fatalf("expected HTTP 500 on Ping, got %v", err)
	}
	fx.forceStatus.Store(0)

	// Legacy v1.0 / FileStore state.json uploaded to GCS decodes cleanly.
	fx.mu.Lock()
	fx.objects["desktop/state.json"] = []byte(`{"schema_version":"2.0","messages":[{"id":"msg_1","short_id":"abc123","from":"agent","to":["all"],"status":"open","body":"migrated from pvc"}]}`)
	fx.generations["desktop/state.json"] = 99
	fx.etags["desktop/state.json"] = `"gen-99"`
	fx.mu.Unlock()
	migrated, err := podB.ListMessages(ctx, "all", "open", 10)
	if err != nil || len(migrated) != 1 || migrated[0].Body != "migrated from pvc" {
		t.Fatalf("expected migrated state.json readable from GCS, got %+v err=%v", migrated, err)
	}

	// Corrupt JSON fails closed without clobbering.
	fx.mu.Lock()
	fx.objects["desktop/state.json"] = []byte(`{"schema_version":"2.0","tasks":[`)
	fx.generations["desktop/state.json"] = 100
	fx.etags["desktop/state.json"] = `"gen-100"`
	fx.mu.Unlock()
	if _, err := podB.ListTasks(ctx, "all", 10); err == nil || !strings.Contains(err.Error(), "decode gcs state") {
		t.Fatalf("expected decode gcs state error on corrupt JSON, got %v", err)
	}
	if _, err := OpenGCSStore(ctx, "", ""); err == nil || !strings.Contains(err.Error(), "gcs bucket") {
		t.Fatalf("expected error for empty bucket/object, got %v", err)
	}
}

func TestGCSStoreRetriesHTTP429WithRetryAfterAndTransient5xx(t *testing.T) {
	ctx := context.Background()

	t.Run("put_429_with_retry_after_and_503_recover", func(t *testing.T) {
		var putAttempts atomic.Int64
		var getAttempts atomic.Int64
		var stateMu sync.Mutex
		var stored []byte
		var gen int64

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") != "Bearer tok" {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			switch r.Method {
			case http.MethodGet:
				if getAttempts.Add(1) == 1 {
					http.Error(w, "transient get 503", http.StatusServiceUnavailable)
					return
				}
				stateMu.Lock()
				data := append([]byte(nil), stored...)
				g := gen
				stateMu.Unlock()
				if len(data) == 0 {
					http.NotFound(w, r)
					return
				}
				w.Header().Set("X-Goog-Generation", strconv.FormatInt(g, 10))
				w.Header().Set("ETag", fmt.Sprintf(`"gen-%d"`, g))
				_, _ = w.Write(data)
			case http.MethodPost:
				n := putAttempts.Add(1)
				if n == 1 {
					w.Header().Set("Retry-After", "0")
					http.Error(w, `{"error":{"code":429,"message":"rateLimitExceeded"}}`, http.StatusTooManyRequests)
					return
				}
				if n == 2 {
					http.Error(w, "transient put 503", http.StatusServiceUnavailable)
					return
				}
				body, _ := io.ReadAll(r.Body)
				stateMu.Lock()
				stored = body
				gen++
				g := gen
				stateMu.Unlock()
				w.Header().Set("X-Goog-Generation", strconv.FormatInt(g, 10))
				w.Header().Set("ETag", fmt.Sprintf(`"gen-%d"`, g))
				w.WriteHeader(http.StatusOK)
				_, _ = fmt.Fprintf(w, `{"generation":"%d","etag":"\"gen-%d\""}`, g, g)
			}
		}))
		defer srv.Close()

		gs := NewGCSStore("example-bucket", "desktop/state.json")
		gs.BaseURL = srv.URL
		gs.AccessToken = "tok"
		gs.RetryBaseDelay = time.Millisecond
		gs.RateLimitRetryBaseDelay = 2 * time.Millisecond
		gs.TransientRetryBaseDelay = 2 * time.Millisecond

		msg, created, err := gs.PostMessage(ctx, contract.PostMessageRequest{
			From:  "agent-a",
			To:    []string{"agent-b"},
			Topic: "ops",
			Body:  "retry-429-ok",
		}, "idemp-429-1")
		if err != nil || !created {
			t.Fatalf("PostMessage failed after transient 503/429: created=%v err=%v", created, err)
		}
		if putAttempts.Load() != 3 {
			t.Fatalf("expected 3 put attempts (429, 503, 200), got %d", putAttempts.Load())
		}
		if getAttempts.Load() < 2 {
			t.Fatalf("expected get retry after initial 503, got %d", getAttempts.Load())
		}
		if _, err := gs.AckMessage(ctx, msg.ShortID, contract.AckMessageRequest{From: "agent-b", Status: "done"}); err != nil {
			t.Fatalf("AckMessage after recovery failed: %v", err)
		}
	})

	t.Run("non_retryable_403_fails_immediately", func(t *testing.T) {
		var putAttempts atomic.Int64
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodGet {
				http.NotFound(w, r)
				return
			}
			putAttempts.Add(1)
			http.Error(w, "forbidden", http.StatusForbidden)
		}))
		defer srv.Close()

		gs := NewGCSStore("example-bucket", "desktop/state.json")
		gs.BaseURL = srv.URL
		gs.AccessToken = "tok"
		gs.RateLimitRetryBaseDelay = time.Millisecond
		gs.TransientRetryBaseDelay = time.Millisecond

		if _, _, err := gs.PostMessage(ctx, contract.PostMessageRequest{From: "a", Body: "x"}, ""); err == nil || !strings.Contains(err.Error(), "HTTP 403") {
			t.Fatalf("expected HTTP 403 error, got %v", err)
		}
		if putAttempts.Load() != 1 {
			t.Fatalf("expected 1 put attempt on non-retryable 403, got %d", putAttempts.Load())
		}
	})

	t.Run("429_respects_context_cancellation_and_retry_after", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodGet {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Retry-After", "2")
			http.Error(w, "rateLimitExceeded", http.StatusTooManyRequests)
		}))
		defer srv.Close()

		gs := NewGCSStore("example-bucket", "desktop/state.json")
		gs.BaseURL = srv.URL
		gs.AccessToken = "tok"
		gs.RateLimitRetryBaseDelay = time.Millisecond

		shortCtx, cancel := context.WithTimeout(ctx, 40*time.Millisecond)
		defer cancel()
		start := time.Now()
		_, _, err := gs.PostMessage(shortCtx, contract.PostMessageRequest{From: "a", Body: "x"}, "")
		elapsed := time.Since(start)
		if err == nil || !strings.Contains(err.Error(), "deadline exceeded") {
			t.Fatalf("expected context deadline exceeded during Retry-After backoff, got %v", err)
		}
		if elapsed > 500*time.Millisecond {
			t.Fatalf("expected prompt cancellation, took %v", elapsed)
		}
	})

	t.Run("ping_recovers_single_transient_503", func(t *testing.T) {
		var hits atomic.Int64
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if hits.Add(1) == 1 {
				http.Error(w, "transient 503", http.StatusServiceUnavailable)
				return
			}
			http.NotFound(w, r)
		}))
		defer srv.Close()

		gs := NewGCSStore("example-bucket", "desktop/state.json")
		gs.BaseURL = srv.URL
		gs.AccessToken = "tok"
		gs.TransientRetryBaseDelay = time.Millisecond

		if err := gs.Ping(ctx); err != nil {
			t.Fatalf("expected Ping to recover from single transient 503, got %v", err)
		}
		if hits.Load() != 2 {
			t.Fatalf("expected 2 Ping attempts, got %d", hits.Load())
		}
	})
}

func TestHandleHealthzCachesShortTTLAndFailsClosedAfterExpiry(t *testing.T) {
	fx := newFakeGCSStateServer(t, "hz-tok")
	gs := NewGCSStore("example-bucket", "desktop/state.json")
	gs.BaseURL = fx.srv.URL
	gs.AccessToken = "hz-tok"
	gs.TransientRetryBaseDelay = time.Millisecond

	svc := NewService(ServerConfig{
		Version:        "v1.6.2",
		HealthCacheTTL: 40 * time.Millisecond,
	}, gs, nil, nil, nil)
	defer svc.Close()

	rr1 := httptest.NewRecorder()
	svc.ServeHTTP(rr1, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rr1.Code != http.StatusOK {
		t.Fatalf("first /healthz = %d, want 200 (%s)", rr1.Code, rr1.Body.String())
	}
	getsAfterFirst := fx.getCount.Load()

	// Second probe inside HealthCacheTTL reuses cached health without another GCS round-trip.
	rr2 := httptest.NewRecorder()
	svc.ServeHTTP(rr2, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rr2.Code != http.StatusOK {
		t.Fatalf("cached /healthz = %d, want 200", rr2.Code)
	}
	if fx.getCount.Load() != getsAfterFirst {
		t.Fatalf("expected cached /healthz to skip GCS GET (%d -> %d)", getsAfterFirst, fx.getCount.Load())
	}

	// Once TTL expires, persistent GCS failure fails closed with 503 STORE_UNAVAILABLE.
	time.Sleep(50 * time.Millisecond)
	fx.forceStatus.Store(http.StatusInternalServerError)
	rr3 := httptest.NewRecorder()
	svc.ServeHTTP(rr3, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rr3.Code != http.StatusServiceUnavailable {
		t.Fatalf("expired /healthz on GCS 500 = %d, want 503 (%s)", rr3.Code, rr3.Body.String())
	}
}
