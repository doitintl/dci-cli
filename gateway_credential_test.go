package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type gatewayTokenTransport func(*http.Request) (*http.Response, error)

func (transport gatewayTokenTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return transport(req)
}

func useGatewayTokenTransport(t *testing.T, transport gatewayTokenTransport) {
	t.Helper()
	saved := gatewayHTTP
	gatewayHTTP = &http.Client{Transport: transport, Timeout: 2 * time.Second}
	t.Cleanup(func() { gatewayHTTP = saved })
}

func seedGatewayCache(t *testing.T, dir string, expiry time.Time) {
	t.Helper()
	data := fmt.Sprintf(`{"dci:default.token":"cached-example","dci:default.type":"Bearer","dci:default.expires":%q,"dci:default.refresh":"refresh-example","other-setting":"keep"}`, expiry.UTC().Format(time.RFC3339))
	if err := writeGatewayCacheFile(dir, "cache.json", []byte(data)); err != nil {
		t.Fatal(err)
	}
}

func gatewayTokenReply(status int, payload string) *http.Response {
	return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(payload))}
}

func TestGatewayCredentialPrintsCachedOAuthTokenOnly(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("DCI_CACHE_DIR", dir)
	t.Setenv("DCI_API_KEY", "example-env-key")
	seedGatewayCache(t, dir, time.Now().Add(time.Hour))
	var output bytes.Buffer
	if err := runGatewayCommand([]string{"gateway", "credential"}, &output); err != nil || output.String() != "cached-example\n" {
		t.Fatalf("credential did not return the cached OAuth token: %v", err)
	}
}

func TestGatewayCredentialRefresh(t *testing.T) {
	dir := t.TempDir()
	seedGatewayCache(t, dir, time.Now().Add(-time.Hour))
	useGatewayTokenTransport(t, func(req *http.Request) (*http.Response, error) {
		if err := req.ParseForm(); err != nil || req.PostForm.Get("refresh_token") != "refresh-example" {
			t.Error("refresh request omitted the stored refresh token")
		}
		return gatewayTokenReply(http.StatusOK, `{"access_token":"new-example","expires_in":3600}`), nil
	})
	token, err := cachedGatewayCredential(dir)
	if token != "new-example" || err != nil {
		t.Fatalf("refresh did not return a new credential: %v", err)
	}
	cache, err := gatewayOAuthCache(dir)
	if err != nil || cache.GetString("dci:default.refresh") != "refresh-example" || cache.GetString("other-setting") != "keep" {
		t.Fatalf("refresh did not preserve the existing cache entries: %v", err)
	}
}

func TestGatewayCredentialDistinguishesRefreshFailureFromRevocation(t *testing.T) {
	for _, tt := range []struct {
		status    int
		payload   string
		wantError bool
	}{
		{http.StatusBadRequest, `{"error":"invalid_grant"}`, false},
		{http.StatusServiceUnavailable, `{"error":"unavailable"}`, true},
	} {
		t.Run(fmt.Sprint(tt.status), func(t *testing.T) {
			dir := t.TempDir()
			seedGatewayCache(t, dir, time.Now().Add(-time.Hour))
			useGatewayTokenTransport(t, func(*http.Request) (*http.Response, error) {
				return gatewayTokenReply(tt.status, tt.payload), nil
			})
			token, err := cachedGatewayCredential(dir)
			if token != "" || (err != nil) != tt.wantError {
				t.Fatalf("unexpected refresh outcome: %v", err)
			}
		})
	}
}

func waitGatewayTestListener(t *testing.T, dir string, done <-chan error) gatewayPendingLogin {
	t.Helper()
	timeout := time.After(time.Second)
	for {
		select {
		case err := <-done:
			t.Fatalf("callback listener exited early: %v", err)
		case <-timeout:
			t.Fatal("callback listener did not become ready")
		case <-time.After(10 * time.Millisecond):
			if pending, ok := requestGatewayLogin(dir); ok {
				return pending
			}
		}
	}
}

func TestGatewayCallbackChecksStateAndStopsAfterSavingToken(t *testing.T) {
	dir := t.TempDir()
	var exchanges atomic.Int32
	var expectedChallenge, expectedPath atomic.Value
	useGatewayTokenTransport(t, func(req *http.Request) (*http.Response, error) {
		exchanges.Add(1)
		_ = req.ParseForm()
		digest := sha256.Sum256([]byte(req.PostForm.Get("code_verifier")))
		if base64.RawURLEncoding.EncodeToString(digest[:]) != expectedChallenge.Load() || req.PostForm.Get("redirect_uri") != gatewayRedirect+expectedPath.Load().(string) {
			t.Error("the callback redeemed the code against the wrong PKCE verifier or redirect")
		}
		return gatewayTokenReply(http.StatusOK, `{"access_token":"login-example","refresh_token":"refresh-example","expires_in":3600}`), nil
	})

	done := make(chan error, 1)
	go func() { done <- serveGatewayLogin(dir, 3*time.Second) }()
	pending := waitGatewayTestListener(t, dir, done)
	expectedChallenge.Store(pending.Challenge)
	expectedPath.Store(pending.callbackPath())
	again, err := startGatewayLogin(dir)
	if err != nil || again.State == pending.State || again.Challenge == pending.Challenge || again.Expires != pending.Expires {
		t.Fatalf("second helper did not get a fresh challenge from the running listener: %v", err)
	}

	client := &http.Client{Timeout: time.Second}
	for _, tt := range []struct {
		path   string
		query  string
		status int
	}{
		{"/oauth/callback/wrong", "?code=example-code", http.StatusNotFound},
		{pending.callbackPath(), "?state=wrong-state&code=example-code", http.StatusBadRequest},
		{pending.callbackPath(), "?code=example-code", http.StatusOK},
	} {
		response, err := client.Get(gatewayRedirect + tt.path + tt.query)
		if err != nil {
			t.Fatal(err)
		}
		_ = response.Body.Close()
		if response.StatusCode != tt.status {
			t.Fatalf("callback status %d, want %d", response.StatusCode, tt.status)
		}
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("callback did not shut down after sign-in")
	}
	replay := gatewayRedirect + pending.callbackPath() + "?" + (url.Values{"state": {pending.State}, "code": {"example-code"}}).Encode()
	if response, err := client.Get(replay); err == nil {
		_ = response.Body.Close()
		t.Fatal("a completed callback was still accepting requests")
	}

	token, err := cachedGatewayCredential(dir)
	if token != "login-example" || err != nil || exchanges.Load() != 1 {
		t.Fatalf("callback did not save exactly one credential: %v", err)
	}
}

func TestGatewayCallbackStopsAtDeadline(t *testing.T) {
	dir := t.TempDir()
	done := make(chan error, 1)
	go func() { done <- serveGatewayLogin(dir, 150*time.Millisecond) }()
	waitGatewayTestListener(t, dir, done)
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("callback listener did not stop at expiry")
	}
	if _, ok := requestGatewayLogin(dir); ok {
		t.Fatal("expired sign-in is still active")
	}
}

func TestGatewayCredentialFailsIfOAuthCacheCannotBeSaved(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "cache.json"), 0700); err != nil {
		t.Fatal(err)
	}
	useGatewayTokenTransport(t, func(*http.Request) (*http.Response, error) {
		return gatewayTokenReply(http.StatusOK, `{"access_token":"example","expires_in":3600}`), nil
	})
	token, err := exchangeGatewayCredential(context.Background(), dir, url.Values{"grant_type": {"authorization_code"}})
	if err == nil || token != "" {
		t.Fatal("a token was returned without a successful cache write")
	}
}

func TestGatewayCallbackDoesNotReplaceAnOccupiedPort(t *testing.T) {
	listener, err := net.Listen("tcp4", gatewayCallback)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()

	dir := t.TempDir()
	if err := serveGatewayLogin(dir, time.Second); err == nil {
		t.Fatal("callback unexpectedly bound an occupied port")
	}
	if _, ok := requestGatewayLogin(dir); ok {
		t.Fatal("callback advertised a pending sign-in despite the port conflict")
	}
}

func TestGatewayPendingFlowsDropTheOldestWhenFull(t *testing.T) {
	flows := gatewayPendingFlows{verifiers: make(map[string]string)}
	first := flows.start(time.Now().Add(time.Minute))
	var last gatewayPendingLogin
	for range gatewayPendingLimit {
		last = flows.start(time.Now().Add(time.Minute))
	}
	if _, ok := flows.verifier(first.State); ok {
		t.Fatal("the oldest sign-in survived a full set")
	}
	verifier, ok := flows.verifier(last.State)
	digest := sha256.Sum256([]byte(verifier))
	if !ok || base64.RawURLEncoding.EncodeToString(digest[:]) != last.Challenge || len(flows.verifiers) != gatewayPendingLimit {
		t.Fatal("the newest sign-in lost its PKCE verifier")
	}
}
