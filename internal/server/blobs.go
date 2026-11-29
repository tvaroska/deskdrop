package server

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

var ErrNotFound = errors.New("not found")

// BlobStore is the Driven Port for binary diagnostic bundles (.zip).
type BlobStore interface {
	Put(ctx context.Context, key string, contentType string, data []byte) error
	Get(ctx context.Context, key string) ([]byte, error)
}

// MemoryBlobStore stores diagnostic bundles in memory for offline tests and local dev.
type MemoryBlobStore struct {
	mu    sync.RWMutex
	blobs map[string][]byte
}

func NewMemoryBlobStore() *MemoryBlobStore {
	return &MemoryBlobStore{blobs: make(map[string][]byte)}
}

func (m *MemoryBlobStore) Put(_ context.Context, key string, _ string, data []byte) error {
	cp := make([]byte, len(data))
	copy(cp, data)
	m.mu.Lock()
	m.blobs[key] = cp
	m.mu.Unlock()
	return nil
}

func (m *MemoryBlobStore) Get(_ context.Context, key string) ([]byte, error) {
	m.mu.RLock()
	b, ok := m.blobs[key]
	m.mu.RUnlock()
	if !ok {
		return nil, ErrNotFound
	}
	cp := make([]byte, len(b))
	copy(cp, b)
	return cp, nil
}

// DirBlobStore stores blobs in a local filesystem directory.
type DirBlobStore struct {
	Root string
}

func (d *DirBlobStore) resolveKeyPath(key string) (string, error) {
	trimmed := strings.TrimSpace(key)
	if trimmed == "" || strings.Contains(trimmed, "\\") {
		return "", errors.New("invalid blob key")
	}
	clean := filepath.Clean(strings.TrimLeft(trimmed, "/"))
	if clean == "" || clean == "." || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) || filepath.IsAbs(clean) {
		return "", errors.New("invalid blob key")
	}
	rootAbs, err := filepath.Abs(d.Root)
	if err != nil {
		return "", err
	}
	target := filepath.Join(rootAbs, clean)
	rel, err := filepath.Rel(rootAbs, target)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", errors.New("invalid blob key")
	}
	return target, nil
}

func (d *DirBlobStore) Put(_ context.Context, key string, _ string, data []byte) error {
	target, err := d.resolveKeyPath(key)
	if err != nil {
		return err
	}
	dir := filepath.Dir(target)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".blob-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	if err := os.Chmod(tmpPath, 0o600); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	if err := os.Rename(tmpPath, target); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	return nil
}

func (d *DirBlobStore) Get(_ context.Context, key string) ([]byte, error) {
	target, err := d.resolveKeyPath(key)
	if err != nil {
		return nil, ErrNotFound
	}
	b, err := os.ReadFile(target)
	if errors.Is(err, os.ErrNotExist) {
		return nil, ErrNotFound
	}
	return b, err
}

// GCSBlobStore uploads and downloads objects via GCS JSON API using GCPTokenSource
// (GKE Workload Identity metadata tokens or off-GCP Workload Identity Federation,
// zero external GCS SDK dependencies).
type GCSBlobStore struct {
	Bucket          string
	Prefix          string
	BaseURL         string
	TokenURL        string
	CredentialsFile string
	AccessToken     string
	HTTPClient      *http.Client

	tokenOnce sync.Once
	tokens    GCPTokenSource
}

func NewGCSBlobStore(bucket, prefix string) *GCSBlobStore {
	return &GCSBlobStore{
		Bucket:     strings.TrimSpace(bucket),
		Prefix:     strings.Trim(strings.TrimSpace(prefix), "/"),
		HTTPClient: &http.Client{Timeout: 30 * time.Second},
	}
}

func (g *GCSBlobStore) baseURL() string {
	if s := strings.TrimRight(strings.TrimSpace(g.BaseURL), "/"); s != "" {
		return s
	}
	return "https://storage.googleapis.com"
}

func (g *GCSBlobStore) httpClient() *http.Client {
	if g.HTTPClient != nil {
		return g.HTTPClient
	}
	return http.DefaultClient
}

func (g *GCSBlobStore) objectName(key string) string {
	k := strings.TrimLeft(key, "/")
	if g.Prefix == "" {
		return k
	}
	return g.Prefix + "/" + k
}

func (g *GCSBlobStore) Put(ctx context.Context, key string, contentType string, data []byte) error {
	tok, err := g.accessToken(ctx)
	if err != nil {
		return err
	}
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	obj := g.objectName(key)
	u := fmt.Sprintf(
		"%s/upload/storage/v1/b/%s/o?uploadType=media&name=%s",
		g.baseURL(),
		url.PathEscape(g.Bucket),
		url.QueryEscape(obj),
	)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(data))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Content-Type", contentType)

	resp, err := g.httpClient().Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 8192))
		return fmt.Errorf("gcs upload %s failed (HTTP %d): %s", obj, resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	return nil
}

func (g *GCSBlobStore) Get(ctx context.Context, key string) ([]byte, error) {
	tok, err := g.accessToken(ctx)
	if err != nil {
		return nil, err
	}
	obj := g.objectName(key)
	u := fmt.Sprintf(
		"%s/storage/v1/b/%s/o/%s?alt=media",
		g.baseURL(),
		url.PathEscape(g.Bucket),
		url.PathEscape(obj),
	)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+tok)

	resp, err := g.httpClient().Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return nil, ErrNotFound
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 8192))
		return nil, fmt.Errorf("gcs download %s failed (HTTP %d): %s", obj, resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	return io.ReadAll(io.LimitReader(resp.Body, 20*1024*1024))
}

func (g *GCSBlobStore) accessToken(ctx context.Context) (string, error) {
	g.tokenOnce.Do(func() {
		g.tokens = GCPTokenSource{
			AccessToken:     g.AccessToken,
			CredentialsFile: g.CredentialsFile,
			TokenURL:        g.TokenURL,
			HTTPClient:      g.httpClient(),
		}
	})
	if tok := strings.TrimSpace(g.AccessToken); tok != "" {
		return tok, nil
	}
	return g.tokens.Token(ctx)
}
