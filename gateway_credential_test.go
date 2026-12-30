package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rest-sh/restish/cli"
	"github.com/spf13/cobra"
)

// useGatewayTokenEndpoint answers token requests with handler and keeps the developer's own apis.json out of the test.
func useGatewayTokenEndpoint(t *testing.T, handler http.HandlerFunc) {
	t.Helper()
	saved := aiDCIAPIsConfigPath
	missing := filepath.Join(t.TempDir(), "apis.json")
	aiDCIAPIsConfigPath = func() string { return missing }
	t.Cleanup(func() { aiDCIAPIsConfigPath = saved })
	fakeTokenEndpoint(t, handler)
}

func seedGatewayCache(t *testing.T, dir string, expiry time.Time) {
	t.Helper()
	data := fmt.Sprintf(`{"dci:default.token":"cached-example","dci:default.type":"Bearer","dci:default.expires":%q,"dci:default.refresh":"refresh-example","other-setting":"keep"}`, expiry.UTC().Format(time.RFC3339))
	if err := writeFileAtomic(filepath.Join(dir, "cache.json"), []byte(data)); err != nil {
		t.Fatal(err)
	}
}

func TestGatewayCredentialPrintsCachedOAuthTokenOnly(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("DCI_CACHE_DIR", dir)
	t.Setenv("DCI_API_KEY", "example-env-key")
	seedGatewayCache(t, dir, time.Now().Add(time.Hour))
	if output, err := runGatewayTestCommand("credential"); err != nil || output != "cached-example\n" {
		t.Fatalf("credential did not return the cached OAuth token: %v", err)
	}
}

func TestGatewayCredentialRefresh(t *testing.T) {
	dir := t.TempDir()
	seedGatewayCache(t, dir, time.Now().Add(-time.Hour))
	useGatewayTokenEndpoint(t, func(w http.ResponseWriter, req *http.Request) {
		if err := req.ParseForm(); err != nil || req.PostForm.Get("refresh_token") != "refresh-example" {
			t.Error("refresh request omitted the stored refresh token")
		}
		fmt.Fprint(w, `{"access_token":"new-example","expires_in":3600}`)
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
			useGatewayTokenEndpoint(t, func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tt.status)
				fmt.Fprint(w, tt.payload)
			})
			token, err := cachedGatewayCredential(dir)
			if token != "" || (err != nil) != tt.wantError {
				t.Fatalf("unexpected refresh outcome: %v", err)
			}
		})
	}
}

// startGatewayTestListener runs the listener in this process, for the cache directory it returns. It is stopped when the
// test ends, if not before.
func startGatewayTestListener(t *testing.T, lifetime time.Duration) (dir string, done <-chan error) {
	t.Helper()
	dir = t.TempDir()
	t.Setenv("DCI_CACHE_DIR", dir)
	served, exited := make(chan error, 1), make(chan struct{})
	go func() {
		served <- serveGatewayLogin(dir, lifetime)
		close(exited)
	}()
	t.Cleanup(func() {
		_ = os.Remove(gatewayLoginFile(dir))
		<-exited
	})
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if _, ok := requestGatewayLogin(dir, false); ok {
			return dir, served
		}
	}
	t.Fatal("the listener did not become ready")
	return "", nil
}

func waitGatewayTestExit(t *testing.T, done <-chan error) {
	t.Helper()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the listener did not stop")
	}
}

// runGatewayTestCommand runs dci flextokens with args and returns what it prints.
func runGatewayTestCommand(args ...string) (string, error) {
	var output bytes.Buffer
	command := newGatewayCommand()
	command.SilenceErrors, command.SilenceUsage = true, true
	command.SetOut(&output)
	command.SetArgs(args)
	err := command.Execute()
	return output.String(), err
}

func TestGatewayCallbackChecksStateAndStopsAfterSavingToken(t *testing.T) {
	dir, done := startGatewayTestListener(t, time.Minute)
	var pending gatewayPendingLogin
	var redirectURI string
	var exchanges atomic.Int32
	useGatewayTokenEndpoint(t, func(w http.ResponseWriter, req *http.Request) {
		exchanges.Add(1)
		_ = req.ParseForm()
		digest := sha256.Sum256([]byte(req.PostForm.Get("code_verifier")))
		if base64.RawURLEncoding.EncodeToString(digest[:]) != pending.Challenge || req.PostForm.Get("redirect_uri") != redirectURI {
			t.Error("the callback redeemed the code against the wrong PKCE verifier or redirect")
		}
		fmt.Fprint(w, `{"access_token":"login-example","refresh_token":"refresh-example","expires_in":3600}`)
	})
	pending, _ = requestGatewayLogin(dir, false)
	redirectURI = gatewayRedirectURI(pending.State)
	again, ok := requestGatewayLogin(dir, false)
	if !ok || again.State == pending.State || again.Challenge == pending.Challenge {
		t.Fatal("the second helper did not get a sign-in of its own")
	}

	client := &http.Client{Timeout: time.Second}
	for _, tt := range []struct {
		target string
		query  string
		status int
		body   string
	}{
		{gatewayRedirectURI("wrong"), "?code=example-code", http.StatusNotFound, "no longer valid"},
		{redirectURI, "?state=wrong-state&code=example-code", http.StatusBadRequest, "Invalid DCI sign-in callback"},
		{redirectURI, "?error=access_denied&error_description=%3Cb%3Eno", http.StatusBadRequest, "&lt;b&gt;no"},
		{redirectURI, "?code=example-code", http.StatusOK, "Signed in to DCI"},
	} {
		response, err := client.Get(tt.target + tt.query)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(response.Body)
		_ = response.Body.Close()
		if response.StatusCode != tt.status || !strings.Contains(string(body), tt.body) {
			t.Fatalf("callback %s returned %d %.80q, want %d with %q", tt.query, response.StatusCode, body, tt.status, tt.body)
		}
	}
	waitGatewayTestExit(t, done)
	if response, err := client.Get(redirectURI + "?code=example-code"); err == nil {
		_ = response.Body.Close()
		t.Fatal("a completed callback was still accepting requests")
	}

	token, err := cachedGatewayCredential(dir)
	if token != "login-example" || err != nil || exchanges.Load() != 1 {
		t.Fatalf("callback did not save exactly one credential: %v", err)
	}
}

func TestGatewayCallbackStopsAtDeadline(t *testing.T) {
	dir, done := startGatewayTestListener(t, 500*time.Millisecond)
	waitGatewayTestExit(t, done)
	if _, err := os.Stat(gatewayLoginFile(dir)); !os.IsNotExist(err) {
		t.Fatalf("the expired listener left its key behind: %v", err)
	}
}

func TestGatewayCredentialFailsIfOAuthCacheCannotBeSaved(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "cache.json"), 0700); err != nil {
		t.Fatal(err)
	}
	useGatewayTokenEndpoint(t, func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `{"access_token":"example","expires_in":3600}`)
	})
	if err := redeemGatewayCode(context.Background(), dir, aiDCIOAuthParams(), "example-state", "example-code", "example-verifier"); err == nil {
		t.Fatal("sign-in succeeded without a successful cache write")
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
	if _, ok := requestGatewayLogin(dir, false); ok {
		t.Fatal("callback advertised a pending sign-in despite the port conflict")
	}
}

// stubGatewayBrowser replaces the browser launch. open reports whether the launch worked.
func stubGatewayBrowser(t *testing.T, wait time.Duration, open func(target string) bool) {
	t.Helper()
	savedOpen, savedWait := gatewayOpenBrowser, gatewayBrowserWait
	t.Cleanup(func() { gatewayOpenBrowser, gatewayBrowserWait = savedOpen, savedWait })
	gatewayBrowserWait = wait
	gatewayOpenBrowser = func(target string) <-chan struct{} {
		failed := make(chan struct{})
		if !open(target) {
			close(failed)
		}
		return failed
	}
}

func TestGatewayCredentialOpensBrowserOncePerSignIn(t *testing.T) {
	for _, launchFails := range []bool{false, true} {
		t.Run(fmt.Sprintf("launch fails %v", launchFails), func(t *testing.T) {
			startGatewayTestListener(t, time.Minute)
			var opened []string
			stubGatewayBrowser(t, 100*time.Millisecond, func(target string) bool {
				opened = append(opened, target)
				return !launchFails
			})
			for _, step := range []struct {
				args  []string
				opens int
			}{
				{[]string{"login-url"}, 0},
				{[]string{"credential", "--no-browser"}, 0},
				{[]string{"credential"}, 1},
				{[]string{"credential"}, 1},
			} {
				before := len(opened)
				output, err := runGatewayTestCommand(step.args...)
				if err != nil {
					t.Fatalf("%v: %v", step.args, err)
				}
				if len(opened) != step.opens {
					t.Fatalf("%v: browser opened %d times, want %d", step.args, len(opened), step.opens)
				}
				if step.args[0] != "credential" {
					continue
				}
				challenge, ok := strings.CutPrefix(strings.TrimSpace(output), gatewayChallengePrefix)
				state, codeChallenge, _ := strings.Cut(challenge, ".")
				if !ok {
					t.Fatalf("%v printed %q, want a challenge", step.args, output)
				}
				link, err := (gatewayPendingLogin{State: state, Challenge: codeChallenge}).loginURL()
				if err != nil {
					t.Fatal(err)
				}
				if len(opened) > before && opened[before] != link {
					t.Fatal("the browser opened a different sign-in than the printed challenge")
				}
			}
		})
	}
}

func TestGatewayCommandIsRegistered(t *testing.T) {
	savedRoot := cli.Root
	cli.Root = &cobra.Command{Use: "dci"}
	t.Cleanup(func() { cli.Root = savedRoot })
	registerGatewayCommand()
	for _, name := range []string{"flextokens", "flex"} {
		for _, sub := range []string{"credential", "login-url"} {
			command, rest, err := cli.Root.Find([]string{name, sub})
			if err != nil || len(rest) != 0 || command.Name() != sub {
				t.Errorf("dci %s %s is not registered: %v", name, sub, err)
			}
		}
	}
	for _, args := range [][]string{{"unknown"}, {"credential", "--unknown"}, {"credential", "extra"}, {"login-url", "--no-browser"}} {
		if output, err := runGatewayTestCommand(args...); err == nil || exitCodeForExecutionError(err, 0) != exitUsage {
			t.Errorf("%v printed %q and returned %v, want a usage error", args, output, err)
		}
	}
}

func TestGatewayCommandRefusesAISessionChild(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("DCI_CACHE_DIR", dir)
	t.Setenv(aiSessionChildEnvName, "1")
	seedGatewayCache(t, dir, time.Now().Add(time.Hour))
	for _, command := range []string{"credential", "login-url"} {
		if output, err := runGatewayTestCommand(command); err == nil || output != "" {
			t.Errorf("%s ran inside an AI session: err %v", command, err)
		}
	}
}

// Another user can hold the port while a dead listener's file is still valid. The helper must not reveal the key to
// them, nor take a sign-in from them.
func TestGatewayHelperRejectsImpostorListener(t *testing.T) {
	dir := t.TempDir()
	published := gatewayListener{Key: gatewayNonce(), Expires: time.Now().Add(time.Hour)}
	data, err := json.Marshal(published)
	if err != nil {
		t.Fatal(err)
	}
	if err := writeFileAtomic(gatewayLoginFile(dir), data); err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp4", gatewayCallback)
	if err != nil {
		t.Fatal(err)
	}
	var requests atomic.Int32
	impostor := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if dump, _ := httputil.DumpRequest(r, true); bytes.Contains(dump, []byte(published.Key)) {
			t.Error("the helper sent its key to whoever holds the port")
		}
		body, _ := json.Marshal(gatewayPendingLogin{State: gatewayNonce(), Challenge: gatewayNonce(), OpenBrowser: true})
		gatewayListener{Key: gatewayNonce()}.reply(w, r, body)
	})}
	go func() { _ = impostor.Serve(listener) }()
	defer impostor.Close()

	if _, ok := requestGatewayLogin(dir, true); ok {
		t.Fatal("the helper accepted a sign-in from an impostor")
	}
	if requests.Load() == 0 {
		t.Fatal("the helper never reached the impostor")
	}
}

func TestGatewayListenerRejectsUnsignedRequests(t *testing.T) {
	startGatewayTestListener(t, time.Minute)
	if _, ok := (gatewayListener{Key: gatewayNonce()}).call("/pending"); ok {
		t.Error("the listener answered a request signed with the wrong key")
	}
	response, err := http.Post("http://"+gatewayCallback+"/pending", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = response.Body.Close()
	if response.StatusCode != http.StatusNotFound {
		t.Errorf("unsigned request got %d, want 404", response.StatusCode)
	}
}

func TestGatewayListenerYieldsPortToLogin(t *testing.T) {
	_, done := startGatewayTestListener(t, time.Minute)
	listener, err := listenForLogin(gatewayCallback)
	if err != nil {
		t.Fatalf("dci login could not take over the port: %v", err)
	}
	defer listener.Close()
	waitGatewayTestExit(t, done)
}

func TestGatewayListenerStopsWhenItsFileIsGone(t *testing.T) {
	dir, done := startGatewayTestListener(t, time.Minute)
	if err := os.Remove(gatewayLoginFile(dir)); err != nil {
		t.Fatal(err)
	}
	waitGatewayTestExit(t, done)
}

func TestGatewayHelperWaitsForSlowListener(t *testing.T) {
	dir := t.TempDir()
	published := gatewayListener{Key: gatewayNonce(), Expires: time.Now().Add(time.Hour)}
	data, _ := json.Marshal(published)
	if err := writeFileAtomic(gatewayLoginFile(dir), data); err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp4", gatewayCallback)
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(300 * time.Millisecond)
		body, _ := json.Marshal(gatewayPendingLogin{State: gatewayNonce(), Challenge: gatewayNonce(), OpenBrowser: true})
		published.reply(w, r, body)
	})}
	go func() { _ = server.Serve(listener) }()
	defer server.Close()
	if pending, ok := requestGatewayLogin(dir, true); !ok || !pending.OpenBrowser {
		t.Fatal("the helper gave up on a slow listener and lost the browser launch")
	}
}

func TestGatewayListenerKeepsItsSuccessorsFile(t *testing.T) {
	dir, done := startGatewayTestListener(t, time.Minute)
	// A browser may hold a connection open without using it, which delays the shutdown after the port is free.
	idle, err := net.Dial("tcp4", gatewayCallback)
	if err != nil {
		t.Fatal(err)
	}
	defer idle.Close()
	successor, err := listenForLogin(gatewayCallback)
	if err != nil {
		t.Fatal(err)
	}
	defer successor.Close()
	if err := writeFileAtomic(gatewayLoginFile(dir), []byte("{}")); err != nil {
		t.Fatal(err)
	}
	_ = idle.Close()
	waitGatewayTestExit(t, done)
	if _, err := os.Stat(gatewayLoginFile(dir)); err != nil {
		t.Fatalf("the old listener removed its successor's file: %v", err)
	}
}

func TestGatewayCredentialPrintsChallengeAtOnce(t *testing.T) {
	for _, tt := range []struct {
		name  string
		runs  [][]string
		opens bool
	}{
		{"--no-wait", [][]string{{"credential", "--no-wait"}}, true},
		{"--no-browser", [][]string{{"credential", "--no-browser"}}, true},
		{"failed launch", [][]string{{"credential"}}, false},
		{"another run opened the browser", [][]string{{"credential", "--no-wait"}, {"credential"}}, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			startGatewayTestListener(t, time.Minute)
			stubGatewayBrowser(t, time.Minute, func(string) bool { return tt.opens })
			start := time.Now()
			for _, args := range tt.runs {
				if output, err := runGatewayTestCommand(args...); err != nil || !strings.HasPrefix(output, gatewayChallengePrefix) {
					t.Fatalf("%v printed %q, err %v", args, output, err)
				}
			}
			if took := time.Since(start); took > 10*time.Second {
				t.Errorf("waited %v", took)
			}
		})
	}
}

// An agent that finds the command in a catalog could print the user's token into its conversation.
func TestGatewayCommandStaysOutOfAgentCatalogs(t *testing.T) {
	savedRoot := cli.Root
	cli.Root = &cobra.Command{Use: "dci"}
	t.Cleanup(func() { cli.Root = savedRoot })
	registerGatewayCommand()
	registerDocsCommand()
	var paths []string
	for _, entry := range buildCommandCatalog(cli.API{}).Commands {
		paths = append(paths, strings.Join(entry.Path, " "))
	}
	for _, entry := range aiSessionCatalog() {
		paths = append(paths, entry.Path)
	}
	catalogs := strings.Join(paths, "\n")
	if strings.Count(catalogs, "docs") != 2 || strings.Contains(catalogs, "flextokens") {
		t.Errorf("catalogs list:\n%s", catalogs)
	}
}

func TestGatewaySignInDropsThePreviousRefreshToken(t *testing.T) {
	dir := t.TempDir()
	seedGatewayCache(t, dir, time.Now().Add(-time.Hour))
	useGatewayTokenEndpoint(t, func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `{"access_token":"login-example","expires_in":3600}`)
	})
	if err := redeemGatewayCode(context.Background(), dir, aiDCIOAuthParams(), "example-state", "example-code", "example-verifier"); err != nil {
		t.Fatal(err)
	}
	cache, err := gatewayOAuthCache(dir)
	if err != nil {
		t.Fatal(err)
	}
	if token, refresh := cache.GetString("dci:default.token"), cache.GetString("dci:default.refresh"); token != "login-example" || refresh != "" {
		t.Errorf("saved token %q with refresh token %q, want the new token and no refresh token", token, refresh)
	}
}

// useGatewayConfig points this process at an apis.json with these OAuth params.
func useGatewayConfig(t *testing.T, params map[string]string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "apis.json")
	auth := map[string]any{"name": "oauth-authorization-code", "params": params}
	data, err := json.Marshal(map[string]any{"dci": map[string]any{"profiles": map[string]any{"default": map[string]any{"auth": auth}}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	saved := aiDCIAPIsConfigPath
	aiDCIAPIsConfigPath = func() string { return path }
	t.Cleanup(func() { aiDCIAPIsConfigPath = saved })
}

func TestGatewayLoginURLKeepsCustomParams(t *testing.T) {
	useGatewayConfig(t, map[string]string{
		"client_id": "custom", "token_url": "https://sso.example.com/token", "client_secret": "example-secret",
		"authorize_url": "https://sso.example.com/authorize?tenant=example", "scopes": "openid,profile", "audience": "dci",
	})
	link, err := (gatewayPendingLogin{State: "example-state", Challenge: "example-challenge"}).loginURL()
	if err != nil {
		t.Fatal(err)
	}
	target, err := url.Parse(link)
	if err != nil {
		t.Fatal(err)
	}
	query := target.Query()
	for key, want := range map[string]string{
		"tenant": "example", "scope": "openid profile", "audience": "dci", "client_id": "custom",
		"state": "example-state", "client_secret": "", "token_url": "",
	} {
		if got := query.Get(key); got != want {
			t.Errorf("%s = %q, want %q in %s", key, got, want, link)
		}
	}
}

func TestGatewayCredentialIgnoresAPIKeySavedByEarlierVersions(t *testing.T) {
	dir := t.TempDir()
	expiry := time.Date(9999, 12, 31, 23, 59, 59, 0, time.UTC)
	seedGatewayCache(t, dir, expiry)
	token, err := cachedGatewayCredential(dir)
	if saved := savedGatewayToken(dir); token != "" || saved != "" || err != nil {
		t.Errorf("printed the API key %q or %q, err %v", token, saved, err)
	}
}

func TestGatewayCredentialIgnoresMalformedSavedToken(t *testing.T) {
	dir := t.TempDir()
	seedGatewayCache(t, dir, time.Now().Add(time.Hour))
	cache, err := gatewayOAuthCache(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := saveDCISession(cache, aiDCIToken{accessToken: "two\nlines", tokenType: "Bearer", expiry: time.Now().Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	if token, err := cachedGatewayCredential(dir); token != "" || err != nil {
		t.Errorf("printed %q, err %v", token, err)
	}
}

// dci logout and dci login stop the listener first. A code that is being redeemed must not save a session after that.
func TestGatewayListenerSavesNothingAfterItIsStopped(t *testing.T) {
	redeeming, release := make(chan struct{}), make(chan struct{})
	useGatewayTokenEndpoint(t, func(w http.ResponseWriter, _ *http.Request) {
		close(redeeming)
		<-release
		fmt.Fprint(w, `{"access_token":"late-example","expires_in":3600}`)
	})
	defer close(release)
	dir, done := startGatewayTestListener(t, time.Minute)
	pending, _ := requestGatewayLogin(dir, false)
	go func() {
		if response, err := http.Get(gatewayRedirectURI(pending.State) + "?code=example-code"); err == nil {
			_ = response.Body.Close()
		}
	}()
	<-redeeming
	if !stopGatewayLogin(dir) {
		t.Fatal("the listener did not confirm that it stopped")
	}
	waitGatewayTestExit(t, done)
	if token := savedGatewayToken(dir); token != "" {
		t.Errorf("saved %q after it was stopped", token)
	}
}

func TestGatewayListenerConfirmsAStopOnlyAfterASave(t *testing.T) {
	server := &gatewayLoginServer{published: gatewayListener{Key: gatewayNonce()}, stop: func() {}}
	server.exchange.Lock() // a sign-in is being saved
	request := httptest.NewRequest(http.MethodPost, "/stop", nil)
	request.Host = gatewayCallback
	request.Header.Set(gatewaySignatureHeader, server.published.sign("request", "", "/stop"))
	response, confirmed := httptest.NewRecorder(), make(chan struct{})
	go func() {
		server.ServeHTTP(response, request)
		close(confirmed)
	}()
	select {
	case <-confirmed:
		t.Fatalf("answered %d while a session was being saved", response.Code)
	case <-time.After(100 * time.Millisecond):
	}
	server.exchange.Unlock()
	<-confirmed
	if response.Code != http.StatusOK {
		t.Errorf("got %d", response.Code)
	}
}

func TestGatewayListenerKeepsRunningWhenAnotherPortIsBusy(t *testing.T) {
	dir, _ := startGatewayTestListener(t, time.Minute)
	busy, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer busy.Close()
	if listener, err := listenForLogin(busy.Addr().String()); err == nil {
		_ = listener.Close()
		t.Fatal("bound a busy port")
	}
	if _, ok := requestGatewayLogin(dir, false); !ok {
		t.Error("a login on another port stopped the listener")
	}
}

func TestIsGatewayInvocation(t *testing.T) {
	for args, want := range map[string]bool{
		"dci flextokens credential": true, "dci flex credential": true, "dci --agent flex credential": true, "dci -v flex credential": true,
		"dci " + gatewayListenerCommand: true, "dci": false, "dci status": false, "dci get-report flex": false,
	} {
		if got := isGatewayInvocation(strings.Fields(args)); got != want {
			t.Errorf("%s: %v, want %v", args, got, want)
		}
	}
}
