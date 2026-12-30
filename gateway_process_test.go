//go:build !windows

package main

// Runs the real CLI in its own process (see TestMain), so that the detached
// listener, which the in-process tests in gateway_credential_test.go bypass,
// is started the way a coding client starts it.

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/creack/pty"
)

type gatewayProcess struct {
	t        *testing.T
	project  string
	cacheDir string
	stubs    string
	opened   string
	env      []string // added to the CLI's environment
}

// newGatewayProcess prepares a signed-out CLI whose token endpoint is
// tokenURL and whose browser launcher only records the link, then exits with
// launcherExit.
func newGatewayProcess(t *testing.T, tokenURL string, launcherExit int) gatewayProcess {
	t.Helper()
	project := t.TempDir()
	process := gatewayProcess{
		t: t, project: project, cacheDir: filepath.Join(project, "cache"),
		stubs: t.TempDir(), opened: filepath.Join(t.TempDir(), "opened"),
	}
	// Stand-ins for the browser launchers of Linux and macOS.
	script := fmt.Sprintf("#!/bin/sh\necho \"$1\" >> '%s'\nexit %d\n", process.opened, launcherExit)
	for _, name := range []string{"xdg-open", "open"} {
		if err := os.WriteFile(filepath.Join(process.stubs, name), []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	apis := fmt.Sprintf(`{"dci":{"base":"https://api.example.com","profiles":{"default":{"auth":{"name":"oauth-authorization-code","params":{"client_id":"cli","authorize_url":"https://console.example.com/sign-in/oauth","token_url":%q}}}}}}`, tokenURL)
	if err := os.Mkdir(filepath.Join(project, "config"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(project, "config", "apis.json"), []byte(apis), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { stopGatewayLogin(process.cacheDir) })
	return process
}

func (process gatewayProcess) run(flags ...string) string {
	process.t.Helper()
	return process.dci(append([]string{"flextokens", "credential"}, flags...)...)
}

func (process gatewayProcess) dci(args ...string) string {
	process.t.Helper()
	executable, err := os.Executable()
	if err != nil {
		process.t.Fatal(err)
	}
	command := exec.Command(executable, args...)
	command.Dir = process.project
	command.Env = append([]string{
		"PATH=" + process.stubs + ":/usr/bin:/bin",
		"HOME=" + process.project,
		tuiE2EChildMarker + "=1",
		"DCI_CACHE_DIR=cache", // relative on purpose: the listener runs in another folder
		"DCI_CONFIG_DIR=config",
	}, process.env...)
	output, err := command.CombinedOutput()
	if err != nil {
		process.t.Errorf("dci %v: %v: %s", args, err, output)
	}
	return strings.TrimSpace(string(output))
}

func (process gatewayProcess) openedLink() string {
	process.t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if links, _ := os.ReadFile(process.opened); strings.HasSuffix(string(links), "\n") {
			return strings.TrimSpace(string(links))
		}
	}
	process.t.Fatal("the browser was not opened")
	return ""
}

func isGatewayChallenge(output string) bool {
	return strings.HasPrefix(output, gatewayChallengePrefix) && !strings.ContainsAny(output, " \n")
}

func TestGatewayCredentialPrintsTokenAfterBrowserSignIn(t *testing.T) {
	// Commands work on a copy of the cache then, and copy it back when they end.
	override := []string{"DCI_API_BASE_URL=https://dev.example.com"}
	for _, tt := range []struct {
		name string
		env  []string
		args []string
	}{
		{"plain", nil, []string{"flextokens", "credential"}},
		{"with DCI_API_BASE_URL", override, []string{"flextokens", "credential"}},
		{"with DCI_API_BASE_URL and a leading flag", override, []string{"--no-wait=false", "flex", "credential"}},
	} {
		t.Run(tt.name, func(t *testing.T) { testGatewayBrowserSignIn(t, tt.env, tt.args) })
	}
}

func testGatewayBrowserSignIn(t *testing.T, env, args []string) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.FormValue("code") != "example-code" {
			t.Errorf("token request = %v", r.Form)
		}
		fmt.Fprint(w, `{"access_token":"login-example","refresh_token":"refresh-example","expires_in":3600}`)
	}))
	defer server.Close()
	process := newGatewayProcess(t, server.URL, 0)
	process.env = env

	printed := make(chan string, 1)
	go func() { printed <- process.dci(args...) }()
	link, err := url.Parse(process.openedLink())
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(gatewayLoginFile(process.cacheDir))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Errorf("the listener key has mode %v, want 0600", info.Mode().Perm())
	}
	select {
	case output := <-printed:
		t.Fatalf("printed %q before the sign-in finished", output)
	case <-time.After(300 * time.Millisecond):
	}

	// What the Console does at the end of the sign-in.
	response, err := http.Get(link.Query().Get("redirect_uri") + "?code=example-code")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(response.Body)
	_ = response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("callback returned %d: %s", response.StatusCode, body)
	}
	select {
	case output := <-printed:
		if output != "login-example" {
			t.Errorf("printed %q, want only the token", output)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("did not print the token after the sign-in")
	}
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if _, err := os.Stat(gatewayLoginFile(process.cacheDir)); os.IsNotExist(err) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the finished listener left its key behind")
		}
	}
	if token := savedGatewayToken(process.cacheDir); token != "login-example" {
		t.Errorf("the cache holds %q after the helper ended, want the new session", token)
	}
}

func TestLogoutEndsAPendingGatewaySignIn(t *testing.T) {
	process := newGatewayProcess(t, "http://127.0.0.1:0", 0)
	process.run("--no-browser") // starts the listener
	process.dci("logout")
	if stopGatewayLogin(process.cacheDir) {
		t.Error("the sign-in could still finish after the logout")
	}
}

// Helpers with different config folders can share a cache folder, and so a listener.
func TestGatewayListenerRedeemsWithTheHelpersConfig(t *testing.T) {
	tokenServer := func(token string) string {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			fmt.Fprintf(w, `{"access_token":%q,"expires_in":3600}`, token)
		}))
		t.Cleanup(server.Close)
		return server.URL
	}
	first := newGatewayProcess(t, tokenServer("first-example"), 0)
	first.run("--no-browser") // starts the listener
	second := newGatewayProcess(t, tokenServer("second-example"), 0)
	second.env = []string{"DCI_CACHE_DIR=" + first.cacheDir}
	state, _, _ := strings.Cut(strings.TrimPrefix(second.run("--no-browser"), gatewayChallengePrefix), ".")

	response, err := http.Get(gatewayRedirectURI(state) + "?code=example-code")
	if err != nil {
		t.Fatal(err)
	}
	_ = response.Body.Close()
	if token := savedGatewayToken(first.cacheDir); token != "second-example" {
		t.Errorf("saved %q, want the token of the config that asked for the sign-in", token)
	}
}

func TestGatewayCredentialPrintsChallengeWithoutBrowser(t *testing.T) {
	// xdg-open starts but exits with an error when there is no browser.
	process := newGatewayProcess(t, "http://127.0.0.1:0", 3)
	start := time.Now()
	first, second := process.run(), process.run("--no-wait")
	if !isGatewayChallenge(first) || !isGatewayChallenge(second) || first == second {
		t.Errorf("printed %q and %q, want two different challenges", first, second)
	}
	if took := time.Since(start); took > 20*time.Second {
		t.Errorf("waited %v for a browser that never opened", took)
	}
	state, _, _ := strings.Cut(strings.TrimPrefix(first, gatewayChallengePrefix), ".")
	if link := process.openedLink(); strings.Contains(link, "\n") || !strings.Contains(link, "state="+state) {
		t.Errorf("opened %q, want only the first challenge", link)
	}
}

// A fresh config and an agent's environment make other commands print a welcome and tips, some of them only on a
// terminal.
func TestGatewayCredentialPrintsNothingElse(t *testing.T) {
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for name, env := range map[string][]string{
		"person":            nil,
		"agent":             {"CLAUDECODE=1"},
		"agent, human mode": {"CLAUDECODE=1", "DCI_AGENT_MODE=0"},
	} {
		t.Run(name, func(t *testing.T) {
			home := t.TempDir()
			cacheDir := filepath.Join(home, "cache")
			t.Cleanup(func() { stopGatewayLogin(cacheDir) })
			command := exec.Command(executable, "flex", "credential", "--no-browser")
			command.Env = append([]string{
				"PATH=/usr/bin:/bin",
				"HOME=" + home,
				tuiE2EChildMarker + "=1",
				"DCI_CACHE_DIR=" + cacheDir,
				"DCI_CONFIG_DIR=" + filepath.Join(home, "config"),
			}, env...)
			tty, err := pty.Start(command)
			if err != nil {
				t.Fatal(err)
			}
			defer tty.Close()
			output, _ := io.ReadAll(tty) // Linux ends a terminal's output with an error
			if err := command.Wait(); err != nil {
				t.Fatalf("%v: %s", err, output)
			}
			if !isGatewayChallenge(strings.TrimSpace(string(output))) {
				t.Errorf("printed more than the challenge:\n%s", output)
			}
		})
	}
}
