// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package version

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/wago-org/wago/cli/internal/automation"
	"github.com/wago-org/wago/internal/actionartifact"
	"github.com/wago-org/wago/internal/httpclient"
)

const (
	releaseMetadataLimit int64 = 4 << 20
	checksumBodyLimit    int64 = 4 << 10
)

var (
	releaseMetadataHTTP    = newReleaseMetadataClient()
	releaseStreamHTTP      = httpclient.NewStreaming()
	releaseMetadataMaximum = releaseMetadataLimit
	checksumBodyMaximum    = checksumBodyLimit

	ghTokenOnce   sync.Once
	ghTokenValue  string
	lookupGHToken = defaultLookupGHToken
)

func newReleaseMetadataClient() *httpclient.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.DialContext = (&net.Dialer{
		Timeout:   10 * time.Second,
		KeepAlive: 30 * time.Second,
	}).DialContext
	transport.TLSHandshakeTimeout = 10 * time.Second
	transport.ResponseHeaderTimeout = 20 * time.Second
	transport.IdleConnTimeout = 90 * time.Second
	transport.ExpectContinueTimeout = time.Second
	inner := &http.Client{
		Transport: transport,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) > 0 && !sameOrigin(via[0].URL, req.URL) {
				req.Header.Del("Authorization")
			}
			if len(via) >= 10 {
				return http.ErrUseLastResponse
			}
			return nil
		},
	}
	return httpclient.New(httpclient.Config{
		HTTPClient:            inner,
		Timeout:               45 * time.Second,
		ResponseHeaderTimeout: 20 * time.Second,
	})
}

func sameOrigin(a, b *url.URL) bool {
	if a == nil || b == nil {
		return false
	}
	return strings.EqualFold(a.Scheme, b.Scheme) && strings.EqualFold(a.Host, b.Host)
}

func isReleaseAPIURL(address string) bool {
	reqURL, err := url.Parse(address)
	if err != nil {
		return false
	}
	apiURL, err := url.Parse(releaseAPI())
	if err != nil {
		return false
	}
	return sameOrigin(reqURL, apiURL)
}

func defaultLookupGHToken(ctx context.Context) string {
	ghTokenOnce.Do(func() {
		if _, err := exec.LookPath("gh"); err != nil {
			return
		}
		runCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		out, err := exec.CommandContext(runCtx, "gh", "auth", "token").Output()
		if err != nil {
			return
		}
		ghTokenValue = strings.TrimSpace(string(out))
	})
	return ghTokenValue
}

func releaseAPIToken(ctx context.Context, address string) string {
	if token := actionartifact.TokenFromEnvironment(); token != "" {
		return token
	}
	reqURL, err := url.Parse(address)
	if err != nil || !strings.EqualFold(reqURL.Hostname(), "api.github.com") {
		return ""
	}
	return lookupGHToken(ctx)
}

func applyReleaseAPIHeaders(ctx context.Context, request *http.Request) {
	if request == nil || request.URL == nil || !isReleaseAPIURL(request.URL.String()) {
		return
	}
	request.Header.Set("User-Agent", "wago")
	request.Header.Set("Accept", "application/vnd.github+json")
	if token := releaseAPIToken(ctx, request.URL.String()); token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
}

func githubStatusError(response httpclient.Response) error {
	if response.StatusCode == http.StatusForbidden || response.StatusCode == http.StatusTooManyRequests {
		remaining := strings.TrimSpace(response.Header.Get("X-RateLimit-Remaining"))
		lowerBody := strings.ToLower(string(response.Body))
		if remaining == "0" || strings.Contains(lowerBody, "rate limit") {
			return fmt.Errorf("GitHub API rate limit exceeded (%s); authenticate with `gh auth login` or set GITHUB_TOKEN / GH_TOKEN and try again", response.Status)
		}
	}
	return fmt.Errorf("GitHub returned %s", response.Status)
}

func getReleaseBytes(ctx context.Context, operation, address string, limit int64) (httpclient.Response, error) {
	if err := automation.RequireOnline(operation); err != nil {
		return httpclient.Response{}, err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return httpclient.Response{}, err
	}
	applyReleaseAPIHeaders(ctx, request)
	return releaseMetadataHTTP.Bytes(ctx, request, limit)
}

func openReleaseMetadata(ctx context.Context, operation, address string) (*http.Response, error) {
	if err := automation.RequireOnline(operation); err != nil {
		return nil, err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return nil, err
	}
	applyReleaseAPIHeaders(ctx, request)
	return releaseMetadataHTTP.Open(ctx, request)
}

func openReleaseStream(ctx context.Context, operation, address string) (*http.Response, error) {
	if err := automation.RequireOnline(operation); err != nil {
		return nil, err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return nil, err
	}
	return releaseStreamHTTP.Open(ctx, request)
}
