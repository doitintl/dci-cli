// Gateway credentials for Codex and Claude Code use the shared DCI OAuth session.
package main

import (
	"context"
	"crypto/hmac"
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
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/rest-sh/restish/cli"
	"github.com/spf13/cobra"
	"github.com/spf13/viper"
)

const (
	gatewayPort            = ":8484"
	gatewayRedirect        = "http://localhost" + gatewayPort
	gatewayCallback        = "127.0.0.1" + gatewayPort
	gatewayCallbackPath    = "/oauth/callback/"
	gatewayChallengePrefix = "dci-login-v2."
	gatewayLoginLifetime   = time.Hour
	gatewayListenerCommand = "__gateway-login"
)

type gatewayPendingLogin struct {
	State     string
	Challenge string
	// OpenBrowser tells the helper that asked for this sign-in to open it in the browser.
	OpenBrowser bool
}

// Overridable in tests.
var (
	gatewayBrowserWait  = time.Minute
	gatewayListenerWait = 3 * time.Second
	gatewayOpenBrowser  = launchGatewayBrowser
)

const (
	gatewayNonceHeader     = "X-Dci-Nonce"
	gatewaySignatureHeader = "X-Dci-Signature"
)

// gatewayListener is what gateway-login.json publishes: the key a helper and the running listener sign their messages
// with. Only the user can read the file. The key itself is never sent, because another user on this machine may hold
// the port after a listener dies, and could otherwise answer with a sign-in of their own.
type gatewayListener struct {
	Key     string
	Expires time.Time
}

func (listener gatewayListener) sign(parts ...string) string {
	mac := hmac.New(sha256.New, []byte(listener.Key))
	for _, part := range parts {
		fmt.Fprintf(mac, "%d:%s", len(part), part)
	}
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

func (listener gatewayListener) signed(signature string, parts ...string) bool {
	return hmac.Equal([]byte(signature), []byte(listener.sign(parts...)))
}

// call sends a signed request to the running listener and returns its reply, or false if nothing answers or the reply
// does not come from the process that holds the key.
func (listener gatewayListener) call(target string) ([]byte, bool) {
	// A closed port fails at once. The wait is for a listener that is slow to answer on a busy or waking machine.
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+gatewayCallback+target, nil)
	if err != nil {
		return nil, false
	}
	nonce := gatewayNonce()
	request.Header.Set(gatewayNonceHeader, nonce)
	request.Header.Set(gatewaySignatureHeader, listener.sign("request", nonce, target))
	client := http.Client{
		Transport:     &http.Transport{DisableKeepAlives: true},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	response, err := client.Do(request)
	if err != nil {
		return nil, false
	}
	defer response.Body.Close()
	body, err := io.ReadAll(io.LimitReader(response.Body, 1<<10))
	if err != nil || response.StatusCode != http.StatusOK ||
		!listener.signed(response.Header.Get(gatewaySignatureHeader), "reply", nonce, string(body)) {
		return nil, false
	}
	return body, true
}

func (listener gatewayListener) accepts(r *http.Request) bool {
	return r.Method == http.MethodPost && r.Host == gatewayCallback &&
		listener.signed(r.Header.Get(gatewaySignatureHeader), "request", r.Header.Get(gatewayNonceHeader), r.URL.RequestURI())
}

func (listener gatewayListener) reply(w http.ResponseWriter, r *http.Request, body []byte) {
	w.Header().Set(gatewaySignatureHeader, listener.sign("reply", r.Header.Get(gatewayNonceHeader), string(body)))
	_, _ = w.Write(body)
}

func (pending gatewayPendingLogin) credential() string {
	return gatewayChallengePrefix + pending.State + "." + pending.Challenge
}

func gatewayRedirectURI(state string) string {
	return gatewayRedirect + gatewayCallbackPath + state
}

func (pending gatewayPendingLogin) loginURL() (string, error) {
	params := aiDCIOAuthParams()
	target, err := url.Parse(params["authorize_url"])
	if err != nil {
		return "", fmt.Errorf("invalid authorize_url in apis.json: %w", err)
	}
	query := target.Query()
	if scopes := params["scopes"]; scopes != "" {
		query.Set("scope", strings.ReplaceAll(scopes, ",", " "))
	}
	setCustomDCIOAuthParams(query, params)
	query.Set("client_id", params["client_id"])
	query.Set("response_type", "code")
	query.Set("redirect_uri", gatewayRedirectURI(pending.State))
	query.Set("code_challenge_method", "S256")
	query.Set("code_challenge", pending.Challenge)
	query.Set("state", pending.State)
	target.RawQuery = query.Encode()
	return target.String(), nil
}

func registerGatewayCommand() {
	cli.Root.AddCommand(newGatewayCommand(), &cobra.Command{
		Use:    gatewayListenerCommand,
		Short:  "Complete dci flextokens sign-ins in the background",
		Hidden: true,
		Args:   cobra.NoArgs,
		RunE: func(*cobra.Command, []string) error {
			dir, err := gatewayCacheDir()
			if err != nil {
				return err
			}
			return serveGatewayLogin(dir, gatewayLoginLifetime)
		},
	})
}

// isGatewayInvocation reports whether args run dci flextokens. Coding clients run it on the user's behalf, so run()
// leaves out the welcome and the tips that other commands print.
func isGatewayInvocation(args []string) bool {
	for index, arg := range args {
		if index > 0 && !strings.HasPrefix(arg, "-") {
			return arg == "flextokens" || arg == "flex" || arg == gatewayListenerCommand
		}
	}
	return false
}

func newGatewayCommand() *cobra.Command {
	command := &cobra.Command{
		Use:     "flextokens",
		Aliases: []string{"flex"},
		Short:   "Sign in Codex and Claude Code to AI Hub hosted inference",
		Long: "Credential helper for coding clients that use AI Hub hosted inference. " +
			"It shares the browser session of `dci login` and does not use DCI_API_KEY.",
		Args: cobra.NoArgs,
		RunE: func(command *cobra.Command, _ []string) error { return command.Help() },
	}
	var noBrowser, noWait bool
	credential := &cobra.Command{
		Use:   "credential",
		Short: "Print the access token, or a sign-in challenge when you need to sign in",
		Long: "Prints the access token of your DCI session. When you need to sign in, opens the sign-in page in your " +
			"browser and waits up to a minute for you to finish. If you don't, or no browser opens, prints a challenge " +
			"that the gateway turns into a sign-in link.",
		Args: cobra.NoArgs,
		RunE: func(command *cobra.Command, _ []string) error {
			return printGatewayCredential(command.OutOrStdout(), !noBrowser, !noWait)
		},
	}
	credential.Flags().BoolVar(&noBrowser, "no-browser", false, "Do not open the sign-in page in the browser")
	credential.Flags().BoolVar(&noWait, "no-wait", false, "Print the challenge without waiting for the browser sign-in")
	loginURL := &cobra.Command{
		Use:   "login-url",
		Short: "Print the browser sign-in link",
		Args:  cobra.NoArgs,
		RunE: func(command *cobra.Command, _ []string) error {
			return printGatewayLoginURL(command.OutOrStdout())
		},
	}
	command.AddCommand(credential, loginURL)
	return command
}

func gatewayCacheDir() (string, error) {
	// guardAISessionChild refuses flags that expose credentials. Here the whole command does.
	if os.Getenv(aiSessionChildEnvName) == "1" {
		return "", errors.New("dci flextokens is not available inside dci ai: it would expose your credentials to the model")
	}
	dir := realCacheDir()
	if dir == "" {
		return "", errors.New("could not locate the DCI credential cache")
	}
	return dir, nil
}

func printGatewayCredential(out io.Writer, openBrowser, wait bool) error {
	dir, err := gatewayCacheDir()
	if err != nil {
		return err
	}
	token, err := cachedGatewayCredential(dir)
	if err != nil {
		return err
	}
	if token != "" {
		_, err = fmt.Fprintln(out, token)
		return err
	}
	pending, err := startGatewayLogin(dir, openBrowser)
	if err != nil {
		return err
	}
	if pending.OpenBrowser {
		link, err := pending.loginURL()
		if err != nil {
			return err
		}
		// Best effort: the challenge below still gives the client a sign-in link.
		failed := gatewayOpenBrowser(link)
		if wait {
			if token := waitForGatewaySignIn(dir, failed); token != "" {
				_, err = fmt.Fprintln(out, token)
				return err
			}
		}
	}
	_, err = fmt.Fprintln(out, pending.credential())
	return err
}

// launchGatewayBrowser opens target and returns a channel that is closed if the launch fails. A launcher such as
// xdg-open reports a missing browser only through its exit status, so starting it is not enough to know.
func launchGatewayBrowser(target string) <-chan struct{} {
	failed := make(chan struct{})
	command := browserCommand(target)
	if command.Start() != nil {
		close(failed)
		return failed
	}
	go func() {
		if command.Wait() != nil {
			close(failed)
		}
	}()
	return failed
}

// waitForGatewaySignIn returns the access token once the listener has saved it. It is empty if the browser did not open
// or the user did not finish in time. They can still finish later, because the listener keeps running.
func waitForGatewaySignIn(dir string, failed <-chan struct{}) string {
	if stderrIsTTY() {
		fmt.Fprintln(os.Stderr, "Waiting for you to sign in to DCI in your browser...")
	}
	timeout := time.NewTimer(gatewayBrowserWait)
	defer timeout.Stop()
	tick := time.NewTicker(200 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-failed:
			return ""
		case <-timeout.C:
			return savedGatewayToken(dir)
		case <-tick.C:
			if token := savedGatewayToken(dir); token != "" {
				return token
			}
		}
	}
}

// savedGatewayToken returns the access token on disk if it is still valid, and unlike cachedGatewayCredential never
// tries to renew it.
func savedGatewayToken(dir string) string {
	cache, err := gatewayOAuthCache(dir)
	if err != nil || time.Until(cache.GetTime(aiDCICacheKey+".expires")) <= aiDCIRefreshMargin {
		return ""
	}
	return strings.TrimSpace(cache.GetString(aiDCICacheKey + ".token"))
}

func printGatewayLoginURL(out io.Writer) error {
	dir, err := gatewayCacheDir()
	if err != nil {
		return err
	}
	pending, err := startGatewayLogin(dir, false)
	if err != nil {
		return err
	}
	link, err := pending.loginURL()
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(out, link)
	return err
}

func gatewayOAuthCache(dir string) (*viper.Viper, error) {
	cache, err := readDCICache(filepath.Join(dir, "cache.json"))
	if err != nil {
		return nil, err
	}
	// Clients send what the helper prints as a header.
	if !validDCIAccessToken(strings.TrimSpace(cache.GetString(aiDCICacheKey + ".token"))) {
		cache.Set(aiDCICacheKey+".token", "")
	}
	return cache, nil
}

func cachedGatewayCredential(dir string) (string, error) {
	cache, err := gatewayOAuthCache(dir)
	if err != nil {
		return "", err
	}
	// Codex stops the helper after 5 seconds by default.
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	token, err := renewDCISession(ctx, cache)
	if errors.Is(err, errAIDCISessionExpired) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("could not renew your DCI session: %w", err)
	}
	return token, nil
}

// redeemGatewayCode trades the authorization code for a session and saves it where every dci command reads it. params
// are those that the sign-in link was made with.
func redeemGatewayCode(ctx context.Context, dir string, params map[string]string, state, code, verifier string) error {
	form := url.Values{
		"grant_type":    {"authorization_code"},
		"client_id":     {params["client_id"]},
		"redirect_uri":  {gatewayRedirectURI(state)},
		"code":          {code},
		"code_verifier": {verifier},
	}
	if secret := params["client_secret"]; secret != "" {
		form.Set("client_secret", secret)
	}
	token, err := requestDCIToken(ctx, params["token_url"], form)
	if err != nil {
		return err
	}
	cache, err := gatewayOAuthCache(dir)
	if err != nil {
		return err
	}
	// This may be another account, so its predecessor's refresh token must not survive.
	cache.Set(aiDCICacheKey+".refresh", "")
	return saveDCISession(cache, token)
}

func gatewayLoginFile(dir string) string { return filepath.Join(dir, "gateway-login.json") }

func readGatewayListener(dir string) (gatewayListener, bool) {
	var listener gatewayListener
	data, err := os.ReadFile(gatewayLoginFile(dir))
	ok := err == nil && json.Unmarshal(data, &listener) == nil && listener.Key != "" && listener.Expires.After(time.Now())
	return listener, ok
}

func (listener gatewayListener) isCurrent(dir string) bool {
	current, _ := readGatewayListener(dir)
	return current.Key == listener.Key
}

// requestGatewayLogin asks the running listener for a new pending sign-in. Every helper run prints a fresh challenge,
// so a gateway can tell a client's cached copy from a new request. wantBrowser asks to open the sign-in in the browser,
// which the listener grants once: clients rerun the helper often, and each run would otherwise open another tab.
func requestGatewayLogin(dir string, wantBrowser bool) (gatewayPendingLogin, bool) {
	listener, ok := readGatewayListener(dir)
	if !ok {
		return gatewayPendingLogin{}, false
	}
	// The listener may have been started with another DCI_CONFIG_DIR, which can name another sign-in server.
	config, err := filepath.Abs(aiDCIAPIsConfigPath())
	if err != nil {
		return gatewayPendingLogin{}, false
	}
	query := url.Values{"config": {config}}
	if wantBrowser {
		query.Set("browser", "1")
	}
	body, ok := listener.call("/pending?" + query.Encode())
	if !ok {
		return gatewayPendingLogin{}, false
	}
	var pending gatewayPendingLogin
	return pending, json.Unmarshal(body, &pending) == nil
}

// stopGatewayLogin ends the running listener so that dci login can use the port. Once it returns true, the listener no
// longer saves a session.
func stopGatewayLogin(dir string) bool {
	listener, ok := readGatewayListener(dir)
	if ok {
		_, ok = listener.call("/stop")
	}
	return ok
}

func startGatewayLogin(dir string, wantBrowser bool) (gatewayPendingLogin, error) {
	if pending, ok := requestGatewayLogin(dir, wantBrowser); ok {
		return pending, nil
	}
	if err := spawnGatewayListener(dir); err != nil {
		return gatewayPendingLogin{}, err
	}
	// The new process may lose the port to one that another helper started. Either can answer.
	for deadline := time.Now().Add(gatewayListenerWait); time.Now().Before(deadline); time.Sleep(25 * time.Millisecond) {
		if pending, ok := requestGatewayLogin(dir, wantBrowser); ok {
			return pending, nil
		}
	}
	return gatewayPendingLogin{}, errors.New("could not start DCI sign-in on localhost:8484. Close another DCI login or check the credential cache and retry")
}

func spawnGatewayListener(dir string) error {
	executable, err := os.Executable()
	if err != nil {
		return err
	}
	// Leave the client's project folder, which Windows could not delete while the listener runs. Relative cache and
	// config folders have to be resolved before that.
	cacheDir, err := filepath.Abs(dir)
	if err != nil {
		return err
	}
	configDir, err := filepath.Abs(dciConfigDir())
	if err != nil {
		return err
	}
	cmd := exec.Command(executable, gatewayListenerCommand)
	cmd.Dir = filepath.VolumeName(executable) + string(filepath.Separator)
	cmd.Env = append(os.Environ(), "DCI_CACHE_DIR="+cacheDir, "DCI_CONFIG_DIR="+configDir)
	detachGatewayLogin(cmd)
	if err := cmd.Start(); err != nil {
		return err
	}
	return cmd.Process.Release()
}

func gatewayNonce() string {
	var data [32]byte
	_, _ = rand.Read(data[:])
	return base64.RawURLEncoding.EncodeToString(data[:])
}

// gatewaySignIn is what the listener needs to redeem the code of one sign-in.
type gatewaySignIn struct {
	verifier string // PKCE
	params   map[string]string
}

// gatewayLoginServer is the background listener. It hands out sign-ins to helpers and completes the first one that the
// user finishes in the browser.
type gatewayLoginServer struct {
	dir       string
	published gatewayListener
	ctx       context.Context // done once the listener is stopping
	stop      context.CancelFunc
	exchange  sync.Mutex // held while a code is redeemed

	mutex         sync.Mutex
	signIns       map[string]gatewaySignIn // by state
	browserOpened bool
}

// serveGatewayLogin runs the listener until a sign-in succeeds, lifetime passes or it is told to stop.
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
	if err := writeFileAtomic(gatewayLoginFile(dir), data); err != nil {
		return err
	}

	signals, stopSignals := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stopSignals()
	ctx, stop := context.WithDeadline(signals, published.Expires)
	defer stop()
	server := &http.Server{
		ReadHeaderTimeout: 2 * time.Second,
		MaxHeaderBytes:    8 << 10,
		WriteTimeout:      20 * time.Second,
		IdleTimeout:       5 * time.Second,
		Handler:           &gatewayLoginServer{dir: dir, published: published, ctx: ctx, stop: stop, signIns: make(map[string]gatewaySignIn)},
	}
	served := make(chan error, 1)
	go func() { served <- server.Serve(listener) }()

	// Without its file no helper or login can reach this listener, so it must not keep holding the port.
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for ctx.Err() == nil && published.isCurrent(dir) {
		select {
		case <-ctx.Done():
		case <-tick.C:
		case err := <-served:
			_ = os.Remove(gatewayLoginFile(dir))
			return err
		}
	}
	// Before the port is free, so this never removes the file of the listener that takes over.
	if published.isCurrent(dir) {
		_ = os.Remove(gatewayLoginFile(dir))
	}
	shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if server.Shutdown(shutdown) != nil {
		_ = server.Close()
	}
	return nil
}

func (server *gatewayLoginServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	state, isCallback := strings.CutPrefix(r.URL.Path, gatewayCallbackPath)
	switch {
	case r.URL.Path == "/pending" && server.published.accepts(r) && server.ctx.Err() == nil:
		// Do not spend the one browser launch on a helper that has already given up.
		query := r.URL.Query()
		wantBrowser := query.Get("browser") == "1" && r.Context().Err() == nil
		body, _ := json.Marshal(server.newSignIn(readDCIOAuthParams(query.Get("config")), wantBrowser))
		server.published.reply(w, r, body)
	case r.URL.Path == "/stop" && server.published.accepts(r):
		server.stop()
		// A code that is being redeemed may still save its session. Whoever asked must not run before that.
		server.exchange.Lock()
		defer server.exchange.Unlock()
		server.published.reply(w, r, nil)
	case isCallback && r.Method == http.MethodGet && r.Host == "localhost"+gatewayPort:
		server.finishSignIn(w, r, state)
	default:
		http.NotFound(w, r)
	}
}

func (server *gatewayLoginServer) newSignIn(params map[string]string, wantBrowser bool) gatewayPendingLogin {
	verifier, state := gatewayNonce(), gatewayNonce()
	challenge := sha256.Sum256([]byte(verifier))
	server.mutex.Lock()
	defer server.mutex.Unlock()
	server.signIns[state] = gatewaySignIn{verifier: verifier, params: params}
	openBrowser := wantBrowser && !server.browserOpened
	server.browserOpened = server.browserOpened || openBrowser
	return gatewayPendingLogin{State: state, Challenge: base64.RawURLEncoding.EncodeToString(challenge[:]), OpenBrowser: openBrowser}
}

// finishSignIn answers the browser when the Console sends it back.
func (server *gatewayLoginServer) finishSignIn(w http.ResponseWriter, r *http.Request, state string) {
	server.mutex.Lock()
	signIn, known := server.signIns[state]
	server.mutex.Unlock()
	if !known {
		http.Error(w, "This DCI sign-in link is no longer valid. Retry the request in your client to get a new one.", http.StatusNotFound)
		return
	}
	query := r.URL.Query()
	// Older Console sign-in pages omit query state. The callback path still binds this flow to its nonce.
	validState := !query.Has("state") || slices.Equal(query["state"], []string{state})
	if errName := query.Get("error"); validState && errName != "" {
		w.Header().Set("Content-Type", "text/html")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, renderLoginErrorPage(errName, query.Get("error_description")))
		return
	}
	code := query.Get("code")
	if !validState || len(query["code"]) != 1 || code == "" || len(code) > 512 {
		http.Error(w, "Invalid DCI sign-in callback. Reopen the sign-in link and try again.", http.StatusBadRequest)
		return
	}
	if !server.exchange.TryLock() {
		http.Error(w, "DCI sign-in is already being processed.", http.StatusConflict)
		return
	}
	defer server.exchange.Unlock()
	if server.ctx.Err() != nil {
		http.Error(w, "This DCI sign-in has ended. Retry the request to start a new sign-in.", http.StatusGone)
		return
	}
	if err := redeemGatewayCode(server.ctx, server.dir, signIn.params, state, code, signIn.verifier); err != nil {
		http.Error(w, "Could not complete DCI sign-in. Reopen the sign-in link and try again.", http.StatusBadGateway)
		return
	}
	fmt.Fprintln(w, "Signed in to DCI. Return to Codex or Claude Code. If your request does not continue, retry it. Restart the client if it still asks you to sign in.")
	server.stop()
}
