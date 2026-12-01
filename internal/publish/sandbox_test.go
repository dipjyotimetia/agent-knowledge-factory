//go:build sandbox

package publish_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"os"
	"testing"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/publish"
	"github.com/google/uuid"
)

// TestSandboxPinnedPullRequest opens one curator pull request with the GitHub
// App, reads it back, and closes it. The branch is deleted with
// SANDBOX_ADMIN_TOKEN. The App token is not used for that delete.
func TestSandboxPinnedPullRequest(t *testing.T) {
	owner := mustEnv(t, "SANDBOX_OWNER")
	repo := mustEnv(t, "SANDBOX_REPO")
	branch := os.Getenv("SANDBOX_BRANCH")
	if branch == "" {
		branch = "main"
	}
	admin := mustEnv(t, "SANDBOX_ADMIN_TOKEN")
	app := publish.NewAppToken(publish.AppCredentials{
		AppID: mustEnv(t, "GITHUB_APP_ID"), InstallationID: mustEnv(t, "GITHUB_APP_INSTALLATION_ID"),
		PrivateKeyPEM: mustEnv(t, "GITHUB_APP_PRIVATE_KEY"), Repository: repo,
		HTTP: &http.Client{Timeout: 30 * time.Second},
	})
	gh := &publish.GitHub{
		Owner: owner, Repo: repo, Branch: branch, Installation: mustEnv(t, "GITHUB_APP_INSTALLATION_ID"),
		Tokens: app, HTTP: &http.Client{Timeout: 30 * time.Second},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	head, err := gh.DefaultHead(ctx)
	if err != nil {
		t.Fatal(err)
	}
	name := "sandbox-" + uuid.NewString()[:8] + ".md"
	files := map[string]string{name: "sandbox read\n"}
	ref := "curator/" + uuid.NewString()
	opened, err := gh.CreatePullRequest(ctx, publish.Request{
		ExpectedBase: head, TreeDigest: publish.TreeDigest(files), Branch: ref,
		Title: "sandbox read " + ref, Body: "Automated sandbox pull request. It is closed by the test.",
		Files: files,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		closeCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := sandboxClose(closeCtx, owner, repo, opened.Number, opened.Branch, admin); err != nil {
			t.Errorf("sandbox cleanup: %v", err)
		}
	})
	got, err := gh.BranchFiles(ctx, opened.Branch)
	if err != nil {
		t.Fatal(err)
	}
	if got[name] != files[name] {
		t.Fatalf("branch file = %q", got[name])
	}
	read, err := gh.Tree(ctx, opened.HeadSHA)
	if err != nil || read[name] != files[name] {
		t.Fatalf("tree read %v err %v", read[name], err)
	}
}

func sandboxClose(ctx context.Context, owner, repo string, number int, branch, admin string) error {
	client := &http.Client{Timeout: 30 * time.Second}
	body, _ := json.Marshal(map[string]string{"state": "closed"})
	req, err := http.NewRequestWithContext(ctx, http.MethodPatch, "https://api.github.com/repos/"+owner+"/"+repo+"/pulls/"+itoa(number), bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+admin)
	req.Header.Set("Accept", "application/vnd.github+json")
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	resp.Body.Close()
	del, err := http.NewRequestWithContext(ctx, http.MethodDelete, "https://api.github.com/repos/"+owner+"/"+repo+"/git/refs/heads/"+branch, nil)
	if err != nil {
		return err
	}
	del.Header.Set("Authorization", "Bearer "+admin)
	del.Header.Set("Accept", "application/vnd.github+json")
	resp, err = client.Do(del)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 && resp.StatusCode != http.StatusUnprocessableEntity {
		return errStatus(resp.StatusCode)
	}
	return nil
}

type errStatus int

func (e errStatus) Error() string { return "github cleanup status " + itoa(int(e)) }

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b [16]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	return string(b[i:])
}

func mustEnv(t *testing.T, key string) string {
	t.Helper()
	value := os.Getenv(key)
	if value == "" {
		t.Fatalf("%s is required for the sandbox test", key)
	}
	return value
}
