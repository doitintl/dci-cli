package main

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

func TestLoginCallbackServeHTTP(t *testing.T) {
	cases := []struct {
		name     string
		query    string
		wantCode string
		wantIn   []string
		wantOut  []string
	}{
		{
			"code present serves success page and delivers code",
			"?code=abc123&expires_in=90",
			"abc123",
			[]string{"You&rsquo;re logged in", "Cloud Intelligence", "dci get-report --chart"},
			[]string{"$ERROR", "$DETAILS", "$TRYNEXT", "/run?t="},
		},
		{
			"no params delivers empty code with success page",
			"",
			"",
			[]string{"You&rsquo;re logged in"},
			nil,
		},
		{
			"error param serves error page with description",
			"?error=access_denied&error_description=user+said+no",
			"",
			[]string{"access_denied", "user said no", "Login didn&rsquo;t complete", "help.doit.com/docs/cli#authentication", "help.doit.com/docs/cli/cheatsheet"},
			[]string{"$ERROR", "$DETAILS", "You&rsquo;re logged in"},
		},
		{
			"error values are HTML-escaped",
			"?error=%3Cb%3Ex%3C%2Fb%3E&error_description=%3Cscript%3Ealert(1)%3C%2Fscript%3E",
			"",
			[]string{"&lt;b&gt;x&lt;/b&gt;", "&lt;script&gt;alert(1)&lt;/script&gt;"},
			[]string{"<b>x</b>", "<script>alert(1)</script>"},
		},
		{
			"error without description leaves details empty",
			"?error=server_error",
			"",
			[]string{"server_error"},
			[]string{"$DETAILS"},
		},
		{
			"placeholder-shaped error value cannot hijack the details slot",
			"?error=%24DETAILS&error_description=oops",
			"",
			[]string{`<div class="errdetail">oops</div>`},
			nil,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := make(chan string, 1)
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, "/"+tc.query, nil)

			loginCallbackHandler{c: c}.ServeHTTP(rec, req)

			if ct := rec.Header().Get("Content-Type"); ct != "text/html" {
				t.Errorf("Content-Type = %q, want text/html", ct)
			}
			select {
			case code := <-c:
				if code != tc.wantCode {
					t.Errorf("code on channel = %q, want %q", code, tc.wantCode)
				}
			default:
				t.Fatal("no code delivered on channel")
			}
			body := rec.Body.String()
			for _, want := range tc.wantIn {
				if !strings.Contains(body, want) {
					t.Errorf("body missing %q", want)
				}
			}
			for _, unwanted := range tc.wantOut {
				if strings.Contains(body, unwanted) {
					t.Errorf("body must not contain %q", unwanted)
				}
			}
		})
	}
}

// dci login may take the port over from a dci flextokens listener, whose browser tab and helpers can still call it.
func TestLoginCallbackIgnoresGatewayLeftovers(t *testing.T) {
	c := make(chan string, 5)
	for _, request := range []*http.Request{
		httptest.NewRequest(http.MethodGet, gatewayCallbackPath+"example-state?code=example-code", nil),
		httptest.NewRequest(http.MethodGet, gatewayCallbackPath+"example-state?error=access_denied", nil),
		httptest.NewRequest(http.MethodPost, "/pending?browser=1", nil),
		httptest.NewRequest(http.MethodGet, "/favicon.ico", nil),
		httptest.NewRequest(http.MethodPost, "/?code=example-code", nil),
	} {
		response := httptest.NewRecorder()
		loginCallbackHandler{c: c}.ServeHTTP(response, request)
		if response.Code != http.StatusNotFound || len(c) != 0 {
			t.Errorf("%s %s returned %d and ended the login: %v", request.Method, request.URL, response.Code, len(c) != 0)
		}
	}
}

func TestLoginCallbackAcceptsACustomPath(t *testing.T) {
	c := make(chan string, 1)
	request := httptest.NewRequest(http.MethodGet, "/oauth/callback/desktop?code=example-code", nil)
	loginCallbackHandler{c: c, path: "/oauth/callback/desktop"}.ServeHTTP(httptest.NewRecorder(), request)
	if len(c) != 1 || <-c != "example-code" {
		t.Error("the configured callback did not deliver its code")
	}
}

func TestLoginPagesAreSelfContained(t *testing.T) {
	cases := []struct {
		name string
		page string
	}{
		{"success static", renderLoginSuccessPage()},
		{"error", loginErrorHTML},
		{"running", loginRunningHTML},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// The callback server has a 5s WriteTimeout; keep pages small.
			if len(tc.page) > 64*1024 {
				t.Errorf("page is %d bytes, want <= 64KB", len(tc.page))
			}
			if strings.Contains(tc.page, "<script") {
				t.Error("page must not contain scripts")
			}
			// No fetched resources: every src must be an inline data URI, and
			// https:// may appear only in anchors (help links) and xmlns attrs.
			for _, chunk := range strings.Split(tc.page, `src="`)[1:] {
				if !strings.HasPrefix(chunk, "data:") {
					t.Errorf("non-inline resource: src=%q...", chunk[:min(40, len(chunk))])
				}
			}
			if strings.Contains(tc.page, "@import") || strings.Contains(tc.page, "url(") {
				t.Error("CSS must not load external resources")
			}
		})
	}
}

// armTestOffer arms a run offer for one test and restores the nil state
// after. It bypasses armLoginRunOffer's TTY/agent gate, which would disarm
// under CI.
func armTestOffer(t *testing.T) *runOffer {
	t.Helper()
	loginRunOffer = newRunOffer()
	t.Cleanup(func() { loginRunOffer = nil })
	if loginRunOffer == nil {
		t.Fatal("newRunOffer returned nil")
	}
	return loginRunOffer
}

func TestRenderLoginSuccessPage(t *testing.T) {
	t.Run("static chip without an offer", func(t *testing.T) {
		page := renderLoginSuccessPage()
		if !strings.Contains(page, "dci get-report --chart") {
			t.Error("static chip missing the suggestion")
		}
		for _, unwanted := range []string{"$TRYNEXT", "$RUNTOKEN", "/run?t="} {
			if strings.Contains(page, unwanted) {
				t.Errorf("page must not contain %q without an offer", unwanted)
			}
		}
	})
	t.Run("linked chip embeds the offer token", func(t *testing.T) {
		offer := armTestOffer(t)
		page := renderLoginSuccessPage()
		if !strings.Contains(page, `href="/run?t=`+offer.token+`"`) {
			t.Error("run link with token missing")
		}
		if !strings.Contains(page, "click to run") {
			t.Error("explicit click-to-run affordance missing")
		}
		for _, unwanted := range []string{"$TRYNEXT", "$RUNTOKEN"} {
			if strings.Contains(page, unwanted) {
				t.Errorf("placeholder %q leaked", unwanted)
			}
		}
	})
}

func TestServeRun(t *testing.T) {
	get := func(query string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/run"+query, nil)
		loginCallbackHandler{c: make(chan string, 1)}.ServeHTTP(rec, req)
		return rec
	}

	t.Run("404 without an offer", func(t *testing.T) {
		if rec := get("?t=whatever"); rec.Code != http.StatusNotFound {
			t.Errorf("status = %d, want 404", rec.Code)
		}
	})
	t.Run("404 on wrong token", func(t *testing.T) {
		offer := armTestOffer(t)
		close(offer.exchangeDone)
		if rec := get("?t=not-the-token"); rec.Code != http.StatusNotFound {
			t.Errorf("status = %d, want 404", rec.Code)
		}
		select {
		case <-offer.clicked:
			t.Error("wrong token must not signal a click")
		default:
		}
	})
	t.Run("404 when the exchange never completes", func(t *testing.T) {
		offer := armTestOffer(t)
		oldWait := runExchangeWait
		runExchangeWait = 20 * time.Millisecond
		t.Cleanup(func() { runExchangeWait = oldWait })
		if rec := get("?t=" + offer.token); rec.Code != http.StatusNotFound {
			t.Errorf("status = %d, want 404", rec.Code)
		}
	})
	t.Run("valid click serves running page and signals once", func(t *testing.T) {
		offer := armTestOffer(t)
		close(offer.exchangeDone)
		for i := 0; i < 2; i++ { // repeat click stays idempotent
			rec := get("?t=" + offer.token)
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200", rec.Code)
			}
			if !strings.Contains(rec.Body.String(), "Running in your terminal") {
				t.Error("running page not served")
			}
		}
		select {
		case <-offer.clicked:
		default:
			t.Error("click not signaled")
		}
	})
	t.Run("running page is written and flushed before the click signals", func(t *testing.T) {
		// The signal wakes maybeWaitForRunClick, whose exec tears down the
		// whole process (HTTP server included); signaling before the flush
		// raced the exec against the response and could abort the browser's
		// request instead of showing the running page.
		offer := armTestOffer(t)
		close(offer.exchangeDone)
		rec := &clickOrderRecorder{ResponseRecorder: httptest.NewRecorder(), clicked: offer.clicked}
		req := httptest.NewRequest(http.MethodGet, "/run?t="+offer.token, nil)
		loginCallbackHandler{c: make(chan string, 1)}.ServeHTTP(rec, req)
		if rec.clickedBeforeWrite {
			t.Error("click signaled before the running page was written")
		}
		if !rec.flushed {
			t.Error("running page was not flushed")
		}
		if rec.clickedBeforeFlush {
			t.Error("click signaled before the running page was flushed")
		}
		select {
		case <-offer.clicked:
		default:
			t.Error("click not signaled at all")
		}
	})
}

// clickOrderRecorder records whether the run offer's clicked channel was
// already closed when the handler wrote or flushed the response.
type clickOrderRecorder struct {
	*httptest.ResponseRecorder
	clicked            <-chan struct{}
	flushed            bool
	clickedBeforeWrite bool
	clickedBeforeFlush bool
}

func (rec *clickOrderRecorder) clickedAlready() bool {
	select {
	case <-rec.clicked:
		return true
	default:
		return false
	}
}

func (rec *clickOrderRecorder) Write(b []byte) (int, error) {
	if rec.clickedAlready() {
		rec.clickedBeforeWrite = true
	}
	return rec.ResponseRecorder.Write(b)
}

func (rec *clickOrderRecorder) Flush() {
	if rec.clickedAlready() {
		rec.clickedBeforeFlush = true
	}
	rec.flushed = true
	rec.ResponseRecorder.Flush()
}

func TestMaybeWaitForRunClick(t *testing.T) {
	runCommand := func(t *testing.T) *bool {
		t.Helper()
		ran := false
		oldRun := runSuggestedCommand
		runSuggestedCommand = func() { ran = true }
		t.Cleanup(func() { runSuggestedCommand = oldRun })
		oldGrace := runClickGraceWindow
		runClickGraceWindow = 20 * time.Millisecond
		t.Cleanup(func() { runClickGraceWindow = oldGrace })
		return &ran
	}

	t.Run("no offer returns immediately", func(t *testing.T) {
		ran := runCommand(t)
		maybeWaitForRunClick()
		if *ran {
			t.Error("must not run without an offer")
		}
	})
	t.Run("no exchange returns immediately", func(t *testing.T) {
		ran := runCommand(t)
		armTestOffer(t)
		maybeWaitForRunClick()
		if *ran {
			t.Error("must not run when the browser flow never completed")
		}
	})
	t.Run("click runs the suggestion", func(t *testing.T) {
		ran := runCommand(t)
		offer := armTestOffer(t)
		close(offer.exchangeDone)
		close(offer.clicked)
		maybeWaitForRunClick()
		if !*ran {
			t.Error("click must run the suggestion")
		}
	})
	t.Run("grace window expiry skips the run", func(t *testing.T) {
		ran := runCommand(t)
		offer := armTestOffer(t)
		close(offer.exchangeDone)
		maybeWaitForRunClick()
		if *ran {
			t.Error("timeout must not run the suggestion")
		}
	})
	t.Run("ctrl-c skips gracefully instead of dying with exit 130", func(t *testing.T) {
		ran := runCommand(t)
		oldGrace := runClickGraceWindow
		runClickGraceWindow = 5 * time.Second // long: only the signal may end the wait
		t.Cleanup(func() { runClickGraceWindow = oldGrace })
		stopped := false
		oldNotify := notifyRunSkip
		notifyRunSkip = func() (<-chan os.Signal, func()) {
			skip := make(chan os.Signal, 1)
			skip <- os.Interrupt
			return skip, func() { stopped = true }
		}
		t.Cleanup(func() { notifyRunSkip = oldNotify })
		offer := armTestOffer(t)
		close(offer.exchangeDone)
		start := time.Now()
		maybeWaitForRunClick()
		if elapsed := time.Since(start); elapsed >= runClickGraceWindow {
			t.Fatalf("skip took %s — the signal did not end the wait", elapsed)
		}
		if *ran {
			t.Error("skip must not run the suggestion")
		}
		if !stopped {
			t.Error("signal handler not released after the wait")
		}
	})
}

func TestAISessionLoginActive(t *testing.T) {
	// armLoginRunOffer's TTY gate cannot be exercised without a PTY; the
	// session-marker clause it also checks is a plain predicate.
	t.Setenv(aiSessionEnvMarker, "")
	if aiSessionLoginActive() {
		t.Fatal("unset marker must not read as a session login")
	}
	t.Setenv(aiSessionEnvMarker, "1")
	if !aiSessionLoginActive() {
		t.Fatal("marker set must read as a session login")
	}
}

func TestLoginErrorPagePlaceholders(t *testing.T) {
	// ServeHTTP replaces each placeholder once; more than one occurrence
	// would leak a literal $ERROR/$DETAILS into the rendered page.
	for _, placeholder := range []string{"$ERROR", "$DETAILS"} {
		if got := strings.Count(loginErrorHTML, placeholder); got != 1 {
			t.Errorf("loginErrorHTML contains %d %s placeholders, want exactly 1", got, placeholder)
		}
	}
}

func TestAuthorizationCodeHandlerParameters(t *testing.T) {
	// The param names must keep matching what writeConfig stores in
	// apis.json, or existing configs would stop resolving.
	params := (&authorizationCodeHandler{}).Parameters()

	required := map[string]bool{}
	for _, p := range params {
		required[p.Name] = p.Required
	}
	cases := []struct {
		name         string
		wantRequired bool
	}{
		{"client_id", true},
		{"authorize_url", true},
		{"token_url", true},
		{"client_secret", false},
		{"scopes", false},
		{"redirect_url", false},
	}
	if len(params) != len(cases) {
		t.Errorf("Parameters() returned %d params, want %d", len(params), len(cases))
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := required[tc.name]
			if !ok {
				t.Fatalf("param %q missing", tc.name)
			}
			if got != tc.wantRequired {
				t.Errorf("param %q required = %v, want %v", tc.name, got, tc.wantRequired)
			}
		})
	}
}

func TestAuthorizationCodeHandlerOnRequestSkipsAuthorized(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "https://api.example.com/", nil)
	req.Header.Set("Authorization", "Bearer already-set")

	err := (&authorizationCodeHandler{}).OnRequest(req, "dci:default", map[string]string{})
	if err != nil {
		t.Fatalf("OnRequest with Authorization set returned error: %v", err)
	}
	if got := req.Header.Get("Authorization"); got != "Bearer already-set" {
		t.Errorf("Authorization header changed to %q", got)
	}
}

func TestAuthorizationCodeTokenSourceRedirectURL(t *testing.T) {
	cases := []struct {
		name       string
		configured string
		want       string
	}{
		{"defaults to localhost:8484", "", "http://localhost:8484"},
		{"configured value wins", "http://localhost:9999", "http://localhost:9999"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ac := &authorizationCodeTokenSource{RedirectURL: tc.configured}
			if got := ac.getRedirectURL(); got != tc.want {
				t.Errorf("getRedirectURL() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestAuthorizationCodeTokenSourceFailsFastHeadless(t *testing.T) {
	// The interactive flow blocks on the browser callback with no timeout;
	// reached headless (agent-mode child, CI, or a --help description fetch)
	// it must return an error immediately instead of hanging the process.
	previousHeadless := loginFlowHeadless
	loginFlowHeadless = func() bool { return true }
	t.Cleanup(func() { loginFlowHeadless = previousHeadless })

	done := make(chan error, 1)
	go func() {
		_, err := (&authorizationCodeTokenSource{}).Token()
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "DCI_API_KEY") {
			t.Fatalf("error = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Token() did not return headless")
	}

	// A `dci ai` dispatch child (DCI_SESSION_RENDER=1) gets the session-shaped
	// remedy: /login works there, "run dci login from a terminal" misleads.
	t.Setenv("DCI_SESSION_RENDER", "1")
	go func() {
		_, err := (&authorizationCodeTokenSource{}).Token()
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "/login") || strings.Contains(err.Error(), "browser") {
			t.Fatalf("session-shaped error = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Token() did not return headless under session render")
	}
}

func TestLoginFlowHeadlessPredicate(t *testing.T) {
	// Agent mode is always headless. The other branch (stderr TTY) cannot be
	// exercised without a PTY, but the predicate must never consult stdin:
	// a piped stdin is normally the request body (dci query < query.json)
	// with a human still present to complete the browser flow.
	previousMode := agentUAMode
	agentUAMode = uaModeAgent
	t.Cleanup(func() { agentUAMode = previousMode })
	if !loginFlowHeadless() {
		t.Fatal("agent mode not treated as headless")
	}
}

func TestRequestOAuthToken(t *testing.T) {
	cases := []struct {
		name      string
		status    int
		response  string
		wantErr   string
		wantToken string
	}{
		{
			"parses token with expires_in",
			http.StatusOK,
			`{"token_type":"Bearer","access_token":"tok","refresh_token":"ref","expires_in":90}`,
			"",
			"tok",
		},
		{
			"error status surfaces response body",
			http.StatusUnauthorized,
			`{"error":"invalid_grant"}`,
			"invalid_grant",
			"",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var gotContentType, gotBody string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gotContentType = r.Header.Get("content-type")
				b := make([]byte, r.ContentLength)
				_, _ = r.Body.Read(b)
				gotBody = string(b)
				w.WriteHeader(tc.status)
				fmt.Fprint(w, tc.response)
			}))
			defer server.Close()

			token, err := requestOAuthToken(server.URL, "grant_type=authorization_code&code=abc")

			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err = %v, want containing %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if gotContentType != "application/x-www-form-urlencoded" {
				t.Errorf("content-type = %q, want form-encoded", gotContentType)
			}
			if !strings.Contains(gotBody, "code=abc") {
				t.Errorf("payload not forwarded, got %q", gotBody)
			}
			if token.AccessToken != tc.wantToken {
				t.Errorf("AccessToken = %q, want %q", token.AccessToken, tc.wantToken)
			}
			if token.RefreshToken != "ref" {
				t.Errorf("RefreshToken = %q, want %q", token.RefreshToken, "ref")
			}
			if remaining := time.Until(token.Expiry); remaining < 80*time.Second || remaining > 100*time.Second {
				t.Errorf("Expiry %v not ~90s out", token.Expiry)
			}
		})
	}
}

func TestExecLoginRunSuggestionReplacesTheProcessImage(t *testing.T) {
	// The suggestion must exec (replace the process image), not spawn a
	// child: Token()'s manual-code goroutine is still parked in a read on
	// the shared terminal after the browser flow wins, and a child sharing
	// stdin raced it for every keystroke — the TUI saw only every second or
	// third key. See execLoginRunSuggestion.
	var gotPath string
	var gotArgv []string
	oldReplace := replaceLoginProcess
	replaceLoginProcess = func(path string, argv, env []string) error {
		gotPath = path
		gotArgv = argv
		return nil
	}
	t.Cleanup(func() { replaceLoginProcess = oldReplace })

	execLoginRunSuggestion() // returns only via the stub; anything else exits the test process

	if gotPath == "" {
		t.Fatal("suggestion did not exec")
	}
	if len(gotArgv) != len(loginRunSuggestion)+1 || gotArgv[0] != gotPath {
		t.Fatalf("exec argv = %v", gotArgv)
	}
	for i, want := range loginRunSuggestion {
		if gotArgv[i+1] != want {
			t.Fatalf("exec argv = %v, want suffix %v", gotArgv, loginRunSuggestion)
		}
	}
}

func TestParseManualLoginInput(t *testing.T) {
	cases := []struct {
		name, input, wantCode, wantErr string
	}{
		{"bare code", "abc123\n", "abc123", ""},
		{"bare code with CRLF and spaces", "  abc123\r\n", "abc123", ""},
		{"full redirect URL from the address bar", "http://localhost:8484/?code=whRWBx3y_n82s0&expires_in=90\n", "whRWBx3y_n82s0", ""},
		{"redirect URL without scheme", "localhost:8484/?expires_in=90&code=xyz", "xyz", ""},
		{"bare query string", "code=xyz&expires_in=90", "xyz", ""},
		{"OAuth error redirect", "http://localhost:8484/?error=access_denied&error_description=User+cancelled", "", "access_denied: User cancelled"},
		{"OAuth error without description", "http://localhost:8484/?error=access_denied", "", "access_denied"},
		{"the sign-in URL itself has no code", "https://console.doit.com/sign-in/oauth?client_id=cli&response_type=code", "", ""},
		{"a malformed parameter does not hide the code", "http://localhost:8484/?bad=%zz&code=xyz", "xyz", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			code, oauthErr := parseManualLoginInput(tc.input)
			if code != tc.wantCode || oauthErr != tc.wantErr {
				t.Fatalf("parseManualLoginInput(%q) = (%q, %q), want (%q, %q)", tc.input, code, oauthErr, tc.wantCode, tc.wantErr)
			}
		})
	}
}

func TestRemoteLoginSession(t *testing.T) {
	remoteEnv := []string{"CLOUD_SHELL", "AWS_EXECUTION_ENV", "ACC_CLOUD", "AZUREPS_HOST_ENVIRONMENT", "CODESPACES", "SSH_CONNECTION", "SSH_CLIENT", "SSH_TTY"}
	cases := []struct {
		name, key, value, want string
	}{
		{"local machine", "", "", ""},
		{"Google Cloud Shell (incl. the Firebase console's)", "CLOUD_SHELL", "true", "Google Cloud Shell"},
		{"AWS CloudShell", "AWS_EXECUTION_ENV", "CloudShell", "AWS CloudShell"},
		{"AWS Lambda is not CloudShell", "AWS_EXECUTION_ENV", "AWS_Lambda_go1.x", ""},
		{"Azure Cloud Shell", "ACC_CLOUD", "PROD", "Azure Cloud Shell"},
		{"Codespaces", "CODESPACES", "true", "a GitHub Codespace"},
		{"SSH", "SSH_CONNECTION", "10.0.0.1 51000 10.0.0.2 22", "an SSH session"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for _, key := range remoteEnv {
				t.Setenv(key, "")
			}
			if tc.key != "" {
				t.Setenv(tc.key, tc.value)
			}
			if got := remoteLoginSession(); got != tc.want {
				t.Fatalf("remoteLoginSession() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestStopActiveTUISpinnerReleasesTheLine(t *testing.T) {
	forceTUI(t, true)
	stop := startTUISpinner("Waiting for browser sign-in…")
	stopActiveTUISpinner()
	if tuiSpinnerActive.Load() {
		t.Fatal("stopActiveTUISpinner must release the line")
	}
	stop() // the owner's own stop must now be a harmless no-op
	stopActiveTUISpinner()
}

// TestTokenAcceptsPastedRedirectInRemoteShell replays the Cloud Shell report:
// the browser cannot reach the callback, so the user pastes the address it
// landed on. The login spinner must yield the line to the paste prompt, a
// pasted sign-in URL (no code) must re-prompt instead of aborting, and the
// click-to-run grace window must stay disarmed — the browser never showed
// the success page, so there is nothing to click.
func TestTokenAcceptsPastedRedirectInRemoteShell(t *testing.T) {
	tokenServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		if r.Form.Get("code") != "pasted-code" {
			http.Error(w, "bad code "+r.Form.Get("code"), http.StatusBadRequest)
			return
		}
		fmt.Fprint(w, `{"token_type":"Bearer","access_token":"tok","expires_in":3600}`)
	}))
	t.Cleanup(tokenServer.Close)
	port := freeLoopbackPort(t)

	forceTUI(t, true)
	stubLoginFlow(t, "Google Cloud Shell")
	previousOffer := loginRunOffer
	loginRunOffer = newRunOffer()
	t.Cleanup(func() { loginRunOffer = previousOffer })

	stdinW, readStderr := redirectLoginStdio(t)
	stopSpinner := startTUISpinner("Waiting for browser sign-in… (Ctrl-C to cancel)")
	fmt.Fprintf(stdinW, "\nhttps://console.example.com/sign-in/oauth?client_id=cli\nhttp://127.0.0.1:%d/?code=pasted-code&expires_in=90\n", port)
	ac := &authorizationCodeTokenSource{
		ClientID:     "cli",
		AuthorizeURL: "https://console.example.com/sign-in/oauth",
		TokenURL:     tokenServer.URL,
		RedirectURL:  fmt.Sprintf("http://127.0.0.1:%d", port),
	}
	token, err := ac.Token()
	stopSpinner()
	out := readStderr()

	if err != nil || token.AccessToken != "tok" {
		t.Fatalf("Token() = %v, %v\n%s", token, err, out)
	}
	if !strings.Contains(out, "You're in Google Cloud Shell") || !strings.Contains(out, "Paste the address: ") {
		t.Fatalf("missing remote paste instructions:\n%s", out)
	}
	if !strings.Contains(out, "has no sign-in code in it") {
		t.Fatalf("pasting the sign-in URL did not re-prompt:\n%s", out)
	}
	if strings.Contains(out[strings.Index(out, "Paste the address: "):], "Waiting for browser sign-in") {
		t.Fatalf("spinner kept redrawing over the paste prompt:\n%s", out)
	}
	select {
	case <-loginRunOffer.exchangeDone:
		t.Fatal("a pasted code armed the click-to-run grace window")
	default:
	}
}

// TestTokenFailsFastOnBusyCallbackPort: the holder of 8484 is typically an
// earlier login still waiting, which would catch the browser redirect and
// redeem the code itself — so this login must stop with a remedy, not panic
// or wait for a paste that can never work.
func TestTokenFailsFastOnBusyCallbackPort(t *testing.T) {
	blocker, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { blocker.Close() })
	stubLoginFlow(t, "")
	// Token asks a dci flextokens listener to step aside: never the developer's own.
	t.Setenv("DCI_CACHE_DIR", t.TempDir())

	ac := &authorizationCodeTokenSource{
		AuthorizeURL: "https://console.example.com/sign-in/oauth",
		RedirectURL:  "http://" + blocker.Addr().String(),
	}
	_, err = ac.Token()
	if err == nil || !strings.Contains(err.Error(), "another dci login may still be waiting") {
		t.Fatalf("Token() error = %v", err)
	}
}

// TestReadManualCodeEndsOnClosedStdin: Ctrl-D at the paste prompt must end
// the login — in a remote shell no callback will ever arrive to unblock it.
func TestReadManualCodeEndsOnClosedStdin(t *testing.T) {
	stdinW, readStderr := redirectLoginStdio(t)
	stdinW.Close()
	codes := make(chan string, 1)
	go readManualCode(codes)
	select {
	case code := <-codes:
		if code != "" {
			t.Fatalf("code = %q, want empty", code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("readManualCode did not return on a closed stdin")
	}
	if out := readStderr(); !strings.Contains(out, "No code entered.") {
		t.Fatalf("stderr = %q", out)
	}
}

func freeLoopbackPort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

// redirectLoginStdio swaps os.Stdin/os.Stderr for pipes. It returns the
// stdin writer and a function that restores stderr and returns everything
// written to it.
func redirectLoginStdio(t *testing.T) (*os.File, func() string) {
	t.Helper()
	stdinR, stdinW, _ := os.Pipe()
	stderrR, stderrW, _ := os.Pipe()
	origStdin, origStderr := os.Stdin, os.Stderr
	os.Stdin, os.Stderr = stdinR, stderrW
	t.Cleanup(func() { os.Stdin, os.Stderr = origStdin, origStderr })
	text := make(chan string, 1)
	go func() {
		b, _ := io.ReadAll(stderrR)
		text <- string(b)
	}()
	return stdinW, func() string {
		os.Stderr = origStderr
		stderrW.Close()
		return <-text
	}
}

func stubLoginFlow(t *testing.T, remote string) {
	t.Helper()
	prevHeadless, prevRemote, prevStdin, prevOpen := loginFlowHeadless, remoteLoginSession, stdinIsTerminal, loginOpenBrowser
	loginFlowHeadless = func() bool { return false }
	remoteLoginSession = func() string { return remote }
	stdinIsTerminal = func() bool { return true }
	loginOpenBrowser = func(string) error { return nil }
	t.Cleanup(func() {
		loginFlowHeadless, remoteLoginSession, stdinIsTerminal, loginOpenBrowser = prevHeadless, prevRemote, prevStdin, prevOpen
	})
}
