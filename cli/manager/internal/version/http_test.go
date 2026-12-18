package version

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/wago-org/wago/internal/httpclient"
)

func TestGetReleaseBytesAttachesGitHubTokenAndStripsCrossOriginRedirect(t *testing.T) {
	var redirectAuth string
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		redirectAuth = r.Header.Get("Authorization")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer other.Close()

	var apiAuth, apiUA, apiAccept string
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		apiAuth = r.Header.Get("Authorization")
		apiUA = r.Header.Get("User-Agent")
		apiAccept = r.Header.Get("Accept")
		if r.URL.Path == "/redirect" {
			http.Redirect(w, r, other.URL+"/dest", http.StatusFound)
			return
		}
		_, _ = w.Write([]byte(`{"tag_name":"v1.0.0"}`))
	}))
	defer api.Close()

	t.Setenv("WAGO_RELEASE_API", api.URL)
	t.Setenv("WAGO_GITHUB_TOKEN", "test-secret-token")
	t.Setenv("GH_TOKEN", "")
	t.Setenv("GITHUB_TOKEN", "")

	resp, err := getReleaseBytes(context.Background(), "release discovery", api.URL+"/repos/wago-org/wago/releases/latest", releaseMetadataMaximum)
	if err != nil {
		t.Fatalf("getReleaseBytes: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if apiAuth != "Bearer test-secret-token" {
		t.Fatalf("Authorization = %q, want Bearer test-secret-token", apiAuth)
	}
	if apiUA != "wago" || apiAccept != "application/vnd.github+json" {
		t.Fatalf("headers = UA:%q Accept:%q", apiUA, apiAccept)
	}

	// Non-API host must never receive the GitHub token.
	redirectAuth = "sentinel"
	if _, err := getReleaseBytes(context.Background(), "other host", other.URL+"/direct", releaseMetadataMaximum); err != nil {
		t.Fatalf("getReleaseBytes other: %v", err)
	}
	if redirectAuth != "" {
		t.Fatalf("non-API host received Authorization %q", redirectAuth)
	}

	// Cross-origin redirect from API host must strip Authorization.
	redirectAuth = "sentinel"
	if _, err := getReleaseBytes(context.Background(), "redirect", api.URL+"/redirect", releaseMetadataMaximum); err != nil {
		t.Fatalf("getReleaseBytes redirect: %v", err)
	}
	if redirectAuth != "" {
		t.Fatalf("cross-origin redirect received Authorization %q", redirectAuth)
	}
}

func TestReleaseAPITokenFallsBackToGHCLIOnlyForGitHubAPI(t *testing.T) {
	t.Setenv("WAGO_GITHUB_TOKEN", "")
	t.Setenv("GH_TOKEN", "")
	t.Setenv("GITHUB_TOKEN", "")

	oldLookup := lookupGHToken
	t.Cleanup(func() { lookupGHToken = oldLookup })
	calls := 0
	lookupGHToken = func(context.Context) string {
		calls++
		return "gh-cli-token"
	}

	if got := releaseAPIToken(context.Background(), "http://127.0.0.1:9999/repos/wago-org/wago/releases"); got != "" || calls != 0 {
		t.Fatalf("localhost token = %q (calls=%d), want empty and 0 calls", got, calls)
	}
	if got := releaseAPIToken(context.Background(), "https://api.github.com/repos/wago-org/wago/releases"); got != "gh-cli-token" || calls != 1 {
		t.Fatalf("api.github.com token = %q (calls=%d), want gh-cli-token and 1 call", got, calls)
	}
}

func TestGitHubStatusErrorReportsRateLimitClearly(t *testing.T) {
	rateLimited := httpclient.Response{
		StatusCode: http.StatusForbidden,
		Status:     "403 Forbidden",
		Header:     http.Header{"X-Ratelimit-Remaining": []string{"0"}},
		Body:       []byte(`{"message":"API rate limit exceeded"}`),
	}
	err := githubStatusError(rateLimited)
	if !strings.Contains(err.Error(), "rate limit exceeded") || !strings.Contains(err.Error(), "gh auth login") {
		t.Fatalf("rate-limit error = %q", err)
	}

	other := httpclient.Response{
		StatusCode: http.StatusInternalServerError,
		Status:     "500 Internal Server Error",
	}
	if got := githubStatusError(other).Error(); got != "GitHub returned 500 Internal Server Error" {
		t.Fatalf("500 error = %q", got)
	}
}
