package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
)

// GCPTokenSource acquires and caches Google Cloud OAuth2 access tokens via
// GCS_ACCESS_TOKEN, Workload Identity Federation (GOOGLE_APPLICATION_CREDENTIALS
// external_account JSON for off-GCP parity), or the GKE metadata server.
type GCPTokenSource struct {
	AccessToken     string
	CredentialsFile string
	TokenURL        string
	HTTPClient      *http.Client

	mu          sync.Mutex
	cachedToken string
	tokenExpiry time.Time
}

func (ts *GCPTokenSource) client() *http.Client {
	if ts.HTTPClient != nil {
		return ts.HTTPClient
	}
	return &http.Client{Timeout: 15 * time.Second}
}

func (ts *GCPTokenSource) metadataTokenURL() string {
	if s := strings.TrimSpace(ts.TokenURL); s != "" {
		return s
	}
	return "http://metadata.google.internal/computeMetadata/v1/instance/service-accounts/default/token"
}

func (ts *GCPTokenSource) credentialsPath() string {
	if s := strings.TrimSpace(ts.CredentialsFile); s != "" {
		return s
	}
	if strings.TrimSpace(ts.TokenURL) != "" {
		return ""
	}
	return strings.TrimSpace(os.Getenv("GOOGLE_APPLICATION_CREDENTIALS"))
}

// Token returns a valid OAuth2 bearer token, refreshing when within 60s of expiry.
// The lock is dropped across network I/O so concurrent callers do not serialize
// behind a slow metadata or STS exchange.
func (ts *GCPTokenSource) Token(ctx context.Context) (string, error) {
	if tok := strings.TrimSpace(ts.AccessToken); tok != "" {
		return tok, nil
	}
	if envTok := strings.TrimSpace(os.Getenv("GCS_ACCESS_TOKEN")); envTok != "" {
		return envTok, nil
	}
	ts.mu.Lock()
	if ts.cachedToken != "" && time.Now().Add(60*time.Second).Before(ts.tokenExpiry) {
		tok := ts.cachedToken
		ts.mu.Unlock()
		return tok, nil
	}
	ts.mu.Unlock()

	var (
		tok string
		exp time.Time
		err error
	)
	if credPath := ts.credentialsPath(); credPath != "" {
		tok, exp, err = ts.exchangeExternalAccount(ctx, credPath)
	} else {
		tok, exp, err = ts.fetchMetadataToken(ctx)
	}
	if err != nil {
		return "", err
	}
	ts.mu.Lock()
	ts.cachedToken = tok
	ts.tokenExpiry = exp
	ts.mu.Unlock()
	return tok, nil
}

func (ts *GCPTokenSource) fetchMetadataToken(ctx context.Context) (string, time.Time, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, ts.metadataTokenURL(), nil)
	if err != nil {
		return "", time.Time{}, err
	}
	req.Header.Set("Metadata-Flavor", "Google")
	resp, err := ts.client().Do(req)
	if err != nil {
		return "", time.Time{}, fmt.Errorf("metadata token fetch: %w", err)
	}
	defer resp.Body.Close()

	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 16384))
	if resp.StatusCode != http.StatusOK {
		return "", time.Time{}, fmt.Errorf("metadata server HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	var parsed struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int    `json:"expires_in"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return "", time.Time{}, fmt.Errorf("decode metadata token: %w", err)
	}
	if parsed.AccessToken == "" {
		return "", time.Time{}, errors.New("metadata token response missing access_token")
	}
	exp := time.Now().Add(time.Duration(max(parsed.ExpiresIn, 60)) * time.Second)
	return parsed.AccessToken, exp, nil
}

type externalAccountConfig struct {
	Type                           string `json:"type"`
	Audience                       string `json:"audience"`
	SubjectTokenType               string `json:"subject_token_type"`
	TokenURL                       string `json:"token_url"`
	ServiceAccountImpersonationURL string `json:"service_account_impersonation_url"`
	CredentialSource               struct {
		File   string `json:"file"`
		Format struct {
			Type                  string `json:"type"`
			SubjectTokenFieldName string `json:"subject_token_field_name"`
		} `json:"format"`
	} `json:"credential_source"`
}

func (ts *GCPTokenSource) exchangeExternalAccount(ctx context.Context, credPath string) (string, time.Time, error) {
	rawCfg, err := os.ReadFile(credPath)
	if err != nil {
		return "", time.Time{}, fmt.Errorf("read credentials file %s: %w", credPath, err)
	}
	var cfg externalAccountConfig
	if err := json.Unmarshal(rawCfg, &cfg); err != nil {
		return "", time.Time{}, fmt.Errorf("parse credentials file: %w", err)
	}
	if cfg.Type != "external_account" {
		return "", time.Time{}, fmt.Errorf("unsupported credential type %q (want external_account)", cfg.Type)
	}
	if strings.TrimSpace(cfg.CredentialSource.File) == "" {
		return "", time.Time{}, errors.New("external_account credential_source.file is empty")
	}

	subjectToken, err := readSubjectToken(cfg)
	if err != nil {
		return "", time.Time{}, err
	}
	stsURL := strings.TrimSpace(cfg.TokenURL)
	if stsURL == "" {
		stsURL = "https://sts.googleapis.com/v1/token"
	}
	subjectType := strings.TrimSpace(cfg.SubjectTokenType)
	if subjectType == "" {
		subjectType = "urn:ietf:params:oauth:token-type:jwt"
	}

	stsPayload, err := json.Marshal(map[string]string{
		"grantType":          "urn:ietf:params:oauth:grant-type:token-exchange",
		"audience":           cfg.Audience,
		"scope":              "https://www.googleapis.com/auth/cloud-platform",
		"requestedTokenType": "urn:ietf:params:oauth:token-type:access_token",
		"subjectToken":       subjectToken,
		"subjectTokenType":   subjectType,
	})
	if err != nil {
		return "", time.Time{}, err
	}
	stsReq, err := http.NewRequestWithContext(ctx, http.MethodPost, stsURL, bytes.NewReader(stsPayload))
	if err != nil {
		return "", time.Time{}, err
	}
	stsReq.Header.Set("Content-Type", "application/json")
	stsResp, err := ts.client().Do(stsReq)
	if err != nil {
		return "", time.Time{}, fmt.Errorf("sts token exchange: %w", err)
	}
	defer stsResp.Body.Close()

	stsRaw, _ := io.ReadAll(io.LimitReader(stsResp.Body, 16384))
	if stsResp.StatusCode < 200 || stsResp.StatusCode >= 300 {
		return "", time.Time{}, fmt.Errorf("sts token HTTP %d: %s", stsResp.StatusCode, strings.TrimSpace(string(stsRaw)))
	}
	var stsTok struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int    `json:"expires_in"`
	}
	if err := json.Unmarshal(stsRaw, &stsTok); err != nil {
		return "", time.Time{}, fmt.Errorf("decode sts token: %w", err)
	}
	if stsTok.AccessToken == "" {
		return "", time.Time{}, errors.New("sts token response missing access_token")
	}

	impURL := strings.TrimSpace(cfg.ServiceAccountImpersonationURL)
	if impURL == "" {
		exp := time.Now().Add(time.Duration(max(stsTok.ExpiresIn, 60)) * time.Second)
		return stsTok.AccessToken, exp, nil
	}

	impPayload, err := json.Marshal(map[string]any{
		"scope":    []string{"https://www.googleapis.com/auth/cloud-platform"},
		"lifetime": "3600s",
	})
	if err != nil {
		return "", time.Time{}, err
	}
	impReq, err := http.NewRequestWithContext(ctx, http.MethodPost, impURL, bytes.NewReader(impPayload))
	if err != nil {
		return "", time.Time{}, err
	}
	impReq.Header.Set("Authorization", "Bearer "+stsTok.AccessToken)
	impReq.Header.Set("Content-Type", "application/json")
	impResp, err := ts.client().Do(impReq)
	if err != nil {
		return "", time.Time{}, fmt.Errorf("iam service account impersonation: %w", err)
	}
	defer impResp.Body.Close()

	impRaw, _ := io.ReadAll(io.LimitReader(impResp.Body, 16384))
	if impResp.StatusCode < 200 || impResp.StatusCode >= 300 {
		return "", time.Time{}, fmt.Errorf("iam impersonation HTTP %d: %s", impResp.StatusCode, strings.TrimSpace(string(impRaw)))
	}
	var impTok struct {
		AccessToken string `json:"accessToken"`
		ExpireTime  string `json:"expireTime"`
	}
	if err := json.Unmarshal(impRaw, &impTok); err != nil {
		return "", time.Time{}, fmt.Errorf("decode impersonated token: %w", err)
	}
	if impTok.AccessToken == "" {
		return "", time.Time{}, errors.New("iam impersonation response missing accessToken")
	}
	exp, err := time.Parse(time.RFC3339Nano, impTok.ExpireTime)
	if err != nil {
		exp = time.Now().Add(55 * time.Minute)
	}
	return impTok.AccessToken, exp, nil
}

func readSubjectToken(cfg externalAccountConfig) (string, error) {
	raw, err := os.ReadFile(cfg.CredentialSource.File)
	if err != nil {
		return "", fmt.Errorf("read subject token %s: %w", cfg.CredentialSource.File, err)
	}
	if strings.EqualFold(cfg.CredentialSource.Format.Type, "json") {
		field := strings.TrimSpace(cfg.CredentialSource.Format.SubjectTokenFieldName)
		if field == "" {
			return "", errors.New("external_account json format missing subject_token_field_name")
		}
		var doc map[string]any
		if err := json.Unmarshal(raw, &doc); err != nil {
			return "", fmt.Errorf("decode json subject token: %w", err)
		}
		val, _ := doc[field].(string)
		if strings.TrimSpace(val) == "" {
			return "", fmt.Errorf("subject token field %q is empty", field)
		}
		return strings.TrimSpace(val), nil
	}
	tok := strings.TrimSpace(string(raw))
	if tok == "" {
		return "", errors.New("subject token file is empty")
	}
	return tok, nil
}
