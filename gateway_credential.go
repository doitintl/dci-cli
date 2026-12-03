// Gateway credentials for Codex and Claude Code use the shared DCI OAuth session.
package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/spf13/viper"
)

const (
	gatewayRedirect        = "http://localhost:8484"
	gatewayCallback        = "127.0.0.1:8484"
	gatewayConsole         = "https://console.doit.com"
	gatewayChallengePrefix = "dci-login-v2."
	gatewayLoginLifetime   = time.Hour
	gatewayPendingLimit    = 32
)

var gatewayHTTP = &http.Client{
	Timeout:       15 * time.Second,
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

type gatewayPendingLogin struct {
	State     string
	Challenge string
	Expires   time.Time
}

// gatewayListener is what gateway-login.json publishes: the key that lets a helper ask the running listener for a
// sign-in. Only the user can read the file, so only the user's helpers can.
type gatewayListener struct {
	Key     string
	Expires time.Time
}

func (pending gatewayPendingLogin) credential() string {
	return gatewayChallengePrefix + pending.State + "." + pending.Challenge
}

func (pending gatewayPendingLogin) callbackPath() string {
	return "/oauth/callback/" + pending.State
}

func (pending gatewayPendingLogin) loginURL() string {
	return gatewayConsole + "/sign-in/oauth?" + (url.Values{
		"client_id":             {"cli"},
		"response_type":         {"code"},
		"redirect_uri":          {gatewayRedirect + pending.callbackPath()},
		"code_challenge_method": {"S256"},
		"code_challenge":        {pending.Challenge},
		"state":                 {pending.State},
	}).Encode()
}

func runGatewayCommand(args []string, out io.Writer) error {
	dir := restishCacheDir()
	if dir == "" {
		return errors.New("could not locate the DCI credential cache")
	}
	if len(args) == 1 && args[0] == "__gateway-login" {
		return serveGatewayLogin(dir, gatewayLoginLifetime)
	}
	if len(args) != 2 || (args[1] != "credential" && args[1] != "login-url") {
		return errors.New("Usage: dci gateway credential | dci gateway login-url")
	}
	if args[1] == "credential" {
		token, err := cachedGatewayCredential(dir)
		if err != nil {
			return err
		}
		if token != "" {
			_, err = fmt.Fprintln(out, token)
			return err
		}
	}
	pending, err := startGatewayLogin(dir)
	if err != nil {
		return err
	}
	value := pending.credential()
	if args[1] == "login-url" {
		value = pending.loginURL()
	}
	_, err = fmt.Fprintln(out, value)
	return err
}

func gatewayOAuthCache(dir string) (*viper.Viper, error) {
	cache := viper.New()
	cache.SetConfigFile(filepath.Join(dir, "cache.json"))
	if err := cache.ReadInConfig(); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, errors.New("could not read the DCI credential cache")
	}
	return cache, nil
}

func cachedGatewayCredential(dir string) (string, error) {
	cache, err := gatewayOAuthCache(dir)
	if err != nil {
		return "", err
	}
	token, refresh := cache.GetString("dci:default.token"), cache.GetString("dci:default.refresh")
	expiry := cache.GetTime("dci:default.expires")
	if token != "" && strings.EqualFold(cache.GetString("dci:default.type"), "Bearer") && expiry.After(time.Now().Add(10*time.Second)) {
		return token, nil
	}
	if refresh == "" {
		return "", nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	return exchangeGatewayCredential(ctx, dir, url.Values{
		"grant_type":    {"refresh_token"},
		"client_id":     {"cli"},
		"refresh_token": {refresh},
	})
}

func exchangeGatewayCredential(ctx context.Context, dir string, form url.Values) (string, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, gatewayConsole+"/api/auth/token", strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := gatewayHTTP.Do(request)
	if err != nil {
		return "", errors.New("could not reach DCI Console for sign-in")
	}
	defer resp.Body.Close()
	var result struct {
		oauthTokenResponse
		Error string `json:"error"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&result); err != nil {
		return "", errors.New("could not read the DCI Console sign-in response")
	}
	if form.Get("grant_type") == "refresh_token" &&
		(resp.StatusCode == http.StatusBadRequest || resp.StatusCode == http.StatusUnauthorized) &&
		(result.Error == "invalid_grant" || result.Error == "invalid_token") {
		return "", nil
	}
	if resp.StatusCode != http.StatusOK || result.AccessToken == "" || strings.ContainsAny(result.AccessToken, " \r\n\t") {
		return "", errors.New("DCI Console could not issue a sign-in token")
	}
	if result.Expiry.IsZero() && result.ExpiresIn > 0 {
		result.Expiry = time.Now().Add(result.ExpiresIn * time.Second)
	}
	if !result.Expiry.After(time.Now()) {
		return "", errors.New("DCI Console issued an expired sign-in token")
	}
	cache, err := gatewayOAuthCache(dir)
	if err != nil {
		return "", err
	}
	cache.Set("dci:default.token", result.AccessToken)
	cache.Set("dci:default.type", "Bearer")
	cache.Set("dci:default.expires", result.Expiry)
	if result.RefreshToken != "" || form.Get("grant_type") == "authorization_code" {
		cache.Set("dci:default.refresh", result.RefreshToken)
	}
	data, err := json.Marshal(cache.AllSettings())
	if err != nil {
		return "", errors.New("could not encode the DCI credential cache")
	}
	if err := writeGatewayCacheFile(dir, "cache.json", data); err != nil {
		return "", errors.New("could not save the DCI sign-in token")
	}
	return result.AccessToken, nil
}

func writeGatewayCacheFile(dir, name string, data []byte) error {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	file, err := os.CreateTemp(dir, ".gateway-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	_, writeErr := file.Write(data)
	if err := errors.Join(writeErr, file.Close()); err != nil {
		return err
	}
	return os.Rename(file.Name(), filepath.Join(dir, name))
}

func gatewayLoginFile(dir string) string { return filepath.Join(dir, "gateway-login.json") }

// requestGatewayLogin asks the running listener for a new pending sign-in. Every helper run prints a fresh challenge,
// so a gateway can tell a client's cached copy from a new request.
func requestGatewayLogin(dir string) (gatewayPendingLogin, bool) {
	var listener gatewayListener
	var pending gatewayPendingLogin
	data, err := os.ReadFile(gatewayLoginFile(dir))
	if err != nil || json.Unmarshal(data, &listener) != nil || len(listener.Key) != 43 || !listener.Expires.After(time.Now()) {
		return pending, false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+gatewayCallback+"/pending", nil)
	if err != nil {
		return pending, false
	}
	request.Header.Set("Authorization", "Bearer "+listener.Key)
	client := http.Client{
		Transport:     &http.Transport{DisableKeepAlives: true},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	response, err := client.Do(request)
	if err != nil {
		return pending, false
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK || json.NewDecoder(io.LimitReader(response.Body, 1<<10)).Decode(&pending) != nil ||
		len(pending.State) != 43 || len(pending.Challenge) != 43 {
		return gatewayPendingLogin{}, false
	}
	return pending, true
}

func startGatewayLogin(dir string) (gatewayPendingLogin, error) {
	if pending, ok := requestGatewayLogin(dir); ok {
		return pending, nil
	}
	executable, err := os.Executable()
	if err != nil {
		return gatewayPendingLogin{}, err
	}
	cmd := exec.Command(executable, "__gateway-login")
	detachGatewayLogin(cmd)
	if err := cmd.Start(); err != nil {
		return gatewayPendingLogin{}, err
	}
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	tick := time.NewTicker(25 * time.Millisecond)
	defer tick.Stop()
	timeout := time.NewTimer(time.Second)
	defer timeout.Stop()
	for {
		select {
		case <-exited:
			// Another helper may have bound the callback and still be publishing it.
			exited = nil
		case <-tick.C:
			if pending, ok := requestGatewayLogin(dir); ok {
				return pending, nil
			}
		case <-timeout.C:
			return gatewayPendingLogin{}, errors.New("could not start DCI sign-in on localhost:8484. Close another DCI login or check the credential cache and retry")
		}
	}
}

// gatewayPendingFlows holds the verifier of every sign-in the listener handed out. A full set drops its oldest flow, so
// a client that keeps asking costs memory for 32 flows at most.
type gatewayPendingFlows struct {
	mutex     sync.Mutex
	verifiers map[string]string
	order     []string
}

func (flows *gatewayPendingFlows) start(expires time.Time) gatewayPendingLogin {
	verifier := gatewayNonce()
	digest := sha256.Sum256([]byte(verifier))
	pending := gatewayPendingLogin{State: gatewayNonce(), Challenge: base64.RawURLEncoding.EncodeToString(digest[:]), Expires: expires}
	flows.mutex.Lock()
	defer flows.mutex.Unlock()
	if len(flows.order) == gatewayPendingLimit {
		delete(flows.verifiers, flows.order[0])
		flows.order = flows.order[1:]
	}
	flows.verifiers[pending.State] = verifier
	flows.order = append(flows.order, pending.State)
	return pending
}

func (flows *gatewayPendingFlows) verifier(state string) (string, bool) {
	flows.mutex.Lock()
	defer flows.mutex.Unlock()
	verifier, ok := flows.verifiers[state]
	return verifier, ok
}

func gatewayNonce() string {
	var data [32]byte
	_, _ = rand.Read(data[:])
	return base64.RawURLEncoding.EncodeToString(data[:])
}

func serveGatewayLogin(dir string, lifetime time.Duration) error {
	listener, err := net.Listen("tcp4", gatewayCallback)
	if err != nil {
		return err
	}
	defer listener.Close()
	published := gatewayListener{Key: gatewayNonce(), Expires: time.Now().Add(lifetime)}
	data, err := json.Marshal(published)
	if err != nil {
		return err
	}
	if err := writeGatewayCacheFile(dir, "gateway-login.json", data); err != nil {
		return err
	}
	defer os.Remove(gatewayLoginFile(dir))

	ctx, stop := context.WithDeadline(context.Background(), published.Expires)
	defer stop()
	flows := gatewayPendingFlows{verifiers: make(map[string]string)}
	var exchange sync.Mutex
	server := &http.Server{
		ReadHeaderTimeout: 2 * time.Second,
		MaxHeaderBytes:    8 << 10,
		WriteTimeout:      20 * time.Second,
		IdleTimeout:       5 * time.Second,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set("Referrer-Policy", "no-referrer")
			if r.Method == http.MethodPost && r.URL.Path == "/pending" && r.Host == gatewayCallback &&
				r.Header.Get("Authorization") == "Bearer "+published.Key && ctx.Err() == nil {
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(flows.start(published.Expires))
				return
			}
			state, found := strings.CutPrefix(r.URL.Path, "/oauth/callback/")
			verifier, known := flows.verifier(state)
			if r.Method != http.MethodGet || r.Host != "localhost:8484" || !found || !known {
				http.NotFound(w, r)
				return
			}
			pending := gatewayPendingLogin{State: state}
			query := r.URL.Query()
			// Older Console sign-in pages omit query state. The callback path still binds this flow to its nonce.
			states := query["state"]
			if (len(states) != 0 && (len(states) != 1 || states[0] != pending.State)) ||
				len(query["code"]) != 1 || query.Get("code") == "" || len(query.Get("code")) > 512 {
				http.Error(w, "Invalid DCI sign-in callback. Reopen the sign-in link and try again.", http.StatusBadRequest)
				return
			}
			if !exchange.TryLock() {
				http.Error(w, "DCI sign-in is already being processed.", http.StatusConflict)
				return
			}
			defer exchange.Unlock()
			if ctx.Err() != nil {
				http.Error(w, "This DCI sign-in has ended. Retry the request to start a new sign-in.", http.StatusGone)
				return
			}
			_, err := exchangeGatewayCredential(ctx, dir, url.Values{
				"grant_type":    {"authorization_code"},
				"client_id":     {"cli"},
				"redirect_uri":  {gatewayRedirect + pending.callbackPath()},
				"code":          {query.Get("code")},
				"code_verifier": {verifier},
			})
			if err != nil {
				http.Error(w, "Could not complete DCI sign-in. Reopen the sign-in link and try again.", http.StatusBadGateway)
				return
			}
			fmt.Fprintln(w, "Signed in to DCI. Return to Codex or Claude Code and retry your request. Restart the client if it still asks you to sign in.")
			stop()
		}),
	}
	closed := make(chan struct{})
	go func() {
		defer close(closed)
		<-ctx.Done()
		shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if server.Shutdown(shutdown) != nil {
			_ = server.Close()
		}
	}()
	err = server.Serve(listener)
	stop()
	<-closed
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}
