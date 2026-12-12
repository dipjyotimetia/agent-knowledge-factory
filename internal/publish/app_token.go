package publish

import (
	"bytes"
	"context"
	"crypto/rsa"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/config"
	"github.com/golang-jwt/jwt/v5"
	"golang.org/x/sync/singleflight"
)

// AppCredentials are the GitHub App values from the runbook. The private key
// is never written to Git.
type AppCredentials struct {
	BaseURL        string
	AppID          string
	InstallationID string
	PrivateKeyPEM  string
	// Repository is the knowledge repository the installation token may access.
	Repository string
	// HTTP is the client for the token exchange. Its Timeout also bounds one
	// mint; nil uses config.ForgeDefaultTimeout.
	HTTP *http.Client
}

// AppToken mints and caches an installation access token.
type AppToken struct {
	creds AppCredentials
	mu    sync.Mutex
	group singleflight.Group
	token string
	exp   time.Time
	now   func() time.Time
}

// InstallationTokenError is a GitHub App installation token exchange that
// GitHub answered with an unexpected status. It is a credential or
// installation problem, not a verdict on the request the token was minted
// for, so it is deliberately not an *HTTPError: callers read the status with
// errors.AsType[*InstallationTokenError].
type InstallationTokenError struct {
	Status int
}

func (e *InstallationTokenError) Error() string {
	return fmt.Sprintf("github installation token: %d", e.Status)
}

// NewAppToken returns a TokenSource that exchanges the app private key for an
// installation token.
func NewAppToken(creds AppCredentials) *AppToken {
	if creds.BaseURL == "" {
		creds.BaseURL = "https://api.github.com"
	}
	return &AppToken{creds: creds, now: time.Now}
}

// Token returns a cached installation token, minting a new one when it is
// within a minute of expiry. Concurrent callers share one mint. The mint runs
// detached from any one caller's cancellation, bounded by the client timeout, so a
// cancelled leader does not fail the callers waiting on it; each caller stops
// waiting when its own ctx ends.
func (a *AppToken) Token(ctx context.Context) (string, error) {
	if token, ok := a.cached(); ok {
		return token, nil
	}
	ch := a.group.DoChan("mint", func() (any, error) {
		if token, ok := a.cached(); ok {
			return token, nil
		}
		mctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), a.timeout())
		defer cancel()
		token, exp, err := a.mint(mctx, a.now())
		if err != nil {
			return nil, err
		}
		a.mu.Lock()
		a.token = token
		a.exp = exp
		a.mu.Unlock()
		return token, nil
	})
	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case res := <-ch:
		if res.Err != nil {
			return "", res.Err
		}
		token, _ := res.Val.(string)
		return token, nil
	}
}

// timeout is the bound of one token exchange: the client's timeout, or the
// GitHub default when the client sets none.
func (a *AppToken) timeout() time.Duration {
	if a.creds.HTTP != nil && a.creds.HTTP.Timeout > 0 {
		return a.creds.HTTP.Timeout
	}
	return config.ForgeDefaultTimeout
}

func (a *AppToken) cached() (string, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.token != "" && a.now().Add(time.Minute).Before(a.exp) {
		return a.token, true
	}
	return "", false
}

func (a *AppToken) mint(ctx context.Context, now time.Time) (string, time.Time, error) {
	key, err := jwt.ParseRSAPrivateKeyFromPEM([]byte(a.creds.PrivateKeyPEM))
	if err != nil {
		return "", time.Time{}, fmt.Errorf("github app private key: %w", err)
	}
	signed, err := appJWT(a.creds.AppID, key, now)
	if err != nil {
		return "", time.Time{}, err
	}
	if a.creds.Repository == "" {
		return "", time.Time{}, errors.New("github app token requires the knowledge repository")
	}
	body, err := json.Marshal(map[string]any{
		"repositories": []string{a.creds.Repository},
		"permissions": map[string]string{
			"contents":      "write",
			"pull_requests": "write",
			"metadata":      "read",
		},
	})
	if err != nil {
		return "", time.Time{}, err
	}
	endpoint := strings.TrimRight(a.creds.BaseURL, "/") + "/app/installations/" + a.creds.InstallationID + "/access_tokens"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return "", time.Time{}, err
	}
	req.Header.Set("Authorization", "Bearer "+signed)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("Content-Type", "application/json")
	client := a.creds.HTTP
	if client == nil {
		client = &http.Client{Timeout: a.timeout()}
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", time.Time{}, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", time.Time{}, err
	}
	if resp.StatusCode == http.StatusUnprocessableEntity {
		return "", time.Time{}, fmt.Errorf("github installation token: app lacks contents:write, pull_requests:write or metadata:read on %s", a.creds.Repository)
	}
	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK {
		return "", time.Time{}, &InstallationTokenError{Status: resp.StatusCode}
	}
	var payload struct {
		Token     string    `json:"token"`
		ExpiresAt time.Time `json:"expires_at"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return "", time.Time{}, err
	}
	if payload.Token == "" {
		return "", time.Time{}, errors.New("github installation token was empty")
	}
	if payload.ExpiresAt.IsZero() {
		payload.ExpiresAt = now.Add(50 * time.Minute)
	}
	return payload.Token, payload.ExpiresAt, nil
}

func appJWT(appID string, key *rsa.PrivateKey, now time.Time) (string, error) {
	claims := jwt.RegisteredClaims{
		Issuer:    appID,
		IssuedAt:  jwt.NewNumericDate(now.Add(-time.Minute)),
		ExpiresAt: jwt.NewNumericDate(now.Add(9 * time.Minute)),
	}
	return jwt.NewWithClaims(jwt.SigningMethodRS256, claims).SignedString(key)
}
