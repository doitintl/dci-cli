package main

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/rest-sh/restish/cli"
	"github.com/spf13/cobra"
	"github.com/spf13/viper"
)

// TestDestructiveMetadataReusesWarmRestishDiskCacheOffline covers the
// no-override case: apis.json's persisted base matches DCI_API_BASE_URL, so
// applyAPIBaseOverride's isolated temp dir never kicks in and the real,
// shared restish disk cache is what gets warmed and reused offline.
func TestDestructiveMetadataReusesWarmRestishDiskCacheOffline(t *testing.T) {
	bin := buildBinary(t)
	var requests atomic.Int64
	server := httptest.NewTLSServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		requests.Add(1)
		if request.URL.Path != "/openapi.json" {
			http.NotFound(writer, request)
			return
		}
		writer.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(writer, `{
			"openapi": "3.0.0",
			"info": {"title": "DCI test", "version": "1.0.0"},
			"paths": {
				"/budgets/{id}": {
					"delete": {
						"operationId": "delete-budget",
						"parameters": [
							{"name": "id", "in": "path", "required": true, "schema": {"type": "string"}}
						],
						"responses": {"204": {"description": "Deleted"}}
					}
				}
			}
		}`)
	}))
	t.Cleanup(server.Close)

	home := t.TempDir()
	cacheDir := filepath.Join(home, "cache")
	environment := seedHermeticAPIConfig(t, home, server.URL)
	environment = append(environment,
		"DCI_AGENT_MODE=1",
		"DCI_API_KEY=test-token",
	)
	// No DCI_API_BASE_URL here: seedHermeticAPIConfig's helper env sets it
	// to the same server.URL apis.json is already pinned to, which would
	// make applyAPIBaseOverride isolate this invocation into a fresh temp
	// dir every time (correct for an actual override, but it would defeat
	// the disk-cache-reuse behavior this test exists to cover). Filter it
	// out so this exercises the plain, no-override path against the real
	// shared cache dir.
	environment = filterOutEnvPrefix(environment, "DCI_API_BASE_URL=")

	first := runCLIWithEnv(t, bin, home, environment, "delete-budget", "budget-1")
	if first.timedOut || first.exitCode != 30 || !strings.Contains(first.output, "requires confirmation") {
		t.Fatalf("cold-cache command = %+v", first)
	}
	if requests.Load() == 0 {
		t.Fatal("cold-cache command did not fetch operation metadata")
	}
	if _, err := os.Stat(filepath.Join(cacheDir, "dci.cbor")); err != nil {
		t.Fatalf("operation metadata cache was not created: %v", err)
	}

	server.Close()
	second := runCLIWithEnv(t, bin, home, environment, "delete-budget", "budget-1")
	if second.timedOut || second.exitCode != 30 || !strings.Contains(second.output, "requires confirmation") {
		t.Fatalf("warm-cache offline command = %+v", second)
	}
}

// TestDestructiveMetadataWithOverrideAlwaysRefetches documents the deliberate
// tradeoff applyAPIBaseOverride makes: an invocation with DCI_API_BASE_URL
// set gets a fresh, isolated temp config/cache dir every time (so it can
// never serve a spec cached from a different host), which means it never
// reuses the disk cache across invocations either, even against the same
// override host. A second invocation with the server down must fail cleanly
// rather than silently serving stale metadata.
func TestDestructiveMetadataWithOverrideAlwaysRefetches(t *testing.T) {
	bin := buildBinary(t)
	server := httptest.NewTLSServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.URL.Path != "/openapi.json" {
			http.NotFound(writer, request)
			return
		}
		writer.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(writer, `{
			"openapi": "3.0.0",
			"info": {"title": "DCI test", "version": "1.0.0"},
			"paths": {
				"/budgets/{id}": {
					"delete": {
						"operationId": "delete-budget",
						"parameters": [
							{"name": "id", "in": "path", "required": true, "schema": {"type": "string"}}
						],
						"responses": {"204": {"description": "Deleted"}}
					}
				}
			}
		}`)
	}))
	t.Cleanup(server.Close)

	home := t.TempDir()
	environment := append(seedHermeticAPIConfig(t, home, server.URL),
		"DCI_AGENT_MODE=1",
		"DCI_API_KEY=test-token",
	)

	first := runCLIWithEnv(t, bin, home, environment, "delete-budget", "budget-1")
	if first.timedOut || first.exitCode != 30 || !strings.Contains(first.output, "requires confirmation") {
		t.Fatalf("first override command = %+v", first)
	}

	server.Close()
	second := runCLIWithEnv(t, bin, home, environment, "delete-budget", "budget-1")
	if second.timedOut || second.exitCode == 30 {
		t.Fatalf("expected the second override invocation to fail cleanly once its isolated temp dir forces a refetch against a dead server, got: %+v", second)
	}
}

// filterOutEnvPrefix drops every entry starting with prefix from env,
// preserving order.
func filterOutEnvPrefix(env []string, prefix string) []string {
	filtered := make([]string, 0, len(env))
	for _, e := range env {
		if !strings.HasPrefix(e, prefix) {
			filtered = append(filtered, e)
		}
	}
	return filtered
}

func TestDestructiveMetadataDoesNotReloadEmptyOperationSet(t *testing.T) {
	resetDestructiveContractState()
	t.Setenv("DCI_API_BASE_URL", "https://api.example.com")
	originalLoadOperationAPI := loadOperationAPI
	var calls int
	loadOperationAPI = func(base string, root *cobra.Command) (cli.API, error) {
		calls++
		return cli.API{}, nil
	}
	t.Cleanup(func() {
		loadOperationAPI = originalLoadOperationAPI
		resetDestructiveContractState()
	})

	for range 2 {
		if err := ensureDestructiveOperations(); err == nil || err.Error() != "DCI operation metadata is unavailable" {
			t.Fatalf("ensureDestructiveOperations() error = %v", err)
		}
	}
	if calls != 1 {
		t.Fatalf("operation metadata loads = %d, want 1", calls)
	}
}

// TestLoadDCIOperationAPIFromRealCacheUsesRealBaseAndCacheDir guards a
// Claude-review finding: completion's own guard (invocationCachedSpecAvailable)
// checks the REAL cache dir and reports a spec warm, but the actual load
// used to run against whatever DCI_CACHE_DIR currently resolves to — the
// override's throwaway temp dir, which never has a copy of dci.cbor — so
// every Tab press triggered a real network fetch of the OpenAPI spec from
// the override host despite the guard saying it was cached. completion
// must load against the real base/cache dir instead.
func TestLoadDCIOperationAPIFromRealCacheUsesRealBaseAndCacheDir(t *testing.T) {
	t.Cleanup(func() { realDCIDirOverrides = nil })

	previousLoadOperationAPI := loadOperationAPI
	previousConfiguredAPIBase := configuredAPIBase
	t.Cleanup(func() {
		loadOperationAPI = previousLoadOperationAPI
		configuredAPIBase = previousConfiguredAPIBase
	})
	configuredAPIBase = "https://api.doit.com"

	var gotBase, gotCacheDir string
	loadOperationAPI = func(base string, root *cobra.Command) (cli.API, error) {
		gotBase = base
		gotCacheDir = os.Getenv("DCI_CACHE_DIR")
		return cli.API{Operations: []cli.Operation{{Name: "list-budgets"}}}, nil
	}

	t.Run("no active override: identical to loadDCIOperationAPI", func(t *testing.T) {
		realDCIDirOverrides = nil
		t.Setenv("DCI_CACHE_DIR", "/real/cache")
		if _, err := loadDCIOperationAPIFromRealCache(); err != nil {
			t.Fatal(err)
		}
		if gotBase != "https://api.doit.com" {
			t.Errorf("base = %q, want the persisted base", gotBase)
		}
		if gotCacheDir != "/real/cache" {
			t.Errorf("DCI_CACHE_DIR seen by the loader = %q, want /real/cache", gotCacheDir)
		}
	})

	t.Run("active override: loads against the real cache dir, not the temp one", func(t *testing.T) {
		t.Setenv("DCI_CACHE_DIR", "/temp/override")
		realDCIDirOverrides = &realDCIDirOverridesState{
			cacheDir: dciDirOverride{value: "/real/cache", had: true},
		}

		if _, err := loadDCIOperationAPIFromRealCache(); err != nil {
			t.Fatal(err)
		}
		if gotBase != "https://api.doit.com" {
			t.Errorf("base = %q, want the persisted (real) base, not the override", gotBase)
		}
		if gotCacheDir != "/real/cache" {
			t.Errorf("DCI_CACHE_DIR seen by the loader = %q, want the real cache dir /real/cache, not the override temp dir", gotCacheDir)
		}
		// DCI_CACHE_DIR must be restored to the override's temp dir
		// afterward, for the rest of the invocation.
		if got := os.Getenv("DCI_CACHE_DIR"); got != "/temp/override" {
			t.Errorf("DCI_CACHE_DIR after the call = %q, want restored to the override temp dir /temp/override", got)
		}
	})
}

func TestDestructiveConfirmation(t *testing.T) {
	setDestructiveOperations([]cli.Operation{{Name: "delete-budget", Method: "DELETE"}})
	t.Cleanup(resetDestructiveContractState)
	command := &cobra.Command{Use: "delete-budget"}

	t.Run("fails closed", func(t *testing.T) {
		viper.Reset()
		t.Setenv("DCI_CONFIRM_DESTRUCTIVE", "")
		if err := enforceDestructiveConfirmation(command, []string{"budget-1"}); err == nil {
			t.Fatal("expected confirmation error")
		}
	})

	t.Run("accepts yes flag", func(t *testing.T) {
		viper.Reset()
		viper.Set("agent-confirm-destructive", true)
		t.Cleanup(viper.Reset)
		if err := enforceDestructiveConfirmation(command, []string{"budget-1"}); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("accepts environment confirmation", func(t *testing.T) {
		viper.Reset()
		t.Setenv("DCI_CONFIRM_DESTRUCTIVE", "1")
		if err := enforceDestructiveConfirmation(command, []string{"budget-1"}); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("dry run does not execute", func(t *testing.T) {
		viper.Reset()
		viper.Set("agent-dry-run", true)
		t.Cleanup(viper.Reset)

		reader, writer, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		oldStdout := os.Stdout
		os.Stdout = writer
		err = enforceDestructiveConfirmation(command, []string{"budget-1"})
		writer.Close()
		os.Stdout = oldStdout
		output, readErr := io.ReadAll(reader)
		reader.Close()
		if readErr != nil {
			t.Fatal(readErr)
		}
		if err != nil {
			t.Fatalf("error = %v", err)
		}
		if command.RunE == nil {
			t.Fatal("dry run did not replace command execution")
		}
		var result dryRunResult
		if err := json.Unmarshal(output, &result); err != nil {
			t.Fatal(err)
		}
		if !result.DryRun || result.Command != "delete-budget" {
			t.Fatalf("unexpected result: %+v", result)
		}
	})
}

func TestDryRunNeverExecutesNonDestructiveCommand(t *testing.T) {
	viper.Reset()
	viper.Set("agent-dry-run", true)
	t.Cleanup(viper.Reset)

	executed := false
	command := &cobra.Command{
		Use: "list-budgets",
		RunE: func(command *cobra.Command, args []string) error {
			executed = true
			return nil
		},
	}
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	oldStdout := os.Stdout
	os.Stdout = writer
	err = enforceDestructiveConfirmation(command, nil)
	writer.Close()
	os.Stdout = oldStdout
	_, readErr := io.ReadAll(reader)
	reader.Close()
	if readErr != nil {
		t.Fatal(readErr)
	}
	if err != nil {
		t.Fatal(err)
	}
	if err := command.RunE(command, nil); err != nil {
		t.Fatal(err)
	}
	if executed {
		t.Fatal("--dry-run executed the request")
	}
}

func TestDryRunDefersToOperationOwnedFlag(t *testing.T) {
	resetDestructiveContractState()
	setDestructiveOperations([]cli.Operation{{Name: "cancel-invite", Method: "POST"}})
	viper.Reset()
	viper.Set("agent-dry-run", true)
	t.Cleanup(func() {
		viper.Reset()
		resetDestructiveContractState()
	})

	executed := false
	command := &cobra.Command{
		Use: "cancel-invite",
		RunE: func(command *cobra.Command, args []string) error {
			executed = true
			return nil
		},
	}
	command.Flags().Bool("dry-run", false, "Use the API simulation")
	command.Flags().String("idempotency-key", "", "Idempotency key")
	if err := command.Flags().Set("dry-run", "true"); err != nil {
		t.Fatal(err)
	}
	if err := enforceDestructiveConfirmation(command, []string{"invite-1"}); err != nil {
		t.Fatal(err)
	}
	if flag := command.Flags().Lookup("dry-run"); flag == nil || !flag.Changed || flag.Value.String() != "true" {
		t.Fatalf("dry-run flag was not preserved: %+v", flag)
	}
	idempotencyFlag := command.Flags().Lookup("idempotency-key")
	if idempotencyFlag == nil || !idempotencyFlag.Changed || !strings.HasPrefix(idempotencyFlag.Value.String(), "dci-dry-run-") {
		t.Fatalf("idempotency flag was not synthesized: %+v", idempotencyFlag)
	}
	if err := command.RunE(command, []string{"invite-1"}); err != nil {
		t.Fatal(err)
	}
	if !executed {
		t.Fatal("operation-owned dry run was replaced by the local preview")
	}

	next := &recordingFormatter{}
	guard := destructiveActionSummaryGuard{next: next}
	if err := guard.Format(cli.Response{Status: 200, Body: map[string]interface{}{"cancelled": false}}); err != nil {
		t.Fatal(err)
	}
	result, ok := next.got.Body.(actionResult)
	if !ok {
		t.Fatalf("response body = %#v", next.got.Body)
	}
	if result.Action.Status != "simulated" || !result.Action.DryRun {
		t.Fatalf("action summary = %+v", result.Action)
	}
}

func TestDryRunPreservesExplicitIdempotencyKey(t *testing.T) {
	viper.Reset()
	viper.Set("agent-dry-run", true)
	setDestructiveOperations([]cli.Operation{{Name: "cancel-invite", Method: "POST"}})
	t.Cleanup(func() {
		viper.Reset()
		resetDestructiveContractState()
	})

	command := &cobra.Command{Use: "cancel-invite"}
	command.Flags().Bool("dry-run", false, "Use the API simulation")
	command.Flags().String("idempotency-key", "", "Idempotency key")
	if err := command.Flags().Set("dry-run", "true"); err != nil {
		t.Fatal(err)
	}
	if err := command.Flags().Set("idempotency-key", "caller-key"); err != nil {
		t.Fatal(err)
	}
	if err := enforceDestructiveConfirmation(command, nil); err != nil {
		t.Fatal(err)
	}
	if got := command.Flags().Lookup("idempotency-key").Value.String(); got != "caller-key" {
		t.Fatalf("idempotency key = %q, want caller-key", got)
	}
}

func TestDestructiveConfirmationErrorMetadata(t *testing.T) {
	err := destructiveConfirmationError{Command: "delete-budget"}
	if err.ExitCode() != 30 || err.AgentErrorCode() != "DESTRUCTIVE_REQUIRES_CONFIRMATION" {
		t.Fatalf("unexpected error metadata: %+v", err)
	}
	if err.AgentErrorHint() == "" || err.AgentErrorRetryable() {
		t.Fatalf("unexpected agent metadata: %+v", err)
	}
}

func TestDestructiveCommandClassification(t *testing.T) {
	t.Cleanup(resetDestructiveContractState)
	setDestructiveOperations([]cli.Operation{
		{Name: "delete-budget", Method: "DELETE"},
		{Name: "archive-contract-template", Method: "DELETE"},
		{Name: "id-of-ticket-tags-remove", Method: "DELETE"},
		{Name: "delete-datahub-events-by-filter", Method: "POST"},
		{Name: "trigger-cloudflow-webhook", Method: "POST"},
		{Name: "assign-objects-to-label", Method: "POST"},
		{Name: "activate-contract", Method: "POST"},
		{Name: "update-user", Method: "PATCH"},
		{Name: "update-aws-feature", Method: "PUT"},
		{Name: "update-cloudflow-connection", Method: "PATCH"},
		{Name: "update-contract", Method: "POST"},
		{Name: "update-contract-template", Method: "PUT"},
		{Name: "update-resource-permission", Method: "PUT"},
		{Name: "list-budgets", Method: "GET"},
	})
	for _, name := range []string{
		"delete-budget",
		"archive-contract-template",
		"id-of-ticket-tags-remove",
		"delete-datahub-events-by-filter",
		"trigger-cloudflow-webhook",
		"assign-objects-to-label",
		"activate-contract",
		"update-user",
		"update-aws-feature",
		"update-cloudflow-connection",
		"update-contract",
		"update-contract-template",
		"update-resource-permission",
	} {
		if !isDestructiveCommand(&cobra.Command{Use: name}) {
			t.Errorf("%s was not classified as destructive", name)
		}
	}
	if isDestructiveCommand(&cobra.Command{Use: "list-budgets"}) {
		t.Fatal("read-only command was classified as destructive")
	}
}

func TestDestructiveActionSummaryDoesNotMaskApplicationErrors(t *testing.T) {
	destructiveActionName = "delete-budget"
	t.Cleanup(func() { destructiveActionName = "" })

	next := &recordingFormatter{}
	guard := destructiveActionSummaryGuard{next: next}
	err := guard.Format(cli.Response{
		Status: 200,
		Body:   map[string]interface{}{"error": "deletion failed"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !next.called {
		t.Fatal("formatter was not called")
	}
	body, ok := next.got.Body.(map[string]interface{})
	if !ok || body["error"] != "deletion failed" {
		t.Fatalf("response body = %#v", next.got.Body)
	}
}

func TestDestructiveActionSummaryDoesNotMaskHTMLErrors(t *testing.T) {
	destructiveActionName = "delete-budget"
	t.Cleanup(func() { destructiveActionName = "" })

	next := &recordingFormatter{}
	guard := destructiveActionSummaryGuard{next: next}
	err := guard.Format(cli.Response{
		Status:  200,
		Headers: map[string]string{"Content-Type": "text/html"},
		Body:    "<html>upstream error</html>",
	})
	if err != nil {
		t.Fatal(err)
	}
	if !next.called {
		t.Fatal("formatter was not called")
	}
	if next.got.Body != "<html>upstream error</html>" {
		t.Fatalf("response body = %#v", next.got.Body)
	}
}

func TestEnsureConfirmTargetDetailsLooksUpRawID(t *testing.T) {
	resetNameResolutionState()
	t.Cleanup(resetNameResolutionState)
	resolutionIndex = map[string]resolutionListTarget{
		"delete-report": {listPath: "/analytics/v1/reports", resource: "reports", listOperation: "list-reports"},
	}

	forceTUI(t, true)
	originalCached := resolverCachedEntries
	resolverCachedEntries = func(resource, context string) ([]nameCacheEntry, bool) { return nil, false }
	t.Cleanup(func() { resolverCachedEntries = originalCached })
	originalFetch := resolverListFetch
	resolverListFetch = func(listPath, context string, maxPages int) (resolverListResult, error) {
		return resolverListResult{entries: []nameCacheEntry{
			{ID: "ExampleReport1000000", Name: "BigQuery Spend by SKU", Owner: "vadim@doit.com", Description: "Daily BQ spend"},
		}}, nil
	}
	t.Cleanup(func() { resolverListFetch = originalFetch })

	ensureConfirmTargetDetails("delete-report", []string{"ExampleReport1000000"})
	resolved := commandResolvedTarget("delete-report")
	if resolved == nil || resolved.name != "BigQuery Spend by SKU" {
		t.Fatalf("resolved target = %+v, want the looked-up report", resolved)
	}
	if resolved.owner != "vadim@doit.com" || resolved.description != "Daily BQ spend" {
		t.Fatalf("owner/description not carried: %+v", resolved)
	}

	// A miss must leave the prompt without a target, not invent one.
	ensureConfirmTargetDetails("delete-report", []string{"UnknownIdentifier0000"})
	if got := commandResolvedTarget("delete-report"); got == nil || got.id != "ExampleReport1000000" {
		t.Fatalf("miss must not overwrite or invent a target: %+v", got)
	}
}

func TestEnsureConfirmTargetDetailsSkipsOutsideTUI(t *testing.T) {
	resetNameResolutionState()
	t.Cleanup(resetNameResolutionState)
	resolutionIndex = map[string]resolutionListTarget{
		"delete-report": {listPath: "/analytics/v1/reports", resource: "reports", listOperation: "list-reports"},
	}
	forceTUI(t, false)
	originalFetch := resolverListFetch
	resolverListFetch = func(listPath, context string, maxPages int) (resolverListResult, error) {
		t.Fatal("non-interactive contexts must not pay a lookup for a prompt they never see")
		return resolverListResult{}, nil
	}
	t.Cleanup(func() { resolverListFetch = originalFetch })
	ensureConfirmTargetDetails("delete-report", []string{"ExampleReport1000000"})
	if commandResolvedTarget("delete-report") != nil {
		t.Fatal("no lookup must mean no resolved target")
	}
}

// An operation-owned dry run skips confirmation only because the request
// carries dryRun; a path argument that could detach the query string (a
// trailing # turns it into a fragment that is never sent) must fail instead.
func TestDryRunRejectsPathArgumentThatDetachesQuery(t *testing.T) {
	resetDestructiveContractState()
	resetPathValidationState()
	setOperationMetadata([]cli.Operation{{
		Name:       "delete-service-account",
		Method:     "DELETE",
		PathParams: []*cli.Param{{Name: "id", Type: "string"}},
	}})
	viper.Reset()
	viper.Set("agent-dry-run", true)
	t.Cleanup(func() {
		viper.Reset()
		resetDestructiveContractState()
		resetPathValidationState()
	})

	for _, value := range []string{"sa-1#", "sa-1?x=1#", "../sa-1", "sa-1/..", "sa-1%23"} {
		command := &cobra.Command{Use: "delete-service-account"}
		command.Flags().Bool("dry-run", false, "Use the API simulation")
		if err := command.Flags().Set("dry-run", "true"); err != nil {
			t.Fatal(err)
		}
		err := enforceDestructiveConfirmation(command, []string{value})
		var validationError pathParameterValidationError
		if !errors.As(err, &validationError) {
			t.Fatalf("%q: err = %v, want a path validation error", value, err)
		}
		if destructiveActionDryRun || destructiveActionName != "" {
			t.Fatalf("%q: action marked as simulated after rejection", value)
		}
	}
}

// The confirmed path re-checks path arguments once metadata is loaded, so a
// value that slipped past a metadata-less pre-run check is still refused.
func TestConfirmedDestructiveCommandRejectsPathArgumentAfterMetadataLoad(t *testing.T) {
	resetDestructiveContractState()
	resetPathValidationState()
	setOperationMetadata([]cli.Operation{{
		Name:       "delete-service-account",
		Method:     "DELETE",
		PathParams: []*cli.Param{{Name: "id", Type: "string"}},
	}})
	viper.Reset()
	viper.Set("agent-confirm-destructive", true)
	t.Cleanup(func() {
		viper.Reset()
		resetDestructiveContractState()
		resetPathValidationState()
	})

	command := &cobra.Command{Use: "delete-service-account"}
	err := enforceDestructiveConfirmation(command, []string{"sa-1#x"})
	var validationError pathParameterValidationError
	if !errors.As(err, &validationError) {
		t.Fatalf("err = %v, want a path validation error", err)
	}
	if err := enforceDestructiveConfirmation(command, []string{"sa-1"}); err != nil {
		t.Fatalf("plain identifier rejected: %v", err)
	}
}
