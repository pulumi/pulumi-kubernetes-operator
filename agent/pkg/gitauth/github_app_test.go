// Copyright 2026, Pulumi Corporation.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package gitauth

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func testPrivateKeyPEM(t *testing.T) string {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	return string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}))
}

func useGitHubAPI(t *testing.T, handler http.HandlerFunc) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	previous := gitHubAPIURL
	gitHubAPIURL = server.URL
	t.Cleanup(func() { gitHubAPIURL = previous })
	return server
}

func TestGetGitHubAppInstallationToken(t *testing.T) {
	privateKey := testPrivateKeyPEM(t)

	useGitHubAPI(t, func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPost, r.Method)
		assert.Equal(t, "/app/installations/123/access_tokens", r.URL.Path)
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"token":"ghs_test"}`))
	})

	token, err := GetGitHubAppInstallationToken(t.Context(), "1", "123", privateKey)
	require.NoError(t, err)
	assert.Equal(t, "ghs_test", token)
}

func TestGetGitHubAppInstallationTokenStatusErrors(t *testing.T) {
	privateKey := testPrivateKeyPEM(t)
	reset := strconv.FormatInt(time.Now().Add(10*time.Minute).Unix(), 10)

	for _, test := range []struct {
		name       string
		status     int
		headers    map[string]string
		message    string
		transient  bool
		retryAfter time.Duration
	}{
		{name: "InternalServerError", status: http.StatusInternalServerError, transient: true},
		{name: "BadGateway", status: http.StatusBadGateway, transient: true},
		{name: "ServiceUnavailable", status: http.StatusServiceUnavailable, transient: true},
		{name: "TooManyRequests", status: http.StatusTooManyRequests, transient: true, retryAfter: time.Minute},
		{
			name:       "TooManyRequestsRetryAfter",
			status:     http.StatusTooManyRequests,
			headers:    map[string]string{"Retry-After": "120"},
			transient:  true,
			retryAfter: 2 * time.Minute,
		},
		{
			name:       "PrimaryRateLimit",
			status:     http.StatusForbidden,
			headers:    map[string]string{"X-RateLimit-Remaining": "0", "X-RateLimit-Reset": reset},
			transient:  true,
			retryAfter: 10 * time.Minute,
		},
		{
			name:       "SecondaryRateLimitRetryAfter",
			status:     http.StatusForbidden,
			headers:    map[string]string{"X-RateLimit-Remaining": "4999", "Retry-After": "90"},
			transient:  true,
			retryAfter: 90 * time.Second,
		},
		{
			name:       "SecondaryRateLimitMessage",
			status:     http.StatusForbidden,
			headers:    map[string]string{"X-RateLimit-Remaining": "4999"},
			message:    "You have exceeded a secondary rate limit. Please wait a few minutes before you try again.",
			transient:  true,
			retryAfter: time.Minute,
		},
		{
			name:    "Forbidden",
			status:  http.StatusForbidden,
			headers: map[string]string{"X-RateLimit-Remaining": "4999"},
			message: "Resource not accessible by integration",
		},
		{name: "Unauthorized", status: http.StatusUnauthorized},
		{name: "NotFound", status: http.StatusNotFound},
	} {
		t.Run(test.name, func(t *testing.T) {
			message := test.message
			if message == "" {
				message = "failed"
			}
			body := fmt.Sprintf(`{"message":%q}`, message)
			useGitHubAPI(t, func(w http.ResponseWriter, _ *http.Request) {
				for key, value := range test.headers {
					w.Header().Set(key, value)
				}
				w.WriteHeader(test.status)
				_, _ = w.Write([]byte(body))
			})

			_, err := GetGitHubAppInstallationToken(t.Context(), "1", "123", privateKey)
			require.Error(t, err)
			assert.Equal(t, fmt.Sprintf("GitHub API returned status %d: %s", test.status, body), err.Error())

			wrapped := fmt.Errorf("getting GitHub App installation token: %w", err)
			assert.Equal(t, test.transient, IsTransient(wrapped))
			assert.InDelta(t, test.retryAfter.Seconds(), RetryAfter(wrapped).Seconds(), 2)
		})
	}
}

func TestGetGitHubAppInstallationTokenUnreachable(t *testing.T) {
	server := useGitHubAPI(t, func(http.ResponseWriter, *http.Request) {})
	server.Close()

	_, err := GetGitHubAppInstallationToken(t.Context(), "1", "123", testPrivateKeyPEM(t))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "calling GitHub API: ")
	assert.True(t, IsTransient(err))
	assert.Zero(t, RetryAfter(err))
}

func TestGetGitHubAppInstallationTokenSpecErrors(t *testing.T) {
	useGitHubAPI(t, func(http.ResponseWriter, *http.Request) {
		t.Error("GitHub API should not be called")
	})

	for _, test := range []struct {
		name           string
		installationID string
		privateKey     string
		message        string
	}{
		{
			name:           "MalformedInstallationID",
			installationID: "%zz",
			privateKey:     testPrivateKeyPEM(t),
			message:        "creating GitHub API request: ",
		},
		{
			name:           "InvalidPrivateKey",
			installationID: "123",
			privateKey:     "not a key",
			message:        "creating GitHub App JWT: ",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, err := GetGitHubAppInstallationToken(t.Context(), "1", test.installationID, test.privateKey)
			require.Error(t, err)
			assert.Contains(t, err.Error(), test.message)
			assert.False(t, IsTransient(err))
		})
	}
}
