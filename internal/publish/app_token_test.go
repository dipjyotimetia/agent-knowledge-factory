package publish_test

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/publish"
	"github.com/golang-jwt/jwt/v5"
)

func TestAppTokenUsesInstallationExchange(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	pemBytes := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
	var sawAuth string
	var sawBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/app/installations/99/access_tokens") {
			t.Errorf("path %s", r.URL.Path)
		}
		sawAuth = r.Header.Get("Authorization")
		if err := json.NewDecoder(r.Body).Decode(&sawBody); err != nil {
			t.Errorf("mint body: %v", err)
		}
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"token":"ghs_installation","expires_at":"2026-11-23T05:00:00Z"}`))
	}))
	t.Cleanup(srv.Close)
	source := publish.NewAppToken(publish.AppCredentials{
		BaseURL: srv.URL, AppID: "123", InstallationID: "99", PrivateKeyPEM: string(pemBytes),
		Repository: "knowledge", HTTP: srv.Client(),
	})
	token, err := source.Token(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if token != "ghs_installation" {
		t.Fatalf("token = %s", token)
	}
	if !strings.HasPrefix(sawAuth, "Bearer ") {
		t.Fatalf("auth = %s", sawAuth)
	}
	parsed, err := jwt.Parse(strings.TrimPrefix(sawAuth, "Bearer "), func(token *jwt.Token) (any, error) {
		return &key.PublicKey, nil
	}, jwt.WithValidMethods([]string{jwt.SigningMethodRS256.Alg()}))
	if err != nil || !parsed.Valid {
		t.Fatalf("app jwt: %v", err)
	}
	claims := parsed.Claims.(jwt.MapClaims)
	if claims["iss"] != "123" {
		t.Fatalf("iss = %v", claims["iss"])
	}
	wantPerms := map[string]any{"contents": "write", "pull_requests": "write", "metadata": "read"}
	if !reflect.DeepEqual(sawBody["repositories"], []any{"knowledge"}) || !reflect.DeepEqual(sawBody["permissions"], wantPerms) {
		t.Fatalf("mint body = %#v", sawBody)
	}
	again, err := source.Token(t.Context())
	if err != nil || again != token {
		t.Fatalf("cached token = %s err=%v", again, err)
	}
	_ = time.Minute
}

func TestAppTokenRefusesMissingPermission(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	pemBytes := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnprocessableEntity)
		_, _ = w.Write([]byte(`{"message":"invalid"}`))
	}))
	t.Cleanup(srv.Close)
	source := publish.NewAppToken(publish.AppCredentials{
		BaseURL: srv.URL, AppID: "123", InstallationID: "99", PrivateKeyPEM: string(pemBytes),
		Repository: "knowledge", HTTP: srv.Client(),
	})
	_, err = source.Token(t.Context())
	if err == nil || !strings.Contains(err.Error(), "lacks") {
		t.Fatalf("err = %v", err)
	}
}

// A refused token exchange carries its status as a typed error, with the
// same text as before, and is not an *HTTPError: it is a credential problem,
// not a refusal of the request the token was for.
func TestAppTokenRefusalIsTyped(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	pemBytes := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"message":"suspended"}`))
	}))
	t.Cleanup(srv.Close)
	source := publish.NewAppToken(publish.AppCredentials{
		BaseURL: srv.URL, AppID: "123", InstallationID: "99", PrivateKeyPEM: string(pemBytes),
		Repository: "knowledge", HTTP: srv.Client(),
	})
	_, err = source.Token(t.Context())
	mint, ok := errors.AsType[*publish.InstallationTokenError](err)
	if !ok || mint.Status != http.StatusForbidden {
		t.Fatalf("err = %v, want a typed 403", err)
	}
	if err.Error() != "github installation token: 403" {
		t.Fatalf("text = %q", err.Error())
	}
	if _, ok := errors.AsType[*publish.HTTPError](err); ok {
		t.Fatal("a token refusal reads as a forge request refusal")
	}
}

func TestAppTokenMintsOnceForConcurrentCallers(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	pemBytes := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
	var mints atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mints.Add(1)
		time.Sleep(50 * time.Millisecond)
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"token":"ghs_shared","expires_at":"2026-11-23T05:00:00Z"}`))
	}))
	t.Cleanup(srv.Close)
	source := publish.NewAppToken(publish.AppCredentials{
		BaseURL: srv.URL, AppID: "123", InstallationID: "99", PrivateKeyPEM: string(pemBytes),
		Repository: "knowledge", HTTP: srv.Client(),
	})
	var ready sync.WaitGroup
	ready.Add(1)
	var done sync.WaitGroup
	errCh := make(chan error, 10)
	for range 10 {
		done.Go(func() {
			ready.Wait()
			token, err := source.Token(t.Context())
			if err != nil || token != "ghs_shared" {
				errCh <- err
			}
		})
	}
	ready.Done()
	done.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}
	if mints.Load() != 1 {
		t.Fatalf("mints = %d", mints.Load())
	}
}

func TestGitHubClientTimesOutAHungServer(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}))
	t.Cleanup(srv.Close)
	client := &publish.GitHub{
		BaseURL: srv.URL, Owner: "acme", Repo: "knowledge", Branch: "main", Token: "token",
		HTTP: &http.Client{Timeout: 50 * time.Millisecond},
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if _, err := client.DefaultHead(ctx); err == nil {
		t.Fatal("hung github call returned")
	}
}

func TestAppTokenCancelledLeaderDoesNotFailWaiters(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	pemBytes := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
	arrived := make(chan struct{})
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(arrived)
		<-release
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"token":"ghs_shared","expires_at":"2099-11-23T05:00:00Z"}`))
	}))
	t.Cleanup(srv.Close)
	source := publish.NewAppToken(publish.AppCredentials{
		BaseURL: srv.URL, AppID: "123", InstallationID: "99", PrivateKeyPEM: string(pemBytes),
		Repository: "knowledge", HTTP: srv.Client(),
	})
	leaderCtx, cancelLeader := context.WithCancel(t.Context())
	leaderErr := make(chan error, 1)
	go func() {
		_, err := source.Token(leaderCtx)
		leaderErr <- err
	}()
	<-arrived
	waiter := make(chan error, 1)
	go func() {
		token, err := source.Token(t.Context())
		if err == nil && token != "ghs_shared" {
			err = context.DeadlineExceeded
		}
		waiter <- err
	}()
	cancelLeader()
	if err := <-leaderErr; err == nil {
		t.Fatal("cancelled leader returned no error")
	}
	close(release)
	if err := <-waiter; err != nil {
		t.Fatalf("waiter: %v", err)
	}
}

func TestDefaultHeadKeepsSlashesInBranch(t *testing.T) {
	var gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.EscapedPath()
		_, _ = w.Write([]byte(`{"object":{"sha":"` + strings.Repeat("a", 40) + `"}}`))
	}))
	t.Cleanup(srv.Close)
	client := &publish.GitHub{BaseURL: srv.URL, Owner: "acme", Repo: "knowledge", Branch: "release/v1", Token: "token", HTTP: srv.Client()}
	if _, err := client.DefaultHead(t.Context()); err != nil {
		t.Fatal(err)
	}
	if want := "/repos/acme/knowledge/git/ref/heads/release/v1"; gotPath != want {
		t.Fatalf("path = %q, want %q", gotPath, want)
	}
}
