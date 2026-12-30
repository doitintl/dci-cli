package main

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/pem"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rest-sh/restish/cli"
	"github.com/spf13/pflag"
	"github.com/spf13/viper"
)

// Synthetic test keys: never a real DoiT token.
const (
	apiKeyTestFileKey   = "dci-test-key-from-file"
	apiKeyTestRotateKey = "dci-test-key-after-rotation"
	apiKeyTestEnvKey    = "dci-test-key-from-env"
)

func writeAPIKeyTestFile(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "dci-api-key")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// useAPIKeyTestEnv clears the path variable when no file path is supplied and
// clears run()'s per-invocation memo so the code under test resolves afresh.
func useAPIKeyTestEnv(t *testing.T, key, file string) {
	t.Helper()
	t.Setenv(apiKeyEnvName, key)
	t.Setenv(apiKeyFileEnvName, file)
	if file == "" {
		if err := os.Unsetenv(apiKeyFileEnvName); err != nil {
			t.Fatal(err)
		}
	}
	previous := invocationAPIKey
	invocationAPIKey = nil
	t.Cleanup(func() { invocationAPIKey = previous })
}

func TestResolveAPIKeyWithoutEitherVariable(t *testing.T) {
	useAPIKeyTestEnv(t, "", "")
	resolution := resolveAPIKey()
	if resolution.configured() || resolution.key != "" || resolution.err != nil {
		t.Fatalf("resolution = %+v, want nothing configured", resolution)
	}
}

func TestResolveAPIKeyEmptyFileVariableIsUnset(t *testing.T) {
	useAPIKeyTestEnv(t, "", "")
	t.Setenv(apiKeyFileEnvName, "")
	resolution := resolveAPIKey()
	if resolution.configured() || resolution.key != "" || resolution.err != nil {
		t.Fatalf("DCI_API_KEY_FILE= resolved to %+v, want nothing configured", resolution)
	}
}

func TestResolveAPIKeyStripsOneLeadingByteOrderMark(t *testing.T) {
	const bom = "\xef\xbb\xbf"
	limit := apiKeyFileMaxBytes
	for _, testCase := range []struct {
		name       string
		content    string
		wantKey    string
		wantReason string
	}{
		{name: "Windows editor file", content: bom + "fixture-key\r\n", wantKey: "fixture-key"},
		{name: "mark then whitespace", content: bom + "  fixture-key \n", wantKey: "fixture-key"},
		{name: "mark only", content: bom, wantReason: "is empty"},
		{name: "mark and a newline only", content: bom + "\r\n", wantReason: "is empty"},
		// One mark only: a second one stays part of the key.
		{name: "two marks", content: bom + bom + "fixture-key\n", wantKey: "\ufefffixture-key"},
		// Leading means the first bytes of the file, not after whitespace.
		{name: "mark after whitespace", content: " " + bom + "fixture-key", wantKey: "\ufefffixture-key"},
		// The raw byte cap counts the mark.
		{name: "16 KiB including the mark", content: bom + strings.Repeat("a", limit-len(bom)), wantKey: strings.Repeat("a", limit-len(bom))},
		{name: "over 16 KiB only because of the mark", content: bom + strings.Repeat("a", limit-len(bom)+1), wantReason: "is larger than 16 KiB"},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			useAPIKeyTestEnv(t, "", writeAPIKeyTestFile(t, testCase.content))
			resolution := resolveAPIKey()
			if testCase.wantReason != "" {
				if resolution.err == nil || !strings.Contains(resolution.err.Error(), testCase.wantReason) || resolution.key != "" {
					t.Fatalf("resolution = key length %d, error %v; want %q", len(resolution.key), resolution.err, testCase.wantReason)
				}
				return
			}
			if resolution.err != nil || resolution.key != testCase.wantKey {
				t.Fatalf("resolution error = %v, key = %q (length %d)", resolution.err, apiKeyTestPreview(resolution.key), len(resolution.key))
			}
		})
	}
}

func apiKeyTestPreview(value string) string {
	if len(value) > 32 {
		return value[:32] + "..."
	}
	return value
}

func TestAPIKeyFailureExemption(t *testing.T) {
	cases := []struct {
		args []string
		want apiKeyExemption
		// pflagHelp, when set, cross-checks the scan against pflag: parsing
		// the same words reports --help as set (true) or not (false).
		pflagHelp *bool
	}{
		// Commands that never authenticate.
		{args: []string{"dci", "help"}, want: apiKeyExemptCommand},
		{args: []string{"dci", "help", "list-budgets"}, want: apiKeyExemptCommand},
		{args: []string{"dci", "version"}, want: apiKeyExemptCommand},
		{args: []string{"dci", "flextokens", "credential"}, want: apiKeyExemptCommand},
		{args: []string{"dci", "flex", "credential", "--no-wait=true"}, want: apiKeyExemptCommand},
		{args: []string{"dci", "--version"}, want: apiKeyExemptCommand},
		{args: []string{"dci", "--agent", "--version"}, want: apiKeyExemptCommand},
		{args: []string{"dci", "--no-agent=true", "help"}, want: apiKeyExemptCommand},
		{args: []string{"dci", "completion", "zsh"}, want: apiKeyExemptCommand},
		{args: []string{"dci", "completion", "powershell"}, want: apiKeyExemptCommand},
		{args: []string{"dci", "__complete", ""}, want: apiKeyExemptCommand},
		{args: []string{"dci", "__complete", "list-budgets", ""}, want: apiKeyExemptCommand},
		{args: []string{"dci", "__completeNoDesc", "list-budgets", ""}, want: apiKeyExemptCommand},

		// Help flags with only plain words before them.
		{args: []string{"dci", "--help"}, want: apiKeyExemptHelpFlag, pflagHelp: apiKeyTestBool(true)},
		{args: []string{"dci", "-h"}, want: apiKeyExemptHelpFlag, pflagHelp: apiKeyTestBool(true)},
		{args: []string{"dci", "--help-full"}, want: apiKeyExemptHelpFlag, pflagHelp: apiKeyTestBool(true)},
		{args: []string{"dci", "--agent", "--help"}, want: apiKeyExemptHelpFlag, pflagHelp: apiKeyTestBool(true)},
		{args: []string{"dci", "list-budgets", "--help"}, want: apiKeyExemptHelpFlag, pflagHelp: apiKeyTestBool(true)},
		{args: []string{"dci", "list-budgets", "-h"}, want: apiKeyExemptHelpFlag, pflagHelp: apiKeyTestBool(true)},
		{args: []string{"dci", "list-budgets", "--help-full"}, want: apiKeyExemptHelpFlag, pflagHelp: apiKeyTestBool(true)},
		{args: []string{"dci", "get-budget", "budget-0001", "--help"}, want: apiKeyExemptHelpFlag, pflagHelp: apiKeyTestBool(true)},
		{args: []string{"dci", "list-budgets", "--help", "--filter", "x"}, want: apiKeyExemptHelpFlag, pflagHelp: apiKeyTestBool(true)},
		{args: []string{"dci", "status", "--help"}, want: apiKeyExemptHelpFlag, pflagHelp: apiKeyTestBool(true)},

		// Everything else fails on the key file.
		{args: []string{"dci"}, want: apiKeyNotExempt},
		{args: []string{"dci", "--agent"}, want: apiKeyNotExempt},
		{args: []string{"dci", "status"}, want: apiKeyNotExempt},
		{args: []string{"dci", "list-budgets"}, want: apiKeyNotExempt},
		{args: []string{"dci", "login"}, want: apiKeyNotExempt},
		{args: []string{"dci", "ai", "what changed"}, want: apiKeyNotExempt},
		{args: []string{"dci", "__refresh-names"}, want: apiKeyNotExempt},
		{args: []string{"dci", "__refresh-update-check"}, want: apiKeyNotExempt},
		// A help-looking word that is an operand, not a command.
		{args: []string{"dci", "list-budgets", "help"}, want: apiKeyNotExempt},
		{args: []string{"dci", "-v"}, want: apiKeyNotExempt},
		{args: []string{"dci", "--version", "status"}, want: apiKeyNotExempt},
		{args: []string{"dci", "--version=true"}, want: apiKeyNotExempt},
		{args: []string{"dci", "status", "--version"}, want: apiKeyNotExempt},
		{args: []string{"dci", "--output", "json", "help"}, want: apiKeyNotExempt},
		{args: []string{"dci", "--", "help"}, want: apiKeyNotExempt},
		// The help token is a flag's value: pflag gives it to --filter / -o.
		{args: []string{"dci", "list-budgets", "--filter", "--help"}, want: apiKeyNotExempt, pflagHelp: apiKeyTestBool(false)},
		{args: []string{"dci", "list-budgets", "-o", "-h"}, want: apiKeyNotExempt, pflagHelp: apiKeyTestBool(false)},
		// After the terminator it is an operand.
		{args: []string{"dci", "list-budgets", "--", "--help"}, want: apiKeyNotExempt, pflagHelp: apiKeyTestBool(false)},
		{args: []string{"dci", "--", "--help"}, want: apiKeyNotExempt, pflagHelp: apiKeyTestBool(false)},
		// pflag would print help here, but without flag sets the scan cannot
		// tell a value-taking flag from a boolean one: it fails closed.
		{args: []string{"dci", "list-budgets", "--filter=x", "--help"}, want: apiKeyNotExempt},
		{args: []string{"dci", "--agent", "list-budgets", "--max-results", "5", "-h"}, want: apiKeyNotExempt},
		// A later explicit value turns help back off.
		{args: []string{"dci", "list-budgets", "--help", "--help=false"}, want: apiKeyNotExempt, pflagHelp: apiKeyTestBool(false)},
		{args: []string{"dci", "list-budgets", "--help", "-h=false"}, want: apiKeyNotExempt, pflagHelp: apiKeyTestBool(false)},
		// Short flags after the help token fail closed too.
		{args: []string{"dci", "list-budgets", "--help", "-o", "json"}, want: apiKeyNotExempt},
	}
	for _, testCase := range cases {
		t.Run(strings.Join(testCase.args, " "), func(t *testing.T) {
			if got := apiKeyFailureExemption(testCase.args); got != testCase.want {
				t.Fatalf("apiKeyFailureExemption(%q) = %d, want %d", testCase.args, got, testCase.want)
			}
			if testCase.pflagHelp == nil {
				return
			}
			flags := pflag.NewFlagSet("dci", pflag.ContinueOnError)
			flags.String("filter", "", "")
			flags.StringP("output", "o", "", "")
			flags.BoolP("help", "h", false, "")
			flags.Bool("agent", false, "")
			flags.Bool("no-agent", false, "")
			if err := flags.Parse(rewriteHelpFullFlag(testCase.args)[1:]); err != nil {
				t.Fatalf("pflag: %v", err)
			}
			if help, _ := flags.GetBool("help"); help != *testCase.pflagHelp {
				t.Fatalf("pflag help = %v, want %v: the scan disagrees with the parser", help, *testCase.pflagHelp)
			}
		})
	}
	helpFullRequested = false
}

func apiKeyTestBool(value bool) *bool { return &value }

func TestCurrentAPIKeyKeepsFailedResolution(t *testing.T) {
	path := filepath.Join(t.TempDir(), "dci-api-key")
	useAPIKeyTestEnv(t, "", path)
	resolution := resolveAPIKey()
	if resolution.err == nil {
		t.Fatal("a missing key file resolved without an error")
	}
	invocationAPIKey = &resolution
	if err := os.WriteFile(path, []byte(apiKeyTestFileKey), 0o600); err != nil {
		t.Fatal(err)
	}
	// An exempt invocation keeps run()'s failed resolution: a key file that
	// appears mid-invocation does not hand later consumers a key.
	if apiKey := currentAPIKey(); apiKey.err == nil || apiKey.key != "" || authenticationToken() != "" {
		t.Fatalf("currentAPIKey() = key length %d, error %v; want the memoized failure", len(apiKey.key), apiKey.err)
	}
}

func TestResolveAPIKeyReadsAndTrimsFile(t *testing.T) {
	useAPIKeyTestEnv(t, "", writeAPIKeyTestFile(t, "  "+apiKeyTestFileKey+"\r\n\n"))
	resolution := resolveAPIKey()
	if resolution.err != nil {
		t.Fatalf("unexpected error: %v", resolution.err)
	}
	if resolution.key != apiKeyTestFileKey || resolution.source != apiKeyFileEnvName {
		t.Fatalf("resolution = %+v", resolution)
	}
}

func TestResolveAPIKeyEnvironmentWinsWithoutOpeningFile(t *testing.T) {
	// Every path here would fail if opened; DCI_API_KEY must short-circuit
	// before the file is touched.
	for name, path := range map[string]string{
		"missing file": filepath.Join(t.TempDir(), "missing"),
		"directory":    t.TempDir(),
		"empty file":   writeAPIKeyTestFile(t, ""),
	} {
		t.Run(name, func(t *testing.T) {
			useAPIKeyTestEnv(t, apiKeyTestEnvKey, path)
			resolution := resolveAPIKey()
			if resolution.err != nil {
				t.Fatalf("DCI_API_KEY set, but the file was still read: %v", resolution.err)
			}
			if resolution.key != apiKeyTestEnvKey || resolution.source != apiKeyEnvName {
				t.Fatalf("resolution = %+v", resolution)
			}
		})
	}
}

func TestResolveAPIKeyRereadsRotatedFile(t *testing.T) {
	path := writeAPIKeyTestFile(t, apiKeyTestFileKey+"\n")
	useAPIKeyTestEnv(t, "", path)
	if key := resolveAPIKey().key; key != apiKeyTestFileKey {
		t.Fatalf("first read = %q", key)
	}
	if err := os.WriteFile(path, []byte(apiKeyTestRotateKey+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if key := resolveAPIKey().key; key != apiKeyTestRotateKey {
		t.Fatalf("after rotation = %q, want the rotated key", key)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if resolution := resolveAPIKey(); resolution.err == nil || resolution.key != "" {
		t.Fatalf("after removal = %+v, want a failure", resolution)
	}
}

func TestResolveAPIKeyFileSizeBoundary(t *testing.T) {
	limit := apiKeyFileMaxBytes
	if limit != 16*1024 {
		t.Fatalf("apiKeyFileMaxBytes = %d, want 16 KiB", limit)
	}
	for _, testCase := range []struct {
		name    string
		content string
		wantKey string
		wantErr bool
	}{
		{name: "exactly 16 KiB", content: strings.Repeat("a", limit), wantKey: strings.Repeat("a", limit)},
		{name: "16 KiB including a trailing newline", content: strings.Repeat("a", limit-1) + "\n", wantKey: strings.Repeat("a", limit-1)},
		{name: "one byte over", content: strings.Repeat("a", limit+1), wantErr: true},
		// The cap is on raw bytes: trimming would bring this under the limit,
		// but the file itself is larger than 16 KiB.
		{name: "over the cap only because of whitespace", content: strings.Repeat("a", limit) + "\n", wantErr: true},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			useAPIKeyTestEnv(t, "", writeAPIKeyTestFile(t, testCase.content))
			resolution := resolveAPIKey()
			if testCase.wantErr {
				if resolution.err == nil || !strings.Contains(resolution.err.Error(), "larger than 16 KiB") {
					t.Fatalf("error = %v, want the size failure", resolution.err)
				}
				if resolution.key != "" {
					t.Fatal("an oversized file still produced a key")
				}
				return
			}
			if resolution.err != nil || resolution.key != testCase.wantKey {
				t.Fatalf("resolution error = %v, key length = %d", resolution.err, len(resolution.key))
			}
		})
	}
}

func TestResolveAPIKeyFileFailuresFailClosed(t *testing.T) {
	const secretMarker = "dci-secret-marker-"
	secretContent := strings.Repeat(secretMarker, apiKeyFileMaxBytes/len(secretMarker)+2)
	cases := []struct {
		name       string
		path       func(t *testing.T) string
		wantReason string
	}{
		{name: "missing", path: func(t *testing.T) string { return filepath.Join(t.TempDir(), "missing") }, wantReason: "cannot be read: no such file"},
		{name: "directory", path: func(t *testing.T) string { return t.TempDir() }, wantReason: "cannot be read"},
		{name: "empty", path: func(t *testing.T) string { return writeAPIKeyTestFile(t, "") }, wantReason: "is empty"},
		{name: "whitespace only", path: func(t *testing.T) string { return writeAPIKeyTestFile(t, " \n\t\r\n ") }, wantReason: "is empty"},
		{name: "oversized", path: func(t *testing.T) string { return writeAPIKeyTestFile(t, secretContent) }, wantReason: "is larger than 16 KiB"},
		{name: "unreadable", path: func(t *testing.T) string {
			if runtime.GOOS == "windows" || os.Geteuid() == 0 {
				t.Skip("file permissions do not deny reads here")
			}
			path := writeAPIKeyTestFile(t, apiKeyTestFileKey)
			if err := os.Chmod(path, 0o000); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(path, 0o600) })
			return path
		}, wantReason: "cannot be read: permission denied"},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			path := testCase.path(t)
			useAPIKeyTestEnv(t, "", path)
			resolution := resolveAPIKey()
			if !resolution.configured() || resolution.source != apiKeyFileEnvName {
				t.Fatalf("a broken key file must still count as configured: %+v", resolution)
			}
			if resolution.key != "" {
				t.Fatal("a broken key file produced a key")
			}
			var preflightError invocationPreflightError
			if !errors.As(resolution.err, &preflightError) {
				t.Fatalf("error = %#v, want an invocationPreflightError", resolution.err)
			}
			if preflightError.ExitCode() != exitAuthentication {
				t.Fatalf("exit code = %d, want %d", preflightError.ExitCode(), exitAuthentication)
			}
			detail := preflightError.StructuredError()
			if detail.Code != "AUTHENTICATION_REQUIRED" || detail.Retryable {
				t.Fatalf("detail = %+v", detail)
			}
			for _, want := range []string{apiKeyFileEnvName, path, testCase.wantReason, "unset " + apiKeyFileEnvName} {
				if !strings.Contains(detail.Message, want) {
					t.Fatalf("message %q lacks %q", detail.Message, want)
				}
			}
			if !strings.Contains(detail.Hint, apiKeyFileEnvName) {
				t.Fatalf("hint %q does not name %s", detail.Hint, apiKeyFileEnvName)
			}
			if strings.Contains(detail.Message, secretMarker) || strings.Contains(detail.Message, apiKeyTestFileKey) {
				t.Fatalf("message leaks file contents: %q", detail.Message)
			}
		})
	}
}

func TestAPIKeyConsumersUseFileKey(t *testing.T) {
	setupTestCache(t)
	previousProfile := viper.GetString("rsh-profile")
	viper.Set("rsh-profile", "default")
	t.Cleanup(func() { viper.Set("rsh-profile", previousProfile) })
	useAPIKeyTestEnv(t, "", writeAPIKeyTestFile(t, apiKeyTestFileKey+"\n"))

	if source := authSource(); source != "API key (DCI_API_KEY_FILE)" {
		t.Fatalf("authSource() = %q", source)
	}
	if token := authenticationToken(); token != apiKeyTestFileKey {
		t.Fatalf("authenticationToken() = %q", token)
	}
	if !credentialsAvailableForInvocation() {
		t.Fatal("a usable key file did not count as credentials")
	}
	if help := coldCacheActiveHelp(); !strings.HasPrefix(help, "Fetching resource names") {
		t.Fatalf("coldCacheActiveHelp() = %q", help)
	}
	for _, hint := range []string{authFailureHint(401), authenticationFailureHint()} {
		if !strings.Contains(hint, apiKeyFileEnvName) || strings.Contains(hint, apiKeyTestFileKey) {
			t.Fatalf("hint = %q, want it to name %s without the key", hint, apiKeyFileEnvName)
		}
	}
}

func TestAPIKeyConsumersNeverFallBackToOAuthOnBrokenFile(t *testing.T) {
	setupTestCache(t)
	cli.Cache.Set("dci:default.token", "oauth-session-sentinel")
	cli.Cache.Set("dci:default.expires", time.Now().Add(time.Hour).Format(time.RFC3339))
	useAPIKeyTestEnv(t, "", filepath.Join(t.TempDir(), "missing"))

	if token := authenticationToken(); token != "" {
		t.Fatalf("authenticationToken() = %q, want no token rather than the OAuth session", token)
	}
	if credentialsAvailableForInvocation() {
		t.Fatal("the OAuth session counted as credentials behind a broken key file")
	}
	if source := authSource(); source != "API key (DCI_API_KEY_FILE)" {
		t.Fatalf("authSource() = %q", source)
	}
	if hint := authFailureHint(401); !strings.Contains(hint, apiKeyFileEnvName) {
		t.Fatalf("authFailureHint(401) = %q, want the key-file remedy, not dci login", hint)
	}
	// Completion on a cold name cache names the broken file instead of
	// promising a background fetch (which completionPreflight never spawns).
	if help := coldCacheActiveHelp(); !strings.Contains(help, apiKeyFileEnvName) || strings.HasPrefix(help, "Fetching") {
		t.Fatalf("coldCacheActiveHelp() = %q", help)
	}
}

func TestAPIKeyEnvironmentMessagesUnchanged(t *testing.T) {
	useAPIKeyTestEnv(t, apiKeyTestEnvKey, "")
	if source := authSource(); source != "API key (DCI_API_KEY)" {
		t.Fatalf("authSource() = %q", source)
	}
	if hint := authFailureHint(401); hint != "Check DCI_API_KEY: the token may be malformed, expired, or revoked (new tokens can take up to a minute to activate)" {
		t.Fatalf("authFailureHint(401) = %q", hint)
	}
	if hint := authenticationFailureHint(); hint != "Check DCI_API_KEY: the token may be malformed, expired, or revoked" {
		t.Fatalf("authenticationFailureHint() = %q", hint)
	}
	if token := authenticationToken(); token != apiKeyTestEnvKey {
		t.Fatalf("authenticationToken() = %q", token)
	}
}

func TestCurrentAPIKeyUsesInvocationMemo(t *testing.T) {
	path := writeAPIKeyTestFile(t, apiKeyTestFileKey)
	useAPIKeyTestEnv(t, "", path)
	resolution := resolveAPIKey()
	invocationAPIKey = &resolution
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	// Within one invocation every consumer keeps the key run() resolved,
	// even if the file disappears mid-invocation.
	if key := currentAPIKey().key; key != apiKeyTestFileKey {
		t.Fatalf("currentAPIKey() = %q, want the memoized key", key)
	}
}

func TestFetchResourceNamesSendsKeyFromRotatedFile(t *testing.T) {
	var authorizations []string
	var mu sync.Mutex
	server := httptest.NewTLSServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		mu.Lock()
		authorizations = append(authorizations, request.Header.Get("Authorization"))
		mu.Unlock()
		writer.Header().Set("Content-Type", "application/json")
		_, _ = writer.Write([]byte(`{"budgets":[{"id":"budget-0001","name":"Example budget"}]}`))
	}))
	t.Cleanup(server.Close)
	previousClient := resolverHTTPClient
	resolverHTTPClient = server.Client()
	t.Cleanup(func() { resolverHTTPClient = previousClient })
	t.Setenv("DCI_API_BASE_URL", server.URL)

	path := writeAPIKeyTestFile(t, apiKeyTestFileKey+"\n")
	useAPIKeyTestEnv(t, "", path)
	if _, err := fetchResourceNames("/analytics/v1/budgets", "", 1); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(apiKeyTestRotateKey+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := fetchResourceNames("/analytics/v1/budgets", "", 1); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	want := []string{"Bearer " + apiKeyTestFileKey, "Bearer " + apiKeyTestRotateKey}
	if len(authorizations) != 2 || authorizations[0] != want[0] || authorizations[1] != want[1] {
		t.Fatalf("Authorization headers = %q, want %q", authorizations, want)
	}
}

// --- The real binary -------------------------------------------------------

type apiKeyTestRun struct {
	stdout string
	stderr string
	code   int
}

// apiKeyTestHome is a disposable home: config and cache dirs, an OAuth
// session seeded into cache.json (so a fallback to it would be visible), and
// an unreachable proxy so a regression can never reach a live service.
type apiKeyTestHome struct {
	root     string
	cacheDir string
}

const apiKeyTestOAuthSession = `{"dci:default":{"token":"oauth-session-sentinel","type":"Bearer","expires":"2999-01-01T00:00:00Z","refresh":""}}`

func newAPIKeyTestHome(t *testing.T, seedOAuthSession bool) apiKeyTestHome {
	t.Helper()
	root := t.TempDir()
	home := apiKeyTestHome{root: root, cacheDir: filepath.Join(root, "cache")}
	if err := os.MkdirAll(home.cacheDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if seedOAuthSession {
		if err := os.WriteFile(filepath.Join(home.cacheDir, "cache.json"), []byte(apiKeyTestOAuthSession), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return home
}

func (home apiKeyTestHome) configDir() string { return filepath.Join(home.root, "config") }

func (home apiKeyTestHome) run(t *testing.T, binary string, extraEnv []string, args ...string) apiKeyTestRun {
	t.Helper()
	env := []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + home.root,
		"USERPROFILE=" + home.root,
		"XDG_CONFIG_HOME=" + filepath.Join(home.root, "xdg-config"),
		"XDG_CACHE_HOME=" + filepath.Join(home.root, "xdg-cache"),
		"DCI_CONFIG_DIR=" + home.configDir(),
		"DCI_CACHE_DIR=" + home.cacheDir,
		"DCI_NO_UPDATE_CHECK=1",
		"DCI_NO_TUI=1",
		"TERM=dumb",
		"NO_COLOR=1",
		"HTTPS_PROXY=http://127.0.0.1:9",
		"HTTP_PROXY=http://127.0.0.1:9",
	}
	if systemRoot := os.Getenv("SYSTEMROOT"); systemRoot != "" {
		env = append(env, "SYSTEMROOT="+systemRoot)
	}
	env = append(env, extraEnv...)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	command := exec.CommandContext(ctx, binary, args...)
	command.Env = env
	command.Stdin = strings.NewReader("")
	var stdout, stderr bytes.Buffer
	command.Stdout = &stdout
	command.Stderr = &stderr
	err := command.Run()
	result := apiKeyTestRun{stdout: stdout.String(), stderr: stderr.String()}
	var exitError *exec.ExitError
	switch {
	case err == nil:
	case errors.As(err, &exitError):
		result.code = exitError.ExitCode()
	default:
		t.Fatalf("running dci %v: %v", args, err)
	}
	if ctx.Err() != nil {
		t.Fatalf("dci %v timed out\nstderr: %s", args, result.stderr)
	}
	return result
}

func buildAPIKeyTestBinary(t *testing.T) string {
	t.Helper()
	if testing.Short() {
		t.Skip("builds the dci binary")
	}
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("go toolchain not on PATH")
	}
	name := "dci"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	binary := filepath.Join(t.TempDir(), name)
	build := exec.Command("go", "build", "-o", binary, ".")
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, output)
	}
	return binary
}

func assertNoAPIKeyLeak(t *testing.T, result apiKeyTestRun, secrets ...string) {
	t.Helper()
	for _, secret := range append(secrets, apiKeyTestFileKey, apiKeyTestRotateKey, "oauth-session-sentinel") {
		if strings.Contains(result.stdout, secret) || strings.Contains(result.stderr, secret) {
			t.Fatalf("output leaks %q\nstdout: %s\nstderr: %s", secret, result.stdout, result.stderr)
		}
	}
}

func TestAPIKeyFileCommandBehavior(t *testing.T) {
	binary := buildAPIKeyTestBinary(t)

	t.Run("without either variable status reports the OAuth session", func(t *testing.T) {
		home := newAPIKeyTestHome(t, true)
		result := home.run(t, binary, nil, "status")
		if result.code != exitSuccess {
			t.Fatalf("exit %d\nstderr: %s", result.code, result.stderr)
		}
		for _, want := range []string{"Auth: OAuth (DoiT Console)", "Session: cached OAuth token"} {
			if !strings.Contains(result.stdout, want) {
				t.Fatalf("stdout lacks %q:\n%s", want, result.stdout)
			}
		}
	})

	t.Run("a key file is reported by name", func(t *testing.T) {
		home := newAPIKeyTestHome(t, true)
		file := writeAPIKeyTestFile(t, apiKeyTestFileKey+"\n")
		result := home.run(t, binary, []string{apiKeyFileEnvName + "=" + file}, "status")
		if result.code != exitSuccess {
			t.Fatalf("exit %d\nstderr: %s", result.code, result.stderr)
		}
		for _, want := range []string{"Auth: API key (DCI_API_KEY_FILE)", "Session: API key read from DCI_API_KEY_FILE"} {
			if !strings.Contains(result.stdout, want) {
				t.Fatalf("stdout lacks %q:\n%s", want, result.stdout)
			}
		}
		assertNoAPIKeyLeak(t, result)
	})

	t.Run("an empty DCI_API_KEY_FILE counts as unset", func(t *testing.T) {
		home := newAPIKeyTestHome(t, true)
		result := home.run(t, binary, []string{apiKeyFileEnvName + "="}, "status")
		if result.code != exitSuccess {
			t.Fatalf("exit %d\nstderr: %s", result.code, result.stderr)
		}
		for _, want := range []string{"Auth: OAuth (DoiT Console)", "Session: cached OAuth token"} {
			if !strings.Contains(result.stdout, want) {
				t.Fatalf("stdout lacks %q:\n%s", want, result.stdout)
			}
		}
		if strings.Contains(result.stderr, apiKeyFileEnvName) {
			t.Fatalf("an empty %s was treated as configured:\n%s", apiKeyFileEnvName, result.stderr)
		}
	})

	t.Run("a key file with a Windows byte-order mark is used", func(t *testing.T) {
		home := newAPIKeyTestHome(t, true)
		file := writeAPIKeyTestFile(t, "\xef\xbb\xbf"+apiKeyTestFileKey+"\r\n")
		result := home.run(t, binary, []string{apiKeyFileEnvName + "=" + file}, "status")
		if result.code != exitSuccess || !strings.Contains(result.stdout, "Auth: API key (DCI_API_KEY_FILE)") {
			t.Fatalf("exit %d\nstdout: %s\nstderr: %s", result.code, result.stdout, result.stderr)
		}
		assertNoAPIKeyLeak(t, result)
	})

	t.Run("DCI_API_KEY wins over a broken key file", func(t *testing.T) {
		home := newAPIKeyTestHome(t, true)
		result := home.run(t, binary, []string{
			apiKeyEnvName + "=" + apiKeyTestEnvKey,
			apiKeyFileEnvName + "=" + filepath.Join(t.TempDir(), "missing"),
		}, "status")
		if result.code != exitSuccess || !strings.Contains(result.stdout, "Auth: API key (DCI_API_KEY)") {
			t.Fatalf("exit %d\nstdout: %s\nstderr: %s", result.code, result.stdout, result.stderr)
		}
		assertNoAPIKeyLeak(t, result, apiKeyTestEnvKey)
	})

	oversized := strings.Repeat("x", apiKeyFileMaxBytes+1)
	brokenFiles := map[string]func(t *testing.T) string{
		"missing":   func(t *testing.T) string { return filepath.Join(t.TempDir(), "missing") },
		"empty":     func(t *testing.T) string { return writeAPIKeyTestFile(t, "\n") },
		"oversized": func(t *testing.T) string { return writeAPIKeyTestFile(t, oversized) },
		"BOM-only":  func(t *testing.T) string { return writeAPIKeyTestFile(t, "\xef\xbb\xbf\r\n") },
	}
	for name, brokenFile := range brokenFiles {
		t.Run("a "+name+" key file fails status before any work", func(t *testing.T) {
			home := newAPIKeyTestHome(t, true)
			result := home.run(t, binary, []string{apiKeyFileEnvName + "=" + brokenFile(t)}, "status")
			if result.code != exitAuthentication {
				t.Fatalf("exit %d, want %d\nstdout: %s\nstderr: %s", result.code, exitAuthentication, result.stdout, result.stderr)
			}
			if result.stdout != "" {
				t.Fatalf("status printed despite the broken key file (OAuth fallback?):\n%s", result.stdout)
			}
			if !strings.Contains(result.stderr, apiKeyFileEnvName) {
				t.Fatalf("stderr does not name %s:\n%s", apiKeyFileEnvName, result.stderr)
			}
			if _, err := os.Stat(filepath.Join(home.configDir(), "apis.json")); !os.IsNotExist(err) {
				t.Fatalf("config was initialized before the key file check (stat err = %v)", err)
			}
			assertNoAPIKeyLeak(t, result, strings.Repeat("x", 64))
		})
	}

	t.Run("a broken key file fails a data command without any request", func(t *testing.T) {
		var requests atomic.Int64
		server := httptest.NewTLSServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			requests.Add(1)
			writer.WriteHeader(http.StatusUnauthorized)
		}))
		t.Cleanup(server.Close)
		home := newAPIKeyTestHome(t, true)
		result := home.run(t, binary, []string{
			apiKeyFileEnvName + "=" + filepath.Join(t.TempDir(), "missing"),
			"DCI_API_BASE_URL=" + server.URL,
		}, "list-budgets")
		if result.code != exitAuthentication {
			t.Fatalf("exit %d, want %d\nstderr: %s", result.code, exitAuthentication, result.stderr)
		}
		if got := requests.Load(); got != 0 {
			t.Fatalf("%d request(s) reached the API despite the broken key file", got)
		}
		assertNoAPIKeyLeak(t, result)
	})

	t.Run("agent mode reports the failure as a structured error", func(t *testing.T) {
		home := newAPIKeyTestHome(t, false)
		result := home.run(t, binary, []string{
			apiKeyFileEnvName + "=" + writeAPIKeyTestFile(t, "   "),
			"DCI_AGENT_MODE=1",
		}, "status")
		if result.code != exitAuthentication {
			t.Fatalf("exit %d, want %d\nstderr: %s", result.code, exitAuthentication, result.stderr)
		}
		var envelope structuredErrorEnvelope
		found := false
		for _, line := range strings.Split(strings.TrimSpace(result.stderr), "\n") {
			if json.Unmarshal([]byte(line), &envelope) == nil && envelope.Error.Code != "" {
				found = true
				break
			}
		}
		if !found || envelope.Error.Code != "AUTHENTICATION_REQUIRED" || !strings.Contains(envelope.Error.Message, apiKeyFileEnvName) {
			t.Fatalf("stderr = %s", result.stderr)
		}
	})

	t.Run("each invocation re-reads the key file", func(t *testing.T) {
		home := newAPIKeyTestHome(t, true)
		file := writeAPIKeyTestFile(t, apiKeyTestFileKey+"\n")
		env := []string{apiKeyFileEnvName + "=" + file}
		if result := home.run(t, binary, env, "status"); result.code != exitSuccess {
			t.Fatalf("valid file: exit %d\nstderr: %s", result.code, result.stderr)
		}
		if err := os.WriteFile(file, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if result := home.run(t, binary, env, "status"); result.code != exitAuthentication {
			t.Fatalf("emptied file: exit %d, want %d", result.code, exitAuthentication)
		}
		if err := os.WriteFile(file, []byte(apiKeyTestRotateKey+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if result := home.run(t, binary, env, "status"); result.code != exitSuccess {
			t.Fatalf("rotated file: exit %d\nstderr: %s", result.code, result.stderr)
		}
	})

	t.Run("login and logout refuse with a key file", func(t *testing.T) {
		home := newAPIKeyTestHome(t, true)
		env := []string{apiKeyFileEnvName + "=" + writeAPIKeyTestFile(t, apiKeyTestFileKey)}
		login := home.run(t, binary, env, "login")
		if login.code == exitSuccess || !strings.Contains(login.stderr, "login is not needed when DCI_API_KEY_FILE is set") {
			t.Fatalf("login: exit %d\nstderr: %s", login.code, login.stderr)
		}
		logout := home.run(t, binary, env, "logout")
		if logout.code == exitSuccess || !strings.Contains(logout.stderr, "logout has no effect when DCI_API_KEY_FILE is set") {
			t.Fatalf("logout: exit %d\nstderr: %s", logout.code, logout.stderr)
		}
		cache, err := os.ReadFile(filepath.Join(home.cacheDir, "cache.json"))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(cache), "oauth-session-sentinel") {
			t.Fatalf("logout cleared the OAuth session despite refusing:\n%s", cache)
		}
		assertNoAPIKeyLeak(t, login)
		assertNoAPIKeyLeak(t, logout)
	})
}

// TestAPIKeyFileExemptCommandsNeverUseOAuth is the regression fixture for the
// invocations that run despite a broken DCI_API_KEY_FILE. Each home seeds a
// usable OAuth session (access and refresh token) and an apis.json that
// points the API base, both OAuth endpoints and the trusted CA at a local TLS
// server, so a fallback to the session would arrive there as a request
// carrying it (or as a refresh against /token). The spec cache starts cold.
func TestAPIKeyFileExemptCommandsNeverUseOAuth(t *testing.T) {
	binary := buildAPIKeyTestBinary(t)

	type seenRequest struct{ method, path, authorization string }
	var (
		mu          sync.Mutex
		connections int
		seen        []seenRequest
	)
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		mu.Lock()
		seen = append(seen, seenRequest{method: request.Method, path: request.URL.Path, authorization: request.Header.Get("Authorization")})
		mu.Unlock()
		http.NotFound(writer, request)
	}))
	server.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			mu.Lock()
			connections++
			mu.Unlock()
		}
	}
	server.StartTLS()
	t.Cleanup(server.Close)
	reset := func() {
		mu.Lock()
		defer mu.Unlock()
		connections = 0
		seen = nil
	}
	snapshot := func() (int, []seenRequest) {
		mu.Lock()
		defer mu.Unlock()
		return connections, append([]seenRequest(nil), seen...)
	}

	caPath := filepath.Join(t.TempDir(), "fixture-ca.pem")
	if err := os.WriteFile(caPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	apisConfig, err := json.MarshalIndent(map[string]any{
		"$schema": "https://rest.sh/schemas/apis.json",
		"dci": map[string]any{
			"base": server.URL,
			"profiles": map[string]any{
				"default": map[string]any{
					"auth": map[string]any{
						"name": "oauth-authorization-code",
						"params": map[string]any{
							"authorize_url": server.URL + "/authorize",
							"client_id":     "cli",
							"token_url":     server.URL + "/token",
						},
					},
				},
			},
			"tls": map[string]any{"ca_cert": caPath},
		},
	}, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	const seededSession = `{"dci:default":{"token":"oauth-session-sentinel","type":"Bearer","expires":"2999-01-01T00:00:00Z","refresh":"oauth-refresh-sentinel"}}`
	newHome := func(t *testing.T) apiKeyTestHome {
		t.Helper()
		home := newAPIKeyTestHome(t, false)
		if err := os.WriteFile(filepath.Join(home.cacheDir, "cache.json"), []byte(seededSession), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(home.configDir(), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(home.configDir(), "apis.json"), apisConfig, 0o600); err != nil {
			t.Fatal(err)
		}
		return home
	}
	env := []string{apiKeyFileEnvName + "=" + filepath.Join(t.TempDir(), "missing-key-file")}
	const keyFileFailure = apiKeyFileEnvName + " is set but the file"

	checkSessionUntouched := func(t *testing.T, home apiKeyTestHome) {
		t.Helper()
		cache, err := os.ReadFile(filepath.Join(home.cacheDir, "cache.json"))
		if err != nil {
			t.Fatal(err)
		}
		for _, want := range []string{"oauth-session-sentinel", "oauth-refresh-sentinel"} {
			if !strings.Contains(string(cache), want) {
				t.Fatalf("the seeded OAuth session changed:\n%s", cache)
			}
		}
	}

	// Completion and version stay local. Help may fetch a public spec,
	// but neither can attach credentials.
	for _, testCase := range []struct {
		args        []string
		wantSuccess bool
		publicSpec  bool
	}{
		{args: []string{"--help"}, wantSuccess: true, publicSpec: true},
		{args: []string{"-h"}, wantSuccess: true, publicSpec: true},
		{args: []string{"--help-full"}, wantSuccess: true, publicSpec: true},
		{args: []string{"help"}, wantSuccess: true, publicSpec: true},
		{args: []string{"help", "list-budgets"}, publicSpec: true},
		{args: []string{"status", "--help"}, wantSuccess: true},
		{args: []string{"version"}, wantSuccess: true},
		{args: []string{"--version"}, wantSuccess: true},
		{args: []string{"completion", "zsh"}, wantSuccess: true},
		{args: []string{"completion", "bash"}, wantSuccess: true},
		{args: []string{"__complete", ""}, wantSuccess: true},
		{args: []string{"__complete", "list-budgets", ""}, wantSuccess: true},
		{args: []string{"__completeNoDesc", "list-budgets", ""}, wantSuccess: true},
		{args: []string{"__complete", "get-budget", ""}, wantSuccess: true},
	} {
		t.Run("dci "+strings.Join(testCase.args, " "), func(t *testing.T) {
			home := newHome(t)
			reset()
			result := home.run(t, binary, env, testCase.args...)
			if result.code == exitAuthentication || strings.Contains(result.stderr, keyFileFailure) {
				t.Fatalf("failed on the key file: exit %d\nstderr: %s", result.code, result.stderr)
			}
			if testCase.wantSuccess && result.code != exitSuccess {
				t.Fatalf("exit %d, want %d\nstderr: %s", result.code, exitSuccess, result.stderr)
			}
			count, requests := snapshot()
			if !testCase.publicSpec && count != 0 {
				t.Fatalf("%d connection(s) to the fixture server, requests %+v", count, requests)
			}
			for _, request := range requests {
				if request.authorization != "" || request.method != http.MethodGet || request.path != "/openapi.yaml" {
					t.Fatalf("unexpected request from help: %+v", request)
				}
			}
			assertNoAPIKeyLeak(t, result, "oauth-refresh-sentinel")
			checkSessionUntouched(t, home)
		})
	}

	// API help may fetch the public description, but never with credentials,
	// and never falls back to restish's authenticated load.
	for _, args := range [][]string{
		{"list-budgets", "--help"},
		{"list-budgets", "-h"},
		{"get-budget", "budget-0001", "--help"},
	} {
		t.Run("dci "+strings.Join(args, " "), func(t *testing.T) {
			home := newHome(t)
			reset()
			result := home.run(t, binary, env, args...)
			if result.code == exitAuthentication || strings.Contains(result.stderr, keyFileFailure) {
				t.Fatalf("failed on the key file: exit %d\nstderr: %s", result.code, result.stderr)
			}
			_, requests := snapshot()
			for _, request := range requests {
				if request.authorization != "" || request.path == "/token" || request.path == "/authorize" {
					t.Fatalf("credential-bearing request %+v (all: %+v)", request, requests)
				}
			}
			assertNoAPIKeyLeak(t, result, "oauth-refresh-sentinel")
			checkSessionUntouched(t, home)
		})
	}

	// Everything else, including help-looking flag values, operands after
	// `--` and the detached name refresh, fails before any request.
	for _, args := range [][]string{
		{"status"},
		{"list-budgets"},
		{"list-budgets", "--filter", "--help"},
		{"list-budgets", "-o", "-h"},
		{"list-budgets", "--", "--help"},
		{"__refresh-names"},
	} {
		t.Run("dci "+strings.Join(args, " ")+" still fails", func(t *testing.T) {
			home := newHome(t)
			reset()
			result := home.run(t, binary, env, args...)
			if result.code != exitAuthentication || !strings.Contains(result.stderr, keyFileFailure) {
				t.Fatalf("exit %d, want %d with the key-file error\nstdout: %s\nstderr: %s", result.code, exitAuthentication, result.stdout, result.stderr)
			}
			if result.stdout != "" {
				t.Fatalf("printed despite the broken key file:\n%s", result.stdout)
			}
			if count, requests := snapshot(); count != 0 {
				t.Fatalf("%d connection(s) to the fixture server, requests %+v", count, requests)
			}
			assertNoAPIKeyLeak(t, result, "oauth-refresh-sentinel")
			checkSessionUntouched(t, home)
		})
	}
}
